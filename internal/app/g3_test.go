package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// Gate G3 on the Go host (plan P3): a Bot on a local agent CLI as a turn executor
// of its own. BOT-RESTART-RESUME for the CLI route: a CLI turn cut by a SIGKILL of
// the host resumes exactly once after the restart, through the CLI's native
// resume (`--resume <id>` of the saved binding) with the continuation the model
// route gets ("DeepSeek Harness restarted while you were working on this"), and the
// queued prompt behind it runs once after it.

// fakeClaude is a Claude Code that records its arguments and the prompts it reads,
// holds a turn whose prompt says HOLD, and answers others with their last line.
const fakeClaude = `#!/usr/bin/env node
const { appendFileSync } = require('node:fs')
const { randomUUID } = require('node:crypto')
const dir = process.env.FAKE_CLAUDE_DIR
const at = process.argv.indexOf('--resume')
const sessionId = at === -1 ? 'native-' + randomUUID() : process.argv[at + 1]
appendFileSync(dir + '/runs', JSON.stringify({ pid: process.pid, resume: at === -1 ? null : sessionId }) + '\n')
const send = m => process.stdout.write(JSON.stringify(m) + '\n')
send({ type: 'system', subtype: 'init', session_id: sessionId })
let rest = ''
process.stdin.setEncoding('utf8')
process.stdin.on('data', chunk => {
  rest += chunk
  let n
  while ((n = rest.indexOf('\n')) !== -1) {
    const line = rest.slice(0, n).trim()
    rest = rest.slice(n + 1)
    let message
    try { message = JSON.parse(line) } catch { continue }
    if (message.type === 'control_request') {
      send({ type: 'control_response', response: { subtype: 'success', request_id: message.request_id, response: {} } })
      continue
    }
    if (message.type !== 'user') continue
    const content = message.message?.content
    const text = typeof content === 'string' ? content : (content ?? []).map(b => b.text ?? '').join('\n')
    appendFileSync(dir + '/prompts', JSON.stringify({ pid: process.pid, text }) + '\n')
    if (text.includes('HOLD-FIXTURE') && !text.includes('restarted while you were working')) continue
    const answer = text.includes('restarted while you were working') ? 'Finished the interrupted review.'
      : 'reply: ' + text.trim().split('\n').at(-1)
    send({ type: 'assistant', session_id: sessionId, message: { id: randomUUID(), role: 'assistant', content: [{ type: 'text', text: answer }] } })
    send({ type: 'result', subtype: 'success', is_error: false, result: answer, session_id: sessionId })
  }
})
`

func TestG3CLIRestartResume(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the fake CLI needs Node: " + err.Error())
	}
	coder := seedBot{id: "bot-coder", name: "Coder", model: "local-claude-code/default"}
	h := newG2Host(t, lead, coder)
	h.bin = t.TempDir()
	records := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink(node, filepath.Join(h.bin, "node")))
	must(os.WriteFile(filepath.Join(h.bin, "claude"), []byte(fakeClaude), 0o700))
	h.env = []string{"FAKE_CLAUDE_DIR=" + records}
	read := func(name string) []string {
		data, _ := os.ReadFile(filepath.Join(records, name))
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	t.Cleanup(func() {
		// The CLI the killed host left behind runs in its own process group.
		for _, line := range read("runs") {
			if i := strings.Index(line, `"pid":`); i >= 0 {
				pid, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(line[i+6:], ",", 2)[0]))
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	h.startChild()
	part := h.part(coder.id)
	send := func(text string) { h.call("send", map[string]any{"sessionId": part, "text": text}, nil) }
	prompts := func(text string) int {
		n := 0
		for _, line := range read("prompts") {
			if strings.Contains(line, text) {
				n++
			}
		}
		return n
	}
	send("HOLD-FIXTURE resume the outstanding review")
	until(t, "the CLI holds the turn", func() bool { return prompts("HOLD-FIXTURE") == 1 })
	send("QUEUED-FIXTURE process the next review")
	until(t, "the queued prompt is durable", func() bool { return len(h.journal().Inputs[part]) == 1 })
	h.kill()
	h.startChild()
	h.answer(coder.id, "Finished the interrupted review.")
	h.answer(coder.id, "reply: QUEUED-FIXTURE process the next review")
	h.idle(part)
	mustEqual(t, "continuations the CLI read", prompts("restarted while you were working on this"), 1)
	mustEqual(t, "queued prompt runs", prompts("QUEUED-FIXTURE"), 1)
	runs := read("runs")
	if len(runs) < 2 || !strings.Contains(runs[len(runs)-1], `"resume":"native-`) {
		t.Fatalf("the restarted host did not resume the native session: %v", runs)
	}
	var ends []string
	for _, e := range ofType(h.events(part), session.TypeTurnEnd) {
		ends = append(ends, string(e.Data))
	}
	if !strings.Contains(strings.Join(ends, "\n"), `"kind":"completed"`) {
		t.Fatalf("turn ends %v", ends)
	}
	mustEqual(t, "inflight after", len(h.journal().Turns), 0)
}

func useFixtureCLI(t *testing.T, h *g2Host, command, source, version, status string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the fake CLI needs Node: " + err.Error())
	}
	h.bin = t.TempDir()
	if err := os.Symlink(node, filepath.Join(h.bin, "node")); err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs(filepath.Join("../../test/external/fixtures", source))
	if err != nil {
		t.Fatal(err)
	}
	launcher := "#!/usr/bin/env node\nif (process.argv.includes('--version')) console.log(" + strconv.Quote(version) + ");\n" +
		"else if (process.argv.includes('status')) console.log(" + strconv.Quote(status) + ");\n" +
		"else import(" + strconv.Quote(fixture) + ");\n"
	if err := os.WriteFile(filepath.Join(h.bin, command), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestLocalCLIAuthenticationFailoverReturnsToPrimaryOnNextTurn(t *testing.T) {
	coder := seedBot{id: "bot-coder", name: "Coder", model: "local-claude-code/default"}
	h := newG2Host(t, lead, coder)
	useFixtureCLI(t, h, "claude", "fake-claude-signed-out.mjs", "2.1.0", `{"loggedIn":true}`)
	credential := filepath.Join(t.TempDir(), "fixture-credential")
	h.env = []string{"FAKE_SIGNED_IN=" + credential}
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if strings.Contains(call.LastUserInput(), "SIGNED-OUT") {
			return "the model backup answered"
		}
		return fakemessages.DefaultReply
	})
	h.startChild()
	h.call("update-bot", map[string]any{"id": coder.id, "failover": map[string]any{
		"agents": []string{lead.model}, "triggers": []string{"authentication"}, "bots": []string{},
	}}, nil)
	part := h.part(coder.id)
	h.call("send", map[string]any{"sessionId": part, "text": "SIGNED-OUT"}, nil)
	h.answer(coder.id, "the model backup answered")
	h.idle(part)

	backupCalls := fakemessages.Matching(h.model.Calls(), inputHas("SIGNED-OUT"))
	if len(backupCalls) != 1 || backupCalls[0].Request().Model != "deepseek-flash" || backupCalls[0].Session() != part {
		t.Fatalf("the backup did not answer once in the original part: %d calls", len(backupCalls))
	}
	if err := os.WriteFile(credential, []byte("fixture session"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.call("send", map[string]any{"sessionId": part, "text": "SIGNED-IN"}, nil)
	h.answer(coder.id, "reply: SIGNED-IN")
	h.idle(part)
	if calls := fakemessages.Matching(h.model.Calls(), inputHas("SIGNED-IN")); len(calls) != 0 {
		t.Fatalf("the backup handled %d calls after the primary recovered", len(calls))
	}
}

func TestLocalCLIDeadlineStopsPrimaryBeforeModelBackup(t *testing.T) {
	coder := seedBot{id: "bot-coder", name: "Coder", model: "local-codex-cli/default"}
	h := newG2Host(t, lead, coder)
	useFixtureCLI(t, h, "codex", "fake-codex.mjs", "codex-cli 0.171.0", "Logged in using ChatGPT")
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if strings.Contains(call.LastUserInput(), "hold until deadline") {
			return "the deadline backup answered"
		}
		return fakemessages.DefaultReply
	})
	h.startChild()
	h.call("update-bot", map[string]any{"id": coder.id, "failover": map[string]any{
		"agents": []string{lead.model}, "triggers": []string{"timeout"}, "timeoutSeconds": 2,
	}}, nil)
	part := h.part(coder.id)
	h.call("send", map[string]any{"sessionId": part, "text": "hold until deadline"}, nil)
	h.answer(coder.id, "the deadline backup answered")
	h.idle(part)
	// Leave this assertion independent of how quickly a loaded test host
	// schedules the next CLI reply.
	h.call("update-bot", map[string]any{"id": coder.id, "failover": nil}, nil)
	h.call("send", map[string]any{"sessionId": part, "text": "primary recovered"}, nil)
	h.answer(coder.id, "ok: primary recovered effort=none")
	h.idle(part)
	if calls := fakemessages.Matching(h.model.Calls(), inputHas("hold until deadline")); len(calls) != 1 {
		t.Fatalf("the deadline called the backup %d times", len(calls))
	}
}

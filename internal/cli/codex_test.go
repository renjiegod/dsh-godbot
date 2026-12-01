package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/turns"
)

const codexRoute = "local-codex-cli"

// fake-codex.mjs: native turns are isolated, a steer names the live turn, and a
// stop is confirmed by the app-server before the turn ends.
func TestCodexSteerInterruptAndTools(t *testing.T) {
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{})
	if s.NativeID() == "" {
		t.Fatal("no thread id")
	}
	start(t, s, "A", "hold")
	r.wait(t, "the accepted turn", is(EventAccepted, "A"))
	if err := s.Steer(context.Background(), "stale", []Input{TextInput("later")}); !errors.Is(err, ErrTurnEnded) {
		t.Fatalf("a steer of another turn: %v", err)
	}
	must(t, s.Steer(context.Background(), "A", []Input{TextInput("revision")}))
	r.wait(t, "the steered text", func(e Event) bool {
		return e.Type == EventText && e.TurnID == "A" && strings.Contains(e.Text, "steered: revision")
	})
	must(t, s.Interrupt(context.Background(), "A", turns.Cause{Kind: turns.CauseHook, Reason: turns.ReasonStopped}))
	if _, ended := r.find(is(EventDone, "A")); ended {
		t.Fatal("the turn ended before Codex confirmed the stop")
	}
	if err := s.Start(context.Background(), "B", []Input{TextInput("too early")}, ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second turn: %v", err)
	}
	done := r.wait(t, "the end of A", is(EventDone, "A"))
	mustEqual(t, "status", done.Status, "interrupted")
	mustEqual(t, "end", done.End.Kind, turns.EndAborted)
	mustEqual(t, "cause", done.End.Reason.Reason, turns.ReasonStopped)

	start(t, s, "B", "OK")
	mustEqual(t, "status", r.wait(t, "the end of B", is(EventDone, "B")).Status, "completed")
	tool := r.wait(t, "the tool", is(EventTool, "B")).Tool
	mustEqual(t, "tool", tool.Name, "commandExecution")
	mustEqual(t, "title", tool.Title, "ls")
	if text := turnText(r, "B"); text != "ok: OK effort=none" {
		t.Fatalf("text %q", text)
	}
	usage := r.wait(t, "usage", is(EventUsage, "B"))
	if usage.Usage.InputTokens != 25800-6-12288 || *usage.Usage.CacheReadTokens != 12288 || usage.UsageID != "total-25800" {
		t.Fatalf("usage %+v", usage)
	}
	if c := r.wait(t, "context", is(EventContext, "B")).Context; c.Used != 25800 || c.Size != 475000 {
		t.Fatalf("context %+v", c)
	}

	// A steer refused while its turn ends: the input is not lost, it is refused.
	start(t, s, "C", "hold")
	r.wait(t, "the accepted turn", is(EventAccepted, "C"))
	if err := s.Steer(context.Background(), "C", []Input{TextInput("race")}); !errors.Is(err, ErrSteerRefused) {
		t.Fatalf("a refused steer: %v", err)
	}
	r.wait(t, "the end of C", is(EventDone, "C"))
	start(t, s, "D", "effort please")
	r.wait(t, "the end of D", is(EventDone, "D"))
}

func TestCodexQuestionsAndLateAnswers(t *testing.T) {
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{})
	start(t, s, "q", "answer-question")
	question := r.wait(t, "the question", is(EventRequest, "q")).Request
	mustEqual(t, "kind", question.Kind, RequestQuestion)
	mustEqual(t, "question", question.Questions[0].Question, "Choose a fruit")
	must(t, s.Respond(context.Background(), question.ID, Answer{Decision: "pear"}))
	r.wait(t, "the end", is(EventDone, "q"))
	if !strings.Contains(turnText(r, "q"), `"result":{"answers":{"choice":{"answers":["pear"]}}}`) {
		t.Fatalf("answer %q", turnText(r, "q"))
	}
	if !errors.Is(s.Respond(context.Background(), question.ID, Answer{Decision: "again"}), ErrInteractionEnded) {
		t.Fatal("an answered question took a second answer")
	}
	// The turn ends while the request is still open: the request is withdrawn.
	start(t, s, "p", "late-ask")
	permission := r.wait(t, "the permission", is(EventRequest, "p")).Request
	r.wait(t, "the end", is(EventDone, "p"))
	if !errors.Is(s.Respond(context.Background(), permission.ID, Answer{Decision: "allow"}), ErrInteractionEnded) {
		t.Fatal("a request of an ended turn was answered")
	}
}

func TestCodexApprovalsAndThreadPolicy(t *testing.T) {
	// An ordinary approval is the user's; only the one-time allow accepts.
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{Preset: WorkspaceWrite})
	start(t, s, "one", "ordinary-approval")
	permission := r.wait(t, "the permission", is(EventRequest, "one")).Request
	mustEqual(t, "options", jsonOf(permission.Options), `[{"optionId":"accept","name":"accept","kind":"allow_once"},{"optionId":"decline","name":"decline","kind":"reject_once"}]`)
	must(t, s.Respond(context.Background(), permission.ID, Answer{Decision: "allow"}))
	r.wait(t, "the end", is(EventDone, "one"))
	if !strings.Contains(turnText(r, "one"), `"result":{"decision":"accept"}`) {
		t.Fatalf("decision %q", turnText(r, "one"))
	}

	// Godbot's own MCP server is approved without asking; another server is refused.
	for i, c := range []struct{ server, want string }{{"godbot", `{"_meta":null,"action":"accept","content":null}`}, {"other", `{"error":-32601}`}} {
		turn := string(rune('a' + i))
		start(t, s, turn, "elicit "+c.server+" mcp_tool_call list_bots")
		r.wait(t, "the end", is(EventDone, turn))
		mustEqual(t, "answer to "+c.server, turnText(r, turn), c.want)
	}
	if requests := r.all(func(e Event) bool { return e.Type == EventRequest && e.TurnID != "one" }); len(requests) != 0 {
		t.Fatalf("elicitations reached the user: %v", requests)
	}

}

// SEM-APR-009 (semantics_test.go): the thread's approval policy follows the
// preset, and Godbot's own MCP server is approved without asking.
func codexThreadApprovalPolicy(t *testing.T) {
	for preset, policy := range map[Preset]string{DangerFullAccess: "never", WorkspaceWrite: "on-request", ReadOnly: "on-request"} {
		s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{Preset: preset,
			MCP: &MCP{URL: "http://127.0.0.1:28080/mcp", Token: "private-session-credential"}})
		start(t, s, "show", "show-thread")
		r.wait(t, "the end", is(EventDone, "show"))
		text := turnText(r, "show")
		var params struct {
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox"`
			Config         struct {
				MCPServers map[string]struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"http_headers"`
				} `json:"mcp_servers"`
			} `json:"config"`
		}
		must(t, json.Unmarshal([]byte(text), &params))
		mustEqual(t, "policy for "+string(preset), params.ApprovalPolicy, policy)
		mustEqual(t, "sandbox for "+string(preset), params.Sandbox, NativeMode(KindCodex, preset))
		mustEqual(t, "team server", params.Config.MCPServers["godbot"].URL, "http://127.0.0.1:28080/mcp")
		// The session credential never reaches a stored event.
		if strings.Contains(text, "private-session-credential") || !strings.Contains(text, "[redacted]") {
			t.Fatalf("the credential reached the event: %s", text)
		}
	}
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{Preset: WorkspaceWrite})
	start(t, s, "own", "elicit godbot mcp_tool_call send_message")
	r.wait(t, "the end", is(EventDone, "own"))
	mustEqual(t, "own server", turnText(r, "own"), `{"_meta":null,"action":"accept","content":null}`)
	if requests := r.all(is(EventRequest, "")); len(requests) != 0 {
		t.Fatalf("the own server's elicitation asked the user: %v", requests)
	}
}

func TestCodexShellReceiptsAndSelfCompaction(t *testing.T) {
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs"), OpenOptions{})
	start(t, s, "receipts", "raw-shell-receipts")
	r.wait(t, "the end", is(EventDone, "receipts"))
	shell, ok := r.find(func(e Event) bool { return e.Type == EventTool && e.Tool.ExitCode != nil && *e.Tool.ExitCode == 8 })
	if !ok {
		t.Fatalf("no receipt: %s", r.dump())
	}
	mustEqual(t, "status", shell.Tool.Status, "failed")
	mustEqual(t, "output", string(shell.Tool.Output), `"fixture command output"`)

	start(t, s, "compact", "self-compact")
	r.wait(t, "the end", is(EventDone, "compact"))
	r.wait(t, "compaction started", func(e Event) bool { return e.Type == EventCompaction && e.Compaction == "started" })
	r.wait(t, "compaction completed", func(e Event) bool { return e.Type == EventCompaction && e.Compaction == "completed" })
	if c := r.wait(t, "context", is(EventContext, "compact")).Context; c.Used != 29800 {
		t.Fatalf("context after compaction %+v", c)
	}
}

func readRecord(t *testing.T, path string) []struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
} {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	var out []struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		must(t, json.Unmarshal([]byte(line), &row))
		out = append(out, row)
	}
	return out
}

// thread/resume carries the thread and the settings; a thread the app-server no
// longer has falls back to a new one, which the Runner replays into.
func TestCodexResumeAndFallback(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record.jsonl")
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs", "--record", record), OpenOptions{ResumeID: "old-thread", Preset: WorkspaceWrite,
		Instructions: "Team instructions"})
	mustEqual(t, "resumed thread", s.NativeID(), "old-thread")
	start(t, s, "A", "hello")
	r.wait(t, "the end", is(EventDone, "A"))
	rows := readRecord(t, record)
	mustEqual(t, "first call", rows[0].Method, "thread/resume")
	if !strings.Contains(string(rows[0].Params), `"threadId":"old-thread"`) || strings.Contains(string(rows[0].Params), "developerInstructions") {
		t.Fatalf("resume params %s", rows[0].Params)
	}
	must(t, s.Close(context.Background()))

	gone, r2 := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs", "--record", record), OpenOptions{ResumeID: "missing", Instructions: "Team instructions"})
	if id := gone.NativeID(); id == "missing" || id == "" {
		t.Fatalf("the missing thread was not replaced: %q", id)
	}
	start(t, gone, "B", "hello")
	r2.wait(t, "the end", is(EventDone, "B"))
	rows = readRecord(t, record)
	var started bool
	for _, row := range rows {
		if row.Method == "thread/start" && strings.Contains(string(row.Params), `"developerInstructions":"Team instructions"`) {
			started = true
		}
	}
	if !started {
		t.Fatalf("no new thread with the instructions: %v", rows)
	}
}

// One app-server process serves every thread of an engine; a thread let go of
// while others run is unsubscribed so its next resume loads it afresh.
func TestCodexSharedProcessAndRelease(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record.jsonl")
	engine, err := NewEngine(definition(t, codexRoute), fakeLaunch(t, "fake-codex.mjs", "--record", record, "--keep-loaded"))
	must(t, err)
	t.Cleanup(func() { _ = engine.proto.close(context.Background(), true) })
	cwd := t.TempDir()
	var sessions [2]*Session
	var recorders [2]*recorder
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorders[i] = newRecorder()
			s, err := engine.Open(context.Background(), OpenOptions{Cwd: cwd}, recorders[i].add)
			if err != nil {
				t.Error(err)
				return
			}
			sessions[i] = s
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	mustEqual(t, "threads", engine.Sessions(), 2)
	pid := engine.proto.(*codexProto).proc.pid
	first := sessions[0].NativeID()
	must(t, sessions[0].Close(context.Background()))
	start(t, sessions[1], "A", "hello")
	recorders[1].wait(t, "the end", is(EventDone, "A"))
	mustEqual(t, "same process", engine.proto.(*codexProto).proc.pid, pid)
	var unsubscribed bool
	for _, row := range readRecord(t, record) {
		if row.Method == "thread/unsubscribe" && strings.Contains(string(row.Params), first) {
			unsubscribed = true
		}
	}
	if !unsubscribed {
		t.Fatal("the released thread was not unsubscribed")
	}
	again, err := engine.Open(context.Background(), OpenOptions{Cwd: cwd, ResumeID: first}, newRecorder().add)
	must(t, err)
	mustEqual(t, "resumed", again.NativeID(), first)
}

// fake-local-startup.mjs: a delayed handshake that refuses requests sent before it.
func TestJSONRPCStartupIsSharedAndRetried(t *testing.T) {
	for _, route := range []string{codexRoute, "local-devin-cli"} {
		t.Run(route, func(t *testing.T) {
			engine, err := NewEngine(definition(t, route), fakeLaunch(t, "fake-local-startup.mjs"))
			must(t, err)
			t.Cleanup(func() { _ = engine.proto.close(context.Background(), true) })
			var wg sync.WaitGroup
			ids := make([]string, 2)
			for i := range ids {
				wg.Add(1)
				go func() {
					defer wg.Done()
					s, err := engine.Open(context.Background(), OpenOptions{Cwd: t.TempDir()}, nil)
					if err != nil {
						t.Error(err)
						return
					}
					ids[i] = s.NativeID()
				}()
			}
			wg.Wait()
			if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
				t.Fatalf("sessions %v", ids)
			}

			refusing, err := NewEngine(definition(t, route), fakeLaunch(t, "fake-local-startup.mjs", "--reject-initialize"))
			must(t, err)
			t.Cleanup(func() { _ = refusing.proto.close(context.Background(), true) })
			if _, err := refusing.Open(context.Background(), OpenOptions{Cwd: t.TempDir()}, nil); err == nil || !strings.Contains(err.Error(), "initialization refused") {
				t.Fatalf("a refused handshake: %v", err)
			}
			refusing.Launch.Args = refusing.Launch.Args[:1]
			if _, err := refusing.Open(context.Background(), OpenOptions{Cwd: t.TempDir()}, nil); err != nil {
				t.Fatalf("the retry: %v", err)
			}
		})
	}
}

// A Codex process that exits after its turn leaves the session lost; a new Session
// resumes the thread.
func TestCodexProcessExit(t *testing.T) {
	s, r := open(t, codexRoute, fakeLaunch(t, "fake-codex.mjs", "--exit-after-turn"), OpenOptions{})
	start(t, s, "A", "hello")
	r.wait(t, "the end", is(EventDone, "A"))
	r.wait(t, "the disconnect", is(EventDisconnected, ""))
	deadline := time.Now().Add(5 * time.Second)
	for !s.Dead() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !s.Dead() {
		t.Fatal("the session outlived its process")
	}
	if err := s.Start(context.Background(), "B", []Input{TextInput("again")}, ""); err == nil {
		t.Fatal("a dead session took a turn")
	}
}

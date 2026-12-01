package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/turns"
)

const acpRoute = "local-devin-cli"

// teamServer stands in for Godbot's loopback team tool server: Streamable HTTP MCP
// that answers tools/call over SSE and checks the session credential.
type teamServer struct {
	*httptest.Server
	token string
	mu    sync.Mutex
	calls []string
}

func newTeamServer(t *testing.T) *teamServer {
	ts := &teamServer{token: "team-token-" + t.Name()}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+ts.token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var call struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &call)
		result := map[string]any{}
		if call.Method == "tools/call" {
			ts.mu.Lock()
			ts.calls = append(ts.calls, call.Params.Name)
			ts.mu.Unlock()
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": fmt.Sprintf("%s delivered to %v", call.Params.Name, call.Params.Arguments["to"])}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", reply)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (ts *teamServer) mcp() *MCP { return &MCP{URL: ts.URL + "/mcp", Token: ts.token} }

func (ts *teamServer) called() []string {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]string(nil), ts.calls...)
}

// fake-acp.mjs: one prompt at a time, a cancel the agent confirms, a permission
// over session/request_permission.
func TestACPCancelAndPermission(t *testing.T) {
	s, r := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs"), OpenOptions{})
	caps := s.Capabilities()
	if caps.Steer || !caps.Resume || caps.Question {
		t.Fatalf("capabilities %+v", caps)
	}
	start(t, s, "A", "hang")
	if err := s.Steer(context.Background(), "A", []Input{TextInput("later")}); !errors.Is(err, ErrSteerUnsupported) {
		t.Fatalf("a steer: %v", err)
	}
	must(t, s.Interrupt(context.Background(), "A", turns.Cause{Kind: turns.CauseUser}))
	done := r.wait(t, "the end of A", is(EventDone, "A"))
	mustEqual(t, "status", done.Status, "interrupted")
	mustEqual(t, "end", done.End.Kind, turns.EndAborted)

	for _, c := range []struct{ turn, decision, want string }{{"B", "deny", "denied"}, {"C", "allow", "allowed via allow-once"}} {
		start(t, s, c.turn, "ask-permission")
		tool := r.wait(t, "the tool", is(EventTool, c.turn)).Tool
		mustEqual(t, "tool", tool.ID, "perm-call")
		request := r.wait(t, "the permission", is(EventRequest, c.turn)).Request
		mustEqual(t, "action", request.Action, "Run `rm -rf /tmp/x`")
		mustEqual(t, "changes", request.Changes, true)
		if err := s.Respond(context.Background(), request.ID, Answer{Decision: "bogus"}); err == nil {
			t.Fatal("a decision the agent did not offer was taken")
		}
		must(t, s.Respond(context.Background(), request.ID, Answer{Decision: c.decision}))
		mustEqual(t, "status", r.wait(t, "the end", is(EventDone, c.turn)).Status, "completed")
		if text := turnText(r, c.turn); !strings.HasSuffix(text, c.want) {
			t.Fatalf("text %q", text)
		}
	}
}

func TestACPToolsUsageAndThoughts(t *testing.T) {
	s, r := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs"), OpenOptions{})
	start(t, s, "receipts", "raw-shell-receipts")
	mustEqual(t, "status", r.wait(t, "the end", is(EventDone, "receipts")).Status, "completed")
	var got []string
	for _, e := range r.all(is(EventTool, "receipts")) {
		code := "-"
		if e.Tool.ExitCode != nil {
			code = fmt.Sprint(*e.Tool.ExitCode)
		}
		got = append(got, e.Tool.ID+" "+e.Tool.Status+" "+code)
	}
	mustEqual(t, "tools", strings.Join(got, "; "), "nonzero-shell running -; nonzero-shell failed 7; zero-shell completed 0")
	tools := r.all(is(EventTool, "receipts"))
	mustEqual(t, "input", string(tools[1].Tool.Input), `{"command":"fixture shell command"}`)
	mustEqual(t, "output", string(tools[1].Tool.Output), `{"exit_code":7,"output":"fixture command output"}`)
	if !strings.Contains(string(tools[2].Tool.Content), "fixture content-only output") {
		t.Fatalf("content %s", tools[2].Tool.Content)
	}

	start(t, s, "plain", "hello there")
	done := r.wait(t, "the end", is(EventDone, "plain"))
	mustEqual(t, "text", turnText(r, "plain"), "ok: hello there")
	mustEqual(t, "thought", r.wait(t, "the thought", is(EventThought, "plain")).Text, "thought about: hello there")
	read := r.wait(t, "the read", func(e Event) bool { return e.Type == EventTool && e.Tool.ID == "t0" }).Tool
	mustEqual(t, "read", read.Title, "Read src/a.js")
	// Devin folds cached input into inputTokens (the second prompt: 14,100 in use).
	if u := done.Usage; u == nil || u.InputTokens != 14070-9000 || u.OutputTokens != 30 || *u.CacheReadTokens != 9000 {
		t.Fatalf("usage %+v", done.Usage)
	}
	if contexts := r.all(is(EventContext, "plain")); len(contexts) != 1 || contexts[0].Context.Used != 14100 || contexts[0].Context.Size != 262000 {
		t.Fatalf("a subagent's context counted: %v", contexts)
	}

	// Devin condenses after its /compact prompt has ended.
	start(t, s, "compact", "/compact")
	r.wait(t, "the end", is(EventDone, "compact"))
	r.wait(t, "compaction completed", func(e Event) bool { return e.Type == EventCompaction && e.Compaction == "completed" })

	// Image blocks go out in ACP's shape.
	must(t, s.Start(context.Background(), "image", []Input{TextInput("look"), {Type: "image", MediaType: "image/png", Data: "aGVsbG8="}}, ""))
	r.wait(t, "the end", is(EventDone, "image"))
	if text := turnText(r, "image"); !strings.Contains(text, `images=[{"mimeType":"image/png","data":"aGVsbG8="}]`) {
		t.Fatalf("text %q", text)
	}
}

// Calls to Godbot's own team server are allowed without a card, whatever shape the
// agent marks them in; other servers' calls still ask.
func TestACPTeamToolCalls(t *testing.T) {
	team := newTeamServer(t)
	s, r := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs"), OpenOptions{MCP: team.mcp()})
	if !s.Capabilities().TeamTools {
		t.Fatal("the session has no team tools")
	}
	for _, c := range []struct{ prompt, want string }{
		{"call-tool", "tool said: message_bot delivered to GodBot"},
		{"two-calls", "tool said: message_bot delivered to GodBot | message_bot delivered to GodBot"},
		{"team-permission", "allowed via allow-once; tool said: message_bot delivered to River"},
		{"devin-team", "allowed via allow_once; tool said: message_bot delivered to River"},
		{"generic-mcp-team", "allowed via allow_once; tool said: message_bot delivered to River"},
		{"generic-mcp-team-colon", "allowed via allow_once; tool said: message_bot delivered to River"},
	} {
		turn := c.prompt
		start(t, s, turn, c.prompt)
		r.wait(t, "the end of "+turn, is(EventDone, turn))
		mustEqual(t, "reply to "+turn, turnText(r, turn), c.want)
	}
	if requests := r.all(is(EventRequest, "")); len(requests) != 0 {
		t.Fatalf("team calls asked the user: %v", requests)
	}
	for _, prompt := range []string{"other-permission", "devin-other", "generic-mcp-other-prefix"} {
		start(t, s, prompt, prompt)
		request := r.wait(t, "the card for "+prompt, is(EventRequest, prompt)).Request
		must(t, s.Respond(context.Background(), request.ID, Answer{Decision: "deny"}))
		r.wait(t, "the end", is(EventDone, prompt))
		mustEqual(t, "reply to "+prompt, turnText(r, prompt), "denied")
	}
	if len(team.called()) != 7 {
		t.Fatalf("team server calls %v", team.called())
	}
}

// session/load resumes; a session the agent no longer has is replaced; the preset
// picks the agent's mode.
func TestACPResumeModesAndCustomAgents(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	custom := []CustomAgent{{ID: "mine", Name: "My agent", Command: nodePath(t), Args: []string{fixture("fake-acp.mjs"), "--state-file=" + state}}}
	def, ok := Lookup(CustomPrefix+"mine", custom)
	if !ok || def.Kind != KindACP || !def.Custom {
		t.Fatalf("custom definition %+v", def)
	}
	cwd := t.TempDir()
	r := newRecorder()
	first, err := Open(context.Background(), def, Launch{}, OpenOptions{Cwd: cwd, Preset: DangerFullAccess}, r.add)
	must(t, err)
	id := first.NativeID()
	start(t, first, "mode", "show-mode")
	r.wait(t, "the end", is(EventDone, "mode"))
	mustEqual(t, "mode", turnText(r, "mode"), "mode: bypass; refused: 0")
	must(t, first.Close(context.Background()))

	r2 := newRecorder()
	again, err := Open(context.Background(), def, Launch{}, OpenOptions{Cwd: cwd, ResumeID: id, Preset: ReadOnly}, r2.add)
	must(t, err)
	t.Cleanup(func() { _ = again.ForceClose(context.Background()) })
	mustEqual(t, "resumed", again.NativeID(), id)
	start(t, again, "mode", "show-mode")
	r2.wait(t, "the end", is(EventDone, "mode"))
	mustEqual(t, "mode", turnText(r2, "mode"), "mode: ask; refused: 0")

	// Antigravity maps presets to its own modes and runs a process per folder.
	agy, r3 := open(t, "local-antigravity", fakeLaunch(t, "fake-acp.mjs", "--agy-modes"), OpenOptions{Cwd: cwd, Preset: DangerFullAccess})
	start(t, agy, "mode", "show-mode")
	r3.wait(t, "the end", is(EventDone, "mode"))
	mustEqual(t, "mode", turnText(r3, "mode"), "mode: auto; refused: 0")
	start(t, agy, "state", "show-state")
	r3.wait(t, "the end", is(EventDone, "state"))
	real, _ := filepath.EvalSymlinks(cwd)
	if text := turnText(r3, "state"); !strings.HasPrefix(text, "cwd: "+real) && !strings.HasPrefix(text, "cwd: "+cwd) {
		t.Fatalf("the process does not run in the folder: %q", text)
	}
}

func TestACPAgentThatExits(t *testing.T) {
	s, r := open(t, acpRoute, fakeLaunch(t, "fake-acp.mjs", "--exit-after-turn"), OpenOptions{})
	start(t, s, "A", "hello")
	r.wait(t, "the end", is(EventDone, "A"))
	r.wait(t, "the disconnect", is(EventDisconnected, ""))
	if err := s.Start(context.Background(), "B", []Input{TextInput("again")}, ""); err == nil {
		t.Fatal("a dead session took a turn")
	}
	_, err := Open(context.Background(), definition(t, acpRoute), fakeLaunch(t, "fake-acp.mjs", "--auth-required"), OpenOptions{Cwd: t.TempDir()}, nil)
	if f := Classify(err, "devin auth login"); f == nil || f.Code != CodeSignIn {
		t.Fatalf("a signed-out agent: %v", err)
	}
}

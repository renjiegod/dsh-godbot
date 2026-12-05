package cli

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// fake-claude.mjs, behind its e2e gate, writes the transcript of an earlier native
// conversation into the account's Claude folder and streams a long traced turn.
func TestClaudeHistoryFromTheTranscript(t *testing.T) {
	gate := t.TempDir()
	for _, name := range []string{"claude-execution-trace-start", "claude-execution-trace-continue", "claude-execution-trace-release"} {
		must(t, os.WriteFile(filepath.Join(gate, name), nil, 0o600))
	}
	home := filepath.Join(t.TempDir(), "account")
	launch := fakeLaunch(t, "fake-claude.mjs")
	launch.Env = map[string]string{"GODBOT_E2E_GATE_DIR": gate}
	launch.Account = &Account{ID: "work", Home: home}
	engine, err := NewEngine(definition(t, claudeRoute), launch)
	must(t, err)
	cwd := t.TempDir()
	r := newRecorder()
	s, err := engine.Open(context.Background(), OpenOptions{Cwd: cwd}, r.add)
	must(t, err)
	t.Cleanup(func() { _ = s.ForceClose(context.Background()) })
	start(t, s, "trace", "GODBOT-CLAUDE-EXECUTION-TRACE abc123")
	done := r.wait(t, "the end", is(EventDone, "trace"))
	mustEqual(t, "status", done.Status, "completed")
	if text := turnText(r, "trace"); !strings.Contains(text, "TRACE_COMPLETE abc123") || !strings.HasPrefix(text, "Claude fixture progress before the report.") {
		t.Fatalf("text %q", text)
	}
	// The streamed tool calls and their results, matched by id even out of order.
	tools := r.all(is(EventTool, "trace"))
	results := map[string]string{}
	for _, e := range tools {
		if e.Tool.Name == "result" {
			results[e.Tool.ID] = e.Tool.Status
		}
	}
	var running int
	for _, e := range tools {
		if e.Tool.Status == "running" {
			running++
			if _, ok := results[e.Tool.ID]; !ok {
				t.Fatalf("call %s (%s) has no result", e.Tool.ID, e.Tool.Name)
			}
		}
	}
	if running < 76 {
		t.Fatalf("%d calls", running)
	}
	failed, ok := r.find(func(e Event) bool { return e.Type == EventTool && e.Tool.ExitCode != nil && *e.Tool.ExitCode == 7 })
	if !ok || failed.Tool.Status != "failed" {
		t.Fatalf("the failed command: %+v", failed.Tool)
	}

	turns, err := engine.ReadHistory(context.Background(), s.NativeID(), cwd)
	must(t, err)
	if len(turns) != 1 {
		t.Fatalf("history %s", jsonOf(turns))
	}
	var steps []string
	for _, e := range turns[0].Events {
		switch e.Type {
		case "tool":
			steps = append(steps, "tool "+e.Tool.Name+" "+e.Tool.Status)
		default:
			steps = append(steps, e.Type+" "+e.Text)
		}
	}
	mustEqual(t, "history", strings.Join(steps, " | "),
		"input Native terminal task from the earlier session | tool Bash running | tool Bash completed | text Historical Claude report from native conversation.")
	mustEqual(t, "status", turns[0].Status, "completed")
	// Another folder's conversation, or an id that is not Claude's, reads nothing.
	if other, _ := engine.ReadHistory(context.Background(), s.NativeID(), t.TempDir()); len(other) != 0 {
		t.Fatal("history read across projects")
	}
	if other, _ := ReadClaudeTranscript(filepath.Join(home, ".claude"), cwd, "../"+s.NativeID(), 1<<20); len(other) != 0 {
		t.Fatal("history read outside the project folder")
	}
}

// fake-codex.mjs with an inbox folder keeps its threads' turns for thread/read.
func TestCodexHistoryFromThreadRead(t *testing.T) {
	inbox := t.TempDir()
	launch := fakeLaunch(t, "fake-codex.mjs")
	launch.Env = map[string]string{"FAKE_CODEX_INBOX_DIR": inbox}
	engine, err := NewEngine(definition(t, codexRoute), launch)
	must(t, err)
	t.Cleanup(func() { _ = engine.proto.close(context.Background(), true) })
	cwd := t.TempDir()
	r := newRecorder()
	s, err := engine.Open(context.Background(), OpenOptions{Cwd: cwd}, r.add)
	must(t, err)
	start(t, s, "A", "the inbox competing input")
	r.wait(t, "the end", is(EventDone, "A"))
	mustEqual(t, "text", turnText(r, "A"), "Native fixture finished the input.")
	turns, err := engine.ReadHistory(context.Background(), s.NativeID(), cwd)
	must(t, err)
	if len(turns) != 1 || len(turns[0].Events) != 2 {
		t.Fatalf("history %s", jsonOf(turns))
	}
	mustEqual(t, "input", turns[0].Events[0].Text, "the inbox competing input")
	mustEqual(t, "answer", turns[0].Events[1].Text, "Native fixture finished the input.")
	if other, _ := engine.ReadHistory(context.Background(), s.NativeID(), t.TempDir()); len(other) != 0 {
		t.Fatal("a thread of another folder was read")
	}
}

func TestCodexAgentHistoryDetails(t *testing.T) {
	inbox, cwd := t.TempDir(), t.TempDir()
	id := uuid.NewString()
	history := fmt.Sprintf(`{"id":%q,"cwd":%q,"turns":[{"id":"turn","status":"completed","itemsView":"full","items":[
		{"id":"legacy","type":"collabAgentToolCall","tool":"spawnAgent","status":"completed",
		 "prompt":"Check the docs.","model":"gpt-5.6-luna","reasoningEffort":"low","receiverThreadIds":["docs"],
		 "agentsStates":{"docs":{"status":"completed","message":"Found two references."}}},
		{"id":"modern","type":"subAgentActivity","kind":"started","agentThreadId":"tests",
		 "agentPath":"/root/tests","model":"gpt-6-luna","reasoningEffort":"medium"},
		{"id":"terminal","type":"subAgentActivity","kind":"interrupted","agentThreadId":"tests","agentPath":"/root/tests"}
	]}]}`, id, cwd)
	must(t, os.WriteFile(filepath.Join(inbox, id+".json"), []byte(history), 0o600))
	launch := fakeLaunch(t, "fake-codex.mjs")
	launch.Env = map[string]string{"FAKE_CODEX_INBOX_DIR": inbox}
	engine, err := NewEngine(definition(t, codexRoute), launch)
	must(t, err)
	t.Cleanup(func() { _ = engine.proto.close(context.Background(), true) })
	turns, err := engine.ReadHistory(t.Context(), id, cwd)
	must(t, err)
	if len(turns) != 1 || len(turns[0].Events) != 3 {
		t.Fatalf("history %s", jsonOf(turns))
	}
	legacy, modern, terminal := turns[0].Events[0].Tool, turns[0].Events[1].Tool, turns[0].Events[2].Tool
	if legacy == nil || legacy.ID != "legacy" || legacy.Kind != "agent" {
		t.Fatalf("legacy call %s", jsonOf(legacy))
	}
	mustEqual(t, "legacy agent", jsonOf(legacy.Agent), jsonOf(ToolAgent{
		Action: "spawnAgent", Prompt: "Check the docs.", Model: "gpt-5.6-luna", ReasoningEffort: "low",
		Agents: []ToolParticipant{{ThreadID: "docs", Status: "completed", Message: "Found two references."}},
	}))
	if modern == nil || modern.ID != "modern" || modern.Kind != "agent" || modern.Target != "/root/tests" {
		t.Fatalf("modern call %s", jsonOf(modern))
	}
	mustEqual(t, "modern agent", jsonOf(modern.Agent), jsonOf(ToolAgent{
		Action: "started", Model: "gpt-6-luna", ReasoningEffort: "medium",
		Agents: []ToolParticipant{{ThreadID: "tests", Path: "/root/tests", Status: "running"}},
	}))
	if terminal == nil || terminal.ID != "terminal" {
		t.Fatalf("terminal call %s", jsonOf(terminal))
	}
	mustEqual(t, "terminal agent", jsonOf(terminal.Agent), jsonOf(ToolAgent{
		Action: "interrupted", Agents: []ToolParticipant{{ThreadID: "tests", Path: "/root/tests", Status: "interrupted"}},
	}))
}

func protoBytes(fields ...any) []byte {
	var out []byte
	for i := 0; i < len(fields); i += 2 {
		number := fields[i].(int)
		var value []byte
		switch v := fields[i+1].(type) {
		case string:
			value = []byte(v)
		case []byte:
			value = v
		}
		out = append(out, byte(number<<3|2))
		if number >= 16 {
			out = append(out[:len(out)-1], byte((number<<3|2)&0x7f|0x80), byte((number<<3|2)>>7))
		}
		out = append(out, byte(len(value)))
		out = append(out, value...)
	}
	return out
}

func TestAntigravityToolResultFromItsConversationDatabase(t *testing.T) {
	config := t.TempDir()
	native := uuid.NewString()
	must(t, os.MkdirAll(filepath.Join(config, "conversations"), 0o700))
	db, err := sql.Open("sqlite", filepath.Join(config, "conversations", native+".db"))
	must(t, err)
	_, err = db.Exec(`CREATE TABLE trajectory_meta (cascade_id TEXT);
		CREATE TABLE steps (step_type INT, step_format INT, status INT, metadata BLOB, error_details BLOB, step_payload BLOB)`)
	must(t, err)
	_, err = db.Exec(`INSERT INTO trajectory_meta VALUES (?)`, native)
	must(t, err)
	metadata := protoBytes(4, protoBytes(1, "call_7", 2, "run_command"), 20, protoBytes(4, native))
	payload := protoBytes(140, protoBytes(2, protoBytes(1, "recorded output")))
	_, err = db.Exec(`INSERT INTO steps VALUES (132, 0, 3, ?, NULL, ?)`, metadata, payload)
	must(t, err)
	must(t, db.Close())

	result, ok := ReadAntigravityToolResult(config, native, "call_7", "run_command", "completed")
	if !ok || result.Output != "recorded output" {
		t.Fatalf("result %+v %v", result, ok)
	}
	for _, c := range [][3]string{{"call_8", "run_command", "completed"}, {"call_7", "other", "completed"}, {"call_7", "run_command", "running"},
		{"call_7", "request_secret", "completed"}, {"../x", "run_command", "completed"}} {
		if _, ok := ReadAntigravityToolResult(config, native, c[0], c[1], c[2]); ok {
			t.Fatalf("read %v", c)
		}
	}
}

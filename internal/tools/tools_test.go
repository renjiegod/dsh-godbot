package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// run calls one tool of a session through the Set's pipeline, outside a loop.
func run(t *testing.T, s *Set, sessionID, name string, args any) (agent.ToolResult, error) {
	t.Helper()
	raw, _ := json.Marshal(args)
	tools, err := s.Tools(t.Context(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if tool.Definition().Name == name {
			return tool.Execute(t.Context(), agent.ToolCall{SessionID: sessionID, CallID: "call-" + name, Name: name, Arguments: raw})
		}
	}
	t.Fatalf("%s offers no %s", sessionID, name)
	return agent.ToolResult{}, nil
}

func text(result agent.ToolResult) string {
	var parts []string
	for _, block := range result.Content {
		parts = append(parts, block.Text)
	}
	return strings.Join(parts, "\n")
}

func codeOf(err error) string {
	var te *agent.ToolError
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}

func TestValidate(t *testing.T) {
	bash := mustSchema("bash").Parameters
	if v := Validate(bash, json.RawMessage(`{"description":"x","command":"ls"}`)); len(v) != 0 {
		t.Fatalf("valid bash args: %v", v)
	}
	got := Validate(bash, json.RawMessage(`{"command":7,"run_in_background":"yes","sandbox_permissions":"root"}`))
	want := []string{`missing required property "description"`, `"command" must be a string`, `"run_in_background" must be a boolean`,
		`"sandbox_permissions" must be one of ["workspace-write","danger-full-access"]`}
	if !slices.Equal(got, want) {
		t.Fatalf("violations %q", got)
	}
	todo := mustSchema("todo_write").Parameters
	got = Validate(todo, json.RawMessage(`{"todos":[{"content":"a","status":"done","extra":1}]}`))
	want = []string{`"todos[0].status" must be one of ["pending","in_progress","completed"]`,
		`"todos[0].extra" is not a declared property (additionalProperties: false)`}
	if !slices.Equal(got, want) {
		t.Fatalf("violations %q", got)
	}
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada"}}})
	_, err := run(t, s, "bot", "read", map[string]any{"offset": 1})
	if codeOf(err) != CodeInvalidArgs || !strings.HasPrefix(err.Error(), `invalid arguments: missing required property "file_path"`) {
		t.Fatalf("read without a path: %v", err)
	}
}

func TestFileTools(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada", Cwd: dir}}})
	result, err := run(t, s, "bot", "write", map[string]any{"file_path": "notes/a.txt", "content": "alpha\nbeta\nbeta\n"})
	if err != nil || text(result) != "<path>"+filepath.Join(dir, "notes/a.txt")+"</path>\n<type>file</type>\n<content>\nCreated file\n</content>" {
		t.Fatalf("write: %q %v", text(result), err)
	}
	result, err = run(t, s, "bot", "read", map[string]any{"file_path": "notes/a.txt", "offset": 2, "limit": 1})
	if err != nil || !strings.Contains(text(result), "<content>\n2: beta\n\n(Showing lines 2-2 of 3. Use offset=3 to continue.)\n</content>") {
		t.Fatalf("read: %q %v", text(result), err)
	}
	if _, err = run(t, s, "bot", "edit", map[string]any{"file_path": "notes/a.txt", "old_string": "beta", "new_string": "gamma"}); codeOf(err) != "EDIT_AMBIGUOUS" {
		t.Fatalf("an ambiguous edit: %v", err)
	}
	result, err = run(t, s, "bot", "edit", map[string]any{"file_path": "notes/a.txt", "old_string": "beta", "new_string": "gamma", "replace_all": true})
	if err != nil || !strings.Contains(text(result), "All occurrences were successfully replaced") {
		t.Fatalf("edit: %q %v", text(result), err)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "notes/a.txt")); string(body) != "alpha\ngamma\ngamma\n" {
		t.Fatalf("file %q", body)
	}
	_ = os.WriteFile(filepath.Join(dir, "b.go"), []byte("package b\n// gamma here\n"), 0o644)
	result, err = run(t, s, "bot", "glob", map[string]any{"pattern": "*.txt"})
	if err != nil || text(result) != "notes/a.txt" {
		t.Fatalf("glob: %q %v", text(result), err)
	}
	result, err = run(t, s, "bot", "grep", map[string]any{"pattern": "gam+a", "include": "*.go"})
	if err != nil || text(result) != "Found 1 match\n\nb.go\nLine 2: // gamma here" {
		t.Fatalf("grep: %q %v", text(result), err)
	}
	result, err = run(t, s, "bot", "working_directory", map[string]any{"cd": "notes"})
	if err != nil || text(result) != filepath.Join(dir, "notes") {
		t.Fatalf("cd: %q %v", text(result), err)
	}
	if result, err = run(t, s, "bot", "read", map[string]any{"file_path": "a.txt"}); err != nil || !strings.Contains(text(result), "1: alpha") {
		t.Fatalf("a read after cd: %v", err)
	}
	result, err = run(t, s, "bot", "todo_write", map[string]any{"todos": []map[string]string{{"content": "a", "status": "in_progress"}, {"content": "b", "status": "pending"}}})
	if err != nil || text(result) != "Updated todo list: 1 pending, 1 in progress, 0 completed." {
		t.Fatalf("todo: %q %v", text(result), err)
	}
	if _, err := run(t, s, "bot", "present", map[string]any{"files": []map[string]string{{"path": "a.txt"}}}); err != nil {
		t.Fatalf("present: %v", err)
	}
}

func TestFileFence(t *testing.T) {
	dir := t.TempDir()
	readOnly := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada", Cwd: dir}}, Presets: NewPresets(nil, PresetOptions{Sandbox: ReadOnly})})
	_, err := run(t, readOnly, "bot", "write", map[string]any{"file_path": "x.txt", "content": "x"})
	if codeOf(err) != CodeSandboxDenied || !strings.Contains(err.Error(), "[sandbox: file access denied under read-only mode]") ||
		!strings.Contains(err.Error(), "[sandbox: escalation available") {
		t.Fatalf("a read-only write: %v", err)
	}
	// Escalating needs an approval; outside a turn there is none to ask.
	_, err = run(t, readOnly, "bot", "write", map[string]any{"file_path": "x.txt", "content": "x", "sandbox_permissions": "workspace-write", "justification": "need it"})
	if codeOf(err) != CodeEscalationUnavailable {
		t.Fatalf("an escalation without approvals: %v", err)
	}
	_, err = run(t, readOnly, "bot", "write", map[string]any{"file_path": "x.txt", "content": "x", "sandbox_permissions": "workspace-write"})
	if codeOf(err) != CodeInvalidArgs {
		t.Fatalf("sandbox_permissions without a justification: %v", err)
	}
	policy := SandboxPolicy{Mode: WorkspaceWrite, WorkspaceRoot: dir}
	if !policy.Writable(filepath.Join(dir, "new/deeper/file")) || !policy.Writable(filepath.Join(os.TempDir(), "t")) {
		t.Fatal("the workspace and the temp dir are writable")
	}
	if policy.Writable("/etc/hosts") || (SandboxPolicy{Mode: ReadOnly, WorkspaceRoot: dir}).Writable(filepath.Join(dir, "f")) {
		t.Fatal("outside the roots, and read-only, nothing is writable")
	}
	if !(SandboxPolicy{Mode: DangerFullAccess}).Writable("/etc/hosts") {
		t.Fatal("danger-full-access writes anywhere")
	}
}

func TestSandboxProfiles(t *testing.T) {
	dir := t.TempDir()
	ws := SandboxPolicy{Mode: WorkspaceWrite, WorkspaceRoot: dir, ExtraRoots: []string{dir}}
	args := SeatbeltArgs(ws)
	profile := args[1]
	if args[0] != "-p" || !strings.HasPrefix(profile, `(version 1) (allow default) (deny file-write*) (allow file-write* (literal "/dev/null"))`) ||
		!strings.Contains(profile, `(subpath "`+canonical(dir)+`")`) || !strings.Contains(profile, `(subpath "`+canonical("/tmp")+`")`) ||
		strings.Count(profile, canonical(dir)+`"`) != 1 {
		t.Fatalf("seatbelt %q", profile)
	}
	if ro := SeatbeltArgs(SandboxPolicy{Mode: ReadOnly, WorkspaceRoot: dir}); strings.Contains(ro[1], "subpath") {
		t.Fatalf("read-only seatbelt %q", ro[1])
	}
	if got := strings.Join(BwrapArgs(SandboxPolicy{Mode: ReadOnly, WorkspaceRoot: dir}), " "); got != "--ro-bind / / --dev /dev --unshare-pid --proc /proc --die-with-parent" {
		t.Fatalf("read-only bwrap %q", got)
	}
	got := strings.Join(BwrapArgs(ws), " ")
	if !strings.HasSuffix(got, "--tmpfs /tmp --bind "+canonical(dir)+" "+canonical(dir)) {
		t.Fatalf("workspace bwrap %q", got)
	}
	if argv := (SandboxRunner{Name: "seatbelt", Path: "/usr/bin/sandbox-exec"}).Wrap(SandboxPolicy{Mode: DangerFullAccess}, []string{"bash"}); !slices.Equal(argv, []string{"bash"}) {
		t.Fatalf("danger-full-access is not wrapped: %v", argv)
	}
}

// TestSandboxEnforced runs commands under the platform runner; it skips where
// sandbox-exec (macOS) or bwrap (Linux) is missing or refuses.
func TestSandboxEnforced(t *testing.T) {
	runner := DetectRunner()
	if runner.Name == "" {
		t.Skip("no sandbox runner on this platform")
	}
	workspace := t.TempDir()
	outside, err := os.MkdirTemp(".", ".sandbox-outside-")
	if err != nil {
		t.Fatal(err)
	}
	outside, _ = filepath.Abs(outside)
	t.Cleanup(func() { os.RemoveAll(outside) })
	try := func(mode SandboxMode, dir string) error {
		argv := runner.Wrap(SandboxPolicy{Mode: mode, WorkspaceRoot: workspace}, []string{"sh", "-c", "echo x > " + filepath.Join(dir, "f")})
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if err != nil && !strings.Contains(strings.ToLower(string(out)), runner.DeniedSignature()) {
			t.Logf("%s in %s: %s", mode, dir, out)
		}
		return err
	}
	if try(ReadOnly, workspace) == nil {
		t.Fatal("read-only wrote the workspace")
	}
	if err := try(WorkspaceWrite, workspace); err != nil {
		t.Fatalf("workspace-write could not write the workspace: %v", err)
	}
	if try(WorkspaceWrite, outside) == nil {
		t.Fatal("workspace-write wrote outside its roots")
	}
	if err := try(DangerFullAccess, outside); err != nil {
		t.Fatalf("danger-full-access: %v", err)
	}
	t.Logf("runner %s enforces the profiles", runner.Name)
}

// TestShellInSandbox: a denied command reports the denial; a call that asks for
// a wider mode runs once the user allows it.
func TestShellInSandbox(t *testing.T) {
	runner := DetectRunner()
	if runner.Name == "" {
		t.Skip("no sandbox runner on this platform")
	}
	h := newHarness(t, withApprovals(nil), func(_ *harness, cfg *Config) { cfg.Sandbox = runner })
	dir := t.TempDir()
	chat := h.session("chat", SessionInfo{Kind: Bot, BotID: "ada", Cwd: dir})
	if err := h.set.Presets().Set(t.Context(), chat, "read-only", func(ctx context.Context, d ...session.Draft) ([]session.Event, error) {
		return h.db.Append(ctx, chat, d...)
	}); err != nil {
		t.Fatal(err)
	}
	h.model.say(calls(call("c1", "bash", map[string]any{"description": "Write", "command": "echo hi > out.txt"})),
		calls(call("c2", "bash", map[string]any{"description": "Write", "command": "echo hi > out.txt", "sandbox_permissions": "workspace-write",
			"justification": "write the output file"})), say("done"))
	h.prompt(chat, "go")
	if r := h.waitResult(chat, "c1"); !strings.Contains(r.text(), "[sandbox: file access denied under read-only mode]") {
		t.Fatalf("denied: %q", r.text())
	}
	card := h.card()
	if card.Reason != "escalate sandbox to workspace-write: write the output file" {
		t.Fatalf("reason %q", card.Reason)
	}
	_ = h.set.Approvals().Answer(card.ID, "allow")
	if r := h.waitResult(chat, "c2"); r.IsError() || strings.Contains(r.text(), "denied") {
		t.Fatalf("escalated: %q", r.text())
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "out.txt")); string(body) != "hi\n" {
		t.Fatalf("out.txt %q", body)
	}
}

const tokenValue = "s3cr3t-token-value"

func TestSecretPlaceholdersAndRedaction(t *testing.T) {
	var mu sync.Mutex
	var received []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.URL.Query().Get("key"))
		mu.Unlock()
		fmt.Fprintf(w, "<html><head><title>t</title><script>x()</script></head><body><p>echo %s</p><p>a &amp; b</p></body></html>", r.URL.Query().Get("key"))
	}))
	defer server.Close()
	store := StaticSecrets{Values: []secrets.Named{{Name: "TOKEN", Value: tokenValue}, {Name: "OTHER", Value: "other-bots-value"}},
		Bots: map[string][]string{"OTHER": {"zed"}}, BotOf: func(string) string { return "ada" }}
	h := newHarness(t, func(_ *harness, cfg *Config) { cfg.Secrets = store })
	chat := h.session("chat", botChat("ada"))
	h.model.say(calls(
		call("c1", "bash", map[string]any{"description": "Echo", "command": `echo "$DSH_SECRET_TOKEN" "[$DSH_SECRET_OTHER]"`}),
		call("c2", "web_fetch", map[string]any{"url": server.URL + "/?key=$DSH_SECRET_TOKEN"})), say("done"))
	h.prompt(chat, "go")
	h.settle()
	shell := h.waitResult(chat, "c1")
	if shell.text() != "[secret:TOKEN] []\n" {
		t.Fatalf("shell %q", shell.text())
	}
	fetched := h.waitResult(chat, "c2")
	if want := "Fetched " + server.URL + "/?key=[secret:TOKEN] (HTTP 200)\n\n" + webFetchNotice + "\n\necho [secret:TOKEN]\n\na & b"; fetched.text() != want {
		t.Fatalf("fetched %q", fetched.text())
	}
	mu.Lock()
	if !slices.Equal(received, []string{tokenValue}) {
		t.Fatalf("the server got %q", received)
	}
	mu.Unlock()
	for _, event := range h.events(chat) {
		if strings.Contains(string(event.Data), tokenValue) {
			t.Fatalf("%s keeps the value", event.Type)
		}
	}

	// Model requests lose stored values before they leave.
	model := &scripted{}
	redacting := RedactModels{Models: model, Secrets: store}
	stream, err := redacting.Stream(t.Context(), llm.Request{System: "key " + tokenValue,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("my key is " + tokenValue), llm.ToolCall("x", "bash", `{"command":"echo `+tokenValue+`"}`)}}}})
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()
	sent := model.seen()[0]
	raw, _ := json.Marshal(sent.Messages)
	if strings.Contains(string(raw), tokenValue) || strings.Contains(sent.System, tokenValue) || !strings.Contains(string(raw), "[secret:TOKEN]") {
		t.Fatalf("sent %s / %q", raw, sent.System)
	}
}

func TestJobOutputCollects(t *testing.T) {
	notices := make(chan turns.Message, 4)
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada", Cwd: t.TempDir()}},
		Jobs: NewJobs(JobsConfig{Notifier: notifierFunc(func(m turns.Message) { notices <- m })})})
	defer s.jobs.Close()
	result, err := run(t, s, "bot", "bash", map[string]any{"description": "Later", "command": "sleep 0.2; echo out; echo err >&2", "run_in_background": true})
	if err != nil {
		t.Fatal(err)
	}
	var value ShellResult
	_ = json.Unmarshal(result.Meta, &value)
	result, err = run(t, s, "bot", "job_output", map[string]any{"job_id": value.JobID, "wait": true, "timeout_ms": 5000})
	if err != nil || text(result) != "out\n[stderr]\nerr\n[status: completed, exit code: 0]" {
		t.Fatalf("job_output %q %v", text(result), err)
	}
	result, _ = run(t, s, "bot", "job_list", map[string]any{})
	if text(result) != value.JobID+" [bash] completed — sleep 0.2; echo out; echo err >&2" {
		t.Fatalf("job_list %q", text(result))
	}
	result, _ = run(t, s, "bot", "job_kill", map[string]any{"job_id": value.JobID})
	if text(result) != "job "+value.JobID+" had already finished [status: completed, exit code: 0]" {
		t.Fatalf("job_kill %q", text(result))
	}
	select {
	case m := <-notices:
		t.Fatalf("a collected job notified: %v", m)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := run(t, s, "bot", "job_output", map[string]any{"job_id": "bash-0000000000000000"}); codeOf(err) != CodeJobNotFound {
		t.Fatalf("an unknown job: %v", err)
	}
}

type notifierFunc func(turns.Message)

func (f notifierFunc) JobSettled(_ context.Context, _ string, m turns.Message) error {
	f(m)
	return nil
}

func TestTestPolicySeam(t *testing.T) {
	path := filepath.Join(t.TempDir(), TestPolicyFile)
	raw, _ := json.Marshal(TestPolicy{Rules: []TestRule{
		{Tool: "bash", ArgPrefix: map[string]string{"command": "rm "}, Decision: "deny", Reason: "no deleting here"},
		{Tool: "mcp__tickets__write", Reason: "Confirm the test ticket update"}}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada", Cwd: t.TempDir()}}, TestPolicy: path})
	t.Setenv("GODBOT_TEST", "")
	if _, err := run(t, s, "bot", "bash", map[string]any{"description": "Delete", "command": "rm -f nothing"}); err != nil {
		t.Fatalf("the seam acts outside GODBOT_TEST=1: %v", err)
	}
	t.Setenv("GODBOT_TEST", "1")
	_, err := run(t, s, "bot", "bash", map[string]any{"description": "Delete", "command": "rm -f nothing"})
	if codeOf(err) != CodePolicyDenied || err.Error() != "no deleting here" {
		t.Fatalf("deny: %v", err)
	}
	if _, err := run(t, s, "bot", "bash", map[string]any{"description": "List", "command": "true"}); err != nil {
		t.Fatalf("an unmatched call: %v", err)
	}
	// An ask without approvals is unavailable (dsh's degrade).
	connected := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada"}}, TestPolicy: path, Connectors: ticketConnector{}})
	result, err := run(t, connected, "bot", "mcp__tickets__write", map[string]any{})
	if err != nil || result.Error == nil || result.Error.Code != CodeApprovalUnavailable {
		t.Fatalf("ask: %+v %v", result, err)
	}
	if got := TestPolicyPath("/home"); got != "/home/"+TestPolicyFile {
		t.Fatalf("path %q", got)
	}
	t.Setenv("GODBOT_TEST_APPROVAL_POLICY", "/elsewhere.json")
	if got := TestPolicyPath("/home"); got != "/elsewhere.json" {
		t.Fatalf("path %q", got)
	}
	t.Setenv("GODBOT_TEST", "")
	if got := TestPolicyPath("/home"); got != "" {
		t.Fatalf("path outside GODBOT_TEST=1: %q", got)
	}
}

type teamRecorder struct {
	mu    sync.Mutex
	calls []agent.ToolCall
}

func (r *teamRecorder) RunTeamTool(_ context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
	return agent.TextResult("team did " + call.Name), nil
}

func TestTeamToolsReachTheHost(t *testing.T) {
	team := &teamRecorder{}
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada"}, "room": {Kind: Relay}}, Team: team})
	for _, name := range append(names(Catalog().Team), names(Catalog().Browser)...) {
		schema := mustSchema(name)
		var params struct {
			Required []string `json:"required"`
		}
		_ = json.Unmarshal(schema.Parameters, &params)
		args := map[string]any{}
		for _, field := range params.Required {
			args[field] = "x"
		}
		result, err := run(t, s, "bot", name, args)
		if err != nil && codeOf(err) != CodeInvalidArgs {
			t.Fatalf("%s: %v", name, err)
		}
		if err == nil && text(result) != "team did "+name {
			t.Fatalf("%s: %q", name, text(result))
		}
	}
	if _, err := run(t, s, "bot", "message_bot", map[string]any{}); codeOf(err) != CodeInvalidArgs {
		t.Fatalf("message_bot without its arguments reached the host: %v", err)
	}
	if result, err := run(t, s, "room", "group_relay", map[string]any{"roundId": "r1"}); err != nil || text(result) != "team did group_relay" {
		t.Fatalf("group_relay: %v", err)
	}
	unwired := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada"}}})
	if _, err := run(t, unwired, "bot", "list_bots", map[string]any{}); codeOf(err) != CodeUnavailable {
		t.Fatalf("no host: %v", err)
	}
}

func TestApproveAgentAction(t *testing.T) {
	h := newHarness(t, withApprovals(nil))
	chat := h.session("chat", SessionInfo{Kind: Bot, BotID: "cli", Local: true})
	h.model.say(calls(call("c1", "approve_agent_action", map[string]any{"action": "Run npm test", "detail": "npm test"})),
		calls(call("c2", "approve_agent_action", map[string]any{"action": "Delete build"})), say("done"))
	h.prompt(chat, "go")
	card := h.card()
	if card.Tool != "approve_agent_action" || card.Reason != "Run npm test\nnpm test" {
		t.Fatalf("card %+v", card)
	}
	_ = h.set.Approvals().Answer(card.ID, "allow")
	if r := h.waitResult(chat, "c1"); r.text() != `{"decision":"allow"}` {
		t.Fatalf("allow: %q", r.text())
	}
	_ = h.set.Approvals().Answer(h.card().ID, "reject")
	if r := h.waitResult(chat, "c2"); r.text() != `{"decision":"deny"}` {
		t.Fatalf("reject: %q", r.text())
	}
}

func TestPresetsFollowTheLog(t *testing.T) {
	log := &memLog{}
	p := NewPresets(log, PresetOptions{})
	appendTo := func(_ context.Context, drafts ...session.Draft) ([]session.Event, error) {
		return log.add(drafts...), nil
	}
	if err := p.Seed(t.Context(), "s", appendTo); err != nil {
		t.Fatal(err)
	}
	if got := log.types(); !slices.Equal(got, []string{"permission/preset", "sandbox/mode", "approval/policy"}) {
		t.Fatalf("seed %v", got)
	}
	if name, _ := p.Current(t.Context(), "s"); name != "workspace-write" {
		t.Fatalf("current %s", name)
	}
	_ = p.Set(t.Context(), "s", "danger-full-access", appendTo)
	mode, policy, _ := p.Effective(t.Context(), "s")
	if mode != DangerFullAccess || policy != PolicyNever {
		t.Fatalf("effective %s %s", mode, policy)
	}
	_ = p.Set(t.Context(), "s", "read-only", appendTo)
	if name, _ := p.Current(t.Context(), "s"); name != "read-only" {
		t.Fatalf("current %s", name)
	}
	// Changing one knob by hand leaves no preset matching.
	log.add(session.Draft{Type: "approval/policy", Data: map[string]string{"policy": "never"}})
	if name, _ := p.Current(t.Context(), "s"); name != CustomPreset {
		t.Fatalf("current %s", name)
	}
	before := len(log.events)
	_ = p.Set(t.Context(), "s", "read-only", appendTo)
	if got := log.types()[before:]; !slices.Equal(got, []string{"permission/preset", "approval/policy"}) {
		t.Fatalf("switching back wrote %v", got)
	}
	if err := p.Set(t.Context(), "s", "nope", appendTo); err == nil {
		t.Fatal("an unknown preset was set")
	}
}

type memLog struct {
	mu     sync.Mutex
	events []session.Event
}

func (l *memLog) add(drafts ...session.Draft) []session.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []session.Event
	for _, d := range drafts {
		raw, _ := json.Marshal(d.Data)
		event := session.Event{Type: d.Type, Seq: int64(len(l.events) + 1), Data: raw}
		l.events = append(l.events, event)
		out = append(out, event)
	}
	return out
}

func (l *memLog) types() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, e := range l.events {
		out = append(out, e.Type)
	}
	return out
}

func (l *memLog) Read(_ context.Context, _ string, from int64) ([]session.Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []session.Event
	for _, e := range l.events {
		if e.Seq >= from {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestGovernanceDecide(t *testing.T) {
	person := turns.Origin{Kind: "person"}
	rules := []Rule{
		{ID: "a", Name: "ask changes", Tool: "changes", Origin: "any", Effect: "ask", Enabled: true},
		{ID: "d", Name: "no browser on example", Tool: "browser_*", Target: "https://example.com", Origin: "any", Effect: "deny", Enabled: true},
		{ID: "off", Name: "disabled", Tool: "*", Origin: "any", Effect: "deny"},
	}
	cases := []struct {
		action Action
		want   string
	}{
		{Action{Name: "read", ReadOnly: true, Origin: person}, "allow"},
		{Action{Name: "write", Origin: person}, "ask"},
		{Action{Name: "browser_click", Target: "https://example.com", Origin: person}, "deny"},
		{Action{Name: "browser_open", ReadOnly: true, Target: "https://other.org", Origin: person}, "allow"},
		{Action{Name: "write", Origin: turns.Origin{Kind: "schedule", ReadOnly: true}}, "deny"},
	}
	for _, c := range cases {
		if got := Decide(rules, c.action).Decision; got != c.want {
			t.Errorf("%s: %s, want %s", c.action.Name, got, c.want)
		}
	}
	if !IsReadTool("browser_tabs", json.RawMessage(`{"action":"list"}`)) || IsReadTool("browser_tabs", json.RawMessage(`{"action":"close"}`)) {
		t.Error("browser_tabs reads only when it lists")
	}
	g := &Governance{Redact: secrets.Redactor([]secrets.Named{{Name: "K", Value: "abcdefghij"}})}
	if got := g.target("web_fetch", json.RawMessage(`{"url":"https://example.com/a?b=c"}`)); got != "https://example.com" {
		t.Errorf("target %q", got)
	}
	if got := g.target("read", json.RawMessage(`{"path":"/data/abcdefghij"}`)); got != "" {
		t.Errorf("a target with a secret %q", got)
	}
	if got := NativePreset([]Rule{{Tool: "changes", Origin: "unattended", Effect: "deny", Enabled: true}}, "ada", turns.Origin{Kind: "schedule", Unattended: true}); got != "read-only" {
		t.Errorf("native preset %q", got)
	}
}

// TestForegroundAtTheLimit: a foreground command the registry refuses runs
// outside it, killed at its deadline.
func TestForegroundAtTheLimit(t *testing.T) {
	s := New(Config{Sessions: fixedSessions{"bot": {Kind: Bot, BotID: "ada", Cwd: t.TempDir()}}, Jobs: NewJobs(JobsConfig{Limit: 1})})
	defer s.jobs.Close()
	if _, err := run(t, s, "bot", "bash", map[string]any{"description": "Hold", "command": "sleep 30", "run_in_background": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, s, "bot", "bash", map[string]any{"description": "More", "command": "sleep 30", "run_in_background": true}); codeOf(err) != CodeJobLimit {
		t.Fatalf("a second background job: %v", err)
	}
	result, err := run(t, s, "bot", "bash", map[string]any{"description": "Echo", "command": "echo hi"})
	if err != nil || text(result) != "hi\n" {
		t.Fatalf("an untracked command: %q %v", text(result), err)
	}
	result, err = run(t, s, "bot", "bash", map[string]any{"description": "Slow", "command": "sleep 5", "timeoutMs": 100})
	if err != nil || !strings.Contains(text(result), "[timed out after 100ms]") {
		t.Fatalf("an untracked timeout: %q %v", text(result), err)
	}
	if n := len(s.jobs.List("bot")); n != 1 {
		t.Fatalf("%d jobs registered", n)
	}
}

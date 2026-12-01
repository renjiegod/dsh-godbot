package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/turns"
)

const claudeRoute = "local-claude-code"

// fake-claude.mjs: a permission over can_use_tool, an ordinary turn with a tool,
// steering that joins the waiting prompt, an interrupt.
func TestClaudeApprovalTurnSteerAndInterrupt(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude.mjs"), OpenOptions{})
	start(t, s, "A", "ask-claude-perm")
	r.wait(t, "the session id", is(EventSession, ""))
	request := r.wait(t, "the permission request", is(EventRequest, "A")).Request
	mustEqual(t, "kind", request.Kind, RequestPermission)
	mustEqual(t, "action", request.Action, "Run Bash")
	mustEqual(t, "changes", request.Changes, true)
	if err := s.Respond(context.Background(), request.ID, Answer{Decision: "bogus"}); err == nil {
		t.Fatal("an option the CLI did not offer was accepted")
	}
	must(t, s.Respond(context.Background(), request.ID, Answer{Decision: "deny"}))
	done := r.wait(t, "the end of A", is(EventDone, "A"))
	mustEqual(t, "status", done.Status, "completed")
	mustEqual(t, "end", done.End.Kind, turns.EndCompleted)
	if text := turnText(r, "A"); !strings.Contains(text, `"behavior":"deny"`) {
		t.Fatalf("the CLI did not read the denial: %q", text)
	}
	if !errors.Is(s.Respond(context.Background(), request.ID, Answer{Decision: "allow"}), ErrInteractionEnded) {
		t.Fatal("a settled request was answered twice")
	}

	start(t, s, "B", "read the file")
	tool := r.wait(t, "the tool", is(EventTool, "B")).Tool
	mustEqual(t, "tool", tool.Name, "Read")
	r.wait(t, "thinking", is(EventThought, "B"))
	mustEqual(t, "status", r.wait(t, "the end of B", is(EventDone, "B")).Status, "completed")
	mustEqual(t, "text", turnText(r, "B"), "ok: read the file")
	usage := r.wait(t, "the end of B", is(EventDone, "B")).Usage
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 5 {
		t.Fatalf("usage %+v", usage)
	}
	if _, started := r.find(is(EventStarted, "B")); !started {
		t.Fatal("no started event")
	}

	// Steering joins the prompt that still waits on its permission.
	start(t, s, "C", "ask-claude-perm")
	r.wait(t, "the permission request", is(EventRequest, "C"))
	if err := s.Steer(context.Background(), "C", []Input{TextInput("one"), TextInput("two")}); err != nil {
		t.Fatalf("steer: %v\n%s", err, r.dump())
	}
	r.wait(t, "the steered reply", func(e Event) bool {
		return e.Type == EventText && e.TurnID == "C" && strings.Contains(e.Text, "one\ntwo")
	})
	mustEqual(t, "status", r.wait(t, "the end of C", is(EventDone, "C")).Status, "completed")
	// The request C left open is withdrawn as a denial, which this CLI answers with a
	// turn of its own: output that answers no prompt.
	r.wait(t, "the CLI's own turn", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "result" })

	// An interrupt ends the turn as stopped by the user, and withdraws its request.
	start(t, s, "D", "ask-claude-perm")
	r.wait(t, "the permission request", is(EventRequest, "D"))
	cause := turns.Cause{Kind: turns.CauseUser}
	must(t, s.Interrupt(context.Background(), "D", cause))
	done = r.wait(t, "the end of D", is(EventDone, "D"))
	mustEqual(t, "status", done.Status, "interrupted")
	mustEqual(t, "end", done.End.Kind, turns.EndAborted)
	mustEqual(t, "cause", done.End.Reason.Kind, turns.CauseUser)
	if len(s.Pending()) != 0 {
		t.Fatal("the interrupted turn left its request open")
	}
	if err := s.Steer(context.Background(), "D", []Input{TextInput("late")}); !errors.Is(err, ErrTurnEnded) {
		t.Fatalf("a steer after the end: %v", err)
	}
}

func TestClaudeShellReceiptKeepsOutputAndExitCode(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude.mjs"), OpenOptions{})
	start(t, s, "receipts", "raw-shell-receipts")
	mustEqual(t, "status", r.wait(t, "the end", is(EventDone, "receipts")).Status, "completed")
	shell, ok := r.find(func(e Event) bool { return e.Type == EventTool && e.Tool.ExitCode != nil && *e.Tool.ExitCode == 9 })
	if !ok {
		t.Fatalf("no shell receipt: %s", r.dump())
	}
	mustEqual(t, "status", shell.Tool.Status, "failed")
	mustEqual(t, "output", string(shell.Tool.Output), `{"stderr":"fixture standard error","stdout":"fixture standard output"}`)
}

// fake-claude-dead.mjs exits before it reads a prompt.
func TestClaudeThatDiesBeforeReadingFailsTheTurn(t *testing.T) {
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-dead.mjs"), OpenOptions{})
	time.Sleep(200 * time.Millisecond)
	err := s.Start(context.Background(), "A", []Input{TextInput("hello")}, "")
	if err == nil {
		done := r.wait(t, "the failure", is(EventDone, "A"))
		mustEqual(t, "code", done.Failure.Code, CodeExit)
		mustEqual(t, "end", done.End.Kind, turns.EndError)
	} else {
		mustEqual(t, "code", Classify(err, "").Code, CodeExit)
	}
	if !s.Dead() {
		t.Fatal("the session is not dead")
	}
	if err := s.Start(context.Background(), "B", []Input{TextInput("again")}, ""); err == nil {
		t.Fatal("a dead session took a turn")
	}
}

// fake-claude-lazy-init.mjs sends system/init only after the first message, like
// Claude Code 2.1.302, and echoes the id it resumes.
func TestClaudeLazyInitAndResume(t *testing.T) {
	cwd := t.TempDir()
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-lazy-init.mjs"), OpenOptions{Cwd: cwd})
	if s.NativeID() != "" {
		t.Fatal("the session has an id before its first message")
	}
	start(t, s, "A", "hello")
	r.wait(t, "the end", is(EventDone, "A"))
	id := r.wait(t, "the session id", is(EventSession, "")).NativeID
	mustEqual(t, "native id", s.NativeID(), id)
	mustEqual(t, "text", turnText(r, "A"), "ok: hello resume=none")
	must(t, s.Close(context.Background()))

	again, r2 := open(t, claudeRoute, fakeLaunch(t, "fake-claude-lazy-init.mjs"), OpenOptions{Cwd: cwd, ResumeID: id})
	mustEqual(t, "resumed id", again.NativeID(), id)
	start(t, again, "B", "back again")
	r2.wait(t, "the end", is(EventDone, "B"))
	mustEqual(t, "text", turnText(r2, "B"), "ok: back again resume="+id)
}

// fake-claude-flaky.mjs: resuming a conversation the CLI no longer has fails the
// way Claude Code 2.1.317 does.
func TestClaudeResumeOfAGoneConversation(t *testing.T) {
	state := filepath.Join(t.TempDir(), "runs")
	s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-flaky.mjs", state, "", "gone-1"), OpenOptions{ResumeID: "gone-1"})
	start(t, s, "A", "hello")
	done := r.wait(t, "the failure", is(EventDone, "A"))
	mustEqual(t, "code", done.Failure.Code, CodeExit)
	if !strings.Contains(done.Failure.Message, "no longer has this conversation") {
		t.Fatalf("failure %q", done.Failure.Message)
	}
	cs := s.native.(*claudeSession)
	if !cs.resumeLost() {
		t.Fatal("the lost conversation was not noted")
	}
}

// fake-claude-signed-out.mjs: an expired sign-in comes back as a synthetic message
// and an error result.
func TestClaudeSignInFailureIsTyped(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "signed-in")
	launch := fakeLaunch(t, "fake-claude-signed-out.mjs")
	launch.Env = map[string]string{"FAKE_SIGNED_IN": flag}
	s, r := open(t, claudeRoute, launch, OpenOptions{})
	start(t, s, "A", "hello")
	done := r.wait(t, "the failure", is(EventDone, "A"))
	mustEqual(t, "code", done.Failure.Code, CodeSignIn)
	if !strings.Contains(done.Failure.Message, "Sign in with: claude auth login") {
		t.Fatalf("no sign-in hint: %q", done.Failure.Message)
	}
	if trigger, ok := turns.FailoverTrigger(*done.Failure); !ok || trigger != turns.TriggerAuthentication {
		t.Fatalf("failover reads %v %v", trigger, ok)
	}
	if text := turnText(r, "A"); text != "" {
		t.Fatalf("the error text reached the answer: %q", text)
	}
	must(t, os.WriteFile(flag, []byte("yes"), 0o600))
	start(t, s, "B", "hello\nagain")
	mustEqual(t, "status", r.wait(t, "the reply", is(EventDone, "B")).Status, "completed")
	mustEqual(t, "text", turnText(r, "B"), "reply: again")
}

// fake-claude-record.mjs records its argv and what it read; a CLI whose help lists
// --append-system-prompt-file gets the instructions in a private file.
func TestClaudeLaunchArgumentsInstructionsAndCompaction(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record.jsonl")
	for _, knows := range []bool{false, true} {
		args := []string{"--record", record}
		if knows {
			args = append(args, "--knows-prompt-file")
		}
		_ = os.Remove(record)
		mcp := &MCP{URL: "http://127.0.0.1:28080/mcp", Token: "private-session-credential"}
		s, r := open(t, claudeRoute, fakeLaunch(t, "fake-claude-record.mjs", args...), OpenOptions{
			Instructions: "Team instructions", Preset: WorkspaceWrite, Model: "sonnet", MCP: mcp})
		start(t, s, "A", "please COMPACT")
		r.wait(t, "the end", is(EventDone, "A"))
		mustEqual(t, "compaction started", r.wait(t, "compaction", is(EventCompaction, "")).Compaction, "started")
		r.wait(t, "compaction completed", func(e Event) bool { return e.Type == EventCompaction && e.Compaction == "completed" })
		raw, err := os.ReadFile(record)
		must(t, err)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		var launch struct {
			Argv   []string `json:"argv"`
			File   *string  `json:"file"`
			System string   `json:"system"`
		}
		must(t, json.Unmarshal([]byte(lines[0]), &launch))
		mustEqual(t, "instructions", launch.System, "Team instructions")
		mustEqual(t, "file used", launch.File != nil, knows)
		if knows && strings.Contains(strings.Join(launch.Argv, " "), "Team instructions") {
			t.Fatal("the instructions are on the command line")
		}
		argv := strings.Join(launch.Argv, " ")
		for _, want := range []string{"--print", "--input-format stream-json", "--output-format stream-json", "--permission-mode acceptEdits",
			"--model sonnet", "--permission-prompt-tool stdio", "--disallowedTools CronCreate,", "--allowedTools mcp__godbot", `"Authorization":"Bearer private-session-credential"`} {
			if !strings.Contains(argv, want) {
				t.Fatalf("argv lacks %q: %s", want, argv)
			}
		}
		mustEqual(t, "user message", lines[1], `{"user":"please COMPACT"}`)
		must(t, s.Close(context.Background()))
		if knows {
			if _, err := os.Stat(*launch.File); !os.IsNotExist(err) {
				t.Fatalf("the instructions file outlived the process: %v", err)
			}
		}
	}
}

// godbot-child-tree.mjs starts a grandchild in the CLI's group and one in a group of
// its own; closing the session ends both, and only that session's tree.
func TestClaudeForceCloseEndsTheWholeTree(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "children.json")
	s, r := open(t, claudeRoute, Launch{Command: nodePath(t), Args: []string{fixture("godbot-child-tree.mjs"), pids}}, OpenOptions{})
	other, otherEvents := open(t, claudeRoute, fakeLaunch(t, "fake-claude.mjs"), OpenOptions{})
	start(t, s, "one", "ask-claude-perm")
	r.wait(t, "the permission request", is(EventRequest, "one"))
	raw, err := os.ReadFile(pids)
	must(t, err)
	var children []int
	must(t, json.Unmarshal(raw, &children))
	defer func() {
		for _, pid := range children {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	must(t, s.ForceClose(context.Background()))
	for _, pid := range children {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("process %d survived: %v", pid, err)
		}
	}
	done := r.wait(t, "the closed turn", is(EventDone, "one"))
	mustEqual(t, "code", done.End.Error.Code, CodeInterrupted)
	start(t, other, "healthy", "hello")
	mustEqual(t, "status", otherEvents.wait(t, "the other session", is(EventDone, "healthy")).Status, "completed")
}

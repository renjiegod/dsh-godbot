package host

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// A chat its terminal holds: a second terminal is refused, a turn waits until
// the terminal hands the chat back, and a host that stops ends the wait with an
// error instead of running the turn.
func TestTerminalLeaseHoldsTheChat(t *testing.T) {
	b := newBotTerminals(nil)
	claim, err := b.reserve("part")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserve("part"); err == nil || err.Error() != terminalOccupied {
		t.Fatalf("a second terminal on the chat: %v", err)
	}
	if !b.holds("part") || b.holds("other") {
		t.Fatal("holds reports the wrong chats")
	}
	if err := b.waitForChat(context.Background(), "other"); err != nil {
		t.Fatalf("a chat no terminal holds waited: %v", err)
	}
	released := make(chan error, 1)
	go func() { released <- b.waitForChat(context.Background(), "part") }()
	select {
	case err := <-released:
		t.Fatalf("the turn went on while the terminal held the chat: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	b.releaseClaim("part", claim)
	if err := <-released; err != nil {
		t.Fatalf("the turn after the handback: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	claim, _ = b.reserve("part")
	go func() { released <- b.waitForChat(ctx, "part") }()
	cancel()
	if err := <-released; err == nil {
		t.Fatal("a stopped turn kept waiting")
	}

	go func() { released <- b.waitForChat(context.Background(), "part") }()
	time.Sleep(20 * time.Millisecond)
	b.dispose()
	if err := <-released; err == nil {
		t.Fatal("the turn ran on while the host stopped")
	}
	if _, err := b.reserve("part"); err == nil {
		t.Fatal("a stopping host took a terminal")
	}
	_ = claim
}

// The terminal methods read the shared client's {args: {request}} and a script's
// {request} alike.
func TestTerminalArgs(t *testing.T) {
	for _, raw := range []string{`{"request":{"terminalId":"t1","cursor":5,"waitMs":100}}`, `{"args":{"request":{"terminalId":"t1","cursor":5,"waitMs":100}}}`} {
		req, err := terminalArgs(json.RawMessage(raw))
		if err != nil || req.TerminalID != "t1" || req.Cursor == nil || *req.Cursor != 5 || *req.WaitMs != 100 {
			t.Fatalf("%s: %+v %v", raw, req, err)
		}
	}
	if _, err := terminalArgs(json.RawMessage(`[1]`)); err == nil {
		t.Fatal("a list was read as a request")
	}
}

// The launch resumes the bound native session with the Bot's model, effort and
// the permission mode its preset stands for (terminal-launch.js).
func TestTerminalLaunchArguments(t *testing.T) {
	id := "0f8fad5b-d9cb-469f-a165-70867728950e"
	cases := []struct {
		lease terminalLease
		want  []string
	}{
		{terminalLease{route: "local-claude-code", nativeID: id, model: "default", preset: "workspace-write"},
			[]string{"--resume", id, "--permission-mode", "acceptEdits"}},
		{terminalLease{route: "local-codex-cli", nativeID: id, model: "gpt-5", effort: "high", preset: "danger-full-access"},
			[]string{"resume", id, "--no-daemon", "--model", "gpt-5", "-c", `model_reasoning_effort="high"`, "--sandbox", "danger-full-access", "--ask-for-approval", "never"}},
		{terminalLease{route: "local-antigravity", nativeID: id, preset: "danger-full-access"}, []string{"--conversation", id}},
	}
	for _, c := range cases {
		args, err := terminalArgsFor(&c.lease)
		if err != nil || len(args) != len(c.want) {
			t.Fatalf("%s: %q %v, want %q", c.lease.route, args, err, c.want)
		}
		for i := range args {
			if args[i] != c.want[i] {
				t.Fatalf("%s: %q, want %q", c.lease.route, args, c.want)
			}
		}
	}
	for _, lease := range []terminalLease{
		{route: "local-claude-code", nativeID: "not-a-uuid", preset: "workspace-write"},
		{route: "local-claude-code", nativeID: id, effort: "ultra", preset: "workspace-write"},
		{route: "local-claude-code", nativeID: id, model: "--evil", preset: "workspace-write"},
		{route: "local-gemini", nativeID: id, preset: "workspace-write"},
	} {
		if _, err := terminalArgsFor(&lease); err == nil {
			t.Fatalf("%+v was launched", lease)
		}
	}
}

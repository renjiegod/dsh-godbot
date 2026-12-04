package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// manualClock is a Clock the test moves by hand; due timers run in Advance.
type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*manualTimer
}

type manualTimer struct {
	clock   *manualClock
	at      time.Time
	f       func()
	stopped bool
}

func newManualClock() *manualClock { return &manualClock{now: time.Unix(1_800_000_000, 0)} }

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &manualTimer{clock: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *manualTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due []*manualTimer
		for _, t := range c.timers {
			if !t.stopped && !t.at.After(c.now) {
				due = append(due, t)
			}
		}
		sort.Slice(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
		for _, t := range due {
			t.stopped = true
		}
		c.mu.Unlock()
		if len(due) == 0 {
			return
		}
		for _, t := range due {
			t.f()
		}
	}
}

// runnerHarness runs a Runner whose routes start fixtures.
type runnerHarness struct {
	*Runner
	t       *testing.T
	mu      sync.Mutex
	events  map[string]*recorder
	records map[string][]Record
	clock   *manualClock
}

func newRunner(t *testing.T, launches map[string]Launch, configure func(*RunnerConfig)) *runnerHarness {
	h := &runnerHarness{t: t, events: map[string]*recorder{}, records: map[string][]Record{}, clock: newManualClock()}
	cfg := RunnerConfig{
		Clock: h.clock,
		LaunchFor: func(route string, account *Account) Launch {
			launch, ok := launches[route]
			if !ok {
				t.Errorf("no launch for %s", route)
			}
			launch.Account = account
			return launch
		},
		OnEvent: func(id string, e Event) { h.recorder(id).add(e) },
		OnRecord: func(id string, record Record) {
			h.mu.Lock()
			h.records[id] = append(h.records[id], record)
			h.mu.Unlock()
		},
	}
	if configure != nil {
		configure(&cfg)
	}
	h.Runner = NewRunner(cfg)
	t.Cleanup(func() { h.Shutdown(context.Background(), false) })
	return h
}

func (h *runnerHarness) recorder(id string) *recorder {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.events[id] == nil {
		h.events[id] = newRecorder()
	}
	return h.events[id]
}

func (h *runnerHarness) lastRecord(id string) Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.records[id]
	if len(list) == 0 {
		return Record{}
	}
	return list[len(list)-1]
}

func msg(id string, role llm.Role, text string) llm.Message {
	return llm.Message{ID: id, Role: role, Content: []llm.Block{llm.Text(text)}}
}

// run starts a turn and waits for its end.
func (h *runnerHarness) run(turn Turn) Event {
	h.t.Helper()
	if err := h.Start(context.Background(), turn); err != nil {
		h.t.Fatalf("start %s: %v", turn.TurnID, err)
	}
	return h.recorder(turn.SessionID).wait(h.t, "the end of "+turn.TurnID, is(EventDone, turn.TurnID))
}

func prompts(t *testing.T, state string) []string {
	t.Helper()
	raw, err := os.ReadFile(state + ".prompts")
	must(t, err)
	parts := strings.Split(strings.TrimSuffix(string(raw), "\n---\n"), "\n---\n")
	return parts
}

// What the CLI has read is not sent again; a new native session gets the
// conversation replayed.
func TestRunnerReplayThenDelta(t *testing.T) {
	state := filepath.Join(t.TempDir(), "runs")
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-flaky.mjs", state)}, nil)
	cwd := t.TempDir()
	base := Turn{SessionID: "bot-1", Route: claudeRoute, Cwd: cwd, Preset: WorkspaceWrite}
	first := base
	first.TurnID, first.Messages = "t1", []llm.Message{msg("m1", llm.RoleUser, "first")}
	mustEqual(t, "status", h.run(first).Status, "completed")
	record := h.lastRecord("bot-1")
	mustEqual(t, "handed", record.Handed, "m1")
	if !strings.HasPrefix(record.NativeID, "claude-") {
		t.Fatalf("record %+v", record)
	}
	second := base
	second.TurnID = "t2"
	second.Messages = []llm.Message{msg("m1", llm.RoleUser, "first"), msg("a1", llm.RoleAssistant, "ok"), msg("m2", llm.RoleUser, "second")}
	h.run(second)
	got := prompts(t, state)
	mustEqual(t, "replay", got[0], "The conversation so far (oldest first):\n\nUser: first")
	mustEqual(t, "delta", got[1], "second")
	mustEqual(t, "handed", h.lastRecord("bot-1").Handed, "m2")
}

// A resume of a conversation Claude Code no longer has starts over once in a new
// one, with the conversation replayed; the engine sees only the answer.
func TestRunnerResumeFallsBackToAReplay(t *testing.T) {
	state := filepath.Join(t.TempDir(), "runs")
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-flaky.mjs", state, "", "gone-1")}, nil)
	turn := Turn{SessionID: "bot-1", TurnID: "t3", Route: claudeRoute, Cwd: t.TempDir(), Record: Record{NativeID: "gone-1", Handed: "m2"},
		Messages: []llm.Message{msg("m1", llm.RoleUser, "first"), msg("a1", llm.RoleAssistant, "answer one"), msg("m2", llm.RoleUser, "second"),
			msg("a2", llm.RoleAssistant, "answer two"), msg("m3", llm.RoleUser, "third")}}
	done := h.run(turn)
	mustEqual(t, "status", done.Status, "completed")
	if n := len(h.recorder("bot-1").all(is(EventDone, ""))); n != 1 {
		t.Fatalf("%d ends", n)
	}
	got := prompts(t, state)
	mustEqual(t, "replay", got[len(got)-1], "The conversation so far (oldest first):\n\nUser: first\n\nYou: answer one\n\nUser: second\n\nYou: answer two\n\nUser: third")
	record := h.lastRecord("bot-1")
	if record.NativeID == "gone-1" || record.NativeID == "" || record.Handed != "m3" {
		t.Fatalf("record %+v", record)
	}
	if text := turnText(h.recorder("bot-1"), "t3"); !strings.HasSuffix(text, "resume=none") {
		t.Fatalf("the answer came from %q", text)
	}

	// A Codex thread the app-server no longer has is replaced by a new one, replayed.
	record2 := filepath.Join(t.TempDir(), "record.jsonl")
	codex := newRunner(t, map[string]Launch{codexRoute: fakeLaunch(t, "fake-codex.mjs", "--record", record2)}, nil)
	turn = Turn{SessionID: "bot-2", TurnID: "c1", Route: codexRoute, Cwd: t.TempDir(), Record: Record{NativeID: "missing", Handed: "m1"},
		Messages: []llm.Message{msg("m1", llm.RoleUser, "first"), msg("m2", llm.RoleUser, "second")}}
	codex.run(turn)
	if text := turnText(codex.recorder("bot-2"), "c1"); !strings.HasPrefix(text, "ok: The conversation so far (oldest first):") {
		t.Fatalf("no replay: %q", text)
	}
	if id := codex.lastRecord("bot-2").NativeID; id == "missing" || id == "" {
		t.Fatalf("thread %q", id)
	}
}

func TestReplayWindow(t *testing.T) {
	var messages []llm.Message
	for i := 0; i < 30; i++ {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		messages = append(messages, msg(fmt.Sprintf("m%d", i), role, fmt.Sprintf("message %d %s", i, strings.Repeat("x", 3000))))
	}
	messages = append(messages, llm.Message{ID: "ctx", Role: llm.RoleUser, Content: []llm.Block{llm.Text("Runtime context v1")}, Source: []byte(`{"kind":"runtime-context"}`)})
	messages = append(messages, msg("last", llm.RoleUser, "the latest "+strings.Repeat("y", 100)))
	blocks := renderReplay(context.Background(), messages, "Team instructions", nil)
	if len(blocks) != 1 {
		t.Fatalf("%d blocks", len(blocks))
	}
	text := blocks[0].Text
	if !strings.HasPrefix(text, "The team instructions for this conversation:\nTeam instructions\n\nRuntime context v1\n\nThe conversation so far (oldest first):") {
		t.Fatalf("head %q", text[:200])
	}
	// The latest message, then the eleven before it, each cut to 2,000 characters.
	entries := strings.Count(text, "\n\nUser: ") + strings.Count(text, "\n\nYou: ")
	mustEqual(t, "entries", entries, ReplayMessages)
	if !strings.Contains(text, "message 19 ") || strings.Contains(text, "message 18 ") || strings.Contains(text, strings.Repeat("x", 2001)) {
		t.Fatal("the replay window is wrong")
	}
	// A latest message past the byte limit comes whole and alone.
	messages[len(messages)-1] = msg("last", llm.RoleUser, "the latest "+strings.Repeat("y", 30000))
	text = renderReplay(context.Background(), messages, "", nil)[0].Text
	if !strings.HasSuffix(text, "User: the latest "+strings.Repeat("y", 30000)) || strings.Contains(text, "message 29") {
		t.Fatal("the latest message was cut or crowded")
	}
	delta := renderDelta(context.Background(), []llm.Message{
		{ID: "c", Role: llm.RoleUser, Content: []llm.Block{llm.Text("context now")}, Source: []byte(`{"kind":"runtime-context"}`)},
		{ID: "s", Role: llm.RoleUser, Content: []llm.Block{llm.Text("skills")}, Source: []byte(`{"kind":"skill-catalog"}`)},
		msg("u", llm.RoleUser, "hello"), msg("a", llm.RoleAssistant, "not sent"),
	}, nil)
	mustEqual(t, "delta", jsonOf(delta), `[{"type":"text","text":"context now\n\nhello"}]`)
}

// SEM-APR-008 (semantics_test.go): the preset answers first; otherwise the request surfaces, a user
// message never answers it, and only {"decision":"allow"} allows.
func approvalsFromThePresetFirst(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude.mjs"), acpRoute: fakeLaunch(t, "fake-acp.mjs")}, nil)
	cwd := t.TempDir()
	for _, c := range []struct {
		preset Preset
		want   string
	}{{DangerFullAccess, `perm:{"behavior":"allow"`}, {ReadOnly, `perm:{"behavior":"deny"`}} {
		id := "claude-" + string(c.preset)
		h.run(Turn{SessionID: id, TurnID: "t", Route: claudeRoute, Cwd: cwd, Preset: c.preset, Messages: []llm.Message{msg("m", llm.RoleUser, "ask-claude-perm")}})
		if text := turnText(h.recorder(id), "t"); !strings.HasPrefix(text, c.want) {
			t.Fatalf("%s: %q", c.preset, text)
		}
		if requests := h.recorder(id).all(is(EventRequest, "")); len(requests) != 0 {
			t.Fatalf("%s asked the user", c.preset)
		}
	}

	// Workspace write asks; the user's message waits behind the card.
	for _, c := range []struct{ result, want string }{{"yes, go ahead", "denied"}, {`{"decision":"deny"}`, "denied"}, {`{"decision":"allow"}`, "allowed via allow-once"}} {
		id := "acp-" + c.want + c.result
		ask := Turn{SessionID: id, TurnID: "t", Route: acpRoute, Cwd: cwd, Preset: WorkspaceWrite, Messages: []llm.Message{msg("m", llm.RoleUser, "ask-permission")}}
		must(t, h.Start(context.Background(), ask))
		request := h.recorder(id).wait(t, "the card", is(EventRequest, "t")).Request
		must(t, h.Steer(context.Background(), id, []Input{TextInput("follow-up while the card is open")}))
		if pending := h.Pending(id); len(pending) != 1 || pending[0].ID != request.ID {
			t.Fatalf("the user's message answered the card: %v", pending)
		}
		must(t, h.Approve(context.Background(), id, request.ID, c.result, false))
		done := h.recorder(id).wait(t, "the end", is(EventDone, "t"))
		mustEqual(t, "status", done.Status, "completed")
		text := turnText(h.recorder(id), "t")
		if !strings.Contains(text, c.want) || !strings.HasSuffix(text, "ok: follow-up while the card is open") {
			t.Fatalf("%s: %q", c.result, text)
		}
		if !errors.Is(h.Approve(context.Background(), id, request.ID, `{"decision":"allow"}`, false), ErrInteractionEnded) {
			t.Fatal("a settled card was answered again")
		}
	}
}

// Idle processes leave after 10 minutes, after 2 hours while background tasks run;
// the native session is resumed by the next turn.
func TestRunnerIdleReaping(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude.mjs")}, nil)
	cwd := t.TempDir()
	turn := Turn{SessionID: "bot", TurnID: "t1", Route: claudeRoute, Cwd: cwd, Messages: []llm.Message{msg("m1", llm.RoleUser, "hello")}}
	h.run(turn)
	native := h.lastRecord("bot").NativeID
	pid := h.session("bot").native.(*claudeSession).proc.pid
	h.clock.Advance(9 * time.Minute)
	if !h.Live("bot") {
		t.Fatal("closed before the idle limit")
	}
	h.clock.Advance(time.Minute)
	if h.Live("bot") {
		t.Fatal("still open after the idle limit")
	}
	turn.TurnID = "t2"
	turn.Messages = append(turn.Messages, msg("a1", llm.RoleAssistant, "ok"), msg("m2", llm.RoleUser, "again"))
	h.run(turn)
	mustEqual(t, "resumed", h.lastRecord("bot").NativeID, native)
	if h.session("bot").native.(*claudeSession).proc.pid == pid {
		t.Fatal("the closed process came back")
	}
	mustEqual(t, "delta after resume", turnText(h.recorder("bot"), "t2"), "ok: again")

	// A background task keeps its process past the idle limit, up to two hours.
	tasks := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-turns.mjs")}, nil)
	tasks.run(Turn{SessionID: "bg", TurnID: "t", Route: claudeRoute, Cwd: cwd, Messages: []llm.Message{msg("m", llm.RoleUser, "TASK")}})
	deadline := time.Now().Add(5 * time.Second)
	for len(tasks.BackgroundTasks("bg")) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	tasks.clock.Advance(10 * time.Minute)
	if !tasks.Live("bg") {
		t.Fatal("a process with a background task was reaped at 10 minutes")
	}
	tasks.clock.Advance(100 * time.Minute)
	if !tasks.Live("bg") {
		t.Fatal("reaped before two hours")
	}
	tasks.clock.Advance(10 * time.Minute)
	if tasks.Live("bg") {
		t.Fatal("a quiet process outlived two hours")
	}
}

// A turn whose CLI says nothing for the stall limit, or runs past the timeout,
// fails with TIMEOUT; a request waiting on a person is not a stall.
func TestRunnerStallAndTimeout(t *testing.T) {
	state := filepath.Join(t.TempDir(), "acp.json")
	h := newRunner(t, map[string]Launch{acpRoute: fakeLaunch(t, "fake-acp.mjs", "--state-file="+state), codexRoute: fakeLaunch(t, "fake-codex.mjs")},
		func(c *RunnerConfig) { c.Stall = time.Minute; c.TurnTimeout = 10 * time.Minute })
	cwd := t.TempDir()
	must(t, h.Start(context.Background(), Turn{SessionID: "acp", TurnID: "t1", Route: acpRoute, Cwd: cwd, Messages: []llm.Message{msg("m1", llm.RoleUser, "hang")}}))
	time.Sleep(100 * time.Millisecond)
	h.clock.Advance(time.Minute)
	done := h.recorder("acp").wait(t, "the stalled end", is(EventDone, "t1"))
	mustEqual(t, "code", done.End.Error.Code, llm.CodeTimeout)
	if trigger, ok := turns.FailoverTrigger(*done.End.Error); !ok || trigger != turns.TriggerTimeout {
		t.Fatalf("failover reads %v", trigger)
	}
	native := h.lastRecord("acp").NativeID

	must(t, h.Start(context.Background(), Turn{SessionID: "acp", TurnID: "t2", Route: acpRoute, Cwd: cwd,
		Messages: []llm.Message{msg("m1", llm.RoleUser, "hang"), msg("m2", llm.RoleUser, "ask-permission")}}))
	request := h.recorder("acp").wait(t, "the card", is(EventRequest, "t2")).Request
	mustEqual(t, "resumed", h.lastRecord("acp").NativeID, native)
	h.clock.Advance(5 * time.Minute)
	if _, ended := h.recorder("acp").find(is(EventDone, "t2")); ended {
		t.Fatal("a turn waiting on a person stalled")
	}
	must(t, h.Approve(context.Background(), "acp", request.ID, `{"decision":"allow"}`, false))
	mustEqual(t, "status", h.recorder("acp").wait(t, "the end", is(EventDone, "t2")).Status, "completed")

	must(t, h.Start(context.Background(), Turn{SessionID: "codex", TurnID: "t", Route: codexRoute, Cwd: cwd, Messages: []llm.Message{msg("m", llm.RoleUser, "hold")}}))
	h.recorder("codex").wait(t, "the accepted turn", is(EventAccepted, "t"))
	// The CLI keeps talking, so it does not stall; the timeout still applies.
	for i := 0; ; i++ {
		if _, ended := h.recorder("codex").find(is(EventDone, "t")); ended || i > 20 {
			break
		}
		must(t, h.Steer(context.Background(), "codex", []Input{TextInput(fmt.Sprintf("progress %d", i))}))
		h.recorder("codex").wait(t, "the steer", func(e Event) bool { return e.Type == EventText && e.Text == fmt.Sprintf("steered: progress %d", i) })
		h.clock.Advance(59 * time.Second)
	}
	done = h.recorder("codex").wait(t, "the end", is(EventDone, "t"))
	mustEqual(t, "code", done.End.Error.Code, llm.CodeTimeout)
	if !strings.Contains(done.End.Error.Message, "ran past 10m0s") {
		t.Fatalf("message %q", done.End.Error.Message)
	}
}

func TestRunnerStallSuspendsWhileToolsRun(t *testing.T) {
	h := newRunner(t, map[string]Launch{codexRoute: fakeLaunch(t, "fake-codex.mjs")},
		func(c *RunnerConfig) { c.Stall = ReplyStall })
	ctx := t.Context()
	must(t, h.Start(ctx, Turn{SessionID: "bot", TurnID: "turn", Route: codexRoute, Cwd: t.TempDir(),
		Messages: []llm.Message{msg("m", llm.RoleUser, "hold")}}))
	h.recorder("bot").wait(t, "the accepted turn", is(EventAccepted, "turn"))
	lv := h.get("bot")
	reg := func(status string) {
		h.handle(lv, h.genOf(lv), Event{Type: EventTool, TurnID: "turn", Tool: &ToolEvent{ID: "call", Status: status}})
	}
	reg("running")
	h.clock.Advance(2 * ReplyStall)
	release := h.holdStall("bot")
	reg("completed")
	h.clock.Advance(2 * ReplyStall)
	if _, ended := h.recorder("bot").find(is(EventDone, "turn")); ended {
		t.Fatal("the watchdog fired while a tool was running")
	}
	release()
	h.clock.Advance(ReplyStall)
	done := h.recorder("bot").wait(t, "the timeout after the tool", is(EventDone, "turn"))
	if done.End == nil || done.End.Error == nil || done.End.Error.Code != llm.CodeTimeout {
		t.Fatalf("done = %+v", done)
	}
}

// SEM-APR-010 (semantics_test.go): narrowing full access closes the native session.
func closesASessionWhosePermissionsNarrow(t *testing.T) {
	state := filepath.Join(t.TempDir(), "acp.json")
	h := newRunner(t, map[string]Launch{acpRoute: fakeLaunch(t, "fake-acp.mjs", "--state-file="+state)}, nil)
	cwd := t.TempDir()
	must(t, h.Start(context.Background(), Turn{SessionID: "bot", TurnID: "t1", Route: acpRoute, Cwd: cwd, Preset: DangerFullAccess,
		Messages: []llm.Message{msg("m1", llm.RoleUser, "hang")}}))
	time.Sleep(100 * time.Millisecond)
	h.SetPreset(context.Background(), "bot", DangerFullAccess)
	if !h.Live("bot") {
		t.Fatal("an unchanged preset closed the session")
	}
	h.SetPreset(context.Background(), "bot", WorkspaceWrite)
	done := h.recorder("bot").wait(t, "the closed turn", is(EventDone, "t1"))
	mustEqual(t, "message", done.End.Error.Message, TextPermissionsNarrow)
	mustEqual(t, "code", done.End.Error.Code, CodeInterrupted)
	if h.Live("bot") {
		t.Fatal("the session stayed open")
	}
	h.run(Turn{SessionID: "bot", TurnID: "t2", Route: acpRoute, Cwd: cwd, Preset: WorkspaceWrite,
		Messages: []llm.Message{msg("m1", llm.RoleUser, "hang"), msg("m2", llm.RoleUser, "show-mode")}})
	mustEqual(t, "mode", turnText(h.recorder("bot"), "t2"), "mode: accept-edits; refused: 0")
}

// SEM-INBOX-005 (semantics_test.go): a Codex steer joins the live native turn; a refused one
// is not lost but goes to a turn of its own.
func codexNativeSteer(t *testing.T) {
	h := newRunner(t, map[string]Launch{codexRoute: fakeLaunch(t, "fake-codex.mjs")}, nil)
	cwd := t.TempDir()
	must(t, h.Start(context.Background(), Turn{SessionID: "bot", TurnID: "t1", Route: codexRoute, Cwd: cwd, Messages: []llm.Message{msg("m1", llm.RoleUser, "hold")}}))
	h.recorder("bot").wait(t, "the accepted turn", is(EventAccepted, "t1"))
	must(t, h.Steer(context.Background(), "bot", []Input{TextInput("revision")}))
	h.recorder("bot").wait(t, "the steer in the same turn", func(e Event) bool { return e.Type == EventText && e.TurnID == "t1" && e.Text == "steered: revision" })
	must(t, h.Stop(context.Background(), "bot", turns.Cause{Kind: turns.CauseUser}))
	mustEqual(t, "end", h.recorder("bot").wait(t, "the end", is(EventDone, "t1")).End.Kind, turns.EndAborted)

	messages := []llm.Message{msg("m1", llm.RoleUser, "hold"), msg("m2", llm.RoleUser, "hold")}
	must(t, h.Start(context.Background(), Turn{SessionID: "bot", TurnID: "t2", Route: codexRoute, Cwd: cwd, Messages: messages}))
	h.recorder("bot").wait(t, "the accepted turn", is(EventAccepted, "t2"))
	if err := h.Steer(context.Background(), "bot", []Input{TextInput("race")}); !errors.Is(err, ErrSteerRefused) {
		t.Fatalf("refused steer: %v", err)
	}
	h.recorder("bot").wait(t, "the end", is(EventDone, "t2"))
	h.run(Turn{SessionID: "bot", TurnID: "t3", Route: codexRoute, Cwd: cwd, Messages: append(messages, msg("m3", llm.RoleUser, "race"))})
	mustEqual(t, "the refused input in a turn of its own", turnText(h.recorder("bot"), "t3"), "ok: race effort=none")
}

// What Claude Code says in a turn of its own is kept for a background turn and
// sent nowhere; a stop drops it.
func TestRunnerBackgroundReplies(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-turns.mjs")}, nil)
	cwd := t.TempDir()
	turn := Turn{SessionID: "bot", TurnID: "t1", Route: claudeRoute, Cwd: cwd, Messages: []llm.Message{msg("m1", llm.RoleUser, "BACKGROUND 200 SLOW")}}
	h.run(turn)
	r := h.recorder("bot")
	r.wait(t, "the CLI's own words", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "text" })
	if !h.BackgroundTurn("bot") {
		t.Fatal("no record of the CLI's own turn while it runs")
	}
	if _, ok := h.TakeBackground("bot"); ok {
		t.Fatal("a reply was taken while the CLI still spoke")
	}
	r.wait(t, "its end", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "result" })
	if h.BackgroundTurn("bot") {
		t.Fatal("the record outlived the CLI's own turn")
	}
	reply, ok := h.TakeBackground("bot")
	if !ok || reply != "autonomous: the background task finished" {
		t.Fatalf("reply %q %v", reply, ok)
	}
	mustEqual(t, "handed", h.lastRecord("bot").Handed, "m1")

	turn.TurnID = "t2"
	turn.Messages = append(turn.Messages, msg("a1", llm.RoleAssistant, "started"), msg("m2", llm.RoleUser, "BACKGROUND 100 SLOW"))
	from := r.count()
	h.run(turn)
	r.waitFrom(t, from, "the CLI's own words again", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "text" })
	must(t, h.Stop(context.Background(), "bot", turns.Cause{Kind: turns.CauseUser}))
	if h.BackgroundTurn("bot") {
		t.Fatal("the stopped turn kept its record")
	}
	r.waitFrom(t, from, "the stopped turn's end", func(e Event) bool { return e.Type == EventBackground && e.Background.Of == "result" })
	if reply, ok := h.TakeBackground("bot"); ok {
		t.Fatalf("the stopped CLI's words were kept: %q", reply)
	}
}

// SEM-SUB-006 (semantics_test.go): a listed task's output and stop; stale once it ends.
func backgroundTaskOutputAndStop(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-turns.mjs")}, nil)
	h.run(Turn{SessionID: "bot", TurnID: "t", Route: claudeRoute, Cwd: t.TempDir(), Messages: []llm.Message{msg("m", llm.RoleUser, "MONITOR")}})
	var task BackgroundTask
	deadline := time.Now().Add(5 * time.Second)
	for {
		if listed := h.BackgroundTasks("bot"); len(listed) == 1 && listed[0].Command != "" {
			task = listed[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no task listed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	mustEqual(t, "kind", task.Kind, "monitor")
	mustEqual(t, "command", task.Command, "gh run watch 42 --exit-status")
	time.Sleep(250 * time.Millisecond)
	out, err := h.TaskOutput(context.Background(), "bot", task.ID)
	must(t, err)
	if !strings.Contains(out.Output, "line 1") {
		t.Fatalf("output %+v", out)
	}
	must(t, h.StopTask(context.Background(), "bot", task.ID))
	for deadline := time.Now().Add(5 * time.Second); len(h.BackgroundTasks("bot")) > 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := h.TaskOutput(context.Background(), "bot", task.ID); !errors.Is(err, ErrTaskEnded) || err.Error() != "That background task has ended" {
		t.Fatalf("output of an ended task: %v", err)
	}
	if err := h.StopTask(context.Background(), "bot", task.ID); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("stop of an ended task: %v", err)
	}
}

// A CLI that condenses its own context: the Runner counts it and keeps the use.
func TestRunnerCountsTheCLIsOwnCompaction(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record.jsonl")
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-record.mjs", "--record", record), codexRoute: fakeLaunch(t, "fake-codex.mjs")}, nil)
	cwd := t.TempDir()
	h.run(Turn{SessionID: "claude", TurnID: "t", Route: claudeRoute, Cwd: cwd, Messages: []llm.Message{msg("m", llm.RoleUser, "COMPACT")}})
	mustEqual(t, "claude compactions", h.Context("claude").Compactions, 1)
	h.run(Turn{SessionID: "codex", TurnID: "t", Route: codexRoute, Cwd: cwd, Messages: []llm.Message{msg("m", llm.RoleUser, "self-compact")}})
	state := h.Context("codex")
	if state.Compactions != 1 || state.Used != 29800 || state.Size != 475000 {
		t.Fatalf("codex context %+v", state)
	}
}

// A Claude Code that dies before it reads its prompt leaves the prompt unread.
func TestRunnerRollsBackAnUnreadPrompt(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude-dead.mjs")}, nil)
	turn := Turn{SessionID: "bot", TurnID: "t", Route: claudeRoute, Cwd: t.TempDir(), Record: Record{NativeID: "11111111-1111-1111-1111-111111111111", Handed: "m1"},
		Messages: []llm.Message{msg("m1", llm.RoleUser, "first"), msg("m2", llm.RoleUser, "second")}}
	err := h.Start(context.Background(), turn)
	if err == nil {
		done := h.recorder("bot").wait(t, "the failure", is(EventDone, "t"))
		mustEqual(t, "code", done.Failure.Code, CodeExit)
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.lastRecord("bot").Handed != "m1" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	mustEqual(t, "handed", h.lastRecord("bot").Handed, "m1")
}

// A model or thinking level that changes between turns applies to the live
// session: Claude Code takes set_model and the effort flag setting, Codex its
// thread settings, and the conversation stays in the same process.
func TestRunnerRetunesALiveSession(t *testing.T) {
	h := newRunner(t, map[string]Launch{claudeRoute: fakeLaunch(t, "fake-claude.mjs"), codexRoute: fakeLaunch(t, "fake-codex.mjs")}, nil)
	cwd := t.TempDir()
	turn := Turn{SessionID: "claude", TurnID: "t1", Route: claudeRoute, Model: "sonnet", Effort: "low", Cwd: cwd, Messages: []llm.Message{msg("m1", llm.RoleUser, "first")}}
	h.run(turn)
	session := h.session("claude")
	settings := func() string {
		cs, ok := nativeOf[*claudeSession](h.session("claude"))
		if !ok {
			t.Fatal("no Claude session")
		}
		raw, err := cs.control(context.Background(), map[string]any{"subtype": "get_settings"})
		must(t, err)
		return string(raw)
	}
	if got := settings(); !strings.Contains(got, `"model":"sonnet"`) || !strings.Contains(got, `"effort":"low"`) {
		t.Fatalf("settings after the first turn: %s", got)
	}
	turn.TurnID, turn.Model, turn.Effort = "t2", "unreasoned", "max"
	turn.Messages = append(turn.Messages, msg("a1", llm.RoleAssistant, "ok"), msg("m2", llm.RoleUser, "second"))
	h.run(turn)
	if h.session("claude") != session {
		t.Fatal("the model change reopened the session")
	}
	if got := settings(); !strings.Contains(got, `"model":"unreasoned"`) {
		t.Fatalf("settings after the switch: %s", got)
	}
	mustEqual(t, "record model", h.lastRecord("claude").Model, "unreasoned")

	codex := Turn{SessionID: "codex", TurnID: "c1", Route: codexRoute, Model: "gpt-5.1-codex", Cwd: cwd, Messages: []llm.Message{msg("n1", llm.RoleUser, "show-thread")}}
	h.run(codex)
	thread := h.session("codex")
	codex.TurnID, codex.Model = "c2", "gpt-next"
	codex.Messages = append(codex.Messages, msg("b1", llm.RoleAssistant, "ok"), msg("n2", llm.RoleUser, "next"))
	h.run(codex)
	if h.session("codex") != thread {
		t.Fatal("the model change reopened the Codex thread")
	}
	ct, _ := nativeOf[*codexThread](thread)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ct.proto.mu.Lock()
		model := ct.model
		ct.proto.mu.Unlock()
		if model == "gpt-next" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the thread runs %q", model)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

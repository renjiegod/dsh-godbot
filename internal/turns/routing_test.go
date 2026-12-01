package turns

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

type relayed struct {
	source Source
	text   string
}

// relays lists the relay messages a session read, with role.
func relays(events []session.Event, role string) []relayed {
	var out []relayed
	for _, event := range events {
		if event.Type != session.TypeUserMessage {
			continue
		}
		m := userMessageOf(event)
		if s := sourceOf(m); s.relay() && (role == "" || s.Role == role) {
			out = append(out, relayed{s, textOf(m.Content)})
		}
	}
	return out
}

func main(b *Bot) { b.Main = true }

func testStopChatDropsQueued(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "work")
	h.wait(entered)
	h.prompt(b, "D")
	stopped, err := h.e.StopChat(t.Context(), "B", "")
	if err != nil || !stopped {
		t.Fatalf("stop-chat: %v %v", stopped, err)
	}
	h.settle()
	events := h.events(b)
	if outcome, _ := OutcomeOf(lastEnd(t, events)); outcome != (Outcome{Status: "stopped", Cause: "user"}) {
		t.Fatalf("outcome %+v", outcome)
	}
	if turnCount(events) != 1 || slices.Contains(userTexts(events), "D") {
		t.Fatal("the queued message ran")
	}
	if !slices.ContainsFunc(splices(events), func(s spliceData) bool { return s.Outcome == "canceled" && s.Target == NextTurn && s.RemovedCount == 1 }) {
		t.Fatal("D was not discarded")
	}
	doc, err := h.journal.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Inputs[b]) != 0 || len(h.e.Inflight().Inputs[b]) != 0 {
		t.Fatalf("D is still noted: %+v", doc.Inputs)
	}
	if got := h.hooks.called("StopBotInbox"); len(got) != 1 || got[0] != "StopBotInbox B "+b {
		t.Fatalf("inbox rows: %v", got)
	}
}

func testStopChatResult(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	c := h.bot("C", "Cy")
	if stopped, _ := h.e.StopChat(t.Context(), "B", c); stopped || len(h.hooks.called("StopBotInbox")) != 0 {
		t.Fatal("stop-chat acted on another Bot's chat")
	}
	h.hooks.stopped = true
	if stopped, _ := h.e.StopChat(t.Context(), "B", ""); !stopped {
		t.Fatal("stopping inbox rows did not count")
	}
	if len(h.events(b)) != 0 || h.e.Running(b) {
		t.Fatal("stop-chat cancelled without a running turn")
	}
}

func testStopBotTool(t *testing.T) {
	h := newHarness(t)
	h.start()
	m := h.bot("M", "Main", main)
	w := h.bot("W", "Worker")
	stop := func(caller, name string) (string, error) {
		return h.e.StopBot(t.Context(), StopBotRequest{CallerSession: caller, Bot: name, Reason: "that is dangerous"})
	}
	for _, row := range []struct{ caller, name, want string }{
		{w, "Main", "Only a Main Bot can stop other Bots."},
		{m, "Main", "You cannot stop yourself."},
		{m, "Nobody", "No Bot named Nobody. Team: Main, Worker"},
		{m, "Worker", "Worker is not running right now, so there is nothing to stop. Use message_bot to reach it."},
	} {
		if _, err := stop(row.caller, row.name); err == nil || err.Error() != row.want {
			t.Errorf("stop_bot %s from %s: %v", row.name, row.caller, err)
		}
	}
	entered := make(chan struct{}, 1)
	h.exec.script(w, hold(entered, nil), say("acknowledged"))
	h.prompt(w, "deploy")
	h.wait(entered)
	said, err := stop(m, "Worker")
	if err != nil || said != "Stopped Worker in its own chat. It is told why in a new turn, whose reply comes back to you." {
		t.Fatalf("stop_bot: %q %v", said, err)
	}
	h.settle()
	if outcome, _ := OutcomeOf(turnEnds(h.turn(w, 1))[0]); outcome.Status != "stopped" || outcome.Cause != ReasonStopped {
		t.Fatalf("outcome %+v", outcome)
	}
	notice := relays(h.turn(w, 2), "stopped")
	if len(notice) != 1 || notice[0].text != "[Stopped by Main]\nthat is dangerous" {
		t.Fatalf("notice %+v", notice)
	}
	back := relays(h.events(m), "reply")
	if len(back) != 1 || back[0].source.ReplyTo != notice[0].source.ExchangeID || back[0].text != "[Reply from Worker]\nacknowledged" {
		t.Fatalf("reply %+v", back)
	}
	if got := h.hooks.called("StopBotInbox"); len(got) != 1 || got[0] != "StopBotInbox W "+w {
		t.Fatalf("inbox rows: %v", got)
	}
}

func testSteerCut(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil), say("answer after the steer"))
	x := h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "please look"})
	h.wait(entered)
	h.steer(b, "change of plan")
	h.settle()
	end := turnEnds(h.turn(b, 1))[0]
	if outcome, _ := OutcomeOf(end); outcome != (Outcome{Status: "interrupted", Cause: "steered"}) {
		t.Fatalf("the cut turn ended %+v", end)
	}
	if got := userTexts(h.turn(b, 2)); len(got) != 1 || got[0] != "change of plan" {
		t.Fatalf("turn 2 read %v", got)
	}
	back := relays(h.events(a), "reply")
	if len(back) != 1 || back[0].source.ReplyTo != x || back[0].text != "[Reply from Bea]\nanswer after the steer" {
		t.Fatalf("replies %+v", back)
	}
	mustEqual(t, "hidden turns", h.team.hidden(b), []int64{1})
}

func testNoSteerCut(t *testing.T) {
	check := func(t *testing.T, h *harness, id string, first stepFunc, entered chan struct{}, release chan struct{}) {
		h.exec.script(id, first)
		h.prompt(id, "work")
		h.wait(entered)
		h.steer(id, "S")
		close(release)
		h.settle()
		events := h.events(id)
		if turnCount(events) != 1 || lastEnd(t, events).Kind != EndCompleted {
			t.Fatalf("the steer cut the turn: %v", turnEnds(events))
		}
		mustEqual(t, "steps", stepInputs(h.turn(id, 1)), [][]string{{"work"}, {"S"}})
	}
	t.Run("running tool", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		check(t, h, b, tool(entered, release), entered, release)
	})
	t.Run("group member", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.bot("B", "Bea")
		h.session("g")
		h.team.setOwner("g", Owner{Kind: GroupMember, BotID: "B", RoomID: "R", RoomName: "Room"})
		entered, release := make(chan struct{}, 1), make(chan struct{})
		check(t, h, "g", hold(entered, release), entered, release)
	})
	t.Run("switching part", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea")
		h.hooks.switch_["B"] = true
		entered, release := make(chan struct{}, 1), make(chan struct{})
		check(t, h, b, hold(entered, release), entered, release)
	})
}

// request sends a message_bot request from A's chat to B.
func (h *harness) request(from, fromChat, to, text string) string {
	return h.deliver(Delivery{From: from, FromPart: fromChat, To: to, Role: "request", Text: text})
}

func testReplyToSender(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.exec.script(b, say("T"))
	x := h.request("A", a, "B", "question")
	h.settle()
	back := relays(h.events(a), "reply")
	if len(back) != 1 || back[0].source.ReplyTo != x || back[0].text != "[Reply from Bea]\nT" {
		t.Fatalf("replies %+v", back)
	}
	mustEqual(t, "hidden turns", h.team.hidden(b), []int64{1})
}

func testFailureNotice(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.exec.script(b, fail(llm.Failure{Code: "SERVER", Status: 503, Message: "upstream down"}))
	h.request("A", a, "B", "question")
	h.settle()
	back := relays(h.events(a), "reply")
	want := "[Reply from Bea]\nBea could not answer your message: its model call failed (SERVER 503: upstream down). Tell the user if it matters; do not retry right away."
	if len(back) != 1 || back[0].text != want {
		t.Fatalf("replies %+v", back)
	}
	if record := h.e.BotState("B").Failures[b]; record.Code != "SERVER" || record.Turn != 1 || record.Status != 503 {
		t.Fatalf("failure record %+v", record)
	}
}

func testStoppedWithoutText(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.request("A", a, "B", "question")
	h.wait(entered)
	if _, err := h.e.StopChat(t.Context(), "B", ""); err != nil {
		t.Fatal(err)
	}
	h.settle()
	back := relays(h.events(a), "reply")
	if len(back) != 1 || back[0].text != "[Reply from Bea]\nBea was stopped before it could answer your message." {
		t.Fatalf("replies %+v", back)
	}
}

func testCompletedWithoutText(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.exec.script(b, say(""))
	h.request("A", a, "B", "question")
	h.settle()
	if back := relays(h.events(a), ""); len(back) != 0 {
		t.Fatalf("a turn without text replied: %+v", back)
	}
}

func testAudienceUser(t *testing.T) {
	for _, inbox := range []bool{false, true} {
		t.Run(map[bool]string{false: "relay", true: "inbox row"}[inbox], func(t *testing.T) {
			h := newHarness(t)
			h.start()
			a := h.bot("A", "Ann")
			b := h.bot("B", "Bea")
			h.exec.script(b, say("answer for the user"))
			if inbox {
				h.hooks.inboxHas["x"] = true
			}
			h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Audience: "user", Text: "tell the user", ExchangeID: "x"})
			h.settle()
			if len(h.team.hidden(b)) != 0 {
				t.Fatal("a turn that answers the user was hidden")
			}
			if back := relays(h.events(a), ""); len(back) != 0 {
				t.Fatalf("the sender got %+v", back)
			}
			if got := h.hooks.called("InboxFinishVisible"); inbox != (len(got) == 1) {
				t.Fatalf("inbox row: %v", got)
			}
		})
	}
}

func testJoinedRedelivered(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	c := h.bot("C", "Cy")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(b, tool(entered, release), say("T1"), say("T2"))
	h.prompt(b, "the user's work")
	h.wait(entered)
	x := h.deliver(Delivery{From: "C", FromPart: c, To: "B", Role: "request", Text: "R", Steer: true})
	close(release)
	h.settle()
	mustEqual(t, "turn 1 steps", stepInputs(h.turn(b, 1)), [][]string{{"the user's work"}, {"[Message from Cy]\nR"}})
	again := relays(h.turn(b, 2), "request")
	if len(again) != 1 || again[0].source.ExchangeID != x || !again[0].source.Deferred ||
		again[0].text != "[Message from Cy · you read it during your last task; answer it now]\nR" {
		t.Fatalf("turn 2 read %+v", again)
	}
	back := relays(h.events(c), "reply")
	if len(back) != 1 || back[0].source.ReplyTo != x || back[0].text != "[Reply from Bea]\nT2" {
		t.Fatalf("replies %+v", back)
	}
}

func testJoinedOnFailure(t *testing.T) {
	t.Run("request", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea")
		c := h.bot("C", "Cy")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		h.exec.script(b, tool(entered, release), fail(llm.Failure{Code: "SERVER", Message: "down"}))
		h.prompt(b, "work")
		h.wait(entered)
		h.deliver(Delivery{From: "C", FromPart: c, To: "B", Role: "request", Text: "R", Steer: true})
		close(release)
		h.settle()
		if turnCount(h.events(b)) != 1 {
			t.Fatal("a failed turn re-delivered its joined request")
		}
		back := relays(h.events(c), "reply")
		if len(back) != 1 || !strings.Contains(back[0].text, "Bea could not answer your message: its model call failed (SERVER: down)") {
			t.Fatalf("replies %+v", back)
		}
	})
	t.Run("group call", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.bot("B", "Bea")
		h.session("g")
		h.team.setOwner("g", Owner{Kind: GroupMember, BotID: "B", RoomID: "R", RoomName: "Room"})
		entered, release := make(chan struct{}, 1), make(chan struct{})
		h.exec.script("g", tool(entered, release), fail(llm.Failure{Code: "SERVER", Message: "down"}))
		h.prompt("g", "work")
		h.wait(entered)
		h.deliver(Delivery{To: "B", SessionID: "g", Role: "room", RoomID: "R", Text: "call 1", ExchangeID: "call-1", Steer: true})
		h.deliver(Delivery{To: "B", SessionID: "g", Role: "room", RoomID: "R", Text: "call 2", ExchangeID: "call-2", Steer: true})
		h.e.mu.Lock()
		h.e.subs.stoppedRoomTurns["call-2"] = true
		h.e.mu.Unlock()
		close(release)
		h.settle()
		got := h.hooks.called("LateRoomFailure")
		if !slices.Contains(got, "LateRoomFailure g call-1 SERVER") || slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, "call-2") }) {
			t.Fatalf("group failures %v", got)
		}
	})
}

func testLaterResults(t *testing.T) {
	t.Run("same part", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		a := h.bot("A", "Ann")
		b := h.bot("B", "Bea")
		h.bot("C", "Cy")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		h.exec.script(b, tool(entered, release), say("W1 done"), say("going on with W2"))
		h.request("A", a, "B", "W1")
		h.wait(entered)
		h.deliver(Delivery{From: "C", To: "B", SessionID: b, Role: "reply", Work: "W2", ReplyTo: "y", Text: "W2 result", Steer: true})
		close(release)
		h.settle()
		later := relays(h.turn(b, 2), "reply")
		if len(later) != 1 || later[0].source.Work != "W2" || !later[0].source.Deferred ||
			later[0].text != "[Reply from Cy · you read it during your last task; go on with the work it is for now]\nW2 result" {
			t.Fatalf("turn 2 read %+v", later)
		}
		back := relays(h.events(a), "reply")
		if len(back) != 1 || back[0].text != "[Reply from Bea]\nW1 done" {
			t.Fatalf("W1's answer %+v", back)
		}
	})
	t.Run("successor part", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea")
		h.bot("C", "Cy")
		h.session("chat-B2")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		// The turn reads the result, then its part switches at the next step: it
		// goes on in chat-B2 (parts.js takes the step over in its pre-step).
		h.exec.script(b, tool(entered, release), func(ctx context.Context, step *Step) (StepEnd, error) {
			if err := step.AppendInput(ctx); err != nil {
				return 0, err
			}
			return StepContinue, nil
		})
		h.exec.reject = func(step *Step) (PreStepDecision, error) {
			if step.SessionID != b || step.Number != 3 {
				return PreStepDecision{}, nil
			}
			h.e.MarkSwitched(b)
			h.team.setOwner(b, Owner{Kind: PastPart, BotID: "B"})
			h.team.setOwner("chat-B2", Owner{Kind: PrivateChat, BotID: "B"})
			h.team.setLater(b, "chat-B2")
			return PreStepDecision{Reject: true}, nil
		}
		h.prompt(b, "work")
		h.wait(entered)
		h.deliver(Delivery{From: "C", To: "B", SessionID: b, Role: "reply", Work: "W2", ReplyTo: "y", Text: "W2 result", Steer: true})
		close(release)
		h.settle()
		later := relays(h.events("chat-B2"), "reply")
		if len(later) != 1 || later[0].source.Work != "W2" || !later[0].source.Deferred {
			t.Fatalf("the successor read %+v", later)
		}
	})
}

func testPendingRelay(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	h.bot("A", "Ann")
	e := h.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.agentLocked(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	relay := userMessage("r", "[Message from Ann]\nR", Source{Kind: KindBot, Form: "relay", Role: "request", ExchangeID: "x", SenderSessionID: "A"})
	if _, err := e.appendLocked(background, b, session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: relay}); err != nil {
		t.Fatal(err)
	}
	if entry := e.live[b]; entry.pending == nil || entry.pending.ExchangeID != "x" || entry.pendingText != "R" || entry.info != nil {
		t.Fatalf("the relay was not kept for the next turn: %+v", entry)
	}
	if _, err := e.appendLocked(background, b, draft(session.TypeTurnStart, turnData{Turn: 1})); err != nil {
		t.Fatal(err)
	}
	if entry := e.live[b]; entry.info == nil || entry.info.ExchangeID != "x" || entry.pending != nil {
		t.Fatalf("the next turn did not claim it: %+v", entry)
	}
	mustEqual(t, "hidden turns", h.team.hidden(b), []int64{1})
}

func testWrittenToolCall(t *testing.T) {
	for _, row := range []struct{ second, want string }{
		{"<function=read_file><parameter=path>x</parameter></function> Let me check.", "Let me check."},
		{"<tool_call><function=read_file><parameter=path>x</parameter></function></tool_call>", "Tried to run a tool but wrote the call as text, so it did not run."},
	} {
		h := newHarness(t)
		h.start()
		a := h.bot("A", "Ann")
		b := h.bot("B", "Bea")
		h.exec.script(b, say("<tool_call><function=read_file><parameter=path>x</parameter></function></tool_call>"), say(row.second))
		x := h.request("A", a, "B", "read x")
		h.settle()
		retry := relays(h.turn(b, 2), "request")
		if len(retry) != 1 || !retry[0].source.Retried || retry[0].source.ExchangeID != x ||
			retry[0].text != "[Your last reply wrote a tool call as text, so nothing ran]\n"+retryText {
			t.Fatalf("retry %+v", retry)
		}
		if turnCount(h.events(b)) != 2 {
			t.Fatal("the retry was retried")
		}
		back := relays(h.events(a), "reply")
		if len(back) != 1 || back[0].text != "[Reply from Bea]\n"+row.want {
			t.Fatalf("replies %+v", back)
		}
	}
	if !writesToolCall("＜tool_call＞＜function=x＞") || writesToolCall("plain <b>text</b>") {
		t.Fatal("writesToolCall")
	}
}

func testCutOffNote(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.exec.script(b, sayMax("partial answer"), sayMax(""))
	h.request("A", a, "B", "one")
	h.settle()
	h.request("A", a, "B", "two")
	h.settle()
	back := relays(h.events(a), "reply")
	mustEqual(t, "replies", []string{back[0].text, back[1].text}, []string{
		"[Reply from Bea]\npartial answer\n\n[cut off at the model's output limit; the answer is not complete]",
		"[Reply from Bea]\n[cut off at the model's output limit before it wrote anything]",
	})
	notes := h.diag.find(func(d Diagnostic) bool { return d.Code == "MAX_TOKENS" && d.Level == "warn" })
	if len(notes) != 2 || !strings.HasPrefix(notes[1].Text, "the turn was cut off at the output limit before it wrote anything") {
		t.Fatalf("diagnostics %+v", notes)
	}
}

func testFailureNormalization(t *testing.T) {
	clean := (&fakeDiag{home: "/Users/someone"}).Clean
	long := strings.Repeat("é", 600)
	for _, row := range []struct {
		in   llm.Failure
		want Failure
	}{
		{llm.Failure{Code: "AUTH", Status: 403, Message: "Request rejected by content policy (request-id: abc123def)"},
			Failure{Code: "CONTENT_POLICY", Message: "Request rejected by content policy (request-id: abc123def)", Status: 403, RequestID: "abc123def"}},
		{llm.Failure{Code: "AUTH", Status: 401, Message: "invalid key sk-abcdef123456"}, Failure{Code: "AUTH", Status: 401}},
		{llm.Failure{Code: "SERVER", Message: "upstream error x-request-id: req_12345678."}, Failure{Code: "SERVER", Message: "upstream error x-request-id: req_12345678.", RequestID: "req_12345678"}},
		{llm.Failure{Code: "SERVER", Message: "failed reading /Users/someone/.keys", RequestID: "given"}, Failure{Code: "SERVER", Message: "failed reading ~/.keys", RequestID: "given"}},
		{llm.Failure{}, Failure{Code: "UNKNOWN"}},
		{llm.Failure{Code: "SERVER", Message: long}, Failure{Code: "SERVER", Message: long[:1000]}},
	} {
		if got := TurnFailure(row.in, clean); got != row.want {
			t.Errorf("TurnFailure(%+v)\n got %+v\nwant %+v", row.in, got, row.want)
		}
	}
}

func testBlockingFailure(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea", func(b *Bot) { b.Model = "deepseek/chat" })
	h.exec.script(b, fail(llm.Failure{Code: "MISSING_CREDENTIAL", Message: "no key"}))
	h.prompt(b, "hello")
	h.settle()
	blocked := h.e.BotState("B").Blocked
	if blocked == nil || blocked.Code != "MISSING_CREDENTIAL" || blocked.Provider != "deepseek" || !blocked.Answering || blocked.At == 0 {
		t.Fatalf("blocked %+v", blocked)
	}
	refs := map[string]string{"deepseek": "deepseek-key"}
	h.e.UnblockBots(Fix{Ref: "other-key", KeyRefs: refs})
	if h.e.BotState("B").Blocked == nil {
		t.Fatal("another key lifted the block")
	}
	h.e.UnblockBots(Fix{Ref: "deepseek-key", KeyRefs: refs})
	if h.e.BotState("B").Blocked != nil || len(h.hooks.called("WakeBotInbox B")) != 1 {
		t.Fatal("the key did not lift the block")
	}
	h.exec.script(b, fail(llm.Failure{Code: "QUOTA", Message: "no balance"}), say("fine now"))
	h.prompt(b, "again")
	h.settle()
	if h.e.BotState("B").Blocked == nil {
		t.Fatal("QUOTA did not block")
	}
	h.prompt(b, "and again")
	h.settle()
	if state := h.e.BotState("B"); state.Blocked != nil || len(state.Failures) != 0 {
		t.Fatalf("a completed turn left %+v", state)
	}
}

func testGoOn(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea", func(b *Bot) { b.Model = "claude-code/default" })
	h.exec.script(b, fail(llm.Failure{Code: "LOCAL_AGENT_SIGNIN", Message: "Not logged in"}), say("answered"))
	h.prompt(b, "hello")
	h.settle()
	h.e.UnblockBots(Fix{LocalSignedIn: "claude-code"})
	h.settle()
	again := relays(h.events(b), "continue")
	if len(again) != 1 || again[0].text != "[Retry after a failed turn]\nYour last turn failed (LOCAL_AGENT_SIGNIN) and the user has fixed it. Answer the user's last unanswered message." {
		t.Fatalf("go-on %+v", again)
	}
	if err := h.e.ResumeBot("B"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if n := len(relays(h.events(b), "continue")); n != 1 {
		t.Fatalf("Retry after the host went on sent %d go-ons", n)
	}
	// A Bot whose chat runs a turn answers already.
	d := h.bot("D", "Dee")
	if err := h.team.SaveBotState("D", BotState{Blocked: &Block{Code: "LOCAL_AGENT_SIGNIN", Answering: true}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(d, hold(entered, release))
	h.prompt(d, "working")
	h.wait(entered)
	if err := h.e.ResumeBot("D"); err != nil {
		t.Fatal(err)
	}
	close(release)
	h.settle()
	if n := len(relays(h.events(d), "continue")); n != 0 {
		t.Fatal("a go-on was sent over a running turn")
	}
}

func testRestartCutNotRouted(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann", func(b *Bot) {
		b.Failover = &FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"C"}}
	})
	b := h.bot("B", "Bea", func(b *Bot) {
		b.Failover = &FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"C"}}
	})
	h.bot("C", "Cy")
	entered, release, reading := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	// The turn reads the result in its second step and is then cut by a restart.
	h.exec.script(b, tool(entered, release), hold(reading, nil))
	h.request("A", a, "B", "question")
	h.wait(entered)
	h.deliver(Delivery{From: "C", To: "B", SessionID: b, Role: "reply", Work: "W2", ReplyTo: "y", Text: "W2 result", Steer: true})
	close(release)
	h.wait(reading)
	if err := h.e.Cancel(t.Context(), b, Cause{Kind: CauseDisposed}, true); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if !RestartInterrupted(lastEnd(t, h.events(b))) {
		t.Fatal("the turn was not cut as a restart")
	}
	if back := relays(h.events(a), ""); len(back) != 0 {
		t.Fatalf("a restart-cut turn answered: %+v", back)
	}
	if rows := h.e.BotState("B").FailoverHistory; len(rows) != 0 {
		t.Fatalf("a restart-cut turn failed over: %+v", rows)
	}
	_, queued, _ := h.e.Pending(t.Context(), b)
	if len(queued) != 1 || !sourceOf(queued[0]).Deferred || sourceOf(queued[0]).Work != "W2" {
		t.Fatalf("the result was not handed back: %v", queued)
	}
}

func testBareHandoff(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	pkg := func(id string) Message {
		return userMessage(id, "[Handoff note]\nwhere we are", Source{Kind: KindBot, Form: "relay", Role: "handoff", Handoff: true, ExchangeID: id})
	}
	h.exec.script(b, say(HandoffAck), say("answering the user"))
	if err := h.e.Followup(t.Context(), b, pkg("h1")); err != nil {
		t.Fatal(err)
	}
	h.settle()
	mustEqual(t, "hidden turns", h.team.hidden(b), []int64{1})
	if len(h.hooks.called("UserAnswered")) != 0 {
		t.Fatal("the acknowledgement answered the user")
	}
	// A real user message in the same step makes the turn an ordinary answer.
	if err := h.e.Queue(t.Context(), b, NextTurn, pkg("h2")); err != nil {
		t.Fatal(err)
	}
	h.steer(b, "and my question")
	h.settle()
	mustEqual(t, "steps", stepInputs(h.turn(b, 2)), [][]string{{"and my question", "[Handoff note]\nwhere we are"}})
	mustEqual(t, "hidden turns", h.team.hidden(b), []int64{1})
	if len(h.hooks.called("UserAnswered B")) != 1 {
		t.Fatal("the turn did not answer the user")
	}
	// The model is not called for a bare package: its reply is the fixed line.
	bare := []llm.Message{{Role: llm.RoleAssistant}, pkg("h3")}
	if !BareHandoff(bare) || BareHandoff(append(bare, userMessage("u", "hi", Source{Kind: KindUser}))) {
		t.Fatal("BareHandoff")
	}
	resume := userMessage("h4", "note", Source{Kind: KindBot, Role: "handoff", Handoff: true, Resume: true})
	if BareHandoff([]llm.Message{resume}) {
		t.Fatal("a resume package is not bare")
	}
}

func testPromptRejectionReason(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	h.session("s")
	h.log.failWith = func(id string, drafts []session.Draft) error {
		if drafts[0].Type == session.TypeInboxSpliced {
			return errors.New("cannot write /Users/someone/.dsh/x with sk-abcdefghijk")
		}
		return nil
	}
	// Attach both before the failures start.
	if _, _, err := h.e.Pending(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	err := h.e.Prompt(t.Context(), PromptRequest{SessionID: b, Mode: ModeQueue, Content: []llm.Block{llm.Text("hi")}})
	var remote *Error
	if !errors.As(err, &remote) || remote.Code != CodeAgentBusy ||
		remote.Message != "prompt rejected — cannot write ~/.dsh/x with sk-[hidden]" || remote.Details["reason"] != "cannot write ~/.dsh/x with sk-[hidden]" {
		t.Fatalf("rejection %#v", err)
	}
	notes := h.diag.find(func(d Diagnostic) bool { return d.Source == "prompt" })
	if len(notes) != 1 || notes[0].Text != "prompt rejected for own chat: cannot write ~/.dsh/x with sk-[hidden]" || notes[0].Code != CodeAgentBusy {
		t.Fatalf("diagnostics %+v", notes)
	}
	err = h.e.Prompt(t.Context(), PromptRequest{SessionID: "s", Mode: ModeQueue, Content: []llm.Block{llm.Text("hi")}})
	if !errors.As(err, &remote) || remote.Message != "prompt rejected" || !strings.Contains(remote.Details["reason"], "/Users/someone") {
		t.Fatalf("a session outside the team: %#v", err)
	}
}

package turns

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// stopHost ends the current engine: cleanly (Close cancels its turns as disposed)
// or as SIGKILL would (nothing more is written).
func (h *harness) stopHost(kill bool) {
	old := h.e
	if kill {
		h.kill()
	}
	old.Close()
}

func (h *harness) recover() {
	h.t.Helper()
	if err := h.e.Recover(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
}

func (h *harness) saveJournal(doc Inflight) {
	h.t.Helper()
	if err := (SettingsJournal{Home: h.home}).Save(h.t.Context(), doc); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) loadJournal() Inflight {
	h.t.Helper()
	doc, err := (SettingsJournal{Home: h.home}).Load(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	return doc
}

func emptyFor(doc Inflight, id string) bool {
	_, turn := doc.Turns[id]
	return !turn && len(doc.Queued[id]) == 0 && len(doc.Inputs[id]) == 0
}

const resumeHeader = "[DeepSeek Harness restarted while you were working]\n"

func testDeliveryNotedFirst(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "question", ExchangeID: "x-1"})
	h.settle()
	ops := h.ops.list()
	noted := slices.IndexFunc(ops, func(op string) bool {
		return strings.HasPrefix(op, "journal ") && strings.Contains(op, `"exchangeId":"x-1"`)
	})
	queued := slices.IndexFunc(ops, func(op string) bool {
		return strings.HasPrefix(op, "append "+b+" agent/inbox/spliced") && strings.Contains(op, "x-1")
	})
	if noted < 0 || queued < 0 || noted > queued {
		t.Fatalf("noted at %d, queued at %d", noted, queued)
	}
	if !slices.ContainsFunc(h.events(b), func(e session.Event) bool {
		return e.Type == session.TypeUserMessage && sourceOf(userMessageOf(e)).ExchangeID == "x-1"
	}) {
		t.Fatal("the delivery was not read")
	}
	if doc := h.loadJournal(); len(doc.Queued[b]) != 0 || len(h.e.Inflight().Queued[b]) != 0 {
		t.Fatalf("a delivery the session read is still noted: %+v", doc.Queued)
	}
}

func testClaimingTurnSettles(t *testing.T) {
	failsEarly := func(context.Context, *Step) (StepEnd, error) {
		return 0, &llm.Failure{Code: "SERVER", Message: "failed before its first request"}
	}
	t.Run("ended", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		a := h.bot("A", "Ann")
		b := h.bot("B", "Bea")
		h.exec.script(b, failsEarly)
		h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "q", ExchangeID: "x"})
		h.settle()
		if len(userTexts(h.events(b))) != 0 {
			t.Fatal("the step wrote its input")
		}
		if queued := h.e.Inflight().Queued[b]; len(queued) != 0 {
			t.Fatalf("the claimed delivery stayed: %+v", queued)
		}
	})
	t.Run("cut by a restart", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		a := h.bot("A", "Ann")
		b := h.bot("B", "Bea")
		entered := make(chan struct{}, 1)
		h.exec.script(b, func(ctx context.Context, step *Step) (StepEnd, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return 0, context.Cause(ctx)
		})
		h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "q", ExchangeID: "x"})
		h.wait(entered)
		if err := h.e.Cancel(t.Context(), b, Cause{Kind: CauseDisposed}, true); err != nil {
			t.Fatal(err)
		}
		h.settle()
		queued := h.e.Inflight().Queued[b]
		if len(queued) != 1 || queued[0].Claimed == nil || queued[0].Claimed.Turn != 1 {
			t.Fatalf("the delivery was settled by a restart cut: %+v", queued)
		}
		// Another turn's end does not settle it.
		h.prompt(b, "hello")
		h.settle()
		if queued := h.e.Inflight().Queued[b]; len(queued) != 1 {
			t.Fatalf("a later turn settled it: %+v", queued)
		}
	})
}

func testResumeAfterRestart(t *testing.T) {
	for _, kill := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "SIGKILL"}[kill], func(t *testing.T) {
			h := newHarness(t)
			h.start()
			b := h.bot("B", "Bea")
			entered := make(chan struct{}, 1)
			h.exec.script(b, hold(entered, nil))
			h.prompt(b, "a long task")
			h.wait(entered)
			h.prompt(b, "Q")
			if inputs := h.loadJournal().Inputs[b]; !slices.ContainsFunc(inputs, func(in InputItem) bool { return textOf(in.Message.Content) == "Q" }) {
				t.Fatalf("Q is not noted: %+v", inputs)
			}
			h.stopHost(kill)
			h.restart()
			h.exec.script(b, say("picked up"), say("Q answered"))
			h.start()
			h.recover()
			resumed := relays(h.turn(b, 2), "resume")
			if len(resumed) != 1 || !strings.HasPrefix(resumed[0].text, resumeHeader+"DeepSeek Harness restarted while you were working on this") {
				t.Fatalf("turn 2 read %+v", userTexts(h.turn(b, 2)))
			}
			mustEqual(t, "turn 3", userTexts(h.turn(b, 3)), []string{"Q"})
			if n := len(slices.DeleteFunc(userTexts(h.events(b)), func(s string) bool { return s != "Q" })); n != 1 {
				t.Fatalf("Q ran %d times", n)
			}
			if doc := h.loadJournal(); !emptyFor(doc, b) {
				t.Fatalf("the notes stayed: %+v", doc)
			}
		})
	}
}

func testResumeOnce(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "a long task")
	h.wait(entered)
	h.stopHost(true)
	left := h.loadJournal()
	h.restart()
	h.start()
	h.recover()
	// The host stopped again before its notes were written: the same record is
	// read at the next start.
	h.stopHost(false)
	h.saveJournal(left)
	h.restart()
	h.start()
	h.recover()
	if n := len(relays(h.events(b), "resume")); n != 1 {
		t.Fatalf("%d continuations", n)
	}
}

func testStaleNudge(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	sent := h.clock.millis()
	h.clock.advance(1000)
	h.prompt(b, "the conversation went on")
	h.settle()
	h.stopHost(false)
	doc := h.loadJournal()
	doc.Queued[b] = []QueuedItem{{At: sent, Args: Delivery{To: "B", SessionID: b, Role: "resume", Resumed: true, ResumeOf: b + ":7", Text: "pick up", ExchangeID: "n1"}}}
	h.saveJournal(doc)
	h.restart()
	h.start()
	h.recover()
	if n := len(relays(h.events(b), "resume")); n != 0 {
		t.Fatal("a stale nudge was sent")
	}
	notes := h.diag.find(func(d Diagnostic) bool { return d.Text == "Godbot dropped a stale nudge instead of sending it again" })
	if len(notes) != 1 || notes[0].Level != "info" || notes[0].Fields["exchangeId"] != "n1" {
		t.Fatalf("diagnostics %+v", notes)
	}
	if len(h.loadJournal().Queued[b]) != 0 {
		t.Fatal("the stale nudge stayed noted")
	}
}

func testResendParkedAndUnparked(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "busy")
	h.wait(entered)
	h.deliver(Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "first", ExchangeID: "x"})
	if err := h.e.Cancel(t.Context(), b, Cause{Kind: CauseDisposed}, true); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.stopHost(true)
	// The turn's own record is settled; one delivery waits in the inbox, another
	// never reached it.
	doc := h.loadJournal()
	delete(doc.Turns, b)
	doc.Queued[b] = append(doc.Queued[b], QueuedItem{At: h.clock.millis(), Args: Delivery{From: "A", FromPart: a, To: "B", Role: "request", Text: "lost", ExchangeID: "y"}})
	h.saveJournal(doc)
	h.restart()
	h.e.OpenWork("x", Work{From: "A", To: "B", FromPart: a})
	h.e.OpenWork("y", Work{From: "A", To: "B", FromPart: a})
	h.exec.script(b, say("x answer"), say("y answer"))
	h.start()
	h.recover()
	read := map[string][]string{}
	for _, r := range relays(h.events(b), "request") {
		read[r.source.ExchangeID] = append(read[r.source.ExchangeID], r.text)
	}
	mustEqual(t, "read", read, map[string][]string{
		"x": {"[Message from Ann]\nfirst"},
		"y": {"[Message from Ann · DeepSeek Harness restarted before it could reach you]\nlost"},
	})
	var answers []string
	for _, r := range relays(h.events(a), "reply") {
		answers = append(answers, r.text)
	}
	nextStep, nextTurn, err := h.e.Pending(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if pending := slices.Concat(nextStep, nextTurn); len(pending) != 0 {
		var replies []string
		for _, input := range pending {
			replies = append(replies, sourceOf(input).ReplyTo)
		}
		t.Fatalf("the sender is idle with replies still queued: %v", replies)
	}
	mustEqual(t, "answers", answers, []string{
		"[Reply from Bea]\n[This request reached Bea only after DeepSeek Harness restarted.]\n\nx answer",
		"[Reply from Bea]\n[This request reached Bea only after DeepSeek Harness restarted.]\n\ny answer",
	})
}

// writeTurn appends a finished turn to a session's log, as a host that stopped
// before routing it left it.
func (h *harness) writeTurn(id string, turn int64, input Message, text string, end *EndReason) {
	h.t.Helper()
	step := &Step{Turn: turn, Number: 1}
	drafts := []session.Draft{
		draft(session.TypeTurnStart, turnData{Turn: turn}),
		draft(session.TypeStepStart, stepData{Turn: turn, Step: 1}),
		{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: input},
		header(step), assistant(step, llm.Text(text)),
		draft(session.TypeStepEnd, stepData{Turn: turn, Step: 1}),
	}
	if end != nil {
		drafts = append(drafts, draft(session.TypeTurnEnd, turnEndData{Turn: turn, Reason: *end}))
	}
	if _, err := h.db.Append(h.t.Context(), id, drafts...); err != nil {
		h.t.Fatal(err)
	}
}

func testUnseenEnd(t *testing.T) {
	setup := func(t *testing.T) (*harness, string, string) {
		h := newHarness(t)
		a := h.bot("A", "Ann")
		b := h.bot("B", "Bea")
		request := userMessage("m1", "[Message from Ann]\nquestion", Source{Kind: KindBot, Form: "relay", Role: "request", ExchangeID: "x", SenderSessionID: "A", SenderPart: a})
		h.writeTurn(b, 1, request, "T", &EndReason{Kind: EndCompleted})
		turn := int64(1)
		h.saveJournal(Inflight{Turns: map[string]TurnRecord{b: {BotID: "B", Turn: &turn, Since: h.clock.millis(),
			Trigger: &Source{Role: "request", ExchangeID: "x", SenderSessionID: "A", SenderPart: a}}}})
		h.restart()
		h.e.OpenWork("x", Work{From: "A", To: "B", FromPart: a})
		h.start()
		return h, a, b
	}
	t.Run("answer not sent yet", func(t *testing.T) {
		h, a, b := setup(t)
		h.recover()
		back := relays(h.events(a), "reply")
		if len(back) != 1 || back[0].text != "[Reply from Bea]\nT" || back[0].source.ReplyTo != "x" {
			t.Fatalf("replies %+v", back)
		}
		if n := len(relays(h.events(b), "request")); n != 1 {
			t.Fatalf("the request was sent again (%d)", n)
		}
		if _, open := h.e.Works()["x"]; open {
			t.Fatal("the work stayed open")
		}
	})
	t.Run("answer already sent", func(t *testing.T) {
		h, a, _ := setup(t)
		if _, err := h.db.Append(t.Context(), a, session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append,
			Data: userMessage("r1", "[Reply from Bea]\nT", Source{Kind: KindBot, Form: "relay", Role: "reply", ReplyTo: "x", ExchangeID: "r"})}); err != nil {
			t.Fatal(err)
		}
		h.recover()
		if back := relays(h.events(a), "reply"); len(back) != 1 {
			t.Fatalf("the answer was sent twice: %+v", back)
		}
		if _, open := h.e.Works()["x"]; open {
			t.Fatal("the work stayed open")
		}
	})
}

func testResumeNamesApproval(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "clean up")
	h.wait(entered)
	h.e.NoteApproval(b, &Approval{Tool: "bash", Reason: "rm -rf build"})
	h.stopHost(true)
	h.restart()
	h.start()
	h.recover()
	resumed := relays(h.events(b), "resume")
	if len(resumed) != 1 || !strings.Contains(resumed[0].text, "You were waiting for the user's approval to run bash (rm -rf build); that request is gone, so ask again if you still need it.") {
		t.Fatalf("continuation %+v", resumed)
	}
}

func testResumeNamesQuestionReply(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered, release, reading := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 1)
	h.exec.script(b, tool(entered, release), hold(reading, nil))
	h.prompt(b, "ask me first")
	h.wait(entered)
	if err := h.e.Steer(t.Context(), b, userMessage("answer-1", "Option A", Source{Kind: KindQuestionReply, Outcome: "answered", CallID: "ask-1"})); err != nil {
		t.Fatal(err)
	}
	close(release)
	h.wait(reading)
	if record := h.e.Inflight().Turns[b]; len(record.QuestionReplies) != 1 || record.QuestionReplies[0].CallID != "ask-1" {
		t.Fatalf("record %+v", record)
	}
	h.stopHost(true)
	h.restart()
	h.start()
	h.recover()
	resumed := relays(h.events(b), "resume")
	if len(resumed) != 1 || !strings.Contains(resumed[0].text, "The user already answered the question card. Read the saved answer in this conversation before continuing.") {
		t.Fatalf("continuation %+v", resumed)
	}
}

func testStopDropsRecovery(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "a long task")
	h.wait(entered)
	h.prompt(b, "Q")
	h.stopHost(true)
	h.restart()
	h.start()
	if stopped, err := h.e.StopChat(t.Context(), "B", ""); err != nil || !stopped {
		t.Fatalf("stop-chat %v %v", stopped, err)
	}
	if doc := h.loadJournal(); !emptyFor(doc, b) {
		t.Fatalf("the notes stayed: %+v", doc)
	}
	mustEqual(t, "execution history", h.hooks.called("MarkRestartNeedsRetry"), []string{"MarkRestartNeedsRetry " + b + " 1"})
	h.recover()
	if n := len(relays(h.events(b), "resume")); n != 0 || slices.Contains(userTexts(h.events(b)), "Q") {
		t.Fatal("a stopped chat was picked up")
	}
}

func testAdoptRunningTurn(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	h.e.AdoptRunning(b, []string{"child-1"})
	view, running := h.e.Turn(b)
	if !running || view.Turn != 0 {
		t.Fatalf("view %+v %v", view, running)
	}
	if tasks := h.e.BackgroundTasks(b); len(tasks) != 1 || tasks[0].ID != "child-1" || tasks[0].Kind != "agent" {
		t.Fatalf("subagents %+v", tasks)
	}
	e := h.e
	e.mu.Lock()
	defer e.mu.Unlock()
	relay := userMessage("r", "[Message from Ann]\nR", Source{Kind: KindBot, Form: "relay", Role: "request", ExchangeID: "x", SenderSessionID: "A"})
	if _, err := e.appendLocked(background, b, session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: relay}); err != nil {
		t.Fatal(err)
	}
	entry := e.live[b]
	if entry.info != nil || len(entry.joined) != 1 || entry.joined[0].Info.ExchangeID != "x" {
		t.Fatalf("the request claimed the adopted turn: %+v", entry)
	}
}

func testUnreadableHistory(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "a long task")
	h.wait(entered)
	h.stopHost(true)
	h.restart()
	h.log.failRead.Store(true)
	h.start()
	h.timers.fire(3 * time.Second)
	if pending := h.e.RecoveryPending(); !slices.Equal(pending, []string{b}) {
		t.Fatalf("pending %v", pending)
	}
	if !h.timers.pending(5 * time.Second) {
		t.Fatalf("no retry: %v", h.timers.delays())
	}
	if n := len(relays(h.events(b), "resume")); n != 0 {
		t.Fatal("recovery guessed without the history")
	}
	h.log.failRead.Store(false)
	h.timers.fire(5 * time.Second)
	h.settle()
	if pending := h.e.RecoveryPending(); len(pending) != 0 || len(relays(h.events(b), "resume")) != 1 {
		t.Fatalf("the retry did not recover: %v", pending)
	}
}

func testImportedInflight(t *testing.T) {
	h := newHarness(t)
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	// What the frozen JS host left when it stopped mid-turn: the turn has no
	// turn/end, a reply it read is still noted, and a user input waits.
	prompt := userMessage("u1", "a long task", Source{Kind: KindUser, RPCID: "r1"})
	queuedInput := userMessage("q1", "Q", Source{Kind: KindUser, RPCID: "r2"})
	if _, err := h.db.Append(t.Context(), b,
		session.Draft{Type: session.TypeInboxSpliced, Data: spliceData{Target: NextTurn, Inserted: []Message{prompt}}},
		draft(session.TypeTurnStart, turnData{Turn: 1}),
		session.Draft{Type: session.TypeInboxSpliced, Data: spliceData{Target: NextTurn, RemovedCount: 1, Inserted: []Message{}}},
		draft(session.TypeStepStart, stepData{Turn: 1, Step: 1}),
		session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: prompt},
		session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append,
			Data: userMessage("m1", "[Reply from Ann]\nhere", Source{Kind: KindBot, Form: "relay", Role: "reply", ExchangeID: "x", SenderSessionID: "A"})},
		session.Draft{Type: session.TypeInboxSpliced, Data: spliceData{Target: NextTurn, Inserted: []Message{queuedInput}}},
	); err != nil {
		t.Fatal(err)
	}
	since := h.clock.millis()
	raw := `{"turns":{"` + b + `":{"botId":"B","turn":1,"since":` + itoa(int(since)) + `}},` +
		`"queued":{"` + b + `":[{"at":` + itoa(int(since)) + `,"args":{"fromId":"A","toId":"B","sessionId":"` + b + `","text":"here","role":"reply","exchangeId":"x"}}]},` +
		`"inputs":{"` + b + `":[{"message":{"content":[{"type":"text","text":"Q"}],"source":{"kind":"user","rpcId":"r2"},"role":"user","id":"q1"}}]}}`
	if !json.Valid([]byte(raw)) {
		t.Fatal(raw)
	}
	if _, err := h.home.Main.Exec("INSERT INTO settings(name, data) VALUES ('inflight', ?)", raw); err != nil {
		t.Fatal(err)
	}
	h.restart()
	h.exec.script(b, say("picked up"), say("Q answered"))
	h.start()
	h.recover()
	resumed := relays(h.turn(b, 2), "resume")
	if len(resumed) != 1 || !strings.HasPrefix(resumed[0].text, resumeHeader) {
		t.Fatalf("turn 2 read %v", userTexts(h.turn(b, 2)))
	}
	mustEqual(t, "turn 3", userTexts(h.turn(b, 3)), []string{"Q"})
	if n := len(slices.DeleteFunc(relays(h.events(b), ""), func(r relayed) bool { return r.source.ExchangeID != "x" })); n != 1 {
		t.Fatalf("the reply was delivered %d times", n)
	}
	if doc := h.loadJournal(); !emptyFor(doc, b) {
		t.Fatalf("the notes stayed: %+v", doc)
	}
	// A second start picks nothing up again.
	h.stopHost(false)
	h.restart()
	h.start()
	h.recover()
	if n := len(relays(h.events(b), "resume")); n != 1 {
		t.Fatalf("%d continuations", n)
	}
}

func testBackgroundWork(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	start := h.clock.millis()
	h.hooks.tasks[b] = []BackgroundTask{{ID: "t1", Kind: "shell", Title: "npm test", Since: start + 5, Command: "npm test", Output: true, Stop: true}}
	e := h.e
	e.mu.Lock()
	_, err := e.appendLocked(background, b, session.Draft{Type: "subagent/catalog", Data: map[string]any{"childId": "c1", "label": "  research the API  "}})
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !h.e.BackgroundWork(b) {
		t.Fatal("no background work")
	}
	mustEqual(t, "tasks", h.e.BackgroundTasks(b), []BackgroundTask{
		{ID: "c1", Kind: "agent", Title: "research the API", Since: start},
		{ID: "t1", Kind: "shell", Title: "npm test", Since: start + 5, Command: "npm test", Output: true, Stop: true},
	})
	h.hooks.mu.Lock()
	delete(h.hooks.tasks, b)
	h.hooks.mu.Unlock()
	h.e.SubagentEnded("c1")
	if h.e.BackgroundWork(b) || len(h.e.BackgroundTasks(b)) != 0 {
		t.Fatal("background work stayed")
	}
}

func settled(id, child string) Message {
	return userMessage(id, "Background subagent "+child+" finished and will do no further work unless you send it more.",
		Source{Kind: KindSubagentSettled, Form: "notice", SenderSessionID: child})
}

func testStoppedSubagents(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	h.hooks.children[b] = []string{"c2"}
	entered := make(chan struct{}, 1)
	h.exec.script(b, hold(entered, nil))
	h.prompt(b, "delegate")
	h.wait(entered)
	h.e.SubagentStarted("c1", b)
	if err := h.e.Inject(t.Context(), b, settled("n0", "c1")); err != nil {
		t.Fatal(err)
	}
	if stopped, _ := h.e.StopChat(t.Context(), "B", ""); !stopped {
		t.Fatal("stop-chat")
	}
	h.settle()
	mustEqual(t, "interrupted", h.hooks.called("InterruptSubagent"), []string{"InterruptSubagent c1 " + b, "InterruptSubagent c2 " + b})
	// A late notice is taken out of the inbox; the wake opens a turn with nothing to do.
	if err := h.e.Followup(t.Context(), b, settled("n1", "c1")); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if slices.ContainsFunc(userSources(h.events(b)), func(s Source) bool { return s.Kind == KindSubagentSettled }) {
		t.Fatal("a stopped subagent's notice reached the turn")
	}
	// One that still reaches a turn stops it, and the turn answers no one.
	turns := turnCount(h.events(b))
	h.exec.script(b, func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		if _, err := step.Append(ctx, session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: settled("n2", "c1")}); err != nil {
			return 0, err
		}
		<-ctx.Done()
		return 0, context.Cause(ctx)
	})
	if err := h.e.Followup(t.Context(), b, userMessage("j1", "job finished", Source{Kind: KindToolJobs})); err != nil {
		t.Fatal(err)
	}
	h.settle()
	end := lastEnd(t, h.turn(b, int64(turns+1)))
	if outcome, _ := OutcomeOf(end); outcome.Status != "stopped" || outcome.Cause != ReasonStopped {
		t.Fatalf("the suppressed turn ended %+v", end)
	}
	// The user's next message lifts the suppression.
	h.prompt(b, "carry on")
	h.settle()
	h.e.mu.Lock()
	stillStopped := h.e.subs.stoppedParents[b]
	h.e.mu.Unlock()
	if stillStopped {
		t.Fatal("a user message did not lift the suppression")
	}
}

// Background work reports back as turn input (turns.md §13.1): a job's notice
// opens a turn for an idle owner and joins a running one without a wake; a
// subagent's notice steers a running parent.
func TestBackgroundWorkReportsAsInput(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	job := userMessage("j1", "job finished", Source{Kind: KindToolJobs, Form: "notice"})
	if err := h.e.JobSettled(t.Context(), "s", job); err != nil {
		t.Fatal(err)
	}
	h.settle()
	mustEqual(t, "idle owner", userTexts(h.turn("s", 1)), []string{"job finished"})
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", tool(entered, release))
	h.prompt("s", "work")
	h.wait(entered)
	if err := h.e.JobSettled(t.Context(), "s", userMessage("j2", "another job", Source{Kind: KindToolJobs})); err != nil {
		t.Fatal(err)
	}
	if err := h.e.SubagentSettledNotice(t.Context(), "s", settled("n1", "c1"), false); err != nil {
		t.Fatal(err)
	}
	nextStep, _, _ := h.e.Pending(t.Context(), "s")
	if len(nextStep) != 2 {
		t.Fatalf("next-step %v", nextStep)
	}
	close(release)
	h.settle()
	if turnCount(h.events("s")) != 2 {
		t.Fatal("a notice opened a turn of its own while the owner ran")
	}
	if err := h.e.SubagentSettledNotice(t.Context(), "s", settled("n2", "c1"), true); err != nil {
		t.Fatal(err)
	}
	if h.e.Running("s") {
		t.Fatal("a notice during teardown woke the parent")
	}
}

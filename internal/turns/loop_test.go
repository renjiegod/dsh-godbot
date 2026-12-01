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

// The loop cases run in a session outside the team, where only dsh's semantics apply.

func testEventOrder(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	h.prompt("s", "hi")
	h.settle()
	turn := h.turn("s", 1)
	mustEqual(t, "turn 1", types(turn), []string{session.TypeTurnStart, session.TypeInboxSpliced, session.TypeStepStart,
		session.TypeUserMessage, session.TypeRequestHeader, session.TypeAssistantMessage, session.TypeStepEnd, session.TypeTurnEnd})
	claim := splices(turn)[0]
	if claim.Target != NextTurn || claim.RemovedCount != 1 || len(claim.Inserted) != 0 || claim.Outcome != "" {
		t.Fatalf("claim %+v", claim)
	}
	mustEqual(t, "end", lastEnd(t, turn), EndReason{Kind: EndCompleted})
	mustEqual(t, "statuses", h.statuses("s"), []string{"running", "idle"})
}

func testQueuedNotMerged(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", hold(entered, release))
	h.prompt("s", "A")
	h.wait(entered)
	h.prompt("s", "Q1")
	h.prompt("s", "Q2")
	close(release)
	h.settle()
	mustEqual(t, "turn 2", userTexts(h.turn("s", 2)), []string{"Q1"})
	mustEqual(t, "turn 3", userTexts(h.turn("s", 3)), []string{"Q2"})
	mustEqual(t, "statuses", h.statuses("s"), []string{"running", "idle"})
}

// stepInputs lists the user messages of each step of a turn.
func stepInputs(events []session.Event) [][]string {
	var out [][]string
	for _, event := range events {
		switch event.Type {
		case session.TypeStepStart:
			out = append(out, []string{})
		case session.TypeUserMessage:
			out[len(out)-1] = append(out[len(out)-1], textOf(userMessageOf(event).Content))
		}
	}
	return out
}

func testSteerJoinsNextStep(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", tool(entered, release))
	h.prompt("s", "A")
	h.wait(entered)
	h.steer("s", "S1")
	h.steer("s", "S2")
	close(release)
	h.settle()
	mustEqual(t, "steps", stepInputs(h.turn("s", 1)), [][]string{{"A"}, {"S1", "S2"}})
	if n := turnCount(h.events("s")); n != 1 {
		t.Fatalf("%d turns", n)
	}
}

func testIdleSteerTakesOldestQueued(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	if err := h.e.Queue(t.Context(), "s", NextTurn, userMessage("q1", "Q1", Source{Kind: KindUser})); err != nil {
		t.Fatal(err)
	}
	if h.e.Running("s") {
		t.Fatal("a queued message without a wake started a turn")
	}
	h.steer("s", "S1")
	h.settle()
	mustEqual(t, "steps", stepInputs(h.turn("s", 1)), [][]string{{"S1", "Q1"}})
}

func testWakeAfterCancel(t *testing.T) {
	for _, cause := range []CauseKind{CauseUser, CauseDisposed} {
		t.Run(string(cause), func(t *testing.T) {
			h := newHarness(t)
			h.start()
			h.session("s")
			entered, release := make(chan struct{}, 1), make(chan struct{})
			h.exec.script("s", holdIgnoringStop(entered, release, func(ctx context.Context, step *Step) (StepEnd, error) {
				return 0, context.Cause(ctx)
			}))
			h.prompt("s", "A")
			h.wait(entered)
			if err := h.e.Cancel(t.Context(), "s", Cause{Kind: cause}, true); err != nil {
				t.Fatal(err)
			}
			h.steer("s", "S")
			all := splices(h.events("s"))
			if last := all[len(all)-1]; last.Target != NextTurn || textOf(last.Inserted[0].Content) != "S" {
				t.Fatalf("the steer went to %s", last.Target)
			}
			close(release)
			h.settle()
			mustEqual(t, "turn 1 end", turnEnds(h.turn("s", 1)), []EndReason{{Kind: EndAborted, Reason: &Cause{Kind: cause}}})
			if cause == CauseDisposed {
				_, queued, _ := h.e.Pending(t.Context(), "s")
				if turnCount(h.events("s")) != 1 || len(queued) != 1 {
					t.Fatalf("a disposed Agent replayed its latched wake: %d turns, %d queued", turnCount(h.events("s")), len(queued))
				}
				return
			}
			mustEqual(t, "turn 2", userTexts(h.turn("s", 2)), []string{"S"})
		})
	}
}

func testPreStepReject(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	gate := make(chan struct{})
	h.exec.reject = func(*Step) (PreStepDecision, error) {
		<-gate
		return PreStepDecision{Reject: true}, nil
	}
	h.prompt("s", "Q1")
	h.waitFor("the claim", func() bool { return len(h.noticesOf("s", "claimed")) == 1 })
	if err := h.e.Queue(t.Context(), "s", NextTurn, userMessage("q2", "Q2", Source{Kind: KindUser})); err != nil {
		t.Fatal(err)
	}
	close(gate)
	h.settle()
	events := h.events("s")
	mustEqual(t, "end", lastEnd(t, events), EndReason{Kind: EndBlocked})
	if slices.Contains(types(events), session.TypeStepStart) || len(userTexts(events)) != 0 {
		t.Fatalf("a rejected step ran: %v", types(events))
	}
	if slices.ContainsFunc(splices(events), func(s spliceData) bool { return s.Outcome == "canceled" }) || len(h.noticesOf("s", "discarded")) != 0 {
		t.Fatal("the rejected input was discarded")
	}
	_, queued, _ := h.e.Pending(t.Context(), "s")
	if len(queued) != 1 || queued[0].ID != "q2" || h.e.Running("s") {
		t.Fatalf("Q2 ran or went: %v", queued)
	}
}

func testErrorStopsDriver(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		entered <- struct{}{}
		<-gate
		return 0, &llm.Failure{Code: "INVALID_REQUEST", Status: 400, Message: "bad request"}
	})
	h.prompt("s", "Q1")
	h.wait(entered)
	if err := h.e.Queue(t.Context(), "s", NextTurn, userMessage("q2", "Q2", Source{Kind: KindUser})); err != nil {
		t.Fatal(err)
	}
	close(gate)
	h.settle()
	end := lastEnd(t, h.events("s"))
	if end.Kind != EndError || end.Error.Code != "INVALID_REQUEST" || end.Error.Status != 400 {
		t.Fatalf("end %+v", end)
	}
	if turnCount(h.events("s")) != 1 {
		t.Fatal("Q2 ran without a wake")
	}
	h.prompt("s", "Q3")
	h.settle()
	mustEqual(t, "turn 2", userTexts(h.turn("s", 2)), []string{"Q2"})
	mustEqual(t, "turn 3", userTexts(h.turn("s", 3)), []string{"Q3"})
}

func remoteCode(err error) string {
	var remote *Error
	if errors.As(err, &remote) {
		return remote.Code
	}
	return ""
}

func testEmptyContinuation(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	h.exec.script("s", fail(llm.Failure{Code: "RATE_LIMIT", Status: 429, Message: "slow down"}))
	h.prompt("s", "Q1")
	h.settle()
	if err := h.e.Prompt(t.Context(), PromptRequest{SessionID: "s", Mode: ModeSteer}); remoteCode(err) != CodeBadRequest {
		t.Fatalf("an empty steer: %v", err)
	}
	if err := h.e.Prompt(t.Context(), PromptRequest{SessionID: "s", Mode: ModeQueue}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	turn := h.turn("s", 2)
	sources := userSources(turn)
	if len(sources) != 1 || sources[0].Kind != KindRetry {
		t.Fatalf("continuation %v", sources)
	}
	for _, event := range turn {
		if event.Type == session.TypeUserMessage && !strings.Contains(string(event.Data), `"content":[]`) {
			t.Fatalf("the continuation has content: %s", event.Data)
		}
	}
	// After a completed turn there is nothing to continue.
	if err := h.e.Prompt(t.Context(), PromptRequest{SessionID: "s", Mode: ModeQueue}); remoteCode(err) != CodeContinuationUnavailble {
		t.Fatalf("an empty prompt after a completed turn: %v", err)
	}
}

func testPromptModes(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", hold(entered, release))
	h.prompt("s", "A")
	h.wait(entered)
	for _, mode := range []Mode{ModeSteer, ModeQueue, Mode("followup")} {
		if err := h.e.Prompt(t.Context(), PromptRequest{SessionID: "s", Mode: mode, Content: []llm.Block{llm.Text(string(mode))}}); err != nil {
			t.Fatal(err)
		}
	}
	all := splices(h.events("s"))
	got := map[string]Target{}
	for _, s := range all {
		for _, m := range s.Inserted {
			got[textOf(m.Content)] = s.Target
		}
	}
	mustEqual(t, "targets", got, map[string]Target{"A": NextTurn, "steer": NextStep, "queue": NextTurn, "followup": NextTurn})
	close(release)
	h.settle()
}

func testPromptRequestID(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	prompt := func(id, text string) error {
		return h.e.Prompt(t.Context(), PromptRequest{RequestID: id, SessionID: "s", Mode: ModeQueue, Content: []llm.Block{llm.Text(text)}})
	}
	if err := prompt("R", "first"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	before := len(h.events("s"))
	if err := prompt("R", "again"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if after := len(h.events("s")); after != before {
		t.Fatalf("a claimed request id queued again: %d → %d events", before, after)
	}
	// A request id whose message was removed is still known.
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("s", hold(entered, release))
	h.prompt("s", "busy")
	h.wait(entered)
	if err := prompt("R2", "removed"); err != nil {
		t.Fatal(err)
	}
	_, queued, _ := h.e.Pending(t.Context(), "s")
	if err := h.e.UpdateQueue(t.Context(), "s", queued[0].ID, QueueRemove, nil); err != nil {
		t.Fatal(err)
	}
	before = len(h.events("s"))
	if err := prompt("R2", "removed again"); err != nil {
		t.Fatal(err)
	}
	if after := len(h.events("s")); after != before {
		t.Fatal("a removed request id queued again")
	}
	close(release)
	h.settle()
	// A restarted host reads the ids from the log.
	h.restart()
	h.start()
	before = len(h.events("s"))
	if err := prompt("R", "after a restart"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if after := len(h.events("s")); after != before {
		t.Fatal("a restart forgot the request id")
	}
}

func testUpdateQueueSteer(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("a")
	h.session("b")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script("a", tool(entered, release))
	h.prompt("a", "busy")
	h.wait(entered)
	h.prompt("a", "X")
	_, queued, _ := h.e.Pending(t.Context(), "a")
	x := queued[0].ID
	if err := h.e.UpdateQueue(t.Context(), "a", x, QueueSteer, nil); err != nil {
		t.Fatal(err)
	}
	nextStep, nextTurn, _ := h.e.Pending(t.Context(), "a")
	if len(nextStep) != 1 || nextStep[0].ID != x || len(nextTurn) != 0 {
		t.Fatalf("X did not move to next-step: %v %v", nextStep, nextTurn)
	}
	close(release)
	h.settle()
	mustEqual(t, "steps", stepInputs(h.turn("a", 1)), [][]string{{"busy"}, {"X"}})

	if err := h.e.Queue(t.Context(), "b", NextTurn, userMessage("x", "X", Source{Kind: KindUser})); err != nil {
		t.Fatal(err)
	}
	if err := h.e.UpdateQueue(t.Context(), "b", "x", QueueSteer, nil); remoteCode(err) != CodeSteerUnavailable {
		t.Fatalf("steer while idle: %v", err)
	}
	if err := h.e.UpdateQueue(t.Context(), "b", "gone", QueueRemove, nil); remoteCode(err) != CodeQueueItemNotFound {
		t.Fatalf("remove a missing item: %v", err)
	}
	// The client's Enter steer takes either rejection as done.
	if err := h.e.EnterSteer(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
}

func testOutcomeOf(t *testing.T) {
	failed := func(code string) EndReason { return EndReason{Kind: EndError, Error: &llm.Failure{Code: code}} }
	hook := func(reason string) EndReason {
		return EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseHook, Reason: reason}}
	}
	for _, row := range []struct {
		reason EndReason
		want   Outcome
	}{
		{EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseUser}}, Outcome{Status: "stopped", Cause: "user"}},
		{hook(ReasonStopped), Outcome{Status: "stopped", Cause: ReasonStopped}},
		{hook(legacyStopped), Outcome{Status: "stopped", Cause: legacyStopped}},
		{hook(ReasonSteer), Outcome{Status: "interrupted", Cause: "steered"}},
		{hook(legacySteer), Outcome{Status: "interrupted", Cause: "steered"}},
		{EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseParent}}, Outcome{Status: "interrupted", Cause: "parent"}},
		{EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseDisposed}}, Outcome{Status: "interrupted", Cause: "disposed"}},
		{hook("other/reason"), Outcome{Status: "interrupted", Cause: "other/reason"}},
		{EndReason{Kind: EndInterrupted}, Outcome{Status: "interrupted", Cause: "host-interrupted"}},
		{EndReason{Kind: EndMaxTokens}, Outcome{Status: "interrupted", Cause: "output-limit"}},
		{failed("INTERRUPTED"), Outcome{Status: "interrupted", Cause: "host-interrupted", Code: "INTERRUPTED"}},
		{failed("LOCAL_AGENT_INTERRUPTED"), Outcome{Status: "interrupted", Cause: "agent-interrupted", Code: "LOCAL_AGENT_INTERRUPTED"}},
		{failed("LOCAL_AGENT_EXIT"), Outcome{Status: "interrupted", Cause: "agent-interrupted", Code: "LOCAL_AGENT_EXIT"}},
		{EndReason{Kind: endFailed, Error: &llm.Failure{Code: "LOCAL_AGENT_EXIT"}}, Outcome{Status: "interrupted", Cause: "agent-interrupted", Code: "LOCAL_AGENT_EXIT"}},
		{failed("SERVER"), Outcome{Status: "failed", Code: "SERVER"}},
		{EndReason{Kind: EndError}, Outcome{Status: "failed"}},
		{EndReason{Kind: EndCompleted}, Outcome{Status: "completed"}},
	} {
		got, ok := OutcomeOf(row.reason)
		if !ok || got != row.want {
			t.Errorf("OutcomeOf(%+v) = %+v, %v; want %+v", row.reason, got, ok, row.want)
		}
	}
	for _, kind := range []EndKind{EndBlocked, EndForked} {
		if _, ok := OutcomeOf(EndReason{Kind: kind}); ok {
			t.Errorf("%s has an outcome", kind)
		}
	}
}

func testRestartInterrupted(t *testing.T) {
	failed := func(code, message string) EndReason {
		return EndReason{Kind: EndError, Error: &llm.Failure{Code: code, Message: message}}
	}
	for _, row := range []struct {
		reason          EndReason
		restart, legacy bool
	}{
		{EndReason{Kind: EndInterrupted}, true, false},
		{EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseDisposed}}, true, false},
		{failed("INTERRUPTED", ""), true, false},
		{EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseUser}}, false, false},
		{failed("LOCAL_AGENT_INTERRUPTED", "the CLI stopped"), false, false},
		{failed("LOCAL_AGENT_INTERRUPTED", nativeCloseText), false, true},
	} {
		if got := RestartInterrupted(row.reason); got != row.restart {
			t.Errorf("RestartInterrupted(%+v) = %v", row.reason, got)
		}
		if got := LegacyNativeClose(row.reason); got != row.legacy {
			t.Errorf("LegacyNativeClose(%+v) = %v", row.reason, got)
		}
	}
}

func testInjectDoesNotWake(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.session("a")
		if err := h.e.Inject(t.Context(), "a", userMessage("n", "N", Source{Kind: KindToolJobs})); err != nil {
			t.Fatal(err)
		}
		if h.e.Running("a") || turnCount(h.events("a")) != 0 || len(h.statuses("a")) != 0 {
			t.Fatal("an inject woke the session")
		}
		if err := h.e.Followup(t.Context(), "a", userMessage("q", "Q", Source{Kind: KindUser})); err != nil {
			t.Fatal(err)
		}
		h.settle()
		mustEqual(t, "steps", stepInputs(h.turn("a", 1)), [][]string{{"N", "Q"}})
	})
	t.Run("running", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.session("b")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		h.exec.script("b", tool(entered, release))
		h.prompt("b", "work")
		h.wait(entered)
		if err := h.e.Inject(t.Context(), "b", userMessage("n", "N", Source{Kind: KindToolJobs})); err != nil {
			t.Fatal(err)
		}
		close(release)
		h.settle()
		mustEqual(t, "steps", stepInputs(h.turn("b", 1)), [][]string{{"work"}, {"N"}})
		if turnCount(h.events("b")) != 1 {
			t.Fatal("an inject opened a turn")
		}
	})
}

func testStopKeepsInbox(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.session("s")
	entered := make(chan struct{}, 1)
	h.exec.script("s", hold(entered, nil))
	h.prompt("s", "A")
	h.wait(entered)
	h.prompt("s", "Q")
	if err := h.e.Cancel(t.Context(), "s", Cause{Kind: CauseUser}, true); err != nil {
		t.Fatal(err)
	}
	h.settle()
	mustEqual(t, "end", lastEnd(t, h.events("s")), EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseUser}})
	_, queued, _ := h.e.Pending(t.Context(), "s")
	if len(queued) != 1 || turnCount(h.events("s")) != 1 || h.e.Running("s") {
		t.Fatal("the kept input ran without a wake")
	}
	h.prompt("s", "R")
	h.settle()
	mustEqual(t, "turn 2", userTexts(h.turn("s", 2)), []string{"Q"})
	mustEqual(t, "turn 3", userTexts(h.turn("s", 3)), []string{"R"})
	if err := h.e.Cancel(t.Context(), "nowhere", Cause{Kind: CauseUser}, true); remoteCode(err) != CodeNotFound {
		t.Fatalf("cancel of a session not attached: %v", err)
	}
}

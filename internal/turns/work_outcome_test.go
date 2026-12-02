package turns

import (
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
)

type workEndingObserver struct {
	Hooks
	id      string
	text    string
	ending  *EndReason
	dropped bool
}

func (o *workEndingObserver) WorkClosed(id, text string, ending *EndReason) {
	o.id, o.text, o.ending = id, text, ending
}

func (o *workEndingObserver) WorkDropped(string) { o.dropped = true }

func TestReconcileFailedAssignmentPreservesTurnOutcome(t *testing.T) {
	h := newHarness(t)
	h.start()
	sessionID := h.bot("B", "Bea")
	e := h.e
	const id = "fixture-assignment"
	if err := e.OpenWork(id, Work{To: "B"}); err != nil {
		t.Fatal(err)
	}
	outcome := EndReason{Kind: EndError, Error: &llm.Failure{Code: "TRANSPORT", Message: "fixture connection reset"}}
	trigger := Source{Kind: KindBot, Role: "request", ExchangeID: id}

	e.mu.Lock()
	observer := &workEndingObserver{Hooks: e.hooks}
	e.hooks = observer
	err := e.reconcileEnded(t.Context(), sessionID, TurnRecord{BotID: "B", Trigger: &trigger}, nil,
		loggedTurn{reason: &outcome, texts: []string{"Unfinished output"}})
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if observer.id != id || observer.text != "" || observer.dropped || observer.ending == nil ||
		observer.ending.Kind != EndError || observer.ending.Error == nil || observer.ending.Error.Code != "TRANSPORT" {
		t.Fatalf("reconciliation did not report the structured failure: %+v", observer)
	}
	if _, exists := e.Works()[id]; exists {
		t.Fatal("the failed assignment stayed open after reconciliation")
	}
}

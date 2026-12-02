package turns

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

// nativeExec is the harness's executor with a CLI that takes a request into its
// live native turn (a Codex steer).
type nativeExec struct {
	*fakeExec
	mu      sync.Mutex
	send    func(text string) (bool, error)
	sent    []string
	refusal error
}

func (n *nativeExec) NativeInboxRoute(provider string) bool { return provider == "native" }

func (n *nativeExec) InboxTarget(string) (NativeTarget, bool) {
	return NativeTarget{Binding: json.RawMessage(`{"route":"native","cliSessionId":"thread-1","cwd":"/work","turnId":"native-1"}`),
		Send: func(_ context.Context, text string) (bool, error) {
			n.mu.Lock()
			n.sent = append(n.sent, text)
			send := n.send
			n.mu.Unlock()
			return send(text)
		}}, true
}

func (n *nativeExec) InboxBusy(string) bool { return false }

func (n *nativeExec) InboxReady(string, bool) func(context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.refusal == nil {
		return nil
	}
	refusal := n.refusal
	return func(context.Context) error { return refusal }
}

func (n *nativeExec) ReadInboxDelivery(context.Context, string, json.RawMessage, string) (NativeDelivery, bool) {
	return NativeDelivery{}, false
}

func (n *nativeExec) AllowInboxSteer(string, Origin, Origin) bool { return true }

func (n *nativeExec) texts() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.sent...)
}

// nativePair is inboxPair with B's CLI taking native steers.
func nativePair(t *testing.T, send func(string) (bool, error)) (*harness, *nativeExec, string) {
	h, _, team := newInboxHarness(t)
	native := &nativeExec{fakeExec: h.exec, send: send}
	h.executor = native
	h.restartWith(team)
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.start()
	h.pump()
	return h, native, b
}

func steerRequest(h *harness, id string) Delivery {
	d := request(h, id, "A", "B", "confirm the checklist")
	d.Steer = true
	d.Initiator = &Origin{Kind: "handoff", RootKind: "person", Unattended: true, DelegatedBy: "A"}
	return d
}

// A request steers the live native turn of a busy CLI recipient and is accepted
// when the CLI takes it; its input carries the marker the CLI's history keeps.
func TestNativeSteerAccepted(t *testing.T) {
	h, native, b := nativePair(t, func(string) (bool, error) { return false, nil })
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(b, hold(entered, release))
	h.prompt(b, "busy")
	h.wait(entered)
	h.enqueue(steerRequest(h, "r1"), EnqueueOptions{})
	h.pump()
	h.waitFor("the steer is accepted", func() bool { return h.rowOf("r1").State == RowAccepted })
	row := h.rowOf("r1")
	if row.Attempt == nil || !row.Attempt.Steered || row.Attempt.Turn == nil || *row.Attempt.Turn != 1 ||
		!strings.Contains(string(row.Attempt.Native), "thread-1") {
		t.Fatalf("attempt %+v", row.Attempt)
	}
	sent := native.texts()
	if len(sent) != 1 || !strings.Contains(sent[0], "confirm the checklist") || !strings.HasSuffix(sent[0], "\n\n"+InboxMarker("r1")) {
		t.Fatalf("sent %q", sent)
	}
	close(release)
	h.settle()
	h.pump()
	if got := h.rowOf("r1").State; got != RowReplied {
		t.Fatalf("the steered turn's end left the row %s", got)
	}
}

// A steer the CLI refuses outright goes back to the queue and is read in a turn of
// its own; one whose answer was lost is checked instead of sent again.
func TestNativeSteerRefusedOrUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unknown bool
		want    string
	}{{"refused", false, RowQueued}, {"unknown", true, RowBlocked}} {
		t.Run(tc.name, func(t *testing.T) {
			h, native, b := nativePair(t, func(string) (bool, error) { return tc.unknown, errors.New("no live turn") })
			entered, release := make(chan struct{}, 1), make(chan struct{})
			h.exec.script(b, hold(entered, release))
			h.prompt(b, "busy")
			h.wait(entered)
			h.enqueue(steerRequest(h, "r1"), EnqueueOptions{})
			h.pump()
			h.waitFor("the steer is answered", func() bool { return len(native.texts()) == 1 && h.rowOf("r1").State != RowSending })
			row := h.rowOf("r1")
			if row.State != tc.want || (!tc.unknown && row.Args.Steer) {
				t.Fatalf("row %+v", row)
			}
			if tc.unknown && (row.Reason != "ENGINE_RECEIPT_UNKNOWN" || row.Check == 0) {
				t.Fatalf("row %+v", row)
			}
			close(release)
			h.settle()
			h.pump()
			h.settle()
			if !tc.unknown {
				if texts := relayTexts(h.turn(b, 2)); len(texts) != 1 || !strings.HasSuffix(texts[0], "confirm the checklist") {
					t.Fatalf("turn 2 read %v", texts)
				}
			}
		})
	}
}

// A route check that fails before the offer blocks the row without staging it, so
// its sender reads it as blocked, and the check runs again on the retry.
func TestNativeReadinessBlocksBeforeStaging(t *testing.T) {
	h, native, b := nativePair(t, func(string) (bool, error) { return false, nil })
	native.mu.Lock()
	native.refusal = &llm.Failure{Code: "UNSUPPORTED_REASONING_EFFORT", Message: "effort high is not offered"}
	native.mu.Unlock()
	h.enqueue(request(h, "r1", "A", "B", "count the crates"), EnqueueOptions{})
	h.pump()
	h.waitFor("the check ran", func() bool {
		h.pump()
		return h.rowOf("r1").State == RowBlocked
	})
	if row := h.rowOf("r1"); row.Reason != "UNSUPPORTED_REASONING_EFFORT" || row.Attempt != nil || row.RetryAt == 0 {
		t.Fatalf("row %+v", row)
	}
	if events := h.events(b); len(turnsOf(events)) != 0 {
		t.Fatalf("the blocked row reached the recipient: %d turns", len(turnsOf(events)))
	}
	native.mu.Lock()
	native.refusal = nil
	native.mu.Unlock()
	h.later(inboxRetryMin)
	deadline := time.Now().Add(5 * time.Second)
	for h.rowOf("r1").State != RowReplied && time.Now().Before(deadline) {
		h.pump()
		time.Sleep(time.Millisecond)
	}
	if got := h.rowOf("r1"); got.State != RowReplied {
		t.Fatalf("after the fix the row is %+v", got)
	}
}

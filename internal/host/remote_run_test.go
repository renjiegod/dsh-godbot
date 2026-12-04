package host

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

func TestRemoteDeadlineKeepsRunReceipt(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	runCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	stream := &remoteStream{r: r, ctx: ctx, runCtx: runCtx, book: remoteBook("fixture"), runID: "fixture-run"}
	err := stream.fail(context.DeadlineExceeded)
	var failure *llm.Failure
	if !errors.As(err, &failure) || failure.Code != llm.CodeTimeout {
		t.Fatalf("expected TIMEOUT, got %v", err)
	}
	view, err := r.remoteEvents(ctx, object{"sessionId": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	events, ok := view["events"].([]json.RawMessage)
	if !ok || len(events) != 1 {
		t.Fatalf("expected a single run receipt, got %v", view)
	}
	var receipt object
	if err := decode(events[0], &receipt); err != nil || receipt["runId"] != "fixture-run" || receipt["kind"] != "disconnected" {
		t.Fatalf("unexpected run receipt: %v, %v", receipt, err)
	}
}

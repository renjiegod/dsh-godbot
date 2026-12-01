package team

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/semspec"
)

// The semantic cases this package owns: the send endpoint's request IDs (P2.6)
// and the group rounds (P4.1).
func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/team", map[string]func(*testing.T){
		"SEM-REQ-006": testSendRequestID,
		// P4.1: group rounds.
		"SEM-ROOM-001": testRoomBusySteered,
		"SEM-ROOM-002": testRoomTimeouts,
		"SEM-ROOM-003": testRoomApprovalYields,
		"SEM-ROOM-004": testRoomOrderedCalls,
		"SEM-ROOM-005": testRoomJoinsRound,
		"SEM-ROOM-006": testRoomSessionNoModel,
		"SEM-SUB-005":  testHelperFailedRow,
	})
}

// recordingWriter is a writable host that records what reaches it.
type recordingWriter struct{ bodies []map[string]any }

func (w *recordingWriter) Write(_ context.Context, _ Caller, endpoint string, body map[string]any) (Reply, bool) {
	if endpoint != "send" {
		return Reply{}, false
	}
	w.bodies = append(w.bodies, body)
	return Success(true), true
}
func (*recordingWriter) Live() map[string]any { return nil }
func (*recordingWriter) RPC(context.Context, string, json.RawMessage) (Reply, bool) {
	return Reply{}, false
}
func (*recordingWriter) KeyPresent(string) bool { return false }

// SEM-REQ-006: a well-formed request id passes through as the message's rpcId;
// one that is not is replaced with a new UUID.
func testSendRequestID(t *testing.T) {
	home, root := storeFixture(t)
	writer := &recordingWriter{}
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Version: "1.0.0-test", Writer: writer})
	for _, id := range []any{"ok_1", "bad id!", nil, 42} {
		payload := object{"sessionId": "lead", "text": "hi"}
		if id != nil {
			payload["requestId"] = id
		}
		value(t, call(t, s, BrowserOwner, "send", payload))
	}
	if len(writer.bodies) != 4 {
		t.Fatalf("%d sends reached the host", len(writer.bodies))
	}
	if got := writer.bodies[0]["requestId"]; got != "ok_1" {
		t.Fatalf("a valid request id became %v", got)
	}
	for i, body := range writer.bodies[1:] {
		id, _ := body["requestId"].(string)
		if parsed, err := uuid.Parse(id); err != nil || parsed.Version() != 4 {
			t.Fatalf("send %d kept request id %v", i+2, body["requestId"])
		}
	}
	if writer.bodies[1]["requestId"] == writer.bodies[2]["requestId"] {
		t.Fatal("two sends share a fresh request id")
	}
	// A read-only host refuses the send before any of this.
	readOnly := NewService(NewRepository(home, root), Config{Context: t.Context(), Version: "1.0.0-test"})
	fault(t, call(t, readOnly, BrowserOwner, "send", object{"sessionId": "lead", "text": "hi", "requestId": "ok_1"}), "bot/read-only")
}

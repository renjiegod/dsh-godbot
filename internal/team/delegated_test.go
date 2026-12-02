package team

import "testing"

// The message that opened a private request's turn is the one the receiving chat
// offers its tool details from (delegated-tools.js delegatedOpenings).
func TestDelegatedOpenings(t *testing.T) {
	request := object{"kind": "bot", "role": "request", "senderSessionId": "sender", "exchangeId": "x1"}
	events := []object{
		{"seq": int64(1), "type": "turn/start", "data": object{"turn": int64(1)}},
		{"seq": int64(2), "type": "user/message", "data": object{"source": object{"kind": "user"}}},
		{"seq": int64(3), "type": "turn/end", "data": object{"turn": int64(1)}},
		{"seq": int64(4), "type": "turn/start", "data": object{"turn": int64(2)}},
		{"seq": int64(5), "type": "user/message", "data": object{"source": request}},
		{"seq": int64(6), "type": "assistant/message", "data": object{"turn": int64(2)}},
		{"seq": int64(7), "type": "user/message", "data": object{"source": object{"kind": "bot", "role": "request", "senderSessionId": "other"}}},
		{"seq": int64(8), "type": "turn/end", "data": object{"turn": int64(2)}},
		{"seq": int64(9), "type": "user/message", "data": object{"source": object{"kind": "bot", "role": "request", "roomId": "r1", "senderSessionId": "m"}}},
		{"seq": int64(10), "type": "turn/start", "data": object{"turn": int64(3)}},
	}
	got := delegatedOpenings(events)
	if len(got) != 1 || got[5] != 2 {
		t.Fatalf("openings %v", got)
	}
}

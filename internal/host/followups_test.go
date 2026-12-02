package host

import (
	"encoding/json"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
)

func event(kind string, data any) session.Event {
	raw, _ := json.Marshal(data)
	return session.Event{Type: kind, Data: raw}
}

// A turn a user's steer started after another Bot's request was cut is the user's:
// an older host's marker that hid it is lifted; the request's own turn stays hidden
// (core/turns.js hiddenUserFollowups).
func TestHiddenUserFollowups(t *testing.T) {
	steered := map[string]any{"turn": 2, "reason": map[string]any{"kind": "aborted", "reason": map[string]any{"kind": "hook", "reason": "godbot/steer"}}}
	events := []session.Event{
		event(session.TypeTurnStart, map[string]any{"turn": 2}),
		event(session.TypeUserMessage, map[string]any{"source": map[string]any{"kind": "bot", "role": "request"}}),
		event(session.TypeTurnEnd, steered),
		event(session.TypeTurnStart, map[string]any{"turn": 3}),
		event(session.TypeUserMessage, map[string]any{"source": map[string]any{"kind": "user"}}),
		event(session.TypeTurnEnd, map[string]any{"turn": 3, "reason": map[string]any{"kind": "completed"}}),
		event(session.TypeTurnStart, map[string]any{"turn": 4}),
		event(session.TypeUserMessage, map[string]any{"source": map[string]any{"kind": "user"}}),
	}
	restored := hiddenUserFollowups(events, map[int64]bool{2: true, 3: true, 4: true})
	if len(restored) != 1 || !restored[3] {
		t.Fatalf("restored %v", restored)
	}
}

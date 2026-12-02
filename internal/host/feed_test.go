package host

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

type feedReceipt struct {
	name string
	data object
}

func frozenFeedRuntime(t *testing.T) (*Runtime, chan feedReceipt) {
	t.Helper()
	r, _ := openConnectorRuntime(t)
	events := make(chan feedReceipt, 64)
	r.cfg.Publish = func(name string, value any) error {
		if name == "message" || name == "room" {
			events <- feedReceipt{name: name, data: obj(value)}
		}
		return nil
	}
	if err := r.change(t.Context(), func(st *teamState) error {
		st.objectField("bots")["bot"] = object{"id": "bot", "sessionId": "chat", "openParts": []any{object{"sessionId": "open"}},
			"segments": []any{object{"sessionId": "old-chat"}}}
		st.touchEntity("bots", "bot")
		st.objectField("rooms")["alpha"] = object{"id": "alpha", "sessionId": "room-chat", "sessions": object{"bot": "member"},
			"parts": []any{object{"sessionId": "old-room"}}}
		st.touchEntity("rooms", "alpha")
		st.objectField("rooms")["beta"] = object{"id": "beta"}
		st.touchEntity("rooms", "beta")
		st.fields["exchangeTurns"] = object{"chat": []any{int64(2)}}
		st.touch("exchangeTurns")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return r, events
}

func TestFrozenFeedScopesCommittedChatRows(t *testing.T) {
	r, events := frozenFeedRuntime(t)
	visible := session.Event{Type: session.TypeAssistantMessage, Seq: 12, Time: 123,
		Data: json.RawMessage(`{"turn":1,"message":{"content":[{"type":"text","text":"visible"}]}}`)}
	hidden := visible
	hidden.Data = json.RawMessage(`{"turn": 2,"message":{"content":[{"type":"text","text":"private exchange"}]}}`)
	r.sessionFeed("chat", hidden)
	for _, id := range []string{"member", "old-chat", "old-room", "room-chat", "unknown"} {
		r.sessionFeed(id, visible)
	}
	for _, id := range []string{"chat", "open"} {
		r.sessionFeed(id, visible)
		select {
		case got := <-events:
			row := obj(got.data["item"])
			if got.name != "message" || len(got.data) != 3 || got.data["botId"] != "bot" || got.data["sessionId"] != id ||
				row["text"] != "visible" || row["kind"] != "bot" || row["seq"] != int64(12) || row["time"] != int64(123) || row["turn"] != int64(1) {
				t.Fatalf("unexpected message for %s: %+v", id, got)
			}
		default:
			t.Fatal("the committed direct-chat row did not publish synchronously")
		}
	}
	select {
	case got := <-events:
		t.Fatalf("unexpected event: %+v", got)
	default:
	}
}

func TestFrozenFeedCoalescesGroupActivityPerRoom(t *testing.T) {
	r, events := frozenFeedRuntime(t)
	tool := session.Event{Type: session.TypeToolCall, Data: json.RawMessage(`{"turn":1,"name":"group_relay"}`)}
	r.sessionFeed("member", tool)
	r.sessionFeed("old-room", tool)
	r.feed.mu.Lock()
	pending := len(r.feed.rooms)
	r.feed.mu.Unlock()
	if pending != 0 {
		t.Fatal("a group member or an archived room scheduled an invalidation")
	}
	store := roomStore{r}
	start := time.Now()
	if seq := store.Say("alpha", team.Line{"who": "User", "text": "one"}); seq != 1 {
		t.Fatalf("user line was not committed: %d", seq)
	}
	r.sessionFeed("room-chat", tool)
	store.Say("alpha", team.Line{"botId": "bot", "text": "two"})
	store.Say("beta", team.Line{"who": "User", "text": "three"})
	store.Say("missing", team.Line{"who": "User", "text": "discarded"})
	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case got := <-events:
			id := str(got.data["roomId"])
			if got.name != "room" || len(got.data) != 1 || (id != "alpha" && id != "beta") || seen[id] || time.Since(start) < roomDelay {
				t.Fatalf("unexpected room signal %+v at %s, seen %v", got, time.Since(start), seen)
			}
			seen[id] = true
		case <-deadline:
			t.Fatalf("room feed only delivered %v", seen)
		}
	}
	r.sessionFeed("room-chat", tool)
	select {
	case got := <-events:
		if got.name != "room" || len(got.data) != 1 || got.data["roomId"] != "alpha" {
			t.Fatalf("unexpected standalone group-tool invalidation: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the group's own tool event did not invalidate its room")
	}
	r.sessionFeed("room-chat", tool)
	r.feed.stop()
	select {
	case got := <-events:
		t.Fatalf("duplicate or shutdown signal: %+v", got)
	case <-time.After(2 * roomDelay):
	}
}

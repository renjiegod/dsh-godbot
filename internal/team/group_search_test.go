package team

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

func TestGroupSearchFrozenContract(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home, `INSERT INTO entities(kind,id,position,data) VALUES
		('rooms','room',0,'{"id":"room","members":["lead"],"sessionId":"room-now","parts":[{"sessionId":"room-old"}],"sessions":{"lead":"member-now"},"segments":{"lead":[{"sessionId":"member-old"}]}}')`)
	if err := root.Mkdir("ledger", 0o700); err != nil {
		t.Fatal(err)
	}
	var book bytes.Buffer
	enc := json.NewEncoder(&book)
	appendRow := func(item object) {
		t.Helper()
		if err := enc.Encode(item); err != nil {
			t.Fatal(err)
		}
	}
	appendRow(object{"seq": 0, "time": 10, "text": "Context only", "who": "Owner"})
	for i := 1; i < 24; i++ {
		appendRow(object{"seq": i, "time": i + 10, "text": fmt.Sprintf("MIXED folder %d", i), "botId": "lead", "who": "Lead"})
	}
	appendRow(object{"seq": 24, "time": 99, "kind": "pause"})
	if err := root.WriteFile("ledger/group-room.jsonl", book.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(home, root)
	readOnly := NewService(repo, Config{})
	fault(t, call(t, readOnly, BrowserOwner, "group-search", object{"roomId": "room"}), "bot/read-only")
	service := NewService(repo, Config{Context: t.Context(), Writer: nativeWriter{}})
	search := func(roomID string, options object) ([]object, bool) {
		t.Helper()
		options["roomId"], options["query"] = roomID, "\uFEFFMixed folder FOLDER"
		result := obj(value(t, call(t, service, BrowserOwner, "group-search", options)))
		return objects(result["results"]), yes(result["hasMore"])
	}
	for _, alias := range []string{"room", "room-now", "room-old", "member-old"} {
		hits, more := search(alias, object{})
		if !more || len(hits) != 20 || number(hits[0]["seq"]) != 23 || number(hits[19]["seq"]) != 4 ||
			hits[0]["name"] != "Lead" || hits[0]["after"] != nil || number(obj(hits[0]["before"])["seq"]) != 22 {
			t.Fatalf("unexpected first page for %s: %v", alias, hits)
		}
	}
	hits, more := search("room", object{"before": 4})
	if more || len(hits) != 3 || number(hits[0]["seq"]) != 3 || obj(hits[2]["before"])["name"] != "Owner" {
		t.Fatalf("unexpected cursor page: %+v", hits)
	}
	hits, more = search("room", object{"offset": 22})
	if more || len(hits) != 1 || number(hits[0]["seq"]) != 1 {
		t.Fatalf("unexpected offset page: %+v", hits)
	}
	fault(t, call(t, service, BrowserOwner, "group-search", object{"roomId": "member-now"}), "bot/not-found")
}

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
)

func TestDeleteLegacyAsideUpdatesRevisionAndPreservesOtherCards(t *testing.T) {
	h := newG2Host(t)
	db, err := store.OpenHome(t.Context(), h.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const part = "bot-lead-old"
	if _, err := db.Main.Exec(`UPDATE entities
		SET data = json_set(data, '$.segments', json('[{"sessionId":"bot-lead-old","endedAt":1}]'))
		WHERE kind = 'bots' AND id = ?`, lead.id); err != nil {
		t.Fatal(err)
	}
	asidePath := filepath.Join(h.home, "btw", lead.id, part+".json")
	if err := os.MkdirAll(filepath.Dir(asidePath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`[
		{"id":"remove","botId":"bot-lead","partId":"bot-lead-old","question":"Old aside","status":"answered"},
		{"id":"keep","botId":"bot-lead","partId":"bot-lead-old","question":"Other aside","status":"answered"}
	]`)
	if err := os.WriteFile(asidePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	currentPart := h.part(lead.id)
	earlierCards := func() []string {
		var page struct{ Btw []struct{ ID string } }
		h.call("earlier", map[string]any{"sessionId": currentPart}, &page)
		ids := []string{}
		for _, card := range page.Btw {
			ids = append(ids, card.ID)
		}
		return ids
	}
	if cards := earlierCards(); len(cards) != 2 || cards[0] != "remove" {
		t.Fatalf("the earlier part omitted its original asides: %v", cards)
	}
	request := map[string]any{"sessionId": part, "cardId": "remove"}
	if _, err := db.Main.Exec(`CREATE TRIGGER reject_aside_revision BEFORE UPDATE ON meta
		WHEN OLD.key = 'revision' BEGIN SELECT RAISE(FAIL, 'test revision refused'); END`); err != nil {
		t.Fatal(err)
	}
	if reply := h.try("btw-delete", request); reply.OK || reply.Error.Code != "bot/internal" {
		t.Fatalf("revision write failure was not returned: %+v", reply)
	}
	if current, err := os.ReadFile(asidePath); err != nil || !bytes.Equal(current, original) {
		t.Fatalf("revision failure did not restore the original file: %q (%v)", current, err)
	}
	if _, err := db.Main.Exec("DROP TRIGGER reject_aside_revision"); err != nil {
		t.Fatal(err)
	}

	first := h.state().Revision
	var removed struct{ Deleted bool }
	h.call("btw-delete", request, &removed)
	if !removed.Deleted {
		t.Fatal("the older aside was not removed")
	}
	var updated struct{ Revision int64 }
	h.call("state", map[string]any{"knownRev": first}, &updated)
	if updated.Revision != first+1 {
		t.Fatalf("aside deletion did not advance the revision: %d → %d", first, updated.Revision)
	}
	h.call("btw-delete", request, &removed)
	if removed.Deleted {
		t.Fatal("a repeated deletion removed the same aside again")
	}
	h.restart()
	if cards := earlierCards(); len(cards) != 1 || cards[0] != "keep" {
		t.Fatalf("the remaining older aside did not survive restart: %v", cards)
	}
	if current, err := os.ReadFile(asidePath); err != nil || bytes.Contains(current, []byte("Old aside")) {
		t.Fatalf("the deleted aside remained in the legacy file: %q (%v)", current, err)
	}
}

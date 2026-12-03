package host

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

func TestCanceledChangesDoNotCommitWithNextSave(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	if _, err := r.setPrefs(ctx, object{"theme": "dark"}); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	// Cancel after mutating live state, immediately before the write.
	err := r.change(canceled, func(st *teamState) error {
		st.objectField("prefs")["theme"] = "light"
		st.touch("prefs")
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled change: %v", err)
	}
	failed, _ := r.Write(canceled, team.BrowserOwner, "set-prefs", object{"theme": "light"})
	if failed.OK {
		t.Fatal("canceled preference save succeeded")
	}
	rejected, _ := r.Write(ctx, team.BrowserOwner, "set-prefs", object{"theme": "light", "width": 1})
	if rejected.OK {
		t.Fatal("invalid combined edit succeeded")
	}
	saved, _ := r.Write(ctx, team.PhoneOwner, "set-prefs", object{"accent": "#4488ff"})
	state, err := loadState(ctx, r.home)
	if !saved.OK || err != nil {
		t.Fatalf("save and reload: %+v, %v", saved.Error, err)
	}
	prefs := obj(state.fields["prefs"])
	if prefs["theme"] != "dark" || prefs["accent"] != "#4488ff" {
		t.Fatalf("stored prefs: %v", prefs)
	}
}

// questionReply's text is what the model reads; it must be JSON.stringify's,
// byte for byte (reference: core/parts.js questionReply under Node).
func TestQuestionReplyMatchesTheJSHost(t *testing.T) {
	var question, answer object
	_ = decode([]byte(`{"id":"q1","callId":"c1","question":"Which <color>?","options":[{"label":"Red","description":"warm"},{"label":"Blue"}],"multiSelect":false}`), &question)
	_ = decode([]byte(`{"selected":["Blue","Red"],"custom":" mine "}`), &answer)
	text, source, ok := questionReply(question, answer)
	want := `{"kind":"answer_to_pending_question","tool":"ask_user","callId":"c1","questions":[{"id":"q1","question":"Which <color>?","options":[{"label":"Red","description":"warm"},{"label":"Blue"}],"multiSelect":false}],"answers":[{"id":"q1","selected":["Blue"],"custom":"mine"}]}`
	if !ok || text != want {
		t.Fatalf("text\n got %s\nwant %s", text, want)
	}
	if got := jsStringify(source); got != `{"callId":"c1","kind":"user-question-reply","outcome":"answered","questionId":"q1"}` {
		t.Fatalf("source %s", got)
	}
	if _, _, ok := questionReply(question, object{"selected": []any{"Green"}}); ok {
		t.Fatal("an answer with no known option was accepted")
	}
}

func TestProviderHelpers(t *testing.T) {
	for provider, ref := range map[string]string{"acme": "ACME_API_KEY", "moonshotai-cn": "MOONSHOTAI_CN_API_KEY", "a.b": "A_B_API_KEY"} {
		if got := keyRefFor(provider); got != ref {
			t.Errorf("keyRefFor(%s) = %s", provider, got)
		}
	}
	for value, ok := range map[any]bool{"sk-1": true, " sk-2 ": true, "": false, "KEY=value": false, `"quoted"`: false, "has space": false, nil: false} {
		if _, err := checkKey(value); (err == nil) != ok {
			t.Errorf("checkKey(%v): %v", value, err)
		}
	}
	// The card's detail is tools.Detail (callDetail); the team view drops empty parts.
	detail := cardDetail(tools.Detail{Text: "Run the tests", Code: "go test ./..."})
	if detail["text"] != "Run the tests" || detail["code"] != "go test ./..." || len(cardDetail(tools.Detail{})) != 0 {
		t.Fatalf("cardDetail %v", detail)
	}
}

// The team state is written back field by field with a new revision, and the
// owner index follows the change.
func TestStateCommitAndIndex(t *testing.T) {
	ctx := context.Background()
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	err = home.Write(ctx, func(tx *store.WriteTx) error {
		if err := tx.SetField("mainBotIds", json.RawMessage(`["b1"]`)); err != nil {
			return err
		}
		if err := tx.PutEntity("bots", "b1", json.RawMessage(`{"id":"b1","name":"One","segments":[{"sessionId":"old","endedAt":5}],"big":12345678901234567}`)); err != nil {
			return err
		}
		return tx.PutEntity("rooms", "r1", json.RawMessage(`{"id":"r1","name":"Room","sessions":{"b1":"member"}}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := loadState(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]turns.OwnerKind{"b1": turns.PrivateChat, "old": turns.PastPart, "member": turns.GroupMember, "r1": turns.GroupRoom, "x": turns.NotTeam} {
		if got := st.idx.owners[id].Kind; got != want {
			t.Errorf("owner of %s: %v, want %v", id, got, want)
		}
	}
	bot := st.bot("b1")
	bot["sessionId"] = "fresh"
	st.touchEntity("bots", "b1")
	if saved, err := st.commit(ctx, home); err != nil || !saved || st.revision != 1 {
		t.Fatalf("commit: %v %v revision %d", saved, err, st.revision)
	}
	if place := st.idx.places["fresh"]; place != (agent.Place{BotID: "b1"}) || st.idx.owners["b1"].Kind != turns.NotTeam {
		t.Fatalf("the index did not follow: %+v", st.idx.owners)
	}
	again, err := loadState(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	if currentPart(again.bot("b1")) != "fresh" || again.revision != 1 || string(mustJSON(again.bot("b1")["big"])) != "12345678901234567" {
		t.Fatalf("reloaded %v at revision %d", again.bot("b1"), again.revision)
	}
	if saved, _ := again.commit(ctx, home); saved {
		t.Fatal("a commit with no change wrote")
	}
}

func TestSectionOrderAndDeleteKeepTheRoster(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := context.Background()
	if err := r.change(ctx, func(st *teamState) error {
		st.fields["sections"] = []any{object{"id": "a"}, object{"id": "b"}, object{"id": "c"}}
		st.touch("sections")
		for kind, id := range map[string]string{"bots": "bot", "rooms": "room", "agents": "agent"} {
			st.objectField(kind)[id] = object{"id": id, "sectionId": "b"}
			st.touchEntity(kind, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.changeSections(ctx, "section-order", object{"ids": []any{"c", "c", "missing"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.changeSections(ctx, "section-delete", object{"id": "b"}); err != nil {
		t.Fatal(err)
	}
	after, err := loadState(ctx, r.home)
	if err != nil {
		t.Fatal(err)
	}
	sections := objects(after.fields["sections"])
	if len(sections) != 2 || sections[0]["id"] != "c" || sections[1]["id"] != "a" {
		t.Fatalf("unexpected sections: %v", sections)
	}
	for kind, id := range map[string]string{"bots": "bot", "rooms": "room", "agents": "agent"} {
		if entry := after.entity(kind, id); entry == nil || entry["sectionId"] != nil {
			t.Fatalf("unexpected %s entry: %v", kind, entry)
		}
	}
}

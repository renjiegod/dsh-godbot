package host

import (
	"encoding/json"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMigratedIMSettingsPreserveExistingConnection(t *testing.T) {
	ctx := t.Context()
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	if err := home.Write(ctx, func(tx *store.WriteTx) error {
		if err := tx.PutEntity("bots", "fixture-bot", json.RawMessage(`{"id":"fixture-bot","name":"Fixture Bot"}`)); err != nil {
			return err
		}
		if err := tx.PutEntity("rooms", "fixture-room", json.RawMessage(`{"id":"fixture-room","name":"Fixture room","members":["fixture-bot"]}`)); err != nil {
			return err
		}
		return tx.SetField("im", json.RawMessage(`{"connections":{"fixture-im":{
			"id":"fixture-im","platform":"feishu","settings":{"domain":"lark"},
			"secrets":{"appSecret":"SYNTHETIC_REFERENCE"},
			"paired":[{"id":"drop"},{"id":"keep","name":"Keep"}],"requests":[{"id":"pending"}],
			"chats":{"fixture-chat":{"kind":"group","title":"Sample","target":{"botId":"fixture-bot"}},
				"leave-alone":{"kind":"direct","title":"Other"}}
		}},"unrelated":true}`))
	}); err != nil {
		t.Fatal(err)
	}
	r, err := Open(ctx, Config{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	write := func(caller team.Caller, name string, payload object, want string) {
		t.Helper()
		payload["id"] = "fixture-im"
		response, handled := r.Write(ctx, caller, name, payload)
		if !handled {
			t.Fatalf("%s was not dispatched", name)
		}
		if want == "" {
			if !response.OK || response.Value == nil || *response.Value != true {
				t.Fatalf("%s did not acknowledge: %+v", name, response)
			}
		} else if response.OK || response.Error == nil || response.Error.Code != want {
			t.Fatalf("%s accepted a refused action: %+v", name, response)
		}
	}
	write(team.RemotePeer, "im-unpair", object{"senderId": "keep"}, "bot/forbidden")
	write(team.BrowserOwner, "im-unpair", object{"senderId": "drop"}, "")
	write(team.BrowserOwner, "im-unpair", object{"senderId": "drop"}, "")
	write(team.RemotePeer, "im-chat", object{"chatKey": "fixture-chat", "remove": true}, "bot/forbidden")
	write(team.BrowserOwner, "im-chat", object{"chatKey": "fixture-chat", "target": object{"botId": "another-bot"}}, "bot/refused")
	write(team.BrowserOwner, "im-chat", object{"chatKey": "fixture-chat", "target": object{"roomId": "fixture-room"}}, "")
	readSaved := func() object {
		t.Helper()
		next, err := loadState(ctx, home)
		if err != nil {
			t.Fatal(err)
		}
		saved := obj(next.fields["im"])
		if saved["unrelated"] != true {
			t.Fatalf("unrelated settings were lost: %+v", saved)
		}
		return obj(obj(saved["connections"])["fixture-im"])
	}
	updated := readSaved()
	chats := obj(updated["chats"])
	chat := obj(chats["fixture-chat"])
	if change := obj(chat["target"]); change["roomId"] != "fixture-room" || chat["title"] != "Sample" {
		t.Fatalf("the saved chat was not rebound: %+v", chat)
	}
	people, requests := objects(updated["paired"]), objects(updated["requests"])
	if len(people) != 1 || people[0]["id"] != "keep" || len(requests) != 1 ||
		requests[0]["id"] != "pending" || obj(updated["secrets"])["appSecret"] != "SYNTHETIC_REFERENCE" ||
		obj(updated["settings"])["domain"] != "lark" {
		t.Fatalf("unexpected persisted connection: %+v", updated)
	}
	write(team.PhoneOwner, "im-chat", object{"chatKey": "fixture-chat", "target": nil}, "")
	if item := obj(obj(readSaved()["chats"])["fixture-chat"]); item == nil || item["target"] != nil {
		t.Fatalf("unbinding removed or kept the target: %+v", item)
	}
	write(team.BrowserOwner, "im-chat", object{"chatKey": "fixture-chat", "remove": true}, "")
	if result := obj(readSaved()["chats"]); len(result) != 1 || obj(result["leave-alone"])["title"] != "Other" {
		t.Fatalf("unexpected remaining chats: %+v", result)
	}
	write(team.BrowserOwner, "im-chat", object{"chatKey": "fixture-chat", "remove": true}, "bot/refused")
}

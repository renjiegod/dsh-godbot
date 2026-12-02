package host

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestComputerSettingsAreOwnerControlledAndPersistent(t *testing.T) {
	ctx := context.Background()
	r, dir := openConnectorRuntime(t)
	if err := r.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := r.createBot(ctx, botOptions{name: "Second Bot"})
	if err != nil {
		t.Fatal(err)
	}
	secondID := str(second["id"])
	var firstID string
	r.read(func(st *teamState) { firstID = st.mainBotIDs()[0] })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	repository := team.NewRepository(r.home, root)
	service := team.NewService(repository, team.Config{Writer: r})
	call := func(caller team.Caller, endpoint string, body object) team.Reply {
		t.Helper()
		return service.Call(ctx, caller, team.Request{Endpoint: endpoint, Payload: jsonText(body)})
	}
	must := func(caller team.Caller, endpoint string, body object) any {
		t.Helper()
		result := call(caller, endpoint, body)
		if !result.OK {
			t.Fatalf("%s failed: %+v", endpoint, result.Error)
		}
		var value any
		if err := json.Unmarshal(jsonText(*result.Value), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	expectCode := func(caller team.Caller, endpoint string, body object, code string) {
		t.Helper()
		result := call(caller, endpoint, body)
		if result.OK || result.Error == nil || result.Error.Code != code {
			t.Fatalf("%s: got %+v, want %s", endpoint, result, code)
		}
	}
	state := func() object { return obj(must(team.BrowserOwner, "state", object{})) }
	assertPolicy := func(view object, enabled bool, status, first, second string) {
		t.Helper()
		bots := obj(view["bots"])
		if view["enabled"] != enabled || obj(view["provider"])["state"] != status ||
			obj(bots[firstID])["level"] != first || obj(bots[secondID])["level"] != second {
			t.Fatalf("unexpected computer settings: %+v", view)
		}
	}

	start := state()
	assertPolicy(obj(start["computer"]), false, "off", "background", "background")
	expectCode(team.RemotePeer, "computer-set-enabled", object{"enabled": true}, "bot/refused")
	expectCode(team.RemotePeer, "computer-set-level", object{"botId": firstID, "level": "foreground"}, "bot/refused")
	expectCode(team.BrowserOwner, "computer-set-level", object{"botId": firstID, "level": "unsafe"}, "bot/invalid")
	expectCode(team.BrowserOwner, "computer-set-level", object{"botId": "unknown", "level": "view"}, "bot/refused")
	enabled := obj(must(team.BrowserOwner, "computer-set-enabled", object{"enabled": true}))
	assertPolicy(enabled, true, "unsupported", "background", "background")
	expectCode(team.BrowserOwner, "computer-set-enabled", object{"enabled": "false"}, "bot/invalid")
	must(team.PhoneOwner, "computer-set-level", object{"botId": firstID, "level": "view"})
	read := state()
	if num(read["revision"]) <= num(start["revision"]) {
		t.Fatalf("settings did not advance the team's revision: %+v", read["revision"])
	}
	assertPolicy(obj(read["computer"]), true, "unsupported", "view", "background")
	var drawerLevel string
	for _, bot := range objects(read["bots"]) {
		if str(bot["id"]) == firstID {
			drawerLevel = str(obj(bot["computer"])["level"])
		}
	}
	if drawerLevel != "view" {
		t.Fatalf("Bot drawer level = %q, want view", drawerLevel)
	}

	r.Close()
	reopened, err := Open(ctx, Config{Home: r.home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	service = team.NewService(repository, team.Config{Writer: reopened})
	assertPolicy(obj(state()["computer"]), true, "unsupported", "view", "background")
	must(team.BrowserOwner, "computer-set-level", object{"botId": firstID, "level": "background"})
	disabled := obj(must(team.BrowserOwner, "computer-set-enabled", object{"enabled": false}))
	assertPolicy(disabled, false, "off", "background", "background")
	assertPolicy(obj(state()["computer"]), false, "off", "background", "background")

	service = team.NewService(repository, team.Config{})
	expectCode(team.BrowserOwner, "computer-set-enabled", object{"enabled": true}, "bot/read-only")
	expectCode(team.BrowserOwner, "computer-set-level", object{"botId": firstID, "level": "view"}, "bot/read-only")
}

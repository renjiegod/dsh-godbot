package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestSideChatKeepsLegacyEntriesAndPersistsClose(t *testing.T) {
	r, dir := openConnectorRuntime(t)
	ctx := context.Background()
	if err := r.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	bot := ""
	r.read(func(st *teamState) { bot = st.mainBotIDs()[0] })
	if err := os.Mkdir(filepath.Join(dir, "side"), 0700); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`[null,{"id":"old","entries":[{"id":"first","status":"done"},{"id":"interrupted","status":"answering"}]}]`)
	if err := os.WriteFile(filepath.Join(dir, "side", bot+".json"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	apply := func(caller team.Caller, endpoint string, body object) team.Reply {
		t.Helper()
		response, handled := r.Write(ctx, caller, endpoint, body)
		if !handled {
			t.Fatalf("%s was not handled", endpoint)
		}
		return response
	}
	if result := apply(team.RemotePeer, "side-new", object{"sessionId": bot}); result.OK {
		t.Fatal("a remote peer opened an owner's side chat")
	}
	if result := apply(team.PhoneOwner, "side-new", object{"sessionId": bot}); !result.OK {
		t.Fatalf("opening a side chat failed: %+v", result.Error)
	}
	read := func() []object {
		t.Helper()
		st, err := loadState(ctx, r.home)
		if err != nil {
			t.Fatal(err)
		}
		return objects(obj(st.fields["sideChats"])[bot])
	}
	chats := read()
	if len(chats) != 2 || chats[0]["id"] != "old" {
		t.Fatalf("unexpected chats: %+v", chats)
	}
	entries := objects(chats[0]["entries"])
	if len(entries) != 2 || entries[0]["status"] != "done" || entries[1]["status"] != "failed" {
		t.Fatalf("unexpected legacy entries: %+v", entries)
	}
	for _, chat := range chats {
		if result := apply(team.BrowserOwner, "side-close", object{"chatId": chat["id"]}); !result.OK {
			t.Fatalf("closing a side chat failed: %+v", result.Error)
		}
	}
	if chats = read(); len(chats) != 0 {
		t.Fatalf("deleted side chats reappeared: %+v", chats)
	}
}

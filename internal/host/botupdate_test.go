package host

import (
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
)

func TestPhoneSavesBotPermissionsForItsLiveSessions(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("bots")["bot"] = object{"id": "bot", "name": "Bot", "sessionId": "foreground",
			"segments":  []any{object{"sessionId": "past", "cut": true}},
			"openParts": []any{object{"sessionId": "background"}}}
		st.touchEntity("bots", "bot")
		st.objectField("rooms")["room"] = object{"id": "room", "sessions": object{"bot": "group-member"}}
		st.touchEntity("rooms", "room")
		st.objectField("rooms")["override"] = object{"id": "override", "permission": "workspace-write",
			"sessions": object{"bot": "override-member"}}
		st.touchEntity("rooms", "override")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"foreground", "background", "group-member", "override-member", "past"} {
		if err := r.db.Create(ctx, session.Header{ID: part}); err != nil {
			t.Fatal(err)
		}
		r.seedPermission(ctx, part, "workspace-write")
	}
	update := func(caller team.Caller, permission string) team.Reply {
		result, handled := r.Write(ctx, caller, "update-bot", object{"id": "bot", "permission": permission})
		if !handled {
			t.Fatal("update-bot was not handled")
		}
		return result
	}
	if result := update(team.RemotePeer, "read-only"); result.OK {
		t.Fatal("a remote peer set a Bot's permission")
	}
	if result := update(team.PhoneOwner, "auto"); result.OK {
		t.Fatal("the phone saved the session-only preset on a Bot")
	}
	if result := update(team.PhoneOwner, "read-only"); !result.OK {
		t.Fatalf("update-bot failed: %+v", result.Error)
	}
	stored, err := loadState(ctx, r.home)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.bot("bot")["permission"]; got != "read-only" {
		t.Fatalf("stored permission = %v", got)
	}
	for part, want := range map[string]tools.SandboxMode{
		"foreground": tools.ReadOnly, "background": tools.ReadOnly, "group-member": tools.ReadOnly,
		"override-member": tools.WorkspaceWrite, "past": tools.WorkspaceWrite,
	} {
		got, _, err := r.set.Presets().Effective(ctx, part)
		if err != nil || got != want {
			t.Fatalf("effective permission of %s = %v, %v; want %v", part, got, err, want)
		}
	}
	groupChange := func(caller team.Caller, permission any) team.Reply {
		result, handled := r.Write(ctx, caller, "update-room", object{"id": "override", "permission": permission})
		if !handled {
			t.Fatal("update-room was not handled")
		}
		return result
	}
	if result := groupChange(team.RemotePeer, nil); result.OK {
		t.Fatal("a remote peer cleared the group permission")
	}
	if result := groupChange(team.PhoneOwner, nil); !result.OK {
		t.Fatalf("clear group permission failed: %+v", result.Error)
	}
	got, _, err := r.set.Presets().Effective(ctx, "override-member")
	if err != nil || got != tools.ReadOnly {
		t.Fatalf("group member should inherit the Bot's read-only permission, got %v, %v", got, err)
	}
	if head, err := (teamView{r}).OpenConversation(ctx, "bot", "past"); err != nil || head != "past" {
		t.Fatalf("open archived chat = %s, %v", head, err)
	}
	got, _, err = r.set.Presets().Effective(ctx, "past")
	if err != nil || got != tools.ReadOnly {
		t.Fatalf("reopened chat should use the Bot's read-only permission, got %v, %v", got, err)
	}
	p := parts{r: r}
	fresh, err := p.Create(ctx, placeOfBot("bot"), "")
	if err != nil {
		t.Fatal(err)
	}
	if result := update(team.PhoneOwner, "workspace-write"); !result.OK {
		t.Fatalf("update-bot failed: %+v", result.Error)
	}
	if err := p.Open(ctx, "bot", "foreground", fresh); err != nil {
		t.Fatal(err)
	}
	got, _, err = r.set.Presets().Effective(ctx, fresh)
	if err != nil || got != tools.WorkspaceWrite {
		t.Fatalf("part published after a permission change should use the new permission, got %v, %v", got, err)
	}
}

package host

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

func settingsRoom(t *testing.T) (*Runtime, string, string) {
	t.Helper()
	r, _ := openConnectorRuntime(t)
	var members []string
	for _, name := range []string{"Anna", "Bob", "Cara"} {
		bot, err := r.createBot(t.Context(), botOptions{name: name})
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, str(bot["id"]))
	}
	room, err := r.createRoom(t.Context(), object{"members": anys(members)})
	if err != nil {
		t.Fatal(err)
	}
	return r, str(room["id"]), members[1]
}

func TestRoomFolderSavedAndUsedByMembers(t *testing.T) {
	r, roomID, member := settingsRoom(t)
	ctx := t.Context()
	personal := resolvedFolder(t.TempDir())
	if _, err := r.updateBot(ctx, object{"id": member, "workDir": personal}); err != nil {
		t.Fatal(err)
	}
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	req := object{"id": roomID, "workDir": path}
	if reply, _ := r.Write(ctx, team.PhoneOwner, "update-room", req); !reply.OK {
		t.Fatal(reply.Error)
	}
	state, err := loadState(ctx, r.home)
	if err != nil {
		t.Fatal(err)
	}
	place := agent.Place{RoomID: roomID, BotID: member}
	if stored, effective := state.room(roomID)["workDir"], r.workDir(place); stored != path || effective != path {
		t.Fatalf("stored %v, effective %q, want %q", stored, effective, path)
	}
	id, _, err := (roomStore{r}).MemberSession(ctx, roomID, member)
	if err != nil || (parts{r}).Cwd(id) != path {
		t.Fatalf("member's session started in %q: %v", (parts{r}).Cwd(id), err)
	}
	// The idle room itself changes part. Wait for its durable switch and
	// read the old and new headers before changing the folder again.
	waitFolder := func(previous, want string) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var head string
			var switching bool
			r.read(func(st *teamState) {
				head = roomPart(st.room(roomID))
				_, switching = obj(st.fields["switching"])[previous]
			})
			if head != previous && !switching && (parts{r}).Cwd(head) == want {
				// The roster can already name the new part while its
				// opening handoff is still running.
				idle, cancel := context.WithDeadline(ctx, deadline)
				err := r.engine.WaitIdle(idle, head)
				cancel()
				if err != nil {
					t.Fatal(err)
				}
				return head
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("room %s did not move from %s to folder %s", roomID, previous, want)
		return ""
	}
	head := waitFolder(roomID, path)
	req["workDir"] = r.home.Dir
	if reply, _ := r.Write(ctx, team.BrowserOwner, "update-room", req); reply.OK || r.workDir(place) != path {
		t.Fatal("an invalid folder changed the room")
	}
	req["workDir"] = nil
	if reply, _ := r.Write(ctx, team.BrowserOwner, "update-room", req); !reply.OK {
		t.Fatal(reply.Error)
	}
	waitFolder(head, r.cfg.WorkDir)
	if dir := r.workDir(place); dir != personal {
		t.Fatalf("cleared room folder resolved to %q, want the member's folder %q", dir, personal)
	}
}

func TestRejoiningRoomStartsFreshMemberSession(t *testing.T) {
	r, roomID, member := settingsRoom(t)
	ctx := t.Context()
	room := roomStore{r}
	old, _, err := room.MemberSession(ctx, roomID, member)
	if err != nil || old == "" {
		t.Fatalf("first member session: %q, %v", old, err)
	}
	parts := parts{r}
	moved, err := parts.Create(ctx, agent.Place{RoomID: roomID, BotID: member}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := parts.Move(ctx, old, moved, agent.Segment{SessionID: old}); err != nil {
		t.Fatal(err)
	}
	room.SetSeen(roomID, member, old, 12) // still the same membership
	room.SetSeen(roomID, member, moved, 10)
	if cursor, ok := room.Seen(roomID, member); !ok || cursor != 12 {
		t.Fatalf("member's folder switch lost the confirmed cursor: %d, %v", cursor, ok)
	}
	update := func(action string) {
		t.Helper()
		reply, _ := r.Write(ctx, team.BrowserOwner, "update-room", object{"id": roomID, action: []any{member}})
		if !reply.OK {
			t.Fatal(reply.Error)
		}
	}
	update("remove")
	for _, id := range []string{old, moved} {
		var archived bool
		if err := r.home.Main.QueryRow("SELECT archived FROM sessions WHERE id=?", id).Scan(&archived); err != nil || !archived {
			t.Fatalf("old part %s archived=%v, err=%v", id, archived, err)
		}
	}
	if botID, _ := room.Owner(old); botID != "" {
		t.Fatal("removed member still owns the old session")
	}
	update("add")
	next, _, err := room.MemberSession(ctx, roomID, member)
	if err != nil || next == "" || next == old || next == moved {
		t.Fatalf("rejoined session %q, previous %q: %v", next, old, err)
	}
	if _, err := r.engine.Deliver(ctx, turns.Delivery{To: member, SessionID: old, Role: "room", RoomID: roomID, RoundStart: 1}); err == nil {
		t.Fatal("late delivery started work on the archived member session")
	}
	room.SetSeen(roomID, member, old, 15) // a late delivery from before removal
	if cursor, ok := room.Seen(roomID, member); ok {
		t.Fatalf("rejoined member retained old cursor %d", cursor)
	}
	room.SetSeen(roomID, member, next, 20)
	if cursor, ok := room.Seen(roomID, member); !ok || cursor != 20 {
		t.Fatalf("new cursor = %d, %v", cursor, ok)
	}
}

func TestRoomMemberSessionCommitsWithMembership(t *testing.T) {
	r, roomID, member := settingsRoom(t)
	ctx := t.Context()
	room := roomStore{r}
	sessionCount := func() int {
		t.Helper()
		var count int
		if err := r.home.Main.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := sessionCount()
	_, err := r.home.Main.Exec(`CREATE TRIGGER reject_member BEFORE UPDATE ON entities WHEN NEW.kind='rooms'
		BEGIN SELECT RAISE(FAIL,'room write failed'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := room.MemberSession(ctx, roomID, member); err == nil || sessionCount() != before {
		t.Fatalf("failed membership write left a session behind: %v", err)
	}
	if _, err := r.home.Main.Exec("DROP TRIGGER reject_member"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	ids := make([]string, 4)
	for i := range ids {
		wg.Go(func() {
			var err error
			ids[i], _, err = room.MemberSession(ctx, roomID, member)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("concurrent first turns chose different sessions: %v", ids)
		}
	}
	if count := sessionCount(); count != before+1 {
		t.Fatalf("concurrent first turns created %d rows", count-before)
	}
}

package host

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

func TestShareCredentialsMatchPersonTeam(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	p := newPeople(r)
	const local, foreign = "person-local", "person-foreign"
	key := opaqueToken()
	row := func(id, personID, teamID string) object {
		result := object{"id": id, "personId": personID, "expires": r.now() + 60000, "hash": digestHex([]byte(key))}
		if teamID != "" {
			result["teamId"] = teamID
		}
		return result
	}
	matching, explicitOther, linkedOther := r.cfg.NewID(), r.cfg.NewID(), r.cfg.NewID()
	if err := r.transact(func(tx *btx) {
		tx.put("humanPeople", object{"id": local, "teamId": botWorkspaceID})
		tx.put("humanPeople", object{"id": foreign, "teamId": "other-team"})
		for _, collection := range []string{"humanInvites", "humanSessions"} {
			tx.put(collection, row(matching, local, ""))
			tx.put(collection, row(explicitOther, local, "other-team"))
			tx.put(collection, row(linkedOther, foreign, ""))
		}
	}); err != nil {
		t.Fatal(err)
	}
	user := func(id, token string) (object, error) {
		req := httptest.NewRequest(http.MethodGet, "/share/api/me", nil)
		req.AddCookie(&http.Cookie{Name: p.cookieName(), Value: id + "." + token})
		return p.user(req)
	}
	for _, candidate := range []string{explicitOther, linkedOther} {
		_, err := user(candidate, key)
		assertShareStatus(t, err, http.StatusUnauthorized)
		reply := httptest.NewRecorder()
		assertShareStatus(t, p.redeem(reply, object{"invite": candidate + "." + key}), http.StatusUnauthorized)
		if len(reply.Result().Cookies()) > 0 || yes(r.record("humanInvites", candidate)["used"]) {
			t.Fatal("invalid invite was consumed")
		}
	}
	person, err := user(matching, key)
	if err != nil || person["id"] != local {
		t.Fatalf("legacy session linked to the correct team refused: %v", err)
	}
	reply := httptest.NewRecorder()
	if err := p.redeem(reply, object{"invite": matching + "." + key}); err != nil {
		t.Fatal(err)
	}
	cookies := reply.Result().Cookies()
	if reply.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("valid invite response: %d", reply.Code)
	}
	mintedID, mintedToken, err := idPair(cookies[0].Value)
	if err != nil || r.record("humanSessions", mintedID)["teamId"] != botWorkspaceID {
		t.Fatal("new session was not bound to the team")
	}
	assertShareStatus(t, p.redeem(httptest.NewRecorder(), object{"invite": matching + "." + key}), http.StatusUnauthorized)
	if _, err := p.owner(t.Context(), object{"action": "automation.people.revoke", "teamId": botWorkspaceID, "id": local}); err != nil {
		t.Fatal(err)
	}
	_, err = user(mintedID, mintedToken)
	assertShareStatus(t, err, http.StatusUnauthorized)
}

func assertShareStatus(t *testing.T, err error, status int) {
	t.Helper()
	var failure *shareError
	if !errors.As(err, &failure) || failure.status != status {
		t.Fatalf("share status %d expected, got %v", status, err)
	}
}

func TestSharedBotCannotReadGroupMemberAttachment(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	p := newPeople(r)
	folder := t.TempDir()
	const botID, groupID, memberSession = "fixture-bot", "fixture-room", "fixture-member"
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("bots")[botID] = object{"id": botID, "workDir": folder}
		st.touchEntity("bots", botID)
		st.objectField("rooms")[groupID] = object{"id": groupID, "members": []any{botID}, "sessions": object{botID: memberSession}, "workDir": folder}
		st.touchEntity("rooms", groupID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "room-result.txt")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.db.Create(ctx, session.Header{ID: memberSession, Cwd: folder}); err != nil {
		t.Fatal(err)
	}
	events, err := r.db.Append(ctx, memberSession, session.Draft{Type: session.TypeFilesPresented, Data: object{"files": []any{object{"path": file}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.shareablePath(ctx, shareResource{Kind: "bot", Subject: botID}, memberSession, events[0].Seq, 0)
	assertShareStatus(t, err, http.StatusNotFound)
	if _, err := p.shareablePath(ctx, shareResource{Kind: "room", Subject: groupID}, memberSession, events[0].Seq, 0); err != nil {
		t.Fatalf("group grant could not read its member's attachment: %v", err)
	}
}

func TestSharedWritesRequireAuditAndReviewOnlyOwnTeam(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	r.SetTeam(team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r, DisableUpdateCheck: true}))
	p := newPeople(r)
	ctx := t.Context()
	const personID, botID = "fixture-person", "fixture-bot"
	key := "bot:" + botID
	sessionID, token := r.cfg.NewID(), opaqueToken()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/share/api/resources/"+key+"/review", nil)
	req.AddCookie(&http.Cookie{Name: p.cookieName(), Value: sessionID + "." + token})
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("bots")[botID] = object{"id": botID, "name": "Fixture"}
		st.touchEntity("bots", botID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task := func(id, teamID string) object {
		return object{"id": id, "ownerId": botID, "teamId": teamID, "status": "reported", "evidence": "fixture report",
			"revision": 2, "evidenceRevision": 1}
	}
	if err := r.transact(func(tx *btx) {
		tx.put("humanPeople", object{"id": personID, "teamId": botWorkspaceID, "permissions": object{key: "manage"}})
		tx.put("humanSessions", object{"id": sessionID, "personId": personID, "teamId": botWorkspaceID, "expires": r.now() + 60000,
			"hash": digestHex([]byte(token))})
		tx.put("tasks", task("own", botWorkspaceID))
		tx.put("tasks", task("foreign", "other-team"))
	}); err != nil {
		t.Fatal(err)
	}
	view, err := p.detail(ctx, personID, key, false)
	if err != nil {
		t.Fatal(err)
	}
	tasks := objects(view["tasks"])
	if len(tasks) != 1 || tasks[0]["id"] != "own" {
		t.Fatalf("team tasks were not isolated: %+v", tasks)
	}
	review := func(id string) (any, error) {
		return p.mutate(req, key, "review", object{"id": id, "approve": true, "revision": 2, "evidenceRevision": 1})
	}
	_, err = review("foreign")
	assertShareStatus(t, err, http.StatusNotFound)
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_audit BEFORE INSERT ON records
		WHEN NEW.collection = 'humanAudit' BEGIN SELECT RAISE(ABORT,'fixture audit failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := review("own"); err == nil {
		t.Fatal("review accepted without its audit")
	}
	if got := r.record("tasks", "own"); got["status"] != "reported" || got["reviewMessageId"] != nil {
		t.Fatalf("review partially committed despite rejected audit: %+v", got)
	}
	if _, err := p.mutate(req, key, "files", object{"name": "fixture.txt", "data": "Zml4dHVyZQ=="}); err == nil {
		t.Fatal("upload accepted without its audit")
	}
	if len(r.records("humanFileMeta")) != 0 || len(r.records("humanFileBytes")) != 0 {
		t.Fatal("upload metadata or bytes committed despite rejected audit")
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER deny_audit"); err != nil {
		t.Fatal(err)
	}
	if _, err := review("own"); err != nil {
		t.Fatal(err)
	}
	row := r.record("tasks", "own")
	audit := r.records("humanAudit")
	if row["status"] != "completed" || len(audit) != 1 || audit[0]["action"] != "review.accept" || audit[0]["target"] != row["reviewMessageId"] {
		t.Fatalf("review and audit were not saved together: %+v %+v", row, audit)
	}
	if err := r.transact(func(tx *btx) { tx.remove("humanSessions", sessionID) }); err != nil {
		t.Fatal(err)
	}
	_, err = p.mutate(req, key, "files", object{"name": "fixture.txt", "data": "Zml4dHVyZQ=="})
	assertShareStatus(t, err, http.StatusUnauthorized)
}

func TestSharedWriteUsesResourceVisibilityAtCommit(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	p := newPeople(r)
	const botID, roomID, personID = "share-bot", "share-room", "share-person"
	setPrivate := func(private bool) {
		t.Helper()
		if err := r.change(ctx, func(st *teamState) error {
			st.objectField("bots")[botID] = object{"id": botID, "name": "Shared fixture", "private": private}
			st.touchEntity("bots", botID)
			st.objectField("rooms")[roomID] = object{"id": roomID, "name": "Fixture room", "members": []any{botID}}
			st.touchEntity("rooms", roomID)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setPrivate(false)
	if err := r.transact(func(tx *btx) {
		tx.put("humanPeople", object{"id": personID, "teamId": botWorkspaceID,
			"permissions": object{"bot:" + botID: "chat", "room:" + roomID: "chat"}})
	}); err != nil {
		t.Fatal(err)
	}
	checks := []string{"bot:" + botID, "room:" + roomID}
	for _, key := range checks {
		// Model a request that read its grant before the owner changed privacy.
		if _, _, err := p.rights(personID, key, "chat"); err != nil {
			t.Fatal(err)
		}
		if err := r.transact(func(tx *btx) { requireSharePermission(tx, personID, key, "chat") }); err != nil {
			t.Fatal(err)
		}
	}
	setPrivate(true)
	for _, key := range checks {
		err := r.transact(func(tx *btx) { requireSharePermission(tx, personID, key, "chat") })
		assertShareStatus(t, err, http.StatusNotFound)
	}
}

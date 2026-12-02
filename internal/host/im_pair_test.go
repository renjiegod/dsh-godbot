package host

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMigratedIMPairRejectIsScopedAndDurable(t *testing.T) {
	ctx := t.Context()
	const connectionID = "im_12345678"
	const otherID = "im_87654321"
	const credential = "IM_TELEGRAM_123456_TOKEN"
	const unrelated = "UNRELATED_PAIR_FIXTURE"
	rejected := object{"id": "sender-reject", "name": "Reject", "chatKey": "reject-chat", "chatKind": "direct", "at": 11}
	retained := object{"id": "sender-keep", "name": "Keep", "chatKey": "keep-chat", "chatKind": "group", "at": 12}
	connection := object{
		"id": connectionID, "platform": "telegram", "botId": "fixture-bot", "enabled": true,
		"secrets": object{"token": credential}, "account": object{"id": "fixture-connection", "name": "Fixture"},
		"requests": []any{rejected, retained},
		"paired":   []any{object{"id": "existing-pair", "name": "Existing", "at": 10}},
		"chats":    object{"keep-chat": object{"kind": "group", "title": "Keep chat", "target": object{"roomId": "fixture-room"}}},
	}
	connections := object{
		connectionID: connection,
		otherID:      object{"id": otherID, "platform": "slack", "requests": []any{rejected}},
	}

	r, _ := openConnectorRuntime(t)
	seedIMRemoval(t, r, connections, nil)
	for _, name := range []string{credential, unrelated} {
		if err := r.setSecret(ctx, name, "synthetic-"+name, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	readVault := func(r *Runtime) ([]byte, []byte) {
		t.Helper()
		data, err := os.ReadFile(r.cfg.Vault.Path)
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := r.secretSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return data, metadata
	}
	vault, vaultMetadata := readVault(r)
	checkVault := func(r *Runtime) {
		t.Helper()
		data, metadata := readVault(r)
		if !bytes.Equal(data, vault) || !bytes.Equal(metadata, vaultMetadata) {
			t.Fatal("IM pairing changed vault bytes or credential metadata")
		}
	}
	readIM := func(r *Runtime) []byte {
		t.Helper()
		var state []byte
		r.read(func(st *teamState) { state = mustJSON(st.fields["im"]) })
		return state
	}
	initial := readIM(r)
	const address = "127.0.0.1:32761"
	client := func(r *Runtime) (*team.Service, func(*http.Cookie, team.Request) *httptest.ResponseRecorder, *http.Cookie) {
		t.Helper()
		service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r})
		server, login, err := httpapi.New(address, service, httpapi.NewHub())
		if err != nil {
			t.Fatal(err)
		}
		auth := httptest.NewRecorder()
		server.ServeHTTP(auth, httptest.NewRequestWithContext(ctx, http.MethodGet, login, nil))
		cookies := auth.Result().Cookies()
		if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
			t.Fatalf("browser login = %d", auth.Code)
		}
		post := func(cookie *http.Cookie, request team.Request) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/api/godbot/team", bytes.NewReader(mustJSON(request)))
			req.Header.Set("Origin", "http://"+address)
			req.Header.Set("Content-Type", "application/json")
			if cookie != nil {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			return rec
		}
		return service, post, cookies[0]
	}
	decodeReply := func(rec *httptest.ResponseRecorder) team.Reply {
		t.Helper()
		var response team.Reply
		if err := json.Unmarshal(rec.Body.Bytes(), &response); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("team request = %d %s", rec.Code, rec.Body.String())
		}
		return response
	}
	expectFault := func(response team.Reply, code, message string) {
		t.Helper()
		if response.OK || response.Error == nil || response.Error.Code != code || response.Error.Message != message {
			t.Fatalf("wanted %s with %q, got %+v", code, message, response.Error)
		}
	}
	pair := func(connection, sender string, allow bool) team.Request {
		return team.Request{Endpoint: "im-pair", Payload: mustJSON(object{"id": connection, "senderId": sender, "allow": allow})}
	}
	service, post, cookie := client(r)
	reject := pair(connectionID, "sender-reject", false)
	approve := pair(connectionID, "sender-reject", true)
	if response := post(nil, reject); response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous pair = %d", response.Code)
	}
	expectFault(service.Call(ctx, team.RemotePeer, reject), "bot/forbidden", "IM connection settings require the profile owner.")
	expectFault(decodeReply(post(cookie, approve)), "bot/unavailable", "Approving IM pairing requires the live IM runtime.")
	expectFault(decodeReply(post(cookie, pair("missing", "sender-reject", false))), "bot/refused", "No such IM bot")
	expectFault(decodeReply(post(cookie, pair(connectionID, "missing", false))), "bot/refused", "This request is gone")

	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_im_pair BEFORE UPDATE ON team_fields
		WHEN NEW.name='im' BEGIN SELECT RAISE(ABORT,'fixture pairing error'); END`); err != nil {
		t.Fatal(err)
	}
	failed := decodeReply(post(cookie, reject))
	if failed.OK || failed.Error == nil || failed.Error.Code != "bot/internal" {
		t.Fatalf("forced write failure = %+v", failed)
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER deny_im_pair"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readIM(r), initial) {
		t.Fatal("an unsuccessful request changed the IM connection state")
	}
	checkVault(r)

	if response := decodeReply(post(cookie, reject)); !response.OK || response.Value == nil || *response.Value != true {
		t.Fatalf("authenticated rejection = %+v", response)
	}
	expectFault(decodeReply(post(cookie, reject)), "bot/refused", "This request is gone")
	wantConnection := maps.Clone(connection)
	wantConnection["requests"] = []any{retained}
	wantConnections := maps.Clone(connections)
	wantConnections[connectionID] = wantConnection
	want := mustJSON(object{"connections": wantConnections, "retainedField": "fixture"})
	if !bytes.Equal(readIM(r), want) {
		t.Fatal("rejecting a pairing changed unrelated IM state")
	}
	checkVault(r)

	r.Close()
	reopened, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	_, post, cookie = client(reopened)
	expectFault(decodeReply(post(cookie, reject)), "bot/refused", "This request is gone")
	expectFault(decodeReply(post(cookie, pair(connectionID, "sender-keep", true))), "bot/unavailable", "Approving IM pairing requires the live IM runtime.")
	if !bytes.Equal(readIM(reopened), want) {
		t.Fatal("restarted IM state did not retain the rejection")
	}
	state := decodeReply(post(cookie, team.Request{Endpoint: "state"}))
	if !state.OK || state.Value == nil {
		t.Fatalf("restarted state read = %+v", state)
	}
	var view object
	if err := json.Unmarshal(mustJSON(*state.Value), &view); err != nil {
		t.Fatal(err)
	}
	for _, row := range objects(obj(view["im"])["connections"]) {
		if row["id"] == connectionID {
			want := mustJSON(team.IMConnectionView(wantConnection))
			if !bytes.Equal(mustJSON(row), want) {
				t.Fatal("authenticated IM state did not retain the rejected request removal")
			}
			checkVault(reopened)
			return
		}
	}
	t.Fatal("authenticated IM state omitted the migrated connection")
}

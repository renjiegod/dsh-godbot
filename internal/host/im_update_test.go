package host

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMigratedIMUpdateIsScopedAndDurable(t *testing.T) {
	ctx := t.Context()
	const id = "im_11223344"
	const credential = "IM_FEISHU_112233_APP_SECRET"
	const value = "fixture-provider-credential"
	const unrelated = "UNRELATED_TEST_SECRET"

	r, _ := openConnectorRuntime(t)
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		for _, bot := range []string{"before", "after"} {
			if err := tx.PutEntity("bots", bot, mustJSON(object{"id": bot, "name": bot})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	seedIMRemoval(t, r, object{
		id: object{
			"id": id, "platform": "feishu", "botId": "before", "createdAt": 11,
			"settings": object{"domain": "lark", "appId": "app-fixture", "appSecret": "private-setting"},
			"account":  object{"id": "account", "name": "Fixture", "token": "private-account"},
			"secrets":  object{"appSecret": credential}, "paired": []any{object{"id": "person"}},
			"requests": []any{object{"id": "pending"}}, "chats": object{"room": object{"title": "Existing chat"}},
		},
		"im_88776655": object{"id": "im_88776655", "platform": "slack", "botId": "before", "enabled": true},
	}, nil)
	for item, content := range map[string]string{credential: value, unrelated: "fixture-unrelated"} {
		if err := r.setSecret(ctx, item, content, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	settings, err := r.secretSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r})
	request := func(patch object) team.Request {
		patch["id"] = id
		return team.Request{Endpoint: "im-update", Payload: mustJSON(patch)}
	}
	expectFault := func(reply team.Reply, code string) {
		t.Helper()
		if reply.OK || reply.Error == nil || reply.Error.Code != code {
			t.Fatalf("wanted %s: %+v", code, reply)
		}
	}
	checkRow := func(service *team.Service, bot string, enabled bool) json.RawMessage {
		t.Helper()
		state := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "state"})
		if !state.OK || state.Value == nil {
			t.Fatalf("state read failed: %+v", state)
		}
		var view object
		if err := json.Unmarshal(mustJSON(*state.Value), &view); err != nil {
			t.Fatal(err)
		}
		rows := objects(obj(view["im"])["connections"])
		index := slices.IndexFunc(rows, func(row object) bool { return row["id"] == id })
		if len(rows) != 2 || index < 0 || rows[index]["botId"] != bot || rows[index]["enabled"] != enabled {
			t.Fatalf("unexpected connections: %+v", rows)
		}
		other := rows[1-index]
		if other["id"] != "im_88776655" || other["botId"] != "before" || other["enabled"] != true {
			t.Fatalf("unrelated connection changed: %+v", other)
		}
		row := rows[index]
		if obj(row["settings"])["domain"] != "lark" || obj(row["account"])["id"] != "account" ||
			len(objects(row["paired"])) != 1 || len(objects(row["requests"])) != 1 ||
			obj(obj(row["chats"])["room"])["title"] != "Existing chat" || !slices.Equal(strs(row["secrets"]), []string{"appSecret"}) {
			t.Fatalf("existing connection metadata changed: %+v", row)
		}
		raw := mustJSON(row)
		for _, private := range []string{credential, value, "private-setting", "private-account"} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("public connection exposed a private value")
			}
		}
		return raw
	}
	expectFault(service.Call(ctx, team.RemotePeer, request(object{"botId": "after"})), "bot/forbidden")
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	expectFault(readonly.Call(ctx, team.BrowserOwner, request(object{"enabled": false})), "bot/read-only")
	expectFault(service.Call(ctx, team.BrowserOwner, request(object{"botId": "after", "fields": nil})), "bot/unavailable")
	expectFault(service.Call(ctx, team.BrowserOwner, request(object{"botId": "after", "enabled": true})), "bot/unavailable")
	expectFault(service.Call(ctx, team.BrowserOwner, request(object{"botId": "missing", "enabled": false})), "bot/refused")
	expectFault(service.Call(ctx, team.BrowserOwner, request(object{"enabled": "false"})), "bot/invalid")

	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_im_update BEFORE UPDATE ON team_fields
		WHEN NEW.name='im' BEGIN SELECT RAISE(ABORT,'fixture settings error'); END`); err != nil {
		t.Fatal(err)
	}
	expectFault(service.Call(ctx, team.BrowserOwner, request(object{"botId": "after", "enabled": false})), "bot/internal")
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER deny_im_update"); err != nil {
		t.Fatal(err)
	}
	checkRow(service, "before", true)

	// Exercise the browser's production session and team protocol.
	const address = "127.0.0.1:32761"
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	post := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/api/godbot/team", bytes.NewReader(mustJSON(request(object{"botId": "after"}))))
		req.Header.Set("Origin", "http://"+address)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous update = %d", rec.Code)
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("browser login = %d", auth.Code)
	}
	rec := post(cookies[0])
	var written team.Reply
	if err := json.Unmarshal(rec.Body.Bytes(), &written); rec.Code != http.StatusOK || err != nil || !written.OK || written.Value == nil {
		t.Fatalf("authenticated update = %d %s", rec.Code, rec.Body.String())
	}
	if state := checkRow(service, "after", true); !bytes.Equal(state, mustJSON(*written.Value)) {
		t.Fatal("update receipt differs from the public state")
	}
	if reply := service.Call(ctx, team.PhoneOwner, request(object{"enabled": false})); !reply.OK {
		t.Fatalf("paired owner update failed: %+v", reply)
	}
	checkRow(service, "after", false)

	r.Close()
	again, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	checkRow(team.NewService(team.NewRepository(again.home, nil), team.Config{Writer: again}), "after", false)
	if got, err := again.secretSettings(ctx); err != nil || !bytes.Equal(got, settings) {
		t.Fatal("updating the IM connection changed credential metadata")
	}
	for item, want := range map[string]string{credential: value, unrelated: "fixture-unrelated"} {
		if got, found := again.secretValue(item); !found || got != want {
			t.Fatal("updating the IM connection changed a vault value")
		}
	}
}

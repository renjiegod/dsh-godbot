package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	fixtureTelegramBotA = "im-fixture-a"
	fixtureTelegramBotB = "im-fixture-b"
	fixtureSameAccount  = "123456789"
	fixtureOldIMToken   = fixtureSameAccount + ":synthetic-original-token"
	fixtureNewIMToken   = fixtureSameAccount + ":synthetic-replaced-token"
	fixtureOtherIMToken = "987654321:synthetic-other-token"
)

func telegramIMFixture(t *testing.T, transport http.RoundTripper) *Runtime {
	t.Helper()
	r, _ := openConnectorRuntime(t)
	if err := r.home.Write(t.Context(), func(tx *store.WriteTx) error {
		for _, id := range []string{fixtureTelegramBotA, fixtureTelegramBotB} {
			if err := tx.PutEntity("bots", id, mustJSON(object{"id": id, "name": id})); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	config := r.cfg
	r.Close()
	config.telegramAccountTransport = transport
	reopened, err := Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	return reopened
}

func telegramIMTeam(r *Runtime) *team.Service {
	return team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r})
}

func telegramIMCall(t *testing.T, service *team.Service, caller team.Caller, endpoint string, payload object) team.Reply {
	t.Helper()
	return service.Call(t.Context(), caller, team.Request{Endpoint: endpoint, Payload: mustJSON(payload)})
}

func telegramIMBrowser(t *testing.T, service *team.Service) func(bool, team.Request) *httptest.ResponseRecorder {
	t.Helper()
	const address = "127.0.0.1:32761"
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequestWithContext(t.Context(), http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("browser login = %d", auth.Code)
	}
	return func(authenticated bool, request team.Request) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/api/godbot/team", bytes.NewReader(mustJSON(request)))
		req.Header.Set("Origin", "http://"+address)
		req.Header.Set("Content-Type", "application/json")
		if authenticated {
			req.AddCookie(cookies[0])
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
}

func registerFixtureTelegramIM(t *testing.T, service *team.Service) string {
	t.Helper()
	got := telegramIMCall(t, service, team.BrowserOwner, "im-add", object{
		"platform": "telegram", "botId": fixtureTelegramBotA, "fields": object{"token": fixtureOldIMToken},
	})
	id := str(imFixtureResult(t, got)["id"])
	if !imConnectionID.MatchString(id) {
		t.Fatal("registered an invalid IM connection identifier")
	}
	return id
}

func imFixtureResult(t *testing.T, reply team.Reply) object {
	t.Helper()
	if !reply.OK || reply.Value == nil {
		t.Fatalf("expected successful IM response: %+v", reply.Error)
	}
	var result object
	if err := decode(mustJSON(*reply.Value), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func fixtureProviderAccount(token, username string) *http.Response {
	id, _, _ := strings.Cut(token, ":")
	body := fmt.Sprintf(`{"ok":true,"result":{"id":%s,"is_bot":true,"username":%q}}`, id, username)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func requestFixtureTelegramToken(req *http.Request) (string, error) {
	if req.Method != http.MethodPost || req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" ||
		req.URL.RawQuery != "" || !strings.HasPrefix(req.URL.Path, "/bot") || !strings.HasSuffix(req.URL.Path, "/getMe") {
		return "", fmt.Errorf("unexpected fixture Telegram request")
	}
	return strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/bot"), "/getMe"), nil
}

func TestTelegramIMCredentialRefresh(t *testing.T) {
	var calls int
	r := telegramIMFixture(t, registrationTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		token, err := requestFixtureTelegramToken(req)
		if err != nil {
			return nil, err
		}
		switch token {
		case fixtureOldIMToken:
			return fixtureProviderAccount(token, "fixture_before"), nil
		case fixtureNewIMToken:
			return fixtureProviderAccount(token, "fixture_after"), nil
		case fixtureOtherIMToken:
			return fixtureProviderAccount(token, "other_fixture_bot"), nil
		default:
			return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(
				fmt.Sprintf(`{"ok":false,"description":%q}`, token),
			))}, nil
		}
	}))
	ctx := t.Context()
	service := telegramIMTeam(r)
	const id = "im_12345678"
	name := imSecretName(id, "telegram", "TOKEN")
	chats := object{"42": object{"title": "fixture chat", "kind": "direct"}}
	paired := []any{object{"id": "42", "name": "fixture account"}}
	seedIMRemoval(t, r, object{id: object{
		"id": id, "platform": "telegram", "botId": fixtureTelegramBotA, "enabled": false,
		"account": object{"id": fixtureSameAccount, "name": "@fixture_before"},
		"secrets": object{"token": name}, "chats": chats, "paired": paired, "createdAt": 1,
	}}, nil)
	if err := r.setSecret(ctx, name, fixtureOldIMToken, "Telegram IM bot"); err != nil {
		t.Fatal(err)
	}
	keptChats, keptPairs := mustJSON(chats), mustJSON(paired)
	const unrelated = "UNRELATED_IM_REFRESH"
	if err := r.setSecret(ctx, unrelated, "unrelated-value", "Fixture"); err != nil {
		t.Fatal(err)
	}
	saved, err := r.secretSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, rows, err := layoutDocument(saved)
	if err != nil {
		t.Fatal(err)
	}
	oldRef := str(rows[0]["vaultItem"])
	post := telegramIMBrowser(t, service)
	call := func(caller team.Caller, fields object, changes object) team.Reply {
		t.Helper()
		payload := object{"id": id, "fields": fields}
		for key, value := range changes {
			payload[key] = value
		}
		request := team.Request{Endpoint: "im-update", Payload: mustJSON(payload)}
		if caller != team.BrowserOwner {
			return service.Call(ctx, caller, request)
		}
		response := post(true, request)
		var reply team.Reply
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &reply) != nil {
			t.Fatalf("invalid HTTP response to credential update: %d", response.Code)
		}
		return reply
	}
	fault := func(reply team.Reply, code string) {
		t.Helper()
		if reply.OK || reply.Error == nil || reply.Error.Code != code || bytes.Contains(mustJSON(reply), []byte("synthetic-")) {
			t.Fatalf("expected a sanitized %s response", code)
		}
	}
	currentAccount := func(s *team.Service) object {
		t.Helper()
		state := imFixtureResult(t, telegramIMCall(t, s, team.BrowserOwner, "state", nil))
		im := obj(state["im"])
		for _, raw := range listOf(im["connections"]) {
			if row := obj(raw); str(row["id"]) == id {
				return row
			}
		}
		t.Fatal("IM state does not contain the registered account")
		return nil
	}
	before := mustJSON(currentAccount(service))
	next := object{"token": fixtureNewIMToken}
	anonymous := post(false, team.Request{Endpoint: "im-update", Payload: mustJSON(object{"id": id, "fields": next})})
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous credential update = %d", anonymous.Code)
	}
	vault := r.cfg.Vault
	r.cfg.Vault = nil
	fault(call(team.BrowserOwner, next, nil), "bot/unavailable")
	r.cfg.Vault = vault
	fault(call(team.RemotePeer, next, nil), "bot/forbidden")
	fault(call(team.BrowserOwner, next, object{"enabled": true}), "bot/unavailable")
	fault(call(team.BrowserOwner, next, object{"botId": "missing"}), "bot/refused")
	if calls != 0 {
		t.Fatal("invalid or unauthorized update checked a provider credential")
	}
	imFixtureResult(t, call(team.BrowserOwner, object{}, nil))
	fault(call(team.BrowserOwner, object{"token": fixtureOtherIMToken}, nil), "bot/refused")
	fault(call(team.BrowserOwner, object{"token": fixtureSameAccount + ":synthetic-provider-denied"}, nil), "bot/refused")
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_im_refresh BEFORE UPDATE ON team_fields
		WHEN NEW.name='im' BEGIN SELECT RAISE(ABORT,'fixture IM update rejection'); END`); err != nil {
		t.Fatal(err)
	}
	fault(call(team.BrowserOwner, next, nil), "bot/internal")
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER deny_im_refresh"); err != nil {
		t.Fatal(err)
	}
	afterFailure, err := r.secretSettings(ctx)
	if err != nil || !bytes.Equal(saved, afterFailure) || !bytes.Equal(before, mustJSON(currentAccount(service))) {
		t.Fatal("failed refresh changed SQLite configuration or credential metadata")
	}
	items, err := r.cfg.Vault.Items()
	if err != nil || !slices.Contains(items, oldRef) || !slices.Contains(items, secretVaultItem(unrelated)) || len(items) != 2 {
		t.Fatal("failed refresh changed the existing vault entries or left a staged credential")
	}

	// The publication can succeed while the cleanup acknowledgment fails.
	// Restart must finish the old cleanup without dropping the new credential.
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER keep_im_refresh_cleanup BEFORE DELETE ON records
		WHEN OLD.collection='im-removal-cleanup' BEGIN SELECT RAISE(ABORT,'fixture cleanup acknowledgment failure'); END`); err != nil {
		t.Fatal(err)
	}
	view := imFixtureResult(t, call(team.BrowserOwner, next, object{"enabled": false, "botId": fixtureTelegramBotB}))
	if view["enabled"] != false || view["botId"] != fixtureTelegramBotB || str(obj(view["account"])["id"]) != fixtureSameAccount ||
		str(obj(view["account"])["name"]) != "@fixture_after" || !bytes.Equal(mustJSON(view["chats"]), keptChats) ||
		!bytes.Equal(mustJSON(view["paired"]), keptPairs) || !slices.Equal(strs(view["secrets"]), []string{"token"}) ||
		bytes.Contains(mustJSON(view), []byte(name)) || bytes.Contains(mustJSON(view), []byte(fixtureNewIMToken)) {
		t.Fatal("refresh changed the connection identity or leaked credentials")
	}
	metadata, err := r.secretSettings(ctx)
	if err != nil || bytes.Contains(metadata, []byte(fixtureNewIMToken)) {
		t.Fatal("replacement credential leaked into SQLite")
	}
	_, rows, err = layoutDocument(metadata)
	if err != nil || len(rows) != 2 || rows[0]["name"] != name || !teamVaultRef(name, str(rows[0]["vaultItem"])) || rows[0]["vaultItem"] == oldRef {
		t.Fatal("refresh failed to publish a new vault reference")
	}
	newRef := str(rows[0]["vaultItem"])
	if val, exists, err := r.cfg.Vault.Get(newRef); err != nil || !exists || val != fixtureNewIMToken {
		t.Fatal("new credential is not available in the vault")
	}
	if exists, err := r.cfg.Vault.Has(oldRef); err != nil || exists {
		t.Fatal("superseded vault entry was retained")
	}
	data, found, err := r.home.ReadRecord(ctx, imRemovalRecords, id)
	var cleanup imRemoval
	if err != nil || !found || json.Unmarshal(data, &cleanup) != nil || !cleanup.KeepConnection || !slices.Equal(cleanup.VaultRefs, []string{oldRef}) {
		t.Fatal("credential refresh did not retain its pending cleanup acknowledgment")
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER keep_im_refresh_cleanup"); err != nil {
		t.Fatal(err)
	}
	persisted := mustJSON(currentAccount(service))
	r.Close()
	reopened, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if !bytes.Equal(persisted, mustJSON(currentAccount(telegramIMTeam(reopened)))) {
		t.Fatal("restart changed the public token rotation result")
	}
	if records, err := reopened.home.ReadRecords(ctx, imRemovalRecords); err != nil || len(records) != 0 {
		t.Fatal("restart retained the completed cleanup marker")
	}
	if value, found := reopened.secretValue(name); !found || value != fixtureNewIMToken {
		t.Fatal("restart did not retain the new token")
	}
	if value, found := reopened.secretValue(unrelated); !found || value != "unrelated-value" {
		t.Fatal("token rotation changed an unrelated credential")
	}
}

func TestTelegramIMRefreshRejectsConcurrentChange(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	r := telegramIMFixture(t, registrationTransport(func(req *http.Request) (*http.Response, error) {
		token, err := requestFixtureTelegramToken(req)
		if err != nil {
			return nil, err
		}
		if token == fixtureNewIMToken {
			close(started)
			select {
			case <-resume:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return fixtureProviderAccount(token, "fixture_bot"), nil
	}))
	service := telegramIMTeam(r)
	id := registerFixtureTelegramIM(t, service)
	imFixtureResult(t, telegramIMCall(t, service, team.BrowserOwner, "im-update", object{"id": id, "enabled": false}))
	done := make(chan team.Reply, 1)
	go func() {
		done <- service.Call(t.Context(), team.BrowserOwner, team.Request{Endpoint: "im-update",
			Payload: mustJSON(object{"id": id, "fields": object{"token": fixtureNewIMToken}})})
	}()
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	select {
	case <-started:
	case reply := <-done:
		t.Fatalf("credential check ended before the concurrent edit: %+v", reply.Error)
	}
	reassigned := telegramIMCall(t, service, team.BrowserOwner, "im-update", object{"id": id, "botId": fixtureTelegramBotB})
	if !reassigned.OK {
		t.Fatalf("the saved configuration could not be edited during verification: %+v", reassigned.Error)
	}
	release()
	if reply := <-done; reply.OK || reply.Error == nil || reply.Error.Code != "bot/stale" {
		t.Fatalf("concurrent configuration change was not detected: %+v", reply.Error)
	}
	if value, found := r.secretValue(imSecretName(id, "telegram", "TOKEN")); !found || value != fixtureOldIMToken {
		t.Fatal("stale refresh replaced the existing token")
	}
}

func TestTelegramIMRefreshRecoveryPreservesPublishedCredential(t *testing.T) {
	ctx := t.Context()
	r := telegramIMFixture(t, registrationTransport(func(req *http.Request) (*http.Response, error) {
		token, err := requestFixtureTelegramToken(req)
		if err != nil {
			return nil, err
		}
		return fixtureProviderAccount(token, "fixture_bot"), nil
	}))
	id := registerFixtureTelegramIM(t, telegramIMTeam(r))
	name := imSecretName(id, "telegram", "TOKEN")
	abandoned := secretVaultItem(name) + ":" + uuid.NewString()
	record := imRemoval{Platform: "telegram", VaultRefs: []string{abandoned}, KeepConnection: true}
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		return tx.PutRecord(imRemovalRecords, id, mustJSON(record))
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.cfg.Vault.Put(abandoned, fixtureNewIMToken); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.home.Dir, "im")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeState := filepath.Join(path, id+".json")
	if err := os.WriteFile(runtimeState, []byte("fixture runtime state"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Close()
	reopened, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if found, err := reopened.cfg.Vault.Has(abandoned); err != nil || found {
		t.Fatal("restart retained an orphaned token")
	}
	if value, found := reopened.secretValue(name); !found || value != fixtureOldIMToken {
		t.Fatal("restart purged the published token")
	}
	if _, found, err := reopened.home.ReadRecord(ctx, imRemovalRecords, id); err != nil || found {
		t.Fatal("restart retained the completed cleanup record")
	}
	if content, err := os.ReadFile(runtimeState); err != nil || string(content) != "fixture runtime state" {
		t.Fatal("credential recovery removed the connection's runtime state")
	}
}

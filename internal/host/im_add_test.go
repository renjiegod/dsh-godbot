package host

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

type registrationTransport func(*http.Request) (*http.Response, error)

func (f registrationTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestTelegramIMRegistrationStagesDisabledConnection(t *testing.T) {
	ctx := t.Context()
	const botID = "registration-fixture"
	const token = "123456789:synthetic-token-fixture"
	const unrelated = "UNRELATED_REGISTRATION_FIXTURE"
	r, _ := openConnectorRuntime(t)
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		return tx.PutEntity("bots", botID, mustJSON(object{"id": botID, "name": "Test Bot"}))
	}); err != nil {
		t.Fatal(err)
	}
	r.Close()
	config := r.cfg
	var mode, calls int
	config.telegramRegistrationTransport = registrationTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" || req.URL.Path != "/bot"+token+"/getMe" ||
			req.URL.RawQuery != "" || req.Method != http.MethodPost {
			t.Error("registration attempted an unexpected request")
			return nil, fmt.Errorf("synthetic transport refused request")
		}
		response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
		body := `{"ok":true,"result":{"id":123456789,"is_bot":true,"username":"fixture_bot"}}`
		switch mode {
		case 1:
			body = `{"ok":true,"result":{"id":87654321,"username":"different_bot"}}`
		case 2:
			response.StatusCode = http.StatusUnauthorized
			body = `{"ok":false,"description":"` + token + `"}`
		case 3:
			response.StatusCode = http.StatusTemporaryRedirect
			response.Header.Set("Location", "https://invalid.example/")
		}
		response.Body = io.NopCloser(strings.NewReader(body))
		return response, nil
	})
	r, err := Open(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	seedIMRemoval(t, r, object{"legacy": object{"id": "legacy", "platform": "feishu", "retained": true}}, nil)
	if err := r.setSecret(ctx, unrelated, "synthetic-unrelated", "Fixture"); err != nil {
		t.Fatal(err)
	}
	metadata, err := r.secretSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := func(service *team.Service) object {
		t.Helper()
		result := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "state"})
		if !result.OK || result.Value == nil {
			t.Fatalf("state read failed: %+v", result)
		}
		var view object
		if err := decode(mustJSON(*result.Value), &view); err != nil {
			t.Fatal(err)
		}
		return obj(view["im"])
	}
	service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r})
	request := func(platform, bot, credential string) team.Request {
		return team.Request{Endpoint: "im-add", Payload: mustJSON(object{
			"platform": platform, "botId": bot, "fields": object{"token": credential, "endpoint": "https://invalid.example/"},
		})}
	}
	add := request("telegram", botID, "  "+token+"  ")
	expectFault := func(result team.Reply, code string) {
		t.Helper()
		if result.OK || result.Error == nil || result.Error.Code != code || bytes.Contains(mustJSON(result), []byte(token)) {
			t.Fatalf("missing or unsanitized %s response", code)
		}
	}
	original := mustJSON(state(service))
	r.cfg.telegramRegistrationTransport = nil
	expectFault(service.Call(ctx, team.BrowserOwner, add), "bot/unavailable")
	r.cfg.telegramRegistrationTransport = config.telegramRegistrationTransport
	expectFault(service.Call(ctx, team.RemotePeer, add), "bot/forbidden")
	expectFault(service.Call(ctx, team.BrowserOwner, request("weixin", botID, token)), "bot/unavailable")
	expectFault(service.Call(ctx, team.BrowserOwner, request("telegram", "unknown", token)), "bot/refused")
	expectFault(service.Call(ctx, team.BrowserOwner, request("telegram", botID, "invalid")), "bot/refused")
	if calls != 0 {
		t.Fatal("invalid or unauthorized registration checked a credential")
	}
	for _, mode = range []int{1, 2, 3} {
		expectFault(service.Call(ctx, team.BrowserOwner, add), "bot/refused")
	}
	if calls != 3 {
		t.Fatalf("unexpected credential checks, including redirects: %d", calls)
	}
	mode = 0

	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_im_registration BEFORE UPDATE ON team_fields
		WHEN NEW.name='im' BEGIN SELECT RAISE(ABORT,'fixture IM publication failure'); END`); err != nil {
		t.Fatal(err)
	}
	expectFault(service.Call(ctx, team.BrowserOwner, add), "bot/internal")
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER deny_im_registration"); err != nil {
		t.Fatal(err)
	}
	current, err := r.secretSettings(ctx)
	if err != nil || !bytes.Equal(metadata, current) || !bytes.Equal(original, mustJSON(state(service))) {
		t.Fatal("failed registration changed preexisting SQLite state")
	}
	items, err := r.cfg.Vault.Items()
	if err != nil || !slices.Equal(items, []string{secretVaultItem(unrelated)}) {
		t.Fatal("failed registration left a credential in the vault")
	}

	result := service.Call(ctx, team.BrowserOwner, add)
	if !result.OK || result.Value == nil {
		t.Fatalf("registration failed: %+v", result.Error)
	}
	var row object
	if err := decode(mustJSON(*result.Value), &row); err != nil {
		t.Fatal(err)
	}
	id := str(row["id"])
	if !imConnectionID.MatchString(id) || row["enabled"] != false || row["botId"] != botID ||
		str(obj(row["account"])["id"]) != "123456789" || str(obj(row["account"])["name"]) != "@fixture_bot" ||
		!slices.Equal(strs(row["secrets"]), []string{"token"}) {
		t.Fatalf("registration returned an unexpected public row: %+v", row)
	}
	name := imSecretName(id, "telegram", "TOKEN")
	if raw := mustJSON(row); bytes.Contains(raw, []byte(name)) || bytes.Contains(raw, []byte(token)) {
		t.Fatal("public IM connection leaked the credential or its reference")
	}
	expectFault(service.Call(ctx, team.BrowserOwner, add), "bot/refused")
	persisted := mustJSON(state(service))
	current, err = r.secretSettings(ctx)
	if err != nil || bytes.Contains(current, []byte(token)) {
		t.Fatal("SQLite stored the raw credential")
	}
	_, rows, err := layoutDocument(current)
	if err != nil || len(rows) != 2 || rows[1]["name"] != name ||
		string(mustJSON(rows[1]["scope"])) != "[]" || !teamVaultRef(name, str(rows[1]["vaultItem"])) {
		t.Fatal("registration must save a connector-only vault reference")
	}
	if val, exists, err := r.cfg.Vault.Get(str(rows[1]["vaultItem"])); err != nil || !exists || val != token {
		t.Fatal("the registered token was not available in the encrypted vault")
	}
	if refs, err := r.home.ReadRecords(ctx, imRemovalRecords); err != nil || len(refs) != 0 {
		t.Fatal("registration did not clear its vault cleanup marker")
	}
	r.Close()
	reopened, err := Open(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if actual := state(team.NewService(team.NewRepository(reopened.home, nil), team.Config{Writer: reopened})); !bytes.Equal(persisted, mustJSON(actual)) {
		t.Fatal("restart changed the public IM state")
	}
	if val, exists := reopened.secretValue(name); !exists || val != token {
		t.Fatal("restart did not retain the registered credential")
	}
	if val, exists := reopened.secretValue(unrelated); !exists || val != "synthetic-unrelated" {
		t.Fatal("registration changed an unrelated vault item")
	}
}

func TestTelegramIMRegistrationRecoversStagedCredential(t *testing.T) {
	ctx := t.Context()
	r, dir := openConnectorRuntime(t)
	const id = "im_abc12345"
	name := imSecretName(id, "telegram", "TOKEN")
	ref := secretVaultItem(name) + ":" + uuid.NewString()
	entry := imRemoval{Platform: "telegram", VaultRefs: []string{ref}, PendingAdd: true}
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		return tx.PutRecord(imRemovalRecords, id, mustJSON(entry))
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.cfg.Vault.Put(ref, "interrupted-fixture-token"); err != nil {
		t.Fatal(err)
	}
	runtimeFolder := filepath.Join(dir, "im")
	if err := os.Mkdir(runtimeFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(runtimeFolder, id+".json")
	if err := os.WriteFile(kept, []byte("unrelated runtime fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Close()
	reopened, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if exists, err := reopened.cfg.Vault.Has(ref); err != nil || exists {
		t.Fatal("restart retained a staged credential without a connection")
	}
	if _, found, err := reopened.home.ReadRecord(ctx, imRemovalRecords, id); err != nil || found {
		t.Fatal("restart did not clear the abandoned registration marker")
	}
	if actual, err := os.ReadFile(kept); err != nil || string(actual) != "unrelated runtime fixture" {
		t.Fatal("abandoned registration should not remove a runtime file")
	}
	if raw, err := reopened.secretSettings(ctx); err != nil || len(raw) != 0 {
		t.Fatal("the abandoned credential appeared in team secrets")
	}
}

package host

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func seedIMRemoval(t *testing.T, r *Runtime, connections object, extra object) {
	t.Helper()
	if err := r.change(t.Context(), func(st *teamState) error {
		st.fields["im"] = object{"connections": connections, "retainedField": "fixture"}
		st.touch("im")
		for k, v := range extra {
			st.fields[k] = v
			st.touch(k)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func removeIMRequest(id string) team.Request {
	return team.Request{Endpoint: "im-remove", Payload: mustJSON(object{"id": id})}
}

func checkIMRemoval(t *testing.T, r *Runtime, id string, exists bool) {
	t.Helper()
	ctx := t.Context()
	check := func(st *teamState) {
		im := obj(st.fields["im"])
		active := obj(obj(im["connections"])[id]) != nil
		if active != exists || im["retainedField"] != "fixture" {
			t.Fatalf("connection existence = %v, wanted %v", active, exists)
		}
	}
	r.read(check)
	st, err := loadState(ctx, r.home)
	if err != nil {
		t.Fatal(err)
	}
	check(st)
}

func TestMigratedIMRemovalNativeCleanupIsDurableAndScoped(t *testing.T) {
	r, dir := openConnectorRuntime(t)
	ctx := t.Context()
	const id = "im_11223344"
	const other = "im_11223355"
	const provider = "im_99887766"
	const owned = "IM_SLACK_112233_APP_TOKEN"
	const shared = "IM_SLACK_112233_BOT_TOKEN"
	const providerShared = "IM_TELEGRAM_998877_TOKEN"
	const user = "UNRELATED_TEST_SECRET"
	seedIMRemoval(t, r, object{
		id:       object{"id": id, "platform": "slack", "secrets": object{"appToken": owned, "botToken": shared, "unknown": user}},
		other:    object{"id": other, "platform": "slack", "secrets": object{"botToken": shared}},
		provider: object{"id": provider, "platform": "telegram", "secrets": object{"token": providerShared}},
	}, nil)
	for _, item := range []struct{ name, purpose string }{
		{owned, "Slack IM bot"}, {shared, "Slack IM bot"}, {providerShared, "Telegram IM bot"}, {user, "separate project"},
	} {
		if err := r.setSecret(ctx, item.name, "synthetic-value-for-"+item.name, item.purpose); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		return tx.PutCredentialRef("SYNTHETIC_PROVIDER_REFERENCE", secretVaultItem(providerShared), "ref")
	}); err != nil {
		t.Fatal(err)
	}
	oldSettings, err := r.secretSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foreign := t.TempDir()
	foreignRuntime := filepath.Join(foreign, id+".json")
	if err := os.WriteFile(foreignRuntime, []byte(`{"fixture":"unrelated runtime"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyIM := filepath.Join(dir, "im")
	if err := os.Symlink(foreign, legacyIM); err != nil {
		t.Fatal(err)
	}
	service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r})
	request := removeIMRequest(id)
	if fault := service.Call(ctx, team.RemotePeer, request); fault.OK || fault.Error.Code != "bot/forbidden" {
		t.Fatalf("non-owner removal = %+v", fault)
	}
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	if fault := readonly.Call(ctx, team.BrowserOwner, request); fault.OK || fault.Error.Code != "bot/read-only" {
		t.Fatalf("read-only removal = %+v", fault)
	}
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER deny_im_secret_update BEFORE UPDATE ON settings
		WHEN NEW.name='secrets' BEGIN SELECT RAISE(ABORT,'fixture secret metadata error'); END`); err != nil {
		t.Fatal(err)
	}
	if failure := service.Call(ctx, team.PhoneOwner, request); failure.OK || failure.Error.Code != "bot/internal" {
		t.Fatalf("failed transaction = %+v", failure)
	}
	checkIMRemoval(t, r, id, true)
	if got, err := r.secretSettings(ctx); err != nil || !bytes.Equal(got, oldSettings) {
		t.Fatal("failed removal changed the secrets document")
	}
	if _, found, err := r.home.ReadRecord(ctx, imRemovalRecords, id); err != nil || found {
		t.Fatal("failed removal created a cleanup marker")
	}
	if _, found, err := r.cfg.Vault.Get(secretVaultItem(owned)); err != nil || !found {
		t.Fatal("failed removal deleted a vault item")
	}
	if _, err := r.home.Main.ExecContext(ctx, `DROP TRIGGER deny_im_secret_update`); err != nil {
		t.Fatal(err)
	}
	// Exercise the production browser authentication and team contract.
	const address = "127.0.0.1:32760"
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	if auth.Code != http.StatusSeeOther || len(auth.Result().Cookies()) != 1 {
		t.Fatalf("browser login = %d", auth.Code)
	}
	post := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/api/godbot/team", bytes.NewReader(mustJSON(request)))
	post.Header.Set("Origin", "http://"+address)
	post.Header.Set("Content-Type", "application/json")
	post.AddCookie(auth.Result().Cookies()[0])
	response := httptest.NewRecorder()
	server.ServeHTTP(response, post)
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"ok":true,"value":true}` {
		t.Fatalf("frozen removal receipt = %d %s", response.Code, response.Body)
	}
	checkIMRemoval(t, r, id, false)
	checkIMRemoval(t, r, other, true)
	state := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "state"})
	if !state.OK || state.Value == nil {
		t.Fatal("updated team state could not be read")
	}
	var view object
	if err := decode(mustJSON(*state.Value), &view); err != nil {
		t.Fatal(err)
	}
	visible := objects(obj(view["im"])["connections"])
	if slices.ContainsFunc(visible, func(item object) bool { return str(item["id"]) == id }) ||
		!slices.ContainsFunc(visible, func(item object) bool { return str(item["id"]) == other }) {
		t.Fatal("state did not remove only the selected connection")
	}
	if _, found, err := r.home.ReadRecord(ctx, imRemovalRecords, id); err != nil || !found {
		t.Fatal("failed runtime file cleanup did not retain recovery marker")
	}
	if _, err := os.Stat(foreignRuntime); err != nil {
		t.Fatal("removal touched a foreign runtime file")
	}
	if secret, got := r.secretValue(owned); got || secret != "" {
		t.Fatal("removed metadata remained available from the cache")
	}
	if _, found, err := r.cfg.Vault.Get(secretVaultItem(owned)); err != nil || found {
		t.Fatal("the exclusively owned vault item was not deleted")
	}
	if duplicate := service.Call(ctx, team.BrowserOwner, request); duplicate.OK || duplicate.Error.Message != "No such IM bot" {
		t.Fatalf("repeat removal = %+v", duplicate)
	}
	if got := service.Call(ctx, team.BrowserOwner, removeIMRequest(provider)); !got.OK {
		t.Fatalf("removing a connection with a shared provider credential = %+v", got)
	}
	for _, name := range []string{shared, user, providerShared} {
		if _, found := r.secretValue(name); !found {
			t.Fatal("a shared or non-IM credential was lost")
		}
	}
	// Cleanup may be retried after a later user has saved this name again.
	if err := r.setSecret(ctx, owned, "synthetic newly created credential", "new unrelated purpose"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(legacyIM); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(legacyIM, 0o700); err != nil {
		t.Fatal(err)
	}
	ownedRuntime := filepath.Join(legacyIM, id+".json")
	if err := os.WriteFile(ownedRuntime, []byte(`{"fixture":"old runtime"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Close()
	again, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	checkIMRemoval(t, again, id, false)
	if _, found, err := again.home.ReadRecord(ctx, imRemovalRecords, id); err != nil || found {
		t.Fatal("restart did not settle the durable cleanup marker")
	}
	if value, found := again.secretValue(owned); !found || value != "synthetic newly created credential" {
		t.Fatal("startup cleanup deleted a later credential using the same name")
	}
	if _, err := os.Stat(ownedRuntime); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restart left the removed connection's locally owned runtime file")
	}
	if _, err := os.Stat(foreignRuntime); err != nil {
		t.Fatal("restart touched the unrelated runtime file")
	}
}

func TestMigratedIMRemovalLegacyEncryptedStore(t *testing.T) {
	for _, locked := range []bool{true, false} {
		t.Run(map[bool]string{true: "locked", false: "unlocked"}[locked], func(t *testing.T) {
			r, _ := openConnectorRuntime(t)
			ctx := t.Context()
			const id = "im_1234abcd"
			const name = "IM_TELEGRAM_1234AB_TOKEN"
			const passphrase = "synthetic layout passphrase"
			const sample = "synthetic value that remains encrypted"
			seedIMRemoval(t, r, object{id: object{"id": id, "platform": "telegram", "secrets": object{"token": name}}}, nil)
			raw, err := secrets.EncryptTeamFile(secrets.TeamPayload{Version: 1, Secrets: []secrets.Entry{
				{Name: name, Purpose: "Telegram IM bot", Value: sample},
				{Name: "UNRELATED", Purpose: "Another project", Value: "synthetic other", CreatedAt: 1234},
			}}, passphrase)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", raw) }); err != nil {
				t.Fatal(err)
			}
			if !locked {
				unlocked, handled := r.unlockSecrets(ctx, team.BrowserOwner, passphrase)
				if !handled || !unlocked.OK {
					t.Fatalf("legacy fixture unlock = %+v", unlocked)
				}
			}
			if err := r.removeMigratedIM(ctx, team.BrowserOwner, id); err != nil {
				t.Fatal(err)
			}
			checkIMRemoval(t, r, id, false)
			current, err := r.secretSettings(ctx)
			if err != nil || !secrets.IsEncryptedTeamFile(current) || bytes.Contains(current, []byte(sample)) {
				t.Fatal("legacy metadata persisted outside the encrypted layout")
			}
			if locked && !bytes.Equal(raw, current) {
				t.Fatal("locked legacy remove changed the original envelope")
			}
			payload, err := secrets.DecryptTeamFile(current, passphrase)
			if err != nil {
				t.Fatal(err)
			}
			if locked {
				if len(payload.Secrets) != 2 || payload.Secrets[0].Name != name {
					t.Fatal("locked best-effort removal deleted an encrypted credential")
				}
			} else if len(payload.Secrets) != 1 || payload.Secrets[0].Name != "UNRELATED" || payload.Secrets[0].CreatedAt != 1234 {
				t.Fatal("unlocked removal did not retain the other entry's values and metadata")
			}
		})
	}
}

func TestMigratedIMRemovalLeavesForeignVaultUntouched(t *testing.T) {
	ctx := t.Context()
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	vault := &secrets.Vault{Path: filepath.Join(t.TempDir(), "vault.json"), Keyring: &secrets.MemoryKeyring{}}
	r, err := Open(ctx, Config{Home: home, Vault: vault})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const id = "im_55667788"
	const name = "IM_TELEGRAM_556677_TOKEN"
	seedIMRemoval(t, r, object{id: object{"id": id, "platform": "telegram", "secrets": object{"token": name}}}, nil)
	if err := r.setSecret(context.Background(), name, "synthetic external reference", "Telegram IM bot"); err != nil {
		t.Fatal(err)
	}
	prior, err := os.ReadFile(vault.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.removeMigratedIM(ctx, team.BrowserOwner, id); err != nil {
		t.Fatal(err)
	}
	checkIMRemoval(t, r, id, false)
	if current, err := os.ReadFile(vault.Path); err != nil || !bytes.Equal(current, prior) {
		t.Fatal("removal changed the foreign vault bytes")
	}
	if _, found := r.secretValue(name); !found {
		t.Fatal("removal changed the foreign secret metadata")
	}
}

// This fixture locks only an in-memory keyring after its vault has been seeded.
type imRemovalKeyring struct {
	secrets.MemoryKeyring
	locked atomic.Bool
}

func (k *imRemovalKeyring) Get(service, account string) (string, error) {
	if k.locked.Load() {
		return "", secrets.ErrLocked
	}
	return k.MemoryKeyring.Get(service, account)
}

func TestMigratedIMRemovalRecoversUnavailableVault(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	home, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	keyring := &imRemovalKeyring{}
	vault := &secrets.Vault{Path: filepath.Join(dir, "vault.json"), Keyring: keyring}
	cfg := Config{Home: home, Vault: vault}
	r, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	const id = "im_55667799"
	const name = "IM_TELEGRAM_556677_TOKEN"
	seedIMRemoval(t, r, object{id: object{"id": id, "platform": "telegram", "secrets": object{"token": name}}}, nil)
	if err := r.setSecret(ctx, name, "synthetic recoverable credential", "Telegram IM bot"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(vault.Path)
	if err != nil {
		t.Fatal(err)
	}
	keyring.locked.Store(true)
	if err := r.removeMigratedIM(ctx, team.BrowserOwner, id); err != nil {
		t.Fatal(err)
	}
	checkIMRemoval(t, r, id, false)
	if _, found, err := home.ReadRecord(ctx, imRemovalRecords, id); err != nil || !found {
		t.Fatal("locked vault lost the removal continuation")
	}
	if current, err := os.ReadFile(vault.Path); err != nil || !bytes.Equal(current, before) {
		t.Fatal("locked vault was changed before it could be safely opened")
	}
	r.Close()
	keyring.locked.Store(false)
	again, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if _, found, err := vault.Get(secretVaultItem(name)); err != nil || found {
		t.Fatal("startup did not erase the deferred vault item")
	}
	if _, found, err := home.ReadRecord(ctx, imRemovalRecords, id); err != nil || found {
		t.Fatal("startup did not settle the deferred vault cleanup")
	}
}

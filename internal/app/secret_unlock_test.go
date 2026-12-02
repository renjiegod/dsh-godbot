package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/migrate"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestWritableHostUnlocksAndEditsMigratedEncryptedSecrets(t *testing.T) {
	const (
		passphrase = "isolated-migration-passphrase"
		initial    = "synthetic-secret-before-update-019"
		updated    = "synthetic-secret-after-update-027"
		other      = "synthetic-secret-untouched-063"
	)
	h := newG2Host(t)
	root := t.TempDir()
	copyRoot := filepath.Join(root, "source")
	if err := os.CopyFS(copyRoot, os.DirFS(filepath.Join("..", "..", "test", "fixtures", "go-migration", "v0.2.71"))); err != nil {
		t.Fatal(err)
	}
	source := migrate.Source{DshHome: filepath.Join(copyRoot, "dsh"), ShareHome: filepath.Join(copyRoot, "home", ".local", "share", "dsh-godbot"), Profile: "web"}
	original, err := secrets.EncryptTeamFile(secrets.TeamPayload{Version: 1, Secrets: []secrets.Entry{
		{Name: "MIGRATED_FIXTURE_KEY", Value: initial, Purpose: "before", Scope: secrets.Scope{All: true}, CreatedAt: 1, UpdatedAt: 2},
		{Name: "OTHER_FIXTURE_KEY", Value: other, Scope: secrets.Scope{All: true}, CreatedAt: 1, UpdatedAt: 2},
	}}, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(source.DshHome, "godbot", "web", "team-workspace", "secrets.json")
	if err := os.WriteFile(sourceFile, original, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(root, "snapshot")
	if _, err := migrate.Snapshot(source, snapshot); err != nil {
		t.Fatal(err)
	}
	h.home = filepath.Join(root, "go-home")
	vaultPath := filepath.Join(h.home, "vault.json")
	vault := &secrets.Vault{Path: vaultPath, Keyring: h.keyring}
	if _, err := migrate.Import(t.Context(), snapshot, h.home, migrate.Options{Vault: vault}); err != nil {
		t.Fatal(err)
	}
	rawFile := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return raw
	}
	originalVault := rawFile(vaultPath)
	assertNoCleartext := func(raw []byte) {
		t.Helper()
		for _, private := range []string{passphrase, initial, updated, other} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("the fixture received or persisted a private value in clear text")
			}
		}
	}
	db, err := store.OpenHome(t.Context(), h.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rawSetting := func() []byte {
		t.Helper()
		var result []byte
		if err := db.Read(t.Context(), func(tx *store.ReadTx) error {
			data, err := tx.Settings("secrets")
			result = data
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	call := func(endpoint string, payload any, fault string) []byte {
		t.Helper()
		result := h.try(endpoint, payload)
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		assertNoCleartext(raw)
		if fault == "" && !result.OK || fault != "" && (result.Error == nil || result.Error.Code != fault) {
			t.Fatalf("%s did not give expected result %q", endpoint, fault)
		}
		return result.Value
	}
	type vaultState struct {
		Mode, Source string
		Locked       bool
	}
	assertStatus := func(locked bool) {
		t.Helper()
		var state vaultState
		if err := json.Unmarshal(call("secret-store", nil, ""), &state); err != nil ||
			state.Mode != "encrypted" || state.Locked != locked || !locked && state.Source != "user" {
			t.Fatalf("unexpected secret store status, wanted locked=%v", locked)
		}
	}
	if !bytes.Equal(rawSetting(), original) {
		t.Fatal("migration changed the encrypted source envelope")
	}
	readonly := team.NewService(team.NewRepository(db, nil), team.Config{})
	request := func(endpoint string, body any) team.Request {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return team.Request{Endpoint: endpoint, Payload: raw}
	}
	unlock := request("secret-unlock", map[string]any{"passphrase": passphrase})
	if got := readonly.Call(t.Context(), team.RemotePeer, unlock); got.Error == nil || got.Error.Code != "bot/refused" {
		t.Fatal("a remote peer could unlock encrypted metadata")
	}
	if !readonly.Call(t.Context(), team.BrowserOwner, unlock).OK {
		t.Fatal("the read-only owner could not unlock metadata")
	}
	if got := readonly.Call(t.Context(), team.BrowserOwner, request("secret-set", map[string]any{"name": "MIGRATED_FIXTURE_KEY", "value": updated})); got.Error == nil || got.Error.Code != "bot/read-only" {
		t.Fatal("an unlocked read-only snapshot accepted a secret update")
	}
	h.start()
	assertStatus(true)
	call("secret-set", map[string]any{"name": "MIGRATED_FIXTURE_KEY", "value": updated}, "bot/refused")
	call("secret-unlock", map[string]any{"passphrase": "incorrect passphrase"}, "bot/refused")
	assertStatus(true)
	call("secret-unlock", map[string]any{"passphrase": passphrase}, "")
	assertStatus(false)
	if !bytes.Equal(rawSetting(), original) {
		t.Fatal("unlock changed the at-rest envelope")
	}
	if _, err := db.Main.Exec(`CREATE TRIGGER fail_migrated_edit BEFORE UPDATE ON settings
		WHEN OLD.name = 'secrets' BEGIN SELECT RAISE(FAIL, 'fixture refused credential update'); END`); err != nil {
		t.Fatal(err)
	}
	call("secret-set", map[string]any{"name": "MIGRATED_FIXTURE_KEY", "value": updated}, "bot/internal")
	if !bytes.Equal(rawSetting(), original) {
		t.Fatal("a failed edit changed the original envelope")
	}
	assertStatus(false)
	if _, err := db.Main.Exec("DROP TRIGGER fail_migrated_edit"); err != nil {
		t.Fatal(err)
	}
	call("secret-set", map[string]any{"name": "MIGRATED_FIXTURE_KEY", "value": updated}, "")
	call("secret-update", map[string]any{"name": "MIGRATED_FIXTURE_KEY", "purpose": "after", "scope": []string{}}, "")
	if metadata := call("state", nil, ""); !bytes.Contains(metadata, []byte("MIGRATED_FIXTURE_KEY")) {
		t.Fatal("writable state does not list the unlocked secret metadata")
	}
	assertStatus(false)
	for _, name := range []string{"godbot.db", "godbot.db-wal", "history.db", "history.db-wal"} {
		assertNoCleartext(rawFile(filepath.Join(h.home, name)))
	}
	call("diagnostics-log", nil, "")
	if !bytes.Equal(originalVault, rawFile(vaultPath)) {
		t.Fatal("editing an envelope changed the unrelated v3 vault")
	}
	h.restart()
	assertStatus(true)
	call("secret-unlock", map[string]any{"passphrase": passphrase}, "")
	assertStatus(false)
	call("secret-delete", map[string]any{"name": "OTHER_FIXTURE_KEY"}, "")
	saved := rawSetting()
	assertNoCleartext(saved)
	actual, err := secrets.DecryptTeamFile(saved, passphrase)
	if err != nil || len(actual.Secrets) != 1 {
		t.Fatal("the updated encrypted manifest could not be opened")
	}
	entry := actual.Secrets[0]
	if entry.Name != "MIGRATED_FIXTURE_KEY" || entry.Value != updated || entry.Purpose != "after" || entry.Scope.All || len(entry.Scope.Bots) != 0 || entry.CreatedAt != 1 {
		t.Fatal("the renamed scope/value metadata or surviving secret is incorrect")
	}
	if !bytes.Equal(original, rawFile(sourceFile)) || !bytes.Equal(originalVault, rawFile(vaultPath)) {
		t.Fatal("editing the Go envelope changed the source or v3 vault")
	}
}

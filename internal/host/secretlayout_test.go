package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	layoutTestPhase           = "GODBOT_SECRET_LAYOUT_TEST_PHASE"
	layoutTestHome            = "GODBOT_SECRET_LAYOUT_TEST_HOME"
	layoutTestPassphrase      = "synthetic-fixture-team-passphrase-228"
	layoutTestVaultPassphrase = "synthetic-fixture-separate-vault-passphrase-511"
	layoutTestProvider        = "godbot-credential:fixture-provider-17"
	layoutTestProviderValue   = "synthetic-fixture-provider-value-509"
	layoutTestTeamValue       = "synthetic-fixture-team-value-331"
	layoutTestRef             = "godbot-secret:TEAM_FIXTURE"
)

// The subprocess exits without closing either database after staging the real
// writes. Its parent opens the same isolated files through the runtime startup.
func TestSecretLayoutCrashChild(t *testing.T) {
	phase := os.Getenv(layoutTestPhase)
	if phase == "" {
		return
	}
	db, err := store.OpenHome(t.Context(), os.Getenv(layoutTestHome))
	if err != nil {
		t.Fatal(err)
	}
	vault := layoutFixtureVault(db.Dir)
	r := &Runtime{home: db, cfg: Config{Vault: vault}}
	current, err := r.secretSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	switch phase {
	case "encrypt-committed", "encrypt-vault-clean":
		next, marker, _, err := r.prepareTeamEncryption(current, layoutTestPassphrase)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.changeSecretLayout(t.Context(), current, nil, next, marker); err != nil {
			t.Fatal(err)
		}
		if phase == "encrypt-vault-clean" {
			if err := vault.DeleteMany([]string{layoutTestRef}); err != nil {
				t.Fatal(err)
			}
		}
	case "decrypt-before-vault", "decrypt-vault-staged", "decrypt-committed":
		next, marker, values, err := prepareTeamDecryption(current, layoutTestPassphrase)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.changeSecretLayout(t.Context(), current, nil, nil, marker); err != nil {
			t.Fatal(err)
		}
		if phase != "decrypt-before-vault" {
			if err := vault.PutMany(values); err != nil {
				t.Fatal(err)
			}
		}
		if phase == "decrypt-committed" {
			if err := r.changeSecretLayout(t.Context(), current, marker, next, []byte("null")); err != nil {
				t.Fatal(err)
			}
		}
	default:
		t.Fatal("unknown subprocess fixture phase")
	}
	os.Exit(73)
}

// Every child receives a fixture-only path. Inject an unavailable keyring here
// so running these tests cannot read or write the desktop's login keychain.
type layoutUnavailableKeyring struct{}

func (layoutUnavailableKeyring) Get(string, string) (string, error) {
	return "", secrets.ErrUnavailable
}
func (layoutUnavailableKeyring) Set(string, string, string) error { return secrets.ErrUnavailable }
func (layoutUnavailableKeyring) Delete(string, string) error      { return secrets.ErrUnavailable }

func layoutFixtureVault(dir string) *secrets.Vault {
	return &secrets.Vault{Path: filepath.Join(dir, "vault.json"), Keyring: layoutUnavailableKeyring{},
		Passphrase: func() (string, bool) { return layoutTestVaultPassphrase, true }}
}

func TestSecretLayoutCrashRecovery(t *testing.T) {
	for _, phase := range []string{
		"encrypt-committed", "encrypt-vault-clean", "decrypt-before-vault", "decrypt-vault-staged", "decrypt-committed",
	} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db, err := store.OpenHome(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			vault := layoutFixtureVault(dir)
			data := map[string]string{layoutTestProvider: layoutTestProviderValue}
			entry := secrets.Entry{Name: "TEAM_FIXTURE", Purpose: "retained purpose", Scope: secrets.Scope{All: true},
				CreatedAt: 7, UpdatedAt: 9}
			var document []byte
			if phase == "encrypt-committed" || phase == "encrypt-vault-clean" {
				data[layoutTestRef], entry.VaultItem = layoutTestTeamValue, layoutTestRef
				document, err = json.Marshal(secrets.TeamPayload{Version: 1, Secrets: []secrets.Entry{entry}})
			} else {
				entry.Value = layoutTestTeamValue
				document, err = secrets.EncryptTeamFile(secrets.TeamPayload{Version: 1, Secrets: []secrets.Entry{entry}}, layoutTestPassphrase)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := vault.PutMany(data); err != nil {
				t.Fatal(err)
			}
			if err := db.WriteDurable(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", document) }); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSecretLayoutCrashChild$")
			cmd.Env = append(os.Environ(), layoutTestPhase+"="+phase, layoutTestHome+"="+dir)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatal("the test process did not stop at its fixture interruption")
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 73 {
					t.Fatalf("the fixture process failed to stage the requested operation: %v %s", err, out)
				}
			}
			db, err = store.OpenHome(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var current, pending []byte
			if err := db.Read(ctx, func(tx *store.ReadTx) error {
				var err error
				current, err = layoutSetting(tx, "secrets")
				if err != nil {
					return err
				}
				pending, err = layoutSetting(tx, secretLayoutSetting)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var discard []string
			if phase != "decrypt-committed" {
				var recovery secretLayoutRecovery
				if err := json.Unmarshal(pending, &recovery); err != nil || len(recovery.Discard) != 1 {
					t.Fatal("the interrupted operation did not durably record its recovery plan")
				}
				discard = recovery.Discard
			}
			if (phase == "decrypt-before-vault" || phase == "decrypt-vault-staged") && !bytes.Equal(current, document) {
				t.Fatal("the interrupted decrypt changed the original v2 envelope bytes")
			}
			r, err := Open(ctx, Config{Home: db, Vault: layoutFixtureVault(dir)})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			now, err := r.secretSettings(ctx)
			if err != nil || !bytes.Equal(now, current) {
				t.Fatal("recovery changed the committed authority")
			}
			if err := db.Read(ctx, func(tx *store.ReadTx) error {
				var err error
				pending, err = layoutSetting(tx, secretLayoutSetting)
				return err
			}); err != nil || string(pending) != "null" {
				t.Fatal("reopening the runtime did not complete recovery")
			}
			if err := r.recoverSecretLayout(ctx); err != nil {
				t.Fatal("repeating recovery should be harmless")
			}
			for _, item := range discard {
				if _, exists, err := vault.Get(item); err != nil || exists {
					t.Fatal("reopening did not remove an abandoned vault copy")
				}
			}
			if value, ok, err := vault.Get(layoutTestProvider); err != nil || !ok || value != layoutTestProviderValue {
				t.Fatal("an unrelated provider key was lost")
			}
			if phase == "decrypt-committed" {
				if value, ok := r.secretValue(entry.Name); !ok || value != layoutTestTeamValue {
					t.Fatal("the final switch did not survive interruption")
				}
			} else {
				if value, ok := r.secretValue(entry.Name); ok || value != "" {
					t.Fatal("reopening acquired an unlocked v2 value")
				}
				if reply := r.changeTeamSecretMode(ctx, team.BrowserOwner, false, layoutTestPassphrase); !reply.OK {
					t.Fatalf("the owner could not retry the interrupted change: %+v", reply.Error)
				}
				if value, ok := r.secretValue(entry.Name); !ok || value != layoutTestTeamValue {
					t.Fatal("retry lost the original team secret")
				}
			}
		})
	}
}

func TestSecretLayoutValidatesOwnerAndForeignRecoveryRecords(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	vault := layoutFixtureVault(db.Dir)
	if err := vault.Put(layoutTestProvider, layoutTestProviderValue); err != nil {
		t.Fatal(err)
	}
	r := &Runtime{home: db, cfg: Config{Vault: vault}}
	for _, caller := range []team.Caller{team.RemotePeer, team.PhoneOwner} {
		if reply := r.changeTeamSecretMode(ctx, caller, true, layoutTestPassphrase); reply.Error == nil || reply.Error.Code != "bot/refused" {
			t.Fatal("a non-owner or an unbound phone reached the writable path")
		}
	}
	phone := team.WithPhoneDevice(context.Background(), "paired-fixture")
	if !r.changeTeamSecretMode(phone, team.PhoneOwner, true, layoutTestPassphrase).OK {
		t.Fatal("a bound phone owner could not encrypt an empty fixture")
	}
	envelope, err := r.secretSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	marker, err := layoutMarker(envelope, []string{layoutTestProvider})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.changeSecretLayout(ctx, envelope, nil, nil, marker); err != nil {
		t.Fatal(err)
	}
	if err := r.recoverSecretLayout(ctx); err == nil {
		t.Fatal("recovery accepted a non-team vault reference")
	}
	if got, ok, err := vault.Get(layoutTestProvider); err != nil || !ok || got != layoutTestProviderValue {
		t.Fatal("recovery touched a provider credential")
	}
}

func TestSecretLayoutRefusesUnownedVaultAndAnUnimportedFile(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	foreign := layoutFixtureVault(t.TempDir())
	if err := foreign.Put(layoutTestRef, layoutTestTeamValue); err != nil {
		t.Fatal(err)
	}
	readFile := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	foreignBefore := readFile(foreign.Path)
	managed := layoutFixtureVault(dir)
	if err := os.Symlink(foreign.Path, managed.Path); err != nil {
		t.Fatal(err)
	}
	r, err := Open(ctx, Config{Home: db, Vault: foreign})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	envelope, err := secrets.EncryptTeamFile(secrets.TeamPayload{Version: 1, Secrets: []secrets.Entry{
		{Name: "TEAM_FIXTURE", Value: layoutTestTeamValue},
	}}, layoutTestPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(legacy, envelope, 0o600); err != nil {
		t.Fatal(err)
	}
	if reply := r.changeTeamSecretMode(ctx, team.BrowserOwner, true, layoutTestPassphrase); reply.Error == nil ||
		reply.Error.Message != "Import the existing secrets file before changing its storage mode." {
		t.Fatal("an unimported envelope could be silently shadowed")
	}
	if !bytes.Equal(envelope, readFile(legacy)) {
		t.Fatal("the unimported legacy file changed")
	}
	native := []byte(`{"version":1,"secrets":[{"name":"TEAM_FIXTURE","vaultItem":"godbot-secret:TEAM_FIXTURE"}]}`)
	writeSetting := func(raw []byte) {
		t.Helper()
		if err := db.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", raw) }); err != nil {
			t.Fatal(err)
		}
	}
	for _, vault := range []*secrets.Vault{foreign, managed} {
		r.cfg.Vault = vault
		if r.managedSecretVault() {
			t.Fatal("the external or symlinked vault was treated as managed")
		}
		for _, change := range []struct {
			encrypt bool
			raw     []byte
		}{{true, native}, {false, envelope}} {
			writeSetting(change.raw)
			if reply := r.changeTeamSecretMode(ctx, team.BrowserOwner, change.encrypt, layoutTestPassphrase); reply.Error == nil ||
				reply.Error.Message != "Changing secret storage requires the runtime vault owned by this profile." {
				t.Fatal("an unowned vault could be changed by the team storage settings")
			}
			raw, err := r.secretSettings(ctx)
			if err != nil || !bytes.Equal(raw, change.raw) || !bytes.Equal(foreignBefore, readFile(foreign.Path)) {
				t.Fatal("a refusal changed either storage")
			}
		}
	}
	r.cfg.Vault = foreign
	if reply, handled := r.unlockSecrets(ctx, team.BrowserOwner, layoutTestPassphrase); !handled || !reply.OK {
		t.Fatal("the vault layout guard affected ordinary legacy unlock")
	}
	if _, err := r.storeSecret(ctx, "TEAM_FIXTURE", "synthetic-edit-value-667", nil, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(foreignBefore, readFile(foreign.Path)) {
		t.Fatal("ordinary encrypted edits wrote the external v3 file")
	}
	if err := os.Remove(managed.Path); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "same-profile")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	r.cfg.Vault = layoutFixtureVault(alias)
	if !r.managedSecretVault() {
		t.Fatal("a path resolving to the same profile was not recognized")
	}
}

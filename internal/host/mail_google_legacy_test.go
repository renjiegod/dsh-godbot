package host

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/migrate"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const migratedGoogleID = "g9abc1234"

func migrateLegacyGoogleFixture(t *testing.T, passphrase string) (string, string, *secrets.Vault) {
	t.Helper()
	work := t.TempDir()
	source := filepath.Join(work, "origin")
	fixture := filepath.Join("..", "..", "test", "fixtures", "go-migration", "v0.2.71")
	if err := os.CopyFS(source, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	src := migrate.Source{DshHome: filepath.Join(source, "dsh"),
		ShareHome: filepath.Join(source, "home", ".local", "share", "dsh-godbot"), Profile: "web"}
	dir, _, err := src.TeamDir()
	if err != nil {
		t.Fatal(err)
	}
	statePath, secretsPath := filepath.Join(dir, "state.json"), filepath.Join(dir, "secrets.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state object
	if err := decode(raw, &state); err != nil {
		t.Fatal(err)
	}
	account := object{"id": migratedGoogleID, "address": testMailAddress, "provider": "gmail", "auth": "google", "createdAt": 17}
	state["connectors"] = object{"mail": object{"accounts": object{migratedGoogleID: account}}}
	if err := os.WriteFile(statePath, mustJSON(state), 0600); err != nil {
		t.Fatal(err)
	}
	entries := []secrets.Entry{
		{Name: legacyMailSecret(testMailAddress, "TOKEN"), Value: googleFixtureAccess},
		{Name: legacyMailSecret(testMailAddress, "REFRESH"), Value: googleFixtureRefresh},
	}
	payload := secrets.TeamPayload{Version: 1, Secrets: entries}
	raw = mustJSON(payload)
	if passphrase != "" {
		raw, err = secrets.EncryptTeamFile(payload, passphrase)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(secretsPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, home := filepath.Join(work, "snapshot"), filepath.Join(work, "target")
	if _, err := migrate.Snapshot(src, snapshot); err != nil {
		t.Fatal(err)
	}
	vault := &secrets.Vault{Path: filepath.Join(home, "vault.json"), Keyring: &secrets.MemoryKeyring{}}
	if _, err := migrate.Import(t.Context(), snapshot, home, migrate.Options{Vault: vault}); err != nil {
		t.Fatal(err)
	}
	result, err := migrate.Verify(t.Context(), snapshot, home, vault, 1)
	if err != nil || len(result.Blocking) != 0 {
		t.Fatalf("pre-use fixture import did not verify: %v %+v", err, result)
	}
	return snapshot, home, vault
}

// Keep upstream fixture state inert. The Gmail and model HTTP clients both
// refuse any address outside the server bound by this test.
type syntheticGoogleTransport struct{ host string }

func (g syntheticGoogleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "http" || req.URL.Host != g.host {
		return nil, errors.New("the Gmail test only permits the synthetic origin")
	}
	return http.DefaultTransport.RoundTrip(req)
}

func openLegacyMailGoogleRuntime(t *testing.T, homeDir string, vault *secrets.Vault, f *googleMailFixture) (*Runtime, func()) {
	t.Helper()
	home, err := store.OpenHome(t.Context(), homeDir)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: syntheticGoogleTransport{host: strings.TrimPrefix(f.server.URL, "http://")}}
	r, err := Open(t.Context(), Config{Home: home, Vault: vault, ConnectorHTTP: client, HTTPClient: client,
		LookupEnv:   func(string) (string, bool) { return "", false },
		ResumeDelay: time.Hour})
	if err != nil {
		_ = home.Close()
		t.Fatal(err)
	}
	f.attach(r)
	return r, func() {
		r.Close()
		if err := home.Close(); err != nil {
			t.Errorf("close synthetic home: %v", err)
		}
	}
}

func TestMailboxMigratedGoogleKeepsAccountAndRefreshesOriginalGrant(t *testing.T) {
	for _, TC := range []struct{ name, passphrase string }{
		{"plain", ""}, {"encrypted", "synthetic-files-only-5db4"},
	} {
		t.Run(TC.name, func(t *testing.T) {
			snapshot, dir, vault := migrateLegacyGoogleFixture(t, TC.passphrase)
			f := startGoogleMailFixture(t)
			f.legacyAccess.Store(true)
			f.legacyGrant.Store(true)
			var revision string
			func() {
				r, close := openLegacyMailGoogleRuntime(t, dir, vault, f)
				defer close()
				saved := configuredMail(r.connectors.saved())
				if len(saved) != 1 || saved[0].GoogleRevision != "" || saved[0].ID != migratedGoogleID {
					t.Fatal("the original Google account did not migrate")
				}
				if TC.passphrase != "" {
					_, _, ok := r.connectors.legacyMailGoogleCredentials(saved[0], saved)
					if ok || f.profiles.Load() != 0 {
						t.Fatal("locked legacy secrets reached the Gmail connector")
					}
					reply, handled := r.unlockSecrets(t.Context(), team.BrowserOwner, TC.passphrase)
					if !handled || !reply.OK {
						t.Fatal("could not unlock the imported profile with its own passphrase")
					}
				}
				// Valid exported access can continue even if the original OAuth client
				// is temporarily absent from the new service configuration.
				r.connectors.mailGoogle.client = connectors.ClientInfo{}
				bot, err := r.createBot(t.Context(), botOptions{name: "Migrated Gmail reader"})
				if err != nil {
					t.Fatal(err)
				}
				session := (teamView{r}).ChatOf(str(bot["id"]))
				result, err := r.connectors.mailSearch(t.Context(), agent.ToolCall{SessionID: session, Arguments: mustJSON(object{})})
				if err != nil || !strings.Contains(string(mustJSON(result)), "Synthetic Gmail subject") {
					t.Fatalf("old access token did not work: %v %v", result, err)
				}
				updated := configuredMail(r.connectors.saved())
				if len(updated) != 1 || updated[0].ID != migratedGoogleID || updated[0].CreatedAt != 17 || updated[0].GoogleRevision == "" {
					t.Fatal("promotion did not preserve the exact legacy mailbox identity")
				}
				revision = updated[0].GoogleRevision
				access, refresh, ok := r.connectors.mailGoogleCredentials(updated[0])
				if !ok || access != googleFixtureAccess || refresh != googleFixtureRefresh ||
					f.exchanges.Load() != 0 || f.refreshes.Load() != 0 || f.profiles.Load() != 1 {
					t.Fatal("promotion changed a live grant or skipped mailbox confirmation")
				}
			}()
			repeated, err := migrate.Import(t.Context(), snapshot, dir, migrate.Options{Vault: vault})
			if err != nil || !slices.Contains(repeated.StepsSkipped, "team") || !slices.Contains(repeated.StepsSkipped, "settings") {
				t.Fatalf("same migration did not skip the applied account: %v %+v", err, repeated)
			}
			f.legacyAccess.Store(false)
			r, close := openLegacyMailGoogleRuntime(t, dir, vault, f)
			defer close()
			saved := configuredMail(r.connectors.saved())
			if len(saved) != 1 || saved[0].ID != migratedGoogleID || saved[0].GoogleRevision != revision {
				t.Fatal("same snapshot or restart reverted the promoted account")
			}
			result, err := r.connectors.readGmail(t.Context(), saved[0], "18deadbeef", "INBOX")
			if err != nil || !strings.Contains(string(mustJSON(result)), "synthetic body") {
				t.Fatalf("original grant did not refresh with its saved scope: %v %v", result, err)
			}
			access, refresh, ok := r.connectors.mailGoogleCredentials(saved[0])
			if !ok || access != googleFixtureNew || refresh != "fixture-mail-rotated-refresh" ||
				f.refreshes.Load() != 1 || f.exchanges.Load() != 0 || f.profiles.Load() != 2 || f.writes.Load() != 0 {
				t.Fatal("refresh did not preserve authorization or atomically rotate the credential pair")
			}
			if name := legacyMailSecret(testMailAddress, "TOKEN"); TC.passphrase == "" {
				if original, ok := r.secretValue(name); !ok || original != googleFixtureAccess {
					t.Fatal("legacy secret needed for rollback was modified")
				}
			}
		})
	}
}

func TestMailboxMigratedGoogleRejectsAmbiguousSecretAndForeignProfile(t *testing.T) {
	_, dir, vault := migrateLegacyGoogleFixture(t, "")
	f := startGoogleMailFixture(t)
	f.legacyAccess.Store(true)
	f.profileMismatch.Store(true)
	r, close := openLegacyMailGoogleRuntime(t, dir, vault, f)
	defer close()
	saved := configuredMail(r.connectors.saved())
	if len(saved) != 1 {
		t.Fatal("fixture lost the original mailbox")
	}
	account := saved[0]
	if _, _, err := r.connectors.promoteLegacyMailGoogle(t.Context(), account); err == nil || f.profiles.Load() != 1 {
		t.Fatal("an access token for another Google identity was promoted")
	}
	retained := configuredMail(r.connectors.saved())
	if len(retained) != 1 || retained[0] != account {
		t.Fatal("failed verification changed the legacy account")
	}
	rows := mailAccountRows(r.connectors.saved())
	account.Address = "owner.a@example.test"
	shadow := account
	shadow.ID = "gshadow"
	shadow.Address = "owner+a@example.test"
	if !validMailAddress(account.Address) || !validMailAddress(shadow.Address) ||
		legacyMailSecret(account.Address, "TOKEN") != legacyMailSecret(shadow.Address, "TOKEN") {
		t.Fatal("fixture addresses do not establish a real sanitized-name collision")
	}
	if err := r.setSecret(t.Context(), legacyMailSecret(account.Address, "TOKEN"), googleFixtureAccess, "Synthetic colliding entry"); err != nil {
		t.Fatal(err)
	}
	rows[account.ID], rows[shadow.ID] = account, shadow
	if err := r.connectors.commitMailGoogleAccounts(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.connectors.promoteLegacyMailGoogle(t.Context(), account); err == nil || f.profiles.Load() != 1 {
		t.Fatal("a colliding legacy secret reached a Gmail endpoint")
	}
}

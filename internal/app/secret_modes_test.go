package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestSecretModesPersistAndExposeFrozenStatus(t *testing.T) {
	const (
		passphrase  = "fixture-team-passphrase"
		teamValue   = "fixture-team-value-58297"
		provider    = "godbot-credential:fixture-provider"
		providerKey = "fixture-provider-value-27293"
		oldRef      = "godbot-secret:TEAM_VALUE"
	)
	h := newG2Host(t)
	vaultPath := filepath.Join(h.home, "vault.json")
	vault := &secrets.Vault{Path: vaultPath, Keyring: h.keyring}
	if err := vault.PutMany(map[string]string{oldRef: teamValue, provider: providerKey}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenHome(t.Context(), h.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	native := json.RawMessage(`{"version":1,"fixtureExtension":{"retain":42},"secrets":[{"name":"TEAM_VALUE",
		"purpose":"fixture purpose","scope":["lead"],"requestedBy":"lead","createdAt":1,"updatedAt":2,"lastUsedAt":3,
		"fixtureRowField":{"retain":[1,2,3]},"vaultItem":"godbot-secret:TEAM_VALUE"}]}`)
	if err := db.Write(t.Context(), func(tx *store.WriteTx) error { return tx.PutSettings("secrets", native) }); err != nil {
		t.Fatal(err)
	}
	rawSetting := func() []byte {
		t.Helper()
		var raw json.RawMessage
		if err := db.Read(t.Context(), func(tx *store.ReadTx) error {
			var err error
			raw, err = tx.Settings("secrets")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	assertNoCleartext := func(raw []byte) {
		t.Helper()
		for _, value := range []string{passphrase, teamValue, providerKey} {
			if bytes.Contains(raw, []byte(value)) {
				t.Fatal("secret fixture bytes reached a response or at-rest file")
			}
		}
	}
	call := func(endpoint string, body any, failure string) reply {
		t.Helper()
		out := h.try(endpoint, body)
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		assertNoCleartext(raw)
		if failure == "" && !out.OK || failure != "" && (out.OK || out.Error == nil ||
			out.Error.Code != "bot/refused" || out.Error.Message != failure) {
			t.Fatalf("%s did not return the expected reply %q", endpoint, failure)
		}
		return out
	}
	assertView := func(out reply, want string) {
		t.Helper()
		var view map[string]any
		if err := json.Unmarshal(out.Value, &view); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(view)
		if err != nil || string(got) != want {
			t.Fatalf("unexpected store state %s, wanted %s", got, want)
		}
	}
	assertMetadata := func(raw []byte, encrypted bool) string {
		t.Helper()
		var doc struct {
			Extension json.RawMessage              `json:"fixtureExtension"`
			Rows      []map[string]json.RawMessage `json:"secrets"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Rows) != 1 || string(doc.Extension) != `{"retain":42}` {
			t.Fatal("the storage change did not keep the full document")
		}
		row := doc.Rows[0]
		want := map[string]string{"name": `"TEAM_VALUE"`, "purpose": `"fixture purpose"`, "scope": `["lead"]`,
			"requestedBy": `"lead"`, "createdAt": "1", "updatedAt": "2", "lastUsedAt": "3", "fixtureRowField": `{"retain":[1,2,3]}`}
		for field, expected := range want {
			if string(row[field]) != expected {
				t.Fatalf("the storage change did not keep fixture field %s", field)
			}
		}
		if encrypted {
			var value string
			if err := json.Unmarshal(row["value"], &value); err != nil || value != teamValue || row["vaultItem"] != nil {
				t.Fatal("the v2 envelope has an incomplete entry")
			}
			return ""
		}
		var ref string
		if json.Unmarshal(row["vaultItem"], &ref) != nil || ref == "" || ref == oldRef || row["value"] != nil {
			t.Fatal("the v3 layout did not switch to an independent reference")
		}
		return ref
	}
	credentials := map[string]string{"passphrase": passphrase}
	rawCredentials, err := json.Marshal(credentials)
	if err != nil {
		t.Fatal(err)
	}
	reader := team.NewService(team.NewRepository(db, nil), team.Config{})
	for _, endpoint := range []string{"secret-encrypt", "secret-decrypt"} {
		request := team.Request{Endpoint: endpoint, Payload: rawCredentials}
		if got := reader.Call(t.Context(), team.RemotePeer, request); got.Error == nil || got.Error.Code != "bot/refused" {
			t.Fatalf("a remote peer could use %s", endpoint)
		}
		if got := reader.Call(t.Context(), team.BrowserOwner, request); got.Error == nil || got.Error.Code != "bot/read-only" {
			t.Fatalf("a read-only owner could use %s", endpoint)
		}
	}
	const (
		plaintext = `{"locked":false,"mode":"plaintext","source":null}`
		encrypted = `{"locked":false,"mode":"encrypted","source":"user"}`
		locked    = `{"locked":true,"mode":"encrypted","reason":"missing-passphrase","source":null}`
	)
	h.start()
	assertView(call("secret-store", nil, ""), plaintext)
	assertView(call("secret-encrypt", credentials, ""), encrypted)
	assertView(call("secret-store", nil, ""), encrypted)
	envelope := rawSetting()
	data, err := secrets.DecryptTeamDocument(envelope, passphrase)
	if err != nil {
		t.Fatal("the writable host did not produce a valid encrypted team document")
	}
	defer clear(data)
	assertMetadata(data, true)
	v3, err := vault.GetMany([]string{oldRef, provider})
	if err != nil || len(v3) != 1 || v3[provider] != providerKey {
		t.Fatal("encrypt did not remove the old v3 team values and preserve the provider")
	}
	call("secret-encrypt", credentials, "Secrets are already encrypted.")
	call("secret-decrypt", map[string]string{"passphrase": "fixture-wrong-passphrase"},
		"The passphrase did not unlock the secrets file, or the file is damaged.")
	assertView(call("secret-store", nil, ""), encrypted)
	if !bytes.Equal(rawSetting(), envelope) {
		t.Fatal("a refused request changed the v2 envelope")
	}
	h.restart()
	assertView(call("secret-store", nil, ""), locked)
	assertView(call("secret-decrypt", credentials, ""), plaintext)
	assertView(call("secret-store", nil, ""), plaintext)
	saved := rawSetting()
	ref := assertMetadata(saved, false)
	after, err := vault.GetMany([]string{ref, oldRef, provider})
	if err != nil || len(after) != 2 || after[ref] != teamValue || after[provider] != providerKey {
		t.Fatal("decrypt did not write the team value independently of its provider key")
	}
	var state struct {
		Secrets []secrets.Entry `json:"secrets"`
	}
	if err := json.Unmarshal(call("state", nil, "").Value, &state); err != nil ||
		len(state.Secrets) != 1 || state.Secrets[0].RequestedBy == nil || *state.Secrets[0].RequestedBy != "lead" ||
		state.Secrets[0].LastUsedAt == nil || *state.Secrets[0].LastUsedAt != 3 {
		t.Fatal("the immediate native state lost the reader-visible secret metadata")
	}
	call("secret-decrypt", credentials, "Secrets are not encrypted.")
	if !bytes.Equal(rawSetting(), saved) {
		t.Fatal("a repeated mode request changed the v3 document")
	}
	h.restart()
	assertView(call("secret-store", nil, ""), plaintext)
	assertView(call("secret-encrypt", credentials, ""), encrypted)
	assertView(call("secret-decrypt", credentials, ""), plaintext)
	assertMetadata(rawSetting(), false)
	call("diagnostics-log", nil, "")
	for _, file := range []string{store.MainDB, store.MainDB + "-wal", store.HistoryDB, store.HistoryDB + "-wal", "vault.json"} {
		raw, err := os.ReadFile(filepath.Join(h.home, file))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		assertNoCleartext(raw)
	}
}

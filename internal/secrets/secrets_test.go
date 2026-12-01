package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func newVault(t *testing.T, keyring Keyring) *Vault {
	t.Helper()
	return &Vault{Path: filepath.Join(t.TempDir(), "vault.json"), Keyring: keyring}
}

func TestVaultKeepsValuesEncryptedUnderAKeychainKey(t *testing.T) {
	keyring := &MemoryKeyring{}
	vault := newVault(t, keyring)
	if ok, err := vault.Has("godbot-secret:GITHUB_TOKEN"); err != nil || ok {
		t.Fatalf("empty vault: %v %v", ok, err)
	}
	if err := vault.Put("godbot-secret:GITHUB_TOKEN", "ghp_example_value_123"); err != nil {
		t.Fatal(err)
	}
	if err := vault.Put("godbot-credential:DEEPSEEK_API_KEY", "sk-test-0001"); err != nil {
		t.Fatal(err)
	}
	if keyring.Len() != 1 {
		t.Fatalf("the keyring holds %d items, want one master key", keyring.Len())
	}
	data, err := os.ReadFile(vault.Path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("ghp_example_value_123")) || bytes.Contains(data, []byte("GITHUB_TOKEN")) {
		t.Fatalf("the vault file holds plaintext: %s", data)
	}
	info, _ := os.Stat(vault.Path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("vault mode %v", info.Mode())
	}
	reopened := &Vault{Path: vault.Path, Keyring: keyring}
	value, ok, err := reopened.Get("godbot-secret:GITHUB_TOKEN")
	if err != nil || !ok || value != "ghp_example_value_123" {
		t.Fatalf("Get = %q %v %v", value, ok, err)
	}
	names, _ := reopened.Items()
	if !reflect.DeepEqual(names, []string{"godbot-credential:DEEPSEEK_API_KEY", "godbot-secret:GITHUB_TOKEN"}) {
		t.Fatalf("Items = %v", names)
	}
	if err := reopened.Delete("godbot-secret:GITHUB_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := reopened.Has("godbot-secret:GITHUB_TOKEN"); ok {
		t.Fatal("Delete kept the item")
	}
	// Without the keychain item the vault is locked, not readable.
	_, _, err = (&Vault{Path: vault.Path, Keyring: &MemoryKeyring{}}).Get("godbot-credential:DEEPSEEK_API_KEY")
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("a vault without its key: %v", err)
	}
}

func TestVaultRotationReplacesTheMasterKey(t *testing.T) {
	keyring := &MemoryKeyring{}
	vault := newVault(t, keyring)
	if err := vault.Put("a", "value-a"); err != nil {
		t.Fatal(err)
	}
	var before vaultFile
	data, _ := os.ReadFile(vault.Path)
	_ = json.Unmarshal(data, &before)
	if err := vault.Rotate(); err != nil {
		t.Fatal(err)
	}
	var after vaultFile
	data, _ = os.ReadFile(vault.Path)
	_ = json.Unmarshal(data, &after)
	if after.KeyID == before.KeyID || keyring.Len() != 1 {
		t.Fatalf("rotation kept key %s (keyring %d items)", after.KeyID, keyring.Len())
	}
	if _, err := keyring.Get(DefaultService, keyAccount(before.KeyID)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old key is still in the keyring: %v", err)
	}
	if value, ok, err := vault.Get("a"); err != nil || !ok || value != "value-a" {
		t.Fatalf("after rotation Get = %q %v %v", value, ok, err)
	}
}

func TestVaultFallsBackToAPassphraseWithoutAKeyring(t *testing.T) {
	passphrase := "correct horse battery"
	vault := &Vault{Path: filepath.Join(t.TempDir(), "vault.json"), Keyring: unavailable{},
		Passphrase: func() (string, bool) { return passphrase, true }}
	if err := vault.Put("x", "secret-x"); err != nil {
		t.Fatal(err)
	}
	if value, ok, err := vault.Get("x"); err != nil || !ok || value != "secret-x" {
		t.Fatalf("Get = %q %v %v", value, ok, err)
	}
	passphrase = "a different passphrase"
	if _, _, err := vault.Get("x"); !errors.Is(err, ErrLocked) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	noPassphrase := &Vault{Path: filepath.Join(t.TempDir(), "v.json"), Keyring: unavailable{}}
	if err := noPassphrase.Put("x", "y"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), PassphraseFileEnv) {
		t.Fatalf("no keyring and no passphrase: %v", err)
	}
}

func TestVaultAdoptsPerItemKeychainEntries(t *testing.T) {
	imported := &MemoryKeyring{}
	_ = imported.Set("godbot-credentials", "godbot-credential:OPENAI_API_KEY", "sk-imported")
	vault := newVault(t, &MemoryKeyring{})
	adopted, err := vault.Adopt(imported, "godbot-credentials", []string{"godbot-credential:OPENAI_API_KEY", "godbot-credential:MISSING"})
	if err != nil || !reflect.DeepEqual(adopted, []string{"godbot-credential:OPENAI_API_KEY"}) {
		t.Fatalf("Adopt = %v %v", adopted, err)
	}
	if imported.Len() != 0 {
		t.Fatal("the adopted keychain item was not removed")
	}
	if value, _, _ := vault.Get("godbot-credential:OPENAI_API_KEY"); value != "sk-imported" {
		t.Fatalf("adopted value %q", value)
	}
}

func TestDamagedVault(t *testing.T) {
	vault := newVault(t, &MemoryKeyring{})
	_ = os.WriteFile(vault.Path, []byte(`{"version":1,"secrets":[]}`), 0o600)
	if _, _, err := vault.Get("x"); !errors.Is(err, ErrDamaged) {
		t.Fatalf("a plain secrets.json is not a vault: %v", err)
	}
}

func TestTeamFilePlainAndEncrypted(t *testing.T) {
	plain := []byte(`{"version":1,"secrets":[{"name":"API_KEY","value":"value-1234","purpose":"tests","scope":["bot-1"],"requestedBy":null,"createdAt":1,"updatedAt":2},{"name":"ALL","value":"v","purpose":"","scope":"all","requestedBy":"bot-2","createdAt":3,"updatedAt":4}]}`)
	payload, err := ReadTeamFile(plain, "")
	if err != nil || len(payload.Secrets) != 2 {
		t.Fatalf("ReadTeamFile = %+v %v", payload, err)
	}
	if !payload.Secrets[0].CanUse("bot-1") || payload.Secrets[0].CanUse("bot-2") || !payload.Secrets[1].CanUse("bot-9") || payload.Secrets[1].CanUse("") {
		t.Fatalf("scopes %+v", payload.Secrets)
	}
	envelope, err := EncryptTeamFile(payload, "twelve chars!")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncryptedTeamFile(envelope) || bytes.Contains(envelope, []byte("value-1234")) {
		t.Fatalf("envelope %s", envelope)
	}
	opened, err := ReadTeamFile(envelope, "twelve chars!")
	if err != nil || !reflect.DeepEqual(opened, payload) {
		t.Fatalf("round trip %+v %v", opened, err)
	}
	if _, err := ReadTeamFile(envelope, "wrong passphrase"); !errors.Is(err, ErrPassphrase) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if _, err := EncryptTeamFile(payload, "short"); err == nil {
		t.Fatal("a seven-character passphrase was accepted")
	}
}

// The JS host's own secrets-crypto.js must open Go's envelope and Go must open
// the JS host's.
func TestTeamFileMatchesTheJSHost(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	module := filepath.Join(root, "src", "host", "team-runtime", "core", "secrets-crypto.js")
	script := filepath.Join("testdata", "jscrypto.mjs")
	runJS := func(mode string, input []byte) []byte {
		t.Helper()
		cmd := exec.Command(node, script, module, mode, "ünïcode passphrase")
		cmd.Stdin = bytes.NewReader(input)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("node %s: %v", mode, err)
		}
		return out
	}
	payload := TeamPayload{Version: 1, Secrets: []Entry{{Name: "TOKEN", Value: "v- -\"quoted\"", Purpose: "p", Scope: Scope{All: true}, CreatedAt: 1, UpdatedAt: 2}}}
	envelope, err := EncryptTeamFile(payload, "ünïcode passphrase")
	if err != nil {
		t.Fatal(err)
	}
	var fromGo TeamPayload
	if err := json.Unmarshal(runJS("decrypt", envelope), &fromGo); err != nil || !reflect.DeepEqual(fromGo, payload) {
		t.Fatalf("JS opened Go's envelope as %+v (%v)", fromGo, err)
	}
	plain, _ := json.Marshal(payload)
	fromJS, err := DecryptTeamFile(runJS("encrypt", plain), "ünïcode passphrase")
	if err != nil || !reflect.DeepEqual(fromJS, payload) {
		t.Fatalf("Go opened the JS envelope as %+v (%v)", fromJS, err)
	}
}

func TestPassphraseFromEnv(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pass")
	_ = os.WriteFile(file, []byte("from the file\r\n"), 0o600)
	env := map[string]string{PassphraseFileEnv: file}
	got, ok, err := PassphraseFromEnv(func(key string) string { return env[key] })
	if err != nil || !ok || got != "from the file" {
		t.Fatalf("file passphrase %q %v %v", got, ok, err)
	}
	env[PassphraseEnv] = "direct value"
	if got, _, _ := PassphraseFromEnv(func(key string) string { return env[key] }); got != "direct value" {
		t.Fatalf("env passphrase %q", got)
	}
	if _, ok, _ := PassphraseFromEnv(func(string) string { return "" }); ok {
		t.Fatal("no source gave a passphrase")
	}
}

func TestPlaceholders(t *testing.T) {
	values := map[string]string{"GITHUB_TOKEN": "ghp_1", "QUERY": "a b&c/d'e"}
	lookup := func(name string) (string, bool) { value, ok := values[name]; return value, ok }
	if got := Expand("Bearer $DSH_SECRET_GITHUB_TOKEN and $DSH_SECRET_UNKNOWN.", lookup); got != "Bearer ghp_1 and ." {
		t.Fatalf("Expand = %q", got)
	}
	if got := ExpandURL("https://x.test/?q=$DSH_SECRET_QUERY", lookup); got != "https://x.test/?q=a%20b%26c%2Fd%27e" {
		t.Fatalf("ExpandURL = %q", got)
	}
	for raw, want := range map[string]string{"$env:my-key": "MY_KEY", "DSH_SECRET_api key": "API_KEY", " $dsh_secret_x ": "X"} {
		if got := NormalizeName(raw); got != want {
			t.Fatalf("NormalizeName(%q) = %q, want %q", raw, got, want)
		}
	}
	if EnvName("A") != "DSH_SECRET_A" || !NamePattern.MatchString("API_KEY_2") || NamePattern.MatchString("2KEY") {
		t.Fatal("names")
	}
}

func TestRedactor(t *testing.T) {
	redact := Redactor([]Named{
		{Name: "LONG", Value: "supersecret-value"},
		{Name: "LONGER", Value: "supersecret-value-2"},
		{Name: "PIN", Value: "4821"},
		{Name: "QUOTE", Value: `pa"ss/word x`},
		{Name: "TINY", Value: "abc"},
	})
	for input, want := range map[string]string{
		"key=supersecret-value-2 and supersecret-value": "key=[secret:LONGER] and [secret:LONG]",
		"pin 4821, not 148210 or x4821":                 "pin [secret:PIN], not 148210 or x4821",
		`{"p":"pa\"ss/word x"}`:                         `{"p":"[secret:QUOTE]"}`,
		"q=pa%22ss%2Fword%20x":                          "q=[secret:QUOTE]",
		"abc stays":                                     "abc stays",
		"nothing here":                                  "nothing here",
	} {
		if got := redact(input); got != want {
			t.Fatalf("redact(%q) = %q, want %q", input, got, want)
		}
	}
	deep := RedactDeep(map[string]any{"a": []any{"x 4821", 3.0}, "b": "supersecret-value"}, redact)
	if !reflect.DeepEqual(deep, map[string]any{"a": []any{"x [secret:PIN]", 3.0}, "b": "[secret:LONG]"}) {
		t.Fatalf("RedactDeep = %v", deep)
	}
}

func TestEntryLookupReadsImportedValuesFromTheVault(t *testing.T) {
	vault := newVault(t, &MemoryKeyring{})
	_ = vault.Put("godbot-secret:IMPORTED", "from-vault")
	entries := []Entry{
		{Name: "IMPORTED", VaultItem: "godbot-secret:IMPORTED", Scope: Scope{All: true}},
		{Name: "BOT_ONLY", Value: "inline", Scope: Scope{Bots: []string{"bot-1"}}},
	}
	lookup := EntryLookup(entries, vault, "bot-2")
	if value, ok := lookup("IMPORTED"); !ok || value != "from-vault" {
		t.Fatalf("IMPORTED = %q %v", value, ok)
	}
	if _, ok := lookup("BOT_ONLY"); ok {
		t.Fatal("a secret scoped to another Bot resolved")
	}
	if value, ok := EntryLookup(entries, vault, "bot-1")("BOT_ONLY"); !ok || value != "inline" {
		t.Fatalf("BOT_ONLY = %q %v", value, ok)
	}
}

// The real login keychain, only on request: it writes and deletes one test item.
func TestMacKeychain(t *testing.T) {
	if os.Getenv("GODBOT_TEST_KEYCHAIN") != "1" {
		t.Skip("set GODBOT_TEST_KEYCHAIN=1 to write and delete a test item in the login keychain")
	}
	keyring := System()
	service, account := "godbot-secrets-test", "probe"
	if err := keyring.Set(service, account, "probe-value"); err != nil {
		t.Fatal(err)
	}
	defer keyring.Delete(service, account)
	if value, err := keyring.Get(service, account); err != nil || value != "probe-value" {
		t.Fatalf("Get = %q %v", value, err)
	}
	if err := keyring.Delete(service, account); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Get(service, account); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after Delete: %v", err)
	}
}

package migrate

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
)

func TestImportedCredentialCanBeReadByTheRuntimeVault(t *testing.T) {
	t.Setenv(secrets.VaultFileEnv, "")
	ctx := context.Background()
	src, _ := fixture(t, "v0.2.71")
	dir := t.TempDir()
	migration, home := filepath.Join(dir, "migration"), filepath.Join(dir, "home")
	if _, err := Snapshot(src, migration); err != nil {
		t.Fatal(err)
	}
	keyring := &secrets.MemoryKeyring{}
	vault := secrets.RuntimeVault(home)
	vault.Keyring = keyring
	if _, err := Import(ctx, migration, home, Options{Vault: vault}); err != nil {
		t.Fatal(err)
	}
	reopened := secrets.RuntimeVault(home)
	reopened.Keyring = keyring
	result, err := Verify(ctx, migration, home, reopened, 1)
	if err != nil || len(result.Blocking) != 0 {
		t.Fatalf("verification of encrypted fixture vault: %v, %+v", err, result)
	}
	db, err := store.OpenHome(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ref string
	if err := db.Main.QueryRowContext(ctx, "SELECT ref FROM credential_refs WHERE kind = 'ref' ORDER BY ref LIMIT 1").Scan(&ref); err != nil {
		t.Fatal(err)
	}
	keys := host.VaultKeys{Home: db, Vault: reopened, Env: func(string) (string, bool) { return "", false }}
	value, ok := keys.Key(ref)
	if !ok || value == "" {
		t.Fatal("the runtime could not resolve the imported fixture credential")
	}
	data, err := os.ReadFile(reopened.Path)
	if err != nil || bytes.Contains(data, []byte(value)) {
		t.Fatal("the imported vault could not be read as encrypted storage")
	}
}

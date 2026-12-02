package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAccountManifestPinsWorkspaceAndProvider(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(dir, "accounts")
	work := filepath.Join(dir, "work")
	outside := filepath.Join(dir, "outside")
	for _, path := range []string{registry, work, outside} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(registryEnv, registry)
	ro := false
	manifest := Account{
		ID: "test-alpha", Name: "Alpha", MachineID: "11111111111111111111111111111111", UID: 1000,
		Programs: map[string]string{"antigravity": "/opt/bin/agy"}, SSH: []string{"/bin/sh", "-c", "printf ready"},
		Start: []string{"/usr/bin/true"}, Workspaces: []Workspace{{work, "/work", &ro, "virtiofs", "test-source"}},
	}
	manifestPath := filepath.Join(registry, manifest.ID+".json")
	raw, _ := json.Marshal(manifest)
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	account, err := Read(manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := account.ProviderBinding("antigravity"); got == "" || account.ProviderBinding("claude") != "" {
		t.Fatal("provider identity pin is missing or admits an undeclared CLI")
	}
	binding, err := account.Select("antigravity", work)
	if err != nil || binding.HostCwd != work || binding.GuestCwd != "/work" || len(binding.Tag()) != 16 {
		t.Fatalf("workspace binding = %+v, %v", binding, err)
	}
	if _, err := account.Select("antigravity", outside); err == nil {
		t.Fatal("workspace escaped the manifest")
	}
	if err := os.Rename(work, work+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, work); err != nil {
		t.Fatal(err)
	}
	if _, err := account.Select("antigravity", work); err == nil {
		t.Fatal("accepted a replaced workspace")
	}
	if err := os.Chmod(manifestPath, 0o620); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(manifest.ID); err == nil {
		t.Fatal("accepted a group-writable manifest")
	}
}

func TestIdentityUsesPinnedGuestAndMinimalEnvironment(t *testing.T) {
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODBOT_TEST_HOST_TOKEN", "host-only-fixture")
	ro := false
	// The trusted fixture audits the command and environment at the SSH boundary.
	check := `[ -z "$GODBOT_TEST_HOST_TOKEN" ] && [ "$1" = '-T' ] && [ "$4" = '-I' ] &&
		[ "$7" = 'identity' ] && [ "$9" = 'antigravity' ] &&
		printf '%s' '{"status":"signed-in","email":"fixture@example.test","unprojected":"must be ignored"}'`
	account := Account{
		ID: "fixture", Name: "Fixture", MachineID: "22222222222222222222222222222222", UID: 1000,
		Programs: map[string]string{"antigravity": "/opt/fixture/agy"}, SSH: []string{"/bin/sh", "-c", check, "fixture"},
		Start: []string{"/usr/bin/true"}, Workspaces: []Workspace{{work, "/work", &ro, "virtiofs", "fixture-export"}},
	}
	if got := account.CheckIdentity(context.Background(), "antigravity", LimaScope{}); got != (Identity{"signed-in", "fixture@example.test"}) {
		t.Fatalf("identity = %+v", got)
	}
	account.ID = "gb-deadbeef0000"
	if got := account.CheckIdentity(context.Background(), "antigravity", LimaScope{}); got != (Identity{Status: "unavailable"}) {
		t.Fatalf("managed VM check bypassed its lifecycle guard: %+v", got)
	}
}

package computer

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const companionFixtureVersion = "1.0.0-test.1"
const companionFixtureBuild = "fixture-build"

func companionFixture() verifiedDesktopPayload {
	p := verifiedDesktopPayload{
		cli: []byte("fixture terminal host"),
		app: map[string][]byte{
			"Contents/Info.plist":                   []byte("fixture plist"),
			"Contents/_CodeSignature/CodeResources": []byte("fixture metadata"),
			preparedDesktopBinary:                   []byte("fixture graphical binary"),
		},
		encoder: map[string][]byte{"ffmpeg": []byte("fixture encoder"), "LICENSE": []byte("fixture license")},
	}
	p.manifest.Proof.Version = companionFixtureVersion
	p.manifest.Proof.BuildID = companionFixtureBuild
	p.manifest.Proof.CLIHash = desktopSHA(p.cli)
	p.manifest.Proof.Bundle = map[string]string{}
	for name, data := range p.app {
		p.manifest.Proof.Bundle[name] = desktopSHA(data)
	}
	p.manifest.Proof.Encoder.Files = map[string]desktopPinnedFile{}
	for name, data := range p.encoder {
		p.manifest.Proof.Encoder.Files[name] = desktopPinnedFile{Bytes: int64(len(data)), SHA256: desktopSHA(data)}
	}
	return p
}

func TestBundledTerminalPublication(t *testing.T) {
	account := t.TempDir()
	root := filepath.Join(account, ".local", "share", "godbot-computer")
	launcher := filepath.Join(account, ".local", "bin", "godbot-computer")
	p := companionFixture()
	if _, err := publishBundledTerminal(t.Context(), account, "1.0.1", companionFixtureBuild, p); err == nil {
		t.Fatal("accepted a different host version")
	}
	if _, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, "another-build", p); err == nil {
		t.Fatal("accepted a different build with the same version")
	}
	if _, err := os.Lstat(filepath.Join(account, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("version rejection modified the account: %v", err)
	}

	installed, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, p)
	if err != nil {
		t.Fatal(err)
	}
	originalRoot, err := os.Lstat(root)
	if err != nil || !originalRoot.IsDir() {
		t.Fatalf("no shared activation directory: %v", err)
	}
	for _, name := range []string{"current", "desktop-current"} {
		raw, err := os.ReadFile(filepath.Join(root, name, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct{ Version, BuildID string }
		if err := json.Unmarshal(raw, &manifest); err != nil || manifest.Version != installed.Version || manifest.BuildID != installed.BuildID {
			t.Fatalf("wrong same-build %s manifest: %+v (%v)", name, manifest, err)
		}
	}
	for path, want := range map[string][]byte{
		launcher: p.cli, installed.Encoder: p.encoder["ffmpeg"],
		filepath.Join(installed.Application, preparedDesktopBinary): p.app[preparedDesktopBinary],
	} {
		if path == launcher {
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				t.Fatal(err)
			}
		}
		data, err := readDesktopInstallFile(path, 128<<20, true, true)
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("verified byte mismatch for %s: %v", filepath.Base(path), err)
		}
	}
	again, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, p)
	if err != nil || again != installed {
		t.Fatalf("same candidate did not reuse its installation: %+v (%v)", again, err)
	}
	extra := filepath.Join(installed.Application, "Contents", "unexpected")
	if err := os.WriteFile(extra, []byte("unverified app resource"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, p); err == nil {
		t.Fatal("reused an installation with an unverified app resource")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed.Encoder, []byte("tampered encoder"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, p); err == nil {
		t.Fatal("reused a modified installation")
	}
	if after, err := os.Lstat(root); err != nil || !os.SameFile(originalRoot, after) {
		t.Fatalf("unverified replacement changed the published installation: %v", err)
	}
}

func TestBundledTerminalPublicationPreservesExistingLauncher(t *testing.T) {
	account := t.TempDir()
	bin := filepath.Join(account, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(bin, "godbot-computer")
	old := []byte("installed independently")
	if err := os.WriteFile(launcher, old, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, companionFixture()); err == nil {
		t.Fatal("replaced an unrelated launcher")
	}
	if data, err := os.ReadFile(launcher); err != nil || !bytes.Equal(data, old) {
		t.Fatalf("launcher was modified: %v", err)
	}
	share := filepath.Join(account, ".local", "share")
	entries, err := os.ReadDir(share)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".godbot-computer-install.lock" {
		t.Fatalf("failed publish exposed a release in %s: %v %v", share, entries, err)
	}
}

func TestBundledTerminalActivationRefusesAnExistingDirectory(t *testing.T) {
	base := t.TempDir()
	stage, active := filepath.Join(base, "stage"), filepath.Join(base, "active")
	for _, dir := range []string{stage, active} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Lstat(active)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishCompanionDirectory(stage, active); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive activation did not reject an existing directory: %v", err)
	}
	after, err := os.Lstat(active)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("activation replaced the existing directory: %v", err)
	}
}

func TestBundledTerminalPublicationRecoversAStagedLauncher(t *testing.T) {
	account := t.TempDir()
	share := filepath.Join(account, ".local", "share")
	bin := filepath.Join(account, ".local", "bin")
	for _, dir := range []string{share, bin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	canonicalShare, err := filepath.EvalSymlinks(share)
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(bin, "godbot-computer")
	terminal := filepath.Join(canonicalShare, "godbot-computer", "current", "godbot")
	if err := os.Symlink(terminal, launcher); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(launcher); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launcher is live before activation: %v", err)
	}
	if _, err := publishBundledTerminal(t.Context(), account, companionFixtureVersion, companionFixtureBuild, companionFixture()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(launcher); err != nil {
		t.Fatalf("retry did not activate the launcher: %v", err)
	}
}

func TestBundledTerminalPublicEntryRequiresVerifiedPackage(t *testing.T) {
	account, prepared := t.TempDir(), t.TempDir()
	if _, err := InstallPreparedDesktop(t.Context(), Options{Home: t.TempDir(), Relay: "ws://127.0.0.1:1/v1/link"},
		"fixture-cli", prepared, account, companionFixtureVersion, companionFixtureBuild); err == nil {
		t.Fatal("published without a verified package")
	}
	if _, err := os.Lstat(filepath.Join(account, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verification failure modified the account: %v", err)
	}
}

//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMacBotWindowReadinessChecksCurrentInstallBeforePrompt(t *testing.T) {
	if !botWindowObservationSupported() {
		t.Skip("native window observation requires a compatible macOS")
	}
	account, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := WebBundleConfig{Version: companionFixtureVersion, BuildID: companionFixtureBuild}
	manager := launchComputerManager{agents: filepath.Join(account, "Library", "LaunchAgents"), bundled: true}
	service := &WebService{manager: manager, home: filepath.Join(account, "computer-home")}
	share := filepath.Join(account, ".local", "share")
	var checks int
	var duringVerification func()
	var checkedPath string
	access := &desktopPermissionAccess{
		application: func() (string, error) { return service.verifyPermissionApplication(cfg) },
		installed: func() (desktopApplicationSnapshot, error) {
			return service.readPermissionApplication(cfg)
		},
		acquire: func() (func(), error) { return holdInstalledCompanion(share) },
		verify: func(ctx context.Context, bundle string) error {
			checks++
			checkedPath = bundle
			if _, ok := ctx.Deadline(); !ok {
				t.Error("readiness had no signature verification deadline")
			}
			// The fixture has an ad hoc code signature and never uses a keychain.
			cmd := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "--all-architectures", "--", bundle)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("the exact bundle snapshot failed fixture signature verification: %v: %s", err, output)
				return err
			}
			if duringVerification != nil {
				duringVerification()
			}
			return nil
		},
		run: func(context.Context, string, ...string) ([]byte, error) {
			t.Error("readiness tried to start the companion")
			return nil, errors.New("companion launch in readiness check")
		},
	}
	service.permissions = access
	ctx := t.Context()
	if err := service.CheckBotWindowObservation(ctx); !errors.Is(err, ErrBotWindowObservationUnavailable) || checks != 0 {
		t.Fatalf("readiness without an install = %v, signature checks = %d", err, checks)
	}
	installed, err := publishBundledTerminal(ctx, account, cfg.Version, cfg.BuildID, signedBotWindowReadinessFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	loc, err := manager.locate(service.home, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.writeBundleDefinition(loc, installed.Launcher, "ws://127.0.0.1:1/v1/link", "fixture", nil, &installed); err != nil {
		t.Fatal(err)
	}
	publication, err := lockCompanionPublication(share)
	if err != nil {
		t.Fatal(err)
	}
	publishing := service.CheckBotWindowObservation(ctx)
	if err := publication.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(publishing, ErrBotWindowObservationBusy) || checks != 0 {
		t.Fatalf("readiness while publishing = %v, signature checks = %d", publishing, checks)
	}
	if err := service.CheckBotWindowObservation(ctx); err != nil || checks != 1 || checkedPath == installed.Application {
		t.Fatalf("readiness after installation = %v, signature checks = %d, checked path = %q", err, checks, checkedPath)
	}
	if _, err := os.Lstat(checkedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a readiness check left temporary application bytes behind: %v", err)
	}
	verifyFixture := access.verify
	access.verify = verifyPermissionSignature
	if err := service.CheckBotWindowObservation(ctx); !errors.Is(err, ErrBotWindowObservationUnavailable) {
		t.Fatalf("the production signer check accepted the ad hoc fixture: %v", err)
	}
	access.verify = verifyFixture
	access.prompt.Lock()
	busy := service.CheckBotWindowObservation(ctx)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	stopped := service.CheckBotWindowObservation(canceled)
	access.prompt.Unlock()
	if !errors.Is(busy, ErrBotWindowObservationBusy) || !errors.Is(stopped, context.Canceled) || checks != 1 {
		t.Fatalf("readiness while busy = %v, canceled = %v, signature checks = %d", busy, stopped, checks)
	}
	plan, err := loc.installed()
	if err != nil {
		t.Fatal(err)
	}
	intent, err := json.Marshal(plan.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	duringVerification = func() {
		if err := createServiceFile(loc.pendingDisablePath(), intent); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.CheckBotWindowObservation(ctx); !errors.Is(err, ErrBotWindowObservationUnavailable) || checks != 2 {
		t.Fatalf("readiness after a concurrent disable = %v, signature checks = %d", err, checks)
	}
	if err := service.CheckBotWindowObservation(ctx); !errors.Is(err, ErrBotWindowObservationUnavailable) || checks != 2 {
		t.Fatalf("readiness with a pending disable = %v, signature checks = %d", err, checks)
	}
}

func signedBotWindowReadinessFixture(t *testing.T) verifiedDesktopPayload {
	t.Helper()
	app := filepath.Join(t.TempDir(), "Fixture.app")
	binary := filepath.Join(app, filepath.FromSlash(preparedDesktopBinary))
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, executable, 0700); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.godbot.window-readiness-fixture</string>
<key>CFBundleExecutable</key><string>godbot</string>
<key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/codesign", "--force", "--sign", "-", "--timestamp=none", "--", app)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create isolated ad hoc fixture signature: %v: %s", err, output)
	}
	payload := companionFixture()
	for name := range payload.app {
		data, err := os.ReadFile(filepath.Join(app, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		payload.app[name] = data
		payload.manifest.Proof.Bundle[name] = desktopSHA(data)
	}
	return payload
}

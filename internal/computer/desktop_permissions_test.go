package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestManagedDesktopPermissionUsesOnlyVerifiedCurrentCompanion(t *testing.T) {
	ctx := t.Context()
	account, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager := launchComputerManager{agents: filepath.Join(account, "Library", "LaunchAgents"), bundled: true}
	s := WebService{manager: manager, home: filepath.Join(account, "computer-home")}
	cfg := WebBundleConfig{Version: companionFixtureVersion, BuildID: companionFixtureBuild}
	if _, err := s.verifyPermissionApplication(cfg); !errors.Is(err, errDesktopPermissionsUnavailable) {
		t.Fatalf("missing install: %v", err)
	}
	published, err := publishBundledTerminal(ctx, account, cfg.Version, cfg.BuildID, companionFixture())
	if err != nil {
		t.Fatal(err)
	}
	loc, err := manager.locate(s.home, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.writeBundleDefinition(loc, published.Launcher, "ws://127.0.0.1:1/v1/link", "fixture", nil, &published); err != nil {
		t.Fatal(err)
	}
	path, err := s.verifyPermissionApplication(cfg)
	if err != nil || path != published.Application {
		t.Fatalf("application = %q, err = %v", path, err)
	}
	if _, err := s.verifyPermissionApplication(WebBundleConfig{Version: cfg.Version, BuildID: "different"}); err == nil {
		t.Fatal("accepted a stale companion build")
	}
	if err := os.WriteFile(filepath.Join(path, filepath.FromSlash(preparedDesktopBinary)), []byte("different executable"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyPermissionApplication(cfg); err == nil {
		t.Fatal("accepted a changed companion executable despite unchanged manifests")
	}
}

func TestDesktopPermissionProbeVerifiesBeforeExecuting(t *testing.T) {
	app := filepath.Join(t.TempDir(), desktopAppName)
	var signatures, executions int
	var wrongSigner bool
	var command []string
	service := &WebService{permissions: &desktopPermissionAccess{
		application: func() (string, error) { return app, nil },
		verify: func(_ context.Context, path string) error {
			signatures++
			if path != app || wrongSigner {
				return errors.New("signature mismatch")
			}
			return nil
		},
		run: func(_ context.Context, path string, args ...string) ([]byte, error) {
			executions++
			command = append([]string{path}, args...)
			if args[2] == "status" {
				return []byte(`{"console":"unlocked","screenRecordingAvailable":true,"accessibilityAvailable":false}`), nil
			}
			return []byte("true"), nil
		},
	}}
	status, err := service.DesktopPermissionStatus(t.Context())
	if err != nil || !status.ScreenRecording || status.Accessibility || status.Console != "unlocked" {
		t.Fatalf("unexpected status: %+v (%v)", status, err)
	}
	got, err := service.DesktopOpenPermissionSettings(t.Context(), DesktopAccessibility)
	if err != nil || !got || !slices.Equal(command, []string{filepath.Join(app, preparedDesktopBinary),
		"computer", "graphical-permissions", "open-settings", "accessibility"}) {
		t.Fatalf("wrong command or result: %#v %t %v", command, got, err)
	}
	wrongSigner = true
	if _, err := service.DesktopRequestPermission(t.Context(), DesktopScreenRecording); err == nil {
		t.Fatal("changed signer did not refuse the permission request")
	}
	if _, err := service.DesktopRequestPermission(t.Context(), "arbitrary-setting"); err == nil || signatures != 3 || executions != 2 {
		t.Fatalf("invalid permission reached verifier or command: %d %d", signatures, executions)
	}
	service.permissions.prompt.Lock()
	defer service.permissions.prompt.Unlock()
	if _, err := service.DesktopRequestPermission(t.Context(), DesktopAccessibility); err == nil || signatures != 3 {
		t.Fatal("a second interactive permission request was accepted")
	}
}

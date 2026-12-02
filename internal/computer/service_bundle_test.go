package computer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundledWebServiceOwnerLifecycle(t *testing.T) {
	account, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(account, "computer-home")
	agents := filepath.Join(account, "Library", "LaunchAgents")
	digest := sha256.Sum256([]byte(home))
	label := fmt.Sprintf("io.github.godbot.computer.%x", digest[:6])
	plist := filepath.Join(agents, label+".plist")
	const relay = "ws://127.0.0.1:1/v1/link"
	var installed BundledTerminalInstall
	var loaded, busy bool
	var prepares, starts, stops int
	manager := launchComputerManager{agents: agents, uid: 501, bundled: true}
	manager.run = func(_ context.Context, args ...string) error {
		switch args[0] {
		case "print":
			if !loaded {
				return errServiceNotLoaded
			}
		case "bootstrap":
			if args[2] != plist {
				return fmt.Errorf("unexpected definition %q", args[2])
			}
			starts++
			loaded = true
		case "bootout":
			stops++
			loaded = false
		default:
			return fmt.Errorf("unexpected launch operation %q", args[0])
		}
		return nil
	}
	manager.local = func(dir, method string, _ []string) (json.RawMessage, error) {
		if dir != home {
			return nil, fmt.Errorf("unexpected computer home %q", dir)
		}
		switch method {
		case "status":
			if !loaded {
				return nil, os.ErrNotExist
			}
		case "prepare-stop":
			if busy {
				return nil, errComputerBusy
			}
		case "cancel-stop":
		default:
			return nil, fmt.Errorf("unexpected control operation %q", method)
		}
		return json.RawMessage(`{}`), nil
	}
	service := WebService{manager: manager, home: home, bin: "/fixture/godbot",
		env: []string{"HOME=" + account, "GODBOT_DESKTOP_FFMPEG=/unverified/ffmpeg"},
		prepare: func(ctx context.Context, opts Options) (BundledTerminalInstall, error) {
			prepares++
			if opts.Home != home || opts.Relay != relay {
				return BundledTerminalInstall{}, errors.New("unexpected prepared installation options")
			}
			var err error
			installed, err = publishBundledTerminal(ctx, account, companionFixtureVersion, companionFixtureBuild, companionFixture())
			return installed, err
		}}

	if state, err := service.Status(); err != nil || state.Installed || state.InstalledVersion != "" {
		t.Fatalf("unexpected initial state: %+v (%v)", state, err)
	}
	if err := service.disable(t.Context(), true); err != nil || prepares != 0 || starts != 0 {
		t.Fatalf("startup reconciliation enabled the service: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(account, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created an installation: %v", err)
	}
	if err := service.Enable(t.Context(), "https://not-a-machine-relay.example"); err == nil || prepares != 0 {
		t.Fatalf("invalid request reached package preparation: %v", err)
	}
	if err := service.Enable(t.Context(), relay); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{label, installed.Launcher, "<string>--headless</string>",
		"<key>GODBOT_DESKTOP_FFMPEG</key><string>" + installed.Encoder + "</string>"} {
		if !strings.Contains(string(text), expected) {
			t.Fatalf("the managed PTY definition lacks %s", expected)
		}
	}
	if strings.Contains(string(text), "/unverified/ffmpeg") || prepares != 1 || starts != 1 {
		t.Fatalf("unexpected encoder or activation counts: prepares=%d starts=%d", prepares, starts)
	}
	if state, err := service.Status(); err != nil || state.Relay != relay || !state.Installed ||
		state.BundledVersion != companionFixtureVersion || state.InstalledVersion != companionFixtureVersion {
		t.Fatalf("published versions not reflected by status: %+v (%v)", state, err)
	}

	// A later Web start may have no prepared directory. It can still manage
	// the owned service and cannot replace its mode.
	reopened := service
	reopened.manager.bundled = false
	reopened.prepare = nil
	if err := reopened.Enable(t.Context(), relay); err == nil || starts != 1 {
		t.Fatalf("enabled a different installation mode: %v", err)
	}
	busy = true
	if err := reopened.Disable(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state, err := reopened.Status(); err != nil || !state.Installed || !state.PendingDisable || stops != 0 ||
		state.InstalledVersion != companionFixtureVersion {
		t.Fatalf("busy session did not retain the service and installed version: %+v (%v)", state, err)
	}
	if err := service.Enable(t.Context(), relay); err == nil || starts != 1 || prepares != 1 {
		t.Fatalf("an enable replaced a pending stop: %v", err)
	}
	manifest := filepath.Join(filepath.Dir(filepath.Dir(installed.Application)), "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"version":"2.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if state, err := reopened.Status(); err != nil || !state.Installed || state.InstalledVersion != "" || state.BundleError == "" {
		t.Fatalf("status trusted a modified receipt: %+v (%v)", state, err)
	}
	busy = false
	if err := reopened.disable(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if state, err := reopened.Status(); err != nil || state.Installed || state.PendingDisable || stops != 1 {
		t.Fatalf("queued disable did not remove the idle service: %+v (%v)", state, err)
	}
	if _, err := os.Lstat(plist); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("launch definition remains after stop: %v", err)
	}
}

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

	"golang.org/x/sys/unix"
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
		prepare: func(ctx context.Context, opts Options, publication companionPublication) (BundledTerminalInstall, error) {
			prepares++
			if opts.Home != home || opts.Relay != relay {
				return BundledTerminalInstall{}, errors.New("unexpected prepared installation options")
			}
			var err error
			installed, err = publishBundledTerminalManaged(ctx, account, companionFixtureVersion, companionFixtureBuild, companionFixture(), publication)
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

func TestBundledWebServiceUpgrade(t *testing.T) {
	for _, mode := range []string{
		"activate", "bootstrap failure", "failed bootstrap after registration", "failed bootstrap before control socket", "canceled startup",
	} {
		t.Run(mode, func(t *testing.T) {
			testBundledWebServiceUpgrade(t, mode)
		})
	}
}

func testBundledWebServiceUpgrade(t *testing.T, mode string) {
	t.Helper()
	account, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(account, "computer-home")
	share := filepath.Join(account, ".local", "share")
	const relay = "ws://127.0.0.1:1/v1/link"
	const newer = "1.0.0-test.2"
	const newerBuild = "fixture-build-2"
	var loaded, busy, failBootstrap bool
	var cancelStartup context.CancelFunc
	starts, stops := 0, 0
	manager := launchComputerManager{agents: filepath.Join(account, "Library", "LaunchAgents"), uid: 501, bundled: true}
	manager.run = func(ctx context.Context, args ...string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch args[0] {
		case "print":
			if !loaded {
				return errServiceNotLoaded
			}
		case "bootstrap":
			starts++
			if failBootstrap {
				if mode == "canceled startup" {
					loaded = true
					cancelStartup()
					return nil
				}
				loaded = mode == "failed bootstrap after registration" || mode == "failed bootstrap before control socket"
				return errors.New("fixture bootstrap failed")
			}
			loaded = true
		case "bootout":
			stops++
			loaded = false
		default:
			t.Fatalf("unexpected launch control operation %s", args[0])
		}
		return nil
	}
	manager.local = func(dir, method string, _ []string) (json.RawMessage, error) {
		switch method {
		case "status":
			if loaded && dir == home && !(failBootstrap && (mode == "failed bootstrap before control socket" || mode == "canceled startup")) {
				return json.RawMessage(`{"relay":"ws://127.0.0.1:1/v1/link"}`), nil
			}
			return nil, os.ErrNotExist
		case "prepare-stop":
			if busy {
				return nil, errComputerBusy
			}
		case "cancel-stop":
		default:
			t.Fatalf("unexpected local operation %s", method)
		}
		return json.RawMessage(`{}`), nil
	}
	p := companionFixture()
	web := WebService{manager: manager, home: home, bin: "/fixture/godbot",
		prepare: func(ctx context.Context, opts Options, publication companionPublication) (BundledTerminalInstall, error) {
			return publishBundledTerminalManaged(ctx, account, p.manifest.Proof.Version, p.manifest.Proof.BuildID, p, publication)
		}}
	if err := web.Enable(t.Context(), relay); err != nil {
		t.Fatal(err)
	}
	loc, err := manager.locate(home, false)
	if err != nil {
		t.Fatal(err)
	}
	old, err := loc.installed()
	if err != nil || old.Bundle == nil {
		t.Fatalf("original bundle: %v", err)
	}
	identity := []byte(`{"relay":"ws://127.0.0.1:1/v1/link","pairedControllers":["fixture-controller"]}`)
	identityPath := filepath.Join(home, "identity.json")
	if err := os.WriteFile(identityPath, identity, 0600); err != nil {
		t.Fatal(err)
	}
	p.cli = []byte("replacement terminal host")
	p.app[preparedDesktopBinary] = []byte("replacement graphical application")
	p.encoder["ffmpeg"] = []byte("replacement encoder")
	p.manifest.Proof.Version, p.manifest.Proof.BuildID, p.manifest.Proof.CLIHash = newer, newerBuild, desktopSHA(p.cli)
	p.manifest.Proof.Bundle[preparedDesktopBinary] = desktopSHA(p.app[preparedDesktopBinary])
	p.manifest.Proof.Encoder.Files["ffmpeg"] = desktopPinnedFile{int64(len(p.encoder["ffmpeg"])), desktopSHA(p.encoder["ffmpeg"])}
	busy = true
	if err := web.Enable(t.Context(), relay); err == nil || !loaded || starts != 1 || stops != 0 {
		t.Fatalf("upgrade interrupted the active service: running=%t starts=%d stops=%d error=%v", loaded, starts, stops, err)
	}
	if err := web.Disable(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state, err := web.Status(); err != nil || !state.PendingDisable || state.InstalledVersion != companionFixtureVersion {
		t.Fatalf("busy service was not retained: %+v %v", state, err)
	}
	busy = false
	if err := web.disable(t.Context(), true); err != nil || loaded || stops != 1 {
		t.Fatalf("requested stop did not complete: %v", err)
	}
	foreign := web
	foreign.home = filepath.Join(account, "another-computer-home")
	if err := foreign.Enable(t.Context(), relay); err == nil || loaded {
		t.Fatalf("another profile could replace the companion: %v", err)
	}
	hostLock, err := lockIdleComputerHome(home, unix.O_CREAT)
	if err != nil {
		t.Fatal(err)
	}
	if err := web.Enable(t.Context(), relay); err == nil || starts != 1 {
		hostLock.Close()
		t.Fatalf("an active foreground Computer Host was replaced: %v", err)
	}
	if err := hostLock.Close(); err != nil {
		t.Fatal(err)
	}
	guiLock, err := lockCompanion(share, unix.O_RDONLY, unix.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	if err := web.Enable(t.Context(), relay); err == nil || starts != 1 {
		guiLock.Close()
		t.Fatalf("graphical access was interrupted: %v", err)
	}
	if err := guiLock.Close(); err != nil {
		t.Fatal(err)
	}
	if mode == "activate" {
		executable := filepath.Join(old.Bundle.Application, preparedDesktopBinary)
		if err := os.WriteFile(executable, []byte("altered old executable"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := web.Enable(t.Context(), relay); err == nil || starts != 1 {
			t.Fatalf("upgrade replaced an unverified tree: %v", err)
		}
		if err := os.WriteFile(executable, companionFixture().app[preparedDesktopBinary], 0700); err != nil {
			t.Fatal(err)
		}
	}
	if mode != "activate" {
		failBootstrap = true
		request, cancel := context.WithCancel(t.Context())
		cancelStartup = cancel
		err := web.Enable(request, relay)
		cancel()
		if err == nil || loaded {
			t.Fatalf("bootstrap failure did not restore stopped state: running=%t error=%v", loaded, err)
		}
		if version, warning := old.Bundle.installedVersion(); version != companionFixtureVersion || warning != "" {
			t.Fatalf("rollback lost previous manifests: %q %q", version, warning)
		}
		for _, path := range []string{loc.planPath, loc.plistPath} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rollback left a launch service file: %v", err)
			}
		}
		if data, err := os.ReadFile(old.Bundle.Encoder); err != nil || string(data) != string(companionFixture().encoder["ffmpeg"]) {
			t.Fatalf("rollback lost previous encoder: %v", err)
		}
		if data, err := os.ReadFile(old.Bundle.Launcher); err != nil || string(data) != string(companionFixture().cli) {
			t.Fatalf("rollback lost previous executable: %v", err)
		}
		failBootstrap = false
	}
	if err := web.Enable(t.Context(), relay); err != nil {
		t.Fatal(err)
	}
	next, err := loc.installed()
	if err != nil || next.Bundle == nil || next.Bundle.BuildID != newerBuild || next.Bundle.Application != old.Bundle.Application ||
		next.Bundle.Launcher != old.Bundle.Launcher || next.Bundle.Encoder == old.Bundle.Encoder {
		t.Fatalf("upgraded service did not retain the managed paths and new encoder: %+v %v", next.Bundle, err)
	}
	if got, err := os.ReadFile(identityPath); err != nil || string(got) != string(identity) {
		t.Fatalf("upgrade changed the existing pairing identity: %v", err)
	}
	if state, err := web.Status(); err != nil || !state.Installed || state.InstalledVersion != newer {
		t.Fatalf("did not report the active upgrade: %+v %v", state, err)
	}
	if matches, err := filepath.Glob(filepath.Join(share, companionReleasePrefix+"*")); err != nil || len(matches) != 0 {
		t.Fatalf("staged directories remain after upgrade: %v %v", matches, err)
	}
}

package computer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

const computerServiceHelper = "GODBOT_COMPUTER_SERVICE_TEST_HELPER"

func TestComputerServiceTestProcess(t *testing.T) {
	if os.Getenv(computerServiceHelper) != "1" {
		return
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	host, err := Start(ctx, Options{Home: os.Getenv("HOME"), Relay: "ws://127.0.0.1:1/v1/link"})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	<-ctx.Done()
}

func TestManagedComputerUsesSeparateProcessAndKeepsControllerState(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	host, err := Start(t.Context(), Options{Home: home, Relay: "ws://127.0.0.1:1/v1/link"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := linkproto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := linkproto.DeviceIDFor(key.PublicKey)
	var offer struct{ URI string }
	raw, err := Local(home, "pair", nil)
	if err != nil || json.Unmarshal(raw, &offer) != nil {
		t.Fatalf("could not create a controller offer: %v", err)
	}
	pair, err := linkproto.ParseMachinePairingURI(offer.URI)
	if err != nil || !host.trust.Authorize(id, key.PublicKey, linkproto.HandshakeHello{PairingCode: &pair.Code}) {
		t.Fatal("could not seed the controller")
	}
	if _, err := Local(home, "grant", []string{id, "terminal"}); err != nil {
		t.Fatal(err)
	}
	identity, err := os.ReadFile(filepath.Join(home, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	host.Close()
	agents := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var child *exec.Cmd
	t.Cleanup(func() {
		if child != nil {
			child.Process.Kill()
			_ = child.Wait()
		}
	})
	var calls []string
	starts := 0
	var busy atomic.Bool
	manager := launchComputerManager{agents: agents, uid: 501, local: func(home, method string, args []string) (json.RawMessage, error) {
		if method == "prepare-stop" && busy.Load() {
			return nil, errComputerBusy
		}
		return Local(home, method, args)
	}}
	manager.run = func(_ context.Context, args ...string) error {
		calls = append(calls, args[0])
		switch args[0] {
		case "print":
			if child == nil {
				return errServiceNotLoaded
			}
			return nil
		case "bootstrap":
			starts++
			child = exec.Command(binary, "-test.run=^TestComputerServiceTestProcess$")
			child.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", computerServiceHelper + "=1"}
			if err := child.Start(); err != nil {
				return err
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := Local(home, "status", nil); err == nil {
					return nil
				}
				time.Sleep(20 * time.Millisecond)
			}
			return errors.New("the isolated agent did not create its Unix socket")
		case "bootout":
			if child == nil {
				return errors.New("the isolated agent was not loaded")
			}
			if err := child.Process.Signal(syscall.SIGTERM); err != nil {
				return err
			}
			err := child.Wait()
			child = nil
			return err
		default:
			return errors.New("unexpected launch manager command")
		}
	}
	const relay = "ws://127.0.0.1:1/v1/link"
	service := WebService{manager: manager, home: home, bin: binary, env: []string{"HOME=" + home, "GH_TOKEN=fixture-secret"}}
	absent := service
	absent.home = filepath.Join(home, "not-configured")
	if got, err := absent.Status(); err != nil || got.Installed {
		t.Fatalf("unexpected status for missing directory: %+v %v", got, err)
	}
	if _, err := os.Stat(absent.home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only status created the computer directory: %v", err)
	}
	if err := service.Enable(t.Context(), relay); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	// A second CLI/Web lifetime can inspect the existing service without replacing it.
	recreated := service
	if err := recreated.Enable(t.Context(), relay); err != nil || child.Process.Pid != pid || starts != 1 {
		t.Fatalf("idempotent install: %v %v", err, calls)
	}
	var paired []struct {
		DeviceID string   `json:"deviceId"`
		Grants   []string `json:"grants"`
	}
	raw, err = Local(home, "controllers", nil)
	if err != nil || json.Unmarshal(raw, &paired) != nil || len(paired) != 1 ||
		paired[0].DeviceID != id || !slices.Equal(paired[0].Grants, []string{"terminal"}) {
		t.Fatalf("pairing or grants were lost: %v %s", err, raw)
	}
	busy.Store(true)
	if err := service.Disable(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state, err := recreated.Status(); err != nil || !state.Installed || !state.PendingDisable || state.Relay != relay {
		t.Fatalf("recreated Web service did not recover pending stop: %+v %v", state, err)
	}
	if err := recreated.Enable(t.Context(), relay); err == nil {
		t.Fatal("enable overwrote the pending stop")
	}
	if err := recreated.CancelDisable(); err != nil {
		t.Fatal(err)
	}
	busy.Store(false)
	if err := recreated.disable(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got, err := recreated.Status(); err != nil || !got.Installed || got.PendingDisable || child.Process.Pid != pid {
		t.Fatalf("canceled request stopped the child: %+v %v", got, err)
	}
	busy.Store(true)
	if err := recreated.Disable(t.Context()); err != nil {
		t.Fatal(err)
	}
	busy.Store(false)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	warnings := make(chan error, 1)
	go func() {
		defer close(done)
		recreated.Run(ctx, func(err error) {
			select {
			case warnings <- err:
			default:
			}
		})
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if state, err := recreated.Status(); err == nil && !state.Installed && !state.PendingDisable && state.Relay == relay {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reconciler did not remove the pending service")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	select {
	case err := <-warnings:
		t.Fatal(err)
	default:
	}
	if child != nil || starts != 1 || !slices.Contains(calls, "bootout") {
		t.Fatalf("pending Web stop did not unload the original child: %v", calls)
	}
	if got, err := os.ReadDir(agents); err != nil || len(got) != 0 {
		t.Fatalf("launch definition survived uninstall: %v %v", got, err)
	}
	if after, err := os.ReadFile(filepath.Join(home, "identity.json")); err != nil || string(after) != string(identity) {
		t.Fatalf("uninstall changed account data: %v", err)
	}
}

func TestManagedComputerStopRejectsLiveAndPendingSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	host, err := Start(t.Context(), Options{Home: home, Relay: "ws://127.0.0.1:1/v1/link"})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	peer := link.Request{DeviceID: "fixture-controller", TunnelID: "fixture-tunnel"}
	request := json.RawMessage(`{"mode":"terminal","requestId":"first"}`)
	opened, err := host.remote(t.Context(), "session.open", request, peer)
	if err != nil {
		t.Fatal(err)
	}
	id := opened.(map[string]any)["sessionId"].(string)
	stop := func() error {
		_, err := Local(home, "prepare-stop", []string{"service-disable-token"})
		return err
	}
	if err := stop(); !errors.Is(err, errComputerBusy) {
		t.Fatalf("pending session was not protected: %v", err)
	}
	var status struct{ Busy bool }
	raw, err := Local(home, "status", nil)
	if err != nil || json.Unmarshal(raw, &status) != nil || !status.Busy {
		t.Fatalf("status did not report the pending remote session: %v %s", err, raw)
	}
	if _, err := Local(home, "approve", []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err == nil {
		t.Fatal("approved session was not protected")
	}
	terminal, err := json.Marshal(map[string]any{"sessionId": id, "cols": 80, "rows": 24})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.remote(t.Context(), "terminal.open", terminal, peer); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err == nil {
		t.Fatal("the running PTY was not protected")
	}
	if _, err := Local(home, "stop", []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	request = json.RawMessage(`{"mode":"terminal","requestId":"next"}`)
	if _, err := host.remote(t.Context(), "session.open", request, peer); err == nil {
		t.Fatal("a controller opened a session during disable")
	}
	if _, err := Local(home, "cancel-stop", []string{"service-disable-token"}); err != nil {
		t.Fatal(err)
	}
	if _, err := host.remote(t.Context(), "session.open", request, peer); err != nil {
		t.Fatalf("cancelling a failed service operation did not reopen admission: %v", err)
	}
}

func TestFailedComputerServiceStopReopensAdmission(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	const relay = "ws://127.0.0.1:1/v1/link"
	host, err := Start(t.Context(), Options{Home: home, Relay: relay})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	bootoutFailed := errors.New("fixture bootout failure")
	bootoutCalls := 0
	manager := launchComputerManager{
		agents: t.TempDir(), uid: 501, local: Local,
		run: func(_ context.Context, args ...string) error {
			if args[0] == "bootout" {
				bootoutCalls++
				return bootoutFailed
			}
			if args[0] != "print" {
				t.Fatalf("unexpected launchd call %v", args)
			}
			return nil
		},
	}
	loc, lock, err := manager.lock(home, false)
	if err != nil {
		t.Fatal(err)
	}
	err = manager.writeDefinition(loc, "/bin/godbot", relay, "", nil)
	lock.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.uninstall(t.Context(), home); !errors.Is(err, bootoutFailed) {
		t.Fatalf("uninstall returned %v", err)
	}
	peer := link.Request{DeviceID: "fixture-controller", TunnelID: "fixture-tunnel"}
	if _, err := host.remote(t.Context(), "session.open", json.RawMessage(`{"mode":"terminal","requestId":"after-failed-stop"}`), peer); err != nil {
		t.Fatalf("failed unload left admission sealed: %v", err)
	}
	if err := manager.uninstall(t.Context(), home); err == nil || bootoutCalls != 1 {
		t.Fatalf("busy uninstall reached launchd: %v", err)
	}
	if installed, err := loc.installed(); err != nil || installed.Version != 1 {
		t.Fatalf("failed uninstall changed the definition: %v", err)
	}
	if err := manager.install(t.Context(), Options{Home: home, Relay: "ws://127.0.0.1:2/v1/link"}, "/bin/godbot", nil); err == nil {
		t.Fatal("a different relay was allowed to replace the service")
	}
}

func TestManagedComputerWebDoesNotAffectForegroundHost(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	const relay = "ws://127.0.0.1:1/v1/link"
	host, err := Start(t.Context(), Options{Home: home, Relay: relay})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	service := WebService{
		home: home, bin: binary,
		manager: launchComputerManager{
			agents: t.TempDir(), uid: 501, local: Local,
			run: func(_ context.Context, args ...string) error {
				if args[0] != "print" {
					t.Fatalf("foreground host led to a launch service write: %v", args)
				}
				return errServiceNotLoaded
			},
		},
	}
	if err := service.Disable(t.Context()); err == nil {
		t.Fatal("foreground host allowed managed disable")
	}
	if err := service.CancelDisable(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".launch-agent.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disable or cancel wrote to an unmanaged home: %v", err)
	}
	if err := service.Enable(t.Context(), relay); err == nil {
		t.Fatal("foreground host was taken over without its shutdown")
	}
	if _, err := Local(home, "status", nil); err != nil {
		t.Fatalf("foreground host stopped: %v", err)
	}
}

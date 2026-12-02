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
	"strings"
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
	manager := launchComputerManager{agents: agents, uid: 501, local: Local}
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
	opts := Options{Home: home, Relay: "ws://127.0.0.1:1/v1/link"}
	if err := manager.install(t.Context(), opts, binary, []string{"HOME=" + home, "GH_TOKEN=fixture-secret"}); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	// A second CLI/Web lifetime can inspect the existing service without replacing it.
	recreated := manager
	if err := recreated.install(t.Context(), opts, binary, nil); err != nil || child.Process.Pid != pid || starts != 1 {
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
	if err := recreated.uninstall(t.Context(), home); err != nil {
		t.Fatal(err)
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
	if err := stop(); err == nil || !strings.Contains(err.Error(), "awaiting approval") {
		t.Fatalf("pending session was not protected: %v", err)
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

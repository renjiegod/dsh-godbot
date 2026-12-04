package service

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

type unknownLaunchAgent struct{}

func (unknownLaunchAgent) Error() string { return "unknown launchd service" }
func (unknownLaunchAgent) ExitCode() int { return 113 }

func TestLaunchAgentStartStopAndRecovery(t *testing.T) {
	var calls []string
	loaded := false
	manager := Manager{
		GOOS: "darwin",
		Dir:  t.TempDir(),
		Run: func(name string, args ...string) error {
			calls = append(calls, name+" "+strings.Join(args, " "))
			loaded = args[0] == "bootstrap"
			return nil
		},
		Output: func(name string, args ...string) ([]byte, error) {
			if name != "launchctl" || !slices.Equal(args, []string{"print", domain() + "/" + Label}) {
				t.Fatalf("unexpected status command: %s %v", name, args)
			}
			if !loaded {
				return nil, unknownLaunchAgent{}
			}
			return []byte("\tstate = running\n"), nil
		},
	}
	spec := FromEnvironment("/bin/godbot", t.TempDir(), "127.0.0.1:4891", nil)
	spec.Managed = true
	if state, err := manager.State(); err != nil || state != Uninstalled {
		t.Fatalf("before start: %s, %v", state, err)
	}
	if err := manager.Start(spec); err != nil {
		t.Fatal(err)
	}
	definition, err := os.ReadFile(manager.File())
	if err != nil || !bytes.Contains(definition, []byte("supervise")) {
		t.Fatalf("first start should install a managed service: %v", err)
	}
	if err := manager.Start(Spec{}); err != nil || len(calls) != 1 {
		t.Fatalf("starting a running service: %v, %v", err, calls)
	}
	if state, err := manager.State(); err != nil || state != Running {
		t.Fatalf("after start: %s, %v", state, err)
	}
	if err := manager.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Stop(); err != nil || len(calls) != 2 {
		t.Fatalf("stopping an unloaded service: %v, %v", err, calls)
	}
	if state, err := manager.State(); err != nil || state != Stopped {
		t.Fatalf("after stop: %s, %v", state, err)
	}
	if err := manager.Restart(); err != nil {
		t.Fatal(err)
	}
	want := []string{"launchctl bootstrap " + domain() + " " + manager.File(),
		"launchctl bootout " + domain() + "/" + Label, "launchctl bootstrap " + domain() + " " + manager.File()}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls: %v, want %v", calls, want)
	}
	after, err := os.ReadFile(manager.File())
	if err != nil || !bytes.Equal(definition, after) {
		t.Fatalf("lifecycle commands changed the service definition: %v", err)
	}
}

func TestSystemdControlUsesTheExistingUserUnit(t *testing.T) {
	var calls []string
	active := "inactive"
	manager := Manager{
		GOOS: "linux", Dir: t.TempDir(),
		background: &backgroundService{home: t.TempDir()},
		Run: func(name string, args ...string) error {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil
		},
		Output: func(name string, args ...string) ([]byte, error) {
			if name != "systemctl" || !slices.Equal(args, []string{"--user", "show", "--property=ActiveState", "--value", Label + ".service"}) {
				return nil, errors.New("unexpected systemctl command")
			}
			return []byte(active + "\n"), nil
		},
	}
	original := []byte("existing unit\n")
	if err := os.WriteFile(manager.File(), original, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, err := manager.State(); err != nil || state != Stopped {
		t.Fatalf("inactive unit: %s, %v", state, err)
	}
	if err := manager.Start(Spec{}); err != nil {
		t.Fatal(err)
	}
	active = "active"
	if state, err := manager.State(); err != nil || state != Running {
		t.Fatalf("active unit: %s, %v", state, err)
	}
	if err := manager.Stop(); err != nil {
		t.Fatal(err)
	}
	want := []string{"systemctl --user start " + Label + ".service", "systemctl --user stop " + Label + ".service"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls: %v, want %v", calls, want)
	}
	after, err := os.ReadFile(manager.File())
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("lifecycle commands changed the service definition: %v", err)
	}
}

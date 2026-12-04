package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackgroundControlWithWorkspaceAlias(t *testing.T) {
	home := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	manager := backgroundService{home: alias}
	checkState := func(want State) {
		t.Helper()
		if got, err := manager.state(); err != nil || got != want {
			t.Fatalf("background state = %q, %v, want %q", got, err, want)
		}
	}
	checkState(Uninstalled)
	if err := manager.write(FromEnvironment("/bin/godbot", home, DefaultListen, nil)); err != nil {
		t.Fatal(err)
	}
	checkState(Stopped)

	stopping := make(chan struct{})
	closeControl, err := ListenBackgroundControl(home, func() { close(stopping) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeControl != nil {
			closeControl()
		}
	}()
	checkState(Running)

	stopped := make(chan error, 1)
	go func() { stopped <- manager.stop() }()
	select {
	case <-stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("the supervisor did not receive the stop request")
	}
	select {
	case err := <-stopped:
		t.Fatalf("stop returned before supervisor cleanup: %v", err)
	default:
	}
	closeControl()
	closeControl = nil
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	checkState(Stopped)
}

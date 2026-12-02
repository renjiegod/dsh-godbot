package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGuestCleanupRetriesTheSameUnit(t *testing.T) {
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(work, "failed-once")
	ro := false
	account := Account{
		ID: "fixture", MachineID: "22222222222222222222222222222222", UID: 1000,
		Programs: map[string]string{"antigravity": "/opt/fixture/agy"},
		SSH: []string{"/bin/sh", "-c", `
			[ "$8" = 'stop' ] || exit 3
			if [ -f "$1" ]; then
				[ "$(cat "$1")" = "${10}" ] || exit 4
			else
				printf '%s' "${10}" > "$1"
				exit 5
			fi
		`, "fixture", receipt},
		Workspaces: []Workspace{{work, "/work", &ro, "virtiofs", "fixture"}},
	}
	guest, err := account.guest("antigravity", work)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	input, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close() })
	e := &Execution{guest: guest, tunnel: &sshTunnel{input: input, done: done},
		units: []string{"godbot-agent-12345678-1234-1234-1234-123456789abc.service"}}
	if err := e.Close(); err == nil {
		t.Fatal("the first guest stop was reported as successful")
	}
	if _, err := e.Command(nil); err == nil {
		t.Fatal("execution accepted a new launch while cleanup was pending")
	}
	if err := e.Close(); err != nil {
		t.Fatalf("retry did not stop the original unit: %v", err)
	}
	if len(e.units) != 0 {
		t.Fatal("confirmed units remain pending")
	}
}

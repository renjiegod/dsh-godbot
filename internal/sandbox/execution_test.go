package sandbox

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenTunnelUsesLauncherProtocol(t *testing.T) {
	const launcher = `
		mode=$1
		shift
		[ "$#" = 8 ] && [ "$1" = -T ] && [ "$2" = -R ] &&
			[ "$3" = 127.0.0.1:4242:127.0.0.1:4242 ] && [ "$4" = -- ] &&
			[ "$5" = /usr/bin/python3 ] && [ "$6" = -I ] && [ "$7" = -c ] || exit 2
		[ "$mode" = ready ] || exit 255
		printf 'ready\n'
		read -r ignored || :
	`
	for _, mode := range []string{"ready", "forward-refused"} {
		t.Run(mode, func(t *testing.T) {
			account := Account{SSH: []string{"/bin/sh", "-c", launcher, "test-launcher", mode}}
			tunnel, err := openTunnel(t.Context(), account, "4242")
			if tunnel != nil {
				tunnel.close()
			}
			if mode == "forward-refused" {
				if err == nil || tunnel != nil {
					t.Fatal("a launcher that did not establish forwarding was accepted")
				}
				return
			}
			if err != nil || tunnel == nil {
				t.Fatalf("documented SSH launcher rejected the tunnel: %v", err)
			}
		})
	}
}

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
	controlDir := filepath.Join(work, "_godbot")
	if err := os.Mkdir(controlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(controlDir, "control.sqlite3")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE leases (id TEXT NOT NULL, token TEXT PRIMARY KEY, pid INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO leases VALUES ('fixture', 'execution-token', ?)", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	guest.use = &limaUse{home: work, id: "fixture", token: "execution-token"}
	countLeases := func() int {
		t.Helper()
		var count int
		if err := db.QueryRow("SELECT count(*) FROM leases").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	e := &Execution{guest: guest, tunnel: &sshTunnel{input: input, done: done},
		units: []string{"godbot-agent-12345678-1234-1234-1234-123456789abc.service"}}
	if err := e.Close(); err == nil {
		t.Fatal("the first guest stop was reported as successful")
	}
	if countLeases() != 1 {
		t.Fatal("an unconfirmed guest cleanup released the shared lease")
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
	if countLeases() != 0 {
		t.Fatal("confirmed cleanup left the shared lease active")
	}
}

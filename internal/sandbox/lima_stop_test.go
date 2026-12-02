package sandbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLimaStopClaimsSharedControllerAndConfirmsIdleGuest(t *testing.T) {
	userHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "gb-a12345678903"
	const machine = "a1234567890123456789012345678901"
	home, _, err := limaHomeEnvironment(userHome)
	if err != nil {
		t.Fatal(err)
	}
	dir, instance := filepath.Join(home, "_godbot", id), filepath.Join(home, id)
	registry := filepath.Join(userHome, "registry")
	profile := filepath.Join(userHome, "profile")
	project := filepath.Join(userHome, "project")
	binary := filepath.Join(home, "_tools", "lima-"+limaVersion, "bin", "limactl")
	for _, path := range []string{dir, instance, registry, profile, project, filepath.Dir(binary)} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(dir, "config.yaml"), filepath.Join(dir, "ssh.sh"), filepath.Join(instance, "lima.yaml"), filepath.Join(instance, "ssh.config")} {
		write(path, "", 0o600)
	}
	script := `#!/bin/sh
set -eu
test "$1" = "--tty=false"
case "$2" in
    list)
        test "$#" = 4 && test "$3" = "--json" && test "$4" = "` + id + `"
        printf '{"name":"%s","status":"%s","vmType":"vz"}\n' "$4" "$(cat "$LIMA_HOME/fixture-state")"
        ;;
    shell)
        test "$#" = 13 && test "$3" = "--start=false" && test "$4" = "--preserve-env=false"
        test "$5" = "--workdir=/" && test "$6" = "--" && test "$7" = "` + id + `"
        test "$8" = "/usr/bin/python3" && test "$9" = "-I" && test "${10}" = "-c"
        test "${12}" = "1234" && test "${13}" = "` + machine + `"
        cat "$LIMA_HOME/fixture-guest"
        ;;
    stop)
        test "$#" = 3 && test "$3" = "` + id + `"
        printf x >> "$LIMA_HOME/fixture-stop-count"
        test "$(cat "$LIMA_HOME/fixture-stop-mode")" = "complete"
        printf Stopped > "$LIMA_HOME/fixture-state"
        ;;
    *) exit 2 ;;
esac
`
	write(binary, script, 0o700)
	write(filepath.Join(home, "fixture-state"), "Running", 0o600)
	write(filepath.Join(home, "fixture-guest"), "idle", 0o600)
	write(filepath.Join(home, "fixture-stop-mode"), "fail", 0o600)
	dbPath := filepath.Join(home, "_godbot", "control.sqlite3")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE instances (id TEXT PRIMARY KEY, data TEXT NOT NULL);
		CREATE TABLE leases (id TEXT NOT NULL, token TEXT PRIMARY KEY, pid INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}
	seed := func(path string) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"id": id, "kind": "codex", "registered": true, "registry": path, "folder": project, "unrelated": "preserved"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT OR REPLACE INTO instances VALUES (?, ?)", id, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	seed(registry)
	account := Account{ID: id, UID: 1234, MachineID: machine, Programs: map[string]string{"codex": "/fixture/codex"},
		Workspaces: []Workspace{{HostPath: project, Filesystem: "virtiofs"}},
		SSH:        []string{"/bin/bash", filepath.Join(dir, "ssh.sh"), filepath.Join(instance, "ssh.config"), "lima-" + id},
		Start:      []string{"/usr/bin/env", "LIMA_HOME=" + home, binary, "--tty=false", "start", "--timeout=100s", id}}
	read := func() (limaRecord, map[string]any) {
		t.Helper()
		var raw string
		if err := db.QueryRow("SELECT data FROM instances WHERE id = ?", id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var record limaRecord
		var full map[string]any
		if json.Unmarshal([]byte(raw), &record) != nil || json.Unmarshal([]byte(raw), &full) != nil {
			t.Fatal("unreadable controller record")
		}
		return record, full
	}
	claimed := make(chan struct{})
	continueCheck := make(chan struct{})
	probe := limaProbe{platform: "darwin", arch: "arm64", uid: os.Getuid(), find: func(string) string { return "" },
		run: func(ctx context.Context, tool string, args, env []string) ([]byte, error) {
			switch tool {
			case "/usr/bin/sw_vers":
				return []byte("14.6.1"), nil
			case "/usr/sbin/sysctl":
				return []byte("1"), nil
			}
			if tool != binary || !slices.Contains(env, "LIMA_HOME="+home) || !slices.Contains(env, "HOME="+userHome) {
				return nil, errors.New("unexpected tool or isolated environment")
			}
			if args[1] == "shell" && !strings.Contains(args[10], "'/etc/machine-id'") {
				return nil, errors.New("guest probe did not verify the registered identity")
			}
			if args[1] == "stop" {
				latest, _ := read()
				if !latest.StoppedByUser || latest.Operation == nil || latest.Operation.Action != "stop" || latest.Operation.Token == "" {
					return nil, errors.New("stop started without committed intent")
				}
			}
			return runLimaProbe(ctx, tool, args, env)
		}}
	doStop := func(changed func()) error {
		return probe.manage(t.Context(), userHome, profile, registry, account, "stop", changed)
	}
	expectRefusal := func(err error, excerpt string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), excerpt) {
			t.Fatalf("wanted %q refusal, got %v", excerpt, err)
		}
	}
	seed(filepath.Join(userHome, "another-registry"))
	expectRefusal(doStop(nil), "does not belong")
	seed(registry)
	if _, err := db.Exec("INSERT INTO leases VALUES (?, 'running-agent', ?)", id, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	expectRefusal(doStop(nil), "active or unverified leases")
	if _, err := db.Exec("DELETE FROM leases WHERE token = 'running-agent'"); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(home, "fixture-guest"), "busy", 0o600)
	expectRefusal(doStop(nil), "guest is idle")
	if record, _ := read(); record.StoppedByUser || record.Operation != nil || record.Failure == nil {
		t.Fatal("guest refusal did not preserve the running state and release the operation")
	}
	if _, err := os.Stat(filepath.Join(home, "fixture-stop-count")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the busy guest received a stop command")
	}
	write(filepath.Join(home, "fixture-guest"), "idle", 0o600)
	result := make(chan error, 1)
	go func() {
		first := true
		result <- doStop(func() {
			if first {
				first = false
				close(claimed)
				<-continueCheck
			}
		})
	}()
	select {
	case <-claimed:
	case err := <-result:
		t.Fatalf("the stop could not be claimed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not announce its claim")
	}
	concurrent := doStop(nil)
	close(continueCheck)
	expectRefusal(concurrent, "pending lifecycle operation")
	expectRefusal(<-result, "could not verify the Lima instance stopped")
	if record, full := read(); !record.StoppedByUser || record.Operation != nil || record.Failure == nil || full["unrelated"] != "preserved" {
		t.Fatal("the controller did not keep stop intent and its unrelated metadata after failure")
	}
	write(filepath.Join(home, "fixture-stop-mode"), "complete", 0o600)
	if err := doStop(nil); err != nil {
		t.Fatal(err)
	}
	if record, _ := read(); !record.StoppedByUser || record.Operation != nil || record.Failure != nil {
		t.Fatal("the successful retry did not settle its operation")
	}
	if err := doStop(nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(home, "fixture-stop-count")); err != nil || string(raw) != "xx" {
		t.Fatal("the stopped VM was invoked again or a previous stop wasn't recorded")
	}
}

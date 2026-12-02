package sandbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLimaStartGuardsDiskAndPreservesManualStopUntilGuestVerified(t *testing.T) {
	userHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, _, err := limaHomeEnvironment(userHome)
	if err != nil {
		t.Fatal(err)
	}
	const id, machine = "gb-222222222222", "a1234567890123456789012345678901"
	root := filepath.Join(home, "_godbot", id)
	instance := filepath.Join(home, id)
	global := filepath.Join(home, "_config")
	registry := filepath.Join(userHome, "registry")
	profile := filepath.Join(userHome, "profile")
	project := filepath.Join(userHome, "project")
	binary := filepath.Join(home, "_tools", "lima-"+limaVersion, "bin", "limactl")
	for _, dir := range []string{root, instance, global, registry, profile, project, filepath.Dir(binary)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(binary, "injected lima process runner", 0o700)
	write(filepath.Join(root, "config.yaml"), "existing controller configuration", 0o600)
	write(filepath.Join(root, "ssh.sh"), "not executed", 0o600)
	versionFile := filepath.Join(instance, "lima-version")
	write(versionFile, "v"+limaVersion, 0o600)
	write(filepath.Join(instance, "vz-identifier"), "existing identity", 0o600)
	write(filepath.Join(instance, "ssh.config"), "owner-controlled guest connection", 0o600)
	configPath := filepath.Join(instance, "lima.yaml")
	disk := filepath.Join(instance, "disk")
	// Sparse file: the guard only reads metadata and should never read 12 GiB.
	newDisk := func(path string) {
		t.Helper()
		write(path, "fixture persistent disk marker", 0o600)
		if err := os.Truncate(path, limaStartDiskBytes); err != nil {
			t.Fatal(err)
		}
	}
	newDisk(disk)
	ro := false
	account := Account{ID: id, UID: 1234, MachineID: machine, Programs: map[string]string{"codex": "/usr/bin/true"},
		Workspaces: []Workspace{{HostPath: project, GuestPath: "/mnt/godbot-workspace", Filesystem: "virtiofs", ReadOnly: &ro, Source: "mount0"}},
		SSH:        []string{"/bin/bash", filepath.Join(root, "ssh.sh"), filepath.Join(instance, "ssh.config"), "lima-" + id},
		Start:      []string{"/usr/bin/env", "LIMA_HOME=" + home, binary, "--tty=false", "start", "--timeout=100s", id}}
	config := map[string]any{
		"images": []any{map[string]any{"location": filepath.Join(userHome, "image.img"), "arch": "aarch64", "digest": limaUbuntuArm64SHA}},
		"vmType": "vz", "mountType": "virtiofs", "cpus": 2, "memory": "2GiB", "disk": "12GiB",
		"mounts":      []any{map[string]any{"location": project, "mountPoint": account.Workspaces[0].GuestPath, "writable": true}},
		"containerd":  map[string]bool{"system": false, "user": false},
		"ssh":         map[string]bool{"loadDotSSHPubKeys": false, "forwardAgent": false, "forwardX11": false},
		"networkOpts": map[string]bool{"hostLoopback": false}, "propagateProxyEnv": false,
		"portForwards": []any{map[string]any{"guestIP": "0.0.0.0", "guestIPMustBeZero": false, "proto": "any", "ignore": true}},
	}
	writeConfig := func() {
		t.Helper()
		raw, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		write(configPath, string(raw), 0o600)
	}
	writeConfig()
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
	raw, err := json.Marshal(map[string]any{"id": id, "kind": "codex", "registered": true, "registry": registry,
		"folder": project, "stoppedByUser": true, "custom": "keep"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO instances VALUES (?, ?)", id, string(raw)); err != nil {
		t.Fatal(err)
	}
	record := func() limaRecord {
		t.Helper()
		var raw string
		if err := db.QueryRow("SELECT data FROM instances WHERE id = ?", id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var row limaRecord
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	state, observation, starts := "Stopped", "guest identity mismatch", 0
	probe := limaProbe{platform: "darwin", arch: "arm64", uid: os.Getuid(), find: func(string) string { return "" },
		run: func(_ context.Context, tool string, args, env []string) ([]byte, error) {
			switch tool {
			case "/usr/bin/sw_vers":
				return []byte("14.6.1"), nil
			case "/usr/sbin/sysctl":
				return []byte("1"), nil
			}
			if tool != binary || !slices.Contains(env, "LIMA_HOME="+home) {
				return nil, errors.New("unexpected runtime or scope")
			}
			switch args[1] {
			case "list":
				return []byte(`{"name":"` + id + `","status":"` + state + `","vmType":"vz"}`), nil
			case "start":
				if !slices.Equal(args, []string{"--tty=false", "start", "--timeout=100s", id}) ||
					record().Operation == nil || !record().Operation.StartIntent || !record().StoppedByUser {
					return nil, errors.New("start ran without committed intent")
				}
				starts++
				state = "Running"
				return nil, nil
			case "shell":
				if record().Operation == nil || !record().StoppedByUser ||
					!slices.Equal(args[11:], []string{"1234", machine, "/mnt/godbot-workspace", "mount0", "/usr/bin/true", "false"}) {
					return nil, errors.New("start probe lost the registered guest constraints")
				}
				return []byte(observation), nil
			}
			return nil, errors.New("unexpected Lima action")
		}}
	doStart := func() error { return probe.manage(t.Context(), userHome, profile, registry, account, "start", nil) }
	if _, err := db.Exec("INSERT INTO leases VALUES (?, 'live', ?)", id, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := doStart(); err == nil || starts != 0 {
		t.Fatal("an active lease did not prevent restarting the VM")
	}
	if _, err := db.Exec("DELETE FROM leases"); err != nil {
		t.Fatal(err)
	}
	write(versionFile, "v2.2.0", 0o600)
	if err := doStart(); err == nil || starts != 0 {
		t.Fatal("a disk created by another Lima version did not prevent the process call")
	}
	write(versionFile, "v"+limaVersion, 0o600)
	config["additionalDisks"] = []any{"not-allowed"}
	writeConfig()
	if err := doStart(); err == nil || starts != 0 {
		t.Fatal("an added disk did not prevent the Lima process call")
	}
	delete(config, "additionalDisks")
	writeConfig()
	override := filepath.Join(global, "override.yaml")
	write(override, "mounts: []", 0o600)
	if err := doStart(); err == nil || starts != 0 {
		t.Fatal("a host-level override did not prevent the Lima process call")
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if err := doStart(); err == nil || starts != 1 {
		t.Fatal("a failed guest verification counted as a successful start")
	}
	if row := record(); !row.StoppedByUser || row.Operation != nil || row.Failure == nil || !row.Failure.StartIntent {
		t.Fatal("failure lost manual stop intent or the ability to resume verification")
	}
	observation = "ready"
	if err := doStart(); err != nil || starts != 1 {
		t.Fatalf("verified retry re-launched an already running VM or failed: %v", err)
	}
	if row := record(); row.StoppedByUser || row.Operation != nil || row.Failure != nil {
		t.Fatal("verified guest did not settle its start")
	}
	if err := doStart(); err == nil || starts != 1 {
		t.Fatal("a new workflow could claim an unrelated Running VM")
	}
	if err := doStart(); err == nil || starts != 1 {
		t.Fatal("an invalid request manufactured a retry for an unrelated Running VM")
	}
}

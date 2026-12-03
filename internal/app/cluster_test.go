package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostedWorkerRequiresWritableEnrolledHomeAndOneSlot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GODBOT_HOME", home)
	path := filepath.Join(home, "profiles.json")
	if err := os.WriteFile(path, []byte(`{"review":{"botId":"local-review","timeoutSeconds":600}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseServe([]string{"--cluster-worker-profiles", path}, io.Discard); err == nil {
		t.Fatal("read-only host enabled cluster worker")
	}
	cfg, err := parseServe([]string{"--writable", "--cluster-worker-profiles", path}, io.Discard)
	if err != nil || cfg.clusterProfiles != path {
		t.Fatal(cfg.clusterProfiles, err)
	}
	if _, err = startClusterWorker(context.Background(), &cfg, nil, nil); err == nil || !strings.Contains(err.Error(), "join") {
		t.Fatalf("unenrolled worker started: %v", err)
	}
	dir := filepath.Join(home, "cluster", "worker")
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockFile(dir, "worker.lock", os.ErrExist)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err = startClusterWorker(context.Background(), &cfg, nil, nil); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("started two workers: %v", err)
	}
}

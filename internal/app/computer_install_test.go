package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparedDesktopInstallIsExplicitAndDoesNotCreateAService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prepared := filepath.Join(home, "prepared")
	service := filepath.Join(home, "service")
	if err := os.Mkdir(prepared, 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"computer", "install", "--home", service, "--relay", "ws://127.0.0.1:1/v1/link"}
	var out, stderr bytes.Buffer
	for _, path := range []string{prepared, ""} {
		out.Reset()
		stderr.Reset()
		if code := Run(append(append([]string{}, args...), "--prepared-desktop", path), "test", &out, &stderr); code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), "Graphical activation is unavailable") {
			t.Fatalf("desktop install without --check: exit %d, %s, %s", code, out.String(), stderr.String())
		}
	}
	out.Reset()
	stderr.Reset()
	if code := Run(append(args, "--prepared-desktop", prepared, "--check"), "test", &out, &stderr); code != 1 || out.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("desktop install accepted incomplete preparation: exit %d, %s, %s", code, out.String(), stderr.String())
	}
	for _, path := range []string{service, filepath.Join(home, "Library")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight changed service state at %s: %v", path, err)
		}
	}
}

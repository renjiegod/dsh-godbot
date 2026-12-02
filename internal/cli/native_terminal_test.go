package cli

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// trustScreen is Claude Code's folder trust prompt as the e2e suite's fixture draws
// it (test/e2e/fixtures/claude-terminal.mjs).
func trustScreen(cwd string, selected bool) string {
	no, yes := "❯ ", "  "
	if selected {
		no, yes = "  ", "❯ "
	}
	return "\x1b[2J\x1b[H" + strings.Join([]string{
		trustHeading, "", cwd, "", trustQuestion, "", trustNotice, "", "Security guide", "",
		no + "No, exit", yes + "Yes, I trust this folder", "", trustFooter,
	}, "\r\n")
}

func TestScreenWrapsAndJoinsLines(t *testing.T) {
	s := NewScreen(10, 4)
	s.Write([]byte("0123456789abc\r\nnext  \r\n─────"))
	got := s.Lines()
	want := []string{"0123456789abc", "next"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	s.Write([]byte("\x1b[2J\x1b[3;2Hhi\x1b[1;1Htop\x1b[K"))
	if got := s.Lines(); strings.Join(got, "|") != "top|hi" {
		t.Fatalf("after clear and moves = %q", got)
	}
	// A multi-byte character split across writes still prints once.
	s = NewScreen(10, 2)
	s.Write([]byte("❯"[:2]))
	s.Write([]byte("❯"[2:] + " x"))
	if got := s.Lines(); len(got) != 1 || got[0] != "❯ x" {
		t.Fatalf("split rune = %q", got)
	}
	// Scrolling keeps the last rows.
	s = NewScreen(5, 2)
	s.Write([]byte("a\r\nb\r\nc"))
	if got := s.Lines(); strings.Join(got, "|") != "b|c" {
		t.Fatalf("scrolled = %q", got)
	}
}

func TestFolderTrustReadsTheDialog(t *testing.T) {
	cwd := "/private/var/folders/xy/a very long folder name/that wraps past the edge of a narrow terminal/work"
	for _, cols := range []int{40, 80, 120} {
		s := NewScreen(cols, 40)
		s.Write([]byte(trustScreen(cwd, false)))
		if got := FolderTrustAction(s.Lines(), cwd); got != "select" {
			t.Fatalf("cols %d: unselected dialog = %q (%q)", cols, got, s.Lines())
		}
		s.Write([]byte(trustScreen(cwd, true)))
		if got := FolderTrustAction(s.Lines(), cwd); got != "confirm" {
			t.Fatalf("cols %d: selected dialog = %q", cols, got)
		}
		if got := FolderTrustAction(s.Lines(), cwd+"/other"); got != "stop" {
			t.Fatalf("cols %d: another folder = %q", cols, got)
		}
	}
	s := NewScreen(80, 40)
	s.Write([]byte("\x1b[2J\x1b[HAccess"))
	if got := FolderTrustAction(s.Lines(), cwd); got != "" {
		t.Fatalf("a dialog being drawn = %q", got)
	}
	s.Write([]byte("\x1b[2J\x1b[HWelcome to Claude Code"))
	if got := FolderTrustAction(s.Lines(), cwd); got != "stop" {
		t.Fatalf("another screen = %q", got)
	}
}

// The terminal answers the prompt with the down key, then Return, and reads back
// what the program printed after.
func TestNativeTerminalAnswersFolderTrust(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "trust.sh")
	body := "#!/bin/sh\nstty raw -echo\nprintf '" + strings.ReplaceAll(trustScreen(real, false), "'", "'\\''") + "'\n" +
		"k1=$(dd bs=3 count=1 2>/dev/null | od -An -c | tr -d ' ')\n" +
		"printf '" + strings.ReplaceAll(trustScreen(real, true), "'", "'\\''") + "'\n" +
		"k2=$(dd bs=1 count=1 2>/dev/null | od -An -c | tr -d ' ')\n" +
		"printf '\\033[2J\\033[Hkeys:%s:%s\\r\\n' \"$k1\" \"$k2\"\nsleep 5\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	term, err := StartNativeTerminal(NativeTerminalOptions{Path: "/bin/sh", Args: []string{script}, Dir: real,
		Env: []string{"PATH=/usr/bin:/bin", "TERM=xterm-256color"}, Cols: 80, Rows: 30, TrustFolder: real,
		OnExit: func() { close(exited) }})
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	deadline := time.Now().Add(10 * time.Second)
	cursor := 0
	var seen strings.Builder
	for time.Now().Before(deadline) && !strings.Contains(seen.String(), "keys:") {
		read, err := term.Read(context.Background(), "t", cursor, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := base64.StdEncoding.DecodeString(read.Data)
		seen.Write(data)
		cursor = read.Cursor
	}
	if !strings.Contains(seen.String(), `keys:033[B:\r`) {
		t.Fatalf("the program read %q", seen.String())
	}
	term.Close()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("OnExit did not run after Close")
	}
	if info := term.Info(); info.Exit == nil || !info.Closing {
		t.Fatalf("info after close = %+v", info)
	}
	if err := term.Write("x"); err == nil {
		t.Fatal("a closed terminal took input")
	}
}

func TestNativeTerminalReadsInBoundedPieces(t *testing.T) {
	dir := t.TempDir()
	term, err := StartNativeTerminal(NativeTerminalOptions{Path: "/bin/sh", Args: []string{"-c", "head -c 200000 /dev/zero | tr '\\0' 'x'; sleep 5"},
		Dir: dir, Env: []string{"PATH=/usr/bin:/bin"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	cursor, total := 0, 0
	deadline := time.Now().Add(10 * time.Second)
	for total < 200000 && time.Now().Before(deadline) {
		read, err := term.Read(context.Background(), "t", cursor, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if read.Start != cursor || read.Reset {
			t.Fatalf("read from %d started at %d (reset %v)", cursor, read.Start, read.Reset)
		}
		data, _ := base64.StdEncoding.DecodeString(read.Data)
		if len(data) > nativeReadMax {
			t.Fatalf("one read returned %d bytes", len(data))
		}
		total += strings.Count(string(data), "x")
		cursor = read.Cursor
	}
	if total < 200000 {
		t.Fatalf("read %d of 200000 bytes", total)
	}
	if read, _ := term.Read(context.Background(), "t", cursor+10, 0); !read.Reset {
		t.Fatal("a cursor past the end did not reset the reader")
	}
	if err := term.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	if info := term.Info(); info.Cols != 100 || info.Rows != 30 {
		t.Fatalf("size after resize = %+v", info)
	}
}

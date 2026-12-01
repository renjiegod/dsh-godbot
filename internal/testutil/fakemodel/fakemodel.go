// Package fakemodel runs the frozen e2e fixture model (test/e2e/model.mjs) for Go
// tests, so the Go model gateway and, later, the Go host are tested against the same
// Messages endpoint the JS release suite and its golden traces use.
//
// The fixture is JavaScript; Start skips the test when Node is not on PATH. CI's
// go-checks job installs Node before running the Go tests.
package fakemodel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Call is one request the fixture received. SessionID is what the fixture read from
// x-godbot-session-id, or from the legacy x-deepseek-harness-session-id.
type Call struct {
	ID        string          `json:"id"`
	SessionID *string         `json:"sessionId"`
	Body      json.RawMessage `json:"body"`
}

// Model is a running fixture.
type Model struct {
	// URL is the provider base URL, ending in /v1, as the e2e host configures it.
	URL string

	cmd   *exec.Cmd
	stdin io.WriteCloser

	mu     sync.Mutex
	calls  []Call
	notify chan struct{}
	acks   chan int
	seq    int
	done   chan struct{}
	err    error
}

// Root returns the module root (the directory holding go.mod).
func Root() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the working directory")
		}
		dir = parent
	}
}

// Start launches the fixture and stops it when the test ends.
func Start(t testing.TB) *Model {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH: the fixture model test/e2e/model.mjs needs Node 24")
	}
	root, err := Root()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "internal", "testutil", "fakemodel", "testdata", "serve.mjs")
	fixture := filepath.Join(root, "test", "e2e", "model.mjs")
	cmd := exec.Command(node, script, fixture)
	// The fixture needs nothing from the test's environment.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + os.TempDir()}
	cmd.Stderr = &testWriter{t: t}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	m := &Model{cmd: cmd, stdin: stdin, notify: make(chan struct{}, 1), acks: make(chan int, 16), done: make(chan struct{})}
	urls := make(chan string, 1)
	go m.read(stdout, urls)
	t.Cleanup(func() {
		stdin.Close()
		select {
		case <-m.done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-m.done
		}
		_ = cmd.Wait()
	})
	select {
	case m.URL = <-urls:
	case <-m.done:
		t.Fatalf("fixture model exited before it listened: %v", m.err)
	case <-time.After(15 * time.Second):
		t.Fatal("fixture model did not start within 15 s")
	}
	return m
}

func (m *Model) read(stdout io.Reader, urls chan<- string) {
	defer close(m.done)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for scanner.Scan() {
		var line struct {
			URL    string `json:"url"`
			Queued *int   `json:"queued"`
			Call   *Call  `json:"call"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			m.err = fmt.Errorf("fixture model wrote %q: %w", scanner.Text(), err)
			return
		}
		switch {
		case line.URL != "":
			urls <- line.URL
		case line.Queued != nil:
			m.acks <- *line.Queued
		case line.Call != nil:
			m.mu.Lock()
			m.calls = append(m.calls, *line.Call)
			m.mu.Unlock()
			select {
			case m.notify <- struct{}{}:
			default:
			}
		}
	}
	m.err = scanner.Err()
}

func (m *Model) queue(t testing.TB, entry map[string]any) {
	t.Helper()
	m.mu.Lock()
	m.seq++
	seq := m.seq
	m.mu.Unlock()
	entry["seq"] = seq
	line, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.stdin.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-m.acks:
		if got != seq {
			t.Fatalf("fixture model acknowledged %d, want %d", got, seq)
		}
	case <-m.done:
		t.Fatalf("fixture model exited: %v", m.err)
	case <-time.After(10 * time.Second):
		t.Fatal("fixture model did not queue the reply")
	}
}

// Reply queues the next answer: a string, or Messages blocks such as
// {"type":"tool_use","name":…,"input":{…}}.
func (m *Model) Reply(t testing.TB, reply any) {
	t.Helper()
	m.queue(t, map[string]any{"reply": reply})
}

// Fail queues an HTTP failure; retryAfter (seconds) is sent as Retry-After when set.
func (m *Model) Fail(t testing.TB, status int, message string, retryAfter int) {
	t.Helper()
	failure := map[string]any{"status": status, "message": message}
	if retryAfter > 0 {
		failure["retryAfter"] = retryAfter
	}
	m.queue(t, map[string]any{"failure": failure})
}

// Calls returns the requests received so far.
func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// WaitCalls waits until at least n requests have arrived.
func (m *Model) WaitCalls(t testing.TB, n int) []Call {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if calls := m.Calls(); len(calls) >= n {
			return calls
		}
		select {
		case <-m.notify:
		case <-m.done:
			t.Fatalf("fixture model exited: %v", m.err)
		case <-deadline:
			t.Fatalf("fixture model saw %d requests, want %d", len(m.Calls()), n)
		}
	}
}

type testWriter struct{ t testing.TB }

func (w *testWriter) Write(p []byte) (int, error) {
	w.t.Logf("fixture model: %s", p)
	return len(p), nil
}

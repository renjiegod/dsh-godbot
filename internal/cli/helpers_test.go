package cli

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake CLIs in test/external/fixtures are Node scripts; the Go drivers run them
// as real child processes.
func nodePath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH: the fake CLI fixtures need Node 24")
	}
	return path
}

func fixture(name string) string {
	path, err := filepath.Abs(filepath.Join("..", "..", "test", "external", "fixtures", name))
	if err != nil {
		panic(err)
	}
	return path
}

func definition(t *testing.T, route string) Definition {
	t.Helper()
	def, ok := Lookup(route, nil)
	if !ok {
		t.Fatalf("no definition for %s", route)
	}
	return def
}

// fakeLaunch runs a fixture with node in place of the definition's program.
func fakeLaunch(t *testing.T, name string, args ...string) Launch {
	return Launch{Command: nodePath(t), Args: append([]string{fixture(name)}, args...)}
}

// recorder keeps a Session's events and waits for them.
type recorder struct {
	mu     sync.Mutex
	events []Event
	notify chan struct{}
}

func newRecorder() *recorder { return &recorder{notify: make(chan struct{}, 1)} }

func (r *recorder) add(e Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *recorder) all(match func(Event) bool) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Event
	for _, e := range r.events {
		if match == nil || match(e) {
			out = append(out, e)
		}
	}
	return out
}

func (r *recorder) find(match func(Event) bool) (Event, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if match(e) {
			return e, true
		}
	}
	return Event{}, false
}

// count is how many events arrived so far.
func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// waitFrom waits for an event that arrived after the first from events.
func (r *recorder) waitFrom(t *testing.T, from int, what string, match func(Event) bool) Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r.mu.Lock()
		for _, e := range r.events[min(from, len(r.events)):] {
			if match(e) {
				r.mu.Unlock()
				return e
			}
		}
		r.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; events: %s", what, r.dump())
		}
		select {
		case <-r.notify:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (r *recorder) wait(t *testing.T, what string, match func(Event) bool) Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if e, ok := r.find(match); ok {
			return e
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; events: %s", what, r.dump())
		}
		select {
		case <-r.notify:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (r *recorder) dump() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []string
	for _, e := range r.events {
		raw, _ := json.Marshal(e)
		lines = append(lines, string(raw))
	}
	return strings.Join(lines, "\n")
}

func is(kind EventType, turn string) func(Event) bool {
	return func(e Event) bool { return e.Type == kind && (turn == "" || e.TurnID == turn) }
}

func textOf(events []Event) string {
	var out strings.Builder
	for _, e := range events {
		if e.Type == EventText {
			out.WriteString(e.Text)
		}
	}
	return out.String()
}

func turnText(r *recorder, turn string) string { return textOf(r.all(is(EventText, turn))) }

// open opens a Session on a fixture and closes it when the test ends.
func open(t *testing.T, route string, launch Launch, o OpenOptions) (*Session, *recorder) {
	t.Helper()
	if o.Cwd == "" {
		o.Cwd = t.TempDir()
	}
	r := newRecorder()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, definition(t, route), launch, o, r.add)
	if err != nil {
		t.Fatalf("open %s: %v", route, err)
	}
	t.Cleanup(func() { _ = s.ForceClose(context.Background()) })
	return s, r
}

func start(t *testing.T, s *Session, turn, text string) {
	t.Helper()
	if err := s.Start(context.Background(), turn, []Input{TextInput(text)}, ""); err != nil {
		t.Fatalf("start %s: %v", turn, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func jsonOf(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func mustEqual[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

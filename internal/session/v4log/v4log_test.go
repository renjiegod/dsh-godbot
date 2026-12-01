package v4log

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const header = `{"type":"session","version":4,"id":"session-00000000-0000-4000-8000-000000000001","createdAt":1,"cwd":"/w","delegationDepth":0}` + "\n"

func event(seq int, kind string) string {
	return `{"type":"` + kind + `","seq":` + itoa(seq) + `,"time":` + itoa(1000+seq) + `,"data":{"n":` + itoa(seq) + `}}` + "\n"
}

func itoa(n int) string { return strconv.Itoa(n) }

var encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderCRC(true))

// frames writes each part as its own Zstandard frame, the way dsh appends batches.
func frames(parts ...string) []byte {
	var out []byte
	for _, part := range parts {
		out = encoder.EncodeAll([]byte(part), out)
	}
	return out
}

func write(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCompleteLog(t *testing.T) {
	path := write(t, "session.v4.jsonl.zstd", frames(header, event(0, "turn/start")+event(1, "assistant/message"), event(2, "turn/end")))
	log, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if log.Header.ID != "session-00000000-0000-4000-8000-000000000001" || len(log.Events) != 3 || log.TornFrame || log.TornTail != 0 {
		t.Fatalf("%+v", log)
	}
	if string(log.Events[1].Raw) != strings.TrimSuffix(event(1, "assistant/message"), "\n") {
		t.Fatalf("raw line not kept: %s", log.Events[1].Raw)
	}
}

func TestTornFinalFrameKeepsItsCompleteLines(t *testing.T) {
	whole := frames(header, event(0, "turn/start"), event(1, "a")+event(2, "b")+event(3, "c"))
	starts, _ := FrameStarts(whole)
	// Cut inside the last frame, after its first block header.
	torn := whole[:starts[2]+(len(whole)-starts[2])/2]
	log, err := ReadFile(write(t, "session.v4.jsonl.zstd", torn))
	if err != nil {
		t.Fatal(err)
	}
	if !log.TornFrame {
		t.Fatal("torn frame not reported")
	}
	if len(log.Events) < 1 || log.Events[0].Type != "turn/start" {
		t.Fatalf("complete frames must survive: %d events", len(log.Events))
	}
}

func TestTornTailIsDropped(t *testing.T) {
	plain := header + event(0, "turn/start") + `{"type":"assistant/mess`
	log, err := ReadFile(write(t, "session.v4.jsonl", []byte(plain)))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Events) != 1 || log.TornTail != len(`{"type":"assistant/mess`) {
		t.Fatalf("events %d tail %d", len(log.Events), log.TornTail)
	}
}

func TestBadLineSuppressesTheRestUnlessATurnEnds(t *testing.T) {
	plain := header + event(0, "turn/start") + "{not json\n" + event(2, "assistant/message")
	log, err := ReadFile(write(t, "session.v4.jsonl", []byte(plain)))
	if err != nil {
		t.Fatal(err)
	}
	if len(log.Events) != 1 || log.Suppressed != 2 || log.FirstIssue == "" {
		t.Fatalf("events %d suppressed %d issue %q", len(log.Events), log.Suppressed, log.FirstIssue)
	}
	_, err = ReadFile(write(t, "session.v4.jsonl", []byte(plain+event(3, "turn/end"))))
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a turn/end after a bad line must be corrupt: %v", err)
	}
}

func TestRefusals(t *testing.T) {
	cases := map[string][]byte{
		"header frame with two lines": frames(header+event(0, "x"), event(1, "y")),
		"no header":                   frames(event(0, "x")),
		"bad magic":                   append(frames(header), []byte("XXXXjunk")...),
		"seq going back":              frames(header, event(2, "x")+event(1, "y")),
		"empty":                       {},
	}
	for name, data := range cases {
		if _, err := ReadFile(write(t, "session.v4.jsonl.zstd", data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	other := strings.Replace(header, `"version":4`, `"version":5`, 1)
	if _, err := ReadFile(write(t, "session.v4.jsonl.zstd", frames(other))); err == nil || errors.Is(err, ErrCorrupt) {
		t.Errorf("another format version is refused as unsupported, not corrupt: %v", err)
	}
}

func TestFind(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "session.v4.jsonl"), []byte(header), 0o600)
	os.WriteFile(filepath.Join(dir, "session.v4.jsonl.zstd"), frames(header), 0o600)
	path, err := Find(dir)
	if err != nil || !bytes.HasSuffix([]byte(path), []byte(".zstd")) {
		t.Fatalf("%s %v", path, err)
	}
}

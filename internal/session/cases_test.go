package session_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/semspec"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/session", map[string]func(*testing.T){
		"SEM-LOG-001":  testSeqs,
		"SEM-LOG-002":  testSurfaceMarkers,
		"SEM-LOG-003":  testReplaceValidation,
		"SEM-LOG-004":  testModelView,
		"SEM-LOG-005":  testTranscript,
		"SEM-LOG-006":  testUnknownTypes,
		"SEM-LOG-007":  testRepairOnOpen,
		"SEM-LOG-008":  testSameReadings,
		"SEM-TURN-018": testTurnNumbers,
	})
}

// --- fixtures -------------------------------------------------------------

type clock struct{ ms atomic.Int64 }

func (c *clock) now() time.Time { return time.UnixMilli(c.ms.Load()) }

func newHome(t *testing.T) (*store.Home, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	home, err := store.OpenHome(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return home, root
}

func newStore(t *testing.T, home *store.Home, c *clock) *session.DB {
	t.Helper()
	if c == nil {
		c = &clock{}
		c.ms.Store(1_700_000_000_000)
	}
	return session.NewStore(home, session.WithClock(c.now))
}

func create(t *testing.T, db *session.DB, id string) {
	t.Helper()
	if err := db.Create(t.Context(), session.Header{ID: id, CreatedAt: 1_700_000_000_000, Cwd: "/work"}); err != nil {
		t.Fatal(err)
	}
}

// importLog stores a dsh v4 log the way the import does: verbatim lines, origin
// 'import', its source recorded.
func importLog(t *testing.T, home *store.Home, header string, lines []string) string {
	t.Helper()
	var h struct {
		ID        string `json:"id"`
		CreatedAt int64  `json:"createdAt"`
		Cwd       string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(header), &h); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(header + "\n" + strings.Join(lines, "\n") + "\n"))
	tx, err := home.Main.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var last any
	for _, line := range lines {
		var e struct {
			Type string `json:"type"`
			Seq  int64  `json:"seq"`
			Time int64  `json:"time"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		if _, err := tx.Exec("INSERT INTO session_events(session_id, seq, type, time, line) VALUES (?, ?, ?, ?, ?)", h.ID, e.Seq, e.Type, e.Time, line); err != nil {
			t.Fatal(err)
		}
		last = e.Seq
	}
	if _, err := tx.Exec(`INSERT INTO sessions(id, header, created_at, cwd, event_count, last_seq, origin, source_path, source_sha256, source_events, source_last_seq, reason)
		VALUES (?, ?, ?, ?, ?, ?, 'import', ?, ?, ?, ?, 'ref')`, h.ID, header, h.CreatedAt, h.Cwd, len(lines), last,
		"sessions/"+h.ID+"/session.v4.jsonl", hex.EncodeToString(sum[:]), len(lines), last); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return h.ID
}

func fixtureLines(t *testing.T) (string, []string) {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", "imported.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines[0], lines[1:]
}

// Payload builders in dsh's shapes.
func text(s string) []llm.Block { return []llm.Block{llm.Text(s)} }

func userMessage(id, s string) session.Draft {
	return session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: llm.Message{
		ID: id, Role: llm.RoleUser, Content: text(s), Source: json.RawMessage(`{"kind":"user"}`)}}
}

func checkpoint(id, s string, op *session.SurfaceOp, sources ...int64) session.Draft {
	return session.Draft{Type: session.TypeUserMessage, SurfaceOp: op, SourceEventSeqs: sources, Data: llm.Message{
		ID: id, Role: llm.RoleUser, Content: text(s), Source: json.RawMessage(`{"kind":"compact-checkpoint"}`)}}
}

type stepMessage struct {
	Turn    int64       `json:"turn"`
	Step    int64       `json:"step"`
	Message llm.Message `json:"message"`
}

func assistant(turn, step int64, id string, content ...llm.Block) session.Draft {
	if content == nil {
		content = []llm.Block{}
	}
	return session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: stepMessage{turn, step,
		llm.Message{ID: id, Role: llm.RoleAssistant, Content: content, Source: json.RawMessage(`{"kind":"model","provider":"p","model":"m"}`)}}}
}

func systemMessage(turn, step int64, id, s string, op *session.SurfaceOp, sources ...int64) session.Draft {
	return session.Draft{Type: session.TypeSystemMessage, SurfaceOp: op, SourceEventSeqs: sources, Data: stepMessage{turn, step,
		llm.Message{ID: id, Role: llm.RoleSystem, Content: text(s), Source: json.RawMessage(`{"kind":"system-prompt"}`)}}}
}

func toolResult(turn, step int64, id, call, s string, op *session.SurfaceOp, sources ...int64) session.Draft {
	return session.Draft{Type: session.TypeToolResult, SurfaceOp: op, SourceEventSeqs: sources, Data: stepMessage{turn, step,
		llm.Message{ID: id, Role: llm.RoleTool, Content: text(s), ToolCallID: call,
			Source: json.RawMessage(`{"kind":"tool","callId":"` + call + `"}`)}}}
}

func toolCall(turn, step int64, call string) session.Draft {
	return session.Draft{Type: session.TypeToolCall, Data: map[string]any{"turn": turn, "step": step, "callId": call, "name": "read", "arguments": "{}"}}
}

func boundary(typ string, turn int64, step ...int64) session.Draft {
	data := map[string]any{"turn": turn}
	if len(step) > 0 {
		data["step"] = step[0]
	}
	if typ == session.TypeTurnEnd {
		data["reason"] = map[string]string{"kind": "completed"}
	}
	return session.Draft{Type: typ, Data: data}
}

func mustAppend(t *testing.T, db *session.DB, id string, drafts ...session.Draft) []session.Event {
	t.Helper()
	events, err := db.Append(t.Context(), id, drafts...)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func mustRead(t *testing.T, db *session.DB, id string) []session.Event {
	t.Helper()
	log, err := db.Read(t.Context(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func seqsOf(events []session.Event) []int64 {
	out := make([]int64, len(events))
	for i, e := range events {
		out[i] = e.Seq
	}
	return out
}

func contiguous(t *testing.T, log []session.Event) {
	t.Helper()
	for i, e := range log {
		if e.Seq != int64(i) {
			t.Fatalf("event %d has seq %d: %v", i, e.Seq, seqsOf(log))
		}
	}
}

// --- SEM-LOG-001 ----------------------------------------------------------

func testSeqs(t *testing.T) {
	home, _ := newHome(t)
	c := &clock{}
	c.ms.Store(1_700_000_000_123)
	db := newStore(t, home, c)
	create(t, db, "new")
	first := mustAppend(t, db, "new", boundary(session.TypeTurnStart, 1))
	c.ms.Store(1_700_000_000_456)
	batch := mustAppend(t, db, "new", userMessage("u1", "hi"), boundary(session.TypeStepStart, 1, 1))
	if first[0].Seq != 0 || first[0].Time != 1_700_000_000_123 || batch[0].Seq != 1 || batch[1].Seq != 2 || batch[1].Time != 1_700_000_000_456 {
		t.Fatalf("seqs and times: %v %v", first, batch)
	}

	// A failed batch writes nothing and takes no seq.
	_, err := db.Append(t.Context(), "new", assistant(1, 1, "a1", llm.Text("ok")), session.Draft{Type: session.TypeUserMessage, Data: llm.Message{Role: llm.RoleUser, Content: text("no marker")}})
	if !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("invalid batch: %v", err)
	}
	next := mustAppend(t, db, "new", assistant(1, 1, "a1", llm.Text("ok")))
	if next[0].Seq != 3 || len(mustRead(t, db, "new")) != 4 {
		t.Fatalf("a failed append took a seq: %v", next)
	}
	var count, last int64
	home.Main.QueryRow("SELECT event_count, last_seq FROM sessions WHERE id = 'new'").Scan(&count, &last)
	if count != 4 || last != 3 {
		t.Fatalf("session row: %d events, last %d", count, last)
	}

	// An imported session continues at n+1.
	header, lines := fixtureLines(t)
	id := importLog(t, home, header, lines)
	n := int64(len(lines) - 1)
	more := mustAppend(t, db, id, boundary(session.TypeTurnStart, 3))
	if more[0].Seq != n+1 {
		t.Fatalf("imported session continued at %d, want %d", more[0].Seq, n+1)
	}

	// Concurrent appends, through two stores as two writers, stay contiguous.
	other := newStore(t, home, nil)
	create(t, db, "busy")
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := range 8 {
		writer := db
		if w%2 == 1 {
			writer = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				draft := session.Draft{Type: "plugin:test/tick", Ignorable: true, Data: map[string]int{"writer": w, "i": i}}
				if _, err := writer.Append(context.Background(), "busy", draft, draft); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	log := mustRead(t, db, "busy")
	if len(log) != 160 {
		t.Fatalf("%d events, want 160", len(log))
	}
	contiguous(t, log)
	// Each batch of two landed together.
	for i := 0; i < len(log); i += 2 {
		if !bytes.Equal(log[i].Data, log[i+1].Data) {
			t.Fatalf("batch split at seq %d", i)
		}
	}
	if _, err := db.Append(t.Context(), "missing", boundary(session.TypeTurnStart, 1)); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("append to a missing session: %v", err)
	}
	if err := db.Create(t.Context(), session.Header{ID: "new"}); !errors.Is(err, session.ErrExists) {
		t.Fatalf("second create: %v", err)
	}
}

// --- SEM-LOG-002 ----------------------------------------------------------

func testSurfaceMarkers(t *testing.T) {
	home, _ := newHome(t)
	db := newStore(t, home, nil)
	create(t, db, "s")
	mustAppend(t, db, "s", boundary(session.TypeTurnStart, 1), userMessage("u1", "hi"))
	refused := map[string]session.Draft{
		"user/message without surfaceOp": {Type: session.TypeUserMessage, Data: llm.Message{ID: "u", Role: llm.RoleUser, Content: text("x")}},
		"turn/start with append":         {Type: session.TypeTurnStart, Data: map[string]int{"turn": 2}, SurfaceOp: session.Append},
		"tool/call with sources":         {Type: session.TypeToolCall, Data: map[string]any{"turn": 1, "step": 1, "callId": "c", "name": "n", "arguments": "{}"}, SourceEventSeqs: []int64{1}},
		"step/start with a replace":      {Type: session.TypeStepStart, Data: map[string]int{"turn": 1, "step": 1}, SurfaceOp: session.Replace(1, 1), SourceEventSeqs: []int64{1}},
	}
	for _, typ := range []string{session.TypeSystemMessage, session.TypeDeveloperMessage, session.TypeAssistantMessage, session.TypeToolResult} {
		draft := map[string]session.Draft{
			session.TypeSystemMessage:    systemMessage(1, 1, "s1", "sys", nil),
			session.TypeDeveloperMessage: {Type: session.TypeDeveloperMessage, Data: stepMessage{1, 1, llm.Message{ID: "d", Role: llm.RoleDeveloper, Content: []llm.Block{}}}},
			session.TypeAssistantMessage: assistant(1, 1, "a"),
			session.TypeToolResult:       toolResult(1, 1, "t", "c", "out", nil),
		}[typ]
		draft.SurfaceOp = nil
		refused[typ+" without surfaceOp"] = draft
	}
	for name, draft := range refused {
		if _, err := db.Append(t.Context(), "s", draft); !errors.Is(err, session.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
		if err := session.Validate(mustRead(t, db, "s"), draft); !errors.Is(err, session.ErrInvalid) {
			t.Errorf("Validate %s: %v", name, err)
		}
	}
	// Each of the five message types appends with its marker.
	mustAppend(t, db, "s", boundary(session.TypeStepStart, 1, 1), systemMessage(1, 1, "s1", "sys", session.Append),
		session.Draft{Type: session.TypeDeveloperMessage, SurfaceOp: session.Append, Data: stepMessage{1, 1, llm.Message{ID: "d", Role: llm.RoleDeveloper, Content: []llm.Block{{Type: llm.BlockToolRemoval, ToolName: "old"}}}}},
		assistant(1, 1, "a", llm.ToolCall("c", "read", "{}")), toolCall(1, 1, "c"), toolResult(1, 1, "t", "c", "out", session.Append, 6))
	// An unknown type marked ignorable is kept exactly as written, any marker included.
	odd := session.Draft{Type: "plugin:newer/record", Ignorable: true, Data: json.RawMessage(`{"x":[1,2]}`),
		SurfaceOp: session.Replace(40, 99), SourceEventSeqs: []int64{0, 1, 2}}
	stored := mustAppend(t, db, "s", odd)[0]
	want := `{"type":"plugin:newer/record","seq":8,"time":1700000000000,"data":{"x":[1,2]},"ignorable":true,"sourceEventSeqs":[[0,2]],"surfaceOp":{"op":"replace","startSeq":40,"endSeq":99}}`
	var line string
	home.Main.QueryRow("SELECT line FROM session_events WHERE session_id = 's' AND seq = 8").Scan(&line)
	if line != want || string(stored.Raw) != want {
		t.Fatalf("ignorable record\n got %s\nwant %s", line, want)
	}
	back := mustRead(t, db, "s")[8]
	if string(back.Raw) != want || back.SurfaceOp == nil || *back.SurfaceOp != *odd.SurfaceOp {
		t.Fatalf("read back %+v", back)
	}
}

// --- SEM-LOG-003 ----------------------------------------------------------

func testReplaceValidation(t *testing.T) {
	home, _ := newHome(t)
	db := newStore(t, home, nil)
	create(t, db, "s")
	// seq: 0 turn/start, 1 user, 2 step/start, 3 system, 4 assistant(call), 5 tool/call, 6 tool/result, 7 assistant, 8 user
	mustAppend(t, db, "s", boundary(session.TypeTurnStart, 1), userMessage("u1", "one"), boundary(session.TypeStepStart, 1, 1),
		systemMessage(1, 1, "s1", "sys", session.Append), assistant(1, 1, "a1", llm.ToolCall("c", "read", "{}")), toolCall(1, 1, "c"),
		toolResult(1, 1, "t1", "c", "out", session.Append, 5), assistant(1, 1, "a2", llm.Text("done")), userMessage("u2", "two"))
	refused := map[string]session.Draft{
		"start not on the surface":       checkpoint("c", "x", session.Replace(2, 7), 2, 7),
		"end at the event itself":        checkpoint("c", "x", session.Replace(1, 9), 1, 3, 4, 6, 7, 8),
		"end after the event":            checkpoint("c", "x", session.Replace(1, 12), 1),
		"start after end":                checkpoint("c", "x", session.Replace(7, 4), 4, 6, 7),
		"sources empty":                  checkpoint("c", "x", session.Replace(1, 4)),
		"sources present but empty":      {Type: session.TypeUserMessage, SurfaceOp: session.Replace(1, 1), SourceEventSeqs: []int64{}, Data: llm.Message{ID: "c", Role: llm.RoleUser, Content: text("x")}},
		"sources duplicated":             checkpoint("c", "x", session.Replace(1, 1), 1, 1),
		"sources cite the event itself":  checkpoint("c", "x", session.Replace(1, 1), 1, 9),
		"sources cite a later event":     checkpoint("c", "x", session.Replace(1, 1), 1, 10),
		"sources miss a shadowed node":   checkpoint("c", "x", session.Replace(1, 7), 1, 3, 4, 7),
		"assistant cites sources":        {Type: session.TypeAssistantMessage, SurfaceOp: session.Append, SourceEventSeqs: []int64{1}, Data: stepMessage{1, 1, llm.Message{ID: "a", Role: llm.RoleAssistant, Content: text("x")}}},
		"assistant replace with sources": {Type: session.TypeAssistantMessage, SurfaceOp: session.Replace(7, 7), SourceEventSeqs: []int64{7}, Data: stepMessage{1, 1, llm.Message{ID: "a", Role: llm.RoleAssistant, Content: text("x")}}},
		"tool result over two nodes":     toolResult(1, 1, "t2", "c", "short", session.Replace(6, 7), 6, 7),
		"tool result changing more":      toolResult(1, 2, "t1", "c", "short", session.Replace(6, 6), 6),
	}
	for name, draft := range refused {
		if _, err := db.Append(t.Context(), "s", draft); !errors.Is(err, session.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := len(mustRead(t, db, "s")); n != 9 {
		t.Fatalf("a refused replacement was written: %d events", n)
	}
	// Legal replacements: a tool result rewrite, then a checkpoint over a range.
	mustAppend(t, db, "s", toolResult(1, 1, "t1", "c", "short", session.Replace(6, 6), 6))
	mustAppend(t, db, "s", checkpoint("cp", "summary", session.Replace(1, 7), 1, 3, 4, 7, 9))
	// What a replacement shadowed is off the surface: it cannot start another one.
	if _, err := db.Append(t.Context(), "s", checkpoint("c2", "x", session.Replace(1, 8), 1, 8, 10)); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("start already replaced: %v", err)
	}
	view, err := session.ModelView(mustRead(t, db, "s"))
	if err != nil || len(view) != 2 || view[0].ID != "cp" || view[1].ID != "u2" {
		t.Fatalf("view after replacements: %+v %v", view, err)
	}
	// A line with an extra key in its replace marker cannot be read.
	header := `{"type":"session","version":4,"id":"bad","createdAt":1,"cwd":"/","isSeeded":false,"delegationDepth":0}`
	importLog(t, home, header, []string{
		`{"type":"user/message","seq":0,"time":1,"data":{"content":[],"role":"user"},"surfaceOp":"append"}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"content":[],"role":"user"},"sourceEventSeqs":[0],"surfaceOp":{"op":"replace","startSeq":0,"endSeq":0,"by":"x"}}`,
	})
	if _, err := db.Read(t.Context(), "bad", 0); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("extra key: %v", err)
	}
	// The system prompt at surface node 0 is rewritten only by one system/message.
	create(t, db, "head")
	mustAppend(t, db, "head", boundary(session.TypeTurnStart, 1), boundary(session.TypeStepStart, 1, 1),
		systemMessage(1, 1, "s1", "sys", session.Append), userMessage("u1", "one"))
	if _, err := db.Append(t.Context(), "head", checkpoint("c", "x", session.Replace(2, 3), 2, 3)); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("head over a range: %v", err)
	}
	mustAppend(t, db, "head", systemMessage(1, 1, "s2", "sys 2", session.Replace(2, 2), 2))
}

// --- SEM-LOG-004 ----------------------------------------------------------

// twoRounds writes: two rounds of conversation, a failed attempt, an empty
// assistant message and a compaction checkpoint over the first round.
func twoRounds(t *testing.T, db *session.DB, id string) []session.Event {
	create(t, db, id)
	return mustAppend(t, db, id,
		boundary(session.TypeTurnStart, 1),                     // 0
		userMessage("u1", "first question"),                    // 1
		boundary(session.TypeStepStart, 1, 1),                  // 2
		systemMessage(1, 1, "sys", "be brief", session.Append), // 3
		session.Draft{Type: session.TypeAssistantAttempt, Data: map[string]any{"turn": 1, "step": 1, "stream": []any{}}}, // 4
		assistant(1, 1, "a1", llm.Text("first answer")),                                                                  // 5
		boundary(session.TypeStepEnd, 1, 1),                                                                              // 6
		boundary(session.TypeTurnEnd, 1),                                                                                 // 7
		boundary(session.TypeTurnStart, 2),                                                                               // 8
		userMessage("u2", "second question"),                                                                             // 9
		boundary(session.TypeStepStart, 2, 1),                                                                            // 10
		assistant(2, 1, "a2"),                                                                                            // 11: empty, a max-tokens step
		boundary(session.TypeStepEnd, 2, 1),                                                                              // 12
		boundary(session.TypeStepStart, 2, 2),                                                                            // 13
		assistant(2, 2, "a3", llm.Text("second answer")),                                                                 // 14
		boundary(session.TypeStepEnd, 2, 2),                                                                              // 15
		checkpoint("cp", "checkpoint: first round", session.Replace(1, 5), 1, 3, 5),                                      // 16
		boundary(session.TypeTurnEnd, 2),                                                                                 // 17
	)
}

func ids(messages []llm.Message) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = string(m.Role) + ":" + m.ID
	}
	return out
}

func testModelView(t *testing.T) {
	home, _ := newHome(t)
	db := newStore(t, home, nil)
	twoRounds(t, db, "s")
	log := mustRead(t, db, "s")
	view, err := session.ModelView(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ids(view), " "); got != "user:cp user:u2 assistant:a3" {
		t.Fatalf("model view %s", got)
	}
	if view[0].Content[0].Text != "checkpoint: first round" || string(view[0].Source) != `{"kind":"compact-checkpoint"}` {
		t.Fatalf("checkpoint message %+v", view[0])
	}
	// The replaced events are still in the log.
	if len(log) != 18 || log[1].Type != session.TypeUserMessage || log[5].Type != session.TypeAssistantMessage {
		t.Fatalf("log changed: %v", seqsOf(log))
	}
	// Before the checkpoint the view is the plain conversation; tool results are
	// data.message, user messages their data.
	before, err := session.ModelView(log[:16])
	if err != nil || strings.Join(ids(before), " ") != "user:u1 system:sys assistant:a1 user:u2 assistant:a3" {
		t.Fatalf("view before the checkpoint: %v %v", ids(before), err)
	}
	// image/offload rewrites a message's images in the view, not the log.
	create(t, db, "img")
	image := llm.Block{Type: llm.BlockImage, Attachment: json.RawMessage(`{"attachmentId":"sha256:` + strings.Repeat("a", 64) + `","mediaType":"image/png","width":1,"height":1,"bytes":1}`)}
	mustAppend(t, db, "img", session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append,
		Data: llm.Message{ID: "u", Role: llm.RoleUser, Content: []llm.Block{llm.Text("look"), image, image}}})
	offload := session.Draft{Type: session.TypeImageOffload, Data: map[string]any{"targets": []any{map[string]any{"seq": 0, "imageIndexes": []int{1}}}}}
	mustAppend(t, db, "img", offload)
	imageLog := mustRead(t, db, "img")
	view, err = session.ModelView(imageLog)
	if err != nil || len(view) != 1 || view[0].Content[1].Offloaded || !view[0].Content[2].Offloaded {
		t.Fatalf("offload view %+v %v", view, err)
	}
	if _, err := db.Append(t.Context(), "img", offload); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("offloading twice: %v", err)
	}
	for _, events := range [][]session.Event{log, imageLog} {
		var incremental session.Projection
		for i, event := range events {
			if err := incremental.Extend([]session.Event{event}); err != nil {
				t.Fatal(err)
			}
			want, err := session.ModelView(events[:i+1])
			if err != nil {
				t.Fatal(err)
			}
			got, err := incremental.ModelView()
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("incremental model view at seq %d differs from replay: %v", event.Seq, err)
			}
			surface, err := incremental.Surface()
			wantSurface, replayErr := session.Surface(events[:i+1])
			if err != nil || replayErr != nil || !reflect.DeepEqual(surface, wantSurface) {
				t.Fatalf("incremental surface at seq %d differs from replay: %v, %v", event.Seq, err, replayErr)
			}
		}
	}
}

// --- SEM-LOG-005 ----------------------------------------------------------

func call(t *testing.T, s *team.Service, endpoint string, payload any) any {
	t.Helper()
	body, _ := json.Marshal(payload)
	reply := s.Call(t.Context(), team.BrowserOwner, team.Request{Endpoint: endpoint, Payload: body})
	if !reply.OK || reply.Value == nil {
		t.Fatalf("%s %s: %+v", endpoint, body, reply.Error)
	}
	var value any
	json.Unmarshal(must(json.Marshal(*reply.Value)), &value)
	return value
}

func testTranscript(t *testing.T) {
	home, root := newHome(t)
	db := newStore(t, home, nil)
	twoRounds(t, db, "s")
	log := mustRead(t, db, "s")
	seen, err := session.Transcript(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range seen {
		if e.Seq == 16 {
			t.Fatal("the checkpoint copy is in the transcript")
		}
	}
	if len(seen) != len(log)-1 {
		t.Fatalf("transcript has %d of %d events", len(seen), len(log))
	}
	// The Web reader shows what the user saw, not the checkpoint.
	if _, err := home.Main.Exec(`INSERT INTO entities(kind, id, position, data) VALUES ('bots', 'bot', 0, '{"id":"bot","name":"Bot","sessionId":"s"}')`); err != nil {
		t.Fatal(err)
	}
	service := team.NewService(team.NewRepository(home, root), team.Config{})
	page, _ := json.Marshal(call(t, service, "chat", map[string]any{"botId": "bot"}))
	for _, want := range []string{"first question", "first answer", "second question", "second answer"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("chat lacks %q", want)
		}
	}
	if strings.Contains(string(page), "checkpoint: first round") {
		t.Error("chat shows the checkpoint copy")
	}
}

// --- SEM-LOG-006 ----------------------------------------------------------

func testUnknownTypes(t *testing.T) {
	home, _ := newHome(t)
	db := newStore(t, home, nil)
	header := `{"type":"session","version":4,"id":"%s","createdAt":1,"cwd":"/","isSeeded":false,"delegationDepth":0}`
	user := `{"type":"user/message","seq":0,"time":1,"data":{"content":[{"type":"text","text":"hi"}],"source":{"kind":"user"},"role":"user","id":"u"},"surfaceOp":"append"}`
	ignorable := `{"type":"newer/thing","seq":1,"time":2,"data":{"whatever":true},"ignorable":true,"surfaceOp":"append"}`
	importLog(t, home, fmt.Sprintf(header, "kept"), []string{user, ignorable})
	log := mustRead(t, db, "kept")
	if string(log[1].Raw) != ignorable {
		t.Fatalf("ignorable event changed: %s", log[1].Raw)
	}
	view, err := session.ModelView(log)
	if err != nil || len(view) != 1 {
		t.Fatalf("model view with an ignorable event: %v %v", view, err)
	}
	seen, err := session.Transcript(log)
	if err != nil || len(seen) != 1 {
		t.Fatalf("transcript with an ignorable event: %v %v", seen, err)
	}
	mustAppend(t, db, "kept", userMessage("u2", "more"))

	strict := strings.Replace(ignorable, `,"ignorable":true`, "", 1)
	importLog(t, home, fmt.Sprintf(header, "newer"), []string{user, strict})
	log = mustRead(t, db, "newer")
	if _, err := session.ModelView(log); !errors.Is(err, session.ErrUninterpretable) {
		t.Fatalf("model view: %v", err)
	}
	if _, err := session.Transcript(log); !errors.Is(err, session.ErrUninterpretable) {
		t.Fatalf("transcript: %v", err)
	}
	if _, err := db.Append(t.Context(), "newer", userMessage("u2", "more")); !errors.Is(err, session.ErrUninterpretable) {
		t.Fatalf("append after an unknown event: %v", err)
	}
	// Go writes no unregistered type without the marker.
	create(t, db, "go")
	if _, err := db.Append(t.Context(), "go", session.Draft{Type: "godbot/new", Data: map[string]int{}}); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("unregistered type: %v", err)
	}
	mustAppend(t, db, "go", session.Draft{Type: "godbot/new", Ignorable: true, Data: map[string]int{}})
}

// --- SEM-LOG-007 ----------------------------------------------------------

// crashed writes a completed turn 1 and a turn 2 cut off mid-step: one tool call
// recorded as started, another only requested.
func crashed(t *testing.T, db *session.DB, id string) {
	mustAppend(t, db, id,
		boundary(session.TypeTurnStart, 1), userMessage("u1", "one"), boundary(session.TypeStepStart, 1, 1),
		assistant(1, 1, "a1", llm.Text("done")), boundary(session.TypeStepEnd, 1, 1), boundary(session.TypeTurnEnd, 1), // 0-5
		boundary(session.TypeTurnStart, 2), userMessage("u2", "two"), boundary(session.TypeStepStart, 2, 1), // 6-8
		assistant(2, 1, "a2", llm.ToolCall("call-a", "read", "{}"), llm.ToolCall("call-b", "write", "{}")), // 9
		toolCall(2, 1, "call-a"), // 10
	)
}

func testRepairOnOpen(t *testing.T) {
	home, _ := newHome(t)
	c := &clock{}
	c.ms.Store(1_700_000_000_000)
	db := newStore(t, home, c)
	create(t, db, "s")
	crashed(t, db, "s")

	c.ms.Store(1_800_000_000_000)
	restarted := newStore(t, home, c)
	closers, err := restarted.Open(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(closers))
	for i, e := range closers {
		got[i] = string(e.Raw)
	}
	unknown := `{"type":"tool/result","seq":11,"time":1700000000000,"data":{"turn":2,"step":1,"message":{"id":"interrupted-tool-result-call-a-11","role":"tool","toolCallId":"call-a","isError":true,"source":{"kind":"tool","callId":"call-a"},"content":[{"type":"text","text":"The tool call was interrupted after it was recorded, but no result was durably recorded. Its outcome is unknown. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."}]},"error":{"name":"ToolOutcomeUnknownError","code":"TOOL_OUTCOME_UNKNOWN"}},"sourceEventSeqs":[10],"surfaceOp":"append"}`
	notStarted := `{"type":"tool/result","seq":12,"time":1700000000000,"data":{"turn":2,"step":1,"message":{"id":"interrupted-tool-result-call-b-12","role":"tool","toolCallId":"call-b","isError":true,"source":{"kind":"tool","callId":"call-b"},"content":[{"type":"text","text":"The tool call was interrupted before the Harness recorded it as started. Retry it if it is still needed."}]},"error":{"name":"ToolNotStartedError","code":"TOOL_NOT_STARTED"}},"surfaceOp":"append"}`
	want := []string{unknown, notStarted,
		`{"type":"step/end","seq":13,"time":1700000000000,"data":{"turn":2,"step":1}}`,
		`{"type":"turn/end","seq":14,"time":1700000000000,"data":{"turn":2,"reason":{"kind":"interrupted"}}}`}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("closers\n got %s\nwant %s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Repair computes the same drafts from the log as it was.
	log := mustRead(t, restarted, "s")
	drafts, err := session.Repair(log[:11])
	if err != nil || len(drafts) != 4 || drafts[0].SourceEventSeqs[0] != 10 || drafts[1].SourceEventSeqs != nil {
		t.Fatalf("Repair: %+v %v", drafts, err)
	}
	// The tool results answer the calls in order, so the model view is valid.
	view, err := session.ModelView(log)
	if err != nil || strings.Join(ids(view), " ") != "user:u1 assistant:a1 user:u2 assistant:a2 tool:interrupted-tool-result-call-a-11 tool:interrupted-tool-result-call-b-12" {
		t.Fatalf("view after repair: %v %v", ids(view), err)
	}
	// A balanced log needs nothing; opening again appends nothing.
	if again, err := restarted.Open(t.Context(), "s"); err != nil || len(again) != 0 {
		t.Fatalf("second open: %v %v", again, err)
	}
	if more, err := session.Repair(log); err != nil || more != nil {
		t.Fatalf("Repair of a balanced log: %v %v", more, err)
	}
	create(t, db, "empty")
	if none, err := db.Open(t.Context(), "empty"); err != nil || len(none) != 0 {
		t.Fatalf("open an empty session: %v %v", none, err)
	}
	// An imported session cut off inside a turn is repaired the same way, with
	// the step closed only when it is open.
	header := `{"type":"session","version":4,"id":"js","createdAt":1,"cwd":"/","isSeeded":false,"delegationDepth":0}`
	importLog(t, home, header, []string{
		`{"type":"turn/start","seq":0,"time":5,"data":{"turn":7}}`,
		`{"type":"user/message","seq":1,"time":6,"data":{"content":[{"type":"text","text":"hi"}],"source":{"kind":"user"},"role":"user","id":"u"},"surfaceOp":"append"}`,
	})
	closers, err = restarted.Open(t.Context(), "js")
	if err != nil || len(closers) != 1 || string(closers[0].Raw) != `{"type":"turn/end","seq":2,"time":6,"data":{"turn":7,"reason":{"kind":"interrupted"}}}` {
		t.Fatalf("imported repair: %v %v", closers, err)
	}
}

// --- SEM-LOG-008 ----------------------------------------------------------

// The fixture is a dsh v4 log written the way dsh writes one (tool call and
// result, system prompt rewrite, a checkpoint whose sources use seq ranges, a
// failed attempt, an empty max-tokens message, an unknown ignorable record).
// Appending the same events through the Go store, stamped with the same times,
// must store the same bytes, and the readers must answer the same.
func testSameReadings(t *testing.T) {
	home, root := newHome(t)
	header, lines := fixtureLines(t)
	split := 13 // two parts per Bot: an older segment and the current part
	importLog(t, home, strings.Replace(header, "fixture-imported", "imp-old", 1), lines[:split])
	rebased := make([]string, 0, len(lines)-split)
	for _, line := range lines[split:] {
		var e session.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		e.Seq -= int64(split)
		e.Raw = nil
		for i := range e.SourceEventSeqs {
			e.SourceEventSeqs[i] -= int64(split)
		}
		if e.SurfaceOp != nil && e.SurfaceOp.Replace {
			e.SurfaceOp.StartSeq -= int64(split)
			e.SurfaceOp.EndSeq -= int64(split)
		}
		raw, _ := json.Marshal(e)
		rebased = append(rebased, string(raw))
	}
	// The second part's replacements reach back before it: keep only the part that
	// stands alone (from turn 2 on, without its replacements).
	var current []string
	for _, line := range rebased {
		if !strings.Contains(line, `"op":"replace"`) {
			current = append(current, line)
		}
	}
	for i, line := range current {
		var e session.Event
		json.Unmarshal([]byte(line), &e)
		e.Seq = int64(i)
		raw, _ := json.Marshal(e)
		current[i] = string(raw)
	}
	importLog(t, home, strings.Replace(header, "fixture-imported", "imp-now", 1), current)
	importLog(t, home, strings.Replace(header, "fixture-imported", "imp-whole", 1), lines)

	c := &clock{}
	db := newStore(t, home, c)
	copyLog := func(from, to string) {
		create(t, db, to)
		for _, e := range mustRead(t, db, from) {
			c.ms.Store(e.Time)
			mustAppend(t, db, to, session.Draft{Type: e.Type, Data: e.Data, SurfaceOp: e.SurfaceOp, SourceEventSeqs: e.SourceEventSeqs, Ignorable: e.Ignorable})
		}
	}
	copyLog("imp-old", "go-old")
	copyLog("imp-now", "go-now")
	copyLog("imp-whole", "go-whole")

	// Stored lines are byte for byte the imported ones.
	for _, pair := range [][2]string{{"imp-old", "go-old"}, {"imp-now", "go-now"}, {"imp-whole", "go-whole"}} {
		a, b := mustRead(t, db, pair[0]), mustRead(t, db, pair[1])
		if len(a) != len(b) {
			t.Fatalf("%s has %d events, %s %d", pair[0], len(a), pair[1], len(b))
		}
		for i := range a {
			if string(a[i].Raw) != string(b[i].Raw) {
				t.Fatalf("%s line %d\n imported %s\n       go %s", pair[1], i, a[i].Raw, b[i].Raw)
			}
		}
		va, errA := session.ModelView(a)
		vb, errB := session.ModelView(b)
		ja, _ := json.Marshal(va)
		jb, _ := json.Marshal(vb)
		if errA != nil || errB != nil || string(ja) != string(jb) {
			t.Fatalf("model views differ: %v %v", errA, errB)
		}
	}
	var lineA, lineB string
	home.Main.QueryRow("SELECT line FROM session_events WHERE session_id = 'imp-whole' AND seq = 18").Scan(&lineA)
	home.Main.QueryRow("SELECT line FROM session_events WHERE session_id = 'go-whole' AND seq = 18").Scan(&lineB)
	if lineA != lineB || !strings.Contains(lineB, `"sourceEventSeqs":[[1,10],17]`) {
		t.Fatalf("seq ranges: %s", lineB)
	}

	// Two Bots, one per copy, each with an older segment and a current part.
	for _, bot := range []string{
		`('bots','bot-a',0,'{"id":"bot-a","name":"A","sessionId":"imp-now","segments":[{"sessionId":"imp-old","endedAt":1764633613000}]}')`,
		`('bots','bot-b',1,'{"id":"bot-b","name":"A","sessionId":"go-now","segments":[{"sessionId":"go-old","endedAt":1764633613000}]}')`,
		`('bots','bot-c',2,'{"id":"bot-c","name":"A","sessionId":"imp-whole"}')`,
		`('bots','bot-d',3,'{"id":"bot-d","name":"A","sessionId":"go-whole"}')`,
	} {
		if _, err := home.Main.Exec("INSERT INTO entities(kind, id, position, data) VALUES " + bot); err != nil {
			t.Fatal(err)
		}
	}
	service := team.NewService(team.NewRepository(home, root), team.Config{})
	normalize := func(v any) string {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		encoder.Encode(v)
		raw := bytes.TrimSpace(buf.Bytes())
		return strings.NewReplacer("imp-", "X-", "go-", "X-", "bot-a", "bot-X", "bot-b", "bot-X", "bot-c", "bot-Y", "bot-d", "bot-Y").Replace(string(raw))
	}
	readings := func(bot, now, old, whole string) []string {
		var out []string
		chatPages := func(id string) {
			var cursor any
			for range 20 {
				body := map[string]any{"botId": id}
				if cursor != nil {
					body["cursor"] = cursor
				}
				page := call(t, service, "chat", body).(map[string]any)
				out = append(out, "chat "+normalize(page))
				if cursor = page["cursor"]; cursor == nil {
					return
				}
			}
			t.Fatal("chat did not end")
		}
		chatPages(bot)
		chatPages(whole)
		out = append(out, "earlier "+normalize(call(t, service, "earlier", map[string]any{"sessionId": now})))
		for _, part := range []string{old, now} {
			for turn := 1; turn <= 2; turn++ {
				body := map[string]any{"botId": bot, "sessionId": part, "turn": turn}
				reply := service.Call(t.Context(), team.BrowserOwner, team.Request{Endpoint: "turn-process", Payload: must(json.Marshal(body))})
				out = append(out, fmt.Sprintf("turn-process %d %s", turn, normalize(reply)))
				body["toolId"] = "call-read-1"
				reply = service.Call(t.Context(), team.BrowserOwner, team.Request{Endpoint: "chat-tool", Payload: must(json.Marshal(body))})
				out = append(out, fmt.Sprintf("chat-tool %d %s", turn, normalize(reply)))
			}
		}
		return out
	}
	a := readings("bot-a", "imp-now", "imp-old", "bot-c")
	b := readings("bot-b", "go-now", "go-old", "bot-d")
	if len(a) != len(b) {
		t.Fatalf("%d readings against %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Errorf("reading %d differs\nimported %s\n      go %s", i, a[i], b[i])
		}
	}
	joined := strings.Join(a, "\n")
	if os.Getenv("GODBOT_SHOW_READINGS") == "1" {
		t.Log(joined)
	}
	for _, want := range []string{"notes/a <draft>.txt", "hello to the world", "Summary: the notes greet the world.", `"toolId":"call-read-1"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("the readings never show %q; the comparison would be vacuous", want)
		}
	}
}

func must(raw []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return raw
}

// --- SEM-TURN-018 ---------------------------------------------------------

func testTurnNumbers(t *testing.T) {
	home, _ := newHome(t)
	db := newStore(t, home, nil)
	create(t, db, "s")
	crashed(t, db, "s") // turn 2 open
	state, err := db.LastTurn(t.Context(), "s")
	if err != nil || state != (session.TurnState{LastTurn: 2, Open: true}) {
		t.Fatalf("before restart: %+v %v", state, err)
	}
	// Restart: a new store opens the session, repairs turn 2 and the next turn is 3.
	restarted := newStore(t, home, nil)
	if _, err := restarted.Open(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	state, err = restarted.LastTurn(t.Context(), "s")
	if err != nil || state != (session.TurnState{LastTurn: 2, Open: false}) {
		t.Fatalf("after repair: %+v %v", state, err)
	}
	mustAppend(t, restarted, "s", boundary(session.TypeTurnStart, state.LastTurn+1))
	if state, _ = restarted.LastTurn(t.Context(), "s"); state != (session.TurnState{LastTurn: 3, Open: true}) {
		t.Fatalf("next turn: %+v", state)
	}
	whole, err := session.State(mustRead(t, restarted, "s"))
	if err != nil || whole != state {
		t.Fatalf("State over the whole log %+v %v", whole, err)
	}
	// An imported session continues its own numbering.
	header, lines := fixtureLines(t)
	id := importLog(t, home, header, lines)
	state, err = restarted.LastTurn(t.Context(), id)
	if err != nil || state != (session.TurnState{LastTurn: 2}) {
		t.Fatalf("imported: %+v %v", state, err)
	}
	if fresh, err := db.LastTurn(t.Context(), "missing"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("missing session: %+v %v", fresh, err)
	}
	create(t, db, "new")
	if state, err := db.LastTurn(t.Context(), "new"); err != nil || state != (session.TurnState{}) {
		t.Fatalf("new session: %+v %v", state, err)
	}
}

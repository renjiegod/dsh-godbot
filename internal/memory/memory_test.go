package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	n := 0
	clock := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	return New(Config{
		Root: t.TempDir(),
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		},
		NewID: func() string { n++; return fmt.Sprintf("id-%d", n) },
	})
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func journal(t *testing.T, s *Store) []Row {
	t.Helper()
	var rows []Row
	for _, line := range strings.Split(strings.TrimSpace(read(t, filepath.Join(s.Root(), "journal.jsonl"))), "\n") {
		var row Row
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("journal line %q: %v", line, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestParseAndFormatKeepTheFileFormat(t *testing.T) {
	f := Parse("# Memory\n\n- Likes tea [id: ab12; added: 2026-12-01]\n- plain entry\n\n## Index\n- [[travel]]\n")
	if len(f.Entries) != 2 || f.Entries[0].Text != "Likes tea" || EntryID(f.Entries[0]) != "ab12" {
		t.Fatalf("entries %+v", f.Entries)
	}
	if len(f.Links) != 1 || f.Links[0] != "travel" {
		t.Fatalf("links %v", f.Links)
	}
	if got := FormatEntry("x", []Pair{{"id", "1"}, {"source", "a;b[c]"}}); got != "- x [id: 1; source: a b c]" {
		t.Fatalf("format %q", got)
	}
	if got := PromptEntry(f.Entries[0]); got != "- Likes tea [ab12 · 12-01]" {
		t.Fatalf("prompt %q", got)
	}
	if CleanTopic("[[Project X]]") != "project-x" || CleanTopic("memory") != "" || CleanTopic("a/b") != "" {
		t.Fatal("topic names")
	}
	lines := InsertEntry(Parse(EmptyMain).Lines, "- one")
	if JoinLines(lines) != "# Memory\n\n- one\n\n## Index\n" {
		t.Fatalf("insert %q", JoinLines(lines))
	}
}

func TestAddReplaceRemoveAndJournal(t *testing.T) {
	s := newStore(t)
	scope := Section("sec-1")
	user := User
	if _, err := s.Add(Change{Scope: scope, Text: "DELIVERY-MEMORY-ONE", Meta: []Pair{{"added", "2026-12-02"}}, Actor: user, Label: "the Bot section memory"}); err != nil {
		t.Fatal(err)
	}
	again, err := s.Add(Change{Scope: scope, Text: "delivery-memory-one", Actor: user, Label: "x"})
	if err != nil || again.Changed {
		t.Fatalf("duplicate %+v %v", again, err)
	}
	if _, err := s.Replace(Change{Scope: scope, Match: "DELIVERY-MEMORY-ONE", Text: "DELIVERY-MEMORY-TWO", Actor: user, Label: "x"}); err != nil {
		t.Fatal(err)
	}
	files, _ := s.Load(scope)
	if len(files[0].Entries) != 1 || files[0].Entries[0].Text != "DELIVERY-MEMORY-TWO" {
		t.Fatalf("main %q", files[0].Content)
	}
	if _, err := s.Remove(Change{Scope: scope, Match: "nothing like it", Actor: user, Label: "x"}); CodeOf(err) != CodeNoMatch {
		t.Fatalf("no match: %v", err)
	}
	if _, err := s.Remove(Change{Scope: scope, Match: "TWO", Actor: user, Label: "x"}); err != nil {
		t.Fatal(err)
	}
	rows := journal(t, s)
	if len(rows) != 3 || rows[0]["op"] != "add" || rows[1]["op"] != "replace" || rows[2]["op"] != "remove" || rows[2]["scope"] != "section:sec-1" {
		t.Fatalf("rows %v", rows)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "pending.json")); !os.IsNotExist(err) {
		t.Fatal("the pending record stays after a published change")
	}
	history, more, err := s.History([]Scope{scope}, "")
	if err != nil || more != "" || len(history) != 3 || history[0].Op != "remove" || history[0].Text != "DELIVERY-MEMORY-TWO" || history[0].Scope != "section" {
		t.Fatalf("history %+v %q %v", history, more, err)
	}
}

func TestTopicsAndOverflow(t *testing.T) {
	s := New(Config{Root: t.TempDir(), MainLimit: func(Scope) int { return 30 }, NewID: func() string { return fmt.Sprint(time.Now().UnixNano()) }})
	scope := Bot("b1")
	if _, err := s.Add(Change{Scope: scope, Topic: "travel", Text: "Flies on Fridays", Actor: User, Label: "x"}); err != nil {
		t.Fatal(err)
	}
	main := read(t, filepath.Join(s.Dir(scope), Main))
	if !strings.Contains(main, "- [[travel]]") {
		t.Fatalf("topic link missing: %q", main)
	}
	for i, text := range []string{"first entry is old", "second entry", "third entry here"} {
		meta := []Pair{{"added", fmt.Sprintf("2026-01-0%d", i+1)}}
		if _, err := s.Add(Change{Scope: scope, Text: text, Meta: meta, Actor: User, Label: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := s.Load(scope)
	if BodySize(files[0]) > 30 {
		t.Fatalf("MEMORY.md past its size: %q", files[0].Content)
	}
	earlier := read(t, filepath.Join(s.Dir(scope), "earlier.md"))
	if !strings.Contains(earlier, "first entry is old") {
		t.Fatalf("oldest entry not moved: %q", earlier)
	}
}

func TestPinLayerMoveAndRestore(t *testing.T) {
	s := newStore(t)
	team := Team()
	if _, err := s.Add(Change{Scope: team, Topic: TeamShared, Text: "Everyone uses UTC", Actor: User, Label: "the team memory"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Layer(Change{Scope: team, Match: "UTC", Actor: User, Label: "the team memory"}, true); err != nil {
		t.Fatal(err)
	}
	files, _ := s.Load(team)
	if len(files[0].Entries) != 1 {
		t.Fatalf("not brought to MEMORY.md: %+v", files)
	}
	if err := s.Pin(Change{Scope: team, Match: "UTC", Actor: User, Label: "x"}, true); err != nil {
		t.Fatal(err)
	}
	files, _ = s.Load(team)
	if !IsPinned(files[0].Entries[0]) {
		t.Fatal("not pinned")
	}
	if err := s.Move(Change{Scope: team, Text: "Everyone uses UTC", Actor: User, Label: "x"}, Bot("b2"), "b2's memory", nil); err != nil {
		t.Fatal(err)
	}
	moved, _ := s.Load(Bot("b2"))
	if len(moved[0].Entries) != 1 || moved[0].Entries[0].Meta["pinned"] != "user" {
		t.Fatalf("moved %q", moved[0].Content)
	}
	// Undo the last remove (the move's removal from the team): the entry comes back.
	rows, _ := s.Rows([]Scope{team})
	var removal string
	for _, row := range rows {
		if row["op"] == "remove" {
			removal = row["id"].(string)
		}
	}
	if err := s.Restore([]Scope{team}, removal, func(Scope) string { return "x" }, func(string) string { return "" }, nil); err != nil {
		t.Fatal(err)
	}
	files, _ = s.Load(team)
	if len(All(files)) != 1 {
		t.Fatalf("restore did not put it back: %+v", files)
	}
	if err := s.Restore([]Scope{team}, removal, func(Scope) string { return "x" }, func(string) string { return "" }, nil); err == nil {
		t.Fatal("a change restores twice")
	}
}

func TestPendingChangeIsFinishedAtTheNextStart(t *testing.T) {
	s := newStore(t)
	text := "- recovered entry [id: 0001]\n"
	rec := record{ID: "p1", Time: "2026-12-02T00:00:00.000Z", Op: "add", Scope: "team",
		Steps: []step{{Action: "write", Path: "team/MEMORY.md", Text: &text}},
		Row:   Row{"id": "p1", "time": "2026-12-02T00:00:00.000Z", "op": "add", "scope": "team", "file": Main, "after": "- recovered entry [id: 0001]"}}
	data, _ := json.Marshal(rec)
	if err := WriteFile(filepath.Join(s.Root(), "pending.json"), string(data)); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.Pending(); !pending {
		t.Fatal("no pending change")
	}
	if err := s.Recover(); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(s.Dir(Team()), Main)) != text || len(journal(t, s)) != 1 {
		t.Fatal("not finished")
	}
	if err := s.Recover(); err != nil || len(journal(t, s)) != 1 {
		t.Fatal("finished twice")
	}
}

func TestRecentChangesForMemoryUpdates(t *testing.T) {
	s := newStore(t)
	since := s.Stamp()
	if _, err := s.Add(Change{Scope: Bot("b1"), Text: "fact", Actor: Actor{ID: "b1", Name: "B", Session: "s1"}, Label: "x"}); err != nil {
		t.Fatal(err)
	}
	rows := s.Recent([]string{"bot:b1"}, since)
	if len(rows) != 1 || rows[0]["session"] != "s1" {
		t.Fatalf("recent %v", rows)
	}
	if !s.ChangedSince("bot:b1", since) || s.ChangedSince("team", since) {
		t.Fatal("changed since")
	}
}

func TestLooksSecret(t *testing.T) {
	for _, text := range []string{"key sk-abcdefghijklmnop1234", "The root password is hunter2", "我的密码是 abc123", "SSN 123-45-6789",
		"card 4111 1111 1111 1111", "token ghp_abcdefghijklmnopqrstuvwxyz0123"} {
		if !LooksSecret(text) {
			t.Errorf("%q not caught", text)
		}
	}
	for _, text := range []string{"Uses a password manager", "Lives in Berlin", "Meeting on 2026-12-01", "因为下雨所以在家", "https://example.com/doc/AbCdEf0123456789AbCdEf0123456789"} {
		if LooksSecret(text) {
			t.Errorf("%q caught", text)
		}
	}
}

func TestRankAndRecall(t *testing.T) {
	files := []File{Parse("- Flies to Tokyo every spring\n- Prefers window seats on flights\n- Likes green tea\n")}
	ranked := Rank(All(files), "tokyo flights spring")
	if len(ranked) == 0 || ranked[0].Entry.Text != "Flies to Tokyo every spring" {
		t.Fatalf("rank %+v", ranked)
	}
	if picked := PickRecalled(ranked, 5); len(picked) != 1 {
		t.Fatalf("picked %+v", picked)
	}
}

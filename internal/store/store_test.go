package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteDurableSyncsWALWithoutChangingOrdinaryWrites(t *testing.T) {
	ctx := t.Context()
	home, err := OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	if err := home.WriteDurable(ctx, func(tx *WriteTx) error {
		var sync int
		if err := tx.SessionTx().QueryRow("PRAGMA main.synchronous").Scan(&sync); err != nil {
			return err
		}
		if sync != 2 {
			return fmt.Errorf("durable write sync level = %d, want FULL (2)", sync)
		}
		return tx.PutSettings("durable-fixture", json.RawMessage(`{"committed":true}`))
	}); err != nil {
		t.Fatal(err)
	}
	var sync int
	if err := home.Main.QueryRow("PRAGMA main.synchronous").Scan(&sync); err != nil || sync != 1 {
		t.Fatalf("ordinary write sync level = %d, want NORMAL (1): %v", sync, err)
	}
	if err := home.Read(ctx, func(tx *ReadTx) error {
		raw, err := tx.Settings("durable-fixture")
		if err == nil && string(raw) != `{"committed":true}` {
			return fmt.Errorf("durable commit was not visible: %s", raw)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenHomeMigratesAndBacksUp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	home, err := OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := MainMigrations()
	if v, _ := UserVersion(ctx, home.Main); v != len(steps) {
		t.Fatalf("main version %d, want %d", v, len(steps))
	}
	hsteps, _ := HistoryMigrations()
	if v, _ := UserVersion(ctx, home.History); v != len(hsteps) || len(hsteps) == 0 {
		t.Fatalf("history version %d, want %d", v, len(hsteps))
	}
	for _, table := range []string{"meta", "entities", "session_events", "records", "board_cards", "calls", "marks"} {
		var n int
		if err := home.Main.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s missing", table)
		}
	}
	home.Close()

	// Reopening a current database changes nothing and writes no backup.
	home, err = OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	home.Close()
	if entries, _ := os.ReadDir(filepath.Join(dir, BackupDir)); len(entries) != 0 {
		t.Fatalf("unexpected backups: %d", len(entries))
	}

	// An older database is backed up before it is migrated.
	db, _ := Open(filepath.Join(dir, MainDB))
	if _, err := db.Exec("PRAGMA user_version = 1; DROP TABLE board_cards"); err != nil {
		t.Fatal(err)
	}
	from, to, err := Migrate(ctx, db, filepath.Join(dir, MainDB), steps[:1], filepath.Join(dir, BackupDir))
	if err != nil || from != 1 || to != 1 {
		t.Fatalf("no-op migrate: %d %d %v", from, to, err)
	}
	db.Close()
	_, err = OpenHome(ctx, dir)
	if err == nil {
		t.Fatal("migration 2 should fail on an existing board schema: board tables other than board_cards remain")
	}
	entries, _ := os.ReadDir(filepath.Join(dir, BackupDir))
	if len(entries) != 1 {
		t.Fatalf("expected one backup before the failed migration, got %d", len(entries))
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, _ := Open(filepath.Join(dir, MainDB))
	db.Exec("PRAGMA user_version = 99")
	db.Close()
	if _, err := OpenHome(ctx, dir); err == nil {
		t.Fatal("a newer schema must be refused")
	}
}

// Schema 0003 keeps every imported session as it was, marked origin 'import' with
// its import extent, and lets a created session exist without a source.
func TestSessionOriginMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, MainDB)
	steps, _ := MainMigrations()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Migrate(ctx, db, path, steps[:2], ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id, parent_id, header, created_at, cwd, event_count, last_seq, source_path, source_sha256, torn_frame, torn_tail_bytes, suppressed_lines, reason, archived)
		VALUES ('a', NULL, '{"id":"a"}', 5, '/w', 3, 2, 'sessions/a/session.v4.jsonl', 'abc', 1, 7, 2, 'ref', 1),
		       ('b', 'a', '{"id":"b"}', 6, '/w', 0, NULL, 'sessions/b/session.v4.jsonl', 'def', 0, 0, 0, 'descendant', 0)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	home, err := OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	rows, err := home.Main.Query(`SELECT id, coalesce(parent_id, ''), header, created_at, cwd, event_count, coalesce(last_seq, -1), origin, source_path,
		source_sha256, source_events, coalesce(source_last_seq, -1), torn_frame, torn_tail_bytes, suppressed_lines, reason, archived FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id, parent, header, cwd, origin, sourcePath, sum, reason string
		var created, count, last, events, sourceLast, torn, tail, suppressed, archived int64
		if err := rows.Scan(&id, &parent, &header, &created, &cwd, &count, &last, &origin, &sourcePath, &sum, &events, &sourceLast, &torn, &tail, &suppressed, &reason, &archived); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprint(id, parent, header, created, cwd, count, last, origin, sourcePath, sum, events, sourceLast, torn, tail, suppressed, reason, archived))
	}
	rows.Close()
	want := []string{
		fmt.Sprint("a", "", `{"id":"a"}`, 5, "/w", 3, 2, "import", "sessions/a/session.v4.jsonl", "abc", 3, 2, 1, 7, 2, "ref", 1),
		fmt.Sprint("b", "a", `{"id":"b"}`, 6, "/w", 0, -1, "import", "sessions/b/session.v4.jsonl", "def", 0, -1, 0, 0, 0, "descendant", 0),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("migrated rows\n got %v\nwant %v", got, want)
	}
	var indexes int
	home.Main.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'sessions_parent'").Scan(&indexes)
	if indexes != 1 {
		t.Fatal("sessions_parent index missing")
	}
	// A created session has no source; an imported one must have one.
	for _, test := range []struct {
		sql string
		ok  bool
	}{
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, origin, reason) VALUES ('g', '{}', 1, '/', 0, 'go', 'created')`, true},
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, origin, reason) VALUES ('g2', '{}', 1, '/', 0, 'go', 'ref')`, false},
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, origin, source_path, source_sha256, source_events, reason) VALUES ('g3', '{}', 1, '/', 0, 'go', 'x', 'x', 0, 'created')`, false},
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, reason) VALUES ('i', '{}', 1, '/', 0, 'ref')`, false},
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, source_path, source_sha256, source_events, source_last_seq, reason) VALUES ('i2', '{}', 1, '/', 1, 'x', 'x', 1, 0, 'ref')`, true},
		{`INSERT INTO sessions(id, header, created_at, cwd, event_count, origin, reason) VALUES ('o', '{}', 1, '/', 0, 'other', 'created')`, false},
	} {
		if _, err := home.Main.Exec(test.sql); (err == nil) != test.ok {
			t.Errorf("%s: %v", test.sql, err)
		}
	}
}

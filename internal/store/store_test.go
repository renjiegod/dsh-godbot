package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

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

// Package store keeps a Godbot home: godbot.db (team, sessions, board, usage,
// settings) and history.db (execution history), both SQLite through the pure-Go
// modernc driver, with versioned migrations embedded in the binary. Before a
// migration changes an existing database it is copied to backups/.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Layout of a Godbot home (GODBOT_HOME, default ~/.godbot).
const (
	MainDB    = "godbot.db"
	HistoryDB = "history.db"
	FilesDir  = "files"
	BackupDir = "backups"
)

//go:embed schema/*.sql
var schemaFS embed.FS

// Migration is one embedded schema step. Version is its number in user_version.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// migrations reads the embedded steps whose file names start with prefix and a number.
func migrations(prefix string) ([]Migration, error) {
	entries, err := schemaFS.ReadDir("schema")
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, entry := range entries {
		name := entry.Name()
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		number, _, ok := strings.Cut(rest, "_")
		version, err := strconv.Atoi(number)
		if !ok || err != nil {
			continue
		}
		text, err := schemaFS.ReadFile("schema/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: version, Name: name, SQL: string(text)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("schema %s: expected version %d", m.Name, i+1)
		}
	}
	return out, nil
}

// MainMigrations and HistoryMigrations are the embedded steps of each database.
func MainMigrations() ([]Migration, error)    { return migrations("") }
func HistoryMigrations() ([]Migration, error) { return migrations("history_") }

// Open opens (creating when absent) a SQLite database with Godbot's settings. A
// write transaction begins IMMEDIATE: a deferred one that read before it wrote can
// fail at once (SQLITE_BUSY_SNAPSHOT) when another connection committed meanwhile,
// which concurrent session appends and team saves do.
func Open(path string) (*sql.DB, error) {
	return open(context.Background(), path, "NORMAL")
}

func open(ctx context.Context, path, synchronous string) (*sql.DB, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(" + synchronous + ")&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// OpenReadOnly opens an existing database without writing to it.
func OpenReadOnly(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// UserVersion reads PRAGMA user_version.
func UserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

// Migrate brings db up to the newest of steps. A database that already has tables
// is first copied into backupDir (VACUUM INTO), named after its file and version.
// It returns the version before and after.
func Migrate(ctx context.Context, db *sql.DB, path string, steps []Migration, backupDir string) (from, to int, err error) {
	from, err = UserVersion(ctx, db)
	if err != nil {
		return 0, 0, err
	}
	if from > len(steps) {
		return from, from, fmt.Errorf("%s has schema version %d; this build knows up to %d", filepath.Base(path), from, len(steps))
	}
	if from == len(steps) {
		return from, from, nil
	}
	if from > 0 && backupDir != "" {
		if err := Backup(ctx, db, path, from, backupDir); err != nil {
			return from, from, fmt.Errorf("backup before migrating %s: %w", filepath.Base(path), err)
		}
	}
	for _, step := range steps[from:] {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return from, step.Version - 1, err
		}
		if _, err := tx.ExecContext(ctx, step.SQL); err != nil {
			tx.Rollback()
			return from, step.Version - 1, fmt.Errorf("schema %s: %w", step.Name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", step.Version)); err != nil {
			tx.Rollback()
			return from, step.Version - 1, err
		}
		if err := tx.Commit(); err != nil {
			return from, step.Version - 1, err
		}
	}
	return from, len(steps), nil
}

// Backup writes a consistent copy of db to backupDir/<name>.v<version>.<UTC time>.db.
func Backup(ctx context.Context, db *sql.DB, path string, version int, backupDir string) error {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("%s.v%d.%s.db", strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), version, time.Now().UTC().Format("20060102T150405.000000000Z"))
	target := filepath.Join(backupDir, name)
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", target); err != nil {
		return err
	}
	return os.Chmod(target, 0o600)
}

// Home is an open Godbot home.
type Home struct {
	Dir     string
	Main    *sql.DB
	History *sql.DB
}

// OpenHome opens (and migrates) both databases of a home.
func OpenHome(ctx context.Context, dir string) (*Home, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	home := &Home{Dir: dir}
	var err error
	if home.Main, err = openMigrated(ctx, filepath.Join(dir, MainDB), MainMigrations, filepath.Join(dir, BackupDir)); err != nil {
		return nil, err
	}
	if home.History, err = openMigrated(ctx, filepath.Join(dir, HistoryDB), HistoryMigrations, filepath.Join(dir, BackupDir)); err != nil {
		home.Main.Close()
		return nil, err
	}
	return home, nil
}

func openMigrated(ctx context.Context, path string, steps func() ([]Migration, error), backups string) (*sql.DB, error) {
	list, err := steps()
	if err != nil {
		return nil, err
	}
	db, err := Open(path)
	if err != nil {
		return nil, err
	}
	if _, _, err := Migrate(ctx, db, path, list, backups); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Close closes both databases.
func (h *Home) Close() error {
	return errors.Join(h.Main.Close(), h.History.Close())
}

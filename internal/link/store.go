package link

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"

	"github.com/renjiegod/godbot/internal/store"
)

// SettingsStore keeps the phone document as the "phone" row of the main database's
// settings table, where `godbot migrate` puts phone.json. A home without a main
// database gets one (with the embedded schema) on the first save.
type SettingsStore struct {
	Path string // HOME/godbot.db
	Name string // the settings row, "phone"

	mu sync.Mutex
	db *sql.DB
}

func (s *SettingsStore) open(ctx context.Context, create bool) (*sql.DB, error) {
	if s.db != nil {
		return s.db, nil
	}
	if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) && !create {
		return nil, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	db, err := store.Open(s.Path)
	if err != nil {
		return nil, err
	}
	steps, err := store.MainMigrations()
	if err == nil {
		_, _, err = store.Migrate(ctx, db, s.Path, steps, "")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	s.db = db
	return db, nil
}

// Load returns the row, or nil when there is none.
func (s *SettingsStore) Load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.open(ctx, false)
	if err != nil || db == nil {
		return nil, err
	}
	var data string
	err = db.QueryRowContext(ctx, "SELECT data FROM settings WHERE name = ?", s.Name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return []byte(data), err
}

// Save replaces the row.
func (s *SettingsStore) Save(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.open(ctx, true)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO settings(name, data) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET data = excluded.data", s.Name, string(data))
	return err
}

// Close closes the database connection.
func (s *SettingsStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

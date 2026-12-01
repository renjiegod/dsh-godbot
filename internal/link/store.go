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
// settings table, where `godbot migrate` puts phone.json. Reads never write the
// database; a home without a main database gets one (with the embedded schema) on the
// first save.
type SettingsStore struct {
	Path string // HOME/godbot.db
	Name string // the settings row, "phone"

	mu     sync.Mutex
	ro, rw *sql.DB
}

// readable returns a connection for reads: the writable one once a save opened it,
// otherwise a read-only one, so reading never changes the database (a read-only host
// reads on every state request). nil when there is no database.
func (s *SettingsStore) readable() (*sql.DB, error) {
	if s.rw != nil {
		return s.rw, nil
	}
	if s.ro != nil {
		return s.ro, nil
	}
	db, err := store.OpenReadOnly(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.ro = db
	return db, nil
}

// writable opens the database for a save. An existing database is used as it is (its
// schema already has the settings table); a missing one is made with the embedded schema.
func (s *SettingsStore) writable(ctx context.Context) (*sql.DB, error) {
	if s.rw != nil {
		return s.rw, nil
	}
	_, statErr := os.Stat(s.Path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	db, err := store.Open(s.Path)
	if err != nil {
		return nil, err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		steps, err := store.MainMigrations()
		if err == nil {
			_, _, err = store.Migrate(ctx, db, s.Path, steps, "")
		}
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	s.rw = db
	return db, nil
}

// Load returns the row, or nil when there is none.
func (s *SettingsStore) Load(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.readable()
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
	db, err := s.writable(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO settings(name, data) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET data = excluded.data", s.Name, string(data))
	return err
}

// Close closes the database connections.
func (s *SettingsStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range []*sql.DB{s.ro, s.rw} {
		if db != nil {
			errs = append(errs, db.Close())
		}
	}
	s.ro, s.rw = nil, nil
	return errors.Join(errs...)
}

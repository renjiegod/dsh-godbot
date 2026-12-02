package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
)

// WriteTx changes godbot.db inside one transaction: the team's fields and
// entities, the revision, settings documents and the model configuration. A
// writable host (godbot serve --writable) saves through it; a read-only host never
// opens one.
type WriteTx struct {
	tx *sql.Tx
}

// SessionTx joins writes to a session log to this team transaction.
// The session store owns validation of the event lines.
func (w *WriteTx) SessionTx() *sql.Tx { return w.tx }

// Write runs fn inside one write transaction and commits it when fn succeeds.
// The first statement takes SQLite's write lock, so what fn reads is not changed
// underneath it by another writer.
func (h *Home) Write(ctx context.Context, fn func(*WriteTx) error) error {
	return write(ctx, h.Main, fn)
}

// WriteDurable syncs WAL commits before they authorize a change to another
// durable store. It leaves ordinary writes at their configured sync level.
func (h *Home) WriteDurable(ctx context.Context, fn func(*WriteTx) error) error {
	db, err := open(ctx, filepath.Join(h.Dir, MainDB), "FULL")
	if err != nil {
		return err
	}
	defer db.Close()
	return write(ctx, db, fn)
}

func write(ctx context.Context, db *sql.DB, fn func(*WriteTx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Any write takes the lock; meta always exists after migration 0001.
	if _, err := tx.ExecContext(ctx, "UPDATE meta SET key = key WHERE key = 'revision'"); err != nil {
		return err
	}
	if err := fn(&WriteTx{tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// Revision is the stored team revision; 0 when none was ever written.
func (w *WriteTx) Revision() (int64, error) {
	var value string
	err := w.tx.QueryRow("SELECT value FROM meta WHERE key = 'revision'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(value, 10, 64)
}

// BumpRevision advances the team revision by one and returns the new value, the
// way the JS host's save did.
func (w *WriteTx) BumpRevision() (int64, error) {
	revision, err := w.Revision()
	if err != nil {
		return 0, err
	}
	revision++
	_, err = w.tx.Exec(`INSERT INTO meta(key, value) VALUES ('revision', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatInt(revision, 10))
	return revision, err
}

// SetMeta writes one meta value.
func (w *WriteTx) SetMeta(key, value string) error {
	_, err := w.tx.Exec(`INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func validJSON(what string, data json.RawMessage) error {
	if !json.Valid(data) {
		return fmt.Errorf("%s is not valid JSON", what)
	}
	return nil
}

// SetField writes one plain state.json field.
func (w *WriteTx) SetField(name string, value json.RawMessage) error {
	if err := validJSON("team field "+name, value); err != nil {
		return err
	}
	_, err := w.tx.Exec(`INSERT INTO team_fields(name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, string(value))
	return err
}

// DeleteField removes a plain field.
func (w *WriteTx) DeleteField(name string) error {
	_, err := w.tx.Exec("DELETE FROM team_fields WHERE name = ?", name)
	return err
}

// Field reads a plain team field under the same write lock as its replacement.
func (w *WriteTx) Field(name string) (json.RawMessage, error) {
	var raw string
	err := w.tx.QueryRow("SELECT value FROM team_fields WHERE name = ?", name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(raw), err
}

// Entities reads a keyed field under the same write lock as its changes.
func (w *WriteTx) Entities(kind string) ([]Entity, error) {
	return (&ReadTx{tx: w.tx}).Entities(kind)
}

// PutEntity writes one entity of a keyed field. An entity keeps its position; a
// new one goes after the others.
func (w *WriteTx) PutEntity(kind, id string, data json.RawMessage) error {
	if err := validJSON(kind+" "+id, data); err != nil {
		return err
	}
	res, err := w.tx.Exec("UPDATE entities SET data = ? WHERE kind = ? AND id = ?", string(data), kind, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	_, err = w.tx.Exec(`INSERT INTO entities(kind, id, position, data)
		VALUES (?, ?, (SELECT coalesce(max(position), -1) + 1 FROM entities WHERE kind = ?), ?)`, kind, id, kind, string(data))
	return err
}

// DeleteEntity removes one entity.
func (w *WriteTx) DeleteEntity(kind, id string) error {
	_, err := w.tx.Exec("DELETE FROM entities WHERE kind = ? AND id = ?", kind, id)
	return err
}

// Settings reads one settings document inside the current write transaction.
func (w *WriteTx) Settings(name string) (json.RawMessage, error) {
	var data string
	err := w.tx.QueryRow("SELECT data FROM settings WHERE name = ?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(data), err
}

// PutSettings writes one settings document.
func (w *WriteTx) PutSettings(name string, data json.RawMessage) error {
	if err := validJSON("settings "+name, data); err != nil {
		return err
	}
	_, err := w.tx.Exec(`INSERT INTO settings(name, data) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET data = excluded.data`, name, string(data))
	return err
}

// ModelConfig reads one model configuration section, or ErrNotFound.
func (w *WriteTx) ModelConfig(id string) (json.RawMessage, error) {
	var data string
	err := w.tx.QueryRow("SELECT data FROM model_config WHERE id = ?", id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(data), err
}

// PutModelConfig writes one model configuration section.
func (w *WriteTx) PutModelConfig(id string, data json.RawMessage) error {
	if err := validJSON("model_config "+id, data); err != nil {
		return err
	}
	_, err := w.tx.Exec(`INSERT INTO model_config(id, data) VALUES (?, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data`, id, string(data))
	return err
}

// PutCredentialRef records that a credential reference lives in a vault item.
func (w *WriteTx) PutCredentialRef(ref, vaultItem, kind string) error {
	_, err := w.tx.Exec(`INSERT INTO credential_refs(ref, vault_item, kind) VALUES (?, ?, ?)
		ON CONFLICT(ref) DO UPDATE SET vault_item = excluded.vault_item, kind = excluded.kind`, ref, vaultItem, kind)
	return err
}

// DeleteCredentialRef forgets a credential reference.
func (w *WriteTx) DeleteCredentialRef(ref string) error {
	_, err := w.tx.Exec("DELETE FROM credential_refs WHERE ref = ?", ref)
	return err
}

// Exec runs a statement in the transaction (archiving a session, and the like).
func (w *WriteTx) Exec(query string, args ...any) (sql.Result, error) {
	return w.tx.Exec(query, args...)
}

// WithTx writes through a transaction another writer of the host opened on the
// main database (the work board's), so a request receipt commits with the rows it
// stands for.
func WithTx(tx *sql.Tx) *WriteTx { return &WriteTx{tx: tx} }

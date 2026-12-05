package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// The records table holds the JS host's document collections (godbot.sqlite3
// records: routines, automation grants and hooks, request receipts, …), one JSON
// document per (collection, id) in insertion order (seq). dsh_storages holds the
// dsh storage units Godbot depends on (schedule.json, workspace.json).

// ConversationStarts records when a manually opened chat began and whether its
// previous foreground conversation stayed open in the background.
const ConversationStarts = "conversationStarts"

// StoredRecord is one document and its insertion sequence.
type StoredRecord struct {
	Seq  int64
	ID   string
	Data json.RawMessage
}

// Record reads one document; ok is false when it is absent.
func (w *WriteTx) Record(collection, id string) (json.RawMessage, bool, error) {
	return queryRecord(context.Background(), w.tx, collection, id)
}

// Records reads a collection in insertion order.
func (w *WriteTx) Records(collection string) ([]StoredRecord, error) {
	return queryRecords(context.Background(), w.tx, collection)
}

// PutRecord writes one document, keeping its sequence when it exists.
func (w *WriteTx) PutRecord(collection, id string, data json.RawMessage) error {
	if err := validJSON(collection+" "+id, data); err != nil {
		return err
	}
	_, err := w.tx.Exec(`INSERT INTO records(collection, id, data) VALUES (?, ?, ?)
		ON CONFLICT(collection, id) DO UPDATE SET data = excluded.data`, collection, id, string(data))
	return err
}

// DeleteRecord removes one document.
func (w *WriteTx) DeleteRecord(collection, id string) error {
	_, err := w.tx.Exec("DELETE FROM records WHERE collection = ? AND id = ?", collection, id)
	return err
}

// DeleteRecordCollection removes every document in one collection.
func (w *WriteTx) DeleteRecordCollection(collection string) error {
	_, err := w.tx.Exec("DELETE FROM records WHERE collection = ?", collection)
	return err
}

// PutStorage writes one dsh storage unit.
func (w *WriteTx) PutStorage(name string, data json.RawMessage) error {
	if err := validJSON("storage "+name, data); err != nil {
		return err
	}
	_, err := w.tx.Exec(`INSERT INTO dsh_storages(name, data) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET data = excluded.data`, name, string(data))
	return err
}

// ReadRecord reads one document outside a write transaction.
func (h *Home) ReadRecord(ctx context.Context, collection, id string) (json.RawMessage, bool, error) {
	return queryRecord(ctx, h.Main, collection, id)
}

// ReadRecords reads a collection outside a write transaction.
func (h *Home) ReadRecords(ctx context.Context, collection string) ([]StoredRecord, error) {
	return queryRecords(ctx, h.Main, collection)
}

// ReadStorage reads one dsh storage unit; nil when there is none.
func (h *Home) ReadStorage(ctx context.Context, name string) (json.RawMessage, error) {
	var data string
	err := h.Main.QueryRowContext(ctx, "SELECT data FROM dsh_storages WHERE name = ?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryRecord(ctx context.Context, q queryer, collection, id string) (json.RawMessage, bool, error) {
	var data string
	err := q.QueryRowContext(ctx, "SELECT data FROM records WHERE collection = ? AND id = ?", collection, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(data), true, nil
}

func queryRecords(ctx context.Context, q queryer, collection string) ([]StoredRecord, error) {
	rows, err := q.QueryContext(ctx, "SELECT seq, id, data FROM records WHERE collection = ? ORDER BY seq", collection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredRecord
	for rows.Next() {
		var r StoredRecord
		var data string
		if err := rows.Scan(&r.Seq, &r.ID, &data); err != nil {
			return nil, err
		}
		r.Data = json.RawMessage(data)
		out = append(out, r)
	}
	return out, rows.Err()
}

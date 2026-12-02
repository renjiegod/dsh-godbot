package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// ErrNotFound reports an ID that is not in the store.
var ErrNotFound = errors.New("not found")

// Entity is one object of a keyed state.json field, verbatim.
type Entity struct {
	ID   string
	Data json.RawMessage
}

// Record is one row of the JS records table.
type Record struct {
	Collection string
	ID         string
	Data       json.RawMessage
}

// SessionHeader is a session's header line and where it came from.
type SessionHeader struct {
	ID         string
	ParentID   string
	CreatedAt  int64
	Cwd        string
	EventCount int
	LastSeq    *int64
	Origin     string // import (copied from a dsh log) or go (created by this host)
	Reason     string // ref, archivedCLI, exchangeTurns or descendant; created for origin go
	Archived   bool   // in dsh's archived list
	Header     json.RawMessage
}

// Event is one committed session event line, verbatim.
type Event struct {
	Seq  int64
	Type string
	Time int64
	Line json.RawMessage
}

// Page selects events: after AfterSeq (ascending) or before BeforeSeq (the newest
// Limit below it, returned ascending). Neither set: from the start.
type Page struct {
	AfterSeq  *int64
	BeforeSeq *int64
	Limit     int
}

// Cursor says whether more events lie past the page in its direction.
type Cursor struct {
	More bool
}

// ReadTx reads one consistent snapshot of godbot.db.
type ReadTx struct {
	tx *sql.Tx
}

// Read runs fn inside one read transaction.
func (h *Home) Read(ctx context.Context, fn func(*ReadTx) error) error {
	tx, err := h.Main.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A deferred transaction takes its snapshot at the first read.
	if _, err := tx.ExecContext(ctx, "SELECT 1 FROM meta LIMIT 1"); err != nil {
		return err
	}
	return fn(&ReadTx{tx: tx})
}

// Meta returns every meta value.
func (r *ReadTx) Meta() (map[string]string, error) {
	rows, err := r.tx.Query("SELECT key, value FROM meta")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

// Team returns state.json as imported: every plain field, and each keyed field
// rebuilt as an object of its entities in source order.
func (r *ReadTx) Team() (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	rows, err := r.tx.Query("SELECT name, value FROM team_fields")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			rows.Close()
			return nil, err
		}
		out[name] = json.RawMessage(value)
	}
	rows.Close()
	kinds, err := r.kinds()
	if err != nil {
		return nil, err
	}
	for _, kind := range kinds {
		entities, err := r.Entities(kind)
		if err != nil {
			return nil, err
		}
		value, err := keyedObject(entities)
		if err != nil {
			return nil, err
		}
		out[kind] = value
	}
	return out, nil
}

func (r *ReadTx) kinds() ([]string, error) {
	rows, err := r.tx.Query("SELECT DISTINCT kind FROM entities ORDER BY kind")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return nil, err
		}
		out = append(out, kind)
	}
	return out, rows.Err()
}

// keyedObject writes entities as one JSON object, keys in source order.
func keyedObject(entities []Entity) (json.RawMessage, error) {
	buf := []byte{'{'}
	for i, entity := range entities {
		if i > 0 {
			buf = append(buf, ',')
		}
		key, err := json.Marshal(entity.ID)
		if err != nil {
			return nil, err
		}
		buf = append(buf, key...)
		buf = append(buf, ':')
		buf = append(buf, entity.Data...)
	}
	return append(buf, '}'), nil
}

// Field reads one plain state.json field without loading the rest of the team.
func (r *ReadTx) Field(name string) (json.RawMessage, error) {
	var raw string
	err := r.tx.QueryRow("SELECT value FROM team_fields WHERE name = ?", name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(raw), err
}

// Entities returns one keyed field's entities in source order.
func (r *ReadTx) Entities(kind string) ([]Entity, error) {
	rows, err := r.tx.Query("SELECT id, data FROM entities WHERE kind = ? ORDER BY position, id", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entity
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		out = append(out, Entity{ID: id, Data: json.RawMessage(data)})
	}
	return out, rows.Err()
}

// Entity returns one entity, or ErrNotFound.
func (r *ReadTx) Entity(kind, id string) (json.RawMessage, error) {
	var data string
	err := r.tx.QueryRow("SELECT data FROM entities WHERE kind = ? AND id = ?", kind, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(data), err
}

// Revision is the team revision the import continued from.
func (r *ReadTx) Revision() (int64, error) {
	var value string
	if err := r.tx.QueryRow("SELECT value FROM meta WHERE key = 'revision'").Scan(&value); err != nil {
		return 0, err
	}
	var revision int64
	_, err := fmt.Sscan(value, &revision)
	return revision, err
}

// Settings returns one settings document, or ErrNotFound.
func (r *ReadTx) Settings(name string) (json.RawMessage, error) {
	var data string
	err := r.tx.QueryRow("SELECT data FROM settings WHERE name = ?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return json.RawMessage(data), err
}

// Records returns one collection of the records table, in its seq order.
func (r *ReadTx) Records(collection string) ([]Record, error) {
	rows, err := r.tx.Query("SELECT collection, id, data FROM records WHERE collection = ? ORDER BY seq", collection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var record Record
		var data string
		if err := rows.Scan(&record.Collection, &record.ID, &data); err != nil {
			return nil, err
		}
		record.Data = json.RawMessage(data)
		out = append(out, record)
	}
	return out, rows.Err()
}

// Query runs a read query: the board_*, records and usage tables keep their JS
// shapes, so a projection can use the JS host's own SQL.
func (r *ReadTx) Query(query string, args ...any) (*sql.Rows, error) {
	return r.tx.Query(query, args...)
}

// Session returns a session's header, or ErrNotFound.
func (r *ReadTx) Session(id string) (SessionHeader, error) {
	var header SessionHeader
	var parent sql.NullString
	var last sql.NullInt64
	var raw string
	var archived int
	err := r.tx.QueryRow(`SELECT id, parent_id, created_at, cwd, event_count, last_seq, origin, reason, archived, header
		FROM sessions WHERE id = ?`, id).Scan(&header.ID, &parent, &header.CreatedAt, &header.Cwd, &header.EventCount, &last, &header.Origin, &header.Reason, &archived, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return header, ErrNotFound
	}
	if err != nil {
		return header, err
	}
	header.ParentID = parent.String
	if last.Valid {
		header.LastSeq = &last.Int64
	}
	header.Archived = archived == 1
	header.Header = json.RawMessage(raw)
	return header, nil
}

// SessionIDs lists every session, imported or created, sorted.
func (r *ReadTx) SessionIDs() ([]string, error) {
	rows, err := r.tx.Query("SELECT id FROM sessions ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Events reads one page of a session's events, ascending by seq.
func (r *ReadTx) Events(id string, page Page) ([]Event, Cursor, error) {
	limit := page.Limit
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	var rows *sql.Rows
	var err error
	backwards := page.BeforeSeq != nil
	switch {
	case backwards:
		rows, err = r.tx.Query(`SELECT seq, type, time, line FROM session_events WHERE session_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`, id, *page.BeforeSeq, limit+1)
	case page.AfterSeq != nil:
		rows, err = r.tx.Query(`SELECT seq, type, time, line FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq LIMIT ?`, id, *page.AfterSeq, limit+1)
	default:
		rows, err = r.tx.Query(`SELECT seq, type, time, line FROM session_events WHERE session_id = ? ORDER BY seq LIMIT ?`, id, limit+1)
	}
	if err != nil {
		return nil, Cursor{}, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var event Event
		var line string
		if err := rows.Scan(&event.Seq, &event.Type, &event.Time, &line); err != nil {
			return nil, Cursor{}, err
		}
		event.Line = json.RawMessage(line)
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, Cursor{}, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	if backwards {
		sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	}
	return out, Cursor{More: more}, nil
}

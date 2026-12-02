package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/renjiegod/godbot/internal/store"
)

type object map[string]any

// Repository reads the Go migration's relational store. It opens no source
// profile, and the app supplies SQLite connections opened read-only.
type Repository struct {
	store   *store.Home
	home    *os.Root
	onError func(error) // a store read that failed, for diagnostics
}

func NewRepository(database *store.Home, home *os.Root) *Repository {
	return &Repository{store: database, home: home}
}

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

type readView struct {
	ctx         context.Context
	db          queryer
	tx          *store.ReadTx
	history     queryer
	home        *os.Root
	err         error
	cached      *workspace
	resolvePath func(string) string
	keyPresent  func(string) bool
	// nativeTurns reads a conversation's turns from its local agent CLI's own
	// record (NativeHistory), for a turn the execution history does not hold.
	nativeTurns func(sessionID string) []NativeTurn
	// boardLive completes a work item for a host that runs the team (BoardLive);
	// nil on a read-only host.
	boardLive BoardLive
	// turnRunning reports the turn a session runs now (RunningTurns).
	turnRunning func(sessionID string, turn int64) bool
	// liveAttempt is a session's attempt under way (LiveAttempts).
	liveAttempt func(sessionID string) (LiveAttempt, bool)
	// order is the key order of objects read with orderedRowsOn.
	order keyOrder
}

func (r *Repository) read(ctx context.Context, read func(*readView) Reply) Reply {
	v := &readView{ctx: ctx, home: r.home}
	if r.store == nil {
		return read(v)
	}
	if r.store.History != nil {
		history, err := r.store.History.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			r.failed(ctx, err)
			return unreadable()
		}
		defer history.Rollback()
		v.history = history
	}
	if r.store.Main == nil {
		result := read(v)
		if v.err != nil {
			return unreadable()
		}
		return result
	}
	var result Reply
	err := r.store.Read(ctx, func(tx *store.ReadTx) error {
		v.db, v.tx = tx, tx
		result = read(v)
		return v.err
	})
	if err != nil {
		r.failed(ctx, err)
		return unreadable()
	}
	return result
}

// failed notes a store failure, unless the request itself went away.
func (r *Repository) failed(ctx context.Context, err error) {
	if r.onError != nil && ctx.Err() == nil {
		r.onError(err)
	}
}

func unreadable() Reply { return Failure("bot/internal", "Could not read the Godbot data store.") }

func (v *readView) query(db queryer, statement string, args []any, read func(*sql.Rows) error) {
	if db == nil || v.err != nil {
		return
	}
	rows, err := db.Query(statement, args...)
	if err != nil {
		v.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		if err := read(rows); err != nil {
			v.err = err
			return
		}
	}
	v.err = rows.Err()
}

func (v *readView) jsonRows(statement string, args ...any) []object {
	return v.jsonRowsOn(v.db, statement, args...)
}

// orderedRowsOn is jsonRowsOn that also records every object's key order, for
// values the reader writes back as the frozen host's JSON.stringify did.
func (v *readView) orderedRowsOn(db queryer, statement string, args ...any) []object {
	if v.order == nil {
		v.order = keyOrder{}
	}
	result := []object{}
	v.query(db, statement, args, func(rows *sql.Rows) error {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		item, err := decodeOrdered(raw, v.order)
		if err != nil {
			return err
		}
		result = append(result, item)
		return nil
	})
	return result
}

func (v *readView) jsonRowsOn(db queryer, statement string, args ...any) []object {
	result := []object{}
	v.query(db, statement, args, func(rows *sql.Rows) error {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var item object
		if err := decodeStored(raw, &item); err != nil {
			return err
		}
		result = append(result, item)
		return nil
	})
	return result
}

func (v *readView) rowMap(db queryer, statement string, args ...any) []object {
	out := []object{}
	v.query(db, statement, args, func(rows *sql.Rows) error {
		names, err := rows.Columns()
		if err != nil {
			return err
		}
		values := make([]any, len(names))
		dst := make([]any, len(names))
		for i := range dst {
			dst[i] = &values[i]
		}
		if err := rows.Scan(dst...); err != nil {
			return err
		}
		item := make(object, len(names))
		for i, name := range names {
			item[name] = values[i]
		}
		out = append(out, item)
		return nil
	})
	return out
}

type workspace struct {
	fields  object
	ordered map[string][]object
}

func (v *readView) workspace() *workspace {
	if v.cached != nil {
		return v.cached
	}
	s := &workspace{fields: object{}, ordered: map[string][]object{}}
	v.query(v.db, "SELECT name, value FROM team_fields", nil, func(rows *sql.Rows) error {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return err
		}
		var value any
		if err := decodeStored(raw, &value); err != nil {
			return err
		}
		s.fields[name] = value
		return nil
	})
	v.query(v.db, "SELECT kind, id, data FROM entities ORDER BY kind, position, id", nil, func(rows *sql.Rows) error {
		var kind, id, raw string
		if err := rows.Scan(&kind, &id, &raw); err != nil {
			return err
		}
		var value any
		if err := decodeStored(raw, &value); err != nil {
			return err
		}
		rowsByID := obj(s.fields[kind])
		if rowsByID == nil {
			rowsByID = object{}
			s.fields[kind] = rowsByID
		}
		rowsByID[id] = value
		if row := obj(value); row != nil {
			s.ordered[kind] = append(s.ordered[kind], row)
		}
		return nil
	})
	v.cached = s
	return s
}

func (w *workspace) entity(kind, id string) object {
	return obj(obj(w.fields[kind])[id])
}

func (w *workspace) all(kind string) []object {
	if rows := w.ordered[kind]; rows != nil {
		return rows
	}
	return objects(w.fields[kind])
}

func (v *readView) revision() int64 {
	if v.tx == nil || v.err != nil {
		return 0
	}
	revision, err := v.tx.Revision()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		v.err = err
	}
	return revision
}

func (v *readView) setting(name string) object {
	if v.tx == nil || v.err != nil {
		return nil
	}
	raw, err := v.tx.Settings(name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		v.err = err
		return nil
	}
	var data object
	v.err = decodeStored(string(raw), &data)
	return data
}

func (v *readView) storage(name string) any {
	var value any
	v.query(v.db, "SELECT data FROM dsh_storages WHERE name = ? OR name = ? ORDER BY name LIMIT 1", []any{name, name + ".json"}, func(rows *sql.Rows) error {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		return decodeStored(raw, &value)
	})
	return value
}

func (v *readView) record(collection, id string) object {
	return first(v.jsonRows("SELECT data FROM records WHERE collection = ? AND id = ?", collection, id))
}

func (v *readView) records(collection string) []object {
	return v.jsonRows("SELECT data FROM records WHERE collection = ? ORDER BY seq", collection)
}

func (v *readView) file(path string, maxBytes int64) ([]byte, error) {
	if v.home == nil {
		return nil, fs.ErrNotExist
	}
	if !fs.ValidPath(path) || path == "." {
		return nil, fs.ErrPermission
	}
	f, err := v.home.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrPermission
	}
	return readLimited(f, maxBytes)
}

var errTooLarge = errors.New("file is too large")

func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err == nil && int64(len(data)) > maxBytes {
		return nil, errTooLarge
	}
	return data, err
}

func decodeStored(raw string, value any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid stored JSON: %w", err)
	}
	return nil
}

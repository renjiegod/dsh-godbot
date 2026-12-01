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
)

type object map[string]any

// Repository reads the Go migration's relational store. It opens no source
// profile, and the app supplies SQLite connections opened read-only.
type Repository struct {
	db      *sql.DB
	history *sql.DB
	home    *os.Root
}

func NewRepository(db, history *sql.DB, home *os.Root) *Repository {
	return &Repository{db: db, history: history, home: home}
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type readView struct {
	ctx         context.Context
	db          queryer
	history     queryer
	home        *os.Root
	err         error
	cached      *workspace
	resolvePath func(string) string
}

func (r *Repository) read(ctx context.Context, read func(*readView) Reply) Reply {
	v := &readView{ctx: ctx, home: r.home}
	if r.history != nil {
		v.history = r.history
	}
	if r.db != nil {
		tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return unreadable()
		}
		defer tx.Rollback()
		v.db = tx
	}
	reply := read(v)
	if v.err != nil {
		return unreadable()
	}
	return reply
}

func unreadable() Reply { return Failure("bot/internal", "Could not read the Godbot data store.") }

func (v *readView) query(db queryer, statement string, args []any, read func(*sql.Rows) error) {
	if db == nil || v.err != nil {
		return
	}
	rows, err := db.QueryContext(v.ctx, statement, args...)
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
	var revision int64
	v.query(v.db, "SELECT value FROM meta WHERE key = 'revision'", nil, func(rows *sql.Rows) error {
		return rows.Scan(&revision)
	})
	return revision
}

func (v *readView) setting(name string) object {
	return first(v.jsonRows("SELECT data FROM settings WHERE name = ?", name))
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

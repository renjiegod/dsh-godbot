package turns

// The team state the engine keeps itself from P4 on: the persistent Bot inbox
// (state.botInbox, inbox.md §1), the request identities (state.requests, turns.md
// §10), the work tree (state.works, turns.md §9) and the waits the user gave up
// (state.abandonedWorks). Each is a keyed field of the team, one row per id, the
// way the import stores state.json's keyed fields. The host keeps them through
// Store; an engine without one keeps them in memory only.

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
)

// Durable field names.
const (
	FieldInbox     = "botInbox"
	FieldRequests  = "requests"
	FieldWorks     = "works"
	FieldAbandoned = "abandonedWorks"
)

// StoredRow is one row of a keyed field.
type StoredRow struct {
	ID   string
	Data json.RawMessage
}

// StoreChange puts one row (Data) or removes it (Data nil).
type StoreChange struct {
	Field string
	ID    string
	Data  json.RawMessage
}

// Store keeps the engine's durable fields. Save writes every change in one
// transaction: when it fails, nothing of it is in effect.
type Store interface {
	Load(ctx context.Context, field string) ([]StoredRow, error)
	Save(ctx context.Context, changes []StoreChange) error
}

type durableState struct {
	dirty map[string]map[string]bool
}

func (d *durableState) init() { d.dirty = map[string]map[string]bool{} }

// touch marks a row of a durable field changed.
func (e *Engine) touch(field, id string) {
	if e.durable.dirty[field] == nil {
		e.durable.dirty[field] = map[string]bool{}
	}
	e.durable.dirty[field][id] = true
}

// rowData is a row as it is now, nil when it is gone.
func (e *Engine) rowData(field, id string) json.RawMessage {
	var value any
	switch field {
	case FieldInbox:
		if row := e.inbox.rows[id]; row != nil {
			value = row
		}
	case FieldRequests:
		if record := e.requests[id]; record != nil {
			value = record
		}
	case FieldWorks:
		if work := e.works[id]; work != nil {
			value = work
		}
	case FieldAbandoned:
		if entry := e.abandoned[id]; entry != nil {
			value = entry
		}
	}
	if value == nil {
		return nil
	}
	return mustJSON(value)
}

// save writes what changed. A save that must land (the inbox's admissions, a
// request's receipt) returns its error; any other failure is kept for the next
// save and only noted.
func (e *Engine) save(required bool) error {
	if len(e.durable.dirty) == 0 {
		return nil
	}
	var changes []StoreChange
	for _, field := range slices.Sorted(maps.Keys(e.durable.dirty)) {
		for _, id := range slices.Sorted(maps.Keys(e.durable.dirty[field])) {
			changes = append(changes, StoreChange{Field: field, ID: id, Data: e.rowData(field, id)})
		}
	}
	if e.cfg.Store != nil {
		if err := e.cfg.Store.Save(background, changes); err != nil {
			if !required {
				e.warn("godbot: saving the team failed: %s", err)
			}
			return err
		}
	}
	e.durable.dirty = map[string]map[string]bool{}
	return nil
}

// saveSoon saves without requiring it (rt.save().catch(() => {})).
func (e *Engine) saveSoon() { _ = e.save(false) }

// loadDurable reads the durable fields as the store keeps them.
func (e *Engine) loadDurable(ctx context.Context) error {
	if e.cfg.Store == nil {
		return nil
	}
	read := func(field string, each func(id string, raw json.RawMessage) error) error {
		rows, err := e.cfg.Store.Load(ctx, field)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := each(row.ID, row.Data); err != nil {
				e.warn("godbot: %s %s could not be read: %s", field, row.ID, err)
			}
		}
		return nil
	}
	if err := read(FieldWorks, func(id string, raw json.RawMessage) error {
		var work Work
		if err := json.Unmarshal(raw, &work); err != nil {
			return err
		}
		if work.Open == nil {
			work.Open = []string{}
		}
		if work.Results == nil {
			work.Results = []WorkResult{}
		}
		e.works[id] = &work
		return nil
	}); err != nil {
		return err
	}
	if err := read(FieldAbandoned, func(id string, raw json.RawMessage) error {
		var entry AbandonedWork
		if err := json.Unmarshal(raw, &entry); err != nil {
			return err
		}
		e.abandoned[id] = &entry
		return nil
	}); err != nil {
		return err
	}
	if err := read(FieldRequests, func(id string, raw json.RawMessage) error {
		var record RequestRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		e.requests[id] = &record
		return nil
	}); err != nil {
		return err
	}
	return read(FieldInbox, func(id string, raw json.RawMessage) error {
		var row InboxRow
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if row.ID == "" {
			row.ID = id
		}
		e.inbox.put(&row)
		return nil
	})
}

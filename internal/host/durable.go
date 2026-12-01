package host

import (
	"context"
	"slices"

	"github.com/renjiegod/godbot/internal/turns"
)

// durableStore keeps the engine's durable fields (turns.Store) as keyed fields of
// the team, one entity per row, the way the import stored state.json's botInbox,
// requests, works and abandonedWorks.
type durableStore struct{ r *Runtime }

var _ turns.Store = durableStore{}

func (d durableStore) Load(_ context.Context, field string) ([]turns.StoredRow, error) {
	var out []turns.StoredRow
	d.r.read(func(st *teamState) {
		rows := obj(st.fields[field])
		ids := st.order[field]
		for id := range rows {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			if value, ok := rows[id]; ok && value != nil {
				out = append(out, turns.StoredRow{ID: id, Data: mustJSON(value)})
			}
		}
	})
	return out, nil
}

// Save applies the changes and writes them in one transaction. A failed write
// takes the in-memory team back to what is stored.
func (d durableStore) Save(ctx context.Context, changes []turns.StoreChange) error {
	r := d.r
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range changes {
		rows := st(r).objectField(c.Field)
		if c.Data == nil {
			if _, ok := rows[c.ID]; ok {
				delete(rows, c.ID)
				r.st.dropEntity(c.Field, c.ID)
			}
			continue
		}
		var value any
		if err := decode(c.Data, &value); err != nil {
			return err
		}
		rows[c.ID] = value
		r.st.touchEntity(c.Field, c.ID)
	}
	if err := r.saveLocked(ctx); err != nil {
		if reloaded, loadErr := loadState(ctx, r.home); loadErr == nil {
			r.st = reloaded
		}
		return err
	}
	return nil
}

func st(r *Runtime) *teamState { return r.st }

// dropEntity removes an entity of a keyed field.
func (st *teamState) dropEntity(kind, id string) {
	key := [2]string{kind, id}
	delete(st.dirtyEntities, key)
	st.gone[key] = true
	st.order[kind] = slices.DeleteFunc(st.order[kind], func(other string) bool { return other == id })
}

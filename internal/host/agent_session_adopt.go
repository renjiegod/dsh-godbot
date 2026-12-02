package host

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	// A Go-created root has no migration origin. The adoption record gives it
	// the same archive protection even after its roster entry is removed.
	agentSessionRecords = "dshAgentSessions"
	plainAgentRoot      = `coalesce(parent_id,'')='' AND coalesce(json_extract(header,'$.origin'),'')<>'subagent'`
	agentSessionOrigin  = `(origin='import' OR EXISTS(SELECT 1 FROM records WHERE collection=? AND records.id=sessions.id))`
)

func agentSessionHasBotOwner(st *teamState, id string) bool {
	if st.idx.owners[id].Kind != turns.NotTeam || st.bot(id) != nil || st.room(id) != nil {
		return true
	}
	for _, archived := range objects(st.fields["privateArchives"]) {
		if str(archived["id"]) == id || slices.Contains(strs(archived["sessionIds"]), id) {
			return true
		}
	}
	return false
}

// adoptAgentSession associates an existing plain root with the Agent. It
// retains the original session ID, workspace, permissions, bytes and route.
func (r *Runtime) adoptAgentSession(ctx context.Context, agentID, id string) error {
	r.agentSessionsMu.Lock()
	defer r.agentSessionsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.st.entity("agents", agentID)
	if entry == nil {
		return refused("Unknown DSH Agent")
	}
	if id == "" {
		return refused("Unknown DSH Agent session")
	}
	members := strs(entry["sessions"])
	if slices.Contains(members, id) {
		return nil // a repeated adoption returns the original frozen receipt
	}
	if agentSessionHasBotOwner(r.st, id) {
		return refused("Session already belongs to the team")
	}
	for _, other := range r.st.all("agents") {
		if slices.Contains(strs(other["sessions"]), id) {
			return refused("Session already belongs to the team")
		}
	}
	return r.replaceAgentMembersLocked(ctx, agentID, entry, append(members, id), func(tx *store.WriteTx) error {
		var origin string
		err := tx.SessionTx().QueryRowContext(ctx, `SELECT origin FROM sessions
			WHERE id=? AND archived=0 AND `+plainAgentRoot, id).Scan(&origin)
		if errors.Is(err, sql.ErrNoRows) {
			return refused("Unknown DSH Agent session")
		}
		if err != nil || origin == "import" {
			return err
		}
		return tx.PutRecord(agentSessionRecords, id, mustJSON(object{"agentId": agentID}))
	})
}

// replaceAgentMembersLocked commits the membership and its session effect
// together. A failed or canceled transaction leaves the in-memory list intact.
func (r *Runtime) replaceAgentMembersLocked(ctx context.Context, agentID string, entry object, members []string, effect func(*store.WriteTx) error) error {
	previous := entry["sessions"]
	key := [2]string{"agents", agentID}
	wasDirty := r.st.dirtyEntities[key]
	entry["sessions"] = members
	r.st.touchEntity("agents", agentID)
	if err := r.saveLocked(ctx, effect); err != nil {
		entry["sessions"] = previous
		if !wasDirty {
			delete(r.st.dirtyEntities, key)
		}
		return err
	}
	return nil
}

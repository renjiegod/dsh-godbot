package host

import (
	"context"
	"errors"
	"slices"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

func agentArchiveMember(st *teamState, agentID, id string) (object, error) {
	entry := st.entity("agents", agentID)
	if entry == nil {
		return nil, refused("Unknown DSH Agent")
	}
	if id == "" || !slices.Contains(strs(entry["sessions"]), id) || st.idx.owners[id].Kind != turns.NotTeam || st.bot(id) != nil || st.room(id) != nil {
		return nil, refused("Session does not belong to the DSH Agent")
	}
	for _, agent := range st.all("agents") {
		if str(agent["id"]) != agentID && slices.Contains(strs(agent["sessions"]), id) {
			return nil, refused("Session belongs to more than one DSH Agent")
		}
	}
	return entry, nil
}

func (r *Runtime) archiveAgentSession(ctx context.Context, agentID, id string) error {
	var memberErr error
	r.read(func(st *teamState) { _, memberErr = agentArchiveMember(st, agentID, id) })
	if memberErr != nil {
		return memberErr
	}
	err := r.engine.ArchiveIdle(ctx, id, func() error {
		if r.set != nil && r.set.Jobs().Unsettled(id) {
			return refused("Wait for the DSH Agent session's background jobs to finish before archiving it.")
		}
		last, err := r.db.LastTurn(ctx, id)
		if err != nil {
			return err
		}
		if last.Open {
			return refused("Wait for the DSH Agent session to finish before archiving it.")
		}
		return r.commitAgentArchive(ctx, agentID, id)
	})
	if errors.Is(err, session.ErrNotFound) {
		return refused("Unknown DSH Agent session")
	}
	return err
}

// commitAgentArchive holds the roster lock after the engine has excluded new
// input. A failed commit restores in-memory membership even if ctx is canceled.
func (r *Runtime) commitAgentArchive(ctx context.Context, agentID, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, err := agentArchiveMember(r.st, agentID, id)
	if err != nil {
		return err
	}
	previous := entry["sessions"]
	key := [2]string{"agents", agentID}
	wasDirty := r.st.dirtyEntities[key]
	entry["sessions"] = slices.DeleteFunc(strs(previous), func(member string) bool { return member == id })
	r.st.touchEntity("agents", agentID)
	err = r.saveLocked(ctx, func(tx *store.WriteTx) error {
		result, err := tx.SessionTx().ExecContext(ctx, `UPDATE sessions SET archived=1
			WHERE id=? AND origin='import' AND archived=0 AND coalesce(parent_id,'')=''
			AND coalesce(json_extract(header,'$.origin'),'')<>'subagent'`, id)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err == nil && changed != 1 {
			return session.ErrNotFound
		}
		return err
	})
	if err != nil {
		entry["sessions"] = previous
		if !wasDirty {
			delete(r.st.dirtyEntities, key)
		}
	}
	return err
}

// checkArchivedAgentSession keeps a migrated plain session from being reopened
// by raw team or session RPC prompts after its Agent membership is removed.
// Owned Bot and group parts still use their existing routing and restore rules.
func (r *Runtime) checkArchivedAgentSession(ctx context.Context, id string) error {
	if (teamView{r}).Owner(id).Kind != turns.NotTeam {
		return nil
	}
	var archived bool
	err := r.home.Main.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions
		WHERE id=? AND origin='import' AND archived=1 AND coalesce(parent_id,'')=''
		AND coalesce(json_extract(header,'$.origin'),'')<>'subagent')`, id).Scan(&archived)
	if err == nil && archived {
		return refusal{"bot/refused", "This DSH Agent session is archived."}
	}
	return err
}

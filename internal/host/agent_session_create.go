package host

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
)

func (r *Runtime) createAgentSession(ctx context.Context, agentID, workspaceID string) (string, error) {
	r.agentSessionsMu.Lock()
	defer r.agentSessionsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.st.entity("agents", agentID)
	if entry == nil {
		return "", refused("Unknown DSH Agent")
	}
	id, effect, err := r.prepareAgentRootLocked(ctx, agentID, workspaceID)
	if err != nil {
		return "", err
	}
	if err := r.replaceAgentMembersLocked(ctx, agentID, entry, append(strs(entry["sessions"]), id), effect); err != nil {
		return "", err
	}
	return id, nil
}

func (r *Runtime) addAgent(ctx context.Context) (object, error) {
	r.agentSessionsMu.Lock()
	defer r.agentSessionsMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.st
	agents := st.objectField("agents")
	if len(agents) != 0 {
		return nil, refused("The team already has a DSH Agent")
	}
	agentID := r.cfg.NewID()
	id, effect, err := r.prepareAgentRootLocked(ctx, agentID, "")
	if err != nil {
		return nil, err
	}
	entry := object{"id": agentID, "name": "DSH Agent", "createdAt": r.now()}
	agents[agentID] = entry
	priorOrder := st.order["agents"]
	if err := r.replaceAgentMembersLocked(ctx, agentID, entry, []string{id}, effect); err != nil {
		delete(agents, agentID)
		st.order["agents"] = priorOrder
		return nil, err
	}
	return cloneObject(entry), nil
}

// prepareAgentRootLocked selects the registered directory before the write.
// It takes no instruction or permission preset from a team Bot.
func (r *Runtime) prepareAgentRootLocked(ctx context.Context, agentID, requested string) (string, func(*store.WriteTx) error, error) {
	workspaceID, dir, err := r.agentWorkspaceLocked(ctx, requested)
	if err != nil {
		return "", nil, err
	}
	id := "session-" + r.cfg.NewID()
	created := session.Header{ID: id, Cwd: dir, CreatedAt: r.now()}
	return id, func(tx *store.WriteTx) error {
		if err := r.db.CreateInTeamWrite(ctx, tx, created); err != nil {
			return err
		}
		return tx.PutRecord(agentSessionRecords, id, mustJSON(object{"agentId": agentID, "workspaceId": workspaceID}))
	}, nil
}

// The request names a workspace ID. A supplied path is never an instruction
// to open that directory. Unknown IDs select the current team workspace.
func (r *Runtime) agentWorkspaceLocked(ctx context.Context, requested string) (string, string, error) {
	st := r.st
	workspaceID, dir := str(st.fields["workspaceId"]), r.workspaceFolder(st)
	if requested != "" && !filepath.IsAbs(requested) {
		path, registered, err := r.registeredWorkspaceLocked(ctx, requested)
		if err != nil {
			return "", "", err
		}
		if registered {
			workspaceID, dir = requested, path
		}
	}
	path, err := r.openAgentWorkspaceLocked(dir)
	return workspaceID, path, err
}

func (r *Runtime) registeredWorkspaceLocked(ctx context.Context, id string) (string, bool, error) {
	for _, workspace := range objects(obj(r.st.fields["team"])["workspaces"]) {
		if str(workspace["id"]) == id {
			return str(workspace["path"]), true, nil
		}
	}
	raw, err := r.home.ReadStorage(ctx, "workspace")
	if err == nil && raw == nil {
		raw, err = r.home.ReadStorage(ctx, "workspace.json")
	}
	if err != nil || raw == nil {
		return "", false, err
	}
	var storage struct {
		Tables struct {
			Workspaces map[string]struct {
				Path string `json:"path"`
			} `json:"workspaces"`
		} `json:"tables"`
	}
	if err := decode(raw, &storage); err != nil {
		return "", false, err
	}
	workspace, found := storage.Tables.Workspaces[id]
	return workspace.Path, found, nil
}

func (r *Runtime) openAgentWorkspaceLocked(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", refused("The DSH Agent workspace must be an absolute folder.")
	}
	path, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) && filepath.Join(resolvedFolder(filepath.Dir(dir)), filepath.Base(dir)) == r.defaultWorkspaceFolder() {
		path, err = r.makeAgentDefaultWorkspaceLocked()
		if err != nil {
			return "", err
		}
	} else if err != nil {
		return "", refused("The DSH Agent workspace must be an existing folder.")
	}
	return r.checkAgentWorkspaceLocked(path)
}

func (r *Runtime) makeAgentDefaultWorkspaceLocked() (string, error) {
	path := r.defaultWorkspaceFolder()
	if err := r.checkWorkspaceFolder(r.st, path); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir("workspace", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func (r *Runtime) checkAgentWorkspaceLocked(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", refused("The DSH Agent workspace must be an existing folder.")
	}
	return path, r.checkWorkspaceFolder(r.st, path)
}

// New Agent roots use their saved folder even after the team changes its
// default. Old adoption records have no workspace field and keep their
// existing execution route.
func (r *Runtime) agentRootCwd(ctx context.Context, id string) (string, error) {
	var cwd string
	err := r.home.Main.QueryRowContext(ctx, `SELECT sessions.cwd FROM sessions
		JOIN records ON records.id=sessions.id AND records.collection=?
		WHERE sessions.id=? AND typeof(json_extract(records.data,'$.workspaceId'))='text'`, agentSessionRecords, id).Scan(&cwd)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if path, err := filepath.EvalSymlinks(cwd); err != nil || path != cwd {
		return "", refused("The DSH Agent workspace has moved or is no longer available.")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkAgentWorkspaceLocked(cwd)
}

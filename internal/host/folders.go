package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const folderListLimit = 200

// knownFolders is the phone and browser's list of saved working directories.
func (r *Runtime) knownFolders() object {
	var root string
	folders := []object{}
	r.read(func(st *teamState) {
		root = r.workspaceFolder(st)
		seen := map[string]bool{root: true}
		add := func(path, title string) {
			if path != "" && !seen[path] {
				seen[path] = true
				folders = append(folders, object{"path": path, "title": title})
			}
		}
		for _, workspace := range objects(obj(st.fields["team"])["workspaces"]) {
			add(str(workspace["path"]), str(workspace["title"]))
		}
		for _, kind := range []string{"bots", "rooms"} {
			for _, entry := range st.all(kind) {
				if path := str(entry["workDir"]); path != "" {
					add(path, filepath.Base(path))
				}
			}
		}
	})
	present := folders[:0]
	for _, folder := range folders {
		if info, err := os.Stat(str(folder["path"])); err == nil && info.IsDir() {
			present = append(present, folder)
		}
	}
	return object{"team": root, "picker": "browse", "folders": present}
}

func (r *Runtime) workspaceFolder(st *teamState) string {
	return firstString(obj(st.fields["team"])["workDir"], r.cfg.WorkDir)
}

// listFolders reports folders only. The UI opens a listing at the user's home
// or at the directory selected in the previous listing.
func (r *Runtime) listFolders(ctx context.Context, dir string) (object, error) {
	home := r.cfg.UserHome
	if !filepath.IsAbs(home) {
		r.read(func(st *teamState) { home = r.workspaceFolder(st) })
	}
	home = resolvedFolder(home)
	if dir == "" {
		dir = home
	}
	if !filepath.IsAbs(dir) {
		return nil, refused("Give the full path of the folder.")
	}
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, refused("There is no folder at " + dir)
	}
	items, err := os.ReadDir(path)
	if err != nil {
		return nil, refused("Cannot list folders in " + dir)
	}
	crumbs := []object{}
	for part := path; ; part = filepath.Dir(part) {
		crumbs = append(crumbs, object{"path": part, "name": filepath.Base(part)})
		if filepath.Dir(part) == part {
			break
		}
	}
	for i, j := 0, len(crumbs)-1; i < j; i, j = i+1, j-1 {
		crumbs[i], crumbs[j] = crumbs[j], crumbs[i]
	}
	folders := []object{}
	truncated := false
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		child := filepath.Join(path, item.Name())
		if !item.IsDir() {
			if item.Type()&os.ModeSymlink == 0 {
				continue
			}
			if info, err := os.Stat(child); err != nil || !info.IsDir() {
				continue
			}
		}
		if len(folders) == folderListLimit {
			truncated = true
			break
		}
		folders = append(folders, object{"path": child, "name": item.Name(), "hidden": strings.HasPrefix(item.Name(), ".")})
	}
	return object{"path": path, "home": home, "crumbs": crumbs, "entries": folders, "truncated": truncated}, nil
}

// setTeamWorkspace changes the default without moving files or rewriting earlier
// session headers. The executor puts the next turn in the new directory.
func (r *Runtime) setTeamWorkspace(ctx context.Context, input string) (string, error) {
	dir := r.expandFolder(unquote(input))
	if dir == "" || !filepath.IsAbs(dir) {
		return "", refused("Give the full path of the folder.")
	}
	ancestor, rel, err := existingFolderAncestor(dir)
	if err != nil {
		return "", refused("Cannot use " + dir + " as the team workspace.")
	}
	path := filepath.Join(ancestor, rel)
	err = r.change(ctx, func(st *teamState) error {
		if err := r.checkWorkspaceFolder(st, path); err != nil {
			return err
		}
		previous := resolvedFolder(r.workspaceFolder(st))
		root, err := os.OpenRoot(ancestor)
		if err != nil {
			return refused("Cannot open the parent of " + dir)
		}
		defer root.Close()
		if err := root.MkdirAll(rel, 0o700); err != nil {
			return refused("Cannot create the team workspace at " + dir)
		}
		path, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return refused("Cannot use " + dir + " as the team workspace.")
		}
		if err := r.checkWorkspaceFolder(st, path); err != nil {
			return err
		}
		if previous == path {
			return nil
		}
		group := st.objectField("team")
		workspaces := objects(group["workspaces"])
		known := func(path string) string {
			for _, workspace := range workspaces {
				if str(workspace["path"]) == path {
					return str(workspace["id"])
				}
			}
			return ""
		}
		if known(previous) == "" {
			id := firstString(st.fields["workspaceId"])
			if id == "" {
				id = r.cfg.NewID()
			}
			workspaces = append(workspaces, object{"id": id, "path": previous, "title": "Godbot"})
		}
		id := known(path)
		if id == "" {
			id = r.cfg.NewID()
			workspaces = append(workspaces, object{"id": id, "path": path, "title": "Godbot"})
		}
		group["workDir"], group["workspaces"] = path, workspaces
		st.fields["workspaceId"] = id
		st.touch("team")
		st.touch("workspaceId")
		return nil
	})
	return path, err
}

func (r *Runtime) defaultWorkspaceFolder() string {
	return filepath.Join(resolvedFolder(r.home.Dir), "workspace")
}

// Check a resolved workspace path against the working-directory boundaries.
// Only the exact built-in workspace may be under the host's own data home.
func (r *Runtime) checkWorkspaceFolder(st *teamState, path string) error {
	fallback := r.defaultWorkspaceFolder()
	for _, root := range r.folderDataRoots() {
		if folderWithin(root, path) || (path != fallback && folderWithin(path, root)) {
			return refused("The team workspace cannot contain or be inside host data.")
		}
	}
	if name := privateFolderConflict(st, path, ""); name != "" {
		return refused("The team workspace overlaps the working folder of private Bot " + name)
	}
	return nil
}

// existingFolderAncestor resolves the existing part of an absolute path and
// returns the names that MkdirAll still needs to create below it.
func existingFolderAncestor(path string) (string, string, error) {
	for at := path; ; at = filepath.Dir(at) {
		if _, err := os.Lstat(at); err == nil {
			root, err := filepath.EvalSymlinks(at)
			if err != nil {
				return "", "", err
			}
			rel, err := filepath.Rel(at, path)
			return root, rel, err
		} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(at) == at {
			return "", "", err
		}
	}
}

func (r *Runtime) expandFolder(input string) string {
	if input == "~" || strings.HasPrefix(input, "~/") {
		return filepath.Join(r.cfg.UserHome, strings.TrimPrefix(strings.TrimPrefix(input, "~"), "/"))
	}
	return input
}

func (r *Runtime) folderDataRoots() []string {
	roots := []string{r.home.Dir}
	if filepath.IsAbs(r.cfg.UserHome) {
		roots = append(roots, filepath.Join(r.cfg.UserHome, ".dsh"), filepath.Join(r.cfg.UserHome, ".godbot"))
	}
	for _, key := range []string{"GODBOT_USER_DSH_HOME", "DS_BOT_USER_DSH_HOME"} {
		value, _ := r.cfg.LookupEnv(key)
		if path := r.expandFolder(strings.TrimSpace(value)); filepath.IsAbs(path) {
			roots = append(roots, path)
		}
	}
	for i, path := range roots {
		roots[i] = resolvedFolder(path)
	}
	return roots
}

func privateFolderConflict(st *teamState, path, botID string) string {
	for _, entry := range append(st.all("bots"), objects(st.fields["privateArchives"])...) {
		id, dir := str(entry["id"]), str(entry["workDir"])
		if dir == "" || id == botID || (st.bot(id) != nil && !yes(entry["private"])) {
			continue
		}
		private := resolvedFolder(dir)
		if folderWithin(path, private) || folderWithin(private, path) {
			return firstString(entry["name"], id, "private Bot")
		}
	}
	return ""
}

func folderWithin(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func resolvedFolder(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func (r *Runtime) cleanBotFolder(input, botID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cleanWorkFolder(r.st, input, botID)
}

// cleanWorkFolder resolves a Bot or group folder against the same roster that
// owns the private folders. An empty input restores the inherited directory.
func (r *Runtime) cleanWorkFolder(st *teamState, input, botID string) (string, error) {
	input = strings.TrimSpace(input)
	if len(input) >= 2 && (input[0] == '\'' || input[0] == '"') && input[0] == input[len(input)-1] {
		input = input[1 : len(input)-1]
	}
	if input == "" {
		return "", nil
	}
	input = r.expandFolder(input)
	if !filepath.IsAbs(input) {
		return "", refused("Give the full path of the folder.")
	}
	path, err := filepath.EvalSymlinks(input)
	if err != nil {
		return "", refused("There is no folder at " + input)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return "", refused("The working directory must be a folder.")
	}
	teamFolder := resolvedFolder(r.workspaceFolder(st))
	for _, data := range r.folderDataRoots() {
		inTeamWorkspace := teamFolder != data && folderWithin(teamFolder, data) && folderWithin(path, teamFolder)
		if folderWithin(data, path) || (folderWithin(path, data) && !inTeamWorkspace) {
			return "", refused("Bots cannot work in a directory that contains host data.")
		}
	}
	if blockedBy := privateFolderConflict(st, path, botID); blockedBy != "" {
		return "", refused("That path overlaps the working folder of private Bot " + blockedBy)
	}
	if botID != "" && path == teamFolder {
		return "", nil
	}
	return path, nil
}

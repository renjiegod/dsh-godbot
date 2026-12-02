package host

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
)

// knownFolders is the phone and browser's list of saved working directories.
// The standalone host exposes saved directories even without a native picker.
func (r *Runtime) knownFolders() object {
	root := r.workDir(agent.Place{})
	seen := map[string]bool{root: true}
	var paths []string
	r.read(func(st *teamState) {
		for _, kind := range []string{"bots", "rooms"} {
			for _, entry := range st.all(kind) {
				if path := str(entry["workDir"]); path != "" && !seen[path] {
					seen[path] = true
					paths = append(paths, path)
				}
			}
		}
	})
	folders := []object{}
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			folders = append(folders, object{"path": path, "title": filepath.Base(path)})
		}
	}
	return object{"team": root, "picker": nil, "folders": folders}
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
	input = strings.TrimSpace(input)
	if len(input) >= 2 && (input[0] == '\'' || input[0] == '"') && input[0] == input[len(input)-1] {
		input = input[1 : len(input)-1]
	}
	if input == "" {
		return "", nil
	}
	if input == "~" || strings.HasPrefix(input, "~/") {
		input = filepath.Join(r.cfg.UserHome, strings.TrimPrefix(strings.TrimPrefix(input, "~"), "/"))
	}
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
	teamFolder := resolvedFolder(r.workDir(agent.Place{}))
	for _, raw := range []string{r.home.Dir, filepath.Join(r.cfg.UserHome, ".dsh"), filepath.Join(r.cfg.UserHome, ".godbot")} {
		data := resolvedFolder(raw)
		inTeamWorkspace := teamFolder != data && folderWithin(teamFolder, data) && folderWithin(path, teamFolder)
		if folderWithin(data, path) || (folderWithin(path, data) && !inTeamWorkspace) {
			return "", refused("Bots cannot work in a directory that contains host data.")
		}
	}
	var blockedBy string
	r.read(func(st *teamState) {
		entries := append(st.all("bots"), objects(st.fields["privateArchives"])...)
		for _, entry := range entries {
			isLive := st.bot(str(entry["id"])) != nil
			if (isLive && !yes(entry["private"])) || str(entry["id"]) == botID || str(entry["workDir"]) == "" {
				continue
			}
			private := resolvedFolder(str(entry["workDir"]))
			if folderWithin(path, private) || folderWithin(private, path) {
				blockedBy = str(entry["name"])
				return
			}
		}
	})
	if blockedBy != "" {
		return "", refused("That path overlaps the working folder of private Bot " + blockedBy)
	}
	if path == teamFolder {
		return "", nil
	}
	return path, nil
}

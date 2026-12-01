// Package migrate imports a JS Godbot installation into a Go Godbot home.
//
// The source is never written: Snapshot clones the files it needs into
// migration/<time>/source and folds each SQLite database's WAL into its copy, and
// every later step reads only that copy. Import builds the new home in a staging
// directory step by step; each finished step, and each imported session, is a
// checkpoint, so an interrupted import resumes and a repeated one changes nothing.
package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Team directory names: the current one and the one before the rename.
var teamDirNames = []string{"team-workspace", "ds-bot"}

// Source locates one dsh profile's Godbot data.
type Source struct {
	DshHome   string // DSH_HOME, ~/.dsh
	ShareHome string // ~/.local/share/dsh-godbot (sandbox accounts, packages)
	Profile   string // dsh profile, "web"
}

// GodbotDir is <dsh>/godbot/<profile>.
func (s Source) GodbotDir() string { return filepath.Join(s.DshHome, "godbot", s.Profile) }

// TeamDir returns the team directory and its name, preferring the current name.
func (s Source) TeamDir() (string, string, error) {
	for _, name := range teamDirNames {
		dir := filepath.Join(s.GodbotDir(), name)
		if info, err := os.Stat(filepath.Join(dir, "state.json")); err == nil && info.Mode().IsRegular() {
			return dir, name, nil
		}
	}
	return "", "", fmt.Errorf("no Godbot team directory with state.json under %s", s.GodbotDir())
}

// Profile describes one discovered installation.
type Profile struct {
	Profile        string           `json:"profile"`
	TeamDirectory  string           `json:"teamDirectory"`
	Version        string           `json:"version,omitempty"`
	Revision       int64            `json:"revision"`
	Bots           int              `json:"bots"`
	Rooms          int              `json:"rooms"`
	SessionLogs    int              `json:"sessionLogs"`
	Sizes          map[string]int64 `json:"sizes"`
	HostRunning    bool             `json:"hostRunning"`
	RunningReasons []string         `json:"runningReasons,omitempty"`
}

// Discover lists every dsh profile under dshHome that holds Godbot data.
func Discover(dshHome, shareHome string) ([]Profile, error) {
	entries, err := os.ReadDir(filepath.Join(dshHome, "godbot"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Profile
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		src := Source{DshHome: dshHome, ShareHome: shareHome, Profile: entry.Name()}
		teamDir, teamName, err := src.TeamDir()
		if err != nil {
			continue
		}
		profile := Profile{Profile: entry.Name(), TeamDirectory: teamName, Sizes: map[string]int64{}}
		var state struct {
			Revision int64                      `json:"revision"`
			Bots     map[string]json.RawMessage `json:"bots"`
			Rooms    map[string]json.RawMessage `json:"rooms"`
		}
		if data, err := os.ReadFile(filepath.Join(teamDir, "state.json")); err == nil && json.Unmarshal(data, &state) == nil {
			profile.Revision, profile.Bots, profile.Rooms = state.Revision, len(state.Bots), len(state.Rooms)
		}
		if data, err := os.ReadFile(filepath.Join(dshHome, "profiles", src.Profile, "node_modules", "dsh-godbot", "package.json")); err == nil {
			var pkg struct{ Version string }
			if json.Unmarshal(data, &pkg) == nil {
				profile.Version = pkg.Version
			}
		}
		profile.Sizes["teamDirectory"] = treeSize(teamDir, "workspace", "logs")
		for _, name := range []string{"godbot.sqlite3", "godbot.sqlite3-wal"} {
			profile.Sizes["godbot.sqlite3"] += fileSize(filepath.Join(src.GodbotDir(), name))
		}
		logs, size := sessionLogs(filepath.Join(dshHome, "sessions"))
		profile.SessionLogs, profile.Sizes["sessions"] = len(logs), size
		profile.Sizes["attachments"] = treeSize(filepath.Join(dshHome, "attachments", "v1"))
		profile.RunningReasons = hostRunning(teamDir)
		profile.HostRunning = len(profile.RunningReasons) > 0
		out = append(out, profile)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Profile < out[j].Profile })
	return out, nil
}

// hostRunning reports why the JS host looks alive: a state.lock whose holder beat
// within its 60 s staleness window (core/home-lock.js).
func hostRunning(teamDir string) []string {
	var reasons []string
	if info, err := os.Stat(filepath.Join(teamDir, "state.lock")); err == nil && time.Since(info.ModTime()) < 60*time.Second {
		reasons = append(reasons, "state.lock heartbeat "+time.Since(info.ModTime()).Round(time.Second).String()+" ago")
	}
	return reasons
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func treeSize(root string, skip ...string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() && path != root {
			for _, name := range skip {
				if entry.Name() == name && filepath.Dir(path) == root {
					return filepath.SkipDir
				}
			}
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// sessionLogs lists every session.v4 log under a dsh sessions root.
func sessionLogs(root string) ([]string, int64) {
	var logs []string
	var size int64
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "session.v4.jsonl") &&
			(entry.Name() == "session.v4.jsonl" || entry.Name() == "session.v4.jsonl.zstd") {
			logs = append(logs, path)
			if info, err := entry.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	sort.Strings(logs)
	return logs, size
}

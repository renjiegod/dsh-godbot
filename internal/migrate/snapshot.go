package migrate

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

// Snapshot layout under migration/<time>/source.
const (
	snapDsh   = "dsh"
	manifestF = "manifest.json"
)

// ManifestFile is one copied source file.
type ManifestFile struct {
	Path   string `json:"path"` // relative to the snapshot root
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Manifest describes a snapshot.
type Manifest struct {
	Schema        int            `json:"schema"`
	CreatedAt     string         `json:"createdAt"`
	DshHome       string         `json:"dshHome"`
	ShareHome     string         `json:"shareHome"`
	Profile       string         `json:"profile"`
	TeamDirectory string         `json:"teamDirectory"`
	HostRunning   []string       `json:"hostRunning,omitempty"`
	Files         []ManifestFile `json:"files"`
	// SQLite copies whose WAL was folded in: their SHA-256 after folding.
	Folded map[string]string `json:"folded"`
}

// What a snapshot leaves out of the Godbot profile directory.
func skipInGodbotDir(rel string, teamName string) bool {
	base := filepath.Base(rel)
	switch {
	case strings.HasPrefix(base, "godbot-owner.sqlite3"): // the host lock database
		return true
	case strings.HasSuffix(base, "-shm"), strings.HasSuffix(base, "-journal"):
		return true
	case base == "state.lock", base == ".DS_Store":
		return true
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) >= 2 && parts[0] == teamName {
		switch parts[1] {
		case "workspace", "logs": // the team's work folder stays where it is; diagnostics are not migrated
			return true
		case "chat-index.sqlite", "chat-index.sqlite-wal": // rebuilt from session events
			return true
		}
	}
	return false
}

// Snapshot copies what an import reads from src into dir/source and returns its
// manifest. Nothing under src is opened for writing.
func Snapshot(src Source, dir string) (*Manifest, error) {
	teamDir, teamName, err := src.TeamDir()
	if err != nil {
		return nil, err
	}
	root := filepath.Join(dir, "source")
	if _, err := os.Stat(root); err == nil {
		return nil, fmt.Errorf("snapshot %s already exists", root)
	}
	manifest := &Manifest{Schema: 1, CreatedAt: time.Now().UTC().Format(time.RFC3339), DshHome: src.DshHome, ShareHome: src.ShareHome,
		Profile: src.Profile, TeamDirectory: teamName, HostRunning: hostRunning(teamDir), Folded: map[string]string{}}
	add := func(from, rel string) error {
		file, err := copyFile(from, filepath.Join(root, rel))
		if err != nil {
			return err
		}
		file.Path = filepath.ToSlash(rel)
		manifest.Files = append(manifest.Files, file)
		return nil
	}
	walk := func(base, relBase string, skip func(rel string) bool) error {
		return filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && path == base {
					return filepath.SkipAll
				}
				return err
			}
			rel, _ := filepath.Rel(base, path)
			if rel != "." && skip != nil && skip(rel) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			return add(path, filepath.Join(relBase, rel))
		})
	}
	godbotRel := filepath.Join(snapDsh, "godbot", src.Profile)
	if err := walk(src.GodbotDir(), godbotRel, func(rel string) bool { return skipInGodbotDir(rel, teamName) }); err != nil {
		return nil, err
	}
	logs, _ := sessionLogs(filepath.Join(src.DshHome, "sessions"))
	for _, log := range logs {
		rel, _ := filepath.Rel(src.DshHome, log)
		if err := add(log, filepath.Join(snapDsh, rel)); err != nil {
			return nil, err
		}
	}
	if err := walk(filepath.Join(src.DshHome, "attachments", "v1"), filepath.Join(snapDsh, "attachments", "v1"), nil); err != nil {
		return nil, err
	}
	for _, rel := range []string{"storages/workspace.json", "storages/schedule.json", ".credentials.yaml",
		filepath.Join("profiles", src.Profile, "cordis.patch.yml"),
		filepath.Join("profiles", src.Profile, "node_modules", "dsh-godbot", "package.json")} {
		from := filepath.Join(src.DshHome, rel)
		if _, err := os.Stat(from); err == nil {
			if err := add(from, filepath.Join(snapDsh, rel)); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	// Fold each copied database's WAL into the copy, so later steps read one file.
	for _, file := range manifest.Files {
		if !strings.HasSuffix(file.Path, ".sqlite3") && !strings.HasSuffix(file.Path, ".sqlite") {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(file.Path))
		sum, err := foldWAL(path)
		if err != nil {
			return nil, fmt.Errorf("fold WAL of %s: %w", file.Path, err)
		}
		manifest.Folded[file.Path] = sum
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, manifestF), append(data, '\n'), 0o600); err != nil {
		return nil, err
	}
	return manifest, nil
}

// copyFile clones or copies one file, creating parent directories, and hashes it.
func copyFile(from, to string) (ManifestFile, error) {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return ManifestFile{}, err
	}
	if !cloneFile(from, to) {
		in, err := os.Open(from)
		if err != nil {
			return ManifestFile{}, err
		}
		out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			in.Close()
			return ManifestFile{}, err
		}
		_, err = io.Copy(out, in)
		in.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return ManifestFile{}, err
		}
	}
	sum, size, err := hashFile(to)
	return ManifestFile{Bytes: size, SHA256: sum}, err
}

func hashFile(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	return hex.EncodeToString(hash.Sum(nil)), size, err
}

// foldWAL checkpoints a copied database's -wal into it and drops the sidecars.
func foldWAL(path string) (string, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return "", err
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err == nil {
		_, err = db.Exec("PRAGMA journal_mode=DELETE")
		if err != nil {
			db.Close()
			return "", err
		}
	}
	var check string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		db.Close()
		return "", fmt.Errorf("integrity check: %v %s", err, check)
	}
	if err := db.Close(); err != nil {
		return "", err
	}
	for _, sidecar := range []string{"-wal", "-shm"} {
		os.Remove(path + sidecar)
	}
	sum, _, err := hashFile(path)
	return sum, err
}

// ReadManifest loads dir/manifest.json.
func ReadManifest(dir string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, manifestF))
	if err != nil {
		return nil, err
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// keep the store import for the SQLite driver registration.
var _ = store.MainDB

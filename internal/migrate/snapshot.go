package migrate

import (
	"context"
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
	// Per folded database, each table's row count and content digest, read through
	// the WAL before folding and found identical in the folded file.
	FoldedTables map[string]map[string]TableDigest `json:"foldedTables,omitempty"`
}

// TableDigest is a table's row count and the SHA-256 of its rows in a stable order.
type TableDigest struct {
	Rows   int    `json:"rows"`
	SHA256 string `json:"sha256"`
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
		if strings.HasPrefix(base, "."+bridgeReadingsFile+".") && strings.HasSuffix(base, ".tmp") {
			return true // an interrupted bridge export was never committed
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
		sum, tables, err := foldWAL(path)
		if err != nil {
			return nil, fmt.Errorf("fold WAL of %s: %w", file.Path, err)
		}
		manifest.Folded[file.Path] = sum
		if manifest.FoldedTables == nil {
			manifest.FoldedTables = map[string]map[string]TableDigest{}
		}
		manifest.FoldedTables[file.Path] = tables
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
	// The copy is the snapshot's own: writable by its owner only, whatever the
	// source's mode (a clone keeps it, and a read-only copy could not be folded).
	if err := os.Chmod(to, 0o600); err != nil {
		return ManifestFile{}, err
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

// foldWAL checkpoints a copied database's -wal into it, switches the copy to a
// rollback journal and drops the sidecars. Every step must succeed: a WAL that was
// not checkpointed completely is never deleted, since it holds committed rows.
func foldWAL(path string) (string, map[string]TableDigest, error) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return "", nil, err
	}
	db.SetMaxOpenConns(1)
	var before map[string]TableDigest
	fold := func() error {
		// What the copy holds with its WAL: every committed row.
		var err error
		if before, err = databaseDigests(ctx, db); err != nil {
			return fmt.Errorf("read through the WAL: %w", err)
		}
		if foldHook != nil {
			if err := foldHook(db); err != nil {
				return err
			}
		}
		var busy, logFrames, checkpointed int
		if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
			return fmt.Errorf("checkpoint: %w", err)
		}
		if busy != 0 || logFrames != checkpointed {
			return fmt.Errorf("checkpoint incomplete (busy %d, %d of %d frames)", busy, checkpointed, logFrames)
		}
		var mode string
		if err := db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
			return fmt.Errorf("journal mode: %w", err)
		}
		if mode != "delete" {
			return fmt.Errorf("journal mode stayed %q", mode)
		}
		var check string
		if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
			return fmt.Errorf("integrity check: %v %s", err, check)
		}
		return nil
	}
	if err := fold(); err != nil {
		db.Close()
		return "", nil, err
	}
	if err := db.Close(); err != nil {
		return "", nil, err
	}
	for _, sidecar := range []string{"-wal", "-shm"} {
		if info, err := os.Stat(path + sidecar); err == nil && sidecar == "-wal" && info.Size() != 0 {
			return "", nil, fmt.Errorf("%s-wal still holds %d bytes after the checkpoint", filepath.Base(path), info.Size())
		}
		os.Remove(path + sidecar)
	}
	if mode, err := journalHeader(path); err != nil || mode != rollbackJournal {
		return "", nil, fmt.Errorf("%s is not in rollback-journal mode after folding (%v)", filepath.Base(path), err)
	}
	// The folded file alone, read as imports read it, must hold the same rows.
	folded, err := sql.Open("sqlite", snapshotDSN(path))
	if err != nil {
		return "", nil, err
	}
	after, err := databaseDigests(ctx, folded)
	folded.Close()
	if err != nil {
		return "", nil, err
	}
	for _, table := range sortedTableNames(before, after) {
		if before[table] != after[table] {
			return "", nil, fmt.Errorf("table %s: %d rows before folding, %d after, or different content", table, before[table].Rows, after[table].Rows)
		}
	}
	sum, _, err := hashFile(path)
	return sum, before, err
}

// foldHook lets a test change a copy between reading it and folding it.
var foldHook func(*sql.DB) error

// databaseDigests digests every table of a database, row by row in a stable order.
func databaseDigests(ctx context.Context, db *sql.DB) (map[string]TableDigest, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	rows.Close()
	out := map[string]TableDigest{}
	for _, name := range names {
		columns, err := tableColumns(ctx, db, name)
		if err != nil {
			return nil, err
		}
		quoted := make([]string, len(columns))
		for i, column := range columns {
			quoted[i] = fmt.Sprintf("%q", column)
		}
		sum, n, err := tableDigest(ctx, db, name, quoted)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", name, err)
		}
		out[name] = TableDigest{Rows: n, SHA256: sum}
	}
	return out, nil
}

func sortedTableNames(maps ...map[string]TableDigest) []string {
	seen := map[string]bool{}
	var names []string
	for _, m := range maps {
		for name := range m {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

const rollbackJournal = 1 // file header bytes 18 and 19: 1 rollback journal, 2 WAL

// journalHeader reads a database file's journal-mode bytes (both must agree).
func journalHeader(path string) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	header := make([]byte, 20)
	if _, err := io.ReadFull(file, header); err != nil {
		return 0, err
	}
	if header[18] != header[19] {
		return 0, fmt.Errorf("header versions differ: %d %d", header[18], header[19])
	}
	return int(header[18]), nil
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

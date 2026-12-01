package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/store"
)

// A Godbot home is the import of exactly one snapshot. Its meta row sourceManifest
// holds the SHA-256 of that snapshot's manifest.json, written before the first step:
// every checkpoint in the home (finished steps, imported sessions) is then evidence
// about that snapshot only, and an import or verify against another snapshot is
// refused instead of resuming from, or vouching for, checkpoints it did not make.
const metaSourceManifest = "sourceManifest"

// ErrOtherSource: the home holds (part of) an import of a different snapshot, or
// data whose snapshot it cannot name.
var ErrOtherSource = errors.New("the home belongs to another snapshot")

// ErrHomeBusy: another import holds the home.
var ErrHomeBusy = errors.New("another import is running on this home")

const lockFile = "import.lock"

// preflight runs before an import writes anything, to the home or to the vault:
// the snapshot must still match its manifest, no other import may hold the home,
// and a home that already has a database must belong to this snapshot (read
// without opening it for writing, so no schema migration or backup runs first).
// It returns the lock's release.
func preflight(ctx context.Context, migrationDir, homeDir string, manifest *Manifest, digest string) (func(), error) {
	if problems, err := snapshotChanges(migrationDir, manifest); err != nil {
		return nil, err
	} else if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %d files differ from the manifest (first: %s)", ErrSnapshotChanged, len(problems), problems[0])
	}
	// Refuse a foreign home before touching it, not even with a lock file.
	if err := existingBinding(ctx, homeDir, digest); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return nil, err
	}
	release, err := lockHome(filepath.Join(homeDir, lockFile))
	if err != nil {
		return nil, err
	}
	// Again under the lock: another import may have bound the home in between.
	if err := existingBinding(ctx, homeDir, digest); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// existingBinding checks the binding of an existing home read-only.
func existingBinding(ctx context.Context, homeDir, digest string) error {
	path := filepath.Join(homeDir, store.MainDB)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// No database yet: a new home, or one whose import stopped before creating
		// it (only the lock file). Any other content is not ours to write into.
		entries, err := os.ReadDir(homeDir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != lockFile {
				return fmt.Errorf("%w: the directory is not empty and holds no Godbot import; import into a new --home", ErrOtherSource)
			}
		}
		return nil
	} else if err != nil {
		return err
	}
	// Without a -wal file the main file holds every commit and immutable=1 reads it
	// without touching anything. With one (a killed run), reading through it would
	// still update the -shm index, so read a clone of the database and its WAL.
	mode := "immutable=1"
	if _, err := os.Stat(path + "-wal"); err == nil {
		tmp, err := os.MkdirTemp("", "godbot-binding-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		for _, suffix := range []string{"", "-wal"} {
			if _, err := copyFile(path+suffix, filepath.Join(tmp, store.MainDB+suffix)); err != nil {
				return err
			}
		}
		path, mode = filepath.Join(tmp, store.MainDB), "mode=ro"
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+mode)
	if err != nil {
		return err
	}
	defer db.Close()
	var bound string
	err = db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaSourceManifest).Scan(&bound)
	switch {
	case err == nil && bound == digest:
		return nil
	case err == nil:
		return fmt.Errorf("%w: it was imported from snapshot %s, this one is %s; import into a new --home", ErrOtherSource, short(bound), short(digest))
	case errors.Is(err, sql.ErrNoRows):
		// A database the import created but had not bound yet is empty; anything
		// else is data of unknown origin.
		var n int
		if err := db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM import_steps) + (SELECT count(*) FROM sessions) + (SELECT count(*) FROM entities) + (SELECT count(*) FROM team_fields)").Scan(&n); err != nil || n > 0 {
			return fmt.Errorf("%w: it already holds data but names no snapshot; import into a new --home", ErrOtherSource)
		}
		return nil
	default:
		return fmt.Errorf("%w: its database is not a Godbot import (%v); import into a new --home", ErrOtherSource, err)
	}
}

// ErrSnapshotChanged: the snapshot's files no longer match its manifest.
var ErrSnapshotChanged = errors.New("the snapshot changed after it was taken")

// manifestDigest is the SHA-256 of migrationDir/manifest.json, as stored.
func manifestDigest(migrationDir string) (string, error) {
	sum, _, err := hashFile(filepath.Join(migrationDir, manifestF))
	return sum, err
}

// homeSource reads the snapshot a home is bound to, and whether it holds any import
// data at all.
func homeSource(ctx context.Context, home *store.Home) (bound string, used bool, err error) {
	err = home.Main.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", metaSourceManifest).Scan(&bound)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var n int
	if err := home.Main.QueryRowContext(ctx,
		"SELECT (SELECT count(*) FROM import_steps) + (SELECT count(*) FROM sessions) + (SELECT count(*) FROM entities) + (SELECT count(*) FROM team_fields)").Scan(&n); err != nil {
		return "", false, err
	}
	return bound, n > 0, nil
}

// bindSource ties an empty home to digest, or checks an existing binding.
func bindSource(ctx context.Context, home *store.Home, digest string) error {
	bound, used, err := homeSource(ctx, home)
	if err != nil {
		return err
	}
	switch {
	case bound == digest:
		return nil
	case bound != "":
		return fmt.Errorf("%w: it was imported from snapshot %s, this one is %s; import into a new --home", ErrOtherSource, short(bound), short(digest))
	case used:
		return fmt.Errorf("%w: it already holds import data but names no snapshot; import into a new --home", ErrOtherSource)
	}
	_, err = home.Main.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES (?, ?)", metaSourceManifest, digest)
	return err // a concurrent binder (impossible under the lock) fails on the key
}

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// snapshotChanges rehashes every snapshot file against the manifest. A copied
// database is compared with its digest after its WAL was folded in; the WAL sidecar
// it absorbed is gone by design.
func snapshotChanges(migrationDir string, manifest *Manifest) ([]string, error) {
	root := filepath.Join(migrationDir, "source")
	type result struct {
		path, problem string
		err           error
	}
	jobs := make(chan ManifestFile)
	results := make(chan result)
	var wg sync.WaitGroup
	for range max(2, runtime.NumCPU()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for file := range jobs {
				want := file.SHA256
				if folded, ok := manifest.Folded[file.Path]; ok {
					want = folded
				}
				path := filepath.Join(root, filepath.FromSlash(file.Path))
				if foldedSidecar(manifest, file.Path) {
					// Folded away when the snapshot was taken. SQLite may leave an
					// empty -wal (and its -shm index) behind when it opens the copy;
					// a -wal with content would change the database, so it counts.
					if problem := sidecarProblem(path); problem != "" {
						results <- result{path: file.Path, problem: problem}
					}
					continue
				}
				if _, folded := manifest.Folded[file.Path]; folded {
					if mode, err := journalHeader(path); err == nil && mode != rollbackJournal {
						results <- result{path: file.Path, problem: "was not folded when the snapshot was taken (WAL mode); its WAL commits may be missing, take a new snapshot"}
						continue
					}
				}
				sum, _, err := hashFile(path)
				switch {
				case errors.Is(err, os.ErrNotExist):
					results <- result{path: file.Path, problem: "missing"}
				case err != nil:
					results <- result{err: err}
				case sum != want:
					results <- result{path: file.Path, problem: "changed"}
				}
			}
		}()
	}
	go func() {
		for _, file := range manifest.Files {
			jobs <- file
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	var problems []string
	var first error
	// The other direction: everything under source/ must be in the manifest, since
	// the import walks directories (attachments, ledgers, trees) and would take an
	// added file along. The only extra entries allowed are a folded database's
	// sidecars, absent or empty as above (SQLite may leave them when it opens it).
	listed := map[string]bool{}
	for _, file := range manifest.Files {
		listed[file.Path] = true
	}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if listed[rel] {
			return nil
		}
		switch {
		case !entry.Type().IsRegular():
			problems = append(problems, rel+": not in the manifest (not a regular file)")
		case foldedSidecar(manifest, rel):
			if problem := sidecarProblem(path); problem != "" {
				problems = append(problems, rel+": "+problem)
			}
		default:
			problems = append(problems, rel+": not in the manifest")
		}
		return nil
	})
	if err != nil {
		first = err
	}
	for r := range results {
		if r.err != nil && first == nil {
			first = r.err
		} else if r.err == nil {
			problems = append(problems, r.path+": "+r.problem)
		}
	}
	return problems, first
}

// sidecarProblem: a folded database's sidecar may be absent or empty.
func sidecarProblem(path string) string {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ""
	case err != nil:
		return err.Error()
	case strings.HasSuffix(path, "-wal") && info.Size() != 0:
		return fmt.Sprintf("a WAL with %d bytes appeared after the snapshot", info.Size())
	}
	return ""
}

func foldedSidecar(manifest *Manifest, path string) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if base, ok := strings.CutSuffix(path, suffix); ok {
			if _, folded := manifest.Folded[base]; folded {
				return true
			}
		}
	}
	return false
}

// snapshotDSN opens a snapshot database for reading without creating sidecars.
func snapshotDSN(path string) string {
	return "file:" + path + "?mode=ro&immutable=1"
}

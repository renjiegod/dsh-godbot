package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	return err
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
				sum, _, err := hashFile(filepath.Join(root, filepath.FromSlash(file.Path)))
				switch {
				case errors.Is(err, os.ErrNotExist) && foldedSidecar(manifest, file.Path):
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
	for r := range results {
		if r.err != nil && first == nil {
			first = r.err
		} else if r.err == nil {
			problems = append(problems, r.path+": "+r.problem)
		}
	}
	return problems, first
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

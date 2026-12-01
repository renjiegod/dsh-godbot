package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/session/v4log"
	"github.com/renjiegod/godbot/internal/store"
)

// The P0.6 fixtures: synthetic installations of 0.1.0, 0.2.70 and 0.2.71.
func fixture(t *testing.T, version string) (Source, map[string]any) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "test", "fixtures", "go-migration", version))
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	data, err := os.ReadFile(filepath.Join(root, "fixture-meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(data, &meta)
	return Source{DshHome: filepath.Join(root, "dsh"), ShareHome: filepath.Join(root, "home", ".local", "share", "dsh-godbot"), Profile: "web"}, meta
}

// treeDigest hashes every file under root: the source must not change.
func treeDigest(t *testing.T, root string) string {
	t.Helper()
	hash := sha256.New()
	var paths []string
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, path)
		}
		return nil
	})
	sort.Strings(paths)
	for _, path := range paths {
		data, _ := os.ReadFile(path)
		info, _ := os.Lstat(path)
		hash.Write([]byte(path + "\x00" + info.Mode().String() + "\x00"))
		hash.Write(data)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func run(t *testing.T, src Source) (dir, home string, vault *FileVault, report *Report) {
	t.Helper()
	dir = t.TempDir()
	if _, err := Snapshot(src, filepath.Join(dir, "migration")); err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(dir, "home")
	vault = &FileVault{Path: filepath.Join(dir, "vault.json")}
	report, err := Import(context.Background(), filepath.Join(dir, "migration"), home, Options{Vault: vault})
	if err != nil {
		t.Fatalf("import: %v (report %+v)", err, report)
	}
	return dir, home, vault, report
}

func TestImportEachFixtureVersion(t *testing.T) {
	for _, version := range []string{"v0.1.0", "v0.2.70", "v0.2.71"} {
		t.Run(version, func(t *testing.T) {
			src, meta := fixture(t, version)
			before := treeDigest(t, filepath.Dir(src.DshHome))
			dir, home, vault, report := run(t, src)
			if after := treeDigest(t, filepath.Dir(src.DshHome)); after != before {
				t.Fatal("the import wrote to its source")
			}
			expect := meta["expectedCounts"].(map[string]any)
			if got, want := report.Entities["bots"], int(expect["bots"].(float64)); got != want {
				t.Errorf("bots %d, want %d", got, want)
			}
			if got, want := report.Entities["rooms"], int(expect["rooms"].(float64)); got != want {
				t.Errorf("rooms %d, want %d", got, want)
			}
			if got, want := report.SessionsImported, int(expect["godbotSessions"].(float64)); got != want {
				t.Errorf("Godbot sessions %d, want %d", got, want)
			}
			if got, want := report.SessionsUnrelated, int(expect["nonGodbotSessions"].(float64)); got != want {
				t.Errorf("unrelated sessions %d, want %d", got, want)
			}
			if report.SourceVersion != meta["version"] {
				t.Errorf("source version %q", report.SourceVersion)
			}
			if len(report.ParseFailures) != 0 {
				t.Errorf("parse failures: %v", report.ParseFailures)
			}
			board := 0
			for table := range report.Tables {
				if strings.HasPrefix(table, "board_") && report.Tables[table] >= 0 {
					board++
				}
			}
			if want := int(expect["boardTables"].(float64)); want > 0 && board != want {
				t.Errorf("board tables copied %d, want %d", board, want)
			}
			verification, err := Verify(context.Background(), filepath.Join(dir, "migration"), home, vault, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(verification.Blocking) != 0 {
				t.Fatalf("blocking: %v", verification.Blocking)
			}
			if verification.Checks["sampledSessions"] != report.SessionsImported {
				t.Errorf("sampled %d of %d sessions", verification.Checks["sampledSessions"], report.SessionsImported)
			}
			// No secret value reached the database.
			assertNoSecretInDB(t, home, vault)
		})
	}
}

// assertNoSecretInDB scans every text value in godbot.db for the vault's values.
func assertNoSecretInDB(t *testing.T, home string, vault *FileVault) {
	t.Helper()
	data, err := os.ReadFile(vault.Path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var items map[string]string
	json.Unmarshal(data, &items)
	db, err := os.ReadFile(filepath.Join(home, store.MainDB))
	if err != nil {
		t.Fatal(err)
	}
	wal, _ := os.ReadFile(filepath.Join(home, store.MainDB+"-wal"))
	for item, value := range items {
		if len(value) < 8 {
			continue
		}
		if strings.Contains(string(db), value) || strings.Contains(string(wal), value) {
			t.Errorf("vault item %s's value is in godbot.db", item)
		}
	}
	if len(items) == 0 {
		t.Log("no vault items")
	}
}

func TestInterruptedImportResumes(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	dir := t.TempDir()
	migration := filepath.Join(dir, "migration")
	if _, err := Snapshot(src, migration); err != nil {
		t.Fatal(err)
	}
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	home := filepath.Join(dir, "home")
	// Crash in the middle of the sessions.
	stops := 0
	_, err := Import(context.Background(), migration, home, Options{Vault: vault, Interrupt: func(step string, n int) bool {
		if step == "session" && n == 5 {
			stops++
			return true
		}
		return false
	}})
	if !errors.Is(err, ErrInterrupted) || stops != 1 {
		t.Fatalf("expected an interruption, got %v (stops %d)", err, stops)
	}
	if v, _ := Verify(context.Background(), migration, home, vault, 1); len(v.Blocking) == 0 {
		t.Fatal("an interrupted import must not verify")
	}
	report, err := Import(context.Background(), migration, home, Options{Vault: vault})
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionsSkipped == 0 || report.SessionsImported == 0 {
		t.Fatalf("resume should skip the imported sessions and import the rest: %+v", report)
	}
	if len(report.StepsSkipped) != 9 {
		t.Fatalf("finished steps should be skipped on resume: %v", report.StepsSkipped)
	}
	v, err := Verify(context.Background(), migration, home, vault, 1)
	if err != nil || len(v.Blocking) != 0 {
		t.Fatalf("resumed import: %v %v", err, v.Blocking)
	}
}

func TestRepeatedImportIsIdentical(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	// Two snapshots of one source differ only in createdAt (and so in their
	// manifest digest, which each home records as its binding): the imported
	// content is the same, whether or not the snapshots straddle a second.
	dirA, homeA, _, _ := run(t, src)
	dirB, homeB, _, _ := run(t, src)
	a := logicalDump(t, homeA)
	b := logicalDump(t, homeB)
	if a != b {
		t.Fatal("two imports of the same source differ")
	}
	for _, c := range []struct{ dir, home string }{{dirA, homeA}, {dirB, homeB}} {
		want, _ := manifestDigest(filepath.Join(c.dir, "migration"))
		h, _ := store.OpenHome(context.Background(), c.home)
		bound, _, _ := homeSource(context.Background(), h)
		h.Close()
		if bound != want {
			t.Fatalf("home bound to %q, its snapshot is %q", bound, want)
		}
	}
	// Running the import again over a finished home changes nothing either.
	dir := t.TempDir()
	migration := filepath.Join(dir, "migration")
	Snapshot(src, migration)
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	home := filepath.Join(dir, "home")
	Import(context.Background(), migration, home, Options{Vault: vault})
	first := logicalDump(t, home)
	report, err := Import(context.Background(), migration, home, Options{Vault: vault})
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionsImported != 0 || logicalDump(t, home) != first {
		t.Fatalf("a repeated import changed the home: %+v", report)
	}
}

// logicalDump renders godbot.db and history.db content without import-run details.
func logicalDump(t *testing.T, home string) string {
	t.Helper()
	ctx := context.Background()
	h, err := store.OpenHome(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var out strings.Builder
	for _, db := range []*sql.DB{h.Main, h.History} {
		rows, _ := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT IN ('import_steps') AND name NOT LIKE 'sqlite_%' ORDER BY name")
		var tables []string
		for rows.Next() {
			var name string
			rows.Scan(&name)
			tables = append(tables, name)
		}
		rows.Close()
		for _, table := range tables {
			if table == "meta" {
				// Everything but the binding, which names the snapshot (its digest
				// covers createdAt) rather than the imported content.
				rows, _ := db.QueryContext(ctx, "SELECT key, value FROM meta WHERE key <> ? ORDER BY key", metaSourceManifest)
				for rows.Next() {
					var key, value string
					rows.Scan(&key, &value)
					fmt.Fprintf(&out, "meta %s=%s\n", key, value)
				}
				rows.Close()
				continue
			}
			cols, _ := tableColumns(ctx, db, table)
			quoted := make([]string, len(cols))
			for i, c := range cols {
				quoted[i] = `"` + c + `"`
			}
			digest, n, err := tableDigest(ctx, db, table, quoted)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %s %d\n", table, digest, n)
		}
	}
	return out.String()
}

func TestVerifyCatchesDamage(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	cases := map[string]string{
		"a deleted Bot":               "DELETE FROM entities WHERE kind = 'bots' AND id IN (SELECT id FROM entities WHERE kind = 'bots' LIMIT 1)",
		"a changed team field":        "UPDATE team_fields SET value = '\"changed\"' WHERE name = 'workspaceId'",
		"a lost event":                "DELETE FROM session_events WHERE (session_id, seq) IN (SELECT session_id, max(seq) FROM session_events GROUP BY session_id LIMIT 1)",
		"an edited event":             "UPDATE session_events SET line = json_set(line, '$.time', 1) WHERE (session_id, seq) IN (SELECT session_id, min(seq) FROM session_events GROUP BY session_id)",
		"a lost board card":           "DELETE FROM board_cards WHERE rowid IN (SELECT rowid FROM board_cards LIMIT 1)",
		"an edited record":            "UPDATE records SET data = json_set(data, '$.x', 1) WHERE rowid IN (SELECT rowid FROM records LIMIT 1)",
		"a lost usage call":           "DELETE FROM calls WHERE rowid IN (SELECT rowid FROM calls LIMIT 1)",
		"a changed settings document": "UPDATE settings SET data = '{}' WHERE name = 'phone'",
		"an unfinished import":        "DELETE FROM meta WHERE key = 'importComplete'",
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			dir, home, vault, _ := run(t, src)
			h, err := store.OpenHome(ctx, home)
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.Main.Exec(damage)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := result.RowsAffected(); n == 0 {
				t.Fatalf("the damage changed nothing: %s", damage)
			}
			h.Close()
			v, err := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(v.Blocking) == 0 {
				t.Fatalf("verify missed %s", name)
			}
		})
	}
	t.Run("a changed attachment", func(t *testing.T) {
		dir, home, vault, _ := run(t, src)
		var victim string
		filepath.WalkDir(filepath.Join(home, store.FilesDir), func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() && victim == "" {
				victim = path
			}
			return nil
		})
		os.WriteFile(victim, []byte("tampered"), 0o600)
		v, _ := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1)
		if len(v.Blocking) == 0 {
			t.Fatal("verify missed a changed attachment")
		}
	})
	t.Run("a missing vault item", func(t *testing.T) {
		dir, home, _, _ := run(t, src)
		empty := &FileVault{Path: filepath.Join(dir, "empty.json")}
		v, _ := Verify(ctx, filepath.Join(dir, "migration"), home, empty, 1)
		if len(v.Blocking) == 0 {
			t.Fatal("verify missed credentials absent from the vault")
		}
	})
}

func TestCorruptSessionLogStopsTheImport(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	dir := t.TempDir()
	migration := filepath.Join(dir, "migration")
	manifest, err := Snapshot(src, migration)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range manifest.Files {
		if strings.HasSuffix(file.Path, ".zstd") {
			// Garbage where the second frame starts: dsh refuses an invalid frame magic.
			path := filepath.Join(migration, "source", filepath.FromSlash(file.Path))
			data, _ := os.ReadFile(path)
			starts, err := v4log.FrameStarts(data)
			if err != nil || len(starts) < 2 {
				t.Fatalf("fixture log has %d frames: %v", len(starts), err)
			}
			copy(data[starts[1]:], []byte("XXXX"))
			os.WriteFile(path, data, 0o600)
			break
		}
	}
	reseal(t, migration) // as if the source log itself were corrupt
	report, err := Import(context.Background(), migration, filepath.Join(dir, "home"), Options{Vault: &FileVault{Path: filepath.Join(dir, "v.json")}})
	if err == nil || len(report.ParseFailures) != 1 {
		t.Fatalf("a corrupt log must stop the import: %v %v", err, report.ParseFailures)
	}
}

// editJSON rewrites one snapshot JSON file.
func editJSON(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc)
	data, _ = json.Marshal(doc)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// reseal rewrites a snapshot's manifest after a test edited its files, as if the
// source had held the edited files when the snapshot was taken.
func reseal(t *testing.T, migration string) {
	t.Helper()
	manifest, err := ReadManifest(migration)
	if err != nil {
		t.Fatal(err)
	}
	for i, file := range manifest.Files {
		sum, size, err := hashFile(filepath.Join(migration, "source", filepath.FromSlash(file.Path)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, folded := manifest.Folded[file.Path]; folded {
			manifest.Folded[file.Path] = sum
		} else {
			manifest.Files[i].SHA256, manifest.Files[i].Bytes = sum, size
		}
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(migration, manifestF), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The v0.2.71 fixture's one unrelated session is archived in dsh and has no CLI binding.
const unrelated0271 = "session-3e4bd061-9fb7-4892-8192-b231fa677d12"

func importedSession(t *testing.T, home, id string) (store.SessionHeader, bool) {
	t.Helper()
	h, err := store.OpenHome(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var header store.SessionHeader
	found := false
	h.Read(context.Background(), func(tx *store.ReadTx) error {
		var err error
		header, err = tx.Session(id)
		found = err == nil
		return nil
	})
	return header, found
}

func TestArchivedCLISessionsBelongToTheTeam(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	cases := []struct {
		name          string
		bind, archive bool
		imported      bool
	}{
		{"archived only (dsh's)", false, true, false},
		{"archived and bound to a CLI session", true, true, true},
		{"bound but not archived", true, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			migration := filepath.Join(dir, "migration")
			if _, err := Snapshot(src, migration); err != nil {
				t.Fatal(err)
			}
			snap := filepath.Join(migration, "source", "dsh")
			editJSON(t, filepath.Join(snap, "godbot", "web", "team-workspace", "state.json"), func(state map[string]any) {
				if c.bind {
					sessions := state["localAgents"].(map[string]any)["sessions"].(map[string]any)
					sessions[unrelated0271] = map[string]any{"route": "local-codex-cli", "cliSessionId": "fixture-cli-thread", "cwd": "/fixtures/godbot-migration/v0.2.71/unrelated"}
				}
			})
			editJSON(t, filepath.Join(snap, "storages", "workspace.json"), func(doc map[string]any) {
				global := doc["global"].(map[string]any)
				var kept []any
				for _, id := range global["archivedSessionIds"].([]any) {
					if id != unrelated0271 || c.archive {
						kept = append(kept, id)
					}
				}
				global["archivedSessionIds"] = kept
			})
			reseal(t, migration)
			vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
			home := filepath.Join(dir, "home")
			report, err := Import(ctx, migration, home, Options{Vault: vault})
			if err != nil {
				t.Fatal(err)
			}
			header, found := importedSession(t, home, unrelated0271)
			if found != c.imported {
				t.Fatalf("imported %v, want %v (reasons %v)", found, c.imported, report.SessionReasons)
			}
			if found && (header.Reason != "archivedCLI" || !header.Archived) {
				t.Fatalf("reason %q archived %v", header.Reason, header.Archived)
			}
			if c.imported && report.SessionReasons["archivedCLI"] != 1 {
				t.Fatalf("reasons %v", report.SessionReasons)
			}
			// The binding itself is kept with the team state.
			h, _ := store.OpenHome(ctx, home)
			var binding string
			h.Main.QueryRow("SELECT json_extract(data, '$.\"" + unrelated0271 + "\".cliSessionId') FROM entities WHERE kind = 'localAgents' AND id = 'sessions'").Scan(&binding)
			h.Close()
			if c.bind && binding != "fixture-cli-thread" {
				t.Fatalf("CLI binding not kept: %q", binding)
			}
			v, err := Verify(ctx, migration, home, vault, 1)
			if err != nil || len(v.Blocking) != 0 {
				t.Fatalf("verify: %v %v", err, v.Blocking)
			}
		})
	}
}

func TestVerifyChecksTheSessionSet(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	damage := map[string]string{
		"a team session left out": "DELETE FROM sessions WHERE reason = 'ref' AND id IN (SELECT id FROM sessions WHERE reason = 'ref' LIMIT 1)",
		"a dsh session taken in":  "INSERT INTO sessions(id, header, created_at, cwd, event_count, source_path, source_sha256, source_events, reason, archived) VALUES ('" + unrelated0271 + "', '{}', 0, '/', 0, 'x', 'x', 0, 'ref', 1)",
		"an archived flag lost":   "UPDATE sessions SET archived = 0 WHERE archived = 1",
		"a wrong reason":          "UPDATE sessions SET reason = 'archivedCLI' WHERE id IN (SELECT id FROM sessions WHERE reason = 'ref' LIMIT 1)",
	}
	for name, sql := range damage {
		t.Run(name, func(t *testing.T) {
			dir, home, vault, _ := run(t, src)
			h, _ := store.OpenHome(ctx, home)
			result, err := h.Main.Exec(sql)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := result.RowsAffected(); n == 0 {
				t.Fatalf("changed nothing: %s", sql)
			}
			h.Close()
			v, _ := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1)
			if len(v.Blocking) == 0 {
				t.Fatalf("verify missed %s", name)
			}
		})
	}
}

// Ownership comes from structured fields only: a key of state.exchangeTurns names a
// session of the team; the same ID inside a text value of state.json or of a stored
// record is a mention.
func TestStructuredReferencesOnly(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	cases := []struct {
		name     string
		edit     func(t *testing.T, snap string)
		imported bool
		reason   string
	}{
		{"keyed in exchangeTurns", func(t *testing.T, snap string) {
			editJSON(t, filepath.Join(snap, "godbot", "web", "team-workspace", "state.json"), func(state map[string]any) {
				state["exchangeTurns"].(map[string]any)[unrelated0271] = []any{1, 3}
			})
		}, true, "exchangeTurns"},
		{"mentioned in state text and a record", func(t *testing.T, snap string) {
			editJSON(t, filepath.Join(snap, "godbot", "web", "team-workspace", "state.json"), func(state map[string]any) {
				state["prefs"].(map[string]any)["note"] = "see " + unrelated0271 + " for the earlier run"
			})
			db, err := sql.Open("sqlite", filepath.Join(snap, "godbot", "web", "godbot.sqlite3"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("INSERT INTO records(collection, id, data) VALUES ('messages', 'fixture-mention', ?)",
				`{"text":"tool output: opened `+unrelated0271+`"}`); err != nil {
				t.Fatal(err)
			}
		}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			migration := filepath.Join(dir, "migration")
			if _, err := Snapshot(src, migration); err != nil {
				t.Fatal(err)
			}
			c.edit(t, filepath.Join(migration, "source", "dsh"))
			reseal(t, migration)
			vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
			home := filepath.Join(dir, "home")
			report, err := Import(ctx, migration, home, Options{Vault: vault})
			if err != nil {
				t.Fatal(err)
			}
			header, found := importedSession(t, home, unrelated0271)
			if found != c.imported || (found && header.Reason != c.reason) {
				t.Fatalf("imported %v reason %q, want %v %q", found, header.Reason, c.imported, c.reason)
			}
			if !c.imported && report.SessionsMentionedOnly != 1 {
				t.Fatalf("the mention should be reported: %d", report.SessionsMentionedOnly)
			}
			v, err := Verify(ctx, migration, home, vault, 1)
			if err != nil || len(v.Blocking) != 0 {
				t.Fatalf("verify: %v %v", err, v.Blocking)
			}
		})
	}
}

// A home holds the import of one snapshot. Resuming or re-running it from another
// snapshot is refused and leaves the home as it was; verify against another
// snapshot blocks.
func TestHomeIsBoundToItsSnapshot(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, m := range []string{a, b} {
		if _, err := Snapshot(src, m); err != nil {
			t.Fatal(err)
		}
	}
	// b is a later copy of the source: one more revision.
	editJSON(t, filepath.Join(b, "source", "dsh", "godbot", "web", "team-workspace", "state.json"), func(state map[string]any) {
		state["revision"] = state["revision"].(float64) + 1
	})
	reseal(t, b)
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	home := filepath.Join(dir, "home")
	_, err := Import(ctx, a, home, Options{Vault: vault, Interrupt: func(step string, n int) bool { return step == "session" && n == 2 }})
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("expected an interruption: %v", err)
	}
	before := logicalDump(t, home)
	for _, name := range []string{"resume from another snapshot", "repeat from another snapshot"} {
		if _, err := Import(ctx, b, home, Options{Vault: vault}); !errors.Is(err, ErrOtherSource) {
			t.Fatalf("%s: %v", name, err)
		}
		if logicalDump(t, home) != before {
			t.Fatalf("%s changed the home", name)
		}
		if name == "resume from another snapshot" {
			if _, err := Import(ctx, a, home, Options{Vault: vault}); err != nil {
				t.Fatal(err)
			}
			before = logicalDump(t, home)
		}
	}
	if v, err := Verify(ctx, a, home, vault, 1); err != nil || len(v.Blocking) != 0 {
		t.Fatalf("verify against its own snapshot: %v %v", err, v.Blocking)
	}
	if v, err := Verify(ctx, b, home, vault, 1); err != nil || len(v.Blocking) == 0 {
		t.Fatalf("verify against another snapshot must block: %v", err)
	}
	// Data that names no snapshot is not adopted either.
	h, _ := store.OpenHome(ctx, home)
	h.Main.Exec("DELETE FROM meta WHERE key = ?", metaSourceManifest)
	h.Close()
	if _, err := Import(ctx, a, home, Options{Vault: vault}); !errors.Is(err, ErrOtherSource) {
		t.Fatalf("an unbound home with data: %v", err)
	}
}

// A snapshot edited after it was taken is refused before any step, also when
// resuming, and verify blocks on it.
func TestChangedSnapshotIsRefused(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	tamper := func(t *testing.T, migration string) {
		manifest, _ := ReadManifest(migration)
		for _, file := range manifest.Files {
			if strings.HasSuffix(file.Path, ".zstd") {
				f, err := os.OpenFile(filepath.Join(migration, "source", filepath.FromSlash(file.Path)), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				f.Write([]byte{0})
				f.Close()
				return
			}
		}
		t.Fatal("no session log")
	}
	t.Run("before the first step", func(t *testing.T) {
		dir := t.TempDir()
		migration := filepath.Join(dir, "migration")
		Snapshot(src, migration)
		tamper(t, migration)
		_, err := Import(ctx, migration, filepath.Join(dir, "home"), Options{Vault: &FileVault{Path: filepath.Join(dir, "v.json")}})
		if !errors.Is(err, ErrSnapshotChanged) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("on resume", func(t *testing.T) {
		dir := t.TempDir()
		migration := filepath.Join(dir, "migration")
		Snapshot(src, migration)
		vault := &FileVault{Path: filepath.Join(dir, "v.json")}
		home := filepath.Join(dir, "home")
		Import(ctx, migration, home, Options{Vault: vault, Interrupt: func(step string, n int) bool { return step == "session" && n == 2 }})
		tamper(t, migration)
		if _, err := Import(ctx, migration, home, Options{Vault: vault}); !errors.Is(err, ErrSnapshotChanged) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("at verify", func(t *testing.T) {
		dir, home, vault, _ := run(t, src)
		tamper(t, filepath.Join(dir, "migration"))
		if v, err := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1); err != nil || len(v.Blocking) == 0 {
			t.Fatalf("verify must block: %v", err)
		}
	})
}

// physicalDump is what sqlite3 .dump shows: the schema and every row in storage
// (rowid) order, so it also catches order that depends on Go map iteration.
func physicalDump(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash := sha256.New()
	rows, err := db.Query("SELECT type, name, coalesce(sql, ''), (sql LIKE '%WITHOUT ROWID%') FROM sqlite_master ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	type table struct {
		name  string
		rowid bool
	}
	var tables []table
	for rows.Next() {
		var kind, name, text string
		var noRowid bool
		rows.Scan(&kind, &name, &text, &noRowid)
		fmt.Fprintf(hash, "%s %s %s\n", kind, name, text)
		if kind == "table" && !strings.HasPrefix(name, "sqlite_") {
			tables = append(tables, table{name, !noRowid})
		}
	}
	rows.Close()
	for _, tb := range tables {
		query := fmt.Sprintf("SELECT * FROM %q", tb.name)
		if tb.rowid {
			query += " ORDER BY rowid"
		}
		r, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		values := make([]any, len(cols))
		pointers := make([]any, len(cols))
		for i := range values {
			pointers[i] = &values[i]
		}
		for r.Next() {
			r.Scan(pointers...)
			fmt.Fprintf(hash, "%s %v\n", tb.name, values)
		}
		r.Close()
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Independent imports of one snapshot store the same bytes in the same order,
// apart from the vault-independent binding row, which is the same too.
func TestImportsArePhysicallyIdentical(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	dir := t.TempDir()
	migration := filepath.Join(dir, "migration")
	if _, err := Snapshot(src, migration); err != nil {
		t.Fatal(err)
	}
	var first string
	for i := range 4 {
		home := filepath.Join(dir, fmt.Sprint("home", i))
		if _, err := Import(context.Background(), migration, home, Options{Vault: &FileVault{Path: filepath.Join(dir, fmt.Sprint("v", i))}}); err != nil {
			t.Fatal(err)
		}
		h, _ := store.OpenHome(context.Background(), home)
		h.Main.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		h.Main.Exec("DELETE FROM meta WHERE key = 'importedAt'")
		h.Close()
		dump := physicalDump(t, filepath.Join(home, "godbot.db"))
		if i == 0 {
			first = dump
		} else if dump != first {
			t.Fatalf("import %d stored a different database", i)
		}
	}
}

// homeState is every file of a home with its bytes, mode and modification time,
// plus the directories: a refused run must leave all of it as it was.
func homeState(t *testing.T, paths ...string) string {
	t.Helper()
	hash := sha256.New()
	for _, root := range paths {
		filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				fmt.Fprintf(hash, "%s missing\n", path)
				return nil
			}
			info, _ := entry.Info()
			fmt.Fprintf(hash, "%s %v %d %d\n", path, info.Mode(), info.Size(), info.ModTime().UnixNano())
			if entry.Type().IsRegular() {
				data, _ := os.ReadFile(path)
				hash.Write(data)
			}
			return nil
		})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// The reported case: a home imported from the 0.1.0 fixture, then an import of a
// 0.2.71 snapshot into it. It is refused before anything is written, to the home
// (no schema migration, backup or lock file) or to the vault, and verify against
// the other snapshot reports it without opening the home for writing.
func TestForeignHomeIsNotTouched(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	old, _ := fixture(t, "v0.1.0")
	newer, _ := fixture(t, "v0.2.71")
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if _, err := Snapshot(old, a); err != nil {
		t.Fatal(err)
	}
	if _, err := Snapshot(newer, b); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	if _, err := Import(ctx, a, home, Options{Vault: vault}); err != nil {
		t.Fatal(err)
	}
	h, _ := store.OpenHome(ctx, home)
	h.Main.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	h.Close()
	before := homeState(t, home, vault.Path)
	if _, err := Import(ctx, b, home, Options{Vault: vault}); !errors.Is(err, ErrOtherSource) {
		t.Fatalf("import: %v", err)
	}
	if homeState(t, home, vault.Path) != before {
		t.Fatal("the refused import changed the home or the vault")
	}
	v, err := Verify(ctx, b, home, vault, 1)
	if err != nil || len(v.Blocking) == 0 {
		t.Fatalf("verify: %v %v", err, v)
	}
	if homeState(t, home, vault.Path) != before {
		t.Fatal("verify against another snapshot changed the home")
	}
	if _, err := Import(ctx, a, home, Options{Vault: vault}); err != nil {
		t.Fatalf("the same snapshot still resumes: %v", err)
	}

	// A directory with other content is not adopted as a new home.
	other := filepath.Join(dir, "other")
	os.MkdirAll(other, 0o700)
	os.WriteFile(filepath.Join(other, "notes.txt"), []byte("x"), 0o600)
	before = homeState(t, other)
	if _, err := Import(ctx, a, other, Options{Vault: vault}); !errors.Is(err, ErrOtherSource) {
		t.Fatalf("non-empty directory: %v", err)
	}
	if homeState(t, other) != before {
		t.Fatal("the refused import wrote into the directory")
	}
	// A changed snapshot is refused before the home is even created.
	fresh := filepath.Join(dir, "fresh")
	manifest, _ := ReadManifest(b)
	os.WriteFile(filepath.Join(b, "source", filepath.FromSlash(manifest.Files[0].Path)), []byte("changed"), 0o600)
	if _, err := Import(ctx, b, fresh, Options{Vault: vault}); !errors.Is(err, ErrSnapshotChanged) {
		t.Fatalf("changed snapshot: %v", err)
	}
	if _, err := os.Stat(fresh); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused import created the home")
	}
}

// While one import runs on a home, a second one is refused (same or other
// snapshot) and the first finishes as if alone.
func TestConcurrentImportsOfOneHome(t *testing.T) {
	ctx := context.Background()
	src, _ := fixture(t, "v0.2.71")
	old, _ := fixture(t, "v0.1.0")
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	Snapshot(src, a)
	Snapshot(old, b)
	home := filepath.Join(dir, "home")
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	var during []error
	_, err := Import(ctx, a, home, Options{Vault: vault, Interrupt: func(step string, n int) bool {
		if step == "team" || (step == "session" && n == 3) {
			_, e1 := Import(ctx, a, home, Options{Vault: vault})
			_, e2 := Import(ctx, b, home, Options{Vault: vault})
			during = append(during, e1, e2)
		}
		return false
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(during) != 4 {
		t.Fatalf("expected two rounds of concurrent attempts: %v", during)
	}
	// Before the first step the home is locked but not yet bound; later it is bound.
	for i, e := range during {
		if !errors.Is(e, ErrHomeBusy) && !(i%2 == 1 && errors.Is(e, ErrOtherSource)) {
			t.Fatalf("concurrent attempt %d: %v", i, e)
		}
	}
	if v, err := Verify(ctx, a, home, vault, 1); err != nil || len(v.Blocking) != 0 {
		t.Fatalf("verify: %v %v", err, v.Blocking)
	}
}

// liveWALSource copies a fixture and leaves its databases the way a running JS
// host does: WAL mode, with committed rows still only in the -wal file. The
// returned close ends the writer (call it after the snapshot).
func liveWALSource(t *testing.T, version string, readOnly bool) (Source, func()) {
	t.Helper()
	src, _ := fixture(t, version)
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Dir(src.DshHome))); err != nil {
		t.Fatal(err)
	}
	copied := Source{DshHome: filepath.Join(root, "dsh"), ShareHome: filepath.Join(root, "home", ".local", "share", "dsh-godbot"), Profile: src.Profile}
	var dbs []*sql.DB
	filepath.WalkDir(copied.GodbotDir(), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !(strings.HasSuffix(path, ".sqlite3") || strings.HasSuffix(path, ".sqlite")) || strings.Contains(path, "godbot-owner") {
			return nil
		}
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		stmts := []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "PRAGMA user_version=user_version"}
		if filepath.Base(path) == "godbot.sqlite3" {
			stmts = append(stmts, "INSERT INTO records(collection, id, data) VALUES ('fixtureWal', 'probe', '{}')")
		} else {
			// Rewrites a page without changing content: the WAL is not empty.
			stmts = append(stmts, "VACUUM")
		}
		for _, stmt := range stmts {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s: %s: %v", path, stmt, err)
			}
		}
		if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
			t.Fatalf("%s: expected a non-empty WAL", path)
		}
		dbs = append(dbs, db)
		return nil
	})
	if len(dbs) == 0 {
		t.Fatal("no databases")
	}
	if readOnly {
		// Like a frozen evidence copy: every file 0400.
		filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				os.Chmod(path, 0o400)
			}
			return nil
		})
	}
	return copied, func() {
		for _, db := range dbs {
			db.Close()
		}
	}
}

// A snapshot of a live WAL source holds each database as one rollback-journal file
// with every committed row, and no sidecars; import, verify and a repeat leave the
// snapshot exactly as taken.
func TestSnapshotOfLiveWALSource(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("read-only source ", readOnly), func(t *testing.T) { liveWALCase(t, readOnly) })
	}
}

func liveWALCase(t *testing.T, readOnly bool) {
	src, done := liveWALSource(t, "v0.2.71", readOnly)
	dir := t.TempDir()
	migration := filepath.Join(dir, "migration")
	manifest, err := Snapshot(src, migration)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Folded) != 3 {
		t.Fatalf("folded %v", manifest.Folded)
	}
	for rel := range manifest.Folded {
		path := filepath.Join(migration, "source", filepath.FromSlash(rel))
		if mode, err := journalHeader(path); err != nil || mode != rollbackJournal {
			t.Fatalf("%s is still in WAL mode (%d %v)", rel, mode, err)
		}
		for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Stat(path + sidecar); err == nil {
				t.Fatalf("%s%s left in the snapshot", rel, sidecar)
			}
		}
	}
	// The manifest records the per-table digests read through the WAL; the WAL-only
	// row is counted in them.
	records := manifest.FoldedTables["dsh/godbot/web/godbot.sqlite3"]["records"]
	var fixtureRecords int
	plain, _ := fixture(t, "v0.2.71")
	fdb, _ := sql.Open("sqlite", snapshotDSN(filepath.Join(plain.GodbotDir(), "godbot.sqlite3")))
	fdb.QueryRow("SELECT count(*) FROM records").Scan(&fixtureRecords)
	fdb.Close()
	if records.Rows != fixtureRecords+1 || records.SHA256 == "" {
		t.Fatalf("records digest %+v, fixture has %d", records, fixtureRecords)
	}
	var probe int
	db, _ := sql.Open("sqlite", snapshotDSN(filepath.Join(migration, "source", "dsh", "godbot", "web", "godbot.sqlite3")))
	err = db.QueryRow("SELECT count(*) FROM records WHERE collection = 'fixtureWal'").Scan(&probe)
	db.Close()
	if err != nil || probe != 1 {
		t.Fatalf("the snapshot lost the row that was only in the WAL: %v %d", err, probe)
	}
	before := homeState(t, filepath.Join(migration, "source"))
	vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
	home := filepath.Join(dir, "home")
	for i := range 2 {
		if _, err := Import(context.Background(), migration, home, Options{Vault: vault}); err != nil {
			t.Fatalf("import %d: %v", i, err)
		}
		v, err := Verify(context.Background(), migration, home, vault, 1)
		if err != nil || len(v.Blocking) != 0 {
			t.Fatalf("verify %d: %v %v", i, err, v.Blocking)
		}
		if homeState(t, filepath.Join(migration, "source")) != before {
			t.Fatalf("run %d changed the snapshot", i)
		}
	}
	h, _ := store.OpenHome(context.Background(), home)
	h.Main.QueryRow("SELECT count(*) FROM records WHERE collection = 'fixtureWal'").Scan(&probe)
	h.Close()
	if probe != 1 {
		t.Fatal("the WAL-only row was not imported")
	}
}

// Sidecars of a folded database: absent or empty ones (SQLite leaves them when it
// opens a copy) are fine; a WAL with content, a changed database, or a database
// that was never folded (the old snapshot defect) stop the import and block verify.
func TestFoldedSidecars(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	cases := []struct {
		name string
		edit func(t *testing.T, migration string, folded []string)
		ok   bool
	}{
		{"empty -wal and -shm", func(t *testing.T, migration string, folded []string) {
			for _, path := range folded {
				os.WriteFile(path+"-wal", nil, 0o600)
				os.WriteFile(path+"-shm", make([]byte, 32768), 0o600)
			}
		}, true},
		{"a -wal with content", func(t *testing.T, migration string, folded []string) {
			os.WriteFile(folded[0]+"-wal", []byte("not empty"), 0o600)
		}, false},
		{"changed database bytes", func(t *testing.T, migration string, folded []string) {
			f, _ := os.OpenFile(folded[0], os.O_WRONLY|os.O_APPEND, 0)
			f.Write(make([]byte, 4096))
			f.Close()
		}, false},
		{"a database left in WAL mode (resealed)", func(t *testing.T, migration string, folded []string) {
			f, _ := os.OpenFile(folded[0], os.O_RDWR, 0)
			f.WriteAt([]byte{2, 2}, 18)
			f.Close()
			reseal(t, migration)
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			migration := filepath.Join(dir, "migration")
			manifest, err := Snapshot(src, migration)
			if err != nil {
				t.Fatal(err)
			}
			var folded []string
			for rel := range manifest.Folded {
				folded = append(folded, filepath.Join(migration, "source", filepath.FromSlash(rel)))
			}
			sort.Strings(folded)
			c.edit(t, migration, folded)
			vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
			home := filepath.Join(dir, "home")
			_, err = Import(ctx, migration, home, Options{Vault: vault})
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				if v, err := Verify(ctx, migration, home, vault, 1); err != nil || len(v.Blocking) != 0 {
					t.Fatalf("verify: %v %v", err, v.Blocking)
				}
				return
			}
			if !errors.Is(err, ErrSnapshotChanged) {
				t.Fatalf("import: %v", err)
			}
		})
	}
	// After a clean import, content that appears in a sidecar blocks verify.
	dir, home, vault, report := run(t, src)
	_ = report
	manifest, _ := ReadManifest(filepath.Join(dir, "migration"))
	for rel := range manifest.Folded {
		os.WriteFile(filepath.Join(dir, "migration", "source", filepath.FromSlash(rel))+"-wal", []byte("x"), 0o600)
		break
	}
	if v, err := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1); err != nil || len(v.Blocking) == 0 {
		t.Fatalf("verify must block: %v", err)
	}
}

// A fold that would lose or change rows fails the snapshot instead of producing it.
func TestFoldThatChangesRowsFails(t *testing.T) {
	src, done := liveWALSource(t, "v0.2.71", true)
	defer done()
	foldHook = func(db *sql.DB) error {
		// Stands in for any fold that does not carry the WAL rows over (godbot.sqlite3
		// is the first database folded; it is the one with records).
		_, err := db.Exec("DELETE FROM records WHERE rowid = (SELECT max(rowid) FROM records)")
		return err
	}
	defer func() { foldHook = nil }()
	_, err := Snapshot(src, filepath.Join(t.TempDir(), "migration"))
	if err == nil || !strings.Contains(err.Error(), "before folding") {
		t.Fatalf("expected the fold check to fail the snapshot: %v", err)
	}
}

// Files the import would consume but the manifest does not list (an added ledger
// file, attachment or link) stop the import before the home exists, stop a resume
// without writing, and block verify. Empty SQLite sidecars stay allowed
// (TestFoldedSidecars).
func TestUnlistedSnapshotFilesAreRefused(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	team := filepath.Join("source", "dsh", "godbot", "web", "team-workspace")
	additions := map[string]func(t *testing.T, migration string){
		"a ledger file": func(t *testing.T, migration string) {
			os.MkdirAll(filepath.Join(migration, team, "ledger"), 0o700)
			os.WriteFile(filepath.Join(migration, team, "ledger", "g1-extra-row.jsonl"), []byte(`{"type":"delivered"}`+"\n"), 0o600)
		},
		"an attachment": func(t *testing.T, migration string) {
			dir := filepath.Join(migration, "source", "dsh", "attachments", "v1", "files", "ff")
			os.MkdirAll(dir, 0o700)
			os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("extra"), 0o600)
		},
		"a symlink": func(t *testing.T, migration string) {
			os.Symlink("/etc/hosts", filepath.Join(migration, team, "linked.json"))
		},
		"a stray -journal": func(t *testing.T, migration string) {
			os.WriteFile(filepath.Join(migration, "source", "dsh", "godbot", "web", "godbot.sqlite3-journal"), nil, 0o600)
		},
	}
	for name, add := range additions {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			migration := filepath.Join(dir, "migration")
			if _, err := Snapshot(src, migration); err != nil {
				t.Fatal(err)
			}
			add(t, migration)
			home := filepath.Join(dir, "home")
			vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
			if _, err := Import(ctx, migration, home, Options{Vault: vault}); !errors.Is(err, ErrSnapshotChanged) || !strings.Contains(err.Error(), "not in the manifest") {
				t.Fatalf("import: %v", err)
			}
			if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the refused import created the home")
			}
			if _, err := os.Stat(vault.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the refused import wrote the vault")
			}
		})
	}
	t.Run("added after an interrupted import", func(t *testing.T) {
		dir := t.TempDir()
		migration := filepath.Join(dir, "migration")
		Snapshot(src, migration)
		home := filepath.Join(dir, "home")
		vault := &FileVault{Path: filepath.Join(dir, "vault.json")}
		Import(ctx, migration, home, Options{Vault: vault, Interrupt: func(step string, n int) bool { return step == "trees" }})
		additions["a ledger file"](t, migration)
		before := homeState(t, home, vault.Path)
		if _, err := Import(ctx, migration, home, Options{Vault: vault}); !errors.Is(err, ErrSnapshotChanged) {
			t.Fatalf("resume: %v", err)
		}
		if homeState(t, home, vault.Path) != before {
			t.Fatal("the refused resume changed the home or the vault")
		}
	})
	t.Run("added after a finished import", func(t *testing.T) {
		dir, home, vault, _ := run(t, src)
		additions["a ledger file"](t, filepath.Join(dir, "migration"))
		v, err := Verify(ctx, filepath.Join(dir, "migration"), home, vault, 1)
		if err != nil || len(v.Blocking) == 0 || !strings.Contains(strings.Join(v.Blocking, "\n"), "not in the manifest") {
			t.Fatalf("verify: %v %v", err, v)
		}
	})
}

// A home keeps verifying after Godbot writes to it: a session it created has no
// source to compare, events appended to an imported session follow the imported
// ones, and a change to what the import wrote is still caught (store schema 0003).
func TestVerifyAfterSessionWrites(t *testing.T) {
	src, _ := fixture(t, "v0.2.71")
	ctx := context.Background()
	dir, home, vault, _ := run(t, src)
	migration := filepath.Join(dir, "migration")
	before, err := Verify(ctx, migration, home, vault, 1)
	if err != nil || len(before.Blocking) != 0 {
		t.Fatalf("verify before: %v %v", err, before.Blocking)
	}
	h, err := store.OpenHome(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	// The largest imported session the session rules accept. (A hand-written
	// fixture log carries a developer/message headerSeq without tool additions,
	// which dsh's replay refuses too.)
	db := session.NewStore(h)
	rows, err := h.Main.Query("SELECT id FROM sessions WHERE event_count > 0 ORDER BY event_count DESC, id")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var candidate string
		rows.Scan(&candidate)
		ids = append(ids, candidate)
	}
	rows.Close()
	var id string
	for _, candidate := range ids {
		if log, err := db.Read(ctx, candidate, 0); err == nil {
			if _, err := session.ModelView(log); err == nil {
				id = candidate
				break
			}
		}
	}
	if id == "" {
		t.Fatal("no imported session folds")
	}
	if _, err := db.Open(ctx, id); err != nil {
		t.Fatal(err)
	}
	state, err := db.LastTurn(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Append(ctx, id, session.Draft{Type: session.TypeTurnStart, Data: map[string]int64{"turn": state.LastTurn + 1}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(ctx, session.Header{ID: "go-created", Cwd: "/work"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Append(ctx, "go-created", session.Draft{Type: session.TypeTurnStart, Data: map[string]int{"turn": 1}}); err != nil {
		t.Fatal(err)
	}
	var origin, reason string
	var sourcePath sql.NullString
	h.Main.QueryRow("SELECT origin, reason, source_path FROM sessions WHERE id = 'go-created'").Scan(&origin, &reason, &sourcePath)
	if origin != "go" || reason != "created" || sourcePath.Valid {
		t.Fatalf("created session row: %s %s %v", origin, reason, sourcePath)
	}
	h.Close()
	after, err := Verify(ctx, migration, home, vault, 1)
	if err != nil || len(after.Blocking) != 0 {
		t.Fatalf("verify after Go writes: %v %v", err, after.Blocking)
	}
	if after.Checks["sessionsCreated"] != 1 || after.Checks["sessionsImported"] != before.Checks["sessionsImported"] ||
		after.Checks["sessionEvents"] != before.Checks["sessionEvents"] || after.Checks["sampledEvents"] != before.Checks["sampledEvents"] {
		t.Fatalf("checks before %v, after %v", before.Checks, after.Checks)
	}
	// What the import wrote is still compared.
	h, _ = store.OpenHome(ctx, home)
	if _, err := h.Main.Exec("UPDATE session_events SET line = json_set(line, '$.time', 1) WHERE session_id = ? AND seq = 0", id); err != nil {
		t.Fatal(err)
	}
	h.Close()
	damaged, _ := Verify(ctx, migration, home, vault, 1)
	if len(damaged.Blocking) == 0 {
		t.Fatal("verify missed an edited imported event after Go appended to its session")
	}
}

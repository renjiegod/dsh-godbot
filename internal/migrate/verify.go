package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/renjiegod/godbot/internal/session/v4log"
	"github.com/renjiegod/godbot/internal/store"
)

// Verification is the result of comparing an imported home with its snapshot.
// Blocking findings stop a cutover; warnings are reported.
type Verification struct {
	Checks   map[string]int `json:"checks"`
	Blocking []string       `json:"blocking"`
	Warnings []string       `json:"warnings"`
}

func (v *Verification) block(format string, args ...any) {
	v.Blocking = append(v.Blocking, fmt.Sprintf(format, args...))
}

func (v *Verification) warn(format string, args ...any) {
	v.Warnings = append(v.Warnings, fmt.Sprintf(format, args...))
}

// SampleSessions is how many imported sessions Verify compares event by event.
const SampleSessions = 50

// Verify compares the home in homeDir with the snapshot in migrationDir: the team
// state field by field, every settings document, every copied table by row count
// and content digest, attachments and copied trees by SHA-256, each imported
// session's header and event count, a random sample of sessions event by event,
// session references, and credential items in the vault.
func Verify(ctx context.Context, migrationDir, homeDir string, vault Vault, seed uint64) (*Verification, error) {
	manifest, err := ReadManifest(migrationDir)
	if err != nil {
		return nil, err
	}
	// Read-only first: a home of another snapshot is reported, not opened (opening
	// would migrate its schema).
	digest, err := manifestDigest(migrationDir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(homeDir, store.MainDB)); err != nil {
		return &Verification{Checks: map[string]int{}, Blocking: []string{"the home holds no import"}, Warnings: []string{}}, nil
	}
	if err := existingBinding(ctx, homeDir, digest); err != nil {
		return &Verification{Checks: map[string]int{}, Blocking: []string{err.Error()}, Warnings: []string{}}, nil
	}
	home, err := store.OpenHome(ctx, homeDir)
	if err != nil {
		return nil, err
	}
	defer home.Close()
	snap := filepath.Join(migrationDir, "source")
	godbot := filepath.Join(snap, snapDsh, "godbot", manifest.Profile)
	team := filepath.Join(godbot, manifest.TeamDirectory)
	v := &Verification{Checks: map[string]int{}, Blocking: []string{}, Warnings: []string{}}

	// The home must be the import of this very snapshot, and the snapshot unchanged.
	bound, _, err := homeSource(ctx, home)
	if err != nil {
		return nil, err
	}
	if bound != digest {
		v.block("the home was imported from snapshot %q, not from this one (%s)", short(bound), short(digest))
	}
	problems, err := snapshotChanges(migrationDir, manifest)
	if err != nil {
		return nil, err
	}
	for _, problem := range problems {
		v.block("snapshot file %s", problem)
	}
	v.Checks["snapshotFiles"] = len(manifest.Files)

	var complete string
	_ = home.Main.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'importComplete'").Scan(&complete)
	if complete != "true" {
		v.block("the import did not finish")
	}

	// The team state: the stored fields rebuild state.json exactly, in field order.
	source, err := os.ReadFile(filepath.Join(team, "state.json"))
	if err != nil {
		return nil, err
	}
	err = home.Read(ctx, func(tx *store.ReadTx) error {
		team, err := tx.Team()
		if err != nil {
			return err
		}
		var want map[string]any
		if err := json.Unmarshal(source, &want); err != nil {
			return err
		}
		for key, value := range want {
			stored, ok := team[key]
			if !ok {
				v.block("state.json field %s is missing", key)
				continue
			}
			var got any
			if err := json.Unmarshal(stored, &got); err != nil || !reflect.DeepEqual(got, value) {
				v.block("state.json field %s differs", key)
			}
			v.Checks["teamFields"]++
		}
		for key := range team {
			if _, ok := want[key]; !ok {
				v.block("state.json has no field %s", key)
			}
		}
		// Entity order is the source order.
		keys, values, _ := orderedFields(source)
		for i, key := range keys {
			if !keyedFields[key] || !isObject(values[i]) {
				continue
			}
			ids, _, _ := orderedFields(values[i])
			entities, err := tx.Entities(key)
			if err != nil {
				return err
			}
			got := make([]string, len(entities))
			for j, entity := range entities {
				got[j] = entity.ID
			}
			if !reflect.DeepEqual(got, append([]string{}, ids...)) && !(len(got) == 0 && len(ids) == 0) {
				v.block("%s: entity order differs", key)
			}
			v.Checks["entities"] += len(ids)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Settings documents, verbatim (a plaintext secrets file has its values in the vault).
	for _, dir := range []string{godbot, team} {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			name := entry.Name()
			if !settingsDocument(entry) {
				continue
			}
			want, _ := os.ReadFile(filepath.Join(dir, name))
			var stored string
			err := home.Main.QueryRowContext(ctx, "SELECT data FROM settings WHERE name = ?", strings.TrimSuffix(name, ".json")).Scan(&stored)
			if err != nil {
				v.block("settings %s is missing", name)
				continue
			}
			if name == "secrets.json" {
				checkSecrets(v, want, []byte(stored), vault)
			} else if !jsonEqual(want, []byte(stored)) {
				v.block("settings %s differs", name)
			}
			v.Checks["settings"]++
		}
	}

	// Tables: same rows over the shared columns.
	checkTables(ctx, v, home.Main, filepath.Join(godbot, "godbot.sqlite3"), "godbot.sqlite3")
	checkTables(ctx, v, home.Main, filepath.Join(team, "usage.sqlite"), "usage.sqlite")
	checkTables(ctx, v, home.History, filepath.Join(team, "execution.sqlite"), "execution.sqlite")

	// Attachments and copied trees, by SHA-256 of the files in the home.
	files := 0
	_ = filepath.WalkDir(filepath.Join(snap, snapDsh, "attachments", "v1"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(filepath.Join(snap, snapDsh, "attachments", "v1"), path)
		compareFile(v, path, filepath.Join(homeDir, store.FilesDir, rel), "attachment "+filepath.ToSlash(rel))
		files++
		return nil
	})
	v.Checks["attachments"] = files
	entries, _ := os.ReadDir(team)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		_ = filepath.WalkDir(filepath.Join(team, entry.Name()), func(path string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			rel, _ := filepath.Rel(team, path)
			compareFile(v, path, filepath.Join(homeDir, rel), filepath.ToSlash(rel))
			v.Checks["treeFiles"]++
			return nil
		})
	}

	// Sessions.
	if err := checkSessions(ctx, v, home, snap, manifest, seed); err != nil {
		return nil, err
	}
	if err := checkSessionSet(ctx, v, home, snap, manifest, team); err != nil {
		return nil, err
	}

	// Credential items exist in the vault (their values are never read back).
	rows, err := home.Main.QueryContext(ctx, "SELECT ref, vault_item FROM credential_refs ORDER BY ref")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ref, item string
		if err := rows.Scan(&ref, &item); err != nil {
			rows.Close()
			return nil, err
		}
		if ok, err := vault.Has(item); err != nil || !ok {
			v.block("credential %s has no vault item", ref)
		}
		v.Checks["credentials"]++
	}
	rows.Close()
	if len(v.Blocking) == 0 {
		if err := verifyBridgeReadings(ctx, v, home, team); err != nil {
			return nil, fmt.Errorf("read bridge export: %w", err)
		}
	}
	sort.Strings(v.Blocking)
	sort.Strings(v.Warnings)
	return v, nil
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func checkSecrets(v *Verification, source, stored []byte, vault Vault) {
	var want, got map[string]any
	if json.Unmarshal(source, &want) != nil || json.Unmarshal(stored, &got) != nil {
		v.block("settings secrets.json is not JSON")
		return
	}
	if _, encrypted := want["ciphertext"]; encrypted {
		if !reflect.DeepEqual(want, got) {
			v.block("encrypted secrets.json differs")
		}
		return
	}
	wantList, _ := want["secrets"].([]any)
	gotList, _ := got["secrets"].([]any)
	if len(wantList) != len(gotList) {
		v.block("secrets.json: %d secrets, %d stored", len(wantList), len(gotList))
		return
	}
	for i := range wantList {
		w, _ := wantList[i].(map[string]any)
		g, _ := gotList[i].(map[string]any)
		item, _ := g["vaultItem"].(string)
		if _, kept := g["value"]; kept {
			v.block("secret %v kept its value in the database", w["name"])
		}
		if ok, err := vault.Has(item); err != nil || !ok {
			v.block("secret %v has no vault item", w["name"])
		}
		for key, value := range w {
			if key != "value" && !reflect.DeepEqual(g[key], value) {
				v.block("secret %v field %s differs", w["name"], key)
			}
		}
	}
}

// checkTables compares every table of a snapshot database with the same table in db.
func checkTables(ctx context.Context, v *Verification, db *sql.DB, path, label string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	src, err := sql.Open("sqlite", snapshotDSN(path))
	if err != nil {
		v.block("%s: %v", label, err)
		return
	}
	defer src.Close()
	rows, err := src.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		v.block("%s: %v", label, err)
		return
	}
	var tables []string
	for rows.Next() {
		var name string
		rows.Scan(&name)
		tables = append(tables, name)
	}
	rows.Close()
	for _, table := range tables {
		srcCols, _ := tableColumns(ctx, src, table)
		dstCols, _ := tableColumns(ctx, db, table)
		if len(dstCols) == 0 {
			v.block("%s table %s was not imported", label, table)
			continue
		}
		have := map[string]bool{}
		for _, column := range dstCols {
			have[column] = true
		}
		var shared []string
		for _, column := range srcCols {
			if have[column] {
				shared = append(shared, fmt.Sprintf("%q", column))
			} else {
				v.block("%s table %s: column %s has no place in the new schema", label, table, column)
			}
		}
		a, an, aerr := tableDigest(ctx, src, table, shared)
		b, bn, berr := tableDigest(ctx, db, table, shared)
		if aerr != nil || berr != nil {
			v.block("%s table %s: %v %v", label, table, aerr, berr)
			continue
		}
		if an != bn {
			v.block("%s table %s: %d rows, %d imported", label, table, an, bn)
		} else if a != b {
			v.block("%s table %s: content differs", label, table)
		}
		v.Checks["tableRows"] += an
	}
}

func tableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// tableDigest hashes the rows of table over columns, in a stable order.
func tableDigest(ctx context.Context, db *sql.DB, table string, columns []string) (string, int, error) {
	list := strings.Join(columns, ", ")
	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %q ORDER BY %s", list, table, list))
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	hash := sha256.New()
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	n := 0
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return "", 0, err
		}
		for _, value := range values {
			if b, ok := value.([]byte); ok {
				value = string(b)
			}
			fmt.Fprintf(hash, "%T:%v\x1f", value, value)
		}
		hash.Write([]byte{0x1e})
		n++
	}
	return hex.EncodeToString(hash.Sum(nil)), n, rows.Err()
}

func compareFile(v *Verification, source, target, label string) {
	a, _, aerr := hashFile(source)
	b, _, berr := hashFile(target)
	if aerr != nil {
		v.block("%s: %v", label, aerr)
	} else if berr != nil {
		v.block("%s was not copied", label)
	} else if a != b {
		v.block("%s differs", label)
	}
}

func checkSessions(ctx context.Context, v *Verification, home *store.Home, snap string, manifest *Manifest, seed uint64) error {
	logs := map[string]string{}
	for _, file := range manifest.Files {
		name := filepath.Base(file.Path)
		if strings.HasPrefix(file.Path, snapDsh+"/sessions/") && (name == "session.v4.jsonl.zstd" || name == "session.v4.jsonl") {
			logs[file.Path] = file.SHA256
		}
	}
	// Only what the import wrote is compared: a session Godbot created (origin 'go')
	// has no source, and events Godbot appended to an imported session follow its
	// source_last_seq (store schema 0003).
	type stored struct {
		path, sum, header string
		count             int
		last              sql.NullInt64
		parent            sql.NullString
	}
	imported := map[string]stored{}
	created := map[string]bool{}
	rows, err := home.Main.QueryContext(ctx, `SELECT id, origin, coalesce(source_path, ''), coalesce(source_sha256, ''), header,
		coalesce(source_events, 0), source_last_seq, parent_id FROM sessions`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, origin string
		var s stored
		if err := rows.Scan(&id, &origin, &s.path, &s.sum, &s.header, &s.count, &s.last, &s.parent); err != nil {
			rows.Close()
			return err
		}
		if origin == "import" {
			imported[id] = s
		} else {
			created[id] = true
		}
	}
	rows.Close()
	v.Checks["sessionsImported"] = len(imported)
	if len(created) > 0 {
		v.Checks["sessionsCreated"] = len(created)
	}
	ids := make([]string, 0, len(imported))
	for id, s := range imported {
		ids = append(ids, id)
		if logs[s.path] != s.sum {
			v.block("session %s was imported from other bytes than the snapshot holds", id)
		}
		var events int
		if err := home.Main.QueryRowContext(ctx, "SELECT count(*) FROM session_events WHERE session_id = ? AND seq <= ?", id, importedThrough(s.last)).Scan(&events); err != nil {
			return err
		}
		if events != s.count {
			v.block("session %s: %d events recorded, %d stored", id, s.count, events)
		}
		if s.parent.Valid {
			if _, ok := imported[s.parent.String]; !ok && !created[s.parent.String] {
				v.warn("session %s names parent %s, which is not imported", id, s.parent.String)
			}
		}
		v.Checks["sessionEvents"] += events
	}
	sort.Strings(ids)
	// A random sample (fixed seed: a verification can be repeated) event by event.
	random := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	random.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	if len(ids) > SampleSessions {
		ids = ids[:SampleSessions]
	}
	for _, id := range ids {
		s := imported[id]
		log, err := v4log.ReadFile(filepath.Join(snap, filepath.FromSlash(s.path)))
		if err != nil {
			v.block("session %s: %v", id, err)
			continue
		}
		if !jsonEqual(log.Header.Raw, []byte(s.header)) {
			v.block("session %s: header differs", id)
		}
		rows, err := home.Main.QueryContext(ctx, "SELECT seq, line FROM session_events WHERE session_id = ? AND seq <= ? ORDER BY seq", id, importedThrough(s.last))
		if err != nil {
			return err
		}
		i := 0
		for rows.Next() {
			var seq int64
			var line string
			rows.Scan(&seq, &line)
			if i >= len(log.Events) || log.Events[i].Seq != seq || string(log.Events[i].Raw) != line {
				v.block("session %s: event %d differs", id, seq)
				break
			}
			i++
		}
		rows.Close()
		if i != len(log.Events) {
			v.block("session %s: %d of %d events match", id, i, len(log.Events))
		}
		v.Checks["sampledSessions"]++
		v.Checks["sampledEvents"] += i
	}
	return nil
}

// importedThrough is the last seq an import wrote; -1 when it wrote no events.
func importedThrough(last sql.NullInt64) int64 {
	if !last.Valid {
		return -1
	}
	return last.Int64
}

// checkSessionSet recomputes which sessions belong to the team from the snapshot and
// compares that with what was imported, in both directions, with each session's
// reason and dsh archived flag.
func checkSessionSet(ctx context.Context, v *Verification, home *store.Home, snap string, manifest *Manifest, team string) error {
	headers := map[string]v4log.Header{}
	for _, file := range manifest.Files {
		name := filepath.Base(file.Path)
		if !strings.HasPrefix(file.Path, snapDsh+"/sessions/") || (name != "session.v4.jsonl.zstd" && name != "session.v4.jsonl") {
			continue
		}
		log, err := v4log.ReadFile(filepath.Join(snap, filepath.FromSlash(file.Path)))
		if err != nil {
			v.block("session log %s: %v", filepath.Base(filepath.Dir(file.Path)), err)
			continue
		}
		headers[log.Header.ID] = log.Header
	}
	im := &importer{snap: snap, team: team, mentionedOnly: map[string]bool{}}
	want, err := im.referencedSessions(headers)
	if err != nil {
		return err
	}
	archived, err := im.archivedSessions()
	if err != nil {
		return err
	}
	rows, err := home.Main.QueryContext(ctx, "SELECT id, reason, archived FROM sessions WHERE origin = 'import'")
	if err != nil {
		return err
	}
	got := map[string]bool{}
	for rows.Next() {
		var id, reason string
		var flag int
		if err := rows.Scan(&id, &reason, &flag); err != nil {
			rows.Close()
			return err
		}
		got[id] = true
		if expected, ok := want[id]; !ok {
			v.block("session %s was imported but does not belong to the team", id)
		} else if expected != reason {
			v.block("session %s: reason %s, expected %s", id, reason, expected)
		}
		if (flag == 1) != archived[id] {
			v.block("session %s: archived flag differs from dsh", id)
		}
		v.Checks["sessionReason:"+reason]++
	}
	rows.Close()
	for id := range want {
		if _, logged := headers[id]; logged && !got[id] {
			v.block("session %s belongs to the team but was not imported", id)
		}
	}
	return nil
}

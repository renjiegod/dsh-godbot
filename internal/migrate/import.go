package migrate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/renjiegod/godbot/internal/session/v4log"
	"github.com/renjiegod/godbot/internal/store"
)

// Options tune an import.
type Options struct {
	Vault Vault
	// Interrupt, for tests: called before each step and each session; returning
	// true stops the import there as a crash would (without cleanup).
	Interrupt func(step string, n int) bool
}

// ErrInterrupted is returned when Options.Interrupt stopped the import.
var ErrInterrupted = errors.New("import interrupted")

// Report summarizes an import. It never contains secret values or message text.
type Report struct {
	SourceVersion     string         `json:"sourceVersion,omitempty"`
	TeamDirectory     string         `json:"teamDirectory"`
	Revision          int64          `json:"revision"`
	Entities          map[string]int `json:"entities"`
	TeamFields        int            `json:"teamFields"`
	Settings          []string       `json:"settings"`
	Tables            map[string]int `json:"tables"`
	History           map[string]int `json:"history"`
	Files             int            `json:"files"`
	Trees             map[string]int `json:"trees"`
	SessionLogs       int            `json:"sessionLogs"`
	SessionsImported  int            `json:"sessionsImported"`
	SessionsSkipped   int            `json:"sessionsSkipped"` // already imported from the same bytes
	SessionsUnrelated int            `json:"sessionsUnrelated"`
	// Why each imported session belongs to the team: ref, archivedCLI, descendant.
	SessionReasons map[string]int `json:"sessionReasons"`
	// Logged sessions state.json names somewhere the rule does not count (kept out).
	SessionsMentionedOnly int               `json:"sessionsMentionedOnly"`
	Events                int               `json:"events"`
	TornFrames            int               `json:"tornFrames"`
	TornTails             int               `json:"tornTails"`
	SuppressedLines       int               `json:"suppressedLines"`
	ParseFailures         []string          `json:"parseFailures"`
	MissingSessions       []string          `json:"missingSessions"`
	VaultItems            int               `json:"vaultItems"`
	StepsSkipped          []string          `json:"stepsSkipped"`
	Elapsed               map[string]string `json:"elapsed"`
}

// The keyed state.json fields: each value is one entity per ID.
var keyedFields = map[string]bool{
	"bots": true, "rooms": true, "agents": true, "works": true, "abandonedWorks": true, "requests": true,
	"botInbox": true, "questions": true, "views": true, "botGoals": true, "closedCards": true,
	"roomBatches": true, "exchangeTurns": true, "scheduleCheckIns": true, "secretRequests": true,
	"connectorRequests": true, "mailRequests": true, "localAgents": true, "switching": true,
	"closedViews": true, "btwCards": true, "capabilities": true,
}

type importer struct {
	ctx           context.Context
	snap          string // snapshot root (…/source)
	manifest      *Manifest
	home          *store.Home
	homeDir       string
	opt           Options
	report        *Report
	godbot        string // snapshot path of dsh/godbot/<profile>
	team          string // snapshot path of the team directory
	mentionedOnly map[string]bool
}

// Import builds (or continues building) a Godbot home in homeDir from the snapshot
// in migrationDir.
func Import(ctx context.Context, migrationDir, homeDir string, opt Options) (*Report, error) {
	manifest, err := ReadManifest(migrationDir)
	if err != nil {
		return nil, fmt.Errorf("read snapshot manifest: %w", err)
	}
	if opt.Vault == nil {
		return nil, errors.New("an import needs a vault for credential values")
	}
	digest, err := manifestDigest(migrationDir)
	if err != nil {
		return nil, err
	}
	// The checkpoints in a home vouch for one snapshot. Before anything is written
	// (home, schema migration, backup, vault): the snapshot is unchanged, this run
	// holds the home's lock, and an existing home belongs to this snapshot.
	release, err := preflight(ctx, migrationDir, homeDir, manifest, digest)
	if err != nil {
		return nil, err
	}
	defer release()
	home, err := store.OpenHome(ctx, homeDir)
	if err != nil {
		return nil, err
	}
	defer home.Close()
	if err := bindSource(ctx, home, digest); err != nil {
		return nil, err
	}
	snap := filepath.Join(migrationDir, "source")
	im := &importer{ctx: ctx, snap: snap, manifest: manifest, home: home, homeDir: homeDir, opt: opt,
		godbot: filepath.Join(snap, snapDsh, "godbot", manifest.Profile), mentionedOnly: map[string]bool{},
		report: &Report{TeamDirectory: manifest.TeamDirectory, Entities: map[string]int{}, Tables: map[string]int{}, History: map[string]int{},
			Trees: map[string]int{}, SessionReasons: map[string]int{}, Elapsed: map[string]string{}, ParseFailures: []string{}, MissingSessions: []string{}, StepsSkipped: []string{}, Settings: []string{}}}
	im.team = filepath.Join(im.godbot, manifest.TeamDirectory)
	steps := []struct {
		name string
		run  func() error
	}{
		{"team", im.importTeam},
		{"settings", im.importSettings},
		{"godbot-db", im.importGodbotDB},
		{"usage", im.importUsage},
		{"history", im.importHistory},
		{"storages", im.importStorages},
		{"model", im.importModel},
		{"files", im.importFiles},
		{"trees", im.importTrees},
		{"sessions", im.importSessions},
	}
	for i, step := range steps {
		if opt.Interrupt != nil && opt.Interrupt(step.name, i) {
			return im.report, ErrInterrupted
		}
		done, err := im.stepDone(step.name)
		if err != nil {
			return nil, err
		}
		started := time.Now()
		// Sessions keep their own per-session checkpoints and always run, to resume.
		if done && step.name != "sessions" {
			im.report.StepsSkipped = append(im.report.StepsSkipped, step.name)
			continue
		}
		if err := step.run(); err != nil {
			if errors.Is(err, ErrInterrupted) {
				return im.report, err
			}
			return im.report, fmt.Errorf("import step %s: %w", step.name, err)
		}
		im.report.Elapsed[step.name] = time.Since(started).Round(time.Millisecond).String()
		if err := im.markStep(step.name); err != nil {
			return nil, err
		}
	}
	if err := im.setMeta(map[string]string{"importComplete": "true"}); err != nil {
		return nil, err
	}
	return im.report, nil
}

func (im *importer) stepDone(step string) (bool, error) {
	var state string
	err := im.home.Main.QueryRowContext(im.ctx, "SELECT state FROM import_steps WHERE step = ?", step).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return state == "done", err
}

func (im *importer) markStep(step string) error {
	_, err := im.home.Main.ExecContext(im.ctx, "INSERT INTO import_steps(step, state) VALUES (?, 'done') ON CONFLICT(step) DO UPDATE SET state = 'done'", step)
	return err
}

func (im *importer) setMeta(values map[string]string) error {
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range sortedKeys(values) {
		if _, err := tx.Exec("INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, values[key]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ---------------------------------------------------------------------------
// state.json

// orderedFields splits a JSON object into its fields in source order.
func orderedFields(raw []byte) ([]string, []json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, nil, err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, nil, errors.New("not a JSON object")
	}
	var keys []string
	var values []json.RawMessage
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
		values = append(values, value)
	}
	return keys, values, nil
}

func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func (im *importer) importTeam() error {
	data, err := os.ReadFile(filepath.Join(im.team, "state.json"))
	if err != nil {
		return err
	}
	keys, values, err := orderedFields(data)
	if err != nil {
		return fmt.Errorf("state.json: %w", err)
	}
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"team_fields", "entities"} {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	var revision int64
	var workspaceID string
	for i, key := range keys {
		value := values[i]
		if key == "revision" {
			if err := json.Unmarshal(value, &revision); err != nil {
				return fmt.Errorf("state.json revision: %w", err)
			}
		}
		if key == "workspaceId" {
			_ = json.Unmarshal(value, &workspaceID)
		}
		if keyedFields[key] && isObject(value) {
			ids, entities, err := orderedFields(value)
			if err != nil {
				return fmt.Errorf("state.json %s: %w", key, err)
			}
			if len(ids) == 0 {
				// An empty keyed field stays a plain field, so it is still there.
				if _, err := tx.Exec("INSERT INTO team_fields(name, value) VALUES (?, ?)", key, string(value)); err != nil {
					return err
				}
				im.report.TeamFields++
				continue
			}
			for position, id := range ids {
				if _, err := tx.Exec("INSERT INTO entities(kind, id, position, data) VALUES (?, ?, ?, ?)", key, id, position, string(entities[position])); err != nil {
					return fmt.Errorf("state.json %s %s: %w", key, id, err)
				}
			}
			im.report.Entities[key] = len(ids)
			continue
		}
		if _, err := tx.Exec("INSERT INTO team_fields(name, value) VALUES (?, ?)", key, string(value)); err != nil {
			return fmt.Errorf("state.json %s: %w", key, err)
		}
		im.report.TeamFields++
	}
	im.report.Revision = revision
	version := ""
	if pkg, err := os.ReadFile(filepath.Join(im.snap, snapDsh, "profiles", im.manifest.Profile, "node_modules", "dsh-godbot", "package.json")); err == nil {
		var info struct{ Version string }
		if json.Unmarshal(pkg, &info) == nil {
			version = info.Version
		}
	}
	im.report.SourceVersion = version
	order, _ := json.Marshal(keys)
	metaValues := map[string]string{
		"revision": fmt.Sprint(revision), "sourceVersion": version, "teamDirectory": im.manifest.TeamDirectory,
		"sourceProfile": im.manifest.Profile, "teamFieldOrder": string(order),
		// The team's own work folder stays at its original absolute path.
		"teamWorkFolder": im.sourceWorkFolder(workspaceID),
		"filesRoot":      store.FilesDir,
	}
	for _, key := range sortedKeys(metaValues) {
		if _, err := tx.Exec("INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, metaValues[key]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// sourceWorkFolder preserves the JS team's selected workspace. With no saved
// selection, its default folder is alongside the original team state.
func (im *importer) sourceWorkFolder(workspaceID string) string {
	if workspaceID != "" {
		data, err := os.ReadFile(filepath.Join(im.snap, snapDsh, "storages", "workspace.json"))
		if err == nil {
			var registry struct {
				Tables struct {
					Workspaces map[string]struct {
						Path string `json:"path"`
					} `json:"workspaces"`
				} `json:"tables"`
			}
			if json.Unmarshal(data, &registry) == nil {
				if dir := registry.Tables.Workspaces[workspaceID].Path; filepath.IsAbs(dir) {
					return filepath.Clean(dir)
				}
			}
		}
	}
	return filepath.Join(im.manifest.DshHome, "godbot", im.manifest.Profile, im.manifest.TeamDirectory, "workspace")
}

// ---------------------------------------------------------------------------
// Settings documents

func settingsDocument(entry fs.DirEntry) bool {
	name := entry.Name()
	return entry.Type().IsRegular() && strings.HasSuffix(name, ".json") && name != "state.json" && name != bridgeReadingsFile
}

func (im *importer) importSettings() error {
	type doc struct{ name, path string }
	var docs []doc
	for _, dir := range []string{im.godbot, im.team} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !settingsDocument(entry) {
				continue
			}
			docs = append(docs, doc{strings.TrimSuffix(name, ".json"), filepath.Join(dir, name)})
		}
	}
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM settings"); err != nil {
		return err
	}
	for _, d := range docs {
		data, err := os.ReadFile(d.path)
		if err != nil {
			return err
		}
		if !json.Valid(data) {
			return fmt.Errorf("%s is not valid JSON", filepath.Base(d.path))
		}
		if d.name == "secrets" {
			if data, err = im.vaultSecrets(data); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO settings(name, data) VALUES (?, ?)", d.name, string(data)); err != nil {
			return err
		}
		im.report.Settings = append(im.report.Settings, d.name)
	}
	// Sandbox accounts stay where the Lima guests expect them; only their location moves.
	location, _ := json.Marshal(map[string]string{"sandboxAccounts": filepath.Join(im.manifest.ShareHome, "sandbox-accounts")})
	if _, err := tx.Exec("INSERT INTO settings(name, data) VALUES ('locations', ?)", string(location)); err != nil {
		return err
	}
	sort.Strings(im.report.Settings)
	return tx.Commit()
}

// vaultSecrets keeps an encrypted secrets file as it is (only ciphertext); a
// plaintext one has each value moved into the vault and replaced by its item name.
func (im *importer) vaultSecrets(data []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if _, encrypted := doc["ciphertext"]; encrypted {
		return data, nil
	}
	list, _ := doc["secrets"].([]any)
	for _, item := range list {
		secret, ok := item.(map[string]any)
		if !ok {
			continue
		}
		value, ok := secret["value"].(string)
		name, _ := secret["name"].(string)
		if !ok || name == "" {
			continue
		}
		vaultItem := "godbot-secret:" + name
		if err := im.opt.Vault.Put(vaultItem, value); err != nil {
			return nil, err
		}
		im.report.VaultItems++
		delete(secret, "value")
		secret["vaultItem"] = vaultItem
	}
	return json.Marshal(doc)
}

// ---------------------------------------------------------------------------
// SQLite tables: rows copied into the 0.2.71 shapes, column by column

// copyTables copies tables from an attached snapshot database into main, by the
// columns both sides have. Triggers on the target are dropped for the copy and
// recreated, so copied rows do not fire them.
func copyTables(ctx context.Context, db *sql.DB, attached string, tables []string, into string) (map[string]int, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// immutable: the snapshot copy is complete (folded, preflight checked) and must
	// not grow -wal/-shm files while it is read.
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS src", snapshotDSN(attached)); err != nil {
		return nil, err
	}
	defer conn.ExecContext(context.Background(), "DETACH DATABASE src")
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Recreated in their original order, so the schema reads the same every run.
	type trigger struct{ name, text string }
	var triggers []trigger
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT name, sql FROM %s.sqlite_master WHERE type = 'trigger' ORDER BY rowid", into))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, text string
		if err := rows.Scan(&name, &text); err != nil {
			rows.Close()
			return nil, err
		}
		triggers = append(triggers, trigger{name, text})
	}
	rows.Close()
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DROP TRIGGER %s.%q", into, t.name)); err != nil {
			return nil, err
		}
	}
	counts := map[string]int{}
	for _, table := range tables {
		target, err := columns(ctx, tx, into, table)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s.%q", into, table)); err != nil {
			return nil, err
		}
		source, err := columns(ctx, tx, "src", table)
		if err != nil {
			return nil, err
		}
		if len(source) == 0 { // the source version did not have this table yet
			counts[table] = 0
			continue
		}
		var shared []string
		have := map[string]bool{}
		for _, column := range source {
			have[column] = true
		}
		for _, column := range target {
			if have[column] {
				shared = append(shared, fmt.Sprintf("%q", column))
			}
		}
		list := strings.Join(shared, ", ")
		result, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s.%q (%s) SELECT %s FROM src.%q", into, table, list, list, table))
		if err != nil {
			return nil, fmt.Errorf("copy %s: %w", table, err)
		}
		n, _ := result.RowsAffected()
		counts[table] = int(n)
	}
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, t.text); err != nil {
			return nil, err
		}
	}
	return counts, tx.Commit()
}

func columns(ctx context.Context, tx *sql.Tx, schema, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?, ?)", table, schema)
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

// tablesLike lists the tables of db's main schema whose names match pattern.
func tablesLike(ctx context.Context, db *sql.DB, pattern string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name GLOB ? ORDER BY name", pattern)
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

func (im *importer) importGodbotDB() error {
	path := filepath.Join(im.godbot, "godbot.sqlite3")
	if _, err := os.Stat(path); err != nil {
		return nil // a team that never opened the board or the task store
	}
	board, err := tablesLike(im.ctx, im.home.Main, "board_*")
	if err != nil {
		return err
	}
	counts, err := copyTables(im.ctx, im.home.Main, path, append([]string{"records"}, board...), "main")
	for table, n := range counts {
		im.report.Tables[table] = n
	}
	return err
}

func (im *importer) importUsage() error {
	path := filepath.Join(im.team, "usage.sqlite")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	counts, err := copyTables(im.ctx, im.home.Main, path, []string{"calls", "marks", "owners", "kinds"}, "main")
	for table, n := range counts {
		im.report.Tables[table] = n
	}
	return err
}

func (im *importer) importHistory() error {
	path := filepath.Join(im.team, "execution.sqlite")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	counts, err := copyTables(im.ctx, im.home.History, path, []string{"execution_turns", "execution_events", "execution_restarts"}, "main")
	for table, n := range counts {
		im.report.History[table] = n
	}
	return err
}

// ---------------------------------------------------------------------------
// dsh storages, model configuration, credentials

func (im *importer) importStorages() error {
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM dsh_storages"); err != nil {
		return err
	}
	for _, name := range []string{"workspace", "schedule"} {
		data, err := os.ReadFile(filepath.Join(im.snap, snapDsh, "storages", name+".json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !json.Valid(data) {
			return fmt.Errorf("storages/%s.json is not valid JSON", name)
		}
		if _, err := tx.Exec("INSERT INTO dsh_storages(name, data) VALUES (?, ?)", name, string(data)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// The cordis.patch.yml sections a Go host takes over.
var modelSections = map[string]bool{"llm-deepseek": true, "llm-pi-ai": true, "agent-default-model": true, "permission": true, "approval": true, "sandbox-policy": true}

func (im *importer) importModel() error {
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"model_config", "credential_refs"} {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	patch, err := os.ReadFile(filepath.Join(im.snap, snapDsh, "profiles", im.manifest.Profile, "cordis.patch.yml"))
	if err == nil {
		var entries []map[string]any
		if err := yaml.Unmarshal(patch, &entries); err != nil {
			return fmt.Errorf("cordis.patch.yml: %w", err)
		}
		for _, entry := range entries {
			id, _ := entry["id"].(string)
			if !modelSections[id] {
				continue
			}
			data, err := json.Marshal(entry)
			if err != nil {
				return fmt.Errorf("cordis.patch.yml %s: %w", id, err)
			}
			if _, err := tx.Exec("INSERT INTO model_config(id, data) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET data = excluded.data", id, string(data)); err != nil {
				return err
			}
		}
	}
	credentials, err := os.ReadFile(filepath.Join(im.snap, snapDsh, ".credentials.yaml"))
	if err == nil {
		var doc struct {
			Version int                       `yaml:"version"`
			Refs    map[string]string         `yaml:"refs"`
			Records map[string]map[string]any `yaml:"records"`
		}
		if err := yaml.Unmarshal(credentials, &doc); err != nil {
			// The parser's message can quote the offending line, which holds a secret.
			return errors.New(".credentials.yaml is not a credentials document")
		}
		for _, ref := range sortedKeys(doc.Refs) {
			value := doc.Refs[ref]
			item := "godbot-credential:" + ref
			if err := im.opt.Vault.Put(item, value); err != nil {
				return err
			}
			im.report.VaultItems++
			if _, err := tx.Exec("INSERT INTO credential_refs(ref, vault_item, kind) VALUES (?, ?, 'ref')", ref, item); err != nil {
				return err
			}
		}
		keys := make([]string, 0, len(doc.Records))
		for key := range doc.Records {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			record := doc.Records[key]
			value, err := json.Marshal(record)
			if err != nil {
				return fmt.Errorf("credential record %s does not convert to JSON", key)
			}
			item := "godbot-credential-record:" + key
			if err := im.opt.Vault.Put(item, string(value)); err != nil {
				return err
			}
			im.report.VaultItems++
			if _, err := tx.Exec("INSERT INTO credential_refs(ref, vault_item, kind) VALUES (?, ?, 'record')", key, item); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Files: attachments, and team directories copied as they are

// copyTree copies a snapshot tree into the home and records each file.
func (im *importer) copyTree(tx *sql.Tx, from, to, tree string, table string) (int, error) {
	count := 0
	err := filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(from, path)
		target := filepath.Join(to, rel)
		if _, err := os.Stat(target); err == nil {
			os.Remove(target)
		}
		file, err := copyFile(path, target)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if table == "files" {
			_, err = tx.Exec("INSERT INTO files(path, sha256, bytes) VALUES (?, ?, ?) ON CONFLICT(path) DO UPDATE SET sha256 = excluded.sha256, bytes = excluded.bytes", rel, file.SHA256, file.Bytes)
		} else {
			_, err = tx.Exec("INSERT INTO copied_files(tree, path, sha256, bytes) VALUES (?, ?, ?, ?) ON CONFLICT(tree, path) DO UPDATE SET sha256 = excluded.sha256, bytes = excluded.bytes", tree, rel, file.SHA256, file.Bytes)
		}
		count++
		return err
	})
	return count, err
}

func (im *importer) importFiles() error {
	from := filepath.Join(im.snap, snapDsh, "attachments", "v1")
	if _, err := os.Stat(from); err != nil {
		return nil
	}
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM files"); err != nil {
		return err
	}
	n, err := im.copyTree(tx, from, filepath.Join(im.homeDir, store.FilesDir), "files", "files")
	if err != nil {
		return err
	}
	im.report.Files = n
	return tx.Commit()
}

// importTrees copies every directory of the team directory (memory, ledger,
// learning, browser-profiles, side, btw, avatars, skills, handoff-results, im,
// group-logs, …) into the home under the same name. The snapshot already left out
// the work folder and the logs.
func (im *importer) importTrees() error {
	entries, err := os.ReadDir(im.team)
	if err != nil {
		return err
	}
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM copied_files"); err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		n, err := im.copyTree(tx, filepath.Join(im.team, entry.Name()), filepath.Join(im.homeDir, entry.Name()), entry.Name(), "copied_files")
		if err != nil {
			return err
		}
		im.report.Trees[entry.Name()] = n
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Session logs

var sessionID = regexp.MustCompile(`session-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// teamState is the part of state.json that names sessions.
type teamState struct {
	Bots map[string]struct {
		SessionID string `json:"sessionId"`
		Segments  []part `json:"segments"`
		OpenParts []struct {
			part
			Segments []part `json:"segments"`
		} `json:"openParts"`
	} `json:"bots"`
	Rooms map[string]struct {
		SessionID string            `json:"sessionId"`
		Sessions  map[string]any    `json:"sessions"`
		Parts     []part            `json:"parts"`
		Segments  map[string][]part `json:"segments"`
	} `json:"rooms"`
	PrivateArchives []struct {
		ID         string `json:"id"`
		SessionIDs []any  `json:"sessionIds"`
	} `json:"privateArchives"`
	Agents map[string]struct {
		Sessions []string `json:"sessions"`
	} `json:"agents"`
	LocalAgents struct {
		Sessions map[string]json.RawMessage `json:"sessions"`
	} `json:"localAgents"`
	// Turns of a session that were Bot-to-Bot exchanges, keyed by session ID
	// (core/turns.js); the session views hide them.
	ExchangeTurns map[string]json.RawMessage `json:"exchangeTurns"`
}

type part struct {
	SessionID string `json:"sessionId"`
}

// sessionRefs is the frozen JS rule (src/host/backup-files.js sessionRefs): Bots and
// their current, earlier and open parts; groups, their own and member sessions and
// parts; private archives; the DSH Agent's sessions.
func sessionRefs(state teamState) map[string]bool {
	known := map[string]bool{}
	add := func(id string) {
		if id != "" {
			known[id] = true
		}
	}
	for id, bot := range state.Bots {
		add(id)
		add(bot.SessionID)
		for _, p := range bot.Segments {
			add(p.SessionID)
		}
		for _, open := range bot.OpenParts {
			add(open.SessionID)
			for _, p := range open.Segments {
				add(p.SessionID)
			}
		}
	}
	for id, room := range state.Rooms {
		add(id)
		add(room.SessionID)
		for _, value := range room.Sessions {
			if s, ok := value.(string); ok {
				add(s)
			}
		}
		for _, p := range room.Parts {
			add(p.SessionID)
		}
		for _, list := range room.Segments {
			for _, p := range list {
				add(p.SessionID)
			}
		}
	}
	for _, entry := range state.PrivateArchives {
		add(entry.ID)
		for _, value := range entry.SessionIDs {
			if s, ok := value.(string); ok {
				add(s)
			}
		}
	}
	for _, agent := range state.Agents {
		for _, id := range agent.Sessions {
			add(id)
		}
	}
	return known
}

// Why a session belongs to the team.
const (
	reasonRef        = "ref"           // sessionRefs
	reasonArchivedCL = "archivedCLI"   // archived in dsh and still bound to a native CLI session by Godbot
	reasonExchange   = "exchangeTurns" // keyed in Godbot's exchange-turn index
	reasonDescendant = "descendant"    // a subagent or fork of one of these
)

// referencedSessions is the set the import keeps, each with its reason:
//   - sessionRefs(state.json);
//   - a session Godbot still binds to a native CLI session (state.localAgents.sessions)
//     that dsh lists as archived (storages/workspace.json global.archivedSessionIds):
//     an archived local-agent conversation the roster no longer names. An archived
//     session without such a binding is dsh's, not Godbot's;
//   - a session keyed in state.exchangeTurns, Godbot's index of the Bot-to-Bot turns
//     inside a session;
//   - every descendant of those through the headers' parentSession.
//
// Only these structured fields count. A session ID that appears in message text,
// tool output or any other value is a mention, not ownership.
func (im *importer) referencedSessions(headers map[string]v4log.Header) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(im.team, "state.json"))
	if err != nil {
		return nil, err
	}
	var state teamState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("state.json: %w", err)
	}
	reasons := map[string]string{}
	for id := range sessionRefs(state) {
		reasons[id] = reasonRef
	}
	archived, err := im.archivedSessions()
	if err != nil {
		return nil, err
	}
	for id := range state.LocalAgents.Sessions {
		if _, ok := reasons[id]; !ok && archived[id] {
			reasons[id] = reasonArchivedCL
		}
	}
	for id := range state.ExchangeTurns {
		if _, ok := reasons[id]; !ok {
			reasons[id] = reasonExchange
		}
	}
	for changed := true; changed; {
		changed = false
		for id, header := range headers {
			if _, ok := reasons[id]; !ok && header.ParentSession != "" {
				if _, parent := reasons[header.ParentSession]; parent {
					reasons[id] = reasonDescendant
					changed = true
				}
			}
		}
	}
	// Diagnostics only, never ownership: logged session IDs that appear anywhere else
	// in state.json's text, which the rule above leaves out.
	for _, id := range sessionID.FindAllString(string(data), -1) {
		if _, ok := reasons[id]; !ok {
			if _, logged := headers[id]; logged {
				im.mentionedOnly[id] = true
			}
		}
	}
	return reasons, nil
}

// archivedSessions reads dsh's archived list (storages/workspace.json).
func (im *importer) archivedSessions() (map[string]bool, error) {
	out := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(im.snap, snapDsh, "storages", "workspace.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Global struct {
			ArchivedSessionIDs []string `json:"archivedSessionIds"`
		} `json:"global"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("storages/workspace.json: %w", err)
	}
	for _, id := range doc.Global.ArchivedSessionIDs {
		out[id] = true
	}
	return out, nil
}

func (im *importer) importSessions() error {
	var logs []string
	for _, file := range im.manifest.Files {
		name := filepath.Base(file.Path)
		if strings.HasPrefix(file.Path, snapDsh+"/sessions/") && (name == "session.v4.jsonl.zstd" || name == "session.v4.jsonl") {
			logs = append(logs, file.Path)
		}
	}
	sort.Strings(logs)
	sums := map[string]string{}
	for _, file := range im.manifest.Files {
		sums[file.Path] = file.SHA256
	}
	im.report.SessionLogs = len(logs)
	// First pass: every header (the referenced set needs them all), and the
	// counts. Events are not kept: the second pass decodes one session at a time.
	type found struct {
		path                 string
		header               v4log.Header
		events               int
		torn, tail, suppress int
	}
	byID := map[string]found{}
	headers := map[string]v4log.Header{}
	for _, rel := range logs {
		log, err := v4log.ReadFile(filepath.Join(im.snap, filepath.FromSlash(rel)))
		if err != nil {
			im.report.ParseFailures = append(im.report.ParseFailures, filepath.Base(filepath.Dir(rel))+": "+strings.TrimPrefix(err.Error(), filepath.Join(im.snap, filepath.FromSlash(rel))+": "))
			continue
		}
		if previous, ok := byID[log.Header.ID]; ok {
			return fmt.Errorf("session %s has two logs: %s and %s", log.Header.ID, previous.path, rel)
		}
		byID[log.Header.ID] = found{path: rel, header: log.Header, events: len(log.Events), torn: boolInt(log.TornFrame), tail: log.TornTail, suppress: log.Suppressed}
		headers[log.Header.ID] = log.Header
	}
	if len(im.report.ParseFailures) > 0 {
		return fmt.Errorf("%d session logs did not parse", len(im.report.ParseFailures))
	}
	referenced, err := im.referencedSessions(headers)
	if err != nil {
		return err
	}
	archived, err := im.archivedSessions()
	if err != nil {
		return err
	}
	for id, reason := range referenced {
		if _, ok := headers[id]; !ok {
			im.report.MissingSessions = append(im.report.MissingSessions, id)
			continue
		}
		im.report.SessionReasons[reason]++
	}
	im.report.SessionsMentionedOnly = len(im.mentionedOnly)
	sort.Strings(im.report.MissingSessions)
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	n := 0
	for _, id := range ids {
		entry := byID[id]
		im.report.TornFrames += entry.torn
		if entry.tail > 0 {
			im.report.TornTails++
		}
		im.report.SuppressedLines += entry.suppress
		reason, ok := referenced[id]
		if !ok {
			im.report.SessionsUnrelated++
			continue
		}
		if im.opt.Interrupt != nil && im.opt.Interrupt("session", n) {
			return ErrInterrupted
		}
		n++
		sum := sums[entry.path]
		var existing string
		err := im.home.Main.QueryRowContext(im.ctx, "SELECT source_sha256 FROM sessions WHERE id = ? AND origin = 'import'", id).Scan(&existing)
		if err == nil && existing == sum {
			im.report.SessionsSkipped++
			im.report.Events += entry.events
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		log, err := v4log.ReadFile(filepath.Join(im.snap, filepath.FromSlash(entry.path)))
		if err != nil {
			return err
		}
		if err := im.writeSession(log, entry.path, sum, reason, archived[id]); err != nil {
			return fmt.Errorf("session %s: %w", id, err)
		}
		im.report.SessionsImported++
		im.report.Events += len(log.Events)
	}
	return nil
}

// writeSession stores one session and its events in one transaction: its row in
// sessions is the checkpoint a resumed import trusts.
func (im *importer) writeSession(log *v4log.Log, rel, sum, reason string, archived bool) error {
	tx, err := im.home.Main.BeginTx(im.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := log.Header.ID
	if _, err := tx.Exec("DELETE FROM session_events WHERE session_id = ?", id); err != nil {
		return err
	}
	// A session this host created is never replaced: its ID then collides below.
	if _, err := tx.Exec("DELETE FROM sessions WHERE id = ? AND origin = 'import'", id); err != nil {
		return err
	}
	stmt, err := tx.Prepare("INSERT INTO session_events(session_id, seq, type, time, line) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, event := range log.Events {
		if _, err := stmt.Exec(id, event.Seq, event.Type, event.Time, string(event.Raw)); err != nil {
			return fmt.Errorf("event %d: %w", event.Seq, err)
		}
	}
	var parent, last any
	if log.Header.ParentSession != "" {
		parent = log.Header.ParentSession
	}
	if n := len(log.Events); n > 0 {
		last = log.Events[n-1].Seq
	}
	// source_events and source_last_seq keep what the import wrote apart from the
	// events Godbot appends later (store schema 0003).
	if _, err := tx.Exec(`INSERT INTO sessions(id, parent_id, header, created_at, cwd, event_count, last_seq, origin, source_path, source_sha256,
		source_events, source_last_seq, torn_frame, torn_tail_bytes, suppressed_lines, reason, archived)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'import', ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, parent, string(log.Header.Raw), log.Header.CreatedAt, log.Header.Cwd,
		len(log.Events), last, rel, sum, len(log.Events), last, boolInt(log.TornFrame), log.TornTail, log.Suppressed, reason, boolInt(archived)); err != nil {
		return err
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

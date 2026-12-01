package migrate

//lint:file-ignore ST1005 workspace archive errors keep the JS command's messages (src/host/workspace-archive.js)

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/store"
)

var attachmentPath = regexp.MustCompile(`^(?:objects|file-objects)/([0-9a-f]{2})/([0-9a-f]{64})$|^files/([0-9a-f]{2})/([0-9a-f]{64})/[^/]+$`)

// restoreInterrupt, for tests, stops a restore before its nth rename as a crash
// would: the journal stays and nothing is undone.
var restoreInterrupt func(n int) bool

var errInterruptedRestore = errors.New("restore interrupted")

// restoration is one restore being staged: every target is prepared beside its
// final name before any of them moves.
type restoration struct {
	ctx   context.Context
	home  string
	token string
	steps []step
}

// stage adds a target: fill writes the staged copy (or nothing, to set the
// target aside).
func (r *restoration) stage(target string, fill func(staged string) error) error {
	if err := verifyParents(target); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	for _, s := range r.steps {
		if s.Target == target {
			return errors.New("Duplicate restoration target")
		}
	}
	s := step{Target: target, Staged: target + ".godbot-new-" + r.token, Old: target + ".godbot-old-" + r.token, Existed: exists(target)}
	r.steps = append(r.steps, s)
	if fill == nil {
		return nil
	}
	return fill(s.Staged)
}

// verifyParents refuses a target that is a symbolic link or lies under one.
func verifyParents(path string) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("Cannot replace a symbolic link: %s", path)
	}
	for p := filepath.Dir(path); p != filepath.Dir(p); p = filepath.Dir(p) {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Cannot restore through a symbolic link: %s", p)
		}
	}
	return nil
}

// restoreHome replaces the home's team with the bundle's.
func restoreHome(ctx context.Context, home, file, password string, mappings []pathPair) (any, error) {
	sealed, err := regular(file)
	if err != nil {
		return nil, err
	}
	parsed, err := unseal(sealed, password)
	if err != nil {
		return nil, err
	}
	data, _ := parsed.(*jsvalue.Object)
	if data == nil || data.GetString("format") != ArchiveFormat {
		return nil, errors.New("Unsupported workspace backup format")
	}
	rawRecords, isList := jsvalue.Val(data.Get("records")).([]any)
	if !isList {
		return nil, errors.New("Invalid Bot workspace records")
	}
	for _, row := range rawRecords {
		if obj, ok := row.(*jsvalue.Object); ok {
			if c := obj.GetString("collection"); c == "members" || c == "teams" {
				return nil, errors.New("Invalid Bot workspace records")
			}
		}
	}
	mainPath := filepath.Join(home, store.MainDB)
	main, err := openHomeDB(ctx, mainPath, store.MainMigrations)
	if err != nil {
		return nil, err
	}
	prior, err := readTeamState(ctx, main)
	if err != nil {
		main.Close()
		return nil, err
	}
	heads, err := sessionHeads(ctx, main)
	main.Close()
	if err != nil {
		return nil, err
	}
	oldIDs := includeDescendants(archiveSessionRefs(prior), heads)
	state, _ := jsvalue.Val(data.Get("state")).(*jsvalue.Object)
	if state == nil {
		state = jsvalue.NewObject()
	}
	archived := map[string]bool{}
	var logs []*jsvalue.Object
	var logHeads []sessionHead
	for _, item := range data.GetArray("sessions") {
		entry, _ := item.(*jsvalue.Object)
		if entry == nil {
			return nil, errors.New("Invalid or duplicate owned Session")
		}
		logs = append(logs, entry)
		parent, _ := jsvalue.Val(entry.Get("parentSession")).(string)
		logHeads = append(logHeads, sessionHead{entry.GetString("id"), parent})
	}
	direct := archiveSessionRefs(state)
	newIDs := includeDescendants(archiveSessionRefs(state), logHeads)
	sourceDirectory := data.GetString("teamDirectory")
	if sourceDirectory != "team-workspace" && sourceDirectory != "ds-bot" {
		return nil, errors.New("Invalid workspace directory in archive")
	}
	l := layoutOf(home)
	pairs := []pathPair{
		{jsJoin(data.GetString("dir"), sourceDirectory), l.teamHome},
		{data.GetString("dir"), l.dir},
		{data.GetString("home"), l.dshHome},
	}
	if source := data.GetString("godbotHome"); source != "" {
		pairs = append(pairs, pathPair{source, l.teamHome})
	}
	pairs = append(pairs, mappings...)
	mapper := remapper(pairs)
	records := mapFields(rawRecords, mapper, "").([]any)
	for _, row := range records {
		if obj, ok := row.(*jsvalue.Object); ok && obj.GetString("collection") == "githubSources" {
			if value, ok := jsvalue.Val(obj.Get("value")).(*jsvalue.Object); ok {
				value.Set("paused", true)
			}
		}
	}
	for _, id := range data.GetArray("archived") {
		if s, ok := id.(string); ok && newIDs[s] {
			archived[s] = true
		}
	}
	r := &restoration{ctx: ctx, home: home, token: uuid.NewString()}
	previous, err := readJournal(home)
	if err != nil {
		return nil, err
	}
	begun := false
	ownedCount := 0
	fail := func(err error) (any, error) {
		if begun {
			undo(r.steps)
			if previous != nil {
				safeReplace(filepath.Join(home, journalName), jsvalue.Stringify(previous))
			} else {
				os.Remove(filepath.Join(home, journalName))
			}
		} else {
			for _, s := range r.steps {
				if exists(s.Staged) {
					os.RemoveAll(s.Staged)
				}
			}
		}
		return nil, err
	}
	// Both databases are folded first: the staged copies are taken from complete
	// files, and no WAL is left to follow the name when they move.
	if err := foldDatabases(ctx, home); err != nil {
		return nil, err
	}
	donor := donorEntries(data.GetArray("donorFiles"))
	for top := range donor.trees {
		if !managed[top] {
			return fail(errors.New("Invalid workspace member"))
		}
	}
	team := mapFields(portableTeamState(state), mapper, "").(*jsvalue.Object)
	err = r.stage(mainPath, func(staged string) error {
		n, err := r.stageMain(staged, mainPath, team, records, data, logs, direct, newIDs, oldIDs, archived, mapper, donor)
		ownedCount = n
		return err
	})
	if err != nil {
		return fail(err)
	}
	historyPath := filepath.Join(home, store.HistoryDB)
	if err := r.stage(historyPath, func(staged string) error { return r.stageHistory(staged, historyPath, donor) }); err != nil {
		return fail(err)
	}
	// The team directory's folders: the bundle's, and the others set aside.
	for _, name := range managedTrees {
		target := filepath.Join(home, name)
		entries := donor.trees[name]
		if len(entries) == 0 {
			if exists(target) {
				if err := r.stage(target, nil); err != nil {
					return fail(err)
				}
			}
			continue
		}
		if err := r.stage(target, func(staged string) error {
			return unpackTree(staged, rebase(entries, name), nil)
		}); err != nil {
			return fail(err)
		}
	}
	for _, name := range r.otherTrees() {
		if err := r.stage(filepath.Join(home, name), nil); err != nil {
			return fail(err)
		}
	}
	for _, item := range data.GetArray("attachments") {
		entry, _ := item.(*jsvalue.Object)
		if entry == nil {
			return fail(errors.New("Invalid attachment path"))
		}
		path, digest := entry.GetString("path"), entry.GetString("sha256")
		m := attachmentPath.FindStringSubmatch(path)
		if m == nil || len(digest) != 64 || firstOf(m[1], m[3]) != digest[:2] || firstOf(m[2], m[4]) != digest {
			return fail(errors.New("Invalid attachment path"))
		}
		target, err := child(filepath.Join(home, store.FilesDir), path)
		if err != nil {
			return fail(err)
		}
		bytes, err := decodeFile(entry)
		if err != nil {
			return fail(err)
		}
		if exists(target) {
			have, err := regular(target)
			if err != nil {
				return fail(err)
			}
			if sha(have) != digest {
				return fail(errors.New("Conflicting existing attachment"))
			}
			continue
		}
		if err := r.stage(target, func(staged string) error { return os.WriteFile(staged, bytes, 0o600) }); err != nil {
			return fail(err)
		}
	}
	journal := filepath.Join(home, journalName)
	applying := jsvalue.Obj("status", "applying", "steps", stepsValue(r.steps), "previous", previous)
	if err := safeReplace(journal, jsvalue.Stringify(applying)); err != nil {
		return fail(err)
	}
	begun = true
	for i, s := range r.steps {
		if restoreInterrupt != nil && restoreInterrupt(i) {
			return nil, errInterruptedRestore
		}
		if s.Existed {
			if err := os.Rename(s.Target, s.Old); err != nil {
				return fail(err)
			}
		}
		if exists(s.Staged) {
			if err := os.Rename(s.Staged, s.Target); err != nil {
				return fail(err)
			}
		}
	}
	if err := safeReplace(journal, jsvalue.Stringify(jsvalue.Obj("status", "complete", "steps", stepsValue(r.steps)))); err != nil {
		return fail(err)
	}
	if previous != nil && previous.GetString("status") == "complete" {
		for _, s := range stepsOf(jsvalue.Val(previous.Get("steps"))) {
			// Old rollback material can be cleaned up offline.
			os.RemoveAll(s.Old)
		}
	}
	return jsvalue.Obj("restored", true, "sessions", float64(ownedCount), "attachments", float64(len(data.GetArray("attachments"))),
		"records", float64(len(records)), "recovery", "godbot workspace rollback",
		"nativeCliSessions", "Verify the original session and CLI login on this machine."), nil
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func readJournal(home string) (*jsvalue.Object, error) {
	data, err := os.ReadFile(filepath.Join(home, journalName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := jsvalue.Parse(data)
	if err != nil {
		return nil, err
	}
	obj, _ := parsed.(*jsvalue.Object)
	return obj, nil
}

// sessionHeads lists every session of the home with its parent.
func sessionHeads(ctx context.Context, q querier) ([]sessionHead, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, coalesce(parent_id, '') FROM sessions ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var heads []sessionHead
	for rows.Next() {
		var h sessionHead
		if err := rows.Scan(&h.id, &h.parent); err != nil {
			return nil, err
		}
		heads = append(heads, h)
	}
	return heads, rows.Err()
}

// otherTrees are the home's team folders outside the bundle (learning, the Bot
// browser profiles, …): the ones the import copied, and the ones a host makes.
func (r *restoration) otherTrees() []string {
	names := map[string]bool{}
	for name := range teamTrees {
		names[name] = true
	}
	if db, err := store.OpenReadOnly(filepath.Join(r.home, store.MainDB)); err == nil {
		if rows, err := db.QueryContext(r.ctx, "SELECT DISTINCT tree FROM copied_files"); err == nil {
			for rows.Next() {
				var name string
				if rows.Scan(&name) == nil {
					names[name] = true
				}
			}
			rows.Close()
		}
		db.Close()
	}
	var out []string
	for _, name := range sortedNames(names) {
		if managed[name] || name == store.FilesDir || name == store.BackupDir || name == "logs" || strings.Contains(name, "/") {
			continue
		}
		if info, err := os.Lstat(filepath.Join(r.home, name)); err == nil && info.IsDir() {
			out = append(out, name)
		}
	}
	return out
}

func sortedNames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// donor is the bundle's team directory: the folders' entries by top name, and the
// ledger files.
type donor struct {
	trees     map[string][]any
	usage     []byte
	execution []byte
}

func donorEntries(files []any) donor {
	d := donor{trees: map[string][]any{}}
	for _, item := range files {
		f, _ := item.(*jsvalue.Object)
		if f == nil {
			continue
		}
		path := f.GetString("path")
		top := strings.Split(path, "/")[0]
		switch {
		case path == "":
		case path == "usage.sqlite" && !f.Has("directory") && !f.Has("link"):
			d.usage, _ = decodeFile(f)
		case path == "execution.sqlite" && !f.Has("directory") && !f.Has("link"):
			d.execution, _ = decodeFile(f)
		default:
			d.trees[top] = append(d.trees[top], f)
		}
	}
	return d
}

// rebase makes a folder's entries relative to the folder itself.
func rebase(entries []any, name string) []any {
	out := make([]any, 0, len(entries))
	for _, item := range entries {
		f := jsvalue.Clone(item).(*jsvalue.Object)
		f.Set("path", strings.TrimPrefix(strings.TrimPrefix(f.GetString("path"), name), "/"))
		out = append(out, f)
	}
	return out
}

// copyDatabase writes a complete copy of a database file at staged.
func copyDatabase(ctx context.Context, from, staged string) (*sql.DB, error) {
	src, err := sql.Open("sqlite", "file:"+from+"?mode=ro")
	if err != nil {
		return nil, err
	}
	_, err = src.ExecContext(ctx, "VACUUM INTO ?", staged)
	src.Close()
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(staged, 0o600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+staged+"?_pragma=journal_mode(DELETE)&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// withoutTriggers runs fn with the database's triggers dropped, then recreates
// them, so restored rows do not fire them.
func withoutTriggers(ctx context.Context, tx *sql.Tx, fn func() error) error {
	type trigger struct{ name, text string }
	var triggers []trigger
	rows, err := tx.QueryContext(ctx, "SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' ORDER BY rowid")
	if err != nil {
		return err
	}
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.name, &t.text); err != nil {
			rows.Close()
			return err
		}
		triggers = append(triggers, t)
	}
	rows.Close()
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DROP TRIGGER %q", t.name)); err != nil {
			return err
		}
	}
	if err := fn(); err != nil {
		return err
	}
	for _, t := range triggers {
		if _, err := tx.ExecContext(ctx, t.text); err != nil {
			return err
		}
	}
	return nil
}

// stageMain builds the restored godbot.db: a copy of the home's with the team
// replaced. It returns how many sessions it restored.
func (r *restoration) stageMain(staged, live string, team *jsvalue.Object, records []any, data *jsvalue.Object, logs []*jsvalue.Object,
	direct, newIDs, oldIDs, archived map[string]bool, mapper func(string) string, d donor) (int, error) {
	ctx := r.ctx
	db, err := copyDatabase(ctx, live, staged)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := writeTeamState(ctx, tx, team); err != nil {
		return 0, err
	}
	if err := withoutTriggers(ctx, tx, func() error { return restoreRecordsAndBoard(ctx, tx, records, data.GetObject("board")) }); err != nil {
		return 0, err
	}
	for _, name := range teamSettings {
		if _, err := tx.ExecContext(ctx, "DELETE FROM settings WHERE name = ?", name); err != nil {
			return 0, err
		}
	}
	owned, err := restoreSessions(ctx, tx, logs, direct, newIDs, oldIDs, archived, mapper)
	if err != nil {
		return 0, err
	}
	for _, item := range data.GetArray("attachments") {
		entry, _ := item.(*jsvalue.Object)
		if entry == nil {
			continue
		}
		bytes, err := decodeFile(entry)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO files(path, sha256, bytes) VALUES (?, ?, ?)
			ON CONFLICT(path) DO UPDATE SET sha256 = excluded.sha256, bytes = excluded.bytes`, entry.GetString("path"), entry.GetString("sha256"), len(bytes)); err != nil {
			return 0, err
		}
	}
	if err := restoreStorages(ctx, tx, data, newIDs, oldIDs, mapper); err != nil {
		return 0, err
	}
	// The import's file list follows the folders the restore replaced.
	for _, name := range append(append([]string{}, managedTrees...), sortedNames(teamTrees)...) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM copied_files WHERE tree = ?", name); err != nil {
			return 0, err
		}
	}
	for name, entries := range d.trees {
		for _, item := range entries {
			f := item.(*jsvalue.Object)
			if f.Has("directory") || f.Has("link") {
				continue
			}
			bytes, err := decodeFile(f)
			if err != nil {
				return 0, err
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(f.GetString("path"), name), "/")
			if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO copied_files(tree, path, sha256, bytes) VALUES (?, ?, ?, ?)",
				name, rel, f.GetString("sha256"), len(bytes)); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := replaceLedger(ctx, db, d.usage, []string{"calls", "marks", "owners", "kinds"}); err != nil {
		return 0, err
	}
	return owned, db.Close()
}

// writeTeamState replaces state.json's fields and entities, as the import writes
// them, with a revision past both the home's and the bundle's.
func writeTeamState(ctx context.Context, tx *sql.Tx, state *jsvalue.Object) error {
	var current int64
	var text string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'revision'").Scan(&text); err == nil {
		current, _ = strconv.ParseInt(text, 10, 64)
	}
	if v, ok := jsvalue.Val(state.Get("revision")).(float64); ok && int64(v) > current {
		current = int64(v)
	}
	revision := current + 1
	state = jsvalue.Clone(state).(*jsvalue.Object)
	state.Set("revision", float64(revision))
	for _, table := range []string{"team_fields", "entities"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	keys := state.Keys()
	for _, key := range keys {
		value := jsvalue.Val(state.Get(key))
		if obj, ok := value.(*jsvalue.Object); ok && keyedFields[key] && obj.Len() > 0 {
			for position, id := range obj.Keys() {
				if _, err := tx.ExecContext(ctx, "INSERT INTO entities(kind, id, position, data) VALUES (?, ?, ?, ?)",
					key, id, position, string(jsvalue.Stringify(jsvalue.Val(obj.Get(id))))); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO team_fields(name, value) VALUES (?, ?)", key, string(jsvalue.Stringify(value))); err != nil {
			return err
		}
	}
	order := make([]any, len(keys))
	for i, key := range keys {
		order[i] = key
	}
	for key, value := range map[string]string{"revision": strconv.FormatInt(revision, 10), "teamFieldOrder": string(jsvalue.Stringify(order))} {
		if _, err := tx.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value); err != nil {
			return err
		}
	}
	return nil
}

// restoreRecordsAndBoard replaces the records and the board, as the JS restore's
// fresh godbot.sqlite3 held them (workspace-archive.js nativeDatabase).
func restoreRecordsAndBoard(ctx context.Context, tx *sql.Tx, records []any, board *jsvalue.Object) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM records"); err != nil {
		return err
	}
	for _, item := range records {
		row, _ := item.(*jsvalue.Object)
		if row == nil {
			return errors.New("Invalid Bot workspace records")
		}
		collection := row.GetString("collection")
		if credentialCollections[collection] {
			continue
		}
		value := portableRecord(collection, jsvalue.Val(row.Get("value")))
		if _, err := tx.ExecContext(ctx, "INSERT INTO records(seq, collection, id, data) VALUES (?, ?, ?, ?)",
			sqlArg(jsvalue.Val(row.Get("seq")), false), collection, row.GetString("id"), string(jsvalue.Stringify(value))); err != nil {
			return fmt.Errorf("record %s %s: %w", collection, row.GetString("id"), err)
		}
	}
	tables, err := tableNames(ctx, tx, "board_%")
	if err != nil {
		return err
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %q", table)); err != nil {
			return err
		}
	}
	// installBoardIndex on the fresh database: every task and targeted run is dirty.
	for _, statement := range []string{
		"INSERT OR IGNORE INTO board_dirty SELECT 'task',id FROM records WHERE collection='tasks'",
		"INSERT OR IGNORE INTO board_dirty SELECT 'run',id FROM records WHERE collection='automationRuns' AND json_extract(data,'$.targetId') IS NOT NULL",
		"INSERT INTO board_version VALUES(1,1)",
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if board == nil {
		return nil
	}
	if err := insertRows(ctx, tx, "board_cards", []string{"number", "kind", "scope", "source_id", "origin_key", "meta", "summary"}, board.GetArray("cards"), nil); err != nil {
		return err
	}
	if err := insertRows(ctx, tx, "board_requests", []string{"id", "fingerprint", "number", "outcome"}, board.GetArray("requests"), nil); err != nil {
		return err
	}
	discussion := board.GetObject("discussions")
	if discussion == nil {
		return nil
	}
	if err := insertRows(ctx, tx, "board_comments", []string{"seq", "id", "number", "root_id", "parent_id", "data"}, discussion.GetArray("comments"), nil); err != nil {
		return err
	}
	if err := insertRows(ctx, tx, "board_comment_files", []string{"id", "comment_id", "name", "mime", "bytes"}, discussion.GetArray("files"), map[string]bool{"bytes": true}); err != nil {
		return err
	}
	for _, id := range discussion.GetArray("retired") {
		if _, err := tx.ExecContext(ctx, "INSERT INTO board_retired_artifacts(id) VALUES(?)", sqlArg(id, false)); err != nil {
			return err
		}
	}
	if err := insertRows(ctx, tx, "board_artifact_versions", []string{"file_id", "number", "artifact_key", "version", "created"}, discussion.GetArray("versions"), nil); err != nil {
		return err
	}
	runs := discussion.GetArray("runs")
	for _, item := range runs {
		if row, ok := item.(*jsvalue.Object); ok {
			switch row.GetString("state") {
			case "queued", "sending", "sent", "running", "waiting":
				row.Set("state", "unknown")
			}
		}
	}
	if err := insertRows(ctx, tx, "board_comment_runs", []string{"id", "number", "comment_id", "bot_id", "state", "session_id", "turn_id", "reply_id",
		"created", "mode", "bound_id", "bound_turn", "retry_of", "reason"}, runs, nil); err != nil {
		return err
	}
	if err := insertRows(ctx, tx, "board_comment_routes", []string{"number", "bot_id", "session_id"}, discussion.GetArray("routes"), nil); err != nil {
		return err
	}
	return insertRows(ctx, tx, "board_comment_requests", []string{"id", "number", "comment_id", "fingerprint"}, discussion.GetArray("requests"), nil)
}

func tableNames(ctx context.Context, tx *sql.Tx, like string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name LIKE ? ORDER BY name", like)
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

// insertRows writes archive rows into a table by the named columns.
func insertRows(ctx context.Context, tx *sql.Tx, table string, columns []string, rows []any, base64Columns map[string]bool) error {
	if len(rows) == 0 {
		return nil
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = fmt.Sprintf("%q", c)
	}
	insert, err := tx.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %q (%s) VALUES (%s)", table, strings.Join(quoted, ", "),
		strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ")))
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, item := range rows {
		row, _ := item.(*jsvalue.Object)
		args := make([]any, len(columns))
		for i, c := range columns {
			args[i] = sqlArg(jsvalue.Val(row.Get(c)), base64Columns[c])
		}
		if _, err := insert.ExecContext(ctx, args...); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	return nil
}

// sqlArg is a JSON value as node:sqlite binds it.
func sqlArg(v any, base64Blob bool) any {
	switch t := v.(type) {
	case nil:
		return nil
	case float64:
		if t == float64(int64(t)) {
			return int64(t)
		}
		return t
	case bool:
		if t {
			return int64(1)
		}
		return int64(0)
	case string:
		if base64Blob {
			if data, err := base64.StdEncoding.DecodeString(t); err == nil {
				return data
			}
		}
		return t
	}
	return string(jsvalue.Stringify(v))
}

// restoreSessions replaces the old team's sessions with the bundle's.
func restoreSessions(ctx context.Context, tx *sql.Tx, logs []*jsvalue.Object, direct, newIDs, oldIDs, archived map[string]bool, mapper func(string) string) (int, error) {
	for id := range oldIDs {
		if _, err := tx.ExecContext(ctx, "DELETE FROM session_events WHERE session_id = ?", id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id); err != nil {
			return 0, err
		}
	}
	owned := map[string]bool{}
	for _, entry := range logs {
		id, name := entry.GetString("id"), entry.GetString("name")
		bytes, err := decodeFile(entry)
		if err != nil {
			return 0, err
		}
		log, err := decodeLog(name, bytes)
		if err != nil {
			return 0, err
		}
		parent, _ := jsvalue.Val(entry.Get("parentSession")).(string)
		if !newIDs[id] || log.Header.ID != id || log.Header.ParentSession != parent || owned[id] {
			return 0, errors.New("Invalid or duplicate owned Session")
		}
		owned[id] = true
		parsedHeader, err := jsvalue.Parse(log.Header.Raw)
		if err != nil {
			return 0, err
		}
		header := mapFields(parsedHeader, mapper, "").(*jsvalue.Object)
		cwd := header.GetString("cwd")
		rel, err := logRelative(id, cwd, name)
		if err != nil {
			return 0, err
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id = ?", id).Scan(&n); err != nil {
			return 0, err
		}
		if n > 0 && !oldIDs[id] {
			return 0, fmt.Errorf("Session belongs to another workspace: %s", id)
		}
		reason := reasonDescendant
		if direct[id] {
			reason = reasonRef
		}
		var parentArg, last any
		if parent != "" {
			parentArg = parent
		}
		if k := len(log.Events); k > 0 {
			last = log.Events[k-1].Seq
		}
		createdAt := log.Header.CreatedAt
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, parent_id, header, created_at, cwd, event_count, last_seq, origin, source_path,
			source_sha256, source_events, source_last_seq, torn_frame, torn_tail_bytes, suppressed_lines, reason, archived)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'import', ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, parentArg, string(jsvalue.Stringify(header)), createdAt, cwd,
			len(log.Events), last, "sessions/"+rel, entry.GetString("sha256"), len(log.Events), last, boolInt(log.TornFrame), log.TornTail,
			log.Suppressed, reason, boolInt(archived[id])); err != nil {
			return 0, err
		}
		insert, err := tx.PrepareContext(ctx, "INSERT INTO session_events(session_id, seq, type, time, line) VALUES (?, ?, ?, ?, ?)")
		if err != nil {
			return 0, err
		}
		for _, event := range log.Events {
			if _, err := insert.ExecContext(ctx, id, event.Seq, event.Type, event.Time, string(event.Raw)); err != nil {
				insert.Close()
				return 0, fmt.Errorf("session %s event %d: %w", id, event.Seq, err)
			}
		}
		insert.Close()
	}
	return len(owned), nil
}

// restoreStorages updates dsh's workspace registry and schedules for the
// restored sessions (workspace-archive.js restore).
func restoreStorages(ctx context.Context, tx *sql.Tx, data *jsvalue.Object, newIDs, oldIDs map[string]bool, mapper func(string) string) error {
	registry, err := storage(ctx, tx, "workspace")
	if err != nil {
		return err
	}
	if registry == nil {
		registry = emptyRegistry()
	}
	tables := registry.GetObject("tables")
	if tables == nil {
		tables = jsvalue.NewObject()
		registry.Set("tables", tables)
	}
	table := tables.GetObject("workspaces")
	if table == nil {
		table = jsvalue.NewObject()
		tables.Set("workspaces", table)
	}
	global := registry.GetObject("global")
	if global == nil {
		global = jsvalue.NewObject()
		registry.Set("global", global)
	}
	ids := func(list []any) []string {
		var out []string
		for _, v := range list {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	unique := func(list []string) []any {
		seen := map[string]bool{}
		out := []any{}
		for _, s := range list {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return out
	}
	for _, item := range data.GetArray("workspaces") {
		ws, _ := item.(*jsvalue.Object)
		if ws == nil {
			return errors.New("Unowned Session in workspace manifest")
		}
		sessionIDs, isList := jsvalue.Val(ws.Get("sessionIds")).([]any)
		if !isList {
			return errors.New("Unowned Session in workspace manifest")
		}
		for _, s := range sessionIDs {
			if name, ok := s.(string); !ok || !newIDs[name] {
				return errors.New("Unowned Session in workspace manifest")
			}
		}
		mapped := mapFields(ws, mapper, "").(*jsvalue.Object)
		id := mapped.GetString("id")
		mapped.Delete("id")
		old := table.GetObject(id)
		if old != nil && old.GetString("path") != mapped.GetString("path") {
			for _, s := range ids(old.GetArray("sessionIds")) {
				if !oldIDs[s] {
					return errors.New("Workspace registry collision")
				}
			}
		}
		// Updating a project path already registered here keeps its other sessions.
		for _, otherID := range table.Keys() {
			other := table.GetObject(otherID)
			if other == nil || otherID == id || other.GetString("path") != mapped.GetString("path") {
				continue
			}
			for _, s := range ids(other.GetArray("sessionIds")) {
				if !oldIDs[s] {
					return fmt.Errorf("A different populated workspace already uses %s", mapped.GetString("path"))
				}
			}
			table.Delete(otherID)
			var kept []string
			for _, x := range ids(global.GetArray("workspaceIds")) {
				if x != otherID {
					kept = append(kept, x)
				}
			}
			global.Set("workspaceIds", unique(kept))
			break
		}
		var merged []string
		for _, s := range ids(old.GetArray("sessionIds")) {
			if !oldIDs[s] {
				merged = append(merged, s)
			}
		}
		merged = append(merged, ids(mapped.GetArray("sessionIds"))...)
		mapped.Set("sessionIds", unique(merged))
		table.Set(id, mapped)
		global.Set("workspaceIds", unique(append(ids(global.GetArray("workspaceIds")), id)))
	}
	for _, key := range [][2]string{{"archivedSessionIds", "archived"}, {"pinnedSessionIds", "pinned"}} {
		var list []string
		for _, s := range ids(global.GetArray(key[0])) {
			if !oldIDs[s] {
				list = append(list, s)
			}
		}
		for _, s := range ids(data.GetArray(key[1])) {
			if newIDs[s] {
				list = append(list, s)
			}
		}
		global.Set(key[0], unique(list))
	}
	if err := putStorage(ctx, tx, "workspace", registry); err != nil {
		return err
	}
	scheduled := data.GetArray("schedules")
	schedule, err := storage(ctx, tx, "schedule")
	if err != nil {
		return err
	}
	if len(scheduled) == 0 && schedule == nil {
		return nil
	}
	if schedule == nil {
		schedule = jsvalue.Obj("unit", jsvalue.Obj("name", "schedule", "version", 2.0), "tables", jsvalue.Obj("tasks", jsvalue.NewObject()))
	}
	tasks := schedule.GetObject("tables").GetObject("tasks")
	if tasks == nil {
		return errors.New("Unowned schedule or conflicting target")
	}
	for _, id := range tasks.Keys() {
		if task, ok := jsvalue.Val(tasks.Get(id)).(*jsvalue.Object); ok && oldIDs[scheduleSession(task)] {
			tasks.Delete(id)
		}
	}
	for _, item := range scheduled {
		pair, _ := item.([]any)
		if len(pair) != 2 {
			return errors.New("Unowned schedule or conflicting target")
		}
		id, _ := pair[0].(string)
		task, _ := pair[1].(*jsvalue.Object)
		if task == nil || !newIDs[scheduleSession(task)] || tasks.Has(id) {
			return errors.New("Unowned schedule or conflicting target")
		}
		task = jsvalue.Clone(task).(*jsvalue.Object)
		if task.GetString("status") == "active" {
			task.Set("status", "paused")
		}
		tasks.Set(id, task)
	}
	return putStorage(ctx, tx, "schedule", schedule)
}

func putStorage(ctx context.Context, tx *sql.Tx, name string, doc *jsvalue.Object) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO dsh_storages(name, data) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET data = excluded.data`, name, string(jsvalue.Stringify(doc)))
	return err
}

// replaceLedger swaps tables for those of a bundle's SQLite ledger (none: empty).
func replaceLedger(ctx context.Context, db *sql.DB, ledger []byte, tables []string) error {
	if ledger == nil {
		for _, table := range tables {
			if _, err := db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %q", table)); err != nil {
				return err
			}
		}
		return nil
	}
	dir, err := os.MkdirTemp("", "godbot-ledger-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "ledger.sqlite")
	if err := os.WriteFile(path, ledger, 0o600); err != nil {
		return err
	}
	_, err = copyTables(ctx, db, path, tables, "main")
	return err
}

// stageHistory builds the restored history.db: the bundle's execution history.
func (r *restoration) stageHistory(staged, live string, d donor) error {
	db, err := copyDatabase(r.ctx, live, staged)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := replaceLedger(r.ctx, db, d.execution, []string{"execution_turns", "execution_events", "execution_restarts"}); err != nil {
		return err
	}
	return db.Close()
}

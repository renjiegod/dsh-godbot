package migrate

//lint:file-ignore ST1005 workspace archive errors keep the JS command's messages (src/host/workspace-archive.js)

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/nodecompat"
	"github.com/renjiegod/godbot/internal/store"
)

// querier reads inside one transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// openHomeDB opens one of the home's databases without migrating it; a schema
// newer than this build is refused.
func openHomeDB(ctx context.Context, path string, steps func() ([]store.Migration, error)) (*sql.DB, error) {
	db, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	list, err := steps()
	if err != nil {
		db.Close()
		return nil, err
	}
	version, err := store.UserVersion(ctx, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	if version > len(list) {
		db.Close()
		return nil, fmt.Errorf("%s has schema version %d; this build knows up to %d", filepath.Base(path), version, len(list))
	}
	return db, nil
}

func checkpoint(ctx context.Context, db *sql.DB, message string) error {
	var busy, logFrames, done int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &done); err != nil || busy != 0 {
		return errors.New(message)
	}
	return nil
}

// readTeamState rebuilds state.json from team_fields and entities: the import's
// field order first, then any field added since, and the current revision.
func readTeamState(ctx context.Context, q querier) (*jsvalue.Object, error) {
	meta := map[string]string{}
	rows, err := q.QueryContext(ctx, "SELECT key, value FROM meta")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return nil, err
		}
		meta[key] = value
	}
	rows.Close()
	fields := map[string]any{}
	rows, err = q.QueryContext(ctx, "SELECT name, value FROM team_fields")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			rows.Close()
			return nil, err
		}
		parsed, err := jsvalue.Parse([]byte(value))
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("team field %s: %w", name, err)
		}
		fields[name] = parsed
	}
	rows.Close()
	rows, err = q.QueryContext(ctx, "SELECT kind, id, data FROM entities ORDER BY kind, position, id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, id, data string
		if err := rows.Scan(&kind, &id, &data); err != nil {
			rows.Close()
			return nil, err
		}
		parsed, err := jsvalue.Parse([]byte(data))
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("%s %s: %w", kind, id, err)
		}
		byID, _ := fields[kind].(*jsvalue.Object)
		if byID == nil {
			byID = jsvalue.NewObject()
			fields[kind] = byID
		}
		byID.Set(id, parsed)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var order []string
	if text := meta["teamFieldOrder"]; text != "" {
		if parsed, err := jsvalue.Parse([]byte(text)); err == nil {
			for _, key := range parsed.([]any) {
				if s, ok := key.(string); ok {
					order = append(order, s)
				}
			}
		}
	}
	state := jsvalue.NewObject()
	for _, key := range order {
		if value, ok := fields[key]; ok {
			state.Set(key, value)
		}
	}
	rest := make([]string, 0, len(fields))
	for key := range fields {
		if !state.Has(key) {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		state.Set(key, fields[key])
	}
	if text, ok := meta["revision"]; ok {
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			state.Set("revision", float64(n))
		}
	}
	return state, nil
}

// portableTeamState drops what belongs to the machine and its owner: connection
// credentials, per-engine launch commands, remote capabilities, phone and IM
// permissions (workspace-archive.js portableTeamState).
func portableTeamState(original *jsvalue.Object) *jsvalue.Object {
	s := jsvalue.Clone(original).(*jsvalue.Object)
	for _, key := range []string{"secrets", "connectors", "providers", "phone", "im", "secretsEncryption", "computer", "browserPlugins", "requests"} {
		s.Delete(key)
	}
	capabilities := s.GetObject("capabilities")
	items := capabilities.GetObject("items")
	if items != nil {
		kept := jsvalue.NewObject()
		for _, key := range items.Keys() {
			item, _ := jsvalue.Val(items.Get(key)).(*jsvalue.Object)
			if item != nil && item.GetString("kind") == "skill" {
				kept.Set(key, item)
			}
		}
		capabilities.Set("items", kept)
		items = kept
	}
	if bots := s.GetObject("bots"); bots != nil {
		for _, id := range bots.Keys() {
			bot, _ := jsvalue.Val(bots.Get(id)).(*jsvalue.Object)
			if bot == nil {
				continue
			}
			kept := []any{}
			for _, key := range bot.GetArray("capabilities") {
				name, _ := key.(string)
				if v, ok := items.Get(name); ok && truthy(v) {
					kept = append(kept, key)
				}
			}
			bot.Set("capabilities", kept)
		}
	}
	if local := s.GetObject("localAgents"); local != nil {
		local.Delete("custom")
	}
	return s
}

// portableRecord leaves the work a restore must not repeat paused or unknown.
func portableRecord(collection string, value any) any {
	obj, ok := value.(*jsvalue.Object)
	if !ok {
		return value
	}
	out := jsvalue.Clone(obj).(*jsvalue.Object)
	switch collection {
	case "usageDeferred":
		if status := obj.GetString("status"); status == "held" || status == "releasing" {
			out.Set("status", "unknown")
			return out
		}
	case "humanPeople":
		out.Set("permissions", jsvalue.NewObject())
		return out
	case "githubSources":
		out.Set("paused", true)
		return out
	case "nativeRoutines":
		if obj.GetString("status") == "active" {
			out.Set("status", "paused")
			out.Set("nextAt", nil)
			out.Set("revision", plusOne(jsvalue.Val(obj.Get("revision"))))
			return out
		}
	}
	return value
}

// plusOne is value.revision + 1.
func plusOne(v any) any {
	switch t := v.(type) {
	case float64:
		return t + 1
	case string:
		return t + "1"
	case bool:
		if t {
			return 2.0
		}
		return 1.0
	case nil:
		return 1.0
	}
	return math.NaN()
}

// readRecords is the records table without credentials, each made portable.
func readRecords(ctx context.Context, q querier) ([]any, error) {
	rows, err := q.QueryContext(ctx, "SELECT seq, collection, id, data FROM records ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var seq int64
		var collection, id, data string
		if err := rows.Scan(&seq, &collection, &id, &data); err != nil {
			return nil, err
		}
		if credentialCollections[collection] {
			continue
		}
		value, err := jsvalue.Parse([]byte(data))
		if err != nil {
			return nil, fmt.Errorf("record %s %s: %w", collection, id, err)
		}
		out = append(out, jsvalue.Obj("collection", collection, "seq", float64(seq), "id", id, "value", portableRecord(collection, value)))
	}
	return out, rows.Err()
}

func hasTable(ctx context.Context, q querier, name string) bool {
	var n int
	return q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = ?", name).Scan(&n) == nil && n > 0
}

// rowObjects reads rows as objects with their column names, the way node:sqlite
// returns them (a BLOB is a Uint8Array, which JSON writes as an index object).
func rowObjects(ctx context.Context, q querier, query string, blobs map[string]bool) ([]any, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := jsvalue.NewObject()
		for i, column := range columns {
			row.Set(column, sqlValue(values[i], blobs[column]))
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func sqlValue(v any, base64Blob bool) any {
	switch t := v.(type) {
	case nil:
		return nil
	case int64:
		return float64(t)
	case float64:
		return t
	case string:
		return t
	case bool:
		if t {
			return 1.0
		}
		return 0.0
	case []byte:
		if base64Blob {
			return base64.StdEncoding.EncodeToString(t)
		}
		index := jsvalue.NewObject()
		for i, b := range t {
			index.Set(strconv.Itoa(i), float64(b))
		}
		return index
	}
	return fmt.Sprint(v)
}

// portableBoard is the board's cards (a draft keeps its summary), its request
// receipts and its discussions (workspace-archive.js portableBoard).
func portableBoard(ctx context.Context, q querier) (any, error) {
	if !hasTable(ctx, q, "board_cards") {
		return nil, nil
	}
	cards, err := rowObjects(ctx, q, "SELECT number,kind,scope,source_id,origin_key,meta,CASE WHEN kind='draft' THEN summary END AS summary FROM board_cards ORDER BY number", nil)
	if err != nil {
		return nil, err
	}
	requests, err := rowObjects(ctx, q, "SELECT id,fingerprint,number,outcome FROM board_requests", nil)
	if err != nil {
		return nil, err
	}
	board := jsvalue.Obj("cards", cards, "requests", requests)
	if hasTable(ctx, q, "board_comments") {
		discussions := jsvalue.NewObject()
		for _, part := range []struct{ name, query string }{
			{"comments", "SELECT * FROM board_comments ORDER BY seq"},
			{"files", "SELECT * FROM board_comment_files ORDER BY rowid"},
			{"runs", "SELECT * FROM board_comment_runs ORDER BY created,rowid"},
			{"routes", "SELECT * FROM board_comment_routes"},
			{"requests", "SELECT * FROM board_comment_requests"},
		} {
			rows, err := rowObjects(ctx, q, part.query, map[string]bool{"bytes": part.name == "files"})
			if err != nil {
				return nil, err
			}
			discussions.Set(part.name, rows)
		}
		retired := []any{}
		if hasTable(ctx, q, "board_retired_artifacts") {
			rows, err := rowObjects(ctx, q, "SELECT id FROM board_retired_artifacts", nil)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				retired = append(retired, jsvalue.Val(row.(*jsvalue.Object).Get("id")))
			}
		}
		discussions.Set("retired", retired)
		versions := []any{}
		if hasTable(ctx, q, "board_artifact_versions") {
			if versions, err = rowObjects(ctx, q, "SELECT * FROM board_artifact_versions", nil); err != nil {
				return nil, err
			}
		}
		discussions.Set("versions", versions)
		board.Set("discussions", discussions)
	}
	return board, nil
}

// storage reads a dsh storage document (storages/<name>.json).
func storage(ctx context.Context, q querier, name string) (*jsvalue.Object, error) {
	var data string
	err := q.QueryRowContext(ctx, "SELECT data FROM dsh_storages WHERE name = ?", name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := jsvalue.Parse([]byte(data))
	if err != nil {
		return nil, err
	}
	obj, _ := parsed.(*jsvalue.Object)
	return obj, nil
}

func emptyRegistry() *jsvalue.Object {
	return jsvalue.Obj("unit", jsvalue.Obj("name", "workspace", "version", 2.0),
		"global", jsvalue.Obj("initialized", true, "workspaceIds", []any{}, "archivedSessionIds", []any{}, "pinnedSessionIds", []any{}),
		"tables", jsvalue.Obj("workspaces", jsvalue.NewObject()))
}

// idSet is a JavaScript Set of ids: membership and insertion order.
type idSet struct {
	order []string
	has   map[string]bool
}

func newIDSet(ids map[string]bool, first []string) *idSet {
	s := &idSet{has: map[string]bool{}}
	for _, id := range first {
		if ids[id] {
			s.add(id)
		}
	}
	rest := make([]string, 0, len(ids))
	for id := range ids {
		if !s.has[id] {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	for _, id := range rest {
		s.add(id)
	}
	return s
}

func (s *idSet) add(id string) {
	if !s.has[id] {
		s.has[id] = true
		s.order = append(s.order, id)
	}
}

// backupHome writes the home's team as a sealed bundle at out.
func backupHome(ctx context.Context, home, profile, out, password string) (any, error) {
	main, err := openHomeDB(ctx, filepath.Join(home, store.MainDB), store.MainMigrations)
	if err != nil {
		return nil, err
	}
	defer main.Close()
	if err := checkpoint(ctx, main, "The Godbot database still has an active writer"); err != nil {
		return nil, err
	}
	history, err := openHomeDB(ctx, filepath.Join(home, store.HistoryDB), store.HistoryMigrations)
	if err != nil {
		return nil, err
	}
	defer history.Close()
	if err := checkpoint(ctx, history, "Stop active SQLite readers and writers before continuing the workspace operation"); err != nil {
		return nil, err
	}
	tx, err := main.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	records, err := readRecords(ctx, tx)
	if err != nil {
		return nil, err
	}
	original, err := readTeamState(ctx, tx)
	if err != nil {
		return nil, err
	}
	state := portableTeamState(original)
	for _, row := range records {
		r := row.(*jsvalue.Object)
		switch r.GetString("collection") {
		case "members", "teams":
			return nil, errors.New("Start the current Bot workspace once before taking a backup.")
		case "botTaskDeliveries":
			value, _ := jsvalue.Val(r.Get("value")).(*jsvalue.Object)
			if s := value.GetString("state"); s == "queued" || s == "sending" || s == "sent" {
				return nil, errors.New("Finish active Bot assignments before taking a workspace backup.")
			}
		}
	}
	refs := archiveSessionRefs(state)
	objects := &orderedSet{}
	sessions, owned, err := ownedSessions(ctx, tx, refs, objects)
	if err != nil {
		return nil, err
	}
	registry, err := storage(ctx, tx, "workspace")
	if err != nil {
		return nil, err
	}
	if registry == nil {
		registry = emptyRegistry()
	}
	workspaceID := state.GetString("workspaceId")
	workspaces := []any{}
	table := registry.GetObject("tables").GetObject("workspaces")
	for _, id := range table.Keys() {
		x, _ := jsvalue.Val(table.Get(id)).(*jsvalue.Object)
		if x == nil {
			continue
		}
		var mine []any
		for _, s := range x.GetArray("sessionIds") {
			if name, ok := s.(string); ok && owned.has[name] {
				mine = append(mine, s)
			}
		}
		if id != workspaceID && len(mine) == 0 {
			continue
		}
		entry := jsvalue.Obj("id", id)
		for _, key := range x.Keys() {
			entry.Set(key, jsvalue.Clone(jsvalue.Val(x.Get(key))))
		}
		if mine == nil {
			mine = []any{}
		}
		entry.Set("sessionIds", mine)
		workspaces = append(workspaces, entry)
	}
	global := registry.GetObject("global")
	filterOwned := func(list []any) []any {
		kept := []any{}
		for _, s := range list {
			if name, ok := s.(string); ok && owned.has[name] {
				kept = append(kept, s)
			}
		}
		return kept
	}
	archived := filterOwned(global.GetArray("archivedSessionIds"))
	// The Go host keeps a Bot's archived parts in sessions.archived.
	listed := map[string]bool{}
	for _, s := range archived {
		listed[s.(string)] = true
	}
	for _, s := range sessions {
		entry := s.(*jsvalue.Object)
		if flagged, _ := entry.Get("archived"); flagged == true && !listed[entry.GetString("id")] {
			archived = append(archived, entry.GetString("id"))
		}
		entry.Delete("archived")
	}
	pinned := filterOwned(global.GetArray("pinnedSessionIds"))
	collectAttachments(state, objects)
	for _, row := range records {
		collectAttachments(jsvalue.Val(row.(*jsvalue.Object).Get("value")), objects)
	}
	donorFiles, err := donorTree(ctx, home, main, history)
	if err != nil {
		return nil, err
	}
	for _, item := range donorFiles {
		f := item.(*jsvalue.Object)
		path := f.GetString("path")
		if !strings.HasPrefix(path, "ledger/") || !strings.HasSuffix(path, ".jsonl") || f.Has("directory") || f.Has("link") {
			continue
		}
		data, err := decodeFile(f)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			parsed, err := jsvalue.Parse([]byte(line))
			if err != nil {
				return nil, err
			}
			collectAttachments(parsed, objects)
		}
	}
	attachments := []any{}
	root := filepath.Join(home, store.FilesDir)
	for _, path := range objects.keys {
		target, err := child(root, path)
		if err != nil {
			return nil, err
		}
		data, err := regular(target)
		if err != nil {
			return nil, err
		}
		if sha(data) != objects.vals[path] {
			return nil, fmt.Errorf("Attachment digest mismatch: %s", objects.vals[path])
		}
		attachments = append(attachments, jsvalue.Obj("path", path, "data", base64.StdEncoding.EncodeToString(data), "sha256", sha(data)))
	}
	schedules := []any{}
	if schedule, err := storage(ctx, tx, "schedule"); err != nil {
		return nil, err
	} else if schedule != nil {
		tasks := schedule.GetObject("tables").GetObject("tasks")
		for _, id := range tasks.Keys() {
			task, _ := jsvalue.Val(tasks.Get(id)).(*jsvalue.Object)
			if owned.has[scheduleSession(task)] {
				schedules = append(schedules, []any{id, task})
			}
		}
	}
	board, err := portableBoard(ctx, tx)
	if err != nil {
		return nil, err
	}
	l := layoutOf(home)
	data := jsvalue.Obj("schedules", schedules, "format", ArchiveFormat, "home", l.dshHome, "dir", l.dir, "teamDirectory", l.teamDirectory,
		"profile", profile, "state", state, "records", records)
	if board != nil {
		data.Set("board", board)
	}
	data.Set("donorFiles", donorFiles)
	data.Set("sessions", sessions)
	data.Set("attachments", attachments)
	data.Set("workspaces", workspaces)
	data.Set("archived", archived)
	data.Set("pinned", pinned)
	// The Go home itself: a Go restore maps its paths straight to the new home.
	data.Set("godbotHome", home)
	sealed, err := seal(data, password)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, nodecompat.FSError(err, "open", out)
	}
	_, werr := file.Write(sealed)
	if werr == nil {
		werr = file.Sync()
	}
	if cerr := file.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, werr
	}
	return jsvalue.Obj("archive", out, "sha256", sha(sealed), "sessions", float64(len(sessions)), "attachments", float64(len(attachments)),
		"records", float64(len(records))), nil
}

// scheduleSession is the session a dsh schedule task runs in.
func scheduleSession(task *jsvalue.Object) string {
	if target := task.GetObject("target"); target != nil {
		if v, ok := target.Get("sessionId"); ok && v != nil {
			s, _ := v.(string)
			return s
		}
	}
	return task.GetString("sessionId")
}

// ownedSessions writes each session the team owns (its refs and their
// descendants) as a v4 log, and collects the attachments the logs name.
func ownedSessions(ctx context.Context, q querier, roots map[string]bool, objects *orderedSet) ([]any, *idSet, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, coalesce(parent_id, ''), header, archived FROM sessions ORDER BY id")
	if err != nil {
		return nil, nil, err
	}
	type found struct {
		header   string
		archived bool
	}
	byID := map[string]found{}
	var heads []sessionHead
	var ids []string
	for rows.Next() {
		var id, parent, header string
		var archived int
		if err := rows.Scan(&id, &parent, &header, &archived); err != nil {
			rows.Close()
			return nil, nil, err
		}
		byID[id] = found{header, archived != 0}
		heads = append(heads, sessionHead{id, parent})
		ids = append(ids, id)
	}
	rows.Close()
	owned := newIDSet(includeDescendants(roots, heads), nil)
	var missing []string
	for _, id := range owned.order {
		if _, ok := byID[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("Missing owned v4 JSONL Session artifacts: %s", strings.Join(missing, ", "))
	}
	sessions := []any{}
	for _, id := range ids {
		if !owned.has[id] {
			continue
		}
		entry := byID[id]
		parsed, err := jsvalue.Parse([]byte(entry.header))
		header, _ := parsed.(*jsvalue.Object)
		if err != nil || header == nil || header.GetString("type") != "session" || jsvalue.Val(header.Get("version")) != 4.0 || header.GetString("id") != id {
			return nil, nil, errors.New("DSH Session header identity mismatch")
		}
		collectAttachments(header, objects)
		var log bytes.Buffer
		log.WriteString(entry.header)
		log.WriteByte('\n')
		events, err := q.QueryContext(ctx, "SELECT line FROM session_events WHERE session_id = ? ORDER BY seq", id)
		if err != nil {
			return nil, nil, err
		}
		for events.Next() {
			var line string
			if err := events.Scan(&line); err != nil {
				events.Close()
				return nil, nil, err
			}
			parsed, err := jsvalue.Parse([]byte(line))
			if err != nil {
				events.Close()
				return nil, nil, err
			}
			collectAttachments(parsed, objects)
			log.WriteString(line)
			log.WriteByte('\n')
		}
		events.Close()
		row := jsvalue.Obj("id", id, "name", "session.v4.jsonl")
		if parent, ok := header.Get("parentSession"); ok && parent != nil {
			row.Set("parentSession", parent)
		}
		row.Set("data", base64.StdEncoding.EncodeToString(log.Bytes()))
		row.Set("sha256", sha(log.Bytes()))
		row.Set("archived", entry.archived)
		sessions = append(sessions, row)
	}
	return sessions, owned, nil
}

// donorTree is the team directory as the JS bundle carries it: the managed
// folders of the home, and the usage ledger and execution history as the SQLite
// files the JS host kept.
func donorTree(ctx context.Context, home string, main, history *sql.DB) ([]any, error) {
	allow := map[string]bool{}
	for _, name := range managedTrees {
		allow[name] = true
	}
	files, err := tree(home, allow)
	if err != nil {
		return nil, err
	}
	for _, ledger := range []struct {
		name   string
		db     *sql.DB
		schema string
		tables []string
	}{
		{"execution.sqlite", history, executionSchema, []string{"execution_turns", "execution_events", "execution_restarts"}},
		{"usage.sqlite", main, usageSchema, []string{"calls", "marks", "owners", "kinds"}},
	} {
		data, err := ledgerFile(ctx, ledger.db, ledger.schema, ledger.tables)
		if err != nil {
			return nil, err
		}
		if data != nil {
			files = append(files, jsvalue.Obj("path", ledger.name, "data", base64.StdEncoding.EncodeToString(data), "sha256", sha(data), "executable", false))
		}
	}
	return files, nil
}

// The JS host's ledgers (core/usage.js LEDGER_VERSION 3, execution-history.js).
const (
	usageSchema = `CREATE TABLE calls (key TEXT PRIMARY KEY, session TEXT NOT NULL, time INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, live INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL, output INTEGER NOT NULL);
CREATE INDEX calls_session ON calls (session);
CREATE TABLE marks (session TEXT PRIMARY KEY, through INTEGER NOT NULL, fold TEXT NOT NULL, sealed INTEGER NOT NULL, listed INTEGER);
CREATE TABLE owners (session TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL);
CREATE TABLE kinds (session TEXT PRIMARY KEY, kind TEXT NOT NULL);
PRAGMA user_version = 3;`
	executionSchema = `CREATE TABLE execution_turns (
  part TEXT NOT NULL, turn INTEGER NOT NULL, started_at TEXT NOT NULL, ended_at TEXT,
  PRIMARY KEY(part, turn)
) STRICT;
CREATE TABLE execution_events (
  seq INTEGER PRIMARY KEY, part TEXT NOT NULL, turn INTEGER NOT NULL, identity TEXT NOT NULL, data TEXT NOT NULL,
  UNIQUE(part, turn, identity)
) STRICT;
CREATE INDEX execution_by_turn ON execution_events(part, turn, seq);
CREATE TABLE execution_restarts (
  part TEXT NOT NULL, turn INTEGER NOT NULL, checkpoint TEXT NOT NULL,
  resumed_turn INTEGER, needs_retry INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(part, turn)
) STRICT;`
)

// ledgerFile writes tables of db into a fresh SQLite file with the JS schema and
// returns its bytes; nil when the tables are empty.
func ledgerFile(ctx context.Context, db *sql.DB, schema string, tables []string) ([]byte, error) {
	total := 0
	for _, table := range tables {
		var n int
		if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %q", table)).Scan(&n); err != nil {
			return nil, err
		}
		total += n
	}
	if total == 0 {
		return nil, nil
	}
	dir, err := os.MkdirTemp("", "godbot-ledger-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "ledger.sqlite")
	out, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		return nil, err
	}
	defer out.Close()
	out.SetMaxOpenConns(1)
	if _, err := out.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	for _, table := range tables {
		if err := copyRows(ctx, db, out, table); err != nil {
			return nil, err
		}
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// copyRows copies one table's rows between databases over the target's columns.
func copyRows(ctx context.Context, from, to *sql.DB, table string) error {
	rows, err := to.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return err
	}
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		columns = append(columns, fmt.Sprintf("%q", name))
	}
	rows.Close()
	list := strings.Join(columns, ", ")
	source, err := from.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %q ORDER BY rowid", list, table))
	if err != nil {
		return err
	}
	defer source.Close()
	tx, err := to.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %q (%s) VALUES (%s)", table, list, strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ")))
	if err != nil {
		return err
	}
	defer insert.Close()
	for source.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := source.Scan(pointers...); err != nil {
			return err
		}
		if _, err := insert.ExecContext(ctx, values...); err != nil {
			return err
		}
	}
	if err := source.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

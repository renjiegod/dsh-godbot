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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/jsvalue"
	"github.com/renjiegod/godbot/internal/store"
)

// seedTeam writes a Go home holding a team: a Main Bot whose chat session has an
// image, a subagent session, an unrelated session, records, a ledger, memory,
// a learning folder, settings and a model route.
type seededTeam struct {
	home, bot, child, other, image string
}

func seedTeam(t *testing.T, home, tag string) seededTeam {
	t.Helper()
	ctx := context.Background()
	h, err := store.OpenHome(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s := seededTeam{home: home, bot: "session-bot-" + tag, child: "session-child-" + tag, other: "session-other-" + tag}
	imageBytes := []byte("image of " + tag)
	sum := sha256.Sum256(imageBytes)
	s.image = hex.EncodeToString(sum[:])
	imagePath := "objects/" + s.image[:2] + "/" + s.image
	write := func(rel string, data []byte) {
		path := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("files/"+imagePath, imageBytes)
	write("memory/team.md", []byte("# Memory of "+tag+"\n"))
	write("ledger/2026-12.jsonl", []byte(`{"note":"`+tag+`"}`+"\n"))
	write("workspace/notes.txt", []byte("notes of "+tag))
	write("learning/state.json", []byte(`{"tag":"`+tag+`"}`))
	exec := func(query string, args ...any) {
		if _, err := h.Main.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	err = h.Write(ctx, func(tx *store.WriteTx) error {
		for key, value := range map[string]string{
			"workspaceId": `"godbot-workspace"`, "mainBotIds": `["` + s.bot + `"]`, "prefs": `{"workDir":"` + filepath.Join(home, "workspace") + `"}`,
			"connectors": `{"tickets":{"token":"never-leaves"}}`, "revision": `7`,
		} {
			if err := tx.SetField(key, json.RawMessage(value)); err != nil {
				return err
			}
		}
		if err := tx.SetMeta("revision", "7"); err != nil {
			return err
		}
		return tx.PutEntity("bots", s.bot, json.RawMessage(`{"id":"`+s.bot+`","name":"Worker `+tag+`","capabilities":[]}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	header := func(id, parent string) string {
		line := `{"type":"session","version":4,"id":"` + id + `","createdAt":1764633600000,"cwd":"` + filepath.Join(home, "workspace") + `"`
		if parent != "" {
			line += `,"parentSession":"` + parent + `"`
		}
		return line + `,"isSeeded":false,"delegationDepth":0}`
	}
	for _, session := range []struct{ id, parent, line string }{
		{s.bot, "", `{"type":"user/message","seq":1,"time":1,"data":{"content":[{"type":"image","attachmentId":"sha256:` + s.image + `","mediaType":"image/png"}]}}`},
		{s.child, s.bot, `{"type":"turn/start","seq":1,"time":1,"data":{"turn":1}}`},
		{s.other, "", `{"type":"turn/start","seq":1,"time":1,"data":{"turn":1}}`},
	} {
		var parent any
		if session.parent != "" {
			parent = session.parent
		}
		exec(`INSERT INTO sessions(id, parent_id, header, created_at, cwd, event_count, last_seq, origin, reason) VALUES (?, ?, ?, 1764633600000, ?, 1, 1, 'go', 'created')`,
			session.id, parent, header(session.id, session.parent), filepath.Join(home, "workspace"))
		var kind struct{ Type string }
		json.Unmarshal([]byte(session.line), &kind)
		exec(`INSERT INTO session_events(session_id, seq, type, time, line) VALUES (?, 1, ?, 1, ?)`, session.id, kind.Type, session.line)
	}
	exec(`INSERT INTO files(path, sha256, bytes) VALUES (?, ?, ?)`, imagePath, s.image, len(imageBytes))
	exec(`INSERT INTO records(collection, id, data) VALUES ('tasks', ?, ?)`, "task-"+tag, `{"id":"task-`+tag+`","ownerId":"`+s.bot+`","status":"reported","evidence":"evidence of `+tag+`"}`)
	exec(`INSERT INTO records(collection, id, data) VALUES ('nativeRoutines', 'routine', '{"id":"routine","status":"active","revision":4,"nextAt":5}')`)
	exec(`INSERT INTO records(collection, id, data) VALUES ('automationGrants', 'grant', '{"id":"grant","token":"never-leaves"}')`)
	exec(`INSERT INTO calls VALUES (?, ?, 1, 'p', 'm', 'chat', 0, 1, 0, 0, 1)`, "call-"+tag, s.bot)
	exec(`INSERT INTO settings(name, data) VALUES ('inflight', '{"turns":{}}'), ('provider-accounts', ?)`, `{"owner":"`+tag+`"}`)
	exec(`INSERT INTO model_config(id, data) VALUES ('llm-deepseek', ?)`, `{"id":"llm-deepseek","owner":"`+tag+`"}`)
	exec(`INSERT INTO dsh_storages(name, data) VALUES ('schedule', ?)`, `{"unit":{"name":"schedule","version":2},"tables":{"tasks":{"sched-`+tag+`":{"target":{"sessionId":"`+s.bot+`"},"status":"active"}}}}`)
	if _, err := h.History.ExecContext(ctx, `INSERT INTO execution_turns VALUES (?, 1, 'a', 'b')`, s.bot); err != nil {
		t.Fatal(err)
	}
	return s
}

// homeDigest lists every table row of both databases and every file of the home
// (the journal, the lock and the set-aside copies left out).
func homeDigest(t *testing.T, home string) string {
	t.Helper()
	var out []string
	for _, name := range []string{store.MainDB, store.HistoryDB} {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(home, name)+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		tables, _ := db.Query("SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
		var names []string
		for tables.Next() {
			var n string
			tables.Scan(&n)
			names = append(names, n)
		}
		tables.Close()
		for _, table := range names {
			rows, err := db.Query(fmt.Sprintf("SELECT * FROM %q", table))
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := rows.Columns()
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				rows.Scan(pointers...)
				out = append(out, fmt.Sprintf("%s %s %v", name, table, values))
			}
			rows.Close()
		}
		db.Close()
	}
	filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(home, path)
		if err != nil || d.IsDir() || strings.HasPrefix(rel, store.MainDB) || strings.HasPrefix(rel, store.HistoryDB) ||
			strings.Contains(rel, ".godbot-") || rel == "godbot.lock" {
			return nil
		}
		data, _ := os.ReadFile(path)
		out = append(out, fmt.Sprintf("file %s %x", rel, sha256.Sum256(data)))
		return nil
	})
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func command(t *testing.T, args ...string) (*jsvalue.Object, error) {
	t.Helper()
	result, err := WorkspaceCommand(args)
	if err != nil {
		return nil, err
	}
	return result.(*jsvalue.Object), nil
}

func password(t *testing.T, text string) string {
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func realDir(t *testing.T) string {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func query(t *testing.T, home, db, q string, args ...any) []string {
	t.Helper()
	conn, err := sql.Open("sqlite", "file:"+filepath.Join(home, db)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s.String)
	}
	return out
}

// A Go home's team goes through a backup into another home and back out with a
// rollback: the new home holds the source team, the machine's settings stay, and
// the rollback leaves the home as it was.
func TestWorkspaceBackupRestoreRollback(t *testing.T) {
	source := seedTeam(t, filepath.Join(realDir(t), "a"), "a")
	target := seedTeam(t, filepath.Join(realDir(t), "b"), "b")
	archive := filepath.Join(realDir(t), "team.godbot")
	pw := password(t, "fixture password\n")
	result, err := command(t, "backup", "--home", source.home, "--file", archive, "--password-file", pw)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(jsvalue.Stringify(result)); !strings.Contains(got, `"sessions":2,"attachments":1,"records":2}`) {
		t.Fatalf("backup %s", got)
	}
	if info, _ := os.Stat(archive); info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode %v", info.Mode())
	}
	if _, err := command(t, "backup", "--home", source.home, "--file", archive, "--password-file", pw); err == nil || !strings.Contains(err.Error(), "EEXIST") {
		t.Fatalf("a second backup over the file: %v", err)
	}
	before := homeDigest(t, target.home)
	if _, err := command(t, "restore", "--home", target.home, "--file", archive, "--password-file", password(t, "wrong")); err == nil ||
		err.Error() != "Backup password or authentication tag is invalid" {
		t.Fatalf("wrong password: %v", err)
	}
	result, err = command(t, "restore", "--home", target.home, "--file", archive, "--password-file", pw)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(jsvalue.Stringify(result)); got != `{"restored":true,"sessions":2,"attachments":1,"records":2,"recovery":"godbot workspace rollback","nativeCliSessions":"Verify the original session and CLI login on this machine."}` {
		t.Fatalf("restore %s", got)
	}
	ctx := context.Background()
	h, err := store.OpenHome(ctx, target.home)
	if err != nil {
		t.Fatalf("the restored home does not open: %v", err)
	}
	var state map[string]json.RawMessage
	h.Read(ctx, func(tx *store.ReadTx) error { state, err = tx.Team(); return err })
	h.Close()
	if _, ok := state["connectors"]; ok {
		t.Fatal("connectors came along")
	}
	if !strings.Contains(string(state["bots"]), source.bot) || strings.Contains(string(state["bots"]), target.bot) {
		t.Fatalf("bots %s", state["bots"])
	}
	if got := string(state["prefs"]); got != `{"workDir":"`+filepath.Join(target.home, "workspace")+`"}` {
		t.Fatalf("the team's work folder was not mapped: %s", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT value FROM meta WHERE key = 'revision'"); got[0] != "8" {
		t.Fatalf("revision %v", got)
	}
	// The old team's sessions go; a session it did not own stays.
	if got := query(t, target.home, store.MainDB, "SELECT id || ':' || reason FROM sessions ORDER BY id"); strings.Join(got, ",") != source.bot+":ref,"+source.child+":descendant,"+target.other+":created" {
		t.Fatalf("sessions %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT collection || ':' || id || ':' || data FROM records ORDER BY seq"); len(got) != 2 ||
		!strings.HasPrefix(got[0], "tasks:task-a:") || got[1] != `nativeRoutines:routine:{"id":"routine","status":"paused","revision":5,"nextAt":null}` {
		t.Fatalf("records %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT name FROM settings ORDER BY name"); strings.Join(got, ",") != "provider-accounts" {
		t.Fatalf("settings %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT data FROM settings WHERE name = 'provider-accounts'"); got[0] != `{"owner":"b"}` {
		t.Fatalf("the machine's provider accounts were replaced: %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT data FROM model_config"); got[0] != `{"id":"llm-deepseek","owner":"b"}` {
		t.Fatalf("the machine's model route was replaced: %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT key FROM calls"); strings.Join(got, ",") != "call-a" {
		t.Fatalf("usage %v", got)
	}
	if got := query(t, target.home, store.HistoryDB, "SELECT part FROM execution_turns"); strings.Join(got, ",") != source.bot {
		t.Fatalf("execution history %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT data FROM dsh_storages WHERE name = 'schedule'"); !strings.Contains(got[0], `"sched-a":{"target":{"sessionId":"`+source.bot+`"},"status":"paused"}`) ||
		strings.Contains(got[0], "sched-b") {
		t.Fatalf("schedules %v", got)
	}
	for rel, want := range map[string]string{"memory/team.md": "# Memory of a\n", "workspace/notes.txt": "notes of a",
		"files/objects/" + source.image[:2] + "/" + source.image: "image of a", "files/objects/" + target.image[:2] + "/" + target.image: "image of b"} {
		if data, err := os.ReadFile(filepath.Join(target.home, rel)); err != nil || string(data) != want {
			t.Fatalf("%s: %q %v", rel, data, err)
		}
	}
	if exists(filepath.Join(target.home, "learning")) {
		t.Fatal("the old team's learning folder stayed in place")
	}
	if got, err := command(t, "recover", "--home", target.home); err != nil || string(jsvalue.Stringify(got)) != `{"state":"complete"}` {
		t.Fatalf("recover after a finished restore: %v %v", got, err)
	}
	if got, err := command(t, "rollback", "--home", target.home); err != nil || string(jsvalue.Stringify(got)) != `{"state":"rolled-back"}` {
		t.Fatalf("rollback: %v %v", got, err)
	}
	if after := homeDigest(t, target.home); after != before {
		t.Fatalf("the rollback did not put the home back:\nbefore\n%s\nafter\n%s", before, after)
	}
	if got, err := command(t, "rollback", "--home", target.home); err != nil || string(jsvalue.Stringify(got)) != `{"state":"clean"}` {
		t.Fatalf("a second rollback: %v %v", got, err)
	}
}

// A restore killed between its renames is undone by recover (and by the next
// command), so the home is never left half one team and half another.
func TestWorkspaceRecoverAfterAnInterruptedRestore(t *testing.T) {
	source := seedTeam(t, filepath.Join(realDir(t), "a"), "a")
	target := seedTeam(t, filepath.Join(realDir(t), "b"), "b")
	archive := filepath.Join(realDir(t), "team.godbot")
	pw := password(t, "pw")
	if _, err := command(t, "backup", "--home", source.home, "--file", archive, "--password-file", pw); err != nil {
		t.Fatal(err)
	}
	before := homeDigest(t, target.home)
	restoreInterrupt = func(n int) bool { return n == 2 }
	_, err := command(t, "restore", "--home", target.home, "--file", archive, "--password-file", pw)
	restoreInterrupt = nil
	if !errors.Is(err, errInterruptedRestore) {
		t.Fatalf("restore: %v", err)
	}
	if got, err := command(t, "recover", "--home", target.home); err != nil || string(jsvalue.Stringify(got)) != `{"state":"rolled-back"}` {
		t.Fatalf("recover: %v %v", got, err)
	}
	if after := homeDigest(t, target.home); after != before {
		t.Fatalf("recover did not put the home back:\nbefore\n%s\nafter\n%s", before, after)
	}
}

func TestWorkspaceCommandRefusals(t *testing.T) {
	home := realDir(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "Use workspace backup|restore|recover|rollback"},
		{[]string{"backup", "--home", "relative"}, "Supply an absolute --home and a valid profile"},
		{[]string{"backup", "--home", home, "--profile", "a b"}, "Supply an absolute --home and a valid profile"},
		{[]string{"backup", "--home", home, "extra"}, "Unexpected argument 'extra'. This command does not take positional arguments"},
		{[]string{"backup", "--home", home, "--force"}, "Unknown option '--force'"},
		{[]string{"backup", "--home", filepath.Join(home, "absent")}, "ENOENT: no such file or directory, lstat '" + filepath.Join(home, "absent") + "'"},
		{[]string{"backup", "--home", home}, "Initialize this Godbot home before using workspace backup/restore"},
	} {
		if _, err := WorkspaceCommand(c.args); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
	}
	seedTeam(t, home, "x")
	if _, err := WorkspaceCommand([]string{"backup", "--home", home}); err == nil || err.Error() != "Provide --file and --password-file" {
		t.Fatalf("no file: %v", err)
	}
	if _, err := WorkspaceCommand([]string{"backup", "--home", home, "--file", filepath.Join(home, "x"), "--password-file", password(t, "\n")}); err == nil || err.Error() != "Backup password is empty" {
		t.Fatalf("empty password: %v", err)
	}
	if _, err := WorkspaceCommand([]string{"restore", "--home", home, "--file", "x", "--password-file", password(t, "p"), "--map", "relative=/x"}); err == nil ||
		err.Error() != "Each --map must specify two absolute paths FROM=TO" {
		t.Fatalf("bad map: %v", err)
	}
	// A running host holds the home's lock.
	release, err := lockHome(filepath.Join(home, "godbot.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := WorkspaceCommand([]string{"rollback", "--home", home}); err == nil || err.Error() != "Stop this Godbot Host before backup or restore" {
		t.Fatalf("locked home: %v", err)
	}
}

// fixtureScript runs scripts/go-rewrite/workspace-archive-fixture.mjs: the JS
// workspace command of this checkout over a JS profile.
func fixtureScript(t *testing.T, args ...string) map[string]any {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "go-rewrite", "workspace-archive-fixture.mjs"))
	cmd := exec.Command(node, append([]string{"--no-warnings", script}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("%v: %s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return result
}

// A bundle the JS host wrote (`godbot workspace backup` of Godbot 0.2.71)
// restores into a Go home.
func TestWorkspaceRestoresAJSBackup(t *testing.T) {
	js := fixtureScript(t, "backup", realDir(t))
	bot, part, child, other := js["bot"].(string), js["part"].(string), js["child"].(string), js["other"].(string)
	target := seedTeam(t, filepath.Join(realDir(t), "home"), "b")
	work := realDir(t)
	result, err := command(t, "restore", "--home", target.home, "--file", js["archive"].(string), "--password-file", js["password"].(string),
		"--map", js["work"].(string)+"="+work)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(jsvalue.Stringify(result)); !strings.HasPrefix(got, `{"restored":true,"sessions":3,"attachments":3,"records":3,`) {
		t.Fatalf("restore %s", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT id || ':' || reason || ':' || archived || ':' || cwd FROM sessions WHERE id <> ? ORDER BY id", target.other); len(got) != 3 ||
		!contains(got, bot+":ref:0:"+work) || !contains(got, part+":ref:1:"+filepath.Join(target.home, "workspace")) || !contains(got, child+":descendant:0:"+work) {
		t.Fatalf("sessions %v (other %s)", got, other)
	}
	if got := query(t, target.home, store.MainDB, "SELECT count(*) FROM session_events WHERE session_id = ?", bot); got[0] != "3" {
		t.Fatalf("events of the zstd log: %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT collection || ':' || id FROM records ORDER BY seq"); strings.Join(got, ",") != "tasks:task-1,nativeRoutines:routine-1,githubSources:gh-1" {
		t.Fatalf("records %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT data FROM records WHERE id = 'gh-1'"); got[0] != `{"id":"gh-1","paused":true,"cwd":"`+filepath.Join(target.home, "workspace")+`"}` {
		t.Fatalf("github source %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT number || ':' || kind FROM board_cards"); strings.Join(got, ",") != "47:draft" {
		t.Fatalf("board %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT value FROM team_fields WHERE name = 'prefs'"); got[0] != `{"workDir":"`+filepath.Join(target.home, "workspace")+`"}` {
		t.Fatalf("prefs %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT data FROM entities WHERE kind = 'bots'"); !strings.Contains(got[0], `"workDir":"`+work+`","capabilities":["skill-a"]`) {
		t.Fatalf("bot %v", got)
	}
	if got := query(t, target.home, store.MainDB, "SELECT count(*) FROM entities WHERE kind = 'localAgents' AND id = 'custom'"); got[0] != "0" {
		t.Fatal("custom local agents came along")
	}
	if got := query(t, target.home, store.MainDB, "SELECT key FROM calls"); strings.Join(got, ",") != "call-1" {
		t.Fatalf("usage %v", got)
	}
	if got := query(t, target.home, store.HistoryDB, "SELECT part FROM execution_turns"); strings.Join(got, ",") != bot {
		t.Fatalf("execution history %v", got)
	}
	for _, rel := range []string{"memory/team.md", "skills/review/SKILL.md", "workspace/notes.txt", "ledger/2026-12.jsonl",
		"files/objects/" + js["imageId"].(string)[:2] + "/" + js["imageId"].(string), "files/files/" + js["docId"].(string)[:2] + "/" + js["docId"].(string) + "/notes.txt"} {
		if !exists(filepath.Join(target.home, rel)) {
			t.Errorf("%s was not restored", rel)
		}
	}
	registry := query(t, target.home, store.MainDB, "SELECT data FROM dsh_storages WHERE name = 'workspace'")[0]
	if !strings.Contains(registry, `"archivedSessionIds":["`+part+`"]`) || !strings.Contains(registry, `"path":"`+work+`"`) || strings.Contains(registry, other) {
		t.Fatalf("registry %s", registry)
	}
}

// A Go home's bundle restores into a JS profile with the JS workspace command.
func TestWorkspaceBackupRestoresInJS(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	// A home where a JS profile kept its team directory reads one to one.
	dsh := filepath.Join(realDir(t), "dsh")
	source := seedTeam(t, filepath.Join(dsh, "godbot", "web", "team-workspace"), "a")
	archive := filepath.Join(realDir(t), "team.godbot")
	pw := password(t, "pw\n")
	if _, err := command(t, "backup", "--home", source.home, "--file", archive, "--password-file", pw); err != nil {
		t.Fatal(err)
	}
	js := fixtureScript(t, "restore", realDir(t), archive, pw)
	if result := js["result"].(map[string]any); result["restored"] != true || result["sessions"] != 2.0 || result["records"] != 2.0 {
		t.Fatalf("JS restore %v", result)
	}
	team := js["team"].(string)
	state := js["state"].(map[string]any)
	if prefs := state["prefs"].(map[string]any); prefs["workDir"] != filepath.Join(team, "workspace") {
		t.Fatalf("the team's work folder in JS: %v", prefs)
	}
	if _, ok := state["bots"].(map[string]any)[source.bot]; !ok {
		t.Fatalf("bots %v", state["bots"])
	}
	sessions := js["sessions"].(map[string]any)
	if len(sessions) != 2 || sessions[source.bot] == nil || sessions[source.child] == nil {
		t.Fatalf("JS session logs %v", sessions)
	}
	files := fmt.Sprint(js["files"])
	for _, name := range []string{"memory/team.md", "workspace/notes.txt", "usage.sqlite", "execution.sqlite"} {
		if !strings.Contains(files, name) {
			t.Fatalf("JS team directory %s lacks %s", files, name)
		}
	}
	if attachments := fmt.Sprint(js["attachments"]); !strings.Contains(attachments, source.image) {
		t.Fatalf("JS attachments %s", attachments)
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

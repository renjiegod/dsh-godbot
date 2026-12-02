package host

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
)

func TestAgentSessionCreatePersistsPlainRootAndWorkspace(t *testing.T) {
	r, homeDir := openConnectorRuntime(t)
	ctx := t.Context()
	workspaceBase := t.TempDir()
	dir := func(name string) string {
		t.Helper()
		full := filepath.Join(workspaceBase, name)
		if err := os.Mkdir(full, 0o700); err != nil {
			t.Fatal(err)
		}
		return resolvedFolder(full)
	}
	teamPrevious, teamCurrent, imported, private, archivedPrivate := dir("previous"), dir("current"), dir("imported"), dir("private"), dir("archived-private")
	if _, err := r.setTeamWorkspace(ctx, teamPrevious); err != nil {
		t.Fatal(err)
	}
	var previousID string
	r.read(func(st *teamState) { previousID = str(st.fields["workspaceId"]) })
	if _, err := r.setTeamWorkspace(ctx, teamCurrent); err != nil {
		t.Fatal(err)
	}
	var currentID string
	r.read(func(st *teamState) { currentID = str(st.fields["workspaceId"]) })
	if previousID == "" || currentID == "" || previousID == currentID {
		t.Fatal("the registered team workspaces should have different IDs")
	}
	linkToData := filepath.Join(workspaceBase, "symlink-to-host-data")
	if err := os.Symlink(homeDir, linkToData); err != nil {
		t.Fatal(err)
	}
	if err := r.home.Write(ctx, func(w *store.WriteTx) error {
		return w.PutStorage("workspace", mustJSON(object{"tables": object{"workspaces": object{
			"migrated-id": object{"path": imported},
			previousID:    object{"path": imported}, // prefer the newer team registry
			"data-id":     object{"path": homeDir}, "linked-data": object{"path": linkToData},
			"private-id": object{"path": private}, "archived-private-id": object{"path": archivedPrivate},
			"missing-dir-id": object{"path": filepath.Join(imported, "absent")},
		}}}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("bots")["private-bot"] = object{"id": "private-bot", "name": "Private Fixture", "private": true, "workDir": private}
		st.touchEntity("bots", "private-bot")
		st.fields["privateArchives"] = []object{{"id": "archived-fixture", "name": "Archived Fixture", "workDir": archivedPrivate}}
		st.touch("privateArchives")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const old = "old-plain-root"
	if err := r.db.Create(ctx, session.Header{ID: old, Cwd: imported}); err != nil {
		t.Fatal(err)
	}
	priorEvents, err := r.db.Append(ctx, old, session.Draft{Type: session.TypeSessionTitle,
		Data: mustJSON(object{"title": "Old ordinary session", "messageSeqs": []int{}, "source": object{"kind": "user"}})})
	if err != nil {
		t.Fatal(err)
	}

	const address = "127.0.0.1:32752"
	origin := "http://" + address
	service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r, Context: r.ctx})
	r.SetTeam(service)
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	if auth.Code != http.StatusSeeOther || len(auth.Result().Cookies()) != 1 {
		t.Fatalf("browser login = %d", auth.Code)
	}
	cookie := auth.Result().Cookies()[0]
	request := func(endpoint string, payload object) team.Request {
		return team.Request{Endpoint: endpoint, Payload: mustJSON(payload)}
	}
	post := func(cookie *http.Cookie, body team.Request) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/godbot/team", bytes.NewReader(mustJSON(body)))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		result := httptest.NewRecorder()
		server.ServeHTTP(result, req)
		return result
	}
	ask := func(endpoint string, payload object) team.Reply {
		t.Helper()
		got := post(cookie, request(endpoint, payload))
		var reply team.Reply
		if err := json.Unmarshal(got.Body.Bytes(), &reply); got.Code != http.StatusOK || err != nil {
			t.Fatalf("HTTP reply = %d %s: %v", got.Code, got.Body.String(), err)
		}
		return reply
	}
	fail := func(got team.Reply, code, text string) {
		t.Helper()
		if got.OK || got.Error == nil || got.Error.Code != code || !strings.Contains(got.Error.Message, text) {
			t.Fatalf("want %s %q, got %+v", code, text, got.Error)
		}
	}
	value := func(got team.Reply) object {
		t.Helper()
		if !got.OK || got.Value == nil {
			t.Fatalf("missing successful reply: %+v", got.Error)
		}
		return obj(*got.Value)
	}
	count := func(query string) int {
		t.Helper()
		var value int
		if err := r.home.Main.QueryRowContext(ctx, query).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	exec := func(query string) {
		t.Helper()
		if _, err := r.home.Main.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	assertCounts := func(sessions, agents int) {
		t.Helper()
		if got := count("SELECT count(*) FROM sessions"); got != sessions {
			t.Fatalf("sessions = %d, want %d", got, sessions)
		}
		if got := count("SELECT count(*) FROM entities WHERE kind='agents'"); got != agents {
			t.Fatalf("agents = %d, want %d", got, agents)
		}
	}
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	for _, endpoint := range []string{"add-agent", "agent-session"} {
		body := request(endpoint, object{"agentId": "unknown"})
		if result := post(nil, body); result.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s = %d", endpoint, result.Code)
		}
		fail(service.Call(ctx, team.RemotePeer, body), "bot/refused", "profile owner")
		fail(readonly.Call(ctx, team.BrowserOwner, body), "bot/read-only", team.ReadOnlyReason)
	}
	fail(ask("agent-session", object{"agentId": "unknown"}), "bot/refused", "Unknown DSH Agent")
	exec(`CREATE TRIGGER fail_agent_root_record BEFORE INSERT ON records
		WHEN NEW.collection='dshAgentSessions' BEGIN SELECT RAISE(ABORT,'fixture root record rejected'); END`)
	revision := r.ConversationVersion()
	fail(ask("add-agent", object{}), "bot/internal", "fixture root record rejected")
	assertCounts(1, 0)
	if r.ConversationVersion() != revision {
		t.Fatal("a failed Agent creation announced a team revision")
	}
	exec("DROP TRIGGER fail_agent_root_record")
	added := value(ask("add-agent", object{"workspaceId": "migrated-id"}))
	agentID := str(added["id"])
	first := strs(added["sessions"])
	if agentID == "" || str(added["name"]) != "DSH Agent" || added["createdAt"] == nil || len(first) != 1 || len(added) != 4 {
		t.Fatalf("frozen add-agent shape = %+v", added)
	}
	assertCounts(2, 1)
	fail(ask("add-agent", object{}), "bot/refused", "already has a DSH Agent")
	if got := service.Call(ctx, team.PhoneOwner, request("agent-adopt", object{"agentId": agentID, "sessionId": old})); !got.OK {
		t.Fatalf("old root could not be adopted: %+v", got.Error)
	}
	if info, err := (toolSessions{r}).Session(ctx, old); err != nil || info.Kind != tools.Plain {
		t.Fatalf("existing root changed tool identity: %+v %v", info, err)
	}
	afterEvents, err := r.db.Read(ctx, old, 0)
	if err != nil || len(afterEvents) != 1 || !bytes.Equal(afterEvents[0].Raw, priorEvents[0].Raw) {
		t.Fatalf("old root bytes changed: %v", err)
	}
	check := func(runtime *Runtime, id, workspaceID, wantPath string) {
		t.Helper()
		var log, cwd, dbOrigin string
		var events int
		err := runtime.home.Main.QueryRowContext(ctx, `SELECT header,cwd,origin,event_count FROM sessions
			WHERE id=? AND parent_id IS NULL AND archived=0 AND last_seq IS NULL`, id).Scan(&log, &cwd, &dbOrigin, &events)
		if err != nil || cwd != wantPath || events != 0 || dbOrigin != "go" {
			t.Fatalf("empty root %s: cwd=%q origin=%q events=%d error=%v", id, cwd, dbOrigin, events, err)
		}
		var header object
		if err := decode([]byte(log), &header); err != nil || header["cwd"] != cwd || header["origin"] != nil || header["parentSession"] != nil {
			t.Fatalf("ordinary header = %s, error=%v", log, err)
		}
		raw, found, err := runtime.home.ReadRecord(ctx, agentSessionRecords, id)
		var record object
		if !found || err != nil || decode(raw, &record) != nil || record["agentId"] != agentID || record["workspaceId"] != workspaceID {
			t.Fatalf("stored root ownership = %s, found=%v, err=%v", raw, found, err)
		}
		info, err := (toolSessions{runtime}).Session(ctx, id)
		if err != nil || info.Kind != tools.Plain || info.BotID != "" || info.Cwd != wantPath {
			t.Fatalf("runtime ordinary tool identity = %+v, err=%v", info, err)
		}
	}
	check(r, first[0], currentID, teamCurrent)

	create := func(requested any, workspaceID, wantPath string) string {
		t.Helper()
		payload := object{"agentId": agentID}
		if requested != nil {
			payload["workspaceId"] = requested
		}
		reply := value(ask("agent-session", payload))
		id := str(reply["sessionId"])
		if len(reply) != 1 || !strings.HasPrefix(id, "session-") {
			t.Fatalf("frozen agent-session shape = %+v", reply)
		}
		check(r, id, workspaceID, wantPath)
		return id
	}
	fromPrevious := create(previousID, previousID, teamPrevious)
	fromImport := create("migrated-id", "migrated-id", imported)
	create(nil, currentID, teamCurrent)
	create("unknown-workspace", currentID, teamCurrent)
	create(7, currentID, teamCurrent)
	create(private, currentID, teamCurrent) // Parent-supplied raw path is not a workspace ID.
	create(homeDir, currentID, teamCurrent)
	for _, blocked := range []struct{ id, message string }{
		{"data-id", "host data"}, {"linked-data", "host data"},
		{"private-id", "Private Fixture"}, {"archived-private-id", "Archived Fixture"}, {"missing-dir-id", "existing folder"},
	} {
		fail(ask("agent-session", object{"agentId": agentID, "workspaceId": blocked.id}), "bot/refused", blocked.message)
	}
	assertCounts(9, 1)
	exec(`CREATE TRIGGER fail_agent_root_record BEFORE INSERT ON records
		WHEN NEW.collection='dshAgentSessions' BEGIN SELECT RAISE(ABORT,'fixture root record rejected'); END`)
	revision = r.ConversationVersion()
	fail(ask("agent-session", object{"agentId": agentID, "workspaceId": previousID}), "bot/internal", "fixture root record rejected")
	if r.ConversationVersion() != revision {
		t.Fatal("failed new root announced a team revision")
	}
	assertCounts(9, 1)
	exec("DROP TRIGGER fail_agent_root_record")
	retry := create(previousID, previousID, teamPrevious)
	more := dir("current-after-switch")
	if _, err := r.setTeamWorkspace(ctx, more); err != nil {
		t.Fatal(err)
	}
	check(r, retry, previousID, teamPrevious)

	r.Close()
	reopened, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	check(reopened, fromImport, "migrated-id", imported)
	reopened.read(func(st *teamState) {
		members := strs(st.entity("agents", agentID)["sessions"])
		if len(members) != 10 || !slices.Contains(members, fromImport) || !slices.Contains(members, old) {
			t.Fatalf("reopened roster = %v", members)
		}
	})
	listed, err := reopened.tools.Tools(ctx, fromImport)
	if err != nil {
		t.Fatal(err)
	}
	var bash agent.Tool
	for _, tool := range listed {
		switch tool.Definition().Name {
		case "bash":
			bash = tool
		case "message_bot", "work_open", "ask_user", "browser_status":
			t.Fatalf("ordinary root got team-only tool %s", tool.Definition().Name)
		}
	}
	if bash == nil {
		t.Fatal("ordinary root is missing Bash")
	}
	out, err := bash.Execute(ctx, agent.ToolCall{SessionID: fromImport, Name: "bash", CallID: "fixture-pwd", Arguments: mustJSON(object{"command": "pwd -P", "description": "Read fixture workspace"})})
	if err != nil || out.IsError || !strings.Contains(string(mustJSON(out.Content)), imported) {
		t.Fatalf("Bash did not use the saved working directory: %+v, err=%v", out, err)
	}
	if err := reopened.archiveAgentSession(ctx, agentID, fromPrevious); err != nil {
		t.Fatal(err)
	}
	if err := reopened.checkArchivedAgentSession(ctx, fromPrevious); err == nil {
		t.Fatal("an archived Agent session became available again")
	}
	if err := os.Rename(imported, imported+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, imported); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.tools.Tools(ctx, fromImport); err == nil || !strings.Contains(err.Error(), "workspace has moved") {
		t.Fatalf("redirecting a saved workspace to private data should block tools: %v", err)
	}
}

func TestAgentAddDefaultWorkspaceAndConcurrentRequests(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := r.addAgent(ctx)
			results <- err
		}()
	}
	success := 0
	for range 2 {
		err := <-results
		if err == nil {
			success++
		} else if !strings.Contains(err.Error(), "already has a DSH Agent") {
			t.Fatalf("concurrent add returned %v", err)
		}
	}
	if success != 1 {
		t.Fatalf("created %d agents", success)
	}
	var roots int
	var cwd string
	if err := r.home.Main.QueryRowContext(ctx, "SELECT count(*), min(cwd) FROM sessions").Scan(&roots, &cwd); err != nil || roots != 1 || cwd != r.defaultWorkspaceFolder() {
		t.Fatalf("default roots = %d in %q, err=%v", roots, cwd, err)
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		t.Fatalf("built-in workspace not created: %v", err)
	}
}

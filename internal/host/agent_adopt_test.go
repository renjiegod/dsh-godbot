package host

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
)

func TestAgentAdoptExistingPlainRoot(t *testing.T) {
	r, dir := openConnectorRuntime(t)
	ctx := t.Context()
	const agentID = "plain-agent"
	const otherAgentID = "other-agent"
	const imported = "imported-root"
	const goRoot = "go-root"
	const failed = "go-rolledback-root"
	const competing = "go-competing-root"
	for _, h := range []session.Header{
		{ID: imported, Cwd: dir}, {ID: goRoot, Cwd: dir}, {ID: failed}, {ID: competing}, {ID: "bot-root"}, {ID: "room-root"},
		{ID: "owned-root"}, {ID: "protected-root"}, {ID: "old-archived"}, {ID: "child", ParentSession: goRoot},
		{ID: "subagent", Origin: "subagent"},
	} {
		if err := r.db.Create(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	original, err := r.db.Append(ctx, imported, session.Draft{Type: session.TypeSessionTitle,
		Data: mustJSON(object{"title": "Existing plain history", "messageSeqs": []int{}, "source": object{"kind": "user"}})})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(command string) {
		t.Helper()
		if _, err := r.home.Main.ExecContext(ctx, command); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE sessions SET origin='import', source_path=id || '.jsonl', source_sha256='fixture', source_events=event_count,
		source_last_seq=last_seq, reason='ref' WHERE id IN ('imported-root','old-archived')`)
	exec("UPDATE sessions SET archived=1 WHERE id='old-archived'")
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("agents")[agentID] = object{"id": agentID, "name": "DSH Agent", "sessions": []string{}}
		st.touchEntity("agents", agentID)
		st.objectField("agents")[otherAgentID] = object{"id": otherAgentID, "name": "Other DSH Agent", "sessions": []string{"owned-root"}}
		st.touchEntity("agents", otherAgentID)
		st.objectField("bots")["bot"] = object{"id": "bot", "name": "Bot", "sessionId": "bot-root"}
		st.touchEntity("bots", "bot")
		st.objectField("rooms")["room"] = object{"id": "room", "name": "Group", "sessionId": "room-root"}
		st.touchEntity("rooms", "room")
		st.fields["privateArchives"] = []object{{"id": "old-bot", "sessionIds": []string{"protected-root"}}}
		st.touch("privateArchives")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	attach := func(runtime *Runtime) *team.Service {
		service := team.NewService(team.NewRepository(runtime.home, nil), team.Config{Writer: runtime, Context: runtime.ctx})
		runtime.SetTeam(service)
		return service
	}
	service := attach(r)
	request := func(endpoint, agent, id string) team.Request {
		return team.Request{Endpoint: endpoint, Payload: mustJSON(object{"agentId": agent, "sessionId": id})}
	}
	fail := func(got team.Reply, code, message string) {
		t.Helper()
		if got.OK || got.Error == nil || got.Error.Code != code || got.Error.Message != message {
			t.Fatalf("wanted %s %q, got %+v", code, message, got.Error)
		}
	}
	checkMembers := func(runtime *Runtime, expected []string) {
		t.Helper()
		runtime.read(func(st *teamState) {
			if got := strs(st.entity("agents", agentID)["sessions"]); !slices.Equal(got, expected) {
				t.Fatalf("members = %v, want %v", got, expected)
			}
		})
	}
	normal := request("agent-adopt", agentID, imported)
	fail(service.Call(ctx, team.RemotePeer, normal), "bot/refused", "Adopting a DSH Agent session requires the profile owner.")
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	fail(readonly.Call(ctx, team.BrowserOwner, normal), "bot/read-only", team.ReadOnlyReason)
	fail(service.Call(ctx, team.BrowserOwner, request("agent-adopt", "absent-agent", imported)), "bot/refused", "Unknown DSH Agent")
	for _, id := range []string{"bot-root", "room-root", "protected-root", "owned-root"} {
		fail(service.Call(ctx, team.BrowserOwner, request("agent-adopt", agentID, id)), "bot/refused", "Session already belongs to the team")
	}
	for _, id := range []string{"child", "subagent", "old-archived", "missing", ""} {
		fail(service.Call(ctx, team.BrowserOwner, request("agent-adopt", agentID, id)), "bot/refused", "Unknown DSH Agent session")
	}
	checkMembers(r, nil)

	const address = "127.0.0.1:32759"
	origin := "http://" + address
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
	post := func(cookie *http.Cookie, body team.Request) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/godbot/team", bytes.NewReader(mustJSON(body)))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		return response
	}
	if got := post(nil, normal); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated adoption = %d %s", got.Code, got.Body)
	}
	const response = "{\"ok\":true,\"value\":{\"sessionId\":\"imported-root\"}}\n"
	if got := post(cookie, normal); got.Code != http.StatusOK || got.Body.String() != response {
		t.Fatalf("frozen adoption response = %d %s", got.Code, got.Body)
	}
	version := r.ConversationVersion()
	if got := post(cookie, normal); got.Body.String() != response || r.ConversationVersion() != version {
		t.Fatalf("repeated adoption wrote another revision: %s", got.Body)
	}
	checkMembers(r, []string{imported})
	exec(`CREATE TRIGGER fail_agent_adoption BEFORE INSERT ON records
		WHEN NEW.collection='dshAgentSessions' AND NEW.id='go-rolledback-root' BEGIN SELECT RAISE(ABORT,'fixture adoption failed'); END`)
	if result := service.Call(ctx, team.PhoneOwner, request("agent-adopt", agentID, failed)); result.OK || result.Error.Code != "bot/internal" {
		t.Fatalf("failed adoption = %+v", result)
	}
	checkMembers(r, []string{imported})
	exec("DROP TRIGGER fail_agent_adoption")

	results := make(chan team.Reply, 2)
	start := make(chan struct{})
	for _, agent := range []string{agentID, otherAgentID} {
		go func() {
			<-start
			results <- service.Call(ctx, team.PhoneOwner, request("agent-adopt", agent, competing))
		}()
	}
	close(start)
	one, two := <-results, <-results
	if one.OK == two.OK {
		t.Fatalf("competing Agent assignments must have exactly one winner: %+v %+v", one, two)
	}
	if one.OK {
		one = two
	}
	fail(one, "bot/refused", "Session already belongs to the team")
	if got := service.Call(ctx, team.PhoneOwner, request("agent-adopt", agentID, goRoot)); !got.OK {
		t.Fatalf("valid Go root adoption failed: %+v", got)
	}
	info, err := (toolSessions{r}).Session(ctx, goRoot)
	if err != nil || info.Kind != tools.Plain || info.BotID != "" || info.RoomID != "" {
		t.Fatalf("adopting a root changed its tool identity: %+v %v", info, err)
	}
	if got := service.Call(ctx, team.BrowserOwner, request("agent-archive", agentID, goRoot)); !got.OK {
		t.Fatalf("adopted Go root could not be archived: %+v", got)
	}
	r.Close()
	again, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	service = attach(again)
	fail(service.Call(ctx, team.BrowserOwner, request("agent-adopt", agentID, goRoot)), "bot/refused", "Unknown DSH Agent session")
	send := team.Request{Endpoint: "send", Payload: mustJSON(object{"requestId": "archived-adoptee", "sessionId": goRoot, "text": "fixture"})}
	fail(service.Call(ctx, team.BrowserOwner, send), "bot/refused", "This DSH Agent session is archived.")
	var cwd string
	if err := again.home.Main.QueryRowContext(ctx, "SELECT cwd FROM sessions WHERE id=?", imported).Scan(&cwd); err != nil || cwd != dir {
		t.Fatalf("adoption changed the imported working directory: %q %v", cwd, err)
	}
	retained, err := again.db.Read(ctx, imported, 0)
	if err != nil || len(retained) != 1 || !bytes.Equal(original[0].Raw, retained[0].Raw) {
		t.Fatalf("adoption changed the imported original history: %+v %v", retained, err)
	}
	if got := service.Call(ctx, team.BrowserOwner, normal); !got.OK {
		t.Fatalf("existing imported affiliation was not retained after restart: %+v", got)
	}
}

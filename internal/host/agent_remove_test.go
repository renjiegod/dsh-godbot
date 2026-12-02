package host

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

func TestRemoveAgentKeepsFailedMembersAndRetries(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const agentID = "legacy-team-agent"
	const disk = "remove-disk"
	const active = "remove-active"
	const idle = "remove-idle"
	const remainingAgent = "another-agent"
	const othersRoot = "other-root"
	r.engine.Close()
	started := make(chan string, 1)
	finished := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(finished) }) }
	defer release()
	r.engine = turns.New(turns.Config{Log: r.db, CheckSessionAttach: r.checkArchivedAgentSession,
		Executor: archiveFixtureExecutor{started: started, release: finished}})
	original := map[string][]byte{}
	for _, id := range []string{disk, active, idle, othersRoot} {
		if err := r.db.Create(ctx, session.Header{ID: id}); err != nil {
			t.Fatal(err)
		}
		events, err := r.db.Append(ctx, id, session.Draft{Type: session.TypeSessionTitle,
			Data: mustJSON(object{"title": id, "messageSeqs": []int{}, "source": object{"kind": "user"}})})
		if err != nil {
			t.Fatal(err)
		}
		original[id] = events[0].Raw
	}
	if _, err := r.home.Main.ExecContext(ctx, `UPDATE sessions SET origin='import', reason='ref',
		source_path=id || '.jsonl', source_sha256='fixture', source_events=event_count, source_last_seq=last_seq`); err != nil {
		t.Fatal(err)
	}
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("agents")[agentID] = object{"id": agentID, "name": "Legacy DSH Agent", "sessions": []string{disk, active, idle}}
		st.touchEntity("agents", agentID)
		st.objectField("agents")[remainingAgent] = object{"id": remainingAgent, "name": "Other Agent", "sessions": []string{othersRoot}}
		st.touchEntity("agents", remainingAgent)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service := team.NewService(team.NewRepository(r.home, nil), team.Config{Writer: r, Context: r.ctx})
	r.SetTeam(service)
	request := team.Request{Endpoint: "remove-agent", Payload: mustJSON(object{"agentId": agentID})}
	refused := func(result team.Reply, code, part string) {
		t.Helper()
		if result.OK || result.Error == nil || result.Error.Code != code || !strings.Contains(result.Error.Message, part) {
			t.Fatalf("wanted %s %q, got %+v", code, part, result)
		}
	}
	check := func(found bool, members []string, archived ...string) {
		t.Helper()
		r.read(func(st *teamState) {
			entry := st.entity("agents", agentID)
			if got := strs(entry["sessions"]); (entry != nil) != found || !slices.Equal(got, members) {
				t.Fatalf("in-memory Agent membership = %v, %v, want %v, %v", entry != nil, got, found, members)
			}
		})
		var raw string
		err := r.home.Main.QueryRowContext(ctx, `SELECT coalesce((SELECT data FROM entities WHERE kind='agents' AND id=?),'')`, agentID).Scan(&raw)
		var stored struct{ Sessions []string }
		if err != nil || (raw != "") != found || (found && json.Unmarshal([]byte(raw), &stored) != nil) || !slices.Equal(stored.Sessions, members) {
			t.Fatalf("persisted Agent membership = %s, %v, expected %v", raw, err, members)
		}
		for id := range original {
			var flag bool
			if err := r.home.Main.QueryRowContext(ctx, "SELECT archived FROM sessions WHERE id=?", id).Scan(&flag); err != nil || flag != slices.Contains(archived, id) {
				t.Fatalf("archive flag %s = %v err %v, want %v archived", id, flag, err, archived)
			}
		}
	}
	refused(service.Call(ctx, team.RemotePeer, request), "bot/refused", "profile owner")
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	refused(readonly.Call(ctx, team.BrowserOwner, request), "bot/read-only", team.ReadOnlyReason)
	check(true, []string{disk, active, idle})
	if got := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "send", Payload: mustJSON(object{
		"requestId": "active-remove", "sessionId": active, "text": "held DSH user input",
	})}); !got.OK {
		t.Fatalf("raw send before bulk archive = %+v", got)
	}
	select {
	case got := <-started:
		if got != active {
			t.Fatalf("wrong active session %q", got)
		}
	case <-ctx.Done():
		t.Fatal("raw send never entered the turn")
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := r.home.Main.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER fail_one_archive BEFORE UPDATE OF archived ON sessions
		WHEN NEW.id='remove-disk' BEGIN SELECT RAISE(ABORT,'fixture per-member write failure'); END`)
	refused(service.Call(ctx, team.BrowserOwner, request), "bot/internal", "fixture per-member write failure")
	check(true, []string{disk, active}, idle)
	exec("DROP TRIGGER fail_one_archive")
	refused(service.Call(ctx, team.BrowserOwner, request), "bot/refused", "finish before archiving")
	check(true, []string{active}, idle, disk)
	release()
	if err := r.engine.WaitIdle(ctx, active); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TRIGGER fail_agent_delete BEFORE DELETE ON entities
		WHEN OLD.kind='agents' AND OLD.id='legacy-team-agent' BEGIN SELECT RAISE(ABORT,'fixture Agent row delete failure'); END`)
	refused(service.Call(ctx, team.BrowserOwner, request), "bot/internal", "fixture Agent row delete failure")
	check(true, nil, idle, disk, active)
	exec("DROP TRIGGER fail_agent_delete")

	const address = "127.0.0.1:32758"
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
	responses := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/godbot/team", bytes.NewReader(mustJSON(request)))
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(cookie)
			record := httptest.NewRecorder()
			server.ServeHTTP(record, req)
			responses <- record
		}()
	}
	close(start)
	var success, refusal int
	for range 2 {
		record := <-responses
		var result team.Reply
		if err := json.Unmarshal(record.Body.Bytes(), &result); record.Code != http.StatusOK || err != nil {
			t.Fatalf("HTTP remove reply = %d %s: %v", record.Code, record.Body, err)
		}
		if !result.OK {
			refused(result, "bot/refused", "Unknown DSH Agent")
			refusal++
			continue
		}
		success++
		if result.Value == nil {
			t.Fatal("remove response has no team view")
		}
		view := obj(*result.Value)
		agents := objects(view["agents"])
		if len(agents) != 1 || str(agents[0]["id"]) != remainingAgent || view["liveKey"] != nil || view["revision"] == nil {
			t.Fatalf("remove did not return the updated frozen team view: %+v", view)
		}
	}
	if success != 1 || refusal != 1 {
		t.Fatalf("duplicate remove replies = %d success, %d refusal", success, refusal)
	}
	check(false, nil, idle, disk, active)
	for id, first := range original {
		events, err := r.db.Read(ctx, id, 0)
		if err != nil || len(events) == 0 || !bytes.Equal(events[0].Raw, first) {
			t.Fatalf("removed Agent lost original %s history: %+v %v", id, events, err)
		}
	}
	refused(service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "send", Payload: mustJSON(object{
		"requestId": "after-removal", "sessionId": active, "text": "should stay archived",
	})}), "bot/refused", "is archived")
}

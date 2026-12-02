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
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

type archiveFixtureExecutor struct {
	started chan string
	release <-chan struct{}
}

func (e archiveFixtureExecutor) Step(ctx context.Context, step *turns.Step) (turns.StepEnd, error) {
	if err := step.AppendInput(ctx); err != nil {
		return turns.StepCompleted, err
	}
	e.started <- step.SessionID
	select {
	case <-ctx.Done():
		return turns.StepCompleted, ctx.Err()
	case <-e.release:
		return turns.StepCompleted, nil
	}
}

func TestAgentArchiveRetainsMigratedHistoryAndSerializesPrompts(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const agentID = "legacy-agent"
	const root = "legacy-root"
	const active = "legacy-active"
	const race = "legacy-race"
	const queued = "legacy-queued"
	const unfinished = "legacy-unfinished"
	const withJob = "legacy-with-job"
	const child = "legacy-child"
	r.engine.Close()
	started := make(chan string, 3)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseTurn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseTurn()
	fixtureEngine := func() *turns.Engine {
		return turns.New(turns.Config{Log: r.db, CheckSessionAttach: r.checkArchivedAgentSession,
			Executor: archiveFixtureExecutor{started: started, release: release}})
	}
	r.engine = fixtureEngine()
	for _, h := range []session.Header{
		{ID: root}, {ID: active}, {ID: race}, {ID: queued}, {ID: unfinished}, {ID: withJob},
		{ID: "bot-root"}, {ID: "room-root"}, {ID: "current-go-root"}, {ID: "unlisted"},
		{ID: child, ParentSession: root, Origin: "subagent"}, {ID: "subagent-origin", Origin: "subagent"},
	} {
		if err := r.db.Create(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	original, err := r.db.Append(ctx, root, session.Draft{Type: session.TypeSessionTitle,
		Data: json.RawMessage(`{"title":"Original imported title","messageSeqs":[],"source":{"kind":"user"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.home.Main.ExecContext(ctx, `UPDATE sessions SET origin='import',
		source_path=id || '.jsonl', source_sha256='fixture', source_events=event_count, source_last_seq=last_seq,
		reason='ref' WHERE id<>'current-go-root'`); err != nil {
		t.Fatal(err)
	}
	var originalHeader string
	if err := r.home.Main.QueryRowContext(ctx, "SELECT header FROM sessions WHERE id=?", root).Scan(&originalHeader); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Append(ctx, unfinished, session.Draft{Type: session.TypeTurnStart, Data: object{"turn": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Queue(ctx, queued, turns.NextTurn, llm.Message{ID: "queued-message", Role: llm.RoleUser,
		Content: []llm.Block{llm.Text("already queued")}}); err != nil {
		t.Fatal(err)
	}
	// Reload the engine so the queued message must be detected from the log.
	r.engine.Close()
	r.engine = fixtureEngine()
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("agents")[agentID] = object{"id": agentID, "name": "DSH Agent", "sessions": []string{
			root, active, race, queued, unfinished, withJob, child, "missing", "subagent-origin", "current-go-root", "bot-root", "room-root",
		}}
		st.touchEntity("agents", agentID)
		st.objectField("bots")["bot"] = object{"id": "bot", "name": "Bot", "sessionId": "bot-root"}
		st.touchEntity("bots", "bot")
		st.objectField("rooms")["room"] = object{"id": "room", "name": "Group", "sessionId": "room-root"}
		st.touchEntity("rooms", "room")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const address = "127.0.0.1:32756"
	origin := "http://" + address
	browser := func(runtime *Runtime) (*httpapi.Server, *http.Cookie, *team.Service) {
		t.Helper()
		service := team.NewService(team.NewRepository(runtime.home, nil), team.Config{Writer: runtime, Context: runtime.ctx})
		runtime.SetTeam(service)
		server, login, err := httpapi.New(address, service, httpapi.NewHub())
		if err != nil {
			t.Fatal(err)
		}
		auth := httptest.NewRecorder()
		server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
		if auth.Code != http.StatusSeeOther || len(auth.Result().Cookies()) != 1 {
			t.Fatalf("browser login = %d", auth.Code)
		}
		return server, auth.Result().Cookies()[0], service
	}
	server, cookie, service := browser(r)
	post := func(server *httpapi.Server, cookie *http.Cookie, path string, body object) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(mustJSON(body)))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		record := httptest.NewRecorder()
		server.ServeHTTP(record, req)
		return record
	}
	decodeReply := func(record *httptest.ResponseRecorder) team.Reply {
		t.Helper()
		var result team.Reply
		if err := json.Unmarshal(record.Body.Bytes(), &result); record.Code != http.StatusOK || err != nil {
			t.Fatalf("HTTP reply = %d %s: %v", record.Code, record.Body, err)
		}
		return result
	}
	teamWrite := func(action, id string) *httptest.ResponseRecorder {
		payload := object{"agentId": agentID, "sessionId": id}
		if action == "send" {
			payload["requestId"], payload["text"] = "send-"+id, "fixture user input"
		}
		return post(server, cookie, "/api/godbot/team", object{"endpoint": action, "payload": payload})
	}
	fail := func(result team.Reply, code, message string) {
		t.Helper()
		if result.OK || result.Error == nil || result.Error.Code != code || !strings.Contains(result.Error.Message, message) {
			t.Fatalf("wanted %s %q, got %+v", code, message, result)
		}
	}
	check := func(runtime *Runtime, id string, archived, member bool) {
		t.Helper()
		var databaseArchived bool
		if err := runtime.home.Main.QueryRowContext(ctx, "SELECT archived FROM sessions WHERE id=?", id).Scan(&databaseArchived); err != nil || databaseArchived != archived {
			t.Fatalf("%s stored archive flag=%v, want %v, error=%v", id, databaseArchived, archived, err)
		}
		var persistedMember bool
		if err := runtime.home.Main.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM entities, json_each(entities.data,'$.sessions')
			WHERE entities.kind='agents' AND entities.id=? AND json_each.value=?)`, agentID, id).Scan(&persistedMember); err != nil || persistedMember != member {
			t.Fatalf("%s persisted membership=%v, want %v, error=%v", id, persistedMember, member, err)
		}
		var inMemory bool
		runtime.read(func(st *teamState) { inMemory = slices.Contains(strs(st.entity("agents", agentID)["sessions"]), id) })
		if inMemory != member {
			t.Fatalf("%s in-memory membership=%v, want %v", id, inMemory, member)
		}
	}
	request := team.Request{Endpoint: "agent-archive", Payload: mustJSON(object{"agentId": agentID, "sessionId": root})}
	if got := post(server, nil, "/api/godbot/team", object{"endpoint": request.Endpoint, "payload": request.Payload}); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated archive = %d %s", got.Code, got.Body)
	}
	fail(service.Call(ctx, team.RemotePeer, request), "bot/refused", "profile owner")
	readonly := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	fail(readonly.Call(ctx, team.BrowserOwner, request), "bot/read-only", team.ReadOnlyReason)
	for _, id := range []string{"unlisted", "bot-root", "room-root"} {
		fail(decodeReply(teamWrite("agent-archive", id)), "bot/refused", "does not belong")
	}
	for _, id := range []string{child, "missing", "subagent-origin", "current-go-root"} {
		fail(decodeReply(teamWrite("agent-archive", id)), "bot/refused", "Unknown DSH Agent session")
	}
	for _, id := range []string{queued, unfinished} {
		fail(decodeReply(teamWrite("agent-archive", id)), "bot/refused", "finish before archiving")
		check(r, id, false, true)
	}
	log, err := r.db.Read(ctx, unfinished, 0)
	if err != nil || len(log) != 1 || log[0].Type != session.TypeTurnStart {
		t.Fatalf("archive refusal repaired the historical open log: %+v %v", log, err)
	}
	jobOutcome := make(chan tools.JobOutcome, 1)
	jobSettling := make(chan struct{})
	jobSaved := make(chan struct{})
	var settleOnce sync.Once
	unblockJob := func() { settleOnce.Do(func() { close(jobSaved) }) }
	defer unblockJob()
	var finishOnce sync.Once
	finishJob := func() { finishOnce.Do(func() { jobOutcome <- tools.JobOutcome{Status: tools.JobCompleted} }) }
	defer finishJob()
	_, err = r.set.Jobs().Start(ctx, tools.JobSpec{Owner: withJob, Kind: "fixture", Label: "background transcript", Watch: true,
		Start: func(*tools.JobHandle) (<-chan tools.JobOutcome, func(string)) { return jobOutcome, nil },
		Append: func(_ context.Context, drafts ...session.Draft) ([]session.Event, error) {
			if drafts[0].Type != session.TypeJobRegistered {
				close(jobSettling)
				<-jobSaved
			}
			return nil, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	finishJob()
	select {
	case <-jobSettling:
	case <-ctx.Done():
		t.Fatal("job never reached its settlement write")
	}
	fail(decodeReply(teamWrite("agent-archive", withJob)), "bot/refused", "background jobs")
	check(r, withJob, false, true)
	unblockJob()

	if !decodeReply(teamWrite("send", active)).OK {
		t.Fatal("active session did not accept raw send")
	}
	select {
	case got := <-started:
		if got != active {
			t.Fatalf("wrong active session %s", got)
		}
	case <-ctx.Done():
		t.Fatal("prompt never entered the turn")
	}
	fail(decodeReply(teamWrite("agent-archive", active)), "bot/refused", "finish before archiving")
	check(r, active, false, true)

	canceled, stopCanceled := context.WithCancel(ctx)
	stopCanceled()
	if err := r.commitAgentArchive(canceled, agentID, root); err == nil {
		t.Fatal("a canceled archive transaction committed")
	}
	check(r, root, false, true)
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_archive BEFORE UPDATE OF archived ON sessions
		WHEN NEW.id='legacy-root' BEGIN SELECT RAISE(ABORT,'fixture archive failure'); END`); err != nil {
		t.Fatal(err)
	}
	fail(decodeReply(teamWrite("agent-archive", root)), "bot/internal", "fixture archive failure")
	check(r, root, false, true)
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER fail_archive"); err != nil {
		t.Fatal(err)
	}

	responses := make(chan *httptest.ResponseRecorder, 2)
	actions := []string{"send", "agent-archive"}
	signal := make(chan struct{})
	for _, action := range actions {
		go func() { <-signal; responses <- teamWrite(action, race) }()
	}
	close(signal)
	one, two := decodeReply(<-responses), decodeReply(<-responses)
	if one.OK == two.OK {
		t.Fatalf("concurrent archive and send must have exactly one winner: %+v %+v", one, two)
	}
	loser := one
	if one.OK {
		loser = two
	}
	if loser.Error == nil || loser.Error.Code != "bot/refused" ||
		!strings.Contains(loser.Error.Message, "archiv") {
		t.Fatalf("competing call was not refused at the archive boundary: %+v", loser)
	}
	releaseTurn()
	for _, id := range []string{active, race} {
		if err := r.engine.WaitIdle(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{root, active, race} {
		var done bool
		if err := r.home.Main.QueryRowContext(ctx, "SELECT archived FROM sessions WHERE id=?", id).Scan(&done); err != nil {
			t.Fatal(err)
		}
		if !done {
			got := teamWrite("agent-archive", id)
			if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"ok":true,"value":true}` {
				t.Fatalf("frozen archive receipt = %d %s", got.Code, got.Body)
			}
		}
		check(r, id, true, false)
		fail(decodeReply(teamWrite("send", id)), "bot/refused", "is archived")
	}
	r.Close()
	again, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	server, cookie, service = browser(again)
	check(again, root, true, false)
	fail(decodeReply(teamWrite("send", root)), "bot/refused", "is archived")
	prompt := object{"requestId": "after-restart", "sessionId": root, "mode": "queue", "content": []object{{"type": "text", "text": "not queued"}}}
	fail(decodeReply(post(server, cookie, "/api/godbot/rpc/session/prompt", object{"request": prompt})), "bot/refused", "is archived")
	events := decodeReply(post(server, cookie, "/api/godbot/rpc/session/events", object{"request": object{"address": object{"kind": "session", "sessionId": root}}}))
	if !events.OK || !strings.Contains(string(mustJSON(events.Value)), "Original imported title") {
		t.Fatalf("archived history is unreadable: %+v", events)
	}
	var retainedHeader string
	if err := again.home.Main.QueryRowContext(ctx, "SELECT header FROM sessions WHERE id=?", root).Scan(&retainedHeader); err != nil || retainedHeader != originalHeader {
		t.Fatalf("archive changed stored header bytes: %q %v", retainedHeader, err)
	}
	retained, err := again.db.Read(ctx, root, 0)
	if err != nil || len(retained) != 1 || !bytes.Equal(retained[0].Raw, original[0].Raw) {
		t.Fatalf("archive changed stored event bytes: %+v %v", retained, err)
	}
}

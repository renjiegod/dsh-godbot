package host

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

func TestAgentRenamePreservesOriginalRootAndFrozenReceipt(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	const agentID = "legacy-agent"
	const root = "legacy-root"
	const oldTitle = "Imported title"
	attach := func(runtime *Runtime) *team.Service {
		service := team.NewService(team.NewRepository(runtime.home, nil), team.Config{Writer: runtime, Context: runtime.ctx})
		runtime.SetTeam(service)
		return service
	}
	service := attach(r)
	for _, header := range []session.Header{
		{ID: root, CreatedAt: 1000},
		{ID: "archived-root"},
		{ID: "child", ParentSession: root, Origin: "subagent", DelegationDepth: 1},
		{ID: "bot-root"},
		{ID: "unlisted"},
	} {
		if err := r.db.Create(ctx, header); err != nil {
			t.Fatal(err)
		}
	}
	original, err := r.db.Append(ctx, root, session.Draft{Type: session.TypeSessionTitle,
		Data: json.RawMessage(`{"title":"Imported title","messageSeqs":[],"source":{"kind":"user"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.home.Main.ExecContext(ctx, `UPDATE sessions SET origin='import', source_path='legacy-root.jsonl',
		source_sha256=?, source_events=1, source_last_seq=last_seq, reason='ref' WHERE id=?`,
		fmt.Sprintf("%x", sha256.Sum256(original[0].Raw)), root); err != nil {
		t.Fatal(err)
	}
	if _, err := r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived=1 WHERE id='archived-root'"); err != nil {
		t.Fatal(err)
	}
	if err := r.change(ctx, func(st *teamState) error {
		st.objectField("agents")[agentID] = object{"id": agentID, "name": "DSH Agent",
			"sessions": []string{root, "archived-root", "child", "missing", "bot-root"}}
		st.touchEntity("agents", agentID)
		st.objectField("bots")["bot"] = object{"id": "bot", "name": "Bot", "sessionId": "bot-root"}
		st.touchEntity("bots", "bot")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	write := func(service *team.Service, caller team.Caller, agent, sessionID string, title any) team.Reply {
		return service.Call(ctx, caller, team.Request{
			Endpoint: "agent-rename", Payload: mustJSON(object{"agentId": agent, "sessionId": sessionID, "title": title}),
		})
	}
	fails := func(result team.Reply, code, text string) {
		t.Helper()
		if result.OK || result.Error == nil || result.Error.Code != code || result.Error.Message != text {
			t.Fatalf("wanted %s %q, got %+v", code, text, result)
		}
	}
	waitTitle := func(service *team.Service, title string) {
		t.Helper()
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
			state := service.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "state"})
			var snapshot struct {
				PartTitles map[string]string `json:"partTitles"`
			}
			if state.OK && json.Unmarshal(mustJSON(state.Value), &snapshot) == nil && snapshot.PartTitles[root] == title {
				return
			}
			time.Sleep(12 * time.Millisecond)
		}
		t.Fatalf("state never projected title %q", title)
	}
	waitTitle(service, oldTitle)
	fails(write(service, team.RemotePeer, agentID, root, "Peer edit"), "bot/refused",
		"Renaming a DSH Agent session requires the profile owner.")
	fails(write(service, team.BrowserOwner, "wrong-agent", root, "Title"), "bot/refused", "Unknown DSH Agent")
	for _, id := range []string{"unlisted", "bot-root"} {
		fails(write(service, team.BrowserOwner, agentID, id, "Title"), "bot/refused", "Session does not belong to the DSH Agent")
	}
	for _, id := range []string{"archived-root", "child", "missing"} {
		fails(write(service, team.BrowserOwner, agentID, id, "Title"), "bot/refused", "Unknown DSH Agent session")
	}
	fails(write(service, team.BrowserOwner, agentID, root, " \n "), "bot/refused", "A session needs a title")
	fails(write(service, team.BrowserOwner, agentID, root, "\x1b[31m\u200b"), "bot/refused", "session title must contain visible characters")
	input := "  Moved\n \x1b[31mconversation\x1b[0m \u200e " + strings.Repeat("測", 100)
	expectedTitle := "Moved conversation " + strings.Repeat("測", 20)
	const address = "127.0.0.1:32756"
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	edit := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		origin := "http://" + address
		payload := object{"agentId": agentID, "sessionId": root, "title": input}
		req := httptest.NewRequest(http.MethodPost, origin+"/api/godbot/team", bytes.NewReader(mustJSON(object{"endpoint": "agent-rename", "payload": payload})))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		record := httptest.NewRecorder()
		server.ServeHTTP(record, req)
		return record
	}
	if got := edit(nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated edit = %d %s", got.Code, got.Body)
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("failed to redeem fixture browser token: %d", auth.Code)
	}
	if got := edit(cookies[0]); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"ok":true,"value":true}` {
		t.Fatalf("unexpected frozen receipt %d %s", got.Code, got.Body)
	}
	waitTitle(service, expectedTitle)
	next, err := r.db.Read(ctx, root, 0)
	if err != nil || len(next) != 2 || next[1].Seq != original[0].Seq+1 ||
		next[1].Type != session.TypeSessionTitle || next[1].SurfaceOp != nil || !bytes.Equal(next[0].Raw, original[0].Raw) {
		t.Fatalf("did not append to the original session: %+v %v", next, err)
	}
	want := `{"title":` + jsStringify(expectedTitle) + `,"messageSeqs":[],"source":{"kind":"user"}}`
	if string(next[1].Data) != want {
		t.Fatalf("wrong DSH title event: %s", next[1].Data)
	}
	r.Close()
	again, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	waitTitle(attach(again), expectedTitle)
	read := team.NewService(team.NewRepository(r.home, nil), team.Config{})
	fails(write(read, team.BrowserOwner, agentID, root, "Read only edit"), "bot/read-only", team.ReadOnlyReason)
}

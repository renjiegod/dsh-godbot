package team

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/store"
)

func call(t *testing.T, s *Service, caller Caller, endpoint string, payload object) Reply {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return s.Call(t.Context(), caller, Request{Endpoint: endpoint, Payload: body})
}

func value(t *testing.T, reply Reply) any {
	t.Helper()
	if !reply.OK || reply.Value == nil {
		t.Fatalf("read failed: %+v", reply.Error)
	}
	return *reply.Value
}

func fault(t *testing.T, reply Reply, want string) {
	t.Helper()
	if reply.OK || reply.Error == nil || reply.Error.Code != want {
		t.Fatalf("got %+v, expected %s", reply, want)
	}
}

func TestProcessIdentitiesAndLiveHistory(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','lead',0,'{"id":"lead","name":"Lead","sessionId":"part"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',0,'user/message',100,'{"seq":0,"type":"user/message","time":100,"surfaceOp":"append",
				"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"Check https://example.com/work/issues/5."}]}}')`)
	events := make(chan string, 4)
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Version: "1.0.0-test", Publish: func(name string, _ any) error {
		events <- name
		return nil
	}})
	hello := obj(value(t, call(t, s, BrowserOwner, "hello", object{})))
	boot := str(hello["boot"])
	cold := obj(value(t, call(t, s, BrowserOwner, "state", object{})))
	live, suffix, _ := strings.Cut(str(cold["liveKey"]), ":")
	for _, id := range []string{boot, live} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
			t.Fatalf("bad generation identity: %q", id)
		}
	}
	if boot == live || suffix != "1" {
		t.Fatalf("unexpected generation state")
	}
	notice := obj(value(t, call(t, s, BrowserOwner, "notices", object{"boot": boot, "since": 0})))
	update := obj(value(t, call(t, s, BrowserOwner, "update-check", object{})))
	if notice["boot"] != boot || notice["reset"] != false || obj(update["restart"])["boot"] != boot ||
		update["current"] != "1.0.0-test" || obj(hello["plugin"])["version"] != update["current"] {
		t.Fatalf("notice, update and hello must describe the running host")
	}
	select {
	case name := <-events:
		if name != "live" {
			t.Fatalf("unexpected event: %q", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the historical view was not published")
	}
	warm := obj(value(t, call(t, s, BrowserOwner, "state", object{"since": cold["revision"], "live": cold["liveKey"]})))
	if warm["unchanged"] != true || warm["liveKey"] != live+":2" || obj(warm["partTitles"])["part"] != "Check issues/5." {
		t.Fatalf("history should update the live counter and title: %+v", warm)
	}
	unchanged := obj(value(t, call(t, s, BrowserOwner, "state", object{"since": cold["revision"], "live": warm["liveKey"]})))
	if len(unchanged) != 3 || unchanged["unchanged"] != true {
		t.Fatalf("unexpected unchanged state: %+v", unchanged)
	}
}

func TestCatalogUsesPersistedNativeRoutes(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home, `INSERT INTO entities(kind,id,position,data) VALUES
		('bots','one',0,'{"id":"one","model":"local-codex-cli/preferred","appliedModel":"local-codex-cli/used"}'),
		('bots','two',1,'{"id":"two","model":"local-codex-cli/used","failover":{"agents":["local-claude-code/alternate"]}}')`)
	s := NewService(NewRepository(home, root), Config{
		KeyPresent: func(ref string) bool { return ref == "DEEPSEEK_API_KEY" },
	})
	models := objects(value(t, call(t, s, BrowserOwner, "local-agent-models", object{"route": "local-codex-cli"})))
	if len(models) != 3 || models[0]["name"] != "CLI default" || models[1]["id"] != "preferred" || models[2]["id"] != "used" {
		t.Fatalf("stored route order did not survive: %+v", models)
	}
	catalog := obj(value(t, call(t, s, BrowserOwner, "models", object{})))
	key := str(catalog["modelsKey"])
	if !strings.Contains(key, `["local-codex-cli/preferred",false,null,null,null]`) ||
		!strings.Contains(key, `["local-claude-code/alternate",false,null,null,null]`) {
		t.Fatalf("missing stored models from the frozen key: %q", key)
	}
	providers := objects(obj(value(t, call(t, s, BrowserOwner, "providers", object{})))["providers"])
	if len(providers) != 1 || len(objects(providers[0]["declaredModels"])) != 2 ||
		obj(providers[0]["key"])["configured"] != true {
		t.Fatalf("invalid provider credential facts: %+v", providers)
	}
}

func TestStateReadsMigratedIMConnections(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home, `INSERT INTO team_fields(name,value) VALUES ('im','{"connections":{
		"im_lark":{"id":"im_lark","platform":"feishu","botId":"fixture-bot","createdAt":30,
			"account":{"id":"fixture-lark","name":"Fixture Lark","token":"fixture-account-token"},
			"settings":{"appId":"fixture-app","domain":"lark","appSecret":"fixture-setting-value"},
			"secrets":{"appSecret":"FIXTURE_PRIVATE_REFERENCE"},
			"paired":[{"id":"person"}],"requests":[{"id":"pending"}],
			"chats":{"group":{"kind":"group","target":{"botId":"fixture-bot"}}}},
		"im_chat":{"id":"im_chat","platform":"weixin","enabled":false,"createdAt":10,
			"settings":{"baseUrl":"https://example.test","token":"fixture-setting-value"}},
		"invalid":{"id":"mismatch","platform":"slack"}
	}}')`)
	s := NewService(NewRepository(home, root), Config{})
	raw, err := json.Marshal(value(t, call(t, s, BrowserOwner, "state", object{})))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"fixture-account-token", "fixture-setting-value", "FIXTURE_PRIVATE_REFERENCE", "mismatch"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("state exposed private or mismatched IM data %q", private)
		}
	}
	var state object
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	rows := objects(obj(state["im"])["connections"])
	if len(rows) != 2 || rows[0]["id"] != "im_chat" || rows[0]["enabled"] != false ||
		obj(rows[0]["settings"])["baseUrl"] != "https://example.test" || rows[1]["id"] != "im_lark" ||
		rows[1]["botId"] != "fixture-bot" || rows[1]["enabled"] != true ||
		obj(rows[1]["account"])["name"] != "Fixture Lark" || obj(rows[1]["settings"])["domain"] != "lark" ||
		strings.Join(stringsOf(rows[1]["secrets"]), ",") != "appSecret" ||
		len(objects(rows[1]["paired"])) != 1 || len(objects(rows[1]["requests"])) != 1 ||
		obj(obj(obj(rows[1]["chats"])["group"])["target"])["botId"] != "fixture-bot" {
		t.Fatalf("migrated connection projection differs: %#v", rows)
	}
}

func TestUpdateCheckDisabledUsesIdleContract(t *testing.T) {
	home, root := storeFixture(t)
	repo := NewRepository(home, root)
	called := 0
	config := Config{Version: "0.2.72-g1review", External: ExternalReads{
		Update: func(_ context.Context, _ string, _ string) Reply {
			called++
			return Success(object{"enabled": true})
		},
	}}
	for _, disable := range []bool{false, true} {
		config.DisableUpdateCheck = disable
		s := NewService(repo, config)
		response := obj(value(t, call(t, s, BrowserOwner, "update-check", object{})))
		if disable {
			dsh := obj(response["dsh"])
			if called != 1 || response["mode"] != "notify" || response["enabled"] != false ||
				response["current"] != config.Version || dsh["phase"] != "idle" || dsh["available"] != false ||
				len(dsh) != 10 || dsh["current"] != nil || dsh["verified"] != nil {
				t.Fatalf("unexpected disabled update view: %+v", response)
			}
		} else if called != 1 || response["enabled"] != true {
			t.Fatalf("enabled update engine not called: %+v", response)
		}
	}
	seed(t, home, `INSERT INTO settings(name,data) VALUES ('host-features','{"updateCheck":false}')`)
	config.DisableUpdateCheck = false
	s := NewService(repo, config)
	status := obj(value(t, call(t, s, BrowserOwner, "update-check", object{})))
	if called != 1 || status["enabled"] != false {
		t.Fatalf("stored update configuration was ignored: %+v", status)
	}
}

func TestExecutionLayoutKeepsTextAndRemovesBridgeDuplicates(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home, `INSERT INTO entities(kind,id,position,data) VALUES
		('bots','lead',0,'{"id":"lead","sessionId":"part"}')`)
	_, err := home.History.ExecContext(t.Context(), `
		INSERT INTO execution_turns(part,turn,started_at) VALUES ('part',1,'2026-01-01T00:00:00Z');
		INSERT INTO execution_events(seq,part,turn,identity,data) VALUES
		 (1,'part',1,'tool:command','{"type":"tool","id":"command","name":"exec_command","status":"completed","input":"npm test"}'),
		 (2,'part',1,'tool:shadow','{"type":"tool","id":"shadow","name":"mcp__godbot__work_open","status":"completed"}'),
		 (3,'part',1,'message:1','{"type":"text","layout":[{"type":"text","text":"Before"},
		   {"type":"activity","id":"command","name":"exec_command"},{"type":"host-tool","id":"godbot-tool"}]}'),
		 (4,'part',1,'tool:godbot-tool','{"type":"tool","id":"godbot-tool","name":"work_open",
		   "status":"completed","output":{"workItemId":"GB-3"}}')`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(NewRepository(home, root), Config{})
	input := object{"botId": "lead", "sessionId": "part", "turn": 1}
	process := obj(value(t, call(t, s, BrowserOwner, "turn-process", input)))
	rows, _ := process["events"].([]processRow)
	if len(rows) != 3 || rows[0].Text != "Before" || rows[1].ToolID != "command" ||
		rows[1].Text != "npm test" || rows[2].WorkItemID != "GB-3" {
		t.Fatalf("the receipt does not follow the stored layout: %+v", rows)
	}
	input["knownRev"] = process["rev"]
	result := obj(value(t, call(t, s, BrowserOwner, "turn-process", input)))
	if result["unchanged"] != true || result["events"] != nil {
		t.Fatalf("a known receipt should be unchanged: %+v", result)
	}
}

func TestFrozenReadOnlyAllowlist(t *testing.T) {
	var policy struct {
		Endpoints []struct {
			Name     string
			ReadOnly bool
		}
	}
	path := filepath.Join("..", "..", "contracts", "team-channel.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}
	s := NewService(NewRepository(nil, nil), Config{})
	reads := 0
	for _, e := range policy.Endpoints {
		reply := call(t, s, BrowserOwner, e.Name, object{})
		blocked := reply.Error != nil && reply.Error.Code == "bot/read-only"
		if e.ReadOnly {
			reads++
		}
		if e.ReadOnly == blocked {
			t.Errorf("%s readonly=%v blocked=%v", e.Name, e.ReadOnly, blocked)
		}
	}
	if reads != 61 {
		t.Fatalf("unexpected freeze policy: %d reads", reads)
	}
	fault(t, call(t, s, RemotePeer, "board-view", object{}), "bot/refused")
	fault(t, call(t, s, RemotePeer, "turn-process", object{"scope": "delegated"}), "bot/refused")
	fault(t, call(t, s, PhoneOwner, "phone-pair", object{}), "bot/refused")
	empty := obj(value(t, call(t, s, BrowserOwner, "board-view", object{})))
	for _, column := range objects(empty["columns"]) {
		if len(objects(column["items"])) != 0 {
			t.Fatalf("a new workspace has no cards: %+v", column)
		}
	}
}

func storeFixture(t *testing.T) (*store.Home, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	h, err := store.OpenHome(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return h, root
}

func seed(t *testing.T, home *store.Home, queries ...string) {
	t.Helper()
	for _, query := range queries {
		if _, err := home.Main.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGroupChatReadsActualLedgerRanges(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','lead',0,'{"id":"lead","name":"Lead","color":"blue"}')`,
		`INSERT INTO entities(kind,id,position,data) VALUES ('rooms','room',0,'{"id":"room","members":["lead"],"sessionId":"part"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',0,'user/message',100,'{"type":"user/message","seq":0,"time":100,"surfaceOp":"append","data":{"source":{"kind":"user"},"content":[{"type":"text","text":"User question"}]}}'),
			('part',1,'tool/result',400,'{"type":"tool/result","seq":1,"time":400,"data":{"message":{"toolCallId":"recorded-call","content":[{"type":"text","text":"{\"from\":1,\"anchor\":\"anchor-one\"}"}]}}}')`)
	if err := root.Mkdir("ledger", 0o700); err != nil {
		t.Fatal(err)
	}
	log := strings.Join([]string{
		`{"event":"anchor","id":"anchor-one","from":1}`,
		`{"seq":1,"time":100,"text":"Already in the Session","session":true}`,
		`{"seq":2,"time":200,"botId":"lead","text":"Member reply","work":{"sessionId":"member-part","turn":1,"tools":2}}`,
		`{"event":"anchor","id":"anchor-two","from":3}`,
		`{"seq":3,"time":400,"botId":"lead","text":"Next round"}`,
	}, "\n")
	if err := root.WriteFile("ledger/group-room.jsonl", []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewService(NewRepository(home, root), Config{})
	view := obj(value(t, call(t, s, PhoneOwner, "room-chat", object{"roomId": "room"})))
	items := objects(view["items"])
	if len(items) != 2 || items[0]["text"] != "User question" || items[1]["text"] != "Member reply" || items[1]["id"] != "recorded-call:0" || items[1]["botId"] != "lead" || obj(items[1]["work"])["sessionId"] != "member-part" {
		t.Fatalf("incorrect imported group history: %+v", items)
	}
	rows := obj(value(t, call(t, s, BrowserOwner, "group-rows", object{"roomId": "room", "from": 1, "anchor": "anchor-one"})))
	if len(objects(rows["rows"])) != 1 || rows["open"] != false {
		t.Fatalf("incorrect settled ranges: %+v", rows)
	}
}

func TestReadBoardBindsFileToItsCard(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','lead',0,'{"id":"lead","name":"Lead"}'),('bots','private',1,'{"id":"private","name":"Private","private":true}')`,
		`INSERT INTO board_cards(number,kind,source_id,meta,summary) VALUES
			(1,'draft','draft-1','{"title":"Fixture","criteria":"Read the report"}','{"title":"Fixture","owner":"lead","phase":"todo","refs":["bot/lead"]}'),
			(2,'draft','draft-2','{}','{"title":"Private","owner":"private","phase":"todo","refs":["bot/private"]}')`,
		`INSERT INTO board_comments(id,number,root_id,data) VALUES ('comment-1',1,'comment-1','{"body":"Report","revision":1,"createdAt":100}')`,
		`INSERT INTO board_comment_files(id,comment_id,name,mime,bytes) VALUES ('file-1','comment-1','report.txt','text/plain',x'6f6b')`)
	s := NewService(NewRepository(home, root), Config{})
	view := obj(value(t, call(t, s, BrowserOwner, "board-view", object{"phase": "todo"})))
	cards := objects(objects(view["columns"])[0]["items"])
	if len(cards) != 1 || cards[0]["id"] != "GB-1" {
		t.Fatalf("incorrect board visibility: %+v", cards)
	}
	detail := obj(value(t, call(t, s, BrowserOwner, "board-item", object{"id": "GB-1"})))
	if detail["criteria"] != "Read the report" || detail["readOnly"] != true {
		t.Fatalf("incorrect card: %+v", detail)
	}
	file := object{"id": "GB-1", "commentId": "comment-1", "fileId": "file-1"}
	if got := obj(value(t, call(t, s, BrowserOwner, "board-comment-file", file))); got["bytes"] != "b2s=" {
		t.Fatalf("incorrect stored attachment: %+v", got)
	}
	file["id"] = "GB-2"
	fault(t, call(t, s, BrowserOwner, "board-comment-file", file), "bot/not-found")
}

type fixtureChanges struct{}

func (fixtureChanges) Summary(_ context.Context, id string, seq int64) (map[string]any, bool) {
	if id != "known" || seq != 4 {
		return nil, false
	}
	return map[string]any{"turn": 1, "total": 1, "added": 1, "deleted": 0,
		"files": []object{{"path": "notes.md", "display": "notes.md", "added": 1, "deleted": 0}}}, true
}
func (fixtureChanges) Diff(_ context.Context, id string, seq, index int64) (map[string]any, bool) {
	return map[string]any{"kind": "text", "path": "notes.md", "hunks": []object{{"lines": []string{"+fixture"}}}}, id == "known" && seq == 4 && index == 0
}

func TestWorkspaceChangesAreScopedToTheAnnouncingEvent(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','known',0,'{"id":"known","name":"Known"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES ('known',4,'workspace/changes',10,'{"type":"workspace/changes","seq":4,"time":10,"data":{"turn":1}}')`)
	repo := NewRepository(home, root)
	payload := object{"sessionId": "known", "seq": 4, "index": 0}
	cold := NewService(repo, Config{})
	if value(t, call(t, cold, BrowserOwner, "changes-check", payload)) != false {
		t.Fatal("an imported event only announces a live report")
	}
	live := NewService(repo, Config{Changes: fixtureChanges{}})
	fault(t, call(t, live, RemotePeer, "changes-summary", payload), "bot/refused")
	if value(t, call(t, live, BrowserOwner, "changes-check", payload)) != true {
		t.Fatal("the actual Session has a report")
	}
	diff := obj(value(t, call(t, live, BrowserOwner, "changes-diff", payload)))
	if str(diff["path"]) != "notes.md" || len(objects(diff["hunks"])) != 1 {
		t.Fatalf("unexpected live report %+v", diff)
	}
	payload["index"] = 1
	fault(t, call(t, live, BrowserOwner, "changes-diff", payload), "bot/refused")
	payload["sessionId"] = "unrelated"
	payload["index"] = 0
	if value(t, call(t, live, BrowserOwner, "changes-check", payload)) != false {
		t.Fatal("a different Session cannot use those coordinates")
	}
}

// partActivity carries DSH's session-list time: the later of the session's creation and
// the user's last prompt. Bot replies, handoffs and titles do not move a part.
func TestPartActivityFollowsTheSessionList(t *testing.T) {
	home, root := storeFixture(t)
	session := func(id string, created int) string {
		return `INSERT INTO sessions(id,header,created_at,cwd,event_count,source_path,source_sha256,source_events,reason) VALUES ('` +
			id + `','{}',` + strconv.Itoa(created) + `,'/',0,'x','x',0,'ref')`
	}
	event := func(id string, seq, at int, kind, source string) string {
		line := `{"seq":` + strconv.Itoa(seq) + `,"type":"` + kind + `","time":` + strconv.Itoa(at) + `,"data":{"source":{"kind":"` + source + `"},"content":[]}}`
		return `INSERT INTO session_events(session_id,seq,type,time,line) VALUES ('` + id + `',` + strconv.Itoa(seq) + `,'` + kind + `',` + strconv.Itoa(at) + `,'` + line + `')`
	}
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','lead',0,'{"id":"lead","name":"Lead","sessionId":"now","segments":[{"sessionId":"missing"},{"sessionId":"old"},{"sessionId":"stepped"}]}')`,
		session("old", 100), session("now", 200),
		event("old", 0, 500, "user/message", "user"),
		event("old", 1, 900, "assistant/message", "bot"),
		event("old", 2, 950, "user/message", "bot"),
		event("old", 3, 960, "session/title", "user"),
		event("now", 0, 1000, "user/message", "bot"),
		event("now", 1, 1100, "turn/end", "bot"),
		session("stepped", 100),
		event("stepped", 0, 700, "user/message", "user"),
		event("stepped", 1, 600, "user/message", "user"))
	events := make(chan string, 4)
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Version: "1.0.0-test", Publish: func(name string, _ any) error {
		events <- name
		return nil
	}})
	cold := obj(value(t, call(t, s, BrowserOwner, "state", object{"sessionOrder": true})))
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("the historical view was not published")
	}
	warm := obj(value(t, call(t, s, BrowserOwner, "state", object{"since": cold["revision"], "live": cold["liveKey"], "sessionOrder": true})))
	activity := obj(warm["partActivity"])
	// A clock that stepped back still counts the last prompt in sequence, as DSH does.
	if len(activity) != 3 || number(activity["old"]) != 500 || number(activity["now"]) != 200 || number(activity["stepped"]) != 600 {
		t.Fatalf("part activity should follow the session list: %+v", activity)
	}
}

func TestAgentReceiptPreviewAndDetail(t *testing.T) {
	participant := object{"threadId": "child", "path": "/root/reviewer", "status": "completed", "message": "Agent result"}
	receipt := object{"type": "tool", "id": "launch", "name": "subAgentActivity", "activityKind": "agent", "status": "completed",
		"agent": object{"action": "started", "model": "gpt-6-luna", "prompt": "Review the plan", "agents": []any{participant}}}
	preview := executionToolPreview(receipt)
	agent := obj(preview["agent"])
	child := first(objects(agent["agents"]))
	if !yes(preview["detailAvailable"]) || str(agent["action"]) != "started" || str(child["status"]) != "completed" || agent["prompt"] != nil || child["message"] != nil {
		t.Fatalf("agent preview %#v", preview)
	}
	detail := obj(toolDetail(receipt, nil)["agent"])
	if str(detail["prompt"]) != "Review the plan" || str(first(objects(detail["agents"]))["message"]) != "Agent result" {
		t.Fatalf("agent tool detail %#v", detail)
	}
}

package team

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

type trackedNativeWriter struct {
	nativeWriter
	reads []string
}

func (w *trackedNativeWriter) NativeTurns(_ context.Context, sessionID string) []NativeTurn {
	w.reads = append(w.reads, sessionID)
	return w.turns
}

func TestSavedCodexAgentReceiptReadsMatchingNativeDetail(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','coder',0,'{"id":"coder","name":"Coder","sessionId":"part","model":"local-codex-cli/gpt-5.6-luna"}'),
			('bots','other',1,'{"id":"other","name":"Other","sessionId":"other-part"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',0,'turn/start',100000,'{"seq":0,"type":"turn/start","time":100000,"data":{"turn":1}}'),
			('part',1,'assistant/message',100500,'{"seq":1,"type":"assistant/message","time":100500,"data":{"turn":1,
				"message":{"role":"assistant","content":[{"type":"text","text":"Agent review finished."}]}}}'),
			('part',2,'turn/end',100600,'{"seq":2,"type":"turn/end","time":100600,"data":{"turn":1,"reason":{"kind":"completed"}}}')`)
	if _, err := home.History.Exec(`
		INSERT INTO execution_turns(part,turn,started_at) VALUES ('part',1,'2026-01-01T00:00:00Z');
		INSERT INTO execution_events(part,turn,identity,data) VALUES
			('part',1,'tool:old-legacy','{"type":"tool","id":"old-legacy","name":"collabAgentToolCall","status":"interrupted","output":"existing output"}'),
			('part',1,'tool:old-modern','{"type":"tool","id":"old-modern","name":"subAgentActivity","status":"completed"}'),
			('part',1,'tool:wrong-kind','{"type":"tool","id":"wrong-kind","name":"collabAgentToolCall","status":"completed"}'),
			('part',1,'tool:wrong-id','{"type":"tool","id":"wrong-id","name":"collabAgentToolCall","status":"completed"}'),
			('part',1,'tool:saved','{"type":"tool","id":"saved","name":"collabAgentToolCall","status":"completed","agent":{"action":"wait"}}');`); err != nil {
		t.Fatal(err)
	}
	agent := object{"action": "spawnAgent", "prompt": "Review the plan."}
	modern := object{"action": "started", "model": "gpt-6-luna"}
	writer := &trackedNativeWriter{nativeWriter: nativeWriter{turns: []NativeTurn{{
		StartedAt: time.UnixMilli(101_000), Events: []map[string]any{
			{"type": "tool", "id": "old-legacy", "name": "collabAgentToolCall", "activityKind": "agent", "status": "completed", "output": "native output", "agent": agent},
			{"type": "tool", "id": "old-modern", "name": "subAgentActivity", "activityKind": "agent", "agent": modern},
			{"type": "tool", "id": "wrong-kind", "name": "subAgentActivity", "activityKind": "agent", "agent": modern},
			{"type": "tool", "id": "saved", "name": "collabAgentToolCall", "activityKind": "agent", "agent": agent},
			{"type": "text", "text": "Agent review finished."},
		},
	}}}}
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Writer: writer})
	request := func(botID, scope, toolID string) object {
		body := object{"botId": botID, "sessionId": "part", "turn": 1}
		if scope != "" {
			body["scope"] = scope
		}
		if toolID != "" {
			body["toolId"] = toolID
		}
		return body
	}
	dispatch := func(body object) Reply {
		t.Helper()
		body["action"] = "execution.history"
		raw, err := json.Marshal(object{"request": body})
		if err != nil {
			t.Fatal(err)
		}
		return s.RPC(t.Context(), "dispatch", raw)
	}
	preview := request("coder", "", "")
	preview["onlyTools"] = true
	if got := objects(obj(value(t, dispatch(preview)))["events"]); len(got) != 5 || got[0]["agent"] != nil {
		t.Fatalf("tool previews %+v", got)
	}
	fault(t, dispatch(request("other", "inline", "old-legacy")), "bot/refused")
	fault(t, dispatch(request("other", "", "old-legacy")), "bot/refused")
	fault(t, call(t, s, PhoneOwner, "chat-tool", request("other", "", "old-legacy")), "bot/refused")
	if len(writer.reads) != 0 {
		t.Fatalf("unexpected native reads before authorized expansion: %v", writer.reads)
	}

	inline := first(objects(obj(value(t, dispatch(request("coder", "inline", "old-legacy"))))["events"]))
	if obj(inline["agent"])["prompt"] != agent["prompt"] || inline["output"] != "existing output" || inline["status"] != "interrupted" {
		t.Fatalf("inline detail %+v", inline)
	}
	numbered := first(objects(obj(value(t, dispatch(request("coder", "", "old-modern"))))["events"]))
	if obj(numbered["agent"])["model"] != modern["model"] {
		t.Fatalf("numbered detail %+v", numbered)
	}
	mobile := obj(value(t, call(t, s, PhoneOwner, "chat-tool", request("coder", "", "old-legacy"))))
	if obj(mobile["agent"])["prompt"] != agent["prompt"] || mobile["output"] != "existing output" {
		t.Fatalf("mobile detail %+v", mobile)
	}
	for _, toolID := range []string{"wrong-kind", "wrong-id"} {
		detail := first(objects(obj(value(t, dispatch(request("coder", "inline", toolID))))["events"]))
		if detail["id"] != toolID || detail["agent"] != nil {
			t.Fatalf("mismatched detail %+v", detail)
		}
	}
	reads := len(writer.reads)
	detail := first(objects(obj(value(t, dispatch(request("coder", "inline", "saved"))))["events"]))
	if obj(detail["agent"])["action"] != "wait" || len(writer.reads) != reads {
		t.Fatalf("existing agent detail was replaced: %+v, reads %v", detail, writer.reads)
	}
	writer.turns = append(writer.turns, writer.turns[0])
	detail = first(objects(obj(value(t, dispatch(request("coder", "inline", "old-legacy"))))["events"]))
	if detail["id"] != "old-legacy" || detail["agent"] != nil {
		t.Fatalf("ambiguous native turn was used or detail was persisted: %+v", detail)
	}
	for _, sessionID := range writer.reads {
		if sessionID != "part" {
			t.Fatalf("read a different native session: %v", writer.reads)
		}
	}
}

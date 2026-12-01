package team

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// nativeWriter is a writable host whose local agent recorded a turn itself.
type nativeWriter struct{ turns []NativeTurn }

func (nativeWriter) Write(context.Context, Caller, string, map[string]any) (Reply, bool) {
	return Reply{}, false
}
func (nativeWriter) Live() map[string]any { return nil }
func (nativeWriter) RPC(context.Context, string, json.RawMessage) (Reply, bool) {
	return Reply{}, false
}
func (nativeWriter) KeyPresent(string) bool { return false }
func (w nativeWriter) NativeTurns(context.Context, string) []NativeTurn {
	return w.turns
}

// A turn the execution history does not hold reads its work process from what
// the CLI recorded itself, when exactly one recorded turn near it ends with the
// same words (execution-history.js matchNative).
func TestTurnProcessFromTheCLIsOwnRecord(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','coder',0,'{"id":"coder","name":"Coder","sessionId":"part","model":"local-claude-code/default"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',0,'turn/start',100000,'{"seq":0,"type":"turn/start","time":100000,"data":{"turn":1}}'),
			('part',1,'user/message',100001,'{"seq":1,"type":"user/message","time":100001,"surfaceOp":"append",
				"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"List the files."}]}}'),
			('part',2,'assistant/message',100500,'{"seq":2,"type":"assistant/message","time":100500,"surfaceOp":"append",
				"data":{"turn":1,"message":{"role":"assistant","content":[{"type":"text","text":"Two files are here."}]}}}'),
			('part',3,'turn/end',100600,'{"seq":3,"type":"turn/end","time":100600,"data":{"turn":1,"reason":{"kind":"completed"}}}')`)
	recorded := []NativeTurn{{StartedAt: time.UnixMilli(101_000), Events: []map[string]any{
		{"type": "input", "text": "List the files."},
		{"type": "tool", "id": "native-ls", "name": "Bash", "status": "completed", "input": map[string]any{"command": "ls"}, "output": "a\nb"},
		{"type": "text", "text": "Two files are here."},
	}}}
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Writer: nativeWriter{turns: recorded}})
	process := plain(t, value(t, call(t, s, BrowserOwner, "turn-process", object{"botId": "coder", "sessionId": "part", "turn": 1})))
	var tool object
	for _, row := range objects(process["events"]) {
		if str(row["type"]) == "tool" {
			tool = row
		}
	}
	if tool == nil || str(tool["toolId"]) != "native-ls" || str(tool["name"]) != "Bash" || str(tool["status"]) != "completed" {
		t.Fatalf("work process %+v", process)
	}
	detail := plain(t, value(t, call(t, s, BrowserOwner, "chat-tool", object{"botId": "coder", "sessionId": "part", "turn": 1, "toolId": "native-ls"})))
	if detail["output"] != "a\nb" {
		t.Fatalf("tool detail %+v", detail)
	}

	// Two recorded turns with the same words match neither.
	s = NewService(NewRepository(home, root), Config{Context: t.Context(), Writer: nativeWriter{turns: append(recorded, recorded[0])}})
	process = plain(t, value(t, call(t, s, BrowserOwner, "turn-process", object{"botId": "coder", "sessionId": "part", "turn": 1})))
	for _, row := range objects(process["events"]) {
		if str(row["type"]) == "tool" {
			t.Fatalf("an ambiguous record was used: %+v", process)
		}
	}
}

// plain is a reply as a client reads it.
func plain(t *testing.T, value any) object {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out object
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testdata/json-stringify.json holds inputs and the frozen host's answers for
// them, written by testdata/json-stringify.mjs on Node (mobileToolDetail's
// replacer and JSON.stringify).
type stringifyCases struct {
	LoggedResult  string   `json:"loggedResult"`
	LoggedOutput  string   `json:"loggedOutput"`
	HistoryRow    string   `json:"historyRow"`
	HistoryInput  string   `json:"historyInput"`
	HistoryOutput string   `json:"historyOutput"`
	LongRow       string   `json:"longRow"`
	LongOutput    string   `json:"longOutput"`
	Strings       []string `json:"strings"`
	Stringified   []string `json:"stringified"`
}

func loadStringifyCases(t *testing.T) stringifyCases {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "json-stringify.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases stringifyCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func sqlText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// chat-tool shows a tool's input and output as the frozen host does: <, > and &
// and U+2028 as they are, keys in their stored order (array indexes first),
// numbers as JavaScript prints them, inline base64 data elided, and the text cut
// at 8192 UTF-16 units.
func TestToolDetailsMatchFrozenHost(t *testing.T) {
	cases := loadStringifyCases(t)
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','lead',0,'{"id":"lead","name":"Lead","sessionId":"part"}'),
			('bots','keeper',1,'{"id":"keeper","name":"Keeper","sessionId":"hist"}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',0,'turn/start',100,'{"type":"turn/start","seq":0,"time":100,"data":{"turn":1}}'),
			('part',1,'user/message',101,'{"type":"user/message","seq":1,"time":101,"data":{"content":[{"type":"text","text":"Read it"}],"source":{"kind":"user"},"role":"user","id":"u1"},"surfaceOp":"append"}'),
			('part',2,'tool/call',102,'{"type":"tool/call","seq":2,"time":102,"data":{"turn":1,"step":1,"callId":"c1","name":"read","arguments":"{\"path\":\"a <b>.txt\"}"}}'),
			('part',3,'tool/result',103,`+sqlText(`{"type":"tool/result","seq":3,"time":103,"data":`+cases.LoggedResult+`,"sourceEventSeqs":[2],"surfaceOp":"append"}`)+`),
			('part',4,'turn/end',104,'{"type":"turn/end","seq":4,"time":104,"data":{"turn":1,"reason":{"kind":"completed"}}}')`)
	if _, err := home.History.ExecContext(t.Context(), `
		INSERT INTO execution_turns(part,turn,started_at) VALUES ('hist',1,'2026-01-01T00:00:00Z');
		INSERT INTO execution_events(seq,part,turn,identity,data) VALUES
		 (1,'hist',1,'tool:t2',`+sqlText(cases.HistoryRow)+`),
		 (2,'hist',1,'tool:t3',`+sqlText(cases.LongRow)+`)`); err != nil {
		t.Fatal(err)
	}
	s := NewService(NewRepository(home, root), Config{})
	detail := func(bot, part, tool string) object {
		t.Helper()
		return obj(value(t, call(t, s, BrowserOwner, "chat-tool", object{"botId": bot, "sessionId": part, "turn": 1, "toolId": tool})))
	}
	logged := detail("lead", "part", "c1")
	if logged["output"] != cases.LoggedOutput || logged["input"] != `{"path":"a <b>.txt"}` {
		t.Errorf("logged tool\n got %q\nwant %q", logged["output"], cases.LoggedOutput)
	}
	history := detail("keeper", "hist", "t2")
	if history["input"] != cases.HistoryInput {
		t.Errorf("history input\n got %q\nwant %q", history["input"], cases.HistoryInput)
	}
	if history["output"] != cases.HistoryOutput {
		t.Errorf("history output\n got %q\nwant %q", history["output"], cases.HistoryOutput)
	}
	if long := detail("keeper", "hist", "t3"); long["output"] != cases.LongOutput {
		t.Errorf("long output: got %d bytes, want %d", len(str(long["output"])), len(cases.LongOutput))
	}
}

// The JSON.stringify helpers write strings as JavaScript does.
func TestJSONStringifyStrings(t *testing.T) {
	cases := loadStringifyCases(t)
	for i, text := range cases.Strings {
		want := cases.Stringified[i]
		for name, got := range map[string]string{
			"jsString":     jsString(text),
			"jsonText":     jsonText(text),
			"encodeJSJSON": string(encodeJSJSON(text)),
			"jsStringify":  jsStringify(text, stringifyOptions{}),
			"jsonEscaped":  `"` + jsonEscaped(text) + `"`,
		} {
			if got != want {
				t.Errorf("%s(%q)\n got %s\nwant %s", name, text, got, want)
			}
		}
	}
	// Only real escapes become the characters; an escaped backslash stays.
	if got := string(unescapeLineSeparators([]byte(`"\\u2028\u2028\u2029"`))); got != "\"\\\\u2028\u2028\u2029\"" {
		t.Errorf("unescape: %s", got)
	}
	// Objects keep their decoded order; Go-built ones fall back to sorted keys.
	order := keyOrder{}
	row, err := decodeOrdered(`{"b":{"z":1,"y":2},"a":[{"d":1,"c":2}],"1":0}`, order)
	if err != nil {
		t.Fatal(err)
	}
	if got := jsStringify(row, stringifyOptions{order: order}); got != `{"1":0,"b":{"z":1,"y":2},"a":[{"d":1,"c":2}]}` {
		t.Errorf("decoded order: %s", got)
	}
	if got := jsStringify(map[string]any{"b": 1, "a": 2}, stringifyOptions{}); got != `{"a":2,"b":1}` {
		t.Errorf("unrecorded order: %s", got)
	}
}

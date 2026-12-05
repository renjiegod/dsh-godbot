package team

import (
	"encoding/json"
	"slices"
	"testing"
)

// The message that opened a private request's turn is the one the receiving chat
// offers its tool details from (delegated-tools.js delegatedOpenings).
func TestDelegatedOpenings(t *testing.T) {
	request := object{"kind": "bot", "role": "request", "senderSessionId": "sender", "exchangeId": "x1"}
	events := []object{
		{"seq": int64(1), "type": "turn/start", "data": object{"turn": int64(1)}},
		{"seq": int64(2), "type": "user/message", "data": object{"source": object{"kind": "user"}}},
		{"seq": int64(3), "type": "turn/end", "data": object{"turn": int64(1)}},
		{"seq": int64(4), "type": "turn/start", "data": object{"turn": int64(2)}},
		{"seq": int64(5), "type": "user/message", "data": object{"source": request}},
		{"seq": int64(6), "type": "assistant/message", "data": object{"turn": int64(2)}},
		{"seq": int64(7), "type": "user/message", "data": object{"source": object{"kind": "bot", "role": "request", "senderSessionId": "other"}}},
		{"seq": int64(8), "type": "turn/end", "data": object{"turn": int64(2)}},
		{"seq": int64(9), "type": "user/message", "data": object{"source": object{"kind": "bot", "role": "request", "roomId": "r1", "senderSessionId": "m"}}},
		{"seq": int64(10), "type": "turn/start", "data": object{"turn": int64(3)}},
	}
	got := delegatedOpenings(events)
	if len(got) != 1 || got[5] != 2 {
		t.Fatalf("openings %v", got)
	}
}

func TestDirectDelegationChatVisibility(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','receiver',0,'{"id":"receiver","sessionId":"part"}')`,
		`INSERT INTO team_fields(name,value) VALUES ('exchangeTurns','{"part":[1,2]}')`,
		`INSERT INTO session_events(session_id,seq,type,time,line) VALUES
			('part',1,'turn/start',1,'{"type":"turn/start","seq":1,"time":1,"data":{"turn":1}}'),
			('part',2,'user/message',2,'{"type":"user/message","seq":2,"time":2,
				"data":{"source":{"kind":"bot","role":"request","senderSessionId":"sender"}}}'),
			('part',3,'assistant/message',3,'{"type":"assistant/message","seq":3,"time":3,
				"data":{"turn":1,"message":{"content":[{"type":"text","text":"direct progress"}]}}}'),
			('part',4,'turn/end',4,'{"type":"turn/end","seq":4,"time":4,"data":{"turn":1}}'),
			('part',5,'turn/start',5,'{"type":"turn/start","seq":5,"time":5,"data":{"turn":2}}'),
			('part',6,'user/message',6,'{"type":"user/message","seq":6,"time":6,
				"data":{"source":{"kind":"bot","role":"request","exchangeId":"board-comment/42"}}}'),
			('part',7,'assistant/message',7,'{"type":"assistant/message","seq":7,"time":7,
				"data":{"turn":2,"message":{"content":[{"type":"text","text":"board progress"}]}}}'),
			('part',8,'turn/end',8,'{"type":"turn/end","seq":8,"time":8,"data":{"turn":2}}'),
			('part',9,'turn/start',9,'{"type":"turn/start","seq":9,"time":9,"data":{"turn":3}}'),
			('part',10,'assistant/message',10,'{"type":"assistant/message","seq":10,"time":10,
				"data":{"turn":3,"message":{"content":[{"type":"text","text":"ordinary reply"}]}}}')`)
	s := NewService(NewRepository(home, root), Config{Writer: &recordingWriter{}})
	readOnly := NewService(NewRepository(home, root), Config{})
	optIn := object{"botId": "receiver", "includeDelegated": true}
	optOut := object{"botId": "receiver", "includeDelegated": false}
	defaultRead := object{"botId": "receiver", "inlineTools": true}
	check := func(t *testing.T, reply Reply, want []string) {
		t.Helper()
		page := obj(value(t, reply))
		var texts []string
		for _, item := range page["items"].([]object) {
			if item["kind"] == "bot" {
				texts = append(texts, str(item["text"]))
			}
		}
		if !slices.Equal(texts, want) {
			t.Fatalf("chat texts = %v, want %v", texts, want)
		}
	}
	ordinary := []string{"ordinary reply"}
	direct := []string{"direct progress", "ordinary reply"}
	for _, tc := range []struct {
		name    string
		service *Service
		caller  Caller
		device  string
		body    object
		want    []string
	}{
		{"browser owner", s, BrowserOwner, "", optIn, direct},
		{"browser without opt-in", s, BrowserOwner, "", defaultRead, ordinary},
		{"paired phone", s, PhoneOwner, "phone", defaultRead, direct},
		{"paired phone opt-out", s, PhoneOwner, "phone", optOut, ordinary},
		{"unbound phone", s, PhoneOwner, "", optIn, ordinary},
		{"remote peer", s, RemotePeer, "", optIn, ordinary},
		{"read-only browser", readOnly, BrowserOwner, "", optIn, ordinary},
		{"read-only phone", readOnly, PhoneOwner, "phone", optIn, ordinary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.device != "" {
				ctx = WithPhoneDevice(ctx, tc.device)
			}
			body, err := json.Marshal(tc.body)
			if err != nil {
				t.Fatal(err)
			}
			check(t, tc.service.Call(ctx, tc.caller, Request{Endpoint: "chat", Payload: body}), tc.want)
		})
	}
	t.Run("scoped workbench", func(t *testing.T) {
		reply := ServeWorkbench(t.Context(), s.Call, Request{
			Endpoint: "chat", Payload: []byte(`{"botId":"receiver","includeDelegated":true}`),
		})
		check(t, reply, ordinary)
	})

	_, err := home.History.ExecContext(t.Context(), `
		INSERT INTO execution_turns(part,turn,started_at) VALUES
			('part',1,'2026-01-01T00:00:00Z'), ('part',2,'2026-01-01T00:00:00Z');
		INSERT INTO execution_events(seq,part,turn,identity,data) VALUES
			(1,'part',1,'tool:command','{"type":"tool","id":"command","name":"exec_command","input":"pwd","output":"/workspace"}'),
			(2,'part',1,'tool:secret','{"type":"tool","id":"secret","name":"request_secret","input":"secret request"}'),
			(3,'part',2,'tool:command','{"type":"tool","id":"command","name":"exec_command","output":"board output"}')`)
	if err != nil {
		t.Fatal(err)
	}
	inline := Request{
		Endpoint: "chat-tool",
		Payload:  []byte(`{"botId":"receiver","sessionId":"part","turn":1,"toolId":"command"}`),
	}
	t.Run("paired phone inline tool detail", func(t *testing.T) {
		ctx := WithPhoneDevice(t.Context(), "phone")
		detail := obj(value(t, s.Call(ctx, PhoneOwner, inline)))
		if detail["input"] != "pwd" || detail["output"] != "/workspace" {
			t.Fatalf("unexpected mobile tool detail: %v", detail)
		}
		fault(t, s.Call(ctx, PhoneOwner, Request{
			Endpoint: "chat-tool", Payload: []byte(`{"botId":"receiver","sessionId":"part","turn":1,"toolId":"secret"}`),
		}), "bot/refused")
		fault(t, s.Call(ctx, PhoneOwner, Request{
			Endpoint: "chat-tool", Payload: []byte(`{"botId":"receiver","sessionId":"part","turn":2,"toolId":"command"}`),
		}), "bot/refused")
		fault(t, readOnly.Call(ctx, PhoneOwner, inline), "bot/refused")
	})
	t.Run("unbound and scoped callers cannot open inline tool detail", func(t *testing.T) {
		fault(t, s.Call(t.Context(), PhoneOwner, inline), "bot/refused")
		fault(t, s.Call(t.Context(), RemotePeer, inline), "bot/refused")
		fault(t, ServeWorkbench(t.Context(), s.Call, inline), "bot/forbidden")
	})
	t.Run("delegated tool sheet can still open a board comment tool", func(t *testing.T) {
		ctx := WithPhoneDevice(t.Context(), "phone")
		detail := obj(value(t, s.Call(ctx, PhoneOwner, Request{
			Endpoint: "chat-tool", Payload: []byte(`{"botId":"receiver","sessionId":"part","turn":2,"toolId":"command","scope":"delegated"}`),
		})))
		if detail["output"] != "board output" {
			t.Fatalf("unexpected delegated tool detail: %v", detail)
		}
	})
}

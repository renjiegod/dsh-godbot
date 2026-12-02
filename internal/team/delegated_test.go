package team

import "testing"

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
				"data":{"turn":2,"message":{"content":[{"type":"text","text":"board progress"}]}}}')`)
	s := NewService(NewRepository(home, root), Config{Writer: &recordingWriter{}})
	for _, caller := range []Caller{BrowserOwner, PhoneOwner, RemotePeer} {
		body := object{"botId": "receiver", "includeDelegated": true}
		page := obj(value(t, call(t, s, caller, "chat", body)))
		var texts []string
		for _, item := range page["items"].([]object) {
			if item["kind"] == "bot" {
				texts = append(texts, str(item["text"]))
			}
		}
		if caller == BrowserOwner {
			if len(texts) != 1 || texts[0] != "direct progress" {
				t.Fatalf("browser received %v", texts)
			}
		} else if len(texts) != 0 {
			t.Fatalf("caller %v received %v", caller, texts)
		}
	}
}

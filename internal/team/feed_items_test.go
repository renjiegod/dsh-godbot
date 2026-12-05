package team

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
)

func TestMessageFeedItemsMatchFrozenShape(t *testing.T) {
	for _, fixture := range []struct {
		name, kind, data, want string
		hidden                 bool
	}{
		{"two text blocks, no reasoning or inline tools", session.TypeAssistantMessage,
			`{"turn":1,"step":3,"message":{"content":[{"type":"reasoning","text":"private reasoning"},{"type":"text","text":" hello "},{"type":"text","text":"   "},{"type":"tool-call","name":"exec_command"},{"type":"text","text":"second"}]}}`,
			`[{"kind":"bot","seq":7,"time":125,"turn":1,"text":" hello "},{"kind":"bot","seq":7,"time":125,"turn":1,"text":"second"}]`, false},
		{"hidden assistant", session.TypeAssistantMessage,
			`{"turn":1,"message":{"content":[{"type":"text","text":"private work result"}]}}`, `null`, true},
		{"user request id for composer reconciliation", session.TypeUserMessage,
			`{"source":{"kind":"user","rpcId":"web-123"},"content":[{"type":"text","text":"hello"}]}`,
			`[{"kind":"user","seq":7,"time":125,"text":"hello","requestId":"web-123"}]`, false},
		{"image references and real IM label", session.TypeUserMessage,
			`{"source":{"kind":"user","rpcId":"im:telegram:9","via":"wrong"},"content":[{"type":"text","text":"hello"},{"type":"image","attachment":{"attachmentId":"i1","mediaType":"image/png","name":"first.png"}}]}`,
			`[{"kind":"user","seq":7,"time":125,"text":"hello","images":1,"imageRefs":[{"attachmentId":"i1","mime":"image/png","name":"first.png"}],"via":"telegram"}]`, false},
		{"delegation row contains only public metadata", session.TypeUserMessage,
			`{"source":{"kind":"bot","role":"request","senderSessionId":"lead","senderName":"Lead","workItemId":"GB-1"},"content":[{"type":"text","text":"private request"}]}`,
			`[{"kind":"event","role":"request","seq":7,"time":125,"name":"Lead","botId":"lead","roomId":null,"workItemId":"GB-1"}]`, true},
		{"handoff stays invisible", session.TypeUserMessage,
			`{"source":{"kind":"bot","role":"request","handoff":true},"content":[{"type":"text","text":"internal handoff"}]}`, `null`, false},
		{"question answer", session.TypeUserMessage,
			`{"source":{"kind":"user-question-reply"},"content":[{"type":"text","text":"{\"kind\":\"answer_to_pending_question\",\"questions\":[{\"id\":\"q1\",\"question\":\"Continue?\"}],\"answers\":[{\"id\":\"q1\",\"selected\":[\"Yes\"]}]}"}]}`,
			`[{"kind":"answer","seq":7,"time":125,"questions":[{"id":"q1","question":"Continue?"}],"answers":[{"id":"q1","selected":["Yes"]}]}]`, false},
		{"view answer from WORKSPACE-CAPABILITIES golden", session.TypeUserMessage,
			`{"source":{"kind":"user-question-reply"},"content":[{"type":"text","text":"{\"kind\":\"answer_to_pending_view\",\"views\":[{\"id\":\"v1\",\"title\":\"发布验收\",\"view\":{\"type\":\"stack\",\"children\":[{\"type\":\"confirm\",\"id\":\"finish-review\"}]}}],\"answers\":[{\"id\":\"v1\",\"action\":\"finish-review\",\"values\":{\"confirmed\":true}}]}"}]}`,
			`[{"kind":"answer","seq":7,"time":125,"text":"[Answer to view card] 发布验收\nAnswer: confirmed","views":[{"id":"v1","title":"发布验收","view":{"type":"stack","children":[{"type":"confirm","id":"finish-review"}]}}],"answers":[{"id":"v1","action":"finish-review","values":{"confirmed":true}}]}]`, false},
		{"no raw tool result", session.TypeToolResult, `{"turn":1,"message":{"content":[{"type":"text","text":"private execution output"}]}}`, `null`, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			event := session.Event{Type: fixture.kind, Seq: 7, Time: 125, Data: json.RawMessage(fixture.data)}
			encoded, err := json.Marshal(MessageFeedItems(event, fixture.hidden))
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if json.Unmarshal(encoded, &got) != nil || json.Unmarshal([]byte(fixture.want), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("payload\n got %s\nwant %s", encoded, fixture.want)
			}
		})
	}
}

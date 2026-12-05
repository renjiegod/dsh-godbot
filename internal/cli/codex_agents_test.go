package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCodexAgentNoticeKeepsChildResultOnLaunchReceipt(t *testing.T) {
	proto := newCodexProto(nil)
	var rootEvents, otherEvents []rawEvent
	root := &codexThread{threadID: "root", turnID: "root-turn", push: func(event rawEvent) { rootEvents = append(rootEvents, event) }}
	other := &codexThread{threadID: "other", turnID: "other-turn", push: func(event rawEvent) { otherEvents = append(otherEvents, event) }}
	proto.threads[root], proto.threads[other] = true, true
	emit := func(method, params string) { proto.onNotice(method, json.RawMessage(params)) }
	launch := `{"threadId":"root","turnId":"root-turn","item":{"type":"subAgentActivity","id":"launch","kind":"started","agentThreadId":"child","agentPath":"/root/reviewer","model":"gpt-6-luna","reasoningEffort":"medium"}}`
	emit("item/started", launch)
	emit("item/completed", launch)
	emit("item/completed", `{"threadId":"unknown","turnId":"stray","item":{"type":"agentMessage","text":"unrelated"}}`)
	emit("turn/started", `{"threadId":"child","turn":{"id":"child-turn"}}`)
	emit("item/completed", `{"threadId":"child","turnId":"child-turn","item":{"type":"userMessage","content":[{"type":"text","text":"Review the test plan."}]}}`)
	emit("item/completed", `{"threadId":"child","turnId":"child-turn","item":{"type":"agentMessage","phase":"commentary","text":"intermediate"}}`)
	emit("item/completed", `{"threadId":"child","turnId":"later-turn","item":{"type":"agentMessage","phase":"final_answer","text":"unrelated follow-up"}}`)
	emit("turn/completed", `{"threadId":"root","turn":{"id":"root-turn","status":"completed"}}`)
	emit("turn/started", `{"threadId":"root","turn":{"id":"new-root-turn"}}`)
	terminal := `{"threadId":"root","turnId":"new-root-turn","item":{"type":"subAgentActivity","id":"new-id","kind":"completed","agentThreadId":"child","agentPath":"/root/reviewer"}}`
	emit("item/started", terminal)
	emit("item/completed", terminal)
	emit("turn/completed", `{"threadId":"child","turn":{"id":"child-turn","status":"completed","items":[{"type":"agentMessage","phase":"final_answer","text":"Both cases are covered."}]}}`)

	var statuses, results []string
	for _, event := range rootEvents {
		if tool := event.Tool; tool != nil {
			mustEqual(t, "receipt ID", tool.ID, "launch")
			mustEqual(t, "owning turn", event.turn, "root-turn")
			statuses = append(statuses, tool.Status)
			if agent := tool.Agent; agent != nil {
				participant := agent.Agents[0]
				mustEqual(t, "participant", participant.ThreadID, "child")
				mustEqual(t, "path", participant.Path, "/root/reviewer")
				mustEqual(t, "model", agent.Model, "gpt-6-luna")
				if participant.Message != "" {
					results = append(results, participant.Message)
					mustEqual(t, "late receipt", tool.Late, true)
					mustEqual(t, "child status", participant.Status, "completed")
					mustEqual(t, "child prompt", agent.Prompt, "Review the test plan.")
				}
			}
		} else if event.Type != EventStarted && event.Type != EventDone {
			t.Fatalf("unexpected root event %+v", event)
		}
	}
	if !slices.Equal(statuses, []string{"running", "completed", "updated", "updated", "updated"}) || !slices.Equal(results, []string{"Both cases are covered."}) || len(otherEvents) != 0 {
		t.Fatalf("statuses=%v results=%v other=%v", statuses, results, otherEvents)
	}
}

func TestCodexAgentDetailsStayStructuredWithinReceiptLimit(t *testing.T) {
	maxEscape := strings.Repeat("\x00<", 8200)
	ids := make([]string, 0, codexParticipantLimit+1)
	states := map[string]ToolParticipant{}
	for i := range codexParticipantLimit + 1 {
		id := fmt.Sprintf("%03d", i) + maxEscape[:397]
		ids = append(ids, id)
		states[id] = ToolParticipant{Status: maxEscape[:40], Message: maxEscape}
	}
	item, err := json.Marshal(map[string]any{"type": "collabAgentToolCall", "id": "wait", "tool": "wait",
		"prompt": maxEscape, "receiverThreadIds": ids, "agentsStates": states})
	must(t, err)
	detail := codexAgentTool(decode[map[string]json.RawMessage](item), false).Agent
	encoded, err := json.Marshal(detail)
	must(t, err)
	if !detail.Truncated || !utf8.ValidString(detail.Prompt) || len(detail.Agents) != codexParticipantLimit || len(encoded) >= 256<<10 {
		t.Fatalf("truncated=%v valid=%v participants=%d bytes=%d", detail.Truncated, utf8.ValidString(detail.Prompt), len(detail.Agents), len(encoded))
	}
}

func TestCodexLegacyAgentReceiptIncludesParticipantsInReceiverOrder(t *testing.T) {
	item := decode[map[string]json.RawMessage]([]byte(`{"type":"collabAgentToolCall","id":"wait","tool":"wait","status":"completed","receiverThreadIds":["second","first","second"],"agentsStates":{"extra":{"status":"errored","message":"Task failed."},"first":{"status":"completed","message":"Task done."}}}`))
	tool := codexAgentTool(item, false)
	mustEqual(t, "tool status", tool.Status, "completed")
	mustEqual(t, "tool action", tool.Agent.Action, "wait")
	want := []ToolParticipant{{ThreadID: "second"}, {ThreadID: "first", Status: "completed", Message: "Task done."},
		{ThreadID: "extra", Status: "errored", Message: "Task failed."}}
	if !slices.Equal(tool.Agent.Agents, want) {
		t.Fatalf("participants=%+v, want %+v", tool.Agent.Agents, want)
	}
}

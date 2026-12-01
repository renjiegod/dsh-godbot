package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

type queuedItem struct {
	ID      string `json:"id"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
}

func (h *g2Host) queue(sessionID string) (nextStep, nextTurn []queuedItem) {
	h.t.Helper()
	var state struct {
		Queue struct {
			NextStep []queuedItem `json:"nextStep"`
			NextTurn []queuedItem `json:"nextTurn"`
		} `json:"queue"`
	}
	if r := h.rpc("session/state", map[string]any{"request": map[string]any{"sessionId": sessionID}}, &state); !r.OK {
		h.t.Fatalf("session/state: %+v", r.Error)
	}
	return state.Queue.NextStep, state.Queue.NextTurn
}

func (h *g2Host) prompt(sessionID, mode, text string) reply {
	h.t.Helper()
	return h.rpc("session/prompt", map[string]any{"request": map[string]any{
		"requestId": uniqueID("prompt"), "sessionId": sessionID, "mode": mode,
		"content": []map[string]any{{"type": "text", "text": text}},
	}}, nil)
}

type turnEnd struct {
	Turn   int64 `json:"turn"`
	Reason struct {
		Kind   string `json:"kind"`
		Reason struct {
			Kind   string `json:"kind"`
			Reason string `json:"reason"`
		} `json:"reason"`
	} `json:"reason"`
}

func turnEnds(events []session.Event) []turnEnd {
	var out []turnEnd
	for _, e := range ofType(events, session.TypeTurnEnd) {
		var end turnEnd
		_ = json.Unmarshal(e.Data, &end)
		out = append(out, end)
	}
	return out
}

// userMessagesOf lists a turn's user messages with the step each was read in.
func userMessagesOf(events []session.Event, turn int64) [][2]any {
	var out [][2]any
	current, step := int64(0), int64(0)
	for _, e := range events {
		var data struct {
			Turn int64 `json:"turn"`
			Step int64 `json:"step"`
		}
		_ = json.Unmarshal(e.Data, &data)
		switch e.Type {
		case session.TypeTurnStart:
			current = data.Turn
		case session.TypeStepStart:
			step = data.Step
		case session.TypeUserMessage:
			if current == turn {
				out = append(out, [2]any{step, userTexts([]session.Event{e})[0]})
			}
		}
	}
	return out
}

// TestG2Steer is G2's steering of a model-routed private chat (the gap
// BOT-USER-FOLLOWUP leaves, SEM-CANCEL-008 in P0): a queued message steered while
// the model writes cuts the call and opens the next turn with it; steering while
// a tool runs does not cut, and the messages join the turn's next step in order;
// steering needs a running turn.
func TestG2Steer(t *testing.T) {
	gate := make(chan struct{})
	h := newG2Host(t)
	h.tools = func(r *host.Runtime) agent.Toolset {
		wait := agent.ToolFunc{Schema: schema("wait"), Run: func(ctx context.Context, _ agent.ToolCall) (agent.ToolResult, error) {
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return agent.TextResult("waited"), nil
		}}
		return host.NewToolset(r.AskUserTool(), wait)
	}
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		switch {
		case strings.Contains(input, "FOLLOWUP"):
			return "Followed up."
		case strings.Contains(input, "LONG-TASK"):
			<-ctx.Done()
			return nil
		case hasToolResult(call) || strings.Contains(input, "S2"):
			return "Steered done."
		case strings.Contains(input, "TOOL-TASK"):
			return []map[string]any{fakemessages.ToolUse("", "wait", map[string]any{})}
		}
		return fakemessages.DefaultReply
	})
	h.start()
	part := h.part(lead.id)

	// SEM-CANCEL-008, SEM-TURN-014 A, BOT-USER-FOLLOWUP: a queued follow-up
	// steered while the model writes cuts the call; it opens the next turn.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "LONG-TASK"}, nil)
	h.model.Wait(t, "the long task reaches the model", func(c []fakemessages.Call) bool { return len(c) == 1 })
	h.call("send", map[string]any{"sessionId": lead.id, "text": "FOLLOWUP why so long?"}, nil)
	var item queuedItem
	until(t, "the follow-up waits in the queue", func() bool {
		_, nextTurn := h.queue(part)
		if len(nextTurn) == 1 {
			item = nextTurn[0]
		}
		return item.ID != ""
	})
	if r := h.rpc("session/updateQueue", map[string]any{"request": map[string]any{"sessionId": part, "itemId": item.ID, "action": map[string]any{"kind": "steer"}}}, nil); !r.OK {
		t.Fatalf("updateQueue steer: %+v", r.Error)
	}
	h.answer(lead.id, "Followed up.")
	h.idle(part)
	ends := turnEnds(h.events(part))
	if len(ends) != 2 || ends[0].Reason.Kind != "aborted" || ends[0].Reason.Reason.Reason != "godbot/steer" ||
		ends[1].Turn != ends[0].Turn+1 || ends[1].Reason.Kind != "completed" {
		t.Fatalf("the steered turns ended %+v", ends)
	}
	followed := calls(h.model, inputHas("FOLLOWUP"))
	if len(followed) != 1 || !strings.Contains(string(followed[0].Body), "LONG-TASK") {
		t.Fatalf("the follow-up turn did not carry the conversation: %d calls", len(followed))
	}
	var cut struct {
		Status string `json:"status"`
	}
	for _, row := range h.chat(lead.id, map[string]any{"turnStatuses": true}) {
		if row.Kind == "turn-status" && row.Turn == ends[0].Turn {
			cut.Status = row.Status
		}
	}
	if cut.Status == "" || cut.Status == "completed" {
		t.Fatalf("the cut turn reads back as %q", cut.Status)
	}
	var stopped bool
	h.call("stop-chat", map[string]any{"botId": lead.id}, &stopped)
	if stopped {
		t.Fatal("stop-chat stopped an idle chat")
	}

	// SEM-TURN-003, SEM-CANCEL-009 A: steering while a tool runs does not cut;
	// the messages join the same turn's next step, in order.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "TOOL-TASK"}, nil)
	until(t, "the tool runs", func() bool { return len(ofType(h.events(part), session.TypeToolCall)) == 1 })
	for _, text := range []string{"S1", "S2"} {
		if r := h.prompt(part, "steer", text); !r.OK {
			t.Fatalf("steer %s: %+v", text, r.Error)
		}
	}
	time.Sleep(150 * time.Millisecond)
	if ends := turnEnds(h.events(part)); len(ends) != 2 {
		t.Fatalf("steering cut the tool's turn: %+v", ends)
	}
	close(gate)
	h.answer(lead.id, "Steered done.")
	h.idle(part)
	events := h.events(part)
	ends = turnEnds(events)
	turn := ends[len(ends)-1].Turn
	if len(ends) != 3 || ends[2].Reason.Kind != "completed" {
		t.Fatalf("the tool turn ended %+v", ends)
	}
	mustEqual(t, "the turn's user messages by step", userMessagesOf(events, turn), [][2]any{{1, "TOOL-TASK"}, {2, "S1"}, {2, "S2"}})

	// SEM-TURN-014 B: nothing to steer once the chat is idle.
	r := h.rpc("session/updateQueue", map[string]any{"request": map[string]any{"sessionId": part, "itemId": item.ID, "action": map[string]any{"kind": "steer"}}}, nil)
	if r.OK || !slices.Contains([]string{"session/steer-unavailable", "session/queue-item-not-found"}, r.Error.Code) {
		t.Fatalf("an idle steer answered %+v", r)
	}
}

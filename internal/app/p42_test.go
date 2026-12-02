package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// P4.2 on the Go host (goals, memory and skills), driven over HTTP as the frozen
// cases BOT-GOALS, BOT-FAILOVER-SECTIONS and BOT-SKILLS drive it.

type goalView struct {
	ID         string         `json:"id"`
	Status     string         `json:"status"`
	Activity   *string        `json:"activity"`
	Turns      int            `json:"turns"`
	Reason     string         `json:"reason"`
	Revision   int            `json:"revision"`
	Checkpoint map[string]any `json:"checkpoint"`
	SessionID  string         `json:"sessionId"`
}

func (h *g2Host) goal(botID, sessionID string) *goalView {
	h.t.Helper()
	var out struct {
		Goal *goalView `json:"goal"`
	}
	h.call("bot-goal-get", map[string]any{"botId": botID, "sessionId": sessionID}, &out)
	return out.Goal
}

var attemptRE = regexp.MustCompile(`attempt_id \\?"([^"\\]+)\\?"`)

// TestP42BotGoalLifecycle is BOT-GOALS' model-routed part: a goal queued behind a
// running turn, a goal turn per attempt, a progress report kept as the checkpoint
// while paused, resume, completion with evidence, and `/goal` with nothing shows it.
func TestP42BotGoalLifecycle(t *testing.T) {
	h := newG2Host(t)
	release := make(chan struct{})
	var mu sync.Mutex
	attempts := map[string]int{}
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		body := string(call.Body)
		if !strings.Contains(body, "[Godbot goal turn]") {
			if strings.Contains(input, "EARLIER-TURN") {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return "Fixture ready."
		}
		matches := attemptRE.FindAllStringSubmatch(body, -1)
		id := matches[len(matches)-1][1]
		if strings.Contains(input, "Goal report saved") {
			return "Checkpoint delivered."
		}
		mu.Lock()
		if _, ok := attempts[id]; !ok {
			attempts[id] = len(attempts) + 1
		}
		n := attempts[id]
		mu.Unlock()
		if n == 1 {
			return []map[string]any{fakemessages.ToolUse("", "report_bot_goal", map[string]any{"attempt_id": id, "status": "progress",
				"summary": "Reproduced the problem.", "next": "Verify all 20 checks."})}
		}
		return []map[string]any{fakemessages.ToolUse("", "report_bot_goal", map[string]any{"attempt_id": id, "status": "complete",
			"summary": "Verified.", "evidence": "All 20 checks passed."})}
	})
	h.start()
	part := h.part(lead.id)
	h.call("send", map[string]any{"sessionId": part, "text": "EARLIER-TURN", "requestId": uniqueID("send")}, nil)
	h.model.Wait(t, "the earlier turn reaches the model", func(all []fakemessages.Call) bool {
		for _, c := range all {
			if inputHas("EARLIER-TURN")(c) {
				return true
			}
		}
		return false
	})
	var started goalView
	h.call("bot-goal-command", map[string]any{"botId": lead.id, "sessionId": part, "input": "Verify the goal fixture.", "requestId": "r1"}, &started)
	until(t, "the goal waits for the running turn", func() bool {
		g := h.goal(lead.id, part)
		return g != nil && g.Activity != nil && *g.Activity == "queued" && g.Reason == "Waiting for the current turn"
	})
	var waits struct {
		BotGoalWaits map[string]string `json:"botGoalWaits"`
	}
	h.call("state", nil, &waits)
	mustEqual(t, "the live wait", waits.BotGoalWaits[started.ID], "Waiting for the current turn")
	close(release)
	until(t, "the first goal turn runs and saves its checkpoint", func() bool {
		g := h.goal(lead.id, part)
		return g != nil && g.Turns == 2 && g.Status == "completed"
	})
	g := h.goal(lead.id, part)
	mustEqual(t, "evidence", g.Checkpoint["evidence"], any("All 20 checks passed."))
	var shown json.RawMessage
	h.call("bot-goal-command", map[string]any{"botId": lead.id, "sessionId": part, "input": ""}, &shown)
	if !strings.Contains(string(shown), `"completed"`) {
		t.Fatalf("/goal shows %s", shown)
	}
	var commands []map[string]any
	if r := h.rpc("commands/list", map[string]any{"agentId": part}, &commands); !r.OK || len(commands) != 1 || commands[0]["name"] != "goal" {
		t.Fatalf("commands/list: %+v %v", r, commands)
	}
}

package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

const ticketTool = "mcp__tickets__write"

func decisions(events []session.Event) []string {
	var out []string
	for _, e := range ofType(events, "approval/decided") {
		var data struct {
			Outcome string `json:"outcome"`
		}
		_ = json.Unmarshal(e.Data, &data)
		out = append(out, data.Outcome)
	}
	return out
}

func resultFor(events []session.Event, tool string) toolResult {
	calls := map[string]bool{}
	for _, e := range ofType(events, session.TypeToolCall) {
		var data struct {
			CallID string `json:"callId"`
			Name   string `json:"name"`
		}
		_ = json.Unmarshal(e.Data, &data)
		if data.Name == tool {
			calls[data.CallID] = true
		}
	}
	var last toolResult
	for _, result := range toolResults(events) {
		if calls[result.CallID] {
			last = result
		}
	}
	return last
}

// TestG2Approval is G2's approval card (E4's approval on a model-routed Bot):
// a tool that asks shows a card in work.approvals; allow runs it exactly once,
// reject never; the first answer wins; a stopped turn cancels the card; a Bot on
// a never preset is refused without one; a restart drops the card and the
// resumed turn is told to ask again.
func TestG2Approval(t *testing.T) {
	var writes atomic.Int32
	runner := seedBot{id: "bot-runner", name: "Runner", model: "deepseek-official/deepseek-flash", permission: "danger-full-access"}
	h := newG2Host(t, lead, runner)
	h.tools = func(r *host.Runtime) agent.Toolset {
		ticket := agent.ToolFunc{Schema: schema(ticketTool), Run: func(context.Context, agent.ToolCall) (agent.ToolResult, error) {
			writes.Add(1)
			return agent.TextResult("ticket written"), nil
		}}
		return host.NewToolset(r.NeedsApproval(ticket, func(call agent.ToolCall) string { return "write a ticket for the review" }))
	}
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		switch {
		case strings.Contains(input, "You were waiting for the user's approval"):
			return "Asking again later."
		case hasToolResult(call):
			return "Ticket step done."
		case strings.Contains(input, "TICKET"):
			return []map[string]any{fakemessages.ToolUse("", ticketTool, map[string]any{"description": "Open the review ticket", "path": "tickets/review.md"})}
		}
		return fakemessages.DefaultReply
	})
	h.start()
	part := h.part(lead.id)
	card := func() (id string) {
		t.Helper()
		untilFor(t, "the approval card", 8*time.Second, func() bool { return len(h.state().Work.Approvals) == 1 })
		return h.state().Work.Approvals[0].ID
	}

	// SEM-APR-001: the card and allow.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "TICKET allow"}, nil)
	id := card()
	st := h.state()
	got := st.Work.Approvals[0]
	if got.SessionID != part || got.BotID != lead.id || got.Tool != ticketTool || got.Reason != "write a ticket for the review" ||
		got.Detail["text"] != "Open the review ticket" || got.Detail["code"] != "tickets/review.md" || got.At == 0 || !got.Answerable {
		t.Fatalf("the card reads %+v", got)
	}
	if st.Activity[lead.id] != "alert" {
		t.Fatalf("a Bot waiting for approval shows %v", st.Activity[lead.id])
	}
	if record := h.journal().Turns[part]; record.Approval == nil || record.Approval.Tool != ticketTool {
		t.Fatalf("the inflight record does not name the approval: %+v", record)
	}
	// SEM-APR-004: answers are checked.
	if r := h.try("approval-answer", map[string]any{"id": "no-such-card", "choice": "allow"}); r.OK || r.Error.Code != "bot/stale" || r.Error.Message != "This approval is no longer open" {
		t.Fatalf("an unknown card answered %+v", r)
	}
	if r := h.try("approval-answer", map[string]any{"id": id, "choice": "maybe"}); r.OK || r.Error.Code != "bot/invalid" || r.Error.Message != "Choose allow or reject" {
		t.Fatalf("an unknown choice answered %+v", r)
	}
	if writes.Load() != 0 {
		t.Fatal("the tool ran before it was allowed")
	}
	h.call("approval-answer", map[string]any{"id": id, "choice": "allow"}, nil)
	// The first answer wins; a later one is stale.
	if r := h.try("approval-answer", map[string]any{"id": id, "choice": "reject"}); r.OK || r.Error.Code != "bot/stale" {
		t.Fatalf("a second answer answered %+v", r)
	}
	h.answer(lead.id, "Ticket step done.")
	if n := writes.Load(); n != 1 {
		t.Fatalf("allow wrote %d times", n)
	}
	mustEqual(t, "decisions", decisions(h.events(part)), []string{"allowed-once"})
	if len(h.state().Work.Approvals) != 0 {
		t.Fatal("the answered card stayed")
	}

	// Reject: the tool never runs and the model reads the refusal.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "TICKET reject"}, nil)
	h.call("approval-answer", map[string]any{"id": card(), "choice": "reject"}, nil)
	h.idle(part)
	if n := writes.Load(); n != 1 {
		t.Fatalf("reject wrote: %d writes", n)
	}
	if result := resultFor(h.events(part), ticketTool); result.Code != "APPROVAL_REJECTED" || !strings.Contains(result.Text, `the user rejected tool "`+ticketTool+`"`) {
		t.Fatalf("the rejected call's result: %+v", result)
	}

	// SEM-APR-005: a stopped turn cancels its card; the call never started.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "TICKET stop"}, nil)
	card()
	var stopped bool
	h.call("stop-chat", map[string]any{"botId": lead.id}, &stopped)
	h.idle(part)
	if result := resultFor(h.events(part), ticketTool); !stopped || result.Code != agent.CodeToolAbortedBeforeCall {
		t.Fatalf("the cancelled call's result: %+v", result)
	}
	mustEqual(t, "decisions", decisions(h.events(part)), []string{"allowed-once", "rejected", "cancelled"})
	if len(h.state().Work.Approvals) != 0 || writes.Load() != 1 {
		t.Fatal("the cancelled card stayed or wrote")
	}

	// SEM-APR-006: a Bot whose preset never asks is refused without a card.
	runs := h.part(runner.id)
	h.call("send", map[string]any{"sessionId": runner.id, "text": "TICKET never"}, nil)
	h.answer(runner.id, "Ticket step done.")
	if result := resultFor(h.events(runs), ticketTool); result.Code != "APPROVAL_REJECTED" || writes.Load() != 1 {
		t.Fatalf("a never preset ran or asked: %+v", result)
	}
	mustEqual(t, "decisions", decisions(h.events(runs)), []string{"rejected"})

	// SEM-RES-008: a restart drops the card; the resumed turn is told to ask again.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "TICKET restart"}, nil)
	card()
	h.restart()
	h.answer(lead.id, "Asking again later.")
	if len(h.state().Work.Approvals) != 0 || writes.Load() != 1 {
		t.Fatal("a card survived the restart")
	}
	resumed := calls(h.model, inputHas("You were waiting for the user's approval to run "+ticketTool))
	if len(resumed) != 1 {
		t.Fatalf("%d resumed requests name the lost approval", len(resumed))
	}
}

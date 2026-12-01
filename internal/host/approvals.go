// Approval request, outcomes and audit events adapted from
// @deepseek-ai/dsh-user-approval and the approval denials of @deepseek-ai/dsh-tools
// 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

// Approval outcomes (dsh-user-approval types.ts).
const (
	AllowedOnce = "allowed-once"
	Rejected    = "rejected"
	Cancelled   = "cancelled"
	Unavailable = "unavailable"
)

// approvalBook keeps the approval cards a team session waits on
// (core/approvals.js): only in memory, like dsh's, so a restart drops them and
// the inflight note tells the resumed turn to ask again (SEM-RES-008).
type approvalBook struct {
	mu      sync.Mutex
	pending map[string]*approvalEntry
	order   []string
}

type approvalEntry struct {
	id, sessionID, botID, roomID, tool, reason string
	detail                                     object
	at                                         int64
	answer                                     chan string
}

func (b *approvalBook) init() { b.pending = map[string]*approvalEntry{} }

func (b *approvalBook) add(e *approvalEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending[e.id] = e
	b.order = append(b.order, e.id)
}

// settle removes an entry; only the first settle of an entry counts.
func (b *approvalBook) settle(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.pending[id]; !ok {
		return false
	}
	delete(b.pending, id)
	b.order = slices.DeleteFunc(b.order, func(other string) bool { return other == id })
	return true
}

func (b *approvalBook) waits(sessionID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.pending {
		if e.sessionID == sessionID {
			return true
		}
	}
	return false
}

// view is approvalsView: the cards in the team state's work.approvals.
func (b *approvalBook) view() []any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := []any{}
	for _, id := range b.order {
		e := b.pending[id]
		row := object{"id": e.id, "sessionId": e.sessionID, "botId": e.botID, "tool": e.tool, "reason": e.reason,
			"detail": e.detail, "at": e.at, "answerable": true}
		if e.roomID != "" {
			row["roomId"] = e.roomID
		}
		out = append(out, row)
	}
	return out
}

// bySession lists the sessions waiting for an answer, for the activity view.
func (b *approvalBook) bySession() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for _, e := range b.pending {
		out[e.sessionID] = true
	}
	return out
}

var approvalChoices = map[string]string{"allow": AllowedOnce, "reject": Rejected}

// answer is answerApproval: the first answer wins, a later one is stale.
func (b *approvalBook) answer(id, choice string) team.Reply {
	b.mu.Lock()
	e := b.pending[id]
	b.mu.Unlock()
	if e == nil {
		return team.Failure("bot/stale", "This approval is no longer open")
	}
	outcome, ok := approvalChoices[choice]
	if !ok {
		return team.Failure("bot/invalid", "Choose allow or reject")
	}
	select {
	case e.answer <- outcome:
	default:
		return team.Failure("bot/stale", "This approval is no longer open")
	}
	return team.Success(true)
}

// callDetail is core/turns.js callDetail: what a card shows of the call.
func callDetail(arguments json.RawMessage) object {
	var args object
	_ = decode(arguments, &args)
	detail := object{}
	pick := func(keys ...string) string {
		for _, key := range keys {
			if text := strings.TrimSpace(str(args[key])); text != "" {
				return text
			}
		}
		return ""
	}
	if text := pick("description", "justification"); text != "" {
		detail["text"] = clip(text, 300)
	}
	if code := pick("command", "cmd", "file_path", "path", "url", "query"); code != "" {
		detail["code"] = clip(code, 400)
	}
	return detail
}

// Ask is the approval request of a tool call (dsh ApprovalService.request with
// Godbot's card in front of it): the session's policy never → rejected without a
// card; otherwise a card waits in work.approvals until the team channel answers
// it or the turn stops (cancelled). Each request appends one approval/asked and
// one approval/decided in the calling step.
func (r *Runtime) Ask(ctx context.Context, call agent.ToolCall, reason string) string {
	id := r.cfg.NewID()
	asked := map[string]any{"id": id, "toolName": call.Name}
	if call.CallID != "" {
		asked["callId"] = call.CallID
	}
	if reason != "" {
		asked["reason"] = reason
	}
	if _, err := call.Append(ctx, session.Draft{Type: "approval/asked", Data: asked}); err != nil {
		r.warn("godbot: recording the approval request of %s failed: %s", call.Name, err)
	}
	decided := func(outcome string) string {
		// A cancelled turn still records the decision (dsh index.ts:319-325).
		if _, err := call.Append(context.WithoutCancel(ctx), session.Draft{Type: "approval/decided", Data: map[string]any{"id": id, "outcome": outcome}}); err != nil {
			r.warn("godbot: recording the approval decision of %s failed: %s", call.Name, err)
		}
		return outcome
	}
	if ctx.Err() != nil {
		return decided(Cancelled)
	}
	owner := teamView{r}.Owner(call.SessionID)
	if r.approvalPolicy(teamView{r}.PermissionPreset(call.SessionID)) == "never" {
		return decided(Rejected)
	}
	if owner.BotID == "" || (owner.Kind != turns.PrivateChat && owner.Kind != turns.GroupMember) {
		return decided(Unavailable)
	}
	entry := &approvalEntry{id: id, sessionID: call.SessionID, botID: owner.BotID, roomID: owner.RoomID, tool: call.Name,
		reason: clip(reason, 500), detail: callDetail(call.Arguments), at: r.now(), answer: make(chan string, 1)}
	r.approvals.add(entry)
	r.engine.NoteApproval(call.SessionID, &turns.Approval{Tool: call.Name, Reason: clip(reason, 200)})
	r.liveChanged()
	var outcome string
	select {
	case outcome = <-entry.answer:
	case <-ctx.Done():
		outcome = Cancelled
	}
	r.approvals.settle(id)
	r.engine.NoteApproval(call.SessionID, nil)
	r.liveChanged()
	return decided(outcome)
}

// NeedsApproval wraps a tool so every call asks the user first, the way a dsh
// tools/pre-execute hook that decides "ask" does. reason gives the card's text
// for a call ("" for none). P2.5's tool pipeline decides per call; this is the
// host's seam for it.
func (r *Runtime) NeedsApproval(tool agent.Tool, reason func(agent.ToolCall) string) agent.Tool {
	return gatedTool{tool: tool, r: r, reason: reason}
}

type gatedTool struct {
	tool   agent.Tool
	r      *Runtime
	reason func(agent.ToolCall) string
}

func (g gatedTool) Definition() llm.ToolSchema { return g.tool.Definition() }

// Parallel keeps the wrapped tool's answer; a call waiting for the user does not
// hold up the calls beside it.
func (g gatedTool) Parallel(call agent.ToolCall) bool {
	if p, ok := g.tool.(agent.ParallelTool); ok {
		return p.Parallel(call)
	}
	return false
}

// Approval error codes (dsh-tools shared.ts).
const (
	approvalErrorName   = "ApprovalError"
	codeApprovalReject  = "APPROVAL_REJECTED"
	codeApprovalCancel  = "APPROVAL_CANCELLED"
	codeApprovalMissing = "APPROVAL_UNAVAILABLE"
)

func denial(message, code, name string) agent.ToolResult {
	return agent.ToolResult{Content: []llm.Block{llm.Text("Error: " + message)}, IsError: true,
		Error: &agent.ToolError{Name: name, Code: code, Message: message}}
}

func (g gatedTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	reason := ""
	if g.reason != nil {
		reason = g.reason(call)
	}
	switch outcome := g.r.Ask(ctx, call, reason); outcome {
	case AllowedOnce:
		return g.tool.Execute(ctx, call)
	case Rejected:
		return denial(`the user rejected tool "`+call.Name+`"`, codeApprovalReject, approvalErrorName), nil
	case Cancelled:
		if ctx.Err() != nil {
			// The caller was cancelled while it waited: the call never started
			// (dsh pipeline.ts:208-210).
			return denial("tool call aborted before dispatch", agent.CodeToolAbortedBeforeCall, "AbortError"), nil
		}
		return denial(`approval for tool "`+call.Name+`" was cancelled`, codeApprovalCancel, approvalErrorName), nil
	default:
		return denial(`tool "`+call.Name+`" requires approval, but no approval channel is available`, codeApprovalMissing, approvalErrorName), nil
	}
}

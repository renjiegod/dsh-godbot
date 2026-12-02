// Approval request, outcomes and audit events adapted from
// @deepseek-ai/dsh-user-approval and the approval denials of @deepseek-ai/dsh-tools
// 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"errors"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
)

// Approval outcomes (dsh-user-approval types.ts).
const (
	AllowedOnce = "allowed-once"
	Rejected    = "rejected"
	Cancelled   = "cancelled"
	Unavailable = "unavailable"
)

// Ask is the approval request of a tool call (dsh ApprovalService.request with
// Godbot's card in front of it, tools.Approvals): the session's policy never →
// rejected without a card; otherwise a card waits in work.approvals until the
// team channel answers it or the turn stops (cancelled). Each request appends one
// approval/asked and one approval/decided in the calling step.
func (r *Runtime) Ask(ctx context.Context, call agent.ToolCall, reason string) string {
	outcome, err := r.toolApprovals.Request(ctx, tools.ApprovalRequest{SessionID: call.SessionID, ToolName: call.Name, CallID: call.CallID,
		Reason: reason, Args: call.Arguments, Append: call.Append})
	if err != nil {
		r.warn("godbot: the approval request of %s failed: %s", call.Name, err)
		return Unavailable
	}
	return string(outcome)
}

// answerApproval is answerApproval: the first answer wins, a later one is stale.
func (r *Runtime) answerApproval(ctx context.Context, caller team.Caller, id, choice string) team.Reply {
	if err := r.toolApprovals.AnswerIf(id, choice, func(card tools.Card) bool {
		return card.Tool != nativeWindowToolName || nativeWindowOwner(ctx, caller)
	}); err != nil {
		var te *tools.Error
		if errors.As(err, &te) {
			return team.Failure(te.Code, te.Message)
		}
		return team.Failure("bot/internal", err.Error())
	}
	return team.Success(true)
}

// approvalsView is work.approvals: the open cards, oldest first.
func (r *Runtime) approvalsView() []any {
	out := []any{}
	for _, card := range r.toolApprovals.View() {
		row := object{"id": card.ID, "sessionId": card.SessionID, "botId": card.BotID, "tool": card.Tool, "reason": card.Reason,
			"detail": cardDetail(card.Detail), "at": card.At, "answerable": card.Answerable}
		if card.RoomID != "" {
			row["roomId"] = card.RoomID
		}
		out = append(out, row)
	}
	return out
}

func cardDetail(d tools.Detail) object {
	out := object{}
	if d.Text != "" {
		out["text"] = d.Text
	}
	if d.Code != "" {
		out["code"] = d.Code
	}
	return out
}

// approvalsBySession lists the sessions waiting for an answer.
func (r *Runtime) approvalsBySession() map[string]bool {
	out := map[string]bool{}
	for _, card := range r.toolApprovals.View() {
		out[card.SessionID] = true
	}
	return out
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

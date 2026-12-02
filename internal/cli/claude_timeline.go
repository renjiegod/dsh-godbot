// Ported from src/host/claude-bot-timeline.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const lateClaudeCallLimit = 256

var diagnosticToken = regexp.MustCompile(`^[\w.:-]{1,128}$`)

type claudeToolCall struct {
	id, name, turn, status string
	start                  time.Time
	timeout                *int64
	exit                   *int
	closed                 bool
}

type claudeRound struct {
	message string
	calls   []*claudeToolCall
}

func (s *claudeSession) assistantRound(line *claudeLine) *claudeRound {
	if !s.toolOutcomes {
		return nil
	}
	turn := s.turns.owner()
	if turn == "" || line.ParentToolUseID != nil {
		return nil
	}
	msg := line.Message
	speaks := msg.StopReason == "end_turn" || slices.ContainsFunc(msg.Content, func(block map[string]json.RawMessage) bool {
		kind := decode[string](block["type"])
		return kind == "tool_use" || (kind == "text" && strings.TrimSpace(decode[string](block["text"])) != "")
	})
	if !speaks {
		return nil
	}
	round := s.rounds[turn]
	if round == nil || round.message != msg.ID {
		round = &claudeRound{message: msg.ID}
		s.rounds[turn] = round
	}
	return round
}

func (s *claudeSession) noteToolCall(round *claudeRound, id, name string, input json.RawMessage) {
	if round == nil || id == "" || s.toolCalls[id] != nil || strings.HasPrefix(name, "mcp__godbot__") {
		return
	}
	call := &claudeToolCall{id: id, name: name, turn: s.turns.owner(), start: time.Now()}
	call.timeout = decode[*int64](decode[map[string]json.RawMessage](input)["timeout"])
	s.toolCalls[id] = call
	round.calls = append(round.calls, call)
}

func (s *claudeSession) toolReceipt(block, details map[string]json.RawMessage) {
	id := decode[string](block["tool_use_id"])
	call := s.toolCalls[id]
	name := s.tasks.calls[id].name
	if call != nil {
		name = call.name
	}
	status, output, exitCode := claudeToolResult(block, details, name)
	text := firstNonEmpty(decode[string](block["content"]), string(block["content"]))
	tool := &ToolEvent{ID: id, Name: "result", Title: text, Status: status, Output: output, ExitCode: exitCode}
	event := rawEvent{Event: Event{Type: EventTool, Tool: tool}}
	if call != nil {
		call.status, call.exit = status, exitCode
		event.turn, tool.Late = call.turn, call.closed
		duration := time.Since(call.start).Milliseconds()
		if native := decode[*int64](details["durationMs"]); native != nil && *native >= 0 {
			duration = *native
		}
		tool.DurationMs = &duration
		if status != "completed" || call.closed {
			fields := call.fields()
			fields["nativeEvent"], fields["outcome"], fields["late"] = "tool-result", status, call.closed
			fields["elapsedMs"] = duration
			if timeout := decode[*bool](details["timedOut"]); timeout != nil {
				fields["timedOut"] = *timeout
			}
			putDiagnosticToken(fields, "signal", decode[string](details["signal"]))
			s.note("Claude Code returned a tool result", fields)
		}
		if call.closed {
			delete(s.toolCalls, id)
			s.closedCalls = slices.DeleteFunc(s.closedCalls, func(closed string) bool { return closed == id })
		}
	}
	s.emit(event)
}

func putDiagnosticToken(fields map[string]any, name, value string) {
	if diagnosticToken.MatchString(value) {
		fields[name] = value
	}
}

func (call *claudeToolCall) fields() map[string]any {
	fields := map[string]any{}
	putDiagnosticToken(fields, "nativeTurnId", call.turn)
	putDiagnosticToken(fields, "toolId", call.id)
	putDiagnosticToken(fields, "toolName", call.name)
	if call.timeout != nil {
		fields["requestedTimeoutMs"] = *call.timeout
	}
	if call.exit != nil {
		fields["exitCode"] = *call.exit
	}
	return fields
}

// toolTurnResult classifies the final assistant round. A later assistant text
// message means the CLI handled the earlier receipt and completed its reply.
func (s *claudeSession) toolTurnResult(turn string, finished []string, line *claudeLine) string {
	if !s.toolOutcomes {
		return ""
	}
	clean := slices.Contains(finished, turn)
	stop := decode[string](line.StopReason)
	var pending, failed, last *claudeToolCall
	unresolved := 0
	if round := s.rounds[turn]; round != nil {
		for _, call := range round.calls {
			last = call
			switch call.status {
			case "":
				unresolved++
				if pending == nil {
					pending = call
				}
			case "failed", "interrupted":
				failed = call
			}
		}
	}
	var call *claudeToolCall
	var cause, detail string
	switch {
	case pending != nil:
		call, cause = pending, "tool-result-missing"
		detail = "Claude Code ended the turn before a tool returned its result."
	case failed != nil:
		call, cause = failed, "tool-failed-without-reply"
		detail = "Claude Code ended the turn after a tool failed."
		if failed.exit != nil {
			detail = fmt.Sprintf("Claude Code ended the turn after a tool failed with exit code %d.", *failed.exit)
		}
	case stop == "tool_use" && last != nil:
		call, cause = last, "tool-use-without-reply"
		detail = "Claude Code ended the turn after a tool call without continuing the reply."
	}
	fields := map[string]any{}
	if call != nil {
		fields = call.fields()
		fields["cause"], fields["elapsedMs"] = cause, time.Since(call.start).Milliseconds()
	}
	putDiagnosticToken(fields, "nativeTurnId", turn)
	putDiagnosticToken(fields, "nativeSubtype", line.Subtype)
	putDiagnosticToken(fields, "nativeStopReason", stop)
	fields["nativeEvent"], fields["nativeError"], fields["pendingTools"] = "result", line.IsError, unresolved
	fields["disposition"] = "awaiting-steer"
	if clean {
		fields["disposition"] = "settled"
	}
	s.note("Claude Code returned a turn result", fields)
	for _, id := range finished {
		delete(s.rounds, id)
	}
	for id, saved := range s.toolCalls {
		if saved.closed || !slices.Contains(finished, saved.turn) {
			continue
		}
		if saved.status != "" {
			delete(s.toolCalls, id)
			continue
		}
		saved.closed = true
		s.closedCalls = append(s.closedCalls, id)
	}
	for len(s.closedCalls) > lateClaudeCallLimit {
		delete(s.toolCalls, s.closedCalls[0])
		s.closedCalls = s.closedCalls[1:]
	}
	if clean {
		return detail
	}
	return ""
}

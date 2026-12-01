package turns

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
)

// Outcome is a turn's normalized result (turns.md §2.3, shared/turn-outcome.js
// turnOutcome).
type Outcome struct {
	Status string // completed, stopped, interrupted, failed
	Cause  string
	Code   string
}

// Error codes turnOutcome and restartInterrupted read.
const (
	codeRuntimeInterrupted = "INTERRUPTED"
	codeNativeInterrupted  = "LOCAL_AGENT_INTERRUPTED"
	codeNativeExit         = "LOCAL_AGENT_EXIT"
)

// nativeCloseText is the message of a native session Godbot closed mid-turn
// (legacyNativeClose).
const nativeCloseText = "Godbot closed the native agent session before the turn finished."

// OutcomeOf normalizes a turn ending (SEM-TURN-015); ok is false for a reason kind
// turnOutcome has no verdict for (blocked, forked).
func OutcomeOf(reason EndReason) (Outcome, bool) {
	switch reason.Kind {
	case EndAborted:
		cause := ""
		if reason.Reason != nil {
			cause = string(reason.Reason.Kind)
			if reason.Reason.Kind == CauseHook {
				cause = reason.Reason.Reason
			}
		}
		switch cause {
		case string(CauseUser), ReasonStopped, legacyStopped:
			return Outcome{Status: "stopped", Cause: cause}, true
		case ReasonSteer, legacySteer:
			return Outcome{Status: "interrupted", Cause: "steered"}, true
		}
		return Outcome{Status: "interrupted", Cause: cause}, true
	case EndInterrupted:
		return Outcome{Status: "interrupted", Cause: "host-interrupted"}, true
	case EndMaxTokens:
		return Outcome{Status: "interrupted", Cause: "output-limit"}, true
	case EndError, endFailed:
		code := ""
		if reason.Error != nil {
			code = reason.Error.Code
		}
		switch code {
		case codeRuntimeInterrupted:
			return Outcome{Status: "interrupted", Cause: "host-interrupted", Code: code}, true
		case codeNativeInterrupted, codeNativeExit:
			return Outcome{Status: "interrupted", Cause: "agent-interrupted", Code: code}, true
		}
		return Outcome{Status: "failed", Code: code}, true
	case EndCompleted:
		return Outcome{Status: "completed"}, true
	}
	return Outcome{}, false
}

// RestartInterrupted reports whether a turn was cut by a restart and belongs to
// recovery (SEM-TURN-016): interrupted, aborted as disposed, or failed INTERRUPTED.
func RestartInterrupted(reason EndReason) bool {
	switch reason.Kind {
	case EndInterrupted:
		return true
	case EndAborted:
		return reason.Reason != nil && reason.Reason.Kind == CauseDisposed
	case EndError:
		return reason.Error != nil && reason.Error.Code == codeRuntimeInterrupted
	}
	return false
}

// LegacyNativeClose reports a native turn an older Godbot closed itself with a
// fixed message (shared/turn-outcome.js legacyNativeClose).
func LegacyNativeClose(reason EndReason) bool {
	return reason.Kind == EndError && reason.Error != nil &&
		reason.Error.Code == codeNativeInterrupted && reason.Error.Message == nativeCloseText
}

// CanBeUpdateRestart is restartInterrupted or legacyNativeClose.
func CanBeUpdateRestart(reason EndReason) bool {
	return RestartInterrupted(reason) || LegacyNativeClose(reason)
}

// Failure is a failed turn's error kept to what can be shown and logged
// (core/turns.js turnFailure).
type Failure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Status    int    `json:"status,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

var requestIDText = regexp.MustCompile(`(?i)(?:request[-_ ]?id|x-request-id)["'\s:=]+([A-Za-z0-9._:-]{6,})`)
var requestIDTail = regexp.MustCompile(`[.,;:)+]+$`)

func requestIDOf(message string) string {
	found := requestIDText.FindStringSubmatch(message)
	if found == nil {
		return ""
	}
	return requestIDTail.ReplaceAllString(found[1], "")
}

// TurnFailure normalizes a failure (SEM-ROUTE-013): the code defaults to UNKNOWN;
// an AUTH 403 whose body is a content audit becomes CONTENT_POLICY; an AUTH
// message is dropped, since providers may echo part of the key; the message is
// cleaned and cut to 500 characters; the request id is read from the message when
// the failure has none.
func TurnFailure(failure llm.Failure, clean func(string) string) Failure {
	code, _ := normalize(failure)
	raw := strings.TrimSpace(failure.Message)
	message := ""
	if code != "AUTH" && raw != "" {
		message = raw
		if clean != nil {
			message = clean(message)
		}
		if runes := []rune(message); len(runes) > messageLimit {
			message = string(runes[:messageLimit])
		}
	}
	requestID := failure.RequestID
	if requestID == "" {
		requestID = requestIDOf(raw)
	}
	return Failure{Code: code, Message: message, Status: failure.Status, RequestID: requestID}
}

func (e *Engine) turnFailure(failure llm.Failure) Failure { return TurnFailure(failure, e.clean) }

// failureLine is how a failure reads in a notice: CODE STATUS: message.
func failureLine(f Failure) string {
	line := f.Code
	if f.Status != 0 {
		line += fmt.Sprintf(" %d", f.Status)
	}
	if f.Message != "" {
		message := f.Message
		if runes := []rune(message); len(runes) > 200 {
			message = string(runes[:200])
		}
		line += ": " + message
	}
	return line
}

// failureOf turns a step's error into the failure turn/end records: an
// *llm.Failure as it is, anything else as UNKNOWN with its text.
func failureOf(err error) *llm.Failure {
	var failure *llm.Failure
	if asFailure(err, &failure) {
		copied := *failure
		return &copied
	}
	return &llm.Failure{Message: err.Error(), Code: "UNKNOWN"}
}

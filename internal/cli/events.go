// Event normalization and failure classification ported from
// src/drivers/external/{index,agent-errors,tool-results}.js and
// src/host/team-runtime/core/local-agents/adapter.js (toLlmError). See
// THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// EventType tags an Event.
type EventType string

const (
	// EventSession: the CLI named its native session (NativeID), on open or when a
	// lazily initialized CLI reports it.
	EventSession EventType = "session"
	// EventAccepted: the CLI took the turn's input (Codex names its turn, Claude
	// Code replays a written message, an ACP agent ended a steering prompt).
	EventAccepted EventType = "accepted"
	// EventStarted: the turn's first output.
	EventStarted EventType = "started"
	// EventText and EventThought carry assistant text and reasoning, as deltas.
	EventText    EventType = "text"
	EventThought EventType = "thought"
	// EventTool: a tool call the CLI runs by itself started, changed or finished.
	EventTool EventType = "tool"
	// EventRequest: the CLI asks for permission or asks the user a question.
	EventRequest EventType = "request"
	// EventUsage: tokens one model request used.
	EventUsage EventType = "usage"
	// EventContext: how full the CLI's own context is.
	EventContext EventType = "context"
	// EventCompaction: the CLI condenses its own context (Compaction: started,
	// completed or failed).
	EventCompaction EventType = "compaction"
	// EventTasks: the background tasks the CLI process runs changed.
	EventTasks EventType = "tasks"
	// EventBackground: output of a turn the CLI ran by itself (a background task
	// ended, a Monitor fired). It answers no prompt; Background says what it is.
	EventBackground EventType = "background"
	// EventDone ends a turn: End is its turns.EndReason.
	EventDone EventType = "done"
	// EventDeliveryError: steering input could not be delivered.
	EventDeliveryError EventType = "delivery-error"
	// EventRetry reports a recoverable failure the CLI is retrying itself.
	EventRetry EventType = "retry"
	// EventDisconnected: the CLI went away while no turn ran.
	EventDisconnected EventType = "disconnected"
)

// Event is one normalized event of a CLI conversation. TurnID is the caller's turn
// id for events that belong to a turn.
type Event struct {
	Type         EventType `json:"type"`
	TurnID       string    `json:"turnId,omitempty"`
	NativeTurnID string    `json:"nativeTurnId,omitempty"`
	NativeID     string    `json:"nativeId,omitempty"`
	Text         string    `json:"text,omitempty"`
	// TextKey names the CLI's message a text belongs to (a Codex agentMessage
	// item): a new key starts a text block of its own.
	TextKey    string            `json:"textKey,omitempty"`
	Tool       *ToolEvent        `json:"tool,omitempty"`
	Request    *Request          `json:"request,omitempty"`
	Usage      *llm.Usage        `json:"usage,omitempty"`
	UsageID    string            `json:"usageId,omitempty"`
	Context    *ContextUsage     `json:"context,omitempty"`
	Compaction string            `json:"compaction,omitempty"`
	Background *BackgroundOutput `json:"background,omitempty"`
	Status     string            `json:"status,omitempty"` // done: completed, interrupted or failed
	End        *turns.EndReason  `json:"end,omitempty"`    // done
	Failure    *llm.Failure      `json:"failure,omitempty"`
	CommandID  string            `json:"commandId,omitempty"`
	Detail     string            `json:"detail,omitempty"`
	Tasks      []BackgroundTask  `json:"tasks,omitempty"`
	Meta       map[string]any    `json:"meta,omitempty"`
}

// ToolEvent is a CLI's own tool call. Input and Output are the CLI's JSON values.
type ToolEvent struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Title     string          `json:"title,omitempty"`
	Status    string          `json:"status"` // running, completed, failed, interrupted, pending, updated
	Input     json.RawMessage `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	ExitCode  *int            `json:"exitCode,omitempty"`
	Late      bool            `json:"late,omitempty"` // receipt after its native turn ended
	Locations json.RawMessage `json:"locations,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	Agent     *ToolAgent      `json:"agent,omitempty"`
	// Kind is the activity kind a CLI reports for the call (read, search, edit, …),
	// Target what it works on, Cwd where a command ran, DurationMs how long it took.
	Kind       string `json:"activityKind,omitempty"`
	Target     string `json:"target,omitempty"`
	Cwd        string `json:"cwd,omitempty"`
	DurationMs *int64 `json:"durationMs,omitempty"`
	// OutputDelta is more output of a running call (Codex outputDelta).
	OutputDelta string `json:"outputDelta,omitempty"`
}

// ToolAgent is the operation and participants an external agent CLI reports.
type ToolAgent struct {
	Action          string            `json:"action"`
	Model           string            `json:"model,omitempty"`
	ReasoningEffort string            `json:"reasoningEffort,omitempty"`
	Prompt          string            `json:"prompt,omitempty"`
	Agents          []ToolParticipant `json:"agents,omitempty"`
	Truncated       bool              `json:"truncated,omitempty"`
}

type ToolParticipant struct {
	ThreadID string `json:"threadId"`
	Path     string `json:"path,omitempty"`
	Status   string `json:"status,omitempty"`
	Message  string `json:"message,omitempty"`
}

// RequestKind says what a Request asks.
type RequestKind string

const (
	RequestPermission RequestKind = "permission"
	RequestQuestion   RequestKind = "question"
)

// Option is one answer the CLI offers to a permission request. Kind is ACP's
// option kind: allow_once, allow_always, reject_once or reject_always.
type Option struct {
	ID   string `json:"optionId"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind"`
}

// Question is one question of a question request.
type Question struct {
	ID       string          `json:"id"`
	Question string          `json:"question"`
	Raw      json.RawMessage `json:"raw,omitempty"`
}

// Request is a CLI's permission request or question, in its native protocol's
// terms: an approval card for the user unless the preset answers it.
type Request struct {
	ID        string      `json:"id"`
	Kind      RequestKind `json:"kind"`
	Action    string      `json:"action,omitempty"`
	Detail    string      `json:"detail,omitempty"`
	Options   []Option    `json:"options,omitempty"`
	Questions []Question  `json:"questions,omitempty"`
	// Changes: the action may change files or run something.
	Changes bool `json:"changes,omitempty"`
	// Own: a call to Godbot's own team tool server.
	Own bool `json:"own,omitempty"`
}

// ContextUsage is how much of its window the CLI's context holds.
type ContextUsage struct {
	Used int `json:"used,omitempty"`
	Size int `json:"size,omitempty"`
}

// BackgroundOutput is what a turn the CLI ran by itself produced: Of is text,
// thought, tool or result (its end, with its usage).
type BackgroundOutput struct {
	Of    string     `json:"of"`
	Text  string     `json:"text,omitempty"`
	Tool  *ToolEvent `json:"tool,omitempty"`
	Usage *llm.Usage `json:"usage,omitempty"`
}

// Input is one block of a prompt. Image data is base64 without a data: prefix.
type Input struct {
	Type      string `json:"type"` // text or image
	Text      string `json:"text,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	Data      string `json:"data,omitempty"`
}

// TextInput is a text block.
func TextInput(text string) Input { return Input{Type: "text", Text: text} }

// Answer answers a Request: Decision picks a permission option (an option id, or
// "allow" / "deny" for the one-time option of that kind); Answers answers each
// question by id.
type Answer struct {
	Decision string
	Answers  map[string][]string
	// Cancel withdraws the request (the CLI hears "cancelled" or a refusal).
	Cancel bool
}

// Failure codes the drivers raise, in addition to llm's. The turn engine's
// failover reads them (turns.FailoverTrigger).
const (
	CodeMissing     = "LOCAL_AGENT_MISSING"
	CodeExit        = "LOCAL_AGENT_EXIT"
	CodeSignIn      = "LOCAL_AGENT_SIGNIN"
	CodeQuota       = "LOCAL_AGENT_QUOTA"
	CodeError       = "LOCAL_AGENT_ERROR"
	CodeModel       = "LOCAL_AGENT_MODEL"
	CodeInterrupted = "LOCAL_AGENT_INTERRUPTED"
	CodeBusy        = "LOCAL_AGENT_BUSY"
	// CodeRuntimeInterrupted: the host closed the session to restart; recovery
	// takes the turn over (turns.md §2.3 restartInterrupted).
	CodeRuntimeInterrupted = "INTERRUPTED"
)

// Fixed texts of the ends a driver reports.
const (
	TextNativeInterrupted = "The native agent stopped before finishing this turn."
	TextSessionClosed     = "Godbot closed the native agent session before the turn finished."
	TextPermissionsNarrow = "会话权限已收紧，请在新的权限下重新运行。"
)

var (
	// SignInText is what agent CLIs say when their sign-in is missing, expired or
	// revoked (src/drivers/external/agent-errors.js SIGN_IN_TEXT).
	SignInText = regexp.MustCompile(`(?i)not (?:signed|logged) in|login required|sign.?in required|failed to authenticate|authentication[_ ]?(?:failed|required|error)|unauthenticated|unauthorized|\b401\b|oauth (?:session|token|access token)[^.\n]{0,40}(?:expired|revoked|invalid)|token[_ ](?:expired|revoked|invalidated)|refresh[_ ]token[_ ](?:reused|expired|invalidated)|invalid_grant|please (?:run \S+ )?(?:log ?in|sign ?in|re-?authenticate)`)
	// QuotaText is what they say when the account is out of quota.
	QuotaText    = regexp.MustCompile(`(?i)quota|rate.?limit|usage limit|credit balance|billing`)
	overflowText = regexp.MustCompile(`(?i)prompt is too long|context.?(window|length).?(exceeded|is full)|context_length_exceeded|exceeds the (model's )?(maximum )?context|too many tokens`)
	exitText     = regexp.MustCompile(`(?i)exited|spawn|ENOENT|not installed`)
)

// codedError carries a failure code a driver already knows.
type codedError struct {
	code string
	msg  string
}

func (e *codedError) Error() string { return e.msg }

func coded(code, msg string) error { return &codedError{code: code, msg: msg} }

// Classify turns a driver error into the failure a turn ends with: missing CLIs,
// exits, sign-in and quota failures and a full context get the codes the repair
// card and failover act on (adapter.js toLlmError).
func Classify(err error, signIn string) *llm.Failure {
	if err == nil {
		return nil
	}
	var failure *llm.Failure
	if errors.As(err, &failure) {
		return failure
	}
	text := err.Error()
	var typed *codedError
	code := ""
	if errors.As(err, &typed) {
		code = typed.code
	}
	switch {
	case code == CodeMissing || code == CodeSignIn || code == CodeQuota || code == CodeModel || code == CodeInterrupted || code == CodeRuntimeInterrupted || code == llm.CodeTimeout || code == CodeBusy:
	case overflowText.MatchString(text):
		code = llm.CodeContextWindowExceeded
	case errors.Is(err, context.DeadlineExceeded):
		code = llm.CodeTimeout
	case SignInText.MatchString(text):
		code = CodeSignIn
	case QuotaText.MatchString(text) || strings.Contains(strings.ToLower(text), "exceeded"):
		code = CodeQuota
	case code == CodeExit || exitText.MatchString(text):
		code = CodeExit
	case code == "":
		code = CodeError
	}
	if code == CodeSignIn && signIn != "" && !strings.Contains(text, "Sign in with:") {
		text += " Sign in with: " + signIn + "."
	}
	return &llm.Failure{Code: code, Message: text}
}

// EndOf maps how a turn ended to the turn engine's reason (turns.md §2.3):
// completed; aborted with the cause the caller interrupted with; an interruption
// nobody asked for, or a closed session, as an error the outcome table reads as
// agent-interrupted; a failure as an error.
func EndOf(status string, cause *turns.Cause, failure *llm.Failure, detail string) turns.EndReason {
	switch status {
	case "completed":
		return turns.EndReason{Kind: turns.EndCompleted}
	case "max-tokens":
		return turns.EndReason{Kind: turns.EndMaxTokens}
	case "interrupted":
		if cause != nil {
			c := *cause
			return turns.EndReason{Kind: turns.EndAborted, Reason: &c}
		}
		if failure != nil {
			return turns.EndReason{Kind: turns.EndError, Error: failure}
		}
		if detail == "" {
			detail = TextNativeInterrupted
		}
		return turns.EndReason{Kind: turns.EndError, Error: &llm.Failure{Code: CodeInterrupted, Message: detail}}
	}
	if failure == nil {
		failure = &llm.Failure{Code: CodeError, Message: "the agent failed"}
	}
	return turns.EndReason{Kind: turns.EndError, Error: failure}
}

// toolStatusWithExitCode: a command that completed with a nonzero exit failed.
func toolStatusWithExitCode(status string, exitCode *int) string {
	if status == "completed" && exitCode != nil && *exitCode != 0 {
		return "failed"
	}
	return status
}

var shellExit = regexp.MustCompile(`^(?:Error: )?Exit code (\d{1,3})(?:\r?\n|$)`)

// claudeToolResult reads a Claude Code tool_result block with the structured
// details the CLI attaches to a single result (tool-results.js).
func claudeToolResult(block map[string]json.RawMessage, details map[string]json.RawMessage, name string) (status string, output json.RawMessage, exitCode *int) {
	isError := decode[bool](block["is_error"])
	content := block["content"]
	var code *int
	for _, key := range []string{"exitCode", "exit_code"} {
		if raw, ok := details[key]; ok {
			var n int
			if json.Unmarshal(raw, &n) == nil {
				code = &n
				break
			}
		}
	}
	if code == nil && (name == "Bash" || name == "PowerShell") && isError {
		if text := decode[string](content); text != "" {
			if m := shellExit.FindStringSubmatch(text); m != nil {
				n, _ := strconv.Atoi(m[1])
				code = &n
			}
		}
	}
	status = "completed"
	if isError {
		status = "failed"
	}
	if decode[bool](details["interrupted"]) || decode[bool](details["timedOut"]) {
		status = "interrupted"
	} else {
		status = toolStatusWithExitCode(status, code)
	}
	feedback := map[string]string{}
	for _, field := range []string{"stdout", "stderr"} {
		var text string
		if raw, ok := details[field]; ok && json.Unmarshal(raw, &text) == nil {
			feedback[field] = text
		}
	}
	if len(feedback) > 0 {
		output, _ = json.Marshal(feedback)
	} else {
		output = content
	}
	return status, output, code
}

// redactor replaces the session's secrets (the team tool token and turn keys) in
// an event before anything stores or shows it: a CLI can echo its MCP
// configuration in tool or error output.
type redactor struct {
	secrets []string
}

var turnKey = regexp.MustCompile(`gbturn_[a-f0-9]{48}`)

func (r redactor) event(e Event) Event {
	raw, err := json.Marshal(e)
	if err != nil {
		return e
	}
	clean := string(raw)
	for _, secret := range r.secrets {
		if secret != "" {
			clean = strings.ReplaceAll(clean, secret, "[redacted]")
		}
	}
	clean = turnKey.ReplaceAllString(clean, "[redacted]")
	if clean == string(raw) {
		return e
	}
	var out Event
	if json.Unmarshal([]byte(clean), &out) != nil {
		return e
	}
	return out
}

func intPtr(n int) *int { return &n }

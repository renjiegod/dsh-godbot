// Event vocabulary, surface rules, crash repair, the v4 line format and the image
// offload projection adapted from @deepseek-ai/dsh-session,
// @deepseek-ai/dsh-session-format-v1-to-v2 and -v3-to-v4, and
// @deepseek-ai/dsh-compaction-image-offload 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

// Package session is Godbot's session event store: the write path that appends
// events, the crash repair that closes an interrupted turn when a session opens,
// and the projections the agent loop (model view) and the Web and phone readers
// (transcript) are built from.
//
// The rules are contracts/semantics/session-log.md (cases SEM-LOG-*). Events keep
// dsh v4's line format, so a session Go writes reads exactly like one P1 imported
// (internal/session/v4log, internal/store session_events): the store appends to
// the same table, continues an imported session at its last seq + 1, and creates
// new sessions marked origin 'go' (store schema 0003).
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Event types Godbot reads or writes (dsh-session types.ts SessionEventMap).
const (
	TypeTurnStart        = "turn/start"
	TypeTurnEnd          = "turn/end"
	TypeStepStart        = "step/start"
	TypeStepEnd          = "step/end"
	TypeUserMessage      = "user/message"
	TypeDeveloperMessage = "developer/message"
	TypeSystemMessage    = "system/message"
	TypeAssistantMessage = "assistant/message"
	TypeAssistantAttempt = "assistant/attempt"
	// TypePrivateAssistantReply is a display-only response to one local observation.
	TypePrivateAssistantReply = "godbot/assistant/private-reply"
	TypeToolCall              = "tool/call"
	TypeToolResult            = "tool/result"
	TypeRequestHeader         = "request/header"
	TypeImageOffload          = "image/offload"
	TypeInboxSpliced          = "agent/inbox/spliced"
	TypeJobRegistered         = "job/registered"
	TypeJobSettled            = "job/settled"
	TypeSessionTitle          = "session/title"
	TypeFilesPresented        = "deliverables/presented"
)

// SurfaceTypes are the event types that produce model-visible messages and must
// carry a surface marker (dsh-session surface.ts SURFACE_EVENT_TYPES).
var SurfaceTypes = map[string]bool{
	TypeSystemMessage: true, TypeDeveloperMessage: true, TypeUserMessage: true,
	TypeAssistantMessage: true, TypeToolResult: true,
}

// KnownTypes is the event vocabulary of dsh 0.2.2-rc.5
// (dsh-session known-event-types.ts). A log holding any other type without the
// ignorable marker cannot be interpreted (SEM-LOG-006). Godbot writes no type of
// its own yet; one it adds must be registered here or written ignorable.
var KnownTypes = map[string]bool{}

// projectionTypes change existing model-visible messages and need an interpreter
// (known-event-types.ts MESSAGE_PROJECTION_EVENT_TYPES); image/offload is the only one.
var projectionTypes = map[string]bool{TypeImageOffload: true}

func init() {
	for _, name := range []string{
		"agent-preset/selected", "agent/inbox/spliced", "approval/asked", "approval/decided", "approval/policy",
		"assistant/attempt", "assistant/message", "command/done", "command/run", "compaction/end", "compaction/prune",
		"compaction/start", "compaction/summary", TypeFilesPresented, "developer/message", "feedback/message-delete",
		"feedback/message-put", "feedback/record", "goal/change", "hook/invoked", "hook/result", "image/offload",
		"job/registered", "job/settled", "llm/retry", "llm/retry-started", "model/selection", "permission/preset",
		"plan/mode", "request/context", "request/header", "sandbox/mode", "schedule/change",
		"session-log-deepseek/delivery-accepted", "session/end-seed", TypeSessionTitle, "session/title-llm-request",
		"step/end", "step/start", "subagent/catalog", "subagent/descriptor", "subagent/model-selection-policy",
		"system/message", "team/member", "team/message/delivered", "team/message/queued", "team/mode", "team/task",
		"todo/write", "tool-workflow/agent-end", "tool-workflow/agent-start", "tool-workflow/run-end",
		"tool-workflow/run-start", "tool/call", "tool/ptc-dispatch", "tool/ptc-dispatch-start", "tool/result",
		"turn/end", "turn/start", "user/message", "web/deepseek-search-llm-request", "working-directory/change",
		"workspace/changes",
	} {
		KnownTypes[name] = true
	}
}

// SurfaceOp places a surface event: appended to the tail, or replacing the surface
// range [StartSeq, EndSeq]. Its JSON is "append" or {"op":"replace",…}.
type SurfaceOp struct {
	Replace  bool
	StartSeq int64
	EndSeq   int64
}

// Append is the marker of an event that joins the surface tail.
var Append = &SurfaceOp{}

// Replace returns the marker of an event that replaces the surface range [start, end].
func Replace(start, end int64) *SurfaceOp {
	return &SurfaceOp{Replace: true, StartSeq: start, EndSeq: end}
}

func (op SurfaceOp) MarshalJSON() ([]byte, error) {
	if !op.Replace {
		return []byte(`"append"`), nil
	}
	return fmt.Appendf(nil, `{"op":"replace","startSeq":%d,"endSeq":%d}`, op.StartSeq, op.EndSeq), nil
}

func (op *SurfaceOp) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text != "append" {
			return fmt.Errorf("invalid surfaceOp %q", text)
		}
		*op = SurfaceOp{}
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("invalid surfaceOp: %w", err)
	}
	var kind string
	start, okStart := count(fields["startSeq"])
	end, okEnd := count(fields["endSeq"])
	if len(fields) != 3 || json.Unmarshal(fields["op"], &kind) != nil || kind != "replace" || !okStart || !okEnd {
		return fmt.Errorf("invalid replace surfaceOp %s", raw)
	}
	*op = SurfaceOp{Replace: true, StartSeq: start, EndSeq: end}
	return nil
}

// Event is one committed event, in dsh v4's line shape. Raw is the line as stored;
// MarshalJSON writes the line format (sourceEventSeqs as dsh's seq ranges).
type Event struct {
	Type            string
	Seq             int64
	Time            int64
	Data            json.RawMessage
	Ignorable       bool
	SourceEventSeqs []int64 // non-nil and empty only in a rejected draft
	SurfaceOp       *SurfaceOp
	Raw             json.RawMessage
}

func (e Event) MarshalJSON() ([]byte, error) { return encodeLine(e) }

func (e *Event) UnmarshalJSON(raw []byte) error {
	event, err := decodeLine(raw)
	if err != nil {
		return err
	}
	*e = event
	return nil
}

// Draft is an event before the store assigns its seq and time. Data is any JSON
// value; a json.RawMessage is stored as given (compacted).
type Draft struct {
	Type            string
	Data            any
	SurfaceOp       *SurfaceOp
	SourceEventSeqs []int64
	Ignorable       bool

	// time, when set, replaces the append time: crash-repair closers reuse the
	// last real event's time, as dsh's do (repair.ts openTurnClosers).
	time int64
}

// Header describes a session (the v4 header line, format.ts HeaderLine).
type Header struct {
	ID              string
	CreatedAt       int64 // epoch milliseconds; zero means now
	Cwd             string
	ParentSession   string
	DelegationDepth int
	Origin          string // "subagent" for a subagent's session
	AgentPreset     string
}

// Store is the session event store. Implementations serialize appends per session.
type Store interface {
	// Create starts a new, empty session.
	Create(ctx context.Context, header Header) error
	// Append validates the drafts (SEM-LOG-002, 003, 006) and commits them as one
	// batch with consecutive seqs (SEM-LOG-001): all of them, or none.
	Append(ctx context.Context, sessionID string, drafts ...Draft) ([]Event, error)
	// Read returns the events with seq >= from, in seq order.
	Read(ctx context.Context, sessionID string, from int64) ([]Event, error)
	// Open readies a session for a new turn: when its last turn has no turn/end it
	// appends the closers Repair computes (SEM-LOG-007) and returns them.
	Open(ctx context.Context, sessionID string) (closers []Event, err error)
}

// TurnState is what the turn engine needs to know about a log's end.
type TurnState struct {
	LastTurn int64 // the last turn number in the log; the next turn is LastTurn+1 (SEM-TURN-018)
	Open     bool  // the last turn has no turn/end
}

var (
	// ErrNotFound reports a session the store does not hold.
	ErrNotFound = errors.New("session not found")
	// ErrExists reports a Create for an ID the store already holds.
	ErrExists = errors.New("session already exists")
	// ErrInvalid marks an event the log rules refuse (SEM-LOG-002, 003); the log
	// is unchanged.
	ErrInvalid = errors.New("invalid session event")
	// ErrUninterpretable marks a log holding an event type this build does not know
	// and that is not marked ignorable (SEM-LOG-006).
	ErrUninterpretable = errors.New("session log cannot be interpreted")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Validate checks a draft against the log it would follow (SEM-LOG-002, 003, 006):
// the draft would get seq last+1. log must be a complete log from seq 0.
func Validate(log []Event, draft Draft) error {
	f, read, err := foldLog(log)
	if err != nil {
		return err
	}
	event, err := draftEvent(draft, f.next(), 0)
	if err != nil {
		return err
	}
	_, err = f.plan(event, read, true)
	return err
}

// State reads the turn state at the end of a log (SEM-TURN-018, dsh-agent
// projection.ts turnBoundary): the turn number of the last turn/start, and whether
// a turn/end followed it. log may be any suffix that starts before the last turn/start.
func State(log []Event) (TurnState, error) {
	var state TurnState
	for _, event := range log {
		switch event.Type {
		case TypeTurnStart:
			turn, err := turnOf(event)
			if err != nil {
				return TurnState{}, err
			}
			state = TurnState{LastTurn: turn, Open: true}
		case TypeTurnEnd:
			state.Open = false
		}
	}
	return state, nil
}

func turnOf(event Event) (int64, error) {
	var data struct {
		Turn json.RawMessage `json:"turn"`
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return 0, fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, event.Type, event.Seq, err)
	}
	turn, ok := count(data.Turn)
	if !ok {
		return 0, fmt.Errorf("%w: %s at seq %d has no turn number", ErrUninterpretable, event.Type, event.Seq)
	}
	return turn, nil
}

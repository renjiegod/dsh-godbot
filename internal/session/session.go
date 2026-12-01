// Event vocabulary and surface rules adapted from @deepseek-ai/dsh-session
// 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

// Package session is Godbot's session event store: the write path that appends
// events, the crash repair that closes an interrupted turn when a session opens,
// and the projections the agent loop (model view) and the Web and phone readers
// (transcript) are built from.
//
// The rules are contracts/semantics/session-log.md (cases SEM-LOG-*). Events keep
// dsh v4's line format, so a session Go writes reads exactly like one P1 imported
// (internal/session/v4log, internal/store session_events).
//
// P2 step 1 implements Store, Repair and the two projections; until then they
// return ErrNotImplemented naming the case that specifies them.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/renjiegod/godbot/internal/llm"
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
	TypeToolCall         = "tool/call"
	TypeToolResult       = "tool/result"
	TypeRequestHeader    = "request/header"
	TypeInboxSpliced     = "agent/inbox/spliced"
	TypeJobRegistered    = "job/registered"
	TypeJobSettled       = "job/settled"
)

// SurfaceTypes are the event types that produce model-visible messages and must
// carry a surface marker (dsh-session surface.ts SURFACE_EVENT_TYPES).
var SurfaceTypes = map[string]bool{
	TypeSystemMessage: true, TypeDeveloperMessage: true, TypeUserMessage: true,
	TypeAssistantMessage: true, TypeToolResult: true,
}

// KnownTypes is the event vocabulary of dsh 0.2.2-rc.5
// (dsh-session known-event-types.ts). A log holding any other type without the
// ignorable marker cannot be interpreted (SEM-LOG-006).
var KnownTypes = map[string]bool{}

func init() {
	for _, name := range []string{
		"agent-preset/selected", "agent/inbox/spliced", "approval/asked", "approval/decided", "approval/policy",
		"assistant/attempt", "assistant/message", "command/done", "command/run", "compaction/end", "compaction/prune",
		"compaction/start", "compaction/summary", "deliverables/presented", "developer/message", "feedback/message-delete",
		"feedback/message-put", "feedback/record", "goal/change", "hook/invoked", "hook/result", "image/offload",
		"job/registered", "job/settled", "llm/retry", "llm/retry-started", "model/selection", "permission/preset",
		"plan/mode", "request/context", "request/header", "sandbox/mode", "schedule/change",
		"session-log-deepseek/delivery-accepted", "session/end-seed", "session/title", "session/title-llm-request",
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

func (op SurfaceOp) MarshalJSON() ([]byte, error) {
	if !op.Replace {
		return []byte(`"append"`), nil
	}
	return json.Marshal(struct {
		Op       string `json:"op"`
		StartSeq int64  `json:"startSeq"`
		EndSeq   int64  `json:"endSeq"`
	}{"replace", op.StartSeq, op.EndSeq})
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
	var replace struct {
		Op       string `json:"op"`
		StartSeq *int64 `json:"startSeq"`
		EndSeq   *int64 `json:"endSeq"`
	}
	if err := json.Unmarshal(raw, &replace); err != nil || len(fields) != 3 || replace.Op != "replace" ||
		replace.StartSeq == nil || replace.EndSeq == nil || *replace.StartSeq < 0 || *replace.EndSeq < 0 {
		return fmt.Errorf("invalid replace surfaceOp %s", raw)
	}
	*op = SurfaceOp{Replace: true, StartSeq: *replace.StartSeq, EndSeq: *replace.EndSeq}
	return nil
}

// Event is one committed event, in dsh v4's line shape.
type Event struct {
	Type            string          `json:"type"`
	Seq             int64           `json:"seq"`
	Time            int64           `json:"time"`
	Data            json.RawMessage `json:"data"`
	Ignorable       bool            `json:"ignorable,omitempty"`
	SourceEventSeqs []int64         `json:"sourceEventSeqs,omitempty"`
	SurfaceOp       *SurfaceOp      `json:"surfaceOp,omitempty"`
}

// Draft is an event before the store assigns its seq and time.
type Draft struct {
	Type            string
	Data            any
	SurfaceOp       *SurfaceOp
	SourceEventSeqs []int64
	Ignorable       bool
}

// Header describes a session (the v4 header line).
type Header struct {
	ID              string `json:"id"`
	CreatedAt       int64  `json:"createdAt"`
	Cwd             string `json:"cwd"`
	ParentSession   string `json:"parentSession,omitempty"`
	DelegationDepth int    `json:"delegationDepth"`
	Origin          string `json:"origin,omitempty"` // "subagent" for a subagent's session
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

// ErrNotImplemented marks the parts P2 step 1 has not written yet.
var ErrNotImplemented = errors.New("not implemented")

type pendingError struct{ what, cases string }

func (e pendingError) Error() string {
	return fmt.Sprintf("session: %s is not implemented yet (P2 step 1, %s in contracts/semantics/test-cases.md)", e.what, e.cases)
}
func (e pendingError) Unwrap() error { return ErrNotImplemented }

// NewStore returns the store over Godbot's main database. Until P2 step 1 every
// method fails with ErrNotImplemented.
func NewStore() Store { return pendingStore{} }

type pendingStore struct{}

func (pendingStore) Create(context.Context, Header) error {
	return pendingError{"Store.Create", "SEM-LOG-001, SEM-LOG-008"}
}
func (pendingStore) Append(context.Context, string, ...Draft) ([]Event, error) {
	return nil, pendingError{"Store.Append", "SEM-LOG-001, 002, 003, 006"}
}
func (pendingStore) Read(context.Context, string, int64) ([]Event, error) {
	return nil, pendingError{"Store.Read", "SEM-LOG-008"}
}
func (pendingStore) Open(context.Context, string) ([]Event, error) {
	return nil, pendingError{"Store.Open", "SEM-LOG-007"}
}

// Validate checks a draft against the log it would follow (SEM-LOG-002, 003, 006).
func Validate(log []Event, draft Draft) error {
	return pendingError{"Validate", "SEM-LOG-002, 003, 006"}
}

// Repair returns the events that close an interrupted last turn: missing tool
// results, step/end and turn/end{interrupted} (SEM-LOG-007). A log whose last turn
// ended needs none.
func Repair(log []Event) ([]Draft, error) {
	return nil, pendingError{"Repair", "SEM-LOG-007"}
}

// State reads the turn state at the end of a log (SEM-TURN-018).
func State(log []Event) (TurnState, error) {
	return TurnState{}, pendingError{"State", "SEM-TURN-018"}
}

// ModelView projects the model-visible messages in surface order, honoring
// replacements (SEM-LOG-004).
func ModelView(log []Event) ([]llm.Message, error) {
	return nil, pendingError{"ModelView", "SEM-LOG-004"}
}

// Transcript returns the events people see: append-origin surface events and the
// turn records around them, never a replacement copy (SEM-LOG-005).
func Transcript(log []Event) ([]Event, error) {
	return nil, pendingError{"Transcript", "SEM-LOG-005"}
}

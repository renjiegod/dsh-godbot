// Package turns is Godbot's turn engine: every Bot conversation's inbox (queue,
// steer, append), turn lifecycle and cancellation, the routing at a turn's end
// (who gets a reply, retries, re-deliveries), failover, request de-duplication and
// restart recovery. Model-routed Bots run their steps through internal/agent and
// CLI Bots through internal/cli; both share these semantics (plan decision 4).
//
// The behaviour is specified in contracts/semantics/turns.md and inbox.md, with
// cases SEM-TURN, SEM-CANCEL, SEM-ROUTE, SEM-FAIL, SEM-RES and others; the cases
// this package owns are listed by internal/semspec. Failover classification
// (FailoverTrigger) is implemented; the engine itself lands in P2 step 2 and fails
// with ErrNotImplemented until then.
package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/renjiegod/godbot/internal/llm"
)

// Mode is how a prompt enters a conversation (turns.md §3.2). There is no
// followup mode: everything that is not a steer is queued.
type Mode string

const (
	ModeQueue Mode = "queue"
	ModeSteer Mode = "steer"
)

// Target is the inbox list a message waits in (turns.md §3.1).
type Target string

const (
	NextTurn Target = "next-turn" // one per turn, never merged
	NextStep Target = "next-step" // all merged into the next step
)

// Message is an inbox entry: the user/message the turn will append once it claims
// it. Source is the dsh message source verbatim ({kind, rpcId, …}); the engine
// decodes the kinds it routes on (turns.md §1.1, §1.2).
type Message struct {
	ID      string
	Content []llm.Block
	Source  json.RawMessage
}

// Inbox is one conversation's two input lists (turns.md §3.1, §13.1).
type Inbox interface {
	// Followup queues for a later turn and wakes the conversation (queue).
	Followup(Message) error
	// Steer joins the running turn's next step, or starts a turn, and wakes (steer).
	Steer(Message) error
	// Inject joins the next step without waking anything (append, SEM-TURN-017).
	Inject(Message) error
	// Remove takes a waiting message out; it reports whether it was there.
	Remove(id string) (bool, error)
	// Pending lists what waits, next-step first.
	Pending() ([]Message, []Target)
}

// CauseKind is why a turn was aborted (dsh-session types.ts).
type CauseKind string

const (
	CauseUser     CauseKind = "user"
	CauseParent   CauseKind = "parent"
	CauseHook     CauseKind = "hook"
	CauseDisposed CauseKind = "disposed"
)

// Hook reasons Godbot aborts with (turns.md §4.4). The ds-bot/* spellings are
// still read from imported logs.
const (
	ReasonStopped = "godbot/stopped"
	ReasonSteer   = "godbot/steer"
)

// Cause is an abort cause.
type Cause struct {
	Kind   CauseKind `json:"kind"`
	Reason string    `json:"reason,omitempty"` // with CauseHook
}

// EndKind is turn/end.reason.kind (turns.md §2.3).
type EndKind string

const (
	EndCompleted   EndKind = "completed"
	EndAborted     EndKind = "aborted"
	EndBlocked     EndKind = "blocked"
	EndError       EndKind = "error"
	EndMaxTokens   EndKind = "max-tokens"
	EndInterrupted EndKind = "interrupted"
	EndForked      EndKind = "forked"
)

// EndReason is a turn's recorded ending.
type EndReason struct {
	Kind   EndKind      `json:"kind"`
	Reason *Cause       `json:"reason,omitempty"` // aborted
	Error  *llm.Failure `json:"error,omitempty"`  // error
}

// PromptRequest is sessionController.prompt (turns.md §3.2). RequestID is the
// idempotency key within the session (SEM-TURN-013).
type PromptRequest struct {
	RequestID      string
	SessionID      string
	Mode           Mode
	Content        []llm.Block
	ClientTimeZone string
}

// QueueAction is updateQueue's action (SEM-TURN-014).
type QueueAction string

const (
	QueueEdit   QueueAction = "edit"
	QueueRemove QueueAction = "remove"
	QueueSteer  QueueAction = "steer"
)

// Delivery is rt.deliver's argument (turns.md §3.4): a relay message to a Bot.
type Delivery struct {
	To         string // recipient Bot
	SessionID  string // target conversation; resolved from ReplyPart or To when empty
	ReplyPart  string
	Role       string // request, reply, stopped, room, report, … (turns.md §1.2)
	ExchangeID string
	Text       string
	Steer      bool
	ResumeOf   string
	Fields     map[string]any // the other relay source fields, omitted when nil
}

// Engine is the turn engine. All methods are safe for concurrent use.
type Engine interface {
	// Prompt accepts user input; a requestId seen before in the session is
	// accepted again without queueing (SEM-TURN-012, 013).
	Prompt(ctx context.Context, req PromptRequest) error
	// UpdateQueue edits, removes or steers a waiting next-turn message (SEM-TURN-014).
	UpdateQueue(ctx context.Context, sessionID, itemID string, action QueueAction, content []llm.Block) error
	// Cancel aborts the running turn; keepInbox leaves waiting input in place
	// without running it (SEM-CANCEL-001).
	Cancel(ctx context.Context, sessionID string, cause Cause, keepInbox bool) error
	// StopChat is the team channel's stop-chat (SEM-CANCEL-002, 003).
	StopChat(ctx context.Context, botID, part string) (bool, error)
	// Deliver records the delivery in inflight, then the ledger, then the inbox,
	// and returns the exchange id (turns.md §3.4).
	Deliver(ctx context.Context, d Delivery) (string, error)
	// Recover resumes what a stopped host left: interrupted turns, queued
	// deliveries and parked input (turns.md §11, §13.4; SEM-RES-*).
	Recover(ctx context.Context) error
}

// ErrNotImplemented marks the parts P2 step 2 has not written yet.
var ErrNotImplemented = errors.New("not implemented")

type pendingError struct{ what, cases string }

func (e pendingError) Error() string {
	return fmt.Sprintf("turns: %s is not implemented yet (P2 step 2, %s in contracts/semantics/test-cases.md)", e.what, e.cases)
}
func (e pendingError) Unwrap() error { return ErrNotImplemented }

// New returns the turn engine. Until P2 step 2 every method fails with
// ErrNotImplemented.
func New() Engine { return pendingEngine{} }

type pendingEngine struct{}

func (pendingEngine) Prompt(context.Context, PromptRequest) error {
	return pendingError{"Engine.Prompt", "SEM-TURN-012, 013"}
}
func (pendingEngine) UpdateQueue(context.Context, string, string, QueueAction, []llm.Block) error {
	return pendingError{"Engine.UpdateQueue", "SEM-TURN-014"}
}
func (pendingEngine) Cancel(context.Context, string, Cause, bool) error {
	return pendingError{"Engine.Cancel", "SEM-CANCEL-001"}
}
func (pendingEngine) StopChat(context.Context, string, string) (bool, error) {
	return false, pendingError{"Engine.StopChat", "SEM-CANCEL-002, 003"}
}
func (pendingEngine) Deliver(context.Context, Delivery) (string, error) {
	return "", pendingError{"Engine.Deliver", "SEM-RES-001"}
}
func (pendingEngine) Recover(context.Context) error {
	return pendingError{"Engine.Recover", "SEM-RES-003, 015"}
}

// Outcome is a turn's normalized result (turns.md §2.3, turnOutcome).
type Outcome struct {
	Status string // completed, stopped, interrupted, failed
	Cause  string
	Code   string
}

// OutcomeOf normalizes a turn ending (SEM-TURN-015). P1's read path has its own
// copy in internal/team; P2 step 2 moves it here and points internal/team at it.
func OutcomeOf(EndReason) (Outcome, error) {
	return Outcome{}, pendingError{"OutcomeOf", "SEM-TURN-015"}
}

// RestartInterrupted reports whether a turn was cut by a restart and belongs to
// recovery (SEM-TURN-016).
func RestartInterrupted(EndReason) (bool, error) {
	return false, pendingError{"RestartInterrupted", "SEM-TURN-016"}
}

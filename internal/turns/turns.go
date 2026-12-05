// Package turns is Godbot's turn engine: every Bot conversation's inbox (queue,
// steer, append), turn lifecycle and cancellation, the routing at a turn's end
// (who gets a reply, retries, re-deliveries), failover, request de-duplication and
// restart recovery. Model-routed Bots run their steps through internal/agent and
// CLI Bots through internal/cli; both plug in behind Executor and share these
// semantics (plan decision 4).
//
// The behaviour is specified in contracts/semantics/turns.md, subagents.md and
// session-log.md, with cases SEM-TURN, SEM-CANCEL, SEM-ROUTE, SEM-FAIL, SEM-RES and
// SEM-SUB; the cases this package owns are listed by internal/semspec. The frozen
// JavaScript reference is src/host/team-runtime/core/turns.js, inbox.js, resume.js,
// failover.js, handoffs.js and steer.js, and dsh-agent-loop's ReactLoopAgent for the
// loop itself.
//
// One Engine drives every session of a host. Its state is guarded by one mutex:
// every event a turn appends goes through the explicit pipeline of turns.md §13.3
// in append order, and what a stage starts on another session (a reply, a
// re-delivery) runs after the whole pipeline saw the event, the way the
// JavaScript host's promises ran after its synchronous listeners.
package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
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

// Message is an inbox entry: the user/message a turn appends once it claims it. Its
// Source is the message source verbatim ({kind, rpcId, …}); the engine decodes the
// kinds it routes on (turns.md §1.1, §1.2).
type Message = llm.Message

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

	legacyStopped = "ds-bot/stopped"
	legacySteer   = "ds-bot/steer"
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
	// endFailed is the reason kind some older native records carry; turnOutcome
	// reads it like error.
	endFailed EndKind = "failed"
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
	Principal      json.RawMessage // optional {userId, …}
}

// QueueAction is updateQueue's action (SEM-TURN-014).
type QueueAction string

const (
	QueueEdit   QueueAction = "edit"
	QueueRemove QueueAction = "remove"
	QueueSteer  QueueAction = "steer"
)

// Error is a rejection in the session controller's terms: a code clients switch
// on (gateway/bad-request, session/steer-unavailable, …), a message and details.
type Error struct {
	Code    string
	Message string
	Details map[string]string
}

func (e *Error) Error() string { return e.Message }

func remoteError(code, message string, details map[string]string) *Error {
	if details == nil {
		details = map[string]string{}
	}
	return &Error{Code: code, Message: message, Details: details}
}

// The session controller's error codes the engine raises.
const (
	CodeBadRequest             = "gateway/bad-request"
	CodeNotFound               = "session/not-found"
	CodeAgentBusy              = "session/agent-busy"
	CodeSteerUnavailable       = "session/steer-unavailable"
	CodeQueueItemNotFound      = "session/queue-item-not-found"
	CodeContinuationUnavailble = "session/continuation-unavailable"
)

// ErrNotImplemented marks the parts that need a later step's pieces.
var ErrNotImplemented = errors.New("not implemented")

// Log is the session event store the engine appends to (internal/session.DB).
type Log interface {
	Append(ctx context.Context, sessionID string, drafts ...session.Draft) ([]session.Event, error)
	Read(ctx context.Context, sessionID string, from int64) ([]session.Event, error)
	// Open readies a session for a new turn, closing a turn a crash left open
	// (SEM-LOG-007).
	Open(ctx context.Context, sessionID string) ([]session.Event, error)
}

var _ Log = (*session.DB)(nil)

// StepEnd is how a step ended when it did not fail.
type StepEnd int

const (
	// StepContinue: the step's tool calls ran; the turn takes another step.
	StepContinue StepEnd = iota
	// StepCompleted: the model answered without tool calls.
	StepCompleted
	// StepMaxTokens: the response hit the output limit; the turn ends max-tokens.
	StepMaxTokens
)

// Executor runs the steps of a turn: the built-in agent loop (internal/agent) for
// model-routed Bots, the CLI drivers (internal/cli) for local agents. The engine
// owns the turn: it appends turn/start, claims the inbox, appends step/start and
// step/end around each Step and turn/end at the end (turns.md §2.2).
type Executor interface {
	// Step runs one step. It appends the step's events through step.Append: the
	// claimed input first (step.AppendInput, on its first attempt only), then the
	// request header, the assistant message and the tool calls and results. A model
	// call goes through step.Stream, which applies the Bot's failover policy.
	// An *llm.Failure error ends the turn with that failure; ctx is cancelled with
	// the turn's abort cause when the turn is stopped.
	Step(ctx context.Context, step *Step) (StepEnd, error)
}

// PreStepper is agent/pre-step: it may turn a step down (the turn ends blocked, no
// step runs) or replace the messages the step enters with.
type PreStepper interface {
	PreStep(ctx context.Context, step *Step) (PreStepDecision, error)
}

// PreStepDecision is a pre-step's answer.
type PreStepDecision struct {
	Reject   bool
	Messages []Message // when not nil, the step enters with these instead
}

// TurnStopper is agent/turn-stopping: called when a turn would end, so a check can
// still add next-step input (compaction's end-of-turn check).
type TurnStopper interface {
	TurnStopping(ctx context.Context, sessionID string, turn int64) error
}

// Models opens model streams (the gateway, internal/llm). Step.Stream calls it
// through the Bot's failover policy.
type Models interface {
	Stream(ctx context.Context, req llm.Request) (llm.Stream, error)
}

// Journal keeps the inflight document (turns.md §11.1, §13.4).
type Journal interface {
	Load(ctx context.Context) (Inflight, error)
	Save(ctx context.Context, doc Inflight) error
}

// Diagnostics is the host's diagnostics log.
type Diagnostics interface {
	Note(Diagnostic)
	// Clean removes saved secret values, credential shapes and the home folder.
	Clean(text string) string
}

// Diagnostic is one diagnostics entry (core/diagnostics.js noteFailure).
type Diagnostic struct {
	Level     string // error (default), warn, info
	Source    string // turn, prompt, delivery
	Text      string
	Code      string
	Status    int
	RequestID string
	Bot       string
	Where     string
	SessionID string
	Turn      int64
	Outcome   string
	Cause     string
	Fields    map[string]any
}

// Notice is an Agent notification that is not a session event: agent/status and
// the inbox's inserted, claimed and discarded (dsh-agent dispatch.ts).
type Notice struct {
	SessionID string
	Kind      string // status, inserted, claimed, discarded
	Status    string // idle or running, with status
	Message   *Message
	Turn      int64 // with claimed
}

// Config wires an Engine.
type Config struct {
	Log      Log
	Journal  Journal
	Team     Team
	Executor Executor
	Models   Models
	Hooks    Hooks       // optional; NopHooks by default
	Diag     Diagnostics // optional
	// Notify receives Agent notifications; it must not call the engine.
	Notify func(Notice)
	// Observe receives every session event after the pipeline (stage 7).
	Observe func(sessionID string, event session.Event)
	Now     func() time.Time
	NewID   func() string
	// AfterFunc schedules timers (recovery, failover deadlines); time.AfterFunc by default.
	AfterFunc func(time.Duration, func()) Timer
	// ResumeDelay and RetryDelay are recovery's start delay and retry interval
	// (RESUME_DELAY_MS 3000, 5000).
	ResumeDelay, RetryDelay time.Duration
	// CloseGrace bounds how long a replaced model stream may take to close before
	// failover gives up on switching (1500 ms).
	CloseGrace time.Duration
	// HistoryTimeout bounds a full history read during recovery (20 s).
	HistoryTimeout time.Duration
	// Home is the user's home folder, which prompt rejection reasons hide.
	Home string
	// Store keeps the engine's durable team fields: the persistent Bot inbox, the
	// request identities and the work tree (durable.go). With a Store the engine
	// runs the Bot inbox itself; without one the inbox hooks answer for it.
	Store Store
	// ResultsDir keeps long work results whole (handoff-results); empty keeps only
	// their start.
	ResultsDir string
	// CheckOnly reports a schedule the team marked check-only
	// (state.scheduleCheckIns), for the origin of its reminders; nil marks none.
	CheckOnly func(scheduleID string) bool

	// CheckSessionAttach may refuse a new attachment before history is opened
	// for execution. The callback runs under the engine lock.
	CheckSessionAttach func(context.Context, string) error
	// QueueInsteadOfSteer reports conversations where new input has to wait for
	// the next turn. PromptMayHaveRun guards automatic recovery across restarts.
	// Both callbacks run under the engine lock.
	QueueInsteadOfSteer func(sessionID string) bool
	PromptMayHaveRun    func(sessionID string, turn int64) bool
	// RetireLegacyFailover stops new legacy switches while settling old deliveries.
	RetireLegacyFailover bool
}

// Timer is a scheduled callback.
type Timer interface{ Stop() bool }

type realTimer struct{ *time.Timer }

// Engine is the turn engine. All methods are safe for concurrent use.
type Engine struct {
	cfg   Config
	hooks Hooks

	mu      sync.Mutex
	changed *sync.Cond

	updateActivityAt time.Time
	updateDraining   bool

	agents map[string]*agent
	live   map[string]*liveEntry
	steer  map[string]*steerTrack
	origin governance
	works  map[string]*Work
	// turnWorks is each session's running or last turn with its tool count
	// (TurnWork), read without mu.
	turnWorks sync.Map

	// The durable P4 state: request identities, abandoned waits, whole results
	// of this run, the Bot inbox and what message_bot kept for a turn's work.
	durable      durableState
	requests     map[string]*RequestRecord
	abandoned    map[string]*AbandonedWork
	whole        map[string]string
	inbox        botInbox
	inboxEnabled bool
	keptUp       map[string]*keptMessage

	resume    resumeState
	failover  failoverState
	subs      subagentState
	continue_ continuationState

	deferred []func()
	depth    int
	closed   bool
}

// New returns an engine over cfg. Start loads the inflight document and schedules
// recovery; call it before the first delivery.
func New(cfg Config) *Engine {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = uuid.NewString
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = func(d time.Duration, f func()) Timer { return realTimer{time.AfterFunc(d, f)} }
	}
	if cfg.ResumeDelay == 0 {
		cfg.ResumeDelay = 3 * time.Second
	}
	if cfg.RetryDelay == 0 {
		cfg.RetryDelay = 5 * time.Second
	}
	if cfg.CloseGrace == 0 {
		cfg.CloseGrace = 1500 * time.Millisecond
	}
	if cfg.HistoryTimeout == 0 {
		cfg.HistoryTimeout = 20 * time.Second
	}
	e := &Engine{
		cfg:              cfg,
		hooks:            cfg.Hooks,
		updateActivityAt: cfg.Now(),
		agents:           map[string]*agent{},
		live:             map[string]*liveEntry{},
		steer:            map[string]*steerTrack{},
		works:            map[string]*Work{},

		requests:     map[string]*RequestRecord{},
		abandoned:    map[string]*AbandonedWork{},
		whole:        map[string]string{},
		keptUp:       map[string]*keptMessage{},
		inboxEnabled: cfg.Store != nil,
	}
	e.durable.init()
	e.inbox.init()
	if e.hooks == nil {
		e.hooks = NopHooks{}
	}
	e.changed = sync.NewCond(&e.mu)
	e.origin.init()
	e.origin.checkOnly = cfg.CheckOnly
	e.resume.init()
	e.failover.init()
	e.subs.init()
	e.continue_.init()
	return e
}

func (e *Engine) now() int64 { return e.cfg.Now().UnixMilli() }

func (e *Engine) warn(format string, args ...any) {
	if e.cfg.Diag != nil {
		e.cfg.Diag.Note(Diagnostic{Level: "warn", Source: "godbot", Text: fmt.Sprintf(format, args...)})
	}
}

func (e *Engine) note(d Diagnostic) {
	if e.cfg.Diag != nil {
		e.cfg.Diag.Note(d)
	}
}

func (e *Engine) clean(text string) string {
	if e.cfg.Diag != nil {
		return e.cfg.Diag.Clean(text)
	}
	if home := e.cfg.Home; len(home) > 1 {
		text = strings.ReplaceAll(text, home, "~")
	}
	return text
}

func (e *Engine) readOnly() bool { return e.cfg.Team != nil && e.cfg.Team.ReadOnly() }

// Close stops the engine as a host shuts down: every running turn is cancelled as
// disposed with its inbox kept, the way dsh disposes its Agents, so recovery picks
// them up at the next start. Recovery work in progress stops; the inflight
// document keeps what it last noted.
func (e *Engine) Close() {
	e.mu.Lock()
	e.closed = true
	e.resume.stopped = true
	e.inbox.stopped = true
	if e.inbox.timer != nil {
		e.inbox.timer.Stop()
	}
	if e.resume.timer != nil {
		e.resume.timer.Stop()
	}
	for _, a := range e.agents {
		if a.running {
			a.abort(Cause{Kind: CauseDisposed})
		}
	}
	for {
		busy := false
		for _, a := range e.agents {
			busy = busy || a.running
		}
		if !busy {
			break
		}
		e.changed.Wait()
	}
	e.mu.Unlock()
}

// WaitIdle waits until a session's Agent is idle with no latched wake (whenIdle).
func (e *Engine) WaitIdle(ctx context.Context, sessionID string) error {
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.changed.Broadcast()
		e.mu.Unlock()
	})
	defer stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		a := e.agents[sessionID]
		if a == nil || !a.running {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		e.changed.Wait()
	}
}

// Loaded reports whether a session's Agent is attached (dsh ctx.agents.get): a
// schedule change notice reaches only those.
func (e *Engine) Loaded(sessionID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.agents[sessionID] != nil
}

// Running reports whether a session's Agent is running a turn.
func (e *Engine) Running(sessionID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.agents[sessionID]
	return a != nil && a.running
}

// ConfigureIdleSession prevents a configuration write from racing a new turn.
func (e *Engine) ConfigureIdleSession(sessionID string, update func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.updateDraining {
		return remoteError(CodeAgentBusy, "Godbot is stopping or updating", nil)
	}
	if a := e.agents[sessionID]; a != nil && a.running || e.resume.pending[sessionID] {
		return remoteError(CodeAgentBusy, "Wait for the conversation to finish before changing Agent routes", nil)
	}
	return update()
}

// ConfigureIdleBot prevents a routing mode change while any owned conversation
// can be using the current mode.
func (e *Engine) ConfigureIdleBot(botID string, update func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.updateDraining {
		return remoteError(CodeAgentBusy, "Godbot is stopping or updating", nil)
	}
	for id, a := range e.agents {
		if a.running && e.owner(id).BotID == botID {
			return remoteError(CodeAgentBusy, "Wait for the Bot's conversations to finish before changing Agent routing", nil)
		}
	}
	for id := range e.resume.pending {
		if e.owner(id).BotID == botID {
			return remoteError(CodeAgentBusy, "Wait for the Bot's conversations to recover before changing Agent routing", nil)
		}
	}
	return update()
}

func (e *Engine) queuesSteering(sessionID string) bool {
	return e.cfg.QueueInsteadOfSteer != nil && e.cfg.QueueInsteadOfSteer(sessionID)
}

func (e *Engine) promptMayHaveRun(sessionID string, turn int64) bool {
	return e.cfg.PromptMayHaveRun != nil && e.cfg.PromptMayHaveRun(sessionID, turn)
}

// Pending lists what waits in a session's inbox: next-step, then next-turn.
func (e *Engine) Pending(ctx context.Context, sessionID string) (nextStep, nextTurn []Message, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pendingLocked(ctx, sessionID)
}

func (e *Engine) pendingLocked(ctx context.Context, sessionID string) (nextStep, nextTurn []Message, err error) {
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	return append([]Message(nil), a.nextStep...), append([]Message(nil), a.nextTurn...), nil
}

// SessionState is a snapshot of a session's inbox and running turn.
type SessionState struct {
	NextStep []Message
	NextTurn []Message
	Turn     TurnView
	Running  bool
}

// SessionState reads the queue and turn under the same lock so claiming an input
// cannot leave the snapshot with a queue from before the turn started.
func (e *Engine) SessionState(ctx context.Context, sessionID string) (SessionState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	nextStep, nextTurn, err := e.pendingLocked(ctx, sessionID)
	if err != nil {
		return SessionState{}, err
	}
	turn, running := e.turnLocked(sessionID)
	return SessionState{NextStep: nextStep, NextTurn: nextTurn, Turn: turn, Running: running}, nil
}

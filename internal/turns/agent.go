package turns

// The loop of one session, after dsh-agent-loop's ReactLoopAgent and ReactLoopInbox
// (0.2.2-rc.5): a durable inbox of two lists kept as agent/inbox/spliced events, a
// driver that runs turns while input waits, and cancellation with a latched wake
// (turns.md §2, §3.1, §4.1, §4.3).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

type agent struct {
	id       string
	nextTurn []Message
	nextStep []Message
	lastTurn int64
	rpcIDs   map[string]bool // prompt request ids the log has seen (SEM-TURN-013)

	// The running phase. turn and step are the current numbers; cause is the first
	// abort cause; wakeRequested is a wake latched behind an aborted turn.
	running       bool
	turn, step    int64
	ctx           context.Context
	cancel        context.CancelCauseFunc
	cause         *Cause
	wakeRequested bool
	// lastEnd is how the session's last turn ended, for the empty continuation.
	lastEnd *EndReason
}

// abortError is the context cause of an aborted turn.
type abortError struct{ cause Cause }

func (a abortError) Error() string { return fmt.Sprintf("turn aborted (%s)", a.cause.Kind) }

func (a *agent) abort(cause Cause) {
	if !a.running || a.cause != nil {
		return
	}
	a.cause = &cause
	a.cancel(abortError{cause})
}

func (a *agent) hasPending() bool { return len(a.nextTurn) > 0 || len(a.nextStep) > 0 }

// background is the context the engine appends with: a turn's own context is
// cancelled when it is stopped, and its closing events must still be written.
var background = context.Background()

// spliceData is agent/inbox/spliced.
type spliceData struct {
	Target       Target    `json:"target"`
	Start        int       `json:"start"`
	RemovedCount int       `json:"removedCount,omitempty"`
	Inserted     []Message `json:"inserted"`
	Outcome      string    `json:"outcome,omitempty"`
}

func normalTarget(target string) Target {
	switch target {
	case "nextTurn":
		return NextTurn
	case "nextStep":
		return NextStep
	}
	return Target(target)
}

// agentLocked attaches a session: the crash repair closes a turn a stopped host
// left open (SEM-LOG-007), then its inbox and last turn are read from the log.
func (e *Engine) agentLocked(ctx context.Context, id string) (*agent, error) {
	if a := e.agents[id]; a != nil {
		return a, nil
	}
	if e.cfg.Log == nil || id == "" {
		return nil, remoteError(CodeNotFound, fmt.Sprintf("session %q not found", id), map[string]string{"sessionId": id})
	}
	if e.cfg.CheckSessionAttach != nil {
		if err := e.cfg.CheckSessionAttach(ctx, id); err != nil {
			return nil, err
		}
	}
	if _, err := e.cfg.Log.Open(ctx, id); err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return nil, remoteError(CodeNotFound, fmt.Sprintf("session %q not found", id), map[string]string{"sessionId": id})
		}
		return nil, err
	}
	a, err := e.loadAgent(ctx, id)
	if err != nil {
		return nil, err
	}
	e.agents[id] = a
	return a, nil
}

// loadAgent reads the durable inbox without opening, repairing or caching it.
func (e *Engine) loadAgent(ctx context.Context, id string) (*agent, error) {
	log, err := e.cfg.Log.Read(ctx, id, 0)
	if err != nil {
		return nil, err
	}
	a := &agent{id: id, rpcIDs: map[string]bool{}}
	for _, event := range log {
		switch event.Type {
		case session.TypeInboxSpliced:
			var data spliceData
			if err := json.Unmarshal(event.Data, &data); err != nil {
				return nil, fmt.Errorf("invalid persisted inbox splice at session seq %d: %w", event.Seq, err)
			}
			list := &a.nextTurn
			if normalTarget(string(data.Target)) == NextStep {
				list = &a.nextStep
			}
			if data.Start < 0 || data.Start+data.RemovedCount > len(*list) {
				return nil, fmt.Errorf("invalid persisted inbox splice at session seq %d", event.Seq)
			}
			*list = slices.Concat((*list)[:data.Start], data.Inserted, (*list)[data.Start+data.RemovedCount:])
			for _, m := range data.Inserted {
				a.noteRPC(m)
			}
		case session.TypeUserMessage:
			a.noteRPC(userMessageOf(event))
		case session.TypeTurnStart:
			if turn, ok := turnNumber(event); ok {
				a.lastTurn = turn
			}
			a.lastEnd = nil
		case session.TypeTurnEnd:
			reason := turnEndOf(event).Reason
			a.lastEnd = &reason
		}
	}
	return a, nil
}

func (a *agent) noteRPC(m Message) {
	if s := sourceOf(m); s.Kind == KindUser && s.RPCID != "" {
		a.rpcIDs[s.RPCID] = true
	}
}

// spliceLocked applies one inbox mutation and records it (ReactLoopInbox.mutate).
// A public removal (discard) marks the event canceled and reports each removed
// message discarded; a claim does not.
func (e *Engine) spliceLocked(a *agent, target Target, start, deleteCount int, inserted []Message, discard bool) ([]Message, error) {
	list := a.nextTurn
	if target == NextStep {
		list = a.nextStep
	}
	start = max(0, min(start, len(list)))
	deleteCount = max(0, min(deleteCount, len(list)-start))
	if deleteCount == 0 && len(inserted) == 0 {
		return nil, nil
	}
	candidate := slices.Concat(list[:start], inserted, list[start+deleteCount:])
	seen := map[string]bool{}
	other := a.nextStep
	if target == NextStep {
		other = a.nextTurn
	}
	for _, m := range slices.Concat(candidate, other) {
		if seen[m.ID] {
			return nil, fmt.Errorf("message %q is already pending", m.ID)
		}
		seen[m.ID] = true
	}
	data := spliceData{Target: target, Start: start, RemovedCount: deleteCount, Inserted: inserted}
	if data.Inserted == nil {
		data.Inserted = []Message{}
	}
	if discard && deleteCount > 0 {
		data.Outcome = "canceled"
	}
	removed := slices.Clone(list[start : start+deleteCount])
	if target == NextStep {
		a.nextStep = candidate
	} else {
		a.nextTurn = candidate
	}
	if _, err := e.appendLocked(background, a.id, session.Draft{Type: session.TypeInboxSpliced, Data: data}); err != nil {
		if target == NextStep {
			a.nextStep = list
		} else {
			a.nextTurn = list
		}
		return nil, err
	}
	if discard {
		for _, m := range removed {
			e.noticeLocked(Notice{SessionID: a.id, Kind: "discarded", Message: &m})
			e.onDiscarded(a.id, m)
		}
	}
	for _, m := range inserted {
		e.noticeLocked(Notice{SessionID: a.id, Kind: "inserted", Message: &m})
		e.onInserted(a.id, m)
	}
	return removed, nil
}

func (e *Engine) noticeLocked(n Notice) {
	if e.cfg.Notify != nil {
		e.cfg.Notify(n)
	}
}

func (e *Engine) appendTo(a *agent, target Target, m Message) error {
	end := len(a.nextTurn)
	if target == NextStep {
		end = len(a.nextStep)
	}
	_, err := e.spliceLocked(a, target, end, 0, []Message{m}, true)
	return err
}

func (e *Engine) prependTo(a *agent, target Target, m Message) error {
	_, err := e.spliceLocked(a, target, 0, 0, []Message{m}, true)
	return err
}

// locate finds a pending message.
func (a *agent) locate(id string) (Target, int) {
	if i := slices.IndexFunc(a.nextTurn, func(m Message) bool { return m.ID == id }); i >= 0 {
		return NextTurn, i
	}
	if i := slices.IndexFunc(a.nextStep, func(m Message) bool { return m.ID == id }); i >= 0 {
		return NextStep, i
	}
	return "", -1
}

// removeLocked takes one pending message out; it reports whether it was there.
func (e *Engine) removeLocked(a *agent, id string) bool {
	target, at := a.locate(id)
	if at < 0 {
		return false
	}
	_, err := e.spliceLocked(a, target, at, 1, nil, true)
	return err == nil
}

func (e *Engine) replaceLocked(a *agent, id string, m Message) (bool, error) {
	target, at := a.locate(id)
	if at < 0 {
		return false, nil
	}
	_, err := e.spliceLocked(a, target, at, 1, []Message{m}, true)
	return err == nil, err
}

// clearLocked cancels all pending input, next-step before next-turn.
func (e *Engine) clearLocked(a *agent) {
	if _, err := e.spliceLocked(a, NextStep, 0, len(a.nextStep), nil, true); err != nil {
		e.warn("godbot: clearing the inbox of %s failed: %s", a.id, err)
	}
	if _, err := e.spliceLocked(a, NextTurn, 0, len(a.nextTurn), nil, true); err != nil {
		e.warn("godbot: clearing the inbox of %s failed: %s", a.id, err)
	}
}

// claimLocked removes the batch one step enters with: all of next-step, then one
// next-turn message when the step opens a turn (ReactLoopInbox.claim).
func (e *Engine) claimLocked(a *agent, target Target, turn int64) ([]Message, error) {
	claimed, err := e.spliceLocked(a, NextStep, 0, len(a.nextStep), nil, false)
	if err != nil {
		return nil, err
	}
	if target == NextTurn {
		next, err := e.spliceLocked(a, NextTurn, 0, 1, nil, false)
		if err != nil {
			return nil, err
		}
		claimed = append(claimed, next...)
	}
	for _, m := range claimed {
		e.noticeLocked(Notice{SessionID: a.id, Kind: "claimed", Message: &m, Turn: turn})
		e.onClaimed(a.id, m, turn)
		e.inboxClaimed(a.id, m, turn)
	}
	return claimed, nil
}

// sendLocked queues a message (ReactLoopAgent.send). A wake that arrives while the
// running turn is being aborted goes to next-turn, and the wake is latched until
// the driver is idle.
func (e *Engine) sendLocked(a *agent, m Message, target Target, wake bool) error {
	if e.updateDraining {
		return remoteError(CodeAgentBusy, "Godbot is restarting after an update", nil)
	}
	afterAbort := wake && a.running && a.cause != nil
	if afterAbort {
		target = NextTurn
	}
	if err := e.appendTo(a, target, m); err != nil {
		return err
	}
	if wake {
		e.wakeLocked(a, afterAbort)
	}
	return nil
}

// followup, steer and inject are dsh's three inbox primitives (turns.md §13.1).
func (e *Engine) followupLocked(a *agent, m Message) error { return e.sendLocked(a, m, NextTurn, true) }
func (e *Engine) steerLocked(a *agent, m Message) error {
	if e.queuesSteering(a.id) {
		return e.followupLocked(a, m)
	}
	return e.sendLocked(a, m, NextStep, true)
}

// cancelLocked is ReactLoopAgent.cancel: without keepInbox the inbox is cleared
// and a latched wake dropped; a running turn is aborted, the first cause winning.
func (e *Engine) cancelLocked(a *agent, cause Cause, keepInbox bool) {
	if !keepInbox {
		e.clearLocked(a)
		if a.running {
			a.wakeRequested = false
		}
	}
	a.abort(cause)
}

// wakeLocked starts a driver, or latches the wake behind an aborted turn. A wake
// sent while idle always opens a turn, even when its message was removed.
func (e *Engine) wakeLocked(a *agent, afterAbort bool) {
	if a.running {
		if (a.cause == nil || a.cause.Kind != CauseDisposed) && afterAbort {
			a.wakeRequested = true
		}
		return
	}
	if e.closed || e.updateDraining {
		return
	}
	a.running = true
	e.updateActivityAt = e.cfg.Now()
	a.turn, a.step = a.lastTurn, 0
	a.ctx, a.cancel = context.WithCancelCause(background)
	a.cause, a.wakeRequested = nil, false
	e.noticeLocked(Notice{SessionID: a.id, Kind: "status", Status: "running"})
	e.changed.Broadcast()
	go e.kick(a)
}

// kick runs turns while input waits, then returns the Agent to idle and replays a
// latched wake.
func (e *Engine) kick(a *agent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for e.runTurnLocked(a) {
		// A continuing driver can yield to other operations between turns.
		e.mu.Unlock()
		e.mu.Lock()
	}
	// Keep the decision to stop and the idle transition under the same lock.
	// Otherwise an arrival between them sees a running driver that is leaving.
	a.cancel(nil)
	a.running = false
	e.updateActivityAt = e.cfg.Now()
	a.lastTurn = a.turn
	e.noticeLocked(Notice{SessionID: a.id, Kind: "status", Status: "idle"})
	if a.wakeRequested && a.hasPending() {
		e.wakeLocked(a, false)
	}
	if !a.running {
		e.inboxIdle(a.id)
	}
	e.changed.Broadcast()
}

// errStopDriver ends the driver without a failure of its own (a reject, a turn
// with nothing to do).
var errStopDriver = errors.New("driver stops")

// runTurnLocked runs one turn (ReactLoopAgent.turn) and reports whether the
// driver goes on with another. It returns with the engine lock held.
func (e *Engine) runTurnLocked(a *agent) bool {
	if a.cause != nil {
		return false
	}
	turn := a.turn + 1
	if _, err := e.appendLocked(background, a.id, draft(session.TypeTurnStart, turnData{Turn: turn})); err != nil {
		e.warn("godbot: opening turn %d of %s failed: %s", turn, a.id, err)
		return false
	}
	a.turn = turn
	var ends *EndReason
	var failed error
	target := NextTurn
	for {
		if a.cause != nil {
			failed = context.Cause(a.ctx)
			break
		}
		number := a.step + 1
		claimed, err := e.claimLocked(a, target, turn)
		if err != nil {
			failed = err
			break
		}
		step := &Step{SessionID: a.id, Turn: turn, Number: number, Messages: claimed, e: e}
		if pre, ok := e.cfg.Executor.(PreStepper); ok {
			e.mu.Unlock()
			decision, err := pre.PreStep(a.ctx, step)
			e.mu.Lock()
			if err == nil && a.cause != nil {
				err = context.Cause(a.ctx)
			}
			if err != nil {
				failed = err
				break
			}
			if decision.Reject {
				ends = &EndReason{Kind: EndBlocked}
				failed = errStopDriver
				break
			}
			if decision.Messages != nil {
				step.Messages = decision.Messages
			}
		}
		if ends != nil && len(step.Messages) == 0 {
			break
		}
		if a.step == 0 && len(step.Messages) == 0 {
			ends = &EndReason{Kind: EndCompleted}
			failed = errStopDriver
			break
		}
		if a.cause != nil {
			failed = context.Cause(a.ctx)
			break
		}
		if _, err := e.appendLocked(background, a.id, draft(session.TypeStepStart, stepData{Turn: turn, Step: number})); err != nil {
			failed = err
			break
		}
		a.step = number
		e.mu.Unlock()
		end, err := e.cfg.Executor.Step(a.ctx, step)
		e.mu.Lock()
		if _, appendErr := e.appendLocked(background, a.id, draft(session.TypeStepEnd, stepData{Turn: turn, Step: number})); appendErr != nil && err == nil {
			err = appendErr
		}
		if err != nil {
			failed = err
			break
		}
		if ends == nil || ends.Kind != EndMaxTokens {
			switch end {
			case StepCompleted:
				ends = &EndReason{Kind: EndCompleted}
			case StepMaxTokens:
				ends = &EndReason{Kind: EndMaxTokens}
			default:
				ends = nil
			}
		}
		if a.cause != nil {
			failed = context.Cause(a.ctx)
			break
		}
		if ends != nil && len(a.nextStep) == 0 {
			if stopper, ok := e.cfg.Executor.(TurnStopper); ok {
				e.mu.Unlock()
				err := stopper.TurnStopping(a.ctx, a.id, turn)
				e.mu.Lock()
				if err == nil && a.cause != nil {
					err = context.Cause(a.ctx)
				}
				if err != nil {
					failed = err
					break
				}
			}
		}
		if ends != nil && len(a.nextStep) == 0 {
			break
		}
		target = NextStep
	}
	if failed != nil && !errors.Is(failed, errStopDriver) {
		if a.cause != nil {
			cause := *a.cause
			ends = &EndReason{Kind: EndAborted, Reason: &cause}
		} else {
			ends = &EndReason{Kind: EndError, Error: failureOf(failed)}
		}
	}
	if ends == nil {
		ends = &EndReason{Kind: EndCompleted}
	}
	if _, err := e.appendLocked(background, a.id, draft(session.TypeTurnEnd, turnEndData{Turn: turn, Reason: *ends})); err != nil {
		e.warn("godbot: closing turn %d of %s failed: %s", turn, a.id, err)
		return false
	}
	if failed != nil || !a.hasPending() {
		return false
	}
	a.cancel(nil)
	a.ctx, a.cancel = context.WithCancelCause(background)
	a.cause, a.wakeRequested, a.step = nil, false, 0
	return true
}

type turnData struct {
	Turn int64 `json:"turn"`
}

type stepData struct {
	Turn int64 `json:"turn"`
	Step int64 `json:"step"`
}

type turnEndData struct {
	Turn   int64     `json:"turn"`
	Reason EndReason `json:"reason"`
}

func draft(kind string, data any) session.Draft { return session.Draft{Type: kind, Data: data} }

func turnNumber(event session.Event) (int64, bool) {
	var data struct {
		Turn *int64 `json:"turn"`
	}
	if json.Unmarshal(event.Data, &data) != nil || data.Turn == nil {
		return 0, false
	}
	return *data.Turn, true
}

func turnEndOf(event session.Event) turnEndData {
	var data turnEndData
	_ = json.Unmarshal(event.Data, &data)
	return data
}

func userMessageOf(event session.Event) Message {
	var m Message
	_ = json.Unmarshal(event.Data, &m)
	return m
}

// Step is one step of a turn, handed to the Executor.
type Step struct {
	SessionID string
	Turn      int64
	Number    int64
	// Messages are the input claimed for this step, next-step input first.
	Messages []Message

	e       *Engine
	input   bool
	history session.Projection
}

// History refreshes the projection used by the serial PreStep and Step hooks.
// Read the committed tail even after our own appends: other writers can add
// events between the input, request header and model call.
func (s *Step) History(ctx context.Context, read func(context.Context, string, int64) ([]session.Event, error)) (*session.Projection, error) {
	tail, err := read(ctx, s.SessionID, int64(len(s.history.Events())))
	if err != nil {
		return nil, err
	}
	if err := s.history.Extend(tail); err != nil {
		return nil, err
	}
	return &s.history, nil
}

// Append appends events to the step's session through the engine's pipeline. It
// writes even after the turn was stopped: a stopped step still records what it did.
func (s *Step) Append(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	return s.e.appendLocked(context.WithoutCancel(ctx), s.SessionID, drafts...)
}

// AppendInput appends one user/message per claimed message, once: the step's first
// attempt admits its input; a retried request does not add it again.
func (s *Step) AppendInput(ctx context.Context) error {
	if s.input {
		return nil
	}
	s.input = true
	drafts := make([]session.Draft, 0, len(s.Messages))
	for _, m := range s.Messages {
		if m.Content == nil {
			m.Content = []llm.Block{}
		}
		drafts = append(drafts, session.Draft{Type: session.TypeUserMessage, Data: m, SurfaceOp: session.Append})
	}
	if len(drafts) == 0 {
		return nil
	}
	_, err := s.Append(ctx, drafts...)
	return err
}

// Stream opens a model call of the step through the Bot's failover policy
// (turns.md §8.1).
func (s *Step) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if req.SessionID == "" {
		req.SessionID = s.SessionID
	}
	row, err := s.e.inboxStreamStart(s.SessionID, &req)
	if err != nil {
		return nil, err
	}
	stream, err := s.e.stream(ctx, s.SessionID, req, nil)
	if row == nil {
		return stream, err
	}
	if err != nil {
		s.e.inboxStreamFailed(row, err)
		return nil, err
	}
	return &inboxStream{Stream: stream, e: s.e, row: row}, nil
}

// External opens the response of an external step (a local agent CLI's turn)
// under the Bot's failover policy, or, for a delegated turn, the Bot inbox's
// rules. The inbox delivery goes in its context for the CLI to report on.
func (s *Step) External(ctx context.Context, req llm.Request, open func(context.Context, llm.Request) (llm.Stream, error)) (llm.Stream, error) {
	if req.SessionID == "" {
		req.SessionID = s.SessionID
	}
	if s.e == nil {
		return open(ctx, req)
	}
	row, err := s.e.inboxStreamStart(s.SessionID, &req)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return s.e.stream(ctx, s.SessionID, req, open)
	}
	s.e.mu.Lock()
	d := &InboxDelivery{ID: row.ID, e: s.e, row: row, attempt: row.Attempt}
	if row.Resume != nil {
		d.ID = row.Resume.ID
	}
	s.e.mu.Unlock()
	native := s.e.nativeInboxRoute(req.Provider)
	stream, err := open(withInboxDelivery(ctx, d), req)
	if err != nil {
		s.e.inboxStreamFailed(row, err)
		return nil, err
	}
	return &inboxStream{Stream: stream, e: s.e, row: row, native: native}, nil
}

// CauseOf reads the abort cause a stopped turn's context carries (context.Cause of
// a step's ctx), for an executor that tells its own runtime why it stops.
func CauseOf(err error) (Cause, bool) {
	var a abortError
	if errors.As(err, &a) {
		return a.cause, true
	}
	return Cause{}, false
}

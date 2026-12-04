package turns

// A Bot whose local agent CLI keeps a durable record of its own (Codex) takes the
// Bot inbox's deliveries natively (inbox.md §4.3, §5.2; core/inbox.js steer,
// local-agents/adapter.js inboxTarget, codex-execution-history.js): a request
// can steer the CLI's live turn, a turn the inbox starts is accepted when the CLI
// names it, and a receipt lost to a restart is read back from the CLI's history
// by the marker the input carries.

import (
	"context"
	"encoding/json"
	"maps"
)

// InboxMarker is the line a delivery's input carries in a CLI's own history, so
// the inbox can tell whether the CLI accepted it (shared/inbox-delivery.js
// inboxMarker).
func InboxMarker(id string) string { return "[Godbot message ID: " + id + "]" }

// NativeInbox is optional on an Executor. Its methods are called with the engine's
// lock held unless they say otherwise, and must not call the engine.
type NativeInbox interface {
	// NativeInboxRoute reports a route whose CLI accepts a delivery when it names
	// the turn that reads it, not at its first output (Codex).
	NativeInboxRoute(provider string) bool
	// InboxTarget is the live native turn a session's CLI runs now that can take a
	// Bot's request as a steer; ok false when there is none.
	InboxTarget(sessionID string) (NativeTarget, bool)
	// InboxBusy reports a CLI that still finishes a native turn while no Godbot
	// turn of the session runs.
	InboxBusy(sessionID string) bool
	// InboxReady checks a session's route before a delivery is offered (a reasoning
	// effort its CLI no longer offers). It returns nil when there is nothing to
	// check, else the check, which runs without the engine's lock; refresh reads
	// the CLI's catalog again.
	InboxReady(sessionID string, refresh bool) func(context.Context) error
	// ReadInboxDelivery reads the native turn whose input carries a delivery's
	// marker, from the CLI's own history. It runs without the engine's lock.
	ReadInboxDelivery(ctx context.Context, sessionID string, native json.RawMessage, id string) (NativeDelivery, bool)
	// AllowInboxSteer reports that the execution policies treat a request's origin
	// as they treat the origin of the turn it would steer.
	AllowInboxSteer(sessionID string, running, incoming Origin) bool
}

// NativeTarget is a CLI's live native turn a request can steer.
type NativeTarget struct {
	// Binding is where the CLI records the turn (the attempt's native binding).
	Binding json.RawMessage
	// Send steers the input into that turn. It runs without the engine's lock;
	// unknown reports a failure that leaves it open whether the CLI took it.
	Send func(ctx context.Context, text string) (unknown bool, err error)
}

// NativeDelivery is what a CLI's history holds of a delivery.
type NativeDelivery struct {
	TurnID string
	Status string // completed, interrupted, inProgress, failed
	Text   string // what the CLI said after the input
}

// InboxDelivery is the delivery a step's CLI turn carries: the CLI that names its
// turn reports the attempt through it (adapter.js tracked delivery).
type InboxDelivery struct {
	// ID is the marker's id: the request's, or its restart continuation's.
	ID      string
	e       *Engine
	row     *InboxRow
	attempt *InboxAttempt
}

type inboxDeliveryKey struct{}

func withInboxDelivery(ctx context.Context, d *InboxDelivery) context.Context {
	return context.WithValue(ctx, inboxDeliveryKey{}, d)
}

// InboxDeliveryOf is the delivery a step's context carries, nil when it carries none.
func InboxDeliveryOf(ctx context.Context) *InboxDelivery {
	d, _ := ctx.Value(inboxDeliveryKey{}).(*InboxDelivery)
	return d
}

func (d *InboxDelivery) live() bool {
	e := d.e
	return e.currentRow(d.row) && d.row.Attempt == d.attempt && d.row.State == RowSending
}

// Starting saves where the CLI will record the attempt, before it is sent: a
// restart can then read the receipt back.
func (d *InboxDelivery) Starting(native json.RawMessage) error {
	e := d.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if !d.live() {
		return remoteError("DELIVERY_UNAVAILABLE", "Bot delivery is no longer active", nil)
	}
	d.attempt.Native = mergeNative(d.attempt.Native, native)
	e.touch(FieldInbox, d.row.ID)
	return e.save(true)
}

// Accepted: the CLI named the turn that reads the delivery.
func (d *InboxDelivery) Accepted(native json.RawMessage) {
	e := d.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if d.row.Attempt != d.attempt {
		return
	}
	e.accept(d.row, native)
}

// Refused: the CLI did not take the delivery; unknown when it may have.
func (d *InboxDelivery) Refused(err error, unknown bool) {
	e := d.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if !d.live() {
		return
	}
	if unknown {
		e.blocked(d.row, "ENGINE_RECEIPT_UNKNOWN", false, true)
		return
	}
	e.blocked(d.row, e.errCode(err), true, false)
}

// mergeNative adds the fields of next to a native binding.
func mergeNative(previous, next json.RawMessage) json.RawMessage {
	if len(next) == 0 {
		return previous
	}
	fields := map[string]any{}
	_ = json.Unmarshal(previous, &fields)
	more := map[string]any{}
	if json.Unmarshal(next, &more) != nil {
		return previous
	}
	if fields == nil {
		fields = map[string]any{}
	}
	maps.Copy(fields, more)
	return mustJSON(fields)
}

func (e *Engine) nativeInbox() NativeInbox {
	n, _ := e.cfg.Executor.(NativeInbox)
	return n
}

func (e *Engine) nativeInboxRoute(provider string) bool {
	n := e.nativeInbox()
	return n != nil && provider != "" && n.NativeInboxRoute(provider)
}

// allowInboxSteer is governance.allowInboxSteer: a request steers a native turn
// only when nothing about its origin could change an execution rule of that turn.
func (e *Engine) allowInboxSteer(sessionID string, incoming *Origin) bool {
	if e.queuesSteering(sessionID) {
		return false
	}
	running := e.origin.active[sessionID]
	if running == nil || incoming == nil || running.ReadOnly != incoming.ReadOnly || running.root() != incoming.root() {
		return false
	}
	n := e.nativeInbox()
	return n != nil && n.AllowInboxSteer(sessionID, *running, *incoming)
}

// steerNative steers a request into the live native turn of a session's CLI
// (core/inbox.js steer): accepted when the CLI takes it; a definite refusal puts
// it back in the queue for a turn of its own; a lost answer is checked later.
func (e *Engine) steerNative(row *InboxRow, sessionID string) {
	n := e.nativeInbox()
	turn, has := e.liveTurn(sessionID)
	if n == nil || !has || turn == RecoveredTurn || e.inbox.steering[row.ID] {
		return
	}
	target, ok := n.InboxTarget(sessionID)
	if !ok || !e.allowInboxSteer(sessionID, row.Args.Initiator) {
		return
	}
	// Files and images need the projection a turn of its own gives them.
	if len(row.Args.Files) > 0 || len(row.Args.Images) > 0 {
		return
	}
	message, err := e.relayMessage(row.Args)
	if err != nil {
		return
	}
	t := turn
	row.State = RowSending
	row.Attempt = &InboxAttempt{Token: e.cfg.NewID(), SessionID: sessionID, Turn: &t, Native: target.Binding, Steered: true}
	row.Args.SessionID = sessionID
	row.Reason, row.RetryAt = "", 0
	e.touch(FieldInbox, row.ID)
	if err := e.save(true); err != nil {
		if e.currentRow(row) {
			e.blocked(row, e.errCode(err), true, false)
		}
		return
	}
	attempt := row.Attempt
	text := textOf(message.Content) + "\n\n" + InboxMarker(row.ID)
	e.inbox.steering[row.ID] = true
	go func() {
		unknown, err := target.Send(background, text)
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.inbox.steering, row.ID)
		if !e.currentRow(row) || row.Attempt != attempt || row.State != RowSending {
			return
		}
		switch {
		case err == nil:
			e.accept(row, nil)
			if now, has := e.liveTurn(sessionID); !has || now != turn {
				// The turn it steered ended meanwhile: its reply is checked.
				row.Check = e.now()
				e.touch(FieldInbox, row.ID)
				e.inboxNow()
			}
		case unknown:
			e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, true)
		default:
			e.reset(row, false)
			e.touch(FieldInbox, row.ID)
			e.later2save()
			e.inboxNow()
		}
	}()
}

// readiness is a route check of a row before it is offered.
type readiness struct {
	done bool
	err  error
}

// inboxReady runs the route check of a row's offer (core/inbox.js prepareCall):
// ok true when the row may be offered now.
func (e *Engine) inboxReady(row *InboxRow, sessionID string) bool {
	n := e.nativeInbox()
	if n == nil {
		return true
	}
	if r := e.inbox.ready[row.ID]; r != nil {
		if !r.done {
			return false
		}
		delete(e.inbox.ready, row.ID)
		if r.err != nil {
			e.blocked(row, e.errCode(r.err), true, false)
			return false
		}
		return true
	}
	check := n.InboxReady(sessionID, row.Reason == "UNSUPPORTED_REASONING_EFFORT")
	if check == nil {
		return true
	}
	r := &readiness{}
	e.inbox.ready[row.ID] = r
	go func() {
		ctx, cancel := context.WithTimeout(background, inboxReadyTimeout)
		err := check(ctx)
		cancel()
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.inbox.ready[row.ID] != r {
			return
		}
		r.done, r.err = true, err
		if !e.currentRow(row) || !e.available(row) {
			delete(e.inbox.ready, row.ID)
			return
		}
		e.inboxNow()
	}()
	return false
}

// nativeRead is a read of a CLI's history a reconcile waits for.
type nativeRead struct {
	attempt *InboxAttempt
	done    bool
	seen    NativeDelivery
	found   bool
}

// readNative starts or finishes the read of a row's native receipt; done false
// while it runs (the reconcile runs again when it is back).
func (e *Engine) readNative(row *InboxRow, sessionID string) (r *nativeRead, done bool) {
	n := e.nativeInbox()
	if n == nil {
		return &nativeRead{done: true}, true
	}
	attempt := row.Attempt
	if r := e.inbox.reads[row.ID]; r != nil && r.attempt == attempt {
		if !r.done {
			return r, false
		}
		delete(e.inbox.reads, row.ID)
		return r, true
	}
	r = &nativeRead{attempt: attempt}
	e.inbox.reads[row.ID] = r
	id := row.ID
	if row.Resume != nil {
		id = row.Resume.ID
	}
	native := attempt.Native
	go func() {
		ctx, cancel := context.WithTimeout(background, nativeReadTimeout)
		seen, found := n.ReadInboxDelivery(ctx, sessionID, native, id)
		cancel()
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.inbox.reads[row.ID] != r {
			return
		}
		r.done, r.seen, r.found = true, seen, found
		if e.currentRow(row) && row.Attempt == attempt && row.Check != 0 {
			row.Check = e.now()
			e.inboxSchedule(row.Check)
		}
	}()
	return r, false
}

// readingNative reports a reconcile that waits for a native read.
func (e *Engine) readingNative(row *InboxRow) bool {
	r := e.inbox.reads[row.ID]
	return r != nil && !r.done && r.attempt == row.Attempt
}

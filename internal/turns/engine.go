package turns

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// appendLocked appends events to a session and runs each through the pipeline of
// turns.md §13.3, in append order. What a stage starts elsewhere runs once the
// outermost append's pipeline is done (later).
func (e *Engine) appendLocked(ctx context.Context, sessionID string, drafts ...session.Draft) ([]session.Event, error) {
	events, err := e.cfg.Log.Append(ctx, sessionID, drafts...)
	if err != nil {
		return nil, err
	}
	e.depth++
	for _, event := range events {
		e.dispatch(sessionID, event)
	}
	e.depth--
	if e.depth == 0 {
		e.drain()
	}
	return events, nil
}

// later runs fn after the event being dispatched went through every stage.
func (e *Engine) later(fn func()) {
	if e.depth == 0 {
		fn()
		return
	}
	e.deferred = append(e.deferred, fn)
}

func (e *Engine) drain() {
	for len(e.deferred) > 0 {
		fn := e.deferred[0]
		e.deferred = e.deferred[1:]
		e.depth++
		fn()
		e.depth--
	}
}

// dispatch is the event pipeline (turns.md §13.3): governance, turn tracking and
// routing, failover, the private-chat steer, the Bot inbox, recovery notes, then
// observers.
func (e *Engine) dispatch(id string, event session.Event) {
	owner := e.owner(id)
	if a := e.agents[id]; a != nil {
		switch event.Type {
		case session.TypeUserMessage:
			a.noteRPC(userMessageOf(event))
		case session.TypeInboxSpliced:
			var splice spliceData
			if json.Unmarshal(event.Data, &splice) == nil {
				for _, m := range splice.Inserted {
					a.noteRPC(m)
				}
			}
		case session.TypeTurnStart:
			a.lastEnd = nil
		case session.TypeTurnEnd:
			reason := turnEndOf(event).Reason
			a.lastEnd = &reason
		}
	}
	entry := e.live[id]
	e.governanceStage(id, owner, event, entry != nil && entry.hasTurn)
	e.turnsStage(id, owner, event)
	if entry := e.live[id]; entry != nil {
		e.noteWork(id, entry)
	}
	e.failoverStage(id, owner, event)
	e.steerStage(id, owner, event)
	if e.inboxEnabled {
		e.inboxObserve(id, event)
	} else if obs, ok := e.hooks.(interface {
		InboxObserve(sessionID string, event session.Event)
	}); ok {
		obs.InboxObserve(id, event)
	}
	e.resumeStage(id, owner, event)
	if e.cfg.Observe != nil {
		e.cfg.Observe(id, event)
	}
}

// retryableEnd lists the failures after which an empty queued prompt continues
// (dsh-api-session-controller continuation.ts).
var retryableEnd = []string{"RATE_LIMIT", "SERVER", "TIMEOUT", "TRANSPORT", "EMPTY_RESPONSE", "STREAM_CLOSED"}

func hasContent(content []llm.Block) bool {
	for _, block := range content {
		switch block.Type {
		case llm.BlockText:
			if strings.TrimSpace(block.Text) != "" {
				return true
			}
		case llm.BlockImage, llm.BlockFile:
			return true
		}
	}
	return false
}

// Prompt accepts user input (sessionController.prompt, turns.md §3.2). A request
// id the session has seen before is accepted again without queueing, even when its
// message was claimed or removed (SEM-TURN-013). steer joins the running turn's
// next step; queue waits for a turn of its own (SEM-TURN-012). An empty queued
// prompt continues a session whose last turn failed on a transient error
// (SEM-TURN-011). A rejection for a team session carries its cleaned reason
// (SEM-ROUTE-023).
func (e *Engine) Prompt(ctx context.Context, req PromptRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.promptLocked(ctx, req); err != nil {
		return e.promptRejected(req.SessionID, err)
	}
	return nil
}

func (e *Engine) promptLocked(ctx context.Context, req PromptRequest) error {
	a, err := e.agentLocked(ctx, req.SessionID)
	if err != nil {
		return err
	}
	if req.RequestID != "" && a.rpcIDs[req.RequestID] {
		return nil
	}
	if !hasContent(req.Content) {
		if req.Mode == ModeSteer {
			return remoteError(CodeBadRequest, "prompt content must include non-whitespace text or an attachment", nil)
		}
		if a.running || e.queuesSteering(a.id) || e.promptMayHaveRun(a.id, a.lastTurn) ||
			a.lastEnd == nil || a.lastEnd.Kind != EndError || a.lastEnd.Error == nil ||
			!slices.Contains(retryableEnd, a.lastEnd.Error.Code) {
			return remoteError(CodeContinuationUnavailble, "the last turn cannot be continued", nil)
		}
		message := Message{ID: e.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{}, Source: mustJSON(Source{Kind: KindRetry})}
		if err := e.followupLocked(a, message); err != nil {
			return remoteError(CodeAgentBusy, "prompt rejected", map[string]string{"reason": err.Error()})
		}
		return nil
	}
	source := Source{Kind: KindUser, RPCID: req.RequestID, Principal: req.Principal, ClientTimeZone: req.ClientTimeZone}
	message := Message{ID: e.cfg.NewID(), Role: llm.RoleUser, Content: slices.Clone(req.Content), Source: mustJSON(source)}
	if req.Mode == ModeSteer {
		err = e.steerLocked(a, message)
	} else {
		err = e.followupLocked(a, message)
	}
	if err != nil {
		return remoteError(CodeAgentBusy, "prompt rejected", map[string]string{"reason": err.Error()})
	}
	return nil
}

// promptRejected writes a team session's rejection reason to the diagnostics and
// into the error, keeping its identity (core/turns.js admitted).
func (e *Engine) promptRejected(id string, err error) error {
	owner := e.owner(id)
	if owner.Kind != GroupRoom && !owner.botSession() {
		return err
	}
	var remote *Error
	reason := ""
	code := ""
	if errors.As(err, &remote) {
		code = remote.Code
		if raw := remote.Details["reason"]; raw != "" {
			reason = e.clean(raw)
		}
	}
	text := "prompt rejected for " + e.placeOf(id)
	if reason != "" {
		text += ": " + reason
	}
	e.note(Diagnostic{Source: "prompt", Text: text, Code: code, Where: e.placeOf(id), SessionID: id})
	if remote != nil && reason != "" {
		message := remote.Message
		if message == "" {
			message = "prompt rejected"
		}
		remote.Message = message + " — " + reason
		remote.Details["reason"] = reason
	}
	return err
}

// placeOf is where a session speaks, for the diagnostics.
func (e *Engine) placeOf(id string) string {
	owner := e.owner(id)
	if owner.Kind == GroupMember || owner.Kind == GroupRoom || owner.RoomID != "" {
		return `group "` + owner.RoomName + `"`
	}
	return "own chat"
}

// UpdateQueue edits, removes or steers a waiting message (updateQueue,
// SEM-TURN-014): steer only takes a next-turn message while a turn runs.
func (e *Engine) UpdateQueue(ctx context.Context, sessionID, itemID string, action QueueAction, content []llm.Block) error {
	if action == QueueEdit {
		for _, block := range content {
			if block.Type != llm.BlockText {
				return remoteError("session/attachment-invalid", "queue edits accept text content only", map[string]string{"reason": "QUEUE_EDIT_NON_TEXT"})
			}
		}
		if !hasContent(content) {
			return remoteError(CodeBadRequest, "queue edit content must include non-whitespace text", nil)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	notFound := remoteError(CodeQueueItemNotFound, "queued item is no longer pending", map[string]string{"itemId": itemID})
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		var remote *Error
		if errors.As(err, &remote) && remote.Code == CodeNotFound {
			return notFound
		}
		return err
	}
	target, at := a.locate(itemID)
	if at < 0 {
		return notFound
	}
	message := a.nextTurn
	if target == NextStep {
		message = a.nextStep
	}
	item := message[at]
	if action == QueueSteer && (target != NextTurn || !a.running) {
		return remoteError(CodeSteerUnavailable, "current turn no longer accepts steering", map[string]string{"itemId": itemID})
	}
	switch action {
	case QueueEdit:
		item.Content = slices.Clone(content)
		_, err = e.replaceLocked(a, itemID, item)
	case QueueRemove:
		e.removeLocked(a, itemID)
	case QueueSteer:
		if e.queuesSteering(a.id) {
			return nil
		}
		e.removeLocked(a, itemID)
		err = e.steerLocked(a, item)
	default:
		return remoteError(CodeBadRequest, "unknown queue action", nil)
	}
	return err
}

// EnterSteer is the client's Enter on an empty input (client/enter-steer.js):
// every queued user message is steered into the running turn; a message no longer
// queued, or a turn that no longer takes steering, counts as done.
func (e *Engine) EnterSteer(ctx context.Context, sessionID string) error {
	_, queued, err := e.Pending(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, m := range queued {
		if sourceOf(m).Kind != KindUser {
			continue
		}
		err := e.UpdateQueue(ctx, sessionID, m.ID, QueueSteer, nil)
		var remote *Error
		if errors.As(err, &remote) && (remote.Code == CodeSteerUnavailable || remote.Code == CodeQueueItemNotFound) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Cancel aborts the running turn (sessionController.cancel; dsh Stop keeps the
// inbox, SEM-CANCEL-001). A session not attached is not found.
func (e *Engine) Cancel(ctx context.Context, sessionID string, cause Cause, keepInbox bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.agents[sessionID]
	if a == nil {
		return remoteError(CodeNotFound, "session "+sessionID+" not found (not attached)", map[string]string{"sessionId": sessionID})
	}
	e.cancelLocked(a, cause, keepInbox)
	return nil
}

// Followup queues a message for a turn of its own and wakes the session (queue).
func (e *Engine) Followup(ctx context.Context, sessionID string, m Message) error {
	return e.send(ctx, sessionID, m, NextTurn, true)
}

// Steer puts a message into the running turn's next step, or starts a turn (steer).
func (e *Engine) Steer(ctx context.Context, sessionID string, m Message) error {
	return e.send(ctx, sessionID, m, NextStep, true)
}

// Inject puts a message into the next step without waking anything (append,
// SEM-TURN-017): a running turn reads it at its next step, an idle session with
// the next input that wakes it.
func (e *Engine) Inject(ctx context.Context, sessionID string, m Message) error {
	return e.send(ctx, sessionID, m, NextStep, false)
}

// Queue appends a message to a list without waking anything (inbox.append).
func (e *Engine) Queue(ctx context.Context, sessionID string, target Target, m Message) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	return e.appendTo(a, target, m)
}

// Prepend puts a message at the front of a list without waking anything
// (inbox.prepend): a part switch puts back the input it could not hand on.
func (e *Engine) Prepend(ctx context.Context, sessionID string, target Target, m Message) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	return e.prependTo(a, target, m)
}

// Send queues a message on a list and, with wake, wakes the session
// (ReactLoopAgent.send): a part switch re-sends kept input this way.
func (e *Engine) Send(ctx context.Context, sessionID string, m Message, target Target, wake bool) error {
	return e.send(ctx, sessionID, m, target, wake)
}

// Remove takes a waiting message out of a session's inbox.
func (e *Engine) Remove(ctx context.Context, sessionID, messageID string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return e.removeLocked(a, messageID), nil
}

func (e *Engine) send(ctx context.Context, sessionID string, m Message, target Target, wake bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, err := e.agentLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	if m.ID == "" {
		m.ID = e.cfg.NewID()
	}
	if m.Role == "" {
		m.Role = llm.RoleUser
	}
	if m.Content == nil {
		m.Content = []llm.Block{}
	}
	return e.sendLocked(a, m, target, wake)
}

// JobSettled hands a finished background job's notice (source tool-jobs) to the
// session that owns the job (turns.md §13.1, dsh-tool-jobs): an idle owner reads it
// in a turn of its own, a running one in its next step without a wake. The job
// table itself, its numbering and limits are internal/tools' (P2.5); jobs are not
// restored after a restart.
func (e *Engine) JobSettled(ctx context.Context, sessionID string, notice Message) error {
	e.mu.Lock()
	running := e.agents[sessionID] != nil && e.agents[sessionID].running
	e.mu.Unlock()
	if running {
		return e.Inject(ctx, sessionID, notice)
	}
	return e.Followup(ctx, sessionID, notice)
}

// SubagentSettledNotice hands a subagent's settlement notice to its parent
// (turns.md §13.1, dsh-subagent manager.ts): an idle parent reads it in a turn of
// its own, a running one in its current turn's next step, and a parent whose tree
// is being torn down only gets it appended.
func (e *Engine) SubagentSettledNotice(ctx context.Context, parentID string, notice Message, teardown bool) error {
	e.mu.Lock()
	running := e.agents[parentID] != nil && e.agents[parentID].running
	// The run's sub-work settles with its closing text (subagent/end, SEM-SUB-004).
	if s := sourceOf(notice); s.Kind == KindSubagentSettled && s.SenderSessionID != "" {
		child := s.SenderSessionID
		closing := settledText(notice.Content)
		e.settleSubRun(child, closing, s.StopReason)
		// A group member's helper that did not finish gets a row in the group,
		// unless the user stopped it.
		if rooms, ok := e.hooks.(RoomHooks); ok && e.owner(parentID).Kind == GroupMember && s.StopReason != "" &&
			s.StopReason != "completed" && !e.subs.stoppedParents[parentID] && !e.subs.stopped[child] {
			label := ""
			if run := e.subs.byParent[parentID][child]; run != nil {
				label = run.label
			}
			if label == "" {
				label = e.subs.endedLabels[child]
			}
			rooms.HelperFailed(parentID, child, s.StopReason, label, closing)
		}
	}
	e.mu.Unlock()
	switch {
	case teardown:
		return e.Inject(ctx, parentID, notice)
	case running:
		return e.Steer(ctx, parentID, notice)
	}
	return e.Followup(ctx, parentID, notice)
}

// settledText is a settlement notice's closing message: the text after "Its
// closing message:".
func settledText(content []llm.Block) string {
	var out []string
	closing := false
	for _, block := range content {
		if block.Type != llm.BlockText {
			continue
		}
		if closing {
			out = append(out, block.Text)
		}
		if block.Text == "Its closing message:" {
			closing = true
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

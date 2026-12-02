package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

// How the work board hears the engine: session events (observe), each step's
// input before it runs (prepareStep), the works it opened closing or dropping
// (WorkObserver) and Bot-to-Bot requests with a work intent (WorkTracker); and the
// work tools Bots call.

var (
	_ turns.WorkObserver = hooks{}
	_ turns.WorkTracker  = hooks{}
	_ turns.WorkWatcher  = hooks{}
)

// observe takes a session event in the engine's order. It runs with the engine's
// lock held: the live mirror is updated at once, the rest on the board's queue.
func (b *board) observe(sessionID string, event session.Event) {
	switch event.Type {
	case session.TypeTurnStart:
		var data struct {
			Turn int64 `json:"turn"`
		}
		_ = json.Unmarshal(event.Data, &data)
		b.liveMu.Lock()
		b.live[sessionID] = &liveTurn{turn: data.Turn}
		b.liveMu.Unlock()
	case session.TypeUserMessage:
		var data messageEvent
		_ = json.Unmarshal(event.Data, &data)
		source := decodeSourceOf(llm.Message{Source: data.Source})
		if work := workOfSource(source); work != "" {
			b.liveMu.Lock()
			if turn := b.live[sessionID]; turn != nil {
				if turn.work == "" {
					turn.work = work
					turn.role = source.Role
				}
				if !slices.Contains(turn.works, work) {
					turn.works = append(turn.works, work)
				}
			}
			b.liveMu.Unlock()
		}
	case session.TypeAssistantMessage:
		var data struct {
			Message llm.Message `json:"message"`
		}
		_ = json.Unmarshal(event.Data, &data)
		var said []string
		for _, block := range data.Message.Content {
			if block.Type == llm.BlockText && block.Text != "" {
				said = append(said, block.Text)
			}
		}
		if text := strings.TrimSpace(strings.Join(said, "")); text != "" {
			b.liveMu.Lock()
			if turn := b.live[sessionID]; turn != nil {
				turn.texts = append(turn.texts, text)
			}
			b.liveMu.Unlock()
		}
	case session.TypeToolCall, session.TypeTurnEnd:
	default:
		return
	}
	live, _ := b.liveOf(sessionID)
	if event.Type == session.TypeTurnEnd {
		b.liveMu.Lock()
		delete(b.live, sessionID)
		b.liveMu.Unlock()
	}
	b.async(func() { b.handle(sessionID, event, live) })
}

// handle is an event on the board's queue.
func (b *board) handle(sessionID string, event session.Event, live liveTurn) {
	b.mu.Lock()
	env := b.env()
	if event.Type == session.TypeTurnEnd {
		env.live[sessionID] = live
	}
	b.life.observe(env, sessionID, event)
	b.mu.Unlock()
	switch event.Type {
	case session.TypeUserMessage:
		var data messageEvent
		_ = json.Unmarshal(event.Data, &data)
		source := decodeSourceOf(llm.Message{Source: data.Source})
		if work := workOfSource(source); isCommentRun(work) {
			b.talk.observe(env, sessionID, "input", work, nil, live.turn, nil)
		}
	case session.TypeTurnEnd:
		var data struct {
			Turn   int64           `json:"turn"`
			Reason turns.EndReason `json:"reason"`
		}
		_ = json.Unmarshal(event.Data, &data)
		if isCommentRun(live.work) || slices.ContainsFunc(live.works, isCommentRun) {
			b.talk.observe(env, sessionID, "end", live.work, live.works, data.Turn, &data.Reason)
		}
		cut := restartCut(data.Reason) || data.Reason.Kind == turns.EndInterrupted
		b.tasks.turnEnded(sessionID, data.Turn, live.works, data.Reason, cut)
		if !cut && live.role == "room" {
			b.mu.Lock()
			var closeWork func()
			_ = b.transact(func(t *btx) { closeWork = b.full.turnEnded(t, env, sessionID, data.Turn, live) })
			b.mu.Unlock()
			if closeWork != nil {
				closeWork()
			}
		}
	}
	b.schedule()
}

// prepareStep binds a step's input to its cards; changed false keeps the input.
func (b *board) prepareStep(sessionID string, turn, step int64, messages []llm.Message) ([]llm.Message, bool) {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.life.prepareStep(b.env(), sessionID, turn, step, messages)
}

func (b *board) turnTaskFailure(ending *turns.EndReason) (kind, detail string) {
	if ending == nil {
		return "", ""
	}
	switch ending.Kind {
	case turns.EndError:
		if ending.Error != nil {
			failure := turns.TurnFailure(*ending.Error, b.r.redactStored)
			return "failed", utf16Head(firstString(failure.Message, failure.Code), 500)
		}
		return "failed", "Bot 回合失败"
	case turns.EndAborted:
		return "interrupted", "Bot 回合已停止"
	default:
		return "", ""
	}
}

// WorkClosed settles the delivery before a later session observer sees the
// terminal event. Failure notices still travel to their ordinary Bot sender.
func (h hooks) WorkClosed(id, text string, ending *turns.EndReason) {
	b := h.r.board
	if b == nil {
		return
	}
	// The turn that answers is still running: note it for the delivery's receipt.
	var answerSession string
	var turn int64
	running := map[string]int64{}
	b.liveMu.Lock()
	for sessionID, live := range b.live {
		running[sessionID] = live.turn
		if live.work == id || slices.Contains(live.works, id) {
			answerSession, turn = sessionID, live.turn
		}
	}
	b.liveMu.Unlock()
	b.async(func() {
		if kind, detail := b.turnTaskFailure(ending); kind != "" {
			status := kind
			if kind == "interrupted" {
				status = "stopped"
			}
			if isCommentRun(id) {
				if answerSession != "" && turn != 0 {
					b.talk.recordTurn(answerSession, id, turn, status, detail)
				} else {
					b.talk.update(id, status, detail)
				}
				return
			}
			b.tasks.turnEnded(answerSession, turn, []string{id}, *ending, false)
			b.full.endLocked(id, status, detail, nil)
			return
		}
		if isCommentRun(id) {
			b.talk.reply(id, text, running)
			return
		}
		b.tasks.replied(id, text, turn)
		b.full.inTransaction(func(t *btx) { b.full.closed(t, id, text) })
	})
}

// WorkDropped: a delivery or a comment run ended without an answer.
func (h hooks) WorkDropped(id string) {
	b := h.r.board
	if b == nil {
		return
	}
	b.async(func() {
		b.full.endLocked(id, "unknown", "Godbot dropWork", nil)
		if isCommentRun(id) {
			b.talk.update(id, "unknown", "")
			return
		}
		b.tasks.failed(id, "unknown", "Bot 已结束此派工，尚无结果回执。")
	})
}

// WorkTracked reports whether a live full-team CI task follows this work.
func (h hooks) WorkTracked(id string) bool {
	b := h.r.board
	if b == nil || id == "" {
		return false
	}
	found := false
	b.mu.Lock()
	_ = b.transact(func(t *btx) { found = b.full.live(t, id) != nil })
	b.mu.Unlock()
	return found
}

// WorkTurnEnding records pending questions and failures before engine routing
// can report the reply as CI evidence.
func (h hooks) WorkTurnEnding(sessionID string, turn int64, reason turns.EndReason) {
	b := h.r.board
	if b == nil {
		return
	}
	live, ok := b.liveOf(sessionID)
	if !ok || live.turn != turn || live.work == "" {
		return
	}
	b.async(func() {
		b.mu.Lock()
		env := b.env()
		_ = b.transact(func(t *btx) { b.full.turnOutcome(t, env, sessionID, turn, live, reason) })
		b.mu.Unlock()
	})
}

// WorkSubagentFailed records the outcome before the closing text is reported.
func (h hooks) WorkSubagentFailed(id, reason string) {
	b := h.r.board
	if b == nil {
		return
	}
	status := "unknown"
	switch reason {
	case "aborted":
		status = "stopped"
	case "error", "failed":
		status = "failed"
	case "":
		reason = "unconfirmed"
	}
	b.async(func() { b.full.endLocked(id, status, "Subagent outcome: "+reason, nil) })
}

// WorkOpening: a work opened under a full-team run's work is its child task.
func (h hooks) WorkOpening(id string, work turns.Work) error {
	b := h.r.board
	if b == nil {
		return nil
	}
	b.mu.Lock()
	env := b.env()
	err := b.transact(func(t *btx) {
		if refused := b.full.opening(t, env, id, work); refused != nil {
			throw(refused)
		}
	})
	b.mu.Unlock()
	b.schedule()
	return err
}

// WorkHeld: a run's Bot waits for what it handed on.
func (h hooks) WorkHeld(id string) {
	if b := h.r.board; b != nil {
		b.async(func() { b.full.inTransaction(func(t *btx) { b.full.held(t, id) }) })
	}
}

// WorkAbandoned: the user gave up waiting for a run's work.
func (h hooks) WorkAbandoned(id string) {
	if b := h.r.board; b != nil {
		b.async(func() { b.full.endLocked(id, "stopped", "Godbot abandonWork", nil) })
	}
}

// TrackDelegation opens the child work item of a delegated request.
func (h hooks) TrackDelegation(d turns.Delivery, senderSession, criteria, workItemID, intent string) (bool, error) {
	b := h.r.board
	if b == nil || (intent != "delegate" && intent != "follow-up") {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var tracked bool
	err := b.transact(func(t *btx) {
		tracked = b.life.delegate(t, env, d, senderSession, criteria, workItemID, intent) != nil
	})
	return tracked, err
}

// FollowUpPart is the conversation of the work item a follow-up continues
// (work-board-lifecycle.js followup).
func (h hooks) FollowUpPart(workItemID, from, to string) (string, error) {
	b := h.r.board
	if b == nil {
		return "", nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var part string
	err := b.transact(func(t *btx) {
		bound := b.life.scoped(t, workItemID, to, "", false)
		var meta object
		if bound != nil {
			meta = b.life.state(t.card(bound.number))
		}
		if meta == nil || str(workOfMeta(meta)["requester"]) != from {
			throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
		}
		work := workOfMeta(meta)
		if !slices.Contains([]string{"queued", "running", "waiting"}, str(work["state"])) {
			throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
		}
		part = firstString(obj(work["execution"])["sessionId"], work["sessionId"])
		if part == "" {
			throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
		}
	})
	return part, err
}

// TrackAdmissionFailed blocks the card of a request that could not be stored.
func (h hooks) TrackAdmissionFailed(exchangeID string) {
	b := h.r.board
	if b == nil {
		return
	}
	b.async(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		env := b.env()
		_ = b.transact(func(t *btx) {
			key := sourceKey("exchange", exchangeID)
			bound := b.life.fromAlias(t, key)
			if bound == nil {
				return
			}
			row := t.card(bound.number)
			meta := b.life.state(row)
			if meta == nil || row.source != key || str(workOfMeta(meta)["state"]) != "queued" {
				return
			}
			b.life.block(t, env, row.number, meta, "failed", "The request could not be recorded for delivery.")
		})
	})
}

// workTool runs work_context, work_open, work_link, work_progress and work_submit.
func (r *Runtime) workTool(ctx context.Context, call agent.ToolCall, op string) (agent.ToolResult, error) {
	b := r.board
	var args object
	_ = json.Unmarshal(call.Arguments, &args)
	if args == nil {
		args = object{}
	}
	b.flush()
	b.mu.Lock()
	env := b.env()
	if env.ownerOf(call.SessionID) == "" {
		b.mu.Unlock()
		return agent.ToolResult{}, &agent.ToolError{Name: "ToolError", Code: tools.CodeUnavailable, Message: "This tool is available to team Bots."}
	}
	result, err := b.life.tool(env, call.SessionID, op, args, call.CallID)
	if op == "progress" && err == nil {
		// As core/tasks.js: the work item takes the update, and so does the private
		// request this turn answers (its milestone, G3); only when neither did, the
		// owner task's progress. The engine is asked outside the board's lock.
		b.mu.Unlock()
		inbox, ierr := r.engine.RecordInboxProgress(call.SessionID, str(args["text"]), args["blocked"] == true)
		if ierr != nil {
			b.schedule()
			return agent.ToolResult{}, &agent.ToolError{Name: "ToolError", Code: "TOOL_FAILED", Message: ierr.Error()}
		}
		if result != nil || inbox {
			b.schedule()
			if result == nil {
				return agent.TextResult("Progress recorded."), nil
			}
			return agent.ToolResult{Content: []llm.Block{llm.Text(string(jsonText(result)))}}, nil
		}
		b.mu.Lock()
		env = b.env()
		var progressed string
		err = b.transact(func(t *btx) {
			progressed = b.tasks.progress(t, env, call.SessionID, env.ownerOf(call.SessionID), str(args["text"]), args["blocked"] == true)
		})
		b.mu.Unlock()
		b.schedule()
		if err != nil {
			return agent.ToolResult{}, &agent.ToolError{Name: "ToolError", Code: "TOOL_FAILED", Message: err.Error()}
		}
		return agent.ToolResult{Content: []llm.Block{llm.Text(progressed)}}, nil
	}
	b.mu.Unlock()
	b.schedule()
	if err != nil {
		return agent.ToolResult{}, &agent.ToolError{Name: "ToolError", Code: "TOOL_FAILED", Message: err.Error()}
	}
	if result == nil {
		result = object{"error": "The work board is unavailable."}
	}
	return agent.ToolResult{Content: []llm.Block{llm.Text(string(jsonText(result)))}}, nil
}

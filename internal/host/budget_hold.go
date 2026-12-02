// Work held at a usage limit, adapted from Godbot 0.2.71 src/host/bot-budget.js. See
// THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// budgetPrefix marks the replacement of held input when the hold releases it.
const budgetPrefix = "godbot-budget-"

func sourceMap(m turns.Message) object {
	var src object
	if len(m.Source) > 0 {
		_ = json.Unmarshal(m.Source, &src)
	}
	if src == nil {
		src = object{}
	}
	return src
}

// budgetKey names one input across a restart (bot-budget.js keyFor): a schedule's
// occurrence by its content, a relayed exchange by its role and exchange, any
// other message by its own id.
func budgetKey(sessionID string, m turns.Message) string {
	src := sourceMap(m)
	var identity any = m.ID
	switch {
	case str(src["kind"]) == turns.KindSchedule:
		identity = m.Content
	case str(src["kind"]) == turns.KindBot && str(src["exchangeId"]) != "":
		identity = []any{src["role"], src["exchangeId"]}
	}
	sum := sha256.Sum256([]byte(jsStringify([]any{sessionID, src["kind"], identity})))
	return hex.EncodeToString(sum[:])
}

// continuation: what a Bot's agent CLI already said by itself only shows, and a
// reply or report to a request is the end of work already paid for.
func continuation(src object) bool {
	switch str(src["kind"]) {
	case "user-question-reply", "subagent-settled", "agent-message":
		return true
	case turns.KindBot:
		switch str(src["role"]) {
		case "reply", "report":
			_, ok := src["replyTo"].(string)
			return ok
		case "post":
			return yes(src["late"]) || yes(src["progress"]) || yes(src["done"]) || yes(src["failed"])
		case "background":
			return true
		}
	}
	return false
}

// passiveNotice is the scheduler's non-waking change notice.
func passiveNotice(m turns.Message) bool {
	return str(sourceMap(m)["kind"]) == turns.KindSchedule && len(m.Content) > 0 && m.Content[0].Type == llm.BlockText &&
		strings.HasPrefix(m.Content[0].Text, "[SCHEDULE CHANGE]\n")
}

// automated is work nobody is waiting for at the screen.
func automated(src object) bool {
	switch str(src["kind"]) {
	case turns.KindBot, turns.KindSchedule, "goal", "subagent-settled", "agent-message":
		return true
	}
	return false
}

// target is who a session's work is billed to for a limit: a Bot for its own
// sessions, a group for its own session.
func (b *budgets) target(sessionID string) string {
	owner := teamView{b.r}.Owner(sessionID)
	switch owner.Kind {
	case turns.PrivateChat, turns.GroupMember:
		return owner.BotID
	case turns.GroupRoom:
		return owner.RoomID
	}
	return ""
}

func pendingHold(row object) bool {
	status := str(row["status"])
	return status == "held" || status == "releasing"
}

// deferredView is the held work a subject's usage page lists.
func (b *budgets) deferredView(subject string) []any {
	out := []any{}
	for _, row := range b.r.records(deferredCollection) {
		if subject != "profile" && str(row["owner"]) != subject {
			continue
		}
		if !pendingHold(row) && str(row["status"]) != "unknown" {
			continue
		}
		view := object{}
		for _, key := range []string{"id", "owner", "sessionId", "origin", "status", "limit", "resetsAt", "passive"} {
			if value, ok := row[key]; ok {
				view[key] = value
			}
		}
		out = append(out, view)
	}
	return out
}

// preStep holds the first step's input a limit stops (BotBudget.preStep). It
// answers the messages that may enter, and reject when none may.
func (b *budgets) preStep(ctx context.Context, step *turns.Step) (messages []turns.Message, reject bool) {
	if step.Number != 1 || len(step.Messages) == 0 || ctx.Err() != nil {
		return step.Messages, false
	}
	owner := b.target(step.SessionID)
	if owner == "" {
		return step.Messages, false
	}
	allowed := make([]turns.Message, 0, len(step.Messages))
	for _, m := range step.Messages {
		replay := strings.HasPrefix(m.ID, budgetPrefix)
		id := budgetKey(step.SessionID, m)
		if replay {
			id = strings.TrimPrefix(m.ID, budgetPrefix)
		}
		prior := b.r.record(deferredCollection, id)
		// On recovery the original input can come again. Once its replacement was
		// reserved, only the replacement may enter a step.
		if !replay && prior != nil && str(prior["status"]) != "held" {
			continue
		}
		src := sourceMap(m)
		var denied *limitHit
		if !continuation(src) {
			denied = b.refusal(owner, automated(src))
		}
		if denied == nil {
			if !replay && prior != nil {
				_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, object{"status": "sent", "message": nil}) })
			}
			allowed = append(allowed, m)
			continue
		}
		var message any = m
		if prior != nil && prior["message"] != nil {
			message = prior["message"]
		}
		row := object{"id": id, "sessionId": step.SessionID, "owner": owner, "status": "held", "passive": passiveNotice(m), "message": message}
		if kind := str(src["kind"]); kind != "" {
			row["origin"] = kind
		}
		for key, value := range denied.fields() {
			row[key] = value
		}
		_ = b.r.transact(func(t *btx) { t.put(deferredCollection, row) })
		if str(src["role"]) == "room" && b.r.rounds != nil {
			// The round goes on: this member works on it once its budget allows.
			b.r.rounds.WorkingRoomWaiter(str(src["exchangeId"]))
		}
		b.scheduleAt(denied.ResetsAt)
	}
	if len(allowed) == len(step.Messages) {
		return step.Messages, false
	}
	if len(allowed) == 0 {
		return nil, true
	}
	return allowed, false
}

// allowRouting is rt.allowGodbotRouting: choosing the speaker of a group costs
// tokens too, so it waits while the profile or every member is over its limit.
func (b *budgets) allowRouting(members []string) bool {
	if b.refusal("profile", true) != nil {
		return false
	}
	for _, id := range members {
		if b.refusal(id, true) == nil {
			return true
		}
	}
	return false
}

// changed looks at the held work again now.
func (b *budgets) changed() { b.scheduleAt(b.r.now()) }

// scheduleAt wakes the release of held work at a time, unless it wakes sooner.
func (b *budgets) scheduleAt(when int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || (b.timer != nil && b.wakesAt <= when) {
		return
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	b.wakesAt = when
	delay := time.Duration(min(max(0, when-b.r.now()), 0x7fffffff)) * time.Millisecond
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		b.mu.Lock()
		if b.timer == timer {
			b.timer = nil
		}
		if b.closed {
			b.mu.Unlock()
			return
		}
		if b.running {
			b.again = true
			b.mu.Unlock()
			return
		}
		b.running = true
		b.mu.Unlock()
		err := b.drain()
		b.mu.Lock()
		b.running = false
		again := b.again
		b.again = false
		b.mu.Unlock()
		if err != nil {
			b.scheduleAt(b.r.now() + 5000)
		}
		if again {
			b.changed()
		}
	})
	b.timer = timer
}

func (b *budgets) stopped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// drain releases held work whose limit no longer stops it (BotBudget.drain).
func (b *budgets) drain() error {
	ctx := b.r.ctx
	for _, row := range b.r.records(deferredCollection) {
		if !pendingHold(row) {
			continue
		}
		if b.stopped() || ctx.Err() != nil {
			return nil
		}
		id, sessionID := str(row["id"]), str(row["sessionId"])
		if b.target(sessionID) != str(row["owner"]) {
			_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, object{"status": "unknown"}) })
			continue
		}
		var message turns.Message
		if raw, err := json.Marshal(row["message"]); err != nil || json.Unmarshal(raw, &message) != nil {
			_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, object{"status": "unknown"}) })
			continue
		}
		denied := b.refusal(str(row["owner"]), automated(sourceMap(message)))
		if denied != nil && str(row["status"]) == "held" {
			_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, denied.fields()) })
			b.scheduleAt(denied.ResetsAt)
			continue
		}
		if err := b.r.ensureSession(ctx, sessionID); err != nil {
			return err
		}
		current := b.r.record(deferredCollection, id)
		if current == nil || !pendingHold(current) {
			continue
		}
		replayID := budgetPrefix + id
		if str(current["status"]) == "releasing" {
			status := "unknown"
			if b.inserted(sessionID, replayID) {
				status = "sent"
			}
			_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, object{"status": status, "message": nil}) })
			continue
		}
		// A restored inbox might still own the original: the step that claims it
		// settles the hold.
		nextStep, nextTurn, err := b.r.engine.Pending(ctx, sessionID)
		if err == nil && (hasMessage(nextStep, message.ID) || hasMessage(nextTurn, message.ID)) {
			b.scheduleAt(b.r.now() + 1000)
			continue
		}
		_ = b.r.transact(func(t *btx) { t.update(deferredCollection, id, object{"status": "releasing"}) })
		release := message
		release.ID = replayID
		if passiveNotice(message) {
			err = b.r.engine.Inject(ctx, sessionID, release)
		} else {
			err = b.r.engine.Followup(ctx, sessionID, release)
		}
		status := object{"status": "sent", "message": nil}
		if err != nil {
			status = object{"status": "unknown"}
		}
		if b.stopped() {
			return nil
		}
		_ = b.r.transact(func(t *btx) {
			if now := t.get(deferredCollection, id); now != nil && str(now["status"]) == "releasing" {
				t.update(deferredCollection, id, status)
			}
		})
	}
	return nil
}

func hasMessage(list []turns.Message, id string) bool {
	for _, m := range list {
		if m.ID == id {
			return true
		}
	}
	return false
}

// inserted reports a released replacement the session's log already holds.
func (b *budgets) inserted(sessionID, id string) bool {
	events, err := b.r.db.Read(b.r.ctx, sessionID, 0)
	if err != nil {
		return false
	}
	for _, e := range events {
		switch e.Type {
		case session.TypeUserMessage:
			var m struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(e.Data, &m) == nil && m.ID == id {
				return true
			}
		case session.TypeInboxSpliced:
			var splice struct {
				Inserted []struct {
					ID string `json:"id"`
				} `json:"inserted"`
			}
			if json.Unmarshal(e.Data, &splice) == nil {
				for _, m := range splice.Inserted {
					if m.ID == id {
						return true
					}
				}
			}
		}
	}
	return false
}

func (b *budgets) close() {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
}

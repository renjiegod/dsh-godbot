package host

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

func (h *telegramWorkers) runWeixinReaper(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		h.routes.Lock()
		for id, account := range h.weixinAccounts() {
			h.reapWeixinRepliesLocked(ctx, id, account, "", "")
		}
		h.routes.Unlock()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (h *telegramWorkers) weixinAccounts() map[string]string {
	accounts := map[string]string{}
	h.host.read(func(st *teamState) {
		for id, raw := range obj(obj(st.fields["im"])["connections"]) {
			if connection := obj(raw); managedWeixin(connection) {
				accounts[id] = str(obj(connection["account"])["id"])
			}
		}
	})
	return accounts
}

func (h *telegramWorkers) reapWeixinRouteLocked(ctx context.Context, id string) {
	var account string
	h.host.read(func(st *teamState) {
		connection := obj(obj(obj(st.fields["im"])["connections"])[id])
		if managedWeixin(connection) {
			account = str(obj(connection["account"])["id"])
		}
	})
	if account != "" {
		h.reapWeixinRepliesLocked(ctx, id, account, "", "")
	}
}

// Reap stale off-line work independently of a successful provider poll.
func (h *telegramWorkers) reapWeixinRepliesLocked(ctx context.Context, id, account, sessionID, removedRequest string) {
	r := h.host
	rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
	if err != nil {
		r.warn("godbot: private WeChat reply cleanup is pending")
		return
	}
	for _, row := range rows {
		var reply weixinReply
		if err := decode(row.Data, &reply); err != nil || reply.RequestID != row.ID || !validWeixinContextRef(id, reply.TokenRef) {
			r.warn("godbot: private WeChat reply cleanup has an invalid reference")
			continue
		}
		state := ""
		switch {
		case reply.State == "sending":
			state = "unknown"
		case reply.RequestID == removedRequest && reply.SessionID == sessionID:
			state = "canceled"
		case !h.weixinReplyAllowed(id, account, reply):
			state = "revoked"
		default:
			terminal, err := r.weixinOfflineDisposition(ctx, id, reply)
			if err != nil {
				r.warn("godbot: private WeChat queue cleanup is pending")
			} else {
				state = terminal
			}
		}
		if state != "" {
			if err := h.settleWeixinReply(ctx, id, reply, state, ""); err != nil {
				r.warn("godbot: private WeChat reply cleanup is pending")
			}
		}
	}
	r.tryWeixinContextCleanup(ctx, id)
}

// Find the original request before a real queue removal. Rechecking the queue
// after the operation also covers the engine rolling back a failed splice.
func (r *Runtime) queuedWeixinRequest(ctx context.Context, sessionID, itemID string) string {
	nextStep, nextTurn, err := r.engine.Pending(ctx, sessionID)
	if err != nil {
		return ""
	}
	for _, queue := range [][]turns.Message{nextStep, nextTurn} {
		for _, message := range queue {
			if message.ID != itemID {
				continue
			}
			var source turns.Source
			if decode(message.Source, &source) == nil && strings.HasPrefix(source.RPCID, "im:weixin:") {
				return source.RPCID
			}
		}
	}
	return ""
}

func (h *telegramWorkers) removeWeixinQueueReply(ctx context.Context, sessionID, requestID string) {
	h.routes.Lock()
	defer h.routes.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for id, account := range h.weixinAccounts() {
		h.reapWeixinRepliesLocked(ctx, id, account, sessionID, requestID)
	}
}

// After a process stop, use the inbox journal to recover a committed queue
// cancellation. One message's position is enough to prove removal; an edit or
// a steer can reinsert the same RPC request and must not lose its proof.
func weixinCanceledInHistory(events []session.Event, requestID string) bool {
	var target string
	position := -1
	canceled := false
	for _, event := range events {
		switch event.Type {
		case session.TypeUserMessage:
			var message turns.Message
			if decode(event.Data, &message) == nil && imMessageMatchesRequest(message, requestID) {
				return false
			}
		case session.TypeInboxSpliced:
			var change struct {
				Target              string
				Start, RemovedCount int
				Inserted            []turns.Message
				Outcome             string
			}
			if decode(event.Data, &change) != nil || change.Start < 0 || change.RemovedCount < 0 {
				return false
			}
			if position >= 0 && target == change.Target && position >= change.Start {
				if position-change.Start < change.RemovedCount {
					position = -1
					canceled = change.Outcome == "canceled"
				} else {
					position += len(change.Inserted) - change.RemovedCount
				}
			}
			for index, message := range change.Inserted {
				if imMessageMatchesRequest(message, requestID) {
					target, position, canceled = change.Target, change.Start+index, false
				}
			}
		}
	}
	return canceled
}

func (r *Runtime) weixinOfflineDisposition(ctx context.Context, id string, reply weixinReply) (string, error) {
	if _, pending, err := r.home.ReadRecord(ctx, weixinPending(id), reply.RequestID); err != nil || pending {
		return "", err
	}
	var seq int64
	err := r.home.Main.QueryRowContext(ctx, `SELECT seq FROM session_events
		WHERE session_id=? AND seq>=? AND (type=? OR (type=? AND json_extract(line,'$.data.outcome')='canceled'))
		ORDER BY seq LIMIT 1`, reply.SessionID, reply.FromSeq, session.TypeTurnEnd, session.TypeInboxSpliced).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	events, err := r.db.Read(ctx, reply.SessionID, reply.FromSeq)
	if err != nil {
		return "", err
	}
	if text, settled := imPrivateAnswer(events, reply.RequestID, reply.AdmissionHash); settled && text == "" {
		return "no-reply", nil
	}
	if !weixinCanceledInHistory(events, reply.RequestID) {
		return "", nil
	}
	// Pending takes the engine lock, so it cannot inspect the interval between
	// a steer's cancellation splice and its insertion on the next-step queue.
	before, after, err := r.engine.Pending(ctx, reply.SessionID)
	if err != nil {
		return "", err
	}
	for _, queue := range [][]turns.Message{before, after} {
		for _, message := range queue {
			if imMessageMatchesRequest(message, reply.RequestID) {
				return "", nil
			}
		}
	}
	// The reinserted request may have already started by the time Pending
	// returns. Read the complete journal again before releasing its credential.
	events, err = r.db.Read(ctx, reply.SessionID, reply.FromSeq)
	if err == nil && weixinCanceledInHistory(events, reply.RequestID) {
		return "canceled", nil
	}
	return "", err
}

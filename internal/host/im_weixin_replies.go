package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

type weixinReply struct {
	RequestID, Sender, BotID, SessionID, Epoch, Login, TokenRef, State string
	AdmissionHash                                                      string
	FromSeq                                                            int64
	Confirmed, Total                                                   int
	TextHash                                                           string
}

type weixinSendReceipt struct {
	RequestID string `json:"requestId"`
	State     string `json:"state"`
	ClientID  string `json:"clientId,omitempty"`
	Confirmed int    `json:"confirmedParts"`
	Total     int    `json:"totalParts"`
	At        int64  `json:"at"`
}

func weixinReplies(id string) string      { return "weixin-private-replies/" + id }
func weixinSendReceipts(id string) string { return "weixin-private-reply-receipts/" + id }

func (h *telegramWorkers) runWeixinReplies(ctx context.Context, id, account string, client *weixin.Client, wake <-chan struct{}) {
	h.loadWeixinReceipt(ctx, id)
	for ctx.Err() == nil {
		more, err := h.flushWeixinReplies(ctx, id, account, client)
		var retry <-chan time.Time
		var timer *time.Timer
		if err != nil && ctx.Err() == nil {
			h.host.warn("godbot: private WeChat replies are waiting for recovery")
			timer = time.NewTimer(2 * time.Second)
			retry = timer.C
		} else if more {
			continue
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (h *telegramWorkers) flushWeixinReplies(ctx context.Context, id, account string, client *weixin.Client) (bool, error) {
	rows, err := h.host.home.ReadRecords(ctx, weixinReplies(id))
	if err != nil {
		return false, err
	}
	more := false
	for _, row := range rows {
		queued, err := h.flushWeixinReply(ctx, id, account, row.ID, client)
		if err != nil {
			return false, err
		}
		more = more || queued
	}
	return more, nil
}

func (h *telegramWorkers) flushWeixinReply(ctx context.Context, id, account, requestID string, client *weixin.Client) (bool, error) {
	h.routes.Lock()
	defer h.routes.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r := h.host
	raw, found, err := r.home.ReadRecord(ctx, weixinReplies(id), requestID)
	if err != nil || !found {
		return false, err
	}
	var reply weixinReply
	if err := decode(raw, &reply); err != nil || reply.RequestID != requestID || !validWeixinContextRef(id, reply.TokenRef) ||
		reply.FromSeq < 0 || reply.Confirmed < 0 || reply.Total < reply.Confirmed {
		return false, errors.New("invalid WeChat reply")
	}
	switch reply.State {
	case "sending":
		return false, h.settleWeixinReply(ctx, id, reply, "unknown", "")
	case "queued", "failed":
	default:
		return false, errors.New("invalid WeChat reply state")
	}
	if !h.weixinReplyAllowed(id, account, reply) {
		return false, h.settleWeixinReply(ctx, id, reply, "revoked", "")
	}
	if reply.State == "failed" {
		return false, nil
	}
	events, err := r.db.Read(ctx, reply.SessionID, reply.FromSeq)
	if errors.Is(err, session.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	text, finished := imPrivateAnswer(events, requestID, reply.AdmissionHash)
	if !finished {
		return false, nil
	}
	if text == "" {
		return false, h.settleWeixinReply(ctx, id, reply, "no-reply", "")
	}
	if !r.managedSecretVault() {
		return false, errWeixinConfiguration
	}
	token, found, err := r.cfg.Vault.Get(reply.TokenRef)
	if err != nil {
		return false, err
	}
	if !found || token == "" {
		return false, h.settleWeixinReply(ctx, id, reply, "context-unavailable", "")
	}
	text = strings.ReplaceAll(r.redactStored(text), token, "[redacted]")
	parts := weixin.TextParts(text)
	digest := sha256.Sum256(mustJSON(parts))
	textHash := hex.EncodeToString(digest[:])
	if len(parts) == 0 || reply.Confirmed >= len(parts) || reply.TextHash != "" && reply.TextHash != textHash {
		return false, h.settleWeixinReply(ctx, id, reply, "changed", "")
	}

	clientDigest := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", requestID, reply.Confirmed)))
	clientID := "godbot-" + hex.EncodeToString(clientDigest[:8])
	sending := reply
	sending.State, sending.Total, sending.TextHash = "sending", len(parts), textHash
	allowed, claimed, err := r.claimWeixinReply(ctx, id, account, raw, sending)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, h.settleWeixinReply(ctx, id, reply, "revoked", "")
	}
	if !claimed {
		return false, nil
	}
	reply = sending

	outcome := client.SendText(ctx, reply.Sender, token, clientID, parts[reply.Confirmed])
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if outcome != weixin.SendConfirmed {
		return false, h.settleWeixinReply(saveCtx, id, reply, string(outcome), "")
	}
	reply.Confirmed++
	if reply.Confirmed == reply.Total {
		return false, h.settleWeixinReply(saveCtx, id, reply, "sent", clientID)
	}
	err = r.home.WriteDurable(saveCtx, func(tx *store.WriteTx) error {
		if ok, err := matchingWeixinReply(tx, id, reply); err != nil || !ok {
			return err
		}
		reply.State = "queued"
		return tx.PutRecord(weixinReplies(id), requestID, mustJSON(reply))
	})
	return err == nil, err
}

// Serialize the final eligibility check and sending claim with roster changes.
// The host lock ends before the provider request.
func (r *Runtime) claimWeixinReply(ctx context.Context, id, account string, previous []byte, reply weixinReply) (allowed, claimed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !weixinReplyAllowed(r.st, id, account, reply) {
		return false, false, nil
	}
	err = r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		latest, exists, err := tx.Record(weixinReplies(id), reply.RequestID)
		if err != nil || !exists || !bytes.Equal(latest, previous) {
			return err
		}
		claimed = true
		return tx.PutRecord(weixinReplies(id), reply.RequestID, mustJSON(reply))
	})
	return true, claimed && err == nil, err
}

func (h *telegramWorkers) weixinReplyAllowed(id, account string, reply weixinReply) bool {
	var allowed bool
	h.host.read(func(st *teamState) {
		allowed = weixinReplyAllowed(st, id, account, reply)
	})
	return allowed
}

func weixinReplyAllowed(st *teamState, id, account string, reply weixinReply) bool {
	bot, _, epoch := weixinRoute(st, id, account, reply.Sender)
	connection := obj(obj(obj(st.fields["im"])["connections"])[id])
	owner := st.idx.owners[reply.SessionID]
	return epoch != "" && epoch == reply.Epoch && bot == reply.BotID && st.bot(bot) != nil &&
		owner.Kind == turns.PrivateChat && owner.BotID == bot && connection["weixinLogin"] == reply.Login
}

func matchingWeixinReply(tx *store.WriteTx, id string, expected weixinReply) (bool, error) {
	raw, found, err := tx.Record(weixinReplies(id), expected.RequestID)
	if err != nil || !found {
		return false, err
	}
	var current weixinReply
	if err := decode(raw, &current); err != nil {
		return false, err
	}
	return current.State == expected.State && current.TokenRef == expected.TokenRef, nil
}

func (h *telegramWorkers) settleWeixinReply(ctx context.Context, id string, reply weixinReply, state, clientID string) error {
	r := h.host
	receipt := weixinSendReceipt{RequestID: reply.RequestID, State: state, ClientID: clientID,
		Confirmed: reply.Confirmed, Total: reply.Total, At: r.now()}
	saved := false
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		if ok, err := matchingWeixinReply(tx, id, reply); err != nil || !ok {
			return err
		}
		if err := tx.PutRecord(weixinSendReceipts(id), reply.Sender, mustJSON(receipt)); err != nil {
			return err
		}
		saved = true
		if state == "failed" {
			reply.State = state
			return tx.PutRecord(weixinReplies(id), reply.RequestID, mustJSON(reply))
		}
		if err := tx.PutRecord(weixinContextMarkers, reply.TokenRef, mustJSON(id)); err != nil {
			return err
		}
		return tx.DeleteRecord(weixinReplies(id), reply.RequestID)
	}); err != nil {
		return err
	}
	if saved {
		h.storeWeixinReceipt(ctx, id, receipt)
		if state != "failed" {
			r.tryWeixinContextCleanup(ctx, id)
		}
	}
	return nil
}

func (h *telegramWorkers) retryWeixinReplies(ctx context.Context, id string) error {
	return h.host.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		rows, err := tx.Records(weixinReplies(id))
		if err != nil {
			return err
		}
		for _, row := range rows {
			var reply weixinReply
			if err := decode(row.Data, &reply); err != nil || reply.RequestID != row.ID {
				return errors.New("invalid WeChat reply")
			}
			if reply.State == "failed" {
				reply.State = "queued"
				if err := tx.PutRecord(weixinReplies(id), reply.RequestID, mustJSON(reply)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (h *telegramWorkers) loadWeixinReceipt(ctx context.Context, id string) {
	rows, err := h.host.home.ReadRecords(ctx, weixinSendReceipts(id))
	if err != nil {
		return
	}
	var latest weixinSendReceipt
	for _, row := range rows {
		var receipt weixinSendReceipt
		if decode(row.Data, &receipt) == nil && receipt.At >= latest.At {
			latest = receipt
		}
	}
	if latest.RequestID != "" {
		h.storeWeixinReceipt(ctx, id, latest)
	}
}

func (h *telegramWorkers) storeWeixinReceipt(ctx context.Context, id string, receipt weixinSendReceipt) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status, ok := h.statuses[id]; ok && !h.closed && ctx.Err() == nil {
		status.WeixinReply = &receipt
		h.statuses[id] = status
		h.host.liveChanged()
	}
}

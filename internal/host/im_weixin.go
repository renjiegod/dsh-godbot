package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

const weixinCursors = "weixin-cursors"

//lint:ignore ST1005 displayed directly in the WeChat connection status
var errWeixinConfiguration = errors.New("The WeChat Bot credential is unavailable.")

func managedWeixin(connection object) bool {
	id := str(connection["id"])
	return imConnectionID.MatchString(id) && connection["platform"] == "weixin" && yes(connection["weixinPolling"]) &&
		weixinLoginID.MatchString(str(connection["weixinLogin"])) && weixin.ValidID(str(obj(connection["account"])["id"])) &&
		weixin.AllowedOrigin(str(obj(connection["settings"])["baseUrl"])) &&
		obj(connection["secrets"])["token"] == imSecretName(id, "weixin", "TOKEN")
}

func activeWeixin(connection object) bool {
	return yes(connection["enabled"]) && managedWeixin(connection)
}

func (h *telegramWorkers) weixinConnection(id string) (*weixin.Client, string, error) {
	r := h.host
	var connection object
	r.read(func(st *teamState) { connection = obj(obj(obj(st.fields["im"])["connections"])[id]) })
	if !activeWeixin(connection) || !r.managedSecretVault() {
		return nil, "", errWeixinConfiguration
	}
	name := imSecretName(id, "weixin", "TOKEN")
	entries, values := r.storedSecrets()
	if !slices.ContainsFunc(entries, func(entry secrets.Entry) bool {
		return entry.Name == name && entry.Purpose == "WeChat IM bot" && !entry.Scope.All &&
			len(entry.Scope.Bots) == 0 && teamVaultRef(name, entry.VaultItem)
	}) {
		return nil, "", errWeixinConfiguration
	}
	client, err := weixin.New(r.cfg.weixinTransport).Session(str(obj(connection["settings"])["baseUrl"]), values[name])
	if err != nil {
		return nil, "", errWeixinConfiguration
	}
	return client, str(obj(connection["account"])["id"]), nil
}

func (h *telegramWorkers) runWeixin(ctx context.Context, id string, replies <-chan struct{}) {
	delay := time.Second
	for ctx.Err() == nil {
		h.setStatus(ctx, id, "connecting", "")
		err := h.pollWeixin(ctx, id, replies)
		if ctx.Err() != nil {
			return
		}
		detail := "WeChat could not finish polling or recording messages."
		for _, safe := range []error{weixin.ErrExpired, weixin.ErrToken, weixin.ErrLimited, weixin.ErrNetwork, weixin.ErrResponse, errWeixinConfiguration} {
			if errors.Is(err, safe) {
				detail = safe.Error()
				break
			}
		}
		h.setStatus(ctx, id, "error", detail)
		if errors.Is(err, weixin.ErrExpired) || errors.Is(err, weixin.ErrToken) || errors.Is(err, errWeixinConfiguration) {
			<-ctx.Done()
			return
		}
		wait := delay
		if errors.Is(err, weixin.ErrLimited) {
			wait = 30 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func (h *telegramWorkers) pollWeixin(ctx context.Context, id string, replies <-chan struct{}) error {
	client, account, err := h.weixinConnection(id)
	if err != nil {
		return err
	}
	if err := client.NotifyStart(ctx); err != nil {
		return err
	}
	if err := h.applyWeixinBatch(ctx, id, account, "", weixin.Batch{}); err != nil {
		return err
	}
	cursor, err := loadWeixinCursor(h.host.home.ReadRecord(ctx, weixinCursors, id))
	if err != nil {
		return err
	}
	replyCtx, stopReplies := context.WithCancel(ctx)
	var replyDone chan struct{}
	defer func() {
		stopReplies()
		if replyDone != nil {
			<-replyDone
		}
	}()
	for ctx.Err() == nil {
		batch, err := client.Poll(ctx, cursor)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return err
		}
		if err := h.applyWeixinBatch(ctx, id, account, cursor, batch); err != nil {
			return err
		}
		if batch.Cursor != nil {
			cursor = *batch.Cursor
		}
		h.setStatus(ctx, id, "ready", "")
		if replyDone == nil {
			replyDone = make(chan struct{})
			go func() {
				defer close(replyDone)
				h.runWeixinReplies(replyCtx, id, account, client, replies)
			}()
		} else {
			h.signalReplies()
		}
	}
	return ctx.Err()
}

func weixinPending(id string) string { return "weixin-pending/" + id }
func weixinSeen(id string) string    { return "weixin-seen/" + id }

func clearWeixinInbox(tx *store.WriteTx, id string) error {
	if err := tx.DeleteRecord(weixinCursors, id); err != nil {
		return err
	}
	for _, collection := range []string{weixinPending(id), weixinSeen(id), weixinReplies(id), weixinSendReceipts(id)} {
		if err := tx.DeleteRecordCollection(collection); err != nil {
			return err
		}
	}
	return nil
}

func loadWeixinCursor(raw json.RawMessage, found bool, err error) (string, error) {
	if err != nil || !found {
		return "", err
	}
	var cursor string
	err = json.Unmarshal(raw, &cursor)
	return cursor, err
}

type weixinDelivery struct {
	Sender, BotID, SessionID, Epoch, Text string
}

func (h *telegramWorkers) applyWeixinBatch(ctx context.Context, id, account, cursor string, batch weixin.Batch) error {
	h.routes.Lock()
	defer h.routes.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if batch.Cursor != nil || len(batch.Messages) > 0 {
		if err := h.stageWeixin(ctx, id, account, cursor, batch); err != nil {
			return err
		}
	}
	return h.dispatchWeixin(ctx, id, account)
}

func weixinRoute(st *teamState, id, account, sender string) (botID, sessionID, epoch string) {
	connection := obj(obj(obj(st.fields["im"])["connections"])[id])
	if !activeWeixin(connection) || obj(connection["account"])["id"] != account ||
		!slices.ContainsFunc(listOf(connection["paired"]), func(value any) bool { return str(obj(value)["id"]) == sender }) {
		return "", "", ""
	}
	chat := obj(obj(connection["chats"])[sender])
	if chat["kind"] != "direct" {
		return "", "", ""
	}
	botID = str(connection["botId"])
	if target := obj(chat["target"]); target != nil {
		botID = str(target["botId"])
		if target["roomId"] != nil {
			return "", "", ""
		}
	}
	sessionID = currentPart(st.bot(botID))
	owner := st.idx.owners[sessionID]
	if owner.Kind != turns.PrivateChat || owner.BotID != botID {
		return "", "", ""
	}
	return botID, sessionID, str(connection["weixinRouteEpoch"])
}

type weixinStagedMessage struct {
	ID       string
	Delivery weixinDelivery
	Reply    *weixinReply
}

func (h *telegramWorkers) stageWeixin(ctx context.Context, id, account, cursor string, batch weixin.Batch) error {
	r := h.host
	redactStored := r.storedSecretRedactor()
	var replacements []string
	for _, msg := range batch.Messages {
		if msg.ContextToken != "" {
			replacements = append(replacements, msg.ContextToken, "[redacted]")
		}
	}
	contextRedactor := strings.NewReplacer(replacements...)
	redact := func(text string) string { return contextRedactor.Replace(redactStored(text)) }
	if batch.Cursor != nil && redact(*batch.Cursor) != *batch.Cursor {
		return weixin.ErrResponse
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	connection := obj(obj(obj(r.st.fields["im"])["connections"])[id])
	if !activeWeixin(connection) || obj(connection["account"])["id"] != account {
		return errWeixinConfiguration
	}

	var staged []weixinStagedMessage
	tokens := map[string]string{}
	requests := map[string]bool{}
	for _, message := range batch.Messages {
		if message.Recipient != "" && message.Recipient != account {
			continue
		}
		botID, part, epoch := weixinRoute(r.st, id, account, message.Sender)
		if epoch == "" {
			continue
		}
		hash := sha256.Sum256(mustJSON([]string{id, account, message.Sender, message.ID}))
		requestID := "im:weixin:" + hex.EncodeToString(hash[:])
		if requests[requestID] {
			continue
		}
		requests[requestID] = true
		if _, seen, err := r.home.ReadRecord(ctx, weixinSeen(id), requestID); err != nil {
			return err
		} else if seen {
			continue
		}
		item := weixinStagedMessage{ID: requestID, Delivery: weixinDelivery{
			Sender: message.Sender, BotID: botID, SessionID: part, Epoch: epoch, Text: redact(message.Text),
		}}
		if message.ContextToken != "" {
			var from int64
			if err := r.home.Main.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq)+1,0) FROM session_events WHERE session_id=?", part).Scan(&from); err != nil {
				return err
			}
			tokenRef := newWeixinContextRef(id)
			tokens[tokenRef] = message.ContextToken
			item.Reply = &weixinReply{RequestID: requestID, Sender: message.Sender, BotID: botID, SessionID: part,
				Epoch: epoch, Login: str(connection["weixinLogin"]), TokenRef: tokenRef, State: "queued", FromSeq: from,
				AdmissionHash: imBlockDigest([]llm.Block{llm.Text(item.Delivery.Text)})}
		}
		staged = append(staged, item)
	}
	if len(tokens) > 0 {
		defer r.tryWeixinContextCleanup(ctx, id)
		if err := r.stageWeixinContexts(ctx, id, tokens); err != nil {
			return err
		}
	}
	return r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		current, err := loadWeixinCursor(tx.Record(weixinCursors, id))
		if err != nil {
			return err
		}
		if current != cursor {
			return errors.New("WeChat cursor changed during polling")
		}
		for _, item := range staged {
			if _, seen, err := tx.Record(weixinSeen(id), item.ID); err != nil {
				return err
			} else if seen {
				continue
			}
			if err := tx.PutRecord(weixinPending(id), item.ID, mustJSON(item.Delivery)); err != nil {
				return err
			}
			if err := tx.PutRecord(weixinSeen(id), item.ID, json.RawMessage("true")); err != nil {
				return err
			}
			if item.Reply != nil {
				if err := tx.PutRecord(weixinReplies(id), item.ID, mustJSON(item.Reply)); err != nil {
					return err
				}
				if err := tx.DeleteRecord(weixinContextMarkers, item.Reply.TokenRef); err != nil {
					return err
				}
			}
		}
		if batch.Cursor != nil && *batch.Cursor != cursor {
			return tx.PutRecord(weixinCursors, id, mustJSON(*batch.Cursor))
		}
		return nil
	})
}

func (h *telegramWorkers) dispatchWeixin(ctx context.Context, id, account string) error {
	r := h.host
	rows, err := r.home.ReadRecords(ctx, weixinPending(id))
	if err != nil {
		return err
	}
	for _, row := range rows {
		var delivery weixinDelivery
		if err := json.Unmarshal(row.Data, &delivery); err != nil {
			return err
		}
		var allowed bool
		r.read(func(st *teamState) {
			bot, _, epoch := weixinRoute(st, id, account, delivery.Sender)
			owner := st.idx.owners[delivery.SessionID]
			allowed = epoch != "" && epoch == delivery.Epoch && bot == delivery.BotID &&
				owner.Kind == turns.PrivateChat && owner.BotID == delivery.BotID
		})
		if allowed {
			if err := r.ensureSession(ctx, delivery.SessionID); err != nil {
				return err
			}
			if err := r.engine.Prompt(ctx, turns.PromptRequest{RequestID: row.ID, SessionID: delivery.SessionID,
				Mode: turns.ModeQueue, Content: []llm.Block{llm.Text(delivery.Text)}}); err != nil {
				return err
			}
		}
		if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			return tx.DeleteRecord(weixinPending(id), row.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

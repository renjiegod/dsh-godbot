package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

type telegramReplyBinding struct {
	Epoch string
	Grant string
}

func telegramReplyConsent(connection object, sender string) telegramReplyBinding {
	if !activeTelegram(connection) {
		return telegramReplyBinding{}
	}
	return telegramReplyBinding{Epoch: str(connection["telegramRouteEpoch"]), Grant: str(obj(connection["telegramReplyGrants"])[sender])}
}

type telegramReplyLink struct {
	SessionID     string
	Receipt       telegram.Receipt
	Binding       telegramReplyBinding
	FromSeq       int64
	AdmissionHash string
	State         string
	RetryAt       int64
	Welcome       *telegramPairWelcome `json:",omitempty"`
}

type telegramPairWelcome struct {
	ID      string
	ChatID  string
	Account string
	Text    string
}

func (link telegramReplyLink) delivery() (id, sender, chat string) {
	if welcome := link.Welcome; welcome != nil {
		return welcome.ID, welcome.ChatID, welcome.ChatID
	}
	return link.Receipt.RequestID, link.Receipt.SenderID, link.Receipt.ChatKey
}

// telegramWelcomeLocked is called while saving an owner-approved direct pairing.
func (r *Runtime) telegramWelcomeLocked(connection object, sender string) telegramReplyLink {
	chat := obj(obj(connection["chats"])[sender])
	target := obj(chat["target"])
	botID := str(connection["botId"])
	if target != nil {
		botID = str(target["botId"])
	}
	text := "This IM bot is not bound to a Bot yet; pick one in Godbot Settings → IM."
	if name := str(r.st.bot(botID)["name"]); name != "" {
		text = "Connected — you can talk to " + name + " now."
	}
	return telegramReplyLink{
		Binding: telegramReplyConsent(connection, sender),
		State:   "queued",
		Welcome: &telegramPairWelcome{
			ID:      "im:telegram:welcome:" + uuid.NewString(),
			ChatID:  sender,
			Account: str(obj(connection["account"])["id"]),
			Text:    text,
		},
	}
}

type telegramSendReceipt struct {
	RequestID string `json:"requestId"`
	State     string `json:"state"`
	MessageID int64  `json:"messageId,omitempty"`
	At        int64  `json:"at"`
}

func telegramOutboxRecords(id string) string { return "telegram-direct-outbox/" + id }
func telegramSendReceipts(id string) string  { return "telegram-direct-send-receipts/" + id }

// signalReplies is called under the turn engine lock. Workers read the durable
// session themselves, so an overwritten wake or a restart cannot lose a reply.
func (h *telegramWorkers) signalReplies() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, worker := range h.workers {
		notifyTelegramReplies(worker)
	}
}

func notifyTelegramReplies(worker *telegramWorker) {
	select {
	case worker.replies <- struct{}{}:
	default:
	}
}

func (h *telegramWorkers) runReplies(ctx context.Context, id string, inbox *telegram.Inbox, client *telegram.Client, wake <-chan struct{}) {
	if err := h.loadReplyReceipt(ctx, id); err != nil && ctx.Err() == nil {
		h.host.warn("godbot: Telegram reply status is waiting for recovery")
	}
	for ctx.Err() == nil {
		var retry <-chan time.Time
		var timer *time.Timer
		if err := h.flushReplies(ctx, id, inbox, client); err != nil && ctx.Err() == nil {
			h.host.warn("godbot: Telegram private replies are waiting for recovery")
			timer = time.NewTimer(2 * time.Second)
			retry = timer.C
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

func (h *telegramWorkers) flushReplies(ctx context.Context, id string, inbox *telegram.Inbox, client *telegram.Client) error {
	rows, err := h.host.home.ReadRecords(ctx, telegramOutboxRecords(id))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := h.flushReply(ctx, id, row.ID, inbox, client); err != nil {
			return err
		}
	}
	return nil
}

func (h *telegramWorkers) flushReply(ctx context.Context, id, requestID string, inbox *telegram.Inbox, client *telegram.Client) error {
	h.routes.Lock()
	defer h.routes.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A retry request can change a failed record after this scan reads it.
	current, found, err := h.host.home.ReadRecord(ctx, telegramOutboxRecords(id), requestID)
	if err != nil || !found {
		return err
	}
	var link telegramReplyLink
	if err := json.Unmarshal(current, &link); err != nil {
		return telegram.ErrInvalid
	}
	linkID, _, chat := link.delivery()
	if linkID != requestID {
		return telegram.ErrInvalid
	}
	if link.State == "sending" {
		// An interruption after the claim and before a recorded result leaves
		// the provider effect unknown. Discard the retryable link permanently.
		return h.finishReply(ctx, id, link, "unknown", 0)
	}
	allowed, err := h.replyBound(ctx, id, link, inbox)
	if err != nil {
		return err
	}
	if !allowed {
		return h.finishReply(ctx, id, link, "revoked", 0)
	}
	if link.State == "failed" {
		return nil
	}
	text, settled, err := h.replyText(ctx, link)
	if err != nil || !settled {
		return err
	}
	if text == "" {
		return h.finishReply(ctx, id, link, "no-reply", 0)
	}
	text = h.host.redactStored(text)
	if utf16Length(text) > 4096 {
		return h.finishReply(ctx, id, link, "too-long", 0)
	}

	link.State = "sending"
	claimed := false
	if err := h.host.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		latest, exists, err := tx.Record(telegramOutboxRecords(id), requestID)
		if err != nil || !exists || !bytes.Equal(latest, current) {
			return err
		}
		claimed = true
		return tx.PutRecord(telegramOutboxRecords(id), requestID, mustJSON(link))
	}); err != nil || !claimed {
		return err
	}
	sendCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	messageID, err := client.SendText(sendCtx, chat, text, nil)
	cancel()
	state := "sent"
	if err != nil {
		state = "unknown"
		var fault *telegram.APIError
		// Only a definitive provider refusal can be retried. Transport and
		// malformed acknowledgements cannot prove that no send occurred.
		if errors.As(err, &fault) && fault.Rejected {
			state = "failed"
			seconds := min(fault.RetryAfter, int64(86_400))
			link.RetryAt = h.host.now() + seconds*1000
		}
	}
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelSave()
	return h.finishReply(saveCtx, id, link, state, messageID)
}

func (h *telegramWorkers) replyText(ctx context.Context, link telegramReplyLink) (string, bool, error) {
	if link.Welcome != nil {
		return link.Welcome.Text, true, nil
	}
	events, err := h.host.db.Read(ctx, link.SessionID, link.FromSeq)
	if errors.Is(err, session.ErrNotFound) {
		// The ingress claim and the new Bot part may be committed separately.
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	requestID := link.Receipt.RequestID
	admittedHash := link.AdmissionHash
	if admittedHash == "" {
		admittedHash = originalIMInputDigest(events, requestID)
		if admittedHash == "" {
			// A legacy link may still be waiting for the original queue
			// append. Keep it instead of treating edited text as authority.
			return "", false, nil
		}
	}
	text, settled := imPrivateAnswer(events, requestID, admittedHash)
	return text, settled, nil
}

func (h *telegramWorkers) replyBound(ctx context.Context, id string, link telegramReplyLink, inbox *telegram.Inbox) (bool, error) {
	_, sender, chat := link.delivery()
	var allowed bool
	h.host.read(func(st *teamState) {
		connection := obj(obj(obj(st.fields["im"])["connections"])[id])
		current := telegramReplyConsent(connection, sender)
		allowed = current.Epoch != "" && current.Grant != "" && current == link.Binding
		if allowed && link.Welcome != nil {
			allowed = link.Welcome.Account == str(obj(connection["account"])["id"]) &&
				str(obj(obj(connection["chats"])[chat])["kind"]) == "direct" &&
				slices.ContainsFunc(listOf(connection["paired"]), func(entry any) bool {
					return str(obj(entry)["id"]) == sender
				})
		}
	})
	if !allowed || link.Welcome != nil {
		return allowed, nil
	}
	owner := (teamView{h.host}).Owner(link.SessionID)
	if owner.Kind != turns.PrivateChat || owner.BotID != link.Receipt.Target.BotID {
		return false, nil
	}
	return inbox.Bound(ctx, link.Receipt)
}

func (h *telegramWorkers) finishReply(ctx context.Context, id string, link telegramReplyLink, state string, messageID int64) error {
	requestID, _, chat := link.delivery()
	row := telegramSendReceipt{RequestID: requestID, State: state, MessageID: messageID, At: h.host.now()}
	saved := false
	if err := h.host.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		raw, found, err := tx.Record(telegramOutboxRecords(id), row.RequestID)
		if err != nil || !found {
			return err
		}
		var stored telegramReplyLink
		if err := json.Unmarshal(raw, &stored); err != nil {
			return err
		}
		if stored.State != link.State || stored.Binding != link.Binding {
			return nil
		}
		if err := tx.PutRecord(telegramSendReceipts(id), chat, mustJSON(row)); err != nil {
			return err
		}
		saved = true
		if state == "failed" {
			link.State = state
			return tx.PutRecord(telegramOutboxRecords(id), row.RequestID, mustJSON(link))
		}
		return tx.DeleteRecord(telegramOutboxRecords(id), row.RequestID)
	}); err != nil {
		return err
	}
	if saved {
		h.setReplyReceipt(ctx, id, row)
	}
	return nil
}

func (h *telegramWorkers) loadReplyReceipt(ctx context.Context, id string) error {
	rows, err := h.host.home.ReadRecords(ctx, telegramSendReceipts(id))
	if err != nil {
		return err
	}
	var last telegramSendReceipt
	for _, row := range rows {
		var receipt telegramSendReceipt
		if err := json.Unmarshal(row.Data, &receipt); err != nil {
			return err
		}
		if receipt.At >= last.At {
			last = receipt
		}
	}
	if last.RequestID != "" {
		h.setReplyReceipt(ctx, id, last)
	}
	return nil
}

func (h *telegramWorkers) setReplyReceipt(ctx context.Context, id string, receipt telegramSendReceipt) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if status, ok := h.statuses[id]; ok && !h.closed && ctx.Err() == nil {
		status.LastReply = &receipt
		h.statuses[id] = status
		h.host.liveChanged()
	}
}

// retryFailedReplies runs under routes. It cannot reset an unconfirmed send.
func (h *telegramWorkers) retryFailedReplies(ctx context.Context, id string) error {
	return h.host.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		rows, err := tx.Records(telegramOutboxRecords(id))
		if err != nil {
			return err
		}
		for _, row := range rows {
			var link telegramReplyLink
			if err := json.Unmarshal(row.Data, &link); err != nil {
				return telegram.ErrInvalid
			}
			linkID, _, _ := link.delivery()
			if linkID != row.ID {
				return telegram.ErrInvalid
			}
			if link.State == "failed" && link.RetryAt <= h.host.now() {
				link.State = "queued"
				if err := tx.PutRecord(telegramOutboxRecords(id), row.ID, mustJSON(link)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func imBlockDigest(content []llm.Block) string {
	digest := sha256.Sum256(mustJSON(content))
	return hex.EncodeToString(digest[:])
}

// originalIMInputDigest answers legacy reply links without their own hash.
// The engine durably appends the original prompt before starting its turn.
// Replacement and movement events never establish the original admission.
func originalIMInputDigest(events []session.Event, requestID string) string {
	for _, event := range events {
		switch event.Type {
		case session.TypeUserMessage:
			var message turns.Message
			if decode(event.Data, &message) == nil && imMessageMatchesRequest(message, requestID) {
				return ""
			}
		case session.TypeInboxSpliced:
			var splice struct {
				Inserted     []turns.Message
				RemovedCount int
				Outcome      string
				Target       string
			}
			if decode(event.Data, &splice) != nil {
				return ""
			}
			for _, message := range splice.Inserted {
				if imMessageMatchesRequest(message, requestID) {
					if splice.RemovedCount != 0 || splice.Outcome != "" ||
						(splice.Target != "next-turn" && splice.Target != "nextTurn") {
						return ""
					}
					return imBlockDigest(message.Content)
				}
			}
		}
	}
	return ""
}

func imMessageMatchesRequest(message turns.Message, requestID string) bool {
	var source turns.Source
	return decode(message.Source, &source) == nil && source.Kind == turns.KindUser && source.RPCID == requestID
}

// imPrivateAnswer accepts only a completed turn that read the exact admitted
// input. The queue editor can keep a request ID while replacing its content.
func imPrivateAnswer(events []session.Event, requestID, admittedHash string) (string, bool) {
	var turn int64
	var ours, foreign bool
	var answer string
	for _, event := range events {
		switch event.Type {
		case session.TypeTurnStart:
			turn, ours, foreign, answer = eventTurn(event), false, false, ""
		case session.TypeUserMessage:
			if turn == 0 {
				continue
			}
			var data struct {
				Source  turns.Source `json:"source"`
				Content []llm.Block  `json:"content"`
			}
			if json.Unmarshal(event.Data, &data) != nil {
				foreign = true
				continue
			}
			switch {
			case data.Source.Kind == turns.KindRuntimeContext:
				// The engine records its own context blocks as user events.
			case data.Source.Kind == turns.KindUser && data.Source.RPCID == requestID:
				ours = true
				foreign = foreign || admittedHash == "" || imBlockDigest(data.Content) != admittedHash
			default:
				foreign = true
			}
		case session.TypeAssistantMessage:
			if !ours || foreign || turn != eventTurn(event) {
				continue
			}
			var data struct {
				Message     messageEvent `json:"message"`
				Interrupted bool         `json:"interrupted"`
			}
			if json.Unmarshal(event.Data, &data) != nil || data.Interrupted {
				continue
			}
			var parts []string
			for _, block := range data.Message.Content {
				if block.Type == llm.BlockText && strings.TrimSpace(block.Text) != "" {
					parts = append(parts, block.Text)
				}
			}
			answer = strings.TrimSpace(strings.Join(parts, "\n"))
		case session.TypeTurnEnd:
			var end struct {
				Reason turns.EndReason `json:"reason"`
			}
			if ours && turn == eventTurn(event) {
				if foreign || json.Unmarshal(event.Data, &end) != nil || end.Reason.Kind != turns.EndCompleted || answer == turns.HandoffAck {
					answer = ""
				}
				return answer, true
			}
			turn = 0
		}
	}
	return "", false
}

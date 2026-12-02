package host

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

type telegramDelivery struct {
	Receipt   telegram.Receipt
	SessionID string
}

func telegramDeliveryRecords(id string) string { return "telegram-direct-deliveries/" + id }

func (h *telegramWorkers) deliver(ctx context.Context, id string, inbox *telegram.Inbox) error {
	h.routes.Lock()
	defer h.routes.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.publishPairCandidates(ctx, id, inbox); err != nil {
		return err
	}
	if err := h.stageDirect(ctx, id, inbox); err != nil {
		return err
	}
	return h.dispatchDirect(ctx, id, inbox)
}

func (h *telegramWorkers) publishPairCandidates(ctx context.Context, id string, inbox *telegram.Inbox) error {
	candidates, err := inbox.PairCandidates(ctx)
	if err != nil || len(candidates) == 0 {
		return err
	}
	r := h.host
	r.mu.Lock()
	defer r.mu.Unlock()
	im := obj(r.st.fields["im"])
	connection := obj(obj(im["connections"])[id])
	if !activeTelegram(connection) {
		return telegram.ErrRoutingUnavailable
	}
	requests := listOf(connection["requests"])
	paired := listOf(connection["paired"])
	initialLen := len(requests)
	seen := func(rows []any, id string) bool {
		return slices.ContainsFunc(rows, func(row any) bool { return str(obj(row)["id"]) == id })
	}
	for _, candidate := range candidates {
		sender, chat := candidate.Sender, candidate.Chat
		if chat.Kind != "direct" || chat.Key != sender.ID || seen(requests, sender.ID) || seen(paired, sender.ID) || len(requests) >= 100 {
			continue
		}
		if len(requests) == initialLen {
			requests = slices.Clone(requests)
		}
		requests = append(requests, object{"id": sender.ID, "name": sender.Name, "chatKey": chat.Key,
			"chatKind": chat.Kind, "at": r.now()})
	}
	var next object
	if len(requests) != initialLen {
		updated := maps.Clone(connection)
		updated["requests"] = requests
		next = withIMConnection(im, id, updated)
	}
	var revision int64
	if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		for _, candidate := range candidates {
			if err := inbox.ClearPairCandidate(tx, candidate.Sender.ID); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		if err := tx.SetField("im", mustJSON(next)); err != nil {
			return err
		}
		var err error
		revision, err = tx.BumpRevision()
		return err
	}); err != nil {
		return err
	}
	if next != nil {
		r.st.fields["im"], r.st.revision = next, revision
		delete(r.st.dirtyFields, "im")
		r.announceTeamSaved()
	}
	return nil
}

func (h *telegramWorkers) stageDirect(ctx context.Context, id string, inbox *telegram.Inbox) error {
	pending, err := inbox.Pending(ctx)
	if err != nil {
		return err
	}
	r := h.host
	for _, entry := range pending {
		r.mu.Lock()
		part := currentPart(r.st.bot(entry.Target.BotID))
		im := obj(r.st.fields["im"])
		connection := obj(obj(im["connections"])[id])
		binding := telegramReplyConsent(connection, entry.SenderID)
		if binding.Epoch != entry.ReplyEpoch || binding.Grant != entry.ReplyGrant {
			binding = telegramReplyBinding{}
		}
		var fromSeq int64
		if binding.Epoch != "" && binding.Grant != "" {
			if err := r.home.Main.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq)+1,0) FROM session_events WHERE session_id=?", part).Scan(&fromSeq); err != nil {
				r.mu.Unlock()
				return err
			}
		}
		_, err := inbox.AdmitDirect(ctx, entry.RequestID, func(tx *store.WriteTx, receipt telegram.Receipt) error {
			owner := r.st.idx.owners[part]
			if receipt.ChatKind != "direct" || receipt.ChatKey != receipt.SenderID || receipt.Target.RoomID != "" ||
				owner.Kind != turns.PrivateChat || owner.BotID != receipt.Target.BotID {
				return refused("The Telegram private Bot conversation is unavailable.")
			}
			if err := tx.PutRecord(telegramDeliveryRecords(id), receipt.RequestID,
				mustJSON(telegramDelivery{Receipt: receipt, SessionID: part})); err != nil {
				return err
			}
			if binding.Epoch == "" || binding.Grant == "" {
				return nil
			}
			admittedHash := imBlockDigest([]llm.Block{llm.Text(receipt.Text)})
			receipt.Text = ""
			return tx.PutRecord(telegramOutboxRecords(id), receipt.RequestID, mustJSON(telegramReplyLink{
				SessionID: part, Receipt: receipt, Binding: binding, FromSeq: fromSeq, AdmissionHash: admittedHash, State: "queued",
			}))
		})
		r.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *telegramWorkers) dispatchDirect(ctx context.Context, id string, inbox *telegram.Inbox) error {
	r := h.host
	rows, err := r.home.ReadRecords(ctx, telegramDeliveryRecords(id))
	if err != nil {
		return err
	}
	for _, row := range rows {
		var delivery telegramDelivery
		if err := json.Unmarshal(row.Data, &delivery); err != nil {
			return err
		}
		if row.ID != delivery.Receipt.RequestID {
			return telegram.ErrInvalid
		}
		allowed, err := inbox.Bound(ctx, delivery.Receipt)
		if err != nil {
			return err
		}
		owner := (teamView{r}).Owner(delivery.SessionID)
		if allowed && owner.Kind == turns.PrivateChat && owner.BotID == delivery.Receipt.Target.BotID {
			if err := r.ensureSession(ctx, delivery.SessionID); err != nil {
				return err
			}
			// Prompt deduplicates this request in the pinned session if an
			// interruption lands between queue admission and journal cleanup.
			if err := r.engine.Prompt(ctx, turns.PromptRequest{RequestID: delivery.Receipt.RequestID,
				SessionID: delivery.SessionID, Mode: turns.ModeQueue, Content: []llm.Block{llm.Text(delivery.Receipt.Text)}}); err != nil {
				return err
			}
		}
		if err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			return tx.DeleteRecord(telegramDeliveryRecords(id), row.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

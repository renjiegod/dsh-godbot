package host

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/mailbox"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

const unknownMailDelivery = "SMTP acceptance is unconfirmed. Check the provider using the Message-ID before approving another message."

// answerMailSend handles an explicit browser decision on a mail card.
// A recipient policy does not stand in for this decision.
func (h *connectorHub) answerMailSend(ctx context.Context, caller team.Caller, body object) (bool, error) {
	if caller != team.BrowserOwner {
		return false, refusal{code: "bot/forbidden", message: "Answering mail cards requires the profile browser."}
	}
	id, choice := str(body["requestId"]), str(body["choice"])
	if len(id) == 0 || len(id) > 128 || (choice != "send" && choice != "cancel") {
		return false, invalid("Choose Send or Cancel for a mail card.")
	}
	if choice == "cancel" {
		err := h.updateMailSendCard(ctx, id, func(_ *store.WriteTx, _ string, card object) error {
			if str(card["status"]) != "pending" {
				return refused("This mail card was already answered.")
			}
			card["status"], card["settledAt"] = "canceled", h.r.now()
			return nil
		})
		return err == nil, err
	}
	if rule := body["rule"]; rule != nil && rule != "" && rule != "require-approval" {
		return false, refused("This host requires explicit approval for each message.")
	}

	h.mailMu.Lock()
	account, accounts, mail, attempt, err := h.claimMailSend(ctx, id, body["fields"])
	var password string
	var credentialOK bool
	if err == nil {
		password, credentialOK = h.mailPassword(account, accounts)
	}
	h.mailMu.Unlock()
	if err != nil {
		return false, err
	}
	state, message := mailbox.DeliveryFailed, "The mailbox credential is unavailable. Nothing was sent."
	if credentialOK {
		state, _ = mail.Submit(h.r.ctx, account.SMTP, password)
		message = "The SMTP server did not accept this message."
	}
	if state == mailbox.DeliveryUnknown {
		return true, nil // the claim already records the unconfirmed outcome
	}
	// A browser disconnect cannot strand a confirmed result while the host is
	// still running. If this final write fails, the claim remains unconfirmed.
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = h.updateMailSendCard(settleCtx, id, func(_ *store.WriteTx, _ string, card object) error {
		if str(card["status"]) != string(mailbox.DeliveryUnknown) || str(card["deliveryMessageId"]) != mailbox.DeliveryMessageID(attempt) {
			return refused("The mail approval has changed.")
		}
		card["status"], card["settledAt"] = string(state), h.r.now()
		if state == mailbox.DeliverySent {
			delete(card, "error")
		} else {
			card["error"] = message
		}
		return nil
	})
	return err == nil, err
}

func (h *connectorHub) claimMailSend(ctx context.Context, id string, edits any) (mailAccount, []mailAccount, mailbox.ApprovedMessage, uuid.UUID, error) {
	attempt := uuid.New()
	redact := h.r.storedSecretRedactor()
	var account mailAccount
	var accounts []mailAccount
	var prepared mailbox.ApprovedMessage
	err := h.updateMailSendCard(ctx, id, func(tx *store.WriteTx, botID string, card object) error {
		if str(card["status"]) != "pending" {
			return refused("This mail card was already answered.")
		}
		owner := h.r.st.idx.owners[str(card["sessionId"])]
		if owner.BotID != botID || owner.RoomID != "" || (owner.Kind != turns.PrivateChat && owner.Kind != turns.PastPart) {
			return refused("The private conversation for this mail card is unavailable.")
		}
		raw, err := tx.Field("connectors")
		if errors.Is(err, store.ErrNotFound) {
			return refused("The mailbox for this card is unavailable.")
		}
		if err != nil {
			return err
		}
		var saved object
		if err := decode(raw, &saved); err != nil {
			return err
		}
		if slices.Contains(offFor(saved, "mail"), botID) {
			return refused("The mailbox is turned off for this Bot.")
		}
		accounts = configuredMail(saved)
		accountID := str(card["account"])
		at := slices.IndexFunc(accounts, func(account mailAccount) bool { return account.ID == accountID })
		if at < 0 || accounts[at].Auth != "password" || !accounts[at].SMTP.Valid() || !accounts[at].IMAP.Valid() {
			return refused("The mailbox for this card is unavailable.")
		}
		account = accounts[at]
		draft, err := mailSendDraft(card, edits, account.Address)
		if err != nil {
			return err
		}
		if mailDraftHasSecret(draft, redact) {
			return refused("Remove stored credentials from the message before sending.")
		}
		prepared, err = mailbox.PrepareApprovedMessage(account.Address, draft, attempt)
		if err != nil {
			return invalid("Enter complete and valid recipients, subject, and message fields.")
		}
		now := h.r.now()
		card["status"] = string(mailbox.DeliveryUnknown)
		card["settledAt"], card["approvedAt"] = now, now
		card["error"] = unknownMailDelivery
		card["deliveryMessageId"] = mailbox.DeliveryMessageID(attempt)
		return nil
	})
	return account, accounts, prepared, attempt, err
}

func mailSendDraft(card object, edits any, from string) (mailbox.Draft, error) {
	for _, field := range []string{"attachments", "attachmentDetails"} {
		if value := card[field]; value != nil {
			list, ok := value.([]any)
			if !ok || len(list) != 0 {
				return mailbox.Draft{}, refused("Attachments on this mail card must be reviewed in the source mailbox.")
			}
		}
	}
	if value := card["replyTo"]; value != nil && value != "" {
		return mailbox.Draft{}, refused("This host cannot send a migrated reply card.")
	}
	if edits != nil {
		changes := obj(edits)
		if changes == nil {
			return mailbox.Draft{}, invalid("Invalid mail card fields.")
		}
		for name, value := range changes {
			text, ok := value.(string)
			if !ok {
				return mailbox.Draft{}, invalid("Invalid mail card fields.")
			}
			switch name {
			case "to", "cc", "bcc", "subject":
				card[name] = strings.TrimSpace(text)
			case "body":
				card[name] = text
			case "from":
				if text != from {
					return mailbox.Draft{}, refused("The sender on the mail card cannot be changed.")
				}
			default:
				return mailbox.Draft{}, invalid("Unsupported mail card field.")
			}
		}
	}
	return mailbox.Draft{To: str(card["to"]), CC: str(card["cc"]), BCC: str(card["bcc"]), Subject: str(card["subject"]), Body: str(card["body"])}, nil
}

// updateMailSendCard re-reads mailRequests under SQLite's write lock. A
// separate host process with an old copy of the card cannot claim it again.
func (h *connectorHub) updateMailSendCard(ctx context.Context, id string, apply func(*store.WriteTx, string, object) error) error {
	return h.changeMailSendCards(ctx, func(tx *store.WriteTx, state mailSendState) (string, error) {
		botID, card, err := mailSendCardIn(state.cards, id)
		if err != nil {
			return "", err
		}
		if card == nil {
			return "", refused("This mail card is unavailable.")
		}
		// Keyed rows are what the browser sees in a mixed layout. A shadow
		// copy with the same ID cannot be approved in either layout.
		_, shadow, err := mailSendCardIn(state.shadow, id)
		if err != nil || shadow != nil {
			return "", refused("This mail card is ambiguous.")
		}
		return botID, apply(tx, botID, card)
	})
}

const mailRequestsField = "mailRequests"

type mailSendState struct {
	cards, shadow object
	keyed         bool
}

func readMailSendState(tx *store.WriteTx) (mailSendState, error) {
	plain := object{}
	raw, err := tx.Field(mailRequestsField)
	switch {
	case err == nil:
		if err := decode(raw, &plain); err != nil {
			return mailSendState{}, err
		}
		if plain == nil {
			plain = object{}
		}
	case !errors.Is(err, store.ErrNotFound):
		return mailSendState{}, err
	}
	entities, err := tx.Entities(mailRequestsField)
	if err != nil {
		return mailSendState{}, err
	}
	if len(entities) == 0 {
		return mailSendState{cards: plain}, nil
	}
	cards := make(object, len(entities))
	for _, entity := range entities {
		var rows any
		if err := decode(entity.Data, &rows); err != nil {
			return mailSendState{}, err
		}
		cards[entity.ID] = rows
	}
	return mailSendState{cards: cards, shadow: plain, keyed: true}, nil
}

// changeMailSendCards keeps the browser projection in step with the same
// transaction that creates, claims or settles a card. A claim commits to WAL
// before its caller can begin SMTP.
func (h *connectorHub) changeMailSendCards(ctx context.Context, apply func(*store.WriteTx, mailSendState) (string, error)) error {
	r := h.r
	r.mu.Lock()
	defer r.mu.Unlock()
	var state mailSendState
	var changed string
	var revision int64
	err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		var err error
		state, err = readMailSendState(tx)
		if err != nil {
			return err
		}
		changed, err = apply(tx, state)
		if err != nil || changed == "" {
			return err
		}
		if state.keyed {
			err = tx.PutEntity(mailRequestsField, changed, mustJSON(state.cards[changed]))
		} else {
			err = tx.SetField(mailRequestsField, mustJSON(state.cards))
		}
		if err != nil {
			return err
		}
		revision, err = tx.BumpRevision()
		return err
	})
	if err != nil || changed == "" {
		return err
	}
	r.st.fields[mailRequestsField], r.st.revision = state.cards, revision
	r.announceTeamSaved()
	return nil
}

func mailSendCardIn(cards object, id string) (botID string, card object, err error) {
	for owner, list := range cards {
		for _, candidate := range objects(list) {
			if str(candidate["id"]) != id {
				continue
			}
			if card != nil {
				return "", nil, refused("This mail card is ambiguous.")
			}
			botID, card = owner, candidate
		}
	}
	return botID, card, nil
}

package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/renjiegod/godbot/internal/store"
)

const cursorCollection = "telegram-cursors"

var (
	ErrStaleCursor        = errors.New("telegram updates were read from an older cursor")
	ErrRoutingUnavailable = errors.New("telegram routing is unavailable for this connection and account")
)

type Target struct {
	BotID  string `json:"botId,omitempty"`
	RoomID string `json:"roomId,omitempty"`
}

type routeChat struct {
	Kind   string
	Target *Target
}

type routeConnection struct {
	ID, Platform, BotID string
	Enabled             bool
	Account             struct{ ID string }
	Paired              []struct{ ID string }
	Chats               map[string]routeChat
	TelegramRouteEpoch  string
	TelegramReplyGrants map[string]string
}

type routing struct {
	connection  routeConnection
	bots, rooms map[string]bool
}

type routeReader interface {
	Field(string) (json.RawMessage, error)
	Entities(string) ([]store.Entity, error)
}

func loadRouting(tx routeReader, connectionID, accountID string) (routing, error) {
	raw, err := tx.Field("im")
	if errors.Is(err, store.ErrNotFound) {
		return routing{}, ErrRoutingUnavailable
	}
	if err != nil {
		return routing{}, err
	}
	var saved struct{ Connections map[string]routeConnection }
	if err := json.Unmarshal(raw, &saved); err != nil {
		return routing{}, err
	}
	config := saved.Connections[connectionID]
	if config.ID != connectionID || config.Platform != "telegram" || config.Account.ID != accountID || !config.Enabled {
		return routing{}, ErrRoutingUnavailable
	}
	ids := func(kind string) (map[string]bool, error) {
		rows, err := tx.Entities(kind)
		out := make(map[string]bool, len(rows))
		for _, row := range rows {
			out[row.ID] = true
		}
		return out, err
	}
	bots, err := ids("bots")
	if err != nil {
		return routing{}, err
	}
	rooms, err := ids("rooms")
	return routing{connection: config, bots: bots, rooms: rooms}, err
}

func (r routing) paired(sender string) bool {
	return slices.ContainsFunc(r.connection.Paired, func(entry struct{ ID string }) bool { return entry.ID == sender })
}

func (r routing) target(chatKey, kind string) Target {
	chat, found := r.connection.Chats[chatKey]
	if !found || chat.Kind != kind {
		return Target{}
	}
	target := Target{}
	if chat.Target != nil {
		target = *chat.Target
	} else if kind == "direct" {
		target.BotID = r.connection.BotID
	}
	if (target.BotID != "" && target.RoomID == "" && r.bots[target.BotID]) ||
		(target.RoomID != "" && target.BotID == "" && r.rooms[target.RoomID]) {
		return target
	}
	return Target{}
}

type Disposition string

const (
	Ignored      Disposition = "ignored"
	NeedsPairing Disposition = "needs-pairing"
	Unbound      Disposition = "unbound"
	NeedsControl Disposition = "needs-control-route"
	NeedsMedia   Disposition = "needs-media"
	Pending      Disposition = "pending"
	Admitted     Disposition = "admitted"
	Revoked      Disposition = "revoked"
)

// Receipt is the disposition of one update. Only authorized text is saved in
// the admission queue. RequestID has the host's im:telegram: prefix.
type Receipt struct {
	UpdateID   int64
	RequestID  string
	ChatKey    string
	ChatKind   string
	SenderID   string
	Target     Target
	Text       string `json:",omitempty"`
	ReplyEpoch string `json:",omitempty"`
	ReplyGrant string `json:",omitempty"`
	State      Disposition
}

type PairCandidate struct {
	Sender Sender
	Chat   Chat
}

// Inbox controls persisted reads for one explicitly selected connection and
// Telegram account. It does not start a service, send replies or open turns.
type Inbox struct {
	home                    *store.Home
	connectionID, accountID string
	scope                   string
}

func NewInbox(home *store.Home, connectionID, accountID string) (*Inbox, error) {
	id, err := strconv.ParseInt(accountID, 10, 64)
	if home == nil || home.Main == nil || len(connectionID) > 128 || strings.TrimSpace(connectionID) == "" ||
		err != nil || id <= 0 || decimalID(id) != accountID {
		return nil, ErrInvalid
	}
	identity, _ := json.Marshal([]string{connectionID, accountID})
	sum := sha256.Sum256(identity)
	return &Inbox{home: home, connectionID: connectionID, accountID: accountID, scope: hex.EncodeToString(sum[:])}, nil
}

func (i *Inbox) updateCollection() string  { return "telegram-updates/" + i.scope }
func (i *Inbox) pairingCollection() string { return "telegram-pairing/" + i.scope }

func readCursor(raw json.RawMessage, ok bool, err error) (int64, error) {
	if err != nil || !ok {
		return 0, err
	}
	var offset *int64
	if json.Unmarshal(raw, &offset) != nil || offset == nil || *offset < 0 {
		return 0, errors.New("invalid persisted telegram cursor")
	}
	return *offset, nil
}

func (i *Inbox) Cursor(ctx context.Context) (int64, error) {
	return readCursor(i.home.ReadRecord(ctx, cursorCollection, i.scope))
}

// Receive polls from the persisted cursor, then commits the entire batch and
// proposed offset together. An overlapping successful receiver wins the cursor
// CAS. The other can read the current offset and poll again.
func (i *Inbox) Receive(ctx context.Context, client *Client, account Account) ([]Receipt, error) {
	return i.receive(ctx, client, account, false, nil)
}

// ReceiveDirect records only direct text for a private chat with the sender.
// It redacts confidential content before persisting it. The filter does no I/O.
func (i *Inbox) ReceiveDirect(ctx context.Context, client *Client, account Account, redact func(string) string) ([]Receipt, error) {
	if redact == nil {
		return nil, ErrInvalid
	}
	return i.receive(ctx, client, account, true, redact)
}

func (i *Inbox) receive(ctx context.Context, client *Client, account Account, direct bool, redact func(string) string) ([]Receipt, error) {
	if client == nil || account.ID != i.accountID {
		return nil, ErrRoutingUnavailable
	}
	if err := i.home.Read(ctx, func(tx *store.ReadTx) error {
		_, err := loadRouting(tx, i.connectionID, i.accountID)
		return err
	}); err != nil {
		return nil, err
	}
	offset, err := i.Cursor(ctx)
	if err != nil {
		return nil, err
	}
	batch, err := client.Poll(ctx, offset, account)
	if err != nil {
		return nil, err
	}
	return i.stage(ctx, offset, batch, direct, redact)
}

func (i *Inbox) stage(ctx context.Context, offset int64, batch Batch, direct bool, redact func(string) string) ([]Receipt, error) {
	if offset < 0 || batch.NextOffset < offset || len(batch.Updates) > 100 {
		return nil, ErrInvalid
	}
	if len(batch.Updates) == 0 && batch.NextOffset == offset {
		return nil, nil
	}
	previous := offset - 1
	for _, update := range batch.Updates {
		if update.ID <= previous || update.ID >= batch.NextOffset {
			return nil, ErrInvalid
		}
		previous = update.ID
	}
	var receipts []Receipt
	err := i.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		current, err := readCursor(tx.Record(cursorCollection, i.scope))
		if err != nil {
			return err
		}
		if current != offset {
			return ErrStaleCursor
		}
		config, err := loadRouting(tx, i.connectionID, i.accountID)
		if err != nil {
			return err
		}
		for _, update := range batch.Updates {
			row := Receipt{UpdateID: update.ID, RequestID: i.requestID(update.ID), State: Ignored}
			var candidate *PairCandidate
			message := update.Message
			if !direct || (message != nil && message.Chat.Kind == "direct" && message.Chat.Key == message.Sender.ID) {
				row, candidate = i.plan(config, update)
			}
			if direct && row.State == Pending {
				if row.Target.BotID == "" || row.Target.RoomID != "" {
					row.State, row.Text = Unbound, ""
				} else {
					row.ReplyEpoch = config.connection.TelegramRouteEpoch
					row.ReplyGrant = config.connection.TelegramReplyGrants[row.SenderID]
				}
			}
			if redact != nil {
				row.Text = redact(row.Text)
				if candidate != nil {
					candidate.Sender.Name = redact(candidate.Sender.Name)
					candidate.Chat.Title = redact(candidate.Chat.Title)
				}
			}
			// In the direct worker, the committed cursor is the receipt for
			// ignored, unauthorized and unsupported updates. Retain only
			// queued work and independently recoverable pairing candidates.
			if direct && row.State != Pending && candidate == nil {
				continue
			}
			if _, found, err := tx.Record(i.updateCollection(), row.RequestID); err != nil {
				return err
			} else if found {
				continue
			}
			if !direct || row.State == Pending {
				if err := putRecord(tx, i.updateCollection(), row.RequestID, row); err != nil {
					return err
				}
			}
			if candidate != nil {
				key := candidate.Sender.ID
				if _, found, err := tx.Record(i.pairingCollection(), key); err != nil {
					return err
				} else if !found {
					if err := putRecord(tx, i.pairingCollection(), key, candidate); err != nil {
						return err
					}
				}
			}
			receipts = append(receipts, row)
		}
		return putRecord(tx, cursorCollection, i.scope, batch.NextOffset)
	})
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

var (
	controlCommand = regexp.MustCompile("^/(?:start|stop)(?:@\\S+)?$")
	replyNumber    = regexp.MustCompile("^\\d+$")
)

func validAddress(chat Chat, sender Sender) bool {
	chatID, err := strconv.ParseInt(chat.Key, 10, 64)
	userID, userErr := strconv.ParseInt(sender.ID, 10, 64)
	return err == nil && decimalID(chatID) == chat.Key && chatID != 0 && userErr == nil && userID > 0 &&
		decimalID(userID) == sender.ID && (chat.Kind == "group" || chat.Kind == "direct")
}

func isNumericReply(text string) bool {
	fields := strings.Fields(text)
	return len(fields) > 0 && !slices.ContainsFunc(fields, func(word string) bool { return !replyNumber.MatchString(word) })
}

func (i *Inbox) requestID(updateID int64) string {
	sum := sha256.Sum256([]byte(i.scope + "/" + strconv.FormatInt(updateID, 10)))
	return "im:telegram:" + hex.EncodeToString(sum[:])
}

func (i *Inbox) plan(config routing, update Update) (Receipt, *PairCandidate) {
	row := Receipt{UpdateID: update.ID, RequestID: i.requestID(update.ID), State: Ignored}
	var chat Chat
	var sender Sender
	if update.Message != nil {
		chat, sender = update.Message.Chat, update.Message.Sender
		if chat.Kind == "group" && !update.Message.Mentioned {
			return row, nil
		}
	} else if update.Action != nil {
		chat, sender = update.Action.Chat, update.Action.Sender
	}
	if !validAddress(chat, sender) {
		return row, nil
	}
	row.ChatKey, row.ChatKind, row.SenderID = chat.Key, chat.Kind, sender.ID
	if !config.paired(sender.ID) {
		if update.Message == nil {
			return row, nil
		}
		row.State = NeedsPairing
		return row, &PairCandidate{Sender: sender, Chat: chat}
	}
	row.Target = config.target(chat.Key, chat.Kind)
	if row.Target == (Target{}) {
		row.State = Unbound
		return row, nil
	}
	if update.Action != nil {
		row.State = NeedsControl
		return row, nil
	}
	if update.Message.HasMedia {
		row.State = NeedsMedia
		return row, nil
	}
	body := strings.TrimSpace(update.Message.Text)
	if body == "" {
		return row, nil
	}
	if controlCommand.MatchString(body) || isNumericReply(body) {
		row.State = NeedsControl
		return row, nil
	}
	row.State, row.Text = Pending, body
	return row, nil
}

func putRecord(tx *store.WriteTx, collection, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return tx.PutRecord(collection, key, raw)
}

// Pending replays work committed before a prior receiver stopped, in staging
// order. Admission still checks the current route under its write transaction.
func (i *Inbox) Pending(ctx context.Context) ([]Receipt, error) {
	rows, err := i.home.ReadRecords(ctx, i.updateCollection())
	if err != nil {
		return nil, err
	}
	var pending []Receipt
	for _, row := range rows {
		var receipt Receipt
		if err := json.Unmarshal(row.Data, &receipt); err != nil {
			return nil, err
		}
		if receipt.State == Pending {
			pending = append(pending, receipt)
		}
	}
	return pending, nil
}

// Admit invokes a transaction-only dispatch port once. Its callback may write
// durable dispatch evidence via tx. It must not call an engine or perform
// effects outside that transaction. Revoked bindings settle without dispatch.
func (i *Inbox) Admit(ctx context.Context, requestID string, dispatch func(*store.WriteTx, Receipt) error) (Disposition, error) {
	return i.admit(ctx, requestID, false, dispatch)
}

// AdmitDirect transfers pending work to the dispatch journal. The persisted
// cursor prevents replay of the Telegram update after its receipt is consumed.
func (i *Inbox) AdmitDirect(ctx context.Context, requestID string, dispatch func(*store.WriteTx, Receipt) error) (Disposition, error) {
	return i.admit(ctx, requestID, true, dispatch)
}

func (i *Inbox) admit(ctx context.Context, requestID string, consume bool, dispatch func(*store.WriteTx, Receipt) error) (Disposition, error) {
	if dispatch == nil || !strings.HasPrefix(requestID, "im:telegram:") {
		return "", ErrInvalid
	}
	var state Disposition
	err := i.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		raw, found, err := tx.Record(i.updateCollection(), requestID)
		if err != nil {
			return err
		}
		if !found {
			return store.ErrNotFound
		}
		var receipt Receipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return err
		}
		if receipt.RequestID != requestID {
			return ErrInvalid
		}
		state = receipt.State
		if state != Pending {
			return nil
		}
		if receipt.Target == (Target{}) || receipt.Text == "" ||
			!validAddress(Chat{Key: receipt.ChatKey, Kind: receipt.ChatKind}, Sender{ID: receipt.SenderID}) {
			return ErrInvalid
		}
		config, err := loadRouting(tx, i.connectionID, i.accountID)
		if err != nil && !errors.Is(err, ErrRoutingUnavailable) {
			return err
		}
		if errors.Is(err, ErrRoutingUnavailable) || !config.paired(receipt.SenderID) ||
			config.target(receipt.ChatKey, receipt.ChatKind) != receipt.Target {
			state, receipt.Text = Revoked, ""
		} else {
			if err := dispatch(tx, receipt); err != nil {
				return err
			}
			state, receipt.Text = Admitted, ""
		}
		if consume {
			return tx.DeleteRecord(i.updateCollection(), requestID)
		}
		receipt.State = state
		return putRecord(tx, i.updateCollection(), requestID, receipt)
	})
	if err != nil {
		return "", err
	}
	return state, nil
}

// Bound rechecks that persisted authorization still allows this receipt to
// reach the target. The host serializes connection settings and its effects.
func (i *Inbox) Bound(ctx context.Context, receipt Receipt) (bool, error) {
	if receipt.RequestID != i.requestID(receipt.UpdateID) {
		return false, nil
	}
	var allowed bool
	err := i.home.Read(ctx, func(tx *store.ReadTx) error {
		routes, err := loadRouting(tx, i.connectionID, i.accountID)
		if errors.Is(err, ErrRoutingUnavailable) {
			return nil
		}
		if err != nil {
			return err
		}
		allowed = receipt.Target != (Target{}) && routes.paired(receipt.SenderID) &&
			routes.target(receipt.ChatKey, receipt.ChatKind) == receipt.Target
		return nil
	})
	return allowed, err
}

// PairCandidates returns provider-observed senders whose owner request still
// needs to be published.
func (i *Inbox) PairCandidates(ctx context.Context) ([]PairCandidate, error) {
	rows, err := i.home.ReadRecords(ctx, i.pairingCollection())
	if err != nil {
		return nil, err
	}
	candidates := make([]PairCandidate, 0, len(rows))
	for _, row := range rows {
		var candidate PairCandidate
		if err := json.Unmarshal(row.Data, &candidate); err != nil {
			return nil, err
		}
		if candidate.Sender.ID != row.ID || !validAddress(candidate.Chat, candidate.Sender) {
			return nil, ErrInvalid
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// ClearPairCandidate finalizes the provider observation alongside the owner
// request in the same transaction.
func (i *Inbox) ClearPairCandidate(tx *store.WriteTx, sender string) error {
	return tx.DeleteRecord(i.pairingCollection(), sender)
}

// Clear removes this absent connection's runtime data in its cleanup transaction.
func (i *Inbox) Clear(tx *store.WriteTx) error {
	for _, collection := range []string{i.updateCollection(), i.pairingCollection()} {
		if err := tx.DeleteRecordCollection(collection); err != nil {
			return err
		}
	}
	return tx.DeleteRecord(cursorCollection, i.scope)
}

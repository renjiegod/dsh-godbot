package turns

// The persistent Bot inbox (contracts/semantics/inbox.md; core/inbox.js): a Bot's
// request to another Bot, and the reply to it, are admitted to the team store
// before any Agent wakes. The session inbox is only a staging area: a claim or a
// user/message in the log is no acknowledgement. A row is accepted once the model
// call that takes it streams content (or, recovered, once its turn completed or
// wrote text); a refused attempt goes back to the queue with a backoff, and its
// staged copy is filtered out of every later model request.
//
// Rows are state.botInbox (durable.go). Every method runs with the engine's lock
// held; the timer that drives the pump takes it.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// InboxRow is one row of state.botInbox (inbox.md §1).
type InboxRow struct {
	ID           string         `json:"id"`
	Conversation string         `json:"conversation"`
	Sequence     int64          `json:"sequence"`
	At           int64          `json:"at"`
	Args         Delivery       `json:"args"`
	State        string         `json:"state"`
	Reason       string         `json:"reason,omitempty"`
	RetryAt      int64          `json:"retryAt,omitempty"`
	Failures     int            `json:"failures,omitempty"`
	Check        int64          `json:"check,omitempty"`
	Attempt      *InboxAttempt  `json:"attempt,omitempty"`
	AcceptedAt   int64          `json:"acceptedAt,omitempty"`
	RepliedAt    int64          `json:"repliedAt,omitempty"`
	Resume       *InboxResume   `json:"resume,omitempty"`
	Done         bool           `json:"done,omitempty"`
	FullText     string         `json:"fullText,omitempty"`
	Progress     *InboxProgress `json:"progress,omitempty"`
	LegacyInput  bool           `json:"legacyInput,omitempty"`
}

// InboxAttempt is one delivery attempt of a row.
type InboxAttempt struct {
	Token     string          `json:"token,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	MessageID string          `json:"messageId,omitempty"`
	Turn      *int64          `json:"turn,omitempty"`
	Native    json.RawMessage `json:"native,omitempty"`
	Steered   bool            `json:"steered,omitempty"`
	Provider  string          `json:"provider,omitempty"`
	Legacy    bool            `json:"legacy,omitempty"`
}

// InboxResume is an accepted request a restart cut, picked up again.
type InboxResume struct {
	ID              string          `json:"id"`
	AcceptedAt      int64           `json:"acceptedAt,omitempty"`
	SessionID       string          `json:"sessionId"`
	Turn            int64           `json:"turn"`
	Tokens          []string        `json:"tokens"`
	Approval        *Approval       `json:"approval,omitempty"`
	Joined          []Joined        `json:"joined,omitempty"`
	QuestionReplies []QuestionReply `json:"questionReplies,omitempty"`
	GoalID          string          `json:"goalId,omitempty"`
}

// InboxProgress is what the executing recipient reported last.
type InboxProgress struct {
	At      int64  `json:"at"`
	Text    string `json:"text"`
	Blocked bool   `json:"blocked"`
}

// Row states (inbox.md §1).
const (
	RowQueued   = "queued"
	RowStaged   = "staged"
	RowSending  = "sending"
	RowAccepted = "accepted"
	RowBlocked  = "blocked"
	RowReplied  = "replied"
	RowStopped  = "stopped"
)

const (
	inboxRetryMin = time.Second
	inboxRetryMax = 30 * time.Second
	inboxCheck    = 5 * time.Second
	// inboxReadyTimeout bounds a route check before an offer; nativeReadTimeout a
	// read of a CLI's own history.
	inboxReadyTimeout = 60 * time.Second
	nativeReadTimeout = 10 * time.Second
)

// refusedBeforeInput are failures that come before a model read any input.
var refusedBeforeInput = map[string]bool{
	"UNSUPPORTED_REASONING_EFFORT": true, "INVALID_MODEL_REASONING": true, "UNKNOWN_MODEL": true, "NO_ADAPTER": true,
	"MISSING_CREDENTIAL": true, "INVALID_CREDENTIAL": true, "AUTH": true, "ACCOUNT_SIGN_IN_REQUIRED": true, "ACCOUNT_SIGNED_OUT": true,
	"ACCOUNT_TOKEN_INVALID": true, "LOCAL_AGENT_SIGNIN": true, "LOCAL_AGENT_MISSING": true, "QUOTA": true, "ACCOUNT_QUOTA": true,
	"LOCAL_AGENT_QUOTA": true, "RATE_LIMITED": true, "RATE_LIMIT": true, "CONTENT_POLICY": true,
}

var codeShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,70}$`)

// botInbox is the inbox's process state.
type botInbox struct {
	rows          map[string]*InboxRow
	order         []string
	checking      map[string]bool
	startupChecks map[string]bool
	admitting     map[string]bool
	// steering are the rows a native steer is out for; ready the route checks
	// before an offer; reads the native receipts a reconcile waits for.
	steering map[string]bool
	ready    map[string]*readiness
	reads    map[string]*nativeRead
	booted   bool
	timer    Timer
	dueAt    int64
	stopped  bool
}

func (in *botInbox) init() {
	in.rows, in.checking, in.startupChecks, in.admitting = map[string]*InboxRow{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	in.steering, in.ready, in.reads = map[string]bool{}, map[string]*readiness{}, map[string]*nativeRead{}
}

func (in *botInbox) put(row *InboxRow) {
	if _, ok := in.rows[row.ID]; !ok {
		in.order = append(in.order, row.ID)
	}
	in.rows[row.ID] = row
}

func (in *botInbox) remove(id string) {
	delete(in.rows, id)
	in.order = slices.DeleteFunc(in.order, func(other string) bool { return other == id })
}

// list is every row in the order they were added.
func (in *botInbox) list() []*InboxRow {
	out := make([]*InboxRow, 0, len(in.order))
	for _, id := range in.order {
		if row := in.rows[id]; row != nil {
			out = append(out, row)
		}
	}
	return out
}

func terminalState(state string) bool { return state == RowReplied || state == RowStopped }

func (e *Engine) inboxOn() bool { return e.inboxEnabled }

func (e *Engine) inboxWritable() bool {
	return !e.inbox.stopped && !e.closed && !e.updateDraining && !e.readOnly()
}

func (e *Engine) currentRow(row *InboxRow) bool {
	return row != nil && e.inbox.rows[row.ID] == row && e.inboxWritable()
}

func (e *Engine) available(row *InboxRow) bool {
	return !e.inbox.admitting[row.ID] && (row.State == RowQueued || (row.State == RowBlocked && row.RetryAt != 0))
}

func awaiting(row *InboxRow) bool { return row.AcceptedAt == 0 && !terminalState(row.State) }

func activeRow(row *InboxRow, id string, turn int64, has bool) bool {
	return has && row.Attempt != nil && row.Attempt.SessionID == id && row.Attempt.Turn != nil && *row.Attempt.Turn == turn
}

func (e *Engine) liveTurn(id string) (int64, bool) {
	if entry := e.live[id]; entry != nil && entry.hasTurn {
		return entry.turn, true
	}
	return 0, false
}

func (e *Engine) rowActive(row *InboxRow, id string, turn int64) bool {
	return activeRow(row, id, turn, true)
}

// conversationOf finds the conversation of a Bot a part belongs to.
func (e *Engine) conversationOf(botID, part string) *Conversation {
	for _, c := range e.conversations(botID) {
		if slices.Contains(c.Parts, part) {
			c := c
			return &c
		}
	}
	return nil
}

// keyOf is the conversation key of a part: the first part of its conversation.
func (e *Engine) keyOf(botID, part string) string {
	if c := e.conversationOf(botID, part); c != nil && len(c.Parts) > 0 {
		return c.Parts[0]
	}
	return part
}

func (e *Engine) forSession(row *InboxRow, id string) bool {
	return (row.Attempt != nil && row.Attempt.SessionID == id) || e.keyOf(row.Args.To, id) == row.Conversation
}

func (e *Engine) failureCode(f llm.Failure) string {
	code := e.turnFailure(f).Code
	if codeShape.MatchString(code) {
		return code
	}
	return "DELIVERY_UNAVAILABLE"
}

func (e *Engine) errCode(err error) string {
	if f := failureOf(err); f != nil {
		return e.failureCode(*f)
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) && codeShape.MatchString(coded.ErrorCode()) {
		return coded.ErrorCode()
	}
	return "DELIVERY_UNAVAILABLE"
}

// inboxSchedule sets the pump's single timer to the earliest due time.
func (e *Engine) inboxSchedule(at int64) {
	in := &e.inbox
	if in.stopped || e.closed || !e.inboxOn() {
		return
	}
	if in.timer != nil && at >= in.dueAt {
		return
	}
	if in.timer != nil {
		in.timer.Stop()
	}
	in.dueAt = at
	delay := time.Duration(max(0, at-e.now())) * time.Millisecond
	var timer Timer
	timer = e.cfg.AfterFunc(delay, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.inbox.timer == timer {
			e.inbox.timer, e.inbox.dueAt = nil, 0
		}
		e.inboxBoot()
		e.inboxPump()
	})
	in.timer = timer
}

func (e *Engine) inboxNow() { e.inboxSchedule(e.now()) }

func (e *Engine) reset(row *InboxRow, steer bool) {
	row.State = RowQueued
	row.Args.Steer = steer
	row.Attempt = nil
	row.RetryAt, row.Reason, row.Check = 0, "", 0
}

func (e *Engine) later2save() {
	if e.inboxWritable() {
		e.saveSoon()
	}
}

func (e *Engine) blocked(row *InboxRow, reason string, retry, check bool) {
	row.State = RowBlocked
	row.Reason = reason
	row.RetryAt, row.Check = 0, 0
	if retry {
		row.Attempt = nil
		row.Failures++
		backoff := min(inboxRetryMax, inboxRetryMin*time.Duration(1<<min(row.Failures-1, 5)))
		row.RetryAt = e.now() + backoff.Milliseconds()
		e.inboxSchedule(row.RetryAt)
	}
	if check {
		row.Check = e.now() + inboxCheck.Milliseconds()
		e.inboxSchedule(row.Check)
	}
	e.touch(FieldInbox, row.ID)
	e.later2save()
}

func (e *Engine) accept(row *InboxRow, native json.RawMessage) {
	if !e.currentRow(row) || !slices.Contains([]string{RowSending, RowStaged, RowBlocked}, row.State) {
		return
	}
	row.State = RowAccepted
	if row.AcceptedAt == 0 {
		if row.Resume != nil && row.Resume.AcceptedAt != 0 {
			row.AcceptedAt = row.Resume.AcceptedAt
		} else {
			row.AcceptedAt = e.now()
		}
	}
	if len(native) > 0 && row.Attempt != nil {
		row.Attempt.Native = mergeNative(row.Attempt.Native, native)
	}
	row.Reason, row.RetryAt, row.Check, row.Failures, row.FullText = "", 0, 0, 0, ""
	if row.Args.Role == "reply" && row.Args.Work != "" {
		e.takenWork(row.Args.Work, row.Args.ReplyTo)
	}
	e.touch(FieldInbox, row.ID)
	e.later2save()
	e.inboxNow()
}

func (e *Engine) replied(row *InboxRow) {
	row.State = RowReplied
	if row.AcceptedAt == 0 {
		row.AcceptedAt = e.now()
	}
	row.RepliedAt = e.now()
	row.Reason, row.Check, row.RetryAt = "", 0, 0
	e.touch(FieldInbox, row.ID)
}

func (e *Engine) stopRow(row *InboxRow) {
	row.State = RowStopped
	row.Reason, row.Check, row.RetryAt, row.FullText = "", 0, 0, ""
	e.touch(FieldInbox, row.ID)
	e.dropWork(row.ID)
}

func (e *Engine) makeRow(args Delivery) *InboxRow {
	part := args.SessionID
	if part == "" {
		part = e.chatOf(args.To)
	}
	key := e.keyOf(args.To, part)
	var sequence int64
	for _, row := range e.inbox.list() {
		if row.Conversation == key {
			sequence = max(sequence, row.Sequence)
		}
	}
	args.SessionID = part
	return &InboxRow{ID: args.ExchangeID, Conversation: key, Sequence: sequence + 1, At: e.now(), Args: args, State: RowQueued}
}

// EnqueueOptions are an admission's extras (inbox.js enqueue).
type EnqueueOptions struct {
	// Previous is the unread row an update merges into.
	Previous *InboxRow
	FullText string
	Request  *RequestIdentity
	Receipt  string
	OpenWork *Work
}

// ErrInboxReadOnly: the host cannot save the Bot inbox.
var ErrInboxReadOnly = remoteError("bot/read-only", "This host cannot save the Bot inbox.", nil)

// enqueue admits a delivery (inbox.md §2): the row is written and must land before
// anything else happens; a failed save takes it all back.
func (e *Engine) enqueue(args Delivery, opt EnqueueOptions) (*InboxRow, error) {
	if !e.inboxWritable() {
		return nil, ErrInboxReadOnly
	}
	if p := opt.Previous; p != nil && (!e.currentRow(p) || !e.available(p) || p.AcceptedAt != 0) {
		return nil, nil
	}
	id := args.ExchangeID
	var before *InboxRow
	if old := e.inbox.rows[id]; old != nil {
		copied := *old
		before = &copied
	}
	var row *InboxRow
	if p := opt.Previous; p != nil {
		copied := *p
		copied.Args = args
		copied.State = RowQueued
		row = &copied
	} else {
		row = e.makeRow(args)
	}
	row.FullText = opt.FullText
	row.Reason, row.RetryAt, row.Failures = "", 0, 0
	if opt.OpenWork != nil {
		if err := e.watchOpening(id, *opt.OpenWork); err != nil {
			return nil, err
		}
	}
	unbind := e.bindInboxRequest(opt.Request, id, opt.Receipt)
	e.inbox.admitting[id] = true
	defer delete(e.inbox.admitting, id)
	e.inbox.put(row)
	e.touch(FieldInbox, id)
	if opt.OpenWork != nil {
		e.openWork(id, *opt.OpenWork)
	}
	if err := e.save(true); err != nil {
		if e.inbox.rows[id] == row {
			if before != nil {
				e.inbox.rows[id] = before
			} else {
				e.inbox.remove(id)
			}
			if opt.OpenWork != nil {
				if work := e.works[id]; work != nil {
					if observer, ok := e.hooks.(WorkObserver); ok {
						observer.WorkDropped(id)
					}
					delete(e.works, id)
					if above := e.works[work.Parent]; above != nil {
						above.Open = slices.DeleteFunc(above.Open, func(other string) bool { return other == id })
					}
				}
			}
			if unbind != nil {
				unbind()
			}
		}
		return nil, err
	}
	delete(e.inbox.admitting, id)
	e.inboxNow()
	return row, nil
}

// EnqueueBotDelivery admits a delivery to the Bot inbox.
func (e *Engine) EnqueueBotDelivery(args Delivery, opt EnqueueOptions) (*InboxRow, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	row, err := e.enqueue(args, opt)
	if row == nil {
		return nil, err
	}
	copied := *row
	return &copied, err
}

func sameOrigin(a, b *Origin) bool {
	if a == nil || b == nil {
		return a == nil && b == nil || (a == nil) == (b == nil)
	}
	return a.Kind == b.Kind && a.RootKind == b.RootKind && a.Actor == b.Actor && a.Unattended == b.Unattended && a.ReadOnly == b.ReadOnly
}

// unreadMatch is what an update must share with an unread request to join it.
type unreadMatch struct {
	From, FromPart, To, Work string
	ToUser, Steer            bool
	Text                     string
	Initiator                *Origin
}

// unread finds the unread request an update joins (inbox.md §3).
func (e *Engine) unread(sessionID string, m unreadMatch) *InboxRow {
	key := e.keyOf(m.To, sessionID)
	for _, row := range e.inbox.list() {
		args := row.Args
		if row.Conversation != key || args.Role != "request" || !e.available(row) || row.AcceptedAt != 0 || row.Resume != nil {
			continue
		}
		if args.From != m.From || args.FromPart != m.FromPart || (args.Audience == "user") != m.ToUser || (args.Steer && !m.Steer) {
			continue
		}
		if !sameOrigin(args.Initiator, m.Initiator) || !e.sameWork(row.ID, m.Work) {
			continue
		}
		previous := row.FullText
		if previous == "" {
			previous = args.Text
		}
		if RelatedBotMessages(m.Text, previous) {
			return row
		}
	}
	return nil
}

func publicState(row *InboxRow) string {
	if row.State == RowStaged || row.State == RowSending {
		return RowQueued
	}
	return row.State
}

func statusLine(row *InboxRow) string {
	switch publicState(row) {
	case RowAccepted:
		return "Engine accepted"
	case RowBlocked:
		return "Blocked (" + row.Reason + ")"
	case RowReplied:
		return "Replied"
	case RowStopped:
		return "Stopped"
	}
	return "Queued"
}

// inboxReceipt is the status line a sender reads back (inbox.js statusReceipt).
func (e *Engine) inboxReceipt(id, receipt string) string {
	row := e.inbox.rows[id]
	if row == nil {
		return receipt
	}
	return strings.TrimSpace(statusLine(row) + " · message " + id + " · queue #" + strconv.FormatInt(row.Sequence, 10) +
		". Recipient conversation " + row.Args.SessionID + ". " + receipt)
}

// offer delivers a row's next attempt (inbox.md §4.2).
func (e *Engine) offer(row *InboxRow) {
	if !e.currentRow(row) || !e.available(row) {
		return
	}
	args := row.Args
	bot, ok := e.botOf(args.To)
	_, fromOK := e.botOf(args.From)
	if !ok || !fromOK {
		e.stopRow(row)
		e.later2save()
		e.inboxNow()
		return
	}
	sessionID := args.SessionID
	if c := e.conversationOf(bot.ID, row.Conversation); c != nil {
		sessionID = c.SessionID
	}
	if !e.owner(sessionID).botSession() {
		var err error
		sessionID, err = e.conversationForPart(background, bot.ID, sessionID)
		if err == nil && sessionID == "" {
			err = remoteError("SESSION_UNAVAILABLE", "Conversation unavailable", nil)
		}
		if err != nil {
			if e.currentRow(row) && e.available(row) {
				e.blocked(row, e.errCode(err), true, false)
			}
			return
		}
	}
	if !e.currentRow(row) || !e.available(row) {
		return
	}
	a, err := e.agentLocked(background, sessionID)
	if err != nil {
		e.blocked(row, e.errCode(err), true, false)
		return
	}
	if e.hooks.Switching(bot.ID) || (row.Resume == nil && e.recovering(sessionID)) {
		e.inboxSchedule(e.now() + inboxRetryMin.Milliseconds())
		return
	}
	if a.running {
		// Only a native Codex turn takes a Bot's request as a steer (inbox.md §4.3);
		// a model-routed Bot reads it in a turn of its own once it is idle.
		if row.Args.Steer {
			e.steerNative(row, sessionID)
		}
		return
	}
	if n := e.nativeInbox(); n != nil && n.InboxBusy(sessionID) {
		e.inboxSchedule(e.now() + inboxRetryMin.Milliseconds())
		return
	}
	state := e.botState(bot.ID)
	if b := state.Blocked; b != nil && refusedBeforeInput[b.Code] && b.At > row.At && row.Failures == 0 {
		e.blocked(row, b.Code, true, false)
		return
	}
	if !e.inboxReady(row, sessionID) {
		return
	}
	token := e.cfg.NewID()
	d := args
	d.InboxAttempt = mustJSON(token)
	if r := row.Resume; r != nil {
		d.Resumed, d.ResumeOf = true, r.ID
		t := r.Turn
		d.RestartOfTurn = &t
		d.Text = resumeText(TurnRecord{Approval: r.Approval, QuestionReplies: r.QuestionReplies}) +
			" Continue the work associated with message " + row.ID + " in this conversation."
		d.Files, d.Images, d.Joined = nil, nil, r.Joined
	}
	message, err := e.relayMessage(d)
	if err != nil {
		e.blocked(row, e.errCode(err), true, false)
		return
	}
	row.State = RowStaged
	row.Attempt = &InboxAttempt{Token: token, SessionID: sessionID, MessageID: message.ID}
	row.Args.SessionID = sessionID
	row.Reason, row.RetryAt = "", 0
	e.touch(FieldInbox, row.ID)
	if err := e.save(true); err != nil {
		if e.currentRow(row) {
			e.blocked(row, e.errCode(err), true, false)
		}
		return
	}
	if row.Resume != nil {
		err = e.sendRestartContinuation(a, message)
	} else {
		err = e.followupLocked(a, message)
	}
	if err != nil && e.currentRow(row) && row.State == RowStaged && row.Attempt.Turn == nil {
		e.blocked(row, e.errCode(err), true, false)
	}
}

// conversationForPart is botConversationForPart: the live head of the conversation
// a part belongs to (reopened when archived), else a new conversation.
func (e *Engine) conversationForPart(ctx context.Context, botID, part string) (string, error) {
	if c, ok := e.cfg.Team.(Conversations); ok {
		head, err := c.OpenConversation(ctx, botID, part)
		if err != nil {
			return "", err
		}
		if head != "" {
			return head, nil
		}
		bot, _ := e.botOf(botID)
		return c.NewBackgroundConversation(ctx, botID, bot.Name)
	}
	return e.cfg.Team.ConversationFor(ctx, botID, part)
}

// recovering reports a session restart recovery still works on.
func (e *Engine) recovering(id string) bool { return e.resume.pending[id] }

func legacyEntry(args Delivery) bool {
	return args.From != "" && args.ExchangeID != "" && (args.Role == "request" || args.Role == "reply") &&
		args.RoomID == "" && args.FromRoomID == "" && !args.Deferred && !args.Resumed && !args.Retried &&
		(args.RecordExchange == nil || *args.RecordExchange)
}

// inboxBoot migrates the old inflight Bot deliveries and marks the rows a restart
// left mid-attempt for checking (inbox.md §5.1).
func (e *Engine) inboxBoot() {
	in := &e.inbox
	if in.booted || !e.inboxWritable() {
		return
	}
	in.booted = true
	changed := false
	for _, sessionID := range slices.Sorted(maps.Keys(e.resume.queued)) {
		for _, item := range e.resume.queued[sessionID] {
			args := item.Args
			if !legacyEntry(args) || in.rows[args.ExchangeID] != nil {
				continue
			}
			if _, ok := e.botOf(args.To); !ok {
				continue
			}
			if _, ok := e.botOf(args.From); !ok {
				continue
			}
			target := args.SessionID
			if target == "" && args.ReplyPart != nil {
				target = *args.ReplyPart
			}
			if target == "" {
				target = sessionID
			}
			args.SessionID, args.Steer = target, false
			row := e.makeRow(args)
			row.At, row.LegacyInput, row.State, row.Reason, row.Check = item.At, true, RowBlocked, "CHECKING_LEGACY_DELIVERY", e.now()
			row.Attempt = &InboxAttempt{SessionID: target, Legacy: true}
			in.put(row)
			e.touch(FieldInbox, row.ID)
			changed = true
		}
	}
	for _, row := range in.list() {
		if row.Attempt != nil && !row.Done && (slices.Contains([]string{RowStaged, RowSending, RowAccepted}, row.State) ||
			row.State == RowBlocked && row.AcceptedAt != 0 && row.Reason == "REPLY_UNKNOWN") {
			row.Check = e.now()
			in.startupChecks[row.ID] = true
			e.touch(FieldInbox, row.ID)
			changed = true
		}
	}
	if changed {
		if err := e.save(true); err != nil {
			in.booted = false
			e.warn("godbot: Bot inbox: %s", err)
		}
	}
}

// inboxPump offers each conversation's first awaiting row and runs due checks
// (inbox.md §4.1).
func (e *Engine) inboxPump() {
	if !e.inboxWritable() {
		return
	}
	in := &e.inbox
	first := map[string]*InboxRow{}
	var firsts []string
	reconciling := map[string]bool{}
	now := e.now()
	var due []*InboxRow
	for _, row := range in.list() {
		if in.startupChecks[row.ID] && row.Check != 0 && !terminalState(row.State) {
			reconciling[row.Conversation] = true
		}
		if row.Check != 0 {
			if row.Check <= now {
				due = append(due, row)
			} else {
				e.inboxSchedule(row.Check)
			}
		}
		if !awaiting(row) {
			continue
		}
		if before := first[row.Conversation]; before == nil || row.Sequence < before.Sequence {
			if before == nil {
				firsts = append(firsts, row.Conversation)
			}
			first[row.Conversation] = row
		}
	}
	for _, row := range due {
		e.launchCheck(row)
	}
	for _, key := range firsts {
		row := first[key]
		if !e.available(row) || reconciling[key] {
			continue
		}
		if row.RetryAt > now {
			e.inboxSchedule(row.RetryAt)
			continue
		}
		before := [3]any{row.State, row.RetryAt, row.Check}
		e.offer(row)
		if before != [3]any{row.State, row.RetryAt, row.Check} {
			e.inboxNow()
		}
	}
}

func (e *Engine) launchCheck(row *InboxRow) {
	in := &e.inbox
	if in.checking[row.ID] {
		return
	}
	in.checking[row.ID] = true
	before := [3]any{row.State, row.RetryAt, row.Check}
	err := e.reconcile(row)
	delete(in.checking, row.ID)
	if err != nil {
		e.warn("godbot: Bot inbox: %s", err)
		if e.currentRow(row) && !terminalState(row.State) {
			row.Check = e.now() + inboxCheck.Milliseconds()
			e.touch(FieldInbox, row.ID)
			e.inboxSchedule(row.Check)
		}
	}
	if in.startupChecks[row.ID] && !e.readingNative(row) {
		delete(in.startupChecks, row.ID)
		e.inboxNow()
	}
	if before != [3]any{row.State, row.RetryAt, row.Check} {
		e.inboxNow()
	}
}

func (e *Engine) checkLater(row *InboxRow) {
	row.Check = e.now() + inboxCheck.Milliseconds()
	e.touch(FieldInbox, row.ID)
	e.inboxSchedule(row.Check)
}

func tokenOf(s Source) string {
	var token string
	_ = json.Unmarshal(s.InboxAttempt, &token)
	return token
}

// continueAccepted picks up an accepted request a restart cut (inbox.md §5.3).
func (e *Engine) continueAccepted(row *InboxRow, turn loggedTurn) bool {
	attempt := row.Attempt
	if row.AcceptedAt == 0 || !e.currentRow(row) || terminalState(row.State) || row.Done || !e.owner(attempt.SessionID).botSession() {
		return false
	}
	if c := e.conversationOf(row.Args.To, row.Conversation); c != nil && (c.EndedAt != 0 || c.SessionID != attempt.SessionID) {
		return false
	}
	if e.promptMayHaveRun(attempt.SessionID, turn.turn) {
		e.hooks.MarkRestartNeedsRetry(attempt.SessionID, turn.turn)
		return false
	}
	previous := *row
	previousArgs := row.Args
	resume := &InboxResume{ID: "resume/" + row.ID + "/" + firstNonEmpty(attempt.Token, strconv.FormatInt(turn.turn, 10)),
		AcceptedAt: row.AcceptedAt, SessionID: attempt.SessionID, Turn: turn.turn}
	if record, ok := e.resume.interrupted.Turns[attempt.SessionID]; ok {
		resume.Approval, resume.Joined, resume.QuestionReplies, resume.GoalID = record.Approval, record.Joined, record.QuestionReplies, record.GoalID
	}
	var tokens []string
	if row.Resume != nil {
		tokens = append(tokens, row.Resume.Tokens...)
	}
	if attempt.Token != "" && !slices.Contains(tokens, attempt.Token) {
		tokens = append(tokens, attempt.Token)
	}
	if tokens == nil {
		tokens = []string{}
	}
	resume.Tokens = tokens
	row.Resume = resume
	row.AcceptedAt = 0
	e.reset(row, false)
	e.touch(FieldInbox, row.ID)
	e.inbox.admitting[row.ID] = true
	err := e.save(true)
	delete(e.inbox.admitting, row.ID)
	if err != nil {
		if e.currentRow(row) && row.State == RowQueued {
			*row = previous
			row.Args = previousArgs
		}
		e.warn("godbot: Bot inbox: %s", err)
		return false
	}
	e.inboxNow()
	return true
}

// reconcile checks a row a restart or a refusal left in doubt (inbox.md §5.2).
func (e *Engine) reconcile(row *InboxRow) error {
	if !e.currentRow(row) || row.Check == 0 || terminalState(row.State) {
		return nil
	}
	attempt := row.Attempt
	if attempt == nil {
		return nil
	}
	sessionID := attempt.SessionID
	a := e.agents[sessionID]
	running := a != nil && a.running
	if e.hooks.Switching(e.selfOf(sessionID)) {
		e.checkLater(row)
		return nil
	}
	if running && (attempt.Legacy || len(attempt.Native) == 0 || row.State == RowAccepted) {
		e.checkLater(row)
		return nil
	}
	events, readErr := e.readHistory(background, sessionID)
	if !e.currentRow(row) || row.Attempt != attempt {
		return nil
	}
	if attempt.Legacy || row.State == RowStaged {
		if attempt.Legacy && readErr != nil {
			e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, true)
			return nil
		}
		var found *loggedTurn
		if readErr == nil {
			turns := turnsOf(events)
			for i := len(turns) - 1; i >= 0; i-- {
				t := turns[i]
				if slices.ContainsFunc(t.took, func(s Source) bool {
					if attempt.Legacy {
						return s.ExchangeID == row.ID
					}
					return tokenOf(s) == attempt.Token
				}) {
					found = &t
					break
				}
			}
		}
		refused := found != nil && found.reason != nil && found.reason.Kind == EndError && found.reason.Error != nil &&
			refusedBeforeInput[e.failureCode(*found.reason.Error)] && len(found.texts) == 0
		if found == nil || refused {
			ag, err := e.agentLocked(background, sessionID)
			if err == nil && ag.running {
				e.checkLater(row)
				return nil
			}
			if err == nil {
				for _, m := range slices.Concat(ag.nextStep, ag.nextTurn) {
					if sourceOf(m).ExchangeID == row.ID {
						e.removeLocked(ag, m.ID)
					}
				}
			}
			e.reset(row, false)
			e.touch(FieldInbox, row.ID)
			if err := e.save(true); err != nil {
				return err
			}
			e.inboxNow()
			return nil
		}
		// A recorded user message alone only proves the inbox staged it.
		if (found.reason != nil && found.reason.Kind == EndCompleted) || len(found.texts) > 0 {
			t := found.turn
			row.Attempt.Turn = &t
			e.accept(row, nil)
			return e.settleRecovered(row, *found)
		}
		e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, found.reason == nil)
		return nil
	}
	if readErr != nil {
		if row.AcceptedAt != 0 {
			e.blocked(row, "REPLY_UNKNOWN", false, true)
		} else {
			e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, true)
		}
		return nil
	}
	history := turnsOf(events)
	var turn *loggedTurn
	for i := len(history) - 1; i >= 0; i-- {
		t := history[i]
		if attempt.Steered {
			if attempt.Turn != nil && t.turn == *attempt.Turn {
				turn = &t
				break
			}
			continue
		}
		if slices.ContainsFunc(t.took, func(s Source) bool { return tokenOf(s) == attempt.Token && attempt.Token != "" }) {
			turn = &t
			break
		}
	}
	last := turn != nil && turn.turn == history[len(history)-1].turn
	recoverable := last && (turn.reason == nil || RestartInterrupted(*turn.reason))
	if turn != nil && turn.reason != nil {
		if outcome, ok := OutcomeOf(*turn.reason); ok && outcome.Status == "stopped" {
			e.stopRow(row)
			return e.save(true)
		}
	}
	native := len(attempt.Native) > 0
	if (row.AcceptedAt != 0 || !native) && turn != nil && turn.reason != nil && turn.reason.Kind == EndCompleted {
		e.accept(row, nil)
		return e.settleRecovered(row, *turn)
	}
	if !native && row.AcceptedAt == 0 && turn != nil && turn.reason != nil && turn.reason.Kind == EndError && turn.reason.Error != nil &&
		refusedBeforeInput[e.failureCode(*turn.reason.Error)] && len(turn.texts) == 0 {
		e.blocked(row, e.failureCode(*turn.reason.Error), true, false)
		return nil
	}
	if native {
		// The CLI keeps the input with its marker: its own history says whether it
		// took the delivery and what it answered (inbox.md §5.2).
		read, done := e.readNative(row, sessionID)
		if !done {
			return nil
		}
		if read.found {
			live, has := e.liveTurn(sessionID)
			if a := e.agents[sessionID]; a != nil && a.running && !activeRow(row, sessionID, live, has) {
				// A prompt of the user started while the history was read.
				e.checkLater(row)
				return nil
			}
			e.accept(row, mustJSON(map[string]string{"turnId": read.seen.TurnID}))
			if activeRow(row, sessionID, live, has) {
				return nil
			}
			switch read.seen.Status {
			case "completed":
				return e.settleRecovered(row, loggedTurn{reason: &EndReason{Kind: EndCompleted}, texts: []string{read.seen.Text}})
			case "inProgress":
				e.checkLater(row)
				return nil
			}
			closed := last && turn.reason != nil && turn.reason.Kind == EndError && read.seen.Status == "interrupted"
			if !(recoverable || closed) || !e.continueAccepted(row, *turn) {
				e.blocked(row, "REPLY_UNKNOWN", false, false)
			}
			return nil
		}
	}
	if recoverable && e.continueAccepted(row, *turn) {
		return nil
	}
	if row.AcceptedAt != 0 {
		e.blocked(row, "REPLY_UNKNOWN", false, native || turn == nil || turn.reason == nil)
	} else {
		e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, true)
	}
	return nil
}

// settleRecovered answers a recovered request from the turn that did it (inbox.md §5.4).
func (e *Engine) settleRecovered(row *InboxRow, turn loggedTurn) error {
	args := row.Args
	if turn.reason == nil || turn.reason.Kind != EndCompleted {
		e.blocked(row, "REPLY_UNKNOWN", false, false)
		return nil
	}
	if args.Role == "reply" {
		row.Done = true
		row.Check = 0
		e.touch(FieldInbox, row.ID)
		e.later2save()
		return nil
	}
	answered := args.Audience == "user" || slices.ContainsFunc(e.inbox.list(), func(other *InboxRow) bool { return other.Args.ReplyTo == row.ID })
	if answered {
		e.replied(row)
		return e.save(true)
	}
	row.Check = 0
	e.touch(FieldInbox, row.ID)
	e.later2save()
	text := strings.TrimSpace(strings.Join(turn.texts, "\n\n"))
	if text == "" {
		e.blocked(row, "NO_REPLY", false, false)
		return nil
	}
	if err := e.finishRecoveredInbox(row.Attempt.SessionID, args, text); err != nil {
		if e.currentRow(row) && row.State == RowAccepted {
			// The engine already did the work. Retry preparing its reply without
			// putting the original input back in the queue.
			e.checkLater(row)
			e.later2save()
		}
		return err
	}
	return nil
}

// finishRecoveredInbox answers a recovered request (turns.js finishRecoveredInbox).
func (e *Engine) finishRecoveredInbox(sessionID string, args Delivery, reply string) error {
	if fail, ok := e.hooks.(interface {
		FinishRecoveredInbox(sessionID, exchangeID string) error
	}); ok {
		if err := fail.FinishRecoveredInbox(sessionID, args.ExchangeID); err != nil {
			return err
		}
	}
	name := e.botName(e.selfOf(sessionID))
	message, err := e.relayMessage(args)
	if err != nil {
		return err
	}
	source := sourceOf(message)
	work := workOf(&source)
	if e.waitsWork(work) {
		e.holdWork(work, reply)
		return nil
	}
	said := reply
	if e.ownsWork(e.selfOf(sessionID), work) {
		said = e.answerText(work, reply, name)
	}
	var long *LongText
	if utf16Len(said) > MessageInlineMax {
		if l, ok := e.hooks.AttachLong(said, "Answer from "+name+".txt"); ok {
			long = &l
		}
	}
	e.queueReply(source.ExchangeID, sessionID, source, said, long)
	return nil
}

// queueReply admits the reply to an accepted request (inbox.md §4.6): reply/<id>,
// idempotent.
func (e *Engine) queueReply(id, sessionID string, target Source, text string, long *LongText) bool {
	row := e.inbox.rows[id]
	if row == nil || row.AcceptedAt == 0 || terminalState(row.State) {
		return false
	}
	replyID := "reply/" + id
	if e.inbox.rows[replyID] != nil {
		return true
	}
	recipient := row.Args.From
	toPart := target.SenderPart
	if toPart == "" {
		toPart = e.chatOf(recipient)
	}
	if _, ok := e.botOf(recipient); !ok {
		e.stopRow(row)
		_ = e.save(true)
		return true
	}
	work := e.closeWork(id, e.botName(row.Args.To), text)
	body := text
	args := Delivery{From: row.Args.To, FromPart: sessionID, To: recipient, SessionID: toPart, Role: "reply", ReplyTo: id,
		ExchangeID: replyID, Work: work, Initiator: e.origin.delegate(sessionID, row.Args.To)}
	if long != nil {
		body = long.Text
		args.Files, args.Length = long.Files, long.Length
	}
	args.Text = body
	e.inbox.admitting[replyID] = true
	reply := e.makeRow(args)
	e.inbox.put(reply)
	e.touch(FieldInbox, replyID)
	e.replied(row)
	_ = e.save(true)
	delete(e.inbox.admitting, replyID)
	e.inboxNow()
	return true
}

// --- the engine's side of the inbox -----------------------------------------------

// inboxStreamStart filters a model request of a Bot session (inbox.md §4.4): stale
// attempts leave the input, and the row this request delivers starts sending.
func (e *Engine) inboxStreamStart(sessionID string, req *llm.Request) (*InboxRow, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.inboxOn() || req.Purpose != "" || !e.owner(sessionID).botSession() {
		return nil, nil
	}
	turn, has := e.liveTurn(sessionID)
	var row *InboxRow
	kept := req.Messages[:0:0]
	for _, m := range req.Messages {
		s := sourceOf(m)
		if s.Kind != KindBot || s.ExchangeID == "" {
			kept = append(kept, m)
			continue
		}
		record := e.inbox.rows[s.ExchangeID]
		token := tokenOf(s)
		switch {
		case token == "":
			if record == nil || !record.LegacyInput || (record.Attempt != nil && record.Attempt.Legacy && record.AcceptedAt != 0) {
				kept = append(kept, m)
			}
		case record == nil:
		case record.Attempt == nil || record.Attempt.Token != token:
			if record.Resume != nil && slices.Contains(record.Resume.Tokens, token) {
				kept = append(kept, m)
			}
		case record.AcceptedAt != 0:
			kept = append(kept, m)
		case record.State != RowStaged || !activeRow(record, sessionID, turn, has):
		default:
			row = record
			kept = append(kept, m)
		}
	}
	req.Messages = kept
	if row == nil {
		return nil, nil
	}
	row.State = RowSending
	row.Attempt.Provider = req.Provider
	e.touch(FieldInbox, row.ID)
	if err := e.save(true); err != nil {
		if e.currentRow(row) && row.State == RowSending {
			e.blocked(row, e.errCode(err), true, false)
		}
		return nil, err
	}
	return row, nil
}

// inboxStreamFailed: a call refused before it read any input sends the row back
// to the queue.
func (e *Engine) inboxStreamFailed(row *InboxRow, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.currentRow(row) || row.State != RowSending {
		return
	}
	if code := e.errCode(err); refusedBeforeInput[code] {
		e.blocked(row, code, true, false)
	}
}

// inboxStream accepts its row at the first content the model streams; a CLI that
// names its turn accepts it through the delivery instead (native).
type inboxStream struct {
	llm.Stream
	e      *Engine
	row    *InboxRow
	native bool
}

func (s *inboxStream) Recv() (llm.Chunk, error) {
	c, err := s.Stream.Recv()
	e := s.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.currentRow(s.row) || s.row.State != RowSending {
		return c, err
	}
	if err != nil {
		if f := failureOf(err); f != nil {
			if code := e.failureCode(*f); refusedBeforeInput[code] {
				e.blocked(s.row, code, true, false)
			}
		}
		return c, err
	}
	switch c.Type {
	case llm.ChunkFinish:
		if c.Finish != nil && c.Finish.Kind == llm.FinishError {
			if c.Finish.Failure != nil {
				if code := e.failureCode(*c.Finish.Failure); refusedBeforeInput[code] {
					e.blocked(s.row, code, true, false)
				}
			}
		} else if !s.native && (c.Finish == nil || c.Finish.Kind != llm.FinishAborted) {
			e.accept(s.row, nil)
		}
	case llm.ChunkTextDelta, llm.ChunkReasoningDelta, llm.ChunkToolCallDelta, llm.ChunkUsage:
		if !s.native {
			e.accept(s.row, nil)
		}
	}
	return c, err
}

// inboxClaimed: the turn that took a staged row (agent/inbox/claimed).
func (e *Engine) inboxClaimed(sessionID string, m Message, turn int64) {
	if !e.inboxOn() {
		return
	}
	s := sourceOf(m)
	row := e.inbox.rows[s.ExchangeID]
	if row == nil || row.State != RowStaged || row.Attempt == nil || row.Attempt.Token != tokenOf(s) {
		return
	}
	t := turn
	row.Attempt.SessionID, row.Attempt.Turn = sessionID, &t
	row.Args.SessionID = sessionID
	e.touch(FieldInbox, row.ID)
	e.later2save()
}

// inboxIdle: an idle session's staged rows are checked at once.
func (e *Engine) inboxIdle(sessionID string) {
	if !e.inboxOn() || !e.owner(sessionID).botSession() {
		return
	}
	for _, row := range e.inbox.list() {
		if row.State == RowStaged && e.forSession(row, sessionID) {
			row.Check = e.now()
			e.touch(FieldInbox, row.ID)
		}
	}
	e.inboxNow()
}

// inboxObserve is the pipeline's inbox stage: model selections wake a Bot's rows,
// and a turn's end moves the rows it took (inbox.md §4.5).
func (e *Engine) inboxObserve(id string, event session.Event) {
	if !e.inboxOn() {
		return
	}
	if event.Type == "model/selection" {
		e.wakeBotInbox(e.selfOf(id))
	}
	if event.Type != session.TypeTurnEnd {
		return
	}
	data := turnEndOf(event)
	reason := data.Reason
	outcome, _ := OutcomeOf(reason)
	cancelled := outcome.Status == "stopped"
	for _, row := range e.inbox.list() {
		if !e.rowActive(row, id, data.Turn) || terminalState(row.State) || row.Done {
			continue
		}
		switch {
		case cancelled:
			e.stopRow(row)
			e.later2save()
		case RestartInterrupted(reason):
			e.inbox.startupChecks[row.ID] = true
			e.checkLater(row)
			e.later2save()
		case row.State == RowAccepted && row.Args.Role == "reply":
			row.Done = true
			e.touch(FieldInbox, row.ID)
			e.later2save()
		case row.State == RowStaged && reason.Kind == EndError:
			e.blocked(row, e.endCode(reason), true, false)
		case row.State == RowSending && !row.Attempt.Steered:
			// A CLI that names the turn it reads a delivery in, and failed before it
			// was told where the turn would be recorded, never read it.
			if len(row.Attempt.Native) == 0 && e.nativeInboxRoute(row.Attempt.Provider) && reason.Kind == EndError {
				e.blocked(row, e.endCode(reason), true, false)
			} else {
				e.blocked(row, "ENGINE_RECEIPT_UNKNOWN", false, true)
			}
		case row.State == RowAccepted && row.Args.Role == "request" && reason.Kind != EndCompleted:
			if reason.Kind == EndAborted && reason.Reason != nil && reason.Reason.Kind == CauseHook &&
				(reason.Reason.Reason == ReasonSteer || reason.Reason.Reason == legacySteer) {
				continue
			}
			code := "REPLY_UNKNOWN"
			if reason.Kind == EndError {
				code = e.endCode(reason)
			}
			e.blocked(row, code, false, false)
		}
	}
	e.inboxNow()
}

func (e *Engine) endCode(reason EndReason) string {
	if reason.Error != nil {
		return e.failureCode(*reason.Error)
	}
	return e.failureCode(llm.Failure{Code: "UNKNOWN"})
}

func (e *Engine) wakeBotInbox(botID string) {
	if botID == "" || !e.inboxWritable() {
		return
	}
	for _, row := range e.inbox.list() {
		if row.Args.To == botID && e.available(row) {
			row.RetryAt = e.now()
			e.touch(FieldInbox, row.ID)
		}
	}
	e.inboxNow()
}

func (e *Engine) stopBotInbox(botID, sessionID string) bool {
	key := e.keyOf(botID, sessionID)
	stopped := false
	for _, row := range e.inbox.list() {
		if row.Conversation == key && row.Args.To == botID && !row.Done && !terminalState(row.State) {
			e.stopRow(row)
			stopped = true
		}
	}
	if stopped {
		e.later2save()
		e.inboxNow()
	}
	return stopped
}

// inboxSteered lists the requests that steered a native turn.
func (e *Engine) inboxSteered(id string, turn int64, acceptedOnly bool) []Source {
	var out []Source
	for _, row := range e.inbox.list() {
		if !e.rowActive(row, id, turn) || !row.Attempt.Steered {
			continue
		}
		if row.State == RowAccepted || (!acceptedOnly && row.State == RowSending) {
			if m, err := e.relayMessage(row.Args); err == nil {
				out = append(out, sourceOf(m))
			}
		}
	}
	return out
}

func (e *Engine) inboxOwnsTurn(id string, turn int64) bool {
	return slices.ContainsFunc(e.inbox.list(), func(row *InboxRow) bool {
		return e.rowActive(row, id, turn) || (row.Resume != nil && row.Resume.SessionID == id && row.Resume.Turn == turn)
	})
}

func (e *Engine) inboxRecovering(id string) bool {
	return slices.ContainsFunc(e.inbox.list(), func(row *InboxRow) bool {
		return e.forSession(row, id) && !terminalState(row.State) &&
			(e.inbox.startupChecks[row.ID] || (row.Resume != nil && row.AcceptedAt == 0 && row.State != RowBlocked))
	})
}

func (e *Engine) inboxFinishVisible(id string) {
	if row := e.inbox.rows[id]; row != nil && row.State == RowAccepted {
		e.replied(row)
		e.later2save()
	}
}

func (e *Engine) inboxCanAnswer(id string) bool {
	row := e.inbox.rows[id]
	return row == nil || row.State == RowAccepted
}

// RecordInboxProgress keeps the progress line of the request a session's running
// turn executes (SEM-INBOX-015): only that recipient may write it.
func (e *Engine) RecordInboxProgress(sessionID, text string, blocked bool) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.live[sessionID]
	if entry == nil || !entry.hasTurn || entry.info == nil || entry.info.Role != "request" || entry.info.Audience == "user" {
		return false, nil
	}
	row := e.inbox.rows[entry.info.ExchangeID]
	if row == nil || row.Args.From == "" || !e.currentRow(row) || !e.rowActive(row, sessionID, entry.turn) || row.State != RowAccepted ||
		row.Args.To != e.selfOf(sessionID) {
		return false, nil
	}
	line := strings.Join(strings.Fields(e.clean(text)), " ")
	line = headOf(line, 500)
	if line == "" {
		return false, remoteError(CodeBadRequest, "Write a progress update.", nil)
	}
	previous := row.Progress
	progress := &InboxProgress{At: e.now(), Text: line, Blocked: blocked}
	row.Progress = progress
	e.touch(FieldInbox, row.ID)
	if err := e.save(true); err != nil {
		if row.Progress == progress {
			row.Progress = previous
		}
		return false, err
	}
	return true, nil
}

// InboxRows returns copies of the inbox rows, in the order they were added.
func (e *Engine) InboxRows() []InboxRow {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []InboxRow
	for _, row := range e.inbox.list() {
		out = append(out, *row)
	}
	return out
}

// pendingBotDeliveries lists the unanswered rows waiting for a session.
func (e *Engine) pendingBotDeliveries(id string) []Delivery {
	var rows []*InboxRow
	for _, row := range e.inbox.list() {
		if e.forSession(row, id) && awaiting(row) {
			rows = append(rows, row)
		}
	}
	slices.SortStableFunc(rows, func(a, b *InboxRow) int { return int(a.Sequence - b.Sequence) })
	out := make([]Delivery, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Args)
	}
	return out
}

// inboxOutstanding is the last unanswered request from a sender's conversation to
// a recipient: follow-ups go to the same conversation.
func (e *Engine) inboxOutstanding(senderID, recipientID, fromPart string) (string, string) {
	source := e.keyOf(senderID, fromPart)
	rows := e.inbox.list()
	for i := len(rows) - 1; i >= 0; i-- {
		args := rows[i].Args
		if args.Role != "request" || terminalState(rows[i].State) || args.From != senderID || args.To != recipientID ||
			e.keyOf(senderID, args.FromPart) != source {
			continue
		}
		if head := e.conversationHead(recipientID, args.SessionID); head != "" {
			return head, rows[i].ID
		}
	}
	return "", ""
}

// inboxOrigins are the requests b sent to a, as delivered records.
func (e *Engine) inboxOrigins(a, b string) []Delivery {
	var out []Delivery
	for _, row := range e.inbox.list() {
		if row.Args.Role == "request" && row.Args.From == b && row.Args.To == a {
			out = append(out, row.Args)
		}
	}
	return out
}

// inboxStatusForBot are the last three rows a viewer and a Bot exchanged, for list_bots.
func (e *Engine) inboxStatusForBot(id, viewer string) []string {
	var rows []*InboxRow
	for _, row := range e.inbox.list() {
		related := (row.Args.From == viewer && row.Args.To != viewer) || (row.Args.To == viewer && row.Args.From != viewer)
		if row.Args.To == id && related {
			rows = append(rows, row)
		}
	}
	var out []string
	for _, row := range rows[max(0, len(rows)-3):] {
		out = append(out, "  message "+row.ID+" (#"+strconv.FormatInt(row.Sequence, 10)+"): "+statusLine(row))
	}
	return out
}

// InboxStatusForBot are the inbox lines list_bots shows for a Bot.
func (e *Engine) InboxStatusForBot(id, viewer string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inboxStatusForBot(id, viewer)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// inboxPort is the Bot inbox as the engine's routing reads it: the engine's own
// when it runs one (Config.Store), else the host's hooks.
type inboxPort interface {
	InboxHas(exchangeID string) bool
	InboxCanAnswer(exchangeID string) bool
	InboxFinishVisible(exchangeID string)
	InboxReply(exchangeID, sessionID string, source Source, text string, long *LongText)
	InboxSteered(sessionID string, turn int64) []Source
	InboxOwnsTurn(sessionID string, turn int64) bool
	InboxRecovering(sessionID string) bool
	StopBotInbox(botID, sessionID string) bool
	WakeBotInbox(botID string)
	BootBotInbox()
}

type engineInbox struct{ e *Engine }

func (e *Engine) ib() inboxPort {
	if e.inboxEnabled {
		return engineInbox{e}
	}
	return e.hooks
}

func (p engineInbox) InboxHas(id string) bool       { return p.e.inbox.rows[id] != nil }
func (p engineInbox) InboxCanAnswer(id string) bool { return p.e.inboxCanAnswer(id) }
func (p engineInbox) InboxFinishVisible(id string)  { p.e.inboxFinishVisible(id) }
func (p engineInbox) InboxReply(id, sessionID string, source Source, text string, long *LongText) {
	p.e.queueReply(id, sessionID, source, text, long)
}
func (p engineInbox) InboxSteered(id string, turn int64) []Source {
	return p.e.inboxSteered(id, turn, true)
}
func (p engineInbox) InboxOwnsTurn(id string, turn int64) bool { return p.e.inboxOwnsTurn(id, turn) }
func (p engineInbox) InboxRecovering(id string) bool           { return p.e.inboxRecovering(id) }
func (p engineInbox) StopBotInbox(botID, id string) bool       { return p.e.stopBotInbox(botID, id) }
func (p engineInbox) WakeBotInbox(botID string)                { p.e.wakeBotInbox(botID) }
func (p engineInbox) BootBotInbox() {
	p.e.inboxBoot()
	p.e.inboxNow()
}

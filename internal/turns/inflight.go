package turns

// Delivery and restart recovery (turns.md §3.4, §11, §13.4; core/delivery.js and
// core/resume.js). Each running Bot turn, each delivery until a turn takes it up and
// each user input until a turn reads it is noted in the inflight document; what is
// still noted at the next start is picked up once.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
)

// Inflight is the inflight document: {turns, queued, inputs} (turns.md §11.1).
type Inflight struct {
	Turns  map[string]TurnRecord   `json:"turns"`
	Queued map[string][]QueuedItem `json:"queued"`
	Inputs map[string][]InputItem  `json:"inputs"`
}

// TurnRecord is a running Bot turn.
type TurnRecord struct {
	BotID           string          `json:"botId,omitempty"`
	RoomID          string          `json:"roomId,omitempty"`
	Turn            *int64          `json:"turn,omitempty"`
	Since           int64           `json:"since"`
	Trigger         *Source         `json:"trigger,omitempty"`
	Joined          []Joined        `json:"joined,omitempty"`
	Initiator       *Origin         `json:"initiator,omitempty"`
	Approval        *Approval       `json:"approval,omitempty"`
	QuestionReplies []QuestionReply `json:"questionReplies,omitempty"`
	GoalID          string          `json:"goalId,omitempty"`
}

// Approval is an approval a turn waited for.
type Approval struct {
	Tool   string `json:"tool,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// QuestionReply is a question card answer a turn read.
type QuestionReply struct {
	MessageID string `json:"messageId"`
	CallID    string `json:"callId,omitempty"`
}

// QueuedItem is a delivery no turn has read yet.
type QueuedItem struct {
	At      int64    `json:"at"`
	Args    Delivery `json:"args"`
	Claimed *Claim   `json:"claimed,omitempty"`
}

// Claim is the turn that took a delivery up.
type Claim struct {
	SessionID string `json:"sessionId"`
	Turn      int64  `json:"turn"`
}

// InputItem is a user input waiting in a Bot session's inbox.
type InputItem struct {
	Message Message `json:"message"`
	Turn    *int64  `json:"turn,omitempty"`
}

// readInflight reads the document the way resume.js readNotes does: lists keep
// only entries with an exchange id (queued) or a message id (inputs).
func readInflight(raw []byte) Inflight {
	doc := Inflight{Turns: map[string]TurnRecord{}, Queued: map[string][]QueuedItem{}, Inputs: map[string][]InputItem{}}
	var parsed struct {
		Turns  map[string]json.RawMessage `json:"turns"`
		Queued map[string]json.RawMessage `json:"queued"`
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return doc
	}
	for id, value := range parsed.Turns {
		var record TurnRecord
		if json.Unmarshal(value, &record) == nil {
			doc.Turns[id] = record
		}
	}
	for id, value := range parsed.Queued {
		var items []json.RawMessage
		if json.Unmarshal(value, &items) != nil {
			continue
		}
		list := []QueuedItem{}
		for _, item := range items {
			var q QueuedItem
			if json.Unmarshal(item, &q) == nil && q.Args.ExchangeID != "" {
				list = append(list, q)
			}
		}
		doc.Queued[id] = list
	}
	for id, value := range parsed.Inputs {
		var items []json.RawMessage
		if json.Unmarshal(value, &items) != nil {
			continue
		}
		list := []InputItem{}
		for _, item := range items {
			var in InputItem
			if json.Unmarshal(item, &in) == nil && in.Message.ID != "" {
				list = append(list, in)
			}
		}
		doc.Inputs[id] = list
	}
	return doc
}

// SettingsJournal keeps the inflight document in the main database's settings
// table under the name inflight, where the import put the JS host's inflight.json
// (turns.md §13.4).
type SettingsJournal struct{ Home *store.Home }

const inflightSetting = "inflight"

func (j SettingsJournal) Load(ctx context.Context) (Inflight, error) {
	var data string
	err := j.Home.Main.QueryRowContext(ctx, "SELECT data FROM settings WHERE name = ?", inflightSetting).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return readInflight(nil), nil
	}
	if err != nil {
		return Inflight{}, err
	}
	return readInflight([]byte(data)), nil
}

// Save writes the document in one committed transaction.
func (j SettingsJournal) Save(ctx context.Context, doc Inflight) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = j.Home.Main.ExecContext(ctx, `INSERT INTO settings(name, data) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET data = excluded.data`, inflightSetting, string(raw))
	return err
}

type resumeState struct {
	interrupted Inflight
	turns       map[string]TurnRecord
	queued      map[string][]QueuedItem
	inputs      map[string][]InputItem
	pending     map[string]bool
	moving      map[string]bool
	stopped     bool
	started     bool
	timer       Timer
}

func (r *resumeState) init() {
	r.interrupted = readInflight(nil)
	r.turns, r.queued, r.inputs = map[string]TurnRecord{}, map[string][]QueuedItem{}, map[string][]InputItem{}
	r.pending, r.moving = map[string]bool{}, map[string]bool{}
}

var inputKinds = []string{KindUser, KindSchedule, KindQuestionReply}

// Start reads what the last run left in the inflight document, before this run
// notes anything, and schedules its recovery: after ResumeDelay when there is
// anything to pick up, retried every RetryDelay until it is all done.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resume.started {
		return nil
	}
	e.resume.started = true
	if e.cfg.Journal != nil {
		doc, err := e.cfg.Journal.Load(ctx)
		if err != nil {
			return err
		}
		r := &e.resume
		r.interrupted = doc
		r.queued = doc.Queued
		r.inputs = doc.Inputs
		for _, ids := range [][]string{slices.Collect(maps.Keys(doc.Turns)), slices.Collect(maps.Keys(doc.Queued)), slices.Collect(maps.Keys(doc.Inputs))} {
			for _, id := range ids {
				r.pending[id] = true
			}
		}
	}
	if err := e.loadDurable(ctx); err != nil {
		return err
	}
	e.reconcileLostWorks()
	delay := time.Duration(0)
	if len(e.resume.pending) > 0 {
		delay = e.cfg.ResumeDelay
	}
	e.scheduleRecovery(delay)
	if e.inboxEnabled {
		e.inboxBoot()
		e.inboxNow()
	}
	return nil
}

func (e *Engine) scheduleRecovery(delay time.Duration) {
	if e.resume.stopped {
		return
	}
	e.resume.timer = e.cfg.AfterFunc(delay, func() {
		if err := e.Recover(background); err != nil {
			e.warn("godbot: recovering interrupted work failed: %s", err)
			e.mu.Lock()
			e.scheduleRecovery(e.cfg.RetryDelay)
			e.mu.Unlock()
		}
	})
}

// RecoveryPending lists the sessions recovery has not finished with.
func (e *Engine) RecoveryPending() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.resume.pending))
}

// RestartWorks lists work carried by turns and deliveries recovery will pick up
// (resume.js hasRestartWork).
func (e *Engine) RestartWorks() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := &e.resume
	result := map[string]bool{}
	add := func(id string) {
		if id != "" {
			result[id] = true
		}
	}
	for id := range r.pending {
		record, ok := r.interrupted.Turns[id]
		if !ok {
			record = r.turns[id]
		}
		add(workOf(record.Trigger))
		for _, item := range record.Joined {
			add(workOf(&item.Info))
		}
		for _, item := range append(slices.Clone(r.interrupted.Queued[id]), r.queued[id]...) {
			add(item.Args.ExchangeID)
			add(item.Args.Work)
		}
	}
	return result
}

// Inflight returns the document as it is noted now.
func (e *Engine) Inflight() Inflight {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inflightDoc()
}

func (e *Engine) inflightDoc() Inflight {
	r := &e.resume
	turns := maps.Clone(r.interrupted.Turns)
	if turns == nil {
		turns = map[string]TurnRecord{}
	}
	maps.Copy(turns, r.turns)
	return Inflight{Turns: turns, Queued: cloneLists(r.queued), Inputs: cloneLists(r.inputs)}
}

func cloneLists[T any](m map[string][]T) map[string][]T {
	out := make(map[string][]T, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// persist writes the document; a read-only host does not. The write is committed
// before persist returns, so a delivery noted here is on disk before it goes out.
func (e *Engine) persist() error {
	if e.resume.stopped || e.readOnly() || e.cfg.Journal == nil {
		return nil
	}
	if err := e.cfg.Journal.Save(background, e.inflightDoc()); err != nil {
		e.warn("godbot: noting running turns failed: %s", err)
		return err
	}
	return nil
}

func (e *Engine) updateRecord(id string, change func(*TurnRecord) *TurnRecord) {
	current, ok := e.resume.turns[id]
	var in *TurnRecord
	if ok {
		copied := current
		in = &copied
	}
	next := change(in)
	if next == nil && !ok {
		return
	}
	if next == nil {
		delete(e.resume.turns, id)
	} else {
		e.resume.turns[id] = *next
	}
	_ = e.persist()
}

func (e *Engine) forgetQueued(exchangeID string) {
	for _, id := range slices.Sorted(maps.Keys(e.resume.queued)) {
		list := e.resume.queued[id]
		at := slices.IndexFunc(list, func(item QueuedItem) bool { return item.Args.ExchangeID == exchangeID })
		if at < 0 {
			continue
		}
		rest := slices.Delete(slices.Clone(list), at, at+1)
		if len(rest) == 0 {
			delete(e.resume.queued, id)
		} else {
			e.resume.queued[id] = rest
		}
		_ = e.persist()
		return
	}
}

// claimQueued records the turn that took a delivery up: only that turn settles it.
func (e *Engine) claimQueued(exchangeID, sessionID string, turn int64) {
	for _, id := range slices.Sorted(maps.Keys(e.resume.queued)) {
		list := e.resume.queued[id]
		at := slices.IndexFunc(list, func(item QueuedItem) bool { return item.Args.ExchangeID == exchangeID })
		if at < 0 {
			continue
		}
		if c := list[at].Claimed; c != nil && c.SessionID == sessionID && c.Turn == turn {
			return
		}
		list = slices.Clone(list)
		list[at].Claimed = &Claim{SessionID: sessionID, Turn: turn}
		e.resume.queued[id] = list
		_ = e.persist()
		return
	}
}

func (e *Engine) restartCheckpoint(sessionID string, turn int64) bool {
	if checker, ok := e.hooks.(interface {
		RestartCheckpoint(sessionID string, turn int64) bool
	}); ok {
		return checker.RestartCheckpoint(sessionID, turn)
	}
	return false
}

func (e *Engine) restartCut(sessionID string, reason EndReason, turn int64) bool {
	return e.closed || RestartInterrupted(reason) || (LegacyNativeClose(reason) && e.restartCheckpoint(sessionID, turn))
}

// settleClaimed: a delivery is settled when the turn that took it up ends, however
// it ended; only a turn a restart cut keeps it (SEM-RES-002).
func (e *Engine) settleClaimed(sessionID string, event session.Event) {
	data := turnEndOf(event)
	if e.restartCut(sessionID, data.Reason, data.Turn) {
		return
	}
	var settled []string
	for _, id := range slices.Sorted(maps.Keys(e.resume.queued)) {
		for _, item := range e.resume.queued[id] {
			if item.Claimed != nil && item.Claimed.SessionID == sessionID && item.Claimed.Turn == data.Turn {
				settled = append(settled, item.Args.ExchangeID)
			}
		}
	}
	for _, exchangeID := range settled {
		e.forgetQueued(exchangeID)
	}
}

func (e *Engine) noteQueued(sessionID string, d Delivery) error {
	if slices.ContainsFunc(e.resume.queued[sessionID], func(item QueuedItem) bool { return item.Args.ExchangeID == d.ExchangeID }) {
		return nil
	}
	e.resume.queued[sessionID] = append(slices.Clone(e.resume.queued[sessionID]), QueuedItem{At: e.now(), Args: d})
	return e.persist()
}

func (e *Engine) moveQueued(sessionID string, d Delivery) {
	e.forgetQueued(d.ExchangeID)
	d.SessionID = sessionID
	_ = e.noteQueued(sessionID, d)
}

func (e *Engine) restartDeliveryPending(resumeOf string) bool {
	for _, list := range e.resume.queued {
		if slices.ContainsFunc(list, func(item QueuedItem) bool { return item.Args.ResumeOf == resumeOf }) {
			return true
		}
	}
	return false
}

func (e *Engine) discardInput(id string, remove func(InputItem) bool) {
	before := e.resume.inputs[id]
	after := slices.DeleteFunc(slices.Clone(before), remove)
	if len(after) == len(before) {
		return
	}
	if len(after) == 0 {
		delete(e.resume.inputs, id)
	} else {
		e.resume.inputs[id] = after
	}
	_ = e.persist()
}

func (e *Engine) onInserted(id string, m Message) {
	if !e.owner(id).botSession() || !slices.Contains(inputKinds, sourceOf(m).Kind) || m.ID == "" {
		return
	}
	if slices.ContainsFunc(e.resume.inputs[id], func(item InputItem) bool { return item.Message.ID == m.ID }) {
		return
	}
	e.resume.inputs[id] = append(slices.Clone(e.resume.inputs[id]), InputItem{Message: m})
	_ = e.persist()
}

func (e *Engine) onClaimed(id string, m Message, turn int64) {
	if s := sourceOf(m); s.relay() && s.ExchangeID != "" {
		e.claimQueued(s.ExchangeID, id, turn)
	}
	list := e.resume.inputs[id]
	at := slices.IndexFunc(list, func(item InputItem) bool { return item.Message.ID == m.ID })
	if at < 0 {
		return
	}
	list = slices.Clone(list)
	t := turn
	list[at].Turn = &t
	e.resume.inputs[id] = list
	_ = e.persist()
}

func (e *Engine) onDiscarded(id string, m Message) {
	if e.closed || e.resume.moving[m.ID] {
		return
	}
	if s := sourceOf(m); s.relay() && s.ExchangeID != "" {
		e.forgetQueued(s.ExchangeID)
	}
	if m.ID != "" {
		e.discardInput(id, func(item InputItem) bool { return item.Message.ID == m.ID })
	}
}

// triggerOf keeps the trigger fields a resumed turn needs to answer the same sender.
func triggerOf(info *Source) *Source {
	if info == nil {
		return nil
	}
	return &Source{Role: info.Role, ExchangeID: info.ExchangeID, ReplyTo: info.ReplyTo, BoardInline: info.BoardInline,
		SenderSessionID: info.SenderSessionID, SenderPart: info.SenderPart, RoomID: info.RoomID, Work: info.Work,
		Audience: info.Audience, AskedBy: info.AskedBy, SenderRoomID: info.SenderRoomID}
}

// resumeStage is stage 6 of the pipeline: the inflight notes, read after turn
// tracking claimed the turn's trigger.
func (e *Engine) resumeStage(id string, owner Owner, event session.Event) {
	if event.Type == session.TypeUserMessage {
		m := userMessageOf(event)
		if s := sourceOf(m); s.relay() && s.ExchangeID != "" {
			e.forgetQueued(s.ExchangeID)
		}
		if m.ID != "" {
			e.discardInput(id, func(item InputItem) bool { return item.Message.ID == m.ID })
		}
	}
	if event.Type == session.TypeTurnEnd {
		e.settleClaimed(id, event)
	}
	if !owner.botSession() {
		return
	}
	entry := e.live[id]
	switch event.Type {
	case session.TypeTurnStart:
		turn, _ := turnNumber(event)
		record := TurnRecord{BotID: owner.BotID, Turn: &turn, Since: event.Time}
		if owner.Kind == GroupMember {
			record.RoomID = owner.RoomID
		}
		if entry != nil {
			record.Trigger = triggerOf(entry.info)
			record.Joined = slices.Clone(entry.joined)
		}
		e.updateRecord(id, func(*TurnRecord) *TurnRecord { return &record })
	case session.TypeUserMessage:
		m := userMessageOf(event)
		source := sourceOf(m)
		if source.botGoal() {
			e.updateRecord(id, func(r *TurnRecord) *TurnRecord {
				if r != nil {
					r.GoalID = source.GoalID
				}
				return r
			})
			return
		}
		if !source.relay() && !slices.Contains(inputKinds, source.Kind) {
			return
		}
		initiator := e.origin.current(id)
		e.updateRecord(id, func(r *TurnRecord) *TurnRecord {
			if r == nil {
				return nil
			}
			if entry != nil && entry.info != nil && r.Trigger == nil {
				r.Trigger = triggerOf(entry.info)
			}
			if entry != nil && len(entry.joined) > 0 {
				r.Joined = slices.Clone(entry.joined)
			}
			r.Initiator = initiator
			if source.Kind == KindQuestionReply && source.Outcome == "answered" && m.ID != "" {
				r.QuestionReplies = append(r.QuestionReplies, QuestionReply{MessageID: m.ID, CallID: source.CallID})
			}
			return r
		})
	case session.TypeTurnEnd:
		data := turnEndOf(event)
		if RestartInterrupted(data.Reason) || (LegacyNativeClose(data.Reason) && e.restartCheckpoint(id, data.Turn)) {
			return
		}
		e.discardInput(id, func(item InputItem) bool { return item.Turn != nil && *item.Turn == data.Turn })
		e.updateRecord(id, func(*TurnRecord) *TurnRecord { return nil })
	}
}

// NoteApproval records or clears the approval a turn waits for; a restart names it
// when the turn is picked up (SEM-RES-008).
func (e *Engine) NoteApproval(sessionID string, approval *Approval) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.updateRecord(sessionID, func(r *TurnRecord) *TurnRecord {
		if r == nil {
			return nil
		}
		if approval == nil {
			if !e.closed {
				r.Approval = nil
			}
			return r
		}
		r.Approval = approval
		return r
	})
}

// stopRestartWork drops a session's recovery: its turn is not picked up and its
// deliveries and inputs are not sent again (SEM-RES-011).
func (e *Engine) stopRestartWork(id string) bool {
	r := &e.resume
	if !r.pending[id] {
		return false
	}
	delete(r.pending, id)
	if record, ok := r.interrupted.Turns[id]; ok && record.Turn != nil {
		e.hooks.MarkRestartNeedsRetry(id, *record.Turn)
	} else {
		e.hooks.MarkRestartNeedsRetry(id, 0)
	}
	delete(r.interrupted.Turns, id)
	delete(r.queued, id)
	delete(r.inputs, id)
	_ = e.persist()
	return true
}

// Deliver records the delivery in inflight, then the inbox, and returns the
// exchange id (turns.md §3.4).
func (e *Engine) Deliver(ctx context.Context, d Delivery) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deliverLocked(ctx, d)
}

// deliverLocked is the delivery as resume.js wraps it: noted before it is sent; a
// reply to a part is moved to the conversation it resolves to; a delivery whose Bot
// is gone is dropped.
func (e *Engine) deliverLocked(ctx context.Context, d Delivery) (string, error) {
	if d.Role == "room" && d.RoundStart > 0 {
		owner := e.owner(d.SessionID)
		if owner.RoomID != d.RoomID || owner.BotID != d.To {
			return "", errors.New("the member's group session changed before delivery")
		}
	}
	if d.ExchangeID == "" {
		d.ExchangeID = e.cfg.NewID()
	}
	sessionID := d.SessionID
	if sessionID == "" {
		switch {
		case d.ReplyPart == nil:
			sessionID = e.chatOf(d.To)
		case *d.ReplyPart != "":
			sessionID = *d.ReplyPart
		default:
			sessionID = d.ExchangeID
		}
	}
	if err := e.noteQueued(sessionID, d); err != nil {
		return "", fmt.Errorf("the delivery could not be noted: %w", err)
	}
	var err error
	if d.SessionID == "" && d.ReplyPart != nil {
		var target string
		target, err = e.sessionFor(ctx, sessionID, d)
		if err == nil {
			e.moveQueued(target, d)
			d.SessionID = target
			_, err = e.deliverCore(ctx, d)
		}
	} else {
		_, err = e.deliverCore(ctx, d)
	}
	if err != nil {
		if _, ok := e.botOf(d.To); !ok {
			e.forgetQueued(d.ExchangeID)
		}
		return "", err
	}
	return d.ExchangeID, nil
}

// Ledger is the pair ledger of Bot exchanges (core/ledger.js, P2.6): written before
// a message goes out, marked delivered after.
type Ledger interface {
	RecordExchange(d Delivery) error
	ExchangeDelivered(d Delivery, sessionID string)
}

// deliverCore is core/delivery.js deliver.
func (e *Engine) deliverCore(ctx context.Context, d Delivery) (string, error) {
	if _, ok := e.botOf(d.To); !ok {
		return "", fmt.Errorf("unknown Bot %s", d.To)
	}
	target := d.SessionID
	if target == "" {
		target = e.chatOf(d.To)
	}
	ledger, _ := e.hooks.(Ledger)
	exchangeRole := d.Role == "request" || d.Role == "reply" || d.Role == "stopped"
	booked := ledger != nil && d.From != "" && (d.RecordExchange == nil || *d.RecordExchange) && exchangeRole && !d.Deferred && !d.Resumed && !d.Retried
	if _, ok := e.botOf(d.From); !ok {
		booked = false
	}
	if booked {
		if err := ledger.RecordExchange(d); err != nil {
			return "", err
		}
	}
	a, err := e.agentLocked(ctx, target)
	if err != nil {
		return "", err
	}
	if d.ResumeOf != "" && !e.restartDeliveryPending(d.ResumeOf) {
		return "", nil
	}
	message, err := e.relayMessage(d)
	if err != nil {
		return "", err
	}
	switch {
	case d.Steer:
		err = e.steerLocked(a, message)
	case d.ResumeOf != "":
		err = e.sendRestartContinuation(a, message)
	default:
		err = e.followupLocked(a, message)
	}
	if err != nil {
		return "", err
	}
	if booked {
		ledger.ExchangeDelivered(d, target)
	}
	return d.ExchangeID, nil
}

// sessionFor resolves where a noted delivery goes (resume.js sessionFor).
func (e *Engine) sessionFor(ctx context.Context, sessionID string, d Delivery) (string, error) {
	if d.SessionID == "" && d.ReplyPart != nil {
		if _, ok := e.botOf(d.To); !ok {
			return "", errors.New("the receiving Bot no longer exists")
		}
		return e.cfg.Team.ConversationFor(ctx, d.To, *d.ReplyPart)
	}
	owner := e.owner(sessionID)
	if owner.botSession() {
		return sessionID, nil
	}
	if d.RoomID != "" {
		return e.roomSession(d.RoomID, d.To), nil
	}
	if d.SessionID != "" && (d.Role == "request" || d.Role == "reply") {
		return e.cfg.Team.ConversationFor(ctx, d.To, sessionID)
	}
	return e.chatOf(d.To), nil
}

// sendRestartContinuation puts a resumed turn's message ahead of the user input a
// stop left parked, so the interrupted turn runs first (resume.js).
func (e *Engine) sendRestartContinuation(a *agent, m Message) error {
	ids := map[string]bool{}
	for _, item := range e.resume.inputs[a.id] {
		ids[item.Message.ID] = true
	}
	var removed []Message
	if !a.running {
		for _, item := range slices.Clone(a.nextTurn) {
			if ids[item.ID] && e.removeParked(a, item) {
				removed = append(removed, item)
			}
		}
	}
	err := e.followupLocked(a, m)
	for _, item := range removed {
		if appendErr := e.appendTo(a, NextTurn, item); appendErr != nil && err == nil {
			err = appendErr
		}
	}
	return err
}

func (e *Engine) removeParked(a *agent, m Message) bool {
	e.resume.moving[m.ID] = true
	defer delete(e.resume.moving, m.ID)
	return e.removeLocked(a, m.ID)
}

// Recover picks up what a stopped host left (resumeAll, turns.md §11.2): each
// session with notes is recovered; one that cannot be yet stays pending, and
// Recover reports an error so the caller tries again.
func (e *Engine) Recover(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resume.stopped || e.readOnly() {
		return nil
	}
	e.ib().BootBotInbox()
	for _, id := range slices.Sorted(maps.Keys(e.resume.pending)) {
		ok, err := e.recoverSession(ctx, id)
		if err != nil {
			e.warn("godbot: recovery of %s will retry: %s", id, err)
			continue
		}
		if ok {
			delete(e.resume.pending, id)
			e.ib().WakeBotInbox(e.selfOf(id))
		}
	}
	_ = e.persist()
	if len(e.resume.pending) > 0 {
		return fmt.Errorf("recovery of %s is not done", strings.Join(slices.Sorted(maps.Keys(e.resume.pending)), ", "))
	}
	e.failoverAtStartup()
	return nil
}

// readHistory reads a session's whole log; a failed or slow read is no answer.
func (e *Engine) readHistory(ctx context.Context, sessionID string) ([]session.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.HistoryTimeout)
	defer cancel()
	events, err := e.cfg.Log.Read(ctx, sessionID, 0)
	if err != nil {
		return nil, err
	}
	return events, ctx.Err()
}

func (e *Engine) recoverSession(ctx context.Context, id string) (bool, error) {
	r := &e.resume
	record, hasRecord := r.interrupted.Turns[id]
	deliveries := slices.Clone(r.queued[id])
	if !e.owner(id).botSession() {
		e.discardInput(id, func(InputItem) bool { return true })
		if err := e.resendQueued(ctx, id, deliveries, nil); err != nil {
			return false, err
		}
		// A member that left its group since only gets its turn marked for a retry
		// (SEM-RES-010).
		if hasRecord && record.RoomID != "" && record.Turn != nil {
			e.hooks.MarkRestartNeedsRetry(id, *record.Turn)
		}
		delete(r.interrupted.Turns, id)
		return true, nil
	}
	a, err := e.agentLocked(ctx, id)
	if err != nil {
		return false, err
	}
	events, err := e.readHistory(ctx, id)
	if err != nil {
		return false, errors.New("the conversation history is unavailable")
	}
	if r.stopped || !r.pending[id] || e.readOnly() {
		return false, nil
	}
	if hasRecord {
		history := turnsOf(events)
		var last *loggedTurn
		if len(history) > 0 {
			last = &history[len(history)-1]
		}
		var started *loggedTurn
		for i := len(history) - 1; i >= 0; i-- {
			if (record.Turn == nil && history[i].since == record.Since) || (record.Turn != nil && history[i].turn == *record.Turn) {
				started = &history[i]
				break
			}
		}
		if started == nil && record.Turn == nil && record.Trigger != nil && record.Trigger.ExchangeID != "" {
			started = turnOf(events, record.Trigger.ExchangeID)
		}
		managed := started != nil && (e.ib().InboxOwnsTurn(id, started.turn) ||
			slices.ContainsFunc(started.took, func(s Source) bool { return e.ib().InboxHas(s.ExchangeID) || s.botGoal() }))
		if started != nil && !managed {
			switch {
			case started.reason == nil && last != nil && started.turn == last.turn && a.running:
				if _, ok := r.turns[id]; !ok {
					r.turns[id] = record
				}
			case started.reason == nil || RestartInterrupted(*started.reason) ||
				(LegacyNativeClose(*started.reason) && e.restartCheckpoint(id, started.turn)):
				if last != nil && started.turn == last.turn {
					if a.running {
						return false, nil
					}
					if e.promptMayHaveRun(id, started.turn) {
						e.hooks.MarkRestartNeedsRetry(id, started.turn)
					} else if started.hasInput {
						if record.Initiator == nil {
							for i := len(started.took) - 1; i >= 0; i-- {
								if started.took[i].GodbotInitiator != nil {
									record.Initiator = started.took[i].GodbotInitiator
									break
								}
							}
						}
						if record.Initiator == nil {
							record.Initiator = e.origin.lastOrigin(id)
						}
						if err := e.resumeTurn(ctx, id, record, events); err != nil {
							return false, err
						}
					} else {
						e.hooks.MarkRestartNeedsRetry(id, started.turn)
					}
				} else {
					e.hooks.MarkRestartNeedsRetry(id, started.turn)
				}
			default:
				if err := e.reconcileEnded(ctx, id, record, events, *started); err != nil {
					return false, err
				}
			}
		}
		delete(r.interrupted.Turns, id)
		_ = e.persist()
	}
	if r.stopped || !r.pending[id] || e.ib().InboxRecovering(id) {
		return false, nil
	}
	if err := e.resendQueued(ctx, id, deliveries, events); err != nil {
		return false, err
	}
	e.restoreInputs(a, events)
	return true, nil
}

// resumeText is the continuation's text (resume.js resumeText).
func resumeText(record TurnRecord) string {
	parts := []string{"DeepSeek Harness restarted while you were working on this, so your last turn stopped before it finished."}
	if a := record.Approval; a != nil {
		tool := a.Tool
		if tool == "" {
			tool = "a tool"
		}
		reason := ""
		if a.Reason != "" {
			reason = " (" + a.Reason + ")"
		}
		parts = append(parts, "You were waiting for the user's approval to run "+tool+reason+"; that request is gone, so ask again if you still need it.")
	}
	if len(record.QuestionReplies) > 0 {
		parts = append(parts, "The user already answered the question card. Read the saved answer in this conversation before continuing.")
	}
	parts = append(parts, "Check what is already done (files, commands, messages) before you repeat anything, then finish the task and give your reply.")
	return strings.Join(parts, " ")
}

// resumeTurn sends a turn a restart cut its continuation, once (SEM-RES-003, 004).
func (e *Engine) resumeTurn(ctx context.Context, id string, record TurnRecord, events []session.Event) error {
	bot, ok := e.botOf(record.BotID)
	turnNo := int64(0)
	if record.Turn != nil {
		turnNo = *record.Turn
	}
	// A disconnected remote execution may have effects even after our process exits.
	if !ok || e.promptMayHaveRun(id, turnNo) || strings.HasPrefix(bot.Model, "ag-ui-") || strings.HasPrefix(bot.Model, "remote-agent/") {
		e.hooks.MarkRestartNeedsRetry(id, turnNo)
		return nil
	}
	trigger := record.Trigger
	if trigger != nil && e.ib().InboxHas(trigger.ExchangeID) {
		return nil
	}
	key := strconv.FormatInt(record.Since, 10)
	if record.Turn != nil {
		key = strconv.FormatInt(*record.Turn, 10)
	}
	resumeOf := id + ":" + key
	for _, t := range turnsOf(events) {
		if slices.ContainsFunc(t.took, func(s Source) bool { return s.ResumeOf == resumeOf }) {
			return nil
		}
	}
	if e.restartDeliveryPending(resumeOf) {
		return nil
	}
	work := workOf(trigger)
	initiator := record.Initiator
	if initiator == nil && trigger != nil && trigger.ExchangeID != "" {
		if row := e.failoverHandoff(id, trigger.ExchangeID); row != nil {
			initiator = row.Initiator
		}
	}
	continuation := Delivery{To: bot.ID, SessionID: id, Resumed: true, ResumeOf: resumeOf, Text: resumeText(record),
		Initiator: initiator, Joined: record.Joined, Work: work}
	if trigger != nil {
		continuation.BoardInline = trigger.BoardInline
	}
	owner := e.owner(id)
	if record.RoomID != "" {
		if owner.Kind != GroupMember || owner.RoomID != record.RoomID || owner.BotID != bot.ID {
			e.hooks.MarkRestartNeedsRetry(id, turnNo)
			return nil
		}
		d := continuation
		d.Role, d.RoomID, d.Note = "room", record.RoomID, "picking up after a restart"
		if trigger != nil {
			d.ExchangeID, d.AskedBy = trigger.ExchangeID, trigger.AskedBy
		}
		if _, err := e.deliverLocked(ctx, d); err != nil {
			return err
		}
		// The group reads that the member picks its work back up (SEM-RES-010).
		if rooms, ok := e.hooks.(RoomHooks); ok {
			rooms.RoomResumed(record.RoomID, bot.ID)
		}
		return nil
	}
	if owner.BotID != bot.ID || !owner.botSession() {
		e.hooks.MarkRestartNeedsRetry(id, turnNo)
		return nil
	}
	if trigger != nil && (trigger.Role == "request" || trigger.Role == "stopped") && trigger.SenderSessionID != "" {
		if _, ok := e.botOf(trigger.SenderSessionID); ok {
			d := continuation
			d.From, d.FromPart, d.Role, d.ExchangeID = trigger.SenderSessionID, trigger.SenderPart, trigger.Role, trigger.ExchangeID
			d.FromRoomID, d.Audience = trigger.SenderRoomID, trigger.Audience
			_, err := e.deliverLocked(ctx, d)
			return err
		}
	}
	d := continuation
	d.Role = "resume"
	if strings.HasPrefix(work, "board-comment/") {
		d.ExchangeID = work
	}
	_, err := e.deliverLocked(ctx, d)
	return err
}

// resendQueued sends again what a stopped host noted and no turn read (§11.5).
func (e *Engine) resendQueued(ctx context.Context, id string, list []QueuedItem, events []session.Event) error {
	slices.SortStableFunc(list, func(a, b QueuedItem) int {
		return boolInt(b.Args.ResumeOf != "") - boolInt(a.Args.ResumeOf != "")
	})
	for _, item := range list {
		args := item.Args
		if _, ok := e.botOf(args.To); !ok || e.ib().InboxHas(args.ExchangeID) {
			e.forgetQueued(args.ExchangeID)
			continue
		}
		target, err := e.sessionFor(ctx, id, args)
		if err != nil {
			return err
		}
		if target == "" {
			e.forgetQueued(args.ExchangeID)
			continue
		}
		history := events
		if target != id || events == nil {
			if history, err = e.readHistory(ctx, target); err != nil {
				return errors.New("the delivery history is unavailable")
			}
		}
		taken := slices.ContainsFunc(history, func(event session.Event) bool {
			if event.Type != session.TypeUserMessage {
				return false
			}
			s := sourceOf(userMessageOf(event))
			if args.ResumeOf != "" {
				return s.ResumeOf == args.ResumeOf
			}
			return s.ExchangeID == args.ExchangeID && s.ReplyTo == args.ReplyTo
		})
		if taken {
			e.forgetQueued(args.ExchangeID)
			continue
		}
		stale := staleNudge(item, history)
		if !stale && target != id {
			own, _ := e.readHistory(ctx, id)
			stale = staleNudge(item, own)
		}
		if stale {
			e.forgetQueued(args.ExchangeID)
			e.note(Diagnostic{Source: "delivery", Level: "info", Text: "Godbot dropped a stale nudge instead of sending it again",
				SessionID: id, Fields: map[string]any{"role": args.Role, "exchangeId": args.ExchangeID, "target": target, "resumeOf": args.ResumeOf}})
			continue
		}
		a, err := e.agentLocked(ctx, target)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(e.resume.queued[id], func(q QueuedItem) bool { return q.Args.ExchangeID == args.ExchangeID }) {
			continue
		}
		var parked *Message
		for _, m := range slices.Concat(a.nextStep, a.nextTurn) {
			if sourceOf(m).ExchangeID == args.ExchangeID {
				copied := m
				parked = &copied
				break
			}
		}
		if parked != nil && a.running {
			continue
		}
		if args.Role == "request" || args.Role == "stopped" {
			e.lateWork(args.ExchangeID)
		}
		if parked != nil {
			e.removeParked(a, *parked)
			if args.ResumeOf != "" {
				err = e.sendRestartContinuation(a, *parked)
			} else {
				err = e.followupLocked(a, *parked)
			}
		} else {
			resend := args
			resend.SessionID, resend.Steer, resend.Resent = target, false, true
			_, err = e.deliverCore(ctx, resend)
		}
		if err != nil {
			return err
		}
		if target != id && slices.ContainsFunc(e.resume.queued[id], func(q QueuedItem) bool { return q.Args.ExchangeID == args.ExchangeID }) {
			e.moveQueued(target, args)
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// reconcileEnded settles a turn that ended while no engine watched it: its answer
// goes to the Bot that waits for it, once; the request is never sent again
// (§11.6, SEM-RES-007).
func (e *Engine) reconcileEnded(ctx context.Context, id string, record TurnRecord, events []session.Event, turn loggedTurn) error {
	trigger := record.Trigger
	if trigger == nil || e.ib().InboxHas(trigger.ExchangeID) {
		return nil
	}
	if trigger.ExchangeID != "" && e.failoverHandoff(id, trigger.ExchangeID) != nil {
		if turn.reason != nil && turn.reason.Kind != EndBlocked {
			e.reconcileFailover(id, trigger.ExchangeID, *turn.reason, strings.Join(turn.texts, "\n\n"))
		}
		return nil
	}
	workID := workOf(trigger)
	if !e.ownsWork(record.BotID, workID) || strings.HasPrefix(workID, "board-comment/") {
		return nil
	}
	asker := e.workAsker(workID)
	sender := asker.SenderSessionID
	name := e.botName(e.selfOf(id))
	said := strings.Join(turn.texts, "\n\n")
	reason := turn.reason
	if reason != nil && reason.Kind == endFailed {
		legacy := *reason
		legacy.Kind = EndError
		reason = &legacy
	}
	if sender == "" {
		switch {
		case reason != nil && reason.Kind == EndCompleted:
			if e.waitsWork(workID) {
				e.holdWork(workID, said)
			} else {
				e.closeWork(workID, name, e.answerText(workID, said, name))
			}
		case reason != nil && (reason.Kind == EndError || reason.Kind == EndAborted):
			e.closeWorkWith(workID, name, "", reason, nil)
		case reason == nil || reason.Kind != EndBlocked:
			e.dropWork(workID)
		}
		return nil
	}
	if trigger.ExchangeID == "" {
		return nil
	}
	if _, ok := e.botOf(sender); !ok {
		return nil
	}
	where := ""
	if asker.SenderRoomID != "" {
		where = e.roomSession(asker.SenderRoomID, sender)
	}
	if where == "" && asker.SenderPart != "" {
		where, _ = e.cfg.Team.ConversationFor(ctx, sender, asker.SenderPart)
	}
	if where == "" {
		where = e.chatOf(sender)
	}
	sent, err := e.readHistory(ctx, where)
	if err != nil {
		return errors.New("the reply destination history is unavailable")
	}
	if answeredIn(sent, workID) || e.hasLegacyBotReply(workID) {
		e.closeWorkWith(workID, name, e.answerText(workID, said, name), reason, nil)
		return nil
	}
	if reason == nil || reason.Kind == EndBlocked {
		return nil
	}
	end := endState{id: id, self: e.selfOf(id), name: name, reason: *reason}
	switch reason.Kind {
	case EndError:
		f := Failure{Code: "UNKNOWN"}
		if reason.Error != nil {
			f = e.turnFailure(*reason.Error)
		}
		e.answerSenderAfter(id, asker, name+" could not answer your message: its model call failed ("+failureLine(f)+"). Tell the user if it matters; do not retry right away.", nil, reason)
		return nil
	case EndAborted:
		e.answerSenderAfter(id, asker, name+" was stopped before it could answer your message.", nil, reason)
		return nil
	}
	answer := said
	if reason.Kind == EndMaxTokens {
		var r route
		for _, event := range slices.Backward(events) {
			if event.Type == "request/context" {
				_ = json.Unmarshal(event.Data, &r)
				break
			}
		}
		e.noteCutOff(id, r, len(turn.texts) == 0, nil, false)
		answer = cutOffText(said)
	}
	if e.waitsWork(workID) {
		e.holdWork(workID, answer)
		return nil
	}
	e.sendAnswer(id, asker, e.answerText(workID, answer, end.name), name)
	return nil
}

func (e *Engine) hasLegacyBotReply(exchangeID string) bool {
	for _, list := range e.resume.queued {
		if slices.ContainsFunc(list, func(item QueuedItem) bool { return item.Args.ReplyTo == exchangeID }) {
			return true
		}
	}
	return false
}

// restoreInputs follows up the user inputs a stop left unread, once each (§11.7).
func (e *Engine) restoreInputs(a *agent, events []session.Event) {
	consumed := map[string]bool{}
	for _, event := range events {
		if event.Type == session.TypeUserMessage {
			consumed[userMessageOf(event).ID] = true
		}
	}
	e.discardInput(a.id, func(item InputItem) bool { return consumed[item.Message.ID] })
	if len(e.resume.inputs[a.id]) == 0 || e.resume.stopped || e.readOnly() {
		return
	}
	for _, item := range slices.Clone(e.resume.inputs[a.id]) {
		target, at := a.locate(item.Message.ID)
		if at >= 0 && a.running {
			continue
		}
		message := item.Message
		if at >= 0 {
			list := a.nextTurn
			if target == NextStep {
				list = a.nextStep
			}
			message = list[at]
			e.removeParked(a, message)
		}
		if err := e.followupLocked(a, message); err != nil {
			e.warn("godbot: restoring an input of %s failed: %s", a.id, err)
		}
	}
}

// loggedTurn is one turn of a durable log: what it took up, what it said, how it
// ended (resume.js turnsOf).
type loggedTurn struct {
	turn     int64
	since    int64
	took     []Source
	texts    []string
	stepFrom int
	stepSeen bool
	reason   *EndReason
	hasInput bool
}

func turnsOf(events []session.Event) []loggedTurn {
	var turns []loggedTurn
	for _, event := range events {
		if event.Type == session.TypeTurnStart {
			n, _ := turnNumber(event)
			turns = append(turns, loggedTurn{turn: n, since: event.Time})
			continue
		}
		if len(turns) == 0 {
			continue
		}
		current := &turns[len(turns)-1]
		switch event.Type {
		case session.TypeStepStart:
			current.stepFrom, current.stepSeen = len(current.texts), true
		case session.TypeUserMessage:
			s := sourceOf(userMessageOf(event))
			if s.ExchangeID != "" {
				current.took = append(current.took, s)
			}
			if s.relay() || slices.Contains(inputKinds, s.Kind) {
				current.hasInput = true
			}
		case session.TypeAssistantMessage:
			var data struct {
				Message Message `json:"message"`
			}
			_ = json.Unmarshal(event.Data, &data)
			if text := textOf(data.Message.Content); text != "" {
				current.texts = append(current.texts, text)
			}
		case session.TypeTurnEnd:
			reason := turnEndOf(event).Reason
			current.reason = &reason
		}
	}
	return turns
}

func steerCutTurn(t *loggedTurn) bool {
	return t != nil && t.reason != nil && t.reason.Kind == EndAborted && t.reason.Reason != nil &&
		t.reason.Reason.Kind == CauseHook && (t.reason.Reason.Reason == ReasonSteer || t.reason.Reason.Reason == legacySteer)
}

// turnOf is the last turn that took up an exchange; a turn a steer cut goes on in
// the turn after it, whose ending counts (resume.js turnOf).
func turnOf(events []session.Event, exchangeID string) *loggedTurn {
	turns := turnsOf(events)
	finished := func(t loggedTurn) []string {
		if t.stepSeen {
			return t.texts[:t.stepFrom]
		}
		return t.texts
	}
	for at := len(turns) - 1; at >= 0; at-- {
		if !slices.ContainsFunc(turns[at].took, func(s Source) bool { return s.ExchangeID == exchangeID }) {
			continue
		}
		found := turns[at]
		for next := at + 1; steerCutTurn(&found) && next < len(turns); next++ {
			follow := turns[next]
			kept := slices.Clone(finished(found))
			stepFrom := len(follow.texts)
			if follow.stepSeen {
				stepFrom = follow.stepFrom
			}
			found = loggedTurn{turn: follow.turn, since: follow.since, took: slices.Concat(found.took, follow.took),
				texts: slices.Concat(kept, follow.texts), stepFrom: len(kept) + stepFrom, stepSeen: true,
				reason: follow.reason, hasInput: follow.hasInput}
		}
		if steerCutTurn(&found) {
			found.texts, found.reason = finished(found), nil
		}
		return &found
	}
	return nil
}

// answeredIn reports a session that holds the answer to an exchange.
func answeredIn(events []session.Event, exchangeID string) bool {
	return slices.ContainsFunc(events, func(event session.Event) bool {
		return event.Type == session.TypeUserMessage && sourceOf(userMessageOf(event)).ReplyTo == exchangeID
	})
}

// staleNudge: a resume or continue nudge is stale once its conversation finished a
// turn that started after it (SEM-RES-005).
func staleNudge(item QueuedItem, events []session.Event) bool {
	if item.Args.Role != "resume" && item.Args.Role != "continue" {
		return false
	}
	for _, t := range turnsOf(events) {
		if t.since > item.At && t.reason != nil && !RestartInterrupted(*t.reason) && !LegacyNativeClose(*t.reason) {
			return true
		}
	}
	return false
}

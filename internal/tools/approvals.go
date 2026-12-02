package tools

// Approvals (contracts/semantics/approvals.md §1, §3): dsh's approval service and
// Godbot's cards in one. A request writes approval/asked, decides, then writes
// approval/decided: an ended turn cancels, the policy never rejects without a
// card, otherwise the answerers run. For a team session Godbot keeps a card the
// team channel, IM and the phone can answer. In a Bot's private chat the card
// races dsh's own answerer (Answerer): whichever answers first wins and the other
// is withdrawn. In a member's group session dsh's card is never seen, so only
// Godbot answers, and the member yields its group round. Outcomes are one-shot:
// allowed-once is the only grant. Nothing here survives a restart.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Outcome is an approval's closed result.
type Outcome string

const (
	AllowedOnce Outcome = "allowed-once"
	Rejected    Outcome = "rejected"
	Cancelled   Outcome = "cancelled"
	Unavailable Outcome = "unavailable"
)

func (o Outcome) known() bool {
	return o == AllowedOnce || o == Rejected || o == Cancelled || o == Unavailable
}

// Error codes of the team channel.
const (
	CodeBotStale   = "bot/stale"
	CodeBotInvalid = "bot/invalid"
)

// Error is a refusal with a team-channel code.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// ApprovalRequest is one pending decision (dsh ApprovalRequest).
type ApprovalRequest struct {
	SessionID     string
	ToolName      string
	CallID        string
	Reason        string
	DisplayReason map[string]string
	// Args are the call's arguments, for the card's detail.
	Args json.RawMessage
	// Append writes the audit pair into the session's open turn.
	Append Appender
}

// Answerer is dsh's own answerer a private chat's card races: the session view's
// card or an SDK client. ctx ends when its answer is no longer wanted.
type Answerer func(ctx context.Context, req ApprovalRequest) (Outcome, error)

// Owner is the team member a session's approvals go to.
type Owner struct {
	BotID string
	// RoomID is set for a member's group session.
	RoomID string
}

// ApprovalConfig wires Approvals to the host.
type ApprovalConfig struct {
	// Owner says whose a team session is; false leaves the request to Answerer.
	Owner func(sessionID string) (Owner, bool)
	// Policy is a session's approval policy (Presets.PolicyOf); nil asks.
	Policy func(ctx context.Context, sessionID string) (Policy, error)
	// Answerer is dsh's own answerer (optional). A session outside the team with
	// no answerer gets unavailable, as dsh's chain ends.
	Answerer Answerer
	// Note records or clears the approval a turn waits for (turns.Engine.NoteApproval).
	Note func(sessionID string, approval *turns.Approval)
	// Waiting tells the phone a card opened (approvalWaiting).
	Waiting func(Card)
	// YieldRoomTurn lets a group's round go on without a member that waits.
	YieldRoomTurn func(sessionID string)
	Now           func() time.Time
	NewID         func() string
}

// Detail is what a card shows of the call: its own description and the
// command, path or address it acts on.
type Detail struct {
	Text string `json:"text,omitempty"`
	Code string `json:"code,omitempty"`
}

// Card is one open approval (approvalsView).
type Card struct {
	ID         string `json:"id"`
	SessionID  string `json:"sessionId"`
	BotID      string `json:"botId"`
	RoomID     string `json:"roomId,omitempty"`
	Tool       string `json:"tool"`
	Reason     string `json:"reason"`
	Detail     Detail `json:"detail"`
	At         int64  `json:"at"`
	Answerable bool   `json:"answerable"`
}

// ApprovalEvent is what listeners hear: a card that opens, a card that settles.
type ApprovalEvent struct {
	Kind    string // "open" or "settled"
	Card    Card
	Outcome Outcome
}

type approvalEntry struct {
	card   Card
	answer func(Outcome) bool
}

// Approvals is the approval service and the open cards.
type Approvals struct {
	cfg ApprovalConfig

	mu        sync.Mutex
	pending   map[string]*approvalEntry
	order     []string
	listeners map[int]func(ApprovalEvent)
	nextID    int
}

// NewApprovals returns the service over cfg.
func NewApprovals(cfg ApprovalConfig) *Approvals {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = newUUID
	}
	return &Approvals{cfg: cfg, pending: map[string]*approvalEntry{}, listeners: map[int]func(ApprovalEvent){}}
}

// Subscribe adds a listener (IM cards, the team feed); the returned function
// removes it. A listener must not block.
func (a *Approvals) Subscribe(listener func(ApprovalEvent)) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.nextID
	a.nextID++
	a.listeners[id] = listener
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.listeners, id)
	}
}

func (a *Approvals) emit(event ApprovalEvent) {
	a.mu.Lock()
	keys := make([]int, 0, len(a.listeners))
	for id := range a.listeners {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	listeners := make([]func(ApprovalEvent), 0, len(keys))
	for _, id := range keys {
		listeners = append(listeners, a.listeners[id])
	}
	a.mu.Unlock()
	for _, listener := range listeners {
		listener(event)
	}
}

// Request asks for one decision and records it (ApprovalService.request).
func (a *Approvals) Request(ctx context.Context, req ApprovalRequest) (Outcome, error) {
	if req.Append == nil {
		return "", errors.New("approval request outside an open turn: the approval/asked and approval/decided pair must be turn-enclosed")
	}
	id := a.cfg.NewID()
	asked := map[string]string{"id": id, "toolName": req.ToolName}
	if req.CallID != "" {
		asked["callId"] = req.CallID
	}
	if req.Reason != "" {
		asked["reason"] = req.Reason
	}
	if _, err := req.Append(context.WithoutCancel(ctx), session.Draft{Type: "approval/asked", Data: asked}); err != nil {
		return "", err
	}
	outcome := a.decide(ctx, req)
	if _, err := req.Append(context.WithoutCancel(ctx), session.Draft{Type: "approval/decided", Data: map[string]string{"id": id, "outcome": string(outcome)}}); err != nil {
		return "", err
	}
	return outcome, nil
}

func (a *Approvals) decide(ctx context.Context, req ApprovalRequest) Outcome {
	if ctx.Err() != nil {
		return Cancelled
	}
	if a.cfg.Policy != nil {
		if policy, err := a.cfg.Policy(ctx, req.SessionID); err == nil && policy == PolicyNever {
			return Rejected
		}
	}
	owner, team := Owner{}, false
	if a.cfg.Owner != nil {
		owner, team = a.cfg.Owner(req.SessionID)
	}
	if team {
		// Godbot's card settles itself when ctx ends, so its answer is the outcome.
		outcome, err := a.card(ctx, req, owner)
		if err != nil || !outcome.known() {
			return Unavailable
		}
		return outcome
	}
	if a.cfg.Answerer == nil {
		return Unavailable
	}
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := a.cfg.Answerer(ctx, req)
		if err != nil || !outcome.known() {
			outcome = Unavailable
		}
		done <- outcome
	}()
	select {
	case outcome := <-done:
		return outcome
	case <-ctx.Done():
		return Cancelled
	}
}

func clip(text string, max int) string {
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	return string([]rune(text)[:max])
}

// detailOf is callDetail: the first non-blank description or justification, and
// the first command, path, address or query.
func detailOf(args json.RawMessage) Detail {
	var fields map[string]any
	_ = json.Unmarshal(args, &fields)
	first := func(keys ...string) string {
		for _, key := range keys {
			if text, ok := fields[key].(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
		return ""
	}
	return Detail{Text: clip(first("description", "justification"), 300), Code: clip(first("command", "cmd", "file_path", "path", "url", "query"), 400)}
}

// card keeps Godbot's card for a team session (core/approvals.js).
func (a *Approvals) card(ctx context.Context, req ApprovalRequest, owner Owner) (Outcome, error) {
	card := Card{ID: a.cfg.NewID(), SessionID: req.SessionID, BotID: owner.BotID, RoomID: owner.RoomID, Tool: req.ToolName,
		Reason: clip(req.Reason, 500), Detail: detailOf(req.Args), At: a.cfg.Now().UnixMilli(), Answerable: true}
	entry := &approvalEntry{card: card}
	settle := func(outcome Outcome) bool {
		a.mu.Lock()
		if a.pending[card.ID] != entry {
			a.mu.Unlock()
			return false
		}
		delete(a.pending, card.ID)
		a.order = slices.DeleteFunc(a.order, func(id string) bool { return id == card.ID })
		a.mu.Unlock()
		if a.cfg.Note != nil {
			a.cfg.Note(req.SessionID, nil)
		}
		a.emit(ApprovalEvent{Kind: "settled", Card: card, Outcome: outcome})
		return true
	}
	answered := make(chan Outcome, 1)
	failed := make(chan error, 1)
	linked, withdraw := context.WithCancel(context.WithoutCancel(ctx))
	defer withdraw()
	entry.answer = func(outcome Outcome) bool {
		if !settle(outcome) {
			return false
		}
		answered <- outcome
		withdraw()
		return true
	}
	a.mu.Lock()
	a.pending[card.ID] = entry
	a.order = append(a.order, card.ID)
	a.mu.Unlock()
	if a.cfg.Note != nil {
		a.cfg.Note(req.SessionID, &turns.Approval{Tool: card.Tool, Reason: clip(card.Reason, 200)})
	}
	if a.cfg.Waiting != nil {
		a.cfg.Waiting(card)
	}
	a.emit(ApprovalEvent{Kind: "open", Card: card})
	go func() {
		select {
		case <-ctx.Done():
			entry.answer(Cancelled)
		case <-linked.Done():
		}
	}()
	if owner.RoomID != "" {
		// A member's group session is hidden: dsh's card is never asked.
		if a.cfg.YieldRoomTurn != nil {
			a.cfg.YieldRoomTurn(req.SessionID)
		}
	} else if a.cfg.Answerer != nil {
		go func() {
			outcome, err := a.cfg.Answerer(linked, req)
			if err != nil {
				// dsh's answerer threw: close the card and hand the error on.
				if settle(Cancelled) {
					failed <- err
					withdraw()
				}
				return
			}
			entry.answer(outcome)
		}()
	}
	select {
	case outcome := <-answered:
		return outcome, nil
	case err := <-failed:
		return "", err
	}
}

// Answer answers an open card from the team side (answerApproval): allow or
// reject; the first answer wins and a later one is stale.
func (a *Approvals) Answer(id, choice string) error {
	return a.AnswerIf(id, choice, nil)
}

// AnswerIf checks access to the same card that the answer will settle.
func (a *Approvals) AnswerIf(id, choice string, allowed func(Card) bool) error {
	a.mu.Lock()
	entry := a.pending[id]
	a.mu.Unlock()
	if entry == nil || entry.answer == nil {
		return &Error{Code: CodeBotStale, Message: "This approval is no longer open"}
	}
	if allowed != nil && !allowed(entry.card) {
		return &Error{Code: "bot/refused", Message: "This approval requires the profile owner"}
	}
	var outcome Outcome
	switch choice {
	case "allow":
		outcome = AllowedOnce
	case "reject":
		outcome = Rejected
	default:
		return &Error{Code: CodeBotInvalid, Message: "Choose allow or reject"}
	}
	if !entry.answer(outcome) {
		return &Error{Code: CodeBotStale, Message: "This approval is no longer open"}
	}
	return nil
}

// Cancel settles every open card of a session as cancelled (cancelApprovals: a
// group session that leaves its group).
func (a *Approvals) Cancel(sessionID string) {
	a.mu.Lock()
	var entries []*approvalEntry
	for _, id := range a.order {
		if entry := a.pending[id]; entry.card.SessionID == sessionID {
			entries = append(entries, entry)
		}
	}
	a.mu.Unlock()
	for _, entry := range entries {
		entry.answer(Cancelled)
	}
}

// View lists the open cards, oldest first (work.approvals).
func (a *Approvals) View() []Card {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Card, 0, len(a.order))
	for _, id := range a.order {
		entry := a.pending[id]
		card := entry.card
		card.Answerable = entry.answer != nil
		out = append(out, card)
	}
	return out
}

// Waits reports a session with an open card (waitsForApproval).
func (a *Approvals) Waits(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, entry := range a.pending {
		if entry.card.SessionID == sessionID {
			return true
		}
	}
	return false
}

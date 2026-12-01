package turns

import (
	"context"
	"encoding/json"
)

// OwnerKind is what a session is to the team (turns.md §1).
type OwnerKind int

const (
	// NotTeam: a session outside the team (the DSH Agent's own sessions).
	NotTeam OwnerKind = iota
	// PrivateChat: a part of a Bot's own chat that is current (rt.chatOwners).
	PrivateChat
	// GroupMember: a Bot's session in a group (rt.groupOwners).
	GroupMember
	// GroupRoom: a group's own session (rt.roomOf); it never reaches a model.
	GroupRoom
	// PastPart: an archived part of a Bot's chat or group session (rt.pastOwners).
	PastPart
)

// Owner says whose a session is.
type Owner struct {
	Kind     OwnerKind
	BotID    string // PrivateChat, GroupMember, PastPart
	RoomID   string // GroupMember, GroupRoom, a PastPart of a group session
	RoomName string
	// Background marks a private part open in the background: a second
	// conversation of its Bot, not its foreground chat.
	Background bool
}

// botSession is rt.isBotSession: a Bot's current private part or group session.
func (o Owner) botSession() bool { return o.Kind == PrivateChat || o.Kind == GroupMember }

// Bot is what the engine reads of a Bot.
type Bot struct {
	ID         string
	Name       string
	Main       bool
	Private    bool
	Permission string // permission preset name; "" is the default
	Model      string // bot.model ?? bot.appliedModel, provider/model
	Failover   *FailoverPolicy
	Kickoff    bool // a greeting is pending
	Sandboxed  bool // sandbox-bound conversation or account profile
	// RemoteModel: the Bot runs on a remote Agent route.
	RemoteModel bool
}

// BotState is what Godbot keeps on a Bot at run time (state.json bots[id]): the
// failures its repair card reads, a blocking failure, and its failover history.
type BotState struct {
	Failures        map[string]FailureRecord `json:"failures,omitempty"`
	Blocked         *Block                   `json:"blocked,omitempty"`
	FailoverHistory []FailoverRow            `json:"failoverHistory,omitempty"`
}

// FailureRecord is bot.failures[sessionId] (core/turns.js rememberFailure).
type FailureRecord struct {
	Turn      int64  `json:"turn"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Status    int    `json:"status,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	Provider  string `json:"provider,omitempty"`
	At        int64  `json:"at"`
}

// Block is bot.blocked (core/turns.js blockBot).
type Block struct {
	Code      string `json:"code"`
	Status    int    `json:"status,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Answering bool   `json:"answering,omitempty"`
	At        int64  `json:"at"`
}

// Team is the team the engine routes for. Its methods are called with the engine's
// lock held and must not call the engine.
type Team interface {
	// Owner says whose a session is.
	Owner(sessionID string) Owner
	// Bot returns a Bot of the team.
	Bot(id string) (Bot, bool)
	// Bots lists the team's Bots.
	Bots() []Bot
	// FindBot finds a Bot by its exact name.
	FindBot(name string) (Bot, bool)
	// ChatOf is a Bot's current private chat part.
	ChatOf(botID string) string
	// SessionsOf lists a Bot's sessions: its own chat parts that are open and its
	// group sessions.
	SessionsOf(botID string) []string
	// RoomSession is a Bot's session in a group.
	RoomSession(roomID, botID string) string
	// ConversationFor is the part of a Bot's chat a reply to part goes to
	// (botConversationForPart); an empty part means its current chat.
	ConversationFor(ctx context.Context, botID, part string) (string, error)
	// LaterTarget is where a result handed back to a session goes after its turn
	// (laterTarget): the session itself, the current group session, or the part
	// that succeeded an archived one; "" when there is none.
	LaterTarget(sessionID string) string
	// NewConversation opens a new private conversation of a Bot (failover).
	NewConversation(ctx context.Context, botID, title string) (string, error)
	// PermissionPreset is a session's current permission preset.
	PermissionPreset(sessionID string) string
	// ReadOnly reports a host that reads the team but does not run it.
	ReadOnly() bool

	// BotState and SaveBotState read and keep a Bot's run-time state.
	BotState(botID string) BotState
	SaveBotState(botID string, state BotState) error
	// MarkExchangeTurn and UnmarkExchangeTurn keep state.exchangeTurns: turns of
	// a private chat hidden because they answered another Bot.
	MarkExchangeTurn(sessionID string, turn int64)
	UnmarkExchangeTurn(sessionID string, turn int64)
}

// LongText is a message too long to go inline, sent as a file (attachLong).
type LongText struct {
	Text   string
	Files  []json.RawMessage
	Length int
}

// Hooks are the side effects other parts of the host own: team writes, the
// persistent Bot inbox and group rounds (P4), execution history, local agents
// (P3), subagents and approvals. Methods are called with the engine's lock held and
// must not call the engine. Embed NopHooks to implement a subset.
type Hooks interface {
	// UserWrote and UserAnswered mark a Bot's chat read and answered.
	UserWrote(botID string)
	UserAnswered(botID string)
	// CloseCards closes the question and view cards a user message answers.
	CloseCards(sessionID string)
	// MarkRestartNeedsRetry marks a turn a restart cut in the execution history.
	MarkRestartNeedsRetry(sessionID string, turn int64)
	// AttachLong stores a long message as a file; ok false sends it inline.
	AttachLong(text, name string) (LongText, bool)

	// The persistent Bot inbox (inbox.md, P4).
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

	// Group rounds (groups.js, P4). RoomWaiter resolves the waiter of a member's
	// turn in a round: ok false when the round already moved on.
	RoomWaiter(exchangeID string, text *string, failure *Failure) (ok bool)
	LateRoomReply(sessionID string, info Source, text string, shown bool, toolCount int)
	LateRoomFailure(sessionID string, info Source, failure Failure)
	RoomStepText(sessionID string, info Source, text string, first bool)

	// Greetings (roster.js): HoldKickoffAgain re-holds a greeting whose turn hit a
	// blocking failure; ReleaseKickoff sends a held one, reporting whether it did;
	// GreetingOut reports one on its way.
	HoldKickoffAgain(botID string)
	ReleaseKickoff(botID string) bool
	GreetingOut(botID string) bool
	// Switching reports a Bot moving its chat to a new part (parts.js switchJobs).
	Switching(botID string) bool
	// PauseBotGoalForStop pauses a Bot's goal when its chat is stopped.
	PauseBotGoalForStop(sessionID string)
	// WaitsForApproval reports an approval card a session waits on.
	WaitsForApproval(sessionID string) bool

	// Local agent CLIs (P3): background work outside any turn.
	LocalAgentBackground(sessionID string) bool
	LocalAgentBackgroundTasks(sessionID string) ([]BackgroundTask, error)

	// Subagents (dsh-subagent): Children lists the sessions whose header names
	// sessionID as their parent with origin subagent; Interrupt stops one.
	SubagentChildren(sessionID string) []string
	InterruptSubagent(childID, parentSessionID string)
}

// RoomHooks are the group rounds' side of a member session's turns (groups.js),
// optional on Hooks. They are called with the engine's lock held and must not
// call the engine.
type RoomHooks interface {
	// TouchRoomTurn restarts the no-answer wait of the round calls a member session
	// answers: any event of the session counts.
	TouchRoomTurn(sessionID string)
	// WorkRoomTurn: the member session called a tool; one that is not the team's
	// own starts the round's work grace.
	WorkRoomTurn(sessionID, tool string)
	// TouchRoomWaiter restarts one call's wait.
	TouchRoomWaiter(exchangeID string)
	// FailRoomTurn fails the calls waiting on a session; false when none waits.
	FailRoomTurn(sessionID string, failure Failure) bool
	// CallsRoomMember reports a reply that calls another member with @Name.
	CallsRoomMember(sessionID string, info Source, text string) bool
	// RoomResumed posts the quiet line of a member's work a restart cut and the
	// engine picks up again.
	RoomResumed(roomID, botID string)
	// HelperFailed posts the row of a member's subagent that did not finish
	// (SEM-SUB-005): once per child, whichever ending names it first.
	HelperFailed(sessionID, child, stopReason, helper, closing string)
}

// NopHooks implements Hooks doing nothing.
type NopHooks struct{}

func (NopHooks) UserWrote(string)                                     {}
func (NopHooks) UserAnswered(string)                                  {}
func (NopHooks) CloseCards(string)                                    {}
func (NopHooks) MarkRestartNeedsRetry(string, int64)                  {}
func (NopHooks) AttachLong(string, string) (LongText, bool)           { return LongText{}, false }
func (NopHooks) InboxHas(string) bool                                 { return false }
func (NopHooks) InboxCanAnswer(string) bool                           { return false }
func (NopHooks) InboxFinishVisible(string)                            {}
func (NopHooks) InboxReply(string, string, Source, string, *LongText) {}
func (NopHooks) InboxSteered(string, int64) []Source                  { return nil }
func (NopHooks) InboxOwnsTurn(string, int64) bool                     { return false }
func (NopHooks) InboxRecovering(string) bool                          { return false }
func (NopHooks) StopBotInbox(string, string) bool                     { return false }
func (NopHooks) WakeBotInbox(string)                                  {}
func (NopHooks) BootBotInbox()                                        {}
func (NopHooks) RoomWaiter(string, *string, *Failure) bool            { return false }
func (NopHooks) LateRoomReply(string, Source, string, bool, int)      {}
func (NopHooks) LateRoomFailure(string, Source, Failure)              {}
func (NopHooks) RoomStepText(string, Source, string, bool)            {}
func (NopHooks) HoldKickoffAgain(string)                              {}
func (NopHooks) ReleaseKickoff(string) bool                           { return false }
func (NopHooks) GreetingOut(string) bool                              { return false }
func (NopHooks) Switching(string) bool                                { return false }
func (NopHooks) PauseBotGoalForStop(string)                           {}
func (NopHooks) WaitsForApproval(string) bool                         { return false }
func (NopHooks) LocalAgentBackground(string) bool                     { return false }
func (NopHooks) LocalAgentBackgroundTasks(string) ([]BackgroundTask, error) {
	return nil, nil
}
func (NopHooks) SubagentChildren(string) []string                  { return nil }
func (NopHooks) InterruptSubagent(childID, parentSessionID string) {}

var _ Hooks = NopHooks{}

func (e *Engine) owner(sessionID string) Owner {
	if e.cfg.Team == nil || sessionID == "" {
		return Owner{}
	}
	return e.cfg.Team.Owner(sessionID)
}

// selfOf is rt.selfOf: the Bot a session belongs to.
func (e *Engine) selfOf(sessionID string) string { return e.owner(sessionID).BotID }

func (e *Engine) botOf(id string) (Bot, bool) {
	if e.cfg.Team == nil || id == "" {
		return Bot{}, false
	}
	return e.cfg.Team.Bot(id)
}

func (e *Engine) botName(id string) string {
	if bot, ok := e.botOf(id); ok {
		return bot.Name
	}
	return "The other Bot"
}

func (e *Engine) chatOf(botID string) string {
	if e.cfg.Team == nil {
		return ""
	}
	return e.cfg.Team.ChatOf(botID)
}

func (e *Engine) botState(botID string) BotState {
	if e.cfg.Team == nil {
		return BotState{}
	}
	return e.cfg.Team.BotState(botID)
}

func (e *Engine) saveBotState(botID string, state BotState) {
	if e.cfg.Team == nil {
		return
	}
	if err := e.cfg.Team.SaveBotState(botID, state); err != nil {
		e.warn("godbot: saving the state of %s failed: %s", botID, err)
	}
}

// BotState returns a Bot's run-time state as the team keeps it.
func (e *Engine) BotState(botID string) BotState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.botState(botID)
}

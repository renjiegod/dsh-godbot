package turns

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
)

// Source kinds the engine routes on (turns.md §1.1).
const (
	KindUser            = "user"
	KindRetry           = "retry"
	KindBot             = "bot" // SOURCE_KIND: a relay
	KindQuestionReply   = "user-question-reply"
	KindSchedule        = "schedule"
	KindReference       = "session-reference"
	KindSubagentSettled = "subagent-settled"
	KindAgentMessage    = "agent-message"
	KindToolJobs        = "tool-jobs"
	KindRuntimeContext  = "runtime-context"
)

// Fixed texts of the JavaScript host, kept so a replay matches (constants.js).
const (
	// HandoffAck is the fixed reply that opens a fresh part; never shown or sent on.
	HandoffAck = "Noted. I have my handoff note and carry on from here."
	// LateAnswer prefixes a result that arrives after the user gave up waiting.
	LateAnswer = "[Late answer: the user had already given up waiting for this work; its result was settled then.]\n\n"
	// MessageInlineMax is the longest message that goes inline; a longer one goes
	// as a file (MESSAGE_INLINE_MAX).
	MessageInlineMax = 20_000
	// textKept is how much of a long result state.json keeps (TEXT_KEPT).
	textKept = 2000
	// BotGoalRole is the role of a Bot goal's messages, whose turns the goal owns.
	BotGoalRole = "bot-goal"
)

// Joined is a request that joined a running turn (entry.joined), kept with the
// text the turn read.
type Joined struct {
	Info Source `json:"info"`
	Text string `json:"text,omitempty"`
}

// Source is a message source as the engine reads it: the relay fields of
// core/delivery.js relayMessage in their order, then the fields other kinds carry.
// A message keeps its source verbatim; Source is a decoding of it.
type Source struct {
	Kind            string          `json:"kind,omitempty"`
	Form            string          `json:"form,omitempty"`
	Role            string          `json:"role,omitempty"`
	ExchangeID      string          `json:"exchangeId,omitempty"`
	InboxAttempt    json.RawMessage `json:"inboxAttempt,omitempty"`
	SenderName      string          `json:"senderName,omitempty"`
	Work            string          `json:"work,omitempty"`
	BoardInline     bool            `json:"boardInline,omitempty"`
	WorkIntent      string          `json:"workIntent,omitempty"`
	SenderSessionID string          `json:"senderSessionId,omitempty"`
	SenderPart      string          `json:"senderPart,omitempty"`
	ReplyTo         string          `json:"replyTo,omitempty"`
	RoomID          string          `json:"roomId,omitempty"`
	Audience        string          `json:"audience,omitempty"`
	Deferred        bool            `json:"deferred,omitempty"`
	Resumed         bool            `json:"resumed,omitempty"`
	ResumeOf        string          `json:"resumeOf,omitempty"`
	RestartOfTurn   *int64          `json:"restartOfTurn,omitempty"`
	Joined          []Joined        `json:"joined,omitempty"`
	Retried         bool            `json:"retried,omitempty"`
	AskedBy         string          `json:"askedBy,omitempty"`
	SenderRoomID    string          `json:"senderRoomId,omitempty"`
	Abandoned       bool            `json:"abandoned,omitempty"`
	Title           string          `json:"title,omitempty"`
	GodbotInitiator *Origin         `json:"godbotInitiator,omitempty"`

	// user
	RPCID          string          `json:"rpcId,omitempty"`
	Principal      json.RawMessage `json:"principal,omitempty"`
	ClientTimeZone string          `json:"clientTimeZone,omitempty"`
	// handoff packages (parts.js)
	Handoff bool `json:"handoff,omitempty"`
	Resume  bool `json:"resume,omitempty"`
	// subagent-settled, tool-jobs
	Summary    string `json:"summary,omitempty"`
	StopReason string `json:"stopReason,omitempty"`
	// user-question-reply
	Outcome string `json:"outcome,omitempty"`
	CallID  string `json:"callId,omitempty"`
	// goals and schedules
	GoalCue    string          `json:"goal,omitempty"`
	GoalID     string          `json:"goalId,omitempty"`
	WorkItemID string          `json:"workItemId,omitempty"`
	Background json.RawMessage `json:"background,omitempty"`
}

// decodeSource reads a message source; an unreadable one is a source of no kind.
func decodeSource(raw json.RawMessage) Source {
	var s Source
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func sourceOf(m Message) Source { return decodeSource(m.Source) }

func (s Source) relay() bool { return s.Kind == KindBot }

// expectsReply: a request or a stopped notice owes the sender a reply.
func (s Source) expectsReply() bool { return s.Role == "request" || s.Role == "stopped" }

// answersUser: a request whose audience is the user is answered in the recipient's
// own chat; its reply does not go back to the sender.
func (s Source) answersUser() bool { return s.Role == "request" && s.Audience == "user" }

// bareHandoff is a handoff package that only opens a part.
func (s Source) bareHandoff() bool { return s.Handoff && !s.Resume }

// privateRequestTools: a private request whose recipient's own tool calls the
// profile owner may inspect from the receiving chat (shared/inbox-delivery.js
// hasPrivateRequestTools). A Work Board comment opens one without a sending Bot.
func (s Source) privateRequestTools() bool {
	return s.Kind == KindBot && s.Role == "request" && !s.Handoff && s.RoomID == "" && s.SenderRoomID == "" && s.Audience != "user" &&
		(strings.HasPrefix(s.ExchangeID, "board-comment/") || s.SenderSessionID != "")
}

func (s Source) botGoal() bool { return s.Kind == KindBot && s.Role == BotGoalRole }

// workOf is the work a turn does: the request it answers, or the work a result
// that came back goes on with (handoffs.js workOf).
func workOf(s *Source) string {
	if s == nil {
		return ""
	}
	if s.Role == "request" && s.Audience != "user" {
		return s.ExchangeID
	}
	return s.Work
}

// textOf is the text of a message's text blocks (core/text.js textOf).
func textOf(content []llm.Block) string {
	var parts []string
	for _, block := range content {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// relayHeader matches the bracketed first line of a relay message.
var relayHeader = regexp.MustCompile(`^\[(?:[^\r\n]*\]\r?\n|[^\]\r\n]*\])`)

func withoutHeader(text string) string { return relayHeader.ReplaceAllString(text, "") }

// Delivery is rt.deliver's argument (turns.md §3.4), with the JavaScript argument
// names: the inflight document keeps it whole, and imported records carry them.
type Delivery struct {
	// RoundStart is the in-process group round that initiated this call.
	RoundStart        int64             `json:"-"`
	From              string            `json:"fromId,omitempty"`
	FromName          string            `json:"fromName,omitempty"`
	To                string            `json:"toId"`
	SessionID         string            `json:"sessionId,omitempty"`
	ReplyPart         *string           `json:"replyPart,omitempty"`
	Text              string            `json:"text"`
	Role              string            `json:"role,omitempty"`
	ReplyTo           string            `json:"replyTo,omitempty"`
	RoomID            string            `json:"roomId,omitempty"`
	Audience          string            `json:"audience,omitempty"`
	Note              string            `json:"note,omitempty"`
	ExchangeID        string            `json:"exchangeId,omitempty"`
	Steer             bool              `json:"steer,omitempty"`
	Deferred          bool              `json:"deferred,omitempty"`
	Resumed           bool              `json:"resumed,omitempty"`
	ResumeOf          string            `json:"resumeOf,omitempty"`
	Retried           bool              `json:"retried,omitempty"`
	Resent            bool              `json:"resent,omitempty"`
	Merged            bool              `json:"merged,omitempty"`
	Abandoned         bool              `json:"abandoned,omitempty"`
	RecordExchange    *bool             `json:"recordExchange,omitempty"` // false: not a ledger exchange
	AskedBy           string            `json:"askedBy,omitempty"`
	FromRoomID        string            `json:"fromRoomId,omitempty"`
	FromPart          string            `json:"fromPart,omitempty"`
	OpensConversation bool              `json:"opensConversation,omitempty"`
	Addressed         string            `json:"addressed,omitempty"`
	Images            []json.RawMessage `json:"images,omitempty"`
	Files             []json.RawMessage `json:"files,omitempty"`
	Length            int               `json:"length,omitempty"`
	Work              string            `json:"work,omitempty"`
	Initiator         *Origin           `json:"initiator,omitempty"`
	Title             string            `json:"title,omitempty"`
	BoardInline       bool              `json:"boardInline,omitempty"`
	Joined            []Joined          `json:"joined,omitempty"`
	WorkIntent        string            `json:"workIntent,omitempty"`
	InboxAttempt      json.RawMessage   `json:"inboxAttempt,omitempty"`
	RestartOfTurn     *int64            `json:"restartOfTurn,omitempty"`
}

// headerFor is the bracketed first line of a relay message (core/delivery.js).
func headerFor(d Delivery, fromName, roomName, asker string) string {
	note := d.Note
	if note == "" {
		note = "new message"
	}
	goesOn := ""
	if asker != "" {
		goesOn = " · for the work " + asker + " asked you for; your answer goes to " + asker + " once everything you handed on is back"
	}
	role := d.Role
	switch {
	case d.Abandoned:
		return "[Waiting given up · " + fromName + " did not hand back this work; go on with the work it was for" + goesOn + "]"
	case d.Deferred && role == "reply":
		return "[Reply from " + fromName + " · you read it during your last task; go on with the work it is for now" + goesOn + "]"
	case d.Deferred && role == "report":
		return "[Group chat \"" + roomName + "\" · replies to your post · you read them during your last task; go on with the work they are for now" + goesOn + "]"
	case d.Deferred && role != "room":
		return "[Message from " + fromName + " · you read it during your last task; answer it now]"
	case d.Retried && role != "room":
		return "[Your last reply wrote a tool call as text, so nothing ran]"
	case d.Resumed && role == "resume":
		return "[DeepSeek Harness restarted while you were working]"
	case d.Resumed && role != "room":
		return "[Message from " + fromName + " · DeepSeek Harness restarted while you were working on it]"
	case d.Resent && role == "reply":
		return "[Reply from " + fromName + " · DeepSeek Harness restarted before it could reach you]"
	case d.Resent && role != "room":
		return "[Message from " + fromName + " · DeepSeek Harness restarted before it could reach you]"
	case role == "reply":
		return "[Reply from " + fromName + goesOn + "]"
	case role == "stopped":
		return "[Stopped by " + fromName + "]"
	case role == "room":
		return "[Group chat \"" + roomName + "\" · " + note + "]"
	case role == "report":
		return "[Group chat \"" + roomName + "\" · replies to your post" + goesOn + "]"
	case role == "kickoff":
		return "[Bot team setup]"
	case role == "continue":
		return "[Retry after a failed turn]"
	case role == "update":
		return "[Your profile was updated — follow the latest version]"
	case role == "secret":
		return "[Secret card]"
	case d.Audience == "user":
		return "[Message from " + fromName + " · the user sees your reply here]"
	}
	return "[Message from " + fromName + "]"
}

// relayMessage builds the user message a delivery puts in a session
// (core/delivery.js relayMessage). Undefined fields are left out.
func (e *Engine) relayMessage(d Delivery) (Message, error) {
	fromName := d.FromName
	if fromName == "" {
		if bot, ok := e.botOf(d.From); ok {
			fromName = bot.Name
		} else {
			fromName = "You"
		}
	}
	roomName := ""
	if d.RoomID != "" {
		roomName = e.owner(e.roomSession(d.RoomID, d.To)).RoomName
	}
	asker := ""
	if w := e.works[d.Work]; d.Work != "" && w != nil {
		if bot, ok := e.botOf(w.From); ok {
			asker = bot.Name
		}
	}
	source := Source{
		Kind: KindBot, Form: "relay", Role: d.Role, ExchangeID: d.ExchangeID, InboxAttempt: d.InboxAttempt,
		SenderName: fromName, Work: d.Work, BoardInline: d.BoardInline, WorkIntent: d.WorkIntent,
		SenderSessionID: d.From, SenderPart: d.FromPart, ReplyTo: d.ReplyTo, RoomID: d.RoomID,
		Deferred: d.Deferred, Resumed: d.Resumed, ResumeOf: d.ResumeOf, RestartOfTurn: d.RestartOfTurn,
		Joined: d.Joined, Retried: d.Retried, AskedBy: d.AskedBy, SenderRoomID: d.FromRoomID, Abandoned: d.Abandoned,
	}
	if d.Audience == "user" {
		source.Audience = "user"
	}
	if d.Role == "request" {
		source.Title = strings.TrimSpace(d.Title)
	}
	origin := d.Initiator
	if origin == nil {
		sender := d.FromPart
		if sender == "" && d.FromRoomID != "" {
			sender = e.roomSession(d.FromRoomID, d.From)
		}
		if sender == "" && d.From != "" {
			sender = e.chatOf(d.From)
		}
		if sender != "" {
			origin = e.origin.delegate(sender, d.From)
		}
	}
	source.GodbotInitiator = origin
	raw, err := json.Marshal(source)
	if err != nil {
		return Message{}, err
	}
	content := []llm.Block{llm.Text(headerFor(d, fromName, roomName, asker) + "\n" + d.Text)}
	for _, image := range d.Images {
		content = append(content, llm.Block{Type: llm.BlockImage, Attachment: image})
	}
	for _, file := range d.Files {
		content = append(content, llm.Block{Type: llm.BlockFile, Attachment: file})
	}
	return Message{ID: e.cfg.NewID(), Role: llm.RoleUser, Content: content, Source: raw}, nil
}

func (e *Engine) roomSession(roomID, botID string) string {
	if e.cfg.Team == nil || roomID == "" {
		return ""
	}
	return e.cfg.Team.RoomSession(roomID, botID)
}

func asFailure(err error, target **llm.Failure) bool { return errors.As(err, target) }

// BareHandoff reports a request whose new input is only a handoff package that
// opens a part: its reply is HandoffAck instead of a model call (parts.js). The
// agent loop answers such a step without calling the model.
func BareHandoff(messages []llm.Message) bool {
	since := 0
	for i, m := range messages {
		if m.Role == llm.RoleAssistant || m.Role == llm.RoleTool {
			since = i + 1
		}
	}
	opened := 0
	for _, m := range messages[since:] {
		s := sourceOf(m)
		if m.Role != llm.RoleUser || (s.Kind != KindUser && s.Kind != KindBot) {
			continue
		}
		if s.Kind != KindBot || !s.bareHandoff() {
			return false
		}
		opened++
	}
	return opened > 0
}

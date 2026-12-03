package team

// Group rounds (core/groups.js) for a writable host. A message to a group opens a
// round: the members it calls answer at the same time ("@Name", or the admin in
// admin mode), or in turn, admin first, when everyone answers a plain message. A
// member answers one call at a time; a call it gets while still at earlier work
// steers that work and lets the round go on, as does a member that goes on working
// with tools a little after it started (ROOM_WORK_GRACE_MS) or one that waits for
// the user's approval. A member that stays silent for ROOM_REPLY_TIMEOUT_MS is
// left behind. What a member says calls the members it names, and whatever it posts
// after the round moved on is a late reply the round, or a new one, takes in.
//
// Everything said in a group goes into its book (ledger/group-<id>.jsonl, the read
// path's groupBook) through RoomStore. The group's own session never calls a model:
// its turn is a synthesized group_relay step (Step) that hands the round the
// messages it took and anchors them in the book (SEM-ROOM-006).
//
// Rounds implements the group side of the turn engine's hooks (turns.RoomHooks and
// the RoomWaiter, LateRoomReply, LateRoomFailure and RoomStepText hooks). Those are
// called with the engine's lock held: nothing here calls the engine from them, only
// from the round's own goroutines.

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Round timing (core/constants.js).
const (
	RoomReplyTimeout = 240 * time.Second
	RoomWorkGrace    = 15 * time.Second
	roomFirstLook    = 12
	roomDeltaMax     = 24
	roomEarlierMax   = 8
)

const roomReplyText = "Reply with your message for the group, no name prefix: in a discussion, one or two short messages. When you are asked to do something, call your first tool in the same step as your opening note — if you stop without a tool call, your turn ends and no work runs. The group does not wait for you and sees what you write while you work: say what you will do, write again only when something matters, and end with the result, never a promise to do it later. Reply [PASS] to stay silent when you have nothing new to add or the message is for someone else."
const roomCalls = `Writing "@Name" calls that member at once, to answer or to do what you ask, as soon as your message is posted: call members before you start on your own part. Members called in one message start together and do not see each other's replies until they post, so when one needs another's result, call the first and ask it to call the next. When a member finishes work you gave it, you answer its result. To only mention a member, write its name without "@".`

// teamTools are the team's own tools: quick, so calling one is no start of work.
var teamTools = map[string]bool{}

func init() {
	for _, name := range strings.Fields(`list_bots message_bot stop_bot create_bot update_bot list_bot_models create_group update_group delete_group
		group_todo post_to_group ask_user show_view request_secret list_secrets group_relay read_own_chat read_group_chat remember forget recall
		read_browser list_capabilities save_capability delete_capability attach_capability detach_capability group_goal group_task work_context
		work_open work_link work_progress work_submit list_connectors request_connector automation`) {
		teamTools[name] = true
	}
}

// RoundRoom is a group as rounds read it.
type RoundRoom struct {
	ID, Name, Admin, Mode, Notice string
	Members                       []string
	// Session is the group's own session.
	Session string
	Goal    map[string]any
}

// RoundMember is a Bot as rounds name it.
type RoundMember struct{ ID, Name string }

// Line is one record of a group's book: a message line {who, botId?, text, kind?,
// …} or a notice; Say gives it its seq and time.
type Line = map[string]any

// RoomStore is the team the rounds run in. Its methods must not call the engine.
type RoomStore interface {
	Room(roomID string) (RoundRoom, bool)
	Member(botID string) (RoundMember, bool)
	// MemberSession is a member's group session, made on its first turn there;
	// brief is what the new session's first prompt starts with.
	MemberSession(ctx context.Context, roomID, botID string) (sessionID, brief string, err error)
	// Say appends a line to the group's book and its log and returns its seq.
	Say(roomID string, line Line) int64
	// Record appends a record that is no line (an anchor, a round's end).
	Record(roomID string, record Line)
	// Seq is the group's last seq.
	Seq(roomID string) int64
	// Log is the latest lines of the group, oldest first.
	Log(roomID string) []Line
	// Seen is where a member read the group up to; ok false when it never did.
	Seen(roomID, botID string) (int64, bool)
	// SetSeen advances only the session that actually received the delivery.
	SetSeen(roomID, botID, sessionID string, seq int64)
	// Owner is the member and group of a member session.
	Owner(sessionID string) (botID, roomID string)
}

// RoundEngine is the turn engine as rounds use it.
type RoundEngine interface {
	Deliver(ctx context.Context, d turns.Delivery) (string, error)
	Followup(ctx context.Context, sessionID string, m turns.Message) error
	// Busy reports a member session with a live turn or subagents.
	Busy(sessionID string) bool
	StopRoomTurn(sessionID, exchangeID string)
	WaitsForApproval(sessionID string) bool
	Cancel(ctx context.Context, sessionID string, cause turns.Cause, keepInbox bool) error
}

// RoundsConfig wires Rounds.
type RoundsConfig struct {
	Store  RoomStore
	Engine RoundEngine
	Now    func() time.Time
	NewID  func() string
	// AfterFunc schedules the waits; time.AfterFunc by default.
	AfterFunc func(time.Duration, func()) turns.Timer
	Warn      func(format string, args ...any)
	// ReplyTimeout and WorkGrace are the waits (240 s, 15 s).
	ReplyTimeout, WorkGrace time.Duration
	// Language is what a new group's greeting is written in.
	Language func() string
	// WorkspaceReview finds a completed member turn's changes, if it wrote files.
	WorkspaceReview func(work map[string]any) map[string]any
}

// Post is one message a round takes in: the user's, a Bot's post, a greeting.
type Post struct {
	Text            string
	Images          []json.RawMessage
	Files           []json.RawMessage
	Via             string
	BotID           string
	Name            string
	Kickoff         bool
	GoalCue, GoalID string
	// A Bot's post: its kind.
	Member, Late, Progress, Quiet, Resumed, Stopped, Done bool
	Failed                                                *turns.Failure
	AskedBy                                               string
	// Work is the member's turn the post comes from, which its line opens.
	Work map[string]any
}

func (p Post) event() bool {
	return p.Failed != nil || p.Resumed || p.Stopped || p.Done || p.GoalCue == "resume"
}

func (p Post) userPost() bool { return p.BotID == "" && !p.Kickoff && !p.event() }

type slot struct {
	id, name, status, note, by string
	ordered                    bool
	batch                      int
}

type startedTurn struct{ botID, sessionID, exchangeID string }

type round struct {
	roomID      string
	callID      string
	slots       []*slot
	startSeq    int64
	batches     int
	kickoff     bool
	userMessage bool
	soleAdmin   *RoundMember
	passed      []string
	failed      []string
	started     []startedTurn
	closed      bool
	turns       int
	ctx         context.Context
	cancel      context.CancelFunc
	nudge       chan struct{}
	// failover is the user's message that opened the round, the task a backup Bot
	// takes over from a member whose model call failed (groups.js failoverInput).
	failover *FailoverInput
}

// FailoverInput is the task a round call offers a backup Bot.
type FailoverInput struct {
	Text          string
	Images, Files []json.RawMessage
}

func (rd *round) wake() {
	select {
	case rd.nudge <- struct{}{}:
	default:
	}
}

// reply is how a member's call ended.
type reply struct {
	text                               *string
	failure                            *turns.Failure
	missed, working, approval, stopped bool
}

type waiter struct {
	sessionID, botID, roomID string
	done                     chan reply
	finished                 bool
	timer, grace             turns.Timer
	say                      func(text string)
	failover                 *FailoverInput
}

// Rounds runs a host's group rounds.
type Rounds struct {
	cfg RoundsConfig

	mu          sync.Mutex
	running     map[string]*round
	finalizing  map[string]bool
	laterPosts  map[string][]Post
	stoppedFin  map[string]bool
	waiters     map[string]*waiter
	helperNoted map[string]bool
	closed      bool
	wg          sync.WaitGroup
}

type stdTimer struct{ *time.Timer }

// NewRounds builds the rounds of a host.
func NewRounds(cfg RoundsConfig) *Rounds {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = uuid.NewString
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = func(d time.Duration, f func()) turns.Timer { return stdTimer{time.AfterFunc(d, f)} }
	}
	if cfg.ReplyTimeout == 0 {
		cfg.ReplyTimeout = RoomReplyTimeout
	}
	if cfg.WorkGrace == 0 {
		cfg.WorkGrace = RoomWorkGrace
	}
	if cfg.Warn == nil {
		cfg.Warn = func(string, ...any) {}
	}
	return &Rounds{cfg: cfg, running: map[string]*round{}, finalizing: map[string]bool{}, laterPosts: map[string][]Post{},
		stoppedFin: map[string]bool{}, waiters: map[string]*waiter{}, helperNoted: map[string]bool{}}
}

// Close stops every round and waits for them.
func (r *Rounds) Close() {
	r.mu.Lock()
	r.closed = true
	for _, rd := range r.running {
		rd.cancel()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Rounds) now() int64 { return r.cfg.Now().UnixMilli() }

func (r *Rounds) async(f func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		f()
	}()
}

// --- names and mentions ------------------------------------------------------------

var (
	literalText    = regexp.MustCompile("```[\\s\\S]*?(?:```|$)|`[^`\\n]*`|\\[[^\\]\\n]*\\]\\([^)\\s]*(?:\\s+(?:\"[^\"\\n]*\"|'[^'\\n]*'))?\\)")
	nameGoesOn     = regexp.MustCompile(`(?i)^(?:[a-z0-9_\-/\\]|\.[a-z0-9_-])`)
	addressBefore  = regexp.MustCompile(`(?i)[a-z0-9_./]`)
	allWords       = []string{"all", "everyone", "所有人", "全体"}
	passText       = regexp.MustCompile(`(?i)^\s*[[【(（]\s*pass\s*[\]】)）]|^\s*pass\s*[.。!！]?\s*$`)
	ownNamePattern = func(name string) *regexp.Regexp {
		return regexp.MustCompile(`^\s*\**` + regexp.QuoteMeta(name) + `\**\s*[:：]\s*`)
	}
)

// isPass: an empty reply or [PASS] says nothing.
func isPass(text string) bool { return text == "" || passText.MatchString(text) }

// stripOwnName drops the "Name:" a model echoes from the transcript format.
func stripOwnName(name, text string) string {
	return strings.TrimSpace(ownNamePattern(name).ReplaceAllString(text, ""))
}

func fitsAt(text string, at int, word string) bool {
	if at+len(word) > len(text) || !strings.EqualFold(text[at:at+len(word)], word) {
		return false
	}
	return !nameGoesOn.MatchString(text[at+len(word):])
}

// mentions are the members "@Name" calls in text, in order, and whether "@all"
// calls everyone (src/team/mentions.js mentionSpans).
func mentions(text string, members []RoundMember) (bool, []RoundMember) {
	var skip [][2]int
	for _, at := range literalText.FindAllStringIndex(text, -1) {
		skip = append(skip, [2]int{at[0], at[1]})
	}
	byLength := slices.Clone(members)
	slices.SortStableFunc(byLength, func(a, b RoundMember) int { return len(b.Name) - len(a.Name) })
	all := false
	var found []RoundMember
	for at := strings.IndexByte(text, '@'); at >= 0; {
		inLiteral := slices.ContainsFunc(skip, func(s [2]int) bool { return at < s[1] && s[0] < at+1 })
		if !(at > 0 && addressBefore.MatchString(text[at-1:at])) && !inLiteral {
			end := -1
			for _, m := range byLength {
				if m.Name != "" && fitsAt(text, at+1, m.Name) {
					if !slices.ContainsFunc(found, func(f RoundMember) bool { return f.ID == m.ID }) {
						found = append(found, m)
					}
					end = at + 1 + len(m.Name)
					break
				}
			}
			if end < 0 {
				for _, word := range allWords {
					if fitsAt(text, at+1, word) {
						all, end = true, at+1+len(word)
						break
					}
				}
			}
			if end > 0 {
				at = end - 1
			}
		}
		next := strings.IndexByte(text[at+1:], '@')
		if next < 0 {
			break
		}
		at += next + 1
	}
	return all, found
}

func (r *Rounds) members(room RoundRoom) []RoundMember {
	var out []RoundMember
	for _, id := range room.Members {
		if m, ok := r.cfg.Store.Member(id); ok {
			out = append(out, m)
		}
	}
	return out
}

func (room RoundRoom) has(botID string) bool { return slices.Contains(room.Members, botID) }

func isAdmin(room RoundRoom, botID string) bool { return botID != "" && room.Admin == botID }

// --- opening and calls ----------------------------------------------------------------

// openingCall: who a post calls (groups.js openingCall). ordered: everyone answers
// a plain message in turn, admin first.
func (r *Rounds) openingCall(room RoundRoom, opener Post) ([]RoundMember, bool) {
	everyone := r.members(room)
	var members []RoundMember
	var admin *RoundMember
	for _, m := range everyone {
		if m.ID == opener.BotID {
			continue
		}
		members = append(members, m)
		if isAdmin(room, m.ID) {
			m := m
			admin = &m
		}
	}
	adminOnly := func() []RoundMember {
		if admin != nil {
			return []RoundMember{*admin}
		}
		return nil
	}
	if opener.Kickoff {
		return adminOnly(), false
	}
	if opener.Quiet {
		return nil, false
	}
	if opener.Done {
		return filterMembers(members, func(m RoundMember) bool { return m.ID == opener.AskedBy }), false
	}
	if opener.GoalCue != "" {
		return adminOnly(), false
	}
	all, named := mentions(opener.Text, everyone)
	found := filterMembers(named, func(m RoundMember) bool { return m.ID != opener.BotID })
	switch {
	case opener.Progress:
		return found, false
	case opener.Late:
		if len(found) > 0 {
			return found, false
		}
		return filterMembers(members, func(m RoundMember) bool { return m.ID == opener.AskedBy }), false
	case opener.Member:
		return found, false
	case len(found) > 0 && !all:
		return found, false
	case !all && room.Mode == "admin" && admin != nil:
		return []RoundMember{*admin}, false
	}
	speakers := members
	if admin != nil {
		speakers = append([]RoundMember{*admin}, filterMembers(members, func(m RoundMember) bool { return m.ID != admin.ID })...)
	}
	return speakers, !all && len(speakers) > 1
}

func filterMembers(list []RoundMember, keep func(RoundMember) bool) []RoundMember {
	var out []RoundMember
	for _, m := range list {
		if keep(m) {
			out = append(out, m)
		}
	}
	return out
}

// callIn calls members into a round (groups.js callIn, SEM-ROOM-004). Ordered calls
// go ahead of the ordered calls still waiting, in their own order; the others start
// as soon as their member is free. A member still waiting is called once, with the
// newest note.
func (r *Rounds) callIn(rd *round, callees []RoundMember, note, by string, ordered bool) {
	if len(callees) == 0 {
		return
	}
	rd.batches++
	var last *slot
	for _, peer := range callees {
		waiting := slices.IndexFunc(rd.slots, func(s *slot) bool {
			return s.id == peer.ID && s.status == "waiting" && (by == "" || s.by == "" || s.by == by)
		})
		moves := waiting < 0 || (ordered && rd.slots[waiting].ordered)
		var s *slot
		if waiting < 0 {
			s = &slot{id: peer.ID, name: peer.Name, status: "waiting"}
		} else {
			s = rd.slots[waiting]
		}
		if moves && waiting >= 0 {
			rd.slots = slices.Delete(rd.slots, waiting, waiting+1)
		}
		s.note, s.batch, s.by = note, rd.batches, by
		switch {
		case !moves:
			s.ordered = false
		case !ordered:
			rd.slots = append(rd.slots, s)
		default:
			s.ordered = true
			at := len(rd.slots)
			if last != nil {
				at = slices.Index(rd.slots, last) + 1
			} else if queue := slices.IndexFunc(rd.slots, func(o *slot) bool { return o.ordered && o.status == "waiting" }); queue >= 0 {
				at = queue
			}
			rd.slots = slices.Insert(rd.slots, at, s)
			last = s
		}
	}
	rd.wake()
}

// startable: a waiting call whose member answers nothing else in this round; an
// ordered one also waits for the ordered calls before it.
func startable(rd *round, s *slot) bool {
	if s.status != "waiting" || slices.ContainsFunc(rd.slots, func(o *slot) bool { return o.id == s.id && o.status == "speaking" }) {
		return false
	}
	if !s.ordered {
		return true
	}
	at := slices.Index(rd.slots, s)
	for i, o := range rd.slots {
		if !o.ordered || o == s {
			continue
		}
		if o.status == "speaking" || (o.status == "waiting" && i < at) {
			return false
		}
	}
	return true
}

// --- the relay step ----------------------------------------------------------------

// Relay hands a round the messages the group's own session took, and anchors them
// in the book: the chat shows the rows from `from` up to the next anchor.
func (r *Rounds) Relay(roomID string, posts []Post) (int64, string) {
	return r.relay(roomID, "", posts)
}

func (r *Rounds) relay(roomID, callID string, posts []Post) (int64, string) {
	from := r.cfg.Store.Seq(roomID) + 1
	anchor := r.cfg.NewID()
	r.cfg.Store.Record(roomID, Line{"event": "anchor", "id": anchor, "from": from, "time": r.now()})
	room, ok := r.cfg.Store.Room(roomID)
	if !ok {
		return from, anchor
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return from, anchor
	}
	switch {
	case r.running[roomID] != nil:
		r.joinRound(room, r.running[roomID], posts)
	case r.finalizing[roomID]:
		r.laterPosts[roomID] = append(r.laterPosts[roomID], posts...)
	default:
		left := r.laterPosts[roomID]
		delete(r.laterPosts, roomID)
		r.startRound(room, callID, append(left, posts...))
	}
	return from, anchor
}

// postsOf reads the messages that open a relay from the input a step took: the
// user's, a scheduled task's, a Bot's post and a greeting.
func postsOf(messages []turns.Message) []Post {
	var posts []Post
	for _, m := range messages {
		var s turns.Source
		_ = json.Unmarshal(m.Source, &s)
		text := textOfBlocks(m.Content)
		switch {
		case m.Role != llm.RoleUser:
		case s.Kind == turns.KindUser:
			p := Post{Text: text}
			for _, block := range m.Content {
				switch block.Type {
				case llm.BlockImage:
					p.Images = append(p.Images, block.Attachment)
				case llm.BlockFile:
					p.Files = append(p.Files, block.Attachment)
				}
			}
			posts = append(posts, p)
		case s.Kind == turns.KindSchedule:
			posts = append(posts, Post{Text: text})
		case s.Kind == turns.KindBot && s.Role == "kickoff":
			posts = append(posts, Post{Kickoff: true})
		case s.Kind == turns.KindBot && s.Role == "goal" && (s.GoalCue == "draft" || s.GoalCue == "resume"):
			posts = append(posts, Post{Text: text, GoalCue: s.GoalCue, GoalID: s.GoalID})
		case s.Kind == turns.KindBot && s.Role == "post":
			var flags struct {
				Member, Late, Progress, Quiet, Resumed, Stopped, Done bool
				Failed                                                *turns.Failure
				AskedBy                                               string
				Work                                                  map[string]any
			}
			_ = json.Unmarshal(m.Source, &flags)
			if _, rest, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(text, "[Group post from") {
				text = rest
			}
			posts = append(posts, Post{Text: text, BotID: s.SenderSessionID, Name: s.SenderName, Member: flags.Member, Late: flags.Late,
				Progress: flags.Progress, Quiet: flags.Quiet, Resumed: flags.Resumed, Stopped: flags.Stopped, Done: flags.Done,
				Failed: flags.Failed, AskedBy: flags.AskedBy, Work: flags.Work})
		}
	}
	return posts
}

func textOfBlocks(content []llm.Block) string {
	var parts []string
	for _, block := range content {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Step is the group's own session's step (SEM-ROOM-006): no model is called. A
// step that took a message to relay runs group_relay; one with nothing new ends
// the turn at once.
func (r *Rounds) Step(ctx context.Context, step *turns.Step, roomID string) (turns.StepEnd, error) {
	if err := step.AppendInput(ctx); err != nil {
		return 0, err
	}
	posts := postsOf(step.Messages)
	source := json.RawMessage(`{"provider":"godbot-group-relay","model":"relay"}`)
	if len(posts) == 0 {
		_, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: map[string]any{
			"turn": step.Turn, "step": step.Number,
			"message": llm.Message{ID: r.cfg.NewID(), Role: llm.RoleAssistant, Content: []llm.Block{}, Source: source},
		}})
		return turns.StepCompleted, err
	}
	callID := "toolu_relay_" + strings.ReplaceAll(r.cfg.NewID(), "-", "")
	args := `{"roundId":"` + strconv.FormatInt(r.now(), 10) + "-" + r.cfg.NewID() + `"}`
	if _, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: map[string]any{
		"turn": step.Turn, "step": step.Number,
		"message": llm.Message{ID: r.cfg.NewID(), Role: llm.RoleAssistant, Content: []llm.Block{llm.ToolCall(callID, "group_relay", args)}, Source: source},
	}}, session.Draft{Type: session.TypeToolCall, Data: map[string]any{"turn": step.Turn, "step": step.Number, "callId": callID, "name": "group_relay", "arguments": args}}); err != nil {
		return 0, err
	}
	from, anchor := r.relay(roomID, callID, posts)
	result, _ := json.Marshal(map[string]any{"from": from, "anchor": anchor})
	_, err := step.Append(ctx, session.Draft{Type: session.TypeToolResult, SurfaceOp: session.Append, Data: map[string]any{
		"turn": step.Turn, "step": step.Number,
		"message": map[string]any{"id": r.cfg.NewID(), "role": "tool", "toolCallId": callID, "toolName": "group_relay",
			"content": []llm.Block{llm.Text(string(result))}, "source": map[string]any{"kind": "tool", "callId": callID}},
	}})
	if err != nil {
		return 0, err
	}
	return turns.StepContinue, nil
}

// --- rounds ----------------------------------------------------------------------------

// joinRound takes posts into a running round (groups.js joinRound): the user's
// messages are logged and answered in it, a Bot's post calls its members in it. A
// greeting, a message with images or files, and every post after one, opens the
// next round instead, so the order holds (SEM-ROOM-005). Called with r.mu held.
func (r *Rounds) joinRound(room RoundRoom, rd *round, posts []Post) {
	if rd.closed || rd.ctx.Err() != nil {
		r.laterPosts[room.ID] = append(r.laterPosts[room.ID], posts...)
		return
	}
	deferring := len(r.laterPosts[room.ID]) > 0
	for _, post := range roomGoalPosts(room, posts) {
		own := rd.kickoff || post.Kickoff || len(post.Images) > 0 || len(post.Files) > 0
		if own || deferring {
			deferring = true
			r.laterPosts[room.ID] = append(r.laterPosts[room.ID], post)
			continue
		}
		if post.BotID != "" {
			sender, ok := r.cfg.Store.Member(post.BotID)
			if !ok {
				continue
			}
			r.sayPost(room, sender, post)
			r.callPost(room, rd, sender, post)
			continue
		}
		if post.GoalCue != "resume" {
			r.cfg.Store.Say(room.ID, userLine(post))
			rd.userMessage = true
		}
		all, found := mentions(post.Text, r.members(room))
		note := "new message from the user"
		if all || len(found) > 0 {
			note = "the user mentioned you"
		}
		if post.GoalCue != "" {
			note = roomGoalCueNote(post.GoalCue)
		}
		speakers, ordered := r.openingCall(room, post)
		r.callIn(rd, speakers, note, "", ordered)
	}
	rd.wake()
}

func userLine(post Post) Line {
	line := Line{"who": "User", "text": post.Text, "session": true}
	if post.GoalCue == "draft" {
		delete(line, "session")
	}
	if len(post.Images) > 0 {
		line["images"] = post.Images
	}
	if len(post.Files) > 0 {
		line["files"] = post.Files
	}
	if post.Via != "" {
		line["via"] = post.Via
	}
	return line
}

// sayPost logs a Bot's post or its event line.
func (r *Rounds) sayPost(room RoundRoom, sender RoundMember, post Post) {
	switch {
	case post.Failed != nil:
	case post.Resumed || post.Stopped || post.Done:
		kind := "resumed"
		switch {
		case post.Done:
			kind = "done"
		case post.Stopped:
			kind = "stopped"
		}
		r.cfg.Store.Say(room.ID, withWork(Line{"who": sender.Name, "botId": sender.ID, "kind": kind, "text": ""}, post.Work))
	default:
		line := Line{"who": sender.Name, "botId": sender.ID, "text": post.Text, "session": true}
		if len(post.Files) > 0 {
			line["files"] = post.Files
		}
		r.cfg.Store.Say(room.ID, withWork(line, post.Work))
	}
}

// callPost calls the members a Bot's post names, in the running round.
func (r *Rounds) callPost(room RoundRoom, rd *round, sender RoundMember, post Post) {
	if (post.Failed != nil && post.AskedBy == "") || post.Resumed || post.Stopped {
		if post.Failed != nil {
			rd.failed = append(rd.failed, sender.Name)
		}
		return
	}
	post.BotID = sender.ID
	speakers, ordered := r.openingCall(room, post)
	_, named := mentions(post.Text, r.members(room))
	var by, rest []RoundMember
	for _, peer := range speakers {
		if slices.ContainsFunc(named, func(m RoundMember) bool { return m.ID == peer.ID }) {
			by = append(by, peer)
		} else {
			rest = append(rest, peer)
		}
	}
	note := sender.Name + " mentioned you"
	restNote := ""
	if post.Done {
		note = sender.Name + " finished the work you asked for"
		restNote = note
	}
	r.callIn(rd, by, note, sender.ID, ordered)
	r.callIn(rd, rest, restNote, "", ordered)
}

// startRound runs a round in the group (groups.js startRound). Called with r.mu held.
func (r *Rounds) startRound(room RoundRoom, callID string, posts []Post) {
	if callID == "" {
		// A round started by deferred posts has no new group_relay call.
		callID = r.cfg.NewID()
	}
	ctx, cancel := context.WithCancel(context.Background())
	rd := &round{roomID: room.ID, callID: callID, ctx: ctx, cancel: cancel, nudge: make(chan struct{}, 1)}
	r.running[room.ID] = rd
	r.async(func() { r.runRoundFrom(room, rd, posts) })
}

func (r *Rounds) runRoundFrom(room RoundRoom, rd *round, posts []Post) {
	if len(posts) == 0 {
		posts = []Post{{}}
	}
	r.mu.Lock()
	if slices.ContainsFunc(posts, func(post Post) bool { return post.GoalCue != "" }) {
		if current, ok := r.cfg.Store.Room(room.ID); ok {
			room = current
		}
	}
	posts = roomGoalPosts(room, posts)
	rd.startSeq = r.cfg.Store.Seq(room.ID) + 1
	for _, post := range posts {
		if post.Kickoff || post.event() {
			continue
		}
		if post.BotID != "" {
			if sender, ok := r.cfg.Store.Member(post.BotID); ok {
				r.sayPost(room, sender, post)
			}
			continue
		}
		r.cfg.Store.Say(room.ID, userLine(post))
	}
	opener := Post{Quiet: true}
	for i := len(posts) - 1; i >= 0; i-- {
		if !posts[i].event() {
			opener = posts[i]
			break
		}
	}
	if opener.Quiet {
		for i := len(posts) - 1; i >= 0; i-- {
			if posts[i].GoalCue == "resume" {
				opener = posts[i]
				break
			}
		}
	}
	speakers, ordered := r.openingCall(room, opener)
	_, named := mentions(opener.Text, r.members(room))
	rd.kickoff = opener.Kickoff
	rd.userMessage = slices.ContainsFunc(posts, Post.userPost)
	if opener.userPost() && opener.GoalCue == "" {
		rd.failover = &FailoverInput{Text: opener.Text, Images: opener.Images, Files: opener.Files}
	}
	var admin *RoundMember
	for _, m := range r.members(room) {
		if isAdmin(room, m.ID) {
			m := m
			admin = &m
		}
	}
	draft := slices.ContainsFunc(posts, func(p Post) bool { return p.GoalCue == "draft" })
	if draft && admin != nil && !slices.ContainsFunc(speakers, func(m RoundMember) bool { return m.ID == admin.ID }) {
		speakers = append(speakers, *admin)
	}
	if opener.BotID == "" && !opener.Kickoff && opener.GoalCue == "" && room.Mode == "admin" && admin != nil && len(speakers) == 1 && speakers[0].ID == admin.ID {
		rd.soleAdmin = admin
	}
	rd.batches = 1
	for _, m := range speakers {
		s := &slot{id: m.ID, name: m.Name, status: "waiting", batch: 1, ordered: ordered}
		if opener.Kickoff {
			s.note = "the group was just created"
		}
		if opener.GoalCue != "" {
			s.note = roomGoalCueNote(opener.GoalCue)
		} else if draft && isAdmin(room, m.ID) {
			s.note = roomGoalCueNote("draft")
		}
		if opener.BotID != "" && slices.ContainsFunc(named, func(n RoundMember) bool { return n.ID == m.ID }) {
			s.by = opener.BotID
		}
		if opener.Done {
			s.note = opener.Name + " finished the work you asked for"
		}
		rd.slots = append(rd.slots, s)
	}
	for _, post := range posts {
		if post.event() && post.BotID != "" {
			if sender, ok := r.cfg.Store.Member(post.BotID); ok {
				r.sayPost(room, sender, post)
				if post.Failed != nil {
					rd.failed = append(rd.failed, sender.Name)
				}
			}
		}
	}
	from := rd.startSeq
	r.mu.Unlock()

	r.runRound(room.ID, rd)

	r.mu.Lock()
	r.finalizing[room.ID] = true
	if r.running[room.ID] == rd {
		delete(r.running, room.ID)
	}
	to := r.cfg.Store.Seq(room.ID)
	record := Line{"event": "round", "from": from, "to": to, "passed": nonNil(rd.passed), "failed": nonNil(rd.failed), "time": r.now()}
	aborted := rd.ctx.Err() != nil
	if aborted {
		record["stopped"] = true
	}
	r.cfg.Store.Record(room.ID, record)
	started := slices.Clone(rd.started)
	r.mu.Unlock()
	if aborted {
		for _, turn := range started {
			r.cfg.Engine.StopRoomTurn(turn.sessionID, turn.exchangeID)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.finalizing, room.ID)
	later := r.laterPosts[room.ID]
	stopped := r.stoppedFin[room.ID]
	delete(r.stoppedFin, room.ID)
	if current, ok := r.cfg.Store.Room(room.ID); ok && !aborted && !stopped && !r.closed && len(later) > 0 {
		delete(r.laterPosts, room.ID)
		r.startRound(current, "", later)
	}
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// runRound runs every call that can start until no turn runs and no call waits.
func (r *Rounds) runRound(roomID string, rd *round) {
	done := make(chan struct{}, 64)
	for {
		r.mu.Lock()
		if rd.ctx.Err() != nil {
			rd.closed = true
			r.mu.Unlock()
			break
		}
		room, ok := r.cfg.Store.Room(roomID)
		for _, s := range rd.slots {
			if !ok || !startable(rd, s) {
				continue
			}
			s.status = "speaking"
			rd.turns++
			s := s
			r.async(func() {
				r.memberTurn(room, rd, s)
				r.mu.Lock()
				rd.turns--
				r.mu.Unlock()
				done <- struct{}{}
			})
		}
		waiting := slices.ContainsFunc(rd.slots, func(s *slot) bool { return s.status == "waiting" })
		if rd.turns == 0 && (!waiting || !ok) {
			rd.closed = true
			r.mu.Unlock()
			break
		}
		r.mu.Unlock()
		select {
		case <-done:
		case <-rd.nudge:
		case <-rd.ctx.Done():
		}
	}
	// Turns still running finish (a stopped round cancels their waits).
	for {
		r.mu.Lock()
		n := rd.turns
		r.mu.Unlock()
		if n == 0 {
			break
		}
		<-done
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if rd.soleAdmin != nil {
		alone := slices.ContainsFunc(rd.slots, func(s *slot) bool { return s.id == rd.soleAdmin.ID && s.status == "passed" })
		answered := slices.ContainsFunc(rd.slots, func(s *slot) bool {
			return s.status == "posted" || s.status == "working" || s.status == "waiting-approval"
		})
		if alone && !answered {
			r.cfg.Store.Say(roomID, Line{"who": "Godbot", "kind": "notice", "reason": "admin-passed", "names": []string{rd.soleAdmin.Name}, "about": rd.soleAdmin.ID})
		}
	}
}

// memberTurn is one call's turn in the round.
func (r *Rounds) memberTurn(room RoundRoom, rd *round, s *slot) {
	member, ok := r.cfg.Store.Member(s.id)
	current, roomOK := r.cfg.Store.Room(room.ID)
	if !ok || !roomOK || !current.has(s.id) {
		r.setStatus(s, "left")
		return
	}
	room = current
	sessionID, brief, err := r.cfg.Store.MemberSession(rd.ctx, room.ID, member.ID)
	if err != nil {
		r.cfg.Warn("godbot: group Session for %s in %s failed: %s", member.Name, room.Name, err)
		r.mu.Lock()
		s.status = "failed"
		rd.failed = append(rd.failed, member.Name)
		r.mu.Unlock()
		r.noteFailure(room, member, turns.Failure{Code: "SESSION", Message: headOf(err.Error(), 300)})
		return
	}
	if sessionID == "" {
		r.setStatus(s, "left")
		return
	}
	r.mu.Lock()
	text, images, files := r.roomPrompt(room, member, rd, s)
	r.mu.Unlock()
	if brief != "" {
		text = brief + "\n\n" + text
	}
	note := s.note
	if note == "" {
		note = "your turn"
	}
	startedAt := r.now()
	var said []string
	called := map[string]bool{}
	res := r.roomTurn(room, member, sessionID, rd, s, text, images, files, note, func(line string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		said = append(said, line)
		r.callFrom(room, rd, member, line, called)
	})
	// The turn that answered (or still runs), for the line's process.
	work := r.workOf(sessionID)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case res.failure != nil:
		s.status = "failed"
		rd.failed = append(rd.failed, member.Name)
		r.noteFailure(room, member, *res.failure)
	case res.approval:
		s.status = "waiting-approval"
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "kind": "approval"}, work))
	case res.working:
		s.status = "working"
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "kind": "working"}, work))
	case res.text != nil && !isPass(*res.text):
		s.status = "posted"
		final := *res.text
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "text": final, "duration": r.now() - startedAt}, work))
		r.callFrom(room, rd, member, final, called)
	case res.text != nil && r.hasWorkspaceReview(work):
		// A member can write files and finish without a final answer. Its completion
		// line opens the change review and wakes an offline phone.
		s.status = "posted"
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "kind": "done", "text": ""}, work))
	case res.text != nil && len(said) > 0:
		s.status = "posted"
	default:
		switch {
		case res.stopped:
			s.status = "cancelled"
		case res.text != nil:
			s.status = "passed"
		default:
			s.status = "missed"
		}
		rd.passed = append(rd.passed, member.Name)
		if res.missed {
			r.cfg.Store.Say(room.ID, Line{"who": "Godbot", "kind": "notice", "reason": "missed", "names": []string{member.Name},
				"about": member.ID, "minutes": int(r.cfg.ReplyTimeout / time.Minute)})
		}
	}
}

func (r *Rounds) setStatus(s *slot, status string) {
	r.mu.Lock()
	s.status = status
	r.mu.Unlock()
}

// noteFailure logs a member's failed model call; called with or without r.mu.
func (r *Rounds) noteFailure(room RoundRoom, member RoundMember, f turns.Failure) {
	line := Line{"who": "Godbot", "kind": "notice", "reason": "failed", "names": []string{member.Name}, "about": member.ID,
		"detail": failureText(f), "code": f.Code, "message": f.Message}
	if f.Status != 0 {
		line["status"] = f.Status
	}
	r.cfg.Store.Say(room.ID, line)
}

func failureText(f turns.Failure) string {
	text := f.Code
	if f.Status != 0 {
		text += " " + strconv.Itoa(f.Status)
	}
	if f.Message != "" {
		text += ": " + f.Message
	}
	return text
}

// roomTurn delivers one call and waits for how it ends (groups.js roomTurn,
// SEM-ROOM-001 to 003).
func (r *Rounds) roomTurn(room RoundRoom, member RoundMember, sessionID string, rd *round, s *slot, text string,
	images, files []json.RawMessage, note string, heard func(string)) reply {
	if rd.ctx.Err() != nil {
		return reply{stopped: true}
	}
	exchangeID := r.cfg.NewID()
	seenAt := r.cfg.Store.Seq(room.ID)
	busy := r.cfg.Engine.Busy(sessionID)
	w := &waiter{sessionID: sessionID, botID: member.ID, roomID: room.ID, done: make(chan reply, 1)}
	if s.by == "" {
		w.failover = rd.failover
	}
	w.say = func(raw string) {
		step := stripOwnName(member.Name, raw)
		if isPass(step) {
			return
		}
		r.cfg.Store.Say(room.ID, withWork(Line{"who": member.Name, "botId": member.ID, "text": step}, r.workOf(sessionID)))
		heard(step)
	}
	r.mu.Lock()
	rd.started = append(rd.started, startedTurn{botID: member.ID, sessionID: sessionID, exchangeID: exchangeID})
	r.waiters[exchangeID] = w
	r.touch(w)
	r.mu.Unlock()
	stop := context.AfterFunc(rd.ctx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.finish(exchangeID, reply{stopped: true})
	})
	defer stop()
	d := turns.Delivery{To: member.ID, SessionID: sessionID, Role: "room", RoomID: room.ID, ExchangeID: exchangeID, Note: note,
		Text: text, Images: images, Files: files, Steer: busy, AskedBy: s.by, Initiator: turns.PersonOrigin(), RoundStart: rd.startSeq}
	if _, err := r.cfg.Engine.Deliver(rd.ctx, d); err != nil {
		r.cfg.Warn("godbot: group delivery to %s failed: %s", member.Name, err)
		r.mu.Lock()
		r.finish(exchangeID, reply{failure: &turns.Failure{Code: "SESSION", Message: headOf(err.Error(), 300)}})
		r.mu.Unlock()
	} else {
		r.cfg.Store.SetSeen(room.ID, member.ID, sessionID, seenAt)
		r.mu.Lock()
		switch {
		case r.cfg.Engine.WaitsForApproval(sessionID):
			r.finish(exchangeID, reply{approval: true})
		case busy:
			r.finish(exchangeID, reply{working: true})
		}
		r.mu.Unlock()
	}
	res := <-w.done
	if res.text != nil {
		t := stripOwnName(member.Name, strings.TrimSpace(*res.text))
		res.text = &t
	}
	return res
}

// touch restarts a waiter's no-answer wait. Called with r.mu held.
func (r *Rounds) touch(w *waiter) {
	if w.finished {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	var timer turns.Timer
	timer = r.cfg.AfterFunc(r.cfg.ReplyTimeout, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if w.timer == timer {
			r.finishWaiter(w, reply{missed: true})
		}
	})
	w.timer = timer
}

// work starts a waiter's work grace. Called with r.mu held.
func (r *Rounds) work(w *waiter) {
	if w.finished || w.grace != nil {
		return
	}
	w.grace = r.cfg.AfterFunc(r.cfg.WorkGrace, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.finishWaiter(w, reply{working: true})
	})
}

func (r *Rounds) finish(exchangeID string, res reply) bool {
	w := r.waiters[exchangeID]
	if w == nil {
		return false
	}
	r.finishWaiter(w, res)
	return true
}

func (r *Rounds) finishWaiter(w *waiter, res reply) {
	if w.finished {
		return
	}
	w.finished = true
	if w.timer != nil {
		w.timer.Stop()
	}
	if w.grace != nil {
		w.grace.Stop()
	}
	for id, other := range r.waiters {
		if other == w {
			delete(r.waiters, id)
		}
	}
	w.done <- res
}

// waitersOf are the calls a member session answers; a member that moved on to a
// fresh session is found by member and group.
func (r *Rounds) waitersOf(sessionID string, owner func(string) (string, string)) []*waiter {
	var out []*waiter
	botID, roomID := "", ""
	if owner != nil {
		botID, roomID = owner(sessionID)
	}
	for _, w := range r.waiters {
		if w.sessionID == sessionID || (botID != "" && w.botID == botID && w.roomID == roomID) {
			out = append(out, w)
		}
	}
	return out
}

// callFrom calls the members a member's message names; the admin's "@all" calls
// everyone. Called with r.mu held.
func (r *Rounds) callFrom(room RoundRoom, rd *round, member RoundMember, text string, called map[string]bool) {
	everyone := r.members(room)
	all, named := mentions(text, everyone)
	var callees []RoundMember
	for _, m := range named {
		if m.ID != member.ID {
			callees = append(callees, m)
		}
	}
	if isAdmin(room, member.ID) && all {
		for _, m := range everyone {
			if m.ID != member.ID && !slices.ContainsFunc(callees, func(c RoundMember) bool { return c.ID == m.ID }) {
				callees = append(callees, m)
			}
		}
	}
	callees = filterMembers(callees, func(m RoundMember) bool { return !called[m.ID] })
	for _, m := range callees {
		called[m.ID] = true
	}
	if len(callees) == 0 || rd.closed {
		return
	}
	r.callIn(rd, callees, member.Name+" mentioned you", member.ID, false)
}

// --- the member prompt ------------------------------------------------------------------

func speakerOf(line Line) string {
	who, _ := line["who"].(string)
	if line["botId"] != nil && slices.Contains([]string{"user", "you"}, strings.ToLower(strings.TrimSpace(who))) {
		return `Bot "` + who + `"`
	}
	return who
}

func noticeLine(line Line) string {
	names := stringsOf(line["names"])
	switch str(line["reason"]) {
	case "missed":
		return strings.Join(names, " and ") + " did not answer within " + strconv.FormatInt(number(line["minutes"]), 10) + " minutes, so this round moved on without it. If it is still working, it posts its result later as a late reply; if it is urgent, the user can write here or the admin can follow up."
	case "admin-passed":
		who := strings.Join(names, " and ")
		if who == "" {
			who = "The admin"
		}
		return who + " did not answer or call anyone; call a member with @Name."
	case "failed":
		return strings.Join(names, " and ") + " stopped: its model call failed (" + str(line["detail"]) + "). What it was doing here is not finished; the user can switch its model in its settings or ask it to go on."
	case "helper-failed":
		return strings.Join(names, " and ") + "'s background helper did not finish: " + str(line["detail"]) + ". The work it was doing here is not finished; ask it to go on if it still matters."
	}
	return str(line["text"])
}

// lineText is what members read of a line (groups.js lineText).
func lineText(line Line) string {
	who := speakerOf(line)
	switch str(line["kind"]) {
	case "lookup":
		if text := str(line["text"]); text != "" {
			return "[" + who + ` looked up its own chat for "` + text + `"]`
		}
		return "[" + who + " looked up its own chat]"
	case "resumed":
		return "[" + who + "'s work here was cut off when DeepSeek Harness restarted; it is picking it back up and posts when done]"
	case "cut":
		return "[" + who + "'s work here was cut off by a restart again, so it stopped; ask it to go on if it still matters]"
	case "stopped":
		return "[The user stopped " + who + "'s work here]"
	case "done":
		return "[" + who + " finished the work it was asked for]"
	case "notice":
		return "[" + noticeLine(line) + "]"
	}
	return who + ": " + str(line["text"])
}

func transcript(lines []Line) string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, lineText(line))
	}
	return strings.Join(out, "\n")
}

// unseen is what a member has not read of the group yet (groups.js unseenLines).
func (r *Rounds) unseen(roomID, botID string) []Line {
	log := r.cfg.Store.Log(roomID)
	since, ok := r.cfg.Store.Seen(roomID, botID)
	if !ok {
		return log[max(0, len(log)-roomFirstLook):]
	}
	var out []Line
	for _, line := range log {
		if seq, _ := integer(line["seq"]); seq > since && str(line["botId"]) != botID {
			out = append(out, line)
		}
	}
	return out[max(0, len(out)-roomDeltaMax):]
}

func slotLabel(s, self *slot) string {
	switch s.status {
	case "speaking":
		if s == self {
			return s.name + " (you, now)"
		}
		return s.name + " (answering now)"
	case "posted":
		return s.name + " (posted)"
	case "passed":
		return s.name + " (passed)"
	case "missed":
		return s.name + " (no answer)"
	case "working":
		return s.name + " (working on it; posts when done)"
	case "waiting-approval":
		return s.name + " (waiting for the user's approval; posts when done)"
	case "failed":
		return s.name + " (could not answer: error)"
	case "left":
		return s.name + " (left the group)"
	}
	return s.name
}

func adminNote(room RoundRoom) string {
	parts := []string{"You are this group's admin."}
	if room.Mode == "admin" {
		parts = append(parts, "Plain messages come to you first: answer them, or call the members who should answer with @Name.")
	}
	parts = append(parts, `"@all" calls every member. When the user asks, change the group with update_group.`)
	return strings.Join(parts, " ")
}

// roomPrompt is what a member's call says (groups.js roomPrompt). Called with r.mu held.
func (r *Rounds) roomPrompt(room RoundRoom, member RoundMember, rd *round, s *slot) (string, []json.RawMessage, []json.RawMessage) {
	var peers []string
	for _, m := range r.members(room) {
		if m.ID == member.ID {
			continue
		}
		name := m.Name
		if isAdmin(room, m.ID) {
			name += " (admin)"
		}
		peers = append(peers, name)
	}
	leads := isAdmin(room, member.ID)
	members := "Members: the user"
	if len(peers) > 0 {
		members += ", " + strings.Join(peers, ", ")
	}
	members += " and you"
	if leads {
		members += " (admin)"
	}
	members += ". " + roomCalls
	notice := ""
	if room.Notice != "" {
		notice = "Group notice (shared instructions for every member):\n" + room.Notice
	}
	admin := ""
	if leads {
		admin = adminNote(room)
	}
	if rd.kickoff {
		language := "the user's language if known; otherwise Chinese"
		if r.cfg.Language != nil && r.cfg.Language() != "" {
			language = r.cfg.Language()
		}
		kickoff := "The user just created this group and has not written yet. Greet the user in one short message and ask what they want this group to work on. Do not call members with @ yet, and do not reply [PASS]. No name prefix. Write in " + language + "."
		return joinNonEmpty([]string{members, notice, admin, kickoff}), nil, nil
	}
	lines := r.unseen(room.ID, member.ID)
	var earlier, current []Line
	for _, line := range lines {
		if seq, _ := integer(line["seq"]); seq < rd.startSeq {
			earlier = append(earlier, line)
		} else {
			current = append(current, line)
		}
	}
	earlier = earlier[max(0, len(earlier)-roomEarlierMax):]
	seen, _ := r.cfg.Store.Seen(room.ID, member.ID)
	spoke := seen >= rd.startSeq
	parts := []string{members, notice, admin, roomGoalPrompt(room, member)}
	if len(earlier) > 0 {
		parts = append(parts, "Earlier in the group, before this round (context only):\n"+transcript(earlier))
	}
	switch {
	case len(current) > 0 && spoke:
		parts = append(parts, "This round so far, since your last message (oldest first):\n"+transcript(current))
	case len(current) > 0:
		parts = append(parts, "This round so far, starting with the new message (oldest first):\n"+transcript(current))
	default:
		parts = append(parts, "Nothing new in this round since your last message.")
	}
	parts = append(parts, placeLines(rd, s)...)
	parts = append(parts, roomReplyText)
	var images, files []json.RawMessage
	for _, line := range append(earlier, current...) {
		images = append(images, rawList(line["images"])...)
		files = append(files, rawList(line["files"])...)
	}
	return joinNonEmpty(parts), images, files
}

func rawList(value any) []json.RawMessage {
	var out []json.RawMessage
	switch list := value.(type) {
	case []json.RawMessage:
		return list
	case []any:
		for _, item := range list {
			if raw, err := json.Marshal(item); err == nil {
				out = append(out, raw)
			}
		}
	}
	return out
}

func joinNonEmpty(parts []string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// placeLines: where a call stands in its round (groups.js placeLines).
func placeLines(rd *round, s *slot) []string {
	var lines []string
	if s.ordered {
		var order []*slot
		for _, o := range rd.slots {
			if o.ordered {
				order = append(order, o)
			}
		}
		index := slices.Index(order, s)
		labels := make([]string, 0, len(order))
		for _, o := range order {
			labels = append(labels, slotLabel(o, s))
		}
		after := len(order) - index - 1
		line := "You are number " + strconv.Itoa(index+1) + " of " + strconv.Itoa(len(order)) + ". "
		if index == 0 {
			line += "Nobody spoke before you"
		} else {
			line += strconv.Itoa(index) + " went before you"
		}
		if after == 0 {
			line += ", and you are the last."
		} else {
			line += "; " + strconv.Itoa(after) + " after you will see your message."
		}
		lines = append(lines, "Members answer this message one at a time: "+strings.Join(labels, " → ")+".", line)
	} else {
		var together []string
		for _, o := range rd.slots {
			if o != s && o.batch == s.batch && o.id != s.id {
				together = append(together, o.name)
			}
		}
		if len(together) > 0 {
			lines = append(lines, "Called together with you: "+strings.Join(together, ", ")+". You answer at the same time and do not see each other's replies until they post.")
		}
	}
	var others []string
	seen := map[string]int{}
	var order []*slot
	for _, o := range rd.slots {
		if o.id == s.id || (s.ordered && o.ordered) {
			continue
		}
		if at, ok := seen[o.id]; ok {
			order[at] = o
			continue
		}
		seen[o.id] = len(order)
		order = append(order, o)
	}
	for _, o := range order {
		others = append(others, slotLabel(o, s))
	}
	if len(others) > 0 {
		lines = append(lines, "Also in this round: "+strings.Join(others, ", ")+".")
	}
	return lines
}

// TurnWorks is the engine's record of each session's running or last turn, read
// without its lock (turns.Engine.TurnWork).
type TurnWorks interface {
	TurnWork(sessionID string) (turns.TurnWork, bool)
}

// workOf is the turn a member's group line comes from: its process opens from the
// line (core/turns.js turnWork).
func (r *Rounds) workOf(sessionID string) map[string]any {
	source, ok := r.cfg.Engine.(TurnWorks)
	if !ok || sessionID == "" {
		return nil
	}
	work, ok := source.TurnWork(sessionID)
	if !ok {
		return nil
	}
	out := map[string]any{"sessionId": work.SessionID, "turn": work.Turn}
	if work.Tools > 0 {
		out["tools"] = work.Tools
	}
	return out
}

func withWork(line Line, work map[string]any) Line {
	if work != nil {
		line["work"] = work
	}
	return line
}

func (r *Rounds) hasWorkspaceReview(work map[string]any) bool {
	return work != nil && r.cfg.WorkspaceReview != nil && r.cfg.WorkspaceReview(work) != nil
}

func headOf(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n])
}

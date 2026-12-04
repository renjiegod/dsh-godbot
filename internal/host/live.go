package host

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

// The feed's batching (core/feed.js): status changes come in bursts, and a
// streaming reply changes the chat timeline many times a second.
const (
	liveDelay = 150 * time.Millisecond
	chatDelay = 300 * time.Millisecond
	roomDelay = 150 * time.Millisecond
)

// feedState batches live and chat-timeline events and remembers the replies
// being streamed.
type feedState struct {
	mu      sync.Mutex
	live    *time.Timer
	chats   map[string]*time.Timer
	rooms   map[string]*time.Timer
	writing map[string][2]string // attempt id → {botId, sessionId}
	stopped bool
	// attempts are the model requests (or CLI turns) under way, by session: what
	// they said so far, which a chat read shows before the step is saved.
	attempts map[string]*liveAttempt
	replies  map[string]*replyWait
}

// liveAttempt is an attempt's text and reasoning blocks so far.
type liveAttempt struct {
	id         string
	turn, step int64
	at         int64
	order      []int
	kinds      map[int]string
	texts      map[int]*strings.Builder
}

func (f *feedState) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	if f.live != nil {
		f.live.Stop()
	}
	for _, timer := range f.chats {
		timer.Stop()
	}
	for _, timer := range f.rooms {
		timer.Stop()
	}
	for _, reply := range f.replies {
		if reply.timer != nil {
			reply.timer.Stop()
		}
	}
}

func (r *Runtime) publish(event string, value any) {
	if r.cfg.Publish != nil {
		_ = r.cfg.Publish(event, value)
	}
}

// liveChanged announces that work changed without a new revision: clients ask
// for state again.
func (r *Runtime) liveChanged() {
	f := &r.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped || f.live != nil {
		return
	}
	f.live = time.AfterFunc(liveDelay, func() {
		f.mu.Lock()
		f.live = nil
		stopped := f.stopped
		f.mu.Unlock()
		if !stopped {
			r.publish("live", map[string]any{})
		}
	})
}

// chatChanged announces a change in a Bot's own chat timeline.
func (r *Runtime) chatChanged(sessionID string, turn int64) {
	hidden := false
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		hidden = owner.Kind != turns.PrivateChat
		for _, value := range listOf(obj(st.fields["exchangeTurns"])[sessionID]) {
			if n, ok := integer(value); ok && n == turn {
				hidden = true
			}
		}
	})
	if hidden {
		return
	}
	f := &r.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped || f.chats[sessionID] != nil {
		return
	}
	if f.chats == nil {
		f.chats = map[string]*time.Timer{}
	}
	f.chats[sessionID] = time.AfterFunc(chatDelay, func() {
		f.mu.Lock()
		delete(f.chats, sessionID)
		stopped := f.stopped
		f.mu.Unlock()
		if !stopped {
			r.publish("chat-timeline", map[string]any{"sessionId": sessionID})
		}
	})
}

// roomChanged coalesces group activity for 150 ms per room, as the legacy
// mobile feed does. Its signal carries only the group identity.
func (r *Runtime) roomChanged(roomID string) {
	if r.cfg.Publish == nil || roomID == "" {
		return
	}
	f := &r.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped || f.rooms[roomID] != nil {
		return
	}
	if f.rooms == nil {
		f.rooms = map[string]*time.Timer{}
	}
	f.rooms[roomID] = time.AfterFunc(roomDelay, func() {
		f.mu.Lock()
		delete(f.rooms, roomID)
		stopped := f.stopped
		f.mu.Unlock()
		if !stopped {
			r.publish("room", object{"roomId": roomID})
		}
	})
}

// sessionFeed follows the frozen message and room scopes. A member's private
// execution in a group must never be sent on the direct-chat feed. Its public
// group lines are invalidated separately by roomStore.Say.
func (r *Runtime) sessionFeed(sessionID string, event session.Event) {
	if r.cfg.Publish == nil {
		return
	}
	switch event.Type {
	case session.TypeUserMessage, session.TypeAssistantMessage, session.TypeToolCall, session.TypeToolResult:
	default:
		return
	}
	var assistant struct {
		Turn *int64 `json:"turn"`
	}
	if event.Type == session.TypeAssistantMessage && (decode(event.Data, &assistant) != nil || assistant.Turn == nil) {
		return
	}
	var owner turns.Owner
	var hidden bool
	var roomID string
	r.read(func(st *teamState) {
		owner = st.idx.owners[sessionID]
		if owner.Kind == turns.GroupRoom {
			roomID = owner.RoomID
		} else if st.room(sessionID) != nil {
			// JS roomOf accepts the stable room ID as well as the current part.
			roomID = sessionID
		}
		if owner.Kind == turns.PrivateChat && assistant.Turn != nil {
			for _, value := range listOf(obj(st.fields["exchangeTurns"])[sessionID]) {
				if n, ok := integer(value); ok && n == *assistant.Turn {
					hidden = true
					break
				}
			}
		}
	})
	if roomID != "" && event.Type != session.TypeAssistantMessage {
		r.roomChanged(roomID)
	}
	if owner.Kind != turns.PrivateChat || owner.BotID == "" ||
		(event.Type != session.TypeUserMessage && event.Type != session.TypeAssistantMessage) {
		return
	}
	for _, item := range team.MessageFeedItems(event, hidden) {
		r.publish("message", object{"botId": owner.BotID, "sessionId": sessionID, "item": item})
	}
}

// onNotice takes the engine's Agent notifications (turns.Config.Notify). It runs
// under the engine's lock and must not call the engine.
func (r *Runtime) onNotice(n turns.Notice) {
	r.loop.Notify(n)
	if n.Kind == "status" {
		r.liveChanged()
	}
}

var turnField = regexp.MustCompile(`"turn":(\d+)`)

func eventTurn(e session.Event) int64 {
	if m := turnField.FindSubmatch(e.Data); m != nil {
		var n int64
		for _, c := range m[1] {
			n = n*10 + int64(c-'0')
		}
		return n
	}
	return 0
}

// onEvent sees every session event after the engine's pipeline (stage 7): what
// a session's running tool is, and the chat timeline the feed announces. It runs
// under the engine's lock and must not call the engine.
func (r *Runtime) onEvent(sessionID string, e session.Event) {
	if r.board != nil {
		r.board.observe(sessionID, e)
	}
	if e.Type == session.TypeTurnEnd && r.telegramIM != nil {
		r.telegramIM.signalReplies()
	}
	if r.set != nil {
		// A user steer wakes the session's foreground shell (core/steer.js).
		r.set.Observe(sessionID, e)
	}
	if r.history != nil {
		r.history.observe(sessionID, e)
	}
	if r.connectors != nil {
		r.connectors.event(sessionID, e)
	}
	if e.Type == session.TypeToolResult {
		r.changes.onToolResult(sessionID, eventTurn(e))
	}
	if e.Type == session.TypeUserMessage {
		// A first message makes a fresh part talked (newSessions, emptyParts).
		r.conversations.Add(1)
	}
	if r.goals != nil {
		r.goals.observe(sessionID, e)
	}
	if r.budgets != nil {
		r.budgets.observe(sessionID, e)
	}
	switch e.Type {
	case "llm/retry":
		r.replyRetrying(sessionID, eventTurn(e))
	case session.TypeStepEnd:
		r.clearReplyWait(sessionID, eventTurn(e))
	case session.TypeAssistantMessage:
		r.replyNotice(sessionID, e)
	case session.TypeToolCall:
		var data struct {
			Name string `json:"name"`
		}
		_ = decode(e.Data, &data)
		r.mu.Lock()
		r.running[sessionID] = data.Name
		r.mu.Unlock()
		r.liveChanged()
	case session.TypeToolResult, session.TypeTurnEnd:
		r.mu.Lock()
		delete(r.running, sessionID)
		r.mu.Unlock()
		if e.Type == session.TypeTurnEnd {
			r.closeInterruptedAgentRoute(sessionID, eventTurn(e))
			r.clearReplyWait(sessionID, eventTurn(e))
			if row := r.changes.take(sessionID, eventTurn(e)); row.base != nil {
				go row.base.Close()
			}
			// A Bot conversation's turn closed: what its details panel's run stats wait for.
			r.publish("turn-end", map[string]any{"sessionId": sessionID, "turn": eventTurn(e)})
		}
	case session.TypeInboxSpliced:
		// The queue a client shows changed (a message queued, steered or taken):
		// it reads the session's state again.
		r.liveChanged()
	}
	r.sessionFeed(sessionID, e)
	switch e.Type {
	case session.TypeUserMessage, session.TypeAssistantMessage, session.TypeAssistantAttempt, session.TypeTurnEnd,
		session.TypeToolCall, session.TypeToolResult, session.TypePrivateAssistantReply:
		r.chatChanged(sessionID, eventTurn(e))
	}
}

func (r *Runtime) replyNotice(sessionID string, e session.Event) {
	if r.teamService == nil {
		return
	}
	var data struct {
		Turn    int64        `json:"turn"`
		Message messageEvent `json:"message"`
	}
	if decode(e.Data, &data) != nil {
		return
	}
	var parts []string
	for _, block := range data.Message.Content {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" || text == turns.HandoffAck {
		return
	}
	var botID string
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		if owner.Kind != turns.PrivateChat {
			return
		}
		for _, value := range listOf(obj(st.fields["exchangeTurns"])[sessionID]) {
			if n, ok := integer(value); ok && n == data.Turn {
				return
			}
		}
		botID = owner.BotID
	})
	r.botNotice(botID, object{"kind": "message", "sessionId": sessionID, "text": text})
}

func (r *Runtime) botNotice(botID string, entry object) {
	if r.teamService == nil || botID == "" {
		return
	}
	bot, ok := (teamView{r}).Bot(botID)
	if !ok {
		return
	}
	entry["botId"], entry["name"] = botID, bot.Name
	r.teamService.Notify(entry)
}

// onFrame takes the model's live frames (dsh agent/assistant-stream): the reply
// a Bot is writing in its own chat streams as start, text and end.
func (r *Runtime) onFrame(frame agent.Frame) {
	f := &r.feed
	r.trackReplyWait(frame)
	if frame.Type == "retry" {
		return
	}
	r.trackAttempt(frame)
	if frame.Type != "chunk" || frame.Chunk == nil || (frame.Chunk.Type != llm.ChunkTextDelta && frame.Chunk.Type != llm.ChunkReasoningDelta) {
		r.chatChanged(frame.SessionID, frame.Turn)
	}
	switch frame.Type {
	case "start":
		var botID string
		hidden := false
		r.read(func(st *teamState) {
			owner := st.idx.owners[frame.SessionID]
			if owner.Kind == turns.PrivateChat {
				botID = owner.BotID
			}
			for _, value := range listOf(obj(st.fields["exchangeTurns"])[frame.SessionID]) {
				if n, ok := integer(value); ok && n == frame.Turn {
					hidden = true
				}
			}
		})
		if botID == "" || hidden {
			return
		}
		f.mu.Lock()
		if f.writing == nil {
			f.writing = map[string][2]string{}
		}
		f.writing[frame.AttemptID] = [2]string{botID, frame.SessionID}
		f.mu.Unlock()
		r.publish("stream", map[string]any{"botId": botID, "sessionId": frame.SessionID, "attemptId": frame.AttemptID, "phase": "start"})
	case "chunk":
		f.mu.Lock()
		target, ok := f.writing[frame.AttemptID]
		f.mu.Unlock()
		if ok && frame.Chunk != nil && frame.Chunk.Type == llm.ChunkTextDelta {
			r.publish("stream", map[string]any{"botId": target[0], "sessionId": target[1], "attemptId": frame.AttemptID, "text": frame.Chunk.Text})
		}
	case "end":
		f.mu.Lock()
		target, ok := f.writing[frame.AttemptID]
		delete(f.writing, frame.AttemptID)
		f.mu.Unlock()
		if ok {
			r.publish("stream", map[string]any{"botId": target[0], "sessionId": target[1], "attemptId": frame.AttemptID, "phase": "end"})
		}
	}
}

// trackAttempt keeps what an attempt under way said (the DSH follow snapshot's
// assistant stream, mobile-tool-timeline.js withLiveAttempt).
func (r *Runtime) trackAttempt(frame agent.Frame) {
	f := &r.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	switch frame.Type {
	case "start":
		if f.attempts == nil {
			f.attempts = map[string]*liveAttempt{}
		}
		f.attempts[frame.SessionID] = &liveAttempt{id: frame.AttemptID, turn: frame.Turn, step: frame.Step, at: time.Now().UnixMilli(),
			kinds: map[int]string{}, texts: map[int]*strings.Builder{}}
	case "chunk":
		a := f.attempts[frame.SessionID]
		c := frame.Chunk
		if a == nil || a.id != frame.AttemptID || c == nil {
			return
		}
		switch c.Type {
		case llm.ChunkBlockStart:
			if c.BlockType == llm.BlockText || c.BlockType == llm.BlockReasoning {
				if _, seen := a.kinds[c.Index]; !seen {
					a.order = append(a.order, c.Index)
				}
				a.kinds[c.Index] = string(c.BlockType)
				a.texts[c.Index] = &strings.Builder{}
			}
		case llm.ChunkTextDelta, llm.ChunkReasoningDelta:
			if b := a.texts[c.Index]; b != nil {
				b.WriteString(c.Text)
			}
		}
	case "end":
		if a := f.attempts[frame.SessionID]; a != nil && a.id == frame.AttemptID {
			delete(f.attempts, frame.SessionID)
		}
	}
}

// LiveAttempt is what a session's attempt under way said so far (team.LiveAttempts).
func (r *Runtime) LiveAttempt(sessionID string) (team.LiveAttempt, bool) {
	f := &r.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.attempts[sessionID]
	if a == nil {
		return team.LiveAttempt{}, false
	}
	var content []map[string]any
	for _, index := range a.order {
		if text := a.texts[index].String(); text != "" {
			content = append(content, map[string]any{"type": a.kinds[index], "text": text})
		}
	}
	if len(content) == 0 {
		return team.LiveAttempt{}, false
	}
	return team.LiveAttempt{Turn: a.turn, Step: a.step, Time: a.at, Content: content}, true
}

var (
	sendingTools   = regexp.MustCompile(`^(message_bot|stop_bot|create_bot|update_bot|create_group|update_group|delete_group|post_to_group)$`)
	searchingTools = regexp.MustCompile(`(?i)search|fetch|browse|browser|read|grep|glob|list`)
)

// activityOf is core/turns.js activityOf: what a Bot's mascot shows for a tool.
func activityOf(tool string) string {
	switch {
	case sendingTools.MatchString(tool):
		return "sending"
	case tool == "group_relay":
		return "orbit"
	case searchingTools.MatchString(tool):
		return "searching"
	}
	return "working"
}

// Live is what the team state answers about work in progress: the live fields
// core/channel.js live() sends with every state answer, from the engine and the
// approval cards. Fields it leaves out keep the read path's values.
func (r *Runtime) Live() map[string]any {
	type part struct{ botID, sessionID, roomID string }
	var working []part
	exchange := map[string]map[int64]bool{}
	r.read(func(st *teamState) {
		for sessionID, list := range obj(st.fields["exchangeTurns"]) {
			for _, value := range listOf(list) {
				if n, ok := integer(value); ok {
					if exchange[sessionID] == nil {
						exchange[sessionID] = map[int64]bool{}
					}
					exchange[sessionID][n] = true
				}
			}
		}
		seen := map[string]bool{}
		for _, bot := range st.all("bots") {
			botID := str(bot["id"])
			ids := []string{currentPart(bot)}
			for _, open := range objects(bot["openParts"]) {
				ids = append(ids, str(open["sessionId"]))
			}
			for _, id := range ids {
				if id != "" && !seen[id] {
					seen[id] = true
					working = append(working, part{botID: botID, sessionID: id})
				}
			}
		}
		for _, room := range st.all("rooms") {
			roomID := str(room["id"])
			sessions := obj(room["sessions"])
			for _, botID := range strs(room["members"]) {
				id := str(sessions[botID])
				owner := st.idx.owners[id]
				if owner.Kind == turns.GroupMember && !seen[id] {
					seen[id] = true
					working = append(working, part{botID: botID, sessionID: id, roomID: roomID})
				}
			}
		}
	})
	r.mu.Lock()
	tools := make(map[string]string, len(r.running))
	for id, name := range r.running {
		tools[id] = name
	}
	r.mu.Unlock()
	waiting := r.approvalsBySession()
	partsRunning := map[string]any{}
	activity := map[string]any{}
	bots := map[string]any{}
	rooms := map[string][]object{}
	turnsView := map[string]any{}
	steered := map[string]any{}
	delegated := map[string]any{}
	background := map[string]any{}
	replyWaits := map[string]string{}
	for _, p := range working {
		if d, ok := r.engine.Delegated(p.sessionID); ok && exchange[p.sessionID][d.Turn] {
			delegated[p.sessionID] = delegatedView(d)
		}
		view, running := r.engine.Turn(p.sessionID)
		workingInBackground := r.engine.BackgroundWork(p.sessionID)
		if running || workingInBackground {
			partsRunning[p.sessionID] = true
		}
		if workingInBackground {
			if tasks := r.engine.BackgroundTasks(p.sessionID); len(tasks) > 0 {
				background[p.sessionID] = tasks
			}
		}
		if waiting[p.sessionID] {
			activity[p.botID] = "alert"
		}
		if !running {
			continue
		}
		if !waiting[p.sessionID] && !exchange[p.sessionID][view.Turn] {
			if status := r.replyWaitStatus(p.sessionID, view.Turn); status != "" {
				replyWaits[p.sessionID] = status
			}
		}
		if view.Since != 0 {
			turnsView[p.sessionID] = view.Since
		}
		if view.SteeredAt != 0 {
			steered[p.sessionID] = view.SteeredAt
		}
		tool := tools[p.sessionID]
		if tool == "" {
			tool = view.Tool
		}
		if _, set := activity[p.botID]; !set {
			switch {
			case tool == "ask_user" || tool == "show_view":
			case tool != "":
				activity[p.botID] = activityOf(tool)
			default:
				activity[p.botID] = "thinking"
			}
		}
		doing := object{"since": view.Since}
		if view.ToolCount > 0 {
			doing["count"] = view.ToolCount
		}
		if tool != "" {
			doing["tool"] = tool
		}
		if p.roomID != "" {
			member := object{"botId": p.botID, "sessionId": p.sessionID, "since": view.Since}
			if view.Turn != 0 {
				member["turn"] = view.Turn
			}
			if count, ok := doing["count"]; ok {
				member["count"] = count
			}
			if tool != "" {
				member["tool"] = tool
			}
			rooms[p.roomID] = append(rooms[p.roomID], member)
			doing["roomId"] = p.roomID
		}
		if _, set := bots[p.botID]; !set {
			bots[p.botID] = doing
		}
	}
	state := map[string]any{
		"partsRunning":       partsRunning,
		"nativeTerminals":    r.terminals.activeChats(),
		"activity":           activity,
		"readOnly":           nil,
		"connectors":         r.connectors.view(),
		"memoryNews":         r.memory.newsView(),
		"capabilityStatuses": r.capabilityStatuses(),
		"botGoalWaits":       r.goals.waitsView(),
		"botGoals":           r.goals.viewsBySession(),
		"work": map[string]any{"approvals": r.approvalsView(), "background": background, "bots": bots, "delegated": delegated,
			"replyWaits": replyWaits, "rooms": rooms, "steered": steered, "turns": turnsView, "waiting": map[string]any{}},
	}
	if status := r.telegramIM.view(); len(status) > 0 {
		state["imStatus"] = status
	}
	if holds := r.browsers.legacyHolds(); len(holds) > 0 {
		state["browserHolds"] = holds
	}
	if desktop := r.desktopLive(); desktop != nil {
		state["computerLive"] = desktop
	}
	return state
}

// delegatedView is one entry of work.delegated (core/turns.js delegatedWorkView).
func delegatedView(d turns.DelegatedTurn) map[string]any {
	view := map[string]any{"turn": d.Turn, "since": d.Since, "count": d.Count, "lastActivityAt": d.LastActivityAt}
	if d.FromID != "" {
		view["fromId"] = d.FromID
	}
	if d.CanInspect {
		view["canInspect"] = true
	}
	if d.Tool != "" {
		view["tool"] = d.Tool
	}
	if d.Progress != nil {
		view["progress"] = map[string]any{"at": d.Progress.At, "text": d.Progress.Text, "blocked": d.Progress.Blocked}
	}
	return view
}

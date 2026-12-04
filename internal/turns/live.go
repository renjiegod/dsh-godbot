package turns

// Turn tracking and end-of-turn routing (turns.md §5–§7; core/turns.js session/event).

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// RecoveredTurn is the turn number of a running turn the engine adopted without
// seeing it start (RECOVERED_TURN); the views do not show it.
const RecoveredTurn = -1

const programTool = "run_code"

// Retry texts (core/turns.js).
const (
	retryText        = "Your last reply wrote a tool call as plain text (<tool_call>…), so it did not run and nothing happened. Call the tool through the tool interface now, then reply as you meant to."
	retryPromiseText = "Your last reply said you would start working, but you ended the turn without calling any tool, so nothing ran. Call the tools you need and do the work now. If your last reply already was your whole answer, reply [PASS]; it stays posted."
	cutOffNote       = "[cut off at the model's output limit; the answer is not complete]"
	cutOffEmptyNote  = "[cut off at the model's output limit before it wrote anything]"
	wroteCallOnly    = "Tried to run a tool but wrote the call as text, so it did not run."
)

// blockingCodes are failures only the user can fix (BLOCKING_CODES).
var blockingCodes = []string{"MISSING_CREDENTIAL", "INVALID_CREDENTIAL", "AUTH", "QUOTA", "ACCOUNT_QUOTA",
	"ACCOUNT_SIGN_IN_REQUIRED", "ACCOUNT_SIGNED_OUT", "ACCOUNT_TOKEN_INVALID", "LOCAL_AGENT_MISSING",
	"LOCAL_AGENT_SIGNIN", "LOCAL_AGENT_QUOTA", "LOCAL_AGENT_EXIT"}

type call struct{ id, name, args string }

type route struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	MaxTokens int    `json:"maxTokens"`
}

// liveEntry is a session's turn record (core/turns.js live), process-local.
type liveEntry struct {
	hasTurn   bool
	turn      int64
	since     int64
	texts     []string
	shown     int
	info      *Source
	toolCount int
	calls     []call
	// native are the tools a local agent CLI runs by itself and still runs, in the
	// order they started; nativeSeen every one this turn counted.
	native     []call
	nativeSeen map[string]bool
	// lastToolAt is when a tool of the turn last started or changed status.
	lastToolAt int64

	suppressedSubagent bool
	switched           bool
	answers            bool
	opened             bool
	carried            bool
	joined             []Joined
	later              []Joined
	steeredAt          int64

	pending     *Source
	pendingText string
	carry       *carry
	cut         *int

	lastText   string
	lastCalled bool
	usage      *llm.Usage
	route      route
	lastWork   *int64
}

// carry is what a turn a user steer cut hands the turn that claims the steer.
type carry struct {
	info      *Source
	joined    []Joined
	later     []Joined
	texts     []string
	shown     int
	answers   bool
	toolCount int
}

func (e *Engine) liveOf(id string) *liveEntry {
	entry := e.live[id]
	if entry == nil {
		entry = &liveEntry{}
		e.live[id] = entry
	}
	return entry
}

// speaksInGroup: a group session's turns speak in their group, except a reply to
// a Bot's private request.
func speaksInGroup(owner Owner, info *Source) bool {
	return owner.Kind == GroupMember && !(info != nil && info.expectsReply())
}

func (e *Engine) markExchangeTurn(id string, turn int64) {
	if e.cfg.Team != nil {
		e.cfg.Team.MarkExchangeTurn(id, turn)
	}
}

func (e *Engine) unmarkExchangeTurn(id string, turn int64) {
	if e.cfg.Team != nil {
		e.cfg.Team.UnmarkExchangeTurn(id, turn)
	}
}

// claimTrigger makes info the message the turn answers. A private turn that
// answers another Bot, a group call or a bare handoff package is hidden.
func (e *Engine) claimTrigger(id string, owner Owner, entry *liveEntry, info Source) {
	entry.info = &info
	if len(info.Joined) > 0 {
		entry.joined = slices.Clone(info.Joined)
	}
	if owner.Kind == GroupMember {
		return
	}
	if (info.expectsReply() && !info.answersUser()) || info.Role == "room" || (info.Role == "handoff" && !info.Resume) {
		e.markExchangeTurn(id, entry.turn)
	}
}

// turnsStage is stage 2 of the pipeline: turn tracking (§5) and routing (§6).
func (e *Engine) turnsStage(id string, owner Owner, event session.Event) {
	entry := e.live[id]
	switchedEnd := event.Type == session.TypeTurnEnd && entry != nil && entry.switched && owner.Kind == PastPart
	if !owner.botSession() && owner.Kind != GroupRoom && !switchedEnd {
		delete(e.live, id)
		return
	}
	entry = e.liveOf(id)
	rooms, _ := e.hooks.(RoomHooks)
	if rooms != nil && owner.Kind == GroupMember {
		rooms.TouchRoomTurn(id)
	}
	var data map[string]json.RawMessage
	_ = json.Unmarshal(event.Data, &data)
	str := func(key string) string {
		var s string
		_ = json.Unmarshal(data[key], &s)
		return s
	}
	switch event.Type {
	case "subagent/catalog":
		e.noteSubagentStart(id, str("childId"), strings.TrimSpace(str("label")), event.Time)
	case session.TypeToolCall:
		name := str("name")
		entry.calls = append(entry.calls, call{id: str("callId"), name: name, args: str("arguments")})
		entry.lastToolAt = e.now()
		if name != programTool {
			entry.toolCount++
			if rooms != nil && owner.Kind == GroupMember {
				rooms.WorkRoomTurn(id, name)
			}
		}
	case "tool/ptc-dispatch-start":
		entry.calls = append(entry.calls, call{id: str("subCallId"), name: str("name")})
		entry.toolCount++
		if rooms != nil && owner.Kind == GroupMember {
			rooms.WorkRoomTurn(id, str("name"))
		}
	case "tool/ptc-dispatch":
		entry.endCall(str("subCallId"))
	case session.TypeToolResult:
		var result struct {
			Message struct {
				ToolCallID string `json:"toolCallId"`
			} `json:"message"`
			CallID string `json:"callId"`
		}
		_ = json.Unmarshal(event.Data, &result)
		if result.Message.ToolCallID != "" {
			entry.endCall(result.Message.ToolCallID)
		} else {
			entry.endCall(result.CallID)
		}
		entry.lastToolAt = e.now()
	case session.TypeRequestHeader:
		var header struct {
			Header struct {
				Config route `json:"config"`
			} `json:"header"`
		}
		if json.Unmarshal(event.Data, &header) == nil {
			entry.route = header.Header.Config
		}
	case session.TypeTurnStart:
		e.turnStarted(id, owner, entry, event)
	case session.TypeUserMessage:
		e.userMessage(id, owner, entry, event)
	case session.TypeInboxSpliced:
		var splice spliceData
		_ = json.Unmarshal(event.Data, &splice)
		if e.subs.stoppedParents[id] {
			for _, inserted := range splice.Inserted {
				s := sourceOf(inserted)
				if s.Kind == KindSubagentSettled || e.subs.stopped[s.SenderSessionID] {
					messageID := inserted.ID
					e.later(func() {
						if a := e.agents[id]; a != nil {
							e.removeLocked(a, messageID)
						}
					})
				}
			}
		}
		if normalTarget(string(splice.Target)) == NextStep && entry.hasTurn &&
			slices.ContainsFunc(splice.Inserted, func(m Message) bool { return sourceOf(m).Kind == KindUser }) {
			entry.steeredAt = event.Time
		}
	case session.TypeAssistantMessage:
		var message struct {
			Message struct {
				Content []llm.Block `json:"content"`
			} `json:"message"`
			Usage *llm.Usage `json:"usage"`
		}
		_ = json.Unmarshal(event.Data, &message)
		text := textOf(message.Message.Content)
		called := slices.ContainsFunc(message.Message.Content, func(b llm.Block) bool { return b.Type == llm.BlockToolCall })
		if message.Usage != nil {
			entry.usage = message.Usage
		}
		if text != "" && text != HandoffAck {
			entry.texts = append(entry.texts, text)
			if entry.hasTurn {
				upTo := len(entry.texts) - 1
				if called {
					upTo = len(entry.texts)
				}
				e.showSteps(id, owner, entry, upTo)
			}
		}
		entry.lastText, entry.lastCalled = text, called
	case session.TypeTurnEnd:
		e.turnEnded(id, owner, entry, event)
	}
}

// TurnWork is the turn a group line comes from (core/turns.js turnWork): the
// running turn of a session, else the one it ended last, with how many tools it
// ran. A group's rows carry it, so a reply opens the process that produced it.
type TurnWork struct {
	SessionID string `json:"sessionId"`
	Turn      int64  `json:"turn"`
	Tools     int    `json:"tools,omitempty"`
}

// TurnWork reads a session's turn work without the engine's lock, so the hooks
// the engine calls with its lock held may ask; false for a session with none or
// a turn adopted after a restart, whose number is not known.
func (e *Engine) TurnWork(sessionID string) (TurnWork, bool) {
	value, ok := e.turnWorks.Load(sessionID)
	if !ok {
		return TurnWork{}, false
	}
	return value.(TurnWork), true
}

func (e *Engine) noteWork(id string, entry *liveEntry) {
	if !entry.hasTurn {
		return
	}
	if entry.turn == RecoveredTurn {
		e.turnWorks.Delete(id)
		return
	}
	e.turnWorks.Store(id, TurnWork{SessionID: id, Turn: entry.turn, Tools: entry.toolCount})
}

// NoteNativeTool counts a tool a local agent CLI runs inside one model request,
// which the log has no tool/call for (core/turns.js noteNativeTool): it counts as
// the running turn's tool, so failover does not replay the request.
func (e *Engine) NoteNativeTool(sessionID, toolID, name string) {
	e.TraceNativeTool(sessionID, NativeTrace{ID: toolID, Name: name, Status: "running"})
}

// NativeTrace is one report of a tool a local agent CLI runs by itself: it
// started (running, pending), changed (an empty status, updated) or ended.
type NativeTrace struct {
	ID, Name, Status, Args string
}

func nativeRunning(status string) bool {
	switch status {
	case "", "running", "pending", "started", "updated":
		return true
	}
	return false
}

// TraceNativeTool keeps a local agent CLI's own tool as the running turn's work
// (core/turns.js noteNativeTool): it shows as what the session does while it runs,
// counts as one of the turn's tools, and keeps a group round from taking the
// member for silent.
func (e *Engine) TraceNativeTool(sessionID string, t NativeTrace) {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.live[sessionID]
	if entry == nil || !entry.hasTurn || t.ID == "" {
		return
	}
	at := slices.IndexFunc(entry.native, func(c call) bool { return c.id == t.ID })
	rooms, _ := e.hooks.(RoomHooks)
	member := rooms != nil && e.owner(sessionID).Kind == GroupMember
	if !nativeRunning(t.Status) {
		switch {
		case at >= 0:
			entry.native = slices.Delete(entry.native, at, at+1)
		case t.Name != "" && !entry.nativeSeen[t.ID]:
			// A tool reported only once it was done (a Codex file change) still counts.
			entry.markNative(t.ID)
			entry.toolCount++
			e.noteWork(sessionID, entry)
		default:
			return
		}
		entry.lastToolAt = e.now()
	} else {
		if at >= 0 {
			if t.Args != "" {
				entry.native[at].args = t.Args
			}
			return
		}
		if t.Name == "" || entry.nativeSeen[t.ID] && t.Status == "updated" {
			return
		}
		entry.native = append(entry.native, call{id: t.ID, name: t.Name, args: t.Args})
		if !entry.nativeSeen[t.ID] {
			entry.markNative(t.ID)
			entry.toolCount++
			e.noteWork(sessionID, entry)
			if member {
				rooms.WorkRoomTurn(sessionID, t.Name)
			}
		}
		entry.lastToolAt = e.now()
	}
	if member {
		rooms.TouchRoomTurn(sessionID)
	}
}

func (entry *liveEntry) markNative(id string) {
	if entry.nativeSeen == nil {
		entry.nativeSeen = map[string]bool{}
	}
	entry.nativeSeen[id] = true
}

// runningTool is what the session does now: its newest Godbot tool call, else the
// newest tool its CLI runs by itself.
func (entry *liveEntry) runningTool() string {
	if n := len(entry.calls); n > 0 {
		return entry.calls[n-1].name
	}
	if n := len(entry.native); n > 0 {
		return entry.native[n-1].name
	}
	return ""
}

func (entry *liveEntry) endCall(id string) {
	if id == "" {
		return
	}
	entry.calls = slices.DeleteFunc(entry.calls, func(c call) bool { return c.id == id })
}

// showSteps posts what a group member says while it works (core/turns.js showSteps).
func (e *Engine) showSteps(id string, owner Owner, entry *liveEntry, upTo int) {
	info := entry.info
	if entry.suppressedSubagent || !speaksInGroup(owner, info) || (info != nil && info.Role == "room" && e.subs.stoppedRoomTurns[info.ExchangeID]) {
		return
	}
	for ; entry.shown < upTo; entry.shown++ {
		if text := stripWrittenCalls(entry.texts[entry.shown]); text != "" {
			source := Source{}
			if info != nil {
				source = *info
			}
			e.hooks.RoomStepText(id, source, text, entry.shown == 0)
		}
	}
}

func (e *Engine) turnStarted(id string, owner Owner, entry *liveEntry, event session.Event) {
	turn, _ := turnNumber(event)
	*entry = liveEntry{
		hasTurn: true, turn: turn, since: event.Time,
		pending: entry.pending, pendingText: entry.pendingText, carry: entry.carry, route: entry.route, lastWork: entry.lastWork,
	}
	var claimed *Source
	claimedText := ""
	if entry.pending != nil {
		claimed, claimedText = entry.pending, entry.pendingText
		e.claimTrigger(id, owner, entry, *claimed)
		entry.pending, entry.pendingText = nil, ""
	}
	if c := entry.carry; c != nil {
		entry.carry = nil
		entry.texts = c.texts
		entry.shown = c.shown
		entry.answers = c.answers
		entry.joined = c.joined
		entry.later = c.later
		entry.toolCount = c.toolCount
		entry.opened, entry.carried = true, true
		if c.info != nil {
			e.claimTrigger(id, owner, entry, *c.info)
		}
		entry.joined = c.joined
		// A request the carry displaced as this turn's trigger keeps its deferred
		// place, like a request that joins a running turn.
		if c.info != nil && claimed != nil && claimed.ExchangeID != c.info.ExchangeID &&
			(claimed.expectsReply() || claimed.Role == "room") && !claimed.answersUser() {
			entry.joined = append(slices.Clone(c.joined), Joined{Info: *claimed, Text: claimedText})
		}
	}
}

func (e *Engine) userMessage(id string, owner Owner, entry *liveEntry, event session.Event) {
	message := userMessageOf(event)
	source := sourceOf(message)
	switch source.Kind {
	case KindSubagentSettled, KindAgentMessage:
		child := source.SenderSessionID
		if source.Kind == KindSubagentSettled && child != "" {
			e.noteSubagentEnd(child)
		}
		if e.subs.stoppedParents[id] || (child != "" && e.subs.stopped[child]) {
			entry.suppressedSubagent = true
			e.later(func() {
				if a := e.agents[id]; a != nil {
					e.cancelLocked(a, Cause{Kind: CauseHook, Reason: ReasonStopped}, false)
				}
			})
			return
		}
		if source.Kind == KindSubagentSettled && child != "" {
			delete(e.subs.endedLabels, child)
		}
	case KindUser, KindBot:
		delete(e.subs.stoppedParents, id)
	}
	if source.relay() && source.Work != "" && source.ReplyTo != "" && len(source.InboxAttempt) == 0 {
		e.takenWork(source.Work, source.ReplyTo)
	}
	opened := entry.opened
	bare := source.bareHandoff()
	switch source.Kind {
	case KindUser, KindQuestionReply, KindSchedule, KindBot:
		if entry.hasTurn && !bare {
			entry.opened = true
		}
	}
	switch source.Kind {
	case KindUser, KindQuestionReply, KindBot:
		if !entry.hasTurn {
			break
		}
		if bare {
			if entry.answers {
				return
			}
			break
		}
		entry.answers = true
		// A user who restarts this turn can see its answer and tool calls; the
		// carried request still owns the original reply destination.
		if source.Kind == KindUser && entry.carried {
			e.unmarkExchangeTurn(id, entry.turn)
		}
		if entry.info != nil && entry.info.bareHandoff() {
			e.unmarkExchangeTurn(id, entry.turn)
			entry.info = nil
		}
	}
	text := withoutHeader(textOf(message.Content))
	switch {
	case owner.Kind == GroupRoom:
		// A group's own session queues posts, calls and goals for its rounds (P4).
	case source.relay():
		switch {
		case !entry.hasTurn:
			s := source
			entry.pending, entry.pendingText = &s, text
		case !opened:
			e.claimTrigger(id, owner, entry, source)
		case source.Work != "" && source.Work != workOf(entry.info) && !source.expectsReply():
			// A result for other work informs this turn and comes back in a turn of
			// its own once this one ends.
			entry.later = append(entry.later, Joined{Info: source, Text: text})
		case (source.expectsReply() || source.Role == "room") && !source.answersUser() &&
			(entry.info == nil || source.ExchangeID != entry.info.ExchangeID) &&
			!slices.ContainsFunc(entry.joined, func(j Joined) bool { return j.Info.ExchangeID == source.ExchangeID }):
			// A request that lands inside a running turn is answered in a turn of its
			// own once the work is done.
			entry.joined = append(entry.joined, Joined{Info: source, Text: text})
		}
	case source.Kind == KindSubagentSettled:
		run := e.subWorkRun(source.SenderSessionID)
		if run == nil {
			break
		}
		e.takenWork(run.parent, run.id)
		info := Source{Kind: KindBot, Role: "reply", Work: run.parent, ReplyTo: run.id, ExchangeID: run.id, SenderSessionID: source.SenderSessionID}
		switch {
		case !entry.hasTurn:
			entry.pending = &info
		case entry.info == nil && !opened:
			entry.opened, entry.answers = true, true
			e.claimTrigger(id, owner, entry, info)
		case workOf(entry.info) != run.parent:
			entry.later = append(entry.later, Joined{Info: info, Text: textOf(message.Content)})
		}
	case source.Kind == KindUser || source.Kind == KindQuestionReply:
		if owner.Kind == PrivateChat {
			e.hooks.UserWrote(owner.BotID)
		}
		e.hooks.CloseCards(id)
	}
}

// A tool call some models write into their text instead of making it.
var (
	toolCallTag    = `[<＜]tool_call[>＞]`
	functionTag    = `[<＜]function=[\w.-]+[>＞]`
	parameterTag   = `[<＜]parameter=[\w.-]+[>＞]`
	closingTag     = `[<＜]/(?:parameter|function|tool_call)[>＞]`
	writtenCall    = regexp.MustCompile(toolCallTag + `\s*[<＜]function=|` + functionTag + `\s*[<＜]parameter=|` + closingTag)
	stripToolCalls = regexp.MustCompile(toolCallTag + `[\s\S]*?(?:[<＜]/tool_call[>＞]|$)`)
	stripFunctions = regexp.MustCompile(functionTag + `[\s\S]*?(?:[<＜]/function[>＞]|$)`)
	stripTags      = regexp.MustCompile(`(?:` + closingTag + `|` + parameterTag + `)\s*`)
)

// writesToolCall reports a tool call written as text (core/turns.js).
func writesToolCall(text string) bool { return writtenCall.MatchString(text) }

func stripWrittenCalls(text string) string {
	text = stripToolCalls.ReplaceAllString(text, "")
	text = stripFunctions.ReplaceAllString(text, "")
	text = stripTags.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

// cutOffText marks an answer cut at the output limit.
func cutOffText(said string) string {
	if said == "" {
		return cutOffEmptyNote
	}
	return said + "\n\n" + cutOffNote
}

// prematureCutOff: a finish far below the request's own output budget can be a
// route's smaller context window.
func prematureCutOff(usage *llm.Usage, r route) bool {
	if usage == nil || r.MaxTokens <= 0 {
		return false
	}
	input := usage.InputTokens
	for _, n := range []*int{usage.CacheReadTokens, usage.CacheWriteTokens} {
		if n != nil {
			input += *n
		}
	}
	return usage.OutputTokens >= 0 && usage.OutputTokens*8 < r.MaxTokens && input >= r.MaxTokens
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

type endState struct {
	id, self, name string
	owner          Owner
	reason         EndReason
	failure        *Failure
	turn           int64
}

// turnEnded is the end-of-turn routing (turns.md §6), in its order.
func (e *Engine) turnEnded(id string, owner Owner, entry *liveEntry, event session.Event) {
	data := turnEndOf(event)
	reason := data.Reason
	if outcome, ok := OutcomeOf(reason); ok && (outcome.Status == "stopped" || outcome.Status == "interrupted") {
		e.note(Diagnostic{Source: "turn", Level: "info", Text: "Godbot ended a turn before completion", SessionID: id,
			Turn: data.Turn, Bot: e.botName(e.selfOf(id)), Where: e.placeOf(id), Outcome: outcome.Status, Cause: outcome.Cause,
			Code: outcome.Code})
	}
	// 2. A steer cut leaves the routing state to the turn that claims the steer.
	cut := entry.cut
	entry.cut = nil
	steerCut := cut != nil && reason.Kind == EndAborted && reason.Reason != nil && reason.Reason.Kind == CauseHook &&
		(reason.Reason.Reason == ReasonSteer || reason.Reason.Reason == legacySteer)
	if steerCut {
		entry.carry = &carry{info: entry.info, joined: entry.joined, later: entry.later,
			texts: slices.Clone(entry.texts[:min(*cut, len(entry.texts))]), shown: entry.shown, answers: entry.answers, toolCount: entry.toolCount}
	}
	// 3. Snapshot, then reset.
	info := entry.info
	joined := entry.joined
	texts := slices.Clone(entry.texts[min(entry.shown, len(entry.texts)):])
	wroteText := len(entry.texts) > 0
	shown := entry.shown > 0
	if info != nil && info.Retried && e.subs.promisedOpenings[info.ExchangeID] {
		delete(e.subs.promisedOpenings, info.ExchangeID)
		shown = true
	}
	lastText, lastCalled := entry.lastText, entry.lastCalled
	usage := entry.usage
	toolCount := entry.toolCount
	suppressed := entry.suppressedSubagent
	switched := entry.switched
	watched := entry.hasTurn
	turn := entry.turn
	if watched && turn != RecoveredTurn {
		t := turn
		entry.lastWork = &t
		e.turnWorks.Store(id, TurnWork{SessionID: id, Turn: turn, Tools: toolCount})
	}
	later := entry.later
	*entry = liveEntry{pending: entry.pending, pendingText: entry.pendingText, carry: entry.carry, route: entry.route, lastWork: entry.lastWork}
	self := e.selfOf(id)
	end := endState{id: id, self: self, name: e.botName(self), owner: owner, reason: reason, turn: turn}
	// 4.
	if steerCut || suppressed {
		e.finishFailoverTurn(id, finishInput{reason: reason, switched: true})
		return
	}
	// 5. Results for other work come back in turns of their own.
	for _, result := range later {
		target := ""
		if e.cfg.Team != nil {
			target = e.cfg.Team.LaterTarget(id)
		}
		if target == "" && (owner.Kind == GroupMember || owner.Kind == PastPart) {
			continue
		}
		d := Delivery{From: result.Info.SenderSessionID, To: self, SessionID: target, Text: result.Text, Role: result.Info.Role,
			ExchangeID: result.Info.ExchangeID, ReplyTo: result.Info.ReplyTo, Work: result.Info.Work, RoomID: result.Info.RoomID, Deferred: true}
		e.deliverLater(d, "handing back a result failed")
	}
	// 6. Recovery owns a turn a restart cut.
	if RestartInterrupted(reason) {
		return
	}
	// 7.
	if reason.Kind == EndError && !switched && reason.Error != nil {
		f := e.turnFailure(*reason.Error)
		end.failure = &f
		e.noteTurnFailure(id, f, data.Turn)
	}
	// 8.
	if switched {
		e.finishFailoverTurn(id, finishInput{reason: reason, switched: true})
		return
	}
	if watcher, ok := e.hooks.(WorkWatcher); ok && reason.Kind != EndInterrupted {
		watcher.WorkTurnEnding(id, data.Turn, reason)
	}
	failure := end.failure
	ownerBot := ""
	if owner.Kind == PrivateChat {
		ownerBot = owner.BotID
	}
	// 9. A turn cut at the output limit is not a finish.
	cutOff := watched && failure == nil && reason.Kind == EndMaxTokens
	usedBudget := usage != nil && entry.route.MaxTokens > 0 && usage.OutputTokens >= entry.route.MaxTokens
	wroteNothing := cutOff && !wroteText && !usedBudget
	premature := cutOff && prematureCutOff(usage, entry.route)
	if observer, ok := e.hooks.(interface {
		NoteCutOffTurn(sessionID string, withoutText, premature bool)
	}); ok {
		observer.NoteCutOffTurn(id, wroteNothing, premature)
	}
	if cutOff {
		e.noteCutOff(id, entry.route, wroteNothing, usage, premature)
	}
	// 10.
	answering := ownerBot != "" && (info == nil || info.Role == "continue" || (info.Role == "resume" && workOf(info) == ""))
	// 11.
	handedOff := e.finishFailoverTurn(id, finishInput{failure: failure, reason: reason, toolCount: toolCount, wroteText: wroteText,
		info: info, joined: joined, switched: switched, text: strings.TrimSpace(strings.Join(texts, "\n\n"))})
	if answering {
		delete(e.continue_.goingOn, ownerBot)
	}
	// 12.
	if failure != nil {
		delete(e.continue_.wentOn, self)
		if watched {
			e.rememberFailure(id, turn, *failure, entry.route)
		}
		if e.blockBot(id, *failure, entry.route, answering && !handedOff) && ownerBot != "" && info != nil && info.Role == "kickoff" {
			e.hooks.HoldKickoffAgain(ownerBot)
		}
	} else if reason.Kind == EndCompleted {
		e.forgetFailure(id)
		e.unblockBot(self)
		if answering {
			e.hooks.UserAnswered(ownerBot)
		}
	}
	// 13. A tool call written as text gets one more turn on the same trigger.
	wroteCall := failure == nil && reason.Kind == EndCompleted && !lastCalled && writesToolCall(lastText)
	// A group call answered with only a promise to start (SEM-ROUTE-011).
	promisedOnly := !wroteCall && failure == nil && reason.Kind == EndCompleted && toolCount == 0 && !lastCalled && info != nil &&
		info.Role == "room" && PromisesWork(lastText)
	if promisedOnly {
		if rooms, ok := e.hooks.(RoomHooks); ok && rooms.CallsRoomMember(id, *info, lastText) {
			promisedOnly = false
		}
	}
	retry := (wroteCall || promisedOnly) && !e.promptMayHaveRun(id, turn) && !(info != nil && info.Retried) && !(info != nil && info.Role == "room" && e.subs.stoppedRoomTurns[info.ExchangeID])
	if retry {
		if promisedOnly {
			if opening := stripWrittenCalls(lastText); opening != "" {
				e.subs.promisedOpenings[info.ExchangeID] = true
				e.hooks.RoomStepText(id, *info, opening, !shown)
			}
			if rooms, ok := e.hooks.(RoomHooks); ok {
				rooms.TouchRoomWaiter(info.ExchangeID)
			}
			e.retryTurn(id, info, "you stopped before calling any tool", retryPromiseText)
		} else {
			e.retryTurn(id, info, "your tool call did not run", retryText)
		}
	}
	// 14.
	replyText := func() string {
		parts := texts
		if wroteCall {
			parts = make([]string, len(texts))
			for i, text := range texts {
				parts[i] = stripWrittenCalls(text)
			}
		}
		reply := strings.TrimSpace(strings.Join(parts, "\n\n"))
		if wroteCall && reply == "" {
			return wroteCallOnly
		}
		if cutOff {
			if reply == "" && wroteText {
				return cutOffNote
			}
			return cutOffText(reply)
		}
		return reply
	}
	// 17. Who the turn answers.
	switch {
	case !retry && info != nil && info.Role == "room":
		stopped := e.subs.stoppedRoomTurns[info.ExchangeID]
		delete(e.subs.stoppedRoomTurns, info.ExchangeID)
		var reply *string
		if reason.Kind != EndAborted {
			text := replyText()
			reply = &text
		}
		if !e.hooks.RoomWaiter(info.ExchangeID, reply, failure) && !stopped && reason.Kind != EndAborted {
			if failure != nil {
				e.hooks.LateRoomFailure(id, *info, *failure)
			} else {
				e.hooks.LateRoomReply(id, *info, replyText(), shown, toolCount)
			}
		}
	case !retry && speaksInGroup(owner, info):
		source := Source{}
		if info != nil {
			source = *info
		}
		// A turn that failed before it took any input never names its call, so the
		// call waiting on this session fails (groups.js failRoomTurn, P4).
		inRound := false
		if rounds, ok := e.hooks.(RoomHooks); ok && failure != nil && info == nil {
			inRound = rounds.FailRoomTurn(id, *failure)
		}
		if failure != nil {
			if !inRound {
				e.hooks.LateRoomFailure(id, source, *failure)
			}
		} else if reason.Kind != EndAborted {
			e.hooks.LateRoomReply(id, source, replyText(), shown, toolCount)
		}
	case !retry && !handedOff && info != nil:
		e.finishTurn(end, *info, replyText())
	}
	// 18.
	if !retry && !handedOff {
		for _, source := range e.ib().InboxSteered(id, turn) {
			e.finishTurn(end, source, replyText())
		}
	}
	// 19. Requests that joined the turn.
	for _, request := range joined {
		if request.Info.BoardInline {
			if !retry && !handedOff && reason.Kind == EndCompleted {
				e.finishTurn(end, request.Info, replyText())
			}
			continue
		}
		if request.Info.Role == "room" && e.subs.stoppedRoomTurns[request.Info.ExchangeID] {
			delete(e.subs.stoppedRoomTurns, request.Info.ExchangeID)
			continue
		}
		if failure != nil || reason.Kind == EndAborted {
			if request.Info.Role == "room" {
				if failure != nil {
					e.hooks.LateRoomFailure(id, request.Info, *failure)
				}
			} else {
				e.answer(end, request.Info, "")
			}
			continue
		}
		d := Delivery{From: request.Info.SenderSessionID, To: self, SessionID: id, Text: request.Text, Role: request.Info.Role,
			ExchangeID: request.Info.ExchangeID, FromRoomID: request.Info.SenderRoomID, FromPart: request.Info.SenderPart, Deferred: true}
		if request.Info.Role == "room" {
			d.RoomID, d.AskedBy, d.Note = request.Info.RoomID, request.Info.AskedBy, "you read this call during your last task; answer it now"
		}
		e.deliverLater(d, "deferred request delivery failed")
	}
}

// answer is the three-way rule: a failure notice, the turn's text (or a
// stopped-before-answer line), or nothing (§6 step 15).
func (e *Engine) answer(end endState, source Source, reply string) {
	if !source.expectsReply() || source.answersUser() {
		return
	}
	switch {
	case end.failure != nil:
		e.answerSenderAfter(end.id, source, end.name+" could not answer your message: its model call failed ("+failureLine(*end.failure)+"). Tell the user if it matters; do not retry right away.", nil, &end.reason)
	case reply != "":
		e.answerSenderAfter(end.id, source, reply, nil, &end.reason)
	case end.reason.Kind == EndAborted:
		e.answerSenderAfter(end.id, source, end.name+" was stopped before it could answer your message.", nil, &end.reason)
	}
}

// finishTurn is the work-aware finish (§6 step 16).
func (e *Engine) finishTurn(end endState, source Source, reply string) {
	if e.ib().InboxHas(source.ExchangeID) {
		if !e.ib().InboxCanAnswer(source.ExchangeID) || end.reason.Kind != EndCompleted {
			return
		}
		if source.answersUser() {
			e.ib().InboxFinishVisible(source.ExchangeID)
			return
		}
	}
	work := workOf(&source)
	if !e.ownsWork(end.self, work) {
		e.answer(end, source, reply)
		return
	}
	asker := e.workAsker(work)
	if end.failure != nil || end.reason.Kind == EndAborted {
		e.answer(end, asker, reply)
		return
	}
	if e.waitsWork(work) {
		e.holdWork(work, reply)
		return
	}
	e.sendAnswer(end.id, asker, e.answerText(work, reply, end.name), end.name)
}

// sendAnswer sends an answer, as a file when it is longer than one message carries.
func (e *Engine) sendAnswer(id string, asker Source, text, name string) {
	if utf16Len(text) <= MessageInlineMax {
		e.answerSender(id, asker, text, nil)
		return
	}
	if long, ok := e.hooks.AttachLong(text, "Answer from "+name+".txt"); ok {
		e.answerSender(id, asker, text, &long)
		return
	}
	e.answerSender(id, asker, text, nil)
}

// answerSender is how every answer reaches the Bot that waits for it
// (core/turns.js answerSender): the work it was for closes, the reply goes to the
// sender's session it came from, and a failed delivery is reported instead.
func (e *Engine) answerSender(id string, source Source, text string, long *LongText) {
	e.answerSenderAfter(id, source, text, long, nil)
}

func (e *Engine) answerSenderAfter(id string, source Source, text string, long *LongText, ending *EndReason) {
	if e.ib().InboxHas(source.ExchangeID) {
		e.ib().InboxReply(source.ExchangeID, id, source, text, long)
		return
	}
	back := ""
	if source.SenderRoomID != "" {
		back = e.roomSession(source.SenderRoomID, source.SenderSessionID)
	}
	self := e.selfOf(id)
	name := e.botName(self)
	work := e.closeWorkWith(source.ExchangeID, name, text, ending, nil)
	if source.SenderSessionID == "" || (back == "" && source.SenderRoomID != "") {
		return
	}
	marker := ""
	if work == "" && e.abandonedWork(source.ExchangeID) {
		marker = LateAnswer
	}
	body := text
	if long != nil {
		body = long.Text
	}
	d := Delivery{From: self, To: source.SenderSessionID, Text: marker + body, Role: "reply", ReplyTo: source.ExchangeID,
		ExchangeID: e.cfg.NewID(), Work: work}
	if back != "" {
		d.SessionID = back
	} else {
		part := source.SenderPart
		d.ReplyPart = &part
	}
	if long != nil {
		d.Files, d.Length = long.Files, long.Length+utf16Len(marker)
	}
	e.later(func() {
		if _, err := e.deliverLocked(background, d); err != nil {
			e.warn("godbot: reply delivery failed: %s", err)
			e.forgetQueued(d.ExchangeID)
			e.answerMissed(source.ExchangeID)
			said := name + " could not send its reply to you (" + failureLine(e.turnFailure(errorFailure(err))) + "); what it had answered:\n"
			notice := d
			notice.ExchangeID = ""
			notice.Text = said + body
			if long != nil {
				notice.Length = utf16Len(said) + long.Length
			}
			if _, err := e.deliverLocked(background, notice); err != nil {
				e.warn("godbot: reply failure notice not delivered: %s", err)
			}
		}
	})
}

// errorFailure reads an error the way turnFailure reads a thrown error.
func errorFailure(err error) llm.Failure {
	if f := failureOf(err); f != nil {
		return *f
	}
	return llm.Failure{Code: "UNKNOWN", Message: err.Error()}
}

// deliverLater sends a delivery once the event being dispatched went through the
// pipeline; a failure is only logged.
func (e *Engine) deliverLater(d Delivery, what string) {
	e.later(func() {
		if _, err := e.deliverLocked(background, d); err != nil {
			e.warn("godbot: %s: %s", what, err)
		}
	})
}

// retryTurn asks again on the same trigger: a group call or a Bot's request keeps
// its exchange; anything else is a nudge in the Bot's own chat.
func (e *Engine) retryTurn(id string, info *Source, note, text string) {
	keeps := info != nil && (info.Role == "room" || info.expectsReply())
	d := Delivery{To: e.selfOf(id), SessionID: id, Role: "retry", Note: note, Retried: true, Text: text}
	if info != nil {
		d.Work = info.Work
	}
	if keeps {
		d.From, d.Role, d.RoomID, d.ExchangeID = info.SenderSessionID, info.Role, info.RoomID, info.ExchangeID
		d.Audience, d.AskedBy, d.FromRoomID, d.FromPart = info.Audience, info.AskedBy, info.SenderRoomID, info.SenderPart
	}
	e.deliverLater(d, "asking for the retry failed")
}

func (e *Engine) noteTurnFailure(id string, f Failure, turn int64) {
	text := f.Message
	if text == "" {
		text = "the model call failed"
	}
	bot := ""
	if b, ok := e.botOf(e.selfOf(id)); ok {
		bot = b.Name
	} else if e.owner(id).Kind != GroupRoom {
		bot = "unknown Bot"
	}
	e.note(Diagnostic{Source: "turn", Text: text, Code: f.Code, Status: f.Status, RequestID: f.RequestID, Bot: bot,
		Where: e.placeOf(id), SessionID: id, Turn: turn})
}

func (e *Engine) noteCutOff(id string, r route, wroteNothing bool, usage *llm.Usage, premature bool) {
	text := "the turn was cut off at the output limit, so its answer is not complete"
	if wroteNothing {
		text = "the turn was cut off at the output limit before it wrote anything"
	}
	var facts []string
	if r.Provider != "" && r.Model != "" {
		facts = append(facts, r.Provider+"/"+r.Model)
	}
	if premature && usage != nil {
		facts = append(facts, itoa(usage.OutputTokens)+" tokens out")
	}
	if len(facts) > 0 {
		text += " (" + strings.Join(facts, ", ") + ")"
	}
	e.note(Diagnostic{Level: "warn", Source: "turn", Code: "MAX_TOKENS", Text: text, Bot: e.botName(e.selfOf(id)), Where: e.placeOf(id), SessionID: id})
}

// rememberFailure keeps the corrected failure for the repair card, six per Bot.
func (e *Engine) rememberFailure(id string, turn int64, f Failure, r route) {
	botID := e.selfOf(id)
	if _, ok := e.botOf(botID); !ok {
		return
	}
	state := e.botState(botID)
	if state.Failures == nil {
		state.Failures = map[string]FailureRecord{}
	}
	message := f.Message
	if runes := []rune(message); len(runes) > 500 {
		message = string(runes[:500])
	}
	state.Failures[id] = FailureRecord{Turn: turn, Code: f.Code, Message: message, Status: f.Status, RequestID: f.RequestID, Provider: r.Provider, At: e.now()}
	for len(state.Failures) > 6 {
		oldest := ""
		for key, record := range state.Failures {
			if oldest == "" || record.At < state.Failures[oldest].At {
				oldest = key
			}
		}
		delete(state.Failures, oldest)
	}
	e.saveBotState(botID, state)
}

func (e *Engine) forgetFailure(id string) {
	botID := e.selfOf(id)
	state := e.botState(botID)
	if _, ok := state.Failures[id]; !ok {
		return
	}
	delete(state.Failures, id)
	if len(state.Failures) == 0 {
		state.Failures = nil
	}
	e.saveBotState(botID, state)
}

// blockBot keeps a blocking failure on its Bot until it is fixed.
func (e *Engine) blockBot(id string, f Failure, r route, answering bool) bool {
	botID := e.selfOf(id)
	bot, ok := e.botOf(botID)
	if !ok || !slices.Contains(blockingCodes, f.Code) {
		return false
	}
	provider := r.Provider
	if provider == "" {
		provider, _, _ = strings.Cut(bot.Model, "/")
	}
	state := e.botState(botID)
	state.Blocked = &Block{Code: f.Code, Status: f.Status, RequestID: f.RequestID, Provider: provider, Answering: answering, At: e.now()}
	e.saveBotState(botID, state)
	return true
}

func (e *Engine) unblockBot(botID string) {
	state := e.botState(botID)
	if state.Blocked == nil {
		return
	}
	state.Blocked = nil
	e.saveBotState(botID, state)
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// A reply that only promises to start investigating, checking or running tools now
// without calling a tool or handing off with @Name (core/turns.js PROMISED_WORK,
// #469). A verb followed by 过了, 完了, 完毕 or 好了 reports work that is done.
var (
	promiseAck     = regexp.MustCompile(`^(?:收到|好的|明白|好|行|没问题|了解)[，,、。.!！：\s]*`)
	promiseMine    = regexp.MustCompile(`^我(?:现在|这就|先|马上|立刻|去|来)?(?:开始|着手|去|来|准备)?(?:排查|检查|调查|查看|看看|搜索|搜一下|分析|处理|执行|运行|跑一下|修改|修复|实现|编写|整理|验证|测试|读一下|翻一下)`)
	promiseStart   = regexp.MustCompile(`^(?:现在|马上|立刻)?(?:开始|着手)(?:执行|处理|排查|检查|调查|干活|开工)`)
	promiseGo      = regexp.MustCompile(`^开工(?:[。！!，,\s]|$)`)
	promiseNow     = regexp.MustCompile(`^我(?:现在|这就|先|马上|立刻)(?:开始|着手|去)(?:排查|检查|调查|查看|搜索|分析|处理|执行|运行|修改|修复|实现|编写|整理|验证|测试)`)
	promiseDone    = regexp.MustCompile(`^(?:过了|过(?:[，,。.!！、；;\s]|$)|完了|完毕|好了)`)
	promiseEnglish = regexp.MustCompile(`(?i)\b(?:(?:i\s+will|i'll|let\s+me|going\s+to)\s+(?:start|begin|check|look\s+into|investigate|search|run|inspect|read|fix|implement|work\s+on)\b|(?:starting|beginning)\s+(?:the\s+)?(?:investigation|check|search|work|execution|analysis)\b|^on\s+it[,.\s!]+(?:i'll|i\s+will|let\s+me|starting|checking)\b)`)
)

// promised: re matches at the start of text and the work it names is not done.
func promised(re *regexp.Regexp, text string, checkDone bool) bool {
	at := re.FindStringIndex(text)
	if at == nil {
		return false
	}
	return !checkDone || !promiseDone.MatchString(text[at[1]:])
}

// PromisesWork reports a reply that only promises to start work (#469).
func PromisesWork(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || utf16Len(text) > 240 {
		return false
	}
	if at := promiseAck.FindStringIndex(text); at != nil {
		rest := text[at[1]:]
		if promised(promiseMine, rest, true) || promised(promiseStart, rest, true) || promised(promiseGo, rest, false) {
			return true
		}
	}
	return promised(promiseGo, text, false) || promised(promiseNow, text, true) || promiseEnglish.MatchString(text)
}

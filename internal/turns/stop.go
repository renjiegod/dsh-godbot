package turns

// Stopping work (turns.md §4.4; core/turns.js stopChat, stopRoomTurn,
// stopSubagents; core/tools.js stop_bot), the private-chat steer cut
// (core/steer.js) and the subagents a session runs (subagents.md §3).

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/renjiegod/godbot/internal/session"
)

const stoppedKept = 200

type subagentRun struct {
	child string
	label string
	since int64
}

type subagentState struct {
	byParent       map[string]map[string]*subagentRun
	parentOf       map[string]string
	stopped        map[string]bool
	stoppedOrder   []string
	stoppedParents map[string]bool
	endedLabels    map[string]string
	labelOrder     []string
	// Member turns of a round the user stopped, by exchange: what they end with
	// stays out of the group. Exchanges whose promise-only opening the group already
	// got before the retry.
	stoppedRoomTurns map[string]bool
	promisedOpenings map[string]bool
}

func (s *subagentState) init() {
	s.byParent, s.parentOf, s.stopped = map[string]map[string]*subagentRun{}, map[string]string{}, map[string]bool{}
	s.stoppedParents, s.endedLabels = map[string]bool{}, map[string]string{}
	s.stoppedRoomTurns, s.promisedOpenings = map[string]bool{}, map[string]bool{}
}

func (s *subagentState) rememberStopped(child string) {
	if s.stopped[child] {
		return
	}
	s.stopped[child] = true
	s.stoppedOrder = append(s.stoppedOrder, child)
	if len(s.stoppedOrder) > stoppedKept {
		delete(s.stopped, s.stoppedOrder[0])
		s.stoppedOrder = s.stoppedOrder[1:]
	}
}

// labelFromCall is the label of the newest subagent call the parent runs.
func labelFromCall(entry *liveEntry) string {
	if entry == nil {
		return ""
	}
	for i := len(entry.calls) - 1; i >= 0; i-- {
		if entry.calls[i].name != "subagent" {
			continue
		}
		var args map[string]any
		if json.Unmarshal([]byte(entry.calls[i].args), &args) != nil {
			return ""
		}
		for _, key := range []string{"description", "label", "prompt", "task"} {
			if text, ok := args[key].(string); ok && strings.TrimSpace(text) != "" {
				text = strings.Join(strings.Fields(text), " ")
				if runes := []rune(text); len(runes) > 120 {
					text = string(runes[:120])
				}
				return text
			}
		}
		return ""
	}
	return ""
}

func (e *Engine) noteSubagentStart(parent, child, label string, since int64) {
	s := &e.subs
	if parent == "" || child == "" || s.stopped[child] {
		return
	}
	if owner := e.owner(parent); !owner.botSession() && owner.Kind != GroupRoom {
		return
	}
	s.parentOf[child] = parent
	runs := s.byParent[parent]
	if runs == nil {
		runs = map[string]*subagentRun{}
		s.byParent[parent] = runs
	}
	existing := runs[child]
	run := &subagentRun{child: child, label: label, since: since}
	if existing != nil {
		run.since = existing.since
		if run.label == "" {
			run.label = existing.label
		}
	}
	if run.label == "" {
		run.label = labelFromCall(e.live[parent])
	}
	runs[child] = run
	e.updateActivityAt = e.cfg.Now()
}

func (e *Engine) noteSubagentEnd(child string) {
	s := &e.subs
	parent, ok := s.parentOf[child]
	if !ok {
		return
	}
	runs := s.byParent[parent]
	if run := runs[child]; run != nil && run.label != "" {
		s.endedLabels[child] = run.label
		s.labelOrder = append(s.labelOrder, child)
		for len(s.labelOrder) > 100 {
			delete(s.endedLabels, s.labelOrder[0])
			s.labelOrder = s.labelOrder[1:]
		}
	}
	delete(runs, child)
	e.updateActivityAt = e.cfg.Now()
	if runs != nil && len(runs) == 0 {
		delete(s.byParent, parent)
	}
}

// SubagentStarted records a subagent a session runs (subagent/start). An empty
// parent is found from the child's earlier record, else from the session that runs
// a subagent call.
func (e *Engine) SubagentStarted(child, parent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if child == "" || e.subs.stopped[child] {
		return
	}
	if p := e.subs.parentOf[child]; p != "" {
		parent = p
	}
	if parent == "" {
		for _, id := range sortedKeys(e.live) {
			if slices.ContainsFunc(e.live[id].calls, func(c call) bool { return c.name == "subagent" }) {
				parent = id
				break
			}
		}
	}
	if parent != "" {
		e.noteSubagentStart(parent, child, "", e.now())
		e.openSubWork(parent, child)
	}
}

// SubagentEnded records a subagent that settled (subagent/end).
func (e *Engine) SubagentEnded(child string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noteSubagentEnd(child)
	delete(e.subs.endedLabels, child)
}

func (e *Engine) hasSubagents(id string) bool { return len(e.subs.byParent[id]) > 0 }

// ArchiveIdle serializes the host's archive commit with turn and inbox admission.
// The callback persists the archive, and must not call the engine. A later
// attachment will consult the host's CheckSessionAttach before opening the log.
func (e *Engine) ArchiveIdle(ctx context.Context, id string, commit func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	live := e.live[id]
	if live != nil && live.hasTurn || e.recovering(id) || e.hasSubagents(id) || e.hooks.LocalAgentBackground(id) {
		return remoteError(CodeAgentBusy, "Wait for the DSH Agent session to finish before archiving it.", nil)
	}
	a := e.agents[id]
	if a == nil {
		var err error
		a, err = e.loadAgent(ctx, id)
		if err != nil {
			return err
		}
	}
	if a.running || a.hasPending() {
		return remoteError(CodeAgentBusy, "Wait for the DSH Agent session to finish before archiving it.", nil)
	}
	if err := commit(); err != nil {
		return err
	}
	delete(e.agents, id)
	return nil
}

// BackgroundTask is one item of a session's background work.
type BackgroundTask struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Since   int64  `json:"since"`
	Command string `json:"command,omitempty"`
	Output  bool   `json:"output,omitempty"`
	Stop    bool   `json:"stop,omitempty"`
}

// BackgroundWork reports work a session started that goes on with no turn of its
// own running: subagents it spawned, or its local agent CLI's background tasks
// (SEM-SUB-001).
func (e *Engine) BackgroundWork(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hasSubagents(id) || e.hooks.LocalAgentBackground(id)
}

// BackgroundTasks lists that work oldest first: the local CLI's tasks and the
// subagents, each {id, kind, title, since}.
func (e *Engine) BackgroundTasks(id string) []BackgroundTask {
	e.mu.Lock()
	defer e.mu.Unlock()
	tasks, err := e.hooks.LocalAgentBackgroundTasks(id)
	if err != nil {
		e.warn("godbot: background tasks of %s: %s", id, err)
		tasks = nil
	}
	var helpers []BackgroundTask
	for _, child := range sortedKeys(e.subs.byParent[id]) {
		run := e.subs.byParent[id][child]
		title := run.label
		if runes := []rune(title); len(runes) > 200 {
			title = string(runes[:200])
		}
		helpers = append(helpers, BackgroundTask{ID: run.child, Kind: "agent", Title: title, Since: run.since})
	}
	if len(helpers) == 0 {
		return tasks
	}
	all := slices.Concat(tasks, helpers)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Since < all[j].Since })
	return all
}

// stopSubagents interrupts the subagents a session spawned and drops their notices
// from its inbox; later notices are suppressed (subagents.md §3.4, §3.5).
func (e *Engine) stopSubagents(id string) bool {
	s := &e.subs
	children := sortedKeys(s.byParent[id])
	for _, child := range e.hooks.SubagentChildren(id) {
		if !slices.Contains(children, child) {
			children = append(children, child)
		}
	}
	if len(children) == 0 {
		return false
	}
	delete(s.byParent, id)
	s.stoppedParents[id] = true
	for _, child := range children {
		s.rememberStopped(child)
		e.hooks.InterruptSubagent(child, id)
		if a := e.agents[child]; a != nil {
			e.cancelLocked(a, Cause{Kind: CauseUser}, false)
		}
	}
	if parent := e.agents[id]; parent != nil {
		for _, m := range slices.Concat(parent.nextStep, parent.nextTurn) {
			if src := sourceOf(m); src.Kind == KindSubagentSettled || s.stopped[src.SenderSessionID] {
				e.removeLocked(parent, m.ID)
			}
		}
	}
	return true
}

// StopChat is the team channel's stop-chat for a Bot's own chat (core/turns.js
// stopChat, turns.md §4.4): the conversation's inbox rows, its recovery and its
// failover tasks stop; a running turn and its subagents are stopped and its queued
// input dropped. It reports whether anything was stopped (SEM-CANCEL-002, 003).
func (e *Engine) StopChat(ctx context.Context, botID, part string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id := part
	if id == "" {
		id = e.chatOf(botID)
	}
	owner := e.owner(id)
	if id == "" || owner.Kind != PrivateChat || owner.BotID != botID {
		return false, nil
	}
	inboxStopped := e.ib().StopBotInbox(botID, id)
	recoveryStopped := e.stopRestartWork(id)
	e.hooks.PauseBotGoalForStop(id)
	handoffStopped := e.cancelFailover(botID, id)
	entry := e.live[id]
	turnRunning := entry != nil && entry.hasTurn
	if !turnRunning && !e.hasSubagents(id) {
		return handoffStopped || inboxStopped || recoveryStopped, nil
	}
	e.stopSubagents(id)
	if turnRunning {
		if a, err := e.agentLocked(ctx, id); err == nil {
			e.cancelLocked(a, Cause{Kind: CauseUser}, false)
		}
	}
	return true, nil
}

// StopRoomTurn stops the work a member session does for one call of a round
// (SEM-CANCEL-007): the turn that answers it, else the delivery still waiting in
// its inbox, and the session's subagents.
func (e *Engine) StopRoomTurn(sessionID, exchangeID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopRoomTurn(sessionID, exchangeID)
}

// StopWorkTurn stops only the turn still exclusively answering this work. The
// work board's confirmation can race the turn ending or taking another request.
func (e *Engine) StopWorkTurn(sessionID, exchangeID string, turn int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, a := e.live[sessionID], e.agents[sessionID]
	if a == nil || !a.running || entry == nil || !entry.hasTurn || entry.turn != turn ||
		workOf(entry.info) != exchangeID || len(entry.joined) != 0 {
		return false
	}
	e.stopSubagents(sessionID)
	e.cancelLocked(a, Cause{Kind: CauseUser}, true)
	return true
}

// StopPrivateTurn interrupts the private turn that owned a pending desktop
// action. A delayed stop must not clear other turns or queued messages.
func (e *Engine) StopPrivateTurn(botID, sessionID string, turn int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, a := e.live[sessionID], e.agents[sessionID]
	if a == nil || !a.running || entry == nil || !entry.hasTurn || entry.turn != turn {
		return
	}
	owner := e.owner(sessionID)
	if owner.Kind != PrivateChat || owner.BotID != botID {
		return
	}
	e.stopSubagents(sessionID)
	e.cancelLocked(a, Cause{Kind: CauseUser}, true)
}

// ReleaseBot runs before a deleted Bot leaves the team (SEM-ROUTE-022): its
// sessions stop with it, and every Bot still waiting for its reply hears once that
// it was deleted: a turn's trigger, requests that joined it, requests it has not
// read yet, and work it was asked for and still waits on.
func (e *Engine) ReleaseBot(botID string, sessionIDs []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	name := e.botName(botID)
	text := name + " was deleted before it could answer your message."
	type waiter struct {
		id     string
		source Source
	}
	var order []string
	waiting := map[string]waiter{}
	add := func(id string, s *Source) {
		if s == nil || s.Kind != KindBot || !s.expectsReply() || s.answersUser() || s.ExchangeID == "" {
			return
		}
		if _, seen := waiting[s.ExchangeID]; !seen {
			order = append(order, s.ExchangeID)
		}
		waiting[s.ExchangeID] = waiter{id, *s}
	}
	for _, id := range sessionIDs {
		e.stopSubagents(id)
		entry := e.live[id]
		if entry != nil {
			add(id, entry.info)
			add(id, entry.pending)
			for i := range entry.joined {
				add(id, &entry.joined[i].Info)
			}
		}
		if a := e.agents[id]; a != nil {
			for _, m := range slices.Concat(a.nextStep, a.nextTurn) {
				s := sourceOf(m)
				add(id, &s)
			}
			if a.running {
				e.cancelLocked(a, Cause{Kind: CauseHook, Reason: ReasonStopped}, false)
			}
		}
		delete(e.live, id)
	}
	chat := e.chatOf(botID)
	for _, source := range e.forgetBotWork(botID) {
		if _, seen := waiting[source.ExchangeID]; !seen {
			s := source
			add(chat, &s)
		}
	}
	// Requests it never read stay in the Bot inbox; they are answered there.
	if e.inboxEnabled {
		for _, row := range e.inbox.list() {
			if row.Args.To == botID && row.Args.Role == "request" && row.Args.Audience != "user" && !terminalState(row.State) {
				if _, seen := waiting[row.ID]; !seen {
					order = append(order, row.ID)
					waiting[row.ID] = waiter{chat, Source{Kind: KindBot, Role: "request", ExchangeID: row.ID, SenderSessionID: row.Args.From,
						SenderPart: row.Args.FromPart}}
				}
				e.stopRow(row)
			}
		}
		e.later2save()
	}
	for _, exchangeID := range order {
		w := waiting[exchangeID]
		e.tellDeleted(botID, name, w.id, w.source, text)
	}
}

// tellDeleted tells the sender of a request that its recipient was deleted.
func (e *Engine) tellDeleted(botID, name, id string, source Source, text string) {
	e.closeWork(source.ExchangeID, name, text)
	if _, ok := e.botOf(source.SenderSessionID); !ok {
		return
	}
	d := Delivery{FromName: name, To: source.SenderSessionID, Text: text, Role: "reply", ReplyTo: source.ExchangeID, ExchangeID: e.cfg.NewID()}
	if source.SenderRoomID != "" {
		d.SessionID = e.roomSession(source.SenderRoomID, source.SenderSessionID)
	} else {
		part := source.SenderPart
		d.ReplyPart = &part
	}
	no := false
	d.RecordExchange = &no
	e.deliverLater(d, "telling the sender about a deleted Bot failed")
}

// stopRoomTurn stops the work a member session does for one exchange: the turn
// that answers it, else the delivery still waiting in its inbox.
func (e *Engine) stopRoomTurn(id, exchangeID string) {
	e.subs.stoppedRoomTurns[exchangeID] = true
	e.stopSubagents(id)
	a, err := e.agentLocked(background, id)
	if err != nil {
		return
	}
	if entry := e.live[id]; entry != nil && entry.hasTurn && entry.info != nil && entry.info.ExchangeID == exchangeID {
		e.cancelLocked(a, Cause{Kind: CauseHook, Reason: ReasonStopped}, false)
		return
	}
	for _, m := range slices.Concat(a.nextStep, a.nextTurn) {
		if sourceOf(m).ExchangeID == exchangeID && e.removeLocked(a, m.ID) {
			delete(e.subs.stoppedRoomTurns, exchangeID)
		}
	}
}

// StopBotRequest is a stop_bot call.
type StopBotRequest struct {
	CallerSession string // the calling turn's session
	Bot           string // the exact name of the Bot to stop
	Reason        string
}

// ErrRefused is a tool call refused with the text the model reads.
type ErrRefused struct{ Text string }

func (e ErrRefused) Error() string { return e.Text }

// StopBot is the stop_bot team tool (core/tools.js, SEM-CANCEL-006): a Main Bot
// stops another Bot's running turns, whose queued inbox rows stop with them, and
// tells it why in a new turn whose reply comes back to the caller.
func (e *Engine) StopBot(ctx context.Context, req StopBotRequest) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	caller := e.owner(req.CallerSession)
	sender, ok := e.botOf(caller.BotID)
	if !ok || !sender.Main {
		return "", ErrRefused{"Only a Main Bot can stop other Bots."}
	}
	var target Bot
	if e.cfg.Team != nil {
		target, ok = e.cfg.Team.FindBot(req.Bot)
	}
	if !ok {
		var names []string
		for _, bot := range e.cfg.Team.Bots() {
			names = append(names, bot.Name)
		}
		return "", ErrRefused{"No Bot named " + req.Bot + ". Team: " + strings.Join(names, ", ")}
	}
	if target.ID == sender.ID {
		return "", ErrRefused{"You cannot stop yourself."}
	}
	var running []string
	for _, id := range e.cfg.Team.SessionsOf(target.ID) {
		if entry := e.live[id]; entry != nil && entry.hasTurn && !slices.Contains(running, id) {
			running = append(running, id)
		}
	}
	if len(running) == 0 {
		return "", ErrRefused{target.Name + " is not running right now, so there is nothing to stop. Use message_bot to reach it."}
	}
	var where []string
	for _, id := range running {
		a, err := e.agentLocked(ctx, id)
		if err != nil {
			return "", err
		}
		e.ib().StopBotInbox(target.ID, id)
		e.cancelLocked(a, Cause{Kind: CauseHook, Reason: ReasonStopped}, false)
		where = append(where, e.whereOf(id))
	}
	why := strings.TrimSpace(req.Reason)
	if why == "" {
		why = "Stop what you are doing; the previous turn was ended on purpose. Acknowledge briefly."
	}
	d := Delivery{From: sender.ID, To: target.ID, Text: why, Role: "stopped"}
	if caller.Kind == GroupMember {
		d.FromRoomID = caller.RoomID
	} else {
		d.FromPart = req.CallerSession
	}
	if _, err := e.deliverLocked(ctx, d); err != nil {
		return "", err
	}
	return "Stopped " + target.Name + " in " + strings.Join(where, " and ") + ". It is told why in a new turn, whose reply comes back to you.", nil
}

func (e *Engine) whereOf(id string) string {
	owner := e.owner(id)
	switch {
	case owner.Kind == GroupMember:
		return `group "` + owner.RoomName + `"`
	case owner.Background:
		return "another of its conversations"
	}
	return "its own chat"
}

// steerTrack is a private chat's phase for the steer cut (core/steer.js).
type steerTrack struct {
	phase   string // boundary, model, tools
	cutting bool
}

func (e *Engine) steerOf(id string) *steerTrack {
	track := e.steer[id]
	if track == nil {
		track = &steerTrack{phase: "boundary"}
		e.steer[id] = track
	}
	return track
}

func userSteer(event session.Event) bool {
	var splice spliceData
	if json.Unmarshal(event.Data, &splice) != nil || normalTarget(string(splice.Target)) != NextStep {
		return false
	}
	return slices.ContainsFunc(splice.Inserted, func(m Message) bool { return sourceOf(m).Kind == KindUser })
}

// steerStage is stage 4 of the pipeline: a user steer into a Bot's private chat
// cuts a running model call (turns.md §4.4). The check runs after the event that
// queued the steer went through the pipeline, never inside its append.
func (e *Engine) steerStage(id string, owner Owner, event session.Event) {
	if owner.Kind != PrivateChat {
		return
	}
	track := e.steerOf(id)
	switch event.Type {
	case session.TypeStepStart:
		track.phase = "model"
		if a := e.agents[id]; a != nil && slices.ContainsFunc(a.nextStep, func(m Message) bool { return sourceOf(m).Kind == KindUser }) {
			e.later(func() { e.maybeCut(id) })
		}
	case session.TypeAssistantMessage:
		track.phase = "tools"
	case session.TypeStepEnd, session.TypeTurnStart, session.TypeTurnEnd:
		track.phase, track.cutting = "boundary", false
	case session.TypeInboxSpliced:
		if userSteer(event) {
			e.later(func() { e.maybeCut(id) })
		}
	}
}

// maybeCut cuts the running model call for the newest user steer: the turn is
// aborted as godbot/steer with its inbox kept, and the steer moves to the front of
// next-turn, so a fresh turn claims it at once and carries the cut turn's routing.
func (e *Engine) maybeCut(id string) {
	owner := e.owner(id)
	entry, a := e.live[id], e.agents[id]
	if owner.Kind != PrivateChat || e.readOnly() || entry == nil || a == nil || e.hooks.Switching(owner.BotID) {
		return
	}
	track := e.steerOf(id)
	if track.phase != "model" || track.cutting || !entry.hasTurn || len(entry.calls) > 0 || !a.running {
		return
	}
	var last *Message
	for i := len(a.nextStep) - 1; i >= 0; i-- {
		if sourceOf(a.nextStep[i]).Kind == KindUser {
			m := a.nextStep[i]
			last = &m
			break
		}
	}
	if last == nil {
		return
	}
	track.cutting = true
	texts := len(entry.texts)
	entry.cut = &texts
	e.removeLocked(a, last.ID)
	e.cancelLocked(a, Cause{Kind: CauseHook, Reason: ReasonSteer}, true)
	if err := e.sendLocked(a, *last, NextTurn, true); err != nil {
		e.warn("godbot: moving a steer of %s failed: %s", id, err)
		return
	}
	if len(a.nextTurn) > 0 && a.nextTurn[0].ID != last.ID {
		e.removeLocked(a, last.ID)
		if err := e.prependTo(a, NextTurn, *last); err != nil {
			e.warn("godbot: moving a steer of %s failed: %s", id, err)
		}
	}
}

// AdoptRunning takes over a turn that runs without the engine having seen it start
// (adoptLiveWork, SEM-RES-013): it is tracked as RecoveredTurn and counts as opened,
// so a request that arrives joins it instead of claiming it; children are the
// subagents it runs.
func (e *Engine) AdoptRunning(sessionID string, children []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	owner := e.owner(sessionID)
	if !owner.botSession() && owner.Kind != GroupRoom {
		return
	}
	for _, child := range children {
		e.noteSubagentStart(sessionID, child, "", e.now())
	}
	entry := e.liveOf(sessionID)
	if entry.hasTurn {
		return
	}
	entry.hasTurn, entry.turn, entry.opened = true, RecoveredTurn, true
	if entry.since == 0 {
		entry.since = e.now()
	}
}

// TurnView is what the views read of a running turn.
type TurnView struct {
	Turn      int64 // 0 for an adopted turn, whose number is not known
	Since     int64
	ToolCount int
	SteeredAt int64
	// Tool is the tool the turn runs now (a local agent CLI's own included).
	Tool string
}

// Turn returns a session's running turn.
func (e *Engine) Turn(sessionID string) (TurnView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.turnLocked(sessionID)
}

func (e *Engine) turnLocked(sessionID string) (TurnView, bool) {
	entry := e.live[sessionID]
	if entry == nil || !entry.hasTurn {
		return TurnView{}, false
	}
	view := TurnView{Turn: entry.turn, Since: entry.since, ToolCount: entry.toolCount, SteeredAt: entry.steeredAt, Tool: entry.runningTool()}
	if entry.turn == RecoveredTurn {
		view.Turn = 0
	}
	return view, true
}

// DelegatedTurn is a private request another Bot (or a Work Board comment) has a
// Bot's own chat run, as the paired clients read it (core/turns.js
// delegatedWorkView): activity only, and the milestone the recipient wrote.
type DelegatedTurn struct {
	Turn           int64
	Since          int64
	Count          int
	FromID         string
	CanInspect     bool
	LastActivityAt int64
	Tool           string
	Progress       *InboxProgress
}

// Delegated returns the private request a session's running turn executes; the
// caller checks that the turn is one of the chat's exchange turns.
func (e *Engine) Delegated(sessionID string) (DelegatedTurn, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.live[sessionID]
	if entry == nil || !entry.hasTurn || entry.turn == RecoveredTurn || entry.info == nil || e.owner(sessionID).Kind != PrivateChat {
		return DelegatedTurn{}, false
	}
	info := entry.info
	if info.Role != "request" || info.answersUser() {
		return DelegatedTurn{}, false
	}
	inspect := info.privateRequestTools()
	if info.SenderSessionID == "" && !inspect {
		return DelegatedTurn{}, false
	}
	view := DelegatedTurn{Turn: entry.turn, Since: entry.since, Count: entry.toolCount, FromID: info.SenderSessionID, CanInspect: inspect,
		LastActivityAt: max(entry.since, entry.lastToolAt), Tool: entry.runningTool()}
	if row := e.inbox.rows[info.ExchangeID]; row != nil && row.Progress != nil {
		progress := *row.Progress
		view.Progress = &progress
		view.LastActivityAt = max(view.LastActivityAt, progress.At)
	}
	return view, true
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// MarkSwitched marks a session's running turn as taken over by a part switch: it
// goes on in the next part, which answers instead (parts.js).
func (e *Engine) MarkSwitched(sessionID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if entry := e.live[sessionID]; entry != nil && entry.hasTurn {
		entry.switched = true
	}
}

// SwitchedTurn is what a part switch takes of the turn it stops: the message the
// turn answers, the requests that joined it, and whether a steer cut carried it
// (parts.js switchBeforeStep).
type SwitchedTurn struct {
	Info    *Source
	Joined  []Joined
	Carried bool
}

// TakeOverTurn marks a session's running turn as switched, like MarkSwitched,
// and returns what the switch carries of it to the next part.
func (e *Engine) TakeOverTurn(sessionID string) SwitchedTurn {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.liveOf(sessionID)
	entry.switched = true
	var out SwitchedTurn
	if entry.info != nil {
		info := *entry.info
		out.Info = &info
	}
	out.Joined = slices.Clone(entry.joined)
	out.Carried = entry.carried
	return out
}

// Carried reports whether a session's running turn was carried through a steer
// cut, so its first step is already the middle of a turn (parts.js takeOverStep).
func (e *Engine) Carried(sessionID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry := e.live[sessionID]
	return entry != nil && entry.carried
}

// Bot goals adapted from Godbot 0.2.71 core/bot-goals.js and agent-commands.js.
// See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// A Bot goal (bot-goals.js) is one objective a Bot conversation works toward
// turn after turn until the Bot reports it complete or blocked, or the user
// pauses or stops it. It has no turn or time budget. The goal is kept on its
// conversation's first part (state.botGoals[anchor]); a driver every 850 ms
// starts the next goal turn when the conversation is idle, as a relay message
// ([Godbot goal turn]) with a fresh attempt id. The Bot reports each turn with
// report_bot_goal; the report counts only once its turn ended completed. A
// restart that cut an attempt leaves the goal active, and the next attempt
// builds on its checkpoint.

const goalTick = 850 * time.Millisecond

var goalFinished = map[string]bool{"completed": true, "stopped": true}

// contextKinds are messages a goal turn may carry with its prompt.
var contextKinds = map[string]bool{"runtime-context": true, "skill-catalog": true, "time-context": true,
	"godbot-time-context": true, "ds-bot-time-context": true, groupMemorySource: true, updateSource: true, recallSource: true}

type goalAdmit struct {
	id   string
	turn int64
}

// botGoals is the driver's run-time state.
type botGoals struct {
	r *Runtime

	mu          sync.Mutex
	commit      sync.Mutex // one goal change at a time (the commit chain)
	waiting     map[string]string
	admitted    map[string]goalAdmit
	turns       map[string]int64 // each session's latest turn/start
	dispatching map[string]bool
	cancelling  map[string]bool
	pumping     bool
	stop        chan struct{}
}

func newBotGoals(r *Runtime) *botGoals {
	return &botGoals{r: r, waiting: map[string]string{}, admitted: map[string]goalAdmit{}, turns: map[string]int64{}, dispatching: map[string]bool{},
		cancelling: map[string]bool{}, stop: make(chan struct{})}
}

func goalError(message string) error { return refused(message) }

// --- conversations -----------------------------------------------------------------------

// conversation is one of a Bot's own conversations (threads.js ownConversations):
// its parts, the one it goes on in, and whether it is the foreground or a
// background one; an archived one is neither.
type conversation struct {
	id, sessionID string
	parts         []string
	open          bool
}

func botConversations(bot object) []conversation {
	if bot == nil {
		return nil
	}
	var out, archived []conversation
	threads := []object{bot}
	opened := objects(bot["openParts"])
	for i := len(opened) - 1; i >= 0; i-- {
		threads = append(threads, opened[i])
	}
	for i, thread := range threads {
		var parts []string
		for _, segment := range objects(thread["segments"]) {
			parts = append(parts, str(segment["sessionId"]))
			if endsConversation(segment) {
				archived = append(archived, conversation{id: parts[0], sessionID: str(segment["sessionId"]), parts: parts})
				parts = nil
			}
		}
		tip := str(thread["sessionId"])
		if i == 0 {
			tip = currentPart(bot)
		}
		parts = append(parts, tip)
		out = append(out, conversation{id: parts[0], sessionID: tip, parts: parts, open: true})
	}
	return append(out, archived...)
}

func (g *botGoals) conversationOf(botID, sessionID string) (conversation, bool) {
	var found conversation
	var ok bool
	g.r.read(func(st *teamState) {
		for _, c := range botConversations(st.bot(botID)) {
			if slices.Contains(c.parts, sessionID) {
				found, ok = c, true
				return
			}
		}
	})
	return found, ok
}

// openConversation reports a conversation that goes on: not archived, and its
// part is not an archived session.
func (g *botGoals) openConversation(c conversation, ok bool) bool {
	if !ok || !c.open {
		return false
	}
	var archived int
	_ = g.r.home.Main.QueryRowContext(g.r.ctx, "SELECT archived FROM sessions WHERE id = ?", c.sessionID).Scan(&archived)
	return archived == 0
}

func (g *botGoals) byAnchor(anchor string) object {
	var goal object
	g.r.read(func(st *teamState) { goal = cloneObject(st.entity("botGoals", anchor)) })
	return goal
}

func (g *botGoals) all() []object {
	var out []object
	g.r.read(func(st *teamState) {
		for _, goal := range st.all("botGoals") {
			out = append(out, cloneObject(goal))
		}
	})
	return out
}

// ongoing is the goal with an attempt in this session.
func (g *botGoals) ongoing(sessionID string) object {
	for _, goal := range g.all() {
		if str(obj(goal["attempt"])["sessionId"]) == sessionID {
			return goal
		}
	}
	return nil
}

// head is the conversation a goal is on now.
func (g *botGoals) head(goal object) (conversation, bool) {
	return g.conversationOf(str(goal["botId"]), str(goal["anchor"]))
}

// change runs an update of one goal and saves it; control changes count in its
// revision. A nil or unchanged result changes nothing.
func (g *botGoals) change(anchor string, control bool, update func(prior object) (object, error)) (object, error) {
	g.commit.Lock()
	defer g.commit.Unlock()
	prior := g.byAnchor(anchor)
	next, err := update(cloneObject(prior))
	if err != nil {
		return nil, err
	}
	if next == nil || jsStringify(next) == jsStringify(prior) {
		return prior, nil
	}
	revision, _ := integer(prior["revision"])
	if control {
		revision++
	}
	next["revision"] = revision
	err = g.r.change(g.r.ctx, func(st *teamState) error {
		goals := obj(st.fields["botGoals"])
		if goals == nil {
			goals = object{}
			st.fields["botGoals"] = goals
		}
		goals[anchor] = next
		st.touchEntity("botGoals", anchor)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if str(next["status"]) != "active" {
		g.mu.Lock()
		delete(g.waiting, str(next["id"]))
		g.mu.Unlock()
		g.r.liveChanged()
	}
	return next, nil
}

func withoutLimits(goal object) object {
	delete(goal, "maxTurns")
	delete(goal, "maxMinutes")
	delete(goal, "usedMs")
	return goal
}

func goalText(value any, label string, max int, required bool) (string, error) {
	text, ok := value.(string)
	trimmed := strings.TrimSpace(text)
	if !ok || (required && trimmed == "") || len([]rune(trimmed)) > max {
		low := "0"
		if required {
			low = "1"
		}
		return "", invalid(fmt.Sprintf("%s must contain %s to %d characters.", label, low, max))
	}
	return trimmed, nil
}

func goalSpec(body, prior object) (string, string, error) {
	objective, err := goalText(firstAny(body["objective"], prior["objective"]), "Objective", 4000, true)
	if err != nil {
		return "", "", err
	}
	acceptance, err := goalText(firstAny(body["acceptance"], prior["acceptance"], ""), "Done when", 2000, false)
	return objective, acceptance, err
}

func firstAny(values ...any) any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

// --- the view ---------------------------------------------------------------------------

func (g *botGoals) view(goal object, c conversation, ok bool) map[string]any {
	attempt := obj(goal["attempt"])
	part := str(attempt["sessionId"])
	if part == "" && ok {
		part = c.sessionID
	}
	waiting := false
	if str(goal["status"]) == "active" {
		g.r.read(func(st *teamState) { waiting = obj(st.fields["questions"])[part] != nil })
		waiting = waiting || g.r.toolApprovals.Waits(part)
	}
	var activity any
	switch {
	case waiting:
		activity = "waiting"
	case attempt["startedAt"] != nil:
		activity = "running"
	case str(goal["status"]) == "active":
		activity = "queued"
	}
	out := map[string]any{"id": goal["id"], "botId": goal["botId"], "conversationId": goal["anchor"], "objective": goal["objective"],
		"acceptance": goal["acceptance"], "status": goal["status"], "activity": activity, "turns": fallbackOf(goal["turns"], 0),
		"revision": fallbackOf(goal["revision"], 0)}
	if ok {
		out["sessionId"] = c.sessionID
	}
	for _, key := range []string{"checkpoint", "history"} {
		if value, present := goal[key]; present && value != nil {
			out[key] = value
		}
	}
	reason := str(goal["reason"])
	if reason == "" && activity == "queued" {
		g.mu.Lock()
		reason = g.waiting[str(goal["id"])]
		g.mu.Unlock()
	}
	if reason != "" {
		out["reason"] = reason
	}
	return out
}

// read is bot-goal-get.
func (g *botGoals) read(botID, sessionID string) map[string]any {
	c, ok := g.conversationOf(botID, sessionID)
	result := map[string]any{"available": g.openConversation(c, ok), "goal": nil}
	if ok {
		if goal := g.byAnchor(c.parts[0]); goal != nil && str(goal["botId"]) == botID {
			result["goal"] = g.view(goal, c, ok)
		}
	}
	return result
}

// waitsView is state.botGoalWaits: why each queued goal waits.
func (g *botGoals) waitsView() map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]any, len(g.waiting))
	for id, reason := range g.waiting {
		out[id] = reason
	}
	return out
}

// viewsBySession is state.botGoals: each conversation's goal under every part.
func (g *botGoals) viewsBySession() map[string]any {
	out := map[string]any{}
	for _, goal := range g.all() {
		c, ok := g.head(goal)
		if !ok {
			continue
		}
		view := g.view(goal, c, ok)
		for _, part := range c.parts {
			out[part] = view
		}
	}
	return out
}

// --- control --------------------------------------------------------------------------

var goalEditRE = regexp.MustCompile(`(?is)^(edit)\s+(.+)$`)

// parseGoal is bot-goals.js parseBotGoal: `/goal` with nothing shows the goal.
func parseGoal(input string) (map[string]any, error) {
	text := strings.TrimSpace(input)
	if text == "" {
		return map[string]any{"action": "show"}, nil
	}
	if m := goalEditRE.FindStringSubmatch(text); m != nil {
		return map[string]any{"action": "edit", "objective": m[2]}, nil
	}
	action := strings.ToLower(text)
	switch action {
	case "pause", "resume", "stop":
		return map[string]any{"action": action}, nil
	case "edit":
		return nil, invalid("Use /goal edit <objective>.")
	}
	return map[string]any{"action": "start", "objective": text}, nil
}

// control is bot-goal-control.
func (g *botGoals) control(ctx context.Context, botID, sessionID string, body map[string]any) (map[string]any, error) {
	c, ok := g.conversationOf(botID, sessionID)
	if !g.openConversation(c, ok) || c.sessionID != sessionID {
		return nil, goalError("Open the current part of this Bot conversation to control its goal.")
	}
	anchor := c.parts[0]
	action := str(body["action"])
	requestID, _ := body["requestId"].(string)
	if len(requestID) > 160 {
		requestID = ""
	}
	next, err := g.change(anchor, true, func(prior object) (object, error) {
		receipts := strs(prior["receipts"])
		if requestID != "" && slices.Contains(receipts, requestID) {
			return nil, nil
		}
		if revision, present := body["revision"]; present {
			have, _ := integer(prior["revision"])
			want, isNumber := integer(revision)
			if (prior == nil && revision != nil) || (prior != nil && (!isNumber || want != have)) {
				return nil, refusal{"bot/stale", "This goal changed. Refresh it and try again."}
			}
		}
		if requestID != "" {
			receipts = append(receipts, requestID)
		}
		if len(receipts) > 24 {
			receipts = receipts[len(receipts)-24:]
		}
		if action == "start" {
			if prior != nil && (!goalFinished[str(prior["status"])] || prior["attempt"] != nil) {
				return nil, goalError("This conversation already has an unfinished goal.")
			}
			objective, acceptance, err := goalSpec(body, object{})
			if err != nil {
				return nil, err
			}
			history := []any{}
			if prior != nil {
				history = append(listOf(prior["history"]), map[string]any{"id": prior["id"], "objective": prior["objective"], "status": prior["status"], "checkpoint": prior["checkpoint"]})
				if len(history) > 5 {
					history = history[len(history)-5:]
				}
			}
			return object{"id": g.r.cfg.NewID(), "botId": botID, "anchor": anchor, "objective": objective, "acceptance": acceptance,
				"receipts": anyList(receipts), "status": "active", "turns": 0, "stalled": 0, "plan": 1, "history": history}, nil
		}
		if prior == nil || (body["goalId"] != nil && str(body["goalId"]) != str(prior["id"])) {
			return nil, refusal{"bot/stale", "This conversation has no matching goal."}
		}
		if goalFinished[str(prior["status"])] {
			return nil, goalError("This goal has ended. Start a new goal to continue.")
		}
		row := withoutLimits(prior)
		row["receipts"] = anyList(receipts)
		switch action {
		case "edit":
			objective, acceptance, err := goalSpec(body, prior)
			if err != nil {
				return nil, err
			}
			changed := objective != str(prior["objective"]) || acceptance != str(prior["acceptance"])
			row["objective"], row["acceptance"] = objective, acceptance
			if changed {
				plan, _ := integer(prior["plan"])
				row["plan"], row["stalled"] = plan+1, 0
				delete(row, "checkpoint")
			}
		case "pause":
			row["status"] = "paused"
			delete(row, "reason")
		case "stop":
			row["status"] = "stopped"
			delete(row, "reason")
		case "resume":
			if prior["attempt"] != nil {
				return nil, goalError("Wait for the previous goal turn to settle before resuming.")
			}
			row["status"], row["stalled"] = "active", 0
			delete(row, "reason")
		default:
			return nil, invalid("Unknown goal action.")
		}
		return row, nil
	})
	if err != nil {
		return nil, err
	}
	if action == "stop" && next != nil {
		if attempt := obj(next["attempt"]); attempt != nil {
			g.cancel(ctx, attempt)
		}
	}
	current := g.byAnchor(anchor)
	head, headOK := g.conversationOf(botID, anchor)
	if current == nil {
		return nil, nil
	}
	g.r.liveChanged()
	return g.view(current, head, headOK), nil
}

// command is `/goal …` in a Bot's chat.
func (g *botGoals) command(ctx context.Context, botID, sessionID, input string, requestID any) (any, error) {
	parsed, err := parseGoal(input)
	if err != nil {
		return nil, err
	}
	if parsed["action"] == "show" {
		return g.read(botID, sessionID)["goal"], nil
	}
	parsed["requestId"] = requestID
	return g.control(ctx, botID, sessionID, parsed)
}

// pauseForStop pauses a conversation's active goal when the user stops its chat.
func (g *botGoals) pauseForStop(sessionID string) {
	botID := teamView{g.r}.Owner(sessionID).BotID
	if botID == "" {
		return
	}
	c, ok := g.conversationOf(botID, sessionID)
	if !ok {
		return
	}
	goal := g.byAnchor(c.parts[0])
	if goal == nil || str(goal["botId"]) != botID || str(goal["status"]) != "active" {
		return
	}
	_, _ = g.change(c.parts[0], true, func(prior object) (object, error) {
		if str(prior["id"]) != str(goal["id"]) || str(prior["status"]) != "active" {
			return nil, nil
		}
		prior["status"] = "paused"
		delete(prior, "reason")
		return prior, nil
	})
}

// --- driving ---------------------------------------------------------------------------

func (g *botGoals) start() {
	go func() {
		ticker := time.NewTicker(goalTick)
		defer ticker.Stop()
		for {
			select {
			case <-g.stop:
				return
			case <-g.r.ctx.Done():
				return
			case <-ticker.C:
				g.tick()
			}
		}
	}()
}

func (g *botGoals) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.stop:
	default:
		close(g.stop)
	}
}

func (g *botGoals) tick() {
	g.mu.Lock()
	if g.pumping {
		g.mu.Unlock()
		return
	}
	g.pumping = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.pumping = false
		g.mu.Unlock()
	}()
	var wg sync.WaitGroup
	for _, goal := range g.all() {
		wg.Add(1)
		go func(goal object) {
			defer wg.Done()
			if err := g.drive(g.r.ctx, goal); err != nil && g.r.ctx.Err() == nil {
				g.r.warn("godbot: Bot goal work failed: %s", err)
			}
		}(goal)
	}
	wg.Wait()
}

func (g *botGoals) setWaiting(id, reason string) {
	g.mu.Lock()
	changed := g.waiting[id] != reason
	g.waiting[id] = reason
	g.mu.Unlock()
	if changed {
		g.r.liveChanged()
	}
}

func (g *botGoals) clearWaiting(id string) {
	g.mu.Lock()
	_, had := g.waiting[id]
	delete(g.waiting, id)
	g.mu.Unlock()
	if had {
		g.r.liveChanged()
	}
}

// eligible: the goal is active and its conversation is the Bot's to run now.
func (g *botGoals) eligible(goal object, sessionID string) bool {
	if goal == nil || str(goal["status"]) != "active" {
		return false
	}
	c, ok := g.head(goal)
	if !g.openConversation(c, ok) || c.sessionID != sessionID {
		return false
	}
	owner := teamView{g.r}.Owner(sessionID)
	if owner.Kind != turns.PrivateChat || owner.BotID != str(goal["botId"]) {
		return false
	}
	switching := false
	g.r.read(func(st *teamState) { switching = obj(st.fields["switching"])[sessionID] != nil })
	return !switching
}

func (g *botGoals) prompt(goal, attempt object) string {
	checkpoint := obj(goal["checkpoint"])
	turnsDone, _ := integer(goal["turns"])
	done := str(goal["acceptance"])
	if done == "" {
		done = str(goal["objective"])
	}
	lines := []string{"[Godbot goal turn]", "Objective: " + str(goal["objective"]), "Done when: " + done}
	if checkpoint != nil {
		lines = append(lines, "Last checkpoint: "+str(checkpoint["summary"]))
		if evidence := str(checkpoint["evidence"]); evidence != "" {
			lines = append(lines, "Prior evidence: "+evidence)
		}
		if next := str(checkpoint["next"]); next != "" {
			lines = append(lines, "Next step: "+next)
		}
	}
	lines = append(lines, fmt.Sprintf("Goal turn %d. Work on a concrete step and inspect existing results before repeating actions.", turnsDone+1),
		fmt.Sprintf("Before finishing this turn, use report_bot_goal with attempt_id %q. Report progress with a concrete next step, blocked with the input you need, or complete with evidence that the finish condition was met. Report only the work you verified. Ask for approval through the normal tools when required.", str(attempt["id"])))
	return strings.Join(lines, "\n")
}

func goalSourceOf(m turns.Message) (exchangeID, goalID string, ok bool) {
	var source struct {
		Kind       string `json:"kind"`
		Role       string `json:"role"`
		ExchangeID string `json:"exchangeId"`
		GoalID     string `json:"goalId"`
	}
	_ = json.Unmarshal(m.Source, &source)
	if source.Kind != turns.KindBot || source.Role != turns.BotGoalRole {
		return "", "", false
	}
	return source.ExchangeID, source.GoalID, true
}

// drive moves one goal on: settles an attempt a restart or a stop left, or starts
// the next goal turn when the conversation is free.
func (g *botGoals) drive(ctx context.Context, goal object) error {
	anchor := str(goal["anchor"])
	id := str(goal["id"])
	if attempt := obj(goal["attempt"]); attempt != nil {
		if err := g.reconcile(ctx, goal, attempt); err != nil {
			return err
		}
		current := g.byAnchor(anchor)
		pending := obj(current["attempt"])
		if str(pending["id"]) != str(attempt["id"]) || str(current["status"]) != "stopped" {
			return nil
		}
		g.mu.Lock()
		if g.cancelling[str(attempt["id"])] {
			g.mu.Unlock()
			return nil
		}
		g.cancelling[str(attempt["id"])] = true
		g.mu.Unlock()
		g.cancel(ctx, pending)
		g.mu.Lock()
		delete(g.cancelling, str(attempt["id"]))
		g.mu.Unlock()
		return nil
	}
	if str(goal["status"]) != "active" {
		return nil
	}
	c, ok := g.head(goal)
	if !g.openConversation(c, ok) {
		_, err := g.change(anchor, false, func(prior object) (object, error) {
			if str(prior["id"]) != id || prior["attempt"] != nil || str(prior["status"]) != "active" {
				return nil, nil
			}
			prior["status"], prior["reason"] = "paused", "This conversation is archived or the Bot was removed."
			return prior, nil
		})
		return err
	}
	sessionID := c.sessionID
	if !g.eligible(goal, sessionID) {
		g.setWaiting(id, "Waiting for this conversation to become available.")
		return nil
	}
	if g.r.engine.BackgroundWork(sessionID) {
		if _, running := g.r.engine.Turn(sessionID); running || g.r.engine.Running(sessionID) {
			g.setWaiting(id, "Waiting for the current turn")
		} else {
			g.setWaiting(id, "Waiting for background work.")
		}
		return nil
	}
	var question bool
	g.r.read(func(st *teamState) { question = obj(st.fields["questions"])[sessionID] != nil })
	if g.r.toolApprovals.Waits(sessionID) || question {
		g.setWaiting(id, "Waiting for your input.")
		return nil
	}
	var route string
	g.r.read(func(st *teamState) {
		bot := st.bot(str(goal["botId"]))
		route = firstString(bot["appliedModel"], bot["model"])
	})
	if strings.HasPrefix(route, "ag-ui-") || strings.HasPrefix(route, "remote-agent/") {
		_, err := g.change(anchor, false, func(prior object) (object, error) {
			if str(prior["id"]) != id || prior["attempt"] != nil {
				return nil, nil
			}
			prior["status"], prior["reason"] = "blocked", "This remote agent cannot confirm goal progress or cancellation."
			return prior, nil
		})
		return err
	}
	if err := g.r.ensureSession(ctx, sessionID); err != nil {
		return err
	}
	if g.r.engine.Running(sessionID) {
		g.setWaiting(id, "Waiting for the current turn")
		return nil
	}
	if _, nextTurn, err := g.r.engine.Pending(ctx, sessionID); err == nil && len(nextTurn) > 0 {
		g.setWaiting(id, "Waiting for earlier queued messages.")
		return nil
	}
	g.clearWaiting(id)
	plan, _ := integer(goal["plan"])
	pending := object{"id": g.r.cfg.NewID(), "sessionId": sessionID, "plan": plan}
	g.mu.Lock()
	g.dispatching[str(pending["id"])] = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.dispatching, str(pending["id"]))
		g.mu.Unlock()
	}()
	saved, err := g.change(anchor, false, func(prior object) (object, error) {
		if str(prior["id"]) != id || prior["attempt"] != nil || str(prior["status"]) != "active" {
			return nil, nil
		}
		prior["attempt"] = pending
		return prior, nil
	})
	if err != nil {
		return err
	}
	if str(obj(saved["attempt"])["id"]) != str(pending["id"]) {
		return nil
	}
	_, nextTurn, _ := g.r.engine.Pending(ctx, sessionID)
	if !g.eligible(saved, sessionID) || g.r.engine.Running(sessionID) || len(nextTurn) > 0 {
		return g.drop(saved, pending, "")
	}
	source := map[string]any{"kind": turns.KindBot, "form": "relay", "role": turns.BotGoalRole, "exchangeId": pending["id"], "goalId": id}
	message := llm.Message{ID: g.r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(g.prompt(saved, pending))}, Source: mustJSON(source)}
	if err := g.r.engine.Followup(ctx, sessionID, message); err != nil {
		_ = g.drop(saved, pending, "")
		return err
	}
	g.r.liveChanged()
	return nil
}

// drop clears an attempt that never became a turn; blocker blocks the goal.
func (g *botGoals) drop(goal, attempt object, blocker string) error {
	_, err := g.change(str(goal["anchor"]), false, func(prior object) (object, error) {
		if str(obj(prior["attempt"])["id"]) != str(attempt["id"]) {
			return nil, nil
		}
		delete(prior, "attempt")
		if blocker != "" && str(prior["status"]) == "active" {
			prior["status"], prior["reason"] = "blocked", blocker
		}
		return prior, nil
	})
	return err
}

// cancel stops the attempt's turn: its queued prompt goes, a running goal turn
// is stopped.
func (g *botGoals) cancel(ctx context.Context, attempt object) {
	sessionID := str(attempt["sessionId"])
	if _, nextTurn, err := g.r.engine.Pending(ctx, sessionID); err == nil {
		for _, m := range nextTurn {
			if exchange, _, ok := goalSourceOf(m); ok && exchange == str(attempt["id"]) {
				_, _ = g.r.engine.Remove(ctx, sessionID, m.ID)
			}
		}
	}
	if g.running(sessionID, str(attempt["id"])) {
		_ = g.r.engine.Cancel(ctx, sessionID, turns.Cause{Kind: turns.CauseUser}, true)
	}
}

// running reports the admitted goal turn is the session's live turn.
func (g *botGoals) running(sessionID, attemptID string) bool {
	g.mu.Lock()
	claim, ok := g.admitted[sessionID]
	g.mu.Unlock()
	if !ok || (attemptID != "" && claim.id != attemptID) {
		return false
	}
	view, live := g.r.engine.Turn(sessionID)
	return live && claim.turn != 0 && claim.turn == view.Turn
}

// loggedTurn is a goal attempt's turn in the session log.
type loggedTurn struct {
	turn   int64
	reason *turns.EndReason
}

func goalTurnOf(events []session.Event, attemptID string) *loggedTurn {
	var current int64
	var found *loggedTurn
	for _, e := range events {
		switch e.Type {
		case session.TypeTurnStart:
			current = eventTurn(e)
		case session.TypeUserMessage:
			if found != nil {
				continue
			}
			var message llm.Message
			if decode(e.Data, &message) == nil {
				if exchange, _, ok := goalSourceOf(message); ok && exchange == attemptID {
					found = &loggedTurn{turn: current}
				}
			}
		case session.TypeTurnEnd:
			if found != nil && found.reason == nil && eventTurn(e) == found.turn {
				var data struct {
					Reason turns.EndReason `json:"reason"`
				}
				if decode(e.Data, &data) == nil {
					reason := data.Reason
					found.reason = &reason
				}
			}
		}
	}
	return found
}

// reconcile settles an attempt nobody is following: one a restart cut, or one
// whose prompt never reached a turn.
func (g *botGoals) reconcile(ctx context.Context, goal, attempt object) error {
	sessionID := str(attempt["sessionId"])
	attemptID := str(attempt["id"])
	g.mu.Lock()
	followed := g.dispatching[attemptID] || g.admitted[sessionID].id == attemptID
	g.mu.Unlock()
	if followed {
		return nil
	}
	if attempt["startedAt"] == nil {
		if g.r.engine.Running(sessionID) {
			return nil
		}
		if _, nextTurn, err := g.r.engine.Pending(ctx, sessionID); err == nil {
			for _, m := range nextTurn {
				if exchange, _, ok := goalSourceOf(m); ok && exchange == attemptID {
					return nil // its turn is still to come
				}
			}
		}
		return g.drop(goal, attempt, "")
	}
	events, err := g.r.db.Read(ctx, sessionID, 0)
	if err != nil {
		return nil
	}
	turn := goalTurnOf(events, attemptID)
	if turn != nil && turn.reason == nil && g.r.engine.Running(sessionID) {
		g.mu.Lock()
		g.admitted[sessionID] = goalAdmit{id: attemptID, turn: turn.turn}
		g.mu.Unlock()
		return nil
	}
	reason := turns.EndReason{Kind: turns.EndInterrupted}
	if turn != nil && turn.reason != nil {
		reason = *turn.reason
	}
	if turn != nil && turns.RestartInterrupted(reason) && g.r.agentPromptMayHaveRun(sessionID, turn.turn) {
		reason = turns.EndReason{Kind: turns.EndError, Error: &llm.Failure{Code: "AGENT_ROUTE_NEEDS_RECOVERY",
			Message: "The Agent may have received the goal turn. Review the result before resuming."}}
	}
	return g.finish(goal, attempt, reason)
}

// finish settles an attempt once its turn ended (bot-goals.js finish).
func (g *botGoals) finish(goal, attempt object, reason turns.EndReason) error {
	outcome, known := turns.OutcomeOf(reason)
	_, err := g.change(str(goal["anchor"]), false, func(prior object) (object, error) {
		pending := obj(prior["attempt"])
		if str(pending["id"]) != str(attempt["id"]) {
			return nil, nil
		}
		plan, _ := integer(prior["plan"])
		pendingPlan, _ := integer(pending["plan"])
		var report object
		if pendingPlan == plan && known && outcome.Status == "completed" {
			report = obj(pending["report"])
		}
		next := withoutLimits(prior)
		delete(next, "attempt")
		status := str(prior["status"])
		if status == "stopped" {
			return next, nil
		}
		if report != nil {
			next["checkpoint"] = report
		}
		if report != nil && str(report["status"]) == "complete" {
			next["status"] = "completed"
			delete(next, "reason")
			return next, nil
		}
		if status != "active" {
			return next, nil
		}
		if known && outcome.Status == "stopped" {
			next["status"] = "paused"
			return next, nil
		}
		if turns.RestartInterrupted(reason) {
			delete(next, "reason")
			return next, nil
		}
		if !known || outcome.Status != "completed" {
			detail := "Review the last goal turn before continuing. Its outcome may be incomplete."
			if reason.Error != nil && reason.Error.Code == "BOT_GOAL_REMOTE_UNSUPPORTED" {
				detail = "This remote agent cannot confirm goal progress or cancellation."
			}
			next["status"], next["reason"] = "blocked", detail
			return next, nil
		}
		if pendingPlan != plan {
			return next, nil
		}
		if report != nil && str(report["status"]) == "blocked" {
			next["status"], next["reason"] = "blocked", report["summary"]
			return next, nil
		}
		if report == nil {
			var question bool
			g.r.read(func(st *teamState) { question = obj(st.fields["questions"])[str(pending["sessionId"])] != nil })
			if question {
				return next, nil
			}
			next["status"], next["reason"] = "blocked", "The agent ended the turn without a goal report. Review the result before resuming."
			return next, nil
		}
		stalled, _ := integer(prior["stalled"])
		checkpoint := obj(prior["checkpoint"])
		same := checkpoint != nil && str(checkpoint["status"]) == str(report["status"]) && str(checkpoint["summary"]) == str(report["summary"]) &&
			str(checkpoint["next"]) == str(report["next"]) && str(checkpoint["evidence"]) == str(report["evidence"])
		if same {
			stalled++
		} else {
			stalled = 0
		}
		next["stalled"] = stalled
		if stalled >= 2 {
			next["status"], next["reason"] = "blocked", "Consecutive goal turns reported the same progress."
		}
		return next, nil
	})
	return err
}

// observe follows a goal attempt's turn in its session's events: the prompt
// admitted, then the turn's end (bot-goals.js session/event). It runs with the
// engine's lock held: settling happens outside it.
func (g *botGoals) observe(sessionID string, e session.Event) {
	switch e.Type {
	case session.TypeTurnStart:
		g.mu.Lock()
		g.turns[sessionID] = eventTurn(e)
		g.mu.Unlock()
		return
	case session.TypeUserMessage:
		var message llm.Message
		if decode(e.Data, &message) != nil {
			return
		}
		exchange, _, ok := goalSourceOf(message)
		if !ok {
			return
		}
		g.mu.Lock()
		g.admitted[sessionID] = goalAdmit{id: exchange, turn: g.turns[sessionID]}
		g.mu.Unlock()
		return
	case session.TypeTurnEnd:
	default:
		return
	}
	g.mu.Lock()
	claim, ok := g.admitted[sessionID]
	g.mu.Unlock()
	if !ok || claim.turn != eventTurn(e) {
		return
	}
	var data struct {
		Reason turns.EndReason `json:"reason"`
	}
	_ = decode(e.Data, &data)
	go func() {
		defer func() {
			g.mu.Lock()
			if g.admitted[sessionID] == claim {
				delete(g.admitted, sessionID)
			}
			g.mu.Unlock()
		}()
		goal := g.ongoing(sessionID)
		attempt := obj(goal["attempt"])
		if str(attempt["id"]) != claim.id {
			return
		}
		if err := g.finish(goal, attempt, data.Reason); err != nil {
			g.r.warn("godbot: Bot goal work failed: %s", err)
		}
		g.r.liveChanged()
	}()
}

// admit is the goal's agent/pre-step: a goal prompt enters only as the current
// attempt of an eligible goal, alone; then the attempt has started and counts as
// a goal turn. Anything else is rejected, and real input it claimed goes back.
func (g *botGoals) admit(ctx context.Context, sessionID string, messages []turns.Message) (bool, error) {
	var exchange, goalID string
	found := false
	for _, m := range messages {
		if e, id, ok := goalSourceOf(m); ok {
			exchange, goalID, found = e, id, true
			break
		}
	}
	if !found {
		return true, nil
	}
	goal := g.ongoing(sessionID)
	attempt := obj(goal["attempt"])
	plan, _ := integer(goal["plan"])
	attemptPlan, _ := integer(attempt["plan"])
	matches := goal != nil && str(attempt["id"]) == exchange && str(goal["id"]) == goalID
	competing := slices.ContainsFunc(messages, func(m turns.Message) bool {
		if _, _, ok := goalSourceOf(m); ok {
			return false
		}
		return !contextKinds[sourceKind(m.Source)]
	})
	valid := matches && plan == attemptPlan && ctx.Err() == nil && g.eligible(goal, sessionID)
	if !valid || competing {
		for i := len(messages) - 1; i >= 0; i-- {
			m := messages[i]
			if _, _, ok := goalSourceOf(m); ok || contextKinds[sourceKind(m.Source)] {
				continue
			}
			_ = g.r.engine.Prepend(ctx, sessionID, turns.NextTurn, m)
		}
		if matches && attempt["startedAt"] == nil {
			_ = g.drop(goal, attempt, "")
		}
		return false, nil
	}
	entered, err := g.change(str(goal["anchor"]), false, func(prior object) (object, error) {
		pending := obj(prior["attempt"])
		if str(pending["id"]) != exchange {
			return nil, nil
		}
		n, _ := integer(prior["turns"])
		prior["turns"] = n + 1
		pending["startedAt"] = g.r.now()
		prior["attempt"] = pending
		return prior, nil
	})
	if err != nil {
		return false, err
	}
	if obj(entered["attempt"])["startedAt"] == nil {
		return false, nil
	}
	g.r.liveChanged()
	return true, nil
}

// report is report_bot_goal.
func (g *botGoals) report(call agent.ToolCall) (agent.ToolResult, error) {
	var args map[string]any
	_ = json.Unmarshal(call.Arguments, &args)
	sessionID := call.SessionID
	attemptID := str(args["attempt_id"])
	goal := g.ongoing(sessionID)
	if sessionID == "" || str(obj(goal["attempt"])["id"]) != attemptID || !g.running(sessionID, attemptID) {
		return agent.ToolResult{}, toolFailure("This tool requires the current goal attempt in this conversation.")
	}
	status := str(args["status"])
	if status != "progress" && status != "blocked" && status != "complete" {
		return agent.ToolResult{}, &agent.ToolError{Name: "ToolError", Code: "bot/invalid", Message: "Unknown goal report status."}
	}
	text := func(key, label string, max int, required bool) (string, error) {
		value := args[key]
		if value == nil {
			value = ""
		}
		return goalText(value, label, max, required)
	}
	summary, err := text("summary", "Progress summary", 1800, true)
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	next, err := text("next", "Next step", 1000, status == "progress")
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	evidence, err := text("evidence", "Evidence", 2000, status == "complete")
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	_, err = g.change(str(goal["anchor"]), false, func(prior object) (object, error) {
		pending := obj(prior["attempt"])
		plan, _ := integer(prior["plan"])
		pendingPlan, _ := integer(pending["plan"])
		if str(pending["id"]) != attemptID || str(prior["status"]) == "stopped" || plan != pendingPlan {
			return nil, refused("This goal attempt is no longer current.")
		}
		pending["report"] = object{"status": status, "summary": summary, "next": next, "evidence": evidence}
		prior["attempt"] = pending
		return prior, nil
	})
	if err != nil {
		return agent.ToolResult{}, toolFailure(err.Error())
	}
	return agent.TextResult("Goal report saved. Finish this turn so Godbot can settle the attempt."), nil
}

// --- /goal as a command ---------------------------------------------------------------------

// commandsList is commands/list for a Bot chat or a group's own session
// (agent-commands.js): Godbot's goal in a Bot chat; the group chat's own goal
// lives in its details panel.
func (r *Runtime) commandsList(agentID string) []any {
	owner := teamView{r}.Owner(agentID)
	switch owner.Kind {
	case turns.PrivateChat:
		return []any{map[string]any{"name": "goal", "description": "Set or view this Bot conversation’s goal",
			"definitionId": "@deepseek-ai/dsh-command-goal", "input": map[string]any{"hint": "[<objective>|edit <objective>|pause|resume|stop]"}}}
	case turns.GroupRoom:
		return []any{map[string]any{"name": "goal", "description": "Not available in a group chat — use the group’s own controls",
			"definitionId": "@deepseek-ai/dsh-command-goal"}}
	}
	return []any{}
}

// rejected drops the attempt of a goal prompt a pre-step check turned away; a
// switch under way keeps the goal as it is.
func (g *botGoals) rejected(sessionID string, messages []turns.Message) {
	for _, m := range messages {
		exchange, _, ok := goalSourceOf(m)
		if !ok {
			continue
		}
		goal := g.ongoing(sessionID)
		attempt := obj(goal["attempt"])
		if str(attempt["id"]) != exchange || attempt["startedAt"] != nil {
			return
		}
		blocker := "The goal turn was rejected before it could start."
		var switching bool
		g.r.read(func(st *teamState) { switching = obj(st.fields["switching"])[sessionID] != nil })
		if switching {
			blocker = ""
		}
		_ = g.drop(goal, attempt, blocker)
		return
	}
}

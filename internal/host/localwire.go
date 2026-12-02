package host

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// routedExecutor is the engine's executor: a group's own session runs the relay
// step (rounds, P4.1); a session whose Bot runs on a local agent CLI takes its
// steps from the CLI (internal/cli); every other session from the model loop (plan
// decision 4). Pre-step checks (a part that moved on, a switch under way, an
// engine or folder change) are the custodian's for Bot sessions; a group's own
// session has none.
type routedExecutor struct{ r *Runtime }

var (
	_ turns.Executor   = routedExecutor{}
	_ turns.PreStepper = routedExecutor{}
)

func (x routedExecutor) Step(ctx context.Context, step *turns.Step) (turns.StepEnd, error) {
	if roomID := x.r.roomOf(step.SessionID); roomID != "" {
		return x.r.rounds.Step(ctx, step, roomID)
	}
	owner := (teamView{x.r}).Owner(step.SessionID)
	if step.Number == 1 && (owner.Kind == turns.PrivateChat || owner.Kind == turns.GroupMember) && !x.r.sandboxConversation(step.SessionID) {
		x.r.changes.begin(ctx, step.SessionID, step.Turn, x.r.cwdFor(step.SessionID))
	}
	if x.r.localSession(step.SessionID) {
		return x.r.local.exec.Step(ctx, step)
	}
	var botID, ref string
	x.r.read(func(st *teamState) {
		botID = st.idx.owners[step.SessionID].BotID
		if bot := st.bot(botID); bot != nil {
			ref = firstString(bot["model"], bot["appliedModel"])
		}
	})
	if remoteRef(ref) {
		return x.r.remoteStep(ctx, step, botID, ref)
	}
	return x.r.loop.Step(ctx, step)
}

func (x routedExecutor) PreStep(ctx context.Context, step *turns.Step) (turns.PreStepDecision, error) {
	// Input a usage limit stops waits first (bot-budget.js agent/pre-step, prepended):
	// the held input is kept and released when the limit allows.
	held := false
	if messages, reject := x.r.budgets.preStep(ctx, step); reject {
		return turns.PreStepDecision{Reject: true}, nil
	} else if len(messages) != len(step.Messages) {
		step.Messages, held = messages, true
	}
	// A chat its native terminal holds waits until the terminal is handed back
	// (local-agents.js agent/pre-step).
	if err := x.r.terminals.waitForChat(ctx, step.SessionID); err != nil {
		return turns.PreStepDecision{}, err
	}
	if x.r.roomOf(step.SessionID) != "" {
		if held {
			return turns.PreStepDecision{Messages: step.Messages}, nil
		}
		return turns.PreStepDecision{}, nil
	}
	decision, err := x.r.loop.PreStep(ctx, step)
	if held && decision.Messages == nil && !decision.Reject {
		decision.Messages = step.Messages
	}
	if err != nil || ctx.Err() != nil {
		return decision, err
	}
	if decision.Reject {
		// A goal prompt the custodian turned away is not the goal's turn.
		x.r.goals.rejected(step.SessionID, step.Messages)
		return decision, nil
	}
	messages := decision.Messages
	if messages == nil {
		messages = step.Messages
	}
	if ok, err := x.r.goals.admit(ctx, step.SessionID, messages); err != nil || !ok {
		return turns.PreStepDecision{Reject: true}, err
	}
	// The work board binds the step's input to its cards (agent/pre-step, after
	// the custodian's decision); a repeated request's input drops out.
	bound := false
	if marked, changed := x.r.board.prepareStep(step.SessionID, step.Turn, step.Number, messages); changed {
		messages, bound = marked, true
		if messages == nil {
			messages = []turns.Message{}
		}
	}
	if len(messages) == 0 && step.Number <= 1 {
		// A turn with nothing to do ends as it is.
		if bound {
			decision.Messages = messages
		}
		return decision, nil
	}
	// What the team adds before the step: the runtime contexts that changed (the
	// Bot's skills, a CLI's memory), the group's memory snapshot, memory updates
	// and recalled entries (memory.js agent/pre-step).
	// Contexts render once a turn, at its first step: what changes during a turn
	// (a skill the Bot just saved) reaches its next turn.
	var front []turns.Message
	if step.Number <= 1 {
		front = x.r.contexts(ctx, step.SessionID, messages)
	}
	front = append(front, x.r.memory.before(ctx, step.SessionID, messages)...)
	if len(front) == 0 {
		if bound {
			decision.Messages = messages
		}
		return decision, nil
	}
	decision.Messages = append(front, messages...)
	return decision, nil
}

// sectionModels attaches a Bot's section (its description and shared memory) to
// the last system message of each conversation request (memory.js llm/stream):
// it follows the Bot's current section, so a Bot moved out of one stops seeing it.
type sectionModels struct {
	r      *Runtime
	models turns.Models
}

func (m sectionModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if m.r.sandboxConversation(req.SessionID) {
		return nil, refused("Sandbox conversation content cannot be sent to a host model")
	}
	if req.Purpose != "" || req.SessionID == "" {
		return m.models.Stream(ctx, req)
	}
	text := m.r.memory.sectionContext(req.SessionID)
	if text == "" {
		return m.models.Stream(ctx, req)
	}
	messages := slices.Clone(req.Messages)
	at := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == llm.RoleSystem {
			at = i
			break
		}
	}
	if at < 0 {
		messages = append([]llm.Message{{Role: llm.RoleSystem, Content: []llm.Block{llm.Text(text)}}}, messages...)
	} else {
		current := messages[at]
		var parts []string
		for _, block := range current.Content {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		parts = append(parts, text)
		current.Content = []llm.Block{llm.Text(strings.Join(parts, "\n\n"))}
		messages[at] = current
	}
	req.Messages = messages
	return m.models.Stream(ctx, req)
}

// localModels is turns.Models with the local agent routes: a model turn failing
// over to a CLI reads it through the local agents' executor.
type localModels struct {
	models turns.Models
	local  *localAgents
}

// observedModels shows the connector hub each model request a Bot's own round
// makes (the tools it was offered).
type observedModels struct {
	models     turns.Models
	connectors *connectorHub
}

func (m observedModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if m.connectors != nil {
		m.connectors.observeRequest(req)
	}
	return m.models.Stream(ctx, req)
}

func (m *localModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if m.local != nil && isLocalRef(req.Provider+"/"+req.Model) {
		if m.local.r.sandboxConversation(req.SessionID) {
			return nil, refused("Sandbox conversation content cannot be sent to another Agent")
		}
		return m.local.exec.Stream(ctx, req)
	}
	return m.models.Stream(ctx, req)
}

// localContext is a local agent part's context for the custodian.
func (r *Runtime) localContext(sessionID string) (agent.LocalContext, bool) {
	if r.local == nil || !r.localSession(sessionID) {
		return agent.LocalContext{}, false
	}
	state := r.local.exec.Runner().Context(sessionID)
	return agent.LocalContext{Used: state.Used, Size: state.Size, Compactions: state.Compactions}, true
}

// close ends the CLI sessions as a host shuts down: running turns are taken over
// by recovery at the next start, the native sessions resume then.
func (l *localAgents) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l.mu.Lock()
	logins := l.logins
	l.logins = map[string]*localLogin{}
	l.mu.Unlock()
	for _, login := range logins {
		login.cancel()
	}
	l.exec.Close(ctx, true)
}

// --- greetings ------------------------------------------------------------------

// sentKickoff remembers the greeting sent to a Bot (roster.js sendKickoff).
func (l *localAgents) sentKickoff(botID string, greeting object) {
	l.mu.Lock()
	l.kickoffs[botID] = greeting
	l.mu.Unlock()
}

// HoldKickoffAgain holds a greeting whose turn hit a blocking failure (a sign-in, a
// key), so it goes out once the Bot is unblocked (roster.js holdKickoffAgain).
func (h hooks) HoldKickoffAgain(botID string) {
	l := h.r.local
	l.mu.Lock()
	greeting := l.kickoffs[botID]
	delete(l.kickoffs, botID)
	l.mu.Unlock()
	if greeting == nil {
		return
	}
	_ = h.r.change(h.r.ctx, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil || bot["kickoff"] != nil {
			return nil
		}
		if yes(greeting["main"]) && !st.isMain(botID) {
			return nil
		}
		bot["kickoff"] = greeting
		st.touchEntity("bots", botID)
		return nil
	})
}

// ReleaseKickoff sends a held greeting once its Bot has a model (roster.js
// releaseKickoff). The engine's lock is held: the delivery runs after it.
func (h hooks) ReleaseKickoff(botID string) bool {
	var greeting object
	_ = h.r.change(h.r.ctx, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil || bot["kickoff"] == nil || str(bot["model"]) == "" {
			return nil
		}
		greeting = obj(bot["kickoff"])
		delete(bot, "kickoff")
		st.touchEntity("bots", botID)
		return nil
	})
	if greeting == nil {
		return false
	}
	l := h.r.local
	l.mu.Lock()
	l.releasing[botID] = true
	l.mu.Unlock()
	go func() {
		defer func() {
			l.mu.Lock()
			delete(l.releasing, botID)
			l.mu.Unlock()
		}()
		l.sentKickoff(botID, greeting)
		if _, err := h.r.engine.Deliver(h.r.ctx, turns.Delivery{To: botID, Text: str(greeting["text"]), Role: "kickoff"}); err != nil {
			h.r.warn("godbot: kickoff for %s failed: %s", botID, err)
		}
	}()
	return true
}

// GreetingOut reports a greeting on its way to a Bot.
func (h hooks) GreetingOut(botID string) bool {
	l := h.r.local
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.releasing[botID]
}

// LocalAgentBackground reports a part whose CLI still works in the background.
func (h hooks) LocalAgentBackground(sessionID string) bool {
	runner := h.r.local.exec.Runner()
	return runner.BackgroundTurn(sessionID) || len(runner.BackgroundTasks(sessionID)) > 0
}

// LocalAgentBackgroundTasks lists that background work.
func (h hooks) LocalAgentBackgroundTasks(sessionID string) ([]turns.BackgroundTask, error) {
	var out []turns.BackgroundTask
	for _, task := range h.r.local.exec.Runner().BackgroundTasks(sessionID) {
		out = append(out, turns.BackgroundTask{
			ID: task.ID, Kind: task.Kind, Title: task.Title, Since: task.Since.UnixMilli(),
			Command: task.Command, Output: task.Output, Stop: true,
		})
	}
	return out, nil
}

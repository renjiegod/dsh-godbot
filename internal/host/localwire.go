package host

import (
	"context"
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
	if x.r.localSession(step.SessionID) {
		return x.r.local.exec.Step(ctx, step)
	}
	return x.r.loop.Step(ctx, step)
}

func (x routedExecutor) PreStep(ctx context.Context, step *turns.Step) (turns.PreStepDecision, error) {
	if x.r.roomOf(step.SessionID) != "" {
		return turns.PreStepDecision{}, nil
	}
	decision, err := x.r.loop.PreStep(ctx, step)
	if err != nil || decision.Reject {
		return decision, err
	}
	// The work board binds the step's input to its cards (agent/pre-step, after
	// the custodian's decision).
	messages := step.Messages
	if decision.Messages != nil {
		messages = decision.Messages
	}
	if bound, changed := x.r.board.prepareStep(step.SessionID, step.Turn, step.Number, messages); changed {
		decision.Messages = bound
	}
	return decision, nil
}

// localModels is turns.Models with the local agent routes: a model turn failing
// over to a CLI reads it through the local agents' executor.
type localModels struct {
	models turns.Models
	local  *localAgents
}

func (m *localModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if m.local != nil && isLocalRef(req.Provider+"/"+req.Model) {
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
		var row turns.BackgroundTask
		if decode(mustJSON(task), &row) == nil {
			out = append(out, row)
		}
	}
	return out, nil
}

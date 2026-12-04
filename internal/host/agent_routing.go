package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	agentRouteCollection = "agent-routes"
	agentRouteTurns      = "agent-route-turns"
)

type routeCandidate struct {
	ProfileID string `json:"profileId"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

type conversationRoute struct {
	ID         string           `json:"id"`
	SessionID  string           `json:"sessionId"`
	BotID      string           `json:"botId"`
	ProfileID  string           `json:"profileId"`
	Name       string           `json:"name"`
	Model      string           `json:"model"`
	Revision   int64            `json:"revision"`
	Generation int64            `json:"generation"`
	Turn       int64            `json:"turn,omitempty"`
	Status     string           `json:"status"`
	Reason     string           `json:"reason,omitempty"`
	Source     string           `json:"source,omitempty"`
	Pinned     string           `json:"pinnedProfileId,omitempty"`
	Attempted  []routeCandidate `json:"attempted,omitempty"`
	Record     cli.Record       `json:"record"`
}

type routeAttemptKey struct{}

type routeAttempt struct {
	state   conversationRoute
	owner   turns.Owner
	profile agentProfile
	binding cli.Binding
	armed   bool
}

func (r *Runtime) readAgentRoute(ctx context.Context, sessionID string) (conversationRoute, error) {
	state := conversationRoute{ID: sessionID, SessionID: sessionID, Generation: 1}
	raw, ok, err := r.home.ReadRecord(ctx, agentRouteCollection, sessionID)
	if err != nil || !ok {
		return state, err
	}
	err = decode(raw, &state)
	return state, err
}

func agentRouteTurnID(id string, turn int64) string {
	return id + "/" + strconv.FormatInt(turn, 10)
}

func routeOwned(owner turns.Owner) bool {
	return owner.Kind == turns.PrivateChat || owner.Kind == turns.GroupMember
}

func (r *Runtime) automaticAgentRoute(sessionID string) bool {
	var active bool
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		active = routeOwned(owner) && routingConfigOf(st.bot(owner.BotID)).Mode == "auto"
	})
	return active
}

func (r *Runtime) agentOwnsContext(sessionID string) bool {
	if r.automaticAgentRoute(sessionID) {
		return true
	}
	state, err := r.readAgentRoute(r.ctx, sessionID)
	return err == nil && (state.Status == "running" || state.Status == "needs-recovery")
}

// A missing row means the strict dispatcher had no authorization to send the
// prompt. A storage error is treated as possible delivery.
func (r *Runtime) agentPromptMayHaveRun(sessionID string, turn int64) bool {
	if turn <= 0 {
		return false
	}
	raw, ok, err := r.home.ReadRecord(r.ctx, agentRouteTurns, agentRouteTurnID(sessionID, turn))
	if err != nil {
		return true
	}
	if !ok {
		return false
	}
	var marker struct{ PromptArmed *bool }
	return decode(raw, &marker) != nil || marker.PromptArmed == nil || *marker.PromptArmed
}

// On startup there is no live ACP process to confirm the result of an armed
// attempt. Keep its durable turn marker and require an explicit recovery choice.
func (r *Runtime) recoverAgentRoutes() error {
	return r.transact(func(t *btx) {
		for _, record := range t.all(agentRouteCollection) {
			if str(record["status"]) == "running" {
				record["status"] = "needs-recovery"
				record["reason"] = "Godbot restarted after this Agent may have received the task."
				t.put(agentRouteCollection, record)
			}
		}
	})
}

func (r *Runtime) setAgentRoute(ctx context.Context, body object) (object, error) {
	sessionID, botID := str(body["sessionId"]), str(body["id"])
	pinned, validPin := body["profileId"].(string)
	if sessionID == "" || botID == "" || !validPin {
		return nil, invalid("Choose a Bot, conversation and Agent route")
	}
	var value object
	err := r.engine.ConfigureIdleSession(sessionID, func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		owner := r.st.idx.owners[sessionID]
		bot := r.st.bot(botID)
		config := routingConfigOf(bot)
		if !routeOwned(owner) || owner.BotID != botID || bot == nil || config.Mode != "auto" {
			return refused("This conversation does not use automatic Agent routing")
		}
		var archived bool
		if err := r.home.Main.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND archived=1)", sessionID).Scan(&archived); err != nil {
			return err
		}
		if archived {
			return refused("Choose an open conversation to change its Agent route")
		}
		state, err := r.readAgentRoute(ctx, sessionID)
		if err != nil {
			return err
		}
		next := conversationRoute{ID: sessionID, SessionID: sessionID, BotID: botID, Revision: config.Revision,
			Pinned: pinned, Generation: state.Generation + 1, Status: "ready"}
		if pinned != "" {
			profile, exists := config.profile(pinned)
			if !exists {
				return refused("That Agent profile is no longer available")
			}
			next.ProfileID, next.Name, next.Model = profile.ID, profile.Name, profile.Model
		}
		err = r.transact(func(t *btx) {
			t.put(agentRouteCollection, parseObject(string(mustJSON(next))))
		})
		if err == nil {
			value = object{"profileId": next.ProfileID, "name": next.Name, "model": next.Model, "status": next.Status,
				"generation": next.Generation, "pinnedProfileId": next.Pinned}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	r.liveChanged()
	return value, nil
}

func routingFailure(code, message string) error {
	return &llm.Failure{Code: code, Message: message}
}

func (r *Runtime) routeSettings(sessionID string) (turns.Owner, agentRoutingConfig, bool) {
	var owner turns.Owner
	var config agentRoutingConfig
	var sandbox bool
	r.read(func(st *teamState) {
		owner = st.idx.owners[sessionID]
		bot := st.bot(owner.BotID)
		config, sandbox = routingConfigOf(bot), sandboxBound(bot)
	})
	return owner, config, sandbox
}

func (r *Runtime) agentRouteSnapshot(st *teamState, id string, origin turns.Origin) (turns.Owner, string, cli.Preset) {
	owner := st.idx.owners[id]
	place := st.idx.places[id]
	folder := firstString(r.placeFolder(st, place), r.cfg.WorkDir)
	permission := str(st.room(owner.RoomID)["permission"])
	if permission == "" {
		permission = str(st.bot(owner.BotID)["permission"])
	}
	if permission == "" {
		permission = r.defaultPreset()
	}
	var rules []tools.Rule
	_ = decode(mustJSON(st.fields["executionPolicies"]), &rules)
	switch tools.NativePreset(rules, owner.BotID, origin) {
	case string(cli.ReadOnly):
		permission = string(cli.ReadOnly)
	case string(cli.WorkspaceWrite):
		if permission == string(cli.DangerFullAccess) {
			permission = string(cli.WorkspaceWrite)
		}
	}
	if permission == string(cli.DangerFullAccess) &&
		(origin.Kind != "person" || origin.Actor != "owner" || origin.Unattended || origin.DelegatedBy != "") {
		permission = string(cli.WorkspaceWrite)
	}
	return owner, folder, cli.Preset(permission)
}

func canonicalRouteFolder(folder string) (string, error) {
	path, err := filepath.Abs(folder)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func routeBindingKey(def cli.Definition, profile agentProfile, folder string, preset cli.Preset, generation int64, home string) (string, error) {
	path := ""
	for _, command := range append([]string{def.Command}, def.Commands...) {
		if path = cli.FindExecutable(command); path != "" {
			break
		}
	}
	if path == "" {
		return "", fmt.Errorf("the executable for %s is missing", def.Name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	identity := []any{def, profile.ID, profile.Model, profile.Effort, folder, preset, generation, home, path,
		info.Size(), info.ModTime().UnixNano()}
	hash := sha256.Sum256(mustJSON(identity))
	return hex.EncodeToString(hash[:]), nil
}

func (r *Runtime) candidateBinding(owner turns.Owner, state conversationRoute, profile agentProfile) (cli.Binding, error) {
	origin := r.engine.CurrentOrigin(state.SessionID)
	r.mu.Lock()
	current, folder, preset := r.agentRouteSnapshot(r.st, state.SessionID, origin)
	def, eligible := canRouteAgent(r.st, profile.Model)
	r.mu.Unlock()
	if preset != cli.ReadOnly && preset != cli.WorkspaceWrite && preset != cli.DangerFullAccess {
		return cli.Binding{}, errors.New("the permission preset has no verified ACP equivalent")
	}
	if !eligible || current.BotID != owner.BotID || !routeOwned(current) {
		return cli.Binding{}, errors.New("the registered ACP Agent is unavailable")
	}
	cwd, err := canonicalRouteFolder(folder)
	if err != nil {
		return cli.Binding{}, errors.New("the conversation workspace is unavailable")
	}
	key, err := routeBindingKey(def, profile, cwd, preset, state.Generation, r.cfg.UserHome)
	if err != nil {
		return cli.Binding{}, err
	}
	if state.Record.ACPProfileKey != "" && state.Record.ACPProfileKey != key {
		return cli.Binding{}, errors.New("the Agent, permissions or workspace changed; choose a route to start a fresh session")
	}
	route, model := splitRef(profile.Model)
	return cli.Binding{Route: route, Model: model, Effort: profile.Effort, Preset: preset, Cwd: cwd,
		Instructions: r.local.instructions(state.SessionID), StrictACP: true, ACPProfileKey: key, Record: state.Record}, nil
}

// beforeACPPrompt commits the binding and the dispatch boundary in one SQLite
// transaction. A candidate has authority to send only after the commit returns.
func (r *Runtime) beforeACPPrompt(ctx context.Context, id string, turn int64, record cli.Record) error {
	attempt, ok := ctx.Value(routeAttemptKey{}).(*routeAttempt)
	if !ok || attempt.state.SessionID != id || attempt.state.Turn != turn || attempt.armed ||
		record.NativeID == "" || record.ACPProfileKey != attempt.binding.ACPProfileKey {
		return errors.New("the ACP prompt has no matching route authorization")
	}
	origin := r.engine.CurrentOrigin(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, folder, preset := r.agentRouteSnapshot(r.st, id, origin)
	bot := r.st.bot(owner.BotID)
	c := routingConfigOf(bot)
	if owner != attempt.owner || c.Mode != "auto" || c.Revision != attempt.state.Revision || sandboxBound(bot) {
		return errors.New("the Bot's routing or execution environment changed during setup")
	}
	def, eligible := canRouteAgent(r.st, attempt.profile.Model)
	cwd, err := canonicalRouteFolder(folder)
	if !eligible || err != nil {
		return errors.New("the Agent or workspace changed during setup")
	}
	key, err := routeBindingKey(def, attempt.profile, cwd, preset, attempt.state.Generation, r.cfg.UserHome)
	if err != nil || key != attempt.binding.ACPProfileKey {
		return errors.New("the Agent binding or permission changed during setup")
	}
	state := attempt.state
	state.ProfileID, state.Name, state.Model = attempt.profile.ID, attempt.profile.Name, attempt.profile.Model
	state.Status, state.Reason, state.Record = "running", "", record
	state.Attempted = append(state.Attempted, routeCandidate{ProfileID: state.ProfileID, Name: state.Name, Status: "selected"})
	err = r.transact(func(t *btx) {
		turnID := agentRouteTurnID(id, turn)
		if t.get(agentRouteTurns, turnID) != nil {
			throw(errors.New("the ACP prompt may already have been dispatched"))
		}
		current := t.get(agentRouteCollection, id)
		generation, _ := integer(current["generation"])
		if current != nil && generation != state.Generation {
			throw(errors.New("the conversation's Agent binding changed"))
		}
		t.put(agentRouteTurns, object{"id": turnID, "sessionId": id, "botId": owner.BotID,
			"turn": turn, "profileId": state.ProfileID, "model": state.Model, "generation": state.Generation,
			"revision": state.Revision, "source": state.Source, "at": r.now(), "status": "running",
			"promptArmed": true, "attempted": state.Attempted})
		t.put(agentRouteCollection, parseObject(string(mustJSON(state))))
	})
	if err == nil {
		attempt.armed, attempt.state = true, state
		r.liveChanged()
	}
	return err
}

func (r *Runtime) saveAgentRouteOutcome(state conversationRoute, armed bool) error {
	err := r.transact(func(t *btx) {
		t.put(agentRouteCollection, parseObject(string(mustJSON(state))))
		id := agentRouteTurnID(state.SessionID, state.Turn)
		if armed {
			t.update(agentRouteTurns, id, object{"status": state.Status, "reason": state.Reason, "finishedAt": r.now()})
		} else {
			if t.get(agentRouteTurns, id) != nil {
				throw(errors.New("the turn already has a durable dispatch decision"))
			}
			t.put(agentRouteTurns, object{"id": id, "sessionId": state.SessionID, "turn": state.Turn, "botId": state.BotID,
				"generation": state.Generation, "revision": state.Revision, "source": state.Source, "status": state.Status,
				"reason": state.Reason, "attempted": state.Attempted, "promptArmed": false, "finishedAt": r.now()})
		}
	})
	if err == nil {
		r.liveChanged()
	}
	return err
}

func (r *Runtime) runAgentRoute(ctx context.Context, step *turns.Step) (turns.StepEnd, error, bool) {
	owner, config, sandbox := r.routeSettings(step.SessionID)
	if !routeOwned(owner) {
		return 0, nil, false
	}
	state, err := r.readAgentRoute(ctx, step.SessionID)
	if err != nil {
		return 0, err, true
	}
	if state.Status == "running" && state.Turn == step.Turn && step.Number > 1 && config.Mode == "auto" && !sandbox {
		profile, ok := config.profile(state.ProfileID)
		if !ok || state.Revision != config.Revision {
			return 0, routingFailure("AGENT_ROUTE_NEEDS_RECOVERY", "The Agent profile changed during the task."), true
		}
		binding, err := r.candidateBinding(owner, state, profile)
		if err != nil {
			return 0, err, true
		}
		attempt := &routeAttempt{state: state, owner: owner, profile: profile, binding: binding, armed: true}
		end, err := r.local.exec.StepBound(context.WithValue(ctx, routeAttemptKey{}, attempt), step, binding)
		return r.completeAgentRoute(ctx, attempt.state, end, err)
	}
	if state.Status == "running" || state.Status == "needs-recovery" {
		err := step.AppendInput(ctx)
		if err == nil {
			err = routingFailure("AGENT_ROUTE_NEEDS_RECOVERY", "The previous Agent may have executed this task. Check the result and choose an Agent route to recover.")
		}
		return 0, err, true
	}
	if config.Mode != "auto" {
		return 0, nil, false
	}
	if sandbox || step.Number != 1 || r.agentPromptMayHaveRun(step.SessionID, step.Turn) {
		return 0, routingFailure("AGENT_ROUTE_UNAVAILABLE", "Automatic Agent routing is unavailable for this step."), true
	}
	// Record the admitted input first so the engine has its actual origin and
	// work permissions before a candidate is launched.
	if err := step.AppendInput(ctx); err != nil {
		return 0, err, true
	}
	state.BotID, state.Revision, state.Turn = owner.BotID, config.Revision, step.Turn
	state.Source, state.Attempted = agentRoutingSource(owner, step.Messages), nil
	ids := config.candidates(state.Source)
	if profileID := firstString(state.Pinned, state.ProfileID); profileID != "" {
		ids = []string{profileID}
	}
	var failure error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return 0, err, true
		}
		profile, ok := config.profile(id)
		if !ok {
			failure = errors.New("the bound Agent profile was removed; choose a new route")
			break
		}
		binding, err := r.candidateBinding(owner, state, profile)
		if err != nil {
			failure = err
			state.Attempted = append(state.Attempted, routeCandidate{ProfileID: id, Name: profile.Name, Status: "unavailable", Reason: err.Error()})
			continue
		}
		attempt := &routeAttempt{state: state, owner: owner, profile: profile, binding: binding}
		end, err := r.local.exec.StepBound(context.WithValue(ctx, routeAttemptKey{}, attempt), step, binding)
		if attempt.armed {
			return r.completeAgentRoute(ctx, attempt.state, end, err)
		}
		failure = errors.New("the Agent could not prepare a qualified ACP session")
		state.Attempted = append(state.Attempted, routeCandidate{ProfileID: id, Name: profile.Name, Status: "unavailable", Reason: failure.Error()})
		if cli.ACPPreparationFailed(err) {
			continue
		}
		if r.agentPromptMayHaveRun(step.SessionID, step.Turn) {
			return 0, routingFailure("AGENT_ROUTE_NEEDS_RECOVERY", "Godbot could not confirm whether this task was dispatched."), true
		}
		break
	}
	if failure == nil {
		failure = errors.New("this route has no eligible ACP profiles")
	}
	state.Status, state.Reason = "blocked", failure.Error()
	if err := r.saveAgentRouteOutcome(state, false); err != nil {
		return 0, err, true
	}
	return 0, routingFailure("AGENT_ROUTE_UNAVAILABLE", state.Reason), true
}

func (r *Runtime) completeAgentRoute(ctx context.Context, state conversationRoute, end turns.StepEnd, err error) (turns.StepEnd, error, bool) {
	if end == turns.StepContinue && err == nil && ctx.Err() == nil {
		return end, nil, true
	}
	state.Status, state.Reason = "completed", ""
	if err != nil || ctx.Err() != nil {
		state.Status, state.Reason = "needs-recovery", "The task prompt may have been received. Check what the Agent did before continuing."
	}
	if saveErr := r.saveAgentRouteOutcome(state, true); saveErr != nil && err == nil {
		err = saveErr
	}
	return end, err, true
}

// closeInterruptedAgentRoute handles a cancelled turn that never got to run its
// next ACP step, including a turn left between a tool batch and the continuation.
func (r *Runtime) closeInterruptedAgentRoute(sessionID string, turn int64) {
	if r.local != nil {
		r.local.exec.EndACPTurn(sessionID, turn, errors.New("the Godbot turn ended"))
	}
	state, err := r.readAgentRoute(r.ctx, sessionID)
	if err != nil || state.Status != "running" || state.Turn != turn {
		return
	}
	state.Status, state.Reason = "needs-recovery", "The Agent turn ended before Godbot confirmed the result."
	if err := r.saveAgentRouteOutcome(state, true); err != nil {
		r.warn("godbot: recording the interrupted Agent route: %v", err)
	}
}

// instructions is shared with the existing fixed local dispatcher so an Auto
// route runs with the Bot's identity, context and policy.
func (l *localAgents) instructions(sessionID string) string {
	r := l.r
	var text string
	if persona, ok := (prompts{r}).Persona(sessionID); ok {
		text = agent.BotPrompt(persona)
	}
	if section := r.memory.sectionContext(sessionID); section != "" {
		if text == "" {
			return section
		}
		text += "\n\n" + section
	}
	return text
}

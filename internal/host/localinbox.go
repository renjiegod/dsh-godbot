// The Bot inbox on local agent CLIs adapted from Godbot 0.2.71
// src/host/team-runtime/local-agents.js (nativeInboxBusy, isCodexInboxRoute,
// refreshInboxEfforts, codexInboxTarget, readCodexInboxDelivery) and
// core/local-agents/adapter.js (inboxTarget). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

var _ turns.NativeInbox = routedExecutor{}

// codexRoute is the route whose CLI names the turn it reads a delivery in and keeps
// a history the inbox reads receipts from.
const codexRoute = "local-codex-cli"

// NativeInboxRoute reports the Codex route (isCodexInboxRoute).
func (x routedExecutor) NativeInboxRoute(provider string) bool { return provider == codexRoute }

// InboxTarget is the live native Codex turn of a Bot's conversation a request can
// steer (codexInboxTarget).
func (x routedExecutor) InboxTarget(sessionID string) (turns.NativeTarget, bool) {
	r := x.r
	if r.local == nil || r.roomOf(sessionID) != "" || r.automaticAgentRoute(sessionID) || !r.localSession(sessionID) {
		return turns.NativeTarget{}, false
	}
	binding, send, ok := r.local.exec.InboxTarget(sessionID)
	if !ok {
		return turns.NativeTarget{}, false
	}
	return turns.NativeTarget{Binding: binding, Send: func(ctx context.Context, text string) (bool, error) {
		err := send(ctx, text)
		return err != nil && cli.DeliveryUnknown(err), err
	}}, true
}

// InboxBusy reports a CLI still finishing a native turn no Godbot turn reads
// (nativeInboxBusy).
func (x routedExecutor) InboxBusy(sessionID string) bool {
	r := x.r
	return r.local != nil && r.localSession(sessionID) && r.local.exec.InboxBusy(sessionID)
}

// InboxReady checks the reasoning effort of a Bot on a local agent against what
// its CLI lists before a delivery is offered (prepareCall, refreshInboxEfforts).
func (x routedExecutor) InboxReady(sessionID string, refresh bool) func(context.Context) error {
	r := x.r
	if r.local == nil || r.automaticAgentRoute(sessionID) || !r.localSession(sessionID) {
		return nil
	}
	var ref, effort string
	r.read(func(st *teamState) {
		if bot := st.bot(st.idx.owners[sessionID].BotID); bot != nil {
			ref, effort = firstString(bot["model"], bot["appliedModel"]), str(bot["effort"])
		}
	})
	route, model := splitRef(ref)
	if effort == "" || model == "" || model == "default" {
		return nil
	}
	return func(ctx context.Context) error {
		if refresh {
			r.local.dropModels(route)
		}
		if failure := r.local.effortRefusal(ctx, route, model, effort); failure != nil {
			return failure
		}
		return nil
	}
}

// ReadInboxDelivery reads a delivery's receipt from the conversation's Codex thread
// (readCodexInboxDelivery): never resuming it, so a live terminal keeps it.
func (x routedExecutor) ReadInboxDelivery(ctx context.Context, sessionID string, native json.RawMessage, id string) (turns.NativeDelivery, bool) {
	r := x.r
	var binding struct {
		Route        string `json:"route"`
		CLISessionID string `json:"cliSessionId"`
		Cwd          string `json:"cwd"`
		TurnID       string `json:"turnId"`
	}
	if r.local == nil || json.Unmarshal(native, &binding) != nil || binding.Route != codexRoute || binding.CLISessionID == "" || binding.Cwd == "" {
		return turns.NativeDelivery{}, false
	}
	def, ok := cli.Lookup(binding.Route, nil)
	if !ok {
		return turns.NativeDelivery{}, false
	}
	engine, err := cli.NewEngine(def, r.local.launch())
	if err != nil {
		return turns.NativeDelivery{}, false
	}
	defer func() { _ = engine.Close(context.Background()) }()
	record, found, err := engine.ReadDelivery(ctx, binding.CLISessionID, binding.Cwd, turns.InboxMarker(id), binding.TurnID)
	if err != nil || !found {
		return turns.NativeDelivery{}, false
	}
	return turns.NativeDelivery{TurnID: record.TurnID, Status: record.Status, Text: record.Text}, true
}

// AllowInboxSteer applies the team's execution policies to a steer
// (governance.allowInboxSteer).
func (x routedExecutor) AllowInboxSteer(sessionID string, running, incoming turns.Origin) bool {
	var rules []tools.Rule
	var botID string
	x.r.read(func(st *teamState) {
		botID = st.idx.owners[sessionID].BotID
		_ = decode(mustJSON(st.fields["executionPolicies"]), &rules)
	})
	return tools.AllowInboxSteer(rules, botID, running, incoming)
}

// dropModels forgets what a CLI listed, so the next look asks it again
// (adapter.dropModelCache).
func (l *localAgents) dropModels(route string) {
	l.mu.Lock()
	delete(l.models, route)
	l.mu.Unlock()
}

// listed reports a route whose CLI's models are known (no probe is needed).
func (l *localAgents) listed(route string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.models[route]
	return ok
}

// effortRefusal is the failure a turn on a local agent meets before the CLI reads
// anything when the Bot's reasoning effort is not one the CLI lists for its model
// (dsh-llm resolveModel): nil when the CLI lists it or lists no efforts.
func (l *localAgents) effortRefusal(ctx context.Context, route, model, effort string) *llm.Failure {
	for _, entry := range l.probeModels(ctx, route) {
		if entry.ID != model || len(entry.Efforts) == 0 {
			continue
		}
		if slices.ContainsFunc(entry.Efforts, func(level cli.Effort) bool { return level.ID == effort }) {
			return nil
		}
		return &llm.Failure{Code: llm.CodeUnsupportedReasoningEffort,
			Message: fmt.Sprintf("provider %q model %q does not support reasoning effort %q", route, model, effort)}
	}
	return nil
}

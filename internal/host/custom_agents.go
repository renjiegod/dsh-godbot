// Custom local agents and the local agent usage page, adapted from Godbot 0.2.71
// src/host/team-runtime/local-agents.js (local-agent-add, -update, -remove,
// localAgentUsageCatalog) and src/host/local-provider-usage.js. See
// THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/team"
)

// customAgents are the ACP agents the user typed in (state.localAgents.custom), in
// the order the page lists them.
func (l *localAgents) customAgents() []cli.CustomAgent {
	var out []cli.CustomAgent
	l.r.read(func(st *teamState) {
		for _, entry := range objects(obj(st.fields["localAgents"])["custom"]) {
			out = append(out, cli.CustomAgent{ID: str(entry["id"]), Name: str(entry["name"]), Command: str(entry["command"]),
				Args: strs(entry["args"])})
		}
	})
	return out
}

// lookup resolves a route to its CLI: a built-in one or a custom ACP agent.
func (l *localAgents) lookup(route string) (cli.Definition, bool) {
	return cli.Lookup(route, l.customAgents())
}

// customView is the custom agents as the page lists them, each with its route.
func (l *localAgents) customView() []any {
	out := []any{}
	for _, agent := range l.customAgents() {
		out = append(out, customAgentEntry(agent))
	}
	return out
}

func customAgentEntry(agent cli.CustomAgent) object {
	args := []any{}
	for _, arg := range agent.Args {
		args = append(args, arg)
	}
	return object{"id": agent.ID, "name": agent.Name, "command": agent.Command, "args": args, "route": cli.CustomPrefix + agent.ID}
}

// argsOf reads the arguments a form sent: a list, or one line split at spaces.
func argsOf(value any) []string {
	if list, ok := value.([]any); ok {
		out := make([]string, 0, len(list))
		for _, arg := range list {
			out = append(out, str(arg))
		}
		return out
	}
	return strings.Split(str(value), " ")
}

// customRefusal is cli.ValidateCustom's reason as the page shows it.
func customRefusal(err error) error {
	text := err.Error()
	return refused(strings.ToUpper(text[:1]) + text[1:])
}

// customEndpoint serves local-agent-add, -update and -remove. A custom agent's
// route keeps its id through every edit; a Bot on it keeps running there.
func (l *localAgents) customEndpoint(ctx context.Context, endpoint string, body map[string]any) (any, error) {
	switch endpoint {
	case "local-agent-add":
		clean, err := cli.ValidateCustom(str(body["name"]), str(body["command"]), argsOf(body["args"]))
		if err != nil {
			return nil, customRefusal(err)
		}
		if !strings.ContainsAny(clean.Command, `/\`) && cli.FindExecutable(clean.Command) == "" {
			return nil, refused("No program named " + clean.Command + " was found")
		}
		var added cli.CustomAgent
		err = l.r.change(ctx, func(st *teamState) error {
			local := st.objectField("localAgents")
			list := objects(local["custom"])
			id := "agent-" + strconv.FormatInt(l.r.cfg.Now().UnixMilli(), 36)
			for n := 1; slices.ContainsFunc(list, func(entry object) bool { return str(entry["id"]) == id }); n++ {
				id = "agent-" + strconv.FormatInt(l.r.cfg.Now().UnixMilli()+int64(n), 36)
			}
			added = clean
			added.ID = id
			entry := customAgentEntry(added)
			delete(entry, "route")
			custom := make([]any, 0, len(list)+1)
			for _, row := range list {
				custom = append(custom, row)
			}
			local["custom"] = append(custom, entry)
			st.touch("localAgents")
			return nil
		})
		if err != nil {
			return nil, err
		}
		return customAgentEntry(added), nil
	case "local-agent-update":
		id := str(body["id"])
		var updated cli.CustomAgent
		err := l.r.change(ctx, func(st *teamState) error {
			local := st.objectField("localAgents")
			for _, entry := range objects(local["custom"]) {
				if str(entry["id"]) != id {
					continue
				}
				name, command, args := str(entry["name"]), str(entry["command"]), strs(entry["args"])
				if value, ok := body["name"]; ok && value != nil {
					name = str(value)
				}
				if value, ok := body["command"]; ok && value != nil {
					command = str(value)
				}
				if value, ok := body["args"]; ok && value != nil {
					args = argsOf(value)
				}
				clean, err := cli.ValidateCustom(name, command, args)
				if err != nil {
					return customRefusal(err)
				}
				clean.ID = id
				updated = clean
				fresh := customAgentEntry(clean)
				entry["name"], entry["command"], entry["args"] = fresh["name"], fresh["command"], fresh["args"]
				st.touch("localAgents")
				return nil
			}
			return refused("Unknown agent")
		})
		if err != nil {
			return nil, err
		}
		l.dropModels(cli.CustomPrefix + id)
		return customAgentEntry(updated), nil
	case "local-agent-remove":
		id := str(body["id"])
		err := l.r.change(ctx, func(st *teamState) error {
			local := st.objectField("localAgents")
			list := objects(local["custom"])
			at := slices.IndexFunc(list, func(entry object) bool { return str(entry["id"]) == id })
			if at < 0 {
				return refused("Unknown agent")
			}
			custom := make([]any, 0, len(list)-1)
			for i, row := range list {
				if i != at {
					custom = append(custom, row)
				}
			}
			local["custom"] = custom
			st.touch("localAgents")
			return nil
		})
		if err != nil {
			return nil, err
		}
		l.dropModels(cli.CustomPrefix + id)
		return l.customView(), nil
	}
	return nil, refused("Unknown endpoint " + endpoint)
}

// usageCatalog is every local agent the usage page lists (localAgentUsageCatalog):
// each built-in CLI, installed when found, then the custom agents, installed when
// their command resolves.
func (l *localAgents) usageCatalog() []team.LocalAgent {
	l.scan()
	l.mu.Lock()
	out := []team.LocalAgent{}
	for _, def := range cli.Builtin() {
		out = append(out, team.LocalAgent{Route: def.Route(), Name: def.Name, Installed: l.found[def.Route()] != nil})
	}
	l.mu.Unlock()
	for _, agent := range l.customAgents() {
		out = append(out, team.LocalAgent{Route: cli.CustomPrefix + agent.ID, Name: agent.Name, Installed: cli.FindExecutable(agent.Command) != ""})
	}
	return out
}

// usage answers local-agent-usage for the profile owner: the page's whole view, or
// one Bot's own calls with the agent it runs on now.
func (l *localAgents) usage(ctx context.Context, caller team.Caller, body map[string]any) team.Reply {
	if !caller.IsOwner() {
		return team.Failure("bot/refused", "Local agent usage is available to the profile owner.")
	}
	request := team.LocalUsageRequest{Agents: l.usageCatalog(), Accounts: map[string][]any{}, RefreshHistory: body["refreshHistory"] == true}
	catalog, err := l.providerAccounts(ctx)
	if err != nil {
		return reply(nil, err)
	}
	for _, row := range objects(catalog["providers"]) {
		for _, entry := range accountKinds {
			if entry.kind == str(row["kind"]) {
				request.Accounts[entry.route] = objectsAny(row["accounts"])
			}
		}
	}
	if value, ok := body["botId"]; ok && value != nil {
		id, valid := value.(string)
		if !valid || id == "" {
			return team.Failure("bot/invalid", "Unknown Bot")
		}
		request.BotID = id
		l.r.read(func(st *teamState) {
			if bot := st.bot(id); bot != nil {
				if ref := firstString(bot["model"], bot["appliedModel"]); isLocalRef(ref) {
					request.Badge, _ = splitRef(ref)
				}
			}
		})
	}
	if l.r.teamService == nil {
		return team.Failure("bot/unavailable", "Local agent usage is not available yet.")
	}
	return l.r.teamService.LocalAgentUsage(ctx, request)
}

// usageJournal is the owner-only local-provider-usage dispatch action.
func (l *localAgents) usageJournal(ctx context.Context, refresh bool) team.Reply {
	if l.r.teamService == nil {
		return team.Failure("bot/unavailable", "Local agent usage is not available yet.")
	}
	return l.r.teamService.LocalAgentUsage(ctx, team.LocalUsageRequest{JournalOnly: true, RefreshHistory: refresh})
}

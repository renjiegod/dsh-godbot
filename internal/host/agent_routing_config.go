package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/turns"
)

const maxRoutingProfiles = 12

type agentRoutingConfig struct {
	Mode              string         `json:"mode"`
	Revision          int64          `json:"revision"`
	Profiles          []agentProfile `json:"profiles"`
	Rules             []agentRule    `json:"rules"`
	DefaultCandidates []string       `json:"defaultCandidates"`
}

type agentProfile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

type agentRule struct {
	Source     string   `json:"source"`
	Candidates []string `json:"candidates"`
}

var agentRoutingSources = []string{"chat", "inbox", "group", "goal", "automation", "work"}
var profileIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

func routingConfigOf(bot object) agentRoutingConfig {
	config := agentRoutingConfig{Mode: "fixed"}
	if raw := bot["agentRouting"]; raw != nil {
		if decode(mustJSON(raw), &config) != nil {
			return agentRoutingConfig{Mode: "fixed"}
		}
	}
	return config
}

func (c agentRoutingConfig) profile(id string) (agentProfile, bool) {
	at := slices.IndexFunc(c.Profiles, func(profile agentProfile) bool { return profile.ID == id })
	if at < 0 {
		return agentProfile{}, false
	}
	return c.Profiles[at], true
}

func (c agentRoutingConfig) candidates(source string) []string {
	for _, rule := range c.Rules {
		if rule.Source == source {
			return rule.Candidates
		}
	}
	return c.DefaultCandidates
}

func cleanRoutingConfig(raw any) (*agentRoutingConfig, error) {
	revision, ok := integer(obj(raw)["revision"])
	if !ok || revision < 0 || revision >= 9007199254740991 {
		return nil, invalid("An agent routing configuration needs its current revision")
	}
	var c agentRoutingConfig
	if decode(mustJSON(raw), &c) != nil || (c.Mode != "fixed" && c.Mode != "auto") {
		return nil, invalid("Choose fixed or automatic Agent routing")
	}
	if len(c.Profiles) > maxRoutingProfiles || len(c.Rules) > maxRoutingProfiles {
		return nil, invalid("Choose at most twelve Agent profiles and twelve routing rules")
	}
	ids := map[string]bool{}
	for i := range c.Profiles {
		p := &c.Profiles[i]
		p.Name = strings.TrimSpace(p.Name)
		route, model := splitRef(p.Model)
		if !profileIDPattern.MatchString(p.ID) || ids[p.ID] || p.Name == "" || utf8.RuneCountInString(p.Name) > 80 ||
			!strings.HasPrefix(route, cli.RoutePrefix) || model == "" || utf8.RuneCountInString(p.Model) > 240 ||
			strings.TrimSpace(p.Model) != p.Model || strings.ContainsAny(p.Model+p.Name+p.Effort, "\x00\r\n") ||
			utf8.RuneCountInString(p.Effort) > 80 || strings.TrimSpace(p.Effort) != p.Effort {
			return nil, invalid("Give each local ACP profile a distinct ID, name and model")
		}
		ids[p.ID] = true
	}
	check := func(items []string) bool {
		seen := map[string]bool{}
		for _, id := range items {
			if !ids[id] || seen[id] {
				return false
			}
			seen[id] = true
		}
		return true
	}
	sources := map[string]bool{}
	for _, rule := range c.Rules {
		if !slices.Contains(agentRoutingSources, rule.Source) || sources[rule.Source] ||
			len(rule.Candidates) == 0 || !check(rule.Candidates) {
			return nil, invalid("Each routing rule needs a distinct source and an ordered list of profiles")
		}
		sources[rule.Source] = true
	}
	if !check(c.DefaultCandidates) || (c.Mode == "auto" && len(c.DefaultCandidates) == 0) {
		return nil, invalid("Choose distinct default profiles for automatic routing")
	}
	c.Profiles = nonNilRouting(c.Profiles)
	c.Rules = nonNilRouting(c.Rules)
	c.DefaultCandidates = nonNilRouting(c.DefaultCandidates)
	return &c, nil
}

func nonNilRouting[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func customAgentDefinitions(st *teamState) []cli.CustomAgent {
	var out []cli.CustomAgent
	for _, entry := range objects(obj(st.fields["localAgents"])["custom"]) {
		out = append(out, cli.CustomAgent{ID: str(entry["id"]), Name: str(entry["name"]), Command: str(entry["command"]),
			Args: strs(entry["args"])})
	}
	return out
}

func canRouteAgent(st *teamState, ref string) (cli.Definition, bool) {
	route, model := splitRef(ref)
	def, found := cli.Lookup(route, customAgentDefinitions(st))
	return def, found && def.Kind == cli.KindACP && model != ""
}

func saveRoutingConfig(st *teamState, bot object, config *agentRoutingConfig) error {
	if routingConfigOf(bot).Revision != config.Revision {
		return refusal{"bot/stale", "Agent routing changed. Refresh the Bot and try again."}
	}
	if config.Mode == "auto" {
		if sandboxBound(bot) {
			return refused("This Bot uses a sandbox account. Choose fixed Agent routing for this execution environment.")
		}
		for _, profile := range config.Profiles {
			if _, eligible := canRouteAgent(st, profile.Model); !eligible {
				return refused("Use a registered local ACP agent for " + profile.Name)
			}
		}
	}
	config.Revision++
	bot["agentRouting"] = parseObject(string(mustJSON(config)))
	delete(bot, "agentRoutingDraft")
	delete(bot, "agentRoutingMigration")
	return nil
}

// migrateAgentRouting keeps legacy policy and history readable while providing
// an inactive draft for the routes that can use the new ACP dispatch path.
func (r *Runtime) migrateAgentRouting(ctx context.Context) error {
	backups := map[string]string{}
	for _, policy := range r.records(policyCollection) {
		backup := obj(policy["backup"])
		provider, model := str(backup["provider"]), str(backup["model"])
		if provider != "" && model != "" {
			backups[str(policy["id"])] = provider + "/" + model
		}
	}
	return r.change(ctx, func(st *teamState) error {
		for _, bot := range st.all("bots") {
			id := str(bot["id"])
			old, backup := obj(bot["failover"]), backups[id]
			if bot["agentRouting"] != nil || bot["agentRoutingMigration"] != nil || (old == nil && backup == "") {
				continue
			}
			warnings := []string{}
			addWarning := func(code string) {
				if !slices.Contains(warnings, code) {
					warnings = append(warnings, code)
				}
			}
			if len(strs(old["bots"])) > 0 {
				addWarning("backup-bots")
			}
			if len(strs(old["triggers"])) > 0 || old["timeoutSeconds"] != nil {
				addWarning("trigger-policy")
			}
			draft := agentRoutingConfig{Mode: "fixed", Profiles: []agentProfile{}, Rules: []agentRule{}, DefaultCandidates: []string{}}
			refs := append([]string{firstString(bot["model"], bot["appliedModel"])}, strs(old["agents"])...)
			if backup != "" {
				addWarning("quota-backup")
				refs = append(refs, backup)
			}
			seen := map[string]bool{}
			for _, ref := range refs {
				if seen[ref] || ref == "" {
					continue
				}
				seen[ref] = true
				def, eligible := canRouteAgent(st, ref)
				if !eligible || sandboxBound(bot) {
					addWarning("unqualified-candidates")
					continue
				}
				sum := sha256.Sum256([]byte(ref))
				id := "migrated-" + hex.EncodeToString(sum[:8])
				draft.Profiles = append(draft.Profiles, agentProfile{ID: id, Name: def.Name, Model: ref})
				draft.DefaultCandidates = append(draft.DefaultCandidates, id)
			}
			if len(draft.Profiles) > 0 {
				bot["agentRoutingDraft"] = parseObject(string(mustJSON(draft)))
			}
			bot["agentRoutingMigration"] = warnings
			st.touchEntity("bots", id)
		}
		return nil
	})
}

func agentRoutingSource(owner turns.Owner, messages []turns.Message) string {
	for _, message := range messages {
		var src turns.Source
		if decode(message.Source, &src) != nil {
			continue
		}
		switch {
		case src.GoalID != "" || src.Role == turns.BotGoalRole:
			return "goal"
		case src.Kind == turns.KindSchedule:
			return "automation"
		case src.Kind == turns.KindUser:
			if owner.Kind == turns.GroupMember {
				return "group"
			}
			return "chat"
		case src.WorkItemID != "" || src.Work != "" || src.WorkIntent == "delegate":
			return "work"
		case owner.Kind == turns.GroupMember || src.RoomID != "":
			return "group"
		case src.Kind == turns.KindBot && src.ExchangeID != "":
			return "inbox"
		}
	}
	if owner.Kind == turns.GroupMember {
		return "group"
	}
	return "chat"
}

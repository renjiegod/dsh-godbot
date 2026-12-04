package team

import "strings"

// Display names from the frozen local-agent registry. A route stored on a Bot
// remains displayable while its executable is absent or a driver is offline.
var nativeNames = map[string]string{
	"local-devin-cli": "Devin CLI", "local-claude-code": "Claude Code", "local-codex-cli": "Codex CLI",
	"local-cursor-cli": "Cursor CLI", "local-copilot-cli": "GitHub Copilot", "local-gemini-cli": "Gemini CLI",
	"local-antigravity": "Antigravity", "local-opencode": "OpenCode", "local-cline": "Cline", "local-kilo": "Kilo CLI",
	"local-goose": "Goose", "local-grok-cli": "Grok CLI", "local-kimi-cli": "Kimi CLI", "local-qwen-code": "Qwen Code",
	"local-codebuddy": "CodeBuddy Code", "local-qoder": "Qoder CLI", "local-minimax-code": "MiniMax Code",
	"local-glm-cli": "GLM Agent", "local-kiro-cli": "Kiro CLI", "local-factory-droid": "Factory Droid",
	"local-auggie": "Auggie CLI", "local-mistral-vibe": "Mistral Vibe", "local-junie": "Junie", "local-iflow": "iFlow CLI",
}

type nativeRoute struct {
	id, name string
	models   []any
	seen     map[string]bool
}

func (v *readView) nativeCatalog() []*nativeRoute {
	ws := v.workspace()
	stored := obj(ws.fields["localAgents"])
	routes := []*nativeRoute{}
	byRoute := map[string]*nativeRoute{}
	register := func(id, name string) {
		if id != "" && name != "" && byRoute[id] == nil {
			entry := &nativeRoute{id: id, name: name, models: []any{}, seen: map[string]bool{}}
			byRoute[id] = entry
			routes = append(routes, entry)
		}
	}
	for _, agent := range objects(stored["detected"]) {
		id := str(agent["route"])
		register(id, firstString(agent["name"], nativeNames[id]))
	}
	for _, agent := range objects(stored["custom"]) {
		if id := str(agent["id"]); id != "" {
			register("local-acp-"+id, str(agent["name"]))
		}
	}
	var used []string
	for _, bot := range ws.all("bots") {
		refs := append([]string{str(bot["model"]), str(bot["appliedModel"])}, stringsOf(obj(bot["failover"])["agents"])...)
		for _, profile := range objects(obj(bot["agentRouting"])["profiles"]) {
			refs = append(refs, str(profile["model"]))
		}
		for _, ref := range refs {
			id, model, ok := strings.Cut(ref, "/")
			if !ok || model == "" {
				continue
			}
			name := nativeNames[id]
			if name == "" && strings.HasPrefix(id, "local-acp-") {
				name = id
			}
			register(id, name)
			if byRoute[id] != nil {
				used = append(used, ref)
			}
		}
	}
	for _, route := range routes {
		catalog := nonNull(obj(stored["models"])[route.id], obj(stored["catalogs"])[route.id])
		known := map[string]object{}
		for _, model := range objects(catalog) {
			if id := str(model["id"]); id != "" {
				known[id] = model
			}
		}
		base := known["default"]
		if base == nil {
			base = object{"id": "default", "name": "CLI default"}
		}
		route.addModel(base)
		for _, model := range objects(catalog) {
			route.addModel(model)
		}
	}
	for _, ref := range used {
		id, model, _ := strings.Cut(ref, "/")
		byRoute[id].addModel(object{"id": model, "name": model})
	}
	return routes
}

func (r *nativeRoute) addModel(row object) {
	if id := str(row["id"]); id != "" && !r.seen[id] {
		r.seen[id] = true
		r.models = append(r.models, row)
	}
}

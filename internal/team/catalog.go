package team

import (
	"slices"
	"sort"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/tools"
)

var protocols = []string{"openai-completions", "openai-responses", "anthropic-messages", "google-generative-ai"}

var deepSeekDefaults = []any{
	object{"id": "deepseek-flash", "name": "DeepSeek-V4.1-Flash", "inputModalities": []string{"text", "image"}},
	object{"id": "deepseek-v4-pro", "name": "DeepSeek-V4-Pro", "inputModalities": []string{"text"},
		"description": "Stronger agentic coding, knowledge, and difficult reasoning; suited to complex or quality-critical tasks at higher cost."},
}

var builtinProviders = strings.Fields(`amazon-bedrock ant-ling anthropic azure baseten cerebras cloudflare-ai-gateway cloudflare-workers-ai
deepseek fireworks github-copilot google google-vertex groq huggingface kimi-coding meta minimax minimax-cn mistral moonshotai moonshotai-cn
nvidia openai openai-codex opencode opencode-go openrouter qwen-token-plan qwen-token-plan-cn qwen-token-plan-individual
qwen-token-plan-individual-cn radius together vercel-ai-gateway xai xiaomi xiaomi-token-plan-ams xiaomi-token-plan-cn xiaomi-token-plan-sgp zai zai-coding-cn`)

func (v *readView) modelConfig(id string) object {
	row := first(v.jsonRows("SELECT data FROM model_config WHERE id = ?", id))
	if data := obj(row["config"]); data != nil {
		return data
	}
	return row
}

func (v *readView) catalog() ([]object, string) {
	models := []object{}
	seen := make(map[string]bool)
	add := func(provider, name string, list []any, missingKey bool) {
		for _, entry := range list {
			row := obj(entry)
			id := firstString(row["id"], entry)
			if id == "" || seen[provider+"/"+id] {
				continue
			}
			ref := provider + "/" + id
			seen[ref] = true
			value := selectKeys(row, "description", "reasoning", "options")
			value["id"], value["ref"], value["name"] = id, ref, firstString(row["name"], id)
			value["provider"], value["providerName"] = provider, name
			if input := nonNull(row["input"], row["inputModalities"]); input != nil {
				value["input"] = input
			}
			if missingKey {
				value["needsKey"] = true
			}
			if levels := obj(row["reasoningEfforts"]); value["reasoning"] == nil && len(levels) > 0 {
				value["reasoning"] = reasoningLevels(levels, str(row["defaultEffort"]))
			}
			models = append(models, value)
		}
	}
	deepseek := v.modelConfig("llm-deepseek")
	configured := array(deepseek["models"])
	if configured == nil {
		configured = deepSeekDefaults
	}
	add("deepseek-official", "DeepSeek", configured, !v.keyConfigured(providerKey("deepseek-official", deepseek)))
	// The frozen model list includes resolved effort metadata for models a Bot
	// uses. An unused model's picker can request the metadata on demand.
	used := make(map[string]bool)
	for _, bot := range v.workspace().all("bots") {
		used[str(bot["model"])] = true
		used[str(bot["appliedModel"])] = true
	}
	for _, model := range models {
		if model["reasoning"] == nil && used[str(model["ref"])] {
			model["reasoning"] = deepSeekModelReasoning(deepseek)
		}
	}
	providers := obj(v.modelConfig("llm-pi-ai")["providers"])
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		profile := obj(providers[name])
		key := providerKey(name, profile)
		add(name, firstString(profile["displayName"], name), array(profile["models"]), key != "" && !v.keyConfigured(key))
	}
	for _, route := range v.nativeCatalog() {
		add(route.id, route.name, route.models, false)
	}
	for _, remote := range objects(v.workspace().fields["remoteAgents"]) {
		if id, name := str(remote["id"]), str(remote["name"]); id != "" && name != "" {
			add("ag-ui-"+id, name, []any{object{"id": "default", "name": name, "inputModalities": []string{"text"}}}, false)
		}
	}
	stored := v.setting("model-catalog")
	for _, model := range objects(stored["models"]) {
		ref := str(model["ref"])
		if ref != "" && !seen[ref] {
			models = append(models, model)
			seen[ref] = true
		}
	}
	preset := v.modelConfig("agent-default-model")
	ref := firstString(stored["default"], preset["ref"])
	if ref == "" && str(preset["model"]) != "" {
		if provider := str(preset["provider"]); provider != "" {
			ref = provider + "/" + str(preset["model"])
		} else {
			ref = str(preset["model"])
		}
	}
	if ref == "" && len(models) > 0 {
		ref = str(models[0]["ref"])
	}
	return models, ref
}

// Preserve the frozen field order in the JSON forming modelsKey.
type catalogReasoning struct {
	Efforts       []llm.EffortLevel `json:"efforts"`
	DefaultEffort string            `json:"defaultEffort"`
}

func deepSeekModelReasoning(config object) catalogReasoning {
	levels, fallback := llm.DeepSeekReasoning(llm.Config{
		Thinking: str(config["thinking"]), ReasoningEffort: str(config["reasoningEffort"]),
	})
	return catalogReasoning{Efforts: levels, DefaultEffort: fallback}
}

func reasoningLevels(levels object, defaultEffort string) object {
	order := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	keys := make([]string, 0, len(levels))
	for key := range levels {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := slices.Index(order, keys[i]), slices.Index(order, keys[j])
		if a == b {
			return keys[i] < keys[j]
		}
		return (a+len(order)+1)%(len(order)+1) < (b+len(order)+1)%(len(order)+1)
	})
	items := []object{}
	for _, key := range keys {
		items = append(items, object{"id": key, "enabled": key != "off"})
	}
	out := object{"efforts": items}
	if defaultEffort != "" {
		out["defaultEffort"] = defaultEffort
	}
	return out
}

func efforts(v *readView, ref string) Reply {
	models, _ := v.catalog()
	for _, entry := range models {
		if str(entry["ref"]) != ref {
			continue
		}
		out := clone(obj(entry["reasoning"]))
		if out["efforts"] == nil {
			out["efforts"] = []any{}
			if str(entry["provider"]) == "deepseek-official" {
				reasoning, ok := entry["reasoning"].(catalogReasoning)
				if !ok {
					reasoning = deepSeekModelReasoning(v.modelConfig("llm-deepseek"))
				}
				out["efforts"], out["defaultEffort"] = reasoning.Efforts, reasoning.DefaultEffort
			}
		}
		if entry["options"] != nil {
			out["options"] = entry["options"]
		}
		return Success(out)
	}
	return Success(object{"efforts": []any{}})
}

func permissionView(v *readView) any {
	config := v.modelConfig("permission")
	presets := obj(config["presets"])
	keys := []string{"read-only", "workspace-write", "danger-full-access"}
	for key := range presets {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	items := []object{}
	for _, key := range keys {
		if len(presets) > 0 && presets[key] == nil {
			continue
		}
		items = append(items, object{"name": firstString(obj(presets[key])["name"], key), "value": key})
	}
	return object{"defaultPreset": tools.ProfileDefaultPreset(str(config["defaultPreset"])), "options": items}
}

func providerKey(id string, config object) string {
	ref := firstString(config["apiKeyRef"], config["apiKeyEnv"], config["keyRef"])
	if id == "deepseek-official" && ref == "" {
		return "DEEPSEEK_API_KEY"
	}
	return ref
}

func (v *readView) keyConfigured(ref string) bool {
	if ref == "" {
		return false
	}
	if v.keyPresent != nil && v.keyPresent(ref) {
		return true
	}
	return len(v.rowMap(v.db, "SELECT 1 FROM credential_refs WHERE ref=?", ref)) != 0
}

// providersView lists the configured routes. On a writable host the routes the
// profile's own configuration declares (every llm-pi-ai route, which the import
// took from the user's cordis.patch.yml) can be removed, and listed again when
// they name an endpoint whose models can be read.
func providersView(v *readView, writable bool) object {
	configs := obj(v.modelConfig("llm-pi-ai")["providers"])
	models, _ := v.catalog()
	providers := []object{}
	byID := map[string]object{}
	for _, model := range models {
		id := str(model["provider"])
		row := byID[id]
		if row == nil {
			config := obj(configs[id])
			declared := array(config["models"])
			custom := config != nil
			switch {
			case id == "deepseek-official":
				config = v.modelConfig("llm-deepseek")
				declared = array(config["models"])
				if declared == nil {
					declared = deepSeekDefaults
				}
			case config == nil:
				// Native routes belong on the local agents page.
				continue
			}
			ref := providerKey(id, config)
			var key any
			if ref != "" {
				key = object{"configured": v.keyConfigured(ref), "writable": true}
			}
			api := firstString(config["api"], "openai-completions")
			editable := writable && custom
			row = object{"id": id, "name": model["providerName"], "models": []object{}, "declaredModels": []object{},
				"refreshable": editable && str(config["baseURL"]) != "" && slices.Contains(protocols[:3], api), "removable": editable,
				"custom": custom, "key": key}
			for _, m := range declared {
				modelID := firstString(obj(m)["id"], m)
				if modelID != "" {
					row["declaredModels"] = append(objects(row["declaredModels"]), object{"id": modelID,
						"name": firstString(obj(m)["name"], modelID), "ref": id + "/" + modelID})
				}
			}
			byID[id] = row
			providers = append(providers, row)
		}
		row["models"] = append(objects(row["models"]), selectKeys(model, "id", "name", "ref"))
	}
	addable := []object{}
	for _, id := range builtinProviders {
		if byID[id] == nil {
			addable = append(addable, object{"id": id, "name": id})
		}
	}
	return object{"available": true, "providers": providers, "addable": addable, "protocols": protocols, "revision": number(v.modelConfig("llm-pi-ai")["revision"])}
}

func localAgents(v *readView) object {
	stored := obj(v.workspace().fields["localAgents"])
	return object{"available": nonNull(stored["available"], true), "custom": nonNull(stored["custom"], []any{}),
		"detected": nonNull(stored["detected"], []any{})}
}

func localAgentModels(v *readView, route string) []object {
	items := []object{}
	for _, entry := range v.nativeCatalog() {
		if entry.id != route {
			continue
		}
		for _, model := range objects(entry.models) {
			row := clone(model)
			row["provider"] = route
			items = append(items, row)
		}
		break
	}
	return items
}

package team

import (
	"slices"
	"sort"
	"strings"
)

var protocols = []string{"openai-completions", "openai-responses", "anthropic-messages"}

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
	add := func(provider, name string, list []any) {
		for _, entry := range list {
			row := obj(entry)
			id := firstString(row["id"], entry)
			if id == "" || seen[provider+"/"+id] {
				continue
			}
			ref := provider + "/" + id
			seen[ref] = true
			value := selectKeys(row, "description", "reasoning", "options", "contextWindow", "maxTokens")
			value["id"], value["ref"], value["name"] = id, ref, firstString(row["name"], id)
			value["provider"], value["providerName"] = provider, name
			value["input"] = nonNull(row["input"], nonNull(row["inputModalities"], []string{"text"}))
			if levels := obj(row["reasoningEfforts"]); value["reasoning"] == nil && len(levels) > 0 {
				value["reasoning"] = reasoningLevels(levels, str(row["defaultEffort"]))
			}
			models = append(models, value)
		}
	}
	if deepseek := v.modelConfig("llm-deepseek"); deepseek != nil {
		add("deepseek-official", "DeepSeek", array(deepseek["models"]))
	}
	providers := obj(v.modelConfig("llm-pi-ai")["providers"])
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		profile := obj(providers[name])
		add(name, firstString(profile["displayName"], name), array(profile["models"]))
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
	return models, ref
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
	if config == nil {
		return nil
	}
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
	return object{"defaultPreset": textOrNil(str(config["defaultPreset"])), "options": items}
}

func providersView(v *readView) object {
	configs := obj(v.modelConfig("llm-pi-ai")["providers"])
	models, _ := v.catalog()
	refs := map[string]bool{}
	for _, ref := range v.rowMap(v.db, "SELECT ref FROM credential_refs ORDER BY ref") {
		refs[str(ref["ref"])] = true
	}
	providers := []object{}
	byID := map[string]object{}
	for _, model := range models {
		id := str(model["provider"])
		row := byID[id]
		if row == nil {
			config := obj(configs[id])
			ref := firstString(config["apiKeyRef"], config["apiKeyEnv"], config["keyRef"])
			if id == "deepseek-official" && ref == "" {
				ref = "DEEPSEEK_API_KEY"
			}
			var key any
			if ref != "" {
				key = object{"configured": refs[ref], "writable": false}
			}
			row = object{"id": id, "name": model["providerName"], "models": []object{}, "declaredModels": []object{},
				"refreshable": false, "removable": false, "custom": config != nil, "key": key}
			if config != nil {
				for _, m := range array(config["models"]) {
					modelID := firstString(obj(m)["id"], m)
					if modelID != "" {
						row["declaredModels"] = append(objects(row["declaredModels"]), object{"id": modelID,
							"name": firstString(obj(m)["name"], modelID), "ref": id + "/" + modelID})
					}
				}
			}
			byID[id] = row
			providers = append(providers, row)
		}
		row["models"] = append(objects(row["models"]), selectKeys(model, "id", "name", "ref"))
	}
	return object{"available": true, "providers": providers, "addable": []any{}, "protocols": protocols, "revision": number(v.modelConfig("llm-pi-ai")["revision"])}
}

func localAgents(v *readView) object {
	stored := obj(v.workspace().fields["localAgents"])
	return object{"available": nonNull(stored["available"], []any{}), "custom": nonNull(stored["custom"], []any{}),
		"detected": nonNull(stored["detected"], []any{})}
}

func localAgentModels(v *readView, route string) []object {
	stored := obj(v.workspace().fields["localAgents"])
	for _, group := range []string{"models", "catalogs"} {
		if rows := obj(stored[group])[route]; rows != nil {
			return objects(rows)
		}
	}
	models, _ := v.catalog()
	out := []object{}
	for _, m := range models {
		if strings.EqualFold(str(m["provider"]), route) {
			out = append(out, selectKeys(m, "id", "name", "provider", "reasoning", "inputModalities"))
		}
	}
	return out
}

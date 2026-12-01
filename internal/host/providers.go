package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/store"
)

// The provider endpoints (core/providers.js) change the model configuration the
// import brought over: the pi-ai routes in model_config llm-pi-ai, and the keys
// they name in the vault. The providers view the client reads back is the read
// path's, over the new configuration.

var routeID = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

const maxProviderModels = 500

// customProtocols are the wire protocols a declared route can speak.
var customProtocols = []string{"openai-completions", "openai-responses", "anthropic-messages"}

// customCompat is CUSTOM_COMPAT: what an unknown OpenAI-compatible endpoint is
// told to send.
var customCompat = map[string]object{
	"openai-completions": {"supportsDeveloperRole": false, "supportsStore": false, "maxTokensField": "max_tokens",
		"requiresReasoningContentOnAssistantMessages": true},
	"openai-responses": {"supportsDeveloperRole": false},
}

// directoryProviders are the providers dsh's directory offers to add (catalog.go
// builtinProviders).
var directoryProviders = strings.Fields(`amazon-bedrock ant-ling anthropic azure baseten cerebras cloudflare-ai-gateway cloudflare-workers-ai
deepseek fireworks github-copilot google google-vertex groq huggingface kimi-coding meta minimax minimax-cn mistral moonshotai moonshotai-cn
nvidia openai openai-codex opencode opencode-go openrouter qwen-token-plan qwen-token-plan-cn qwen-token-plan-individual
qwen-token-plan-individual-cn radius together vercel-ai-gateway xai xiaomi xiaomi-token-plan-ams xiaomi-token-plan-cn xiaomi-token-plan-sgp zai zai-coding-cn`)

// keyRefFor is the reference DSH's Models page derives for a route's key.
func keyRefFor(provider string) string {
	return regexp.MustCompile(`[^A-Z0-9]+`).ReplaceAllString(strings.ToUpper(provider), "_") + "_API_KEY"
}

// checkKey is providers.js checkKey.
func checkKey(value any) (string, error) {
	key, _ := value.(string)
	key = strings.TrimSpace(key)
	switch {
	case key == "":
		return "", invalid("Enter the API key")
	case regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[^=]`).MatchString(key):
		return "", invalid("Paste only the key, not a NAME=value line")
	case len(key) >= 2 && (key[0] == '"' || key[0] == '\'') && key[len(key)-1] == key[0]:
		return "", invalid("Paste the key without quotes")
	case !regexp.MustCompile(`^[\x21-\x7E]+$`).MatchString(key):
		return "", invalid("An API key has no spaces or special characters")
	}
	return key, nil
}

func checkEndpoint(value any) (string, error) {
	text, _ := value.(string)
	text = strings.TrimSpace(text)
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", invalid("Enter the endpoint as an http or https address")
	}
	return text, nil
}

// modelEntry is providers.js modelEntry without the known-catalog fill.
func modelEntry(model any) (object, error) {
	row := obj(model)
	id := strings.TrimSpace(firstString(model, row["id"]))
	if id == "" {
		return nil, invalid("Every model needs an id")
	}
	entry := object{"id": id}
	if name := strings.TrimSpace(str(row["name"])); name != "" {
		entry["name"] = name
	}
	for _, key := range []string{"contextWindow", "maxTokens"} {
		if n, ok := integer(row[key]); ok && n > 0 {
			entry[key] = json.Number(fmt.Sprint(n))
		}
	}
	input := strs(row["inputModalities"])
	if len(input) == 0 {
		input = strs(row["input"])
	}
	if len(input) > 0 {
		entry["input"] = anyList(input)
	}
	return entry, nil
}

// piaiConfig loads the llm-pi-ai section for a change; save writes it back with
// its revision advanced.
type piaiConfig struct {
	row    object // the stored row ({id, config} or the config itself)
	config object
}

func (r *Runtime) loadPiAI(tx *store.WriteTx) (*piaiConfig, error) {
	raw, err := tx.ModelConfig("llm-pi-ai")
	if err != nil && err != store.ErrNotFound {
		return nil, err
	}
	row := object{"id": "llm-pi-ai", "config": object{}}
	if raw != nil {
		row = object{}
		if err := decode(raw, &row); err != nil {
			return nil, err
		}
	}
	config := obj(row["config"])
	if config == nil {
		if _, wrapped := row["id"]; wrapped {
			config = object{}
			row["config"] = config
		} else {
			config = row
		}
	}
	if obj(config["providers"]) == nil {
		config["providers"] = object{}
	}
	return &piaiConfig{row: row, config: config}, nil
}

func (p *piaiConfig) providers() object { return obj(p.config["providers"]) }

func (p *piaiConfig) save(tx *store.WriteTx) error {
	revision, _ := integer(p.config["revision"])
	p.config["revision"] = json.Number(fmt.Sprint(revision + 1))
	return tx.PutModelConfig("llm-pi-ai", mustJSON(p.row))
}

// keyRefs lists the credential reference each route names.
func (r *Runtime) keyRefs(ctx context.Context) map[string]string {
	refs := map[string]string{}
	deepseek, _ := modelConfig(ctx, r.home, "llm-deepseek")
	refs[DeepSeekProvider] = keyRefOf(DeepSeekProvider, deepseek)
	piai, _ := modelConfig(ctx, r.home, "llm-pi-ai")
	for name, profile := range obj(piai["providers"]) {
		if ref := keyRefOf(name, obj(profile)); ref != "" {
			refs[name] = ref
		}
	}
	return refs
}

func (r *Runtime) storeKey(ctx context.Context, ref, value string) error {
	keys, ok := r.cfg.Keys.(keyStore)
	if !ok {
		return invalid("This Godbot home keeps no API keys; set them in the environment instead")
	}
	if err := keys.Store(ctx, ref, value); err != nil {
		return invalid("The API key could not be saved: " + err.Error())
	}
	return nil
}

func (r *Runtime) providerWrite(ctx context.Context, endpoint string, body map[string]any) error {
	var err error
	switch endpoint {
	case "provider-key":
		err = r.providerKey(ctx, str(body["provider"]), body["value"])
	case "provider-add":
		err = r.addProvider(ctx, body)
	case "provider-models-save":
		err = r.saveProviderModels(ctx, body)
	case "provider-remove":
		err = r.removeProvider(ctx, strings.TrimSpace(str(body["provider"])))
	}
	if err != nil {
		return err
	}
	return r.reloadModels(ctx)
}

// providerKey sets or, with a null value, clears a route's key. A key is only
// ever written; nothing here reads one back.
func (r *Runtime) providerKey(ctx context.Context, provider string, value any) error {
	ref := r.keyRefs(ctx)[provider]
	if ref == "" {
		return invalid(provider + " takes no API key here")
	}
	if value == nil {
		return r.storeKey(ctx, ref, "")
	}
	key, err := checkKey(value)
	if err != nil {
		return err
	}
	return r.storeKey(ctx, ref, key)
}

// addProvider adds a directory provider or a route the user declares (custom).
// The route goes in first, then its key, as DSH's Models page does it.
func (r *Runtime) addProvider(ctx context.Context, body map[string]any) error {
	provider := strings.TrimSpace(str(body["provider"]))
	custom := body["custom"] == true
	var key string
	if text, ok := body["key"].(string); ok && strings.TrimSpace(text) != "" {
		checked, err := checkKey(text)
		if err != nil {
			return err
		}
		key = checked
	}
	ref := keyRefFor(provider)
	keyed := key != "" || r.KeyPresent(ref)
	err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		piai, err := r.loadPiAI(tx)
		if err != nil {
			return err
		}
		routes := piai.providers()
		directory := slices.Contains(directoryProviders, provider)
		switch {
		case provider == DeepSeekProvider || routes[provider] != nil:
			return invalid(provider + " is already set up")
		case !custom && !directory:
			return invalid("DSH offers no provider " + provider)
		case custom && !routeID.MatchString(provider):
			return invalid("A provider id is lowercase letters, digits and dashes, starting with a letter")
		case custom && directory:
			return invalid("DSH already offers " + provider + "; add it from its list")
		}
		profile := object{}
		if custom {
			api := str(body["api"])
			if !slices.Contains(customProtocols, api) {
				return invalid("The protocol must be one of " + strings.Join(customProtocols, ", "))
			}
			list := listOf(body["models"])
			if len(list) > maxProviderModels {
				list = list[:maxProviderModels]
			}
			var models []any
			seen := map[string]bool{}
			for _, model := range list {
				entry, err := modelEntry(model)
				if err != nil {
					return err
				}
				if seen[str(entry["id"])] {
					return invalid("Two models have the same id")
				}
				seen[str(entry["id"])] = true
				models = append(models, entry)
			}
			if len(models) == 0 {
				return invalid("Add at least one model")
			}
			endpoint, err := checkEndpoint(body["baseURL"])
			if err != nil {
				return err
			}
			if name := runesPrefix(strings.TrimSpace(str(body["name"])), 80); name != "" {
				profile["displayName"] = name
			}
			profile["api"] = api
			profile["baseURL"] = endpoint
			if compat, ok := customCompat[api]; ok {
				copied := object{}
				for k, v := range compat {
					copied[k] = v
				}
				profile["compat"] = copied
			}
			profile["models"] = models
		}
		if keyed {
			profile["apiKeyEnv"] = ref
		}
		routes[provider] = profile
		return piai.save(tx)
	})
	if err != nil {
		return err
	}
	if key != "" {
		return r.storeKey(ctx, ref, key)
	}
	return nil
}

// saveProviderModels replaces one route's models; the route itself stays.
func (r *Runtime) saveProviderModels(ctx context.Context, body map[string]any) error {
	provider := strings.TrimSpace(str(body["provider"]))
	if provider == "" {
		return invalid("Choose a provider")
	}
	return r.home.Write(ctx, func(tx *store.WriteTx) error {
		piai, err := r.loadPiAI(tx)
		if err != nil {
			return err
		}
		profile := obj(piai.providers()[provider])
		if profile == nil {
			return invalid("No editable provider " + provider)
		}
		api := firstString(profile["api"], "openai-completions")
		if str(profile["baseURL"]) == "" || !slices.Contains(customProtocols, api) {
			return invalid(provider + " has no model list to refresh here")
		}
		if revision, ok := body["revision"]; ok && revision != nil {
			want, _ := integer(revision)
			have, _ := integer(piai.config["revision"])
			if want != have {
				return refusal{"bot/stale", "The provider settings changed in another window; refresh the models and try again"}
			}
		}
		list := listOf(body["models"])
		if len(list) == 0 {
			return invalid("Select at least one model")
		}
		if len(list) > maxProviderModels {
			return invalid(fmt.Sprintf("At most %d models can be kept", maxProviderModels))
		}
		current := map[string]object{}
		for _, model := range listOf(profile["models"]) {
			if id := firstString(model, obj(model)["id"]); id != "" {
				saved := obj(model)
				if saved == nil {
					saved = object{"id": id}
				}
				current[id] = saved
			}
		}
		var models []any
		seen := map[string]bool{}
		for _, model := range list {
			incoming := obj(model)
			if id, ok := model.(string); ok {
				incoming = object{"id": id}
			}
			id := strings.TrimSpace(str(incoming["id"]))
			merged := object{}
			for k, v := range current[id] {
				merged[k] = v
			}
			for k, v := range incoming {
				merged[k] = v
			}
			entry, err := modelEntry(merged)
			if err != nil {
				return err
			}
			for k, v := range current[id] {
				if _, set := entry[k]; !set {
					entry[k] = v
				}
			}
			if seen[str(entry["id"])] {
				return invalid("Two models have the same id")
			}
			seen[str(entry["id"])] = true
			models = append(models, entry)
		}
		profile["models"] = models
		return piai.save(tx)
	})
}

// removeProvider removes a route the user added; its key goes with it when it is
// the derived one and no other route names it.
func (r *Runtime) removeProvider(ctx context.Context, provider string) error {
	var ref string
	err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		piai, err := r.loadPiAI(tx)
		if err != nil {
			return err
		}
		routes := piai.providers()
		profile := obj(routes[provider])
		if profile == nil {
			return invalid(provider + " is not set up")
		}
		ref = keyRefOf(provider, profile)
		delete(routes, provider)
		for other, rest := range routes {
			if other != provider && keyRefOf(other, obj(rest)) == ref {
				ref = ""
			}
		}
		return piai.save(tx)
	})
	if err != nil {
		return err
	}
	if ref != "" && ref == keyRefFor(provider) && r.KeyPresent(ref) {
		if _, ok := r.cfg.Keys.(keyStore); ok {
			return r.storeKey(ctx, ref, "")
		}
	}
	return nil
}

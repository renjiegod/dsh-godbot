package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/tools"
)

// Keys resolves the credential reference a provider route names (apiKeyEnv,
// apiKeyRef) to its key.
type Keys interface {
	Key(ref string) (string, bool)
}

type noKeys struct{}

func (noKeys) Key(string) (string, bool) { return "", false }

// VaultKeys resolves references the way dsh did: the process environment first
// (dsh's apiKeyEnv), then the home's credential_refs table, whose rows name the
// vault item (internal/secrets) the import or provider-key stored the key in.
type VaultKeys struct {
	Home  *store.Home
	Vault *secrets.Vault // nil: environment only
	// Env reads the environment; nil uses os.LookupEnv.
	Env func(name string) (string, bool)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (k VaultKeys) Key(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}
	env := k.Env
	if env == nil {
		env = os.LookupEnv
	}
	if envName.MatchString(ref) {
		if value, ok := env(ref); ok && value != "" {
			return value, true
		}
	}
	if k.Vault == nil || k.Home == nil {
		return "", false
	}
	var item string
	if err := k.Home.Main.QueryRow("SELECT vault_item FROM credential_refs WHERE ref = ?", ref).Scan(&item); err != nil {
		return "", false
	}
	value, ok, err := k.Vault.Get(item)
	if err != nil || !ok {
		return "", false
	}
	return value, true
}

// Present reports a reference that resolves.
func (k VaultKeys) Present(ref string) bool {
	_, ok := k.Key(ref)
	return ok
}

// Store keeps a key in the vault under ref and records the reference; an empty
// value removes it.
func (k VaultKeys) Store(ctx context.Context, ref, value string) error {
	if k.Vault == nil {
		return errors.New("this Godbot home has no secret vault for API keys")
	}
	item := "godbot-credential:" + ref
	if value == "" {
		if err := k.Vault.Delete(item); err != nil {
			return err
		}
		return k.Home.Write(ctx, func(tx *store.WriteTx) error { return tx.DeleteCredentialRef(ref) })
	}
	if err := k.Vault.Put(item, value); err != nil {
		return err
	}
	return k.Home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutCredentialRef(ref, item, "ref") })
}

// keyStore is what provider-key writes through.
type keyStore interface {
	Store(ctx context.Context, ref, value string) error
}

// DeepSeekProvider is the official DeepSeek route's id (dsh-llm-deepseek).
const DeepSeekProvider = "deepseek-official"

// modelConfig reads one cordis.patch.yml section's config, or nil.
func modelConfig(ctx context.Context, home *store.Home, id string) (object, error) {
	var raw string
	err := home.Main.QueryRowContext(ctx, "SELECT data FROM model_config WHERE id = ?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var row object
	if err := decode([]byte(raw), &row); err != nil {
		return nil, fmt.Errorf("model_config %s: %w", id, err)
	}
	if config := obj(row["config"]); config != nil {
		return config, nil
	}
	return row, nil
}

// keyRefOf is the credential reference a route names; the DeepSeek route reads
// DEEPSEEK_API_KEY when it names none (catalog.go providerKey).
func keyRefOf(id string, config object) string {
	ref := firstString(config["apiKeyRef"], config["apiKeyEnv"], config["keyRef"])
	if id == DeepSeekProvider && ref == "" {
		return "DEEPSEEK_API_KEY"
	}
	return ref
}

var protocolOf = map[string]llm.Protocol{
	"openai-completions": llm.OpenAIChat,
	"openai-responses":   llm.OpenAIResponses,
	"anthropic-messages": llm.AnthropicMessages,
}

// responsesProviders are the directory providers pi-ai routes over Responses
// (providers.js RESPONSES_PROVIDERS); the others speak Chat Completions.
var responsesProviders = map[string]bool{"openai": true, "xai": true, "meta": true}

// modelSpecs reads a route's declared models.
func modelSpecs(value any) []llm.ModelSpec {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	specs := []llm.ModelSpec{}
	for _, entry := range list {
		if id, ok := entry.(string); ok {
			specs = append(specs, llm.ModelSpec{ID: id})
			continue
		}
		row := obj(entry)
		if row == nil || str(row["id"]) == "" {
			continue
		}
		var spec llm.ModelSpec
		_ = json.Unmarshal(mustJSON(row), &spec)
		if len(spec.InputModalities) == 0 {
			spec.InputModalities = strs(row["input"])
		}
		specs = append(specs, spec)
	}
	return specs
}

func headersOf(value any) map[string]string {
	out := map[string]string{}
	for name, raw := range obj(value) {
		if s, ok := raw.(string); ok {
			out[name] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *Runtime) providerRetry(value any, provider string) llm.RetryPolicy {
	if value == nil {
		return llm.RetryPolicy{}
	}
	path := "providers." + provider + ".retryPolicy"
	var config llm.RetryPolicyConfig
	if err := decode(mustJSON(value), &config); err == nil {
		if policy, err := llm.ResolveRetryPolicy(&config, path); err == nil {
			return policy
		}
	}
	r.warn("godbot: invalid model retry policy at %s", path)
	return llm.RetryPolicy{}
}

// providers builds the routes of a home's model configuration: the official
// DeepSeek route (llm-deepseek) and every pi-ai route (llm-pi-ai).
func (r *Runtime) providers(ctx context.Context) ([]llm.Provider, error) {
	var out []llm.Provider
	deepseek, err := modelConfig(ctx, r.home, "llm-deepseek")
	if err != nil {
		return nil, err
	}
	if deepseek == nil {
		deepseek = object{}
	}
	// dsh-llm-deepseek: the explicit baseURL, then $DEEPSEEK_BASE_URL, then the
	// official root.
	base := firstString(deepseek["baseURL"], deepseek["baseUrl"])
	if base == "" {
		if env, ok := r.cfg.LookupEnv("DEEPSEEK_BASE_URL"); ok && strings.TrimSpace(env) != "" {
			base = strings.TrimSpace(env)
		}
	}
	if base == "" {
		base = llm.DeepSeekPublicBaseURL
	}
	key, _ := r.cfg.Keys.Key(keyRefOf(DeepSeekProvider, deepseek))
	config := llm.Config{Provider: DeepSeekProvider, BaseURL: strings.TrimSuffix(base, "/"), APIKey: key, HTTPClient: r.cfg.HTTPClient,
		Thinking: str(deepseek["thinking"]), ReasoningEffort: str(deepseek["reasoningEffort"]), Headers: headersOf(deepseek["headers"])}
	if specs := modelSpecs(deepseek["models"]); specs != nil {
		config.Models = specs
	} else {
		// The catalog the read path shows (catalog.go deepSeekDefaults) is dsh's
		// advisory official one.
		config.Models = llm.DeepSeekModels
	}
	out = append(out, llm.Provider{ID: DeepSeekProvider, Name: "DeepSeek", Protocol: llm.DeepSeek, Config: config,
		Retry: r.providerRetry(deepseek["retryPolicy"], DeepSeekProvider)})

	piai, err := modelConfig(ctx, r.home, "llm-pi-ai")
	if err != nil {
		return nil, err
	}
	routes := obj(piai["providers"])
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		profile := obj(routes[name])
		if profile == nil {
			continue
		}
		protocol, ok := protocolOf[str(profile["api"])]
		if !ok {
			protocol = llm.OpenAIChat
			if responsesProviders[name] {
				protocol = llm.OpenAIResponses
			}
		}
		key, _ := r.cfg.Keys.Key(keyRefOf(name, profile))
		config := llm.Config{Provider: name, BaseURL: firstString(profile["baseURL"], profile["baseUrl"]), APIKey: key,
			Headers: headersOf(profile["headers"]), HTTPClient: r.cfg.HTTPClient, Models: modelSpecs(profile["models"])}
		if raw, ok := profile["compat"]; ok && raw != nil {
			var compat llm.Compat
			if json.Unmarshal(mustJSON(raw), &compat) == nil {
				config.Compat = &compat
			}
		}
		if config.BaseURL == "" {
			// A directory provider without an endpoint of its own has no route here yet.
			continue
		}
		out = append(out, llm.Provider{ID: name, Name: firstString(profile["displayName"], name), Protocol: protocol, Config: config,
			Retry: r.providerRetry(profile["retryPolicy"], name)})
	}
	return out, nil
}

// reloadModels rebuilds the gateway after the model configuration or a key changed.
func (r *Runtime) reloadModels(ctx context.Context) error {
	r.keysMu.Lock()
	r.present = nil
	r.keysMu.Unlock()
	providers, err := r.providers(ctx)
	if err != nil {
		return err
	}
	catalog := llm.NewCatalog(providers...)
	r.mu.Lock()
	r.catalog = catalog
	r.mu.Unlock()
	r.models.set(&agent.Gateway{Catalog: catalog})
	return nil
}

func (r *Runtime) currentCatalog() *llm.Catalog {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.catalog
}

// defaultModel is the profile default (agent-default-model), else the first
// configured model.
func (r *Runtime) defaultModel(ctx context.Context) string {
	preset, _ := modelConfig(ctx, r.home, "agent-default-model")
	if ref := str(preset["ref"]); ref != "" {
		return ref
	}
	if model := str(preset["model"]); model != "" {
		if provider := str(preset["provider"]); provider != "" {
			return provider + "/" + model
		}
		return model
	}
	for _, provider := range r.currentCatalog().Providers() {
		if len(provider.Config.Models) > 0 {
			return provider.ID + "/" + provider.Config.Models[0].ID
		}
	}
	return ""
}

// defaultPreset is the permission preset a Bot without its own runs on.
func (r *Runtime) defaultPreset() string {
	config, _ := modelConfig(r.ctx, r.home, "permission")
	return tools.ProfileDefaultPreset(str(config["defaultPreset"]))
}

// approvalPolicy is a preset's approval policy: ask, or never (dsh's
// permission-presets default table: danger-full-access never asks).
func (r *Runtime) approvalPolicy(preset string) string {
	config, _ := modelConfig(r.ctx, r.home, "permission")
	if policy := str(obj(obj(config["presets"])[preset])["approval"]); policy != "" {
		return policy
	}
	if preset == "danger-full-access" {
		return "never"
	}
	return "ask"
}

// gatewaySwitch is turns.Models over the gateway of the current configuration.
type gatewaySwitch struct {
	mu      sync.Mutex
	gateway *agent.Gateway
}

func (g *gatewaySwitch) set(gateway *agent.Gateway) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gateway = gateway
}

func (g *gatewaySwitch) snapshot() *agent.Gateway {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gateway
}

func (g *gatewaySwitch) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return g.snapshot().Stream(ctx, req)
}

// routes resolves the model a session's step calls: its Bot's model and thinking
// level, else the profile default.
type routes struct{ r *Runtime }

var _ agent.Routes = routes{}

func (rt routes) Route(ctx context.Context, sessionID string) (agent.Route, error) {
	var ref, effort string
	rt.r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		if bot := st.bot(owner.BotID); bot != nil {
			ref = firstString(bot["model"], bot["appliedModel"])
			effort = str(bot["effort"])
		}
	})
	if ref == "" {
		ref = rt.r.defaultModel(ctx)
	}
	provider, model := splitRef(ref)
	if provider == "" || model == "" {
		return agent.Route{}, &llm.Failure{Code: llm.CodeNoAdapter, Message: "This Bot has no model yet. Choose one in its settings."}
	}
	route, err := rt.Resolve(ctx, provider, model)
	if err != nil {
		return route, err
	}
	if effort != "" && knowsEffort(route.Info, effort) {
		route.ReasoningEffort = effort
	}
	return route, nil
}

func knowsEffort(info llm.ModelInfo, effort string) bool {
	for _, level := range info.Efforts {
		if level.ID == effort {
			return true
		}
	}
	return len(info.Efforts) == 0
}

func (rt routes) Resolve(ctx context.Context, provider, model string) (agent.Route, error) {
	if isLocalRef(provider + "/" + model) {
		return rt.r.local.route(provider, model), nil
	}
	if strings.HasPrefix(provider, remoteProvider) {
		if entry, ok := rt.r.remoteEntry(provider); ok && model == remoteModel {
			return agent.Route{Provider: provider, Model: model, Info: remoteModelInfo(provider, model, entry)}, nil
		}
		return agent.Route{}, refused("远程 Agent 已移除或模型不存在")
	}
	return agent.CatalogRoutes{Catalog: rt.r.currentCatalog()}.Resolve(ctx, provider, model)
}

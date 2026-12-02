// Provider and model catalog adapted from @deepseek-ai/dsh-llm-deepseek
// 0.2.2-rc.5 (listing.ts, model-info.ts) and @deepseek-ai/dsh-llm-pi-ai 0.2.2-rc.5
// (discovery.ts), both MIT. See THIRD_PARTY_NOTICES.

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Provider is one configured route.
type Provider struct {
	ID       string
	Name     string
	Protocol Protocol
	Config   Config
	// Retry is the provider-owned retry policy (dsh `retryPolicy`).
	Retry RetryPolicy
}

// ModelInfo is a model as selectors and the agent loop see it (dsh-llm
// LlmResolvedModelInfo).
type ModelInfo struct {
	Provider           string        `json:"provider"`
	ID                 string        `json:"id"`
	Name               string        `json:"name"`
	Description        string        `json:"description,omitempty"`
	InputModalities    []string      `json:"inputModalities"`
	ContextWindow      int           `json:"contextWindow,omitempty"`
	DefaultMaxTokens   int           `json:"defaultMaxTokens,omitempty"`
	Efforts            []EffortLevel `json:"efforts,omitempty"`
	DefaultEffort      string        `json:"defaultEffort,omitempty"`
	SystemPromptUpdate string        `json:"systemPromptUpdate,omitempty"`
	ToolUpdate         string        `json:"toolUpdate,omitempty"`
}

// ListedModel is one entry of a provider's /models answer. Unusable entries are
// kept with a reason, as dsh's listing does, so a selector can explain them.
type ListedModel struct {
	ModelSpec
	Usable bool   `json:"usable"`
	Reason string `json:"reason,omitempty"`
}

// ListModels asks a provider which models it serves:
//   - DeepSeek: GET <origin>/models with x-api-key; an entry must declare
//     api_capabilities.anthropic_messages and text output (listing.ts);
//   - Anthropic Messages: GET <root>/v1/models?limit=1000 with x-api-key and
//     anthropic-version;
//   - OpenAI protocols: GET <baseURL>/models with a bearer key; `data` arrays and
//     enriched `models` maps are both read (pi-ai discovery).
func ListModels(ctx context.Context, protocol Protocol, config Config) ([]ListedModel, error) {
	var endpoint string
	header := http.Header{}
	switch protocol {
	case DeepSeek:
		base, err := validBaseURL(config.BaseURL)
		if err != nil {
			return nil, err
		}
		parsed, _ := url.Parse(base)
		endpoint = parsed.Scheme + "://" + parsed.Host + "/models"
		config.authorize(header, AuthXAPIKey)
	case AnthropicMessages:
		root, err := messagesRoot(config.BaseURL)
		if err != nil {
			return nil, err
		}
		endpoint = root + "/models?limit=1000"
		config.authorize(header, AuthXAPIKey)
		header.Set("anthropic-version", "2023-06-01")
	case OpenAIChat, OpenAIResponses:
		base, err := validBaseURL(config.BaseURL)
		if err != nil {
			return nil, err
		}
		endpoint = base + "/models"
		config.authorize(header, AuthBearer)
	default:
		return nil, fmt.Errorf("llm: unknown protocol %q", protocol)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	httpReq.Header = header
	httpReq.Header.Set("user-agent", config.userAgent())
	httpReq.Header.Set("accept", "application/json")
	for name, value := range config.Headers {
		httpReq.Header.Set(name, value)
	}
	resp, err := noRedirects(config.HTTPClient).Do(httpReq)
	if err != nil {
		return nil, transportFailure(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw := readError(resp)
		if protocol == OpenAIChat || protocol == OpenAIResponses {
			return nil, classifyOpenAIError(resp.StatusCode, raw, resp.Header)
		}
		return nil, classifyMessagesError(resp.StatusCode, raw, resp.Header)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, transportFailure(ctx, err)
	}
	return parseListing(protocol, raw)
}

func positive(value any) int {
	if number, ok := value.(float64); ok && number > 0 && number == float64(int(number)) {
		return int(number)
	}
	return 0
}

func firstPositive(entry map[string]any, keys ...string) int {
	for _, key := range keys {
		if value := positive(entry[key]); value > 0 {
			return value
		}
	}
	return 0
}

func firstString(entry map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := entry[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func modalities(value any) ([]string, bool) {
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	var out []string
	for _, item := range list {
		if item == "text" || item == "image" {
			out = append(out, item.(string))
		}
	}
	return out, true
}

func parseListing(protocol Protocol, raw []byte) ([]ListedModel, error) {
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return nil, &Failure{Message: "the model listing is not a JSON object", Code: CodeInvalidResponse}
	}
	var rows []map[string]any
	if data, ok := body["data"]; ok {
		if json.Unmarshal(data, &rows) != nil {
			return nil, &Failure{Message: `the model listing has no "data" array`, Code: CodeInvalidResponse}
		}
	} else if models, ok := body["models"]; ok && protocol != DeepSeek {
		var byID map[string]any
		if json.Unmarshal(models, &byID) != nil {
			return nil, &Failure{Message: `the model listing has no "data" array or "models" map`, Code: CodeInvalidResponse}
		}
		keys := make([]string, 0, len(byID))
		for key := range byID {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			entry, ok := byID[key].(map[string]any)
			if !ok {
				continue
			}
			copied := map[string]any{}
			for k, v := range entry {
				copied[k] = v
			}
			copied["id"] = key // the map key stays the request id
			rows = append(rows, copied)
		}
	} else {
		return nil, &Failure{Message: `the model listing has no "data" array`, Code: CodeInvalidResponse}
	}
	var out []ListedModel
	seen := map[string]bool{}
	for _, row := range rows {
		id, _ := row["id"].(string)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		model := ListedModel{ModelSpec: ModelSpec{ID: id, Name: firstString(row, "display_name", "name")}, Usable: true}
		switch protocol {
		case DeepSeek:
			model.Usable, model.Reason = deepSeekCapabilities(row, &model.ModelSpec)
		case AnthropicMessages:
			model.Name = firstString(row, "name", "display_name", "displayName")
			model.ContextWindow = firstPositive(row, "contextWindow", "context_window", "context_length", "max_input_tokens")
			model.MaxTokens = firstPositive(row, "maxOutputTokens", "max_output_tokens", "maxTokens", "max_tokens")
			if inputs, ok := row["inputModalities"].([]any); ok {
				model.InputModalities = make([]string, 0, len(inputs))
				for _, input := range inputs {
					if kind, ok := input.(string); ok {
						model.InputModalities = append(model.InputModalities, kind)
					}
				}
			}
		default:
			model.ContextWindow = firstPositive(row, "context_window", "context_length", "max_context_length", "max_input_tokens")
			model.MaxTokens = firstPositive(row, "max_output_tokens", "max_completion_tokens", "max_tokens")
			if inputs, ok := modalities(row["input_modalities"]); ok {
				model.InputModalities = inputs
			}
		}
		if model.Name == "" {
			model.Name = id
		}
		out = append(out, model)
	}
	return out, nil
}

// deepSeekCapabilities reads one DeepSeek listing entry (listing.ts capabilitiesOf).
func deepSeekCapabilities(row map[string]any, spec *ModelSpec) (bool, string) {
	capabilities, _ := row["api_capabilities"].(map[string]any)
	messages, ok := capabilities["anthropic_messages"].(map[string]any)
	if !ok {
		return false, "declares no api_capabilities.anthropic_messages"
	}
	if outputs, present := row["output_modalities"]; present {
		list, _ := modalities(outputs)
		hasText := false
		for _, modality := range list {
			hasText = hasText || modality == "text"
		}
		if !hasText {
			return false, "declares no text output"
		}
	}
	spec.InputModalities = []string{"text"}
	if inputs, present := row["input_modalities"]; present {
		list, ok := modalities(inputs)
		if !ok || len(list) == 0 {
			return false, "declares no input modality Godbot supports"
		}
		spec.InputModalities = list
	}
	for _, key := range []string{"context_window", "max_output_tokens"} {
		if value, present := row[key]; present && positive(value) == 0 {
			return false, "declares an invalid context_window or max_output_tokens"
		}
	}
	spec.ContextWindow = positive(row["context_window"])
	spec.MaxTokens = positive(row["max_output_tokens"])
	if update, ok := messages["system_prompt_update"].(string); ok {
		spec.SystemPromptUpdate = "leading-only"
		if update == "in-history" {
			spec.SystemPromptUpdate = "in-history"
		}
	}
	if update, ok := messages["tool_update"].(string); ok {
		spec.ToolUpdate = "leading-only"
		if update == "in-history" || update == "addition-only" {
			spec.ToolUpdate = update
		}
	}
	return true, ""
}

// Catalog answers which providers and models exist. A provider's configured
// Models are its catalog; a provider without any is asked over /models, cached
// for ListingTTL.
type Catalog struct {
	ListingTTL time.Duration
	// List is ListModels, replaceable in tests.
	List func(ctx context.Context, protocol Protocol, config Config) ([]ListedModel, error)

	mu        sync.Mutex
	providers []Provider
	listings  map[string]listing
}

type listing struct {
	models []ListedModel
	at     time.Time
}

// DefaultListingTTL bounds how long a /models answer is reused.
const DefaultListingTTL = 5 * time.Minute

// NewCatalog builds a catalog over configured providers.
func NewCatalog(providers ...Provider) *Catalog {
	return &Catalog{providers: providers, listings: map[string]listing{}}
}

// Providers lists the configured routes in configuration order.
func (c *Catalog) Providers() []Provider {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Provider(nil), c.providers...)
}

// Provider returns one route.
func (c *Catalog) Provider(id string) (Provider, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, provider := range c.providers {
		if provider.ID == id {
			return provider, true
		}
	}
	return Provider{}, false
}

// Client opens a client for a route.
func (c *Catalog) Client(id string) (Client, error) {
	provider, ok := c.Provider(id)
	if !ok {
		return nil, &Failure{Message: fmt.Sprintf("no provider route %q", id), Code: CodeNoAdapter}
	}
	config := provider.Config
	if config.Provider == "" {
		config.Provider = provider.ID
	}
	return New(provider.Protocol, config)
}

// Models lists a route's models: its configured catalog, or its usable /models
// entries.
func (c *Catalog) Models(ctx context.Context, id string) ([]ModelInfo, error) {
	provider, ok := c.Provider(id)
	if !ok {
		return nil, &Failure{Message: fmt.Sprintf("no provider route %q", id), Code: CodeNoAdapter}
	}
	specs := provider.Config.Models
	if specs == nil && provider.Protocol == DeepSeek && provider.Config.BaseURL == DeepSeekPublicBaseURL {
		specs = DeepSeekModels
	}
	if specs == nil {
		listed, err := c.listing(ctx, provider)
		if err != nil {
			return nil, err
		}
		for _, model := range listed {
			if model.Usable {
				specs = append(specs, model.ModelSpec)
			}
		}
	}
	out := make([]ModelInfo, 0, len(specs))
	for _, spec := range specs {
		out = append(out, describe(provider, spec))
	}
	return out, nil
}

// Resolve describes one model of a route, listed or not (an unlisted model takes
// the route's defaults, as dsh's modelInfo does).
func (c *Catalog) Resolve(ctx context.Context, id, model string) (ModelInfo, error) {
	provider, ok := c.Provider(id)
	if !ok {
		return ModelInfo{}, &Failure{Message: fmt.Sprintf("no provider route %q", id), Code: CodeNoAdapter}
	}
	for _, spec := range provider.Config.Models {
		if spec.ID == model {
			return describe(provider, spec), nil
		}
	}
	if provider.Config.Models == nil {
		if models, err := c.Models(ctx, id); err == nil {
			for _, info := range models {
				if info.ID == model {
					return info, nil
				}
			}
		}
	}
	return describe(provider, ModelSpec{ID: model}), nil
}

func (c *Catalog) listing(ctx context.Context, provider Provider) ([]ListedModel, error) {
	ttl := c.ListingTTL
	if ttl == 0 {
		ttl = DefaultListingTTL
	}
	c.mu.Lock()
	cached, ok := c.listings[provider.ID]
	c.mu.Unlock()
	if ok && time.Since(cached.at) < ttl {
		return cached.models, nil
	}
	list := c.List
	if list == nil {
		list = ListModels
	}
	models, err := list(ctx, provider.Protocol, provider.Config)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.listings[provider.ID] = listing{models: models, at: time.Now()}
	c.mu.Unlock()
	return models, nil
}

// describe fills a model's protocol defaults (model-info.ts for DeepSeek).
func describe(provider Provider, spec ModelSpec) ModelInfo {
	info := ModelInfo{Provider: provider.ID, ID: spec.ID, Name: spec.Name, Description: spec.Description,
		InputModalities: spec.InputModalities, ContextWindow: spec.ContextWindow, DefaultMaxTokens: spec.MaxTokens,
		Efforts: spec.Efforts, SystemPromptUpdate: spec.SystemPromptUpdate, ToolUpdate: spec.ToolUpdate}
	if info.Name == "" {
		info.Name = spec.ID
	}
	if len(info.InputModalities) == 0 {
		info.InputModalities = []string{"text"}
	}
	if info.DefaultMaxTokens == 0 {
		info.DefaultMaxTokens = provider.Config.DefaultMaxTokens
	}
	if provider.Protocol == DeepSeek {
		if info.ContextWindow == 0 {
			info.ContextWindow = DeepSeekDefaultContextWindow
		}
		if info.DefaultMaxTokens == 0 {
			info.DefaultMaxTokens = DeepSeekDefaultMaxTokens
		}
		info.Efforts, info.DefaultEffort = DeepSeekReasoning(provider.Config)
	} else if len(info.Efforts) > 0 {
		info.DefaultEffort = info.Efforts[len(info.Efforts)-1].ID
		for _, level := range info.Efforts {
			if strings.EqualFold(level.ID, "medium") || strings.EqualFold(level.ID, "high") {
				info.DefaultEffort = level.ID
				break
			}
		}
	}
	return info
}

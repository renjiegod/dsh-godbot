// Model capabilities and wire-compatibility switches adapted from
// @deepseek-ai/dsh-llm-deepseek, @deepseek-ai/dsh-llm-pi-ai 0.2.2-rc.5 and
// @earendil-works/pi-ai 1.6.0 (all MIT). See THIRD_PARTY_NOTICES.

package llm

import "strings"

// EffortLevel is one selectable reasoning level of a model: ID is what selectors
// offer and requests carry, Wire the spelling sent to the provider (pi-ai's
// thinkingLevelMap and dsh's reasoningEfforts). An empty Wire sends ID.
type EffortLevel struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Wire        string `json:"wire,omitempty"`
}

// ModelSpec describes one model of a route: catalog metadata and the wire
// capabilities its requests depend on.
type ModelSpec struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	// ContextWindow is the combined request and response capacity; 0 is unknown.
	ContextWindow int `json:"contextWindow,omitempty"`
	// MaxTokens is the model's default output cap.
	MaxTokens int `json:"maxTokens,omitempty"`
	// InputModalities lists accepted request content ("text", "image"); empty is
	// text only.
	InputModalities []string `json:"inputModalities,omitempty"`
	// Reasoning says whether the model takes a reasoning control. Nil leaves the
	// route's protocol default: a request that names an effort is sent with it.
	Reasoning *bool `json:"reasoning,omitempty"`
	// Efforts lists selectable levels from least to greatest. Empty keeps the
	// protocol's own vocabulary.
	Efforts []EffortLevel `json:"efforts,omitempty"`
	// SystemPromptUpdate "in-history" declares that the endpoint reads a later
	// system message as the complete effective system prompt.
	SystemPromptUpdate string `json:"systemPromptUpdate,omitempty"`
	// ToolUpdate "addition-only" or "in-history" declares mid-conversation tool
	// additions (and, for in-history, removals).
	ToolUpdate string `json:"toolUpdate,omitempty"`
	// Compat refines the route's OpenAI wire compatibility for this model.
	Compat *Compat `json:"compat,omitempty"`
}

// AcceptsImages reports whether the model takes image input.
func (m ModelSpec) AcceptsImages() bool {
	for _, modality := range m.InputModalities {
		if modality == "image" {
			return true
		}
	}
	return false
}

// wireEffort maps a requested level to its provider spelling.
func (m ModelSpec) wireEffort(effort string) string {
	for _, level := range m.Efforts {
		if level.ID == effort && level.Wire != "" {
			return level.Wire
		}
	}
	return effort
}

// spec returns the route's entry for a model, or a bare entry.
func (c Config) spec(model string) ModelSpec {
	for _, entry := range c.Models {
		if entry.ID == model {
			return entry
		}
	}
	return ModelSpec{ID: model}
}

// Compat holds pi-ai's OpenAI wire-compatibility switches (compat-schema
// OpenAICompletionsCompat and OpenAIResponsesCompat). A nil field keeps the value
// detected from the route's provider name and base URL.
type Compat struct {
	// Chat Completions and Responses.
	SupportsDeveloperRole          *bool  `json:"supportsDeveloperRole,omitempty"`
	SupportsMidConvoSystemMessages *bool  `json:"supportsMidConvoSystemMessages,omitempty"`
	SupportsStrictMode             *bool  `json:"supportsStrictMode,omitempty"`
	PromptCacheKeyMode             string `json:"promptCacheKeyMode,omitempty"` // auto, enabled, disabled

	// Chat Completions.
	SupportsStore                               *bool  `json:"supportsStore,omitempty"`
	SupportsReasoningEffort                     *bool  `json:"supportsReasoningEffort,omitempty"`
	SupportsUsageInStreaming                    *bool  `json:"supportsUsageInStreaming,omitempty"`
	SupportsFinishReason                        *bool  `json:"supportsFinishReason,omitempty"`
	MaxTokensField                              string `json:"maxTokensField,omitempty"` // max_completion_tokens, max_tokens
	RequiresToolResultName                      *bool  `json:"requiresToolResultName,omitempty"`
	RequiresAssistantAfterToolResult            *bool  `json:"requiresAssistantAfterToolResult,omitempty"`
	RequiresNonNullAssistantContent             *bool  `json:"requiresNonNullAssistantContent,omitempty"`
	RequiresToolsWithToolHistory                *bool  `json:"requiresToolsWithToolHistory,omitempty"`
	RequiresThinkingAsText                      *bool  `json:"requiresThinkingAsText,omitempty"`
	RequiresReasoningContentOnAssistantMessages *bool  `json:"requiresReasoningContentOnAssistantMessages,omitempty"`
	// ThinkingFormat is how a reasoning level travels: openai (reasoning_effort),
	// deepseek, qwen, qwen-chat-template, zai, openrouter, together or
	// string-thinking.
	ThinkingFormat string `json:"thinkingFormat,omitempty"`
	// ThinkingTokenBudgetField names a top-level reasoning-budget field
	// (thinking_budget, thinking_budget_tokens, thinking_token_budget).
	ThinkingTokenBudgetField string `json:"thinkingTokenBudgetField,omitempty"`

	// Responses.
	SupportsMaxOutputTokens *bool `json:"supportsMaxOutputTokens,omitempty"`

	// Anthropic Messages: adaptive thinking with an output effort instead of a
	// thinking budget (pi-ai AnthropicMessagesCompat.forceAdaptiveThinking).
	ForceAdaptiveThinking *bool `json:"forceAdaptiveThinking,omitempty"`
}

// chatCompat is the resolved Chat Completions compatibility.
type chatCompat struct {
	store, developerRole, reasoningEffort, usageInStreaming, finishReason bool
	maxTokensField                                                        string
	toolResultName, assistantAfterToolResult, nonNullAssistantContent     bool
	toolsWithToolHistory, thinkingAsText, reasoningContentOnAssistant     bool
	thinkingFormat, budgetField, promptCacheKey                           string
	strict, midConvoSystem                                                bool
	openAIHost                                                            bool
}

// detectChatCompat is pi-ai's detectCompat: well-known gateways by provider name or
// base URL.
func detectChatCompat(provider, baseURL string) chatCompat {
	base := strings.ToLower(baseURL)
	has := func(part string) bool { return strings.Contains(base, part) }
	isZai := provider == "zai" || provider == "zai-coding-cn" || has("api.z.ai") || has("open.bigmodel.cn")
	isTogether := provider == "together" || has("api.together.ai") || has("api.together.xyz")
	isMoonshot := provider == "moonshotai" || provider == "moonshotai-cn" || has("api.moonshot.")
	isOpenRouter := provider == "openrouter" || has("openrouter.ai")
	isCloudflareWorkers := provider == "cloudflare-workers-ai" || has("api.cloudflare.com")
	isCloudflareGateway := provider == "cloudflare-ai-gateway" || has("gateway.ai.cloudflare.com")
	isNvidia := provider == "nvidia" || has("integrate.api.nvidia.com")
	isAntLing := provider == "ant-ling" || has("api.ant-ling.com")
	isCerebras := provider == "cerebras" || has("cerebras.ai")
	isDeepSeek := provider == "deepseek" || has("deepseek.com")
	isGrok := provider == "xai" || has("api.x.ai")
	isOpenAI := provider == "openai" || has("api.openai.com")
	nonStandard := isNvidia || isCerebras || isGrok || isTogether || has("chutes.ai") || isDeepSeek || isZai || isMoonshot ||
		provider == "opencode" || has("opencode.ai") || isCloudflareWorkers || isCloudflareGateway || isAntLing
	useMaxTokens := has("chutes.ai") || isDeepSeek || isMoonshot || isCloudflareGateway || isTogether || isNvidia || isAntLing || isZai
	format := "openai"
	switch {
	case isDeepSeek:
		format = "deepseek"
	case isZai:
		format = "zai"
	case isTogether:
		format = "together"
	case isAntLing:
		format = "ant-ling"
	case isOpenRouter:
		format = "openrouter"
	}
	field := "max_completion_tokens"
	if useMaxTokens {
		field = "max_tokens"
	}
	return chatCompat{
		store:                       !nonStandard,
		developerRole:               isOpenAI,
		reasoningEffort:             !isGrok && !isZai && !isMoonshot && !isTogether && !isCloudflareGateway && !isNvidia && !isAntLing,
		usageInStreaming:            true,
		finishReason:                true,
		maxTokensField:              field,
		reasoningContentOnAssistant: isDeepSeek,
		thinkingFormat:              format,
		promptCacheKey:              "auto",
		openAIHost:                  has("api.openai.com"),
	}
}

func pick(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func (c chatCompat) with(o *Compat) chatCompat {
	if o == nil {
		return c
	}
	c.store = pick(o.SupportsStore, c.store)
	c.developerRole = pick(o.SupportsDeveloperRole, c.developerRole)
	c.reasoningEffort = pick(o.SupportsReasoningEffort, c.reasoningEffort)
	c.usageInStreaming = pick(o.SupportsUsageInStreaming, c.usageInStreaming)
	c.finishReason = pick(o.SupportsFinishReason, c.finishReason)
	if o.MaxTokensField != "" {
		c.maxTokensField = o.MaxTokensField
	}
	c.toolResultName = pick(o.RequiresToolResultName, c.toolResultName)
	c.assistantAfterToolResult = pick(o.RequiresAssistantAfterToolResult, c.assistantAfterToolResult)
	c.nonNullAssistantContent = pick(o.RequiresNonNullAssistantContent, c.nonNullAssistantContent)
	c.toolsWithToolHistory = pick(o.RequiresToolsWithToolHistory, c.toolsWithToolHistory)
	c.thinkingAsText = pick(o.RequiresThinkingAsText, c.thinkingAsText)
	c.reasoningContentOnAssistant = pick(o.RequiresReasoningContentOnAssistantMessages, c.reasoningContentOnAssistant)
	if o.ThinkingFormat != "" {
		c.thinkingFormat = o.ThinkingFormat
	}
	if o.ThinkingTokenBudgetField != "" {
		c.budgetField = o.ThinkingTokenBudgetField
	}
	if o.PromptCacheKeyMode != "" {
		c.promptCacheKey = o.PromptCacheKeyMode
	}
	c.strict = pick(o.SupportsStrictMode, c.strict)
	c.midConvoSystem = pick(o.SupportsMidConvoSystemMessages, c.midConvoSystem)
	return c
}

// responsesCompat is the resolved Responses compatibility (pi-ai getCompat in
// openai-responses.js).
type responsesCompat struct {
	developerRole, midConvoSystem, strict, maxOutputTokens bool
	promptCacheKey                                         string
}

func (r responsesCompat) with(o *Compat) responsesCompat {
	if o == nil {
		return r
	}
	r.developerRole = pick(o.SupportsDeveloperRole, r.developerRole)
	r.midConvoSystem = pick(o.SupportsMidConvoSystemMessages, r.midConvoSystem)
	r.strict = pick(o.SupportsStrictMode, r.strict)
	r.maxOutputTokens = pick(o.SupportsMaxOutputTokens, r.maxOutputTokens)
	if o.PromptCacheKeyMode != "" {
		r.promptCacheKey = o.PromptCacheKeyMode
	}
	return r
}

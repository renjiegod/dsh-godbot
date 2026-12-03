// OpenAI Chat Completions request building and stream handling adapted from
// @earendil-works/pi-ai 1.6.0 (MIT) api/openai-completions.js, as dsh 0.2.2-rc.5
// routed it (dsh-llm-pi-ai). See THIRD_PARTY_NOTICES.

package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type chatClient struct {
	config Config
	base   string
	http   *http.Client
}

func newChatClient(config Config) (*chatClient, error) {
	base, err := validBaseURL(config.BaseURL)
	if err != nil {
		return nil, err
	}
	return &chatClient{config: config, base: base, http: noRedirects(config.HTTPClient)}, nil
}

func (c *chatClient) Protocol() Protocol { return OpenAIChat }

// reasoningOf resolves whether the model takes reasoning and the pi-ai level the
// request asks for ("" is off).
func reasoningOf(spec ModelSpec, effort string) (bool, string) {
	level := effort
	if level == "off" {
		level = ""
	}
	if spec.Reasoning != nil {
		return *spec.Reasoning, level
	}
	return level != "", level
}

func (c *chatClient) compat(req Request, spec ModelSpec) chatCompat {
	return detectChatCompat(c.config.provider(req), c.base).with(c.config.Compat).with(spec.Compat)
}

func (c *chatClient) Stream(ctx context.Context, req Request) (Stream, error) {
	if req.Model == "" {
		return nil, &Failure{Message: "a model request names no model", Code: CodeInvalidRequest}
	}
	if len(req.Stop) > 0 {
		return nil, &Failure{Message: "the OpenAI clients do not support stop sequences (dsh's pi-ai routes refused them too)", Code: CodeUnsupportedOption}
	}
	spec := c.config.spec(req.Model)
	compat := c.compat(req, spec)
	body, err := c.encode(ctx, req, spec, compat)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	if req.SessionID != "" && !c.config.OmitSessionHeader {
		header.Set(SessionHeader, req.SessionID)
	}
	resp, lifecycle, err := postStream(ctx, c.http, c.config, c.base+"/chat/completions", body, header, AuthBearer)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		lifecycle.stop()
		return nil, classifyOpenAIError(resp.StatusCode, readError(resp), resp.Header)
	}
	body2 := pulseBody{ReadCloser: resp.Body, call: lifecycle}
	return &chatStream{call: lifecycle, body: body2, sse: newSSEReader(body2, lifecycle.pulse), compat: compat,
		provider: c.config.provider(req), model: req.Model, contextWindow: spec.ContextWindow}, nil
}

// --- request ---

type chatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatImageURL struct {
	Type     string `json:"type"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

func dataURL(image *Image) string {
	return "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)
}

// chatNormalizeID is convertMessages' normalizeToolCallId for foreign calls.
func chatNormalizeID(provider string) func(string, piMessage) string {
	clean := regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	return func(id string, _ piMessage) string {
		if call, item, ok := strings.Cut(id, "|"); ok {
			call = clean.ReplaceAllString(call, "_")
			item = clean.ReplaceAllString(item, "_")
			combined := call
			if item != "" {
				combined = call + "_" + item
			}
			if len(combined) <= 40 {
				return combined
			}
			hash := shortHash(id)
			if len(hash) > 8 {
				hash = hash[:8]
			}
			keep := 40 - len(hash) - 1
			if keep < 1 {
				keep = 1
			}
			if len(call) > keep {
				call = call[:keep]
			}
			return call + "_" + hash
		}
		if provider == "openai" && len(id) > 40 {
			return id[:40]
		}
		return id
	}
}

// reasoningField reports whether a thinking signature names a Chat reasoning field.
func reasoningField(signature string) bool {
	return signature == "reasoning" || signature == "reasoning_content" || signature == "reasoning_text"
}

func (c *chatClient) encode(ctx context.Context, req Request, spec ModelSpec, compat chatCompat) ([]byte, error) {
	reasoning, level := reasoningOf(spec, req.ReasoningEffort)
	provider := c.config.provider(req)
	pctx, err := buildPiContext(ctx, req, compat.midConvoSystem, spec.AcceptsImages())
	if err != nil {
		return nil, err
	}
	messages := pctx.normalize()
	if !compat.midConvoSystem {
		messages = collapse(messages)
	}
	var systems []piMessage
	for _, message := range messages {
		if message.role == "system" {
			systems = append(systems, message)
		}
	}
	tools := currentTools(systems)
	target := piTarget{api: piAPIChat, provider: provider, model: req.Model, acceptsImages: spec.AcceptsImages()}
	transformed := transform(messages, target, chatNormalizeID(provider))
	instructionRole := "system"
	if reasoning && compat.developerRole {
		instructionRole = "developer"
	}
	var out []map[string]any
	lastRole := ""
	for i := 0; i < len(transformed); i++ {
		message := transformed[i]
		if compat.assistantAfterToolResult && lastRole == "toolResult" && message.role == "user" {
			out = append(out, map[string]any{"role": "assistant", "content": "I have processed the tool results."})
		}
		switch message.role {
		case "system":
			if message.text != "" {
				out = append(out, map[string]any{"role": instructionRole, "content": message.text})
			}
		case "user":
			if message.plain {
				out = append(out, map[string]any{"role": "user", "content": partsText(message.parts, "")})
				break
			}
			var content []any
			for _, part := range message.parts {
				if part.image != nil {
					image := chatImageURL{Type: "image_url"}
					image.ImageURL.URL = dataURL(part.image)
					content = append(content, image)
				} else if part.text != "" {
					content = append(content, wireText{Type: "text", Text: part.text})
				}
			}
			if len(content) == 0 {
				continue
			}
			out = append(out, map[string]any{"role": "user", "content": content})
		case "assistant":
			assistant := map[string]any{"role": "assistant", "content": nil}
			if compat.assistantAfterToolResult || compat.nonNullAssistantContent {
				assistant["content"] = ""
			}
			var textParts []any
			var text strings.Builder
			var thinking []piBlock
			var calls []chatToolCall
			for _, block := range message.blocks {
				switch block.kind {
				case "text":
					if strings.TrimSpace(block.text) != "" {
						textParts = append(textParts, wireText{Type: "text", Text: block.text})
						text.WriteString(block.text)
					}
				case "thinking":
					thinking = append(thinking, block)
				case "toolCall":
					call := chatToolCall{ID: block.id, Type: "function"}
					call.Function.Name = block.name
					arguments, err := compactArguments(block.arguments)
					if err != nil {
						arguments = "{}"
					}
					call.Function.Arguments = arguments
					calls = append(calls, call)
				}
			}
			var details json.RawMessage
			for _, block := range thinking {
				if isReasoningDetails(block.thinkingSignature) {
					details = json.RawMessage(block.thinkingSignature)
					break
				}
			}
			var nonEmpty []piBlock
			for _, block := range thinking {
				if strings.TrimSpace(block.text) != "" {
					nonEmpty = append(nonEmpty, block)
				}
			}
			if len(nonEmpty) > 0 {
				if compat.thinkingAsText {
					var joined []string
					for _, block := range nonEmpty {
						joined = append(joined, block.text)
					}
					assistant["content"] = append([]any{wireText{Type: "text", Text: strings.Join(joined, "\n\n")}}, textParts...)
				} else {
					if text.Len() > 0 {
						assistant["content"] = text.String()
					}
					if details == nil {
						signature := nonEmpty[0].thinkingSignature
						if reasoningField(signature) {
							var joined []string
							for _, block := range nonEmpty {
								joined = append(joined, block.text)
							}
							assistant[signature] = strings.Join(joined, "\n")
						}
					}
				}
			} else if text.Len() > 0 {
				assistant["content"] = text.String()
			}
			if len(calls) > 0 {
				assistant["tool_calls"] = calls
			}
			if details != nil {
				assistant["reasoning_details"] = details
			}
			if compat.reasoningContentOnAssistant && reasoning {
				if _, ok := assistant["reasoning_content"]; !ok {
					assistant["reasoning_content"] = ""
				}
			}
			content := assistant["content"]
			hasContent := false
			switch value := content.(type) {
			case string:
				hasContent = value != ""
			case []any:
				hasContent = len(value) > 0
			}
			if !hasContent && len(calls) == 0 {
				continue
			}
			out = append(out, assistant)
		case "toolResult":
			var images []any
			j := i
			for ; j < len(transformed) && transformed[j].role == "toolResult"; j++ {
				result := transformed[j]
				text := partsText(result.parts, "\n")
				withImages := hasImage(result.parts)
				if strings.TrimSpace(text) == "" {
					if withImages {
						text = "(see attached image)"
					} else {
						text = "(no tool output)"
					}
				}
				entry := map[string]any{"role": "tool", "content": text, "tool_call_id": result.toolCallID}
				if compat.toolResultName && result.toolName != "" {
					entry["name"] = result.toolName
				}
				out = append(out, entry)
				if withImages && spec.AcceptsImages() {
					for _, part := range result.parts {
						if part.image != nil {
							image := chatImageURL{Type: "image_url"}
							image.ImageURL.URL = dataURL(part.image)
							images = append(images, image)
						}
					}
				}
			}
			i = j - 1
			if len(images) > 0 {
				if compat.assistantAfterToolResult {
					out = append(out, map[string]any{"role": "assistant", "content": "I have processed the tool results."})
				}
				out = append(out, map[string]any{"role": "user", "content": append([]any{wireText{Type: "text", Text: "Attached image(s) from tool result:"}}, images...)})
				lastRole = "user"
			} else {
				lastRole = "toolResult"
			}
			continue
		}
		lastRole = message.role
	}
	if out == nil {
		out = []map[string]any{}
	}
	params := map[string]any{"model": req.Model, "messages": out, "stream": true}
	if req.SessionID != "" && (compat.promptCacheKey == "enabled" || (compat.promptCacheKey == "auto" && compat.openAIHost)) {
		params["prompt_cache_key"] = promptCacheKey(req.SessionID)
	}
	if compat.usageInStreaming {
		params["stream_options"] = map[string]any{"include_usage": true}
	}
	if compat.store {
		params["store"] = false
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = spec.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = c.config.DefaultMaxTokens
	}
	if maxTokens > 0 {
		if compat.maxTokensField == "max_tokens" {
			params["max_tokens"] = maxTokens
		} else {
			params["max_completion_tokens"] = maxTokens
		}
	}
	if req.Temperature != nil {
		params["temperature"] = *req.Temperature
	}
	if len(tools) > 0 {
		params["tools"] = chatTools(tools, compat)
	} else if compat.toolsWithToolHistory && toolHistory(req.Messages) {
		params["tools"] = []any{}
	}
	wire := spec.wireEffort(level)
	if reasoning {
		switch compat.thinkingFormat {
		case "zai":
			if level != "" {
				params["thinking"] = map[string]any{"type": "enabled", "clear_thinking": false}
				if compat.reasoningEffort {
					params["reasoning_effort"] = wire
				}
			} else {
				params["thinking"] = map[string]any{"type": "disabled"}
			}
		case "qwen":
			params["enable_thinking"] = level != ""
			if level != "" && compat.reasoningEffort {
				params["reasoning_effort"] = wire
			}
		case "qwen-chat-template":
			params["chat_template_kwargs"] = map[string]any{"enable_thinking": level != "", "preserve_thinking": true}
		case "deepseek":
			if level != "" {
				params["thinking"] = map[string]any{"type": "enabled"}
				if compat.reasoningEffort {
					params["reasoning_effort"] = wire
				}
			} else {
				params["thinking"] = map[string]any{"type": "disabled"}
			}
		case "openrouter":
			if level != "" {
				params["reasoning"] = map[string]any{"effort": wire}
			} else {
				params["reasoning"] = map[string]any{"effort": "none"}
			}
		case "together":
			params["reasoning"] = map[string]any{"enabled": level != ""}
			if level != "" && compat.reasoningEffort {
				params["reasoning_effort"] = wire
			}
		case "string-thinking":
			if level != "" {
				params["thinking"] = wire
			} else {
				params["thinking"] = "none"
			}
		case "ant-ling":
			if level != "" {
				params["reasoning"] = map[string]any{"effort": wire}
			}
		default:
			if level != "" && compat.reasoningEffort {
				params["reasoning_effort"] = wire
			}
		}
		if compat.budgetField != "" && level != "" {
			if budget := thinkingBudget(level, maxTokens); budget > 0 {
				params[compat.budgetField] = budget
			}
		}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return nil, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	return body, nil
}

// thinkingBudget is pi-ai's level budget clamped to leave answer room.
func thinkingBudget(level string, ceiling int) int {
	budget := levelBudget(level)
	if ceiling > 0 {
		budget = clampBudget(budget, ceiling)
	}
	return budget
}

// promptCacheKey bounds a session id to OpenAI's 64-character prompt_cache_key.
func promptCacheKey(sessionID string) string {
	if len(sessionID) <= 64 {
		return sessionID
	}
	return sessionID[:64-9] + "-" + shortHash(sessionID)[:8]
}

func isReasoningDetails(signature string) bool {
	if !strings.HasPrefix(signature, "[") {
		return false
	}
	var details []map[string]any
	return json.Unmarshal([]byte(signature), &details) == nil && len(details) > 0
}

func toolHistory(messages []Message) bool {
	for _, message := range messages {
		if message.Role == RoleTool {
			return true
		}
		for _, block := range message.Content {
			if block.Type == BlockToolCall {
				return true
			}
		}
	}
	return false
}

func chatTools(tools []ToolSchema, compat chatCompat) []any {
	var out []any
	for _, tool := range tools {
		schema := tool.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		function := map[string]any{"name": tool.Name, "description": tool.Description, "parameters": schema}
		if compat.strict {
			function["strict"] = false
		}
		out = append(out, map[string]any{"type": "function", "function": function})
	}
	return out
}

// classifyOpenAIError classifies an OpenAI-shaped error the way dsh-llm-pi-ai's
// classifyPiAiError read pi-ai's `<status> <body>` text, with the context-window
// check first as its mapStopReason does. status is 0 for an in-stream error.
func classifyOpenAIError(status int, raw []byte, header http.Header) *Failure {
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	_ = json.Unmarshal(raw, &envelope)
	var fields struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if len(envelope.Error) > 0 && json.Unmarshal(envelope.Error, &fields) != nil {
		_ = json.Unmarshal(envelope.Error, &fields.Message)
	}
	message := fields.Message
	if message == "" {
		message = envelope.Message
	}
	if message == "" {
		message = envelope.Detail
	}
	if message == "" && status != 0 {
		message = strings.TrimSpace(string(raw))
		if len(message) > 500 || !json.Valid(raw) && strings.ContainsAny(message, "<>") {
			message = ""
		}
	}
	if message == "" {
		message = fmt.Sprintf("OpenAI request failed (%d)", status)
	}
	code := fmt.Sprint(fields.Code)
	if fields.Code == nil {
		code = ""
	}
	failure := &Failure{Message: message, Status: status, Code: classifyOpenAIText(status, fields.Type+" "+code+" "+message)}
	if header != nil {
		failure.RetryAfter = retryAfter(header.Get("retry-after"), nowFunc())
		for _, name := range []string{"x-request-id", "request-id"} {
			if id := header.Get(name); id != "" {
				failure.RequestID = id
				break
			}
		}
	}
	return failure
}

var (
	statusAuth        = regexp.MustCompile(`\b(?:401|403)\b`)
	statusRate        = regexp.MustCompile(`\b429\b`)
	textRate          = regexp.MustCompile(`(?i)rate.?limit`)
	statusTooLarge    = regexp.MustCompile(`\b413\b`)
	textTooLarge      = regexp.MustCompile(`(?i)failed to buffer the request body:\s*length limit exceeded|payload too large|request body too large`)
	statusBadRequest  = regexp.MustCompile(`\b400\b`)
	textInvalid       = regexp.MustCompile(`(?i)invalid.?request`)
	statusServer      = regexp.MustCompile(`\b5\d\d\b`)
	textTimeout       = regexp.MustCompile(`(?i)\btime(?:d)?\s*out\b|timeout`)
	textStreamEnded   = regexp.MustCompile(`(?i)stream ended (?:before|without)\b`)
	textNetwork       = regexp.MustCompile(`(?i)\b(?:network|connection|socket|fetch)\b|\bECONN[A-Z]+\b`)
	textSocketClosed  = regexp.MustCompile(`(?i)\b(?:other side closed|HTTP2 request did not get a response|WebSocket closed unexpectedly)\b|\bterminated\b|premature close`)
	leadingHTTPStatus = regexp.MustCompile(`^[45]\d\d\b`)
)

func classifyOpenAIText(status int, detail string) string {
	if matchesAny(contextWindowTexts, detail) {
		return CodeContextWindowExceeded
	}
	statusText := detail
	if status != 0 {
		statusText = strconv.Itoa(status)
	} else if lead := leadingHTTPStatus.FindString(detail); lead != "" {
		statusText = lead
	}
	switch {
	case statusAuth.MatchString(statusText):
		return CodeAuth
	case matchesAny(quotaTexts, detail):
		return CodeQuota
	case statusRate.MatchString(statusText) || textRate.MatchString(detail):
		return CodeRateLimit
	case statusTooLarge.MatchString(statusText) || textTooLarge.MatchString(detail):
		return CodeInvalidRequest
	case statusBadRequest.MatchString(statusText) || textInvalid.MatchString(detail):
		return CodeInvalidRequest
	case statusServer.MatchString(statusText):
		return CodeServer
	case textTimeout.MatchString(detail):
		return CodeTimeout
	case textStreamEnded.MatchString(detail), textNetwork.MatchString(detail), textSocketClosed.MatchString(detail):
		return CodeTransport
	}
	return CodePiAI
}

// --- response ---

type chatBlock struct {
	block     piBlock
	text      strings.Builder
	arguments strings.Builder
	index     int
}

type chatStream struct {
	call          *call
	body          io.ReadCloser
	sse           *sseReader
	compat        chatCompat
	provider      string
	model         string
	contextWindow int

	blocks        []*chatBlock
	text          *chatBlock
	thinking      *chatBlock
	byIndex       map[int]*chatBlock
	byID          map[string]*chatBlock
	details       []map[string]any
	usage         piUsage
	stopReason    string
	errorMessage  string
	hasFinish     bool
	responseID    string
	responseModel string

	pending []Chunk
	done    bool
	err     error
}

func (s *chatStream) Close() error {
	s.done = true
	if s.err == nil {
		s.err = io.EOF
	}
	err := s.body.Close()
	s.call.stop()
	return err
}

func (s *chatStream) Recv() (Chunk, error) {
	for {
		if len(s.pending) > 0 {
			chunk := s.pending[0]
			s.pending = s.pending[1:]
			return chunk, nil
		}
		if s.done {
			return Chunk{}, s.err
		}
		if err := s.step(); err != nil {
			s.done, s.err = true, err
			s.body.Close()
			s.call.stop()
		}
	}
}

func (s *chatStream) open(kind string) *chatBlock {
	block := &chatBlock{block: piBlock{kind: kind}, index: len(s.blocks)}
	s.blocks = append(s.blocks, block)
	blockType := BlockText
	switch kind {
	case "thinking":
		blockType = BlockReasoning
	case "toolCall":
		blockType = BlockToolCall
	}
	s.pending = append(s.pending, Chunk{Type: ChunkBlockStart, Index: block.index, BlockType: blockType})
	return block
}

type chatDelta struct {
	Content          *string           `json:"content"`
	ReasoningContent *string           `json:"reasoning_content"`
	Reasoning        *string           `json:"reasoning"`
	ReasoningText    *string           `json:"reasoning_text"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details"`
	ToolCalls        []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type chatWireUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens     *int `json:"cached_tokens"`
		CacheWriteTokens int  `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	PromptCacheHitTokens    *int `json:"prompt_cache_hit_tokens"`
	CachedTokens            *int `json:"cached_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	ReasoningTokens int `json:"reasoning_tokens"`
}

// parseChunkUsage is pi-ai's: cached input is reported apart from input.
func (u chatWireUsage) usage() piUsage {
	cacheRead := 0
	switch {
	case u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil:
		cacheRead = *u.PromptTokensDetails.CachedTokens
	case u.PromptCacheHitTokens != nil:
		cacheRead = *u.PromptCacheHitTokens
	case u.CachedTokens != nil:
		cacheRead = *u.CachedTokens
	}
	cacheWrite := 0
	if u.PromptTokensDetails != nil {
		cacheWrite = u.PromptTokensDetails.CacheWriteTokens
	}
	input := u.PromptTokens - cacheRead - cacheWrite
	if input < 0 {
		input = 0
	}
	reasoning := u.ReasoningTokens
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	return piUsage{input: input, output: u.CompletionTokens, cacheRead: cacheRead, cacheWrite: cacheWrite, reasoning: reasoning,
		total: input + u.CompletionTokens + cacheRead + cacheWrite}
}

func (s *chatStream) step() error {
	frame, err := s.sse.next()
	if err == io.EOF {
		if s.call.ctx.Err() != nil {
			return s.call.failure(s.call.ctx.Err())
		}
		return s.settle()
	}
	if err != nil {
		return s.call.failure(err)
	}
	if strings.TrimSpace(frame.data) == "[DONE]" {
		return s.settle()
	}
	var chunk struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Error   json.RawMessage `json:"error"`
		Usage   *chatWireUsage  `json:"usage"`
		Choices []struct {
			Delta        *chatDelta     `json:"delta"`
			FinishReason *string        `json:"finish_reason"`
			Usage        *chatWireUsage `json:"usage"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(frame.data), &chunk) != nil {
		return &Failure{Message: "Chat Completions SSE contains invalid JSON", Code: CodeMalformedResponse}
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return classifyOpenAIError(0, []byte(`{"error":`+string(chunk.Error)+`}`), nil)
	}
	if s.responseID == "" {
		s.responseID = chunk.ID
	}
	if chunk.Model != "" && chunk.Model != s.model && s.responseModel == "" {
		s.responseModel = chunk.Model
	}
	if chunk.Usage != nil {
		s.usage = chunk.Usage.usage()
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	if chunk.Usage == nil && choice.Usage != nil {
		s.usage = choice.Usage.usage()
	}
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		s.hasFinish = true
		switch *choice.FinishReason {
		case "stop", "end":
			s.stopReason = "stop"
		case "length":
			s.stopReason = "length"
		case "function_call", "tool_calls":
			s.stopReason = "toolUse"
		default:
			s.stopReason = "error"
			s.errorMessage = "Provider finish_reason: " + *choice.FinishReason
		}
	}
	delta := choice.Delta
	if delta == nil {
		return nil
	}
	for _, field := range []struct {
		name  string
		value *string
	}{{"reasoning_content", delta.ReasoningContent}, {"reasoning", delta.Reasoning}, {"reasoning_text", delta.ReasoningText}} {
		if field.value == nil || *field.value == "" {
			continue
		}
		if s.thinking == nil {
			s.thinking = s.open("thinking")
			s.thinking.block.thinkingSignature = field.name
		}
		s.thinking.text.WriteString(*field.value)
		s.pending = append(s.pending, Chunk{Type: ChunkReasoningDelta, Index: s.thinking.index, Text: *field.value})
		break
	}
	for _, raw := range delta.ReasoningDetails {
		var detail map[string]any
		if json.Unmarshal(raw, &detail) != nil || detail == nil {
			continue
		}
		if _, ok := detail["type"].(string); !ok {
			continue
		}
		if s.thinking == nil {
			s.thinking = s.open("thinking")
		}
		s.appendDetail(detail)
	}
	if delta.Content != nil && *delta.Content != "" {
		if s.text == nil {
			s.text = s.open("text")
		}
		s.text.text.WriteString(*delta.Content)
		s.pending = append(s.pending, Chunk{Type: ChunkTextDelta, Index: s.text.index, Text: *delta.Content})
	}
	for _, call := range delta.ToolCalls {
		var block *chatBlock
		if call.Index != nil {
			block = s.byIndex[*call.Index]
		}
		if block == nil && call.ID != "" {
			block = s.byID[call.ID]
		}
		name := ""
		if call.Function != nil {
			name = call.Function.Name
		}
		first := false
		if block == nil {
			block = s.open("toolCall")
			block.block.id, block.block.name = call.ID, name
			first = true
		}
		if call.Index != nil {
			if s.byIndex == nil {
				s.byIndex = map[int]*chatBlock{}
			}
			s.byIndex[*call.Index] = block
		}
		if call.ID != "" {
			if s.byID == nil {
				s.byID = map[string]*chatBlock{}
			}
			s.byID[call.ID] = block
			if block.block.id == "" {
				block.block.id = call.ID
			}
		}
		if block.block.name == "" && name != "" {
			block.block.name = name
			first = true
		}
		argumentsDelta := ""
		if call.Function != nil {
			argumentsDelta = call.Function.Arguments
			block.arguments.WriteString(argumentsDelta)
		}
		chunk := Chunk{Type: ChunkToolCallDelta, Index: block.index, ID: block.block.id, ArgumentsDelta: argumentsDelta}
		if first {
			chunk.Name = block.block.name
		}
		s.pending = append(s.pending, chunk)
	}
	return nil
}

// appendDetail merges streamed reasoning_details: consecutive text or summary
// deltas of one entry join, encrypted entries stay discrete.
func (s *chatStream) appendDetail(detail map[string]any) {
	if n := len(s.details); n > 0 {
		last := s.details[n-1]
		if last["type"] == detail["type"] && last["index"] == detail["index"] {
			for _, field := range []string{"text", "summary"} {
				if add, ok := detail[field].(string); ok {
					if have, ok := last[field].(string); ok {
						last[field] = have + add
						return
					}
				}
			}
		}
	}
	s.details = append(s.details, detail)
}

func (s *chatStream) settle() error {
	if s.thinking != nil && s.details != nil {
		raw, _ := json.Marshal(s.details)
		s.thinking.block.thinkingSignature = string(raw)
	}
	var blocks []piBlock
	var argumentsError string
	for _, block := range s.blocks {
		block.block.text = block.text.String()
		switch block.block.kind {
		case "text":
			settled := Block{Type: BlockText, Text: block.block.text}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: block.index, Block: &settled})
		case "thinking":
			settled := Block{Type: BlockReasoning, Text: block.block.text}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: block.index, Block: &settled})
		case "toolCall":
			arguments, err := compactArguments(block.arguments.String())
			if err != nil {
				if argumentsError == "" {
					argumentsError = fmt.Sprintf("Tool call %q: %v", block.block.name, err)
				}
				blocks = append(blocks, block.block)
				continue
			}
			block.block.arguments = arguments
			settled := Block{Type: BlockToolCall, ID: block.block.id, Name: block.block.name, Arguments: arguments}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: block.index, Block: &settled})
		}
		blocks = append(blocks, block.block)
	}
	if !s.hasFinish && !s.compat.finishReason {
		s.stopReason = "stop"
		for _, block := range s.blocks {
			if block.block.kind == "toolCall" {
				s.stopReason = "toolUse"
			}
		}
	}
	// Tokens consumed before a failure are billed: usage comes first (stream.ts).
	s.pending = append(s.pending, s.usage.chunk())
	if s.stopReason == "error" {
		return &Failure{Message: s.errorMessage, Code: classifyOpenAIText(0, s.errorMessage)}
	}
	if s.stopReason == "" {
		return &Failure{Message: "Stream ended without finish_reason", Code: CodeTransport}
	}
	if argumentsError != "" && s.stopReason != "length" {
		return &Failure{Message: argumentsError, Code: CodeMalformedResponse}
	}
	finish, failure := piFinish(s.stopReason, len(s.blocks), s.usage, s.contextWindow, s.model, "")
	if failure != nil {
		return failure
	}
	replay := piReplay(piAPIChat, s.provider, s.model, s.responseModel, s.responseID, s.stopReason, blocks)
	s.pending = append(s.pending, Chunk{Type: ChunkFinish, Finish: finish, ReplayState: replay})
	s.done, s.err = true, io.EOF
	s.body.Close()
	s.call.stop()
	return nil
}

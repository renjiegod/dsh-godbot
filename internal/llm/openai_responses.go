// OpenAI Responses request building and stream handling adapted from
// @earendil-works/pi-ai 1.6.0 (MIT) api/openai-responses.js and
// api/openai-responses-shared.js, as dsh 0.2.2-rc.5 routed it (dsh-llm-pi-ai). See
// THIRD_PARTY_NOTICES.

package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// responsesMinOutputTokens is pi-ai's OPENAI_RESPONSES_MIN_OUTPUT_TOKENS.
const responsesMinOutputTokens = 16

// pi-ai's providers whose Responses tool-call ids keep their item part.
var responsesToolCallProviders = map[string]bool{"openai": true, "openai-codex": true, "opencode": true}

type responsesClient struct {
	config Config
	base   string
	http   *http.Client
}

func newResponsesClient(config Config) (*responsesClient, error) {
	base, err := validBaseURL(config.BaseURL)
	if err != nil {
		return nil, err
	}
	return &responsesClient{config: config, base: base, http: noRedirects(config.HTTPClient)}, nil
}

func (c *responsesClient) Protocol() Protocol { return OpenAIResponses }

func (c *responsesClient) compat(spec ModelSpec) responsesCompat {
	return responsesCompat{developerRole: true, maxOutputTokens: true, promptCacheKey: "auto"}.with(c.config.Compat).with(spec.Compat)
}

func (c *responsesClient) Stream(ctx context.Context, req Request) (Stream, error) {
	if req.Model == "" {
		return nil, &Failure{Message: "a model request names no model", Code: CodeInvalidRequest}
	}
	if len(req.Stop) > 0 {
		return nil, &Failure{Message: "the OpenAI clients do not support stop sequences (dsh's pi-ai routes refused them too)", Code: CodeUnsupportedOption}
	}
	spec := c.config.spec(req.Model)
	body, err := c.encode(ctx, req, spec, c.compat(spec))
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	if req.SessionID != "" && !c.config.OmitSessionHeader {
		header.Set(SessionHeader, req.SessionID)
	}
	resp, lifecycle, err := postStream(ctx, c.http, c.config, c.base+"/responses", body, header, AuthBearer)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		lifecycle.stop()
		return nil, classifyOpenAIError(resp.StatusCode, readError(resp), resp.Header)
	}
	reader := pulseBody{ReadCloser: resp.Body, call: lifecycle}
	return &responsesStream{call: lifecycle, body: reader, sse: newSSEReader(reader, lifecycle.pulse), provider: c.config.provider(req),
		model: req.Model, contextWindow: spec.ContextWindow, slots: map[int]*responsesSlot{}}, nil
}

// --- request ---

var responsesIDPart = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func normalizeIDPart(part string) string {
	part = responsesIDPart.ReplaceAllString(part, "_")
	if len(part) > 64 {
		part = part[:64]
	}
	return strings.TrimRight(part, "_")
}

// textSignature is pi-ai's v1 text signature: the output message id and phase.
type textSignature struct {
	V     int    `json:"v"`
	ID    string `json:"id"`
	Phase string `json:"phase,omitempty"`
}

func parseTextSignature(signature string) (id, phase string) {
	if signature == "" {
		return "", ""
	}
	if strings.HasPrefix(signature, "{") {
		var parsed textSignature
		if json.Unmarshal([]byte(signature), &parsed) == nil && parsed.V == 1 && parsed.ID != "" {
			if parsed.Phase == "commentary" || parsed.Phase == "final_answer" {
				return parsed.ID, parsed.Phase
			}
			return parsed.ID, ""
		}
	}
	return signature, ""
}

func (c *responsesClient) encode(ctx context.Context, req Request, spec ModelSpec, compat responsesCompat) ([]byte, error) {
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
	target := piTarget{api: piAPIResponses, provider: provider, model: req.Model, acceptsImages: spec.AcceptsImages()}
	normalize := func(id string, source piMessage) string {
		if !responsesToolCallProviders[provider] {
			return normalizeIDPart(id)
		}
		call, item, ok := strings.Cut(id, "|")
		if !ok {
			return normalizeIDPart(id)
		}
		foreign := source.provider != provider || source.api != piAPIResponses
		var itemID string
		if foreign {
			itemID = "fc_" + shortHash(item)
			if len(itemID) > 64 {
				itemID = itemID[:64]
			}
		} else {
			itemID = normalizeIDPart(item)
		}
		if !strings.HasPrefix(itemID, "fc_") {
			itemID = normalizeIDPart("fc_" + itemID)
		}
		return normalizeIDPart(call) + "|" + itemID
	}
	transformed := transform(messages, target, normalize)
	instructionRole := "system"
	if reasoning && compat.developerRole {
		instructionRole = "developer"
	}
	var input []any
	msgIndex := 0
	for sourceIndex, message := range transformed {
		leading := sourceIndex == 0 && message.role == "system"
		switch message.role {
		case "system":
			if message.text != "" {
				input = append(input, map[string]any{"role": instructionRole, "content": message.text})
			}
		case "user":
			var content []any
			for _, part := range message.parts {
				if part.image != nil {
					content = append(content, map[string]any{"type": "input_image", "detail": "auto", "image_url": dataURL(part.image)})
				} else {
					content = append(content, map[string]any{"type": "input_text", "text": part.text})
				}
			}
			if len(content) == 0 {
				continue
			}
			input = append(input, map[string]any{"role": "user", "content": content})
		case "assistant":
			same := message.provider == provider && message.api == piAPIResponses
			sameModel := same && message.model == req.Model
			differentModel := same && message.model != req.Model
			var output []any
			textIndex := 0
			for _, block := range message.blocks {
				switch block.kind {
				case "thinking":
					if block.thinkingSignature != "" {
						var item json.RawMessage
						if json.Unmarshal([]byte(block.thinkingSignature), &item) == nil {
							output = append(output, item)
						}
					}
				case "text":
					id, phase := parseTextSignature(block.textSignature)
					fallback := fmt.Sprintf("msg_pi_%d", msgIndex)
					if textIndex > 0 {
						fallback = fmt.Sprintf("msg_pi_%d_%d", msgIndex, textIndex)
					}
					textIndex++
					switch {
					case id == "":
						id = fallback
					case len(id) > 64:
						id = "msg_" + shortHash(id)
					}
					item := map[string]any{"type": "message", "role": "assistant", "status": "completed", "id": id,
						"content": []any{map[string]any{"type": "output_text", "text": block.text, "annotations": []any{}}}}
					if phase != "" {
						item["phase"] = phase
					}
					output = append(output, item)
				case "toolCall":
					call, item, _ := strings.Cut(block.id, "|")
					if differentModel || !strings.HasPrefix(item, "fc_") {
						item = ""
					}
					arguments, err := compactArguments(block.arguments)
					if err != nil {
						arguments = "{}"
					}
					entry := map[string]any{"type": "function_call", "call_id": call, "name": block.name, "arguments": arguments}
					if item != "" {
						entry["id"] = item
					}
					if sameModel && block.namespace != "" {
						entry["namespace"] = block.namespace
					}
					output = append(output, entry)
				}
			}
			if len(output) > 0 {
				input = append(input, output...)
			}
		case "toolResult":
			call, _, _ := strings.Cut(message.toolCallID, "|")
			input = append(input, map[string]any{"type": "function_call_output", "call_id": call, "output": responsesToolOutput(message.parts, spec.AcceptsImages())})
		}
		if !leading {
			msgIndex++
		}
	}
	if input == nil {
		input = []any{}
	}
	params := map[string]any{"model": req.Model, "input": input, "stream": true, "store": false}
	if req.SessionID != "" && compat.promptCacheKey != "disabled" {
		params["prompt_cache_key"] = promptCacheKey(req.SessionID)
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = spec.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = c.config.DefaultMaxTokens
	}
	if maxTokens > 0 && compat.maxOutputTokens {
		if maxTokens < responsesMinOutputTokens {
			maxTokens = responsesMinOutputTokens
		}
		params["max_output_tokens"] = maxTokens
	}
	if req.Temperature != nil {
		params["temperature"] = *req.Temperature
	}
	if len(tools) > 0 {
		var wire []any
		for _, tool := range tools {
			schema := tool.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			function := map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": schema}
			if compat.strict {
				function["strict"] = false
			}
			wire = append(wire, function)
		}
		params["tools"] = wire
	}
	if reasoning {
		if level != "" {
			params["reasoning"] = map[string]any{"effort": spec.wireEffort(level), "summary": "auto"}
			params["include"] = []string{"reasoning.encrypted_content"}
		} else {
			params["reasoning"] = map[string]any{"effort": "none"}
		}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return nil, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	return body, nil
}

// responsesToolOutput is convertToolResultOutput: text, or text and images for a
// vision model.
func responsesToolOutput(parts []piPart, acceptsImages bool) any {
	text := partsText(parts, "\n")
	withImages := hasImage(parts)
	if !withImages || !acceptsImages {
		switch {
		case strings.TrimSpace(text) != "":
			return text
		case withImages:
			return "(see attached image)"
		default:
			return "(no tool output)"
		}
	}
	var output []any
	if strings.TrimSpace(text) != "" {
		output = append(output, map[string]any{"type": "input_text", "text": text})
	}
	for _, part := range parts {
		if part.image != nil {
			output = append(output, map[string]any{"type": "input_image", "detail": "auto", "image_url": dataURL(part.image)})
		}
	}
	return output
}

// --- response ---

type responsesSlot struct {
	block     piBlock
	index     int
	arguments strings.Builder
	finished  bool
}

type responsesStream struct {
	call          *call
	body          io.ReadCloser
	sse           *sseReader
	provider      string
	model         string
	contextWindow int

	slots      map[int]*responsesSlot
	order      []*responsesSlot
	usage      piUsage
	stopReason string
	responseID string
	terminal   bool

	pending []Chunk
	done    bool
	err     error
}

func (s *responsesStream) Close() error {
	s.done = true
	if s.err == nil {
		s.err = io.EOF
	}
	err := s.body.Close()
	s.call.stop()
	return err
}

func (s *responsesStream) Recv() (Chunk, error) {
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

type responsesItem struct {
	Type      string                  `json:"type"`
	ID        string                  `json:"id"`
	CallID    string                  `json:"call_id"`
	Name      string                  `json:"name"`
	Arguments string                  `json:"arguments"`
	Namespace string                  `json:"namespace"`
	Phase     string                  `json:"phase"`
	Summary   []struct{ Text string } `json:"summary"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	EncryptedContent string `json:"encrypted_content"`
}

type responsesResponse struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		TotalTokens        int `json:"total_tokens"`
		InputTokensDetails *struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
	Output []json.RawMessage `json:"output"`
}

type responsesEvent struct {
	Type        string             `json:"type"`
	OutputIndex int                `json:"output_index"`
	Delta       string             `json:"delta"`
	Arguments   *string            `json:"arguments"`
	Item        json.RawMessage    `json:"item"`
	Response    *responsesResponse `json:"response"`
	Code        any                `json:"code"`
	Message     json.RawMessage    `json:"message"`
}

func (s *responsesStream) create(outputIndex int, item responsesItem) *responsesSlot {
	var slot *responsesSlot
	switch item.Type {
	case "reasoning":
		slot = &responsesSlot{block: piBlock{kind: "thinking"}}
	case "message":
		if item.Phase == "final_answer" {
			s.stopReason = "stop"
		}
		slot = &responsesSlot{block: piBlock{kind: "text"}}
	case "function_call":
		slot = &responsesSlot{block: piBlock{kind: "toolCall", id: item.CallID + "|" + item.ID, name: item.Name, namespace: item.Namespace}}
		slot.arguments.WriteString(item.Arguments)
	default:
		return nil
	}
	slot.index = len(s.order)
	s.order = append(s.order, slot)
	s.slots[outputIndex] = slot
	blockType := map[string]BlockType{"thinking": BlockReasoning, "text": BlockText, "toolCall": BlockToolCall}[slot.block.kind]
	s.pending = append(s.pending, Chunk{Type: ChunkBlockStart, Index: slot.index, BlockType: blockType})
	if slot.block.kind == "toolCall" {
		s.pending = append(s.pending, Chunk{Type: ChunkToolCallDelta, Index: slot.index, ID: slot.block.id, Name: slot.block.name, ArgumentsDelta: item.Arguments})
	}
	return slot
}

func (s *responsesStream) slot(outputIndex int, kind string) *responsesSlot {
	slot := s.slots[outputIndex]
	if slot == nil || slot.block.kind != kind {
		return nil
	}
	return slot
}

func (s *responsesStream) step() error {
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
	var event responsesEvent
	if json.Unmarshal([]byte(frame.data), &event) != nil {
		return &Failure{Message: "Responses SSE contains invalid JSON", Code: CodeMalformedResponse}
	}
	switch event.Type {
	case "response.created":
		if event.Response != nil {
			s.responseID = event.Response.ID
		}
	case "response.output_item.added":
		var item responsesItem
		if json.Unmarshal(event.Item, &item) == nil {
			s.create(event.OutputIndex, item)
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if slot := s.slot(event.OutputIndex, "thinking"); slot != nil {
			slot.block.text += event.Delta
			s.pending = append(s.pending, Chunk{Type: ChunkReasoningDelta, Index: slot.index, Text: event.Delta})
		}
	case "response.reasoning_summary_part.done":
		if slot := s.slot(event.OutputIndex, "thinking"); slot != nil {
			slot.block.text += "\n\n"
			s.pending = append(s.pending, Chunk{Type: ChunkReasoningDelta, Index: slot.index, Text: "\n\n"})
		}
	case "response.output_text.delta", "response.refusal.delta":
		if slot := s.slot(event.OutputIndex, "text"); slot != nil {
			slot.block.text += event.Delta
			s.pending = append(s.pending, Chunk{Type: ChunkTextDelta, Index: slot.index, Text: event.Delta})
		}
	case "response.function_call_arguments.delta":
		if slot := s.slot(event.OutputIndex, "toolCall"); slot != nil {
			slot.arguments.WriteString(event.Delta)
			s.pending = append(s.pending, Chunk{Type: ChunkToolCallDelta, Index: slot.index, ID: slot.block.id, ArgumentsDelta: event.Delta})
		}
	case "response.function_call_arguments.done":
		if slot := s.slot(event.OutputIndex, "toolCall"); slot != nil && event.Arguments != nil {
			s.replaceArguments(slot, *event.Arguments)
		}
	case "response.output_item.done":
		var item responsesItem
		if json.Unmarshal(event.Item, &item) != nil {
			return nil
		}
		if item.Type == "message" && item.Phase == "final_answer" {
			s.stopReason = "stop"
		}
		slot := s.slots[event.OutputIndex]
		if slot == nil {
			slot = s.create(event.OutputIndex, item)
		}
		if slot == nil {
			return nil
		}
		switch {
		case item.Type == "reasoning" && slot.block.kind == "thinking":
			var summary, content []string
			for _, part := range item.Summary {
				summary = append(summary, part.Text)
			}
			for _, part := range item.Content {
				content = append(content, part.Text)
			}
			if text := strings.Join(summary, "\n\n"); text != "" {
				slot.block.text = text
			} else if text := strings.Join(content, "\n\n"); text != "" {
				slot.block.text = text
			}
			slot.block.thinkingSignature = string(event.Item)
		case item.Type == "message" && slot.block.kind == "text":
			var text strings.Builder
			for _, part := range item.Content {
				if part.Type == "output_text" {
					text.WriteString(part.Text)
				} else {
					text.WriteString(part.Refusal)
				}
			}
			slot.block.text = text.String()
			signature, _ := json.Marshal(textSignature{V: 1, ID: item.ID, Phase: item.Phase})
			slot.block.textSignature = string(signature)
		case item.Type == "function_call" && slot.block.kind == "toolCall":
			if item.Arguments != "" {
				s.replaceArguments(slot, item.Arguments)
			}
			if item.Namespace != "" {
				slot.block.namespace = item.Namespace
			}
		default:
			return nil
		}
		slot.finished = true
		delete(s.slots, event.OutputIndex)
	case "response.completed", "response.incomplete":
		s.finalize(event.Response)
	case "error":
		var message string
		_ = json.Unmarshal(event.Message, &message)
		return &Failure{Message: fmt.Sprintf("Error Code %v: %s", event.Code, message), Code: classifyOpenAIText(0, message)}
	case "response.failed":
		s.terminal = true
		message := "Unknown error (no error details in response)"
		if event.Response != nil {
			switch {
			case event.Response.Error != nil:
				code := event.Response.Error.Code
				if code == "" {
					code = "unknown"
				}
				detail := event.Response.Error.Message
				if detail == "" {
					detail = "no message"
				}
				message = code + ": " + detail
			case event.Response.IncompleteDetails != nil && event.Response.IncompleteDetails.Reason != "":
				message = "incomplete: " + event.Response.IncompleteDetails.Reason
			}
		}
		return &Failure{Message: message, Code: classifyOpenAIText(0, message)}
	}
	return nil
}

// replaceArguments takes the provider's complete arguments, streaming only the
// part a client has not seen yet.
func (s *responsesStream) replaceArguments(slot *responsesSlot, arguments string) {
	have := slot.arguments.String()
	if arguments == have {
		return
	}
	if strings.HasPrefix(arguments, have) {
		delta := arguments[len(have):]
		s.pending = append(s.pending, Chunk{Type: ChunkToolCallDelta, Index: slot.index, ID: slot.block.id, ArgumentsDelta: delta})
	}
	slot.arguments.Reset()
	slot.arguments.WriteString(arguments)
}

func (s *responsesStream) finalize(response *responsesResponse) {
	s.terminal = true
	if response == nil {
		s.stopReason = "stop"
		return
	}
	if response.ID != "" {
		s.responseID = response.ID
	}
	// Encrypted reasoning that only arrives on the final response is kept.
	for _, raw := range response.Output {
		var item responsesItem
		if json.Unmarshal(raw, &item) != nil || item.Type != "reasoning" || item.EncryptedContent == "" {
			continue
		}
		for _, slot := range s.order {
			if slot.block.kind != "thinking" || slot.block.thinkingSignature == "" {
				continue
			}
			var stored map[string]any
			if json.Unmarshal([]byte(slot.block.thinkingSignature), &stored) != nil || stored["id"] != item.ID || stored["encrypted_content"] != nil {
				continue
			}
			stored["encrypted_content"] = item.EncryptedContent
			updated, _ := json.Marshal(stored)
			slot.block.thinkingSignature = string(updated)
		}
	}
	if usage := response.Usage; usage != nil {
		cached, written := 0, 0
		if usage.InputTokensDetails != nil {
			cached, written = usage.InputTokensDetails.CachedTokens, usage.InputTokensDetails.CacheWriteTokens
		}
		input := usage.InputTokens - cached - written
		if input < 0 {
			input = 0
		}
		reasoning := 0
		if usage.OutputTokensDetails != nil {
			reasoning = usage.OutputTokensDetails.ReasoningTokens
		}
		s.usage = piUsage{input: input, output: usage.OutputTokens, cacheRead: cached, cacheWrite: written, reasoning: reasoning, total: usage.TotalTokens}
	}
	reason := ""
	if response.IncompleteDetails != nil {
		reason = response.IncompleteDetails.Reason
	}
	switch response.Status {
	case "", "completed", "in_progress", "queued":
		s.stopReason = "stop"
	case "incomplete":
		if reason == "max_output_tokens" {
			s.stopReason = "length"
		} else {
			s.stopReason = "error:" + map[bool]string{true: "Response incomplete: " + reason, false: "Response incomplete without a provider reason"}[reason != ""]
		}
	default:
		s.stopReason = "error:"
	}
	if s.stopReason == "stop" {
		for _, slot := range s.order {
			if slot.block.kind == "toolCall" {
				s.stopReason = "toolUse"
				break
			}
		}
	}
}

func (s *responsesStream) settle() error {
	if !s.terminal {
		s.pending = append(s.pending, s.usage.chunk())
		return &Failure{Message: "OpenAI Responses stream ended before a terminal response event", Code: CodeTransport}
	}
	stopReason, errorMessage, _ := strings.Cut(s.stopReason, ":")
	if strings.HasPrefix(s.stopReason, "error:") {
		stopReason = "error"
	}
	var blocks []piBlock
	var argumentsError string
	for _, slot := range s.order {
		switch slot.block.kind {
		case "text":
			settled := Block{Type: BlockText, Text: slot.block.text}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: slot.index, Block: &settled})
		case "thinking":
			settled := Block{Type: BlockReasoning, Text: slot.block.text}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: slot.index, Block: &settled})
		case "toolCall":
			if stopReason == "toolUse" && !slot.finished {
				s.pending = append(s.pending, s.usage.chunk())
				return &Failure{Message: fmt.Sprintf("OpenAI Responses stream completed with an unfinished tool call: %s (%s)", slot.block.name, slot.block.id), Code: CodeTransport}
			}
			arguments, err := compactArguments(slot.arguments.String())
			if err != nil {
				if argumentsError == "" {
					argumentsError = fmt.Sprintf("Tool call %q: %v", slot.block.name, err)
				}
				blocks = append(blocks, slot.block)
				continue
			}
			slot.block.arguments = arguments
			settled := Block{Type: BlockToolCall, ID: slot.block.id, Name: slot.block.name, Arguments: arguments}
			s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: slot.index, Block: &settled})
		}
		blocks = append(blocks, slot.block)
	}
	s.pending = append(s.pending, s.usage.chunk())
	if stopReason == "error" {
		if errorMessage == "" {
			errorMessage = "Provider returned an error stop reason"
		}
		return &Failure{Message: errorMessage, Code: classifyOpenAIText(0, errorMessage)}
	}
	if argumentsError != "" && stopReason != "length" {
		return &Failure{Message: argumentsError, Code: CodeMalformedResponse}
	}
	finish, failure := piFinish(stopReason, len(s.order), s.usage, s.contextWindow, s.model, "")
	if failure != nil {
		return failure
	}
	replay := piReplay(piAPIResponses, s.provider, s.model, "", s.responseID, stopReason, blocks)
	s.pending = append(s.pending, Chunk{Type: ChunkFinish, Finish: finish, ReplayState: replay})
	s.done, s.err = true, io.EOF
	s.body.Close()
	s.call.stop()
	return nil
}

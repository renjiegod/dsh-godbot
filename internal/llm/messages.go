// Messages-wire stream translation adapted from @deepseek-ai/dsh-llm-deepseek
// 0.2.2-rc.5 (MIT): translate.ts, sse.ts, transport.ts, replay.ts. See THIRD_PARTY_NOTICES.

package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// messagesClient speaks the Anthropic Messages wire. The response translation is a
// port of dsh's Messages-wire adapter (dsh-llm-deepseek translate.ts, sse.ts,
// transport.ts) so that chunk order, failure codes and the empty/refused/truncated
// cases match what the frozen JS host's turn engine saw.
type messagesClient struct {
	protocol   Protocol
	replayKind string
	root       string
	config     Config
	http       *http.Client
}

func newMessagesClient(protocol Protocol, replayKind string, config Config) (*messagesClient, error) {
	root, err := messagesRoot(config.BaseURL)
	if err != nil {
		return nil, err
	}
	return &messagesClient{protocol: protocol, replayKind: replayKind, root: root, config: config, http: noRedirects(config.HTTPClient)}, nil
}

func (c *messagesClient) Protocol() Protocol { return c.protocol }

func (c *messagesClient) Stream(ctx context.Context, req Request) (Stream, error) {
	body, err := c.encode(ctx, req)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("anthropic-version", "2023-06-01")
	if req.SessionID != "" && !c.config.OmitSessionHeader {
		header.Set(SessionHeader, req.SessionID)
	}
	return openMessagesStream(ctx, c.http, c.config, c.root+"/messages", body, header, req.Model, c.replayKind)
}

// openMessagesStream posts a Messages request and returns its translated stream.
// A non-2xx answer is classified by ClassifyHTTP.
func openMessagesStream(ctx context.Context, client *http.Client, config Config, endpoint string, body []byte, extra http.Header, model, replayKind string) (Stream, error) {
	resp, lifecycle, err := postStream(ctx, client, config, endpoint, body, extra, AuthXAPIKey)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		lifecycle.stop()
		return nil, classifyMessagesError(resp.StatusCode, readError(resp), resp.Header)
	}
	return newMessagesStream(lifecycle, resp.Body, model, replayKind), nil
}

// postStream sends one streaming POST with the route's headers and starts its
// lifecycle. The caller owns the response body and must stop the lifecycle.
func postStream(ctx context.Context, client *http.Client, config Config, endpoint string, body []byte, extra http.Header, auth AuthScheme) (*http.Response, *call, error) {
	lifecycle := newCall(ctx, config.idleTimeout())
	httpReq, err := http.NewRequestWithContext(lifecycle.ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		lifecycle.stop()
		return nil, nil, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	httpReq.Header.Set("user-agent", config.userAgent())
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "text/event-stream")
	config.authorize(httpReq.Header, auth)
	for name, values := range extra {
		for _, value := range values {
			httpReq.Header.Add(name, value)
		}
	}
	for name, value := range config.Headers {
		httpReq.Header.Set(name, value)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		failure := lifecycle.failure(err)
		lifecycle.stop()
		return nil, nil, failure
	}
	lifecycle.pulse()
	return resp, lifecycle, nil
}

// classifyMessagesError reads a Messages error envelope. A gateway that does not
// answer JSON leaves the status authoritative.
func classifyMessagesError(status int, raw []byte, header http.Header) *Failure {
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	code, _ := envelope.Error.Code.(string)
	return ClassifyHTTP(status, envelope.Error.Type, code, envelope.Error.Message, header)
}

// --- request encoding ---

type wireMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type wireText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type wireImage struct {
	Type   string `json:"type"`
	Source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

type wireThinking struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type wireToolUse struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type wireToolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   []any  `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type wireRequest struct {
	Model         string        `json:"model"`
	MaxTokens     int           `json:"max_tokens"`
	System        []wireText    `json:"system,omitempty"`
	Messages      []wireMessage `json:"messages"`
	Tools         []wireTool    `json:"tools,omitempty"`
	Temperature   *float64      `json:"temperature,omitempty"`
	StopSequences []string      `json:"stop_sequences,omitempty"`
	Stream        bool          `json:"stream"`
	Thinking      *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens,omitempty"`
		Display      string `json:"display,omitempty"`
	} `json:"thinking,omitempty"`
	OutputConfig *struct {
		Effort string `json:"effort"`
	} `json:"output_config,omitempty"`
}

// thinking maps a reasoning level the way pi-ai's Anthropic route did
// (anthropic-messages.js streamSimple): a level asks for budgeted thinking, or
// adaptive thinking with an output effort on models whose compat forces it; "off"
// on a reasoning model disables thinking. Thinking drops the temperature.
func (c *messagesClient) thinking(out *wireRequest, req Request, spec ModelSpec) {
	reasoning, level := reasoningOf(spec, req.ReasoningEffort)
	if !reasoning {
		return
	}
	type thinking = struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens,omitempty"`
		Display      string `json:"display,omitempty"`
	}
	if level == "" {
		out.Thinking = &thinking{Type: "disabled"}
		return
	}
	out.Temperature = nil
	compat := c.config.Compat
	if spec.Compat != nil && spec.Compat.ForceAdaptiveThinking != nil {
		compat = spec.Compat
	}
	if compat != nil && compat.ForceAdaptiveThinking != nil && *compat.ForceAdaptiveThinking {
		effort := spec.wireEffort(level)
		switch effort {
		case "minimal":
			effort = "low"
		case "low", "medium", "high", "xhigh", "max":
		default:
			if effort == level {
				effort = "high"
			}
		}
		out.Thinking = &thinking{Type: "adaptive", Display: "summarized"}
		out.OutputConfig = &struct {
			Effort string `json:"effort"`
		}{Effort: effort}
		return
	}
	budget := levelBudget(level)
	maxTokens := out.MaxTokens
	if req.MaxTokens > 0 {
		// adjustMaxTokensForThinking: room for the budget on top of the answer.
		maxTokens = req.MaxTokens + budget
		if spec.MaxTokens > 0 && maxTokens > spec.MaxTokens {
			maxTokens = spec.MaxTokens
		}
	}
	out.MaxTokens = maxTokens
	budget = clampBudget(budget, maxTokens)
	if budget == 0 {
		budget = 1024
	}
	out.Thinking = &thinking{Type: "enabled", BudgetTokens: budget, Display: "summarized"}
}

// levelBudget is pi-ai's DEFAULT_THINKING_BUDGETS; xhigh and max clamp to high.
func levelBudget(level string) int {
	switch level {
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	default:
		return 16384
	}
}

// clampBudget leaves at least 1024 answer tokens under ceiling.
func clampBudget(budget, ceiling int) int {
	room := ceiling - 1024
	if room < 0 {
		room = 0
	}
	if budget > room {
		return room
	}
	return budget
}

func unsupported(format string, args ...any) *Failure {
	return &Failure{Message: fmt.Sprintf(format, args...), Code: CodeUnsupportedContent}
}

func (c *messagesClient) encode(ctx context.Context, req Request) ([]byte, error) {
	if req.Model == "" {
		return nil, &Failure{Message: "a model request names no model", Code: CodeInvalidRequest}
	}
	spec := c.config.spec(req.Model)
	out := wireRequest{Model: req.Model, MaxTokens: req.MaxTokens, Temperature: req.Temperature, StopSequences: req.Stop, Stream: true}
	if out.MaxTokens <= 0 {
		out.MaxTokens = spec.MaxTokens
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = c.config.DefaultMaxTokens
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = DefaultMaxTokens
	}
	c.thinking(&out, req, spec)
	if req.System != "" {
		out.System = append(out.System, wireText{Type: "text", Text: req.System})
	}
	var pendingResults []any
	flushResults := func() {
		if len(pendingResults) > 0 {
			out.Messages = append(out.Messages, wireMessage{Role: "user", Content: pendingResults})
			pendingResults = nil
		}
	}
	for _, message := range req.Messages {
		switch message.Role {
		case RoleSystem:
			for _, block := range message.Content {
				if block.Type == BlockText && block.Text != "" {
					out.System = append(out.System, wireText{Type: "text", Text: block.Text})
				}
			}
		case RoleTool:
			if message.ToolCallID == "" {
				return nil, &Failure{Message: "a tool result names no tool call", Code: CodeInvalidRequest}
			}
			content, err := c.userContent(ctx, req, message.Content)
			if err != nil {
				return nil, err
			}
			pendingResults = append(pendingResults, wireToolResult{Type: "tool_result", ToolUseID: message.ToolCallID, Content: content, IsError: message.IsError})
		case RoleUser, RoleDeveloper:
			content, err := c.userContent(ctx, req, message.Content)
			if err != nil {
				return nil, err
			}
			if len(pendingResults) > 0 {
				// Tool results lead the user turn that follows the tool calls.
				pendingResults = append(pendingResults, content...)
				flushResults()
				continue
			}
			if len(content) > 0 {
				out.Messages = append(out.Messages, wireMessage{Role: "user", Content: content})
			}
		case RoleAssistant:
			flushResults()
			content, err := c.assistantContent(req.Model, message)
			if err != nil {
				return nil, err
			}
			if len(content) > 0 {
				out.Messages = append(out.Messages, wireMessage{Role: "assistant", Content: content})
			}
		default:
			return nil, &Failure{Message: fmt.Sprintf("unknown message role %q", message.Role), Code: CodeInvalidRequest}
		}
	}
	flushResults()
	for _, tool := range req.Tools {
		schema := tool.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out.Tools = append(out.Tools, wireTool{Name: tool.Name, Description: tool.Description, InputSchema: schema})
	}
	return json.Marshal(out)
}

// userContent encodes user, developer and tool-result content. File blocks and
// offloaded images never reach an adapter: request assembly (P2 step 3) projects
// them to handle text first, as dsh does.
func (c *messagesClient) userContent(ctx context.Context, req Request, blocks []Block) ([]any, error) {
	content := []any{}
	for _, block := range blocks {
		switch block.Type {
		case BlockText:
			if block.Text != "" {
				content = append(content, wireText{Type: "text", Text: block.Text})
			}
		case BlockImage:
			if block.Offloaded {
				return nil, unsupported("an offloaded image must be projected to its placeholder text before the request")
			}
			if req.ResolveImage == nil {
				return nil, unsupported("the request has image content but no image resolver")
			}
			image, err := req.ResolveImage(ctx, block.Attachment)
			if err != nil {
				return nil, unsupported("image attachment could not be read: %v", err)
			}
			wire := wireImage{Type: "image"}
			wire.Source.Type = "base64"
			wire.Source.MediaType = image.MediaType
			wire.Source.Data = base64.StdEncoding.EncodeToString(image.Data)
			content = append(content, wire)
		case BlockToolAddition, BlockToolRemoval:
			// The active tool set travels in Request.Tools on this wire.
		default:
			return nil, unsupported("the Messages wire does not take %s blocks in user content", block.Type)
		}
	}
	return content, nil
}

// replaySignatures returns the thinking signatures a previous response of this
// adapter recorded for an assistant message, one per content block, when the
// message came from the same model.
func (c *messagesClient) replaySignatures(model string, message Message) []string {
	var source struct {
		Kind        string `json:"kind"`
		Model       string `json:"model"`
		ReplayState struct {
			Response struct {
				Kind    string `json:"kind"`
				Version int    `json:"version"`
				Model   string `json:"model"`
			} `json:"response"`
			Blocks []struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
			} `json:"blocks"`
		} `json:"replayState"`
	}
	if len(message.Source) == 0 || json.Unmarshal(message.Source, &source) != nil {
		return nil
	}
	state := source.ReplayState
	if source.Kind != "model" || state.Response.Kind != c.replayKind || state.Response.Version != 1 ||
		state.Response.Model != source.Model || source.Model != model || len(state.Blocks) != len(message.Content) {
		return nil
	}
	signatures := make([]string, len(state.Blocks))
	for i, block := range state.Blocks {
		if block.Type != string(message.Content[i].Type) {
			return nil
		}
		signatures[i] = block.Signature
	}
	return signatures
}

func (c *messagesClient) assistantContent(model string, message Message) ([]any, error) {
	signatures := c.replaySignatures(model, message)
	content := []any{}
	for i, block := range message.Content {
		switch block.Type {
		case BlockText:
			if block.Text != "" {
				content = append(content, wireText{Type: "text", Text: block.Text})
			}
		case BlockReasoning:
			// The wire only takes thinking it can verify: without this adapter's
			// signature for the same model, the reasoning stays out of the request.
			if signatures != nil && signatures[i] != "" {
				content = append(content, wireThinking{Type: "thinking", Thinking: block.Text, Signature: signatures[i]})
			}
		case BlockToolCall:
			input := json.RawMessage(block.Arguments)
			var object map[string]json.RawMessage
			if block.Arguments == "" {
				input = json.RawMessage(`{}`)
			} else if json.Unmarshal(input, &object) != nil || object == nil {
				return nil, &Failure{Message: fmt.Sprintf("tool call %s has arguments that are not a JSON object", block.ID), Code: CodeInvalidRequest}
			}
			content = append(content, wireToolUse{Type: "tool_use", ID: block.ID, Name: block.Name, Input: input})
		default:
			return nil, unsupported("the Messages wire does not take %s blocks in assistant content", block.Type)
		}
	}
	return content, nil
}

// --- response translation ---

type messagesBlock struct {
	index     int
	block     Block
	signature *string
	closed    bool
	json      strings.Builder
}

type messagesStream struct {
	call       *call
	body       io.ReadCloser
	sse        *sseReader
	model      string
	replayKind string

	blocks  map[int]*messagesBlock
	order   []*messagesBlock
	usage   usageCounter
	started bool
	reason  *Finish
	refused *Failure

	pending []Chunk
	done    bool
	err     error
}

type usageCounter struct {
	input, output         int
	cacheRead, cacheWrite *int
}

func (u *usageCounter) chunk() Chunk {
	total := u.input + u.output
	if u.cacheRead != nil {
		total += *u.cacheRead
	}
	if u.cacheWrite != nil {
		total += *u.cacheWrite
	}
	return Chunk{Type: ChunkUsage, Usage: &Usage{InputTokens: u.input, OutputTokens: u.output, TotalTokens: &total, CacheReadTokens: u.cacheRead, CacheWriteTokens: u.cacheWrite}}
}

type wireUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

type wireContentBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Thinking  *string         `json:"thinking"`
	Signature *string         `json:"signature"`
	ID        *string         `json:"id"`
	Name      *string         `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type wireDelta struct {
	Type        string          `json:"type"`
	Text        *string         `json:"text"`
	Thinking    *string         `json:"thinking"`
	Signature   *string         `json:"signature"`
	PartialJSON *string         `json:"partial_json"`
	StopReason  *string         `json:"stop_reason"`
	StopDetails json.RawMessage `json:"stop_details"`
}

type wireEvent struct {
	Type         string                           `json:"type"`
	Index        *int64                           `json:"index"`
	Message      *struct{ Usage json.RawMessage } `json:"message"`
	ContentBlock json.RawMessage                  `json:"content_block"`
	Delta        json.RawMessage                  `json:"delta"`
	Usage        json.RawMessage                  `json:"usage"`
	Error        *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func malformed(detail string) *Failure {
	return &Failure{Message: "Messages stream: " + detail, Code: CodeMalformedResponse}
}

func newMessagesStream(lifecycle *call, body io.ReadCloser, model, replayKind string) *messagesStream {
	body = pulseBody{ReadCloser: body, call: lifecycle}
	return &messagesStream{call: lifecycle, body: body, sse: newSSEReader(body, lifecycle.pulse), model: model, replayKind: replayKind, blocks: map[int]*messagesBlock{}}
}

func (s *messagesStream) Close() error {
	s.done = true
	if s.err == nil {
		s.err = io.EOF
	}
	err := s.body.Close()
	s.call.stop()
	return err
}

func (s *messagesStream) Recv() (Chunk, error) {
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
			s.fail(err)
		}
	}
}

func (s *messagesStream) fail(err error) {
	s.done = true
	s.err = err
	s.body.Close()
	s.call.stop()
}

// step reads one SSE frame and queues the chunks it yields.
func (s *messagesStream) step() error {
	frame, err := s.sse.next()
	if err == io.EOF {
		if s.call.ctx.Err() != nil {
			return s.call.failure(s.call.ctx.Err())
		}
		return &Failure{Message: "Messages stream ended before message_stop", Code: CodeStreamClosed}
	}
	if err != nil {
		return s.call.failure(err)
	}
	var event wireEvent
	if json.Unmarshal([]byte(frame.data), &event) != nil {
		return &Failure{Message: "Messages SSE contains invalid JSON", Code: CodeMalformedResponse}
	}
	if event.Type == "" || (frame.event != "" && frame.event != event.Type) {
		return &Failure{Message: "Messages SSE event type mismatch", Code: CodeMalformedResponse}
	}
	if event.Type == "error" {
		var errType, message, code string
		if event.Error != nil {
			errType, message = event.Error.Type, event.Error.Message
			code, _ = event.Error.Code.(string)
		}
		return ClassifyHTTP(0, errType, code, message, nil)
	}
	switch event.Type {
	case "message_start":
		if s.started {
			return malformed("duplicate message_start")
		}
		s.started = true
		if event.Message != nil {
			return s.updateUsage(event.Message.Usage)
		}
		return nil
	case "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
	default:
		// Anthropic permits additional event types (ping, ...).
		return nil
	}
	if !s.started {
		return malformed("event precedes message_start")
	}
	switch event.Type {
	case "content_block_start":
		return s.startBlock(event)
	case "content_block_delta", "content_block_stop":
		if event.Index == nil || *event.Index < 0 {
			return malformed("invalid block index")
		}
		block := s.blocks[int(*event.Index)]
		if block == nil || block.closed {
			return malformed("delta/stop without an open block")
		}
		if event.Type == "content_block_delta" {
			return s.delta(block, event.Delta)
		}
		block.closed = true
		if block.block.Type == BlockToolCall && block.json.Len() > 0 {
			block.block.Arguments = block.json.String()
		}
		settled := block.block
		s.pending = append(s.pending, Chunk{Type: ChunkBlockEnd, Index: block.index, Block: &settled})
		return nil
	case "message_delta":
		var delta wireDelta
		if len(event.Delta) > 0 && json.Unmarshal(event.Delta, &delta) != nil {
			return malformed("invalid message_delta")
		}
		if delta.StopReason != nil {
			switch *delta.StopReason {
			case "refusal":
				s.refused = refusal(delta.StopDetails)
			case "end_turn", "stop_sequence":
				s.reason = &Finish{Kind: FinishStop}
			case "tool_use":
				s.reason = &Finish{Kind: FinishToolCalls}
			case "max_tokens":
				s.reason = &Finish{Kind: FinishMaxTokens}
			default:
				return malformed("unsupported stop reason " + *delta.StopReason)
			}
		}
		if len(event.Usage) > 0 {
			return s.updateUsage(event.Usage)
		}
		return nil
	default: // message_stop
		return s.settle()
	}
}

func (s *messagesStream) updateUsage(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var usage wireUsage
	if json.Unmarshal(raw, &usage) != nil {
		return malformed("invalid usage")
	}
	for name, value := range map[string]*int64{"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens,
		"cache_read_input_tokens": usage.CacheReadInputTokens, "cache_creation_input_tokens": usage.CacheCreationInputTokens} {
		if value != nil && *value < 0 {
			return malformed("invalid " + name)
		}
	}
	if usage.InputTokens != nil {
		s.usage.input = int(*usage.InputTokens)
	}
	if usage.OutputTokens != nil {
		s.usage.output = int(*usage.OutputTokens)
	}
	if usage.CacheReadInputTokens != nil {
		value := int(*usage.CacheReadInputTokens)
		s.usage.cacheRead = &value
	}
	if usage.CacheCreationInputTokens != nil {
		value := int(*usage.CacheCreationInputTokens)
		s.usage.cacheWrite = &value
	}
	return nil
}

func (s *messagesStream) startBlock(event wireEvent) error {
	if event.Index == nil || *event.Index < 0 {
		return malformed("invalid block index")
	}
	wireIndex := int(*event.Index)
	if _, seen := s.blocks[wireIndex]; seen || s.reason != nil {
		return malformed("block starts after settlement or repeats an index")
	}
	var native wireContentBlock
	if json.Unmarshal(event.ContentBlock, &native) != nil {
		return malformed("invalid content block")
	}
	block := &messagesBlock{index: len(s.order)}
	switch native.Type {
	case "text":
		if native.Text == nil {
			return malformed("expected a string field")
		}
		block.block = Block{Type: BlockText, Text: *native.Text}
	case "thinking":
		if native.Thinking == nil {
			return malformed("expected a string field")
		}
		block.block = Block{Type: BlockReasoning, Text: *native.Thinking}
		block.signature = native.Signature
	case "tool_use":
		if native.ID == nil || native.Name == nil || *native.ID == "" || *native.Name == "" {
			return malformed("empty tool identity")
		}
		var input map[string]json.RawMessage
		if json.Unmarshal(native.Input, &input) != nil || input == nil {
			return malformed("expected a JSON object")
		}
		arguments, _ := json.Marshal(input)
		block.block = Block{Type: BlockToolCall, ID: *native.ID, Name: *native.Name, Arguments: string(arguments)}
	default:
		return &Failure{Message: fmt.Sprintf("Messages does not support response block %s", native.Type), Code: CodeUnsupportedContent}
	}
	s.blocks[wireIndex] = block
	s.order = append(s.order, block)
	s.pending = append(s.pending, Chunk{Type: ChunkBlockStart, Index: block.index, BlockType: block.block.Type})
	switch block.block.Type {
	case BlockText:
		if block.block.Text != "" {
			s.pending = append(s.pending, Chunk{Type: ChunkTextDelta, Index: block.index, Text: block.block.Text})
		}
	case BlockReasoning:
		if block.block.Text != "" {
			s.pending = append(s.pending, Chunk{Type: ChunkReasoningDelta, Index: block.index, Text: block.block.Text})
		}
	default:
		s.pending = append(s.pending, Chunk{Type: ChunkToolCallDelta, Index: block.index, ID: block.block.ID, Name: block.block.Name})
	}
	return nil
}

func (s *messagesStream) delta(block *messagesBlock, raw json.RawMessage) error {
	var delta wireDelta
	if json.Unmarshal(raw, &delta) != nil {
		return malformed("invalid delta")
	}
	switch {
	case delta.Type == "text_delta" && block.block.Type == BlockText:
		if delta.Text == nil {
			return malformed("expected a string field")
		}
		block.block.Text += *delta.Text
		s.pending = append(s.pending, Chunk{Type: ChunkTextDelta, Index: block.index, Text: *delta.Text})
	case delta.Type == "thinking_delta" && block.block.Type == BlockReasoning:
		if delta.Thinking == nil {
			return malformed("expected a string field")
		}
		block.block.Text += *delta.Thinking
		s.pending = append(s.pending, Chunk{Type: ChunkReasoningDelta, Index: block.index, Text: *delta.Thinking})
	case delta.Type == "signature_delta" && block.block.Type == BlockReasoning:
		if delta.Signature == nil {
			return malformed("expected a string field")
		}
		signature := *delta.Signature
		if block.signature != nil {
			signature = *block.signature + signature
		}
		block.signature = &signature
	case delta.Type == "input_json_delta" && block.block.Type == BlockToolCall:
		if delta.PartialJSON == nil {
			return malformed("expected a string field")
		}
		block.json.WriteString(*delta.PartialJSON)
		s.pending = append(s.pending, Chunk{Type: ChunkToolCallDelta, Index: block.index, ID: block.block.ID, ArgumentsDelta: *delta.PartialJSON})
	default:
		return malformed(fmt.Sprintf("unsupported delta %s for %s", delta.Type, block.block.Type))
	}
	return nil
}

func refusal(details json.RawMessage) *Failure {
	var stop struct {
		Explanation string `json:"explanation"`
	}
	_ = json.Unmarshal(details, &stop)
	message := "The provider refused to answer under its content safety review"
	if stop.Explanation != "" {
		message += ": " + stop.Explanation
	}
	return &Failure{Message: message, Code: CodeContentRefused}
}

func (s *messagesStream) settle() error {
	usage := s.usage.chunk()
	if s.refused != nil {
		// Tokens consumed before a refusal are billed: report them, then fail.
		s.pending = append(s.pending, usage)
		return s.refused
	}
	if s.reason == nil {
		return malformed("message_stop without settled blocks and stop reason")
	}
	for _, block := range s.order {
		if !block.closed {
			return malformed("message_stop without settled blocks and stop reason")
		}
	}
	if len(s.order) == 0 && s.reason.Kind == FinishStop {
		return &Failure{Message: "Messages returned no content", Code: CodeEmptyResponse}
	}
	// Truncated tool JSON stays in the stream; the loop prunes it (dsh assembler).
	if s.reason.Kind != FinishMaxTokens {
		for _, block := range s.order {
			if block.block.Type != BlockToolCall {
				continue
			}
			var input map[string]json.RawMessage
			if json.Unmarshal([]byte(block.block.Arguments), &input) != nil || input == nil {
				return malformed("tool input is invalid JSON")
			}
		}
	}
	type replayBlock struct {
		Type      BlockType `json:"type"`
		Signature *string   `json:"signature,omitempty"`
	}
	replay := struct {
		Response struct {
			Kind    string `json:"kind"`
			Version int    `json:"version"`
			Model   string `json:"model"`
		} `json:"response"`
		Blocks []replayBlock `json:"blocks"`
	}{Blocks: []replayBlock{}}
	replay.Response.Kind, replay.Response.Version, replay.Response.Model = s.replayKind, 1, s.model
	for _, block := range s.order {
		replay.Blocks = append(replay.Blocks, replayBlock{Type: block.block.Type, Signature: block.signature})
	}
	state, _ := json.Marshal(replay)
	s.pending = append(s.pending, usage, Chunk{Type: ChunkFinish, Finish: s.reason, ReplayState: state})
	s.done = true
	s.err = io.EOF
	s.body.Close()
	s.call.stop()
	return nil
}

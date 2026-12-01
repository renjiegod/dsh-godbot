// Conversation projection and replay state for the OpenAI protocols, adapted from
// @deepseek-ai/dsh-llm-pi-ai 0.2.2-rc.5 (context.ts, replay.ts, stream.ts) and
// @earendil-works/pi-ai 1.6.0 (utils/transcript.js, utils/text.js, utils/hash.js,
// utils/overflow.js, api/transform-messages.js), both MIT. See THIRD_PARTY_NOTICES.

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
)

// pi-ai api names, recorded in replay state and compared for same-model replay.
const (
	piAPIChat      = "openai-completions"
	piAPIResponses = "openai-responses"
)

// piPart is one user or tool-result content part.
type piPart struct {
	text  string
	image *Image
}

// piBlock is one assistant content block in pi-ai's shape.
type piBlock struct {
	kind              string // text, thinking, toolCall
	text              string // text, thinking
	textSignature     string
	thinkingSignature string
	redacted          *bool
	id, name          string
	arguments         string // raw JSON object
	thoughtSignature  string
	namespace         string
}

// piMessage is one message of a pi-ai context.
type piMessage struct {
	role string // system, user, assistant, toolResult
	// system
	text         string
	toolsAdded   []ToolSchema
	toolsRemoved []string
	// user, toolResult
	parts      []piPart
	plain      bool // user content was a plain string
	toolCallID string
	toolName   string
	isError    bool
	// assistant
	blocks                []piBlock
	api, provider, model  string
	stopReason            string
	providerThinkingLevel string
}

func partsText(parts []piPart, separator string) string {
	var texts []string
	for _, part := range parts {
		if part.image == nil {
			texts = append(texts, part.text)
		}
	}
	return strings.Join(texts, separator)
}

func hasImage(parts []piPart) bool {
	for _, part := range parts {
		if part.image != nil {
			return true
		}
	}
	return false
}

// piTarget identifies the model a request goes to, for same-model replay checks.
type piTarget struct {
	api, provider, model string
	acceptsImages        bool
}

// piModelSource is the durable source of an assistant message.
type piModelSource struct {
	Kind        string          `json:"kind"`
	Provider    string          `json:"provider"`
	Model       string          `json:"model"`
	ReplayState json.RawMessage `json:"replayState"`
}

type piReplayResponse struct {
	Kind                  string `json:"kind"`
	Version               int    `json:"version"`
	API                   string `json:"api"`
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	ResponseModel         string `json:"responseModel,omitempty"`
	ResponseID            string `json:"responseId,omitempty"`
	ProviderThinkingLevel string `json:"providerThinkingLevel,omitempty"`
	StopReason            string `json:"stopReason"`
	PrefixDigest          string `json:"prefixDigest,omitempty"`
}

type piReplayBlock struct {
	Type              string `json:"type"`
	TextSignature     string `json:"textSignature,omitempty"`
	ThinkingSignature string `json:"thinkingSignature,omitempty"`
	Redacted          *bool  `json:"redacted,omitempty"`
	ThoughtSignature  string `json:"thoughtSignature,omitempty"`
	Namespace         string `json:"namespace,omitempty"`
}

type piReplayState struct {
	Response piReplayResponse `json:"response"`
	Blocks   []piReplayBlock  `json:"blocks"`
}

// piReplay writes dsh-llm-pi-ai's version 2 replay envelope.
func piReplay(api, provider, model, responseModel, responseID, stopReason string, blocks []piBlock) json.RawMessage {
	state := piReplayState{Response: piReplayResponse{Kind: "pi-ai", Version: 2, API: api, Provider: provider, Model: model,
		ResponseModel: responseModel, ResponseID: responseID, StopReason: stopReason}, Blocks: []piReplayBlock{}}
	for _, block := range blocks {
		switch block.kind {
		case "text":
			state.Blocks = append(state.Blocks, piReplayBlock{Type: "text", TextSignature: block.textSignature})
		case "thinking":
			state.Blocks = append(state.Blocks, piReplayBlock{Type: "reasoning", ThinkingSignature: block.thinkingSignature, Redacted: block.redacted})
		case "toolCall":
			state.Blocks = append(state.Blocks, piReplayBlock{Type: "tool-call", ThoughtSignature: block.thoughtSignature, Namespace: block.namespace})
		}
	}
	raw, _ := json.Marshal(state)
	return raw
}

// readPiReplay validates a replay envelope against the assistant it belongs to
// (replay.ts readReplayState and replayedAssistant).
func readPiReplay(raw json.RawMessage, source piModelSource, content []Block) (*piReplayState, bool) {
	var state piReplayState
	if json.Unmarshal(raw, &state) != nil {
		return nil, false
	}
	r := state.Response
	if r.Kind != "pi-ai" || r.Version != 2 || r.API == "" || r.Provider == "" || r.Model == "" {
		return nil, false
	}
	switch r.StopReason {
	case "stop", "length", "toolUse", "error", "aborted":
	default:
		return nil, false
	}
	if r.Provider != source.Provider || r.Model != source.Model || len(state.Blocks) != len(content) {
		return nil, false
	}
	for i, block := range state.Blocks {
		if block.Type != string(content[i].Type) {
			return nil, false
		}
	}
	return &state, true
}

// piAssistant is replay.ts toPiAssistant: replayed with provider metadata when the
// envelope is valid, otherwise a foreign message whose thinking a different model
// never sees.
func piAssistant(message Message) piMessage {
	var source piModelSource
	_ = json.Unmarshal(message.Source, &source)
	out := piMessage{role: "assistant", api: "dsh-foreign", provider: source.Provider, model: source.Model}
	var state *piReplayState
	if len(source.ReplayState) > 0 {
		state, _ = readPiReplay(source.ReplayState, source, message.Content)
	}
	hasCall := false
	for i, block := range message.Content {
		var b piBlock
		switch block.Type {
		case BlockText:
			b = piBlock{kind: "text", text: block.Text}
		case BlockReasoning:
			b = piBlock{kind: "thinking", text: block.Text}
		case BlockToolCall:
			b = piBlock{kind: "toolCall", id: block.ID, name: block.Name, arguments: block.Arguments}
			hasCall = true
		default:
			continue
		}
		if state != nil {
			replay := state.Blocks[i]
			b.textSignature, b.thinkingSignature, b.redacted = replay.TextSignature, replay.ThinkingSignature, replay.Redacted
			b.thoughtSignature, b.namespace = replay.ThoughtSignature, replay.Namespace
		}
		out.blocks = append(out.blocks, b)
	}
	if state != nil {
		out.api, out.provider, out.model = state.Response.API, state.Response.Provider, state.Response.Model
		out.stopReason, out.providerThinkingLevel = state.Response.StopReason, state.Response.ProviderThinkingLevel
	} else if hasCall {
		out.stopReason = "toolUse"
	} else {
		out.stopReason = "stop"
	}
	return out
}

// piContext projects a request onto pi-ai's context: the system prompt, the
// initial tools and the conversation (context.ts toPiContext).
type piContextResult struct {
	systemPrompt string
	tools        []ToolSchema
	messages     []piMessage
}

func buildPiContext(ctx context.Context, req Request, midConvoSystem, acceptsImages bool) (piContextResult, error) {
	var out piContextResult
	var system []string
	if req.System != "" {
		system = append(system, req.System)
	}
	rest := req.Messages
	for len(rest) > 0 && rest[0].Role == RoleSystem {
		system = append(system, blocksText(rest[0].Content, ""))
		rest = rest[1:]
	}
	var nonEmpty []string
	for _, part := range system {
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	out.systemPrompt = strings.Join(nonEmpty, "\n\n")
	for _, tool := range req.Tools {
		if !tool.DeferLoading {
			out.tools = append(out.tools, tool)
		}
	}
	toolNames := map[string]string{}
	images := map[string]Image{}
	for _, message := range rest {
		if message.Role != RoleDeveloper {
			for _, block := range message.Content {
				if block.Type == BlockToolAddition || block.Type == BlockToolRemoval {
					return out, unsupported("Tool-change blocks require developer role")
				}
				if block.Type == BlockImage && message.Role != RoleUser && message.Role != RoleTool {
					return out, unsupported("pi-ai cannot represent an image in an in-history %s message", message.Role)
				}
				if block.Type != BlockText && message.Role == RoleSystem {
					return out, unsupported("pi-ai cannot represent non-text system messages")
				}
			}
		}
		switch message.Role {
		case RoleDeveloper:
			system := piMessage{role: "system"}
			var texts []string
			for _, block := range message.Content {
				switch block.Type {
				case BlockText:
					if block.Text != "" {
						texts = append(texts, block.Text)
					}
				case BlockToolAddition:
					tool, ok := findTool(req.Tools, block.ToolName)
					if !ok {
						return out, &Failure{Message: fmt.Sprintf("pi-ai tool update references undeclared tool %q", block.ToolName), Code: CodeInvalidRequest}
					}
					system.toolsAdded = append(system.toolsAdded, tool)
				case BlockToolRemoval:
					system.toolsRemoved = append(system.toolsRemoved, block.ToolName)
				default:
					return out, unsupported("pi-ai cannot represent developer content %s", block.Type)
				}
			}
			system.text = strings.Join(texts, "\n")
			if len(texts) == 0 && len(system.toolsAdded) == 0 && len(system.toolsRemoved) == 0 {
				continue
			}
			out.messages = append(out.messages, system)
		case RoleSystem:
			text := blocksText(message.Content, "")
			if text == "" {
				continue
			}
			if midConvoSystem {
				out.messages = append(out.messages, piMessage{role: "system", text: text})
			} else {
				reminder := strings.ReplaceAll(text, "</system-reminder>", `<\/system-reminder>`)
				out.messages = append(out.messages, piMessage{role: "user", plain: true, parts: []piPart{{text: "<system-reminder>\n" + reminder + "\n</system-reminder>"}}})
			}
		case RoleAssistant:
			assistant := piAssistant(message)
			for _, block := range assistant.blocks {
				if block.kind == "toolCall" {
					toolNames[block.id] = block.name
				}
			}
			out.messages = append(out.messages, assistant)
		case RoleTool, RoleUser:
			parts, err := userParts(ctx, req, message.Content, images, acceptsImages)
			if err != nil {
				return out, err
			}
			if message.Role == RoleTool {
				name := toolNames[message.ToolCallID]
				if name == "" {
					name = "unknown"
				}
				if !hasImage(parts) {
					text := partsText(parts, "")
					if text == "" {
						text = "(no output)"
					}
					parts = []piPart{{text: text}}
				}
				out.messages = append(out.messages, piMessage{role: "toolResult", toolCallID: message.ToolCallID, toolName: name, isError: message.IsError, parts: parts})
				continue
			}
			plain := !hasImage(parts)
			if plain {
				parts = []piPart{{text: partsText(parts, "")}}
			}
			out.messages = append(out.messages, piMessage{role: "user", plain: plain, parts: parts})
		default:
			return out, &Failure{Message: fmt.Sprintf("unknown message role %q", message.Role), Code: CodeInvalidRequest}
		}
	}
	return out, nil
}

func blocksText(blocks []Block, separator string) string {
	var texts []string
	for _, block := range blocks {
		if block.Type == BlockText {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, separator)
}

func findTool(tools []ToolSchema, name string) (ToolSchema, bool) {
	for _, tool := range tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return ToolSchema{}, false
}

func userParts(ctx context.Context, req Request, blocks []Block, images map[string]Image, acceptsImages bool) ([]piPart, error) {
	var parts []piPart
	for _, block := range blocks {
		switch block.Type {
		case BlockText:
			if block.Text != "" {
				parts = append(parts, piPart{text: block.Text})
			}
		case BlockImage:
			if block.Offloaded {
				return nil, unsupported("an offloaded image must be projected to its placeholder text before the request")
			}
			if !acceptsImages {
				return nil, unsupported("the model does not support image input")
			}
			if req.ResolveImage == nil {
				return nil, unsupported("pi-ai image input requires the durable attachment service")
			}
			key := attachmentKey(block.Attachment)
			image, ok := images[key]
			if !ok {
				var err error
				if image, err = req.ResolveImage(ctx, block.Attachment); err != nil {
					return nil, unsupported("image attachment could not be read: %v", err)
				}
				images[key] = image
			}
			if image.Handle != "" {
				parts = append(parts, piPart{text: image.Handle})
			}
			copied := image
			parts = append(parts, piPart{image: &copied})
		}
	}
	return parts, nil
}

// --- transcript (utils/transcript.js) ---

// normalize prepends the initial system message (createInitialSystemMessage).
func (c piContextResult) normalize() []piMessage {
	if c.systemPrompt == "" && len(c.tools) == 0 {
		return c.messages
	}
	return append([]piMessage{{role: "system", text: c.systemPrompt, toolsAdded: c.tools}}, c.messages...)
}

// currentTools folds additions and removals over the system messages.
func currentTools(messages []piMessage) []ToolSchema {
	var order []string
	tools := map[string]ToolSchema{}
	for _, message := range messages {
		if message.role != "system" {
			continue
		}
		for _, name := range message.toolsRemoved {
			delete(tools, name)
		}
		for _, tool := range message.toolsAdded {
			if _, ok := tools[tool.Name]; !ok {
				order = append(order, tool.Name)
			}
			tools[tool.Name] = tool
		}
	}
	var out []ToolSchema
	seen := map[string]bool{}
	for _, name := range order {
		if tool, ok := tools[name]; ok && !seen[name] {
			out = append(out, tool)
			seen[name] = true
		}
	}
	return out
}

// collapse is collapseSystemMessages: one leading system message holding every
// system text and the current tools; the rest unchanged.
func collapse(messages []piMessage) []piMessage {
	var texts []string
	var systems []piMessage
	var rest []piMessage
	for _, message := range messages {
		if message.role == "system" {
			systems = append(systems, message)
			if message.text != "" {
				texts = append(texts, message.text)
			}
			continue
		}
		rest = append(rest, message)
	}
	if len(systems) == 0 {
		return rest
	}
	head := piMessage{role: "system", text: strings.Join(texts, "\n\n"), toolsAdded: currentTools(systems)}
	return append([]piMessage{head}, rest...)
}

// transform is transform-messages.js transformMessages: cross-model replay
// cleanup, skipped failed turns, and synthetic results for unanswered calls.
func transform(messages []piMessage, target piTarget, normalizeID func(id string, source piMessage) string) []piMessage {
	idMap := map[string]string{}
	var mapped []piMessage
	for _, message := range messages {
		switch message.role {
		case "user", "toolResult":
			if !target.acceptsImages && hasImage(message.parts) {
				placeholder := "(image omitted: model does not support images)"
				if message.role == "toolResult" {
					placeholder = "(tool image omitted: model does not support images)"
				}
				message = replaceImages(message, placeholder)
			}
			if message.role == "toolResult" {
				if id, ok := idMap[message.toolCallID]; ok {
					message.toolCallID = id
				}
			}
		case "assistant":
			same := message.provider == target.provider && message.api == target.api && message.model == target.model
			var blocks []piBlock
			for _, block := range message.blocks {
				switch block.kind {
				case "thinking":
					if !same {
						continue
					}
					if (block.redacted != nil && *block.redacted) || block.thinkingSignature != "" {
						blocks = append(blocks, block)
						continue
					}
					if strings.TrimSpace(block.text) == "" {
						continue
					}
					blocks = append(blocks, block)
				case "text":
					if !same {
						block = piBlock{kind: "text", text: block.text}
					}
					blocks = append(blocks, block)
				case "toolCall":
					if !same {
						block.thoughtSignature = ""
						if normalizeID != nil {
							if id := normalizeID(block.id, message); id != block.id {
								idMap[block.id] = id
								block.id = id
							}
						}
					}
					blocks = append(blocks, block)
				}
			}
			message.blocks = blocks
		}
		mapped = append(mapped, message)
	}
	var out, held []piMessage
	var pending []piBlock
	answered := map[string]bool{}
	closePending := func() {
		for _, call := range pending {
			if !answered[call.id] {
				out = append(out, piMessage{role: "toolResult", toolCallID: call.id, toolName: call.name, isError: true, parts: []piPart{{text: "No result provided"}}})
			}
		}
		pending, answered = nil, map[string]bool{}
		out = append(out, held...)
		held = nil
	}
	for _, message := range mapped {
		switch message.role {
		case "assistant":
			closePending()
			if message.stopReason == "error" || message.stopReason == "aborted" {
				continue
			}
			for _, block := range message.blocks {
				if block.kind == "toolCall" {
					pending = append(pending, block)
				}
			}
			out = append(out, message)
		case "toolResult":
			answered[message.toolCallID] = true
			out = append(out, message)
		case "system":
			if len(pending) > 0 {
				held = append(held, message)
			} else {
				out = append(out, message)
			}
		default:
			closePending()
			out = append(out, message)
		}
	}
	closePending()
	return out
}

func replaceImages(message piMessage, placeholder string) piMessage {
	var parts []piPart
	previousPlaceholder := false
	for _, part := range message.parts {
		if part.image != nil {
			if !previousPlaceholder {
				parts = append(parts, piPart{text: placeholder})
			}
			previousPlaceholder = true
			continue
		}
		parts = append(parts, part)
		previousPlaceholder = false
	}
	message.parts = parts
	return message
}

// shortHash is pi-ai's utils/hash.js over UTF-16 code units.
func shortHash(text string) string {
	h1, h2 := uint32(0xdeadbeef), uint32(0x41c6ce57)
	for _, unit := range utf16.Encode([]rune(text)) {
		ch := uint32(unit)
		h1 = (h1 ^ ch) * 2654435761
		h2 = (h2 ^ ch) * 1597334677
	}
	h1 = ((h1 ^ (h1 >> 16)) * 2246822507) ^ ((h2 ^ (h2 >> 13)) * 3266489909)
	h2 = ((h2 ^ (h2 >> 16)) * 2246822507) ^ ((h1 ^ (h1 >> 13)) * 3266489909)
	return strconv.FormatUint(uint64(h2), 36) + strconv.FormatUint(uint64(h1), 36)
}

// --- stream settlement shared by the OpenAI clients ---

// piUsage is pi-ai's usage; reasoning tokens are part of output.
type piUsage struct {
	input, output, cacheRead, cacheWrite, reasoning, total int
}

// chunk maps usage the way dsh-llm-pi-ai mapUsage does: cache fields only when
// non-zero, pi-ai's exact total.
func (u piUsage) chunk() Chunk {
	usage := &Usage{InputTokens: u.input, OutputTokens: u.output}
	total := u.total
	usage.TotalTokens = &total
	if u.cacheRead > 0 {
		value := u.cacheRead
		usage.CacheReadTokens = &value
	}
	if u.cacheWrite > 0 {
		value := u.cacheWrite
		usage.CacheWriteTokens = &value
	}
	if u.reasoning > 0 {
		value := u.reasoning
		usage.ReasoningTokens = &value
	}
	return Chunk{Type: ChunkUsage, Usage: usage}
}

// overflowed is pi-ai's usage-based isContextOverflow.
func overflowed(stopReason string, usage piUsage, contextWindow int) bool {
	if contextWindow <= 0 {
		return false
	}
	input := usage.input + usage.cacheRead
	switch stopReason {
	case "stop":
		return input > contextWindow
	case "length":
		return usage.output == 0 && float64(input) >= float64(contextWindow)*0.99
	}
	return false
}

// piFinish maps a completed response's stop reason (stream.ts mapStopReason).
func piFinish(stopReason string, blocks int, usage piUsage, contextWindow int, model, errorMessage string) (*Finish, *Failure) {
	if overflowed(stopReason, usage, contextWindow) || (stopReason == "error" && matchesAny(contextWindowTexts, errorMessage)) {
		message := errorMessage
		if message == "" {
			message = fmt.Sprintf("pi-ai detected context overflow for model %q", model)
		}
		return nil, &Failure{Message: message, Code: CodeContextWindowExceeded}
	}
	switch stopReason {
	case "stop":
		if blocks == 0 {
			return nil, &Failure{Message: fmt.Sprintf("model %q returned a completed response with no content", model), Code: CodeEmptyResponse}
		}
		return &Finish{Kind: FinishStop}, nil
	case "length":
		return &Finish{Kind: FinishMaxTokens}, nil
	case "toolUse":
		return &Finish{Kind: FinishToolCalls}, nil
	}
	if errorMessage == "" {
		errorMessage = "pi-ai stream error"
	}
	return nil, &Failure{Message: errorMessage, Code: CodePiAI}
}

// compactArguments is JSON.stringify(JSON.parse(raw)) for a tool call's
// arguments: an empty string is {}, anything but an object is an error. Key order
// is kept.
func compactArguments(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "{}", nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &object); err != nil {
		return "", err
	}
	if object == nil {
		return "", fmt.Errorf("arguments are not a JSON object")
	}
	var out bytes.Buffer
	if err := json.Compact(&out, []byte(raw)); err != nil {
		return "", err
	}
	return out.String(), nil
}

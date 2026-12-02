// DeepSeek Messages request serialization adapted from @deepseek-ai/dsh-llm-deepseek
// 0.2.2-rc.5 (MIT): adapter.ts, serialize.ts, images.ts, request-files.ts,
// messages-api.ts, defaults.ts. See THIRD_PARTY_NOTICES.

package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// The DeepSeek Messages beta opt-ins (messages-api.ts).
const (
	FilesBeta       = "files-api-2025-04-14"
	ToolChangesBeta = "mid-conversation-tool-changes-2026-07-01"
)

// DeepSeek request headers dsh sent besides the session header. The user id is
// sent only when Config.UserID is set; the compaction marker on every request
// whose Purpose is PurposeCompaction.
const (
	DeepSeekUserIDHeader  = "x-deepseek-harness-user-id"
	DeepSeekCompactHeader = "x-deepseek-harness-compact"
)

// PurposeCompaction marks a compaction (housekeeper) request.
const PurposeCompaction = "compaction"

// DeepSeekPublicBaseURL is dsh's PUBLIC_BASE_URL for the official route.
const DeepSeekPublicBaseURL = "https://api.deepseek.com/anthropic"

// DeepSeek route limits (defaults.ts, request-pricing.ts).
const (
	DeepSeekDefaultMaxTokens        = 256_000
	DeepSeekDefaultContextWindow    = 1_000_000
	deepSeekMaxRequestFilesBytes    = 128 << 20
	deepSeekMaxInlineImageBytes     = 20 << 20
	deepSeekMaxImagesPerRequest     = 600
	deepSeekImageOffloadByteQuantum = 64 << 20
	deepSeekInlineOffloadQuantum    = 10 << 20
	deepSeekImageOffloadCount       = 20
)

// DeepSeekEfforts is the reasoning vocabulary of the DeepSeek wire (model-info.ts).
var DeepSeekEfforts = []EffortLevel{
	{ID: "off", Name: "Off", Description: "Use for simple tasks that do not need reasoning."},
	{ID: "low", Name: "Low", Description: "Prefer for routine or latency-sensitive tasks."},
	{ID: "high", Name: "High", Description: "The default balance for most tasks."},
	{ID: "max", Name: "Max", Description: "Reserve for the hardest quality-first tasks."},
}

// DeepSeekReasoning describes the official route's selectable reasoning levels.
func DeepSeekReasoning(config Config) ([]EffortLevel, string) {
	if config.Thinking == "disabled" {
		return DeepSeekEfforts[:1], "off"
	}
	switch config.ReasoningEffort {
	case "off", "low", "max":
		return DeepSeekEfforts, config.ReasoningEffort
	default:
		return DeepSeekEfforts, "high"
	}
}

// DeepSeekModels is dsh's advisory official catalog (models.ts).
var DeepSeekModels = []ModelSpec{
	{ID: "deepseek-flash", Name: "DeepSeek-V4.1-Flash", ContextWindow: 1_048_576, InputModalities: []string{"text", "image"},
		SystemPromptUpdate: "in-history", ToolUpdate: "addition-only"},
	{ID: "deepseek-v4-pro", Name: "DeepSeek-V4-Pro", ContextWindow: 1_048_576,
		Description: "Stronger agentic coding, knowledge, and difficult reasoning; suited to complex or quality-critical tasks at higher cost."},
}

type deepSeekClient struct {
	root   string
	config Config
	http   *http.Client
}

func newDeepSeekClient(config Config) (*deepSeekClient, error) {
	root, err := messagesRoot(config.BaseURL)
	if err != nil {
		return nil, err
	}
	if config.Thinking != "" && config.Thinking != "enabled" && config.Thinking != "disabled" {
		return nil, fmt.Errorf("llm: DeepSeek thinking must be enabled or disabled, not %q", config.Thinking)
	}
	if config.Models == nil {
		config.Models = DeepSeekModels
	}
	return &deepSeekClient{root: root, config: config, http: noRedirects(config.HTTPClient)}, nil
}

func (c *deepSeekClient) Protocol() Protocol { return DeepSeek }

func (c *deepSeekClient) Stream(ctx context.Context, req Request) (Stream, error) {
	if req.Model == "" {
		return nil, &Failure{Message: "a model request names no model", Code: CodeInvalidRequest}
	}
	images, err := c.prepareImages(ctx, req)
	if err != nil {
		return nil, err
	}
	var used []usedFile
	inline := c.config.Files == nil || len(images.order) == 0
	retried := false
	for {
		var fileIDs map[string]string
		if !inline {
			fileIDs, used, err = c.resolveFiles(ctx, images)
			if err != nil {
				if ctx.Err() != nil {
					return nil, transportFailure(ctx, err)
				}
				// A Files failure falls back to inline images for the whole request.
				inline = true
				continue
			}
		} else if err := images.fits(deepSeekMaxInlineImageBytes, deepSeekInlineOffloadQuantum, "base64"); err != nil {
			return nil, err
		}
		body, toolChanges, err := c.encode(req, images, fileIDs)
		if err != nil {
			return nil, err
		}
		header := http.Header{}
		header.Set("anthropic-version", "2023-06-01")
		var betas []string
		if len(fileIDs) > 0 {
			betas = append(betas, FilesBeta)
		}
		if toolChanges {
			betas = append(betas, ToolChangesBeta)
		}
		if len(betas) > 0 {
			header.Set("anthropic-beta", strings.Join(betas, ","))
		}
		if c.config.UserID != "" {
			header.Set(DeepSeekUserIDHeader, c.config.UserID)
		}
		if req.SessionID != "" && !c.config.OmitSessionHeader {
			header.Set(SessionHeader, req.SessionID)
		}
		if req.Purpose == PurposeCompaction {
			header.Set(DeepSeekCompactHeader, "1")
		}
		resp, lifecycle, err := postStream(ctx, c.http, c.config, c.root+"/messages", body, header, AuthXAPIKey)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return newMessagesStream(lifecycle, resp.Body, req.Model, "deepseek-messages"), nil
		}
		raw := readError(resp)
		lifecycle.stop()
		detail := providerErrorDetail(raw)
		if len(used) > 0 && providerRejectedFileID(detail) {
			c.config.Files.invalidate(staleFiles(used, detail))
			if !retried {
				retried = true
				continue
			}
		}
		failure := classifyMessagesError(resp.StatusCode, raw, resp.Header)
		if resp.StatusCode == http.StatusBadRequest && len(used) > 0 && providerRejectedNormalizedImage(detail) {
			failure.Message = fmt.Sprintf("DeepSeek rejected a normalized request image: %s. The provider rejected bytes already normalized by the harness; PNG, JPEG, WebP, and GIF remain supported input formats.", failure.Message)
		}
		return nil, failure
	}
}

// providerErrorDetail joins the error fields the Files recovery reads (transport.ts).
func providerErrorDetail(raw []byte) string {
	var envelope struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error == nil {
		return ""
	}
	var parts []string
	for _, key := range []string{"code", "type", "message"} {
		if value, ok := envelope.Error[key].(string); ok {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}

// --- images ---

// requestImages are the resolved image occurrences of one request, keyed by
// attachment identity, in first-seen order.
type requestImages struct {
	byKey map[string]Image
	order []string
	sizes []int // per occurrence, in request order
}

// attachmentKey is an image block's durable identity: its attachmentId, or the
// whole reference when it has none.
func attachmentKey(raw json.RawMessage) string {
	var ref struct {
		AttachmentID string `json:"attachmentId"`
	}
	if json.Unmarshal(raw, &ref) == nil && ref.AttachmentID != "" {
		return ref.AttachmentID
	}
	return string(raw)
}

func (c *deepSeekClient) prepareImages(ctx context.Context, req Request) (*requestImages, error) {
	images := &requestImages{byKey: map[string]Image{}}
	spec := c.config.spec(req.Model)
	for _, message := range req.Messages {
		for _, block := range message.Content {
			if block.Type != BlockImage {
				continue
			}
			if block.Offloaded {
				return nil, unsupported("an offloaded image must be projected to its placeholder text before the request")
			}
			if !spec.AcceptsImages() || req.ResolveImage == nil {
				return nil, unsupported("DeepSeek Messages image input requires a vision model and attachment service")
			}
			if message.Role != RoleUser && message.Role != RoleTool {
				return nil, unsupported("DeepSeek Messages supports images only in user messages and tool results")
			}
			key := attachmentKey(block.Attachment)
			image, seen := images.byKey[key]
			if !seen {
				var err error
				image, err = req.ResolveImage(ctx, block.Attachment)
				if err != nil {
					return nil, unsupported("image attachment could not be read: %v", err)
				}
				images.byKey[key] = image
				images.order = append(images.order, key)
			}
			images.sizes = append(images.sizes, len(image.Data))
		}
	}
	if err := images.fits(deepSeekMaxRequestFilesBytes, deepSeekImageOffloadByteQuantum, "raw"); err != nil {
		return nil, err
	}
	return images, nil
}

// fits raises IMAGE_OFFLOAD_REQUIRED with the number of oldest occurrences the
// route needs offloaded (dsh-llm requiredImageOffload).
func (r *requestImages) fits(maxBytes, byteQuantum int, representation string) error {
	lengths := make([]int, len(r.sizes))
	for i, size := range r.sizes {
		if representation == "base64" {
			size = (size + 2) / 3 * 4
		}
		lengths[i] = size
	}
	count := OffloadedImagePrefix(lengths, deepSeekMaxImagesPerRequest, maxBytes, deepSeekImageOffloadCount, byteQuantum)
	if count == 0 {
		return nil
	}
	return &Failure{Message: fmt.Sprintf("DeepSeek Messages %s request images exceed the route budget; %d more oldest occurrence(s) must be offloaded.", representation, count),
		Code: CodeImageOffloadRequired, OffloadImages: count}
}

// OffloadedImagePrefix is dsh-llm's offloadedImagePrefixCount: how many of the
// oldest image occurrences (sizes in request order, already in the wire
// representation) must be offloaded so the rest fit maxImages and maxBytes, with
// the removal rounded up to whole quanta. Zero limits are unbounded.
func OffloadedImagePrefix(lengths []int, maxImages, maxBytes, countQuantum, byteQuantum int) int {
	total := 0
	for _, size := range lengths {
		total += size
	}
	excessCount, excessBytes := 0, 0
	if maxImages > 0 && len(lengths) > maxImages {
		excessCount = len(lengths) - maxImages
	}
	if maxBytes > 0 && total > maxBytes {
		excessBytes = total - maxBytes
	}
	if excessCount == 0 && excessBytes == 0 {
		return 0
	}
	if countQuantum < 1 {
		countQuantum = 1
	}
	if byteQuantum < 1 {
		byteQuantum = 1
	}
	removeCount, removeBytes := 0, 0
	if excessCount > 0 {
		removeCount = (excessCount + countQuantum - 1) / countQuantum * countQuantum
	}
	if excessBytes > 0 {
		removeBytes = (excessBytes + byteQuantum - 1) / byteQuantum * byteQuantum
	}
	count, removed := 0, 0
	for _, size := range lengths {
		byteTargetMet := removeBytes == 0 || (byteQuantum == 1 && removed >= removeBytes) || (byteQuantum != 1 && removed > removeBytes)
		if count >= removeCount && byteTargetMet {
			break
		}
		removed += size
		count++
	}
	return count
}

// --- Files references ---

type usedFile struct {
	key    string
	fileID string
}

func (c *deepSeekClient) resolveFiles(ctx context.Context, images *requestImages) (map[string]string, []usedFile, error) {
	ids := map[string]string{}
	var used []usedFile
	for _, key := range images.order {
		image := images.byKey[key]
		id, err := c.config.Files.resolve(ctx, c.config, c.http, image)
		if err != nil {
			return nil, nil, err
		}
		ids[key] = id
		used = append(used, usedFile{key: key, fileID: id})
	}
	return ids, used, nil
}

var (
	fileWord        = regexp.MustCompile(`(?i)\bfile(?:[_ -]?(?:id|api|not[_ -]?found|deleted|expired))?`)
	fileMissing     = regexp.MustCompile(`(?i)(?:expired|not[_ -]?found|deleted|do(?:es)? not exist|not created under (?:this|your) account)`)
	fileInvalidID   = regexp.MustCompile(`(?i)(?:invalid.{0,20}file[_ -]?(?:id|api)|file[_ -]?(?:id|api).{0,20}invalid)`)
	imageReasonLead = regexp.MustCompile(`(?i)(?:unsupported|invalid|cannot read|failed to (?:decode|process)).{0,40}image`)
	imageReasonTail = regexp.MustCompile(`(?i)image.{0,40}(?:unsupported|invalid|cannot be decoded)`)
)

// providerRejectedFileID is request-files.ts providerRejectedFileId.
func providerRejectedFileID(detail string) bool {
	return fileWord.MatchString(detail) && (fileMissing.MatchString(detail) || fileInvalidID.MatchString(detail))
}

func providerRejectedNormalizedImage(detail string) bool {
	return imageReasonLead.MatchString(detail) || imageReasonTail.MatchString(detail)
}

// staleFiles narrows the invalidated mappings to the ids the error names, or all.
func staleFiles(used []usedFile, detail string) []string {
	var named, all []string
	for _, file := range used {
		all = append(all, file.fileID)
		if namesFileID(detail, file.fileID) {
			named = append(named, file.fileID)
		}
	}
	if len(named) > 0 {
		return named
	}
	return all
}

func namesFileID(detail, id string) bool {
	isWord := func(r byte) bool {
		return r == '_' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r >= 0x80
	}
	for start := 0; ; {
		index := strings.Index(detail[start:], id)
		if index < 0 {
			return false
		}
		index += start
		end := index + len(id)
		if (index == 0 || !isWord(detail[index-1])) && (end == len(detail) || !isWord(detail[end])) {
			return true
		}
		start = index + 1
	}
}

// --- request encoding (serialize.ts) ---

type dsMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type dsToolRef struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type dsToolChange struct {
	Type string    `json:"type"`
	Tool dsToolRef `json:"tool"`
}

type dsThinking struct {
	Type      string  `json:"type"`
	Thinking  string  `json:"thinking"`
	Signature *string `json:"signature,omitempty"`
}

type dsImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	FileID    string `json:"file_id,omitempty"`
}

type dsImage struct {
	Type   string        `json:"type"`
	Source dsImageSource `json:"source"`
}

type dsToolResult struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   []any  `json:"content"`
	IsError   *bool  `json:"is_error,omitempty"`
}

type dsTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	DeferLoading bool            `json:"defer_loading,omitempty"`
}

type dsRequest struct {
	Model     string      `json:"model"`
	Stream    bool        `json:"stream"`
	Messages  []dsMessage `json:"messages"`
	MaxTokens int         `json:"max_tokens"`
	Thinking  struct {
		Type string `json:"type"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string `json:"effort"`
	} `json:"output_config,omitempty"`
	System        string   `json:"system,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	StopSequences []string `json:"stop_sequences,omitempty"`
	Tools         []dsTool `json:"tools,omitempty"`
}

// toolInput is serialize.ts toolInput: history arguments that are not a JSON
// object travel as {}; the durable content stays unchanged.
func toolInput(raw string) json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &object) != nil || object == nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(raw)
}

func dsUnsupported(what string) *Failure {
	return &Failure{Message: "DeepSeek Messages cannot represent " + what, Code: CodeUnsupportedContent}
}

func (c *deepSeekClient) input(blocks []Block, images *requestImages, fileIDs map[string]string) ([]any, error) {
	out := []any{}
	for _, block := range blocks {
		switch block.Type {
		case BlockText:
			if block.Text != "" {
				out = append(out, wireText{Type: "text", Text: block.Text})
			}
		case BlockReasoning, BlockToolCall:
		case BlockImage:
			key := attachmentKey(block.Attachment)
			image, ok := images.byKey[key]
			if !ok {
				return nil, &Failure{Message: "DeepSeek Messages request image is missing", Code: CodeInvalidRequest}
			}
			if image.Handle != "" {
				out = append(out, wireText{Type: "text", Text: image.Handle})
			}
			if fileIDs != nil {
				id, ok := fileIDs[key]
				if !ok {
					return nil, &Failure{Message: "DeepSeek Messages request file id is missing", Code: CodeInvalidRequest}
				}
				out = append(out, dsImage{Type: "image", Source: dsImageSource{Type: "file", FileID: id}})
			} else {
				out = append(out, dsImage{Type: "image", Source: dsImageSource{Type: "base64", MediaType: image.MediaType, Data: base64.StdEncoding.EncodeToString(image.Data)}})
			}
		default:
			return nil, dsUnsupported("user/tool-result content " + string(block.Type))
		}
	}
	return out, nil
}

// deepSeekReplay reads `deepseek-messages` replay metadata: index-aligned
// signatures, or nil for foreign, cross-model or degraded history (replay.ts).
func deepSeekReplay(message Message, model string) []*string {
	var source struct {
		Kind        string `json:"kind"`
		Model       string `json:"model"`
		ReplayState *struct {
			Response struct {
				Kind    string `json:"kind"`
				Version int    `json:"version"`
				Model   string `json:"model"`
			} `json:"response"`
			Blocks []struct {
				Type      string  `json:"type"`
				Signature *string `json:"signature"`
			} `json:"blocks"`
		} `json:"replayState"`
	}
	if len(message.Source) == 0 || json.Unmarshal(message.Source, &source) != nil || source.Kind != "model" || source.ReplayState == nil {
		return nil
	}
	state := source.ReplayState
	if state.Response.Kind != "deepseek-messages" || state.Response.Version != 1 || state.Response.Model != source.Model || len(state.Blocks) != len(message.Content) {
		return nil
	}
	signatures := make([]*string, len(state.Blocks))
	for i, block := range state.Blocks {
		if block.Type != string(message.Content[i].Type) || (block.Type != "text" && block.Type != "reasoning" && block.Type != "tool-call") {
			return nil
		}
		if block.Signature != nil && block.Type != "reasoning" {
			return nil
		}
		signatures[i] = block.Signature
	}
	if state.Response.Model != model {
		return nil
	}
	return signatures
}

// encode builds the Messages body. toolChanges reports tool_addition or
// tool_removal blocks, which need the tool-changes beta.
func (c *deepSeekClient) encode(req Request, images *requestImages, fileIDs map[string]string) ([]byte, bool, error) {
	spec := c.config.spec(req.Model)
	inHistory := spec.SystemPromptUpdate == "in-history"
	var messages []dsMessage
	var historySystem string
	var systemUpdates []dsMessage
	toolChanges := false
	flush := func() error {
		if len(systemUpdates) == 0 {
			return nil
		}
		if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
			return dsUnsupported("system update without a preceding user or tool-result turn")
		}
		messages = append(messages, systemUpdates...)
		systemUpdates = nil
		return nil
	}
	for _, message := range req.Messages {
		if message.Role == RoleDeveloper {
			var content []any
			for _, block := range message.Content {
				switch block.Type {
				case BlockText:
					if block.Text != "" {
						content = append(content, wireText{Type: "text", Text: block.Text})
					}
				case BlockToolAddition:
					content = append(content, dsToolChange{Type: "tool_addition", Tool: dsToolRef{Type: "tool_reference", Name: block.ToolName}})
					toolChanges = true
				case BlockToolRemoval:
					content = append(content, dsToolChange{Type: "tool_removal", Tool: dsToolRef{Type: "tool_reference", Name: block.ToolName}})
					toolChanges = true
				default:
					return nil, false, dsUnsupported("developer content " + string(block.Type))
				}
			}
			if len(content) > 0 {
				systemUpdates = append(systemUpdates, dsMessage{Role: "system", Content: content})
			}
			continue
		}
		for _, block := range message.Content {
			if block.Type == BlockToolAddition || block.Type == BlockToolRemoval {
				return nil, false, dsUnsupported("tool-change blocks outside developer messages")
			}
		}
		if message.Role == RoleSystem {
			var text strings.Builder
			for _, block := range message.Content {
				if block.Type != BlockText {
					return nil, false, dsUnsupported("non-text system message")
				}
				text.WriteString(block.Text)
			}
			if inHistory && len(messages) > 0 {
				if text.Len() == 0 {
					return nil, false, dsUnsupported("empty in-history system update")
				}
				systemUpdates = append(systemUpdates, dsMessage{Role: "system", Content: []any{wireText{Type: "text", Text: text.String()}}})
			} else {
				historySystem = text.String()
			}
			continue
		}
		var content []any
		switch message.Role {
		case RoleAssistant:
			signatures := deepSeekReplay(message, req.Model)
			for i, block := range message.Content {
				switch block.Type {
				case BlockText:
					if block.Text != "" {
						content = append(content, wireText{Type: "text", Text: block.Text})
					}
				case BlockReasoning:
					thinking := dsThinking{Type: "thinking", Thinking: block.Text}
					if signatures != nil {
						thinking.Signature = signatures[i]
					}
					content = append(content, thinking)
				case BlockToolCall:
					content = append(content, wireToolUse{Type: "tool_use", ID: block.ID, Name: block.Name, Input: toolInput(block.Arguments)})
				default:
					return nil, false, dsUnsupported("assistant content " + string(block.Type))
				}
			}
		case RoleTool:
			input, err := c.input(message.Content, images, fileIDs)
			if err != nil {
				return nil, false, err
			}
			// dsh's adapter sends is_error whenever the result says, and a tool
			// result always says (adapter.ts: message.isError === undefined only
			// for messages that are not tool results).
			isError := message.IsError
			result := dsToolResult{Type: "tool_result", ToolUseID: message.ToolCallID, Content: input, IsError: &isError}
			content = []any{result}
		case RoleUser:
			input, err := c.input(message.Content, images, fileIDs)
			if err != nil {
				return nil, false, err
			}
			content = input
		default:
			return nil, false, &Failure{Message: fmt.Sprintf("unknown message role %q", message.Role), Code: CodeInvalidRequest}
		}
		if (message.Role == RoleUser || message.Role == RoleAssistant) && len(content) == 0 {
			continue
		}
		if message.Role == RoleAssistant {
			if err := flush(); err != nil {
				return nil, false, err
			}
		}
		role := string(message.Role)
		if message.Role == RoleTool {
			role = "user"
		}
		if n := len(messages); n > 0 && messages[n-1].Role == role {
			messages[n-1].Content = append(messages[n-1].Content, content...)
		} else {
			messages = append(messages, dsMessage{Role: role, Content: content})
		}
	}
	if err := flush(); err != nil {
		return nil, false, err
	}
	// Tool calls need their results in the next user turn, results first.
	pending := map[string]bool{}
	for i := range messages {
		message := &messages[i]
		switch message.Role {
		case "assistant":
			pending = map[string]bool{}
			for _, block := range message.Content {
				if use, ok := block.(wireToolUse); ok {
					if pending[use.ID] {
						return nil, false, &Failure{Message: "DeepSeek Messages duplicate tool call id", Code: CodeInvalidRequest}
					}
					pending[use.ID] = true
				}
			}
		case "user":
			var results, rest []any
			for _, block := range message.Content {
				if result, ok := block.(dsToolResult); ok {
					if !pending[result.ToolUseID] {
						return nil, false, &Failure{Message: "DeepSeek Messages tool result has no matching call", Code: CodeInvalidRequest}
					}
					delete(pending, result.ToolUseID)
					results = append(results, block)
				} else {
					rest = append(rest, block)
				}
			}
			if len(pending) > 0 {
				return nil, false, &Failure{Message: "DeepSeek Messages tool calls need immediate results", Code: CodeInvalidRequest}
			}
			message.Content = append(results, rest...)
		}
	}
	if len(pending) > 0 {
		return nil, false, &Failure{Message: "DeepSeek Messages history ends with unresolved tools", Code: CodeInvalidRequest}
	}
	effort, err := c.effort(req.ReasoningEffort)
	if err != nil {
		return nil, false, err
	}
	out := dsRequest{Model: req.Model, Stream: true, Messages: messages, Temperature: req.Temperature, StopSequences: req.Stop}
	if out.Messages == nil {
		out.Messages = []dsMessage{}
	}
	out.MaxTokens = req.MaxTokens
	if out.MaxTokens <= 0 {
		out.MaxTokens = spec.MaxTokens
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = c.config.DefaultMaxTokens
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = DeepSeekDefaultMaxTokens
	}
	if effort == "off" {
		out.Thinking.Type = "disabled"
	} else {
		out.Thinking.Type = "enabled"
		out.OutputConfig = &struct {
			Effort string `json:"effort"`
		}{Effort: effort}
	}
	var system []string
	for _, part := range []string{req.System, historySystem} {
		if part != "" {
			system = append(system, part)
		}
	}
	out.System = strings.Join(system, "\n\n")
	for _, tool := range req.Tools {
		schema := tool.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out.Tools = append(out.Tools, dsTool{Name: tool.Name, Description: tool.Description, InputSchema: schema, DeferLoading: tool.DeferLoading})
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, false, &Failure{Message: err.Error(), Code: CodeInvalidRequest}
	}
	return body, toolChanges, nil
}

// effort resolves the request's reasoning effort against the route defaults
// (serialize.ts): off, low, high or max; thinking disabled allows only off.
func (c *deepSeekClient) effort(requested string) (string, error) {
	effort := requested
	if effort == "" {
		effort = c.config.ReasoningEffort
	}
	if effort == "" {
		if c.config.Thinking == "disabled" {
			effort = "off"
		} else {
			effort = "high"
		}
	}
	switch effort {
	case "off", "low", "high", "max":
	default:
		return "", &Failure{Message: "DeepSeek Messages does not support reasoning effort " + effort, Code: CodeUnsupportedReasoningEffort}
	}
	if c.config.Thinking == "disabled" && effort != "off" {
		return "", &Failure{Message: "DeepSeek Messages does not support reasoning effort " + effort, Code: CodeUnsupportedReasoningEffort}
	}
	return effort, nil
}

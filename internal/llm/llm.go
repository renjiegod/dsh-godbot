// Types adapted from @deepseek-ai/dsh-llm 0.2.2-rc.5 (MIT). See THIRD_PARTY_NOTICES.

// Package llm is Godbot's model gateway: one streaming client per wire protocol and
// the provider-neutral request, chunk and failure types the agent loop consumes.
//
// The types follow dsh 0.2.2-rc.5's @deepseek-ai/dsh-llm (types.ts, message.ts):
// imported session logs store messages in that shape, and the turn engine's failover
// and retry rules (contracts/semantics/turns.md §2.4, §8) read its chunk and failure
// vocabulary. Field names keep dsh's JSON spelling so a Message decoded from an
// imported `user/message` or `assistant/message` event round-trips unchanged.
//
// Four protocols are written in-house (GO_REWRITE_IMPLEMENTATION_PLAN.md, decision
// 6): OpenAI Chat Completions, OpenAI Responses, Anthropic Messages and DeepSeek.
// Each gateway's quirks are configuration (Config, Compat, ModelSpec), not code
// paths per gateway. The OpenAI clients follow the pi-ai routes dsh 0.2.2-rc.5 used
// (dsh-llm-pi-ai over @earendil-works/pi-ai 1.6.0) and write the same `pi-ai`
// replay state, so a session imported from the JS host replays unchanged.
package llm

import (
	"context"
	"encoding/json"
)

// Protocol names a wire protocol a provider speaks.
type Protocol string

const (
	OpenAIChat        Protocol = "openai-chat"
	OpenAIResponses   Protocol = "openai-responses"
	AnthropicMessages Protocol = "anthropic-messages"
	DeepSeek          Protocol = "deepseek"
)

// Protocols lists every protocol the gateway must speak, in plan order.
var Protocols = []Protocol{OpenAIChat, OpenAIResponses, AnthropicMessages, DeepSeek}

// Role is a message role (dsh-llm message.ts MessageRoleMap).
type Role string

const (
	RoleSystem    Role = "system"
	RoleDeveloper Role = "developer"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// BlockType is a content block's `type` tag (dsh-llm types.ts ContentBlockMap).
type BlockType string

const (
	BlockText         BlockType = "text"
	BlockReasoning    BlockType = "reasoning"
	BlockImage        BlockType = "image"
	BlockFile         BlockType = "file"
	BlockToolCall     BlockType = "tool-call"
	BlockToolAddition BlockType = "tool-addition"
	BlockToolRemoval  BlockType = "tool-removal"
)

// Block is one content block. Only the fields of its Type are set. Attachment is the
// durable attachment reference exactly as the session log stores it; a client that
// must send image bytes resolves it through Request.ResolveImage.
type Block struct {
	Type BlockType `json:"type"`
	// text, reasoning
	Text string `json:"text,omitempty"`
	// tool-call: provider call id, tool name and the raw JSON arguments.
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// tool-addition, tool-removal
	ToolName string `json:"toolName,omitempty"`
	// image, file
	Attachment json.RawMessage `json:"attachment,omitempty"`
	Offloaded  bool            `json:"offloaded,omitempty"`
}

// Text returns a text block.
func Text(text string) Block { return Block{Type: BlockText, Text: text} }

// ToolCall returns a tool-call block.
func ToolCall(id, name, arguments string) Block {
	return Block{Type: BlockToolCall, ID: id, Name: name, Arguments: arguments}
}

// Message is one conversation message (dsh-llm message.ts). Source is kept opaque:
// adapters never read it, and the turn engine decodes the kinds it routes on.
type Message struct {
	ID         string          `json:"id,omitempty"`
	Role       Role            `json:"role"`
	Content    []Block         `json:"content"`
	Source     json.RawMessage `json:"source,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
	IsError    bool            `json:"isError,omitempty"`
}

// ToolSchema describes a tool as sent to the model.
type ToolSchema struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Parameters   json.RawMessage `json:"parameters"`
	DeferLoading bool            `json:"deferLoading,omitempty"`
}

// Image is resolved image bytes for one request. Width and Height are the request
// preview's pixel size. Handle is the text dsh puts before every image occurrence
// (dsh-llm requestImageHandleText: identity, preview size and the local path the
// model's tools can open); request assembly builds it, and a client sends it as a
// text block right before the image when it is set.
type Image struct {
	MediaType string
	Data      []byte
	Width     int
	Height    int
	Handle    string
}

// Request is one fully assembled model request (dsh-llm GenerateOptions).
type Request struct {
	Provider        string
	Model           string
	ReasoningEffort string
	// Messages in provider order. A loop-built request carries its system prompt as a
	// leading system message; System is for one-shot callers.
	Messages    []Message
	System      string
	Tools       []ToolSchema
	Temperature *float64
	MaxTokens   int
	Stop        []string
	// SessionID is the session the request belongs to. Clients send it as the
	// x-godbot-session-id header (docs/go-rewrite/g2-e2e-map.md).
	SessionID string
	// PinModel keeps a private tool result on the request's chosen model route.
	PinModel bool
	// Purpose classifies an auxiliary call (title, compaction, memory); empty for
	// ordinary conversation requests.
	Purpose string
	// ResolveImage loads the bytes of an image block's attachment reference.
	ResolveImage func(ctx context.Context, attachment json.RawMessage) (Image, error)
}

// Usage is token accounting for one call. Counts are disjoint: InputTokens excludes
// cached input, which CacheReadTokens and CacheWriteTokens report.
type Usage struct {
	InputTokens      int  `json:"inputTokens"`
	OutputTokens     int  `json:"outputTokens"`
	TotalTokens      *int `json:"totalTokens,omitempty"`
	CacheReadTokens  *int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int `json:"cacheWriteTokens,omitempty"`
	ReasoningTokens  *int `json:"reasoningTokens,omitempty"`
}

// FinishKind is why a response stopped (dsh-llm FinishReasonMap).
type FinishKind string

const (
	FinishStop      FinishKind = "stop"
	FinishToolCalls FinishKind = "tool-calls"
	FinishMaxTokens FinishKind = "max-tokens"
	FinishAborted   FinishKind = "aborted"
	FinishError     FinishKind = "error"
)

// Finish is the terminal reason. Failure is set for aborted and error.
type Finish struct {
	Kind    FinishKind `json:"kind"`
	Failure *Failure   `json:"failure,omitempty"`
}

// ChunkType tags a stream chunk (dsh-llm StreamChunk).
type ChunkType string

const (
	ChunkBlockStart     ChunkType = "block-start"
	ChunkTextDelta      ChunkType = "text-delta"
	ChunkReasoningDelta ChunkType = "reasoning-delta"
	ChunkToolCallDelta  ChunkType = "tool-call-delta"
	ChunkBlockEnd       ChunkType = "block-end"
	ChunkUsage          ChunkType = "usage"
	ChunkFinish         ChunkType = "finish"
)

// Chunk is one streamed protocol event. Block indexes are dense in first-seen order
// and correlate interleaved deltas; block-end carries the assembled block. A client
// emits usage before the terminal finish and nothing after it.
type Chunk struct {
	Type      ChunkType
	Index     int
	BlockType BlockType // block-start
	Text      string    // text-delta, reasoning-delta
	// tool-call-delta: the call id, the name on the first delta, and raw JSON.
	ID             string
	Name           string
	ArgumentsDelta string
	Block          *Block  // block-end
	Usage          *Usage  // usage
	Finish         *Finish // finish
	// ReplayState is adapter-private metadata of a successful response (finish).
	ReplayState json.RawMessage
}

// AdvancesReply reports content or a tool call. Transport and accounting events
// can arrive while the model is stalled.
func (c Chunk) AdvancesReply() bool {
	switch c.Type {
	case ChunkTextDelta, ChunkReasoningDelta:
		return c.Text != ""
	case ChunkToolCallDelta:
		return c.ID != "" || c.Name != "" || c.ArgumentsDelta != ""
	case ChunkBlockEnd:
		return c.Block != nil
	default:
		return false
	}
}

// Stream yields the chunks of one response. Recv returns io.EOF after the finish
// chunk. Any other error is a *Failure and ends the stream. Close releases the
// connection; it is safe to call more than once.
type Stream interface {
	Recv() (Chunk, error)
	Close() error
}

// Client opens a streaming request against one provider route.
type Client interface {
	Protocol() Protocol
	Stream(ctx context.Context, req Request) (Stream, error)
}

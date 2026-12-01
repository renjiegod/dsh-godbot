// Token metering adapted from @deepseek-ai/dsh-token-meter 0.2.2-rc.5 (MIT):
// estimate.ts (the fixed heuristic) and turn-usage.ts (usage folding). See
// THIRD_PARTY_NOTICES.

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"unicode/utf16"
)

// The fixed estimator's constants (estimate.ts).
const (
	charsPerToken = 4
	blockOverhead = 4
	// RoleOverhead is the per-message overhead the estimator adds.
	RoleOverhead = 4
)

// jsLength is a JavaScript string's length: UTF-16 code units.
func jsLength(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

func ceilTokens(chars int) int { return (chars + charsPerToken - 1) / charsPerToken }

// jsJSON is JSON.stringify for estimator input: no HTML escaping.
func jsJSON(value any) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return string(bytes.TrimRight(out.Bytes(), "\n"))
}

// EstimateContent is the heuristic token price of content blocks.
func EstimateContent(blocks []Block) int {
	tokens := 0
	for _, block := range blocks {
		switch block.Type {
		case BlockText, BlockReasoning:
			tokens += ceilTokens(jsLength(block.Text)) + blockOverhead
		case BlockToolCall:
			tokens += ceilTokens(jsLength(block.Name)) + ceilTokens(jsLength(block.Arguments)) + blockOverhead
		default:
			reference := block
			reference.Offloaded = false
			tokens += blockOverhead + ceilTokens(jsLength(jsJSON(reference)))
		}
	}
	return tokens
}

// EstimateMessage is the heuristic token price of one message.
func EstimateMessage(message Message) int {
	if message.Role == RoleSystem {
		if len(message.Content) == 0 {
			return 0
		}
		chars := 0
		for _, block := range message.Content {
			if block.Type == BlockText {
				chars += jsLength(block.Text)
			} else {
				chars += jsLength(jsJSON(block))
			}
		}
		return ceilTokens(chars) + RoleOverhead
	}
	return EstimateContent(message.Content) + RoleOverhead
}

// EstimateTools is the heuristic token price of a tool declaration list.
func EstimateTools(tools []ToolSchema) int {
	if len(tools) == 0 {
		return 0
	}
	return ceilTokens(jsLength(jsJSON(tools))) + blockOverhead
}

// Route names the provider and model of a metered call.
type Route struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// TurnUsage is the folded usage of several calls (turn-usage.ts TurnTokenUsage).
// Optional counts are present only when some call reported them.
type TurnUsage struct {
	UncachedInputTokens int     `json:"uncachedInputTokens"`
	OutputTokens        int     `json:"outputTokens"`
	TotalTokens         int     `json:"totalTokens"`
	CacheReadTokens     *int    `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens    *int    `json:"cacheWriteTokens,omitempty"`
	ReasoningTokens     *int    `json:"reasoningTokens,omitempty"`
	Routes              []Route `json:"routes,omitempty"`
}

// Meter folds the final usage of model calls. It is safe for concurrent use.
type Meter struct {
	mu    sync.Mutex
	usage TurnUsage
	calls int
}

func addOptional(into **int, value *int) {
	if value == nil {
		return
	}
	if *into == nil {
		zero := 0
		*into = &zero
	}
	**into += *value
}

// Add folds one call's final usage. A call that reported no total counts its
// input, output and cache tokens.
func (m *Meter) Add(route Route, usage Usage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.usage.UncachedInputTokens += usage.InputTokens
	m.usage.OutputTokens += usage.OutputTokens
	if usage.TotalTokens != nil {
		m.usage.TotalTokens += *usage.TotalTokens
	} else {
		total := usage.InputTokens + usage.OutputTokens
		if usage.CacheReadTokens != nil {
			total += *usage.CacheReadTokens
		}
		if usage.CacheWriteTokens != nil {
			total += *usage.CacheWriteTokens
		}
		m.usage.TotalTokens += total
	}
	addOptional(&m.usage.CacheReadTokens, usage.CacheReadTokens)
	addOptional(&m.usage.CacheWriteTokens, usage.CacheWriteTokens)
	addOptional(&m.usage.ReasoningTokens, usage.ReasoningTokens)
	if route.Provider != "" && route.Model != "" {
		for _, seen := range m.usage.Routes {
			if seen == route {
				return
			}
		}
		m.usage.Routes = append(m.usage.Routes, route)
	}
}

// Usage returns the folded usage so far and the number of calls folded.
func (m *Meter) Usage() (TurnUsage, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.usage
	out.Routes = append([]Route(nil), m.usage.Routes...)
	copyOptional := func(value *int) *int {
		if value == nil {
			return nil
		}
		copied := *value
		return &copied
	}
	out.CacheReadTokens = copyOptional(m.usage.CacheReadTokens)
	out.CacheWriteTokens = copyOptional(m.usage.CacheWriteTokens)
	out.ReasoningTokens = copyOptional(m.usage.ReasoningTokens)
	return out, m.calls
}

// Metered wraps a client so the final usage of every stream reaches the meter.
// A failed call's usage counts too: providers bill tokens consumed before a
// refusal or a truncation.
func Metered(client Client, meter *Meter, provider string) Client {
	return meteredClient{Client: client, meter: meter, provider: provider}
}

type meteredClient struct {
	Client
	meter    *Meter
	provider string
}

func (c meteredClient) Stream(ctx context.Context, req Request) (Stream, error) {
	stream, err := c.Client.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	provider := c.provider
	if provider == "" {
		provider = req.Provider
	}
	return &meteredStream{Stream: stream, meter: c.meter, route: Route{Provider: provider, Model: req.Model}}, nil
}

type meteredStream struct {
	Stream
	meter   *Meter
	route   Route
	last    *Usage
	settled bool
}

func (s *meteredStream) settle() {
	if !s.settled {
		s.settled = true
		if s.last != nil {
			s.meter.Add(s.route, *s.last)
		}
	}
}

func (s *meteredStream) Recv() (Chunk, error) {
	chunk, err := s.Stream.Recv()
	if err == nil && chunk.Type == ChunkUsage && chunk.Usage != nil {
		usage := *chunk.Usage
		s.last = &usage
	}
	if err != nil {
		s.settle()
	}
	return chunk, err
}

// Close counts usage already reported by a stream the caller abandons.
func (s *meteredStream) Close() error {
	s.settle()
	return s.Stream.Close()
}

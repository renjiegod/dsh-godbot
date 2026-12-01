// Package fakemessages is a scripted Messages-protocol model for Go host tests:
// the frozen fixture test/e2e/model.mjs ported to Go, with a reply callback that
// may wait (the frozen cases hold a request open with a promise), answer with
// tool calls, stop at max tokens or fail. It answers POST …/messages (streaming
// and not) and GET …/models, reads the session from x-godbot-session-id (or the
// legacy x-deepseek-harness-session-id), and records every call, exactly as
// model.mjs does. The DeepSeek and Anthropic Messages routes of internal/llm
// both speak to it.
package fakemessages

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// DefaultReply is model.mjs's answer when the scenario gives none.
const DefaultReply = "Fixture model acknowledged the request."

// Call is one request the model received.
type Call struct {
	ID        string
	SessionID *string
	Header    http.Header
	Body      json.RawMessage
}

// Session is the session the request named ("" for none).
func (c Call) Session() string {
	if c.SessionID == nil {
		return ""
	}
	return *c.SessionID
}

// Message is one wire message of a request.
type Message struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

// Request is the parts of a request body the tests read.
type Request struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Tools    []struct {
		Name string `json:"name"`
	} `json:"tools"`
	MaxTokens int `json:"max_tokens"`
}

// Request decodes the body.
func (c Call) Request() Request {
	var r Request
	_ = json.Unmarshal(c.Body, &r)
	return r
}

// LastUserInput is model.mjs's inputOf: the JSON of the last user message's
// content.
func (c Call) LastUserInput() string {
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(c.Body, &body)
	for i := len(body.Messages) - 1; i >= 0; i-- {
		if body.Messages[i].Role == "user" {
			return string(body.Messages[i].Content)
		}
	}
	return ""
}

// ToolNames lists the tools the request offered.
func (c Call) ToolNames() []string {
	var out []string
	for _, tool := range c.Request().Tools {
		out = append(out, tool.Name)
	}
	return out
}

// Text is a text block.
func Text(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

// ToolUse is a tool_use block; input is any JSON value.
func ToolUse(id, name string, input any) map[string]any {
	if id == "" {
		id = "toolu_" + uuid.NewString()[:8]
	}
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
}

// Response is a reply with an explicit stop reason (max_tokens).
type Response struct {
	Blocks     []map[string]any
	StopReason string
}

// Failure is an HTTP failure; RetryAfter (seconds) is sent when set.
type Failure struct {
	Status     int
	Message    string
	RetryAfter int
}

// Responder answers one call: a string, []map[string]any blocks, a Response or
// a Failure. It may block; ctx ends when the caller goes away or the test ends.
type Responder func(ctx context.Context, call Call) any

// Model is a running fake.
type Model struct {
	// URL is the base URL a route configures, ending in /v1.
	URL string

	server  *httptest.Server
	done    chan struct{}
	mu      sync.Mutex
	calls   []Call
	respond Responder
	models  []string
	notify  chan struct{}
}

// Start runs a fake and stops it when the test ends; held replies are released
// first.
func Start(t testing.TB) *Model {
	t.Helper()
	m := &Model{done: make(chan struct{}), notify: make(chan struct{}, 1), models: []string{"deepseek-flash"}}
	m.server = httptest.NewServer(http.HandlerFunc(m.serve))
	m.URL = m.server.URL + "/v1"
	t.Cleanup(func() {
		close(m.done)
		m.server.CloseClientConnections()
		m.server.Close()
	})
	return m
}

// Respond sets how calls are answered (nil: the default reply).
func (m *Model) Respond(f Responder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.respond = f
}

// Calls returns the requests received so far.
func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// Wait waits until cond holds over the calls received.
func (m *Model) Wait(t testing.TB, what string, cond func([]Call) bool) []Call {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		if calls := m.Calls(); cond(calls) {
			return calls
		}
		select {
		case <-m.notify:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s (%d model calls)", what, len(m.Calls()))
		}
	}
}

// Matching filters calls.
func Matching(calls []Call, keep func(Call) bool) []Call {
	var out []Call
	for _, call := range calls {
		if keep(call) {
			out = append(out, call)
		}
	}
	return out
}

func (m *Model) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodGet && strings.HasSuffix(path, "/models") {
		m.mu.Lock()
		var data []map[string]any
		for _, id := range m.models {
			data = append(data, map[string]any{"id": id, "type": "model"})
		}
		m.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	if r.Method != http.MethodPost || !strings.HasSuffix(path, "/messages") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	call := Call{ID: uuid.NewString(), Header: r.Header.Clone(), Body: raw}
	if id := r.Header.Get("x-godbot-session-id"); id != "" {
		call.SessionID = &id
	} else if id := r.Header.Get("x-deepseek-harness-session-id"); id != "" {
		call.SessionID = &id
	}
	m.mu.Lock()
	m.calls = append(m.calls, call)
	respond := m.respond
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-m.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	var output any = DefaultReply
	if respond != nil {
		output = respond(ctx, call)
	}
	if ctx.Err() != nil {
		return
	}
	var blocks []map[string]any
	stop := ""
	switch out := output.(type) {
	case Failure:
		w.Header().Set("content-type", "application/json")
		if out.RetryAfter > 0 {
			w.Header().Set("retry-after", fmt.Sprint(out.RetryAfter))
		}
		w.WriteHeader(out.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": out.Message}})
		return
	case string:
		blocks = []map[string]any{Text(out)}
	case []map[string]any:
		blocks = out
	case Response:
		blocks, stop = out.Blocks, out.StopReason
	case nil:
		blocks = []map[string]any{Text(DefaultReply)}
	default:
		panic(fmt.Sprintf("fakemessages: unsupported reply %T", output))
	}
	var body struct {
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		Messages json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)
	blocksJSON, _ := json.Marshal(blocks)
	usage := map[string]any{"input_tokens": int(math.Ceil(float64(len(body.Messages)) / 4)), "output_tokens": int(math.Ceil(float64(len(blocksJSON)) / 4))}
	if stop == "" {
		stop = "end_turn"
		for _, block := range blocks {
			if block["type"] == "tool_use" {
				stop = "tool_use"
			}
		}
	}
	message := map[string]any{"id": call.ID, "type": "message", "model": body.Model, "role": "assistant"}
	if !body.Stream {
		message["content"], message["usage"], message["stop_reason"], message["stop_sequence"] = blocks, usage, stop, nil
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	send := func(event map[string]any) {
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	start := map[string]any{}
	for k, v := range message {
		start[k] = v
	}
	start["content"] = []any{}
	start["usage"] = map[string]any{"input_tokens": usage["input_tokens"], "output_tokens": 0}
	send(map[string]any{"type": "message_start", "message": start})
	for index, block := range blocks {
		switch block["type"] {
		case "text":
			send(map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "text", "text": ""}})
			send(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "text_delta", "text": block["text"]}})
		case "tool_use":
			input, _ := json.Marshal(block["input"])
			send(map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}}})
			send(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		default:
			panic(fmt.Sprintf("fakemessages: unsupported block %v", block["type"]))
		}
		send(map[string]any{"type": "content_block_stop", "index": index})
	}
	send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": usage["output_tokens"]}})
	send(map[string]any{"type": "message_stop"})
}

// Package fakeopenai is a scripted OpenAI-compatible model for Go tests: Chat
// Completions or Responses streaming over SSE, plus GET /models. It mirrors the
// frozen Messages fixture (test/e2e/model.mjs, driven by internal/testutil/
// fakemodel): the same default reply, the same queued replies and failures, the
// same session header, so the gateway's conformance cases run unchanged against
// all four protocols. The frozen test/ directory only speaks Messages and stays
// untouched.
package fakeopenai

import (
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
	"github.com/renjiegod/godbot/internal/testutil/fakemodel"
)

// Protocol selects the wire the fake speaks.
type Protocol string

const (
	Chat      Protocol = "chat"
	Responses Protocol = "responses"
)

// DefaultReply is the fixture's answer when nothing is queued (as model.mjs).
const DefaultReply = "Fixture model acknowledged the request."

// Model is a running fake. URL is the base URL a route configures (ending in /v1).
type Model struct {
	URL      string
	Protocol Protocol
	// Models is what GET /models lists.
	Models []string

	server *httptest.Server
	mu     sync.Mutex
	queue  []entry
	calls  []fakemodel.Call
	notify chan struct{}
}

type entry struct {
	reply   any
	failure *failure
}

type failure struct {
	status     int
	message    string
	retryAfter int
}

// Start runs a fake and stops it when the test ends.
func Start(t testing.TB, protocol Protocol) *Model {
	t.Helper()
	m := &Model{Protocol: protocol, Models: []string{"gpt-fixture"}, notify: make(chan struct{}, 1)}
	m.server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.server.Close)
	m.URL = m.server.URL + "/v1"
	return m
}

// Reply queues the next answer: a string, or Messages-style blocks such as
// {"type":"tool_use","id":…,"name":…,"input":{…}} and {"type":"text","text":…}.
func (m *Model) Reply(t testing.TB, reply any) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = append(m.queue, entry{reply: reply})
}

// Fail queues an HTTP failure; retryAfter (seconds) is sent as Retry-After when set.
func (m *Model) Fail(t testing.TB, status int, message string, retryAfter int) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = append(m.queue, entry{failure: &failure{status: status, message: message, retryAfter: retryAfter}})
}

// Calls returns the requests received so far.
func (m *Model) Calls() []fakemodel.Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]fakemodel.Call(nil), m.calls...)
}

// WaitCalls waits until at least n requests have arrived.
func (m *Model) WaitCalls(t testing.TB, n int) []fakemodel.Call {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if calls := m.Calls(); len(calls) >= n {
			return calls
		}
		select {
		case <-m.notify:
		case <-deadline:
			t.Fatalf("fake model saw %d requests, want %d", len(m.Calls()), n)
		}
	}
}

func (m *Model) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodGet && strings.HasSuffix(path, "/models") {
		var data []map[string]any
		for _, id := range m.Models {
			data = append(data, map[string]any{"id": id, "object": "model", "owned_by": "fixture"})
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
		return
	}
	endpoint := "/chat/completions"
	if m.Protocol == Responses {
		endpoint = "/responses"
	}
	if r.Method != http.MethodPost || !strings.HasSuffix(path, endpoint) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	call := fakemodel.Call{ID: uuid.NewString(), Body: raw}
	if session := r.Header.Get("x-godbot-session-id"); session != "" {
		call.SessionID = &session
	}
	m.mu.Lock()
	m.calls = append(m.calls, call)
	var next *entry
	if len(m.queue) > 0 {
		next = &m.queue[0]
		m.queue = m.queue[1:]
	}
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	if next != nil && next.failure != nil {
		f := next.failure
		w.Header().Set("content-type", "application/json")
		if f.retryAfter > 0 {
			w.Header().Set("retry-after", fmt.Sprint(f.retryAfter))
		}
		w.WriteHeader(f.status)
		kind := "server_error"
		if f.status < 500 {
			kind = "invalid_request_error"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": f.message, "type": kind, "code": nil}})
		return
	}
	var reply any = DefaultReply
	if next != nil {
		reply = next.reply
	}
	blocks, err := normalize(reply)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	conversation := body["messages"]
	if m.Protocol == Responses {
		conversation = body["input"]
	}
	blockJSON, _ := json.Marshal(blocks)
	input := int(math.Ceil(float64(len(conversation)) / 4))
	output := int(math.Ceil(float64(len(blockJSON)) / 4))
	var model string
	_ = json.Unmarshal(body["model"], &model)
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	if m.Protocol == Responses {
		writeResponses(w, call.ID, model, blocks, input, output)
	} else {
		writeChat(w, call.ID, model, blocks, input, output)
	}
}

type block struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

func normalize(reply any) ([]block, error) {
	if text, ok := reply.(string); ok {
		return []block{{Type: "text", Text: text}}, nil
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	var blocks []block
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	for i := range blocks {
		if blocks[i].Type == "tool_use" && blocks[i].ID == "" {
			blocks[i].ID = "call_" + uuid.NewString()[:8]
		}
		if blocks[i].Type == "tool_use" && len(blocks[i].Input) == 0 {
			blocks[i].Input = json.RawMessage(`{}`)
		}
	}
	return blocks, nil
}

func send(w http.ResponseWriter, event string, data any) {
	raw, _ := json.Marshal(data)
	if event != "" {
		fmt.Fprintf(w, "event: %s\n", event)
	}
	fmt.Fprintf(w, "data: %s\n\n", raw)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func writeChat(w http.ResponseWriter, id, model string, blocks []block, input, output int) {
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": "chatcmpl-" + id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	send(w, "", chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	tools := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			send(w, "", chunk(map[string]any{"content": b.Text}, nil))
		case "tool_use":
			send(w, "", chunk(map[string]any{"tool_calls": []any{map[string]any{"index": tools, "id": b.ID, "type": "function",
				"function": map[string]any{"name": b.Name, "arguments": ""}}}}, nil))
			send(w, "", chunk(map[string]any{"tool_calls": []any{map[string]any{"index": tools, "function": map[string]any{"arguments": string(b.Input)}}}}, nil))
			tools++
		}
	}
	finish := "stop"
	if tools > 0 {
		finish = "tool_calls"
	}
	send(w, "", chunk(map[string]any{}, finish))
	send(w, "", map[string]any{"id": "chatcmpl-" + id, "object": "chat.completion.chunk", "model": model, "choices": []any{},
		"usage": map[string]any{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func writeResponses(w http.ResponseWriter, id, model string, blocks []block, input, output int) {
	responseID := "resp_" + strings.ReplaceAll(id, "-", "")
	send(w, "response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": responseID, "status": "in_progress", "model": model}})
	var items []any
	for index, b := range blocks {
		switch b.Type {
		case "text":
			itemID := fmt.Sprintf("msg_%d", index)
			send(w, "response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": index,
				"item": map[string]any{"type": "message", "id": itemID, "role": "assistant", "status": "in_progress", "content": []any{}}})
			send(w, "response.output_text.delta", map[string]any{"type": "response.output_text.delta", "output_index": index, "item_id": itemID, "content_index": 0, "delta": b.Text})
			item := map[string]any{"type": "message", "id": itemID, "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": b.Text, "annotations": []any{}}}}
			send(w, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": index, "item": item})
			items = append(items, item)
		case "tool_use":
			itemID := fmt.Sprintf("fc_%d", index)
			send(w, "response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": index,
				"item": map[string]any{"type": "function_call", "id": itemID, "call_id": b.ID, "name": b.Name, "arguments": "", "status": "in_progress"}})
			send(w, "response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "output_index": index, "item_id": itemID, "delta": string(b.Input)})
			send(w, "response.function_call_arguments.done", map[string]any{"type": "response.function_call_arguments.done", "output_index": index, "item_id": itemID, "arguments": string(b.Input)})
			item := map[string]any{"type": "function_call", "id": itemID, "call_id": b.ID, "name": b.Name, "arguments": string(b.Input), "status": "completed"}
			send(w, "response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": index, "item": item})
			items = append(items, item)
		}
	}
	send(w, "response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"id": responseID, "status": "completed", "model": model,
		"output": items, "usage": map[string]any{"input_tokens": input, "output_tokens": output, "total_tokens": input + output}}})
}

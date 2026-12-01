// Ported from src/team/mcp.js (LoopbackMcp), which adapts DS Bot's loopback MCP
// server (Apache-2.0). See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/llm"
)

// mcpProtocolVersion is the MCP revision the loopback server speaks.
const mcpProtocolVersion = "2025-03-26"

// mcpKeepalive is how often a tool call that waits for its result sends a progress
// notification, so the CLI keeps waiting while Godbot runs the call.
var mcpKeepalive = 20 * time.Second

// TeamServer is the loopback MCP server of one CLI conversation: Streamable HTTP on
// 127.0.0.1 with a random port and a per-conversation bearer token. It serves the
// conversation's team tools; every call goes to onCall, which answers once
// Godbot has run it (the turn's tool batch, approvals included).
type TeamServer struct {
	URL   string
	Token string

	tools    func() []llm.ToolSchema
	onCall   func(ctx context.Context, call TeamCall) TeamResult
	listener net.Listener
	server   *http.Server

	mu     sync.Mutex
	calls  map[string]context.CancelFunc
	closed bool
}

// TeamCall is one tools/call from the CLI.
type TeamCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// TeamResult is a call's answer.
type TeamResult struct {
	Text    string
	IsError bool
}

// StartTeamServer listens on a random loopback port.
func StartTeamServer(tools func() []llm.ToolSchema, onCall func(ctx context.Context, call TeamCall) TeamResult) (*TeamServer, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		listener.Close()
		return nil, err
	}
	s := &TeamServer{Token: hex.EncodeToString(token), tools: tools, onCall: onCall, listener: listener, calls: map[string]context.CancelFunc{}}
	s.URL = "http://" + listener.Addr().String() + "/mcp"
	s.server = &http.Server{Handler: http.HandlerFunc(s.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(listener) }()
	return s, nil
}

// MCP is the server as a CLI session's configuration names it.
func (s *TeamServer) MCP() *MCP { return &MCP{URL: s.URL, Token: s.Token} }

// Close fails the calls that still wait and stops listening.
func (s *TeamServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	calls := s.calls
	s.calls = map[string]context.CancelFunc{}
	s.mu.Unlock()
	for _, cancel := range calls {
		cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.server.Shutdown(ctx)
	_ = s.server.Close()
}

type mcpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (s *TeamServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"unauthorized"}}`))
		return
	}
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var batch []mcpMessage
	single := false
	if err := json.Unmarshal(body, &batch); err != nil {
		var one mcpMessage
		if err := json.Unmarshal(body, &one); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		batch, single = []mcpMessage{one}, true
	}
	var requests []mcpMessage
	for _, m := range batch {
		if m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null" {
			requests = append(requests, m)
		}
	}
	// Notifications and responses get 202 with no body.
	if len(requests) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	for _, m := range requests {
		if m.Method == "tools/call" {
			s.serveCall(w, r, m)
			return
		}
	}
	replies := make([]any, 0, len(requests))
	for _, m := range requests {
		replies = append(replies, s.answer(m))
	}
	w.Header().Set("Content-Type", "application/json")
	if single {
		_ = json.NewEncoder(w).Encode(replies[0])
		return
	}
	_ = json.NewEncoder(w).Encode(replies)
}

func rpcReply(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func (s *TeamServer) answer(m mcpMessage) any {
	switch m.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &params)
		version := params.ProtocolVersion
		if version == "" {
			version = mcpProtocolVersion
		}
		return rpcReply(m.ID, map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "godbot", "version": "1"}})
	case "ping":
		return rpcReply(m.ID, map[string]any{})
	case "tools/list":
		tools := []map[string]any{}
		for _, schema := range s.tools() {
			var parameters any = map[string]any{"type": "object", "properties": map[string]any{}}
			if len(schema.Parameters) > 0 {
				var decoded any
				if json.Unmarshal(schema.Parameters, &decoded) == nil {
					parameters = decoded
					// A connector tool's schema comes already expanded for the CLI
					// (connectors.BridgeSchema); flattening would drop what it keeps.
					if !strings.HasPrefix(schema.Name, "mcp__") {
						parameters = FlattenSchema(decoded)
					}
				}
			}
			tools = append(tools, map[string]any{"name": schema.Name, "description": schema.Description, "inputSchema": parameters})
		}
		return rpcReply(m.ID, map[string]any{"tools": tools})
	}
	return map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found: " + m.Method}}
}

// serveCall answers tools/call on an SSE stream: progress notifications keep the
// CLI patient while Godbot runs the call, then the result arrives on the same
// stream.
func (s *TeamServer) serveCall(w http.ResponseWriter, r *http.Request, m mcpMessage) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken any `json:"progressToken"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(m.Params, &params)
	callID := "mcp-" + uuid.NewString()
	var progressToken any = callID
	if params.Meta.ProgressToken != nil {
		progressToken = params.Meta.ProgressToken
	}
	if len(params.Arguments) == 0 || string(params.Arguments) == "null" {
		params.Arguments = json.RawMessage(`{}`)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	s.calls[callID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.calls, callID)
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	var writeMu sync.Mutex
	send := func(value any) {
		raw, _ := json.Marshal(value)
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	done := make(chan TeamResult, 1)
	go func() { done <- s.onCall(ctx, TeamCall{ID: callID, Name: params.Name, Arguments: params.Arguments}) }()
	ticker := time.NewTicker(mcpKeepalive)
	defer ticker.Stop()
	progress := 0
	for {
		select {
		case result := <-done:
			send(rpcReply(m.ID, map[string]any{"content": []map[string]string{{"type": "text", "text": result.Text}}, "isError": result.IsError}))
			return
		case <-ticker.C:
			progress++
			send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{
				"progressToken": progressToken, "progress": progress * int(mcpKeepalive/time.Millisecond), "message": "waiting for the tool result"}})
		case <-ctx.Done():
			select {
			case result := <-done:
				send(rpcReply(m.ID, map[string]any{"content": []map[string]string{{"type": "text", "text": result.Text}}, "isError": result.IsError}))
			default:
				send(rpcReply(m.ID, map[string]any{"content": []map[string]string{{"type": "text", "text": "the call was cancelled"}}, "isError": true}))
			}
			return
		}
	}
}

// FlattenSchema makes a schema every CLI accepts: several refuse unions, refs or
// const, so a union keeps its first non-null branch and the rest is dropped.
func FlattenSchema(node any) any {
	switch value := node.(type) {
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = FlattenSchema(item)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range value {
			switch key {
			case "$ref", "$defs", "definitions", "const":
				continue
			case "oneOf", "anyOf", "allOf":
				branches, _ := item.([]any)
				for _, branch := range branches {
					if b, ok := branch.(map[string]any); ok && b["type"] != "null" {
						if flat, ok := FlattenSchema(b).(map[string]any); ok {
							for k, v := range flat {
								out[k] = v
							}
						}
						break
					}
				}
				continue
			}
			out[key] = FlattenSchema(item)
		}
		return out
	}
	return node
}

var errServerClosed = errors.New("the team server closed")

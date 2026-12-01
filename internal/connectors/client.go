// Package connectors is the MCP client side of Godbot's connectors (plan step
// P6): a JSON-RPC session with one MCP server over stdio or Streamable HTTP, the
// connector catalog, the schema expansion local agent CLIs need, the projection
// of MCP results into model content, and OAuth sign-in. It adapts the behaviour of
// dsh-mcp-client and dsh-mcp-resources (DeepSeek Harness 0.2.2-rc.5, MIT) and
// Godbot 0.2.71's src/host/team-runtime/core/connectors and connector-tools.js,
// which originate in DS Bot (Apache-2.0). See THIRD_PARTY_NOTICES.
//
// Which connectors are mounted, their credentials and the per-Bot switches are
// the host's (internal/host/connectors.go); this package speaks the protocol.
package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProtocolVersion is the MCP revision the client asks for.
const ProtocolVersion = "2025-06-18"

// supportedVersions are the revisions a server may answer with.
var supportedVersions = map[string]bool{"2025-11-25": true, "2025-06-18": true, "2025-03-26": true, "2024-11-05": true, "2024-10-07": true}

// Message is an error whose text is shown as it is: the JS host's own words,
// which the settings page and the Bots read.
type Message string

func (m Message) Error() string { return string(m) }

// Errorf formats a Message.
func Errorf(format string, args ...any) error { return Message(fmt.Sprintf(format, args...)) }

// ErrClosed is the error a request gets when its connection closed under it.
var ErrClosed = errors.New("MCP error -32000: Connection closed")

// RPCError is a JSON-RPC error answer. Its text is the MCP SDK's
// ("MCP error <code>: <message>"), which reaches the model as the tool's error.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

// Transport carries JSON-RPC messages to one server. Start begins delivering what
// the server sends to receive; closed is called once when the connection ends
// by itself. Send writes one message; for Streamable HTTP it also delivers the
// messages the POST answers with before it returns.
type Transport interface {
	Start(ctx context.Context, receive func(json.RawMessage), closed func(error)) error
	Send(ctx context.Context, message json.RawMessage) error
	// Initialized is called once the session is set up (the HTTP transport opens
	// its standalone stream for server notifications then).
	Initialized(ctx context.Context, protocolVersion string)
	Close() error
}

// Client is one MCP session.
type Client struct {
	t      Transport
	nextID atomic.Int64

	mu           sync.Mutex
	pending      map[string]chan response
	closed       bool
	closeErr     error
	done         chan struct{}
	capabilities map[string]json.RawMessage
	instructions string
	version      string
	server       json.RawMessage

	// OnToolsChanged is called when the server says its tool list changed.
	OnToolsChanged func()
}

type response struct {
	result json.RawMessage
	err    error
}

type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Connect starts the transport and runs the initialize handshake.
func Connect(ctx context.Context, t Transport) (*Client, error) {
	c := &Client{t: t, pending: map[string]chan response{}, done: make(chan struct{})}
	if err := t.Start(ctx, c.receive, c.lost); err != nil {
		return nil, err
	}
	var init struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
		ServerInfo      json.RawMessage            `json:"serverInfo"`
		Instructions    string                     `json:"instructions"`
	}
	raw, err := c.Request(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "godbot", "version": "1.0.0"},
	})
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		c.Close()
		return nil, fmt.Errorf("the server answered initialize with %w", err)
	}
	if !supportedVersions[init.ProtocolVersion] {
		c.Close()
		return nil, Errorf("Server's protocol version is not supported: %s", init.ProtocolVersion)
	}
	c.mu.Lock()
	c.capabilities, c.instructions, c.version, c.server = init.Capabilities, init.Instructions, init.ProtocolVersion, init.ServerInfo
	c.mu.Unlock()
	if setter, ok := t.(interface{ SetProtocolVersion(string) }); ok {
		setter.SetProtocolVersion(init.ProtocolVersion)
	}
	if err := c.Notify(ctx, "notifications/initialized", nil); err != nil {
		c.Close()
		return nil, err
	}
	t.Initialized(context.WithoutCancel(ctx), init.ProtocolVersion)
	return c, nil
}

// Has reports a capability the server declared (tools, resources, prompts).
func (c *Client) Has(capability string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.capabilities[capability]
	return ok
}

// Instructions are the server's instructions from initialize.
func (c *Client) Instructions() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instructions
}

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is why the connection ended (nil while it lasts or after Close).
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeErr
}

// Close ends the session.
func (c *Client) Close() error {
	c.finish(nil)
	return c.t.Close()
}

func (c *Client) finish(err error) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	c.closed = true
	c.closeErr = err
	pending := c.pending
	c.pending = map[string]chan response{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- response{err: ErrClosed}
	}
	close(c.done)
	return true
}

// lost is the transport's report that the connection ended by itself.
func (c *Client) lost(err error) {
	if err == nil {
		err = ErrClosed
	}
	c.finish(err)
}

// Notify sends a notification.
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return c.t.Send(ctx, raw)
}

// Request sends a request and waits for its answer. When ctx ends first the
// server is told the request was cancelled.
func (c *Client) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	key := fmt.Sprint(id)
	message := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		message["params"] = params
	}
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	ch := make(chan response, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.pending[key] = ch
	c.mu.Unlock()
	drop := func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}
	sent := make(chan error, 1)
	go func() { sent <- c.t.Send(ctx, raw) }()
	for {
		select {
		case answer := <-ch:
			return answer.result, answer.err
		case err := <-sent:
			sent = nil
			if err != nil {
				drop()
				// An answer that arrived with the failure still wins.
				select {
				case answer := <-ch:
					return answer.result, answer.err
				default:
				}
				return nil, err
			}
		case <-ctx.Done():
			drop()
			reason := "Request cancelled"
			if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				reason = "Request timed out"
			}
			go func() {
				notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_ = c.Notify(notifyCtx, "notifications/cancelled", map[string]any{"requestId": id, "reason": reason})
			}()
			if reason == "Request timed out" {
				return nil, &RPCError{Code: -32001, Message: "Request timed out"}
			}
			return nil, context.Cause(ctx)
		}
	}
}

// receive takes one message (or batch) from the server.
func (c *Client) receive(raw json.RawMessage) {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var batch []json.RawMessage
		if json.Unmarshal(raw, &batch) == nil {
			for _, item := range batch {
				c.receive(item)
			}
		}
		return
	}
	var m wireMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	hasID := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method != "" && hasID:
		c.answerServer(m)
	case m.Method != "":
		if m.Method == "notifications/tools/list_changed" && c.OnToolsChanged != nil {
			go c.OnToolsChanged()
		}
	case hasID:
		key := strings.Trim(string(m.ID), `"`)
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if m.Error != nil {
			ch <- response{err: m.Error}
			return
		}
		result := m.Result
		if len(result) == 0 {
			result = json.RawMessage("{}")
		}
		ch <- response{result: result}
	}
}

// answerServer answers a request the server sent: ping, and nothing else (the
// client declares no capabilities).
func (c *Client) answerServer(m wireMessage) {
	reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	if m.Method == "ping" {
		reply["result"] = map[string]any{}
	} else {
		reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.t.Send(ctx, raw)
	}()
}

// Tool is one tool a server lists.
type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  struct {
		ReadOnlyHint *bool `json:"readOnlyHint"`
	} `json:"annotations"`
	Execution struct {
		TaskSupport string `json:"taskSupport"`
	} `json:"execution"`
}

// ReadOnly reports the readOnlyHint annotation.
func (t Tool) ReadOnly() bool {
	return t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
}

// ListTools reads every page of tools/list. A server that declared no tools
// capability has none.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if !c.Has("tools") {
		return nil, nil
	}
	var out []Tool
	cursor := ""
	seen := map[string]bool{}
	for {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.Request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("the server's tool list is not valid: %w", err)
		}
		out = append(out, page.Tools...)
		if page.NextCursor == "" || seen[page.NextCursor] {
			return out, nil
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
}

// CallResult is a tools/call answer.
type CallResult struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError"`
}

// CallTool calls a tool by the server's own name.
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (CallResult, error) {
	if len(arguments) == 0 || strings.TrimSpace(string(arguments)) == "null" || !strings.HasPrefix(strings.TrimSpace(string(arguments)), "{") {
		// The model may write a bare value; the server then names what is missing.
		arguments = json.RawMessage("{}")
	}
	raw, err := c.Request(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		return CallResult{}, err
	}
	var result CallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return CallResult{}, fmt.Errorf("Tool %q returned an invalid MCP result: %s", name, err)
	}
	if result.Content == nil {
		var probe map[string]json.RawMessage
		_ = json.Unmarshal(raw, &probe)
		if _, ok := probe["content"]; !ok {
			return CallResult{}, fmt.Errorf("Tool %q returned an invalid MCP result: content is required", name)
		}
	}
	return result, nil
}

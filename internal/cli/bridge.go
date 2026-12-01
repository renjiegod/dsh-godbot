// Ported from src/drivers/external/mcp-stdio.js, which adapts DS Bot's stdio
// bridge (Apache-2.0). See THIRD_PARTY_NOTICES.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/jsvalue"
)

// The stdio MCP bridge: `godbot mcp --bridge`, the command an ACP agent without
// Streamable HTTP MCP starts as its "godbot" server (MCP.StdioCommand). It reads
// JSON-RPC lines on stdin, posts each to the session's loopback TeamServer with
// its bearer token, and writes every message of the answer (an SSE stream with
// progress notifications, or JSON) as a line on stdout.

// Environment the host gives the bridge (serversFor), so the token never shows
// in a process listing.
const (
	BridgeURLEnv   = "GODBOT_MCP_URL"
	BridgeTokenEnv = "GODBOT_MCP_TOKEN"
)

// BridgeMain runs the bridge with the URL and token from the environment (or, as
// mcp-stdio.js took them, the first two arguments) and returns its exit code.
func BridgeMain(args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) int {
	url, token := getenv(BridgeURLEnv), getenv(BridgeTokenEnv)
	if url == "" && len(args) > 0 {
		url = args[0]
	}
	if token == "" && len(args) > 1 {
		token = args[1]
	}
	if url == "" || token == "" {
		return 1
	}
	b := &bridge{url: url, token: token, out: stdout, client: &http.Client{}}
	b.run(context.Background(), stdin)
	return 0
}

type bridge struct {
	url, token string
	client     *http.Client

	mu        sync.Mutex
	sessionID string
	outMu     sync.Mutex
	out       io.Writer
}

func (b *bridge) run(ctx context.Context, stdin io.Reader) {
	var inFlight sync.WaitGroup
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		inFlight.Add(1)
		go func() {
			defer inFlight.Done()
			b.forward(ctx, line)
		}()
	}
	inFlight.Wait()
}

func (b *bridge) send(message any) {
	line := append(jsvalue.Stringify(message), '\n')
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, _ = b.out.Write(line)
}

// sendError answers a request (one with an id) with a JSON-RPC error.
func (b *bridge) sendError(id any, hasID bool, code float64, message string) {
	if hasID {
		b.send(jsvalue.Obj("jsonrpc", "2.0", "id", id, "error", jsvalue.Obj("code", code, "message", message)))
	}
}

func (b *bridge) forward(ctx context.Context, raw string) {
	parsed, err := jsvalue.Parse([]byte(raw))
	if err != nil {
		b.send(jsvalue.Obj("jsonrpc", "2.0", "id", nil, "error", jsvalue.Obj("code", -32700.0, "message", "Parse error")))
		return
	}
	var id any
	hasID := false
	if obj, ok := parsed.(*jsvalue.Object); ok {
		id, hasID = obj.Get("id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, strings.NewReader(raw))
	if err != nil {
		b.sendError(id, hasID, -32603, err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	b.mu.Lock()
	if b.sessionID != "" {
		req.Header.Set("mcp-session-id", b.sessionID)
	}
	b.mu.Unlock()
	res, err := b.client.Do(req)
	if err != nil {
		b.sendError(id, hasID, -32603, "fetch failed")
		return
	}
	defer res.Body.Close()
	if next := res.Header.Get("mcp-session-id"); next != "" {
		b.mu.Lock()
		b.sessionID = next
		b.mu.Unlock()
	}
	if res.StatusCode == http.StatusAccepted || res.StatusCode == http.StatusNoContent {
		return
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		detail, _ := io.ReadAll(res.Body)
		message := strings.TrimSpace(string(detail))
		if message == "" {
			message = fmt.Sprintf("MCP HTTP %d", res.StatusCode)
		}
		b.sendError(id, hasID, -32603, message)
		return
	}
	if strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
		responded := false
		readSSE(res.Body, func(msg any) {
			if hasID {
				if got, ok := msg.(*jsvalue.Object); ok {
					if other, ok := got.Get("id"); ok && sameID(other, id) {
						responded = true
					}
				}
			}
			b.send(msg)
		})
		if hasID && !responded {
			b.sendError(id, hasID, -32603, "MCP stream ended without a response")
		}
		return
	}
	body, _ := io.ReadAll(res.Body)
	text := strings.TrimSpace(string(body))
	if text == "" {
		b.sendError(id, hasID, -32603, "Empty MCP HTTP response")
		return
	}
	data, err := jsvalue.Parse([]byte(text))
	if err != nil {
		b.sendError(id, hasID, -32603, "Invalid MCP JSON response")
		return
	}
	if list, ok := data.([]any); ok {
		for _, item := range list {
			b.send(item)
		}
		return
	}
	b.send(data)
}

// sameID is JavaScript's === between two JSON ids: equal strings, numbers,
// booleans or nulls; never two objects or arrays.
func sameID(a, b any) bool {
	switch a.(type) {
	case *jsvalue.Object, []any:
		return false
	}
	return a == b
}

var eventBoundary = regexp.MustCompile(`\r?\n\r?\n`)

// readSSE calls onJSON with each event's data as it arrives.
func readSSE(body io.Reader, onJSON func(any)) {
	reader := bufio.NewReader(body)
	var buffer bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		n, err := reader.Read(chunk)
		buffer.Write(chunk[:n])
		for {
			loc := eventBoundary.FindIndex(buffer.Bytes())
			if loc == nil {
				break
			}
			block := string(buffer.Bytes()[:loc[0]])
			rest := append([]byte(nil), buffer.Bytes()[loc[1]:]...)
			buffer.Reset()
			buffer.Write(rest)
			parseEvent(block, onJSON)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && buffer.Len() == 0 {
				return
			}
			break
		}
	}
	if strings.TrimSpace(buffer.String()) != "" {
		parseEvent(buffer.String(), onJSON)
	}
}

var lineBreak = regexp.MustCompile(`\r?\n`)

func parseEvent(block string, onJSON func(any)) {
	var data []string
	for _, line := range lineBreak.Split(block, -1) {
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(rest, " "))
		}
	}
	payload := strings.TrimSpace(strings.Join(data, "\n"))
	if payload == "" || payload == "[DONE]" {
		return
	}
	if value, err := jsvalue.Parse([]byte(payload)); err == nil {
		onJSON(value)
	}
}

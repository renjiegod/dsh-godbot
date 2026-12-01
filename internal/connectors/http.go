package connectors

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Upstream is where a remote connector's requests go and what they carry: the
// server address and the credential headers, read fresh for every request so a
// refreshed token applies at once (the JS host's gateway did the same).
type Upstream struct {
	URL     string
	Headers map[string]string
}

// HTTP is the Streamable HTTP transport: every message is a POST; an answer is
// one JSON body or an event stream. The credential stays in this process: no
// local gateway is needed as in the JS host, but the gateway's rules hold:
// HTTPS (or loopback HTTP) only, no redirect is followed with the credential,
// a 401 asks for one token refresh and one retry, and a 401 that survives it
// answers the request with a reason the Bot can act on.
type HTTP struct {
	// Upstream gives the address and headers of each request; ok false means the
	// connector is no longer connected.
	Upstream func() (Upstream, bool)
	// Refresh is asked once after a 401; true retries the request.
	Refresh func(ctx context.Context) bool
	// SignInAgain is the error a request still refused with 401 answers with.
	SignInAgain string
	// Client sends the requests (NewHTTPClient).
	Client *http.Client
	// Warn reports an upstream failure (never with a credential).
	Warn func(format string, args ...any)

	mu       sync.Mutex
	session  string
	version  string
	receive  func(json.RawMessage)
	closed   func(error)
	stream   context.CancelFunc
	shutdown bool
}

// NewHTTPClient is the client remote connectors use: no redirect is followed,
// no overall timeout (an MCP stream may stay quiet for long), HTTP/1.1 as the JS
// host's client spoke, and the environment's proxy.
func NewHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// LoopbackHTTP reports an http:// address on this computer, which a custom
// connector may use; every other address must be https.
func LoopbackHTTP(address string) bool {
	lower := strings.ToLower(address)
	for _, prefix := range []string{"http://127.", "http://localhost", "http://::1", "http://[::1]"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// Secure reports an address a connector may send its credential to.
func Secure(address string) bool {
	return strings.HasPrefix(strings.ToLower(address), "https://") || LoopbackHTTP(address)
}

func (h *HTTP) Start(_ context.Context, receive func(json.RawMessage), closed func(error)) error {
	h.mu.Lock()
	h.receive, h.closed = receive, closed
	h.mu.Unlock()
	if h.Client == nil {
		h.Client = NewHTTPClient()
	}
	return nil
}

// SetProtocolVersion is the negotiated revision, sent on every later request.
func (h *HTTP) SetProtocolVersion(version string) {
	h.mu.Lock()
	h.version = version
	h.mu.Unlock()
}

func (h *HTTP) warn(format string, args ...any) {
	if h.Warn != nil {
		h.Warn(format, args...)
	}
}

// request builds one request to the upstream: the credential headers, then the
// protocol's, and an address carrying a user and password as Basic auth.
func (h *HTTP) request(ctx context.Context, method string, body []byte, accept string) (*http.Request, error) {
	up, ok := h.Upstream()
	if !ok {
		return nil, errors.New("connector not connected")
	}
	if !Secure(up.URL) {
		return nil, errors.New("connector address must be https")
	}
	target, err := url.Parse(up.URL)
	if err != nil {
		return nil, errors.New("the connector address is not valid")
	}
	var user *url.Userinfo
	if target.User != nil {
		user = target.User
		target.User = nil
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, errors.New("the connector address is not valid")
	}
	for name, value := range up.Headers {
		req.Header.Set(name, value)
	}
	if user != nil && req.Header.Get("Authorization") == "" {
		password, _ := user.Password()
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	h.mu.Lock()
	if h.session != "" {
		req.Header.Set("Mcp-Session-Id", h.session)
	}
	if h.version != "" {
		req.Header.Set("Mcp-Protocol-Version", h.version)
	}
	h.mu.Unlock()
	return req, nil
}

// do sends a request, with one refresh and retry after a 401.
func (h *HTTP) do(ctx context.Context, method string, body []byte, accept string) (*http.Response, error) {
	req, err := h.request(ctx, method, body, accept)
	if err != nil {
		return nil, err
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && h.Refresh != nil {
		if h.Refresh(ctx) {
			drain(resp)
			if req, err = h.request(ctx, method, body, accept); err != nil {
				return nil, err
			}
			if resp, err = h.Client.Do(req); err != nil {
				return nil, err
			}
		}
	}
	return resp, nil
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// Send posts one message and delivers what the answer carries.
func (h *HTTP) Send(ctx context.Context, message json.RawMessage) error {
	var probe struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	_ = json.Unmarshal(message, &probe)
	isRequest := probe.Method != "" && len(probe.ID) > 0 && string(probe.ID) != "null"
	resp, err := h.do(ctx, http.MethodPost, message, "application/json, text/event-stream")
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" && probe.Method == "initialize" {
		h.mu.Lock()
		h.session = id
		h.mu.Unlock()
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized && isRequest && h.SignInAgain != "":
		h.deliver(mustMarshal(map[string]any{"jsonrpc": "2.0", "id": probe.ID,
			"error": map[string]any{"code": -32001, "message": h.SignInAgain}}))
		return nil
	case resp.StatusCode == http.StatusAccepted:
		return nil
	case resp.StatusCode == http.StatusNotFound && h.hasSession():
		// The server ended this session: the connection is lost and a new one
		// starts with a new initialize.
		h.lose(errors.New("the server ended the MCP session"))
		return ErrClosed
	case resp.StatusCode >= 400:
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		h.warn("upstream POST HTTP %d", resp.StatusCode)
		return fmt.Errorf("Error POSTing to endpoint (HTTP %d): %s", resp.StatusCode, clipText(strings.TrimSpace(string(text)), 300))
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	switch {
	case strings.Contains(contentType, "text/event-stream"):
		return h.readEvents(resp.Body)
	case strings.Contains(contentType, "application/json"):
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		if err != nil {
			return fmt.Errorf("fetch failed: %w", err)
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			h.deliver(raw)
		}
		return nil
	}
	if isRequest {
		return Errorf("Unexpected content type: %s", resp.Header.Get("Content-Type"))
	}
	return nil
}

func (h *HTTP) hasSession() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session != ""
}

func (h *HTTP) deliver(raw json.RawMessage) {
	h.mu.Lock()
	receive := h.receive
	h.mu.Unlock()
	if receive != nil {
		receive(raw)
	}
}

func (h *HTTP) lose(err error) {
	h.mu.Lock()
	closed := h.closed
	h.closed = nil
	shutdown := h.shutdown
	h.mu.Unlock()
	if closed != nil && !shutdown {
		closed(err)
	}
}

// readEvents delivers each event of an SSE body.
func (h *HTTP) readEvents(body io.Reader) error {
	reader := bufio.NewReaderSize(body, 64<<10)
	var data []string
	event := ""
	flush := func() {
		if len(data) > 0 && (event == "" || event == "message") {
			h.deliver(json.RawMessage(strings.Join(data, "\n")))
		}
		data, event = nil, ""
	}
	for {
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
		if err != nil {
			flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("fetch failed: %w", err)
		}
	}
}

// Initialized opens the standalone stream the server may send notifications on
// (tools/list_changed). A server without one answers 405.
func (h *HTTP) Initialized(ctx context.Context, _ string) {
	streamCtx, cancel := context.WithCancel(ctx)
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		cancel()
		return
	}
	h.stream = cancel
	h.mu.Unlock()
	go func() {
		for attempt := 0; attempt < 3 && streamCtx.Err() == nil; attempt++ {
			if attempt > 0 {
				select {
				case <-streamCtx.Done():
					return
				case <-time.After(time.Duration(attempt) * time.Second):
				}
			}
			resp, err := h.do(streamCtx, http.MethodGet, nil, "text/event-stream")
			if err != nil {
				continue
			}
			if resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
				drain(resp)
				return
			}
			_ = h.readEvents(resp.Body)
			resp.Body.Close()
		}
	}()
}

// Close ends the session: the standalone stream stops and the server is told
// with a DELETE (a server that keeps no sessions answers 405).
func (h *HTTP) Close() error {
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		return nil
	}
	h.shutdown = true
	stop := h.stream
	session := h.session
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
	if session != "" && h.Upstream != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if req, err := h.request(ctx, http.MethodDelete, nil, "application/json, text/event-stream"); err == nil {
			if resp, err := h.Client.Do(req); err == nil {
				drain(resp)
			}
		}
	}
	return nil
}

func mustMarshal(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

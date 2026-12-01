package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SessionHeader carries Request.SessionID. The fixture model in test/e2e/model.mjs
// reads it, falling back to dsh's x-deepseek-harness-session-id
// (docs/go-rewrite/g2-e2e-map.md).
const SessionHeader = "x-godbot-session-id"

// LegacySessionHeader is the header dsh's DeepSeek adapter sent. Godbot never sends
// it; the fixture model still accepts it so the frozen JS host keeps working.
const LegacySessionHeader = "x-deepseek-harness-session-id"

// AuthScheme says how a route presents its API key.
type AuthScheme string

const (
	AuthXAPIKey AuthScheme = "x-api-key" // Anthropic's own header (default for Messages and DeepSeek)
	AuthBearer  AuthScheme = "bearer"    // Authorization: Bearer <key> (default for the OpenAI protocols)
)

// Config configures one provider route. Gateway-specific compatibility fixes are
// configuration (Headers, Compat, Models), not code paths per gateway.
type Config struct {
	// Provider is the route name (dsh's provider id, e.g. deepseek-official,
	// openai). The OpenAI clients detect well-known gateways from it and from
	// BaseURL, as pi-ai does; Request.Provider is used when it is empty.
	Provider string
	// BaseURL is the provider root. The Messages and DeepSeek protocols append `/v1`
	// unless the path already ends in it, as dsh does (messages-api.ts); the OpenAI
	// protocols use it as given (pi-ai passes it to the OpenAI SDK unchanged).
	BaseURL    string
	APIKey     string
	AuthScheme AuthScheme
	// Headers are sent with every request, after the protocol's own headers.
	Headers map[string]string
	// HTTPClient defaults to a client without a timeout. Redirects are always
	// refused so credentials never leave the configured origin.
	HTTPClient *http.Client
	UserAgent  string
	// DefaultMaxTokens is used when a request leaves MaxTokens at zero and the
	// model's spec names none. The Messages wires require a value; the OpenAI wires
	// omit the field when this is zero too.
	DefaultMaxTokens int
	// OmitSessionHeader stops the client from sending SessionHeader.
	OmitSessionHeader bool
	// IdleTimeout fails a stream with TIMEOUT when the provider sends nothing for
	// this long while a read is outstanding (dsh's streamIdleTimeoutMs). Zero means
	// DefaultIdleTimeout; a negative value disables the watchdog.
	IdleTimeout time.Duration
	// Models is the route's catalog. A request's model need not be listed; a listed
	// model contributes its wire capabilities (reasoning levels, input modalities,
	// output cap, conversation-update support, per-model compat).
	Models []ModelSpec
	// Compat corrects the OpenAI clients' detected wire compatibility for the
	// whole route; ModelSpec.Compat refines it per model.
	Compat *Compat

	// DeepSeek: request defaults (dsh llm-deepseek `thinking` and
	// `reasoningEffort`). Thinking "disabled" allows only the "off" effort.
	Thinking        string
	ReasoningEffort string
	// DeepSeek: UserID is sent as x-deepseek-harness-user-id when set. dsh sent its
	// anonymous harness id; Godbot has none and sends nothing by default.
	UserID string
	// DeepSeek: Files reuses uploaded images across requests through the Files API.
	// Nil sends images inline as base64.
	Files *FileStore
}

// DefaultMaxTokens applies when neither the request nor the route names a limit.
const DefaultMaxTokens = 8192

// DefaultIdleTimeout is dsh's DEFAULT_STREAM_IDLE_TIMEOUT_MS.
const DefaultIdleTimeout = 300 * time.Second

// New returns the client for a protocol.
func New(protocol Protocol, config Config) (Client, error) {
	if config.BaseURL == "" {
		return nil, errors.New("llm: a provider route needs a base URL")
	}
	switch protocol {
	case AnthropicMessages:
		return newMessagesClient(protocol, "anthropic-messages", config)
	case DeepSeek:
		return newDeepSeekClient(config)
	case OpenAIChat:
		return newChatClient(config)
	case OpenAIResponses:
		return newResponsesClient(config)
	default:
		return nil, fmt.Errorf("llm: unknown protocol %q", protocol)
	}
}

// noRedirects refuses every redirect: a provider that moves would otherwise receive
// the route's credentials at another origin.
func noRedirects(base *http.Client) *http.Client {
	client := &http.Client{}
	if base != nil {
		copied := *base
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("provider redirects are refused")
	}
	return client
}

// validBaseURL checks a configured root: HTTP(S), a host, no credentials.
func validBaseURL(baseURL string) (string, error) {
	base := strings.TrimRight(baseURL, "/")
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("llm: invalid provider base URL %q", baseURL)
	}
	return base, nil
}

// messagesRoot is dsh's messagesApiRoot: trailing slashes dropped, `/v1` appended
// unless the path ends in it.
func messagesRoot(baseURL string) (string, error) {
	base, err := validBaseURL(baseURL)
	if err != nil {
		return "", err
	}
	parsed, _ := url.Parse(base)
	if strings.HasSuffix(parsed.Path, "/v1") {
		return base, nil
	}
	return base + "/v1", nil
}

func (c Config) userAgent() string {
	if c.UserAgent != "" {
		return c.UserAgent
	}
	return "godbot"
}

func (c Config) provider(req Request) string {
	if c.Provider != "" {
		return c.Provider
	}
	return req.Provider
}

func (c Config) idleTimeout() time.Duration {
	switch {
	case c.IdleTimeout < 0:
		return 0
	case c.IdleTimeout == 0:
		return DefaultIdleTimeout
	default:
		return c.IdleTimeout
	}
}

// authorize sets the route's credential header.
func (c Config) authorize(header http.Header, fallback AuthScheme) {
	if c.APIKey == "" {
		return
	}
	scheme := c.AuthScheme
	if scheme == "" {
		scheme = fallback
	}
	if scheme == AuthBearer {
		header.Set("authorization", "Bearer "+c.APIKey)
	} else {
		header.Set("x-api-key", c.APIKey)
	}
}

// --- request lifecycle shared by every protocol ---

// errIdle is the cancellation cause of a stream the idle watchdog stopped.
var errIdle = errors.New("the provider stream was idle for too long")

// call is one HTTP request's lifecycle: a context the caller's cancellation and
// the idle watchdog both end, and a body whose reads feed the watchdog.
type call struct {
	ctx    context.Context
	parent context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	mu     sync.Mutex
	timer  *time.Timer
}

func newCall(parent context.Context, idle time.Duration) *call {
	ctx, cancel := context.WithCancelCause(parent)
	c := &call{ctx: ctx, parent: parent, cancel: cancel, idle: idle}
	if idle > 0 {
		c.timer = time.AfterFunc(idle, func() { cancel(errIdle) })
	}
	return c
}

// pulse records provider activity.
func (c *call) pulse() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Reset(c.idle)
	}
}

func (c *call) stop() {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.mu.Unlock()
	c.cancel(context.Canceled)
}

// failure classifies an error seen while this call was in flight.
func (c *call) failure(err error) *Failure {
	if errors.Is(context.Cause(c.ctx), errIdle) {
		return &Failure{Message: fmt.Sprintf("The provider stream was idle for %s.", c.idle), Code: CodeTimeout}
	}
	return transportFailure(c.parent, err)
}

// pulseBody resets the watchdog on every read that returns data.
type pulseBody struct {
	io.ReadCloser
	call *call
}

func (b pulseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.call.pulse()
	}
	return n, err
}

// transportFailure classifies a failure to reach the provider or read its stream.
func transportFailure(ctx context.Context, err error) *Failure {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return &Failure{Message: "The model request was aborted.", Code: CodeAborted}
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &Failure{Message: "The model request timed out.", Code: CodeTimeout}
	}
	var failure *Failure
	if errors.As(err, &failure) {
		return failure
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Failure{Message: err.Error(), Code: CodeTimeout}
	}
	return &Failure{Message: err.Error(), Code: CodeTransport}
}

// readError reads a non-2xx body (bounded) for classification.
func readError(resp *http.Response) []byte {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return raw
}

// nowFunc is the clock Retry-After dates are read against.
var nowFunc = time.Now

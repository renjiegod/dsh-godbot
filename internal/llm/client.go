package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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
	AuthXAPIKey AuthScheme = "x-api-key" // Anthropic's own header (default for Messages)
	AuthBearer  AuthScheme = "bearer"    // Authorization: Bearer <key>
)

// Config configures one provider route. Gateway-specific compatibility fixes are
// configuration (Headers and future fields), not code paths per gateway.
type Config struct {
	// BaseURL is the provider root. For the Messages protocol `/v1` is appended
	// unless the path already ends in it, as dsh does (messages-api.ts).
	BaseURL    string
	APIKey     string
	AuthScheme AuthScheme
	// Headers are sent with every request, after the protocol's own headers.
	Headers map[string]string
	// HTTPClient defaults to a client without a timeout. Redirects are always
	// refused so credentials never leave the configured origin.
	HTTPClient *http.Client
	UserAgent  string
	// DefaultMaxTokens is used when a request leaves MaxTokens at zero; the Messages
	// protocol requires a value.
	DefaultMaxTokens int
	// OmitSessionHeader stops the client from sending SessionHeader.
	OmitSessionHeader bool
}

// DefaultMaxTokens applies when neither the request nor the route names a limit.
const DefaultMaxTokens = 8192

// New returns the client for a protocol. Protocols P2 has not landed yet return a
// client whose Stream fails with ErrNotImplemented, so wiring can be written and
// tested before every protocol exists.
func New(protocol Protocol, config Config) (Client, error) {
	if config.BaseURL == "" {
		return nil, errors.New("llm: a provider route needs a base URL")
	}
	switch protocol {
	case AnthropicMessages:
		return newMessagesClient(protocol, "anthropic-messages", config)
	case OpenAIChat:
		return pendingClient{protocol, "the OpenAI Chat Completions streaming client"}, nil
	case OpenAIResponses:
		return pendingClient{protocol, "the OpenAI Responses streaming client"}, nil
	case DeepSeek:
		// DeepSeek speaks the Messages wire with its own extensions (files API,
		// tool-change blocks, request extensions, `deepseek-messages` replay state).
		return pendingClient{protocol, "the DeepSeek streaming client (Messages wire plus DeepSeek extensions)"}, nil
	default:
		return nil, fmt.Errorf("llm: unknown protocol %q", protocol)
	}
}

type pendingClient struct {
	protocol Protocol
	what     string
}

func (c pendingClient) Protocol() Protocol { return c.protocol }

func (c pendingClient) Stream(context.Context, Request) (Stream, error) {
	return nil, pendingError{what: c.what, step: "P2 step 4, model gateway"}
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

// messagesRoot is dsh's messagesApiRoot: trailing slashes dropped, `/v1` appended
// unless the path ends in it.
func messagesRoot(baseURL string) (string, error) {
	base := strings.TrimRight(baseURL, "/")
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("llm: invalid provider base URL %q", baseURL)
	}
	if strings.HasSuffix(parsed.Path, "/v1") {
		return base, nil
	}
	return base + "/v1", nil
}

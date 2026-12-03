// Package telegram adapts the Telegram Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	pollSeconds   = 50
	pollTimeout   = 65 * time.Second
	callTimeout   = 30 * time.Second
	maxReplyBytes = 2 << 20
	maxReadTries  = 4
	maxRetryWait  = 30 * time.Second
	maxTextUnits  = 4096
)

var (
	ErrInvalid   = errors.New("invalid Telegram request or loopback configuration")
	tokenPattern = regexp.MustCompile("^[0-9]+:[A-Za-z0-9_-]+$")
)

// Config requires an explicit numeric loopback HTTP endpoint and fixture token.
type Config struct {
	Endpoint string
	Token    string
	HTTP     *http.Client
}

type Client struct {
	base  *url.URL
	token string
	http  *http.Client
	wait  func(context.Context, time.Duration) error
}

func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.ForceQuery || !validToken(cfg.Token) {
		return nil, ErrInvalid
	}
	address, err := netip.ParseAddr(u.Hostname())
	port, portErr := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || address.Zone() != "" || !address.IsLoopback() || portErr != nil || port == 0 {
		return nil, ErrInvalid
	}
	var httpClient http.Client
	if cfg.HTTP != nil {
		httpClient = *cfg.HTTP
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{base: u, token: cfg.Token, http: &httpClient, wait: waitContext}, nil
}

func validToken(token string) bool { return len(token) <= 256 && tokenPattern.MatchString(token) }

// APIError deliberately omits upstream text and network URLs, which may
// contain a token or private content. Unknown means an effect could have landed.
type APIError struct {
	Method     string
	Status     int
	RetryAfter int64 // seconds, as returned by Telegram
	Unknown    bool
	Rejected   bool // structured Telegram confirmation the effect was refused
	cause      error
}

func (e *APIError) Error() string {
	if e.Unknown {
		return "Telegram " + e.Method + " outcome is unconfirmed"
	}
	if e.Status == http.StatusConflict && e.Method == "getUpdates" {
		return "Telegram already has an active poll or webhook"
	}
	if e.Status == 0 {
		return "Telegram " + e.Method + " did not return a valid response"
	}
	return fmt.Sprintf("Telegram %s failed (status %d)", e.Method, e.Status)
}

func (e *APIError) Unwrap() error { return e.cause }

var errTransportFailure = errors.New("telegram transport failed")

func waitContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) read(ctx context.Context, method string, input any, timeout time.Duration, out any) error {
	for attempt := range maxReadTries {
		err := c.call(ctx, method, input, timeout, false, out)
		if err == nil || attempt+1 == maxReadTries {
			return err
		}
		var fault *APIError
		if ctx.Err() != nil || !errors.As(err, &fault) ||
			(fault.Status != http.StatusTooManyRequests && fault.Status < 500 &&
				!errors.Is(fault, errTransportFailure) && !errors.Is(fault, context.DeadlineExceeded)) {
			return err
		}
		wait := 250 * time.Millisecond << attempt
		if fault.RetryAfter > int64(maxRetryWait/time.Second) {
			return err
		}
		if fault.RetryAfter > 0 {
			wait = time.Duration(fault.RetryAfter) * time.Second
		}
		if err := c.wait(ctx, wait); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) call(ctx context.Context, method string, input any, timeout time.Duration, effect bool, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return ErrInvalid
	}
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := c.base.JoinPath("bot"+c.token, method)
	req, err := http.NewRequestWithContext(attempt, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return ErrInvalid
	}
	req.Header.Set("Content-Type", "application/json")
	reply, err := c.http.Do(req)
	if err != nil {
		cause := attempt.Err()
		if !effect && ctx.Err() != nil {
			return ctx.Err()
		}
		if cause == nil {
			cause = errTransportFailure
		}
		return &APIError{Method: method, Unknown: effect, cause: cause}
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(io.LimitReader(reply.Body, maxReplyBytes+1))
	if err != nil {
		if !effect && ctx.Err() != nil {
			return ctx.Err()
		}
		cause := attempt.Err()
		if cause == nil {
			cause = errTransportFailure
		}
		return &APIError{Method: method, Status: reply.StatusCode, Unknown: effect, cause: cause}
	}
	if len(body) > maxReplyBytes {
		return &APIError{Method: method, Status: reply.StatusCode, Unknown: effect}
	}
	var wire struct {
		OK         bool
		Code       int `json:"error_code"`
		Result     json.RawMessage
		Parameters struct {
			RetryAfter int64 `json:"retry_after"`
		}
	}
	parsed := json.Unmarshal(body, &wire) == nil
	if reply.StatusCode < 200 || reply.StatusCode >= 300 || !parsed || !wire.OK {
		status := reply.StatusCode
		if parsed && wire.Code >= 400 && wire.Code <= 599 {
			status = wire.Code
		}
		rejected := parsed && !wire.OK && wire.Code == reply.StatusCode && status >= 400 && status < 500
		return &APIError{Method: method, Status: status, RetryAfter: max(0, wire.Parameters.RetryAfter),
			Unknown: effect && !rejected, Rejected: rejected}
	}
	if len(wire.Result) == 0 || bytes.Equal(wire.Result, []byte("null")) || json.Unmarshal(wire.Result, out) != nil {
		return &APIError{Method: method, Unknown: effect}
	}
	return nil
}

type Account struct {
	ID   string
	Name string
}

// Check obtains the frozen decimal bot ID and @username.
func (c *Client) Check(ctx context.Context) (Account, error) {
	var response struct {
		ID       int64
		Username string
	}
	if err := c.read(ctx, "getMe", struct{}{}, callTimeout, &response); err != nil {
		return Account{}, err
	}
	if response.ID <= 0 || response.Username == "" {
		return Account{}, &APIError{Method: "getMe"}
	}
	return Account{ID: strconv.FormatInt(response.ID, 10), Name: "@" + response.Username}, nil
}

type Button struct {
	Label string
	Data  string
}

// SendText performs one plain-text send. It does not retry an effect whose
// confirmation was lost. A caller may inspect the returned APIError first.
func (c *Client) SendText(ctx context.Context, chatID, text string, buttons []Button) (int64, error) {
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil || id == 0 || strconv.FormatInt(id, 10) != chatID ||
		text == "" || len(text) > 4*maxTextUnits || !utf8.ValidString(text) ||
		len(utf16.Encode([]rune(text))) > maxTextUnits || len(buttons) > 100 {
		return 0, ErrInvalid
	}
	input := map[string]any{"chat_id": chatID, "text": text}
	if len(buttons) > 0 {
		rows := make([][]map[string]string, 0, len(buttons))
		for _, button := range buttons {
			if strings.TrimSpace(button.Label) == "" || !utf8.ValidString(button.Label) ||
				len(button.Data) == 0 || len(button.Data) > 64 || !utf8.ValidString(button.Data) {
				return 0, ErrInvalid
			}
			rows = append(rows, []map[string]string{{"text": button.Label, "callback_data": button.Data}})
		}
		input["reply_markup"] = map[string]any{"inline_keyboard": rows}
	}
	var result struct {
		MessageID int64 `json:"message_id"`
	}
	if err := c.call(ctx, "sendMessage", input, callTimeout, true, &result); err != nil {
		return 0, err
	}
	if result.MessageID <= 0 {
		return 0, &APIError{Method: "sendMessage", Unknown: true}
	}
	return result.MessageID, nil
}

// AckCallback acknowledges one received callback. It is independent of Poll's
// cursor so the importer can choose when to perform the side effect.
func (c *Client) AckCallback(ctx context.Context, callbackID string) error {
	if callbackID == "" || len(callbackID) > 256 {
		return ErrInvalid
	}
	var accepted bool
	if err := c.call(ctx, "answerCallbackQuery", map[string]string{"callback_query_id": callbackID}, callTimeout, true, &accepted); err != nil {
		return err
	}
	if !accepted {
		return &APIError{Method: "answerCallbackQuery"}
	}
	return nil
}

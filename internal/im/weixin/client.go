// Package weixin implements the iLink QR and direct-text polling protocol.
package weixin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const Origin = "https://ilinkai.weixin.qq.com/"
const PollTimeout = 50 * time.Second

// QR version 40 at error correction M holds up to 2331 bytes in byte mode.
const maxQRBytes = 2331

var (
	//lint:ignore ST1005 displayed directly in the WeChat connection status
	ErrResponse = errors.New("WeChat returned an invalid response.")
	//lint:ignore ST1005 displayed directly in the WeChat connection status
	ErrNetwork = errors.New("WeChat could not be reached.")
	//lint:ignore ST1005 displayed directly in the WeChat connection status
	ErrExpired = errors.New("WeChat session expired; scan the QR code again.")
	//lint:ignore ST1005 displayed directly in the WeChat connection status
	ErrToken = errors.New("WeChat refused the Bot token.")
	//lint:ignore ST1005 displayed directly in the WeChat connection status
	ErrLimited = errors.New("WeChat rate limited the request.")
	identity   = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,256}$`)
)

func ValidID(value string) bool { return identity.MatchString(value) }

func validToken(value string) bool {
	return len(value) > 0 && len(value) <= 4096 && strings.IndexFunc(value, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

func AllowedOrigin(raw string) bool {
	return raw == Origin || raw == strings.TrimSuffix(Origin, "/")
}

type Client struct {
	http  *http.Client
	token string
}

func New(transport http.RoundTripper) *Client {
	return &Client{http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

func (c *Client) Session(origin, token string) (*Client, error) {
	if !AllowedOrigin(origin) || !validToken(token) {
		return nil, ErrResponse
	}
	return &Client{http: c.http, token: token}, nil
}

type QR struct {
	Code string
	Text string
}

func (c *Client) StartQR(ctx context.Context) (QR, error) {
	var out struct {
		Code string `json:"qrcode"`
		Text string `json:"qrcode_img_content"`
	}
	err := c.call(ctx, 8*time.Second, "get_bot_qrcode?bot_type=3", map[string]any{"local_token_list": []any{}}, false, &out)
	if err != nil {
		return QR{}, err
	}
	if out.Code == "" || len(out.Code) > 4096 {
		return QR{}, ErrResponse
	}
	if out.Text == "" {
		out.Text = out.Code
	}
	if len(out.Text) > maxQRBytes {
		return QR{}, ErrResponse
	}
	return QR{Code: out.Code, Text: out.Text}, nil
}

type Confirmation struct {
	Status  string
	BotID   string
	OwnerID string
	Origin  string
	Token   string
}

func (c *Client) WaitQR(ctx context.Context, opaque string) (Confirmation, error) {
	var out struct {
		Status string `json:"status"`
		Bot    string `json:"ilink_bot_id"`
		User   string `json:"ilink_user_id"`
		Base   string `json:"baseurl"`
		Token  string `json:"bot_token"`
	}
	path := "get_qrcode_status?qrcode=" + url.QueryEscape(opaque)
	if err := c.call(ctx, 35*time.Second, path, nil, false, &out); err != nil {
		return Confirmation{}, err
	}
	switch out.Status {
	case "wait", "waiting":
		return Confirmation{Status: "waiting"}, nil
	case "scaned", "scaned_but_redirect", "binded_redirect":
		return Confirmation{Status: "scanned"}, nil
	case "invalid", "expired":
		return Confirmation{Status: "expired"}, nil
	case "confirmed":
		if out.Base == "" {
			out.Base = Origin
		}
		if !ValidID(out.Bot) || !ValidID(out.User) || !AllowedOrigin(out.Base) || !validToken(out.Token) ||
			strings.Contains(out.Bot, out.Token) || strings.Contains(out.User, out.Token) {
			return Confirmation{}, ErrResponse
		}
		return Confirmation{Status: "confirmed", BotID: out.Bot, OwnerID: out.User, Origin: out.Base, Token: out.Token}, nil
	default:
		return Confirmation{}, ErrResponse
	}
}

func (c *Client) NotifyStart(ctx context.Context) error {
	var out struct {
		Return int `json:"ret"`
		Error  int `json:"errcode"`
	}
	if err := c.call(ctx, 10*time.Second, "msg/notifystart", map[string]any{}, true, &out); err != nil {
		return err
	}
	return result(out.Return, out.Error)
}

type Message struct {
	ID, Sender, Recipient, Text, ContextToken string
}

type Batch struct {
	Cursor   *string
	Messages []Message
}

func (c *Client) Poll(ctx context.Context, cursor string) (Batch, error) {
	var out struct {
		Return   *int    `json:"ret"`
		Error    int     `json:"errcode"`
		Cursor   *string `json:"get_updates_buf"`
		Sync     *string `json:"sync_buf"`
		Messages []struct {
			Sender   string          `json:"from_user_id"`
			To       string          `json:"to_user_id"`
			ClientID string          `json:"client_id"`
			Context  string          `json:"context_token"`
			ID       json.RawMessage `json:"message_id"`
			Items    []struct {
				Type int `json:"type"`
				Text struct {
					Text string `json:"text"`
				} `json:"text_item"`
			} `json:"item_list"`
		} `json:"msgs"`
	}
	if err := c.call(ctx, PollTimeout, "getupdates", map[string]any{"get_updates_buf": cursor}, true, &out); err != nil {
		return Batch{}, err
	}
	code := 0
	if out.Return != nil {
		code = *out.Return
	}
	if err := result(code, out.Error); err != nil {
		return Batch{}, err
	}
	if out.Return == nil && out.Messages == nil && out.Cursor == nil && out.Sync == nil ||
		out.Cursor != nil && len(*out.Cursor) > 128*1024 {
		return Batch{}, ErrResponse
	}
	batch := Batch{Cursor: out.Cursor}
	for _, incoming := range out.Messages {
		if out.Cursor != nil && incoming.Context != "" && strings.Contains(*out.Cursor, incoming.Context) {
			return Batch{}, ErrResponse
		}
		id := incoming.ClientID
		if id == "" {
			if err := json.Unmarshal(incoming.ID, &id); err != nil {
				var number json.Number
				if json.Unmarshal(incoming.ID, &number) == nil {
					id = number.String()
				}
			}
		}
		if id == "" || len(id) > 256 || strings.IndexFunc(id, func(r rune) bool { return r < 33 || r == 127 }) >= 0 || !ValidID(incoming.Sender) {
			continue
		}
		var parts []string
		for _, item := range incoming.Items {
			if item.Type == 1 {
				parts = append(parts, item.Text.Text)
			}
		}
		body := strings.TrimSpace(strings.Join(parts, "\n"))
		if body != "" && len(body) <= 64*1024 {
			contextToken := incoming.Context
			if contextToken != "" && !validToken(contextToken) {
				continue
			}
			batch.Messages = append(batch.Messages, Message{
				ID: id, Sender: incoming.Sender, Recipient: incoming.To, Text: body, ContextToken: contextToken,
			})
		}
	}
	return batch, nil
}

func result(ret, providerErr int) error {
	for _, n := range []int{ret, providerErr} {
		switch n {
		case -14:
			return ErrExpired
		case 401, 403:
			return ErrToken
		case 429:
			return ErrLimited
		}
	}
	if ret != 0 || providerErr != 0 {
		return ErrResponse
	}
	return nil
}

func (c *Client) call(ctx context.Context, timeout time.Duration, path string, body map[string]any, authenticated bool, output any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	method := http.MethodGet
	var data io.Reader
	if body != nil {
		method = http.MethodPost
		if authenticated {
			if !validToken(c.token) {
				return ErrToken
			}
			body["base_info"] = map[string]string{"channel_version": "godbot"}
		}
		b, err := json.Marshal(body)
		if err != nil {
			return ErrResponse
		}
		data = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, Origin+"ilink/bot/"+path, data)
	if err != nil {
		return ErrResponse
	}
	req.Header.Set("iLink-App-Id", "bot")
	req.Header.Set("iLink-App-ClientVersion", strconv.Itoa(2<<16|4<<8|6))
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authenticated {
		var entropy [4]byte
		if _, err := rand.Read(entropy[:]); err != nil {
			return ErrResponse
		}
		n := strconv.FormatUint(uint64(binary.BigEndian.Uint32(entropy[:])), 10)
		req.Header.Set("X-WECHAT-UIN", base64.StdEncoding.EncodeToString([]byte(n)))
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("AuthorizationType", "ilink_bot_token")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrNetwork
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrToken
	case http.StatusTooManyRequests:
		return ErrLimited
	default:
		if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
			return ErrResponse
		}
	}
	const limit = 2 * 1024 * 1024
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit {
		return ErrResponse
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 && path == "msg/notifystart" {
		return nil
	}
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, output) != nil {
		return ErrResponse
	}
	return nil
}

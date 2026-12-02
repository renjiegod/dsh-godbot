package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	ErrRegistrationToken = errors.New("enter a valid Telegram Bot token")
	registrationUsername = regexp.MustCompile(`^@[A-Za-z0-9_]{1,64}$`)
)

// NewBotAPI creates a client restricted to Telegram's HTTPS origin. Tests can
// provide a transport without changing the public origin or redirect policy.
func NewBotAPI(token string, transport http.RoundTripper) (*Client, error) {
	if !validToken(token) {
		return nil, ErrRegistrationToken
	}
	return &Client{
		base: &url.URL{Scheme: "https", Host: "api.telegram.org"}, token: token,
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		wait: waitContext,
	}, nil
}

// CheckRegistration verifies the account identity encoded in a proposed token.
func CheckRegistration(ctx context.Context, token string, transport http.RoundTripper) (Account, error) {
	c, err := NewBotAPI(token, transport)
	if err != nil {
		return Account{}, err
	}
	return c.CheckBotIdentity(ctx)
}

// CheckBotIdentity confirms the provider is serving the configured bot token.
func (c *Client) CheckBotIdentity(ctx context.Context) (Account, error) {
	account, err := c.Check(ctx)
	if err != nil {
		return Account{}, err
	}
	id, credential, _ := strings.Cut(c.token, ":")
	if account.ID != id || !registrationUsername.MatchString(account.Name) || strings.Contains(account.Name, credential) {
		return Account{}, &APIError{Method: "getMe"}
	}
	return account, nil
}

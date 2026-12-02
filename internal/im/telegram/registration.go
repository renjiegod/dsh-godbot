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

// CheckRegistration validates a proposed credential using only getMe at the
// fixed API origin. A supplied transport is mandatory, and redirects are denied.
func CheckRegistration(ctx context.Context, token string, transport http.RoundTripper) (Account, error) {
	if !validToken(token) {
		return Account{}, ErrRegistrationToken
	}
	if transport == nil {
		return Account{}, ErrInvalid
	}
	c := &Client{
		base: &url.URL{Scheme: "https", Host: "api.telegram.org"}, token: token,
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		wait: waitContext,
	}
	account, err := c.Check(ctx)
	if err != nil {
		return Account{}, err
	}
	id, credential, _ := strings.Cut(token, ":")
	if account.ID != id || !registrationUsername.MatchString(account.Name) || strings.Contains(account.Name, credential) {
		return Account{}, &APIError{Method: "getMe"}
	}
	return account, nil
}

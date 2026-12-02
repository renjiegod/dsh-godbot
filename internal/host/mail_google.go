package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/connectors"
)

// Google mail supports read-only tools with this scope. SMTP and Gmail consent
// grants are separate.
const gmailReadScope = "https://www.googleapis.com/auth/gmail.readonly"

type mailGoogle struct {
	client    connectors.ClientInfo
	discovery connectors.Discovery
	oauth     *connectors.OAuth
	http      *http.Client
	userInfo  string
	gmail     string

	mu      sync.Mutex
	pending *mailGoogleAttempt
	closed  bool
}

type mailGoogleAttempt struct {
	pendingSignIn
	expectedAddress string
	expiresAt       time.Time
	claimed         bool
}

func newMailGoogle(r *Runtime) *mailGoogle {
	setting := func(key string) string {
		if value, ok := r.cfg.LookupEnv("GODBOT_" + key); ok {
			return strings.TrimSpace(value)
		}
		value, _ := r.cfg.LookupEnv("DS_BOT_" + key)
		return strings.TrimSpace(value)
	}
	client := &http.Client{}
	if provided := r.cfg.ConnectorHTTP; provided != nil {
		client = &http.Client{Transport: provided.Transport, Timeout: provided.Timeout}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	discovery := connectors.Discovery{
		AuthorizationServerURL: "https://accounts.google.com",
		Scope:                  "openid https://www.googleapis.com/auth/userinfo.email " + gmailReadScope,
		Metadata: &connectors.Metadata{
			Issuer:                        "https://accounts.google.com",
			AuthorizationEndpoint:         "https://accounts.google.com/o/oauth2/v2/auth",
			TokenEndpoint:                 "https://oauth2.googleapis.com/token",
			ResponseTypesSupported:        []string{"code"},
			CodeChallengeMethodsSupported: []string{"S256"},
			TokenEndpointAuthMethods:      []string{"client_secret_post"},
		},
	}
	return &mailGoogle{
		client:    connectors.ClientInfo{ID: setting("GOOGLE_OAUTH_CLIENT_ID"), Secret: setting("GOOGLE_OAUTH_CLIENT_SECRET")},
		discovery: discovery, oauth: &connectors.OAuth{Client: client}, http: client,
		userInfo: "https://openidconnect.googleapis.com/v1/userinfo",
		gmail:    "https://gmail.googleapis.com/gmail/v1/users/me",
	}
}

func (h *connectorHub) googleMailEnabled() bool {
	return h.mailGoogle.client.ID != "" && h.mailGoogle.client.Secret != "" && h.r.managedSecretVault()
}

func (g *mailGoogle) endAttempt(p *mailGoogleAttempt, unclaimedOnly bool) bool {
	g.mu.Lock()
	if g.pending != p || p == nil || (unclaimedOnly && p.claimed) {
		g.mu.Unlock()
		return false
	}
	g.pending = nil
	g.mu.Unlock()
	_ = p.listener.Close()
	go p.end()
	return true
}

func (g *mailGoogle) stop() {
	g.mu.Lock()
	g.closed = true
	p := g.pending
	g.mu.Unlock()
	g.endAttempt(p, false)
}

func (h *connectorHub) beginMailGoogle(body object) (object, error) {
	if !h.googleMailEnabled() {
		return nil, refused("Google sign-in is not available on this standalone host.")
	}
	expected := strings.ToLower(strings.TrimSpace(str(body["address"])))
	if expected != "" && !validMailAddress(expected) {
		return nil, invalid("Enter an email address.")
	}
	g := h.mailGoogle
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, refused("Could not start the Google sign-in callback.")
	}
	redirect := "http://" + listener.Addr().String() + "/callback"
	state := randomState()
	signInURL, verifier, err := connectors.BeginBrowser(g.discovery, g.client, redirect, state)
	if err != nil {
		_ = listener.Close()
		return nil, refused("Could not start Google sign-in.")
	}
	address, err := url.Parse(signInURL)
	if err != nil {
		_ = listener.Close()
		return nil, refused("Could not start Google sign-in.")
	}
	query := address.Query()
	query.Set("access_type", "offline")
	query.Set("prompt", "consent")
	if expected != "" {
		query.Set("login_hint", expected)
	}
	address.RawQuery = query.Encode()

	p := &mailGoogleAttempt{
		pendingSignIn:   pendingSignIn{listener: listener, redirect: redirect, verifier: verifier, state: state},
		expectedAddress: expected, expiresAt: time.Now().Add(connectorSignInTimeout),
	}
	p.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 50 * time.Second, MaxHeaderBytes: 16 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			h.mailGoogleCallback(w, req, p)
		})}

	g.mu.Lock()
	if g.closed || g.pending != nil && g.pending.claimed {
		g.mu.Unlock()
		_ = listener.Close()
		return nil, refused("Google sign-in is not available right now.")
	}
	previous := g.pending
	g.pending = p
	p.timer = time.AfterFunc(connectorSignInTimeout, func() { g.endAttempt(p, true) })
	g.mu.Unlock()
	if previous != nil {
		_ = previous.listener.Close()
		go previous.end()
	}
	go func() { _ = p.server.Serve(listener) }()

	// Return the sign-in address only to the requesting profile owner. The
	// shared live projection is also consumed by phones and mirrors.
	view := h.mailView(h.saved())
	row := object{"kind": "browser", "url": address.String()}
	if expected != "" {
		row["address"] = expected
	}
	view["pending"] = []object{row}
	return view, nil
}

func (h *connectorHub) mailGoogleCallback(w http.ResponseWriter, req *http.Request, p *mailGoogleAttempt) {
	if req.Method != http.MethodGet || req.Host != p.listener.Addr().String() || req.URL.Path != "/callback" {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	code, issuer, denied, err := mailGoogleAnswer(req.URL.RawQuery, p.state)
	if err == nil {
		err = h.completeMailGoogle(p, code, issuer, denied)
	}
	if err != nil {
		http.Error(w, "Google sign-in did not finish. Return to Godbot and try again.", http.StatusBadRequest)
		return
	}
	_, _ = io.WriteString(w, "Signed in. Return to Godbot to use the mailbox.")
}

func mailGoogleAnswer(raw, state string) (code, issuer string, denied bool, err error) {
	query, parseErr := url.ParseQuery(raw)
	if parseErr != nil || len(query["state"]) != 1 || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return "", "", false, refused("The sign-in answer is not for this attempt.")
	}
	if len(query["iss"]) > 1 || len(query["code"]) > 1 || len(query["error"]) > 1 {
		return "", "", false, invalid("Invalid Google sign-in answer.")
	}
	if query.Get("error") != "" && query.Get("code") == "" {
		return "", "", true, nil
	}
	if query.Get("error") != "" || !validMailGoogleCode(query.Get("code")) {
		return "", "", false, invalid("The address has no valid sign-in code.")
	}
	return query.Get("code"), query.Get("iss"), false, nil
}

func validMailGoogleCode(code string) bool {
	return code != "" && len(code) <= 2048 && !strings.ContainsAny(code, " \t\r\n\x00")
}

func (h *connectorHub) mailGoogleCode(body object) (object, error) {
	g := h.mailGoogle
	g.mu.Lock()
	p := g.pending
	g.mu.Unlock()
	if p == nil {
		return nil, refused("No Google sign-in is waiting.")
	}
	if address := strings.TrimSpace(str(body["address"])); address != "" && !strings.EqualFold(address, p.expectedAddress) {
		return nil, refused("The sign-in answer is not for this attempt.")
	}
	input := strings.TrimSpace(str(body["input"]))
	if len(input) > 8192 {
		return nil, invalid("Invalid Google sign-in answer.")
	}
	code, issuer, denied := input, "", false
	if strings.Contains(input, "://") {
		callback, err := url.Parse(input)
		if err != nil || callback.User != nil || callback.Fragment != "" || callback.Scheme+"://"+callback.Host+callback.EscapedPath() != p.redirect {
			return nil, refused("The sign-in answer is not for this attempt.")
		}
		code, issuer, denied, err = mailGoogleAnswer(callback.RawQuery, p.state)
		if err != nil {
			return nil, err
		}
	}
	if !denied && !validMailGoogleCode(code) {
		return nil, invalid("Paste the sign-in code or callback address.")
	}
	if err := h.completeMailGoogle(p, code, issuer, denied); err != nil {
		return nil, err
	}
	return h.mailView(h.saved()), nil
}

func (h *connectorHub) completeMailGoogle(p *mailGoogleAttempt, code, issuer string, denied bool) error {
	g := h.mailGoogle
	g.mu.Lock()
	if g.closed || g.pending != p || p.claimed || !time.Now().Before(p.expiresAt) {
		g.mu.Unlock()
		return refused("No Google sign-in is waiting.")
	}
	p.claimed = true
	g.mu.Unlock()
	defer func() {
		g.endAttempt(p, false)
		h.r.liveChanged()
	}()
	if denied {
		return refused("Google sign-in was declined.")
	}

	ctx, cancel := context.WithTimeout(h.r.ctx, 40*time.Second)
	defer cancel()
	tokens, err := g.oauth.Exchange(ctx, g.discovery, g.client, code, p.verifier, p.redirect, issuer)
	if err != nil || !validGoogleToken(tokens.AccessToken) || !validGoogleToken(tokens.RefreshToken) ||
		!strings.EqualFold(tokens.TokenType, "bearer") || !strings.Contains(" "+tokens.Scope+" ", " "+gmailReadScope+" ") {
		return refused("Google did not grant offline mailbox access. Start sign-in again.")
	}
	var profile struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	if err := g.get(ctx, g.userInfo, tokens.AccessToken, &profile); err != nil {
		return refused("Google did not verify the mailbox address.")
	}
	address := strings.ToLower(profile.Email)
	if !profile.Verified || !validMailAddress(address) || (p.expectedAddress != "" && address != p.expectedAddress) {
		return refused("Google did not verify the requested mailbox address.")
	}
	if err := g.verifyMailGoogleProfile(ctx, address, tokens.AccessToken); err != nil {
		return refused("Gmail did not confirm access to the verified mailbox.")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.pending != p {
		return refused("No Google sign-in is waiting.")
	}
	return h.saveMailGoogle(ctx, address, tokens)
}

func (g *mailGoogle) verifyMailGoogleProfile(ctx context.Context, address, access string) error {
	var profile struct {
		Address string `json:"emailAddress"`
	}
	if err := g.get(ctx, g.gmail+"/profile", access, &profile); err != nil {
		return err
	}
	if !strings.EqualFold(profile.Address, address) {
		return errors.New("the Google mailbox address does not match its saved account")
	}
	return nil
}

func validGoogleToken(token string) bool {
	return token != "" && len(token) <= 8192 && strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

// get limits every response and omits returned provider bodies and URLs from errors.
func (g *mailGoogle) get(ctx context.Context, address, token string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errors.New("invalid Google mailbox request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.http.Do(req)
	if err != nil {
		return errors.New("could not connect to Google mailbox")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return googleMailHTTPError(resp.StatusCode)
	}
	const limit = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return errors.New("invalid Google mailbox response")
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, into) != nil {
		return errors.New("invalid Google mailbox response")
	}
	return nil
}

type googleMailHTTPError int

func (e googleMailHTTPError) Error() string { return fmt.Sprintf("Google mailbox HTTP %d", e) }

func mailGoogleSecretNames(account mailAccount) (string, string) {
	if account.Auth != "google" || !mailRevision.MatchString(account.GoogleRevision) {
		return "", ""
	}
	if account.ID == "" {
		return "", ""
	}
	id := sha256.Sum256([]byte(account.ID))
	prefix := fmt.Sprintf("godbot-mail-google:%x:%s", id, account.GoogleRevision)
	return prefix + ":access", prefix + ":refresh"
}

func (h *connectorHub) saveMailGoogle(ctx context.Context, address string, tokens connectors.Tokens) error {
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	saved := h.saved()
	accounts := configuredMail(saved)
	account := mailAccount{ID: "g" + uuid.NewString(), Address: address, Provider: "gmail",
		Auth: "google", CreatedAt: h.r.now(), GoogleRevision: newMailRevision()}
	var previous *mailAccount
	for _, entry := range accounts {
		if !strings.EqualFold(entry.Address, address) {
			continue
		}
		if previous != nil {
			return refused("Multiple mailboxes already have this address.")
		}
		old := entry
		previous = &old
		account.ID, account.CreatedAt = entry.ID, entry.CreatedAt
	}
	rows := mailAccountRows(saved)
	rows[account.ID] = account
	if err := h.persistMailGoogleCredentials(ctx, account, tokens.AccessToken, tokens.RefreshToken, rows); err != nil {
		return err
	}
	if previous != nil {
		h.discardMailAccountSecrets(*previous, accounts)
	}
	return nil
}

// persistMailGoogleCredentials stages a fresh vault generation, then publishes
// it with the account. The existing configured generation remains valid if
// either operation fails.
func (h *connectorHub) persistMailGoogleCredentials(ctx context.Context, account mailAccount, access, refresh string, rows object) error {
	accessName, refreshName := mailGoogleSecretNames(account)
	if ctx.Err() != nil || !h.r.managedSecretVault() || accessName == "" {
		return refused("Could not store the Google mailbox credentials.")
	}
	values := map[string]string{accessName: access}
	if refresh != "" {
		values[refreshName] = refresh
	}
	if err := h.r.cfg.Vault.PutMany(values); err != nil {
		h.removeMailGoogleSecrets(account)
		return refused("Could not store the Google mailbox credentials.")
	}
	if err := h.commitMailGoogleAccounts(ctx, rows); err != nil {
		h.removeMailGoogleSecrets(account)
		return refused("Could not save the Google mailbox.")
	}
	h.r.liveChanged()
	return nil
}

func (h *connectorHub) commitMailGoogleAccounts(ctx context.Context, rows object) error {
	r := h.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || ctx.Err() != nil {
		return context.Canceled
	}
	all := cloneObject(obj(r.st.fields["connectors"]))
	if all == nil {
		all = object{}
	}
	mail := obj(all["mail"])
	if mail == nil {
		mail = object{}
	}
	mail["accounts"] = rows
	all["mail"] = mail
	return r.replaceTeamFieldLocked(ctx, "connectors", all)
}

func (h *connectorHub) removeMailGoogleSecrets(account mailAccount) {
	access, refresh := mailGoogleSecretNames(account)
	if vault := h.r.cfg.Vault; access != "" && h.r.managedSecretVault() {
		if err := vault.DeleteMany([]string{access, refresh}); err != nil {
			h.r.warn("godbot: could not remove unused Google mailbox credentials")
		}
	}
}

func (h *connectorHub) mailGoogleCredentials(account mailAccount) (string, string, bool) {
	access, refresh := mailGoogleSecretNames(account)
	vault := h.r.cfg.Vault
	if access == "" || account.Error != "" || !h.r.managedSecretVault() {
		return "", "", false
	}
	values, err := vault.GetMany([]string{access, refresh})
	return values[access], values[refresh], err == nil && validGoogleToken(values[access]) &&
		(values[refresh] == "" || validGoogleToken(values[refresh]))
}

// refreshMailGoogle serializes a 401 refresh with concurrent reads and with
// account removal. Another call's new token is reused without a second refresh.
func (h *connectorHub) refreshMailGoogle(ctx context.Context, account mailAccount, failedToken string) (string, error) {
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	saved := h.saved()
	current, ok := selectMail(configuredMail(saved), account.ID)
	if !ok || current.ID != account.ID || current.GoogleRevision != account.GoogleRevision {
		return "", errors.New("the mailbox credentials changed")
	}
	token, refresh, ok := h.mailGoogleCredentials(current)
	if !ok {
		return "", errors.New("the mailbox credentials are unavailable")
	}
	if token != failedToken {
		return token, nil
	}
	if refresh == "" || !h.googleMailEnabled() {
		return "", errors.New("the Google mailbox refresh is unavailable")
	}
	g := h.mailGoogle
	tokens, err := g.oauth.Refresh(ctx, g.discovery, g.client, refresh)
	if err != nil {
		if connectors.InvalidGrant(err) {
			h.markMailGoogleSignInRequired(ctx, saved, current)
		}
		return "", errors.New("the Google mailbox token refresh failed")
	}
	if !validMailGoogleRefresh(tokens) {
		return "", errors.New("the Google mailbox token refresh was invalid")
	}
	if err := g.verifyMailGoogleProfile(ctx, current.Address, tokens.AccessToken); err != nil {
		return "", errors.New("mailbox identity was not confirmed by Google after refresh")
	}
	accessName, refreshName := mailGoogleSecretNames(current)
	if err := h.r.cfg.Vault.PutMany(map[string]string{accessName: tokens.AccessToken, refreshName: tokens.RefreshToken}); err != nil {
		return "", errors.New("could not store new Google mailbox credentials")
	}
	return tokens.AccessToken, nil
}

func validMailGoogleRefresh(tokens connectors.Tokens) bool {
	if !validGoogleToken(tokens.AccessToken) || !validGoogleToken(tokens.RefreshToken) || !strings.EqualFold(tokens.TokenType, "bearer") {
		return false
	}
	if tokens.Scope == "" {
		return true
	}
	for _, scope := range strings.Fields(tokens.Scope) {
		if scope == gmailReadScope || scope == gmailModifyScope {
			return true
		}
	}
	return false
}

func (h *connectorHub) markMailGoogleSignInRequired(ctx context.Context, saved object, account mailAccount) {
	account.Error = "Sign in again"
	rows := mailAccountRows(saved)
	rows[account.ID] = account
	if h.commitMailGoogleAccounts(ctx, rows) == nil {
		h.r.liveChanged()
	}
}

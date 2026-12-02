package host

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	sharedOIDCCookie   = "__Secure-godbot_sso"
	sharedOIDCLifetime = 10 * time.Minute
	sharedOIDCMaxState = 160
	sharedOIDCPath     = "/share/oidc/"
)

type shareOIDCAttempt struct {
	nonce, verifier string
	browser         [sha256.Size]byte
	expires         time.Time
}

type shareOIDCClient struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

type sharedOIDC struct {
	settings    shareConfig
	issuer      *url.URL
	publicURL   *url.URL
	lookup      func(string) (string, bool)
	now         func() time.Time
	http        *http.Client
	discoveryMu sync.Mutex
	client      *shareOIDCClient
	mu          sync.Mutex
	pending     map[string]shareOIDCAttempt
}

type sharedIdentity struct {
	email   string
	subject string
}

func newSharedOIDC(settings shareConfig, lookup func(string) (string, bool), now func() time.Time) *sharedOIDC {
	return &sharedOIDC{
		settings: settings, issuer: shareHTTPS(settings.OIDC.Issuer), publicURL: sharedPublicURL(settings.PublicURL), now: now, lookup: lookup,
		http: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		pending: make(map[string]shareOIDCAttempt),
	}
}

func shareHTTPS(raw string) *url.URL {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" || u.User != nil ||
		u.Fragment != "" || u.ForceQuery || u.RawQuery != "" {
		return nil
	}
	return u
}

func sharedPublicURL(raw string) *url.URL {
	u := shareHTTPS(raw)
	if u == nil || (u.Path != "" && u.Path != "/") {
		return nil
	}
	return u
}

func (s *sharedOIDC) enabled() bool {
	return s != nil && s.issuer != nil && s.publicURL != nil && strings.TrimSpace(s.settings.OIDC.ClientID) != ""
}

func (s *sharedOIDC) publicHost() string {
	if s.publicURL == nil {
		return ""
	}
	return s.publicURL.Host
}

func (s *sharedOIDC) assertHost(r *http.Request) error {
	if !s.enabled() || r.Host != s.publicHost() {
		return badShare(404, "组织登录未启用")
	}
	return nil
}

func (s *sharedOIDC) discover(ctx context.Context) (*shareOIDCClient, error) {
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	cid := strings.TrimSpace(s.settings.OIDC.ClientID)
	var secret string
	if name := s.settings.OIDC.ClientSecretEnv; name != "" {
		secret, _ = s.lookup(name)
		if secret == "" {
			return nil, badShare(503, "尚未配置组织登录凭据")
		}
	}
	ctx = oidc.ClientContext(ctx, s.http)
	provider, err := oidc.NewProvider(ctx, s.issuer.String())
	if err != nil {
		return nil, badShare(503, "暂时无法连接组织身份提供商")
	}
	var metadata struct {
		JWKS string `json:"jwks_uri"`
	}
	endpoint := provider.Endpoint()
	if err := provider.Claims(&metadata); err != nil || shareHTTPS(metadata.JWKS) == nil ||
		shareHTTPS(endpoint.AuthURL) == nil || shareHTTPS(endpoint.TokenURL) == nil {
		return nil, badShare(503, "组织身份提供商的安全端点无效")
	}
	if secret == "" {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	} else {
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	}
	s.client = &shareOIDCClient{
		oauth: oauth2.Config{
			ClientID: cid, ClientSecret: secret, Endpoint: endpoint, Scopes: []string{oidc.ScopeOpenID, "email", "profile"},
			RedirectURL: "https://" + s.publicURL.Host + sharedOIDCPath + "callback",
		},
		verifier: provider.VerifierContext(ctx, &oidc.Config{ClientID: cid, Now: s.now}),
	}
	return s.client, nil
}

func (s *sharedOIDC) begin(w http.ResponseWriter, req *http.Request) error {
	if err := s.assertHost(req); err != nil {
		return err
	}
	client, err := s.discover(req.Context())
	if err != nil {
		return err
	}
	now := s.now()
	state, verifier, nonce, browser := opaqueToken(), oauth2.GenerateVerifier(), opaqueToken(), opaqueToken()
	s.mu.Lock()
	for key, attempt := range s.pending {
		if !attempt.expires.After(now) {
			delete(s.pending, key)
		}
	}
	if len(s.pending) >= sharedOIDCMaxState {
		s.mu.Unlock()
		return badShare(429, "组织登录请求过多，请稍后再试")
	}
	s.pending[state] = shareOIDCAttempt{nonce: nonce, verifier: verifier, browser: sha256.Sum256([]byte(browser)), expires: now.Add(sharedOIDCLifetime)}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: sharedOIDCCookie, Value: browser, Path: sharedOIDCPath, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(sharedOIDCLifetime.Seconds()),
	})
	w.Header().Set("Location", client.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusSeeOther)
	return nil
}

func shareOIDCDenied() error {
	return badShare(401, "组织登录未完成或此身份未获授权")
}

func (s *sharedOIDC) identity(req *http.Request) (sharedIdentity, error) {
	if err := s.assertHost(req); err != nil {
		return sharedIdentity{}, err
	}
	if req.URL.EscapedPath() != sharedOIDCPath+"callback" || len(req.URL.RequestURI()) > 16_384 {
		return sharedIdentity{}, shareOIDCDenied()
	}
	query, err := url.ParseQuery(req.URL.RawQuery)
	cookies := req.CookiesNamed(sharedOIDCCookie)
	if err != nil || len(query["state"]) != 1 || len(query["code"]) != 1 || len(cookies) != 1 ||
		query.Get("state") == "" || query.Get("code") == "" || query.Has("error") ||
		len(query["iss"]) > 1 || (query.Has("iss") && query.Get("iss") != s.issuer.String()) {
		return sharedIdentity{}, shareOIDCDenied()
	}
	state := query.Get("state")
	browser := sha256.Sum256([]byte(cookies[0].Value))
	s.mu.Lock()
	attempt, pending := s.pending[state]
	valid := pending && attempt.expires.After(s.now()) && subtle.ConstantTimeCompare(browser[:], attempt.browser[:]) == 1
	if valid {
		delete(s.pending, state)
	}
	s.mu.Unlock()
	if !valid {
		return sharedIdentity{}, shareOIDCDenied()
	}
	client, err := s.discover(req.Context())
	if err != nil {
		return sharedIdentity{}, shareOIDCDenied()
	}
	ctx := oidc.ClientContext(req.Context(), s.http)
	tokens, err := client.oauth.Exchange(ctx, query.Get("code"), oauth2.VerifierOption(attempt.verifier))
	if err != nil {
		return sharedIdentity{}, shareOIDCDenied()
	}
	raw, ok := tokens.Extra("id_token").(string)
	if !ok || raw == "" || len(raw) > 64<<10 {
		return sharedIdentity{}, shareOIDCDenied()
	}
	token, err := client.verifier.Verify(ctx, raw)
	if err != nil || token.Issuer != s.issuer.String() || token.Subject == "" || len(token.Subject) > 255 ||
		subtle.ConstantTimeCompare([]byte(token.Nonce), []byte(attempt.nonce)) != 1 {
		return sharedIdentity{}, shareOIDCDenied()
	}
	var claims struct {
		Email      string `json:"email"`
		Verified   bool   `json:"email_verified"`
		Authorized string `json:"azp"`
	}
	if err := token.Claims(&claims); err != nil || !claims.Verified ||
		((len(token.Audience) != 1 || claims.Authorized != "") && claims.Authorized != client.oauth.ClientID) {
		return sharedIdentity{}, shareOIDCDenied()
	}
	if token.AccessTokenHash != "" && token.VerifyAccessToken(tokens.AccessToken) != nil {
		return sharedIdentity{}, shareOIDCDenied()
	}
	email := normalizeEmail(claims.Email)
	if email == "" {
		return sharedIdentity{}, shareOIDCDenied()
	}
	return sharedIdentity{email: email, subject: digestHex([]byte(jsStringify([]any{token.Issuer, token.Subject})))}, nil
}

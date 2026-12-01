package connectors

// OAuth sign-in for connectors (core/connectors/oauth.js, which used the MCP
// TypeScript SDK's auth helpers): discovery from an unauthenticated probe's
// WWW-Authenticate challenge to the protected-resource metadata and the
// authorization server's metadata; the client from the catalog, the one saved
// last time, a client-metadata document, or dynamic registration; the browser
// authorization-code flow with PKCE (S256); the token exchange and refresh; and
// GitHub's device flow.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// FixedCallbackPort is the loopback port a client-metadata document may name.
const FixedCallbackPort = 38517

// oauthTimeout bounds each discovery or token request.
const oauthTimeout = 20 * time.Second

// OAuth runs the sign-in requests.
type OAuth struct {
	Client *http.Client
	// CIMDClientID is a client-metadata document address
	// (GODBOT_OAUTH_CLIENT_METADATA_URL); empty when the deployment has none.
	CIMDClientID string
	// AllowLoopback lets discovery reach an http:// server on this computer
	// (tests: the catalog's servers are all https).
	AllowLoopback bool
}

func (o *OAuth) client() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (o *OAuth) send(ctx context.Context, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	resp, err := o.client().Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Metadata is the authorization server's metadata (RFC 8414 / OIDC discovery),
// the fields sign-in reads.
type Metadata struct {
	Issuer                        string   `json:"issuer,omitempty"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint,omitempty"`
	TokenEndpoint                 string   `json:"token_endpoint,omitempty"`
	RegistrationEndpoint          string   `json:"registration_endpoint,omitempty"`
	ResponseTypesSupported        []string `json:"response_types_supported,omitempty"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported,omitempty"`
	TokenEndpointAuthMethods      []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	ClientIDMetadataDocument      bool     `json:"client_id_metadata_document_supported,omitempty"`
	AuthorizationResponseIssParam bool     `json:"authorization_response_iss_parameter_supported,omitempty"`
}

// Discovery is what a probe of a server found.
type Discovery struct {
	AuthorizationServerURL string
	Metadata               *Metadata
	Scope                  string
	Resource               string
}

func (o *OAuth) secureServer(address string) error {
	if strings.HasPrefix(strings.ToLower(address), "https://") || (o.AllowLoopback && LoopbackHTTP(address)) {
		return nil
	}
	return Message("Connector addresses must start with https://")
}

var challengeField = regexp.MustCompile(`([A-Za-z_]+)\s*=\s*(?:"([^"]*)"|([^\s,]+))`)

// challenge reads a Bearer WWW-Authenticate header.
func challenge(header string) (resourceMetadata, scope string) {
	scheme, _, _ := strings.Cut(strings.TrimSpace(header), " ")
	if !strings.EqualFold(scheme, "bearer") {
		return "", ""
	}
	for _, match := range challengeField.FindAllStringSubmatch(header, -1) {
		value := match[2]
		if value == "" {
			value = match[3]
		}
		switch strings.ToLower(match[1]) {
		case "resource_metadata":
			if _, err := url.Parse(value); err == nil {
				resourceMetadata = value
			}
		case "scope":
			scope = value
		}
	}
	return resourceMetadata, scope
}

func (o *OAuth) getJSON(ctx context.Context, address string, into any) (int, error) {
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	resp, err := o.send(ctx, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}

func wellKnown(base *url.URL, kind string, pathFirst bool) string {
	path := strings.TrimSuffix(base.Path, "/")
	u := url.URL{Scheme: base.Scheme, Host: base.Host}
	if pathFirst {
		u.Path = path + "/.well-known/" + kind
	} else {
		u.Path = "/.well-known/" + kind + path
	}
	return u.String()
}

// Discover probes a server and finds its authorization server.
func (o *OAuth) Discover(ctx context.Context, serverURL string) (Discovery, error) {
	if err := o.secureServer(serverURL); err != nil {
		return Discovery{}, err
	}
	server, err := url.Parse(serverURL)
	if err != nil {
		return Discovery{}, errors.New("the connector address is not valid")
	}
	var metadataURL, scope string
	if req, err := http.NewRequest(http.MethodPost, serverURL, strings.NewReader("{}")); err == nil {
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		if resp, err := o.send(ctx, req); err == nil {
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				metadataURL, scope = challenge(resp.Header.Get("WWW-Authenticate"))
			}
			drain(resp)
		}
	}
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	found := false
	if metadataURL != "" {
		status, err := o.getJSON(ctx, metadataURL, &prm)
		found = err == nil && status >= 200 && status < 300
	} else {
		status, err := o.getJSON(ctx, wellKnown(server, "oauth-protected-resource", false), &prm)
		found = err == nil && status >= 200 && status < 300
		if !found && (status == 0 || status >= 400 && status < 500) && strings.TrimSuffix(server.Path, "/") != "" {
			root := url.URL{Scheme: server.Scheme, Host: server.Host, Path: "/.well-known/oauth-protected-resource"}
			status, err = o.getJSON(ctx, root.String(), &prm)
			found = err == nil && status >= 200 && status < 300
		}
	}
	asURL := (&url.URL{Scheme: server.Scheme, Host: server.Host}).String()
	if found && len(prm.AuthorizationServers) > 0 && prm.AuthorizationServers[0] != "" {
		asURL = prm.AuthorizationServers[0]
	}
	d := Discovery{AuthorizationServerURL: asURL, Metadata: o.serverMetadata(ctx, asURL), Scope: scope, Resource: serverURL}
	if found {
		if d.Scope == "" && len(prm.ScopesSupported) > 0 {
			d.Scope = strings.Join(prm.ScopesSupported, " ")
		}
		if prm.Resource != "" {
			d.Resource = prm.Resource
		}
	}
	return d, nil
}

// serverMetadata reads an authorization server's metadata: RFC 8414 first, then
// OpenID Connect discovery, path-aware as the MCP SDK builds the addresses.
func (o *OAuth) serverMetadata(ctx context.Context, asURL string) *Metadata {
	base, err := url.Parse(asURL)
	if err != nil || base.Host == "" {
		return nil
	}
	var candidates []string
	if strings.TrimSuffix(base.Path, "/") == "" {
		candidates = []string{wellKnown(base, "oauth-authorization-server", false), wellKnown(base, "openid-configuration", false)}
	} else {
		candidates = []string{wellKnown(base, "oauth-authorization-server", false), wellKnown(base, "openid-configuration", false),
			wellKnown(base, "openid-configuration", true)}
	}
	for _, candidate := range candidates {
		var metadata Metadata
		status, err := o.getJSON(ctx, candidate, &metadata)
		if err == nil && status >= 200 && status < 300 && metadata.AuthorizationEndpoint != "" {
			return &metadata
		}
		if err != nil && ctx.Err() != nil {
			return nil
		}
	}
	return nil
}

// Rediscover reads a saved authorization server's metadata again (after a restart).
func (o *OAuth) Rediscover(ctx context.Context, saved Discovery) Discovery {
	saved.Metadata = o.serverMetadata(ctx, saved.AuthorizationServerURL)
	return saved
}

// StoredClient is the client state a connector kept from its last sign-in.
type StoredClient struct {
	Via             string   `json:"via,omitempty"`
	ClientID        string   `json:"clientId,omitempty"`
	RedirectURIs    []string `json:"redirectUris,omitempty"`
	SecretExpiresAt *float64 `json:"secretExpiresAt,omitempty"`
	ClientSecret    string   `json:"-"`
}

// ClientInfo is the client a request identifies itself as.
type ClientInfo struct {
	ID     string
	Secret string
}

// RegistrationError is a registration the authorization server refused.
type RegistrationError struct{ Status int }

func (e *RegistrationError) Error() string {
	return fmt.Sprintf("the authorization server refused to register Godbot (HTTP %d)", e.Status)
}

// ResolveClient picks how this attempt identifies itself: the catalog's client,
// the one saved last time while still usable, a client-metadata document, or a
// dynamically registered client (persist keeps it). ok false means none works:
// the row asks for a client ID.
func (o *OAuth) ResolveClient(ctx context.Context, catalogClient string, d Discovery, redirectURI string, fixedPort bool,
	stored *StoredClient, persist func(StoredClient) error) (ClientInfo, string, bool, error) {
	if catalogClient != "" {
		return ClientInfo{ID: catalogClient}, "catalog", true, nil
	}
	if stored != nil && stored.ClientID != "" {
		expired := stored.SecretExpiresAt != nil && *stored.SecretExpiresAt > 0 && time.Unix(int64(*stored.SecretExpiresAt), 0).Before(time.Now())
		uriMissing := stored.RedirectURIs != nil && !contains(stored.RedirectURIs, redirectURI)
		usable := !expired && !uriMissing && (stored.Via != "cimd" || fixedPort)
		if usable {
			info := ClientInfo{ID: stored.ClientID}
			if stored.Via != "cimd" {
				info.Secret = stored.ClientSecret
			}
			return info, stored.Via, true, nil
		}
	}
	metadata := d.Metadata
	if o.CIMDClientID != "" && metadata != nil && metadata.ClientIDMetadataDocument && fixedPort {
		return ClientInfo{ID: o.CIMDClientID}, "cimd", true, nil
	}
	if metadata == nil || metadata.RegistrationEndpoint == "" {
		return ClientInfo{}, "", false, nil
	}
	body := map[string]any{
		"client_name":                "Godbot",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if d.Scope != "" {
		body["scope"] = d.Scope
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, metadata.RegistrationEndpoint, bytes.NewReader(raw))
	if err != nil {
		return ClientInfo{}, "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.send(ctx, req)
	if err != nil {
		return ClientInfo{}, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Figma and others refuse registration outright: the user registers an app.
		return ClientInfo{}, "", false, nil
	}
	var full struct {
		ClientID              string   `json:"client_id"`
		ClientSecret          string   `json:"client_secret"`
		RedirectURIs          []string `json:"redirect_uris"`
		ClientSecretExpiresAt *float64 `json:"client_secret_expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&full); err != nil || full.ClientID == "" {
		return ClientInfo{}, "", false, errors.New("the authorization server's registration answer is not valid")
	}
	saved := StoredClient{Via: "dcr", ClientID: full.ClientID, ClientSecret: full.ClientSecret, RedirectURIs: full.RedirectURIs,
		SecretExpiresAt: full.ClientSecretExpiresAt}
	if saved.RedirectURIs == nil {
		saved.RedirectURIs = []string{redirectURI}
	}
	if persist != nil {
		if err := persist(saved); err != nil {
			return ClientInfo{}, "", false, err
		}
	}
	return ClientInfo{ID: full.ClientID, Secret: full.ClientSecret}, "dcr", true, nil
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// BeginBrowser makes the authorization address and the PKCE verifier.
func BeginBrowser(d Discovery, client ClientInfo, redirectURI, state string) (string, string, error) {
	var endpoint *url.URL
	var err error
	if d.Metadata != nil {
		if endpoint, err = url.Parse(d.Metadata.AuthorizationEndpoint); err != nil {
			return "", "", errors.New("the authorization server's sign-in address is not valid")
		}
		if !contains(d.Metadata.ResponseTypesSupported, "code") {
			return "", "", Message("Incompatible auth server: does not support response type code")
		}
		if d.Metadata.CodeChallengeMethodsSupported != nil && !contains(d.Metadata.CodeChallengeMethodsSupported, "S256") {
			return "", "", Message("Incompatible auth server: does not support code challenge method S256")
		}
	} else {
		base, err := url.Parse(d.AuthorizationServerURL)
		if err != nil {
			return "", "", errors.New("the authorization server address is not valid")
		}
		endpoint = base.ResolveReference(&url.URL{Path: "/authorize"})
	}
	verifier := randomVerifier()
	sum := sha256.Sum256([]byte(verifier))
	query := endpoint.Query()
	query.Set("response_type", "code")
	query.Set("client_id", client.ID)
	query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	query.Set("code_challenge_method", "S256")
	query.Set("redirect_uri", redirectURI)
	if state != "" {
		query.Set("state", state)
	}
	if d.Scope != "" {
		query.Set("scope", d.Scope)
		if contains(strings.Split(d.Scope, " "), "offline_access") {
			query.Add("prompt", "consent")
		}
	}
	if d.Resource != "" {
		query.Set("resource", d.Resource)
	}
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), verifier, nil
}

// randomVerifier is a 43-character PKCE code verifier.
func randomVerifier() string {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	buf := make([]byte, 43)
	random := make([]byte, 43)
	if _, err := rand.Read(random); err != nil {
		panic(err)
	}
	for i := range buf {
		buf[i] = charset[int(random[i])%len(charset)]
	}
	return string(buf)
}

// Tokens is a token endpoint's answer.
type Tokens struct {
	AccessToken  string   `json:"access_token"`
	TokenType    string   `json:"token_type"`
	ExpiresIn    *float64 `json:"expires_in"`
	RefreshToken string   `json:"refresh_token"`
	Scope        string   `json:"scope"`
}

// OAuthError is an error answer from a token endpoint.
type OAuthError struct {
	Code        string
	Description string
	Status      int
}

func (e *OAuthError) Error() string {
	if e.Description != "" {
		return e.Code + ": " + e.Description
	}
	if e.Code != "" {
		return e.Code
	}
	return fmt.Sprintf("HTTP %d from the token endpoint", e.Status)
}

// InvalidGrant reports a refresh the authorization server refused for good.
func InvalidGrant(err error) bool {
	var oe *OAuthError
	if errors.As(err, &oe) && strings.EqualFold(oe.Code, "invalid_grant") {
		return true
	}
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// tokenRequest posts to the token endpoint with the client's authentication.
func (o *OAuth) tokenRequest(ctx context.Context, d Discovery, client ClientInfo, params url.Values) (Tokens, error) {
	endpoint := ""
	var methods []string
	if d.Metadata != nil {
		endpoint, methods = d.Metadata.TokenEndpoint, d.Metadata.TokenEndpointAuthMethods
	}
	if endpoint == "" {
		base, err := url.Parse(d.AuthorizationServerURL)
		if err != nil {
			return Tokens{}, errors.New("the authorization server address is not valid")
		}
		endpoint = base.ResolveReference(&url.URL{Path: "/token"}).String()
	}
	target, err := url.Parse(endpoint)
	if err != nil || (target.Scheme != "https" && !loopbackHost(target.Hostname())) {
		return Tokens{}, errors.New("the token endpoint must use https")
	}
	if d.Resource != "" {
		params.Set("resource", d.Resource)
	}
	header := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/json"}}
	switch clientAuthMethod(client, methods) {
	case "client_secret_basic":
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(client.ID+":"+client.Secret)))
	case "client_secret_post":
		params.Set("client_id", client.ID)
		if client.Secret != "" {
			params.Set("client_secret", client.Secret)
		}
	default:
		params.Set("client_id", client.ID)
	}
	req, err := http.NewRequest(http.MethodPost, target.String(), strings.NewReader(params.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header = header
	resp, err := o.send(ctx, req)
	if err != nil {
		return Tokens{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var answer struct {
		Tokens
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	parsed := json.Unmarshal(raw, &answer) == nil
	if resp.StatusCode < 200 || resp.StatusCode > 299 || answer.Error != "" {
		return Tokens{}, &OAuthError{Code: answer.Error, Description: answer.ErrorDescription, Status: resp.StatusCode}
	}
	if !parsed || answer.AccessToken == "" {
		return Tokens{}, errors.New("the token endpoint's answer has no access token")
	}
	return answer.Tokens, nil
}

// clientAuthMethod is the MCP SDK's selectClientAuthMethod.
func clientAuthMethod(client ClientInfo, supported []string) string {
	secret := client.Secret != ""
	if len(supported) == 0 {
		if secret {
			return "client_secret_basic"
		}
		return "none"
	}
	if secret && contains(supported, "client_secret_basic") {
		return "client_secret_basic"
	}
	if secret && contains(supported, "client_secret_post") {
		return "client_secret_post"
	}
	if contains(supported, "none") {
		return "none"
	}
	if secret {
		return "client_secret_post"
	}
	return "none"
}

// Exchange trades the code for tokens. iss is the authorization response's
// issuer (RFC 9207), checked against the metadata.
func (o *OAuth) Exchange(ctx context.Context, d Discovery, client ClientInfo, code, verifier, redirectURI, iss string) (Tokens, error) {
	if d.Metadata != nil && d.Metadata.Issuer != "" {
		if iss == "" && d.Metadata.AuthorizationResponseIssParam {
			return Tokens{}, errors.New("the authorization response did not name its issuer")
		}
		if iss != "" && iss != d.Metadata.Issuer {
			return Tokens{}, errors.New("the authorization response came from another issuer")
		}
	}
	params := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirectURI}}
	return o.tokenRequest(ctx, d, client, params)
}

// Refresh trades a refresh token for new tokens; the refresh token stays when
// none comes back.
func (o *OAuth) Refresh(ctx context.Context, d Discovery, client ClientInfo, refreshToken string) (Tokens, error) {
	tokens, err := o.tokenRequest(ctx, d, client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
	if err != nil {
		return Tokens{}, err
	}
	if tokens.RefreshToken == "" {
		tokens.RefreshToken = refreshToken
	}
	return tokens, nil
}

// --- GitHub device flow ---------------------------------------------------------

// DeviceEndpoints override GitHub's (tests).
type DeviceEndpoints struct {
	DeviceCode  string
	AccessToken string
}

// Device is a device sign-in in progress.
type Device struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	Interval        int
	ExpiresAt       time.Time
}

func (o *OAuth) postForm(ctx context.Context, address string, params url.Values) (int, map[string]any, error) {
	req, err := http.NewRequest(http.MethodPost, address, strings.NewReader(params.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.send(ctx, req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body := map[string]any{}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	return resp.StatusCode, body, nil
}

// DeviceBegin asks GitHub for a device code.
func (o *OAuth) DeviceBegin(ctx context.Context, clientID, scope string, endpoints DeviceEndpoints) (Device, error) {
	address := endpoints.DeviceCode
	if address == "" {
		address = "https://github.com/login/device/code"
	}
	params := url.Values{"client_id": {clientID}}
	if scope != "" {
		params.Set("scope", scope)
	}
	status, body, err := o.postForm(ctx, address, params)
	if err != nil {
		return Device{}, err
	}
	code, _ := body["device_code"].(string)
	if status != 200 || code == "" {
		if description, _ := body["error_description"].(string); description != "" {
			return Device{}, errors.New(description)
		}
		return Device{}, fmt.Errorf("Device sign-in was refused (%d)", status)
	}
	device := Device{DeviceCode: code, VerificationURI: "https://github.com/login/device", Interval: 5}
	device.UserCode, _ = body["user_code"].(string)
	if uri, _ := body["verification_uri"].(string); uri != "" {
		device.VerificationURI = uri
	}
	if interval, ok := body["interval"].(float64); ok && interval > 0 {
		device.Interval = int(interval)
	}
	expires := 900.0
	if value, ok := body["expires_in"].(float64); ok && value > 0 {
		expires = value
	}
	device.ExpiresAt = time.Now().Add(time.Duration(expires * float64(time.Second)))
	return device, nil
}

// DevicePoll is one poll: pending, slow_down, done (with the token) or error.
func (o *OAuth) DevicePoll(ctx context.Context, clientID string, device Device, endpoints DeviceEndpoints) (state, token string, err error) {
	address := endpoints.AccessToken
	if address == "" {
		address = "https://github.com/login/oauth/access_token"
	}
	status, body, err := o.postForm(ctx, address, url.Values{"client_id": {clientID}, "device_code": {device.DeviceCode},
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}})
	if err != nil {
		return "", "", err
	}
	if access, _ := body["access_token"].(string); status == 200 && access != "" {
		return "done", access, nil
	}
	code, _ := body["error"].(string)
	switch code {
	case "authorization_pending":
		return "pending", "", nil
	case "slow_down":
		return "slow_down", "", nil
	}
	if description, _ := body["error_description"].(string); description != "" {
		return "error", "", errors.New(description)
	}
	if code != "" {
		return "error", "", errors.New(code)
	}
	return "error", "", Errorf("Sign-in failed (%d)", status)
}

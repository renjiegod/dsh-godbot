package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
)

// oauthService is a loopback MCP server behind OAuth: protected-resource and
// authorization-server metadata, dynamic registration, a token endpoint whose
// refresh can be revoked, GitHub's device flow and its /user, and the MCP
// endpoint that takes only the current access token.
type oauthService struct {
	*httptest.Server
	mu      sync.Mutex
	access  string
	revoked bool
	issued  int
	polls   int
	calls   []string
}

func startOAuthService(t *testing.T) *oauthService {
	s := &oauthService{}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		access := s.access
		s.mu.Unlock()
		if access == "" || r.Header.Get("Authorization") != "Bearer "+access {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.URL+`/.well-known/oauth-protected-resource/mcp"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
				"instructions": "Use read for tickets."}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "read", "inputSchema": map[string]any{"type": "object"},
				"annotations": map[string]any{"readOnlyHint": true}}}}
		case "tools/call":
			s.mu.Lock()
			s.calls = append(s.calls, msg.Params.Name)
			s.mu.Unlock()
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "read ok"}}}
		case "resources/list":
			result = map[string]any{"resources": []any{map[string]any{"uri": "ticket://1", "name": "one"}}}
		default:
			result = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": s.URL + "/mcp", "authorization_servers": []string{s.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize",
			"token_endpoint": s.URL + "/token", "registration_endpoint": s.URL + "/register", "response_types_supported": []string{"code"}})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "dcr-1", "client_secret": "dcr-secret-value-1", "redirect_uris": body["redirect_uris"]})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.PostForm.Get("grant_type") == "refresh_token" && s.revoked {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		s.issued++
		s.access = "access-token-value-" + strings.Repeat("x", s.issued)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": s.access, "refresh_token": "refresh-token-value-1", "expires_in": 3600})
	})
	mux.HandleFunc("/device/code", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "WXYZ-0001", "verification_uri": "https://github.com/login/device", "interval": 1})
	})
	mux.HandleFunc("/device/token", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.polls++
		if s.polls < 2 {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
			return
		}
		s.access = "github-device-token-value"
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": s.access})
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer github-device-token-value" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"login": "octo"})
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func openConnectorRuntime(t *testing.T) (*Runtime, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	home, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	vault := &secrets.Vault{Path: filepath.Join(dir, "vault.json"), Keyring: &secrets.MemoryKeyring{}}
	r, err := Open(ctx, Config{Home: home, Vault: vault})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r, dir
}

func rowOf(t *testing.T, view any, id string) object {
	t.Helper()
	for _, row := range objects(obj(view)["connectors"]) {
		if str(row["id"]) == id {
			return row
		}
	}
	return nil
}

func waitRow(t *testing.T, h *connectorHub, id, want string, matches func(object) bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		row := rowOf(t, h.view(), id)
		if row != nil && matches(row) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never became %s: %v", id, want, row)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func callTool(t *testing.T, h *connectorHub, name string) (agent.ToolResult, error) {
	t.Helper()
	connector, err := h.Connector(context.Background(), "plain-session")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range connector.Tools {
		if tool.Definition().Name == name {
			return tool.Execute(context.Background(), agent.ToolCall{SessionID: "plain-session", Name: name, Arguments: json.RawMessage(`{}`)})
		}
	}
	t.Fatalf("no tool %s", name)
	return agent.ToolResult{}, nil
}

func TestHTTPMCPCapabilityIsScopedToAttachedBot(t *testing.T) {
	service := startOAuthService(t)
	service.access = "test-capability-token"
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	allowed, err := r.createBot(ctx, botOptions{name: "Allowed"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.createBot(ctx, botOptions{name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	allowedID, otherID := str(allowed["id"]), str(other["id"])
	if _, err := r.storeSecret(ctx, "SCOPED_MCP", "test-capability-token", nil, &secrets.Scope{Bots: []string{allowedID}}, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.saveCapability(ctx, object{"name": "scoped", "kind": "mcp", "transport": "streamable-http", "url": service.URL + "/mcp",
		"headers": object{"Authorization": "Bearer $DSH_SECRET_SCOPED_MCP"}}, "", true); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{allowedID, otherID} {
		if _, err := r.attachCapability(ctx, id, "scoped", true); err != nil {
			t.Fatal(err)
		}
	}
	h := r.connectors
	h.sync(false)
	if str(h.capabilityStatus(allowedID, "scoped")["state"]) != "ready" || str(h.capabilityStatus(otherID, "scoped")["state"]) != "error" {
		t.Fatal("only the Bot whose scope contains the secret should connect")
	}
	visible, err := h.Connector(ctx, allowedID)
	if err != nil || len(visible.Tools) != 1 || visible.Tools[0].Definition().Name != "mcp__scoped__read" {
		t.Fatalf("attached catalog: %v %v", visible.Tools, err)
	}
	hidden, err := h.Connector(ctx, otherID)
	if err != nil || len(hidden.Tools) != 0 {
		t.Fatal("another Bot received the capability")
	}
	call := agent.ToolCall{SessionID: allowedID, Name: "mcp__scoped__read", Arguments: json.RawMessage(`{}`)}
	if result, err := visible.Tools[0].Execute(ctx, call); err != nil || len(result.Content) != 1 || result.Content[0].Text != "read ok" {
		t.Fatalf("scoped tool round trip failed: %v", err)
	}
	if _, err := r.attachCapability(ctx, allowedID, "scoped", false); err != nil {
		t.Fatal(err)
	}
	if _, err := visible.Tools[0].Execute(ctx, call); !errors.Is(err, errGrantChanged) {
		t.Fatalf("a detached capability accepted a stale tool: %v", err)
	}
}

// TestConnectorOAuthSignIn signs a catalog connector in with the MCP browser
// flow against a loopback service: discovery, dynamic registration, the
// callback, the token kept in the vault and never in the database, a 401 that
// one refresh answers, and a revoked refresh that asks for sign-in again.
func TestConnectorOAuthSignIn(t *testing.T) {
	service := startOAuthService(t)
	r, dir := openConnectorRuntime(t)
	h := r.connectors
	h.oauth.AllowLoopback = true
	h.catalog = func() []connectors.Entry {
		return []connectors.Entry{{ID: "fake", Name: "Fake", Category: "work", About: "Fixture", Auth: connectors.Auth{Kind: "oauth"},
			Remote: &struct {
				URL string `json:"url"`
			}{URL: service.URL + "/mcp"}}}
	}
	ctx := context.Background()
	if row := rowOf(t, h.view(), "fake"); str(row["state"]) != "off" {
		t.Fatalf("before sign-in %v", row)
	}
	view, err := h.endpoint(ctx, "connector-connect", object{"id": "fake"})
	if err != nil {
		t.Fatal(err)
	}
	row := rowOf(t, view, "fake")
	pending := obj(row["pending"])
	if str(row["state"]) != "connecting" || str(pending["kind"]) != "browser" {
		t.Fatalf("sign-in row %v", row)
	}
	authorize, _ := url.Parse(str(pending["url"]))
	query := authorize.Query()
	if query.Get("client_id") != "dcr-1" || query.Get("code_challenge_method") != "S256" || query.Get("resource") != service.URL+"/mcp" {
		t.Fatalf("authorization address %s", authorize)
	}
	// A pasted address from another attempt is refused.
	if _, err := h.endpoint(ctx, "connector-sign-in-code", object{"id": "fake", "input": query.Get("redirect_uri") + "?code=c&state=other"}); err == nil ||
		!strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("a foreign address: %v", err)
	}
	resp, err := http.Get(query.Get("redirect_uri") + "?code=code-1&state=" + url.QueryEscape(query.Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	waitRow(t, h, "fake", "ready", func(row object) bool {
		return row["state"] == "ready"
	})
	token, ok := r.secretValue(connectors.TokenSecret("fake"))
	if !ok || token != "access-token-value-x" {
		t.Fatalf("token %q %v", token, ok)
	}
	db, _ := os.ReadFile(filepath.Join(dir, "godbot.db"))
	if strings.Contains(string(db), "access-token-value") || strings.Contains(string(db), "refresh-token-value") || strings.Contains(string(db), "dcr-secret-value") {
		t.Fatal("a credential is in the database")
	}
	saved := obj(h.saved()["fake"])
	if str(obj(saved["client"])["via"]) != "dcr" || str(obj(saved["oauth"])["authorizationServerUrl"]) != service.URL {
		t.Fatalf("saved %v", saved)
	}
	if section := h.promptSection(); !strings.Contains(section, `["fake"]`) || !strings.Contains(section, "### MCP server: fake\n\nUse read for tickets.") {
		t.Fatalf("prompt section %q", section)
	}
	if result, err := callTool(t, h, "mcp__fake__read"); err != nil || result.Content[0].Text != "read ok" {
		t.Fatalf("call %v %v", result, err)
	}
	connector, _ := h.Connector(ctx, "plain-session")
	if listed, err := connector.Resources(ctx, "fake", "resources/list", nil); err != nil || !strings.Contains(string(listed), "ticket://1") {
		t.Fatalf("resources %s %v", listed, err)
	}

	// The service forgets the token: one refresh, then the call goes through.
	service.mu.Lock()
	service.access = "rotated"
	service.mu.Unlock()
	if _, err := callTool(t, h, "mcp__fake__read"); err == nil {
		// The rotated token is not the one issued: the refresh issued a new one.
		if token, _ := r.secretValue(connectors.TokenSecret("fake")); token != "access-token-value-xx" {
			t.Fatalf("refreshed token %q", token)
		}
	} else {
		t.Fatalf("a call after the token rotated: %v", err)
	}
	// A revoked refresh: the call answers with the sign-in reason, the row asks for it.
	service.mu.Lock()
	service.access, service.revoked = "rotated-again", true
	service.mu.Unlock()
	if _, err := callTool(t, h, "mcp__fake__read"); err == nil || !strings.Contains(err.Error(), "needs sign-in again") {
		t.Fatalf("a call after the refresh was revoked: %v", err)
	}
	if row := rowOf(t, h.view(), "fake"); str(row["state"]) != "needs-sign-in" {
		t.Fatalf("after a revoked refresh %v", row)
	}
	// Disconnecting removes the credentials.
	if _, err := h.endpoint(ctx, "connector-disconnect", object{"id": "fake"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{connectors.TokenSecret("fake"), connectors.RefreshSecret("fake"), connectors.ClientSecret("fake")} {
		if _, ok := r.secretValue(name); ok {
			t.Fatalf("%s stayed", name)
		}
	}
	if row := rowOf(t, h.view(), "fake"); str(row["state"]) != "off" {
		t.Fatalf("after disconnect %v", row)
	}
}

// TestConnectorGitHubDeviceFlow signs GitHub in with its device flow when the
// deployment has an OAuth app (GODBOT_GITHUB_OAUTH_CLIENT_ID).
func TestConnectorGitHubDeviceFlow(t *testing.T) {
	service := startOAuthService(t)
	r, _ := openConnectorRuntime(t)
	h := r.connectors
	h.clientID, h.githubAPI = "client-1", service.URL
	h.device = connectors.DeviceEndpoints{DeviceCode: service.URL + "/device/code", AccessToken: service.URL + "/device/token"}
	h.catalog = func() []connectors.Entry {
		entries := connectors.Catalog(h.clientID)[:1]
		entries[0].Remote.URL = service.URL + "/mcp"
		return entries
	}
	ctx := context.Background()
	if r, _ := h.endpoint(ctx, "connector-connect", object{"id": "nope"}); r != nil {
		t.Fatal("an unknown connector connected")
	}
	view, err := h.endpoint(ctx, "connector-connect", object{"id": "github"})
	if err != nil {
		t.Fatal(err)
	}
	if pending := obj(rowOf(t, view, "github")["pending"]); str(pending["kind"]) != "device" || str(pending["userCode"]) != "WXYZ-0001" {
		t.Fatalf("device row %v", rowOf(t, view, "github"))
	}
	// The view reads saved account metadata and mount state separately.
	waitRow(t, h, "github", "ready as octo", func(row object) bool {
		return row["state"] == "ready" && row["account"] == "octo"
	})
	if token, _ := r.secretValue("GITHUB_TOKEN"); token != "github-device-token-value" {
		t.Fatalf("GitHub keeps its token as GITHUB_TOKEN: %q", token)
	}
}

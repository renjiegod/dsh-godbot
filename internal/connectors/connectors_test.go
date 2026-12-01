package connectors

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The stdio fixture: the test binary itself, run with GODBOT_MCP_FIXTURE=stdio,
// is a minimal MCP server on its stdin and stdout.
func TestMain(m *testing.M) {
	if os.Getenv("GODBOT_MCP_FIXTURE") == "stdio" {
		stdioServer()
		return
	}
	os.Exit(m.Run())
}

func stdioServer() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 {
			continue
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "fixture", "version": "1"}, "instructions": "Fixture instructions."}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "Echo", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			var params struct {
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(msg.Params, &params)
			if params.Arguments["exit"] == true {
				os.Exit(3)
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "env=" + os.Getenv("FIXTURE_VALUE") +
				" secret=" + os.Getenv("GODBOT_FIXTURE_TOKEN")}}}
		default:
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "nope"}})
			continue
		}
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}
}

func TestStdioServer(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := ScrubbedEnv(append(os.Environ(), "GODBOT_FIXTURE_TOKEN=leak", "MY_API_KEY=leak", "DSH_THING=x"))
	for _, name := range []string{"GODBOT_FIXTURE_TOKEN", "MY_API_KEY", "DSH_THING"} {
		if _, ok := env[name]; ok {
			t.Fatalf("%s reached a server's environment", name)
		}
	}
	env["GODBOT_MCP_FIXTURE"], env["FIXTURE_VALUE"] = "stdio", "from-connector"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := Connect(ctx, &Stdio{Command: exe, Args: []string{"-test.run=^$"}, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	if client.Instructions() != "Fixture instructions." || !client.Has("tools") || client.Has("resources") {
		t.Fatalf("handshake: %q tools=%v", client.Instructions(), client.Has("tools"))
	}
	tools, err := client.ListTools(ctx)
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools %v %v", tools, err)
	}
	result, err := client.CallTool(ctx, "echo", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if text := ResultText(result.Content, "echo"); text != "env=from-connector secret=" {
		t.Fatalf("result %q", text)
	}
	// A server that dies ends the connection; the client reports it.
	if _, err := client.CallTool(ctx, "echo", json.RawMessage(`{"exit":true}`)); err == nil {
		t.Fatal("a call on a dying server succeeded")
	}
	select {
	case <-client.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not see the process exit")
	}
	if client.Err() == nil || !strings.Contains(client.Err().Error(), "exited") {
		t.Fatalf("lost reason %v", client.Err())
	}
	_ = client.Close()
}

// fakeHTTP is a Streamable HTTP MCP server: the tickets fixture's tools, answers
// as JSON or as an event stream, a session id, and a 401 until the token is good.
type fakeHTTP struct {
	mu       sync.Mutex
	sse      bool
	token    string
	calls    []string
	headers  []http.Header
	deleted  bool
	listHits atomic.Int32
}

var ticketSchema = json.RawMessage(`{"type":"object","required":["query"],"additionalProperties":false,"$defs":{"query":{"type":"object",` +
	`"additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string"},"detail":{"type":"string","enum":["short","full"]}}}},` +
	`"properties":{"query":{"$ref":"#/$defs/query"}}}`)

func (f *fakeHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.headers = append(f.headers, r.Header.Clone())
	token, sse := f.token, f.sse
	f.mu.Unlock()
	if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	case http.MethodDelete:
		f.mu.Lock()
		f.deleted = true
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &msg)
	if len(msg.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "session-1")
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "tickets", "version": "1"}}
	case "tools/list":
		f.listHits.Add(1)
		var params struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		if params.Cursor == "" {
			result = map[string]any{"tools": []any{map[string]any{"name": "read", "inputSchema": ticketSchema,
				"annotations": map[string]any{"readOnlyHint": true}}}, "nextCursor": "2"}
		} else {
			result = map[string]any{"tools": []any{map[string]any{"name": "write", "inputSchema": ticketSchema}}}
		}
	case "tools/call":
		var params struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		f.mu.Lock()
		f.calls = append(f.calls, params.Name)
		f.mu.Unlock()
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "value"},
			map[string]any{"type": "resource_link", "name": "doc", "uri": "file:///doc"}}}
	}
	answer, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", answer)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(answer)
}

func TestStreamableHTTP(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprintf("sse=%v", sse), func(t *testing.T) {
			fake := &fakeHTTP{sse: sse, token: "good"}
			server := httptest.NewServer(fake)
			defer server.Close()
			current := "stale"
			refreshed := 0
			transport := &HTTP{
				Upstream: func() (Upstream, bool) {
					return Upstream{URL: server.URL + "/mcp", Headers: map[string]string{"Authorization": "Bearer " + current, "X-Extra": "1"}}, true
				},
				Refresh:     func(context.Context) bool { refreshed++; current = "good"; return true },
				SignInAgain: "sign in again",
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, err := Connect(ctx, transport)
			if err != nil {
				t.Fatal(err)
			}
			if refreshed != 1 {
				t.Fatalf("refreshed %d times", refreshed)
			}
			tools, err := client.ListTools(ctx)
			if err != nil || len(tools) != 2 || !tools[0].ReadOnly() || tools[1].ReadOnly() {
				t.Fatalf("paged tools %+v %v", tools, err)
			}
			result, err := client.CallTool(ctx, "read", json.RawMessage(`{"query":{"id":"x"}}`))
			if err != nil {
				t.Fatal(err)
			}
			if text := ResultText(result.Content, "read"); text != "value\nResource link: doc (file:///doc)" {
				t.Fatalf("text %q", text)
			}
			fake.mu.Lock()
			last := fake.headers[len(fake.headers)-1]
			fake.mu.Unlock()
			if last.Get("Mcp-Session-Id") != "session-1" || last.Get("Mcp-Protocol-Version") != "2025-06-18" || last.Get("X-Extra") != "1" {
				t.Fatalf("headers %v", last)
			}
			// The token goes bad for good: the request is answered with the reason.
			fake.mu.Lock()
			fake.token = "other"
			fake.mu.Unlock()
			transport.Refresh = func(context.Context) bool { return false }
			_, err = client.CallTool(ctx, "read", nil)
			var rpc *RPCError
			if !asRPC(err, &rpc) || rpc.Code != -32001 || rpc.Message != "sign in again" {
				t.Fatalf("401 answered %v", err)
			}
			fake.mu.Lock()
			fake.token = ""
			fake.mu.Unlock()
			_ = client.Close()
			fake.mu.Lock()
			deleted := fake.deleted
			fake.mu.Unlock()
			if !deleted {
				t.Fatal("closing did not end the session")
			}
		})
	}
}

func asRPC(err error, target **RPCError) bool {
	rpc, ok := err.(*RPCError)
	if ok {
		*target = rpc
	}
	return ok
}

func TestRequestTimeoutCancels(t *testing.T) {
	cancelled := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &msg)
		switch msg.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}}}}`, msg.ID)
		case "tools/call":
			<-r.Context().Done()
		case "notifications/cancelled":
			cancelled <- string(msg.Params)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer server.Close()
	client, err := Connect(context.Background(), &HTTP{Upstream: func() (Upstream, bool) { return Upstream{URL: server.URL}, true }})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeoutCause(context.Background(), 200*time.Millisecond, context.DeadlineExceeded)
	defer cancel()
	_, err = client.CallTool(ctx, "slow", nil)
	if err == nil || err.Error() != "MCP error -32001: Request timed out" {
		t.Fatalf("timeout %v", err)
	}
	select {
	case params := <-cancelled:
		if !strings.Contains(params, "Request timed out") {
			t.Fatalf("cancel %s", params)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server was not told")
	}
}

func TestInsecureUpstreamRefused(t *testing.T) {
	client := &HTTP{Upstream: func() (Upstream, bool) { return Upstream{URL: "http://example.com/mcp"}, true }}
	if _, err := Connect(context.Background(), client); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("plain http to a remote host: %v", err)
	}
	for address, want := range map[string]bool{"https://x": true, "http://127.0.0.1:9/": true, "http://localhost:3": true, "http://[::1]:3": true, "http://10.0.0.1": false} {
		if Secure(address) != want {
			t.Errorf("Secure(%s) != %v", address, want)
		}
	}
}

func TestBridgeSchema(t *testing.T) {
	raw, err := BridgeSchema(ticketSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	_ = json.Unmarshal(raw, &schema)
	query := schema["properties"].(map[string]any)["query"].(map[string]any)
	detail := query["properties"].(map[string]any)["detail"].(map[string]any)
	if !reflect.DeepEqual(detail["enum"], []any{"short", "full"}) || !reflect.DeepEqual(query["required"], []any{"id"}) || schema["$defs"] != nil {
		t.Fatalf("expanded %s", raw)
	}
	raw, err = BridgeSchema(json.RawMessage(`{"type":"object","properties":{"mode":{"const":"x","description":"d"}}}`))
	if err != nil || !strings.Contains(string(raw), `"enum":["x"]`) {
		t.Fatalf("const %s %v", raw, err)
	}
	for input, want := range map[string]string{
		`{"type":"array"}`: "参数的根类型须为对象",
		`{"type":"object","properties":{"a":{"anyOf":[{"type":"string"}]}}}`:                                                                "当前 CLI 桥无法完整表示参数约束 anyOf",
		`{"type":"object","properties":{"a":{"$ref":"https://x/y"}}}`:                                                                       "无法展开外部或递归参数引用",
		`{"type":"object","$defs":{"n":{"type":"object","properties":{"n":{"$ref":"#/$defs/n"}}}},"properties":{"a":{"$ref":"#/$defs/n"}}}`: "无法展开外部或递归参数引用",
		`{"type":"object","properties":{"a":{"$ref":"#/$defs/n","minLength":1}}}`:                                                           "无法完整展开带附加约束的参数引用",
		`{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}}}`:                                                                   "参数引用不存在",
		`{"type":"object","properties":{"a":{"const":1,"enum":[1]}}}`:                                                                       "无法完整表示同时使用 const 和 enum 的参数",
	} {
		if _, err := BridgeSchema(json.RawMessage(input)); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", input, err, want)
		}
	}
}

func TestPublicToolName(t *testing.T) {
	if got := PublicToolName("tickets", "read"); got != "mcp__tickets__read" {
		t.Fatal(got)
	}
	a, b := PublicToolName("s", "a.b"), PublicToolName("s", "a_b")
	if a == b || !strings.HasPrefix(a, "mcp__s__a_b_") || len(a) != len("mcp__s__a_b_")+12 {
		t.Fatalf("%s %s", a, b)
	}
	long := PublicToolName("server", strings.Repeat("x", 80))
	if len(long) != 64 {
		t.Fatalf("%d %s", len(long), long)
	}
}

func TestContentProjection(t *testing.T) {
	content := []json.RawMessage{json.RawMessage(`{"type":"text","text":"a"}`), json.RawMessage(`{"type":"image","mimeType":"image/png","data":"AAAA"}`),
		json.RawMessage(`{"type":"audio","mimeType":"audio/wav"}`), json.RawMessage(`{"type":"resource"}`), json.RawMessage(`"x"`), json.RawMessage(`{"type":"other"}`)}
	text := ResultText(content, "t")
	for _, want := range []string{"a\n[image unavailable: image/png;", "[audio result unsupported: audio/wav;", "[embedded resource unsupported;",
		"[unsupported MCP content block: expected an object]", "[unsupported MCP content type: other]"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	if ResultText(nil, "t") != "(t returned no model-visible content)" {
		t.Fatal(ResultText(nil, "t"))
	}
	if got := ResourceText("s", json.RawMessage(`{"contents":[{"uri":"u","blob":"AAAA"}]}`)); got !=
		`MCP server: s`+"\n"+`{"contents":[{"blob":"[binary resource: 4 base64 characters; available to programmatic callers]","uri":"u"}]}` {
		t.Fatal(got)
	}
}

func TestCatalogAndIDs(t *testing.T) {
	catalog := Catalog("client-1")
	if len(catalog) < 30 || catalog[0].ID != "github" || catalog[0].Auth.Client.ID != "client-1" || catalog[0].RemoteURL() == "" {
		t.Fatalf("catalog %+v", catalog[0])
	}
	if TokenSecret("github") != "GITHUB_TOKEN" || TokenSecret("my-app") != "CONNECTOR_MY_APP_TOKEN" || EnvSecret("x", "api key") != "CONNECTOR_X_API_KEY" {
		t.Fatal("secret names")
	}
	for name, want := range map[string]string{"tickets": "tickets", "GitHub": "github-x", "Notion": "notion-x", "9 Lives!": "c-9-lives", "": "custom"} {
		if got := CustomID(name, map[string]bool{}, catalog); got != want {
			t.Errorf("CustomID(%q) = %q, want %q", name, got, want)
		}
	}
	if got := CustomID("tickets", map[string]bool{"tickets": true}, catalog); !strings.HasPrefix(got, "tickets-") || len(got) != len("tickets-")+4 {
		t.Errorf("taken id %q", got)
	}
}

// fakeAuth is an MCP server behind OAuth on loopback: protected-resource
// metadata, an authorization server with dynamic registration, and the token
// endpoint.
type fakeAuth struct {
	server   *httptest.Server
	mu       sync.Mutex
	register int
	codes    map[string]string // code → verifier challenge
	tokens   []url.Values
	refused  bool
}

func newFakeAuth(t *testing.T) *fakeAuth {
	f := &fakeAuth{codes: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.server.URL+`/.well-known/oauth-protected-resource/mcp", scope="tickets.read"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"resource": f.server.URL + "/mcp", "authorization_servers": []string{f.server.URL + "/auth"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/auth", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": f.server.URL + "/auth", "authorization_endpoint": f.server.URL + "/auth/authorize",
			"token_endpoint": f.server.URL + "/auth/token", "registration_endpoint": f.server.URL + "/auth/register",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}})
	})
	mux.HandleFunc("/auth/register", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.register++
		refused := f.refused
		f.mu.Unlock()
		if refused {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "dcr-client", "redirect_uris": body["redirect_uris"]})
	})
	mux.HandleFunc("/auth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.tokens = append(f.tokens, r.PostForm)
		f.mu.Unlock()
		if r.PostForm.Get("refresh_token") == "revoked" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-" + r.PostForm.Get("grant_type"), "refresh_token": "refresh-1",
			"expires_in": 3600, "token_type": "Bearer"})
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func TestOAuthBrowserFlow(t *testing.T) {
	f := newFakeAuth(t)
	o := &OAuth{AllowLoopback: true}
	ctx := context.Background()
	if _, err := (&OAuth{}).Discover(ctx, f.server.URL+"/mcp"); err == nil || err.Error() != "Connector addresses must start with https://" {
		t.Fatalf("plain http discovery: %v", err)
	}
	d, err := o.Discover(ctx, f.server.URL+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if d.AuthorizationServerURL != f.server.URL+"/auth" || d.Metadata == nil || d.Scope != "tickets.read" || d.Resource != f.server.URL+"/mcp" {
		t.Fatalf("discovery %+v", d)
	}
	var persisted StoredClient
	client, via, ok, err := o.ResolveClient(ctx, "", d, "http://127.0.0.1:1/callback", false, nil, func(c StoredClient) error { persisted = c; return nil })
	if err != nil || !ok || via != "dcr" || client.ID != "dcr-client" || persisted.ClientID != "dcr-client" {
		t.Fatalf("client %+v %s %v %v", client, via, ok, err)
	}
	// The saved client is used again; a catalog client wins.
	if _, via, _, _ := o.ResolveClient(ctx, "", d, "http://127.0.0.1:1/callback", false, &persisted, nil); via != "dcr" || f.register != 1 {
		t.Fatalf("stored client not reused: %s %d", via, f.register)
	}
	if info, via, _, _ := o.ResolveClient(ctx, "catalog-id", d, "x", false, nil, nil); via != "catalog" || info.ID != "catalog-id" {
		t.Fatal("catalog client")
	}
	address, verifier, err := BeginBrowser(d, client, "http://127.0.0.1:1/callback", "state-1")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(address)
	query := parsed.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("state") != "state-1" || query.Get("resource") != d.Resource ||
		query.Get("client_id") != "dcr-client" || len(verifier) != 43 || query.Get("scope") != "tickets.read" {
		t.Fatalf("authorization address %s", address)
	}
	if _, err := o.Exchange(ctx, d, client, "code-1", verifier, "http://127.0.0.1:1/callback", "https://evil"); err == nil {
		t.Fatal("an answer from another issuer was taken")
	}
	tokens, err := o.Exchange(ctx, d, client, "code-1", verifier, "http://127.0.0.1:1/callback", "")
	if err != nil || tokens.AccessToken != "access-authorization_code" || tokens.RefreshToken != "refresh-1" {
		t.Fatalf("tokens %+v %v", tokens, err)
	}
	sent := f.tokens[len(f.tokens)-1]
	if sent.Get("code_verifier") != verifier || sent.Get("client_id") != "dcr-client" || sent.Get("resource") != d.Resource {
		t.Fatalf("token request %v", sent)
	}
	refreshed, err := o.Refresh(ctx, o.Rediscover(ctx, Discovery{AuthorizationServerURL: d.AuthorizationServerURL, Resource: d.Resource}), client, "refresh-0")
	if err != nil || refreshed.AccessToken != "access-refresh_token" {
		t.Fatalf("refresh %+v %v", refreshed, err)
	}
	if _, err := o.Refresh(ctx, d, client, "revoked"); !InvalidGrant(err) {
		t.Fatalf("revoked refresh: %v", err)
	}
	// A server that refuses registration leaves the row asking for a client ID.
	f.mu.Lock()
	f.refused = true
	f.mu.Unlock()
	if _, _, ok, err := o.ResolveClient(ctx, "", d, "http://127.0.0.1:2/callback", false, nil, nil); ok || err != nil {
		t.Fatalf("refused registration: %v %v", ok, err)
	}
}

func TestDeviceFlow(t *testing.T) {
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/code":
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dev", "user_code": "ABCD-1234", "verification_uri": "https://example.test/device", "interval": 1, "expires_in": 60})
		case "/token":
			polls++
			if polls == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "gho_x"})
		}
	}))
	defer server.Close()
	o := &OAuth{}
	endpoints := DeviceEndpoints{DeviceCode: server.URL + "/code", AccessToken: server.URL + "/token"}
	device, err := o.DeviceBegin(context.Background(), "client", "repo", endpoints)
	if err != nil || device.UserCode != "ABCD-1234" || device.Interval != 1 {
		t.Fatalf("%+v %v", device, err)
	}
	if state, _, _ := o.DevicePoll(context.Background(), "client", device, endpoints); state != "pending" {
		t.Fatal(state)
	}
	if state, token, _ := o.DevicePoll(context.Background(), "client", device, endpoints); state != "done" || token != "gho_x" {
		t.Fatal(state, token)
	}
}

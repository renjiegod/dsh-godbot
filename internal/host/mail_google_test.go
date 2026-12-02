package host

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	googleFixtureAccess  = "fixture-mail-access"
	googleFixtureRefresh = "fixture-mail-refresh"
	googleFixtureNew     = "fixture-mail-rotated"
)

type googleMailFixture struct {
	server          *httptest.Server
	challenges      sync.Map
	badAddress      atomic.Bool
	denyGmail       atomic.Bool
	rejectGrant     atomic.Bool
	blockExchange   atomic.Bool
	legacyGrant     atomic.Bool
	legacyAccess    atomic.Bool
	profileMismatch atomic.Bool
	profiles        atomic.Int64
	exchanges       atomic.Int64
	refreshes       atomic.Int64
	writes          atomic.Int64
	exchangeStarted chan struct{}
	releaseExchange chan struct{}
}

func fakeGoogleMail(t *testing.T) (*Runtime, *googleMailFixture, string) {
	t.Helper()
	r, dir := openConnectorRuntime(t)
	f := startGoogleMailFixture(t)
	f.attach(r)
	return r, f, dir
}

func startGoogleMailFixture(t *testing.T) *googleMailFixture {
	t.Helper()
	f := &googleMailFixture{exchangeStarted: make(chan struct{}, 1), releaseExchange: make(chan struct{})}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(req.URL.Path, "/gmail") && req.Method != http.MethodGet {
			f.writes.Add(1)
			http.NotFound(w, req)
			return
		}
		switch req.URL.Path {
		case "/token":
			if req.Method != http.MethodPost || req.ParseForm() != nil ||
				req.PostForm.Get("client_id") != "fixture-app-id" || req.PostForm.Get("client_secret") != "fixture-app-secret" {
				http.Error(w, "unexpected token request", 400)
				return
			}
			switch req.PostForm.Get("grant_type") {
			case "authorization_code":
				f.exchanges.Add(1)
				if f.blockExchange.Load() {
					f.exchangeStarted <- struct{}{}
					select {
					case <-f.releaseExchange:
					case <-req.Context().Done():
						return
					}
				}
				challenge, found := f.challenges.LoadAndDelete(req.PostForm.Get("code"))
				hash := sha256.Sum256([]byte(req.PostForm.Get("code_verifier")))
				if !found || challenge != base64.RawURLEncoding.EncodeToString(hash[:]) ||
					!strings.HasPrefix(req.PostForm.Get("redirect_uri"), "http://127.0.0.1:") {
					http.Error(w, "invalid code fixture", 400)
					return
				}
				_ = json.NewEncoder(w).Encode(connectors.Tokens{AccessToken: googleFixtureAccess, RefreshToken: googleFixtureRefresh,
					TokenType: "Bearer", Scope: gmailReadScope})
			case "refresh_token":
				f.refreshes.Add(1)
				if req.PostForm.Has("scope") {
					http.Error(w, "unexpected grant scope request", 400)
					return
				}
				if f.rejectGrant.Load() || req.PostForm.Get("refresh_token") != googleFixtureRefresh {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"PRIVATE FIXTURE ERROR"}`)
					return
				}
				tokens := connectors.Tokens{AccessToken: googleFixtureNew, TokenType: "Bearer"}
				if f.legacyGrant.Load() {
					tokens.Scope = gmailModifyScope
					tokens.RefreshToken = "fixture-mail-rotated-refresh"
				}
				_ = json.NewEncoder(w).Encode(tokens)
			default:
				http.Error(w, "unexpected token request", 400)
			}
		case "/user":
			if req.Header.Get("Authorization") != "Bearer "+googleFixtureAccess {
				http.Error(w, "unexpected user credentials", http.StatusUnauthorized)
				return
			}
			email := testMailAddress
			if f.badAddress.Load() {
				email = "different@example.test"
			}
			_ = json.NewEncoder(w).Encode(object{"email": email, "email_verified": true})
		case "/gmail/profile":
			f.profiles.Add(1)
			if f.denyGmail.Load() {
				http.Error(w, "unexpected gmail credentials", http.StatusForbidden)
				return
			}
			auth := req.Header.Get("Authorization")
			if auth != "Bearer "+googleFixtureNew && (auth != "Bearer "+googleFixtureAccess || (f.legacyGrant.Load() && !f.legacyAccess.Load())) {
				http.Error(w, "unexpected gmail credentials", http.StatusUnauthorized)
				return
			}
			address := testMailAddress
			if f.profileMismatch.Load() {
				address = "another-mailbox@example.test"
			}
			_ = json.NewEncoder(w).Encode(object{"emailAddress": address})
		case "/gmail/messages":
			if auth := req.Header.Get("Authorization"); auth != "Bearer "+googleFixtureNew &&
				(auth != "Bearer "+googleFixtureAccess || !f.legacyAccess.Load()) {
				http.Error(w, "refresh required", http.StatusUnauthorized)
				return
			}
			if req.URL.Query().Get("maxResults") != "20" || !strings.Contains(req.URL.Query().Get("q"), "in:inbox") {
				http.Error(w, "expected scoped search filters", 400)
				return
			}
			_, _ = io.WriteString(w, `{"messages":[{"id":"18deadbeef"}]}`)
		case "/gmail/messages/18deadbeef":
			if auth := req.Header.Get("Authorization"); auth != "Bearer "+googleFixtureNew &&
				(auth != "Bearer "+googleFixtureAccess || !f.legacyAccess.Load()) {
				http.Error(w, "refresh required", http.StatusUnauthorized)
				return
			}
			if got := req.URL.Query().Get("format"); got != "metadata" && got != "full" {
				http.Error(w, "expected GET format", 400)
				return
			}
			_, _ = io.WriteString(w, `{"id":"18deadbeef","labelIds":["INBOX","UNREAD","STARRED"],"payload":{"mimeType":"multipart/mixed","headers":[{"name":"Subject","value":"Synthetic Gmail subject"}],"parts":[{"mimeType":"text/plain","body":{"data":"c3ludGhldGljIGJvZHk"}},{"filename":"fixture.txt","body":{"size":7}}]}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *googleMailFixture) attach(r *Runtime) {
	g := r.connectors.mailGoogle
	g.client = connectors.ClientInfo{ID: "fixture-app-id", Secret: "fixture-app-secret"}
	g.discovery.AuthorizationServerURL = f.server.URL
	metadata := g.discovery.Metadata
	metadata.Issuer, metadata.AuthorizationEndpoint, metadata.TokenEndpoint = f.server.URL, f.server.URL+"/authorize", f.server.URL+"/token"
	g.userInfo, g.gmail = f.server.URL+"/user", f.server.URL+"/gmail"
}

func mailGoogleWrite(t *testing.T, r *Runtime, caller team.Caller, endpoint string, body object) team.Reply {
	t.Helper()
	got, handled := r.Write(t.Context(), caller, endpoint, body)
	if !handled {
		t.Fatalf("%s not routed", endpoint)
	}
	return got
}

func googleAuthorization(t *testing.T, r *Runtime, f *googleMailFixture, address, code string) (string, url.Values) {
	t.Helper()
	reply := mailGoogleWrite(t, r, team.BrowserOwner, "mail-account-add", object{"google": true, "address": address})
	if !reply.OK {
		t.Fatalf("could not open sign-in: %+v", reply.Error)
	}
	var view struct {
		Pending []struct{ URL string }
	}
	if err := json.Unmarshal(mustJSON(*reply.Value), &view); err != nil || len(view.Pending) != 1 {
		t.Fatal("owner response has no OAuth URL")
	}
	auth, err := url.Parse(view.Pending[0].URL)
	if err != nil || auth.Scheme+"://"+auth.Host != f.server.URL {
		t.Fatal("the test may not contact an external provider")
	}
	q := auth.Query()
	if q.Get("response_type") != "code" || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" ||
		q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("login_hint") != address ||
		!strings.Contains(q.Get("scope"), gmailReadScope) || strings.Contains(q.Get("scope"), "gmail.modify") {
		t.Fatal("OAuth URL is missing the required consent and state parameters")
	}
	f.challenges.Store(code, q.Get("code_challenge"))
	callback := q.Get("redirect_uri")
	if !strings.HasPrefix(callback, "http://127.0.0.1:") {
		t.Fatal("callback must be loopback only")
	}
	return callback, url.Values{"state": {q.Get("state")}, "code": {code}, "iss": {f.server.URL}}
}

func TestMailGoogleOwnerSignInSearchReadAndRefresh(t *testing.T) {
	r, f, home := fakeGoogleMail(t)
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	service := team.NewService(team.NewRepository(r.home, root), team.Config{Writer: r})
	const origin = "http://127.0.0.1:34567"
	browser, login, err := httpapi.New("127.0.0.1:34567", service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	post := func(cookie *http.Cookie, endpoint string, body object) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, origin+"/api/godbot/team",
			strings.NewReader(string(mustJSON(object{"endpoint": endpoint, "payload": body}))))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		browser.ServeHTTP(w, req)
		return w
	}
	if w := post(nil, "mail-sign-in-code", object{"input": "untrusted"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous Google sign-in received %d", w.Code)
	}
	auth := httptest.NewRecorder()
	browser.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatal("browser owner could not authenticate")
	}
	result := post(cookies[0], "mail-sign-in-code", object{"input": "no-attempt"})
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "No Google sign-in is waiting") {
		t.Fatal("the authenticated browser could not reach mail-sign-in-code")
	}
	for _, caller := range []team.Caller{team.PhoneOwner, team.RemotePeer} {
		for _, endpoint := range []string{"mail-account-add", "mail-sign-in-code"} {
			result := mailGoogleWrite(t, r, caller, endpoint, object{"google": true})
			if result.Error == nil || result.Error.Code != "bot/forbidden" {
				t.Fatalf("caller %d could reach %s", caller, endpoint)
			}
		}
	}
	callback, answer := googleAuthorization(t, r, f, testMailAddress, "first-fixture-code")
	mailState := obj(r.connectors.view()["mail"])
	if mailState["pending"] != nil {
		t.Fatal("the shared live state would disclose the owner's OAuth URL")
	}
	foreign := url.Values{"state": {"wrong"}, "code": {"untrusted"}}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": callback + "?" + foreign.Encode()}); got.OK {
		t.Fatal("foreign state was accepted")
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": callback + "?" + answer.Encode(), "address": "other@example.test"}); got.OK {
		t.Fatal("foreign address claimed the attempt")
	}
	if f.exchanges.Load() != 0 {
		t.Fatal("invalid attempts reached the token endpoint")
	}
	resp, err := f.server.Client().Get(callback + "?" + answer.Encode())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "Signed in.") || strings.Contains(string(raw), googleFixtureAccess) {
		t.Fatalf("browser callback = %d %q", resp.StatusCode, raw)
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": "first-fixture-code"}); got.OK || f.exchanges.Load() != 1 {
		t.Fatal("the consumed OAuth answer was replayed")
	}
	accounts := configuredMail(r.connectors.saved())
	if len(accounts) != 1 || accounts[0].Address != testMailAddress || accounts[0].Auth != "google" || accounts[0].GoogleRevision == "" {
		t.Fatal("verified mailbox was not durably configured")
	}
	accessName, refreshName := mailGoogleSecretNames(accounts[0])
	if value, _, err := r.cfg.Vault.Get(accessName); err != nil || value != googleFixtureAccess {
		t.Fatal("token was not committed to the vault")
	}
	if err := r.home.Read(t.Context(), func(tx *store.ReadTx) error {
		fields, err := tx.Team()
		if strings.Contains(string(fields["connectors"]), googleFixtureAccess) || strings.Contains(string(fields["connectors"]), googleFixtureRefresh) {
			t.Fatal("token leaked into the connector row")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bot, err := r.createBot(t.Context(), botOptions{name: "Gmail fixture reader"})
	if err != nil {
		t.Fatal(err)
	}
	botID := str(bot["id"])
	sessionID := (teamView{r}).ChatOf(botID)
	set, err := r.connectors.Connector(t.Context(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range set.Tools {
		names[tool.Definition().Name] = true
	}
	if !names[mailSearchName] || !names[mailReadName] || names[mailDraftName] || names[mailSendName] {
		t.Fatalf("unexpected Gmail-only capabilities: %v", names)
	}
	checkedSearch, err := r.connectors.mailSearch(t.Context(), agent.ToolCall{SessionID: sessionID, Arguments: mustJSON(object{})})
	if err != nil || !strings.Contains(string(mustJSON(checkedSearch)), "Synthetic Gmail subject") || f.refreshes.Load() != 1 {
		t.Fatalf("Gmail search or token refresh failed: %v %v", checkedSearch, err)
	}
	checkedRead, err := r.connectors.mailRead(t.Context(), agent.ToolCall{SessionID: sessionID, Arguments: mustJSON(object{"uid": "18deadbeef"})})
	if err != nil || !strings.Contains(string(mustJSON(checkedRead)), "synthetic body") || !strings.Contains(string(mustJSON(checkedRead)), "fixture.txt") {
		t.Fatalf("Gmail read failed: %v %v", checkedRead, err)
	}
	if f.refreshes.Load() != 1 || f.writes.Load() != 0 {
		t.Fatal("read access used an extra refresh or a write")
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "connector-set", object{"id": "mail", "offFor": []any{botID}}); !got.OK {
		t.Fatalf("could not disable Gmail for the fixture Bot: %+v", got.Error)
	}
	if _, err := r.connectors.mailRead(t.Context(), agent.ToolCall{SessionID: sessionID, Arguments: mustJSON(object{"uid": "18deadbeef"})}); err == nil {
		t.Fatal("disabled Bot used the mailbox")
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-account-remove", object{"id": accounts[0].ID}); !got.OK {
		t.Fatal("could not remove the Google mailbox")
	}
	items, err := r.cfg.Vault.GetMany([]string{accessName, refreshName})
	if err != nil || len(items) != 0 {
		t.Fatal("removing the mailbox left the active credentials")
	}
}

func TestMailGoogleForeignAccountAndFailedReauthorizationPreserveCommittedCredentials(t *testing.T) {
	r, f, _ := fakeGoogleMail(t)
	f.badAddress.Store(true)
	_, _ = googleAuthorization(t, r, f, testMailAddress, "foreign-account")
	if result := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": "foreign-account"}); result.OK ||
		len(configuredMail(r.connectors.saved())) != 0 {
		t.Fatal("a different Google identity was committed")
	}
	f.badAddress.Store(false)
	_, _ = googleAuthorization(t, r, f, testMailAddress, "correct-account")
	if result := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": "correct-account"}); !result.OK {
		t.Fatalf("owner code sign-in failed: %+v", result.Error)
	}
	accounts := configuredMail(r.connectors.saved())
	if len(accounts) != 1 {
		t.Fatal("missing mailbox")
	}
	f.denyGmail.Store(true)
	callback, answer := googleAuthorization(t, r, f, testMailAddress, "gmail-denied")
	input := fmt.Sprintf("%s?%s", callback, answer.Encode())
	if result := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": input}); result.OK {
		t.Fatal("an account without working Gmail profile access replaced the old row")
	}
	got := configuredMail(r.connectors.saved())
	if len(got) != 1 || got[0] != accounts[0] {
		t.Fatal("the failed authorization did not preserve the exact committed account row")
	}
	access, refresh, ok := r.connectors.mailGoogleCredentials(got[0])
	if !ok || access != googleFixtureAccess || refresh != googleFixtureRefresh {
		t.Fatal("failed reauthorization disturbed the old vault credentials")
	}
	f.rejectGrant.Store(true)
	if _, err := r.connectors.refreshMailGoogle(t.Context(), got[0], access); err == nil {
		t.Fatal("a rejected refresh became usable")
	}
	updated := configuredMail(r.connectors.saved())
	if len(updated) != 1 || updated[0].Error != "Sign in again" {
		t.Fatal("invalid refresh grant was not recorded as requiring new sign-in")
	}
}

func TestMailGoogleOnlyOneCallerCanExchangeTheCode(t *testing.T) {
	r, f, _ := fakeGoogleMail(t)
	f.blockExchange.Store(true)
	release := sync.OnceFunc(func() { close(f.releaseExchange) })
	defer release()
	callback, answer := googleAuthorization(t, r, f, testMailAddress, "first-fixture-code")
	type finished struct {
		status int
		err    error
	}
	done := make(chan finished, 1)
	go func() {
		resp, err := f.server.Client().Get(callback + "?" + answer.Encode())
		if err != nil {
			done <- finished{err: err}
			return
		}
		_ = resp.Body.Close()
		done <- finished{status: resp.StatusCode}
	}()
	select {
	case <-f.exchangeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("the callback did not claim the attempt")
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-sign-in-code", object{"input": "first-fixture-code"}); got.OK {
		t.Fatal("a concurrent owner response reused the attempt")
	}
	if got := mailGoogleWrite(t, r, team.BrowserOwner, "mail-account-add", object{"google": true}); got.OK {
		t.Fatal("a new account attempt replaced an in-progress exchange")
	}
	release()
	select {
	case result := <-done:
		if result.status != 200 || result.err != nil || f.exchanges.Load() != 1 {
			t.Fatalf("callback failed or token exchange ran twice: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the claimed callback did not finish")
	}
}

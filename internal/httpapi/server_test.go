package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/team"
)

type testBackend struct{}

func (testBackend) Call(_ context.Context, caller team.Caller, req team.Request) team.Reply {
	if caller != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Wrong principal")
	}
	return team.Success(req.Endpoint)
}
func (testBackend) RPC(_ context.Context, method string, _ json.RawMessage) team.Reply {
	return team.Success(method)
}
func (testBackend) FeedHello(context.Context) (team.FeedCursor, error) {
	return team.FeedCursor{Revision: 31, API: 1, Boot: "boot-id", Seq: 7}, nil
}

func authServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, login, err := New("127.0.0.1:32751", testBackend{}, NewHub())
	if err != nil {
		t.Fatal(err)
	}
	return s, login
}

func TestOneTimeLoginAndOrigin(t *testing.T) {
	s, login := authServer(t)
	request := func(method, path, origin string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if status := request("GET", s.origin+"/api/godbot/session", "", nil, "").Code; status != 401 {
		t.Fatalf("missing session status = %d", status)
	}
	if status := request("GET", strings.Replace(login, s.address, "different.example", 1), "", nil, "").Code; status != 403 {
		t.Fatalf("foreign host status = %d", status)
	}
	if status := request("HEAD", login, "", nil, "").Code; status != 405 {
		t.Fatalf("HEAD login status = %d", status)
	}
	accepted := request("GET", login, "", nil, "")
	if accepted.Code != 303 || accepted.Header().Get("Location") != "/" ||
		accepted.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("login failed: %d %v", accepted.Code, accepted.Header())
	}
	cookies := accepted.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode ||
		cookies[0].Path != "/" || cookies[0].Domain != "" {
		t.Fatal("incorrect session cookie attributes")
	}
	cookie := cookies[0]
	if status := request("GET", login, "", nil, "").Code; status != 401 {
		t.Fatalf("reused token status = %d", status)
	}
	if status := request("GET", s.origin+"/api/godbot/session", "", cookie, "").Code; status != 204 {
		t.Fatalf("authenticated session status = %d", status)
	}
	for _, origin := range []string{"", "null", "http://other.test", s.origin + "/path"} {
		if status := request("POST", s.origin+teamPath, origin, cookie, `{"endpoint":"state"}`).Code; status != 403 {
			t.Fatalf("origin %q status = %d", origin, status)
		}
	}
	for _, test := range []struct {
		path, body, want string
	}{
		{teamPath, `{"endpoint":"state","payload":{}}`, `{"ok":true,"value":"state"}`},
		{rpcPath + "godbot/snapshot", `{}`, `{"ok":true,"value":"godbot/snapshot"}`},
		// The plugin's own methods also answer where the DSH shell calls them.
		{"/api/godbot/terminalOpen", `{"args":{"request":{}}}`, `{"ok":true,"value":"godbot/terminalOpen"}`},
		{"/api/godbot/dispatch", `{"request":{}}`, `{"ok":true,"value":"godbot/dispatch"}`},
	} {
		got := request("POST", s.origin+test.path, s.origin, cookie, test.body)
		if got.Code != 200 || strings.TrimSpace(got.Body.String()) != test.want {
			t.Fatalf("%s: %d %s", test.path, got.Code, got.Body.String())
		}
	}
	if got := request("POST", s.origin+"/api/godbot/session/x", s.origin, cookie, `{}`); got.Code != 404 {
		t.Fatalf("an unknown path status = %d", got.Code)
	}
	if got := request("POST", s.origin+"/api/godbot/state", s.origin, cookie, `{}`); got.Code != 404 {
		t.Fatalf("a method the plugin does not have = %d", got.Code)
	}
	if got := request("POST", s.origin+teamPath, s.origin, cookie, `{"endpoint":"state"}{}`); got.Code != 400 {
		t.Fatalf("trailing JSON status = %d", got.Code)
	}
	if got := request("GET", s.origin+"/login", "", nil, ""); got.Code != 200 || !strings.Contains(got.Body.String(), "<title>Godbot") {
		t.Fatalf("embedded entry status = %d", got.Code)
	}
}

func TestConcurrentLogin(t *testing.T) {
	s, login := authServer(t)
	var wg sync.WaitGroup
	var accepted atomic.Int64
	for range 12 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest("GET", login, nil))
			if w.Code == http.StatusSeeOther {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted %d exchanges for one link", accepted.Load())
	}
}

func TestRealSSEConnection(t *testing.T) {
	listen, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h, login, err := New(listen.Addr().String(), testBackend{}, NewHub())
	if err != nil {
		listen.Close()
		t.Fatal(err)
	}
	server := &http.Server{Handler: h}
	t.Cleanup(func() { server.Close() })
	go func() { _ = server.Serve(listen) }()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Jar: jar}
	redeem, err := client.Get(login)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, redeem.Body)
	redeem.Body.Close()
	response, err := client.Get(h.origin + feedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	frame := func(reader *bufio.Reader) string {
		t.Helper()
		var out strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			out.WriteString(line)
			if line == "\n" {
				return out.String()
			}
		}
	}
	if response.StatusCode != 200 || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected feed response: %d", response.StatusCode)
	}
	reader := bufio.NewReader(response.Body)
	helloFrame := "event: hello\ndata: {\"revision\":31,\"api\":1,\"boot\":\"boot-id\",\"seq\":7}\n\n"
	if got := frame(reader); got != helloFrame {
		t.Fatalf("wrong hello: %s", got)
	}
	web, err := client.Get(h.origin + feedPath + "?view=standalone")
	if err != nil {
		t.Fatal(err)
	}
	defer web.Body.Close()
	webReader := bufio.NewReader(web.Body)
	if got := frame(webReader); got != helloFrame {
		t.Fatalf("wrong standalone hello: %s", got)
	}
	phone, _, stopPhone := h.Events().Subscribe()
	defer stopPhone()
	if err := h.Events().Publish("turn-end", map[string]string{"sessionId": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Events().Publish("revision", map[string]int{"revision": 32}); err != nil {
		t.Fatal(err)
	}
	if got := frame(reader); got != "event: revision\ndata: {\"revision\":32}\n\n" {
		t.Fatalf("wrong revision: %s", got)
	}
	if got := frame(webReader); got != "event: turn-end\ndata: {\"sessionId\":\"fixture\"}\n\n" {
		t.Fatalf("wrong standalone turn end: %s", got)
	}
	if got := <-phone; got.Name != "revision" {
		t.Fatalf("unexpected paired client event: %s", got.Name)
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	h := NewHub()
	_, done, stop := h.Subscribe()
	defer stop()
	for i := range maxQueued + 1 {
		if err := h.Publish("notice", i); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	default:
		t.Fatal("slow client retained after overflow")
	}
}

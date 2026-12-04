package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
)

func TestManagedOpenWaitsForReadyAndKeepsLoginPrivate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GODBOT_HOME", home)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const version = "1.2.3"
	started := make(chan string, 1)
	allowReady := make(chan struct{})
	var logs bytes.Buffer
	worker := make(chan error, 1)
	go func() {
		worker <- runHTTP(ctx, serveConfig{
			home: home, listen: "127.0.0.1:0", noOpen: true,
			managedReady: func(ctx context.Context, address, _ string) error {
				started <- "http://" + address + "/"
				select {
				case <-allowReady:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}, nil, httpapi.NewHub(), &logs, slog.New(slog.DiscardHandler), version)
	}()
	var origin string
	select {
	case origin = <-started:
	case err := <-worker:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach readiness check")
	}
	blocked, stopWaiting := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stopWaiting()
	if reply, err := readOwnerControl(blocked, home, ownerStatus); err == nil {
		t.Fatalf("worker returned readiness too early: %+v", reply)
	}
	close(allowReady)
	open := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := openMain(args, version, &out, &stderr); code != 0 {
			t.Fatalf("open %v returned %d: %s", args, code, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}
	if got := open("--wait", "--no-open"); got != origin {
		t.Fatalf("headless status returned %q, wanted %q", got, origin)
	}
	ready, err := readOwnerControl(ctx, home, ownerStatus)
	if err != nil || ready.BuildID != buildID(version) || ready.Version != version || ready.LoginURL != "" {
		t.Fatal("readiness did not identify the worker without a credential")
	}
	path, err := ownerControlPath(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwnerControlPath(filepath.Dir(path), os.ModeDir|0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkOwnerControlPath(path, os.ModeSocket|0o600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	get := func(url string, cookie *http.Cookie, want int) []*http.Cookie {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal("create browser request:", err)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal("browser request failed")
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("browser returned %d, want %d", response.StatusCode, want)
		}
		return response.Cookies()
	}
	link := open("--print-url")
	if !strings.HasPrefix(link, origin+"?token=") {
		t.Fatal("the login link does not target the worker")
	}
	if cookies := get(link, nil, http.StatusSeeOther); len(cookies) != 1 {
		t.Fatal("the first login did not issue a cookie")
	} else {
		get(link, nil, http.StatusUnauthorized)
		get(open("--print-url"), nil, http.StatusSeeOther)
		get(origin+"api/godbot/session", cookies[0], http.StatusNoContent)
	}
	handoff, err := readOwnerControl(ctx, home, ownerDesktop)
	if err != nil || handoff.BrowserPage == "" || handoff.LoginURL != "" {
		t.Fatal("desktop handoff did not return a private page path")
	}
	if filepath.Dir(handoff.BrowserPage) != filepath.Dir(path) {
		t.Fatal("desktop handoff was created outside the owner control directory")
	}
	if err := checkOwnerControlPath(handoff.BrowserPage, 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(handoff.BrowserPage)
	if err != nil || !strings.Contains(string(page), `name="referrer" content="no-referrer"`) {
		t.Fatal("desktop handoff did not disable the referrer")
	}
	_, redirect, found := strings.Cut(string(page), `content="0;url=`)
	redirect, _, _ = strings.Cut(redirect, `"`)
	if !found || !strings.HasPrefix(redirect, origin+"?token=") {
		t.Fatal("desktop handoff does not target its workbench")
	}
	get(redirect, nil, http.StatusSeeOther)
	cancel()
	select {
	case err := <-worker:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not drain")
	}
	if strings.Contains(logs.String(), "token=") || strings.TrimSpace(logs.String()) != "Godbot listening at "+origin {
		t.Fatal("managed startup output must contain only the nonsecret listener address")
	}
	if _, err := readOwnerControl(t.Context(), home, ownerLogin); err == nil {
		t.Fatal("stopped worker still issued a login")
	}
	if _, err := os.Stat(handoff.BrowserPage); !os.IsNotExist(err) {
		t.Fatal("private browser handoff survived worker shutdown")
	}
}

func TestOwnerControlRejectsAnInsecureDirectory(t *testing.T) {
	home := t.TempDir()
	path, err := ownerControlPath(home)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(dir) })
	if listener, err := listenOwnerControl(home); err == nil {
		listener.Close()
		t.Fatal("insecure owner control directory was accepted")
	}
}

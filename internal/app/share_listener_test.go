package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/store"
)

func TestShareListenerRoutes(t *testing.T) {
	t.Setenv("GODBOT_TEST", "1")
	t.Setenv("GODBOT_TEST_SHARE", "1")
	t.Setenv("GODBOT_UPDATE_CHECK", "0")
	for _, tc := range []struct {
		name, address, host string
		dedicated           bool
	}{
		{"dedicated IPv4", "127.0.0.1:0", "127.0.0.1", true},
		{"dedicated IPv6", "[::1]:0", "::1", true},
		{"automation fallback IPv6", "[::1]:0", "::1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--no-open", "--writable", "--automation-listen", tc.address}
			if tc.dedicated {
				args = append(args, "--share-listen", tc.address)
			}
			cfg, err := parseServe(args, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			h := newG2Host(t)
			h.startWithConfig(cfg)

			var invite struct{ ID, URL string }
			r := h.rpc("dispatch", map[string]any{"request": shareInviteRequest()}, &invite)
			if !r.OK || invite.ID == "" {
				t.Fatalf("owner invite failed: %+v", r.Error)
			}
			u, err := url.Parse(invite.URL)
			if err != nil || u.Scheme != "http" || u.Hostname() != tc.host || u.Port() == "" || u.Port() == "0" || u.Path != "/share/" {
				t.Fatal("invite did not point at the bound loopback share listener")
			}
			token, found := strings.CutPrefix(u.Fragment, "invite=")
			if !found || token == "" {
				t.Fatal("invite token missing")
			}
			base := u.Scheme + "://" + u.Host
			automation := h.automationGrant("inspect")
			sameListener := base == automation.url
			if sameListener != !tc.dedicated {
				t.Fatalf("invite and automation use the same listener: %v", sameListener)
			}

			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			person := &http.Client{Jar: jar, Timeout: 5 * time.Second}
			shareRequest(t, person, http.MethodGet, base+"/share/", http.StatusOK, shareRequestInput{})
			shareRequest(t, person, http.MethodGet, base+"/share/api/me", http.StatusUnauthorized, shareRequestInput{})
			ownerRequest, err := json.Marshal(map[string]any{"request": shareInviteRequest()})
			if err != nil {
				t.Fatal(err)
			}
			shareRequest(t, person, http.MethodPost, h.base+"/api/godbot/rpc/dispatch", http.StatusUnauthorized, shareRequestInput{origin: h.base, body: ownerRequest})

			ownerURL, err := url.Parse(h.base)
			if err != nil {
				t.Fatal(err)
			}
			ownerCookies := h.client.Jar.Cookies(ownerURL)
			if len(ownerCookies) == 0 {
				t.Fatal("owner session cookie missing")
			}
			shareRequest(t, person, http.MethodGet, base+"/share/api/me", http.StatusUnauthorized, shareRequestInput{cookies: ownerCookies})
			shareRequest(t, person, http.MethodGet, base+"/share/", http.StatusForbidden, shareRequestInput{host: "example.invalid"})
			shareRequest(t, person, http.MethodGet, h.base+"/share/", http.StatusNotFound, shareRequestInput{})
			if tc.dedicated {
				shareRequest(t, person, http.MethodGet, base+"/api/godbot/session", http.StatusNotFound, shareRequestInput{})
				shareRequest(t, person, http.MethodPost, base+"/api/godbot/rpc/dispatch", http.StatusNotFound, shareRequestInput{origin: base, cookies: ownerCookies, body: ownerRequest})
				shareRequest(t, person, http.MethodPost, base+"/runs", http.StatusNotFound, shareRequestInput{})
				shareRequest(t, person, http.MethodGet, automation.url+"/share/", http.StatusNotFound, shareRequestInput{})
			}

			input, err := json.Marshal(map[string]string{"invite": token})
			if err != nil {
				t.Fatal(err)
			}
			shareRequest(t, person, http.MethodPost, base+"/share/api/join", http.StatusForbidden, shareRequestInput{body: input})
			shareRequest(t, person, http.MethodPost, base+"/share/api/join", http.StatusForbidden, shareRequestInput{origin: h.base, body: input})
			shareRequest(t, person, http.MethodPost, base+"/share/api/join", http.StatusOK, shareRequestInput{origin: base, body: input})
			body := shareRequest(t, person, http.MethodGet, base+"/share/api/me", http.StatusOK, shareRequestInput{})
			var me struct {
				ID        string
				Name      string
				Resources []any
			}
			if err := json.Unmarshal(body, &me); err != nil || me.ID != invite.ID || me.Name != "Test guest" || me.Resources == nil || len(me.Resources) != 0 {
				t.Fatalf("invited person did not read an empty resource list: %+v (%v)", me, err)
			}
			shareRequest(t, person, http.MethodGet, base+"/share/api/resources/bot:bot-lead", http.StatusNotFound, shareRequestInput{})
			shareRequest(t, person, http.MethodPost, base+"/share/api/join", http.StatusUnauthorized, shareRequestInput{origin: base, body: input})
		})
	}
}

func TestShareListenerPublicOrigin(t *testing.T) {
	t.Setenv("GODBOT_TEST", "1")
	t.Setenv("GODBOT_TEST_SHARE", "1")
	t.Setenv("GODBOT_UPDATE_CHECK", "0")
	h := newG2Host(t)
	ctx := context.Background()
	data, err := store.OpenHome(ctx, h.home)
	if err != nil {
		t.Fatal(err)
	}
	err = data.Write(ctx, func(tx *store.WriteTx) error {
		return tx.PutModelConfig("godbot", json.RawMessage(`{"config":{"automation":{"publicUrl":"https://share.example.invalid:8443/"}}}`))
	})
	data.Close()
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := parseServe([]string{"--no-open", "--writable", "--share-listen", "127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	local := startShareFixture(h, cfg)
	const publicHost = "share.example.invalid:8443"
	const publicOrigin = "https://" + publicHost
	var invite struct{ URL string }
	r := h.rpc("dispatch", map[string]any{"request": shareInviteRequest()}, &invite)
	token, found := strings.CutPrefix(invite.URL, publicOrigin+"/share/#invite=")
	if !r.OK || !found || token == "" {
		t.Fatalf("invite did not use the configured HTTPS origin: %+v", r.Error)
	}
	input, err := json.Marshal(map[string]string{"invite": token})
	if err != nil {
		t.Fatal(err)
	}
	person := &http.Client{Timeout: 5 * time.Second}
	shareRequest(t, person, http.MethodGet, local+"/share/", http.StatusOK, shareRequestInput{})
	shareRequest(t, person, http.MethodGet, local+"/share/", http.StatusOK, shareRequestInput{host: publicHost})
	shareRequest(t, person, http.MethodPost, local+"/share/api/join", http.StatusForbidden, shareRequestInput{host: publicHost, origin: local, body: input})
	shareRequest(t, person, http.MethodPost, local+"/share/api/join", http.StatusOK, shareRequestInput{host: publicHost, origin: publicOrigin, body: input})
}

func TestShareListenerGateRequiresBothFlags(t *testing.T) {
	t.Setenv("GODBOT_UPDATE_CHECK", "0")
	for _, missing := range []string{"GODBOT_TEST", "GODBOT_TEST_SHARE"} {
		t.Run(missing, func(t *testing.T) {
			t.Setenv("GODBOT_TEST", "1")
			t.Setenv("GODBOT_TEST_SHARE", "1")
			t.Setenv(missing, "0")
			h := newG2Host(t)
			local := startShareFixture(h, serveConfig{listen: "127.0.0.1:0", shareListen: "127.0.0.1:0", noOpen: true, writable: true})
			if r := h.rpc("dispatch", map[string]any{"request": shareInviteRequest()}, nil); r.OK {
				t.Fatal("owner invited a person without both test flags")
			}
			automation := h.automationGrant("inspect")
			shareRequest(t, h.client, http.MethodGet, local+"/share/", http.StatusServiceUnavailable, shareRequestInput{})
			shareRequest(t, h.client, http.MethodGet, automation.url+"/share/", http.StatusServiceUnavailable, shareRequestInput{})
		})
	}
}

func startShareFixture(h *g2Host, cfg serveConfig) string {
	var address string
	cfg.configure = func(c *host.Config) {
		h.configure(c)
		address = c.ShareListener
	}
	h.startWithConfig(cfg)
	return "http://" + address
}

func shareInviteRequest() map[string]any {
	return map[string]any{"action": "automation.people.invite", "teamId": "godbot-workspace", "name": "Test guest"}
}

type shareRequestInput struct {
	host, origin string
	cookies      []*http.Cookie
	body         []byte
}

func shareRequest(t *testing.T, client *http.Client, method, target string, want int, input shareRequestInput) []byte {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader(input.body))
	if err != nil {
		t.Fatal(err)
	}
	if input.host != "" {
		req.Host = input.host
	}
	if input.origin != "" {
		req.Header.Set("Origin", input.origin)
	}
	if input.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, cookie := range input.cookies {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s %s: got %d, want %d", method, target, resp.StatusCode, want)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

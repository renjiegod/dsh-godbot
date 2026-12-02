package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/team"
)

type fixtureDesktopPermissions struct {
	testComputerService
	probes, requests, opens int
	last                    computer.DesktopPermission
}

func (p *fixtureDesktopPermissions) DesktopPermissionStatus(context.Context) (computer.NativeDesktopPermissions, error) {
	p.probes++
	return computer.NativeDesktopPermissions{Console: "unlocked", Accessibility: true}, nil
}

func (p *fixtureDesktopPermissions) DesktopRequestPermission(_ context.Context, permission computer.DesktopPermission) (bool, error) {
	p.requests++
	p.last = permission
	return false, nil
}

func (p *fixtureDesktopPermissions) DesktopOpenPermissionSettings(_ context.Context, permission computer.DesktopPermission) (bool, error) {
	p.opens++
	p.last = permission
	return true, nil
}

func TestComputerPermissionEndpointsRequireAuthenticatedProfileBrowser(t *testing.T) {
	provider := &fixtureDesktopPermissions{}
	r := &Runtime{cfg: Config{ComputerService: provider}}
	service := team.NewService(new(team.Repository), team.Config{Writer: r})
	const address = "127.0.0.1:34567"
	const origin = "http://" + address
	server, login, err := httpapi.New(address, service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	request := func(endpoint, callerOrigin, payload string, cookie *http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body := strings.NewReader(`{"endpoint":"` + endpoint + `","payload":` + payload + `}`)
		req := httptest.NewRequest(http.MethodPost, origin+"/api/godbot/team", body)
		req.Header.Set("Origin", callerOrigin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		server.ServeHTTP(w, req)
		return w
	}
	got := request("computer-permission", origin, `{"permission":"screenRecording"}`, nil)
	if got.Code != http.StatusUnauthorized || provider.requests != 0 {
		t.Fatalf("anonymous prompt: %d %s", got.Code, got.Body.String())
	}
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		for _, endpoint := range []string{"computer-permission", "computer-open-settings"} {
			got := service.Call(t.Context(), caller, team.Request{Endpoint: endpoint, Payload: json.RawMessage(`{"permission":"screenRecording"}`)})
			if got.OK || got.Error == nil || got.Error.Code != "bot/refused" || provider.requests+provider.opens != 0 {
				t.Fatalf("caller %d could change permissions: %+v", caller, got)
			}
		}
	}
	auth := httptest.NewRecorder()
	server.ServeHTTP(auth, httptest.NewRequest(http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("browser owner sign-in = %d", auth.Code)
	}
	got = request("computer-open-settings", "https://outside.example", "{}", cookies[0])
	if got.Code != http.StatusForbidden || provider.opens != 0 {
		t.Fatalf("cross-origin prompt: %d %s", got.Code, got.Body.String())
	}
	got = request("computer-system-status", origin, "{}", cookies[0])
	if got.Code != http.StatusOK || provider.probes != 1 || provider.requests+provider.opens != 0 ||
		!strings.Contains(got.Body.String(), `"accessibility":true`) || !strings.Contains(got.Body.String(), `"screenRecording":false`) {
		t.Fatalf("read-only probe: %d %s", got.Code, got.Body.String())
	}
	got = request("computer-permission", origin, `{"permission":"screenRecording"}`, cookies[0])
	if got.Code != http.StatusOK || provider.requests != 1 || provider.last != computer.DesktopScreenRecording ||
		!strings.Contains(got.Body.String(), `"value":false`) {
		t.Fatalf("cancelled request: %d %s", got.Code, got.Body.String())
	}
	got = request("computer-open-settings", origin, `{"permission":"legacy-fallback","url":"https://outside.example"}`, cookies[0])
	if got.Code != http.StatusOK || provider.opens != 1 || provider.last != computer.DesktopAccessibility ||
		!strings.Contains(got.Body.String(), `"value":true`) {
		t.Fatalf("default pane: %d %s", got.Code, got.Body.String())
	}
}

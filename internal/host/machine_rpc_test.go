package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/computercontrol"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMachineRPCRequiresAuthenticatedBrowserOwner(t *testing.T) {
	ctx := t.Context()
	r := &Runtime{computers: computercontrol.New(ctx, t.TempDir())}
	defer r.computers.Close()
	body := json.RawMessage(`{"args":{"request":{"action":"list","viewId":"access-test-view-id","caller":"owner"}}}`)
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		reply, handled := r.RPC(team.WithRPCCaller(ctx, caller), "machine", body)
		if !handled || reply.Error == nil || reply.Error.Code != "bot/forbidden" {
			t.Fatalf("caller %d was not refused: %+v", caller, reply)
		}
	}
	owner := team.WithRPCCaller(ctx, team.BrowserOwner)
	reply, handled := r.RPC(owner, "machine", body)
	if !handled || !reply.OK {
		t.Fatalf("browser owner's list refused: %+v", reply)
	}
	reply, handled = r.RPC(owner, "machineHost", json.RawMessage(`{"request":{"action":"enable"}}`))
	if !handled || reply.Error == nil || reply.Error.Code != "bot/unavailable" {
		t.Fatalf("local host activation should stay unavailable: %+v", reply)
	}
}

type testComputerService struct {
	state          computer.ServiceStatus
	calls          int
	bundledVersion string
}

func (s *testComputerService) Status() (computer.ServiceStatus, error) { return s.state, nil }
func (s *testComputerService) Enable(_ context.Context, relay string) error {
	s.calls++
	s.state = computer.ServiceStatus{Installed: true, Relay: relay}
	s.state.BundledVersion, s.state.InstalledVersion = s.bundledVersion, s.bundledVersion
	return nil
}
func (s *testComputerService) Disable(context.Context) error {
	s.calls++
	s.state.PendingDisable = true
	return nil
}
func (s *testComputerService) CancelDisable() error {
	s.calls++
	s.state.PendingDisable = false
	return nil
}
func (*testComputerService) Run(context.Context, func(error)) {}

func TestMachineRPCManagedServiceOwnerHTTP(t *testing.T) {
	service := &testComputerService{bundledVersion: "1.0.0-fixture.1"}
	r := &Runtime{cfg: Config{ComputerHostHome: t.TempDir(), ComputerService: service}}
	const address = "127.0.0.1:34567"
	const origin = "http://" + address
	server, login, err := httpapi.New(address, team.NewService(new(team.Repository), team.Config{Writer: r}), httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, uri, from, input string, cookie *http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, uri, strings.NewReader(input))
		if from != "" {
			req.Header.Set("Origin", from)
		}
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		server.ServeHTTP(w, req)
		return w
	}
	const route = origin + "/api/godbot/machineHost"
	const relay = "wss://relay.example.com/v1/link"
	const enable = `{"request":{"action":"enable","relay":"` + relay + `","prepared":"/untrusted","encoder":"/untrusted","version":"9.0.0"}}`
	if got := request("POST", route, origin, enable, nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous enable = %d %s", got.Code, got.Body.String())
	}
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		ctx := team.WithRPCCaller(t.Context(), caller)
		for _, action := range []string{"status", "enable", "disable", "cancel-disable", "pair"} {
			got, handled := r.RPC(ctx, "machineHost", json.RawMessage(`{"request":{"action":"`+action+`"}}`))
			if !handled || got.Error == nil || got.Error.Code != "bot/forbidden" {
				t.Fatalf("caller %d could perform %s: %+v", caller, action, got)
			}
		}
	}
	auth := request("GET", login, "", "", nil)
	cookies := auth.Result().Cookies()
	if auth.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("browser owner sign-in = %d", auth.Code)
	}
	if got := request("POST", route, "https://other.example", enable, cookies[0]); got.Code != http.StatusForbidden || service.calls != 0 {
		t.Fatalf("cross-origin owner enable = %d calls = %d", got.Code, service.calls)
	}
	if got := request("POST", route, origin, `{"request":{"action":"status","prepared":"/untrusted"}}`, cookies[0]); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"enabled":false`) ||
		strings.Contains(got.Body.String(), "bundledVersion") || service.calls != 0 {
		t.Fatalf("initial status changed the service: %d %s (calls=%d)", got.Code, got.Body, service.calls)
	}
	for _, step := range []struct {
		body, pending string
		enabled       bool
		calls         int
	}{
		{enable, "", true, 1},
		{`{"request":{"action":"disable"}}`, "disable", false, 2},
		{`{"request":{"action":"status"}}`, "disable", false, 2},
		{`{"args":{"request":{"action":"cancel-disable"}}}`, "", true, 3},
	} {
		var payload struct {
			OK    bool
			Value struct {
				Relay, PendingAction                       string
				BundledVersion, InstalledVersion           string
				Enabled, Managed, Headless, HeadlessManage bool
			}
		}
		got := request("POST", route, origin, step.body, cookies[0])
		if err := json.Unmarshal(got.Body.Bytes(), &payload); err != nil || got.Code != http.StatusOK || !payload.OK ||
			payload.Value.PendingAction != step.pending || payload.Value.Enabled != step.enabled || !payload.Value.Headless ||
			!payload.Value.HeadlessManage || !payload.Value.Managed || payload.Value.Relay != relay || service.calls != step.calls ||
			payload.Value.BundledVersion != service.bundledVersion || payload.Value.InstalledVersion != service.bundledVersion {
			t.Fatalf("%s: %d %s (calls=%d, err=%v)", step.body, got.Code, got.Body, service.calls, err)
		}
	}
}

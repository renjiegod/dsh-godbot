package link_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/workbench"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type workbenchTeam struct {
	name    string
	mu      sync.Mutex
	message string
}

func (w *workbenchTeam) Call(_ context.Context, _ team.Caller, req team.Request) team.Reply {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch req.Endpoint {
	case "hello":
		return team.Success(map[string]any{"api": 1, "capabilities": []string{"state", "chat", "send"}, "plugin": map[string]string{"name": "dsh-godbot"}})
	case "state":
		return team.Success(map[string]any{"mainBotId": w.name, "phone": map[string]string{"pairing": "hidden-invitation"}, "bots": []any{map[string]any{"id": w.name, "privateField": "confidential", "sessionId": "same-session"}}})
	case "send":
		var fields struct{ Text string }
		_ = json.Unmarshal(req.Payload, &fields)
		w.message = fields.Text
		return team.Success(true)
	case "chat":
		return team.Success(w.message)
	default:
		return team.Failure("unexpected", "Unexpected test action")
	}
}
func (*workbenchTeam) FeedHello(context.Context) (team.FeedCursor, error) {
	return team.FeedCursor{API: 1}, nil
}

func TestReciprocalScopedWorkbenches(t *testing.T) {
	a := link.WorkbenchTargetForTest(t, "Alpha", &workbenchTeam{name: "Alpha"})
	b := link.WorkbenchTargetForTest(t, "Bravo", &workbenchTeam{name: "Bravo"})
	dirA := t.TempDir()
	ca, cb := workbench.New(dirA), workbench.New(t.TempDir())
	defer cb.Close()
	defer func() { ca.Close() }()
	owner := team.WithRPCCaller(t.Context(), team.BrowserOwner)
	call := func(c *workbench.Controller, input map[string]any, success bool) string {
		t.Helper()
		raw, _ := json.Marshal(input)
		reply := c.Handle(owner, raw)
		if reply.OK != success {
			t.Fatalf("%s success %v, error %v", input["action"], reply.OK, reply.Error)
		}
		value, _ := json.Marshal(reply.Value)
		return string(value)
	}
	pair := func(c *workbench.Controller, target *link.Phone) linkproto.PairingOffer {
		t.Helper()
		view, fault := target.Endpoint(t.Context(), "phone-pair", map[string]any{"scope": "workbench"})
		if fault != nil {
			t.Fatal(fault)
		}
		uri := view["pairing"].(map[string]any)["uri"].(string)
		for _, parse := range []func(string) (linkproto.PairingOffer, error){linkproto.ParsePairingURI, linkproto.ParseMachinePairingURI, linkproto.ParseClusterPairingURI} {
			if _, err := parse(uri); err == nil {
				t.Fatal("another pairing flow accepted a workbench invitation")
			}
		}
		offer, err := linkproto.ParseWorkbenchPairingURI(uri)
		if err != nil {
			t.Fatal(err)
		}
		for _, other := range []string{linkproto.PairingURI(offer), linkproto.MachinePairingURI(offer), linkproto.ClusterPairingURI(offer)} {
			call(c, map[string]any{"action": "pair", "offer": other}, false)
		}
		out := call(c, map[string]any{"action": "pair", "offer": uri}, true)
		if strings.Contains(out, offer.Code) || strings.Contains(out, "privateKey") {
			t.Fatal("pair receipt exposed credential")
		}
		return offer
	}
	ab := pair(ca, b)
	ba := pair(cb, a)
	for _, route := range []struct {
		c        *workbench.Controller
		id, name string
	}{{ca, ab.HostDeviceID, "Bravo"}, {cb, ba.HostDeviceID, "Alpha"}} {
		get := func(endpoint string, params any) string {
			return call(route.c, map[string]any{"action": "call", "id": route.id, "endpoint": endpoint, "payload": params}, true)
		}
		state := get("state", nil)
		if !strings.Contains(state, route.name) || strings.Contains(state, "confidential") || strings.Contains(state, "hidden-invitation") {
			t.Fatal("wrong remote state or sensitive fields returned")
		}
		get("send", map[string]string{"text": "hello " + route.name, "sessionId": "same-session", "requestId": "same-request"})
		if got := get("chat", map[string]string{"botId": route.name}); !strings.Contains(got, "hello "+route.name) {
			t.Fatal("read-after-write used wrong host")
		}
	}
	ca.Close()
	ca = workbench.New(dirA)
	if out := call(ca, map[string]any{"action": "open", "id": ab.HostDeviceID}, true); !strings.Contains(out, "Bravo") {
		t.Fatal("saved connection lost on restart")
	}
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		if rep := ca.Handle(team.WithRPCCaller(t.Context(), caller), json.RawMessage(`{"action":"list"}`)); rep.OK {
			t.Fatal("owner RPC accepted a non-local browser")
		}
	}
	// B must enforce its grant even if A bypasses its own controller's checks.
	ca.Close()
	file, err := os.ReadFile(filepath.Join(dirA, "remote-workbenches", ab.HostDeviceID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Controller linkproto.DeviceIdentity `json:"controller"`
		Token      string                   `json:"accessToken"`
	}
	if err := json.Unmarshal(file, &saved); err != nil {
		t.Fatal(err)
	}
	raw, err := link.DialClient(t.Context(), link.ClientOptions{URL: ab.Server, Identity: saved.Controller, AccessToken: saved.Token, PeerID: ab.HostDeviceID, PeerKey: ab.HostKey})
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, ep := range []string{"phone-pair", "secret-unlock", "rpc", "computer-set-enabled", "update-install"} {
		got, err := raw.Call(t.Context(), "bot", map[string]any{"endpoint": ep, "state": map[string]any{}})
		if err != nil || !strings.Contains(string(got), "bot/forbidden") {
			t.Fatalf("target accepted %s: %v", ep, err)
		}
	}
	if _, err := raw.Call(t.Context(), "push.key", map[string]string{"key": "invalid"}); err == nil {
		t.Fatal("workbench obtained phone push access")
	}
	if _, fault := b.Endpoint(t.Context(), "phone-remove", map[string]any{"id": saved.Controller.DeviceID}); fault != nil {
		t.Fatal(fault)
	}
	ca = workbench.New(dirA)
	call(ca, map[string]any{"action": "open", "id": ab.HostDeviceID}, false)
	call(cb, map[string]any{"action": "call", "id": ba.HostDeviceID, "endpoint": "state"}, true)
}

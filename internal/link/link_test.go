package link

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

func startHost(t *testing.T, relay *fakeRelay, opts HostOptions) *HostLink {
	t.Helper()
	if opts.Identity.DeviceID == "" {
		opts.Identity = newIdentity(t)
	}
	if opts.AccessToken == "" {
		opts.AccessToken, _ = linkproto.RandomToken(32)
	}
	opts.URL = relay.url()
	if opts.Handle == nil {
		opts.Handle = func(_ context.Context, method string, params json.RawMessage, _ Request) (any, error) {
			if method == "echo" {
				return params, nil
			}
			return nil, &CallError{"METHOD_NOT_FOUND", "Unknown method " + method}
		}
	}
	if opts.Admits == nil {
		opts.Admits = func(string, string) bool { return true }
	}
	if opts.Authorize == nil {
		opts.Authorize = func(string, string, linkproto.HandshakeHello) bool { return true }
	}
	opts.RetryMin, opts.RetryMax = 20*time.Millisecond, 100*time.Millisecond
	h, err := NewHostLink(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); h.Stop() })
	h.Start(ctx)
	wait, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := h.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	return h
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHostLinkRejectsAMismatchedIdentity(t *testing.T) {
	id := newIdentity(t)
	id.DeviceID = "d-AAAAAAAAAAAAAAAAAAAAAA"
	if _, err := NewHostLink(HostOptions{Identity: id}); err == nil {
		t.Fatal("a device id that does not match its key was accepted")
	}
}

func TestHostLinkServesCallsWithFragmentsAndCounters(t *testing.T) {
	relay := newFakeRelay(t, false)
	host := newIdentity(t)
	name := "Desk"
	var ready atomic.Int64
	h := startHost(t, relay, HostOptions{Identity: host, Name: &name, OnReadyCount: func(n int) { ready.Store(int64(n)) }})
	hello := relay.hostHellos[0]
	if role, _ := hello.Str("role"); role != "host" {
		t.Fatalf("hello role %q", role)
	}
	if caps, _ := hello.Strings("capabilities"); strings.Join(caps, ",") != "transport.relay" {
		t.Fatalf("offered %v without push", caps)
	}

	ph := dialPhone(t, relay, host, newIdentity(t))
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	if ph.hostName != "Desk" {
		t.Fatalf("host name %q", ph.hostName)
	}
	eventually(t, "the ready count", func() bool { return ready.Load() == 1 })
	if got := h.ConnectedDevices(); len(got) != 1 || got[0] != ph.self.DeviceID {
		t.Fatalf("ConnectedDevices = %v", got)
	}
	// 300 KB each way: seven DSBF fragments in, seven out.
	big := strings.Repeat("g", 300_000)
	reply := ph.rpc("echo", map[string]string{"text": big})
	var result struct {
		RequestID string            `json:"requestId"`
		Result    map[string]string `json:"result"`
	}
	if err := json.Unmarshal(reply.RawPayload, &result); err != nil || reply.Type != "rpc.response" || result.Result["text"] != big {
		t.Fatalf("echo reply %s: %v", reply.Type, err)
	}
	// Errors keep their code; a call without a method is refused.
	if m := ph.rpc("nope", nil); m.Type != "rpc.error" || code(m) != "METHOD_NOT_FOUND" {
		t.Fatalf("unknown method answered %s %s", m.Type, code(m))
	}
	if m := ph.rpc("", nil); code(m) != "INVALID_REQUEST" {
		t.Fatalf("a call without a method answered %s", code(m))
	}
	// Events reach ready phones, in order, after the handshake reply.
	for i := 0; i < 10; i++ {
		h.Emit("revision", json.RawMessage(`{"revision":`+string(rune('0'+i))+`}`))
	}
	for i := 0; i < 10; i++ {
		select {
		case event := <-ph.events:
			if name, _ := event.Str("event"); name != "revision" || string(event["data"]) != `{"revision":`+string(rune('0'+i))+`}` {
				t.Fatalf("event %d = %s %s", i, name, event["data"])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("events did not arrive")
		}
	}
	relay.checkClean(t)

	h.Disconnect(ph.self.DeviceID)
	if code := ph.rejection(); code != "DEVICE_REVOKED" {
		t.Fatalf("Disconnect sent %s", code)
	}
	eventually(t, "the ready count to drop", func() bool { return ready.Load() == 0 })
}

func code(m *linkproto.Message) string {
	c, _ := m.Payload.Str("code")
	return c
}

func TestHostLinkRefusesStrangersAndLimitsTunnels(t *testing.T) {
	relay := newFakeRelay(t, false)
	host := newIdentity(t)
	allowed := map[string]bool{}
	var mu sync.Mutex
	h := startHost(t, relay, HostOptions{Identity: host, MaxTunnels: 3,
		Admits: func(id, _ string) bool { mu.Lock(); defer mu.Unlock(); return allowed[id] },
		Authorize: func(_, _ string, hello linkproto.HandshakeHello) bool {
			return hello.PairingCode != nil && *hello.PairingCode == "right"
		}})
	stranger := dialPhone(t, relay, host, newIdentity(t))
	if code := stranger.rejection(); code != "NOT_PAIRED" {
		t.Fatalf("a stranger was answered %s", code)
	}
	var phones []*testPhone
	for i := 0; i < 4; i++ {
		self := newIdentity(t)
		mu.Lock()
		allowed[self.DeviceID] = true
		mu.Unlock()
		ph := dialPhone(t, relay, host, self)
		phones = append(phones, ph)
		if i == 1 || i == 2 {
			ph.expect("connect.accepted")
		}
	}
	if code := phones[3].rejection(); code != "HOST_BUSY" {
		t.Fatalf("the fourth tunnel was answered %s", code)
	}
	// A wrong code inside the handshake is refused after it.
	wrong := "wrong"
	if err := phones[0].handshake(host.PublicKey, linkproto.HandshakeHello{PairingCode: &wrong}); err == nil || err.Error() != "NOT_PAIRED" {
		t.Fatalf("a wrong code got %v", err)
	}
	if len(h.ConnectedDevices()) != 0 {
		t.Fatal("a refused phone counts as connected")
	}
	relay.checkClean(t)
}

func TestHostLinkDropsBrokenTunnels(t *testing.T) {
	relay := newFakeRelay(t, false)
	host := newIdentity(t)
	startHost(t, relay, HostOptions{Identity: host})
	connect := func() *testPhone {
		ph := dialPhone(t, relay, host, newIdentity(t))
		if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
			t.Fatal(err)
		}
		return ph
	}
	// A counter that does not grow.
	ph := connect()
	ph.rpc("echo", 1)
	data, _, _ := linkproto.EncodeMessage("rpc.request", map[string]any{"method": "echo", "params": 2})
	ph.sendRaw(data, 0)
	if code := ph.rejection(); code != "INVALID_MESSAGE" {
		t.Fatalf("a repeated counter got %s", code)
	}
	// A relay frame before the handshake.
	early := dialPhone(t, relay, host, newIdentity(t))
	accepted := early.expect("connect.accepted")
	conn, _ := accepted.Payload.Str("connectionId")
	early.control("relay", map[string]any{"connectionId": conn, "targetDeviceId": host.DeviceID, "counter": 0, "ciphertext": "AAAA"})
	if code := early.rejection(); code != "INVALID_MESSAGE" {
		t.Fatalf("an early relay frame got %s", code)
	}
	// A handshake that does not decrypt.
	bad := dialPhone(t, relay, host, newIdentity(t))
	accepted = bad.expect("connect.accepted")
	conn, _ = accepted.Payload.Str("connectionId")
	bad.control("secure.handshake", map[string]any{"connectionId": conn, "targetDeviceId": host.DeviceID, "step": 1, "data": linkproto.ToBase64URL(make([]byte, 120))})
	if code := bad.rejection(); code != "HANDSHAKE_FAILED" {
		t.Fatalf("a broken handshake got %s", code)
	}
	// Ciphertext that does not open.
	ph = connect()
	ph.control("relay", map[string]any{"connectionId": ph.conn, "targetDeviceId": host.DeviceID, "counter": 0, "ciphertext": linkproto.ToBase64URL(make([]byte, 40))})
	if code := ph.rejection(); code != "INVALID_MESSAGE" {
		t.Fatalf("bad ciphertext got %s", code)
	}
	relay.checkClean(t)
}

func TestHostLinkDropsAPhoneTooFarBehind(t *testing.T) {
	relay := newFakeRelay(t, false)
	host := newIdentity(t)
	h := startHost(t, relay, HostOptions{Identity: host})
	ph := dialPhone(t, relay, host, newIdentity(t))
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the phone to be ready", func() bool { return len(h.ConnectedDevices()) == 1 })
	// Sends are paced at about 2 ms a frame, so 200 events at once leave more than 64
	// waiting: the phone is dropped and reads the team again when it comes back.
	for i := 0; i < 200; i++ {
		h.Emit("live", json.RawMessage(`{}`))
	}
	if code := ph.rejection(); code != "SEND_FAILED" {
		t.Fatalf("a phone too far behind got %s", code)
	}
	relay.checkClean(t)
}

func TestHostLinkPush(t *testing.T) {
	relay := newFakeRelay(t, true)
	var available atomic.Bool
	h := startHost(t, relay, HostOptions{Push: true, OnPushAvailable: available.Store})
	if !h.PushAvailable() || !available.Load() {
		t.Fatal("push was not negotiated")
	}
	ttl := 9_999_999
	ctx := context.Background()
	if r := h.SendPush(ctx, "d-phone", "c1", PushOptions{CollapseKey: strings.Repeat("k", 80), TTLSeconds: &ttl}); !r.OK {
		t.Fatalf("SendPush = %+v", r)
	}
	sent := relay.pushes[0]
	if key, _ := sent.Str("collapseKey"); len(key) != 64 {
		t.Fatalf("collapse key %q", key)
	}
	if n, _ := sent.Num("ttlSeconds"); n != maxPushTTLSeconds {
		t.Fatalf("ttl %v", n)
	}
	relay.mu.Lock()
	relay.pushReply = func(linkproto.Payload) map[string]any { return map[string]any{"ok": false, "code": "PUSH_NOT_ALLOWED"} }
	relay.mu.Unlock()
	if r := h.SendPush(ctx, "d-phone", "c1", PushOptions{}); r.OK || r.Code != "PUSH_NOT_ALLOWED" {
		t.Fatalf("a refused push = %+v", r)
	}
	if r := h.SendPush(ctx, "d-phone", strings.Repeat("c", linkproto.MaxPushCiphertext+1), PushOptions{}); r.Code != "INVALID_MESSAGE" {
		t.Fatalf("an oversized push = %+v", r)
	}
	// No answer: the connection ends and the push settles.
	relay.mu.Lock()
	relay.pushReply = func(linkproto.Payload) map[string]any { return nil }
	relay.mu.Unlock()
	result := make(chan PushResult, 1)
	go func() { result <- h.SendPush(ctx, "d-phone", "c1", PushOptions{}) }()
	eventually(t, "the push to reach the relay", func() bool { relay.mu.Lock(); defer relay.mu.Unlock(); return len(relay.pushes) == 3 })
	_ = relay.hostPeer().ws.CloseNow()
	if r := <-result; r.Code != "CONNECTION_FAILED" {
		t.Fatalf("an unanswered push on a closed connection = %+v", r)
	}
	if h.PushAvailable() {
		t.Fatal("push stays available after the connection closed")
	}
	// The host comes back by itself.
	wait, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	eventually(t, "a reconnect", func() bool { relay.mu.Lock(); defer relay.mu.Unlock(); return len(relay.hostHellos) == 2 })
	if err := h.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	plain := startHost(t, newFakeRelay(t, true), HostOptions{})
	if r := plain.SendPush(ctx, "d-phone", "c1", PushOptions{}); r.Code != "PUSH_UNAVAILABLE" {
		t.Fatalf("push without the offer = %+v", r)
	}
}

func TestHostLinkAnswersPingsAndChecksHelloAck(t *testing.T) {
	relay := newFakeRelay(t, false)
	h := startHost(t, relay, HostOptions{})
	relay.hostPeer().send("ping", map[string]string{"nonce": "n-1"})
	eventually(t, "a pong", func() bool { relay.mu.Lock(); defer relay.mu.Unlock(); return len(relay.pongs) == 1 })
	if string(relay.pongs[0]) != `{"nonce":"n-1"}` {
		t.Fatalf("pong payload %s", relay.pongs[0])
	}
	if h.Status() != StatusOnline || h.Error() != "" {
		t.Fatalf("status %s %q", h.Status(), h.Error())
	}
}

// --- Phone: the team wiring -------------------------------------------------------

type memoryStore struct {
	mu    sync.Mutex
	data  []byte
	saves int
}

func (m *memoryStore) Load(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...), nil
}

func (m *memoryStore) Save(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = append([]byte(nil), data...)
	m.saves++
	return nil
}

func (m *memoryStore) doc(t *testing.T) map[string]any {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	var doc map[string]any
	if err := json.Unmarshal(m.data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

type fakeTeam struct {
	mu       sync.Mutex
	revision int64
	calls    []team.Request
	callers  []team.Caller
	devices  []string
}

func (f *fakeTeam) Call(ctx context.Context, caller team.Caller, request team.Request) team.Reply {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, request)
	f.callers = append(f.callers, caller)
	f.devices = append(f.devices, team.PhoneDevice(ctx))
	switch request.Endpoint {
	case "send":
		f.revision++
		return team.Success(map[string]any{"sent": true})
	case "state":
		return team.Success(map[string]any{"revision": f.revision, "asked": json.RawMessage(request.Payload)})
	}
	return team.Success(map[string]any{"endpoint": request.Endpoint, "payload": json.RawMessage(request.Payload)})
}

func (f *fakeTeam) FeedHello(context.Context) (team.FeedCursor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return team.FeedCursor{Revision: f.revision, API: 1}, nil
}

func newPhoneFor(t *testing.T, store *memoryStore, relay string, readOnly string, record func(string, bool, string)) (*Phone, *fakeTeam, *httpapi.Hub) {
	t.Helper()
	p := NewPhone(PhoneOptions{Store: store, Relay: relay, ReadOnly: func() string { return readOnly }, Hostname: "desk.local",
		RetryMin: 20 * time.Millisecond, RetryMax: 100 * time.Millisecond, TestReceipt: record})
	ft := &fakeTeam{}
	hub := httpapi.NewHub()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); p.Close() })
	p.Serve(ctx, ft, hub)
	return p, ft, hub
}

func migratedDoc(t *testing.T, host linkproto.DeviceIdentity, token string, phones ...linkproto.DeviceIdentity) []byte {
	t.Helper()
	devices := []map[string]any{}
	for _, ph := range phones {
		devices = append(devices, map[string]any{"deviceId": ph.DeviceID, "identityKey": ph.PublicKey, "name": "Pixel", "pairedAt": 1764000000123})
	}
	doc, _ := json.Marshal(map[string]any{
		"version": 2, "on": true, "server": "wss://relay.invalid/v1/link", "push": true, "extra": map[string]int{"kept": 1},
		"identity": host, "accessToken": token, "devices": devices, "pushKeys": map[string]any{},
	})
	return doc
}

func TestPhoneUsesTheMigratedIdentity(t *testing.T) {
	relay := newFakeRelay(t, true)
	host, paired := newIdentity(t), newIdentity(t)
	token, _ := linkproto.RandomToken(32)
	store := &memoryStore{data: migratedDoc(t, host, token, paired)}
	type receipt struct {
		endpoint string
		ok       bool
		code     string
	}
	var rows []receipt
	var receiptMu sync.Mutex
	p, ft, hub := newPhoneFor(t, store, relay.url(), team.ReadOnlyReason, func(endpoint string, ok bool, code string) {
		receiptMu.Lock()
		defer receiptMu.Unlock()
		rows = append(rows, receipt{endpoint, ok, code})
	})
	wait, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := p.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	hello := relay.hostHellos[0]
	if id, _ := hello.Str("deviceId"); id != host.DeviceID {
		t.Fatalf("the host connected as %s, not the migrated %s", id, host.DeviceID)
	}
	if key, _ := hello.Str("identityKey"); key != host.PublicKey {
		t.Fatal("the host offered another key")
	}
	if got, _ := hello.Str("accessToken"); got != token {
		t.Fatal("the host offered another relay token")
	}
	if store.saves != 0 {
		t.Fatal("connecting rewrote the migrated document")
	}

	// The phone paired with the JS host connects without a code.
	stranger := dialPhone(t, relay, host, newIdentity(t))
	if got := stranger.rejection(); got != "NOT_PAIRED" {
		t.Fatalf("an unpaired phone was answered %s", got)
	}
	ph := dialPhone(t, relay, host, paired)
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatalf("the migrated phone was refused: %v", err)
	}
	if ph.hostName != "desk.local" {
		t.Fatalf("host name %q", ph.hostName)
	}
	m := ph.rpc("bot", map[string]any{"endpoint": "hello", "payload": map[string]any{"api": []int{1}}})
	if m.Type != "rpc.response" || !strings.Contains(string(m.RawPayload), `"endpoint":"hello"`) {
		t.Fatalf("bot hello answered %s", m.RawPayload)
	}
	ft.mu.Lock()
	firstCaller, firstDevice := ft.callers[0], ft.devices[0]
	ft.mu.Unlock()
	if firstCaller != team.PhoneOwner || firstDevice != paired.DeviceID {
		t.Fatal("a phone call ran without its verified device identity")
	}
	// Phone settings stay on the computer.
	m = ph.rpc("bot", map[string]any{"endpoint": "phone-remove", "payload": map[string]any{"id": paired.DeviceID}})
	if !strings.Contains(string(m.RawPayload), `"code":"bot/refused"`) || !strings.Contains(string(m.RawPayload), `"message":"Phones are paired and removed on the computer"`) {
		t.Fatalf("phone-remove from a phone answered %s", m.RawPayload)
	}
	// A call that moves the team carries the new state when asked.
	m = ph.rpc("bot", map[string]any{"endpoint": "send", "payload": map[string]any{"text": "hi"}, "state": map[string]any{"since": 0}})
	var reply struct {
		Result struct {
			OK    bool           `json:"ok"`
			Value map[string]any `json:"value"`
			State map[string]any `json:"state"`
		} `json:"result"`
	}
	_ = json.Unmarshal(m.RawPayload, &reply)
	if !reply.Result.OK || reply.Result.Value["sent"] != true || reply.Result.State["revision"] != float64(1) {
		t.Fatalf("send with state answered %s", m.RawPayload)
	}
	receiptMu.Lock()
	observed := slices.Clone(rows)
	receiptMu.Unlock()
	want := []receipt{{"hello", true, ""}, {"phone-remove", false, "bot/refused"}, {"send", true, ""}}
	if !slices.Equal(observed, want) {
		t.Fatalf("encrypted phone calls were recorded as %+v, wanted %+v", observed, want)
	}
	// push.key: checked, kept, and not rewritten when unchanged.
	if m := ph.rpc("push.key", map[string]string{"key": "short"}); code(m) != "INVALID_PARAMS" {
		t.Fatalf("a bad push key got %s", code(m))
	}
	key, _ := linkproto.GeneratePushKey()
	if m := ph.rpc("push.key", map[string]string{"key": key}); !strings.Contains(string(m.RawPayload), `"result":{"ok":true}`) {
		t.Fatalf("push.key answered %s", m.RawPayload)
	}
	ph.rpc("push.key", map[string]string{"key": key})
	if store.saves != 1 {
		t.Fatalf("push.key saved %d times", store.saves)
	}
	doc := store.doc(t)
	if doc["identity"].(map[string]any)["privateKey"] != host.PrivateKey || doc["accessToken"] != token || doc["extra"] == nil {
		t.Fatal("saving changed the identity or dropped a field")
	}
	if doc["pushKeys"].(map[string]any)[paired.DeviceID].(map[string]any)["key"] != key {
		t.Fatal("the push key was not kept")
	}
	// Feed events ride the link while the phone is ready.
	eventually(t, "the feed tap", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.tap != nil })
	for _, row := range []struct{ name, data string }{
		{"revision", `{"revision":7}`},
		{"message", `{"botId":"bot","sessionId":"chat","item":{"kind":"bot","seq":12,"time":123,"turn":1,"text":"fixture"}}`},
		{"room", `{"roomId":"alpha"}`},
	} {
		if err := hub.Publish(row.name, json.RawMessage(row.data)); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-ph.events:
			if name, _ := event.Str("event"); name != row.name || string(event["data"]) != row.data {
				t.Fatalf("event %s %s, want %s %s", name, event["data"], row.name, row.data)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the %s event did not reach the paired phone", row.name)
		}
	}
	view := p.View()
	if view["status"] != "online" || view["server"] != relay.url() || view["pushAvailable"] != true {
		t.Fatalf("view %v", view)
	}
	phones := view["phones"].([]any)
	if len(phones) != 1 || phones[0].(map[string]any)["connected"] != true || phones[0].(map[string]any)["push"] != true || phones[0].(map[string]any)["pairedAt"] != int64(1764000000123) {
		t.Fatalf("phones %v", phones)
	}
	relay.checkClean(t)
}

func TestPhoneStaysOffOnAReadOnlyHost(t *testing.T) {
	host := newIdentity(t)
	token, _ := linkproto.RandomToken(32)
	store := &memoryStore{data: migratedDoc(t, host, token)}
	p, _, _ := newPhoneFor(t, store, "", team.ReadOnlyReason, nil)
	view := p.View()
	if view["status"] != "off" || !strings.Contains(view["error"].(string), "read-only") || view["server"] != "wss://relay.invalid/v1/link" {
		t.Fatalf("a read-only host's view %v", view)
	}
	if _, fault := p.Endpoint(context.Background(), "phone-pair", nil); fault == nil || fault.Code != "bot/read-only" {
		t.Fatalf("phone-pair on a read-only host = %+v", fault)
	}
	if store.saves != 0 {
		t.Fatal("a read-only host wrote the phone settings")
	}
}

func TestPhoneSettingsAndPairing(t *testing.T) {
	relay := newFakeRelay(t, false)
	store := &memoryStore{}
	p, _, _ := newPhoneFor(t, store, "", "", nil)
	ctx := context.Background()
	if view := p.View(); view["status"] != "off" || view["on"] != false {
		t.Fatalf("a fresh view %v", view)
	}
	if _, fault := p.Endpoint(ctx, "phone-pair", nil); fault == nil || fault.Message != "Turn on phone access first" {
		t.Fatalf("pairing while off = %+v", fault)
	}
	if _, fault := p.Endpoint(ctx, "phone-set", map[string]any{"server": "https://x"}); fault == nil || fault.Code != "bot/invalid" {
		t.Fatalf("an https relay = %+v", fault)
	}
	view, fault := p.Endpoint(ctx, "phone-set", map[string]any{"on": true})
	if fault != nil || view["error"] != "Enter a relay server address to connect a phone" {
		t.Fatalf("on without a relay: %v %+v", view, fault)
	}
	bare := strings.TrimSuffix(relay.url(), linkproto.LinkPath) + "/"
	view, fault = p.Endpoint(ctx, "phone-set", map[string]any{"server": bare})
	if fault != nil || view["server"] != relay.url() {
		t.Fatalf("a bare relay host became %v (%+v)", view["server"], fault)
	}
	doc := store.doc(t)
	host := linkproto.DeviceIdentity{}
	raw, _ := json.Marshal(doc["identity"])
	_ = json.Unmarshal(raw, &host)
	if id, _ := linkproto.DeviceIDFor(host.PublicKey); id != host.DeviceID || doc["version"] != float64(2) {
		t.Fatalf("a fresh identity %+v", doc)
	}
	wait, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if err := p.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	view, fault = p.Endpoint(ctx, "phone-pair", nil)
	if fault != nil {
		t.Fatal(fault)
	}
	offer, err := linkproto.ParsePairingURI(view["pairing"].(pairingView).URI)
	if err != nil || offer.Server != relay.url() || offer.HostDeviceID != host.DeviceID || offer.Name != "desk.local" {
		t.Fatalf("pairing offer %+v, %v", offer, err)
	}
	ph := dialPhone(t, relay, host, newIdentity(t))
	name := "Pixel"
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{PairingCode: &offer.Code, Name: &name}); err != nil {
		t.Fatal(err)
	}
	doc = store.doc(t)
	devices := doc["devices"].([]any)
	if len(devices) != 1 || devices[0].(map[string]any)["deviceId"] != ph.self.DeviceID || devices[0].(map[string]any)["name"] != "Pixel" {
		t.Fatalf("paired devices %v", devices)
	}
	if view := p.View(); view["pairing"] != nil {
		t.Fatal("a used code stays open")
	}
	// The code works once.
	again := dialPhone(t, relay, host, newIdentity(t))
	if code := again.rejection(); code != "NOT_PAIRED" {
		t.Fatalf("a second phone with a used code got %s", code)
	}
	// Removing cuts the phone off and forgets it.
	if _, fault := p.Endpoint(ctx, "phone-remove", map[string]any{"id": "d-unknown"}); fault == nil || fault.Message != "This phone is not paired" {
		t.Fatalf("removing an unknown phone = %+v", fault)
	}
	view, fault = p.Endpoint(ctx, "phone-remove", map[string]any{"id": ph.self.DeviceID})
	if fault != nil || len(view["phones"].([]any)) != 0 {
		t.Fatalf("after remove %v %+v", view, fault)
	}
	if code := ph.rejection(); code != "DEVICE_REVOKED" {
		t.Fatalf("a removed phone got %s", code)
	}
	if _, fault := p.Endpoint(ctx, "phone-nope", nil); fault == nil || fault.Message != "Unknown endpoint phone-nope" {
		t.Fatalf("unknown endpoint = %+v", fault)
	}
	view, _ = p.Endpoint(ctx, "phone-set", map[string]any{"on": false})
	if view["status"] != "off" {
		t.Fatalf("turning off left %v", view["status"])
	}
}

func TestPhoneReadsOldDocuments(t *testing.T) {
	paired := newIdentity(t)
	// Before version 2, a pairing with the public relay stored no address.
	old, _ := json.Marshal(map[string]any{"devices": []any{map[string]any{"deviceId": paired.DeviceID, "identityKey": paired.PublicKey, "name": "", "pairedAt": 1}}, "pushKeys": []any{}})
	p := NewPhone(PhoneOptions{Store: &memoryStore{data: old}})
	if view := p.View(); view["server"] != legacyRelay || len(view["phones"].([]any)) != 1 {
		t.Fatalf("an old document reads as %v", view)
	}
	// A broken identity is made again, and the phones paired with it are forgotten.
	store := &memoryStore{data: []byte(`{"version":2,"identity":{"deviceId":"d-x","publicKey":"bad","privateKey":"bad"},"accessToken":"t","devices":[{"deviceId":"d-y"}]}`)}
	p = NewPhone(PhoneOptions{Store: store})
	if _, fault := p.Endpoint(context.Background(), "phone-set", map[string]any{"push": false}); fault != nil {
		t.Fatal(fault)
	}
	doc := store.doc(t)
	if id := doc["identity"].(map[string]any)["deviceId"]; id == "d-x" || len(doc["devices"].([]any)) != 0 || doc["push"] != false {
		t.Fatalf("a broken identity left %v", doc)
	}
}

func TestPhonePushSealsForPhonesThatAreAway(t *testing.T) {
	relay := newFakeRelay(t, true)
	host, away, here := newIdentity(t), newIdentity(t), newIdentity(t)
	token, _ := linkproto.RandomToken(32)
	store := &memoryStore{data: migratedDoc(t, host, token, away, here)}
	p, _, _ := newPhoneFor(t, store, relay.url(), "", nil)
	wait, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := p.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	awayKey, _ := linkproto.GeneratePushKey()
	hereKey, _ := linkproto.GeneratePushKey()
	ph := dialPhone(t, relay, host, here)
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	ph.rpc("push.key", map[string]string{"key": hereKey})
	p.mu.Lock()
	p.data["pushKeys"].(map[string]any)[away.DeviceID] = map[string]any{"key": awayKey, "at": 1}
	p.mu.Unlock()

	p.Push(map[string]any{"kind": "group", "name": "Coder", "text": "noise"})
	p.Push(map[string]any{"seq": int64(4), "time": int64(1764000000000), "kind": "question", "botId": "b1", "name": "Coder", "title": "Team", "roomId": "r1", "text": "Which one?",
		"workItemId": "w1", "commentId": "c1"})
	eventually(t, "the push", func() bool { relay.mu.Lock(); defer relay.mu.Unlock(); return len(relay.pushes) == 1 })
	time.Sleep(50 * time.Millisecond)
	relay.mu.Lock()
	sent := relay.pushes
	relay.mu.Unlock()
	if len(sent) != 1 {
		t.Fatalf("%d pushes; only the phone that is away and only the question", len(sent))
	}
	if target, _ := sent[0].Str("targetDeviceId"); target != away.DeviceID {
		t.Fatalf("pushed to %s", target)
	}
	if key, _ := sent[0].Str("collapseKey"); key != "question:w1" {
		t.Fatalf("collapse key %q", key)
	}
	if ttl, _ := sent[0].Num("ttlSeconds"); ttl != pushTTLSeconds {
		t.Fatalf("ttl %v", ttl)
	}
	ciphertext, _ := sent[0].Str("ciphertext")
	opened, err := linkproto.DecryptPush(awayKey, host.DeviceID, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"v": float64(1), "kind": "question", "title": "Coder · Team", "body": "Which one?", "time": float64(1764000000000),
		"seq": float64(4), "botId": "b1", "roomId": "r1", "workItemId": "w1", "commentId": "c1"}
	if got, _ := json.Marshal(opened); string(got) != mustJSON(want) {
		t.Fatalf("opened %s", got)
	}
	eventually(t, "the last push result", func() bool {
		phones := p.View()["phones"].([]any)
		_, ok := phones[0].(map[string]any)["lastPush"]
		return ok
	})
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func TestRegistryCodes(t *testing.T) {
	now := time.UnixMilli(1_000)
	var changes [][]PairedDevice
	var failSave error
	r := NewRegistry(nil, func(d []PairedDevice) error { changes = append(changes, d); return failSave }, func() time.Time { return now })
	if r.Admits("d-a", "k") {
		t.Fatal("admitted with no code open")
	}
	code, expires, err := r.OpenPairing()
	if err != nil || len(code) != 24 || expires.Sub(now) != 5*time.Minute {
		t.Fatalf("OpenPairing = %q %v %v", code, expires, err)
	}
	wrong := "nope"
	for i := 0; i < 4; i++ {
		if r.Authorize("d-a", "k", linkproto.HandshakeHello{PairingCode: &wrong}) {
			t.Fatal("a wrong code paired")
		}
	}
	if !r.PairingOpen() {
		t.Fatal("four misses closed the code")
	}
	r.Authorize("d-a", "k", linkproto.HandshakeHello{PairingCode: &wrong})
	if r.PairingOpen() {
		t.Fatal("five misses left the code open")
	}
	code, _, _ = r.OpenPairing()
	now = now.Add(5 * time.Minute)
	if r.Authorize("d-a", "k", linkproto.HandshakeHello{PairingCode: &code}) || r.PairingOpen() {
		t.Fatal("an expired code paired")
	}
	now = now.Add(time.Second)
	code, _, _ = r.OpenPairing()
	if !r.Authorize("d-a", "k", linkproto.HandshakeHello{PairingCode: &code}) || r.PairingOpen() || len(changes) != 1 {
		t.Fatal("the right code did not pair once")
	}
	if !r.Authorize("d-a", "k", linkproto.HandshakeHello{}) || r.Authorize("d-a", "other", linkproto.HandshakeHello{}) {
		t.Fatal("a paired device is checked by its key")
	}
	if removed, err := r.Revoke("d-a"); !removed || err != nil || len(r.List()) != 0 || len(changes) != 2 {
		t.Fatal("Revoke")
	}
	if removed, _ := r.Revoke("d-a"); removed {
		t.Fatal("Revoke twice")
	}
	// A pairing that cannot be saved is refused, as phone.js's failed write fails it.
	failSave = errors.New("disk full")
	code, _, _ = r.OpenPairing()
	if r.Authorize("d-b", "k", linkproto.HandshakeHello{PairingCode: &code}) {
		t.Fatal("an unsaved pairing was accepted")
	}
	if r.Admits("d-b", "k") || r.Authorize("d-b", "k", linkproto.HandshakeHello{}) || len(r.List()) != 0 {
		t.Fatal("an unsaved pairing became trusted on reconnect")
	}
}

func TestRelayPacing(t *testing.T) {
	var c relayConn
	start := time.UnixMilli(1_000_000)
	// Small frames: 511 a second, so 512 frames per second stay under the relay limit.
	first := c.reserve(200, start)
	second := c.reserve(200, start)
	if gap := second.Sub(start); !first.Equal(start) || gap < 1956*time.Microsecond || gap > 1957*time.Microsecond {
		t.Fatalf("small frames due at %v and %v", first.Sub(start), second.Sub(start))
	}
	// A full 1 MiB frame takes its share of 7 MiB a second (1/7 s).
	var big relayConn
	big.reserve(linkproto.MaxRelayFrameBytes, start)
	next := big.reserve(1, start)
	if gap := next.Sub(start); gap < 142*time.Millisecond || gap > 143*time.Millisecond {
		t.Fatalf("after a 1 MiB frame the next is due in %v", gap)
	}
	// A quiet socket does not bank time: the slot starts now.
	later := start.Add(time.Hour)
	if due := big.reserve(1, later); !due.Equal(later) {
		t.Fatalf("a quiet socket was due at %v", due.Sub(later))
	}
}

// A tunnel's context ends when its phone leaves. Writing with it would close the whole
// socket (the WebSocket closes its connection when a write's context ends) and cut off
// every other phone; the write must leave the socket alone.
func TestDroppedTunnelLeavesTheSocketOpen(t *testing.T) {
	received := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			received <- string(data)
		}
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	c := &relayConn{ws: ws}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 20; i++ {
		if err := c.write(gone, []byte("dropped"), 10); err == nil {
			t.Fatal("a write for a dropped tunnel went out")
		}
	}
	if err := c.write(context.Background(), []byte("still open"), 0); err != nil {
		t.Fatalf("the socket closed with the tunnel: %v", err)
	}
	select {
	case got := <-received:
		if got != "still open" {
			t.Fatalf("the relay got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the relay got nothing")
	}
}

// A read-only host reads the phone row on every state request: that must not open the
// database for writing, switch its journal or migrate it.
func TestSettingsStoreReadsWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, store.MainDB)
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := store.MainMigrations()
	if _, _, err := store.Migrate(context.Background(), db, path, steps[:1], ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO settings(name, data) VALUES ('phone', '{"on":true}')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before, _ := os.ReadFile(path)
	s := &SettingsStore{Path: path, Name: "phone"}
	defer s.Close()
	data, err := s.Load(context.Background())
	if err != nil || string(data) != `{"on":true}` {
		t.Fatalf("Load = %s, %v", data, err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("Load changed the database file")
	}
	ro, _ := sql.Open("sqlite", "file:"+path+"?mode=ro")
	defer ro.Close()
	var version int
	if err := ro.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("user_version %d, %v: a read migrated the database", version, err)
	}
	// A save keeps the schema it found.
	if err := s.Save(context.Background(), []byte(`{"on":false}`)); err != nil {
		t.Fatal(err)
	}
	if err := ro.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("a save migrated the database to %d", version)
	}
	if data, _ := s.Load(context.Background()); string(data) != `{"on":false}` {
		t.Fatalf("after Save, Load = %s", data)
	}
	// A home without a database has nothing to read, and gets one on the first save.
	fresh := &SettingsStore{Path: filepath.Join(dir, "new", store.MainDB), Name: "phone"}
	defer fresh.Close()
	if data, err := fresh.Load(context.Background()); data != nil || err != nil {
		t.Fatalf("a missing database read %s, %v", data, err)
	}
	if _, err := os.Stat(fresh.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a read created the database")
	}
	os.MkdirAll(filepath.Dir(fresh.Path), 0o700)
	if err := fresh.Save(context.Background(), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
}

type failingStore struct{ memoryStore }

func (f *failingStore) Save(context.Context, []byte) error { return errors.New("disk full") }

func TestPhoneReportsFailedSaves(t *testing.T) {
	relay := newFakeRelay(t, false)
	host, paired := newIdentity(t), newIdentity(t)
	token, _ := linkproto.RandomToken(32)
	st := &failingStore{memoryStore{data: migratedDoc(t, host, token, paired)}}
	p := NewPhone(PhoneOptions{Store: st, Relay: relay.url(), RetryMin: 20 * time.Millisecond, RetryMax: 100 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); p.Close() })
	p.Serve(ctx, &fakeTeam{}, httpapi.NewHub())
	if _, fault := p.Endpoint(ctx, "phone-set", map[string]any{"on": true}); fault == nil || fault.Code != "bot/internal" {
		t.Fatalf("phone-set with a failing store = %+v", fault)
	}
	wait, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if err := p.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	ph := dialPhone(t, relay, host, paired)
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	key, _ := linkproto.GeneratePushKey()
	if m := ph.rpc("push.key", map[string]string{"key": key}); code(m) != "HOST_ERROR" {
		t.Fatalf("an unsaved push key answered %s", m.RawPayload)
	}
}

// controlledFeed lets a test drop the link's reader as the hub does when it falls behind.
type controlledFeed struct {
	mu   sync.Mutex
	subs []*controlledSub
}

type controlledSub struct {
	events chan httpapi.Event
	done   chan struct{}
	once   sync.Once
}

func (f *controlledFeed) Subscribe() (<-chan httpapi.Event, <-chan struct{}, func()) {
	sub := &controlledSub{events: make(chan httpapi.Event, 8), done: make(chan struct{})}
	f.mu.Lock()
	f.subs = append(f.subs, sub)
	f.mu.Unlock()
	return sub.events, sub.done, sub.drop
}

// drop is what the hub does to a reader that fell behind, and what unsubscribe does.
func (s *controlledSub) drop() { s.once.Do(func() { close(s.done) }) }

func (f *controlledFeed) latest() (*controlledSub, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.subs) == 0 {
		return nil, 0
	}
	return f.subs[len(f.subs)-1], len(f.subs)
}

// When the hub drops the link's feed reader, phones may have missed events: they are
// dropped to read the team again, and the next ready phone listens anew.
func TestPhoneFeedThatFellBehindDropsPhones(t *testing.T) {
	relay := newFakeRelay(t, false)
	host, paired := newIdentity(t), newIdentity(t)
	token, _ := linkproto.RandomToken(32)
	feed := &controlledFeed{}
	p := NewPhone(PhoneOptions{Store: &memoryStore{data: migratedDoc(t, host, token, paired)}, Relay: relay.url(),
		RetryMin: 20 * time.Millisecond, RetryMax: 100 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); p.Close() })
	p.Serve(ctx, &fakeTeam{}, feed)
	wait, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if err := p.WaitOnline(wait); err != nil {
		t.Fatal(err)
	}
	ph := dialPhone(t, relay, host, paired)
	if err := ph.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the feed reader", func() bool { _, n := feed.latest(); return n == 1 })
	first, _ := feed.latest()
	first.events <- httpapi.Event{Name: "live", Data: json.RawMessage(`{}`)}
	select {
	case <-ph.events:
	case <-time.After(5 * time.Second):
		t.Fatal("no event before the drop")
	}
	first.drop() // the hub dropped the reader
	if code := ph.rejection(); code != "SEND_FAILED" {
		t.Fatalf("a phone behind a dropped feed got %s", code)
	}
	again := dialPhone(t, relay, host, paired)
	if err := again.handshake(host.PublicKey, linkproto.HandshakeHello{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new feed reader", func() bool { _, n := feed.latest(); return n == 2 })
	second, _ := feed.latest()
	second.events <- httpapi.Event{Name: "revision", Data: json.RawMessage(`{"revision":9}`)}
	select {
	case event := <-again.events:
		if name, _ := event.Str("event"); name != "revision" {
			t.Fatalf("event %s", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reconnected phone hears nothing")
	}
	// The phone leaves: the reader is closed, and no third one is made.
	again.ws.CloseNow()
	eventually(t, "the reader to close", func() bool {
		select {
		case <-second.done:
			return true
		default:
			return false
		}
	})
	if _, n := feed.latest(); n != 2 {
		t.Fatalf("%d readers", n)
	}
}

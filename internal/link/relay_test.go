package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/renjiegod/godbot/pkg/linkproto"
)

// fakeRelay is a small relay for tests: it matches phones to the one host, forwards
// link frames, checks what the protocol requires of the host (counters, stages) and
// answers push.send. The real relay is exercised by godbot-server's interop tests.
type fakeRelay struct {
	t      *testing.T
	server *httptest.Server
	push   bool

	mu         sync.Mutex
	host       *relayPeer
	hostHellos []linkproto.Payload
	phones     map[string]*relayPeer
	links      map[string]*relayLink
	violations []string
	pushes     []linkproto.Payload
	pushReply  func(linkproto.Payload) map[string]any
	pongs      []json.RawMessage
}

type relayPeer struct {
	ws       *websocket.Conn
	deviceID string
	key      string
	role     string
	mu       sync.Mutex
}

type relayLink struct {
	id          string
	phone       *relayPeer
	stage       string
	lastCounter map[string]float64
}

func newFakeRelay(t *testing.T, push bool) *fakeRelay {
	r := &fakeRelay{t: t, push: push, phones: map[string]*relayPeer{}, links: map[string]*relayLink{}}
	r.server = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.server.Close)
	return r
}

func (r *fakeRelay) url() string {
	return "ws" + strings.TrimPrefix(r.server.URL, "http") + linkproto.LinkPath
}

func (p *relayPeer) send(typ string, payload any) {
	data, _, err := linkproto.EncodeControlFrame(typ, payload, linkproto.Limits{})
	if err != nil {
		panic(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.ws.Write(context.Background(), websocket.MessageText, data)
}

func (p *relayPeer) forward(raw []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.ws.Write(context.Background(), websocket.MessageText, raw)
}

func (r *fakeRelay) violate(format string, args ...any) {
	r.mu.Lock()
	r.violations = append(r.violations, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

func (r *fakeRelay) serve(w http.ResponseWriter, req *http.Request) {
	ws, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(linkproto.MaxRelayFrameBytes)
	peer := &relayPeer{ws: ws}
	defer func() {
		_ = ws.CloseNow()
		r.mu.Lock()
		if r.host == peer {
			r.host = nil
		}
		host := r.host
		var gone []string
		for id, l := range r.links {
			if l.phone == peer || peer.role == "host" {
				delete(r.links, id)
				gone = append(gone, id)
			}
		}
		if r.phones[peer.deviceID] == peer {
			delete(r.phones, peer.deviceID)
		}
		r.mu.Unlock()
		// E3: the computer hears that a phone's link ended (protocol.md §5).
		if peer.role != "host" && host != nil {
			for _, id := range gone {
				host.send("error", map[string]any{"code": "CONNECTION_FAILED", "message": "CONNECTION_FAILED", "connectionId": id, "retryable": true})
			}
		}
	}()
	for {
		_, data, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		frame, err := linkproto.DecodeControlFrame(data, linkproto.Limits{})
		if err != nil {
			r.violate("invalid frame: %v", err)
			return
		}
		r.handle(peer, frame, data)
	}
}

func (r *fakeRelay) handle(peer *relayPeer, frame *linkproto.Frame, raw []byte) {
	p := frame.Payload
	switch frame.Type {
	case "hello":
		peer.role, _ = p.Str("role")
		peer.deviceID, _ = p.Str("deviceId")
		peer.key, _ = p.Str("identityKey")
		offered, _ := p.Strings("capabilities")
		chosen := []string{}
		for _, c := range []string{linkproto.RelayCapability, linkproto.PushCapability} {
			for _, o := range offered {
				if o == c && (c != linkproto.PushCapability || r.push) {
					chosen = append(chosen, c)
				}
			}
		}
		r.mu.Lock()
		if peer.role == "host" {
			r.host = peer
			r.hostHellos = append(r.hostHellos, p)
		} else {
			r.phones[peer.deviceID] = peer
		}
		r.mu.Unlock()
		peer.send("hello.ack", map[string]any{"protocol": 1, "serverVersion": "fake", "connectionSessionId": linkproto.NewID(),
			"heartbeatIntervalMs": 25000, "maxControlFrameBytes": 65536, "maxRelayFrameBytes": 1048576, "capabilities": chosen})
	case "connect.request":
		r.mu.Lock()
		host := r.host
		id := linkproto.NewID()
		if host != nil {
			r.links[id] = &relayLink{id: id, phone: peer, stage: "pending", lastCounter: map[string]float64{"host": -1, "client": -1}}
		}
		r.mu.Unlock()
		if host == nil {
			peer.send("error", map[string]any{"code": "HOST_OFFLINE", "message": "The computer is offline.", "retryable": true})
			return
		}
		host.send("connect.incoming", map[string]string{"connectionId": id, "clientDeviceId": peer.deviceID, "clientIdentityKey": peer.key})
	case "connect.accepted", "connect.rejected", "secure.handshake", "relay":
		id, _ := p.Str("connectionId")
		r.mu.Lock()
		l := r.links[id]
		host := r.host
		r.mu.Unlock()
		if l == nil {
			return
		}
		side := "client"
		other := host
		if peer.role == "host" {
			side, other = "host", l.phone
		}
		if other == nil {
			return
		}
		switch frame.Type {
		case "connect.accepted":
			l.stage = "accepted"
		case "connect.rejected":
			r.mu.Lock()
			delete(r.links, id)
			r.mu.Unlock()
		case "secure.handshake":
			step, _ := p.Num("step")
			if side == "client" && step == 1 && l.stage == "accepted" {
				l.stage = "handshake"
			} else if side == "host" && step == 2 && l.stage == "handshake" {
				l.stage = "ready"
			} else {
				r.violate("%s handshake step %v at stage %s", side, step, l.stage)
			}
		case "relay":
			counter, _ := p.Num("counter")
			if side == "host" && l.stage != "ready" {
				r.violate("host relay frame before ready")
			}
			if side == "host" && counter <= l.lastCounter[side] {
				r.violate("host counter %v after %v", counter, l.lastCounter[side])
			}
			l.lastCounter[side] = counter
		}
		other.forward(raw)
	case "push.send":
		r.mu.Lock()
		r.pushes = append(r.pushes, p)
		reply := r.pushReply
		r.mu.Unlock()
		answer := map[string]any{"ref": frame.ID, "ok": true}
		if reply != nil {
			answer = reply(p)
		}
		if answer != nil {
			answer["ref"] = frame.ID
			peer.send("push.result", answer)
		}
	case "pong":
		r.mu.Lock()
		r.pongs = append(r.pongs, frame.RawPayload)
		r.mu.Unlock()
	}
}

func (r *fakeRelay) hostPeer() *relayPeer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.host
}

func (r *fakeRelay) checkClean(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.violations) != 0 {
		t.Fatalf("the host broke the relay protocol: %v", r.violations)
	}
}

// testPhone is a phone written with linkproto: the Noise initiator over the fake relay.
type testPhone struct {
	t        *testing.T
	ws       *websocket.Conn
	self     linkproto.DeviceIdentity
	token    string
	hostID   string
	conn     string
	noise    *linkproto.NoiseSession
	in, out  linkproto.SecureMessageCodec
	counter  int64
	frames   chan *linkproto.Frame
	closed   chan struct{}
	rejected chan string
	events   chan linkproto.Payload
	replies  sync.Map
	hostName string
}

func newIdentity(t *testing.T) linkproto.DeviceIdentity {
	t.Helper()
	keys, err := linkproto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	id, _ := linkproto.DeviceIDFor(keys.PublicKey)
	return linkproto.DeviceIdentity{DeviceID: id, PublicKey: keys.PublicKey, PrivateKey: keys.PrivateKey}
}

// dialPhone connects and requests the host; it does not start the handshake.
func dialPhone(t *testing.T, relay *fakeRelay, host linkproto.DeviceIdentity, self linkproto.DeviceIdentity) *testPhone {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, relay.url(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(linkproto.MaxRelayFrameBytes)
	token, _ := linkproto.RandomToken(32)
	ph := &testPhone{t: t, ws: ws, self: self, token: token, hostID: host.DeviceID, frames: make(chan *linkproto.Frame, 4096),
		closed: make(chan struct{}), rejected: make(chan string, 4), events: make(chan linkproto.Payload, 4096)}
	t.Cleanup(func() { _ = ws.CloseNow() })
	go func() {
		defer close(ph.closed)
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			frame, err := linkproto.DecodeControlFrame(data, linkproto.Limits{})
			if err != nil {
				return
			}
			if frame.Type == "connect.rejected" || frame.Type == "error" {
				code, _ := frame.Payload.Str("code")
				ph.rejected <- code
				continue
			}
			ph.frames <- frame
		}
	}()
	ph.control("hello", map[string]any{"role": "client", "deviceId": self.DeviceID, "identityKey": self.PublicKey, "accessToken": token,
		"protocols": []int{1}, "capabilities": []string{linkproto.RelayCapability}})
	ph.expect("hello.ack")
	ph.control("connect.request", map[string]string{"hostDeviceId": host.DeviceID})
	return ph
}

func (ph *testPhone) control(typ string, payload any) {
	data, _, err := linkproto.EncodeControlFrame(typ, payload, linkproto.Limits{})
	if err != nil {
		ph.t.Fatal(err)
	}
	if err := ph.ws.Write(context.Background(), websocket.MessageText, data); err != nil {
		ph.t.Fatal(err)
	}
}

func (ph *testPhone) expect(typ string) *linkproto.Frame {
	ph.t.Helper()
	select {
	case frame := <-ph.frames:
		if frame.Type != typ {
			ph.t.Fatalf("got %s, want %s", frame.Type, typ)
		}
		return frame
	case code := <-ph.rejected:
		ph.t.Fatalf("rejected with %s while waiting for %s", code, typ)
	case <-time.After(5 * time.Second):
		ph.t.Fatalf("timed out waiting for %s", typ)
	}
	return nil
}

func (ph *testPhone) rejection() string {
	ph.t.Helper()
	select {
	case code := <-ph.rejected:
		return code
	case <-time.After(5 * time.Second):
		ph.t.Fatal("timed out waiting for a rejection")
	}
	return ""
}

// handshake runs Noise IK as the initiator; it returns the error the host answered with.
func (ph *testPhone) handshake(hostKey string, hello linkproto.HandshakeHello) error {
	ph.t.Helper()
	accepted := ph.expect("connect.accepted")
	ph.conn, _ = accepted.Payload.Str("connectionId")
	prologue, _ := linkproto.Prologue(ph.conn, ph.hostID, ph.self.DeviceID)
	noise, err := linkproto.NewNoiseSession(linkproto.NoiseOptions{Initiator: true,
		Local: linkproto.KeyPair{PublicKey: ph.self.PublicKey, PrivateKey: ph.self.PrivateKey}, RemoteKey: hostKey, Prologue: prologue})
	if err != nil {
		ph.t.Fatal(err)
	}
	ph.noise = noise
	payload, _ := linkproto.EncodeHandshakeHello(hello)
	message, err := noise.WriteHandshake(payload)
	if err != nil {
		ph.t.Fatal(err)
	}
	ph.control("secure.handshake", map[string]any{"connectionId": ph.conn, "targetDeviceId": ph.hostID, "step": 1, "data": linkproto.ToBase64URL(message)})
	select {
	case frame := <-ph.frames:
		data, _ := frame.Payload.Str("data")
		raw, _ := linkproto.FromBase64URL(data)
		reply, err := noise.ReadHandshake(raw)
		if err != nil {
			ph.t.Fatal(err)
		}
		h, _ := linkproto.DecodeHandshakeHello(reply)
		if h.Name != nil {
			ph.hostName = *h.Name
		}
		go ph.pump()
		return nil
	case code := <-ph.rejected:
		return errors.New(code)
	case <-time.After(5 * time.Second):
		ph.t.Fatal("handshake timed out")
	}
	return nil
}

func (ph *testPhone) pump() {
	for frame := range ph.frames {
		if frame.Type != "relay" {
			continue
		}
		text, _ := frame.Payload.Str("ciphertext")
		raw, _ := linkproto.FromBase64URL(text)
		plain, err := ph.noise.Decrypt(raw)
		if err != nil {
			ph.t.Errorf("phone could not decrypt: %v", err)
			return
		}
		message, err := ph.in.Decode(plain)
		if err != nil {
			ph.t.Errorf("phone could not join fragments: %v", err)
			return
		}
		if message == nil {
			continue
		}
		m, err := linkproto.DecodeMessage(message)
		if err != nil {
			ph.t.Errorf("phone got an invalid message: %v", err)
			return
		}
		if m.Type == "event" {
			ph.events <- m.Payload
			continue
		}
		id, _ := m.Payload.Str("requestId")
		if waiter, ok := ph.replies.LoadAndDelete(id); ok {
			waiter.(chan *linkproto.Message) <- m
		}
	}
}

// sendRaw encrypts one tunnel message with the given counter.
func (ph *testPhone) sendRaw(message []byte, counter int64) {
	frames, err := ph.out.Encode(message)
	if err != nil {
		ph.t.Fatal(err)
	}
	for _, frame := range frames {
		cipher, err := ph.noise.Encrypt(frame)
		if err != nil {
			ph.t.Fatal(err)
		}
		ph.control("relay", map[string]any{"connectionId": ph.conn, "targetDeviceId": ph.hostID, "counter": counter, "ciphertext": linkproto.ToBase64URL(cipher)})
		counter++
	}
	ph.counter = counter
}

func (ph *testPhone) rpc(method string, params any) *linkproto.Message {
	ph.t.Helper()
	data, id, err := linkproto.EncodeMessage("rpc.request", map[string]any{"method": method, "params": params})
	if err != nil {
		ph.t.Fatal(err)
	}
	reply := make(chan *linkproto.Message, 1)
	ph.replies.Store(id, reply)
	ph.sendRaw(data, ph.counter)
	select {
	case m := <-reply:
		return m
	case code := <-ph.rejected:
		ph.t.Fatalf("%s: tunnel closed with %s", method, code)
	case <-time.After(10 * time.Second):
		ph.t.Fatalf("%s timed out", method)
	}
	return nil
}

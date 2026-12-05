package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

// ClientOptions name the exact peer and Noise identity the controller trusts.
type ClientOptions struct {
	URL          string
	Identity     linkproto.DeviceIdentity
	AccessToken  string
	AccountToken string
	PeerID       string
	PeerKey      string
	Hello        linkproto.HandshakeHello
}

// Client is one authenticated Noise initiator over the shared relay protocol.
type Client struct {
	opts       ClientOptions
	wire       relayConn
	limits     linkproto.Limits
	connection string
	noise      *linkproto.NoiseSession
	in, out    linkproto.SecureMessageCodec
	last       float64
	counter    int64

	sendMu  sync.Mutex
	mu      sync.Mutex
	waiters map[string]chan *linkproto.Message
	done    chan struct{}
	failure error
}

// DialClient performs relay registration and mutual Noise authentication.
func DialClient(ctx context.Context, opts ClientOptions) (*Client, error) {
	if id, err := linkproto.DeviceIDFor(opts.PeerKey); err != nil || id != opts.PeerID {
		return nil, errors.New("the paired computer identity is invalid")
	}
	if opts.AccountToken != "" {
		relay, err := relayaccount.ServerURL(opts.URL)
		if err != nil {
			return nil, err
		}
		opts.URL = relay
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ws, response, err := websocket.Dial(dialCtx, opts.URL, &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, &CallError{Code: "SERVER_UNREACHABLE", Message: "Could not connect to the computer relay."}
	}
	ws.SetReadLimit(linkproto.MaxRelayFrameBytes)
	c := &Client{
		opts: opts, wire: relayConn{ws: ws}, last: -1,
		waiters: make(map[string]chan *linkproto.Message), done: make(chan struct{}),
	}
	if err := c.handshake(dialCtx); err != nil {
		c.stop(err)
		return nil, err
	}
	go c.receive()
	return c, nil
}

func (c *Client) handshake(ctx context.Context) error {
	offered := []string{linkproto.RelayCapability}
	greeting := map[string]any{
		"role": "client", "deviceId": c.opts.Identity.DeviceID, "identityKey": c.opts.Identity.PublicKey,
		"accessToken": c.opts.AccessToken, "protocols": []int{linkproto.ProtocolVersion},
	}
	if c.opts.AccountToken != "" {
		greeting["accountToken"] = c.opts.AccountToken
		offered = append(offered, linkproto.AccountCapability)
	}
	greeting["capabilities"] = offered
	if err := c.sendControl(ctx, "hello", greeting); err != nil {
		return err
	}
	ack, err := c.expect(ctx, "hello.ack")
	if err != nil {
		return err
	}
	protocol, _ := ack.Num("protocol")
	selected, valid := ack.Strings("capabilities")
	negotiated := linkproto.AcceptNegotiatedCapabilities(offered, selected, valid)
	if protocol != linkproto.ProtocolVersion || !slices.Contains(negotiated, linkproto.RelayCapability) {
		return errors.New("the relay does not support the computer protocol")
	}
	c.limits = linkproto.Limits{
		Control: linkproto.LimitOf(ack["maxControlFrameBytes"], ack.Has("maxControlFrameBytes")),
		Relay:   linkproto.LimitOf(ack["maxRelayFrameBytes"], ack.Has("maxRelayFrameBytes")),
	}
	request := map[string]any{"hostDeviceId": c.opts.PeerID}
	if c.opts.AccountToken != "" {
		if !slices.Contains(negotiated, linkproto.AccountCapability) {
			return errors.New("the relay did not authenticate this account device")
		}
		request["account"] = true
	}
	if err := c.sendControl(ctx, "connect.request", request); err != nil {
		return err
	}
	accepted, err := c.expect(ctx, "connect.accepted")
	if err != nil {
		return err
	}
	c.connection, _ = accepted.Str("connectionId")
	prologue, err := linkproto.Prologue(c.connection, c.opts.PeerID, c.opts.Identity.DeviceID)
	if err != nil {
		return err
	}
	c.noise, err = linkproto.NewNoiseSession(linkproto.NoiseOptions{
		Initiator: true, Local: linkproto.KeyPair{PublicKey: c.opts.Identity.PublicKey, PrivateKey: c.opts.Identity.PrivateKey},
		RemoteKey: c.opts.PeerKey, Prologue: prologue,
	})
	if err != nil {
		return err
	}
	hello, err := linkproto.EncodeHandshakeHello(c.opts.Hello)
	if err != nil {
		return err
	}
	data, err := c.noise.WriteHandshake(hello)
	if err != nil {
		return err
	}
	if err := c.sendControl(ctx, "secure.handshake", map[string]any{
		"connectionId": c.connection, "targetDeviceId": c.opts.PeerID, "step": 1, "data": linkproto.ToBase64URL(data),
	}); err != nil {
		return err
	}
	reply, err := c.expect(ctx, "secure.handshake")
	if err != nil {
		return err
	}
	step, _ := reply.Num("step")
	if step != 2 || !c.fromPeer(reply) {
		return errors.New("the relay returned an unexpected handshake")
	}
	encoded, _ := reply.Str("data")
	ciphertext, err := linkproto.FromBase64URL(encoded)
	if err != nil {
		return err
	}
	verified, err := c.noise.ReadHandshake(ciphertext)
	if err != nil {
		return err
	}
	_, err = linkproto.DecodeHandshakeHello(verified)
	return err
}

func (c *Client) expect(ctx context.Context, kind string) (linkproto.Payload, error) {
	for {
		frame, err := c.read(ctx)
		if err != nil {
			return nil, err
		}
		switch frame.Type {
		case kind:
			return frame.Payload, nil
		case "ping":
			if err := c.sendControl(ctx, "pong", frame.RawPayload); err != nil {
				return nil, err
			}
		case "pong":
		default:
			return nil, errors.New("the relay protocol is out of order")
		}
	}
}

func (c *Client) read(ctx context.Context) (*linkproto.Frame, error) {
	kind, data, err := c.wire.ws.Read(ctx)
	if err != nil {
		return nil, &CallError{Code: "CONNECTION_FAILED", Message: "The computer transport closed."}
	}
	if kind != websocket.MessageText {
		return nil, errors.New("the relay sent a non-text control frame")
	}
	frame, err := linkproto.DecodeControlFrame(data, c.limits)
	if err != nil {
		return nil, err
	}
	if frame.Type == "error" || frame.Type == "connect.rejected" {
		return nil, frameFailure(frame.Payload)
	}
	return frame, nil
}

func frameFailure(p linkproto.Payload) error {
	code, _ := p.Str("code")
	message, _ := p.Str("message")
	if message == "" {
		message = "The computer rejected the connection."
	}
	return &CallError{Code: code, Message: message}
}

func (c *Client) sendControl(ctx context.Context, kind string, payload any) error {
	data, _, err := linkproto.EncodeControlFrame(kind, payload, c.limits)
	if err != nil {
		return err
	}
	wireBytes := 0
	if kind == "relay" {
		wireBytes = len(data)
	}
	return c.wire.write(ctx, data, wireBytes)
}

func (c *Client) fromPeer(p linkproto.Payload) bool {
	peer, _ := p.Str("targetDeviceId")
	connection, _ := p.Str("connectionId")
	return peer == c.opts.Identity.DeviceID && connection == c.connection
}

func (c *Client) receive() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), serverSilence)
		frame, err := c.read(ctx)
		if err == nil {
			switch frame.Type {
			case "ping":
				err = c.sendControl(ctx, "pong", frame.RawPayload)
			case "pong":
			default:
				err = c.deliver(frame)
			}
		}
		cancel()
		if err != nil {
			c.stop(err)
			return
		}
	}
}

func (c *Client) deliver(frame *linkproto.Frame) error {
	p := frame.Payload
	counter, valid := p.Num("counter")
	if frame.Type != "relay" || !c.fromPeer(p) || !valid || !linkproto.IsSafeInteger(counter) || counter <= c.last {
		return errors.New("the computer relay returned a frame out of order")
	}
	c.last = counter
	raw, _ := p.Str("ciphertext")
	ciphertext, err := linkproto.FromBase64URL(raw)
	if err != nil {
		return err
	}
	plaintext, err := c.noise.Decrypt(ciphertext)
	if err != nil {
		return err
	}
	data, err := c.in.Decode(plaintext)
	if err != nil || data == nil {
		return err
	}
	message, err := linkproto.DecodeMessage(data)
	if err != nil {
		return err
	}
	if message.Type == "rpc.response" || message.Type == "rpc.error" {
		id, _ := message.Payload.Str("requestId")
		c.mu.Lock()
		if ch := c.waiters[id]; ch != nil {
			delete(c.waiters, id)
			ch <- message
		}
		c.mu.Unlock()
	}
	return nil
}

func (c *Client) send(ctx context.Context, data []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	frames, err := c.out.Encode(data)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		ciphertext, err := c.noise.Encrypt(frame)
		if err != nil {
			return err
		}
		// Once a nonce is consumed, a failed outbound frame closes the channel.
		err = c.sendControl(ctx, "relay", map[string]any{
			"connectionId": c.connection, "targetDeviceId": c.opts.PeerID,
			"counter": c.counter, "ciphertext": linkproto.ToBase64URL(ciphertext),
		})
		if err != nil {
			c.stop(err)
			return err
		}
		c.counter++
	}
	return nil
}

// Call sends one RPC. Neither cancellation nor an ambiguous reply is retried.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	data, id, err := linkproto.EncodeMessage("rpc.request", map[string]any{"method": method, "params": params})
	if err != nil {
		return nil, err
	}
	ch := make(chan *linkproto.Message, 1)
	c.mu.Lock()
	err = c.failure
	if err == nil && len(c.waiters) >= maxCallsPerTunnel {
		err = errors.New("too many requests to this computer")
	}
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.waiters[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.waiters, id)
		c.mu.Unlock()
	}()
	if err := c.send(ctx, data); err != nil {
		return nil, err
	}
	select {
	case message := <-ch:
		if message.Type == "rpc.error" {
			return nil, frameFailure(message.Payload)
		}
		result := message.Payload["result"]
		if result == nil {
			result = json.RawMessage("null")
		}
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return nil, c.failure
	}
}

// Done closes when the peer or controller drops the tunnel.
func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) stop(err error) {
	c.mu.Lock()
	if c.failure != nil {
		c.mu.Unlock()
		return
	}
	c.failure = err
	close(c.done)
	c.mu.Unlock()
	_ = c.wire.ws.CloseNow()
	if c.noise != nil {
		c.noise.Destroy()
	}
}

// Close tears down the relay connection and all pending requests.
func (c *Client) Close() { c.stop(errors.New("the computer transport closed")) }

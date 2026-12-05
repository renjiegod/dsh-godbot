// Package link is the computer's end of the Godbot phone link: one control connection
// to the relay, a Noise IK responder per phone, RPC over the encrypted tunnels, the
// paired-device registry, push and the team wiring (phone.go). It ports
// src/link/host.ts and src/host/team-runtime/core/phone.js; the wire format is in
// pkg/linkproto and godbot-server docs/protocol.md.
package link

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

// Status is where the control connection stands.
type Status string

const (
	StatusStopped    Status = "stopped"
	StatusConnecting Status = "connecting"
	StatusOnline     Status = "online"
	StatusOffline    Status = "offline"
)

const (
	defaultMaxTunnels    = 16
	maxCallsPerTunnel    = 32
	maxEmitPending       = 64
	serverSilence        = 75 * time.Second
	silenceCheck         = 15 * time.Second
	pushResultTimeout    = 15 * time.Second
	writeTimeout         = 10 * time.Second
	dialTimeout          = 15 * time.Second
	defaultRetryMin      = time.Second
	defaultRetryMax      = 60 * time.Second
	maxPushTTLSeconds    = 2_419_200
	maxCollapseKeyLength = 64
)

// Request identifies the tunnel a call came through.
type Request struct {
	// TunnelID is valid only for this authenticated tunnel instance.
	TunnelID    string
	DeviceID    string
	AccountKind string
}

// CallError is an RPC failure with a code the phone sees.
type CallError struct {
	Code    string
	Message string
}

func (e *CallError) Error() string { return e.Message }

// PushResult is the relay's answer to push.send, or the link's own failure code:
// PUSH_UNAVAILABLE, INVALID_MESSAGE, TIMEOUT or CONNECTION_FAILED.
type PushResult struct {
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
}

// PushOptions are push.send's optional fields.
type PushOptions struct {
	CollapseKey string
	TTLSeconds  *int
}

// HostOptions configure a HostLink.
type HostOptions struct {
	URL         string
	Identity    linkproto.DeviceIdentity
	AccessToken string
	// AccountToken makes this listener accept only signed account connections.
	AccountToken  string
	AccountAdmits func(deviceID, identityKey, kind, accountDeviceID, signature string) bool
	// Name goes to phones inside the encrypted handshake; nil sends none.
	Name *string
	// Admits reports whether a device may start a handshake.
	Admits func(deviceID, identityKey string) bool
	// Authorize is the final check, with what the phone sent inside the handshake.
	Authorize func(deviceID, identityKey string, hello linkproto.HandshakeHello) bool
	// Handle runs one call; ctx ends when the phone's tunnel closes.
	Handle func(ctx context.Context, method string, params json.RawMessage, request Request) (any, error)
	// MaxTunnels defaults to 16.
	MaxTunnels int
	// RetryMin and RetryMax bound the reconnect backoff (default 1 s and 60 s).
	RetryMin, RetryMax time.Duration
	OnStatus           func(Status)
	// OnReadyCount reports how many phones hold a ready tunnel, on each change.
	OnReadyCount   func(int)
	OnTunnelClosed func(deviceID, tunnelID string)
	FeedAllowed    func(deviceID string) bool
	// Push offers the push extension; OnPushAvailable reports the relay's answer.
	Push            bool
	OnPushAvailable func(bool)
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

type stage int

const (
	stageAccepted stage = iota
	stageHandshake
	stageReady
)

type outbound struct {
	control []byte // a ready control frame (the handshake reply)
	message []byte // a tunnel message to encrypt
	event   bool
}

type tunnel struct {
	id           string
	connectionID string
	deviceID     string
	identityKey  string
	accountKind  string
	noise        *linkproto.NoiseSession
	conn         *relayConn
	ctx          context.Context
	cancel       context.CancelFunc

	// Guarded by HostLink.mu.
	stage stage

	// Read loop only.
	incoming    linkproto.SecureMessageCodec
	lastCounter float64

	// Sender goroutine only.
	outgoing linkproto.SecureMessageCodec
	counter  int64

	mu          sync.Mutex
	calls       map[string]bool
	queue       []outbound
	emitPending int
	signal      chan struct{}
}

type relayConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	paceMu  sync.Mutex
	next    time.Time
}

// HostLink keeps one control connection to the relay, answers phones as the Noise
// responder and runs their calls. It sends a reply once and never repeats a call.
type HostLink struct {
	opts HostOptions
	log  *slog.Logger

	mu             sync.Mutex
	tunnels        map[string]*tunnel
	conn           *relayConn
	limits         linkproto.Limits
	status         Status
	statusChanged  chan struct{}
	lastError      string
	pushNegotiated bool
	pushWaiters    map[string]chan PushResult
	running        bool
	cancel         context.CancelFunc
	done           chan struct{}
}

// NewHostLink checks the identity and builds a stopped link.
func NewHostLink(opts HostOptions) (*HostLink, error) {
	id, err := linkproto.DeviceIDFor(opts.Identity.PublicKey)
	if err != nil || id != opts.Identity.DeviceID {
		return nil, errors.New("the computer's device id does not match its identity key")
	}
	if opts.AccountToken != "" {
		relay, err := relayaccount.ServerURL(opts.URL)
		if err != nil {
			return nil, err
		}
		opts.URL = relay
		// The account token may only be sent to the selected relay.
		accountHTTP := &http.Client{}
		if opts.HTTPClient != nil {
			*accountHTTP = *opts.HTTPClient
		}
		accountHTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		opts.HTTPClient = accountHTTP
	}
	if opts.MaxTunnels <= 0 {
		opts.MaxTunnels = defaultMaxTunnels
	}
	if opts.RetryMin <= 0 {
		opts.RetryMin = defaultRetryMin
	}
	if opts.RetryMax < opts.RetryMin {
		opts.RetryMax = max(defaultRetryMax, opts.RetryMin)
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &HostLink{
		opts: opts, log: logger, tunnels: map[string]*tunnel{}, status: StatusStopped,
		statusChanged: make(chan struct{}), pushWaiters: map[string]chan PushResult{},
	}, nil
}

// Status is where the control connection stands.
func (h *HostLink) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

// Error is why the last connect attempt failed, for surfaces that show "offline".
func (h *HostLink) Error() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastError
}

// PushAvailable reports whether the relay took the push extension on this connection.
func (h *HostLink) PushAvailable() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pushNegotiated
}

// Start runs the connect loop until Stop or ctx ends.
func (h *HostLink) Start(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return
	}
	h.running = true
	ctx, h.cancel = context.WithCancel(ctx)
	h.done = make(chan struct{})
	go h.loop(ctx, h.done)
}

// Stop closes the connection and waits for the loop to end.
func (h *HostLink) Stop() {
	h.mu.Lock()
	cancel, done := h.cancel, h.done
	h.running = false
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// WaitOnline waits until the relay accepted this computer.
func (h *HostLink) WaitOnline(ctx context.Context) error {
	for {
		h.mu.Lock()
		status, changed := h.status, h.statusChanged
		h.mu.Unlock()
		if status == StatusOnline {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the computer did not reach the relay in time")
		case <-changed:
		}
	}
}

// ConnectedDevices lists the phones with a finished handshake.
func (h *HostLink) ConnectedDevices() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for _, t := range h.tunnels {
		if t.stage == stageReady {
			out = append(out, t.deviceID)
		}
	}
	return out
}

// Disconnect ends every tunnel of a device, for example when the user removes it.
func (h *HostLink) Disconnect(deviceID string) {
	for _, t := range h.tunnelsWhere(func(t *tunnel) bool { return t.deviceID == deviceID }) {
		h.dropTunnel(t, "DEVICE_REVOKED")
	}
}

// DropReady ends every ready tunnel with code; the phones reconnect and read the team
// again. The phone link uses it when it may have missed feed events.
func (h *HostLink) DropReady(code string) {
	for _, t := range h.tunnelsWhere(func(t *tunnel) bool { return t.stage == stageReady }) {
		h.dropTunnel(t, code)
	}
}

// Emit tells every connected phone that something changed. A phone more than 64 events
// behind is dropped; it reconnects and reads the team again.
func (h *HostLink) Emit(event string, data json.RawMessage) {
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	message, _, err := linkproto.EncodeMessage("event", struct {
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}{event, data})
	if err != nil {
		h.log.Warn("phone link event not encoded", "event", event, "error", err.Error())
		return
	}
	for _, t := range h.tunnelsWhere(func(t *tunnel) bool { return t.stage == stageReady }) {
		if t.accountKind == relayaccount.WorkbenchClient || h.opts.FeedAllowed != nil && !h.opts.FeedAllowed(t.deviceID) {
			continue
		}
		t.mu.Lock()
		full := t.emitPending >= maxEmitPending
		if !full {
			t.emitPending++
			t.queue = append(t.queue, outbound{message: message, event: true})
		}
		t.mu.Unlock()
		if full {
			h.dropTunnel(t, "SEND_FAILED")
			continue
		}
		t.wake()
	}
}

// SendPush asks the relay to push one encrypted notification to a phone. It never
// fails: the result carries the relay's code or the link's own.
func (h *HostLink) SendPush(ctx context.Context, targetDeviceID, ciphertext string, options PushOptions) PushResult {
	h.mu.Lock()
	negotiated := h.pushNegotiated
	h.mu.Unlock()
	if !negotiated {
		return PushResult{Code: "PUSH_UNAVAILABLE"}
	}
	if ciphertext == "" || len(ciphertext) > linkproto.MaxPushCiphertext {
		return PushResult{Code: "INVALID_MESSAGE"}
	}
	payload := map[string]any{"targetDeviceId": targetDeviceID, "ciphertext": ciphertext}
	if options.CollapseKey != "" {
		payload["collapseKey"] = truncateUnits(options.CollapseKey, maxCollapseKeyLength)
	}
	if options.TTLSeconds != nil {
		payload["ttlSeconds"] = max(0, min(maxPushTTLSeconds, *options.TTLSeconds))
	}
	result := make(chan PushResult, 1)
	id, err := h.sendControl("push.send", payload, func(id string) { h.pushWaiters[id] = result })
	if err != nil {
		h.mu.Lock()
		delete(h.pushWaiters, id)
		h.mu.Unlock()
		return PushResult{Code: "PUSH_UNAVAILABLE"}
	}
	timer := time.NewTimer(pushResultTimeout)
	defer timer.Stop()
	select {
	case r := <-result:
		return r
	case <-timer.C:
	case <-ctx.Done():
	}
	h.mu.Lock()
	delete(h.pushWaiters, id)
	h.mu.Unlock()
	select {
	case r := <-result:
		return r
	default:
		return PushResult{Code: "TIMEOUT"}
	}
}

func (h *HostLink) tunnelsWhere(keep func(*tunnel) bool) []*tunnel {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []*tunnel{}
	for _, t := range h.tunnels {
		if keep(t) {
			out = append(out, t)
		}
	}
	return out
}

func (h *HostLink) setStatus(status Status) {
	h.mu.Lock()
	if status == h.status {
		h.mu.Unlock()
		return
	}
	h.status = status
	close(h.statusChanged)
	h.statusChanged = make(chan struct{})
	reason := h.lastError
	h.mu.Unlock()
	if status == StatusOffline && reason != "" {
		h.log.Info("phone link", "status", string(status), "reason", reason)
	} else {
		h.log.Info("phone link", "status", string(status))
	}
	if h.opts.OnStatus != nil {
		h.opts.OnStatus(status)
	}
}

func (h *HostLink) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	delay := h.opts.RetryMin
	for ctx.Err() == nil {
		h.setStatus(StatusConnecting)
		reached := h.connectOnce(ctx)
		h.dropAll()
		if ctx.Err() != nil {
			break
		}
		h.setStatus(StatusOffline)
		if reached {
			delay = h.opts.RetryMin
		}
		wait := time.Duration(float64(delay) * (0.8 + rand.Float64()*0.4))
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		delay = min(delay*2, h.opts.RetryMax)
	}
	h.setStatus(StatusStopped)
}

// connectOnce runs one control connection; it returns when the connection closes, with
// whether the relay accepted this computer.
func (h *HostLink) connectOnce(ctx context.Context) bool {
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	ws, _, err := websocket.Dial(dialCtx, h.opts.URL, &websocket.DialOptions{
		HTTPClient: h.opts.HTTPClient, CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		h.setError("The Server did not answer the connection.")
		return false
	}
	ws.SetReadLimit(linkproto.MaxRelayFrameBytes)
	conn := &relayConn{ws: ws}
	h.mu.Lock()
	h.conn = conn
	h.limits = linkproto.Limits{}
	h.mu.Unlock()

	connCtx, cancel := context.WithCancel(ctx)
	var lastHeard atomic.Int64
	lastHeard.Store(time.Now().UnixMilli())
	watchdog := make(chan struct{})
	go func() {
		defer close(watchdog)
		ticker := time.NewTicker(silenceCheck)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if time.Since(time.UnixMilli(lastHeard.Load())) > serverSilence {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-watchdog
		_ = ws.CloseNow()
		h.mu.Lock()
		if h.conn == conn {
			h.conn = nil
		}
		h.mu.Unlock()
		h.settlePushes("CONNECTION_FAILED")
	}()

	greeting := map[string]any{
		"role": "host", "deviceId": h.opts.Identity.DeviceID, "identityKey": h.opts.Identity.PublicKey,
		"accessToken": h.opts.AccessToken, "protocols": []int{linkproto.ProtocolVersion}, "capabilities": h.offered(),
	}
	if h.opts.AccountToken != "" {
		greeting["accountToken"] = h.opts.AccountToken
	}
	if _, err := h.sendControl("hello", greeting, nil); err != nil {
		h.setError("The Server did not answer the connection.")
		return false
	}
	accepted := false
	for {
		kind, data, err := ws.Read(connCtx)
		if err != nil {
			break
		}
		lastHeard.Store(time.Now().UnixMilli())
		if reason := h.receive(kind, data, &accepted); reason != "" {
			h.setError(reason)
			break
		}
	}
	if !accepted && h.Error() == "" {
		h.setError("The Server closed the connection.")
	}
	return accepted
}

func (h *HostLink) setError(message string) {
	h.mu.Lock()
	h.lastError = message
	h.mu.Unlock()
}

func (h *HostLink) offered() []string {
	capabilities := []string{linkproto.RelayCapability}
	if h.opts.Push {
		capabilities = append(capabilities, linkproto.PushCapability)
	}
	if h.opts.AccountToken != "" {
		capabilities = append(capabilities, linkproto.AccountCapability)
	}
	return capabilities
}

// receive handles one frame from the relay. It returns why the connection must end
// (as the settings page shows it), or "" to go on.
func (h *HostLink) receive(kind websocket.MessageType, data []byte, accepted *bool) string {
	if kind != websocket.MessageText {
		return "Control frames must be text."
	}
	h.mu.Lock()
	limits := h.limits
	h.mu.Unlock()
	frame, err := linkproto.DecodeControlFrame(data, limits)
	if err != nil {
		return "The Server sent an invalid frame."
	}
	if frame.Type == "hello.ack" {
		if reason := h.acceptHello(frame.Payload); reason != "" {
			return reason
		}
		*accepted = true
		h.setError("")
		h.setStatus(StatusOnline)
		return ""
	}
	if !*accepted {
		return "The Server did not answer hello first."
	}
	h.handleFrame(frame)
	return ""
}

func (h *HostLink) acceptHello(p linkproto.Payload) string {
	if v, ok := p.Num("protocol"); !ok || v != linkproto.ProtocolVersion {
		return "The Server chose an unsupported protocol."
	}
	selected, ok := p.Strings("capabilities")
	negotiated := linkproto.AcceptNegotiatedCapabilities(h.offered(), selected, ok)
	relay, push := false, false
	for _, item := range negotiated {
		relay = relay || item == linkproto.RelayCapability
		push = push || item == linkproto.PushCapability
	}
	if !relay {
		return "The Server does not relay."
	}
	if h.opts.AccountToken != "" && !slices.Contains(negotiated, linkproto.AccountCapability) {
		return "The relay did not authenticate this account device."
	}
	control, hasControl := p["maxControlFrameBytes"]
	relayLimit, hasRelay := p["maxRelayFrameBytes"]
	h.mu.Lock()
	h.limits = linkproto.Limits{Control: linkproto.LimitOf(control, hasControl), Relay: linkproto.LimitOf(relayLimit, hasRelay)}
	h.mu.Unlock()
	h.setPushNegotiated(push)
	return ""
}

func (h *HostLink) setPushNegotiated(available bool) {
	h.mu.Lock()
	changed := available != h.pushNegotiated
	h.pushNegotiated = available
	h.mu.Unlock()
	if changed && h.opts.OnPushAvailable != nil {
		h.opts.OnPushAvailable(available)
	}
}

func (h *HostLink) settlePushes(code string) {
	h.setPushNegotiated(false)
	h.mu.Lock()
	waiters := h.pushWaiters
	h.pushWaiters = map[string]chan PushResult{}
	h.mu.Unlock()
	for _, waiter := range waiters {
		waiter <- PushResult{Code: code}
	}
}

func (h *HostLink) pushResult(p linkproto.Payload) {
	ref, ok := p.Str("ref")
	if !ok {
		return
	}
	h.mu.Lock()
	waiter := h.pushWaiters[ref]
	delete(h.pushWaiters, ref)
	h.mu.Unlock()
	if waiter == nil {
		return
	}
	if okValue, _ := p.Bool("ok"); okValue {
		waiter <- PushResult{OK: true}
		return
	}
	code, isString := p.Str("code")
	if !isString {
		code = "PUSH_FAILED"
	}
	waiter <- PushResult{Code: code}
}

func (h *HostLink) handleFrame(frame *linkproto.Frame) {
	p := frame.Payload
	switch frame.Type {
	case "ping":
		_, _ = h.sendControl("pong", frame.RawPayload, nil)
		return
	case "connect.incoming":
		h.incoming(p)
		return
	case "push.result":
		h.pushResult(p)
		return
	case "error":
		if t := h.tunnelFor(p); t != nil {
			h.dropTunnel(t, "")
		}
		return
	case "secure.handshake", "relay":
	default:
		return
	}
	t := h.tunnelFor(p)
	if t == nil {
		return
	}
	if target, _ := p.Str("targetDeviceId"); target != h.opts.Identity.DeviceID {
		h.dropTunnel(t, "INVALID_MESSAGE")
		return
	}
	var err error
	if frame.Type == "secure.handshake" {
		err = h.handshake(t, p)
	} else {
		err = h.relay(t, p)
	}
	if err != nil {
		code := "INVALID_MESSAGE"
		var te *tunnelError
		if errors.As(err, &te) {
			code = te.code
		}
		h.dropTunnel(t, code)
	}
}

type tunnelError struct{ code, message string }

func (e *tunnelError) Error() string { return e.message }

func (h *HostLink) tunnelFor(p linkproto.Payload) *tunnel {
	id, ok := p.Str("connectionId")
	if !ok {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tunnels[id]
}

func (h *HostLink) incoming(p linkproto.Payload) {
	connectionID, ok := p.Str("connectionId")
	if !ok || connectionID == "" {
		return
	}
	reject := func(code string) {
		_, _ = h.sendControl("connect.rejected", map[string]string{"connectionId": connectionID, "code": code, "message": code}, nil)
	}
	clientID, idOK := p.Str("clientDeviceId")
	clientKey, keyOK := p.Str("clientIdentityKey")
	valid := false
	if idOK && keyOK {
		derived, err := linkproto.DeviceIDFor(clientKey)
		valid = err == nil && derived == clientID
	}
	h.mu.Lock()
	_, exists := h.tunnels[connectionID]
	busy := len(h.tunnels) >= h.opts.MaxTunnels
	conn := h.conn
	h.mu.Unlock()
	if !valid || exists {
		reject("INVALID_MESSAGE")
		return
	}
	if busy {
		reject("HOST_BUSY")
		return
	}
	accountKind := ""
	if h.opts.AccountToken != "" {
		var account struct {
			DeviceID  string `json:"deviceId"`
			Kind      string `json:"kind"`
			Signature string `json:"signature"`
		}
		if json.Unmarshal(p["account"], &account) != nil ||
			h.opts.AccountAdmits == nil || !h.opts.AccountAdmits(clientID, clientKey, account.Kind, account.DeviceID, account.Signature) {
			reject("NOT_PAIRED")
			return
		}
		accountKind = account.Kind
	} else if !h.opts.Admits(clientID, clientKey) {
		reject("NOT_PAIRED")
		return
	}
	prologue, err := linkproto.Prologue(connectionID, h.opts.Identity.DeviceID, clientID)
	if err != nil {
		reject("INVALID_MESSAGE")
		return
	}
	session, err := linkproto.NewNoiseSession(linkproto.NoiseOptions{
		Local:     linkproto.KeyPair{PublicKey: h.opts.Identity.PublicKey, PrivateKey: h.opts.Identity.PrivateKey},
		RemoteKey: clientKey, Prologue: prologue,
	})
	if err != nil {
		reject("INVALID_MESSAGE")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &tunnel{
		id: uuid.NewString(), connectionID: connectionID, deviceID: clientID, identityKey: clientKey, accountKind: accountKind,
		noise: session, conn: conn, ctx: ctx, cancel: cancel, stage: stageAccepted, lastCounter: -1,
		calls: map[string]bool{}, signal: make(chan struct{}, 1),
	}
	h.mu.Lock()
	if h.conn != conn || conn == nil {
		h.mu.Unlock()
		cancel()
		return
	}
	h.tunnels[connectionID] = t
	h.mu.Unlock()
	go h.sender(t)
	_, _ = h.sendControl("connect.accepted", map[string]string{"connectionId": connectionID}, nil)
}

func (h *HostLink) handshake(t *tunnel, p linkproto.Payload) error {
	step, _ := p.Num("step")
	data, isString := p.Str("data")
	h.mu.Lock()
	inOrder := step == 1 && t.stage == stageAccepted && isString
	if inOrder {
		t.stage = stageHandshake
	}
	h.mu.Unlock()
	if !inOrder {
		return &tunnelError{"INVALID_MESSAGE", "Handshake out of order."}
	}
	failed := &tunnelError{"HANDSHAKE_FAILED", "The secure handshake failed."}
	message, err := linkproto.FromBase64URL(data)
	if err != nil {
		return failed
	}
	payload, err := t.noise.ReadHandshake(message)
	if err != nil {
		return failed
	}
	hello, err := linkproto.DecodeHandshakeHello(payload)
	if err != nil {
		return failed
	}
	// Noise verified possession of the same device key admitted above.
	allowed := t.accountKind != ""
	if !allowed {
		allowed = h.opts.Authorize(t.deviceID, t.identityKey, hello)
	}
	if !h.current(t) {
		return nil
	}
	if !allowed {
		return &tunnelError{"NOT_PAIRED", "The phone is not paired."}
	}
	reply, err := linkproto.EncodeHandshakeHello(linkproto.HandshakeHello{Name: h.opts.Name})
	if err != nil {
		return failed
	}
	answer, err := t.noise.WriteHandshake(reply)
	if err != nil {
		return failed
	}
	h.mu.Lock()
	limits := h.limits
	h.mu.Unlock()
	frame, _, err := linkproto.EncodeControlFrame("secure.handshake", map[string]any{
		"connectionId": t.connectionID, "targetDeviceId": t.deviceID, "step": 2, "data": linkproto.ToBase64URL(answer),
	}, limits)
	if err != nil {
		return failed
	}
	// The reply is the tunnel's first frame: events queued after it follow it, so the
	// relay never sees a relay frame before the link is ready.
	t.mu.Lock()
	t.queue = append([]outbound{{control: frame}}, t.queue...)
	t.mu.Unlock()
	h.mu.Lock()
	if h.tunnels[t.connectionID] != t {
		h.mu.Unlock()
		return nil
	}
	t.stage = stageReady
	count := h.readyCountLocked()
	h.mu.Unlock()
	t.wake()
	if h.opts.OnReadyCount != nil {
		h.opts.OnReadyCount(count)
	}
	return nil
}

func (h *HostLink) relay(t *tunnel, p linkproto.Payload) error {
	counter, isNumber := p.Num("counter")
	ciphertext, isString := p.Str("ciphertext")
	h.mu.Lock()
	ready := t.stage == stageReady
	h.mu.Unlock()
	if !ready || !isNumber || !linkproto.IsSafeInteger(counter) || counter <= t.lastCounter || !isString {
		return &tunnelError{"INVALID_MESSAGE", "Relay frame out of order."}
	}
	t.lastCounter = counter
	data, err := linkproto.FromBase64URL(ciphertext)
	if err != nil {
		return err
	}
	frame, err := t.noise.Decrypt(data)
	if err != nil {
		return err
	}
	plain, err := t.incoming.Decode(frame)
	if err != nil || plain == nil {
		return err
	}
	message, err := linkproto.DecodeMessage(plain)
	if err != nil {
		return err
	}
	h.serve(t, message)
	return nil
}

func (h *HostLink) serve(t *tunnel, message *linkproto.Message) {
	if message.Type != "rpc.request" {
		return
	}
	requestID := message.ID
	method, _ := message.Payload.Str("method")
	t.mu.Lock()
	if t.calls[requestID] {
		t.mu.Unlock()
		return
	}
	busy := len(t.calls) >= maxCallsPerTunnel
	if method != "" && !busy {
		t.calls[requestID] = true
	}
	t.mu.Unlock()
	if method == "" {
		h.reply(t, "rpc.error", map[string]any{"requestId": requestID, "code": "INVALID_REQUEST", "message": "The call has no method."})
		return
	}
	if busy {
		h.reply(t, "rpc.error", map[string]any{"requestId": requestID, "code": "RATE_LIMITED", "message": "Too many calls at once.", "retryable": true})
		return
	}
	params := message.Payload["params"]
	go func() {
		result, err := h.call(t, method, params)
		t.mu.Lock()
		delete(t.calls, requestID)
		t.mu.Unlock()
		if t.ctx.Err() != nil || !h.current(t) {
			return
		}
		if err != nil {
			code := "HOST_ERROR"
			var ce *CallError
			if errors.As(err, &ce) && ce.Code != "" {
				code = ce.Code
			}
			h.reply(t, "rpc.error", map[string]any{"requestId": requestID, "code": code, "message": err.Error()})
			return
		}
		h.reply(t, "rpc.response", map[string]any{"requestId": requestID, "result": result})
	}()
}

func (h *HostLink) call(t *tunnel, method string, params json.RawMessage) (result any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			h.log.Error("phone link call panicked", "method", method)
			result, err = nil, &CallError{"HOST_ERROR", "The computer could not answer the call."}
		}
	}()
	return h.opts.Handle(t.ctx, method, params, Request{TunnelID: t.id, DeviceID: t.deviceID, AccountKind: t.accountKind})
}

func (h *HostLink) reply(t *tunnel, typ string, payload any) {
	message, _, err := linkproto.EncodeMessage(typ, payload)
	if err != nil {
		message, _, _ = linkproto.EncodeMessage("rpc.error", map[string]any{
			"requestId": payload.(map[string]any)["requestId"], "code": "HOST_ERROR", "message": "The answer could not be encoded.",
		})
	}
	t.mu.Lock()
	t.queue = append(t.queue, outbound{message: message})
	t.mu.Unlock()
	t.wake()
}

func (t *tunnel) wake() {
	select {
	case t.signal <- struct{}{}:
	default:
	}
}

// sender writes one tunnel's frames in order: Noise nonces, relay counters and fragment
// ids are not re-entrant.
func (h *HostLink) sender(t *tunnel) {
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-t.signal:
		}
		for {
			t.mu.Lock()
			if len(t.queue) == 0 {
				t.mu.Unlock()
				break
			}
			item := t.queue[0]
			t.queue = t.queue[1:]
			t.mu.Unlock()
			err := h.send(t, item)
			if item.event {
				t.mu.Lock()
				t.emitPending--
				t.mu.Unlock()
			}
			if err != nil {
				h.dropTunnel(t, "SEND_FAILED")
				return
			}
		}
	}
}

func (h *HostLink) send(t *tunnel, item outbound) error {
	if item.control != nil {
		return t.conn.write(t.ctx, item.control, 0)
	}
	frames, err := t.outgoing.Encode(item.message)
	if err != nil {
		return err
	}
	for _, plaintext := range frames {
		h.mu.Lock()
		live := h.tunnels[t.connectionID] == t && h.conn == t.conn
		limits := h.limits
		h.mu.Unlock()
		if !live {
			return errors.New("the tunnel closed")
		}
		ciphertext, err := t.noise.Encrypt(plaintext)
		if err != nil {
			return err
		}
		frame, _, err := linkproto.EncodeControlFrame("relay", map[string]any{
			"connectionId": t.connectionID, "targetDeviceId": t.deviceID, "counter": t.counter,
			"ciphertext": linkproto.ToBase64URL(ciphertext),
		}, limits)
		if err != nil {
			return err
		}
		if err := t.conn.write(t.ctx, frame, len(frame)); err != nil {
			return err
		}
		t.counter++
	}
	return nil
}

// write sends one text frame. Relay frames (wireBytes > 0) are paced across all tunnels
// of the socket under the relay's per-connection limits (512 frames and 8 MiB a
// second), keeping a full frame of headroom for control traffic. ctx (a tunnel's) only
// stops the wait: the write itself has its own deadline, because the WebSocket closes
// the whole connection when a write's context ends, and one phone leaving must not
// disconnect the others.
func (c *relayConn) write(ctx context.Context, frame []byte, wireBytes int) error {
	if wireBytes > 0 {
		due := c.reserve(wireBytes, time.Now())
		if wait := time.Until(due); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	return c.ws.Write(writeCtx, websocket.MessageText, frame)
}

// reserve books the next send slot of the socket for a relay frame of wireBytes and
// returns when it may go: each frame takes 1/511 s or its share of 7 MiB/s, whichever
// is longer (transport.ts waitForRelayCapacity).
func (c *relayConn) reserve(wireBytes int, now time.Time) time.Time {
	perFrame := float64(time.Second) / float64(linkproto.MaxRelayFramesPerSecond-1)
	perByte := float64(time.Second) * float64(wireBytes) / float64(linkproto.MaxRelayBytesPerSecond-linkproto.MaxRelayFrameBytes)
	interval := time.Duration(math.Max(perFrame, perByte))
	c.paceMu.Lock()
	defer c.paceMu.Unlock()
	due := now
	if c.next.After(now) {
		due = c.next
	}
	c.next = due.Add(interval)
	return due
}

// sendControl sends one control frame on the current connection and returns its id.
// register, when set, runs under the lock with the id before the frame is written.
func (h *HostLink) sendControl(typ string, payload any, register func(id string)) (string, error) {
	h.mu.Lock()
	conn, limits := h.conn, h.limits
	if conn == nil {
		h.mu.Unlock()
		return "", errors.New("the relay connection is not open")
	}
	frame, id, err := linkproto.EncodeControlFrame(typ, payload, limits)
	if err == nil && register != nil {
		register(id)
	}
	h.mu.Unlock()
	if err != nil {
		return id, err
	}
	return id, conn.write(context.Background(), frame, 0)
}

func (h *HostLink) current(t *tunnel) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tunnels[t.connectionID] == t
}

func (h *HostLink) readyCountLocked() int {
	n := 0
	for _, t := range h.tunnels {
		if t.stage == stageReady {
			n++
		}
	}
	return n
}

func (h *HostLink) dropTunnel(t *tunnel, code string) {
	h.mu.Lock()
	if h.tunnels[t.connectionID] != t {
		h.mu.Unlock()
		return
	}
	delete(h.tunnels, t.connectionID)
	wasReady := t.stage == stageReady
	count := h.readyCountLocked()
	sameConn := h.conn == t.conn
	h.mu.Unlock()
	if wasReady {
		if h.opts.OnReadyCount != nil {
			h.opts.OnReadyCount(count)
		}
		if h.opts.OnTunnelClosed != nil {
			h.opts.OnTunnelClosed(t.deviceID, t.id)
		}
	}
	t.cancel()
	t.noise.Destroy()
	if code != "" && sameConn {
		_, _ = h.sendControl("connect.rejected", map[string]string{"connectionId": t.connectionID, "code": code, "message": code}, nil)
	}
}

func (h *HostLink) dropAll() {
	for _, t := range h.tunnelsWhere(func(*tunnel) bool { return true }) {
		h.dropTunnel(t, "")
	}
}

// truncateUnits keeps at most n UTF-16 code units, never splitting a surrogate pair.
func truncateUnits(s string, n int) string {
	units := 0
	for i, r := range s {
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if units+width > n {
			return s[:i]
		}
		units += width
	}
	return s
}

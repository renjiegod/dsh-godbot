package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

// The phone link of the team: a paired phone calls the same team endpoints as the
// browser, end to end encrypted through a relay that only forwards. The computer only
// connects out, so it needs no open port.
//
// The phone document (phone.json in the JS host, the "phone" settings row here) keeps
// this computer's identity key, its relay token, the paired phones and the push key
// each phone gave this computer. `godbot migrate` imports it verbatim, so phones paired
// with the JS host reach this one without pairing again.

// Store keeps the phone document.
type Store interface {
	// Load returns the document, or nil when there is none.
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
}

// Team is what a phone reaches through the link.
type Team interface {
	Call(ctx context.Context, caller team.Caller, request team.Request) team.Reply
	FeedHello(ctx context.Context) (team.FeedCursor, error)
}

// Feed is the host's event fan-out.
type Feed interface {
	Subscribe() (events <-chan httpapi.Event, done <-chan struct{}, unsubscribe func())
}

// PhoneOptions configure the phone link.
type PhoneOptions struct {
	Store Store
	// Relay, when set, replaces the stored relay address: for verification copies and
	// development, so a copy of real data never reaches the relay its phones use.
	Relay string
	// ReadOnly returns why this host cannot write the team ("" when it can). While it
	// is read-only and no Relay is set, the link stays off: the host the phones were
	// paired with still runs them, and two hosts with one identity would push each
	// other off the relay.
	ReadOnly func() string
	Hostname string
	Now      func() time.Time
	Logger   *slog.Logger
	// For tests.
	RetryMin, RetryMax time.Duration
	HTTPClient         *http.Client
	// TestReceipt observes only the business outcome of an authenticated bot
	// RPC. It does not get the request, response body or phone identity.
	TestReceipt func(endpoint string, ok bool, code string)
}

const (
	legacyRelay    = "wss://relay.dsbot.app" + linkproto.LinkPath
	pushTTLSeconds = 6 * 60 * 60
)

// Notices worth waking a phone for: what waits on the user, a Bot's own reply and
// finished group work. A member's every group line would be noise.
var pushKinds = map[string]bool{"approval": true, "question": true, "view": true, "message": true, "done": true}

var serverPattern = regexp.MustCompile(`(?i)^wss?://[^\s\x{0B}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}/?#@]+(/[^\s\x{0B}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}?#]*)?$`)

type pairingView struct {
	URI       string `json:"uri"`
	ExpiresAt int64  `json:"expiresAt"`
}

type lastPush struct {
	At   int64  `json:"at"`
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
}

// Phone runs the link for the team.
type Phone struct {
	opts PhoneOptions
	log  *slog.Logger

	mu          sync.Mutex
	loaded      bool
	data        map[string]any
	registry    *Registry
	link        *HostLink
	linkServer  string
	blocked     string
	pairing     *pairingView
	lastPush    map[string]lastPush
	team        Team
	feed        Feed
	ctx         context.Context
	tap         *feedTap
	stopping    []*HostLink
	account     relayaccount.Session
	accountLink *HostLink
	accountTap  *feedTap
}

// NewPhone builds the phone link; Serve starts it.
func NewPhone(opts PhoneOptions) *Phone {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ReadOnly == nil {
		opts.ReadOnly = func() string { return "" }
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Phone{opts: opts, log: logger, lastPush: map[string]lastPush{}}
}

// Serve hands over the team the phones call and the feed they hear, and connects when
// the settings say so. ctx bounds the link.
func (p *Phone) Serve(ctx context.Context, team Team, feed Feed) {
	p.mu.Lock()
	p.team, p.feed, p.ctx = team, feed, ctx
	p.startAccountLocked()
	p.mu.Unlock()
	p.reconcile(ctx)
}

// Close stops the link and waits for it.
func (p *Phone) Close() {
	p.mu.Lock()
	running := p.link
	p.link = nil
	p.untapLocked()
	if p.accountTap != nil {
		p.accountTap.close()
		p.accountTap = nil
	}
	stopping := append(p.stopping, running, p.accountLink)
	p.accountLink = nil
	p.stopping = nil
	p.mu.Unlock()
	for _, l := range stopping {
		if l != nil {
			l.Stop()
		}
	}
}

// WaitOnline waits until the link reached the relay.
func (p *Phone) WaitOnline(ctx context.Context) error {
	p.mu.Lock()
	running := p.link
	p.mu.Unlock()
	if running == nil {
		return errors.New("the phone link is off")
	}
	return running.WaitOnline(ctx)
}

func (p *Phone) locked() string {
	if p.opts.Relay != "" {
		return ""
	}
	if p.opts.ReadOnly() != "" {
		return "This Godbot host is open read-only, so phones stay with the host they were paired with"
	}
	return ""
}

// read loads the document once and settles its shape as phone.js does.
func (p *Phone) read(ctx context.Context) error {
	if p.loaded {
		return nil
	}
	data := map[string]any{}
	raw, err := p.opts.Store.Load(ctx)
	if err != nil {
		return err
	}
	if len(raw) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if decoder.Decode(&value) == nil {
			if doc, ok := value.(map[string]any); ok {
				data = doc
			}
		}
	}
	if _, ok := data["devices"].([]any); !ok {
		data["devices"] = []any{}
	}
	if _, ok := data["pushKeys"].(map[string]any); !ok {
		data["pushKeys"] = map[string]any{}
	}
	// Original clients that paired with the then-default public relay omitted its
	// address on disk. Only those existing pairings inherit that address.
	if _, versioned := data["version"]; !versioned && str(data["server"]) == "" && len(data["devices"].([]any)) > 0 {
		data["server"] = legacyRelay
	}
	data["version"] = json.Number("2")
	p.data = data
	p.registry = p.newRegistry(devicesOf(data["devices"]))
	p.loaded = true
	return nil
}

func (p *Phone) newRegistry(devices []PairedDevice) *Registry {
	var registry *Registry
	registry = NewRegistry(devices, func(list []PairedDevice) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.registry != registry {
			return errors.New("phone identity changed")
		}
		before := p.data["devices"]
		p.data["devices"] = devicesValue(list)
		if err := p.writeLocked(); err != nil {
			p.data["devices"] = before
			return err
		}
		return nil
	}, p.opts.Now)
	return registry
}

func (p *Phone) writeLocked() error {
	data, err := json.MarshalIndent(p.data, "", "  ")
	if err == nil {
		err = p.opts.Store.Save(p.ctxLocked(), append(data, '\n'))
	}
	if err != nil {
		p.log.Error("could not save the phone settings", "error", err.Error())
	}
	return err
}

var errSave = &team.Fault{Code: "bot/internal", Message: "Could not save the phone settings", Details: map[string]any{}}

func (p *Phone) ctxLocked() context.Context {
	if p.ctx != nil {
		return context.WithoutCancel(p.ctx)
	}
	return context.Background()
}

func (p *Phone) serverURL() string {
	if p.opts.Relay != "" {
		return p.opts.Relay
	}
	return str(p.data["server"])
}

// identityLocked returns this computer's identity, making one only when the stored one
// is missing or broken (which also forgets every paired phone, as phone.js does).
func (p *Phone) identityLocked() (linkproto.DeviceIdentity, error) {
	keys, _ := p.data["identity"].(map[string]any)
	stored := linkproto.DeviceIdentity{DeviceID: str(keys["deviceId"]), PublicKey: str(keys["publicKey"]), PrivateKey: str(keys["privateKey"])}
	_, privateOK := keys["privateKey"].(string)
	_, tokenOK := p.data["accessToken"].(string)
	if id, err := linkproto.DeviceIDFor(stored.PublicKey); err == nil && id == stored.DeviceID && privateOK && tokenOK {
		return stored, nil
	}
	fresh, err := linkproto.GenerateKeyPair()
	token, tokenErr := linkproto.RandomToken(32)
	if err != nil || tokenErr != nil {
		return stored, errors.Join(err, tokenErr)
	}
	id, _ := linkproto.DeviceIDFor(fresh.PublicKey)
	identity := linkproto.DeviceIdentity{DeviceID: id, PublicKey: fresh.PublicKey, PrivateKey: fresh.PrivateKey}
	p.data["identity"] = map[string]any{"deviceId": id, "publicKey": fresh.PublicKey, "privateKey": fresh.PrivateKey}
	p.data["accessToken"] = token
	p.data["devices"] = []any{}
	p.data["pushKeys"] = map[string]any{}
	p.registry = p.newRegistry(nil)
	return identity, p.writeLocked()
}

// reconcile starts, restarts or stops the link to match the settings.
func (p *Phone) reconcile(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.read(ctx); err != nil {
		p.blocked = "Could not read the phone settings"
		p.log.Error("could not read the phone settings", "error", err.Error())
		return
	}
	p.blocked = ""
	if p.data["on"] == true {
		if p.serverURL() == "" {
			p.blocked = "Enter a relay server address to connect a phone"
		} else {
			p.blocked = p.locked()
		}
	}
	want := p.data["on"] == true && p.team != nil && p.blocked == ""
	if p.link != nil && (!want || p.linkServer != p.serverURL()) {
		p.stopLocked()
	}
	if !want || p.link != nil {
		return
	}
	identity, err := p.identityLocked()
	if err != nil {
		p.blocked = "Could not save the phone settings"
		return
	}
	hostname := p.opts.Hostname
	var created *HostLink
	created, err = NewHostLink(HostOptions{
		URL: p.serverURL(), Identity: identity, AccessToken: str(p.data["accessToken"]), Name: &hostname,
		Admits: func(deviceID, key string) bool { return p.registryOf().Admits(deviceID, key) },
		Authorize: func(deviceID, key string, hello linkproto.HandshakeHello) bool {
			return p.registryOf().Authorize(deviceID, key, hello)
		},
		Handle:       p.handle,
		FeedAllowed:  func(id string) bool { scope, ok := p.registryOf().peerScope(id); return ok && scope == "" },
		Push:         p.data["push"] != false,
		OnReadyCount: func(int) { p.readyCount(created) },
		RetryMin:     p.opts.RetryMin, RetryMax: p.opts.RetryMax,
		HTTPClient: p.opts.HTTPClient, Logger: p.log,
	})
	if err != nil {
		p.blocked = err.Error()
		return
	}
	p.link, p.linkServer = created, p.serverURL()
	base := p.ctx
	if base == nil {
		base = context.Background()
	}
	created.Start(base)
}

func (p *Phone) registryOf() *Registry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.registry
}

// stopLocked detaches the link and stops it in the background, as phone.js does.
func (p *Phone) stopLocked() {
	running := p.link
	p.link = nil
	p.untapLocked()
	if running == nil {
		return
	}
	p.stopping = append(p.stopping, running)
	go func() {
		running.Stop()
		p.mu.Lock()
		for i, l := range p.stopping {
			if l == running {
				p.stopping = append(p.stopping[:i], p.stopping[i+1:]...)
				break
			}
		}
		p.mu.Unlock()
	}()
}

// readyCount forwards feed events over the link while a phone is ready to hear them;
// with no tunnel the host does no feed work for phones. It reads the count from the
// link, so callbacks that arrive out of order settle on the current one.
func (p *Phone) readyCount(from *HostLink) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.link != from || p.feed == nil {
		return
	}
	if len(from.ConnectedDevices()) == 0 {
		p.untapLocked()
		return
	}
	if p.tap == nil || p.tap.dead.Load() {
		p.untapLocked()
		p.tap = p.subscribe(from)
	}
}

// feedTap is one subscription to the host's feed for the link.
type feedTap struct {
	stop        chan struct{}
	once        sync.Once
	unsubscribe func()
	dead        atomic.Bool
}

func (f *feedTap) close() {
	f.once.Do(func() {
		close(f.stop)
		f.unsubscribe()
	})
}

func (p *Phone) subscribe(to *HostLink) *feedTap {
	events, done, unsubscribe := p.feed.Subscribe()
	tap := &feedTap{stop: make(chan struct{}), unsubscribe: unsubscribe}
	go func() {
		for {
			select {
			case <-tap.stop:
				return
			case event := <-events:
				to.Emit(event.Name, event.Data)
			case <-done:
				select {
				case <-tap.stop: // our own close
					return
				default:
				}
				// The hub dropped a reader that fell behind, so the phones may have
				// missed events: they reconnect and read the team again.
				tap.dead.Store(true)
				p.log.Warn("phone link feed fell behind; phones reconnect")
				to.DropReady("SEND_FAILED")
				return
			}
		}
	}()
	return tap
}

func (p *Phone) untapLocked() {
	if p.tap != nil {
		p.tap.close()
		p.tap = nil
	}
}

// handle runs one call from a phone.
func (p *Phone) handle(ctx context.Context, method string, params json.RawMessage, request Request) (any, error) {
	scope, paired := "", request.AccountKind != ""
	switch request.AccountKind {
	case "":
		scope, paired = p.registryOf().peerScope(request.DeviceID)
	case relayaccount.WorkbenchClient:
		scope = team.WorkbenchScope
	}
	if !paired {
		return nil, &CallError{"DEVICE_REVOKED", "This device is no longer paired"}
	}
	if scope != "" {
		if scope != team.WorkbenchScope || method != "bot" {
			return nil, &CallError{"METHOD_NOT_FOUND", "This method is unavailable for workbench connections"}
		}
		var req team.Request
		if json.Unmarshal(params, &req) != nil {
			return team.Failure("bot/invalid", "Invalid workbench request"), nil
		}
		p.mu.Lock()
		host := p.team
		p.mu.Unlock()
		return team.ServeWorkbench(ctx, host.Call, req), nil
	}
	switch method {
	case "bot":
		return p.callBot(team.WithPhoneDevice(ctx, request.DeviceID), params)
	case linkproto.PushKeyMethod:
		if request.AccountKind == "" {
			return p.setPushKey(request.DeviceID, params)
		}
		return nil, &CallError{"METHOD_NOT_FOUND", "Push setup is unavailable for account connections"}
	}
	return nil, &CallError{"METHOD_NOT_FOUND", "Unknown method " + method}
}

// callBot answers a team endpoint. A phone may call every endpoint but phone-*:
// pairing stays on the computer. When the call carries `state` (the payload the phone
// would send `state`) and it moved the team, the reply carries the new state too.
func (p *Phone) callBot(ctx context.Context, params json.RawMessage) (any, error) {
	p.mu.Lock()
	host := p.team
	p.mu.Unlock()
	fields := linkproto.Payload{}
	if trimmed := bytes.TrimSpace(params); len(trimmed) > 0 && trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &fields)
	}
	endpoint := jsString(fields["endpoint"])
	if strings.HasPrefix(endpoint, "phone-") {
		reply := team.Failure("bot/refused", "Phones are paired and removed on the computer")
		p.recordBotReply(endpoint, reply)
		return reply, nil
	}
	var wanted json.RawMessage
	if raw := bytes.TrimSpace(fields["state"]); len(raw) > 0 && raw[0] == '{' {
		wanted = raw
	}
	payload := bytes.TrimSpace(fields["payload"])
	if len(payload) == 0 {
		payload = []byte("null")
	}
	before, _ := host.FeedHello(ctx)
	result := host.Call(ctx, team.PhoneOwner, team.Request{Endpoint: endpoint, Payload: payload})
	p.recordBotReply(endpoint, result)
	if wanted == nil || !result.OK {
		return result, nil
	}
	if after, err := host.FeedHello(ctx); err != nil || after.Revision == before.Revision {
		return result, nil
	}
	state := host.Call(ctx, team.PhoneOwner, team.Request{Endpoint: "state", Payload: wanted})
	if !state.OK || state.Value == nil {
		return result, nil
	}
	var value any
	if result.Value != nil {
		value = *result.Value
	}
	return map[string]any{"ok": true, "value": value, "state": *state.Value}, nil
}

func (p *Phone) recordBotReply(endpoint string, result team.Reply) {
	record := p.opts.TestReceipt
	if record == nil {
		return
	}
	var code string
	if result.Error != nil {
		code = result.Error.Code
	}
	record(endpoint, result.OK, code)
}

// setPushKey keeps the key a paired phone's notifications are sealed with.
func (p *Phone) setPushKey(deviceID string, params json.RawMessage) (any, error) {
	fields := linkproto.Payload{}
	if trimmed := bytes.TrimSpace(params); len(trimmed) > 0 && trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &fields)
	}
	key, _ := fields.Str("key")
	if !linkproto.IsPushKey(key) {
		return nil, &CallError{"INVALID_PARAMS", "The push key is invalid"}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	paired := false
	for _, device := range p.registry.List() {
		paired = paired || device.DeviceID == deviceID
	}
	if !paired {
		return nil, &CallError{"NOT_PAIRED", "This phone is not paired"}
	}
	keys := p.data["pushKeys"].(map[string]any)
	if entry, _ := keys[deviceID].(map[string]any); str(entry["key"]) != key {
		keys[deviceID] = map[string]any{"key": key, "at": p.opts.Now().UnixMilli()}
		if err := p.writeLocked(); err != nil {
			return nil, &CallError{"HOST_ERROR", "Could not save the push key"}
		}
	}
	return map[string]bool{"ok": true}, nil
}

// Push seals one notice for every paired phone that has a push key and no open link,
// and hands it to the relay (FCM forwards the ciphertext).
func (p *Phone) Push(notice map[string]any) {
	p.mu.Lock()
	running := p.link
	if running == nil || !running.PushAvailable() || !pushKinds[str(notice["kind"])] {
		p.mu.Unlock()
		return
	}
	connected := map[string]bool{}
	for _, id := range running.ConnectedDevices() {
		connected[id] = true
	}
	name := jsString(rawOf(notice["name"]))
	title := name
	if t := str(notice["title"]); t != "" {
		title = name + " · " + t
	}
	message := linkproto.PushNotification{V: 1, Kind: str(notice["kind"]), Title: title, Body: jsString(rawOf(notice["text"])), Time: p.opts.Now().UnixMilli()}
	if at, ok := integerOf(notice["time"]); ok {
		message.Time = at
	}
	if seq, ok := integerOf(notice["seq"]); ok {
		message.Seq = &seq
	}
	message.BotID, message.SessionID, message.RoomID = str(notice["botId"]), str(notice["sessionId"]), str(notice["roomId"])
	if str(notice["workItemId"]) != "" && str(notice["commentId"]) != "" {
		message.WorkItemID, message.CommentID = str(notice["workItemId"]), str(notice["commentId"])
	}
	subject := ""
	for _, key := range []string{"workItemId", "sessionId", "roomId", "botId"} {
		if value, present := notice[key]; present && value != nil {
			subject = jsString(rawOf(value))
			break
		}
	}
	collapseKey := truncateUnits(message.Kind+":"+subject, maxCollapseKeyLength)
	host := str(p.data["identity"].(map[string]any)["deviceId"])
	keys := p.data["pushKeys"].(map[string]any)
	type target struct{ deviceID, ciphertext string }
	var targets []target
	for _, device := range p.registry.List() {
		entry, _ := keys[device.DeviceID].(map[string]any)
		if entry == nil || connected[device.DeviceID] {
			continue
		}
		ciphertext, err := linkproto.EncryptPush(str(entry["key"]), host, message)
		if err != nil {
			continue
		}
		targets = append(targets, target{device.DeviceID, ciphertext})
	}
	ctx := p.ctxLocked()
	p.mu.Unlock()
	ttl := pushTTLSeconds
	for _, t := range targets {
		go func() {
			result := running.SendPush(ctx, t.deviceID, t.ciphertext, PushOptions{CollapseKey: collapseKey, TTLSeconds: &ttl})
			p.mu.Lock()
			p.lastPush[t.deviceID] = lastPush{At: p.opts.Now().UnixMilli(), OK: result.OK, Code: result.Code}
			p.mu.Unlock()
		}()
	}
}

// View is the settings page's phone section (state.phone).
func (p *Phone) View() map[string]any {
	p.reconcile(p.context())
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.viewLocked()
}

func (p *Phone) context() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctxLocked()
}

func (p *Phone) viewLocked() map[string]any {
	if p.registry == nil {
		return map[string]any{"server": p.opts.Relay, "on": false, "status": "off", "error": p.blocked, "phones": []any{},
			"pushEnabled": true, "pushAvailable": false, "pairing": nil}
	}
	if p.pairing != nil && !p.registry.PairingOpen() {
		p.pairing = nil
	}
	connected := map[string]bool{}
	status := "off"
	reason := p.blocked
	pushAvailable := false
	if p.link != nil {
		for _, id := range p.link.ConnectedDevices() {
			connected[id] = true
		}
		status = string(p.link.Status())
		if reason == "" {
			reason = p.link.Error()
		}
		pushAvailable = p.link.PushAvailable()
	}
	keys := p.data["pushKeys"].(map[string]any)
	phones := []any{}
	for _, device := range p.registry.List() {
		entry := map[string]any{"id": device.DeviceID, "name": device.Name, "pairedAt": device.PairedAt,
			"connected": connected[device.DeviceID], "push": keys[device.DeviceID] != nil}
		if device.Scope != "" {
			entry["scope"] = device.Scope
		}
		if last, ok := p.lastPush[device.DeviceID]; ok {
			entry["lastPush"] = last
		}
		phones = append(phones, entry)
	}
	view := map[string]any{
		"server": p.serverURL(), "on": p.data["on"] == true, "status": status, "phones": phones,
		"pushEnabled": p.data["push"] != false, "pushAvailable": pushAvailable, "pairing": nil,
	}
	if p.pairing != nil {
		view["pairing"] = *p.pairing
	}
	if reason != "" {
		view["error"] = reason
	}
	return view
}

// Endpoint answers the settings page's phone-* endpoints with the new view.
func (p *Phone) Endpoint(ctx context.Context, endpoint string, body map[string]any) (map[string]any, *team.Fault) {
	if reason := p.locked(); reason != "" {
		return nil, &team.Fault{Code: "bot/read-only", Message: p.opts.ReadOnly(), Details: map[string]any{}}
	}
	invalid := func(message string) *team.Fault {
		return &team.Fault{Code: "bot/invalid", Message: message, Details: map[string]any{}}
	}
	p.mu.Lock()
	if err := p.read(ctx); err != nil {
		p.mu.Unlock()
		return nil, &team.Fault{Code: "bot/internal", Message: "Could not read the phone settings", Details: map[string]any{}}
	}
	p.mu.Unlock()
	switch endpoint {
	case "phone-set":
		p.mu.Lock()
		if server, present := body["server"]; present {
			text := jsString(rawOf(server))
			if server == nil {
				text = "null" // String(null)
			}
			entered := strings.TrimRight(strings.TrimSpace(text), "/")
			if entered != "" && !serverPattern.MatchString(entered) {
				p.mu.Unlock()
				return nil, invalid("The Server address must start with ws:// or wss://")
			}
			// A bare host means this relay; the relay only serves LinkPath.
			if u, err := url.Parse(entered); entered != "" && err == nil && (u.Path == "" || u.Path == "/") {
				entered += linkproto.LinkPath
			}
			p.data["server"] = entered
			p.pairing = nil
			p.registry.ClosePairing()
		}
		if on, present := body["on"]; present {
			p.data["on"] = on == true
		}
		// The push offer is part of hello, so a change takes a new connection.
		if push, present := body["push"]; present && (push == true) != (p.data["push"] != false) {
			p.data["push"] = push == true
			p.stopLocked()
		}
		_, idErr := p.identityLocked()
		err := p.writeLocked()
		p.mu.Unlock()
		if idErr != nil || err != nil {
			return nil, errSave
		}
	case "phone-pair":
		p.reconcile(ctx)
		p.mu.Lock()
		if p.link == nil {
			reason := p.blocked
			p.mu.Unlock()
			if reason == "" {
				reason = "Turn on phone access first"
			}
			return nil, invalid(reason)
		}
		scope, validScope := body["scope"].(string)
		if body["scope"] != nil && (!validScope || scope != team.WorkbenchScope) {
			p.mu.Unlock()
			return nil, invalid("Unknown pairing scope")
		}
		code, expiresAt, err := p.registry.openPairing(scope)
		if err != nil {
			p.mu.Unlock()
			return nil, &team.Fault{Code: "bot/internal", Message: "Could not make a pairing code", Details: map[string]any{}}
		}
		identity := p.data["identity"].(map[string]any)
		wire := linkproto.PairingOffer{
			Server: p.serverURL(), HostDeviceID: str(identity["deviceId"]), HostKey: str(identity["publicKey"]), Code: code, Name: p.opts.Hostname,
		}
		if scope == team.WorkbenchScope {
			p.pairing = nil
			fingerprint, _ := linkproto.IdentityFingerprint(wire.HostKey)
			p.mu.Unlock()
			return map[string]any{"pairing": map[string]any{"uri": linkproto.WorkbenchPairingURI(wire), "expiresAt": expiresAt.UnixMilli(), "fingerprint": fingerprint}}, nil
		}
		offer := &pairingView{URI: linkproto.PairingURI(wire), ExpiresAt: expiresAt.UnixMilli()}
		p.pairing = offer
		p.mu.Unlock()
	case "phone-pair-cancel":
		p.mu.Lock()
		p.registry.ClosePairing()
		p.pairing = nil
		p.mu.Unlock()
	case "phone-remove":
		id := jsString(rawOf(body["id"]))
		if body["id"] == nil {
			id = ""
		}
		p.mu.Lock()
		registry, running := p.registry, p.link
		p.mu.Unlock()
		removed, saveErr := registry.Revoke(id)
		if saveErr != nil {
			return nil, errSave
		}
		if !removed {
			return nil, invalid("This phone is not paired")
		}
		if running != nil {
			running.Disconnect(id)
		}
		p.mu.Lock()
		keys := p.data["pushKeys"].(map[string]any)
		if _, present := keys[id]; present {
			delete(keys, id)
			saveErr = errors.Join(saveErr, p.writeLocked())
		}
		delete(p.lastPush, id)
		p.mu.Unlock()
		if saveErr != nil {
			return nil, errSave
		}
	default:
		return nil, invalid("Unknown endpoint " + endpoint)
	}
	return p.View(), nil
}

// RelayAddress checks a relay address as phone-set does: ws:// or wss://, and a bare
// host means LinkPath.
func RelayAddress(entered string) (string, error) {
	entered = strings.TrimRight(strings.TrimSpace(entered), "/")
	if !serverPattern.MatchString(entered) {
		return "", errors.New("the relay address must start with ws:// or wss://")
	}
	if u, err := url.Parse(entered); err == nil && (u.Path == "" || u.Path == "/") {
		entered += linkproto.LinkPath
	}
	return entered, nil
}

func devicesOf(value any) []PairedDevice {
	list, _ := value.([]any)
	out := []PairedDevice{}
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		at, _ := integerOf(entry["pairedAt"])
		out = append(out, PairedDevice{DeviceID: str(entry["deviceId"]), IdentityKey: str(entry["identityKey"]), Name: str(entry["name"]), PairedAt: at, Scope: str(entry["scope"])})
	}
	return out
}

func devicesValue(devices []PairedDevice) []any {
	out := make([]any, 0, len(devices))
	for _, d := range devices {
		entry := map[string]any{"deviceId": d.DeviceID, "identityKey": d.IdentityKey, "name": d.Name, "pairedAt": d.PairedAt}
		if d.Scope != "" {
			entry["scope"] = d.Scope
		}
		out = append(out, entry)
	}
	return out
}

func str(value any) string {
	s, _ := value.(string)
	return s
}

func integerOf(value any) (int64, bool) {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, true
		}
		if f, err := v.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	}
	return 0, false
}

// rawOf encodes a decoded value back to JSON for jsString.
func rawOf(value any) json.RawMessage {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return data
}

// jsString is String(value ?? ”) for a JSON value: a string as is, absent or null as
// "", a number or boolean as JavaScript prints it.
func jsString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if s, ok := linkproto.StringValue(raw); ok {
		return s
	}
	if f, ok := linkproto.NumberValue(raw); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	switch raw[0] {
	case 't', 'f':
		return string(raw)
	case '[':
		return ""
	}
	return "[object Object]"
}

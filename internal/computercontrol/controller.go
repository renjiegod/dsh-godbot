package computercontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type Request struct {
	Action                   string                     `json:"action"`
	Relay                    string                     `json:"relay"`
	ViewID                   string                     `json:"viewId"`
	ID                       string                     `json:"id"`
	Offer                    string                     `json:"offer"`
	Method                   string                     `json:"method"`
	Params                   map[string]json.RawMessage `json:"params"`
	ReportConnectionRequired bool                       `json:"reportConnectionRequired"`
}

type viewer struct {
	sessions map[string]int64
	opening  int
	touched  time.Time
}

type connection struct {
	device       string
	accountToken string
	client       *link.Client
	viewers      map[string]*viewer
}

// Controller shares one connection, with separately owned sessions per tab.
type Controller struct {
	ctx    context.Context
	cancel context.CancelFunc
	path   string

	edit    sync.Mutex // protects saved records and serializes connect, pair, and forget
	data    *saved
	Account func() relayaccount.Session

	mu      sync.Mutex
	current *connection
	closed  bool
}

func New(parent context.Context, dir string) *Controller {
	ctx, cancel := context.WithCancel(parent)
	return &Controller{ctx: ctx, cancel: cancel, path: filepath.Join(dir, "computer-controller.json")}
}

var viewerID = regexp.MustCompile(`^[a-zA-Z0-9-]{16,80}$`)

var allowed = map[string]bool{
	"session.open": true, "session.status": true, "session.renew": true, "session.close": true,
	"desktop.displays": true, "desktop.requestControl": true, "desktop.releaseControl": true,
	"desktop.signal": true, "desktop.poll": true,
	"terminal.open": true, "terminal.read": true, "terminal.write": true, "terminal.resize": true, "terminal.close": true,
}

func (c *Controller) Handle(ctx context.Context, req Request) (any, error) {
	if !viewerID.MatchString(req.ViewID) {
		return nil, errors.New("invalid computer viewer")
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer cancel()
	defer stop()
	switch req.Action {
	case "rpc":
		return c.call(ctx, req)
	case "leave":
		c.leave(ctx, req.ViewID)
		return map[string]bool{"ok": true}, nil
	case "list", "inspect", "pair", "forget", "connect":
		return c.manage(ctx, req)
	default:
		return nil, errors.New("unknown computer action")
	}
}

func (c *Controller) manage(ctx context.Context, req Request) (any, error) {
	var offered linkproto.PairingOffer
	if req.Action == "inspect" || req.Action == "pair" {
		if len(req.Offer) > 8192 {
			return nil, errors.New("invalid computer pairing offer")
		}
		var err error
		offered, err = linkproto.ParseMachinePairingURI(strings.TrimSpace(req.Offer))
		if err != nil {
			return nil, err
		}
		if req.Action == "inspect" {
			return fromOffer(offered).public(), nil
		}
	}

	c.edit.Lock()
	defer c.edit.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	if req.Action == "list" {
		machines := make([]map[string]any, 0, len(c.data.Machines))
		for _, device := range c.data.Machines {
			machines = append(machines, device.public())
		}
		if c.Account != nil {
			session := c.Account()
			targets, _ := session.Targets(ctx, relayaccount.ComputerHost)
			for _, target := range targets {
				machines = append(machines, fromAccount(session, target).public())
			}
		}
		return machines, nil
	}

	selected := fromOffer(offered)
	if req.Action != "pair" {
		selected = machine{}
		for _, device := range c.data.Machines {
			if req.ID == device.DeviceID {
				selected = device
				break
			}
		}
		if selected.DeviceID == "" && req.Action == "connect" && c.Account != nil {
			session := c.Account()
			targets, err := session.Targets(ctx, relayaccount.ComputerHost)
			if err != nil {
				return nil, err
			}
			for _, target := range targets {
				if target.DeviceID == req.ID {
					selected = fromAccount(session, target)
					break
				}
			}
		}
		if selected.DeviceID == "" {
			return nil, errors.New("unknown remote computer")
		}
	}

	data := *c.data
	data.Machines = slices.Clone(data.Machines)
	if req.Action == "forget" {
		data.Machines = slices.DeleteFunc(data.Machines, func(m machine) bool { return m.DeviceID == req.ID })
		if err := c.write(data); err != nil {
			return nil, err
		}
		c.data = &data
		c.mu.Lock()
		conn := c.current
		if conn != nil && conn.device == req.ID {
			c.current = nil
			conn.client.Close()
		}
		c.mu.Unlock()
		return map[string]bool{"ok": true}, nil
	}

	raw, hello, err := c.connect(ctx, selected, req.ViewID, offered.Code)
	if err != nil {
		return nil, err
	}
	if selected.accountToken != "" {
		return raw, nil
	}
	if hello.Name != "" {
		selected.Name = hello.Name
	}
	selected.OS, selected.Account = hello.OS, hello.Account
	selected.Desktop, selected.Terminal, selected.LastSeen = hello.Desktop, hello.Terminal, time.Now().UnixMilli()
	index := slices.IndexFunc(data.Machines, func(m machine) bool { return m.DeviceID == selected.DeviceID })
	if index >= 0 {
		data.Machines[index] = selected
	} else {
		data.Machines = append(data.Machines, selected)
	}
	if err := c.write(data); err != nil {
		c.leave(context.WithoutCancel(ctx), req.ViewID)
		return nil, err
	}
	c.data = &data
	if req.Action == "pair" {
		return map[string]any{"machine": selected.public(), "hello": raw}, nil
	}
	return raw, nil
}

type helloResult struct {
	Version  int    `json:"version"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Account  string `json:"account"`
	OS       string `json:"os"`
	Desktop  *bool  `json:"desktop"`
	Terminal *bool  `json:"terminal"`
}

func (c *Controller) connect(ctx context.Context, machine machine, owner, code string) (json.RawMessage, helloResult, error) {
	var hello helloResult
	c.mu.Lock()
	current := c.current
	if current != nil {
		now := time.Now().UnixMilli()
		if channelClosed(current.client.Done()) {
			c.current, current = nil, nil
		} else if current.device != machine.DeviceID || current.accountToken != machine.accountToken || code != "" {
			for key, viewer := range current.viewers {
				if key != owner && (viewer.opening > 0 || viewer.hasLiveSession(now)) {
					c.mu.Unlock()
					return nil, hello, errors.New("another tab is using this computer connection")
				}
			}
			current.client.Close()
			c.current, current = nil, nil
		}
	}
	c.mu.Unlock()

	created := current == nil
	if created {
		name, _ := os.Hostname()
		name = strings.ToValidUTF8(name, "")
		for len(name) > 46 {
			_, n := utf8.DecodeLastRuneInString(name)
			name = name[:len(name)-n]
		}
		name += " · Godbot Web"
		dial := link.ClientOptions{URL: machine.Server, Identity: c.data.Identity.DeviceIdentity,
			AccessToken: c.data.Identity.AccessToken, PeerID: machine.DeviceID, PeerKey: machine.Key,
			Hello: linkproto.HandshakeHello{Name: &name}}
		if machine.accountToken != "" {
			dial.Identity, dial.AccessToken, dial.AccountToken = machine.accountIdentity.DeviceIdentity, machine.accountIdentity.AccessToken, machine.accountToken
		}
		if code != "" {
			dial.Hello.PairingCode = &code
		}
		client, err := link.DialClient(ctx, dial)
		if err != nil {
			return nil, hello, err
		}
		current = &connection{device: machine.DeviceID, accountToken: machine.accountToken, client: client, viewers: make(map[string]*viewer)}
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	raw, err := current.client.Call(callCtx, "computer.hello", map[string]any{})
	cancel()
	if err == nil && (json.Unmarshal(raw, &hello) != nil || hello.Kind != "computer" || hello.Version != 1) {
		err = errors.New("unsupported computer host")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && (c.closed || ctx.Err() != nil || !created && c.current != current || channelClosed(current.client.Done())) {
		err = errors.New("computer controller disconnected")
	}
	if err != nil {
		if c.current == current {
			c.current = nil
		}
		current.client.Close()
		return nil, hello, err
	}
	if current.viewers[owner] == nil {
		if len(current.viewers) >= 16 {
			return nil, hello, errors.New("too many tabs are using the computer connection")
		}
		current.viewers[owner] = &viewer{sessions: make(map[string]int64)}
	}
	current.viewers[owner].touched = time.Now()
	if created {
		c.current = current
		go c.reap(current)
	}
	return raw, hello, nil
}

func (viewer *viewer) hasLiveSession(now int64) bool {
	for _, expires := range viewer.sessions {
		if expires > now {
			return true
		}
	}
	return false
}

func channelClosed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func (c *Controller) call(ctx context.Context, req Request) (any, error) {
	if !allowed[req.Method] {
		return nil, errors.New("this computer operation is unavailable")
	}
	opening := req.Method == "session.open"
	reportNeeded := opening && req.ReportConnectionRequired
	sessionID, _ := linkproto.StringValue(req.Params["sessionId"])
	c.mu.Lock()
	conn := c.current
	var holder *viewer
	if conn != nil && conn.device == req.ID && !channelClosed(conn.client.Done()) {
		holder = conn.viewers[req.ViewID]
	}
	if holder == nil {
		c.mu.Unlock()
		if reportNeeded {
			return map[string]bool{"connectionRequired": true}, nil
		}
		return nil, errors.New("open this computer in the current tab first")
	}
	holder.touched = time.Now()
	if opening {
		id, _ := linkproto.StringValue(req.Params["requestId"])
		if len(id) == 0 || len(id) > 128 {
			c.mu.Unlock()
			return nil, errors.New("invalid session request identifier")
		}
		digest := sha256.Sum256([]byte(req.ViewID + "\x00" + id))
		req.Params["requestId"], _ = json.Marshal(hex.EncodeToString(digest[:]))
		holder.opening++
	} else if _, owned := holder.sessions[sessionID]; !owned {
		c.mu.Unlock()
		return nil, errors.New("this tab does not own that session")
	}
	c.mu.Unlock()

	timeout := 10 * time.Second
	if req.Method == "desktop.requestControl" || req.Method == "desktop.signal" {
		timeout = 110 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	raw, err := conn.client.Call(callCtx, req.Method, req.Params)
	cancel()

	var result struct {
		SessionID string `json:"sessionId"`
		State     string `json:"state"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if err == nil {
		_ = json.Unmarshal(raw, &result)
	}
	c.mu.Lock()
	if opening {
		holder.opening--
	}
	still := c.current == conn && conn.viewers[req.ViewID] == holder
	if still {
		if req.Method == "session.close" && err == nil {
			delete(holder.sessions, sessionID)
		}
		if result.SessionID != "" && result.ExpiresAt != 0 {
			if result.State == "pending" || result.State == "approved" {
				holder.sessions[result.SessionID] = result.ExpiresAt
			} else {
				delete(holder.sessions, result.SessionID)
			}
		}
	}
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if opening && !still && result.SessionID != "" {
		closeSession(context.WithoutCancel(ctx), conn, result.SessionID)
		return nil, errors.New("the viewer closed")
	}
	if reportNeeded {
		return map[string]any{"session": raw}, nil
	}
	return raw, nil
}

func (c *Controller) leave(ctx context.Context, view string) {
	c.mu.Lock()
	conn := c.current
	if conn == nil || conn.viewers[view] == nil {
		c.mu.Unlock()
		return
	}
	holder := conn.viewers[view]
	delete(conn.viewers, view)
	if len(conn.viewers) == 0 {
		c.current = nil
		c.mu.Unlock()
		conn.client.Close()
		return
	}
	ids := make([]string, 0, len(holder.sessions))
	for id := range holder.sessions {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	for _, id := range ids {
		closeSession(ctx, conn, id)
	}
}

func closeSession(ctx context.Context, conn *connection, id string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = conn.client.Call(ctx, "session.close", map[string]string{"sessionId": id})
}

func (c *Controller) reap(conn *connection) {
	ticks := time.NewTicker(30 * time.Second)
	defer ticks.Stop()
	for {
		select {
		case <-conn.client.Done():
			c.mu.Lock()
			if c.current == conn {
				c.current = nil
			}
			c.mu.Unlock()
			return
		case <-c.ctx.Done():
			return
		case now := <-ticks.C:
			c.mu.Lock()
			if c.current == conn {
				for id, viewer := range conn.viewers {
					if viewer.opening == 0 && now.Sub(viewer.touched) >= 2*time.Minute {
						delete(conn.viewers, id)
					}
				}
				if len(conn.viewers) == 0 {
					c.current = nil
					conn.client.Close()
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *Controller) Close() {
	c.cancel()
	c.mu.Lock()
	c.closed = true
	if c.current != nil {
		c.current.client.Close()
		c.current = nil
	}
	c.mu.Unlock()
}

// AccountChanged drops only the account connection and any sessions it owned.
func (c *Controller) AccountChanged() {
	c.edit.Lock()
	defer c.edit.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil && c.current.accountToken != "" {
		c.current.client.Close()
		c.current = nil
	}
}

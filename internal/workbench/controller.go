// Package workbench manages outgoing team connections for a signed-in local owner.
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

var deviceID = regexp.MustCompile(`^d-[A-Za-z0-9_-]{22}$`)

type Request struct {
	Action string `json:"action"`
	ID     string `json:"id"`
	Offer  string `json:"offer"`
	team.Request
}

type target struct {
	ID           string                   `json:"id"`
	Name         string                   `json:"name"`
	Server       string                   `json:"relay"`
	Key          string                   `json:"key"`
	Identity     linkproto.DeviceIdentity `json:"controller"`
	Token        string                   `json:"accessToken"`
	Paired       bool                     `json:"paired"`
	accountToken string
	online       bool
}

func (t target) public() map[string]any {
	fingerprint, _ := linkproto.IdentityFingerprint(t.Key)
	out := map[string]any{"id": t.ID, "name": t.Name, "fingerprint": fingerprint}
	if t.accountToken != "" {
		out["account"], out["online"] = true, t.online
	}
	return out
}

type hello struct {
	Scope        string   `json:"scope"`
	API          int      `json:"api"`
	Capabilities []string `json:"capabilities"`
	Plugin       struct {
		Name string `json:"name"`
	} `json:"plugin"`
}

type connection struct {
	client *link.Client
	hello  hello
	target target
}

type peer struct {
	mu   sync.Mutex
	conn connection
}

type Controller struct {
	lifetime    sync.RWMutex // Close waits for in-flight pairing or connection setup.
	mu          sync.Mutex
	dir         string
	peers       map[string]*peer
	Account     func() relayaccount.Session
	accountPeer peer
	closed      bool
}

func New(home string) *Controller {
	return &Controller{dir: filepath.Join(home, "remote-workbenches"), peers: map[string]*peer{}}
}

func (c *Controller) peer(id string) *peer {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.peers[id]
	if p == nil {
		p = &peer{}
		c.peers[id] = p
	}
	return p
}

func parseOffer(uri string) (linkproto.PairingOffer, error) {
	var offer linkproto.PairingOffer
	if len(uri) > 8192 {
		return offer, errors.New("invalid workbench invitation")
	}
	offer, err := linkproto.ParseWorkbenchPairingURI(strings.TrimSpace(uri))
	if err != nil {
		return offer, errors.New("use a valid invitation from Remote workbenches on the other computer")
	}
	return offer, nil
}

func load(root *os.Root, id string) (target, error) {
	var t target
	data, err := root.ReadFile(id + ".json")
	if err != nil {
		return t, err
	}
	if err = json.Unmarshal(data, &t); err != nil || t.ID != id {
		return t, errors.New("invalid saved workbench")
	}
	remoteID, err := linkproto.DeviceIDFor(t.Key)
	if err != nil || remoteID != id {
		return t, errors.New("invalid saved workbench key")
	}
	if _, err := linkproto.MachineRelayURL(t.Server); err != nil {
		return t, err
	}
	return t, nil
}

func save(root *os.Root, t target) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return store.ReplaceRootFile(root, t.ID+".json", data)
}

func newTarget(offer linkproto.PairingOffer) (target, error) {
	keys, err := linkproto.GenerateKeyPair()
	if err != nil {
		return target{}, err
	}
	id, err := linkproto.DeviceIDFor(keys.PublicKey)
	if err != nil {
		return target{}, err
	}
	token, err := linkproto.RandomToken(32)
	return target{ID: offer.HostDeviceID, Key: offer.HostKey, Server: offer.Server, Name: offer.Name, Identity: linkproto.DeviceIdentity{DeviceID: id, PrivateKey: keys.PrivateKey, PublicKey: keys.PublicKey}, Token: token}, err
}

func (c *Controller) list(root *os.Root) ([]map[string]any, error) {
	out := []map[string]any{}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".json")
		if !deviceID.MatchString(name) || name == entry.Name() {
			continue
		}
		t, err := load(root, name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if t.Paired {
			out = append(out, t.public())
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out, nil
}

func (p *peer) close() {
	if p.conn.client != nil {
		p.conn.client.Close()
		p.conn = connection{}
	}
}

func (p *peer) connect(ctx context.Context, t target, code string) (connection, error) {
	if p.conn.client != nil {
		select {
		case <-p.conn.client.Done():
		default:
			if code == "" && p.conn.target.ID == t.ID && p.conn.target.accountToken == t.accountToken {
				return p.conn, nil
			}
		}
		p.close()
	}
	name, _ := os.Hostname()
	hostname := []rune(strings.ToValidUTF8(name, ""))
	name = "Godbot Workbench · " + string(hostname[:min(18, len(hostname))])
	greeting := linkproto.HandshakeHello{Name: &name}
	if code != "" {
		greeting.PairingCode = &code
	}
	client, err := link.DialClient(ctx, link.ClientOptions{URL: t.Server, Identity: t.Identity, AccessToken: t.Token, AccountToken: t.accountToken, PeerID: t.ID, PeerKey: t.Key, Hello: greeting})
	if err != nil {
		return connection{}, err
	}
	conn := connection{client: client, target: t}
	raw, err := client.Call(ctx, "bot", map[string]any{"endpoint": "hello", "payload": map[string]any{"api": []int{1}}})
	var reply struct {
		OK    bool  `json:"ok"`
		Value hello `json:"value"`
	}
	if err == nil && (json.Unmarshal(raw, &reply) != nil || !reply.OK || reply.Value.API != 1 || reply.Value.Plugin.Name != "dsh-godbot" || reply.Value.Scope != team.WorkbenchScope || !slices.Contains(reply.Value.Capabilities, "state")) {
		err = errors.New("the target does not support scoped remote workbenches")
	}
	if err != nil {
		client.Close()
		return connection{}, err
	}
	conn.hello = reply.Value
	p.conn = conn
	return conn, nil
}

func (c *Controller) manage(ctx context.Context, req Request) (any, connection, error) {
	var empty connection
	var offer linkproto.PairingOffer
	var err error
	if req.Action == "pair" || req.Action == "inspect" {
		offer, err = parseOffer(req.Offer)
		if err != nil {
			return nil, empty, err
		}
		req.ID = offer.HostDeviceID
		if req.Action == "inspect" {
			return (target{ID: req.ID, Name: offer.Name, Key: offer.HostKey}).public(), empty, nil
		}
	}
	if req.Action != "list" && !deviceID.MatchString(req.ID) {
		return nil, empty, errors.New("choose a paired workbench")
	}
	c.lifetime.RLock()
	defer c.lifetime.RUnlock()
	if c.closed {
		return nil, empty, errors.New("the local workbench is closing")
	}
	if req.Action == "pair" {
		if err := os.MkdirAll(c.dir, 0700); err != nil {
			return nil, empty, err
		}
	}
	root, err := os.OpenRoot(c.dir)
	if errors.Is(err, os.ErrNotExist) {
		switch req.Action {
		case "list":
			return c.addAccountTargets(ctx, []map[string]any{}), empty, nil
		case "open", "call":
			return c.manageAccount(ctx, req)
		}
	}
	if err != nil {
		return nil, empty, errors.New("no saved workbench is available")
	}
	defer root.Close()
	if req.Action == "list" {
		list, err := c.list(root)
		if err == nil {
			list = c.addAccountTargets(ctx, list)
		}
		return list, empty, err
	}
	// Only enrolled identities and explicit one-time invitations own a dial lock.
	if req.Action != "pair" {
		if _, err := root.Stat(req.ID + ".json"); err != nil {
			if errors.Is(err, os.ErrNotExist) && (req.Action == "open" || req.Action == "call") {
				return c.manageAccount(ctx, req)
			}
			return nil, empty, errors.New("no saved workbench is available")
		}
	}
	p := c.peer(req.ID)
	p.mu.Lock()
	defer p.mu.Unlock()
	t, err := load(root, req.ID)
	if req.Action == "pair" && errors.Is(err, os.ErrNotExist) {
		// Save the identity before the target consumes its one-time code. A retry
		// after a disconnect can authenticate with exactly the same private key.
		t, err = newTarget(offer)
		if err == nil {
			err = save(root, t)
		}
	}
	if err != nil {
		return nil, empty, errors.New("could not read the saved workbench")
	}
	if req.Action == "forget" {
		if err := root.Remove(req.ID + ".json"); err != nil {
			return nil, empty, err
		}
		p.close()
		return true, empty, nil
	}
	if req.Action != "pair" && !t.Paired {
		return nil, empty, errors.New("finish pairing this workbench first")
	}
	if req.Action == "pair" {
		t.Server, t.Name = offer.Server, offer.Name
	}
	conn, err := p.connect(ctx, t, offer.Code)
	if err != nil {
		return nil, empty, err
	}
	if req.Action == "pair" {
		t.Paired = true
		if err := save(root, t); err != nil {
			p.close()
			return nil, empty, err
		}
	}
	return t.public(), conn, nil
}

func (c *Controller) Handle(ctx context.Context, raw json.RawMessage) team.Reply {
	if team.RPCCaller(ctx) != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Only the signed-in browser owner can use remote workbenches.")
	}
	var req Request
	if json.Unmarshal(raw, &req) != nil {
		return team.Failure("bot/invalid", "Invalid workbench request.")
	}
	switch req.Action {
	case "list", "pair", "inspect", "forget", "open":
	case "call":
		if team.WorkbenchCapability(req.Endpoint) == "" || req.Endpoint == "hello" {
			return team.Failure("bot/forbidden", "This operation is outside the workbench grant.")
		}
	default:
		return team.Failure("bot/invalid", "Unknown workbench action.")
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	result, conn, err := c.manage(ctx, req)
	if err == nil && req.Action != "call" {
		return team.Success(result)
	}
	if err == nil && !slices.Contains(conn.hello.Capabilities, team.WorkbenchCapability(req.Endpoint)) {
		return team.Failure("bot/unavailable", "This operation is unavailable on the target.")
	}
	if err == nil {
		var raw json.RawMessage
		raw, err = conn.client.Call(ctx, "bot", req.Request)
		if err == nil {
			var reply team.Reply
			if json.Unmarshal(raw, &reply) == nil && (reply.OK || reply.Error != nil) {
				return reply
			}
			err = errors.New("invalid response from the remote workbench")
		}
	}
	var fault *link.CallError
	if errors.As(err, &fault) {
		return team.Failure(fault.Code, fault.Message)
	}
	return team.Failure("bot/refused", err.Error())
}

func (c *Controller) Close() {
	c.lifetime.Lock()
	defer c.lifetime.Unlock()
	c.closed = true
	c.AccountChanged()
	for _, p := range c.peers {
		p.close()
	}
}

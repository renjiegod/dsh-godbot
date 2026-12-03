package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type Dispatch func(context.Context, string, string, json.RawMessage) (any, error)

type coordinatorConfig struct {
	Identity identity `json:"identity"`
	Relay    string   `json:"relay"`
}

type Coordinator struct {
	mu        sync.Mutex
	ctx       context.Context
	dir, name string
	config    coordinatorConfig
	registry  *link.Registry
	host      *link.HostLink
	dispatch  Dispatch
	closed    bool
}

// NewCoordinator only starts a link if this workspace previously enabled its cluster.
func NewCoordinator(ctx context.Context, home, name string, dispatch Dispatch) (*Coordinator, error) {
	c := &Coordinator{ctx: ctx, dir: filepath.Join(home, "cluster", "coordinator"), name: name, dispatch: dispatch}
	var members []link.PairedDevice
	if err := loadJSON(filepath.Join(c.dir, "members.json"), &members); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	c.registry = link.NewRegistry(members, func(next []link.PairedDevice) error { return saveJSON(filepath.Join(c.dir, "members.json"), next) }, nil)
	err := loadJSON(filepath.Join(c.dir, "identity.json"), &c.config)
	if errors.Is(err, os.ErrNotExist) && len(members) == 0 {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err = c.config.Identity.validate(); err != nil {
		return nil, err
	}
	if c.config.Relay, err = linkproto.MachineRelayURL(c.config.Relay); err != nil {
		return nil, err
	}
	if err = c.start(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Coordinator) start() error {
	h, err := link.NewHostLink(link.HostOptions{URL: c.config.Relay, Identity: c.config.Identity.DeviceIdentity, AccessToken: c.config.Identity.Token, Name: &c.name, Admits: c.registry.Admits, Authorize: c.registry.Authorize, Handle: c.handle})
	if err == nil {
		c.host = h
		h.Start(c.ctx)
	}
	return err
}

func (c *Coordinator) handle(ctx context.Context, method string, params json.RawMessage, req link.Request) (any, error) {
	// Revocation also applies to an RPC that arrived on an already authenticated tunnel.
	enrolled := false
	for _, member := range c.registry.List() {
		if member.DeviceID == req.DeviceID {
			enrolled = true
			break
		}
	}
	if !enrolled {
		return nil, &link.CallError{Code: "bot/forbidden", Message: "Worker enrollment was revoked"}
	}
	switch method {
	case "cluster.hello":
		return map[string]any{"protocol": 1, "id": req.DeviceID}, nil
	case "cluster.claim", "cluster.report", "cluster.check":
		out, err := c.dispatch(ctx, req.DeviceID, strings.TrimPrefix(method, "cluster."), params)
		var coded interface{ ClusterCode() string }
		if errors.As(err, &coded) {
			return nil, &link.CallError{Code: coded.ClusterCode(), Message: err.Error()}
		}
		return out, err
	default:
		return nil, &link.CallError{Code: "UNKNOWN_METHOD", Message: "Unknown cluster worker method"}
	}
}

// A mistyped first relay remains correctable while no worker has paired.
func (c *Coordinator) activate(relay string) (*link.HostLink, coordinatorConfig, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var empty coordinatorConfig
	if c.closed {
		return nil, empty, errors.New("cluster is closed")
	}
	if relay == "" {
		relay = c.config.Relay
	}
	normalized, err := linkproto.MachineRelayURL(relay)
	if err != nil {
		return nil, empty, err
	}
	if c.host != nil && c.config.Relay == normalized {
		return c.host, c.config, nil
	}
	if c.host != nil {
		if len(c.registry.List()) > 0 {
			return nil, empty, errors.New("revoke existing workers before changing the cluster relay")
		}
		c.registry.ClosePairing()
		c.host.Stop()
		c.host = nil
		// A handshake already in flight may have finished during shutdown.
		if len(c.registry.List()) > 0 {
			if err = c.start(); err != nil {
				return nil, empty, err
			}
			return nil, empty, errors.New("revoke existing workers before changing the cluster relay")
		}
	}
	next := c.config
	if next.Identity.DeviceID == "" {
		next.Identity, err = newIdentity()
		if err != nil {
			return nil, empty, err
		}
	}
	next.Relay = normalized
	if err = saveJSON(filepath.Join(c.dir, "identity.json"), next); err != nil {
		return nil, empty, err
	}
	c.config = next
	if err = c.start(); err != nil {
		return nil, empty, err
	}
	return c.host, c.config, nil
}

func (c *Coordinator) Invite(ctx context.Context, relay string) (map[string]any, error) {
	h, config, err := c.activate(relay)
	if err != nil {
		return nil, err
	}
	online, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err = h.WaitOnline(online); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.host != h {
		return nil, errors.New("cluster relay changed during pairing")
	}
	code, expiry, err := c.registry.OpenPairing()
	if err != nil {
		return nil, err
	}
	offer := linkproto.PairingOffer{Server: config.Relay, HostDeviceID: config.Identity.DeviceID, HostKey: config.Identity.PublicKey, Code: code, Name: c.name}
	return map[string]any{"uri": linkproto.ClusterPairingURI(offer), "expiresAt": expiry.UnixMilli(), "hostId": offer.HostDeviceID}, nil
}

func (c *Coordinator) Members() []map[string]any {
	result := []map[string]any{}
	for _, d := range c.registry.List() {
		result = append(result, map[string]any{"id": d.DeviceID, "name": d.Name, "pairedAt": d.PairedAt})
	}
	return result
}

func (c *Coordinator) Revoke(ctx context.Context, id string) error {
	c.mu.Lock()
	h := c.host
	c.mu.Unlock()
	_, err := c.registry.Revoke(id)
	if h != nil {
		h.Disconnect(id)
	}
	return err
}

func (c *Coordinator) Close() {
	c.mu.Lock()
	h := c.host
	c.closed = true
	c.mu.Unlock()
	if h != nil {
		h.Stop()
	}
}

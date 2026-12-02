package host

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/secrets"
)

// A capability connection belongs to one Bot. Keeping its private configuration
// separate from team-wide connector records also prevents it from appearing in
// the connector settings or another Bot's catalog.
type capabilitySpec struct {
	botID, name, fingerprint string
	item                     object
}

func capabilityMountID(botID, name string) string { return "capability/" + botID + "/" + name }

func (m *mount) serverName() string {
	if m.capability != nil {
		return m.capability.name
	}
	return m.id
}

func fingerprintCapability(item object) string {
	return fmt.Sprintf("%x", sha256.Sum256(mustJSON(item)))
}

func (h *connectorHub) currentCapability(spec *capabilitySpec) bool {
	var current bool
	h.r.read(func(st *teamState) {
		for _, item := range expandCapabilities(st, strs(st.bot(spec.botID)["capabilities"])) {
			if str(item["name"]) == spec.name && fingerprintCapability(item) == spec.fingerprint {
				current = true
				return
			}
		}
	})
	return current
}

func (h *connectorHub) capabilitySettings() map[string]*capabilitySpec {
	wanted := map[string]*capabilitySpec{}
	h.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			id := str(bot["id"])
			for _, item := range expandCapabilities(st, strs(bot["capabilities"])) {
				name := str(item["name"])
				if str(item["kind"]) == "mcp" && str(item["transport"]) == "streamable-http" {
					wanted[capabilityMountID(id, name)] = &capabilitySpec{id, name, fingerprintCapability(item), cloneObject(item)}
				}
			}
		}
	})
	return wanted
}

func (h *connectorHub) capabilityValues(spec *capabilitySpec) (connectors.Upstream, error) {
	entries, values := h.r.storedSecrets()
	lookup := map[string]string{}
	for _, entry := range entries {
		if entry.CanUse(spec.botID) && values[entry.Name] != "" {
			lookup[entry.Name] = values[entry.Name]
		}
	}
	var missing string
	resolve := func(value string, encoded bool) string {
		return secrets.Reference.ReplaceAllStringFunc(value, func(ref string) string {
			name := strings.TrimPrefix(ref, "$"+secrets.EnvPrefix)
			literal, ok := lookup[name]
			if !ok {
				missing = name
			}
			if encoded {
				return secrets.EncodeURLComponent(literal)
			}
			return literal
		})
	}
	up := connectors.Upstream{URL: resolve(str(spec.item["url"]), true), Headers: map[string]string{}}
	for name, raw := range obj(spec.item["headers"]) {
		up.Headers[name] = resolve(str(raw), false)
	}
	if missing != "" {
		return connectors.Upstream{}, fmt.Errorf("secret %s is missing or unavailable for this Bot", missing)
	}
	return up, nil
}

func secureCapabilityURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && (strings.EqualFold(u.Hostname(), "localhost") || ip.IsLoopback())
}

func (h *connectorHub) capabilityTransport(spec *capabilitySpec) (connectors.Transport, error) {
	up, err := h.capabilityValues(spec)
	if err != nil {
		return nil, err
	}
	if !secureCapabilityURL(up.URL) {
		return nil, fmt.Errorf("MCP capability %s requires HTTPS or a loopback address", spec.name)
	}
	return &connectors.HTTP{Client: h.http, Upstream: func() (connectors.Upstream, bool) {
		if !h.currentCapability(spec) {
			return connectors.Upstream{}, false
		}
		current, err := h.capabilityValues(spec)
		return current, err == nil && secureCapabilityURL(current.URL)
	}}, nil
}

// syncCapabilities runs within the team's connector reconciliation lock.
func (h *connectorHub) syncCapabilities() {
	wanted := h.capabilitySettings()
	h.mu.Lock()
	var gone []string
	for id, old := range h.mounts {
		if old.capability == nil {
			continue
		}
		spec := wanted[id]
		if spec != nil && old.fp == spec.fingerprint && old.client != nil {
			delete(wanted, id)
		} else {
			gone = append(gone, id)
		}
	}
	h.mu.Unlock()
	for _, id := range gone {
		h.unmount(id)
		h.setStatus(id, nil)
	}
	for id, spec := range wanted {
		if h.isStopped() || !h.currentCapability(spec) {
			continue
		}
		m := &mount{id: id, fp: spec.fingerprint, capability: spec, stop: make(chan struct{})}
		h.setStatus(id, &connectorStatus{state: "connecting"})
		transport, err := h.capabilityTransport(spec)
		if err == nil {
			err = h.connect(m, transport, nil)
		}
		h.mu.Lock()
		stopped := h.stopped
		if !stopped {
			h.mounts[id] = m
		}
		h.mu.Unlock()
		if stopped {
			h.closeMount(m)
			return
		}
		if err != nil {
			h.setStatus(id, &connectorStatus{state: "error", err: h.reason(err)})
			continue
		}
		h.setStatus(id, nil)
		go h.supervise(m)
	}
}

func (h *connectorHub) capabilityStatus(botID, name string) object {
	id := capabilityMountID(botID, name)
	h.mu.Lock()
	defer h.mu.Unlock()
	if status, ok := h.statuses[id]; ok {
		return object{"state": status.state, "error": status.err}
	}
	if h.usable(nil, h.mounts[id], botID) {
		return object{"state": "ready"}
	}
	return object{"state": "connecting"}
}

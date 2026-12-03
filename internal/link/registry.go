package link

import (
	"crypto/subtle"
	"sync"
	"time"

	"github.com/renjiegod/godbot/pkg/linkproto"
)

// PairedDevice is a phone this computer trusts, as phone.json lists it.
type PairedDevice struct {
	DeviceID    string `json:"deviceId"`
	IdentityKey string `json:"identityKey"`
	Name        string `json:"name"`
	PairedAt    int64  `json:"pairedAt"`
	Scope       string `json:"scope,omitempty"`
}

const (
	pairingTTL      = 5 * time.Minute
	pairingMaxMiss  = 5
	pairingCodeSize = 18
)

type openPairing struct {
	code      string
	expiresAt time.Time
	misses    int
	scope     string
}

// Registry is the phones a computer trusts and the one pairing code it may have open.
// A code works once, ends after five minutes and closes after five wrong tries.
type Registry struct {
	writes   sync.Mutex
	mu       sync.Mutex
	devices  []PairedDevice // in pairing order, as the Map in DeviceRegistry keeps them
	pairing  *openPairing
	onChange func([]PairedDevice) error
	now      func() time.Time
}

// NewRegistry starts with the paired devices. onChange saves each proposed list
// before a new device can be trusted. The callback can read the registry.
func NewRegistry(devices []PairedDevice, onChange func([]PairedDevice) error, now func() time.Time) *Registry {
	if now == nil {
		now = time.Now
	}
	r := &Registry{onChange: onChange, now: now}
	for _, device := range devices {
		r.put(device)
	}
	return r
}

func (r *Registry) put(device PairedDevice) {
	r.devices = upsert(r.devices, device)
}

func upsert(devices []PairedDevice, device PairedDevice) []PairedDevice {
	for i := range devices {
		if devices[i].DeviceID == device.DeviceID {
			devices[i] = device
			return devices
		}
	}
	return append(devices, device)
}

// List returns a copy of the paired devices.
func (r *Registry) List() []PairedDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]PairedDevice(nil), r.devices...)
}

// OpenPairing makes a new one-time code (18 random bytes, base64url).
func (r *Registry) OpenPairing() (code string, expiresAt time.Time, err error) {
	return r.openPairing("")
}

func (r *Registry) openPairing(scope string) (code string, expiresAt time.Time, err error) {
	code, err = linkproto.RandomToken(pairingCodeSize)
	if err != nil {
		return "", time.Time{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pairing = &openPairing{code: code, scope: scope, expiresAt: r.now().Add(pairingTTL)}
	return code, r.pairing.expiresAt, nil
}

// ClosePairing drops the open code.
func (r *Registry) ClosePairing() {
	r.mu.Lock()
	r.pairing = nil
	r.mu.Unlock()
}

// PairingOpen reports whether a code is open and not expired.
func (r *Registry) PairingOpen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pairingOpenLocked()
}

func (r *Registry) pairingOpenLocked() bool {
	if r.pairing != nil && !r.now().Before(r.pairing.expiresAt) {
		r.pairing = nil
	}
	return r.pairing != nil
}

// Admits reports whether a device may start a handshake: it is paired, or a code is open.
func (r *Registry) Admits(deviceID, identityKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.matches(deviceID, identityKey) || r.pairingOpenLocked()
}

// Authorize is the check after the handshake: a paired device, or a new one that holds
// the open code (which it then uses up). A pairing that cannot be saved is refused, as
// phone.js's failed write fails the handshake.
func (r *Registry) Authorize(deviceID, identityKey string, hello linkproto.HandshakeHello) bool {
	r.writes.Lock()
	defer r.writes.Unlock()
	r.mu.Lock()
	if r.matches(deviceID, identityKey) {
		r.mu.Unlock()
		return true
	}
	if hello.PairingCode == nil || !r.pairingOpenLocked() {
		r.mu.Unlock()
		return false
	}
	if !sameText(*hello.PairingCode, r.pairing.code) {
		r.pairing.misses++
		if r.pairing.misses >= pairingMaxMiss {
			r.pairing = nil
		}
		r.mu.Unlock()
		return false
	}
	scope := r.pairing.scope
	r.pairing = nil
	name := ""
	if hello.Name != nil {
		name = *hello.Name
	}
	list := upsert(append([]PairedDevice(nil), r.devices...),
		PairedDevice{DeviceID: deviceID, IdentityKey: identityKey, Name: name, Scope: scope, PairedAt: r.now().UnixMilli()})
	r.mu.Unlock()
	if r.onChange != nil && r.onChange(list) != nil {
		return false
	}
	r.mu.Lock()
	r.devices = list
	r.mu.Unlock()
	return true
}

// Revoke forgets a device; it reports whether it was paired, and whether the new list
// could not be saved.
func (r *Registry) Revoke(deviceID string) (bool, error) {
	r.writes.Lock()
	defer r.writes.Unlock()
	r.mu.Lock()
	index := -1
	for i, device := range r.devices {
		if device.DeviceID == deviceID {
			index = i
		}
	}
	if index < 0 {
		r.mu.Unlock()
		return false, nil
	}
	list := make([]PairedDevice, 0, len(r.devices)-1)
	list = append(list, r.devices[:index]...)
	list = append(list, r.devices[index+1:]...)
	r.mu.Unlock()
	if r.onChange != nil {
		if err := r.onChange(list); err != nil {
			return false, err
		}
	}
	r.mu.Lock()
	r.devices = list
	r.mu.Unlock()
	return true, nil
}

func (r *Registry) matches(deviceID, identityKey string) bool {
	for _, device := range r.devices {
		if device.DeviceID == deviceID {
			return sameText(device.IdentityKey, identityKey)
		}
	}
	return false
}

func sameText(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (r *Registry) peerScope(id string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, peer := range r.devices {
		if peer.DeviceID == id {
			return peer.Scope, true
		}
	}
	return "", false
}

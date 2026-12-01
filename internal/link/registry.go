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
}

// Registry is the phones a computer trusts and the one pairing code it may have open.
// A code works once, ends after five minutes and closes after five wrong tries.
type Registry struct {
	mu       sync.Mutex
	devices  []PairedDevice // in pairing order, as the Map in DeviceRegistry keeps them
	pairing  *openPairing
	onChange func([]PairedDevice) error
	now      func() time.Time
}

// NewRegistry starts with the paired devices; onChange runs (outside the lock) after
// each pairing or removal with the new list, and saves it.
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
	for i := range r.devices {
		if r.devices[i].DeviceID == device.DeviceID {
			r.devices[i] = device
			return
		}
	}
	r.devices = append(r.devices, device)
}

// List returns a copy of the paired devices.
func (r *Registry) List() []PairedDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]PairedDevice(nil), r.devices...)
}

// OpenPairing makes a new one-time code (18 random bytes, base64url).
func (r *Registry) OpenPairing() (code string, expiresAt time.Time, err error) {
	code, err = linkproto.RandomToken(pairingCodeSize)
	if err != nil {
		return "", time.Time{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pairing = &openPairing{code: code, expiresAt: r.now().Add(pairingTTL)}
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
	r.pairing = nil
	name := ""
	if hello.Name != nil {
		name = *hello.Name
	}
	r.put(PairedDevice{DeviceID: deviceID, IdentityKey: identityKey, Name: name, PairedAt: r.now().UnixMilli()})
	list := append([]PairedDevice(nil), r.devices...)
	r.mu.Unlock()
	if r.onChange != nil && r.onChange(list) != nil {
		return false
	}
	return true
}

// Revoke forgets a device; it reports whether it was paired, and whether the new list
// could not be saved.
func (r *Registry) Revoke(deviceID string) (bool, error) {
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
	r.devices = append(r.devices[:index], r.devices[index+1:]...)
	list := append([]PairedDevice(nil), r.devices...)
	r.mu.Unlock()
	if r.onChange != nil {
		return true, r.onChange(list)
	}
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

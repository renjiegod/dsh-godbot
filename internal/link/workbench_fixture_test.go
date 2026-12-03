package link

import (
	"errors"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
)

// WorkbenchTargetForTest starts a complete team link behind an isolated in-process relay.
func WorkbenchTargetForTest(t *testing.T, name string, backend Team) *Phone {
	t.Helper()
	relay := newFakeRelay(t, false)
	p := NewPhone(PhoneOptions{Store: &memoryStore{}, Relay: relay.url(), Hostname: name, RetryMin: time.Millisecond, RetryMax: 20 * time.Millisecond})
	p.Serve(t.Context(), backend, httpapi.NewHub())
	t.Cleanup(p.Close)
	if _, err := p.Endpoint(t.Context(), "phone-set", map[string]any{"on": true}); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitOnline(t.Context()); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestScopedRevokeCanRetryFailedSave(t *testing.T) {
	fail := true
	registry := NewRegistry([]PairedDevice{{DeviceID: "peer", IdentityKey: "key", Scope: "workbench"}}, func([]PairedDevice) error {
		if fail {
			return errors.New("unavailable store")
		}
		return nil
	}, nil)
	if _, err := registry.Revoke("peer"); err == nil || !registry.Admits("peer", "key") {
		t.Fatal("failed revoke changed published state")
	}
	fail = false
	if removed, err := registry.Revoke("peer"); err != nil || !removed || registry.Admits("peer", "key") {
		t.Fatal("retry did not revoke")
	}
}

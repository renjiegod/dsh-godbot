package link

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/pkg/linkproto"
)

func TestClientRunsEncryptedRPCThroughGoHostLink(t *testing.T) {
	relay := newFakeRelay(t, false)
	host := newIdentity(t)
	peer := newIdentity(t)
	h := startHost(t, relay, HostOptions{
		Identity: host,
		Authorize: func(deviceID, identityKey string, hello linkproto.HandshakeHello) bool {
			return deviceID == peer.DeviceID && identityKey == peer.PublicKey &&
				hello.PairingCode != nil && *hello.PairingCode == "isolated-offer"
		},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	token, err := linkproto.RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	code := "invalid-offer"
	opts := ClientOptions{URL: relay.url(), Identity: peer, AccessToken: token,
		PeerID: host.DeviceID, PeerKey: host.PublicKey, Hello: linkproto.HandshakeHello{PairingCode: &code}}
	if client, err := DialClient(ctx, opts); err == nil {
		client.Close()
		t.Fatal("a controller with an invalid offer connected")
	}
	code = "isolated-offer"
	client, err := DialClient(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	eventually(t, "authenticated controller ready", func() bool {
		got := h.ConnectedDevices()
		return len(got) == 1 && got[0] == peer.DeviceID
	})
	want := strings.Repeat("a", 300_000)
	response, err := client.Call(ctx, "echo", map[string]string{"text": want})
	var got map[string]string
	if err != nil || json.Unmarshal(response, &got) != nil || got["text"] != want {
		t.Fatalf("fragmented encrypted call failed: %v", err)
	}
	_, err = client.Call(ctx, "unknown", nil)
	var fault *CallError
	if !errors.As(err, &fault) || fault.Code != "METHOD_NOT_FOUND" {
		t.Fatalf("remote error = %v", err)
	}
	relay.checkClean(t)
}

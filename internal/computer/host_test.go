package computer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

func TestTerminalRequiresLocalApprovalAndSameTunnel(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	host, err := Start(t.Context(), Options{Home: home, Relay: "ws://127.0.0.1:1", Name: "Test workstation"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	if host.account.HomeDir != home {
		t.Fatal("the test terminal would start outside the isolated home")
	}

	local := func(method string, args ...string) json.RawMessage {
		t.Helper()
		value, err := Local(home, method, args)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return value
	}
	pair := func() linkproto.PairingOffer {
		t.Helper()
		var offer struct{ URI string }
		if err := json.Unmarshal(local("pair"), &offer); err != nil {
			t.Fatal(err)
		}
		parsed, err := linkproto.ParseMachinePairingURI(offer.URI)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	pairOffer := pair()
	controller, err := linkproto.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	deviceID, err := linkproto.DeviceIDFor(controller.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	local("cancel-pair")
	if host.trust.Authorize(deviceID, controller.PublicKey, linkproto.HandshakeHello{PairingCode: &pairOffer.Code}) {
		t.Fatal("canceled offer granted trust")
	}
	pairOffer = pair()
	if !host.trust.Authorize(deviceID, controller.PublicKey, linkproto.HandshakeHello{PairingCode: &pairOffer.Code}) {
		t.Fatal("valid offer could not enroll the controller")
	}
	peer := link.Request{DeviceID: deviceID, TunnelID: "first-tunnel"}
	other := link.Request{DeviceID: deviceID, TunnelID: "second-tunnel"}
	call := func(method string, data any, caller link.Request, wantCode string) map[string]any {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		result, err := host.remote(t.Context(), method, raw, caller)
		if wantCode != "" {
			var fault *link.CallError
			if !errors.As(err, &fault) || fault.Code != wantCode {
				t.Fatalf("%s wanted %s, got %v", method, wantCode, err)
			}
			return nil
		}
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return result.(map[string]any)
	}
	offered := call("session.open", map[string]any{"requestId": "request-one", "mode": "terminal"}, peer, "")
	if offered["state"] != "pending" {
		t.Fatalf("terminal session should need approval: %v", offered)
	}
	id := offered["sessionId"].(string)
	params := map[string]any{"sessionId": id, "cols": 80, "rows": 25}
	call("terminal.open", params, peer, "SESSION_CLOSED")
	call("session.status", params, other, "SESSION_NOT_FOUND")
	local("approve", id)
	call("terminal.open", params, peer, "")
	call("terminal.open", params, other, "SESSION_NOT_FOUND")

	write := func(seq int, input, wantCode string) map[string]any {
		t.Helper()
		return call("terminal.write", map[string]any{
			"sessionId": id, "seq": seq, "data": base64.StdEncoding.EncodeToString([]byte(input)),
		}, peer, wantCode)
	}
	write(2, "ignored", "INPUT_GAP")
	if ack := write(1, "printf '%s%s\\n' godbot-remote proof\r", "")["ack"]; ack != int64(1) {
		t.Fatalf("first input acknowledgement: %v", ack)
	}
	write(1, "printf 'DUPLICATED-INPUT'\r", "")
	write(2, "exit 7\r", "")

	cursor := 0
	var output strings.Builder
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		result := call("terminal.read", map[string]any{"sessionId": id, "cursor": cursor, "waitMs": 250}, peer, "")
		cursor = result["cursor"].(int)
		bytes, err := base64.StdEncoding.DecodeString(result["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(bytes)
		if result["exited"] == true {
			if result["exitCode"] != 7 || !strings.Contains(output.String(), "godbot-remoteproof") || strings.Contains(output.String(), "DUPLICATED-INPUT") {
				t.Fatalf("wrong terminal output or exit: %v %q", result, output.String())
			}
			break
		}
	}
	if !time.Now().Before(deadline) {
		t.Fatal("approved PTY did not exit")
	}
	local("revoke", deviceID)
	call("terminal.open", params, peer, "SESSION_CLOSED")
	host.Close()

	restarted, err := Start(context.Background(), Options{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if restarted.trust.Admits(deviceID, controller.PublicKey) || restarted.config.identity.DeviceID != pairOffer.HostDeviceID {
		t.Fatal("restarting changed the host identity or restored a revoked controller")
	}
}

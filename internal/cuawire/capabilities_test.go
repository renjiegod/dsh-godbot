package cuawire

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

var testIdentity = Identity{
	ExecutableSHA256: sha256.Sum256([]byte("a fixture executable")), PID: 123,
	InstanceID: "EC81E776-8494-42A0-A0DF-FABC6F1E62AE",
}

const fixtureResult = `{"permissions":{"accessibility":true,"screenRecording":false},"sessionLocked":null}`

func TestProbeCapabilitiesChecksExactWireAndTrustedPeer(t *testing.T) {
	var verified atomic.Bool
	var approvals int
	var conn net.Conn
	conn = probeFixture(t, func(peer net.Conn) {
		in := bufio.NewReader(peer)
		hello := fixtureRead(t, in)
		if !verified.Load() {
			t.Error("probe wrote a hello before peer verification")
		}
		var frame struct {
			Type       string         `json:"type"`
			Protocol   int            `json:"protocol"`
			RuntimeKey string         `json:"runtimeKey"`
			Config     map[string]int `json:"config"`
		}
		if err := json.Unmarshal(hello, &frame); err != nil || frame.Type != "hello" || frame.Protocol != 1 ||
			frame.RuntimeKey != fixtureKey() || len(frame.Config) != 8 || frame.Config["maxRequestBytes"] != 1024 ||
			frame.Config["maxResponseBytes"] != 1024 || frame.Config["axTimeoutMs"] != 1000 ||
			frame.Config["screenshotTimeoutMs"] != 1000 || frame.Config["timeoutMs"] != 1000 || frame.Config["graceMs"] != 1000 {
			t.Errorf("incorrect CUA hello: %s", hello)
		}
		for _, key := range []string{"maxClickHoldMs", "textEventIntervalMs"} {
			if value, ok := frame.Config[key]; !ok || value != 0 {
				t.Errorf("hello lacks the bounded %s option: %s", key, hello)
			}
		}
		fixtureWrite(t, peer, fixtureReady(testIdentity, 1))
		id := fixtureRequest(t, in)
		fixtureWrite(t, peer, fmt.Sprintf(`{"id":%q,"result":%s}`+"\n", id, fixtureResult))
		checkProbeClosed(t, in)
	})
	options := fixtureOptions()
	options.VerifyPeer = func(_ context.Context, actual net.Conn, target Identity) error {
		if actual != conn || target != testIdentity {
			return errors.New("unexpected peer or verification pin")
		}
		verified.Store(true)
		return nil
	}
	options.Authorize = func(context.Context) bool { approvals++; return true }
	status, err := ProbeCapabilities(t.Context(), conn, options)
	if err != nil || !status.Accessibility || status.ScreenRecording || status.SessionLocked != nil || approvals != 4 {
		t.Fatalf("capabilities = %+v, err = %v, authority checks = %d", status, err, approvals)
	}
}

func TestProbeCapabilitiesRejectsInvalidIdentityAndFrames(t *testing.T) {
	wrongProcess := testIdentity
	wrongProcess.PID++
	wrongInstance := testIdentity
	wrongInstance.InstanceID = "66587081-135A-462A-BAA4-E639C43D9750"
	wrongExecutable := testIdentity
	wrongExecutable.ExecutableSHA256[0] ^= 1
	for _, tc := range []struct {
		name, frame string
		want        error
	}{
		{"protocol version", fixtureReady(testIdentity, 2), ErrProtocol},
		{"wrong process", fixtureReady(wrongProcess, 1), ErrPeer},
		{"wrong instance", fixtureReady(wrongInstance, 1), ErrPeer},
		{"wrong executable", fixtureReady(wrongExecutable, 1), ErrPeer},
		{"duplicate field", strings.Replace(fixtureReady(testIdentity, 1), `"pid":123`, `"pid":1,"pid":123`, 1), ErrProtocol},
		{"casefolded field", strings.Replace(fixtureReady(testIdentity, 1), `"pid"`, `"PID"`, 1), ErrProtocol},
		{"non UTF-8", "{\"type\":\"\xff\"}\n", ErrProtocol},
		{"multiple frames on one line", "{} {}\n", ErrProtocol},
		{"handshake refusal", `{"type":"error","code":"NATIVE_IO","message":"private path"}` + "\n", ErrRefused},
		{"oversized handshake", strings.Repeat(" ", handshakeBytes) + "\n", ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := probeFixture(t, func(peer net.Conn) {
				in := bufio.NewReader(peer)
				fixtureRead(t, in)
				// Rejecting an overlong frame can close the socket during write.
				_, _ = io.WriteString(peer, tc.frame)
				checkProbeClosed(t, in)
			})
			if result, err := ProbeCapabilities(t.Context(), conn, fixtureOptions()); err != tc.want || result != (Capabilities{}) {
				t.Fatalf("capabilities = %+v, err = %v, want %v", result, err, tc.want)
			}
		})
	}
}

func TestProbeCapabilitiesRequiresMatchingTypedReply(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		want        error
	}{
		{"different request", `{"id":"wrong","result":` + fixtureResult + `}`, ErrProtocol},
		{"error and result", `{"id":%q,"result":` + fixtureResult + `,"error":{}}`, ErrProtocol},
		{"refused", `{"id":%q,"error":{"code":"NATIVE_IO","message":"private path"}}`, ErrRefused},
		{"missing lock status", `{"id":%q,"result":{"permissions":{"accessibility":true,"screenRecording":false}}}`, ErrProtocol},
		{"missing permission", `{"id":%q,"result":{"permissions":{"accessibility":null,"screenRecording":false},"sessionLocked":false}}`, ErrProtocol},
		{"extra result field", `{"id":%q,"result":{"permissions":{"accessibility":true,"screenRecording":false},"sessionLocked":false,"private":"undelivered"}}`, ErrProtocol},
		{"large reply", strings.Repeat(" ", operationBytes) + `{"id":%q,"result":` + fixtureResult + `}`, ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := probeFixture(t, func(peer net.Conn) {
				in := bufio.NewReader(peer)
				fixtureRead(t, in)
				fixtureWrite(t, peer, fixtureReady(testIdentity, 1))
				id := fixtureRequest(t, in)
				frame := tc.reply
				if strings.Contains(frame, "%q") {
					frame = fmt.Sprintf(frame, id)
				}
				fixtureWrite(t, peer, frame+"\n")
				checkProbeClosed(t, in)
			})
			if result, err := ProbeCapabilities(t.Context(), conn, fixtureOptions()); err != tc.want || result != (Capabilities{}) {
				t.Fatalf("capabilities = %+v, err = %v, want %v", result, err, tc.want)
			}
		})
	}
}

func TestProbeCapabilitiesChecksOptInAndLiveCallAuthority(t *testing.T) {
	for _, tc := range []struct {
		name          string
		disable       bool
		peerRefusal   bool
		withdrawAfter int
		want          error
	}{
		{"disabled", true, false, 0, ErrAuthorization},
		{"no authority", false, false, 0, ErrAuthorization},
		{"unverified peer", false, true, 1, ErrPeer},
		{"revoked before hello", false, false, 1, ErrAuthorization},
		{"revoked before operation", false, false, 2, ErrAuthorization},
		{"revoked before releasing result", false, false, 3, ErrAuthorization},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := probeFixture(t, func(peer net.Conn) {
				in := bufio.NewReader(peer)
				if tc.withdrawAfter > 1 {
					fixtureRead(t, in)
					fixtureWrite(t, peer, fixtureReady(testIdentity, 1))
				}
				if tc.withdrawAfter > 2 {
					id := fixtureRequest(t, in)
					fixtureWrite(t, peer, fmt.Sprintf(`{"id":%q,"result":%s}`+"\n", id, fixtureResult))
				}
				checkProbeClosed(t, in)
			})
			opts := fixtureOptions()
			opts.Enabled = !tc.disable
			var checks, verifications int
			opts.Authorize = func(context.Context) bool { checks++; return checks <= tc.withdrawAfter }
			opts.VerifyPeer = func(context.Context, net.Conn, Identity) error {
				verifications++
				if tc.peerRefusal {
					return errors.New("invalid code signature")
				}
				return nil
			}
			if result, err := ProbeCapabilities(t.Context(), conn, opts); err != tc.want || result != (Capabilities{}) {
				t.Fatalf("capabilities = %+v, err = %v, want %v", result, err, tc.want)
			}
			if (tc.disable || tc.withdrawAfter == 0) && verifications != 0 || tc.disable && checks != 0 {
				t.Fatalf("refused call inspected a peer or authority: %d, %d", verifications, checks)
			}
		})
	}
}

func TestProbeCapabilitiesCancellationClosesTheConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := probeFixture(t, func(peer net.Conn) {
		in := bufio.NewReader(peer)
		fixtureRead(t, in)
		cancel()
		checkProbeClosed(t, in)
	})
	if result, err := ProbeCapabilities(ctx, conn, fixtureOptions()); !errors.Is(err, context.Canceled) || result != (Capabilities{}) {
		t.Fatalf("cancelled probe returned %+v, %v", result, err)
	}
}

func TestProbeCapabilitiesRequiresPinsAndPeerVerifier(t *testing.T) {
	for _, missing := range []string{"digest", "process", "instance", "verifier"} {
		t.Run(missing, func(t *testing.T) {
			conn := probeFixture(t, func(peer net.Conn) {
				checkProbeClosed(t, bufio.NewReader(peer))
			})
			opts := fixtureOptions()
			verified := false
			opts.VerifyPeer = func(context.Context, net.Conn, Identity) error { verified = true; return nil }
			switch missing {
			case "digest":
				opts.Expected.ExecutableSHA256 = [sha256.Size]byte{}
			case "process":
				opts.Expected.PID = 0
			case "instance":
				opts.Expected.InstanceID = "no UUID"
			case "verifier":
				opts.VerifyPeer = nil
			}
			if result, err := ProbeCapabilities(t.Context(), conn, opts); err != ErrPeer || result != (Capabilities{}) || verified {
				t.Fatalf("incomplete pin returned %+v, %v, verifier called = %t", result, err, verified)
			}
		})
	}
}

func fixtureOptions() ProbeOptions {
	return ProbeOptions{Enabled: true, Expected: testIdentity, Authorize: func(context.Context) bool { return true },
		VerifyPeer: func(context.Context, net.Conn, Identity) error { return nil }}
}

func fixtureKey() string { return hex.EncodeToString(testIdentity.ExecutableSHA256[:]) }

func fixtureReady(identity Identity, protocol int) string {
	return fmt.Sprintf(`{"type":"ready","protocol":%d,"runtimeKey":%q,"pid":%d,"instanceId":%q}`+"\n",
		protocol, hex.EncodeToString(identity.ExecutableSHA256[:]), identity.PID, identity.InstanceID)
}

func probeFixture(t *testing.T, serve func(net.Conn)) net.Conn {
	t.Helper()
	client, peer := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer peer.Close()
		serve(peer)
	}()
	t.Cleanup(func() { _ = client.Close(); <-done })
	return client
}

func fixtureRead(t *testing.T, in *bufio.Reader) []byte {
	t.Helper()
	frame, err := in.ReadBytes('\n')
	if err != nil {
		t.Errorf("fixture read: %v", err)
	}
	return frame
}

func fixtureWrite(t *testing.T, peer net.Conn, frame string) {
	t.Helper()
	if _, err := io.WriteString(peer, frame); err != nil {
		t.Errorf("fixture write: %v", err)
	}
}

func fixtureRequest(t *testing.T, in *bufio.Reader) string {
	t.Helper()
	var request struct {
		ID     string          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	frame := fixtureRead(t, in)
	if err := json.Unmarshal(frame, &request); err != nil || request.ID == "" || request.Method != "getCapabilities" || string(request.Params) != "{}" {
		t.Errorf("unexpected native request: %s", frame)
	}
	return request.ID
}

func checkProbeClosed(t *testing.T, in *bufio.Reader) {
	t.Helper()
	if _, err := in.ReadByte(); err != io.EOF {
		t.Errorf("the probe did not close without an additional operation: %v", err)
	}
}

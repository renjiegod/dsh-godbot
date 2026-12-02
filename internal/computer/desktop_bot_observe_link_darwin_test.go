//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func macObservationSocket(t *testing.T) func() (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "gb-observe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "observe.sock")
	addr := &net.UnixAddr{Name: path, Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return func() (*net.UnixConn, *net.UnixConn) {
		t.Helper()
		app, err := net.DialUnix("unix", nil, addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = app.Close() })
		host, err := listener.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = host.Close() })
		return host, app
	}
}

func macObservationFixturePeers() (macObservationPeerVerifier, macObservationPeerVerifier) {
	exact := func(want macObservationPeer) macObservationPeerVerifier {
		return func(_ *net.UnixConn, peer macObservationPeer) error {
			if peer != want {
				return errMacObservationPeer
			}
			return nil
		}
	}
	return exact(macObservationPeer{pid: 321, identity: desktopBundleIdentity, signer: desktopBundleSigner}),
		exact(macObservationPeer{pid: 123, identity: desktopCLIIdentity, signer: desktopCLISigner})
}

func macObservationLinkFixtureFrame(t *testing.T, pixels []byte) func(macOwnerSelection) macCaptureSource {
	t.Helper()
	sample := makeMacFixtureSample(2, 1, macFixtureBGRA, 8, pixels)
	if sample == nil {
		t.Fatal("synthetic CoreMedia sample construction failed")
	}
	t.Cleanup(func() { releaseMacFixtureSample(sample) })
	return func(macOwnerSelection) macCaptureSource {
		return macObservationTestSource(func(ctx context.Context, window macFrameWindow, _ func() error,
			receive func(macFrameWindow, bool, unsafe.Pointer), _ func(error)) (func() error, error) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				tick := time.NewTicker(time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
						receive(window, true, sample)
					}
				}
			}()
			return func() error {
				<-done
				return nil
			}, nil
		})
	}
}

func TestMacBotObservationLinkExactGrantAndSingleClaim(t *testing.T) {
	open := macObservationSocket(t)
	hostPeer, appPeer := macObservationFixturePeers()
	req := macBotObservationRequest{Bot: "bot-a", Session: "part-7", Turn: 18, Step: 4, Call: "call-3", Width: 2, Height: 1}
	ticket, err := newMacObservationTicket(req, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	sourceWindow := macOwnerFixtureWindow(201, 440)
	pixels := []byte{1, 2, 3, 255, 4, 5, 6, 255}
	source := macObservationLinkFixtureFrame(t, pixels)
	var observer macBotObserver
	capture := func(ctx context.Context, wanted macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
		if grant := authorize(); wanted != req || grant.request != req || !grant.expires.Equal(ticket.grant.Expires) {
			t.Error("the native observer received a different request or grant")
			return macWindowFrame{}, errMacBotObserveAuthority
		}
		started.Add(1)
		return observer.observe(ctx, wanted, authorize, approveOwnerWindow(sourceWindow), source)
	}
	exchange := func(nonce string, expectedApp, expectedHost int) ([]byte, error, error) {
		host, app := open()
		done := make(chan error, 1)
		go func() { done <- serveMacObservation(t.Context(), app, nonce, expectedHost, appPeer, capture) }()
		got, err := ticket.request(t.Context(), host, expectedApp, hostPeer)
		return got, err, <-done
	}
	for _, test := range []struct {
		nonce             string
		appPID, hostPID   int
		wantHost, wantApp error
	}{
		{string(bytes.Repeat([]byte("f"), macObservationNonceBytes)), 321, 123, errMacObservationPeer, errMacObservationLink},
		{ticket.nonce, 322, 123, errMacObservationPeer, errMacObservationLink},
		{ticket.nonce, 321, 124, errMacObservationLink, errMacObservationPeer},
	} {
		if got, hostErr, appErr := exchange(test.nonce, test.appPID, test.hostPID); got != nil ||
			!errors.Is(hostErr, test.wantHost) || !errors.Is(appErr, test.wantApp) {
			t.Fatalf("invalid peer presented a grant: host %v, application %v", hostErr, appErr)
		}
	}
	if got, hostErr, appErr := exchange(ticket.nonce, 321, 123); !bytes.Equal(got, pixels) || hostErr != nil || appErr != nil {
		t.Fatalf("valid one-shot window was lost: host %v, application %v", hostErr, appErr)
	}
	if got, hostErr, appErr := exchange(ticket.nonce, 321, 123); got != nil ||
		!errors.Is(hostErr, errMacObservationClaim) || !errors.Is(appErr, errMacObservationLink) {
		t.Fatalf("repeating the same nonce started a second observation: host %v, application %v", hostErr, appErr)
	}
	if started.Load() != 1 {
		t.Fatalf("native observer began %d calls, want exactly one", started.Load())
	}
	if host, app := open(); verifyMacObservationPeer(host, macObservationPeer{pid: os.Getpid(), identity: desktopBundleIdentity, signer: desktopBundleSigner}) == nil ||
		verifyMacObservationPeer(app, macObservationPeer{pid: os.Getpid(), identity: desktopCLIIdentity, signer: desktopCLISigner}) == nil {
		t.Fatal("the real verifier trusted an unsigned development test process")
	}
}

func TestMacBotObservationLinkDiscardsFrameOnDisconnect(t *testing.T) {
	host, app := macObservationSocket(t)()
	hostPeer, appPeer := macObservationFixturePeers()
	req := macBotObservationRequest{Bot: "bot-a", Session: "part-7", Turn: 18, Step: 4, Call: "call-3", Width: 2, Height: 1}
	ticket, err := newMacObservationTicket(req, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var observer macBotObserver
	frameReady := make(chan struct{})
	pixels := []byte{1, 2, 3, 255, 4, 5, 6, 255}
	source := macObservationLinkFixtureFrame(t, pixels)
	capture := func(ctx context.Context, req macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
		frame, err := observer.observe(ctx, req, authorize, approveOwnerWindow(macOwnerFixtureWindow(201, 440)), source)
		if err != nil || !bytes.Equal(frame.bgra, pixels) {
			t.Error("the fixture did not produce a frame")
			return macWindowFrame{}, err
		}
		close(frameReady)
		<-ctx.Done()
		if authorize() != (macBotObservationGrant{}) {
			t.Error("a disconnected host still authorized capture")
		}
		return frame, nil
	}
	served := make(chan error, 1)
	go func() { served <- serveMacObservation(t.Context(), app, ticket.nonce, 123, appPeer, capture) }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	replied := make(chan error, 1)
	go func() {
		frame, err := ticket.request(ctx, host, 321, hostPeer)
		if frame != nil {
			t.Error("the host received a frame after disconnect")
		}
		replied <- err
	}()
	waitMacCapture(t, frameReady)
	cancel()
	if err := <-replied; err == nil {
		t.Fatal("the cancelled host completed observation")
	}
	if err := <-served; !errors.Is(err, errMacObservationLink) {
		t.Fatalf("the app tried to return an already captured frame: %v", err)
	}
}

func TestMacBotObservationLinkCancellationRevokesPicker(t *testing.T) {
	for _, mode := range []string{"host revoke", "unexpected data", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			host, app := macObservationSocket(t)()
			hostPeer, appPeer := macObservationFixturePeers()
			req := macBotObservationRequest{Bot: "bot-a", Session: "part-7", Turn: 18, Step: 4, Call: "call-3", Width: 2, Height: 1}
			expires := time.Now().Add(5 * time.Second)
			if mode == "expiry" {
				expires = time.Now().Add(350 * time.Millisecond)
			}
			ticket, err := newMacObservationTicket(req, expires)
			if err != nil {
				t.Fatal(err)
			}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			var observer macBotObserver
			pickerStarted, pickerClosed := make(chan struct{}), make(chan struct{})
			capture := func(ctx context.Context, req macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
				return observer.observe(ctx, req, authorize, func(context.Context, func(macOwnerPickResult)) (func(), error) {
					close(pickerStarted)
					return func() { close(pickerClosed) }, nil
				}, func(macOwnerSelection) macCaptureSource {
					t.Error("a cancelled local approval created a capture source")
					return nil
				})
			}
			served := make(chan error, 1)
			go func() { served <- serveMacObservation(t.Context(), app, ticket.nonce, 123, appPeer, capture) }()
			if mode == "unexpected data" {
				var nonce [macObservationNonceBytes]byte
				if _, err := io.ReadFull(host, nonce[:]); err != nil || string(nonce[:]) != ticket.nonce {
					t.Fatal("did not receive the exact test nonce")
				}
				if err := writeMacObservationGrant(host, ticket.grant); err != nil {
					t.Fatal(err)
				}
				waitMacCapture(t, pickerStarted)
				if _, err := host.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
				var b [1]byte
				if n, err := host.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
					t.Fatalf("invalid request returned a frame byte: %d, %v", n, err)
				}
			} else {
				replied := make(chan error, 1)
				go func() {
					bgra, err := ticket.request(parent, host, 321, hostPeer)
					if bgra != nil {
						t.Error("revoked connection returned pixels")
					}
					replied <- err
				}()
				waitMacCapture(t, pickerStarted)
				if mode == "host revoke" {
					cancel()
				}
				if err := <-replied; err == nil {
					t.Fatal("revoked connection completed")
				}
			}
			waitMacCapture(t, pickerClosed)
			if err := <-served; err == nil {
				t.Fatal("application returned success after picker revocation")
			}
		})
	}
}

//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestMacBotObservationRequiresMatchingHostGrant(t *testing.T) {
	req := macBotObservationRequest{Bot: "bot-a", Session: "private-part", Turn: 1, Step: 1, Call: "tool-call-a", Width: 2, Height: 1}
	identity := macOwnerFixtureWindow(201, 440)
	var observer macBotObserver
	for name, alter := range map[string]func(*macBotObservationGrant){
		"another Bot":     func(g *macBotObservationGrant) { g.request.Bot = "bot-b" },
		"another session": func(g *macBotObservationGrant) { g.request.Session = "another-part" },
		"another turn":    func(g *macBotObservationGrant) { g.request.Turn++ },
		"another step":    func(g *macBotObservationGrant) { g.request.Step++ },
		"another call":    func(g *macBotObservationGrant) { g.request.Call = "tool-call-b" },
		"expired":         func(g *macBotObservationGrant) { g.expires = time.Now().Add(-time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			grant := macBotObservationGrant{req, time.Now().Add(time.Minute)}
			alter(&grant)
			approve := func(context.Context, func(macOwnerPickResult)) (func(), error) {
				t.Fatal("a mismatched host grant opened the local picker")
				return nil, nil
			}
			source := func(macOwnerSelection) macCaptureSource {
				t.Fatal("a mismatched host grant created a native source")
				return nil
			}
			if frame, err := observer.observe(t.Context(), req, func() macBotObservationGrant { return grant }, approve, source); frame.bgra != nil ||
				!errors.Is(err, errMacBotObserveAuthority) {
				t.Fatalf("mismatched grant returned frame or wrong error: %v", err)
			}
		})
	}
	grant := macBotObservationGrant{req, time.Now().Add(time.Minute)}
	// A local denial may not start a provider even when the host granted the call.
	deny := func(_ context.Context, submit func(macOwnerPickResult)) (func(), error) {
		submit(macOwnerPickResult{listed: identity, err: errMacOwnerStopped})
		return func() {}, nil
	}
	neverStart := func(macOwnerSelection) macCaptureSource {
		t.Fatal("denying local approval created a capture source")
		return nil
	}
	if _, err := observer.observe(t.Context(), req, func() macBotObservationGrant { return grant }, deny, neverStart); !errors.Is(err, errMacOwnerStopped) {
		t.Fatalf("local denial = %v", err)
	}
	var picker macOwnerPicker
	selection, err := picker.pick(t.Context(), macOwnerPickRequest{req.Session, macBotObserveScope, req.Width, req.Height}, approveOwnerWindow(identity))
	if err != nil {
		t.Fatal(err)
	}
	if capture, err := picker.beginCapture(t.Context(), selection, func() macCaptureGrant {
		return macCaptureGrant{selection.capture, grant.expires}
	}); capture != nil || !errors.Is(err, errMacCaptureAuthority) {
		t.Fatalf("Bot approval passed remote controller admission: %v", err)
	}
	var local macGraphicalOwner
	if frame, err := local.observeBotFromCocoa(t.Context(), req, func() macBotObservationGrant { return grant }, nil); frame.bgra != nil ||
		!errors.Is(err, errMacOwnerNoGUI) {
		t.Fatalf("the native adapter accepted a request without a retained owner window: %v", err)
	}
}

type macObservationTestSource func(context.Context, macFrameWindow, func() error, func(macFrameWindow, bool, unsafe.Pointer), func(error)) (func() error, error)

func (source macObservationTestSource) begin(ctx context.Context, window macFrameWindow, allowed func() error,
	receive func(macFrameWindow, bool, unsafe.Pointer), failed func(error)) (func() error, error) {
	return source(ctx, window, allowed, receive, failed)
}

func TestMacBotObservationReturnsOnlySelectedFrameAndDrains(t *testing.T) {
	req := macBotObservationRequest{Bot: "bot-a", Session: "private-part", Turn: 1, Step: 1, Call: "tool-call", Width: 2, Height: 1}
	grant := macBotObservationGrant{req, time.Now().Add(time.Minute)}
	identity := macOwnerFixtureWindow(201, 440)
	pixels := []byte{1, 2, 3, 255, 4, 5, 6, 255}
	testSample := makeMacFixtureSample(2, 1, macFixtureBGRA, 8, pixels)
	if testSample == nil {
		t.Fatal("could not make the synthetic CoreMedia sample")
	}
	defer releaseMacFixtureSample(testSample)
	var observer macBotObserver
	for _, result := range []struct {
		revokeGrant bool
		drainErr    error
		wantErr     error
	}{
		{},
		{revokeGrant: true, wantErr: errMacBotObserveAuthority},
		{drainErr: errMacSCKStop, wantErr: errMacSCKStop},
	} {
		drained := make(chan struct{})
		var revoked atomic.Bool
		authorize := func() macBotObservationGrant {
			if revoked.Load() {
				return macBotObservationGrant{}
			}
			return grant
		}
		source := func(selection macOwnerSelection) macCaptureSource {
			if selection.identity != identity || selection.capture.session != req.Session ||
				selection.scope != macBotObserveScope {
				t.Fatalf("native source received a different approval: %+v", selection)
			}
			if native := newMacScreenCaptureKitSource(selection); native.launch == nil || !native.botObservation {
				t.Fatal("the production adapter does not request Bot-scoped native capture")
			}
			return macObservationTestSource(func(ctx context.Context, window macFrameWindow, _ func() error,
				receive func(macFrameWindow, bool, unsafe.Pointer), _ func(error)) (func() error, error) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					tick := time.NewTicker(time.Millisecond)
					defer tick.Stop()
					wrong := window
					wrong.generation++
					for {
						select {
						case <-ctx.Done():
							return
						case <-tick.C:
							receive(wrong, true, testSample)
							receive(window, false, testSample)
							receive(window, true, testSample)
						}
					}
				}()
				return func() error {
					<-done
					revoked.Store(result.revokeGrant)
					close(drained)
					return result.drainErr
				}, nil
			})
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		frame, err := observer.observe(ctx, req, authorize, approveOwnerWindow(identity), source)
		cancel()
		if result.wantErr == nil && (err != nil || frame.window.id != identity.id || !bytes.Equal(frame.bgra, pixels)) {
			t.Fatalf("selected frame was not delivered: %v", err)
		}
		if result.wantErr != nil && (frame.bgra != nil || !errors.Is(err, result.wantErr)) {
			t.Fatalf("failed observation returned pixels or the wrong error: %v", err)
		}
		select {
		case <-drained:
		default:
			t.Fatal("observer returned before the native source drained")
		}
	}
	neverLaunch := func(macOwnerSelection) macCaptureSource {
		t.Fatal("another source launched while the OS had not confirmed the previous capture stopped")
		return nil
	}
	if _, err := observer.observe(t.Context(), req, func() macBotObservationGrant { return grant }, approveOwnerWindow(identity),
		neverLaunch); !errors.Is(err, errMacSCKStop) {
		t.Fatalf("unconfirmed native stop did not close further observation admission: %v", err)
	}
}

func TestMacBotObservationRevokesAndPreventsOverlappingRetry(t *testing.T) {
	req := macBotObservationRequest{Bot: "bot-a", Session: "private-part", Turn: 1, Step: 1, Call: "tool-call", Width: 2, Height: 1}
	grant := macBotObservationGrant{req, time.Now().Add(time.Minute)}
	authorize := func() macBotObservationGrant { return grant }
	approve := approveOwnerWindow(macOwnerFixtureWindow(201, 440))
	var observer macBotObserver
	started, stopping, drain := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(drain) })
	defer release()
	fx := func(macOwnerSelection) macCaptureSource {
		return macObservationTestSource(func(ctx context.Context, _ macFrameWindow, _ func() error,
			_ func(macFrameWindow, bool, unsafe.Pointer), _ func(error)) (func() error, error) {
			close(started)
			return func() error {
				close(stopping)
				<-drain
				return nil
			}, nil
		})
	}
	observed := make(chan error, 1)
	go func() {
		frame, err := observer.observe(t.Context(), req, authorize, approve, fx)
		if frame.bgra != nil {
			t.Error("revoked source returned pixels")
		}
		observed <- err
	}()
	waitMacCapture(t, started)
	stop := make(chan error, 1)
	go func() { stop <- observer.cancelActive().wait(t.Context()) }()
	waitMacCapture(t, stopping)
	if _, err := observer.observe(t.Context(), req, authorize, approve, fx); !errors.Is(err, errMacOwnerBusy) {
		t.Fatalf("overlapping capture was not rejected: %v", err)
	}
	select {
	case <-stop:
		t.Fatal("revoke returned before the old capture drained")
	default:
	}
	release()
	if err := <-observed; !errors.Is(err, errMacOwnerStopped) {
		t.Fatalf("observer did not report revocation: %v", err)
	}
	if err := <-stop; err != nil {
		t.Fatal(err)
	}
	failedStart := errors.New("synthetic startup failure")
	retry := func(macOwnerSelection) macCaptureSource {
		return macObservationTestSource(func(context.Context, macFrameWindow, func() error,
			func(macFrameWindow, bool, unsafe.Pointer), func(error)) (func() error, error) {
			return nil, failedStart
		})
	}
	if _, err := observer.observe(t.Context(), req, authorize, approve, retry); !errors.Is(err, failedStart) {
		t.Fatalf("revoked operation prevented a fresh attempt: %v", err)
	}
}

//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestMacScreenCaptureKitConstructorLinksNativeDriver(t *testing.T) {
	selected := macCaptureFixtureSelection()
	identity := macOwnerFixtureWindow(selected.window.id, 147)
	source := newMacScreenCaptureKitSource(macOwnerSelection{capture: selected, identity: identity})
	if source.window != selected.window || source.identity != identity ||
		reflect.ValueOf(source.launch).Pointer() != reflect.ValueOf(launchMacSCK).Pointer() {
		t.Fatal("selected-window source is not linked to its native driver")
	}
}

func macOwnerFixtureWindow(id uint32, pid int32) macSCKWindowIdentity {
	return macSCKWindowIdentity{id: id, pid: pid, bounds: macSCKWindowBounds{x: -14, y: 48, width: 110, height: 90}}
}

type sckLaunchFixture struct {
	launches  atomic.Int32
	closed    atomic.Int32
	started   chan macSCKCallbacks
	draining  chan struct{}
	allowStop chan struct{}
	stopError error
}

func newSCKLaunchFixture() *sckLaunchFixture {
	return &sckLaunchFixture{
		started: make(chan macSCKCallbacks, 1), draining: make(chan struct{}), allowStop: make(chan struct{}),
	}
}

func (f *sckLaunchFixture) source(t *testing.T, selected macFrameWindow, pid int32) *macScreenCaptureKitSource {
	t.Helper()
	identity := macOwnerFixtureWindow(selected.id, pid)
	return &macScreenCaptureKitSource{
		window: selected, identity: identity,
		launch: func(window macFrameWindow, choice macSCKWindowIdentity, cb macSCKCallbacks) (func() error, error) {
			if window != selected || choice != identity {
				t.Error("native driver received a different window, generation, geometry, or owning process")
			}
			f.launches.Add(1)
			f.started <- cb
			return func() error {
				if f.closed.Add(1) == 1 {
					close(f.draining)
				}
				<-f.allowStop
				return f.stopError
			}, nil
		},
	}
}

func (f *sckLaunchFixture) callbacks(t *testing.T) macSCKCallbacks {
	t.Helper()
	select {
	case cb := <-f.started:
		return cb
	case <-time.After(2 * time.Second):
		t.Fatal("fixture driver was never started")
		return macSCKCallbacks{}
	}
}

func TestMacScreenCaptureKitSourceRejectsWrongTargetAndDuplicate(t *testing.T) {
	const pid = 441
	selection := macCaptureFixtureSelection()
	grant := macCaptureGrant{selection, time.Now().Add(time.Minute)}
	current := func() macCaptureGrant { return grant }
	f := newSCKLaunchFixture()
	close(f.allowStop)
	stale := selection.window
	stale.generation--
	for _, target := range []*macScreenCaptureKitSource{
		f.source(t, stale, pid), f.source(t, selection.window, 0),
	} {
		capture, err := beginMacWindowCapture(t.Context(), selection, current, target)
		if err != nil {
			t.Fatal(err)
		}
		waitMacCapture(t, capture.done)
		if !errors.Is(context.Cause(capture.ctx), errMacSCKWindow) || f.launches.Load() != 0 {
			t.Fatal("source accepted an unbound window or process")
		}
	}
	target := f.source(t, selection.window, pid)
	capture, err := beginMacWindowCapture(t.Context(), selection, current, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capture.stop(context.Background()) })
	cb := f.callbacks(t)
	cb.ready()
	waitMacCaptureStarted(t, capture)

	duplicate, err := beginMacWindowCapture(t.Context(), selection, current, target)
	if err != nil {
		t.Fatal(err)
	}
	waitMacCapture(t, duplicate.done)
	if !errors.Is(context.Cause(duplicate.ctx), errMacSCKStart) || f.launches.Load() != 1 || f.closed.Load() != 0 {
		t.Fatal("a reused source could open or stop another session's driver")
	}
}

func TestMacScreenCaptureKitDriverHandlesNativeStop(t *testing.T) {
	selected := macCaptureFixtureSelection()
	grant := macCaptureGrant{selected, time.Now().Add(time.Minute)}
	f := newSCKLaunchFixture()
	released := false
	defer func() {
		if !released {
			close(f.allowStop)
		}
	}()
	capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return grant }, f.source(t, selected.window, 371))
	if err != nil {
		t.Fatal(err)
	}
	cb := f.callbacks(t)
	if err := cb.permitted(); err != nil {
		t.Fatal(err)
	}

	pixels := []byte{1, 5, 17, 255, 3, 133, 128, 255}
	sample := makeMacFixtureSample(2, 1, macFixtureBGRA, 8, pixels)
	if sample == nil {
		t.Fatal("could not make a synthetic CoreMedia sample")
	}
	defer releaseMacFixtureSample(sample)
	if !setMacSCKFixtureStatus(sample, 0) {
		t.Fatal("could not mark the synthetic sample complete")
	}
	cb.output(sample)
	cb.ready()
	cb.ready()
	waitMacCaptureStarted(t, capture)
	if before, err := capture.take(); len(before.bgra) != 0 || err != nil {
		t.Fatalf("source output leaked before ready: %v", err)
	}
	cb.output(sample)
	got, err := capture.take()
	if err != nil || got.window != selected.window || !bytes.Equal(got.bgra, pixels) {
		t.Fatalf("approved native sample did not reach the correct window generation: %v", err)
	}

	// The injected driver's failure is the same callback the real
	// SCStreamDelegate bridge uses. It must clear any queued complete frame.
	cb.output(sample)
	cb.failed(errMacCaptureSuspended)
	waitMacCapture(t, f.draining)
	if frame, err := capture.take(); len(frame.bgra) != 0 || !errors.Is(err, errMacCaptureSuspended) {
		t.Fatalf("the native stop left a publishable frame: %v", err)
	}
	select {
	case <-capture.done:
		t.Fatal("source reported a stop before the driver's callbacks drained")
	default:
	}
	cb.output(sample)
	close(f.allowStop)
	released = true
	waitMacCapture(t, capture.done)
	if err := capture.stop(t.Context()); err != nil || f.closed.Load() != 1 {
		t.Fatalf("native stop did not complete once: %v", err)
	}
}

func TestMacScreenCaptureKitDriverReportsUnconfirmedCleanupDuringStart(t *testing.T) {
	selected := macCaptureFixtureSelection()
	var authority atomic.Pointer[macCaptureGrant]
	authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Minute)})
	f := newSCKLaunchFixture()
	f.stopError = errMacSCKStop
	stopped := false
	defer func() {
		if !stopped {
			close(f.allowStop)
		}
	}()
	capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return *authority.Load() }, f.source(t, selected.window, 318))
	if err != nil {
		t.Fatal(err)
	}
	cb := f.callbacks(t)
	next := selected
	next.window.generation++
	authority.Store(&macCaptureGrant{next, time.Now().Add(time.Minute)})
	if !errors.Is(cb.permitted(), errMacCaptureAuthority) {
		t.Fatal("native driver kept its permit for a stale selection")
	}
	waitMacCapture(t, f.draining)
	cb.ready() // asynchronous startup completion arrived after owner revocation
	if frame, err := capture.take(); len(frame.bgra) != 0 || !errors.Is(err, errMacCaptureAuthority) {
		t.Fatalf("late startup revived a revoked source: %v", err)
	}
	close(f.allowStop)
	stopped = true
	waitMacCapture(t, capture.done)
	if err := capture.stop(t.Context()); !errors.Is(err, errMacSCKStop) || f.closed.Load() != 1 {
		t.Fatalf("stop failed to surface unconfirmed driver cleanup: %v", err)
	}
}

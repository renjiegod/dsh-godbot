//go:build darwin && cgo && godbot_mac_frame_fixture

package computer

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

type macCaptureFixture struct {
	began    chan struct{}
	allow    chan struct{}
	drain    chan struct{}
	ended    atomic.Int32
	received func(macFrameWindow, bool, unsafe.Pointer)
	failed   func(error)
}

func newMacCaptureFixture() *macCaptureFixture {
	return &macCaptureFixture{began: make(chan struct{}), allow: make(chan struct{})}
}

func (f *macCaptureFixture) begin(ctx context.Context, _ macFrameWindow, permitted func() error, receive func(macFrameWindow, bool, unsafe.Pointer), failed func(error)) (func() error, error) {
	if err := permitted(); err != nil {
		return nil, err
	}
	f.received, f.failed = receive, failed
	close(f.began)
	select {
	case <-f.allow:
		return f.end, permitted()
	case <-ctx.Done():
		return f.end, ctx.Err()
	}
}

func (f *macCaptureFixture) end() error {
	if f.drain != nil {
		<-f.drain
	}
	f.ended.Add(1)
	return nil
}

func macCaptureFixtureSelection() macCaptureSelection {
	return macCaptureSelection{session: "offline-fixture-session", window: macFrameWindow{id: 309, generation: 7, width: 2, height: 1}}
}

func waitMacCapture(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("capture state did not advance")
	}
}

func waitMacCaptureStarted(t *testing.T, capture *macWindowCapture) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		capture.mu.Lock()
		started := capture.started
		capture.mu.Unlock()
		if started {
			return
		}
		select {
		case <-capture.done:
			t.Fatalf("capture closed before it was ready: %v", context.Cause(capture.ctx))
		case <-deadline:
			t.Fatal("capture did not start")
		case <-tick.C:
		}
	}
}

func TestMacCaptureRequiresCurrentApprovalBeforeStarting(t *testing.T) {
	selected := macCaptureFixtureSelection()
	now := time.Now()
	crossSession, crossWindow, stale := selected, selected, selected
	crossSession.session += "-other"
	crossWindow.window.id++
	stale.window.generation--
	for _, item := range []struct {
		name  string
		grant macCaptureGrant
		want  error
	}{
		{"missing", macCaptureGrant{}, errMacCaptureAuthority},
		{"different session", macCaptureGrant{crossSession, now.Add(time.Minute)}, errMacCaptureAuthority},
		{"different window", macCaptureGrant{crossWindow, now.Add(time.Minute)}, errMacCaptureAuthority},
		{"older selection", macCaptureGrant{stale, now.Add(time.Minute)}, errMacCaptureAuthority},
		{"expired", macCaptureGrant{selected, now.Add(-time.Second)}, errMacCaptureExpired},
	} {
		t.Run(item.name, func(t *testing.T) {
			f := newMacCaptureFixture()
			capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return item.grant }, f)
			if capture != nil || !errors.Is(err, item.want) {
				t.Fatalf("invalid grant got a source: %v", err)
			}
			select {
			case <-f.began:
				t.Fatal("unauthorized source was contacted")
			default:
			}
		})
	}
}

func TestMacCaptureDrainsOnlyFreshFramesOfCurrentWindow(t *testing.T) {
	selected := macCaptureFixtureSelection()
	grant := macCaptureGrant{selected, time.Now().Add(time.Minute)}
	f := newMacCaptureFixture()
	capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return grant }, f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capture.stop(context.Background()) })
	waitMacCapture(t, f.began)

	first := []byte{0x11, 0x24, 0x54, 0xff, 0x91, 0x21, 0x43, 0xff}
	second := []byte{0x01, 0x04, 0x05, 0xff, 0x09, 0x02, 0x03, 0xff}
	emit := func(window macFrameWindow, complete bool, data []byte) {
		t.Helper()
		sample := makeMacFixtureSample(2, 1, macFixtureBGRA, 8, data)
		if sample == nil {
			t.Fatal("synthetic CoreMedia sample could not be made")
		}
		f.received(window, complete, sample)
		releaseMacFixtureSample(sample)
	}
	emit(selected.window, true, first)
	close(f.allow)
	waitMacCaptureStarted(t, capture)
	if frame, err := capture.take(); err != nil || len(frame.bgra) != 0 {
		t.Fatal("a callback during startup reached the consumer")
	}

	emit(selected.window, true, first)
	emit(selected.window, true, second)
	old := selected.window
	old.generation--
	emit(old, true, first)
	old.id++
	emit(old, true, first)
	emit(selected.window, false, first)
	if frame, err := capture.take(); err != nil || frame.window != selected.window || !bytes.Equal(frame.bgra, second) {
		t.Fatalf("capture did not deliver only the newest fresh complete sample: %v", err)
	}
	if frame, err := capture.take(); err != nil || len(frame.bgra) != 0 {
		t.Fatal("the previously consumed sample was repeated")
	}
	emit(selected.window, true, first)
	if err := capture.stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	emit(selected.window, true, second)
	if frame, err := capture.take(); !errors.Is(err, errMacCaptureStopped) || len(frame.bgra) != 0 || f.ended.Load() != 1 {
		t.Fatalf("stopped source retained or copied a sample, state %d: %v", f.ended.Load(), err)
	}
}

func TestMacCaptureRevocationDuringStartupAndDrain(t *testing.T) {
	selected := macCaptureFixtureSelection()
	var authority atomic.Pointer[macCaptureGrant]
	authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Minute)})
	f := newMacCaptureFixture()
	f.drain = make(chan struct{})
	capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return *authority.Load() }, f)
	if err != nil {
		t.Fatal(err)
	}
	drained := false
	defer func() {
		if !drained {
			close(f.drain)
		}
	}()
	waitMacCapture(t, f.began)
	newSelection := selected
	newSelection.window.generation++
	authority.Store(&macCaptureGrant{newSelection, time.Now().Add(time.Minute)})
	waitMacCapture(t, capture.ctx.Done())
	if frame, err := capture.take(); !errors.Is(err, errMacCaptureAuthority) || len(frame.bgra) != 0 {
		t.Fatalf("the previous selection continued after replacement: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := capture.stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop did not wait for the source's drain: %v", err)
	}
	if f.ended.Load() != 0 {
		t.Fatal("fixture incorrectly signaled a completed stop")
	}
	close(f.drain)
	drained = true
	waitMacCapture(t, capture.done)
	if f.ended.Load() != 1 {
		t.Fatal("the startup source did not drain exactly once")
	}
}

func TestMacCaptureRenewsOnlyCurrentSelection(t *testing.T) {
	selected := macCaptureFixtureSelection()
	var authority atomic.Pointer[macCaptureGrant]
	authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Second)})
	f := newMacCaptureFixture()
	close(f.allow)
	capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return *authority.Load() }, f)
	if err != nil {
		t.Fatal(err)
	}
	waitMacCaptureStarted(t, capture)
	authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Minute)})
	if _, err := capture.take(); err != nil {
		t.Fatalf("same selection renewal closed the session: %v", err)
	}
	selected.session = "replacement-session"
	authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Minute)})
	if _, err := capture.take(); !errors.Is(err, errMacCaptureAuthority) {
		t.Fatalf("a different session renewed the authorized selection: %v", err)
	}
	waitMacCapture(t, capture.done)
}

func TestMacCaptureIdleExpiryAndSourceFailure(t *testing.T) {
	selected := macCaptureFixtureSelection()
	for _, test := range []struct {
		name      string
		terminate func(*macCaptureFixture, *atomic.Pointer[macCaptureGrant])
		want      error
	}{
		{"expired on idle", func(_ *macCaptureFixture, a *atomic.Pointer[macCaptureGrant]) {
			a.Store(&macCaptureGrant{selected, time.Now().Add(-time.Millisecond)})
		}, errMacCaptureExpired},
		{"source loses access", func(f *macCaptureFixture, _ *atomic.Pointer[macCaptureGrant]) {
			f.failed(errMacCaptureAuthority)
		}, errMacCaptureAuthority},
	} {
		t.Run(test.name, func(t *testing.T) {
			var authority atomic.Pointer[macCaptureGrant]
			authority.Store(&macCaptureGrant{selected, time.Now().Add(time.Minute)})
			f := newMacCaptureFixture()
			close(f.allow)
			capture, err := beginMacWindowCapture(t.Context(), selected, func() macCaptureGrant { return *authority.Load() }, f)
			if err != nil {
				t.Fatal(err)
			}
			waitMacCaptureStarted(t, capture)
			test.terminate(f, &authority)
			waitMacCapture(t, capture.done)
			if frame, err := capture.take(); !errors.Is(err, test.want) || len(frame.bgra) != 0 || f.ended.Load() != 1 {
				t.Fatalf("capture stayed live after source/lease ended: %v", err)
			}
		})
	}
}

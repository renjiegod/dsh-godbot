//go:build darwin && cgo

package computer

import (
	"context"
	"errors"
	"sync"
	"time"
	"unsafe"
)

var (
	errMacCaptureAuthority = errors.New("macOS window capture has no matching approval")
	errMacCaptureExpired   = errors.New("macOS window capture approval expired")
	errMacCaptureStopped   = errors.New("macOS window capture stopped")
)

type macCaptureSelection struct {
	session string
	window  macFrameWindow
}

type macCaptureGrant struct {
	selected macCaptureSelection
	expires  time.Time
}

// macCaptureSource binds one immutable native stream to the selected window.
// begin must return on cancellation, including while the OS starts the stream.
// The source checks permitted before and after asynchronous native startup.
// The sample is borrowed only for the duration of receive. A started or partly
// started source returns a stop function even on error. It returns when the
// source has stopped and drained its callbacks. Source failures end the session.
type macCaptureSource interface {
	begin(ctx context.Context, window macFrameWindow, permitted func() error, receive func(macFrameWindow, bool, unsafe.Pointer), failed func(error)) (stop func() error, err error)
}

type macWindowCapture struct {
	ctx        context.Context
	cancel     context.CancelCauseFunc
	selected   macCaptureSelection
	authorize  func() macCaptureGrant
	done       chan struct{}
	frameReady chan struct{}
	endErr     error // Read only after done closes.

	mu      sync.Mutex
	started bool
	latest  macWindowFrame
	copying sync.Mutex
}

// beginMacWindowCapture uses a snapshot of an already approved session. The
// authority callback must be safe to run concurrently and never initiate
// approval or wait on this capture's callbacks. A renewal extends only the
// same selection. A different selection needs a fresh capture and cannot
// inherit queued frames from this one.
func beginMacWindowCapture(parent context.Context, selected macCaptureSelection, authorize func() macCaptureGrant, source macCaptureSource) (*macWindowCapture, error) {
	window := selected.window
	if !requestID.MatchString(selected.session) || window.id == 0 || window.generation == 0 || authorize == nil || source == nil {
		return nil, errMacCaptureAuthority
	}
	if window.width < 1 || window.height < 1 || window.width > macFrameMaxSide || window.height > macFrameMaxSide {
		return nil, errMacFrameData
	}
	ctx, cancel := context.WithCancelCause(parent)
	capture := &macWindowCapture{ctx: ctx, cancel: cancel, selected: selected, authorize: authorize,
		done: make(chan struct{}), frameReady: make(chan struct{}, 1)}
	if err := capture.check(); err != nil {
		cancel(err)
		return nil, err
	}
	go capture.watch()
	go capture.run(source)
	return capture, nil
}

func (capture *macWindowCapture) check() error {
	if err := context.Cause(capture.ctx); err != nil {
		return err
	}
	grant := capture.authorize()
	if grant.selected != capture.selected {
		return errMacCaptureAuthority
	}
	if !time.Now().Before(grant.expires) {
		return errMacCaptureExpired
	}
	return context.Cause(capture.ctx)
}

func (capture *macWindowCapture) watch() {
	ticks := time.NewTicker(50 * time.Millisecond)
	defer ticks.Stop()
	for {
		select {
		case <-capture.ctx.Done():
			return
		case <-ticks.C:
			if err := capture.check(); err != nil {
				capture.cancel(err)
				return
			}
		}
	}
}

func (capture *macWindowCapture) run(source macCaptureSource) {
	defer close(capture.done)
	if err := capture.check(); err != nil {
		capture.cancel(err)
		return
	}
	stop, err := source.begin(capture.ctx, capture.selected.window, capture.check, capture.receive, capture.cancel)
	if stop != nil {
		defer func() { capture.endErr = stop() }()
	}
	if err != nil {
		capture.cancel(err)
	}
	capture.mu.Lock()
	if err := capture.check(); err != nil {
		capture.cancel(err)
	} else {
		capture.started = true
	}
	capture.mu.Unlock()

	<-capture.ctx.Done()
	capture.mu.Lock()
	capture.started = false
	capture.latest = macWindowFrame{}
	capture.mu.Unlock()
}

func (capture *macWindowCapture) receive(window macFrameWindow, complete bool, sample unsafe.Pointer) {
	if !capture.copying.TryLock() {
		return
	}
	defer capture.copying.Unlock()
	if err := capture.check(); err != nil {
		capture.cancel(err)
		return
	}
	capture.mu.Lock()
	started := capture.started
	capture.mu.Unlock()
	if !started {
		return
	}
	frame, err := copyMacWindowFrame(capture.ctx, capture.selected.window, window, complete, sample)
	if err != nil {
		return
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if err := capture.check(); err != nil {
		capture.cancel(err)
	} else if capture.started {
		capture.latest = frame
		select {
		case capture.frameReady <- struct{}{}:
		default:
		}
	}
}

func (capture *macWindowCapture) waitFrame() (macWindowFrame, error) {
	for {
		frame, err := capture.take()
		if err != nil || frame.bgra != nil {
			return frame, err
		}
		select {
		case <-capture.ctx.Done():
			return macWindowFrame{}, context.Cause(capture.ctx)
		case <-capture.frameReady:
		}
	}
}

// take drains the newest frame once. A slow consumer never builds a queue or
// causes the source callback to send the last frame again.
func (capture *macWindowCapture) take() (macWindowFrame, error) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if err := capture.check(); err != nil {
		capture.cancel(err)
		return macWindowFrame{}, err
	}
	frame := capture.latest
	capture.latest = macWindowFrame{}
	return frame, nil
}

// stop immediately cancels admission and waits for the source to drain. A
// caller timeout cannot turn cancellation back into an active capture.
func (capture *macWindowCapture) stop(ctx context.Context) error {
	capture.cancel(errMacCaptureStopped)
	select {
	case <-capture.done:
		return capture.endErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

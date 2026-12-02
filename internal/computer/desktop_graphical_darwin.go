//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

type macGraphicalAction uint32

const (
	macGraphicalCancel macGraphicalAction = 1 << iota
	macGraphicalStop
	macGraphicalQuit
)

type macGraphicalLoop interface {
	run(func(macGraphicalAction)) error
	exit()
}

type macGraphicalOperations interface {
	cancelSelection()
	stopSharing(context.Context) error
}

type macObservationReviewLoop interface {
	runObservation(func(macGraphicalAction), func(unsafe.Pointer)) error
	showObservation(string)
	exit()
}

// Start the event loop without a window to let LaunchServices finish
// registration. The app shows the review window only once the signed host
// sends a live authenticated grant. Choosing a window is a second local action.
func runMacObservationReview(parent context.Context, loop macObservationReviewLoop,
	serve func(context.Context, macObservationCapture) error,
	observe func(context.Context, macBotObservationRequest, func() macBotObservationGrant, unsafe.Pointer) (macWindowFrame, error),
	release func(unsafe.Pointer)) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	accepted := make(chan unsafe.Pointer, 1)
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, func(ctx context.Context, req macBotObservationRequest, authorize func() macBotObservationGrant) (macWindowFrame, error) {
			if err := context.Cause(ctx); err != nil {
				return macWindowFrame{}, err
			}
			loop.showObservation(req.Bot)
			select {
			case <-ctx.Done():
				return macWindowFrame{}, context.Cause(ctx)
			case window := <-accepted:
				defer release(window)
				if err := context.Cause(ctx); err != nil {
					return macWindowFrame{}, err
				}
				return observe(ctx, req, authorize, window)
			}
		})
		loop.exit()
		done <- err
	}()
	err := loop.runObservation(func(macGraphicalAction) { cancel(errMacOwnerStopped) }, func(window unsafe.Pointer) {
		if window == nil {
			return
		}
		queued := false
		once.Do(func() {
			if ctx.Err() == nil {
				accepted <- window
				queued = true
			}
		})
		if !queued {
			release(window)
		}
	})
	cancel(nil)
	result := <-done
	select {
	case unused := <-accepted:
		release(unused)
	default:
	}
	return errors.Join(err, result)
}

// Cocoa gives ownership of actions to the worker without waiting for it on the
// main thread. Repeated UI clicks coalesce without dropping a stop or quit.
func runMacGraphicalLoop(parent context.Context, loop macGraphicalLoop, owner macGraphicalOperations) error {
	if err := parent.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	wake := make(chan struct{}, 1)
	done := make(chan error, 1)
	var waiting atomic.Uint32

	go func() {
		stopSharing := func() error {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			return owner.stopSharing(ctx)
		}
		var stopErr error
		for {
			select {
			case <-ctx.Done():
				stopErr = errors.Join(stopErr, stopSharing())
				loop.exit()
				done <- stopErr
				return
			case <-wake:
				actions := macGraphicalAction(waiting.Swap(0))
				if actions&macGraphicalStop != 0 {
					stopErr = stopSharing()
				} else if actions&macGraphicalCancel != 0 {
					owner.cancelSelection()
				}
			}
		}
	}()

	err := loop.run(func(action macGraphicalAction) {
		switch action {
		case macGraphicalQuit:
			cancel()
		case macGraphicalCancel, macGraphicalStop:
			waiting.Or(uint32(action))
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	})
	cancel()
	return errors.Join(err, <-done)
}

type macGraphicalOwner struct {
	picker      macOwnerPicker
	botObserver macBotObserver
	mu          sync.Mutex
	active      *macWindowCapture
}

func (owner *macGraphicalOwner) cancelSelection() {
	owner.picker.cancelPending()
	owner.botObserver.picker.cancelPending()
}

func (owner *macGraphicalOwner) stopSharing(ctx context.Context) error {
	observation := owner.botObserver.cancelActive()
	selectionClosed := owner.picker.revoke()
	owner.mu.Lock()
	active := owner.active
	owner.mu.Unlock()
	var stopErr error
	if active != nil {
		stopErr = active.stop(ctx)
		if stopErr == nil {
			owner.mu.Lock()
			if owner.active == active {
				owner.active = nil
			}
			owner.mu.Unlock()
		}
	}
	if selectionClosed != nil {
		select {
		case <-selectionClosed:
		case <-ctx.Done():
			stopErr = errors.Join(stopErr, ctx.Err())
		}
	}
	return errors.Join(stopErr, observation.wait(ctx))
}

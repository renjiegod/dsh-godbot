//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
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
	picker macOwnerPicker
	mu     sync.Mutex
	active *macWindowCapture
}

func (owner *macGraphicalOwner) cancelSelection() {
	owner.picker.mu.Lock()
	defer owner.picker.mu.Unlock()
	if owner.picker.pending != nil {
		owner.picker.pending(errMacOwnerStopped)
	}
}

func (owner *macGraphicalOwner) stopSharing(ctx context.Context) error {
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
	return stopErr
}

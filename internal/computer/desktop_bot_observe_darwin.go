//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"context"
	"errors"
	"sync"
	"time"
)

const macBotObserveScope = "bot.window.observe"

var (
	errMacBotObserveAuthority = errors.New("Window observation requires an active Bot, conversation and tool call")
	errMacBotObserveComplete  = errors.New("The approved window frame was received")
)

type macBotObservationRequest struct {
	Bot     string `json:"bot"`
	Session string `json:"session"`
	Turn    int64  `json:"turn"`
	Step    int64  `json:"step"`
	Call    string `json:"call"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

func (req macBotObservationRequest) valid() bool {
	return requestID.MatchString(req.Bot) && requestID.MatchString(req.Session) && req.Turn > 0 && req.Step > 0 &&
		requestID.MatchString(req.Call) && req.Width > 0 && req.Width <= macFrameMaxSide &&
		req.Height > 0 && req.Height <= macFrameMaxSide
}

type macBotObservationGrant struct {
	request macBotObservationRequest
	expires time.Time
}

type macBotObservation struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
	endErr error // Read after done closes.
}

// macBotObserver is separate from the remote viewer's picker and grants. A
// local application action supplies the picker, and a live host call supplies
// the independently revocable grant. Neither can authorize a capture alone.
type macBotObserver struct {
	picker     macOwnerPicker
	mu         sync.Mutex
	active     *macBotObservation
	unsafeStop error
}

// authorize must be a concurrent read of the host grant. The host cancels
// parent when the exact call is revoked or ends.
func (observer *macBotObserver) observe(parent context.Context, req macBotObservationRequest,
	authorize func() macBotObservationGrant, approve macOwnerPickDriver,
	source func(macOwnerSelection) macCaptureSource) (macWindowFrame, error) {
	if !req.valid() || authorize == nil || approve == nil || source == nil {
		return macWindowFrame{}, errMacBotObserveAuthority
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	grant := func() (macBotObservationGrant, error) {
		if cause := context.Cause(ctx); cause != nil {
			return macBotObservationGrant{}, cause
		}
		current := authorize()
		if current.request != req || !time.Now().Before(current.expires) {
			return macBotObservationGrant{}, errMacBotObserveAuthority
		}
		return current, context.Cause(ctx)
	}
	initial, err := grant()
	if err != nil {
		return macWindowFrame{}, err
	}

	observation := &macBotObservation{cancel: cancel, done: make(chan struct{})}
	observer.mu.Lock()
	if err := observer.unsafeStop; err != nil {
		observer.mu.Unlock()
		return macWindowFrame{}, err
	}
	if observer.active != nil {
		observer.mu.Unlock()
		return macWindowFrame{}, errMacOwnerBusy
	}
	observer.active = observation
	observer.mu.Unlock()
	defer func() {
		observer.picker.revoke()
		observer.mu.Lock()
		if errors.Is(observation.endErr, errMacSCKStop) {
			observer.unsafeStop = observation.endErr
		}
		observer.active = nil
		close(observation.done)
		observer.mu.Unlock()
	}()

	pickCtx, cancelPick := context.WithDeadline(ctx, initial.expires)
	defer cancelPick()
	selection, err := observer.picker.pick(pickCtx, macOwnerPickRequest{
		session: req.Session, scope: macBotObserveScope, width: req.Width, height: req.Height,
	}, approve)
	if err != nil {
		return macWindowFrame{}, err
	}
	if _, err := grant(); err != nil {
		return macWindowFrame{}, err
	}

	frameCtx, cancelFrame := context.WithTimeout(ctx, 8*time.Second)
	defer cancelFrame()
	capture, err := beginMacWindowCapture(frameCtx, selection.capture, func() macCaptureGrant {
		current, err := grant()
		if err != nil {
			return macCaptureGrant{}
		}
		return observer.picker.grant(selection, macCaptureGrant{selected: selection.capture, expires: current.expires})
	}, source(selection))
	if err != nil {
		return macWindowFrame{}, err
	}
	frame, err := capture.waitFrame()
	if err == nil {
		capture.cancel(errMacBotObserveComplete)
		if cause := context.Cause(capture.ctx); cause != errMacBotObserveComplete {
			err = cause
		}
	}
	// Keep the observation slot until all native callbacks are drained. Even
	// after cancellation a later attempt must never inherit the old stream.
	observation.endErr = capture.stop(context.WithoutCancel(ctx))
	if err := errors.Join(err, observation.endErr); err != nil {
		return macWindowFrame{}, err
	}

	if _, err := grant(); err != nil {
		return macWindowFrame{}, err
	}
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return macWindowFrame{}, err
	}
	return frame, nil
}

func (observer *macBotObserver) cancelActive() *macBotObservation {
	observer.mu.Lock()
	observation := observer.active
	if observation != nil {
		observation.cancel(errMacOwnerStopped)
	}
	observer.mu.Unlock()
	return observation
}

func (observation *macBotObservation) wait(ctx context.Context) error {
	if observation == nil {
		return nil
	}
	select {
	case <-observation.done:
		return observation.endErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

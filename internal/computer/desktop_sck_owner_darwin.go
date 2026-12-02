//go:build darwin && cgo && godbot_mac_capture_native

package computer

import (
	"context"
	"errors"
	"math"
	"sync"
)

var (
	errMacOwnerScope   = errors.New("Local window sharing accepts view-only sessions")
	errMacOwnerBusy    = errors.New("A local window selection is already open")
	errMacOwnerStopped = errors.New("The local owner canceled window selection")
	errMacOwnerChanged = errors.New("The selected window changed while it was being approved")
	errMacOwnerNoGUI   = errors.New("Window approval requires the local owner application")
)

type macSCKWindowBounds struct {
	x, y, width, height float64
}

type macSCKWindowIdentity struct {
	id     uint32
	pid    int32
	bounds macSCKWindowBounds
}

func (identity macSCKWindowIdentity) valid() bool {
	if identity.id == 0 || identity.pid < 1 || identity.bounds.width <= 0 || identity.bounds.height <= 0 {
		return false
	}
	for _, value := range []float64{identity.bounds.x, identity.bounds.y, identity.bounds.width, identity.bounds.height} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

type macOwnerPickRequest struct {
	session, scope string
	width, height  int
}

type macOwnerPickResult struct {
	listed, confirmed macSCKWindowIdentity
	err               error
}

// The driver only reports success after an explicit local confirmation. It
// reads the window identity again at confirmation, while the chosen row still
// contains the identity the owner saw. Completion can race cancellation.
type macOwnerPickDriver func(context.Context, func(macOwnerPickResult)) (closePicker func(), err error)

type macOwnerSelection struct {
	capture  macCaptureSelection
	identity macSCKWindowIdentity
	scope    string
}

// macOwnerPicker owns the single view-only approval for a local application.
// Local menu/sheet actions invoke pick off the main OS thread. A headless
// network request must never create a dialog or invoke a driver.
type macOwnerPicker struct {
	mu       sync.Mutex
	next     uint64
	pending  context.CancelCauseFunc
	drained  chan struct{}
	approved macOwnerSelection
}

func (picker *macOwnerPicker) pick(parent context.Context, req macOwnerPickRequest, driver macOwnerPickDriver) (macOwnerSelection, error) {
	if (req.scope != "desktop.view" && req.scope != macBotObserveScope) || !requestID.MatchString(req.session) {
		return macOwnerSelection{}, errMacOwnerScope
	}
	if req.width < 1 || req.height < 1 || req.width > macFrameMaxSide || req.height > macFrameMaxSide {
		return macOwnerSelection{}, errMacFrameData
	}
	if driver == nil {
		return macOwnerSelection{}, errMacOwnerNoGUI
	}
	if err := parent.Err(); err != nil {
		return macOwnerSelection{}, err
	}

	picker.mu.Lock()
	if picker.pending != nil || picker.next == math.MaxUint64 {
		picker.mu.Unlock()
		return macOwnerSelection{}, errMacOwnerBusy
	}
	ctx, cancel := context.WithCancelCause(parent)
	picker.next++
	generation := picker.next
	picker.pending = cancel
	picker.drained = make(chan struct{})
	picker.approved = macOwnerSelection{}
	picker.mu.Unlock()
	defer func() {
		picker.mu.Lock()
		picker.pending = nil
		close(picker.drained)
		picker.drained = nil
		picker.mu.Unlock()
		cancel(nil)
	}()

	results := make(chan macOwnerPickResult, 1)
	var delivered sync.Once
	closePicker, err := driver(ctx, func(value macOwnerPickResult) {
		delivered.Do(func() { results <- value })
	})
	if err != nil {
		if closePicker != nil {
			closePicker()
		}
		return macOwnerSelection{}, err
	}
	if closePicker == nil {
		return macOwnerSelection{}, errMacOwnerNoGUI
	}
	var result macOwnerPickResult
	select {
	case <-ctx.Done():
		result.err = context.Cause(ctx)
	case result = <-results:
	}
	closePicker()

	picker.mu.Lock()
	defer picker.mu.Unlock()
	if cause := context.Cause(ctx); cause != nil {
		return macOwnerSelection{}, cause
	}
	if result.err != nil {
		return macOwnerSelection{}, result.err
	}
	if !result.confirmed.valid() || result.listed != result.confirmed {
		return macOwnerSelection{}, errMacOwnerChanged
	}

	selection := macOwnerSelection{
		capture: macCaptureSelection{session: req.session, window: macFrameWindow{
			id: result.confirmed.id, generation: generation, width: req.width, height: req.height,
		}},
		identity: result.confirmed,
		scope:    req.scope,
	}
	picker.approved = selection
	return selection, nil
}

func (picker *macOwnerPicker) revoke() <-chan struct{} {
	picker.mu.Lock()
	defer picker.mu.Unlock()
	picker.approved = macOwnerSelection{}
	if picker.pending != nil {
		picker.pending(errMacOwnerStopped)
	}
	return picker.drained
}

func (picker *macOwnerPicker) cancelPending() {
	picker.mu.Lock()
	defer picker.mu.Unlock()
	if picker.pending != nil {
		picker.pending(errMacOwnerStopped)
	}
}

func (picker *macOwnerPicker) grant(selection macOwnerSelection, sessionGrant macCaptureGrant) macCaptureGrant {
	picker.mu.Lock()
	defer picker.mu.Unlock()
	if selection.identity.valid() && picker.approved == selection && sessionGrant.selected == selection.capture {
		return sessionGrant
	}
	return macCaptureGrant{}
}

// beginCapture intersects the local choice with the independent live session
// grant. Revoking either source of authority stops the view-only capture.
func (picker *macOwnerPicker) beginCapture(parent context.Context, selection macOwnerSelection, sessionGrant func() macCaptureGrant) (*macWindowCapture, error) {
	if selection.scope != "desktop.view" || sessionGrant == nil {
		return nil, errMacCaptureAuthority
	}
	return beginMacWindowCapture(parent, selection.capture, func() macCaptureGrant {
		return picker.grant(selection, sessionGrant())
	}, newMacScreenCaptureKitSource(selection))
}

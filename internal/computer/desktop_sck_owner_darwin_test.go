//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"
)

func viewRequest() macOwnerPickRequest {
	return macOwnerPickRequest{session: "paired-view-session", scope: "desktop.view", width: 2, height: 1}
}

func approveOwnerWindow(identity macSCKWindowIdentity) macOwnerPickDriver {
	return func(_ context.Context, submit func(macOwnerPickResult)) (func(), error) {
		submit(macOwnerPickResult{listed: identity, confirmed: identity})
		return func() {}, nil
	}
}

func TestMacOwnerSelectionRejectsEscalationAndBindsAuthority(t *testing.T) {
	var picker macOwnerPicker
	request := viewRequest()
	identity := macOwnerFixtureWindow(100, 108)
	approval, err := picker.pick(t.Context(), request, approveOwnerWindow(identity))
	if err != nil || approval.identity != identity || approval.capture.window.id != identity.id || approval.capture.window.generation != 1 ||
		approval.capture.session != request.session {
		t.Fatalf("owner approval was not bound to the exact window/session/generation: %+v %v", approval, err)
	}
	var presentations atomic.Int32
	neverOpen := func(context.Context, func(macOwnerPickResult)) (func(), error) {
		presentations.Add(1)
		return nil, errors.New("unexpected presentation")
	}
	for _, scope := range []string{"desktop.control", "terminal", "", "desktop.view desktop.control"} {
		escalating := request
		escalating.scope = scope
		if _, err := picker.pick(t.Context(), escalating, neverOpen); !errors.Is(err, errMacOwnerScope) {
			t.Fatalf("%q was accepted by the view-only picker: %v", scope, err)
		}
	}
	if presentations.Load() != 0 {
		t.Fatal("an escalated request reached the local owner UI")
	}
	grant := macCaptureGrant{approval.capture, time.Now().Add(time.Minute)}
	if current := picker.grant(approval, grant); current != grant {
		t.Fatal("rejected input requests invalidated an existing view grant")
	}
	for _, altered := range []macCaptureSelection{
		{session: "other-controller-session", window: approval.capture.window},
		{session: request.session, window: macFrameWindow{id: identity.id, generation: 2, width: 2, height: 1}},
	} {
		if got := picker.grant(approval, macCaptureGrant{altered, grant.expires}); got != (macCaptureGrant{}) {
			t.Fatal("approved local choice authorized a different session or selection generation")
		}
	}
	forged := approval
	forged.identity.pid++
	if got := picker.grant(forged, grant); got != (macCaptureGrant{}) {
		t.Fatal("a forged owning process matched a real local approval")
	}
	if capture, err := picker.beginCapture(t.Context(), forged, func() macCaptureGrant { return grant }); capture != nil || !errors.Is(err, errMacCaptureAuthority) {
		t.Fatalf("forged local choice reached the native driver's live entry: %v", err)
	}
}

func TestMacOwnerSelectionRejectsMovedMissingAndReboundWindows(t *testing.T) {
	base := macOwnerFixtureWindow(107, 210)
	moved, resized, reused, replaced, invalid := base, base, base, base, base
	moved.bounds.x++
	resized.bounds.width++
	reused.pid++
	replaced.id++
	invalid.bounds.x = math.NaN()
	for _, item := range []struct {
		name      string
		confirmed macSCKWindowIdentity
	}{
		{"moved", moved}, {"resized", resized}, {"reused by another process", reused},
		{"different window", replaced}, {"missing", macSCKWindowIdentity{}}, {"nonfinite geometry", invalid},
	} {
		t.Run(item.name, func(t *testing.T) {
			var picker macOwnerPicker
			var closed atomic.Int32
			driver := func(_ context.Context, submit func(macOwnerPickResult)) (func(), error) {
				submit(macOwnerPickResult{listed: base, confirmed: item.confirmed})
				return func() { closed.Add(1) }, nil
			}
			if got, err := picker.pick(t.Context(), viewRequest(), driver); got != (macOwnerSelection{}) ||
				!errors.Is(err, errMacOwnerChanged) || closed.Load() != 1 {
				t.Fatalf("an invalid window survived confirmation: %+v %v (cleanup %d)", got, err, closed.Load())
			}
		})
	}
}

func TestMacOwnerSelectionCancellationDropsLateResult(t *testing.T) {
	var picker macOwnerPicker
	request := viewRequest()
	window := macOwnerFixtureWindow(915, 260)
	initial, err := picker.pick(t.Context(), request, approveOwnerWindow(window))
	if err != nil {
		t.Fatal(err)
	}
	sessionGrant := macCaptureGrant{initial.capture, time.Now().Add(time.Minute)}
	callback := make(chan func(macOwnerPickResult), 1)
	draining, release := make(chan struct{}), make(chan struct{})
	type outcome struct {
		selected macOwnerSelection
		err      error
	}
	out := make(chan outcome, 1)
	go func() {
		selected, err := picker.pick(t.Context(), request, func(_ context.Context, submit func(macOwnerPickResult)) (func(), error) {
			callback <- submit
			return func() { close(draining); <-release }, nil
		})
		out <- outcome{selected, err}
	}()
	var old func(macOwnerPickResult)
	select {
	case old = <-callback:
	case <-time.After(2 * time.Second):
		t.Fatal("fake Cocoa sheet did not open")
	}
	if picker.grant(initial, sessionGrant) != (macCaptureGrant{}) {
		t.Fatal("reselecting did not invalidate the old capture authority")
	}
	picker.revoke()
	waitMacCapture(t, draining)
	if _, err := picker.pick(t.Context(), request, approveOwnerWindow(window)); !errors.Is(err, errMacOwnerBusy) {
		t.Fatalf("a second picker opened before the cancelled sheet drained: %v", err)
	}
	old(macOwnerPickResult{listed: window, confirmed: window})
	close(release)
	select {
	case result := <-out:
		if result.selected != (macOwnerSelection{}) || !errors.Is(result.err, errMacOwnerStopped) {
			t.Fatalf("late approval survived cancellation: %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled sheet did not finish")
	}
	reselected, err := picker.pick(t.Context(), request, approveOwnerWindow(window))
	if err != nil || reselected.capture.window.generation != initial.capture.window.generation+2 {
		t.Fatalf("choice generation did not advance past a cancelled sheet: %+v %v", reselected, err)
	}
	old(macOwnerPickResult{listed: window, confirmed: window})
	if picked := picker.grant(reselected, macCaptureGrant{reselected.capture, sessionGrant.expires}); picked.selected != reselected.capture ||
		picker.grant(initial, sessionGrant) != (macCaptureGrant{}) {
		t.Fatal("old callback replaced or renewed the current window")
	}
}

func TestMacOwnerSelectionNativeDriverHasNoFallbackParent(t *testing.T) {
	var picker macOwnerPicker
	if _, err := picker.pickFromCocoa(t.Context(), viewRequest(), nil); !errors.Is(err, errMacOwnerNoGUI) {
		t.Fatalf("a headless request reached native Cocoa selection: %v", err)
	}
}

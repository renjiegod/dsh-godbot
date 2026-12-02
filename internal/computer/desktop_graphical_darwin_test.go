//go:build darwin && cgo && godbot_mac_capture_native && godbot_mac_frame_fixture

package computer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type graphicalLoopFixture struct {
	actions chan func(macGraphicalAction)
	exited  chan struct{}
	once    sync.Once
}

func (f *graphicalLoopFixture) run(onAction func(macGraphicalAction)) error {
	f.actions <- onAction
	<-f.exited
	return nil
}

func (f *graphicalLoopFixture) exit() {
	f.once.Do(func() { close(f.exited) })
}

type graphicalOperationsFixture struct {
	cancelled  chan struct{}
	stopping   chan struct{}
	drain      chan struct{}
	stopErr    error
	cancelOnce sync.Once
	stopOnce   sync.Once
}

func (f *graphicalOperationsFixture) cancelSelection() {
	f.cancelOnce.Do(func() { close(f.cancelled) })
}

func (f *graphicalOperationsFixture) stopSharing(ctx context.Context) error {
	f.stopOnce.Do(func() { close(f.stopping) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.drain:
		return f.stopErr
	}
}

func TestMacGraphicalCocoaActionsHandOffWithoutBlocking(t *testing.T) {
	loop := &graphicalLoopFixture{actions: make(chan func(macGraphicalAction), 1), exited: make(chan struct{})}
	owner := &graphicalOperationsFixture{cancelled: make(chan struct{}), stopping: make(chan struct{}), drain: make(chan struct{}), stopErr: errMacSCKStop}
	drained := false
	defer func() {
		if !drained {
			close(owner.drain)
		}
	}()
	result := make(chan error, 1)
	go func() { result <- runMacGraphicalLoop(t.Context(), loop, owner) }()

	var click func(macGraphicalAction)
	select {
	case click = <-loop.actions:
	case <-time.After(2 * time.Second):
		t.Fatal("injected GUI loop did not start")
	}
	click(macGraphicalCancel)
	waitMacCapture(t, owner.cancelled)
	click(macGraphicalStop)
	waitMacCapture(t, owner.stopping)
	notified := make(chan struct{})
	go func() {
		click(macGraphicalQuit)
		close(notified)
	}()
	waitMacCapture(t, notified)
	select {
	case <-loop.exited:
		t.Fatal("the GUI loop exited before the view worker drained")
	default:
	}
	close(owner.drain)
	drained = true
	waitMacCapture(t, loop.exited)
	if err := <-result; !errors.Is(err, errMacSCKStop) {
		t.Fatalf("unconfirmed capture cleanup was hidden from the exit result: %v", err)
	}
}

func TestMacGraphicalOwnerStopsApprovedCapture(t *testing.T) {
	var owner macGraphicalOwner
	win := macOwnerFixtureWindow(333, 580)
	selected, err := owner.picker.pick(t.Context(), viewRequest(), approveOwnerWindow(win))
	if err != nil {
		t.Fatal(err)
	}
	local := macCaptureGrant{selected.capture, time.Now().Add(time.Minute)}
	fixture := newSCKLaunchFixture()
	close(fixture.allowStop)
	capture, err := beginMacWindowCapture(t.Context(), selected.capture, func() macCaptureGrant {
		return owner.picker.grant(selected, local)
	}, fixture.source(t, selected.capture.window, win.pid))
	if err != nil {
		t.Fatal(err)
	}
	owner.active = capture
	fixture.callbacks(t).ready()
	waitMacCaptureStarted(t, capture)
	owner.cancelSelection()
	if got := owner.picker.grant(selected, local); got != local {
		t.Fatal("canceling a pending selection stopped an already approved view")
	}
	if err := owner.stopSharing(t.Context()); err != nil {
		t.Fatal(err)
	}
	if owner.active != nil || owner.picker.grant(selected, local) != (macCaptureGrant{}) || fixture.closed.Load() != 1 {
		t.Fatal("local Stop failed to revoke the grant and drain the capture once")
	}
}

func TestMacGraphicalQuitWaitsForTheOwnerSheet(t *testing.T) {
	var owner macGraphicalOwner
	opened, closing, finishClose := make(chan struct{}), make(chan struct{}), make(chan struct{})
	drained := false
	defer func() {
		if !drained {
			close(finishClose)
		}
	}()
	chosen := make(chan error, 1)
	go func() {
		_, err := owner.picker.pick(t.Context(), viewRequest(), func(context.Context, func(macOwnerPickResult)) (func(), error) {
			close(opened)
			return func() { close(closing); <-finishClose }, nil
		})
		chosen <- err
	}()
	waitMacCapture(t, opened)
	loop := &graphicalLoopFixture{actions: make(chan func(macGraphicalAction), 1), exited: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- runMacGraphicalLoop(t.Context(), loop, &owner) }()
	select {
	case click := <-loop.actions:
		click(macGraphicalQuit)
	case <-time.After(2 * time.Second):
		t.Fatal("injected owner loop did not start")
	}
	waitMacCapture(t, closing)
	select {
	case <-loop.exited:
		t.Fatal("Cocoa quit before its cancelled sheet finished")
	default:
	}
	close(finishClose)
	drained = true
	waitMacCapture(t, loop.exited)
	if err := <-result; err != nil {
		t.Fatalf("closing the owner panel failed: %v", err)
	}
	if err := <-chosen; !errors.Is(err, errMacOwnerStopped) {
		t.Fatalf("closing the owner panel left an approved selection: %v", err)
	}
}

func TestMacGraphicalRequiresConfiguredSignerBeforeCocoa(t *testing.T) {
	for _, pin := range []string{"", "not-a-digest"} {
		if err := RunGraphicalComputer(t.Context(), pin); !errors.Is(err, errMacGraphicalSigner) {
			t.Fatalf("the graphical entry accepted an unconfigured signer: %v", err)
		}
	}
}

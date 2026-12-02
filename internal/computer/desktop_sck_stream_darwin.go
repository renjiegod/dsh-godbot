//go:build darwin && cgo && godbot_mac_capture_native

package computer

/*
#cgo CFLAGS: -fobjc-arc -fblocks
#cgo LDFLAGS: -framework AppKit -framework Carbon -framework CoreGraphics -framework CoreMedia -framework CoreVideo -framework ScreenCaptureKit
#include "desktop_sck_stream_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"runtime/cgo"
	"sync"
	"sync/atomic"
	"unsafe"
)

var (
	errMacSCKStart    = errors.New("ScreenCaptureKit could not start the selected window")
	errMacSCKStop     = errors.New("ScreenCaptureKit did not confirm the selected window stopped")
	errMacSCKWindow   = errors.New("The selected on-screen window or its owning process changed")
	errMacSCKConsole  = errors.New("The local graphical session changed during sharing")
	errMacSCKPlatform = errors.New("ScreenCaptureKit window capture requires macOS 14.2 or later and a running Cocoa owner application")
)

type macSCKCallbacks struct {
	botObservation bool
	permitted      func() error
	ready          func()
	output         func(unsafe.Pointer)
	failed         func(error)
}

type macSCKDriver func(window macFrameWindow, identity macSCKWindowIdentity, callbacks macSCKCallbacks) (stop func() error, err error)

type macScreenCaptureKitSource struct {
	botObservation bool
	window         macFrameWindow
	identity       macSCKWindowIdentity
	launch         macSCKDriver
	used           atomic.Bool
}

// newMacScreenCaptureKitSource receives the confirmed local picker choice.
// Its authority must still be maintained by the picker and the live session.
func newMacScreenCaptureKitSource(approved macOwnerSelection) *macScreenCaptureKitSource {
	return &macScreenCaptureKitSource{window: approved.capture.window, identity: approved.identity,
		botObservation: approved.scope == macBotObserveScope, launch: launchMacSCK}
}

func (source *macScreenCaptureKitSource) begin(ctx context.Context, window macFrameWindow, permitted func() error,
	receive func(macFrameWindow, bool, unsafe.Pointer), failed func(error)) (func() error, error) {
	if source.window != window || source.identity.id != window.id || !source.identity.valid() {
		return nil, errMacSCKWindow
	}
	if err := permitted(); err != nil {
		return nil, err
	}
	if !source.used.CompareAndSwap(false, true) {
		return nil, errMacSCKStart
	}

	ready := make(chan struct{})
	signalReady := sync.OnceFunc(func() { close(ready) })
	acceptSample := macScreenCaptureKitOutput(window, receive, failed)
	stop, err := source.launch(window, source.identity, macSCKCallbacks{
		botObservation: source.botObservation,
		permitted:      permitted, ready: signalReady, failed: failed,
		output: func(sample unsafe.Pointer) {
			if err := permitted(); err != nil {
				failed(err)
				return
			}
			acceptSample(sample)
		},
	})
	if err != nil {
		return stop, err
	}
	if stop == nil {
		return nil, errMacSCKStart
	}
	select {
	case <-ctx.Done():
		return stop, context.Cause(ctx)
	case <-ready:
		return stop, permitted()
	}
}

type macSCKCall struct {
	callbacks macSCKCallbacks
	stopped   chan error
}

func launchMacSCK(window macFrameWindow, identity macSCKWindowIdentity, callbacks macSCKCallbacks) (func() error, error) {
	if C.gbMacSCKSupported() == 0 {
		return nil, errMacSCKPlatform
	}
	state := &macSCKCall{callbacks: callbacks, stopped: make(chan error, 1)}
	token := cgo.NewHandle(state)
	selected := C.GBSCKWindowIdentity{window: C.uint32_t(identity.id), owner: C.int32_t(identity.pid),
		x: C.double(identity.bounds.x), y: C.double(identity.bounds.y), width: C.double(identity.bounds.width), height: C.double(identity.bounds.height)}
	var botObservation C.int
	if callbacks.botObservation {
		botObservation = 1
	}
	handle := C.gbMacSCKBegin(C.uintptr_t(token), selected, C.int(window.width), C.int(window.height), botObservation)
	if handle == nil {
		token.Delete()
		return nil, errMacSCKStart
	}
	stop := sync.OnceValue(func() error {
		C.gbMacSCKEnd(handle)
		err := <-state.stopped
		C.gbMacSCKRelease(handle)
		token.Delete()
		return err
	})
	return stop, nil
}

func macSCKCallForToken(token C.uintptr_t) *macSCKCall {
	return cgo.Handle(token).Value().(*macSCKCall)
}

//export goGBSCKPermitted
func goGBSCKPermitted(token C.uintptr_t) C.int {
	state := macSCKCallForToken(token)
	if err := state.callbacks.permitted(); err != nil {
		state.callbacks.failed(err)
		return 0
	}
	// This queries existing permission only. The native source calls it on
	// Cocoa's main queue and independently checks Secure Event Input there.
	permission, err := ProbeNativeDesktopPermissions()
	if err != nil || permission.Console != "unlocked" || !permission.ScreenRecording {
		return 0
	}
	return 1
}

//export goGBSCKReady
func goGBSCKReady(token C.uintptr_t) {
	macSCKCallForToken(token).callbacks.ready()
}

//export goGBSCKOutput
func goGBSCKOutput(token C.uintptr_t, sample unsafe.Pointer) {
	macSCKCallForToken(token).callbacks.output(sample)
}

//export goGBSCKFailed
func goGBSCKFailed(token C.uintptr_t, reason C.int) {
	err := errMacSCKStart
	switch reason {
	case C.GBSCKDenied:
		err = errMacCaptureAuthority
	case C.GBSCKWindowUnavailable:
		err = errMacSCKWindow
	case C.GBSCKNativeStopped:
		err = errMacCaptureSuspended
	case C.GBSCKLocalStop:
		err = errMacCaptureStopped
	case C.GBSCKConsoleChanged:
		err = errMacSCKConsole
	case C.GBSCKUnsupported:
		err = errMacSCKPlatform
	}
	macSCKCallForToken(token).callbacks.failed(err)
}

//export goGBSCKStopped
func goGBSCKStopped(token C.uintptr_t, unconfirmed C.int) {
	var err error
	if unconfirmed != 0 {
		err = errMacSCKStop
	}
	macSCKCallForToken(token).stopped <- err
}

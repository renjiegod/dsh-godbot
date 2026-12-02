//go:build darwin && cgo && godbot_mac_capture_native

package computer

/*
#cgo LDFLAGS: -framework ScreenCaptureKit
#include "desktop_sck_status_darwin.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

var errMacCaptureSuspended = errors.New("ScreenCaptureKit stopped or suspended the selected window")

// macScreenCaptureKitOutput binds ScreenCaptureKit's borrowed sample and status
// to the immutable window and generation of its source. As in Screen.swift,
// blank, suspended and stopped status end sharing. Idle and startup frames
// are dropped. The session does not repeat the previous frame.
func macScreenCaptureKitOutput(window macFrameWindow, receive func(macFrameWindow, bool, unsafe.Pointer), failed func(error)) func(unsafe.Pointer) {
	return func(sample unsafe.Pointer) {
		switch C.gbMacSCKFrameStatus(sample) {
		case C.GBSCKCompleteFrame:
			receive(window, true, sample)
		case C.GBSCKStoppedFrame:
			failed(errMacCaptureSuspended)
		}
	}
}

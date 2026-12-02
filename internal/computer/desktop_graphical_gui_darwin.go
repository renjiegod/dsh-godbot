//go:build darwin && cgo && godbot_mac_capture_native

package computer

/*
#cgo LDFLAGS: -framework Security
#include <stdlib.h>
#include "desktop_graphical_gui_darwin.h"
#include "desktop_sck_stream_darwin.h"
*/
import "C"

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"os"
	"runtime/cgo"
	"unsafe"
)

var (
	errMacGraphicalSigner = errors.New("The graphical Computer Host needs its configured signing certificate")
	errMacGraphicalBundle = errors.New("The running graphical Computer Host application could not be verified")
	errMacGraphicalThread = errors.New("The graphical Computer Host must run on the main macOS thread")
)

// RunGraphicalComputer opens the graphical mode from the same Go program.
// The expected certificate is compiled in by the graphical release builder.
func RunGraphicalComputer(ctx context.Context, expectedSigner string) error {
	if err := verifyGraphicalIdentity(expectedSigner); err != nil {
		return err
	}
	launch, observe, err := readMacObservationLaunch(os.LookupEnv)
	if err != nil {
		return err
	}
	handle := C.gbMacGraphicalLoopCreate()
	if handle == nil {
		return errMacGraphicalThread
	}
	defer C.gbMacGraphicalLoopRelease(handle)
	loop, owner := macGraphicalCocoaLoop{handle}, &macGraphicalOwner{}
	if observe {
		conn, err := launch.connect(ctx)
		if err != nil {
			return err
		}
		return runMacObservationReview(ctx, loop, func(ctx context.Context, capture macObservationCapture) error {
			return serveMacObservation(ctx, conn, launch.nonce, launch.hostPID, verifyMacObservationPeer, capture)
		}, owner.observeBotFromCocoa, releaseMacReviewedWindow)
	}
	return runMacGraphicalLoop(ctx, loop, owner)
}

func verifyGraphicalIdentity(expectedSigner string) error {
	pin, err := hex.DecodeString(expectedSigner)
	if err != nil || len(pin) != sha256.Size {
		return errMacGraphicalSigner
	}
	var actual [sha256.Size]byte
	if C.gbMacGraphicalIdentity((*C.uint8_t)(unsafe.Pointer(&actual[0]))) == 0 ||
		subtle.ConstantTimeCompare(actual[:], pin) != 1 {
		return errMacGraphicalBundle
	}
	return nil
}

func verifyMacObservationPeer(conn *net.UnixConn, peer macObservationPeer) error {
	pin, err := hex.DecodeString(peer.signer)
	if err != nil || len(pin) != sha256.Size || peer.pid <= 1 || peer.pid > math.MaxInt32 {
		return errMacObservationPeer
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return errMacObservationPeer
	}
	identity := C.CString(peer.identity)
	defer C.free(unsafe.Pointer(identity))
	var actual [sha256.Size]byte
	var seal macObservationSeal
	var verified bool
	if err := raw.Control(func(fd uintptr) {
		verified = C.gbMacGraphicalLinkPeer(C.int(fd), C.int(peer.pid), identity,
			(*C.uint8_t)(&actual[0]), (*C.uint8_t)(&seal[0])) != 0
	}); err != nil || !verified || subtle.ConstantTimeCompare(actual[:], pin) != 1 ||
		(peer.seal != (macObservationSeal{}) && subtle.ConstantTimeCompare(seal[:], peer.seal[:]) != 1) {
		return errMacObservationPeer
	}
	return nil
}

type macObservationSeal [C.GBGraphicalCodeDirectoryBytes]byte

func macObservationBundleSeal(app string) (macObservationSeal, error) {
	path := C.CString(app)
	defer C.free(unsafe.Pointer(path))
	var seal macObservationSeal
	if C.gbMacGraphicalObservationSeal(path, (*C.uint8_t)(&seal[0])) == 0 || seal == (macObservationSeal{}) {
		return macObservationSeal{}, errMacObservationPeer
	}
	return seal, nil
}

func launchMacObservationApp(app string, launch macObservationLaunch) (int, error) {
	path, socket, nonce := C.CString(app), C.CString(launch.socket), C.CString(launch.nonce)
	defer C.free(unsafe.Pointer(path))
	defer C.free(unsafe.Pointer(socket))
	defer C.free(unsafe.Pointer(nonce))
	pid := int(C.gbMacGraphicalObservationLaunch(path, socket, nonce, C.int(launch.hostPID)))
	if pid <= 1 {
		return 0, ErrBotWindowObservationUnavailable
	}
	return pid, nil
}

func botWindowObservationSupported() bool { return C.gbMacSCKSupported() != 0 }

type macGraphicalCocoaLoop struct {
	handle unsafe.Pointer
}

type macGraphicalCallbacks struct {
	action func(macGraphicalAction)
	review func(unsafe.Pointer)
}

func (loop macGraphicalCocoaLoop) run(onAction func(macGraphicalAction)) error {
	token := cgo.NewHandle(macGraphicalCallbacks{action: onAction})
	defer token.Delete()
	if C.gbMacGraphicalLoopRun(loop.handle, C.uintptr_t(token)) == 0 {
		return errMacGraphicalThread
	}
	return nil
}

func (loop macGraphicalCocoaLoop) runObservation(onAction func(macGraphicalAction), onReview func(unsafe.Pointer)) error {
	token := cgo.NewHandle(macGraphicalCallbacks{action: onAction, review: onReview})
	defer token.Delete()
	if C.gbMacGraphicalObservationRun(loop.handle, C.uintptr_t(token)) == 0 {
		return errMacGraphicalThread
	}
	return nil
}

func (loop macGraphicalCocoaLoop) showObservation(bot string) {
	label := C.CString(bot)
	defer C.free(unsafe.Pointer(label))
	C.gbMacGraphicalShowObservation(loop.handle, label)
}

func (loop macGraphicalCocoaLoop) exit() {
	C.gbMacGraphicalLoopExit(loop.handle)
}

//export goGBMacGraphicalAction
func goGBMacGraphicalAction(token C.uintptr_t, action C.int) {
	notify := cgo.Handle(token).Value().(macGraphicalCallbacks).action
	switch action {
	case C.GBGraphicalCancel:
		notify(macGraphicalCancel)
	case C.GBGraphicalStop:
		notify(macGraphicalStop)
	case C.GBGraphicalQuit:
		notify(macGraphicalQuit)
	}
}

//export goGBMacGraphicalReview
func goGBMacGraphicalReview(token C.uintptr_t, window unsafe.Pointer) {
	review := cgo.Handle(token).Value().(macGraphicalCallbacks).review
	if review == nil {
		releaseMacReviewedWindow(window)
		return
	}
	review(window)
}

func releaseMacReviewedWindow(window unsafe.Pointer) {
	C.gbMacGraphicalReleaseReviewedWindow(window)
}

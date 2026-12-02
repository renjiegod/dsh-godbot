//go:build darwin && cgo && godbot_mac_capture_native

package computer

/*
#cgo LDFLAGS: -framework Security
#include <stdlib.h>
#include "desktop_graphical_gui_darwin.h"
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
	handle := C.gbMacGraphicalLoopCreate()
	if handle == nil {
		return errMacGraphicalThread
	}
	defer C.gbMacGraphicalLoopRelease(handle)
	return runMacGraphicalLoop(ctx, macGraphicalCocoaLoop{handle}, &macGraphicalOwner{})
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
	var verified bool
	if err := raw.Control(func(fd uintptr) {
		verified = C.gbMacGraphicalLinkPeer(C.int(fd), C.int(peer.pid), identity,
			(*C.uint8_t)(unsafe.Pointer(&actual[0]))) != 0
	}); err != nil || !verified || subtle.ConstantTimeCompare(actual[:], pin) != 1 {
		return errMacObservationPeer
	}
	return nil
}

type macGraphicalCocoaLoop struct {
	handle unsafe.Pointer
}

func (loop macGraphicalCocoaLoop) run(onAction func(macGraphicalAction)) error {
	token := cgo.NewHandle(onAction)
	defer token.Delete()
	if C.gbMacGraphicalLoopRun(loop.handle, C.uintptr_t(token)) == 0 {
		return errMacGraphicalThread
	}
	return nil
}

func (loop macGraphicalCocoaLoop) exit() {
	C.gbMacGraphicalLoopExit(loop.handle)
}

//export goGBMacGraphicalAction
func goGBMacGraphicalAction(token C.uintptr_t, action C.int) {
	notify := cgo.Handle(token).Value().(func(macGraphicalAction))
	switch action {
	case C.GBGraphicalCancel:
		notify(macGraphicalCancel)
	case C.GBGraphicalStop:
		notify(macGraphicalStop)
	case C.GBGraphicalQuit:
		notify(macGraphicalQuit)
	}
}

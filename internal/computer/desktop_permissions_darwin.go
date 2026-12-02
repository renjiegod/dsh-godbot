//go:build darwin && cgo && godbot_mac_capture_native

package computer

/*
#include "desktop_graphical_gui_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"io"
)

// RunGraphicalPermissions uses the same signed application identity as capture.
// The status command never initializes AppKit or requests access.
func RunGraphicalPermissions(ctx context.Context, expectedSigner string, args []string, output io.Writer) error {
	if err := verifyGraphicalIdentity(expectedSigner); err != nil {
		return err
	}
	return graphicalPermissions(ctx, args, output, macDesktopPermissionUI{
		probe: ProbeNativeDesktopPermissions,
		approve: func(permission DesktopPermission) bool {
			return C.gbMacGraphicalConfirmPrivacy(cocoaPrivacyPane(permission)) != 0
		},
		open: func(permission DesktopPermission, request bool) bool {
			requestAccess := C.int(0)
			if request {
				requestAccess = 1
			}
			return C.gbMacGraphicalOpenPrivacy(cocoaPrivacyPane(permission), requestAccess) != 0
		},
	})
}

func cocoaPrivacyPane(permission DesktopPermission) C.int {
	if permission == DesktopScreenRecording {
		return C.GBGraphicalScreenRecording
	}
	return C.GBGraphicalAccessibility
}

type macDesktopPermissionUI struct {
	probe   func() (NativeDesktopPermissions, error)
	approve func(DesktopPermission) bool
	open    func(DesktopPermission, bool) bool
}

func graphicalPermissions(ctx context.Context, args []string, output io.Writer, ui macDesktopPermissionUI) error {
	encode := json.NewEncoder(output).Encode
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "status" {
		status, err := ui.probe()
		if err != nil {
			return err
		}
		return encode(status)
	}
	if len(args) != 2 || (args[0] != "request" && args[0] != "open-settings") || !DesktopPermission(args[1]).valid() {
		return errors.New("invalid graphical permission command")
	}
	permission, request := DesktopPermission(args[1]), args[0] == "request"
	status, err := ui.probe()
	if err != nil || status.Console != "unlocked" {
		return errors.New("No unlocked graphical session")
	}
	granted := func(status NativeDesktopPermissions) bool {
		if permission == DesktopScreenRecording {
			return status.ScreenRecording
		}
		return status.Accessibility
	}
	if request && granted(status) {
		return encode(true)
	}
	if !ui.approve(permission) {
		return encode(false)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	status, err = ui.probe()
	if err != nil || status.Console != "unlocked" {
		return errors.New("No unlocked graphical session")
	}
	if !ui.open(permission, request) {
		return errors.New("Could not open macOS privacy settings")
	}
	if !request {
		return encode(true)
	}
	status, err = ui.probe()
	if err != nil {
		return err
	}
	return encode(status.Console == "unlocked" && granted(status))
}

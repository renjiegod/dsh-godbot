//go:build !darwin || !cgo

package computer

import "errors"

func ProbeNativeDesktopPermissions() (NativeDesktopPermissions, error) {
	return NativeDesktopPermissions{}, errors.New("the native permission check requires a macOS build with cgo")
}

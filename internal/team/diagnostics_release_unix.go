//go:build unix

package team

import "golang.org/x/sys/unix"

// KernelRelease is what Node's os.release() reports: uname's release.
func KernelRelease() string {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return ""
	}
	return unix.ByteSliceToString(name.Release[:])
}

//go:build darwin

package migrate

import "golang.org/x/sys/unix"

// cloneFile makes an APFS copy-on-write clone, which costs no space until either
// side changes. It reports false when the filesystem cannot clone.
func cloneFile(src, dst string) bool {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) == nil
}

//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package migrate

import (
	"errors"
	"os"
	"syscall"
)

// lockHome takes the home's import lock without waiting. The kernel drops it when
// the process ends, killed or not, so a crash never leaves the home locked.
func lockHome(path string) (release func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrHomeBusy
		}
		return nil, err
	}
	return func() { file.Close() }, nil
}

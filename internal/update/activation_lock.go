//go:build darwin || linux

package update

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

var errUpdateBusy = errors.New("another Godbot updater holds the version lock")

func (c Config) lockVersions() (*os.File, error) {
	if err := os.MkdirAll(c.versions(), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(c.versions(), "update.lock")
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errUpdateBusy
		}
		return nil, err
	}
	return f, nil
}

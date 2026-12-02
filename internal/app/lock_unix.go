//go:build darwin || linux

package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var errHomeLocked = errors.New("another Godbot process is using this GODBOT_HOME")

func lockHome(home string) (*os.File, error) {
	return lockFile(home, "godbot.lock", errHomeLocked)
}

func lockFile(home, name string, conflict error) (*os.File, error) {
	// Keep the inode across starts. Unlinking a lock while holding it would let
	// a second process lock a different inode at the same path.
	path := filepath.Join(home, name)
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open home lock: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("home lock is not a regular file")
	}
	if err == nil {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			err = conflict
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

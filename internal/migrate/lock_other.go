//go:build !(darwin || linux || freebsd || openbsd || netbsd || dragonfly)

package migrate

import (
	"errors"
	"io/fs"
	"os"
)

// lockHome takes the home's import lock by creating the lock file exclusively. A
// crash leaves the file behind; remove it once no import runs.
func lockHome(path string) (release func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrHomeBusy
	}
	if err != nil {
		return nil, err
	}
	file.Close()
	return func() { os.Remove(path) }, nil
}

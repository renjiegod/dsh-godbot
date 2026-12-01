//go:build !darwin && !linux

package cli

import (
	"errors"
	"os"
)

func openPTY() (master, slave *os.File, err error) {
	return nil, nil, errors.New("this system has no pseudo-terminals Godbot can open")
}

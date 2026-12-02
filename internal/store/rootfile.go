package store

import (
	"errors"
	"os"

	"github.com/google/uuid"
)

// ReplaceRootFile writes a complete replacement within root and publishes it
// with one rename. A failed write leaves the previous file in place.
func ReplaceRootFile(root *os.Root, path string, data []byte) error {
	temp := path + "." + uuid.NewString() + ".tmp"
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	if err := errors.Join(writeErr, syncErr, f.Close()); err != nil {
		return err
	}
	return root.Rename(temp, path)
}

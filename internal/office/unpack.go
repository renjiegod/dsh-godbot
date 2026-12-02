package office

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

type unpackReceipt struct {
	Dir string `json:"dir"`
}

func unpackOffice(name, target string) (unpackReceipt, error) {
	info, err := os.Stat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return unpackReceipt{}, bad("usage", "no such file: %s", name)
		}
		return unpackReceipt{}, err
	}
	if !info.Mode().IsRegular() {
		return unpackReceipt{}, bad("usage", "unpack requires an Office archive")
	}
	input, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return unpackReceipt{}, err
	}
	defer input.Close()
	if opened, err := input.Stat(); err != nil || !os.SameFile(info, opened) {
		return unpackReceipt{}, bad("package", "archive changed while opening")
	}
	pkg, err := readPackage(input, info)
	if err != nil {
		return unpackReceipt{}, err
	}
	return unpackOfficePackage(pkg, target)
}

func unpackOfficePackage(pkg *documentPackage, target string) (unpackReceipt, error) {
	output := filepath.Clean(target)
	parent := filepath.Dir(output)
	if output == "." || parent == output {
		return unpackReceipt{}, bad("usage", "choose a directory inside an existing tree")
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return unpackReceipt{}, err
	}
	stage, err := os.MkdirTemp(parent, ".godbot-office-unpack-")
	if err != nil {
		return unpackReceipt{}, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			os.RemoveAll(stage)
		}
	}()
	if err := writeUnpacked(stage, pkg); err != nil {
		return unpackReceipt{}, err
	}
	keepStage, err = promoteUnpack(parent, filepath.Base(stage), filepath.Base(output), target)
	if err != nil {
		return unpackReceipt{}, err
	}
	return unpackReceipt{Dir: target}, nil
}

func writeUnpacked(stage string, pkg *documentPackage) error {
	tree, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer tree.Close()
	for _, name := range pkg.partNames {
		if err := tree.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}
		file, err := tree.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		writeErr := writeOfficePart(file, name, pkg.parts[name], true)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// promoteUnpack swaps directory generations atomically on the same filesystem.
// On an unexpected identity race, preserve the displaced directory for recovery.
func promoteUnpack(parent, stage, destination, requested string) (bool, error) {
	directory, err := os.Open(parent)
	if err != nil {
		return false, err
	}
	defer directory.Close()
	fd := int(directory.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return false, err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return false, err
	}
	defer root.Close()
	if info, err := directory.Stat(); err != nil || !sameRoot(root, info) {
		return false, bad("package", "unpack parent changed while opening")
	}
	before, err := root.Lstat(destination)
	if errors.Is(err, fs.ErrNotExist) {
		return false, moveUnpackNew(fd, stage, destination)
	}
	if err != nil {
		return false, err
	}
	if !before.IsDir() {
		return false, bad("package", "unpack: %s exists and is not an earlier unpack", requested)
	}
	if err := checkPriorUnpack(root, destination, before, requested); err != nil {
		return false, err
	}
	current, err := root.Lstat(stage)
	if err != nil {
		return false, err
	}
	if err := swapUnpackDirs(fd, stage, destination); err != nil {
		return false, err
	}
	swapped, err := root.Lstat(stage)
	if err == nil && os.SameFile(swapped, before) {
		return false, nil
	}
	if next, checkErr := root.Lstat(destination); checkErr == nil && os.SameFile(current, next) {
		if err := swapUnpackDirs(fd, stage, destination); err == nil {
			return false, bad("package", "unpack destination changed while replacing")
		}
	}
	return true, fmt.Errorf("unpack destination changed while replacing, previous data retained at %s", filepath.Join(parent, stage))
}

func sameRoot(root *os.Root, info fs.FileInfo) bool {
	inside, err := root.Stat(".")
	return err == nil && os.SameFile(inside, info)
}

func checkPriorUnpack(parent *os.Root, destination string, expected fs.FileInfo, requested string) error {
	root, err := parent.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	if !sameRoot(root, expected) {
		return bad("package", "unpack destination changed while opening")
	}
	handle, err := root.Open(".")
	if err != nil {
		return err
	}
	_, err = handle.Readdirnames(1)
	handle.Close()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := readDocumentDirectory(root); err != nil {
		return bad("package", "unpack: %s exists and is not an earlier unpack", requested)
	}
	return nil
}

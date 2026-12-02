package office

import (
	"io"
	"io/fs"
	"os"
	"syscall"
)

func openDocumentDirectory(name string, before fs.FileInfo) (*documentPackage, io.Closer, error) {
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(info, before) {
		root.Close()
		return nil, nil, bad("package", "document directory changed while opening")
	}
	pkg, err := readDocumentDirectory(root)
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return pkg, root, nil
}

func readDocumentDirectory(root *os.Root) (*documentPackage, error) {
	parts := make(map[string]*documentPart)
	var names []string
	var size uint64
	visited := 0
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		visited++
		if visited > maxPackageParts {
			return bad("package", "document directory has too many entries")
		}
		if !validPartName(name) {
			return bad("package", "unsafe member name %s", name)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return bad("package", "unsupported member %s", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		length := uint64(info.Size())
		if length > maxPackageBytes-size {
			return bad("package", "document directory content exceeds %d bytes", maxPackageBytes)
		}
		size += length
		part := &documentPart{size: length, open: func() (io.ReadCloser, error) {
			return openDirectoryMember(root, name, info)
		}}
		parts[name] = part
		names = append(names, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return checkedDocument(parts, names)
}

func openDirectoryMember(root *os.Root, name string, expected fs.FileInfo) (*os.File, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) ||
		info.Size() != expected.Size() || !info.ModTime().Equal(expected.ModTime()) {
		file.Close()
		return nil, bad("package", "document member %s changed while opening", name)
	}
	return file, nil
}

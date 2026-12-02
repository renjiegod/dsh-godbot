package office

import "golang.org/x/sys/unix"

func moveUnpackNew(fd int, from, to string) error {
	return unix.RenameatxNp(fd, from, fd, to, unix.RENAME_EXCL)
}

func swapUnpackDirs(fd int, first, second string) error {
	return unix.RenameatxNp(fd, first, fd, second, unix.RENAME_SWAP)
}

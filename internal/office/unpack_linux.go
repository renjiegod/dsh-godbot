package office

import "golang.org/x/sys/unix"

func moveUnpackNew(fd int, from, to string) error {
	return unix.Renameat2(fd, from, fd, to, unix.RENAME_NOREPLACE)
}

func swapUnpackDirs(fd int, first, second string) error {
	return unix.Renameat2(fd, first, fd, second, unix.RENAME_EXCHANGE)
}

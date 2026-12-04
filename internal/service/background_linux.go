package service

import (
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func sameBackgroundUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var sameUser bool
	err = raw.Control(func(fd uintptr) {
		if peer, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); err == nil {
			sameUser = peer.Uid == uint32(os.Geteuid())
		}
	})
	return err == nil && sameUser
}

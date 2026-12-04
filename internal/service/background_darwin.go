package service

import "net"

func sameBackgroundUser(*net.UnixConn) bool { return false }

package client

import (
	"net"
	"syscall"
)

func withFD(conn net.Conn, f func(fd uintptr) error) error {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return syscall.EBADF
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = f(fd) }); err != nil {
		return err
	}
	return ferr
}

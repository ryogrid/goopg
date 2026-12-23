package client

import (
	"net"
	"syscall"
	"unsafe"
)

const (
	tcpUserTimeout = 18 // TCP_USER_TIMEOUT, not in package syscall
	pollRdHup      = 0x2000
	pollErr        = 0x8
	pollHup        = 0x10
	pollNval       = 0x20
)

type tcpOption struct {
	keyword, name string
	opt           int
}

var tcpOptions = []tcpOption{
	{"keepalives_idle", "TCP_KEEPIDLE", syscall.TCP_KEEPIDLE},
	{"keepalives_interval", "TCP_KEEPINTVL", syscall.TCP_KEEPINTVL},
	{"keepalives_count", "TCP_KEEPCNT", syscall.TCP_KEEPCNT},
	{"tcp_user_timeout", "TCP_USER_TIMEOUT", tcpUserTimeout},
}

// peerUID is getpeereid.
func peerUID(conn net.Conn) (uid int, errText string) {
	var cred *syscall.Ucred
	err := withFD(conn, func(fd uintptr) (err error) {
		cred, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		return err
	})
	if err != nil {
		return 0, "could not get peer credentials: " + strerror(err)
	}
	return int(cred.Uid), ""
}

// CanDetectPeerClose reports whether PeerClosed can work on this platform
// (pgfdw_conn_checkable).
const CanDetectPeerClose = true

func peerClosed(conn net.Conn) bool {
	type pollFD struct {
		fd      int32
		events  int16
		revents int16
	}
	var p pollFD
	err := withFD(conn, func(fd uintptr) error {
		// While the reader goroutine is inside recv, the kernel puts aside what
		// arrives, the FIN too, and poll does not see it. TCP_INFO waits for that.
		_, _ = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_INFO)
		for {
			p = pollFD{fd: int32(fd), events: pollRdHup}
			var zero syscall.Timespec
			_, _, errno := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&p)), 1,
				uintptr(unsafe.Pointer(&zero)), 0, 0, 0)
			if errno == syscall.EINTR {
				continue
			}
			if errno != 0 {
				return errno
			}
			return nil
		}
	})
	return err != nil || p.revents&(pollRdHup|pollHup|pollErr|pollNval) != 0
}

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

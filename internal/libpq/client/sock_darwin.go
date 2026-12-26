package client

import (
	"net"

	"golang.org/x/sys/unix"
)

type tcpOption struct {
	keyword, name string
	opt           int
}

// macOS calls the idle time TCP_KEEPALIVE and has no TCP_USER_TIMEOUT, whose option libpq
// then ignores.
var tcpOptions = []tcpOption{
	{"keepalives_idle", "TCP_KEEPALIVE", unix.TCP_KEEPALIVE},
	{"keepalives_interval", "TCP_KEEPINTVL", unix.TCP_KEEPINTVL},
	{"keepalives_count", "TCP_KEEPCNT", unix.TCP_KEEPCNT},
}

// peerUID is getpeereid.
func peerUID(conn net.Conn) (uid int, errText string) {
	var cred *unix.Xucred
	err := withFD(conn, func(fd uintptr) (err error) {
		cred, err = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		return err
	})
	if err != nil {
		return 0, "could not get peer credentials: " + strerror(err)
	}
	return int(cred.Uid), ""
}

// CanDetectPeerClose reports whether PeerClosed can work on this platform
// (pgfdw_conn_checkable). macOS has no POLLRDHUP.
const CanDetectPeerClose = false

func peerClosed(net.Conn) bool { return false }

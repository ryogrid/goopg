//go:build !linux && !darwin

package client

import "net"

type tcpOption struct {
	keyword, name string
	opt           int
}

// Only SO_KEEPALIVE is portable; the tuning options are ignored elsewhere.
var tcpOptions []tcpOption

func peerUID(net.Conn) (int, string) {
	return 0, "requirepeer parameter is not supported on this platform"
}

// CanDetectPeerClose reports whether PeerClosed can work on this platform
// (pgfdw_conn_checkable).
const CanDetectPeerClose = false

func peerClosed(net.Conn) bool { return false }

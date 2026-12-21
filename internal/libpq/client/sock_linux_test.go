package client

import (
	"net"
	"syscall"
	"testing"
)

func checkKeepalive(t *testing.T, conn net.Conn, idle, interval, count, userTimeout int) {
	t.Helper()
	err := withFD(conn, func(fd uintptr) error {
		for _, o := range []struct{ level, opt, want int }{
			{syscall.SOL_SOCKET, syscall.SO_KEEPALIVE, 1},
			{syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1},
			{syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE, idle},
			{syscall.IPPROTO_TCP, syscall.TCP_KEEPINTVL, interval},
			{syscall.IPPROTO_TCP, syscall.TCP_KEEPCNT, count},
			{syscall.IPPROTO_TCP, tcpUserTimeout, userTimeout},
		} {
			if got, err := syscall.GetsockoptInt(int(fd), o.level, o.opt); err != nil || got != o.want {
				t.Errorf("option %d/%d is %d (%v), want %d", o.level, o.opt, got, err, o.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

//go:build !linux

package client

import (
	"net"
	"testing"
)

func checkKeepalive(*testing.T, net.Conn, int, int, int, int) {}

//go:build !windows

package winsock

import "net"

// WrapConn is a no-op on non-Windows platforms where readiness-based ReadWaiter
// and splice() operate natively without collapsing the TCP receive window.
func WrapConn(conn net.Conn) net.Conn {
	return conn
}

// WrapPacketConn is a no-op on non-Windows platforms.
func WrapPacketConn(conn net.PacketConn) net.PacketConn {
	return conn
}

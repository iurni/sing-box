//go:build windows

package winsock

import "net"

// WrapConn wraps Windows syscall.Conn sockets so sing's copy loop uses Go's
// posted overlapped reads instead of zero-byte WSARecv readiness polling.
func WrapConn(conn net.Conn) net.Conn {
	return wrapConn(conn)
}

// WrapPacketConn wraps Windows *net.UDPConn sockets so sing's packet copy loop
// uses a single overlapped ReadFromUDPAddrPort call per datagram.
func WrapPacketConn(conn net.PacketConn) net.PacketConn {
	return wrapPacketConn(conn)
}

// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

//go:build linux

package relay

import (
	"net"
	"net/netip"

	"golang.org/x/sys/unix"

	"github.com/sagernet/sing-box/third_party/tsubasa/ferry"
)

// serverPacketReader reads datagrams for Server.recvLoop, enabling Linux UDP_GRO
// when the underlying wire is a *net.UDPConn (directly or via *portSock).
type serverPacketReader struct {
	conn     packetWire
	udp      *net.UDPConn
	ps       *portSock
	buf      []byte
	left     []byte
	size     int
	addr     *net.UDPAddr
	lastAP   netip.AddrPort
	lastAddr *net.UDPAddr
	oob      [64]byte
}

func newServerPacketReader(conn packetWire) *serverPacketReader {
	r := &serverPacketReader{conn: conn, buf: make([]byte, 1<<16)}
	udp, ok := socketOf(conn).(*net.UDPConn)
	if !ok {
		return r
	}
	rc, err := udp.SyscallConn()
	if err != nil {
		return r
	}
	var refused error
	if err := rc.Control(func(fd uintptr) {
		refused = unix.SetsockoptInt(int(fd), unix.SOL_UDP, unix.UDP_GRO, 1)
	}); err != nil || refused != nil {
		return r
	}
	r.udp = udp
	r.ps, _ = conn.(*portSock)
	return r
}

func (r *serverPacketReader) read() ([]byte, *net.UDPAddr, error) {
	if r.udp == nil {
		n, addr, err := r.conn.ReadFromUDP(r.buf[:maxDatagram])
		if err != nil {
			return nil, nil, err
		}
		return r.buf[:n], addr, nil
	}
	if len(r.left) == 0 {
		n, oobn, _, ap, err := r.udp.ReadMsgUDPAddrPort(r.buf, r.oob[:])
		if err != nil {
			return nil, nil, err
		}
		if ap != r.lastAP || r.lastAddr == nil {
			r.lastAP = ap
			r.lastAddr = net.UDPAddrFromAddrPort(ap)
		}
		r.addr = r.lastAddr
		if r.ps != nil {
			r.ps.set.note(r.addr, r.ps.i, false)
		}
		if n == 0 {
			return r.buf[:0], r.addr, nil
		}
		r.left, r.size = r.buf[:n], n
		if size := ferry.SegmentSize(r.oob[:oobn]); size > 0 {
			r.size = size
		}
	}
	d := r.left[:min(r.size, len(r.left))]
	r.left = r.left[len(d):]
	return d, r.addr, nil
}

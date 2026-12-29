// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

//go:build linux

package relay

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"

	"github.com/sagernet/sing-box/third_party/tsubasa/ferry"
)

// clientBatchWriter sends runs of datagrams on a connected client *net.UDPConn
// in one sendmmsg / UDP_SEGMENT (GSO) system call, mirroring server batchWriter.
type clientBatchWriter struct {
	mu    sync.Mutex
	udp   *net.UDPConn
	v4    *ipv4.PacketConn
	v6    *ipv6.PacketConn
	msgs  []ipv4.Message
	oob   []byte
	noGSO bool
}

func newClientBatchWriter(c *net.UDPConn) *clientBatchWriter {
	if c == nil {
		return nil
	}
	ra, _ := c.RemoteAddr().(*net.UDPAddr)
	if ra != nil && ra.IP.To4() != nil {
		return &clientBatchWriter{udp: c, v4: ipv4.NewPacketConn(c)}
	}
	la, _ := c.LocalAddr().(*net.UDPAddr)
	if la != nil && la.IP.To4() != nil {
		return &clientBatchWriter{udp: c, v4: ipv4.NewPacketConn(c)}
	}
	return &clientBatchWriter{udp: c, v6: ipv6.NewPacketConn(c)}
}

func (b *clientBatchWriter) exceedsRouteMTU(bufs [][]byte) bool {
	mtu := routeMTU(b.udp)
	if mtu <= 0 {
		return false
	}
	room := mtu - udpHeaders
	if b.v6 != nil {
		room -= ipv6More
	}
	if room <= 0 {
		return false
	}
	for _, p := range bufs {
		if len(p) > room {
			return true
		}
	}
	return false
}

func (b *clientBatchWriter) write(bufs [][]byte) error {
	if len(bufs) == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.noGSO {
		return b.send(bufs, false)
	}
	err := b.send(bufs, true)
	if err != nil && !b.noGSO && gsoRefused(err) {
		err2 := b.send(bufs, false)
		if err2 != nil {
			return err2
		}
		if !errors.Is(err, unix.EMSGSIZE) || !b.exceedsRouteMTU(bufs) {
			b.noGSO = true
		}
		return nil
	}
	return err
}

func (b *clientBatchWriter) send(bufs [][]byte, gso bool) error {
	b.msgs = b.msgs[:0]
	b.oob = b.oob[:0]
	space := unix.CmsgSpace(2)
	for i := 0; i < len(bufs); {
		j := i + 1
		if gso && len(bufs[i]) >= gsoMinSize {
			size, total := len(bufs[i]), len(bufs[i])
			for j < len(bufs) && j-i < gsoMaxSegments &&
				len(bufs[j]) <= size && len(bufs[j]) >= gsoMinSize && total+len(bufs[j]) <= gsoMaxBytes {
				total += len(bufs[j])
				j++
				if len(bufs[j-1]) < size {
					break
				}
			}
		}
		// Connected UDP socket: Addr must be nil so sendmmsg does not fail with EISCONN.
		m := ipv4.Message{Buffers: bufs[i:j:j]}
		if j-i > 1 {
			start := len(b.oob)
			b.oob = slices.Grow(b.oob, space)[:start+space]
			clear(b.oob[start:])
			putSegmentSize(b.oob[start:], len(bufs[i]))
			m.OOB = b.oob[start : start+space : start+space]
		}
		b.msgs = append(b.msgs, m)
		i = j
	}
	defer clear(b.msgs)
	var long error
	for ms := b.msgs; len(ms) > 0; {
		var n int
		var err error
		if b.v4 != nil {
			n, err = b.v4.WriteBatch(ms, 0)
		} else {
			n, err = b.v6.WriteBatch(ms, 0)
		}
		if !gso && errors.Is(err, errTooLong) {
			long, n = err, 1
		} else if err != nil {
			return err
		} else if n <= 0 {
			break
		}
		ms = ms[n:]
	}
	return long
}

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

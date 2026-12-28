package winsock

import (
	"io"
	"net"
	"net/netip"
	"syscall"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const maxConsecutiveEmptyReads = 16

var (
	_ net.Conn                    = (*overlappedTCPConn)(nil)
	_ N.ReadWaitCreator           = (*overlappedTCPConn)(nil)
	_ N.VectorisedReadWaitCreator = (*overlappedTCPConn)(nil)
	_ N.WriteCloser               = (*overlappedTCPConn)(nil)
	_ N.ReadCloser                = (*overlappedTCPConn)(nil)
	_ common.WithUpstream         = (*overlappedTCPConn)(nil)
	_ N.ReaderWithUpstream        = (*overlappedTCPConn)(nil)
	_ N.WriterWithUpstream        = (*overlappedTCPConn)(nil)
)

// overlappedTCPConn wraps a *net.TCPConn so sing's bufio copy loop uses Go's
// posted overlapped WSARecv (via net.TCPConn.Read) rather than sing's
// syscallReadWaiter/vectorisedSyscallReadWaiter. On Windows, readiness-driven
// zero-byte WSARecv via rawConn.Read prevents TCP Receive Window Auto-Tuning
// from growing RCV.WND beyond the 64 KiB default and adds an extra syscall per read.
type overlappedTCPConn struct {
	*net.TCPConn
}

func wrapConn(conn net.Conn) net.Conn {
	if conn == nil {
		return nil
	}
	if tcpConn, isTCP := conn.(*net.TCPConn); isTCP {
		return &overlappedTCPConn{TCPConn: tcpConn}
	}
	if _, isWaiter := conn.(N.ReadWaiter); isWaiter {
		return conn
	}
	if _, isCreator := conn.(N.ReadWaitCreator); isCreator {
		return conn
	}
	if sc, isSyscall := conn.(syscall.Conn); isSyscall {
		return &overlappedSyscallConn{Conn: conn, syscallConn: sc}
	}
	return conn
}

func (c *overlappedTCPConn) CreateReadWaiter() (N.ReadWaiter, bool) {
	return &overlappedReadWaiter{reader: c.TCPConn}, true
}

func (c *overlappedTCPConn) CreateVectorisedReadWaiter() (N.VectorisedReadWaiter, bool) {
	return nil, false
}

func (c *overlappedTCPConn) Upstream() any {
	return c.TCPConn
}

func (c *overlappedTCPConn) ReaderReplaceable() bool {
	return true
}

func (c *overlappedTCPConn) WriterReplaceable() bool {
	return true
}

var (
	_ net.Conn                    = (*overlappedSyscallConn)(nil)
	_ syscall.Conn                = (*overlappedSyscallConn)(nil)
	_ N.ReadWaitCreator           = (*overlappedSyscallConn)(nil)
	_ N.VectorisedReadWaitCreator = (*overlappedSyscallConn)(nil)
	_ common.WithUpstream         = (*overlappedSyscallConn)(nil)
	_ N.ReaderWithUpstream        = (*overlappedSyscallConn)(nil)
	_ N.WriterWithUpstream        = (*overlappedSyscallConn)(nil)
)

type overlappedSyscallConn struct {
	net.Conn
	syscallConn syscall.Conn
}

func (c *overlappedSyscallConn) SyscallConn() (syscall.RawConn, error) {
	return c.syscallConn.SyscallConn()
}

func (c *overlappedSyscallConn) CreateReadWaiter() (N.ReadWaiter, bool) {
	_, isUDP := c.Conn.LocalAddr().(*net.UDPAddr)
	return &overlappedReadWaiter{reader: c.Conn, allowEmpty: isUDP}, true
}

func (c *overlappedSyscallConn) CreateVectorisedReadWaiter() (N.VectorisedReadWaiter, bool) {
	return nil, false
}

func (c *overlappedSyscallConn) Upstream() any {
	return c.Conn
}

func (c *overlappedSyscallConn) ReaderReplaceable() bool {
	return true
}

func (c *overlappedSyscallConn) WriterReplaceable() bool {
	return true
}

var _ N.ReadWaiter = (*overlappedReadWaiter)(nil)

type overlappedReadWaiter struct {
	reader     io.Reader
	allowEmpty bool
	options    N.ReadWaitOptions
	pendingErr error
}

func (w *overlappedReadWaiter) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	w.options = options
	return false
}

func (w *overlappedReadWaiter) WaitReadBuffer() (*buf.Buffer, error) {
	if w.pendingErr != nil {
		err := w.pendingErr
		w.pendingErr = nil
		return nil, err
	}
	buffer := w.options.NewBuffer()
	for range maxConsecutiveEmptyReads {
		n, err := w.reader.Read(buffer.FreeBytes())
		if n > 0 || (w.allowEmpty && err == nil) {
			buffer.Truncate(n)
			w.options.PostReturn(buffer)
			if err != nil {
				w.pendingErr = err
			}
			return buffer, nil
		}
		if err != nil {
			buffer.Release()
			return nil, err
		}
	}
	buffer.Release()
	return nil, io.ErrNoProgress
}

var (
	_ N.NetPacketConn         = (*overlappedUDPConn)(nil)
	_ N.PacketReadWaitCreator = (*overlappedUDPConn)(nil)
	_ common.WithUpstream     = (*overlappedUDPConn)(nil)
	_ N.ReaderWithUpstream    = (*overlappedUDPConn)(nil)
	_ N.WriterWithUpstream    = (*overlappedUDPConn)(nil)
)

// overlappedUDPConn wraps *net.UDPConn so sing's packet copy loop uses Go's
// overlapped WSARecvFrom (ReadFromUDPAddrPort) instead of sing's
// syscallPacketReadWaiter, which performs a zero-byte MSG_PEEK WSARecv plus a
// second Recvfrom call and allocates a Sockaddr per datagram on Windows.
type overlappedUDPConn struct {
	*bufio.ExtendedUDPConn
}

func wrapPacketConn(conn net.PacketConn) net.PacketConn {
	if udpConn, isUDP := conn.(*net.UDPConn); isUDP {
		return &overlappedUDPConn{
			ExtendedUDPConn: &bufio.ExtendedUDPConn{UDPConn: udpConn},
		}
	}
	return conn
}

func (c *overlappedUDPConn) CreateReadWaiter() (N.PacketReadWaiter, bool) {
	return &overlappedPacketReadWaiter{conn: c.UDPConn}, true
}

func (c *overlappedUDPConn) Upstream() any {
	return c.ExtendedUDPConn
}

func (c *overlappedUDPConn) ReaderReplaceable() bool {
	return true
}

func (c *overlappedUDPConn) WriterReplaceable() bool {
	return true
}

var _ N.PacketReadWaiter = (*overlappedPacketReadWaiter)(nil)

type overlappedPacketReadWaiter struct {
	conn    *net.UDPConn
	options N.ReadWaitOptions
}

func (w *overlappedPacketReadWaiter) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	w.options = options
	return false
}

func (w *overlappedPacketReadWaiter) WaitReadPacket() (*buf.Buffer, M.Socksaddr, error) {
	buffer := w.options.NewPacketBuffer()
	n, addr, err := w.conn.ReadFromUDPAddrPort(buffer.FreeBytes())
	if err != nil {
		buffer.Release()
		return nil, M.Socksaddr{}, err
	}
	buffer.Truncate(n)
	w.options.PostReturn(buffer)
	if addr.Addr().IsValid() {
		addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	}
	return buffer, M.SocksaddrFromNetIP(addr).Unwrap(), nil
}

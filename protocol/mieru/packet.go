package mieru

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	singbufio "github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/bufio/deadline"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
)

const (
	mieruStreamReadBufferSize = 64 * 1024
	mieruPacketReadBufferSize = 32 * 1024

	mieruPacketPrefix    = 0x00
	mieruPacketSuffix    = 0xff
	mieruFrameHeaderLen  = 3 // 0x00 + uint16 big-endian frame length
	mieruFrameTrailerLen = 1 // 0xff
	mieruSocks5HeaderLen = 3 // RSV (2 bytes) + FRAG (1 byte)
	mieruMaxFrameLen     = 65535
)

func isUnsupportedDeadlineErr(err error) bool {
	return errors.Is(err, os.ErrInvalid) || errors.Is(err, errors.ErrUnsupported)
}

func deadlineToUnixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	ns := t.UnixNano()
	if ns == 0 {
		return 1
	}
	return ns
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) {
	return f(p)
}

// mieruBufferedConn wraps a TCP underlay net.Conn with a 64 KiB read buffer
// and lazy read-deadline propagation. mieru's StreamUnderlay.readOneSegment
// otherwise performs 3-4 unbuffered io.ReadFull calls (metadata, prefix
// padding, payload, suffix padding) and toggles SetReadDeadline twice per
// segment, causing excessive tiny WSARecv syscalls and timer churn on Windows.
type mieruBufferedConn struct {
	net.Conn
	readConn     net.Conn
	needDeadline bool
	reader       *bufio.Reader

	dead             atomic.Bool
	deadlineUnixNano atomic.Int64
	deadlineMu       sync.Mutex
	reading          bool
	pendingDeadline  time.Time
	appliedDeadline  time.Time
	hasApplied       bool
}

func newMieruBufferedConn(conn net.Conn) net.Conn {
	needDeadline := deadline.NeedAdditionalReadDeadline(conn)
	readConn := conn
	if needDeadline {
		readConn = deadline.NewConn(conn)
	}
	c := &mieruBufferedConn{
		Conn:         conn,
		readConn:     readConn,
		needDeadline: needDeadline,
	}
	c.reader = bufio.NewReaderSize(readerFunc(c.rawRead), mieruStreamReadBufferSize)
	return c
}

func (c *mieruBufferedConn) Read(p []byte) (int, error) {
	if c.dead.Load() {
		return 0, net.ErrClosed
	}
	if dl := c.deadlineUnixNano.Load(); dl != 0 && time.Now().UnixNano() >= dl {
		return 0, os.ErrDeadlineExceeded
	}
	return c.reader.Read(p)
}

func (c *mieruBufferedConn) rawRead(p []byte) (int, error) {
	c.deadlineMu.Lock()
	if c.dead.Load() {
		c.deadlineMu.Unlock()
		return 0, net.ErrClosed
	}
	if dl := c.deadlineUnixNano.Load(); dl != 0 && time.Now().UnixNano() >= dl {
		c.deadlineMu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	if !c.hasApplied || !c.pendingDeadline.Equal(c.appliedDeadline) {
		dl := c.pendingDeadline
		if err := c.readConn.SetReadDeadline(dl); err != nil {
			// Match upstream mieru's common.SetReadTimeout: detours without
			// read-deadline support (ws/grpc/h2/ssh) return os.ErrInvalid /
			// errors.ErrUnsupported. Lazily wrap in deadline.NewConn so future
			// deadlines (such as drainAfterError) still fire cleanly.
			if !isUnsupportedDeadlineErr(err) {
				c.deadlineMu.Unlock()
				return 0, err
			}
			if c.readConn == c.Conn {
				c.readConn = deadline.NewConn(c.Conn)
				c.needDeadline = true
				_ = c.readConn.SetReadDeadline(dl)
				c.appliedDeadline = dl
				c.hasApplied = true
			}
		} else {
			c.appliedDeadline = dl
			c.hasApplied = true
		}
	}
	readConn := c.readConn
	c.reading = true
	c.deadlineMu.Unlock()

	n, err := readConn.Read(p)

	c.deadlineMu.Lock()
	c.reading = false
	c.deadlineMu.Unlock()
	if err != nil && E.IsTimeout(err) {
		// Upstream mieru's stderror.IsTimeout uses direct err.(net.Error)
		// without errors.As; normalize wrapped detour timeout errors.
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func (c *mieruBufferedConn) SetReadDeadline(t time.Time) error {
	expired := !t.IsZero() && !t.After(time.Now())
	c.deadlineMu.Lock()
	if c.dead.Load() {
		c.deadlineMu.Unlock()
		return nil
	}
	c.deadlineUnixNano.Store(deadlineToUnixNano(t))
	c.pendingDeadline = t
	if c.reading || expired {
		err := c.readConn.SetReadDeadline(t)
		if err == nil {
			c.appliedDeadline = t
			c.hasApplied = true
		} else if isUnsupportedDeadlineErr(err) {
			err = nil
		}
		c.deadlineMu.Unlock()
		return err
	}
	c.deadlineMu.Unlock()
	return nil
}

func (c *mieruBufferedConn) SetDeadline(t time.Time) error {
	expired := !t.IsZero() && !t.After(time.Now())
	c.deadlineMu.Lock()
	if expired {
		// Upstream mieru's StreamUnderlay.Close() calls SetDeadline(time.Now())
		// before waiting on session goroutines. Mark the wrapper dead so a
		// racing readOneSegment() cannot clear or re-arm a 60-120s read timeout
		// before t.done closes.
		c.dead.Store(true)
	}
	c.deadlineUnixNano.Store(deadlineToUnixNano(t))
	c.pendingDeadline = t
	var err error
	unsupported := false
	if c.readConn != c.Conn {
		// Avoid forwarding read deadlines to a NeedAdditionalReadDeadline or
		// deadline-less underlay; route reads through deadline.NewConn and
		// write deadlines directly to the underlying connection.
		_ = c.readConn.SetReadDeadline(t)
		err = c.Conn.SetWriteDeadline(t)
		if isUnsupportedDeadlineErr(err) {
			unsupported = true
			err = nil
		}
		if err == nil {
			c.appliedDeadline = t
			c.hasApplied = true
		}
	} else {
		err = c.Conn.SetDeadline(t)
		if err == nil {
			c.appliedDeadline = t
			c.hasApplied = true
		} else if isUnsupportedDeadlineErr(err) {
			unsupported = true
			err = nil
		}
	}
	needClose := expired && (unsupported || c.needDeadline || deadline.NeedAdditionalReadDeadline(c.Conn))
	c.deadlineMu.Unlock()
	if needClose {
		// For detours whose SetDeadline cannot interrupt an in-flight or
		// upcoming Read (ws/grpc/h2/ssh/mieru, or pre-handshake TFO
		// slowOpenConn), close the underlay connection directly so RunEventLoop
		// does not leak even if Close races with readOneSegment.
		_ = c.Conn.Close()
	}
	return err
}

func (c *mieruBufferedConn) Close() error {
	c.dead.Store(true)
	err := c.Conn.Close()
	c.deadlineMu.Lock()
	readConn := c.readConn
	c.deadlineMu.Unlock()
	if readConn != c.Conn {
		// Disarm any pending pipeDeadline timer immediately rather than
		// waiting up to 60s for drainAfterError's timer to expire.
		_ = readConn.SetReadDeadline(time.Time{})
	}
	return err
}

func (c *mieruBufferedConn) Upstream() any {
	return c.Conn
}

// mieruUDPClientPacketConn wraps an outbound UDP underlay net.PacketConn so
// PacketUnderlay's strict `addr.String() != u.serverAddr.String()` check never
// drops valid replies due to IPv4-mapped IPv6 or Socksaddr formatting, and
// transparently NAT-rewrites addresses when multi-IP DNS failover switches to
// an alternate resolved IP.
type mieruUDPClientPacketConn struct {
	net.PacketConn
	readConn     net.PacketConn
	needDeadline bool
	deadlineMu   sync.Mutex
	reading      bool

	expectedUDP *net.UDPAddr
	expectedAP  netip.AddrPort
	actualUDP   *net.UDPAddr
	actualAP    netip.AddrPort
	translate   bool
}

func newMieruUDPClientPacketConn(conn net.PacketConn, expected, actual netip.AddrPort) net.PacketConn {
	expected = netip.AddrPortFrom(expected.Addr().Unmap(), expected.Port())
	actual = netip.AddrPortFrom(actual.Addr().Unmap(), actual.Port())
	needDeadline := deadline.NeedAdditionalReadDeadline(conn)
	readConn := conn
	if needDeadline {
		readConn = deadline.NewPacketConn(singbufio.NewPacketConn(conn))
	}
	return &mieruUDPClientPacketConn{
		PacketConn:   conn,
		readConn:     readConn,
		needDeadline: needDeadline,
		expectedUDP:  net.UDPAddrFromAddrPort(expected),
		expectedAP:   expected,
		actualUDP:    net.UDPAddrFromAddrPort(actual),
		actualAP:     actual,
		translate:    expected != actual,
	}
}

func (c *mieruUDPClientPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.deadlineMu.Lock()
	readConn := c.readConn
	c.reading = true
	c.deadlineMu.Unlock()

	n, addr, err := readConn.ReadFrom(p)

	c.deadlineMu.Lock()
	c.reading = false
	c.deadlineMu.Unlock()
	if err != nil {
		if E.IsTimeout(err) {
			return n, addr, os.ErrDeadlineExceeded
		}
		return n, addr, err
	}
	if addr == nil {
		return n, nil, nil
	}
	sa := M.SocksaddrFromNet(addr).Unwrap()
	if !sa.IsIP() {
		return n, addr, nil
	}
	ap := sa.AddrPort()
	if c.translate && ap == c.actualAP {
		return n, c.expectedUDP, nil
	}
	if ap == c.expectedAP {
		return n, c.expectedUDP, nil
	}
	return n, net.UDPAddrFromAddrPort(ap), nil
}

func (c *mieruUDPClientPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.translate && addr != nil {
		sa := M.SocksaddrFromNet(addr).Unwrap()
		if sa.IsIP() && sa.AddrPort() == c.expectedAP {
			return c.PacketConn.WriteTo(p, c.actualUDP)
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *mieruUDPClientPacketConn) SetReadDeadline(t time.Time) error {
	expired := !t.IsZero() && !t.After(time.Now())
	c.deadlineMu.Lock()
	err := c.readConn.SetReadDeadline(t)
	needClose := false
	if isUnsupportedDeadlineErr(err) {
		if !c.reading && c.readConn == c.PacketConn {
			// Lazily wrap deadline-less UDP detours (e.g., ws/grpc/h2) in
			// deadline.NewPacketConn so PacketUnderlay's 10s readOneSegment
			// timeout fires cleanly and sessionCleanTicker runs while idle.
			c.readConn = deadline.NewPacketConn(singbufio.NewPacketConn(c.PacketConn))
			c.needDeadline = true
			_ = c.readConn.SetReadDeadline(t)
		} else if expired && c.reading {
			needClose = true
		}
		err = nil
	}
	c.deadlineMu.Unlock()
	if needClose {
		_ = c.PacketConn.Close()
	}
	return err
}

func (c *mieruUDPClientPacketConn) SetDeadline(t time.Time) error {
	readErr := c.SetReadDeadline(t)
	writeErr := c.PacketConn.SetWriteDeadline(t)
	if isUnsupportedDeadlineErr(writeErr) {
		writeErr = nil
	}
	if readErr != nil {
		return readErr
	}
	return writeErr
}

func (c *mieruUDPClientPacketConn) Close() error {
	err := c.PacketConn.Close()
	c.deadlineMu.Lock()
	readConn := c.readConn
	c.deadlineMu.Unlock()
	if readConn != c.PacketConn {
		_ = readConn.SetReadDeadline(time.Time{})
	}
	return err
}

func (c *mieruUDPClientPacketConn) Upstream() any {
	return c.PacketConn
}

// mieruPacketConn implements N.NetPacketConn directly over a mieru UDP-over-stream
// session using the PacketOverStreamTunnel + SOCKS5 UDP associate wire format:
//
//	0x00 | uint16_be(frameLen) | 0x00 0x00 0x00 | socks5_addr | payload | 0xff
//
// Pre-declaring FrontHeadroom, RearHeadroom, and ReaderOverhead lets sing's
// CopyPacket loop frame and unframe datagrams in-place with zero payload copies.
// When constructed with earlyReq, the initial SOCKS5 UDP ASSOCIATE request is
// prepended to the first WritePacket (0-RTT) and the server's SOCKS5 reply is
// consumed lazily before the first framed datagram is read.
type mieruPacketConn struct {
	net.Conn
	reader *bufio.Reader

	earlyReq []byte
	writeMu  sync.Mutex
	reqSent  atomic.Bool
	reqErr   error

	readMu   sync.Mutex
	respRead atomic.Bool
	resp     socks5ResponseReader

	// Incremental frame-read state so a transient read timeout (e.g. during
	// inbound UDP sniffing) partway through a frame header or body never
	// discards consumed bytes or corrupts stream framing on retry.
	partialHeader    [mieruFrameHeaderLen]byte
	partialHeaderLen int
	partialBody      []byte
}

var (
	_ N.NetPacketConn  = (*mieruPacketConn)(nil)
	_ N.FrontHeadroom  = (*mieruPacketConn)(nil)
	_ N.RearHeadroom   = (*mieruPacketConn)(nil)
	_ N.ReaderOverhead = (*mieruPacketConn)(nil)
	_ N.EarlyReader    = (*mieruPacketConn)(nil)
	_ N.EarlyWriter    = (*mieruPacketConn)(nil)
)

func newMieruPacketConn(conn net.Conn) *mieruPacketConn {
	return &mieruPacketConn{
		Conn:   conn,
		reader: bufio.NewReaderSize(conn, mieruPacketReadBufferSize),
	}
}

func newMieruEarlyPacketConn(conn net.Conn, earlyReq []byte) *mieruPacketConn {
	return &mieruPacketConn{
		Conn:     conn,
		reader:   bufio.NewReaderSize(conn, mieruPacketReadBufferSize),
		earlyReq: earlyReq,
	}
}

func (c *mieruPacketConn) NeedHandshakeForRead() bool {
	return c.earlyReq != nil && !c.respRead.Load()
}

func (c *mieruPacketConn) NeedHandshakeForWrite() bool {
	return c.earlyReq != nil && !c.reqSent.Load()
}

func (c *mieruPacketConn) FrontHeadroom() int {
	base := mieruFrameHeaderLen + mieruSocks5HeaderLen + M.MaxSocksaddrLength
	if c.earlyReq != nil && !c.reqSent.Load() {
		return len(c.earlyReq) + base
	}
	return base
}

func (c *mieruPacketConn) RearHeadroom() int {
	return mieruFrameTrailerLen
}

func (c *mieruPacketConn) ReaderOverhead() int {
	return mieruSocks5HeaderLen + M.MaxSocksaddrLength + mieruFrameTrailerLen
}

func (c *mieruPacketConn) ensureEarlyResponseRead() error {
	if c.earlyReq == nil || c.respRead.Load() {
		return c.resp.headerErr
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.respRead.Load() {
		return c.resp.headerErr
	}
	if err := c.resp.readFrom(c.reader); err != nil {
		if c.resp.done {
			c.respRead.Store(true)
		}
		return err
	}
	c.respRead.Store(true)
	return nil
}

func (c *mieruPacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	if err = c.ensureEarlyResponseRead(); err != nil {
		return M.Socksaddr{}, err
	}
	for c.partialHeaderLen < mieruFrameHeaderLen {
		var n int
		n, err = c.reader.Read(c.partialHeader[c.partialHeaderLen:])
		c.partialHeaderLen += n
		if c.partialHeaderLen == mieruFrameHeaderLen {
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) && c.partialHeaderLen > 0 {
				return M.Socksaddr{}, io.ErrUnexpectedEOF
			}
			return M.Socksaddr{}, err
		}
	}
	if c.partialHeader[0] != mieruPacketPrefix {
		return M.Socksaddr{}, fmt.Errorf("packet prefix 0x%x is not 0x00", c.partialHeader[0])
	}
	frameLen := int(binary.BigEndian.Uint16(c.partialHeader[1:]))
	totalLen := frameLen + mieruFrameTrailerLen

	if c.partialBody != nil {
		for len(c.partialBody) < totalLen {
			var n int
			n, err = c.reader.Read(c.partialBody[len(c.partialBody):totalLen])
			c.partialBody = c.partialBody[:len(c.partialBody)+n]
			if len(c.partialBody) == totalLen {
				break
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return M.Socksaddr{}, io.ErrUnexpectedEOF
				}
				return M.Socksaddr{}, err
			}
		}
		raw := c.partialBody
		c.partialBody = nil
		c.partialHeaderLen = 0
		if raw[frameLen] != mieruPacketSuffix {
			return M.Socksaddr{}, fmt.Errorf("packet suffix 0x%x is not 0xff", raw[frameLen])
		}
		return copyParsedMieruUDPPayload(buffer, buf.As(raw[:frameLen]))
	}

	if totalLen <= buffer.FreeLen() {
		raw := buffer.FreeBytes()[:totalLen]
		read := 0
		for read < totalLen {
			var n int
			n, err = c.reader.Read(raw[read:])
			read += n
			if read == totalLen {
				break
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return M.Socksaddr{}, io.ErrUnexpectedEOF
				}
				if E.IsTimeout(err) && read > 0 {
					c.partialBody = make([]byte, read, totalLen)
					copy(c.partialBody, raw[:read])
				}
				return M.Socksaddr{}, err
			}
		}
		c.partialHeaderLen = 0
		if raw[frameLen] != mieruPacketSuffix {
			return M.Socksaddr{}, fmt.Errorf("packet suffix 0x%x is not 0xff", raw[frameLen])
		}
		buffer.Truncate(frameLen)
		return parseMieruSocks5UDPHeader(buffer)
	}

	tmp := buf.NewSize(totalLen)
	defer tmp.Release()
	raw := tmp.Extend(totalLen)
	read := 0
	for read < totalLen {
		var n int
		n, err = c.reader.Read(raw[read:])
		read += n
		if read == totalLen {
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return M.Socksaddr{}, io.ErrUnexpectedEOF
			}
			if E.IsTimeout(err) && read > 0 {
				c.partialBody = make([]byte, read, totalLen)
				copy(c.partialBody, raw[:read])
			}
			return M.Socksaddr{}, err
		}
	}
	c.partialHeaderLen = 0
	if raw[frameLen] != mieruPacketSuffix {
		return M.Socksaddr{}, fmt.Errorf("packet suffix 0x%x is not 0xff", raw[frameLen])
	}
	tmp.Truncate(frameLen)
	return copyParsedMieruUDPPayload(buffer, tmp)
}

func copyParsedMieruUDPPayload(dst, src *buf.Buffer) (M.Socksaddr, error) {
	destination, err := parseMieruSocks5UDPHeader(src)
	if err != nil {
		return M.Socksaddr{}, err
	}
	if src.Len() > dst.FreeLen() {
		return M.Socksaddr{}, io.ErrShortBuffer
	}
	if _, err = dst.Write(src.Bytes()); err != nil {
		return M.Socksaddr{}, err
	}
	return destination, nil
}

func parseMieruSocks5UDPHeader(buffer *buf.Buffer) (M.Socksaddr, error) {
	b := buffer.Bytes()
	if len(b) < mieruSocks5HeaderLen+1 {
		return M.Socksaddr{}, fmt.Errorf("packet size %d is too short to hold UDP associate header", len(b))
	}
	if b[0] != 0x00 || b[1] != 0x00 {
		return M.Socksaddr{}, E.New("invalid UDP header")
	}
	if b[2] != 0x00 {
		return M.Socksaddr{}, E.New("UDP fragment is not supported")
	}
	switch b[3] {
	case mieruconstant.Socks5IPv4Address:
		const headerLen = mieruSocks5HeaderLen + 1 + 4 + 2
		if len(b) < headerLen {
			return M.Socksaddr{}, io.ErrUnexpectedEOF
		}
		dest := M.Socksaddr{
			Addr: netip.AddrFrom4([4]byte(b[4:8])),
			Port: binary.BigEndian.Uint16(b[8:10]),
		}
		buffer.Advance(headerLen)
		return dest, nil
	case mieruconstant.Socks5IPv6Address:
		const headerLen = mieruSocks5HeaderLen + 1 + 16 + 2
		if len(b) < headerLen {
			return M.Socksaddr{}, io.ErrUnexpectedEOF
		}
		dest := M.Socksaddr{
			Addr: netip.AddrFrom16([16]byte(b[4:20])).Unmap(),
			Port: binary.BigEndian.Uint16(b[20:22]),
		}
		buffer.Advance(headerLen)
		return dest, nil
	case mieruconstant.Socks5FQDNAddress:
		if len(b) < mieruSocks5HeaderLen+2 {
			return M.Socksaddr{}, io.ErrUnexpectedEOF
		}
		fqdnLen := int(b[4])
		headerLen := mieruSocks5HeaderLen + 2 + fqdnLen + 2
		if len(b) < headerLen {
			return M.Socksaddr{}, io.ErrUnexpectedEOF
		}
		if fqdnLen == 0 {
			return M.Socksaddr{}, E.New("empty socks5 UDP domain name")
		}
		port := binary.BigEndian.Uint16(b[5+fqdnLen : headerLen])
		dest := M.ParseSocksaddrHostPort(string(b[5:5+fqdnLen]), port).Unwrap()
		if !dest.IsValid() {
			return M.Socksaddr{}, E.New("invalid socks5 UDP destination")
		}
		buffer.Advance(headerLen)
		return dest, nil
	default:
		return M.Socksaddr{}, fmt.Errorf("unsupported socks5 UDP address type: %d", b[3])
	}
}

func (c *mieruPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	destination = destination.Unwrap()
	if !destination.IsValid() {
		buffer.Release()
		return E.New("invalid destination")
	}
	if destination.IsDomain() && len(destination.Fqdn) > 255 {
		buffer.Release()
		return fmt.Errorf("destination domain name exceeds 255 bytes")
	}
	socksHeaderLen := mieruSocks5HeaderLen + socks5AddrPortLen(destination)
	frameLen := socksHeaderLen + buffer.Len()
	if frameLen > mieruMaxFrameLen {
		buffer.Release()
		return fmt.Errorf("packet length %d is larger than maximum length %d", frameLen, mieruMaxFrameLen)
	}
	frameFrontLen := mieruFrameHeaderLen + socksHeaderLen

	if c.earlyReq != nil && !c.reqSent.Load() {
		c.writeMu.Lock()
		if !c.reqSent.Load() {
			totalFront := len(c.earlyReq) + frameFrontLen
			buffer = N.ReadWaitOptions{FrontHeadroom: totalFront, RearHeadroom: mieruFrameTrailerLen}.Copy(buffer)
			header := buffer.ExtendHeader(totalFront)
			copy(header, c.earlyReq)
			writeSocks5UDPFrameHeader(header[len(c.earlyReq):], frameLen, destination)
			common.Must(buffer.WriteByte(mieruPacketSuffix))
			_, err := c.Conn.Write(buffer.Bytes())
			buffer.Release()
			c.reqErr = err
			c.reqSent.Store(true)
			c.writeMu.Unlock()
			return err
		}
		earlyErr := c.reqErr
		c.writeMu.Unlock()
		if earlyErr != nil {
			buffer.Release()
			return earlyErr
		}
	} else if c.earlyReq != nil && c.reqErr != nil {
		buffer.Release()
		return c.reqErr
	}

	buffer = N.ReadWaitOptions{FrontHeadroom: frameFrontLen, RearHeadroom: mieruFrameTrailerLen}.Copy(buffer)
	defer buffer.Release()

	writeSocks5UDPFrameHeader(buffer.ExtendHeader(frameFrontLen), frameLen, destination)
	common.Must(buffer.WriteByte(mieruPacketSuffix))
	_, err := c.Conn.Write(buffer.Bytes())
	return err
}

func (c *mieruPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	buffer := buf.With(p)
	destination, err := c.ReadPacket(buffer)
	if err != nil {
		return 0, nil, err
	}
	n = buffer.Len()
	if buffer.Start() > 0 {
		copy(p, buffer.Bytes())
	}
	if destination.IsDomain() {
		addr = destination
	} else {
		addr = destination.UDPAddr()
	}
	return n, addr, nil
}

func (c *mieruPacketConn) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	destination := M.SocksaddrFromNet(addr).Unwrap()
	if !destination.IsValid() {
		return 0, E.New("invalid destination")
	}
	if destination.IsDomain() && len(destination.Fqdn) > 255 {
		return 0, fmt.Errorf("destination domain name exceeds 255 bytes")
	}
	socksHeaderLen := mieruSocks5HeaderLen + socks5AddrPortLen(destination)
	frameLen := socksHeaderLen + len(p)
	if frameLen > mieruMaxFrameLen {
		return 0, fmt.Errorf("packet length %d is larger than maximum length %d", frameLen, mieruMaxFrameLen)
	}
	frontLen := mieruFrameHeaderLen + socksHeaderLen
	if c.earlyReq != nil && !c.reqSent.Load() {
		frontLen += len(c.earlyReq)
	}
	buffer := buf.NewSize(frontLen + len(p) + mieruFrameTrailerLen)
	buffer.Resize(frontLen, 0)
	common.Must1(buffer.Write(p))
	if err = c.WritePacket(buffer, destination); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *mieruPacketConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *mieruPacketConn) ensureEarlyRequestSent() error {
	if c.earlyReq == nil || c.reqSent.Load() {
		return c.reqErr
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.reqSent.Load() {
		return c.reqErr
	}
	_, err := c.Conn.Write(c.earlyReq)
	c.reqErr = err
	c.reqSent.Store(true)
	return err
}

// mieruBoundPacketConn adapts mieruPacketConn to a connected net.Conn / N.ExtendedConn
// for DialContext("udp", destination) while keeping zero-copy headroom support.
type mieruBoundPacketConn struct {
	*mieruPacketConn
	destination M.Socksaddr
}

var (
	_ N.ExtendedConn   = (*mieruBoundPacketConn)(nil)
	_ N.FrontHeadroom  = (*mieruBoundPacketConn)(nil)
	_ N.RearHeadroom   = (*mieruBoundPacketConn)(nil)
	_ N.ReaderOverhead = (*mieruBoundPacketConn)(nil)
	_ N.EarlyReader    = (*mieruBoundPacketConn)(nil)
	_ N.EarlyWriter    = (*mieruBoundPacketConn)(nil)
)

func newMieruBoundPacketConn(conn net.Conn, destination M.Socksaddr) *mieruBoundPacketConn {
	return &mieruBoundPacketConn{
		mieruPacketConn: newMieruPacketConn(conn),
		destination:     destination.Unwrap(),
	}
}

func newMieruEarlyBoundPacketConn(conn net.Conn, earlyReq []byte, destination M.Socksaddr) *mieruBoundPacketConn {
	return &mieruBoundPacketConn{
		mieruPacketConn: newMieruEarlyPacketConn(conn, earlyReq),
		destination:     destination.Unwrap(),
	}
}

func (c *mieruBoundPacketConn) Read(p []byte) (n int, err error) {
	n, _, err = c.mieruPacketConn.ReadFrom(p)
	return
}

func (c *mieruBoundPacketConn) Write(p []byte) (n int, err error) {
	if p == nil && c.NeedHandshakeForWrite() {
		return 0, c.ensureEarlyRequestSent()
	}
	return c.mieruPacketConn.WriteTo(p, c.destination)
}

func (c *mieruBoundPacketConn) ReadBuffer(buffer *buf.Buffer) error {
	_, err := c.mieruPacketConn.ReadPacket(buffer)
	return err
}

func (c *mieruBoundPacketConn) WriteBuffer(buffer *buf.Buffer) error {
	return c.mieruPacketConn.WritePacket(buffer, c.destination)
}

func (c *mieruBoundPacketConn) RemoteAddr() net.Addr {
	return c.destination
}

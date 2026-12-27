package mieru

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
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
	reader *bufio.Reader

	immediateTimeout atomic.Bool
	deadlineMu       sync.Mutex
	reading          bool
	pendingDeadline  time.Time
	appliedDeadline  time.Time
	hasApplied       bool
}

func newMieruBufferedConn(conn net.Conn) net.Conn {
	c := &mieruBufferedConn{Conn: conn}
	c.reader = bufio.NewReaderSize(readerFunc(c.rawRead), mieruStreamReadBufferSize)
	return c
}

func (c *mieruBufferedConn) Read(p []byte) (int, error) {
	if c.immediateTimeout.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.reader.Read(p)
}

func (c *mieruBufferedConn) rawRead(p []byte) (int, error) {
	c.deadlineMu.Lock()
	if !c.hasApplied || !c.pendingDeadline.Equal(c.appliedDeadline) {
		deadline := c.pendingDeadline
		if err := c.Conn.SetReadDeadline(deadline); err != nil {
			c.deadlineMu.Unlock()
			return 0, err
		}
		c.appliedDeadline = deadline
		c.hasApplied = true
	}
	c.reading = true
	c.deadlineMu.Unlock()

	n, err := c.Conn.Read(p)

	c.deadlineMu.Lock()
	c.reading = false
	c.deadlineMu.Unlock()
	return n, err
}

func (c *mieruBufferedConn) SetReadDeadline(t time.Time) error {
	expired := !t.IsZero() && !t.After(time.Now())
	c.deadlineMu.Lock()
	c.immediateTimeout.Store(expired)
	c.pendingDeadline = t
	if c.reading || expired {
		err := c.Conn.SetReadDeadline(t)
		if err == nil {
			c.appliedDeadline = t
			c.hasApplied = true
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
	c.immediateTimeout.Store(expired)
	c.pendingDeadline = t
	err := c.Conn.SetDeadline(t)
	if err == nil {
		c.appliedDeadline = t
		c.hasApplied = true
	}
	c.deadlineMu.Unlock()
	return err
}

func (c *mieruBufferedConn) Upstream() any {
	return c.Conn
}

// mieruPacketConn implements N.NetPacketConn directly over a mieru UDP-over-stream
// session using the PacketOverStreamTunnel + SOCKS5 UDP associate wire format:
//
//	0x00 | uint16_be(frameLen) | 0x00 0x00 0x00 | socks5_addr | payload | 0xff
//
// Pre-declaring FrontHeadroom, RearHeadroom, and ReaderOverhead lets sing's
// CopyPacket loop frame and unframe datagrams in-place with zero payload copies.
type mieruPacketConn struct {
	net.Conn
	reader *bufio.Reader
}

var (
	_ N.NetPacketConn  = (*mieruPacketConn)(nil)
	_ N.FrontHeadroom  = (*mieruPacketConn)(nil)
	_ N.RearHeadroom   = (*mieruPacketConn)(nil)
	_ N.ReaderOverhead = (*mieruPacketConn)(nil)
)

func newMieruPacketConn(conn net.Conn) *mieruPacketConn {
	return &mieruPacketConn{
		Conn:   conn,
		reader: bufio.NewReaderSize(conn, mieruPacketReadBufferSize),
	}
}

func (c *mieruPacketConn) FrontHeadroom() int {
	return mieruFrameHeaderLen + mieruSocks5HeaderLen + M.MaxSocksaddrLength
}

func (c *mieruPacketConn) RearHeadroom() int {
	return mieruFrameTrailerLen
}

func (c *mieruPacketConn) ReaderOverhead() int {
	return mieruSocks5HeaderLen + M.MaxSocksaddrLength + mieruFrameTrailerLen
}

func (c *mieruPacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	var frameHeader [mieruFrameHeaderLen]byte
	if _, err = io.ReadFull(c.reader, frameHeader[:]); err != nil {
		return M.Socksaddr{}, err
	}
	if frameHeader[0] != mieruPacketPrefix {
		return M.Socksaddr{}, fmt.Errorf("packet prefix 0x%x is not 0x00", frameHeader[0])
	}
	frameLen := int(binary.BigEndian.Uint16(frameHeader[1:]))
	totalLen := frameLen + mieruFrameTrailerLen

	if totalLen <= buffer.FreeLen() {
		raw := buffer.FreeBytes()[:totalLen]
		if _, err = io.ReadFull(c.reader, raw); err != nil {
			return M.Socksaddr{}, err
		}
		if raw[frameLen] != mieruPacketSuffix {
			return M.Socksaddr{}, fmt.Errorf("packet suffix 0x%x is not 0xff", raw[frameLen])
		}
		buffer.Truncate(frameLen)
		return parseMieruSocks5UDPHeader(buffer)
	}

	tmp := buf.NewSize(totalLen)
	defer tmp.Release()
	raw := tmp.Extend(totalLen)
	if _, err = io.ReadFull(c.reader, raw); err != nil {
		return M.Socksaddr{}, err
	}
	if raw[frameLen] != mieruPacketSuffix {
		return M.Socksaddr{}, fmt.Errorf("packet suffix 0x%x is not 0xff", raw[frameLen])
	}
	tmp.Truncate(frameLen)
	destination, err = parseMieruSocks5UDPHeader(tmp)
	if err != nil {
		return M.Socksaddr{}, err
	}
	if tmp.Len() > buffer.FreeLen() {
		return M.Socksaddr{}, io.ErrShortBuffer
	}
	if _, err = buffer.Write(tmp.Bytes()); err != nil {
		return M.Socksaddr{}, err
	}
	return destination, nil
}

func parseMieruSocks5UDPHeader(buffer *buf.Buffer) (M.Socksaddr, error) {
	if buffer.Len() < mieruSocks5HeaderLen+1 {
		return M.Socksaddr{}, fmt.Errorf("packet size %d is too short to hold UDP associate header", buffer.Len())
	}
	header := buffer.Bytes()[:mieruSocks5HeaderLen]
	if header[0] != 0x00 || header[1] != 0x00 {
		return M.Socksaddr{}, E.New("invalid UDP header")
	}
	if header[2] != 0x00 {
		return M.Socksaddr{}, E.New("UDP fragment is not supported")
	}
	buffer.Advance(mieruSocks5HeaderLen)
	destination, err := M.SocksaddrSerializer.ReadAddrPort(buffer)
	if err != nil {
		return M.Socksaddr{}, err
	}
	return destination.Unwrap(), nil
}

func (c *mieruPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	destination = destination.Unwrap()
	if !destination.IsValid() {
		buffer.Release()
		return E.New("invalid destination")
	}
	socksHeaderLen := mieruSocks5HeaderLen + M.SocksaddrSerializer.AddrPortLen(destination)
	frameLen := socksHeaderLen + buffer.Len()
	if frameLen > mieruMaxFrameLen {
		buffer.Release()
		return fmt.Errorf("packet length %d is larger than maximum length %d", frameLen, mieruMaxFrameLen)
	}
	frontLen := mieruFrameHeaderLen + socksHeaderLen
	buffer = N.ReadWaitOptions{FrontHeadroom: frontLen, RearHeadroom: mieruFrameTrailerLen}.Copy(buffer)
	defer buffer.Release()

	header := buf.With(buffer.ExtendHeader(frontLen))
	common.Must(
		header.WriteByte(mieruPacketPrefix),
		header.WriteByte(byte(frameLen>>8)),
		header.WriteByte(byte(frameLen)),
		header.WriteZeroN(mieruSocks5HeaderLen),
	)
	if err := M.SocksaddrSerializer.WriteAddrPort(header, destination); err != nil {
		return err
	}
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
	socksHeaderLen := mieruSocks5HeaderLen + M.SocksaddrSerializer.AddrPortLen(destination)
	frameLen := socksHeaderLen + len(p)
	if frameLen > mieruMaxFrameLen {
		return 0, fmt.Errorf("packet length %d is larger than maximum length %d", frameLen, mieruMaxFrameLen)
	}
	frontLen := mieruFrameHeaderLen + socksHeaderLen
	buffer := buf.NewSize(frontLen + len(p) + mieruFrameTrailerLen)
	buffer.Resize(frontLen, 0)
	common.Must1(buffer.Write(p))
	if err = c.WritePacket(buffer, destination); err != nil {
		return 0, err
	}
	return len(p), nil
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
)

func newMieruBoundPacketConn(conn net.Conn, destination M.Socksaddr) *mieruBoundPacketConn {
	return &mieruBoundPacketConn{
		mieruPacketConn: newMieruPacketConn(conn),
		destination:     destination.Unwrap(),
	}
}

func (c *mieruBoundPacketConn) Read(p []byte) (n int, err error) {
	n, _, err = c.mieruPacketConn.ReadFrom(p)
	return
}

func (c *mieruBoundPacketConn) Write(p []byte) (n int, err error) {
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

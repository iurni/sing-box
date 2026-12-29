package mieru

import (
	"context"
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
	"github.com/sagernet/sing/common/bufio/deadline"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
	mierulog "github.com/enfein/mieru/v3/pkg/log"
	mierustderror "github.com/enfein/mieru/v3/pkg/stderror"
)

const defaultHandshakeTimeout = 10 * time.Second

var disableMieruLogOnce sync.Once

// disableMieruLogging suppresses mieru's global package logger, matching what
// github.com/enfein/mieru/v3/apis/{client,server} do in their constructors.
func disableMieruLogging() {
	disableMieruLogOnce.Do(func() {
		mierulog.SetFormatter(&mierulog.NilFormatter{})
	})
}

func translateMieruError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, mierustderror.ErrTimeout) {
		return os.ErrDeadlineExceeded
	}
	return err
}

// mieruSessionConn adapts a mieru *protocol.Session (net.Conn) to sing-box's
// native net.Conn / N.ExtendedConn contract:
//   - preserves persistent SetReadDeadline / SetWriteDeadline across calls
//     (mieru Session clears its internal deadline on every Read/Write)
//   - translates mieru's stderror.ErrTimeout into os.ErrDeadlineExceeded so
//     sing-box sniffing, kickWriteHandshake, and E.IsTimeout work reliably
//   - optionally notifies an onClose hook once for outbound stream ref-counting
type mieruSessionConn struct {
	net.Conn
	readDeadlineMu   sync.Mutex
	readDeadline     time.Time
	hasReadDeadline  atomic.Bool
	writeDeadlineMu  sync.Mutex
	writeDeadline    time.Time
	hasWriteDeadline atomic.Bool
	closeOnce        sync.Once
	onClose          func()
	releaseOutbound  *Outbound
	releaseInst      *muxInstance
	keepOnRelease    atomic.Bool
}

var (
	_ N.ExtendedConn               = (*mieruSessionConn)(nil)
	_ deadline.WithoutReadDeadline = (*mieruSessionConn)(nil)
	_ mierucommon.UserContext      = (*mieruSessionConn)(nil)
)

func newMieruSessionConn(conn net.Conn, onClose func()) *mieruSessionConn {
	return &mieruSessionConn{
		Conn:    conn,
		onClose: onClose,
	}
}

func newOutboundMieruSessionConn(conn net.Conn, out *Outbound, inst *muxInstance) *mieruSessionConn {
	return &mieruSessionConn{
		Conn:            conn,
		releaseOutbound: out,
		releaseInst:     inst,
	}
}

func (c *mieruSessionConn) Read(p []byte) (int, error) {
	if c.hasReadDeadline.Load() {
		c.readDeadlineMu.Lock()
		dl := c.readDeadline
		if !dl.IsZero() && time.Until(dl) <= 0 {
			c.readDeadlineMu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		_ = c.Conn.SetReadDeadline(dl)
		c.readDeadlineMu.Unlock()
	}

	n, err := c.Conn.Read(p)
	if err != nil {
		return n, translateMieruError(err)
	}
	return n, nil
}

func (c *mieruSessionConn) Write(p []byte) (int, error) {
	if c.hasWriteDeadline.Load() {
		c.writeDeadlineMu.Lock()
		dl := c.writeDeadline
		if !dl.IsZero() && time.Until(dl) <= 0 {
			c.writeDeadlineMu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		_ = c.Conn.SetWriteDeadline(dl)
		c.writeDeadlineMu.Unlock()
	}

	n, err := c.Conn.Write(p)
	if err != nil {
		return n, translateMieruError(err)
	}
	return n, nil
}

func (c *mieruSessionConn) ReadBuffer(buffer *buf.Buffer) error {
	n, err := c.Read(buffer.FreeBytes())
	buffer.Truncate(n)
	if n > 0 && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (c *mieruSessionConn) WriteBuffer(buffer *buf.Buffer) error {
	defer buffer.Release()
	_, err := c.Write(buffer.Bytes())
	return err
}

func (c *mieruSessionConn) SetDeadline(t time.Time) error {
	errRead := c.SetReadDeadline(t)
	errWrite := c.SetWriteDeadline(t)
	if errRead != nil {
		return errRead
	}
	return errWrite
}

func (c *mieruSessionConn) SetReadDeadline(t time.Time) error {
	c.readDeadlineMu.Lock()
	c.readDeadline = t
	if !t.IsZero() {
		c.hasReadDeadline.Store(true)
		err := c.Conn.SetReadDeadline(t)
		c.readDeadlineMu.Unlock()
		return err
	}
	err := c.Conn.SetReadDeadline(t)
	if err == nil {
		c.hasReadDeadline.Store(false)
	}
	c.readDeadlineMu.Unlock()
	return err
}

func (c *mieruSessionConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadlineMu.Lock()
	c.writeDeadline = t
	if !t.IsZero() {
		c.hasWriteDeadline.Store(true)
		err := c.Conn.SetWriteDeadline(t)
		c.writeDeadlineMu.Unlock()
		return err
	}
	err := c.Conn.SetWriteDeadline(t)
	if err == nil {
		c.hasWriteDeadline.Store(false)
	}
	c.writeDeadlineMu.Unlock()
	return err
}

func (c *mieruSessionConn) Close() error {
	err := c.Conn.Close()
	if c.releaseOutbound != nil || c.onClose != nil {
		c.closeOnce.Do(func() {
			if c.releaseOutbound != nil {
				c.releaseOutbound.releaseStream(c.releaseInst, c.keepOnRelease.Load())
			}
			if c.onClose != nil {
				c.onClose()
			}
		})
	}
	return err
}

func (c *mieruSessionConn) UserName() string {
	if userCtx, ok := c.Conn.(mierucommon.UserContext); ok {
		return userCtx.UserName()
	}
	return ""
}

func (c *mieruSessionConn) Upstream() any {
	return c.Conn
}

func (c *mieruSessionConn) ReaderReplaceable() bool {
	return false
}

func (c *mieruSessionConn) WriterReplaceable() bool {
	return false
}

// NeedAdditionalReadDeadline reports true because upstream mieru's Session.Read
// snapshots readDeadline once at call entry and cannot be woken by a concurrent
// SetReadDeadline/SetDeadline from another goroutine.
func (c *mieruSessionConn) NeedAdditionalReadDeadline() bool {
	return true
}

func encodeSocks5Request(command byte, destination M.Socksaddr) ([]byte, error) {
	destination = destination.Unwrap()
	if command == mieruconstant.Socks5UDPAssociateCmd && !destination.IsValid() {
		destination = M.SocksaddrFrom(netip.IPv4Unspecified(), 0)
	}
	if !destination.IsValid() {
		return nil, fmt.Errorf("invalid destination address")
	}
	if destination.IsDomain() && len(destination.Fqdn) > 255 {
		return nil, fmt.Errorf("destination domain name exceeds 255 bytes")
	}
	req := make([]byte, 3+socks5AddrPortLen(destination))
	req[0] = mieruconstant.Socks5Version
	req[1] = command
	req[2] = 0x00
	writeSocks5AddrPort(req[3:], destination)
	return req, nil
}

// socks5ResponseReader incrementally reads and validates a SOCKS5 reply so that
// a transient read deadline timeout partway through the header never corrupts
// framing on retry.
type socks5ResponseReader struct {
	buf       [4 + 256 + 2]byte
	have      int
	need      int // 0 until header (and domain length if FQDN) is parsed
	done      bool
	headerErr error
}

func normalizeHandshakeReadErr(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (r *socks5ResponseReader) readFrom(reader io.Reader) error {
	if r.done {
		return r.headerErr
	}
	for {
		// Step 1: read fixed 4-byte header: VER, REP, RSV, ATYP.
		if r.have < 4 {
			n, err := reader.Read(r.buf[r.have:4])
			r.have += n
			if r.have < 4 {
				if err != nil {
					return normalizeHandshakeReadErr(err)
				}
				continue
			}
			if r.buf[0] != mieruconstant.Socks5Version {
				r.done = true
				r.headerErr = fmt.Errorf("invalid socks5 version: %d", r.buf[0])
				return r.headerErr
			}
			switch r.buf[3] {
			case mieruconstant.Socks5IPv4Address:
				r.need = 4 + 4 + 2
			case mieruconstant.Socks5IPv6Address:
				r.need = 4 + 16 + 2
			case mieruconstant.Socks5FQDNAddress:
				r.need = 0 // need 1 more byte for FQDN length
			default:
				r.done = true
				r.headerErr = fmt.Errorf("unrecognized socks5 address type: %d", r.buf[3])
				return r.headerErr
			}
			if err != nil {
				return normalizeHandshakeReadErr(err)
			}
		}

		// Step 2: if ATYP == FQDN, read the 1-byte length prefix.
		if r.need == 0 {
			n, err := reader.Read(r.buf[4:5])
			r.have += n
			if r.have < 5 {
				if err != nil {
					return normalizeHandshakeReadErr(err)
				}
				continue
			}
			r.need = 5 + int(r.buf[4]) + 2
			if err != nil {
				return normalizeHandshakeReadErr(err)
			}
		}

		// Step 3: read remaining address + port bytes.
		if r.have < r.need {
			n, err := reader.Read(r.buf[r.have:r.need])
			r.have += n
			if r.have < r.need {
				if err != nil {
					return normalizeHandshakeReadErr(err)
				}
				continue
			}
		}

		r.done = true
		if reply := r.buf[1]; reply != mieruconstant.Socks5ReplySuccess {
			r.headerErr = fmt.Errorf("server returned socks5 error code %d", reply)
		}
		return r.headerErr
	}
}

func doStandardHandshake(ctx context.Context, conn net.Conn, reqBytes []byte) error {
	return doStandardHandshakeWithTimeout(ctx, conn, reqBytes, defaultHandshakeTimeout)
}

func doStandardHandshakeWithTimeout(ctx context.Context, conn net.Conn, reqBytes []byte, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	armTimer := true
	if ctxDeadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(ctxDeadline)
		if remaining <= 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return context.DeadlineExceeded
		}
		if remaining < timeout {
			if ctx.Done() != nil {
				// Let context.AfterFunc enforce the caller's shorter deadline so
				// expiry deterministically returns context.DeadlineExceeded without
				// a redundant timer racing against ctx cancellation.
				armTimer = false
			} else {
				timeout = remaining
			}
		}
	}
	var timedOut atomic.Bool
	var timer *time.Timer
	timerStopped := true
	if armTimer {
		timer = time.AfterFunc(timeout, func() {
			timedOut.Store(true)
			_ = conn.Close()
		})
		timerStopped = false
		defer func() {
			if !timerStopped {
				timer.Stop()
			}
		}()
	}
	var stopCtx func() bool
	ctxStopped := true
	if ctx.Done() != nil {
		stopCtx = context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
		ctxStopped = false
		defer func() {
			if !ctxStopped {
				stopCtx()
			}
		}()
	}
	if _, err := conn.Write(reqBytes); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if timedOut.Load() {
			return fmt.Errorf("failed to write socks5 connection request to the server: %w", os.ErrDeadlineExceeded)
		}
		return fmt.Errorf("failed to write socks5 connection request to the server: %w", err)
	}
	var resp socks5ResponseReader
	if err := resp.readFrom(conn); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if timedOut.Load() {
			return fmt.Errorf("failed to read socks5 connection response from the server: %w", os.ErrDeadlineExceeded)
		}
		return fmt.Errorf("failed to read socks5 connection response from the server: %w", err)
	}
	if timer != nil {
		timerStopped = true
		if !timer.Stop() {
			_ = conn.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return os.ErrDeadlineExceeded
		}
	}
	if stopCtx != nil {
		ctxStopped = true
		if !stopCtx() {
			_ = conn.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return context.Canceled
		}
	}
	return nil
}

// mieruEarlyConn implements native sing-box 0-RTT early data over a mieru
// session: the SOCKS5 CONNECT request is piggybacked onto the first Write
// (alongside the first payload, which mieru's Session.Write also piggybacks
// onto openSessionRequest when <= 1024 bytes), and the server's SOCKS5 reply
// is consumed lazily on the first Read.
//
// Server-speaks-first protocols never deadlock: ConnectionManager calls
// Write(nil) via N.EarlyWriter after ReadPayloadTimeout, and direct Read calls
// before Write also flush the SOCKS5 request automatically.
type mieruEarlyConn struct {
	*mieruSessionConn
	reqBytes []byte

	writeMu sync.Mutex
	reqSent atomic.Bool
	reqErr  error

	readMu   sync.Mutex
	respRead atomic.Bool
	resp     socks5ResponseReader
}

var (
	_ N.EarlyReader   = (*mieruEarlyConn)(nil)
	_ N.EarlyWriter   = (*mieruEarlyConn)(nil)
	_ N.ExtendedConn  = (*mieruEarlyConn)(nil)
	_ N.FrontHeadroom = (*mieruEarlyConn)(nil)
)

func newMieruEarlyConn(conn *mieruSessionConn, reqBytes []byte) *mieruEarlyConn {
	return &mieruEarlyConn{
		mieruSessionConn: conn,
		reqBytes:         reqBytes,
	}
}

func (c *mieruEarlyConn) NeedHandshakeForRead() bool {
	return !c.respRead.Load()
}

func (c *mieruEarlyConn) NeedHandshakeForWrite() bool {
	return !c.reqSent.Load()
}

func (c *mieruEarlyConn) FrontHeadroom() int {
	if !c.reqSent.Load() {
		return len(c.reqBytes)
	}
	return 0
}

func (c *mieruEarlyConn) ensureRequestSent() error {
	if c.reqSent.Load() {
		return c.reqErr
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.reqSent.Load() {
		return c.reqErr
	}
	_, err := c.mieruSessionConn.Write(c.reqBytes)
	if err != nil {
		err = fmt.Errorf("failed to write socks5 connection request to the server: %w", err)
	}
	c.reqErr = err
	c.reqSent.Store(true)
	return err
}

func (c *mieruEarlyConn) Write(p []byte) (int, error) {
	if c.reqSent.Load() {
		if c.reqErr != nil {
			return 0, c.reqErr
		}
		return c.mieruSessionConn.Write(p)
	}
	c.writeMu.Lock()
	if c.reqSent.Load() {
		err := c.reqErr
		c.writeMu.Unlock()
		if err != nil {
			return 0, err
		}
		return c.mieruSessionConn.Write(p)
	}
	var payload []byte
	var owned *buf.Buffer
	if len(p) == 0 {
		payload = c.reqBytes
	} else {
		owned = buf.NewSize(len(c.reqBytes) + len(p))
		common.Must1(owned.Write(c.reqBytes))
		common.Must1(owned.Write(p))
		payload = owned.Bytes()
	}
	_, err := c.mieruSessionConn.Write(payload)
	if owned != nil {
		owned.Release()
	}
	if err != nil {
		err = fmt.Errorf("failed to write socks5 connection request to the server: %w", err)
	}
	c.reqErr = err
	c.reqSent.Store(true)
	c.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *mieruEarlyConn) WriteBuffer(buffer *buf.Buffer) error {
	if c.reqSent.Load() {
		if c.reqErr != nil {
			buffer.Release()
			return c.reqErr
		}
		return c.mieruSessionConn.WriteBuffer(buffer)
	}
	c.writeMu.Lock()
	if c.reqSent.Load() {
		err := c.reqErr
		c.writeMu.Unlock()
		if err != nil {
			buffer.Release()
			return err
		}
		return c.mieruSessionConn.WriteBuffer(buffer)
	}
	buffer = N.ReadWaitOptions{FrontHeadroom: len(c.reqBytes)}.Copy(buffer)
	copy(buffer.ExtendHeader(len(c.reqBytes)), c.reqBytes)
	err := c.mieruSessionConn.WriteBuffer(buffer)
	if err != nil {
		err = fmt.Errorf("failed to write socks5 connection request to the server: %w", err)
	}
	c.reqErr = err
	c.reqSent.Store(true)
	c.writeMu.Unlock()
	return err
}

func (c *mieruEarlyConn) ensureResponseRead() error {
	if c.respRead.Load() {
		return c.resp.headerErr
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.respRead.Load() {
		return c.resp.headerErr
	}
	if err := c.ensureRequestSent(); err != nil {
		return err
	}
	if err := c.resp.readFrom(c.mieruSessionConn); err != nil {
		if c.resp.done {
			c.respRead.Store(true)
		}
		return err
	}
	c.respRead.Store(true)
	return nil
}

func (c *mieruEarlyConn) Read(p []byte) (int, error) {
	if err := c.ensureResponseRead(); err != nil {
		return 0, err
	}
	return c.mieruSessionConn.Read(p)
}

func (c *mieruEarlyConn) ReadBuffer(buffer *buf.Buffer) error {
	if err := c.ensureResponseRead(); err != nil {
		return err
	}
	return c.mieruSessionConn.ReadBuffer(buffer)
}

func (c *mieruEarlyConn) Upstream() any {
	return c.mieruSessionConn
}

func (c *mieruEarlyConn) ReaderReplaceable() bool {
	return c.respRead.Load() && c.resp.headerErr == nil
}

func (c *mieruEarlyConn) WriterReplaceable() bool {
	return c.reqSent.Load() && c.reqErr == nil
}

// writeSocks5SuccessResponse writes a minimal SOCKS5 success reply (0.0.0.0:0)
// to an inbound mieru session in a single Write call.
func writeSocks5SuccessResponse(w io.Writer) error {
	var resp [10]byte
	resp[0] = mieruconstant.Socks5Version
	resp[1] = mieruconstant.Socks5ReplySuccess
	resp[2] = 0x00
	resp[3] = mieruconstant.Socks5IPv4Address
	// IPv4 0.0.0.0 and port 0 are already zero-initialized.
	_, err := w.Write(resp[:])
	return err
}

// readSocks5AddrPort strictly parses a SOCKS5 address+port from r given an
// already-read address type, always consuming the 2-byte port on FQDN addresses
// and rejecting empty domains.
func readSocks5AddrPortWithATYP(r io.Reader, atyp byte) (M.Socksaddr, error) {
	switch atyp {
	case mieruconstant.Socks5IPv4Address:
		var b [6]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return M.Socksaddr{}, err
		}
		return M.Socksaddr{
			Addr: netip.AddrFrom4([4]byte(b[:4])),
			Port: binary.BigEndian.Uint16(b[4:6]),
		}, nil
	case mieruconstant.Socks5IPv6Address:
		var b [18]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return M.Socksaddr{}, err
		}
		return M.Socksaddr{
			Addr: netip.AddrFrom16([16]byte(b[:16])).Unmap(),
			Port: binary.BigEndian.Uint16(b[16:18]),
		}, nil
	case mieruconstant.Socks5FQDNAddress:
		var lenBuf [1]byte
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return M.Socksaddr{}, err
		}
		fqdnLen := int(lenBuf[0])
		var b [257]byte
		if _, err := io.ReadFull(r, b[:fqdnLen+2]); err != nil {
			return M.Socksaddr{}, err
		}
		if fqdnLen == 0 {
			return M.Socksaddr{}, errors.New("empty socks5 domain name")
		}
		port := binary.BigEndian.Uint16(b[fqdnLen : fqdnLen+2])
		dest := M.ParseSocksaddrHostPort(string(b[:fqdnLen]), port).Unwrap()
		if !dest.IsValid() {
			return M.Socksaddr{}, errors.New("invalid socks5 destination")
		}
		return dest, nil
	default:
		return M.Socksaddr{}, fmt.Errorf("unsupported socks5 address type: %d", atyp)
	}
}

// readSocks5Request reads a SOCKS5 CONNECT or UDP ASSOCIATE request from an
// inbound mieru session and returns the command and unwrapped destination.
func readSocks5Request(r io.Reader) (command byte, destination M.Socksaddr, err error) {
	var header [4]byte
	var n int
	if n, err = io.ReadFull(r, header[:]); err != nil {
		if n > 0 && header[0] != mieruconstant.Socks5Version {
			return 0, M.Socksaddr{}, fmt.Errorf("invalid socks5 version: %d", header[0])
		}
		return 0, M.Socksaddr{}, err
	}
	if header[0] != mieruconstant.Socks5Version {
		return 0, M.Socksaddr{}, fmt.Errorf("invalid socks5 version: %d", header[0])
	}
	command = header[1]
	destination, err = readSocks5AddrPortWithATYP(r, header[3])
	if err != nil {
		return 0, M.Socksaddr{}, err
	}
	return command, destination, nil
}

func socks5AddrPortLen(destination M.Socksaddr) int {
	if destination.IsIPv4() {
		return 1 + 4 + 2
	}
	if destination.IsIPv6() {
		return 1 + 16 + 2
	}
	return 1 + 1 + len(destination.Fqdn) + 2
}

func writeSocks5AddrPort(dst []byte, destination M.Socksaddr) {
	if destination.IsIPv4() {
		dst[0] = mieruconstant.Socks5IPv4Address
		a4 := destination.Addr.As4()
		copy(dst[1:5], a4[:])
		binary.BigEndian.PutUint16(dst[5:7], destination.Port)
		return
	}
	if destination.IsIPv6() {
		dst[0] = mieruconstant.Socks5IPv6Address
		a16 := destination.Addr.As16()
		copy(dst[1:17], a16[:])
		binary.BigEndian.PutUint16(dst[17:19], destination.Port)
		return
	}
	dst[0] = mieruconstant.Socks5FQDNAddress
	dst[1] = byte(len(destination.Fqdn))
	copy(dst[2:2+len(destination.Fqdn)], destination.Fqdn)
	binary.BigEndian.PutUint16(dst[2+len(destination.Fqdn):4+len(destination.Fqdn)], destination.Port)
}

// writeSocks5UDPFrameHeader encodes the 3-byte mieru UDP frame header, 3-byte
// SOCKS5 UDP header, and destination address+port directly into dst without
// heap allocations.
func writeSocks5UDPFrameHeader(dst []byte, frameLen int, destination M.Socksaddr) {
	dst[0] = mieruPacketPrefix
	binary.BigEndian.PutUint16(dst[1:3], uint16(frameLen))
	dst[3] = 0x00
	dst[4] = 0x00
	dst[5] = 0x00
	if destination.IsIPv4() {
		dst[6] = mieruconstant.Socks5IPv4Address
		a4 := destination.Addr.As4()
		copy(dst[7:11], a4[:])
		binary.BigEndian.PutUint16(dst[11:13], destination.Port)
		return
	}
	if destination.IsIPv6() {
		dst[6] = mieruconstant.Socks5IPv6Address
		a16 := destination.Addr.As16()
		copy(dst[7:23], a16[:])
		binary.BigEndian.PutUint16(dst[23:25], destination.Port)
		return
	}
	dst[6] = mieruconstant.Socks5FQDNAddress
	dst[7] = byte(len(destination.Fqdn))
	copy(dst[8:8+len(destination.Fqdn)], destination.Fqdn)
	binary.BigEndian.PutUint16(dst[8+len(destination.Fqdn):10+len(destination.Fqdn)], destination.Port)
}

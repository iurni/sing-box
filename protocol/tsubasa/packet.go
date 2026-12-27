package tsubasa

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/third_party/tsubasa/relay"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// nopPacketIO satisfies relay.PacketIO and relay.ReadWaker for streams-only
// proxy clients that do not carry raw TUN IP packets.
type nopPacketIO struct {
	once   sync.Once
	closed chan struct{}
}

func newNopPacketIO() *nopPacketIO {
	return &nopPacketIO{closed: make(chan struct{})}
}

func (n *nopPacketIO) ReadPacket() ([]byte, error) {
	<-n.closed
	return nil, relay.ErrNoPacket
}

func (n *nopPacketIO) WritePacket([]byte) error {
	return nil
}

func (n *nopPacketIO) WakeRead() {
	n.once.Do(func() { close(n.closed) })
}

func (n *nopPacketIO) Close() error {
	n.WakeRead()
	return nil
}

var (
	_ relay.PacketIO  = (*nopPacketIO)(nil)
	_ relay.ReadWaker = (*nopPacketIO)(nil)
)

// streamConn wraps a tsubasa TCP stream so LocalAddr/RemoteAddr return valid
// network addresses for SOCKS5/HTTP inbounds instead of synthetic stream labels,
// while preserving half-close via CloseWrite.
type streamConn struct {
	net.Conn
	remoteAddr net.Addr
}

var _ N.WriteCloser = (*streamConn)(nil)

func newStreamConn(conn net.Conn, remote M.Socksaddr) *streamConn {
	var remoteAddr net.Addr = &net.TCPAddr{IP: net.IPv4zero}
	if remote.IsValid() {
		if remote.IsDomain() {
			remoteAddr = remote
		} else {
			remoteAddr = remote.TCPAddr()
		}
	}
	return &streamConn{
		Conn:       conn,
		remoteAddr: remoteAddr,
	}
}

func (c *streamConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4zero}
}

func (c *streamConn) RemoteAddr() net.Addr {
	return c.remoteAddr
}

func (c *streamConn) CloseWrite() error {
	if cw, ok := c.Conn.(N.WriteCloser); ok {
		return cw.CloseWrite()
	}
	return nil
}

// boundDatagramConn adapts a single relay.DatagramFlow to net.Conn and
// N.ExtendedConn for DialContext(ctx, "udp", destination).
type boundDatagramConn struct {
	flow        relay.DatagramFlow
	destination M.Socksaddr
}

var (
	_ N.ExtendedConn = (*boundDatagramConn)(nil)
)

func newBoundDatagramConn(flow relay.DatagramFlow, destination M.Socksaddr) *boundDatagramConn {
	return &boundDatagramConn{
		flow:        flow,
		destination: destination.Unwrap(),
	}
}

func (c *boundDatagramConn) Read(p []byte) (int, error) {
	pkt, err := c.flow.ReadDatagram()
	if err != nil {
		return 0, err
	}
	if len(pkt) > len(p) {
		copy(p, pkt)
		return len(p), io.ErrShortBuffer
	}
	return copy(p, pkt), nil
}

func (c *boundDatagramConn) Write(p []byte) (int, error) {
	err := c.flow.SendDatagram(p)
	if errors.Is(err, relay.ErrDatagramTooLarge) {
		return len(p), nil
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *boundDatagramConn) ReadBuffer(buffer *buf.Buffer) error {
	pkt, err := c.flow.ReadDatagram()
	if err != nil {
		return err
	}
	if len(pkt) > buffer.FreeLen() {
		return io.ErrShortBuffer
	}
	_, err = buffer.Write(pkt)
	return err
}

func (c *boundDatagramConn) WriteBuffer(buffer *buf.Buffer) error {
	defer buffer.Release()
	err := c.flow.SendDatagram(buffer.Bytes())
	if errors.Is(err, relay.ErrDatagramTooLarge) {
		return nil
	}
	return err
}

func (c *boundDatagramConn) Close() error {
	return c.flow.Close()
}

func (c *boundDatagramConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero}
}

func (c *boundDatagramConn) RemoteAddr() net.Addr {
	if c.destination.IsDomain() {
		return c.destination
	}
	return c.destination.UDPAddr()
}

func (c *boundDatagramConn) SetDeadline(t time.Time) error {
	return c.flow.SetReadDeadline(t)
}

func (c *boundDatagramConn) SetReadDeadline(t time.Time) error {
	return c.flow.SetReadDeadline(t)
}

func (c *boundDatagramConn) SetWriteDeadline(time.Time) error {
	return nil
}

// inboundPacketConn adapts a server-side relay.DatagramFlow targeting one
// fixed destination to N.PacketConn for router.RoutePacketConnectionEx.
type inboundPacketConn struct {
	flow        relay.DatagramFlow
	destination M.Socksaddr
}

var _ N.PacketConn = (*inboundPacketConn)(nil)

func newInboundPacketConn(flow relay.DatagramFlow, destination M.Socksaddr) *inboundPacketConn {
	return &inboundPacketConn{
		flow:        flow,
		destination: destination.Unwrap(),
	}
}

func (c *inboundPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	pkt, err := c.flow.ReadDatagram()
	if err != nil {
		return M.Socksaddr{}, err
	}
	if len(pkt) > buffer.FreeLen() {
		return M.Socksaddr{}, io.ErrShortBuffer
	}
	if _, err = buffer.Write(pkt); err != nil {
		return M.Socksaddr{}, err
	}
	return c.destination, nil
}

func (c *inboundPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	err := c.flow.SendDatagram(buffer.Bytes())
	if errors.Is(err, relay.ErrDatagramTooLarge) {
		return nil
	}
	return err
}

func (c *inboundPacketConn) Close() error {
	return c.flow.Close()
}

func (c *inboundPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero}
}

func (c *inboundPacketConn) SetDeadline(t time.Time) error {
	return c.flow.SetReadDeadline(t)
}

func (c *inboundPacketConn) SetReadDeadline(t time.Time) error {
	return c.flow.SetReadDeadline(t)
}

func (c *inboundPacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

// outboundPacketConn multiplexes multi-destination UDP datagrams over
// per-destination relay.DatagramFlow streams for Outbound.ListenPacket.
type outboundPacketConn struct {
	client     *relay.Client
	udpTimeout time.Duration
	onClose    func()

	recvCh chan receivedDatagram
	closed chan struct{}

	mu           sync.Mutex
	isClosed     bool
	flows        map[M.Socksaddr]*udpFlowEntry
	readDeadline time.Time
	deadlineWake chan struct{}
}

type receivedDatagram struct {
	buffer *buf.Buffer
	source M.Socksaddr
}

type udpFlowEntry struct {
	flow     relay.DatagramFlow
	lastUsed atomic.Int64
}

var _ N.NetPacketConn = (*outboundPacketConn)(nil)

func newOutboundPacketConn(client *relay.Client, udpTimeout time.Duration, onClose func()) *outboundPacketConn {
	if udpTimeout <= 0 {
		udpTimeout = defaultUDPTimeout
	}
	return &outboundPacketConn{
		client:       client,
		udpTimeout:   udpTimeout,
		onClose:      onClose,
		recvCh:       make(chan receivedDatagram, udpRecvQueueSize),
		closed:       make(chan struct{}),
		flows:        make(map[M.Socksaddr]*udpFlowEntry),
		deadlineWake: make(chan struct{}),
	}
}

func (c *outboundPacketConn) getOrOpenFlow(destination M.Socksaddr) (*udpFlowEntry, error) {
	now := time.Now().UnixNano()
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return nil, net.ErrClosed
	}
	if entry, ok := c.flows[destination]; ok {
		entry.lastUsed.Store(now)
		c.mu.Unlock()
		return entry, nil
	}
	if len(c.flows) >= maxUDPTargets {
		c.evictOldestLocked()
	}
	c.mu.Unlock()

	flow, err := c.client.OpenUDP(destination.String())
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		_ = flow.Close()
		return nil, net.ErrClosed
	}
	if existing, ok := c.flows[destination]; ok {
		existing.lastUsed.Store(now)
		c.mu.Unlock()
		_ = flow.Close()
		return existing, nil
	}
	if len(c.flows) >= maxUDPTargets {
		c.evictOldestLocked()
	}
	entry := &udpFlowEntry{flow: flow}
	entry.lastUsed.Store(now)
	c.flows[destination] = entry
	c.mu.Unlock()

	go c.readFlowLoop(destination, entry)
	return entry, nil
}

func (c *outboundPacketConn) evictOldestLocked() {
	var oldestKey M.Socksaddr
	var oldestEntry *udpFlowEntry
	var oldestTime int64
	for k, e := range c.flows {
		ts := e.lastUsed.Load()
		if oldestEntry == nil || ts < oldestTime {
			oldestKey = k
			oldestEntry = e
			oldestTime = ts
		}
	}
	if oldestEntry != nil {
		delete(c.flows, oldestKey)
		_ = oldestEntry.flow.Close()
	}
}

func (c *outboundPacketConn) removeFlow(destination M.Socksaddr, entry *udpFlowEntry) {
	c.mu.Lock()
	if c.flows[destination] == entry {
		delete(c.flows, destination)
	}
	c.mu.Unlock()
	_ = entry.flow.Close()
}

func (c *outboundPacketConn) readFlowLoop(destination M.Socksaddr, entry *udpFlowEntry) {
	defer c.removeFlow(destination, entry)
	for {
		if c.udpTimeout > 0 {
			_ = entry.flow.SetReadDeadline(time.Now().Add(c.udpTimeout))
		}
		pkt, err := entry.flow.ReadDatagram()
		if err != nil {
			return
		}
		entry.lastUsed.Store(time.Now().UnixNano())
		b := buf.NewSize(len(pkt))
		_, _ = b.Write(pkt)
		select {
		case c.recvCh <- receivedDatagram{buffer: b, source: destination}:
		case <-c.closed:
			b.Release()
			return
		default:
			b.Release()
			// Drop on full queue to avoid blocking the session receive loop.
		}
	}
}

func (c *outboundPacketConn) nextDatagram() (receivedDatagram, error) {
	for {
		c.mu.Lock()
		if c.isClosed {
			c.mu.Unlock()
			return receivedDatagram{}, net.ErrClosed
		}
		deadline := c.readDeadline
		wake := c.deadlineWake
		c.mu.Unlock()

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !deadline.IsZero() {
			wait := time.Until(deadline)
			if wait <= 0 {
				return receivedDatagram{}, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}

		select {
		case pkt := <-c.recvCh:
			if timer != nil {
				timer.Stop()
			}
			return pkt, nil
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return receivedDatagram{}, net.ErrClosed
		case <-timerCh:
			return receivedDatagram{}, os.ErrDeadlineExceeded
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *outboundPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	pkt, err := c.nextDatagram()
	if err != nil {
		return M.Socksaddr{}, err
	}
	defer pkt.buffer.Release()
	payload := pkt.buffer.Bytes()
	if len(payload) > buffer.FreeLen() {
		return M.Socksaddr{}, io.ErrShortBuffer
	}
	if _, err = buffer.Write(payload); err != nil {
		return M.Socksaddr{}, err
	}
	return pkt.source, nil
}

func (c *outboundPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	defer buffer.Release()
	destination = destination.Unwrap()
	if !destination.IsValid() {
		return E.New("invalid destination")
	}
	entry, err := c.getOrOpenFlow(destination)
	if err != nil {
		return err
	}
	err = entry.flow.SendDatagram(buffer.Bytes())
	if errors.Is(err, relay.ErrDatagramTooLarge) {
		return nil
	}
	if err != nil {
		c.removeFlow(destination, entry)
		return err
	}
	return nil
}

func (c *outboundPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	pkt, err := c.nextDatagram()
	if err != nil {
		return 0, nil, err
	}
	defer pkt.buffer.Release()
	var from net.Addr
	if pkt.source.IsDomain() {
		from = pkt.source
	} else {
		from = pkt.source.UDPAddr()
	}
	payload := pkt.buffer.Bytes()
	if len(payload) > len(p) {
		copy(p, payload)
		return len(p), from, io.ErrShortBuffer
	}
	return copy(p, payload), from, nil
}

func (c *outboundPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	destination := M.SocksaddrFromNet(addr).Unwrap()
	if !destination.IsValid() {
		return 0, E.New("invalid destination")
	}
	entry, err := c.getOrOpenFlow(destination)
	if err != nil {
		return 0, err
	}
	err = entry.flow.SendDatagram(p)
	if errors.Is(err, relay.ErrDatagramTooLarge) {
		return len(p), nil
	}
	if err != nil {
		c.removeFlow(destination, entry)
		return 0, err
	}
	return len(p), nil
}

func (c *outboundPacketConn) Close() error {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return nil
	}
	c.isClosed = true
	close(c.closed)
	flows := make([]*udpFlowEntry, 0, len(c.flows))
	for _, entry := range c.flows {
		flows = append(flows, entry)
	}
	clear(c.flows)
	c.mu.Unlock()
	for _, entry := range flows {
		_ = entry.flow.Close()
	}
	if c.onClose != nil {
		c.onClose()
	}
	for {
		select {
		case pkt := <-c.recvCh:
			if pkt.buffer != nil {
				pkt.buffer.Release()
			}
		default:
			return nil
		}
	}
}

func (c *outboundPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero}
}

func (c *outboundPacketConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *outboundPacketConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	close(c.deadlineWake)
	c.deadlineWake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *outboundPacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

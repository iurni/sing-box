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

var (
	zeroTCPAddr = &net.TCPAddr{IP: net.IPv4zero}
	zeroUDPAddr = &net.UDPAddr{IP: net.IPv4zero}
)

// streamConn wraps a tsubasa TCP stream so LocalAddr/RemoteAddr return valid
// network addresses for SOCKS5/HTTP inbounds instead of synthetic stream labels,
// while preserving half-close via CloseWrite.
type streamConn struct {
	net.Conn
	remoteAddr net.Addr
	closeOnce  sync.Once
	onClose    func()
}

var (
	_ N.ExtendedConn = (*streamConn)(nil)
	_ N.WriteCloser  = (*streamConn)(nil)
)

func newStreamConn(conn net.Conn, remote M.Socksaddr, onClose func()) *streamConn {
	var remoteAddr net.Addr = zeroTCPAddr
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
		onClose:    onClose,
	}
}

func (c *streamConn) ReadBuffer(buffer *buf.Buffer) error {
	n, err := c.Conn.Read(buffer.FreeBytes())
	if n > 0 {
		buffer.Extend(n)
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
	return err
}

func (c *streamConn) WriteBuffer(buffer *buf.Buffer) error {
	defer buffer.Release()
	_, err := c.Conn.Write(buffer.Bytes())
	return err
}

func (c *streamConn) LocalAddr() net.Addr {
	return zeroTCPAddr
}

func (c *streamConn) RemoteAddr() net.Addr {
	return c.remoteAddr
}

func (c *streamConn) Close() error {
	err := c.Conn.Close()
	if c.onClose != nil {
		c.closeOnce.Do(c.onClose)
	}
	return err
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
	closeOnce   sync.Once
	onClose     func()
}

var (
	_ N.ExtendedConn = (*boundDatagramConn)(nil)
)

func newBoundDatagramConn(flow relay.DatagramFlow, destination M.Socksaddr, onClose func()) *boundDatagramConn {
	return &boundDatagramConn{
		flow:        flow,
		destination: destination.Unwrap(),
		onClose:     onClose,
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
	err := c.flow.Close()
	if c.onClose != nil {
		c.closeOnce.Do(c.onClose)
	}
	return err
}

func (c *boundDatagramConn) LocalAddr() net.Addr {
	return zeroUDPAddr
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
	return zeroUDPAddr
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

	recvCh     chan receivedDatagram
	closed     chan struct{}
	closedFlag atomic.Bool
	flowWG     sync.WaitGroup

	mu       sync.RWMutex
	isClosed bool
	flows    map[M.Socksaddr]*udpFlowEntry

	deadlineMu   sync.Mutex
	readDeadline time.Time
	hasDeadline  atomic.Bool
	deadlineWake chan struct{}
}

type receivedDatagram struct {
	payload []byte
	source  M.Socksaddr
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
	c.mu.RLock()
	if c.isClosed {
		c.mu.RUnlock()
		return nil, net.ErrClosed
	}
	if entry, ok := c.flows[destination]; ok {
		entry.lastUsed.Store(now)
		c.mu.RUnlock()
		return entry, nil
	}
	c.mu.RUnlock()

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
	c.flowWG.Add(1)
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
	defer c.flowWG.Done()
	defer c.removeFlow(destination, entry)
	if c.udpTimeout > 0 {
		_ = entry.flow.SetReadDeadline(time.Now().Add(c.udpTimeout))
	}
	for {
		select {
		case <-c.closed:
			return
		default:
		}
		pkt, err := entry.flow.ReadDatagram()
		if err != nil {
			if c.udpTimeout > 0 && errors.Is(err, os.ErrDeadlineExceeded) {
				now := time.Now()
				lastNS := entry.lastUsed.Load()
				idle := now.Sub(time.Unix(0, lastNS))
				if idle < 0 {
					entry.lastUsed.CompareAndSwap(lastNS, now.UnixNano())
					idle = 0
				}
				if idle < c.udpTimeout {
					_ = entry.flow.SetReadDeadline(now.Add(c.udpTimeout - idle))
					continue
				}
			}
			return
		}
		select {
		case <-c.closed:
			return
		default:
		}
		entry.lastUsed.Store(time.Now().UnixNano())
		select {
		case <-c.closed:
			return
		case c.recvCh <- receivedDatagram{payload: pkt, source: destination}:
		default:
			// Drop on full queue to avoid blocking the session receive loop.
		}
	}
}

var udpDeadlineTimerPool = sync.Pool{
	New: func() any {
		t := time.NewTimer(time.Hour)
		t.Stop()
		return t
	},
}

func acquireUDPDeadlineTimer(d time.Duration) *time.Timer {
	t := udpDeadlineTimerPool.Get().(*time.Timer)
	t.Reset(d)
	return t
}

func releaseUDPDeadlineTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	udpDeadlineTimerPool.Put(t)
}

func (c *outboundPacketConn) nextDatagram() (receivedDatagram, error) {
	for {
		if c.closedFlag.Load() {
			return receivedDatagram{}, net.ErrClosed
		}
		if !c.hasDeadline.Load() {
			select {
			case pkt := <-c.recvCh:
				return pkt, nil
			default:
			}
		}

		c.deadlineMu.Lock()
		deadline := c.readDeadline
		wake := c.deadlineWake
		c.deadlineMu.Unlock()

		if c.closedFlag.Load() {
			return receivedDatagram{}, net.ErrClosed
		}

		var wait time.Duration
		if !deadline.IsZero() {
			wait = time.Until(deadline)
			if wait <= 0 {
				return receivedDatagram{}, os.ErrDeadlineExceeded
			}
		}

		select {
		case pkt := <-c.recvCh:
			return pkt, nil
		default:
		}

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !deadline.IsZero() {
			timer = acquireUDPDeadlineTimer(wait)
			timerCh = timer.C
		}

		select {
		case pkt := <-c.recvCh:
			if timer != nil {
				releaseUDPDeadlineTimer(timer)
			}
			return pkt, nil
		case <-c.closed:
			if timer != nil {
				releaseUDPDeadlineTimer(timer)
			}
			return receivedDatagram{}, net.ErrClosed
		case <-timerCh:
			if timer != nil {
				releaseUDPDeadlineTimer(timer)
			}
			return receivedDatagram{}, os.ErrDeadlineExceeded
		case <-wake:
			if timer != nil {
				releaseUDPDeadlineTimer(timer)
			}
		}
	}
}

func (c *outboundPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	pkt, err := c.nextDatagram()
	if err != nil {
		return M.Socksaddr{}, err
	}
	if len(pkt.payload) > buffer.FreeLen() {
		return M.Socksaddr{}, io.ErrShortBuffer
	}
	if _, err = buffer.Write(pkt.payload); err != nil {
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
	var from net.Addr
	if pkt.source.IsDomain() {
		from = pkt.source
	} else {
		from = pkt.source.UDPAddr()
	}
	if len(pkt.payload) > len(p) {
		copy(p, pkt.payload)
		return len(p), from, io.ErrShortBuffer
	}
	return copy(p, pkt.payload), from, nil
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
	c.closedFlag.Store(true)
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
	c.flowWG.Wait()
	for {
		select {
		case <-c.recvCh:
		default:
			if c.onClose != nil {
				c.onClose()
			}
			return nil
		}
	}
}

func (c *outboundPacketConn) LocalAddr() net.Addr {
	return zeroUDPAddr
}

func (c *outboundPacketConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *outboundPacketConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.readDeadline = t
	c.hasDeadline.Store(!t.IsZero())
	close(c.deadlineWake)
	c.deadlineWake = make(chan struct{})
	c.deadlineMu.Unlock()
	return nil
}

func (c *outboundPacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

const maxWireDatagramSize = 65536

type wireReadResult struct {
	buf []byte
	n   int
	err error
}

// deadlineWireConn adapts a detour net.Conn whose underlying transport cannot
// safely interrupt blocked Reads via SetReadDeadline (for example VLESS/VMess/
// Trojan/Mieru/UoT/WS/gRPC/H2 packet connections). A single persistent reader
// goroutine reuses two datagram buffers so SetReadDeadline wakes blocked Reads
// immediately without touching inner framing or spawning per-packet goroutines.
type deadlineWireConn struct {
	net.Conn

	startOnce sync.Once
	free      chan []byte
	ready     chan wireReadResult
	closed    chan struct{}
	readDone  chan struct{}

	mu           sync.Mutex
	isClosed     bool
	readErr      error
	readDeadline time.Time
	deadlineWake chan struct{}
}

func newDeadlineWireConn(conn net.Conn) *deadlineWireConn {
	return &deadlineWireConn{
		Conn:         conn,
		free:         make(chan []byte, 2),
		ready:        make(chan wireReadResult, 2),
		closed:       make(chan struct{}),
		readDone:     make(chan struct{}),
		deadlineWake: make(chan struct{}),
	}
}

func (c *deadlineWireConn) startReadLoop() {
	c.startOnce.Do(func() {
		c.mu.Lock()
		closed := c.isClosed
		c.mu.Unlock()
		if closed {
			close(c.readDone)
			return
		}
		c.free <- make([]byte, maxWireDatagramSize)
		c.free <- make([]byte, maxWireDatagramSize)
		go c.readLoop()
	})
}

func (c *deadlineWireConn) readLoop() {
	defer close(c.readDone)
	for {
		select {
		case <-c.closed:
			return
		default:
		}
		var b []byte
		select {
		case b = <-c.free:
		case <-c.closed:
			return
		}
		n, err := c.Conn.Read(b)
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
		}
		select {
		case c.ready <- wireReadResult{buf: b, n: n, err: err}:
		case <-c.closed:
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *deadlineWireConn) deliverRead(item wireReadResult, p []byte) (int, error) {
	n := copy(p, item.buf[:item.n])
	err := item.err
	if item.n > len(p) && err == nil {
		err = io.ErrShortBuffer
	}
	if item.buf != nil {
		c.free <- item.buf
	}
	return n, err
}

func (c *deadlineWireConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.isClosed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	c.mu.Unlock()
	c.startReadLoop()

	for {
		c.mu.Lock()
		if c.isClosed {
			c.mu.Unlock()
			return 0, net.ErrClosed
		}
		dl := c.readDeadline
		wake := c.deadlineWake
		c.mu.Unlock()

		var wait time.Duration
		if !dl.IsZero() {
			wait = time.Until(dl)
			if wait <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
		}

		select {
		case item := <-c.ready:
			return c.deliverRead(item, p)
		default:
		}

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !dl.IsZero() {
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}

		select {
		case item := <-c.ready:
			if timer != nil {
				timer.Stop()
			}
			return c.deliverRead(item, p)
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, net.ErrClosed
		case <-c.readDone:
			if timer != nil {
				timer.Stop()
			}
			select {
			case item := <-c.ready:
				return c.deliverRead(item, p)
			default:
			}
			c.mu.Lock()
			err := c.readErr
			c.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return 0, err
		case <-timerCh:
			return 0, os.ErrDeadlineExceeded
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *deadlineWireConn) Close() error {
	c.mu.Lock()
	if !c.isClosed {
		c.isClosed = true
		close(c.closed)
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

func (c *deadlineWireConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *deadlineWireConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	close(c.deadlineWake)
	c.deadlineWake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *deadlineWireConn) SetWriteDeadline(time.Time) error {
	return nil
}

func (c *deadlineWireConn) NeedAdditionalReadDeadline() bool {
	return false
}

func (c *deadlineWireConn) Upstream() any {
	return c.Conn
}

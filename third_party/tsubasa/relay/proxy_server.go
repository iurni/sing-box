// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"

	"github.com/sagernet/sing-box/third_party/tsubasa/link"
)

// PacketWire is the datagram socket interface a Server reads and writes.
// *net.UDPConn and the wire returned by ListenWire / ListenPorts satisfy it.
type PacketWire = packetWire

// PrepareUDPConn applies tsubasa's socket buffer sizing to an externally opened
// UDP listener socket before handing it to NewStreamServer.
func PrepareUDPConn(c *net.UDPConn) {
	if c != nil {
		setUDPBuffers(c)
	}
}

// nopUpstream discards non-stream IP payloads and blocks ReadApp until Close.
type nopUpstream struct {
	once   sync.Once
	closed chan struct{}
}

func newNopUpstream() *nopUpstream {
	return &nopUpstream{closed: make(chan struct{})}
}

func (n *nopUpstream) WriteApp([]byte) error { return nil }

func (n *nopUpstream) ReadApp() ([]byte, error) {
	<-n.closed
	return nil, io.EOF
}

func (n *nopUpstream) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

// NewStreamServer creates a streams-only tsubasa Server that does not open a
// TUN device or dial a bare UDP upstream. Accepted TCP streams and UDP datagram
// flows are handed to Config.OnTCPStream / Config.OnUDPStream (or dialed via
// Config.Dial when those callbacks are nil).
func NewStreamServer(conn PacketWire, cfg Config) *Server {
	cfg.Streams = true
	s := NewServer(conn, nil, cfg)
	s.newUpstream = func(context.Context, uint32) (upConn, error) {
		return newNopUpstream(), nil
	}
	return s
}

func (st *serverStreams) peerAddr() netip.AddrPort {
	if ss := st.cur.Load(); ss != nil {
		if peer, _ := ss.snapshot(); peer != nil {
			ap := peer.AddrPort()
			if ap.IsValid() {
				return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			}
		}
	}
	if st.from.IsValid() {
		return netip.AddrPortFrom(st.from.Unmap(), 0)
	}
	return netip.AddrPort{}
}

// HandleInterfaceUpdate notifies an active Client that the host's network
// interfaces changed (e.g. Android Wi-Fi <-> cellular handover via sing-box's
// InterfaceUpdateListener), migrating flows or reconnecting cleanly.
func (c *Client) HandleInterfaceUpdate(ctx context.Context) {
	if c.chain != nil {
		c.chain.HandleInterfaceUpdate(ctx)
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.hsMu.Lock()
	shut := c.shut
	c.hsMu.Unlock()
	if shut || c.currentLink() == nil {
		return
	}
	s := c.cfg()
	c.joins.anew()
	if c.moveFlows() {
		now, mtu, err := s.wayOut(c.currentServer())
		c.mu.Lock()
		if err == nil && now != nil {
			c.wayOut = now
		}
		if err == nil && mtu > 0 {
			c.mtu = mtu
		}
		l, tun, six := c.link, c.tun, c.shorter
		c.mu.Unlock()
		if l != nil {
			if err == nil && mtu > 0 {
				l.Fits(s.on(false).longest(mtu, six))
			}
			c.size(l, tun, false)
		}
		return
	}
	c.mu.Lock()
	idx := c.serverIdx
	c.mu.Unlock()
	d := c.dialServerContext(ctx, s, idx, nil)
	if d.err != nil {
		if ctx == nil || ctx.Err() == nil {
			s.logf("interface update reconnect: %v", d.err)
		}
		return
	}
	c.hsMu.Lock()
	defer c.hsMu.Unlock()
	if c.shut || (ctx != nil && ctx.Err() != nil) {
		_ = d.tun.Close()
		return
	}
	c.install(d)
}

func (c *Client) fitMTU(l *link.Link, tun wireConn) {
	s := c.cfg()
	_, mtu, err := s.wayOut(c.currentServer())
	if err != nil || mtu <= 0 {
		return
	}
	c.mu.Lock()
	if c.mtu > 0 && mtu >= c.mtu {
		c.mu.Unlock()
		return
	}
	c.mtu = mtu
	six := c.shorter
	c.mu.Unlock()
	l.Fits(s.on(false).longest(mtu, six))
	c.size(l, tun, false)
}

type upstreamHolder interface {
	Upstream() any
}

type readerReplaceable interface {
	ReaderReplaceable() bool
}

type writerReplaceable interface {
	WriterReplaceable() bool
}

func sameUDPTarget(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Port == b.Port && a.AddrPort().Addr().Unmap() == b.AddrPort().Addr().Unmap()
}

// unwrapUDPConn locates an underlying connected *net.UDPConn matching target
// through sing-box/sing wrapper chains (such as DefaultDialer's udpConn and
// ConnectionManager's trackedConn). canDirectRead / canDirectWrite are only
// true when every wrapper along the chain explicitly allows bypassing its
// Read / Write methods (so traffic counters like powerreport's CounterConn are
// never bypassed).
func unwrapUDPConn(conn net.Conn, target *net.UDPAddr) (udp *net.UDPConn, canDirectRead, canDirectWrite bool) {
	canDirectRead, canDirectWrite = true, true
	var cur any = conn
	for cur != nil {
		if u, ok := cur.(*net.UDPConn); ok {
			ra, _ := u.RemoteAddr().(*net.UDPAddr)
			if target != nil && !sameUDPTarget(ra, target) {
				return nil, false, false
			}
			return u, canDirectRead, canDirectWrite
		}
		if rr, ok := cur.(readerReplaceable); !ok || !rr.ReaderReplaceable() {
			canDirectRead = false
		}
		if wr, ok := cur.(writerReplaceable); !ok || !wr.WriterReplaceable() {
			canDirectWrite = false
		}
		holder, ok := cur.(upstreamHolder)
		if !ok {
			return nil, false, false
		}
		next := holder.Upstream()
		if next == cur {
			return nil, false, false
		}
		cur = next
	}
	return nil, false, false
}

// batchSock wraps a connected *net.UDPConn (or sing-box wrapped net.Conn) with
// unified Linux/Windows GSO batch sending via upstream sockRuns / batchWriter
// and Linux UDP_GRO eligibility.
type batchSock struct {
	net.Conn
	udp            *net.UDPConn
	runs           *sockRuns
	canDirectRead  bool
	canDirectWrite bool
}

func newBatchSock(conn net.Conn, udp *net.UDPConn, canDirectRead, canDirectWrite bool, j *joins) wireConn {
	var runs *sockRuns
	if canDirectWrite && udp != nil {
		if w := newBatchWriter(udp, j); w != nil {
			runs = &sockRuns{w: w}
		}
	}
	return &batchSock{
		Conn:           conn,
		udp:            udp,
		runs:           runs,
		canDirectRead:  canDirectRead && udp != nil,
		canDirectWrite: canDirectWrite && udp != nil,
	}
}

func (s *batchSock) Read(p []byte) (n int, err error) {
	if s.canDirectRead {
		for n, err = s.udp.Read(p); errors.Is(err, errTooLong); {
			n, err = s.udp.Read(p)
		}
		return n, err
	}
	for n, err = s.Conn.Read(p); errors.Is(err, errTooLong); {
		n, err = s.Conn.Read(p)
	}
	return n, err
}

func (s *batchSock) Write(p []byte) (n int, err error) {
	if s.canDirectWrite {
		for range 4 {
			if n, err = s.udp.Write(p); !errors.Is(err, errTooLong) {
				break
			}
		}
		return n, err
	}
	for range 4 {
		if n, err = s.Conn.Write(p); !errors.Is(err, errTooLong) {
			break
		}
	}
	return n, err
}

func (s *batchSock) writeAll(ds [][]byte) bool {
	if s.runs == nil || len(ds) <= 1 {
		return false
	}
	s.runs.mu.Lock()
	defer s.runs.mu.Unlock()
	return s.runs.w.write(ds, nil, false) == nil
}

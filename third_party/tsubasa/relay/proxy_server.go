// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

package relay

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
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

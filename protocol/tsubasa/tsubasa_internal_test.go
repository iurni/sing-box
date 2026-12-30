package tsubasa

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/third_party/tsubasa/relay"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio/deadline"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type noopDeadlineConn struct {
	net.Conn
	needAdditional bool
	deadlineErr    error
	deadlineCalls  atomic.Int32
}

func (c *noopDeadlineConn) SetDeadline(time.Time) error {
	c.deadlineCalls.Add(1)
	return c.deadlineErr
}

func (c *noopDeadlineConn) SetReadDeadline(time.Time) error {
	c.deadlineCalls.Add(1)
	return c.deadlineErr
}

func (c *noopDeadlineConn) SetWriteDeadline(time.Time) error {
	return c.deadlineErr
}

func (c *noopDeadlineConn) NeedAdditionalReadDeadline() bool {
	return c.needAdditional
}

type eofWithDataConn struct {
	net.Conn
	payload []byte
	read    bool
}

func (c *eofWithDataConn) Read(p []byte) (int, error) {
	if c.read {
		return 0, io.EOF
	}
	c.read = true
	n := copy(p, c.payload)
	return n, io.EOF
}

func (c *eofWithDataConn) Close() error { return nil }

func TestDeadlineWireConn(t *testing.T) {
	t.Run("timeout_wakes_and_preserves_in_flight_packet", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		inner := &noopDeadlineConn{Conn: c1, needAdditional: true}
		wc := newDeadlineWireConn(inner)
		defer wc.Close()

		if deadline.NeedAdditionalReadDeadline(wc) {
			t.Fatal("expected deadlineWireConn to satisfy NeedAdditionalReadDeadline == false")
		}

		readDone := make(chan error, 1)
		go func() {
			var b [128]byte
			_, err := wc.Read(b[:])
			readDone <- err
		}()

		time.Sleep(20 * time.Millisecond)
		if err := wc.SetReadDeadline(time.Unix(1, 0)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		select {
		case err := <-readDone:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("expected os.ErrDeadlineExceeded, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked Read did not wake on SetReadDeadline")
		}
		if inner.deadlineCalls.Load() != 0 {
			t.Fatalf("expected underlying SetReadDeadline never called, got %d", inner.deadlineCalls.Load())
		}

		// Deliver a packet while deadline is still expired; clearing deadline must return it.
		writeDone := make(chan error, 1)
		go func() {
			_, err := c2.Write([]byte("preserved-datagram"))
			writeDone <- err
		}()
		select {
		case err := <-writeDone:
			if err != nil {
				t.Fatalf("peer Write: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("peer Write stalled")
		}

		// Expired deadline still rejects Read without dropping the queued packet.
		var small [4]byte
		if _, err := wc.Read(small[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected os.ErrDeadlineExceeded while deadline expired, got %v", err)
		}

		if err := wc.SetReadDeadline(time.Time{}); err != nil {
			t.Fatalf("clear SetReadDeadline: %v", err)
		}
		var out [64]byte
		n, err := wc.Read(out[:])
		if err != nil {
			t.Fatalf("Read after clearing deadline: %v", err)
		}
		if string(out[:n]) != "preserved-datagram" {
			t.Fatalf("got %q, want %q", string(out[:n]), "preserved-datagram")
		}

		// Short buffer returns io.ErrShortBuffer and does not split into next Read.
		go func() {
			_, _ = c2.Write([]byte("0123456789"))
		}()
		n, err = wc.Read(small[:])
		if !errors.Is(err, io.ErrShortBuffer) || n != len(small) || string(small[:n]) != "0123" {
			t.Fatalf("short Read = (%d, %q, %v), want (4, \"0123\", io.ErrShortBuffer)", n, string(small[:n]), err)
		}

		// Close wakes blocked Read and terminates readLoop cleanly.
		blockedErr := make(chan error, 1)
		go func() {
			_, err := wc.Read(out[:])
			blockedErr <- err
		}()
		time.Sleep(20 * time.Millisecond)
		if err := wc.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-blockedErr:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Read after Close = %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Read did not wake on Close")
		}
		select {
		case <-wc.readDone:
		case <-time.After(2 * time.Second):
			t.Fatal("readLoop goroutine did not exit after Close")
		}
	})

	t.Run("eof_with_data_and_subsequent_read", func(t *testing.T) {
		wc := newDeadlineWireConn(&eofWithDataConn{payload: []byte("final")})
		defer wc.Close()

		var b [16]byte
		n, err := wc.Read(b[:])
		if n != 5 || string(b[:n]) != "final" || !errors.Is(err, io.EOF) {
			t.Fatalf("first Read = (%d, %q, %v), want (5, \"final\", io.EOF)", n, string(b[:n]), err)
		}
		n, err = wc.Read(b[:])
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("second Read = (%d, %v), want (0, io.EOF)", n, err)
		}
	})
}

type customWireDialer struct {
	dialFn func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error)
}

func (d *customWireDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return d.dialFn(ctx, network, destination)
}

func (d *customWireDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

type internalTestRouter struct {
	adapter.Router
	mu              sync.Mutex
	seenTCPMeta     []adapter.InboundContext
	seenUDPMeta     []adapter.InboundContext
	echoTCP         bool
	echoUDP         bool
	tcpHandlerDelay time.Duration
}

func (r *internalTestRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.seenTCPMeta = append(r.seenTCPMeta, metadata)
	echo := r.echoTCP
	delay := r.tcpHandlerDelay
	r.mu.Unlock()
	defer conn.Close()
	if delay > 0 {
		time.Sleep(delay)
	}
	if echo {
		_, _ = io.Copy(conn, conn)
	}
	if onClose != nil {
		onClose(nil)
	}
}

func (r *internalTestRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.seenUDPMeta = append(r.seenUDPMeta, metadata)
	echo := r.echoUDP
	r.mu.Unlock()
	defer conn.Close()
	if echo {
		for {
			b := buf.NewPacket()
			dest, err := conn.ReadPacket(b)
			if err != nil {
				b.Release()
				break
			}
			if err := conn.WritePacket(b, dest); err != nil {
				break
			}
		}
	}
	if onClose != nil {
		onClose(nil)
	}
}

func startInternalPair(t *testing.T, router *internalTestRouter, mutateOut func(*Outbound)) (*Inbound, *Outbound, func()) {
	t.Helper()
	ctx := context.Background()
	logger := log.NewNOPFactory().NewLogger("tsubasa-internal")
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "internal-test-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	port := uint16(in.LocalAddr().(*net.UDPAddr).Port)

	outRaw, err := NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Password:      "internal-test-secret",
		Obfs:          true,
	})
	if err != nil {
		_ = inScope.Close()
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*Outbound)
	if mutateOut != nil {
		mutateOut(out)
	}
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		_ = inScope.Close()
		t.Fatalf("outbound Start: %v", err)
	}
	return in, out, func() {
		_ = outScope.Close()
		_ = inScope.Close()
	}
}

func TestNewDialWireWrapping(t *testing.T) {
	t.Run("need_additional_read_deadline_detour_and_interface_update", func(t *testing.T) {
		router := &internalTestRouter{echoTCP: true, echoUDP: true}
		var wrappedCalls atomic.Int32
		_, out, cleanup := startInternalPair(t, router, func(o *Outbound) {
			o.baseCfg.SkipWayOut = true
			o.outboundDialer = &customWireDialer{
				dialFn: func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
					raw, err := (&net.Dialer{}).DialContext(ctx, network, destination.String())
					if err != nil {
						return nil, err
					}
					wrappedCalls.Add(1)
					return &noopDeadlineConn{Conn: raw, needAdditional: true}, nil
				},
			}
		})
		defer cleanup()

		dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		dest := M.ParseSocksaddr("127.0.0.1:80")
		c, err := out.DialContext(dialCtx, N.NetworkTCP, dest)
		if err != nil {
			t.Fatalf("DialContext TCP over deadline-less detour: %v", err)
		}
		if _, err := c.Write([]byte("ping-before")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		got := make([]byte, len("ping-before"))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if string(got) != "ping-before" {
			t.Fatalf("echo = %q, want %q", string(got), "ping-before")
		}
		_ = c.Close()

		// InterfaceUpdated triggers drainOld on the old wire; must not deadlock.
		out.InterfaceUpdated(context.Background())

		pc, err := out.ListenPacket(dialCtx, dest)
		if err != nil {
			t.Fatalf("ListenPacket after InterfaceUpdated: %v", err)
		}
		if _, err := pc.WriteTo([]byte("udp-after"), dest.UDPAddr()); err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
		var ubuf [64]byte
		n, _, err := pc.ReadFrom(ubuf[:])
		if err != nil {
			t.Fatalf("ReadFrom: %v", err)
		}
		if string(ubuf[:n]) != "udp-after" {
			t.Fatalf("UDP echo = %q, want %q", string(ubuf[:n]), "udp-after")
		}
		_ = pc.Close()
		if wrappedCalls.Load() == 0 {
			t.Fatal("expected customWireDialer to be invoked")
		}
	})

	t.Run("err_invalid_deadline_fallback", func(t *testing.T) {
		router := &internalTestRouter{echoTCP: true}
		_, out, cleanup := startInternalPair(t, router, func(o *Outbound) {
			o.baseCfg.SkipWayOut = true
			o.outboundDialer = &customWireDialer{
				dialFn: func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
					raw, err := (&net.Dialer{}).DialContext(ctx, network, destination.String())
					if err != nil {
						return nil, err
					}
					// Does not implement NeedAdditionalReadDeadline() == true, returns os.ErrInvalid.
					return &noopDeadlineConn{Conn: raw, needAdditional: false, deadlineErr: os.ErrInvalid}, nil
				},
			}
		})
		defer cleanup()

		dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := out.DialContext(dialCtx, N.NetworkTCP, M.ParseSocksaddr("127.0.0.1:80"))
		if err != nil {
			t.Fatalf("DialContext over ErrInvalid deadline detour: %v", err)
		}
		if _, err := c.Write([]byte("ok")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		var b [2]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		_ = c.Close()
	})

	t.Run("direct_udp_conn_stays_unwrapped", func(t *testing.T) {
		udpSrv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer udpSrv.Close()

		o := &Outbound{
			connectTimeout: 5 * time.Second,
			outboundDialer: &customWireDialer{
				dialFn: func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, destination.String())
				},
			},
		}
		dialWire := o.newDialWire(context.Background())
		conn, err := dialWire(udpSrv.LocalAddr().(*net.UDPAddr))
		if err != nil {
			t.Fatalf("dialWire: %v", err)
		}
		defer conn.Close()
		if _, ok := conn.(*net.UDPConn); !ok {
			t.Fatalf("expected direct *net.UDPConn to stay unwrapped for GSO/GRO, got %T", conn)
		}
	})
}

func TestOutboundIdleConnectionKeeperSemantics(t *testing.T) {
	router := &internalTestRouter{echoTCP: true, echoUDP: true}
	_, out, cleanup := startInternalPair(t, router, nil)
	defer cleanup()

	dest := M.ParseSocksaddr("127.0.0.1:80")
	dialEcho := func(ctx context.Context, msg string) {
		t.Helper()
		c, err := out.DialContext(ctx, N.NetworkTCP, dest)
		if err != nil {
			t.Fatalf("DialContext(%q): %v", msg, err)
		}
		if _, err := c.Write([]byte(msg)); err != nil {
			_ = c.Close()
			t.Fatalf("Write(%q): %v", msg, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			_ = c.Close()
			t.Fatalf("ReadFull(%q): %v", msg, err)
		}
		if string(got) != msg {
			_ = c.Close()
			t.Fatalf("echo = %q, want %q", string(got), msg)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close(%q): %v", msg, err)
		}
	}

	baseCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Default keepIdle=true keeps session after stream closes, but explicit CloseIdleConnections() closes it.
	dialEcho(baseCtx, "default-keep")
	if !out.hasActiveClient() {
		t.Fatal("expected active client to remain open with default keepIdle=true")
	}
	out.CloseIdleConnections()
	if out.hasActiveClient() {
		t.Fatal("explicit CloseIdleConnections() must close idle client even when keepIdle=true")
	}

	// 2. Active TCP, bound UDP, and PacketConn streams prevent CloseIdleConnections() from tearing down.
	tcpConn, err := out.DialContext(baseCtx, N.NetworkTCP, dest)
	if err != nil {
		t.Fatalf("DialContext TCP: %v", err)
	}
	out.CloseIdleConnections()
	if !out.hasActiveClient() {
		t.Fatal("CloseIdleConnections() closed client while TCP stream was open")
	}
	_ = tcpConn.Close()

	boundUDP, err := out.DialContext(baseCtx, N.NetworkUDP, dest)
	if err != nil {
		t.Fatalf("DialContext UDP: %v", err)
	}
	out.CloseIdleConnections()
	if !out.hasActiveClient() {
		t.Fatal("CloseIdleConnections() closed client while bound UDP stream was open")
	}
	_ = boundUDP.Close()

	pc, err := out.ListenPacket(baseCtx, dest)
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	out.CloseIdleConnections()
	if !out.hasActiveClient() {
		t.Fatal("CloseIdleConnections() closed client while PacketConn was open")
	}
	_ = pc.Close()

	// 3. SetKeepIdleConnections(false) closes idle client immediately.
	out.SetKeepIdleConnections(false)
	if out.hasActiveClient() {
		t.Fatal("SetKeepIdleConnections(false) did not close idle client")
	}

	// 4. urltest warmup: KeepSessionFromContext keeps client across probe 1 -> probe 2, then tears down.
	warmCtx := adapter.ContextWithKeepSession(baseCtx)
	dialEcho(warmCtx, "probe-1")
	out.mu.Lock()
	warmInst := out.active
	out.mu.Unlock()
	if warmInst == nil {
		t.Fatal("KeepSessionFromContext stream should keep client alive for second urltest probe")
	}

	c2, err := out.DialContext(baseCtx, N.NetworkTCP, dest)
	if err != nil {
		t.Fatalf("DialContext probe-2: %v", err)
	}
	out.mu.Lock()
	probe2Inst := out.active
	out.mu.Unlock()
	if probe2Inst != warmInst {
		_ = c2.Close()
		t.Fatal("probe-2 did not reuse warmed client instance")
	}
	if _, err := c2.Write([]byte("probe-2")); err != nil {
		_ = c2.Close()
		t.Fatalf("Write probe-2: %v", err)
	}
	got := make([]byte, len("probe-2"))
	if _, err := io.ReadFull(c2, got); err != nil {
		_ = c2.Close()
		t.Fatalf("ReadFull probe-2: %v", err)
	}
	_ = c2.Close()
	if out.hasActiveClient() {
		t.Fatal("normal stream close with SetKeepIdleConnections(false) did not tear down idle client")
	}
}

func TestOutboundInterfaceUpdatedCancelsInFlightHandshake(t *testing.T) {
	// Blackhole UDP socket that never replies so initial handshake stalls until canceled.
	blackhole, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer blackhole.Close()
	port := uint16(blackhole.LocalAddr().(*net.UDPAddr).Port)

	ctx := context.Background()
	logger := log.NewNOPFactory().NewLogger("tsubasa-iface-cancel")
	outRaw, err := NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Password:      "iface-cancel-secret",
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*Outbound)
	scope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer scope.Close()

	dialDone := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("127.0.0.1:80"))
		dialDone <- err
	}()

	time.Sleep(100 * time.Millisecond)
	out.InterfaceUpdated(context.Background())

	select {
	case err := <-dialDone:
		if err == nil {
			t.Fatal("expected canceled handshake error, got nil")
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("InterfaceUpdated took too long to abort in-flight handshake: %v", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("in-flight handshake did not abort on InterfaceUpdated")
	}
}

func TestInboundDuplicateStartAndIPv4MappedUnwrap(t *testing.T) {
	ctx := context.Background()
	logger := log.NewNOPFactory().NewLogger("tsubasa-inbound-guards")
	router := &internalTestRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "dup-start-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*Inbound)
	scope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	defer scope.Close()

	if err := in.Start(adapter.StartStateStart, scope); err == nil || !strings.Contains(err.Error(), "already started") {
		t.Fatalf("second Start = %v, want already started error", err)
	}

	// Verify IPv4-mapped IPv6 peer and target addresses are unwrapped to IPv4.
	mappedPeer := netip.AddrPortFrom(netip.MustParseAddr("::ffff:192.0.2.10"), 41234)
	c1, c2 := net.Pipe()
	_ = c2.Close()
	in.handleTCPStream(ctx, c1, mappedPeer, "alice", "[::ffff:198.51.100.7]:443")

	router.mu.Lock()
	if len(router.seenTCPMeta) != 1 {
		router.mu.Unlock()
		t.Fatalf("seenTCPMeta = %d, want 1", len(router.seenTCPMeta))
	}
	meta := router.seenTCPMeta[0]
	router.mu.Unlock()

	if !meta.Source.IsIPv4() || meta.Source.Addr.String() != "192.0.2.10" {
		t.Fatalf("Source = %v (ipv4=%v), want 192.0.2.10", meta.Source, meta.Source.IsIPv4())
	}
	if !meta.Destination.IsIPv4() || meta.Destination.Addr.String() != "198.51.100.7" {
		t.Fatalf("Destination = %v (ipv4=%v), want 198.51.100.7", meta.Destination, meta.Destination.IsIPv4())
	}
	if meta.OriginDestination.IsIP() && meta.OriginDestination.Addr.Is4In6() {
		t.Fatalf("OriginDestination still IPv4-mapped IPv6: %v", meta.OriginDestination)
	}
}

type mockDatagramFlow struct {
	ch     chan []byte
	closed chan struct{}
	once   sync.Once
}

func newMockDatagramFlow() *mockDatagramFlow {
	return &mockDatagramFlow{
		ch:     make(chan []byte, 64),
		closed: make(chan struct{}),
	}
}

func (f *mockDatagramFlow) SendDatagram([]byte) error { return nil }
func (f *mockDatagramFlow) ReadDatagram() ([]byte, error) {
	select {
	case pkt := <-f.ch:
		return pkt, nil
	case <-f.closed:
		return nil, net.ErrClosed
	}
}
func (f *mockDatagramFlow) SetReadDeadline(time.Time) error { return nil }
func (f *mockDatagramFlow) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

var _ relay.DatagramFlow = (*mockDatagramFlow)(nil)

func TestOutboundPacketConnCloseWaitsAndDrains(t *testing.T) {
	var onCloseCalled atomic.Int32
	pc := newOutboundPacketConn(nil, time.Second, func() {
		onCloseCalled.Add(1)
	})
	dest := M.ParseSocksaddr("1.1.1.1:53")
	flow := newMockDatagramFlow()
	entry := &udpFlowEntry{flow: flow}
	entry.lastUsed.Store(time.Now().UnixNano())

	pc.mu.Lock()
	pc.flows[dest] = entry
	pc.flowWG.Add(1)
	pc.mu.Unlock()
	go pc.readFlowLoop(dest, entry)

	for range 32 {
		flow.ch <- bytes.Repeat([]byte("a"), 32)
	}
	time.Sleep(20 * time.Millisecond)

	if err := pc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if onCloseCalled.Load() != 1 {
		t.Fatalf("onCloseCalled = %d, want 1", onCloseCalled.Load())
	}
	select {
	case pkt := <-pc.recvCh:
		t.Fatalf("recvCh was not fully drained after Close: %+v", pkt)
	default:
	}
}

type deadlineMockDatagramFlow struct {
	ch            chan []byte
	closed        chan struct{}
	once          sync.Once
	mu            sync.Mutex
	deadline      time.Time
	deadlineCalls atomic.Int32
}

func newDeadlineMockDatagramFlow() *deadlineMockDatagramFlow {
	return &deadlineMockDatagramFlow{
		ch:     make(chan []byte, 64),
		closed: make(chan struct{}),
	}
}

func (f *deadlineMockDatagramFlow) SendDatagram([]byte) error { return nil }

func (f *deadlineMockDatagramFlow) ReadDatagram() ([]byte, error) {
	f.mu.Lock()
	dl := f.deadline
	f.mu.Unlock()
	var timer *time.Timer
	var timerCh <-chan time.Time
	if !dl.IsZero() {
		wait := time.Until(dl)
		if wait <= 0 {
			return nil, os.ErrDeadlineExceeded
		}
		timer = time.NewTimer(wait)
		defer timer.Stop()
		timerCh = timer.C
	}
	select {
	case pkt := <-f.ch:
		return pkt, nil
	case <-timerCh:
		return nil, os.ErrDeadlineExceeded
	case <-f.closed:
		return nil, net.ErrClosed
	}
}

func (f *deadlineMockDatagramFlow) SetReadDeadline(t time.Time) error {
	f.deadlineCalls.Add(1)
	f.mu.Lock()
	f.deadline = t
	f.mu.Unlock()
	return nil
}

func (f *deadlineMockDatagramFlow) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func TestOutboundPacketConnLazyIdleDeadline(t *testing.T) {
	pc := newOutboundPacketConn(nil, 120*time.Millisecond, nil)
	defer pc.Close()

	dest := M.ParseSocksaddr("1.1.1.1:53")
	flow := newDeadlineMockDatagramFlow()
	entry := &udpFlowEntry{flow: flow}
	entry.lastUsed.Store(time.Now().UnixNano())

	pc.mu.Lock()
	pc.flows[dest] = entry
	pc.flowWG.Add(1)
	pc.mu.Unlock()
	go pc.readFlowLoop(dest, entry)

	// Send 20 packets within one timeout window: SetReadDeadline must be called once, not per packet.
	for range 20 {
		flow.ch <- []byte("ping")
		b := buf.NewPacket()
		_, err := pc.ReadPacket(b)
		if err != nil {
			b.Release()
			t.Fatalf("ReadPacket: %v", err)
		}
		if string(b.Bytes()) != "ping" {
			b.Release()
			t.Fatalf("payload = %q, want ping", string(b.Bytes()))
		}
		b.Release()
	}
	if calls := flow.deadlineCalls.Load(); calls != 1 {
		t.Fatalf("SetReadDeadline calls = %d, want 1", calls)
	}

	// Keep the flow active across the initial 120ms deadline via periodic packets.
	time.Sleep(70 * time.Millisecond)
	flow.ch <- []byte("alive")
	b := buf.NewPacket()
	if _, err := pc.ReadPacket(b); err != nil {
		b.Release()
		t.Fatalf("ReadPacket alive: %v", err)
	}
	b.Release()

	// Simulate a backward NTP wall-clock step (lastUsed appears 1h in the future):
	// readFlowLoop must clamp idle to 0, re-anchor lastUsed, and still expire after udpTimeout.
	entry.lastUsed.Store(time.Now().Add(time.Hour).UnixNano())

	// Wait for genuine idle (clamped re-arm + udpTimeout) and confirm flow is cleaned up.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pc.mu.RLock()
		_, exists := pc.flows[dest]
		pc.mu.RUnlock()
		if !exists {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("idle UDP flow was not cleaned up after udpTimeout")
}

func TestStreamConnExtendedBuffers(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	sc := newStreamConn(c1, M.ParseSocksaddr("127.0.0.1:443"), nil)
	done := make(chan error, 1)
	go func() {
		var tmp [32]byte
		n, err := c2.Read(tmp[:])
		if err != nil {
			done <- err
			return
		}
		_, err = c2.Write(tmp[:n])
		done <- err
	}()

	wb := buf.NewSize(32)
	_, _ = wb.Write([]byte("extended-conn"))
	if err := sc.WriteBuffer(wb); err != nil {
		t.Fatalf("WriteBuffer: %v", err)
	}

	rb := buf.NewSize(32)
	defer rb.Release()
	if err := sc.ReadBuffer(rb); err != nil {
		t.Fatalf("ReadBuffer: %v", err)
	}
	if string(rb.Bytes()) != "extended-conn" {
		t.Fatalf("ReadBuffer = %q, want %q", string(rb.Bytes()), "extended-conn")
	}
	if err := <-done; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestServerPortsAndNoRenewOptions(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("tsubasa-opts")

	// Reject port 0 at top level.
	if _, err := NewOutbound(context.Background(), nil, logger, "bad-port", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		ServerPorts:   badoption.Listable[uint16]{443, 0},
		Password:      "secret",
	}); err == nil {
		t.Fatal("expected error for server_ports containing 0")
	}

	// Reject port 0 in via.server_ports.
	if _, err := NewOutbound(context.Background(), nil, logger, "bad-via-port", option.TsubasaOutboundOptions{
		Password: "secret",
		Via: &option.TsubasaViaOptions{
			Password:    "hop-secret",
			Servers:     badoption.Listable[string]{"127.0.0.1:443"},
			ServerPorts: badoption.Listable[uint16]{0},
		},
	}); err == nil {
		t.Fatal("expected error for via.server_ports containing 0")
	}

	// Deduplication, via overrides, no_renew, and comma-separated look_name.
	raw, err := NewOutbound(context.Background(), nil, logger, "opts-ok", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		ServerPorts:   badoption.Listable[uint16]{8443, 443, 8443},
		Password:      "secret",
		Look:          "quic",
		LookName:      "a.example.com,b.example.com",
		NoRenew:       true,
		Via: &option.TsubasaViaOptions{
			Password:    "hop-secret",
			Servers:     badoption.Listable[string]{"127.0.0.1:8443"},
			ServerPorts: badoption.Listable[uint16]{443, 9443, 443},
			Look:        "quic",
			LookName:    "c.example.com,d.example.com",
			NoRenew:     true,
		},
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := raw.(*Outbound)
	wantBasePorts := []uint16{8443, 443}
	if len(out.baseCfg.Ports) != len(wantBasePorts) || out.baseCfg.Ports[0] != wantBasePorts[0] || out.baseCfg.Ports[1] != wantBasePorts[1] {
		t.Fatalf("baseCfg.Ports = %v, want %v", out.baseCfg.Ports, wantBasePorts)
	}
	if !out.baseCfg.NoRenew {
		t.Fatal("baseCfg.NoRenew = false, want true")
	}
	if out.baseCfg.LookName != "a.example.com,b.example.com" {
		t.Fatalf("baseCfg.LookName = %q", out.baseCfg.LookName)
	}
	wantHopPorts := []uint16{443, 9443}
	if len(out.hopCfg.Ports) != len(wantHopPorts) || out.hopCfg.Ports[0] != wantHopPorts[0] || out.hopCfg.Ports[1] != wantHopPorts[1] {
		t.Fatalf("hopCfg.Ports = %v, want %v", out.hopCfg.Ports, wantHopPorts)
	}
	if !out.hopCfg.NoRenew {
		t.Fatal("hopCfg.NoRenew = false, want true")
	}
	if out.hopCfg.LookName != "c.example.com,d.example.com" {
		t.Fatalf("hopCfg.LookName = %q", out.hopCfg.LookName)
	}

	// via inherits baseCfg.Ports and baseCfg.NoRenew when omitted.
	rawInherit, err := NewOutbound(context.Background(), nil, logger, "opts-inherit", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		ServerPorts:   badoption.Listable[uint16]{443, 8443},
		Password:      "secret",
		NoRenew:       true,
		Via: &option.TsubasaViaOptions{
			Password: "hop-secret",
			Servers:  badoption.Listable[string]{"127.0.0.1:8443"},
		},
	})
	if err != nil {
		t.Fatalf("NewOutbound inherit: %v", err)
	}
	outInherit := rawInherit.(*Outbound)
	if len(outInherit.hopCfg.Ports) != 2 || outInherit.hopCfg.Ports[0] != 443 || outInherit.hopCfg.Ports[1] != 8443 {
		t.Fatalf("inherited hopCfg.Ports = %v, want [443 8443]", outInherit.hopCfg.Ports)
	}
	if !outInherit.hopCfg.NoRenew {
		t.Fatal("inherited hopCfg.NoRenew = false, want true")
	}
}

func TestOutboundPacketConnDeadlineTimerReuse(t *testing.T) {
	pc := newOutboundPacketConn(nil, 0, nil)
	defer pc.Close()

	// Verify deadline fires accurately.
	if err := pc.SetReadDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, err := pc.nextDatagram(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("nextDatagram() err = %v, want os.ErrDeadlineExceeded", err)
	}

	// Warm up pool and verify repeated deadline-armed reads allocate 0 timers/objects.
	if err := pc.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	pkt := receivedDatagram{payload: []byte("ok"), source: M.ParseSocksaddr("1.1.1.1:53")}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case pc.recvCh <- pkt:
			}
		}
	}()
	for range 10 {
		if _, err := pc.nextDatagram(); err != nil {
			close(stop)
			<-done
			t.Fatalf("warmup nextDatagram: %v", err)
		}
	}
	// Run directly on the pooled timer branch (empty recvCh before timer wait).
	close(stop)
	<-done
	for len(pc.recvCh) > 0 {
		<-pc.recvCh
	}
	releaseUDPDeadlineTimer(acquireUDPDeadlineTimer(time.Second))
	allocs := testing.AllocsPerRun(50, func() {
		tm := acquireUDPDeadlineTimer(time.Second)
		releaseUDPDeadlineTimer(tm)
	})
	if allocs != 0 {
		t.Fatalf("deadline timer pool allocs = %v, want 0", allocs)
	}

	// Ensure a packet arriving while blocked returns cleanly with pooled timer.
	go func() {
		time.Sleep(15 * time.Millisecond)
		pc.recvCh <- pkt
	}()
	got, err := pc.nextDatagram()
	if err != nil || string(got.payload) != "ok" {
		t.Fatalf("nextDatagram blocked = (%q, %v), want (\"ok\", nil)", got.payload, err)
	}
}

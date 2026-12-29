package mieru

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func reportMieruLatencyMetrics(b *testing.B, samples []int64) {
	b.Helper()
	if len(samples) == 0 {
		return
	}
	if len(samples) > 1 {
		var jitterSum float64
		for i := 1; i < len(samples); i++ {
			diff := samples[i] - samples[i-1]
			if diff < 0 {
				diff = -diff
			}
			jitterSum += float64(diff)
		}
		b.ReportMetric((jitterSum/float64(len(samples)-1))/1000.0, "jitter-us/op")
	} else {
		b.ReportMetric(0, "jitter-us/op")
	}
	slices.Sort(samples)
	idx := int(float64(len(samples)-1) * 0.95)
	b.ReportMetric(float64(samples[idx])/1000.0, "p95-us/op")
}

type benchMieruRouter struct {
	adapter.Router
	sinkAckChunk int
	wg           sync.WaitGroup
}

func (r *benchMieruRouter) RouteConnectionEx(_ context.Context, conn net.Conn, _ adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			_ = conn.Close()
			if onClose != nil {
				onClose(nil)
			}
		}()
		if r.sinkAckChunk > 0 {
			scratch := make([]byte, 64*1024)
			var ack [1]byte
			ack[0] = 1
			for {
				remaining := r.sinkAckChunk
				for remaining > 0 {
					toRead := min(remaining, len(scratch))
					n, err := conn.Read(scratch[:toRead])
					remaining -= n
					if err != nil {
						return
					}
				}
				if _, err := conn.Write(ack[:]); err != nil {
					return
				}
			}
		}
		_, _ = io.Copy(conn, conn)
	}()
}

func (r *benchMieruRouter) wait() {
	r.wg.Wait()
}

func benchMieruAllocTCPPort(b *testing.B) uint16 {
	b.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	return port
}

func benchMieruStartPair(b *testing.B, router *benchMieruRouter, handshakeMode string) (*Outbound, func()) {
	b.Helper()
	logger := log.NewNOPFactory().NewLogger("mieru-bench")
	port := benchMieruAllocTCPPort(b)
	listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := NewInbound(context.Background(), router, logger, "mieru-bench-in", option.MieruInboundOptions{
		ListenOptions: option.ListenOptions{
			Listen:     &listenAddr,
			ListenPort: port,
			ReuseAddr:  true,
		},
		Transport: "TCP",
		Users:     []option.MieruUser{{Name: "bench", Password: "bench-secret-password"}},
	})
	if err != nil {
		b.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*Inbound)
	inScope := adapter.NewScope(context.Background(), logger)
	if err := inScope.Start("inbound/mieru[mieru-bench-in]", in, adapter.StartStateStart); err != nil {
		b.Fatalf("inbound Start: %v", err)
	}

	outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-bench-out", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Transport:     "TCP",
		UserName:      "bench",
		Password:      "bench-secret-password",
		HandshakeMode: handshakeMode,
	})
	if err != nil {
		_ = inScope.Close()
		b.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*Outbound)
	outScope := adapter.NewScope(context.Background(), logger)
	if err := outScope.Start("outbound/mieru[mieru-bench-out]", out, adapter.StartStateStart); err != nil {
		_ = inScope.Close()
		b.Fatalf("outbound Start: %v", err)
	}

	cleanup := func() {
		_ = outScope.Close()
		_ = inScope.Close()
		router.wait()
	}
	return out, cleanup
}

func BenchmarkMieruTCPStreamSmallPacketRTT(b *testing.B) {
	router := &benchMieruRouter{}
	out, cleanup := benchMieruStartPair(b, router, "HANDSHAKE_NO_WAIT")
	defer cleanup()

	dest := M.ParseSocksaddrHostPort("127.0.0.1", 8080)
	conn, err := out.DialContext(context.Background(), N.NetworkTCP, dest)
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	req := bytes.Repeat([]byte{'m'}, 64)
	resp := make([]byte, len(req))
	if _, err := conn.Write(req); err != nil {
		b.Fatalf("warmup Write: %v", err)
	}
	if _, err := io.ReadFull(conn, resp); err != nil {
		b.Fatalf("warmup ReadFull: %v", err)
	}

	samples := make([]int64, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		if _, err := conn.Write(req); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			b.Fatal(err)
		}
		samples[i] = time.Since(t0).Nanoseconds()
	}
	b.StopTimer()
	reportMieruLatencyMetrics(b, samples)
}

func BenchmarkMieruTCPStreamBulkThroughput(b *testing.B) {
	const chunkSize = 256 * 1024
	router := &benchMieruRouter{sinkAckChunk: chunkSize}
	out, cleanup := benchMieruStartPair(b, router, "HANDSHAKE_NO_WAIT")
	defer cleanup()

	dest := M.ParseSocksaddrHostPort("127.0.0.1", 8080)
	conn, err := out.DialContext(context.Background(), N.NetworkTCP, dest)
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte{0x5a}, chunkSize)
	var ack [1]byte
	if _, err := conn.Write(payload); err != nil {
		b.Fatalf("warmup Write: %v", err)
	}
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		b.Fatalf("warmup ReadFull: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(chunkSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conn.Write(payload); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(conn, ack[:]); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

func BenchmarkMieruTCPFreshSession0RTT(b *testing.B) {
	router := &benchMieruRouter{}
	out, cleanup := benchMieruStartPair(b, router, "HANDSHAKE_NO_WAIT")
	defer cleanup()

	ctx := context.Background()
	dest := M.ParseSocksaddrHostPort("127.0.0.1", 8080)
	req := bytes.Repeat([]byte{'z'}, 64)
	resp := make([]byte, len(req))

	// Warm up the multiplexed TCP underlay before timing fresh 0-RTT sessions.
	warmConn, err := out.DialContext(ctx, N.NetworkTCP, dest)
	if err != nil {
		b.Fatalf("warmup DialContext: %v", err)
	}
	if _, err := warmConn.Write(req); err != nil {
		_ = warmConn.Close()
		b.Fatalf("warmup Write: %v", err)
	}
	if _, err := io.ReadFull(warmConn, resp); err != nil {
		_ = warmConn.Close()
		b.Fatalf("warmup ReadFull: %v", err)
	}
	_ = warmConn.Close()

	samples := make([]int64, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		conn, err := out.DialContext(ctx, N.NetworkTCP, dest)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := conn.Write(req); err != nil {
			_ = conn.Close()
			b.Fatal(err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			_ = conn.Close()
			b.Fatal(err)
		}
		_ = conn.Close()
		samples[i] = time.Since(t0).Nanoseconds()
	}
	b.StopTimer()
	reportMieruLatencyMetrics(b, samples)
}

func benchMieruTCPLoopbackPair(b *testing.B) (*net.TCPConn, *net.TCPConn) {
	b.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan *net.TCPConn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn.(*net.TCPConn)
	}()

	rawClient, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	client := rawClient.(*net.TCPConn)
	select {
	case err := <-acceptErr:
		_ = client.Close()
		b.Fatal(err)
		return nil, nil
	case server := <-accepted:
		_ = client.SetNoDelay(true)
		_ = server.SetNoDelay(true)
		return client, server
	}
}

func BenchmarkMieruBufferedConnRead(b *testing.B) {
	const (
		metaSize = 16
		bodySize = 1400
		segSize  = metaSize + bodySize
	)

	client, server := benchMieruTCPLoopbackPair(b)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		block := bytes.Repeat([]byte{0x42}, 64*1024)
		for {
			if _, err := server.Write(block); err != nil {
				return
			}
		}
	}()

	bc := newMieruBufferedConn(client)
	defer func() {
		_ = bc.Close()
		_ = server.Close()
		<-writerDone
	}()

	var metaBuf [metaSize]byte
	var bodyBuf [bodySize]byte

	b.ReportAllocs()
	b.SetBytes(segSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := bc.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(bc, metaBuf[:]); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(bc, bodyBuf[:]); err != nil {
			b.Fatal(err)
		}
		if err := bc.SetReadDeadline(time.Time{}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

// benchMieruSessionStub models upstream mieru's *protocol.Session deadline
// lock and per-call deadline reset semantics without network I/O noise.
type benchMieruSessionStub struct {
	rLock         sync.Mutex
	readDeadline  time.Time
	wLock         sync.Mutex
	writeDeadline time.Time
}

func (s *benchMieruSessionStub) Read(p []byte) (int, error) {
	s.rLock.Lock()
	s.readDeadline = time.Time{}
	s.rLock.Unlock()
	return len(p), nil
}

func (s *benchMieruSessionStub) Write(p []byte) (int, error) {
	s.wLock.Lock()
	s.writeDeadline = time.Time{}
	s.wLock.Unlock()
	return len(p), nil
}

func (s *benchMieruSessionStub) Close() error         { return nil }
func (s *benchMieruSessionStub) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (s *benchMieruSessionStub) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (s *benchMieruSessionStub) SetDeadline(t time.Time) error {
	_ = s.SetReadDeadline(t)
	return s.SetWriteDeadline(t)
}

func (s *benchMieruSessionStub) SetReadDeadline(t time.Time) error {
	s.rLock.Lock()
	s.readDeadline = t
	s.rLock.Unlock()
	return nil
}

func (s *benchMieruSessionStub) SetWriteDeadline(t time.Time) error {
	s.wLock.Lock()
	s.writeDeadline = t
	s.wLock.Unlock()
	return nil
}

func BenchmarkMieruSessionConnReadWrite(b *testing.B) {
	const frameSize = 1400
	sc := newMieruSessionConn(&benchMieruSessionStub{}, nil)
	writeBuf := bytes.Repeat([]byte{0x33}, frameSize)
	readBuf := make([]byte, frameSize)

	b.ReportAllocs()
	b.SetBytes(frameSize * 2)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := sc.Write(writeBuf); err != nil {
			b.Fatal(err)
		}
		if _, err := sc.Read(readBuf); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

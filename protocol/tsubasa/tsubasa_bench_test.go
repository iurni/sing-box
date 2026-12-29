package tsubasa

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
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func reportTsubasaLatencyMetrics(b *testing.B, samples []int64) {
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

type benchTsubasaRouter struct {
	adapter.Router
	sinkAckChunk int
	wg           sync.WaitGroup
}

func (r *benchTsubasaRouter) RouteConnectionEx(_ context.Context, conn net.Conn, _ adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.wg.Add(1)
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
}

func (r *benchTsubasaRouter) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, _ adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.wg.Add(1)
	defer r.wg.Done()
	defer func() {
		_ = conn.Close()
		if onClose != nil {
			onClose(nil)
		}
	}()
	for {
		b := buf.NewPacket()
		dest, err := conn.ReadPacket(b)
		if err != nil {
			b.Release()
			return
		}
		if err := conn.WritePacket(b, dest); err != nil {
			return
		}
	}
}

func (r *benchTsubasaRouter) wait() {
	r.wg.Wait()
}

func benchTsubasaStartPair(b *testing.B, router *benchTsubasaRouter) (*Outbound, func()) {
	b.Helper()
	ctx := context.Background()
	logger := log.NewNOPFactory().NewLogger("tsubasa-bench")
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := NewInbound(ctx, router, logger, "tsubasa-bench-in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{
			Listen:     &listenIP,
			ListenPort: 0,
		},
		Password: "tsubasa-bench-secret",
	})
	if err != nil {
		b.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		b.Fatalf("inbound Start: %v", err)
	}
	port := uint16(in.LocalAddr().(*net.UDPAddr).Port)

	outRaw, err := NewOutbound(ctx, nil, logger, "tsubasa-bench-out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{
			Server:     "127.0.0.1",
			ServerPort: port,
		},
		Password: "tsubasa-bench-secret",
		Obfs:     true,
	})
	if err != nil {
		_ = inScope.Close()
		b.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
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

func BenchmarkTsubasaTCPStreamSmallPacketRTT(b *testing.B) {
	router := &benchTsubasaRouter{}
	out, cleanup := benchTsubasaStartPair(b, router)
	defer cleanup()

	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	conn, err := out.DialContext(dialCtx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 8080))
	cancel()
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	req := bytes.Repeat([]byte{'t'}, 64)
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
	reportTsubasaLatencyMetrics(b, samples)
}

func BenchmarkTsubasaTCPStreamBulkThroughput(b *testing.B) {
	const chunkSize = 256 * 1024
	router := &benchTsubasaRouter{sinkAckChunk: chunkSize}
	out, cleanup := benchTsubasaStartPair(b, router)
	defer cleanup()

	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	conn, err := out.DialContext(dialCtx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 8080))
	cancel()
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte{0xa5}, chunkSize)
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

func BenchmarkTsubasaUDPPacketRelay(b *testing.B) {
	const pktSize = 1024
	router := &benchTsubasaRouter{}
	out, cleanup := benchTsubasaStartPair(b, router)
	defer cleanup()

	dest := M.ParseSocksaddrHostPort("127.0.0.1", 5353)
	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	rawPC, err := out.ListenPacket(dialCtx, dest)
	cancel()
	if err != nil {
		b.Fatalf("ListenPacket: %v", err)
	}
	defer rawPC.Close()

	pc, ok := rawPC.(N.NetPacketConn)
	if !ok {
		b.Fatalf("ListenPacket returned %T, want N.NetPacketConn", rawPC)
	}

	payload := bytes.Repeat([]byte{'u'}, pktSize)
	warmWrite := buf.NewPacket()
	_, _ = warmWrite.Write(payload)
	if err := pc.WritePacket(warmWrite, dest); err != nil {
		b.Fatalf("warmup WritePacket: %v", err)
	}
	warmRead := buf.NewPacket()
	if _, err := pc.ReadPacket(warmRead); err != nil {
		warmRead.Release()
		b.Fatalf("warmup ReadPacket: %v", err)
	}
	if warmRead.Len() != pktSize {
		got := warmRead.Len()
		warmRead.Release()
		b.Fatalf("warmup ReadPacket len = %d, want %d", got, pktSize)
	}
	warmRead.Release()

	samples := make([]int64, b.N)
	b.ReportAllocs()
	b.SetBytes(pktSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		wb := buf.NewPacket()
		_, _ = wb.Write(payload)
		if err := pc.WritePacket(wb, dest); err != nil {
			b.Fatal(err)
		}
		rb := buf.NewPacket()
		if _, err := pc.ReadPacket(rb); err != nil {
			rb.Release()
			b.Fatal(err)
		}
		rb.Release()
		samples[i] = time.Since(t0).Nanoseconds()
	}
	b.StopTimer()
	reportTsubasaLatencyMetrics(b, samples)
}

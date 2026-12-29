package baidu

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func reportBaiduLatencyMetrics(b *testing.B, samples []int64) {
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

func benchBaiduMockGateway(b *testing.B, handle func(net.Conn, *bufio.Reader)) (M.Socksaddr, func()) {
	b.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	var workers sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			workers.Add(1)
			go func(c net.Conn) {
				defer workers.Done()
				defer c.Close()
				reader := bufio.NewReaderSize(c, 4096)
				for {
					line, err := reader.ReadSlice('\n')
					if err != nil {
						return
					}
					if len(line) == 2 && line[0] == '\r' && line[1] == '\n' {
						break
					}
				}
				handle(c, reader)
			}(conn)
		}
	}()
	cleanup := func() {
		_ = ln.Close()
		<-acceptDone
		workers.Wait()
	}
	return M.SocksaddrFromNet(ln.Addr()), cleanup
}

func benchBaiduNewOutbound(b *testing.B, gateway M.Socksaddr) *Outbound {
	b.Helper()
	raw, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "baidu-bench", option.BaiduOutboundOptions{
		ServerOptions: option.ServerOptions{
			Server:     gateway.AddrString(),
			ServerPort: gateway.Port,
		},
		Host:      "gateway.example:443",
		UserAgent: "baiduboxapp",
		Secret:    testSecret,
	})
	if err != nil {
		b.Fatalf("NewOutbound: %v", err)
	}
	return raw.(*Outbound)
}

func BenchmarkBaiduCONNECTHandshake(b *testing.B) {
	reply := []byte("HTTP/1.1 200 Connection Established\r\n\r\n")
	gateway, cleanup := benchBaiduMockGateway(b, func(conn net.Conn, reader *bufio.Reader) {
		if _, err := conn.Write(reply); err != nil {
			return
		}
		var drain [1]byte
		_, _ = reader.Read(drain[:])
	})
	defer cleanup()

	client := benchBaiduNewOutbound(b, gateway)
	ctx := context.Background()
	dest := M.ParseSocksaddrHostPort("www.example.test", 443)

	// Warm up one handshake.
	warmConn, err := client.DialContext(ctx, N.NetworkTCP, dest)
	if err != nil {
		b.Fatalf("warmup DialContext: %v", err)
	}
	if tc, ok := N.UnwrapWriter(warmConn).(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = warmConn.Close()

	samples := make([]int64, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		conn, err := client.DialContext(ctx, N.NetworkTCP, dest)
		if err != nil {
			b.Fatal(err)
		}
		samples[i] = time.Since(t0).Nanoseconds()
		// Avoid ephemeral port TIME_WAIT exhaustion across repeated benchmark runs.
		if tc, ok := N.UnwrapWriter(conn).(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = conn.Close()
	}
	b.StopTimer()
	reportBaiduLatencyMetrics(b, samples)
}

type benchBaiduMemConn struct {
	reply  []byte
	offset int
}

func (c *benchBaiduMemConn) reset() {
	c.offset = 0
}

func (c *benchBaiduMemConn) Read(p []byte) (int, error) {
	if c.offset >= len(c.reply) {
		return 0, io.EOF
	}
	n := copy(p, c.reply[c.offset:])
	c.offset += n
	return n, nil
}

func (c *benchBaiduMemConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *benchBaiduMemConn) Close() error                     { return nil }
func (c *benchBaiduMemConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *benchBaiduMemConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *benchBaiduMemConn) SetDeadline(time.Time) error      { return nil }
func (c *benchBaiduMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *benchBaiduMemConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkBaiduCONNECTProtocol(b *testing.B) {
	ctx := context.Background()
	dest := M.ParseSocksaddrHostPort("www.example.test", 443)
	mc := &benchBaiduMemConn{
		reply: []byte("HTTP/1.1 200 Connection Established\r\nProxy-Agent: test\r\n\r\n"),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mc.reset()
		conn, err := connect(ctx, mc, dest, "gateway.example:443", "baiduboxapp", testSecret, defaultTimeout)
		if err != nil {
			b.Fatal(err)
		}
		_ = conn.Close()
	}
	b.StopTimer()
}

func BenchmarkBaiduTCPStreamSmallPacketRTT(b *testing.B) {
	reply := []byte("HTTP/1.1 200 Connection Established\r\n\r\n")
	gateway, cleanup := benchBaiduMockGateway(b, func(conn net.Conn, reader *bufio.Reader) {
		if _, err := conn.Write(reply); err != nil {
			return
		}
		_, _ = io.Copy(conn, reader)
	})
	defer cleanup()

	client := benchBaiduNewOutbound(b, gateway)
	conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("www.example.test", 443))
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()
	if tc, ok := N.UnwrapWriter(conn).(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	req := bytes.Repeat([]byte{'b'}, 64)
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
	reportBaiduLatencyMetrics(b, samples)
}

func BenchmarkBaiduTCPStreamBulkThroughput(b *testing.B) {
	const chunkSize = 256 * 1024
	reply := []byte("HTTP/1.1 200 Connection Established\r\n\r\n")
	gateway, cleanup := benchBaiduMockGateway(b, func(conn net.Conn, reader *bufio.Reader) {
		if _, err := conn.Write(reply); err != nil {
			return
		}
		scratch := make([]byte, 64*1024)
		var ack [1]byte
		ack[0] = 1
		for {
			remaining := chunkSize
			for remaining > 0 {
				toRead := min(remaining, len(scratch))
				n, err := reader.Read(scratch[:toRead])
				remaining -= n
				if err != nil {
					return
				}
			}
			if _, err := conn.Write(ack[:]); err != nil {
				return
			}
		}
	})
	defer cleanup()

	client := benchBaiduNewOutbound(b, gateway)
	conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("www.example.test", 443))
	if err != nil {
		b.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte{0x6c}, chunkSize)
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

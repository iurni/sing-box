package mieru

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"google.golang.org/protobuf/proto"
)

func TestValidateMieruOutbound(t *testing.T) {
	valid := option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Transport:     "TCP", UserName: "test", Password: "test-password",
	}
	cases := []struct {
		name   string
		change func(*option.MieruOutboundOptions)
		valid  bool
	}{
		{"valid", func(o *option.MieruOutboundOptions) {}, true},
		{"udp", func(o *option.MieruOutboundOptions) { o.Transport = "UDP" }, true},
		{"ranges", func(o *option.MieruOutboundOptions) { o.ServerPort = 0; o.ServerPortRanges = []string{"100-200"} }, true},
		{"missing server", func(o *option.MieruOutboundOptions) { o.Server = "" }, false},
		{"missing port", func(o *option.MieruOutboundOptions) { o.ServerPort = 0 }, false},
		{"range suffix", func(o *option.MieruOutboundOptions) { o.ServerPortRanges = []string{"100-200junk"} }, false},
		{"bad range", func(o *option.MieruOutboundOptions) { o.ServerPortRanges = []string{"200-100"} }, false},
		{"invalid transport", func(o *option.MieruOutboundOptions) { o.Transport = "tcp" }, false},
		{"missing credentials", func(o *option.MieruOutboundOptions) { o.Password = "" }, false},
		{"invalid multiplexing", func(o *option.MieruOutboundOptions) { o.Multiplexing = "HIGH" }, false},
		{"invalid traffic pattern", func(o *option.MieruOutboundOptions) { o.TrafficPattern = "%" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := valid
			tc.change(&o)
			err := validateMieruOptions(o)
			if (err == nil) != tc.valid {
				t.Fatalf("validation error: %v", err)
			}
		})
	}
}

func TestValidateMieruInbound(t *testing.T) {
	options := option.MieruInboundOptions{ListenPort: 12345, Transport: "TCP", Users: []option.MieruUser{{Name: "test", Password: "test-password"}}}
	if _, _, err := buildMieruServerConfig(nil, options); err != nil {
		t.Fatal(err)
	}
	options.ListenPort = 0
	if _, _, err := buildMieruServerConfig(nil, options); err == nil {
		t.Fatal("missing port accepted")
	}
	options.ListenPort = 12345
	options.Users[0].Password = ""
	if _, _, err := buildMieruServerConfig(nil, options); err == nil {
		t.Fatal("missing password accepted")
	}
}

func TestValidateMieruV341TCPFragmentTrafficPattern(t *testing.T) {
	pattern := mierutp.Encode(&mierupb.TrafficPattern{
		TcpFragment: &mierupb.TCPFragment{
			Enable:       proto.Bool(true),
			MaxSleepMs:   proto.Int32(10),
			Target:       mierupb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_FIRST_WRITE.Enum(),
			MinLen:       proto.Int32(16),
			MaxLen:       proto.Int32(64),
			MaxFragments: proto.Int32(4),
		},
	})
	if pattern == "" {
		t.Fatal("encoded traffic pattern is empty")
	}

	outboundOptions := option.MieruOutboundOptions{
		ServerOptions:  option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Transport:      "TCP",
		UserName:       "test",
		Password:       "test-password",
		TrafficPattern: pattern,
	}
	if err := validateMieruOptions(outboundOptions); err != nil {
		t.Fatalf("outbound rejected v3.41.0 TCP fragment traffic pattern: %v", err)
	}

	inboundOptions := option.MieruInboundOptions{
		ListenPort:     12345,
		Transport:      "TCP",
		Users:          []option.MieruUser{{Name: "test", Password: "test-password"}},
		TrafficPattern: pattern,
	}
	serverConfig, _, err := buildMieruServerConfig(nil, inboundOptions)
	if err != nil {
		t.Fatalf("inbound rejected v3.41.0 TCP fragment traffic pattern: %v", err)
	}
	if serverConfig.Config.GetTrafficPattern().GetTcpFragment().GetTarget() != mierupb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_FIRST_WRITE {
		t.Fatalf("unexpected TCPFragment target: %v", serverConfig.Config.GetTrafficPattern().GetTcpFragment().GetTarget())
	}
}

func TestMieruOutboundLifecycle(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-test")
	rawOut, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Transport:     "TCP",
		UserName:      "test-user",
		Password:      "test-password",
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out, ok := rawOut.(*Outbound)
	if !ok {
		t.Fatalf("NewOutbound returned %T, want *Outbound", rawOut)
	}
	// NewOutbound must not start the mieru client so checkConfig / sing-box check never leaks goroutines.
	if out.client.IsRunning() {
		t.Fatal("mieru client started during NewOutbound before adapter.StartStateStart")
	}
	scope := adapter.NewScope(context.Background(), logger)
	if err := scope.Start("outbound/mieru[mieru-out]", out, adapter.StartStateInitialize); err != nil {
		t.Fatalf("Start(Initialize): %v", err)
	}
	if out.client.IsRunning() {
		t.Fatal("mieru client started during StartStateInitialize")
	}
	if err := scope.Start("outbound/mieru[mieru-out]", out, adapter.StartStateStart); err != nil {
		t.Fatalf("Start(Start): %v", err)
	}
	if !out.client.IsRunning() {
		t.Fatal("mieru client is not running after StartStateStart")
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}
	if out.client.IsRunning() {
		t.Fatal("mieru client still running after scope.Close")
	}
	if err := out.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got %v", err)
	}
}

type countingStreamConn struct {
	net.Conn
	readCalls        atomic.Int64
	readDeadlineSets atomic.Int64
}

func (c *countingStreamConn) Read(p []byte) (int, error) {
	c.readCalls.Add(1)
	return c.Conn.Read(p)
}

func (c *countingStreamConn) SetReadDeadline(t time.Time) error {
	c.readDeadlineSets.Add(1)
	return c.Conn.SetReadDeadline(t)
}

func TestMieruBufferedConnCoalescesReadsAndDeadlines(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	serverReady := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			serverReady <- conn
		}
	}()

	rawClient, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer rawClient.Close()
	server := <-serverReady
	defer server.Close()

	// Write 32 simulated segments (48B meta + 16B pad + 1024B payload + 8B pad = 1096B each).
	const (
		segments  = 32
		segSize   = 48 + 16 + 1024 + 8
		totalSize = segments * segSize
	)
	sent := bytes.Repeat([]byte("A"), totalSize)
	go func() {
		_, _ = server.Write(sent)
	}()

	counted := &countingStreamConn{Conn: rawClient}
	buffered := newMieruBufferedConn(counted)

	partMeta := make([]byte, 48)
	partPad1 := make([]byte, 16)
	partBody := make([]byte, 1024)
	partPad2 := make([]byte, 8)
	for i := range segments {
		if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatalf("segment %d SetReadDeadline: %v", i, err)
		}
		for _, part := range [][]byte{partMeta, partPad1, partBody, partPad2} {
			if _, err := io.ReadFull(buffered, part); err != nil {
				t.Fatalf("segment %d ReadFull(%d): %v", i, len(part), err)
			}
		}
		if err := buffered.SetReadDeadline(time.Time{}); err != nil {
			t.Fatalf("segment %d clear deadline: %v", i, err)
		}
	}

	// Without buffering this would take 128 Read calls and 64 SetReadDeadline calls.
	if got := counted.readCalls.Load(); got > 16 {
		t.Fatalf("readCalls = %d, expected coalesced reads <= 16", got)
	}
	if got := counted.readDeadlineSets.Load(); got > 16 {
		t.Fatalf("readDeadlineSets = %d, expected lazy deadlines <= 16", got)
	}

	// Verify real read timeout fires when buffer is empty.
	if err := buffered.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	one := make([]byte, 1)
	if _, err := buffered.Read(one); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read on empty stream with short deadline err = %v, want os.ErrDeadlineExceeded", err)
	}

	// Verify concurrent SetDeadline(time.Now()) wakes up an in-flight blocked Read.
	if err := buffered.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, readErr := buffered.Read(one)
		readDone <- readErr
	}()
	time.Sleep(15 * time.Millisecond)
	if err := buffered.SetDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case readErr := <-readDone:
		if !errors.Is(readErr, os.ErrDeadlineExceeded) {
			t.Fatalf("unblocked Read err = %v, want os.ErrDeadlineExceeded", readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked Read was not woken by SetDeadline(time.Now())")
	}
}

type memoryStreamConn struct {
	bytes.Buffer
}

func (c *memoryStreamConn) Close() error                     { return nil }
func (c *memoryStreamConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *memoryStreamConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *memoryStreamConn) SetDeadline(time.Time) error      { return nil }
func (c *memoryStreamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memoryStreamConn) SetWriteDeadline(time.Time) error { return nil }

func TestMieruPacketConnRoundTripAndHeadroom(t *testing.T) {
	stream := &memoryStreamConn{}
	pc := newMieruPacketConn(stream)

	// Verify bufio.NewPacketConn returns *mieruPacketConn directly so headroom is preserved.
	if wrapped := bufio.NewPacketConn(pc); wrapped != pc {
		t.Fatalf("bufio.NewPacketConn(pc) = %T, want original *mieruPacketConn", wrapped)
	}
	if got := N.CalculateFrontHeadroom(pc); got != mieruFrameHeaderLen+mieruSocks5HeaderLen+M.MaxSocksaddrLength {
		t.Fatalf("FrontHeadroom = %d, want %d", got, mieruFrameHeaderLen+mieruSocks5HeaderLen+M.MaxSocksaddrLength)
	}
	if got := N.CalculateRearHeadroom(pc); got != mieruFrameTrailerLen {
		t.Fatalf("RearHeadroom = %d, want %d", got, mieruFrameTrailerLen)
	}
	if got := N.CalculateReaderOverhead(pc); got != mieruSocks5HeaderLen+M.MaxSocksaddrLength+mieruFrameTrailerLen {
		t.Fatalf("ReaderOverhead = %d, want %d", got, mieruSocks5HeaderLen+M.MaxSocksaddrLength+mieruFrameTrailerLen)
	}

	destinations := []M.Socksaddr{
		M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 53),
		M.SocksaddrFrom(netip.MustParseAddr("2001:db8::42"), 443),
		M.SocksaddrFrom(netip.MustParseAddr("::ffff:198.51.100.20"), 8080),
		M.ParseSocksaddrHostPort("udp.example.test", 5353),
	}
	payloads := [][]byte{
		[]byte("mieru-udp-payload-0123456789"),
		{}, // RFC 8085 zero-length UDP datagram
	}

	for _, payload := range payloads {
		for _, withHeadroom := range []bool{true, false} {
			for _, destination := range destinations {
				var buffer *buf.Buffer
				if withHeadroom {
					buffer = buf.NewSize(pc.FrontHeadroom() + len(payload) + pc.RearHeadroom())
					buffer.Resize(pc.FrontHeadroom(), 0)
				} else {
					buffer = buf.NewSize(len(payload))
				}
				if _, err := buffer.Write(payload); err != nil {
					t.Fatal(err)
				}
				if err := pc.WritePacket(buffer, destination); err != nil {
					t.Fatalf("WritePacket(%v, headroom=%v, len=%d): %v", destination, withHeadroom, len(payload), err)
				}

				readBuf := buf.NewPacket()
				gotDest, err := pc.ReadPacket(readBuf)
				if err != nil {
					readBuf.Release()
					t.Fatalf("ReadPacket(%v, headroom=%v, len=%d): %v", destination, withHeadroom, len(payload), err)
				}
				gotPayload := append([]byte(nil), readBuf.Bytes()...)
				readBuf.Release()

				if gotDest != destination.Unwrap() {
					t.Fatalf("destination = %v, want %v", gotDest, destination.Unwrap())
				}
				if !bytes.Equal(gotPayload, payload) {
					t.Fatalf("payload = %q, want %q", gotPayload, payload)
				}
			}
		}
	}

	// Exercise ReadFrom/WriteTo and tight buffer fallback.
	dest := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 5353)
	msg := []byte("exact-fit-payload")
	if n, err := pc.WriteTo(msg, dest.UDPAddr()); err != nil || n != len(msg) {
		t.Fatalf("WriteTo = (%d, %v), want (%d, nil)", n, err, len(msg))
	}
	tight := make([]byte, len(msg))
	n, from, err := pc.ReadFrom(tight)
	if err != nil {
		t.Fatalf("ReadFrom tight buffer: %v", err)
	}
	if !bytes.Equal(tight[:n], msg) || M.SocksaddrFromNet(from).Unwrap() != dest {
		t.Fatalf("ReadFrom got (%q, %v), want (%q, %v)", tight[:n], from, msg, dest)
	}

	// Exercise mieruBoundPacketConn (DialContext("udp")).
	bound := newMieruBoundPacketConn(stream, dest)
	wBuf := buf.NewSize(bound.FrontHeadroom() + len(msg) + bound.RearHeadroom())
	wBuf.Resize(bound.FrontHeadroom(), 0)
	_, _ = wBuf.Write(msg)
	if err := bound.WriteBuffer(wBuf); err != nil {
		t.Fatalf("bound WriteBuffer: %v", err)
	}
	rBuf := buf.NewPacket()
	defer rBuf.Release()
	if err := bound.ReadBuffer(rBuf); err != nil {
		t.Fatalf("bound ReadBuffer: %v", err)
	}
	if !bytes.Equal(rBuf.Bytes(), msg) {
		t.Fatalf("bound payload = %q, want %q", rBuf.Bytes(), msg)
	}

	invalidBuf := buf.NewSize(4)
	if err := pc.WritePacket(invalidBuf, M.Socksaddr{}); err == nil {
		t.Fatal("expected error for invalid destination")
	}
}

func TestMieruPacketConnInteropWithUpstream(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ours := newMieruPacketConn(c1)
	upstream := mierucommon.NewUDPAssociateWrapper(
		mierucommon.NewPacketOverStreamTunnel(c2),
		mierucommon.UDPAssociateReadFromFQDN{},
	)

	cases := []struct {
		name    string
		dest    M.Socksaddr
		payload []byte
	}{
		{"ipv4", M.SocksaddrFrom(netip.MustParseAddr("198.51.100.7"), 53), []byte("dns-query-bytes")},
		{"ipv6", M.SocksaddrFrom(netip.MustParseAddr("2001:db8::99"), 443), []byte("quic-initial-packet")},
		{"empty", M.SocksaddrFrom(netip.MustParseAddr("198.51.100.8"), 1234), []byte{}},
	}

	for _, tc := range cases {
		t.Run("ours_to_upstream/"+tc.name, func(t *testing.T) {
			errCh := make(chan error, 1)
			go func() {
				b := buf.NewSize(ours.FrontHeadroom() + len(tc.payload) + ours.RearHeadroom())
				b.Resize(ours.FrontHeadroom(), 0)
				_, _ = b.Write(tc.payload)
				errCh <- ours.WritePacket(b, tc.dest)
			}()
			recv := make([]byte, 2048)
			n, addr, err := upstream.ReadFrom(recv)
			if err != nil {
				t.Fatalf("upstream ReadFrom: %v", err)
			}
			if writeErr := <-errCh; writeErr != nil {
				t.Fatalf("ours WritePacket: %v", writeErr)
			}
			if !bytes.Equal(recv[:n], tc.payload) {
				t.Fatalf("payload = %q, want %q", recv[:n], tc.payload)
			}
			if got := M.SocksaddrFromNet(addr).Unwrap(); got != tc.dest {
				t.Fatalf("addr = %v, want %v", got, tc.dest)
			}
		})

		t.Run("upstream_to_ours/"+tc.name, func(t *testing.T) {
			errCh := make(chan error, 1)
			go func() {
				_, writeErr := upstream.WriteTo(tc.payload, tc.dest.UDPAddr())
				errCh <- writeErr
			}()
			b := buf.NewPacket()
			defer b.Release()
			gotDest, err := ours.ReadPacket(b)
			if err != nil {
				t.Fatalf("ours ReadPacket: %v", err)
			}
			if writeErr := <-errCh; writeErr != nil {
				t.Fatalf("upstream WriteTo: %v", writeErr)
			}
			if !bytes.Equal(b.Bytes(), tc.payload) {
				t.Fatalf("payload = %q, want %q", b.Bytes(), tc.payload)
			}
			if gotDest != tc.dest {
				t.Fatalf("addr = %v, want %v", gotDest, tc.dest)
			}
		})
	}
}

type discardStreamConn struct{}

func (c *discardStreamConn) Read(p []byte) (int, error)       { return 0, io.EOF }
func (c *discardStreamConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *discardStreamConn) Close() error                     { return nil }
func (c *discardStreamConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *discardStreamConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *discardStreamConn) SetDeadline(time.Time) error      { return nil }
func (c *discardStreamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *discardStreamConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkMieruPacketConnWritePacket(b *testing.B) {
	pc := newMieruPacketConn(&discardStreamConn{})
	destination := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 443)
	payload := make([]byte, 1200)
	front := pc.FrontHeadroom()
	rear := pc.RearHeadroom()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		buffer := buf.NewSize(front + len(payload) + rear)
		buffer.Resize(front, 0)
		_, _ = buffer.Write(payload)
		if err := pc.WritePacket(buffer, destination); err != nil {
			b.Fatal(err)
		}
	}
}

type repeatStreamConn struct {
	frame  []byte
	offset int
}

func (c *repeatStreamConn) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		copied := copy(p[n:], c.frame[c.offset:])
		n += copied
		c.offset += copied
		if c.offset == len(c.frame) {
			c.offset = 0
		}
	}
	return n, nil
}

func (c *repeatStreamConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *repeatStreamConn) Close() error                     { return nil }
func (c *repeatStreamConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *repeatStreamConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *repeatStreamConn) SetDeadline(time.Time) error      { return nil }
func (c *repeatStreamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *repeatStreamConn) SetWriteDeadline(time.Time) error { return nil }

func BenchmarkMieruPacketConnReadPacket(b *testing.B) {
	// Encode one realistic 1200B UDP frame once.
	capture := &memoryStreamConn{}
	encoder := newMieruPacketConn(capture)
	destination := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 443)
	payload := make([]byte, 1200)
	if _, err := encoder.WriteTo(payload, destination.UDPAddr()); err != nil {
		b.Fatal(err)
	}

	pc := newMieruPacketConn(&repeatStreamConn{frame: capture.Bytes()})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		buffer := buf.NewPacket()
		if _, err := pc.ReadPacket(buffer); err != nil {
			buffer.Release()
			b.Fatal(err)
		}
		buffer.Release()
	}
}

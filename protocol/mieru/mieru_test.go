package mieru

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/bufio/deadline"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	mieruclient "github.com/enfein/mieru/v3/apis/client"
	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
	mierumodel "github.com/enfein/mieru/v3/apis/model"
	mieruserver "github.com/enfein/mieru/v3/apis/server"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	mierustderror "github.com/enfein/mieru/v3/pkg/stderror"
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
		{"handshake no wait", func(o *option.MieruOutboundOptions) { o.HandshakeMode = "HANDSHAKE_NO_WAIT" }, true},
		{"handshake standard", func(o *option.MieruOutboundOptions) { o.HandshakeMode = "HANDSHAKE_STANDARD" }, true},
		{"valid mtu", func(o *option.MieruOutboundOptions) { o.MTU = 1400 }, true},
		{"missing server", func(o *option.MieruOutboundOptions) { o.Server = "" }, false},
		{"missing port", func(o *option.MieruOutboundOptions) { o.ServerPort = 0 }, false},
		{"range suffix", func(o *option.MieruOutboundOptions) { o.ServerPortRanges = []string{"100-200junk"} }, false},
		{"bad range", func(o *option.MieruOutboundOptions) { o.ServerPortRanges = []string{"200-100"} }, false},
		{"invalid transport", func(o *option.MieruOutboundOptions) { o.Transport = "tcp" }, false},
		{"missing credentials", func(o *option.MieruOutboundOptions) { o.Password = "" }, false},
		{"invalid multiplexing", func(o *option.MieruOutboundOptions) { o.Multiplexing = "HIGH" }, false},
		{"invalid handshake mode", func(o *option.MieruOutboundOptions) { o.HandshakeMode = "NO_WAIT" }, false},
		{"mtu too small", func(o *option.MieruOutboundOptions) { o.MTU = 1200 }, false},
		{"mtu too large", func(o *option.MieruOutboundOptions) { o.MTU = 1600 }, false},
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
	base := option.MieruInboundOptions{
		ListenOptions: option.ListenOptions{ListenPort: 12345},
		Transport:     "TCP",
		Users:         []option.MieruUser{{Name: "test", Password: "test-password"}},
	}
	if _, _, _, _, _, err := buildMieruServerConfig(base); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		change func(*option.MieruInboundOptions)
		valid  bool
	}{
		{"port ranges only", func(o *option.MieruInboundOptions) {
			o.ListenPort = 0
			o.ListenPortRanges = []string{"10000-10002"}
		}, true},
		{"valid mtu and idle timeout", func(o *option.MieruInboundOptions) {
			o.MTU = 1400
			o.TCPIdleTimeout = badoption.Duration(2 * time.Minute)
			o.UDPTimeout = option.UDPTimeoutCompat(30 * time.Second)
		}, true},
		{"missing port", func(o *option.MieruInboundOptions) { o.ListenPort = 0 }, false},
		{"missing password", func(o *option.MieruInboundOptions) {
			o.Users = []option.MieruUser{{Name: "test", Password: ""}}
		}, false},
		{"duplicate user", func(o *option.MieruInboundOptions) {
			o.Users = []option.MieruUser{{Name: "dup", Password: "a"}, {Name: "dup", Password: "b"}}
		}, false},
		{"deprecated proxy protocol", func(o *option.MieruInboundOptions) {
			//nolint:staticcheck
			o.ProxyProtocol = true
		}, false},
		{"bad port range", func(o *option.MieruInboundOptions) {
			o.ListenPort = 0
			o.ListenPortRanges = []string{"200-100"}
		}, false},
		{"mtu out of range", func(o *option.MieruInboundOptions) { o.MTU = 1000 }, false},
		{"tcp idle timeout too short", func(o *option.MieruInboundOptions) {
			o.TCPIdleTimeout = badoption.Duration(30 * time.Second)
		}, false},
		{"negative udp timeout", func(o *option.MieruInboundOptions) {
			o.UDPTimeout = option.UDPTimeoutCompat(-time.Second)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := base
			tc.change(&o)
			_, _, _, _, _, err := buildMieruServerConfig(o)
			if (err == nil) != tc.valid {
				t.Fatalf("buildMieruServerConfig error = %v, want valid=%v", err, tc.valid)
			}
		})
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
		ListenOptions:  option.ListenOptions{ListenPort: 12345},
		Transport:      "TCP",
		Users:          []option.MieruUser{{Name: "test", Password: "test-password"}},
		TrafficPattern: pattern,
	}
	serverConfig, _, _, _, _, err := buildMieruServerConfig(inboundOptions)
	if err != nil {
		t.Fatalf("inbound rejected v3.41.0 TCP fragment traffic pattern: %v", err)
	}
	if serverConfig.GetTrafficPattern().GetTcpFragment().GetTarget() != mierupb.TCPFragmentTarget_TCP_FRAGMENT_TARGET_FIRST_WRITE {
		t.Fatalf("unexpected TCPFragment target: %v", serverConfig.GetTrafficPattern().GetTcpFragment().GetTarget())
	}
}

func TestMieruOutboundLifecycleAndOptions(t *testing.T) {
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
	// Mux must be created lazily so sing-box check and idle selector nodes never leak goroutines.
	if out.hasActiveMux() {
		t.Fatal("mieru mux started during NewOutbound")
	}
	if !out.MultiplexEnabled() {
		t.Fatal("MultiplexEnabled() = false, want true by default")
	}

	scope := adapter.NewScope(context.Background(), logger)
	if err := scope.Start("outbound/mieru[mieru-out]", out, adapter.StartStateInitialize); err != nil {
		t.Fatalf("Start(Initialize): %v", err)
	}
	if out.hasActiveMux() {
		t.Fatal("mieru mux started during StartStateInitialize")
	}
	if err := scope.Start("outbound/mieru[mieru-out]", out, adapter.StartStateStart); err != nil {
		t.Fatalf("Start(Start): %v", err)
	}
	if out.hasActiveMux() {
		t.Fatal("mieru mux should remain lazy during StartStateStart until first dial")
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("second Close should be idempotent, got %v", err)
	}
	if _, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("DialContext after Close err = %v, want net.ErrClosed", err)
	}

	// MULTIPLEXING_OFF disables OutboundWithMultiplex and Network restricts tcp/udp.
	rawTCPOnly, err := NewOutbound(context.Background(), nil, logger, "mieru-tcp-only", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Network:       "tcp",
		Transport:     "TCP",
		UserName:      "test-user",
		Password:      "test-password",
		Multiplexing:  "MULTIPLEXING_OFF",
	})
	if err != nil {
		t.Fatalf("NewOutbound tcp-only: %v", err)
	}
	tcpOnly := rawTCPOnly.(*Outbound)
	if tcpOnly.MultiplexEnabled() {
		t.Fatal("MultiplexEnabled() = true for MULTIPLEXING_OFF, want false")
	}
	if _, err := tcpOnly.ListenPacket(context.Background(), M.ParseSocksaddrHostPort("127.0.0.1", 53)); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("ListenPacket on tcp-only outbound err = %v, want os.ErrInvalid", err)
	}
	if _, err := tcpOnly.DialContext(context.Background(), N.NetworkUDP, M.ParseSocksaddrHostPort("127.0.0.1", 53)); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("DialContext(udp) on tcp-only outbound err = %v, want os.ErrInvalid", err)
	}
	_ = tcpOnly.Close()

	// Invalid detour must be caught at StartStateStart via dialer.InitializeDetour.
	ctx := service.ContextWith[adapter.OutboundManager](context.Background(), fakeOutboundManager{})
	rawBadDetour, err := NewOutbound(ctx, nil, logger, "mieru-bad-detour", option.MieruOutboundOptions{
		DialerOptions: option.DialerOptions{Detour: "missing-detour"},
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Transport:     "TCP",
		UserName:      "test-user",
		Password:      "test-password",
	})
	if err != nil {
		t.Fatalf("NewOutbound bad-detour: %v", err)
	}
	badScope := adapter.NewScope(ctx, logger)
	if err := badScope.Start("outbound/mieru[mieru-bad-detour]", rawBadDetour.(*Outbound), adapter.StartStateStart); err == nil {
		t.Fatal("expected Start(StartStateStart) to fail for missing detour")
	}
	_ = badScope.Close()
}

type fakeOutboundManager struct {
	adapter.OutboundManager
}

func (fakeOutboundManager) Outbound(string) (adapter.Outbound, bool) {
	return nil, false
}

// wipeDeadlineConn mimics mieru *protocol.Session's deadline-clearing and
// stderror.ErrTimeout return semantics to test mieruSessionConn translation.
type wipeDeadlineConn struct {
	net.Conn
	mu               sync.Mutex
	readDeadline     time.Time
	writeDeadline    time.Time
	readTimeoutOnce  bool
	writeTimeoutOnce bool
	reads            int
	sawDeadlines     []time.Time
}

func (c *wipeDeadlineConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	d := c.readDeadline
	c.readDeadline = time.Time{} // mimic Session.Read clearing readDeadline
	c.sawDeadlines = append(c.sawDeadlines, d)
	c.reads++
	to := c.readTimeoutOnce
	c.readTimeoutOnce = false
	c.mu.Unlock()
	if to {
		return 0, mierustderror.ErrTimeout
	}
	if len(p) > 0 {
		p[0] = 'x'
		return 1, nil
	}
	return 0, nil
}

func (c *wipeDeadlineConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writeDeadline = time.Time{} // mimic Session.Write clearing writeDeadline
	to := c.writeTimeoutOnce
	c.writeTimeoutOnce = false
	c.mu.Unlock()
	if to {
		return 0, mierustderror.ErrTimeout
	}
	return len(p), nil
}

func (c *wipeDeadlineConn) Close() error         { return nil }
func (c *wipeDeadlineConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c *wipeDeadlineConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }
func (c *wipeDeadlineConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}
func (c *wipeDeadlineConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	return nil
}
func (c *wipeDeadlineConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

func TestMieruSessionConnDeadlinesAndTimeoutTranslation(t *testing.T) {
	mock := &wipeDeadlineConn{readTimeoutOnce: true, writeTimeoutOnce: true}
	var closed atomic.Int32
	sc := newMieruSessionConn(mock, func() { closed.Add(1) })

	future := time.Now().Add(time.Minute)
	if err := sc.SetReadDeadline(future); err != nil {
		t.Fatal(err)
	}
	buf1 := make([]byte, 1)
	if _, err := sc.Read(buf1); !errors.Is(err, os.ErrDeadlineExceeded) || !E.IsTimeout(err) {
		t.Fatalf("first Read err = %v, want os.ErrDeadlineExceeded / E.IsTimeout", err)
	}
	// Second Read must STILL see the persisted deadline even though mock wiped it.
	if n, err := sc.Read(buf1); err != nil || n != 1 {
		t.Fatalf("second Read = (%d, %v), want (1, nil)", n, err)
	}
	if len(mock.sawDeadlines) != 2 || mock.sawDeadlines[1].IsZero() {
		t.Fatalf("second Read did not preserve persistent deadline: %v", mock.sawDeadlines)
	}
	// Past deadline fails immediately without touching underlying Read.
	if err := sc.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Read(buf1); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expired Read err = %v, want os.ErrDeadlineExceeded", err)
	}
	if mock.reads != 2 {
		t.Fatalf("underlying Read called %d times, want 2", mock.reads)
	}
	// Write translates stderror.ErrTimeout too.
	if _, err := sc.Write([]byte("a")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write err = %v, want os.ErrDeadlineExceeded", err)
	}
	// ReadBuffer preserves n > 0 bytes returned alongside io.EOF (matching bufio.ExtendedReaderWrapper).
	eofConn := newMieruSessionConn(&eofWithDataConn{data: []byte("tail")}, nil)
	rb := buf.NewSize(16)
	defer rb.Release()
	if err := eofConn.ReadBuffer(rb); err != nil {
		t.Fatalf("ReadBuffer with (n>0, io.EOF) err = %v, want nil", err)
	}
	if string(rb.Bytes()) != "tail" {
		t.Fatalf("ReadBuffer got %q, want tail", rb.Bytes())
	}
	rb.Reset()
	if err := eofConn.ReadBuffer(rb); !errors.Is(err, io.EOF) {
		t.Fatalf("second ReadBuffer err = %v, want io.EOF", err)
	}
	// Verify deadline wrapper contract: mieru Session.Read snapshots readDeadline
	// on entry and cannot be woken by concurrent SetReadDeadline.
	if !deadline.NeedAdditionalReadDeadline(sc) {
		t.Fatal("expected deadline.NeedAdditionalReadDeadline(mieruSessionConn) == true")
	}
	early := newMieruEarlyConn(sc, []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0, 80})
	if !deadline.NeedAdditionalReadDeadline(early) {
		t.Fatal("expected deadline.NeedAdditionalReadDeadline(mieruEarlyConn) == true")
	}
	// onClose fires exactly once across multiple Close calls.
	_ = sc.Close()
	_ = sc.Close()
	if got := closed.Load(); got != 1 {
		t.Fatalf("onClose fired %d times, want 1", got)
	}
}

type eofWithDataConn struct {
	net.Conn
	data []byte
	done bool
}

func (c *eofWithDataConn) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	c.done = true
	return copy(p, c.data), io.EOF
}
func (c *eofWithDataConn) SetReadDeadline(time.Time) error { return nil }

func TestMieruEarlyConnClientFirstServerFirstAndPartialReply(t *testing.T) {
	dest := M.ParseSocksaddrHostPort("example.test", 443)
	reqBytes, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, dest)
	if err != nil {
		t.Fatal(err)
	}

	// Verify wire compatibility with upstream mierumodel.Request.ReadFromSocks5.
	var parsed mierumodel.Request
	if err := parsed.ReadFromSocks5(bytes.NewReader(reqBytes)); err != nil {
		t.Fatalf("upstream Request.ReadFromSocks5: %v", err)
	}
	if parsed.Command != mieruconstant.Socks5ConnectCmd || parsed.DstAddr.FQDN != "example.test" || parsed.DstAddr.Port != 443 {
		t.Fatalf("parsed request = %+v, want CONNECT example.test:443", parsed)
	}

	t.Run("client_first_single_write_and_replaceable", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		early := newMieruEarlyConn(newMieruSessionConn(c1, nil), reqBytes)
		if !early.NeedHandshakeForWrite() || !early.NeedHandshakeForRead() {
			t.Fatal("expected NeedHandshakeForWrite/NeedHandshakeForRead before first write/read")
		}
		if early.FrontHeadroom() != len(reqBytes) {
			t.Fatalf("FrontHeadroom = %d, want %d", early.FrontHeadroom(), len(reqBytes))
		}

		firstWrite := make(chan []byte, 1)
		go func() {
			raw := make([]byte, 256)
			n, rErr := c2.Read(raw)
			if rErr != nil {
				return
			}
			firstWrite <- append([]byte(nil), raw[:n]...)
			_ = writeSocks5SuccessResponse(c2)
			_, _ = c2.Write([]byte("pong"))
		}()

		wBuf := buf.NewSize(early.FrontHeadroom() + 4)
		wBuf.Resize(early.FrontHeadroom(), 0)
		_, _ = wBuf.Write([]byte("ping"))
		if err := early.WriteBuffer(wBuf); err != nil {
			t.Fatalf("WriteBuffer: %v", err)
		}
		if early.NeedHandshakeForWrite() || !early.WriterReplaceable() {
			t.Fatal("expected writer handshake complete after WriteBuffer")
		}
		gotWire := <-firstWrite
		if !bytes.Equal(gotWire, append(append([]byte(nil), reqBytes...), []byte("ping")...)) {
			t.Fatalf("first wire chunk = %x, want req+ping", gotWire)
		}

		reply := make([]byte, 4)
		if _, err := io.ReadFull(early, reply); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if string(reply) != "pong" {
			t.Fatalf("reply = %q, want pong", reply)
		}
		if early.NeedHandshakeForRead() || !early.ReaderReplaceable() {
			t.Fatal("expected reader handshake complete and ReaderReplaceable after SOCKS5 response consumed")
		}
	})

	t.Run("server_first_via_write_nil", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		early := newMieruEarlyConn(newMieruSessionConn(c1, nil), reqBytes)
		go func() {
			cmd, d, rErr := readSocks5Request(c2)
			if rErr != nil || cmd != mieruconstant.Socks5ConnectCmd || d != dest {
				return
			}
			_ = writeSocks5SuccessResponse(c2)
			_, _ = c2.Write([]byte("SSH-2.0-test\r\n"))
		}()

		if n, err := early.Write(nil); err != nil || n != 0 {
			t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
		}
		banner := make([]byte, 14)
		if _, err := io.ReadFull(early, banner); err != nil {
			t.Fatalf("ReadFull banner: %v", err)
		}
		if string(banner) != "SSH-2.0-test\r\n" {
			t.Fatalf("banner = %q", banner)
		}
	})

	t.Run("server_first_direct_read_before_write", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		early := newMieruEarlyConn(newMieruSessionConn(c1, nil), reqBytes)
		go func() {
			_, _, rErr := readSocks5Request(c2)
			if rErr != nil {
				return
			}
			// Trickle SOCKS5 response byte-by-byte with delay to also test partial read across timeout.
			resp := []byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
			_, _ = c2.Write(resp[:3])
			time.Sleep(40 * time.Millisecond)
			_, _ = c2.Write(resp[3:])
			_, _ = c2.Write([]byte("HELLO"))
		}()

		// First Read triggers req flush, reads 3 bytes of SOCKS5 reply, then times out cleanly.
		_ = early.SetReadDeadline(time.Now().Add(15 * time.Millisecond))
		out := make([]byte, 5)
		if _, err := early.Read(out); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("first Read err = %v, want os.ErrDeadlineExceeded", err)
		}
		// Retry Read resumes SOCKS5 reply cleanly without losing the first 3 bytes.
		_ = early.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(early, out); err != nil {
			t.Fatalf("second ReadFull err = %v", err)
		}
		if string(out) != "HELLO" {
			t.Fatalf("payload = %q, want HELLO", out)
		}
	})

	t.Run("server_socks5_error_reply", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		early := newMieruEarlyConn(newMieruSessionConn(c1, nil), reqBytes)
		go func() {
			_, _, _ = readSocks5Request(c2)
			_, _ = c2.Write([]byte{0x05, mieruconstant.Socks5ReplyConnectionRefused, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		}()

		if _, err := early.Read(make([]byte, 8)); err == nil {
			t.Fatal("expected error for non-zero SOCKS5 reply")
		}
	})

	t.Run("server_socks5_reply_with_eof", func(t *testing.T) {
		var rErr socks5ResponseReader
		err := rErr.readFrom(&eofAtEndReader{data: []byte{0x05, mieruconstant.Socks5ReplyConnectionRefused, 0x00, 0x01, 0, 0, 0, 0, 0, 0}})
		if err == nil || !strings.Contains(err.Error(), "socks5 error code 5") {
			t.Fatalf("readFrom error reply with EOF = %v, want socks5 error code 5", err)
		}

		var rFQDNErr socks5ResponseReader
		err = rFQDNErr.readFrom(&eofAtEndReader{data: []byte{0x05, mieruconstant.Socks5ReplyHostUnreachable, 0x00, mieruconstant.Socks5FQDNAddress, 0x01, 'a', 0, 0}})
		if err == nil || !strings.Contains(err.Error(), "socks5 error code 4") {
			t.Fatalf("readFrom FQDN error reply with EOF = %v, want socks5 error code 4", err)
		}

		var rBadVer socks5ResponseReader
		err = rBadVer.readFrom(&eofAtEndReader{data: []byte{0x04, 0x00, 0x00, 0x01}})
		if err == nil || !strings.Contains(err.Error(), "invalid socks5 version: 4") {
			t.Fatalf("readFrom bad version with EOF = %v, want invalid socks5 version: 4", err)
		}

		var rOK socks5ResponseReader
		if err := rOK.readFrom(&eofAtEndReader{data: []byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}}); err != nil || !rOK.done {
			t.Fatalf("readFrom success reply with EOF = (%v, done=%v), want (nil, true)", err, rOK.done)
		}
	})
}

type eofAtEndReader struct {
	data []byte
}

func (r *eofAtEndReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

func TestMieruEarlyPacketConnRoundTripAndClose(t *testing.T) {
	dest := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.42"), 53)
	earlyReq, err := encodeSocks5Request(mieruconstant.Socks5UDPAssociateCmd, dest)
	if err != nil {
		t.Fatal(err)
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	pc := newMieruEarlyPacketConn(newMieruSessionConn(c1, nil), earlyReq)
	if !pc.NeedHandshakeForWrite() {
		t.Fatal("expected NeedHandshakeForWrite on early packet conn")
	}

	// Start ReadPacket concurrently BEFORE WritePacket (matching bufio.CopyPacket).
	readCh := make(chan struct {
		dest M.Socksaddr
		data []byte
		err  error
	}, 1)
	go func() {
		b := buf.NewPacket()
		defer b.Release()
		d, rErr := pc.ReadPacket(b)
		readCh <- struct {
			dest M.Socksaddr
			data []byte
			err  error
		}{d, append([]byte(nil), b.Bytes()...), rErr}
	}()

	// Server side reads SOCKS5 UDP_ASSOCIATE request + first framed UDP datagram, replies with SOCKS5 success + echo datagram.
	serverErr := make(chan error, 1)
	go func() {
		cmd, _, rErr := readSocks5Request(c2)
		if rErr != nil {
			serverErr <- rErr
			return
		}
		if cmd != mieruconstant.Socks5UDPAssociateCmd {
			serverErr <- fmt.Errorf("unexpected cmd %d", cmd)
			return
		}
		if wErr := writeSocks5SuccessResponse(c2); wErr != nil {
			serverErr <- wErr
			return
		}
		srvPC := newMieruPacketConn(c2)
		b := buf.NewPacket()
		d, rErr := srvPC.ReadPacket(b)
		if rErr != nil {
			b.Release()
			serverErr <- rErr
			return
		}
		serverErr <- srvPC.WritePacket(b, d)
	}()

	payload := []byte("early-udp-0rtt")
	if _, err := pc.WriteTo(payload, dest.UDPAddr()); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	res := <-readCh
	if res.err != nil {
		t.Fatalf("ReadPacket: %v", res.err)
	}
	if res.dest != dest || !bytes.Equal(res.data, payload) {
		t.Fatalf("ReadPacket got (%v, %q), want (%v, %q)", res.dest, res.data, dest, payload)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server: %v", err)
	}

	// Closing an unused early packet conn must unblock ReadPacket cleanly.
	p1, p2 := net.Pipe()
	defer p2.Close()
	pc2 := newMieruEarlyPacketConn(p1, earlyReq)
	if !deadline.NeedAdditionalReadDeadline(pc2) {
		t.Fatal("expected NeedAdditionalReadDeadline(mieruPacketConn) == true")
	}
	done := make(chan error, 1)
	go func() {
		b := buf.NewPacket()
		defer b.Release()
		_, rErr := pc2.ReadPacket(b)
		done <- rErr
	}()
	time.Sleep(15 * time.Millisecond)
	_ = pc2.Close()
	select {
	case err := <-done:
		if !E.IsClosed(err) {
			t.Fatalf("closed early ReadPacket err = %v, want closed error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadPacket blocked after Close on unused early packet conn")
	}

	// Write(nil) handshake kick on mieruBoundPacketConn must flush ONLY earlyReq
	// without emitting a spurious 0-byte UDP datagram; an explicit empty slice
	// Write([]byte{}) must still emit a real 0-byte UDP datagram.
	wire := &memoryStreamConn{}
	bound := newMieruEarlyBoundPacketConn(wire, earlyReq, dest)
	if !deadline.NeedAdditionalReadDeadline(bound) {
		t.Fatal("expected NeedAdditionalReadDeadline(mieruBoundPacketConn) == true")
	}
	if n, err := bound.Write(nil); err != nil || n != 0 {
		t.Fatalf("bound.Write(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if !bytes.Equal(wire.Bytes(), earlyReq) {
		t.Fatalf("bound.Write(nil) wrote %x, want only earlyReq %x", wire.Bytes(), earlyReq)
	}
	if bound.NeedHandshakeForWrite() {
		t.Fatal("expected NeedHandshakeForWrite() == false after Write(nil)")
	}
	wire.Reset()
	if n, err := bound.Write([]byte{}); err != nil || n != 0 {
		t.Fatalf("bound.Write([]byte{}) = (%d, %v), want (0, nil)", n, err)
	}
	if wire.Len() == 0 {
		t.Fatal("expected explicit empty UDP Write([]byte{}) to emit a framed datagram")
	}
}

type tfoFakeConn struct {
	net.Conn
	handshaked atomic.Bool
}

func (c *tfoFakeConn) NeedHandshake() bool {
	return !c.handshaked.Load()
}

func (c *tfoFakeConn) SetReadDeadline(t time.Time) error {
	if !c.handshaked.Load() {
		return os.ErrInvalid
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *tfoFakeConn) SetDeadline(t time.Time) error {
	if !c.handshaked.Load() {
		return os.ErrInvalid
	}
	return c.Conn.SetDeadline(t)
}

func TestMieruBufferedConnTFODeferredDeadline(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	tfo := &tfoFakeConn{Conn: c1}
	buffered := newMieruBufferedConn(tfo)

	if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetReadDeadline before TFO handshake: %v", err)
	}
	go func() {
		_, _ = c2.Write([]byte("ok"))
	}()
	got := make([]byte, 2)
	if _, err := io.ReadFull(buffered, got); err != nil {
		t.Fatalf("ReadFull on deferred TFO conn: %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
}

type mockUDPPacketConn struct {
	readAddr  net.Addr
	wroteAddr net.Addr
}

func (m *mockUDPPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n := copy(p, "hi")
	return n, m.readAddr, nil
}
func (m *mockUDPPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	m.wroteAddr = addr
	return len(p), nil
}
func (m *mockUDPPacketConn) Close() error                     { return nil }
func (m *mockUDPPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (m *mockUDPPacketConn) SetDeadline(time.Time) error      { return nil }
func (m *mockUDPPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (m *mockUDPPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestMieruUDPClientPacketConnNormalizationAndFailoverNAT(t *testing.T) {
	// 1. IPv4-mapped IPv6 address from ReadFrom is normalized to plain IPv4 *net.UDPAddr.
	expected := netip.MustParseAddrPort("127.0.0.1:9000")
	mapped := net.UDPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr("::ffff:127.0.0.1"), 9000))
	mock := &mockUDPPacketConn{readAddr: mapped}
	wrapped := newMieruUDPClientPacketConn(mock, expected, expected)
	_, from, err := wrapped.ReadFrom(make([]byte, 8))
	if err != nil {
		t.Fatal(err)
	}
	if from.String() != "127.0.0.1:9000" {
		t.Fatalf("normalized ReadFrom addr = %q, want 127.0.0.1:9000", from.String())
	}

	// 2. Failover NAT rewrites expected <-> actual symmetrically.
	expected6 := netip.MustParseAddrPort("[2001:db8::1]:9000")
	actual4 := netip.MustParseAddrPort("127.0.0.1:9000")
	mockNAT := &mockUDPPacketConn{readAddr: net.UDPAddrFromAddrPort(actual4)}
	nat := newMieruUDPClientPacketConn(mockNAT, expected6, actual4)
	if _, err := nat.WriteTo([]byte("x"), net.UDPAddrFromAddrPort(expected6)); err != nil {
		t.Fatal(err)
	}
	if mockNAT.wroteAddr.String() != "127.0.0.1:9000" {
		t.Fatalf("WriteTo addr = %q, want 127.0.0.1:9000", mockNAT.wroteAddr.String())
	}
	_, fromNAT, err := nat.ReadFrom(make([]byte, 8))
	if err != nil {
		t.Fatal(err)
	}
	if fromNAT.String() != "[2001:db8::1]:9000" {
		t.Fatalf("ReadFrom NAT addr = %q, want [2001:db8::1]:9000", fromNAT.String())
	}
}

type recordingRouter struct {
	adapter.Router
	mu           sync.Mutex
	tcpMetas     []adapter.InboundContext
	udpMetas     []adapter.InboundContext
	serverBanner string
}

func (r *recordingRouter) RouteConnectionEx(_ context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.tcpMetas = append(r.tcpMetas, metadata)
	banner := r.serverBanner
	r.mu.Unlock()
	go func() {
		defer func() {
			_ = conn.Close()
			if onClose != nil {
				onClose(nil)
			}
		}()
		if banner != "" {
			_, _ = conn.Write([]byte(banner))
			return
		}
		_, _ = io.Copy(conn, conn)
	}()
}

func (r *recordingRouter) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.udpMetas = append(r.udpMetas, metadata)
	r.mu.Unlock()
	go func() {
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
	}()
}

func allocFreeLoopbackPort(t *testing.T, transport string) uint16 {
	t.Helper()
	if transport == "TCP" {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := uint16(ln.Addr().(*net.TCPAddr).Port)
		_ = ln.Close()
		return port
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	_ = pc.Close()
	return port
}

func TestMieruFullNativeLoopbackLifecycleAndInterop(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-loopback")

	for _, transport := range []string{"TCP", "UDP"} {
		for _, mode := range []string{"HANDSHAKE_NO_WAIT", "HANDSHAKE_STANDARD"} {
			t.Run(transport+"/"+mode, func(t *testing.T) {
				port := allocFreeLoopbackPort(t, transport)
				router := &recordingRouter{}
				listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
				inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
					ListenOptions: option.ListenOptions{
						Listen:     &listenAddr,
						ListenPort: port,
						ReuseAddr:  true,
						UDPTimeout: option.UDPTimeoutCompat(45 * time.Second),
						Detour:     "in-detour",
					},
					Transport: transport,
					Users:     []option.MieruUser{{Name: "alice", Password: "secret-password"}},
				})
				if err != nil {
					t.Fatalf("NewInbound: %v", err)
				}
				in := inRaw.(*Inbound)
				inScope := adapter.NewScope(context.Background(), logger)
				if err := inScope.Start("inbound/mieru[mieru-in]", in, adapter.StartStateStart); err != nil {
					t.Fatalf("inbound Start: %v", err)
				}
				defer inScope.Close()

				if in.LocalAddr() == nil {
					t.Fatal("inbound LocalAddr is nil after Start")
				}

				outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
					ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
					Transport:     transport,
					UserName:      "alice",
					Password:      "secret-password",
					HandshakeMode: mode,
				})
				if err != nil {
					t.Fatalf("NewOutbound: %v", err)
				}
				out := outRaw.(*Outbound)
				outScope := adapter.NewScope(context.Background(), logger)
				if err := outScope.Start("outbound/mieru[mieru-out]", out, adapter.StartStateStart); err != nil {
					t.Fatalf("outbound Start: %v", err)
				}
				defer outScope.Close()

				// 1. TCP echo & full native InboundContext verification.
				destTCP := M.ParseSocksaddrHostPort("echo.internal", 8080)
				tcpConn, err := out.DialContext(context.Background(), N.NetworkTCP, destTCP)
				if err != nil {
					t.Fatalf("DialContext TCP: %v", err)
				}
				if !out.hasActiveMux() {
					t.Fatal("expected active mux after DialContext")
				}
				_ = tcpConn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := tcpConn.Write([]byte("hello-mieru-tcp")); err != nil {
					t.Fatalf("TCP write: %v", err)
				}
				gotTCP := make([]byte, len("hello-mieru-tcp"))
				if _, err := io.ReadFull(tcpConn, gotTCP); err != nil {
					t.Fatalf("TCP read: %v", err)
				}
				_ = tcpConn.Close()
				if string(gotTCP) != "hello-mieru-tcp" {
					t.Fatalf("TCP echo = %q", gotTCP)
				}

				// 2. UDP echo via ListenPacket AND DialContext("udp").
				destUDP := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.5"), 5353)
				pc, err := out.ListenPacket(context.Background(), destUDP)
				if err != nil {
					t.Fatalf("ListenPacket: %v", err)
				}
				_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := pc.WriteTo([]byte("hello-mieru-udp"), destUDP.UDPAddr()); err != nil {
					t.Fatalf("UDP WriteTo: %v", err)
				}
				recv := make([]byte, 64)
				n, from, err := pc.ReadFrom(recv)
				if err != nil {
					t.Fatalf("UDP ReadFrom: %v", err)
				}
				_ = pc.Close()
				if string(recv[:n]) != "hello-mieru-udp" || M.SocksaddrFromNet(from).Unwrap() != destUDP {
					t.Fatalf("UDP echo got (%q, %v)", recv[:n], from)
				}

				boundUDP, err := out.DialContext(context.Background(), N.NetworkUDP, destUDP)
				if err != nil {
					t.Fatalf("DialContext UDP: %v", err)
				}
				_ = boundUDP.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := boundUDP.Write([]byte("bound-udp")); err != nil {
					t.Fatalf("bound UDP Write: %v", err)
				}
				gotBound := make([]byte, len("bound-udp"))
				if _, err := io.ReadFull(boundUDP, gotBound); err != nil {
					t.Fatalf("bound UDP Read: %v", err)
				}
				_ = boundUDP.Close()
				if string(gotBound) != "bound-udp" {
					t.Fatalf("bound UDP echo = %q", gotBound)
				}

				// Verify native inbound metadata fields.
				router.mu.Lock()
				if len(router.tcpMetas) == 0 || len(router.udpMetas) < 2 {
					router.mu.Unlock()
					t.Fatalf("expected recorded tcp/udp metadata, got tcp=%d udp=%d", len(router.tcpMetas), len(router.udpMetas))
				}
				tcpMeta := router.tcpMetas[0]
				udpMeta := router.udpMetas[0]
				router.mu.Unlock()

				if tcpMeta.User != "alice" || tcpMeta.InboundDetour != "in-detour" || tcpMeta.Destination != destTCP || !tcpMeta.OriginDestination.IsValid() || !tcpMeta.Source.IsValid() {
					t.Fatalf("unexpected TCP metadata: %+v", tcpMeta)
				}
				if udpMeta.User != "alice" || udpMeta.InboundDetour != "in-detour" || udpMeta.UDPTimeout != 45*time.Second || !udpMeta.OriginDestination.IsValid() {
					t.Fatalf("unexpected UDP metadata: %+v", udpMeta)
				}

				// 3. InterfaceUpdated tears down stale mux and next dial reconnects seamlessly.
				out.InterfaceUpdated(context.Background())
				if out.hasActiveMux() {
					t.Fatal("expected active mux cleared after InterfaceUpdated")
				}
				reconnectConn, err := out.DialContext(context.Background(), N.NetworkTCP, destTCP)
				if err != nil {
					t.Fatalf("DialContext after InterfaceUpdated: %v", err)
				}
				_ = reconnectConn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := reconnectConn.Write([]byte("after-iface")); err != nil {
					t.Fatalf("write after InterfaceUpdated: %v", err)
				}
				gotReconnect := make([]byte, len("after-iface"))
				if _, err := io.ReadFull(reconnectConn, gotReconnect); err != nil {
					t.Fatalf("read after InterfaceUpdated: %v", err)
				}
				_ = reconnectConn.Close()
				if string(gotReconnect) != "after-iface" {
					t.Fatalf("reconnect echo = %q", gotReconnect)
				}

				// 4. IdleConnectionKeeper + KeepSessionFromContext (urltest warmup semantics).
				out.SetKeepIdleConnections(false)
				if out.hasActiveMux() {
					t.Fatal("SetKeepIdleConnections(false) did not close idle mux")
				}
				warmCtx := adapter.ContextWithKeepSession(context.Background())
				warmConn, err := out.DialContext(warmCtx, N.NetworkTCP, destTCP)
				if err != nil {
					t.Fatalf("warmup DialContext: %v", err)
				}
				_ = warmConn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = warmConn.Write([]byte("w"))
				_, _ = io.ReadFull(warmConn, make([]byte, 1))
				_ = warmConn.Close()
				if !out.hasActiveMux() {
					t.Fatal("KeepSessionFromContext stream should keep mux alive for second urltest probe")
				}
				probeConn, err := out.DialContext(context.Background(), N.NetworkTCP, destTCP)
				if err != nil {
					t.Fatalf("second probe DialContext: %v", err)
				}
				_ = probeConn.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = probeConn.Write([]byte("p"))
				_, _ = io.ReadFull(probeConn, make([]byte, 1))
				_ = probeConn.Close()
				if out.hasActiveMux() {
					t.Fatal("expected idle mux torn down after non-keepSession stream closed while closeIdle=true")
				}
			})
		}
	}
}

func TestMieruInboundAsyncHandshakeNoHeadOfLineBlocking(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-async-accept")
	port := allocFreeLoopbackPort(t, "TCP")
	router := &recordingRouter{}
	listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenAddr, ListenPort: port},
		Transport:     "TCP",
		Users:         []option.MieruUser{{Name: "alice", Password: "secret-password"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inScope := adapter.NewScope(context.Background(), logger)
	if err := inScope.Start("inbound/mieru[mieru-in]", inRaw.(*Inbound), adapter.StartStateStart); err != nil {
		t.Fatal(err)
	}
	defer inScope.Close()

	outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Transport:     "TCP",
		UserName:      "alice",
		Password:      "secret-password",
		HandshakeMode: "HANDSHAKE_NO_WAIT",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := outRaw.(*Outbound)
	defer out.Close()

	// Open a stalled session that sends only 1 byte of the SOCKS5 header (so server enters readSocks5Request and waits).
	inst, err := out.acquireMux()
	if err != nil {
		t.Fatal(err)
	}
	stalledConn, err := inst.mux.DialContext(context.Background())
	inst.dialWG.Done()
	if err != nil {
		out.releaseStream(inst, false)
		t.Fatal(err)
	}
	defer func() {
		_ = stalledConn.Close()
		out.releaseStream(inst, false)
	}()
	if _, err := stalledConn.Write([]byte{0x05}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	// A second healthy client MUST succeed immediately (well under defaultHandshakeTimeout = 10s).
	start := time.Now()
	healthyConn, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	if err != nil {
		t.Fatalf("healthy DialContext: %v", err)
	}
	defer healthyConn.Close()
	_ = healthyConn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := healthyConn.Write([]byte("fast")); err != nil {
		t.Fatalf("healthy Write: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(healthyConn, got); err != nil {
		t.Fatalf("healthy ReadFull: %v", err)
	}
	if string(got) != "fast" {
		t.Fatalf("got %q, want fast", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("healthy connection was head-of-line blocked for %v", elapsed)
	}
}

func TestMieruInboundPortRangeAndServerFirst(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-range-server-first")
	port := allocFreeLoopbackPort(t, "TCP")
	portRange := fmt.Sprintf("%d-%d", port, port)

	router := &recordingRouter{serverBanner: "SSH-2.0-MieruBanner\r\n"}
	listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
		ListenOptions:    option.ListenOptions{Listen: &listenAddr, ReuseAddr: true},
		ListenPortRanges: badoption.Listable[string]{portRange},
		Transport:        "TCP",
		Users:            []option.MieruUser{{Name: "alice", Password: "secret-password"}},
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	inScope := adapter.NewScope(context.Background(), logger)
	if err := inScope.Start("inbound/mieru[mieru-in]", inRaw.(*Inbound), adapter.StartStateStart); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()

	outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
		ServerOptions:    option.ServerOptions{Server: "127.0.0.1"},
		ServerPortRanges: badoption.Listable[string]{portRange},
		Transport:        "TCP",
		UserName:         "alice",
		Password:         "secret-password",
		HandshakeMode:    "HANDSHAKE_NO_WAIT",
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*Outbound)
	defer out.Close()

	// Direct Read without prior Write must flush the 0-RTT SOCKS5 CONNECT and receive the server banner.
	conn, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 22))
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(router.serverBanner))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull server banner: %v", err)
	}
	if string(got) != router.serverBanner {
		t.Fatalf("banner = %q, want %q", got, router.serverBanner)
	}
}

func TestMieruInteropWithUpstreamClientAndServer(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-upstream-interop")

	// 1. Upstream mieruclient -> our native Inbound.
	t.Run("upstream_client_to_native_inbound", func(t *testing.T) {
		port := allocFreeLoopbackPort(t, "TCP")
		router := &recordingRouter{}
		listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
		inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
			ListenOptions: option.ListenOptions{Listen: &listenAddr, ListenPort: port},
			Transport:     "TCP",
			Users:         []option.MieruUser{{Name: "bob", Password: "bob-password"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		inScope := adapter.NewScope(context.Background(), logger)
		if err := inScope.Start("inbound/mieru[mieru-in]", inRaw.(*Inbound), adapter.StartStateStart); err != nil {
			t.Fatal(err)
		}
		defer inScope.Close()

		uc := mieruclient.NewClient()
		if err := uc.Store(&mieruclient.ClientConfig{
			Profile: &mierupb.ClientProfile{
				ProfileName: proto.String("interop"),
				User:        &mierupb.User{Name: proto.String("bob"), Password: proto.String("bob-password")},
				Servers: []*mierupb.ServerEndpoint{{
					IpAddress: proto.String("127.0.0.1"),
					PortBindings: []*mierupb.PortBinding{{
						Port:     proto.Int32(int32(port)),
						Protocol: mierupb.TransportProtocol_TCP.Enum(),
					}},
				}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := uc.Start(); err != nil {
			t.Fatal(err)
		}
		defer uc.Stop()

		conn, err := uc.DialContext(context.Background(), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080})
		if err != nil {
			t.Fatalf("upstream client DialContext: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("from-upstream")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len("from-upstream"))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatal(err)
		}
		if string(got) != "from-upstream" {
			t.Fatalf("got %q, want from-upstream", got)
		}
	})

	// 2. Our native Outbound (0-RTT) -> upstream mieruserver.
	t.Run("native_outbound_to_upstream_server", func(t *testing.T) {
		port := allocFreeLoopbackPort(t, "TCP")
		us := mieruserver.NewServer()
		if err := us.Store(&mieruserver.ServerConfig{
			Config: &mierupb.ServerConfig{
				ListenIPAddress: proto.String("127.0.0.1"),
				PortBindings: []*mierupb.PortBinding{{
					Port:     proto.Int32(int32(port)),
					Protocol: mierupb.TransportProtocol_TCP.Enum(),
				}},
				Users: []*mierupb.User{{Name: proto.String("bob"), Password: proto.String("bob-password")}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := us.Start(); err != nil {
			t.Fatal(err)
		}
		defer us.Stop()

		go func() {
			for {
				conn, _, aErr := us.Accept()
				if aErr != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					resp := &mierumodel.Response{
						Reply:    mieruconstant.Socks5ReplySuccess,
						BindAddr: mierumodel.AddrSpec{IP: net.IPv4zero, Port: 0},
					}
					if wErr := resp.WriteToSocks5(c); wErr != nil {
						return
					}
					_, _ = io.Copy(c, c)
				}(conn)
			}
		}()

		outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
			ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
			Transport:     "TCP",
			UserName:      "bob",
			Password:      "bob-password",
			HandshakeMode: "HANDSHAKE_NO_WAIT",
		})
		if err != nil {
			t.Fatal(err)
		}
		out := outRaw.(*Outbound)
		defer out.Close()

		conn, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 8080))
		if err != nil {
			t.Fatalf("native outbound DialContext: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte("to-upstream-0rtt")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len("to-upstream-0rtt"))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatal(err)
		}
		if string(got) != "to-upstream-0rtt" {
			t.Fatalf("got %q, want to-upstream-0rtt", got)
		}
	})
}

type fakeDNSRouter struct {
	adapter.DNSRouter
	addrs []netip.Addr
}

func (r *fakeDNSRouter) Lookup(_ context.Context, _ string, _ adapter.DNSQueryOptions) ([]netip.Addr, error) {
	return append([]netip.Addr(nil), r.addrs...), nil
}

type failoverPacketDialer struct {
	rejectAddr netip.Addr
	tried      []netip.Addr
}

func (d *failoverPacketDialer) DialContext(_ context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	return nil, os.ErrInvalid
}

func (d *failoverPacketDialer) ListenPacket(_ context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	d.tried = append(d.tried, destination.Addr)
	if destination.Addr == d.rejectAddr {
		return nil, errors.New("simulated unreachable address family")
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
}

func TestMieruUDPMultiIPDNSFailover(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-udp-failover")
	port := allocFreeLoopbackPort(t, "UDP")
	router := &recordingRouter{}
	listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenAddr, ListenPort: port},
		Transport:     "UDP",
		Users:         []option.MieruUser{{Name: "alice", Password: "secret-password"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inScope := adapter.NewScope(context.Background(), logger)
	if err := inScope.Start("inbound/mieru[mieru-in]", inRaw.(*Inbound), adapter.StartStateStart); err != nil {
		t.Fatal(err)
	}
	defer inScope.Close()

	badIP := netip.MustParseAddr("2001:db8::1")
	goodIP := netip.MustParseAddr("127.0.0.1")
	dnsRouter := &fakeDNSRouter{addrs: []netip.Addr{badIP, goodIP}}
	resolver := newMieruResolver(dnsRouter, adapter.DNSQueryOptions{})
	fd := &failoverPacketDialer{rejectAddr: badIP}

	profile, err := buildMieruClientProfile(option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "dualstack.invalid", ServerPort: port},
		Transport:     "UDP",
		UserName:      "alice",
		Password:      "secret-password",
	})
	if err != nil {
		t.Fatal(err)
	}

	out := &Outbound{
		logger:           logger,
		network:          []string{N.NetworkTCP, N.NetworkUDP},
		multiplexEnabled: true,
		earlyHandshake:   true,
		profile:          profile,
		mieruDialer: &mieruDialer{
			dialer:           fd,
			multiplexEnabled: true,
			udpResolver:      resolver,
		},
		resolver:  resolver,
		dnsConfig: &mierucommon.ClientDNSConfig{BypassDialerDNS: true},
	}
	defer out.Close()

	conn, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 8080))
	if err != nil {
		t.Fatalf("DialContext with UDP multi-IP failover: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("udp-failover-ok")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len("udp-failover-ok"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(got) != "udp-failover-ok" {
		t.Fatalf("got %q, want udp-failover-ok", got)
	}
	if len(fd.tried) < 2 || fd.tried[0] != badIP || fd.tried[1] != goodIP {
		t.Fatalf("expected failover from %v to %v, got tried=%v", badIP, goodIP, fd.tried)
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

type closeTrackedConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackedConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type raceTestDialer struct {
	dialFn func(ctx context.Context) (net.Conn, error)
}

func (d *raceTestDialer) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	return d.dialFn(ctx)
}

func (d *raceTestDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

func TestMieruOutboundInterfaceUpdatedCancelsInFlightDialAndClosesLateConn(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-iface-race")
	profile, err := buildMieruClientProfile(option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 12345},
		Transport:     "TCP",
		UserName:      "alice",
		Password:      "secret-password",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("cancel_slow_dial", func(t *testing.T) {
		started := make(chan struct{})
		d := &raceTestDialer{
			dialFn: func(ctx context.Context) (net.Conn, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		out := &Outbound{
			logger:           logger,
			network:          []string{N.NetworkTCP, N.NetworkUDP},
			multiplexEnabled: true,
			earlyHandshake:   true,
			profile:          profile,
			mieruDialer:      &mieruDialer{dialer: d, multiplexEnabled: true},
			dnsConfig:        &mierucommon.ClientDNSConfig{BypassDialerDNS: true},
		}

		dialErr := make(chan error, 1)
		go func() {
			_, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
			dialErr <- err
		}()

		<-started
		out.InterfaceUpdated(context.Background())

		select {
		case err := <-dialErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialContext err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight DialContext was not canceled by InterfaceUpdated")
		}
		if err := out.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("close_late_conn", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		c1, c2 := net.Pipe()
		defer c2.Close()
		tracked := &closeTrackedConn{Conn: c1}

		d := &raceTestDialer{
			dialFn: func(_ context.Context) (net.Conn, error) {
				close(started)
				<-release
				return tracked, nil
			},
		}
		out := &Outbound{
			logger:           logger,
			network:          []string{N.NetworkTCP, N.NetworkUDP},
			multiplexEnabled: true,
			earlyHandshake:   true,
			profile:          profile,
			mieruDialer:      &mieruDialer{dialer: d, multiplexEnabled: true},
			dnsConfig:        &mierucommon.ClientDNSConfig{BypassDialerDNS: true},
		}

		dialErr := make(chan error, 1)
		go func() {
			_, err := out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
			dialErr <- err
		}()

		<-started
		out.InterfaceUpdated(context.Background())
		close(release)

		select {
		case err := <-dialErr:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialContext err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialContext did not return after release")
		}
		if err := out.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !tracked.closed.Load() {
			t.Fatal("late underlay net.Conn returned after InterfaceUpdated was not closed")
		}
	})
}

func TestMieruInboundCloseIdempotentAndDuplicateStart(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-inbound-lifecycle")
	for _, transport := range []string{"TCP", "UDP"} {
		t.Run(transport, func(t *testing.T) {
			port := allocFreeLoopbackPort(t, transport)
			listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
			inRaw, err := NewInbound(context.Background(), &recordingRouter{}, logger, "mieru-in", option.MieruInboundOptions{
				ListenOptions: option.ListenOptions{Listen: &listenAddr, ListenPort: port, ReuseAddr: true},
				Transport:     transport,
				Users:         []option.MieruUser{{Name: "alice", Password: "secret-password"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			in := inRaw.(*Inbound)
			scope := adapter.NewScope(context.Background(), logger)
			if err := scope.Start("inbound/mieru[mieru-in]", in, adapter.StartStateStart); err != nil {
				t.Fatalf("first Start: %v", err)
			}
			if err := in.Start(adapter.StartStateStart, scope); err == nil {
				t.Fatal("expected second Start to return an error")
			}

			// Calling Close on the wrapped listener/conn multiple times before Inbound.Close
			// must be guarded by sync.Once and never double-close the owning listener.Listener.
			in.mu.Lock()
			if len(in.closers) != 1 {
				in.mu.Unlock()
				t.Fatalf("len(in.closers) = %d, want 1", len(in.closers))
			}
			closer := in.closers[0]
			in.mu.Unlock()
			if err := closer.Close(); err != nil {
				t.Fatalf("first closer.Close: %v", err)
			}
			if err := closer.Close(); err != nil {
				t.Fatalf("second closer.Close: %v", err)
			}
			if err := scope.Close(); err != nil {
				t.Fatalf("scope.Close: %v", err)
			}
			if err := in.Close(); err != nil {
				t.Fatalf("second Inbound.Close should be idempotent, got %v", err)
			}
		})
	}
}

type unsupportedDeadlineConn struct {
	net.Conn
	deadlineErr error
	closed      atomic.Bool
}

func (c *unsupportedDeadlineConn) SetReadDeadline(time.Time) error {
	return c.deadlineErr
}

func (c *unsupportedDeadlineConn) SetDeadline(time.Time) error {
	return c.deadlineErr
}

func (c *unsupportedDeadlineConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type ignoredDeadlineConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *ignoredDeadlineConn) SetReadDeadline(time.Time) error { return nil }
func (c *ignoredDeadlineConn) SetDeadline(time.Time) error     { return nil }
func (c *ignoredDeadlineConn) NeedAdditionalReadDeadline() bool {
	return true
}
func (c *ignoredDeadlineConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestMieruBufferedConnUnsupportedDeadlineAndTeardown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"os_err_invalid", os.ErrInvalid},
		{"err_unsupported", errors.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			detourConn := &unsupportedDeadlineConn{Conn: c1, deadlineErr: tc.err}
			buffered := newMieruBufferedConn(detourConn)

			if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			go func() {
				_, _ = c2.Write([]byte("ws-detour-ok"))
			}()
			got := make([]byte, len("ws-detour-ok"))
			if _, err := io.ReadFull(buffered, got); err != nil {
				t.Fatalf("ReadFull on deadline-less detour: %v", err)
			}
			if string(got) != "ws-detour-ok" {
				t.Fatalf("got %q, want ws-detour-ok", got)
			}

			// Concurrent SetDeadline(time.Now()) from StreamUnderlay.Close() must close
			// the underlying deadline-less conn and unblock the in-flight Read.
			readDone := make(chan error, 1)
			go func() {
				_, rErr := buffered.Read(make([]byte, 1))
				readDone <- rErr
			}()
			time.Sleep(15 * time.Millisecond)
			if err := buffered.SetDeadline(time.Now()); err != nil {
				t.Fatalf("SetDeadline(now): %v", err)
			}
			select {
			case rErr := <-readDone:
				if rErr == nil {
					t.Fatal("expected error from unblocked Read after SetDeadline(now)")
				}
			case <-time.After(time.Second):
				t.Fatal("blocked Read on deadline-less detour did not unblock on SetDeadline(now)")
			}
			if !detourConn.closed.Load() {
				t.Fatal("expected underlying deadline-less conn to be closed on expired SetDeadline")
			}
		})
	}

	t.Run("need_additional_read_deadline_unblocks", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		inner := &ignoredDeadlineConn{Conn: c1}
		buffered := newMieruBufferedConn(inner)

		readDone := make(chan error, 1)
		go func() {
			_, rErr := buffered.Read(make([]byte, 1))
			readDone <- rErr
		}()
		time.Sleep(15 * time.Millisecond)
		if err := buffered.SetDeadline(time.Now()); err != nil {
			t.Fatalf("SetDeadline(now): %v", err)
		}
		select {
		case rErr := <-readDone:
			if rErr == nil {
				t.Fatal("expected error from unblocked Read")
			}
		case <-time.After(time.Second):
			t.Fatal("blocked Read on NeedAdditionalReadDeadline conn did not unblock")
		}
		if !inner.closed.Load() {
			t.Fatal("expected NeedAdditionalReadDeadline conn to be closed on expired SetDeadline")
		}
	})

	t.Run("expired_set_deadline_before_next_read_race", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		detourConn := &unsupportedDeadlineConn{Conn: c1, deadlineErr: os.ErrInvalid}
		buffered := newMieruBufferedConn(detourConn)

		// Simulate StreamUnderlay.Close() calling SetDeadline(now) right before
		// readOneSegment() calls SetReadDeadline(future) and Read().
		if err := buffered.SetDeadline(time.Now()); err != nil {
			t.Fatalf("SetDeadline(now): %v", err)
		}
		if !detourConn.closed.Load() {
			t.Fatal("expected underlying conn closed immediately on expired SetDeadline")
		}
		if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatalf("SetReadDeadline(future): %v", err)
		}
		readDone := make(chan error, 1)
		go func() {
			_, rErr := buffered.Read(make([]byte, 1))
			readDone <- rErr
		}()
		select {
		case rErr := <-readDone:
			if rErr == nil {
				t.Fatal("expected Read after teardown to fail")
			}
		case <-time.After(time.Second):
			t.Fatal("Read hung after SetDeadline(now) raced ahead of SetReadDeadline(future)")
		}
	})
}

func TestMieruPacketConnMidFrameTimeoutResumeAndLongDomain(t *testing.T) {
	dest1 := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.11"), 53)
	payload1 := []byte("first-udp-datagram-payload-for-timeout-resume")
	dest2 := M.ParseSocksaddrHostPort("resume.example.test", 443)
	payload2 := []byte("second-clean-datagram")

	encodeFrame := func(dest M.Socksaddr, payload []byte) []byte {
		mem := &memoryStreamConn{}
		enc := newMieruPacketConn(mem)
		if _, err := enc.WriteTo(payload, dest); err != nil {
			t.Fatalf("encode frame: %v", err)
		}
		return append([]byte(nil), mem.Bytes()...)
	}
	wire1 := encodeFrame(dest1, payload1)
	wire2 := encodeFrame(dest2, payload2)

	t.Run("direct_buffer_path", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		pc := newMieruPacketConn(c1)

		writeErr := make(chan error, 1)
		step1 := make(chan struct{})
		step2 := make(chan struct{})
		step3 := make(chan struct{})
		go func() {
			// 1) Partial header: 2 of 3 bytes.
			if _, err := c2.Write(wire1[:2]); err != nil {
				writeErr <- err
				return
			}
			<-step1
			// 2) Final header byte only (0 body bytes).
			if _, err := c2.Write(wire1[2:3]); err != nil {
				writeErr <- err
				return
			}
			<-step2
			// 3) Partial body: 5 bytes.
			if _, err := c2.Write(wire1[3:8]); err != nil {
				writeErr <- err
				return
			}
			<-step3
			// 4) Rest of frame 1 + all of frame 2.
			if _, err := c2.Write(wire1[8:]); err != nil {
				writeErr <- err
				return
			}
			_, err := c2.Write(wire2)
			writeErr <- err
		}()

		// Timeout mid-header (2 bytes received).
		b := buf.NewPacket()
		defer b.Release()
		_ = pc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := pc.ReadPacket(b); !E.IsTimeout(err) {
			t.Fatalf("mid-header ReadPacket err = %v, want timeout", err)
		}
		close(step1)

		// Timeout after full header, 0 body bytes.
		b.Reset()
		_ = pc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := pc.ReadPacket(b); !E.IsTimeout(err) {
			t.Fatalf("post-header ReadPacket err = %v, want timeout", err)
		}
		if pc.partialBody != nil {
			t.Fatal("expected partialBody == nil when body timed out at 0 bytes")
		}
		close(step2)

		// Timeout mid-body (5 body bytes received).
		b.Reset()
		_ = pc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := pc.ReadPacket(b); !E.IsTimeout(err) {
			t.Fatalf("mid-body ReadPacket err = %v, want timeout", err)
		}
		if len(pc.partialBody) != 5 {
			t.Fatalf("len(partialBody) = %d, want 5", len(pc.partialBody))
		}
		close(step3)

		// Resume completes frame 1 cleanly.
		b.Reset()
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		gotDest1, err := pc.ReadPacket(b)
		if err != nil {
			t.Fatalf("resumed ReadPacket(1): %v", err)
		}
		if gotDest1 != dest1 || !bytes.Equal(b.Bytes(), payload1) {
			t.Fatalf("frame 1 got (%v, %q), want (%v, %q)", gotDest1, b.Bytes(), dest1, payload1)
		}

		// Subsequent frame 2 stays perfectly aligned.
		b.Reset()
		gotDest2, err := pc.ReadPacket(b)
		if err != nil {
			t.Fatalf("ReadPacket(2): %v", err)
		}
		if gotDest2 != dest2 || !bytes.Equal(b.Bytes(), payload2) {
			t.Fatalf("frame 2 got (%v, %q), want (%v, %q)", gotDest2, b.Bytes(), dest2, payload2)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("writer: %v", err)
		}
	})

	t.Run("tight_buffer_fallback_path", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		pc := newMieruPacketConn(c1)
		step := make(chan struct{})
		writeErr := make(chan error, 1)
		go func() {
			if _, err := c2.Write(wire1[:9]); err != nil {
				writeErr <- err
				return
			}
			<-step
			if _, err := c2.Write(wire1[9:]); err != nil {
				writeErr <- err
				return
			}
			_, err := c2.Write(wire2)
			writeErr <- err
		}()

		// Exact payload-sized buffer forces the tmp-buffer path (totalLen > buffer.FreeLen()).
		tight := buf.NewSize(len(payload1))
		defer tight.Release()
		_ = pc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := pc.ReadPacket(tight); !E.IsTimeout(err) {
			t.Fatalf("tight mid-body ReadPacket err = %v, want timeout", err)
		}
		close(step)

		tight.Reset()
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		gotDest1, err := pc.ReadPacket(tight)
		if err != nil {
			t.Fatalf("tight resumed ReadPacket(1): %v", err)
		}
		if gotDest1 != dest1 || !bytes.Equal(tight.Bytes(), payload1) {
			t.Fatalf("tight frame 1 got (%v, %q), want (%v, %q)", gotDest1, tight.Bytes(), dest1, payload1)
		}

		b2 := buf.NewPacket()
		defer b2.Release()
		gotDest2, err := pc.ReadPacket(b2)
		if err != nil {
			t.Fatalf("ReadPacket(2): %v", err)
		}
		if gotDest2 != dest2 || !bytes.Equal(b2.Bytes(), payload2) {
			t.Fatalf("frame 2 got (%v, %q), want (%v, %q)", gotDest2, b2.Bytes(), dest2, payload2)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("writer: %v", err)
		}
	})

	t.Run("fqdn_over_255_rejected", func(t *testing.T) {
		pc := newMieruPacketConn(&discardStreamConn{})
		longDest := M.ParseSocksaddrHostPort(string(bytes.Repeat([]byte("a"), 256)), 53)

		b := buf.NewSize(8)
		_, _ = b.Write([]byte("test"))
		if err := pc.WritePacket(b, longDest); err == nil {
			t.Fatal("expected WritePacket to reject FQDN longer than 255 bytes")
		}
		if _, err := pc.WriteTo([]byte("test"), longDest); err == nil {
			t.Fatal("expected WriteTo to reject FQDN longer than 255 bytes")
		}
	})
}

func TestMieruInboundUDPAssociateUnspecifiedDestResolvesFromFirstPacket(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-udp-first-pkt")
	port := allocFreeLoopbackPort(t, "TCP")
	router := &recordingRouter{}
	listenAddr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	inRaw, err := NewInbound(context.Background(), router, logger, "mieru-in", option.MieruInboundOptions{
		ListenOptions: option.ListenOptions{
			Listen:     &listenAddr,
			ListenPort: port,
			ReuseAddr:  true,
			UDPTimeout: option.UDPTimeoutCompat(2 * time.Second),
		},
		Transport: "TCP",
		Users:     []option.MieruUser{{Name: "alice", Password: "secret-password"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	inScope := adapter.NewScope(context.Background(), logger)
	if err := inScope.Start("inbound/mieru[mieru-in]", inRaw.(*Inbound), adapter.StartStateStart); err != nil {
		t.Fatal(err)
	}
	defer inScope.Close()

	outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Transport:     "TCP",
		UserName:      "alice",
		Password:      "secret-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := outRaw.(*Outbound)
	defer out.Close()

	dialRawSession := func(t *testing.T) (net.Conn, func()) {
		t.Helper()
		inst, err := out.acquireMux()
		if err != nil {
			t.Fatal(err)
		}
		s, err := inst.mux.DialContext(context.Background())
		inst.dialWG.Done()
		if err != nil {
			out.releaseStream(inst, false)
			t.Fatal(err)
		}
		return newMieruSessionConn(s, func() { out.releaseStream(inst, false) }), func() { _ = s.Close() }
	}

	cases := []struct {
		name      string
		assocDest M.Socksaddr
		firstDest M.Socksaddr
		payload   string
	}{
		{
			name:      "ipv4_unspecified",
			assocDest: M.SocksaddrFrom(netip.IPv4Unspecified(), 0),
			firstDest: M.SocksaddrFrom(netip.MustParseAddr("198.51.100.77"), 53),
			payload:   "first-packet-v4",
		},
		{
			name:      "ipv6_unspecified",
			assocDest: M.SocksaddrFrom(netip.IPv6Unspecified(), 0),
			firstDest: M.SocksaddrFrom(netip.MustParseAddr("2001:db8::53"), 5353),
			payload:   "first-packet-v6",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, cleanup := dialRawSession(t)
			defer cleanup()
			defer conn.Close()

			req, err := encodeSocks5Request(mieruconstant.Socks5UDPAssociateCmd, tc.assocDest)
			if err != nil {
				t.Fatal(err)
			}
			if err := doStandardHandshake(context.Background(), conn, req); err != nil {
				t.Fatalf("UDP ASSOCIATE handshake: %v", err)
			}
			pc := newMieruPacketConn(conn)
			_ = pc.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := pc.WriteTo([]byte(tc.payload), tc.firstDest.UDPAddr()); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			recv := make([]byte, 128)
			n, from, err := pc.ReadFrom(recv)
			if err != nil {
				t.Fatalf("ReadFrom: %v", err)
			}
			if string(recv[:n]) != tc.payload || M.SocksaddrFromNet(from).Unwrap() != tc.firstDest {
				t.Fatalf("echo got (%q, %v), want (%q, %v)", recv[:n], from, tc.payload, tc.firstDest)
			}

			router.mu.Lock()
			if len(router.udpMetas) != i+1 {
				router.mu.Unlock()
				t.Fatalf("len(router.udpMetas) = %d, want %d", len(router.udpMetas), i+1)
			}
			gotMeta := router.udpMetas[i]
			router.mu.Unlock()
			if gotMeta.Destination != tc.firstDest {
				t.Fatalf("metadata.Destination = %v, want %v", gotMeta.Destination, tc.firstDest)
			}
		})
	}

	// Closing a 0.0.0.0:0 UDP ASSOCIATE session before sending any UDP datagram
	// must exit cleanly without routing an invalid/unspecified destination.
	t.Run("close_before_first_packet", func(t *testing.T) {
		conn, cleanup := dialRawSession(t)
		defer cleanup()

		req, err := encodeSocks5Request(mieruconstant.Socks5UDPAssociateCmd, M.SocksaddrFrom(netip.IPv4Unspecified(), 0))
		if err != nil {
			t.Fatal(err)
		}
		if err := doStandardHandshake(context.Background(), conn, req); err != nil {
			t.Fatalf("UDP ASSOCIATE handshake: %v", err)
		}
		_ = conn.Close()
		time.Sleep(50 * time.Millisecond)

		router.mu.Lock()
		gotCount := len(router.udpMetas)
		router.mu.Unlock()
		if gotCount != len(cases) {
			t.Fatalf("len(router.udpMetas) = %d after closed empty UDP session, want %d", gotCount, len(cases))
		}
	})

	// A malformed first UDP datagram with an invalid destination (empty FQDN)
	// must be rejected before routing instead of forwarding an invalid address.
	t.Run("invalid_first_packet_dest", func(t *testing.T) {
		conn, cleanup := dialRawSession(t)
		defer cleanup()
		defer conn.Close()

		req, err := encodeSocks5Request(mieruconstant.Socks5UDPAssociateCmd, M.SocksaddrFrom(netip.IPv4Unspecified(), 0))
		if err != nil {
			t.Fatal(err)
		}
		if err := doStandardHandshake(context.Background(), conn, req); err != nil {
			t.Fatalf("UDP ASSOCIATE handshake: %v", err)
		}
		// Raw mieru UDP frame: prefix(0x00) + len(10) + RSV/FRAG(0,0,0) + ATYP_FQDN(3) + len(0) + port(0,0) + "bad" + suffix(0xff).
		rawFrame := []byte{0x00, 0x00, 10, 0x00, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 'b', 'a', 'd', 0xff}
		if _, err := conn.Write(rawFrame); err != nil {
			t.Fatalf("write invalid first packet: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Read(make([]byte, 16)); err == nil {
			t.Fatal("expected inbound to close session on invalid first UDP packet destination")
		}

		router.mu.Lock()
		gotCount := len(router.udpMetas)
		router.mu.Unlock()
		if gotCount != len(cases) {
			t.Fatalf("len(router.udpMetas) = %d after invalid first UDP packet, want %d", gotCount, len(cases))
		}
	})
}

type blockingMockPacketConn struct {
	deadlineErr    error
	needAdditional bool
	closeOnce      sync.Once
	closedCh       chan struct{}
	closed         atomic.Bool
}

func newBlockingMockPacketConn(deadlineErr error, needAdditional bool) *blockingMockPacketConn {
	return &blockingMockPacketConn{
		deadlineErr:    deadlineErr,
		needAdditional: needAdditional,
		closedCh:       make(chan struct{}),
	}
}

func (c *blockingMockPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closedCh
	return 0, nil, net.ErrClosed
}

func (c *blockingMockPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}

func (c *blockingMockPacketConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.closedCh)
	})
	return nil
}

func (c *blockingMockPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *blockingMockPacketConn) SetDeadline(time.Time) error      { return c.deadlineErr }
func (c *blockingMockPacketConn) SetReadDeadline(time.Time) error  { return c.deadlineErr }
func (c *blockingMockPacketConn) SetWriteDeadline(time.Time) error { return nil }
func (c *blockingMockPacketConn) NeedAdditionalReadDeadline() bool { return c.needAdditional }

func TestMieruUDPClientPacketConnUnsupportedDeadlineAndTeardown(t *testing.T) {
	expected := netip.MustParseAddrPort("127.0.0.1:9000")

	for _, tc := range []struct {
		name           string
		deadlineErr    error
		needAdditional bool
		useSetDeadline bool
		wantClosed     bool
	}{
		{"os_err_invalid_read_deadline", os.ErrInvalid, false, false, true},
		{"err_unsupported_read_deadline", errors.ErrUnsupported, false, false, true},
		{"os_err_invalid_set_deadline", os.ErrInvalid, false, true, true},
		{"need_additional_read_deadline", nil, true, false, true},
		{"normal_udp_socket_not_closed", nil, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := newBlockingMockPacketConn(tc.deadlineErr, tc.needAdditional)
			defer inner.Close()
			wrapped := newMieruUDPClientPacketConn(inner, expected, expected)

			// Future read deadline (used by PacketUnderlay.readOneSegment) must never close.
			if err := wrapped.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
				t.Fatalf("future SetReadDeadline: %v", err)
			}
			if inner.closed.Load() {
				t.Fatal("future SetReadDeadline unexpectedly closed underlying PacketConn")
			}

			readDone := make(chan error, 1)
			if tc.wantClosed {
				go func() {
					_, _, rErr := wrapped.ReadFrom(make([]byte, 16))
					readDone <- rErr
				}()
				time.Sleep(15 * time.Millisecond)
			}

			// Expired deadline (used by PacketUnderlay.Close) must unblock ReadFrom
			// via deadline.NewPacketConn without prematurely closing underlying
			// PacketConn (so PacketUnderlay.Close can still transmit CLOSE frames).
			if tc.useSetDeadline {
				if err := wrapped.SetDeadline(time.Now()); err != nil {
					t.Fatalf("expired SetDeadline: %v", err)
				}
			} else {
				if err := wrapped.SetReadDeadline(time.Now()); err != nil {
					t.Fatalf("expired SetReadDeadline: %v", err)
				}
			}

			if inner.closed.Load() {
				t.Fatal("expired deadline must not prematurely close underlying PacketConn before Close()")
			}
			if tc.wantClosed {
				select {
				case rErr := <-readDone:
					if !mierustderror.IsTimeout(rErr) {
						t.Fatalf("unblocked ReadFrom err = %v, want timeout", rErr)
					}
				case <-time.After(time.Second):
					t.Fatal("ReadFrom did not unblock on expired deadline")
				}
			}
			if err := wrapped.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if !inner.closed.Load() {
				t.Fatal("Close() did not close underlying PacketConn")
			}
		})
	}
}

func TestMieruStandardHandshakeFailureReleasesIdleMux(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("mieru-std-hs-fail")
	port := allocFreeLoopbackPort(t, "TCP")

	us := mieruserver.NewServer()
	if err := us.Store(&mieruserver.ServerConfig{
		Config: &mierupb.ServerConfig{
			ListenIPAddress: proto.String("127.0.0.1"),
			PortBindings: []*mierupb.PortBinding{{
				Port:     proto.Int32(int32(port)),
				Protocol: mierupb.TransportProtocol_TCP.Enum(),
			}},
			Users: []*mierupb.User{{Name: proto.String("alice"), Password: proto.String("secret-password")}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := us.Start(); err != nil {
		t.Fatal(err)
	}
	defer us.Stop()

	go func() {
		for {
			conn, _, aErr := us.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				resp := &mierumodel.Response{
					Reply:    mieruconstant.Socks5ReplyConnectionRefused,
					BindAddr: mierumodel.AddrSpec{IP: net.IPv4zero, Port: 0},
				}
				_ = resp.WriteToSocks5(c)
			}(conn)
		}
	}()

	outRaw, err := NewOutbound(context.Background(), nil, logger, "mieru-out", option.MieruOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: port},
		Transport:     "TCP",
		UserName:      "alice",
		Password:      "secret-password",
		HandshakeMode: "HANDSHAKE_STANDARD",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := outRaw.(*Outbound)
	defer out.Close()
	out.SetKeepIdleConnections(false)

	warmCtx := adapter.ContextWithKeepSession(context.Background())
	if _, err := out.DialContext(warmCtx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 8080)); err == nil {
		t.Fatal("expected DialContext to fail on SOCKS5 ConnectionRefused")
	}

	// Because the warmup handshake failed on an unreferenced outbound (closeIdle=true),
	// releaseStream must tear down the idle mux immediately rather than keeping it alive.
	deadlineAt := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineAt) {
		if !out.hasActiveMux() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("idle mux remained active after failed HANDSHAKE_STANDARD warmup probe")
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

type wrappedTimeoutConn struct {
	net.Conn
}

func (c *wrappedTimeoutConn) Read([]byte) (int, error) {
	return 0, E.Cause(os.ErrDeadlineExceeded, "wrapped detour read")
}

type wrappedTimeoutPacketConn struct {
	net.PacketConn
}

func (c *wrappedTimeoutPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, E.Cause(os.ErrDeadlineExceeded, "wrapped detour udp read")
}

func TestMieruAuditRegressions(t *testing.T) {
	t.Run("empty_fqdn_socks5_request_consumes_port_and_rejects", func(t *testing.T) {
		raw := bytes.NewReader([]byte{
			mieruconstant.Socks5Version,
			mieruconstant.Socks5UDPAssociateCmd,
			0x00,
			mieruconstant.Socks5FQDNAddress,
			0x00,       // len=0
			0x12, 0x34, // port bytes must still be consumed
			0xaa, // trailing byte belongs to next frame
		})
		if _, _, err := readSocks5Request(raw); err == nil {
			t.Fatal("expected error for empty FQDN in SOCKS5 request")
		}
		if raw.Len() != 1 {
			t.Fatalf("remaining bytes = %d, want 1 (port bytes not consumed)", raw.Len())
		}
	})

	t.Run("empty_fqdn_udp_header_rejected", func(t *testing.T) {
		b := buf.NewSize(32)
		defer b.Release()
		_, _ = b.Write([]byte{0x00, 0x00, 0x00, mieruconstant.Socks5FQDNAddress, 0x00, 0x00, 0x35, 'h', 'i'})
		if _, err := parseMieruSocks5UDPHeader(b); err == nil {
			t.Fatal("expected error for empty FQDN in SOCKS5 UDP header")
		}
	})

	t.Run("wrapped_detour_timeout_normalized_for_mieru_stderror", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		buffered := newMieruBufferedConn(&wrappedTimeoutConn{Conn: c1})
		_, err := buffered.Read(make([]byte, 8))
		if !mierustderror.IsTimeout(err) {
			t.Fatalf("mieruBufferedConn Read err = %v (%T), want mierustderror.IsTimeout == true", err, err)
		}

		ap := netip.MustParseAddrPort("127.0.0.1:9000")
		wrappedUDP := newMieruUDPClientPacketConn(&wrappedTimeoutPacketConn{}, ap, ap)
		_, _, err = wrappedUDP.ReadFrom(make([]byte, 8))
		if !mierustderror.IsTimeout(err) {
			t.Fatalf("mieruUDPClientPacketConn ReadFrom err = %v (%T), want mierustderror.IsTimeout == true", err, err)
		}
	})

	t.Run("native_tcp_set_deadline_expired_prevents_rearm_race", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		buffered := newMieruBufferedConn(c1)
		// Simulate StreamUnderlay.Close() calling SetDeadline(now) right before
		// readOneSegment() resets SetReadDeadline(future) and calls Read().
		if err := buffered.SetDeadline(time.Now()); err != nil {
			t.Fatalf("SetDeadline(now): %v", err)
		}
		if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatalf("SetReadDeadline(future): %v", err)
		}
		readDone := make(chan error, 1)
		go func() {
			_, err := buffered.Read(make([]byte, 1))
			readDone <- err
		}()
		select {
		case err := <-readDone:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Read after expired SetDeadline = %v, want net.ErrClosed", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Read re-armed and blocked after expired SetDeadline")
		}
	})

	t.Run("future_deadline_fires_on_deadline_less_detour", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		detourConn := &unsupportedDeadlineConn{Conn: c1, deadlineErr: os.ErrInvalid}
		buffered := newMieruBufferedConn(detourConn)
		defer buffered.Close()

		if err := buffered.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		start := time.Now()
		_, err := buffered.Read(make([]byte, 8))
		if !mierustderror.IsTimeout(err) {
			t.Fatalf("Read err = %v, want timeout", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("future deadline on deadline-less detour took %v", elapsed)
		}
	})

	t.Run("doStandardHandshake_rejects_canceled_ctx", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		ctx, cancel := context.WithCancel(context.Background())
		req, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, M.ParseSocksaddr("127.0.0.1:80"))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			buf := make([]byte, len(req))
			_, _ = io.ReadFull(c2, buf)
			_ = writeSocks5SuccessResponse(c2)
		}()
		cancel()
		if err := doStandardHandshake(ctx, c1, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("doStandardHandshake(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("dial_context_udp_rejects_invalid_destination", func(t *testing.T) {
		out := &Outbound{
			network: []string{N.NetworkTCP, N.NetworkUDP},
		}
		if _, err := out.DialContext(context.Background(), N.NetworkUDP, M.Socksaddr{}); err == nil {
			t.Fatal("expected DialContext UDP to reject invalid destination")
		}
	})

	t.Run("udp_need_additional_read_deadline_isolated_from_underlay", func(t *testing.T) {
		underlay := newBlockingTestPacketConn(true, nil)
		ap := netip.MustParseAddrPort("127.0.0.1:9000")
		wrapped := newMieruUDPClientPacketConn(underlay, ap, ap)
		defer wrapped.Close()

		if err := wrapped.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		start := time.Now()
		_, _, err := wrapped.ReadFrom(make([]byte, 64))
		if !mierustderror.IsTimeout(err) {
			t.Fatalf("ReadFrom err = %v, want timeout", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}
		if underlay.readDeadlineCalls.Load() != 0 {
			t.Fatalf("underlying PacketConn.SetReadDeadline called %d times, want 0", underlay.readDeadlineCalls.Load())
		}
		if underlay.closed.Load() {
			t.Fatal("underlying PacketConn must stay open after read timeout")
		}
	})

	t.Run("udp_deadline_less_detour_fires_future_timeout", func(t *testing.T) {
		underlay := newBlockingTestPacketConn(false, os.ErrInvalid)
		ap := netip.MustParseAddrPort("127.0.0.1:9000")
		wrapped := newMieruUDPClientPacketConn(underlay, ap, ap)
		defer wrapped.Close()

		if err := wrapped.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		start := time.Now()
		_, _, err := wrapped.ReadFrom(make([]byte, 64))
		if !mierustderror.IsTimeout(err) {
			t.Fatalf("ReadFrom err = %v, want timeout", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}
		if err := wrapped.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("socks5_response_reader_early_eof_returns_unexpected_eof", func(t *testing.T) {
		cases := []struct {
			name string
			data []byte
		}{
			{"empty", nil},
			{"short_header", []byte{0x05, 0x00, 0x00}},
			{"ipv4_header_only", []byte{0x05, 0x00, 0x00, 0x01}},
			{"fqdn_no_len", []byte{0x05, 0x00, 0x00, 0x03}},
			{"fqdn_len_only", []byte{0x05, 0x00, 0x00, 0x03, 0x04}},
			{"ipv4_truncated", []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1}},
		}
		for _, tc := range cases {
			var r socks5ResponseReader
			err := r.readFrom(bytes.NewReader(tc.data))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("%s: readFrom err = %v, want io.ErrUnexpectedEOF", tc.name, err)
			}
		}
		// Full reply with piggybacked io.EOF on the final Read must still succeed.
		var rOK socks5ResponseReader
		fullReply := []byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
		if err := rOK.readFrom(&eofWithDataReader{data: fullReply}); err != nil {
			t.Fatalf("full reply with piggybacked EOF failed: %v", err)
		}
	})

	t.Run("buffered_conn_close_disarms_deadline_conn", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c2.Close()

		detourConn := &unsupportedDeadlineConn{Conn: c1, deadlineErr: os.ErrInvalid}
		buffered := newMieruBufferedConn(detourConn)
		if err := buffered.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		// Trigger lazy deadline.NewConn creation via a non-blocking write+read.
		go func() { _, _ = c2.Write([]byte{1}) }()
		buf1 := make([]byte, 1)
		if _, err := buffered.Read(buf1); err != nil {
			t.Fatalf("Read: %v", err)
		}
		if err := buffered.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

type eofWithDataReader struct {
	data []byte
}

func (r *eofWithDataReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

type blockingTestPacketConn struct {
	needAdditional    bool
	readDeadlineErr   error
	readDeadlineCalls atomic.Int32
	closed            atomic.Bool
	closeCh           chan struct{}
	closeOnce         sync.Once
}

func newBlockingTestPacketConn(needAdditional bool, readDeadlineErr error) *blockingTestPacketConn {
	return &blockingTestPacketConn{
		needAdditional:  needAdditional,
		readDeadlineErr: readDeadlineErr,
		closeCh:         make(chan struct{}),
	}
}

func (c *blockingTestPacketConn) NeedAdditionalReadDeadline() bool {
	return c.needAdditional
}

func (c *blockingTestPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closeCh
	return 0, nil, net.ErrClosed
}

func (c *blockingTestPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	return len(p), nil
}

func (c *blockingTestPacketConn) Close() error {
	c.closed.Store(true)
	c.closeOnce.Do(func() { close(c.closeCh) })
	return nil
}

func (c *blockingTestPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}

func (c *blockingTestPacketConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *blockingTestPacketConn) SetReadDeadline(time.Time) error {
	c.readDeadlineCalls.Add(1)
	return c.readDeadlineErr
}

func (c *blockingTestPacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

type countingWipeDeadlineConn struct {
	wipeDeadlineConn
	readDeadlineCalls  atomic.Int64
	writeDeadlineCalls atomic.Int64
}

func (c *countingWipeDeadlineConn) SetReadDeadline(t time.Time) error {
	c.readDeadlineCalls.Add(1)
	return c.wipeDeadlineConn.SetReadDeadline(t)
}

func (c *countingWipeDeadlineConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadlineCalls.Add(1)
	return c.wipeDeadlineConn.SetWriteDeadline(t)
}

func TestMieruSessionConnZeroDeadlineFastPathAndTransitions(t *testing.T) {
	mock := &countingWipeDeadlineConn{}
	sc := newMieruSessionConn(mock, nil)

	buf1 := make([]byte, 1)
	for range 5 {
		if n, err := sc.Read(buf1); err != nil || n != 1 {
			t.Fatalf("steady-state Read = (%d, %v), want (1, nil)", n, err)
		}
		if n, err := sc.Write(buf1); err != nil || n != 1 {
			t.Fatalf("steady-state Write = (%d, %v), want (1, nil)", n, err)
		}
	}
	if got := mock.readDeadlineCalls.Load(); got != 0 {
		t.Fatalf("steady-state SetReadDeadline calls = %d, want 0", got)
	}
	if got := mock.writeDeadlineCalls.Load(); got != 0 {
		t.Fatalf("steady-state SetWriteDeadline calls = %d, want 0", got)
	}

	// Non-zero read deadline must re-apply on every Read (persistent semantics).
	future := time.Now().Add(time.Minute)
	if err := sc.SetReadDeadline(future); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := sc.Read(buf1); err != nil || n != 1 {
			t.Fatalf("deadline Read = (%d, %v), want (1, nil)", n, err)
		}
	}
	if got := mock.readDeadlineCalls.Load(); got != 3 {
		t.Fatalf("SetReadDeadline calls with active deadline = %d, want 3 (1 set + 2 reads)", got)
	}
	// Clearing to zero must restore the fast path.
	if err := sc.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if n, err := sc.Read(buf1); err != nil || n != 1 {
			t.Fatalf("post-clear Read = (%d, %v), want (1, nil)", n, err)
		}
	}
	if got := mock.readDeadlineCalls.Load(); got != 4 {
		t.Fatalf("SetReadDeadline calls after clearing to zero = %d, want 4", got)
	}

	// Same transition checks for write deadlines.
	if err := sc.SetWriteDeadline(future); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := sc.Write(buf1); err != nil || n != 1 {
			t.Fatalf("deadline Write = (%d, %v), want (1, nil)", n, err)
		}
	}
	if got := mock.writeDeadlineCalls.Load(); got != 3 {
		t.Fatalf("SetWriteDeadline calls with active deadline = %d, want 3", got)
	}
	if err := sc.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if n, err := sc.Write(buf1); err != nil || n != 1 {
			t.Fatalf("post-clear Write = (%d, %v), want (1, nil)", n, err)
		}
	}
	if got := mock.writeDeadlineCalls.Load(); got != 4 {
		t.Fatalf("SetWriteDeadline calls after clearing to zero = %d, want 4", got)
	}

	// Concurrent deadline toggles + Read/Write under -race.
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		b := make([]byte, 1)
		for range 200 {
			_, _ = sc.Read(b)
		}
	}()
	go func() {
		defer wg.Done()
		b := []byte{'a'}
		for range 200 {
			_, _ = sc.Write(b)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 200 {
			if i%2 == 0 {
				_ = sc.SetReadDeadline(time.Now().Add(time.Minute))
			} else {
				_ = sc.SetReadDeadline(time.Time{})
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 200 {
			if i%2 == 0 {
				_ = sc.SetWriteDeadline(time.Now().Add(time.Minute))
			} else {
				_ = sc.SetWriteDeadline(time.Time{})
			}
		}
	}()
	wg.Wait()
}

type countingPacketConn struct {
	net.PacketConn
	readDeadlineCalls atomic.Int64
	readFromCalls     atomic.Int64
	writeToCalls      atomic.Int64
}

func (c *countingPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.readFromCalls.Add(1)
	return c.PacketConn.ReadFrom(p)
}

func (c *countingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.writeToCalls.Add(1)
	return c.PacketConn.WriteTo(p, addr)
}

func (c *countingPacketConn) SetReadDeadline(t time.Time) error {
	c.readDeadlineCalls.Add(1)
	return c.PacketConn.SetReadDeadline(t)
}

type replaceablePacketConnWrapper struct {
	net.PacketConn
}

func (w *replaceablePacketConnWrapper) Upstream() any           { return w.PacketConn }
func (w *replaceablePacketConnWrapper) ReaderReplaceable() bool { return true }
func (w *replaceablePacketConnWrapper) WriterReplaceable() bool { return true }

func TestMieruDeadlineCoalescingEdgeCases(t *testing.T) {
	t.Run("shouldCoalesceReadDeadline_rules", func(t *testing.T) {
		now := time.Now()
		if shouldCoalesceReadDeadline(false, now.Add(60*time.Second), now.Add(60*time.Second)) {
			t.Fatal("must not coalesce first deadline (!hasApplied)")
		}
		if shouldCoalesceReadDeadline(true, time.Time{}, now.Add(60*time.Second)) {
			t.Fatal("must not coalesce when applied is zero")
		}
		if shouldCoalesceReadDeadline(true, now.Add(60*time.Second), time.Time{}) {
			t.Fatal("must not coalesce zero requested deadline")
		}
		if shouldCoalesceReadDeadline(true, now.Add(60*time.Second), now.Add(-time.Second)) {
			t.Fatal("must not coalesce expired requested deadline")
		}
		if shouldCoalesceReadDeadline(true, now.Add(60*time.Second), now.Add(10*time.Second)) {
			t.Fatal("must not coalesce shorter requested deadline")
		}
		if shouldCoalesceReadDeadline(true, now.Add(10*time.Second), now.Add(20*time.Second)) {
			t.Fatal("must not coalesce when remaining < 30s")
		}
		if shouldCoalesceReadDeadline(true, now.Add(60*time.Second), now.Add(10*time.Minute)) {
			t.Fatal("must not coalesce when requested is far beyond 2x remaining")
		}
		if !shouldCoalesceReadDeadline(true, now.Add(60*time.Second), now.Add(60*time.Second+50*time.Millisecond)) {
			t.Fatal("expected far-future 60s deadline to coalesce")
		}
		if !shouldCoalesceReadDeadline(true, now.Add(90*time.Second), now.Add(120*time.Second)) {
			t.Fatal("expected far-future 120s deadline with 90s remaining to coalesce")
		}
	})

	t.Run("buffered_conn_coalesce_shorter_zero_expired_close", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		accepted := make(chan net.Conn, 1)
		go func() {
			c, aErr := ln.Accept()
			if aErr == nil {
				accepted <- c
			}
		}()
		rawClient, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer rawClient.Close()
		server := <-accepted
		defer server.Close()

		counted := &countingStreamConn{Conn: rawClient}
		bc := newMieruBufferedConn(counted)
		defer bc.Close()

		// Stream 256 KiB (at least 4 full 64 KiB refills) with a fresh 60s deadline
		// every 1 KiB chunk: underlying SetReadDeadline must coalesce to 1 call.
		const total = 256 * 1024
		writeDone := make(chan error, 1)
		go func() {
			_, wErr := server.Write(bytes.Repeat([]byte{0x7e}, total))
			writeDone <- wErr
		}()
		chunk := make([]byte, 1024)
		for rem := total; rem > 0; rem -= len(chunk) {
			if err := bc.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(bc, chunk); err != nil {
				t.Fatal(err)
			}
			if err := bc.SetReadDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		if wErr := <-writeDone; wErr != nil {
			t.Fatal(wErr)
		}
		if got := counted.readDeadlineSets.Load(); got != 1 {
			t.Fatalf("coalesced refills readDeadlineSets = %d, want 1", got)
		}

		// Shorter deadline (30ms) after coalesced 60s must propagate immediately and time out.
		if err := bc.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := bc.Read(chunk[:1]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("shorter deadline Read err = %v, want os.ErrDeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("shorter deadline took %v", elapsed)
		}

		// Zero deadline must propagate and allow delayed data to arrive.
		if err := bc.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(40 * time.Millisecond)
			_, _ = server.Write([]byte("0123456789"))
		}()
		got2 := make([]byte, 2)
		if _, err := io.ReadFull(bc, got2); err != nil {
			t.Fatalf("zero-deadline Read: %v", err)
		}
		if string(got2) != "01" {
			t.Fatalf("got %q, want 01", got2)
		}

		// Expired deadline while buffered data remains in bufio.Reader must fail immediately,
		// and clearing to zero must recover the remaining buffered bytes intact.
		if err := bc.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := bc.Read(chunk[:1]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expired deadline on buffered data err = %v, want os.ErrDeadlineExceeded", err)
		}
		if err := bc.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		rest := make([]byte, 8)
		if _, err := io.ReadFull(bc, rest); err != nil {
			t.Fatalf("Read remaining buffered bytes after clear: %v", err)
		}
		if string(rest) != "23456789" {
			t.Fatalf("rest = %q, want 23456789", rest)
		}

		// Close during blocked Read with 60s deadline must unblock promptly.
		if err := bc.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
			t.Fatal(err)
		}
		readDone := make(chan error, 1)
		go func() {
			_, rErr := bc.Read(chunk[:1])
			readDone <- rErr
		}()
		time.Sleep(15 * time.Millisecond)
		if err := bc.Close(); err != nil {
			t.Fatalf("Close during Read: %v", err)
		}
		select {
		case rErr := <-readDone:
			if rErr == nil {
				t.Fatal("expected error from Read interrupted by Close")
			}
		case <-time.After(time.Second):
			t.Fatal("blocked Read did not unblock after Close")
		}
	})

	t.Run("udp_client_packet_conn_coalesce_edge_cases_and_addrport", func(t *testing.T) {
		server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		clientRaw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer clientRaw.Close()

		serverAP := server.LocalAddr().(*net.UDPAddr).AddrPort()
		counted := &countingPacketConn{PacketConn: clientRaw}
		wrapped := newMieruUDPClientPacketConn(counted, serverAP, serverAP)

		// 50 consecutive 60s deadlines must coalesce to 1 underlying SetReadDeadline.
		for range 50 {
			if err := wrapped.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		if got := counted.readDeadlineCalls.Load(); got != 1 {
			t.Fatalf("coalesced UDP client SetReadDeadline calls = %d, want 1", got)
		}

		// Non-replaceable wrapper must NOT be bypassed by ReadFromUDPAddrPort/WriteToUDPAddrPort.
		if _, err := wrapped.WriteTo([]byte("ping"), server.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		if counted.writeToCalls.Load() != 1 {
			t.Fatalf("non-replaceable wrapper WriteTo calls = %d, want 1", counted.writeToCalls.Load())
		}

		// Shorter deadline propagates immediately and fires cleanly.
		if err := wrapped.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if got := counted.readDeadlineCalls.Load(); got != 2 {
			t.Fatalf("shorter UDP client SetReadDeadline calls = %d, want 2", got)
		}
		if _, _, err := wrapped.ReadFrom(make([]byte, 32)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("shorter UDP client ReadFrom err = %v, want os.ErrDeadlineExceeded", err)
		}
		if counted.readFromCalls.Load() != 1 {
			t.Fatalf("non-replaceable wrapper ReadFrom calls = %d, want 1", counted.readFromCalls.Load())
		}

		// Zero deadline propagates immediately.
		if err := wrapped.SetReadDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		if got := counted.readDeadlineCalls.Load(); got != 3 {
			t.Fatalf("zero UDP client SetReadDeadline calls = %d, want 3", got)
		}

		// Expired deadline unblocks a concurrent blocked ReadFrom.
		readDone := make(chan error, 1)
		go func() {
			_, _, rErr := wrapped.ReadFrom(make([]byte, 32))
			readDone <- rErr
		}()
		time.Sleep(15 * time.Millisecond)
		if err := wrapped.SetReadDeadline(time.Now()); err != nil {
			t.Fatal(err)
		}
		select {
		case rErr := <-readDone:
			if !errors.Is(rErr, os.ErrDeadlineExceeded) {
				t.Fatalf("expired UDP client ReadFrom err = %v, want os.ErrDeadlineExceeded", rErr)
			}
		case <-time.After(time.Second):
			t.Fatal("blocked UDP client ReadFrom did not unblock on expired deadline")
		}

		// Replaceable *net.UDPConn uses ReadFromUDPAddrPort/WriteToUDPAddrPort fast path.
		directRaw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer directRaw.Close()
		directWrapped := newMieruUDPClientPacketConn(&replaceablePacketConnWrapper{PacketConn: directRaw}, serverAP, serverAP).(*mieruUDPClientPacketConn)
		if directWrapped.readAddrPort == nil || directWrapped.writeAddrPort == nil {
			t.Fatal("expected replaceable *net.UDPConn to activate AddrPort fast path")
		}
		if _, err := directWrapped.WriteTo([]byte("fast"), server.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		bufIn := make([]byte, 32)
		_ = server.SetReadDeadline(time.Now().Add(time.Second))
		// Drain "ping" from earlier test first, then echo "fast".
		for {
			n, from, rErr := server.ReadFromUDP(bufIn)
			if rErr != nil {
				t.Fatalf("server ReadFromUDP: %v", rErr)
			}
			if string(bufIn[:n]) == "fast" {
				if _, wErr := server.WriteToUDP([]byte("ok-fast"), from); wErr != nil {
					t.Fatal(wErr)
				}
				break
			}
		}
		_ = directWrapped.SetReadDeadline(time.Now().Add(time.Second))
		n, from, err := directWrapped.ReadFrom(bufIn)
		if err != nil {
			t.Fatalf("directWrapped ReadFrom: %v", err)
		}
		if string(bufIn[:n]) != "ok-fast" || from != directWrapped.expectedUDP {
			t.Fatalf("directWrapped ReadFrom = (%q, %v), want (ok-fast, cached expectedUDP)", bufIn[:n], from)
		}
	})

	t.Run("udp_listener_conn_coalesce_and_addrport", func(t *testing.T) {
		raw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()

		counted := &countingPacketConn{PacketConn: raw}
		ul := newMieruUDPListenerConn(counted, nil)
		for range 50 {
			if err := ul.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		if got := counted.readDeadlineCalls.Load(); got != 1 {
			t.Fatalf("coalesced UDP listener SetReadDeadline calls = %d, want 1", got)
		}
		if err := ul.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if got := counted.readDeadlineCalls.Load(); got != 2 {
			t.Fatalf("shorter UDP listener SetReadDeadline calls = %d, want 2", got)
		}
		if _, _, err := ul.ReadFrom(make([]byte, 32)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("shorter UDP listener ReadFrom err = %v, want os.ErrDeadlineExceeded", err)
		}
		if err := ul.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
		if got := counted.readDeadlineCalls.Load(); got != 3 {
			t.Fatalf("zero UDP listener SetDeadline calls = %d, want 3", got)
		}

		// Direct *net.UDPConn listener uses AddrPort fast path + last-client cache.
		srvRaw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer srvRaw.Close()
		srv := newMieruUDPListenerConn(srvRaw, nil)
		if srv.readAddrPort == nil || srv.writeAddrPort == nil {
			t.Fatal("expected *net.UDPConn listener to activate AddrPort fast path")
		}
		cli, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		_, _ = cli.WriteToUDP([]byte("pkt1"), srvRaw.LocalAddr().(*net.UDPAddr))
		_, _ = cli.WriteToUDP([]byte("pkt2"), srvRaw.LocalAddr().(*net.UDPAddr))
		_ = srv.SetReadDeadline(time.Now().Add(time.Second))
		b := make([]byte, 32)
		n1, addr1, err := srv.ReadFrom(b)
		if err != nil || string(b[:n1]) != "pkt1" {
			t.Fatalf("pkt1 ReadFrom = (%q, %v)", b[:n1], err)
		}
		n2, addr2, err := srv.ReadFrom(b)
		if err != nil || string(b[:n2]) != "pkt2" {
			t.Fatalf("pkt2 ReadFrom = (%q, %v)", b[:n2], err)
		}
		if addr1 != addr2 {
			t.Fatalf("expected repeated peer *net.UDPAddr to be cached/reused: %p vs %p", addr1, addr2)
		}
		if _, err := srv.WriteTo([]byte("reply"), addr1); err != nil {
			t.Fatalf("listener WriteTo: %v", err)
		}
		_ = cli.SetReadDeadline(time.Now().Add(time.Second))
		nr, _, err := cli.ReadFromUDP(b)
		if err != nil || string(b[:nr]) != "reply" {
			t.Fatalf("cli ReadFromUDP = (%q, %v)", b[:nr], err)
		}
	})
}

func TestMieruConnConcurrentCloseAndPacketFastPath(t *testing.T) {
	t.Run("buffered_conn", func(t *testing.T) {
		const rounds = 64
		var wg sync.WaitGroup
		for i := range rounds {
			c1, c2 := net.Pipe()
			bc := newMieruBufferedConn(c1)

			// Start a blocked Read and race two concurrent Close() calls against it.
			readStarted := make(chan struct{})
			wg.Add(3)
			go func(idx int) {
				defer wg.Done()
				close(readStarted)
				var b [32]byte
				_, _ = bc.Read(b[:])
				// Subsequent Read after Close must cleanly report net.ErrClosed.
				_, _ = bc.Read(b[:])
			}(i)
			go func() {
				defer wg.Done()
				<-readStarted
				_ = bc.Close()
			}()
			go func() {
				defer wg.Done()
				<-readStarted
				_ = bc.Close()
				_ = c2.Close()
			}()

			// Concurrently verify clean data delivery on an independent buffered conn.
			p1, p2 := net.Pipe()
			clean := newMieruBufferedConn(p1)
			want := fmt.Sprintf("clean-stream-%03d", i)
			go func() {
				_, _ = p2.Write([]byte(want))
				_ = p2.Close()
			}()
			got := make([]byte, len(want))
			if _, err := io.ReadFull(clean, got); err != nil {
				t.Fatalf("round %d clean ReadFull: %v", i, err)
			}
			if string(got) != want {
				t.Fatalf("round %d clean got %q, want %q", i, got, want)
			}
			_ = clean.Close()
			if _, err := clean.Read(got[:1]); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("round %d Read after Close = %v, want net.ErrClosed", i, err)
			}
		}
		wg.Wait()
	})

	t.Run("packet_conn", func(t *testing.T) {
		const rounds = 64
		dest := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.25"), 53)
		var wg sync.WaitGroup
		for i := range rounds {
			c1, c2 := net.Pipe()
			pc := newMieruPacketConn(c1)

			readStarted := make(chan struct{})
			wg.Add(3)
			go func() {
				defer wg.Done()
				close(readStarted)
				b := buf.NewPacket()
				defer b.Release()
				_, _ = pc.ReadPacket(b)
				b.Reset()
				_, _ = pc.ReadPacket(b)
			}()
			go func() {
				defer wg.Done()
				<-readStarted
				_ = pc.Close()
			}()
			go func() {
				defer wg.Done()
				<-readStarted
				_ = pc.Close()
				_ = c2.Close()
			}()

			// Concurrently exercise sync.Pool reuse on a clean mieruPacketConn.
			p1, p2 := net.Pipe()
			clean := newMieruPacketConn(p1)
			sender := newMieruPacketConn(p2)
			want := fmt.Sprintf("clean-packet-%03d", i)
			go func() {
				_, _ = sender.WriteTo([]byte(want), dest.UDPAddr())
				_ = sender.Close()
			}()
			rb := buf.NewPacket()
			gotDest, err := clean.ReadPacket(rb)
			got := string(rb.Bytes())
			rb.Release()
			if err != nil {
				t.Fatalf("round %d clean ReadPacket: %v", i, err)
			}
			if gotDest != dest || got != want {
				t.Fatalf("round %d clean got (%v, %q), want (%v, %q)", i, gotDest, got, dest, want)
			}
			_ = clean.Close()
			rb2 := buf.NewPacket()
			_, err = clean.ReadPacket(rb2)
			rb2.Release()
			if !E.IsClosed(err) {
				t.Fatalf("round %d ReadPacket after Close = %v, want closed error", i, err)
			}
		}
		wg.Wait()
	})

	t.Run("packet_conn_buffered_peek_fast_path", func(t *testing.T) {
		var wire bytes.Buffer
		cases := []struct {
			dest    M.Socksaddr
			payload []byte
		}{
			{M.SocksaddrFrom(netip.MustParseAddr("198.51.100.1"), 53), []byte("ipv4-payload")},
			{M.SocksaddrFrom(netip.MustParseAddr("2001:db8::1"), 443), []byte("ipv6-payload")},
			{M.ParseSocksaddrHostPort("fast.example.test", 8443), []byte("fqdn-payload")},
			{M.SocksaddrFrom(netip.MustParseAddr("198.51.100.2"), 9000), nil},
		}
		// Write all 4 frames into a single contiguous wire buffer so a single
		// Read fills bufio.Reader and packets 2..4 execute the Peek+Discard path.
		for _, tc := range cases {
			socksHdrLen := mieruSocks5HeaderLen + socks5AddrPortLen(tc.dest)
			frameLen := socksHdrLen + len(tc.payload)
			hdr := make([]byte, mieruFrameHeaderLen+socksHdrLen)
			writeSocks5UDPFrameHeader(hdr, frameLen, tc.dest)
			wire.Write(hdr)
			wire.Write(tc.payload)
			wire.WriteByte(mieruPacketSuffix)
		}
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() {
			_, _ = c2.Write(wire.Bytes())
			_ = c2.Close()
		}()
		pc := newMieruPacketConn(c1)
		for i, tc := range cases {
			b := buf.NewPacket()
			b.Resize(32, 0) // verify front headroom is preserved
			dest, err := pc.ReadPacket(b)
			if err != nil {
				b.Release()
				t.Fatalf("case %d ReadPacket: %v", i, err)
			}
			if dest != tc.dest || !bytes.Equal(b.Bytes(), tc.payload) {
				got := string(b.Bytes())
				b.Release()
				t.Fatalf("case %d got (%v, %q), want (%v, %q)", i, dest, got, tc.dest, tc.payload)
			}
			if i > 0 && b.Start() != 32 {
				start := b.Start()
				b.Release()
				t.Fatalf("case %d buffered Peek fast path shifted buffer Start to %d, want 32", i, start)
			}
			b.Release()
		}
	})
}

type noDeadlineTrackConn struct {
	net.Conn
	setDeadlineCalls atomic.Int64
	closed           atomic.Bool
}

func (c *noDeadlineTrackConn) SetDeadline(t time.Time) error {
	c.setDeadlineCalls.Add(1)
	return c.Conn.SetDeadline(t)
}

func (c *noDeadlineTrackConn) SetReadDeadline(t time.Time) error {
	c.setDeadlineCalls.Add(1)
	return c.Conn.SetReadDeadline(t)
}

func (c *noDeadlineTrackConn) SetWriteDeadline(t time.Time) error {
	c.setDeadlineCalls.Add(1)
	return c.Conn.SetWriteDeadline(t)
}

func (c *noDeadlineTrackConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestMieruStandardHandshakeTimeoutWithoutSetDeadline(t *testing.T) {
	t.Run("success_never_calls_set_deadline", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		tracked := &noDeadlineTrackConn{Conn: c1}
		req, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, M.ParseSocksaddrHostPort("example.test", 443))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			cmd, dest, rErr := readSocks5Request(c2)
			if rErr != nil || cmd != mieruconstant.Socks5ConnectCmd || dest.Fqdn != "example.test" || dest.Port != 443 {
				return
			}
			_ = writeSocks5SuccessResponse(c2)
		}()
		if err := doStandardHandshakeWithTimeout(context.Background(), tracked, req, time.Second); err != nil {
			t.Fatalf("doStandardHandshakeWithTimeout: %v", err)
		}
		if got := tracked.setDeadlineCalls.Load(); got != 0 {
			t.Fatalf("Set*Deadline called %d times, want 0", got)
		}
		if tracked.closed.Load() {
			t.Fatal("conn unexpectedly closed after successful handshake")
		}
	})

	t.Run("timeout_closes_conn_and_returns_deadline_exceeded", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		tracked := &noDeadlineTrackConn{Conn: c1}
		req, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, M.ParseSocksaddr("127.0.0.1:80"))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			// Consume request then stall forever without replying.
			_, _ = io.ReadFull(c2, make([]byte, len(req)))
		}()
		start := time.Now()
		err = doStandardHandshakeWithTimeout(context.Background(), tracked, req, 40*time.Millisecond)
		if !errors.Is(err, os.ErrDeadlineExceeded) || !E.IsTimeout(err) {
			t.Fatalf("stalled handshake err = %v, want os.ErrDeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stalled handshake took %v", elapsed)
		}
		if !tracked.closed.Load() {
			t.Fatal("expected stalled handshake timeout to close conn")
		}
		if got := tracked.setDeadlineCalls.Load(); got != 0 {
			t.Fatalf("Set*Deadline called %d times, want 0", got)
		}
	})

	t.Run("encodeSocks5Request_wire_compat", func(t *testing.T) {
		dests := []M.Socksaddr{
			M.SocksaddrFrom(netip.MustParseAddr("198.51.100.1"), 443),
			M.SocksaddrFrom(netip.MustParseAddr("::ffff:198.51.100.2"), 8080),
			M.SocksaddrFrom(netip.MustParseAddr("2001:db8::cafe"), 53),
			M.ParseSocksaddrHostPort("wire.example.test", 8443),
		}
		for _, dest := range dests {
			got, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, dest)
			if err != nil {
				t.Fatalf("encodeSocks5Request(%v): %v", dest, err)
			}
			// Compare byte-for-byte with sing's SocksaddrSerializer reference encoding.
			ref := buf.NewSize(3 + M.SocksaddrSerializer.AddrPortLen(dest.Unwrap()))
			_ = ref.WriteByte(mieruconstant.Socks5Version)
			_ = ref.WriteByte(mieruconstant.Socks5ConnectCmd)
			_ = ref.WriteByte(0x00)
			if err := M.SocksaddrSerializer.WriteAddrPort(ref, dest.Unwrap()); err != nil {
				ref.Release()
				t.Fatal(err)
			}
			want := append([]byte(nil), ref.Bytes()...)
			ref.Release()
			if !bytes.Equal(got, want) {
				t.Fatalf("encodeSocks5Request(%v) = %x, want %x", dest, got, want)
			}
			// Also round-trip through readSocks5Request.
			cmd, parsed, err := readSocks5Request(bytes.NewReader(got))
			if err != nil || cmd != mieruconstant.Socks5ConnectCmd || parsed != dest.Unwrap() {
				t.Fatalf("readSocks5Request round-trip = (%d, %v, %v), want (CONNECT, %v, nil)", cmd, parsed, err, dest.Unwrap())
			}
		}
	})

	t.Run("shorter_ctx_deadline_returns_context_deadline_exceeded", func(t *testing.T) {
		req, err := encodeSocks5Request(mieruconstant.Socks5ConnectCmd, M.ParseSocksaddr("127.0.0.1:80"))
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			c1, c2 := net.Pipe()
			tracked := &noDeadlineTrackConn{Conn: c1}
			go func() {
				_, _ = io.ReadFull(c2, make([]byte, len(req)))
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			err = doStandardHandshakeWithTimeout(ctx, tracked, req, time.Second)
			cancel()
			_ = c1.Close()
			_ = c2.Close()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("shorter ctx deadline err = %v, want context.DeadlineExceeded", err)
			}
			if !tracked.closed.Load() {
				t.Fatal("expected shorter ctx deadline expiry to close conn")
			}
			if got := tracked.setDeadlineCalls.Load(); got != 0 {
				t.Fatalf("Set*Deadline called %d times, want 0", got)
			}
		}
	})
}

type scriptedCoalesceTimeoutConn struct {
	net.Conn
	inFirstRead  chan struct{}
	releaseFirst chan struct{}
	mu           sync.Mutex
	reads        int
	deadlines    []time.Time
	payload      []byte
}

func (c *scriptedCoalesceTimeoutConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	c.reads++
	attempt := c.reads
	c.mu.Unlock()
	if attempt == 1 {
		close(c.inFirstRead)
		<-c.releaseFirst
		return 0, os.ErrDeadlineExceeded
	}
	return copy(p, c.payload), nil
}

func (c *scriptedCoalesceTimeoutConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, t)
	c.mu.Unlock()
	return nil
}

func (c *scriptedCoalesceTimeoutConn) Close() error { return nil }

func TestMieruBufferedConnConcurrentCoalescedExtensionDuringRead(t *testing.T) {
	inner := &scriptedCoalesceTimeoutConn{
		inFirstRead:  make(chan struct{}),
		releaseFirst: make(chan struct{}),
		payload:      []byte("after-rearm"),
	}
	bc := newMieruBufferedConn(inner)
	defer bc.Close()

	// Start Read with first deadline T0+40s (not coalesced on entry).
	t1 := time.Now().Add(40 * time.Second)
	if err := bc.SetReadDeadline(t1); err != nil {
		t.Fatal(err)
	}

	type readResult struct {
		data string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		bufOut := make([]byte, len(inner.payload))
		n, err := bc.Read(bufOut)
		done <- readResult{data: string(bufOut[:n]), err: err}
	}()

	// Wait until rawRead is actively inside inner.Read (c.reading == true), then
	// extend deadline to T0+60s so SetReadDeadline coalesces it (leaving
	// appliedDeadline = T0+40s while pendingDeadline = T0+60s).
	<-inner.inFirstRead
	t2 := time.Now().Add(60 * time.Second)
	if err := bc.SetReadDeadline(t2); err != nil {
		t.Fatal(err)
	}
	inner.mu.Lock()
	appliedBeforeTimeout := len(inner.deadlines)
	inner.mu.Unlock()
	if appliedBeforeTimeout != 1 {
		t.Fatalf("expected concurrent T0+60s extension to coalesce while reading, got %d SetReadDeadline calls", appliedBeforeTimeout)
	}

	// Simulate T0+40s expiring: rawRead must detect appliedDeadline < pendingDeadline
	// under deadlineMu, re-arm inner.SetReadDeadline(t2), and return payload instead
	// of a premature timeout.
	close(inner.releaseFirst)
	res := <-done
	if res.err != nil {
		t.Fatalf("Read returned premature error after concurrent coalesced extension: %v", res.err)
	}
	if res.data != "after-rearm" {
		t.Fatalf("Read data = %q, want after-rearm", res.data)
	}
	inner.mu.Lock()
	defer inner.mu.Unlock()
	if len(inner.deadlines) != 2 || !inner.deadlines[1].Equal(t2) {
		t.Fatalf("expected re-arm with extended deadline %v, got %v", t2, inner.deadlines)
	}
}

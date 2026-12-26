package mieru

import (
	"bytes"
	"net"
	"net/netip"
	"testing"
	"time"

	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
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

type memoryPacketConn struct {
	lastPacket []byte
}

func (c *memoryPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n := copy(p, c.lastPacket)
	return n, nil, nil
}

func (c *memoryPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.lastPacket = append(c.lastPacket[:0], p...)
	return len(p), nil
}

func (c *memoryPacketConn) Close() error                     { return nil }
func (c *memoryPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *memoryPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *memoryPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memoryPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestMieruPacketConnRoundTripAndHeadroom(t *testing.T) {
	mem := &memoryPacketConn{}
	pc := &mieruPacketConn{PacketConn: mem}

	if got := N.CalculateFrontHeadroom(pc); got != 3+M.MaxSocksaddrLength {
		t.Fatalf("FrontHeadroom = %d, want %d", got, 3+M.MaxSocksaddrLength)
	}
	if got := N.CalculateReaderOverhead(pc); got != 3+M.MaxSocksaddrLength {
		t.Fatalf("ReaderOverhead = %d, want %d", got, 3+M.MaxSocksaddrLength)
	}

	destinations := []M.Socksaddr{
		M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 53),
		M.SocksaddrFrom(netip.MustParseAddr("2001:db8::42"), 443),
		M.SocksaddrFrom(netip.MustParseAddr("::ffff:198.51.100.20"), 8080),
		M.ParseSocksaddrHostPort("udp.example.test", 5353),
	}
	payload := []byte("mieru-udp-payload-0123456789")

	for _, withHeadroom := range []bool{true, false} {
		for _, destination := range destinations {
			var buffer *buf.Buffer
			if withHeadroom {
				buffer = buf.NewSize(pc.FrontHeadroom() + len(payload))
				buffer.Resize(pc.FrontHeadroom(), 0)
			} else {
				buffer = buf.NewSize(len(payload))
			}
			if _, err := buffer.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := pc.WritePacket(buffer, destination); err != nil {
				t.Fatalf("WritePacket(%v, headroom=%v): %v", destination, withHeadroom, err)
			}

			readBuf := buf.NewPacket()
			gotDest, err := pc.ReadPacket(readBuf)
			if err != nil {
				readBuf.Release()
				t.Fatalf("ReadPacket(%v, headroom=%v): %v", destination, withHeadroom, err)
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

	invalidBuf := buf.NewSize(4)
	if err := pc.WritePacket(invalidBuf, M.Socksaddr{}); err == nil {
		t.Fatal("expected error for invalid destination")
	}
}

func BenchmarkMieruPacketConnWritePacket(b *testing.B) {
	mem := &memoryPacketConn{lastPacket: make([]byte, 0, 2048)}
	pc := &mieruPacketConn{PacketConn: mem}
	destination := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.10"), 443)
	payload := make([]byte, 1200)
	headroom := pc.FrontHeadroom()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		buffer := buf.NewSize(headroom + len(payload))
		buffer.Resize(headroom, 0)
		_, _ = buffer.Write(payload)
		if err := pc.WritePacket(buffer, destination); err != nil {
			b.Fatal(err)
		}
	}
}

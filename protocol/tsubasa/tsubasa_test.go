package tsubasa_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/certificate"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/adapter/service"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/dns/transport/hosts"
	"github.com/sagernet/sing-box/dns/transport/local"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/direct"
	"github.com/sagernet/sing-box/protocol/socks"
	"github.com/sagernet/sing-box/protocol/tsubasa"
	"github.com/sagernet/sing-box/protocol/vless"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	singService "github.com/sagernet/sing/service"
)

func testBoxContext() context.Context {
	inReg := inbound.NewRegistry()
	direct.RegisterInbound(inReg)
	socks.RegisterInbound(inReg)
	tsubasa.RegisterInbound(inReg)
	vless.RegisterInbound(inReg)

	outReg := outbound.NewRegistry()
	direct.RegisterOutbound(outReg)
	socks.RegisterOutbound(outReg)
	tsubasa.RegisterOutbound(outReg)
	vless.RegisterOutbound(outReg)

	dnsReg := dns.NewTransportRegistry()
	hosts.RegisterTransport(dnsReg)
	local.RegisterTransport(dnsReg)

	return box.Context(
		context.Background(),
		inReg,
		outReg,
		endpoint.NewRegistry(),
		dnsReg,
		service.NewRegistry(),
		certificate.NewRegistry(),
	)
}

func boolPtr(v bool) *bool { return &v }

type testRouter struct {
	adapter.Router
	mu              sync.Mutex
	seenTCPUsers    []string
	seenUDPUsers    []string
	seenUDPTimeouts []time.Duration
	seenSources     []M.Socksaddr
	dialer          net.Dialer
}

func (r *testRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.seenTCPUsers = append(r.seenTCPUsers, metadata.User)
	r.seenSources = append(r.seenSources, metadata.Source)
	r.mu.Unlock()

	defer conn.Close()
	target, err := r.dialer.DialContext(ctx, "tcp", metadata.Destination.String())
	if err != nil {
		if onClose != nil {
			onClose(err)
		}
		return
	}
	defer target.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(target, conn)
		if tc, ok := target.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(conn, target)
	<-done
	if onClose != nil {
		onClose(nil)
	}
}

func (r *testRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.mu.Lock()
	r.seenUDPUsers = append(r.seenUDPUsers, metadata.User)
	r.seenUDPTimeouts = append(r.seenUDPTimeouts, metadata.UDPTimeout)
	r.seenSources = append(r.seenSources, metadata.Source)
	r.mu.Unlock()

	defer conn.Close()
	udpConn, err := net.Dial("udp", metadata.Destination.String())
	if err != nil {
		if onClose != nil {
			onClose(err)
		}
		return
	}
	defer udpConn.Close()

	stop := make(chan struct{})
	go func() {
		defer close(stop)
		readBuf := make([]byte, 65535)
		for {
			_ = udpConn.SetReadDeadline(time.Now().Add(5 * time.Second))
			n, err := udpConn.Read(readBuf)
			if err != nil {
				return
			}
			b := buf.NewSize(n)
			_, _ = b.Write(readBuf[:n])
			if err := conn.WritePacket(b, metadata.Destination); err != nil {
				return
			}
		}
	}()

	for {
		b := buf.NewSize(65535)
		_, err := conn.ReadPacket(b)
		if err != nil {
			b.Release()
			break
		}
		_, werr := udpConn.Write(b.Bytes())
		b.Release()
		if werr != nil {
			break
		}
	}
	_ = udpConn.Close()
	<-stop
	if onClose != nil {
		onClose(nil)
	}
}

func startTCPEcho(t *testing.T) (M.Socksaddr, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return M.SocksaddrFromNet(ln.Addr()), func() {
		_ = ln.Close()
		wg.Wait()
	}
}

func startUDPEcho(t *testing.T, prefix string) (M.Socksaddr, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			resp := append([]byte(prefix), b[:n]...)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return M.SocksaddrFromNet(pc.LocalAddr()), func() {
		_ = pc.Close()
		<-done
	}
}

func TestTsubasaOptionValidation(t *testing.T) {
	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-test")

	// Outbound validation errors
	outCases := []struct {
		name string
		opts option.TsubasaOutboundOptions
		want string
	}{
		{
			name: "rejects detour with faketcp",
			opts: option.TsubasaOutboundOptions{
				DialerOptions: option.DialerOptions{Detour: "upstream"},
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:      "secret",
				Transport:     "faketcp",
			},
			want: "outbound manager",
		},
		{
			name: "missing password",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
			},
			want: "password",
		},
		{
			name: "missing server",
			opts: option.TsubasaOutboundOptions{
				Password: "secret",
			},
			want: "server",
		},
		{
			name: "obfs and quic look conflict",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:      "secret",
				Obfs:          true,
				Look:          "quic",
				LookName:      "www.example.com",
			},
			want: "obfuscation",
		},
		{
			name: "invalid max_rate",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:      "secret",
				MaxRate:       "not-a-rate",
			},
			want: "max_rate",
		},
		{
			name: "look_name without look",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:      "secret",
				LookName:      "www.example.com",
			},
			want: "look",
		},
		{
			name: "negative stream_send_buffer",
			opts: option.TsubasaOutboundOptions{
				ServerOptions:    option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:         "secret",
				StreamSendBuffer: -1,
			},
			want: "stream_send_buffer",
		},
	}
	for _, tc := range outCases {
		t.Run("outbound/"+tc.name, func(t *testing.T) {
			_, err := tsubasa.NewOutbound(ctx, nil, logger, "out", tc.opts)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("NewOutbound() err = %v, want substring %q", err, tc.want)
			}
		})
	}

	// Positive outbound validation cases.
	okOutCases := []struct {
		name string
		opts option.TsubasaOutboundOptions
	}{
		{
			name: "quic look without look_name",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 15300},
				Password:      "secret",
				Look:          "quic",
			},
		},
		{
			name: "via.servers without top-level server and without via.look_name",
			opts: option.TsubasaOutboundOptions{
				Password: "secret",
				Via: &option.TsubasaViaOptions{
					Password: "hop-secret",
					Servers:  []string{"127.0.0.1:15301"},
					Look:     "quic",
				},
			},
		},
		{
			name: "via.servers IP skips DNS router requirement for unused top-level domain",
			opts: option.TsubasaOutboundOptions{
				ServerOptions: option.ServerOptions{Server: "unused-top-level.example.invalid", ServerPort: 15300},
				Password:      "secret",
				Via: &option.TsubasaViaOptions{
					Password: "hop-secret",
					Servers:  []string{"127.0.0.1:15301"},
				},
			},
		},
	}
	for _, tc := range okOutCases {
		t.Run("outbound_ok/"+tc.name, func(t *testing.T) {
			if _, err := tsubasa.NewOutbound(ctx, nil, logger, "out-ok", tc.opts); err != nil {
				t.Fatalf("NewOutbound() unexpected err = %v", err)
			}
		})
	}

	// Inbound validation errors
	inCases := []struct {
		name string
		opts option.TsubasaInboundOptions
		want string
	}{
		{
			name: "missing auth",
			opts: option.TsubasaInboundOptions{
				ListenOptions: option.ListenOptions{ListenPort: 15300},
			},
			want: "password or users",
		},
		{
			name: "empty user name",
			opts: option.TsubasaInboundOptions{
				ListenOptions: option.ListenOptions{ListenPort: 15300},
				Users:         []option.TsubasaUser{{Password: "pw"}},
			},
			want: "name is empty",
		},
		{
			name: "port range reversed",
			opts: option.TsubasaInboundOptions{
				ListenOptions: option.ListenOptions{ListenPort: 15310},
				ListenPortEnd: 15300,
				Password:      "secret",
			},
			want: "listen_port_end",
		},
		{
			name: "bind_interface rejected with port range",
			opts: option.TsubasaInboundOptions{
				ListenOptions: option.ListenOptions{ListenPort: 15300, BindInterface: "eth0"},
				ListenPortEnd: 15301,
				Password:      "secret",
			},
			want: "single-port udp",
		},
	}
	for _, tc := range inCases {
		t.Run("inbound/"+tc.name, func(t *testing.T) {
			_, err := tsubasa.NewInbound(ctx, &testRouter{}, logger, "in", tc.opts)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("NewInbound() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestTsubasaOutboundLifecycleLazy(t *testing.T) {
	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-test")

	// Unreachable port: Start MUST return immediately (lazy connect), Close MUST not hang.
	out, err := tsubasa.NewOutbound(ctx, nil, logger, "lazy", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 1},
		Password:      "lazy-secret",
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	lc := out.(adapter.Lifecycle)
	scope := adapter.NewScope(ctx, logger)
	startDone := make(chan error, 1)
	go func() {
		startDone <- lc.Start(adapter.StartStateStart, scope)
	}()
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start blocked on unreachable server; expected lazy handshake")
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}
	// Closing twice must be idempotent.
	if err := out.(*tsubasa.Outbound).Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestTsubasaEndToEndTCPAndUDP(t *testing.T) {
	runCase := func(t *testing.T, name string, obfs bool, look, lookName string, paths int) {
		t.Run(name, func(t *testing.T) {
			tcpEchoAddr, stopTCP := startTCPEcho(t)
			defer stopTCP()
			udpEcho1, stopUDP1 := startUDPEcho(t, "u1:")
			defer stopUDP1()
			udpEcho2, stopUDP2 := startUDPEcho(t, "u2:")
			defer stopUDP2()

			ctx := testBoxContext()
			logger := log.NewNOPFactory().NewLogger("tsubasa-e2e")
			router := &testRouter{}
			listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

			inRaw, err := tsubasa.NewInbound(ctx, router, logger, "tsubasa-in", option.TsubasaInboundOptions{
				ListenOptions: option.ListenOptions{
					Listen:     &listenIP,
					ListenPort: 0,
				},
				Users: []option.TsubasaUser{
					{Name: "alice", Password: "alice-password-12345"},
				},
				FEC: &option.TsubasaFECOptions{Enabled: boolPtr(true)},
			})
			if err != nil {
				t.Fatalf("NewInbound: %v", err)
			}
			in := inRaw.(*tsubasa.Inbound)
			inScope := adapter.NewScope(ctx, logger)
			if err := in.Start(adapter.StartStateStart, inScope); err != nil {
				t.Fatalf("inbound Start: %v", err)
			}
			defer inScope.Close()

			udpAddr := in.LocalAddr().(*net.UDPAddr)
			outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "tsubasa-out", option.TsubasaOutboundOptions{
				DialerOptions: option.DialerOptions{
					AbstractDialerOptions: option.AbstractDialerOptions{
						ConnectTimeout: badoption.Duration(10 * time.Second),
					},
				},
				ServerOptions: option.ServerOptions{
					Server:     "127.0.0.1",
					ServerPort: uint16(udpAddr.Port),
				},
				Password: "alice-password-12345",
				Obfs:     obfs,
				Look:     look,
				LookName: lookName,
				Paths:    paths,
				FEC:      &option.TsubasaFECOptions{Enabled: boolPtr(true)},
			})
			if err != nil {
				t.Fatalf("NewOutbound: %v", err)
			}
			out := outRaw.(*tsubasa.Outbound)
			outScope := adapter.NewScope(ctx, logger)
			if err := out.Start(adapter.StartStateStart, outScope); err != nil {
				t.Fatalf("outbound Start: %v", err)
			}
			defer outScope.Close()

			// 1. TCP stream echo with 128 KiB random payload.
			dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			conn, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
			if err != nil {
				t.Fatalf("DialContext TCP: %v", err)
			}
			payload := make([]byte, 128*1024)
			if _, err := rand.Read(payload); err != nil {
				t.Fatal(err)
			}
			errCh := make(chan error, 1)
			go func() {
				_, werr := conn.Write(payload)
				errCh <- werr
			}()
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, got); err != nil {
				t.Fatalf("TCP ReadFull: %v", err)
			}
			if werr := <-errCh; werr != nil {
				t.Fatalf("TCP Write: %v", werr)
			}
			if !bytes.Equal(got, payload) {
				t.Fatal("TCP echoed payload mismatch")
			}
			_ = conn.Close()

			// 2. Connected UDP via DialContext("udp").
			uconn, err := out.DialContext(dialCtx, N.NetworkUDP, udpEcho1)
			if err != nil {
				t.Fatalf("DialContext UDP: %v", err)
			}
			if _, ok := uconn.RemoteAddr().(*net.UDPAddr); !ok {
				t.Fatalf("expected *net.UDPAddr on bound UDP conn, got %T (%v)", uconn.RemoteAddr(), uconn.RemoteAddr())
			}
			msg := []byte("hello-tsubasa-udp")
			if _, err := uconn.Write(msg); err != nil {
				t.Fatalf("UDP Write: %v", err)
			}
			_ = uconn.SetReadDeadline(time.Now().Add(5 * time.Second))
			ubuf := make([]byte, 2048)
			n, err := uconn.Read(ubuf)
			if err != nil {
				t.Fatalf("UDP Read: %v", err)
			}
			if string(ubuf[:n]) != "u1:hello-tsubasa-udp" {
				t.Fatalf("UDP echo = %q, want %q", string(ubuf[:n]), "u1:hello-tsubasa-udp")
			}
			_ = uconn.Close()

			// 3. Multi-destination UDP via ListenPacket.
			pconn, err := out.ListenPacket(dialCtx, udpEcho1)
			if err != nil {
				t.Fatalf("ListenPacket: %v", err)
			}
			defer pconn.Close()
			if _, err := pconn.WriteTo([]byte("one"), udpEcho1.UDPAddr()); err != nil {
				t.Fatalf("WriteTo 1: %v", err)
			}
			if _, err := pconn.WriteTo([]byte("two"), udpEcho2.UDPAddr()); err != nil {
				t.Fatalf("WriteTo 2: %v", err)
			}
			seen := map[string]string{}
			for range 2 {
				_ = pconn.SetReadDeadline(time.Now().Add(5 * time.Second))
				n, from, err := pconn.ReadFrom(ubuf)
				if err != nil {
					t.Fatalf("ReadFrom: %v", err)
				}
				seen[from.String()] = string(ubuf[:n])
			}
			if seen[udpEcho1.String()] != "u1:one" || seen[udpEcho2.String()] != "u2:two" {
				t.Fatalf("unexpected multi-dst UDP responses: %+v", seen)
			}

			// 4. Verify inbound metadata attribution and UDP timeout propagation.
			router.mu.Lock()
			tcpUsers := append([]string(nil), router.seenTCPUsers...)
			udpUsers := append([]string(nil), router.seenUDPUsers...)
			udpTimeouts := append([]time.Duration(nil), router.seenUDPTimeouts...)
			sources := append([]M.Socksaddr(nil), router.seenSources...)
			router.mu.Unlock()
			if len(tcpUsers) == 0 || tcpUsers[0] != "alice" {
				t.Fatalf("TCP metadata.User = %v, want alice", tcpUsers)
			}
			if len(udpUsers) < 3 || udpUsers[0] != "alice" {
				t.Fatalf("UDP metadata.User = %v, want alice", udpUsers)
			}
			for _, d := range udpTimeouts {
				if d <= 0 {
					t.Fatalf("expected positive inbound metadata.UDPTimeout, got %v", d)
				}
			}
			for _, src := range sources {
				if !src.IsValid() {
					t.Fatalf("expected valid peer metadata.Source, got %v", src)
				}
			}
		})
	}

	runCase(t, "plain_obfs_multipath", true, "", "", 2)
	runCase(t, "quic_look", false, "quic", "www.example.com", 1)
}

func TestTsubasaBoxJSONIntegration(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()
	udpEchoAddr, stopUDP := startUDPEcho(t, "box:")
	defer stopUDP()

	// Pick a free UDP port for the server instance.
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	serverPort := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()

	serverJSON := `{
		"log": { "level": "error" },
		"inbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-in",
				"listen": "127.0.0.1",
				"listen_port": ` + itoa(serverPort) + `,
				"password": "box-shared-password",
				"max_rate": "100M"
			}
		],
		"outbounds": [
			{ "type": "direct", "tag": "direct" }
		],
		"route": { "final": "direct" }
	}`

	clientJSON := `{
		"log": { "level": "error" },
		"dns": {
			"servers": [
				{
					"type": "hosts",
					"tag": "hosts",
					"predefined": {
						"tsubasa-local.invalid": "127.0.0.1"
					}
				}
			],
			"final": "hosts"
		},
		"outbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-out",
				"server": "tsubasa-local.invalid",
				"server_port": ` + itoa(serverPort) + `,
				"servers": ["missing-backup.invalid:` + itoa(serverPort) + `"],
				"also": ["missing-also.invalid"],
				"password": "box-shared-password",
				"obfs": true,
				"obfs_prefix": "none",
				"fec": { "enabled": true, "harq": true },
				"domain_resolver": { "server": "hosts", "strategy": "ipv4_only" }
			}
		],
		"route": { "final": "tsubasa-out" }
	}`

	startBox := func(raw string) *box.Box {
		t.Helper()
		ctx := testBoxContext()
		var opts option.Options
		if err := json.UnmarshalContext(ctx, []byte(raw), &opts); err != nil {
			t.Fatalf("unmarshal options: %v", err)
		}
		instance, err := box.New(box.Options{Context: ctx, Options: opts})
		if err != nil {
			t.Fatalf("box.New: %v", err)
		}
		if err := instance.Start(); err != nil {
			_ = instance.Close()
			t.Fatalf("box.Start: %v", err)
		}
		return instance
	}

	srv := startBox(serverJSON)
	defer srv.Close()
	cli := startBox(clientJSON)
	defer cli.Close()

	out, loaded := cli.Outbound().Outbound("tsubasa-out")
	if !loaded {
		t.Fatal("tsubasa-out not found")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Verify TCP through full box.Box with DNSRouter resolution.
	c, err := out.DialContext(ctx, N.NetworkTCP, tcpEchoAddr)
	if err != nil {
		t.Fatalf("box DialContext TCP: %v", err)
	}
	if local := M.SocksaddrFromNet(c.LocalAddr()); !local.IsIP() {
		t.Fatalf("expected IP LocalAddr on TCP stream, got %v (%v)", c.LocalAddr(), local)
	}
	if _, err := c.Write([]byte("ping-box-tcp")); err != nil {
		t.Fatalf("TCP write: %v", err)
	}
	bufTCP := make([]byte, 12)
	if _, err := io.ReadFull(c, bufTCP); err != nil {
		t.Fatalf("TCP read: %v", err)
	}
	if string(bufTCP) != "ping-box-tcp" {
		t.Fatalf("TCP echo = %q", string(bufTCP))
	}
	_ = c.Close()

	// Verify UDP through full box.Box.
	pc, err := out.ListenPacket(ctx, udpEchoAddr)
	if err != nil {
		t.Fatalf("box ListenPacket: %v", err)
	}
	if _, err := pc.WriteTo([]byte("ping-box-udp"), udpEchoAddr.UDPAddr()); err != nil {
		t.Fatalf("UDP write: %v", err)
	}
	_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	bufUDP := make([]byte, 2048)
	n, _, err := pc.ReadFrom(bufUDP)
	if err != nil {
		t.Fatalf("UDP read: %v", err)
	}
	if string(bufUDP[:n]) != "box:ping-box-udp" {
		t.Fatalf("UDP echo = %q", string(bufUDP[:n]))
	}
	_ = pc.Close()
}

func TestTsubasaPortRangeInbound(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()

	// Find two contiguous free UDP ports on loopback.
	var basePort int
	for range 32 {
		c1, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		p := c1.LocalAddr().(*net.UDPAddr).Port
		c2, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p + 1})
		_ = c1.Close()
		if err == nil {
			_ = c2.Close()
			basePort = p
			break
		}
	}
	if basePort == 0 {
		t.Skip("could not allocate two contiguous UDP ports")
	}

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-range")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "range-in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{
			Listen:     &listenIP,
			ListenPort: uint16(basePort),
		},
		ListenPortEnd: uint16(basePort + 1),
		Password:      "port-range-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	inScope := adapter.NewScope(ctx, logger)
	if err := inRaw.(*tsubasa.Inbound).Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()

	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "range-out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{
			Server:     "127.0.0.1",
			ServerPort: uint16(basePort + 1), // Connect to second port in range
		},
		Password: "port-range-secret",
		Paths:    2,
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	outScope := adapter.NewScope(ctx, logger)
	if err := outRaw.(*tsubasa.Outbound).Start(adapter.StartStateStart, outScope); err != nil {
		t.Fatalf("outbound Start: %v", err)
	}
	defer outScope.Close()

	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := outRaw.(*tsubasa.Outbound).DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
	if err != nil {
		t.Fatalf("DialContext TCP over port range: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("port-range-ok")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len("port-range-ok"))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(got) != "port-range-ok" {
		t.Fatalf("echo = %q, want port-range-ok", string(got))
	}
}

func TestTsubasaOutboundDetourSOCKS(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()
	udpEchoAddr, stopUDP := startUDPEcho(t, "detour:")
	defer stopUDP()

	probeUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	serverPort := probeUDP.LocalAddr().(*net.UDPAddr).Port
	_ = probeUDP.Close()

	probeTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relayPort := probeTCP.Addr().(*net.TCPAddr).Port
	_ = probeTCP.Close()

	// Verify detour + faketcp is rejected by box.New.
	faketcpJSON := `{
		"log": { "level": "error" },
		"outbounds": [
			{ "type": "socks", "tag": "relay", "server": "127.0.0.1", "server_port": ` + itoa(relayPort) + ` },
			{
				"type": "tsubasa",
				"tag": "bad-detour",
				"server": "127.0.0.1",
				"server_port": ` + itoa(serverPort) + `,
				"password": "secret",
				"transport": "faketcp",
				"detour": "relay"
			}
		]
	}`
	{
		ctx := testBoxContext()
		var opts option.Options
		if err := json.UnmarshalContext(ctx, []byte(faketcpJSON), &opts); err != nil {
			t.Fatalf("unmarshal faketcpJSON: %v", err)
		}
		if _, err := box.New(box.Options{Context: ctx, Options: opts}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "detour") {
			t.Fatalf("expected detour+faketcp error, got %v", err)
		}
	}

	// Verify full SOCKS5 UDP detour chain inside a single box.Box.
	boxJSON := `{
		"log": { "level": "error" },
		"inbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-in",
				"listen": "127.0.0.1",
				"listen_port": ` + itoa(serverPort) + `,
				"password": "detour-shared-password"
			},
			{
				"type": "socks",
				"tag": "relay-in",
				"listen": "127.0.0.1",
				"listen_port": ` + itoa(relayPort) + `
			}
		],
		"outbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-out",
				"server": "127.0.0.1",
				"server_port": ` + itoa(serverPort) + `,
				"password": "detour-shared-password",
				"obfs": true,
				"detour": "relay"
			},
			{
				"type": "socks",
				"tag": "relay",
				"server": "127.0.0.1",
				"server_port": ` + itoa(relayPort) + `
			},
			{ "type": "direct", "tag": "direct" }
		],
		"route": {
			"rules": [
				{ "inbound": ["tsubasa-in", "relay-in"], "outbound": "direct" }
			],
			"final": "tsubasa-out"
		}
	}`

	ctx := testBoxContext()
	var opts option.Options
	if err := json.UnmarshalContext(ctx, []byte(boxJSON), &opts); err != nil {
		t.Fatalf("unmarshal boxJSON: %v", err)
	}
	instance, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		t.Fatalf("box.New: %v", err)
	}
	if err := instance.Start(); err != nil {
		_ = instance.Close()
		t.Fatalf("box.Start: %v", err)
	}
	defer instance.Close()

	out, loaded := instance.Outbound().Outbound("tsubasa-out")
	if !loaded {
		t.Fatal("tsubasa-out not found")
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// TCP 64 KiB echo over SOCKS5 detour -> tsubasa.
	c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
	if err != nil {
		t.Fatalf("detour DialContext TCP: %v", err)
	}
	payload := make([]byte, 64*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	wErrCh := make(chan error, 1)
	go func() {
		_, werr := c.Write(payload)
		wErrCh <- werr
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("detour TCP ReadFull: %v", err)
	}
	if werr := <-wErrCh; werr != nil {
		t.Fatalf("detour TCP Write: %v", werr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("detour TCP payload mismatch")
	}
	_ = c.Close()

	// UDP echo over SOCKS5 detour -> tsubasa.
	pc, err := out.ListenPacket(dialCtx, udpEchoAddr)
	if err != nil {
		t.Fatalf("detour ListenPacket: %v", err)
	}
	defer pc.Close()
	if _, err := pc.WriteTo([]byte("hello-detour"), udpEchoAddr.UDPAddr()); err != nil {
		t.Fatalf("detour UDP WriteTo: %v", err)
	}
	_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	ubuf := make([]byte, 2048)
	n, _, err := pc.ReadFrom(ubuf)
	if err != nil {
		t.Fatalf("detour UDP ReadFrom: %v", err)
	}
	if string(ubuf[:n]) != "detour:hello-detour" {
		t.Fatalf("detour UDP echo = %q, want %q", string(ubuf[:n]), "detour:hello-detour")
	}
}

func TestTsubasaInterfaceUpdateAndIdleClose(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-native")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "native-iface-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()

	udpAddr := in.LocalAddr().(*net.UDPAddr)
	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
		Password:      "native-iface-secret",
		Obfs:          true,
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		t.Fatalf("outbound Start: %v", err)
	}
	defer outScope.Close()

	if !out.MultiplexEnabled() {
		t.Fatal("expected MultiplexEnabled() == true")
	}

	echo := func(msg string) {
		t.Helper()
		dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
		if err != nil {
			t.Fatalf("DialContext(%q): %v", msg, err)
		}
		defer c.Close()
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatalf("Write(%q): %v", msg, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("ReadFull(%q): %v", msg, err)
		}
		if string(got) != msg {
			t.Fatalf("echo = %q, want %q", string(got), msg)
		}
	}

	// 1. Initial connection establishes session.
	echo("before-update")

	// 2. Coalesced interface update notifications must keep the session usable.
	out.InterfaceUpdated(context.Background())
	out.InterfaceUpdated(context.Background())
	echo("after-update")

	// 3. Explicit CloseIdleConnections() tears down an idle session even with keepIdle=true, and next dial lazily reconnects.
	out.SetKeepIdleConnections(true)
	out.CloseIdleConnections()
	echo("after-explicit-close-idle")

	// 4. SetKeepIdleConnections(false) racing with InterfaceUpdated() and CloseIdleConnections() tears down cleanly, and next dial lazily reconnects.
	out.SetKeepIdleConnections(false)
	out.InterfaceUpdated(context.Background())
	out.CloseIdleConnections()
	echo("after-close-idle-reconnect")
}

func TestTsubasaVLESSWebSocketDetourAndHop(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()
	udpEchoAddr, stopUDP := startUDPEcho(t, "vws:")
	defer stopUDP()

	udpProbe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	serverPort := udpProbe.LocalAddr().(*net.UDPAddr).Port
	_ = udpProbe.Close()

	tcpProbe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	vlessPort := tcpProbe.Addr().(*net.TCPAddr).Port
	_ = tcpProbe.Close()

	const testUUID = "7de1f314-26d4-4c58-902a-2199ea807170"
	boxJSON := `{
		"log": { "level": "error" },
		"inbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-in",
				"listen": "127.0.0.1",
				"listen_port": ` + itoa(serverPort) + `,
				"password": "vless-ws-detour-password"
			},
			{
				"type": "vless",
				"tag": "vless-in",
				"listen": "127.0.0.1",
				"listen_port": ` + itoa(vlessPort) + `,
				"users": [{ "uuid": "` + testUUID + `" }],
				"transport": { "type": "ws", "path": "/tsubasa-ws" }
			}
		],
		"outbounds": [
			{
				"type": "tsubasa",
				"tag": "tsubasa-out",
				"server": "127.0.0.1",
				"server_port": ` + itoa(serverPort) + `,
				"password": "vless-ws-detour-password",
				"obfs": true,
				"hop": "800ms",
				"detour": "vless-ws"
			},
			{
				"type": "vless",
				"tag": "vless-ws",
				"server": "127.0.0.1",
				"server_port": ` + itoa(vlessPort) + `,
				"uuid": "` + testUUID + `",
				"transport": { "type": "ws", "path": "/tsubasa-ws" }
			},
			{ "type": "direct", "tag": "direct" }
		],
		"route": {
			"rules": [
				{ "inbound": ["tsubasa-in", "vless-in"], "outbound": "direct" }
			],
			"final": "tsubasa-out"
		}
	}`

	ctx := testBoxContext()
	var opts option.Options
	if err := json.UnmarshalContext(ctx, []byte(boxJSON), &opts); err != nil {
		t.Fatalf("unmarshal boxJSON: %v", err)
	}
	instance, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		t.Fatalf("box.New: %v", err)
	}
	if err := instance.Start(); err != nil {
		_ = instance.Close()
		t.Fatalf("box.Start: %v", err)
	}
	defer instance.Close()

	out, loaded := instance.Outbound().Outbound("tsubasa-out")
	if !loaded {
		t.Fatal("tsubasa-out not found")
	}

	echoTCP := func(msg string) {
		t.Helper()
		dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
		if err != nil {
			t.Fatalf("DialContext TCP(%q): %v", msg, err)
		}
		defer c.Close()
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatalf("Write(%q): %v", msg, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("ReadFull(%q): %v", msg, err)
		}
		if string(got) != msg {
			t.Fatalf("TCP echo = %q, want %q", string(got), msg)
		}
	}

	echoTCP("before-hop-over-vless-ws")
	// Wait past hop interval so hopLoop re-handshakes and runs drainOld over VLESS+WS.
	time.Sleep(1200 * time.Millisecond)
	echoTCP("after-hop-over-vless-ws")

	// Also verify UDP echo over tsubasa -> vless+ws.
	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pc, err := out.ListenPacket(dialCtx, udpEchoAddr)
	if err != nil {
		t.Fatalf("ListenPacket over vless+ws: %v", err)
	}
	defer pc.Close()
	if _, err := pc.WriteTo([]byte("hello-vws"), udpEchoAddr.UDPAddr()); err != nil {
		t.Fatalf("WriteTo over vless+ws: %v", err)
	}
	_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	ubuf := make([]byte, 2048)
	n, _, err := pc.ReadFrom(ubuf)
	if err != nil {
		t.Fatalf("ReadFrom over vless+ws: %v", err)
	}
	if string(ubuf[:n]) != "vws:hello-vws" {
		t.Fatalf("UDP echo = %q, want %q", string(ubuf[:n]), "vws:hello-vws")
	}
}

func TestTsubasaInboundMultiUserParallel(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-multiuser")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	users := []option.TsubasaUser{
		{Name: "u0", Password: "pw-user-0"},
		{Name: "u1", Password: "pw-user-1"},
		{Name: "u2", Password: "pw-user-2"},
		{Name: "u3", Password: "pw-user-3"},
	}
	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "shared-fallback-pw",
		Users:         users,
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()
	udpAddr := in.LocalAddr().(*net.UDPAddr)

	for _, u := range []option.TsubasaUser{users[0], users[3]} {
		outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out-"+u.Name, option.TsubasaOutboundOptions{
			ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
			Password:      u.Password,
		})
		if err != nil {
			t.Fatalf("NewOutbound(%s): %v", u.Name, err)
		}
		out := outRaw.(*tsubasa.Outbound)
		outScope := adapter.NewScope(ctx, logger)
		if err := out.Start(adapter.StartStateStart, outScope); err != nil {
			t.Fatalf("outbound Start(%s): %v", u.Name, err)
		}
		dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
		cancel()
		if err != nil {
			_ = outScope.Close()
			t.Fatalf("DialContext(%s): %v", u.Name, err)
		}
		if _, err := c.Write([]byte(u.Name)); err != nil {
			_ = c.Close()
			_ = outScope.Close()
			t.Fatalf("Write(%s): %v", u.Name, err)
		}
		got := make([]byte, len(u.Name))
		if _, err := io.ReadFull(c, got); err != nil {
			_ = c.Close()
			_ = outScope.Close()
			t.Fatalf("ReadFull(%s): %v", u.Name, err)
		}
		_ = c.Close()
		_ = outScope.Close()
		if string(got) != u.Name {
			t.Fatalf("echo(%s) = %q", u.Name, string(got))
		}
	}

	router.mu.Lock()
	seen := append([]string(nil), router.seenTCPUsers...)
	router.mu.Unlock()
	if len(seen) < 2 || seen[0] != "u0" || seen[1] != "u3" {
		t.Fatalf("seenTCPUsers = %v, want [u0 u3]", seen)
	}
}

func TestTsubasaIPv6AndMultiWorker(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()
	udpEchoAddr, stopUDP := startUDPEcho(t, "v6w:")
	defer stopUDP()

	t.Run("ipv6_loopback", func(t *testing.T) {
		probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: 0})
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		_ = probe.Close()

		ctx := testBoxContext()
		logger := log.NewNOPFactory().NewLogger("tsubasa-v6")
		router := &testRouter{}
		listenIP := badoption.Addr(netip.MustParseAddr("::1"))

		inRaw, err := tsubasa.NewInbound(ctx, router, logger, "v6-in", option.TsubasaInboundOptions{
			ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
			Password:      "ipv6-secret-key",
		})
		if err != nil {
			t.Fatalf("NewInbound: %v", err)
		}
		in := inRaw.(*tsubasa.Inbound)
		inScope := adapter.NewScope(ctx, logger)
		if err := in.Start(adapter.StartStateStart, inScope); err != nil {
			t.Fatalf("inbound Start: %v", err)
		}
		defer inScope.Close()

		udpAddr := in.LocalAddr().(*net.UDPAddr)
		outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "v6-out", option.TsubasaOutboundOptions{
			ServerOptions: option.ServerOptions{Server: "::1", ServerPort: uint16(udpAddr.Port)},
			Password:      "ipv6-secret-key",
			Obfs:          true,
		})
		if err != nil {
			t.Fatalf("NewOutbound: %v", err)
		}
		out := outRaw.(*tsubasa.Outbound)
		outScope := adapter.NewScope(ctx, logger)
		if err := out.Start(adapter.StartStateStart, outScope); err != nil {
			t.Fatalf("outbound Start: %v", err)
		}
		defer outScope.Close()

		dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// 256 KiB TCP echo exercises IPv6 client SendBatch/GSO and server/client UDP_GRO.
		c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
		if err != nil {
			t.Fatalf("IPv6 DialContext TCP: %v", err)
		}
		payload := make([]byte, 256*1024)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		wErrCh := make(chan error, 1)
		go func() {
			_, werr := c.Write(payload)
			wErrCh <- werr
		}()
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("IPv6 TCP ReadFull: %v", err)
		}
		if werr := <-wErrCh; werr != nil {
			t.Fatalf("IPv6 TCP Write: %v", werr)
		}
		if !bytes.Equal(got, payload) {
			t.Fatal("IPv6 TCP payload mismatch")
		}
		_ = c.Close()

		// UDP echo over IPv6 transport.
		pc, err := out.ListenPacket(dialCtx, udpEchoAddr)
		if err != nil {
			t.Fatalf("IPv6 ListenPacket: %v", err)
		}
		defer pc.Close()
		if _, err := pc.WriteTo([]byte("hello-v6"), udpEchoAddr.UDPAddr()); err != nil {
			t.Fatalf("IPv6 UDP WriteTo: %v", err)
		}
		_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
		ubuf := make([]byte, 2048)
		n, _, err := pc.ReadFrom(ubuf)
		if err != nil {
			t.Fatalf("IPv6 UDP ReadFrom: %v", err)
		}
		if string(ubuf[:n]) != "v6w:hello-v6" {
			t.Fatalf("IPv6 UDP echo = %q", string(ubuf[:n]))
		}
	})

	t.Run("multi_worker_reuseport", func(t *testing.T) {
		probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		port := probe.LocalAddr().(*net.UDPAddr).Port
		_ = probe.Close()

		ctx := testBoxContext()
		logger := log.NewNOPFactory().NewLogger("tsubasa-workers")
		router := &testRouter{}
		listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

		inRaw, err := tsubasa.NewInbound(ctx, router, logger, "workers-in", option.TsubasaInboundOptions{
			ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: uint16(port)},
			Password:      "workers-secret-key",
			Workers:       2,
		})
		if err != nil {
			t.Fatalf("NewInbound: %v", err)
		}
		in := inRaw.(*tsubasa.Inbound)
		inScope := adapter.NewScope(ctx, logger)
		if err := in.Start(adapter.StartStateStart, inScope); err != nil {
			t.Fatalf("inbound Start: %v", err)
		}
		defer inScope.Close()

		outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "workers-out", option.TsubasaOutboundOptions{
			ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(port)},
			Password:      "workers-secret-key",
			Obfs:          true,
			Paths:         2,
		})
		if err != nil {
			t.Fatalf("NewOutbound: %v", err)
		}
		out := outRaw.(*tsubasa.Outbound)
		outScope := adapter.NewScope(ctx, logger)
		if err := out.Start(adapter.StartStateStart, outScope); err != nil {
			t.Fatalf("outbound Start: %v", err)
		}
		defer outScope.Close()

		dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
		if err != nil {
			t.Fatalf("workers DialContext TCP: %v", err)
		}
		payload := make([]byte, 128*1024)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		wErrCh := make(chan error, 1)
		go func() {
			_, werr := c.Write(payload)
			wErrCh <- werr
		}()
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("workers TCP ReadFull: %v", err)
		}
		if werr := <-wErrCh; werr != nil {
			t.Fatalf("workers TCP Write: %v", werr)
		}
		if !bytes.Equal(got, payload) {
			t.Fatal("workers TCP payload mismatch")
		}
		_ = c.Close()
	})
}

func TestTsubasaOfflineInterfaceUpdateCloseDoesNotStall(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-offline-close")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "offline-iface-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	udpAddr := in.LocalAddr().(*net.UDPAddr)

	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
		Password:      "offline-iface-secret",
		Obfs:          true,
	})
	if err != nil {
		_ = inScope.Close()
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		_ = inScope.Close()
		t.Fatalf("outbound Start: %v", err)
	}

	// Establish active session first.
	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
	cancel()
	if err != nil {
		_ = outScope.Close()
		_ = inScope.Close()
		t.Fatalf("initial DialContext: %v", err)
	}
	_ = c.Close()

	// Shut down server so InterfaceUpdated enters an unanswerable handshake.
	_ = inScope.Close()
	// Hold the port silently without replying so UDP packets are dropped instead of ICMP unreachable.
	sink, err := net.ListenUDP("udp4", udpAddr)
	if err == nil {
		defer sink.Close()
	}

	out.InterfaceUpdated(context.Background())
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	_ = outScope.Close()
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Outbound.Close() stalled for %v during offline InterfaceUpdated (expected <1.5s)", elapsed)
	}
}

func TestTsubasaHopLoopOfflineCloseDoesNotStall(t *testing.T) {
	tcpEchoAddr, stopTCP := startTCPEcho(t)
	defer stopTCP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-hoploop-close")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "hoploop-offline-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	udpAddr := in.LocalAddr().(*net.UDPAddr)

	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
		Password:      "hoploop-offline-secret",
		Obfs:          true,
		Hop:           badoption.Duration(250 * time.Millisecond),
	})
	if err != nil {
		_ = inScope.Close()
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		_ = inScope.Close()
		t.Fatalf("outbound Start: %v", err)
	}

	// Establish active session and carry traffic so hopLoop considers it used.
	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c, err := out.DialContext(dialCtx, N.NetworkTCP, tcpEchoAddr)
	cancel()
	if err != nil {
		_ = outScope.Close()
		_ = inScope.Close()
		t.Fatalf("initial DialContext: %v", err)
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		_ = c.Close()
		_ = outScope.Close()
		_ = inScope.Close()
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil {
		_ = c.Close()
		_ = outScope.Close()
		_ = inScope.Close()
		t.Fatalf("ReadFull: %v", err)
	}
	_ = c.Close()

	// Replace inbound with a silent UDP blackhole and wait past hop + fresh guard (>1.6s)
	// so hopLoop enters reconnect() against the unreachable peer.
	_ = inScope.Close()
	sink, err := net.ListenUDP("udp4", udpAddr)
	if err == nil {
		defer sink.Close()
	}
	time.Sleep(1800 * time.Millisecond)

	start := time.Now()
	_ = outScope.Close()
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Outbound.Close() stalled for %v during offline hopLoop reconnect (expected <1.5s)", elapsed)
	}
}

func TestTsubasaConcurrentFragmentedUDPWritesRace(t *testing.T) {
	udpEchoAddr, stopUDP := startUDPEcho(t, "")
	defer stopUDP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-frag-udp")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "frag-udp-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()

	udpAddr := in.LocalAddr().(*net.UDPAddr)
	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
		Password:      "frag-udp-secret",
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		t.Fatalf("outbound Start: %v", err)
	}
	defer outScope.Close()

	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pc, err := out.ListenPacket(dialCtx, udpEchoAddr)
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	// Send >MTU (3000-byte) fragmented datagrams concurrently to the same target.
	payload := bytes.Repeat([]byte("A"), 3000)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				_, _ = pc.WriteTo(payload, udpEchoAddr.UDPAddr())
			}
		}()
	}
	wg.Wait()
}

type countingDNSRouter struct {
	adapter.DNSRouter
	mu      sync.Mutex
	queries []string
}

func (r *countingDNSRouter) Lookup(_ context.Context, domain string, _ adapter.DNSQueryOptions) ([]netip.Addr, error) {
	r.mu.Lock()
	r.queries = append(r.queries, domain)
	r.mu.Unlock()
	if domain == "via.example.test" {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return nil, context.DeadlineExceeded
}

type stubDNSTransportManager struct {
	adapter.DNSTransportManager
}

func (stubDNSTransportManager) Transport(tag string) (adapter.DNSTransport, bool) {
	return nil, tag == "stub"
}

func TestTsubasaViaServersSkipsTopLevelDNS(t *testing.T) {
	dnsStub := &countingDNSRouter{}
	ctx := singService.ContextWith[adapter.DNSRouter](testBoxContext(), dnsStub)
	ctx = singService.ContextWith[adapter.DNSTransportManager](ctx, stubDNSTransportManager{})
	logger := log.NewNOPFactory().NewLogger("tsubasa-via-dns")

	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "via-dns", option.TsubasaOutboundOptions{
		DialerOptions: option.DialerOptions{
			AbstractDialerOptions: option.AbstractDialerOptions{
				DomainResolver: &option.DomainResolveOptions{Server: "stub"},
				ConnectTimeout: badoption.Duration(200 * time.Millisecond),
			},
		},
		ServerOptions: option.ServerOptions{
			Server:     "unused-top.example.test",
			ServerPort: 15300,
		},
		Password: "secret",
		Via: &option.TsubasaViaOptions{
			Password: "hop-secret",
			Servers:  []string{"via.example.test:1"},
		},
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	scope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer scope.Close()

	dialCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _ = out.DialContext(dialCtx, N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))

	// Wait for runStart to complete cancellation cleanly.
	_ = scope.Close()

	dnsStub.mu.Lock()
	queries := append([]string(nil), dnsStub.queries...)
	dnsStub.mu.Unlock()

	if len(queries) != 1 || queries[0] != "via.example.test" {
		t.Fatalf("DNS queries = %v, want [via.example.test]", queries)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func TestTsubasaUDPSendDatagramsBurst(t *testing.T) {
	udpEchoAddr, stopUDP := startUDPEcho(t, "")
	defer stopUDP()

	ctx := testBoxContext()
	logger := log.NewNOPFactory().NewLogger("tsubasa-udp-burst")
	router := &testRouter{}
	listenIP := badoption.Addr(netip.MustParseAddr("127.0.0.1"))

	inRaw, err := tsubasa.NewInbound(ctx, router, logger, "in", option.TsubasaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &listenIP, ListenPort: 0},
		Password:      "udp-burst-secret",
	})
	if err != nil {
		t.Fatalf("NewInbound: %v", err)
	}
	in := inRaw.(*tsubasa.Inbound)
	inScope := adapter.NewScope(ctx, logger)
	if err := in.Start(adapter.StartStateStart, inScope); err != nil {
		t.Fatalf("inbound Start: %v", err)
	}
	defer inScope.Close()
	udpAddr := in.LocalAddr().(*net.UDPAddr)

	outRaw, err := tsubasa.NewOutbound(ctx, nil, logger, "out", option.TsubasaOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(udpAddr.Port)},
		Password:      "udp-burst-secret",
		Obfs:          true,
		Paths:         2,
	})
	if err != nil {
		t.Fatalf("NewOutbound: %v", err)
	}
	out := outRaw.(*tsubasa.Outbound)
	outScope := adapter.NewScope(ctx, logger)
	if err := out.Start(adapter.StartStateStart, outScope); err != nil {
		t.Fatalf("outbound Start: %v", err)
	}
	defer outScope.Close()

	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := out.DialContext(dialCtx, N.NetworkUDP, udpEchoAddr)
	if err != nil {
		t.Fatalf("DialContext UDP: %v", err)
	}
	defer conn.Close()

	const total = 80
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i := range total {
		msg := []byte("pkt-" + itoa(i))
		if _, err := conn.Write(msg); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	seen := 0
	var rbuf [128]byte
	for seen < total {
		n, err := conn.Read(rbuf[:])
		if err != nil {
			t.Fatalf("Read after %d/%d packets: %v", seen, total, err)
		}
		if !bytes.HasPrefix(rbuf[:n], []byte("pkt-")) {
			t.Fatalf("unexpected echo payload: %q", rbuf[:n])
		}
		seen++
	}
}

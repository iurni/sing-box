package mieru

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/uot"
	"github.com/sagernet/sing-box/common/winsock"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlcommon"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	mierupkgcommon "github.com/enfein/mieru/v3/pkg/common"
	mieruprotocol "github.com/enfein/mieru/v3/pkg/protocol"
	"google.golang.org/protobuf/proto"
)

var _ adapter.Lifecycle = (*Inbound)(nil)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.MieruInboundOptions](registry, C.TypeMieru, NewInbound)
}

type Inbound struct {
	inbound.Adapter
	ctx            context.Context
	router         adapter.ConnectionRouterEx
	logger         log.ContextLogger
	listenOptions  option.ListenOptions
	udpTimeout     time.Duration
	tcpIdleTimeout time.Duration
	serverConfig   *mierupb.ServerConfig
	trafficPattern *mierutp.Config
	endpoints      []mieruprotocol.UnderlayProperties

	running atomic.Bool

	mu         sync.Mutex
	mux        *mieruprotocol.Mux
	acceptDone chan struct{}
	closers    []io.Closer
	boundAddrs []net.Addr
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.MieruInboundOptions) (adapter.Inbound, error) {
	disableMieruLogging()

	serverConfig, endpoints, trafficPattern, tcpIdleTimeout, udpTimeout, err := buildMieruServerConfig(options)
	if err != nil {
		return nil, fmt.Errorf("failed to build mieru server config: %w", err)
	}

	return &Inbound{
		Adapter:        inbound.NewAdapter(C.TypeMieru, tag),
		ctx:            ctx,
		router:         uot.NewRouter(router, logger),
		logger:         logger,
		listenOptions:  options.ListenOptions,
		udpTimeout:     udpTimeout,
		tcpIdleTimeout: tcpIdleTimeout,
		serverConfig:   serverConfig,
		trafficPattern: trafficPattern,
		endpoints:      endpoints,
	}, nil
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mux != nil {
		return E.New("mieru server is already started")
	}

	factory := &mieruListenerFactory{inbound: h}
	mux := mieruprotocol.NewMux(false)
	mux.SetStreamListenerFactory(factory).
		SetPacketListenerFactory(factory).
		SetTrafficPattern(h.trafficPattern).
		SetServerUsers(appctlcommon.UserListToMap(h.serverConfig.GetUsers())).
		SetServerTCPIdleTimeout(h.tcpIdleTimeout).
		SetEndpoints(h.endpoints)

	if err := mux.Start(); err != nil {
		_ = mux.Close()
		factory.closeAll()
		return fmt.Errorf("failed to start mieru server: %w", err)
	}

	acceptDone := make(chan struct{})
	h.mux = mux
	h.acceptDone = acceptDone
	h.closers, h.boundAddrs = factory.take()
	h.running.Store(true)
	scope.Add(h.Close)

	if addr := h.localAddrLocked(); addr != nil {
		h.logger.Info("mieru server started at ", addr)
	} else {
		h.logger.Info("mieru server is started")
	}
	go h.acceptLoop(mux, acceptDone)
	return nil
}

func (h *Inbound) Close() error {
	h.running.Store(false)

	h.mu.Lock()
	mux := h.mux
	acceptDone := h.acceptDone
	closers := h.closers
	h.mux = nil
	h.acceptDone = nil
	h.closers = nil
	h.boundAddrs = nil
	h.mu.Unlock()

	var errs []error
	if mux != nil {
		if err := mux.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, closer := range closers {
		if err := closer.Close(); err != nil && !E.IsClosed(err) {
			errs = append(errs, err)
		}
	}
	if acceptDone != nil {
		<-acceptDone
	}
	return E.Errors(errs...)
}

// LocalAddr returns the first active listening address once started, or nil if stopped.
func (h *Inbound) LocalAddr() net.Addr {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.localAddrLocked()
}

func (h *Inbound) localAddrLocked() net.Addr {
	if len(h.boundAddrs) == 0 {
		return nil
	}
	return h.boundAddrs[0]
}

func (h *Inbound) acceptLoop(mux *mieruprotocol.Mux, done chan struct{}) {
	defer close(done)
	for {
		rawConn, err := mux.Accept()
		if err != nil {
			if !h.running.Load() || E.IsClosed(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
				return
			}
			h.logger.Debug("failed to accept mieru connection: ", err)
			continue
		}
		go h.handleConnection(rawConn)
	}
}

func (h *Inbound) handleConnection(rawConn net.Conn) {
	ctx := log.ContextWithNewID(h.ctx)
	conn := newMieruSessionConn(rawConn, nil)

	handshakeTimer := time.AfterFunc(defaultHandshakeTimeout, func() {
		_ = conn.Close()
	})
	command, destination, err := readSocks5Request(conn)
	if err != nil {
		handshakeTimer.Stop()
		_ = conn.Close()
		h.logger.DebugContext(ctx, "failed to read mieru request: ", err)
		return
	}

	switch command {
	case mieruconstant.Socks5ConnectCmd:
		if !destination.IsValid() {
			handshakeTimer.Stop()
			_ = conn.Close()
			h.logger.DebugContext(ctx, "invalid mieru TCP destination")
			return
		}
	case mieruconstant.Socks5UDPAssociateCmd:
	default:
		handshakeTimer.Stop()
		_ = conn.Close()
		h.logger.WarnContext(ctx, "unsupported mieru command: ", command)
		return
	}

	// Yield once so the newly spawned Session.runOutputLoop goroutine can drain
	// openSessionResponse (seq=0) from sendQueue before writeSocks5SuccessResponse
	// enters upstream mieru's Session.writeChunk; otherwise seqAfterWrite==seqBeforeWrite==0
	// triggers a 100us time.Sleep(backPressureDelay) stall on new 0-RTT sessions.
	runtime.Gosched()
	err = writeSocks5SuccessResponse(conn)
	if !handshakeTimer.Stop() {
		_ = conn.Close()
		h.logger.DebugContext(ctx, "mieru handshake timed out")
		return
	}
	if err != nil {
		_ = conn.Close()
		h.logger.DebugContext(ctx, "failed to write mieru response: ", err)
		return
	}

	var metadata adapter.InboundContext
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listenOptions.Detour
	if localAddr := conn.LocalAddr(); localAddr != nil {
		origin := M.SocksaddrFromNet(localAddr).Unwrap()
		if origin.IsValid() {
			//nolint:staticcheck
			metadata.OriginDestination = origin
		}
	}
	if !metadata.OriginDestination.IsValid() {
		if addr := h.LocalAddr(); addr != nil {
			//nolint:staticcheck
			metadata.OriginDestination = M.SocksaddrFromNet(addr).Unwrap()
		}
	}
	if remoteAddr := conn.RemoteAddr(); remoteAddr != nil {
		metadata.Source = M.SocksaddrFromNet(remoteAddr).Unwrap()
	}
	metadata.Destination = destination
	metadata.User = conn.UserName()

	switch command {
	case mieruconstant.Socks5ConnectCmd:
		if metadata.User != "" {
			h.logger.InfoContext(ctx, "[", metadata.User, "] inbound connection from ", metadata.Source, " to ", metadata.Destination)
		} else {
			h.logger.InfoContext(ctx, "inbound connection from ", metadata.Source, " to ", metadata.Destination)
		}
		h.router.RouteConnectionEx(ctx, conn, metadata, nil)
	case mieruconstant.Socks5UDPAssociateCmd:
		metadata.UDPTimeout = h.udpTimeout
		pc := newMieruPacketConn(conn)
		var packetConn N.PacketConn = pc
		if needsFirstPacketDest(destination) {
			var firstPacketTimer *time.Timer
			if h.udpTimeout > 0 {
				firstPacketTimer = time.AfterFunc(h.udpTimeout, func() {
					_ = pc.Close()
				})
			}
			firstPacket := buf.NewPacket()
			firstDest, readErr := pc.ReadPacket(firstPacket)
			if firstPacketTimer != nil && !firstPacketTimer.Stop() {
				firstPacket.Release()
				_ = pc.Close()
				h.logger.DebugContext(ctx, "timed out reading first mieru UDP packet")
				return
			}
			if readErr != nil {
				firstPacket.Release()
				_ = pc.Close()
				h.logger.DebugContext(ctx, "failed to read first mieru UDP packet: ", readErr)
				return
			}
			if !firstDest.IsValid() {
				firstPacket.Release()
				_ = pc.Close()
				h.logger.DebugContext(ctx, "invalid mieru UDP destination")
				return
			}
			metadata.Destination = firstDest
			packetConn = bufio.NewCachedPacketConn(pc, firstPacket, firstDest)
		}
		if metadata.User != "" {
			if metadata.Destination.IsValid() {
				h.logger.InfoContext(ctx, "[", metadata.User, "] inbound packet connection from ", metadata.Source, " to ", metadata.Destination)
			} else {
				h.logger.InfoContext(ctx, "[", metadata.User, "] inbound packet connection from ", metadata.Source)
			}
		} else if metadata.Destination.IsValid() {
			h.logger.InfoContext(ctx, "inbound packet connection from ", metadata.Source, " to ", metadata.Destination)
		} else {
			h.logger.InfoContext(ctx, "inbound packet connection from ", metadata.Source)
		}
		h.router.RoutePacketConnectionEx(ctx, packetConn, metadata, nil)
	}
}

func needsFirstPacketDest(destination M.Socksaddr) bool {
	if !destination.IsValid() || destination.Port == 0 {
		return true
	}
	return destination.IsIP() && destination.Addr.IsUnspecified()
}

type mieruListenerFactory struct {
	inbound    *Inbound
	mu         sync.Mutex
	closers    []io.Closer
	boundAddrs []net.Addr
}

var (
	_ mierucommon.StreamListenerFactory = (*mieruListenerFactory)(nil)
	_ mierucommon.PacketListenerFactory = (*mieruListenerFactory)(nil)
)

func (f *mieruListenerFactory) record(closer io.Closer, addr net.Addr) {
	f.mu.Lock()
	f.closers = append(f.closers, closer)
	if addr != nil {
		f.boundAddrs = append(f.boundAddrs, addr)
	}
	f.mu.Unlock()
}

func (f *mieruListenerFactory) take() ([]io.Closer, []net.Addr) {
	f.mu.Lock()
	closers := f.closers
	addrs := f.boundAddrs
	f.closers = nil
	f.boundAddrs = nil
	f.mu.Unlock()
	return closers, addrs
}

func (f *mieruListenerFactory) closeAll() {
	closers, _ := f.take()
	for _, closer := range closers {
		_ = closer.Close()
	}
}

func (f *mieruListenerFactory) endpointListenOptions(address string) option.ListenOptions {
	epOpts := f.inbound.listenOptions
	bindAddr := M.ParseSocksaddr(address).Unwrap()
	if bindAddr.IsIP() {
		addr := badoption.Addr(bindAddr.Addr)
		epOpts.Listen = &addr
	}
	if bindAddr.Port != 0 {
		epOpts.ListenPort = bindAddr.Port
	}
	return epOpts
}

func (f *mieruListenerFactory) Listen(_ context.Context, _, address string) (net.Listener, error) {
	l := listener.New(listener.Options{
		Context: f.inbound.ctx,
		Logger:  f.inbound.logger,
		Listen:  f.endpointListenOptions(address),
	})
	tcpListener, err := l.ListenTCP()
	if err != nil {
		return nil, err
	}
	wrapped := &mieruTCPListener{
		Listener: tcpListener,
		owner:    l,
	}
	f.record(wrapped, tcpListener.Addr())
	return wrapped, nil
}

func (f *mieruListenerFactory) ListenPacket(_ context.Context, _, address string) (net.PacketConn, error) {
	l := listener.New(listener.Options{
		Context: f.inbound.ctx,
		Logger:  f.inbound.logger,
		Listen:  f.endpointListenOptions(address),
	})
	udpConn, err := l.ListenUDP()
	if err != nil {
		return nil, err
	}
	wrapped := newMieruUDPListenerConn(udpConn, l)
	f.record(wrapped, udpConn.LocalAddr())
	return wrapped, nil
}

// mieruTCPListener wraps sing-box's native TCP listener so accepted mieru
// underlay connections get Winsock optimization and 64 KiB buffered reads, and
// closing the listener cleanly tears down the owning listener.Listener.
type mieruTCPListener struct {
	net.Listener
	owner     *listener.Listener
	closeOnce sync.Once
	closeErr  error
}

func (l *mieruTCPListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return newMieruBufferedConn(winsock.WrapConn(conn)), nil
}

func (l *mieruTCPListener) Close() error {
	l.closeOnce.Do(func() {
		l.closeErr = l.owner.Close()
	})
	return l.closeErr
}

type cachedUDPAddr struct {
	ap   netip.AddrPort
	addr *net.UDPAddr
}

type mieruUDPListenerConn struct {
	net.PacketConn
	readAddrPort    udpAddrPortReader
	writeAddrPort   udpAddrPortWriter
	lastAddr        atomic.Pointer[cachedUDPAddr]
	deadlineMu      sync.Mutex
	closed          bool
	pendingDeadline time.Time
	appliedDeadline time.Time
	hasApplied      bool
	owner           *listener.Listener
	closeOnce       sync.Once
	closeErr        error
}

func newMieruUDPListenerConn(conn net.PacketConn, owner *listener.Listener) *mieruUDPListenerConn {
	return &mieruUDPListenerConn{
		PacketConn:    conn,
		readAddrPort:  unwrapUDPAddrPortReader(conn),
		writeAddrPort: unwrapUDPAddrPortWriter(conn),
		owner:         owner,
	}
}

func (c *mieruUDPListenerConn) maybeExtendCoalescedDeadline() bool {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	if c.closed || !c.hasApplied || c.pendingDeadline.IsZero() || !c.appliedDeadline.Before(c.pendingDeadline) {
		return false
	}
	if time.Until(c.pendingDeadline) <= 0 {
		return false
	}
	if err := c.PacketConn.SetReadDeadline(c.pendingDeadline); err != nil {
		return false
	}
	c.appliedDeadline = c.pendingDeadline
	return true
}

func (c *mieruUDPListenerConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		var (
			n    int
			addr net.Addr
			ap   netip.AddrPort
			err  error
		)
		if c.readAddrPort != nil {
			n, ap, err = c.readAddrPort.ReadFromUDPAddrPort(p)
		} else {
			n, addr, err = c.PacketConn.ReadFrom(p)
		}
		if err != nil {
			if n == 0 && E.IsTimeout(err) && c.maybeExtendCoalescedDeadline() {
				continue
			}
			return n, addr, err
		}
		if c.readAddrPort != nil {
			if !ap.IsValid() {
				return n, nil, nil
			}
			ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			if cached := c.lastAddr.Load(); cached != nil && cached.ap == ap {
				return n, cached.addr, nil
			}
			udpAddr := net.UDPAddrFromAddrPort(ap)
			c.lastAddr.Store(&cachedUDPAddr{ap: ap, addr: udpAddr})
			return n, udpAddr, nil
		}
		return n, addr, nil
	}
}

func (c *mieruUDPListenerConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.writeAddrPort != nil && addr != nil {
		if udpAddr, ok := addr.(*net.UDPAddr); ok {
			if udpAddr != nil && udpAddr.Port >= 0 && udpAddr.Port <= 65535 {
				if ap := udpAddr.AddrPort(); ap.IsValid() {
					ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
					return c.writeAddrPort.WriteToUDPAddrPort(p, ap)
				}
			}
		} else if sa := M.SocksaddrFromNet(addr).Unwrap(); sa.IsIP() {
			return c.writeAddrPort.WriteToUDPAddrPort(p, sa.AddrPort())
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *mieruUDPListenerConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	if c.closed {
		c.deadlineMu.Unlock()
		return net.ErrClosed
	}
	c.pendingDeadline = t
	if shouldCoalesceReadDeadline(c.hasApplied, c.appliedDeadline, t) {
		c.deadlineMu.Unlock()
		return nil
	}
	err := c.PacketConn.SetReadDeadline(t)
	if err == nil {
		c.appliedDeadline = t
		c.hasApplied = true
	}
	c.deadlineMu.Unlock()
	return err
}

func (c *mieruUDPListenerConn) SetDeadline(t time.Time) error {
	readErr := c.SetReadDeadline(t)
	writeErr := c.PacketConn.SetWriteDeadline(t)
	if readErr != nil {
		return readErr
	}
	return writeErr
}

func (c *mieruUDPListenerConn) Close() error {
	c.closeOnce.Do(func() {
		c.deadlineMu.Lock()
		c.closed = true
		c.pendingDeadline = time.Time{}
		c.appliedDeadline = time.Time{}
		c.hasApplied = false
		c.deadlineMu.Unlock()
		if c.owner != nil {
			c.closeErr = c.owner.Close()
		} else {
			c.closeErr = c.PacketConn.Close()
		}
	})
	return c.closeErr
}

func buildMieruServerConfig(options option.MieruInboundOptions) (*mierupb.ServerConfig, []mieruprotocol.UnderlayProperties, *mierutp.Config, time.Duration, time.Duration, error) {
	if err := validateMieruInboundOptions(options); err != nil {
		return nil, nil, nil, 0, 0, fmt.Errorf("failed to validate mieru options: %w", err)
	}

	var transportProtocol *mierupb.TransportProtocol
	switch options.Transport {
	case "TCP":
		transportProtocol = mierupb.TransportProtocol_TCP.Enum()
	case "UDP":
		transportProtocol = mierupb.TransportProtocol_UDP.Enum()
	}

	listenAddr := options.Listen.Build(netip.AddrFrom4([4]byte{127, 0, 0, 1})).Unmap()
	listenIPAddress := listenAddr.String()

	var portBindings []*mierupb.PortBinding
	if options.ListenPort != 0 {
		portBindings = append(portBindings, &mierupb.PortBinding{
			Port:     proto.Int32(int32(options.ListenPort)),
			Protocol: transportProtocol,
		})
	}
	for _, pr := range options.ListenPortRanges {
		portBindings = append(portBindings, &mierupb.PortBinding{
			PortRange: proto.String(pr),
			Protocol:  transportProtocol,
		})
	}

	var users []*mierupb.User
	for _, user := range options.Users {
		u := &mierupb.User{
			Name:     proto.String(user.Name),
			Password: proto.String(user.Password),
		}
		if err := appctlcommon.ValidateServerConfigSingleUser(u); err != nil {
			return nil, nil, nil, 0, 0, err
		}
		users = append(users, u)
	}

	var rawTrafficPattern *mierupb.TrafficPattern
	if options.TrafficPattern != "" {
		rawTrafficPattern, _ = mierutp.Decode(options.TrafficPattern)
	}
	trafficPattern, err := mierutp.NewConfig(rawTrafficPattern)
	if err != nil {
		return nil, nil, nil, 0, 0, fmt.Errorf("invalid traffic pattern: %w", err)
	}

	tcpIdleTimeout := time.Duration(options.TCPIdleTimeout)
	var advancedSettings *mierupb.ServerAdvancedSettings
	if options.UserHintIsMandatory || tcpIdleTimeout > 0 {
		advancedSettings = &mierupb.ServerAdvancedSettings{}
		if options.UserHintIsMandatory {
			advancedSettings.UserHintIsMandatory = proto.Bool(true)
		}
		if tcpIdleTimeout > 0 {
			advancedSettings.TcpIdleTimeout = proto.String(tcpIdleTimeout.String())
		}
	}

	mtu := mierupkgcommon.DefaultMTU
	if options.MTU != 0 {
		mtu = options.MTU
	}

	endpoints, err := appctlcommon.AddrPortToUnderlayProperties(listenIPAddress, portBindings, mtu)
	if err != nil {
		return nil, nil, nil, 0, 0, err
	}

	udpTimeout := time.Duration(options.UDPTimeout)
	if udpTimeout == 0 {
		udpTimeout = C.UDPTimeout
	}

	pbConfig := &mierupb.ServerConfig{
		ListenIPAddress:  proto.String(listenIPAddress),
		PortBindings:     portBindings,
		Users:            users,
		TrafficPattern:   rawTrafficPattern,
		AdvancedSettings: advancedSettings,
	}
	if options.MTU != 0 {
		pbConfig.Mtu = proto.Int32(int32(options.MTU))
	}
	return pbConfig, endpoints, trafficPattern, tcpIdleTimeout, udpTimeout, nil
}

func validateMieruInboundOptions(options option.MieruInboundOptions) error {
	//nolint:staticcheck
	if options.ProxyProtocol || options.ProxyProtocolAcceptNoHeader {
		return E.New("Proxy Protocol is deprecated and removed in sing-box 1.6.0")
	}
	if options.ListenPort == 0 && len(options.ListenPortRanges) == 0 {
		return E.New("either listen_port or listen_ports must be set")
	}
	for _, pr := range options.ListenPortRanges {
		if err := validatePortRange(pr); err != nil {
			return fmt.Errorf("invalid listen_ports format: %w", err)
		}
	}
	if options.Transport != "TCP" && options.Transport != "UDP" {
		return E.New("transport must be TCP or UDP")
	}
	if len(options.Users) == 0 {
		return E.New("users is empty")
	}
	seenUsers := make(map[string]struct{}, len(options.Users))
	for _, user := range options.Users {
		if user.Name == "" {
			return E.New("username is empty")
		}
		if user.Password == "" {
			return E.New("password is empty")
		}
		if _, dup := seenUsers[user.Name]; dup {
			return fmt.Errorf("duplicate user name %q", user.Name)
		}
		seenUsers[user.Name] = struct{}{}
	}
	if options.MTU != 0 && (options.MTU < 1280 || options.MTU > 1500) {
		return fmt.Errorf("mtu %d is out of range [1280, 1500]", options.MTU)
	}
	if time.Duration(options.UDPTimeout) < 0 {
		return E.New("udp_timeout must not be negative")
	}
	tcpIdleTimeout := time.Duration(options.TCPIdleTimeout)
	if tcpIdleTimeout < 0 {
		return E.New("tcp_idle_timeout must not be negative")
	}
	if tcpIdleTimeout > 0 && tcpIdleTimeout < time.Minute {
		return E.New("tcp_idle_timeout must be at least 1m")
	}
	if options.TrafficPattern != "" {
		trafficPattern, err := mierutp.Decode(options.TrafficPattern)
		if err != nil {
			return fmt.Errorf("failed to decode traffic pattern %q: %w", options.TrafficPattern, err)
		}
		if err := mierutp.Validate(trafficPattern); err != nil {
			return fmt.Errorf("invalid traffic pattern %q: %w", options.TrafficPattern, err)
		}
	}
	return nil
}

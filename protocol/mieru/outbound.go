package mieru

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	mierucommon "github.com/enfein/mieru/v3/apis/common"
	mieruconstant "github.com/enfein/mieru/v3/apis/constant"
	mierutp "github.com/enfein/mieru/v3/apis/trafficpattern"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlcommon"
	mierupb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	mieruprotocol "github.com/enfein/mieru/v3/pkg/protocol"
	"google.golang.org/protobuf/proto"
)

var (
	_ adapter.Lifecycle               = (*Outbound)(nil)
	_ adapter.InterfaceUpdateListener = (*Outbound)(nil)
	_ adapter.OutboundWithMultiplex   = (*Outbound)(nil)
	_ adapter.IdleConnectionKeeper    = (*Outbound)(nil)
)

type muxInstance struct {
	mux     *mieruprotocol.Mux
	ctx     context.Context
	cancel  context.CancelFunc
	dialWG  sync.WaitGroup
	streams int
}

func (m *muxInstance) close() error {
	m.cancel()
	m.dialWG.Wait()
	return m.mux.Close()
}

type Outbound struct {
	outbound.Adapter
	dialer           N.Dialer
	logger           log.ContextLogger
	network          []string
	multiplexEnabled bool
	earlyHandshake   bool

	profile     *mierupb.ClientProfile
	mieruDialer *mieruDialer
	resolver    mierucommon.DNSResolver
	dnsConfig   *mierucommon.ClientDNSConfig

	mu         sync.Mutex
	closed     bool
	closeIdle  bool
	active     *muxInstance
	teardownWG sync.WaitGroup
}

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register(registry, C.TypeMieru, NewOutbound)
}

func NewOutbound(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options option.MieruOutboundOptions) (adapter.Outbound, error) {
	disableMieruLogging()

	profile, err := buildMieruClientProfile(options)
	if err != nil {
		return nil, fmt.Errorf("failed to build mieru client config: %w", err)
	}
	if err := appctlcommon.ValidateClientConfigSingleProfile(profile); err != nil {
		return nil, fmt.Errorf("failed to validate mieru client profile: %w", err)
	}

	serverIsDomain := M.IsDomainName(options.Server)
	var udpResolver *mieruResolver
	if options.Transport == "UDP" && serverIsDomain {
		// Mieru's PacketUnderlay resolves the server hostname before calling
		// PacketDialer. Use sing-box's configured DNS router (never the system
		// resolver) and remember all returned IPs for multi-IP failover.
		queryOptions, err := dialer.NewDNSQueryOptions(ctx, options.DomainResolver, false)
		if err != nil {
			return nil, E.Cause(err, "mieru UDP server resolver")
		}
		// Match the normal sing-box resolver's legacy strategy precedence.
		//nolint:staticcheck
		if options.DomainStrategy != option.DomainStrategy(C.DomainStrategyAsIS) && (options.DomainResolver == nil || options.DomainResolver.Server == "" || options.DomainResolver.Strategy == option.DomainStrategy(C.DomainStrategyAsIS)) {
			//nolint:staticcheck
			queryOptions.Strategy = C.DomainStrategy(options.DomainStrategy)
		}
		dnsRouter := service.FromContext[adapter.DNSRouter](ctx)
		if dnsRouter == nil {
			return nil, E.New("missing DNS router for mieru UDP server")
		}
		udpResolver = newMieruResolver(dnsRouter, queryOptions)
	}

	// For TCP, let sing-box's ResolveDialer handle Happy Eyeballs / serial DNS
	// dialing (BypassDialerDNS passes the domain straight to mieruDialer).
	// For UDP, mieruResolver resolves the domain and mieruDialer drives native
	// ListenSerialNetworkPacket / multi-IP failover without double-wrapping.
	outboundDialer, err := dialer.New(ctx, options.DialerOptions, options.Transport == "TCP" && serverIsDomain)
	if err != nil {
		return nil, err
	}

	multiplexEnabled := options.Multiplexing != "MULTIPLEXING_OFF"
	earlyHandshake := options.HandshakeMode != "HANDSHAKE_STANDARD"
	networkList := options.Network.Build()

	md := &mieruDialer{
		dialer:           outboundDialer,
		multiplexEnabled: multiplexEnabled,
		udpResolver:      udpResolver,
	}

	var resolver mierucommon.DNSResolver
	if udpResolver != nil {
		resolver = udpResolver
	}

	return &Outbound{
		Adapter:          outbound.NewAdapterWithDialerOptions(C.TypeMieru, tag, networkList, options.DialerOptions),
		dialer:           outboundDialer,
		logger:           logger,
		network:          networkList,
		multiplexEnabled: multiplexEnabled,
		earlyHandshake:   earlyHandshake,
		profile:          profile,
		mieruDialer:      md,
		resolver:         resolver,
		dnsConfig: &mierucommon.ClientDNSConfig{
			BypassDialerDNS: true,
		},
	}, nil
}

func (o *Outbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if err := dialer.InitializeDetour(o.dialer); err != nil {
		return err
	}
	scope.Add(o.Close)
	return nil
}

func (o *Outbound) Close() error {
	o.mu.Lock()
	o.closed = true
	active := o.active
	o.active = nil
	if active != nil {
		active.cancel()
	}
	o.mu.Unlock()

	var err error
	if active != nil {
		err = active.close()
	}
	o.teardownWG.Wait()
	return err
}

func (o *Outbound) InterfaceUpdated(_ context.Context) {
	o.mu.Lock()
	active := o.active
	o.active = nil
	if active != nil {
		active.cancel()
		o.teardownWG.Add(1)
	}
	o.mu.Unlock()

	if active != nil {
		go func() {
			defer o.teardownWG.Done()
			_ = active.close()
		}()
	}
}

func (o *Outbound) MultiplexEnabled() bool {
	return o.multiplexEnabled
}

func (o *Outbound) SetKeepIdleConnections(keep bool) {
	o.mu.Lock()
	o.closeIdle = !keep
	o.mu.Unlock()
	if !keep {
		o.CloseIdleConnections()
	}
}

func (o *Outbound) CloseIdleConnections() {
	o.mu.Lock()
	if o.active == nil || o.active.streams > 0 {
		o.mu.Unlock()
		return
	}
	active := o.active
	o.active = nil
	active.cancel()
	o.teardownWG.Add(1)
	o.mu.Unlock()

	defer o.teardownWG.Done()
	_ = active.close()
}

func (o *Outbound) hasActiveMux() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.active != nil
}

func (o *Outbound) acquireMux() (*muxInstance, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil, net.ErrClosed
	}
	if o.active == nil {
		mux, err := appctlcommon.NewClientMuxFromProfile(o.profile, o.mieruDialer, o.mieruDialer, o.resolver, o.dnsConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to start mieru client mux: %w", err)
		}
		muxCtx, muxCancel := context.WithCancel(context.Background())
		o.active = &muxInstance{
			mux:    mux,
			ctx:    muxCtx,
			cancel: muxCancel,
		}
	}
	inst := o.active
	inst.streams++
	inst.dialWG.Add(1)
	return inst, nil
}

func (o *Outbound) releaseStream(inst *muxInstance, keepSession bool) {
	var toClose *muxInstance
	o.mu.Lock()
	inst.streams--
	if o.active == inst && o.closeIdle && !keepSession && inst.streams <= 0 {
		toClose = inst
		o.active = nil
		inst.cancel()
		o.teardownWG.Add(1)
	}
	o.mu.Unlock()

	if toClose != nil {
		go func() {
			defer o.teardownWG.Done()
			_ = toClose.close()
		}()
	}
}

func (o *Outbound) allowNetwork(network string) bool {
	for _, n := range o.network {
		if n == network {
			return true
		}
	}
	return false
}

type muxContextKey struct{}

// muxDialContext attaches inst.ctx to ctx without creating a cancelCtx or
// registering an AfterFunc on warm multiplexed dials; cold underlay dial and
// DNS lookup paths link cancellation via withMuxCancel.
type muxDialContext struct {
	context.Context
	muxCtx context.Context
}

func (c *muxDialContext) Value(key any) any {
	if key == (muxContextKey{}) {
		return c.muxCtx
	}
	return c.Context.Value(key)
}

func withMuxCancel(ctx context.Context) (context.Context, func()) {
	muxCtx, ok := ctx.Value(muxContextKey{}).(context.Context)
	if !ok || muxCtx == nil {
		return ctx, nil
	}
	dialCtx, stopDial := context.WithCancel(ctx)
	stopLink := context.AfterFunc(muxCtx, stopDial)
	return dialCtx, func() {
		stopLink()
		stopDial()
	}
}

func dialCancelErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if muxCtx, ok := ctx.Value(muxContextKey{}).(context.Context); ok {
		return muxCtx.Err()
	}
	return nil
}

func (o *Outbound) openSession(ctx context.Context, command byte, destination M.Socksaddr) (*mieruSessionConn, []byte, error) {
	reqBytes, err := encodeSocks5Request(command, destination)
	if err != nil {
		return nil, nil, E.Cause(err, "failed to encode destination address")
	}
	keepSession := adapter.KeepSessionFromContext(ctx)
	inst, err := o.acquireMux()
	if err != nil {
		return nil, nil, err
	}
	rawConn, err := inst.mux.DialContext(&muxDialContext{
		Context: ctx,
		muxCtx:  inst.ctx,
	})
	if err == nil && inst.ctx.Err() != nil {
		_ = rawConn.Close()
		err = inst.ctx.Err()
	}
	inst.dialWG.Done()
	if err != nil {
		o.releaseStream(inst, false)
		// Upstream mieru Mux.newUnderlay formats dial errors with %v, dropping
		// context error wrapping; restore ctx/inst cancellation errors so
		// sing-box E.IsCanceled and E.IsTimeout work reliably.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		if instErr := inst.ctx.Err(); instErr != nil {
			return nil, nil, instErr
		}
		return nil, nil, err
	}
	sessionConn := newOutboundMieruSessionConn(rawConn, o, inst)
	if !o.earlyHandshake {
		if err := doStandardHandshake(ctx, sessionConn, reqBytes); err != nil {
			_ = sessionConn.Close()
			return nil, nil, err
		}
		if keepSession {
			sessionConn.keepOnRelease.Store(true)
		}
		return sessionConn, nil, nil
	}
	if keepSession {
		sessionConn.keepOnRelease.Store(true)
	}
	return sessionConn, reqBytes, nil
}

func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = o.Tag()
	metadata.Destination = destination
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		if !o.allowNetwork(N.NetworkTCP) {
			return nil, os.ErrInvalid
		}
		o.logger.InfoContext(ctx, "outbound connection to ", destination)
		sessionConn, earlyReq, err := o.openSession(ctx, mieruconstant.Socks5ConnectCmd, destination)
		if err != nil {
			return nil, err
		}
		if earlyReq != nil {
			return newMieruEarlyConn(sessionConn, earlyReq), nil
		}
		return sessionConn, nil
	case N.NetworkUDP:
		if !o.allowNetwork(N.NetworkUDP) {
			return nil, os.ErrInvalid
		}
		destination = destination.Unwrap()
		if !destination.IsValid() {
			return nil, E.New("invalid destination")
		}
		o.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
		sessionConn, earlyReq, err := o.openSession(ctx, mieruconstant.Socks5UDPAssociateCmd, destination)
		if err != nil {
			return nil, err
		}
		if earlyReq != nil {
			return newMieruEarlyBoundPacketConn(sessionConn, earlyReq, destination), nil
		}
		return newMieruBoundPacketConn(sessionConn, destination), nil
	default:
		return nil, os.ErrInvalid
	}
}

func (o *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if !o.allowNetwork(N.NetworkUDP) {
		return nil, os.ErrInvalid
	}
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = o.Tag()
	metadata.Destination = destination
	o.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
	sessionConn, earlyReq, err := o.openSession(ctx, mieruconstant.Socks5UDPAssociateCmd, destination)
	if err != nil {
		return nil, err
	}
	if earlyReq != nil {
		return newMieruEarlyPacketConn(sessionConn, earlyReq), nil
	}
	return newMieruPacketConn(sessionConn), nil
}

// mieruResolver uses sing-box's DNS router for UDP server hostnames and caches
// the full resolved address list so mieruDialer.ListenPacket can fail over
// across all returned IPs even though mieru's ResolveUDPAddr only selects ips[0].
type mieruResolver struct {
	router  adapter.DNSRouter
	options adapter.DNSQueryOptions

	mu             sync.Mutex
	candidatesByIP map[netip.Addr][]netip.Addr
}

func newMieruResolver(router adapter.DNSRouter, options adapter.DNSQueryOptions) *mieruResolver {
	return &mieruResolver{
		router:         router,
		options:        options,
		candidatesByIP: make(map[netip.Addr][]netip.Addr),
	}
}

func (r *mieruResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	options := r.options
	switch network {
	case "ip4":
		options.Strategy = C.DomainStrategyIPv4Only
	case "ip6":
		options.Strategy = C.DomainStrategyIPv6Only
	case "", "ip":
	default:
		return nil, net.UnknownNetworkError(network)
	}
	lookupCtx, stopCancel := withMuxCancel(ctx)
	if stopCancel != nil {
		defer stopCancel()
	}
	lookupCtx = log.ContextWithOverrideLevel(adapter.ContextForMultiplexSession(lookupCtx), log.LevelDebug)
	addresses, err := r.router.Lookup(lookupCtx, host, options)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, nil
	}
	unmapped := make([]netip.Addr, 0, len(addresses))
	result := make([]net.IP, 0, len(addresses))
	for _, address := range addresses {
		addr := address.Unmap()
		if !addr.IsValid() {
			continue
		}
		unmapped = append(unmapped, addr)
		result = append(result, net.IP(addr.AsSlice()))
	}
	if len(unmapped) > 0 {
		r.mu.Lock()
		if len(r.candidatesByIP) > 64 {
			clear(r.candidatesByIP)
		}
		r.candidatesByIP[unmapped[0]] = unmapped
		r.mu.Unlock()
	}
	return result, nil
}

func (r *mieruResolver) candidatesFor(addr netip.Addr) []netip.Addr {
	if r == nil || !addr.IsValid() {
		return nil
	}
	addr = addr.Unmap()
	r.mu.Lock()
	candidates := r.candidatesByIP[addr]
	r.mu.Unlock()
	if len(candidates) == 0 {
		return nil
	}
	return candidates
}

// mieruDialer adapts sing-box's N.Dialer to mieru's Dialer and PacketDialer
// interfaces, preserving multiplex session context isolation, TCP read
// buffering, and multi-IP UDP failover with native ListenSerialNetworkPacket.
type mieruDialer struct {
	dialer           N.Dialer
	multiplexEnabled bool
	udpResolver      *mieruResolver
}

func (md *mieruDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, stopCancel := withMuxCancel(ctx)
	if stopCancel != nil {
		defer stopCancel()
	}
	if md.multiplexEnabled {
		ctx = adapter.ContextForMultiplexSession(ctx)
	}
	addr := M.ParseSocksaddr(address)
	conn, err := md.dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if ctxErr := dialCancelErr(ctx); ctxErr != nil {
		_ = conn.Close()
		return nil, ctxErr
	}
	if N.NetworkName(network) == N.NetworkTCP {
		return newMieruBufferedConn(conn), nil
	}
	return conn, nil
}

func (md *mieruDialer) ListenPacket(ctx context.Context, network, laddr, raddr string) (net.PacketConn, error) {
	ctx, stopCancel := withMuxCancel(ctx)
	if stopCancel != nil {
		defer stopCancel()
	}
	if md.multiplexEnabled {
		ctx = adapter.ContextForMultiplexSession(ctx)
	}
	expected := M.ParseSocksaddr(raddr).Unwrap()
	if !expected.IsIP() {
		conn, err := md.dialer.ListenPacket(ctx, expected)
		if err != nil {
			return nil, err
		}
		if ctxErr := dialCancelErr(ctx); ctxErr != nil {
			_ = conn.Close()
			return nil, ctxErr
		}
		return conn, nil
	}

	candidates := md.udpResolver.candidatesFor(expected.Addr)
	if len(candidates) == 0 {
		candidates = []netip.Addr{expected.Addr}
	}

	if parallelDialer, isParallel := md.dialer.(dialer.ParallelNetworkDialer); isParallel {
		conn, chosenAddr, err := parallelDialer.ListenSerialNetworkPacket(ctx, expected, candidates, nil)
		if err != nil {
			return nil, err
		}
		if ctxErr := dialCancelErr(ctx); ctxErr != nil {
			_ = conn.Close()
			return nil, ctxErr
		}
		if !chosenAddr.IsValid() {
			chosenAddr = expected.Addr
		}
		return newMieruUDPClientPacketConn(conn, expected.AddrPort(), netip.AddrPortFrom(chosenAddr.Unmap(), expected.Port)), nil
	}

	var errs []error
	for _, candidate := range candidates {
		if ctxErr := dialCancelErr(ctx); ctxErr != nil {
			errs = append(errs, ctxErr)
			break
		}
		target := M.SocksaddrFrom(candidate, expected.Port)
		conn, err := md.dialer.ListenPacket(ctx, target)
		if err == nil {
			if ctxErr := dialCancelErr(ctx); ctxErr != nil {
				_ = conn.Close()
				return nil, ctxErr
			}
			return newMieruUDPClientPacketConn(conn, expected.AddrPort(), target.AddrPort()), nil
		}
		errs = append(errs, err)
	}
	return nil, E.Errors(errs...)
}

var (
	_ mierucommon.Dialer       = (*mieruDialer)(nil)
	_ mierucommon.PacketDialer = (*mieruDialer)(nil)
)

func buildMieruClientProfile(options option.MieruOutboundOptions) (*mierupb.ClientProfile, error) {
	if err := validateMieruOptions(options); err != nil {
		return nil, fmt.Errorf("failed to validate mieru options: %w", err)
	}

	var transportProtocol *mierupb.TransportProtocol
	switch options.Transport {
	case "TCP":
		transportProtocol = mierupb.TransportProtocol_TCP.Enum()
	case "UDP":
		transportProtocol = mierupb.TransportProtocol_UDP.Enum()
	}
	server := &mierupb.ServerEndpoint{}
	if options.ServerPort != 0 {
		server.PortBindings = append(server.PortBindings, &mierupb.PortBinding{
			Port:     proto.Int32(int32(options.ServerPort)),
			Protocol: transportProtocol,
		})
	}
	for _, pr := range options.ServerPortRanges {
		server.PortBindings = append(server.PortBindings, &mierupb.PortBinding{
			PortRange: proto.String(pr),
			Protocol:  transportProtocol,
		})
	}
	if M.IsDomainName(options.Server) {
		server.DomainName = proto.String(options.Server)
	} else {
		server.IpAddress = proto.String(options.Server)
	}
	profile := &mierupb.ClientProfile{
		ProfileName: proto.String("sing-box"),
		User: &mierupb.User{
			Name:     proto.String(options.UserName),
			Password: proto.String(options.Password),
		},
		Servers: []*mierupb.ServerEndpoint{server},
	}
	if options.MTU != 0 {
		profile.Mtu = proto.Int32(int32(options.MTU))
	}
	if multiplexing, ok := mierupb.MultiplexingLevel_value[options.Multiplexing]; ok {
		profile.Multiplexing = &mierupb.MultiplexingConfig{
			Level: mierupb.MultiplexingLevel(multiplexing).Enum(),
		}
	}
	if handshakeMode, ok := mierupb.HandshakeMode_value[options.HandshakeMode]; ok {
		profile.HandshakeMode = mierupb.HandshakeMode(handshakeMode).Enum()
	}
	if options.TrafficPattern != "" {
		trafficPattern, _ := mierutp.Decode(options.TrafficPattern)
		profile.TrafficPattern = trafficPattern
	}
	return profile, nil
}

func validateMieruOptions(options option.MieruOutboundOptions) error {
	if options.Server == "" {
		return fmt.Errorf("server is empty")
	}
	if options.ServerPort == 0 && len(options.ServerPortRanges) == 0 {
		return fmt.Errorf("either server_port or server_ports must be set")
	}
	for _, pr := range options.ServerPortRanges {
		if err := validatePortRange(pr); err != nil {
			return fmt.Errorf("invalid server_ports format: %w", err)
		}
	}
	if options.Transport != "TCP" && options.Transport != "UDP" {
		return fmt.Errorf("transport must be TCP or UDP")
	}
	if options.UserName == "" {
		return fmt.Errorf("username is empty")
	}
	if options.Password == "" {
		return fmt.Errorf("password is empty")
	}
	if options.Multiplexing != "" {
		if _, ok := mierupb.MultiplexingLevel_value[options.Multiplexing]; !ok {
			return fmt.Errorf("invalid multiplexing level: %s", options.Multiplexing)
		}
	}
	if options.HandshakeMode != "" {
		if _, ok := mierupb.HandshakeMode_value[options.HandshakeMode]; !ok {
			return fmt.Errorf("invalid handshake mode: %s", options.HandshakeMode)
		}
	}
	if options.MTU != 0 && (options.MTU < 1280 || options.MTU > 1500) {
		return fmt.Errorf("mtu %d is out of range [1280, 1500]", options.MTU)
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

func validatePortRange(portRange string) error {
	begin, end, err := beginAndEndPortFromPortRange(portRange)
	if err != nil {
		return err
	}
	if begin < 1 || begin > 65535 {
		return fmt.Errorf("begin port must be between 1 and 65535")
	}
	if end < 1 || end > 65535 {
		return fmt.Errorf("end port must be between 1 and 65535")
	}
	if begin > end {
		return fmt.Errorf("begin port must be less than or equal to end port")
	}
	return nil
}

func beginAndEndPortFromPortRange(portRange string) (int, int, error) {
	parts := strings.Split(portRange, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return 0, 0, fmt.Errorf("invalid port range %q", portRange)
	}
	begin, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, err
	}
	end, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return begin, end, nil
}

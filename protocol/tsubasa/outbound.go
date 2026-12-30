package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/third_party/tsubasa/memory"
	"github.com/sagernet/sing-box/third_party/tsubasa/relay"
	"github.com/sagernet/sing/common/bufio/deadline"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

var (
	_ adapter.Lifecycle               = (*Outbound)(nil)
	_ adapter.InterfaceUpdateListener = (*Outbound)(nil)
	_ adapter.OutboundWithMultiplex   = (*Outbound)(nil)
	_ adapter.IdleConnectionKeeper    = (*Outbound)(nil)
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register(registry, C.TypeTsubasa, NewOutbound)
}

type clientInstance struct {
	client  *relay.Client
	ctx     context.Context
	cancel  context.CancelFunc
	app     *nopPacketIO
	streams int
}

func (inst *clientInstance) close() {
	if inst.cancel != nil {
		inst.cancel()
	}
	if inst.app != nil {
		_ = inst.app.Close()
	}
	if inst.client != nil {
		inst.client.Wait()
	}
}

type clientStart struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	finished bool
	inst     *clientInstance
	err      error
}

type Outbound struct {
	outbound.Adapter
	logger         log.ContextLogger
	network        []string
	outboundDialer N.Dialer
	endpoints      []M.Socksaddr
	alsoTargets    []alsoTarget
	viaEndpoints   []M.Socksaddr
	hasVia         bool
	baseCfg        relay.Config
	hopCfg         relay.Config
	keepalive      time.Duration
	connectTimeout time.Duration
	udpTimeout     time.Duration
	dnsRouter      adapter.DNSRouter
	dnsOptions     adapter.DNSQueryOptions

	closeCtx    context.Context
	closeCancel context.CancelFunc

	mu           sync.Mutex
	closed       bool
	closeIdle    bool
	starting     *clientStart
	active       *clientInstance
	ifaceRunning bool
	ifacePending bool
	ifaceWG      sync.WaitGroup
	teardownWG   sync.WaitGroup
}

func NewOutbound(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, options option.TsubasaOutboundOptions) (adapter.Outbound, error) {
	hasVia := options.Via != nil
	hasViaServers := hasVia && len(options.Via.Servers) > 0
	hasTopEndpoints := strings.TrimSpace(options.Server) != "" || options.ServerPort != 0 || len(options.Servers) > 0

	var endpoints []M.Socksaddr
	var err error
	if hasTopEndpoints || !hasViaServers {
		endpoints, err = parseServerEndpoints(options.Server, options.ServerPort, options.Servers)
		if err != nil {
			return nil, err
		}
	}
	psk, err := derivePSK(options.Password)
	if err != nil {
		return nil, err
	}
	alsoTargets, err := parseAlsoTargets(options.Also)
	if err != nil {
		return nil, err
	}

	var viaEndpoints []M.Socksaddr
	if hasVia {
		if hasViaServers {
			viaEndpoints, err = parseServerEndpoints("", 0, options.Via.Servers)
			if err != nil {
				return nil, E.Cause(err, "invalid via.servers")
			}
		} else {
			viaEndpoints = endpoints
		}
	}

	remoteIsDomain := false
	activeEndpoints := endpoints
	if hasVia {
		activeEndpoints = viaEndpoints
	}
	for _, ep := range activeEndpoints {
		if ep.IsDomain() {
			remoteIsDomain = true
			break
		}
	}
	if !remoteIsDomain {
		for _, a := range alsoTargets {
			if a.host != "" {
				remoteIsDomain = true
				break
			}
		}
	}

	var dnsRouter adapter.DNSRouter
	var dnsOptions adapter.DNSQueryOptions
	if remoteIsDomain {
		dnsOptions, err = dialer.NewDNSQueryOptions(ctx, options.DomainResolver, false)
		if err != nil {
			return nil, E.Cause(err, "tsubasa server resolver")
		}
		// Match sing-box's standard legacy domain_strategy precedence.
		//nolint:staticcheck
		if options.DomainStrategy != option.DomainStrategy(C.DomainStrategyAsIS) &&
			(options.DomainResolver == nil || options.DomainResolver.Server == "" || options.DomainResolver.Strategy == option.DomainStrategy(C.DomainStrategyAsIS)) {
			//nolint:staticcheck
			dnsOptions.Strategy = C.DomainStrategy(options.DomainStrategy)
		}
		dnsRouter = service.FromContext[adapter.DNSRouter](ctx)
		if dnsRouter == nil {
			return nil, E.New("missing DNS router for tsubasa server domain")
		}
	}

	// Endpoints are resolved via dnsRouter before dialing, so remoteIsDomain=false
	// avoids double-wrapping the dialer while preserving DetourDialer / DefaultDialer.
	outboundDialer, err := dialer.New(ctx, options.DialerOptions, false)
	if err != nil {
		return nil, err
	}

	baseCfg, err := buildCommonRelayConfig(commonConfigParams{
		transport:        options.Transport,
		obfs:             options.Obfs,
		obfsPrefix:       options.ObfsPrefix,
		look:             options.Look,
		lookName:         options.LookName,
		twoKeys:          options.TwoKeys,
		mtu:              options.MTU,
		window:           options.Window,
		policy:           options.Policy,
		fec:              options.FEC,
		cc:               options.CC,
		maxRate:          options.MaxRate,
		noTailRepair:     options.NoTailRepair,
		streamWindow:     options.StreamWindow,
		connWindow:       options.ConnWindow,
		streamSendBuffer: options.StreamSendBuffer,
		reorder:          options.Reorder,
		reorderHold:      time.Duration(options.ReorderHold),
		reorderDepth:     options.ReorderDepth,
		logger:           logger,
	})
	if err != nil {
		return nil, err
	}
	serverPorts, err := parseServerPorts(options.ServerPorts)
	if err != nil {
		return nil, E.Cause(err, "invalid server_ports")
	}
	baseCfg.PSK = psk
	baseCfg.Ports = serverPorts
	baseCfg.NoRenew = options.NoRenew
	baseCfg.Calibrate = options.Calibrate
	baseCfg.Paths = options.Paths
	baseCfg.Hop = time.Duration(options.Hop)
	baseCfg.Rests = true
	baseCfg.SkipWayOut = options.Detour != ""
	// sing-box drives interface transitions via InterfaceUpdateListener;
	// avoid spawning netcfg.Changes netlink sockets (blocked on Android SELinux).
	baseCfg.NetworkChanges = func(context.Context) <-chan struct{} { return nil }
	if options.Detour == "" {
		if defaultDialer, ok := outboundDialer.(*dialer.DefaultDialer); ok {
			baseCfg.Control = defaultDialer.ControlFunc()
		}
	}
	if err := baseCfg.Validate(); err != nil {
		return nil, E.Cause(err, "invalid tsubasa outbound config")
	}

	var hopCfg relay.Config
	if hasVia {
		hopPSK, err := derivePSK(options.Via.Password)
		if err != nil {
			return nil, E.Cause(err, "invalid via.password")
		}
		hopCfg = baseCfg
		hopCfg.PSK = hopPSK
		if len(options.Via.ServerPorts) > 0 {
			viaPorts, err := parseServerPorts(options.Via.ServerPorts)
			if err != nil {
				return nil, E.Cause(err, "invalid via.server_ports")
			}
			hopCfg.Ports = viaPorts
		}
		if options.Via.NoRenew {
			hopCfg.NoRenew = true
		}
		if v := strings.ToLower(strings.TrimSpace(options.Via.Transport)); v != "" {
			hopCfg.Transport = v
		}
		viaLook := strings.ToLower(strings.TrimSpace(options.Via.Look))
		if options.Via.Obfs {
			hopCfg.Obfs = true
			if viaLook == "" {
				hopCfg.Look = ""
				hopCfg.LookName = ""
			}
		}
		if v := strings.ToLower(strings.TrimSpace(options.Via.ObfsPrefix)); v != "" {
			hopCfg.ObfsPrefix = v
		}
		if viaLook != "" {
			hopCfg.Look = viaLook
			if !options.Via.Obfs {
				hopCfg.Obfs = false
			}
		}
		if v := strings.TrimSpace(options.Via.LookName); v != "" {
			hopCfg.LookName = v
		}
		if options.Via.TwoKeys {
			hopCfg.TwoKeys = true
		}
		if err := hopCfg.Validate(); err != nil {
			return nil, E.Cause(err, "invalid tsubasa via config")
		}
	}

	if options.Detour != "" {
		if baseCfg.Transport != "udp" || (hasVia && hopCfg.Transport != "udp") {
			return nil, E.New("tsubasa outbound detour requires transport=udp")
		}
	}

	keepalive := time.Duration(options.Keepalive)
	if keepalive < 0 {
		return nil, E.New("keepalive must not be negative")
	}
	if keepalive == 0 {
		keepalive = defaultKeepalive
	}

	connectTimeout := time.Duration(options.ConnectTimeout)
	if connectTimeout < 0 {
		return nil, E.New("connect_timeout must not be negative")
	}
	if connectTimeout == 0 {
		connectTimeout = defaultConnectTimeout
	}

	udpTimeout := time.Duration(options.UDPTimeout)
	if udpTimeout < 0 {
		return nil, E.New("udp_timeout must not be negative")
	}
	if udpTimeout == 0 {
		udpTimeout = defaultUDPTimeout
	}

	networkList := options.Network.Build()
	closeCtx, closeCancel := context.WithCancel(context.Background())

	out := &Outbound{
		Adapter:        outbound.NewAdapterWithDialerOptions(C.TypeTsubasa, tag, networkList, options.DialerOptions),
		logger:         logger,
		network:        networkList,
		outboundDialer: outboundDialer,
		endpoints:      endpoints,
		alsoTargets:    alsoTargets,
		viaEndpoints:   viaEndpoints,
		hasVia:         hasVia,
		baseCfg:        baseCfg,
		hopCfg:         hopCfg,
		keepalive:      keepalive,
		connectTimeout: connectTimeout,
		udpTimeout:     udpTimeout,
		dnsRouter:      dnsRouter,
		dnsOptions:     dnsOptions,
		closeCtx:       closeCtx,
		closeCancel:    closeCancel,
	}
	return out, nil
}

func (o *Outbound) newDialWire(sessionCtx context.Context) func(addr *net.UDPAddr) (net.Conn, error) {
	return func(addr *net.UDPAddr) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(adapter.ContextForMultiplexSession(sessionCtx), o.connectTimeout)
		defer cancel()
		conn, err := o.outboundDialer.DialContext(dialCtx, N.NetworkUDP, M.SocksaddrFromNet(addr).Unwrap())
		if err != nil {
			return nil, err
		}
		if deadline.NeedAdditionalReadDeadline(conn) {
			return newDeadlineWireConn(conn), nil
		}
		if derr := conn.SetReadDeadline(time.Time{}); errors.Is(derr, os.ErrInvalid) || errors.Is(derr, errors.ErrUnsupported) {
			return newDeadlineWireConn(conn), nil
		}
		return conn, nil
	}
}

func (o *Outbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if err := dialer.InitializeDetour(o.outboundDialer); err != nil {
		return err
	}
	scope.Add(o.Close)
	return nil
}

func (o *Outbound) Close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	o.closeCancel()
	if o.starting != nil {
		o.starting.cancel()
		o.starting = nil
	}
	active := o.active
	o.active = nil
	o.mu.Unlock()

	if active != nil {
		active.close()
	}
	o.ifaceWG.Wait()
	o.teardownWG.Wait()
	return nil
}

func (o *Outbound) InterfaceUpdated(_ context.Context) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	if o.starting != nil {
		st := o.starting
		o.starting = nil
		st.cancel()
	}
	if o.active == nil {
		o.mu.Unlock()
		return
	}
	if o.ifaceRunning {
		o.ifacePending = true
		o.mu.Unlock()
		return
	}
	o.ifaceRunning = true
	o.ifaceWG.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.ifaceWG.Done()
		for {
			o.mu.Lock()
			if o.closed {
				o.ifaceRunning = false
				o.ifacePending = false
				o.mu.Unlock()
				return
			}
			active := o.active
			o.ifacePending = false
			o.mu.Unlock()

			if active != nil {
				active.client.HandleInterfaceUpdate(active.ctx)
			}

			o.mu.Lock()
			if o.closed || !o.ifacePending {
				o.ifaceRunning = false
				o.mu.Unlock()
				return
			}
			o.mu.Unlock()
		}
	}()
}

func (o *Outbound) MultiplexEnabled() bool {
	return true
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
	if o.closed || o.active == nil || o.active.streams > 0 {
		o.mu.Unlock()
		return
	}
	active := o.active
	o.active = nil
	o.teardownWG.Add(1)
	o.mu.Unlock()

	defer o.teardownWG.Done()
	active.close()
}

func (o *Outbound) hasActiveClient() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.active != nil
}

func (o *Outbound) releaseStreamLocked(inst *clientInstance, keepSession bool) *clientInstance {
	inst.streams--
	if o.active == inst && o.closeIdle && !keepSession && inst.streams <= 0 {
		o.active = nil
		o.teardownWG.Add(1)
		return inst
	}
	return nil
}

func (o *Outbound) finishAsyncTeardown(inst *clientInstance) {
	if inst == nil {
		return
	}
	go func() {
		defer o.teardownWG.Done()
		inst.close()
	}()
}

func (o *Outbound) releaseStream(inst *clientInstance, keepSession bool) {
	o.mu.Lock()
	toClose := o.releaseStreamLocked(inst, keepSession)
	o.mu.Unlock()
	o.finishAsyncTeardown(toClose)
}

func (o *Outbound) acquireClient(ctx context.Context) (*clientInstance, error) {
	for {
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			return nil, net.ErrClosed
		}
		if o.active != nil {
			inst := o.active
			inst.streams++
			o.mu.Unlock()
			return inst, nil
		}
		st := o.starting
		if st == nil {
			startCtx, startCancel := context.WithCancel(o.closeCtx)
			st = &clientStart{
				done:   make(chan struct{}),
				cancel: startCancel,
			}
			o.starting = st
			o.teardownWG.Add(1)
			go o.runStart(st, startCtx)
		}
		st.waiters++
		o.mu.Unlock()

		select {
		case <-st.done:
			o.mu.Lock()
			if st.err != nil {
				o.mu.Unlock()
				return nil, st.err
			}
			inst := st.inst
			if o.closed {
				var toClose *clientInstance
				if inst != nil {
					toClose = o.releaseStreamLocked(inst, false)
				}
				o.mu.Unlock()
				o.finishAsyncTeardown(toClose)
				return nil, net.ErrClosed
			}
			if inst == nil {
				o.mu.Unlock()
				continue
			}
			o.mu.Unlock()
			return inst, nil
		case <-ctx.Done():
			var toClose *clientInstance
			o.mu.Lock()
			if !st.finished {
				st.waiters--
			} else if st.inst != nil {
				toClose = o.releaseStreamLocked(st.inst, false)
			}
			o.mu.Unlock()
			o.finishAsyncTeardown(toClose)
			return nil, ctx.Err()
		case <-o.closeCtx.Done():
			var toClose *clientInstance
			o.mu.Lock()
			if !st.finished {
				st.waiters--
			} else if st.inst != nil {
				toClose = o.releaseStreamLocked(st.inst, false)
			}
			o.mu.Unlock()
			o.finishAsyncTeardown(toClose)
			return nil, net.ErrClosed
		}
	}
}

func (o *Outbound) runStart(st *clientStart, startCtx context.Context) {
	defer o.teardownWG.Done()
	defer st.cancel()

	resolveCtx, cancelResolve := context.WithTimeout(startCtx, o.connectTimeout)
	var servers, viaServers []*net.UDPAddr
	var err error
	if o.hasVia {
		viaServers, err = o.resolveEndpoints(resolveCtx, o.viaEndpoints)
	} else {
		servers, err = o.resolveEndpoints(resolveCtx, o.endpoints)
	}
	var also []netip.AddrPort
	if err == nil && len(o.alsoTargets) > 0 {
		also, err = o.resolveAlso(resolveCtx, o.alsoTargets)
	}
	cancelResolve()
	if err != nil {
		o.finishStartError(st, err)
		return
	}

	sessionCtx, sessionCancel := context.WithCancel(o.closeCtx)
	dialWire := o.newDialWire(sessionCtx)

	cfg := o.baseCfg
	if cfg.StreamRoom == nil && memory.Short() {
		cfg.StreamRoom = memory.Room
	}
	app := newNopPacketIO()

	var client *relay.Client
	if o.hasVia {
		hopCfg := o.hopCfg
		if hopCfg.StreamRoom == nil && memory.Short() {
			hopCfg.StreamRoom = memory.Room
		}
		hopCfg.Also = also
		hopCfg.DialWire = dialWire
		client = relay.NewCarriedClientVia(app, viaServers, hopCfg, cfg, o.keepalive)
	} else {
		cfg.Also = also
		cfg.DialWire = dialWire
		client = relay.NewPacketClient(app, servers, cfg, o.keepalive)
	}

	stopStartLink := context.AfterFunc(startCtx, sessionCancel)
	handshakeTimer := time.AfterFunc(o.connectTimeout, sessionCancel)
	err = client.Start(sessionCtx)
	timerStopped := handshakeTimer.Stop()
	linkStopped := stopStartLink()
	if err == nil {
		if !linkStopped {
			err = startCtx.Err()
			if err == nil {
				err = context.Canceled
			}
		} else if !timerStopped {
			err = context.DeadlineExceeded
		}
	}
	if err != nil {
		sessionCancel()
		client.Wait()
		_ = app.Close()
		o.finishStartError(st, fmt.Errorf("tsubasa handshake failed: %w", err))
		return
	}

	o.mu.Lock()
	if o.closed || o.starting != st {
		if o.starting == st {
			o.starting = nil
		}
		st.finished = true
		if o.closed {
			st.err = net.ErrClosed
		} else {
			st.err = context.Canceled
		}
		o.mu.Unlock()
		sessionCancel()
		client.Wait()
		_ = app.Close()
		close(st.done)
		return
	}
	if o.closeIdle && st.waiters == 0 {
		o.starting = nil
		st.finished = true
		st.err = context.Canceled
		o.mu.Unlock()
		sessionCancel()
		client.Wait()
		_ = app.Close()
		close(st.done)
		return
	}
	inst := &clientInstance{
		client:  client,
		ctx:     sessionCtx,
		cancel:  sessionCancel,
		app:     app,
		streams: st.waiters,
	}
	o.active = inst
	o.starting = nil
	st.inst = inst
	st.finished = true
	o.mu.Unlock()

	var target *net.UDPAddr
	if o.hasVia && len(viaServers) > 0 {
		target = viaServers[0]
	} else if len(servers) > 0 {
		target = servers[0]
	}
	o.logger.Info("tsubasa client connected to ", target)
	close(st.done)
}

func (o *Outbound) finishStartError(st *clientStart, err error) {
	o.mu.Lock()
	if o.starting == st {
		o.starting = nil
	}
	st.finished = true
	st.err = err
	o.mu.Unlock()
	close(st.done)
}

const maxResolvedIPsPerEndpoint = 4

func (o *Outbound) resolveEndpoints(ctx context.Context, endpoints []M.Socksaddr) ([]*net.UDPAddr, error) {
	resolved := make([]*net.UDPAddr, 0, len(endpoints))
	seen := make(map[netip.AddrPort]struct{}, len(endpoints))
	var firstErr error
	addAddr := func(ip netip.Addr, port uint16) {
		ip = ip.Unmap()
		ap := netip.AddrPortFrom(ip, port)
		if _, dup := seen[ap]; dup {
			return
		}
		seen[ap] = struct{}{}
		resolved = append(resolved, &net.UDPAddr{
			IP:   net.IP(ip.AsSlice()),
			Port: int(port),
			Zone: ip.Zone(),
		})
	}
	for _, ep := range endpoints {
		if ep.IsIP() {
			addAddr(ep.Addr, ep.Port)
			continue
		}
		if o.dnsRouter == nil {
			err := E.New("missing DNS router for tsubasa server ", ep.Fqdn)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		ips, err := o.dnsRouter.Lookup(ctx, ep.Fqdn, o.dnsOptions)
		if err != nil {
			err = E.Cause(err, "resolve tsubasa server ", ep.Fqdn)
			if firstErr == nil {
				firstErr = err
			}
			if o.logger != nil {
				o.logger.Warn(err)
			}
			continue
		}
		if len(ips) == 0 {
			err = E.New("no address resolved for tsubasa server ", ep.Fqdn)
			if firstErr == nil {
				firstErr = err
			}
			if o.logger != nil {
				o.logger.Warn(err)
			}
			continue
		}
		limit := min(len(ips), maxResolvedIPsPerEndpoint)
		for _, ip := range ips[:limit] {
			addAddr(ip, ep.Port)
		}
	}
	if len(resolved) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, E.New("no address resolved for tsubasa servers")
	}
	return resolved, nil
}

func (o *Outbound) resolveAlso(ctx context.Context, targets []alsoTarget) ([]netip.AddrPort, error) {
	result := make([]netip.AddrPort, 0, len(targets))
	for _, t := range targets {
		if t.addr.IsValid() {
			result = append(result, netip.AddrPortFrom(t.addr.Unmap(), t.port))
			continue
		}
		if o.dnsRouter == nil {
			if o.logger != nil {
				o.logger.Warn("missing DNS router for tsubasa also host ", t.host)
			}
			continue
		}
		ips, err := o.dnsRouter.Lookup(ctx, t.host, o.dnsOptions)
		if err != nil {
			if o.logger != nil {
				o.logger.Warn("resolve tsubasa also host ", t.host, ": ", err)
			}
			continue
		}
		for _, ip := range ips {
			result = append(result, netip.AddrPortFrom(ip.Unmap(), t.port))
		}
	}
	return result, nil
}

func (o *Outbound) allowNetwork(network string) bool {
	for _, n := range o.network {
		if n == network {
			return true
		}
	}
	return false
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
		keepSession := adapter.KeepSessionFromContext(ctx)
		inst, err := o.acquireClient(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := inst.client.OpenStream(destination.String())
		if errors.Is(err, relay.ErrNoStreams) {
			o.releaseStream(inst, false)
			return nil, E.Cause(err, "tsubasa server does not support streams")
		}
		if err != nil {
			o.releaseStream(inst, false)
			return nil, err
		}
		return newStreamConn(conn, destination, func() {
			o.releaseStream(inst, keepSession)
		}), nil
	case N.NetworkUDP:
		if !o.allowNetwork(N.NetworkUDP) {
			return nil, os.ErrInvalid
		}
		o.logger.InfoContext(ctx, "outbound packet connection to ", destination)
		keepSession := adapter.KeepSessionFromContext(ctx)
		inst, err := o.acquireClient(ctx)
		if err != nil {
			return nil, err
		}
		flow, err := inst.client.OpenUDP(destination.String())
		if errors.Is(err, relay.ErrNoStreams) {
			o.releaseStream(inst, false)
			return nil, E.Cause(err, "tsubasa server does not support UDP datagram streams")
		}
		if err != nil {
			o.releaseStream(inst, false)
			return nil, err
		}
		return newBoundDatagramConn(flow, destination, func() {
			o.releaseStream(inst, keepSession)
		}), nil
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
	o.logger.InfoContext(ctx, "outbound packet connection to ", destination)

	keepSession := adapter.KeepSessionFromContext(ctx)
	inst, err := o.acquireClient(ctx)
	if err != nil {
		return nil, err
	}
	if !inst.client.DatagramsAvailable() {
		o.releaseStream(inst, false)
		return nil, E.Cause(relay.ErrNoStreams, "tsubasa server does not support UDP datagram streams")
	}
	return newOutboundPacketConn(inst.client, o.udpTimeout, func() {
		o.releaseStream(inst, keepSession)
	}), nil
}

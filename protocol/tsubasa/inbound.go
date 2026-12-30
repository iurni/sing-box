package tsubasa

import (
	"context"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/third_party/tsubasa/memory"
	"github.com/sagernet/sing-box/third_party/tsubasa/relay"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
)

var _ adapter.Lifecycle = (*Inbound)(nil)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register(registry, C.TypeTsubasa, NewInbound)
}

type Inbound struct {
	inbound.Adapter
	ctx           context.Context
	router        adapter.Router
	logger        log.ContextLogger
	listener      *listener.Listener
	listenOptions option.ListenOptions
	listenPortEnd uint16
	udpTimeout    time.Duration
	cfg           relay.Config

	mu      sync.Mutex
	wire    relay.PacketWire
	ownWire bool
	server  *relay.Server
	cancel  context.CancelFunc
	done    chan struct{}
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.TsubasaInboundOptions) (adapter.Inbound, error) {
	if options.Password == "" && len(options.Users) == 0 {
		return nil, E.New("tsubasa inbound requires password or users")
	}
	if options.ListenPortEnd != 0 {
		if options.ListenPort == 0 {
			return nil, E.New("listen_port must be set when listen_port_end is specified")
		}
		if options.ListenPortEnd < options.ListenPort {
			return nil, E.New("listen_port_end must be greater than or equal to listen_port")
		}
	}
	udpTimeout := time.Duration(options.UDPTimeout)
	if udpTimeout < 0 {
		return nil, E.New("udp_timeout must not be negative")
	}
	if udpTimeout == 0 {
		udpTimeout = C.UDPTimeout
	}

	cfg, err := buildCommonRelayConfig(commonConfigParams{
		transport:        options.Transport,
		obfs:             options.Obfs,
		obfsPrefix:       options.ObfsPrefix,
		lookTarget:       options.LookTarget,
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
	cfg.Workers = options.Workers
	cfg.Idle = time.Duration(options.IdleTimeout)
	cfg.Streams = true

	if err := deriveInboundKeys(&cfg, options.Password, options.Users); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, E.Cause(err, "invalid tsubasa inbound config")
	}

	useRelayWire := cfg.Transport != "udp" || options.ListenPortEnd != 0 || options.Workers > 1
	if useRelayWire {
		if options.ListenPort == 0 {
			return nil, E.New("listen_port must be set for transport=", cfg.Transport, ", port ranges, or workers > 1")
		}
		if options.BindInterface != "" || options.RoutingMark != 0 || options.NetNs != "" {
			return nil, E.New("tsubasa inbound bind_interface, routing_mark, and netns require single-port udp with workers <= 1")
		}
	}

	return &Inbound{
		Adapter:       inbound.NewAdapter(C.TypeTsubasa, tag),
		ctx:           ctx,
		router:        router,
		logger:        logger,
		listenOptions: options.ListenOptions,
		listenPortEnd: options.ListenPortEnd,
		udpTimeout:    udpTimeout,
		cfg:           cfg,
		listener: listener.New(listener.Options{
			Context: ctx,
			Logger:  logger,
			Listen:  options.ListenOptions,
		}),
	}, nil
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.server != nil {
		return E.New("tsubasa server is already started")
	}

	var (
		wire    relay.PacketWire
		ownWire bool
		err     error
	)
	useRelayWire := h.cfg.Transport != "udp" || h.listenPortEnd != 0 || h.cfg.Workers > 1
	if !useRelayWire {
		packetConn, listenErr := h.listener.ListenUDP()
		if listenErr != nil {
			return listenErr
		}
		udpConn, ok := packetConn.(*net.UDPConn)
		if !ok {
			_ = h.listener.Close()
			return E.New("unexpected UDP listener type: ", packetConn)
		}
		relay.PrepareUDPConn(udpConn)
		wire = udpConn
	} else {
		listenAddr := formatInboundListenAddr(h.listenOptions.Listen, h.listenOptions.ListenPort, h.listenPortEnd)
		wire, err = relay.ListenWire(listenAddr, h.cfg.Transport, h.cfg.Workers > 1)
		if err != nil {
			return E.Cause(err, "listen tsubasa wire on ", listenAddr)
		}
		ownWire = true
	}

	cfg := h.cfg
	if cfg.StreamRoom == nil && memory.Short() {
		cfg.StreamRoom = memory.Room
	}
	cfg.OnTCPStream = h.handleTCPStream
	cfg.OnUDPStream = h.handleUDPStream

	runCtx, cancel := context.WithCancel(context.Background())
	server := relay.NewStreamServer(wire, cfg)
	done := make(chan struct{})

	h.wire = wire
	h.ownWire = ownWire
	h.server = server
	h.cancel = cancel
	h.done = done

	scope.Add(h.Close)

	go func() {
		defer close(done)
		if runErr := server.Run(runCtx); runErr != nil && runCtx.Err() == nil {
			h.logger.Error("tsubasa server stopped with error: ", runErr)
		}
	}()

	h.logger.Info("tsubasa server started at ", wire.LocalAddr())
	return nil
}

func (h *Inbound) Close() error {
	h.mu.Lock()
	cancel := h.cancel
	wire := h.wire
	ownWire := h.ownWire
	done := h.done
	h.cancel = nil
	h.wire = nil
	h.server = nil
	h.done = nil
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	var err error
	if ownWire && wire != nil {
		err = wire.Close()
	} else if wire != nil {
		err = h.listener.Close()
	}
	return err
}

// LocalAddr returns the active listening address once started, or nil if stopped.
func (h *Inbound) LocalAddr() net.Addr {
	h.mu.Lock()
	wire := h.wire
	h.mu.Unlock()
	if wire == nil {
		return nil
	}
	return wire.LocalAddr()
}

func (h *Inbound) handleTCPStream(_ context.Context, conn net.Conn, peer netip.AddrPort, user, target string) {
	ctx := log.ContextWithNewID(h.ctx)
	destination := M.ParseSocksaddr(target).Unwrap()
	if !destination.IsValid() {
		_ = conn.Close()
		h.logger.DebugContext(ctx, "invalid tsubasa TCP target: ", target)
		return
	}
	metadata := h.buildMetadata(peer, user, destination)
	if metadata.User != "" {
		h.logger.InfoContext(ctx, "[", metadata.User, "] inbound connection from ", metadata.Source, " to ", metadata.Destination)
	} else {
		h.logger.InfoContext(ctx, "inbound connection from ", metadata.Source, " to ", metadata.Destination)
	}
	h.router.RouteConnectionEx(ctx, newStreamConn(conn, metadata.Source, nil), metadata, nil)
}

func (h *Inbound) handleUDPStream(_ context.Context, flow relay.DatagramFlow, peer netip.AddrPort, user, target string) {
	ctx := log.ContextWithNewID(h.ctx)
	destination := M.ParseSocksaddr(target).Unwrap()
	if !destination.IsValid() {
		_ = flow.Close()
		h.logger.DebugContext(ctx, "invalid tsubasa UDP target: ", target)
		return
	}
	metadata := h.buildMetadata(peer, user, destination)
	metadata.UDPTimeout = h.udpTimeout
	if metadata.User != "" {
		h.logger.InfoContext(ctx, "[", metadata.User, "] inbound packet connection from ", metadata.Source, " to ", metadata.Destination)
	} else {
		h.logger.InfoContext(ctx, "inbound packet connection from ", metadata.Source, " to ", metadata.Destination)
	}
	h.router.RoutePacketConnectionEx(ctx, newInboundPacketConn(flow, destination), metadata, nil)
}

func (h *Inbound) buildMetadata(peer netip.AddrPort, user string, destination M.Socksaddr) adapter.InboundContext {
	var metadata adapter.InboundContext
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listenOptions.Detour
	if addr := h.LocalAddr(); addr != nil {
		//nolint:staticcheck
		metadata.OriginDestination = M.SocksaddrFromNet(addr).Unwrap()
	}
	if peer.IsValid() {
		metadata.Source = M.SocksaddrFromNetIP(peer).Unwrap()
	}
	metadata.Destination = destination
	metadata.User = user
	return metadata
}

func formatInboundListenAddr(listen *badoption.Addr, port, portEnd uint16) string {
	addr := listen.Build(netip.AddrFrom4([4]byte{127, 0, 0, 1})).Unmap()
	portSpec := strconv.Itoa(int(port))
	if portEnd > port {
		portSpec += "-" + strconv.Itoa(int(portEnd))
	}
	return net.JoinHostPort(addr.String(), portSpec)
}

func deriveInboundKeys(cfg *relay.Config, sharedPassword string, users []option.TsubasaUser) error {
	for i, u := range users {
		if u.Name == "" {
			return E.New("tsubasa inbound user[", i, "] name is empty")
		}
		if u.Password == "" {
			return E.Cause(E.New("password is empty"), "tsubasa inbound user ", u.Name)
		}
	}

	type keyJob struct {
		password string
		dest     *[]byte
	}
	var jobs []keyJob
	if sharedPassword != "" {
		jobs = append(jobs, keyJob{password: sharedPassword, dest: &cfg.PSK})
	}
	if len(users) > 0 {
		cfg.Peers = make([]relay.Peer, len(users))
		for i, u := range users {
			cfg.Peers[i] = relay.Peer{
				Name:        u.Name,
				StreamsOnly: true,
			}
			jobs = append(jobs, keyJob{password: u.Password, dest: &cfg.Peers[i].PSK})
		}
	}

	if len(jobs) <= 1 {
		for _, job := range jobs {
			psk, err := derivePSK(job.password)
			if err != nil {
				return err
			}
			*job.dest = psk
		}
		return nil
	}

	workers := min(len(jobs), max(runtime.GOMAXPROCS(0), 1))
	ch := make(chan int, len(jobs))
	for i := range jobs {
		ch <- i
	}
	close(ch)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for idx := range ch {
				psk, _ := derivePSK(jobs[idx].password)
				*jobs[idx].dest = psk
			}
		}()
	}
	wg.Wait()
	return nil
}

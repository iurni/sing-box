package tsubasa

import (
	"fmt"
	stdlog "log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/third_party/tsubasa/crypto"
	"github.com/sagernet/sing-box/third_party/tsubasa/memory"
	"github.com/sagernet/sing-box/third_party/tsubasa/relay"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	defaultMTU                    = 1452
	defaultKeepalive              = 15 * time.Second
	defaultConnectTimeout         = 15 * time.Second
	defaultUDPTimeout             = 2 * time.Minute
	defaultFECResidual            = 0.001
	maxUDPTargets                 = 256
	udpRecvQueueSize              = 256
	mobileDefaultConnWindow       = 4 * 1024 * 1024
	mobileDefaultStreamWindow     = 2 * 1024 * 1024
	mobileDefaultStreamSendBuffer = 2 * 1024 * 1024
)

type logBridge struct {
	logger log.ContextLogger
}

func (b logBridge) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if msg != "" && b.logger != nil {
		b.logger.Debug(msg)
	}
	return len(p), nil
}

func newRelayLogger(logger log.ContextLogger) *stdlog.Logger {
	if logger == nil {
		return nil
	}
	return stdlog.New(logBridge{logger: logger}, "", 0)
}

func buildFECConfig(opts *option.TsubasaFECOptions) relay.FECConfig {
	enabled := true
	harq := true
	var cfg relay.FECConfig
	if opts != nil {
		if opts.Enabled != nil {
			enabled = *opts.Enabled
		}
		if opts.HARQ != nil {
			harq = *opts.HARQ
		}
		cfg.MaxGen = opts.MaxGen
		cfg.MinRedundancy = opts.MinRedundancy
		cfg.MaxRedundancy = opts.MaxRedundancy
		cfg.ResidualTarget = opts.ResidualTarget
	}
	cfg.Enabled = enabled
	if enabled {
		cfg.HARQ = harq
		if cfg.ResidualTarget == 0 {
			cfg.ResidualTarget = defaultFECResidual
		}
	}
	return cfg
}

type commonConfigParams struct {
	transport        string
	obfs             bool
	obfsPrefix       string
	look             string
	lookName         string
	twoKeys          bool
	lookTarget       string
	mtu              int
	window           string
	policy           string
	fec              *option.TsubasaFECOptions
	cc               bool
	maxRate          string
	noTailRepair     bool
	streamWindow     uint64
	connWindow       uint64
	streamSendBuffer int
	reorder          *bool
	reorderHold      time.Duration
	reorderDepth     int
	logger           log.ContextLogger
}

func applyDefaultWindows(connWindow, streamWindow uint64, streamSendBuffer int, isMobile bool) (uint64, uint64, int) {
	if !isMobile {
		return connWindow, streamWindow, streamSendBuffer
	}
	if connWindow == 0 {
		connWindow = mobileDefaultConnWindow
	}
	if streamWindow == 0 {
		streamWindow = mobileDefaultStreamWindow
		if streamWindow > connWindow {
			streamWindow = connWindow
		}
	}
	if streamSendBuffer == 0 {
		streamSendBuffer = mobileDefaultStreamSendBuffer
	}
	return connWindow, streamWindow, streamSendBuffer
}

func defaultStreamRoom(short bool) func() (uint64, bool) {
	if !short {
		return nil
	}
	return memory.Room
}

func parseServerPorts(ports []uint16) ([]uint16, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	seen := make(map[uint16]struct{}, len(ports))
	out := make([]uint16, 0, len(ports))
	for _, port := range ports {
		if port == 0 {
			return nil, E.New("server port must be between 1 and 65535")
		}
		if _, dup := seen[port]; dup {
			continue
		}
		seen[port] = struct{}{}
		out = append(out, port)
	}
	return out, nil
}

func buildCommonRelayConfig(p commonConfigParams) (relay.Config, error) {
	transport := strings.ToLower(strings.TrimSpace(p.transport))
	if transport == "" {
		transport = "udp"
	}
	mtu := p.mtu
	if mtu < 0 {
		return relay.Config{}, E.New("mtu must not be negative")
	}
	if mtu == 0 {
		mtu = defaultMTU
	}
	winStr := strings.TrimSpace(p.window)
	if winStr == "" {
		winStr = "0-0"
	}
	win, err := relay.ParseWindowIPTotal(winStr)
	if err != nil {
		return relay.Config{}, E.Cause(err, "invalid window")
	}
	polStr := strings.ToLower(strings.TrimSpace(p.policy))
	if polStr == "" {
		polStr = "auto"
	}
	pol, err := relay.ParsePolicy(polStr)
	if err != nil {
		return relay.Config{}, E.Cause(err, "invalid policy")
	}
	maxRate, err := relay.ParseRate(p.maxRate)
	if err != nil {
		return relay.Config{}, E.Cause(err, "invalid max_rate")
	}
	reorder := true
	if p.reorder != nil {
		reorder = *p.reorder
	}
	if p.streamSendBuffer < 0 {
		return relay.Config{}, E.New("stream_send_buffer must not be negative")
	}
	connWindow, streamWindow, streamSendBuffer := applyDefaultWindows(
		p.connWindow,
		p.streamWindow,
		p.streamSendBuffer,
		C.IsAndroid || C.IsIos,
	)
	cfg := relay.Config{
		Win:              win,
		MaxWire:          mtu,
		Policy:           pol,
		FEC:              buildFECConfig(p.fec),
		CC:               p.cc,
		Measure:          p.cc,
		Obfs:             p.obfs,
		ObfsPrefix:       strings.ToLower(strings.TrimSpace(p.obfsPrefix)),
		Look:             strings.ToLower(strings.TrimSpace(p.look)),
		LookName:         strings.TrimSpace(p.lookName),
		TwoKeys:          p.twoKeys,
		LookTarget:       strings.TrimSpace(p.lookTarget),
		Transport:        transport,
		Reorder:          reorder,
		ReorderHold:      p.reorderHold,
		ReorderDepth:     p.reorderDepth,
		NoTailRepair:     p.noTailRepair,
		StreamWindow:     streamWindow,
		ConnWindow:       connWindow,
		StreamSendBuffer: streamSendBuffer,
		StreamRoom:       defaultStreamRoom(memory.Short()),
		MaxRate:          maxRate,
		Logger:           newRelayLogger(p.logger),
	}
	return cfg, nil
}

func derivePSK(password string) ([]byte, error) {
	if password == "" {
		return nil, E.New("password is empty")
	}
	return crypto.DerivePSK(password), nil
}

func parseServerEndpoints(server string, serverPort uint16, extra []string) ([]M.Socksaddr, error) {
	var endpoints []M.Socksaddr
	server = strings.TrimSpace(server)
	if server != "" {
		if serverPort == 0 {
			return nil, E.New("server_port must be set when server is specified")
		}
		addr := M.ParseSocksaddrHostPort(server, serverPort)
		if !addr.IsValid() {
			return nil, E.New("invalid server address: ", server)
		}
		endpoints = append(endpoints, addr)
	} else if serverPort != 0 {
		return nil, E.New("server must be set when server_port is specified")
	}
	for _, raw := range extra {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		addr := M.ParseSocksaddr(raw)
		if !addr.IsValid() || addr.Port == 0 {
			return nil, E.New("invalid server entry ", strconv.Quote(raw), ": expected host:port")
		}
		endpoints = append(endpoints, addr)
	}
	if len(endpoints) == 0 {
		return nil, E.New("server/server_port or servers must be set")
	}
	return endpoints, nil
}

type alsoTarget struct {
	host string
	addr netip.Addr
	port uint16
}

func parseAlsoTargets(entries []string) ([]alsoTarget, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	result := make([]alsoTarget, 0, len(entries))
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if ip, err := netip.ParseAddr(strings.Trim(raw, "[]")); err == nil {
			result = append(result, alsoTarget{addr: ip.Unmap()})
			continue
		}
		host, portStr, err := net.SplitHostPort(raw)
		if err != nil {
			if M.IsDomainName(raw) {
				result = append(result, alsoTarget{host: raw})
				continue
			}
			return nil, fmt.Errorf("invalid also entry %q: %w", raw, err)
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum < 0 || portNum > 0xFFFF {
			return nil, fmt.Errorf("invalid also port in %q", raw)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			result = append(result, alsoTarget{addr: ip.Unmap(), port: uint16(portNum)})
			continue
		}
		if !M.IsDomainName(host) {
			return nil, fmt.Errorf("invalid also host in %q", raw)
		}
		result = append(result, alsoTarget{host: host, port: uint16(portNum)})
	}
	return result, nil
}

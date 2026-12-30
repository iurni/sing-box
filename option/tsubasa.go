package option

import "github.com/sagernet/sing/common/json/badoption"

type TsubasaFECOptions struct {
	Enabled        *bool   `json:"enabled,omitempty"`
	MaxGen         int     `json:"max_gen,omitempty"`
	MinRedundancy  int     `json:"min_redundancy,omitempty"`
	MaxRedundancy  int     `json:"max_redundancy,omitempty"`
	ResidualTarget float64 `json:"residual_target,omitempty"`
	HARQ           *bool   `json:"harq,omitempty"`
}

type TsubasaViaOptions struct {
	Password    string                     `json:"password,omitempty"`
	Servers     badoption.Listable[string] `json:"servers,omitempty"`
	ServerPorts badoption.Listable[uint16] `json:"server_ports,omitempty"`
	Transport   string                     `json:"transport,omitempty" enum:"udp,faketcp,auto"`
	Obfs        bool                       `json:"obfs,omitempty"`
	ObfsPrefix  string                     `json:"obfs_prefix,omitempty" enum:"none,tls"`
	Look        string                     `json:"look,omitempty" enum:"quic,tls"`
	LookName    string                     `json:"look_name,omitempty"`
	TwoKeys     bool                       `json:"two_keys,omitempty"`
	NoRenew     bool                       `json:"no_renew,omitempty"`
}

type TsubasaOutboundOptions struct {
	DialerOptions
	ServerOptions
	Servers          badoption.Listable[string] `json:"servers,omitempty"`
	ServerPorts      badoption.Listable[uint16] `json:"server_ports,omitempty"`
	Password         string                     `json:"password,omitempty"`
	Network          NetworkList                `json:"network,omitempty"`
	Transport        string                     `json:"transport,omitempty" enum:"udp,faketcp,auto"`
	Obfs             bool                       `json:"obfs,omitempty"`
	ObfsPrefix       string                     `json:"obfs_prefix,omitempty" enum:"none,tls"`
	Look             string                     `json:"look,omitempty" enum:"quic,tls"`
	LookName         string                     `json:"look_name,omitempty"`
	TwoKeys          bool                       `json:"two_keys,omitempty"`
	NoRenew          bool                       `json:"no_renew,omitempty"`
	Also             badoption.Listable[string] `json:"also,omitempty"`
	Via              *TsubasaViaOptions         `json:"via,omitempty"`
	Paths            int                        `json:"paths,omitempty"`
	MTU              int                        `json:"mtu,omitempty"`
	Window           string                     `json:"window,omitempty"`
	Policy           string                     `json:"policy,omitempty" enum:"auto,padup,split"`
	Calibrate        bool                       `json:"calibrate,omitempty"`
	FEC              *TsubasaFECOptions         `json:"fec,omitempty"`
	CC               bool                       `json:"cc,omitempty"`
	MaxRate          string                     `json:"max_rate,omitempty"`
	NoTailRepair     bool                       `json:"no_tail_repair,omitempty"`
	StreamWindow     uint64                     `json:"stream_window,omitempty"`
	ConnWindow       uint64                     `json:"conn_window,omitempty"`
	StreamSendBuffer int                        `json:"stream_send_buffer,omitempty"`
	Reorder          *bool                      `json:"reorder,omitempty"`
	ReorderHold      badoption.Duration         `json:"reorder_hold,omitempty"`
	ReorderDepth     int                        `json:"reorder_depth,omitempty"`
	Keepalive        badoption.Duration         `json:"keepalive,omitempty"`
	Hop              badoption.Duration         `json:"hop,omitempty"`
	UDPTimeout       badoption.Duration         `json:"udp_timeout,omitempty"`
}

type TsubasaInboundOptions struct {
	ListenOptions
	ListenPortEnd    uint16             `json:"listen_port_end,omitempty"`
	Password         string             `json:"password,omitempty"`
	Users            []TsubasaUser      `json:"users,omitempty"`
	Transport        string             `json:"transport,omitempty" enum:"udp,faketcp,auto"`
	Obfs             bool               `json:"obfs,omitempty"`
	ObfsPrefix       string             `json:"obfs_prefix,omitempty" enum:"none,tls"`
	LookTarget       string             `json:"look_target,omitempty"`
	MTU              int                `json:"mtu,omitempty"`
	Window           string             `json:"window,omitempty"`
	Policy           string             `json:"policy,omitempty" enum:"auto,padup,split"`
	FEC              *TsubasaFECOptions `json:"fec,omitempty"`
	CC               bool               `json:"cc,omitempty"`
	MaxRate          string             `json:"max_rate,omitempty"`
	NoTailRepair     bool               `json:"no_tail_repair,omitempty"`
	StreamWindow     uint64             `json:"stream_window,omitempty"`
	ConnWindow       uint64             `json:"conn_window,omitempty"`
	StreamSendBuffer int                `json:"stream_send_buffer,omitempty"`
	Reorder          *bool              `json:"reorder,omitempty"`
	ReorderHold      badoption.Duration `json:"reorder_hold,omitempty"`
	ReorderDepth     int                `json:"reorder_depth,omitempty"`
	Workers          int                `json:"workers,omitempty"`
	IdleTimeout      badoption.Duration `json:"idle_timeout,omitempty"`
}

type TsubasaUser struct {
	Name     string `json:"name,omitempty"`
	Password string `json:"password,omitempty"`
}

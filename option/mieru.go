package option

import "github.com/sagernet/sing/common/json/badoption"

type MieruOutboundOptions struct {
	DialerOptions
	ServerOptions
	ServerPortRanges badoption.Listable[string] `json:"server_ports,omitempty"`
	Network          NetworkList                `json:"network,omitempty"`
	Transport        string                     `json:"transport,omitempty" enum:"TCP,UDP"`
	UserName         string                     `json:"username,omitempty"`
	Password         string                     `json:"password,omitempty"`
	Multiplexing     string                     `json:"multiplexing,omitempty" enum:"MULTIPLEXING_DEFAULT,MULTIPLEXING_OFF,MULTIPLEXING_LOW,MULTIPLEXING_MIDDLE,MULTIPLEXING_HIGH"`
	HandshakeMode    string                     `json:"handshake_mode,omitempty" enum:"HANDSHAKE_DEFAULT,HANDSHAKE_STANDARD,HANDSHAKE_NO_WAIT"`
	MTU              int                        `json:"mtu,omitempty"`
	TrafficPattern   string                     `json:"traffic_pattern,omitempty"`
}

type MieruInboundOptions struct {
	ListenOptions
	ListenPortRanges    badoption.Listable[string] `json:"listen_ports,omitempty"`
	Users               []MieruUser                `json:"users,omitempty"`
	Transport           string                     `json:"transport,omitempty" enum:"TCP,UDP"`
	MTU                 int                        `json:"mtu,omitempty"`
	TrafficPattern      string                     `json:"traffic_pattern,omitempty"`
	TCPIdleTimeout      badoption.Duration         `json:"tcp_idle_timeout,omitempty"`
	UserHintIsMandatory bool                       `json:"user_hint_is_mandatory,omitempty" schema:"omit"`
}

type MieruUser struct {
	Name     string `json:"name,omitempty"`
	Password string `json:"password,omitempty"`
}

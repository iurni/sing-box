---
icon: material/new-box
---

### Structure

```json
{
  "type": "tsubasa",
  "tag": "tsubasa-out",

  "server": "example.com",
  "server_port": 15300,
  "servers": [
    "backup.example.com:15300"
  ],
  "server_ports": [
    443,
    8443
  ],
  "password": "your-secret-password",
  "network": "tcp",
  "transport": "udp",
  "obfs": false,
  "obfs_prefix": "none",
  "look": "quic",
  "look_name": "www.example.com,cdn.example.com",
  "two_keys": false,
  "no_renew": false,
  "also": [
    "[2001:db8::1]"
  ],
  "via": {
    "password": "relay-hop-password",
    "servers": [
      "relay.example.com:15300"
    ],
    "server_ports": [
      443,
      8443
    ],
    "transport": "udp",
    "obfs": true,
    "obfs_prefix": "none",
    "look": "",
    "look_name": "",
    "two_keys": false,
    "no_renew": false
  },
  "paths": 2,
  "mtu": 1452,
  "window": "0-0",
  "policy": "auto",
  "calibrate": false,
  "fec": {
    "enabled": true,
    "max_gen": 0,
    "min_redundancy": 0,
    "max_redundancy": 0,
    "residual_target": 0.001,
    "harq": true
  },
  "cc": false,
  "max_rate": "200M",
  "no_tail_repair": false,
  "stream_window": 0,
  "conn_window": 0,
  "stream_send_buffer": 0,
  "reorder": true,
  "reorder_hold": "40ms",
  "reorder_depth": 256,
  "keepalive": "15s",
  "hop": "15m",
  "udp_timeout": "2m",

  ... // Dial Fields (detour requires transport="udp"; connect_timeout defaults to 15s)
}
```

### Fields

#### server / server_port / servers

==At least one endpoint required unless `via.servers` is set==

Primary server host and port; additional failover servers can be listed in `servers` (`host:port`). Domain names are resolved via sing-box's DNS router (`domain_resolver` or default resolver). May be omitted when `via.servers` is specified.

#### server_ports

Optional list of server UDP ports (e.g. `[443, 8443]`). When set, UDP flows connect only to these ports and no others (fake-TCP still uses the configured endpoint port). Duplicate ports are deduplicated and port `0` is rejected.

#### password

==Required==

Pre-shared password (PSK) matching the server.

#### network

Enabled network protocols: `tcp` or `udp`. When omitted, both TCP and UDP are enabled.

#### transport

Underlying transport mode: `udp` (default), `faketcp`, or `auto`.

- `udp` works on all platforms (Linux / Windows / macOS / Android) without privileged drivers and supports sing-box native `detour` (forwarding over any UDP-capable outbound such as SOCKS5, Shadowsocks, VLESS, or WireGuard).
- `faketcp` / `auto` requires `root` on Linux, Administrator privileges plus `WinDivert.dll` / `WinDivert64.sys` on Windows, is unsupported on unrooted Android, and cannot be combined with `detour`.

#### obfs / obfs_prefix

Enable PSK wire obfuscation (`obfs: true`). `obfs_prefix` accepts `none` or `tls`; mutually exclusive with `look`.

#### look / look_name / two_keys / no_renew

Browser handshake disguise: `look` accepts `quic` (HTTP/3 handshake and short headers over UDP) or `tls` (`faketcp` only); `look_name` sets the spoofed SNI and accepts multiple comma-separated domains (e.g., `"a.example.com,b.example.com"`; optional — when omitted, tsubasa automatically selects from its built-in site pool and rotates away from blocked SNIs); `two_keys` enables dual-key browser ClientHello; `no_renew` disables automatic flow renewal when a flow is cut short (opens a fresh session instead). `look` is mutually exclusive with `obfs`.

#### also

Additional path addresses (`IP`, `[IPv6]`, bare domain name, or `host:port`) used together with `paths` for multipath probing.

#### via

Forward the end-to-end session through a `tsubasa-middle` relay chain. To chain over an ordinary sing-box proxy outbound instead, use the standard `detour` field (`transport: "udp"`).

- `password`: Relay hop pre-shared password (required).
- `servers`: Relay server endpoints (`host:port`); falls back to main `server`/`servers` if empty. When `via.servers` is set, top-level `server`/`server_port`/`servers` may be omitted and are not resolved.
- `server_ports`: Optional relay hop UDP port restriction list (overrides top-level `server_ports` when non-empty).
- `transport`: Relay underlying transport (`udp` / `faketcp` / `auto`); must be `udp` when `detour` is used.
- `obfs` / `obfs_prefix` / `look` / `look_name` / `two_keys` / `no_renew`: Relay hop obfuscation/disguise options (`via.look_name` is optional when `via.look` is set and supports comma-separated domains; `via.look` is mutually exclusive with `via.obfs`).

#### paths

Number of concurrent client paths (source ports) opened to the server (default `1`).

#### mtu / window / policy / calibrate

Path MTU (default `1452`), blocked packet-length window `window` (e.g., `"500-700"`, default `"0-0"` disabled), evasion policy `policy` (`auto` / `padup` / `split`), and automatic calibration switch `calibrate`.

#### fec

Forward Error Correction settings, enabled by default (`enabled: true`, `harq: true`, `residual_target: 0.001`); also supports `max_gen`, `min_redundancy`, and `max_redundancy` (`0` uses default).

#### cc / max_rate / no_tail_repair

- `cc`: Enable congestion control and link measurement (default `false`).
- `max_rate`: Stream rate limit as a bitrate string (e.g., `"100M"`, `"1G"`).
- `no_tail_repair`: Disable tail-packet fast repair (default `false`).

#### stream_window / conn_window / stream_send_buffer

Optional flow-control window and send-buffer byte limits (`0` uses default; Android/iOS automatically tighten defaults to `conn_window=4 MiB`, `stream_window=2 MiB`, `stream_send_buffer=2 MiB` to stay within VPN memory limits). In memory-constrained mobile environments (`memory.Short()` / Go memory limit < 128 MiB), `StreamRoom` anti-OOM backpressure and zero-copy gap handoff are also enabled automatically.

#### reorder / reorder_hold / reorder_depth

Packet reordering buffer settings: `reorder` defaults to `true`, `reorder_hold` sets the hold duration (e.g., `"40ms"`, `0` uses default), and `reorder_depth` sets the buffer depth (`0` uses default).

#### keepalive / hop / udp_timeout

- `keepalive`: Heartbeat interval (default `15s`).
- `hop`: Session/port rotation interval (e.g., `"15m"`). When `look` is unset, `0` disables hopping; when `look` is set (`quic` / `tls`), `0` defaults to `15m` and a negative duration (e.g., `"-1s"`) disables hopping.
- `udp_timeout`: Idle UDP flow timeout (default `2m`).
- Standard dial field `connect_timeout` defaults to `15s` in `tsubasa` outbound (bounds initial session establishment).

#### Server compatibility

This outbound uses `tsubasa` stream mode (TCP `OpenStream` + UDP `OpenUDP`) and interoperates with this repository's `tsubasa` inbound or upstream `tsubasa-tun -mode server -streams` (use matching `-fec` settings on both sides).

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.91`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

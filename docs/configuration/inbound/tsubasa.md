---
icon: material/new-box
---

### Structure

```json
{
  "type": "tsubasa",
  "tag": "tsubasa-in",

  "listen": "::",
  "listen_port": 15300,
  "listen_port_end": 15307,
  "password": "shared-secret-password",
  "users": [
    {
      "name": "alice",
      "password": "alice-secret-password"
    }
  ],
  "transport": "udp",
  "obfs": false,
  "obfs_prefix": "none",
  "look_target": "www.example.com:443",
  "mtu": 1452,
  "window": "0-0",
  "policy": "auto",
  "fec": {
    "enabled": true,
    "max_gen": 0,
    "min_redundancy": 0,
    "max_redundancy": 0,
    "residual_target": 0.001,
    "harq": true
  },
  "cc": false,
  "max_rate": "500M",
  "no_tail_repair": false,
  "stream_window": 0,
  "conn_window": 0,
  "stream_send_buffer": 0,
  "reorder": true,
  "reorder_hold": "40ms",
  "reorder_depth": 256,
  "workers": 2,
  "idle_timeout": "2m",

  ... // Listen Fields
}
```

### Fields

#### listen / listen_port / listen_port_end

Listen address and port. Setting `listen_port_end` (must be `>= listen_port`) enables multi-port listening (`PortSet`) for client multipath and automatic port hopping.

- `listen_port` must be non-zero whenever `transport` is not `udp`, `listen_port_end` is set, or `workers > 1`.
- Standard listen fields `bind_interface`, `routing_mark`, and `netns` require single-port `transport: "udp"` with `workers <= 1`.

#### password / users

==At least one required==

- `password`: Shared pre-shared key (PSK).
- `users`: Multi-user credential list (up to 64 entries), each with `name` and `password`. Matched sessions automatically populate `metadata.User` for routing.

#### transport

Underlying transport mode: `udp` (default), `faketcp`, or `auto`.

#### obfs / obfs_prefix

Enable PSK wire obfuscation (`obfs: true`). `obfs_prefix` accepts `none` or `tls` and must match the client configuration.

#### look_target

Fallback target (`host:port`) when receiving unauthenticated probe traffic (for clients using `look: "quic"` / `"tls"`). When omitted, probes are forwarded to port 443 of the client SNI.

#### mtu / window / policy

Path MTU (default `1452`), blocked packet-length window `window` (e.g., `"500-700"`, default `"0-0"` disabled), and evasion policy `policy` (`auto` / `padup` / `split`).

#### fec

Forward Error Correction settings, enabled by default:

- `enabled`: Enable FEC (default `true`).
- `max_gen`: Maximum packets per generation (`0` uses default).
- `min_redundancy` / `max_redundancy`: Minimum/maximum redundancy parameters (`0` uses default).
- `residual_target`: Target residual packet loss rate (default `0.001`).
- `harq`: Enable HARQ feedback repair (default `true`).

#### cc / max_rate / no_tail_repair

- `cc`: Enable congestion control and link measurement (default `false`).
- `max_rate`: Server stream rate limit as a bitrate string (e.g., `"500M"`).
- `no_tail_repair`: Disable tail-packet fast repair (default `false`).

#### stream_window / conn_window / stream_send_buffer

Optional flow-control window and send-buffer byte limits (`0` uses default; Android/iOS automatically tighten defaults to `conn_window=4 MiB`, `stream_window=2 MiB`, `stream_send_buffer=2 MiB`).

#### reorder / reorder_hold / reorder_depth

Packet reordering buffer settings: `reorder` defaults to `true`, `reorder_hold` sets the hold duration (e.g., `"40ms"`, `0` uses default), and `reorder_depth` sets the buffer depth (`0` uses default).

#### workers

Number of parallel `SO_REUSEPORT` receive workers on Linux (default `1`; values `> 1` cannot be combined with `bind_interface`, `routing_mark`, or `netns`).

#### idle_timeout

Idle session cleanup timeout (default `2m`). UDP destination mapping timeout follows standard listen field `udp_timeout` (default `5m`).

#### Client compatibility

This inbound operates as a TUN-less stream server (no `CAP_NET_ADMIN` / root required for UDP) and interoperates with this repository's `tsubasa` outbound as well as the official [AFK-in-RL/yamabiko](https://github.com/AFK-in-RL/yamabiko) client.

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.91`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

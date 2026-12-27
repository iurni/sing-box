---
icon: material/new-box
---

### 结构

```json
{
  "type": "tsubasa",
  "tag": "tsubasa-out",

  "server": "example.com",
  "server_port": 15300,
  "servers": [
    "backup.example.com:15300"
  ],
  "password": "your-secret-password",
  "network": "tcp",
  "transport": "udp",
  "obfs": false,
  "obfs_prefix": "none",
  "look": "quic",
  "look_name": "www.example.com",
  "two_keys": false,
  "also": [
    "[2001:db8::1]"
  ],
  "via": {
    "password": "relay-hop-password",
    "servers": [
      "relay.example.com:15300"
    ],
    "transport": "udp",
    "obfs": true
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

  ... // 标准拨号字段（含 detour；detour 仅支持 transport="udp"）
}
```

### 字段

#### server / server_port / servers

==必填至少一组==

服务器地址与端口；可通过 `servers` 追加备用节点（格式 `host:port`）。域名均通过 sing-box 的 DNS（`domain_resolver` 或默认解析器）解析。

#### password

==必填==

与服务端一致的预共享密码（PSK）。

#### transport

底层传输模式：`udp`（默认）、`faketcp` 或 `auto`。

- `udp` 支持全平台（Linux / Windows / macOS / Android），无需特权驱动，且支持 sing-box 原生 `detour`（可经 SOCKS5 / Shadowsocks / VLESS / WireGuard 等支持 UDP 的出站前置转发）。
- `faketcp` / `auto` 在 Linux 需要 `root` 权限，Windows 需要管理员权限及 `WinDivert.dll` / `WinDivert64.sys`，无 root 的 Android 不支持，且不能与 `detour` 同时使用。

#### obfs / obfs_prefix

启用 PSK 密钥混淆层（`obfs: true`）。`obfs_prefix` 可选 `none` 或 `tls`；与 `look` 互斥。

#### look / look_name / two_keys

浏览器握手伪装：`look` 可选 `quic`（UDP 下伪装为 HTTP/3 握手与短包头）或 `tls`（仅 `faketcp`）；`look_name` 指定伪装 SNI；`two_keys` 表示服务端支持新版浏览器双密钥 Hello。

#### also

附加路径地址列表（支持 `IP`、`[IPv6]`、`host:port`），与 `paths` 配合进行多路径探优。

#### via

通过 `tsubasa-middle` 中继链转发端到端会话；若只需经普通代理出站前置，也可直接使用 sing-box 标准 `detour` 字段（`transport: "udp"`）。

#### paths

同时打开到服务端的路径（源端口）数量，默认 `1`。

#### mtu / window / policy / calibrate

路径 MTU（默认 `1452`）、被丢弃包长区间 `window`（如 `500-700`，默认 `0-0` 关闭）、规避策略 `policy`（`auto` / `padup` / `split`）及自动校准开关 `calibrate`。

#### fec

前向纠错配置，默认开启（`enabled: true`、`harq: true`、`residual_target: 0.001`）。

#### max_rate / stream_window / conn_window / stream_send_buffer

可选流控与内存上限调优：`max_rate` 为比特率字符串（如 `"100M"`、`"1G"`）；其余为字节数（`0` 使用默认值；Android / iOS 移动端默认自动收紧为 `conn_window=4 MiB`、`stream_window=2 MiB`、`stream_send_buffer=2 MiB` 以避免 VPN 内存超限）。

#### 服务端兼容性

本出站使用 `tsubasa` 流式模式（TCP `OpenStream` + UDP `OpenUDP`），支持对接本仓库的 `tsubasa` 入站，或官方 `tsubasa-tun -mode server -streams`。

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.05`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

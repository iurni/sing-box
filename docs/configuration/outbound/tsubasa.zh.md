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

  ... // 标准拨号字段（含 detour；detour 仅支持 transport="udp"，connect_timeout 默认 15s）
}
```

### 字段

#### server / server_port / servers

==未设置 `via.servers` 时必填至少一组==

服务器地址与端口；可通过 `servers` 追加备用节点（格式 `host:port`）。域名均通过 sing-box 的 DNS（`domain_resolver` 或默认解析器）解析。设置 `via.servers` 时可省略顶层 `server` / `server_port` / `servers`。

#### server_ports

可选的服务端 UDP 端口白名单（如 `[443, 8443]`）。设置后 UDP 流仅连接列表中的端口（`faketcp` 仍使用节点地址上的端口）；自动去重，禁止填 `0`。

#### password

==必填==

与服务端一致的预共享密码（PSK）。

#### network

启用的网络协议，可选 `tcp` 或 `udp`；留空时默认同时启用 TCP 与 UDP。

#### transport

底层传输模式：`udp`（默认）、`faketcp` 或 `auto`。

- `udp` 支持全平台（Linux / Windows / macOS / Android），无需特权驱动，且支持 sing-box 原生 `detour`（可经 SOCKS5 / Shadowsocks / VLESS / WireGuard 等支持 UDP 的出站前置转发）。
- `faketcp` / `auto` 在 Linux 需要 `root` 权限，Windows 需要管理员权限及 `WinDivert.dll` / `WinDivert64.sys`，无 root 的 Android 不支持，且不能与 `detour` 同时使用。

#### obfs / obfs_prefix

启用 PSK 密钥混淆层（`obfs: true`）。`obfs_prefix` 可选 `none` 或 `tls`；与 `look` 互斥。

#### look / look_name / two_keys / no_renew

浏览器握手伪装：`look` 可选 `quic`（UDP 下伪装为 HTTP/3 握手与短包头）或 `tls`（仅 `faketcp`）；`look_name` 指定伪装 SNI，支持逗号分隔多个域名（如 `"a.example.com,b.example.com"`；可选，留空时 tsubasa 会自动从内置站点池选择并在遭遇 SNI 阻断时自动轮换）；`two_keys` 表示服务端支持新版浏览器双密钥 Hello；`no_renew` 关闭流被中途截断时的自动续流（改为重建新会话）。`look` 与 `obfs` 互斥。

#### also

附加路径地址列表（支持 `IP`、`[IPv6]`、纯域名或 `host:port`），与 `paths` 配合进行多路径探优。

#### via

通过 `tsubasa-middle` 中继链转发端到端会话；若只需经普通代理出站前置，也可直接使用 sing-box 标准 `detour` 字段（`transport: "udp"`）。

- `password`：中继节点预共享密码（必填）。
- `servers`：中继服务器列表（`host:port`）；留空时沿用主 `server`/`servers`。设置 `via.servers` 时可省略顶层 `server`/`server_port`/`servers`，且不会对顶层地址发起 DNS 解析。
- `server_ports`：可选的中继跳 UDP 端口白名单（非空时覆盖顶层 `server_ports`）。
- `transport`：中继底层传输（`udp` / `faketcp` / `auto`）；使用 `detour` 时也必须为 `udp`。
- `obfs` / `obfs_prefix` / `look` / `look_name` / `two_keys` / `no_renew`：中继段混淆与伪装参数（启用 `via.look` 时 `via.look_name` 可选且支持逗号分隔多域名，`via.look` 与 `via.obfs` 互斥）。

#### paths

同时打开到服务端的路径（源端口）数量，默认 `1`。

#### mtu / window / policy / calibrate

路径 MTU（默认 `1452`）、被丢弃包长区间 `window`（如 `500-700`，默认 `0-0` 关闭）、规避策略 `policy`（`auto` / `padup` / `split`）及自动校准开关 `calibrate`。

#### fec

前向纠错配置，默认开启（`enabled: true`、`harq: true`、`residual_target: 0.001`）；同时支持 `max_gen`、`min_redundancy`、`max_redundancy`（`0` 使用默认值）。

#### cc / max_rate / no_tail_repair

- `cc`：是否启用拥塞控制与链路测量，默认 `false`。
- `max_rate`：流限速比特率字符串（如 `"100M"`、`"1G"`）。
- `no_tail_repair`：禁用尾包快速修复，默认 `false`。

#### stream_window / conn_window / stream_send_buffer

可选流控窗口与发送缓冲区字节上限（`0` 使用默认值；Android / iOS 移动端默认自动收紧为 `conn_window=4 MiB`、`stream_window=2 MiB`、`stream_send_buffer=2 MiB` 以避免 VPN 内存超限）。在受限内存的移动端环境（`memory.Short()` / Go 内存上限 < 128 MiB）下，还会自动启用 `StreamRoom` 防 OOM 反压与空洞闭合零拷贝移交。

#### reorder / reorder_hold / reorder_depth

乱序包重组配置：`reorder` 默认 `true`，`reorder_hold` 为等待时长（如 `"40ms"`，`0` 使用默认值），`reorder_depth` 为重排缓冲深度（`0` 使用默认值）。

#### keepalive / hop / udp_timeout

- `keepalive`：心跳保活间隔，默认 `15s`。
- `hop`：多端口/源端口轮换周期（如 `"15m"`）。未启用 `look` 时 `0` 关闭；启用 `look`（`quic`/`tls`）时 `0` 默认按 `15m` 轮换，需填负值（如 `"-1s"`）才关闭。
- `udp_timeout`：UDP 会话空闲超时，默认 `2m`。
- 标准拨号字段 `connect_timeout` 在 `tsubasa` 出站中默认 `15s`（用于控制会话建立超时）。

#### 服务端兼容性

本出站使用 `tsubasa` 流式模式（TCP `OpenStream` + UDP `OpenUDP`），支持对接本仓库的 `tsubasa` 入站，或上游 `tsubasa-tun -mode server -streams`（两端 `-fec` 参数需保持匹配）。

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.91`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

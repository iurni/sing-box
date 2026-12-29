---
icon: material/new-box
---

### 结构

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

  ... // 监听字段
}
```

### 字段

#### listen / listen_port / listen_port_end

监听地址与端口。指定 `listen_port_end`（需 `>= listen_port`）时开启多端口监听（`PortSet`），供客户端多路径和端口自动切换。

- 当 `transport` 不是 `udp`、指定了 `listen_port_end` 或 `workers > 1` 时，`listen_port` 必须为非零端口。
- 监听字段中的 `bind_interface`、`routing_mark` 和 `netns` 仅在单端口 `transport: "udp"` 且 `workers <= 1` 时受支持。

#### password / users

==至少配置其一==

- `password`：共享预共享密钥（PSK）。
- `users`：多用户凭证列表（最多 64 个），每个用户包含 `name` 与 `password`，连接路由的 `metadata.User` 会自动标记对应用户名。

#### transport

底层监听传输：`udp`（默认）、`faketcp` 或 `auto`。

#### obfs / obfs_prefix

启用 PSK 密钥混淆层（`obfs: true`）。`obfs_prefix` 可选 `none` 或 `tls`，需与客户端保持一致。

#### look_target

当收到未认证探测流量（伪装 `look: "quic"` / `"tls"`）时的回落目标（`host:port`）；留空时按客户端 SNI 转发到对应站点的 443 端口。

#### mtu / window / policy

路径 MTU（默认 `1452`）、被丢弃包长区间 `window`（如 `"500-700"`，默认 `"0-0"` 关闭）及规避策略 `policy`（`auto` / `padup` / `split`）。

#### fec

前向纠错配置，默认开启：

- `enabled`：是否启用 FEC，默认 `true`。
- `max_gen`：单代最大数据包数，`0` 使用默认值。
- `min_redundancy` / `max_redundancy`：最小/最大冗余度参数，`0` 使用默认值。
- `residual_target`：目标残余丢包率，默认 `0.001`。
- `harq`：是否启用 HARQ 反馈重传，默认 `true`。

#### cc / max_rate / no_tail_repair

- `cc`：是否启用拥塞控制与链路测量，默认 `false`。
- `max_rate`：服务端流限速（比特率字符串，如 `"500M"`）。
- `no_tail_repair`：禁用尾包快速修复，默认 `false`。

#### stream_window / conn_window / stream_send_buffer

可选流控窗口与发送缓冲区字节上限（`0` 使用默认值；Android / iOS 移动端默认收紧为 `conn_window=4 MiB`、`stream_window=2 MiB`、`stream_send_buffer=2 MiB`）。

#### reorder / reorder_hold / reorder_depth

乱序包重组配置：`reorder` 默认 `true`，`reorder_hold` 为乱序等待时长（如 `"40ms"`，`0` 使用默认值），`reorder_depth` 为重排缓冲深度（`0` 使用默认值）。

#### workers

Linux 下使用 `SO_REUSEPORT` 开启的并行接收 worker 数，默认 `1`（大于 `1` 时不支持 `bind_interface` / `routing_mark` / `netns`）。

#### idle_timeout

空闲会话清理超时（默认 `2m`）。UDP 目标映射超时沿用标准监听字段 `udp_timeout`（默认 `5m`）。

#### 客户端兼容性

本入站为无 TUN 流式服务端（无需 `CAP_NET_ADMIN` / root），可直接对接本仓库 `tsubasa` 出站以及官方 [AFK-in-RL/yamabiko](https://github.com/AFK-in-RL/yamabiko) 客户端。

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.70`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

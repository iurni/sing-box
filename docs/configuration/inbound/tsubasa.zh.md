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
  "look_target": "www.example.com:443",
  "mtu": 1452,
  "fec": {
    "enabled": true,
    "harq": true
  },
  "max_rate": "500M",
  "workers": 2,
  "idle_timeout": "2m",

  ... // 监听字段
}
```

### 字段

#### listen / listen_port / listen_port_end

监听地址与端口。指定 `listen_port_end`（需 `>= listen_port`）时开启多端口监听（`PortSet`），供客户端多路径和端口自动切换。

#### password / users

==至少配置其一==

- `password`：共享预共享密钥（PSK）。
- `users`：多用户凭证列表（最多 64 个），每个用户包含 `name` 与 `password`，连接路由的 `metadata.User` 会自动标记对应用户名。

#### transport

底层监听传输：`udp`（默认）、`faketcp` 或 `auto`。

#### look_target

当收到未认证探测流量（伪装 `look: "quic"` / `"tls"`）时的回落目标（`host:port`）；留空时按客户端 SNI 转发到对应站点的 443 端口。

#### workers

Linux 下使用 `SO_REUSEPORT` 开启的并行接收 worker 数，默认 `1`。

#### max_rate / fec / mtu / idle_timeout

服务端流限速（比特率字符串，如 `"500M"`）、FEC 纠错参数、MTU（默认 `1452`）及空闲会话清理超时（默认 `2m`）。

#### 客户端兼容性

本入站为无 TUN 流式服务端（无需 `CAP_NET_ADMIN` / root），可直接对接本仓库 `tsubasa` 出站以及官方 [AFK-in-RL/yamabiko](https://github.com/AFK-in-RL/yamabiko) 客户端。

## Source attribution

Based on [AFK-in-RL/tsubasa](https://github.com/AFK-in-RL/tsubasa) (`v313.05`), licensed under the PolyForm Noncommercial License 1.0.0. See `third_party/tsubasa/LICENSE` and `third_party/tsubasa/NOTICE`.

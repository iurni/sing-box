---
icon: material/new-box
---

### 结构

```json
{
  "type": "mieru",
  "tag": "mieru-out",

  "server": "127.0.0.1",
  "server_port": 1080,
  "server_ports": [
    "9000-9010",
    "9020-9030"
  ],
  "network": "tcp",
  "transport": "TCP",
  "username": "asdf",
  "password": "hjkl",
  "multiplexing": "MULTIPLEXING_LOW",
  "handshake_mode": "HANDSHAKE_NO_WAIT",
  "mtu": 1400,
  "traffic_pattern": "GgQIARAK",

  ... // 拨号字段
}
```

### 字段

#### server

==必填==

服务器地址。

#### server_port

服务器端口。

必须填写 `server_port` 和 `server_ports` 中至少一项。

#### server_ports

服务器端口范围列表。

必须填写 `server_port` 和 `server_ports` 中至少一项。

#### network

启用的网络协议，可选 `tcp` 或 `udp`。

默认同时启用。

#### transport

==必填==

通信协议。可设为 `TCP` 或 `UDP`。

#### username

==必填==

mieru 用户名。

#### password

==必填==

mieru 密码。

#### multiplexing

多路复用设置。可以设为 `MULTIPLEXING_DEFAULT`，`MULTIPLEXING_OFF`，`MULTIPLEXING_LOW`，`MULTIPLEXING_MIDDLE`，`MULTIPLEXING_HIGH`。其中 `MULTIPLEXING_OFF` 会关闭多路复用功能。

#### handshake_mode

建立代理流时的握手模式。可选 `HANDSHAKE_DEFAULT`、`HANDSHAKE_NO_WAIT`（0-RTT 早期数据，sing-box 默认行为）或 `HANDSHAKE_STANDARD`（1-RTT）。

#### mtu

UDP 出向流量的 L2 负载最大传输单元，有效范围为 `1280`–`1500`。

#### traffic_pattern

一个 base64 字符串用于微调网络行为。

当 `transport` 为 `UDP` 且服务器使用域名时，mieru 会先使用 sing-box 的 DNS（`domain_resolver` 或默认解析器）解析，并在创建 UDP 套接字时通过原生拨号器的 `network_strategy` 与多 IP 串行故障切换尝试全部解析结果（支持 `detour` 前置节点）。TCP 使用标准 sing-box 拨号器解析行为。

### 拨号字段

参阅 [拨号字段](/zh/configuration/shared/dial/)。


## Source attribution

The mieru adapter is based on [enfein/mbox](https://github.com/enfein/mbox/tree/1c5b39718ebcd05e6adb31f95246fbf056be9bd7), and uses [enfein/mieru](https://github.com/enfein/mieru). See their LICENSE files and this repository’s LICENSE for the applicable terms.

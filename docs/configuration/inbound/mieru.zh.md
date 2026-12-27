---
icon: material/new-box
---

### 结构

```json
{
  "type": "mieru",
  "tag": "mieru-in",

  ... // 监听字段

  "listen_ports": [
    "9000-9010"
  ],
  "transport": "TCP",
  "users": [
    {
      "name": "asdf",
      "password": "hjkl"
    }
  ],
  "mtu": 1400,
  "traffic_pattern": "GgQIARAK",
  "tcp_idle_timeout": "10m"
}
```

### 监听字段

参阅 [监听字段](/zh/configuration/shared/listen/)。

必须填写 `listen_port` 和 `listen_ports` 中至少一项。若省略 `listen`，将与其他 sing-box 入站保持一致默认绑定 `127.0.0.1`；如需接受外部连接，请显式设置 `"listen": "::"` 或 `"0.0.0.0"`。

### 字段

#### listen_ports

服务端监听端口范围列表（例如 `"9000-9010"`）。

必须填写 `listen_port` 和 `listen_ports` 中至少一项。

#### transport

==必填==

通信协议。可设为 `TCP` 或 `UDP`。

#### users

==必填==

一组 mieru 用户名和密码。

#### mtu

UDP 出向流量的 L2 负载最大传输单元，有效范围为 `1280`–`1500`。

#### traffic_pattern

一个 base64 字符串用于微调网络行为。

#### tcp_idle_timeout

当服务端 TCP 底层连接在双向均空闲达到该时长后自动关闭。最小值为 `1m`；留空表示禁用。

#### user_hint_is_mandatory

自 mieru v3.41.0 起已弃用且不再生效。从 mieru v3.41.0 开始，服务端强制要求客户端提供用户提示，因此 `mieru <= v3.30.1` 或 `mihomo <= 1.19.23` 的客户端将无法连接。


Implementation based on [enfein/mbox](https://github.com/enfein/mbox/tree/1c5b39718ebcd05e6adb31f95246fbf056be9bd7) and [enfein/mieru](https://github.com/enfein/mieru); see their licenses and this repository’s LICENSE.

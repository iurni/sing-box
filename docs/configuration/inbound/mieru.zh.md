---
icon: material/new-box
---

### 结构

```json
{
  "type": "mieru",
  "tag": "mieru-in",

  "listen": "127.0.0.1",
  "listen_port": 1080,

  "transport": "TCP",
  "users": [
    {
      "name": "asdf",
      "password": "hjkl"
    }
  ],
  "traffic_pattern": "GgQIARAK"
}
```

mieru 服务自行创建监听器，仅支持 `listen` 和 `listen_port`，不接受其他通用监听字段。

### 字段

#### transport

==必填==

通信协议。可设为 `TCP` 或 `UDP`。

#### users

==必填==

一组 mieru 用户名和密码。

#### traffic_pattern

一个 base64 字符串用于微调网络行为。

#### user_hint_is_mandatory

自 mieru v3.41.0 起已弃用且不再生效。从 mieru v3.41.0 开始，服务端强制要求客户端提供用户提示，因此 `mieru <= v3.30.1` 或 `mihomo <= 1.19.23` 的客户端将无法连接。


Implementation based on [enfein/mbox](https://github.com/enfein/mbox/tree/1c5b39718ebcd05e6adb31f95246fbf056be9bd7) and [enfein/mieru](https://github.com/enfein/mieru); see their licenses and this repository’s LICENSE.

---
icon: material/new-box
---

### Structure

```json
{
  "type": "mieru",
  "tag": "mieru-in",

  ... // Listen Fields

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

### Listen Fields

See [Listen Fields](/configuration/shared/listen/) for details.

Must set at least one field between `listen_port` and `listen_ports`. If `listen` is omitted, it defaults to `127.0.0.1` like other sing-box inbounds; set `"listen": "::"` or `"0.0.0.0"` to accept external connections.

### Fields

#### listen_ports

Server listening port range list (for example `"9000-9010"`).

Must set at least one field between `listen_port` and `listen_ports`.

#### transport

==Required==

Transmission protocol. Allowed values are `TCP` and `UDP`.

#### users

==Required==

A list of mieru user name and password.

#### mtu

Maximum transmission unit of L2 payload for UDP egress traffic. Valid range is `1280`–`1500`.

#### traffic_pattern

A base64 string to fine tune network behavior.

#### tcp_idle_timeout

Close a server TCP underlay when it has been idle in both directions for this duration. Minimum value is `1m`; leave empty to disable.

#### user_hint_is_mandatory

Deprecated since mieru v3.41.0 and has no effect. Starting from mieru v3.41.0, user hint is always mandatory on the server, so clients with `mieru <= v3.30.1` or `mihomo <= 1.19.23` cannot connect.


Implementation based on [enfein/mbox](https://github.com/enfein/mbox/tree/1c5b39718ebcd05e6adb31f95246fbf056be9bd7) and [enfein/mieru](https://github.com/enfein/mieru); see their licenses and this repository’s LICENSE.

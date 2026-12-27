---
icon: material/new-box
---

### Structure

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

  ... // Dial Fields
}
```

### Fields

#### server

==Required==

The server address.

#### server_port

The server port.

Must set at least one field between `server_port` and `server_ports`.

#### server_ports

Server port range list.

Must set at least one field between `server_port` and `server_ports`.

#### network

Enabled network, one of `tcp` `udp`.

Both are enabled by default.

#### transport

==Required==

Transmission protocol. Allowed values are `TCP` and `UDP`.

#### username

==Required==

mieru user name.

#### password

==Required==

mieru password.

#### multiplexing

Multiplexing level. Supported values are `MULTIPLEXING_DEFAULT`, `MULTIPLEXING_OFF`, `MULTIPLEXING_LOW`, `MULTIPLEXING_MIDDLE`, `MULTIPLEXING_HIGH`. `MULTIPLEXING_OFF` disables multiplexing.

#### handshake_mode

Handshake mode when opening a proxy stream. Supported values are `HANDSHAKE_DEFAULT`, `HANDSHAKE_NO_WAIT` (0-RTT early data, default in sing-box), and `HANDSHAKE_STANDARD` (1-RTT).

#### mtu

Maximum transmission unit of L2 payload for UDP egress traffic. Valid range is `1280`–`1500`.

#### traffic_pattern

A base64 string to fine tune network behavior.

With `transport` set to `UDP` and a domain server, mieru resolves the server through sing-box DNS (`domain_resolver` or the default resolver), applies the native dialer's `network_strategy` and serial multi-IP failover when creating the UDP socket, and routes through `detour` if configured. TCP follows the standard sing-box dialer resolution behavior.

### Dial Fields

See [Dial Fields](/configuration/shared/dial/) for details.


## Source attribution

The mieru adapter is based on [enfein/mbox](https://github.com/enfein/mbox/tree/1c5b39718ebcd05e6adb31f95246fbf056be9bd7), and uses [enfein/mieru](https://github.com/enfein/mieru). See their LICENSE files and this repository’s LICENSE for the applicable terms.

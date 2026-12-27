# Upstream Source

- Repository: https://github.com/AFK-in-RL/tsubasa
- Tag: `v313.05`
- Commit: `14fe23b6c97e052e3ea99b532b4bebc17daf7b01`
- License: PolyForm Noncommercial License 1.0.0 (`LICENSE`, `NOTICE`)

Only the runtime packages required by `relay`, `crypto`, `link`, `sizing`, and `netstack` are vendored here (tests, CLI binaries, packaging, and docs excluded), with internal import paths rewritten to `github.com/sagernet/sing-box/third_party/tsubasa/...`.

## Local Integration Patches

- `relay/proxy_server.go` and `relay/streams.go`: expose `NewStreamServer` and `Config.OnTCPStream` / `Config.OnUDPStream` callbacks so `sing-box` inbound can hand accepted TCP streams and UDP datagram flows directly to `adapter.Router` without opening a TUN device.
- `relay/relay.go`, `relay/proxy_server.go`: add `Config.DialWire`, `Config.SkipWayOut`, `Config.NetworkChanges`, and `(*Client).HandleInterfaceUpdate()` so `sing-box` outbound dials through native `N.Dialer` (including `detour`, `network_strategy`, `netns`, and `ConnectionManager`) and drives interface updates from `adapter.InterfaceUpdateListener`.
- `relay/client_batch_linux.go`, `relay/client_batch_other.go`, `relay/gro_linux.go`, `relay/gro_other.go`, `relay/lookflow.go`, `relay/streams.go`, `relay/relay.go`: add client `SendBatch` (`sendmmsg` + `UDP_SEGMENT` GSO on Linux) and server receive `UDP_GRO` on Linux for symmetric high-throughput upload and download while keeping `ReaderReplaceable`/`WriterReplaceable` safety for `sing-box` wrappers.

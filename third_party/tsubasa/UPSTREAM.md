# Upstream Source

- Repository: https://github.com/AFK-in-RL/tsubasa
- Tag: `v313.70`
- Commit: `a871558b3f4a5cdeca81f210b92988c78dda9940`
- License: PolyForm Noncommercial License 1.0.0 (`LICENSE`, `NOTICE`)

Only the runtime packages required by `relay`, `crypto`, `link`, `sizing`, and `netstack` (including `memory` and `checksum` added in `v313.70`) are vendored here (upstream tests, `internal/update`, CLI binaries, packaging, and docs excluded), with internal import paths rewritten to `github.com/sagernet/sing-box/third_party/tsubasa/...`.

## Local Integration Patches

- `relay/proxy_server.go` and `relay/streams.go`: expose `NewStreamServer` and `Config.OnTCPStream` / `Config.OnUDPStream` callbacks so `sing-box` inbound can hand accepted TCP streams and UDP datagram flows directly to `adapter.Router` without opening a TUN device; clear `crypto.CapNamed` in `relay/pq.go` (`Config.announced`) when `Config.OnTCPStream != nil` so `v313.70` clients send `host:port` directly.
- `relay/relay.go`, `relay/proxy_server.go`, `relay/carry.go`, `relay/rest.go`, `relay/askports.go`, `relay/settings.go`, `relay/hold.go`, `relay/datagrams.go`, `relay/talk.go`: add `Config.DialWire`, `Config.SkipWayOut`, `Config.NetworkChanges`, and `(*Client).HandleInterfaceUpdate()` so `sing-box` outbound dials through native `N.Dialer` and drives interface updates from `adapter.InterfaceUpdateListener`; harden shutdown cancellation across `dialFirstCtx`/`dialServerContext`/`dialPlaceCtx`/`answerSilence`/`lost`/`askports`, lock-free `activeSession` snapshot, `Server.streamMu` `RWMutex`, and atomic `datagrams.n`.
- `relay/proxy_server.go`, `relay/server_gro_linux.go`, `relay/server_gro_other.go`, `relay/gro_linux.go`, `relay/gro_other.go`, `relay/lookflow.go`: wire `batchSock` into upstream's unified Linux + Windows GSO batch writer (`relay/batch.go`, `batch_linux.go`, `batch_windows.go`, `runs.go`) and provide Linux `UDP_GRO` server receive batching (`serverPacketReader`) while keeping `ReaderReplaceable`/`WriterReplaceable` safety for `sing-box` wrappers.
- Hot-path optimizations retained from `7153a23` (non-redundant with `v313.70`): `internal/vaes` (`SealNonce`/`OpenNonce`, `CTR.First` pool), `crypto` (atomic phase/sendNum, split `upgradeMu`/`recvMu`, `noncePool`), `internal/frame` (`AppendJoin`, `AppendDataShort2`, `AppendData2`), `link` (`gatherInto`, `routeAlong`, `encodePrepared`, `AppendData`, copy-free decode), `internal/fec/along.go` (`AddCopy` with `owned` tracking), `relay/runs.go`/`relay/streams.go`/`relay/together.go` (`joins.wants` guarding `logf` closures, `shapePool` + `AppendData` datagram send), `relay/relay.go` (`Server.handle` non-mesh `AddrPort` guard, `serverSession.touch` fast path, `pumpWire` cached link), `internal/stream` (`deadlineTimer` reuse, `bytequeue.go` batch compaction preserving `letGo`, `tallyScratch` zero-alloc `TALLY` parsing, `dgInHead` queue compaction, `settle`/`settleTo` compaction, `Conn.run` timer coalescing).
- Retained targeted unit tests: `crypto/crypto_opt_test.go`, `link/link_opt_test.go`, `sizing/sizing_opt_test.go`, `internal/stream/stream_opt_test.go`.

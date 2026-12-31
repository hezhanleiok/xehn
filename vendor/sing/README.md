# sing

Pure-Rust Tokio async networking, buffer, metadata, socket control, domain/IPSet, TLS (`rustls` + BoringSSL `uTLS`), UDP-over-TCP, SNTP, SOCKS4/4a/5, and HTTP proxy foundation workspace.

## Workspace Crates

- `sing`: Unified public umbrella crate.
- `sing-core`: Headroom `PacketBuf` (with runtime low-memory mode), `Socksaddr` & wire serializers, `CancelToken`, comment-aware JSONC (`Listable<T>`, `HumanDuration`, `MemoryBytes`), Android Binary XML (`abx`), varints, anti-replay, and runtime services (`ServiceRegistry`, `FileManager`, `PauseManager`).
- `sing-domain`: LOUDS succinct `DomainMatcher` & `AdGuardMatcher` (owned + zero-copy `mmap`) and IPv4/IPv6 `IpSet`.
- `sing-io`: Tokio `AsyncStream`, `AsyncPacketConn`, `Dialer`, Happy Eyeballs `dial_parallel`, `TimeoutPacketConn`, `UdpNatService`, and bidirectional relay.
- `sing-control`: Cross-platform `SocketControl` (`SO_BINDTODEVICE`/`IP_BOUND_IF`, `SO_MARK`, PMTUD, Android `protect(fd)`), `InterfaceFinder`, and `SystemDialer`.
- `sing-tls`: Unified `TlsClientConnector` / `TlsServerAcceptor` dual-engine abstraction (`rustls(ring)` + `rama-boring` BoringSSL `uTLS` browser profiles).
- `sing-uot`: Async UDP-over-TCP v1 & v2 (`UotConn`, `UotClient`, lazy header coalescing).
- `sing-ntp`: Async RFC 5905 SNTP v4 client and background `TimeService`.
- `sing-socks`: Async SOCKS4, SOCKS4a, and SOCKS5 (`CONNECT`, `BIND`, `UDP ASSOCIATE`) client and server.
- `sing-http-proxy`: Async HTTP `CONNECT` and plain HTTP proxy client and server handshake.

## Build & Test

```sh
cargo build --workspace --release
cargo test --workspace
cargo clippy --workspace --all-targets -- -D warnings
```

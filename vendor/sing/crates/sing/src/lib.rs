//! `sing` — Pure-Rust Tokio async foundation library for `hiddify-sing-box` and the `sing-*` ecosystem.
//!
//! Provides unified zero-copy headroom buffers (`PacketBuf`), `Socksaddr` wire serializers,
//! Tokio async stream & packet contracts (`AsyncStream`, `AsyncPacketConn`, `Dialer`, Happy Eyeballs),
//! cross-platform socket controls (`SocketControl`, `SystemDialer`, `InterfaceFinder`),
//! LOUDS succinct domain/AdGuard matchers & `IpSet` (`domain`), dual-engine `sing-tls`
//! (`rustls(ring)` + `rama-boring` BoringSSL `uTLS`), UDP-over-TCP (`uot`), RFC 5905 SNTP (`ntp`),
//! SOCKS4/4a/5 (`socks`), HTTP `CONNECT` proxy (`http`), comment-aware JSONC (`json`),
//! Android Binary XML (`abx`), and runtime services (`ServiceRegistry`, `FileManager`, `PauseManager`).

pub use sing_core as core;
pub use sing_core::abx;
pub use sing_core::buf;
pub use sing_core::cancel;
pub use sing_core::json;
pub use sing_core::logger;
pub use sing_core::metadata;
pub use sing_core::service;
pub use sing_core::varbin;

pub use sing_control as control;
pub use sing_domain as domain;
pub use sing_http_proxy as http;
pub use sing_io as io;
pub use sing_io as network;
pub use sing_ntp as ntp;
pub use sing_socks as socks;
pub use sing_tls as tls;
pub use sing_uot as uot;

pub use sing_control::{DefaultInterfaceFinder, InterfaceFinder, SocketControl, SystemDialer};
pub use sing_core::{
    AuthUser, Authenticator, Buffer, CancelToken, FileManager, HumanDuration, Listable, LogLevel,
    Logger, MemoryBytes, NopLogger, Observable, PacketBuf, PauseManager, ReplayFilter,
    ServiceRegistry, SocksHost, Socksaddr, StdLogger,
};
pub use sing_domain::{AdGuardMatcher, DomainMatcher, IpSet, SuccinctSet};
pub use sing_io::{
    copy_bidirectional_relay, dial_parallel, dial_serial, err_packet_too_big, is_packet_too_big,
    listen_serial, ArcPacketConn, AsyncPacketConn, AsyncStream, BoxStream, CachedPacketConn,
    CachedStream, CounterStream, Dialer, NetworkProtocol, TimeoutPacketConn, UdpNatService,
};
pub use sing_tls::{
    configure_global_certificate_store, current_global_certificate_store,
    populate_rustls_root_store, AsyncTlsStream, BoxTlsStream, CertificateStoreKind,
    TlsClientConnector, TlsClientOptions, TlsConnectionState, TlsServerAcceptor, TlsServerOptions,
    TlsVersion, UtlsFingerprint,
};

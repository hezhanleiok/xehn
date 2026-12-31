use std::collections::BTreeMap;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, UdpSocket};
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicUsize, Ordering};
use std::task::{Context, Poll};
use std::time::Duration;

use base64::Engine;
use base64::engine::general_purpose::STANDARD as BASE64_STD;
use parking_lot::RwLock;
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::pki_types::{CertificateDer, ServerName, UnixTime};
use rustls::{DigitallySignedStruct, Error as RustlsError, SignatureScheme};
use serde::{Deserialize, Serialize};
use sing::http::{HttpProxyClient, HttpProxyClientOptions};
use sing::socks::{SocksClient, SocksVersion};
use sing::{
    AsyncStream, BoxStream, CancelToken, Dialer, SocksHost, Socksaddr, SystemDialer,
    TlsClientOptions, UtlsFingerprint,
};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::sync::Notify;
use url::Url;

use crate::builtin_cdn_sets::BUILTIN_CDN_SCAN_SETS;
use crate::config::{
    Config, FrontedMeekDialOverride, tunnel_protocol_base, tunnel_protocol_uses_fronted_meek_cdn,
    tunnel_protocol_uses_meek, tunnel_protocol_uses_ossh,
};
use crate::error::PsiphonError;
use crate::meek::{DuplexBoxStream, MeekDialSpec, dial_meek_stream};
use crate::notice::{emit_active_tunnel, emit_cdn_fronting_scan_found, emit_notice, emit_tunnels};
use crate::obfuscator::{OsshStream, ShadowsocksOsshStream};
use crate::server_entry::{
    ServerEntry, candidate_server_entries, fetch_remote_server_list, import_server_entry_lines,
    open_data_store, promote_server_entry,
};

fn default_psiphon_client_platform() -> &'static str {
    if cfg!(target_os = "android") {
        "Android_hiddify"
    } else if cfg!(target_os = "ios") {
        "iOS_hiddify"
    } else if cfg!(target_os = "macos") {
        "macOS_hiddify"
    } else if cfg!(target_os = "windows") {
        "Windows_hiddify"
    } else {
        "Linux_hiddify"
    }
}

fn is_two_upper_ascii(s: &str) -> bool {
    let b = s.as_bytes();
    b.len() == 2 && b[0].is_ascii_uppercase() && b[1].is_ascii_uppercase()
}

pub const TUNNEL_CHECK_TARGET: &str = "127.0.0.1:0";

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SshPasswordPayload {
    #[serde(rename = "SessionId")]
    pub session_id: String,
    #[serde(rename = "SshPassword")]
    pub ssh_password: String,
    #[serde(rename = "ClientCapabilities")]
    pub client_capabilities: Vec<String>,
    #[serde(rename = "SponsorId")]
    pub sponsor_id: String,
}

struct PsiphonSshHandler {
    expected_host_key: Vec<u8>,
    disconnect_notify: Arc<Notify>,
    pool_event_notify: Arc<Notify>,
    peer_window: Arc<AtomicU32>,
    peer_max_packet: Arc<AtomicU32>,
}

impl Drop for PsiphonSshHandler {
    fn drop(&mut self) {
        self.disconnect_notify.notify_waiters();
        self.pool_event_notify.notify_waiters();
    }
}

#[async_trait::async_trait]
impl russh::client::Handler for PsiphonSshHandler {
    type Error = russh::Error;

    async fn check_server_key(
        &mut self,
        server_public_key: &russh::keys::PublicKey,
    ) -> Result<bool, Self::Error> {
        if self.expected_host_key.is_empty() {
            return Ok(true);
        }
        let Ok(wire_bytes) = server_public_key.to_bytes() else {
            return Ok(false);
        };
        Ok(wire_bytes == self.expected_host_key)
    }

    async fn channel_open_confirmation(
        &mut self,
        _id: russh::ChannelId,
        max_packet_size: u32,
        window_size: u32,
        _session: &mut russh::client::Session,
    ) -> Result<(), Self::Error> {
        self.peer_max_packet
            .store(max_packet_size, Ordering::Relaxed);
        self.peer_window.store(window_size, Ordering::Relaxed);
        Ok(())
    }
}

struct RusshChannelStream<S>(S);

impl<S: AsyncRead + Unpin + Send + Sync + 'static> AsyncRead for RusshChannelStream<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin + Send + Sync + 'static> AsyncWrite for RusshChannelStream<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        Pin::new(&mut self.0).poll_write(cx, buf)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_shutdown(cx)
    }
}

impl<S: AsyncRead + AsyncWrite + Unpin + Send + Sync + 'static> AsyncStream
    for RusshChannelStream<S>
{
}

#[derive(Clone)]
struct SharedDialer(Arc<dyn Dialer>);

#[async_trait::async_trait]
impl Dialer for SharedDialer {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> std::io::Result<BoxStream> {
        self.0.dial_stream(cancel, destination).await
    }

    async fn listen_packet(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> std::io::Result<sing::ArcPacketConn> {
        self.0.listen_packet(cancel, destination).await
    }
}

struct InFlightGuard(Arc<ActiveTunnel>);

impl Drop for InFlightGuard {
    fn drop(&mut self) {
        self.0.in_flight.fetch_sub(1, Ordering::AcqRel);
    }
}

struct TrackedChannelStream<S> {
    inner: S,
    _guard: InFlightGuard,
}

impl<S: AsyncRead + Unpin + Send + Sync + 'static> AsyncRead for TrackedChannelStream<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin + Send + Sync + 'static> AsyncWrite for TrackedChannelStream<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl<S: AsyncRead + AsyncWrite + Unpin + Send + Sync + 'static> AsyncStream
    for TrackedChannelStream<S>
{
}

#[derive(Debug, Clone)]
pub struct TunnelStats {
    pub protocol: String,
    pub server_tag: String,
    pub in_flight: usize,
    pub local_window_size: u32,
    pub peer_window_size: u32,
    pub peer_max_packet_size: u32,
}

struct ActiveTunnel {
    ssh_handle: Arc<russh::client::Handle<PsiphonSshHandler>>,
    #[allow(dead_code)]
    disconnect_notify: Arc<Notify>,
    protocol: String,
    server_tag: String,
    in_flight: AtomicUsize,
    peer_window: Arc<AtomicU32>,
    peer_max_packet: Arc<AtomicU32>,
}

/// Pure-Rust Psiphon `Controller` supporting all 14 client tunnel protocols, `FrontedMeekDialOverrides`,
/// built-in CDN scan sets, `NoticeHub` events, SSH `direct-tcpip` port forwarding, and multi-tunnel pooling.
pub struct Controller {
    config: Config,
    custom_dialer: Option<Arc<dyn Dialer>>,
    tunnels: RwLock<Vec<Arc<ActiveTunnel>>>,
    rr_cursor: AtomicUsize,
    running: AtomicBool,
    tunnel_ready_notify: Notify,
    reconnect_notify: Notify,
    pool_event_notify: Arc<Notify>,
    fill_cancel: parking_lot::Mutex<CancelToken>,
}

impl Controller {
    pub fn new(config: Config) -> Result<Arc<Self>, PsiphonError> {
        Ok(Arc::new(Self {
            config,
            custom_dialer: None,
            tunnels: RwLock::new(Vec::new()),
            rr_cursor: AtomicUsize::new(0),
            running: AtomicBool::new(false),
            tunnel_ready_notify: Notify::new(),
            reconnect_notify: Notify::new(),
            pool_event_notify: Arc::new(Notify::new()),
            fill_cancel: parking_lot::Mutex::new(CancelToken::new()),
        }))
    }

    pub fn with_dialer(config: Config, dialer: Arc<dyn Dialer>) -> Result<Arc<Self>, PsiphonError> {
        Ok(Arc::new(Self {
            config,
            custom_dialer: Some(dialer),
            tunnels: RwLock::new(Vec::new()),
            rr_cursor: AtomicUsize::new(0),
            running: AtomicBool::new(false),
            tunnel_ready_notify: Notify::new(),
            reconnect_notify: Notify::new(),
            pool_event_notify: Arc::new(Notify::new()),
            fill_cancel: parking_lot::Mutex::new(CancelToken::new()),
        }))
    }

    pub fn has_active_tunnel(&self) -> bool {
        self.tunnels
            .read()
            .iter()
            .any(|t| !t.ssh_handle.is_closed())
    }

    pub fn active_tunnel_count(&self) -> usize {
        self.tunnels
            .read()
            .iter()
            .filter(|t| !t.ssh_handle.is_closed())
            .count()
    }

    pub fn is_establishing(&self) -> bool {
        self.running.load(Ordering::Acquire) && !self.has_active_tunnel()
    }

    pub fn active_protocol(&self) -> Option<String> {
        self.tunnels
            .read()
            .iter()
            .find(|t| !t.ssh_handle.is_closed())
            .map(|t| t.protocol.clone())
    }

    pub fn tunnel_stats(&self) -> Vec<TunnelStats> {
        let local_window_size = self.config.effective_ssh_window_size();
        self.tunnels
            .read()
            .iter()
            .filter(|t| !t.ssh_handle.is_closed())
            .map(|t| TunnelStats {
                protocol: t.protocol.clone(),
                server_tag: t.server_tag.clone(),
                in_flight: t.in_flight.load(Ordering::Relaxed),
                local_window_size,
                peer_window_size: t.peer_window.load(Ordering::Relaxed),
                peer_max_packet_size: t.peer_max_packet.load(Ordering::Relaxed),
            })
            .collect()
    }

    pub fn network_changed(&self) {
        self.fill_cancel.lock().cancel();
        let prev = std::mem::take(&mut *self.tunnels.write());
        if !prev.is_empty() {
            emit_tunnels(0);
            for tun in prev {
                Self::spawn_disconnect(&tun.ssh_handle);
            }
        }
        self.reconnect_notify.notify_waiters();
        self.pool_event_notify.notify_waiters();
    }

    fn spawn_disconnect(handle: &Arc<russh::client::Handle<PsiphonSshHandler>>) {
        if handle.is_closed() {
            return;
        }
        let h = Arc::clone(handle);
        if let Ok(rt) = tokio::runtime::Handle::try_current() {
            rt.spawn(async move {
                let _ = tokio::time::timeout(
                    Duration::from_millis(250),
                    h.disconnect(russh::Disconnect::ByApplication, "", ""),
                )
                .await;
            });
        }
    }

    fn prune_closed_tunnels(&self) -> usize {
        let (removed, remaining) = {
            let mut guard = self.tunnels.write();
            let before = guard.len();
            let mut dead = Vec::new();
            guard.retain(|t| {
                if t.ssh_handle.is_closed() {
                    dead.push(Arc::clone(t));
                    false
                } else {
                    true
                }
            });
            (if guard.len() != before { Some(dead) } else { None }, guard.len())
        };
        if let Some(dead) = removed {
            emit_tunnels(remaining);
            for t in dead {
                Self::spawn_disconnect(&t.ssh_handle);
            }
        }
        remaining
    }

    fn invalidate_tunnel(&self, failed: &Arc<ActiveTunnel>) {
        let (removed, remaining) = {
            let mut guard = self.tunnels.write();
            let before = guard.len();
            guard.retain(|cur| !Arc::ptr_eq(cur, failed));
            (guard.len() != before, guard.len())
        };
        if removed {
            emit_tunnels(remaining);
            Self::spawn_disconnect(&failed.ssh_handle);
            self.pool_event_notify.notify_waiters();
            self.reconnect_notify.notify_waiters();
        }
    }

    /// Select an alive tunnel with the fewest in-flight streams, breaking ties round-robin.
    fn select_tunnel(&self) -> Option<(Arc<ActiveTunnel>, InFlightGuard)> {
        let alive: Vec<Arc<ActiveTunnel>> = self
            .tunnels
            .read()
            .iter()
            .filter(|t| !t.ssh_handle.is_closed())
            .cloned()
            .collect();
        if alive.is_empty() {
            return None;
        }
        let start = self.rr_cursor.fetch_add(1, Ordering::Relaxed) % alive.len();
        let mut best_idx = start;
        let mut best_load = alive[start].in_flight.load(Ordering::Relaxed);
        for offset in 1..alive.len() {
            let idx = (start + offset) % alive.len();
            let load = alive[idx].in_flight.load(Ordering::Relaxed);
            if load < best_load {
                best_load = load;
                best_idx = idx;
            }
        }
        let chosen = Arc::clone(&alive[best_idx]);
        chosen.in_flight.fetch_add(1, Ordering::AcqRel);
        let guard = InFlightGuard(Arc::clone(&chosen));
        Some((chosen, guard))
    }

    /// Dials `address` (`"host:port"`) over the active SSH tunnel pool (`direct-tcpip`).
    /// Special target `"127.0.0.1:0"` checks whether a tunnel is currently active without opening a remote socket.
    pub async fn dial(&self, address: &str) -> Result<BoxStream, PsiphonError> {
        let cancel = CancelToken::new();
        self.dial_with_cancel(&cancel, address, false).await
    }

    /// Dials `address` over the active SSH tunnel pool, optionally waiting while the controller is actively
    /// establishing a tunnel (`wait_if_establishing`) until `cancel` triggers or the controller stops.
    pub async fn dial_with_cancel(
        &self,
        cancel: &CancelToken,
        address: &str,
        wait_if_establishing: bool,
    ) -> Result<BoxStream, PsiphonError> {
        let mut retries = 0usize;
        loop {
            let (tun, in_flight_guard) = loop {
                if let Some(pair) = self.select_tunnel() {
                    break pair;
                }
                let _ = self.prune_closed_tunnels();
                if !wait_if_establishing
                    || !self.running.load(Ordering::Acquire)
                    || address == TUNNEL_CHECK_TARGET
                {
                    return Err(PsiphonError::NoActiveTunnels);
                }
                let notified = self.tunnel_ready_notify.notified();
                if let Some(pair) = self.select_tunnel() {
                    break pair;
                }
                if !self.running.load(Ordering::Acquire) {
                    return Err(PsiphonError::NoActiveTunnels);
                }
                tokio::select! {
                    _ = cancel.cancelled() => return Err(PsiphonError::NoActiveTunnels),
                    _ = notified => {}
                    _ = tokio::time::sleep(Duration::from_millis(200)) => {}
                }
            };
            if address == TUNNEL_CHECK_TARGET {
                let (_a, _b) = tokio::io::duplex(64);
                return Ok(Box::new(DuplexBoxStream(_a)));
            }

            let (host, port_str) = address
                .rsplit_once(':')
                .ok_or_else(|| PsiphonError::Ssh(format!("invalid dial address: {address}")))?;
            let host_clean = host.trim_matches(['[', ']']);
            let port: u16 = port_str
                .parse()
                .map_err(|e| PsiphonError::Ssh(format!("invalid dial port: {e}")))?;

            let open_res = tokio::select! {
                _ = cancel.cancelled() => {
                    return Err(PsiphonError::Ssh("dial cancelled".into()));
                }
                r = tokio::time::timeout(
                    Duration::from_secs(20),
                    tun.ssh_handle.channel_open_direct_tcpip(host_clean, u32::from(port), "0.0.0.0", 0),
                ) => r,
            };

            match open_res {
                Ok(Ok(ch)) => {
                    return Ok(Box::new(TrackedChannelStream {
                        inner: RusshChannelStream(ch.into_stream()),
                        _guard: in_flight_guard,
                    }));
                }
                Ok(Err(err)) => {
                    drop(in_flight_guard);
                    let session_dead = tun.ssh_handle.is_closed()
                        || matches!(
                            err,
                            russh::Error::Disconnect
                                | russh::Error::SendError
                                | russh::Error::HUP
                                | russh::Error::InactivityTimeout
                                | russh::Error::IO(_)
                        );
                    if session_dead {
                        self.invalidate_tunnel(&tun);
                        if retries < 3 && (self.has_active_tunnel() || wait_if_establishing) {
                            retries += 1;
                            continue;
                        }
                    }
                    return Err(PsiphonError::Ssh(format!("SSH direct-tcpip failed: {err}")));
                }
                Err(_) => {
                    drop(in_flight_guard);
                    if tun.ssh_handle.is_closed() {
                        self.invalidate_tunnel(&tun);
                        if retries < 3 && (self.has_active_tunnel() || wait_if_establishing) {
                            retries += 1;
                            continue;
                        }
                    }
                    return Err(PsiphonError::Ssh(format!(
                        "SSH direct-tcpip timed out to {address}"
                    )));
                }
            }
        }
    }

    /// Runs the controller lifecycle until `cancel` is triggered or `EstablishTunnelTimeoutSeconds` expires.
    pub async fn run(&self, cancel: CancelToken) {
        let _ = open_data_store(&self.config);
        let dialer = match self.resolve_dialer() {
            Ok(d) => d,
            Err(_) => return,
        };
        let target_pool = self.config.effective_tunnel_pool_size();
        self.running.store(true, Ordering::Release);

        let establish_timeout = match self.config.establish_tunnel_timeout_seconds {
            Some(0) => None,
            Some(s) if s > 0 => Some(Duration::from_secs(s as u64)),
            _ => Some(Duration::from_secs(300)),
        };

        let mut ka_tick = tokio::time::interval(Duration::from_secs(20));
        ka_tick.tick().await;
        let mut pool_fill: Option<(
            CancelToken,
            tokio::task::JoinHandle<Option<(Arc<ActiveTunnel>, Option<(String, String)>)>>,
        )> = None;
        let mut fill_backoff_until: Option<tokio::time::Instant> = None;

        loop {
            if cancel.is_cancelled() {
                break;
            }

            let alive_count = self.prune_closed_tunnels();
            if alive_count == 0 {
                if let Some((tok, handle)) = pool_fill.take() {
                    tok.cancel();
                    handle.abort();
                }
                fill_backoff_until = None;

                let establish_fut = Self::establish_one_tunnel_with(
                    self.config.clone(),
                    cancel.clone(),
                    Arc::clone(&dialer),
                    Arc::clone(&self.pool_event_notify),
                    Vec::new(),
                    0,
                );
                let connected = if let Some(limit) = establish_timeout {
                    match tokio::time::timeout(limit, establish_fut).await {
                        Ok(Some(t)) => Some(t),
                        _ => None,
                    }
                } else {
                    establish_fut.await
                };

                let Some((tun, cdn_edge_opt)) = connected else {
                    // Establish timeout or cancelled before connecting -> controller stops cleanly.
                    break;
                };

                let diag_id = tun.server_tag.chars().take(8).collect::<String>();
                let proto_name = tun.protocol.clone();
                promote_server_entry(&self.config, &tun.server_tag);
                let count = {
                    let mut guard = self.tunnels.write();
                    guard.push(Arc::clone(&tun));
                    guard.len()
                };
                self.tunnel_ready_notify.notify_waiters();

                emit_tunnels(count);
                emit_active_tunnel(&diag_id, &proto_name, self.config.emit_diagnostic_notices);
                if let Some((edge_ip, edge_sni)) = cdn_edge_opt {
                    emit_cdn_fronting_scan_found(
                        &edge_ip,
                        &edge_sni,
                        self.config.emit_diagnostic_notices,
                    );
                }
                continue;
            }

            let now = tokio::time::Instant::now();
            if let Some(until) = fill_backoff_until {
                if now >= until {
                    fill_backoff_until = None;
                }
            }

            // Fill remaining pool slots in the background without blocking active tunnels.
            if alive_count < target_pool && pool_fill.is_none() && fill_backoff_until.is_none() {
                let exclude_tags: Vec<String> = self
                    .tunnels
                    .read()
                    .iter()
                    .filter(|t| !t.ssh_handle.is_closed())
                    .map(|t| t.server_tag.clone())
                    .collect();
                let fill_tok = cancel.child();
                *self.fill_cancel.lock() = fill_tok.clone();
                let cfg_c = self.config.clone();
                let dialer_c = Arc::clone(&dialer);
                let pool_notify_c = Arc::clone(&self.pool_event_notify);
                let tok_c = fill_tok.clone();
                let handle = tokio::spawn(async move {
                    Self::establish_one_tunnel_with(
                        cfg_c,
                        tok_c,
                        dialer_c,
                        pool_notify_c,
                        exclude_tags,
                        alive_count,
                    )
                    .await
                });
                pool_fill = Some((fill_tok, handle));
            }

            let backoff_deadline = fill_backoff_until;
            tokio::select! {
                _ = cancel.cancelled() => {
                    break;
                }
                _ = self.reconnect_notify.notified() => {
                    let _ = self.prune_closed_tunnels();
                }
                _ = self.pool_event_notify.notified() => {
                    let _ = self.prune_closed_tunnels();
                }
                fill_res = async {
                    match pool_fill.as_mut() {
                        Some((_, h)) => h.await,
                        None => std::future::pending().await,
                    }
                }, if pool_fill.is_some() => {
                    let (fill_tok, _) = pool_fill.take().unwrap();
                    match fill_res {
                        Ok(Some((tun, cdn_edge_opt))) => {
                            if cancel.is_cancelled() || fill_tok.is_cancelled() || tun.ssh_handle.is_closed() {
                                Self::spawn_disconnect(&tun.ssh_handle);
                            } else {
                                let diag_id = tun.server_tag.chars().take(8).collect::<String>();
                                let proto_name = tun.protocol.clone();
                                promote_server_entry(&self.config, &tun.server_tag);
                                let count = {
                                    let mut guard = self.tunnels.write();
                                    guard.retain(|t| !t.ssh_handle.is_closed());
                                    if guard.len() < target_pool {
                                        guard.push(Arc::clone(&tun));
                                    } else {
                                        Self::spawn_disconnect(&tun.ssh_handle);
                                    }
                                    guard.len()
                                };
                                self.tunnel_ready_notify.notify_waiters();
                                emit_tunnels(count);
                                emit_active_tunnel(&diag_id, &proto_name, self.config.emit_diagnostic_notices);
                                if let Some((edge_ip, edge_sni)) = cdn_edge_opt {
                                    emit_cdn_fronting_scan_found(
                                        &edge_ip,
                                        &edge_sni,
                                        self.config.emit_diagnostic_notices,
                                    );
                                }
                            }
                            fill_backoff_until = None;
                        }
                        _ => {
                            if !cancel.is_cancelled() && !fill_tok.is_cancelled() {
                                fill_backoff_until = Some(tokio::time::Instant::now() + Duration::from_secs(3));
                            }
                        }
                    }
                }
                _ = async {
                    match backoff_deadline {
                        Some(d) => tokio::time::sleep_until(d).await,
                        None => std::future::pending().await,
                    }
                }, if backoff_deadline.is_some() => {
                    fill_backoff_until = None;
                }
                _ = ka_tick.tick() => {
                    let snapshot: Vec<Arc<ActiveTunnel>> = self.tunnels.read().clone();
                    let mut ka_set = tokio::task::JoinSet::new();
                    for tun in snapshot {
                        ka_set.spawn(async move {
                            if tun.ssh_handle.is_closed() {
                                return (tun, false);
                            }
                            let ka = tokio::time::timeout(
                                Duration::from_secs(10),
                                tun.ssh_handle.send_global_request("keepalive@openssh.com", true, Vec::new()),
                            )
                            .await;
                            let alive = matches!(ka, Ok(Ok(_)) | Ok(Err(russh::Error::RequestDenied)));
                            (tun, alive)
                        });
                    }
                    let mut cancelled = false;
                    while !ka_set.is_empty() {
                        tokio::select! {
                            _ = cancel.cancelled() => {
                                ka_set.abort_all();
                                cancelled = true;
                                break;
                            }
                            res = ka_set.join_next() => {
                                if let Some(Ok((tun, false))) = res {
                                    self.invalidate_tunnel(&tun);
                                }
                            }
                        }
                    }
                    if cancelled {
                        break;
                    }
                }
            }
        }

        if let Some((tok, handle)) = pool_fill.take() {
            tok.cancel();
            handle.abort();
        }
        self.fill_cancel.lock().cancel();
        let old = std::mem::take(&mut *self.tunnels.write());
        self.running.store(false, Ordering::Release);
        self.tunnel_ready_notify.notify_waiters();
        if !old.is_empty() {
            emit_tunnels(0);
            for tun in old {
                let _ = tokio::time::timeout(
                    Duration::from_millis(250),
                    tun.ssh_handle.disconnect(russh::Disconnect::ByApplication, "", ""),
                )
                .await;
            }
        }
    }

    fn resolve_dialer(&self) -> Result<Arc<dyn Dialer>, PsiphonError> {
        let base: Arc<dyn Dialer> = self
            .custom_dialer
            .clone()
            .unwrap_or_else(|| Arc::new(SystemDialer::default()));
        let proxy_url = self.config.upstream_proxy_url.trim();
        if proxy_url.is_empty() {
            return Ok(base);
        }

        let parsed = Url::parse(proxy_url)
            .map_err(|e| PsiphonError::Config(format!("invalid UpstreamProxyURL: {e}")))?;
        let host = parsed
            .host_str()
            .ok_or_else(|| PsiphonError::Config("UpstreamProxyURL missing host".into()))?;
        let port = parsed.port().unwrap_or(1080);
        let server_sa = {
            let sa = Socksaddr::parse(&format!("{host}:{port}"));
            if sa.host == SocksHost::Empty {
                Socksaddr {
                    host: SocksHost::Fqdn(host.to_string()),
                    port,
                }
            } else {
                sa
            }
        };
        let username = parsed.username().to_string();
        let password = parsed.password().unwrap_or("").to_string();

        let shared_base = SharedDialer(base);
        match parsed.scheme() {
            "socks5" | "socks" => Ok(Arc::new(SocksClient::new(
                shared_base,
                server_sa,
                SocksVersion::V5,
                username,
                password,
            ))),
            "socks4a" => Ok(Arc::new(SocksClient::new(
                shared_base,
                server_sa,
                SocksVersion::V4a,
                username,
                password,
            ))),
            "socks4" => Ok(Arc::new(SocksClient::new(
                shared_base,
                server_sa,
                SocksVersion::V4,
                username,
                password,
            ))),
            "http" => Ok(Arc::new(HttpProxyClient::new(
                shared_base,
                HttpProxyClientOptions {
                    server: server_sa,
                    username,
                    password,
                    host_override: None,
                    path: None,
                    headers: BTreeMap::new(),
                },
            ))),
            other => Err(PsiphonError::Config(format!(
                "unsupported UpstreamProxyURL scheme: {other}"
            ))),
        }
    }

    async fn establish_one_tunnel_with(
        config: Config,
        cancel: CancelToken,
        dialer: Arc<dyn Dialer>,
        pool_event_notify: Arc<Notify>,
        exclude_tags: Vec<String>,
        established_count: usize,
    ) -> Option<(Arc<ActiveTunnel>, Option<(String, String)>)> {
        let mut rsl_fetched_once = false;
        loop {
            if cancel.is_cancelled() {
                return None;
            }
            let mut candidates = candidate_server_entries(&config).ok()?;
            if candidates.is_empty() && !config.disable_remote_server_list_fetcher {
                if fetch_remote_server_list(&config, &dialer, &cancel).await.is_ok() {
                    rsl_fetched_once = true;
                    candidates = candidate_server_entries(&config).ok()?;
                }
            }
            if candidates.is_empty() {
                tokio::select! {
                    _ = cancel.cancelled() => return None,
                    _ = tokio::time::sleep(Duration::from_millis(if rsl_fetched_once { 250 } else { 1500 })) => continue,
                }
            }

            // Prefer servers not already connected in the pool while keeping duplicates as fallback.
            if !exclude_tags.is_empty() {
                candidates.sort_by_key(|entry| exclude_tags.iter().any(|t| t == &entry.tag));
            }

            // Interleave candidate servers across protocol rounds so the parallel worker pool races
            // distinct Psiphon servers simultaneously rather than pinning all workers onto `candidates[0]`.
            let per_candidate_protos: Vec<Vec<String>> = candidates
                .iter()
                .enumerate()
                .map(|(cand_idx, entry)| {
                    config
                        .effective_protocols(cand_idx)
                        .into_iter()
                        .filter(|proto| entry.supports_protocol(proto))
                        .collect()
                })
                .collect();
            let max_rounds = per_candidate_protos
                .iter()
                .map(Vec::len)
                .max()
                .unwrap_or(0);
            let mut work_queue: Vec<(ServerEntry, String)> = Vec::new();
            for round in 0..max_rounds {
                for (entry, protos) in candidates.iter().zip(per_candidate_protos.iter()) {
                    if let Some(proto) = protos.get(round) {
                        work_queue.push((entry.clone(), proto.clone()));
                    }
                }
            }

            // Concurrent worker pool (`controller.go` `ConnectionWorkerPoolSize` parity: up to 4 parallel dials)
            let worker_limit = if config.connection_worker_pool_size == 0 {
                4
            } else {
                config.connection_worker_pool_size.clamp(1, 8)
            };
            let cfg_arc = Arc::new(config.clone());
            let batch_cancel = cancel.child();
            let mut set = tokio::task::JoinSet::new();
            let mut next_idx = 0usize;

            let spawn_next = |set: &mut tokio::task::JoinSet<
                Result<(ActiveTunnel, Option<(String, String)>), PsiphonError>,
            >,
                              idx: &mut usize|
             -> bool {
                if *idx >= work_queue.len() {
                    return false;
                }
                let (entry, proto) = work_queue[*idx].clone();
                *idx += 1;
                let cfg = Arc::clone(&cfg_arc);
                let dialer_c = Arc::clone(&dialer);
                let pool_notify_c = Arc::clone(&pool_event_notify);
                let tok = batch_cancel.child();
                set.spawn(async move {
                    let res = tokio::time::timeout(
                        Duration::from_secs(12),
                        Self::try_connect_entry_with_cfg(
                            &cfg,
                            &tok,
                            dialer_c,
                            &entry,
                            &proto,
                            pool_notify_c,
                            established_count,
                        ),
                    )
                    .await;
                    tok.cancel();
                    match res {
                        Ok(r) => r,
                        Err(_) => Err(PsiphonError::Ssh(format!("connect timeout ({proto})"))),
                    }
                });
                true
            };

            while set.len() < worker_limit && spawn_next(&mut set, &mut next_idx) {}

            while !set.is_empty() {
                let joined = tokio::select! {
                    _ = cancel.cancelled() => {
                        batch_cancel.cancel();
                        set.abort_all();
                        return None;
                    }
                    res = set.join_next() => res,
                };
                match joined {
                    Some(Ok(Ok((tun, cdn_edge)))) => {
                        batch_cancel.cancel();
                        set.abort_all();
                        return Some((Arc::new(tun), cdn_edge));
                    }
                    Some(_) => {
                        let _ = spawn_next(&mut set, &mut next_idx);
                    }
                    None => break,
                }
            }

            if !rsl_fetched_once && !config.disable_remote_server_list_fetcher {
                let _ = fetch_remote_server_list(&config, &dialer, &cancel).await;
                rsl_fetched_once = true;
            }

            tokio::select! {
                _ = cancel.cancelled() => return None,
                _ = tokio::time::sleep(Duration::from_millis(200)) => {}
            }
        }
    }

    async fn try_connect_entry_with_cfg(
        config: &Config,
        cancel: &CancelToken,
        dialer: Arc<dyn Dialer>,
        entry: &ServerEntry,
        proto: &str,
        pool_event_notify: Arc<Notify>,
        established_count: usize,
    ) -> Result<(ActiveTunnel, Option<(String, String)>), PsiphonError> {
        let (outer_stream, cdn_edge) =
            Self::open_protocol_transport_with_cfg(config, cancel, dialer, entry, proto).await?;

        let ssh_ready_stream: BoxStream = if tunnel_protocol_uses_ossh(proto) {
            Box::new(OsshStream::new_client(outer_stream, &entry.ssh_obfuscated_key))
        } else {
            outer_stream
        };
        let buffered_stream = tokio::io::BufReader::with_capacity(64 * 1024, ssh_ready_stream);

        let expected_hk = if entry.ssh_host_key.is_empty() {
            Vec::new()
        } else {
            BASE64_STD
                .decode(entry.ssh_host_key.trim())
                .map_err(|e| PsiphonError::Ssh(format!("decode sshHostKey: {e}")))?
        };

        let window_size = config.effective_ssh_window_size();
        let ssh_cfg = Arc::new(russh::client::Config {
            window_size,
            maximum_packet_size: 32_768,
            inactivity_timeout: Some(Duration::from_secs(120)),
            ..Default::default()
        });
        let disconnect_notify = Arc::new(Notify::new());
        let peer_window = Arc::new(AtomicU32::new(0));
        let peer_max_packet = Arc::new(AtomicU32::new(0));
        let handler = PsiphonSshHandler {
            expected_host_key: expected_hk,
            disconnect_notify: Arc::clone(&disconnect_notify),
            pool_event_notify,
            peer_window: Arc::clone(&peer_window),
            peer_max_packet: Arc::clone(&peer_max_packet),
        };

        let mut handle = russh::client::connect_stream(ssh_cfg, buffered_stream, handler)
            .await
            .map_err(|e| PsiphonError::Ssh(format!("SSH connect ({proto}): {e}")))?;

        let pw_json = serde_json::to_string(&SshPasswordPayload {
            session_id: config.session_id.clone(),
            ssh_password: entry.ssh_password.clone(),
            client_capabilities: vec!["server-requests".into()],
            sponsor_id: config.sponsor_id.clone(),
        })
        .map_err(|e| PsiphonError::Ssh(format!("marshal SSHPasswordPayload: {e}")))?;

        let auth_ok = handle
            .authenticate_password(&entry.ssh_username, pw_json)
            .await
            .map_err(|e| PsiphonError::Ssh(format!("SSH auth ({proto}): {e}")))?;
        if !auth_ok {
            return Err(PsiphonError::Ssh("SSH password rejected".into()));
        }

        // 1:1 Go `tunnel.Activate` -> `NewServerContext` -> `doHandshakeRequest` parity:
        // Real `psiphond` servers reject all `direct-tcpip` channels with `AdministrativelyProhibited`
        // until `"psiphon-handshake"` succeeds (`server/api.go:334-360`).
        let supports_ssh_api = entry.capabilities.iter().any(|c| c == "ssh-api-requests");
        if !config.disable_api && supports_ssh_api {
            let prop_id = if config.propagation_channel_id.trim().is_empty() {
                "FFFFFFFFFFFFFFFF"
            } else {
                config.propagation_channel_id.trim()
            };
            let sponsor_id = if config.sponsor_id.trim().is_empty() {
                "FFFFFFFFFFFFFFFF"
            } else {
                config.sponsor_id.trim()
            };
            let client_ver = {
                let v = config.client_version.trim();
                if v.is_empty() || !v.bytes().all(|b| b.is_ascii_digit()) {
                    "0"
                } else {
                    v
                }
            };
            let client_plat = {
                let p = config.client_platform.trim();
                if p.is_empty() {
                    default_psiphon_client_platform().to_string()
                } else {
                    p.split_whitespace().collect::<Vec<_>>().join("_")
                }
            };

            let mut params = serde_json::Map::new();
            params.insert("propagation_channel_id".into(), prop_id.into());
            params.insert("sponsor_id".into(), sponsor_id.into());
            params.insert("client_version".into(), client_ver.into());
            params.insert("client_platform".into(), client_plat.into());
            params.insert(
                "relay_protocol".into(),
                tunnel_protocol_base(proto).into(),
            );
            params.insert(
                "established_tunnels_count".into(),
                established_count.to_string().into(),
            );
            params.insert("authorizations".into(), serde_json::Value::Array(Vec::new()));
            if !entry.web_server_secret.trim().is_empty() {
                params.insert(
                    "server_secret".into(),
                    entry.web_server_secret.trim().into(),
                );
            }
            let egress = config.egress_region.trim();
            if is_two_upper_ascii(egress) {
                params.insert("egress_region".into(), egress.into());
            }
            let srv_reg = entry.region.trim();
            if is_two_upper_ascii(srv_reg) {
                params.insert("server_entry_region".into(), srv_reg.into());
            }
            let srv_src = entry.local_source.trim();
            if matches!(
                srv_src,
                "EMBEDDED" | "REMOTE" | "DISCOVERY" | "TARGET" | "OBFUSCATED" | "EXCHANGED"
            ) {
                params.insert("server_entry_source".into(), srv_src.into());
            }

            let mut req_params_diag_map = params.clone();
            if req_params_diag_map.contains_key("server_secret") {
                req_params_diag_map.insert("server_secret".into(), "<redacted>".into());
            }
            let req_params_diag = serde_json::Value::Object(req_params_diag_map);
            let req_bytes = serde_json::to_vec(&serde_json::Value::Object(params))
                .map_err(|e| PsiphonError::Ssh(format!("marshal psiphon-handshake: {e}")))?;

            let hs_res = tokio::select! {
                _ = cancel.cancelled() => {
                    return Err(PsiphonError::Ssh("psiphon-handshake cancelled".into()));
                }
                r = tokio::time::timeout(
                    Duration::from_secs(15),
                    handle.send_global_request("psiphon-handshake", true, req_bytes),
                ) => r,
            };
            let resp_opt = match hs_res {
                Ok(Ok(opt)) => opt,
                Ok(Err(e)) => {
                    emit_notice(
                        "HandshakeDiag",
                        serde_json::json!({
                            "tag": entry.tag.chars().take(8).collect::<String>(),
                            "ip": entry.ip_address,
                            "region": entry.region,
                            "proto": proto,
                            "supports_ssh_api": supports_ssh_api,
                            "disable_api": config.disable_api,
                            "disable_tactics": config.disable_tactics,
                            "req": req_params_diag,
                            "status": "err",
                            "error": e.to_string(),
                        }),
                        false,
                        true,
                    );
                    return Err(PsiphonError::Ssh(format!("psiphon-handshake failed: {e}")));
                }
                Err(_) => {
                    emit_notice(
                        "HandshakeDiag",
                        serde_json::json!({
                            "tag": entry.tag.chars().take(8).collect::<String>(),
                            "ip": entry.ip_address,
                            "region": entry.region,
                            "proto": proto,
                            "supports_ssh_api": supports_ssh_api,
                            "disable_api": config.disable_api,
                            "disable_tactics": config.disable_tactics,
                            "req": req_params_diag,
                            "status": "timeout",
                        }),
                        false,
                        true,
                    );
                    return Err(PsiphonError::Ssh("psiphon-handshake timed out".into()));
                }
            };
            match resp_opt {
                Some(resp_bytes) => match serde_json::from_slice::<serde_json::Value>(&resp_bytes) {
                    Ok(mut hs_val) => {
                        if let Some(arr) = hs_val
                            .get("encoded_server_list")
                            .and_then(|v| v.as_array())
                        {
                            let lines: Vec<&str> = arr.iter().filter_map(|v| v.as_str()).collect();
                            if !lines.is_empty() {
                                let joined = lines.join("\n");
                                let _ = import_server_entry_lines(config, &joined, "DISCOVERY", false);
                            }
                        }
                        if let Some(obj) = hs_val.as_object_mut() {
                            if let Some(v) = obj.get("encoded_server_list").and_then(|v| v.as_array()) {
                                let n = v.len();
                                obj.insert(
                                    "encoded_server_list".into(),
                                    serde_json::Value::String(format!("<{n} entries>")),
                                );
                            }
                            if let Some(arr) = obj.get_mut("homepages").and_then(|v| v.as_array_mut()) {
                                for item in arr.iter_mut() {
                                    if let Some(u) = item.as_str() {
                                        *item = serde_json::Value::String(redact_url_secret(u));
                                    }
                                }
                            }
                        }
                        emit_notice(
                            "HandshakeDiag",
                            serde_json::json!({
                                "tag": entry.tag.chars().take(8).collect::<String>(),
                                "ip": entry.ip_address,
                                "region": entry.region,
                                "proto": proto,
                                "supports_ssh_api": supports_ssh_api,
                                "disable_api": config.disable_api,
                                "disable_tactics": config.disable_tactics,
                                "req": req_params_diag,
                                "status": "ok",
                                "resp_len": resp_bytes.len(),
                                "resp": hs_val,
                            }),
                            false,
                            true,
                        );
                    }
                    Err(e) => {
                        let preview: String = String::from_utf8_lossy(&resp_bytes)
                            .chars()
                            .take(300)
                            .collect();
                        emit_notice(
                            "HandshakeDiag",
                            serde_json::json!({
                                "tag": entry.tag.chars().take(8).collect::<String>(),
                                "ip": entry.ip_address,
                                "region": entry.region,
                                "proto": proto,
                                "supports_ssh_api": supports_ssh_api,
                                "disable_api": config.disable_api,
                                "disable_tactics": config.disable_tactics,
                                "req": req_params_diag,
                                "status": "bad_json",
                                "resp_len": resp_bytes.len(),
                                "error": e.to_string(),
                                "raw": preview,
                            }),
                            false,
                            true,
                        );
                    }
                },
                None => {
                    emit_notice(
                        "HandshakeDiag",
                        serde_json::json!({
                            "tag": entry.tag.chars().take(8).collect::<String>(),
                            "ip": entry.ip_address,
                            "region": entry.region,
                            "proto": proto,
                            "supports_ssh_api": supports_ssh_api,
                            "disable_api": config.disable_api,
                            "disable_tactics": config.disable_tactics,
                            "req": req_params_diag,
                            "status": "none",
                        }),
                        false,
                        true,
                    );
                }
            }
        } else {
            emit_notice(
                "HandshakeDiag",
                serde_json::json!({
                    "tag": entry.tag.chars().take(8).collect::<String>(),
                    "ip": entry.ip_address,
                    "region": entry.region,
                    "proto": proto,
                    "supports_ssh_api": supports_ssh_api,
                    "disable_api": config.disable_api,
                    "disable_tactics": config.disable_tactics,
                    "status": "skipped",
                }),
                false,
                true,
            );
        }

        Ok((
            ActiveTunnel {
                ssh_handle: Arc::new(handle),
                disconnect_notify,
                protocol: proto.to_string(),
                server_tag: entry.tag.clone(),
                in_flight: AtomicUsize::new(0),
                peer_window,
                peer_max_packet,
            },
            cdn_edge,
        ))
    }

    async fn open_protocol_transport_with_cfg(
        config: &Config,
        cancel: &CancelToken,
        dialer: Arc<dyn Dialer>,
        entry: &ServerEntry,
        proto: &str,
    ) -> Result<(BoxStream, Option<(String, String)>), PsiphonError> {
        if tunnel_protocol_uses_meek(proto) {
            return Self::open_meek_transport_with_cfg(config, cancel, dialer, entry, proto).await;
        }

        match proto {
            "SSH" => {
                let sa = Socksaddr::parse(&format!("{}:{}", entry.ip_address, entry.ssh_port));
                let s = dialer.dial_stream(cancel, &sa).await?;
                Ok((s, None))
            }
            "OSSH" => {
                let sa = Socksaddr::parse(&format!(
                    "{}:{}",
                    entry.ip_address, entry.ssh_obfuscated_port
                ));
                let s = dialer.dial_stream(cancel, &sa).await?;
                Ok((s, None))
            }
            "TLS-OSSH" => {
                let port = entry.effective_tls_ossh_port();
                let sa = Socksaddr::parse(&format!("{}:{port}", entry.ip_address));
                let raw = dialer.dial_stream(cancel, &sa).await?;
                let tls = TlsClientOptions {
                    server_name: "www.example.com".into(),
                    alpn: vec![b"http/1.1".to_vec()],
                    insecure: true,
                    utls_fingerprint: Some(UtlsFingerprint::Chrome),
                    force_boring: true,
                    ..Default::default()
                }
                .build()?;
                let ts = tls.connect(cancel, raw).await?;
                Ok((ts as BoxStream, None))
            }
            "SHADOWSOCKS-OSSH" => {
                let sa = Socksaddr::parse(&format!(
                    "{}:{}",
                    entry.ip_address, entry.ssh_shadowsocks_port
                ));
                let raw = dialer.dial_stream(cancel, &sa).await?;
                Ok((
                    Box::new(ShadowsocksOsshStream::new(raw, &entry.ssh_shadowsocks_key)),
                    None,
                ))
            }
            "QUIC-OSSH" => {
                let s = dial_quic_bidi_stream(
                    cancel,
                    &entry.ip_address,
                    entry.ssh_obfuscated_quic_port,
                    "www.example.com",
                )
                .await?;
                Ok((s, None))
            }
            other => Err(PsiphonError::Config(format!(
                "unsupported tunnel protocol: {other}"
            ))),
        }
    }

    async fn open_meek_transport_with_cfg(
        config: &Config,
        cancel: &CancelToken,
        dialer: Arc<dyn Dialer>,
        entry: &ServerEntry,
        proto: &str,
    ) -> Result<(BoxStream, Option<(String, String)>), PsiphonError> {
        let is_unfronted = proto.starts_with("UNFRONTED-MEEK");
        let is_http_plain = matches!(
            proto,
            "UNFRONTED-MEEK-OSSH" | "FRONTED-MEEK-HTTP-OSSH" | "FRONTED-MEEK-CDN-HTTP-OSSH"
        );
        let is_cdn = tunnel_protocol_uses_fronted_meek_cdn(proto);

        let mut dial_host = if is_unfronted {
            entry.ip_address.clone()
        } else {
            entry
                .fronting_dial_candidates()
                .into_iter()
                .next()
                .unwrap_or_else(|| entry.ip_address.clone())
        };
        let dial_port = if is_unfronted || entry.meek_server_port != 0 {
            if is_unfronted {
                entry.meek_server_port
            } else if is_http_plain {
                if entry.meek_server_port != 0 {
                    entry.meek_server_port
                } else {
                    80
                }
            } else if entry.meek_server_port != 0 {
                entry.meek_server_port
            } else {
                443
            }
        } else if is_http_plain {
            80
        } else {
            443
        };

        let host_header = if is_unfronted {
            entry.ip_address.clone()
        } else {
            let fh = entry.fronting_host();
            if fh.is_empty() {
                dial_host.clone()
            } else {
                fh.to_string()
            }
        };

        let mut sni_name = if entry.meek_fronting_disable_sni {
            String::new()
        } else {
            dial_host.clone()
        };
        let mut alpn = vec!["http/1.1".to_string()];
        let mut cdn_edge_used: Option<(String, String)> = None;

        if is_cdn
            && let Some((ov_addr, ov_sni, ov_alpn)) =
                Self::select_cdn_override_with_cfg(config, entry, &host_header)
        {
            dial_host = ov_addr.clone();
            sni_name = ov_sni.clone();
            if !ov_alpn.is_empty() {
                alpn = ov_alpn;
            }
            cdn_edge_used = Some((ov_addr, ov_sni));
        }

        let spec = MeekDialSpec {
            protocol: proto.to_string(),
            dial_host,
            dial_port,
            use_tls: !is_http_plain,
            sni_server_name: sni_name,
            alpn_protocols: alpn,
            skip_cert_verify: true,
            host_header,
            cookie_pubkey_b64: entry.meek_cookie_encryption_public_key.clone(),
            meek_obfuscated_key: entry.meek_obfuscated_key.clone(),
            payload_padding: false,
        };
        let stream = dial_meek_stream(cancel, dialer, spec).await?;
        Ok((stream, cdn_edge_used))
    }

    fn select_cdn_override_with_cfg(
        config: &Config,
        entry: &ServerEntry,
        host_header: &str,
    ) -> Option<(String, String, Vec<String>)> {
        let mut cands = entry.fronting_dial_candidates();
        if cands.is_empty() && !entry.ip_address.is_empty() {
            cands.push(entry.ip_address.clone());
        }

        for ov in &config.fronted_meek_dial_overrides {
            if ov.matches(&entry.fronting_provider_id, &cands, host_header)
                && let Some(addr) = ov.dial_addresses.first()
            {
                let sni = resolve_override_sni(ov, addr);
                return Some((addr.clone(), sni, ov.alpn_protocols.clone()));
            }
        }

        if config.fronted_meek_cdn_scan_use_built_in_spec {
            for set in BUILTIN_CDN_SCAN_SETS {
                let selected = config.fronted_meek_cdn_scan_built_in_sets.is_empty()
                    || config.fronted_meek_cdn_scan_built_in_sets.iter().any(|w| {
                        let clean = w.trim().trim_start_matches("built-in-");
                        clean.eq_ignore_ascii_case(set.short_name)
                    });
                if !selected {
                    continue;
                }
                if let Some(&first_ip_or_cidr) = set.ip_candidates.first() {
                    let ip_only = first_ip_or_cidr.split('/').next().unwrap_or(first_ip_or_cidr);
                    let sni = set.sni_server_names.first().copied().unwrap_or("");
                    return Some((
                        ip_only.to_string(),
                        sni.to_string(),
                        vec!["http/1.1".into()],
                    ));
                }
            }
        }
        None
    }
}

fn resolve_override_sni(ov: &FrontedMeekDialOverride, addr: &str) -> String {
    if ov.disable_sni {
        String::new()
    } else if !ov.sni_server_name.is_empty() {
        ov.sni_server_name.clone()
    } else if addr.parse::<IpAddr>().is_ok() {
        String::new()
    } else {
        addr.to_string()
    }
}

#[derive(Debug)]
struct SkipQuicCertVerifier(Arc<rustls::crypto::CryptoProvider>);

impl ServerCertVerifier for SkipQuicCertVerifier {
    fn verify_server_cert(
        &self,
        _end_entity: &CertificateDer<'_>,
        _intermediates: &[CertificateDer<'_>],
        _server_name: &ServerName<'_>,
        _ocsp_response: &[u8],
        _now: UnixTime,
    ) -> Result<ServerCertVerified, RustlsError> {
        Ok(ServerCertVerified::assertion())
    }

    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, RustlsError> {
        rustls::crypto::verify_tls12_signature(
            message,
            cert,
            dss,
            &self.0.signature_verification_algorithms,
        )
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, RustlsError> {
        rustls::crypto::verify_tls13_signature(
            message,
            cert,
            dss,
            &self.0.signature_verification_algorithms,
        )
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.0.signature_verification_algorithms.supported_schemes()
    }
}

struct QuinnBiStream {
    _endpoint: quinn::Endpoint,
    _conn: quinn::Connection,
    send: quinn::SendStream,
    recv: quinn::RecvStream,
}

impl AsyncRead for QuinnBiStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.recv).poll_read(cx, buf)
    }
}

impl AsyncWrite for QuinnBiStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        match Pin::new(&mut self.send).poll_write(cx, buf) {
            Poll::Ready(Ok(n)) => Poll::Ready(Ok(n)),
            Poll::Ready(Err(e)) => Poll::Ready(Err(std::io::Error::other(e.to_string()))),
            Poll::Pending => Poll::Pending,
        }
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.send).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.send).poll_shutdown(cx)
    }
}

impl AsyncStream for QuinnBiStream {}

async fn dial_quic_bidi_stream(
    cancel: &CancelToken,
    ip_str: &str,
    port: u16,
    sni: &str,
) -> Result<BoxStream, PsiphonError> {
    let ip: IpAddr = ip_str
        .parse()
        .map_err(|e| PsiphonError::Obfuscator(format!("QUIC target IP: {e}")))?;
    let target = SocketAddr::new(ip, port);

    let provider = Arc::new(rustls::crypto::ring::default_provider());
    let mut tls_cfg = rustls::ClientConfig::builder_with_provider(provider.clone())
        .with_protocol_versions(&[&rustls::version::TLS13])
        .map_err(|e| PsiphonError::Obfuscator(format!("QUIC TLS13: {e}")))?
        .dangerous()
        .with_custom_certificate_verifier(Arc::new(SkipQuicCertVerifier(provider)))
        .with_no_client_auth();
    tls_cfg.alpn_protocols = vec![b"h3".to_vec()];

    let quic_crypto = quinn::crypto::rustls::QuicClientConfig::try_from(tls_cfg)
        .map_err(|e| PsiphonError::Obfuscator(format!("QuicClientConfig: {e}")))?;
    let client_cfg = quinn::ClientConfig::new(Arc::new(quic_crypto));

    let bind_addr = match ip {
        IpAddr::V4(_) => SocketAddr::new(IpAddr::V4(Ipv4Addr::UNSPECIFIED), 0),
        IpAddr::V6(_) => SocketAddr::new(IpAddr::V6(Ipv6Addr::UNSPECIFIED), 0),
    };
    let std_sock = UdpSocket::bind(bind_addr)?;
    std_sock.set_nonblocking(true)?;
    let rt = quinn::default_runtime()
        .ok_or_else(|| PsiphonError::Obfuscator("no Tokio runtime".into()))?;
    let mut endpoint = quinn::Endpoint::new(quinn::EndpointConfig::default(), None, std_sock, rt)
        .map_err(|e| PsiphonError::Obfuscator(format!("quinn endpoint: {e}")))?;
    endpoint.set_default_client_config(client_cfg);

    let connecting = endpoint
        .connect(target, sni)
        .map_err(|e| PsiphonError::Obfuscator(format!("quinn connect: {e}")))?;
    let conn = tokio::select! {
        res = connecting => res.map_err(|e| PsiphonError::Obfuscator(format!("quinn handshake: {e}")))?,
        _ = cancel.cancelled() => return Err(PsiphonError::Obfuscator("QUIC cancelled".into())),
    };
    let (send, recv) = conn
        .open_bi()
        .await
        .map_err(|e| PsiphonError::Obfuscator(format!("QUIC open_bi: {e}")))?;
    Ok(Box::new(QuinnBiStream {
        _endpoint: endpoint,
        _conn: conn,
        send,
        recv,
    }))
}

/// Redact `secret=<value>` query parameters in URLs before writing diagnostic logs.
pub fn redact_url_secret(url: &str) -> String {
    let Some(qpos) = url.find('?') else {
        return url.to_string();
    };
    let (base, rest) = url.split_at(qpos + 1);
    let (query, frag) = match rest.find('#') {
        Some(f) => (&rest[..f], &rest[f..]),
        None => (rest, ""),
    };
    let mut changed = false;
    let parts: Vec<String> = query
        .split('&')
        .map(|kv| {
            if let Some((k, _)) = kv.split_once('=') {
                if k.eq_ignore_ascii_case("secret") {
                    changed = true;
                    return format!("{k}=<redacted>");
                }
            }
            kv.to_string()
        })
        .collect();
    if !changed {
        return url.to_string();
    }
    format!("{base}{}{frag}", parts.join("&"))
}

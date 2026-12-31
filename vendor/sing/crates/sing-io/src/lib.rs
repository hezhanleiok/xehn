//! Tokio async-first network stream, datagram, Happy Eyeballs dialer, UDP NAT,
//! idle-timeout packet conn, and zero-copy relay primitives (`common/network`, `bufio`, `canceler`, `udpnat2`).

use std::collections::HashMap;
use std::future::Future;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::{Duration, Instant};

use async_trait::async_trait;
use parking_lot::{Mutex, RwLock};
use sing_core::{preferred_stream_buffer_size, CancelToken, PacketBuf, Socksaddr};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, ReadBuf};
use tokio::sync::mpsc;

pub const DEFAULT_FALLBACK_DELAY: Duration = Duration::from_millis(300);
pub const ERR_PACKET_TOO_BIG: &str = "packet too big";

/// Constructs an MTU/datagram oversize error (`network.ErrPacketTooBig`, `8badbba`).
pub fn err_packet_too_big() -> io::Error {
    io::Error::new(io::ErrorKind::InvalidInput, ERR_PACKET_TOO_BIG)
}

/// Returns `true` if `err` represents `ErrPacketTooBig` (`8badbba`).
pub fn is_packet_too_big(err: &io::Error) -> bool {
    err.to_string().contains(ERR_PACKET_TOO_BIG)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum NetworkProtocol {
    Tcp,
    Udp,
    Icmp,
}

impl NetworkProtocol {
    pub fn parse(name: &str) -> io::Result<Self> {
        if name.eq_ignore_ascii_case("tcp")
            || name.eq_ignore_ascii_case("tcp4")
            || name.eq_ignore_ascii_case("tcp6")
        {
            Ok(Self::Tcp)
        } else if name.eq_ignore_ascii_case("udp")
            || name.eq_ignore_ascii_case("udp4")
            || name.eq_ignore_ascii_case("udp6")
        {
            Ok(Self::Udp)
        } else if name.eq_ignore_ascii_case("icmp")
            || name.eq_ignore_ascii_case("icmp4")
            || name.eq_ignore_ascii_case("icmp6")
        {
            Ok(Self::Icmp)
        } else {
            Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("unknown network: {name}"),
            ))
        }
    }

    pub const fn as_str(&self) -> &'static str {
        match self {
            Self::Tcp => "tcp",
            Self::Udp => "udp",
            Self::Icmp => "icmp",
        }
    }
}

/// Core Tokio async byte-stream trait (`net.Conn` / `N.ExtendedConn` async equivalent).
pub trait AsyncStream: AsyncRead + AsyncWrite + Unpin + Send + Sync + 'static {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        Ok(Socksaddr::empty())
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        Ok(Socksaddr::empty())
    }

    /// Returns `true` if the first write performs lazy protocol handshake (0-RTT `N.EarlyConn`).
    fn need_handshake_for_write(&self) -> bool {
        false
    }
}

pub type BoxStream = Box<dyn AsyncStream>;

impl AsyncStream for tokio::net::TcpStream {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        tokio::net::TcpStream::local_addr(self).map(Socksaddr::from_socket_addr)
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        tokio::net::TcpStream::peer_addr(self).map(Socksaddr::from_socket_addr)
    }
}

impl AsyncStream for tokio::io::DuplexStream {}

impl AsyncStream for Box<dyn AsyncStream> {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        (**self).local_addr()
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        (**self).remote_addr()
    }

    fn need_handshake_for_write(&self) -> bool {
        (**self).need_handshake_for_write()
    }
}

/// Core Tokio async datagram socket trait (`N.PacketConn` async equivalent).
#[async_trait]
pub trait AsyncPacketConn: Send + Sync + 'static {
    /// Reads one datagram into `buf` (appending into `buf.free_bytes_mut()`) and returns peer `Socksaddr`.
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr>;

    /// Sends `packet` (`packet.bytes()`) to `destination` (preserving FQDN when supported, `e06ab43`).
    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()>;

    fn local_addr(&self) -> io::Result<Socksaddr> {
        Ok(Socksaddr::empty())
    }

    /// Required front headroom bytes so callers can pre-allocate headers in-place without copying.
    fn front_headroom(&self) -> usize {
        0
    }

    /// Required rear headroom bytes (e.g. AEAD tags).
    fn rear_headroom(&self) -> usize {
        0
    }

    async fn close(&self) -> io::Result<()> {
        Ok(())
    }
}

pub type ArcPacketConn = Arc<dyn AsyncPacketConn>;

#[async_trait]
impl AsyncPacketConn for tokio::net::UdpSocket {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        if buf.free_len() == 0 {
            return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
        }
        let (n, peer) = self.recv_from(buf.free_bytes_mut()).await?;
        buf.advance_end(n);
        Ok(Socksaddr::from_socket_addr(peer))
    }

    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()> {
        if let Some(sa) = destination.socket_addr() {
            self.send_to(packet.bytes(), sa).await?;
            Ok(())
        } else {
            let host_port = destination.to_string();
            self.send_to(packet.bytes(), host_port.as_str()).await?;
            Ok(())
        }
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        tokio::net::UdpSocket::local_addr(self).map(Socksaddr::from_socket_addr)
    }
}

/// Core async outbound dialer contract (`N.Dialer` + `N.ParallelDialer` parity).
#[async_trait]
pub trait Dialer: Send + Sync + 'static {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<BoxStream>;

    async fn listen_packet(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<ArcPacketConn>;
}

/// Sequential address dialer (`network.DialSerial` parity + `52b6d87` empty-slice guard).
pub async fn dial_serial<D: Dialer + ?Sized>(
    dialer: &D,
    cancel: &CancelToken,
    addresses: &[IpAddr],
    port: u16,
) -> io::Result<BoxStream> {
    if addresses.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::AddrNotAvailable,
            "network: no destination addresses",
        ));
    }
    let mut last_err = None;
    for &ip in addresses {
        match dialer
            .dial_stream(cancel, &Socksaddr::from_ip(ip, port))
            .await
        {
            Ok(stream) => return Ok(stream),
            Err(e) => last_err = Some(e),
        }
    }
    Err(last_err.unwrap_or_else(|| io::Error::other("all serial dial attempts failed")))
}

/// Sequential UDP packet listener (`network.ListenSerial` parity + `52b6d87` empty-slice guard).
pub async fn listen_serial<D: Dialer + ?Sized>(
    dialer: &D,
    cancel: &CancelToken,
    addresses: &[IpAddr],
    port: u16,
) -> io::Result<(ArcPacketConn, IpAddr)> {
    if addresses.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::AddrNotAvailable,
            "network: no destination addresses",
        ));
    }
    let mut last_err = None;
    for &ip in addresses {
        match dialer
            .listen_packet(cancel, &Socksaddr::from_ip(ip, port))
            .await
        {
            Ok(conn) => return Ok((conn, ip)),
            Err(e) => last_err = Some(e),
        }
    }
    Err(last_err.unwrap_or_else(|| io::Error::other("all serial listen attempts failed")))
}

/// Happy Eyeballs (RFC 8305) staggered dual-stack dialer (`network.DialParallel` parity),
/// preserving Hiddify fixes:
/// - `804e650`: dials single address directly without spawning racing tasks;
/// - `371e9b8`: interleaves IPv6/IPv4 families and staggers attempts by `fallback_delay`;
/// - `90f8f35`: cancels losing attempt tokens without cancelling the winning connection's parent token!
pub async fn dial_parallel<D: Dialer + ?Sized>(
    dialer: &D,
    cancel: &CancelToken,
    addresses: &[IpAddr],
    port: u16,
    prefer_ipv6: bool,
    fallback_delay: Duration,
) -> io::Result<BoxStream> {
    if addresses.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::AddrNotAvailable,
            "no destination addresses",
        ));
    }
    if addresses.len() == 1 {
        return dialer
            .dial_stream(cancel, &Socksaddr::from_ip(addresses[0], port))
            .await;
    }

    let ordered = interleave_happy_eyeballs(addresses, prefer_ipv6);
    let delay = if fallback_delay.is_zero() {
        DEFAULT_FALLBACK_DELAY
    } else {
        fallback_delay
    };

    let mut attempt_tokens: Vec<CancelToken> = Vec::with_capacity(ordered.len());

    // We drive attempts concurrently via `FuturesUnordered`-style polling so `&D` doesn't even need `Arc`!
    type AttemptFut<'a> = Pin<Box<dyn Future<Output = (usize, io::Result<BoxStream>)> + Send + 'a>>;
    let mut active: Vec<AttemptFut<'_>> = Vec::new();
    let mut last_err: Option<io::Error> = None;

    // Launch first attempt immediately
    let tok0 = cancel.child();
    let dst0 = Socksaddr::from_ip(ordered[0], port);
    attempt_tokens.push(tok0.clone());
    active.push(Box::pin(async move {
        (0, dialer.dial_stream(&tok0, &dst0).await)
    }));
    let mut next_idx = 1usize;

    let stagger = tokio::time::sleep(delay);
    tokio::pin!(stagger);

    loop {
        if cancel.is_cancelled() {
            for t in &attempt_tokens {
                t.cancel();
            }
            return Err(io::Error::new(
                io::ErrorKind::Interrupted,
                cancel.cause().unwrap_or_else(|| "cancelled".to_string()),
            ));
        }

        if active.is_empty() && next_idx >= ordered.len() {
            return Err(last_err.unwrap_or_else(|| io::Error::other("all dial attempts failed")));
        }

        tokio::select! {
            _ = cancel.cancelled() => {
                for t in &attempt_tokens {
                    t.cancel();
                }
                return Err(io::Error::new(
                    io::ErrorKind::Interrupted,
                    cancel.cause().unwrap_or_else(|| "cancelled".to_string()),
                ));
            }
            _ = &mut stagger, if next_idx < ordered.len() => {
                let idx = next_idx;
                next_idx += 1;
                let tok = cancel.child();
                let dst = Socksaddr::from_ip(ordered[idx], port);
                attempt_tokens.push(tok.clone());
                active.push(Box::pin(async move {
                    (idx, dialer.dial_stream(&tok, &dst).await)
                }));
                stagger.as_mut().reset(tokio::time::Instant::now() + delay);
            }
            (finished_pos, (attempt_id, res)) = poll_any(&mut active), if !active.is_empty() => {
                std::mem::drop(active.swap_remove(finished_pos));
                match res {
                    Ok(stream) => {
                        // Cancel ONLY losing attempts (`90f8f35`), keeping `attempt_tokens[attempt_id]` alive!
                        for (i, tok) in attempt_tokens.iter().enumerate() {
                            if i != attempt_id {
                                tok.cancel();
                            }
                        }
                        return Ok(stream);
                    }
                    Err(e) => {
                        last_err = Some(e);
                        // Immediately trigger next staggered candidate when an attempt fails early
                        if next_idx < ordered.len() {
                            let idx = next_idx;
                            next_idx += 1;
                            let tok = cancel.child();
                            let dst = Socksaddr::from_ip(ordered[idx], port);
                            attempt_tokens.push(tok.clone());
                            active.push(Box::pin(async move {
                                (idx, dialer.dial_stream(&tok, &dst).await)
                            }));
                            stagger.as_mut().reset(tokio::time::Instant::now() + delay);
                        }
                    }
                }
            }
        }
    }
}

async fn poll_any<'a, T>(
    futs: &mut [Pin<Box<dyn Future<Output = T> + Send + 'a>>],
) -> (usize, T) {
    std::future::poll_fn(|cx| {
        for (i, f) in futs.iter_mut().enumerate() {
            if let Poll::Ready(val) = f.as_mut().poll(cx) {
                return Poll::Ready((i, val));
            }
        }
        Poll::Pending
    })
    .await
}

/// Interleaves primary and secondary address families (`[primary0, secondary0, primary1, ...]`).
pub fn interleave_happy_eyeballs(addresses: &[IpAddr], prefer_ipv6: bool) -> Vec<IpAddr> {
    let mut primary = Vec::new();
    let mut secondary = Vec::new();
    for &ip in addresses {
        if ip.is_ipv6() == prefer_ipv6 {
            primary.push(ip);
        } else {
            secondary.push(ip);
        }
    }
    let mut out = Vec::with_capacity(addresses.len());
    let mut p = primary.into_iter();
    let mut s = secondary.into_iter();
    loop {
        match (p.next(), s.next()) {
            (Some(a), Some(b)) => {
                out.push(a);
                out.push(b);
            }
            (Some(a), None) => out.push(a),
            (None, Some(b)) => out.push(b),
            (None, None) => break,
        }
    }
    out
}

/// Stream wrapper prepending buffered/pipelined handshake bytes (`bufio.NewCachedConn` + `dcc5d99`).
pub struct CachedStream<S> {
    inner: S,
    prefix: PacketBuf,
}

impl<S> CachedStream<S> {
    pub fn new(inner: S, prefix: PacketBuf) -> Self {
        Self { inner, prefix }
    }

    pub fn into_parts(self) -> (S, PacketBuf) {
        (self.inner, self.prefix)
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for CachedStream<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        if !self.prefix.is_empty() {
            let n = buf.remaining().min(self.prefix.len());
            buf.put_slice(&self.prefix.bytes()[..n]);
            self.prefix.advance(n);
            return Poll::Ready(Ok(()));
        }
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for CachedStream<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl<S: AsyncStream> AsyncStream for CachedStream<S> {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.local_addr()
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        self.inner.remote_addr()
    }
}

/// PacketConn wrapper yielding a pre-read first packet (`bufio.NewCachedPacketConn` parity).
pub struct CachedPacketConn {
    inner: ArcPacketConn,
    first: Mutex<Option<(PacketBuf, Socksaddr)>>,
}

impl CachedPacketConn {
    pub fn new(inner: ArcPacketConn, first_packet: PacketBuf, source: Socksaddr) -> Self {
        Self {
            inner,
            first: Mutex::new(Some((first_packet, source))),
        }
    }
}

#[async_trait]
impl AsyncPacketConn for CachedPacketConn {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        let cached = self.first.lock().take();
        if let Some((pkt, addr)) = cached {
            if buf.free_len() < pkt.len() {
                return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
            }
            buf.extend(pkt.len()).copy_from_slice(pkt.bytes());
            return Ok(addr);
        }
        self.inner.read_packet(buf).await
    }

    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()> {
        self.inner.write_packet(packet, destination).await
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.local_addr()
    }

    fn front_headroom(&self) -> usize {
        self.inner.front_headroom()
    }

    fn rear_headroom(&self) -> usize {
        self.inner.rear_headroom()
    }

    async fn close(&self) -> io::Result<()> {
        self.inner.close().await
    }
}

/// Idle-timeout packet connection (`canceler.TimeoutPacketConn`), faithfully implementing Hiddify's
/// exact deadline fix (`b40ea07`: session expires strictly `last_active + timeout` rather than up to `2 * timeout`).
pub struct TimeoutPacketConn {
    inner: ArcPacketConn,
    cancel: CancelToken,
    state: RwLock<TimeoutState>,
}

struct TimeoutState {
    timeout: Duration,
    last_active: Instant,
}

impl TimeoutPacketConn {
    pub fn new(parent: &CancelToken, inner: ArcPacketConn, timeout: Duration) -> (CancelToken, Self) {
        let token = parent.child();
        let conn = Self {
            inner,
            cancel: token.clone(),
            state: RwLock::new(TimeoutState {
                timeout,
                last_active: Instant::now(),
            }),
        };
        (token, conn)
    }

    pub fn touch(&self) {
        self.state.write().last_active = Instant::now();
    }

    pub fn set_timeout(&self, timeout: Duration) {
        self.state.write().timeout = timeout;
    }

    fn remaining_until_expiry(&self) -> Option<Duration> {
        let st = self.state.read();
        let deadline = st.last_active + st.timeout;
        deadline.checked_duration_since(Instant::now())
    }
}

#[async_trait]
impl AsyncPacketConn for TimeoutPacketConn {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        loop {
            let Some(wait_dur) = self.remaining_until_expiry() else {
                self.cancel.cancel_with_cause("udp idle timeout");
                return Err(io::Error::new(io::ErrorKind::TimedOut, "udp idle timeout"));
            };
            tokio::select! {
                _ = self.cancel.cancelled() => {
                    return Err(io::Error::new(io::ErrorKind::TimedOut, "cancelled"));
                }
                res = tokio::time::timeout(wait_dur, self.inner.read_packet(buf)) => {
                    match res {
                        Ok(Ok(addr)) => {
                            self.touch();
                            return Ok(addr);
                        }
                        Ok(Err(e)) => return Err(e),
                        Err(_elapsed) => {
                            // If a concurrent `write_packet` updated `last_active` while we waited,
                            // loop again for ONLY `last_active + timeout - now` (`b40ea07`!).
                            if self.remaining_until_expiry().is_none() {
                                self.cancel.cancel_with_cause("udp idle timeout");
                                return Err(io::Error::new(io::ErrorKind::TimedOut, "udp idle timeout"));
                            }
                        }
                    }
                }
            }
        }
    }

    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()> {
        self.inner.write_packet(packet, destination).await?;
        self.touch();
        Ok(())
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.local_addr()
    }

    fn front_headroom(&self) -> usize {
        self.inner.front_headroom()
    }

    fn rear_headroom(&self) -> usize {
        self.inner.rear_headroom()
    }

    async fn close(&self) -> io::Result<()> {
        self.cancel.cancel_with_cause("closed");
        self.inner.close().await
    }
}

/// Byte-counted stream wrapper (`network.CounterConn` parity).
pub struct CounterStream<S> {
    inner: S,
    rx_bytes: Arc<AtomicU64>,
    tx_bytes: Arc<AtomicU64>,
}

impl<S> CounterStream<S> {
    pub fn new(inner: S, rx_bytes: Arc<AtomicU64>, tx_bytes: Arc<AtomicU64>) -> Self {
        Self {
            inner,
            rx_bytes,
            tx_bytes,
        }
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for CounterStream<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let before = buf.filled().len();
        let poll = Pin::new(&mut self.inner).poll_read(cx, buf);
        if let Poll::Ready(Ok(())) = &poll {
            let delta = (buf.filled().len() - before) as u64;
            if delta > 0 {
                self.rx_bytes.fetch_add(delta, Ordering::Relaxed);
            }
        }
        poll
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for CounterStream<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        let poll = Pin::new(&mut self.inner).poll_write(cx, buf);
        if let Poll::Ready(Ok(n)) = &poll {
            if *n > 0 {
                self.tx_bytes.fetch_add(*n as u64, Ordering::Relaxed);
            }
        }
        poll
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl<S: AsyncStream> AsyncStream for CounterStream<S> {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.local_addr()
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        self.inner.remote_addr()
    }
}

/// Bidirectional stream relay (`bufio.CopyConn` parity), dynamically sizing transfer buffers
/// using `preferred_stream_buffer_size()` (honoring runtime low-memory mode `9dcb251`).
pub async fn copy_bidirectional_relay<A, B>(
    a: &mut A,
    b: &mut B,
    cancel: &CancelToken,
) -> io::Result<(u64, u64)>
where
    A: AsyncRead + AsyncWrite + Unpin + ?Sized,
    B: AsyncRead + AsyncWrite + Unpin + ?Sized,
{
    let buf_sz = preferred_stream_buffer_size();
    tokio::select! {
        _ = cancel.cancelled() => {
            Err(io::Error::new(
                io::ErrorKind::Interrupted,
                cancel.cause().unwrap_or_else(|| "relay cancelled".to_string()),
            ))
        }
        res = tokio::io::copy_bidirectional_with_sizes(a, b, buf_sz, buf_sz) => res,
    }
}

/// Return path writer for [`UdpNatService`] (`udpnat2` parity).
#[async_trait]
pub trait UdpNatWriter: Send + Sync + 'static {
    async fn write_return_packet(
        &self,
        packet: PacketBuf,
        source: &Socksaddr,
        destination: &Socksaddr,
    ) -> io::Result<()>;
}

/// Handler invoked when a new UDP NAT session is created (`N.UDPConnectionHandlerEx`).
#[async_trait]
pub trait UdpSessionHandler: Send + Sync + 'static {
    async fn on_new_udp_session(
        &self,
        cancel: CancelToken,
        conn: ArcPacketConn,
        source: Socksaddr,
        initial_destination: Socksaddr,
    );
}

struct NatSessionEntry {
    tx: mpsc::Sender<(PacketBuf, Socksaddr)>,
    cancel: CancelToken,
    last_seen: Arc<Mutex<Instant>>,
    closed: Arc<AtomicBool>,
}

struct NatSessionConn {
    source: Socksaddr,
    rx: tokio::sync::Mutex<mpsc::Receiver<(PacketBuf, Socksaddr)>>,
    writer: Arc<dyn UdpNatWriter>,
    last_seen: Arc<Mutex<Instant>>,
    closed: Arc<AtomicBool>,
    cancel: CancelToken,
}

#[async_trait]
impl AsyncPacketConn for NatSessionConn {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        let mut rx = self.rx.lock().await;
        tokio::select! {
            _ = self.cancel.cancelled() => {
                Err(io::Error::new(io::ErrorKind::BrokenPipe, "udp nat session closed"))
            }
            item = rx.recv() => {
                match item {
                    Some((pkt, dst)) => {
                        if buf.free_len() < pkt.len() {
                            return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
                        }
                        buf.extend(pkt.len()).copy_from_slice(pkt.bytes());
                        Ok(dst)
                    }
                    None => Err(io::Error::new(io::ErrorKind::BrokenPipe, "udp nat channel closed")),
                }
            }
        }
    }

    async fn write_packet(&self, packet: PacketBuf, source_remote: &Socksaddr) -> io::Result<()> {
        if self.closed.load(Ordering::Acquire) {
            return Err(io::Error::new(io::ErrorKind::BrokenPipe, "udp nat closed"));
        }
        // Outbound reply back to original `self.source` from `source_remote`;
        // refresh session expiry on successful replies (`879f831`)!
        self.writer
            .write_return_packet(packet, source_remote, &self.source)
            .await?;
        *self.last_seen.lock() = Instant::now();
        Ok(())
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        Ok(self.source.clone())
    }

    async fn close(&self) -> io::Result<()> {
        self.closed.store(true, Ordering::Release);
        self.cancel.cancel();
        Ok(())
    }
}

/// Async UDP NAT session demultiplexer (`common/udpnat2.Service` parity).
pub struct UdpNatService {
    parent_cancel: CancelToken,
    timeout: Duration,
    sessions: Arc<Mutex<HashMap<SocketAddr, Arc<NatSessionEntry>>>>,
    handler: Arc<dyn UdpSessionHandler>,
}

impl UdpNatService {
    pub fn new(
        parent_cancel: CancelToken,
        timeout: Duration,
        handler: Arc<dyn UdpSessionHandler>,
    ) -> Self {
        assert!(!timeout.is_zero(), "udpnat timeout must be non-zero");
        Self {
            parent_cancel,
            timeout,
            sessions: Arc::new(Mutex::new(HashMap::new())),
            handler,
        }
    }

    pub fn feed_packet(
        &self,
        packet: PacketBuf,
        source: Socksaddr,
        destination: Socksaddr,
        writer: Arc<dyn UdpNatWriter>,
    ) {
        let Some(key) = source.socket_addr() else {
            return;
        };
        let entry = {
            let mut map = self.sessions.lock();
            if let Some(existing) = map.get(&key) {
                if !existing.closed.load(Ordering::Acquire)
                    && existing.last_seen.lock().elapsed() <= self.timeout
                {
                    *existing.last_seen.lock() = Instant::now();
                    Some(Arc::clone(existing))
                } else {
                    existing.cancel.cancel();
                    map.remove(&key);
                    None
                }
            } else {
                None
            }
            .unwrap_or_else(|| {
                let (tx, rx) = mpsc::channel(64);
                let session_cancel = self.parent_cancel.child();
                let closed = Arc::new(AtomicBool::new(false));
                let last_seen = Arc::new(Mutex::new(Instant::now()));
                let entry = Arc::new(NatSessionEntry {
                    tx,
                    cancel: session_cancel.clone(),
                    last_seen: Arc::clone(&last_seen),
                    closed: Arc::clone(&closed),
                });
                map.insert(key, Arc::clone(&entry));

                let conn: ArcPacketConn = Arc::new(NatSessionConn {
                    source: source.clone(),
                    rx: tokio::sync::Mutex::new(rx),
                    writer,
                    last_seen,
                    closed,
                    cancel: session_cancel.clone(),
                });
                let handler = Arc::clone(&self.handler);
                let init_dst = destination.clone();
                tokio::spawn(async move {
                    handler
                        .on_new_udp_session(session_cancel, conn, source, init_dst)
                        .await;
                });
                entry
            })
        };

        let _ = entry.tx.try_send((packet, destination));
    }

    pub fn purge_expired(&self) {
        let mut map = self.sessions.lock();
        map.retain(|_, entry| {
            let alive = !entry.closed.load(Ordering::Acquire)
                && entry.last_seen.lock().elapsed() <= self.timeout;
            if !alive {
                entry.cancel.cancel();
            }
            alive
        });
    }

    pub fn purge_all(&self) {
        let mut map = self.sessions.lock();
        for (_, entry) in map.drain() {
            entry.cancel.cancel();
        }
    }
}

/// Convenience helper reading exact length into a [`PacketBuf`] from an [`AsyncRead`].
pub async fn read_exact_into_buf<R: AsyncRead + Unpin + ?Sized>(
    reader: &mut R,
    buf: &mut PacketBuf,
    len: usize,
) -> io::Result<()> {
    if buf.free_len() < len {
        return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
    }
    let slice = buf.extend(len);
    reader.read_exact(slice).await?;
    Ok(())
}

/// Convenience helper writing a [`PacketBuf`] to an [`AsyncWrite`].
pub async fn write_all_buf<W: AsyncWrite + Unpin + ?Sized>(
    writer: &mut W,
    buf: &PacketBuf,
) -> io::Result<()> {
    writer.write_all(buf.bytes()).await
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::Ipv4Addr;

    struct MockDialer;

    #[async_trait]
    impl Dialer for MockDialer {
        async fn dial_stream(
            &self,
            cancel: &CancelToken,
            destination: &Socksaddr,
        ) -> io::Result<BoxStream> {
            match destination.ip() {
                Some(IpAddr::V4(ip)) if ip == Ipv4Addr::new(192, 0, 2, 1) => {
                    // Slow/stalled primary candidate — should get cancelled when secondary wins!
                    tokio::select! {
                        _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "cancelled")),
                        _ = tokio::time::sleep(Duration::from_secs(5)) => Err(io::Error::new(io::ErrorKind::TimedOut, "slow")),
                    }
                }
                _ => {
                    let (a, _b) = tokio::io::duplex(1024);
                    Ok(Box::new(a))
                }
            }
        }

        async fn listen_packet(
            &self,
            _cancel: &CancelToken,
            _destination: &Socksaddr,
        ) -> io::Result<ArcPacketConn> {
            Err(io::Error::new(io::ErrorKind::Unsupported, "unused"))
        }
    }

    #[tokio::test]
    async fn test_happy_eyeballs_parallel_dial_stagger_and_winner_survives() {
        let parent = CancelToken::new();
        let addrs = [
            IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1)),
            IpAddr::V4(Ipv4Addr::new(127, 0, 0, 1)),
        ];
        let start = Instant::now();
        let _stream = dial_parallel(
            &MockDialer,
            &parent,
            &addrs,
            443,
            false,
            Duration::from_millis(25),
        )
        .await
        .unwrap();
        assert!(start.elapsed() < Duration::from_secs(1));
        assert!(!parent.is_cancelled());
    }

    #[tokio::test]
    async fn test_timeout_packet_conn_single_timeout_window_hiddify_b40ea07() {
        let sock_a = Arc::new(tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let sock_b = Arc::new(tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let addr_b = Socksaddr::from_socket_addr(sock_b.local_addr().unwrap());

        let parent = CancelToken::new();
        let (tok, wrapped) =
            TimeoutPacketConn::new(&parent, sock_a, Duration::from_millis(60));

        // Write halfway through the 60ms window (at 30ms), then ensure read expires ~60ms after THAT write,
        // NOT 120ms!
        let wrapped = Arc::new(wrapped);
        let w2 = Arc::clone(&wrapped);
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(25)).await;
            w2.write_packet(PacketBuf::from(&b"ping"[..]), &addr_b)
                .await
                .unwrap();
        });

        let start = Instant::now();
        let mut recv_buf = PacketBuf::with_size(256);
        let err = wrapped.read_packet(&mut recv_buf).await.unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::TimedOut);
        assert!(tok.is_cancelled());
        let elapsed = start.elapsed();
        assert!(elapsed >= Duration::from_millis(75) && elapsed < Duration::from_millis(200));
    }

    #[tokio::test]
    async fn test_udp_nat_refreshes_session_on_replies_879f831() {
        struct NoopReturnWriter;
        #[async_trait]
        impl UdpNatWriter for NoopReturnWriter {
            async fn write_return_packet(
                &self,
                _packet: PacketBuf,
                _source: &Socksaddr,
                _destination: &Socksaddr,
            ) -> io::Result<()> {
                Ok(())
            }
        }

        struct CapturingHandler(tokio::sync::mpsc::Sender<(CancelToken, ArcPacketConn)>);
        #[async_trait]
        impl UdpSessionHandler for CapturingHandler {
            async fn on_new_udp_session(
                &self,
                cancel: CancelToken,
                conn: ArcPacketConn,
                _source: Socksaddr,
                _initial_destination: Socksaddr,
            ) {
                let _ = self.0.send((cancel, conn)).await;
            }
        }

        let parent = CancelToken::new();
        let (tx, mut rx) = tokio::sync::mpsc::channel(1);
        let nat = UdpNatService::new(
            parent,
            Duration::from_millis(80),
            Arc::new(CapturingHandler(tx)),
        );
        nat.feed_packet(
            PacketBuf::from(&b"req"[..]),
            Socksaddr::parse("127.0.0.1:54321"),
            Socksaddr::parse("1.1.1.1:53"),
            Arc::new(NoopReturnWriter),
        );
        let (session_cancel, conn) = rx.recv().await.unwrap();
        tokio::time::sleep(Duration::from_millis(50)).await;
        // Reply refreshes `last_seen`, keeping the session alive past the original 80ms!
        conn.write_packet(
            PacketBuf::from(&b"resp"[..]),
            &Socksaddr::parse("1.1.1.1:53"),
        )
        .await
        .unwrap();
        tokio::time::sleep(Duration::from_millis(45)).await;
        nat.purge_expired();
        assert!(!session_cancel.is_cancelled());

        // After another >80ms without activity, purge_expired evicts the session.
        tokio::time::sleep(Duration::from_millis(90)).await;
        nat.purge_expired();
        assert!(session_cancel.is_cancelled());
    }
}

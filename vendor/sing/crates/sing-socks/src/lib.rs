//! Async SOCKS4, SOCKS4a, and SOCKS5 protocol codec, client, UDP Associate `PacketConn`,
//! and server handshake (`protocol/socks` parity, preserving Hiddify fixes `f545d02`, `7391fdb`,
//! `eabb991`, `7b34440`, `27b7377`, `4264018`).

use std::io;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, RwLock};

use async_trait::async_trait;
use sing_core::{
    Authenticator, CancelToken, PacketBuf, SocksHost, Socksaddr, MAX_SOCKSADDR_LENGTH,
    SOCKSADDR_SERIALIZER,
};
use sing_io::{ArcPacketConn, AsyncPacketConn, BoxStream, CachedStream, Dialer};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

pub const SOCKS4_VERSION: u8 = 0x04;
pub const SOCKS5_VERSION: u8 = 0x05;

pub const CMD_CONNECT: u8 = 0x01;
pub const CMD_BIND: u8 = 0x02;
pub const CMD_UDP_ASSOCIATE: u8 = 0x03;

pub const SOCKS4_REPLY_GRANTED: u8 = 0x5a;
pub const SOCKS4_REPLY_REJECTED: u8 = 0x5b;

pub const SOCKS5_AUTH_NONE: u8 = 0x00;
pub const SOCKS5_AUTH_USERPASS: u8 = 0x02;
pub const SOCKS5_AUTH_NO_ACCEPTABLE: u8 = 0xff;

pub const SOCKS5_REPLY_SUCCESS: u8 = 0x00;
pub const SOCKS5_REPLY_GENERAL_FAILURE: u8 = 0x01;
pub const SOCKS5_REPLY_COMMAND_NOT_SUPPORTED: u8 = 0x07;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SocksVersion {
    V4,
    V4a,
    V5,
}

impl SocksVersion {
    pub fn parse(s: &str) -> io::Result<Self> {
        match s.trim() {
            "4" | "socks4" => Ok(Self::V4),
            "4a" | "socks4a" => Ok(Self::V4a),
            "" | "5" | "socks" | "socks5" => Ok(Self::V5),
            other => Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("unknown socks version: {other}"),
            )),
        }
    }
}

/// Encodes a SOCKS5 UDP datagram (`RSV[2] | FRAG[1] | ATYP | DST.ADDR | DST.PORT | DATA`)
/// into front headroom if available (`fd84aff` offload parity).
pub fn encode_socks5_udp_packet(
    mut payload: PacketBuf,
    destination: &Socksaddr,
) -> io::Result<PacketBuf> {
    let hdr_len = 3 + SOCKSADDR_SERIALIZER.addr_port_len(destination);
    payload.ensure_headroom(hdr_len, 0);
    let mut header_bytes = Vec::with_capacity(hdr_len);
    header_bytes.extend_from_slice(&[0x00, 0x00, 0x00]); // RSV=0, FRAG=0
    SOCKSADDR_SERIALIZER.write_addr_port(&mut header_bytes, destination)?;
    payload.extend_header(hdr_len).copy_from_slice(&header_bytes);
    Ok(payload)
}

/// Decodes a SOCKS5 UDP datagram in-place, advancing `packet` past the SOCKS5 header and returning `destination`.
pub fn decode_socks5_udp_packet(packet: &mut PacketBuf) -> io::Result<Socksaddr> {
    if packet.len() < 4 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "socks5: truncated udp packet",
        ));
    }
    let frag = packet.bytes()[2];
    if frag != 0 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "socks5: fragmented udp datagrams unsupported",
        ));
    }
    packet.advance(3);
    let mut slice = packet.bytes();
    let before = slice.len();
    let dst = SOCKSADDR_SERIALIZER.read_addr_port(&mut slice)?;
    let consumed = before - slice.len();
    packet.advance(consumed);
    Ok(dst)
}

/// SOCKS5 `UDP ASSOCIATE` datagram wrapper (`socks.AssociatePacketConn` parity,
/// including control-TCP lifecycle tie `7b34440`, client peer IP filtering `eabb991`,
/// and server any-host + dynamic peer tracking `a051ea3` / `55ae095`).
pub struct AssociatePacketConn {
    udp: ArcPacketConn,
    relay_addr: RwLock<Socksaddr>,
    allowed_peer_ip: Option<IpAddr>,
    update_peer_on_read: bool,
    closed: Arc<AtomicBool>,
    cancel: CancelToken,
}

impl AssociatePacketConn {
    pub fn new(
        udp: ArcPacketConn,
        relay_addr: Socksaddr,
        control_stream: BoxStream,
        allowed_peer_ip: Option<IpAddr>,
    ) -> Arc<Self> {
        Self::build(udp, relay_addr, control_stream, allowed_peer_ip, false)
    }

    /// Server-side UDP associate wrapper (`a051ea3` & `55ae095`): accepts datagrams from any host
    /// and updates the return peer endpoint dynamically on each incoming datagram.
    pub fn new_server(udp: ArcPacketConn, control_stream: BoxStream) -> Arc<Self> {
        Self::build(udp, Socksaddr::empty(), control_stream, None, true)
    }

    fn build(
        udp: ArcPacketConn,
        relay_addr: Socksaddr,
        mut control_stream: BoxStream,
        allowed_peer_ip: Option<IpAddr>,
        update_peer_on_read: bool,
    ) -> Arc<Self> {
        let closed = Arc::new(AtomicBool::new(false));
        let cancel = CancelToken::new();
        let closed_bg = Arc::clone(&closed);
        let cancel_bg = cancel.clone();
        let udp_bg = Arc::clone(&udp);

        // Close UDP association immediately if the TCP control stream closes (`7b34440`).
        tokio::spawn(async move {
            let mut one = [0u8; 1];
            tokio::select! {
                _ = cancel_bg.cancelled() => {}
                _ = control_stream.read(&mut one) => {
                    closed_bg.store(true, Ordering::Release);
                    cancel_bg.cancel();
                    let _ = udp_bg.close().await;
                }
            }
            let _ = control_stream.shutdown().await;
        });

        Arc::new(Self {
            udp,
            relay_addr: RwLock::new(relay_addr),
            allowed_peer_ip,
            update_peer_on_read,
            closed,
            cancel,
        })
    }
}

#[async_trait]
impl AsyncPacketConn for AssociatePacketConn {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        loop {
            if self.closed.load(Ordering::Acquire) {
                return Err(io::Error::new(
                    io::ErrorKind::BrokenPipe,
                    "socks5 udp association closed",
                ));
            }
            let mut raw = PacketBuf::with_size(65535);
            let from = self.udp.read_packet(&mut raw).await?;
            // Client-side: drop datagrams injected by unauthorized hosts (`eabb991`).
            if let Some(expected_ip) = self.allowed_peer_ip {
                if from.ip() != Some(expected_ip) {
                    continue;
                }
            }
            let Ok(dst) = decode_socks5_udp_packet(&mut raw) else {
                continue;
            };
            if self.update_peer_on_read {
                *self.relay_addr.write().unwrap() = from;
            }
            if buf.free_len() < raw.len() {
                return Err(io::Error::new(io::ErrorKind::WriteZero, "short buffer"));
            }
            buf.extend(raw.len()).copy_from_slice(raw.bytes());
            return Ok(dst);
        }
    }

    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()> {
        if self.closed.load(Ordering::Acquire) {
            return Err(io::Error::new(
                io::ErrorKind::BrokenPipe,
                "socks5 udp association closed",
            ));
        }
        let target_peer = self.relay_addr.read().unwrap().clone();
        if !target_peer.is_valid() || target_peer.port == 0 {
            return Err(io::Error::new(
                io::ErrorKind::NotConnected,
                "socks5 udp peer address not yet learned",
            ));
        }
        let encoded = encode_socks5_udp_packet(packet, destination)?;
        self.udp.write_packet(encoded, &target_peer).await
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.udp.local_addr()
    }

    fn front_headroom(&self) -> usize {
        3 + MAX_SOCKSADDR_LENGTH + self.udp.front_headroom()
    }

    async fn close(&self) -> io::Result<()> {
        self.closed.store(true, Ordering::Release);
        self.cancel.cancel();
        self.udp.close().await
    }
}

/// Performs client-side SOCKS4 / SOCKS4a handshake over `stream`.
pub async fn client_handshake_v4<S: AsyncRead + AsyncWrite + Unpin>(
    stream: &mut S,
    version: SocksVersion,
    command: u8,
    destination: &Socksaddr,
    username: &str,
) -> io::Result<Socksaddr> {
    let mut req = Vec::with_capacity(64);
    req.push(SOCKS4_VERSION);
    req.push(command);
    req.extend_from_slice(&destination.port.to_be_bytes());

    match (&destination.host, version) {
        (SocksHost::Ipv4(v4), _) => {
            req.extend_from_slice(&v4.octets());
            req.extend_from_slice(username.as_bytes());
            req.push(0);
        }
        (SocksHost::Fqdn(domain), SocksVersion::V4a) => {
            req.extend_from_slice(&[0, 0, 0, 1]);
            req.extend_from_slice(username.as_bytes());
            req.push(0);
            req.extend_from_slice(domain.as_bytes());
            req.push(0);
        }
        _ => {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "socks4 requires IPv4 address (or SOCKS4a for domains)",
            ));
        }
    }

    stream.write_all(&req).await?;
    stream.flush().await?;

    let mut resp = [0u8; 8];
    stream.read_exact(&mut resp).await?;
    if resp[1] != SOCKS4_REPLY_GRANTED {
        return Err(io::Error::new(
            io::ErrorKind::PermissionDenied,
            format!("socks4 request rejected, code={}", resp[1]),
        ));
    }
    let port = u16::from_be_bytes([resp[2], resp[3]]);
    let ip = Ipv4Addr::new(resp[4], resp[5], resp[6], resp[7]);
    Ok(Socksaddr::from_ipv4(ip, port))
}

/// Performs client-side SOCKS5 handshake (`NoAuth` or `UsernamePassword`) over `stream`.
pub async fn client_handshake_v5<S: AsyncRead + AsyncWrite + Unpin>(
    stream: &mut S,
    command: u8,
    destination: &Socksaddr,
    username: &str,
    password: &str,
) -> io::Result<Socksaddr> {
    let method = if username.is_empty() {
        SOCKS5_AUTH_NONE
    } else {
        SOCKS5_AUTH_USERPASS
    };
    stream.write_all(&[SOCKS5_VERSION, 1, method]).await?;
    stream.flush().await?;

    let mut auth_resp = [0u8; 2];
    stream.read_exact(&mut auth_resp).await?;
    if auth_resp[0] != SOCKS5_VERSION {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "invalid socks5 version",
        ));
    }
    if auth_resp[1] == SOCKS5_AUTH_USERPASS {
        if username.len() > 255 || password.len() > 255 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "socks5 credentials exceed 255 bytes",
            ));
        }
        let mut cred = Vec::with_capacity(3 + username.len() + password.len());
        cred.push(0x01);
        cred.push(username.len() as u8);
        cred.extend_from_slice(username.as_bytes());
        cred.push(password.len() as u8);
        cred.extend_from_slice(password.as_bytes());
        stream.write_all(&cred).await?;
        stream.flush().await?;

        let mut cred_resp = [0u8; 2];
        stream.read_exact(&mut cred_resp).await?;
        if cred_resp[1] != 0x00 {
            return Err(io::Error::new(
                io::ErrorKind::PermissionDenied,
                "socks5: incorrect username or password",
            ));
        }
    } else if auth_resp[1] != SOCKS5_AUTH_NONE {
        return Err(io::Error::new(
            io::ErrorKind::PermissionDenied,
            format!("socks5: unsupported auth method {}", auth_resp[1]),
        ));
    }

    let wire_dst = if command == CMD_UDP_ASSOCIATE {
        if destination.is_ipv6() {
            Socksaddr::from_ipv6(Ipv6Addr::UNSPECIFIED, 0)
        } else {
            Socksaddr::from_ipv4(Ipv4Addr::UNSPECIFIED, 0)
        }
    } else {
        destination.clone()
    };

    let mut req = Vec::with_capacity(4 + SOCKSADDR_SERIALIZER.addr_port_len(&wire_dst));
    req.extend_from_slice(&[SOCKS5_VERSION, command, 0x00]);
    SOCKSADDR_SERIALIZER.write_addr_port(&mut req, &wire_dst)?;
    stream.write_all(&req).await?;
    stream.flush().await?;

    let mut hdr = [0u8; 3];
    stream.read_exact(&mut hdr).await?;
    if hdr[0] != SOCKS5_VERSION {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "invalid socks5 reply version",
        ));
    }
    let bind_addr = SOCKSADDR_SERIALIZER.read_addr_port_async(stream).await?;
    if hdr[1] != SOCKS5_REPLY_SUCCESS {
        return Err(io::Error::other(format!(
            "socks5: request rejected, code={}",
            hdr[1]
        )));
    }
    Ok(bind_addr)
}

/// Async SOCKS4 / 4a / 5 outbound client (`socks.Client` parity).
#[derive(Clone)]
pub struct SocksClient<D> {
    pub dialer: D,
    pub server_addr: Socksaddr,
    pub version: SocksVersion,
    pub username: String,
    pub password: String,
}

impl<D: Dialer> SocksClient<D> {
    pub fn new(
        dialer: D,
        server_addr: Socksaddr,
        version: SocksVersion,
        username: String,
        password: String,
    ) -> Self {
        Self {
            dialer,
            server_addr,
            version,
            username,
            password,
        }
    }
}

#[async_trait]
impl<D: Dialer> Dialer for SocksClient<D> {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<BoxStream> {
        let mut tcp = self.dialer.dial_stream(cancel, &self.server_addr).await?;
        let hs = async {
            match self.version {
                SocksVersion::V4 | SocksVersion::V4a => {
                    client_handshake_v4(
                        &mut tcp,
                        self.version,
                        CMD_CONNECT,
                        destination,
                        &self.username,
                    )
                    .await
                }
                SocksVersion::V5 => {
                    client_handshake_v5(
                        &mut tcp,
                        CMD_CONNECT,
                        destination,
                        &self.username,
                        &self.password,
                    )
                    .await
                }
            }
        };
        tokio::select! {
            _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "socks dial cancelled")),
            res = hs => {
                res?;
                Ok(tcp)
            }
        }
    }

    async fn listen_packet(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<ArcPacketConn> {
        if self.version != SocksVersion::V5 {
            return Err(io::Error::new(
                io::ErrorKind::Unsupported,
                "socks4 does not support UDP associate",
            ));
        }
        let mut tcp = self.dialer.dial_stream(cancel, &self.server_addr).await?;
        let mut bind = client_handshake_v5(
            &mut tcp,
            CMD_UDP_ASSOCIATE,
            destination,
            &self.username,
            &self.password,
        )
        .await?;
        // If server returned 0.0.0.0 / ::, send UDP packets to `self.server_addr`'s host!
        if bind.ip().is_some_and(|ip| ip.is_unspecified()) {
            bind.host = self.server_addr.host.clone();
        }
        let udp = self.dialer.listen_packet(cancel, &bind).await?;
        let peer_ip = bind.ip();
        Ok(AssociatePacketConn::new(udp, bind, tcp, peer_ip))
    }
}

/// Server-side accepted SOCKS request result.
pub enum AcceptedSocksRequest {
    Connect {
        stream: BoxStream,
        destination: Socksaddr,
        username: Option<String>,
    },
    UdpAssociate {
        control_stream: BoxStream,
        client_destination: Socksaddr,
        username: Option<String>,
    },
}

/// Server-side SOCKS4/4a/5 handshake (`socks.HandleConnectionEx` parity, preserving pipelined
/// client payload via `CachedStream` [`7391fdb`] and stopping immediately after auth rejection [`f545d02`]).
pub async fn server_accept_socks(
    stream: BoxStream,
    authenticator: Option<&Authenticator>,
) -> io::Result<AcceptedSocksRequest> {
    let mut buf_reader = tokio::io::BufReader::new(stream);
    let version = buf_reader.read_u8().await?;
    match version {
        SOCKS4_VERSION => {
            let cmd = buf_reader.read_u8().await?;
            let port = buf_reader.read_u16().await?;
            let mut ip_bytes = [0u8; 4];
            buf_reader.read_exact(&mut ip_bytes).await?;
            let username = read_nul_terminated(&mut buf_reader).await?;
            let is_socks4a = ip_bytes[0] == 0 && ip_bytes[1] == 0 && ip_bytes[2] == 0 && ip_bytes[3] != 0;
            let destination = if is_socks4a {
                let domain = read_nul_terminated(&mut buf_reader).await?;
                Socksaddr::from_host_port(domain, port)
            } else {
                Socksaddr::from_ipv4(Ipv4Addr::from(ip_bytes), port)
            };

            if cmd != CMD_CONNECT {
                let _ = buf_reader
                    .get_mut()
                    .write_all(&[0, SOCKS4_REPLY_REJECTED, 0, 0, 0, 0, 0, 0])
                    .await;
                return Err(io::Error::new(
                    io::ErrorKind::Unsupported,
                    format!("socks4: unsupported command {cmd}"),
                ));
            }
            if let Some(auth) = authenticator {
                if !auth.verify(&username, "") {
                    let _ = buf_reader
                        .get_mut()
                        .write_all(&[0, SOCKS4_REPLY_REJECTED, 0, 0, 0, 0, 0, 0])
                        .await;
                    return Err(io::Error::new(
                        io::ErrorKind::PermissionDenied,
                        "socks4: authentication failed",
                    ));
                }
            }
            buf_reader
                .get_mut()
                .write_all(&[0, SOCKS4_REPLY_GRANTED, 0, 0, 0, 0, 0, 0])
                .await?;
            buf_reader.get_mut().flush().await?;
            let stream = unwrap_buffered_stream(buf_reader);
            Ok(AcceptedSocksRequest::Connect {
                stream,
                destination,
                username: if username.is_empty() {
                    None
                } else {
                    Some(username)
                },
            })
        }
        SOCKS5_VERSION => {
            let nmethods = buf_reader.read_u8().await? as usize;
            let mut methods = vec![0u8; nmethods];
            buf_reader.read_exact(&mut methods).await?;

            let mut authed_user = None;
            if let Some(auth) = authenticator {
                if !methods.contains(&SOCKS5_AUTH_USERPASS) {
                    // Reject and STOP immediately (`f545d02`)!
                    let _ = buf_reader
                        .get_mut()
                        .write_all(&[SOCKS5_VERSION, SOCKS5_AUTH_NO_ACCEPTABLE])
                        .await;
                    return Err(io::Error::new(
                        io::ErrorKind::PermissionDenied,
                        "socks5: no acceptable auth methods",
                    ));
                }
                buf_reader
                    .get_mut()
                    .write_all(&[SOCKS5_VERSION, SOCKS5_AUTH_USERPASS])
                    .await?;
                buf_reader.get_mut().flush().await?;

                let sub_ver = buf_reader.read_u8().await?;
                if sub_ver != 0x01 {
                    return Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "socks5: invalid userpass version",
                    ));
                }
                let ulen = buf_reader.read_u8().await? as usize;
                let mut ubytes = vec![0u8; ulen];
                buf_reader.read_exact(&mut ubytes).await?;
                let plen = buf_reader.read_u8().await? as usize;
                let mut pbytes = vec![0u8; plen];
                buf_reader.read_exact(&mut pbytes).await?;
                let uname = String::from_utf8_lossy(&ubytes).into_owned();
                let pw = String::from_utf8_lossy(&pbytes).into_owned();

                if !auth.verify(&uname, &pw) {
                    let _ = buf_reader.get_mut().write_all(&[0x01, 0x01]).await;
                    return Err(io::Error::new(
                        io::ErrorKind::PermissionDenied,
                        "socks5: authentication failed",
                    ));
                }
                buf_reader.get_mut().write_all(&[0x01, 0x00]).await?;
                buf_reader.get_mut().flush().await?;
                authed_user = Some(uname);
            } else {
                buf_reader
                    .get_mut()
                    .write_all(&[SOCKS5_VERSION, SOCKS5_AUTH_NONE])
                    .await?;
                buf_reader.get_mut().flush().await?;
            }

            let mut req_hdr = [0u8; 3];
            buf_reader.read_exact(&mut req_hdr).await?;
            if req_hdr[0] != SOCKS5_VERSION {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "socks5: invalid request version",
                ));
            }
            let cmd = req_hdr[1];
            let destination = SOCKSADDR_SERIALIZER
                .read_addr_port_async(&mut buf_reader)
                .await?;

            match cmd {
                CMD_CONNECT => {
                    let mut reply = vec![SOCKS5_VERSION, SOCKS5_REPLY_SUCCESS, 0x00];
                    SOCKSADDR_SERIALIZER.write_addr_port(
                        &mut reply,
                        &Socksaddr::from_ipv4(Ipv4Addr::UNSPECIFIED, 0),
                    )?;
                    buf_reader.get_mut().write_all(&reply).await?;
                    buf_reader.get_mut().flush().await?;
                    // Preserve any pipelined payload bytes buffered after the SOCKS5 request (`7391fdb`)!
                    let stream = unwrap_buffered_stream(buf_reader);
                    Ok(AcceptedSocksRequest::Connect {
                        stream,
                        destination,
                        username: authed_user,
                    })
                }
                CMD_UDP_ASSOCIATE => {
                    let control_stream = unwrap_buffered_stream(buf_reader);
                    Ok(AcceptedSocksRequest::UdpAssociate {
                        control_stream,
                        client_destination: destination,
                        username: authed_user,
                    })
                }
                _ => {
                    let mut reply = vec![SOCKS5_VERSION, SOCKS5_REPLY_COMMAND_NOT_SUPPORTED, 0x00];
                    SOCKSADDR_SERIALIZER.write_addr_port(
                        &mut reply,
                        &Socksaddr::from_ipv4(Ipv4Addr::UNSPECIFIED, 0),
                    )?;
                    let _ = buf_reader.get_mut().write_all(&reply).await;
                    Err(io::Error::new(
                        io::ErrorKind::Unsupported,
                        format!("socks5: unsupported command {cmd}"),
                    ))
                }
            }
        }
        other => Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("unsupported socks version: {other}"),
        )),
    }
}

/// Writes the SOCKS5 `UDP ASSOCIATE` success reply containing the bound UDP relay address.
pub async fn write_socks5_udp_associate_reply<W: AsyncWrite + Unpin>(
    writer: &mut W,
    bound_udp: &Socksaddr,
) -> io::Result<()> {
    let mut reply = vec![SOCKS5_VERSION, SOCKS5_REPLY_SUCCESS, 0x00];
    SOCKSADDR_SERIALIZER.write_addr_port(&mut reply, bound_udp)?;
    writer.write_all(&reply).await?;
    writer.flush().await
}

fn unwrap_buffered_stream(buf_reader: tokio::io::BufReader<BoxStream>) -> BoxStream {
    let buffered = buf_reader.buffer().to_vec();
    let inner = buf_reader.into_inner();
    if buffered.is_empty() {
        inner
    } else {
        Box::new(CachedStream::new(inner, PacketBuf::from_vec(buffered)))
    }
}

async fn read_nul_terminated<R: AsyncRead + Unpin>(reader: &mut R) -> io::Result<String> {
    let mut out = Vec::new();
    loop {
        let b = reader.read_u8().await?;
        if b == 0 {
            break;
        }
        if out.len() >= 512 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "socks4 string exceeds 512 bytes",
            ));
        }
        out.push(b);
    }
    String::from_utf8(out).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
}

#[cfg(test)]
mod tests {
    use super::*;
    use sing_core::AuthUser;

    #[tokio::test]
    async fn test_socks5_authenticated_connect_and_udp_packet_codec() {
        let auth = Authenticator::new([AuthUser {
            username: "alice".to_string(),
            password: "secret".to_string(),
        }]);
        let (mut client_side, server_side) = tokio::io::duplex(4096);

        let server_task = tokio::spawn(async move {
            match server_accept_socks(Box::new(server_side), Some(&auth))
                .await
                .unwrap()
            {
                AcceptedSocksRequest::Connect {
                    mut stream,
                    destination,
                    username,
                } => {
                    assert_eq!(destination, Socksaddr::parse("example.org:443"));
                    assert_eq!(username.as_deref(), Some("alice"));
                    let mut buf = [0u8; 9];
                    stream.read_exact(&mut buf).await.unwrap();
                    assert_eq!(&buf, b"pipelined");
                    stream.write_all(b"ok").await.unwrap();
                }
                AcceptedSocksRequest::UdpAssociate { .. } => panic!("expected connect"),
            }
        });

        client_handshake_v5(
            &mut client_side,
            CMD_CONNECT,
            &Socksaddr::parse("example.org:443"),
            "alice",
            "secret",
        )
        .await
        .unwrap();
        client_side.write_all(b"pipelined").await.unwrap();
        let mut resp = [0u8; 2];
        client_side.read_exact(&mut resp).await.unwrap();
        assert_eq!(&resp, b"ok");
        server_task.await.unwrap();

        // UDP header roundtrip
        let dst = Socksaddr::parse("1.1.1.1:53");
        let mut encoded =
            encode_socks5_udp_packet(PacketBuf::from(&b"dns-query"[..]), &dst).unwrap();
        let decoded_dst = decode_socks5_udp_packet(&mut encoded).unwrap();
        assert_eq!(decoded_dst, dst);
        assert_eq!(encoded.bytes(), b"dns-query");
    }

    #[tokio::test]
    async fn test_socks5_server_associate_accepts_any_host_and_tracks_peer() {
        let server_udp = Arc::new(tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let server_addr = Socksaddr::from_socket_addr(server_udp.local_addr().unwrap());
        let client_udp = Arc::new(tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let (_ctrl_client, ctrl_server) = tokio::io::duplex(64);

        let assoc = AssociatePacketConn::new_server(server_udp, Box::new(ctrl_server));
        let target = Socksaddr::parse("8.8.8.8:53");
        let pkt = encode_socks5_udp_packet(PacketBuf::from(&b"hello"[..]), &target).unwrap();
        client_udp.write_packet(pkt, &server_addr).await.unwrap();

        let mut recv = PacketBuf::with_size(256);
        let dst = assoc.read_packet(&mut recv).await.unwrap();
        assert_eq!(dst, target);
        assert_eq!(recv.bytes(), b"hello");

        assoc
            .write_packet(PacketBuf::from(&b"world"[..]), &target)
            .await
            .unwrap();
        let mut client_recv = PacketBuf::with_size(256);
        let _from = client_udp.read_packet(&mut client_recv).await.unwrap();
        let reply_src = decode_socks5_udp_packet(&mut client_recv).unwrap();
        assert_eq!(reply_src, target);
        assert_eq!(client_recv.bytes(), b"world");
    }
}

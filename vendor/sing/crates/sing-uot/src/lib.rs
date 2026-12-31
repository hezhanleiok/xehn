//! Async UDP-over-TCP (`common/uot` v1 & v2 parity, preserving Hiddify fixes `492048d` & `88ca726`).

use std::io;
use std::sync::Arc;

use async_trait::async_trait;
use sing_core::{
    AddressFamily, AddressSerializer, CancelToken, PacketBuf, Socksaddr, SOCKSADDR_SERIALIZER,
};
use sing_io::{ArcPacketConn, AsyncPacketConn, BoxStream, Dialer};
use tokio::io::{AsyncReadExt, AsyncWriteExt, ReadHalf, WriteHalf};
use tokio::sync::Mutex;

pub const VERSION: u8 = 2;
pub const LEGACY_VERSION: u8 = 1;
pub const MAGIC_ADDRESS: &str = "sp.v2.udp-over-tcp.arpa";
pub const LEGACY_MAGIC_ADDRESS: &str = "sp.udp-over-tcp.arpa";

/// UoT datagram address serializer (`0x00`=IPv4, `0x01`=IPv6, `0x02`=FQDN).
pub static UOT_ADDR_SERIALIZER: AddressSerializer = AddressSerializer::new()
    .with_family_byte(0x00, AddressFamily::Ipv4)
    .with_family_byte(0x01, AddressFamily::Ipv6)
    .with_family_byte(0x02, AddressFamily::Fqdn);

pub fn request_destination(version: u8) -> Socksaddr {
    match version {
        0 | VERSION => Socksaddr::from_host_port(MAGIC_ADDRESS, 0),
        _ => Socksaddr::from_host_port(LEGACY_MAGIC_ADDRESS, 0),
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct UotRequest {
    pub is_connect: bool,
    pub destination: Socksaddr,
}

impl UotRequest {
    pub fn encode(&self) -> io::Result<Vec<u8>> {
        let mut out = Vec::with_capacity(1 + SOCKSADDR_SERIALIZER.addr_port_len(&self.destination));
        out.push(u8::from(self.is_connect));
        SOCKSADDR_SERIALIZER.write_addr_port(&mut out, &self.destination)?;
        Ok(out)
    }

    pub async fn read_from<R: tokio::io::AsyncRead + Unpin>(reader: &mut R) -> io::Result<Self> {
        let is_connect = reader.read_u8().await? != 0;
        let destination = SOCKSADDR_SERIALIZER.read_addr_port_async(reader).await?;
        Ok(Self {
            is_connect,
            destination,
        })
    }

    pub async fn write_to<W: tokio::io::AsyncWrite + Unpin>(&self, writer: &mut W) -> io::Result<()> {
        let wire = self.encode()?;
        writer.write_all(&wire).await
    }
}

/// Framed UDP-over-TCP `AsyncPacketConn` (`uot.Conn` parity + `492048d` + `88ca726`).
pub struct UotConn {
    reader: Mutex<ReadHalf<BoxStream>>,
    writer: Mutex<WriteHalf<BoxStream>>,
    local_addr: Socksaddr,
    is_connect: bool,
    destination: Socksaddr,
    pending_request: Mutex<Option<Vec<u8>>>,
}

impl UotConn {
    pub fn new(stream: BoxStream, request: UotRequest) -> Self {
        let local_addr = stream.local_addr().unwrap_or_default();
        let (r, w) = tokio::io::split(stream);
        Self {
            reader: Mutex::new(r),
            writer: Mutex::new(w),
            local_addr,
            is_connect: request.is_connect,
            destination: request.destination,
            pending_request: Mutex::new(None),
        }
    }

    /// Lazy client constructor that coalesces the UoT v2 request header into the first packet write (`uot.NewLazyConn`).
    pub fn new_lazy(stream: BoxStream, request: UotRequest) -> io::Result<Self> {
        let req_wire = request.encode()?;
        let conn = Self::new(stream, request);
        *conn.pending_request.try_lock().unwrap() = Some(req_wire);
        Ok(conn)
    }

    #[inline]
    pub fn remote_destination(&self) -> &Socksaddr {
        &self.destination
    }
}

#[async_trait]
impl AsyncPacketConn for UotConn {
    async fn read_packet(&self, buf: &mut PacketBuf) -> io::Result<Socksaddr> {
        let mut r = self.reader.lock().await;
        let addr = if self.is_connect {
            self.destination.clone()
        } else {
            UOT_ADDR_SERIALIZER.read_addr_port_async(&mut *r).await?
        };
        let len = r.read_u16().await? as usize;
        if buf.free_len() < len {
            return Err(io::Error::new(
                io::ErrorKind::WriteZero,
                "UoT read: short buffer",
            ));
        }
        let dst = buf.extend(len);
        r.read_exact(dst).await?;
        Ok(addr)
    }

    async fn write_packet(&self, packet: PacketBuf, destination: &Socksaddr) -> io::Result<()> {
        let payload = packet.bytes();
        if payload.len() > u16::MAX as usize {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "UoT packet exceeds 65535 bytes",
            ));
        }
        let mut w = self.writer.lock().await;
        let lazy_prefix = self.pending_request.lock().await.take();

        // Coalesce optional lazy UoT v2 header + frame header + payload into one atomic write (`88ca726`).
        let addr_len = if self.is_connect {
            0
        } else {
            UOT_ADDR_SERIALIZER.addr_port_len(destination)
        };
        let prefix_len = lazy_prefix.as_ref().map_or(0, Vec::len);
        let mut frame = Vec::with_capacity(prefix_len + addr_len + 2 + payload.len());
        if let Some(req) = lazy_prefix {
            frame.extend_from_slice(&req);
        }
        if !self.is_connect {
            UOT_ADDR_SERIALIZER.write_addr_port(&mut frame, destination)?;
        }
        frame.extend_from_slice(&(payload.len() as u16).to_be_bytes());
        frame.extend_from_slice(payload);

        w.write_all(&frame).await?;
        Ok(())
    }

    fn local_addr(&self) -> io::Result<Socksaddr> {
        Ok(self.local_addr.clone())
    }

    async fn close(&self) -> io::Result<()> {
        let mut w = self.writer.lock().await;
        w.shutdown().await
    }
}

/// UoT client dialer wrapping any underlying stream [`Dialer`] (`uot.Client` parity).
#[derive(Clone)]
pub struct UotClient<D> {
    pub dialer: D,
    pub version: u8,
    pub is_connect: bool,
}

impl<D: Dialer> UotClient<D> {
    pub fn new(dialer: D, version: u8, is_connect: bool) -> Self {
        Self {
            dialer,
            version: if version == 0 { VERSION } else { version },
            is_connect,
        }
    }
}

#[async_trait]
impl<D: Dialer> Dialer for UotClient<D> {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<BoxStream> {
        self.dialer.dial_stream(cancel, destination).await
    }

    async fn listen_packet(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<ArcPacketConn> {
        let magic = request_destination(self.version);
        let stream = self.dialer.dial_stream(cancel, &magic).await?;
        if self.version == LEGACY_VERSION {
            Ok(Arc::new(UotConn::new(
                stream,
                UotRequest {
                    is_connect: false,
                    destination: destination.clone(),
                },
            )))
        } else {
            let conn = UotConn::new_lazy(
                stream,
                UotRequest {
                    is_connect: self.is_connect,
                    destination: destination.clone(),
                },
            )?;
            Ok(Arc::new(conn))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn test_uot_v2_lazy_roundtrip() {
        let (a, mut b) = tokio::io::duplex(8192);
        let target = Socksaddr::parse("dns.google:53");
        let client_conn = UotConn::new_lazy(
            Box::new(a),
            UotRequest {
                is_connect: false,
                destination: target.clone(),
            },
        )
        .unwrap();

        let server_task = tokio::spawn(async move {
            let req = UotRequest::read_from(&mut b).await.unwrap();
            assert!(!req.is_connect);
            let server_conn = UotConn::new(Box::new(b), req);
            let mut pkt = PacketBuf::with_size(512);
            let dst = server_conn.read_packet(&mut pkt).await.unwrap();
            assert_eq!(dst, target);
            assert_eq!(pkt.bytes(), b"query-123");
            server_conn
                .write_packet(PacketBuf::from(&b"reply-456"[..]), &dst)
                .await
                .unwrap();
        });

        client_conn
            .write_packet(
                PacketBuf::from(&b"query-123"[..]),
                &Socksaddr::parse("dns.google:53"),
            )
            .await
            .unwrap();
        let mut resp = PacketBuf::with_size(512);
        let from = client_conn.read_packet(&mut resp).await.unwrap();
        assert_eq!(from, Socksaddr::parse("dns.google:53"));
        assert_eq!(resp.bytes(), b"reply-456");
        server_task.await.unwrap();
    }
}

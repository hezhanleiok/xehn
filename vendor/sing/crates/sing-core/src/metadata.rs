//! Network address metadata and customizable wire serializers (`common/metadata` parity).

use std::fmt;
use std::io::{self, Read, Write};
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr, SocketAddrV4, SocketAddrV6};
use std::str::FromStr;

use serde::{Deserialize, Deserializer, Serialize, Serializer as SerdeSerializer};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

use crate::buf::PacketBuf;

pub const MAX_SOCKSADDR_LENGTH: usize = 2 + 255 + 2;
pub const MAX_IP_SOCKSADDR_LENGTH: usize = 1 + 16 + 2;

/// Host component of a [`Socksaddr`]: empty, IPv4, IPv6, or FQDN.
#[derive(Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum SocksHost {
    #[default]
    Empty,
    Ipv4(Ipv4Addr),
    Ipv6(Ipv6Addr),
    Fqdn(String),
}

/// Universal proxy endpoint address (`M.Socksaddr` parity), automatically unwrapping IPv4-mapped IPv6.
#[derive(Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Socksaddr {
    pub host: SocksHost,
    pub port: u16,
}

impl Socksaddr {
    #[inline]
    pub const fn empty() -> Self {
        Self {
            host: SocksHost::Empty,
            port: 0,
        }
    }

    #[inline]
    pub const fn from_ipv4(ip: Ipv4Addr, port: u16) -> Self {
        Self {
            host: SocksHost::Ipv4(ip),
            port,
        }
    }

    /// Constructs from an IPv6 address, automatically unwrapping `::ffff:a.b.c.d` to IPv4.
    #[inline]
    pub fn from_ipv6(ip: Ipv6Addr, port: u16) -> Self {
        if let Some(v4) = ip.to_ipv4_mapped() {
            Self::from_ipv4(v4, port)
        } else {
            Self {
                host: SocksHost::Ipv6(ip),
                port,
            }
        }
    }

    #[inline]
    pub fn from_ip(ip: IpAddr, port: u16) -> Self {
        match ip {
            IpAddr::V4(v4) => Self::from_ipv4(v4, port),
            IpAddr::V6(v6) => Self::from_ipv6(v6, port),
        }
    }

    #[inline]
    pub fn from_socket_addr(sa: SocketAddr) -> Self {
        Self::from_ip(sa.ip(), sa.port())
    }

    /// Constructs from host string (IP literal or domain) and port.
    pub fn from_host_port(host: impl AsRef<str>, port: u16) -> Self {
        let raw = unwrap_ipv6_brackets(host.as_ref().trim());
        if raw.is_empty() {
            return Self {
                host: SocksHost::Empty,
                port,
            };
        }
        if let Ok(ip) = raw.parse::<IpAddr>() {
            return Self::from_ip(ip, port);
        }
        Self {
            host: SocksHost::Fqdn(raw.to_string()),
            port,
        }
    }

    /// Parses `"host:port"`, `"[v6]:port"`, or bare `"host"` (with `port = 0`).
    pub fn parse(input: &str) -> Self {
        let s = input.trim();
        if s.is_empty() {
            return Self::empty();
        }
        if let Ok(sa) = s.parse::<SocketAddr>() {
            return Self::from_socket_addr(sa);
        }
        if let Some(rest) = s.strip_prefix('[') {
            if let Some((v6_str, tail)) = rest.split_once(']') {
                let port = tail
                    .strip_prefix(':')
                    .and_then(|p| p.parse::<u16>().ok())
                    .unwrap_or(0);
                return Self::from_host_port(v6_str, port);
            }
        }
        if let Some((h, p)) = s.rsplit_once(':') {
            if !h.contains(':') {
                if let Ok(port) = p.parse::<u16>() {
                    return Self::from_host_port(h, port);
                }
            }
        }
        Self::from_host_port(s, 0)
    }

    #[inline]
    pub fn unwrap_v4_mapped(self) -> Self {
        match self.host {
            SocksHost::Ipv6(v6) => Self::from_ipv6(v6, self.port),
            _ => self,
        }
    }

    #[inline]
    pub const fn is_valid(&self) -> bool {
        !matches!(self.host, SocksHost::Empty)
    }

    #[inline]
    pub const fn is_ip(&self) -> bool {
        matches!(self.host, SocksHost::Ipv4(_) | SocksHost::Ipv6(_))
    }

    #[inline]
    pub const fn is_ipv4(&self) -> bool {
        matches!(self.host, SocksHost::Ipv4(_))
    }

    #[inline]
    pub const fn is_ipv6(&self) -> bool {
        matches!(self.host, SocksHost::Ipv6(_))
    }

    #[inline]
    pub const fn is_domain(&self) -> bool {
        matches!(self.host, SocksHost::Fqdn(_))
    }

    #[inline]
    pub fn is_fqdn(&self) -> bool {
        match &self.host {
            SocksHost::Fqdn(s) => is_domain_name(s),
            _ => false,
        }
    }

    #[inline]
    pub fn ip(&self) -> Option<IpAddr> {
        match self.host {
            SocksHost::Ipv4(v4) => Some(IpAddr::V4(v4)),
            SocksHost::Ipv6(v6) => Some(IpAddr::V6(v6)),
            _ => None,
        }
    }

    #[inline]
    pub fn fqdn(&self) -> Option<&str> {
        match &self.host {
            SocksHost::Fqdn(s) => Some(s.as_str()),
            _ => None,
        }
    }

    #[inline]
    pub fn socket_addr(&self) -> Option<SocketAddr> {
        match self.host {
            SocksHost::Ipv4(v4) => Some(SocketAddr::V4(SocketAddrV4::new(v4, self.port))),
            SocksHost::Ipv6(v6) => Some(SocketAddr::V6(SocketAddrV6::new(v6, self.port, 0, 0))),
            _ => None,
        }
    }

    pub fn host_str(&self) -> String {
        match &self.host {
            SocksHost::Empty => String::new(),
            SocksHost::Ipv4(v4) => v4.to_string(),
            SocksHost::Ipv6(v6) => v6.to_string(),
            SocksHost::Fqdn(s) => s.clone(),
        }
    }

    #[inline]
    pub const fn family(&self) -> AddressFamily {
        match self.host {
            SocksHost::Empty => AddressFamily::Empty,
            SocksHost::Ipv4(_) => AddressFamily::Ipv4,
            SocksHost::Ipv6(_) => AddressFamily::Ipv6,
            SocksHost::Fqdn(_) => AddressFamily::Fqdn,
        }
    }
}

impl fmt::Display for Socksaddr {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match &self.host {
            SocksHost::Empty => write!(f, ":{}", self.port),
            SocksHost::Ipv4(v4) => write!(f, "{}:{}", v4, self.port),
            SocksHost::Ipv6(v6) => write!(f, "[{}]:{}", v6, self.port),
            SocksHost::Fqdn(domain) => {
                if domain.contains(':') {
                    write!(f, "[{}]:{}", domain, self.port)
                } else {
                    write!(f, "{}:{}", domain, self.port)
                }
            }
        }
    }
}

impl FromStr for Socksaddr {
    type Err = std::convert::Infallible;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        Ok(Self::parse(s))
    }
}

impl From<SocketAddr> for Socksaddr {
    fn from(sa: SocketAddr) -> Self {
        Self::from_socket_addr(sa)
    }
}

impl From<(IpAddr, u16)> for Socksaddr {
    fn from((ip, port): (IpAddr, u16)) -> Self {
        Self::from_ip(ip, port)
    }
}

impl Serialize for Socksaddr {
    fn serialize<S: SerdeSerializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.to_string())
    }
}

impl<'de> Deserialize<'de> for Socksaddr {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let s = String::deserialize(deserializer)?;
        Ok(Self::parse(&s))
    }
}

#[inline]
pub fn unwrap_ipv6_brackets(s: &str) -> &str {
    if s.len() > 2 && s.starts_with('[') && s.ends_with(']') {
        &s[1..s.len() - 1]
    } else {
        s
    }
}

/// Validates RFC 1035 / Go `M.IsDomainName` domain syntax.
pub fn is_domain_name(s: &str) -> bool {
    if s == "." {
        return true;
    }
    let bytes = s.as_bytes();
    let l = bytes.len();
    if l == 0 || l > 254 || (l == 254 && bytes[l - 1] != b'.') {
        return false;
    }
    let mut last = b'.';
    let mut non_numeric = false;
    let mut partlen = 0usize;
    for &c in bytes {
        match c {
            b'a'..=b'z' | b'A'..=b'Z' | b'_' => {
                non_numeric = true;
                partlen += 1;
            }
            b'0'..=b'9' => {
                partlen += 1;
            }
            b'-' => {
                if last == b'.' {
                    return false;
                }
                partlen += 1;
                non_numeric = true;
            }
            b'.' => {
                if last == b'.' || last == b'-' || partlen == 0 || partlen > 63 {
                    return false;
                }
                partlen = 0;
            }
            _ => return false,
        }
        last = c;
    }
    last != b'-' && partlen <= 63 && non_numeric
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum AddressFamily {
    Empty,
    Ipv4,
    Ipv6,
    Fqdn,
}

/// Configurable binary wire serializer for [`Socksaddr`] (`M.Serializer` parity:
/// supports SOCKS5 `[0x01, 0x04, 0x03]`, UoT `[0x00, 0x01, 0x02]`, VMess/VLESS `portFirst`, etc.).
#[derive(Clone, Debug)]
pub struct AddressSerializer {
    byte_to_family: [Option<AddressFamily>; 256],
    family_to_byte: [Option<u8>; 4],
    port_first: bool,
}

impl AddressSerializer {
    pub const fn new() -> Self {
        Self {
            byte_to_family: [None; 256],
            family_to_byte: [None; 4],
            port_first: false,
        }
    }

    pub const fn with_family_byte(mut self, wire_byte: u8, family: AddressFamily) -> Self {
        self.byte_to_family[wire_byte as usize] = Some(family);
        let idx = match family {
            AddressFamily::Empty => 0,
            AddressFamily::Ipv4 => 1,
            AddressFamily::Ipv6 => 2,
            AddressFamily::Fqdn => 3,
        };
        self.family_to_byte[idx] = Some(wire_byte);
        self
    }

    pub const fn port_then_address(mut self) -> Self {
        self.port_first = true;
        self
    }

    /// Standard RFC 1928 SOCKS5 address serializer (`0x01`=IPv4, `0x04`=IPv6, `0x03`=FQDN).
    pub const fn socks5() -> Self {
        Self::new()
            .with_family_byte(0x01, AddressFamily::Ipv4)
            .with_family_byte(0x04, AddressFamily::Ipv6)
            .with_family_byte(0x03, AddressFamily::Fqdn)
    }

    /// Standard VLESS address serializer (`port_first`, `0x01`=IPv4, `0x02`=FQDN, `0x03`=IPv6).
    pub const fn vless() -> Self {
        Self::new()
            .port_then_address()
            .with_family_byte(0x01, AddressFamily::Ipv4)
            .with_family_byte(0x02, AddressFamily::Fqdn)
            .with_family_byte(0x03, AddressFamily::Ipv6)
    }

    #[inline]
    pub fn address_len(&self, addr: &Socksaddr) -> usize {
        match &addr.host {
            SocksHost::Empty => 1,
            SocksHost::Ipv4(_) => 5,
            SocksHost::Ipv6(_) => 17,
            SocksHost::Fqdn(s) => 2 + s.len(),
        }
    }

    #[inline]
    pub fn addr_port_len(&self, addr: &Socksaddr) -> usize {
        if addr.is_valid() {
            self.address_len(addr) + 2
        } else if self.port_first {
            3
        } else {
            1
        }
    }

    fn family_wire_byte(&self, family: AddressFamily) -> io::Result<u8> {
        let idx = match family {
            AddressFamily::Empty => 0,
            AddressFamily::Ipv4 => 1,
            AddressFamily::Ipv6 => 2,
            AddressFamily::Fqdn => 3,
        };
        self.family_to_byte[idx].ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("unsupported address family: {family:?}"),
            )
        })
    }

    pub fn write_address<W: Write>(&self, writer: &mut W, addr: &Socksaddr) -> io::Result<()> {
        let af_byte = self.family_wire_byte(addr.family())?;
        writer.write_all(&[af_byte])?;
        match &addr.host {
            SocksHost::Empty => Ok(()),
            SocksHost::Ipv4(v4) => writer.write_all(&v4.octets()),
            SocksHost::Ipv6(v6) => writer.write_all(&v6.octets()),
            SocksHost::Fqdn(s) => write_socks_string(writer, s),
        }
    }

    pub fn write_addr_port<W: Write>(&self, writer: &mut W, addr: &Socksaddr) -> io::Result<()> {
        if self.port_first {
            writer.write_all(&addr.port.to_be_bytes())?;
            self.write_address(writer, addr)
        } else {
            self.write_address(writer, addr)?;
            if addr.is_valid() {
                writer.write_all(&addr.port.to_be_bytes())?;
            }
            Ok(())
        }
    }

    pub fn encode_addr_port_buf(&self, buf: &mut PacketBuf, addr: &Socksaddr) -> io::Result<()> {
        let mut vec = Vec::with_capacity(self.addr_port_len(addr));
        self.write_addr_port(&mut vec, addr)?;
        buf.put_slice(&vec);
        Ok(())
    }

    pub fn read_address<R: Read>(&self, reader: &mut R) -> io::Result<Socksaddr> {
        let mut af = [0u8; 1];
        reader.read_exact(&mut af)?;
        let Some(family) = self.byte_to_family[af[0] as usize] else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("unknown address family: {}", af[0]),
            ));
        };
        match family {
            AddressFamily::Empty => Ok(Socksaddr::empty()),
            AddressFamily::Ipv4 => {
                let mut octets = [0u8; 4];
                reader.read_exact(&mut octets)?;
                Ok(Socksaddr::from_ipv4(Ipv4Addr::from(octets), 0))
            }
            AddressFamily::Ipv6 => {
                let mut octets = [0u8; 16];
                reader.read_exact(&mut octets)?;
                Ok(Socksaddr::from_ipv6(Ipv6Addr::from(octets), 0))
            }
            AddressFamily::Fqdn => {
                let fqdn = read_socks_string(reader)?;
                Ok(Socksaddr::from_host_port(fqdn, 0))
            }
        }
    }

    pub fn read_addr_port<R: Read>(&self, reader: &mut R) -> io::Result<Socksaddr> {
        let mut port_buf = [0u8; 2];
        if self.port_first {
            reader.read_exact(&mut port_buf)?;
            let mut addr = self.read_address(reader)?;
            addr.port = u16::from_be_bytes(port_buf);
            Ok(addr)
        } else {
            let mut addr = self.read_address(reader)?;
            if addr.is_valid() {
                reader.read_exact(&mut port_buf)?;
                addr.port = u16::from_be_bytes(port_buf);
            }
            Ok(addr)
        }
    }

    pub async fn read_addr_port_async<R: AsyncRead + Unpin>(
        &self,
        reader: &mut R,
    ) -> io::Result<Socksaddr> {
        let mut port = 0u16;
        if self.port_first {
            port = reader.read_u16().await?;
        }
        let af = reader.read_u8().await?;
        let Some(family) = self.byte_to_family[af as usize] else {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("unknown address family: {af}"),
            ));
        };
        let mut addr = match family {
            AddressFamily::Empty => Socksaddr::empty(),
            AddressFamily::Ipv4 => {
                let mut octets = [0u8; 4];
                reader.read_exact(&mut octets).await?;
                Socksaddr::from_ipv4(Ipv4Addr::from(octets), 0)
            }
            AddressFamily::Ipv6 => {
                let mut octets = [0u8; 16];
                reader.read_exact(&mut octets).await?;
                Socksaddr::from_ipv6(Ipv6Addr::from(octets), 0)
            }
            AddressFamily::Fqdn => {
                let len = reader.read_u8().await? as usize;
                let mut bytes = vec![0u8; len];
                reader.read_exact(&mut bytes).await?;
                let fqdn = String::from_utf8(bytes)
                    .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
                Socksaddr::from_host_port(fqdn, 0)
            }
        };
        if !self.port_first && addr.is_valid() {
            port = reader.read_u16().await?;
        }
        addr.port = port;
        Ok(addr)
    }

    pub async fn write_addr_port_async<W: AsyncWrite + Unpin>(
        &self,
        writer: &mut W,
        addr: &Socksaddr,
    ) -> io::Result<()> {
        let mut buf = Vec::with_capacity(self.addr_port_len(addr));
        self.write_addr_port(&mut buf, addr)?;
        writer.write_all(&buf).await
    }
}

impl Default for AddressSerializer {
    fn default() -> Self {
        Self::socks5()
    }
}

pub static SOCKSADDR_SERIALIZER: AddressSerializer = AddressSerializer::socks5();

pub fn write_socks_string<W: Write>(writer: &mut W, s: &str) -> io::Result<()> {
    if s.len() > 255 {
        return Err(io::Error::new(io::ErrorKind::InvalidInput, "fqdn too long"));
    }
    writer.write_all(&[s.len() as u8])?;
    writer.write_all(s.as_bytes())
}

pub fn read_socks_string<R: Read>(reader: &mut R) -> io::Result<String> {
    let mut len = [0u8; 1];
    reader.read_exact(&mut len)?;
    let mut bytes = vec![0u8; len[0] as usize];
    reader.read_exact(&mut bytes)?;
    String::from_utf8(bytes).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
}

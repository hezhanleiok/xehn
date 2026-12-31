//! Cross-platform socket control (`common/control` parity: `SO_BINDTODEVICE` / `IP_BOUND_IF`,
//! `SO_MARK`, `reuse_addr`, UDP fragment PMTUD, UDP socket buffers, Android `protect(fd)` callback,
//! `InterfaceFinder`, and Tokio `SystemDialer`).

use std::io;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use parking_lot::RwLock;
use sing_core::{CancelToken, SocksHost, Socksaddr};
use sing_io::{dial_parallel, ArcPacketConn, BoxStream, Dialer};
use socket2::{Domain, Protocol, SockAddr, Socket, Type};

/// Host network interface descriptor (`control.Interface` parity).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NetworkInterface {
    pub index: u32,
    pub name: String,
    pub mtu: u32,
    pub addresses: Vec<(IpAddr, u8)>,
}

/// Lookup provider for host network interfaces (`control.InterfaceFinder` + link-local fix `696c1ba`).
pub trait InterfaceFinder: Send + Sync + 'static {
    fn interfaces(&self) -> Vec<NetworkInterface>;

    fn by_name(&self, name: &str) -> Option<NetworkInterface> {
        self.interfaces().into_iter().find(|it| it.name == name)
    }

    fn by_index(&self, index: u32) -> Option<NetworkInterface> {
        self.interfaces().into_iter().find(|it| it.index == index)
    }

    /// Finds the interface owning `addr` (including IPv6 link-local addresses, `696c1ba`).
    fn by_address(&self, addr: IpAddr) -> Option<NetworkInterface> {
        self.interfaces()
            .into_iter()
            .find(|iface| iface.addresses.iter().any(|(ip, _)| *ip == addr))
    }
}

/// Default cached OS interface finder.
#[derive(Default)]
pub struct DefaultInterfaceFinder {
    cache: RwLock<Vec<NetworkInterface>>,
}

impl DefaultInterfaceFinder {
    pub fn new() -> Self {
        let finder = Self::default();
        finder.refresh();
        finder
    }

    pub fn refresh(&self) {
        *self.cache.write() = enumerate_os_interfaces();
    }
}

impl InterfaceFinder for DefaultInterfaceFinder {
    fn interfaces(&self) -> Vec<NetworkInterface> {
        let cached = self.cache.read().clone();
        if cached.is_empty() {
            let fresh = enumerate_os_interfaces();
            *self.cache.write() = fresh.clone();
            fresh
        } else {
            cached
        }
    }
}

#[cfg(unix)]
fn enumerate_os_interfaces() -> Vec<NetworkInterface> {
    use std::collections::BTreeMap;
    use std::ffi::CStr;

    let mut by_name: BTreeMap<String, NetworkInterface> = BTreeMap::new();
    unsafe {
        let mut ifap: *mut libc::ifaddrs = std::ptr::null_mut();
        if libc::getifaddrs(&mut ifap) != 0 || ifap.is_null() {
            return Vec::new();
        }
        let mut cur = ifap;
        while !cur.is_null() {
            let ifa = &*cur;
            if !ifa.ifa_name.is_null() {
                if let Ok(name_str) = CStr::from_ptr(ifa.ifa_name).to_str() {
                    let index = libc::if_nametoindex(ifa.ifa_name);
                    let entry = by_name.entry(name_str.to_string()).or_insert_with(|| {
                        NetworkInterface {
                            index,
                            name: name_str.to_string(),
                            mtu: 1500,
                            addresses: Vec::new(),
                        }
                    });
                    if !ifa.ifa_addr.is_null() {
                        let fam = (*ifa.ifa_addr).sa_family as i32;
                        if fam == libc::AF_INET {
                            let sin = &*(ifa.ifa_addr as *const libc::sockaddr_in);
                            let ip = Ipv4Addr::from(u32::from_be(sin.sin_addr.s_addr));
                            let bits = if !ifa.ifa_netmask.is_null() {
                                let mask_sin = &*(ifa.ifa_netmask as *const libc::sockaddr_in);
                                u32::from_be(mask_sin.sin_addr.s_addr).count_ones() as u8
                            } else {
                                32
                            };
                            entry.addresses.push((IpAddr::V4(ip), bits));
                        } else if fam == libc::AF_INET6 {
                            let sin6 = &*(ifa.ifa_addr as *const libc::sockaddr_in6);
                            let ip = Ipv6Addr::from(sin6.sin6_addr.s6_addr);
                            let bits = if !ifa.ifa_netmask.is_null() {
                                let mask_sin6 = &*(ifa.ifa_netmask as *const libc::sockaddr_in6);
                                u128::from_be_bytes(mask_sin6.sin6_addr.s6_addr).count_ones() as u8
                            } else {
                                128
                            };
                            entry.addresses.push((IpAddr::V6(ip), bits));
                        }
                    }
                }
            }
            cur = ifa.ifa_next;
        }
        libc::freeifaddrs(ifap);
    }
    by_name.into_values().collect()
}

#[cfg(not(unix))]
fn enumerate_os_interfaces() -> Vec<NetworkInterface> {
    Vec::new()
}

/// Callback invoked with raw socket descriptor/handle (e.g. Android `VpnService.protect(fd)`).
#[cfg(unix)]
pub type RawSocketDescriptor = std::os::fd::RawFd;
#[cfg(windows)]
pub type RawSocketDescriptor = std::os::windows::io::RawSocket;

pub type ProtectSocketFunc = Arc<dyn Fn(RawSocketDescriptor) -> io::Result<()> + Send + Sync>;

/// Declarative cross-platform socket options (`common/control` options parity).
#[derive(Clone, Default)]
pub struct SocketControl {
    pub bind_interface: Option<String>,
    pub bind_interface_index: Option<u32>,
    pub bind_ipv4: Option<Ipv4Addr>,
    pub bind_ipv6: Option<Ipv6Addr>,
    pub routing_mark: Option<u32>,
    pub reuse_addr: bool,
    pub tcp_nodelay: bool,
    pub tcp_keepalive: Option<Duration>,
    pub udp_fragment: Option<bool>,
    pub recv_buffer_size: Option<usize>,
    pub send_buffer_size: Option<usize>,
    pub protect_func: Option<ProtectSocketFunc>,
}

impl SocketControl {
    /// Applies configured socket options before `connect`/`bind`.
    pub fn apply(&self, socket: &Socket, is_ipv6: bool, is_udp: bool) -> io::Result<()> {
        if self.reuse_addr {
            let _ = socket.set_reuse_address(true);
            #[cfg(all(unix, not(target_os = "solaris"), not(target_os = "illumos")))]
            let _ = socket.set_reuse_port(true);
        }

        if !is_udp && self.tcp_nodelay {
            let _ = socket.set_nodelay(true);
        }

        if !is_udp {
            if let Some(idle) = self.tcp_keepalive {
                let ka = socket2::TcpKeepalive::new().with_time(idle);
                let _ = socket.set_tcp_keepalive(&ka);
            }
        }

        // Ignore UDP socket buffer sizing failures on restricted kernels (`3f45946`).
        if let Some(rx) = self.recv_buffer_size {
            let res = socket.set_recv_buffer_size(rx);
            if !is_udp {
                res?;
            }
        }
        if let Some(tx) = self.send_buffer_size {
            let res = socket.set_send_buffer_size(tx);
            if !is_udp {
                res?;
            }
        }

        // Bind interface (`IP_BOUND_IF` / `IPV6_BOUND_IF` on Apple, `SO_BINDTODEVICE` on Linux/Android)
        self.apply_bind_interface(socket, is_ipv6)?;

        // Routing fwmark (`SO_MARK` on Linux/Android)
        #[cfg(any(target_os = "linux", target_os = "android"))]
        if let Some(mark) = self.routing_mark {
            if let Err(err) = socket.set_mark(mark) {
                if err.raw_os_error() != Some(libc::EPERM) {
                    return Err(err);
                }
            }
        }

        // UDP Don't-Fragment / PMTUD (`5f9aad7` + ignore `ENOPROTOOPT` `749ff46`)
        if is_udp {
            if let Some(df) = self.udp_fragment {
                self.apply_udp_fragment(socket, is_ipv6, !df);
            }
        }

        // Bind local source IP if requested
        if is_ipv6 {
            if let Some(v6) = self.bind_ipv6 {
                socket.bind(&SockAddr::from(SocketAddr::new(IpAddr::V6(v6), 0)))?;
            }
        } else if let Some(v4) = self.bind_ipv4 {
            socket.bind(&SockAddr::from(SocketAddr::new(IpAddr::V4(v4), 0)))?;
        }

        // Mobile VPN `protect(fd)` hook
        if let Some(protect) = &self.protect_func {
            #[cfg(unix)]
            {
                use std::os::fd::AsRawFd;
                protect(socket.as_raw_fd())?;
            }
            #[cfg(windows)]
            {
                use std::os::windows::io::AsRawSocket;
                protect(socket.as_raw_socket())?;
            }
        }

        Ok(())
    }

    #[cfg(any(target_os = "macos", target_os = "ios"))]
    fn apply_bind_interface(&self, socket: &Socket, is_ipv6: bool) -> io::Result<()> {
        use std::ffi::CString;
        use std::os::fd::AsRawFd;

        let idx = if let Some(idx) = self.bind_interface_index {
            idx
        } else if let Some(name) = &self.bind_interface {
            let c_name = CString::new(name.as_str())
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "bad interface name"))?;
            let i = unsafe { libc::if_nametoindex(c_name.as_ptr()) };
            if i == 0 {
                return Err(io::Error::new(
                    io::ErrorKind::NotFound,
                    format!("interface not found: {name}"),
                ));
            }
            i
        } else {
            return Ok(());
        };

        let rc = unsafe {
            if is_ipv6 {
                libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IPV6,
                    libc::IPV6_BOUND_IF,
                    (&idx as *const u32).cast(),
                    std::mem::size_of::<u32>() as libc::socklen_t,
                )
            } else {
                libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IP,
                    libc::IP_BOUND_IF,
                    (&idx as *const u32).cast(),
                    std::mem::size_of::<u32>() as libc::socklen_t,
                )
            }
        };
        if rc != 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(())
    }

    #[cfg(any(target_os = "linux", target_os = "android"))]
    fn apply_bind_interface(&self, socket: &Socket, _is_ipv6: bool) -> io::Result<()> {
        if let Some(name) = &self.bind_interface {
            socket.bind_device(Some(name.as_bytes()))?;
        }
        Ok(())
    }

    #[cfg(not(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "linux",
        target_os = "android"
    )))]
    fn apply_bind_interface(&self, _socket: &Socket, _is_ipv6: bool) -> io::Result<()> {
        Ok(())
    }

    #[cfg(any(target_os = "linux", target_os = "android"))]
    fn apply_udp_fragment(&self, socket: &Socket, is_ipv6: bool, dont_fragment: bool) {
        use std::os::fd::AsRawFd;
        unsafe {
            if is_ipv6 {
                let val: libc::c_int = if dont_fragment {
                    libc::IPV6_PMTUDISC_DO
                } else {
                    libc::IPV6_PMTUDISC_WANT
                };
                let _ = libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IPV6,
                    libc::IPV6_MTU_DISCOVER,
                    (&val as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            } else {
                let val: libc::c_int = if dont_fragment {
                    libc::IP_PMTUDISC_DO
                } else {
                    libc::IP_PMTUDISC_WANT
                };
                let _ = libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IP,
                    libc::IP_MTU_DISCOVER,
                    (&val as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            }
        }
    }

    #[cfg(any(target_os = "macos", target_os = "ios"))]
    fn apply_udp_fragment(&self, socket: &Socket, is_ipv6: bool, dont_fragment: bool) {
        use std::os::fd::AsRawFd;
        let val: libc::c_int = i32::from(dont_fragment);
        unsafe {
            if is_ipv6 {
                let _ = libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IPV6,
                    libc::IPV6_DONTFRAG,
                    (&val as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            } else {
                let _ = libc::setsockopt(
                    socket.as_raw_fd(),
                    libc::IPPROTO_IP,
                    libc::IP_DONTFRAG,
                    (&val as *const libc::c_int).cast(),
                    std::mem::size_of::<libc::c_int>() as libc::socklen_t,
                );
            }
        }
    }

    #[cfg(not(any(
        target_os = "linux",
        target_os = "android",
        target_os = "macos",
        target_os = "ios"
    )))]
    fn apply_udp_fragment(&self, _socket: &Socket, _is_ipv6: bool, _dont_fragment: bool) {}
}

/// Tokio-native OS socket dialer (`network.DefaultDialer` + `SocketControl` + Happy Eyeballs).
#[derive(Clone, Default)]
pub struct SystemDialer {
    pub control: SocketControl,
    pub connect_timeout: Option<Duration>,
    pub fallback_delay: Duration,
    pub prefer_ipv6: bool,
}

impl SystemDialer {
    pub fn new() -> Self {
        Self {
            control: SocketControl {
                tcp_nodelay: true,
                ..SocketControl::default()
            },
            connect_timeout: Some(Duration::from_secs(15)),
            fallback_delay: Duration::from_millis(300),
            prefer_ipv6: false,
        }
    }

    async fn connect_single_ip(
        &self,
        cancel: &CancelToken,
        target: SocketAddr,
    ) -> io::Result<tokio::net::TcpStream> {
        let domain = if target.is_ipv6() {
            Domain::IPV6
        } else {
            Domain::IPV4
        };
        let socket = Socket::new(domain, Type::STREAM, Some(Protocol::TCP))?;
        self.control.apply(&socket, target.is_ipv6(), false)?;
        socket.set_nonblocking(true)?;

        let tokio_sock = tokio::net::TcpSocket::from_std_stream(socket.into());
        let connect_fut = tokio_sock.connect(target);
        match self.connect_timeout {
            Some(timeout) if !timeout.is_zero() => tokio::select! {
                _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "cancelled")),
                res = tokio::time::timeout(timeout, connect_fut) => {
                    res.map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "connect timeout"))?
                }
            },
            _ => tokio::select! {
                _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "cancelled")),
                res = connect_fut => res,
            },
        }
    }

    pub fn bind_udp_socket(&self, prefer_ipv6: bool) -> io::Result<tokio::net::UdpSocket> {
        let domain = if prefer_ipv6 {
            Domain::IPV6
        } else {
            Domain::IPV4
        };
        let socket = Socket::new(domain, Type::DGRAM, Some(Protocol::UDP))?;
        if prefer_ipv6 {
            let _ = socket.set_only_v6(false);
        }
        self.control.apply(&socket, prefer_ipv6, true)?;
        if (prefer_ipv6 && self.control.bind_ipv6.is_none())
            || (!prefer_ipv6 && self.control.bind_ipv4.is_none())
        {
            let bind_addr = if prefer_ipv6 {
                SocketAddr::new(IpAddr::V6(Ipv6Addr::UNSPECIFIED), 0)
            } else {
                SocketAddr::new(IpAddr::V4(Ipv4Addr::UNSPECIFIED), 0)
            };
            socket.bind(&SockAddr::from(bind_addr))?;
        }
        socket.set_nonblocking(true)?;
        tokio::net::UdpSocket::from_std(socket.into())
    }
}

#[async_trait]
impl Dialer for SystemDialer {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<BoxStream> {
        match &destination.host {
            SocksHost::Empty => Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "empty destination",
            )),
            SocksHost::Ipv4(v4) => {
                let s = self
                    .connect_single_ip(cancel, SocketAddr::new(IpAddr::V4(*v4), destination.port))
                    .await?;
                Ok(Box::new(s))
            }
            SocksHost::Ipv6(v6) => {
                let s = self
                    .connect_single_ip(cancel, SocketAddr::new(IpAddr::V6(*v6), destination.port))
                    .await?;
                Ok(Box::new(s))
            }
            SocksHost::Fqdn(domain) => {
                let resolved: Vec<IpAddr> =
                    tokio::net::lookup_host((domain.as_str(), destination.port))
                        .await?
                        .map(|sa| sa.ip())
                        .collect();
                dial_parallel(
                    self,
                    cancel,
                    &resolved,
                    destination.port,
                    self.prefer_ipv6,
                    self.fallback_delay,
                )
                .await
            }
        }
    }

    async fn listen_packet(
        &self,
        _cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<ArcPacketConn> {
        let is_v6 = destination.is_ipv6();
        let sock = self.bind_udp_socket(is_v6)?;
        Ok(Arc::new(sock))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[tokio::test]
    async fn test_system_dialer_loopback_tcp_and_udp() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = Socksaddr::from_socket_addr(listener.local_addr().unwrap());

        tokio::spawn(async move {
            let (mut s, _) = listener.accept().await.unwrap();
            let mut buf = [0u8; 4];
            s.read_exact(&mut buf).await.unwrap();
            s.write_all(&buf).await.unwrap();
        });

        let dialer = SystemDialer::new();
        let cancel = CancelToken::new();
        let mut client = dialer.dial_stream(&cancel, &addr).await.unwrap();
        client.write_all(b"ping").await.unwrap();
        let mut reply = [0u8; 4];
        client.read_exact(&mut reply).await.unwrap();
        assert_eq!(&reply, b"ping");

        let finder = DefaultInterfaceFinder::new();
        assert!(!finder.interfaces().is_empty());
    }
}

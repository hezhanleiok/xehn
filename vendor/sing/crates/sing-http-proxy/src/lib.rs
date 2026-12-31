//! Async HTTP `CONNECT` and plain HTTP proxy client and server handshake (`protocol/http` parity).

use std::collections::BTreeMap;
use std::io;

use async_trait::async_trait;
use base64::Engine;
use sing_core::{Authenticator, CancelToken, PacketBuf, Socksaddr};
use sing_io::{ArcPacketConn, BoxStream, CachedStream, Dialer};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};

const MAX_HEADER_LINE: usize = 8192;
const MAX_HEADER_COUNT: usize = 128;
/// Maximum cumulative HTTP request header size (`http.DefaultMaxHeaderBytes` = 1 MiB, `df90200`).
pub const DEFAULT_MAX_HEADER_BYTES: usize = 1 << 20;

#[derive(Clone, Debug, Default)]
pub struct HttpProxyClientOptions {
    pub server: Socksaddr,
    pub username: String,
    pub password: String,
    pub host_override: Option<String>,
    pub path: Option<String>,
    pub headers: BTreeMap<String, Vec<String>>,
}

/// Async HTTP `CONNECT` outbound proxy client (`protocol/http.Client` parity).
#[derive(Clone)]
pub struct HttpProxyClient<D> {
    pub dialer: D,
    pub options: HttpProxyClientOptions,
}

impl<D: Dialer> HttpProxyClient<D> {
    pub fn new(dialer: D, options: HttpProxyClientOptions) -> Self {
        Self { dialer, options }
    }
}

#[async_trait]
impl<D: Dialer> Dialer for HttpProxyClient<D> {
    async fn dial_stream(
        &self,
        cancel: &CancelToken,
        destination: &Socksaddr,
    ) -> io::Result<BoxStream> {
        if self.options.host_override.is_some() && self.options.path.is_some() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "Host header and path are not allowed at the same time",
            ));
        }

        let stream = self
            .dialer
            .dial_stream(cancel, &self.options.server)
            .await?;
        let mut reader = BufReader::new(stream);

        let target = destination.to_string();
        let req_target = self.options.path.as_deref().unwrap_or(&target);
        let host_hdr = self.options.host_override.as_deref().unwrap_or(&target);

        let mut raw_req = format!(
            "CONNECT {req_target} HTTP/1.1\r\nHost: {host_hdr}\r\nProxy-Connection: Keep-Alive\r\n"
        );
        for (k, vals) in &self.options.headers {
            if !k.eq_ignore_ascii_case("host") {
                for v in vals {
                    raw_req.push_str(&format!("{k}: {v}\r\n"));
                }
            }
        }
        if !self.options.username.is_empty() {
            let cred = format!("{}:{}", self.options.username, self.options.password);
            let encoded = base64::engine::general_purpose::STANDARD.encode(cred.as_bytes());
            raw_req.push_str(&format!("Proxy-Authorization: Basic {encoded}\r\n"));
        }
        raw_req.push_str("\r\n");

        let handshake = async {
            reader.get_mut().write_all(raw_req.as_bytes()).await?;
            reader.get_mut().flush().await?;

            let status_line = read_crlf_line(&mut reader).await?;
            let status_code = parse_http_status_code(&status_line)?;
            // Drain response headers until empty line
            for _ in 0..MAX_HEADER_COUNT {
                let line = read_crlf_line(&mut reader).await?;
                if line.is_empty() {
                    break;
                }
            }

            if status_code == 200 {
                let buffered = reader.buffer().to_vec();
                let inner = reader.into_inner();
                if buffered.is_empty() {
                    Ok(inner)
                } else {
                    Ok(Box::new(CachedStream::new(inner, PacketBuf::from_vec(buffered))) as BoxStream)
                }
            } else {
                match status_code {
                    407 => Err(io::Error::new(
                        io::ErrorKind::PermissionDenied,
                        "authentication required",
                    )),
                    405 => Err(io::Error::new(
                        io::ErrorKind::Unsupported,
                        "method not allowed",
                    )),
                    _ => Err(io::Error::other(format!("unexpected status: {status_line}"))),
                }
            }
        };

        tokio::select! {
            _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "http connect cancelled")),
            res = handshake => res,
        }
    }

    async fn listen_packet(
        &self,
        _cancel: &CancelToken,
        _destination: &Socksaddr,
    ) -> io::Result<ArcPacketConn> {
        Err(io::Error::new(
            io::ErrorKind::Unsupported,
            "HTTP CONNECT proxy does not support raw UDP ListenPacket",
        ))
    }
}

pub struct AcceptedHttpProxyRequest {
    pub stream: BoxStream,
    pub destination: Socksaddr,
    pub is_connect: bool,
    pub username: Option<String>,
}

/// Server-side HTTP `CONNECT` & plain HTTP proxy request acceptor (`protocol/http.HandleConnectionEx` parity).
pub async fn server_accept_http_proxy(
    stream: BoxStream,
    authenticator: Option<&Authenticator>,
) -> io::Result<AcceptedHttpProxyRequest> {
    server_accept_http_proxy_with_limit(stream, authenticator, DEFAULT_MAX_HEADER_BYTES).await
}

/// Server-side HTTP proxy request acceptor with configurable cumulative header limit (`df90200`).
pub async fn server_accept_http_proxy_with_limit(
    stream: BoxStream,
    authenticator: Option<&Authenticator>,
    max_header_bytes: usize,
) -> io::Result<AcceptedHttpProxyRequest> {
    let mut reader = BufReader::new(stream);
    let mut remaining_header_bytes = max_header_bytes;
    let request_line = match read_header_line_limited(&mut reader, &mut remaining_header_bytes).await {
        Ok(line) => line,
        Err(e) if is_header_too_large(&e) => {
            let _ = write_431_header_too_large(reader.get_mut()).await;
            return Err(e);
        }
        Err(e) => return Err(e),
    };
    let mut parts = request_line.split_whitespace();
    let method = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "empty HTTP request line"))?;
    let target = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing HTTP request URI"))?;
    let version = parts.next().unwrap_or("HTTP/1.1");

    let mut headers: Vec<(String, String)> = Vec::new();
    let mut host_header: Option<String> = None;
    let mut proxy_auth: Option<String> = None;
    let mut saw_end_of_headers = false;

    for _ in 0..MAX_HEADER_COUNT {
        let line = match read_header_line_limited(&mut reader, &mut remaining_header_bytes).await {
            Ok(line) => line,
            Err(e) if is_header_too_large(&e) => {
                let _ = write_431_header_too_large(reader.get_mut()).await;
                return Err(e);
            }
            Err(e) => return Err(e),
        };
        if line.is_empty() {
            saw_end_of_headers = true;
            break;
        }
        if let Some((k, v)) = line.split_once(':') {
            let key = k.trim();
            let val = v.trim();
            if key.eq_ignore_ascii_case("host") {
                host_header = Some(val.to_string());
            } else if key.eq_ignore_ascii_case("proxy-authorization") {
                proxy_auth = Some(val.to_string());
            } else if !key.eq_ignore_ascii_case("proxy-connection") {
                headers.push((key.to_string(), val.to_string()));
            }
        }
    }
    if !saw_end_of_headers {
        let _ = write_431_header_too_large(reader.get_mut()).await;
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "http: request header too large",
        ));
    }

    let mut authed_user = None;
    if let Some(auth) = authenticator {
        let verified = proxy_auth
            .as_deref()
            .and_then(parse_basic_auth)
            .filter(|(u, p)| auth.verify(u, p));
        match verified {
            Some((u, _)) => authed_user = Some(u),
            None => {
                // `a9dd132`: comma-separated auth-param syntax per RFC 7235 / RFC 7617.
                let _ = reader
                    .get_mut()
                    .write_all(
                        b"HTTP/1.1 407 Proxy Authentication Required\r\n\
                          Proxy-Authenticate: Basic realm=\"sing-box\", charset=\"UTF-8\"\r\n\
                          Content-Length: 0\r\n\r\n",
                    )
                    .await;
                return Err(io::Error::new(
                    io::ErrorKind::PermissionDenied,
                    "http proxy authentication failed",
                ));
            }
        }
    }

    if method.eq_ignore_ascii_case("CONNECT") {
        let dst = Socksaddr::parse(target);
        if !dst.is_valid() || dst.port == 0 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("invalid CONNECT destination: {target}"),
            ));
        }
        reader
            .get_mut()
            .write_all(b"HTTP/1.1 200 Connection established\r\n\r\n")
            .await?;
        reader.get_mut().flush().await?;
        let buffered = reader.buffer().to_vec();
        let inner = reader.into_inner();
        let out_stream: BoxStream = if buffered.is_empty() {
            inner
        } else {
            Box::new(CachedStream::new(inner, PacketBuf::from_vec(buffered)))
        };
        Ok(AcceptedHttpProxyRequest {
            stream: out_stream,
            destination: dst,
            is_connect: true,
            username: authed_user,
        })
    } else {
        // Plain HTTP proxy request: rewrite absolute URI (`http://host:port/path`) into origin-form
        // and prepend the reconstructed HTTP request + any buffered body bytes!
        let (dst, rel_path) = parse_plain_http_target(target, host_header.as_deref())?;
        let mut rebuilt = format!("{method} {rel_path} {version}\r\n");
        if let Some(h) = &host_header {
            rebuilt.push_str(&format!("Host: {h}\r\n"));
        } else {
            rebuilt.push_str(&format!("Host: {}\r\n", dst.host_str()));
        }
        for (k, v) in &headers {
            rebuilt.push_str(&format!("{k}: {v}\r\n"));
        }
        rebuilt.push_str("\r\n");

        let mut prefix_bytes = rebuilt.into_bytes();
        prefix_bytes.extend_from_slice(reader.buffer());
        let inner = reader.into_inner();
        let out_stream: BoxStream =
            Box::new(CachedStream::new(inner, PacketBuf::from_vec(prefix_bytes)));
        Ok(AcceptedHttpProxyRequest {
            stream: out_stream,
            destination: dst,
            is_connect: false,
            username: authed_user,
        })
    }
}

fn parse_basic_auth(header_val: &str) -> Option<(String, String)> {
    let b64 = header_val
        .strip_prefix("Basic ")
        .or_else(|| header_val.strip_prefix("basic "))?
        .trim();
    let decoded = base64::engine::general_purpose::STANDARD.decode(b64).ok()?;
    let s = String::from_utf8(decoded).ok()?;
    let (u, p) = s.split_once(':')?;
    Some((u.to_string(), p.to_string()))
}

fn parse_plain_http_target(target: &str, host_hdr: Option<&str>) -> io::Result<(Socksaddr, String)> {
    if let Some(rest) = target
        .strip_prefix("http://")
        .or_else(|| target.strip_prefix("HTTP://"))
    {
        let (authority, path) = match rest.find('/') {
            Some(idx) => (&rest[..idx], &rest[idx..]),
            None => (rest, "/"),
        };
        let mut dst = Socksaddr::parse(authority);
        if dst.port == 0 {
            dst.port = 80;
        }
        return Ok((dst, path.to_string()));
    }
    if let Some(h) = host_hdr {
        let mut dst = Socksaddr::parse(h);
        if dst.port == 0 {
            dst.port = 80;
        }
        return Ok((dst, target.to_string()));
    }
    Err(io::Error::new(
        io::ErrorKind::InvalidInput,
        format!("cannot determine destination for HTTP proxy URI: {target}"),
    ))
}

fn parse_http_status_code(status_line: &str) -> io::Result<u16> {
    let code_str = status_line
        .split_whitespace()
        .nth(1)
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "malformed HTTP status line"))?;
    code_str
        .parse::<u16>()
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "invalid HTTP status code"))
}

async fn read_crlf_line<R: tokio::io::AsyncBufRead + Unpin>(reader: &mut R) -> io::Result<String> {
    let mut budget = MAX_HEADER_LINE;
    read_header_line_limited(reader, &mut budget).await
}

async fn read_header_line_limited<R: tokio::io::AsyncBufRead + Unpin>(
    reader: &mut R,
    remaining_budget: &mut usize,
) -> io::Result<String> {
    if *remaining_budget == 0 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "http: request header too large",
        ));
    }
    let cap = (*remaining_budget).min(MAX_HEADER_LINE) + 1;
    let mut line = Vec::new();
    let n = (&mut *reader)
        .take(cap as u64)
        .read_until(b'\n', &mut line)
        .await?;
    if n == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "unexpected EOF reading HTTP header line",
        ));
    }
    if !line.ends_with(b"\n") || n > *remaining_budget {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "http: request header too large",
        ));
    }
    *remaining_budget -= n;
    line.pop();
    if line.ends_with(b"\r") {
        line.pop();
    }
    String::from_utf8(line).map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))
}

fn is_header_too_large(err: &io::Error) -> bool {
    err.kind() == io::ErrorKind::InvalidData
        && err.to_string().contains("http: request header too large")
}

async fn write_431_header_too_large<W: tokio::io::AsyncWrite + Unpin>(
    writer: &mut W,
) -> io::Result<()> {
    writer
        .write_all(
            b"HTTP/1.1 431 Request Header Fields Too Large\r\n\
              Content-Type: text/plain; charset=utf-8\r\n\
              Connection: close\r\n\r\n\
              431 Request Header Fields Too Large",
        )
        .await?;
    writer.flush().await
}

#[cfg(test)]
mod tests {
    use super::*;
    use sing_core::AuthUser;

    #[tokio::test]
    async fn test_http_connect_client_and_server_with_basic_auth() {
        struct DuplexDialer(tokio::sync::Mutex<Option<BoxStream>>);
        #[async_trait]
        impl Dialer for DuplexDialer {
            async fn dial_stream(
                &self,
                _cancel: &CancelToken,
                _destination: &Socksaddr,
            ) -> io::Result<BoxStream> {
                self.0
                    .lock()
                    .await
                    .take()
                    .ok_or_else(|| io::Error::other("used"))
            }
            async fn listen_packet(
                &self,
                _cancel: &CancelToken,
                _destination: &Socksaddr,
            ) -> io::Result<ArcPacketConn> {
                Err(io::Error::new(io::ErrorKind::Unsupported, "unused"))
            }
        }

        let auth = Authenticator::new([AuthUser {
            username: "bob".to_string(),
            password: "pw".to_string(),
        }]);
        let (a, b) = tokio::io::duplex(4096);

        let server_task = tokio::spawn(async move {
            let mut accepted = server_accept_http_proxy(Box::new(b), Some(&auth))
                .await
                .unwrap();
            assert!(accepted.is_connect);
            assert_eq!(accepted.destination, Socksaddr::parse("api.github.com:443"));
            assert_eq!(accepted.username.as_deref(), Some("bob"));
            let mut buf = [0u8; 4];
            accepted.stream.read_exact(&mut buf).await.unwrap();
            assert_eq!(&buf, b"ping");
            accepted.stream.write_all(b"pong").await.unwrap();
        });

        let client = HttpProxyClient::new(
            DuplexDialer(tokio::sync::Mutex::new(Some(Box::new(a)))),
            HttpProxyClientOptions {
                server: Socksaddr::parse("127.0.0.1:8080"),
                username: "bob".to_string(),
                password: "pw".to_string(),
                ..HttpProxyClientOptions::default()
            },
        );

        let cancel = CancelToken::new();
        let mut s = client
            .dial_stream(&cancel, &Socksaddr::parse("api.github.com:443"))
            .await
            .unwrap();
        s.write_all(b"ping").await.unwrap();
        let mut out = [0u8; 4];
        s.read_exact(&mut out).await.unwrap();
        assert_eq!(&out, b"pong");
        server_task.await.unwrap();
    }

    #[tokio::test]
    async fn test_http_proxy_header_limit_431_and_407_challenge_syntax() {
        // 1) Exceed header size limit (`df90200`) -> 431 Request Header Fields Too Large
        let (mut client, server) = tokio::io::duplex(4096);
        let server_task = tokio::spawn(async move {
            server_accept_http_proxy_with_limit(Box::new(server), None, 64).await
        });
        client
            .write_all(
                b"CONNECT example.com:443 HTTP/1.1\r\n\
                  Host: example.com:443\r\n\
                  X-Oversized: 0123456789abcdef0123456789abcdef\r\n\r\n",
            )
            .await
            .unwrap();
        assert!(server_task.await.unwrap().is_err());
        let mut resp = Vec::new();
        client.read_to_end(&mut resp).await.unwrap();
        let resp_str = String::from_utf8_lossy(&resp);
        assert!(resp_str.starts_with("HTTP/1.1 431 Request Header Fields Too Large\r\n"));

        // 2) Missing auth (`a9dd132`) -> comma-separated `Basic realm="sing-box", charset="UTF-8"`
        let auth = Authenticator::new([AuthUser {
            username: "u".to_string(),
            password: "p".to_string(),
        }]);
        let (mut client2, server2) = tokio::io::duplex(4096);
        let server_task2 =
            tokio::spawn(async move { server_accept_http_proxy(Box::new(server2), Some(&auth)).await });
        client2
            .write_all(b"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
            .await
            .unwrap();
        assert!(server_task2.await.unwrap().is_err());
        let mut resp2 = Vec::new();
        client2.read_to_end(&mut resp2).await.unwrap();
        let resp2_str = String::from_utf8_lossy(&resp2);
        assert!(resp2_str.contains("Proxy-Authenticate: Basic realm=\"sing-box\", charset=\"UTF-8\"\r\n"));
    }
}

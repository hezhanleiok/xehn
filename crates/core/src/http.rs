//! Minimal HTTP status probes for the outbound health checks.
//!
//! Deliberately dependency-free: one GET over a TCP socket, parse the status
//! line, close. No connection pooling, no redirects, no body handling.

use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream, ToSocketAddrs};
use std::time::{Duration, Instant};

/// Parse `http://host[:port][/path]` into `(host, port, path)`.
pub fn parse_http_url(url: &str) -> Result<(String, u16, String), String> {
    let rest = url
        .strip_prefix("http://")
        .ok_or_else(|| format!("only http:// probe URLs are supported: {url}"))?;
    let (authority, path) = match rest.find('/') {
        Some(idx) => (&rest[..idx], &rest[idx..]),
        None => (rest, "/"),
    };
    let (host, port) = match authority.rsplit_once(':') {
        Some((h, p)) => (
            h.to_string(),
            p.parse::<u16>()
                .map_err(|_| format!("bad port in probe URL: {url}"))?,
        ),
        None => (authority.to_string(), 80),
    };
    if host.is_empty() {
        return Err(format!("missing host in probe URL: {url}"));
    }
    Ok((host, port, path.to_string()))
}

fn resolve(host: &str, port: u16) -> Result<SocketAddr, String> {
    let addrs = (host, port)
        .to_socket_addrs()
        .map_err(|e| format!("resolve {host}:{port}: {e}"))?;
    addrs
        .into_iter()
        .next()
        .ok_or_else(|| format!("no address for {host}:{port}"))
}

/// Send a raw HTTP/1.0 request over `stream` and return the status code once
/// the status line has arrived. Reads at most 1 KiB.
fn status_over_stream(mut stream: TcpStream, request: &str) -> Result<u16, String> {
    stream
        .write_all(request.as_bytes())
        .map_err(|e| format!("send: {e}"))?;
    let mut buf = [0u8; 1024];
    let mut len = 0usize;
    loop {
        match stream.read(&mut buf[len..]) {
            Ok(0) => break,
            Ok(n) => {
                len += n;
                if let Some(pos) = buf[..len].windows(2).position(|w| w == b"\r\n") {
                    let line = String::from_utf8_lossy(&buf[..pos]);
                    let mut parts = line.split_whitespace();
                    let proto = parts.next().unwrap_or("");
                    if !proto.starts_with("HTTP/") {
                        return Err(format!("bad status line: {line}"));
                    }
                    let code = parts
                        .next()
                        .and_then(|c| c.parse::<u16>().ok())
                        .ok_or_else(|| format!("bad status code: {line}"))?;
                    return Ok(code);
                }
                if len == buf.len() {
                    return Err("status line too long".into());
                }
            }
            Err(e) => return Err(format!("read: {e}")),
        }
    }
    Err("connection closed before status line".into())
}

fn apply_timeouts(stream: &TcpStream, deadline: Instant) -> Result<(), String> {
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err("deadline exceeded".into());
    }
    let rem = remaining.min(Duration::from_secs(30));
    stream
        .set_read_timeout(Some(rem))
        .map_err(|e| format!("set timeout: {e}"))?;
    stream
        .set_write_timeout(Some(rem))
        .map_err(|e| format!("set timeout: {e}"))?;
    Ok(())
}

/// GET `url` directly (no proxy) and return its HTTP status code.
pub fn probe_url_direct(url: &str, deadline: Instant) -> Result<u16, String> {
    let (host, port, path) = parse_http_url(url)?;
    let addr = resolve(&host, port)?;
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err("deadline exceeded".into());
    }
    let stream = TcpStream::connect_timeout(&addr, remaining).map_err(|e| format!("connect: {e}"))?;
    apply_timeouts(&stream, deadline)?;
    let request = format!(
        "GET {path} HTTP/1.1\r\nHost: {host}\r\nUser-Agent: xehn-health/1\r\nAccept: */*\r\nConnection: close\r\n\r\n"
    );
    status_over_stream(stream, &request)
}

/// GET `url` through an HTTP proxy on `127.0.0.1:proxy_port` (the mixed port
/// of mihomo speaks plain HTTP proxy) and return the origin status code.
pub fn probe_url_via_http_proxy(
    proxy_port: u16,
    url: &str,
    deadline: Instant,
) -> Result<u16, String> {
    let (host, port, path) = parse_http_url(url)?;
    let addr = SocketAddr::from(([127, 0, 0, 1], proxy_port));
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err("deadline exceeded".into());
    }
    let stream = TcpStream::connect_timeout(&addr, remaining)
        .map_err(|e| format!("connect proxy 127.0.0.1:{proxy_port}: {e}"))?;
    apply_timeouts(&stream, deadline)?;
    let absolute = format!("http://{host}:{port}{path}");
    let request = format!(
        "GET {absolute} HTTP/1.1\r\nHost: {host}:{port}\r\nUser-Agent: xehn-health/1\r\nAccept: */*\r\nProxy-Connection: close\r\nConnection: close\r\n\r\n"
    );
    status_over_stream(stream, &request)
}

/// GET `url` through the mixed-port HTTP proxy and return the response body as
/// UTF-8 text (used for the post-connect exit-IP lookup). Returns as soon as
/// `Content-Length` bytes or the terminating chunk of `Transfer-Encoding:
/// chunked` arrive — never blocks until EOF on WebSocket/keep-alive tunnels.
pub fn fetch_via_http_proxy(
    proxy_port: u16,
    url: &str,
    deadline: Instant,
    max_bytes: usize,
) -> Result<String, String> {
    let (host, port, path) = parse_http_url(url)?;
    let addr = SocketAddr::from(([127, 0, 0, 1], proxy_port));
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err("deadline exceeded".into());
    }
    let mut stream = TcpStream::connect_timeout(&addr, remaining)
        .map_err(|e| format!("connect proxy 127.0.0.1:{proxy_port}: {e}"))?;
    apply_timeouts(&stream, deadline)?;
    let host_hdr = if port == 80 {
        host.clone()
    } else {
        format!("{host}:{port}")
    };
    let absolute = if port == 80 {
        format!("http://{host}{path}")
    } else {
        format!("http://{host}:{port}{path}")
    };
    let request = format!(
        "GET {absolute} HTTP/1.1\r\nHost: {host_hdr}\r\nUser-Agent: xehn/1\r\nAccept: */*\r\nConnection: close\r\n\r\n"
    );
    stream
        .write_all(request.as_bytes())
        .map_err(|e| format!("send: {e}"))?;
    let mut raw: Vec<u8> = Vec::new();
    let mut buf = [0u8; 4096];
    let mut head_end: Option<usize> = None;
    let mut content_len: Option<usize> = None;
    let mut chunked = false;
    loop {
        if let Some(split) = head_end {
            let body = &raw[split + 4..];
            if let Some(cl) = content_len
                && body.len() >= cl
            {
                break;
            }
            if chunked && is_chunked_complete(body) {
                break;
            }
        }
        if raw.len() >= max_bytes + 8192 {
            break;
        }
        match stream.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => {
                raw.extend_from_slice(&buf[..n]);
                if head_end.is_none()
                    && let Some(split) = raw.windows(4).position(|w| w == b"\r\n\r\n")
                {
                    head_end = Some(split);
                    let head = String::from_utf8_lossy(&raw[..split]);
                    for l in head.lines().skip(1) {
                        let lower = l.to_ascii_lowercase();
                        if let Some(v) = lower.strip_prefix("content-length:") {
                            content_len = v.trim().parse::<usize>().ok();
                        } else if lower.starts_with("transfer-encoding:")
                            && lower.contains("chunked")
                        {
                            chunked = true;
                        }
                    }
                }
            }
            Err(e) => {
                // If headers + a complete body already arrived before a read
                // timeout waiting for EOF, keep the response instead of losing it.
                if let Some(split) = head_end {
                    let body = &raw[split + 4..];
                    let complete = content_len.is_some_and(|cl| body.len() >= cl)
                        || (chunked && is_chunked_complete(body))
                        || (!chunked && content_len.is_none() && !body.is_empty());
                    if complete {
                        break;
                    }
                }
                return Err(format!("read: {e}"));
            }
        }
    }
    let split = head_end
        .or_else(|| raw.windows(4).position(|w| w == b"\r\n\r\n"))
        .ok_or_else(|| "malformed proxy response".to_string())?;
    let head = String::from_utf8_lossy(&raw[..split]).to_string();
    let status_line = head.lines().next().unwrap_or("");
    let code = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|c| c.parse::<u16>().ok())
        .ok_or_else(|| format!("bad status line: {status_line}"))?;
    if code != 200 {
        return Err(format!("HTTP {code}"));
    }
    let body = &raw[split + 4..];
    let bytes = if chunked {
        decode_chunked(body, max_bytes)
    } else if let Some(cl) = content_len {
        body[..body.len().min(cl).min(max_bytes)].to_vec()
    } else {
        body[..body.len().min(max_bytes)].to_vec()
    };
    Ok(String::from_utf8_lossy(&bytes).to_string())
}

fn is_chunked_complete(body: &[u8]) -> bool {
    body == b"0\r\n\r\n" || body.ends_with(b"\r\n0\r\n\r\n")
}

fn decode_chunked(mut body: &[u8], max_bytes: usize) -> Vec<u8> {
    let mut out = Vec::new();
    while let Some(pos) = body.windows(2).position(|w| w == b"\r\n") {
        let size_str = String::from_utf8_lossy(&body[..pos]);
        let size = usize::from_str_radix(size_str.split(';').next().unwrap_or("").trim(), 16)
            .unwrap_or(0);
        body = &body[pos + 2..];
        if size == 0 || body.len() < size {
            break;
        }
        let take = size.min(max_bytes.saturating_sub(out.len()));
        out.extend_from_slice(&body[..take]);
        body = &body[size..];
        if body.starts_with(b"\r\n") {
            body = &body[2..];
        }
        if out.len() >= max_bytes {
            break;
        }
    }
    out
}

/// GET a control URL (e.g. mihomo's `/version`) with extra request headers.
pub fn probe_control(
    addr_host: &str,
    port: u16,
    path: &str,
    headers: &[(&str, &str)],
    deadline: Instant,
) -> Result<u16, String> {
    let addr = resolve(addr_host, port)?;
    let remaining = deadline.saturating_duration_since(Instant::now());
    if remaining.is_zero() {
        return Err("deadline exceeded".into());
    }
    let stream = TcpStream::connect_timeout(&addr, remaining).map_err(|e| format!("connect: {e}"))?;
    apply_timeouts(&stream, deadline)?;
    let mut request = format!(
        "GET {path} HTTP/1.1\r\nHost: {addr_host}:{port}\r\nUser-Agent: xehn-health/1\r\nConnection: close\r\n"
    );
    for (k, v) in headers {
        request.push_str(k);
        request.push_str(": ");
        request.push_str(v);
        request.push_str("\r\n");
    }
    request.push_str("\r\n");
    status_over_stream(stream, &request)
}

/// Whether an HTTP status counts as healthy (`2xx` or `3xx`).
pub fn is_ok_status(code: u16) -> bool {
    (200..400).contains(&code)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::TcpListener;

    #[test]
    fn fetch_via_http_proxy_returns_on_content_length_without_eof() {
        let lst = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = lst.local_addr().unwrap().port();
        let srv = std::thread::spawn(move || {
            let (mut s, _) = lst.accept().unwrap();
            let mut req = [0u8; 512];
            let _ = s.read(&mut req);
            let body = r#"{"status":"success","query":"1.2.3.4"}"#;
            let resp = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            s.write_all(resp.as_bytes()).unwrap();
            s.flush().unwrap();
            // Deliberately hold socket open (mimics WebSocket proxy not sending FIN).
            std::thread::sleep(Duration::from_secs(3));
        });
        let t0 = Instant::now();
        let out = fetch_via_http_proxy(
            port,
            "http://ip-api.com/json/",
            Instant::now() + Duration::from_secs(5),
            8192,
        )
        .unwrap();
        assert!(out.contains("1.2.3.4"), "got {out}");
        assert!(t0.elapsed() < Duration::from_secs(1), "took {:?}", t0.elapsed());
        let _ = srv.join();
    }
}

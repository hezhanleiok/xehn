//! Node latency measurement through mihomo's REST API:
//! `GET /proxies/<urlencoded name>/delay?timeout=<ms>&url=<url>` returns
//! `{"delay": <ms>}` on success and 503/504/408 on failure.

use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::time::{Duration, Instant};

/// Percent-encode one URL component (unreserved characters kept).
pub fn pct_encode(s: &str) -> String {
    let mut out = String::with_capacity(s.len() * 2);
    for b in s.bytes() {
        let keep = b.is_ascii_alphanumeric() || matches!(b, b'-' | b'.' | b'_' | b'~');
        if keep {
            out.push(b as char);
        } else {
            out.push_str(&format!("%{b:02X}"));
        }
    }
    out
}

/// Minimal HTTP/1.1 GET to a local control endpoint; returns `(status, body)`.
fn local_http_get(port: u16, path_and_query: &str, timeout: Duration) -> Result<(u16, String), String> {
    let addr = SocketAddr::from(([127, 0, 0, 1], port));
    let stream = TcpStream::connect_timeout(&addr, timeout)
        .map_err(|e| format!("connect 127.0.0.1:{port}: {e}"))?;
    stream
        .set_read_timeout(Some(timeout))
        .map_err(|e| format!("timeout: {e}"))?;
    stream
        .set_write_timeout(Some(timeout))
        .map_err(|e| format!("timeout: {e}"))?;
    let req = format!(
        "GET {path_and_query} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nUser-Agent: xehn-delay/1\r\nConnection: close\r\n\r\n"
    );
    let mut w = stream
        .try_clone()
        .map_err(|e| format!("clone stream: {e}"))?;
    w.write_all(req.as_bytes()).map_err(|e| format!("send: {e}"))?;
    let mut raw = Vec::new();
    let mut reader = stream;
    let _ = reader.read_to_end(&mut raw);
    let text = String::from_utf8_lossy(&raw);
    let (head, body) = text.split_once("\r\n\r\n").unwrap_or((&text, ""));
    let status = head
        .lines()
        .next()
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|c| c.parse::<u16>().ok())
        .ok_or_else(|| format!("bad response: {}", text.chars().take(80).collect::<String>()))?;
    Ok((status, body.to_string()))
}

/// Measure the delay of proxy `name` via the running mihomo API on `api_port`.
/// Returns milliseconds; timeout / refused / HTTP error map to a message.
pub fn measure_delay(
    api_port: u16,
    name: &str,
    test_url: &str,
    timeout_ms: u32,
) -> Result<u64, String> {
    let path = format!(
        "/proxies/{}/delay?timeout={}&url={}",
        pct_encode(name),
        timeout_ms,
        pct_encode(test_url)
    );
    let started = Instant::now();
    let budget = Duration::from_millis(timeout_ms as u64 + 2000);
    let (status, body) = local_http_get(api_port, &path, budget)?;
    if status == 200 {
        if let Ok(v) = serde_json::from_str::<serde_json::Value>(&body)
            && let Some(ms) = v.get("delay").and_then(|d| d.as_u64())
        {
            return Ok(ms);
        }
        // Some mihomo builds return an empty 200 on a fast local answer.
        return Ok(started.elapsed().as_millis() as u64);
    }
    let msg = serde_json::from_str::<serde_json::Value>(&body)
        .ok()
        .and_then(|v| v.get("message").and_then(|m| m.as_str()).map(|s| s.to_string()))
        .unwrap_or_else(|| format!("HTTP {status}"));
    Err(msg)
}

/// Ask mihomo to test every proxy of `group` in one call:
/// `GET /group/<name>/delay?url=...&timeout=<ms>` returns a flat map of
/// proxy name -> delay (ms) for the proxies that answered. The core schedules
/// the probes itself with its own concurrency, which is how the Go client
/// tests 100+ OpenVPN relays in ~10 s.
pub fn group_delay(
    api_port: u16,
    group: &str,
    test_url: &str,
    timeout_ms: u32,
) -> Result<std::collections::HashMap<String, i64>, String> {
    let path = format!(
        "/group/{}/delay?timeout={}&url={}",
        pct_encode(group),
        timeout_ms,
        pct_encode(test_url)
    );
    let budget = Duration::from_millis(timeout_ms as u64 + 20_000);
    let (status, body) = local_http_get(api_port, &path, budget)?;
    if status != 200 {
        return Err(format!(
            "group delay HTTP {status}: {}",
            body.chars().take(160).collect::<String>()
        ));
    }
    let map: std::collections::HashMap<String, i64> =
        serde_json::from_str(&body).map_err(|e| format!("group delay json: {e}"))?;
    Ok(map.into_iter().filter(|(_, v)| *v > 0).collect())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pct_encode_handles_spaces_and_unicode() {
        assert_eq!(pct_encode("Local Proxy"), "Local%20Proxy");
        assert_eq!(pct_encode("JP-01/a"), "JP-01%2Fa");
        let enc = pct_encode("香港 01");
        assert!(enc.starts_with("%E9%A6%99%E6%B8%AF%2001"), "{enc}");
    }
}

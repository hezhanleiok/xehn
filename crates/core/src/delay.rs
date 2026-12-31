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

/// Render an isolated X-Core YAML config that probes subscription `proxies` in
/// waves of `chunk_size` via `GET /group/<group>/delay`. Returns `(yaml, waves)`
/// where each wave is `(group_name, proxy_names)`.
pub fn render_sub_probe_yaml(
    proxies: &[crate::sub::ProxySpec],
    chunk_size: usize,
) -> Result<(String, Vec<(String, Vec<String>)>), String> {
    use std::collections::HashSet;
    use std::fmt::Write as _;

    let chunk_size = chunk_size.max(1);
    let mut seen = HashSet::new();
    let mut dedup: Vec<&crate::sub::ProxySpec> = Vec::new();
    for p in proxies {
        if !p.name.trim().is_empty() && seen.insert(p.name.as_str()) {
            dedup.push(p);
        }
    }
    if dedup.is_empty() {
        return Err("没有可测延迟的节点".into());
    }

    let mut b = String::new();
    b.push_str("# generated by xehn (isolated subscription latency probe)\n");
    b.push_str("mixed-port: 0\nallow-lan: false\nbind-address: 127.0.0.1\nmode: rule\nlog-level: warn\nipv6: true\nexternal-controller: 127.0.0.1:0\ntcp-concurrent: true\nunified-delay: true\n");
    b.push_str("dns:\n  enable: true\n  ipv6: true\n  cache-algorithm: arc\n  respect-rules: false\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver:\n    - https://8.8.8.8/dns-query\n    - https://1.1.1.1/dns-query\n");
    b.push_str("proxies:\n");
    for p in &dedup {
        let _ = writeln!(
            b,
            "  - name: {}\n    type: {}",
            crate::config::go_quote(&p.name),
            crate::config::go_quote(&p.kind)
        );
        for (k, v) in &p.fields {
            let _ = writeln!(b, "    {k}: {}", crate::config::sub_yaml_value(v));
        }
    }
    let mut waves: Vec<(String, Vec<String>)> = Vec::new();
    b.push_str("proxy-groups:\n");
    for (wi, chunk) in dedup.chunks(chunk_size).enumerate() {
        let gname = format!("SUB-PROBE-{wi}");
        let mut names = Vec::with_capacity(chunk.len());
        let _ = writeln!(b, "  - name: {gname}\n    type: select\n    proxies:");
        for p in chunk {
            let _ = writeln!(b, "      - {}", crate::config::go_quote(&p.name));
            names.push(p.name.clone());
        }
        waves.push((gname, names));
    }
    let first_group = &waves[0].0;
    let _ = writeln!(b, "rules:\n  - MATCH,{first_group}");
    Ok((b, waves))
}

/// Probe subscription node latencies without requiring the main client to be
/// connected: starts one isolated temporary `XcoreService`, tests nodes in
/// concurrent waves via `/group/<wave>/delay`, and streams every wave through
/// `on_wave`.
pub fn probe_proxies_isolated(
    proxies: &[crate::sub::ProxySpec],
    test_url: &str,
    timeout_ms: u32,
    mut on_wave: impl FnMut(Vec<(String, Result<u64, String>)>),
) -> Result<(), String> {
    let (yaml, waves) = render_sub_probe_yaml(proxies, 24)?;
    let mut svc = xcore::xcore::service::XcoreService::start_isolated(&yaml, 0)
        .map_err(|e| format!("启动测延迟核心失败: {e}"))?;
    let api_port = svc.api_addr.map(|a| a.port()).unwrap_or(0);
    if api_port == 0 {
        svc.stop();
        return Err("测延迟核心控制端口未绑定".into());
    }
    for (group_name, names) in waves {
        let map = match group_delay(api_port, &group_name, test_url, timeout_ms) {
            Ok(m) => m,
            Err(e) => {
                log::warn!("delay: wave {group_name} failed: {e}");
                std::collections::HashMap::new()
            }
        };
        let mut batch = Vec::with_capacity(names.len());
        for name in names {
            match map.get(&name).copied().filter(|&ms| ms > 0) {
                Some(ms) => {
                    log::info!("delay: {name} -> {ms} ms");
                    batch.push((name, Ok(ms as u64)));
                }
                None => {
                    log::warn!("delay: {name} -> 超时/不可达");
                    batch.push((name, Err("timeout".to_string())));
                }
            }
        }
        on_wave(batch);
    }
    svc.stop();
    Ok(())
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

    #[test]
    fn render_sub_probe_dedups_and_chunks() {
        let make = |name: &str| {
            let mut fields = serde_json::Map::new();
            fields.insert("server".into(), serde_json::json!("1.2.3.4"));
            fields.insert("port".into(), serde_json::json!(443));
            crate::sub::ProxySpec {
                name: name.into(),
                kind: "ss".into(),
                fields,
                delay_ms: 0,
                delay_err: false,
                cc: "JP".into(),
                sub_id: String::new(),
            }
        };
        let (yaml, waves) =
            render_sub_probe_yaml(&[make("A"), make("B"), make("A"), make("C")], 2).unwrap();
        assert_eq!(waves.len(), 2);
        assert_eq!(waves[0].1, vec!["A", "B"]);
        assert_eq!(waves[1].1, vec!["C"]);
        assert!(yaml.contains("SUB-PROBE-0"));
        assert!(yaml.contains("SUB-PROBE-1"));
        assert!(yaml.contains("MATCH,SUB-PROBE-0"));
        assert!(!yaml.contains("tun:"));
    }
}

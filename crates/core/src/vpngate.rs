//! VPN Gate OpenVPN relay list (fetch, parse, cache) for the OpenVPN exit
//! picker. Mirrors the Go client's `vpngate.go`: the CSV comes from
//! `https://www.vpngate.net/api/iphone/` (plain text, no gzip; direct
//! attempts are bounded at 6 s, proxy-backed refreshes at 25 s), each row's
//! OpenVPN profile is base64 and carries the real port/proto.
//!
//! The compiled-in default list (`vpngate_default.json.gz`, 97 relays with
//! full OpenVPN profiles and residential/datacenter classes from 2026-12-17)
//! keeps the picker populated before the first refresh.

use std::io::Read;
use std::path::PathBuf;
use std::time::Duration;

use serde::{Deserialize, Serialize};

use crate::data_dir;

pub const VPNGATE_API_URL: &str = "https://www.vpngate.net/api/iphone/";
pub const VPNGATE_PROXY_TIMEOUT: Duration = Duration::from_secs(25);
const VPNGATE_MAX_BYTES: usize = 4 * 1024 * 1024;

/// Gzip-compressed snapshot of the 2026-12-17 VPN Gate list with full OpenVPN
/// profiles (needed for the real handshake probe and for the OpenVPN exit) and
/// the residential/datacenter classification.
const DEFAULT_GZ: &[u8] = include_bytes!("vpngate_default.json.gz");

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct VpnGateNode {
    #[serde(default)]
    pub host_name: String,
    pub ip: String,
    #[serde(default)]
    pub port: u16,
    #[serde(default)]
    pub proto: String,
    #[serde(default)]
    pub country_long: String,
    #[serde(default)]
    pub country_short: String,
    /// VPN Gate's self-reported ping (milliseconds); only a fallback ordering
    /// hint — it is frequently 1 ms and is not a real measurement.
    #[serde(default)]
    pub ping_ms: i64,
    /// This session's TCP connect latency (0 = not tested, -1 = timeout,
    /// >0 = milliseconds). Persisted so measured results stay visible after reopen.
    #[serde(default)]
    pub latency_ms: i64,
    #[serde(default)]
    pub speed: i64,
    #[serde(default)]
    pub score: i64,
    #[serde(default)]
    pub operator: String,
    /// Base64 OpenVPN config from the API / mirror pool.
    #[serde(default)]
    pub profile: String,
    /// Mirror-pool config content hash (`pool/configs/<sha>.json`); lets a
    /// relay's OpenVPN profile be downloaded lazily when it is selected or its
    /// country is tested, instead of bundling thousands of profiles up front.
    #[serde(default)]
    pub profile_sha: String,
    /// Two-way line classification: "residential" (家宽) or "datacenter" (机房),
    /// mirroring the Go client's `vpnGateNode.Class` (ip-api evidence, with
    /// `public-vpn-*` hosts always datacenter).
    #[serde(default)]
    pub class: String,
}

impl VpnGateNode {
    pub fn id(&self) -> String {
        format!("{}:{}:{}", self.ip, self.port, self.proto)
    }
    pub fn is_tcp(&self) -> bool {
        self.proto.eq_ignore_ascii_case("tcp")
    }
    pub fn is_udp(&self) -> bool {
        self.proto.eq_ignore_ascii_case("udp")
    }
    pub fn is_datacenter(&self) -> bool {
        self.class.eq_ignore_ascii_case("datacenter")
            || self.host_name.to_ascii_lowercase().starts_with("public-vpn")
    }
    /// Short class tag shown on the relay row ("机房" / "家宽").
    pub fn class_tag(&self, en: bool) -> &'static str {
        if self.is_datacenter() {
            if en { "DC" } else { "机房" }
        } else if en {
            "Home"
        } else {
            "家宽"
        }
    }
}

#[derive(Serialize, Deserialize)]
struct CacheFile {
    at: String,
    nodes: Vec<VpnGateNode>,
}

pub fn cache_path() -> PathBuf {
    data_dir().join("vpngate-nodes.json")
}

fn embedded_nodes() -> Vec<VpnGateNode> {
    let mut decoder = flate2::read::GzDecoder::new(DEFAULT_GZ);
    let mut raw = String::new();
    if decoder.read_to_string(&mut raw).is_err() {
        return Vec::new();
    }
    serde_json::from_str(&raw).unwrap_or_default()
}

/// Heuristic used for freshly fetched rows before/without ip-api enrichment:
/// `public-vpn-*` is the author's datacenter fleet; a hosting keyword in the
/// operator name marks datacenter; everything else is a volunteer home line.
fn classify_node(host: &str, operator: &str) -> String {
    if host.to_ascii_lowercase().starts_with("public-vpn") {
        return "datacenter".into();
    }
    let blob = operator.to_ascii_lowercase();
    const DC_KW: &[&str] = &[
        "hosting", "cloud", "server", "datacenter", "data center", "vps", "dedicated",
        "amazon", "google", "microsoft", "oracle", "digitalocean", "linode", "vultr",
        "hetzner", "ovh", "contabo", "alibaba", "tencent", "cloudflare", "choopa",
        "leaseweb", "m247", "psychz", "quadranet", "colocrossing",
    ];
    if DC_KW.iter().any(|k| blob.contains(k)) {
        "datacenter".into()
    } else {
        "residential".into()
    }
}

fn port_tier(n: &VpnGateNode) -> u8 {
    if !n.is_tcp() {
        return 3;
    }
    match n.port {
        443 => 0,
        80 | 8080 | 995 => 1,
        _ => 2,
    }
}

/// Picker order: measured-reachable nodes first (lowest measured latency),
/// then TCP before UDP, standard ports before random high ports, the API's
/// self-reported ping, and finally the API's speed hint. Mirrors the Go
/// client's `sortVPNGateNodesByLatency` shape without the residential/datacenter
/// classification this client does not carry.
pub fn sort_nodes(nodes: &mut [VpnGateNode]) {
    nodes.sort_by(|a, b| {
        let (am, bm) = (a.latency_ms > 0, b.latency_ms > 0);
        if am != bm {
            return bm.cmp(&am);
        }
        if am && a.latency_ms != b.latency_ms {
            return a.latency_ms.cmp(&b.latency_ms);
        }
        b.is_tcp()
            .cmp(&a.is_tcp())
            .then(port_tier(a).cmp(&port_tier(b)))
            .then(a.ping_ms.cmp(&b.ping_ms))
            .then(b.speed.cmp(&a.speed))
    });
}

fn normalize(mut nodes: Vec<VpnGateNode>) -> Vec<VpnGateNode> {
    sort_nodes(&mut nodes);
    nodes
}

/// Measure TCP connect latency for every TCP relay (UDP profiles are skipped:
/// a TCP handshake says nothing about them, matching the Go client). Runs 8
/// probes concurrently with a 3 s per-node timeout, so a ~100-node list
/// finishes in roughly ten seconds instead of minutes.
pub fn probe_latency(nodes: &mut [VpnGateNode]) -> (usize, usize) {
    const WORKERS: usize = 24;
    const TIMEOUT: Duration = Duration::from_millis(2500);
    let targets: Vec<(usize, String)> = nodes
        .iter()
        .enumerate()
        .filter(|(_, n)| n.is_tcp())
        .map(|(i, n)| (i, format!("{}:{}", n.ip, n.port)))
        .collect();
    if targets.is_empty() {
        return (0, 0);
    }
    for n in nodes.iter_mut() {
        if n.is_tcp() {
            n.latency_ms = 0;
        }
    }
    let next = std::sync::atomic::AtomicUsize::new(0);
    let results: Vec<std::sync::Mutex<Vec<(usize, i64)>>> =
        (0..WORKERS).map(|_| std::sync::Mutex::new(Vec::new())).collect();
    std::thread::scope(|scope| {
        for slot in results.iter() {
            let next = &next;
            let targets = &targets;
            scope.spawn(move || {
                loop {
                    let i = next.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                    if i >= targets.len() {
                        break;
                    }
                    let (idx, addr) = &targets[i];
                    let ms = match addr.parse() {
                        Ok(sa) => {
                            let t0 = std::time::Instant::now();
                            match std::net::TcpStream::connect_timeout(&sa, TIMEOUT) {
                                Ok(_) => t0.elapsed().as_millis() as i64,
                                Err(_) => -1,
                            }
                        }
                        Err(_) => -1,
                    };
                    if let Ok(mut g) = slot.lock() {
                        g.push((*idx, ms));
                    }
                }
            });
        }
    });
    let mut ok = 0usize;
    let mut fail = 0usize;
    for slot in &results {
        if let Ok(g) = slot.lock() {
            for (idx, ms) in g.iter() {
                nodes[*idx].latency_ms = *ms;
                if *ms > 0 {
                    ok += 1;
                } else {
                    fail += 1;
                }
            }
        }
    }
    (ok, fail)
}

/// Last refreshed list, or the compiled-in snapshot when no cache exists.
pub fn load_cached() -> Vec<VpnGateNode> {
    if let Ok(raw) = std::fs::read(cache_path())
        && let Ok(file) = serde_json::from_slice::<CacheFile>(&raw)
        && !file.nodes.is_empty()
        && file
            .nodes
            .iter()
            .any(|n| !n.profile.trim().is_empty() || !n.profile_sha.trim().is_empty())
    {
        return normalize(file.nodes);
    }
    normalize(embedded_nodes())
}

/// Persist a freshly fetched list atomically.
pub fn save_cache(nodes: &[VpnGateNode]) -> Result<(), String> {
    let path = cache_path();
    if let Some(dir) = path.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0);
    let file = CacheFile {
        at: format!("unix:{now}"),
        nodes: nodes.to_vec(),
    };
    let json = serde_json::to_vec(&file).map_err(|e| format!("encode vpngate cache: {e}"))?;
    let tmp = path.with_extension("json.tmp");
    std::fs::write(&tmp, json).map_err(|e| format!("write {}: {e}", tmp.display()))?;
    std::fs::rename(&tmp, &path).map_err(|e| format!("rename {}: {e}", path.display()))
}

/// Parse the VPN Gate CSV payload. Lines before the `*` marker are ignored;
/// the header starts with `#`; each data row carries 15 comma-separated fields
/// (base64 config has no commas).
pub fn parse_csv(raw: &str) -> Vec<VpnGateNode> {
    let mut out = Vec::new();
    let mut started = false;
    for line in raw.lines() {
        let line = line.trim_end_matches(['\r', '\n']);
        if line.starts_with('*') {
            if started {
                break;
            }
            started = true;
            continue;
        }
        if !started || line.is_empty() || line.starts_with('#') {
            continue;
        }
        let cols: Vec<&str> = line.split(',').collect();
        if cols.len() < 15 {
            continue;
        }
        let (port, proto) = profile_transport(cols[14]);
        out.push(VpnGateNode {
            host_name: cols[0].to_string(),
            ip: cols[1].to_string(),
            port,
            proto,
            country_long: cols[5].to_string(),
            country_short: cols[6].to_string(),
            ping_ms: cols[3].parse().unwrap_or(9999),
            latency_ms: 0,
            speed: cols[4].parse().unwrap_or(0),
            score: cols[2].parse().unwrap_or(0),
            operator: cols[12].to_string(),
            profile: cols[14].to_string(),
            profile_sha: String::new(),
            class: classify_node(cols[0], cols[12]),
        });
        if out.len() >= 600 {
            break;
        }
    }
    normalize(out)
}

/// Decode the base64 OpenVPN profile and read `remote <ip> <port>` / `proto`.
fn profile_transport(b64: &str) -> (u16, String) {
    use base64::Engine;
    let decoded = base64::engine::general_purpose::STANDARD
        .decode(b64.trim())
        .ok()
        .and_then(|b| String::from_utf8(b).ok())
        .unwrap_or_default();
    let mut port = 443u16;
    let mut proto = "tcp".to_string();
    for line in decoded.lines() {
        let l = line.trim();
        if let Some(rest) = l.strip_prefix("remote ") {
            let parts: Vec<&str> = rest.split_whitespace().collect();
            if parts.len() >= 2
                && let Ok(p) = parts[1].parse::<u16>()
            {
                port = p;
            }
        } else if let Some(rest) = l.strip_prefix("proto ") {
            let p = rest.trim().to_ascii_lowercase();
            if !p.is_empty() {
                proto = p;
            }
        }
    }
    (port, proto)
}

/// Fetch through the system curl (hidden window): schannel handles the VPN
/// Gate endpoint's TLS where rustls' handshake is closed ("unexpected end of
/// file"), and curl honours the mixed-port HTTP proxy cleanly. Falls back to
/// ureq only when curl.exe is unavailable.
fn fetch_raw(timeout: Duration, proxy_port: Option<u16>) -> Result<String, String> {
    let secs = timeout.as_secs().max(1).to_string();
    let mut cmd = std::process::Command::new("curl.exe");
    cmd.args([
        "-sS",
        "--http1.1",
        "-m",
        &secs,
        "-L",
        "-A",
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64) xehn/0.1",
    ]);
    if let Some(port) = proxy_port {
        cmd.args(["-x", &format!("http://127.0.0.1:{port}")]);
    } else {
        cmd.args(["--noproxy", "*"]);
    }
    cmd.arg(VPNGATE_API_URL)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped());
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x0800_0000;
        cmd.creation_flags(CREATE_NO_WINDOW);
    }
    match cmd.output() {
        Ok(out) if out.status.success() && !out.stdout.is_empty() => {
            let mut bytes = out.stdout;
            bytes.truncate(VPNGATE_MAX_BYTES);
            return Ok(String::from_utf8_lossy(&bytes).into_owned());
        }
        Ok(out) => {
            let err = String::from_utf8_lossy(&out.stderr);
            // Empty body with status 0 is a timeout/blocked path.
            let msg = err.trim().lines().last().unwrap_or("").to_string();
            return Err(if msg.is_empty() {
                format!("curl exit {:?}", out.status.code())
            } else {
                msg
            });
        }
        Err(e) => {
            // curl.exe missing: fall back to ureq below.
            if e.kind() != std::io::ErrorKind::NotFound {
                return Err(format!("curl: {e}"));
            }
        }
    }
    let mut builder = ureq::AgentBuilder::new()
        .timeout(timeout)
        .user_agent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) xehn/0.1");
    if let Some(port) = proxy_port {
        let proxy = ureq::Proxy::new(format!("http://127.0.0.1:{port}"))
            .map_err(|e| format!("proxy: {e}"))?;
        builder = builder.proxy(proxy);
    }
    let agent = builder.build();
    let resp = agent
        .get(VPNGATE_API_URL)
        .set("Accept-Encoding", "identity")
        .call()
        .map_err(|e| match e {
            ureq::Error::Status(code, _) => format!("HTTP {code}"),
            other => other.to_string(),
        })?;
    let mut buf = Vec::new();
    resp.into_reader()
        .take(VPNGATE_MAX_BYTES as u64)
        .read_to_end(&mut buf)
        .map_err(|e| format!("read vpngate: {e}"))?;
    Ok(String::from_utf8_lossy(&buf).into_owned())
}

/// Fetch the live relay list. Direct first (short timeout: blocked networks
/// fail fast); when that fails and a local mixed-port proxy is available, the
/// longer proxy budget is used (measured 6-25 s for the 1.3 MB payload).
pub fn fetch_nodes(proxy_port: Option<u16>) -> Result<Vec<VpnGateNode>, String> {
    // The relay list must ride a front (WARP base or an active subscription
    // node), never a direct dial: vpngate.net is blocked on the target
    // networks and the product rule is "both exits and their refreshes go
    // through the underlay".
    let Some(port) = proxy_port else {
        return Err("刷新 VPN Gate 节点必须通过前置隧道（WARP / 订阅节点），已禁用直连".into());
    };
    let raw = fetch_raw(VPNGATE_PROXY_TIMEOUT, Some(port))
        .map_err(|e| format!("刷新 VPN Gate 节点失败（经前置）: {e}"))?;
    let nodes = parse_csv(&raw);
    if nodes.is_empty() {
        return Err("刷新 VPN Gate 节点失败：返回列表为空".into());
    }
    Ok(nodes)
}

// ---------------------------------------------------------------------------
// Real OpenVPN handshake latency probe (Go `RunOpenVPNProbe` batch mode)
// ---------------------------------------------------------------------------

pub const OVPN_PROBE_GROUP: &str = "OPENVPN-PROBE";
const OVPN_BATCH_MAX: usize = 90;
const OVPN_BATCH_TIMEOUT_MS: u32 = 15_000;
const OVPN_BATCH_HANDSHAKE_TO: u32 = 15;
const OVPN_BATCH_WARMUP_MS: u32 = 10_000;
/// Must stay on a non-Cloudflare origin: CF Worker subscription nodes
/// (`sublink.eooce.com`, etc.) time out on `1.1.1.1` / `cp.cloudflare.com`.
const OVPN_PROBE_URL: &str = "http://www.gstatic.com/generate_204";

#[derive(Default)]
struct OvpnProfile {
    remote: String,
    port: u16,
    proto: String,
    dev: String,
    cipher: String,
    data_ciphers: Vec<String>,
    auth: String,
    ca: String,
    cert: String,
    key: String,
    tls_auth: String,
    tls_crypt: String,
    tls_crypt_v2: String,
    key_direction: String,
    comp_lzo: String,
    mtu: i32,
    ping: i32,
    ping_restart: i32,
}

fn decode_profile_b64(b64: &str) -> Option<String> {
    use base64::Engine;
    let raw = base64::engine::general_purpose::STANDARD
        .decode(b64.trim())
        .ok()?;
    String::from_utf8(raw).ok()
}

fn parse_ovpn_profile(raw: &str) -> Result<OvpnProfile, String> {
    let mut p = OvpnProfile::default();
    let mut blocks: std::collections::HashMap<String, String> = std::collections::HashMap::new();
    let mut cur: Option<String> = None;
    let mut body = String::new();
    for line in raw.lines() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') || line.starts_with(';') {
            continue;
        }
        if line.starts_with('<') && line.ends_with('>') && !line.starts_with("</") {
            let tag = line
                .trim_matches(|c| c == '<' || c == '>')
                .to_ascii_lowercase();
            cur = Some(tag);
            body.clear();
            continue;
        }
        if line.starts_with("</") {
            if let Some(tag) = cur.take() {
                blocks.insert(tag, body.clone());
            }
            continue;
        }
        if cur.is_some() {
            body.push_str(line);
            body.push('\n');
            continue;
        }
        let fields: Vec<&str> = line.split_whitespace().collect();
        if fields.is_empty() {
            continue;
        }
        match fields[0].to_ascii_lowercase().as_str() {
            "remote" if fields.len() >= 3 && p.remote.is_empty() => {
                if let Ok(port) = fields[2].parse::<u16>() {
                    p.remote = fields[1].to_string();
                    p.port = port;
                }
            }
            "proto" if fields.len() >= 2 => {
                let v = fields[1].to_ascii_lowercase();
                p.proto = if v.starts_with("udp") { "udp".into() } else { "tcp".into() };
            }
            "dev" if fields.len() >= 2 => p.dev = fields[1].to_string(),
            "cipher" if fields.len() >= 2 => p.cipher = fields[1].to_string(),
            "data-ciphers" if fields.len() >= 2 => {
                p.data_ciphers = fields[1].split(':').map(|s| s.to_string()).collect();
            }
            "auth" if fields.len() >= 2 => p.auth = fields[1].to_string(),
            "key-direction" if fields.len() >= 2 => p.key_direction = fields[1].to_string(),
            "comp-lzo" => {
                p.comp_lzo = if fields.len() >= 2 {
                    fields[1].to_string()
                } else {
                    "yes".to_string()
                };
            }
            "mtu" if fields.len() >= 2 => p.mtu = fields[1].parse().unwrap_or(0),
            "ping" if fields.len() >= 2 => p.ping = fields[1].parse().unwrap_or(0),
            "ping-restart" if fields.len() >= 2 => {
                p.ping_restart = fields[1].parse().unwrap_or(0)
            }
            _ => {}
        }
    }
    p.ca = blocks.remove("ca").unwrap_or_default();
    p.cert = blocks.remove("cert").unwrap_or_default();
    p.key = blocks.remove("key").unwrap_or_default();
    p.tls_auth = blocks.remove("tls-auth").unwrap_or_default();
    p.tls_crypt = blocks.remove("tls-crypt").unwrap_or_default();
    p.tls_crypt_v2 = blocks.remove("tls-crypt-v2").unwrap_or_default();
    if p.dev.is_empty() {
        p.dev = "tun".into();
    }
    if p.proto.is_empty() {
        p.proto = "tcp".into();
    }
    if p.remote.is_empty() || p.port == 0 {
        return Err("profile has no remote".into());
    }
    if p.ca.is_empty() || p.cert.is_empty() || p.key.is_empty() {
        return Err("profile missing inline credentials".into());
    }
    Ok(p)
}

fn json_quote(s: &str) -> String {
    serde_json::to_string(s).unwrap_or_else(|_| "\"\"".into())
}

fn ovpn_proxy_yaml(name: &str, p: &OvpnProfile, front: &str) -> String {
    let mut b = String::new();
    b.push_str(&format!(
        "  - name: {}\n    type: openvpn\n    server: {}\n    port: {}\n    proto: {}\n    dev: {}\n",
        json_quote(name),
        json_quote(&p.remote),
        p.port,
        json_quote(&p.proto),
        json_quote(&p.dev)
    ));
    if !p.cipher.is_empty() {
        b.push_str(&format!("    cipher: {}\n", json_quote(&p.cipher)));
    }
    if !p.data_ciphers.is_empty() {
        let arr = serde_json::to_string(&p.data_ciphers).unwrap_or_else(|_| "[]".into());
        b.push_str(&format!("    data-ciphers: {arr}\n"));
    }
    if !p.auth.is_empty() {
        b.push_str(&format!("    auth: {}\n", json_quote(&p.auth)));
    }
    if !p.key_direction.is_empty() {
        b.push_str(&format!("    key-direction: {}\n", json_quote(&p.key_direction)));
    }
    if !p.comp_lzo.is_empty() {
        b.push_str(&format!("    comp-lzo: {}\n", json_quote(&p.comp_lzo)));
    }
    if !p.ca.is_empty() {
        b.push_str(&format!("    ca: {}\n", json_quote(&p.ca)));
    }
    if !p.cert.is_empty() {
        b.push_str(&format!("    cert: {}\n", json_quote(&p.cert)));
    }
    if !p.key.is_empty() {
        b.push_str(&format!("    key: {}\n", json_quote(&p.key)));
    }
    if !p.tls_auth.is_empty() {
        b.push_str(&format!("    tls-auth: {}\n", json_quote(&p.tls_auth)));
    }
    if !p.tls_crypt.is_empty() {
        b.push_str(&format!("    tls-crypt: {}\n", json_quote(&p.tls_crypt)));
    }
    if !p.tls_crypt_v2.is_empty() {
        b.push_str(&format!("    tls-crypt-v2: {}\n", json_quote(&p.tls_crypt_v2)));
    }
    b.push_str(&format!(
        "    udp: true\n    handshake-timeout: {OVPN_BATCH_HANDSHAKE_TO}\n    dialer-proxy: {}\n",
        json_quote(front)
    ));
    b
}

/// Conservative TUN MTU for a TCP OpenVPN relay nested behind the WARP /
/// subscription carrier: smaller inner TCP segments reduce TCP-over-TCP
/// retransmission coupling (single-layer Go used 1160; nested TCP caps 1100).
pub const TCP_NESTED_MTU_CAP: i32 = 1100;

/// Render one VPN Gate relay as mihomo's `openvpn` outbound chained behind
/// `dialer` (the WARP base proxy or the active subscription node). Mirrors the
/// Go client's `mihomoOpenVPNProxy`: inline PEM blocks, keepalive watchdog
/// (`ping`/`ping-restart`), capped MTU for the nested link, `udp: true` and a
/// 30 s handshake ceiling. Both TCP and UDP relays are supported: mihomo's
/// `dialer-proxy` forwards UDP through WireGuard / MASQUE (and UDP-capable
/// subscription nodes), so UDP relays avoid TCP-over-TCP entirely.
pub fn render_openvpn_exit_yaml(
    name: &str,
    profile_b64: &str,
    dialer: &str,
    cap_mtu: i32,
    handshake_timeout: u32,
) -> Result<String, String> {
    let raw = decode_profile_b64(profile_b64)
        .ok_or_else(|| "OpenVPN 节点 profile 不是有效的 base64".to_string())?;
    let mut p = parse_ovpn_profile(&raw)?;
    if p.comp_lzo == "no" {
        p.comp_lzo.clear();
    }
    if p.proto != "tcp" && p.proto != "udp" {
        return Err(format!("不支持的 OpenVPN 传输协议: {}", p.proto));
    }
    // Nested link: the inner TUN MTU must fit the outer carrier (WARP WG /
    // subscription node). TCP relays take a lower cap so each inner TCP
    // segment is smaller (less TCP-over-TCP retransmission coupling); UDP
    // relays (no TCP-over-TCP) keep the normal cap.
    let cap = if p.proto == "udp" {
        cap_mtu
    } else {
        cap_mtu.min(TCP_NESTED_MTU_CAP)
    };
    if cap > 0 && (p.mtu <= 0 || p.mtu > cap) {
        p.mtu = cap;
    }
    let ping = if p.ping > 0 { p.ping } else { 10 };
    let mut restart = if p.ping_restart > 0 { p.ping_restart } else { 60 };
    if restart <= ping {
        restart = ping * 6;
    }
    // UDP relays over the WARP netstack are much less reliable than TCP in
    // practice: cap the handshake wait at 15 s so a dead UDP relay does not
    // eat the whole per-attempt budget.
    let handshake_timeout = if p.proto == "udp" {
        handshake_timeout.min(15)
    } else {
        handshake_timeout
    };
    let mut b = String::new();
    b.push_str(&format!(
        "  - name: {}\n    type: openvpn\n    server: {}\n    port: {}\n    proto: {}\n    dev: {}\n",
        json_quote(name),
        json_quote(&p.remote),
        p.port,
        json_quote(&p.proto),
        json_quote(&p.dev)
    ));
    if !p.cipher.is_empty() {
        b.push_str(&format!("    cipher: {}\n", json_quote(&p.cipher)));
    }
    if !p.data_ciphers.is_empty() {
        let arr = serde_json::to_string(&p.data_ciphers).unwrap_or_else(|_| "[]".into());
        b.push_str(&format!("    data-ciphers: {arr}\n"));
    }
    if !p.auth.is_empty() {
        b.push_str(&format!("    auth: {}\n", json_quote(&p.auth)));
    }
    for (key, val) in [
        ("ca", &p.ca),
        ("cert", &p.cert),
        ("key", &p.key),
        ("tls-auth", &p.tls_auth),
        ("tls-crypt", &p.tls_crypt),
        ("tls-crypt-v2", &p.tls_crypt_v2),
    ] {
        if !val.is_empty() {
            b.push_str(&format!("    {key}: {}\n", json_quote(val)));
        }
    }
    if !p.key_direction.is_empty() {
        b.push_str(&format!(
            "    key-direction: {}\n",
            json_quote(&p.key_direction)
        ));
    }
    if !p.comp_lzo.is_empty() {
        b.push_str(&format!("    comp-lzo: {}\n", json_quote(&p.comp_lzo)));
    }
    if p.mtu > 0 {
        b.push_str(&format!("    mtu: {}\n", p.mtu));
    }
    b.push_str(&format!(
        "    ping: {ping}\n    ping-restart: {restart}\n    udp: true\n    handshake-timeout: {handshake_timeout}\n    dialer-proxy: {}\n",
        json_quote(dialer)
    ));
    Ok(b)
}

// ---------------------------------------------------------------------------
// vpngate-list-mirror rolling pool (GeorgeXie2333/vpngate-list-mirror)
//
// The official API lists ~100 relays / 10-12 countries. The community mirror
// keeps absent observations for up to 7 days (curated pool), ships complete
// OpenVPN configs per content hash, and records server-side real OpenVPN +
// HTTPS verification (`vpn_probe`). We ingest only verified TCP relays,
// ordered by verification latency and capped per country (30), which turns
// 4,949 raw entries into ~180 reliable relays across ~34 countries.
// ---------------------------------------------------------------------------

pub const MIRROR_CONFIG_CDN: &str = "https://cdn.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/";
pub const MIRROR_CONFIG_CDN2: &str = "https://fastly.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/";
pub const MIRROR_CONFIG_CDN3: &str = "https://gcore.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/";
pub const MIRROR_CONFIG_CDN4: &str = "https://testingcf.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/";
pub const MIRROR_CONFIG_CDN5: &str = "https://quantil.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/";
const MIRROR_POOL_URLS: &[&str] = &[
    "https://cdn.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json",
    "https://fastly.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json",
    "https://gcore.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json",
    "https://testingcf.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json",
    "https://quantil.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json",
    "https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/main/pool/servers.json",
];
/// No per-country cap: every recently verified TCP relay from the mirror pool
/// is kept (user rule: a country with 100 relays must be able to test all 100).
pub const MIRROR_PER_COUNTRY_CAP: usize = usize::MAX;
const MIRROR_VERIFIED_MAX_AGE_SECS: i64 = 7 * 24 * 3600;

fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = y - era * 400;
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146097 + doe - 719468
}

/// Parse `YYYY-MM-DDTHH:MM:SS[.fff]Z` into Unix seconds.
fn parse_iso_utc(s: &str) -> Option<i64> {
    let b = s.trim().as_bytes();
    if b.len() < 20 || b[4] != b'-' || b[7] != b'-' || b[10] != b'T' || b[13] != b':' || b[16] != b':' {
        return None;
    }
    let num = |a: usize, z: usize| -> Option<i64> {
        std::str::from_utf8(&b[a..z]).ok()?.parse::<i64>().ok()
    };
    let (y, mo, d) = (num(0, 4)?, num(5, 7)?, num(8, 10)?);
    let (h, mi, se) = (num(11, 13)?, num(14, 16)?, num(17, 19)?);
    Some(days_from_civil(y, mo, d) * 86400 + h * 3600 + mi * 60 + se)
}

/// Merge `vpn_probe` (scheduled Render check) and `local_vpn_probe` (operator
/// sweep): pick the newest decisive verdict (`verified` or `failed`; a tie
/// keeps `failed`), and return it only when it is a recent `verified` entry.
fn pick_decisive_verified_probe<'a>(
    entry: &'a serde_json::Value,
    now: i64,
) -> Option<(&'a serde_json::Value, i64, &'static str)> {
    let mut best: Option<(&'a serde_json::Value, i64, &'static str)> = None;
    for field in ["vpn_probe", "local_vpn_probe"] {
        let Some(p) = entry.get(field) else {
            continue;
        };
        let status = match p.get("status").and_then(|v| v.as_str()) {
            Some("verified") => "verified",
            Some("failed") => "failed",
            _ => continue,
        };
        let Some(checked_at) = p
            .get("checked_at")
            .and_then(|v| v.as_str())
            .and_then(parse_iso_utc)
        else {
            continue;
        };
        let replace = match best {
            None => true,
            Some((_, prev_at, prev_status)) => {
                checked_at > prev_at || (checked_at == prev_at && prev_status != "failed" && status == "failed")
            }
        };
        if replace {
            best = Some((p, checked_at, status));
        }
    }
    let (probe, checked_at, status) = best?;
    if status != "verified" || now - checked_at > MIRROR_VERIFIED_MAX_AGE_SECS {
        return None;
    }
    Some((probe, checked_at, status))
}

/// Fetch the mirror rolling pool through the front proxy, filter to relays
/// with a recent server-side verified TCP/UDP probe, sort live upstream relays
/// and newest checks first, and run a provisional ip-api classification (the
/// second API runs when the relay's profile is fetched).
pub fn fetch_mirror_pool(
    proxy_port: u16,
    log: &mut dyn FnMut(&str),
) -> Result<Vec<VpnGateNode>, String> {
    fetch_mirror_pool_for_country(proxy_port, "", log)
}

/// Same as [`fetch_mirror_pool`], optionally scoped to one ISO country code
/// (e.g. `"JP"`). Filtering happens before downloading UDP `.ovpn` profiles and
/// calling `ip-api`, so single-country refreshes finish much faster.
pub fn fetch_mirror_pool_for_country(
    proxy_port: u16,
    country: &str,
    log: &mut dyn FnMut(&str),
) -> Result<Vec<VpnGateNode>, String> {
    let want_cc = country.trim().to_ascii_uppercase();
    let mut body: Option<String> = None;
    let mut last_err = String::new();
    for url in MIRROR_POOL_URLS {
        match curl_text(proxy_port, &[url], 25) {
            Some(t) if t.len() > 100_000 => {
                log(&format!(
                    "镜像池元数据下载成功（{:.1} MB，{}）",
                    t.len() as f64 / 1048576.0,
                    url.split('/').nth(2).unwrap_or("cdn")
                ));
                body = Some(t);
                break;
            }
            Some(t) => last_err = format!("响应过小（{} 字节）", t.len()),
            None => last_err = format!("{url} 不可达"),
        }
    }
    let body = body.ok_or_else(|| format!("镜像节点池下载失败: {last_err}"))?;
    let root: serde_json::Value =
        serde_json::from_str(&body).map_err(|e| format!("镜像池 JSON 解析失败: {e}"))?;
    let servers = root
        .get("servers")
        .and_then(|v| v.as_array())
        .ok_or_else(|| "镜像池缺少 servers 数组".to_string())?;
    let raw_count = servers.len();
    let now = now_secs() as i64;
    let mut by_country: std::collections::BTreeMap<
        String,
        Vec<(bool, i64, i64, i64, i64, VpnGateNode)>,
    > = std::collections::BTreeMap::new();
    let mut verified_tcp = 0usize;
    let mut verified_udp = 0usize;
    let mut present_latest_count = 0usize;
    // Verified UDP entries publish no probe_targets: their remote port only
    // exists inside the OpenVPN profile, so their configs are fetched now and
    // parsed for the port (50ish entries, ~13 KB each).
    let mut udp_pending: Vec<UdpPending> = Vec::new();
    for entry in servers {
        let Some((probe, checked_at, _)) = pick_decisive_verified_probe(entry, now) else {
            continue;
        };
        let protocol = match probe.get("protocol").and_then(|v| v.as_str()) {
            Some("tcp") => "tcp",
            Some("udp") => "udp",
            _ => continue,
        };
        let present_latest = entry
            .get("present_in_latest_source")
            .and_then(|v| v.as_bool())
            .unwrap_or(false);
        let sha = entry
            .get("openvpn_config_sha256")
            .and_then(|v| v.as_str())
            .unwrap_or("");
        if sha.is_empty() {
            continue;
        }
        let ip = entry
            .get("ip")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_string();
        if ip.is_empty() {
            continue;
        }
        let cc = entry
            .get("country_code")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_ascii_uppercase();
        if cc.is_empty() {
            continue;
        }
        if !want_cc.is_empty() && cc != want_cc {
            continue;
        }
        let connect_ms = probe.get("connect_ms").and_then(|v| v.as_i64()).unwrap_or(99_999);
        let https_ms = probe.get("https_ms").and_then(|v| v.as_i64()).unwrap_or(99_999);
        let score = entry.get("score").and_then(|v| v.as_i64()).unwrap_or(0);
        if protocol == "udp" {
            verified_udp += 1;
            if present_latest {
                present_latest_count += 1;
            }
            udp_pending.push(UdpPending {
                host_name: entry
                    .get("hostname")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string(),
                ip,
                country_long: entry
                    .get("country_name")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string(),
                country_short: cc,
                ping_ms: entry.get("ping_ms").and_then(|v| v.as_i64()).unwrap_or(9999),
                speed: entry.get("speed_bps").and_then(|v| v.as_i64()).unwrap_or(0),
                score,
                operator: entry
                    .get("operator")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string(),
                sha: sha.to_string(),
                present_latest,
                checked_at,
                connect_ms,
                https_ms,
            });
            continue;
        }
        let port = entry
            .get("probe_targets")
            .and_then(|v| v.as_array())
            .and_then(|a| a.first())
            .and_then(|t| t.get("port"))
            .and_then(|v| v.as_u64())
            .unwrap_or(0) as u16;
        if port == 0 {
            continue;
        }
        verified_tcp += 1;
        if present_latest {
            present_latest_count += 1;
        }
        let node = VpnGateNode {
            host_name: entry
                .get("hostname")
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .to_string(),
            ip,
            port,
            proto: "tcp".into(),
            country_long: entry
                .get("country_name")
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .to_string(),
            country_short: cc.clone(),
            ping_ms: entry.get("ping_ms").and_then(|v| v.as_i64()).unwrap_or(9999),
            latency_ms: 0,
            speed: entry.get("speed_bps").and_then(|v| v.as_i64()).unwrap_or(0),
            score,
            operator: String::new(),
            profile: String::new(),
            profile_sha: sha.to_string(),
            class: classify_node(
                entry.get("hostname").and_then(|v| v.as_str()).unwrap_or(""),
                entry.get("operator").and_then(|v| v.as_str()).unwrap_or(""),
            ),
        };
        by_country
            .entry(cc)
            .or_default()
            .push((!present_latest, -checked_at, connect_ms, https_ms, -score, node));
    }
    // Fetch the UDP profiles now so their real remote port is known (the
    // mirror's UDP entries carry no probe_targets).
    if !udp_pending.is_empty() {
        let results: std::sync::Mutex<Vec<(usize, String)>> = std::sync::Mutex::new(Vec::new());
        let next = std::sync::atomic::AtomicUsize::new(0);
        let workers = 8.min(udp_pending.len());
        let pend = &udp_pending;
        std::thread::scope(|scope| {
            for _ in 0..workers {
                let results = &results;
                let next = &next;
                scope.spawn(move || loop {
                    let k = next.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                    if k >= pend.len() {
                        break;
                    }
                    if let Some(b64) = fetch_mirror_config_b64(proxy_port, &pend[k].sha)
                        && let Ok(mut g) = results.lock()
                    {
                        g.push((k, b64));
                    }
                });
            }
        });
        let got = results.into_inner().unwrap_or_default();
        for (k, b64) in got {
            let u = &udp_pending[k];
            let Some(raw) = decode_profile_b64(&b64) else {
                continue;
            };
            let Ok(prof) = parse_ovpn_profile(&raw) else {
                continue;
            };
            if prof.proto != "udp" || prof.remote != u.ip || prof.port == 0 {
                continue;
            }
            let node = VpnGateNode {
                host_name: u.host_name.clone(),
                ip: u.ip.clone(),
                port: prof.port,
                proto: "udp".into(),
                country_long: u.country_long.clone(),
                country_short: u.country_short.clone(),
                ping_ms: u.ping_ms,
                latency_ms: 0,
                speed: u.speed,
                score: u.score,
                operator: u.operator.clone(),
                profile: b64,
                profile_sha: u.sha.clone(),
                class: classify_node(&u.host_name, &u.operator),
            };
            let key = node.country_short.clone();
            by_country.entry(key).or_default().push((
                !u.present_latest,
                -u.checked_at,
                u.connect_ms,
                u.https_ms,
                -u.score,
                node,
            ));
        }
    }
    let mut out: Vec<VpnGateNode> = Vec::new();
    let countries = by_country.len();
    for (_, mut list) in by_country {
        list.sort_by_key(|(not_latest, neg_at, c, h, neg_s, _)| {
            (*not_latest, *neg_at, *c, *h, *neg_s)
        });
        let mut seen_ids: std::collections::HashSet<String> = std::collections::HashSet::new();
        for (_, _, _, _, _, n) in list {
            if seen_ids.insert(n.id()) {
                out.push(n);
            }
        }
    }
    let provisional = classify_api1_provisional(&mut out, proxy_port);
    log(&format!(
        "镜像池过滤: {} 条原始 → {} 条已验证 TCP + {} 条已验证 UDP（其中 {} 条在最新上游源内，合并 local_vpn_probe）→ {} 节点 / {} 国（ip-api 初分类更新 {}）",
        raw_count,
        verified_tcp,
        verified_udp,
        present_latest_count,
        out.len(),
        countries,
        provisional
    ));
    Ok(out)
}

/// Batch ip-api lookup through the proxy (API 1). Returns ip -> row.
fn fetch_ipapi_batch(
    ips: &[String],
    proxy_port: u16,
) -> std::collections::HashMap<String, serde_json::Value> {
    let mut map = std::collections::HashMap::new();
    for chunk in ips.chunks(100) {
        let body: Vec<serde_json::Value> = chunk
            .iter()
            .map(|ip| serde_json::json!({ "query": ip }))
            .collect();
        let body = serde_json::to_string(&body).unwrap_or_default();
        let Some(text) = curl_text(
            proxy_port,
            &[
                "-X",
                "POST",
                "http://ip-api.com/batch?fields=status,query,isp,org,as,hosting,proxy,mobile",
                "-H",
                "Content-Type: application/json",
                "-d",
                &body,
            ],
            25,
        ) else {
            continue;
        };
        if let Ok(arr) = serde_json::from_str::<Vec<serde_json::Value>>(&text) {
            for row in arr {
                if let Some(ip) = row.get("query").and_then(|x| x.as_str()) {
                    map.insert(ip.to_string(), row);
                }
            }
        }
    }
    map
}

fn classify_api1_provisional(nodes: &mut [VpnGateNode], proxy_port: u16) -> usize {
    let mut ips: Vec<String> = Vec::new();
    for n in nodes.iter() {
        if !n.ip.is_empty() && !ips.contains(&n.ip) {
            ips.push(n.ip.clone());
        }
    }
    let api1 = fetch_ipapi_batch(&ips, proxy_port);
    let mut changed = 0usize;
    for n in nodes.iter_mut() {
        let old = n.class.clone();
        let host = n.host_name.to_ascii_lowercase();
        if host.starts_with("public-vpn") {
            n.class = "datacenter".into();
        } else if let Some(v) = api1.get(&n.ip) {
            let hosting = v.get("hosting").and_then(|x| x.as_bool()).unwrap_or(false);
            let proxy = v.get("proxy").and_then(|x| x.as_bool()).unwrap_or(false);
            let blob = format!(
                "{} {} {}",
                v.get("isp").and_then(|x| x.as_str()).unwrap_or(""),
                v.get("org").and_then(|x| x.as_str()).unwrap_or(""),
                v.get("as").and_then(|x| x.as_str()).unwrap_or("")
            )
            .to_ascii_lowercase();
            let asn = v.get("as").and_then(|x| x.as_str()).and_then(parse_asn_num);
            let dc_kw = contains_any(&blob, DC_KEYWORDS)
                || asn.is_some_and(|a| HARD_DC_ASN.contains(&a));
            n.class = if (hosting && dc_kw) || (proxy && dc_kw) || (hosting && !contains_any(&blob, RESIDENTIAL_BRANDS)) {
                "datacenter".into()
            } else {
                "residential".into()
            };
        }
        if n.class != old {
            changed += 1;
        }
    }
    changed
}

/// Lazily download OpenVPN profiles (`pool/configs/<sha>.json`) for mirror
/// nodes that do not have one yet, then run the full two-API class check on
/// the subset (selected country / connect candidates). Updates `nodes` in
/// place and merges the result into the cached node list. Returns the number
/// of profiles fetched.
struct UdpPending {
    host_name: String,
    ip: String,
    country_long: String,
    country_short: String,
    ping_ms: i64,
    speed: i64,
    score: i64,
    operator: String,
    sha: String,
    present_latest: bool,
    checked_at: i64,
    connect_ms: i64,
    https_ms: i64,
}

/// Download one mirror-pool OpenVPN profile (`pool/configs/<sha>.json`) through
/// the front proxy and return its `openvpn_config_base64`.
fn fetch_mirror_config_b64(proxy_port: u16, sha: &str) -> Option<String> {
    let sha = sha.trim();
    if sha.is_empty() {
        return None;
    }
    for base in [
        MIRROR_CONFIG_CDN,
        MIRROR_CONFIG_CDN2,
        MIRROR_CONFIG_CDN3,
        MIRROR_CONFIG_CDN4,
        MIRROR_CONFIG_CDN5,
    ] {
        let url = format!("{base}pool/configs/{sha}.json");
        let Some(text) = curl_text(proxy_port, &[&url], 8) else {
            continue;
        };
        if let Some(b64) = serde_json::from_str::<serde_json::Value>(&text)
            .ok()
            .and_then(|v| {
                v.get("openvpn_config_base64")
                    .and_then(|x| x.as_str())
                    .filter(|s| !s.is_empty())
                    .map(str::to_string)
            })
        {
            return Some(b64);
        }
    }
    None
}

pub fn ensure_mirror_profiles(
    nodes: &mut [VpnGateNode],
    proxy_port: u16,
    max: usize,
    log: &mut dyn FnMut(&str),
) -> usize {
    ensure_mirror_profiles_with_progress(nodes, proxy_port, max, log, &mut |_, _| {})
}

pub fn ensure_mirror_profiles_with_progress(
    nodes: &mut [VpnGateNode],
    proxy_port: u16,
    max: usize,
    log: &mut dyn FnMut(&str),
    on_progress: &mut dyn FnMut(usize, usize),
) -> usize {
    let need: Vec<usize> = nodes
        .iter()
        .enumerate()
        .filter(|(_, n)| n.profile.trim().is_empty() && !n.profile_sha.trim().is_empty())
        .map(|(i, _)| i)
        .take(max)
        .collect();
    if need.is_empty() {
        return 0;
    }
    let total = need.len();
    on_progress(0, total);
    let next = std::sync::atomic::AtomicUsize::new(0);
    let workers = 6.min(total.max(1));
    let need_shas: Vec<String> = need
        .iter()
        .map(|&i| nodes[i].profile_sha.trim().to_string())
        .collect();
    let (res_tx, res_rx) = std::sync::mpsc::channel::<(usize, String)>();
    let mut got: Vec<(usize, String)> = Vec::with_capacity(total);
    std::thread::scope(|scope| {
        for _ in 0..workers {
            let next = &next;
            let need = &need;
            let need_shas = &need_shas;
            let tx = res_tx.clone();
            scope.spawn(move || loop {
                let k = next.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                if k >= need.len() {
                    break;
                }
                let idx = need[k];
                let sha = need_shas[k].clone();
                let b64 = fetch_mirror_config_b64(proxy_port, &sha).unwrap_or_default();
                let _ = tx.send((idx, b64));
            });
        }
        drop(res_tx);
        let mut done = 0usize;
        while let Ok((idx, b64)) = res_rx.recv() {
            done += 1;
            if !b64.is_empty() {
                got.push((idx, b64));
            }
            on_progress(done, total);
        }
    });
    for (idx, b64) in got.iter() {
        nodes[*idx].profile = b64.clone();
    }
    log(&format!(
        "已获取 {}/{} 个节点配置（镜像池懒加载）",
        got.len(),
        total
    ));
    if !got.is_empty() {
        let changed = enrich_classes_with_proxy(nodes, proxy_port, log);
        log(&format!(
            "已对 {} 个节点完成 ip-api + ipwho.is 双 API 校验（分类更新 {}）",
            nodes.len(),
            changed
        ));
        merge_cache_nodes(nodes);
    }
    got.len()
}

/// Merge updated nodes (profile/class/profile_sha) back into the full cache.
pub fn merge_cache_nodes(updated: &[VpnGateNode]) {
    let Ok(raw) = std::fs::read(cache_path()) else {
        return;
    };
    let Ok(file) = serde_json::from_slice::<CacheFile>(&raw) else {
        return;
    };
    if file.nodes.is_empty() {
        return;
    }
    let map: std::collections::HashMap<String, &VpnGateNode> =
        updated.iter().map(|n| (n.id(), n)).collect();
    let mut nodes = file.nodes;
    for n in nodes.iter_mut() {
        if let Some(u) = map.get(&n.id()) {
            if !u.profile.trim().is_empty() {
                n.profile = u.profile.clone();
            }
            if !u.class.trim().is_empty() {
                n.class = u.class.clone();
            }
            if !u.profile_sha.trim().is_empty() {
                n.profile_sha = u.profile_sha.clone();
            }
            if u.latency_ms != 0 {
                n.latency_ms = u.latency_ms;
            }
        }
    }
    let _ = save_cache(&nodes);
}

/// Replace only one country's nodes in the full cache, preserving all other
/// countries and carrying over any previously fetched profile/class/latency for
/// matching relay IDs that the fresh metadata did not re-download.
pub fn replace_country_cache(
    country: &str,
    updated: &[VpnGateNode],
) -> Result<Vec<VpnGateNode>, String> {
    let cc = country.trim().to_ascii_uppercase();
    if cc.is_empty() {
        save_cache(updated)?;
        return Ok(updated.to_vec());
    }
    let existing = load_cached();
    let mut old_by_id: std::collections::HashMap<String, VpnGateNode> =
        std::collections::HashMap::new();
    let mut merged: Vec<VpnGateNode> = Vec::with_capacity(existing.len() + updated.len());
    for n in existing {
        if n.country_short.eq_ignore_ascii_case(&cc) {
            old_by_id.insert(n.id(), n);
        } else {
            merged.push(n);
        }
    }
    for u in updated {
        if !u.country_short.eq_ignore_ascii_case(&cc) {
            continue;
        }
        let mut item = u.clone();
        if let Some(prev) = old_by_id.get(&item.id()) {
            if item.profile.trim().is_empty() && !prev.profile.trim().is_empty() {
                item.profile = prev.profile.clone();
            }
            if item.class.trim().is_empty() && !prev.class.trim().is_empty() {
                item.class = prev.class.clone();
            }
            if item.latency_ms == 0 && prev.latency_ms != 0 {
                item.latency_ms = prev.latency_ms;
            }
        }
        merged.push(item);
    }
    save_cache(&merged)?;
    Ok(merged)
}

// ---------------------------------------------------------------------------
// Relay memory: measured throughput + failure memory (Go openvpnMinBps /
// vpnGateSpeeds / markVPNGateFailed)
// ---------------------------------------------------------------------------

/// Measured throughput floor: relays below this are "slow" and only used when
/// nothing better is available (Go `openvpnMinBps`).
pub const OPENVPN_MIN_BPS: f64 = 150.0 * 1024.0;
/// Sustained-throughput floor for a relay to count as "fast & stable" (2.4
/// Mbps): between MIN and STEADY it is merely usable, below MIN slow/unstable.
pub const OPENVPN_STEADY_MIN_BPS: f64 = 300.0 * 1024.0;
/// Sustained-throughput floor while a session is live; dropping below it feeds
/// the sliding-window degradation detector.
pub const OPENVPN_SESSION_MIN_BPS: f64 = 180.0 * 1024.0;
/// Minimum stability ratio (min/max across steady-state windows) for a relay
/// to count as stable; 1.0 = even throughput, 0 = a window stalled.
pub const OPENVPN_JITTER_MIN: f64 = 0.4;
const RELAY_SPEED_TTL_SECS: u64 = 24 * 3600;
const RELAY_DEGRADED_TTL_SECS: u64 = 6 * 3600;
const RELAY_FAIL_TTL_SECS: u64 = 10 * 60;

fn now_secs() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

/// Two-stage quality measurement of one relay: short burst download plus
/// steady-state 2 s windows. `jitter` is the stability ratio (min/max) of the
/// steady windows (0 = one window stalled, 1 = perfectly even).
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct RelayQuality {
    #[serde(default)]
    pub burst_bps: f64,
    #[serde(default)]
    pub steady_bps: f64,
    #[serde(default)]
    pub jitter: f64,
    #[serde(default)]
    pub at: u64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
struct RelayMemory {
    /// Legacy burst-speed map kept so older relay-memory files still load.
    #[serde(default)]
    speeds: std::collections::HashMap<String, (f64, u64)>,
    #[serde(default)]
    quality: std::collections::HashMap<String, RelayQuality>,
    #[serde(default)]
    failed: std::collections::HashMap<String, u64>,
    /// Relays observed degraded mid-session (sliding-window health or low
    /// sustained bandwidth); deprioritized for `RELAY_DEGRADED_TTL_SECS`.
    #[serde(default)]
    degraded: std::collections::HashMap<String, u64>,
}

static RELAY_MEMORY_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn relay_memory_path() -> PathBuf {
    crate::data_dir().join("vpngate-relay-memory.json")
}

fn load_memory_locked() -> RelayMemory {
    let mut m: RelayMemory = std::fs::read(relay_memory_path())
        .ok()
        .and_then(|raw| serde_json::from_slice(&raw).ok())
        .unwrap_or_default();
    let now = now_secs();
    m.speeds
        .retain(|_, (_, at)| now.saturating_sub(*at) < RELAY_SPEED_TTL_SECS);
    m.quality
        .retain(|_, q| now.saturating_sub(q.at) < RELAY_SPEED_TTL_SECS);
    m.failed
        .retain(|_, at| now.saturating_sub(*at) < RELAY_FAIL_TTL_SECS);
    m.degraded
        .retain(|_, at| now.saturating_sub(*at) < RELAY_DEGRADED_TTL_SECS);
    m
}

fn save_memory_locked(m: &RelayMemory) {
    let path = relay_memory_path();
    if let Some(dir) = path.parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    if let Ok(raw) = serde_json::to_vec(m) {
        let tmp = path.with_extension("json.tmp");
        if std::fs::write(&tmp, raw).is_ok() {
            let _ = std::fs::rename(&tmp, &path);
        }
    }
}

/// Record a measured download speed (bytes/sec) for an OpenVPN relay (legacy
/// single-stage entry point; equivalent to a burst-only quality record).
pub fn remember_relay_speed(id: &str, bps: f64) {
    remember_relay_quality(id, bps, bps, 1.0);
}

/// Record the two-stage measurement (burst + steady-state windows + stability)
/// for an OpenVPN relay. A fresh measurement clears any prior degradation mark.
pub fn remember_relay_quality(id: &str, burst_bps: f64, steady_bps: f64, jitter: f64) {
    if id.is_empty() || burst_bps <= 0.0 || steady_bps < 0.0 {
        return;
    }
    let _g = RELAY_MEMORY_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let mut m = load_memory_locked();
    let now = now_secs();
    let jitter = jitter.clamp(0.0, 1.0);
    m.quality.insert(
        id.to_string(),
        RelayQuality {
            burst_bps,
            steady_bps,
            jitter,
            at: now,
        },
    );
    m.speeds.insert(id.to_string(), (burst_bps.max(steady_bps), now));
    m.degraded.remove(id);
    save_memory_locked(&m);
}

/// Mark a relay as degraded mid-session (flaky or collapsed throughput). Auto
/// mode deprioritizes it for 6 hours; pinned nodes are never switched.
pub fn mark_relay_degraded(id: &str) {
    if id.is_empty() {
        return;
    }
    let _g = RELAY_MEMORY_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let mut m = load_memory_locked();
    m.degraded.insert(id.to_string(), now_secs());
    save_memory_locked(&m);
}

/// Mark a relay as failed (skipped for 10 minutes unless pinned).
pub fn mark_relay_failed(id: &str) {
    if id.is_empty() {
        return;
    }
    let _g = RELAY_MEMORY_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let mut m = load_memory_locked();
    m.failed.insert(id.to_string(), now_secs());
    save_memory_locked(&m);
}

/// Quality tier used to order Auto-mode relay candidates:
/// 0 fast+stable, 1 untested, 2 usable but below the steady floor or somewhat
/// jittery, 3 slow/unstable, 4 recently observed degraded mid-session.
fn relay_quality_tier(q: Option<&RelayQuality>, legacy_bps: Option<f64>, degraded: bool) -> u8 {
    if degraded {
        return 4;
    }
    if let Some(q) = q {
        if q.steady_bps < OPENVPN_MIN_BPS || q.jitter < 0.3 {
            return 3;
        }
        if q.steady_bps < OPENVPN_STEADY_MIN_BPS || q.jitter < 0.5 {
            return 2;
        }
        return 0;
    }
    if let Some(bps) = legacy_bps {
        if bps < OPENVPN_MIN_BPS {
            return 3;
        }
        if bps < OPENVPN_STEADY_MIN_BPS {
            return 2;
        }
        return 0;
    }
    1
}

/// Resolve the ordered OpenVPN relay candidates for a connect. A pinned node
/// (`ip:port:proto`) goes first when it still exists; a node that vanished
/// after a refresh is logged and skipped (the user's pin is preserved, Go
/// behaves the same). Then all usable TCP/UDP relays of `region` (ISO code)
/// follow ordered by measured quality tier (fast+stable / untested / usable /
/// unstable / degraded), sustained throughput and the pool's latency order;
/// relays that failed recently are skipped. Capped at 10.
pub fn resolve_exit_candidates(node_id: &str, region: &str) -> Result<Vec<VpnGateNode>, String> {
    resolve_exit_candidates_pref(node_id, region, false)
}

/// Like [`resolve_exit_candidates`], but with `prefer_tcp` every TCP relay is
/// ranked ahead of every UDP relay. Subscription underlays (WS/gRPC nodes)
/// cannot carry UDP, so the subscription + OpenVPN path must pick TCP first
/// (Android lesson: UDP OpenVPN behind a WS node never links).
pub fn resolve_exit_candidates_pref(
    node_id: &str,
    region: &str,
    prefer_tcp: bool,
) -> Result<Vec<VpnGateNode>, String> {
    let nodes = load_cached();
    let usable = |n: &&VpnGateNode| {
        (n.is_tcp() || n.is_udp())
            && (!n.profile.trim().is_empty() || !n.profile_sha.trim().is_empty())
    };
    let mem = {
        let _g = RELAY_MEMORY_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        load_memory_locked()
    };
    let mut out: Vec<VpnGateNode> = Vec::new();
    let id = node_id.trim();
    if !id.is_empty() {
        // A pinned (fixed) node is used EXCLUSIVELY: no fallback to other
        // relays, no automatic switching when it stalls. If it vanished from
        // the refreshed list we fail with a clear message so the user can
        // reselect (or switch to Auto, which does rotate candidates).
        return match nodes.iter().find(|n| n.id() == id && usable(n)) {
            Some(n) => {
                log::info!("openvpn: 使用固定节点 {id}（不自动切换其他节点）");
                Ok(vec![n.clone()])
            }
            None => Err(format!(
                "固定节点 {id} 不在当前节点列表中（可能已下线）：请刷新节点后重新选择，或改用「自动选择」"
            )),
        };
    }
    let region_up = region.trim().to_ascii_uppercase();
    let mut base: Vec<VpnGateNode> = Vec::new();
    if !region_up.is_empty() {
        for n in nodes
            .iter()
            .filter(|n| usable(n) && n.country_short.eq_ignore_ascii_case(&region_up))
        {
            base.push(n.clone());
        }
        if base.is_empty() && !out.is_empty() {
            // pinned relay still valid; no extra region relay needed
        } else if base.is_empty() {
            log::warn!("openvpn: {region_up} 地区当前没有可用节点，改用自动选择");
        }
    }
    if base.is_empty() {
        for n in nodes.iter().filter(usable) {
            base.push(n.clone());
        }
    }
    let total_base = base.len();
    // Failure memory: skip relays that just failed, unless that would drop
    // everything (then try them again rather than refusing to connect).
    let mut filtered: Vec<VpnGateNode> = base
        .iter()
        .filter(|n| !mem.failed.contains_key(&n.id()))
        .cloned()
        .collect();
    if filtered.is_empty() {
        filtered = base;
    }
    let _ = total_base;
    // Quality tier first (fast+stable > untested > usable > unstable >
    // degraded), then higher sustained throughput, then pool order (latency).
    let mut keyed: Vec<(u8, f64, VpnGateNode)> = filtered
        .into_iter()
        .map(|n| {
            let id = n.id();
            let q = mem.quality.get(&id);
            let legacy = mem.speeds.get(&id).map(|(b, _)| *b);
            let tier = relay_quality_tier(q, legacy, mem.degraded.contains_key(&id));
            let steady = q.map(|q| q.steady_bps).or(legacy).unwrap_or(0.0);
            (tier, steady, n)
        })
        .collect();
    let proto_rank = |n: &VpnGateNode| if n.is_tcp() { 0u8 } else { 1u8 };
    keyed.sort_by(|a, b| {
        let quality = a
            .0
            .cmp(&b.0)
            .then_with(|| b.1.partial_cmp(&a.1).unwrap_or(std::cmp::Ordering::Equal));
        if prefer_tcp {
            proto_rank(&a.2)
                .cmp(&proto_rank(&b.2))
                .then(quality)
        } else {
            quality.then_with(|| proto_rank(&a.2).cmp(&proto_rank(&b.2)))
        }
    });
    for (_, _, n) in keyed {
        if !out.iter().any(|x| x.id() == n.id()) {
            out.push(n);
        }
    }
    if out.is_empty() {
        return Err("当前 VPN Gate 列表没有可用的 TCP 节点，请点击「刷新节点」".into());
    }
    out.truncate(10);
    Ok(out)
}

/// First candidate of [`resolve_exit_candidates`] (legacy helper).
pub fn resolve_exit_node(node_id: &str, region: &str) -> Result<VpnGateNode, String> {
    let mut list = resolve_exit_candidates(node_id, region)?;
    Ok(list.remove(0))
}

// ---------------------------------------------------------------------------
// Cross-API residential / datacenter classification (ip-api.com + ipwho.is)
// ---------------------------------------------------------------------------

const HARD_DC_ASN: &[i64] = &[
    16509, 14618, 15169, 396982, 8075, 13335, 14061, 20473, 63949, 16276, 24940, 51167, 9009,
    36352, 53667, 29802, 40676, 46844, 62240,
];

const DC_KEYWORDS: &[&str] = &[
    "hosting", "cloud", "server", "datacenter", "data center", "data-centre", "colocation",
    " vps", "vps ", "vps.", "dedicated", " idc", "amazon", "google llc", "microsoft", "oracle",
    "digitalocean", "linode", "vultr", "hetzner", "ovh", "contabo", "alibaba", "tencent",
    "cloudflare", "choopa", "leaseweb", "m247", "psychz", "quadranet", "colocrossing",
    "softether", "proton", "ovhcloud", "scaleway", "upcloud", "packethub", "tzulo", "hostwinds",
];

const RESIDENTIAL_BRANDS: &[&str] = &[
    "korea telecom", "kt corporation", "sk broadband", "skb-as-kr", "lg u+", "lgu+", "lg uplus",
    "softbank", "kddi", "comcast", "charter", "spectrum", "frontier", "fidium",
    "consolidated communications", "so-net", "sony network communications", "jcom",
    "chubu telecommunications", "commufa", "ctcx", "asahi net", "asahi-net", "ocn",
    "ntt-me", "wakwak", "xephion", "rostelecom", "er-telecom", "wave broadband",
    "cable & wireless panama", "lg powercomm", "powervis", "lg hellovision", "hellovision",
    "cjckn", "cmb kwangju", "biglobe", "plala", "nifty", "@nifty", "orange", "etisalat",
    "arteria", "hawaiian telcom", "tt dotcom", "ttnet", "ntt docomo", "docomo", "au one net",
    "china telecom", "china unicom", "china mobile", "chinanet",
];

fn contains_any(blob: &str, kws: &[&str]) -> bool {
    kws.iter().any(|k| blob.contains(k))
}

fn parse_asn_num(s: &str) -> Option<i64> {
    let s = s.trim().to_ascii_uppercase();
    let rest = s.strip_prefix("AS")?;
    let digits: String = rest.chars().take_while(|c| c.is_ascii_digit()).collect();
    digits.parse::<i64>().ok()
}

fn curl_text(proxy_port: u16, args: &[&str], timeout_secs: u32) -> Option<String> {
    let mut cmd = std::process::Command::new("curl.exe");
    cmd.args([
        "-sS",
        "-L",
        "--compressed",
        "--http1.1",
        "-m",
        &timeout_secs.to_string(),
        "-x",
        &format!("http://127.0.0.1:{proxy_port}"),
    ]);
    cmd.args(args);
    cmd.stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::null());
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        const CREATE_NO_WINDOW: u32 = 0x0800_0000;
        cmd.creation_flags(CREATE_NO_WINDOW);
    }
    let out = cmd.output().ok()?;
    if !out.status.success() || out.stdout.is_empty() {
        return None;
    }
    Some(String::from_utf8_lossy(&out.stdout).into_owned())
}

struct Api2Info {
    asn: i64,
    blob: String,
}

fn fetch_ipwho(ips: &[String], proxy_port: u16) -> std::collections::HashMap<String, Api2Info> {
    use std::sync::atomic::{AtomicUsize, Ordering};
    let results: std::sync::Mutex<std::collections::HashMap<String, Api2Info>> =
        std::sync::Mutex::new(std::collections::HashMap::new());
    let next = AtomicUsize::new(0);
    let workers = 5.min(ips.len().max(1));
    std::thread::scope(|scope| {
        for _ in 0..workers {
            let results = &results;
            let next = &next;
            scope.spawn(move || loop {
                let i = next.fetch_add(1, Ordering::Relaxed);
                if i >= ips.len() {
                    break;
                }
                let ip = &ips[i];
                let url = format!("https://ipwho.is/{ip}");
                let mut text_opt = curl_text(proxy_port, &[&url], 8);
                if text_opt.is_none() {
                    text_opt = curl_text(proxy_port, &[&url], 8);
                }
                let Some(text) = text_opt else {
                    continue;
                };
                let Ok(v) = serde_json::from_str::<serde_json::Value>(&text) else {
                    continue;
                };
                if v.get("success").and_then(|x| x.as_bool()) != Some(true) {
                    continue;
                }
                let Some(conn) = v.get("connection") else {
                    continue;
                };
                let asn = conn.get("asn").and_then(|x| x.as_i64()).unwrap_or(0);
                let blob = format!(
                    "{} {} {}",
                    conn.get("org").and_then(|x| x.as_str()).unwrap_or(""),
                    conn.get("isp").and_then(|x| x.as_str()).unwrap_or(""),
                    conn.get("domain").and_then(|x| x.as_str()).unwrap_or("")
                )
                .to_ascii_lowercase();
                if let Ok(mut g) = results.lock() {
                    g.insert(ip.clone(), Api2Info { asn, blob });
                }
            });
        }
    });
    results.into_inner().unwrap_or_default()
}

/// Fetch both APIs through the front proxy and classify every relay as
/// `residential` (家宽) or `datacenter` (机房):
/// - API 1: ip-api.com batch (`hosting` / `proxy` / `mobile` / ASN / org)
/// - API 2: ipwho.is (`connection.asn` / org / isp / domain)
///
/// Datacenter requires two independent signals (or one signal with no
/// residential evidence); consumer-ISP brands / mobile flags on either API
/// veto a single hosting guess. `public-vpn-*` hosts stay datacenter.
pub fn enrich_classes_with_proxy(
    nodes: &mut [VpnGateNode],
    proxy_port: u16,
    log: &mut dyn FnMut(&str),
) -> usize {
    let mut ips: Vec<String> = Vec::new();
    for n in nodes.iter() {
        if !n.ip.is_empty() && !ips.contains(&n.ip) {
            ips.push(n.ip.clone());
        }
    }
    if ips.is_empty() {
        return 0;
    }
    // API 1: ip-api batch (max 100 queries per call)
    let mut api1: std::collections::HashMap<String, serde_json::Value> =
        std::collections::HashMap::new();
    for chunk in ips.chunks(100) {
        let body: Vec<serde_json::Value> = chunk
            .iter()
            .map(|ip| serde_json::json!({ "query": ip }))
            .collect();
        let body = serde_json::to_string(&body).unwrap_or_default();
        let Some(text) = curl_text(
            proxy_port,
            &[
                "-X",
                "POST",
                "http://ip-api.com/batch?fields=status,query,isp,org,as,hosting,proxy,mobile",
                "-H",
                "Content-Type: application/json",
                "-d",
                &body,
            ],
            25,
        ) else {
            log("ip-api batch request failed");
            continue;
        };
        if let Ok(arr) = serde_json::from_str::<Vec<serde_json::Value>>(&text) {
            for row in arr {
                if let Some(ip) = row.get("query").and_then(|x| x.as_str()) {
                    api1.insert(ip.to_string(), row);
                }
            }
        }
    }
    // API 2: ipwho.is per IP concurrently
    let api2 = fetch_ipwho(&ips, proxy_port);
    log(&format!(
        "class cross-check: ip-api {} ips, ipwho.is {} ips",
        api1.len(),
        api2.len()
    ));
    let mut changed = 0usize;
    for n in nodes.iter_mut() {
        let old = n.class.clone();
        let new_class = classify_cross(n, api1.get(&n.ip), api2.get(&n.ip));
        if new_class != old {
            changed += 1;
        }
        n.class = new_class.to_string();
    }
    changed
}

fn classify_cross(
    n: &VpnGateNode,
    a1: Option<&serde_json::Value>,
    a2: Option<&Api2Info>,
) -> &'static str {
    let host = n.host_name.to_ascii_lowercase();
    let op = n.operator.to_ascii_lowercase();
    if host.starts_with("public-vpn") || op.contains("daiyuu nobori") || op.contains("academic use") {
        return "datacenter";
    }
    let mut dc_score = 0i32;
    let mut res_score = 0i32;
    if let Some(v) = a1 {
        let hosting = v.get("hosting").and_then(|x| x.as_bool()).unwrap_or(false);
        let proxy = v.get("proxy").and_then(|x| x.as_bool()).unwrap_or(false);
        let mobile = v.get("mobile").and_then(|x| x.as_bool()).unwrap_or(false);
        let blob = format!(
            "{} {} {}",
            v.get("isp").and_then(|x| x.as_str()).unwrap_or(""),
            v.get("org").and_then(|x| x.as_str()).unwrap_or(""),
            v.get("as").and_then(|x| x.as_str()).unwrap_or("")
        )
        .to_ascii_lowercase();
        let asn = v.get("as").and_then(|x| x.as_str()).and_then(parse_asn_num);
        if hosting || proxy {
            dc_score += 1;
        }
        if contains_any(&blob, DC_KEYWORDS) || asn.is_some_and(|a| HARD_DC_ASN.contains(&a)) {
            dc_score += 1;
        }
        if mobile || contains_any(&blob, RESIDENTIAL_BRANDS) {
            res_score += 1;
        }
    }
    if let Some(info) = a2 {
        if info.asn > 0 && HARD_DC_ASN.contains(&info.asn) {
            dc_score += 1;
        }
        if contains_any(&info.blob, DC_KEYWORDS) {
            dc_score += 1;
        }
        if contains_any(&info.blob, RESIDENTIAL_BRANDS) {
            res_score += 1;
        }
    }
    // No API data at all: fall back to the offline heuristic.
    if a1.is_none() && a2.is_none() {
        return if classify_node(&n.host_name, &n.operator) == "datacenter" {
            "datacenter"
        } else {
            "residential"
        };
    }
    if dc_score >= 2 || (dc_score >= 1 && res_score == 0) {
        "datacenter"
    } else {
        "residential"
    }
}

fn free_probe_port() -> u16 {
    std::net::TcpListener::bind("127.0.0.1:0")
        .and_then(|l| l.local_addr())
        .map(|a| a.port())
        .unwrap_or(0)
}

/// Build a batch OpenVPN probe config by injecting `wave` relays chained behind
/// `front_name` (`dialer-proxy`) into a pre-rendered front YAML (WARP or subscription).
fn build_batch_probe_yaml(
    front_yaml: &str,
    front_name: &str,
    wave: &[(String, usize, OvpnProfile)],
) -> Result<String, String> {
    let Some(idx) = front_yaml.find("proxy-groups:") else {
        return Err("front yaml has no proxy-groups".into());
    };
    let mut cfg = String::with_capacity(front_yaml.len() + 32 * 1024);
    let head = front_yaml[..idx]
        .replace("#WARP", "#FRONT")
        .replace("#SUB-EXIT", "#FRONT")
        .replacen("mixed-port: 7890\n", "mixed-port: 0\n", 1)
        .replacen(
            "external-controller: 127.0.0.1:9090\n",
            "external-controller: 127.0.0.1:0\n",
            1,
        );
    cfg.push_str(&head);
    for (pname, _, p) in wave {
        cfg.push_str(&ovpn_proxy_yaml(pname, p, front_name));
    }
    cfg.push_str("proxy-groups:\n");
    cfg.push_str(&format!(
        "  - name: FRONT\n    type: select\n    proxies:\n      - {}\n",
        json_quote(front_name)
    ));
    cfg.push_str(&format!(
        "  - name: {OVPN_PROBE_GROUP}\n    type: select\n    proxies:\n"
    ));
    for (pname, _, _) in wave {
        cfg.push_str(&format!("      - {}\n", json_quote(pname)));
    }
    cfg.push_str(&format!("rules:\n  - MATCH,{OVPN_PROBE_GROUP}\n"));
    Ok(cfg)
}

fn parse_batch_candidates(nodes: &[VpnGateNode]) -> Vec<(String, usize, OvpnProfile)> {
    let mut parsed: Vec<(String, usize, OvpnProfile)> = Vec::new();
    for (i, n) in nodes.iter().enumerate() {
        if !(n.is_tcp() || n.is_udp()) || n.profile.trim().is_empty() {
            continue;
        }
        let Some(raw) = decode_profile_b64(&n.profile) else {
            continue;
        };
        let Ok(p) = parse_ovpn_profile(&raw) else {
            continue;
        };
        if p.proto != "tcp" && p.proto != "udp" {
            continue;
        }
        let pname = format!("OVPN-P-{i:03}-{}", n.country_short.to_ascii_uppercase());
        parsed.push((pname, i, p));
    }
    parsed
}

pub struct ProbeWaveReport {
    pub wave_idx: usize,
    pub wave_total: usize,
    pub done: usize,
    pub total: usize,
    pub ok_total: usize,
    pub fail_total: usize,
    pub best_ms: i64,
    pub updates: Vec<(String, i64)>,
}

fn warmup_front_with_retry(api: u16, front: &str) -> Result<u64, String> {
    match crate::delay::measure_delay(api, front, OVPN_PROBE_URL, OVPN_BATCH_WARMUP_MS) {
        Ok(ms) => Ok(ms),
        Err(first_err) => {
            std::thread::sleep(Duration::from_millis(1500));
            crate::delay::measure_delay(api, front, OVPN_PROBE_URL, OVPN_BATCH_WARMUP_MS)
                .map_err(|e| format!("{first_err}; retry: {e}"))
        }
    }
}

fn mark_remaining_waves_failed(
    nodes: &mut [VpnGateNode],
    chunks: &[&[(String, usize, OvpnProfile)]],
    start_wave_idx: usize,
    wave_total: usize,
    total: usize,
    done: &mut usize,
    ok_total: usize,
    fail_total: &mut usize,
    best_ms: i64,
    on_wave: &mut dyn FnMut(&ProbeWaveReport),
) {
    for (offset, rem_wave) in chunks[start_wave_idx..].iter().enumerate() {
        let mut updates = Vec::with_capacity(rem_wave.len());
        for (_, node_idx, _) in *rem_wave {
            nodes[*node_idx].latency_ms = -1;
            *fail_total += 1;
            updates.push((nodes[*node_idx].id(), -1));
        }
        *done += rem_wave.len();
        on_wave(&ProbeWaveReport {
            wave_idx: start_wave_idx + offset,
            wave_total,
            done: *done,
            total,
            ok_total,
            fail_total: *fail_total,
            best_ms,
            updates,
        });
    }
}

fn run_batch_probe_waves(
    nodes: &mut [VpnGateNode],
    parsed: &[(String, usize, OvpnProfile)],
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
    on_wave: &mut dyn FnMut(&ProbeWaveReport),
    mut render_front: impl FnMut(u16, u16) -> Result<(String, String), String>,
) -> Result<(usize, usize), String> {
    use crate::sidecar::{ReadyProbe, Sidecar, SidecarSpec};
    let force_mihomo = std::env::var("XEHN_CORE")
        .is_ok_and(|v| v.eq_ignore_ascii_case("mihomo"));
    let mut ok_total = 0usize;
    let mut fail_total = 0usize;
    let mut best_ms = 0i64;
    let total = parsed.len();
    let chunks: Vec<&[(String, usize, OvpnProfile)]> = parsed.chunks(OVPN_BATCH_MAX).collect();
    let wave_total = chunks.len();
    let mut done = 0usize;
    for (wave_idx, &wave) in chunks.iter().enumerate() {
        let wave_has_crypt_v2 = wave.iter().any(|(_, _, p)| !p.tls_crypt_v2.trim().is_empty());
        let use_xcore = !force_mihomo && !wave_has_crypt_v2;
        let res = if use_xcore {
            let (front_yaml, front) = render_front(0, 0)?;
            let cfg = build_batch_probe_yaml(&front_yaml, &front, wave)?;
            let mut svc = xcore::xcore::service::XcoreService::start_isolated(&cfg, 0)
                .map_err(|e| format!("xcore probe start failed: {e}"))?;
            let api = svc.api_addr.map(|a| a.port()).unwrap_or(0);
            if api == 0 {
                svc.stop();
                return Err("xcore probe api not bound".into());
            }
            match warmup_front_with_retry(api, &front) {
                Ok(ms) => log(&format!(
                    "前置节点 {front} 已就绪（X-Core，{ms} ms），第 {}/{} 批并发测试 {} 个 OpenVPN 节点…",
                    wave_idx + 1,
                    wave_total,
                    wave.len()
                )),
                Err(e) => {
                    svc.stop();
                    if wave_idx == 0 {
                        return Err(format!("front warmup failed: {e}"));
                    }
                    log(&format!(
                        "第 {}/{} 批前置预热失败（{e}），保留前 {} 批已测结果（{ok_total} 可用）",
                        wave_idx + 1,
                        wave_total,
                        wave_idx
                    ));
                    mark_remaining_waves_failed(
                        nodes,
                        &chunks,
                        wave_idx,
                        wave_total,
                        total,
                        &mut done,
                        ok_total,
                        &mut fail_total,
                        best_ms,
                        on_wave,
                    );
                    return Ok((ok_total, fail_total));
                }
            }
            let out = crate::delay::group_delay(
                api,
                OVPN_PROBE_GROUP,
                OVPN_PROBE_URL,
                OVPN_BATCH_TIMEOUT_MS,
            );
            svc.stop();
            out
        } else {
            let dir = work_dir.join("vpngate-probe");
            std::fs::create_dir_all(&dir).map_err(|e| format!("mkdir probe dir: {e}"))?;
            let mixed = free_probe_port();
            let api = free_probe_port();
            if mixed == 0 || api == 0 || mixed == api {
                return Err("no free probe port".into());
            }
            let (front_yaml, front) = render_front(mixed, api)?;
            let cfg = build_batch_probe_yaml(&front_yaml, &front, wave)?;
            crate::mihomo::write_config_atomic(&dir, &cfg)?;

            let mut spec = SidecarSpec::new("mihomo-ovpn-probe", mihomo_bin.to_path_buf());
            spec.args = vec!["-d".into(), dir.to_string_lossy().into_owned()];
            spec.cwd = Some(dir.clone());
            spec.log_path = Some(dir.join("mihomo.log"));
            spec.ready = ReadyProbe::Http {
                url: format!("http://127.0.0.1:{api}/version"),
            };
            spec.start_timeout = Duration::from_secs(8);
            spec.stop_timeout = Duration::from_secs(4);
            spec.ports = vec![mixed, api];
            spec.env = vec![("SKIP_SYSTEM_IPV6_CHECK".into(), "1".into())];
            let mut sidecar = Sidecar::new(spec);
            sidecar
                .start(&mut |_| {})
                .map_err(|e| format!("probe core start failed: {e}"))?;
            match warmup_front_with_retry(api, &front) {
                Ok(ms) => log(&format!(
                    "前置节点 {front} 已就绪（{ms} ms），第 {}/{} 批并发测试 {} 个 OpenVPN 节点…",
                    wave_idx + 1,
                    wave_total,
                    wave.len()
                )),
                Err(e) => {
                    sidecar.stop(&mut |_| {});
                    if wave_idx == 0 {
                        return Err(format!("front warmup failed: {e}"));
                    }
                    log(&format!(
                        "第 {}/{} 批前置预热失败（{e}），保留前 {} 批已测结果（{ok_total} 可用）",
                        wave_idx + 1,
                        wave_total,
                        wave_idx
                    ));
                    mark_remaining_waves_failed(
                        nodes,
                        &chunks,
                        wave_idx,
                        wave_total,
                        total,
                        &mut done,
                        ok_total,
                        &mut fail_total,
                        best_ms,
                        on_wave,
                    );
                    return Ok((ok_total, fail_total));
                }
            }
            let out = crate::delay::group_delay(
                api,
                OVPN_PROBE_GROUP,
                OVPN_PROBE_URL,
                OVPN_BATCH_TIMEOUT_MS,
            );
            sidecar.stop(&mut |_| {});
            out
        };
        let mut updates = Vec::with_capacity(wave.len());
        match res {
            Ok(map) => {
                for (pname, node_idx, _) in wave {
                    match map.get(pname) {
                        Some(ms) if *ms > 0 => {
                            nodes[*node_idx].latency_ms = *ms;
                            ok_total += 1;
                            if best_ms == 0 || *ms < best_ms {
                                best_ms = *ms;
                            }
                            updates.push((nodes[*node_idx].id(), *ms));
                        }
                        _ => {
                            nodes[*node_idx].latency_ms = -1;
                            fail_total += 1;
                            updates.push((nodes[*node_idx].id(), -1));
                        }
                    }
                }
            }
            Err(e) => {
                log(&format!("批量 OpenVPN 握手测试失败: {e}"));
                for (_, node_idx, _) in wave {
                    nodes[*node_idx].latency_ms = -1;
                    fail_total += 1;
                    updates.push((nodes[*node_idx].id(), -1));
                }
            }
        }
        done += wave.len();
        on_wave(&ProbeWaveReport {
            wave_idx,
            wave_total,
            done,
            total,
            ok_total,
            fail_total,
            best_ms,
            updates,
        });
    }
    Ok((ok_total, fail_total))
}

/// Real OpenVPN handshake latency through a WARP front proxy (`dialer-proxy` chained).
#[allow(clippy::too_many_arguments)]
pub fn probe_openvpn_batch(
    nodes: &mut [VpnGateNode],
    acct: &crate::warpconf::WarpAccount,
    proto: crate::warpconf::WarpProto,
    endpoint: &str,
    family: &str,
    mtu: i32,
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
) -> Result<(usize, usize), String> {
    probe_openvpn_batch_with_progress(
        nodes,
        acct,
        proto,
        endpoint,
        family,
        mtu,
        mihomo_bin,
        work_dir,
        log,
        &mut |_| {},
    )
}

#[allow(clippy::too_many_arguments)]
pub fn probe_openvpn_batch_with_progress(
    nodes: &mut [VpnGateNode],
    acct: &crate::warpconf::WarpAccount,
    proto: crate::warpconf::WarpProto,
    endpoint: &str,
    family: &str,
    mtu: i32,
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
    on_wave: &mut dyn FnMut(&ProbeWaveReport),
) -> Result<(usize, usize), String> {
    for n in nodes.iter_mut() {
        n.latency_ms = 0;
    }
    let parsed = parse_batch_candidates(nodes);
    if parsed.is_empty() {
        return Err("所选节点无可用 OpenVPN 配置（禁止直连测速）".into());
    }
    let front_name = proto.name().to_string();
    run_batch_probe_waves(
        nodes,
        &parsed,
        mihomo_bin,
        work_dir,
        log,
        on_wave,
        |mixed, api| {
            let yaml = crate::warpconf::render_warp_config(
                acct, proto, endpoint, family, mtu, mixed, api,
            )?;
            Ok((yaml, front_name.clone()))
        },
    )
}

/// Real OpenVPN handshake latency through the active subscription front proxy
/// (`dialer-proxy` chained). Never touches WARP accounts or direct network.
pub fn probe_openvpn_batch_with_subscription(
    nodes: &mut [VpnGateNode],
    settings: &crate::settings::Settings,
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
) -> Result<(usize, usize), String> {
    probe_openvpn_batch_with_subscription_progress(
        nodes,
        settings,
        mihomo_bin,
        work_dir,
        log,
        &mut |_| {},
    )
}

pub fn probe_openvpn_batch_with_subscription_progress(
    nodes: &mut [VpnGateNode],
    settings: &crate::settings::Settings,
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
    on_wave: &mut dyn FnMut(&ProbeWaveReport),
) -> Result<(usize, usize), String> {
    for n in nodes.iter_mut() {
        n.latency_ms = 0;
    }
    let parsed = parse_batch_candidates(nodes);
    if parsed.is_empty() {
        return Err("所选节点无可用 OpenVPN 配置（禁止直连测速）".into());
    }
    run_batch_probe_waves(
        nodes,
        &parsed,
        mihomo_bin,
        work_dir,
        log,
        on_wave,
        |mixed, api| {
            let (yaml, active, _source) =
                crate::engine::render_subscription_underlay_yaml(settings, mixed, api)?;
            Ok((yaml, active))
        },
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn probe_url_avoids_cloudflare_worker_blocked_hosts() {
        assert_eq!(OVPN_PROBE_URL, "http://www.gstatic.com/generate_204");
        assert!(!OVPN_PROBE_URL.contains("1.1.1.1"));
        assert!(!OVPN_PROBE_URL.contains("cloudflare.com"));
    }

    #[test]
    fn batch_probe_yaml_chains_relays_behind_subscription_front() {
        let front_yaml = "mixed-port: 17890\nproxies:\n  - name: \"Sub-JP\"\n    type: vless\n    server: 1.2.3.4\n    port: 443\nproxy-groups:\n  - name: PROXY\n    type: select\n    proxies: [Sub-JP]\nrules:\n  - MATCH,PROXY\n";
        let prof = OvpnProfile {
            remote: "9.9.9.9".into(),
            port: 1194,
            proto: "tcp".into(),
            dev: "tun".into(),
            ca: "CA-PEM".into(),
            ..Default::default()
        };
        let wave = vec![("OVPN-P-000-JP".to_string(), 0usize, prof)];
        let rendered = build_batch_probe_yaml(front_yaml, "Sub-JP", &wave).unwrap();
        assert!(rendered.contains("dialer-proxy: \"Sub-JP\""), "{rendered}");
        assert!(rendered.contains("name: OPENVPN-PROBE"), "{rendered}");
        assert!(rendered.contains("- \"OVPN-P-000-JP\""), "{rendered}");
        assert!(rendered.contains("MATCH,OPENVPN-PROBE"), "{rendered}");
        assert!(!rendered.contains("MATCH,DIRECT"), "{rendered}");
    }

    #[test]
    fn build_batch_probe_rewrites_default_ports_to_ephemeral() {
        let front_yaml = "mixed-port: 7890\nexternal-controller: 127.0.0.1:9090\nproxies:\n  - name: \"Sub-HK\"\n    type: vless\nproxy-groups:\n  - name: PROXY\n    type: select\n    proxies: [Sub-HK]\nrules:\n  - MATCH,PROXY\n";
        let prof = OvpnProfile {
            remote: "9.9.9.9".into(),
            port: 443,
            proto: "tcp".into(),
            dev: "tun".into(),
            ca: "CA-PEM".into(),
            ..Default::default()
        };
        let wave = vec![("OVPN-P-000-HK".to_string(), 0usize, prof)];
        let rendered = build_batch_probe_yaml(front_yaml, "Sub-HK", &wave).unwrap();
        assert!(rendered.contains("mixed-port: 0\n"), "{rendered}");
        assert!(
            rendered.contains("external-controller: 127.0.0.1:0\n"),
            "{rendered}"
        );
        assert!(!rendered.contains(":9090"), "{rendered}");
    }

    #[test]
    fn decisive_probe_prefers_newer_local_result() {
        let now = parse_iso_utc("2026-12-30T18:00:00Z").unwrap();
        // Newer local_vpn_probe verified overrides older vpn_probe failed.
        let entry_local_win = serde_json::json!({
            "vpn_probe": { "status": "failed", "protocol": "tcp", "checked_at": "2026-12-28T00:00:00Z" },
            "local_vpn_probe": { "status": "verified", "protocol": "tcp", "checked_at": "2026-12-29T12:00:00Z" }
        });
        let got = pick_decisive_verified_probe(&entry_local_win, now);
        assert!(got.is_some());
        assert_eq!(got.unwrap().1, parse_iso_utc("2026-12-29T12:00:00Z").unwrap());

        // Newer vpn_probe failed overrides older local_vpn_probe verified.
        let entry_fail_win = serde_json::json!({
            "vpn_probe": { "status": "failed", "protocol": "tcp", "checked_at": "2026-12-30T01:00:00Z" },
            "local_vpn_probe": { "status": "verified", "protocol": "tcp", "checked_at": "2026-12-29T12:00:00Z" }
        });
        assert!(pick_decisive_verified_probe(&entry_fail_win, now).is_none());

        // Exact timestamp tie keeps failed.
        let entry_tie = serde_json::json!({
            "vpn_probe": { "status": "verified", "protocol": "tcp", "checked_at": "2026-12-29T12:00:00Z" },
            "local_vpn_probe": { "status": "failed", "protocol": "tcp", "checked_at": "2026-12-29T12:00:00Z" }
        });
        assert!(pick_decisive_verified_probe(&entry_tie, now).is_none());

        // Stale verified (>7 days) is rejected.
        let entry_stale = serde_json::json!({
            "local_vpn_probe": { "status": "verified", "protocol": "tcp", "checked_at": "2026-12-07T15:38:30Z" }
        });
        assert!(pick_decisive_verified_probe(&entry_stale, now).is_none());

        // Unknown does not override an older verified.
        let entry_unknown = serde_json::json!({
            "vpn_probe": { "status": "unknown", "protocol": "tcp", "checked_at": "2026-12-30T01:00:00Z" },
            "local_vpn_probe": { "status": "verified", "protocol": "tcp", "checked_at": "2026-12-29T12:00:00Z" }
        });
        assert!(pick_decisive_verified_probe(&entry_unknown, now).is_some());
    }

    #[test]
    fn quality_tiers_prefer_stable_relays() {
        let stable = RelayQuality { burst_bps: 6e6, steady_bps: 50960.0 * 8.0, jitter: 0.9, at: 0 };
        let jittery = RelayQuality { burst_bps: 6e6, steady_bps: 5e6, jitter: 0.2, at: 0 };
        let stalled = RelayQuality { burst_bps: 6e6, steady_bps: 0.0, jitter: 0.0, at: 0 };
        let slow = RelayQuality { burst_bps: 1e5, steady_bps: 1e5, jitter: 0.9, at: 0 };
        assert_eq!(relay_quality_tier(Some(&stable), None, false), 0);
        assert_eq!(relay_quality_tier(None, None, false), 1);
        assert_eq!(relay_quality_tier(Some(&slow), None, false), 3);
        assert_eq!(relay_quality_tier(Some(&jittery), None, false), 3);
        assert_eq!(relay_quality_tier(Some(&stable), None, true), 4);
        assert_eq!(relay_quality_tier(Some(&stalled), None, false), 3);
        assert_eq!(relay_quality_tier(None, Some(5e5), false), 0); // legacy fast burst
    }

    #[test]
    fn openvpn_render_accepts_udp_and_caps_tcp_mtu() {
        use base64::Engine;
        let tcp = "client\nproto tcp\nremote 1.2.3.4 443\ndev tun\ncipher AES-128-CBC\nauth SHA1\n<ca>\nCA\n</ca>\n<cert>\nC\n</cert>\n<key>\nK\n</key>\n";
        let udp = "client\nproto udp\nremote 5.6.7.8 1195\ndev tun\ncipher AES-128-CBC\nauth SHA1\n<ca>\nCA\n</ca>\n<cert>\nC\n</cert>\n<key>\nK\n</key>\n";
        let b64 = |s: &str| base64::engine::general_purpose::STANDARD.encode(s);
        let y_tcp = render_openvpn_exit_yaml("X", &b64(tcp), "WG WARP", 1160, 30).unwrap();
        assert!(y_tcp.contains("proto: \"tcp\""), "{y_tcp}");
        assert!(y_tcp.contains("mtu: 1100"), "{y_tcp}");
        let y_udp = render_openvpn_exit_yaml("X", &b64(udp), "WG WARP", 1160, 30).unwrap();
        assert!(y_udp.contains("proto: \"udp\""), "{y_udp}");
        assert!(y_udp.contains("mtu: 1160"), "{y_udp}");
        assert!(y_udp.contains("dialer-proxy: \"WG WARP\""), "{y_udp}");
    }

    #[test]
    fn embedded_list_is_populated() {
        let nodes = load_cached();
        assert!(nodes.len() >= 50, "embedded snapshot nodes={}", nodes.len());
        assert!(nodes.iter().any(|n| n.country_short == "JP"));
        assert!(nodes.iter().all(|n| n.port > 0 && !n.ip.is_empty()));
    }

    #[test]
    #[ignore]
    fn fetch_live_via_local_proxy() {
        let port: u16 = std::env::var("XEHN_TEST_PROXY_PORT")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(17995);
        let nodes = fetch_nodes(Some(port)).expect("fetch VPN Gate via proxy");
        assert!(nodes.len() > 20, "nodes={}", nodes.len());
        eprintln!("fetched {} nodes", nodes.len());
    }

    #[test]
    fn parses_csv_rows_and_profile_port() {
        use base64::Engine;
        let profile = base64::engine::general_purpose::STANDARD
            .encode("client\nproto udp\nremote 1.2.3.4 1194\n");
        let line = format!(
            "host,1.2.3.4,100,42,5000000,Japan,JP,10,20,30,40,tcp,op,msg,{profile}"
        );
        let raw = format!("*vpn_servers\n#header\n{line}\n*\n");
        let nodes = parse_csv(&raw);
        assert_eq!(nodes.len(), 1);
        assert_eq!(nodes[0].port, 1194);
        assert_eq!(nodes[0].proto, "udp");
        assert_eq!(nodes[0].ping_ms, 42);
    }

    #[test]
    #[ignore]
    fn live_vpngate_batch_probe_and_connect_via_xcore_warp() {
        let missing = std::path::Path::new(r"D:\work\xhwarp\__no_mihomo__\mihomo.exe");
        let work = std::env::temp_dir().join(format!("xehn-m3-vg-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&work);
        let (_p, acct) = crate::warpreg::ensure_account(&mut |m| eprintln!("acct: {m}")).expect("acct");
        let ep = crate::warpreg::ranked_candidates(crate::warpconf::WarpProto::Wg, "v4", "")[0].clone();
        eprintln!("M3 live: fetching VPN Gate list through X-Core WARP {ep} (no mihomo.exe)...");
        let mut nodes = crate::warpreg::with_temp_warp(
            crate::warpconf::WarpProto::Wg,
            "v4",
            missing,
            &work,
            &mut |m| eprintln!("underlay: {m}"),
            |port| fetch_nodes(Some(port)),
        )
        .expect("fetch VPN Gate list via X-Core WARP");
        eprintln!("M3 live: fetched {} VPN Gate nodes", nodes.len());
        let mut sample: Vec<VpnGateNode> = nodes
            .drain(..)
            .filter(|n| (n.is_tcp() || n.is_udp()) && !n.profile.trim().is_empty())
            .take(15)
            .collect();
        assert!(!sample.is_empty(), "no openvpn nodes with inline profiles");
        let (ok, fail) = probe_openvpn_batch(
            &mut sample,
            &acct,
            crate::warpconf::WarpProto::Wg,
            &ep,
            "v4",
            1280,
            missing,
            &work,
            &mut |m| eprintln!("probe: {m}"),
        )
        .expect("probe_openvpn_batch via X-Core");
        eprintln!("M3 live: batch probe done ok={ok} fail={fail}");
        if ok == 0 {
            let one = &sample[0..1];
            let parsed = parse_batch_candidates(one);
            let (fy, fn_) = crate::warpconf::render_warp_config(
                &acct, crate::warpconf::WarpProto::Wg, &ep, "v4", 1280, 0, 0,
            ).map(|y| (y, "WG WARP".to_string())).unwrap();
            let cfg = build_batch_probe_yaml(&fy, &fn_, &parsed).unwrap();
            let mut svc = xcore::xcore::service::XcoreService::start_isolated(&cfg, 0).unwrap();
            let api = svc.api_addr.map(|a| a.port()).unwrap();
            let w = crate::delay::measure_delay(api, &fn_, OVPN_PROBE_URL, 10_000);
            let d = crate::delay::measure_delay(api, &parsed[0].0, OVPN_PROBE_URL, 15_000);
            svc.stop();
            eprintln!("M3 diag single ({}): warm={w:?} relay={d:?}", parsed[0].0);
        }
        let mut good: Vec<&VpnGateNode> = sample.iter().filter(|n| n.latency_ms > 0).collect();
        good.sort_by_key(|n| n.latency_ms);
        for g in good.iter().take(5) {
            eprintln!("  relay {} {} ({}) proto={} latency={}ms", g.id(), g.country_short, g.ip, g.proto, g.latency_ms);
        }
        assert!(ok > 0, "expected at least 1 live VPN Gate relay through X-Core WARP");

        // End-to-end WARP -> OpenVPN exit trace check (try up to 3 relays in case
        // a freshly probed SoftEther relay briefly throttles/rejects reconnect).
        let mut trace = String::new();
        for best in good.iter().take(3) {
            let yaml = crate::warpconf::render_openvpn_config(
                &acct,
                crate::warpconf::WarpProto::Wg,
                &ep,
                "v4",
                1280,
                0,
                0,
                &best.profile,
            )
            .expect("render_openvpn_config");
            let mut svc = xcore::xcore::service::XcoreService::start_isolated(&yaml, 0).expect("svc");
            let mixed = svc.socks_addr.port();
            let api = svc.api_addr.map(|a| a.port()).unwrap_or(0);
            let warm = crate::delay::measure_delay(api, "OPENVPN", "http://www.gstatic.com/generate_204", 25_000);
            let out = if warm.is_ok() {
                std::process::Command::new("curl.exe")
                    .args([
                        "-sS", "-m", "15",
                        "-x", &format!("http://127.0.0.1:{mixed}"),
                        "https://www.cloudflare.com/cdn-cgi/trace",
                    ])
                    .output()
                    .ok()
            } else {
                None
            };
            let t = out
                .as_ref()
                .map(|o| String::from_utf8_lossy(&o.stdout).replace('\n', " "))
                .unwrap_or_default();
            svc.stop();
            eprintln!("M3 live: E2E WARP->OpenVPN ({}) delay={warm:?} trace=[{t}]", best.id());
            if t.contains("ip=") {
                trace = t;
                break;
            }
        }
        assert!(trace.contains("ip="), "expected cloudflare trace through OpenVPN relay");
        let _ = std::fs::remove_dir_all(&work);
    }
}

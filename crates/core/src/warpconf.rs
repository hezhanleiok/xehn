//! WARP-mode mihomo config generation (Phase 7): renders the WireGuard /
//! AmneziaWG / MASQUE WARP outbound into a complete mihomo config from a
//! `warpscout-account.json` account file. The PoC crate (`warp-poc`) validated
//! the protocols themselves (gotatun / AmneziaWG / quinn+h3); the product path
//! runs the same transports through mihomo's native outbounds, mirroring the
//! Go client's `mihomoProxy` shape.

use std::path::{Path, PathBuf};

use serde::Deserialize;

use crate::config::go_quote;

/// Cloudflare WARP WireGuard public key (same constant as the Go client).
pub const WARP_PUBLIC_KEY: &str = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=";
/// Default MASQUE SNI (Go `masqueDefaultSNI`).
pub const MASQUE_SNI: &str = "consumer-masque.cloudflareclient.com";

fn default_warp_pub() -> String {
    WARP_PUBLIC_KEY.to_string()
}

#[derive(Clone, Debug, Deserialize, serde::Serialize)]
pub struct MasqueAccount {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub token: String,
    pub private_key: String,
    pub peer_public_key: String,
    pub ipv4: String,
    #[serde(default)]
    pub ipv6: String,
}

#[derive(Clone, Debug, Deserialize, serde::Serialize)]
pub struct WarpAccount {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub token: String,
    pub private_key: String,
    #[serde(default = "default_warp_pub")]
    pub peer_public_key: String,
    pub ipv4: String,
    #[serde(default)]
    pub ipv6: String,
    #[serde(default)]
    pub masque: Option<MasqueAccount>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WarpProto {
    Wg,
    Awg,
    /// GOOL / WARP-in-WARP: two WG tunnels chained via mihomo dialer-proxy
    /// (outer WG carries the inner WG); Go `protoWWarp`.
    Gool,
    /// MASQUE over HTTP/3 (QUIC), mihomo default.
    Masque,
    /// MASQUE over HTTP/2 (TCP): same outbound with `network: h2`.
    MasqueH2,
    /// MASQUE in MASQUE: inner CONNECT-IP tunnel dialled through the outer.
    MasqueMm,
}

impl WarpProto {
    pub fn parse(s: &str) -> WarpProto {
        match s.trim().to_lowercase().replace(' ', "-").as_str() {
            "wg" | "wireguard" => WarpProto::Wg,
            "awg" | "amneziawg" => WarpProto::Awg,
            "gool" | "wwarp" | "warp-in-warp" => WarpProto::Gool,
            "masque" | "masque-h3" | "masque_h3" | "h3" => WarpProto::Masque,
            "masque-h2" | "masque_h2" | "h2" => WarpProto::MasqueH2,
            "masque-mm" | "masque_mm" | "masque-in-masque" | "mim" => WarpProto::MasqueMm,
            _ => WarpProto::Wg,
        }
    }
    pub fn name(self) -> &'static str {
        match self {
            WarpProto::Wg => "WG WARP",
            WarpProto::Awg => "AWG WARP",
            WarpProto::Gool => "WG WARP-in-WARP",
            WarpProto::Masque => "MASQUE WARP",
            WarpProto::MasqueH2 => "MASQUE H2 WARP",
            WarpProto::MasqueMm => "MASQUE H3 WARP-in-MASQUE",
        }
    }
    /// Stable lowercase key used in settings and the endpoint cache.
    pub fn key(self) -> &'static str {
        match self {
            WarpProto::Wg => "wg",
            WarpProto::Awg => "awg",
            WarpProto::Gool => "gool",
            WarpProto::Masque => "masque",
            WarpProto::MasqueH2 => "masque_h2",
            WarpProto::MasqueMm => "masque_mm",
        }
    }
    pub fn is_masque(self) -> bool {
        matches!(
            self,
            WarpProto::Masque | WarpProto::MasqueH2 | WarpProto::MasqueMm
        )
    }
    pub fn is_chained(self) -> bool {
        matches!(self, WarpProto::Gool | WarpProto::MasqueMm)
    }
    /// Home-pill / settings label (Go `protoLabel`).
    pub fn label(self) -> &'static str {
        match self {
            WarpProto::Wg => "WireGuard",
            WarpProto::Awg => "AWG",
            WarpProto::Gool => "GOOL",
            WarpProto::Masque => "MASQUE H3",
            WarpProto::MasqueH2 => "MASQUE H2",
            WarpProto::MasqueMm => "MASQUE in MASQUE",
        }
    }
    pub fn default_endpoint(self) -> (&'static str, u16) {
        match self {
            WarpProto::Masque | WarpProto::MasqueH2 | WarpProto::MasqueMm => {
                ("162.159.199.2", 443)
            }
            _ => ("188.114.96.1", 2408),
        }
    }
    /// IPv6 WARP endpoint defaults used when the tunnel is IPv6-only.
    pub fn default_endpoint_v6(self) -> (&'static str, u16) {
        match self {
            WarpProto::Masque | WarpProto::MasqueH2 | WarpProto::MasqueMm => {
                ("2606:4700:102::2", 443)
            }
            _ => ("2606:4700:d0::a29f:c001", 2408),
        }
    }
}

/// Cloudflare WARP IPv4 /24 pools the Go client scans (`poolsV4` in
/// warp-client/pools.go). Every address in a /24 anycasts to the same edge;
/// the 8.x subnets are the ones that land on the Singapore colo from mainland
/// networks (Go's own scan cache: 8.39.125.x / 8.35.211.x -> SIN at ~80 ms,
/// while 162.159.x / 188.114.x land on LAX/AMS at 160-240 ms and are much
/// slower for downloads).
pub const POOLS_V4: &[&str] = &[
    "8.6.112",
    "8.34.70",
    "8.34.146",
    "8.35.211",
    "8.39.125",
    "8.39.204",
    "8.39.214",
    "8.47.69",
    "162.159.192",
    "162.159.195",
    "188.114.96",
    "188.114.97",
    "188.114.98",
    "188.114.99",
];

/// Known-good WireGuard/AWG endpoints (Go scan cache hits on the SIN colo).
/// They lead the candidate list so even before the first scan finishes a
/// connect dials a fast edge instead of the old fixed 188.114.96.1.
pub const WG_SEED_ENDPOINTS: &[&str] = &[
    "8.39.125.251:2408",
    "8.35.211.80:2408",
    "8.39.125.110:2408",
    "8.39.125.83:2408",
    "8.35.211.129:2408",
    "8.35.211.150:2408",
];

/// Cloudflare WARP IPv6 /48 pools (matches the IP optimizer tool's `ips-v6.txt`).
pub const POOLS_V6: &[&str] = &["2606:4700:d0", "2606:4700:d1"];

/// Known-good IPv6 WireGuard seed endpoints (standard Cloudflare ports).
pub const WG_SEED_ENDPOINTS_V6: &[&str] = &[
    "[2606:4700:d0::a29f:c001]:2408",
    "[2606:4700:d1::a29f:c101]:2408",
    "[2606:4700:d0::a29f:c001]:500",
    "[2606:4700:d0::a29f:c001]:4500",
];

pub const MASQUE_ENDPOINTS_V6: &[&str] = &[
    "[2606:4700:102::2]:443",
    "[2606:4700:102::1]:443",
];

/// Candidate endpoints for WARP retry rotation. When `initial` is empty the
/// known-good seeds lead, followed by a random sample from every Go pool
/// subnet; MASQUE-family protocols use their fixed endpoints. In `v6` / `both`
/// modes, IPv6 pools are included first and verified IPv4 carrier endpoints are
/// appended as fallback so networks that drop IPv6 UDP still get a true IPv6
/// tunnel exit (`2a09:...`) over the IPv4 carrier.
pub fn candidate_endpoints(proto: WarpProto, family: &str, initial: &str) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    let init = initial.trim();
    if !init.is_empty() {
        out.push(init.to_string());
    }
    let mut seed = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_nanos() as u64)
        .unwrap_or(0x9e37_79b9_7f4a_7c15)
        | 1;
    let mut next_u16 = || -> u16 {
        seed ^= seed << 13;
        seed ^= seed >> 7;
        seed ^= seed << 17;
        seed as u16
    };
    if proto.is_masque() {
        if family == "v6" {
            // Interleave 1 IPv6 seed with proven IPv4 carriers so the 3-attempt
            // connect loop always reaches a working carrier when the ISP blocks
            // direct IPv6 UDP, while still producing a real IPv6 exit (2a09:...).
            if let Some(v6_first) = MASQUE_ENDPOINTS_V6.first() {
                if !out.iter().any(|x| x == v6_first) {
                    out.push((*v6_first).to_string());
                }
            }
            for e in MASQUE_ENDPOINTS {
                if !out.iter().any(|x| x == e) {
                    out.push((*e).to_string());
                }
            }
            for e in MASQUE_ENDPOINTS_V6.iter().skip(1) {
                if !out.iter().any(|x| x == e) {
                    out.push((*e).to_string());
                }
            }
        } else {
            for e in MASQUE_ENDPOINTS {
                if !out.iter().any(|x| x == e) {
                    out.push((*e).to_string());
                }
            }
            if family == "both" {
                for e in MASQUE_ENDPOINTS_V6 {
                    if !out.iter().any(|x| x == e) {
                        out.push((*e).to_string());
                    }
                }
            }
        }
        return out;
    }
    if family == "v6" {
        // Interleave IPv6 seed with proven IPv4 carriers so the 3-attempt
        // connect loop succeeds quickly even when the ISP drops IPv6 UDP.
        if let Some(v6_first) = WG_SEED_ENDPOINTS_V6.first() {
            if !out.iter().any(|x| x == v6_first) {
                out.push((*v6_first).to_string());
            }
        }
        for e in WG_SEED_ENDPOINTS.iter().take(3) {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
        for e in WG_SEED_ENDPOINTS_V6.iter().skip(1) {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
        for prefix in POOLS_V6 {
            for _ in 0..2 {
                let ep = format!(
                    "[{prefix}::{:x}:{:x}:{:x}:{:x}]:2408",
                    next_u16(),
                    next_u16(),
                    next_u16(),
                    next_u16()
                );
                if !out.iter().any(|x| x == &ep) {
                    out.push(ep);
                }
            }
        }
        return out;
    }
    if out.is_empty() || family == "both" {
        for e in WG_SEED_ENDPOINTS {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
    }
    for sub in POOLS_V4 {
        let last = 1 + (next_u16() % 254) as u8;
        let ep = format!("{sub}.{last}:2408");
        if !out.iter().any(|x| x == &ep) {
            out.push(ep);
        }
    }
    if family == "both" {
        for e in WG_SEED_ENDPOINTS_V6.iter().take(2) {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
    }
    if !out.iter().any(|x| x == "188.114.96.1:2408") {
        out.push("188.114.96.1:2408".to_string());
    }
    out
}

/// Verified working Cloudflare MASQUE-family endpoints (`.199.2` and `.198.2`
/// first; `.1` hosts kept only as last fallback for compatibility).
pub const MASQUE_ENDPOINTS: &[&str] = &[
    "162.159.199.2:443",
    "162.159.198.2:443",
    "162.159.199.2:4443",
    "162.159.198.2:8443",
    "162.159.199.2:8443",
    "162.159.198.2:4443",
    "162.159.198.1:443",
];

/// Deterministic scan sample: seeds + sampled pool addresses. For `v6` and
/// `both`, scans the IPv6 /48 pools (`2606:4700:d0::/48`, `2606:4700:d1::/48`)
/// first and includes IPv4 carrier fallbacks so networks blocking IPv6 UDP
/// still discover working endpoints that egress via IPv6 inside the tunnel.
pub fn scan_candidates(proto: WarpProto, family: &str, seed: u64) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    let mut st = seed | 1;
    let mut next_u16 = || -> u16 {
        st ^= st << 13;
        st ^= st >> 7;
        st ^= st << 17;
        st as u16
    };
    if proto.is_masque() {
        if family != "v4" {
            for e in MASQUE_ENDPOINTS_V6 {
                out.push((*e).to_string());
            }
        }
        for e in MASQUE_ENDPOINTS {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
        return out;
    }
    if family == "v6" || family == "both" {
        for e in WG_SEED_ENDPOINTS_V6 {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
        for prefix in POOLS_V6 {
            for _ in 0..3 {
                let ep = format!(
                    "[{prefix}::{:x}:{:x}:{:x}:{:x}]:2408",
                    next_u16(),
                    next_u16(),
                    next_u16(),
                    next_u16()
                );
                if !out.iter().any(|x| x == &ep) {
                    out.push(ep);
                }
            }
        }
    }
    if family == "v6" {
        // Fallback IPv4 carriers so IPv6-only tunnel still works when ISP drops v6 UDP.
        for e in WG_SEED_ENDPOINTS.iter().take(2) {
            if !out.iter().any(|x| x == e) {
                out.push((*e).to_string());
            }
        }
        return out;
    }
    for e in WG_SEED_ENDPOINTS {
        if !out.iter().any(|x| x == e) {
            out.push((*e).to_string());
        }
    }
    for sub in POOLS_V4 {
        let last = 1 + (next_u16() % 254) as u8;
        let ep = format!("{sub}.{last}:2408");
        if !out.iter().any(|x| x == &ep) {
            out.push(ep);
        }
    }
    out
}

/// Endpoint override for the configured IP family: `Some("[v6]:port")` for
/// IPv6-only mode, `None` to let [`render_warp_config`] use the IPv4 default.
pub fn default_endpoint_for(proto: WarpProto, family: &str) -> String {
    if family == "v6" {
        let (host, port) = proto.default_endpoint_v6();
        format!("[{host}]:{port}")
    } else {
        String::new()
    }
}

/// Parse an account file (Go `warpscout-account.json`).
pub fn load_account(path: &Path) -> Result<WarpAccount, String> {
    let raw = std::fs::read_to_string(path)
        .map_err(|e| format!("读取 WARP 账号失败 {}: {e}", path.display()))?;
    serde_json::from_str(&raw).map_err(|e| format!("解析 WARP 账号失败: {e}"))
}

/// Locate the user's WARP account file. The client ships NO built-in account
/// or device identity: `XEHN_WARP_ACCOUNT` overrides the path, otherwise the
/// file auto-registered on first launch in `%LOCALAPPDATA%\\XEHN` is used.
pub fn find_account() -> Option<PathBuf> {
    if let Some(p) = std::env::var_os("XEHN_WARP_ACCOUNT") {
        let p = PathBuf::from(p);
        if p.is_file() {
            return Some(p);
        }
    }
    let p = crate::data_dir().join("warpscout-account.json");
    if p.is_file() {
        return Some(p);
    }
    // Migrate legacy Go client account mirrored under %APPDATA%\xehn\.
    if let Some(appdata) = std::env::var_os("APPDATA") {
        let legacy = PathBuf::from(appdata)
            .join("xehn")
            .join("warpscout-account.json");
        if legacy.is_file() {
            if let Some(dir) = p.parent() {
                let _ = std::fs::create_dir_all(dir);
            }
            if std::fs::copy(&legacy, &p).is_ok() {
                return Some(p);
            }
            return Some(legacy);
        }
    }
    None
}

/// Default location for the auto-registered account file.
pub fn account_path() -> PathBuf {
    if let Some(p) = std::env::var_os("XEHN_WARP_ACCOUNT") {
        return PathBuf::from(p);
    }
    crate::data_dir().join("warpscout-account.json")
}

/// PEM body → single-line base64 (Go `pemBody`).
fn pem_body(key: &str) -> Result<String, String> {
    let mut body = String::new();
    let mut inside = false;
    for line in key.lines() {
        let l = line.trim();
        if l.starts_with("-----BEGIN") {
            inside = true;
            continue;
        }
        if l.starts_with("-----END") {
            break;
        }
        if inside {
            body.push_str(l);
        }
    }
    if body.is_empty() {
        return Err("peer public key is not PEM".into());
    }
    Ok(body)
}

fn parse_endpoint(ep: &str, proto: WarpProto) -> (String, u16) {
    let ep = ep.trim();
    if ep.is_empty() {
        let (h, p) = proto.default_endpoint();
        return (h.to_string(), p);
    }
    let default_port = proto.default_endpoint().1;
    // [v6]:port or [v6]
    if let Some(rest) = ep.strip_prefix('[')
        && let Some((h, after)) = rest.split_once(']')
    {
        let port = after
            .strip_prefix(':')
            .and_then(|p| p.parse::<u16>().ok())
            .unwrap_or(default_port);
        return (h.to_string(), port);
    }
    // Bare IPv6 literal (two or more colons, no brackets): port stays default.
    if ep.matches(':').count() >= 2 {
        return (ep.to_string(), default_port);
    }
    match ep.rsplit_once(':') {
        Some((h, p)) if !h.is_empty() => (
            h.to_string(),
            p.parse::<u16>().unwrap_or(default_port),
        ),
        _ => (ep.to_string(), default_port),
    }
}

fn nested_mtu(mtu: i32) -> i32 {
    let base = if mtu <= 0 { 1280 } else { mtu };
    // Android 0.2.102 proved the inner MTU must leave room for WireGuard
    // padding as well: -80 (inner 1200 for a 1280 tunnel) instead of -60.
    (base - 80).max(576)
}

struct ProxySpec<'a> {
    name: &'a str,
    host: &'a str,
    port: u16,
    mtu: i32,
    family: &'a str,
    with_dns: bool,
    dialer: Option<&'a str>,
    awg: bool,
    h2: bool,
}

fn render_wg_proxy(acct: &WarpAccount, sp: &ProxySpec) -> String {
    let pubkey = if acct.peer_public_key.is_empty() {
        WARP_PUBLIC_KEY
    } else {
        &acct.peer_public_key
    };
    let mut b = String::new();
    b.push_str(&format!("  - name: {}\n    type: wireguard\n", go_quote(sp.name)));
    b.push_str(&format!("    private-key: {}\n", go_quote(&acct.private_key)));
    b.push_str(&format!("    ip: {}\n", go_quote(&acct.ipv4)));
    // Always carry the IPv6 address when the account has one: Windows apps
    // prefer AAAA destinations on the dual-stack TUN, and X-Core's native
    // WireGuard outbound needs a matching local v6 address to carry them.
    if !acct.ipv6.is_empty() {
        b.push_str(&format!("    ipv6: {}\n", go_quote(&acct.ipv6)));
    }
    b.push_str("    peers:\n");
    b.push_str(&format!(
        "      - server: {}\n        port: {}\n",
        go_quote(sp.host),
        sp.port
    ));
    b.push_str(&format!("        public-key: {}\n", go_quote(pubkey)));
    let allowed = match sp.family {
        "v6" => "['::/0']",
        "both" => "['0.0.0.0/0', '::/0']",
        _ => "['0.0.0.0/0']",
    };
    b.push_str(&format!(
        "        allowed-ips: {allowed}\n        persistent-keepalive: 25\n"
    ));
    b.push_str(&format!(
        "    mtu: {}\n    udp: true\n    ip-stack:\n      mode: mips\n      congestion-controller: bbr\n",
        sp.mtu
    ));
    if sp.family != "v4" {
        b.push_str("    ip-version: ipv6-prefer\n");
    } else {
        b.push_str("    ip-version: ipv4\n");
    }
    if sp.with_dns {
        let wg_dns: &[&str] = match sp.family {
            "v6" => &["2606:4700:4700::1111", "2606:4700:4700::1001"],
            "both" => &[
                "8.8.8.8",
                "1.1.1.1",
                "1.0.0.1",
                "2606:4700:4700::1111",
                "2606:4700:4700::1001",
            ],
            _ => &["8.8.8.8", "1.1.1.1", "1.0.0.1"],
        };
        b.push_str("    remote-dns-resolve: true\n    dns:\n");
        for d in wg_dns {
            b.push_str(&format!("      - {d}\n"));
        }
    }
    if sp.awg {
        b.push_str("    amnezia-wg-option:\n      jc: 6\n      jmin: 10\n      jmax: 50\n      s1: 0\n      s2: 0\n      h1: 1\n      h2: 2\n      h3: 3\n      h4: 4\n");
    }
    if let Some(dialer) = sp.dialer {
        b.push_str(&format!("    dialer-proxy: {}\n", go_quote(dialer)));
    }
    b
}

fn render_masque_proxy(acct: &WarpAccount, sp: &ProxySpec) -> Result<String, String> {
    let m = acct
        .masque
        .as_ref()
        .ok_or_else(|| "no MASQUE device in the account file".to_string())?;
    let pubkey = pem_body(&m.peer_public_key)?;
    let mut b = String::new();
    b.push_str(&format!("  - name: {}\n    type: masque\n", go_quote(sp.name)));
    b.push_str(&format!("    server: {}\n    port: {}\n", go_quote(sp.host), sp.port));
    if sp.h2 {
        b.push_str("    network: h2\n");
    }
    b.push_str(&format!("    sni: {}\n", go_quote(MASQUE_SNI)));
    b.push_str(&format!("    private-key: {}\n", go_quote(&m.private_key)));
    b.push_str(&format!("    public-key: {}\n", go_quote(&pubkey)));
    b.push_str(&format!("    ip: {}\n", go_quote(&m.ipv4)));
    if sp.family != "v4" && !m.ipv6.is_empty() {
        b.push_str(&format!("    ipv6: {}\n", go_quote(&m.ipv6)));
    }
    b.push_str(&format!(
        "    mtu: {}\n    udp: true\n    ip-version: {}\n    congestion-controller: bbr\n    ip-stack:\n      mode: auto\n    handshake-timeout: 10\n",
        sp.mtu,
        if sp.family != "v4" { "ipv6-prefer" } else { "ipv4" }
    ));
    if sp.with_dns {
        b.push_str("    remote-dns-resolve: true\n    dns:\n");
        let mq_dns: &[&str] = if sp.family == "v6" {
            &[
                "https://[2606:4700:4700::1111]/dns-query",
                "https://[2606:4700:4700::1001]/dns-query",
            ]
        } else {
            &[
                "https://8.8.8.8/dns-query",
                "https://1.1.1.1/dns-query",
                "https://1.0.0.1/dns-query",
            ]
        };
        for d in mq_dns {
            b.push_str(&format!("      - {d}\n"));
        }
    }
    if let Some(dialer) = sp.dialer {
        b.push_str(&format!("    dialer-proxy: {}\n", go_quote(dialer)));
    }
    Ok(b)
}

/// Render a complete WARP mihomo config. Single protocols emit one outbound;
/// chained protocols (GOOL = WG in WG, MASQUE in MASQUE) emit an outer carrier
/// plus an inner outbound with `dialer-proxy` pointing at it, mirroring the Go
/// client's `mihomoProxies` chain shape (outer carries no DNS, inner MTU is
/// 60 bytes lower, egress group WARP selects the inner outbound).
pub fn render_warp_config(
    acct: &WarpAccount,
    proto: WarpProto,
    endpoint: &str,
    family: &str,
    mtu: i32,
    mixed_port: u16,
    api_port: u16,
) -> Result<String, String> {
    let (host, port) = parse_endpoint(endpoint, proto);
    let mtu = if mtu <= 0 { 1280 } else { mtu };
    let mut b = String::new();
    b.push_str("# generated by xehn (xehnext warp)\n");
    let v6 = family != "v4";
    b.push_str(&format!(
        "mixed-port: {mixed_port}\nallow-lan: false\nbind-address: 127.0.0.1\nmode: rule\nlog-level: info\nipv6: {v6}\nexternal-controller: 127.0.0.1:{api_port}\ntcp-concurrent: true\nunified-delay: true\n"
    ));
    if family == "v6" {
        b.push_str("dns:\n  enable: true\n  ipv6: true\n  cache-algorithm: arc\n  respect-rules: true\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver:\n    - https://[2606:4700:4700::1111]/dns-query#WARP\n    - https://[2606:4700:4700::1001]/dns-query#WARP\n    - https://8.8.8.8/dns-query#WARP\n    - https://1.1.1.1/dns-query#WARP\n");
    } else {
        b.push_str(&format!(
            "dns:\n  enable: true\n  ipv6: {v6}\n  cache-algorithm: arc\n  respect-rules: true\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver:\n    - https://8.8.8.8/dns-query#WARP\n    - https://8.8.4.4/dns-query#WARP\n    - https://1.1.1.1/dns-query#WARP\n    - https://1.0.0.1/dns-query#WARP\n    - https://9.9.9.9/dns-query#WARP\n"
        ));
    }
    b.push_str("proxies:\n");
    let egress_name: &str = match proto {
        WarpProto::Wg | WarpProto::Awg => {
            let name = if proto == WarpProto::Awg { "AWG WARP" } else { "WG WARP" };
            let sp = ProxySpec {
                name,
                host: &host,
                port,
                mtu,
                family,
                with_dns: true,
                dialer: None,
                awg: proto == WarpProto::Awg,
                h2: false,
            };
            b.push_str(&render_wg_proxy(acct, &sp));
            name
        }
        WarpProto::Gool => {
            let outer = "WG WARP OUTER";
            let inner = "WG WARP-in-WARP";
            let sp_out = ProxySpec {
                name: outer,
                host: &host,
                port,
                mtu,
                family,
                with_dns: false,
                dialer: None,
                awg: false,
                h2: false,
            };
            b.push_str(&render_wg_proxy(acct, &sp_out));
            let sp_in = ProxySpec {
                name: inner,
                host: &host,
                port,
                mtu: nested_mtu(mtu),
                family,
                with_dns: true,
                dialer: Some(outer),
                awg: false,
                h2: false,
            };
            b.push_str(&render_wg_proxy(acct, &sp_in));
            inner
        }
        WarpProto::Masque | WarpProto::MasqueH2 => {
            let name = if proto == WarpProto::MasqueH2 {
                "MASQUE H2 WARP"
            } else {
                "MASQUE WARP"
            };
            let sp = ProxySpec {
                name,
                host: &host,
                port,
                mtu,
                family,
                with_dns: true,
                dialer: None,
                awg: false,
                h2: proto == WarpProto::MasqueH2,
            };
            b.push_str(&render_masque_proxy(acct, &sp)?);
            name
        }
        WarpProto::MasqueMm => {
            let outer = "MASQUE H3 WARP OUTER";
            let inner = "MASQUE H3 WARP-in-MASQUE";
            let sp_out = ProxySpec {
                name: outer,
                host: &host,
                port,
                mtu,
                family,
                with_dns: false,
                dialer: None,
                awg: false,
                h2: false,
            };
            b.push_str(&render_masque_proxy(acct, &sp_out)?);
            let sp_in = ProxySpec {
                name: inner,
                host: &host,
                port,
                mtu: nested_mtu(mtu),
                family,
                with_dns: true,
                dialer: Some(outer),
                awg: false,
                h2: false,
            };
            b.push_str(&render_masque_proxy(acct, &sp_in)?);
            inner
        }
    };
    b.push_str("proxy-groups:\n  - name: WARP\n    type: select\n    proxies:\n");
    b.push_str(&format!("      - {}\n", go_quote(egress_name)));
    b.push_str("rules:\n");
    for r in [
        "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP",
        "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
        "IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
        "IP-CIDR,100.64.0.0/10,DIRECT,no-resolve",
        "IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR6,fc00::/7,DIRECT,no-resolve",
        "IP-CIDR6,fe80::/10,DIRECT,no-resolve",
        "DOMAIN-SUFFIX,local,DIRECT",
    ] {
        b.push_str(&format!("  - {r}\n"));
    }
    b.push_str("  - MATCH,WARP\n");
    Ok(b)
}

/// Render the mihomo config for the Psiphon exit: the WARP base protocol
/// (carrying psiphon.exe's own upstream dials through a dedicated socks
/// inbound) plus a localhost socks5 outbound named "Psiphon" that client
/// traffic exits through. Mirrors the Go client's two-axis render: routing by
/// the dedicated IN-PORT (and PROCESS-NAME) is a deterministic loop guard so
/// Psiphon never reaches itself.
#[allow(clippy::too_many_arguments)]
pub fn render_psiphon_config(
    acct: &WarpAccount,
    base_proto: WarpProto,
    endpoint: &str,
    family: &str,
    mtu: i32,
    mixed_port: u16,
    api_port: u16,
    socks_port: u16,
    underlay_port: u16,
) -> Result<String, String> {
    let proto = if base_proto.is_chained() {
        WarpProto::Wg
    } else {
        base_proto
    };
    let (host, port) = parse_endpoint(endpoint, proto);
    let mtu = if mtu <= 0 { 1280 } else { mtu };
    let mut b = String::new();
    b.push_str("# generated by xehn (xehnext psiphon)\n");
    let v6 = family != "v4";
    b.push_str(&format!(
        "mixed-port: {mixed_port}\nsocks-port: {underlay_port}\nfind-process-mode: always\nallow-lan: false\nbind-address: 127.0.0.1\nmode: rule\nlog-level: info\nipv6: {v6}\nexternal-controller: 127.0.0.1:{api_port}\ntcp-concurrent: true\nunified-delay: true\n"
    ));
    b.push_str(&format!(
        "dns:\n  enable: true\n  ipv6: {v6}\n  cache-algorithm: arc\n  respect-rules: true\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver:\n    - https://8.8.8.8/dns-query#PSIPHON\n    - https://8.8.4.4/dns-query#PSIPHON\n    - https://1.1.1.1/dns-query#PSIPHON\n    - https://1.0.0.1/dns-query#PSIPHON\n    - https://9.9.9.9/dns-query#PSIPHON\n"
    ));
    b.push_str("proxies:\n");
    let base_name = if proto == WarpProto::Awg {
        "AWG WARP"
    } else if proto == WarpProto::MasqueH2 {
        "MASQUE H2 WARP"
    } else if proto == WarpProto::Masque {
        "MASQUE WARP"
    } else {
        "WG WARP"
    };
    if proto.is_masque() {
        let sp = ProxySpec {
            name: base_name,
            host: &host,
            port,
            mtu,
            family,
            with_dns: true,
            dialer: None,
            awg: false,
            h2: proto == WarpProto::MasqueH2,
        };
        b.push_str(&render_masque_proxy(acct, &sp)?);
    } else {
        let sp = ProxySpec {
            name: base_name,
            host: &host,
            port,
            mtu,
            family,
            with_dns: true,
            dialer: None,
            awg: proto == WarpProto::Awg,
            h2: false,
        };
        b.push_str(&render_wg_proxy(acct, &sp));
    }
    b.push_str(&format!(
        "  - name: \"Psiphon\"\n    type: socks5\n    server: 127.0.0.1\n    port: {socks_port}\n"
    ));
    b.push_str("proxy-groups:\n");
    b.push_str(&format!(
        "  - name: WARP\n    type: select\n    proxies:\n      - {}\n      - DIRECT\n",
        go_quote(base_name)
    ));
    b.push_str("  - name: PSIPHON\n    type: select\n    proxies:\n      - \"Psiphon\"\n");
    b.push_str(&format!(
        "rules:\n  - IN-PORT,{underlay_port},WARP\n  - PROCESS-NAME,psiphon.exe,WARP\n"
    ));
    for r in [
        "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP",
        "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
        "IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
        "IP-CIDR,100.64.0.0/10,DIRECT,no-resolve",
        "IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR6,fc00::/7,DIRECT,no-resolve",
        "IP-CIDR6,fe80::/10,DIRECT,no-resolve",
        "DOMAIN-SUFFIX,local,DIRECT",
    ] {
        b.push_str(&format!("  - {r}\n"));
    }
    b.push_str("  - MATCH,PSIPHON\n");
    Ok(b)
}

/// Render the WARP-mode OpenVPN-exit mihomo config: the selected WARP protocol
/// as the underlay (never direct) plus a native `openvpn` outbound chained via
/// `dialer-proxy` to it. Mirrors the Go client's `mihomoOpenVPNProxy` chain:
/// base carries remote DNS, exit carries client traffic (MATCH,OPENVPN).
#[allow(clippy::too_many_arguments)]
pub fn render_openvpn_config(
    acct: &WarpAccount,
    base_proto: WarpProto,
    endpoint: &str,
    family: &str,
    mtu: i32,
    mixed_port: u16,
    api_port: u16,
    openvpn_profile: &str,
) -> Result<String, String> {
    let proto = if base_proto.is_chained() {
        WarpProto::Wg
    } else {
        base_proto
    };
    let (host, port) = parse_endpoint(endpoint, proto);
    let mtu = if mtu <= 0 { 1280 } else { mtu };
    let mut b = String::new();
    b.push_str("# generated by xehn (xehnext openvpn)\n");
    let v6 = family != "v4";
    b.push_str(&format!(
        "mixed-port: {mixed_port}\nallow-lan: false\nbind-address: 127.0.0.1\nmode: rule\nlog-level: info\nipv6: {v6}\nexternal-controller: 127.0.0.1:{api_port}\ntcp-concurrent: true\nunified-delay: true\n"
    ));
    b.push_str(&format!(
        "dns:\n  enable: true\n  ipv6: {v6}\n  cache-algorithm: arc\n  respect-rules: true\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver:\n    - https://8.8.8.8/dns-query#OPENVPN\n    - https://8.8.4.4/dns-query#OPENVPN\n    - https://1.1.1.1/dns-query#OPENVPN\n    - https://1.0.0.1/dns-query#OPENVPN\n    - https://9.9.9.9/dns-query#OPENVPN\n"
    ));
    b.push_str("proxies:\n");
    let base_name = if proto == WarpProto::Awg {
        "AWG WARP"
    } else if proto == WarpProto::MasqueH2 {
        "MASQUE H2 WARP"
    } else if proto == WarpProto::Masque {
        "MASQUE WARP"
    } else {
        "WG WARP"
    };
    if proto.is_masque() {
        let sp = ProxySpec {
            name: base_name,
            host: &host,
            port,
            mtu,
            family,
            with_dns: true,
            dialer: None,
            awg: false,
            h2: proto == WarpProto::MasqueH2,
        };
        b.push_str(&render_masque_proxy(acct, &sp)?);
    } else {
        let sp = ProxySpec {
            name: base_name,
            host: &host,
            port,
            mtu,
            family,
            with_dns: true,
            dialer: None,
            awg: proto == WarpProto::Awg,
            h2: false,
        };
        b.push_str(&render_wg_proxy(acct, &sp));
    }
    let ovpn_cap = (mtu - 120).max(576);
    b.push_str(&crate::vpngate::render_openvpn_exit_yaml(
        "OpenVPN Exit",
        openvpn_profile,
        base_name,
        ovpn_cap,
        30,
    )?);
    b.push_str("proxy-groups:\n");
    b.push_str(&format!(
        "  - name: WARP\n    type: select\n    proxies:\n      - {}\n      - DIRECT\n",
        go_quote(base_name)
    ));
    b.push_str("  - name: OPENVPN\n    type: select\n    proxies:\n      - \"OpenVPN Exit\"\n");
    b.push_str("rules:\n  - AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP\n");
    for r in [
        "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
        "IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
        "IP-CIDR,100.64.0.0/10,DIRECT,no-resolve",
        "IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR6,fc00::/7,DIRECT,no-resolve",
        "IP-CIDR6,fe80::/10,DIRECT,no-resolve",
        "DOMAIN-SUFFIX,local,DIRECT",
    ] {
        b.push_str(&format!("  - {r}\n"));
    }
    b.push_str("  - MATCH,OPENVPN\n");
    Ok(b)
}

/// Rewrite the config's DNS section for the bypass preset: mainland domains
/// resolve through domestic DoH while everything else resolves through the
/// tunnel egress (Go `writeDNSAndTun` split).
fn rewrite_bypass_dns(yaml: &str, egress: &str) -> Option<String> {
    let start = yaml.find("\ndns:\n").map(|i| i + 1)?;
    let end = yaml[start..].find("\nproxies:\n").map(|i| start + i + 1)?;
    let v6 = yaml.contains("\nipv6: true\n");
    let block = format!(
        "dns:\n  enable: true\n  ipv6: {v6}\n  cache-algorithm: arc\n  respect-rules: true\n  default-nameserver:\n    - 223.6.6.6\n    - 1.12.12.12\n  proxy-server-nameserver:\n    - https://223.6.6.6/dns-query\n    - https://1.12.12.12/dns-query\n  nameserver-policy:\n    \"geosite:cn\":\n      - https://223.6.6.6/dns-query\n      - https://1.12.12.12/dns-query\n  nameserver:\n    - https://8.8.8.8/dns-query#{egress}\n    - https://8.8.4.4/dns-query#{egress}\n    - https://1.1.1.1/dns-query#{egress}\n    - https://1.0.0.1/dns-query#{egress}\n    - https://9.9.9.9/dns-query#{egress}\n"
    );
    let mut out = String::with_capacity(yaml.len() + 256);
    out.push_str(&yaml[..start]);
    out.push_str(&block);
    out.push_str(&yaml[end..]);
    Some(out)
}

/// Replace the hard-coded rules block of a WARP / Psiphon / OpenVPN config
/// with the rules generated from the user's routing preset (`RenderOptions`):
/// bypass mainland emits GEOSITE/GEOIP rules (and split DNS), blacklist only
/// proxies the listed domains, direct makes MATCH DIRECT. `prefix_rules` are
/// inserted before the preset rules (Psiphon's loop-guard IN-PORT/PROCESS-NAME
/// rules). All `egress` references in preset rules point at the exit group.
/// Append the mihomo `tun:` (and `sniffer:`) section when the config does
/// not already carry one and TUN mode is enabled. X-Core ignores these keys
/// (it creates wintun itself); mihomo needs them to bring up its own TUN.
pub fn with_tun_section(yaml: &str, opts: &crate::config::RenderOptions) -> String {
    if !opts.tun_mode {
        return yaml.to_string();
    }
    let has_tun = yaml.lines().any(|l| l.trim_end() == "tun:");
    if has_tun {
        return yaml.to_string();
    }
    let mut mtu = opts.mtu;
    if mtu <= 0 {
        mtu = 1280;
    }
    let stack = std::env::var("WARP_TUN_STACK")
        .ok()
        .map(|v| v.trim().to_ascii_lowercase())
        .filter(|v| matches!(v.as_str(), "gvisor" | "system" | "mixed"))
        .unwrap_or_else(|| "mixed".to_string());
    let device = if opts.tun_device.trim().is_empty() {
        "XEHN"
    } else {
        opts.tun_device.trim()
    };
    let mut out = String::with_capacity(yaml.len() + 640);
    out.push_str(yaml.trim_end());
    out.push_str(&format!(
        "\ntun:\n  enable: true\n  stack: {stack}\n  mtu: {mtu}\n  auto-route: true\n  auto-detect-interface: true\n  inet4-address: [198.18.0.1/30]\n  inet6-address: [fdfe:dcba:9876::1/126]\n  device: {}\n  dns-hijack:\n    - any:53\n",
        crate::config::go_quote(device)
    ));
    out.push_str("sniffer:\n  enable: true\n  force-dns-mapping: true\n  parse-pure-ip: true\n  override-destination: false\n  sniff:\n    HTTP:\n      ports: [80, 8080-8880]\n    TLS:\n      ports: [443, 8443]\n    QUIC:\n      ports: [443]\n");
    out
}

pub fn apply_routing_rules(
    yaml: &str,
    opts: &crate::config::RenderOptions,
    egress: &str,
    prefix_rules: &[String],
) -> String {
    let mut out = yaml.to_string();
    if opts.proxy_mode == "bypass" && opts.geo_ready
        && let Some(rewritten) = rewrite_bypass_dns(&out, egress)
    {
        out = rewritten;
    }
    let Some(idx) = out.rfind("\nrules:\n") else {
        return out;
    };
    let mut new = String::with_capacity(out.len() + 256);
    new.push_str(&out[..idx]);
    new.push_str("\nrules:\n");
    for r in prefix_rules {
        new.push_str(&format!("  - {r}\n"));
    }
    if opts.proxy_mode == "bypass" && opts.geo_ready {
        // Domestic DoH resolvers used by `nameserver-policy` must go DIRECT:
        // with `respect-rules: true` an unmatched 223.6.6.6:443 would fall
        // through to MATCH,WARP — every mainland DNS query would ride the
        // overseas tunnel, picking far-away CDN edges and adding hundreds of
        // milliseconds before the (direct) page connection even starts.
        for r in [
            "IP-CIDR,223.6.6.6/32,DIRECT,no-resolve",
            "IP-CIDR,223.5.5.5/32,DIRECT,no-resolve",
            "IP-CIDR,1.12.12.12/32,DIRECT,no-resolve",
            "IP-CIDR,119.29.29.29/32,DIRECT,no-resolve",
        ] {
            new.push_str(&format!("  - {r}\n"));
        }
    }
    for r in crate::config::routing_rules_for(opts, egress) {
        new.push_str(&format!("  - {r}\n"));
    }
    new.push_str(&format!(
        "  - MATCH,{}\n",
        crate::config::routing_fallback_for(opts, egress)
    ));
    new
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dummy_account() -> WarpAccount {
        WarpAccount {
            id: String::new(),
            token: String::new(),
            private_key: "AM6HG4cqmLrxPqDnFrcNsvx70FzTm9NB/qCOFZr9aVw=".into(),
            peer_public_key: WARP_PUBLIC_KEY.into(),
            ipv4: "172.16.0.2".into(),
            ipv6: "2606:4700:110:8d55:b8ea:2874:fd66:5d2d".into(),
            masque: Some(MasqueAccount {
                id: String::new(),
                token: String::new(),
                private_key: "MHcCAQEEIOm5d89JIHVCO9T+eepS0vDlpwTVd1n0EfCEhglSQJWOoAoGCCqGSM49AwEHoUQDQgAEBg/rAOHkqdiOU9v1WjLQO6ICHR3FQjyAaPi1thta8LesLcRvSNDjlv56VIgZFs1A8CmkS9Y4TguKr4yS+J0znQ==".into(),
                peer_public_key: "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEIaU7MToJm9NKp8YfGxR6r+/h4mcG\n7SxI8tsW8OR1A5tv/zCzVbCRRh2t87/kxnP6lAy0lkr7qYwu+ox+k3dr6w==\n-----END PUBLIC KEY-----\n".into(),
                ipv4: "172.16.0.2".into(),
                ipv6: "2606:4700:110:8aba:a7b4:337f:a599:2915".into(),
            }),
        }
    }

    #[test]
    fn warp_configs_render_for_all_protocols() {
        let acct = dummy_account();
        let wg = render_warp_config(&acct, WarpProto::Wg, "", "v4", 0, 7890, 9090).unwrap();
        assert!(wg.contains("type: wireguard"));
        assert!(wg.contains("server: \"188.114.96.1\""));
        assert!(wg.contains("port: 2408"));
        assert!(!wg.contains("amnezia-wg-option"));
        assert!(wg.contains("  - MATCH,WARP"));
        // remote DNS + resolver list inside the WG outbound (plain WG stalls
        // on first real requests without it); v4 explicitly sets ip-version: ipv4.
        assert!(wg.contains("remote-dns-resolve: true"));
        assert!(wg.contains("- 8.8.8.8"));
        assert!(wg.contains("ip-version: ipv4"));
        assert!(wg.contains("mode: mips"));
        assert!(wg.contains("congestion-controller: bbr"));
        assert!(wg.contains("REJECT-DROP"));
        let awg = render_warp_config(&acct, WarpProto::Awg, "1.2.3.4:500", "both", 1280, 7890, 9090).unwrap();
        assert!(awg.contains("amnezia-wg-option"));
        assert!(awg.contains("server: \"1.2.3.4\""));
        assert!(awg.contains("port: 500"));
        assert!(awg.contains("ipv6: \"2606:"));
        assert!(awg.contains("allowed-ips: ['0.0.0.0/0', '::/0']"));
        assert!(awg.contains("ip-version: ipv6-prefer"));
        assert!(awg.contains("remote-dns-resolve: true"));
        let mq = render_warp_config(&acct, WarpProto::Masque, "", "v4", 0, 7890, 9090).unwrap();
        assert!(mq.contains("type: masque"));
        assert!(mq.contains("sni: \"consumer-masque.cloudflareclient.com\""));
        assert!(mq.contains("congestion-controller: bbr"));
        assert!(!mq.contains("BEGIN PUBLIC KEY"));
        assert!(mq.contains("public-key: \"MFkwEw"));
        assert!(mq.contains("remote-dns-resolve: true"));
        assert!(mq.contains("https://8.8.8.8/dns-query"));
        assert!(mq.contains("mode: auto"));
        assert!(!mq.contains("mode: gvisor"));
    }

    #[test]
    fn chained_and_h2_protocols_render() {
        let acct = dummy_account();
        let gool = render_warp_config(&acct, WarpProto::Gool, "8.39.125.251:2408", "v4", 1280, 7890, 9090).unwrap();
        assert!(gool.contains("WG WARP OUTER"), "{gool}");
        assert!(gool.contains("WG WARP-in-WARP"));
        assert!(gool.matches("type: wireguard").count() == 2);
        assert!(gool.contains("mtu: 1200"));
        assert!(gool.contains("dialer-proxy: \"WG WARP OUTER\""));
        assert!(gool.contains("- \"WG WARP-in-WARP\""));
        let h2 = render_warp_config(&acct, WarpProto::MasqueH2, "162.159.198.2:443", "v4", 1280, 7890, 9090).unwrap();
        assert!(h2.contains("type: masque"));
        assert!(h2.contains("network: h2"));
        let mm = render_warp_config(&acct, WarpProto::MasqueMm, "162.159.198.2:443", "v4", 1280, 7890, 9090).unwrap();
        assert!(mm.matches("type: masque").count() == 2);
        assert!(mm.contains("MASQUE H3 WARP OUTER"));
        assert!(mm.contains("MASQUE H3 WARP-in-MASQUE"));
        assert!(mm.contains("dialer-proxy: \"MASQUE H3 WARP OUTER\""));
        assert_eq!(WarpProto::parse("gool"), WarpProto::Gool);
        assert_eq!(WarpProto::parse("masque-h2"), WarpProto::MasqueH2);
        assert_eq!(WarpProto::parse("masque-mm"), WarpProto::MasqueMm);
        assert_eq!(WarpProto::parse(""), WarpProto::Wg);
        let prof = {
            use base64::Engine;
            base64::engine::general_purpose::STANDARD.encode(
                "client\nproto tcp\nremote 1.2.3.4 443\ndev tun\ncipher AES-128-CBC\nauth SHA1\n<ca>\nCA\n</ca>\n<cert>\nCERT\n</cert>\n<key>\nKEY\n</key>\n",
            )
        };
        let ovpn = render_openvpn_config(&acct, WarpProto::Wg, "8.39.125.251:2408", "v4", 1280, 7890, 9090, &prof).unwrap();
        assert!(ovpn.contains("- name: \"WG WARP\""), "{ovpn}");
        assert!(ovpn.contains("- name: \"OpenVPN Exit\""), "{ovpn}");
        assert!(ovpn.contains("type: openvpn"), "{ovpn}");
        assert!(ovpn.contains("dialer-proxy: \"WG WARP\""), "{ovpn}");
        // TCP-over-TCP mitigation: nested TCP relays use the 1100 MTU cap.
        assert!(ovpn.contains("mtu: 1100"), "{ovpn}");
        assert!(ovpn.contains("ping: 10"), "{ovpn}");
        assert!(ovpn.contains("cache-algorithm: arc"), "{ovpn}");
        assert!(ovpn.contains("handshake-timeout: 30"), "{ovpn}");
        assert!(ovpn.contains("MATCH,OPENVPN"), "{ovpn}");
        assert!(ovpn.contains("dns-query#OPENVPN"), "{ovpn}");
        let ps = render_psiphon_config(&acct, WarpProto::Wg, "8.39.125.251:2408", "v4", 1280, 7890, 9090, 18081, 7891).unwrap();
        assert!(ps.contains("socks-port: 7891"));
        assert!(ps.contains("find-process-mode: always"));
        assert!(ps.contains("type: socks5"));
        assert!(ps.contains("port: 18081"));
        assert!(ps.contains("IN-PORT,7891,WARP"));
        assert!(ps.contains("PROCESS-NAME,psiphon.exe,WARP"));
        assert!(ps.contains("- name: PSIPHON"));
        assert!(ps.contains("MATCH,PSIPHON"));
        assert!(ps.contains("dns-query#PSIPHON"));
    }

    #[test]
    fn candidate_pools_cover_go_subnets_and_seed_sin() {
        let wg = scan_candidates(WarpProto::Wg, "v4", 42);
        assert!(wg.contains(&"8.39.125.251:2408".to_string()), "{wg:?}");
        assert!(wg.contains(&"8.35.211.80:2408".to_string()));
        assert!(wg.iter().any(|e| e.starts_with("8.39.125.")));
        assert!(wg.iter().any(|e| e.starts_with("8.34.70.")));
        assert!(wg.iter().any(|e| e.starts_with("188.114.98.")));
        assert!(wg.len() >= 19, "wg candidates={}", wg.len());
        let ranked = candidate_endpoints(WarpProto::Wg, "v4", "");
        assert_eq!(ranked[0], "8.39.125.251:2408");
        let mq = candidate_endpoints(WarpProto::Masque, "v4", "");
        assert!(mq.contains(&"162.159.198.1:443".to_string()));
    }
}

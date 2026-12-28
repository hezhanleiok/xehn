//! Subscription & share-link parsing — a faithful port of the Go client's
//! `subscribe.go` (ProxySpec sanitisation, SafeProxyName, country detection
//! from names, share-link parsers, Clash YAML proxies list, base64 URI lists,
//! and subscription fetching with SSRF checks).
//!
//! The acceptance for Phase 4 is byte-for-byte parity of the parsed node list
//! with the Go client, verified by the golden fixtures generated from Go
//! (`crates/core/tests/golden/sub_parse.json`).

use std::collections::{BTreeMap, HashSet};
use std::net::{IpAddr, ToSocketAddrs};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use serde_json::{Map, Number, Value};

pub const MAX_SUBSCRIPTION_BYTES: usize = 4 << 20;
pub const MAX_FETCH_BYTES: usize = 2 << 20;
pub const DEFAULT_FETCH_TIMEOUT: Duration = Duration::from_secs(20);
pub const SUBSCRIPTION_TOTAL_TIMEOUT: Duration = Duration::from_secs(50);
pub const SUBSCRIPTION_MAX_ATTEMPTS: u32 = 3;

/// One sanitized proxy node (Go `ProxySpec`). `fields` values are constrained
/// to string / integer / bool / array / object.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ProxySpec {
    #[serde(rename = "name")]
    pub name: String,
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(rename = "fields")]
    pub fields: Map<String, Value>,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub delay_ms: i64,
    #[serde(default, skip_serializing_if = "is_false")]
    pub delay_err: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub cc: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sub_id: String,
}

fn is_zero(v: &i64) -> bool {
    *v == 0
}
fn is_false(v: &bool) -> bool {
    !*v
}

impl ProxySpec {
    fn new() -> Self {
        Self {
            name: String::new(),
            kind: String::new(),
            fields: Map::new(),
            delay_ms: 0,
            delay_err: false,
            cc: String::new(),
            sub_id: String::new(),
        }
    }
}

/// Result of parsing one subscription input (Go `ParsedInput`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ParsedInput {
    #[serde(rename = "source")]
    pub source: String,
    #[serde(rename = "proxies")]
    pub proxies: Vec<ProxySpec>,
}

// ---------------------------------------------------------------------------
// Field whitelist / deny list / coercion tables
// ---------------------------------------------------------------------------

fn is_allowed_field(nk: &str) -> bool {
    matches!(
        nk,
        "server" | "port" | "cipher" | "password" | "uuid"
            | "alterid" | "network" | "tls" | "servername" | "sni"
            | "skip-cert-verify" | "udp" | "flow" | "alpn"
            | "path" | "host" | "headers"
            | "plugin" | "plugin-opts" | "protocol" | "protocol-param"
            | "obfs" | "obfs-param" | "obfs-password" | "method"
            | "client-fingerprint" | "fingerprint" | "reality-opts"
            | "grpc-opts" | "ws-opts" | "h2-opts" | "http-opts" | "xhttp-opts"
            | "quic-opts" | "grpc-service-name" | "short-id"
            | "spider-x" | "mode" | "packet-encoding"
            | "no-grpc-header" | "x-padding-bytes"
            | "global-padding" | "authenticated-length"
            | "auth" | "auth-str" | "up" | "down"
            | "ca" | "ca-str" | "congestion-controller"
            | "recv-window-conn" | "recv-window" | "disable-mtu-discovery"
            | "cwnd" | "max-open-streams" | "heartbeat-interval" | "hop-interval"
            | "reduce-rtt" | "request-timeout" | "max-udp-relay-packet-size"
            | "udp-relay-mode" | "fast-open"
            | "private-key" | "public-key" | "pre-shared-key"
            | "ip" | "ipv6" | "reserved" | "mtu"
            | "remote-dns-resolve" | "local-address" | "allowed-ips"
            | "dns" | "peers" | "persistent-keepalive"
            | "username" | "tfo" | "tcp-fast-open" | "udp-over-tcp"
            | "udp-over-tcp-version" | "uot" | "mptcp" | "ip-version"
            | "ecc" | "allow-insecure"
    )
}

fn is_denied_field(nk: &str) -> bool {
    matches!(
        nk,
        "dialer-proxy" | "interface-name" | "routing-mark"
            | "tun" | "proxy-groups" | "rules"
            | "external-controller" | "mixed-port"
            | "name" | "type"
            | "allow-lan" | "bind-address" | "external-ui"
            | "secret" | "sniffer"
    )
}

fn canonical_key(nk: &str) -> &str {
    match nk {
        "alterid" => "alterId",
        _ => nk,
    }
}

fn is_int_field(nk: &str) -> bool {
    matches!(
        nk,
        "port" | "alterid" | "mtu" | "recv-window-conn" | "recv-window"
            | "max-open-streams" | "cwnd" | "heartbeat-interval" | "hop-interval"
            | "request-timeout" | "max-udp-relay-packet-size" | "persistent-keepalive"
    )
}

fn is_bool_field(nk: &str) -> bool {
    matches!(
        nk,
        "udp" | "tls" | "skip-cert-verify" | "disable-mtu-discovery"
            | "remote-dns-resolve" | "udp-over-tcp" | "uot" | "tfo"
            | "fast-open" | "tcp-fast-open" | "mptcp" | "reduce-rtt"
            | "global-padding" | "authenticated-length" | "allow-insecure" | "no-grpc-header"
    )
}

fn is_list_field(nk: &str) -> bool {
    matches!(nk, "alpn" | "local-address" | "allowed-ips" | "dns")
}

fn is_int_list_field(nk: &str) -> bool {
    nk == "reserved"
}

fn query_key_alias(nk: &str) -> Option<&'static str> {
    Some(match nk {
        "type" => "network",
        "aid" => "alterid",
        "method" => "cipher",
        "fp" | "clientfingerprint" => "client-fingerprint",
        "servicename" => "grpc-service-name",
        "pbk" => "public-key",
        "sid" => "short-id",
        "spx" => "spider-x",
        "allowinsecure" | "insecure" => "skip-cert-verify",
        "cca" | "congestion" => "congestion-controller",
        "upmbps" => "up",
        "downmbps" => "down",
        "obfspassword" => "obfs-password",
        "authstr" => "auth-str",
        "nogrpcheader" => "no-grpc-header",
        "xpaddingbytes" => "x-padding-bytes",
        "header" => "headers",
        _ => return None,
    })
}

fn vmess_json_alias(nk: &str) -> Option<&'static str> {
    Some(match nk {
        "add" => "server",
        "port" => "port",
        "id" => "uuid",
        "aid" => "alterId",
        "scy" | "security" => "cipher",
        "net" => "network",
        "host" => "host",
        "path" => "path",
        "sni" | "servername" => "servername",
        "alpn" => "alpn",
        "fp" => "client-fingerprint",
        "headers" => "headers",
        "v" | "type" => "",
        _ => return None,
    })
}

fn is_supported_scheme(s: &str) -> bool {
    matches!(
        s,
        "ss" | "ssr" | "vmess" | "vless" | "trojan" | "hysteria2" | "hy2" | "tuic"
            | "anytls" | "wireguard" | "socks5" | "http" | "https"
    )
}

fn is_reserved_name(s: &str) -> bool {
    matches!(
        s.trim().to_lowercase().as_str(),
        "warp" | "psiphon" | "openvpn exit"
            | "direct" | "reject" | "global" | "pass"
            | "compatible" | "probe" | "sub-base" | "sub-exit"
    )
}

// ---------------------------------------------------------------------------
// Value normalisation / coercion
// ---------------------------------------------------------------------------

/// Canonicalise an arbitrary JSON/YAML value: numbers become integers
/// (truncating floats, mirroring Go's `normalizeValue`).
pub fn normalize_value(v: &Value) -> Value {
    match v {
        Value::Null => Value::Null,
        Value::Bool(b) => Value::Bool(*b),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                Value::Number(Number::from(i))
            } else if let Some(f) = n.as_f64() {
                Value::Number(Number::from(f as i64))
            } else {
                Value::String(n.to_string())
            }
        }
        Value::String(s) => Value::String(s.clone()),
        Value::Array(a) => Value::Array(a.iter().map(normalize_value).collect()),
        Value::Object(o) => {
            let mut out = Map::new();
            for (k, vv) in o {
                out.insert(k.clone(), normalize_value(vv));
            }
            Value::Object(out)
        }
    }
}

/// Go `toStr`: nil → "", string as-is, everything else `fmt.Sprint`.
pub fn to_str(v: Option<&Value>) -> String {
    match v {
        None | Some(Value::Null) => String::new(),
        Some(Value::String(s)) => s.clone(),
        Some(Value::Bool(b)) => b.to_string(),
        Some(Value::Number(n)) => n.to_string(),
        Some(Value::Array(a)) => {
            let parts: Vec<String> = a.iter().map(|x| to_str(Some(x))).collect();
            format!("[{}]", parts.join(" "))
        }
        Some(Value::Object(o)) => {
            let parts: Vec<String> = o
                .iter()
                .map(|(k, x)| format!("{k}:{}", to_str(Some(x))))
                .collect();
            format!("map[{}]", parts.join(" "))
        }
    }
}

fn bool_from_go_parse_bool(s: &str) -> Option<bool> {
    match s {
        "1" | "t" | "T" | "TRUE" | "true" | "True" => Some(true),
        "0" | "f" | "F" | "FALSE" | "false" | "False" => Some(false),
        _ => None,
    }
}

/// Coerce a value according to the field's semantic type (URI query path).
fn coerce_val(nk: &str, val: &Value) -> Value {
    let v = normalize_value(val);
    let Value::String(s) = &v else {
        return v;
    };
    let s = s.trim().to_string();
    if is_int_field(nk)
        && let Ok(n) = s.parse::<i64>()
    {
        return Value::Number(Number::from(n));
    }
    if is_bool_field(nk) {
        if let Some(b) = bool_from_go_parse_bool(&s) {
            return Value::Bool(b);
        }
        match s.to_lowercase().as_str() {
            "1" | "yes" | "on" => return Value::Bool(true),
            "0" | "no" | "off" | "" => return Value::Bool(false),
            _ => {}
        }
    }
    if is_int_list_field(nk) {
        let mut out = Vec::new();
        for p in s.split(',') {
            let p = p.trim();
            if p.is_empty() {
                continue;
            }
            match p.parse::<i64>() {
                Ok(n) => out.push(Value::Number(Number::from(n))),
                Err(_) => out.push(Value::String(p.to_string())),
            }
        }
        return Value::Array(out);
    }
    if is_list_field(nk) {
        let mut out = Vec::new();
        for p in s.split(',') {
            let p = p.trim();
            if !p.is_empty() {
                out.push(Value::String(p.to_string()));
            }
        }
        return Value::Array(out);
    }
    v
}

fn norm_key(k: &str) -> String {
    k.trim().to_lowercase().replace('_', "-")
}

fn put_field_n(fields: &mut Map<String, Value>, nk: &str, val: &Value, conv: bool) {
    if is_denied_field(nk) || !is_allowed_field(nk) {
        return;
    }
    let ck = canonical_key(nk).to_string();
    let out = if conv {
        coerce_val(nk, val)
    } else {
        normalize_value(val)
    };
    fields.insert(ck, out);
}

fn put_field(fields: &mut Map<String, Value>, key: &str, val: &Value, conv: bool) {
    let nk = norm_key(key);
    put_field_n(fields, &nk, val, conv);
}

// ---------------------------------------------------------------------------
// Base64
// ---------------------------------------------------------------------------

fn b64_val(c: u8) -> Option<u8> {
    match c {
        b'A'..=b'Z' => Some(c - b'A'),
        b'a'..=b'z' => Some(c - b'a' + 26),
        b'0'..=b'9' => Some(c - b'0' + 52),
        b'+' | b'-' => Some(62),
        b'/' | b'_' => Some(63),
        _ => None,
    }
}

/// Lenient base64 decoder: standard / URL-safe alphabets, with or without
/// padding, ignoring ASCII whitespace (Go `decodeB64`).
pub fn decode_b64(s: &str) -> Result<Vec<u8>, String> {
    let filtered: Vec<u8> = s
        .bytes()
        .filter(|b| !matches!(b, b' ' | b'\t' | b'\r' | b'\n'))
        .collect();
    if filtered.is_empty() {
        return Err("empty base64".into());
    }
    let mut body: &[u8] = &filtered;
    while body.last() == Some(&b'=') {
        body = &body[..body.len() - 1];
    }
    if body.len() % 4 == 1 {
        return Err("invalid base64".into());
    }
    let mut out = Vec::with_capacity(body.len() * 3 / 4);
    let mut acc: u32 = 0;
    let mut bits = 0u32;
    for &c in body {
        let Some(v) = b64_val(c) else {
            return Err(format!("invalid base64 byte: {}", c as char));
        };
        acc = (acc << 6) | v as u32;
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push((acc >> bits) as u8);
        }
    }
    Ok(out)
}

// ---------------------------------------------------------------------------
// Name sanitisation / country detection / SafeProxyName
// ---------------------------------------------------------------------------

/// Remove YAML-dangerous characters, keeping letters, digits, `-_. ` and
/// collapsing whitespace.
pub fn sanitize_name(s: &str) -> String {
    let mut b = String::with_capacity(s.len());
    for r in s.chars() {
        // Control characters and YAML-dangerous punctuation become spaces;
        // only letters, digits and `-_ .` survive (Go sanitizeName).
        if (r as u32) >= 0x20 && r != '\u{7f}' && (r.is_alphanumeric() || matches!(r, '-' | '_' | '.' | ' ')) {
            b.push(r);
        } else {
            b.push(' ');
        }
    }
    b.split_whitespace().collect::<Vec<_>>().join(" ")
}

const NAME_COUNTRY_WORDS: &[(&str, &str)] = &[
    // Longer phrases first so "美国西部" wins over "美国" deterministically.
    ("美国西部", "US"),
    ("美国东部", "US"),
    ("马来西亚", "MY"),
    ("美国", "US"),
    ("香港", "HK"),
    ("台湾", "TW"),
    ("日本", "JP"),
    ("新加坡", "SG"),
    ("韩国", "KR"),
    ("德国", "DE"),
    ("英国", "GB"),
    ("法国", "FR"),
    ("荷兰", "NL"),
    ("俄罗斯", "RU"),
    ("加拿大", "CA"),
    ("澳大利亚", "AU"),
    ("澳洲", "AU"),
    ("印度", "IN"),
    ("土耳其", "TR"),
    ("阿联酋", "AE"),
    ("越南", "VN"),
    ("泰国", "TH"),
    ("马来", "MY"),
    ("印尼", "ID"),
    ("菲律宾", "PH"),
    ("巴西", "BR"),
    ("阿根廷", "AR"),
    ("墨西哥", "MX"),
    ("瑞士", "CH"),
    ("瑞典", "SE"),
    ("挪威", "NO"),
    ("芬兰", "FI"),
    ("丹麦", "DK"),
    ("波兰", "PL"),
    ("西班牙", "ES"),
    ("意大利", "IT"),
    ("葡萄牙", "PT"),
    ("爱尔兰", "IE"),
    ("奥地利", "AT"),
    ("比利时", "BE"),
    ("乌克兰", "UA"),
    ("以色列", "IL"),
    ("南非", "ZA"),
    ("埃及", "EG"),
    ("沙特", "SA"),
    ("哈萨克", "KZ"),
    ("澳门", "MO"),
    ("蒙古", "MN"),
    ("巴基斯坦", "PK"),
    ("柬埔寨", "KH"),
    ("缅甸", "MM"),
    ("尼泊尔", "NP"),
    ("斯里兰卡", "LK"),
    ("孟加拉", "BD"),
    ("捷克", "CZ"),
    ("希腊", "GR"),
    ("匈牙利", "HU"),
    ("罗马尼亚", "RO"),
    ("保加利亚", "BG"),
    ("克罗地亚", "HR"),
    ("塞尔维亚", "RS"),
    ("智利", "CL"),
    ("哥伦比亚", "CO"),
    ("秘鲁", "PE"),
    ("新西兰", "NZ"),
    ("伊朗", "IR"),
    ("伊拉克", "IQ"),
    ("卡塔尔", "QA"),
    ("科威特", "KW"),
    ("阿曼", "OM"),
    ("约旦", "JO"),
    ("亚美尼亚", "AM"),
    ("格鲁吉亚", "GE"),
    ("阿塞拜疆", "AZ"),
    ("白俄罗斯", "BY"),
    ("斯洛伐克", "SK"),
    ("斯洛文尼亚", "SI"),
    ("立陶宛", "LT"),
    ("拉脱维亚", "LV"),
    ("爱沙尼亚", "EE"),
    ("中国", "CN"),
];

fn is_country_code(code: &str) -> bool {
    matches!(
        code,
        "US" | "HK" | "TW" | "JP" | "SG" | "KR" | "DE" | "GB" | "UK" | "FR"
            | "NL" | "RU" | "CA" | "AU" | "IN" | "TR" | "AE" | "VN" | "TH"
            | "MY" | "ID" | "PH" | "BR" | "AR" | "MX" | "CH" | "SE" | "NO"
            | "FI" | "DK" | "PL" | "ES" | "IT" | "PT" | "IE" | "AT" | "BE"
            | "UA" | "IL" | "ZA" | "EG" | "SA" | "KZ" | "MO" | "MN" | "PK"
            | "KH" | "MM" | "NP" | "LK" | "BD" | "CZ" | "GR" | "HU" | "RO"
            | "BG" | "HR" | "RS" | "CL" | "CO" | "PE" | "NZ" | "IR" | "IQ"
            | "QA" | "KW" | "OM" | "JO" | "AM" | "GE" | "AZ" | "BY" | "SK"
            | "SI" | "LT" | "LV" | "EE" | "CN" | "IS" | "LU" | "MT" | "CY"
            | "PR" | "GU"
    )
}

/// Strip regional-indicator flag emoji from a name and return the first
/// country they encode.
pub fn strip_flag_emoji(s: &str) -> (String, String) {
    let runes: Vec<char> = s.chars().collect();
    let mut b = String::new();
    let mut cc = String::new();
    let mut i = 0;
    while i < runes.len() {
        let r = runes[i];
        if ('\u{1F1E6}'..='\u{1F1FF}').contains(&r)
            && i + 1 < runes.len()
            && ('\u{1F1E6}'..='\u{1F1FF}').contains(&runes[i + 1])
        {
            if cc.is_empty() {
                let a = (b'A' + (r as u32 - 0x1F1E6) as u8) as char;
                let bch = (b'A' + (runes[i + 1] as u32 - 0x1F1E6) as u8) as char;
                cc = format!("{a}{bch}");
            }
            i += 2;
            continue;
        }
        b.push(r);
        i += 1;
    }
    (b.trim().to_string(), cc)
}

/// Derive the country a node name advertises: flag emoji first, then a
/// leading ISO code, then a country word. Empty when unknown.
pub fn country_from_name(raw: &str) -> String {
    let (_, cc) = strip_flag_emoji(raw);
    if !cc.is_empty() {
        return if is_country_code(&cc) { cc } else { String::new() };
    }
    let upper = raw.to_uppercase();
    let ub = upper.as_bytes();
    let two_ok = ub.len() >= 2
        && ub[0].is_ascii_uppercase()
        && ub[1].is_ascii_uppercase()
        && is_country_code(&upper[..2]);
    for sep in ["-", "_", " ", "|", "]", "】", "·"] {
        if let Some(idx) = upper.find(sep)
            && idx == 2
            && two_ok
        {
            return upper[..2].to_string();
        }
    }
    if two_ok && ub.len() > 2 && ub[2].is_ascii_digit() {
        return upper[..2].to_string();
    }
    for (word, code) in NAME_COUNTRY_WORDS {
        if raw.contains(word) {
            return (*code).to_string();
        }
    }
    String::new()
}

fn truncate_runes(s: &str, n: usize) -> String {
    let n = n.max(1);
    s.chars().take(n).collect()
}

/// Generate a YAML-safe, unique node name that avoids reserved names
/// (Go `SafeProxyName`).
pub fn safe_proxy_name(prefix: &str, raw: &str, used: &mut HashSet<String>) -> String {
    let mut base = sanitize_name(raw);
    if base.is_empty() {
        base = "Node".into();
    }
    const MAX_LEN: usize = 48;
    let p_len = prefix.chars().count();
    let room = (MAX_LEN.saturating_sub(p_len).saturating_sub(4)).max(1);
    base = truncate_runes(&base, room);
    let mut candidate = format!("{prefix}{base}");
    if is_reserved_name(&candidate) || used.contains(&candidate) {
        let mut i = 2usize;
        loop {
            let suffix = format!("-{i}");
            let avail = MAX_LEN.saturating_sub(p_len + suffix.chars().count());
            let nc = format!("{prefix}{}{suffix}", truncate_runes(&base, avail.max(1)));
            if !is_reserved_name(&nc) && !used.contains(&nc) {
                candidate = nc;
                break;
            }
            i += 1;
        }
    }
    used.insert(candidate.clone());
    candidate
}

// ---------------------------------------------------------------------------
// URI helpers
// ---------------------------------------------------------------------------

fn percent_decode(s: &str) -> String {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        if b[i] == b'%' && i + 2 < b.len() {
            let hi = (b[i + 1] as char).to_digit(16);
            let lo = (b[i + 2] as char).to_digit(16);
            if let (Some(h), Some(l)) = (hi, lo) {
                out.push((h * 16 + l) as u8);
                i += 3;
                continue;
            }
        }
        out.push(b[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn percent_decode_form(s: &str) -> String {
    percent_decode(&s.replace('+', " "))
}

/// Parse `a=b&c=d` style query strings (form decoding, order kept).
fn parse_query(q: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    for pair in q.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (k, v) = match pair.split_once('=') {
            Some((k, v)) => (k, v),
            None => (pair, ""),
        };
        out.push((percent_decode_form(k), percent_decode_form(v)));
    }
    out
}

/// Split `name#fragment` into `(before, decoded_fragment)`.
fn split_fragment(s: &str) -> (&str, String) {
    match s.find('#') {
        Some(i) => (&s[..i], percent_decode(&s[i + 1..])),
        None => (s, String::new()),
    }
}

/// Split `main?query` into `(main, raw_query)`.
fn split_query(s: &str) -> (&str, &str) {
    match s.find('?') {
        Some(i) => (&s[..i], &s[i + 1..]),
        None => (s, ""),
    }
}

/// `scheme://` prefix split; returns `(lowercase_scheme, rest)`.
fn split_scheme(s: &str) -> Option<(String, &str)> {
    let i = s.find("://")?;
    Some((s[..i].to_lowercase(), &s[i + 3..]))
}

/// Go `opaquePayload`: text after `://` up to first `?` or `#`.
fn opaque_payload(raw: &str) -> String {
    let Some(i) = raw.find("://") else {
        return String::new();
    };
    let rest = &raw[i + 3..];
    let end = rest.find(['?', '#']).unwrap_or(rest.len());
    rest[..end].trim().to_string()
}

struct Authority {
    userinfo: Option<(String, Option<String>)>,
    host: Option<String>,
    port: Option<String>,
}

/// Parse `[userinfo@]host[:port]` with IPv6 bracket handling.
fn parse_authority(authority: &str) -> Authority {
    let (userinfo, hostport) = match authority.rsplit_once('@') {
        Some((u, h)) => (Some(u), h),
        None => (None, authority),
    };
    let userinfo = userinfo.map(|u| match u.split_once(':') {
        Some((user, pass)) => (percent_decode(user), Some(percent_decode(pass))),
        None => (percent_decode(u), None),
    });
    let (host, port) = if let Some(rest) = hostport.strip_prefix('[') {
        // IPv6 literal: [::1]:443
        match rest.split_once(']') {
            Some((h, after)) => {
                let port = after.strip_prefix(':').map(|p| p.to_string());
                (Some(percent_decode(h)), port)
            }
            None => (Some(percent_decode(rest)), None),
        }
    } else {
        match hostport.rsplit_once(':') {
            Some((h, p)) if !p.is_empty() && p.bytes().all(|c| c.is_ascii_digit()) => {
                (Some(percent_decode(h)), Some(p.to_string()))
            }
            _ => (Some(percent_decode(hostport)), None),
        }
    };
    Authority {
        userinfo,
        host: host.filter(|h| !h.is_empty()),
        port,
    }
}

fn set_server_port(fields: &mut Map<String, Value>, auth: &Authority) {
    if let Some(h) = &auth.host {
        put_field(fields, "server", &Value::String(h.clone()), false);
    }
    if let Some(p) = &auth.port {
        put_field(fields, "port", &Value::String(p.clone()), true);
    }
}

fn copy_query(fields: &mut Map<String, Value>, pairs: &[(String, String)]) {
    for (k, v) in pairs {
        let nk = norm_key(k);
        match nk.as_str() {
            "encryption" => continue,
            "security" => {
                let sec = v.to_lowercase();
                if sec != "none" && !sec.is_empty() {
                    put_field_n(fields, "tls", &Value::Bool(true), false);
                }
                continue;
            }
            "sni" | "peer" => {
                put_field_n(fields, "servername", &Value::String(v.clone()), true);
                put_field_n(fields, "sni", &Value::String(v.clone()), true);
                continue;
            }
            _ => {}
        }
        let target = query_key_alias(&nk).map(|s| s.to_string()).unwrap_or(nk);
        put_field_n(fields, &target, &Value::String(v.clone()), true);
    }
}

fn parse_userinfo(sp: &mut ProxySpec, auth: &Authority) {
    let Some((user, pass)) = &auth.userinfo else {
        return;
    };
    match sp.kind.as_str() {
        "vless" => put_field(&mut sp.fields, "uuid", &Value::String(user.clone()), false),
        "trojan" | "hysteria2" | "anytls" => {
            put_field(&mut sp.fields, "password", &Value::String(user.clone()), false)
        }
        "tuic" => {
            put_field(&mut sp.fields, "uuid", &Value::String(user.clone()), false);
            if let Some(p) = pass
                && !p.is_empty()
            {
                put_field(&mut sp.fields, "password", &Value::String(p.clone()), false);
            }
        }
        "wireguard" => put_field(
            &mut sp.fields,
            "private-key",
            &Value::String(user.clone()),
            false,
        ),
        "socks5" | "http" => {
            put_field(
                &mut sp.fields,
                "username",
                &Value::String(user.clone()),
                false,
            );
            if let Some(p) = pass
                && !p.is_empty()
            {
                put_field(&mut sp.fields, "password", &Value::String(p.clone()), false);
            }
        }
        _ => {}
    }
}

fn field_string(v: Option<&Value>) -> String {
    match v {
        Some(Value::String(s)) => s.clone(),
        _ => String::new(),
    }
}

/// Fold flat query keys (`path`, `host`, `grpc-service-name`) into the nested
/// options block mihomo reads (Go `normalizeTransport`).
fn normalize_transport(fields: &mut Map<String, Value>) {
    let netw = field_string(fields.get("network")).trim().to_lowercase();
    match netw.as_str() {
        "ws" | "websocket" => {
            let path = field_string(fields.get("path"));
            let host = field_string(fields.get("host"));
            if path.is_empty() && host.is_empty() {
                return;
            }
            let mut opts = match fields.get("ws-opts") {
                Some(Value::Object(o)) => o.clone(),
                _ => Map::new(),
            };
            if !path.is_empty() && !opts.contains_key("path") {
                opts.insert("path".into(), Value::String(path));
            }
            if !host.is_empty() {
                let mut headers = match opts.get("headers") {
                    Some(Value::Object(o)) => o.clone(),
                    _ => Map::new(),
                };
                if !headers.contains_key("Host") {
                    headers.insert("Host".into(), Value::String(host));
                }
                opts.insert("headers".into(), Value::Object(headers));
            }
            fields.insert("ws-opts".into(), Value::Object(opts));
            fields.remove("path");
            fields.remove("host");
        }
        "grpc" => {
            let svc = field_string(fields.get("grpc-service-name"));
            if svc.is_empty() {
                return;
            }
            let mut opts = match fields.get("grpc-opts") {
                Some(Value::Object(o)) => o.clone(),
                _ => Map::new(),
            };
            if !opts.contains_key("grpc-service-name") {
                opts.insert("grpc-service-name".into(), Value::String(svc));
            }
            fields.insert("grpc-opts".into(), Value::Object(opts));
            fields.remove("grpc-service-name");
        }
        "h2" | "http" => {
            let path = field_string(fields.get("path"));
            let host = field_string(fields.get("host"));
            if path.is_empty() && host.is_empty() {
                return;
            }
            let mut opts = match fields.get("h2-opts") {
                Some(Value::Object(o)) => o.clone(),
                _ => Map::new(),
            };
            if !path.is_empty() && !opts.contains_key("path") {
                opts.insert("path".into(), Value::String(path));
            }
            if !host.is_empty() && !opts.contains_key("host") {
                opts.insert(
                    "host".into(),
                    Value::Array(vec![Value::String(host)]),
                );
            }
            fields.insert("h2-opts".into(), Value::Object(opts));
            fields.remove("path");
            fields.remove("host");
        }
        "xhttp" | "splithttp" => {
            let path = field_string(fields.get("path"));
            let host = field_string(fields.get("host"));
            let mode = field_string(fields.get("mode"));
            let pad = field_string(fields.get("x-padding-bytes"));
            let no_grpc = fields.get("no-grpc-header").cloned();
            if path.is_empty() && host.is_empty() && mode.is_empty() && pad.is_empty() && no_grpc.is_none() {
                return;
            }
            let mut opts = match fields.get("xhttp-opts") {
                Some(Value::Object(o)) => o.clone(),
                _ => Map::new(),
            };
            if !path.is_empty() && !opts.contains_key("path") {
                opts.insert("path".into(), Value::String(path));
            }
            if !host.is_empty() && !opts.contains_key("host") {
                opts.insert("host".into(), Value::String(host));
            }
            if !mode.is_empty() && !opts.contains_key("mode") {
                opts.insert("mode".into(), Value::String(mode));
            }
            if !pad.is_empty() && !opts.contains_key("x-padding-bytes") {
                opts.insert("x-padding-bytes".into(), Value::String(pad));
            }
            if let Some(ng) = no_grpc && !opts.contains_key("no-grpc-header") {
                opts.insert("no-grpc-header".into(), ng);
            }
            fields.insert("xhttp-opts".into(), Value::Object(opts));
            fields.remove("path");
            fields.remove("host");
            fields.remove("mode");
            fields.remove("x-padding-bytes");
            fields.remove("no-grpc-header");
        }
        _ => {}
    }
}

fn parse_hierarchical(sp: &mut ProxySpec, raw: &str, fragment: String, main: &str, query: &str) {
    sp.name = fragment;
    // authority ends at first '/'
    let authority = match main.find('/') {
        Some(i) => &main[..i],
        None => main,
    };
    let _ = raw;
    let auth = parse_authority(authority);
    set_server_port(&mut sp.fields, &auth);
    copy_query(&mut sp.fields, &parse_query(query));
    normalize_transport(&mut sp.fields);
    parse_userinfo(sp, &auth);
}

fn parse_plugin(sp: &mut ProxySpec, p: &str) {
    let mut seg = p.split(';');
    let name = seg.next().unwrap_or("");
    put_field(&mut sp.fields, "plugin", &Value::String(name.to_string()), false);
    let mut opts = Map::new();
    for kv in seg {
        if let Some((k, v)) = kv.split_once('=')
            && !k.is_empty()
        {
            opts.insert(k.to_string(), Value::String(v.to_string()));
        }
    }
    if !opts.is_empty() {
        sp.fields
            .insert("plugin-opts".into(), Value::Object(opts));
    }
}

fn parse_ss(sp: &mut ProxySpec, raw: &str, fragment: String, main: &str, query: &str) {
    sp.name = fragment;
    let pairs = parse_query(query);
    copy_query(&mut sp.fields, &pairs);
    if let Some((_, p)) = pairs.iter().find(|(k, _)| k == "plugin")
        && !p.is_empty()
    {
        parse_plugin(sp, p);
    }
    let authority = match main.find('/') {
        Some(i) => &main[..i],
        None => main,
    };
    let auth = parse_authority(authority);
    if let Some((user, pass)) = &auth.userinfo {
        // SIP002: ss://base64(method:password)@host:port
        let (method, password) = match pass {
            Some(p) => (user.clone(), p.clone()),
            None => match decode_b64(user) {
                Ok(dec) => {
                    let s = String::from_utf8_lossy(&dec).into_owned();
                    if let Some((m, pw)) = s.split_once(':') {
                        (m.to_string(), pw.to_string())
                    } else if let Some((m, pw)) = user.split_once(':') {
                        (m.to_string(), pw.to_string())
                    } else {
                        (user.clone(), String::new())
                    }
                }
                Err(_) => match user.split_once(':') {
                    Some((m, pw)) => (m.to_string(), pw.to_string()),
                    None => (user.clone(), String::new()),
                },
            },
        };
        put_field(&mut sp.fields, "cipher", &Value::String(method), false);
        put_field(&mut sp.fields, "password", &Value::String(password), false);
        set_server_port(&mut sp.fields, &auth);
        return;
    }
    // Legacy: ss://base64(method:password@host:port)
    let mut pl = opaque_payload(raw);
    if !query.is_empty()
        && let Some(stripped) = pl.strip_suffix('/')
    {
        pl = stripped.to_string();
    }
    let Ok(dec) = decode_b64(&pl) else {
        // parse_ss returns the decode error; signal via an error field-free path
        sp.fields
            .insert("__error__".into(), Value::String("invalid base64".into()));
        return;
    };
    let text = String::from_utf8_lossy(&dec).into_owned();
    let Some(at) = text.rfind('@') else {
        sp.fields
            .insert("__error__".into(), Value::String("bad ss payload: missing @".into()));
        return;
    };
    let cred = &text[..at];
    let dest = &text[at + 1..];
    let Some((m, pw)) = cred.split_once(':') else {
        sp.fields
            .insert("__error__".into(), Value::String("bad ss credential".into()));
        return;
    };
    put_field(&mut sp.fields, "cipher", &Value::String(m.to_string()), false);
    put_field(&mut sp.fields, "password", &Value::String(pw.to_string()), false);
    let (host, port) = if let Some(rest) = dest.strip_prefix('[') {
        match rest.split_once(']') {
            Some((h, after)) => (h.to_string(), after.trim_start_matches(':').to_string()),
            None => (dest.to_string(), String::new()),
        }
    } else if let Some((h, p)) = dest.rsplit_once(':') {
        (h.to_string(), p.to_string())
    } else {
        sp.fields
            .insert("__error__".into(), Value::String("bad ss server".into()));
        return;
    };
    put_field(&mut sp.fields, "server", &Value::String(host), false);
    put_field(&mut sp.fields, "port", &Value::String(port), true);
}

fn parse_ssr(sp: &mut ProxySpec, raw: &str, fragment: String) {
    let pl = opaque_payload(raw);
    let Ok(dec) = decode_b64(&pl) else {
        sp.fields
            .insert("__error__".into(), Value::String("invalid base64".into()));
        return;
    };
    let text = String::from_utf8_lossy(&dec).into_owned();
    let (main_part, params) = match text.find("/?") {
        Some(i) => (text[..i].to_string(), text[i + 2..].to_string()),
        None => (text.clone(), String::new()),
    };
    let mut remarks = String::new();
    if !params.is_empty() {
        let pq = parse_query(&params);
        let get = |key: &str| -> Option<String> {
            pq.iter().find(|(k, _)| k == key).map(|(_, v)| v.clone())
        };
        if let Some(v) = get("obfsparam")
            && !v.is_empty()
        {
            let v = match decode_b64(&v) {
                Ok(d) => String::from_utf8_lossy(&d).into_owned(),
                Err(_) => v,
            };
            put_field(&mut sp.fields, "obfs-param", &Value::String(v), false);
        }
        if let Some(v) = get("protoparam")
            && !v.is_empty()
        {
            let v = match decode_b64(&v) {
                Ok(d) => String::from_utf8_lossy(&d).into_owned(),
                Err(_) => v,
            };
            put_field(&mut sp.fields, "protocol-param", &Value::String(v), false);
        }
        if let Some(v) = get("remarks")
            && !v.is_empty()
        {
            remarks = match decode_b64(&v) {
                Ok(d) => String::from_utf8_lossy(&d).into_owned(),
                Err(_) => v,
            };
        }
    }
    sp.name = if remarks.is_empty() { fragment } else { remarks };
    let parts: Vec<&str> = main_part.split(':').collect();
    if parts.len() < 6 {
        sp.fields
            .insert("__error__".into(), Value::String("bad ssr payload".into()));
        return;
    }
    let n = parts.len();
    let server = parts[..n - 5].join(":");
    let port = parts[n - 5];
    let protocol = parts[n - 4];
    let cipher = parts[n - 3];
    let obfs = parts[n - 2];
    let passb64 = parts[n - 1];
    let password = match decode_b64(passb64) {
        Ok(d) => String::from_utf8_lossy(&d).into_owned(),
        Err(_) => passb64.to_string(),
    };
    put_field(&mut sp.fields, "server", &Value::String(server), false);
    put_field(&mut sp.fields, "port", &Value::String(port.to_string()), true);
    put_field(&mut sp.fields, "protocol", &Value::String(protocol.to_string()), false);
    put_field(&mut sp.fields, "cipher", &Value::String(cipher.to_string()), false);
    put_field(&mut sp.fields, "obfs", &Value::String(obfs.to_string()), false);
    put_field(&mut sp.fields, "password", &Value::String(password), false);
}

fn vmess_from_json(sp: &mut ProxySpec, m: &Map<String, Value>) -> String {
    let mut name = String::new();
    for (k, v) in m {
        let nk = norm_key(k);
        if nk == "ps" {
            name = to_str(Some(v));
            continue;
        }
        if nk == "tls" {
            let b = match v {
                Value::Bool(b) => *b,
                Value::String(s) => s == "tls" || s == "true" || s == "1",
                Value::Number(n) => n.as_f64().unwrap_or(0.0) != 0.0,
                _ => false,
            };
            put_field_n(&mut sp.fields, "tls", &Value::Bool(b), false);
            continue;
        }
        let target = match vmess_json_alias(&nk) {
            Some("") => continue,
            Some(a) => a.to_string(),
            None => k.clone(),
        };
        put_field(&mut sp.fields, &target, v, true);
    }
    name
}

fn parse_vmess(sp: &mut ProxySpec, raw: &str, fragment: String, main: &str, query: &str) {
    let pl = opaque_payload(raw);
    if let Ok(dec) = decode_b64(&pl)
        && let Ok(Value::Object(m)) = serde_json::from_slice::<Value>(&dec)
        && !m.is_empty()
    {
        let mut name = vmess_from_json(sp, &m);
        if name.is_empty() {
            name = fragment;
        }
        sp.name = name;
        return;
    }
    sp.name = fragment;
    let authority = match main.find('/') {
        Some(i) => &main[..i],
        None => main,
    };
    let auth = parse_authority(authority);
    set_server_port(&mut sp.fields, &auth);
    copy_query(&mut sp.fields, &parse_query(query));
    if let Some((user, _)) = &auth.userinfo {
        put_field(&mut sp.fields, "uuid", &Value::String(user.clone()), false);
    }
}

fn short_uri(s: &str) -> String {
    // Drop userinfo so credentials never leak into error messages.
    let mut out = s.to_string();
    if let Some((scheme, rest)) = split_scheme(s) {
        let (main, frag) = split_fragment(rest);
        let (main, q) = split_query(main);
        let (_, hostpart) = match main.rsplit_once('@') {
            Some((_, h)) => (Some(()), h),
            None => (None, main),
        };
        out = format!("{scheme}://{hostpart}");
        if !q.is_empty() {
            out.push('?');
            out.push_str(q);
        }
        if !frag.is_empty() {
            out.push('#');
            out.push_str(&frag);
        }
    }
    if out.chars().count() > 120 {
        let truncated: String = out.chars().take(120).collect();
        format!("{truncated}...")
    } else {
        out
    }
}

/// Parse a single share link into a [`ProxySpec`] (Go `ParseNodeURI`).
pub fn parse_node_uri(s: &str) -> Result<ProxySpec, String> {
    let orig = s;
    let s = s.trim();
    if s.is_empty() {
        return Err(format!("{}: empty uri", short_uri(orig)));
    }
    let Some((scheme, rest)) = split_scheme(s) else {
        return Err(format!(
            "{}: unsupported scheme \"\"",
            short_uri(orig)
        ));
    };
    if !is_supported_scheme(&scheme) {
        return Err(format!(
            "{}: unsupported scheme \"{scheme}\"",
            short_uri(orig)
        ));
    }
    let mut sp = ProxySpec::new();
    match scheme.as_str() {
        "hy2" => sp.kind = "hysteria2".into(),
        "https" => {
            sp.kind = "http".into();
            put_field_n(&mut sp.fields, "tls", &Value::Bool(true), false);
        }
        other => sp.kind = other.to_string(),
    }
    let (before, fragment) = split_fragment(rest);
    let (main, query) = split_query(before);
    match sp.kind.as_str() {
        "ss" => parse_ss(&mut sp, orig, fragment, main, query),
        "ssr" => parse_ssr(&mut sp, orig, fragment),
        "vmess" => parse_vmess(&mut sp, orig, fragment, main, query),
        _ => parse_hierarchical(&mut sp, orig, fragment, main, query),
    }
    if let Some(Value::String(err)) = sp.fields.remove("__error__") {
        return Err(format!("{}: {err}", short_uri(orig)));
    }
    if to_str(sp.fields.get("server")).is_empty() {
        return Err(format!("{}: missing server", short_uri(orig)));
    }
    Ok(sp)
}

// ---------------------------------------------------------------------------
// Subscription parsing
// ---------------------------------------------------------------------------

fn single_url(text: &str) -> Option<String> {
    if text.contains('\n') || text.contains('\r') {
        return None;
    }
    let lo = text.to_lowercase();
    if !lo.starts_with("http://") && !lo.starts_with("https://") {
        return None;
    }
    let u = url::Url::parse(text).ok()?;
    if u.host_str().is_none_or(|h| h.is_empty()) {
        return None;
    }
    if !u.username().is_empty() || u.password().is_some() {
        return None;
    }
    Some(text.to_string())
}

fn split_lines(s: &str) -> Vec<String> {
    s.split('\n')
        .map(|l| l.trim())
        .filter(|l| !l.is_empty())
        .map(|l| l.to_string())
        .collect()
}

fn has_supported_scheme(line: &str) -> bool {
    match line.find("://") {
        Some(i) if i > 0 => is_supported_scheme(&line[..i].to_lowercase()),
        _ => false,
    }
}

fn looks_like_uri_list(b: &[u8]) -> Option<Vec<String>> {
    let s = std::str::from_utf8(b).ok()?;
    for r in s.chars() {
        if (r as u32) < 0x20 && r != '\n' && r != '\r' && r != '\t' {
            return None;
        }
    }
    let out: Vec<String> = split_lines(s)
        .into_iter()
        .filter(|l| has_supported_scheme(l))
        .collect();
    if out.is_empty() { None } else { Some(out) }
}

fn parse_uri_lines(lines: &[String]) -> Result<Vec<ProxySpec>, String> {
    let mut out = Vec::new();
    let mut first_err: Option<String> = None;
    for l in lines {
        if !has_supported_scheme(l) {
            continue;
        }
        match parse_node_uri(l) {
            Ok(sp) => out.push(sp),
            Err(e) => {
                if first_err.is_none() {
                    first_err = Some(e);
                }
            }
        }
    }
    if out.is_empty() {
        return Err(first_err.unwrap_or_else(|| "no valid proxy uri".into()));
    }
    Ok(out)
}

fn spec_from_map(m: &Map<String, Value>) -> ProxySpec {
    let mut sp = ProxySpec::new();
    for (k, v) in m {
        let nk = norm_key(k);
        if nk == "name" {
            sp.name = to_str(Some(v));
            continue;
        }
        if nk == "type" {
            sp.kind = to_str(Some(v)).to_lowercase();
            continue;
        }
        put_field(&mut sp.fields, k, v, false);
    }
    sp
}

fn finalize(mut proxies: Vec<ProxySpec>) -> Vec<ProxySpec> {
    let mut used: HashSet<String> = HashSet::new();
    for p in proxies.iter_mut() {
        let raw = p.name.clone();
        let cc = country_from_name(&raw);
        if !cc.is_empty() {
            p.cc = cc;
        }
        let (mut raw, _) = strip_flag_emoji(&raw);
        if raw.is_empty() {
            raw = to_str(p.fields.get("server"));
        }
        if raw.is_empty() {
            raw = p.kind.clone();
        }
        if raw.is_empty() {
            raw = "Node".into();
        }
        p.name = safe_proxy_name("", &raw, &mut used);
        if p.cc.is_empty() {
            p.cc = country_from_name(&p.name);
        }
    }
    proxies
}

fn yaml_to_json(v: &serde_yaml::Value) -> Value {
    match v {
        serde_yaml::Value::Null => Value::Null,
        serde_yaml::Value::Bool(b) => Value::Bool(*b),
        serde_yaml::Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                Value::Number(Number::from(i))
            } else if let Some(u) = n.as_u64() {
                Value::Number(Number::from(u))
            } else if let Some(f) = n.as_f64() {
                Value::Number(Number::from(f as i64))
            } else {
                Value::Null
            }
        }
        serde_yaml::Value::String(s) => Value::String(s.clone()),
        serde_yaml::Value::Sequence(a) => Value::Array(a.iter().map(yaml_to_json).collect()),
        serde_yaml::Value::Mapping(m) => {
            let mut out = Map::new();
            for (k, vv) in m {
                out.insert(to_str(Some(&yaml_to_json(k))), yaml_to_json(vv));
            }
            Value::Object(out)
        }
        serde_yaml::Value::Tagged(t) => yaml_to_json(&t.value),
    }
}

/// Parse a Sing-Box JSON config containing an `outbounds` array into `ProxySpec` entries.
fn parse_singbox_json(text: &str) -> Option<Vec<ProxySpec>> {
    if !text.trim_start().starts_with('{') {
        return None;
    }
    let val: Value = serde_json::from_str(text).ok()?;
    let outbounds = val.as_object()?.get("outbounds")?.as_array()?;
    let mut out = Vec::new();
    for item in outbounds {
        let Some(obj) = item.as_object() else { continue };
        let sb_type = to_str(obj.get("type")).trim().to_ascii_lowercase();
        if matches!(
            sb_type.as_str(),
            "" | "direct" | "block" | "dns" | "selector" | "urltest" | "none"
        ) {
            continue;
        }
        let kind = match sb_type.as_str() {
            "shadowsocks" => "ss",
            "socks" => "socks5",
            "vmess" | "vless" | "trojan" | "hysteria2" | "tuic" | "wireguard" | "anytls"
            | "http" => sb_type.as_str(),
            _ => continue,
        };
        let mut sp = ProxySpec::new();
        sp.kind = kind.to_string();
        sp.name = to_str(obj.get("tag"));
        if let Some(s) = obj.get("server") {
            put_field(&mut sp.fields, "server", s, false);
        }
        if let Some(p) = obj.get("server_port") {
            put_field(&mut sp.fields, "port", p, true);
        }
        if to_str(sp.fields.get("server")).is_empty() {
            continue;
        }
        if let Some(v) = obj.get("uuid") {
            put_field(&mut sp.fields, "uuid", v, false);
        }
        if let Some(v) = obj.get("password") {
            put_field(&mut sp.fields, "password", v, false);
        }
        if let Some(v) = obj.get("method") {
            put_field(&mut sp.fields, "cipher", v, false);
        }
        if kind == "vmess" {
            if let Some(v) = obj.get("security") {
                put_field(&mut sp.fields, "cipher", v, false);
            }
            if let Some(v) = obj.get("alter_id") {
                put_field(&mut sp.fields, "alterId", v, true);
            }
        }
        for (src, dst, is_int, is_bool) in [
            ("flow", "flow", false, false),
            ("username", "username", false, false),
            ("congestion_control", "congestion-controller", false, false),
            ("udp_relay_mode", "udp-relay-mode", false, false),
            ("zero_rtt_handshake", "reduce-rtt", false, true),
            ("plugin", "plugin", false, false),
            ("private_key", "private-key", false, false),
            ("peer_public_key", "public-key", false, false),
            ("pre_shared_key", "pre-shared-key", false, false),
            ("mtu", "mtu", true, false),
        ] {
            if let Some(v) = obj.get(src) {
                let _ = is_int;
                put_field(&mut sp.fields, dst, v, is_int || is_bool);
            }
        }
        if let Some(Value::String(po)) = obj.get("plugin_opts")
            && !po.trim().is_empty()
        {
            let mut opts = Map::new();
            for kv in po.split(';') {
                if let Some((k, v)) = kv.split_once('=')
                    && !k.is_empty()
                {
                    opts.insert(k.to_string(), Value::String(v.to_string()));
                }
            }
            if !opts.is_empty() {
                sp.fields.insert("plugin-opts".into(), Value::Object(opts));
            }
        }
        if let Some(Value::Object(obfs)) = obj.get("obfs") {
            let ot = to_str(obfs.get("type"));
            if !ot.is_empty() {
                put_field(&mut sp.fields, "obfs", &Value::String(ot), false);
            }
            if let Some(opw) = obfs.get("password") {
                put_field(&mut sp.fields, "obfs-password", opw, false);
            }
        }
        if let Some(u) = obj.get("up_mbps").and_then(|v| v.as_u64())
            && u > 0
        {
            put_field(&mut sp.fields, "up", &Value::String(format!("{u} Mbps")), false);
        }
        if let Some(d) = obj.get("down_mbps").and_then(|v| v.as_u64())
            && d > 0
        {
            put_field(&mut sp.fields, "down", &Value::String(format!("{d} Mbps")), false);
        }
        if let Some(Value::Array(addrs)) = obj.get("local_address") {
            for a in addrs {
                let s = to_str(Some(a));
                if s.contains(':') {
                    put_field(&mut sp.fields, "ipv6", &Value::String(s), false);
                } else if !s.is_empty() {
                    put_field(&mut sp.fields, "ip", &Value::String(s), false);
                }
            }
        }
        if let Some(v) = obj.get("reserved") {
            put_field(&mut sp.fields, "reserved", v, false);
        }
        // TLS + uTLS + REALITY
        if let Some(Value::Object(tls)) = obj.get("tls")
            && tls.get("enabled").and_then(|v| v.as_bool()).unwrap_or(false)
        {
            put_field(&mut sp.fields, "tls", &Value::Bool(true), false);
            if let Some(sn) = tls.get("server_name") {
                let key = if matches!(kind, "trojan" | "hysteria2" | "tuic" | "anytls") {
                    "sni"
                } else {
                    "servername"
                };
                put_field(&mut sp.fields, key, sn, false);
            }
            if let Some(ins) = tls.get("insecure") {
                put_field(&mut sp.fields, "skip-cert-verify", ins, true);
            }
            if let Some(alpn) = tls.get("alpn") {
                put_field(&mut sp.fields, "alpn", alpn, false);
            }
            if let Some(Value::Object(utls)) = tls.get("utls")
                && let Some(fp) = utls.get("fingerprint")
            {
                put_field(&mut sp.fields, "client-fingerprint", fp, false);
            }
            if let Some(Value::Object(real)) = tls.get("reality")
                && real.get("enabled").and_then(|v| v.as_bool()).unwrap_or(false)
            {
                let mut ro = Map::new();
                if let Some(pk) = real.get("public_key") {
                    ro.insert("public-key".into(), pk.clone());
                }
                if let Some(sid) = real.get("short_id") {
                    ro.insert("short-id".into(), sid.clone());
                }
                if !ro.is_empty() {
                    sp.fields.insert("reality-opts".into(), Value::Object(ro));
                }
            }
        }
        // Transport (ws / grpc / http(h2) / httpupgrade / xhttp)
        if let Some(Value::Object(tr)) = obj.get("transport") {
            let tt = to_str(tr.get("type")).trim().to_ascii_lowercase();
            match tt.as_str() {
                "ws" | "websocket" => {
                    put_field(&mut sp.fields, "network", &Value::String("ws".into()), false);
                    let mut opts = Map::new();
                    if let Some(p) = tr.get("path") {
                        opts.insert("path".into(), p.clone());
                    }
                    if let Some(Value::Object(h)) = tr.get("headers") {
                        opts.insert("headers".into(), Value::Object(h.clone()));
                    }
                    if !opts.is_empty() {
                        sp.fields.insert("ws-opts".into(), Value::Object(opts));
                    }
                }
                "httpupgrade" => {
                    put_field(
                        &mut sp.fields,
                        "network",
                        &Value::String("httpupgrade".into()),
                        false,
                    );
                    let mut opts = Map::new();
                    if let Some(p) = tr.get("path") {
                        opts.insert("path".into(), p.clone());
                    }
                    if let Some(Value::Object(h)) = tr.get("headers") {
                        opts.insert("headers".into(), Value::Object(h.clone()));
                    } else if let Some(h) = tr.get("host") {
                        let mut hm = Map::new();
                        hm.insert("Host".into(), h.clone());
                        opts.insert("headers".into(), Value::Object(hm));
                    }
                    if !opts.is_empty() {
                        sp.fields.insert("ws-opts".into(), Value::Object(opts));
                    }
                }
                "grpc" => {
                    put_field(&mut sp.fields, "network", &Value::String("grpc".into()), false);
                    if let Some(svc) = tr.get("service_name") {
                        let mut opts = Map::new();
                        opts.insert("grpc-service-name".into(), svc.clone());
                        sp.fields.insert("grpc-opts".into(), Value::Object(opts));
                    }
                }
                "http" | "h2" => {
                    put_field(&mut sp.fields, "network", &Value::String("h2".into()), false);
                    let mut opts = Map::new();
                    if let Some(p) = tr.get("path") {
                        opts.insert("path".into(), p.clone());
                    }
                    if let Some(h) = tr.get("host") {
                        let arr = match h {
                            Value::Array(_) => h.clone(),
                            Value::String(s) => Value::Array(vec![Value::String(s.clone())]),
                            _ => Value::Null,
                        };
                        if !arr.is_null() {
                            opts.insert("host".into(), arr);
                        }
                    }
                    if !opts.is_empty() {
                        sp.fields.insert("h2-opts".into(), Value::Object(opts));
                    }
                }
                "xhttp" | "splithttp" => {
                    put_field(&mut sp.fields, "network", &Value::String("xhttp".into()), false);
                    let mut opts = Map::new();
                    if let Some(p) = tr.get("path") {
                        opts.insert("path".into(), p.clone());
                    }
                    if let Some(h) = tr.get("host") {
                        opts.insert("host".into(), h.clone());
                    }
                    if let Some(m) = tr.get("mode") {
                        opts.insert("mode".into(), m.clone());
                    }
                    if !opts.is_empty() {
                        sp.fields.insert("xhttp-opts".into(), Value::Object(opts));
                    }
                }
                _ => {}
            }
        }
        if matches!(kind, "vless" | "vmess" | "trojan" | "ss") && !sp.fields.contains_key("udp") {
            put_field(&mut sp.fields, "udp", &Value::Bool(true), false);
        }
        out.push(sp);
    }
    if out.is_empty() {
        None
    } else {
        Some(finalize(out))
    }
}

/// Auto-detect the subscription shape (Clash YAML / Sing-Box JSON / base64 URI list / plain
/// URI list / single http URL) and parse it (Go `ParseSubscription`).
pub fn parse_subscription(raw: &[u8]) -> Result<ParsedInput, String> {
    parse_subscription_depth(raw, 0)
}

fn parse_subscription_depth(raw: &[u8], depth: u32) -> Result<ParsedInput, String> {
    if depth > 3 {
        return Err("parse subscription: too many nested url subscriptions".into());
    }
    if raw.is_empty() {
        return Err("parse subscription: empty input".into());
    }
    if raw.len() > MAX_SUBSCRIPTION_BYTES {
        return Err(format!(
            "parse subscription: input exceeds {MAX_SUBSCRIPTION_BYTES} bytes"
        ));
    }
    let text = String::from_utf8_lossy(raw).trim().to_string();
    if text.is_empty() {
        return Err("parse subscription: empty input".into());
    }
    // 1. single http(s) URL -> fetch and recurse
    if let Some(url_str) = single_url(&text) {
        let body = fetch_subscription(&url_str, DEFAULT_FETCH_TIMEOUT)?;
        let mut inner = parse_subscription_depth(&body, depth + 1)?;
        inner.source = "url".into();
        return Ok(inner);
    }
    // 2. Sing-Box JSON with an outbounds array (check before YAML since JSON is valid YAML)
    if let Some(proxies) = parse_singbox_json(&text) {
        return Ok(ParsedInput {
            source: "singbox".into(),
            proxies,
        });
    }
    // 3. Clash YAML with a proxies list
    if let Ok(y) = serde_yaml::from_str::<serde_yaml::Value>(&text)
        && let serde_yaml::Value::Mapping(top) = &y
        && let Some(proxies) = top.get(serde_yaml::Value::String("proxies".into()))
        && let Some(seq) = proxies.as_sequence()
    {
        let mut out = Vec::new();
        for it in seq {
            if let Value::Object(m) = yaml_to_json(it) {
                out.push(spec_from_map(&m));
            }
        }
        return Ok(ParsedInput {
            source: "yaml".into(),
            proxies: finalize(out),
        });
    }
    // 3. base64-decoded URI list
    if let Ok(dec) = decode_b64(&text)
        && let Some(lines) = looks_like_uri_list(&dec)
        && let Ok(proxies) = parse_uri_lines(&lines)
    {
        return Ok(ParsedInput {
            source: "base64".into(),
            proxies: finalize(proxies),
        });
    }
    // 4. plain-text URI lines
    match parse_uri_lines(&split_lines(&text)) {
        Ok(proxies) => Ok(ParsedInput {
            source: "uri".into(),
            proxies: finalize(proxies),
        }),
        Err(e) => Err(format!("parse subscription: {e}")),
    }
}

// ---------------------------------------------------------------------------
// Subscription fetching (SSRF protected)
// ---------------------------------------------------------------------------

/// Reject loopback / private / link-local / unspecified addresses.
pub fn is_blocked_ip(ip: &IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => {
            v4.is_loopback()
                || v4.is_unspecified()
                || v4.is_link_local()
                || v4.is_private()
                || v4.is_broadcast()
                || v4.is_multicast()
        }
        IpAddr::V6(v6) => {
            v6.is_loopback()
                || v6.is_unspecified()
                || (v6.segments()[0] & 0xffc0) == 0xfe80
                || (v6.segments()[0] & 0xff00) == 0xff00
                || (v6.segments()[0] & 0xfe00) == 0xfc00
        }
    }
}

fn check_host_safe(host: &str, port: u16) -> Result<(), String> {
    if let Ok(ip) = host.parse::<IpAddr>() {
        return if is_blocked_ip(&ip) {
            Err(format!(
                "fetch subscription: host \"{host}\" resolves to blocked address {ip}"
            ))
        } else {
            Ok(())
        };
    }
    let addrs: Vec<_> = (host, port)
        .to_socket_addrs()
        .map_err(|e| format!("fetch subscription: resolve \"{host}\": {e}"))?
        .collect();
    if addrs.is_empty() {
        return Err(format!("fetch subscription: no ip for \"{host}\""));
    }
    for a in addrs {
        if is_blocked_ip(&a.ip()) {
            return Err(format!(
                "fetch subscription: host \"{host}\" resolves to blocked address {}",
                a.ip()
            ));
        }
    }
    Ok(())
}

/// Fetch a subscription body: http/https only, SSRF-checked per hop, 2 MiB
/// limit, timeout, up to 3 attempts inside the total budget.
pub fn fetch_subscription(raw_url: &str, timeout: Duration) -> Result<Vec<u8>, String> {
    let timeout = if timeout.is_zero() {
        DEFAULT_FETCH_TIMEOUT
    } else {
        timeout
    };
    let deadline = Instant::now() + SUBSCRIPTION_TOTAL_TIMEOUT;
    let mut last_err = String::from("fetch subscription: no attempt made");
    for _attempt in 0..SUBSCRIPTION_MAX_ATTEMPTS {
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            break;
        }
        match fetch_once(raw_url, timeout.min(remaining)) {
            Ok(body) => return Ok(body),
            Err(e) => last_err = e,
        }
    }
    Err(last_err)
}

fn fetch_once(raw_url: &str, timeout: Duration) -> Result<Vec<u8>, String> {
    let mut current = url::Url::parse(raw_url.trim())
        .map_err(|e| format!("fetch subscription: bad url: {e}"))?;
    for _hop in 0..6 {
        match current.scheme() {
            "http" | "https" => {}
            other => {
                return Err(format!(
                    "fetch subscription: only http/https allowed, got \"{other}\""
                ));
            }
        }
        let host = current
            .host_str()
            .filter(|h| !h.is_empty())
            .ok_or_else(|| "fetch subscription: empty host".to_string())?
            .to_string();
        let port = current.port_or_known_default().unwrap_or(443);
        check_host_safe(&host, port)?;
        let agent = ureq::AgentBuilder::new()
            .timeout(timeout)
            .redirects(0)
            .user_agent("xehn/0.1 (subscription)")
            .build();
        let resp = match agent.get(current.as_str()).call() {
            Ok(r) => r,
            Err(ureq::Error::Status(code, r)) if (300..400).contains(&code) => r,
            Err(ureq::Error::Status(code, _)) => {
                return Err(format!("fetch subscription: http status {code}"));
            }
            Err(e) => return Err(format!("fetch subscription: request failed: {e}")),
        };
        let status = resp.status();
        if (300..400).contains(&status) {
            let loc = resp
                .header("location")
                .ok_or_else(|| "fetch subscription: redirect without location".to_string())?;
            current = current
                .join(loc)
                .map_err(|e| format!("fetch subscription: bad redirect: {e}"))?;
            continue;
        }
        if !(200..300).contains(&status) {
            return Err(format!("fetch subscription: http status {status}"));
        }
        let mut body = Vec::new();
        use std::io::Read;
        resp.into_reader()
            .take(MAX_FETCH_BYTES as u64 + 1)
            .read_to_end(&mut body)
            .map_err(|e| format!("fetch subscription: read body: {e}"))?;
        if body.len() > MAX_FETCH_BYTES {
            body.truncate(MAX_FETCH_BYTES);
        }
        return Ok(body);
    }
    Err("fetch subscription: too many redirects".into())
}

/// Node names to YAML proxy-spec fields helper (used by Phase 4 config tests).
pub fn fields_sorted(spec: &ProxySpec) -> BTreeMap<String, Value> {
    spec.fields
        .iter()
        .map(|(k, v)| (k.clone(), v.clone()))
        .collect()
}

/// Derive a default display name from a subscription URL: host without port,
/// falling back to the raw string (Go `subNameFromURL`).
pub fn sub_name_from_url(raw: &str) -> String {
    let trimmed = raw.trim();
    match url::Url::parse(trimmed) {
        Ok(u) => {
            let host = u.host_str().unwrap_or("");
            if host.is_empty() {
                trimmed.to_string()
            } else {
                host.to_string()
            }
        }
        Err(_) => trimmed.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_singbox_json_subscription() {
        let raw = r#"{
  "outbounds": [
    {"type": "direct", "tag": "DIRECT"},
    {"type": "block", "tag": "BLOCK"},
    {"type": "selector", "tag": "PROXY", "outbounds": ["vl-real", "tr-ws"]},
    {"type": "vless", "tag": "vl-real", "server": "1.2.3.4", "server_port": 443,
     "uuid": "11111111-2222-3333-4444-555555555555", "flow": "xtls-rprx-vision",
     "tls": {"enabled": true, "server_name": "www.microsoft.com",
             "utls": {"enabled": true, "fingerprint": "chrome"},
             "reality": {"enabled": true, "public_key": "PUBKEY", "short_id": "abcd"}}},
    {"type": "trojan", "tag": "tr-ws", "server": "2.3.4.5", "server_port": 443, "password": "pw",
     "tls": {"enabled": true, "server_name": "tr.example.com", "insecure": true},
     "transport": {"type": "ws", "path": "/w", "headers": {"Host": "tr.example.com"}}},
    {"type": "hysteria2", "tag": "hy-1", "server": "3.4.5.6", "server_port": 8443, "password": "hp",
     "up_mbps": 50, "down_mbps": 100, "obfs": {"type": "salamander", "password": "op"},
     "tls": {"enabled": true, "server_name": "hy.example.com"}},
    {"type": "shadowsocks", "tag": "ss-1", "server": "4.5.6.7", "server_port": 9000,
     "method": "2022-blake3-aes-128-gcm", "password": "AAAAAAAAAAAAAAAAAAAAAA=="},
    {"type": "vmess", "tag": "vm-1", "server": "5.6.7.8", "server_port": 443,
     "uuid": "11111111-2222-3333-4444-555555555555", "security": "aes-128-gcm", "alter_id": 0,
     "transport": {"type": "grpc", "service_name": "svc"}},
    {"type": "anytls", "tag": "at-1", "server": "6.7.8.9", "server_port": 19669, "password": "ap",
     "tls": {"enabled": true, "server_name": "maps.google.com", "insecure": true}},
    {"type": "vless", "tag": "vl-hu", "server": "7.8.9.10", "server_port": 443,
     "uuid": "11111111-2222-3333-4444-555555555555",
     "transport": {"type": "httpupgrade", "path": "/hu", "host": "hu.example.com"}},
    {"type": "vless", "tag": "vl-h2", "server": "8.9.10.11", "server_port": 443,
     "uuid": "11111111-2222-3333-4444-555555555555",
     "transport": {"type": "http", "path": "/h2", "host": ["h2.example.com"]}}
  ]
}"#;
        let parsed = parse_subscription(raw.as_bytes()).unwrap();
        assert_eq!(parsed.source, "singbox");
        assert_eq!(parsed.proxies.len(), 8);
        let vl = parsed.proxies.iter().find(|p| p.name == "vl-real").unwrap();
        assert_eq!(vl.kind, "vless");
        assert_eq!(vl.fields.get("servername").unwrap(), "www.microsoft.com");
        assert!(vl.fields.get("reality-opts").is_some());
        let hy = parsed.proxies.iter().find(|p| p.name == "hy-1").unwrap();
        assert_eq!(hy.fields.get("obfs").unwrap(), "salamander");
        assert_eq!(hy.fields.get("up").unwrap(), "50 Mbps");
        let ss = parsed.proxies.iter().find(|p| p.name == "ss-1").unwrap();
        assert_eq!(ss.kind, "ss");
        assert_eq!(ss.fields.get("cipher").unwrap(), "2022-blake3-aes-128-gcm");
        let at = parsed.proxies.iter().find(|p| p.name == "at-1").unwrap();
        assert_eq!(at.kind, "anytls");
        assert_eq!(at.fields.get("sni").unwrap(), "maps.google.com");
        let hu = parsed.proxies.iter().find(|p| p.name == "vl-hu").unwrap();
        assert_eq!(hu.fields.get("network").unwrap(), "httpupgrade");
        let h2 = parsed.proxies.iter().find(|p| p.name == "vl-h2").unwrap();
        assert_eq!(h2.fields.get("network").unwrap(), "h2");
        assert!(h2.fields.get("h2-opts").is_some());
    }

    #[test]
    fn parses_anytls_and_xhttp_uris() {
        let u1 = "anytls://pw123@1.2.3.4:19669?insecure=1&sni=maps.google.com#Node-AnyTLS";
        let p1 = parse_node_uri(u1).unwrap();
        assert_eq!(p1.kind, "anytls");
        assert_eq!(p1.fields.get("password").unwrap(), "pw123");
        assert_eq!(p1.fields.get("sni").unwrap(), "maps.google.com");
        assert_eq!(p1.fields.get("skip-cert-verify").unwrap(), &Value::Bool(true));

        let u2 = "vless://11111111-2222-3333-4444-555555555555@example.com:443?security=tls&sni=cdn.example.com&alpn=h2&type=xhttp&host=cdn.example.com&path=%2Fxh&mode=packet-up&no-grpc-header=true#XH";
        let p2 = parse_node_uri(u2).unwrap();
        assert_eq!(p2.kind, "vless");
        assert_eq!(p2.fields.get("network").unwrap(), "xhttp");
        let opts = p2.fields.get("xhttp-opts").unwrap().as_object().unwrap();
        assert_eq!(opts.get("path").unwrap(), "/xh");
        assert_eq!(opts.get("host").unwrap(), "cdn.example.com");
        assert_eq!(opts.get("mode").unwrap(), "packet-up");
        assert_eq!(opts.get("no-grpc-header").unwrap(), &Value::Bool(true));
    }
}

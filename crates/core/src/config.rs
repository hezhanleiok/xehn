//! mihomo config generation — port of the Go client's subscription-mode
//! renderer (`renderSubscriptionConfig`) and the shared DNS / TUN / LAN / rule
//! block builders (`writeDNSAndTun`, `routeRules`, `writeLanBlock`,
//! `dnsGuardDoHBlockRules`, `dnsServerRules`, `foreignDoHList`, …) from
//! `client.go`, `wgconf.go` and `subconfig.go`.
//!
//! Parity with the Go output is verified by `tests/config_golden.rs` against
//! fixtures generated from the Go client itself.

use std::fmt::Write as _;
use std::net::IpAddr;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::sub::ProxySpec;

pub const SUB_BASE_GROUP: &str = "SUB-BASE";
pub const SUB_EXIT_GROUP: &str = "SUB-EXIT";
const MIHOMO_PSIPHON_NAME: &str = "Psiphon";
const PSIPHON_UNDERLAY_PORT_GAP: i32 = 1;
const TUNNEL_MTU: i32 = 1280;
const TUN_PREFIX_V4: &str = "198.18.0.1/30";
const TUN_PREFIX_V6: &str = "fdfe:dcba:9876::1/126";
const WARP_DNS_V4: &str = "8.8.8.8, 1.1.1.1, 1.0.0.1";
const WARP_DNS_V6: &str = "2606:4700:4700::1111, 2606:4700:4700::1001";
const QUIC_BLOCK_RULE: &str =
    "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),(NOT,((GEOSITE,cn))),REJECT-DROP";
const QUIC_BLOCK_RULE_ALL: &str = "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP";
const CN_DNS_DOMAINS: &[&str] = &["alidns.com", "doh.pub", "dot.pub", "360.cn", "onedns.net"];
const DEFAULT_DOMESTIC_DNS: &[&str] = &["https://223.6.6.6/dns-query", "https://1.12.12.12/dns-query"];
const PLAIN_DOMESTIC_BOOTSTRAP: &[&str] = &["223.5.5.5", "119.29.29.29"];

const MODE_BYPASS: &str = "bypass";
const MODE_BLACKLIST: &str = "blacklist";
const MODE_GLOBAL: &str = "global";
const MODE_DIRECT: &str = "direct";

fn is_domestic_resolver(s: &str) -> bool {
    matches!(
        s,
        "223.5.5.5" | "223.6.6.6" | "119.29.29.29" | "182.254.116.116"
            | "114.114.114.114" | "114.114.115.115" | "180.76.76.76"
            | "2400:3200::1" | "2400:3200:baba::1"
    )
}

/// Options that drive the rendered config (mirrors the Go `options` fields the
/// render path reads).
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct RenderOptions {
    #[serde(default = "default_conn_mode")]
    pub conn_mode: String,
    #[serde(default)]
    pub mixed_port: u16,
    #[serde(default)]
    pub api_port: u16,
    #[serde(default)]
    pub allow_lan: bool,
    #[serde(default)]
    pub lan_auth: String,
    #[serde(default)]
    pub proxy_mode: String,
    #[serde(default)]
    pub domain_direct: Vec<String>,
    #[serde(default)]
    pub domain_proxy: Vec<String>,
    #[serde(default)]
    pub dns: String,
    #[serde(default)]
    pub dns_foreign_default: String,
    #[serde(default)]
    pub no_dns: bool,
    #[serde(default)]
    pub dns_leak: bool,
    #[serde(default)]
    pub tun_mode: bool,
    #[serde(default)]
    pub tun_device: String,
    #[serde(default)]
    pub mtu: i32,
    #[serde(default)]
    pub ipv6: bool,
    #[serde(default)]
    pub family: String,
    #[serde(default)]
    pub psiphon_mode: bool,
    #[serde(default)]
    pub psiphon_socks_port: i32,
    #[serde(default)]
    pub openvpn_mode: bool,
    /// Pre-rendered `openvpn` outbound YAML (already carrying `dialer-proxy`
    /// to the active subscription node) used by the subscription-mode
    /// OpenVPN exit renderer.
    #[serde(default)]
    pub openvpn_proxy_yaml: String,
    #[serde(default)]
    pub custom_proxies: Vec<ProxySpec>,
    #[serde(default)]
    pub active_proxy: String,
    #[serde(default)]
    pub geo_ready: bool,
    #[serde(default = "default_true")]
    pub geo_ip_trusted: bool,
}

fn default_conn_mode() -> String {
    "subscription".into()
}
fn default_true() -> bool {
    true
}

impl Default for RenderOptions {
    fn default() -> Self {
        Self {
            conn_mode: "subscription".into(),
            mixed_port: 7890,
            api_port: 9090,
            allow_lan: false,
            lan_auth: String::new(),
            proxy_mode: MODE_GLOBAL.into(),
            domain_direct: Vec::new(),
            domain_proxy: Vec::new(),
            dns: "8.8.8.8, 1.1.1.1".into(),
            dns_foreign_default: String::new(),
            no_dns: false,
            dns_leak: true,
            tun_mode: false,
            tun_device: String::new(),
            mtu: 0,
            ipv6: false,
            family: String::new(),
            psiphon_mode: false,
            psiphon_socks_port: 0,
            openvpn_mode: false,
            openvpn_proxy_yaml: String::new(),
            custom_proxies: Vec::new(),
            active_proxy: String::new(),
            geo_ready: false,
            geo_ip_trusted: true,
        }
    }
}

fn ip_family(o: &RenderOptions) -> &'static str {
    match o.family.as_str() {
        "v4" => "v4",
        "v6" => "v6",
        "both" => "both",
        _ => {
            if o.ipv6 {
                "v6"
            } else {
                "v4"
            }
        }
    }
}

fn mihomo_mode(o: &RenderOptions) -> &'static str {
    if o.proxy_mode == MODE_DIRECT {
        "direct"
    } else {
        "rule"
    }
}

fn conf_dns(o: &RenderOptions) -> String {
    if o.no_dns {
        return String::new();
    }
    if !o.dns.is_empty() {
        return o.dns.clone();
    }
    match ip_family(o) {
        "v6" => WARP_DNS_V6.into(),
        "both" => format!("{WARP_DNS_V4}, {WARP_DNS_V6}"),
        _ => WARP_DNS_V4.into(),
    }
}

fn conf_dns_list(o: &RenderOptions) -> Vec<String> {
    let dns = conf_dns(o);
    if dns.is_empty() {
        return Vec::new();
    }
    dns.split(',').map(|s| s.trim().to_string()).collect()
}

fn plain_ips_of(list: &[String]) -> Vec<String> {
    let mut out = Vec::new();
    for s in list {
        let addr = s.split('#').next().unwrap_or("");
        if addr.parse::<IpAddr>().is_ok() {
            out.push(addr.to_string());
        }
    }
    out
}

fn doh_host(server: &str) -> String {
    let mut s = server;
    if let Some(i) = s.find('#') {
        s = &s[..i];
    }
    if let Some(i) = s.find('?') {
        s = &s[..i];
    }
    match url::Url::parse(s.trim()) {
        Ok(u) => {
            // `url` keeps the brackets of IPv6 literals in host_str(); Go's
            // URL.Hostname() strips them, and the callers parse the result as
            // an IpAddr.
            let h = u.host_str().unwrap_or("");
            let h = h.strip_prefix('[').and_then(|x| x.strip_suffix(']')).unwrap_or(h);
            h.to_string()
        }
        Err(_) => String::new(),
    }
}

fn dns_leak_protected(o: &RenderOptions) -> bool {
    o.dns_leak && !o.no_dns && o.proxy_mode != MODE_DIRECT
}

fn active_subscription_proxy(o: &RenderOptions) -> Option<&ProxySpec> {
    if o.custom_proxies.is_empty() {
        return None;
    }
    if let Some(p) = o.custom_proxies.iter().find(|p| p.name == o.active_proxy) {
        return Some(p);
    }
    o.custom_proxies.first()
}

fn proxy_carries_udp(p: &ProxySpec) -> bool {
    if let Some(Value::Bool(false)) = p.fields.get("udp") {
        return false;
    }
    let k = p.kind.trim().to_lowercase();
    if matches!(k.as_str(), "hysteria" | "hysteria2" | "tuic" | "wireguard") {
        return true;
    }
    let udp = matches!(p.fields.get("udp"), Some(Value::Bool(true)));
    if !udp {
        return false;
    }
    if let Some(Value::String(net)) = p.fields.get("network") {
        match net.trim().to_lowercase().as_str() {
            "" | "tcp" => {}
            _ => return false,
        }
    }
    true
}

fn egress_carries_udp(o: &RenderOptions) -> bool {
    if o.psiphon_mode || o.openvpn_mode {
        return false;
    }
    if o.conn_mode == "subscription" {
        if let Some(p) = active_subscription_proxy(o) {
            return proxy_carries_udp(p);
        }
        return true;
    }
    true
}

fn private_rules() -> Vec<String> {
    [
        "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
        "IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
        "IP-CIDR,100.64.0.0/10,DIRECT,no-resolve",
        "IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
        "IP-CIDR6,fc00::/7,DIRECT,no-resolve",
        "IP-CIDR6,fe80::/10,DIRECT,no-resolve",
        "DOMAIN-SUFFIX,local,DIRECT",
        "DOMAIN-SUFFIX,lan,DIRECT",
        "DOMAIN-SUFFIX,home.arpa,DIRECT",
    ]
    .iter()
    .map(|s| s.to_string())
    .collect()
}

fn is_private_or_local(addr: &IpAddr) -> bool {
    match addr {
        IpAddr::V4(v4) => v4.is_private() || v4.is_loopback() || v4.is_link_local(),
        IpAddr::V6(v6) => {
            let seg = v6.segments();
            (seg[0] & 0xfe00) == 0xfc00 || v6.is_loopback() || (seg[0] & 0xffc0) == 0xfe80
        }
    }
}

fn is_unspecified_or_loopback(addr: &IpAddr) -> bool {
    match addr {
        IpAddr::V4(v4) => v4.is_unspecified() || v4.is_loopback(),
        IpAddr::V6(v6) => v6.is_unspecified() || v6.is_loopback(),
    }
}

fn is_domestic_dns_domain(host: &str) -> bool {
    let h = host.to_lowercase();
    let h = h.strip_suffix('.').unwrap_or(&h);
    CN_DNS_DOMAINS
        .iter()
        .any(|d| h == *d || h.ends_with(&format!(".{d}")))
}

fn has_domestic_resolver(list: &[String]) -> bool {
    list.iter().any(|s| is_domestic_resolver(s))
}

fn domestic_dns_list(o: &RenderOptions) -> Vec<String> {
    let mut out: Vec<String> = conf_dns_list(o)
        .into_iter()
        .filter(|s| is_domestic_resolver(s))
        .collect();
    if out.is_empty() && (o.dns.is_empty() || o.dns == o.dns_foreign_default) {
        return DEFAULT_DOMESTIC_DNS.iter().map(|s| s.to_string()).collect();
    }
    out.shrink_to_fit();
    out
}

fn dns_egress_group(o: &RenderOptions) -> &'static str {
    if o.conn_mode == "subscription" {
        return SUB_EXIT_GROUP;
    }
    if o.openvpn_mode {
        return "OPENVPN";
    }
    if o.psiphon_mode {
        return "PSIPHON";
    }
    "WARP"
}

fn foreign_doh_list(o: &RenderOptions, egress: &str) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    let mut seen: Vec<String> = Vec::new();
    let add = |base: String, out: &mut Vec<String>, seen: &mut Vec<String>| {
        if base.is_empty() || seen.contains(&base) {
            return;
        }
        seen.push(base.clone());
        if egress.is_empty() {
            out.push(base);
        } else {
            out.push(format!("{base}#{egress}"));
        }
    };
    for s in conf_dns_list(o) {
        if is_domestic_resolver(&s) {
            continue;
        }
        if s.starts_with("https://") || s.starts_with("tls://") {
            add(s, &mut out, &mut seen);
            continue;
        }
        if let Ok(addr) = s.parse::<IpAddr>()
            && !is_private_or_local(&addr)
            && !is_unspecified_or_loopback(&addr)
        {
            if addr.is_ipv6() {
                add(format!("https://[{addr}]/dns-query"), &mut out, &mut seen);
            } else {
                add(format!("https://{addr}/dns-query"), &mut out, &mut seen);
            }
        }
    }
    if ip_family(o) == "v6" {
        add("https://[2606:4700:4700::1111]/dns-query".into(), &mut out, &mut seen);
        add("https://[2606:4700:4700::1001]/dns-query".into(), &mut out, &mut seen);
        add("https://[2001:4860:4860::8888]/dns-query".into(), &mut out, &mut seen);
    } else {
        add("https://8.8.8.8/dns-query".into(), &mut out, &mut seen);
        add("https://1.1.1.1/dns-query".into(), &mut out, &mut seen);
        add("https://1.0.0.1/dns-query".into(), &mut out, &mut seen);
    }
    out
}

fn foreign_doh(o: &RenderOptions, egress: &str) -> String {
    foreign_doh_list(o, egress).into_iter().next().unwrap_or_default()
}

fn dns_bootstrap_list(o: &RenderOptions, egress: &str, cn: &[String]) -> Vec<String> {
    let plain = plain_ips_of(cn);
    if !plain.is_empty() {
        return plain;
    }
    if !egress_carries_udp(o) && o.proxy_mode != MODE_DIRECT {
        let intl = foreign_doh(o, egress);
        if !intl.is_empty() {
            if doh_host(&intl).parse::<IpAddr>().is_ok() {
                return Vec::new();
            }
            return PLAIN_DOMESTIC_BOOTSTRAP.iter().map(|s| s.to_string()).collect();
        }
    }
    for s in conf_dns_list(o) {
        let addr = s.split('#').next().unwrap_or("");
        if addr.parse::<IpAddr>().is_ok() {
            continue;
        }
        let host = doh_host(&s);
        if !host.is_empty() && host.parse::<IpAddr>().is_err() {
            return PLAIN_DOMESTIC_BOOTSTRAP.iter().map(|s| s.to_string()).collect();
        }
    }
    Vec::new()
}

fn dns_guard_doh_block_rules(o: &RenderOptions) -> Vec<String> {
    if !o.tun_mode || !dns_leak_protected(o) {
        return Vec::new();
    }
    let mut explicit_tls: Vec<String> = Vec::new();
    let mut scan = conf_dns_list(o);
    scan.extend(domestic_dns_list(o));
    for s in &scan {
        if (s.starts_with("https://") || s.starts_with("tls://"))
            && let Ok(u) = url::Url::parse(s)
            && let Some(host) = u.host_str()
            && !explicit_tls.contains(&host.to_string())
        {
            explicit_tls.push(host.to_string());
        }
    }
    let mut cidr_parts: Vec<String> = Vec::new();
    for ip in ["223.5.5.5", "119.29.29.29", "2400:3200::1", "2402:4e00::"] {
        if explicit_tls.iter().any(|h| h == ip) {
            continue;
        }
        if ip.contains(':') {
            cidr_parts.push(format!("(IP-CIDR6,{ip}/128,no-resolve)"));
        } else {
            cidr_parts.push(format!("(IP-CIDR,{ip}/32,no-resolve)"));
        }
    }
    if cidr_parts.is_empty() {
        return Vec::new();
    }
    let ip_expr = if cidr_parts.len() == 1 {
        cidr_parts[0].clone()
    } else {
        format!("(OR,{})", cidr_parts.join(","))
    };
    vec![format!(
        "AND,{ip_expr},(OR,(DST-PORT,443),(DST-PORT,853)),REJECT"
    )]
}

fn dns_server_rules(o: &RenderOptions, egress: &str) -> Vec<String> {
    let mut rules: Vec<String> = Vec::new();
    let mut seen: Vec<String> = Vec::new();
    let add = |entry: &str, rules: &mut Vec<String>, seen: &mut Vec<String>| {
        let raw = entry.trim().split('#').next().unwrap_or("").trim();
        if raw.is_empty() {
            return;
        }
        let mut host = raw.to_string();
        let mut addr = raw.parse::<IpAddr>().ok();
        if addr.is_none() {
            host = doh_host(raw);
            if host.is_empty() {
                return;
            }
            addr = host.parse::<IpAddr>().ok();
        }
        let rule = if let Some(a) = addr {
            let mut target = egress;
            if is_private_or_local(&a) || is_unspecified_or_loopback(&a) {
                target = "DIRECT";
            }
            if o.proxy_mode == MODE_BYPASS && is_domestic_resolver(&a.to_string()) {
                target = "DIRECT";
            }
            if a.is_ipv6() {
                format!("IP-CIDR6,{a}/128,{target}")
            } else {
                format!("IP-CIDR,{a}/32,{target}")
            }
        } else {
            let mut target = egress;
            if o.proxy_mode == MODE_BYPASS && is_domestic_dns_domain(&host) {
                target = "DIRECT";
            }
            format!("DOMAIN,{host},{target}")
        };
        if !seen.contains(&rule) {
            seen.push(rule.clone());
            rules.push(rule);
        }
    };
    for s in conf_dns_list(o) {
        add(&s, &mut rules, &mut seen);
    }
    if (o.proxy_mode == MODE_BYPASS && o.geo_ready)
        || !egress_carries_udp(o)
        || ip_family(o) == "v6"
    {
        for intl in foreign_doh_list(o, egress) {
            add(&intl, &mut rules, &mut seen);
        }
    }
    rules
}

/// Public wrapper used by the WARP / Psiphon / OpenVPN renderers so every
/// product mode shares the same preset rules (global / bypass / blacklist /
/// direct / custom) as the subscription renderer.
pub fn routing_rules_for(o: &RenderOptions, egress: &str) -> Vec<String> {
    route_rules(o, egress)
}

/// Fallback target for the final MATCH rule (DIRECT for blacklist/direct).
pub fn routing_fallback_for(o: &RenderOptions, egress: &str) -> String {
    routing_fallback(o, egress)
}

fn route_rules(o: &RenderOptions, egress: &str) -> Vec<String> {
    if o.proxy_mode == MODE_DIRECT {
        return Vec::new();
    }
    let geo = o.geo_ready;
    let geo_ip = geo && o.geo_ip_trusted;
    let mut rules: Vec<String> = Vec::new();
    if o.proxy_mode == MODE_GLOBAL {
        rules.push(QUIC_BLOCK_RULE_ALL.into());
        rules.extend(dns_guard_doh_block_rules(o));
        rules.extend(private_rules());
        return rules;
    }
    if geo {
        rules.push(QUIC_BLOCK_RULE.into());
    } else {
        rules.push(QUIC_BLOCK_RULE_ALL.into());
    }
    rules.extend(dns_guard_doh_block_rules(o));
    if dns_leak_protected(o) {
        rules.extend(dns_server_rules(o, egress));
    }
    rules.extend(private_rules());
    for d in &o.domain_proxy {
        rules.push(format!("DOMAIN-SUFFIX,{d},{egress}"));
    }
    if o.proxy_mode != MODE_BLACKLIST {
        for d in &o.domain_direct {
            rules.push(format!("DOMAIN-SUFFIX,{d},DIRECT"));
        }
    }
    if o.proxy_mode == MODE_BYPASS && geo {
        rules.push(format!("GEOSITE,google,{egress}"));
        for d in CN_DNS_DOMAINS {
            rules.push(format!("DOMAIN-SUFFIX,{d},DIRECT"));
        }
        rules.push("GEOSITE,cn,DIRECT".into());
        if geo_ip {
            rules.push("GEOIP,CN,DIRECT,no-resolve".into());
        }
        rules.push(format!("GEOSITE,geolocation-!cn,{egress}"));
    }
    rules
}

fn routing_fallback(o: &RenderOptions, egress: &str) -> String {
    if o.proxy_mode == MODE_BLACKLIST || o.proxy_mode == MODE_DIRECT {
        "DIRECT".into()
    } else {
        egress.to_string()
    }
}

fn write_lan_block(b: &mut String, o: &RenderOptions) {
    let _ = writeln!(b, "allow-lan: {}", o.allow_lan);
    if !o.allow_lan {
        b.push_str("bind-address: 127.0.0.1\n");
        return;
    }
    b.push_str("bind-address: \"*\"\n");
    if !o.lan_auth.is_empty() {
        let _ = writeln!(b, "authentication:\n  - {}", go_quote(&o.lan_auth));
    }
}

fn write_dns_and_tun(b: &mut String, o: &RenderOptions, egress: &str) {
    let dns = conf_dns_list(o);
    if !dns.is_empty() {
        b.push_str("dns:\n  enable: true\n");
        let _ = writeln!(b, "  ipv6: {}", ip_family(o) != "v4");
        let split = o.proxy_mode == MODE_BYPASS && o.geo_ready;
        let mut cn: Vec<String> = Vec::new();
        if split {
            cn = domestic_dns_list(o);
        }
        let have_cn = !cn.is_empty();
        let mut default_list = cn.clone();
        if split && dns_leak_protected(o) {
            let intl = foreign_doh_list(o, egress);
            if !intl.is_empty() {
                default_list = intl;
            }
        }
        if default_list.is_empty() {
            default_list = dns.clone();
        }
        if dns_leak_protected(o)
            && !split
            && (!egress_carries_udp(o) || ip_family(o) == "v6")
        {
            let mut intl = foreign_doh_list(o, egress);
            if !intl.is_empty() {
                if o.openvpn_mode && intl.len() > 2 {
                    intl.truncate(2);
                }
                default_list = intl;
            }
        }
        if dns_leak_protected(o) {
            b.push_str("  respect-rules: true\n");
            let boot = dns_bootstrap_list(o, egress, &cn);
            if !boot.is_empty() {
                b.push_str("  default-nameserver:\n");
                for s in &boot {
                    let _ = writeln!(b, "    - {s}");
                }
            }
            b.push_str("  proxy-server-nameserver:\n");
            let mut psn = cn.clone();
            if psn.is_empty() {
                if !egress_carries_udp(o) && o.proxy_mode != MODE_DIRECT {
                    psn = DEFAULT_DOMESTIC_DNS.iter().map(|s| s.to_string()).collect();
                } else {
                    psn = dns.clone();
                }
            }
            if !has_domestic_resolver(&psn) {
                psn = DEFAULT_DOMESTIC_DNS.iter().map(|s| s.to_string()).collect();
            }
            for s in &psn {
                let _ = writeln!(b, "    - {s}");
            }
        }
        b.push_str("  nameserver:\n");
        for s in &default_list {
            let _ = writeln!(b, "    - {s}");
        }
        if split {
            b.push_str("  nameserver-policy:\n");
            if have_cn {
                let _ = writeln!(b, "    \"geosite:cn\": {}", cn[0]);
            }
            let intl = foreign_doh(o, egress);
            if !intl.is_empty() {
                let _ = writeln!(b, "    \"geosite:geolocation-!cn\": {}", go_quote(&intl));
            }
        }
        if o.tun_mode {
            b.push_str("  listen: 127.0.0.1:1053\n");
        }
    }
    if o.tun_mode {
        let mut tun_mtu = o.mtu;
        if tun_mtu <= 0 {
            tun_mtu = TUNNEL_MTU;
        }
        let mut tun_stack = "mixed".to_string();
        if let Ok(v) = std::env::var("WARP_TUN_STACK") {
            let v = v.trim().to_lowercase();
            if matches!(v.as_str(), "gvisor" | "system" | "mixed") {
                tun_stack = v;
            }
        }
        let _ = writeln!(
            b,
            "tun:\n  enable: true\n  stack: {tun_stack}\n  mtu: {tun_mtu}\n  auto-route: true\n  auto-detect-interface: true\n  inet4-address: [{TUN_PREFIX_V4}]\n  inet6-address: [{TUN_PREFIX_V6}]"
        );
        if !o.tun_device.is_empty() {
            let _ = writeln!(b, "  device: {}", go_quote(&o.tun_device));
        }
        if dns_leak_protected(o) {
            b.push_str("  dns-hijack:\n    - any:53\n");
        }
        if o.proxy_mode != MODE_DIRECT {
            b.push_str("sniffer:\n  enable: true\n  force-dns-mapping: true\n  parse-pure-ip: true\n  override-destination: false\n  sniff:\n    HTTP:\n      ports: [80, 8080-8880]\n    TLS:\n      ports: [443, 8443]\n    QUIC:\n      ports: [443]\n");
        }
    }
}

/// Go-compatible `%q` string quoting (used for YAML scalars and map keys).
pub fn go_quote(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if c.is_control() => {
                let v = c as u32;
                if v <= 0xff {
                    let _ = write!(out, "\\x{v:02x}");
                } else if v <= 0xffff {
                    let _ = write!(out, "\\u{v:04x}");
                } else {
                    let _ = write!(out, "\\U{v:08x}");
                }
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

/// Render one whitelisted proxy field as an inline YAML scalar (Go
/// `subYAMLValue`).
pub fn sub_yaml_value(v: &Value) -> String {
    match v {
        Value::Null => "null".into(),
        Value::String(s) => go_quote(s),
        Value::Bool(b) => b.to_string(),
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                i.to_string()
            } else if let Some(f) = n.as_f64() {
                // Go strconv.FormatFloat(f, 'g', -1, 64) close enough for the
                // values that survive normalisation (integers).
                if f.fract() == 0.0 {
                    format!("{f:.0}")
                } else {
                    format!("{f}")
                }
            } else {
                n.to_string()
            }
        }
        Value::Array(a) => {
            let parts: Vec<String> = a.iter().map(sub_yaml_value).collect();
            format!("[{}]", parts.join(", "))
        }
        Value::Object(o) => {
            // serde_json::Map is a BTreeMap by default → sorted keys like Go.
            let parts: Vec<String> = o
                .iter()
                .map(|(k, vv)| format!("{}: {}", go_quote(k), sub_yaml_value(vv)))
                .collect();
            format!("{{{}}}", parts.join(", "))
        }
    }
}

fn write_proxy_specs(b: &mut String, proxies: &[ProxySpec]) {
    for p in proxies {
        let _ = writeln!(b, "  - name: {}\n    type: {}", go_quote(&p.name), go_quote(&p.kind));
        for (k, v) in &p.fields {
            let _ = writeln!(b, "    {k}: {}", sub_yaml_value(v));
        }
    }
}

fn underlay_socks_port(mixed_port: u16) -> i32 {
    mixed_port as i32 + PSIPHON_UNDERLAY_PORT_GAP
}

/// Build the subscription-mode mihomo config (Go `renderSubscriptionConfig`).
pub fn render_subscription_config(o: &RenderOptions) -> Result<String, String> {
    let mut o = o.clone();
    if o.mixed_port == 0 {
        o.mixed_port = 7890;
    }
    if o.api_port == 0 {
        o.api_port = 9090;
    }
    if o.custom_proxies.is_empty() {
        return Err("订阅模式没有可用节点，请先导入订阅链接、节点链接或配置文件".into());
    }
    if o.dns.is_empty() {
        o.dns_foreign_default = "8.8.8.8, 1.1.1.1".into();
        o.dns = o.dns_foreign_default.clone();
    }
    if o.openvpn_mode && o.openvpn_proxy_yaml.trim().is_empty() {
        return Err("订阅模式的 OpenVPN 出口缺少节点配置".into());
    }
    let base = active_subscription_proxy(&o)
        .map(|p| p.name.clone())
        .unwrap_or_default();
    let mut b = String::new();
    b.push_str("# generated by xehn (subscription mode)\n");
    let _ = writeln!(b, "mixed-port: {}", o.mixed_port);
    if o.psiphon_mode {
        let _ = writeln!(b, "socks-port: {}", underlay_socks_port(o.mixed_port));
        b.push_str("find-process-mode: always\n");
    }
    write_lan_block(&mut b, &o);
    let _ = writeln!(b, "mode: {}", mihomo_mode(&o));
    b.push_str("log-level: info\n");
    let _ = writeln!(b, "ipv6: {}", ip_family(&o) != "v4");
    let _ = writeln!(b, "external-controller: 127.0.0.1:{}", o.api_port);
    b.push_str("tcp-concurrent: true\nunified-delay: true\n");
    write_dns_and_tun(&mut b, &o, dns_egress_group(&o));
    b.push_str("proxies:\n");
    write_proxy_specs(&mut b, &o.custom_proxies);
    let mut egress = base.clone();
    if o.psiphon_mode {
        // mihomoSocksProxy + writeYAML(exit, "  ", "- ")
        let _ = writeln!(
            b,
            "  - name: {}\n    type: socks5\n    server: 127.0.0.1\n    port: {}",
            go_quote(MIHOMO_PSIPHON_NAME),
            o.psiphon_socks_port
        );
        egress = MIHOMO_PSIPHON_NAME.into();
    } else if o.openvpn_mode {
        b.push_str(&o.openvpn_proxy_yaml);
        if !o.openvpn_proxy_yaml.ends_with('\n') {
            b.push('\n');
        }
        egress = "OpenVPN Exit".into();
    }
    b.push_str("\nproxy-groups:\n");
    let _ = writeln!(
        b,
        "  - name: {SUB_BASE_GROUP}\n    type: select\n    proxies:\n      - {}",
        go_quote(&base)
    );
    let _ = writeln!(
        b,
        "  - name: {SUB_EXIT_GROUP}\n    type: select\n    proxies:\n      - {}",
        go_quote(&egress)
    );
    b.push_str("rules:\n");
    if o.psiphon_mode {
        let _ = writeln!(
            b,
            "  - IN-PORT,{},{SUB_BASE_GROUP}",
            underlay_socks_port(o.mixed_port)
        );
        b.push_str("  - PROCESS-NAME,psiphon.exe,SUB-BASE\n");
    }
    for r in route_rules(&o, SUB_EXIT_GROUP) {
        let _ = writeln!(b, "  - {r}");
    }
    let _ = writeln!(
        b,
        "  - MATCH,{}",
        routing_fallback(&o, SUB_EXIT_GROUP)
    );
    Ok(b)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::sub::ProxySpec;
    use serde_json::json;

    /// TUN mode must render the dual-stack wintun addresses (Go 1.1.64: only
    /// inet4-address left `::/0` on the physical NIC and leaked IPv6).
    #[test]
    fn tun_config_renders_dual_stack_and_dns_hijack() {
        let mut fields = serde_json::Map::new();
        fields.insert("server".into(), json!("us.example.com"));
        fields.insert("port".into(), json!(443));
        fields.insert("uuid".into(), json!("11111111-2222-3333-4444-555555555555"));
        let o = RenderOptions {
            conn_mode: "subscription".into(),
            mixed_port: 17890,
            api_port: 19090,
            proxy_mode: "global".into(),
            active_proxy: "US-Node".into(),
            tun_mode: true,
            tun_device: "XEHN".into(),
            custom_proxies: vec![ProxySpec {
                name: "US-Node".into(),
                kind: "vless".into(),
                fields,
                delay_ms: 0,
                delay_err: false,
                cc: "US".into(),
                sub_id: String::new(),
            }],
            ..RenderOptions::default()
        };
        let yaml = render_subscription_config(&o).expect("render tun config");
        assert!(yaml.contains("tun:
  enable: true"), "{yaml}");
        assert!(yaml.contains("inet4-address: [198.18.0.1/30]"), "{yaml}");
        assert!(
            yaml.contains("inet6-address: [fdfe:dcba:9876::1/126]"),
            "{yaml}"
        );
        assert!(yaml.contains("auto-route: true"), "{yaml}");
        assert!(yaml.contains("device: \"XEHN\""), "{yaml}");
        assert!(yaml.contains("dns-hijack:
    - any:53"), "{yaml}");
        assert!(yaml.contains("listen: 127.0.0.1:1053"), "{yaml}");
    }
}

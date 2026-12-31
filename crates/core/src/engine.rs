//! Engine facade: builds the unified outbound layer with the four exits.

use std::path::PathBuf;
use std::time::Duration;

use crate::config::{RenderOptions, render_subscription_config};
use crate::drivers::{
    DirectExit, MihomoExit, MihomoSpec, OpenVpnExit, OpenVpnExitConfig, ProbeTarget, PsiphonExit,
    PsiphonExitConfig, StubExit, WarpExit, XCoreExit,
};
use crate::geo;
use crate::mihomo;
use crate::outbound::{ExitDriver, ExitKind, OutboundManager, RetryPolicy, SwitchReport};
use crate::paths;
use crate::sub::{ParsedInput, ProxySpec, parse_subscription};
use crate::warpconf::{self, WarpProto};
use crate::warpreg;

fn free_tcp_port() -> u16 {
    // Android lesson: a TCP-only probe can hand out a port whose UDP side is
    // already taken (DNS/QUIC). Verify both protocols before returning.
    for _ in 0..16 {
        let Ok(l) = std::net::TcpListener::bind("127.0.0.1:0") else {
            continue;
        };
        let Ok(addr) = l.local_addr() else {
            continue;
        };
        let port = addr.port();
        if port != 0 && std::net::UdpSocket::bind(("127.0.0.1", port)).is_ok() {
            return port;
        }
    }
    0
}

/// (account, proto, family, mtu, mixed_port, api_port, candidates) for WARP retry rotation.
type WarpRotateArgs = (warpconf::WarpAccount, WarpProto, String, i32, u16, u16, Vec<String>);

/// Configuration of the engine layer.
#[derive(Clone, Debug)]
pub struct EngineConfig {
    pub mixed_port: u16,
    pub api_port: u16,
    /// Probe URL used for health checks (must be plain HTTP).
    pub probe_url: String,
    pub gogc: Option<String>,
    pub gomemlimit: Option<String>,
    pub core_dir: Option<PathBuf>,
    pub work_dir: PathBuf,
    pub retry: RetryPolicy,
    /// Product WARP mode: the shell drives the WARP exit (WireGuard / AWG /
    /// MASQUE) instead of the legacy direct/subscription mihomo config.
    pub warp_mode: bool,
    /// WARP protocol picked in the UI (`wg` | `awg` | `gool` | `masque` |
    /// `masque_h2` | `masque_mm`).
    pub warp_proto: WarpProto,
    /// Psiphon exit enabled: psiphon.exe rides the WARP base and client
    /// traffic exits through its localhost SOCKS5 proxy.
    pub psiphon: bool,
    /// Psiphon egress region ISO code ("" = automatic).
    pub psiphon_region: String,
    /// OpenVPN exit enabled: a VPN Gate relay chained behind the base protocol
    /// / active subscription node via mihomo `dialer-proxy`.
    pub openvpn: bool,
    /// Pinned OpenVPN relay id (`ip:port:proto`) or "" for automatic.
    pub openvpn_node: String,
    /// OpenVPN exit country filter (ISO code) or "".
    pub openvpn_region: String,
}

impl Default for EngineConfig {
    fn default() -> Self {
        let gomemlimit = std::env::var("XEHN_GOMEMLIMIT").unwrap_or_else(|_| "96MiB".into());
        Self {
            mixed_port: 7890,
            api_port: 9090,
            // Same probe as the Go client (gstatic generate_204): some proxy
            // providers / CDN nodes reject plain http://example.com/ with 400.
            probe_url: "http://www.gstatic.com/generate_204".into(),
            gogc: std::env::var("XEHN_GOGC").ok(),
            gomemlimit: if gomemlimit.is_empty() {
                None
            } else {
                Some(gomemlimit)
            },
            core_dir: paths::core_dir(),
            work_dir: paths::work_dir(),
            retry: RetryPolicy::default(),
            warp_mode: false,
            warp_proto: WarpProto::Wg,
            psiphon: false,
            psiphon_region: String::new(),
            openvpn: false,
            openvpn_node: String::new(),
            openvpn_region: String::new(),
        }
    }
}

/// Loaded subscription metadata for log lines / UI.
#[derive(Clone, Debug)]
pub struct SubscriptionInfo {
    pub source: String,
    pub node_count: usize,
    pub active: String,
}

/// The unified outbound layer wired with real drivers.
pub struct Engine {
    pub manager: OutboundManager,
    pub config: EngineConfig,
    /// Geo databases passed the size floor; `geo_ip_trusted` adds the mihomo
    /// `-t` parse check that gates the `GEOIP,CN` rule.
    pub geo_ready: bool,
    pub geo_ip_trusted: bool,
    /// Set when a requested subscription/mode could not be prepared; connect
    /// reports it instead of starting a misconfigured core.
    pub config_error: Option<String>,
    pub subscription: Option<SubscriptionInfo>,
    /// Phase 7: when XEHN_WARP=1 the `warp` exit runs a WARP-mode mihomo
    /// config (WireGuard / AmneziaWG / MASQUE) and connect() targets it.
    pub warp_active: bool,
    /// WARP was requested (by settings or XEHN_WARP=1) even if its config
    /// failed; connect() must never silently fall back to the direct exit.
    pub warp_requested: bool,
    pub warp_info: Option<String>,
    /// Which exit connect()/health target (Warp, Psiphon or Mihomo).
    pub target_exit: ExitKind,
    /// XEHN_WARP_FALLBACK=1: if the WARP exit cannot start or fails its health
    /// probe, fall back to the legacy mihomo exit (direct / subscription)
    /// instead of failing the connect.
    pub warp_fallback: bool,
    /// WARP wg/awg is running natively on X-Core (Mihomo slot); first connect
    /// needs a longer budget for WG handshake + DNS over the tunnel.
    pub xcore_native_warp: bool,
}

/// Load a subscription from `path`, parse it and render the subscription-mode
/// mihomo config using `template` (ports, routing preset, TUN/LAN flags and
/// geo trust from [`crate::settings::Settings`]).
pub fn render_subscription_from_file(
    path: &std::path::Path,
    template: &RenderOptions,
) -> Result<(String, SubscriptionInfo), String> {
    let raw = std::fs::read(path).map_err(|e| format!("读取订阅失败 {}: {e}", path.display()))?;
    let parsed: ParsedInput = parse_subscription(&raw)?;
    if parsed.proxies.is_empty() {
        return Err("订阅中没有可用节点".into());
    }
    let mut opts = template.clone();
    opts.conn_mode = "subscription".into();
    opts.custom_proxies = parsed.proxies.clone();
    let active = if opts.active_proxy.is_empty() {
        parsed.proxies[0].name.clone()
    } else {
        opts.active_proxy.clone()
    };
    opts.active_proxy = active.clone();
    let yaml = render_subscription_config(&opts)?;
    Ok((
        yaml,
        SubscriptionInfo {
            source: parsed.source,
            node_count: parsed.proxies.len(),
            active,
        },
    ))
}

/// Resolve the subscription input for the engine: XEHN_SUB_FILE (tests /
/// legacy) or the GUI-selected subscription source in `settings.sub_sources`.
/// Returns `(proxies, active_name, source_label)`.
fn resolve_subscription_input(
    settings: &crate::settings::Settings,
    env_path: Option<&str>,
    active_override: &str,
) -> Result<(Vec<ProxySpec>, String, String), String> {
    let pick_active = |proxies: &[ProxySpec], want: &str| -> String {
        let w = want.trim();
        if !w.is_empty() && proxies.iter().any(|p| p.name == w) {
            w.to_string()
        } else {
            proxies[0].name.clone()
        }
    };
    if let Some(path) = env_path {
        let raw = std::fs::read(path).map_err(|e| format!("读取订阅失败 {path}: {e}"))?;
        let parsed = parse_subscription(&raw)?;
        if parsed.proxies.is_empty() {
            return Err("订阅中没有可用节点".into());
        }
        let want = if !active_override.trim().is_empty() {
            active_override.to_string()
        } else {
            settings.active_proxy.clone()
        };
        let active = pick_active(&parsed.proxies, &want);
        return Ok((parsed.proxies, active, parsed.source));
    }
    let src = settings
        .sub_sources
        .iter()
        .find(|s| !settings.active_sub.is_empty() && s.id == settings.active_sub)
        .or_else(|| settings.sub_sources.first())
        .ok_or_else(|| "订阅模式尚未导入订阅源：请先在节点页添加订阅链接或配置文件".to_string())?;
    let raw: Vec<u8> =
        if src.kind.eq_ignore_ascii_case("url")
            || src.url.starts_with("http://")
            || src.url.starts_with("https://")
        {
            crate::sub::fetch_subscription(&src.url, Duration::from_secs(12))?
        } else {
            std::fs::read(&src.url).map_err(|e| format!("读取订阅失败 {}: {e}", src.url))?
        };
    let parsed = parse_subscription(&raw)?;
    if parsed.proxies.is_empty() {
        return Err("订阅中没有可用节点".into());
    }
    let want = if !active_override.trim().is_empty() {
        active_override.trim().to_string()
    } else if !settings.active_proxy.trim().is_empty() {
        settings.active_proxy.trim().to_string()
    } else {
        let dn = settings.default_node.trim();
        let auto = dn.is_empty()
            || dn.contains("自动")
            || dn.to_ascii_lowercase().contains("auto");
        if auto { String::new() } else { dn.to_string() }
    };
    let active = pick_active(&parsed.proxies, &want);
    Ok((
        parsed.proxies,
        active,
        format!("{} ({})", src.name, src.url),
    ))
}

/// Render a clean subscription-only underlay config (no Psiphon/OpenVPN exit)
/// for helper tasks such as VPN Gate refresh, profile fetch, and batch probing.
/// Returns `(yaml, active_proxy_name, source_label)`.
pub(crate) fn render_subscription_underlay_yaml(
    settings: &crate::settings::Settings,
    mixed_port: u16,
    api_port: u16,
) -> Result<(String, String, String), String> {
    let env_path = std::env::var("XEHN_SUB_FILE")
        .ok()
        .filter(|p| !p.trim().is_empty());
    let (proxies, active, source) =
        resolve_subscription_input(settings, env_path.as_deref(), "")?;
    let mut template = settings.render_options(false, false);
    template.conn_mode = "subscription".into();
    template.custom_proxies = proxies;
    template.active_proxy = active.clone();
    template.psiphon_mode = false;
    template.psiphon_socks_port = 0;
    template.openvpn_mode = false;
    template.openvpn_proxy_yaml.clear();
    template.mixed_port = mixed_port;
    template.api_port = api_port;
    let mut yaml = render_subscription_config(&template)?;
    if mixed_port == 0 {
        yaml = yaml.replacen("mixed-port: 7890\n", "mixed-port: 0\n", 1);
    }
    if api_port == 0 {
        yaml = yaml.replacen(
            "external-controller: 127.0.0.1:9090\n",
            "external-controller: 127.0.0.1:0\n",
            1,
        );
    }
    Ok((yaml, active, source))
}

/// Run `f(proxy_port)` through a temporary mihomo core carrying the normal
/// subscription config (active subscription node as the only hop). Used by UI
/// helpers such as the VPN Gate refresh when the app is not connected: they
/// must still ride a front (subscription node), never the direct network.
pub fn with_subscription_underlay<T>(
    settings: &crate::settings::Settings,
    mihomo_bin: &std::path::Path,
    work_dir: &std::path::Path,
    log: &mut dyn FnMut(&str),
    mut f: impl FnMut(u16) -> Result<T, String>,
) -> Result<T, String> {
    let force_mihomo = std::env::var("XEHN_CORE")
        .is_ok_and(|v| v.eq_ignore_ascii_case("mihomo"));
    if !force_mihomo {
        let (yaml, active, source) = render_subscription_underlay_yaml(settings, 0, 0)?;
        match xcore::xcore::service::XcoreService::start_isolated(&yaml, 0) {
            Ok(mut svc) => {
                let mixed = svc.socks_addr.port();
                let api = svc.api_addr.map(|a| a.port()).unwrap_or(0);
                log(&format!(
                    "temporary X-Core subscription underlay via {active} ({source})"
                ));
                if api == 0 {
                    svc.stop();
                    return Err("subscription underlay api not bound".into());
                }
                if let Err(e) = crate::delay::measure_delay(
                    api,
                    "SUB-EXIT",
                    "http://www.gstatic.com/generate_204",
                    6000,
                ) {
                    svc.stop();
                    return Err(format!("subscription underlay {active} not healthy: {e}"));
                }
                let out = f(mixed);
                svc.stop();
                return out;
            }
            Err(e) if mihomo_bin.is_file() => {
                log(&format!(
                    "xcore subscription underlay unavailable ({e}); falling back to mihomo"
                ));
            }
            Err(e) => return Err(format!("xcore subscription underlay failed: {e}")),
        }
    }
    use crate::sidecar::{ReadyProbe, Sidecar, SidecarSpec};
    let mixed = free_tcp_port();
    let api = free_tcp_port();
    if mixed == 0 || api == 0 || mixed == api {
        return Err("no free port for subscription underlay".into());
    }
    let (yaml, active, source) = render_subscription_underlay_yaml(settings, mixed, api)?;
    static SUB_TEMP_SEQ: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
    let dir = work_dir.join(format!(
        "temp-sub-underlay-{}-{}",
        std::process::id(),
        SUB_TEMP_SEQ.fetch_add(1, std::sync::atomic::Ordering::Relaxed)
    ));
    std::fs::create_dir_all(&dir).map_err(|e| format!("mkdir underlay dir: {e}"))?;
    crate::mihomo::write_config_atomic(&dir, &yaml)?;
    let mut spec = SidecarSpec::new("mihomo-sub-underlay", mihomo_bin.to_path_buf());
    spec.args = vec!["-d".into(), dir.to_string_lossy().into_owned()];
    spec.cwd = Some(dir.clone());
    spec.log_path = Some(dir.join("mihomo.log"));
    spec.ready = ReadyProbe::Http {
        url: format!("http://127.0.0.1:{api}/version"),
    };
    spec.start_timeout = Duration::from_secs(10);
    spec.stop_timeout = Duration::from_secs(4);
    spec.ports = vec![mixed, api];
    spec.env = vec![("SKIP_SYSTEM_IPV6_CHECK".into(), "1".into())];
    let mut sidecar = Sidecar::new(spec);
    sidecar.start(&mut |_| {})?;
    log(&format!(
        "temporary subscription underlay via {active} ({source})"
    ));
    if let Err(e) = crate::delay::measure_delay(
        api,
        "SUB-EXIT",
        "http://www.gstatic.com/generate_204",
        6000,
    ) {
        sidecar.stop(&mut |_| {});
        return Err(format!("subscription underlay {active} not healthy: {e}"));
    }
    let out = f(mixed);
    sidecar.stop(&mut |_| {});
    out
}

impl Engine {
    pub fn new(cfg: EngineConfig) -> Self {
        let target_url = cfg.probe_url.clone();
        let binary = cfg
            .core_dir
            .clone()
            .map(|d| d.join("mihomo.exe"))
            .unwrap_or_else(|| PathBuf::from("mihomo.exe"));
        // Geo readiness: size floor first, then the mihomo `-t` parse check
        // (Go validateGeoOnStart). A geoip.metadb that passes the floor but
        // fails to parse disables only the GEOIP rule.
        let geo_ready = cfg
            .core_dir
            .as_deref()
            .is_some_and(geo::geo_data_ready);
        // mihomo runs with `-d work_dir`, while the Geo databases live in the
        // core dir next to mihomo.exe (and are refreshed there by the geo
        // updater). Without copying them into work_dir, a bypass-mainland
        // config makes mihomo try to fetch geodata itself (slow GitHub download
        // → first start takes > 15 s and times out). Sync by size so a ruleset
        // update is picked up on the next connect.
        if geo_ready
            && let Some(cdir) = cfg.core_dir.as_deref()
            && cdir != cfg.work_dir.as_path()
        {
            for name in ["geosite.dat", "geoip.metadb", "geoip.dat"] {
                let src = cdir.join(name);
                let Ok(meta) = std::fs::metadata(&src) else { continue };
                let dst = cfg.work_dir.join(name);
                let same = std::fs::metadata(&dst)
                    .map(|m| m.len() == meta.len())
                    .unwrap_or(false);
                if same {
                    continue;
                }
                if let Some(parent) = dst.parent() {
                    let _ = std::fs::create_dir_all(parent);
                }
                match std::fs::copy(&src, &dst) {
                    Ok(n) => log::info!("geo: copied {name} ({n} bytes) into work dir"),
                    Err(e) => log::warn!("geo: copy {name} into work dir failed: {e}"),
                }
            }
        }
        let mut geo_ip_trusted = geo_ready;
        if geo_ready
            && let Some(dir) = cfg.core_dir.as_deref()
            && let Err(e) = geo::geo_data_valid(dir, &binary)
        {
            geo_ip_trusted = false;
            log::warn!("geo: geoip.metadb 无法被内核解析（{e}），本次分流只用域名规则");
        }
        // Phase 4: an optional subscription file replaces the direct-only
        // config (XEHN_SUB_FILE=path + XEHN_PROXY_MODE + XEHN_ACTIVE_PROXY).
        let mut config_error: Option<String> = None;
        let mut subscription: Option<SubscriptionInfo> = None;
        let settings = crate::settings::Settings::load();
        let use_xcore = match std::env::var("XEHN_CORE") {
            Ok(v) if v.eq_ignore_ascii_case("mihomo") => false,
            Ok(v) if v.eq_ignore_ascii_case("xcore") => true,
            _ => settings.core_engine.eq_ignore_ascii_case("xcore"),
        };
        let mut template = settings.render_options(geo_ready, geo_ip_trusted);
        template.mixed_port = cfg.mixed_port;
        template.api_port = cfg.api_port;
        if let Ok(m) = std::env::var("XEHN_PROXY_MODE")
            && !m.trim().is_empty()
        {
            template.proxy_mode = m.trim().to_string();
        }
        if let Ok(a) = std::env::var("XEHN_ACTIVE_PROXY")
            && !a.trim().is_empty()
        {
            template.active_proxy = a.trim().to_string();
        }
        let mut warp_active = false;
        let mut warp_info: Option<String> = None;
        let mut warp_yaml: Option<String> = None;
        let mut xcore_warp_yaml: Option<String> = None;
        let mut warp_rotate: Option<WarpRotateArgs> = None;
        let mut psiphon_parts: Option<(PathBuf, PathBuf, u16, u16, WarpProto, String)> = None;
        let mut openvpn_parts: Option<(Vec<crate::vpngate::VpnGateNode>, WarpProto, String)> = None;
        let mut target_exit = ExitKind::Mihomo;
        let mut sub_chained = false;
        let mut sub_openvpn_template: Option<RenderOptions> = None;
        let mut sub_openvpn_relays: Vec<crate::vpngate::VpnGateNode> = Vec::new();

        let env_sub = std::env::var("XEHN_SUB_FILE")
            .ok()
            .filter(|p| !p.trim().is_empty());
        let has_sub_env = env_sub.is_some();
        // GUI subscription mode: the selected source is loaded here when the
        // user picked 订阅模式 (settings.conn_mode) and imported sources exist.
        let gui_sub = env_sub.is_none()
            && !cfg.warp_mode
            && settings.conn_mode == "subscription"
            && !settings.sub_sources.is_empty();
        let mut yaml = mihomo::render_direct_config(cfg.mixed_port, cfg.api_port);
        if env_sub.is_some() || gui_sub {
            match resolve_subscription_input(&settings, env_sub.as_deref(), &template.active_proxy)
            {
                Ok((proxies, active, source)) => {
                    let node_count = proxies.len();
                    template.conn_mode = "subscription".into();
                    template.custom_proxies = proxies;
                    template.active_proxy = active.clone();
                    template.mixed_port = cfg.mixed_port;
                    template.api_port = cfg.api_port;
                    let want_ps = settings.psiphon && !settings.openvpn;
                    let want_ov = settings.openvpn && !settings.psiphon;
                    let mut chain_err: Option<String> = None;
                    let mut sub_psiphon: Option<(PathBuf, PathBuf, u16, u16)> = None;
                    let mut sub_openvpn = false;
                    template.psiphon_mode = false;
                    template.psiphon_socks_port = 0;
                    template.openvpn_mode = false;
                    template.openvpn_proxy_yaml.clear();
                    if want_ps {
                        let core_dir = cfg.core_dir.clone().or_else(paths::core_dir);
                        match core_dir
                            .as_deref()
                            .and_then(crate::psiphon::resolve_client_config)
                        {
                            Some(base_cfg) => {
                                let socks_port = free_tcp_port();
                                let underlay_port = cfg.mixed_port.saturating_add(1);
                                template.psiphon_mode = true;
                                template.psiphon_socks_port = socks_port as i32;
                                sub_psiphon = Some((PathBuf::new(), base_cfg, socks_port, underlay_port));
                            }
                            None => {
                                chain_err = Some(format!(
                                    "Psiphon 配置文件缺失：需要 client.config（core 目录 {:?}）",
                                    core_dir
                                ))
                            }
                        }
                    } else if want_ov {
                        match crate::vpngate::resolve_exit_candidates_pref(
                            &settings.openvpn_node,
                            &settings.openvpn_region,
                            true,
                        ) {
                            Ok(mut relays) => {
                                // Mirror-pool relays carry only a config hash until
                                // selected; fetch their OpenVPN profiles through a
                                // temporary subscription underlay (CDN fast path).
                                if relays.iter().any(|n| {
                                    n.profile.trim().is_empty()
                                        && !n.profile_sha.trim().is_empty()
                                }) {
                                    let bin = cfg
                                        .core_dir
                                        .clone()
                                        .map(|d| d.join("mihomo.exe"))
                                        .unwrap_or_else(|| PathBuf::from("mihomo.exe"));
                                    let work = cfg.work_dir.clone();
                                    let res = with_subscription_underlay(
                                        &settings,
                                        &bin,
                                        &work,
                                        &mut |m| log::info!("openvpn profile: {m}"),
                                        |port| {
                                            crate::vpngate::ensure_mirror_profiles(
                                                &mut relays,
                                                port,
                                                10,
                                                &mut |m| log::info!("openvpn: {m}"),
                                            );
                                            Ok(())
                                        },
                                    );
                                    if let Err(e) = res {
                                        log::warn!("openvpn: 获取镜像节点配置失败: {e}");
                                    }
                                    relays.retain(|n| !n.profile.trim().is_empty());
                                }
                                if relays.is_empty() {
                                    chain_err = Some(
                                        "OpenVPN 节点配置获取失败（请检查前置/网络后重试）"
                                            .to_string(),
                                    );
                                } else {
                                    let node = &relays[0];
                                    log::info!(
                                        "subscription+openvpn: {} relay candidate(s), first {} ({} / {}) via subscription node {}",
                                        relays.len(),
                                        node.id(),
                                        node.country_short,
                                        node.country_long,
                                        active
                                    );
                                    let cap = 1280 - 120;
                                    match crate::vpngate::render_openvpn_exit_yaml(
                                        "OpenVPN Exit",
                                        &node.profile,
                                        &active,
                                        cap,
                                        30,
                                    ) {
                                        Ok(ov_yaml) => {
                                            template.openvpn_mode = true;
                                            template.openvpn_proxy_yaml = ov_yaml;
                                            sub_openvpn = true;
                                            sub_openvpn_template = Some(template.clone());
                                            sub_openvpn_relays = relays.clone();
                                        }
                                        Err(e) => chain_err = Some(e),
                                    }
                                }
                            }
                            Err(e) => chain_err = Some(e),
                        }
                    }
                    if let Some(e) = chain_err {
                        log::error!("subscription: {e}");
                        config_error = Some(e);
                    } else {
                        match render_subscription_config(&template) {
                            Ok(y) => {
                                log::info!(
                                    "subscription: loaded {} nodes (source {}, active {}, mode {}{})",
                                    node_count,
                                    source,
                                    active,
                                    template.proxy_mode,
                                    if sub_psiphon.is_some() {
                                        ", exit Psiphon"
                                    } else if sub_openvpn {
                                        ", exit OpenVPN"
                                    } else {
                                        ""
                                    }
                                );
                                if let Some((exe, base_cfg, socks_port, underlay_port)) = sub_psiphon {
                                    sub_chained = true;
                                    warp_yaml = Some(y.clone());
                                    psiphon_parts = Some((
                                        exe,
                                        base_cfg,
                                        socks_port,
                                        underlay_port,
                                        WarpProto::Wg,
                                        String::new(),
                                    ));
                                    warp_active = true;
                                } else if sub_openvpn {
                                    sub_chained = true;
                                    warp_yaml = Some(y.clone());
                                    openvpn_parts = Some((
                                        sub_openvpn_relays.clone(),
                                        WarpProto::Wg,
                                        String::new(),
                                    ));
                                    warp_active = true;
                                }
                                yaml = y;
                                subscription = Some(SubscriptionInfo {
                                    source,
                                    node_count,
                                    active,
                                });
                            }
                            Err(e) => {
                                log::error!("subscription: {e}");
                                config_error = Some(e);
                            }
                        }
                    }
                }
                Err(e) => {
                    log::error!("subscription: {e}");
                    config_error = Some(e);
                }
            }
        }
        let base_yaml = yaml;
        let env_warp = std::env::var("XEHN_WARP").as_deref() == Ok("1");
        // Product path: settings.conn_mode = "warp" (the default) drives the
        // WARP exit. A subscription test file (XEHN_SUB_FILE) keeps the legacy
        // mihomo path unless XEHN_WARP=1 explicitly asks for WARP.
        let mut warp_requested = env_warp || (cfg.warp_mode && !has_sub_env);
        if warp_requested && config_error.is_none() {
            let proto = match std::env::var("XEHN_WARP_PROTO") {
                Ok(v) if !v.trim().is_empty() => WarpProto::parse(&v),
                _ => cfg.warp_proto,
            };
            let endpoint = std::env::var("XEHN_WARP_ENDPOINT").unwrap_or_default();
            let family = template.family.clone();
            // IPv6-only tunnel: pick an IPv6 WARP endpoint by default (see
            // usque-app's endpoint_v6 and Go poolsV6); dual-stack keeps the
            // IPv4 anycast carrier (which still carries IPv6 inside) because
            // the IPv6 WARP pool is blocked on many networks.
            let mut endpoint = if endpoint.trim().is_empty() {
                warpconf::default_endpoint_for(proto, &family)
            } else {
                endpoint
            };
            // Explicit XEHN_WARP_ENDPOINT pins one address (tests /
            // diagnostics); otherwise start from the cached last-good endpoint
            // (or the first scanned one) and rotate through the rest on failure.
            let pinned = std::env::var("XEHN_WARP_ENDPOINT")
                .map(|v| !v.trim().is_empty())
                .unwrap_or(false);
            let mut ranked: Vec<String> = Vec::new();
            if !pinned {
                ranked = warpreg::ranked_candidates(proto, &family, &endpoint);
                if let Some(first) = ranked.first() {
                    endpoint = first.clone();
                }
                if ranked.len() <= 1 {
                    ranked.clear();
                }
            }
            match warpreg::ensure_account(&mut |m| log::info!("warp: {m}")) {
                Ok((path, acct)) => {
                    // GOOL / MASQUE in MASQUE are chained protocols: the
                    // client forbids exits on them (no Psiphon/OpenVPN), so
                    // ignore any stale toggle rather than silently swapping
                    // the base protocol.
                    let exits_forbidden = proto.is_chained();
                    if exits_forbidden && (cfg.psiphon || cfg.openvpn) {
                        log::warn!(
                            "protocol {}: 嵌套协议不使用出口，已忽略 Psiphon/OpenVPN 设置",
                            proto.label()
                        );
                    }
                    let want_psiphon = cfg.psiphon && !cfg.openvpn && !exits_forbidden;
                    let want_openvpn = cfg.openvpn && !cfg.psiphon && !exits_forbidden;
                    let base_proto = proto;
                    let render_res: Result<String, String>;
                    let mut new_psiphon: Option<(PathBuf, PathBuf, u16, u16, WarpProto, String)> = None;
                    let mut new_openvpn: Option<(Vec<crate::vpngate::VpnGateNode>, WarpProto, String)> =
                        None;
                    let mut exit_name = "";
                    if want_psiphon {
                        let core_dir = cfg.core_dir.clone().or_else(paths::core_dir);
                        let base_cfg =
                            core_dir.as_deref().and_then(crate::psiphon::resolve_client_config);
                        match base_cfg {
                            Some(base_cfg) => {
                                let socks_port = free_tcp_port();
                                let underlay_port = cfg.mixed_port.saturating_add(1);
                                render_res = warpconf::render_psiphon_config(
                                    &acct,
                                    base_proto,
                                    &endpoint,
                                    &family,
                                    1280,
                                    cfg.mixed_port,
                                    cfg.api_port,
                                    socks_port,
                                    underlay_port,
                                );
                                new_psiphon = Some((
                                    PathBuf::new(),
                                    base_cfg,
                                    socks_port,
                                    underlay_port,
                                    base_proto,
                                    endpoint.clone(),
                                ));
                                exit_name = ", exit Psiphon";
                            }
                            None => {
                                let msg = format!(
                                    "Psiphon 配置文件缺失：需要 client.config（core 目录 {:?}）",
                                    core_dir
                                );
                                log::error!("psiphon: {msg}");
                                render_res = Err(msg);
                            }
                        }
                    } else if want_openvpn {
                        match crate::vpngate::resolve_exit_candidates(
                            &cfg.openvpn_node,
                            &cfg.openvpn_region,
                        ) {
                            Ok(mut relays) => {
                                if relays.iter().any(|n| {
                                    n.profile.trim().is_empty()
                                        && !n.profile_sha.trim().is_empty()
                                }) {
                                    let bin = cfg
                                        .core_dir
                                        .clone()
                                        .map(|d| d.join("mihomo.exe"))
                                        .unwrap_or_else(|| PathBuf::from("mihomo.exe"));
                                    let work = cfg.work_dir.clone();
                                    let res = warpreg::with_temp_warp(
                                        proto,
                                        &family,
                                        &bin,
                                        &work,
                                        &mut |m| log::info!("openvpn profile: {m}"),
                                        |port| {
                                            crate::vpngate::ensure_mirror_profiles(
                                                &mut relays,
                                                port,
                                                10,
                                                &mut |m| log::info!("openvpn: {m}"),
                                            );
                                            Ok(())
                                        },
                                    );
                                    if let Err(e) = res {
                                        log::warn!("openvpn: 获取镜像节点配置失败: {e}");
                                    }
                                    relays.retain(|n| !n.profile.trim().is_empty());
                                }
                                if relays.is_empty() {
                                    let e = "OpenVPN 节点配置获取失败（请检查前置/网络后重试）"
                                        .to_string();
                                    log::error!("openvpn: {e}");
                                    render_res = Err(e);
                                } else {
                                    let node = &relays[0];
                                    log::info!(
                                        "openvpn: {} relay candidate(s), first {} ({} / {}) via base {}",
                                        relays.len(),
                                        node.id(),
                                        node.country_short,
                                        node.country_long,
                                        proto.name()
                                    );
                                    render_res = warpconf::render_openvpn_config(
                                        &acct,
                                        base_proto,
                                        &endpoint,
                                        &family,
                                        1280,
                                        cfg.mixed_port,
                                        cfg.api_port,
                                        &node.profile,
                                    );
                                    new_openvpn =
                                        Some((relays.clone(), base_proto, endpoint.clone()));
                                    exit_name = ", exit OpenVPN";
                                }
                            }
                            Err(e) => {
                                log::error!("openvpn: {e}");
                                render_res = Err(e);
                            }
                        }
                    } else {
                        render_res = warpconf::render_warp_config(
                            &acct,
                            base_proto,
                            &endpoint,
                            &family,
                            1280,
                            cfg.mixed_port,
                            cfg.api_port,
                        );
                    }
                    match render_res {
                        Ok(wy) => {
                            // Apply the user's routing preset (global / bypass
                            // mainland / blacklist / direct / custom) to the
                            // WARP / Psiphon / OpenVPN config just like the
                            // subscription renderer does.
                            let (egress, prefix_rules): (&str, Vec<String>) = if want_psiphon {
                                (
                                    "PSIPHON",
                                    vec![
                                        format!(
                                            "IN-PORT,{},WARP",
                                            cfg.mixed_port.saturating_add(1)
                                        ),
                                        "PROCESS-NAME,psiphon.exe,WARP".to_string(),
                                    ],
                                )
                            } else if want_openvpn {
                                ("OPENVPN", Vec::new())
                            } else {
                                ("WARP", Vec::new())
                            };
                            log::info!(
                                "warp: routing preset {} (geo_ready={}, geo_ip_trusted={})",
                                template.proxy_mode,
                                template.geo_ready,
                                template.geo_ip_trusted
                            );
                            let wy = warpconf::apply_routing_rules(
                                &wy,
                                &template,
                                egress,
                                &prefix_rules,
                            );
                            log::info!(
                                "warp: config ready (proto {}{}, account {}, endpoint {})",
                                proto.name(),
                                exit_name,
                                path.display(),
                                endpoint
                            );
                            warp_active = true;
                            warp_info = Some(format!(
                                "{}{} · {}",
                                if want_psiphon {
                                    "Psiphon"
                                } else if want_openvpn {
                                    "OpenVPN"
                                } else {
                                    proto.name()
                                },
                                if want_psiphon {
                                    " (Psiphon)"
                                } else if want_openvpn {
                                    " (OpenVPN)"
                                } else {
                                    ""
                                },
                                path.display()
                            ));
                            warp_yaml = Some(wy);
                            psiphon_parts = new_psiphon;
                            openvpn_parts = new_openvpn;
                            // X-Core natively runs all 6 WARP protocols (WG,
                            // AWG, GOOL, MASQUE H3, MASQUE H2, MASQUE-in-MASQUE).
                            // Psiphon and OpenVPN stay on their dedicated exits
                            // until M3/M5.2.
                            if use_xcore && !want_psiphon && !want_openvpn {
                                log::info!("xcore: native WARP {} via X-Core", proto.name());
                                xcore_warp_yaml = warp_yaml.take();
                                warp_active = false;
                                warp_requested = false;
                                target_exit = ExitKind::Mihomo;
                            }
                            if !ranked.is_empty() {
                                warp_rotate = Some((
                                    acct.clone(),
                                    base_proto,
                                    family.clone(),
                                    1280,
                                    cfg.mixed_port,
                                    cfg.api_port,
                                    ranked,
                                ));
                            }
                        }
                        Err(e) => {
                            log::error!("warp: {e}");
                            config_error = Some(e);
                        }
                    }
                }
                Err(e) => {
                    log::error!("warp: {e}");
                    config_error = Some(e);
                }
            }
        }
        let mut exits: Vec<Box<dyn ExitDriver>> = vec![Box::new(DirectExit::new(ProbeTarget {
            url: target_url.clone(),
        }))];
        if let Some(wy) = warp_yaml {
            let spec = MihomoSpec {
                binary: binary.clone(),
                work_dir: cfg.work_dir.clone(),
                mixed_port: cfg.mixed_port,
                api_port: cfg.api_port,
                config_yaml: wy,
                gogc: cfg.gogc.clone(),
                gomemlimit: cfg.gomemlimit.clone(),
            };
            if let Some((relays, _base_proto, _init_ep)) = openvpn_parts {
                let relay_pairs: Vec<(String, String, String)> = relays
                    .iter()
                    .map(|n| {
                        (
                            n.id(),
                            format!("{} {}", n.country_short, n.id()),
                            n.profile.clone(),
                        )
                    })
                    .collect();
                let mut exit = OpenVpnExit::new(OpenVpnExitConfig {
                    spec,
                    target: ProbeTarget {
                        url: target_url.clone(),
                    },
                })
                .with_xcore(use_xcore)
                .with_tun(template.tun_mode, &template.tun_device, template.mtu);
                if sub_chained {
                    exit.set_health_group("SUB-EXIT");
                    if let Some(tpl) = sub_openvpn_template.take() {
                        exit = exit.with_subscription_rotation(tpl, relay_pairs);
                    }
                } else {
                    exit = exit.with_routing(template.clone(), "OPENVPN", Vec::new());
                    if let Some((acct, proto, family, mtu, mp, ap, cands)) = warp_rotate.take() {
                        exit = exit.with_warp_rotation(
                            acct, proto, family, mtu, mp, ap, cands, relay_pairs,
                        );
                    }
                }
                target_exit = ExitKind::OpenVpn;
                exits.push(Box::new(exit) as Box<dyn ExitDriver>);
            } else if let Some((
                exe_path,
                base_config,
                socks_port,
                underlay_port,
                base_proto,
                init_ep,
            )) = psiphon_parts
            {
                let mut exit = PsiphonExit::new(PsiphonExitConfig {
                    spec,
                    target: ProbeTarget {
                        url: target_url.clone(),
                    },
                    exe_path,
                    data_dir: cfg.work_dir.join("psiphon-data"),
                    base_config,
                    region: cfg.psiphon_region.clone(),
                    socks_port,
                    underlay_port,
                })
                .with_xcore(use_xcore)
                .with_tun(template.tun_mode, &template.tun_device, template.mtu);
                if sub_chained {
                    exit.set_health_group("SUB-EXIT");
                } else {
                    let prefix = vec![
                        format!("IN-PORT,{},WARP", cfg.mixed_port.saturating_add(1)),
                        "PROCESS-NAME,psiphon.exe,WARP".to_string(),
                    ];
                    exit = exit.with_routing(template.clone(), "PSIPHON", prefix);
                    if let Some((acct, _proto, family, mtu, mp, ap, cands)) = warp_rotate.take() {
                        exit = exit.with_rotation(
                            acct, base_proto, family, mtu, mp, ap, cands, init_ep,
                        );
                    }
                }
                target_exit = ExitKind::Psiphon;
                exits.push(Box::new(exit) as Box<dyn ExitDriver>);
            } else {
                let mut exit = WarpExit::new(
                    spec,
                    ProbeTarget {
                        url: target_url.clone(),
                    },
                );
                exit = exit.with_routing(template.clone(), "WARP", Vec::new());
                if let Some((acct, proto, family, mtu, mp, ap, cands)) = warp_rotate.take() {
                    exit = exit.with_rotation(acct, proto, family, mtu, mp, ap, cands);
                }
                target_exit = ExitKind::Warp;
                exits.push(Box::new(exit) as Box<dyn ExitDriver>);
            }
        } else {
            exits.push(Box::new(StubExit::new(
                ExitKind::Warp,
                "WARP 模式未启用（设置 XEHN_WARP=1 与账号文件后可用）",
            )));
            exits.push(Box::new(StubExit::new(
                ExitKind::Psiphon,
                "Psiphon 出口未启用（需开启赛风出口并具备 client.config）",
            )));
        }
        let xcore_native_warp = xcore_warp_yaml.is_some();
        // mihomo needs its own `tun:` section in the YAML; X-Core builds the
        // wintun adapter natively and ignores the section. Add it once here so
        // both the mihomo path and the X-Core fallback can run TUN.
        let base_for_mihomo = xcore_warp_yaml.unwrap_or(base_yaml);
        let mihomo_yaml = warpconf::with_tun_section(&base_for_mihomo, &template);
        let mihomo_spec = MihomoSpec {
            binary,
            work_dir: cfg.work_dir.clone(),
            mixed_port: cfg.mixed_port,
            api_port: cfg.api_port,
            config_yaml: mihomo_yaml,
            gogc: cfg.gogc.clone(),
            gomemlimit: cfg.gomemlimit.clone(),
        };
        if use_xcore {
            let mut exit = XCoreExit::new(
                mihomo_spec.clone(),
                ProbeTarget {
                    url: target_url.clone(),
                },
            )
            .with_tun(template.tun_mode, &template.tun_device, template.mtu);
            if let Some((acct, proto, family, mtu, mp, ap, cands)) = warp_rotate.take() {
                exit = exit.with_rotation(
                    acct,
                    proto,
                    family,
                    mtu,
                    mp,
                    ap,
                    cands,
                    template.clone(),
                );
            }
            if std::env::var("XEHN_CORE_FALLBACK").as_deref() != Ok("0") {
                exit = exit.with_fallback(Box::new(MihomoExit::new(
                    mihomo_spec,
                    ProbeTarget { url: target_url },
                )));
            }
            log::info!("engine: X-Core backend enabled (XEHN_CORE=xcore)");
            exits.push(Box::new(exit) as Box<dyn ExitDriver>);
        } else {
            exits.push(Box::new(MihomoExit::new(
                mihomo_spec,
                ProbeTarget { url: target_url },
            )));
        }
        log::info!(
            "engine: outbound layer ready (core dir {:?}, work dir {}, ports {}/{})",
            cfg.core_dir,
            cfg.work_dir.display(),
            cfg.mixed_port,
            cfg.api_port
        );
        Self {
            manager: OutboundManager::new(exits, cfg.retry),
            config: cfg,
            geo_ready,
            geo_ip_trusted,
            config_error,
            subscription,
            warp_active,
            warp_requested,
            warp_info,
            target_exit,
            warp_fallback: std::env::var("XEHN_WARP_FALLBACK").as_deref() == Ok("1"),
            xcore_native_warp,
        }
    }

    /// True when the active exit is an X-Core TUN that carries its own DNS
    /// server on the adapter (host DNS guard must be skipped).
    pub fn tun_self_dns(&self) -> bool {
        self.manager
            .active()
            .is_some_and(|k| self.manager.tun_self_dns(k))
    }

    /// The exit `connect()` targets: `warp` when XEHN_WARP=1 (Phase 7),
    /// otherwise `mihomo` (Phase 3/4 path). The health guard must probe the
    /// active tunnel exit, not a hard-coded one.
    pub fn target_kind(&self) -> ExitKind {
        if self.warp_active {
            self.target_exit
        } else {
            ExitKind::Mihomo
        }
    }

    /// Bring up the active tunnel exit: `warp` when XEHN_WARP=1 (Phase 7),
    /// otherwise `mihomo` (Phase 3/4 path).
    pub fn connect(&mut self, log: &mut dyn FnMut(&str)) -> Result<SwitchReport, String> {
        if self.warp_requested && !self.warp_active {
            return Err(self
                .config_error
                .clone()
                .unwrap_or_else(|| "WARP 出口未就绪（账号文件或配置错误）".to_string()));
        }
        if let Some(err) = &self.config_error {
            return Err(format!("配置生成失败: {err}"));
        }
        if self.warp_active {
            let target = self.target_exit;
            // Psiphon needs tens of seconds to discover servers through the
            // WARP underlay and link a tunnel; give it a longer per-attempt
            // budget than the WARP exit while keeping 2 endpoint attempts.
            let saved = self.manager.retry;
            match target {
                ExitKind::Psiphon => {
                    self.manager.retry = RetryPolicy {
                        attempts: 2,
                        per_attempt: Duration::from_secs(75),
                    };
                }
                ExitKind::OpenVpn => {
                    // Each attempt rotates to the next VPN Gate relay candidate
                    // (dead relays fail fast, healthy ones link in 5-25 s).
                    self.manager.retry = RetryPolicy {
                        attempts: 4,
                        per_attempt: Duration::from_secs(40),
                    };
                }
                _ => {}
            }
            let res = self.manager.switch_to(target, log);
            self.manager.retry = saved;
            match res {
                Ok(r) => Ok(r),
                Err(e) if self.warp_fallback => {
                    log(&format!("warp: {e}; 回退到旧出口（XEHN_WARP_FALLBACK=1）"));
                    self.manager.switch_to(ExitKind::Mihomo, log)
                }
                Err(e) => Err(e),
            }
        } else if self.xcore_native_warp {
            let saved = self.manager.retry;
            self.manager.retry = RetryPolicy {
                attempts: 3,
                per_attempt: Duration::from_secs(20),
            };
            let res = self.manager.switch_to(ExitKind::Mihomo, log);
            self.manager.retry = saved;
            res
        } else {
            self.manager.switch_to(ExitKind::Mihomo, log)
        }
    }

    pub fn disconnect(&mut self, log: &mut dyn FnMut(&str)) {
        self.manager.disconnect(log);
    }
}

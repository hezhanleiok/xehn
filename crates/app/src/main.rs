//! XEHN Rust shell entry point.
//!
//! Phase 2: single instance, file logging, native window + tray icon, full
//! Slint UI (home / nodes / logs / settings / about + popups), demo state.
//!
//! Diagnostic environment variables:
//! * `XEHN_SHELL_DIAG_MS` — auto-quit after N ms and log memory samples.
//! * `XEHN_SHELL_NO_TRAY=1` — skip creating the tray icon (diagnostics only).
//! * `XEHN_SHELL_HIDDEN=1` — keep the window hidden (baseline memory).
//! * `XEHN_SHELL_SIZE=WxH` — override the initial logical window size.
//! * `XEHN_THEME=dark` — dark palette (default light).
//! * `XEHN_START_PAGE=0..4` — start on a page (home / nodes / logs / settings / about).
//! * `XEHN_DEMO=connected|connecting|idle` — demo session state.
//! * `XEHN_DEMO_POPUP=mode|proto|vpnregion|vpnregion-expanded` — open a popup.
//! * `XEHN_DEMO_SETTINGS=openvpn|allowlan` — preset settings switches.
//! * `XEHN_ENGINE=0` — force demo-only mode even without `XEHN_DEMO`.
//! * `XEHN_GOGC` / `XEHN_GOMEMLIMIT` — environment injected into the mihomo sidecar.
//! * `XEHN_CORE_DIR` / `XEHN_WORK_DIR` — sidecar binary dir / working dir.
//! * `XEHN_AUTO_CONNECT=1` — send Connect 600 ms after startup (diagnostics).
//! * `XEHN_DEMO_LANG_SWITCH_MS=<n>` — toggle the UI language n ms after start
//!   (exercises the runtime language switch path for screenshots/tests).
//! * `XEHN_NO_SYSPROXY=1` — do not touch the Windows system proxy on connect.
//! * `XEHN_PROXY_SNAPSHOT` — override the proxy snapshot file path (tests).
//!
//! Hidden subcommands: `rpc-helper --pipe <name>` (sidecar helper) and
//! `watchdog --client-pid <pid>` (detached helper that restores the system
//! proxy if the shell is killed without disconnecting).

#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::cell::{Cell, RefCell};
use std::collections::VecDeque;
use std::fs::{self, File, OpenOptions};
use std::io::Write;
use std::path::PathBuf;
use std::rc::Rc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::{self, RecvTimeoutError, Sender};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use slint::{CloseRequestResponse, ComponentHandle, ModelRc, SharedString, VecModel};
use xehnext_core::health::{HealthGuard, SlidingHealth};
use xehnext_core::host;
use xehnext_core::settings::Settings;
use xehnext_core::{APP_USER_MODEL_ID, APP_VERSION, Engine, EngineConfig, WINDOW_TITLE, log_dir};
use xehnext_sys::proc::{spawn_detached, wait_for_pid_exit};
use xehnext_sys::{
    SingleInstance, acquire_single_instance, activate_window, local_timestamp,
    memory_stats, set_app_user_model_id,
};
use xehnext_ui::{
    MainWindow, MapRenderer, Tray, apply_font_scale, apply_language, apply_palette,
    home_map_body_size, map_palette,
};

/// Per-user mutex name for single-instance enforcement.
const INSTANCE_MUTEX: &str = "Local\\XEHN.Shell.Instance";
/// Rotate the log file once it grows past this size.
const LOG_MAX_BYTES: u64 = 4 * 1024 * 1024;

/// One log line kept in memory for the 日志 page (level 0 info, 1 warn, 2 error).
#[derive(Clone)]
struct LogRow {
    level: i32,
    time: String,
    msg: String,
}

const LOG_RING_MAX: usize = 12000;
static LOG_RING: Mutex<VecDeque<LogRow>> = Mutex::new(VecDeque::new());
/// Bumped on every ring push so the UI timer knows when to refresh the page.
static LOG_SEQ: AtomicU64 = AtomicU64::new(0);

struct FileLogger {
    file: Mutex<Option<File>>,
}

impl log::Log for FileLogger {
    fn enabled(&self, metadata: &log::Metadata<'_>) -> bool {
        metadata.level() <= log::Level::Info
    }

    fn log(&self, record: &log::Record<'_>) {
        if !self.enabled(record.metadata()) {
            return;
        }
        let stamp = local_timestamp();
        if let Ok(mut guard) = self.file.lock()
            && let Some(file) = guard.as_mut()
        {
            let _ = writeln!(
                file,
                "[{}] {:<5} {}: {}",
                stamp,
                record.level(),
                record.target(),
                record.args()
            );
        }
        let level = match record.level() {
            log::Level::Error => 2,
            log::Level::Warn => 1,
            _ => 0,
        };
        let time = stamp.get(11..23).unwrap_or("").to_string();
        let mut msg = record.args().to_string();
        if msg.chars().count() > 300 {
            msg = msg.chars().take(300).collect::<String>() + "…";
        }
        if let Ok(mut ring) = LOG_RING.lock() {
            ring.push_back(LogRow { level, time, msg });
            if ring.len() > LOG_RING_MAX {
                ring.pop_front();
            }
            LOG_SEQ.fetch_add(1, Ordering::Relaxed);
        }
    }

    fn flush(&self) {
        if let Ok(mut guard) = self.file.lock()
            && let Some(file) = guard.as_mut()
        {
            let _ = file.flush();
        }
    }
}

static LOGGER: FileLogger = FileLogger {
    file: Mutex::new(None),
};

/// Prepare `%LOCALAPPDATA%\XEHN\logs\shell.log`, rotating the previous file
/// when it exceeds [`LOG_MAX_BYTES`], and install the process logger.
fn init_logging() -> Option<PathBuf> {
    let dir = log_dir();
    if let Err(err) = fs::create_dir_all(&dir) {
        eprintln!("cannot create log directory {}: {err}", dir.display());
        return None;
    }
    let path = dir.join("shell.log");
    if let Ok(meta) = fs::metadata(&path)
        && meta.len() > LOG_MAX_BYTES
    {
        let _ = fs::rename(&path, dir.join("shell.log.1"));
    }
    let file = match OpenOptions::new().create(true).append(true).open(&path) {
        Ok(file) => file,
        Err(err) => {
            eprintln!("cannot open log file {}: {err}", path.display());
            return None;
        }
    };
    if let Ok(mut guard) = LOGGER.file.lock() {
        *guard = Some(file);
    }
    let _ = log::set_logger(&LOGGER);
    log::set_max_level(log::LevelFilter::Info);
    Some(path)
}

/// One demo log line until Phase 3 wires the engine's log sink.
#[derive(Clone, Copy)]
struct DemoLog {
    level: i32, // 0 info, 1 warn, 2 error
    time: &'static str,
    msg: &'static str,
}

const DEMO_LOGS: &[DemoLog] = &[
    DemoLog { level: 0, time: "08:40:12.104", msg: "程序启动 v1.1.0 · 主题 浅色 · 语言 简体中文" },
    DemoLog { level: 0, time: "08:40:12.210", msg: "加载设置完成：连接模式 WARP，协议 AWG" },
    DemoLog { level: 0, time: "08:40:12.480", msg: "内核自检通过：mihomo 就绪，混合端口 7890" },
    DemoLog { level: 1, time: "08:40:14.032", msg: "端点测速超时：162.159.192.1:2408（重试 1/3）" },
    DemoLog { level: 0, time: "08:40:14.906", msg: "已连接：出口 103.148.47.19（日本 · JP）· 47 ms" },
    DemoLog { level: 0, time: "08:40:21.317", msg: "延迟测试完成：80/80 · 成功 31 / 失败 49" },
    DemoLog { level: 2, time: "08:40:33.550", msg: "write tcp 127.0.0.1:7890: use of closed network connection" },
    DemoLog { level: 0, time: "08:40:40.001", msg: "定时健康检查：隧道正常，RTT 46 ms" },
];

/// Push rows (already filtered by the level tab) and the unfiltered per-level
/// counts into the window's log model.
fn push_log_arrays(window: &crate::MainWindow, rows: &[LogRow], info: i32, warn: i32, err: i32) {
    let times: Vec<SharedString> = rows.iter().map(|r| r.time.clone().into()).collect();
    let tags: Vec<SharedString> = rows
        .iter()
        .map(|r| match r.level {
            2 => "ERROR".into(),
            1 => "WARN".into(),
            _ => "INFO".into(),
        })
        .collect();
    let levels: Vec<i32> = rows.iter().map(|r| r.level).collect();
    let msgs: Vec<SharedString> = rows.iter().map(|r| r.msg.clone().into()).collect();
    window.set_log_times(ModelRc::new(VecModel::from(times)));
    window.set_log_tags(ModelRc::new(VecModel::from(tags)));
    window.set_log_levels(ModelRc::new(VecModel::from(levels)));
    window.set_log_msgs(ModelRc::new(VecModel::from(msgs)));
    window.set_logs_info(info);
    window.set_logs_warn(warn);
    window.set_logs_err(err);
}

fn query_matches(msg: &str, query: &str) -> bool {
    let q = query.trim();
    q.is_empty() || msg.to_lowercase().contains(&q.to_lowercase())
}

/// The currently visible log lines as plain text (for 复制 / 导出).
fn current_log_text(demo_logs: bool, tab: i32, query: &str) -> String {
    let want = match tab {
        1 => 0,
        2 => 1,
        3 => 2,
        _ => -1,
    };
    let mut out = String::new();
    if demo_logs {
        for l in DEMO_LOGS
            .iter()
            .filter(|l| (want < 0 || l.level == want) && query_matches(l.msg, query))
        {
            let tag = match l.level {
                2 => "ERROR",
                1 => "WARN",
                _ => "INFO",
            };
            out.push_str(&format!("{} {} {}\n", l.time, tag, l.msg));
        }
        return out;
    }
    if let Ok(ring) = LOG_RING.lock() {
        for r in ring
            .iter()
            .filter(|r| (want < 0 || r.level == want) && query_matches(&r.msg, query))
        {
            let tag = match r.level {
                2 => "ERROR",
                1 => "WARN",
                _ => "INFO",
            };
            out.push_str(&format!("{} {} {}\n", r.time, tag, r.msg));
        }
    }
    out
}

/// Number of log rows that fit the card at the current window height
/// (card-h = min(h-117, 623), body = card-h-70, row = 26).
fn visible_log_rows(window: &crate::MainWindow) -> usize {
    let win = window.window();
    let lh = win.size().height as f32 / win.scale_factor();
    let card_h = (lh - 117.0).min(623.0);
    (((card_h - 70.0 - 8.0) / 26.0).floor() as usize).max(1)
}

fn publish_log_slice(window: &crate::MainWindow, all: &[LogRow], visible: usize, scroll: usize, info: i32, warn: i32, err: i32) -> usize {
    let total = all.len();
    let rows_on_screen = visible.min(total);
    let max_scroll = total.saturating_sub(rows_on_screen);
    let off = scroll.min(max_scroll);
    let start = total - rows_on_screen - off;
    let slice = &all[start..start + rows_on_screen];
    push_log_arrays(window, slice, info, warn, err);
    window.set_log_total(total as i32);
    window.set_log_rows(rows_on_screen as i32);
    window.set_log_offset(off as i32);
    off
}

/// Push the demo log rows visible under the level filter `tab` (0 all, 1 info,
/// 2 warn, 3 error), keyword `query` and scroll offset `scroll`.
fn apply_logs(window: &crate::MainWindow, tab: i32, query: &str, scroll: usize) {
    let want = match tab {
        1 => 0,
        2 => 1,
        3 => 2,
        _ => -1,
    };
    let rows: Vec<LogRow> = DEMO_LOGS
        .iter()
        .filter(|l| (want < 0 || l.level == want) && query_matches(l.msg, query))
        .map(|l| LogRow {
            level: l.level,
            time: l.time.to_string(),
            msg: l.msg.to_string(),
        })
        .collect();
    let info = DEMO_LOGS.iter().filter(|l| l.level == 0).count() as i32;
    let warn = DEMO_LOGS.iter().filter(|l| l.level == 1).count() as i32;
    let err = DEMO_LOGS.iter().filter(|l| l.level == 2).count() as i32;
    let visible = visible_log_rows(window);
    publish_log_slice(window, &rows, visible, scroll, info, warn, err);
}

/// Number of rows currently held in the in-memory log ring.
fn store_total() -> usize {
    LOG_RING.lock().map(|r| r.len()).unwrap_or(0)
}

/// Push the in-memory log ring visible under `tab` + keyword `query` + scroll.
fn apply_store_logs(window: &crate::MainWindow, tab: i32, query: &str, scroll: usize) {
    let want = match tab {
        1 => 0,
        2 => 1,
        3 => 2,
        _ => -1,
    };
    let (mut info, mut warn, mut err) = (0i32, 0i32, 0i32);
    let rows: Vec<LogRow> = {
        let Ok(ring) = LOG_RING.lock() else { return };
        for r in ring.iter() {
            match r.level {
                2 => err += 1,
                1 => warn += 1,
                _ => info += 1,
            }
        }
        ring.iter()
            .filter(|r| (want < 0 || r.level == want) && query_matches(&r.msg, query))
            .cloned()
            .collect()
    };
    let visible = visible_log_rows(window);
    publish_log_slice(window, &rows, visible, scroll, info, warn, err);
}

/// Engine thread status shared with the UI timer.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum EnginePhase {
    Stopped = 0,
    Connecting = 1,
    Connected = 2,
    Failed = 3,
}

struct EngineShared {
    phase: EnginePhase,
    last_error: String,
    /// Transient connected-state hint shown instead of the uptime (e.g. pinned
    /// OpenVPN relay degraded: switch node or use Auto).
    notice: String,
    connected_at: Option<Instant>,
    /// Exit-IP lookup results (filled after connect through the tunnel).
    exit_ip: String,
    geo_cc: String,
    city: String,
    latency_ms: i32,
}

/// Ask Cloudflare's trace endpoint for the connection's IP and colo. Used
/// only as an IP fallback when the geo-IP API is unreachable.
fn probe_cloudflare_trace(proxy_port: u16) -> Option<(String, String)> {
    use std::os::windows::process::CommandExt;
    const CREATE_NO_WINDOW: u32 = 0x0800_0000;
    let out = std::process::Command::new("curl.exe")
        .args([
            "-sS",
            "-m",
            "8",
            "-x",
            &format!("http://127.0.0.1:{proxy_port}"),
            "https://www.cloudflare.com/cdn-cgi/trace",
        ])
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::null())
        .creation_flags(CREATE_NO_WINDOW)
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    let body = String::from_utf8_lossy(&out.stdout);
    let mut ip = String::new();
    let mut colo = String::new();
    for line in body.lines() {
        if let Some(v) = line.strip_prefix("ip=") {
            ip = v.trim().to_string();
        } else if let Some(v) = line.strip_prefix("colo=") {
            colo = v.trim().to_string();
        }
    }
    if ip.is_empty() || colo.is_empty() {
        return None;
    }
    Some((ip, colo))
}

/// Probe the real exit IP and its geo-IP location through the tunnel.
///
/// The country/city MUST come from a geo-IP database on the actual egress IP
/// (what IP check websites show). The Cloudflare trace `colo` is the
/// datacenter terminating the WARP session, not where the IP is registered:
/// with single-layer WARP from mainland China the traffic egresses through a
/// domestic Cloudflare CDN address (104.28.x geolocates to CN) while the
/// trace still reports `colo=AMS`/`SJC`; mapping colo to a country made the
/// client claim 荷兰/新加坡/美国 while every IP site showed 中国.
fn probe_exit_info_ipapi(proxy_port: u16) -> Option<(String, String, String)> {
    let d1 = Instant::now() + Duration::from_secs(7);
    let url = "http://ip-api.com/json/?fields=status,country,countryCode,city,query";
    match xehnext_core::http::fetch_via_http_proxy(proxy_port, url, d1, 8192) {
        Ok(body) => {
            if let Ok(v) = serde_json::from_str::<serde_json::Value>(&body)
                && v.get("status").and_then(|x| x.as_str()) == Some("success")
                && let Some(ip) = v.get("query").and_then(|x| x.as_str())
                && !ip.is_empty()
            {
                let cc = v
                    .get("countryCode")
                    .and_then(|x| x.as_str())
                    .unwrap_or("")
                    .to_string();
                let city = v
                    .get("city")
                    .and_then(|x| x.as_str())
                    .unwrap_or("")
                    .to_string();
                return Some((ip.to_string(), cc, city));
            }
            log::warn!("exit: ip-api unexpected body");
        }
        Err(e) => log::warn!("exit: ip-api failed: {e}"),
    }
    None
}

fn probe_exit_info_ipwho(proxy_port: u16) -> Option<(String, String, String)> {
    let d2 = Instant::now() + Duration::from_secs(7);
    match xehnext_core::http::fetch_via_http_proxy(proxy_port, "http://ipwho.is/", d2, 8192) {
        Ok(body) => {
            if let Ok(v) = serde_json::from_str::<serde_json::Value>(&body)
                && v.get("success").and_then(|x| x.as_bool()) == Some(true)
                && let Some(ip) = v.get("ip").and_then(|x| x.as_str())
                && !ip.is_empty()
            {
                let cc = v
                    .get("country_code")
                    .and_then(|x| x.as_str())
                    .unwrap_or("")
                    .to_string();
                let city = v
                    .get("city")
                    .and_then(|x| x.as_str())
                    .unwrap_or("")
                    .to_string();
                return Some((ip.to_string(), cc, city));
            }
        }
        Err(e) => log::warn!("exit: ipwho.is failed: {e}"),
    }
    None
}

fn probe_exit_info(proxy_port: u16, prefer_v6: bool) -> Option<(String, String, String)> {
    if prefer_v6 {
        // `ip-api.com` has no AAAA record (IPv4-only), so in IPv6 / dual-stack
        // mode probe `ipwho.is` and Cloudflare trace first to show the real IPv6 exit.
        if let Some(res) = probe_exit_info_ipwho(proxy_port) {
            return Some(res);
        }
        if let Some((ip, _)) = probe_cloudflare_trace(proxy_port) {
            return Some((ip, String::new(), String::new()));
        }
        return probe_exit_info_ipapi(proxy_port);
    }
    if let Some(res) = probe_exit_info_ipapi(proxy_port) {
        return Some(res);
    }
    if let Some(res) = probe_exit_info_ipwho(proxy_port) {
        return Some(res);
    }
    probe_cloudflare_trace(proxy_port).map(|(ip, _)| (ip, String::new(), String::new()))
}

/// Fast warm-tunnel latency race matching Android's `probe_latency_via_socks`:
/// races three lightweight `generate_204` endpoints concurrently over the local
/// HTTP proxy and returns the first valid HTTP 200/204 response RTT.
fn probe_warm_latency(proxy_port: u16) -> Option<i32> {
    use std::io::{Read, Write};
    use std::net::{SocketAddr, TcpStream};

    const TARGETS: &[(&str, &str)] = &[
        ("www.gstatic.com", "/generate_204"),
        ("connectivitycheck.gstatic.com", "/generate_204"),
        ("cp.cloudflare.com", "/generate_204"),
    ];
    let (tx, rx) = mpsc::channel::<i32>();
    for &(host, path) in TARGETS {
        let tx = tx.clone();
        std::thread::spawn(move || {
            let t0 = Instant::now();
            let addr = SocketAddr::from(([127, 0, 0, 1], proxy_port));
            let Ok(mut s) = TcpStream::connect_timeout(&addr, Duration::from_millis(2500)) else {
                return;
            };
            let _ = s.set_nodelay(true);
            let _ = s.set_read_timeout(Some(Duration::from_millis(3500)));
            let _ = s.set_write_timeout(Some(Duration::from_millis(2500)));
            let req = format!(
                "GET http://{host}{path} HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n\r\n"
            );
            if s.write_all(req.as_bytes()).is_err() {
                return;
            }
            let mut buf = [0u8; 32];
            let Ok(n) = s.read(&mut buf) else {
                return;
            };
            let head = String::from_utf8_lossy(&buf[..n]);
            if head.contains(" 204") || head.contains(" 200") {
                let ms = t0.elapsed().as_millis().max(1) as i32;
                let _ = tx.send(ms);
            }
        });
    }
    drop(tx);
    rx.recv_timeout(Duration::from_millis(4500)).ok()
}

/// WARP protocol key <-> home pill label.
/// Set while a Geo ruleset download/check is in flight (one at a time).
type GeoResultRx = mpsc::Receiver<Result<bool, String>>;

static GEO_DOWNLOADING: std::sync::atomic::AtomicBool =
    std::sync::atomic::AtomicBool::new(false);

/// Kick off a background Geo data download / freshness check. Prefers the live
/// tunnel's mixed port, otherwise builds a temporary underlay matching the
/// current mode (WARP protocol or subscription node) so the CDN mirrors are
/// reached quickly and reliably; direct CDN is only the last fallback.
fn launch_geo_task(
    shared_settings: Arc<Mutex<Settings>>,
    engine_shared: Option<Arc<Mutex<EngineShared>>>,
    rx_slot: Rc<RefCell<Option<GeoResultRx>>>,
    forced: bool,
    reason: &'static str,
) -> bool {
    if GEO_DOWNLOADING.swap(true, Ordering::SeqCst) {
        log::info!("geo: 已有下载/检查任务进行中，跳过（{reason}）");
        return false;
    }
    let (tx, rx) = mpsc::channel::<Result<bool, String>>();
    if let Ok(mut slot) = rx_slot.try_borrow_mut() {
        *slot = Some(rx);
    }
    let live_port = engine_shared.as_ref().and_then(|sh| {
        let st = sh.lock().ok()?;
        if st.phase == EnginePhase::Connected {
            shared_settings.lock().ok().map(|g| g.mixed_port)
        } else {
            None
        }
    });
    std::thread::spawn(move || {
        let res = (|| -> Result<bool, String> {
            let dir = xehnext_core::paths::core_dir()
                .ok_or_else(|| "未找到内核目录".to_string())?;
            let bin = dir.join("mihomo.exe");
            log::info!("geo: 开始任务（{reason}，forced={forced}）");
            if let Some(port) = live_port {
                let mut logf = |m: &str| log::info!("geo: {m}");
                return xehnext_core::geo::ensure_geo_fresh(
                    &dir, &bin, Some(port), forced, &mut logf,
                );
            }
            let snap = shared_settings
                .lock()
                .map(|g| g.clone())
                .unwrap_or_default();
            let work = xehnext_core::paths::work_dir();
            let via_underlay: Result<bool, String> = if snap.conn_mode == "subscription" {
                xehnext_core::engine::with_subscription_underlay(
                    &snap,
                    &bin,
                    &work,
                    &mut |m| log::info!("geo: {m}"),
                    |port| {
                        let mut logf = |m: &str| log::info!("geo: {m}");
                        xehnext_core::geo::ensure_geo_fresh(
                            &dir, &bin, Some(port), forced, &mut logf,
                        )
                    },
                )
            } else {
                let proto = xehnext_core::warpconf::WarpProto::parse(&snap.warp_proto);
                let family = snap.family.clone();
                xehnext_core::warpreg::with_temp_warp(
                    proto,
                    &family,
                    &bin,
                    &work,
                    &mut |m| log::info!("geo: {m}"),
                    |port| {
                        let mut logf = |m: &str| log::info!("geo: {m}");
                        xehnext_core::geo::ensure_geo_fresh(
                            &dir, &bin, Some(port), forced, &mut logf,
                        )
                    },
                )
            };
            match via_underlay {
                Ok(v) => Ok(v),
                Err(e) => {
                    log::warn!("geo: 经前置下载失败（{e}），尝试直连 CDN…");
                    let mut logf = |m: &str| log::info!("geo: {m}");
                    xehnext_core::geo::ensure_geo_fresh(&dir, &bin, None, true, &mut logf)
                }
            }
        })();
        GEO_DOWNLOADING.store(false, Ordering::SeqCst);
        let _ = tx.send(res);
    });
    true
}

/// Fetch the VPN Gate list through `proxy_port`. When `country` is non-empty,
/// only that ISO country code's metadata, UDP configs and provisional ip-api
/// class are refreshed; otherwise the full mirror pool is fetched.
fn fetch_classified_vpngate_country(
    proxy_port: u16,
    country: &str,
) -> Result<Vec<xehnext_core::vpngate::VpnGateNode>, String> {
    let want_cc = country.trim().to_ascii_uppercase();
    // Primary source: the community rolling pool (vpngate-list-mirror).
    match xehnext_core::vpngate::fetch_mirror_pool_for_country(proxy_port, &want_cc, &mut |m| {
        log::info!("vpngate: {m}")
    }) {
        Ok(nodes) if !nodes.is_empty() => {
            log::info!(
                "vpngate: mirror pool ready (scope={}, {} relays)",
                if want_cc.is_empty() { "all" } else { &want_cc },
                nodes.len(),
            );
            return Ok(nodes);
        }
        Ok(_) if !want_cc.is_empty() => {
            return Err(format!("镜像池中未找到国家 {want_cc} 的可用节点"));
        }
        Ok(_) => log::warn!("vpngate: 镜像池过滤后为空，回退官方 API"),
        Err(e) => log::warn!("vpngate: 镜像池不可用（{e}），回退官方 API"),
    }
    let mut nodes = xehnext_core::vpngate::fetch_nodes(Some(proxy_port))?;
    if !want_cc.is_empty() {
        nodes.retain(|n| n.country_short.eq_ignore_ascii_case(&want_cc));
        if nodes.is_empty() {
            return Err(format!("官方列表中未找到国家 {want_cc} 的可用节点"));
        }
    }
    let changed = xehnext_core::vpngate::enrich_classes_with_proxy(
        &mut nodes,
        proxy_port,
        &mut |m| log::info!("vpngate: {m}"),
    );
    log::info!(
        "vpngate: class cross-check updated {changed}/{} relays (ip-api + ipwho.is)",
        nodes.len()
    );
    Ok(nodes)
}

fn fetch_classified_vpngate(proxy_port: u16) -> Result<Vec<xehnext_core::vpngate::VpnGateNode>, String> {
    fetch_classified_vpngate_country(proxy_port, "")
}

/// Detect the primary local LAN IPv4 address for the LAN sharing display.
fn detect_lan_ipv4() -> Option<String> {
    use std::net::UdpSocket;
    let sock = UdpSocket::bind("0.0.0.0:0").ok()?;
    let _ = sock.connect("223.5.5.5:80");
    let ip = sock.local_addr().ok()?.ip();
    match ip {
        std::net::IpAddr::V4(v4) if !v4.is_loopback() && !v4.is_unspecified() => Some(v4.to_string()),
        _ => None,
    }
}

fn lan_share_addr(port: u16) -> String {
    detect_lan_ipv4()
        .map(|ip| format!("{ip}:{port}"))
        .unwrap_or_default()
}

/// Read Windows app theme preference (`true` = dark).
fn windows_prefers_dark() -> bool {
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        if let Ok(out) = std::process::Command::new("reg")
            .args([
                "query",
                r"HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize",
                "/v",
                "AppsUseLightTheme",
            ])
            .creation_flags(0x0800_0000)
            .output()
            && out.status.success()
        {
            let text = String::from_utf8_lossy(&out.stdout);
            if text.contains("0x0") {
                return true;
            }
            if text.contains("0x1") {
                return false;
            }
        }
    }
    false
}

fn resolve_theme_dark(theme: &str) -> bool {
    match theme {
        "dark" => true,
        "auto" => windows_prefers_dark(),
        _ => false,
    }
}

/// Parse `major.minor.patch` from a tag like `v1.2.3` or `1.2.3-beta`.
fn parse_semver(tag: &str) -> Option<(u64, u64, u64)> {
    let clean = tag.trim().trim_start_matches('v').trim_start_matches('V');
    let core = clean.split('-').next()?.split('+').next()?;
    let mut parts = core.split('.');
    let maj = parts.next()?.parse().ok()?;
    let min = parts.next().unwrap_or("0").parse().ok()?;
    let pat = parts.next().unwrap_or("0").parse().ok()?;
    Some((maj, min, pat))
}

fn push_warp_nodes(window: &crate::MainWindow, s: &Settings) {
    let en = s.lang == "en";
    let proto = xehnext_core::warpconf::WarpProto::parse(&s.warp_proto);
    let list = xehnext_core::warpreg::list_cached_endpoints(proto, &s.family);
    let eps: Vec<SharedString> = list.iter().map(|e| e.endpoint.clone().into()).collect();
    let protos: Vec<SharedString> = list
        .iter()
        .map(|e| warp_proto_label(&e.proto).into())
        .collect();
    let ms: Vec<i32> = list.iter().map(|e| e.delay_ms.min(i32::MAX as u64) as i32).collect();
    let speeds: Vec<SharedString> = list
        .iter()
        .map(|e| {
            if e.speed_mbps > 0.0 {
                format!("{:.1} Mbps", e.speed_mbps).into()
            } else {
                "—".into()
            }
        })
        .collect();
    let avail = list.iter().filter(|e| e.delay_ms > 0).count();
    let footer = if en {
        format!(
            "{} cached endpoints · {} measured · protocol {}",
            list.len(),
            avail,
            proto.label()
        )
    } else {
        format!(
            "共 {} 个缓存端点 · 已测速 {} · 协议 {}",
            list.len(),
            avail,
            proto.label()
        )
    };
    window.set_warp_eps(ModelRc::new(VecModel::from(eps)));
    window.set_warp_protos(ModelRc::new(VecModel::from(protos)));
    window.set_warp_ms(ModelRc::new(VecModel::from(ms)));
    window.set_warp_speeds(ModelRc::new(VecModel::from(speeds)));
    window.set_warp_footer(footer.into());
}

fn warp_proto_key_from_label(name: &str) -> &'static str {
    match name {
        "AWG" => "awg",
        "GOOL" => "gool",
        "MASQUE H3" => "masque",
        "MASQUE H2" => "masque_h2",
        "MASQUE in MASQUE" => "masque_mm",
        _ => "wg",
    }
}
fn warp_proto_label(key: &str) -> &'static str {
    match key {
        "awg" => "AWG",
        "gool" | "wwarp" => "GOOL",
        "masque" => "MASQUE H3",
        "masque_h2" | "masque-h2" => "MASQUE H2",
        "masque_mm" | "masque-mm" => "MASQUE in MASQUE",
        _ => "WireGuard",
    }
}

enum EngineCommand {
    Connect,
    Disconnect,
    Shutdown,
}

#[derive(Clone)]
struct EngineHandle {
    tx: Sender<EngineCommand>,
    shared: Arc<Mutex<EngineShared>>,
}

/// Spawn the engine thread: owns the unified outbound layer and processes
/// connect/disconnect commands off the UI thread, ticking the supervisors
/// every 250 ms so crashed sidecars are restarted without stalling the UI.
/// Snapshot file for the elevated TUN DNS guard (Go `dns-guard.json`).
fn dns_guard_path() -> PathBuf {
    xehnext_core::data_dir().join("dns-guard.json")
}

/// Restore leftovers from a previous elevated TUN session (idempotent).
fn restore_leftover_dns_guard() -> bool {
    let path = dns_guard_path();
    if xehnext_sys::dnsguard::load_snapshot(&path).is_none() {
        return false;
    }
    match xehnext_sys::dnsguard::restore_dns(&path) {
        Ok(()) => log::info!("dns guard: restored host resolvers from a previous session"),
        Err(e) => log::error!("dns guard: restore failed: {e}"),
    }
    true
}

/// Spawn the detached watchdog once per process. It waits on our PID and,
/// when we die without cleaning up (crash / Task Manager / kill), restores
/// both the system-proxy snapshot and the host DNS-guard snapshot.
fn spawn_watchdog(spawned: &mut bool) {
    if *spawned {
        return;
    }
    match std::env::current_exe().and_then(|exe| {
        spawn_detached(
            &exe,
            &[
                "watchdog".into(),
                "--client-pid".into(),
                std::process::id().to_string(),
            ],
        )
    }) {
        Ok(pid) => {
            *spawned = true;
            log::info!("watchdog: spawned pid {pid}");
        }
        Err(e) => log::error!("watchdog: spawn failed: {e}"),
    }
}

/// Verify the host resolver works through the guarded TUN DNS (memory rule:
/// a guard that cannot resolve must roll back). Runs on a helper thread with a
/// bounded wait because `ToSocketAddrs` has no timeout.
fn verify_dns_lookup(timeout: Duration) -> Result<String, String> {
    // Windows DNS Client needs a moment to pick up freshly changed adapter
    // resolvers; the first query after the guard can fail/timeout and succeed
    // on the next attempt. Retry within the overall budget instead of failing
    // the whole connect on a single transient timeout.
    let deadline = Instant::now() + timeout;
    let mut last_err = String::from("解析超时");
    for attempt in 0..4 {
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            break;
        }
        let wait = remaining.min(Duration::from_millis(2500));
        let (tx, rx) = mpsc::channel();
        std::thread::spawn(move || {
            let res = std::net::ToSocketAddrs::to_socket_addrs(&("example.org", 80))
                .map(|mut it| it.next().map(|a| a.ip().to_string()).unwrap_or_default())
                .map_err(|e| e.to_string());
            let _ = tx.send(res);
        });
        match rx.recv_timeout(wait) {
            Ok(Ok(ip)) if !ip.is_empty() => return Ok(ip),
            Ok(Ok(_)) => last_err = "解析结果为空".into(),
            Ok(Err(e)) => last_err = e,
            Err(_) => last_err = format!("解析超时(第{}次)", attempt + 1),
        }
        std::thread::sleep(Duration::from_millis(120));
    }
    Err(last_err)
}

fn engine_config_from_settings(s: &Settings) -> EngineConfig {
    EngineConfig {
        mixed_port: s.mixed_port,
        api_port: s.api_port,
        warp_mode: s.conn_mode != "subscription",
        warp_proto: xehnext_core::warpconf::WarpProto::parse(&s.warp_proto),
        psiphon: s.psiphon && !s.openvpn,
        psiphon_region: s.region.clone(),
        openvpn: s.openvpn && !s.psiphon,
        openvpn_node: s.openvpn_node.clone(),
        openvpn_region: s.openvpn_region.clone(),
        ..EngineConfig::default()
    }
}

/// Whether two settings snapshots differ in anything the engine render reads
/// (used to avoid rebuilding the engine — and re-running the geo check — when
/// nothing relevant changed).
fn engine_settings_changed(a: &Settings, b: &Settings) -> bool {
    a.mixed_port != b.mixed_port
        || a.api_port != b.api_port
        || a.proxy_mode != b.proxy_mode
        || a.family != b.family
        || a.allow_lan != b.allow_lan
        || a.lan_user != b.lan_user
        || a.lan_pass != b.lan_pass
        || a.tun_mode != b.tun_mode
        || a.psiphon != b.psiphon
        || a.region != b.region
        || a.openvpn != b.openvpn
        || a.openvpn_node != b.openvpn_node
        || a.openvpn_region != b.openvpn_region
        || a.domain_direct != b.domain_direct
        || a.domain_proxy != b.domain_proxy
        || a.active_proxy != b.active_proxy
        || a.conn_mode != b.conn_mode
        || a.warp_proto != b.warp_proto
}

// ---- Settings <-> UI index mapping -----------------------------------------

const REGION_CCS: [&str; 12] = [
    "US", "GB", "DE", "FR", "NL", "CA", "JP", "KR", "SG", "HK", "IN", "AU",
];

fn theme_to_idx(v: &str) -> i32 {
    match v {
        "light2" => 1,
        "dark" => 2,
        "auto" => 3,
        _ => 0,
    }
}
fn theme_from_idx(i: i32) -> &'static str {
    match i {
        1 => "light2",
        2 => "dark",
        3 => "auto",
        _ => "light",
    }
}
fn font_scale_factor(v: &str) -> f32 {
    match v {
        "small" => 0.9,
        "large" => 1.12,
        _ => 1.0,
    }
}
fn font_from_idx(i: i32) -> &'static str {
    match i {
        0 => "small",
        2 => "large",
        _ => "medium",
    }
}
fn font_to_idx(v: &str) -> i32 {
    match v {
        "small" => 0,
        "large" => 2,
        _ => 1,
    }
}
fn family_from_idx(i: i32) -> &'static str {
    match i {
        1 => "v6",
        2 => "both",
        _ => "v4",
    }
}
fn family_to_idx(v: &str) -> i32 {
    match v {
        "v6" => 1,
        "both" => 2,
        _ => 0,
    }
}
fn preset_from_idx(i: i32) -> &'static str {
    match i {
        0 => "bypass",
        1 => "blacklist",
        3 => "direct",
        4 => "custom",
        _ => "global",
    }
}
fn preset_to_idx(v: &str) -> i32 {
    match v {
        "bypass" => 0,
        "blacklist" => 1,
        "direct" => 3,
        "custom" => 4,
        _ => 2,
    }
}
fn region_to_idx(cc: &str) -> i32 {
    REGION_CCS
        .iter()
        .position(|c| c.eq_ignore_ascii_case(cc))
        .map(|p| p as i32 + 1)
        .unwrap_or(0)
}

// ---- Nodes page: real subscription rows (Phase 6/6d) -----------------------

#[derive(Clone)]
struct UiSubNode {
    name: String,
    cc: String,
    ip: String,
    ms: i32,
    err: bool,
    tag: String,
    pinned: bool,
    active: bool,
}

/// A subscription source at runtime: persisted settings fields + loaded nodes.
struct SubSourceRt {
    id: String,
    name: String,
    url: String,
    group: String,
    /// "url" (http/https fetch) or "file" (local path in `url`).
    kind: String,
    nodes: Vec<UiSubNode>,
    raw_proxies: Vec<xehnext_core::sub::ProxySpec>,
    loading: bool,
    error: Option<String>,
}

type SourceLoadRes = Result<(Vec<UiSubNode>, Vec<xehnext_core::sub::ProxySpec>), String>;
type SourceLoadRx = mpsc::Receiver<(String, SourceLoadRes)>;
type DelayResRx = mpsc::Receiver<Vec<(String, Result<u64, String>)>>;

struct SubUi {
    sources: Vec<SubSourceRt>,
    active_sub: String,
    /// UI language (true = English); region names, footers and tags in this
    /// model are rendered from it so switching language repushes rows.
    en: bool,
    region_filter: String,
    filter_up: bool,
    filter_star: bool,
    sort_name: bool,
    search_query: String,
    delay_busy: bool,
}

impl SubUi {
    fn loaded(&self) -> bool {
        !self.sources.is_empty()
    }
    fn all_nodes(&self) -> Vec<&UiSubNode> {
        self.sources.iter().flat_map(|s| s.nodes.iter()).collect()
    }
    fn active_nodes(&self) -> Vec<&UiSubNode> {
        let active_id = if self.sources.iter().any(|s| s.id == self.active_sub) {
            self.active_sub.as_str()
        } else {
            ""
        };
        self.sources
            .iter()
            .filter(|s| active_id.is_empty() || s.id == active_id)
            .flat_map(|s| s.nodes.iter())
            .collect()
    }
    fn active_specs(&self) -> Vec<xehnext_core::sub::ProxySpec> {
        use std::collections::HashSet;
        let active_id = if self.sources.iter().any(|s| s.id == self.active_sub) {
            self.active_sub.as_str()
        } else {
            ""
        };
        let mut seen = HashSet::new();
        let mut out = Vec::new();
        for s in self
            .sources
            .iter()
            .filter(|s| active_id.is_empty() || s.id == active_id)
        {
            for p in &s.raw_proxies {
                if !p.name.trim().is_empty() && seen.insert(p.name.clone()) {
                    out.push(p.clone());
                }
            }
        }
        out
    }
    fn active_loading(&self) -> bool {
        let active_id = if self.sources.iter().any(|s| s.id == self.active_sub) {
            self.active_sub.as_str()
        } else {
            ""
        };
        self.sources
            .iter()
            .filter(|s| active_id.is_empty() || s.id == active_id)
            .any(|s| s.loading)
    }
}

/// Display name for an ISO alpha-2 country code (Go regionName table); `en`
/// selects the English name. Hong Kong / Macao / Taiwan use the "…, China"
/// form.
fn region_name(cc: &str, en: bool) -> String {
    let (zh, english) = match cc {
        "JP" => ("日本", "Japan"), "KR" => ("韩国", "South Korea"),
        "US" => ("美国", "United States"), "GB" => ("英国", "United Kingdom"),
        "DE" => ("德国", "Germany"), "FR" => ("法国", "France"),
        "CA" => ("加拿大", "Canada"), "NL" => ("荷兰", "Netherlands"),
        "RU" => ("俄罗斯", "Russia"), "SG" => ("新加坡", "Singapore"),
        "HK" => ("中国香港", "Hong Kong, China"), "TW" => ("中国台湾", "Taiwan, China"),
        "TH" => ("泰国", "Thailand"), "VN" => ("越南", "Vietnam"),
        "IN" => ("印度", "India"), "AU" => ("澳大利亚", "Australia"),
        "BR" => ("巴西", "Brazil"), "TR" => ("土耳其", "Türkiye"),
        "PL" => ("波兰", "Poland"), "SE" => ("瑞典", "Sweden"),
        "CH" => ("瑞士", "Switzerland"), "IT" => ("意大利", "Italy"),
        "ES" => ("西班牙", "Spain"), "MY" => ("马来西亚", "Malaysia"),
        "ID" => ("印尼", "Indonesia"), "PH" => ("菲律宾", "Philippines"),
        "UA" => ("乌克兰", "Ukraine"), "RO" => ("罗马尼亚", "Romania"),
        "CZ" => ("捷克", "Czechia"), "AT" => ("奥地利", "Austria"),
        "BE" => ("比利时", "Belgium"), "DK" => ("丹麦", "Denmark"),
        "NO" => ("挪威", "Norway"), "FI" => ("芬兰", "Finland"),
        "PA" => ("巴拿马", "Panama"),
        "IE" => ("爱尔兰", "Ireland"), "PT" => ("葡萄牙", "Portugal"),
        "MX" => ("墨西哥", "Mexico"), "AR" => ("阿根廷", "Argentina"),
        "CL" => ("智利", "Chile"), "ZA" => ("南非", "South Africa"),
        "EG" => ("埃及", "Egypt"), "AE" => ("阿联酋", "United Arab Emirates"),
        "IL" => ("以色列", "Israel"), "SA" => ("沙特", "Saudi Arabia"),
        "KZ" => ("哈萨克", "Kazakhstan"), "GE" => ("格鲁吉亚", "Georgia"),
        "MD" => ("摩尔多瓦", "Moldova"), "BG" => ("保加利亚", "Bulgaria"),
        "HU" => ("匈牙利", "Hungary"), "GR" => ("希腊", "Greece"),
        "RS" => ("塞尔维亚", "Serbia"), "HR" => ("克罗地亚", "Croatia"),
        "SK" => ("斯洛伐克", "Slovakia"), "SI" => ("斯洛文尼亚", "Slovenia"),
        "LT" => ("立陶宛", "Lithuania"), "LV" => ("拉脱维亚", "Latvia"),
        "EE" => ("爱沙尼亚", "Estonia"), "IS" => ("冰岛", "Iceland"),
        "NZ" => ("新西兰", "New Zealand"), "CO" => ("哥伦比亚", "Colombia"),
        "PE" => ("秘鲁", "Peru"), "IR" => ("伊朗", "Iran"),
        "IQ" => ("伊拉克", "Iraq"), "JO" => ("约旦", "Jordan"),
        "LB" => ("黎巴嫩", "Lebanon"), "CN" => ("中国", "China"),
        "MO" => ("中国澳门", "Macao, China"), "MN" => ("蒙古", "Mongolia"),
        "PK" => ("巴基斯坦", "Pakistan"), "KH" => ("柬埔寨", "Cambodia"),
        "MM" => ("缅甸", "Myanmar"), "NP" => ("尼泊尔", "Nepal"),
        "LK" => ("斯里兰卡", "Sri Lanka"), "BD" => ("孟加拉", "Bangladesh"),
        _ => return cc.to_string(),
    };
    if en { english.to_string() } else { zh.to_string() }
}

/// The default-node setting is stored as the Chinese sentinel for Go config
/// compatibility; the UI shows a localized label instead.
const DEFAULT_NODE_SENTINEL: &str = "自动（延迟最低）";
const DEFAULT_NODE_EN: &str = "Auto (lowest latency)";

fn is_auto_default_node(v: &str) -> bool {
    v.is_empty() || v == DEFAULT_NODE_SENTINEL || v == DEFAULT_NODE_EN
}

fn localize_default_node(v: &str, en: bool) -> String {
    if is_auto_default_node(v) {
        (if en { DEFAULT_NODE_EN } else { DEFAULT_NODE_SENTINEL }).to_string()
    } else {
        v.to_string()
    }
}

/// Translate the two UI-facing subscription load errors produced in this file
/// (core parser/fetch errors are already English).
fn localize_sub_error(e: &str, en: bool) -> String {
    if !en {
        return e.to_string();
    }
    if e == "订阅中没有可用节点" {
        "No usable nodes in subscription".to_string()
    } else if let Some(rest) = e.strip_prefix("读取订阅失败 ") {
        format!("Failed to read subscription {rest}")
    } else {
        e.to_string()
    }
}

/// Localized (title, hint, current value) for an edit-row input dialog.
fn edit_dialog_texts(field: &str, st: &Settings, en: bool) -> (String, String, String) {
    match field {
        "mixed_port" => (
            if en { "Mixed Port" } else { "混合端口" }.to_string(),
            if en { "A local port between 1 and 65535" } else { "1–65535 之间的本地端口号" }.to_string(),
            st.mixed_port.to_string(),
        ),
        "lan_user" => (
            if en { "Shared Auth Username" } else { "共享认证用户名" }.to_string(),
            if en { "Leave blank for no authentication" } else { "留空表示不验证" }.to_string(),
            st.lan_user.clone(),
        ),
        "lan_pass" => (
            if en { "Shared Auth Password" } else { "共享认证密码" }.to_string(),
            if en { "Leave blank for no authentication" } else { "留空表示不验证" }.to_string(),
            st.lan_pass.clone(),
        ),
        "domain_direct" => (
            if en { "Direct Domains" } else { "直连域名" }.to_string(),
            if en { "Comma-separated, e.g. example.com, foo.cn" } else { "多个域名用逗号分隔，如 example.com, foo.cn" }.to_string(),
            st.domain_direct.clone(),
        ),
        "domain_proxy" => (
            if en { "Proxy Domains" } else { "代理域名" }.to_string(),
            if en { "Comma-separated domain list" } else { "多个域名用逗号分隔" }.to_string(),
            st.domain_proxy.clone(),
        ),
        "default_node" => (
            if en { "Default Node" } else { "默认节点" }.to_string(),
            if en { "Node name; leave blank for Auto (lowest latency)" } else { "填节点名；留空表示自动（延迟最低）" }.to_string(),
            localize_default_node(&st.default_node, en),
        ),
        other => (other.to_string(), String::new(), String::new()),
    }
}

/// Region chip bucket for a country code (matches the Go nodeRegionOf rules).
fn region_bucket(cc: &str) -> &'static str {
    match cc {
        "CN" | "HK" | "TW" | "JP" | "KR" | "SG" | "MY" | "TH" | "VN" | "ID" | "PH"
        | "IN" | "TR" | "AE" | "IL" | "SA" | "KZ" | "PK" | "KH" | "MM" | "NP" | "LK"
        | "BD" | "MN" | "MO" | "AM" | "GE" | "AZ" => "asia",
        "GB" | "DE" | "FR" | "NL" | "RU" | "UA" | "PL" | "ES" | "IT" | "PT" | "IE"
        | "AT" | "BE" | "CH" | "SE" | "NO" | "FI" | "DK" | "CZ" | "GR" | "HU" | "RO"
        | "BG" | "HR" | "RS" | "SK" | "SI" | "LT" | "LV" | "EE" | "IS" | "LU" | "MT"
        | "CY" | "BY" | "MD" => "eu",
        "US" | "CA" | "BR" | "AR" | "MX" | "CL" | "CO" | "PE" | "PR" => "am",
        "AU" | "NZ" | "GU" => "oc",
        _ => "",
    }
}

/// Parse subscription bytes into UI rows plus raw specs (same parser as the engine).
fn source_nodes_from_bytes(
    raw: &[u8],
    _src_id: &str,
    active_name: &str,
) -> SourceLoadRes {
    let parsed = xehnext_core::sub::parse_subscription(raw)?;
    if parsed.proxies.is_empty() {
        return Err("订阅中没有可用节点".into());
    }
    let mut out = Vec::with_capacity(parsed.proxies.len());
    for (i, p) in parsed.proxies.iter().enumerate() {
        let server = match p.fields.get("server") {
            Some(serde_json::Value::String(sv)) => sv.clone(),
            _ => String::new(),
        };
        let ip = if server.is_empty() { "—".into() } else { server };
        let tag = p.kind.clone();
        let is_active = if active_name.is_empty() {
            i == 0
        } else {
            p.name == active_name
        };
        out.push(UiSubNode {
            name: p.name.clone(),
            cc: p.cc.clone(),
            ip,
            ms: 0,
            err: false,
            tag,
            pinned: false,
            active: is_active,
        });
    }
    Ok((out, parsed.proxies))
}

/// Load one source (blocking; call from a worker thread for URLs).
fn load_source_nodes(
    src: &SubSourceRt,
    active_name: &str,
    timeout: std::time::Duration,
) -> SourceLoadRes {
    if src.kind == "url" {
        let raw = xehnext_core::sub::fetch_subscription(&src.url, timeout)?;
        source_nodes_from_bytes(&raw, &src.id, active_name)
    } else {
        let raw = std::fs::read(&src.url)
            .map_err(|e| format!("读取订阅失败 {}: {e}", src.url))?;
        source_nodes_from_bytes(&raw, &src.id, active_name)
    }
}

/// Display name for a newly imported source location.
fn source_name_from_location(loc: &str, kind: &str) -> String {
    if kind == "url" {
        return xehnext_core::sub::sub_name_from_url(loc);
    }
    std::path::Path::new(loc)
        .file_stem()
        .map(|s| s.to_string_lossy().into_owned())
        .unwrap_or_else(|| "订阅".to_string())
}

/// Push the filtered/sorted subscription rows into the nodes page model.
fn push_sub_rows(window: &crate::MainWindow, ui: &SubUi) {
    window.set_sub_real_mode(true);
    window.set_sub_has_sources(ui.loaded());
    window.set_sub_loading(ui.active_loading());
    window.set_sub_delay_busy(ui.delay_busy);
    let q = ui.search_query.trim().to_lowercase();
    let active = ui.active_nodes();
    let mut rows: Vec<&UiSubNode> = active
        .iter()
        .copied()
        .filter(|n| {
            let reg_ok = ui.region_filter.is_empty()
                || ui.region_filter == "all"
                || region_bucket(&n.cc) == ui.region_filter;
            let search_ok = q.is_empty()
                || n.name.to_lowercase().contains(&q)
                || n.ip.to_lowercase().contains(&q)
                || n.cc.to_lowercase().contains(&q)
                || n.tag.to_lowercase().contains(&q)
                || region_name(&n.cc, ui.en).to_lowercase().contains(&q);
            reg_ok && search_ok && (!ui.filter_up || n.ms > 0) && (!ui.filter_star || n.pinned)
        })
        .collect();
    if ui.sort_name {
        rows.sort_by_key(|a| a.name.to_lowercase());
    } else {
        // Measured first (ascending), untested next-to-last, timeouts last;
        // stable so equal keys keep their subscription order.
        rows.sort_by_key(|n| {
            if n.err {
                i64::MAX
            } else if n.ms > 0 {
                n.ms as i64
            } else {
                i64::MAX - 1
            }
        });
    }
    let names: Vec<SharedString> = rows.iter().map(|n| n.name.clone().into()).collect();
    let ccs: Vec<SharedString> = rows.iter().map(|n| n.cc.clone().into()).collect();
    let regions: Vec<SharedString> = rows
        .iter()
        .map(|n| region_name(&n.cc, ui.en).into())
        .collect();
    let ips: Vec<SharedString> = rows.iter().map(|n| n.ip.clone().into()).collect();
    let ms: Vec<i32> = rows.iter().map(|n| n.ms).collect();
    let errs: Vec<bool> = rows.iter().map(|n| n.err).collect();
    let tags: Vec<SharedString> = rows
        .iter()
        .map(|n| {
            if n.tag.is_empty() {
                if ui.en { "Sub" } else { "订阅" }.into()
            } else {
                n.tag.clone().into()
            }
        })
        .collect();
    let pins: Vec<bool> = rows.iter().map(|n| n.pinned).collect();
    let actives: Vec<bool> = rows.iter().map(|n| n.active).collect();
    window.set_sub_names(ModelRc::new(VecModel::from(names)));
    window.set_sub_ccs(ModelRc::new(VecModel::from(ccs)));
    window.set_sub_regions(ModelRc::new(VecModel::from(regions)));
    window.set_sub_ips(ModelRc::new(VecModel::from(ips)));
    window.set_sub_ms(ModelRc::new(VecModel::from(ms)));
    window.set_sub_errs(ModelRc::new(VecModel::from(errs)));
    window.set_sub_tags(ModelRc::new(VecModel::from(tags)));
    window.set_sub_pins(ModelRc::new(VecModel::from(pins)));
    window.set_sub_actives(ModelRc::new(VecModel::from(actives)));
    let total = active.len();
    let up = active.iter().filter(|n| n.ms > 0).count();
    let timeout = active.iter().filter(|n| n.err).count();
    let pinned = active.iter().filter(|n| n.pinned).count();
    let footer = if ui.delay_busy {
        if ui.en {
            format!("Testing latency for {total} node{}…", if total == 1 { "" } else { "s" })
        } else {
            format!("正在测试 {total} 个节点延迟…")
        }
    } else if ui.active_loading() && total == 0 {
        if ui.en {
            "Loading subscription…".to_string()
        } else {
            "正在加载订阅…".to_string()
        }
    } else if ui.en {
        format!(
            "{total} node{} · {up} available · {timeout} timeout · {pinned} pinned",
            if total == 1 { "" } else { "s" }
        )
    } else {
        format!("共 {total} 个节点 · 可用 {up} · 超时 {timeout} · 固定 {pinned}")
    };
    window.set_sub_footer_override(footer.into());
    push_submgr(window, ui);
}

/// Push the subscription-manager popup model and active source pill label.
fn push_submgr(window: &crate::MainWindow, ui: &SubUi) {
    let pill_label = ui
        .sources
        .iter()
        .find(|s| !ui.active_sub.is_empty() && s.id == ui.active_sub)
        .map(|s| s.name.clone())
        .unwrap_or_else(|| {
            if ui.en {
                "All Subscriptions".to_string()
            } else {
                "全部订阅".to_string()
            }
        });
    window.set_sub_pill_label_text(pill_label.into());
    let ids: Vec<SharedString> = ui.sources.iter().map(|s| s.id.clone().into()).collect();
    let names: Vec<SharedString> = ui.sources.iter().map(|s| s.name.clone().into()).collect();
    let subs: Vec<SharedString> = ui
        .sources
        .iter()
        .map(|s| {
            let group = if s.group.is_empty() {
                if ui.en { "Ungrouped" } else { "未分组" }
            } else {
                &s.group
            };
            let suffix = if s.loading {
                if ui.en {
                    " · Loading…".to_string()
                } else {
                    " · 加载中…".to_string()
                }
            } else {
                match &s.error {
                    Some(e) => {
                        if ui.en {
                            format!(" · Load failed: {}", localize_sub_error(e, true))
                        } else {
                            format!(" · 加载失败: {e}")
                        }
                    }
                    None => {
                        if ui.en {
                            format!(
                                " · {} node{}",
                                s.nodes.len(),
                                if s.nodes.len() == 1 { "" } else { "s" }
                            )
                        } else {
                            format!(" · {} 个节点", s.nodes.len())
                        }
                    }
                }
            };
            format!("{group}{suffix}").into()
        })
        .collect();
    let all_count: usize = ui.sources.iter().map(|s| s.nodes.len()).sum();
    window.set_submgr_ids(ModelRc::new(VecModel::from(ids)));
    window.set_submgr_names(ModelRc::new(VecModel::from(names)));
    window.set_submgr_subs(ModelRc::new(VecModel::from(subs)));
    window.set_submgr_all_sub(
        if ui.en {
            format!("Show all {all_count} node{}", if all_count == 1 { "" } else { "s" })
        } else {
            format!("显示全部 {all_count} 个节点")
        }
        .into(),
    );
}

/// Push the real subscription nodes into the home subscription picker and
/// pill (first 6 rows of the active view are shown).
fn push_home_sub(window: &crate::MainWindow, ui: &SubUi) {
    if !ui.loaded() {
        window.set_hn_real_mode(false);
        return;
    }
    window.set_hn_real_mode(true);
    let nodes = ui.all_nodes();
    let shown: Vec<&UiSubNode> = nodes.iter().copied().take(6).collect();
    window.set_hn_count(shown.len() as i32);
    let names: Vec<SharedString> = shown.iter().map(|n| n.name.clone().into()).collect();
    let ccs: Vec<SharedString> = shown.iter().map(|n| n.cc.clone().into()).collect();
    let ms: Vec<i32> = shown.iter().map(|n| n.ms).collect();
    let errs: Vec<bool> = shown.iter().map(|n| n.err).collect();
    window.set_hn_names(ModelRc::new(VecModel::from(names)));
    window.set_hn_ccs(ModelRc::new(VecModel::from(ccs)));
    window.set_hn_ms(ModelRc::new(VecModel::from(ms)));
    window.set_hn_errs(ModelRc::new(VecModel::from(errs)));
    if let Some(a) = nodes.iter().find(|n| n.active).or_else(|| nodes.first()) {
        window.set_home_node_name(a.name.clone().into());
        window.set_home_node_cc(a.cc.clone().into());
        window.set_home_node_ms(a.ms);
        window.set_home_node_err(a.err);
    }
}

/// Build runtime sources from settings + the XEHN_SUB_FILE dev override and
/// load the synchronous (file) sources immediately.
fn build_runtime_sources(settings: &Settings) -> Vec<SubSourceRt> {
    let mut sources: Vec<SubSourceRt> = settings
        .sub_sources
        .iter()
        .map(|s| SubSourceRt {
            id: s.id.clone(),
            name: s.name.clone(),
            url: s.url.clone(),
            group: s.group.clone(),
            kind: if s.kind.is_empty() { "file".into() } else { s.kind.clone() },
            nodes: Vec::new(),
            raw_proxies: Vec::new(),
            loading: false,
            error: None,
        })
        .collect();
    if let Ok(path) = std::env::var("XEHN_SUB_FILE")
        && !path.trim().is_empty()
        && !sources.iter().any(|s| s.url == path.trim())
    {
        let loc = path.trim().to_string();
        let name = source_name_from_location(&loc, "file");
        sources.push(SubSourceRt {
            id: "env".into(),
            name,
            url: loc,
            group: String::new(),
            kind: "file".into(),
            nodes: Vec::new(),
            raw_proxies: Vec::new(),
            loading: false,
            error: None,
        });
    }
    let active_name = if !settings.active_proxy.trim().is_empty() {
        settings.active_proxy.clone()
    } else {
        std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default()
    };
    for src in sources.iter_mut() {
        if src.kind == "file" {
            match load_source_nodes(src, &active_name, Duration::from_secs(5)) {
                Ok((nodes, specs)) => {
                    src.nodes = nodes;
                    src.raw_proxies = specs;
                }
                Err(e) => src.error = Some(e),
            }
        }
    }
    sources
}

/// Display label for the Psiphon egress region row.
fn psiphon_region_label(cc: &str, en: bool) -> String {
    if cc.trim().is_empty() {
        return if en { "Auto Select" } else { "自动选择" }.to_string();
    }
    let up = cc.trim().to_ascii_uppercase();
    for (code, zh, eng) in xehnext_core::regions::list() {
        if code == up {
            let name = if en { eng } else { zh };
            return format!("{name} · {up}");
        }
    }
    if let Some((_, zh, eng)) = xehnext_core::regions::psiphon_region(&up) {
        let name = if en { eng } else { zh };
        format!("{name} · {up}")
    } else {
        let name = region_name(&up, en);
        format!("{name} · {up}")
    }
}

/// Display label for the OpenVPN exit row: selected country, or "Auto".
fn openvpn_region_label(cc: &str, en: bool, node: &str) -> String {
    if cc.trim().is_empty() && node.trim().is_empty() {
        return if en { "Auto Select" } else { "自动选择" }.to_string();
    }
    let up = cc.trim().to_ascii_uppercase();
    let name = region_name(&up, en);
    if name == up {
        up
    } else {
        format!("{name} · {up}")
    }
}

/// Fill the shared exit picker (Psiphon region list / OpenVPN relays).
struct PickerRows {
    ids: Vec<SharedString>,
    flags: Vec<SharedString>,
    titles: Vec<SharedString>,
    subs: Vec<SharedString>,
    badges: Vec<SharedString>,
    extras: Vec<SharedString>,
    kinds: Vec<SharedString>,
    tags: Vec<SharedString>,
    expanded: Vec<bool>,
}

impl PickerRows {
    fn new() -> Self {
        Self {
            ids: Vec::new(),
            flags: Vec::new(),
            titles: Vec::new(),
            subs: Vec::new(),
            badges: Vec::new(),
            extras: Vec::new(),
            kinds: Vec::new(),
            tags: Vec::new(),
            expanded: Vec::new(),
        }
    }
    fn set_last_tag(&mut self, tag: impl Into<SharedString>) {
        if let Some(last) = self.tags.last_mut() {
            *last = tag.into();
        }
    }
    #[allow(clippy::too_many_arguments)]
    fn push(
        &mut self,
        id: impl Into<SharedString>,
        flag: impl Into<SharedString>,
        title: impl Into<SharedString>,
        sub: impl Into<SharedString>,
        badge: impl Into<SharedString>,
        extra: impl Into<SharedString>,
        kind: &str,
        open: bool,
    ) {
        self.ids.push(id.into());
        self.flags.push(flag.into());
        self.titles.push(title.into());
        self.subs.push(sub.into());
        self.badges.push(badge.into());
        self.extras.push(extra.into());
        self.kinds.push(kind.into());
        self.tags.push("".into());
        self.expanded.push(open);
    }
}

fn vpn_node_latency_label(n: &xehnext_core::vpngate::VpnGateNode, en: bool) -> String {
    if n.latency_ms > 0 {
        format!("{} ms", n.latency_ms)
    } else if n.latency_ms < 0 {
        (if en { "Timeout" } else { "超时" }).to_string()
    } else {
        // VPN Gate's own ping column is self-reported (often 1 ms) and not a
        // measurement: show "untested" until the latency test actually probes.
        (if en { "Untested" } else { "未测" }).to_string()
    }
}

/// Push the exit-picker rows. Psiphon: auto + the current region table (built-in
/// or the cached official list refreshed after a successful connection).
/// OpenVPN: auto + country rows (sorted by best latency); the expanded country
/// shows its top three relays underneath, each with TCP/UDP badge and latency.
fn push_picker_models(
    w: &crate::MainWindow,
    mode: &str,
    nodes: &[xehnext_core::vpngate::VpnGateNode],
    s: &Settings,
    expanded_cc: &str,
) {
    let en = s.lang == "en";
    let mut rows = PickerRows::new();
    rows.push(
        "",
        "",
        if en { "Auto Select" } else { "自动选择" },
        "",
        "",
        "",
        "auto",
        false,
    );
    if mode == "psiphon" {
        let regions = xehnext_core::regions::list();
        for (cc, zh, eng) in &regions {
            rows.push(
                cc.as_str(),
                cc.as_str(),
                if en { eng.clone() } else { zh.clone() },
                if en { zh.clone() } else { eng.clone() },
                "",
                "",
                "",
                false,
            );
        }
        w.set_vpn_picker_selected(s.region.clone().into());
        let status = if en {
            format!(
                "Psiphon server list · {} regions · auto-updated after connect",
                regions.len()
            )
        } else {
            format!(
                "Psiphon 服务器列表 · {} 个地区 · 连接成功后自动更新",
                regions.len()
            )
        };
        if !w.get_vp_busy() {
            w.set_vp_status(status.into());
        }
    } else {
        let expanded_up = expanded_cc.trim().to_ascii_uppercase();
        // Country aggregates: count, best measured latency (else API ping).
        struct Country {
            cc: String,
            count: usize,
            best_measured: i64,
            best_ping: i64,
        }
        let mut countries: Vec<Country> = Vec::new();
        for n in nodes {
            let cc = n.country_short.trim().to_ascii_uppercase();
            if cc.is_empty() {
                continue;
            }
            let entry = match countries.iter_mut().find(|c| c.cc == cc) {
                Some(c) => c,
                None => {
                    countries.push(Country {
                        cc: cc.clone(),
                        count: 0,
                        best_measured: 0,
                        best_ping: 0,
                    });
                    countries.last_mut().unwrap()
                }
            };
            entry.count += 1;
            if n.latency_ms > 0
                && (entry.best_measured == 0 || n.latency_ms < entry.best_measured)
            {
                entry.best_measured = n.latency_ms;
            } else if n.ping_ms > 0
                && n.latency_ms >= 0
                && (entry.best_ping == 0 || n.ping_ms < entry.best_ping)
            {
                entry.best_ping = n.ping_ms;
            }
        }
        countries.sort_by_key(|c| {
            let has_m = c.best_measured > 0;
            let lat = if has_m { c.best_measured } else { c.best_ping };
            (if has_m { 0 } else { 1 }, if lat > 0 { lat } else { i64::MAX }, c.cc.clone())
        });
        for c in &countries {
            let is_open = expanded_up == c.cc;
            let extra = if c.best_measured > 0 {
                format!("{} ms", c.best_measured)
            } else {
                (if en { "Untested" } else { "未测" }).to_string()
            };
            rows.push(
                format!("country:{}", c.cc),
                c.cc.clone(),
                region_name(&c.cc, en),
                if en {
                    format!("{} nodes", c.count)
                } else {
                    format!("{} 个节点", c.count)
                },
                "",
                extra,
                "country",
                is_open,
            );
            if is_open {
                let mut list: Vec<xehnext_core::vpngate::VpnGateNode> = nodes
                    .iter()
                    .filter(|n| n.country_short.eq_ignore_ascii_case(&c.cc))
                    .cloned()
                    .collect();
                xehnext_core::vpngate::sort_nodes(&mut list);
                for (idx, n) in list.into_iter().enumerate() {
                    let tag = n.class_tag(en);
                    rows.push(
                        n.id(),
                        format!("{:02}", idx + 1),
                        format!("{}:{}", n.ip, n.port),
                        "",
                        if n.is_tcp() { "TCP" } else { "UDP" },
                        vpn_node_latency_label(&n, en),
                        "node",
                        false,
                    );
                    rows.set_last_tag(tag);
                }
            }
        }
        let selected = if !s.openvpn_node.is_empty() {
            s.openvpn_node.clone()
        } else if !s.openvpn_region.is_empty() {
            format!("country:{}", s.openvpn_region.trim().to_ascii_uppercase())
        } else {
            String::new()
        };
        w.set_vpn_picker_selected(selected.into());
        let status = if en {
            format!(
                "{} nodes · {} countries · Auto Select tests all countries; click a country to test it alone",
                nodes.len(),
                countries.len()
            )
        } else {
            format!(
                "共 {} 个节点 · {} 个国家 · 自动选择测全部国家，点击某国可单独测该国",
                nodes.len(),
                countries.len()
            )
        };
        if !w.get_vp_busy() {
            w.set_vp_status(status.into());
        }
    }
    w.set_vp_ids(ModelRc::new(VecModel::from(rows.ids)));
    w.set_vp_flags(ModelRc::new(VecModel::from(rows.flags)));
    w.set_vp_titles(ModelRc::new(VecModel::from(rows.titles)));
    w.set_vp_subs(ModelRc::new(VecModel::from(rows.subs)));
    w.set_vp_badges(ModelRc::new(VecModel::from(rows.badges)));
    w.set_vp_extras(ModelRc::new(VecModel::from(rows.extras)));
    w.set_vp_kinds(ModelRc::new(VecModel::from(rows.kinds)));
    w.set_vp_tags(ModelRc::new(VecModel::from(rows.tags)));
    w.set_vp_expanded(ModelRc::new(VecModel::from(rows.expanded)));
}

static WARP_SCAN_RUNNING: std::sync::atomic::AtomicBool =
    std::sync::atomic::AtomicBool::new(false);
static WARP_SCAN_QUEUED: std::sync::atomic::AtomicBool =
    std::sync::atomic::AtomicBool::new(false);

/// Kick off a background WARP endpoint scan when the cache for the selected
/// protocol/family is missing or from an older format. Used at first launch and
/// when the user switches protocol (WireGuard / AWG / MASQUE).
fn spawn_warp_scan_if_needed(settings: Arc<Mutex<Settings>>, reason: &'static str) {
    if WARP_SCAN_RUNNING.swap(true, Ordering::SeqCst) {
        WARP_SCAN_QUEUED.store(true, Ordering::SeqCst);
        log::info!("scan: 已有扫描进行中，排队等待（{reason}）");
        return;
    }
    let requeue = settings.clone();
    let finish = move || {
        WARP_SCAN_RUNNING.store(false, Ordering::SeqCst);
        if WARP_SCAN_QUEUED.swap(false, Ordering::SeqCst) {
            spawn_warp_scan_if_needed(requeue.clone(), "queued");
        }
    };
    let finish_for_early = finish.clone();
    std::thread::spawn(move || {
        struct ScanGuard<F: Fn()>(F);
        impl<F: Fn()> Drop for ScanGuard<F> {
            fn drop(&mut self) {
                (self.0)();
            }
        }
        let _guard = ScanGuard(finish_for_early);
        let s = settings.lock().map(|g| g.clone()).unwrap_or_default();
        let proto = xehnext_core::warpconf::WarpProto::parse(&s.warp_proto);
        let family = s.family.clone();
        if reason != "manual-refresh" && xehnext_core::warpreg::cache_is_fresh(proto, &family) {
            return;
        }
        match xehnext_core::warpreg::ensure_account_for(Some(proto), &mut |m| log::info!("scan: {m}")) {
            Ok((_, acct)) => {
                if let Some(core_dir) = xehnext_core::paths::core_dir() {
                    let bin = core_dir.join("mihomo.exe");
                    let work = xehnext_core::paths::work_dir();
                    log::info!(
                        "scan: 开始扫描 WARP 端点（{} / {}，{reason}）",
                        proto.name(),
                        family
                    );
                    let ok = xehnext_core::warpreg::scan_endpoints(
                        &acct,
                        proto,
                        &family,
                        1280,
                        &bin,
                        &work,
                        &mut |m| log::info!("scan: {m}"),
                    );
                    log::info!(
                        "scan: 完成，{} 个可用端点已缓存（{} / {}）",
                        ok.len(),
                        proto.name(),
                        family
                    );
                } else {
                    log::warn!("scan: 未找到 core 目录，跳过端点扫描");
                }
            }
            Err(e) => log::error!("scan: 账号准备失败: {e}"),
        }
    });
}

/// First-launch WARP bootstrap (background): auto-register a device when no
/// account exists, then scan/cache working endpoints once per protocol/family.
fn run_warp_bootstrap(settings: Arc<Mutex<Settings>>) {
    log::info!("bootstrap: ensuring WARP account");
    let (_path, _acct) = match xehnext_core::warpreg::ensure_account(&mut |m| {
        log::info!("bootstrap: {m}")
    }) {
        Ok(v) => v,
        Err(e) => {
            log::error!("bootstrap: {e}");
            return;
        }
    };
    let s = settings.lock().map(|g| g.clone()).unwrap_or_default();
    let proto = xehnext_core::warpconf::WarpProto::parse(&s.warp_proto);
    let family = s.family.clone();
    if xehnext_core::warpreg::cache_is_fresh(proto, &family) {
        log::info!(
            "bootstrap: 已有 {} 个缓存端点（{} / {}），跳过首次扫描",
            xehnext_core::warpreg::cached_endpoints(proto, &family).len(),
            proto.name(),
            family
        );
        return;
    }
    spawn_warp_scan_if_needed(settings, "first-launch");
}

/// Push a settings model into the Slint window properties.
fn push_settings(window: &crate::MainWindow, s: &Settings) {
    window.set_set_autostart(s.autostart);
    window.set_set_autoconnect(s.auto_connect);
    window.set_set_closetotray(s.close_to_tray);
    window.set_set_tun(s.tun_mode);
    window.set_set_allowlan(s.allow_lan);
    // GOOL / MASQUE in MASQUE never use exits: force the toggles off in the
    // UI even if an older settings file still had them enabled.
    let chain_proto = xehnext_core::warpconf::WarpProto::parse(&s.warp_proto).is_chained();
    window.set_set_psiphon(s.psiphon && !chain_proto);
    window.set_set_openvpn(s.openvpn && !chain_proto);
    window.set_set_theme_index(theme_to_idx(&s.theme));
    window.set_set_lang_index(if s.lang == "en" { 1 } else { 0 });
    window.set_set_font_index(font_to_idx(&s.font_scale));
    window.set_set_family_index(family_to_idx(&s.family));
    window.set_set_preset_index(preset_to_idx(&s.proxy_mode));
    window.set_set_rank_index(if s.endpoint_rank == "speed" { 1 } else { 0 });
    window.set_set_region_index(region_to_idx(&s.region));
    window.set_set_mixed_port(s.mixed_port.to_string().into());
    window.set_set_lan_addr(lan_share_addr(s.mixed_port).into());
    window.set_set_lan_user(s.lan_user.clone().into());
    window.set_set_lan_pass(s.lan_pass.clone().into());
    window.set_set_core_version(
        (if s.lang == "en" {
            "Built-in X-Core"
        } else {
            "X-Core 内置"
        })
        .into(),
    );
    window.set_set_domain_direct(s.domain_direct.clone().into());
    window.set_set_domain_proxy(s.domain_proxy.clone().into());
    window.set_set_default_node(localize_default_node(&s.default_node, s.lang == "en").into());
    push_warp_nodes(window, s);
    let en = s.lang == "en";
    window.set_set_psiphon_region(psiphon_region_label(&s.region, en).into());
    window.set_set_vpn_region(
        openvpn_region_label(&s.openvpn_region, en, &s.openvpn_node).into(),
    );
}

/// Spawn the engine thread: owns the unified outbound layer and processes
/// connect/disconnect commands off the UI thread, ticking the supervisors
/// every 250 ms so crashed sidecars are restarted without stalling the UI.
/// `settings` is the live settings model (shared with the UI callback); the
/// engine is rebuilt from it on each new connection, and the health guard
/// probes the tunnel periodically and reconnects when it stops answering.
fn spawn_engine(settings: Arc<Mutex<Settings>>) -> (EngineHandle, std::thread::JoinHandle<()>) {
    let (tx, rx) = mpsc::channel::<EngineCommand>();
    let shared = Arc::new(Mutex::new(EngineShared {
        phase: EnginePhase::Stopped,
        last_error: String::new(),
        notice: String::new(),
        connected_at: None,
        exit_ip: String::new(),
        geo_cc: String::new(),
        city: String::new(),
        latency_ms: 0,
    }));
    let shared_thread = shared.clone();
    let join = std::thread::Builder::new()
        .name("xehnext-engine".into())
        .spawn(move || {
            let initial = settings.lock().map(|g| g.clone()).unwrap_or_default();
            let mut applied = initial.clone();
            let mut engine = Engine::new(engine_config_from_settings(&initial));
            let mut watchdog_spawned = false;
            let health_secs = env_ms("XEHN_HEALTH_SECS").unwrap_or(20).clamp(5, 3600);
            let mut guard = HealthGuard::new(Duration::from_secs(health_secs), 2);
            // OpenVPN: sliding-window degradation detector (40 s, 3 failures or
            // < 60 % success ratio over at least 4 probes).
            let mut ovpn_window =
                SlidingHealth::new(Duration::from_secs(40), 4, 3, 0.6);
            let mut last_ovpn_bw: Option<Instant> = None;
            let mut ovpn_notice_on = false;
            let (exit_tx, exit_rx) = mpsc::channel::<Option<(String, String, String)>>();
            let (lat_tx, lat_rx) = mpsc::channel::<Option<i32>>();
            let mut probe_in_flight = false;
            let mut last_probe: Option<Instant> = None;
            let mut last_ovpn_probe: Option<Instant> = None;
            loop {
                // Drain warm-latency race results.
                while let Ok(res) = lat_rx.try_recv() {
                    if let Some(ms) = res {
                        let mut st = shared_thread.lock().unwrap();
                        if matches!(st.phase, EnginePhase::Connected) {
                            log::info!("latency: warm race {ms} ms");
                            st.latency_ms = ms;
                        }
                    }
                }
                // Drain exit-IP lookup results (sent from the probe thread).
                while let Ok(res) = exit_rx.try_recv() {
                    probe_in_flight = false;
                    let mut st = shared_thread.lock().unwrap();
                    if matches!(st.phase, EnginePhase::Connected) {
                        match res {
                            Some((ip, cc, city)) => {
                                log::info!("exit: ip={ip} cc={cc} city={city}");
                                st.exit_ip = ip;
                                st.geo_cc = cc;
                                st.city = city;
                            }
                            None => log::warn!("exit: ip lookup failed (will retry)"),
                        }
                    }
                }
                // Reference for sleep/wake detection: a 250 ms wait that
                // returns seconds late means the machine was suspended.
                let wait_start = Instant::now();
                match rx.recv_timeout(Duration::from_millis(250)) {
                    Ok(EngineCommand::Connect) => {
                        let cur = settings.lock().map(|g| g.clone()).unwrap_or_default();
                        {
                            let mut st = shared_thread.lock().unwrap();
                            st.phase = EnginePhase::Connecting;
                            st.last_error.clear();
                            st.notice.clear();
                            st.exit_ip.clear();
                            st.geo_cc.clear();
                            st.city.clear();
                            st.latency_ms = 0;
                        }
                        if cur.tun_mode && !xehnext_sys::proc::is_elevated() {
                            let err = if cur.lang == "en" {
                                "TUN mode requires administrator privileges; run as administrator"
                                    .to_string()
                            } else {
                                "TUN 模式需要管理员权限，请以管理员身份运行".to_string()
                            };
                            log::error!("engine: connect refused: {err}");
                            let mut st = shared_thread.lock().unwrap();
                            st.phase = EnginePhase::Failed;
                            st.connected_at = None;
                            st.last_error = err;
                            continue;
                        }
                        // Rebuild from current settings whenever nothing is running
                        // and anything the render reads changed.
                        let any_running = engine.manager.enumerate().iter().any(|e| e.running);
                        let warp_needs_rebuild = cur.conn_mode != "subscription"
                            && !engine.warp_active
                            && !engine.xcore_native_warp;
                        if !any_running
                            && (engine_settings_changed(&applied, &cur) || warp_needs_rebuild)
                        {
                            engine = Engine::new(engine_config_from_settings(&cur));
                            applied = cur.clone();
                        }
                        if cur.tun_mode && !any_running {
                            let dll = xehnext_core::paths::core_dir()
                                .map(|d| d.join("wintun.dll"))
                                .filter(|p| p.is_file());
                            xehnext_sys::tun::reap_own_tun_adapters(
                                dll.as_deref(),
                                xehnext_sys::tun::OWN_TUN_PREFIXES,
                                &mut |m| log::info!("{m}"),
                            );
                        }
                        let target_name = if engine.xcore_native_warp {
                            "xcore"
                        } else if engine.warp_active {
                            "warp"
                        } else if cur.core_engine == "xcore" {
                            "xcore"
                        } else {
                            "mihomo"
                        };
                        log::info!("engine: connect requested -> {target_name} exit");
                        let outcome = engine.connect(&mut |line| log::info!("outbound: {line}"));
                        // NOTE: never hold `shared_thread` while doing slow host
                        // work (system-proxy COM calls, DNS guard LookupHost up
                        // to 6 s): the UI thread locks the same mutex every
                        // 120–200 ms, so holding it froze the window and made
                        // Windows show the spinning busy cursor.
                        match outcome {
                            Ok(report) => {
                                // System proxy: point WinINET at the verified
                                // mixed port, park the snapshot, and make sure
                                // a watchdog exists to restore it if we die.
                                let mut proxy_err: Option<String> = None;
                                if cur.tun_mode {
                                    log::info!("proxy: TUN 模式已启用，跳过系统代理设置");
                                } else if std::env::var("XEHN_NO_SYSPROXY").as_deref() != Ok("1") {
                                    match xehnext_sys::proxy::set_system_proxy(
                                        engine.config.mixed_port,
                                    ) {
                                        Ok(snap) => {
                                            if let Err(e) = host::save_proxy_snapshot(&snap) {
                                                log::error!("proxy: {e}");
                                            }
                                            spawn_watchdog(&mut watchdog_spawned);
                                            log::info!(
                                                "proxy: system proxy -> 127.0.0.1:{}",
                                                engine.config.mixed_port
                                            );
                                        }
                                        Err(e) => {
                                            log::error!("proxy: set system proxy failed: {e}");
                                            proxy_err = Some(e);
                                        }
                                    }
                                }
                                if proxy_err.is_none() && cur.tun_mode {
                                    if engine.tun_self_dns() {
                                        // X-Core TUN configures 198.18.0.2 /
                                        // fdfe:dcba:9876::2 on the TUN adapter
                                        // itself; Windows DNS Client prefers
                                        // it (lowest metric), so physical
                                        // adapters are left untouched.
                                        log::info!(
                                            "dns guard: X-Core TUN 自带 DNS（198.18.0.2 / fdfe:dcba:9876::2），跳过主机解析器改写"
                                        );
                                    } else {
                                    // Host DNS guard (dual-stack): point every Up
                                    // adapter at the non-local TUN peers, verify the
                                    // read-back and a real lookup; any failure rolls
                                    // back and fails the connect.
                                    use xehnext_sys::dnsguard::{TUN_DNS_V4, TUN_DNS_V6};
                                    // Spawn the watchdog BEFORE touching host
                                    // resolvers: if we crash or get killed right
                                    // after the guard lands, the watchdog still
                                    // restores the snapshot.
                                    spawn_watchdog(&mut watchdog_spawned);
                                    match xehnext_sys::dnsguard::guard_dns(
                                        TUN_DNS_V4,
                                        TUN_DNS_V6,
                                        &dns_guard_path(),
                                    ) {
                                        Ok(n) => {
                                            log::info!(
                                                "dns guard: 已将 {n} 个在线适配器的 IPv4/IPv6 解析器指向隧道 {TUN_DNS_V4} / {TUN_DNS_V6}"
                                            );
                                            match verify_dns_lookup(Duration::from_secs(6)) {
                                                Ok(ip) => log::info!(
                                                    "dns guard: LookupHost 验证通过 (example.org -> {ip})"
                                                ),
                                                Err(e) => {
                                                    log::error!(
                                                        "dns guard: LookupHost 验证失败: {e}，还原主机解析器"
                                                    );
                                                    let _ = xehnext_sys::dnsguard::restore_dns(
                                                        &dns_guard_path(),
                                                    );
                                                    proxy_err =
                                                        Some(format!("DNS guard 验证失败: {e}"));
                                                }
                                            }
                                        }
                                        Err(e) => {
                                            log::error!("dns guard: {e}");
                                            proxy_err = Some(format!("DNS guard 失败: {e}"));
                                        }
                                    }
                                    }
                                }
                                if let Some(e) = proxy_err {
                                    engine.disconnect(&mut |line| {
                                        log::info!("outbound: {line}")
                                    });
                                    host::restore_proxy_from_snapshot(&mut |line| {
                                        log::info!("{line}")
                                    });
                                    let _ = xehnext_sys::dnsguard::restore_dns(&dns_guard_path());
                                    let mut st = shared_thread.lock().unwrap();
                                    st.phase = EnginePhase::Failed;
                                    st.connected_at = None;
                                    st.exit_ip.clear();
                                    st.geo_cc.clear();
                                    st.city.clear();
                                    st.latency_ms = 0;
                                    st.last_error = if cur.lang == "en" {
                                        format!("System proxy setup failed: {e}")
                                    } else {
                                        format!("系统代理设置失败: {e}")
                                    };
                                    log::error!("engine: connect failed: {}", st.last_error);
                                } else {
                                    guard.reset();
                                    ovpn_window.reset();
                                    ovpn_notice_on = false;
                                    last_ovpn_probe = Some(Instant::now());
                                    last_ovpn_bw = Some(Instant::now());
                                    {
                                        let mut st = shared_thread.lock().unwrap();
                                        st.phase = EnginePhase::Connected;
                                        st.notice.clear();
                                        st.connected_at = Some(Instant::now());
                                        st.latency_ms = report.latency_ms as i32;
                                    }
                                    log::info!(
                                        "engine: connected via {} ({} ms, attempts {})",
                                        report.to.as_str(),
                                        report.latency_ms,
                                        report.attempts
                                    );
                                    // Exit IP lookup + warm latency race run off-thread through the tunnel.
                                    probe_in_flight = true;
                                    last_probe = Some(Instant::now());
                                    let tx = exit_tx.clone();
                                    let ltx = lat_tx.clone();
                                    let port = engine.config.mixed_port;
                                    let prefer_v6 = cur.family != "v4";
                                    std::thread::spawn(move || {
                                        let _ = tx.send(probe_exit_info(port, prefer_v6));
                                    });
                                    std::thread::spawn(move || {
                                        let _ = ltx.send(probe_warm_latency(port));
                                    });
                                }
                            }
                            Err(err) => {
                                let mut st = shared_thread.lock().unwrap();
                                st.phase = EnginePhase::Failed;
                                st.notice.clear();
                                st.connected_at = None;
                                st.exit_ip.clear();
                                st.geo_cc.clear();
                                st.city.clear();
                                st.latency_ms = 0;
                                st.last_error = err.clone();
                                drop(st);
                                log::error!("engine: connect failed: {err}");
                            }
                        }
                    }
                    Ok(EngineCommand::Disconnect) => {
                        log::info!("engine: disconnect requested");
                        host::restore_proxy_from_snapshot(&mut |line| log::info!("{line}"));
                        if xehnext_sys::dnsguard::load_snapshot(&dns_guard_path()).is_some() {
                            match xehnext_sys::dnsguard::restore_dns(&dns_guard_path()) {
                                Ok(()) => log::info!("dns guard: 已还原主机解析器"),
                                Err(e) => log::error!("dns guard: 还原失败: {e}"),
                            }
                        }
                        engine.disconnect(&mut |line| log::info!("outbound: {line}"));
                        guard.reset();
                        ovpn_window.reset();
                        ovpn_notice_on = false;
                        let mut st = shared_thread.lock().unwrap();
                        st.phase = EnginePhase::Stopped;
                        st.notice.clear();
                        st.connected_at = None;
                        st.last_error.clear();
                        st.exit_ip.clear();
                        st.geo_cc.clear();
                        st.city.clear();
                        st.latency_ms = 0;
                        probe_in_flight = false;
                    }
                    Ok(EngineCommand::Shutdown) | Err(RecvTimeoutError::Disconnected) => {
                        log::info!("engine: shutting down");
                        host::restore_proxy_from_snapshot(&mut |line| log::info!("{line}"));
                        if xehnext_sys::dnsguard::load_snapshot(&dns_guard_path()).is_some() {
                            let _ = xehnext_sys::dnsguard::restore_dns(&dns_guard_path());
                        }
                        engine.manager.shutdown(&mut |line| log::info!("outbound: {line}"));
                        break;
                    }
                    Err(RecvTimeoutError::Timeout) => {
                        let now = Instant::now();
                        // The loop wakes every 250 ms; a multi-second gap means
                        // the machine slept or was suspended: probe immediately.
                        let resumed =
                            now.duration_since(wait_start) > Duration::from_secs(3);
                        if resumed {
                            log::info!("health: 检测到休眠/唤醒后的时间跳变，立即执行健康探测");
                        }
                        let connected =
                            matches!(shared_thread.lock().unwrap().phase, EnginePhase::Connected);
                        if connected {
                            // Retry the exit lookup if the first attempt failed.
                            if !probe_in_flight
                                && shared_thread.lock().unwrap().exit_ip.is_empty()
                                && last_probe.is_none_or(|t| t.elapsed() > Duration::from_secs(10))
                            {
                                probe_in_flight = true;
                                last_probe = Some(Instant::now());
                                let tx = exit_tx.clone();
                                let port = engine.config.mixed_port;
                                let prefer_v6 = applied.family != "v4";
                                std::thread::spawn(move || {
                                    let _ = tx.send(probe_exit_info(port, prefer_v6));
                                });
                            }
                            engine.manager.tick(&mut |line| log::info!("outbound: {line}"));
                            if resumed {
                                guard.reset();
                                guard.should_check(now); // re-arm timer
                            }
                            let health_kind = engine.target_kind();
                            // OpenVPN exits can wedge behind a flaky volunteer
                            // relay: probe every 8 s with a 6 s ceiling using an
                            // IP-literal URL (no tunnel DNS). A 40 s sliding
                            // window catches intermittent failures that the old
                            // "2 consecutive failures" rule never saw.
                            let health_due = if health_kind == xehnext_core::ExitKind::OpenVpn {
                                if resumed
                                    || last_ovpn_probe
                                        .is_none_or(|t| t.elapsed() >= Duration::from_secs(8))
                                {
                                    last_ovpn_probe = Some(now);
                                    true
                                } else {
                                    false
                                }
                            } else {
                                resumed || guard.should_check(now)
                            };
                            let mut need_recover = false;
                            let mut recover_reason = String::new();
                            if health_due {
                                let health_to = match health_kind {
                                    xehnext_core::ExitKind::OpenVpn => Duration::from_secs(6),
                                    xehnext_core::ExitKind::Psiphon => Duration::from_secs(12),
                                    _ => Duration::from_secs(8),
                                };
                                let h = engine.manager.health(health_kind, health_to);
                                if health_kind == xehnext_core::ExitKind::OpenVpn {
                                    let pinned = !engine.config.openvpn_node.trim().is_empty();
                                    let mut deg = ovpn_window.record(now, h.up);
                                    if !h.up {
                                        log::warn!(
                                            "health: OpenVPN 数据面探测失败：{}",
                                            h.detail
                                        );
                                    }
                                    // Every ~45 s also sample sustained bandwidth:
                                    // a relay can stay reachable yet collapse to a
                                    // few hundred Kbps (the 4K stall failure mode).
                                    let bw_due = h.up
                                        && last_ovpn_bw.is_none_or(|t| {
                                            now.duration_since(t) >= Duration::from_secs(45)
                                        });
                                    if bw_due {
                                        last_ovpn_bw = Some(now);
                                        if let Some(bps) = engine
                                            .manager
                                            .bandwidth(xehnext_core::ExitKind::OpenVpn)
                                        {
                                            let mbps = bps * 8.0 / 1e6;
                                            if bps
                                                < xehnext_core::vpngate::OPENVPN_SESSION_MIN_BPS
                                            {
                                                log::warn!(
                                                    "health: OpenVPN 出口带宽劣化（{:.2} Mbps < {:.2} Mbps），计入健康窗口",
                                                    mbps,
                                                    xehnext_core::vpngate::OPENVPN_SESSION_MIN_BPS
                                                        * 8.0
                                                        / 1e6
                                                );
                                                deg = ovpn_window.record(now, false);
                                            } else {
                                                log::info!(
                                                    "health: OpenVPN 出口带宽采样 {:.2} Mbps",
                                                    mbps
                                                );
                                            }
                                        }
                                    }
                                    match deg {
                                        Some(d) => {
                                            let relay = engine
                                                .manager
                                                .current_relay(xehnext_core::ExitKind::OpenVpn)
                                                .unwrap_or_default();
                                            let summary = format!(
                                                "最近 {} 次探测 {} 次失败（成功率 {:.0}%）",
                                                d.total,
                                                d.failures,
                                                d.ok_ratio * 100.0
                                            );
                                            if pinned {
                                                if !ovpn_notice_on {
                                                    log::warn!(
                                                        "health: 固定节点 {} 质量劣化（{}）；保持固定节点不自动切换，建议切换节点或改用自动选择",
                                                        relay,
                                                        summary
                                                    );
                                                    ovpn_notice_on = true;
                                                    let en = settings
                                                        .lock()
                                                        .map(|s| s.lang == "en")
                                                        .unwrap_or(false);
                                                    shared_thread.lock().unwrap().notice = if en {
                                                        "Fixed node quality is poor; switch node or use Auto".into()
                                                    } else {
                                                        "固定节点质量差，建议切换节点或改用自动选择".into()
                                                    };
                                                }
                                                if d.all_failed && d.total >= 3 {
                                                    need_recover = true;
                                                    recover_reason = format!(
                                                        "固定节点 {} 连续无响应（{}），重试同一节点",
                                                        relay, summary
                                                    );
                                                }
                                            } else {
                                                if !ovpn_notice_on {
                                                    log::warn!(
                                                        "health: 自动模式 OpenVPN 出口质量劣化（{}），切换下一个中继",
                                                        summary
                                                    );
                                                }
                                                if !relay.is_empty() {
                                                    xehnext_core::vpngate::mark_relay_degraded(
                                                        &relay,
                                                    );
                                                }
                                                need_recover = true;
                                                recover_reason =
                                                    format!("自动模式质量劣化（{}）", summary);
                                            }
                                        }
                                        None => {
                                            if ovpn_notice_on {
                                                log::info!("health: OpenVPN 出口健康窗口恢复");
                                                ovpn_notice_on = false;
                                                shared_thread.lock().unwrap().notice.clear();
                                            }
                                            guard.record(true);
                                        }
                                    }
                                } else if h.up {
                                    guard.record(true);
                                } else {
                                    log::warn!("health: 数据面探测失败：{}", h.detail);
                                    if guard.record(false) {
                                        need_recover = true;
                                        recover_reason = format!(
                                            "连续 {} 次探测失败",
                                            guard.consecutive_failures()
                                        );
                                    }
                                }
                            }
                            if need_recover {
                                log::warn!("health: {}，尝试自愈重连", recover_reason);
                                engine.manager.disconnect(&mut |line| {
                                    log::info!("outbound: {line}")
                                });
                                match engine.connect(&mut |line| {
                                    log::info!("outbound: {line}")
                                }) {
                                    Ok(r) => {
                                        guard.reset();
                                        ovpn_window.reset();
                                        ovpn_notice_on = false;
                                        last_ovpn_probe = Some(Instant::now());
                                        last_ovpn_bw = Some(Instant::now());
                                        log::info!(
                                            "health: 自愈重连成功 ({} ms)",
                                            r.latency_ms
                                        );
                                        let mut st = shared_thread.lock().unwrap();
                                        st.notice.clear();
                                        st.connected_at = Some(Instant::now());
                                        st.latency_ms = r.latency_ms as i32;
                                        st.exit_ip.clear();
                                        st.geo_cc.clear();
                                        st.city.clear();
                                        drop(st);
                                        probe_in_flight = false;
                                        last_probe = None;
                                    }
                                    Err(e) => {
                                        log::error!("health: 自愈重连失败: {e}");
                                        let mut st = shared_thread.lock().unwrap();
                                        st.phase = EnginePhase::Failed;
                                        st.notice.clear();
                                        st.connected_at = None;
                                        st.exit_ip.clear();
                                        st.geo_cc.clear();
                                        st.city.clear();
                                        st.latency_ms = 0;
                                        st.last_error = e;
                                    }
                                }
                            }
                        } else {
                            guard.reset();
                            ovpn_window.reset();
                            if ovpn_notice_on {
                                ovpn_notice_on = false;
                                shared_thread.lock().unwrap().notice.clear();
                            }
                        }
                    }
                }
            }
        })
        .expect("spawn engine thread");
    (EngineHandle { tx, shared }, join)
}

fn env_ms(name: &str) -> Option<u64> {
    std::env::var(name).ok()?.trim().parse::<u64>().ok()
}

/// Filled annular-sector polygon for the connecting ring arc, on a 100-unit
/// viewbox centred at (50, 50). Go `ringFraction`: a 30% sweep travelling at
/// 220°/s starting from -90° (12 o'clock) + t*220 (mod 360). Slint's software
/// renderer skips stroked Path arcs, hence a filled polygon instead of a
/// stroked arc.
fn spin_arc_path(start_deg: f32, frac: f32, stroke_ratio: f32) -> String {
    let r_out = 50.0_f32;
    let r_in = 50.0 - stroke_ratio * 100.0;
    let sweep = 360.0 * frac;
    let steps = (sweep / 5.0).ceil().max(2.0) as i32;
    let pt = |r: f32, deg: f32| -> (f32, f32) {
        let a = deg.to_radians();
        (50.0 + r * a.cos(), 50.0 + r * a.sin())
    };
    let mut s = String::with_capacity(512);
    for i in 0..=steps {
        let a = start_deg + sweep * (i as f32 / steps as f32);
        let (x, y) = pt(r_out, a);
        if i == 0 {
            s.push_str(&format!("M {x:.2} {y:.2}"));
        } else {
            s.push_str(&format!(" L {x:.2} {y:.2}"));
        }
    }
    for i in (0..=steps).rev() {
        let a = start_deg + sweep * (i as f32 / steps as f32);
        let (x, y) = pt(r_in, a);
        s.push_str(&format!(" L {x:.2} {y:.2}"));
    }
    s.push_str(" Z");
    s
}

fn log_memory(tag: &str) {
    match memory_stats() {
        Some(stats) => log::info!(
            "memory {tag}: working set {:.1} MB, private {:.1} MB",
            stats.working_set_mb,
            stats.private_mb
        ),
        None => log::warn!("memory {tag}: unavailable"),
    }
}

fn arg_value(args: &[String], flag: &str) -> Option<String> {
    args.iter()
        .position(|a| a == flag)
        .and_then(|i| args.get(i + 1).cloned())
}

/// Hidden subcommand: `xehn rpc-helper --pipe <name>`.
///
/// Sidecar helper that connects back to the shell's named pipe using the token
/// from `XEHN_RPC_TOKEN` and serves JSON-RPC (`ping` / `status` / `shutdown`).
/// Phase 3 uses it to prove IPC, token handshake and env injection end-to-end;
/// Phase 7 reuses the same transport for a WARP helper.
fn maybe_run_helper() -> Option<i32> {
    let args: Vec<String> = std::env::args().collect();
    if args.get(1).map(String::as_str) != Some("rpc-helper") {
        return None;
    }
    let Some(pipe) = arg_value(&args, "--pipe") else {
        eprintln!("rpc-helper: missing --pipe");
        return Some(2);
    };
    let token = match std::env::var(xehnext_ipc::TOKEN_ENV) {
        Ok(t) if !t.is_empty() => t,
        _ => {
            eprintln!("rpc-helper: missing {}", xehnext_ipc::TOKEN_ENV);
            return Some(3);
        }
    };
    let started = Instant::now();
    let mut conn = match xehnext_ipc::connect_pipe(&pipe, Duration::from_secs(10)) {
        Ok(c) => c,
        Err(e) => {
            eprintln!("rpc-helper: connect {pipe}: {e}");
            return Some(1);
        }
    };
    if let Err(e) = xehnext_ipc::client_handshake(&mut conn, &token, "helper") {
        eprintln!("rpc-helper: handshake: {e}");
        return Some(4);
    }
    let mut handler = |method: &str, params: serde_json::Value| -> Result<serde_json::Value, xehnext_ipc::RpcError> {
        match method {
            "ping" => Ok(serde_json::json!({ "pong": true, "pid": std::process::id() })),
            "status" => Ok(serde_json::json!({
                "pid": std::process::id(),
                "uptime_ms": started.elapsed().as_millis() as u64,
                "gogc": std::env::var("GOGC").ok(),
                "gomemlimit": std::env::var("GOMEMLIMIT").ok(),
                "echo": params,
            })),
            other => Err(xehnext_ipc::RpcError::method_not_found(other)),
        }
    };
    match xehnext_ipc::serve(&mut conn, &mut handler) {
        Ok(()) => Some(0),
        Err(e) => {
            eprintln!("rpc-helper: serve: {e}");
            Some(5)
        }
    }
}

/// Hidden subcommand: `xehn watchdog --client-pid <pid>`.
///
/// A detached, hidden helper spawned with the first system-proxy activation.
/// It blocks on the shell process handle (no polling, no CPU) and, when the
/// shell dies without disconnecting (crash / task manager / kill), restores
/// the parked system-proxy snapshot and clears the file. If the shell was
/// closed cleanly the snapshot file is already gone, so the watchdog's wake-up
/// is a no-op.
fn maybe_run_watchdog() -> Option<i32> {
    let args: Vec<String> = std::env::args().collect();
    if args.get(1).map(String::as_str) != Some("watchdog") {
        return None;
    }
    let Some(pid) = arg_value(&args, "--client-pid").and_then(|s| s.trim().parse::<u32>().ok())
    else {
        eprintln!("watchdog: missing or bad --client-pid");
        return Some(2);
    };
    let _ = init_logging();
    log::info!("watchdog: guarding client pid {pid}");
    wait_for_pid_exit(pid);
    log::info!("watchdog: client pid {pid} exited, restoring host state");
    host::restore_proxy_from_snapshot(&mut |line| log::info!("watchdog: {line}"));
    let dns_snap = dns_guard_path();
    if xehnext_sys::dnsguard::load_snapshot(&dns_snap).is_some() {
        match xehnext_sys::dnsguard::restore_dns(&dns_snap) {
            Ok(()) => log::info!("watchdog: restored host DNS resolvers from snapshot"),
            Err(e) => log::error!("watchdog: DNS restore failed: {e}"),
        }
    }
    Some(0)
}

fn main() {
    if let Some(code) = maybe_run_helper() {
        std::process::exit(code);
    }
    if let Some(code) = maybe_run_watchdog() {
        std::process::exit(code);
    }
    let started = Instant::now();

    // Single instance: the first process owns the mutex; later launches wake
    // the existing window and exit without touching the log file. When
    // relaunched via UAC for TUN mode, wait briefly for the old process to exit.
    let from_uac = std::env::args().any(|a| a == "--from-uac");
    let _instance_guard = {
        let deadline = Instant::now()
            + if from_uac {
                Duration::from_secs(4)
            } else {
                Duration::ZERO
            };
        loop {
            match acquire_single_instance(INSTANCE_MUTEX) {
                Ok(SingleInstance::Owner(guard)) => break guard,
                Ok(SingleInstance::AlreadyRunning) if Instant::now() < deadline => {
                    std::thread::sleep(Duration::from_millis(100));
                }
                Ok(SingleInstance::AlreadyRunning) => {
                    activate_window(WINDOW_TITLE);
                    return;
                }
                Err(err) => {
                    eprintln!("single-instance mutex failed: {err}");
                    return;
                }
            }
        }
    };

    let log_path = init_logging();
    log::info!(
        "shell starting: version {} pid {}",
        APP_VERSION,
        std::process::id()
    );
    if let Some(path) = &log_path {
        log::info!("log file: {}", path.display());
    }

    if set_app_user_model_id(APP_USER_MODEL_ID) {
        log::info!("AppUserModelID set: {APP_USER_MODEL_ID}");
    } else {
        log::warn!("AppUserModelID could not be set: {APP_USER_MODEL_ID}");
    }
    // A previous session killed before restoring the proxy leaves a snapshot
    // file behind; put the machine back before doing anything else.
    if host::restore_proxy_from_snapshot(&mut |line| log::info!("{line}")) {
        log::info!("shell startup: restored leftover system proxy from a previous session");
    }
    let _ = restore_leftover_dns_guard();

    let window = match MainWindow::new() {
        Ok(window) => window,
        Err(err) => {
            log::error!("failed to create main window: {err}");
            return;
        }
    };
    // Version string matches the Go client's shortVersion() ("v" + version).
    window.set_app_version(format!("v{APP_VERSION}").into());

    // Persistent settings (Phase 5/6): load once and push into the UI state.
    let settings = Settings::load();
    log::info!(
        "settings: theme={} proxy_mode={} port={} tun={} autostart={} auto_connect={}",
        settings.theme,
        settings.proxy_mode,
        settings.mixed_port,
        settings.tun_mode,
        settings.autostart,
        settings.auto_connect
    );
    push_settings(&window, &settings);
    let shared_settings_early = Arc::new(Mutex::new(settings.clone()));

    // Nodes page / home picker / subscription manager data (Phase 6b/6c/6d):
    // runtime sources from settings.sub_sources + the XEHN_SUB_FILE dev override.
    let input_field = Rc::new(RefCell::new(String::new()));
    let pending_rxs: Rc<RefCell<Vec<SourceLoadRx>>> = Rc::new(RefCell::new(Vec::new()));
    let delay_rx: Rc<RefCell<Option<DelayResRx>>> = Rc::new(RefCell::new(None));
    // Exit picker state: VPN Gate relays (embedded snapshot / cache) and the
    // worker channels for refresh + latency test.
    let vp_nodes: Rc<RefCell<Vec<xehnext_core::vpngate::VpnGateNode>>> =
        Rc::new(RefCell::new(xehnext_core::vpngate::load_cached()));
    enum VpDelayEvent {
        Progress {
            text: String,
            progress: f32,
        },
        WaveUpdate {
            updates: Vec<(String, i64)>,
            text: String,
            progress: f32,
        },
        Done {
            list: Vec<xehnext_core::vpngate::VpnGateNode>,
            ok: usize,
            fail: usize,
            err: Option<String>,
        },
    }
    type VpRefreshRx = mpsc::Receiver<Result<Vec<xehnext_core::vpngate::VpnGateNode>, String>>;
    type VpDelayRx = mpsc::Receiver<VpDelayEvent>;
    type PsiphonRegionsRx = mpsc::Receiver<Result<Vec<String>, String>>;
    let vp_refresh_rx: Rc<RefCell<Option<VpRefreshRx>>> = Rc::new(RefCell::new(None));
    let vp_delay_rx: Rc<RefCell<Option<VpDelayRx>>> = Rc::new(RefCell::new(None));
    let vp_expanded: Rc<RefCell<String>> = Rc::new(RefCell::new(String::new()));
    let geo_rx: Rc<RefCell<Option<GeoResultRx>>> = Rc::new(RefCell::new(None));
    let geo_pending_bypass = Rc::new(Cell::new(false));
    let psiphon_regions_rx: Rc<RefCell<Option<PsiphonRegionsRx>>> =
        Rc::new(RefCell::new(None));
    let initial_sources = build_runtime_sources(&settings);
    let mut initial_active_sub = settings.active_sub.clone();
    if !initial_active_sub.is_empty()
        && !initial_sources.iter().any(|s| s.id == initial_active_sub)
    {
        log::info!("sub: clearing stale active_sub '{initial_active_sub}'");
        initial_active_sub.clear();
        if let Ok(mut g) = shared_settings_early.lock() {
            g.active_sub.clear();
            let _ = g.save();
        }
    }
    let sub_ui = Rc::new(RefCell::new(SubUi {
        sources: initial_sources,
        active_sub: initial_active_sub.clone(),
        en: settings.lang == "en",
        region_filter: "all".into(),
        filter_up: false,
        filter_star: false,
        sort_name: false,
        search_query: String::new(),
        delay_busy: false,
    }));
    {
        let ui = sub_ui.borrow();
        let loaded: usize = ui.sources.iter().map(|s| s.nodes.len()).sum();
        log::info!(
            "sub: {} source(s), {} node(s) loaded for the UI",
            ui.sources.len(),
            loaded
        );
    }
    push_sub_rows(&window, &sub_ui.borrow());
    push_home_sub(&window, &sub_ui.borrow());
    window.set_nodes_active_sub(initial_active_sub.into());
    if settings.conn_mode == "subscription" {
        window.set_conn_mode("subscription".into());
        window.set_nodes_sub_mode(true);
    }
    window.set_home_auto_select(false);

    // Background source loader: loads the given source ids sequentially on a
    // worker thread and sends `(id, result)` back; the poll timer applies them.
    let launch_loads: Rc<dyn Fn(Vec<String>)> = {
        let sub_ui = sub_ui.clone();
        let pending_rxs = pending_rxs.clone();
        let shared_settings = shared_settings_early.clone();
        Rc::new(move |ids: Vec<String>| {
            if ids.is_empty() {
                return;
            }
            let active_name = shared_settings
                .lock()
                .map(|s| s.active_proxy.clone())
                .ok()
                .filter(|s| !s.trim().is_empty())
                .unwrap_or_else(|| std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default());
            let mut jobs: Vec<(String, String, String, String)> = Vec::new();
            {
                let mut ui = sub_ui.borrow_mut();
                for id in &ids {
                    if let Some(src) = ui.sources.iter_mut().find(|s| &s.id == id) {
                        src.loading = true;
                        src.error = None;
                        jobs.push((
                            src.id.clone(),
                            src.kind.clone(),
                            src.url.clone(),
                            src.name.clone(),
                        ));
                    }
                }
            }
            if jobs.is_empty() {
                return;
            }
            let (tx, rx) = mpsc::channel();
            pending_rxs.borrow_mut().push(rx);
            std::thread::spawn(move || {
                for (id, kind, url, name) in jobs {
                    let spec = SubSourceRt {
                        id: id.clone(),
                        name,
                        url,
                        group: String::new(),
                        kind,
                        nodes: Vec::new(),
                        raw_proxies: Vec::new(),
                        loading: false,
                        error: None,
                    };
                    let res = load_source_nodes(&spec, &active_name, Duration::from_secs(20));
                    if tx.send((id, res)).is_err() {
                        break;
                    }
                }
            });
        })
    };
    // Kick off async loads for URL sources that have no nodes yet.
    {
        let ids: Vec<String> = sub_ui
            .borrow()
            .sources
            .iter()
            .filter(|s| s.kind == "url" && s.nodes.is_empty())
            .map(|s| s.id.clone())
            .collect();
        if !ids.is_empty() {
            log::info!("sub: loading {} url source(s) in background", ids.len());
            launch_loads(ids);
            push_sub_rows(&window, &sub_ui.borrow());
        }
    }

    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let shared_settings = shared_settings_early.clone();
        window.on_sub_node_picked(move |name| {
            log::info!("nodes: active node picked: {name}");
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                for src in ui.sources.iter_mut() {
                    for n in src.nodes.iter_mut() {
                        n.active = n.name == name.as_str();
                    }
                }
            }
            if let Ok(mut s) = shared_settings.lock() {
                s.active_proxy = name.to_string();
                if let Err(e) = s.save() {
                    log::error!("settings: save failed: {e}");
                }
            }
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
                push_home_sub(&w, &sub_ui.borrow());
                w.set_home_node_name(name.clone());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        window.on_sub_toggle_pin(move |name| {
            let mut pinned_now = false;
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                for src in ui.sources.iter_mut() {
                    for n in src.nodes.iter_mut() {
                        if n.name == name.as_str() {
                            n.pinned = !n.pinned;
                            pinned_now = n.pinned;
                        }
                    }
                }
            }
            log::info!(
                "nodes: pin {name} -> {}",
                if pinned_now { "pinned" } else { "unpinned" }
            );
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let shared_settings = shared_settings_early.clone();
        window.on_hn_node_picked(move |name| {
            log::info!("home: active node picked: {name}");
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                for src in ui.sources.iter_mut() {
                    for n in src.nodes.iter_mut() {
                        n.active = n.name == name.as_str();
                    }
                }
            }
            if let Ok(mut s) = shared_settings.lock() {
                s.active_proxy = name.to_string();
                if let Err(e) = s.save() {
                    log::error!("settings: save failed: {e}");
                }
            }
            if let Some(w) = weak.upgrade() {
                w.set_home_auto_select(false);
                w.set_home_node_open(false);
                push_sub_rows(&w, &sub_ui.borrow());
                push_home_sub(&w, &sub_ui.borrow());
                w.set_home_node_name(name.clone());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        window.on_sub_filter_changed(move |region, up, star, sort_name| {
            log::info!(
                "nodes: filter region={region} up={up} star={star} sort_name={sort_name}"
            );
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                ui.region_filter = region.to_string();
                ui.filter_up = up;
                ui.filter_star = star;
                ui.sort_name = sort_name;
            }
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        window.on_sub_search_changed(move |text| {
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                ui.search_query = text.to_string();
            }
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let shared_settings = shared_settings_early.clone();
        window.on_submgr_picked(move |id| {
            let id = id.to_string();
            log::info!("sub: switch view -> {}", if id.is_empty() { "all" } else { &id });
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                ui.active_sub = id.clone();
            }
            if let Ok(mut st) = shared_settings.lock() {
                st.active_sub = id.clone();
                let _ = st.save();
            }
            if let Some(w) = weak.upgrade() {
                w.set_nodes_submgr_open(false);
                w.set_nodes_active_sub(id.into());
                push_sub_rows(&w, &sub_ui.borrow());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let input_field = input_field.clone();
        let shared_settings = shared_settings_early.clone();
        window.on_submgr_edit(move |id| {
            let Some(w) = weak.upgrade() else { return };
            let id = id.to_string();
            let en = shared_settings
                .lock()
                .map(|s| s.lang == "en")
                .unwrap_or(false);
            let existing = sub_ui
                .borrow()
                .sources
                .iter()
                .find(|s| s.id == id)
                .map(|s| (s.url.clone(), s.group.clone()));
            let Some((url, group)) = existing else {
                log::warn!("sub: edit source {id} not found");
                return;
            };
            let init = if group.trim().is_empty() {
                url
            } else {
                format!("{url} | {group}")
            };
            *input_field.borrow_mut() = format!("edit_sub:{id}");
            w.set_nodes_submgr_open(false);
            w.set_input_title((if en { "Edit Subscription" } else { "编辑订阅" }).into());
            w.set_input_hint(
                (if en {
                    "Edit URL or file path; optional group: address | group"
                } else {
                    "修改订阅地址或文件路径；可选分组：地址 | 分组"
                })
                .into(),
            );
            w.set_input_value(init.into());
            w.set_input_error("".into());
            w.set_input_confirm((if en { "Save" } else { "保存" }).into());
            w.set_input_open(true);
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let shared_settings = shared_settings_early.clone();
        window.on_submgr_delete(move |id| {
            let id = id.to_string();
            log::info!("sub: delete source {id}");
            let mut active_proxy_still_exists = false;
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                ui.sources.retain(|s| s.id != id);
                if ui.active_sub == id {
                    ui.active_sub.clear();
                }
                active_proxy_still_exists = ui.sources.iter().any(|s| {
                    s.nodes.iter().any(|n| n.active)
                });
            }
            if let Ok(mut st) = shared_settings.lock() {
                st.sub_sources.retain(|s| s.id != id);
                if st.active_sub == id {
                    st.active_sub.clear();
                }
                if !active_proxy_still_exists
                    && !st.active_proxy.is_empty()
                    && !sub_ui
                        .borrow()
                        .sources
                        .iter()
                        .any(|s| s.nodes.iter().any(|n| n.name == st.active_proxy))
                {
                    st.active_proxy.clear();
                }
                if let Err(e) = st.save() {
                    log::error!("settings: save failed: {e}");
                }
                if let Some(w) = weak.upgrade() {
                    w.set_nodes_active_sub(st.active_sub.clone().into());
                }
            }
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
                push_home_sub(&w, &sub_ui.borrow());
            }
        });
    }
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let launch_loads = launch_loads.clone();
        window.on_sub_refresh_requested(move || {
            let ids: Vec<String> = sub_ui.borrow().sources.iter().map(|s| s.id.clone()).collect();
            log::info!("sub: refresh requested for {} source(s)", ids.len());
            launch_loads(ids);
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
            }
        });
    }

    if let Ok(spec) = std::env::var("XEHN_START_PAGE")
        && let Ok(page) = spec.trim().parse::<i32>()
    {
        window.set_current_page(page);
        log::info!("start page override: {page}");
    }
    match std::env::var("XEHN_DEMO_POPUP").as_deref() {
        Ok("mode") => window.set_nodes_mode_open(true),
        Ok("proto") => window.set_proto_open(true),
        Ok("homesub") => {
            window.set_conn_mode("subscription".into());
        }
        Ok("homenode") => {
            window.set_conn_mode("subscription".into());
            window.set_home_node_open(true);
        }
        Ok("sub") => {
            window.set_current_page(1);
            window.set_nodes_sub_mode(true);
        }
        Ok("addmenu") => {
            window.set_current_page(1);
            window.set_nodes_sub_mode(true);
            window.set_nodes_add_open(true);
        }
        Ok("submgr") => {
            window.set_current_page(1);
            window.set_nodes_sub_mode(true);
            window.set_nodes_submgr_open(true);
        }
        Ok("theme" | "lang" | "fontscale" | "family" | "preset" | "rank" | "region") => {
            let which = std::env::var("XEHN_DEMO_POPUP").unwrap_or_default();
            window.set_current_page(3);
            if which == "region" {
                window.set_set_psiphon(true);
            }
            window.set_settings_drop(which.into());
        }
        Ok("vpnregion") => {
            window.set_set_openvpn(true);
            window.set_vp_mode("openvpn".into());
            let snap = shared_settings_early.lock().map(|g| g.clone()).unwrap_or_else(|e| e.into_inner().clone());
            let ex = if snap.openvpn_region.is_empty() { "JP".to_string() } else { snap.openvpn_region.trim().to_ascii_uppercase() };
            *vp_expanded.borrow_mut() = ex.clone();
            push_picker_models(&window, "openvpn", &vp_nodes.borrow(), &snap, &ex);
            window.set_vpn_picker_open(true);
            window.set_vpn_picker_expanded(false);
            window.set_vpn_anchor_x(770.0);
            window.set_vpn_anchor_w(176.0);
            window.set_vpn_anchor_y(560.0);
        }
        Ok("psiphonregion") => {
            window.set_set_psiphon(true);
            window.set_vp_mode("psiphon".into());
            let snap = shared_settings_early.lock().map(|g| g.clone()).unwrap_or_else(|e| e.into_inner().clone());
            push_picker_models(&window, "psiphon", &vp_nodes.borrow(), &snap, "");
            window.set_vpn_picker_open(true);
            window.set_vpn_picker_expanded(false);
            window.set_vpn_anchor_x(770.0);
            window.set_vpn_anchor_w(176.0);
            window.set_vpn_anchor_y(560.0);
        }
        Ok("vpnregion-expanded") => {
            window.set_vpn_picker_open(true);
            window.set_vpn_picker_expanded(true);
            window.set_vpn_picker_selected("JP".into());
            window.set_vpn_anchor_x(0.0);
            window.set_vpn_anchor_w(0.0);
            window.set_vpn_anchor_y(0.0);
        }
        _ => {}
    }
    // Settings dropdown demo: XEHN_START_PAGE=3 with the OpenVPN exit on and
    // the picker opened from its region row (anchor is computed by the page,
    // so only the toggle states are preset here).
    if std::env::var("XEHN_DEMO_SETTINGS").as_deref() == Ok("openvpn") {
        window.set_current_page(3);
        window.set_set_openvpn(true);
    }
    if std::env::var("XEHN_DEMO_SETTINGS").as_deref() == Ok("allowlan") {
        window.set_current_page(3);
        window.set_set_allowlan(true);
    }

    // Theme: settings.theme drives the palette (XEHN_THEME=dark still forces
    // dark for diagnostics/screenshots).
    let env_theme = std::env::var("XEHN_THEME").unwrap_or_default();
    let dark = env_theme == "dark" || (env_theme.is_empty() && resolve_theme_dark(&settings.theme));
    let theme2 = !dark
        && (env_theme == "light2" || (env_theme.is_empty() && settings.theme == "light2"));
    let dark_now = Rc::new(Cell::new(dark));
    let theme2_now = Rc::new(Cell::new(theme2));
    apply_palette(&window, dark, theme2);
    apply_font_scale(&window, font_scale_factor(&settings.font_scale));
    apply_language(&window, settings.lang == "en");
    log::info!(
        "theme: {}",
        if dark { "dark" } else if theme2 { "light2" } else { "light" }
    );

    // Logs page footer: the engine log path (Phase 3 will own the file).
    window.set_log_path(log_dir().join("xehn.log").to_string_lossy().into_owned().into());

    // Mode selection: an explicit XEHN_DEMO* variable keeps the static demo
    // state used for appearance work; otherwise the real engine thread drives
    // session state and the 日志 page.
    let demo_env = std::env::var("XEHN_DEMO").ok();
    let demo_logs = std::env::var("XEHN_DEMO_LOGS").as_deref() == Ok("1");
    let engine_mode =
        demo_env.is_none() && std::env::var("XEHN_ENGINE").as_deref() != Ok("0");

    // Logs page model: demo lines when asked, otherwise the live log ring.
    let log_query = Rc::new(RefCell::new(String::new()));
    let log_scroll = Rc::new(RefCell::new(0usize));
    {
        window.set_logs_has(demo_logs || engine_mode);
        if demo_logs {
            apply_logs(&window, 0, "", 0);
        } else if engine_mode {
            apply_store_logs(&window, 0, "", 0);
        }
        let weak = window.as_weak();
        let log_query_tab = log_query.clone();
        let log_scroll_tab = log_scroll.clone();
        window.on_logs_tab_picked(move |tab| {
            log::info!("logs tab: {tab}");
            if let Some(w) = weak.upgrade() {
                w.set_logs_tab(tab);
                let q = log_query_tab.borrow().clone();
                let sc = *log_scroll_tab.borrow();
                if demo_logs {
                    apply_logs(&w, tab, &q, sc);
                } else if engine_mode {
                    apply_store_logs(&w, tab, &q, sc);
                }
            }
        });
        let weak = window.as_weak();
        let log_query_changed = log_query.clone();
        let log_scroll_query = log_scroll.clone();
        window.on_logs_query_changed(move |text| {
            if let Ok(mut q) = log_query_changed.try_borrow_mut() {
                *q = text.to_string();
            }
            if let Ok(mut sc) = log_scroll_query.try_borrow_mut() {
                *sc = 0;
            }
            if let Some(w) = weak.upgrade() {
                let q = log_query_changed.borrow().clone();
                let tab = w.get_logs_tab();
                if demo_logs {
                    apply_logs(&w, tab, &q, 0);
                } else if engine_mode {
                    apply_store_logs(&w, tab, &q, 0);
                }
            }
        });
        let weak = window.as_weak();
        let log_query_scroll = log_query.clone();
        let log_scroll_ev = log_scroll.clone();
        window.on_logs_scrolled(move |delta| {
            let Some(w) = weak.upgrade() else { return };
            if let Ok(mut sc) = log_scroll_ev.try_borrow_mut() {
                *sc = if delta > 0 {
                    sc.saturating_add(delta as usize)
                } else {
                    sc.saturating_sub(delta.unsigned_abs() as usize)
                };
            }
            let q = log_query_scroll.borrow().clone();
            let tab = w.get_logs_tab();
            let sc = *log_scroll_ev.borrow();
            if demo_logs {
                apply_logs(&w, tab, &q, sc);
            } else if engine_mode {
                apply_store_logs(&w, tab, &q, sc);
            }
        });
        let weak = window.as_weak();
        let log_query_action = log_query.clone();
        let log_scroll_action = log_scroll.clone();
        window.on_logs_action(move |action| {
            let Some(w) = weak.upgrade() else { return };
            let q = log_query_action.borrow().clone();
            let tab = w.get_logs_tab();
            match action.as_str() {
                "copy" => {
                    let text = current_log_text(demo_logs, tab, &q);
                    match xehnext_sys::clipboard::set_clipboard_text(&text) {
                        Ok(()) => log::info!(
                            "logs: copied {} line(s) to clipboard",
                            text.lines().count()
                        ),
                        Err(e) => log::error!("logs: copy failed: {e}"),
                    }
                }
                "export" => {
                    let text = current_log_text(demo_logs, tab, &q);
                    let stamp: String = local_timestamp()
                        .chars()
                        .filter(|c| c.is_ascii_digit())
                        .collect();
                    let dir = log_dir();
                    let path = dir.join(format!("export-{stamp}.log"));
                    if let Err(e) = fs::create_dir_all(&dir).and_then(|_| fs::write(&path, &text)) {
                        log::error!("logs: export failed: {e}");
                    } else {
                        log::info!(
                            "logs: exported {} line(s) to {}",
                            text.lines().count(),
                            path.display()
                        );
                    }
                }
                "clear" => {
                    if demo_logs {
                        log::info!("logs: clear ignored (demo log lines)");
                    } else if let Ok(mut ring) = LOG_RING.lock() {
                        ring.clear();
                        LOG_SEQ.fetch_add(1, Ordering::Relaxed);
                        drop(ring);
                        if let Ok(mut sc) = log_scroll_action.try_borrow_mut() {
                            *sc = 0;
                        }
                        apply_store_logs(&w, tab, &q, 0);
                        w.set_logs_has(store_total() > 0);
                        log::info!("logs: cleared");
                    }
                }
                other => log::warn!("logs: unknown action {other}"),
            }
        });
    }

    // Engine thread (real connect/disconnect). Spawned before callbacks so the
    // connect button and the 200 ms UI timer can talk to it.
    let shared_settings = shared_settings_early.clone();
    let engine: Option<(EngineHandle, std::thread::JoinHandle<()>)> = if engine_mode {
        Some(spawn_engine(shared_settings.clone()))
    } else {
        None
    };
    // First-launch WARP bootstrap: auto-register an account if none exists
    // and scan/cache working endpoints (only in real engine mode).
    if engine_mode {
        let s = shared_settings.clone();
        std::thread::spawn(move || run_warp_bootstrap(s));
    }

    // Exit picker callbacks (Psiphon regions / OpenVPN VPN Gate relays).
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let vp_nodes = vp_nodes.clone();
        let vp_expanded = vp_expanded.clone();
        window.on_exit_picker_opened(move |mode| {
            let Some(w) = weak.upgrade() else { return };
            let s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            if mode.as_str() == "openvpn" && !s.openvpn_region.trim().is_empty() {
                *vp_expanded.borrow_mut() = s.openvpn_region.trim().to_ascii_uppercase();
            }
            push_picker_models(
                &w,
                mode.as_str(),
                &vp_nodes.borrow(),
                &s,
                &vp_expanded.borrow(),
            );
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let vp_nodes = vp_nodes.clone();
        let vp_expanded = vp_expanded.clone();
        window.on_vp_picked(move |id| {
            let Some(w) = weak.upgrade() else { return };
            let mode = w.get_vp_mode().to_string();
            let id = id.to_string();
            let mut s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            let mut close = true;
            if mode == "psiphon" {
                s.region = id.clone();
                log::info!(
                    "exit picker: psiphon region -> {}",
                    if id.is_empty() { "auto" } else { id.as_str() }
                );
            } else if id.is_empty() {
                s.openvpn_region.clear();
                s.openvpn_node.clear();
                *vp_expanded.borrow_mut() = String::new();
                log::info!("exit picker: openvpn -> auto");
            } else if let Some(cc) = id.strip_prefix("country:") {
                let cc = cc.trim().to_ascii_uppercase();
                let same = s.openvpn_region.trim().eq_ignore_ascii_case(&cc)
                    && s.openvpn_node.is_empty();
                if same {
                    // Second click on the selected country cancels the scope
                    // and collapses its branch (Go TestVPNCountryClickTogglesSelection).
                    s.openvpn_region.clear();
                    s.openvpn_node.clear();
                    *vp_expanded.borrow_mut() = String::new();
                    log::info!("exit picker: openvpn country {cc} deselected -> auto");
                } else {
                    s.openvpn_region = cc.clone();
                    s.openvpn_node.clear();
                    *vp_expanded.borrow_mut() = cc.clone();
                    log::info!("exit picker: openvpn pin country -> {cc}");
                }
                // Country clicks keep the picker open so the expanded relays
                // (and their latency numbers) are visible.
                close = false;
            } else {
                let node = vp_nodes.borrow().iter().find(|n| n.id() == id).cloned();
                if let Some(n) = node {
                    s.openvpn_node = id.clone();
                    s.openvpn_region = n.country_short.to_ascii_uppercase();
                    *vp_expanded.borrow_mut() = n.country_short.to_ascii_uppercase();
                    log::info!(
                        "exit picker: openvpn node -> {} ({} / {})",
                        id,
                        n.country_short,
                        n.country_long
                    );
                } else {
                    log::warn!("exit picker: unknown openvpn node id {id}");
                    close = false;
                }
            }
            if let Err(e) = s.save() {
                log::error!("settings: save failed: {e}");
            }
            let en = s.lang == "en";
            w.set_set_psiphon_region(psiphon_region_label(&s.region, en).into());
            w.set_set_vpn_region(
                openvpn_region_label(&s.openvpn_region, en, &s.openvpn_node).into(),
            );
            if let Ok(mut g) = shared_settings.lock() {
                *g = s;
            }
            if close {
                w.set_vpn_picker_open(false);
                w.set_settings_drop("".into());
            } else {
                let snap = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
                push_picker_models(
                    &w,
                    "openvpn",
                    &vp_nodes.borrow(),
                    &snap,
                    &vp_expanded.borrow(),
                );
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let vp_refresh_rx = vp_refresh_rx.clone();
        let engine_shared = engine.as_ref().map(|(h, _)| h.shared.clone());
        window.on_vp_refresh(move || {
            let Some(w) = weak.upgrade() else { return };
            let mode = w.get_vp_mode().to_string();
            if mode != "openvpn" {
                // Psiphon has no manual refresh (auto-updated after connect).
                return;
            }
            if vp_refresh_rx.borrow().is_some() {
                return;
            }
            let connected = engine_shared
                .as_ref()
                .and_then(|sh| sh.lock().ok().map(|st| st.phase == EnginePhase::Connected))
                .unwrap_or(false);
            let port = shared_settings.lock().map(|g| g.mixed_port).unwrap_or(7890);
            let en = shared_settings
                .lock()
                .map(|g| g.lang == "en")
                .unwrap_or(false);
            let snap = shared_settings
                .lock()
                .map(|g| g.clone())
                .unwrap_or_default();
            let region = snap.openvpn_region.trim().to_ascii_uppercase();
            w.set_vp_busy(true);
            w.set_vp_status(
                (if region.is_empty() {
                    if en {
                        "Refreshing VPN Gate relay list…"
                    } else {
                        "正在刷新全部国家 VPN Gate 节点列表…"
                    }
                    .to_string()
                } else if en {
                    format!("Refreshing {region} relays…")
                } else {
                    format!("正在刷新国家 {region} 的节点…")
                })
                .into(),
            );
            let (tx, rx) = mpsc::channel();
            *vp_refresh_rx.borrow_mut() = Some(rx);
            std::thread::spawn(move || {
                let fetch_fn = |p: u16| fetch_classified_vpngate_country(p, &region);
                let mut res = if connected {
                    fetch_fn(port)
                } else {
                    Err("not connected".to_string())
                };
                if res.is_err() {
                    // No live tunnel (or it failed): build a throwaway underlay
                    // matching the current mode — WARP mode uses the selected
                    // WARP protocol's best endpoint, subscription mode uses the
                    // active subscription node — and fetch through it. Direct
                    // access is never attempted.
                    let underlay = (|| -> Result<Vec<xehnext_core::vpngate::VpnGateNode>, String> {
                        let core_dir = xehnext_core::paths::core_dir()
                            .ok_or_else(|| "core dir not found".to_string())?;
                        let bin = core_dir.join("mihomo.exe");
                        let work = xehnext_core::paths::work_dir();
                        if snap.conn_mode == "subscription" {
                            xehnext_core::engine::with_subscription_underlay(
                                &snap,
                                &bin,
                                &work,
                                &mut |m| log::info!("vpngate: {m}"),
                                fetch_fn,
                            )
                        } else {
                            let proto = xehnext_core::warpconf::WarpProto::parse(&snap.warp_proto);
                            let family = snap.family.clone();
                            xehnext_core::warpreg::with_temp_warp(
                                proto,
                                &family,
                                &bin,
                                &work,
                                &mut |m| log::info!("vpngate: {m}"),
                                fetch_fn,
                            )
                        }
                    })();
                    match underlay {
                        Ok(n) => res = Ok(n),
                        Err(e) => {
                            if let Err(prev) = &res {
                                log::warn!("vpngate: refresh via live proxy failed ({prev}); temporary underlay failed ({e})");
                            }
                        }
                    }
                }
                let final_res = match res {
                    Ok(nodes) => {
                        if region.is_empty() {
                            if let Err(e) = xehnext_core::vpngate::save_cache(&nodes) {
                                log::warn!("vpngate: {e}");
                            }
                            Ok(nodes)
                        } else {
                            match xehnext_core::vpngate::replace_country_cache(&region, &nodes) {
                                Ok(merged) => Ok(merged),
                                Err(e) => {
                                    log::warn!("vpngate: {e}");
                                    Ok(nodes)
                                }
                            }
                        }
                    }
                    Err(e) => Err(e),
                };
                let _ = tx.send(final_res);
            });
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let vp_nodes = vp_nodes.clone();
        let vp_delay_rx = vp_delay_rx.clone();
        window.on_vp_delay(move || {
            let Some(w) = weak.upgrade() else { return };
            let mode = w.get_vp_mode().to_string();
            if mode != "openvpn" {
                // Psiphon list is built-in and has no latency test (Go layout).
                return;
            }
            let en = shared_settings
                .lock()
                .map(|g| g.lang == "en")
                .unwrap_or(false);
            if vp_delay_rx.borrow().is_some() {
                return;
            }
            let snap = shared_settings
                .lock()
                .map(|g| g.clone())
                .unwrap_or_default();
            let full = vp_nodes.borrow().clone();
            let pinned = snap.openvpn_node.trim().to_string();
            let region = snap.openvpn_region.trim().to_ascii_uppercase();
            let is_all = pinned.is_empty() && region.is_empty();
            let is_target = |n: &xehnext_core::vpngate::VpnGateNode| -> bool {
                if !pinned.is_empty() {
                    n.id() == pinned
                } else if !region.is_empty() {
                    n.country_short.eq_ignore_ascii_case(&region)
                } else {
                    true
                }
            };
            let subset: Vec<xehnext_core::vpngate::VpnGateNode> = full
                .iter()
                .filter(|n| is_target(n))
                .cloned()
                .collect();
            if subset.is_empty() {
                let msg = if is_all {
                    if en {
                        "No relays available yet; refresh nodes first"
                    } else {
                        "暂无可测试节点，请先刷新节点"
                    }
                } else if en {
                    "No relays in the selected country; refresh nodes first"
                } else {
                    "所选国家没有节点，请先刷新节点"
                };
                log::info!("exit picker: {msg}");
                w.set_vp_status(msg.into());
                return;
            }
            let scope_label = if !pinned.is_empty() {
                format!("固定节点 {pinned}")
            } else if !region.is_empty() {
                format!("国家 {region}")
            } else if en {
                "all countries".to_string()
            } else {
                "全部国家".to_string()
            };
            let need_profiles = subset
                .iter()
                .filter(|n| n.profile.trim().is_empty() && !n.profile_sha.trim().is_empty())
                .count();
            w.set_vp_busy(true);
            w.set_vp_progress(0.0);
            w.set_vp_status(
                (if en {
                    if need_profiles > 0 {
                        format!("Preparing {} ({} configs to fetch)…", scope_label, need_profiles)
                    } else {
                        format!("Probing {} relays ({})…", subset.len(), scope_label)
                    }
                } else if need_profiles > 0 {
                    format!("准备测试 {scope_label}（共 {} 个，需拉取 {} 个配置）…", subset.len(), need_profiles)
                } else {
                    format!("正在测试 {scope_label} 的 {} 个节点…", subset.len())
                })
                .into(),
            );
            let (proto, family) = (
                xehnext_core::warpconf::WarpProto::parse(&snap.warp_proto),
                snap.family.clone(),
            );
            // Selected country, pinned relay, or all countries when Auto Select
            // is active; mirror-pool relays fetch OpenVPN profiles on demand.
            let mut target_nodes = subset;
            let (tx, rx) = mpsc::channel();
            *vp_delay_rx.borrow_mut() = Some(rx);
            std::thread::spawn(move || {
                let mut full = full;
                let tx_prog = tx.clone();
                let emit_progress = move |text: String, progress: f32| {
                    let _ = tx_prog.send(VpDelayEvent::Progress { text, progress });
                };
                let batch = (|| -> Result<(usize, usize), String> {
                    let core_dir = xehnext_core::paths::core_dir()
                        .ok_or_else(|| "core dir not found".to_string())?;
                    let bin = core_dir.join("mihomo.exe");
                    let work = xehnext_core::paths::work_dir();
                    let has_missing = target_nodes.iter().any(|n| {
                        n.profile.trim().is_empty() && !n.profile_sha.trim().is_empty()
                    });
                    if has_missing {
                        let scope_p = scope_label.clone();
                        let mut last_emit = std::time::Instant::now()
                            .checked_sub(std::time::Duration::from_secs(1))
                            .unwrap_or_else(std::time::Instant::now);
                        let mut on_dl = |done: usize, total: usize| {
                            let is_edge = done == 0 || done == total;
                            if is_edge || last_emit.elapsed() >= std::time::Duration::from_millis(180) {
                                last_emit = std::time::Instant::now();
                                let frac = if total > 0 { done as f32 / total as f32 } else { 1.0 };
                                let p = (frac * 0.40).clamp(0.01, 0.40);
                                let text = if en {
                                    format!("Fetching configs ({scope_p}) · {done}/{total}")
                                } else {
                                    format!("拉取配置 ({scope_p}) · {done}/{total}")
                                };
                                emit_progress(text, p);
                            }
                        };
                        let mut on_cls_log = |m: &str| {
                            log::info!("vpngate: {m}");
                            if m.starts_with("已获取 ") {
                                emit_progress(
                                    if en {
                                        "Classifying relay types (ip-api / ipwho.is)…".to_string()
                                    } else {
                                        "正在校验节点类型（ip-api / ipwho.is）…".to_string()
                                    },
                                    0.42,
                                );
                            }
                        };
                        let res = if snap.conn_mode == "subscription" {
                            xehnext_core::engine::with_subscription_underlay(
                                &snap,
                                &bin,
                                &work,
                                &mut |m| log::info!("vpngate profile: {m}"),
                                |port| {
                                    xehnext_core::vpngate::ensure_mirror_profiles_with_progress(
                                        &mut target_nodes,
                                        port,
                                        10_000,
                                        &mut on_cls_log,
                                        &mut on_dl,
                                    );
                                    Ok(())
                                },
                            )
                        } else {
                            xehnext_core::warpreg::with_temp_warp(
                                proto,
                                &family,
                                &bin,
                                &work,
                                &mut |m| log::info!("vpngate profile: {m}"),
                                |port| {
                                    xehnext_core::vpngate::ensure_mirror_profiles_with_progress(
                                        &mut target_nodes,
                                        port,
                                        10_000,
                                        &mut on_cls_log,
                                        &mut on_dl,
                                    );
                                    Ok(())
                                },
                            )
                        };
                        if let Err(e) = res {
                            log::warn!("vpngate: profile fetch failed: {e}");
                        }
                    }
                    let usable = target_nodes
                        .iter()
                        .filter(|n| (n.is_tcp() || n.is_udp()) && !n.profile.trim().is_empty())
                        .count();
                    log::info!(
                        "vpngate: latency test scope: {scope_label}, {} candidate(s), {} with profile",
                        target_nodes.len(),
                        usable
                    );
                    if usable == 0 {
                        return Err("所选范围的节点配置为空（无法进行 OpenVPN 握手测试）".to_string());
                    }
                    let probe_base = if has_missing { 0.45f32 } else { 0.05f32 };
                    let probe_span = 1.0 - probe_base;
                    let wave_est = (usable + 89) / 90;
                    emit_progress(
                        if en {
                            format!("Starting probe ({scope_label}) · 0/{usable} ({wave_est} batches)…")
                        } else {
                            format!("开始握手测速 ({scope_label}) · 0/{usable}（共 {wave_est} 批）…")
                        },
                        probe_base,
                    );
                    let tx_wave = tx.clone();
                    let scope_w = scope_label.clone();
                    let mut on_wave = |rep: &xehnext_core::vpngate::ProbeWaveReport| {
                        let frac = if rep.total > 0 {
                            rep.done as f32 / rep.total as f32
                        } else {
                            1.0
                        };
                        let best_txt = if rep.best_ms > 0 {
                            if en {
                                format!(" · best {}ms", rep.best_ms)
                            } else {
                                format!(" · 最快 {}ms", rep.best_ms)
                            }
                        } else {
                            String::new()
                        };
                        let text = if en {
                            format!(
                                "Batch {}/{} · {}/{} · ok {} / fail {}{}",
                                rep.wave_idx + 1,
                                rep.wave_total,
                                rep.done,
                                rep.total,
                                rep.ok_total,
                                rep.fail_total,
                                best_txt
                            )
                        } else {
                            format!(
                                "第 {}/{} 批 ({scope_w}) · 已测 {}/{} · 可用 {} / 失败 {}{}",
                                rep.wave_idx + 1,
                                rep.wave_total,
                                rep.done,
                                rep.total,
                                rep.ok_total,
                                rep.fail_total,
                                best_txt
                            )
                        };
                        let _ = tx_wave.send(VpDelayEvent::WaveUpdate {
                            updates: rep.updates.clone(),
                            text,
                            progress: (probe_base + frac * probe_span).clamp(0.0, 0.99),
                        });
                    };
                    // Mandatory front proxy: subscription mode MUST probe through
                    // the active subscription node (never WARP or direct); WARP
                    // mode probes through the ranked WARP endpoints.
                    if snap.conn_mode == "subscription" {
                        log::info!(
                            "vpngate: batch OpenVPN probe via subscription front, scope {}",
                            scope_label
                        );
                        xehnext_core::vpngate::probe_openvpn_batch_with_subscription_progress(
                            &mut target_nodes,
                            &snap,
                            &bin,
                            &work,
                            &mut |m| log::info!("vpngate probe: {m}"),
                            &mut on_wave,
                        )
                    } else {
                        let (_p, acct) =
                            xehnext_core::warpreg::ensure_account(&mut |_| {})?;
                        let candidates =
                            xehnext_core::warpreg::ranked_candidates(proto, &family, "");
                        if candidates.is_empty() {
                            return Err("no WARP endpoint for probe".to_string());
                        }
                        let mut last_err = String::new();
                        let mut res = None;
                        for ep in candidates.iter().take(3) {
                            log::info!(
                                "vpngate: batch OpenVPN probe via {} ({}) scope {}",
                                ep,
                                proto.name(),
                                scope_label
                            );
                            match xehnext_core::vpngate::probe_openvpn_batch_with_progress(
                                &mut target_nodes,
                                &acct,
                                proto,
                                ep,
                                &family,
                                1280,
                                &bin,
                                &work,
                                &mut |m| log::info!("vpngate probe: {m}"),
                                &mut on_wave,
                            ) {
                                Ok(v) => {
                                    res = Some(Ok(v));
                                    break;
                                }
                                Err(e) => {
                                    log::warn!("vpngate: probe via {ep} failed: {e}");
                                    last_err = e;
                                }
                            }
                        }
                        res.unwrap_or(Err(last_err))
                    }
                })();
                let (ok, fail, err) = match batch {
                    Ok((o, f)) => (o, f, None),
                    Err(e) => {
                        // Never fall back to direct TCP connect against VPN Gate relays.
                        log::warn!(
                            "vpngate: batch OpenVPN probe failed via front ({e}); direct probe disabled"
                        );
                        let mut failed = 0usize;
                        for n in target_nodes.iter_mut() {
                            if n.is_tcp() || n.is_udp() {
                                n.latency_ms = -1;
                                failed += 1;
                            }
                        }
                        (0, failed, Some(e))
                    }
                };
                // Merge the tested subset (latency + lazily fetched profile/class)
                // back into the full list and persist.
                let map: std::collections::HashMap<String, (i64, String, String)> = target_nodes
                    .iter()
                    .map(|n| (n.id(), (n.latency_ms, n.profile.clone(), n.class.clone())))
                    .collect();
                for n in full.iter_mut() {
                    if let Some((lat, prof, class)) = map.get(&n.id()) {
                        n.latency_ms = *lat;
                        if !prof.is_empty() {
                            n.profile = prof.clone();
                        }
                        if !class.is_empty() {
                            n.class = class.clone();
                        }
                    }
                }
                xehnext_core::vpngate::sort_nodes(&mut full);
                let _ = xehnext_core::vpngate::save_cache(&full);
                log::info!(
                    "exit picker: latency test scope {} done ({} ok / {} failed)",
                    scope_label,
                    ok,
                    fail
                );
                let _ = tx.send(VpDelayEvent::Done {
                    list: full,
                    ok,
                    fail,
                    err,
                });
            });
        });
    }

    // 测速 (sub delay): only meaningful while mihomo is running; one worker
    // thread queries /proxies/<name>/delay for each visible node and the poll
    // timer below applies the results.
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let shared_settings = shared_settings.clone();
        let delay_rx = delay_rx.clone();
        let engine_shared = engine.as_ref().map(|(h, _)| h.shared.clone());
        window.on_sub_delay_requested(move || {
            if sub_ui.borrow().delay_busy {
                return;
            }
            let (api_port, use_running_api) = {
                let connected = engine_shared
                    .as_ref()
                    .and_then(|sh| sh.lock().ok().map(|st| st.phase == EnginePhase::Connected))
                    .unwrap_or(false);
                let st = shared_settings.lock().ok();
                let port = st.as_ref().map(|g| g.api_port).unwrap_or(9090);
                let is_sub_tun = st
                    .as_ref()
                    .map(|g| g.conn_mode == "subscription" && g.tun_mode)
                    .unwrap_or(false);
                (port, connected && is_sub_tun)
            };
            let specs = sub_ui.borrow().active_specs();
            let mut names: Vec<String> = {
                let ui = sub_ui.borrow();
                ui.active_nodes().iter().map(|n| n.name.clone()).collect()
            };
            names.sort();
            names.dedup();
            if names.is_empty() {
                log::warn!("delay: 当前没有可测延迟的节点");
                return;
            }
            if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                ui.delay_busy = true;
                for n in ui.sources.iter_mut().flat_map(|s| s.nodes.iter_mut()) {
                    if names.contains(&n.name) {
                        n.ms = 0;
                        n.err = false;
                    }
                }
            }
            if let Some(w) = weak.upgrade() {
                push_sub_rows(&w, &sub_ui.borrow());
            }
            let (tx, rx) = mpsc::channel();
            *delay_rx.borrow_mut() = Some(rx);
            if use_running_api {
                log::info!(
                    "delay: measuring {} node(s) via running API 127.0.0.1:{api_port}",
                    names.len()
                );
                std::thread::spawn(move || {
                    for chunk in names.chunks(12) {
                        let mut handles = Vec::with_capacity(chunk.len());
                        for name in chunk {
                            let name = name.clone();
                            handles.push(std::thread::spawn(move || {
                                let res = xehnext_core::delay::measure_delay(
                                    api_port,
                                    &name,
                                    "http://www.gstatic.com/generate_204",
                                    5000,
                                );
                                match &res {
                                    Ok(ms) => log::info!("delay: {name} -> {ms} ms"),
                                    Err(e) => log::warn!("delay: {name} -> 超时/失败: {e}"),
                                }
                                (name, res)
                            }));
                        }
                        let mut batch = Vec::with_capacity(handles.len());
                        for h in handles {
                            if let Ok(item) = h.join() {
                                batch.push(item);
                            }
                        }
                        if tx.send(batch).is_err() {
                            break;
                        }
                    }
                });
            } else if !specs.is_empty() {
                log::info!(
                    "delay: measuring {} node(s) via isolated X-Core probe",
                    specs.len()
                );
                std::thread::spawn(move || {
                    let res = xehnext_core::delay::probe_proxies_isolated(
                        &specs,
                        "http://www.gstatic.com/generate_204",
                        5000,
                        |batch| {
                            let _ = tx.send(batch);
                        },
                    );
                    if let Err(e) = res {
                        log::warn!("delay: isolated probe failed: {e}");
                        let fail_batch = names
                            .into_iter()
                            .map(|n| (n, Err(e.clone())))
                            .collect();
                        let _ = tx.send(fail_batch);
                    }
                });
            } else {
                log::warn!("delay: 订阅节点尚未完成解析，无法测延迟");
                if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                    ui.delay_busy = false;
                }
                if let Some(w) = weak.upgrade() {
                    push_sub_rows(&w, &sub_ui.borrow());
                }
            }
        });
    }
    // Poll timer for background source loads + delay measurements (120 ms).
    let poll_timer = slint::Timer::default();
    {
        let weak = window.as_weak();
        let sub_ui = sub_ui.clone();
        let pending_rxs = pending_rxs.clone();
        let delay_rx = delay_rx.clone();
        let shared_settings = shared_settings.clone();
        let vp_nodes = vp_nodes.clone();
        let vp_refresh_rx = vp_refresh_rx.clone();
        let vp_delay_rx = vp_delay_rx.clone();
        let vp_expanded = vp_expanded.clone();
        let psiphon_regions_rx = psiphon_regions_rx.clone();
        let geo_rx = geo_rx.clone();
        let geo_pending_bypass = geo_pending_bypass.clone();
        let engine_shared = engine.as_ref().map(|(h, _)| h.shared.clone());
        let mut was_connected = false;
        poll_timer.start(
            slint::TimerMode::Repeated,
            Duration::from_millis(120),
            move || {
                let Some(w) = weak.upgrade() else { return };
                let mut changed_rows = false;
                let mut changed_home = false;
                // ---- subscription source loads (keep all concurrent loaders)
                if let Ok(mut list) = pending_rxs.try_borrow_mut() {
                    list.retain(|rx| {
                        loop {
                            match rx.try_recv() {
                                Ok((id, res)) => {
                                    let mut auto_pick: Option<String> = None;
                                    if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                                        let is_active = ui.active_sub == id;
                                        if let Some(src) = ui.sources.iter_mut().find(|s| s.id == id) {
                                            src.loading = false;
                                            match res {
                                                Ok((nodes, specs)) => {
                                                    log::info!(
                                                        "sub: source {} loaded ({} nodes)",
                                                        src.name,
                                                        nodes.len()
                                                    );
                                                    src.nodes = nodes;
                                                    src.raw_proxies = specs;
                                                    src.error = None;
                                                    if is_active
                                                        && let Some(first) = src.nodes.first()
                                                    {
                                                        auto_pick = Some(first.name.clone());
                                                    }
                                                }
                                                Err(e) => {
                                                    log::warn!("sub: source {} failed: {e}", src.name);
                                                    src.error = Some(e);
                                                }
                                            }
                                        }
                                    }
                                    if let Some(first_name) = auto_pick
                                        && let Ok(mut st) = shared_settings.lock()
                                        && st.active_proxy.is_empty()
                                    {
                                        st.active_proxy = first_name;
                                        let _ = st.save();
                                    }
                                    changed_rows = true;
                                    changed_home = true;
                                }
                                Err(mpsc::TryRecvError::Empty) => return true,
                                Err(mpsc::TryRecvError::Disconnected) => return false,
                            }
                        }
                    });
                }
                // ---- latency measurements
                let mut clear_delay = false;
                if let Ok(rx_ref) = delay_rx.try_borrow()
                    && let Some(rx) = rx_ref.as_ref()
                {
                    loop {
                        match rx.try_recv() {
                            Ok(batch) => {
                                if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                                    for (name, res) in batch {
                                        for src in ui.sources.iter_mut() {
                                            for n in src.nodes.iter_mut() {
                                                if n.name == name {
                                                    match &res {
                                                        Ok(ms) => {
                                                            n.ms = *ms as i32;
                                                            n.err = false;
                                                        }
                                                        Err(_) => {
                                                            n.ms = 0;
                                                            n.err = true;
                                                        }
                                                    }
                                                }
                                            }
                                        }
                                    }
                                }
                                changed_rows = true;
                                changed_home = true;
                            }
                            Err(mpsc::TryRecvError::Empty) => break,
                            Err(mpsc::TryRecvError::Disconnected) => {
                                clear_delay = true;
                                break;
                            }
                        }
                    }
                }
                if clear_delay && let Ok(mut r) = delay_rx.try_borrow_mut() {
                    *r = None;
                    if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                        ui.delay_busy = false;
                    }
                    changed_rows = true;
                }
                if changed_rows {
                    push_sub_rows(&w, &sub_ui.borrow());
                }
                if changed_home {
                    push_home_sub(&w, &sub_ui.borrow());
                }
                // ---- Psiphon region auto-update: triggered once when a
                // Psiphon session becomes Connected (the official server list
                // is then fetched and replaces the picker's region table).
                let now_connected = engine_shared
                    .as_ref()
                    .and_then(|sh| sh.lock().ok().map(|st| st.phase == EnginePhase::Connected))
                    .unwrap_or(false);
                if now_connected && !was_connected {
                    let want_psiphon = shared_settings
                        .lock()
                        .map(|g| g.psiphon && !g.openvpn)
                        .unwrap_or(false);
                    if want_psiphon && psiphon_regions_rx.borrow().is_none() {
                        let (tx, rx) = mpsc::channel();
                        *psiphon_regions_rx.borrow_mut() = Some(rx);
                        std::thread::spawn(move || {
                            let res = xehnext_core::regions::refresh();
                            let _ = tx.send(res);
                        });
                        log::info!("psiphon: connected -> refreshing region list from official server list");
                    }
                }
                was_connected = now_connected;
                // ---- Geo ruleset download / freshness result
                let taken_geo = geo_rx.borrow_mut().take();
                if let Some(rx) = taken_geo {
                    match rx.try_recv() {
                        Ok(res) => {
                            let ready = xehnext_core::paths::core_dir()
                                .is_some_and(|d| xehnext_core::geo::geo_data_ready(&d));
                            w.set_geo_ready(ready);
                            match res {
                                Ok(changed) => {
                                    log::info!(
                                        "geo: 任务完成（geo ready={ready}, changed={changed}）"
                                    );
                                    if geo_pending_bypass.get() && ready {
                                        geo_pending_bypass.set(false);
                                        w.set_set_preset_index(0);
                                        w.invoke_settings_changed();
                                        log::info!("geo: 规则数据就绪，已启用「绕过大陆」");
                                    } else if changed {
                                        log::info!("geo: 分流规则已更新，重连后生效");
                                    }
                                }
                                Err(e) => {
                                    log::error!("geo: {e}");
                                    w.set_vp_status(e.into());
                                }
                            }
                        }
                        Err(mpsc::TryRecvError::Empty) => {
                            *geo_rx.borrow_mut() = Some(rx);
                        }
                        Err(mpsc::TryRecvError::Disconnected) => {}
                    }
                }
                // ---- Psiphon region refresh result
                let taken_psiphon = psiphon_regions_rx.borrow_mut().take();
                if let Some(rx) = taken_psiphon {
                    match rx.try_recv() {
                        Ok(res) => match res {
                            Ok(codes) => {
                                log::info!(
                                    "psiphon: region list updated ({} regions)",
                                    codes.len()
                                );
                                if w.get_vpn_picker_open() && w.get_vp_mode() == "psiphon" {
                                    let s = shared_settings
                                        .lock()
                                        .map(|g| g.clone())
                                        .unwrap_or_default();
                                    push_picker_models(
                                        &w,
                                        "psiphon",
                                        &vp_nodes.borrow(),
                                        &s,
                                        "",
                                    );
                                }
                            }
                            Err(e) => log::warn!("psiphon: region refresh failed: {e}"),
                        },
                        Err(mpsc::TryRecvError::Empty) => {
                            *psiphon_regions_rx.borrow_mut() = Some(rx);
                        }
                        Err(mpsc::TryRecvError::Disconnected) => {}
                    }
                }
                // ---- exit picker: VPN Gate refresh result
                // NOTE: take the receiver out before matching; holding the
                // RefMut temporary across the match and re-storing it on Empty
                // double-borrows the RefCell and panics (the old "刷新节点闪退").
                let taken_refresh = vp_refresh_rx.borrow_mut().take();
                if let Some(rx) = taken_refresh {
                    match rx.try_recv() {
                        Ok(res) => {
                            let en = shared_settings
                                .lock()
                                .map(|g| g.lang == "en")
                                .unwrap_or(false);
                            w.set_vp_busy(false);
                            match res {
                                Ok(nodes) => {
                                    let countries: std::collections::BTreeSet<_> =
                                        nodes.iter().map(|n| n.country_short.clone()).collect();
                                    log::info!(
                                        "exit picker: VPN Gate refresh ok ({} nodes, {} countries)",
                                        nodes.len(),
                                        countries.len()
                                    );
                                    *vp_nodes.borrow_mut() = nodes;
                                    let s = shared_settings
                                        .lock()
                                        .map(|g| g.clone())
                                        .unwrap_or_default();
                                    push_picker_models(
                                        &w,
                                        "openvpn",
                                        &vp_nodes.borrow(),
                                        &s,
                                        &vp_expanded.borrow(),
                                    );
                                    if en {
                                        log::info!(
                                            "exit picker: refresh complete ({} nodes, {} countries)",
                                            vp_nodes.borrow().len(),
                                            countries.len()
                                        );
                                    }
                                }
                                Err(e) => {
                                    log::warn!("exit picker: VPN Gate refresh failed: {e}");
                                    w.set_vp_status(e.into());
                                }
                            }
                        }
                        Err(mpsc::TryRecvError::Empty) => {
                            *vp_refresh_rx.borrow_mut() = Some(rx);
                        }
                        Err(mpsc::TryRecvError::Disconnected) => {
                            w.set_vp_busy(false);
                        }
                    }
                }
                // ---- exit picker: OpenVPN latency test live progress + result
                let taken_delay = vp_delay_rx.borrow_mut().take();
                if let Some(rx) = taken_delay {
                    let mut keep = true;
                    loop {
                        match rx.try_recv() {
                            Ok(VpDelayEvent::Progress { text, progress }) => {
                                w.set_vp_progress(progress);
                                w.set_vp_status(text.into());
                            }
                            Ok(VpDelayEvent::WaveUpdate {
                                updates,
                                text,
                                progress,
                            }) => {
                                {
                                    let map: std::collections::HashMap<String, i64> =
                                        updates.into_iter().collect();
                                    let mut list = vp_nodes.borrow_mut();
                                    for n in list.iter_mut() {
                                        if let Some(&lat) = map.get(&n.id()) {
                                            n.latency_ms = lat;
                                        }
                                    }
                                }
                                w.set_vp_progress(progress);
                                w.set_vp_status(text.into());
                                let s = shared_settings
                                    .lock()
                                    .map(|g| g.clone())
                                    .unwrap_or_default();
                                push_picker_models(
                                    &w,
                                    "openvpn",
                                    &vp_nodes.borrow(),
                                    &s,
                                    &vp_expanded.borrow(),
                                );
                            }
                            Ok(VpDelayEvent::Done {
                                list,
                                ok,
                                fail,
                                err,
                            }) => {
                                w.set_vp_busy(false);
                                w.set_vp_progress(0.0);
                                *vp_nodes.borrow_mut() = list;
                                log::info!(
                                    "exit picker: OpenVPN latency test done ({} ok / {} failed)",
                                    ok,
                                    fail
                                );
                                let s = shared_settings
                                    .lock()
                                    .map(|g| g.clone())
                                    .unwrap_or_default();
                                push_picker_models(
                                    &w,
                                    "openvpn",
                                    &vp_nodes.borrow(),
                                    &s,
                                    &vp_expanded.borrow(),
                                );
                                let en = s.lang == "en";
                                let msg = if let Some(e) = err {
                                    if en {
                                        format!("Latency test failed: {e}")
                                    } else {
                                        format!("延迟测试失败：{e}")
                                    }
                                } else if en {
                                    format!("Latency test done: {ok} ok / {fail} failed")
                                } else {
                                    format!("延迟测试完成：可用 {ok} / 失败 {fail}")
                                };
                                w.set_vp_status(msg.into());
                                keep = false;
                                break;
                            }
                            Err(mpsc::TryRecvError::Empty) => break,
                            Err(mpsc::TryRecvError::Disconnected) => {
                                w.set_vp_busy(false);
                                w.set_vp_progress(0.0);
                                keep = false;
                                break;
                            }
                        }
                    }
                    if keep {
                        *vp_delay_rx.borrow_mut() = Some(rx);
                    }
                }
            },
        );
    }
    // Edit-row input dialog: open with the field's current value, validate and
    // apply on save (mixed port / LAN auth / domain lists / default node).
    // (`input_field` was created above, shared with the sub import dialog.)
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let input_field = input_field.clone();
        window.on_edit_requested(move |field| {
            let Some(w) = weak.upgrade() else { return };
            let s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            let (title, hint, value) = edit_dialog_texts(&field, &s, s.lang == "en");
            *input_field.borrow_mut() = field.to_string();
            w.set_input_title(title.into());
            w.set_input_hint(hint.into());
            w.set_input_value(value.into());
            w.set_input_error("".into());
            w.set_input_confirm((if s.lang == "en" { "Save" } else { "保存" }).into());
            w.set_input_open(true);
        });
    }
    {
        let weak = window.as_weak();
        window.on_input_cancelled(move || {
            if let Some(w) = weak.upgrade() {
                w.set_input_open(false);
                w.set_input_error("".into());
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let input_field = input_field.clone();
        let sub_ui_import = sub_ui.clone();
        let launch_loads_import = launch_loads.clone();
        window.on_input_saved(move |text| {
            let Some(w) = weak.upgrade() else { return };
            let field = input_field.borrow().clone();
            let mut s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            let en = s.lang == "en";
            let val = text.trim().to_string();
            match field.as_str() {
                "mixed_port" => match val.parse::<u16>() {
                    Ok(p) if p > 0 => {
                        s.mixed_port = p;
                        w.set_set_mixed_port(p.to_string().into());
                        w.set_set_lan_addr(lan_share_addr(p).into());
                    }
                    _ => {
                        w.set_input_error(
                            (if en {
                                "Port must be a number between 1 and 65535"
                            } else {
                                "端口需为 1–65535 的数字"
                            })
                            .into(),
                        );
                        return;
                    }
                },
                "lan_user" => {
                    s.lan_user = val.clone();
                    w.set_set_lan_user(val.into());
                }
                "lan_pass" => {
                    s.lan_pass = val.clone();
                    w.set_set_lan_pass(val.into());
                }
                "domain_direct" => {
                    s.domain_direct = val.clone();
                    w.set_set_domain_direct(val.into());
                }
                "domain_proxy" => {
                    s.domain_proxy = val.clone();
                    w.set_set_domain_proxy(val.into());
                }
                "default_node" => {
                    let v = if is_auto_default_node(&val) {
                        DEFAULT_NODE_SENTINEL.to_string()
                    } else {
                        val
                    };
                    s.default_node = v.clone();
                    w.set_set_default_node(localize_default_node(&v, en).into());
                }
                "import_sub" => {
                    if val.is_empty() {
                        w.set_input_error(
                            (if en {
                                "Enter a subscription URL or file path"
                            } else {
                                "请输入订阅地址或文件路径"
                            })
                            .into(),
                        );
                        return;
                    }
                    let (loc, group) = match val.split_once('|') {
                        Some((a, b)) => (a.trim().to_string(), b.trim().to_string()),
                        None => (val.clone(), String::new()),
                    };
                    let kind = if loc.starts_with("http://") || loc.starts_with("https://") {
                        "url"
                    } else {
                        "file"
                    };
                    let name = source_name_from_location(&loc, kind);
                    let id = format!("s{}", &xehnext_core::helper::generate_token()[..8]);
                    s.sub_sources.push(xehnext_core::settings::SubSource {
                        id: id.clone(),
                        name: name.clone(),
                        url: loc.clone(),
                        group: group.clone(),
                        kind: kind.to_string(),
                    });
                    // Auto-switch view to the newly imported subscription so its nodes appear immediately.
                    s.active_sub = id.clone();
                    if let Err(e) = s.save() {
                        log::error!("settings: save failed: {e}");
                    }
                    if let Ok(mut g) = shared_settings.lock() {
                        *g = s.clone();
                    }
                    // Insert into the runtime UI sources and load it.
                    if let Ok(mut ui) = sub_ui_import.try_borrow_mut() {
                        ui.active_sub = id.clone();
                        ui.sources.push(SubSourceRt {
                            id: id.clone(),
                            name: name.clone(),
                            url: loc.clone(),
                            group: group.clone(),
                            kind: kind.to_string(),
                            nodes: Vec::new(),
                            raw_proxies: Vec::new(),
                            loading: kind == "url",
                            error: None,
                        });
                        if kind == "file" {
                            let active_name = if !s.active_proxy.is_empty() {
                                s.active_proxy.clone()
                            } else {
                                std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default()
                            };
                            let src = ui.sources.last().unwrap();
                            match load_source_nodes(src, &active_name, Duration::from_secs(5)) {
                                Ok((nodes, specs)) => {
                                    let slot = ui.sources.last_mut().unwrap();
                                    slot.nodes = nodes;
                                    slot.raw_proxies = specs;
                                }
                                Err(e) => ui.sources.last_mut().unwrap().error = Some(e),
                            }
                        }
                    }
                    log::info!("sub: imported {kind} source {name} ({loc})");
                    w.set_nodes_active_sub(id.clone().into());
                    push_sub_rows(&w, &sub_ui_import.borrow());
                    push_home_sub(&w, &sub_ui_import.borrow());
                    if kind == "url" {
                        launch_loads_import(vec![id]);
                    }
                    w.set_input_open(false);
                    w.set_input_error("".into());
                    return;
                }
                "import_single" => {
                    if val.is_empty() {
                        w.set_input_error(
                            (if en {
                                "Paste a node share link (vless://, vmess://, trojan://, ss://)"
                            } else {
                                "请粘贴节点分享链接（vless://、vmess://、trojan://、ss://）"
                            })
                            .into(),
                        );
                        return;
                    }
                    let spec = match xehnext_core::sub::parse_node_uri(&val) {
                        Ok(sp) => sp,
                        Err(e) => {
                            w.set_input_error(e.into());
                            return;
                        }
                    };
                    let id = format!("s{}", &xehnext_core::helper::generate_token()[..8]);
                    let sub_dir = xehnext_core::data_dir().join("subs");
                    let path = sub_dir.join(format!("{id}.txt"));
                    if let Err(e) = fs::create_dir_all(&sub_dir).and_then(|_| fs::write(&path, &val)) {
                        w.set_input_error(format!("保存节点失败: {e}").into());
                        return;
                    }
                    let name = if spec.name.trim().is_empty() {
                        if en { "Single Node".to_string() } else { "单个节点".to_string() }
                    } else {
                        spec.name.clone()
                    };
                    let loc = path.to_string_lossy().into_owned();
                    s.sub_sources.push(xehnext_core::settings::SubSource {
                        id: id.clone(),
                        name: name.clone(),
                        url: loc.clone(),
                        group: String::new(),
                        kind: "file".into(),
                    });
                    s.active_sub = id.clone();
                    if let Err(e) = s.save() {
                        log::error!("settings: save failed: {e}");
                    }
                    if let Ok(mut g) = shared_settings.lock() {
                        *g = s.clone();
                    }
                    if let Ok(mut ui) = sub_ui_import.try_borrow_mut() {
                        ui.active_sub = id.clone();
                        ui.sources.push(SubSourceRt {
                            id: id.clone(),
                            name: name.clone(),
                            url: loc,
                            group: String::new(),
                            kind: "file".into(),
                            nodes: Vec::new(),
                            raw_proxies: Vec::new(),
                            loading: false,
                            error: None,
                        });
                        let active_name = if !s.active_proxy.is_empty() {
                            s.active_proxy.clone()
                        } else {
                            std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default()
                        };
                        let src = ui.sources.last().unwrap();
                        match load_source_nodes(src, &active_name, Duration::from_secs(5)) {
                            Ok((nodes, specs)) => {
                                let slot = ui.sources.last_mut().unwrap();
                                slot.nodes = nodes;
                                slot.raw_proxies = specs;
                            }
                            Err(e) => ui.sources.last_mut().unwrap().error = Some(e),
                        }
                    }
                    log::info!("sub: imported single node {name}");
                    w.set_nodes_active_sub(id.into());
                    push_sub_rows(&w, &sub_ui_import.borrow());
                    push_home_sub(&w, &sub_ui_import.borrow());
                    w.set_input_open(false);
                    w.set_input_error("".into());
                    return;
                }
                other if other.starts_with("edit_sub:") => {
                    let target_id = other["edit_sub:".len()..].to_string();
                    if val.is_empty() {
                        w.set_input_error(
                            (if en {
                                "Enter a subscription URL or file path"
                            } else {
                                "请输入订阅地址或文件路径"
                            })
                            .into(),
                        );
                        return;
                    }
                    let (loc, group) = match val.split_once('|') {
                        Some((a, b)) => (a.trim().to_string(), b.trim().to_string()),
                        None => (val.clone(), String::new()),
                    };
                    if loc.is_empty() {
                        w.set_input_error(
                            (if en {
                                "Subscription address cannot be empty"
                            } else {
                                "订阅地址不能为空"
                            })
                            .into(),
                        );
                        return;
                    }
                    let kind = if loc.starts_with("http://") || loc.starts_with("https://") {
                        "url"
                    } else {
                        "file"
                    };
                    let mut loc_changed = false;
                    let mut new_name = String::new();
                    if let Some(src_cfg) = s.sub_sources.iter_mut().find(|x| x.id == target_id) {
                        loc_changed = src_cfg.url != loc || src_cfg.kind != kind;
                        if loc_changed {
                            src_cfg.name = source_name_from_location(&loc, kind);
                        }
                        new_name = src_cfg.name.clone();
                        src_cfg.url = loc.clone();
                        src_cfg.group = group.clone();
                        src_cfg.kind = kind.to_string();
                    }
                    if let Err(e) = s.save() {
                        log::error!("settings: save failed: {e}");
                    }
                    if let Ok(mut g) = shared_settings.lock() {
                        *g = s.clone();
                    }
                    let mut need_async_reload = false;
                    if let Ok(mut ui) = sub_ui_import.try_borrow_mut()
                        && let Some(src) = ui.sources.iter_mut().find(|x| x.id == target_id)
                    {
                        if loc_changed || src.url != loc || src.kind != kind {
                            src.name = if new_name.is_empty() {
                                source_name_from_location(&loc, kind)
                            } else {
                                new_name
                            };
                            src.url = loc.clone();
                            src.group = group;
                            src.kind = kind.to_string();
                            src.nodes.clear();
                            src.raw_proxies.clear();
                            src.error = None;
                            if kind == "file" {
                                let active_name = if !s.active_proxy.is_empty() {
                                    s.active_proxy.clone()
                                } else {
                                    std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default()
                                };
                                match load_source_nodes(src, &active_name, Duration::from_secs(5)) {
                                    Ok((nodes, specs)) => {
                                        src.nodes = nodes;
                                        src.raw_proxies = specs;
                                    }
                                    Err(e) => src.error = Some(e),
                                }
                            } else {
                                src.loading = true;
                                need_async_reload = true;
                            }
                        } else {
                            src.group = group;
                        }
                    }
                    log::info!("sub: edited source {target_id} (reloaded={loc_changed})");
                    push_sub_rows(&w, &sub_ui_import.borrow());
                    push_home_sub(&w, &sub_ui_import.borrow());
                    if need_async_reload {
                        launch_loads_import(vec![target_id]);
                    }
                    w.set_input_open(false);
                    w.set_input_error("".into());
                    return;
                }
                _ => {}
            }
            if let Err(e) = s.save() {
                log::error!("settings: save failed: {e}");
            }
            log::info!("settings: edit {field} saved");
            if let Ok(mut g) = shared_settings.lock() {
                *g = s;
            }
            w.set_input_open(false);
            w.set_input_error("".into());
        });
    }

    // Diagnostic hook: open an edit dialog at startup for screenshots.
    if let Ok(field) = std::env::var("XEHN_DEMO_DIALOG") {
        let st = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
        let en = st.lang == "en";
        let (title, hint, value) = edit_dialog_texts(&field, &st, en);
        *input_field.borrow_mut() = field;
        window.set_input_title(title.into());
        window.set_input_hint(hint.into());
        window.set_input_value(value.into());
        window.set_input_error("".into());
        window.set_input_confirm((if en { "Save" } else { "保存" }).into());
        window.set_input_open(true);
    }

    // Session state: static demo values for XEHN_DEMO / screenshots, or the
    // engine's initial stopped state.
    let (session_state, proto, exit_ip, geo_cc, geo_label, geo_sub, latency, node_count) =
        if engine_mode {
            (0, warp_proto_label(&settings.warp_proto), "", "", "", "", 0, 0)
        } else {
            let demo = demo_env.clone().unwrap_or_else(|| "connected".into());
            log::info!("demo state: {demo}");
            match demo.as_str() {
                "idle" => (0, "WireGuard", "", "", "", "", 0, 0),
                "connecting" => (1, "AWG", "", "", "", "", 0, 1),
                "failed" => (3, "AWG", "", "", "", "", 0, 0),
                _ => {
                    let en = settings.lang == "en";
                    (
                        2,
                        "AWG",
                        "103.148.47.19",
                        "JP",
                        if en { "Japan · JP" } else { "日本 · JP" },
                        if en { "Tokyo, Japan" } else { "Japan 东京" },
                        47,
                        1,
                    )
                }
            }
        };
    window.set_session_state(session_state);
    window.set_proto_name(proto.into());
    window.set_exit_ip(exit_ip.into());
    window.set_geo_cc(geo_cc.into());
    window.set_geo_label(geo_label.into());
    window.set_geo_sub(geo_sub.into());
    window.set_latency_ms(latency);
    window.set_node_count(node_count);
    window.set_marker_cc(geo_cc.into());
    window.set_marker_label(geo_label.into());
    window.set_marker_city(
        if geo_cc.is_empty() {
            ""
        } else if settings.lang == "en" {
            "Tokyo"
        } else {
            "东京"
        }
        .into(),
    );
    window.set_uptime_text("00:00:00".into());
    if engine_mode {
        log::info!("engine mode: connect key drives the unified outbound layer");
    }

    // Dot-matrix map: rendered by Rust (`crates/ui/src/map.rs`, ported from
    // Go's rebuildMap) and cached until the size, view or theme changes.
    struct MapCtl {
        renderer: MapRenderer,
        zoom: u8,
        world: bool,
        list: bool,
        last_size: (u32, u32),
    }
    let map_ctl = Rc::new(RefCell::new(MapCtl {
        renderer: MapRenderer::new(),
        zoom: 0,
        world: false,
        list: false,
        last_size: (0, 0),
    }));
    let render_map: Rc<dyn Fn()> = {
        let weak = window.as_weak();
        let ctl = map_ctl.clone();
        let dark_now = dark_now.clone();
        let theme2_now = theme2_now.clone();
        Rc::new(move || {
            let Some(w) = weak.upgrade() else { return };
            let focus = w.get_geo_cc().to_string();
            let win = w.window();
            let sz = win.size();
            let scale = win.scale_factor();
            let lw = sz.width as f32 / scale;
            let lh = sz.height as f32 / scale;
            let (mw, mh) = home_map_body_size(lw, lh);
            let dark = dark_now.get();
            let (bg, fg) = map_palette(dark, theme2_now.get());
            let mut c = ctl.borrow_mut();
            // `MapRenderer::frame` caches the last raster by signature, so
            // calling this again with an unchanged view is nearly free.
            c.last_size = (sz.width, sz.height);
            let zoom = c.zoom;
            let world = c.world;
            let frame = c
                .renderer
                .frame(mw, mh, scale, &focus, zoom, world, dark, &focus, bg, fg);
            w.set_map_image(frame.image);
            w.set_marker_x(frame.marker_x);
            w.set_marker_y(frame.marker_y);
            w.set_marker_visible(frame.marker_visible);
        })
    };
    render_map();

    // Settings change callback: read the UI state, persist, and apply side
    // effects (theme palette, autostart registry, live engine settings).
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let dark_now = dark_now.clone();
        let theme2_now = theme2_now.clone();
        let render_map = render_map.clone();
        let sub_ui = sub_ui.clone();
        window.on_settings_changed(move || {
            let Some(w) = weak.upgrade() else { return };
            let mut s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            let old_autostart = s.autostart;
            let old_lang = s.lang.clone();
            s.theme = theme_from_idx(w.get_set_theme_index()).into();
            s.lang = if w.get_set_lang_index() == 1 { "en".into() } else { "zh".into() };
            s.font_scale = font_from_idx(w.get_set_font_index()).into();
            s.family = family_from_idx(w.get_set_family_index()).into();
            s.proxy_mode = preset_from_idx(w.get_set_preset_index()).into();
            s.endpoint_rank = if w.get_set_rank_index() == 1 { "speed".into() } else { "ping".into() };
            // s.region / openvpn_region / openvpn_node are owned by the exit
            // picker callbacks, not by the old index row.
            s.autostart = w.get_set_autostart();
            s.auto_connect = w.get_set_autoconnect();
            s.close_to_tray = w.get_set_closetotray();
            let old_tun = s.tun_mode;
            s.tun_mode = w.get_set_tun();
            if s.tun_mode && !old_tun && !xehnext_sys::proc::is_elevated() {
                // Save `tun_mode = true` first so the elevated process launches
                // straight into TUN mode; revert if the user cancels UAC.
                if let Err(e) = s.save() {
                    log::error!("settings: save before UAC failed: {e}");
                }
                log::info!("tun: requesting UAC elevation and restarting client");
                if xehnext_sys::proc::relaunch_elevated(&["--from-uac"]) {
                    let _ = slint::quit_event_loop();
                    return;
                }
                log::warn!("tun: UAC elevation cancelled or failed; reverting tun_mode=false");
                s.tun_mode = false;
                w.set_set_tun(false);
                if let Err(e) = s.save() {
                    log::error!("settings: revert tun save failed: {e}");
                }
                if let Ok(mut g) = shared_settings.lock() {
                    *g = s;
                }
                return;
            }
            s.allow_lan = w.get_set_allowlan();
            // Psiphon and OpenVPN exits are mutually exclusive: turning one on
            // turns the other off (the UI toggle handlers do the same, this
            // enforces the invariant for every caller).
            let prev_psiphon = s.psiphon;
            let prev_openvpn = s.openvpn;
            let mut new_psiphon = w.get_set_psiphon();
            let mut new_openvpn = w.get_set_openvpn();
            if new_psiphon && new_openvpn {
                if new_psiphon && !prev_psiphon {
                    new_openvpn = false;
                } else if new_openvpn && !prev_openvpn {
                    new_psiphon = false;
                } else {
                    new_openvpn = false;
                }
            }
            if new_psiphon != w.get_set_psiphon() {
                w.set_set_psiphon(new_psiphon);
            }
            if new_openvpn != w.get_set_openvpn() {
                w.set_set_openvpn(new_openvpn);
            }
            if (new_psiphon && prev_openvpn) || (new_openvpn && prev_psiphon) {
                log::info!(
                    "settings: exits are mutually exclusive -> psiphon={new_psiphon} openvpn={new_openvpn}"
                );
            }
            s.psiphon = new_psiphon;
            s.openvpn = new_openvpn;
            if let Ok(p) = w.get_set_mixed_port().trim().parse::<u16>()
                && p > 0
            {
                s.mixed_port = p;
                w.set_set_lan_addr(lan_share_addr(p).into());
            }
            s.lan_user = w.get_set_lan_user().to_string();
            s.lan_pass = w.get_set_lan_pass().to_string();
            s.domain_direct = w.get_set_domain_direct().to_string();
            s.domain_proxy = w.get_set_domain_proxy().to_string();
            s.default_node = w.get_set_default_node().to_string();
            if let Err(e) = s.save() {
                log::error!("settings: save failed: {e}");
            }
            if s.autostart != old_autostart {
                if let Err(e) = xehnext_sys::autostart::set_autostart(s.autostart) {
                    log::error!("autostart: {e}");
                } else {
                    log::info!("autostart: {}", if s.autostart { "enabled" } else { "disabled" });
                }
            }
            apply_font_scale(&w, font_scale_factor(&s.font_scale));
            if s.lang != old_lang {
                let en = s.lang == "en";
                apply_language(&w, en);
                if let Ok(mut ui) = sub_ui.try_borrow_mut() {
                    ui.en = en;
                }
                let ui = sub_ui.borrow();
                push_sub_rows(&w, &ui);
                push_home_sub(&w, &ui);
                push_warp_nodes(&w, &s);
                w.set_set_default_node(localize_default_node(&s.default_node, en).into());
                w.set_set_psiphon_region(psiphon_region_label(&s.region, en).into());
                w.set_set_vpn_region(
                    openvpn_region_label(&s.openvpn_region, en, &s.openvpn_node).into(),
                );
                log::info!("language: {}", if en { "en" } else { "zh" });
            }
            let new_dark = resolve_theme_dark(&s.theme);
            let new_theme2 = s.theme == "light2";
            if new_dark != dark_now.get() || new_theme2 != theme2_now.get() {
                dark_now.set(new_dark);
                theme2_now.set(new_theme2);
                apply_palette(&w, new_dark, new_theme2);
                render_map();
                log::info!(
                    "theme: {}",
                    if new_dark { "dark" } else if new_theme2 { "light2" } else { "light" }
                );
            }
            log::info!(
                "settings: changed (mode {}, family {}, port {}, tun {}, allow_lan {})",
                s.proxy_mode,
                s.family,
                s.mixed_port,
                s.tun_mode,
                s.allow_lan
            );
            if let Ok(mut g) = shared_settings.lock() {
                *g = s;
            }
        });
    }


    {
        let shared_settings = shared_settings.clone();
        window.window().on_close_requested(move || {
            let to_tray = shared_settings.lock().map(|g| g.close_to_tray).unwrap_or(true);
            if to_tray {
                log::info!("close requested -> hide to tray");
                CloseRequestResponse::HideWindow
            } else {
                log::info!("close requested -> quit");
                let _ = slint::quit_event_loop();
                CloseRequestResponse::KeepWindowShown
            }
        });
    }

    // Window chrome: the client is frameless and draws its own 34px caption
    // band with three round buttons (Go: paintCaption / windowAction).
    {
        let weak = window.as_weak();
        window.on_minimize_requested(move || {
            if let Some(w) = weak.upgrade() {
                w.window().set_minimized(true);
            }
        });
    }
    {
        let weak = window.as_weak();
        window.on_maximize_requested(move || {
            if let Some(w) = weak.upgrade() {
                let maximize = !w.window().is_maximized();
                w.window().set_maximized(maximize);
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        window.on_close_requested(move || {
            let to_tray = shared_settings.lock().map(|g| g.close_to_tray).unwrap_or(true);
            if to_tray {
                log::info!("caption close button -> hide to tray");
                if let Some(w) = weak.upgrade() {
                    let _ = w.hide();
                }
            } else {
                log::info!("caption close button -> quit");
                let _ = slint::quit_event_loop();
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings.clone();
        let log_query_nav = log_query.clone();
        let log_scroll_nav = log_scroll.clone();
        window.on_nav_clicked(move |page| {
            log::info!("nav: page {page}");
            if let Some(w) = weak.upgrade() {
                w.set_current_page(page);
                if page == 1 {
                    let snap = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
                    push_warp_nodes(&w, &snap);
                }
                if page == 2 {
                    let q = log_query_nav.borrow().clone();
                    let sc = *log_scroll_nav.borrow();
                    apply_store_logs(&w, w.get_logs_tab(), &q, sc);
                    w.set_logs_has(store_total() > 0);
                }
                if page == 3 {
                    let port = shared_settings.lock().map(|g| g.mixed_port).unwrap_or(7890);
                    w.set_set_lan_addr(lan_share_addr(port).into());
                }
                // Any popup belongs to its page; leaving it dismisses it.
                if page != 0 {
                    w.set_proto_open(false);
                }
                if page != 1 {
                    w.set_nodes_mode_open(false);
                    w.set_nodes_add_open(false);
                    w.set_nodes_submgr_open(false);
                }
                if page != 3 {
                    w.set_vpn_picker_open(false);
                }
            }
        });
    }
    {
        let engine_tx = engine.as_ref().map(|(h, _)| h.clone());
        window.on_connect_clicked(move || {
            let Some(h) = &engine_tx else {
                log::info!("connect key clicked (demo state: start without XEHN_DEMO for the engine)");
                return;
            };
            let phase = h.shared.lock().map(|s| s.phase).unwrap_or(EnginePhase::Stopped);
            let cmd = match phase {
                EnginePhase::Connected => {
                    log::info!("ui: connect key -> disconnect");
                    EngineCommand::Disconnect
                }
                EnginePhase::Connecting => {
                    log::info!("ui: connect already in progress");
                    return;
                }
                _ => {
                    log::info!("ui: connect key -> connect");
                    EngineCommand::Connect
                }
            };
            let _ = h.tx.send(cmd);
        });
    }
    window.on_proto_clicked(|| {
        log::info!("protocol pill clicked (engine arrives in Phase 3)");
    });
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        let eng = engine
            .as_ref()
            .map(|(h, _)| (h.tx.clone(), h.shared.clone()));
        window.on_proto_picked(move |name| {
            let key = warp_proto_key_from_label(name.as_str());
            log::info!("protocol picked: {name} -> {key}");
            let chained = matches!(key, "gool" | "masque_mm");
            if let Ok(mut s) = shared_settings.lock() {
                s.warp_proto = key.to_string();
                if chained {
                    // GOOL / MASQUE in MASQUE never use Psiphon/OpenVPN exits.
                    s.psiphon = false;
                    s.openvpn = false;
                }
                if let Err(e) = s.save() {
                    log::error!("settings: save failed: {e}");
                }
            }
            // Do NOT start a pool scan here: MASQUE uses a fixed endpoint list,
            // AWG/GOOL share the WG cache, and spawning scanning mihomo cores
            // while the user switches protocols caused duplicate WARP sessions
            // on one account plus CPU spikes that froze the UI.
            if let Some(w) = weak.upgrade() {
                w.set_proto_name(name.clone());
                if chained {
                    w.set_set_psiphon(false);
                    w.set_set_openvpn(false);
                    log::info!("protocol {name}: exits disabled for this protocol");
                }
                if let Ok(s) = shared_settings.lock() {
                    push_warp_nodes(&w, &s);
                }
            }
            // A protocol change while a tunnel is up: disconnect so the next
            // connect rebuilds the engine with the new protocol.
            if let Some((tx, sh)) = &eng {
                let phase = sh.lock().map(|st| st.phase).unwrap_or(EnginePhase::Stopped);
                if matches!(phase, EnginePhase::Connected | EnginePhase::Connecting) {
                    log::info!("protocol picked while busy: disconnecting to apply on next connect");
                    let _ = tx.send(EngineCommand::Disconnect);
                }
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        let geo_rx_cb = geo_rx.clone();
        let geo_pending_bypass_cb = geo_pending_bypass.clone();
        let eng_shared = engine.as_ref().map(|(h, _)| h.shared.clone());
        window.on_geo_download_requested(move || {
            let Some(w) = weak.upgrade() else { return };
            geo_pending_bypass_cb.set(true);
            let started = launch_geo_task(
                shared_settings.clone(),
                eng_shared.clone(),
                geo_rx_cb.clone(),
                false,
                "manual-click",
            );
            if started {
                w.set_geo_ready(false);
                log::info!("geo: 缺少 Geo 数据，开始下载（约 13 MB）…");
            } else {
                log::info!("geo: 规则数据正在下载中…");
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        let eng = engine
            .as_ref()
            .map(|(h, _)| (h.tx.clone(), h.shared.clone()));
        window.on_conn_mode_changed(move || {
            let Some(w) = weak.upgrade() else { return };
            let mode = if w.get_conn_mode().as_str() == "subscription" {
                "subscription"
            } else {
                "warp"
            };
            log::info!("connection mode switched -> {mode}");
            if let Ok(mut s) = shared_settings.lock() {
                s.conn_mode = mode.to_string();
                if let Err(e) = s.save() {
                    log::error!("settings: save failed: {e}");
                }
            }
            if let Some((tx, sh)) = &eng {
                let phase = sh.lock().map(|st| st.phase).unwrap_or(EnginePhase::Stopped);
                if matches!(phase, EnginePhase::Connected | EnginePhase::Connecting) {
                    log::info!("mode switched while busy: disconnecting to apply on next connect");
                    let _ = tx.send(EngineCommand::Disconnect);
                }
            }
        });
    }
    {
        let weak = window.as_weak();
        let input_field = input_field.clone();
        let shared_settings = shared_settings_early.clone();
        let sub_ui_add = sub_ui.clone();
        let launch_loads_add = launch_loads.clone();
        window.on_nodes_add_picked(move |id| {
            let Some(w) = weak.upgrade() else { return };
            let en = shared_settings
                .lock()
                .map(|s| s.lang == "en")
                .unwrap_or(false);
            match id.as_str() {
                "suburl" => {
                    *input_field.borrow_mut() = "import_sub".into();
                    w.set_input_title((if en { "Import Subscription URL" } else { "导入订阅地址" }).into());
                    w.set_input_hint(
                        (if en {
                            "https:// subscription URL; optional group: URL | group"
                        } else {
                            "粘贴 https:// 订阅地址；可选分组：地址 | 分组"
                        })
                        .into(),
                    );
                    w.set_input_value("".into());
                    w.set_input_error("".into());
                    w.set_input_confirm((if en { "Import" } else { "导入" }).into());
                    w.set_input_open(true);
                }
                "subsingle" => {
                    *input_field.borrow_mut() = "import_single".into();
                    w.set_input_title((if en { "Import Single Node" } else { "导入单个节点" }).into());
                    w.set_input_hint(
                        (if en {
                            "Paste vless:// vmess:// trojan:// ss:// hysteria2:// share link"
                        } else {
                            "粘贴 vless:// vmess:// trojan:// ss:// hysteria2:// 分享链接"
                        })
                        .into(),
                    );
                    w.set_input_value("".into());
                    w.set_input_error("".into());
                    w.set_input_confirm((if en { "Import" } else { "导入" }).into());
                    w.set_input_open(true);
                }
                "subfile" => {
                    *input_field.borrow_mut() = "import_sub".into();
                    w.set_input_title((if en { "Import Config File" } else { "导入配置文件" }).into());
                    w.set_input_hint(
                        (if en {
                            "Path to local Clash YAML / JSON / base64 file"
                        } else {
                            "输入本地 Clash YAML / JSON / base64 文件路径"
                        })
                        .into(),
                    );
                    w.set_input_value("".into());
                    w.set_input_error("".into());
                    w.set_input_confirm((if en { "Import" } else { "导入" }).into());
                    w.set_input_open(true);
                }
                "subclip" => {
                    let clip = xehnext_sys::clipboard::get_clipboard_text();
                    let trimmed = clip.trim();
                    if trimmed.is_empty() {
                        log::warn!("sub: clipboard is empty");
                        w.set_home_notice_text(
                            (if en {
                                "Clipboard is empty"
                            } else {
                                "剪贴板为空"
                            })
                            .into(),
                        );
                        return;
                    }
                    if trimmed.starts_with("http://") || trimmed.starts_with("https://") {
                        let mut s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
                        let name = source_name_from_location(trimmed, "url");
                        let sid = format!("s{}", &xehnext_core::helper::generate_token()[..8]);
                        s.sub_sources.push(xehnext_core::settings::SubSource {
                            id: sid.clone(),
                            name: name.clone(),
                            url: trimmed.to_string(),
                            group: String::new(),
                            kind: "url".into(),
                        });
                        s.active_sub = sid.clone();
                        if let Err(e) = s.save() {
                            log::error!("settings: save failed: {e}");
                        }
                        if let Ok(mut g) = shared_settings.lock() {
                            *g = s;
                        }
                        if let Ok(mut ui) = sub_ui_add.try_borrow_mut() {
                            ui.active_sub = sid.clone();
                            ui.sources.push(SubSourceRt {
                                id: sid.clone(),
                                name: name.clone(),
                                url: trimmed.to_string(),
                                group: String::new(),
                                kind: "url".into(),
                                nodes: Vec::new(),
                                raw_proxies: Vec::new(),
                                loading: true,
                                error: None,
                            });
                        }
                        log::info!("sub: imported URL from clipboard: {name}");
                        w.set_nodes_active_sub(sid.clone().into());
                        push_sub_rows(&w, &sub_ui_add.borrow());
                        push_home_sub(&w, &sub_ui_add.borrow());
                        launch_loads_add(vec![sid]);
                        return;
                    }
                    match xehnext_core::sub::parse_subscription(trimmed.as_bytes()) {
                        Ok(parsed) if !parsed.proxies.is_empty() => {
                            let sid = format!("s{}", &xehnext_core::helper::generate_token()[..8]);
                            let sub_dir = xehnext_core::data_dir().join("subs");
                            let path = sub_dir.join(format!("{sid}.txt"));
                            if let Err(e) = fs::create_dir_all(&sub_dir).and_then(|_| fs::write(&path, trimmed)) {
                                log::error!("sub: save clipboard import failed: {e}");
                                return;
                            }
                            let name = if parsed.proxies.len() == 1 {
                                parsed.proxies[0].name.clone()
                            } else if en {
                                format!("Clipboard ({} nodes)", parsed.proxies.len())
                            } else {
                                format!("剪贴板（{} 节点）", parsed.proxies.len())
                            };
                            let loc = path.to_string_lossy().into_owned();
                            let mut s = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
                            s.sub_sources.push(xehnext_core::settings::SubSource {
                                id: sid.clone(),
                                name: name.clone(),
                                url: loc.clone(),
                                group: String::new(),
                                kind: "file".into(),
                            });
                            s.active_sub = sid.clone();
                            let active_name = if !s.active_proxy.is_empty() {
                                s.active_proxy.clone()
                            } else {
                                std::env::var("XEHN_ACTIVE_PROXY").unwrap_or_default()
                            };
                            if let Err(e) = s.save() {
                                log::error!("settings: save failed: {e}");
                            }
                            if let Ok(mut g) = shared_settings.lock() {
                                *g = s;
                            }
                            if let Ok(mut ui) = sub_ui_add.try_borrow_mut() {
                                ui.active_sub = sid.clone();
                                ui.sources.push(SubSourceRt {
                                    id: sid.clone(),
                                    name: name.clone(),
                                    url: loc,
                                    group: String::new(),
                                    kind: "file".into(),
                                    nodes: Vec::new(),
                                    raw_proxies: Vec::new(),
                                    loading: false,
                                    error: None,
                                });
                                let src = ui.sources.last().unwrap();
                                match load_source_nodes(src, &active_name, Duration::from_secs(5)) {
                                    Ok((nodes, specs)) => {
                                        let slot = ui.sources.last_mut().unwrap();
                                        slot.nodes = nodes;
                                        slot.raw_proxies = specs;
                                    }
                                    Err(e) => ui.sources.last_mut().unwrap().error = Some(e),
                                }
                            }
                            log::info!("sub: imported {} node(s) from clipboard", parsed.proxies.len());
                            w.set_nodes_active_sub(sid.into());
                            push_sub_rows(&w, &sub_ui_add.borrow());
                            push_home_sub(&w, &sub_ui_add.borrow());
                        }
                        _ => {
                            *input_field.borrow_mut() = "import_sub".into();
                            w.set_input_title((if en { "Clipboard Import" } else { "剪贴板导入" }).into());
                            w.set_input_hint(
                                (if en {
                                    "Unrecognized clipboard content; edit URL or file path"
                                } else {
                                    "未识别剪贴板内容，请检查或手动输入地址"
                                })
                                .into(),
                            );
                            w.set_input_value(trimmed.into());
                            w.set_input_error("".into());
                            w.set_input_confirm((if en { "Import" } else { "导入" }).into());
                            w.set_input_open(true);
                        }
                    }
                }
                "subqr" => {
                    log::info!("sub: QR image decoding is not yet implemented");
                    *input_field.borrow_mut() = "import_single".into();
                    w.set_input_title((if en { "QR Code Import" } else { "二维码导入" }).into());
                    w.set_input_hint(
                        (if en {
                            "Image QR decoding not built in yet; paste the decoded link here"
                        } else {
                            "暂未内置二维码图片解码，请粘贴扫码得到的分享链接"
                        })
                        .into(),
                    );
                    w.set_input_value("".into());
                    w.set_input_error("".into());
                    w.set_input_confirm((if en { "Import" } else { "导入" }).into());
                    w.set_input_open(true);
                }
                "subrefresh" => {
                    let ids: Vec<String> = sub_ui_add.borrow().sources.iter().map(|s| s.id.clone()).collect();
                    log::info!("sub: refresh requested from add menu for {} source(s)", ids.len());
                    launch_loads_add(ids);
                    push_sub_rows(&w, &sub_ui_add.borrow());
                }
                other => log::warn!("add menu picked unknown item: {other}"),
            }
        });
    }
    window.on_open_link_requested(|url| {
        if let Err(e) = xehnext_sys::open_url(url.as_str()) {
            log::error!("about: open link failed ({url}): {e}");
        } else {
            log::info!("about: opened {url}");
        }
    });
    {
        let shared_settings = shared_settings_early.clone();
        let eng_shared = engine.as_ref().map(|(h, _)| h.shared.clone());
        let weak = window.as_weak();
        window.on_copy_diagnostics_requested(move || {
            let st_cfg = shared_settings.lock().map(|g| g.clone()).unwrap_or_default();
            let en = st_cfg.lang == "en";
            let (phase, ip, cc, city, lat, err) = eng_shared
                .as_ref()
                .and_then(|s| s.lock().ok())
                .map(|g| {
                    (
                        format!("{:?}", g.phase),
                        g.exit_ip.clone(),
                        g.geo_cc.clone(),
                        g.city.clone(),
                        g.latency_ms,
                        g.last_error.clone(),
                    )
                })
                .unwrap_or_else(|| ("Demo".into(), String::new(), String::new(), String::new(), 0, String::new()));
            let elev = xehnext_sys::proc::is_elevated();
            let log_file = log_dir().join("shell.log");
            let text = format!(
                "XEHN v{APP_VERSION}\nOS: windows\nElevated: {elev}\nCore: {}\nMode: {} / {}\nTUN: {}\nMixedPort: {}\nPhase: {phase}\nExit: {ip} ({cc} {city})\nLatency: {lat} ms\nLastError: {err}\nLog: {}\n",
                st_cfg.core_engine,
                st_cfg.conn_mode,
                st_cfg.proxy_mode,
                st_cfg.tun_mode,
                st_cfg.mixed_port,
                log_file.display(),
            );
            match xehnext_sys::clipboard::set_clipboard_text(&text) {
                Ok(()) => {
                    log::info!("about: diagnostics copied to clipboard");
                    if let Some(w) = weak.upgrade() {
                        w.set_about_update_sub(
                            (if en {
                                "Diagnostics copied to clipboard"
                            } else {
                                "诊断信息已复制到剪贴板"
                            })
                            .into(),
                        );
                    }
                }
                Err(e) => log::error!("about: copy diagnostics failed: {e}"),
            }
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        window.on_lan_copy_requested(move || {
            let Some(w) = weak.upgrade() else { return };
            let addr = w.get_set_lan_addr().to_string();
            if addr.is_empty() {
                return;
            }
            let url = format!("http://{addr}");
            let en = shared_settings.lock().map(|g| g.lang == "en").unwrap_or(false);
            match xehnext_sys::clipboard::set_clipboard_text(&url) {
                Ok(()) => {
                    w.set_home_lan_copied(true);
                    let weak_reset = weak.clone();
                    slint::Timer::single_shot(Duration::from_millis(1600), move || {
                        if let Some(w) = weak_reset.upgrade() {
                            w.set_home_lan_copied(false);
                        }
                    });
                    log::info!(
                        "{}",
                        if en {
                            format!("LAN proxy address copied: {url}")
                        } else {
                            format!("已复制局域网共享地址：{url}")
                        }
                    );
                }
                Err(e) => log::warn!("copy LAN address failed: {e}"),
            }
        });
    }
    {
        let shared_settings = shared_settings_early.clone();
        window.on_warp_refresh_requested(move || {
            log::info!("nodes: manual WARP endpoint refresh requested");
            spawn_warp_scan_if_needed(shared_settings.clone(), "manual-refresh");
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        let dark_now = dark_now.clone();
        let theme2_now = theme2_now.clone();
        let render_map = render_map.clone();
        window.on_settings_reset_requested(move || {
            let Some(w) = weak.upgrade() else { return };
            let mut next = Settings::default();
            let old_autostart = shared_settings.lock().map(|g| g.autostart).unwrap_or(false);
            if let Ok(g) = shared_settings.lock() {
                next.sub_sources = g.sub_sources.clone();
                next.active_sub = g.active_sub.clone();
            }
            if let Err(e) = next.save() {
                log::error!("settings: reset save failed: {e}");
            }
            if old_autostart != next.autostart {
                let _ = xehnext_sys::autostart::set_autostart(next.autostart);
            }
            push_settings(&w, &next);
            let en = next.lang == "en";
            apply_language(&w, en);
            apply_font_scale(&w, font_scale_factor(&next.font_scale));
            let new_dark = resolve_theme_dark(&next.theme);
            let new_theme2 = next.theme == "light2";
            dark_now.set(new_dark);
            theme2_now.set(new_theme2);
            apply_palette(&w, new_dark, new_theme2);
            render_map();
            if let Ok(mut g) = shared_settings.lock() {
                *g = next;
            }
            log::info!("settings: restored defaults (subscriptions preserved)");
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        window.on_core_check_requested(move || {
            let en = shared_settings.lock().map(|g| g.lang == "en").unwrap_or(false);
            let weak_bg = weak.clone();
            std::thread::spawn(move || {
                use std::os::windows::process::CommandExt;
                let mihomo_ver = xehnext_core::paths::core_dir()
                    .map(|d| d.join("mihomo.exe"))
                    .filter(|p| p.is_file())
                    .and_then(|bin| {
                        let mut cmd = std::process::Command::new(bin);
                        cmd.arg("-v");
                        cmd.creation_flags(0x0800_0000);
                        cmd.output().ok()
                    })
                    .map(|out| {
                        String::from_utf8_lossy(&out.stdout)
                            .lines()
                            .next()
                            .unwrap_or("")
                            .trim()
                            .to_string()
                    })
                    .filter(|s| !s.is_empty());
                let msg = match mihomo_ver {
                    Some(v) => {
                        if en {
                            format!("Built-in X-Core · {v}")
                        } else {
                            format!("X-Core 内置 · {v}")
                        }
                    }
                    None => {
                        if en {
                            "Built-in X-Core".into()
                        } else {
                            "X-Core 内置".into()
                        }
                    }
                };
                log::info!("settings: core check -> {msg}");
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(w) = weak_bg.upgrade() {
                        w.set_set_core_version(msg.clone().into());
                        w.set_about_core_sub(msg.into());
                    }
                });
            });
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        window.on_check_update_requested(move || {
            let en = shared_settings.lock().map(|g| g.lang == "en").unwrap_or(false);
            if let Some(w) = weak.upgrade() {
                w.set_about_update_sub(
                    (if en { "Checking releases…" } else { "正在检查更新…" }).into(),
                );
            }
            let weak_bg = weak.clone();
            std::thread::spawn(move || {
                use std::os::windows::process::CommandExt;
                let mut cmd = std::process::Command::new("curl.exe");
                cmd.args([
                    "-sSL",
                    "-m",
                    "8",
                    "-w",
                    "\n%{http_code}",
                    "-H",
                    "User-Agent: xehn-client",
                    "-H",
                    "Accept: application/vnd.github+json",
                    "https://api.github.com/repos/hezhanleiok/xehn/releases/latest",
                ]);
                cmd.creation_flags(0x0800_0000);
                let msg = match cmd.output() {
                    Ok(out) if out.status.success() => {
                        let full = String::from_utf8_lossy(&out.stdout);
                        let (body, code_str) = full
                            .rsplit_once('\n')
                            .unwrap_or((full.as_ref(), "0"));
                        let http_code: u16 = code_str.trim().parse().unwrap_or(0);
                        if http_code == 404 {
                            if en {
                                format!("Up to date (v{APP_VERSION}, no published releases)")
                            } else {
                                format!("已是最新版本（v{APP_VERSION}，暂无已发布版本）")
                            }
                        } else if http_code == 403 {
                            if en {
                                "Update check rate-limited by GitHub API (try later)".into()
                            } else {
                                "GitHub API 请求受限，请稍后重试".into()
                            }
                        } else if http_code != 200 {
                            if en {
                                format!("Update check failed (HTTP {http_code})")
                            } else {
                                format!("检查更新失败（HTTP {http_code}）")
                            }
                        } else {
                            let parsed: Result<serde_json::Value, _> = serde_json::from_str(body);
                            match parsed
                                .ok()
                                .and_then(|v| v.get("tag_name").and_then(|t| t.as_str()).map(String::from))
                            {
                                Some(tag) => {
                                    let cmp = match (parse_semver(&tag), parse_semver(APP_VERSION)) {
                                        (Some(r), Some(l)) => r.cmp(&l),
                                        _ => tag
                                            .trim_start_matches('v')
                                            .cmp(APP_VERSION),
                                    };
                                    match cmp {
                                        std::cmp::Ordering::Greater => {
                                            if en {
                                                format!("New release available: {tag} (current v{APP_VERSION})")
                                            } else {
                                                format!("发现新版本：{tag}（当前 v{APP_VERSION}）")
                                            }
                                        }
                                        _ => {
                                            if en {
                                                format!("Up to date (current v{APP_VERSION}, latest release {tag})")
                                            } else {
                                                format!("已是最新版本（当前 v{APP_VERSION}，最新 {tag}）")
                                            }
                                        }
                                    }
                                }
                                None => {
                                    if en {
                                        "No release info returned".into()
                                    } else {
                                        "未获取到发布版本信息".into()
                                    }
                                }
                            }
                        }
                    }
                    _ => {
                        if en {
                            "Update check failed (network unreachable)".into()
                        } else {
                            "检查更新失败（网络不可达）".into()
                        }
                    }
                };
                log::info!("about: update check -> {msg}");
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(w) = weak_bg.upgrade() {
                        w.set_about_update_sub(msg.into());
                    }
                });
            });
        });
    }
    {
        let weak = window.as_weak();
        let shared_settings = shared_settings_early.clone();
        window.on_upgrade_core_requested(move || {
            let en = shared_settings.lock().map(|g| g.lang == "en").unwrap_or(false);
            let weak_bg = weak.clone();
            std::thread::spawn(move || {
                use std::os::windows::process::CommandExt;
                let mihomo_ver = xehnext_core::paths::core_dir()
                    .map(|d| d.join("mihomo.exe"))
                    .filter(|p| p.is_file())
                    .and_then(|bin| {
                        let mut cmd = std::process::Command::new(bin);
                        cmd.arg("-v");
                        cmd.creation_flags(0x0800_0000);
                        cmd.output().ok()
                    })
                    .map(|out| {
                        String::from_utf8_lossy(&out.stdout)
                            .lines()
                            .next()
                            .unwrap_or("")
                            .trim()
                            .to_string()
                    })
                    .filter(|s| !s.is_empty());
                let msg = match mihomo_ver {
                    Some(v) => {
                        if en {
                            format!("X-Core built-in · fallback {v}")
                        } else {
                            format!("X-Core 内置 · 回退 {v}")
                        }
                    }
                    None => {
                        if en {
                            "X-Core built-in (mihomo.exe not found)".into()
                        } else {
                            "X-Core 内置（未找到 mihomo.exe）".into()
                        }
                    }
                };
                log::info!("about: core probe -> {msg}");
                let _ = slint::invoke_from_event_loop(move || {
                    if let Some(w) = weak_bg.upgrade() {
                        w.set_about_core_sub(msg.into());
                    }
                });
            });
        });
    }
    window.on_nodes_sub_picked(|id| {
        log::info!("subscription switched: {}", if id.is_empty() { "all" } else { id.as_str() });
    });
    {
        let weak = window.as_weak();
        window.on_home_mode_requested(move || {
            log::info!("home node picker -> mode page");
            if let Some(w) = weak.upgrade() {
                w.set_home_node_open(false);
                w.set_nodes_sub_mode(true);
                w.set_current_page(1);
            }
        });
    }
    {
        let weak = window.as_weak();
        let ctl = map_ctl.clone();
        let render_map = render_map.clone();
        window.on_map_action(move |action| {
            log::info!("map action: {action}");
            {
                let mut c = ctl.borrow_mut();
                match action.as_str() {
                    "zoom-in" => c.zoom = (c.zoom + 1).min(2),
                    "zoom-out" => c.zoom = c.zoom.saturating_sub(1),
                    "locate" => {
                        c.world = !c.world;
                        c.list = false;
                    }
                    "view-map" => c.list = false,
                    "view-list" => c.list = true,
                    _ => {}
                }
            }
            if let Some(w) = weak.upgrade() {
                let c = ctl.borrow();
                w.set_map_world(c.world);
                w.set_map_list(c.list);
            }
            render_map();
        });
    }

    let tray = if std::env::var("XEHN_SHELL_NO_TRAY").as_deref() == Ok("1") {
        log::info!("tray disabled by XEHN_SHELL_NO_TRAY");
        None
    } else {
        match Tray::new() {
            Ok(tray) => {
                let weak = window.as_weak();
                tray.on_show_requested(move || {
                    if let Some(window) = weak.upgrade() {
                        if let Err(err) = window.show() {
                            log::error!("show window failed: {err}");
                        }
                        activate_window(WINDOW_TITLE);
                    }
                });
                tray.on_quit_requested(|| {
                    log::info!("quit requested from tray");
                    let _ = slint::quit_event_loop();
                });
                if let Err(err) = tray.show() {
                    log::warn!("tray icon could not be shown: {err}");
                } else {
                    log::info!("tray icon shown");
                }
                Some(tray)
            }
            Err(err) => {
                log::warn!("tray icon could not be created: {err}");
                None
            }
        }
    };

    // Go client startup size: defaultW x defaultH = 960x600 logical px,
    // shrinking to 840x540 (enforced by the window's min-width/min-height).
    let mut initial = (960.0_f32, 600.0_f32);
    if let Ok(spec) = std::env::var("XEHN_SHELL_SIZE") {
        let parts: Vec<f32> = spec
            .split(['x', 'X'])
            .filter_map(|v| v.trim().parse::<f32>().ok())
            .collect();
        if let [w, h] = parts.as_slice() {
            initial = (*w, *h);
            log::info!("window size override: {w}x{h}");
        }
    }
    window
        .window()
        .set_size(slint::LogicalSize::new(initial.0, initial.1));
    // Re-render the map for the final window size (it is drawn in physical
    // pixels at the window's scale factor).
    render_map();

    // Follow window resizes: the map raster is sized to the body in physical
    // pixels, so it must be rebuilt when the window (or DPI) changes.
    let resize_timer = slint::Timer::default();
    {
        let weak = window.as_weak();
        let ctl = map_ctl.clone();
        let render_map = render_map.clone();
        resize_timer.start(
            slint::TimerMode::Repeated,
            Duration::from_millis(150),
            move || {
                let Some(w) = weak.upgrade() else { return };
                let sz = w.window().size();
                let changed = ctl.borrow().last_size != (sz.width, sz.height);
                if changed {
                    render_map();
                }
            },
        );
    }


    // Connecting animation: redraw the ring arc smoothly while on Home in the
    // connecting state (skipped on other tabs and when idle/connected).
    let spin_timer = slint::Timer::default();
    {
        let weak = window.as_weak();
        let origin = Instant::now();
        spin_timer.start(
            slint::TimerMode::Repeated,
            Duration::from_millis(48),
            move || {
                let Some(w) = weak.upgrade() else { return };
                if w.get_session_state() == 1 && w.get_current_page() == 0 {
                    let t = origin.elapsed().as_secs_f32();
                    let start = -90.0 + (t * 220.0) % 360.0;
                    w.set_spin_arc(spin_arc_path(start, 0.30, 0.038).into());
                } else if !w.get_spin_arc().is_empty() {
                    w.set_spin_arc("".into());
                }
            },
        );
    }

    // Engine UI timer: mirrors engine phase -> session state, drives uptime
    // and refreshes the 日志 page when the log ring changes.
    let mut engine_timer: Option<slint::Timer> = None;
    if let Some((handle, _)) = &engine {
        let weak = window.as_weak();
        let shared = handle.shared.clone();
        let shared_settings = shared_settings.clone();
        let render_map = render_map.clone();
        let timer = slint::Timer::default();
        let mut last_phase: i32 = -1;
        let mut last_uptime: i64 = -1;
        let mut last_log_seq: u64 = u64::MAX;
        let mut last_notice = String::new();
        let log_query_timer = log_query.clone();
        let log_scroll_timer = log_scroll.clone();
        timer.start(
            slint::TimerMode::Repeated,
            Duration::from_millis(200),
            move || {
                let Some(w) = weak.upgrade() else { return };
                let (phase, connected_at, exit_ip, geo_cc, city, lat, last_error, notice) = {
                    let Ok(st) = shared.lock() else { return };
                    (
                        st.phase as i32,
                        st.connected_at,
                        st.exit_ip.clone(),
                        st.geo_cc.clone(),
                        st.city.clone(),
                        st.latency_ms,
                        st.last_error.clone(),
                        st.notice.clone(),
                    )
                };
                if phase == EnginePhase::Connected as i32 {
                    if notice != last_notice {
                        last_notice = notice.clone();
                        w.set_home_notice_text(notice.into());
                    }
                    let (allow_lan, port) = shared_settings
                        .lock()
                        .map(|s| (s.allow_lan, s.mixed_port))
                        .unwrap_or((false, 7890));
                    let desired_banner = if allow_lan {
                        let cached = w.get_set_lan_addr().to_string();
                        if cached.is_empty() {
                            lan_share_addr(port)
                        } else {
                            cached
                        }
                    } else {
                        String::new()
                    };
                    if w.get_home_lan_banner().as_str() != desired_banner.as_str() {
                        w.set_home_lan_banner(desired_banner.into());
                    }
                } else {
                    if !last_notice.is_empty() {
                        last_notice.clear();
                        w.set_home_notice_text("".into());
                    }
                    if !w.get_home_lan_banner().is_empty() {
                        w.set_home_lan_banner("".into());
                    }
                }
                if phase != last_phase {
                    last_phase = phase;
                    w.set_session_state(phase);
                    if phase == EnginePhase::Failed as i32 {
                        w.set_home_error_text(last_error.into());
                    } else {
                        w.set_home_error_text("".into());
                    }
                    if phase != EnginePhase::Connected as i32 {
                        w.set_exit_ip("".into());
                        w.set_geo_cc("".into());
                        w.set_geo_label("".into());
                        w.set_geo_sub("".into());
                        w.set_latency_ms(0);
                        w.set_marker_cc("".into());
                        w.set_marker_label("".into());
                        w.set_marker_city("".into());
                        w.set_uptime_text("00:00:00".into());
                        last_uptime = -1;
                    }
                }
                if phase == EnginePhase::Connected as i32 {
                    if lat > 0 && w.get_latency_ms() != lat {
                        w.set_latency_ms(lat);
                    }
                    if !exit_ip.is_empty() && exit_ip.as_str() != w.get_exit_ip().as_str() {
                        let en = shared_settings
                            .lock()
                            .map(|s| s.lang == "en")
                            .unwrap_or(false);
                        let name = region_name(&geo_cc, en);
                        let label = if geo_cc.is_empty() || name == geo_cc {
                            geo_cc.clone()
                        } else {
                            format!("{name} · {geo_cc}")
                        };
                        log::info!("ui: exit info applied ({exit_ip}, {label}, {city})");
                        w.set_exit_ip(exit_ip.into());
                        w.set_geo_cc(geo_cc.clone().into());
                        w.set_geo_label(label.clone().into());
                        w.set_geo_sub(city.clone().into());
                        w.set_marker_cc(geo_cc.into());
                        w.set_marker_label(label.into());
                        w.set_marker_city(city.into());
                        render_map();
                    }
                }
                if phase == EnginePhase::Connected as i32
                    && let Some(t0) = connected_at
                {
                    let secs = t0.elapsed().as_secs() as i64;
                    if secs != last_uptime {
                        last_uptime = secs;
                        w.set_uptime_text(
                            format!("{:02}:{:02}:{:02}", secs / 3600, (secs / 60) % 60, secs % 60)
                                .into(),
                        );
                    }
                }
                let seq = LOG_SEQ.load(Ordering::Relaxed);
                if seq != last_log_seq && w.get_current_page() == 2 {
                    last_log_seq = seq;
                    let q = log_query_timer.borrow().clone();
                    let sc = *log_scroll_timer.borrow();
                    apply_store_logs(&w, w.get_logs_tab(), &q, sc);
                    w.set_logs_has(store_total() > 0);
                }
            },
        );
        engine_timer = Some(timer);
    }

    // Diagnostic: exercise the real exit-picker refresh/latency callbacks from
    // the runtime (verifies the old RefCell double-borrow crash is gone).
    if let Ok(which) = std::env::var("XEHN_DEMO_PICKER_TEST") {
        let weak = window.as_weak();
        slint::Timer::single_shot(Duration::from_millis(900), move || {
            if let Some(w) = weak.upgrade() {
                w.set_current_page(3);
                w.set_set_openvpn(true);
                w.set_set_psiphon(false);
                w.set_vp_mode("openvpn".into());
                w.invoke_exit_picker_opened("openvpn".into());
                w.set_vpn_picker_open(true);
                if which == "refresh" {
                    w.invoke_vp_refresh();
                    log::info!("diag: vp-refresh invoked");
                } else if which == "delay" {
                    w.invoke_vp_delay();
                    log::info!("diag: vp-delay invoked");
                }
            }
        });
    }

    // ---- Geo ruleset: reflect readiness in the UI, auto-download when
    // missing, and periodically check for updates (Go: 60 h interval, never
    // replaces while a session is active).
    {
        let geo_ready0 = xehnext_core::paths::core_dir()
            .is_some_and(|d| xehnext_core::geo::geo_data_ready(&d));
        window.set_geo_ready(geo_ready0);
        log::info!(
            "geo: ready={geo_ready0} dir={:?}",
            xehnext_core::paths::core_dir()
        );
        let eng_shared_geo = engine.as_ref().map(|(h, _)| h.shared.clone());
        if !geo_ready0 {
            log::info!("geo: 缺少 Geo 数据，后台自动下载（约 13 MB）…");
            launch_geo_task(
                shared_settings_early.clone(),
                eng_shared_geo.clone(),
                geo_rx.clone(),
                false,
                "startup-missing",
            );
        } else if xehnext_core::paths::core_dir()
            .is_some_and(|d| xehnext_core::geo::geo_auto_check_due(&d))
        {
            // Go waits two minutes so startup probes get the network first.
            let ss = shared_settings_early.clone();
            let rx = geo_rx.clone();
            let es = eng_shared_geo.clone();
            slint::Timer::single_shot(Duration::from_secs(120), move || {
                let busy = es
                    .as_ref()
                    .and_then(|sh| sh.lock().ok().map(|st| {
                        matches!(st.phase, EnginePhase::Connected | EnginePhase::Connecting)
                    }))
                    .unwrap_or(false);
                if busy {
                    log::info!("geo: 会话进行中，规则自动更新本次只检查不替换");
                } else {
                    launch_geo_task(ss.clone(), es.clone(), rx.clone(), false, "auto-due");
                }
            });
        }
        // Retry periodically (30 min): a session that was active at the due
        // time must not block the check forever; 60 h interval keeps this cheap.
        let geo_timer = slint::Timer::default();
        let ss = shared_settings_early.clone();
        let rx = geo_rx.clone();
        let es = eng_shared_geo;
        geo_timer.start(
            slint::TimerMode::Repeated,
            Duration::from_secs(30 * 60),
            move || {
                let dir = match xehnext_core::paths::core_dir() {
                    Some(d) => d,
                    None => return,
                };
                if !xehnext_core::geo::geo_data_ready(&dir)
                    || !xehnext_core::geo::geo_auto_check_due(&dir)
                {
                    return;
                }
                let phase = es
                    .as_ref()
                    .and_then(|sh| sh.lock().ok().map(|st| st.phase));
                if matches!(phase, Some(EnginePhase::Connected) | Some(EnginePhase::Connecting)) {
                    log::info!("geo: 会话进行中，规则自动更新本次只检查不替换");
                    return;
                }
                launch_geo_task(ss.clone(), es.clone(), rx.clone(), false, "auto-periodic");
            },
        );
        // keep the timer alive for the event loop
        let _ = Box::leak(Box::new(geo_timer));
    }

    if (std::env::var("XEHN_AUTO_CONNECT").as_deref() == Ok("1") || settings.auto_connect)
        && let Some((handle, _)) = &engine
    {
        let tx = handle.tx.clone();
        slint::Timer::single_shot(Duration::from_millis(600), move || {
            let _ = tx.send(EngineCommand::Connect);
        });
        log::info!("auto-connect armed: connect 600 ms after start");
    }

    // Diagnostic: toggle zh/en at runtime through the same path the settings
    // language dropdown uses (set index -> settings-changed callback).
    if let Ok(ms) = std::env::var("XEHN_DEMO_LANG_SWITCH_MS")
        && let Ok(ms) = ms.trim().parse::<u64>()
    {
        let weak = window.as_weak();
        slint::Timer::single_shot(Duration::from_millis(ms), move || {
            if let Some(w) = weak.upgrade() {
                let next = if w.get_set_lang_index() == 1 { 0 } else { 1 };
                w.set_set_lang_index(next);
                w.invoke_settings_changed();
                log::info!("demo: language index toggled to {next} at runtime");
            }
        });
    }

    let hidden = std::env::var("XEHN_SHELL_HIDDEN").as_deref() == Ok("1");
    if !hidden && let Err(err) = window.show() {
        log::error!("failed to show main window: {err}");
        return;
    }
    let size = window.window().size();
    let scale = window.window().scale_factor();
    log::info!(
        "window {} after {} ms ({}x{} physical, scale {:.2})",
        if hidden { "kept hidden" } else { "shown" },
        started.elapsed().as_millis(),
        size.width,
        size.height,
        scale
    );

    // First event-loop tick: the window is on screen and about to render.
    let tick_started = started;
    slint::Timer::single_shot(Duration::from_millis(0), move || {
        log::info!("event loop running after {} ms", tick_started.elapsed().as_millis());
    });
    // Settled idle memory once the first frame has been painted and presented.
    slint::Timer::single_shot(Duration::from_millis(500), || {
        log_memory("idle");
    });

    if let Some(ms) = env_ms("XEHN_SHELL_DIAG_MS") {
        log::info!("diagnostic auto-quit armed: {ms} ms");
        if ms >= 1000 {
            slint::Timer::single_shot(Duration::from_millis(ms / 2), || {
                log_memory("diag-mid");
            });
        }
        slint::Timer::single_shot(Duration::from_millis(ms), move || {
            log_memory("diag-end");
            log::info!("diagnostic auto-quit");
            let _ = slint::quit_event_loop();
        });
    }

    if let Err(err) = slint::run_event_loop() {
        log::error!("event loop failed: {err}");
    }

    drop(engine_timer);
    if let Some((handle, join)) = engine {
        let _ = handle.tx.send(EngineCommand::Shutdown);
        let _ = join.join();
    }
    drop(tray);
    drop(window);
    log::info!(
        "shell exiting after {} ms",
        started.elapsed().as_millis()
    );
    log::logger().flush();
}

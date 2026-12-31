//! Pure-Rust in-process Psiphon exit (`psiphon-tunnel-core` + `sing`).
//!
//! Replaces the external Go `psiphon.exe` sidecar with the pure-Rust Psiphon
//! protocol stack ported from the Android client: multi-tunnel carrier pool
//! (`tunnel_pool_size = 3`), 8 MiB SSH channel receive window, 64 KiB
//! bidirectional SOCKS5 relay buffers, and `TCP_NODELAY`.

use std::net::{IpAddr, SocketAddr};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use psiphon_tunnel_core as psi;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};

/// TCP-only tunnel protocol set used when routing Psiphon through an upstream
/// WARP or subscription SOCKS5 proxy: QUIC/UDP protocols cannot ride TCP SOCKS.
pub const PSIPHON_V1_PROTOCOLS: &[&str] = &[
    "OSSH",
    "TLS-OSSH",
    "SHADOWSOCKS-OSSH",
    "UNFRONTED-MEEK-OSSH",
    "UNFRONTED-MEEK-HTTPS-OSSH",
    "UNFRONTED-MEEK-SESSION-TICKET-OSSH",
    "FRONTED-MEEK-OSSH",
    "FRONTED-MEEK-HTTP-OSSH",
];

/// Parallel SSH/OSSH tunnel pool matching the Android engine (Go default = 1).
pub const DEFAULT_TUNNEL_POOL_SIZE: usize = 3;
/// 8 MiB SSH channel receive window matching the Android engine.
pub const DEFAULT_SSH_WINDOW_SIZE: u32 = psi::DEFAULT_SSH_CHANNEL_WINDOW_SIZE;
/// Concurrent dial workers while filling the tunnel pool.
pub const DEFAULT_WORKER_POOL_SIZE: usize = 4;

#[derive(Clone, Debug)]
pub struct PsiphonLaunch {
    /// Kept optional/informational (no external `psiphon.exe` is executed).
    pub exe_path: PathBuf,
    pub data_dir: PathBuf,
    pub base_config: PathBuf,
    /// `socks5://127.0.0.1:<underlay port>` — Psiphon's own server dials ride
    /// the WARP/subscription underlay rendered in xcore.
    pub upstream: String,
    pub socks_port: u16,
    pub egress_region: String,
}

/// Resolve the official `client.config` (PSIPHON_CONFIG env or `<core>/client.config`).
pub fn resolve_client_config(core_dir: &Path) -> Option<PathBuf> {
    if let Ok(p) = std::env::var("PSIPHON_CONFIG") {
        let p = PathBuf::from(p);
        if p.is_file() {
            return Some(p);
        }
    }
    for name in ["client.config", "psiphon.config"] {
        let p = core_dir.join(name);
        if p.is_file() {
            return Some(p);
        }
    }
    None
}

/// Pure-Rust build no longer requires an external `psiphon.exe`.
/// Returns `None` so callers rely only on `resolve_client_config`.
pub fn resolve_exe(core_dir: &Path) -> Option<PathBuf> {
    let p = core_dir.join("psiphon.exe");
    if p.is_file() { Some(p) } else { None }
}

/// Build the JSON configuration object (also used by unit tests and logging).
pub fn build_config(l: &PsiphonLaunch) -> Result<serde_json::Value, String> {
    let raw = std::fs::read_to_string(&l.base_config)
        .map_err(|e| format!("读取 Psiphon client.config 失败 {}: {e}", l.base_config.display()))?;
    let mut cfg: serde_json::Value =
        serde_json::from_str(&raw).map_err(|e| format!("解析 Psiphon client.config 失败: {e}"))?;
    let obj = cfg
        .as_object_mut()
        .ok_or_else(|| "Psiphon client.config is not a JSON object".to_string())?;
    obj.insert("LocalSocksProxyPort".into(), serde_json::json!(l.socks_port));
    obj.insert("LocalHttpProxyPort".into(), serde_json::json!(0));
    obj.insert(
        "DataRootDirectory".into(),
        serde_json::json!(l.data_dir.to_string_lossy()),
    );
    for k in [
        "MigrateDataStoreDirectory",
        "MigrateObfuscatedServerListDownloadDirectory",
        "MigrateRemoteServerListDownloadFilename",
        "MigrateUpgradeDownloadFilename",
    ] {
        obj.remove(k);
    }
    obj.remove("UpstreamProxyUrl");
    obj.insert("UpstreamProxyURL".into(), serde_json::json!(l.upstream));
    obj.insert("EmitDiagnosticNotices".into(), serde_json::json!(false));
    obj.insert(
        "EgressRegion".into(),
        serde_json::json!(l.egress_region.trim().to_ascii_uppercase()),
    );
    obj.insert("TunnelPoolSize".into(), serde_json::json!(DEFAULT_TUNNEL_POOL_SIZE));
    obj.insert(
        "ConnectionWorkerPoolSize".into(),
        serde_json::json!(DEFAULT_WORKER_POOL_SIZE),
    );
    obj.insert("DisableTactics".into(), serde_json::json!(true));
    if !obj.contains_key("LimitTunnelProtocols") {
        obj.insert(
            "LimitTunnelProtocols".into(),
            serde_json::json!(PSIPHON_V1_PROTOCOLS),
        );
    }
    Ok(cfg)
}

fn build_rust_config(l: &PsiphonLaunch) -> Result<psi::Config, String> {
    let raw = std::fs::read_to_string(&l.base_config)
        .map_err(|e| format!("读取 Psiphon client.config 失败 {}: {e}", l.base_config.display()))?;
    let mut cfg = psi::Config::load_json(raw.as_bytes())
        .map_err(|e| format!("解析 Psiphon client.config 失败: {e}"))?;
    cfg.data_root_directory = l.data_dir.to_string_lossy().into_owned();
    let region = l.egress_region.trim().to_ascii_uppercase();
    if region.len() == 2 && region.bytes().all(|b| b.is_ascii_uppercase()) {
        cfg.egress_region = region;
    } else {
        cfg.egress_region.clear();
    }
    cfg.disable_local_socks_proxy = true;
    cfg.disable_local_http_proxy = true;
    cfg.emit_diagnostic_notices = false;
    cfg.establish_tunnel_timeout_seconds = Some(0);
    cfg.ssh_channel_window_size = DEFAULT_SSH_WINDOW_SIZE;
    cfg.tunnel_pool_size = DEFAULT_TUNNEL_POOL_SIZE;
    let upstream = l.upstream.trim();
    if !upstream.is_empty() {
        cfg.upstream_proxy_url = upstream.to_string();
        cfg.disable_tactics = true;
        cfg.limit_tunnel_protocols = PSIPHON_V1_PROTOCOLS.iter().map(|s| (*s).to_string()).collect();
        cfg.connection_worker_pool_size = DEFAULT_WORKER_POOL_SIZE;
    }
    cfg.commit(true).map_err(|e| format!("提交 Psiphon 配置失败: {e}"))?;
    Ok(cfg)
}

/// Copy bundled `server_list.dat` next to `client.config` into the runtime
/// data directory if no `remote_server_list` cache exists yet.
fn seed_remote_server_list(l: &PsiphonLaunch) {
    let Some(core_dir) = l.base_config.parent() else {
        return;
    };
    let seed = core_dir.join("server_list.dat");
    if !seed.is_file() {
        return;
    }
    let target_dir = l.data_dir.join(psi::config::PSIPHON_DATA_SUBDIR);
    let target = target_dir.join("remote_server_list");
    if target.is_file()
        && std::fs::metadata(&target).map(|m| m.len() > 0).unwrap_or(false)
    {
        return;
    }
    if std::fs::create_dir_all(&target_dir).is_ok() {
        let _ = std::fs::copy(&seed, &target);
    }
}

/// In-process pure-Rust Psiphon controller + local SOCKS5 bridge.
pub struct PsiphonProcess {
    controller: Arc<psi::Controller>,
    cancel: sing::CancelToken,
    rt: Option<tokio::runtime::Runtime>,
    last_notice: Arc<Mutex<String>>,
    _notice_sub: Option<psi::NoticeSubscription>,
    socks_port: u16,
    eff_pool: usize,
    eff_win: u32,
}

impl PsiphonProcess {
    pub fn start(l: &PsiphonLaunch) -> Result<Self, String> {
        std::fs::create_dir_all(&l.data_dir)
            .map_err(|e| format!("创建 Psiphon 数据目录失败: {e}"))?;
        seed_remote_server_list(l);
        let cfg = build_rust_config(l)?;
        let eff_win = cfg.effective_ssh_window_size();
        let eff_pool = cfg.effective_tunnel_pool_size();
        let last_notice = Arc::new(Mutex::new(String::new()));
        let last_notice_cb = last_notice.clone();
        let notice_sub = psi::subscribe_notices(move |ev| {
            let msg = match ev.notice_type.as_str() {
                "Tunnels" => format!(
                    "已建立隧道 {}",
                    ev.data.get("count").and_then(|x| x.as_u64()).unwrap_or(1)
                ),
                "ConnectingServer" => "正在连接 Psiphon 节点…".to_string(),
                "ActiveTunnel" => format!(
                    "隧道已激活 ({})",
                    ev.data
                        .get("protocol")
                        .and_then(|x| x.as_str())
                        .unwrap_or("OSSH")
                ),
                "EstablishTunnelError" | "Alert" => ev
                    .data
                    .get("message")
                    .and_then(|x| x.as_str())
                    .unwrap_or("")
                    .to_string(),
                _ => String::new(),
            };
            if !msg.is_empty()
                && let Ok(mut g) = last_notice_cb.lock()
            {
                *g = msg;
            }
        });

        let rt = tokio::runtime::Builder::new_multi_thread()
            .worker_threads(2)
            .thread_stack_size(8 * 1024 * 1024)
            .enable_all()
            .build()
            .map_err(|e| format!("创建 Psiphon 运行时失败: {e}"))?;
        let controller = rt
            .block_on(async { psi::Controller::new(cfg) })
            .map_err(|e| format!("初始化纯 Rust Psiphon 控制器失败: {e}"))?;
        let cancel = sing::CancelToken::default();
        let listen_addr = SocketAddr::from((IpAddr::from([127, 0, 0, 1]), l.socks_port));
        let listener = rt
            .block_on(async { TcpListener::bind(listen_addr).await })
            .map_err(|e| format!("绑定 Psiphon 本地 SOCKS5 {listen_addr} 失败: {e}"))?;
        let socks_port = listener.local_addr().map(|a| a.port()).unwrap_or(l.socks_port);

        let ctrl_run = controller.clone();
        let cancel_run = cancel.clone();
        rt.spawn(async move {
            ctrl_run.run(cancel_run).await;
        });

        let ctrl_acc = controller.clone();
        let cancel_acc = cancel.clone();
        rt.spawn(async move {
            accept_loop(listener, ctrl_acc, cancel_acc).await;
        });

        Ok(Self {
            controller,
            cancel,
            rt: Some(rt),
            last_notice,
            _notice_sub: Some(notice_sub),
            socks_port,
            eff_pool,
            eff_win,
        })
    }

    pub fn pid(&self) -> Option<u32> {
        None
    }

    pub fn is_running(&mut self) -> bool {
        !self.cancel.is_cancelled() && self.rt.is_some()
    }

    pub fn is_alive(&self) -> bool {
        !self.cancel.is_cancelled() && self.rt.is_some()
    }

    /// Block until at least one tunnel is established in the pool.
    pub fn wait_ready(
        &mut self,
        socks_port: u16,
        timeout: Duration,
        log: &mut dyn FnMut(&str),
    ) -> Result<(), String> {
        let start = Instant::now();
        let deadline = start + timeout;
        let mut last_log = Instant::now() - Duration::from_secs(10);
        let listen_port = if socks_port > 0 { socks_port } else { self.socks_port };
        loop {
            if self.cancel.is_cancelled() {
                return Err("纯 Rust Psiphon 已取消".into());
            }
            if self.controller.has_active_tunnel() {
                let pool_cnt = self.controller.active_tunnel_count();
                let proto = self.controller.active_protocol().unwrap_or_default();
                log(&format!(
                    "psiphon: 纯 Rust 隧道已建立（proto={proto} socks=127.0.0.1:{listen_port} win={}KiB pool={pool_cnt}/{} 耗时={:.1}s）",
                    self.eff_win / 1024,
                    self.eff_pool,
                    start.elapsed().as_secs_f32()
                ));
                return Ok(());
            }
            if last_log.elapsed() >= Duration::from_secs(5) {
                last_log = Instant::now();
                let notice = self
                    .last_notice
                    .lock()
                    .map(|g| g.clone())
                    .unwrap_or_default();
                let stage = if notice.is_empty() {
                    "正在连接 Psiphon 服务器（纯 Rust）…".to_string()
                } else {
                    format!("最新状态: {notice}")
                };
                log(&format!("psiphon: {stage}"));
            }
            if Instant::now() >= deadline {
                let notice = self
                    .last_notice
                    .lock()
                    .map(|g| g.clone())
                    .unwrap_or_default();
                return Err(format!(
                    "纯 Rust Psiphon 在 {} 秒内未建立隧道（最后状态: {}）",
                    timeout.as_secs(),
                    if notice.is_empty() { "无" } else { notice.as_str() }
                ));
            }
            std::thread::sleep(Duration::from_millis(120));
        }
    }

    pub fn stop(&mut self) {
        self.cancel.cancel();
        self._notice_sub.take();
        if let Some(rt) = self.rt.take() {
            rt.shutdown_background();
        }
    }
}

impl Drop for PsiphonProcess {
    fn drop(&mut self) {
        self.stop();
    }
}

async fn accept_loop(
    listener: TcpListener,
    controller: Arc<psi::Controller>,
    cancel: sing::CancelToken,
) {
    loop {
        tokio::select! {
            _ = cancel.cancelled() => break,
            res = listener.accept() => {
                let Ok((conn, _peer)) = res else { continue };
                let c = controller.clone();
                let tok = cancel.child();
                tokio::spawn(async move {
                    let _ = serve_socks_conn(conn, c, tok).await;
                });
            }
        }
    }
}

async fn serve_socks_conn(
    mut conn: TcpStream,
    controller: Arc<psi::Controller>,
    cancel: sing::CancelToken,
) -> std::io::Result<()> {
    let mut hdr = [0u8; 2];
    conn.read_exact(&mut hdr).await?;
    if hdr[0] != 5 {
        return Ok(());
    }
    let mut methods = vec![0u8; hdr[1] as usize];
    conn.read_exact(&mut methods).await?;
    conn.write_all(&[5u8, 0]).await?;

    let mut req = [0u8; 4];
    conn.read_exact(&mut req).await?;
    if req[0] != 5 || req[1] != 1 {
        let _ = conn.write_all(&[5, 7, 0, 1, 0, 0, 0, 0, 0, 0]).await;
        return Ok(());
    }
    let host = match req[3] {
        1 => {
            let mut b = [0u8; 4];
            conn.read_exact(&mut b).await?;
            format!("{}.{}.{}.{}", b[0], b[1], b[2], b[3])
        }
        4 => {
            let mut b = [0u8; 16];
            conn.read_exact(&mut b).await?;
            let ip = std::net::Ipv6Addr::from(b);
            format!("[{ip}]")
        }
        3 => {
            let mut l = [0u8; 1];
            conn.read_exact(&mut l).await?;
            let mut b = vec![0u8; l[0] as usize];
            conn.read_exact(&mut b).await?;
            String::from_utf8_lossy(&b).to_string()
        }
        _ => {
            let _ = conn.write_all(&[5, 8, 0, 1, 0, 0, 0, 0, 0, 0]).await;
            return Ok(());
        }
    };
    let mut pb = [0u8; 2];
    conn.read_exact(&mut pb).await?;
    let port = u16::from_be_bytes(pb);
    let target = format!("{host}:{port}");

    let _ = conn.set_nodelay(true);
    match controller.dial_with_cancel(&cancel, &target, true).await {
        Ok(mut stream) => {
            conn.write_all(&[5, 0, 0, 1, 0, 0, 0, 0, 0, 0]).await?;
            let _ = tokio::io::copy_bidirectional_with_sizes(
                &mut conn,
                &mut stream,
                64 * 1024,
                64 * 1024,
            )
            .await;
        }
        Err(e) => {
            let _ = conn.write_all(&[5, 5, 0, 1, 0, 0, 0, 0, 0, 0]).await;
            log::debug!("psiphon socks dial {target} failed: {e}");
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn overlay_sets_runtime_fields() {
        let dir = std::env::temp_dir().join(format!("psiphon-test-{}", std::process::id()));
        let _ = std::fs::create_dir_all(&dir);
        let base = dir.join("client.config");
        std::fs::write(
            &base,
            r#"{"SponsorId":"x","UpstreamProxyUrl":"old","MigrateDataStoreDirectory":"z","LimitTunnelProtocols":["OSSH"]}"#,
        )
        .unwrap();
        let launch = PsiphonLaunch {
            exe_path: PathBuf::new(),
            data_dir: dir.clone(),
            base_config: base,
            upstream: "socks5://127.0.0.1:7891".into(),
            socks_port: 18081,
            egress_region: "sg".into(),
        };
        let cfg = build_config(&launch).unwrap();
        assert_eq!(cfg["LocalSocksProxyPort"], 18081);
        assert_eq!(cfg["UpstreamProxyURL"], "socks5://127.0.0.1:7891");
        assert_eq!(cfg["EgressRegion"], "SG");
        assert_eq!(cfg["TunnelPoolSize"], DEFAULT_TUNNEL_POOL_SIZE);
        assert_eq!(cfg["ConnectionWorkerPoolSize"], DEFAULT_WORKER_POOL_SIZE);
        assert_eq!(cfg["DisableTactics"], true);
        assert!(cfg.get("UpstreamProxyUrl").is_none());
        assert!(cfg.get("MigrateDataStoreDirectory").is_none());
        assert_eq!(cfg["LimitTunnelProtocols"][0], "OSSH");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    #[ignore = "live network test: requires WARP underlay via xcore-run.exe"]
    fn live_pure_rust_psiphon_sg_smoke() {
        let core_dir = PathBuf::from(r"D:\work\xhwarp\xehnext\dist\core");
        let base_config = resolve_client_config(&core_dir).expect("client.config");
        let data_dir = std::env::temp_dir().join(format!("xehn-psi-live-{}", std::process::id()));
        let upstream_port: u16 = std::env::var("XEHN_TEST_UPSTREAM_PORT")
            .ok()
            .and_then(|s| s.parse().ok())
            .expect("set XEHN_TEST_UPSTREAM_PORT");
        let socks_port = {
            let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            l.local_addr().unwrap().port()
        };
        let launch = PsiphonLaunch {
            exe_path: PathBuf::new(),
            data_dir: data_dir.clone(),
            base_config,
            upstream: format!("socks5://127.0.0.1:{upstream_port}"),
            socks_port,
            egress_region: std::env::var("XEHN_TEST_REGION").unwrap_or_else(|_| "SG".into()),
        };
        let mut proc = PsiphonProcess::start(&launch).expect("start pure-rust psiphon");
        proc.wait_ready(socks_port, Duration::from_secs(60), &mut |m| println!("{m}"))
            .expect("wait_ready");
        // Print socks port and hold for optional external curl benchmark.
        println!("PURE_RUST_PSIPHON_SOCKS=127.0.0.1:{socks_port}");
        let hold_s: u64 = std::env::var("XEHN_TEST_HOLD_SECS")
            .ok()
            .and_then(|s| s.parse().ok())
            .unwrap_or(5);
        std::thread::sleep(Duration::from_secs(hold_s));
        println!("ALIVE={}", proc.is_alive());
        proc.stop();
        let _ = std::fs::remove_dir_all(&data_dir);
    }
}

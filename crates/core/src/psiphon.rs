//! Psiphon exit (V1): the external `psiphon.exe` runs as a localhost SOCKS5
//! proxy whose own upstream is the WARP underlay rendered in mihomo. Mirrors
//! the Go client's `psiphon.go`: official `client.config` overlaid with the
//! runtime fields, JSON notice parsing on stdout/stderr for the SOCKS port and
//! `establishedTunnelsCount`, and a fixed SOCKS port chosen before mihomo's
//! config is rendered so the two sides can reference each other.

use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

/// TCP-only tunnel protocol set used when the base config does not carry one
/// (Go `psiphonV1Protocols`): QUIC/UDP protocols are the first blocked.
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

#[derive(Clone, Debug)]
pub struct PsiphonLaunch {
    pub exe_path: PathBuf,
    pub data_dir: PathBuf,
    pub base_config: PathBuf,
    /// `socks5://127.0.0.1:<underlay port>` — Psiphon's own server dials ride
    /// the WARP base rendered in the same mihomo config.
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

pub fn resolve_exe(core_dir: &Path) -> Option<PathBuf> {
    if let Ok(p) = std::env::var("PSIPHON_EXE") {
        let p = PathBuf::from(p);
        if p.is_file() {
            return Some(p);
        }
    }
    let p = core_dir.join("psiphon.exe");
    if p.is_file() { Some(p) } else { None }
}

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
    obj.insert("EmitDiagnosticNotices".into(), serde_json::json!(true));
    obj.insert(
        "EgressRegion".into(),
        serde_json::json!(l.egress_region.trim().to_ascii_uppercase()),
    );
    if !obj.contains_key("LimitTunnelProtocols") {
        obj.insert(
            "LimitTunnelProtocols".into(),
            serde_json::json!(PSIPHON_V1_PROTOCOLS),
        );
    }
    Ok(cfg)
}

#[derive(Default)]
struct NoticeState {
    tunnel_ready: bool,
    last_notice: String,
}

pub struct PsiphonProcess {
    child: Child,
    state: Arc<Mutex<NoticeState>>,
    log_path: PathBuf,
    /// Kill-on-close job so psiphon.exe never outlives the client (even when
    /// the shell is killed from Task Manager).
    _job: xehnext_sys::proc::Job,
}

impl PsiphonProcess {
    pub fn start(l: &PsiphonLaunch) -> Result<Self, String> {
        std::fs::create_dir_all(&l.data_dir)
            .map_err(|e| format!("创建 Psiphon 数据目录失败: {e}"))?;
        let cfg = build_config(l)?;
        let cfg_path = l.data_dir.join("psiphon-config.json");
        let raw = serde_json::to_vec_pretty(&cfg).map_err(|e| format!("编码 Psiphon 配置: {e}"))?;
        std::fs::write(&cfg_path, raw).map_err(|e| format!("写入 Psiphon 配置: {e}"))?;

        let mut cmd = Command::new(&l.exe_path);
        cmd.arg("-config")
            .arg(&cfg_path)
            .arg("-dataRootDirectory")
            .arg(&l.data_dir)
            .current_dir(&l.data_dir)
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            const CREATE_NO_WINDOW: u32 = 0x0800_0000;
            cmd.creation_flags(CREATE_NO_WINDOW);
        }
        let mut child = cmd
            .spawn()
            .map_err(|e| format!("启动 psiphon.exe 失败: {e}"))?;
        let job = match xehnext_sys::proc::Job::new() {
            Ok(j) => j,
            Err(e) => {
                let _ = child.kill();
                return Err(format!("创建 psiphon Job 失败: {e}"));
            }
        };
        if let Err(e) = job.assign(&child) {
            let _ = child.kill();
            return Err(format!("将 psiphon.exe 加入 Job 失败: {e}"));
        }
        let log_path = l.data_dir.join("psiphon.log");
        // Fresh log per launch: psiphon emits very chatty Info notices.
        let _ = std::fs::write(&log_path, b"");
        let state = Arc::new(Mutex::new(NoticeState::default()));
        if let Some(out) = child.stdout.take() {
            spawn_reader(out, state.clone(), log_path.clone());
        }
        if let Some(err) = child.stderr.take() {
            spawn_reader(err, state.clone(), log_path.clone());
        }
        Ok(Self {
            child,
            state,
            log_path,
            _job: job,
        })
    }

    pub fn pid(&self) -> u32 {
        self.child.id()
    }

    pub fn is_running(&mut self) -> bool {
        matches!(self.child.try_wait(), Ok(None))
    }

    /// Block until Psiphon reports an established tunnel AND its SOCKS port
    /// accepts connections. A listening SOCKS port alone is not proof: it
    /// accepts CONNECT and drops every request until a tunnel exists.
    pub fn wait_ready(
        &mut self,
        socks_port: u16,
        timeout: Duration,
        log: &mut dyn FnMut(&str),
    ) -> Result<(), String> {
        let deadline = Instant::now() + timeout;
        let mut last_log = Instant::now() - Duration::from_secs(10);
        loop {
            if let Ok(Some(status)) = self.child.try_wait() {
                return Err(format!("psiphon.exe 在隧道就绪前退出（{status}）"));
            }
            let (tunnel, notice) = {
                let g = self.state.lock().unwrap();
                (g.tunnel_ready, g.last_notice.clone())
            };
            let tcp_ok = std::net::TcpStream::connect_timeout(
                &std::net::SocketAddr::from(([127, 0, 0, 1], socks_port)),
                Duration::from_millis(400),
            )
            .is_ok();
            if tunnel && tcp_ok {
                log(&format!("psiphon: 隧道已建立（socks 127.0.0.1:{socks_port}）"));
                return Ok(());
            }
            if last_log.elapsed() >= Duration::from_secs(5) {
                last_log = Instant::now();
                let stage = if tunnel {
                    "等待本地 SOCKS 端口".to_string()
                } else if notice.is_empty() {
                    "正在连接 Psiphon 服务器…".to_string()
                } else {
                    format!("最新通知: {notice}")
                };
                log(&format!("psiphon: {stage}（日志 {}）", self.log_path.display()));
            }
            if Instant::now() >= deadline {
                return Err(format!(
                    "psiphon 在 {} 秒内未建立隧道（最后通知: {}）",
                    timeout.as_secs(),
                    if notice.is_empty() { "无" } else { notice.as_str() }
                ));
            }
            std::thread::sleep(Duration::from_millis(200));
        }
    }

    pub fn stop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn spawn_reader<R: std::io::Read + Send + 'static>(
    r: R,
    state: Arc<Mutex<NoticeState>>,
    log_path: PathBuf,
) {
    std::thread::spawn(move || {
        let reader = BufReader::new(r);
        for line in reader.lines() {
            let Ok(line) = line else { break };
            let line = line.trim();
            if line.is_empty() {
                continue;
            }
            if let Ok(mut f) = std::fs::OpenOptions::new()
                .create(true)
                .append(true)
                .open(&log_path)
            {
                let _ = writeln!(f, "{line}");
            }
            let Ok(v) = serde_json::from_str::<serde_json::Value>(line) else {
                continue;
            };
            let notice = v
                .get("noticeType")
                .and_then(|x| x.as_str())
                .unwrap_or("");
            let data = v.get("data").cloned().unwrap_or(serde_json::Value::Null);
            let mut g = state.lock().unwrap();
            if let Some(n) = data
                .get("establishedTunnelsCount")
                .and_then(|x| x.as_i64())
                && n > 0
            {
                g.tunnel_ready = true;
            }
            match notice {
                "Tunnels" => g.tunnel_ready = true,
                "ListeningSocksProxyPort" => {
                    g.last_notice = format!(
                        "ListeningSocksProxyPort {}",
                        data.get("port")
                            .and_then(|x| x.as_u64())
                            .unwrap_or(0)
                    );
                }
                "AvailableEgressRegions" => {
                    let n = data
                        .get("regions")
                        .and_then(|x| x.as_array())
                        .map(|a| a.len())
                        .unwrap_or(0);
                    g.last_notice = format!("可用地区 {n} 个");
                }
                _ => {}
            }
        }
    });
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
            exe_path: PathBuf::from("psiphon.exe"),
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
        assert!(cfg.get("UpstreamProxyUrl").is_none());
        assert!(cfg.get("MigrateDataStoreDirectory").is_none());
        assert_eq!(cfg["LimitTunnelProtocols"][0], "OSSH");
        let _ = std::fs::remove_dir_all(&dir);
    }
}

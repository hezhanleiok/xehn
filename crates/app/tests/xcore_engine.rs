//! X-Core engine integration: local Xray VLESS+WS server -> X-Core (in-process
//! mixed inbound) -> stub HTTP 204 target. Enabled with `XEHN_CORE=xcore`.
//!
//! Skips (prints a note and returns) when the local Xray binary or the Geo
//! databases under `core/testdata/geo` are not present.

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use xehnext_core::outbound::RetryPolicy;
use xehnext_core::{Engine, EngineConfig};
use xehnext_sys::proc::wait_port_free;

const UUID: &str = "b831381d-6324-4d53-ad4f-8cda48b30811";

fn unique(tag: &str) -> String {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    format!(
        "xcore-engine-{}-{}-{}",
        std::process::id(),
        tag,
        SEQ.fetch_add(1, Ordering::SeqCst)
    )
}

fn temp_dir(tag: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(unique(tag));
    std::fs::create_dir_all(&dir).expect("create temp dir");
    dir
}

fn free_port() -> u16 {
    let l = TcpListener::bind("127.0.0.1:0").expect("bind ephemeral");
    l.local_addr().unwrap().port()
}

struct XrayServer {
    child: Child,
    port: u16,
}

impl Drop for XrayServer {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

impl XrayServer {
    fn start(exe: &PathBuf, work: &PathBuf, access_log: &PathBuf) -> Option<Self> {
        let port = free_port();
        let cfg = serde_json::json!({
            "log": {
                "loglevel": "warning",
                "access": access_log.to_string_lossy()
            },
            "inbounds": [{
                "listen": "127.0.0.1",
                "port": port,
                "protocol": "vless",
                "settings": {
                    "clients": [{ "id": UUID }],
                    "decryption": "none"
                },
                "streamSettings": {
                    "network": "ws",
                    "wsSettings": { "path": "/ws" }
                }
            }],
            "outbounds": [{ "protocol": "freedom" }]
        });
        let cfg_path = work.join("xray-server.json");
        std::fs::write(&cfg_path, serde_json::to_string_pretty(&cfg).unwrap()).unwrap();
        let child = Command::new(exe)
            .arg("run")
            .arg("-c")
            .arg(&cfg_path)
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .ok()?;
        let deadline = Instant::now() + Duration::from_secs(8);
        while Instant::now() < deadline {
            if TcpStream::connect(("127.0.0.1", port)).is_ok() {
                return Some(Self { child, port });
            }
            std::thread::sleep(Duration::from_millis(100));
        }
        None
    }
}

struct StubHttp {
    port: u16,
}

impl StubHttp {
    fn start() -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").expect("bind stub");
        let port = listener.local_addr().unwrap().port();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(mut s) = stream else { continue };
                std::thread::spawn(move || {
                    let mut buf = [0u8; 2048];
                    let _ = s.read(&mut buf);
                    let _ = s.write_all(
                        b"HTTP/1.1 204 No Content\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                    );
                });
            }
        });
        Self { port }
    }
    fn url(&self) -> String {
        // `localhost` (not 127.0.0.1) so the request is not short-circuited by
        // the private-IP DIRECT rules in the rendered global-mode config.
        format!("http://localhost:{}/generate_204", self.port)
    }
}

#[test]
fn xcore_engine_connects_through_local_vless() {
    let xray = PathBuf::from(r"D:\soft\v2ray\v2ray\v2ray\bin\Xray\xray.exe");
    let geo = PathBuf::from(r"D:\work\xhwarp\xcore\testdata\geo");
    let core_dir = PathBuf::from(r"D:\work\xhwarp\xehnext\dist\core");
    if !xray.is_file() || !geo.join("geoip.dat").is_file() || !geo.join("geosite.dat").is_file() {
        eprintln!("skip: local xray.exe or xcore Geo files missing");
        return;
    }
    let work = temp_dir("vless");
    let access_log = work.join("xray-access.log");
    let Some(server) = XrayServer::start(&xray, &work, &access_log) else {
        eprintln!("skip: xray server failed to start");
        return;
    };
    let stub = StubHttp::start();
    let mixed = free_port();
    let api = free_port();

    let sub_path = work.join("sub.yaml");
    let yaml = format!(
        "proxies:\n  - name: \"Local VLESS\"\n    type: vless\n    server: 127.0.0.1\n    port: {}\n    uuid: {UUID}\n    network: ws\n    ws-opts:\n      path: /ws\n",
        server.port
    );
    std::fs::write(&sub_path, yaml).unwrap();

    // SAFETY: this test binary runs one scenario in one test.
    unsafe {
        std::env::set_var("XEHN_SUB_FILE", &sub_path);
        std::env::set_var("XEHN_PROXY_MODE", "global");
        std::env::set_var("XEHN_CORE", "xcore");
        std::env::set_var("XEHN_CORE_FALLBACK", "0");
        std::env::set_var("XEHN_XCORE_GEO_DIR", &geo);
        std::env::set_var("XEHN_SETTINGS_PATH", work.join("settings.json"));
    }

    let cfg = EngineConfig {
        mixed_port: mixed,
        api_port: api,
        probe_url: stub.url(),
        gogc: None,
        gomemlimit: None,
        core_dir: Some(core_dir),
        work_dir: work.clone(),
        retry: RetryPolicy {
            attempts: 2,
            per_attempt: Duration::from_secs(12),
        },
        warp_mode: false,
        warp_proto: xehnext_core::warpconf::WarpProto::Wg,
        psiphon: false,
        psiphon_region: String::new(),
        openvpn: false,
        openvpn_node: String::new(),
        openvpn_region: String::new(),
    };
    let mut engine = Engine::new(cfg);
    assert!(engine.config_error.is_none(), "{:?}", engine.config_error);
    assert_eq!(
        engine.subscription.as_ref().map(|s| s.node_count),
        Some(1),
        "subscription node must be loaded"
    );

    let lines: std::sync::Arc<std::sync::Mutex<Vec<String>>> =
        std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
    let lines_sink = lines.clone();
    let mut log = |s: &str| {
        eprintln!("[xcore-engine] {s}");
        lines_sink.lock().unwrap().push(s.to_string());
    };
    let report = engine.connect(&mut log).expect("xcore connect");
    assert_eq!(report.to.as_str(), "mihomo");
    assert!(report.latency_ms > 0);
    assert!(
        lines
            .lock()
            .unwrap()
            .iter()
            .any(|l| l.contains("xcore: listening")),
        "expected xcore start log, got: {:?}",
        lines.lock().unwrap()
    );

    // The request must have gone through the local Xray server, proving the
    // traffic actually used the VLESS node rather than a direct path.
    let mut proxied = false;
    for _ in 0..20 {
        if let Ok(text) = std::fs::read_to_string(&access_log)
            && text.contains("accepted tcp:localhost:")
        {
            proxied = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    assert!(proxied, "xray access log did not record the probe request");

    engine.manager.disconnect(&mut log);
    assert!(
        wait_port_free(mixed, Duration::from_secs(3)),
        "xcore mixed port must be released on disconnect"
    );

    // SAFETY: cleanup for the single-threaded test process.
    unsafe {
        std::env::remove_var("XEHN_SUB_FILE");
        std::env::remove_var("XEHN_PROXY_MODE");
        std::env::remove_var("XEHN_CORE");
        std::env::remove_var("XEHN_CORE_FALLBACK");
        std::env::remove_var("XEHN_XCORE_GEO_DIR");
        std::env::remove_var("XEHN_SETTINGS_PATH");
    }
    drop(server);
}

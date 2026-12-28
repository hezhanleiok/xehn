//! X-Core native WARP in the full Engine: XEHN_CORE=xcore + XEHN_WARP=1 runs
//! the WARP WireGuard / MASQUE config on the in-process X-Core engine.

use std::net::TcpListener;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use xehnext_core::outbound::RetryPolicy;
use xehnext_core::{Engine, EngineConfig};
use xehnext_sys::proc::wait_port_free;

fn unique(tag: &str) -> String {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    format!(
        "xcore-warp-{}-{}-{}",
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

#[test]
fn xcore_engine_runs_warp_native() {
    let geo = PathBuf::from(r"D:\work\xhwarp\xcore\testdata\geo");
    let core_dir = PathBuf::from(r"D:\work\xhwarp\xehnext\dist\core");
    if !geo.join("geoip.dat").is_file() || !core_dir.join("wintun.dll").is_file() {
        eprintln!("skip: xcore geo files or core dir missing");
        return;
    }
    for (proto_env, proto) in [
        ("wg", xehnext_core::warpconf::WarpProto::Wg),
        ("awg", xehnext_core::warpconf::WarpProto::Awg),
    ] {
        let work = temp_dir(proto_env);
        // SAFETY: single scenario per iteration in this test process.
        unsafe {
            std::env::remove_var("XEHN_SUB_FILE");
            std::env::set_var("XEHN_CORE", "xcore");
            std::env::set_var("XEHN_CORE_FALLBACK", "0");
            std::env::set_var("XEHN_WARP", "1");
            std::env::set_var("XEHN_WARP_PROTO", proto_env);
            std::env::set_var("XEHN_XCORE_GEO_DIR", &geo);
            std::env::set_var("XEHN_SETTINGS_PATH", work.join("settings.json"));
        }
        let mixed = free_port();
        let api = free_port();
        let cfg = EngineConfig {
            mixed_port: mixed,
            api_port: api,
            probe_url: "http://www.gstatic.com/generate_204".into(),
            gogc: None,
            gomemlimit: None,
            core_dir: Some(core_dir.clone()),
            work_dir: work.clone(),
            retry: RetryPolicy {
                attempts: 2,
                per_attempt: Duration::from_secs(15),
            },
            warp_mode: true,
            warp_proto: proto,
            psiphon: false,
            psiphon_region: String::new(),
            openvpn: false,
            openvpn_node: String::new(),
            openvpn_region: String::new(),
        };
        let mut engine = Engine::new(cfg);
        assert!(engine.config_error.is_none(), "{:?}", engine.config_error);
        let lines: std::sync::Arc<std::sync::Mutex<Vec<String>>> =
            std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
        let sink = lines.clone();
        let mut log = |s: &str| {
            eprintln!("[xcore-warp-engine:{proto_env}] {s}");
            sink.lock().unwrap().push(s.to_string());
        };
        let report = engine.connect(&mut log).unwrap_or_else(|e| {
            panic!(
                "xcore native WARP {proto_env} connect failed: {e}\nlog: {:?}",
                lines.lock().unwrap()
            )
        });
        assert_eq!(report.to.as_str(), "mihomo");
        assert!(report.latency_ms > 0);
        let got = lines.lock().unwrap();
        assert!(
            got.iter().any(|l| l.contains("xcore: listening")),
            "expected xcore listening log, got: {got:?}"
        );
        drop(got);
        engine.manager.disconnect(&mut log);
        assert!(wait_port_free(mixed, Duration::from_secs(3)));
    }
    // SAFETY: cleanup for the single-threaded test process.
    unsafe {
        std::env::remove_var("XEHN_CORE");
        std::env::remove_var("XEHN_CORE_FALLBACK");
        std::env::remove_var("XEHN_WARP");
        std::env::remove_var("XEHN_WARP_PROTO");
        std::env::remove_var("XEHN_XCORE_GEO_DIR");
        std::env::remove_var("XEHN_SETTINGS_PATH");
    }
}

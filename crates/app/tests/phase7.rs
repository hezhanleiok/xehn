//! Phase 7: WARP-mode mihomo configs (WireGuard / AmneziaWG / MASQUE) must
//! parse cleanly in the bundled mihomo (`-t` config validation).

use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

use xehnext_core::paths;
use xehnext_core::warpconf::{WarpProto, load_account, render_warp_config};

fn temp_dir(tag: &str) -> PathBuf {
    let d = std::env::temp_dir().join(format!("phase7-{}-{tag}", std::process::id()));
    std::fs::create_dir_all(&d).expect("temp dir");
    d
}

#[test]
fn warp_protocol_configs_pass_mihomo_validation() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir (mihomo.exe)");
        return;
    };
    let mihomo = core_dir.join("mihomo.exe");
    if !mihomo.is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let work = temp_dir("configs");
    // Self-contained dummy device (the client ships no account).
    let account_path = work.join("dummy-account.json");
    std::fs::write(
        &account_path,
        serde_json::json!({
            "id": "test", "token": "test",
            "private_key": "AM6HG4cqmLrxPqDnFrcNsvx70FzTm9NB/qCOFZr9aVw=",
            "peer_public_key": "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=",
            "ipv4": "172.16.0.2",
            "ipv6": "2606:4700:110:8d55:b8ea:2874:fd66:5d2d",
            "masque": {
                "private_key": "MHcCAQEEIOm5d89JIHVCO9T+eepS0vDlpwTVd1n0EfCEhglSQJWOoAoGCCqGSM49AwEHoUQDQgAEBg/rAOHkqdiOU9v1WjLQO6ICHR3FQjyAaPi1thta8LesLcRvSNDjlv56VIgZFs1A8CmkS9Y4TguKr4yS+J0znQ==",
                "peer_public_key": "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEIaU7MToJm9NKp8YfGxR6r+/h4mcG\n7SxI8tsW8OR1A5tv/zCzVbCRRh2t87/kxnP6lAy0lkr7qYwu+ox+k3dr6w==\n-----END PUBLIC KEY-----\n",
                "ipv4": "172.16.0.2",
                "ipv6": "2606:4700:110:8aba:a7b4:337f:a599:2915"
            }
        }).to_string(),
    )
    .unwrap();
    let acct = load_account(&account_path).expect("load dummy WARP account");
    for proto in [WarpProto::Wg, WarpProto::Awg, WarpProto::Masque] {
        let yaml = render_warp_config(&acct, proto, "", "v4", 1280, 17890, 19090)
            .unwrap_or_else(|e| panic!("render {proto:?}: {e}"));
        assert!(yaml.contains("  - MATCH,WARP"), "{proto:?}");
        let file = work.join(format!("warp-{:?}.yaml", proto));
        std::fs::write(&file, &yaml).unwrap();
        let mut cmd = Command::new(&mihomo);
        cmd.args(["-t", "-d"]).arg(&work).arg("-f").arg(&file);
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            cmd.creation_flags(0x0800_0000);
        }
        // mihomo -t may try geodata downloads if a rule references geo; WARP
        // configs use only plain rules, so a bounded wait is enough.
        let started = Instant::now();
        let out = cmd.output().expect("run mihomo -t");
        assert!(
            out.status.success(),
            "{proto:?} config rejected by mihomo -t ({:?}):\n{}\n{}",
            started.elapsed(),
            String::from_utf8_lossy(&out.stdout),
            String::from_utf8_lossy(&out.stderr)
        );
    }
    let _ = Duration::from_secs(1);
    let _ = std::fs::remove_dir_all(&work);
}

#[test]
fn warp_failure_falls_back_to_legacy_exit() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir (mihomo.exe)");
        return;
    };
    if !core_dir.join("mihomo.exe").is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let mixed = {
        let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap().port()
    };
    let api = {
        let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap().port()
    };
    let work = temp_dir("fallback");
    // A self-contained dummy account: the client ships no account, and tests
    // must never hit the real registration API.
    let account_path = work.join("test-account.json");
    std::fs::write(
        &account_path,
        r#"{"id":"test","token":"test","private_key":"AM6HG4cqmLrxPqDnFrcNsvx70FzTm9NB/qCOFZr9aVw=","peer_public_key":"bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=","ipv4":"172.16.0.2","ipv6":"2606:4700:110:8d55:b8ea:2874:fd66:5d2d"}"#,
    )
    .unwrap();
    // A dead WARP endpoint makes the warp exit fail its health probe; the
    // fallback switch must then bring up the legacy (direct) exit.
    // SAFETY: test reads these env vars only inside Engine::new in this thread.
    unsafe {
        std::env::set_var("XEHN_WARP", "1");
        std::env::set_var("XEHN_WARP_FALLBACK", "1");
        std::env::set_var("XEHN_WARP_PROTO", "wg");
        std::env::set_var("XEHN_WARP_ENDPOINT", "127.0.0.1:1");
        std::env::set_var("XEHN_WARP_ACCOUNT", &account_path);
    }
    // SAFETY: same single-threaded test scope.
    unsafe {
        std::env::remove_var("XEHN_SUB_FILE");
    }
    let cfg = xehnext_core::EngineConfig {
        mixed_port: mixed,
        api_port: api,
        probe_url: "http://example.com/".into(),
        gogc: None,
        gomemlimit: Some("64MiB".into()),
        core_dir: Some(core_dir),
        work_dir: work.clone(),
        retry: xehnext_core::RetryPolicy {
            attempts: 1,
            per_attempt: std::time::Duration::from_secs(5),
        },
        warp_mode: false,
        warp_proto: xehnext_core::warpconf::WarpProto::Wg,
        psiphon: false,
        psiphon_region: String::new(),
        openvpn: false,
        openvpn_node: String::new(),
        openvpn_region: String::new(),
    };
    let mut engine = xehnext_core::Engine::new(cfg);
    let warp_active = engine.warp_active;
    let fallback = engine.warp_fallback;
    let mut lines: Vec<String> = Vec::new();
    let report = engine.connect(&mut |l| lines.push(l.to_string()));
    // SAFETY: cleanup for the single-threaded test.
    unsafe {
        std::env::remove_var("XEHN_WARP");
        std::env::remove_var("XEHN_WARP_FALLBACK");
        std::env::remove_var("XEHN_WARP_PROTO");
        std::env::remove_var("XEHN_WARP_ENDPOINT");
        std::env::remove_var("XEHN_WARP_ACCOUNT");
    }
    let ok = match &report {
        Ok(r) => r.to == xehnext_core::ExitKind::Mihomo,
        Err(_) => false,
    };
    if report.is_ok() {
        engine.disconnect(&mut |_| {});
    }
    assert!(warp_active && fallback, "warp should be active with fallback");
    assert!(
        ok,
        "expected fallback to mihomo, got {report:?}\nlog: {}",
        lines.join(" | ")
    );
    assert!(lines.iter().any(|l| l.contains("回退到旧出口")), "{lines:?}");
    let _ = std::fs::remove_dir_all(&work);
}

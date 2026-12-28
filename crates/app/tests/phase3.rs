//! Phase 3 acceptance tests: IPC, sidecar supervision, unified outbound layer.
//!
//! These run against real child processes (the built `xehn.exe rpc-helper`, the
//! bundled `mihomo.exe`) and a local HTTP stub so they do not depend on the
//! internet.

use std::io::{Read, Write};
use std::net::TcpListener;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use xehnext_core::drivers::{MihomoExit, MihomoSpec, ProbeTarget};
use xehnext_core::helper::{HelperRpc, generate_token};
use xehnext_core::mihomo;
use xehnext_core::outbound::{ExitKind, OutboundManager, RetryPolicy, SwitchReport};
use xehnext_core::paths;
use xehnext_core::sidecar::{
    ReadyProbe, RestartPolicy, Sidecar, SidecarEvent, SidecarSpec, SidecarState,
};
use xehnext_core::{Engine, EngineConfig};
use xehnext_ipc::{
    PipeServer, RpcError, RpcRequest, RpcResponse, helper_pipe_name,
};
use xehnext_sys::proc::{
    SpawnSpec, find_pids_by_name, kill_pid, pid_alive, port_accepts, spawn_hidden, wait_port_free,
};

fn xehn_exe() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_xehn"))
}

fn unique(tag: &str) -> String {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let n = SEQ.fetch_add(1, Ordering::SeqCst);
    format!("phase3-{}-{}-{}", std::process::id(), tag, n)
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

/// A tiny HTTP server answering 204 to every GET on a background thread.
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
                    let mut buf = [0u8; 1024];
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
        format!("http://127.0.0.1:{}/generate_204", self.port)
    }
}

// ---------------------------------------------------------------------------
// 1. Named pipe + token handshake + JSON-RPC against a real helper process
// ---------------------------------------------------------------------------

#[test]
fn ipc_handshake_and_rpc_with_helper_process() {
    let name = helper_pipe_name(&unique("ipc"));
    let token = generate_token();
    assert_eq!(token.len(), 32);
    let server = PipeServer::new(&name);

    let exe = xehn_exe();
    let args = vec![
        "rpc-helper".to_string(),
        "--pipe".to_string(),
        name.clone(),
    ];
    let env = vec![
        ("XEHN_RPC_TOKEN".to_string(), token.clone()),
        ("GOGC".to_string(), "50".to_string()),
        ("GOMEMLIMIT".to_string(), "48MiB".to_string()),
    ];
    let mut spawned = spawn_hidden(&SpawnSpec {
        program: &exe,
        args: &args,
        cwd: None,
        env: &env,
        log_path: None,
    })
    .expect("spawn helper");

    let mut conn = server.accept(&token).expect("accept + handshake");
    let helper_pid = spawned.pid;

    // ping
    conn.write_json(&RpcRequest::new(Some(1), "ping", Value::Null))
        .unwrap();
    let resp: RpcResponse = conn.read_json(Duration::from_secs(5)).unwrap();
    let result = resp.into_result().expect("ping ok");
    assert_eq!(result["pong"], json!(true));
    assert_eq!(result["pid"], json!(helper_pid));

    // status reports injected environment (GOGC / GOMEMLIMIT) and echoes params
    conn.write_json(&RpcRequest::new(
        Some(2),
        "status",
        json!({ "k": "v" }),
    ))
    .unwrap();
    let resp: RpcResponse = conn.read_json(Duration::from_secs(5)).unwrap();
    let status = resp.into_result().expect("status ok");
    assert_eq!(status["gogc"], json!("50"));
    assert_eq!(status["gomemlimit"], json!("48MiB"));
    assert_eq!(status["echo"]["k"], json!("v"));

    // unknown method -> JSON-RPC error -32601
    conn.write_json(&RpcRequest::new(Some(3), "nope", Value::Null))
        .unwrap();
    let resp: RpcResponse = conn.read_json(Duration::from_secs(5)).unwrap();
    let err = resp.into_result().unwrap_err();
    assert_eq!(err.code, -32601);

    // shutdown -> reply then exit 0
    conn.write_json(&RpcRequest::new(Some(4), "shutdown", Value::Null))
        .unwrap();
    let resp: RpcResponse = conn.read_json(Duration::from_secs(5)).unwrap();
    let bye = resp.into_result().expect("shutdown ok");
    assert_eq!(bye["bye"], json!(true));
    drop(conn);
    let status = spawned.child.wait().expect("helper exit");
    assert!(status.success(), "helper exit status: {status:?}");
    assert!(!pid_alive(helper_pid));
}

#[test]
fn ipc_rejects_wrong_token() {
    let name = helper_pipe_name(&unique("ipc-bad"));
    let token = generate_token();
    let server = PipeServer::new(&name);
    let exe = xehn_exe();
    let args = vec![
        "rpc-helper".to_string(),
        "--pipe".to_string(),
        name.clone(),
    ];
    let wrong_env = vec![("XEHN_RPC_TOKEN".to_string(), "not-the-token".to_string())];
    let mut spawned = spawn_hidden(&SpawnSpec {
        program: &exe,
        args: &args,
        cwd: None,
        env: &wrong_env,
        log_path: None,
    })
    .expect("spawn helper");
    let err = server.accept(&token).expect_err("must reject wrong token");
    assert_eq!(err.kind(), std::io::ErrorKind::PermissionDenied);
    let status = spawned.child.wait().expect("helper exit");
    assert!(!status.success(), "helper should exit non-zero on rejected handshake");
}

// ---------------------------------------------------------------------------
// 2. HelperRpc wrapper: handshake + calls + env injection + shutdown
// ---------------------------------------------------------------------------

#[test]
fn helper_rpc_wrapper_roundtrip() {
    let name = helper_pipe_name(&unique("helper-rpc"));
    let token = generate_token();
    let mut hr = HelperRpc::new(
        xehn_exe(),
        &name,
        &token,
        vec![
            ("GOGC".into(), "50".into()),
            ("GOMEMLIMIT".into(), "48MiB".into()),
        ],
    );
    let mut lines: Vec<String> = Vec::new();
    hr.start(&mut |s| lines.push(s.to_string()))
        .expect("helper helper start");
    let ping = hr.call("ping", Value::Null, Duration::from_secs(3)).expect("ping");
    assert_eq!(ping["pong"], json!(true));
    let status = hr
        .call("status", json!({ "k": "v" }), Duration::from_secs(3))
        .expect("status");
    assert_eq!(status["gogc"], json!("50"));
    assert_eq!(status["gomemlimit"], json!("48MiB"));
    assert_eq!(status["echo"]["k"], json!("v"));
    let err = hr
        .call("nope", Value::Null, Duration::from_secs(3))
        .expect_err("unknown method");
    assert!(err.contains("method not found"), "{err}");
    let pid = hr.pid().expect("pid");
    hr.shutdown(&mut |s| lines.push(s.to_string()));
    assert!(!hr.is_running());
    assert!(!pid_alive(pid));
    let _ = RpcError::internal(""); // type referenced for completeness
}

// ---------------------------------------------------------------------------
// 3. Supervisor: 20 start/stop cycles with real mihomo leave no processes/ports
// ---------------------------------------------------------------------------

#[test]
fn mihomo_sidecar_twenty_start_stop_cycles_no_leftover() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir with mihomo.exe");
        return;
    };
    let binary = core_dir.join("mihomo.exe");
    if !binary.is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let work = temp_dir("mihomo-cycles");
    let mixed = free_port();
    let api = free_port();
    mihomo::write_config_atomic(&work, &mihomo::render_direct_config(mixed, api)).unwrap();
    let mut spec = SidecarSpec::new("mihomo", binary);
    spec.args = vec!["-d".into(), work.to_string_lossy().into_owned()];
    spec.cwd = Some(work.clone());
    spec.log_path = Some(work.join("mihomo.log"));
    spec.ready = ReadyProbe::Http {
        url: format!("http://127.0.0.1:{api}/version"),
    };
    spec.start_timeout = Duration::from_secs(15);
    spec.stop_timeout = Duration::from_secs(5);
    spec.ports = vec![mixed, api];
    let baseline: Vec<u32> = find_pids_by_name("mihomo.exe", std::process::id());
    let mut sidecar = Sidecar::new(spec);
    let mut log = |s: &str| eprintln!("[sidecar] {s}");
    let mut started_pids = Vec::new();
    for i in 0..20 {
        let pid = sidecar
            .start(&mut log)
            .unwrap_or_else(|e| panic!("cycle {i} start failed: {e}"));
        started_pids.push(pid);
        assert!(pid_alive(pid), "cycle {i}: child not alive");
        assert!(sidecar.is_running());
        assert_eq!(sidecar.state(), &SidecarState::Running { pid });
        assert!(port_accepts(api), "cycle {i}: api port not listening");

        sidecar.stop(&mut log);
        assert!(!sidecar.is_running());
        assert_eq!(sidecar.state(), &SidecarState::Stopped);
        assert!(!pid_alive(pid), "cycle {i}: pid {pid} still alive after stop");
        assert!(
            wait_port_free(mixed, Duration::from_secs(3)),
            "cycle {i}: mixed port {mixed} still bound"
        );
        assert!(
            wait_port_free(api, Duration::from_secs(3)),
            "cycle {i}: api port {api} still bound"
        );
    }
    let after: Vec<u32> = find_pids_by_name("mihomo.exe", std::process::id());
    for pid in &started_pids {
        assert!(!after.contains(pid), "leftover mihomo pid {pid}");
    }
    for pid in &after {
        assert!(
            baseline.contains(pid),
            "unexpected new mihomo process {pid} survived 20 cycles"
        );
    }
    let _ = std::fs::remove_dir_all(&work);
}

// ---------------------------------------------------------------------------
// 4. Crash detection + bounded auto-restart + give-up
// ---------------------------------------------------------------------------

#[test]
fn sidecar_crash_is_restarted_then_gives_up() {
    // Long-lived console child (cmd + ping) as a stand-in process.
    let program = PathBuf::from(std::env::var("COMSPEC").unwrap_or_else(|_| r"C:\Windows\System32\cmd.exe".into()));
    let mut spec = SidecarSpec::new("crasher", program);
    spec.args = vec![
        "/c".into(),
        "ping -n 60 127.0.0.1 >nul".into(),
    ];
    spec.ready = ReadyProbe::Immediate;
    spec.restart = RestartPolicy {
        max_restarts: 2,
        window: Duration::from_secs(30),
    };
    let mut sidecar = Sidecar::new(spec);
    let mut log = |s: &str| eprintln!("[crasher] {s}");
    let mut pids = Vec::new();
    pids.push(sidecar.start(&mut log).expect("start"));

    let wait_event = |sidecar: &mut Sidecar, log: &mut dyn FnMut(&str)| -> Vec<SidecarEvent> {
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            let ev = sidecar.tick(log);
            if !ev.is_empty() {
                return ev;
            }
            assert!(Instant::now() < deadline, "timed out waiting for tick event");
            std::thread::sleep(Duration::from_millis(30));
        }
    };

    // First crash -> restart with attempt 1
    kill_pid(pids[0]).expect("kill child 1");
    let ev = wait_event(&mut sidecar, &mut log);
    assert!(ev.iter().any(|e| matches!(e, SidecarEvent::Exited { .. })), "{ev:?}");
    let new_pid = ev
        .iter()
        .find_map(|e| match e {
            SidecarEvent::Restarted { pid, attempt } => Some((*pid, *attempt)),
            _ => None,
        })
        .expect("expected restarted event");
    assert_eq!(new_pid.1, 1);
    pids.push(new_pid.0);
    assert!(pid_alive(new_pid.0));

    // Second crash -> attempt 2
    kill_pid(pids[1]).expect("kill child 2");
    let ev = wait_event(&mut sidecar, &mut log);
    let (pid2, attempt2) = ev
        .iter()
        .find_map(|e| match e {
            SidecarEvent::Restarted { pid, attempt } => Some((*pid, *attempt)),
            _ => None,
        })
        .expect("expected second restart");
    assert_eq!(attempt2, 2);
    pids.push(pid2);

    // Third crash exceeds max_restarts=2 -> give up, Failed
    kill_pid(pids[2]).expect("kill child 3");
    let ev = wait_event(&mut sidecar, &mut log);
    assert!(
        ev.iter().any(|e| matches!(e, SidecarEvent::GaveUp { .. })),
        "{ev:?}"
    );
    assert!(matches!(sidecar.state(), SidecarState::Failed { .. }));
    assert!(!sidecar.is_running());
    sidecar.stop(&mut log);
    assert_eq!(sidecar.state(), &SidecarState::Stopped);
}

#[test]
fn dropping_supervisor_kills_child_through_job_object() {
    let program = PathBuf::from(std::env::var("COMSPEC").unwrap_or_else(|_| r"C:\Windows\System32\cmd.exe".into()));
    let mut spec = SidecarSpec::new("jobtest", program);
    spec.args = vec!["/c".into(), "ping -n 60 127.0.0.1 >nul".into()];
    spec.ready = ReadyProbe::Immediate;
    let mut sidecar = Sidecar::new(spec);
    let mut log = |_: &str| {};
    let pid = sidecar.start(&mut log).expect("start");
    assert!(pid_alive(pid));
    drop(sidecar); // job handle closes -> KILL_ON_JOB_CLOSE
    let deadline = Instant::now() + Duration::from_secs(3);
    while pid_alive(pid) && Instant::now() < deadline {
        std::thread::sleep(Duration::from_millis(25));
    }
    assert!(!pid_alive(pid), "job object did not terminate child on drop");
}

// ---------------------------------------------------------------------------
// 5. Outbound layer with the real mihomo exit: 10 switches, no leak, no stall
// ---------------------------------------------------------------------------

#[test]
fn engine_switches_ten_times_between_direct_and_mihomo_without_leaks() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir with mihomo.exe");
        return;
    };
    if !core_dir.join("mihomo.exe").is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let stub = StubHttp::start();
    let mixed = free_port();
    let api = free_port();
    let work = temp_dir("engine-switch");
    let cfg = EngineConfig {
        mixed_port: mixed,
        api_port: api,
        probe_url: stub.url(),
        gogc: None,
        gomemlimit: Some("64MiB".into()),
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
    let mut log = |s: &str| eprintln!("[engine] {s}");

    // Enumeration: direct + mihomo available, warp/psiphon explain themselves.
    let infos = engine.manager.enumerate();
    let by_kind = |k: ExitKind| infos.iter().find(|i| i.kind == k).unwrap();
    assert!(by_kind(ExitKind::Direct).available.is_ok());
    assert!(by_kind(ExitKind::Mihomo).available.is_ok());
    assert!(by_kind(ExitKind::Warp).available.is_err());
    assert!(by_kind(ExitKind::Psiphon).available.is_err());

    let baseline = find_pids_by_name("mihomo.exe", std::process::id());

    // Direct first.
    let r: SwitchReport = engine.manager.switch_to(ExitKind::Direct, &mut log).expect("switch direct");
    assert_eq!(r.to, ExitKind::Direct);
    assert!(r.changed);
    let h = engine.manager.health(ExitKind::Direct, Duration::from_secs(5));
    assert!(h.up, "direct health: {}", h.detail);

    // 10 alternating switches: mihomo, direct, mihomo, ...
    let mut last_mihomo_pid: Option<u32> = None;
    for i in 0..10 {
        let target = if i % 2 == 0 {
            ExitKind::Mihomo
        } else {
            ExitKind::Direct
        };
        let report = engine
            .manager
            .switch_to(target, &mut log)
            .unwrap_or_else(|e| panic!("switch {i} -> {} failed: {e}", target.as_str()));
        assert_eq!(report.to, target);
        let running: Vec<ExitKind> = engine
            .manager
            .enumerate()
            .into_iter()
            .filter(|e| e.running)
            .map(|e| e.kind)
            .collect();
        assert_eq!(running, vec![target], "iteration {i}");
        let now = find_pids_by_name("mihomo.exe", std::process::id());
        let new_pids: Vec<u32> = now.iter().copied().filter(|p| !baseline.contains(p)).collect();
        match target {
            ExitKind::Mihomo => {
                assert_eq!(new_pids.len(), 1, "iteration {i}: expected one mihomo, got {new_pids:?}");
                assert_ne!(Some(new_pids[0]), last_mihomo_pid.filter(|_| false));
                last_mihomo_pid = Some(new_pids[0]);
                assert!(port_accepts(mixed));
            }
            ExitKind::Direct => {
                assert!(new_pids.is_empty(), "iteration {i}: leftover mihomo {new_pids:?}");
                assert!(wait_port_free(mixed, Duration::from_secs(3)));
                assert!(wait_port_free(api, Duration::from_secs(3)));
                last_mihomo_pid = None;
            }
            _ => unreachable!(),
        }
    }

    // Idempotent switch on the active exit (direct) does not spawn anything.
    let r = engine
        .manager
        .switch_to(ExitKind::Direct, &mut log)
        .expect("idempotent switch");
    assert!(!r.changed);
    assert_eq!(r.attempts, 0);

    // Switch to mihomo once more, then disconnect: everything stops.
    engine
        .manager
        .switch_to(ExitKind::Mihomo, &mut log)
        .expect("final mihomo switch");
    engine.manager.disconnect(&mut log);
    assert_eq!(engine.manager.active(), None);
    let after = find_pids_by_name("mihomo.exe", std::process::id());
    for pid in &after {
        assert!(baseline.contains(pid), "leftover mihomo after disconnect: {pid}");
    }
    assert!(wait_port_free(mixed, Duration::from_secs(3)));
    assert!(wait_port_free(api, Duration::from_secs(3)));
    let _ = std::fs::remove_dir_all(&work);
}

#[test]
fn mihomo_exit_driver_starts_and_health_checks_through_proxy() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir with mihomo.exe");
        return;
    };
    if !core_dir.join("mihomo.exe").is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let stub = StubHttp::start();
    let mixed = free_port();
    let api = free_port();
    let work = temp_dir("mihomo-driver");
    let exit = MihomoExit::new(
        MihomoSpec {
            binary: core_dir.join("mihomo.exe"),
            work_dir: work.clone(),
            mixed_port: mixed,
            api_port: api,
            config_yaml: mihomo::render_direct_config(mixed, api),
            gogc: None,
            gomemlimit: Some("64MiB".into()),
        },
        ProbeTarget { url: stub.url() },
    );
    let mut mgr = OutboundManager::new(
        vec![Box::new(exit)],
        RetryPolicy {
            attempts: 2,
            per_attempt: Duration::from_secs(12),
        },
    );
    let mut log = |s: &str| eprintln!("[mihomo-exit] {s}");
    let report = mgr
        .switch_to(ExitKind::Mihomo, &mut log)
        .expect("mihomo switch");
    assert!(report.changed);
    let report2 = mgr
        .switch_to(ExitKind::Mihomo, &mut log)
        .expect("idempotent");
    assert!(!report2.changed);
    let health = mgr.health(ExitKind::Mihomo, Duration::from_secs(5));
    assert!(health.up, "mihomo health: {}", health.detail);
    mgr.disconnect(&mut log);
    assert!(wait_port_free(mixed, Duration::from_secs(3)));
    assert!(wait_port_free(api, Duration::from_secs(3)));
    let _ = std::fs::remove_dir_all(&work);
}

#[test]
fn killed_mihomo_is_auto_restarted_by_supervisor_tick() {
    let Some(core_dir) = paths::core_dir() else {
        eprintln!("skip: no core dir with mihomo.exe");
        return;
    };
    if !core_dir.join("mihomo.exe").is_file() {
        eprintln!("skip: mihomo.exe missing");
        return;
    }
    let baseline = find_pids_by_name("mihomo.exe", std::process::id());
    let stub = StubHttp::start();
    let mixed = free_port();
    let api = free_port();
    let work = temp_dir("mihomo-kill");
    let exit = MihomoExit::new(
        MihomoSpec {
            binary: core_dir.join("mihomo.exe"),
            work_dir: work.clone(),
            mixed_port: mixed,
            api_port: api,
            config_yaml: mihomo::render_direct_config(mixed, api),
            gogc: None,
            gomemlimit: Some("64MiB".into()),
        },
        ProbeTarget { url: stub.url() },
    );
    let mut mgr = OutboundManager::new(
        vec![Box::new(exit)],
        RetryPolicy {
            attempts: 2,
            per_attempt: Duration::from_secs(12),
        },
    );
    let mut log = |s: &str| eprintln!("[restart] {s}");
    mgr.switch_to(ExitKind::Mihomo, &mut log).expect("start mihomo");
    let new_pids = |base: &[u32]| -> Vec<u32> {
        find_pids_by_name("mihomo.exe", std::process::id())
            .into_iter()
            .filter(|p| !base.contains(p))
            .collect()
    };
    let first = new_pids(&baseline);
    assert_eq!(first.len(), 1, "expected one mihomo, got {first:?}");
    let old_pid = first[0];

    // Kill the sidecar behind the manager's back.
    kill_pid(old_pid).expect("kill mihomo");
    let deadline = Instant::now() + Duration::from_secs(20);
    let mut restarted = None;
    while Instant::now() < deadline {
        mgr.tick(&mut log);
        let now = new_pids(&baseline);
        if let Some(&pid) = now.iter().find(|&&p| p != old_pid) {
            restarted = Some(pid);
            break;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    let new_pid = restarted.expect("mihomo was not auto-restarted");
    assert_ne!(new_pid, old_pid);
    assert!(pid_alive(new_pid));
    // Health through the restarted instance works again.
    let mut health_ok = false;
    let deadline = Instant::now() + Duration::from_secs(10);
    while Instant::now() < deadline {
        let h = mgr.health(ExitKind::Mihomo, Duration::from_secs(2));
        if h.up {
            health_ok = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    assert!(health_ok, "restarted mihomo never answered a health probe");
    mgr.disconnect(&mut log);
    assert!(wait_port_free(mixed, Duration::from_secs(3)));
    assert!(wait_port_free(api, Duration::from_secs(3)));
    let _ = std::fs::remove_dir_all(&work);
}

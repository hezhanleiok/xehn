//! Phase 5 acceptance: system proxy set/restore and watchdog crash recovery.
//!
//! The test briefly edits the developer's HKCU WinINET proxy settings and
//! always restores the snapshot read at entry, before any assertion runs.

use std::os::windows::process::CommandExt;
use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

use xehnext_core::host;
use xehnext_sys::proc::{kill_pid, pid_alive};
use xehnext_sys::proxy::{
    ProxySnapshot, read_proxy_snapshot, set_system_proxy, system_proxy_enabled_at,
    unset_system_proxy,
};

const CREATE_NO_WINDOW: u32 = 0x0800_0000;
const DETACHED_PROCESS: u32 = 0x0000_0008;

fn xehn_exe() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_xehn"))
}

fn temp_dir(tag: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!("phase5-{}-{tag}", std::process::id()));
    std::fs::create_dir_all(&dir).expect("temp dir");
    dir
}

#[test]
fn watchdog_restores_proxy_after_client_is_killed() {
    let original = read_proxy_snapshot();
    let dir = temp_dir("watchdog");
    let snap_file = dir.join("proxy-snapshot.json");
    let port: u16 = 18765;
    // SAFETY: this integration test binary has a single test; the variable is
    // only read by host::* in this thread and by the watchdog child we spawn.
    unsafe { std::env::set_var("XEHN_PROXY_SNAPSHOT", &snap_file) };

    // 1. Park a clean (no-proxy) baseline snapshot — the watchdog must restore
    //    exactly this when the client dies.
    let clean = ProxySnapshot::default();
    host::save_proxy_snapshot(&clean).expect("save snapshot");

    // 2. Point the machine proxy at the test port.
    let _snap_taken = set_system_proxy(port).expect("set proxy");
    let applied = system_proxy_enabled_at(port);
    let applied_snapshot = read_proxy_snapshot();

    // 3. Dummy "client" process the watchdog waits on.
    let mut dummy = Command::new("cmd")
        .args(["/c", "ping -n 60 127.0.0.1 >nul"])
        .creation_flags(CREATE_NO_WINDOW)
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .spawn()
        .expect("spawn dummy client");
    let dummy_pid = dummy.id();

    // 4. Detached watchdog guarding the dummy pid.
    let mut watchdog = Command::new(xehn_exe())
        .args(["watchdog", "--client-pid", &dummy_pid.to_string()])
        .env("XEHN_PROXY_SNAPSHOT", &snap_file)
        .creation_flags(CREATE_NO_WINDOW | DETACHED_PROCESS)
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .spawn()
        .expect("spawn watchdog");
    std::thread::sleep(Duration::from_millis(900));
    let still_enabled_while_client_alive = system_proxy_enabled_at(port);

    // 5. Kill the dummy client: the watchdog must wake and restore the proxy.
    kill_pid(dummy_pid).expect("kill dummy client");
    let _ = dummy.wait();
    let deadline = Instant::now() + Duration::from_secs(8);
    let mut restored = false;
    while Instant::now() < deadline {
        if !system_proxy_enabled_at(port) && !snap_file.exists() {
            restored = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    let restored_state = read_proxy_snapshot();
    // Let the watchdog exit, then reap it (bounded wait).
    let watchdog_deadline = Instant::now() + Duration::from_secs(3);
    let mut watchdog_exit_ok = false;
    while Instant::now() < watchdog_deadline {
        match watchdog.try_wait() {
            Ok(Some(status)) => {
                watchdog_exit_ok = status.success();
                break;
            }
            Ok(None) => std::thread::sleep(Duration::from_millis(50)),
            Err(_) => break,
        }
    }
    if watchdog.try_wait().ok().flatten().is_none() {
        let _ = watchdog.kill();
    }
    let _ = watchdog.wait();

    // 6. Second scenario: startup recovery function restores + removes file.
    host::save_proxy_snapshot(&clean).expect("save snapshot 2");
    let _ = set_system_proxy(port).expect("set proxy 2");
    let applied2 = system_proxy_enabled_at(port);
    let mut log = Vec::<String>::new();
    let acted = host::restore_proxy_from_snapshot(&mut |line| log.push(line.to_string()));
    let restored2 = !system_proxy_enabled_at(port);
    let file_gone2 = !snap_file.exists();

    // 7. Always put the developer's real proxy settings back before asserting.
    let _ = unset_system_proxy(&original);
    let final_state = read_proxy_snapshot();
    // SAFETY: single-test binary; cleaning the test override.
    unsafe { std::env::remove_var("XEHN_PROXY_SNAPSHOT") };
    let _ = std::fs::remove_dir_all(&dir);

    assert!(applied, "proxy not enabled after set: {applied_snapshot:?}");
    assert!(still_enabled_while_client_alive);
    assert!(restored, "watchdog did not restore the proxy after kill");
    assert_eq!(restored_state.enable, 0, "restored proxy should be disabled: {restored_state:?}");
    assert!(watchdog_exit_ok, "watchdog did not exit cleanly");
    assert!(applied2);
    assert!(acted && restored2 && file_gone2, "startup restore failed: {log:?}");
    assert_eq!(final_state.enable, original.enable);
    assert_eq!(final_state.server, original.server);
    assert_eq!(final_state.override_list, original.override_list);
    assert!(!pid_alive(dummy_pid), "dummy client still reported alive");
}

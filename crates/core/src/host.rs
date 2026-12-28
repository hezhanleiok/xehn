//! Host-state persistence shared by the shell and its watchdog: the system
//! proxy snapshot file (Go `ProxySnapshot` persistence) whose presence means
//! "a session may have left the machine proxy pointing at us".
//!
//! Every teardown path (clean disconnect, watchdog after a killed client, next
//! start) calls [`restore_proxy_from_snapshot`], which is idempotent: it
//! restores the captured values, removes the file and reports whether it acted.

use std::path::PathBuf;

use xehnext_sys::proxy::{ProxySnapshot, unset_system_proxy};

/// File parking the pre-connect proxy snapshot while a session owns the proxy.
/// `XEHN_PROXY_SNAPSHOT` overrides the location (tests / portable runs).
pub fn proxy_snapshot_path() -> PathBuf {
    if let Some(p) = std::env::var_os("XEHN_PROXY_SNAPSHOT") {
        return PathBuf::from(p);
    }
    crate::data_dir().join("proxy-snapshot.json")
}

/// Persist the snapshot atomically (temp file + rename).
pub fn save_proxy_snapshot(snap: &ProxySnapshot) -> Result<(), String> {
    let path = proxy_snapshot_path();
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)
            .map_err(|e| format!("create {}: {e}", parent.display()))?;
    }
    let json = serde_json::to_vec_pretty(snap).map_err(|e| format!("encode snapshot: {e}"))?;
    let tmp = path.with_extension("json.tmp");
    std::fs::write(&tmp, json).map_err(|e| format!("write {}: {e}", tmp.display()))?;
    std::fs::rename(&tmp, &path).map_err(|e| format!("rename {}: {e}", path.display()))?;
    Ok(())
}

/// Load the parked snapshot, or `None` when no session left one behind.
pub fn load_proxy_snapshot() -> Option<ProxySnapshot> {
    let path = proxy_snapshot_path();
    let raw = std::fs::read(&path).ok()?;
    serde_json::from_slice::<ProxySnapshot>(&raw).ok()
}

/// Remove the snapshot file (after a successful restore or when the proxy was
/// never applied).
pub fn clear_proxy_snapshot() {
    let _ = std::fs::remove_file(proxy_snapshot_path());
}

/// Restore the machine proxy from the parked snapshot, if there is one, and
/// delete the file. Returns `true` when a snapshot was found and applied.
pub fn restore_proxy_from_snapshot(log: &mut dyn FnMut(&str)) -> bool {
    let path = proxy_snapshot_path();
    if !path.is_file() {
        return false;
    }
    let Some(snap) = load_proxy_snapshot() else {
        // Unreadable/corrupt snapshot: disable the proxy outright so the
        // machine cannot stay pointed at a dead local port.
        match xehnext_sys::proxy::clear_system_proxy() {
            Ok(()) => log("proxy: 快照损坏，已直接关闭系统代理"),
            Err(e) => log(&format!("proxy: 快照损坏且关闭系统代理失败: {e}")),
        }
        clear_proxy_snapshot();
        return true;
    };
    match unset_system_proxy(&snap) {
        Ok(()) => {
            log("proxy: 系统代理已还原");
            clear_proxy_snapshot();
            true
        }
        Err(e) => {
            log(&format!("proxy: 还原系统代理失败: {e}"));
            false
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn snapshot_file_roundtrip() {
        let dir = std::env::temp_dir().join(format!("xehnext-host-test-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("proxy-snapshot.json");
        // SAFETY: this unit test binary runs its tests sequentially under the
        // workspace test command; no other thread reads this variable.
        unsafe { std::env::set_var("XEHN_PROXY_SNAPSHOT", &file) };
        clear_proxy_snapshot();
        assert!(load_proxy_snapshot().is_none());
        let snap = ProxySnapshot {
            server: "10.0.0.1:8080".into(),
            override_list: "<local>;*.example.com".into(),
            enable: 1,
            auto_config_url: String::new(),
            auto_detect: 0,
        };
        save_proxy_snapshot(&snap).unwrap();
        let loaded = load_proxy_snapshot().expect("snapshot");
        assert_eq!(loaded, snap);
        clear_proxy_snapshot();
        assert!(load_proxy_snapshot().is_none());
        // SAFETY: same single-threaded test scope.
        unsafe { std::env::remove_var("XEHN_PROXY_SNAPSHOT") };
        let _ = std::fs::remove_dir_all(&dir);
    }
}

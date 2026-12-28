//! Locations of the bundled third-party sidecars and the working directory.

use std::path::PathBuf;

fn is_core_dir(dir: &std::path::Path) -> bool {
    dir.join("xcore-run.exe").is_file()
        || dir.join("wintun.dll").is_file()
        || dir.join("geosite.dat").is_file()
        || dir.join("mihomo.exe").is_file()
}

/// Directory holding bundled core assets (`wintun.dll`, `xcore-run.exe`, geo
/// files, and optional `mihomo.exe` / `psiphon.exe`).
///
/// Search order:
/// 1. `XEHN_CORE_DIR` override,
/// 2. `core/` next to the shell executable (installed layout),
/// 3. `%LOCALAPPDATA%\XEHN\core` (data layout),
/// 4. `D:\work\xhwarp\warp-client\core` (development checkout fallback).
pub fn core_dir() -> Option<PathBuf> {
    if let Some(dir) = std::env::var_os("XEHN_CORE_DIR") {
        let dir = PathBuf::from(dir);
        if dir.is_dir() {
            return Some(dir);
        }
    }
    if let Ok(exe) = std::env::current_exe()
        && let Some(dir) = exe.parent()
    {
        let cand = dir.join("core");
        if is_core_dir(&cand) {
            return Some(cand);
        }
    }
    let data = crate::data_dir().join("core");
    if is_core_dir(&data) {
        return Some(data);
    }
    let dev = PathBuf::from(r"D:\work\xhwarp\warp-client\core");
    if is_core_dir(&dev) {
        return Some(dev);
    }
    None
}

/// Directory where generated configs and core logs are written.
pub fn work_dir() -> PathBuf {
    if let Some(dir) = std::env::var_os("XEHN_WORK_DIR") {
        return PathBuf::from(dir);
    }
    crate::data_dir().join("core")
}

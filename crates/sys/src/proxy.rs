//! Windows system proxy management (port of Go `internal/core/proxy_windows.go`
//! core paths): snapshot the WinINET settings, point them at the local mixed
//! port, restore the snapshot on disconnect, and verify every write by reading
//! it back.
//!
//! Settings live under `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet
//! Settings`: `ProxyServer`, `ProxyOverride`, `ProxyEnable`, `AutoConfigURL`,
//! `AutoDetect`. Writes go through the WinINet per-connection API first (what
//! the Internet Options dialog uses), then a direct registry edit, then a
//! hidden `reg.exe`; every path must survive a read-back to count as success.

use std::ffi::c_void;
use std::io;
use std::os::windows::ffi::OsStrExt;
use std::os::windows::process::CommandExt;
use std::process::Command;

use serde::{Deserialize, Serialize};
use windows_sys::Win32::Foundation::ERROR_SUCCESS;
use windows_sys::Win32::System::Registry::{
    HKEY, HKEY_CURRENT_USER, KEY_QUERY_VALUE, KEY_SET_VALUE, REG_DWORD, REG_SZ, RegCloseKey,
    RegOpenKeyExW, RegQueryValueExW, RegSetValueExW,
};

const INTERNET_SETTINGS_PATH: &str = r"Software\Microsoft\Windows\CurrentVersion\Internet Settings";
const PROXY_SERVER_KEY: &str = "ProxyServer";
const PROXY_ENABLE_KEY: &str = "ProxyEnable";
const PROXY_OVERRIDE_KEY: &str = "ProxyOverride";
const PROXY_AUTO_CONFIG_KEY: &str = "AutoConfigURL";
const PROXY_AUTO_DETECT_KEY: &str = "AutoDetect";

const INTERNET_OPTION_SETTINGS_CHANGED: u32 = 39;
const INTERNET_OPTION_REFRESH: u32 = 37;
const INTERNET_OPTION_PER_CONN_OPTION: u32 = 75;

const PER_CONN_FLAGS: u32 = 1;
const PER_CONN_PROXY_SERVER: u32 = 2;
const PER_CONN_PROXY_BYPASS: u32 = 3;
const PER_CONN_AUTO_CONFIG_URL: u32 = 4;
const PER_CONN_AUTO_DISCOVERY: u32 = 5;

const PROXY_TYPE_DIRECT: u32 = 1;
const PROXY_TYPE_PROXY: u32 = 2;
const PROXY_TYPE_AUTO_PROXY_URL: u32 = 4;
const PROXY_TYPE_AUTO_DETECT: u32 = 8;

const CREATE_NO_WINDOW: u32 = 0x0800_0000;

// wininet is resolved dynamically: the MinGW target ships libwininet.a but the
// cross sysroot's link search path does not always include it, and kernel32 is
// already linked by std.
unsafe extern "system" {
    fn LoadLibraryW(lp_lib_file_name: *const u16) -> *mut c_void;
    fn GetProcAddress(h_module: *mut c_void, lp_proc_name: *const u8) -> *mut c_void;
}

type InternetSetOptionWFn =
    unsafe extern "system" fn(*mut c_void, u32, *mut c_void, u32) -> i32;

fn internet_set_option_w(
    h_internet: *mut c_void,
    dw_option: u32,
    lp_buffer: *mut c_void,
    dw_buffer_length: u32,
) -> i32 {
    use std::sync::OnceLock;
    static FUNC: OnceLock<Option<InternetSetOptionWFn>> = OnceLock::new();
    let func = *FUNC.get_or_init(|| {
        // SAFETY: `dll` is a NUL-terminated UTF-16 literal and `name` is a
        // NUL-terminated ASCII literal; both outlive the calls.
        unsafe {
            let dll = LoadLibraryW(wide("wininet.dll").as_ptr());
            if dll.is_null() {
                return None;
            }
            let addr = GetProcAddress(dll, c"InternetSetOptionW".as_ptr().cast());
            if addr.is_null() {
                None
            } else {
                Some(std::mem::transmute::<*mut c_void, InternetSetOptionWFn>(addr))
            }
        }
    });
    match func {
        Some(f) => {
            // SAFETY: caller passes a buffer valid for the given length, as
            // required by InternetSetOptionW.
            unsafe { f(h_internet, dw_option, lp_buffer, dw_buffer_length) }
        }
        None => 0,
    }
}

/// Pre-change proxy values, restored verbatim on disconnect.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProxySnapshot {
    #[serde(default)]
    pub server: String,
    #[serde(default)]
    pub override_list: String,
    #[serde(default)]
    pub enable: u32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub auto_config_url: String,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub auto_detect: u32,
}

fn is_zero(v: &u32) -> bool {
    *v == 0
}

#[derive(Clone, Debug, Default)]
struct ProxyValues {
    server: String,
    override_list: String,
    enable: u32,
    auto_config_url: String,
    auto_detect: u32,
}

impl From<&ProxySnapshot> for ProxyValues {
    fn from(s: &ProxySnapshot) -> Self {
        Self {
            server: s.server.clone(),
            override_list: s.override_list.clone(),
            enable: s.enable,
            auto_config_url: s.auto_config_url.clone(),
            auto_detect: s.auto_detect,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum KeyAccess {
    Read,
    Write,
}

impl KeyAccess {
    fn mask(self) -> u32 {
        match self {
            KeyAccess::Read => KEY_QUERY_VALUE,
            KeyAccess::Write => KEY_SET_VALUE | KEY_QUERY_VALUE,
        }
    }
}

fn wide(s: &str) -> Vec<u16> {
    std::ffi::OsStr::new(s)
        .encode_wide()
        .chain(std::iter::once(0))
        .collect()
}

struct RegKey(HKEY);

impl Drop for RegKey {
    fn drop(&mut self) {
        // SAFETY: `self.0` was opened by RegOpenKeyExW and is closed once here.
        unsafe { RegCloseKey(self.0) };
    }
}

/// Open the WinINET Internet Settings key, riding out transient access-denied
/// races (WinINET refresh storms / security software) with growing backoff.
fn open_settings(access: KeyAccess) -> io::Result<RegKey> {
    let sub = wide(INTERNET_SETTINGS_PATH);
    let mut last_err: i32 = ERROR_SUCCESS as i32;
    for attempt in 0..5u64 {
        let mut key: HKEY = std::ptr::null_mut();
        // SAFETY: `sub` is NUL-terminated; `key` is a valid out pointer.
        let rc = unsafe {
            RegOpenKeyExW(
                HKEY_CURRENT_USER,
                sub.as_ptr(),
                0,
                access.mask(),
                &mut key,
            )
        };
        if rc == ERROR_SUCCESS {
            return Ok(RegKey(key));
        }
        last_err = rc as i32;
        std::thread::sleep(std::time::Duration::from_millis(400 + attempt * 300));
    }
    Err(io::Error::from_raw_os_error(last_err))
}

fn reg_get_string(key: HKEY, name: &str) -> Option<String> {
    let wname = wide(name);
    let mut ty: u32 = 0;
    let mut len: u32 = 0;
    // SAFETY: querying size with null buffer is a valid RegQueryValueExW call.
    let rc = unsafe {
        RegQueryValueExW(
            key,
            wname.as_ptr(),
            std::ptr::null(),
            &mut ty,
            std::ptr::null_mut(),
            &mut len,
        )
    };
    if rc != ERROR_SUCCESS || len == 0 {
        return None;
    }
    let mut buf = vec![0u16; (len as usize).div_ceil(2).max(1)];
    let mut got = len;
    // SAFETY: `buf` is writable for `got` bytes and `wname` is NUL-terminated.
    let rc = unsafe {
        RegQueryValueExW(
            key,
            wname.as_ptr(),
            std::ptr::null(),
            &mut ty,
            buf.as_mut_ptr().cast(),
            &mut got,
        )
    };
    if rc != ERROR_SUCCESS {
        return None;
    }
    if ty == REG_SZ {
        let n = buf.iter().position(|&c| c == 0).unwrap_or(buf.len());
        Some(String::from_utf16_lossy(&buf[..n]))
    } else {
        None
    }
}

fn reg_get_dword(key: HKEY, name: &str) -> Option<u32> {
    let wname = wide(name);
    let mut ty: u32 = 0;
    let mut value: u32 = 0;
    let mut len: u32 = 4;
    // SAFETY: `value` is a 4-byte writable buffer and `len` is its size.
    let rc = unsafe {
        RegQueryValueExW(
            key,
            wname.as_ptr(),
            std::ptr::null(),
            &mut ty,
            (&raw mut value).cast(),
            &mut len,
        )
    };
    if rc == ERROR_SUCCESS && ty == REG_DWORD {
        Some(value)
    } else {
        None
    }
}

fn reg_set_string(key: HKEY, name: &str, value: &str) -> io::Result<()> {
    let wname = wide(name);
    let wval = wide(value);
    // SAFETY: both buffers are NUL-terminated; size includes the terminator in
    // bytes (REG_SZ).
    let rc = unsafe {
        RegSetValueExW(
            key,
            wname.as_ptr(),
            0,
            REG_SZ,
            wval.as_ptr().cast(),
            (wval.len() * 2) as u32,
        )
    };
    if rc == ERROR_SUCCESS {
        Ok(())
    } else {
        Err(io::Error::from_raw_os_error(rc as i32))
    }
}

fn reg_set_dword(key: HKEY, name: &str, value: u32) -> io::Result<()> {
    let wname = wide(name);
    // SAFETY: `value` points to 4 readable bytes.
    let rc = unsafe {
        RegSetValueExW(
            key,
            wname.as_ptr(),
            0,
            REG_DWORD,
            (&raw const value).cast(),
            4,
        )
    };
    if rc == ERROR_SUCCESS {
        Ok(())
    } else {
        Err(io::Error::from_raw_os_error(rc as i32))
    }
}

/// Read the machine proxy settings exactly as they are now. A failed read
/// degrades to an all-empty (no proxy) snapshot, matching Go.
pub fn read_proxy_snapshot() -> ProxySnapshot {
    let Ok(key) = open_settings(KeyAccess::Read) else {
        return ProxySnapshot::default();
    };
    ProxySnapshot {
        server: reg_get_string(key.0, PROXY_SERVER_KEY).unwrap_or_default(),
        override_list: reg_get_string(key.0, PROXY_OVERRIDE_KEY).unwrap_or_default(),
        enable: reg_get_dword(key.0, PROXY_ENABLE_KEY).unwrap_or(0),
        auto_config_url: reg_get_string(key.0, PROXY_AUTO_CONFIG_KEY).unwrap_or_default(),
        auto_detect: reg_get_dword(key.0, PROXY_AUTO_DETECT_KEY).unwrap_or(0),
    }
}

/// Tell WinINET (and through it the shell) that proxy settings changed.
pub fn notify_proxy_change() {
    // A null handle and null buffer is the documented way to broadcast a
    // settings change; the return value is ignored.
    let _ = internet_set_option_w(
        std::ptr::null_mut(),
        INTERNET_OPTION_SETTINGS_CHANGED,
        std::ptr::null_mut(),
        0,
    );
    let _ = internet_set_option_w(
        std::ptr::null_mut(),
        INTERNET_OPTION_REFRESH,
        std::ptr::null_mut(),
        0,
    );
}

fn per_conn_flags(v: &ProxyValues) -> u32 {
    let mut flags = if v.enable != 0 {
        PROXY_TYPE_PROXY
    } else if !v.auto_config_url.is_empty() {
        PROXY_TYPE_AUTO_PROXY_URL
    } else {
        PROXY_TYPE_DIRECT
    };
    if v.auto_detect != 0 {
        flags |= PROXY_TYPE_AUTO_DETECT;
    }
    flags
}

#[repr(C)]
struct PerConnOptionW {
    option: u32,
    value: usize,
}

#[repr(C)]
struct PerConnOptionListW {
    size: u32,
    connection: *mut c_void,
    count: u32,
    option_error: u32,
    options: *mut PerConnOptionW,
}

/// Set flags + server + bypass + PAC + auto-detect in one WinINet
/// per-connection call (the call the Internet Options dialog makes).
fn set_policy_via_wininet(v: &ProxyValues) -> Result<(), String> {
    let server = wide(&v.server);
    let bypass = wide(&v.override_list);
    let autoconfig = wide(&v.auto_config_url);
    let mut opts = [
        PerConnOptionW {
            option: PER_CONN_FLAGS,
            value: per_conn_flags(v) as usize,
        },
        PerConnOptionW {
            option: PER_CONN_PROXY_SERVER,
            value: server.as_ptr() as usize,
        },
        PerConnOptionW {
            option: PER_CONN_PROXY_BYPASS,
            value: bypass.as_ptr() as usize,
        },
        PerConnOptionW {
            option: PER_CONN_AUTO_CONFIG_URL,
            value: autoconfig.as_ptr() as usize,
        },
        PerConnOptionW {
            option: PER_CONN_AUTO_DISCOVERY,
            value: v.auto_detect as usize,
        },
    ];
    let mut list = PerConnOptionListW {
        size: std::mem::size_of::<PerConnOptionListW>() as u32,
        connection: std::ptr::null_mut(),
        count: opts.len() as u32,
        option_error: 0,
        options: opts.as_mut_ptr(),
    };
    // `list` points to 5 valid options whose string pointers outlive the call;
    // null connection selects the default (LAN) connection.
    let ok = internet_set_option_w(
        std::ptr::null_mut(),
        INTERNET_OPTION_PER_CONN_OPTION,
        (&raw mut list).cast(),
        std::mem::size_of::<PerConnOptionListW>() as u32,
    );
    if ok == 0 {
        return Err(format!("InternetSetOption: {}", io::Error::last_os_error()));
    }
    notify_proxy_change();
    Ok(())
}

fn write_via_registry(v: &ProxyValues) -> Result<(), String> {
    let key = open_settings(KeyAccess::Write).map_err(|e| e.to_string())?;
    reg_set_string(key.0, PROXY_SERVER_KEY, &v.server).map_err(|e| e.to_string())?;
    reg_set_string(key.0, PROXY_OVERRIDE_KEY, &v.override_list).map_err(|e| e.to_string())?;
    reg_set_string(key.0, PROXY_AUTO_CONFIG_KEY, &v.auto_config_url).map_err(|e| e.to_string())?;
    reg_set_dword(key.0, PROXY_AUTO_DETECT_KEY, v.auto_detect).map_err(|e| e.to_string())?;
    // Enable last: the proxy is never switched on before its address is set.
    reg_set_dword(key.0, PROXY_ENABLE_KEY, v.enable).map_err(|e| e.to_string())?;
    notify_proxy_change();
    Ok(())
}

fn write_via_reg_exe(v: &ProxyValues) -> Result<(), String> {
    let root = std::env::var("SystemRoot").unwrap_or_else(|_| r"C:\Windows".into());
    let reg = format!(r"{root}\System32\reg.exe");
    let path = format!("HKCU\\{INTERNET_SETTINGS_PATH}");
    let set_sz = |name: &str, value: &str| -> Result<(), String> {
        let out = Command::new(&reg)
            .args(["add", &path, "/v", name, "/t", "REG_SZ", "/d", value, "/f"])
            .creation_flags(CREATE_NO_WINDOW)
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
            .map_err(|e| format!("reg.exe {name}: {e}"))?;
        if out.success() {
            Ok(())
        } else {
            Err(format!("reg.exe {name}: exit {out:?}"))
        }
    };
    let set_dw = |name: &str, value: u32| -> Result<(), String> {
        let out = Command::new(&reg)
            .args([
                "add",
                &path,
                "/v",
                name,
                "/t",
                "REG_DWORD",
                "/d",
                &value.to_string(),
                "/f",
            ])
            .creation_flags(CREATE_NO_WINDOW)
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
            .map_err(|e| format!("reg.exe {name}: {e}"))?;
        if out.success() {
            Ok(())
        } else {
            Err(format!("reg.exe {name}: exit {out:?}"))
        }
    };
    set_sz(PROXY_SERVER_KEY, &v.server)?;
    set_sz(PROXY_OVERRIDE_KEY, &v.override_list)?;
    set_sz(PROXY_AUTO_CONFIG_KEY, &v.auto_config_url)?;
    set_dw(PROXY_AUTO_DETECT_KEY, v.auto_detect)?;
    set_dw(PROXY_ENABLE_KEY, v.enable)?;
    notify_proxy_change();
    Ok(())
}

fn verify_readback(v: &ProxyValues) -> bool {
    let snap = read_proxy_snapshot();
    snap.server == v.server
        && snap.override_list == v.override_list
        && snap.enable == v.enable
        && snap.auto_config_url == v.auto_config_url
        && snap.auto_detect == v.auto_detect
}

/// Commit one proxy state through the WinINet API → registry → reg.exe chain;
/// every path is verified by read-back. Returns an error naming all three
/// failures when none took effect.
fn apply_proxy_values(v: &ProxyValues) -> Result<(), String> {
    let e_wininet = set_policy_via_wininet(v);
    if e_wininet.is_ok() && verify_readback(v) {
        return Ok(());
    }
    let e_reg = write_via_registry(v);
    if e_reg.is_ok() && verify_readback(v) {
        return Ok(());
    }
    let e_exe = write_via_reg_exe(v);
    if e_exe.is_ok() && verify_readback(v) {
        return Ok(());
    }
    let fmt = |r: &Result<(), String>| match r {
        Ok(()) => "ok(未回读)".to_string(),
        Err(e) => e.clone(),
    };
    Err(format!(
        "注册表({}) · WinInet API({}) · reg.exe({})",
        fmt(&e_reg),
        fmt(&e_wininet),
        fmt(&e_exe)
    ))
}

/// Point the WinINET proxy at `127.0.0.1:<port>` (manual proxy, `<local>`
/// bypass kept) and return the snapshot to restore on disconnect.
pub fn set_system_proxy(port: u16) -> Result<ProxySnapshot, String> {
    let mut snap = read_proxy_snapshot();
    let server = format!("127.0.0.1:{port}");
    // If the current value already points at our port it is a leftover from a
    // previous session, not the user's baseline: snapshot a clean no-proxy
    // baseline instead of restoring a dead port later.
    if snap.server == server {
        snap.server.clear();
        snap.enable = 0;
        snap.override_list = snap
            .override_list
            .trim_start_matches("<local>;")
            .trim_start_matches("<local>")
            .to_string();
    }
    let bypass = if snap.override_list.is_empty() || snap.override_list.contains("<local>") {
        "<local>".to_string()
    } else {
        format!("<local>;{}", snap.override_list)
    };
    let values = ProxyValues {
        server,
        override_list: bypass,
        enable: 1,
        auto_config_url: String::new(),
        auto_detect: 0,
    };
    apply_proxy_values(&values)?;
    Ok(snap)
}

/// Restore the values captured by [`set_system_proxy`].
pub fn unset_system_proxy(snap: &ProxySnapshot) -> Result<(), String> {
    apply_proxy_values(&ProxyValues::from(snap))
}

/// Disable the machine proxy outright (the watchdog's last resort).
pub fn clear_system_proxy() -> Result<(), String> {
    apply_proxy_values(&ProxyValues::default())
}

/// Whether the machine proxy is enabled and pointing at `127.0.0.1:<port>`.
pub fn system_proxy_enabled_at(port: u16) -> bool {
    let snap = read_proxy_snapshot();
    snap.enable == 1 && snap.server.eq_ignore_ascii_case(&format!("127.0.0.1:{port}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Set → verify → restore must round-trip the developer's real settings.
    #[test]
    fn set_and_restore_roundtrip() {
        let original = read_proxy_snapshot();
        let port = 17899u16;
        let set_res = set_system_proxy(port);
        let enabled_after_set = system_proxy_enabled_at(port);
        let readback = read_proxy_snapshot();
        if let Ok(snap) = &set_res {
            let _ = unset_system_proxy(snap);
        }
        // Always put the developer's real settings back, even when an assert
        // below would fire.
        let _ = unset_system_proxy(&original);
        let after = read_proxy_snapshot();
        assert!(set_res.is_ok(), "set_system_proxy failed: {set_res:?}");
        assert!(enabled_after_set, "readback after set: {readback:?}");
        assert_eq!(after.enable, original.enable);
        assert_eq!(after.server, original.server);
        assert_eq!(after.override_list, original.override_list);
        assert_eq!(after.auto_config_url, original.auto_config_url);
        assert_eq!(after.auto_detect, original.auto_detect);
    }
}

//! Residual Wintun adapter discovery and cleanup (Go `reapOwnTunAdapters`).
//!
//! Only touches adapters whose friendly name strictly matches our own TUN
//! prefixes (`XEHN`, `XEHN-XCore`, `XEHN-Diag`, or suffixed with `-`, space,
//! or ASCII digit). Physical adapters and third-party VPNs are never touched.

use std::path::Path;

/// Pure alias matcher (unit-tested): returns true only when `alias` equals a
/// prefix or begins with `<prefix>` followed by `-`, `' '`, `'_'`, or a digit.
pub fn is_own_tun_alias(alias: &str, prefixes: &[&str]) -> bool {
    let a = alias.trim().to_ascii_lowercase();
    if a.is_empty() {
        return false;
    }
    for raw in prefixes {
        let p = raw.trim().to_ascii_lowercase();
        if p.is_empty() {
            continue;
        }
        if a == p {
            return true;
        }
        if let Some(rest) = a.strip_prefix(&p)
            && let Some(ch) = rest.chars().next()
            && (ch == '-' || ch == ' ' || ch == '_' || ch.is_ascii_digit())
        {
            return true;
        }
    }
    false
}

/// Default adapter name prefixes owned by XEHN.
pub const OWN_TUN_PREFIXES: &[&str] = &["XEHN-XCore", "XEHN-Diag", "XEHN"];

#[cfg(windows)]
mod win {
    use super::*;
    use std::ffi::{CString, OsStr, c_void};
    use std::os::windows::ffi::OsStrExt;
    use windows_sys::Win32::NetworkManagement::IpHelper::{
        GAA_FLAG_INCLUDE_ALL_INTERFACES, GAA_FLAG_SKIP_ANYCAST, GAA_FLAG_SKIP_MULTICAST,
        GetAdaptersAddresses, IP_ADAPTER_ADDRESSES_LH,
    };
    use windows_sys::Win32::Networking::WinSock::AF_UNSPEC;

    #[link(name = "kernel32")]
    unsafe extern "system" {
        fn LoadLibraryW(name: *const u16) -> *mut c_void;
        fn GetProcAddress(module: *mut c_void, name: *const u8) -> *mut c_void;
    }

    type FnOpenAdapter = unsafe extern "system" fn(*const u16) -> *mut c_void;
    type FnCloseAdapter = unsafe extern "system" fn(*mut c_void);

    fn wide(s: &str) -> Vec<u16> {
        OsStr::new(s).encode_wide().chain(std::iter::once(0)).collect()
    }

    unsafe fn wide_ptr_to_string(p: *const u16) -> String {
        if p.is_null() {
            return String::new();
        }
        let mut len = 0usize;
        // SAFETY: pointer originates from GetAdaptersAddresses and is NUL-terminated.
        unsafe {
            while *p.add(len) != 0 && len < 512 {
                len += 1;
            }
            String::from_utf16_lossy(std::slice::from_raw_parts(p, len))
        }
    }

    pub fn list_own_tun_adapters(prefixes: &[&str]) -> Result<Vec<String>, String> {
        let flags =
            GAA_FLAG_INCLUDE_ALL_INTERFACES | GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST;
        let mut size: u32 = 16 * 1024;
        let mut buf: Vec<u8> = Vec::new();
        let mut ok = false;
        for _ in 0..4 {
            buf.resize(size as usize, 0);
            // SAFETY: `buf` holds `size` writable bytes; `size` is a valid out pointer.
            let rc = unsafe {
                GetAdaptersAddresses(
                    AF_UNSPEC as u32,
                    flags,
                    std::ptr::null(),
                    buf.as_mut_ptr() as *mut IP_ADAPTER_ADDRESSES_LH,
                    &mut size,
                )
            };
            if rc == 0 {
                ok = true;
                break;
            }
            if rc != 111 {
                return Err(format!("GetAdaptersAddresses failed ({rc})"));
            }
            if buf.len() >= 4 * 1024 * 1024 {
                return Err("GetAdaptersAddresses: adapter table too large".into());
            }
        }
        if !ok {
            return Err("GetAdaptersAddresses: buffer too small".into());
        }
        let mut out = Vec::new();
        let mut cur = buf.as_ptr() as *const IP_ADAPTER_ADDRESSES_LH;
        while !cur.is_null() {
            // SAFETY: linked list nodes live inside `buf`.
            let a = unsafe { &*cur };
            // SAFETY: FriendlyName is a NUL-terminated UTF-16 string in `buf`.
            let alias = unsafe { wide_ptr_to_string(a.FriendlyName) };
            if is_own_tun_alias(&alias, prefixes) && !out.contains(&alias) {
                out.push(alias);
            }
            cur = a.Next;
        }
        Ok(out)
    }

    fn load_wintun_cleanup(wintun_dll: Option<&Path>) -> Result<(FnOpenAdapter, FnCloseAdapter), String> {
        let mut candidates: Vec<String> = Vec::new();
        if let Some(p) = wintun_dll {
            candidates.push(p.to_string_lossy().into_owned());
        }
        if let Ok(p) = std::env::var("XEHN_WINTUN_DLL")
            && !p.trim().is_empty()
        {
            candidates.push(p);
        }
        if let Ok(exe) = std::env::current_exe()
            && let Some(dir) = exe.parent()
        {
            for rel in ["wintun.dll", "core/wintun.dll", "../core/wintun.dll"] {
                candidates.push(dir.join(rel).to_string_lossy().into_owned());
            }
        }
        candidates.push("wintun.dll".to_string());

        let mut module = std::ptr::null_mut();
        for cand in &candidates {
            let w = wide(cand);
            // SAFETY: `w` is a NUL-terminated UTF-16 path.
            let h = unsafe { LoadLibraryW(w.as_ptr()) };
            if !h.is_null() {
                module = h;
                break;
            }
        }
        if module.is_null() {
            return Err("wintun.dll not found".into());
        }
        let open_name = CString::new("WintunOpenAdapter").map_err(|e| e.to_string())?;
        let close_name = CString::new("WintunCloseAdapter").map_err(|e| e.to_string())?;
        // SAFETY: `module` is a valid loaded library; symbol names are NUL-terminated ASCII.
        let p_open = unsafe { GetProcAddress(module, open_name.as_ptr() as *const u8) };
        // SAFETY: same valid library and NUL-terminated symbol name.
        let p_close = unsafe { GetProcAddress(module, close_name.as_ptr() as *const u8) };
        if p_open.is_null() || p_close.is_null() {
            return Err("wintun.dll missing WintunOpenAdapter/WintunCloseAdapter".into());
        }
        // SAFETY: Wintun exports use the exact `extern "system"` signatures defined above.
        let open_fn: FnOpenAdapter = unsafe { std::mem::transmute_copy(&p_open) };
        // SAFETY: same exact Wintun export signature.
        let close_fn: FnCloseAdapter = unsafe { std::mem::transmute_copy(&p_close) };
        Ok((open_fn, close_fn))
    }

    pub fn reap_own_tun_adapters(
        wintun_dll: Option<&Path>,
        prefixes: &[&str],
        log: &mut dyn FnMut(&str),
    ) -> usize {
        let stale = match list_own_tun_adapters(prefixes) {
            Ok(list) => list,
            Err(e) => {
                log(&format!("tun-reap: enumerate failed: {e}"));
                return 0;
            }
        };
        if stale.is_empty() {
            return 0;
        }
        let (open_fn, close_fn) = match load_wintun_cleanup(wintun_dll) {
            Ok(fns) => fns,
            Err(e) => {
                log(&format!("tun-reap: found stale {:?} but cannot load wintun: {e}", stale));
                return 0;
            }
        };
        let mut reaped = 0usize;
        for name in stale {
            let w = wide(&name);
            // SAFETY: `w` is a NUL-terminated UTF-16 adapter name.
            let handle = unsafe { open_fn(w.as_ptr()) };
            if !handle.is_null() {
                // SAFETY: `handle` was returned by WintunOpenAdapter and is closed once.
                unsafe { close_fn(handle) };
                log(&format!("tun-reap: closed residual adapter {name}"));
                reaped += 1;
            }
        }
        reaped
    }
}

#[cfg(windows)]
pub use win::{list_own_tun_adapters, reap_own_tun_adapters};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_only_own_tun_prefixes() {
        assert!(is_own_tun_alias("XEHN", OWN_TUN_PREFIXES));
        assert!(is_own_tun_alias("XEHN-XCore", OWN_TUN_PREFIXES));
        assert!(is_own_tun_alias("xehn-diag", OWN_TUN_PREFIXES));
        assert!(is_own_tun_alias("XEHN 2", OWN_TUN_PREFIXES));
        assert!(!is_own_tun_alias("WLAN", OWN_TUN_PREFIXES));
        assert!(!is_own_tun_alias("Ethernet", OWN_TUN_PREFIXES));
        assert!(!is_own_tun_alias("Tailscale", OWN_TUN_PREFIXES));
        assert!(!is_own_tun_alias("XEHNHelper", OWN_TUN_PREFIXES));
        assert!(!is_own_tun_alias("", OWN_TUN_PREFIXES));
    }
}

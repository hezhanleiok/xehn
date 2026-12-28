//! Per-user autostart (开机自启) via `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`.

use std::io;
use std::os::windows::ffi::OsStrExt;
use std::path::Path;

use windows_sys::Win32::Foundation::ERROR_SUCCESS;
use windows_sys::Win32::System::Registry::{
    HKEY, HKEY_CURRENT_USER, KEY_QUERY_VALUE, KEY_SET_VALUE, REG_SZ, RegCloseKey, RegDeleteValueW,
    RegOpenKeyExW, RegQueryValueExW, RegSetValueExW,
};

const RUN_KEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Run";
const VALUE_NAME: &str = "XEHN";

fn wide(s: &str) -> Vec<u16> {
    std::ffi::OsStr::new(s)
        .encode_wide()
        .chain(std::iter::once(0))
        .collect()
}

struct RegKey(HKEY);

impl Drop for RegKey {
    fn drop(&mut self) {
        // SAFETY: handle was opened by RegOpenKeyExW and is closed once here.
        unsafe { RegCloseKey(self.0) };
    }
}

fn open_run(access: u32) -> io::Result<RegKey> {
    let sub = wide(RUN_KEY);
    let mut key: HKEY = std::ptr::null_mut();
    // SAFETY: `sub` is NUL-terminated and `key` is a valid out pointer.
    let rc = unsafe {
        RegOpenKeyExW(
            HKEY_CURRENT_USER,
            sub.as_ptr(),
            0,
            access,
            &mut key,
        )
    };
    if rc == ERROR_SUCCESS {
        Ok(RegKey(key))
    } else {
        Err(io::Error::from_raw_os_error(rc as i32))
    }
}

fn read_run_value(key: HKEY) -> Option<String> {
    let name = wide(VALUE_NAME);
    let mut ty: u32 = 0;
    let mut len: u32 = 0;
    // SAFETY: size query with a null buffer is valid.
    let rc = unsafe {
        RegQueryValueExW(
            key,
            name.as_ptr(),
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
    // SAFETY: `buf` is writable for `got` bytes.
    let rc = unsafe {
        RegQueryValueExW(
            key,
            name.as_ptr(),
            std::ptr::null(),
            &mut ty,
            buf.as_mut_ptr().cast(),
            &mut got,
        )
    };
    if rc != ERROR_SUCCESS || ty != REG_SZ {
        return None;
    }
    let n = buf.iter().position(|&c| c == 0).unwrap_or(buf.len());
    Some(String::from_utf16_lossy(&buf[..n]))
}

fn write_run_value(key: HKEY, value: &str) -> io::Result<()> {
    let name = wide(VALUE_NAME);
    let val = wide(value);
    // SAFETY: both buffers are NUL-terminated; byte length includes the NUL.
    let rc = unsafe {
        RegSetValueExW(
            key,
            name.as_ptr(),
            0,
            REG_SZ,
            val.as_ptr().cast(),
            (val.len() * 2) as u32,
        )
    };
    if rc == ERROR_SUCCESS {
        Ok(())
    } else {
        Err(io::Error::from_raw_os_error(rc as i32))
    }
}

/// Command line registered under the Run key for `exe`.
pub fn autostart_command(exe: &Path) -> String {
    format!("\"{}\"", exe.display())
}

/// Whether the Run entry exists and launches `exe`.
pub fn autostart_enabled_for(exe: &Path) -> bool {
    let Ok(key) = open_run(KEY_QUERY_VALUE) else {
        return false;
    };
    read_run_value(key.0).is_some_and(|v| v.eq_ignore_ascii_case(&autostart_command(exe)))
}

/// Whether autostart is registered for the current executable.
pub fn autostart_enabled() -> bool {
    std::env::current_exe().is_ok_and(|exe| autostart_enabled_for(&exe))
}

/// Enable or disable the Run entry for `exe`.
pub fn set_autostart_for(exe: &Path, enabled: bool) -> Result<(), String> {
    let key = open_run(KEY_SET_VALUE | KEY_QUERY_VALUE).map_err(|e| format!("open Run key: {e}"))?;
    if enabled {
        write_run_value(key.0, &autostart_command(exe)).map_err(|e| format!("write Run value: {e}"))
    } else {
        let name = wide(VALUE_NAME);
        // SAFETY: `name` is NUL-terminated; deleting a missing value is fine.
        let rc = unsafe { RegDeleteValueW(key.0, name.as_ptr()) };
        if rc == ERROR_SUCCESS || rc == 2 {
            // 2 = ERROR_FILE_NOT_FOUND (already absent)
            Ok(())
        } else {
            Err(format!("delete Run value: {}", io::Error::from_raw_os_error(rc as i32)))
        }
    }
}

/// Enable or disable autostart for the current executable.
pub fn set_autostart(enabled: bool) -> Result<(), String> {
    let exe = std::env::current_exe().map_err(|e| format!("current_exe: {e}"))?;
    set_autostart_for(&exe, enabled)
}

/// Raw Run value (for diagnostics / test restore).
pub fn read_run_raw() -> Option<String> {
    open_run(KEY_QUERY_VALUE).ok().and_then(|k| read_run_value(k.0))
}

/// Write the raw Run value back (test restore).
pub fn write_run_raw(value: &str) -> Result<(), String> {
    let key = open_run(KEY_SET_VALUE).map_err(|e| format!("open Run key: {e}"))?;
    write_run_value(key.0, value).map_err(|e| format!("write Run value: {e}"))
}

/// Delete the Run value (test restore).
pub fn delete_run_raw() -> Result<(), String> {
    let key = open_run(KEY_SET_VALUE).map_err(|e| format!("open Run key: {e}"))?;
    let name = wide(VALUE_NAME);
    // SAFETY: `name` is NUL-terminated.
    let rc = unsafe { RegDeleteValueW(key.0, name.as_ptr()) };
    if rc == ERROR_SUCCESS || rc == 2 {
        Ok(())
    } else {
        Err(format!("delete Run value: {}", io::Error::from_raw_os_error(rc as i32)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn autostart_roundtrip_restores_previous_value() {
        let original = read_run_raw();
        let exe = std::env::current_exe().expect("current exe");
        set_autostart_for(&exe, true).expect("enable autostart");
        assert!(autostart_enabled_for(&exe));
        set_autostart_for(&exe, false).expect("disable autostart");
        assert!(!autostart_enabled_for(&exe));
        assert!(read_run_raw().is_none());
        match &original {
            Some(v) => write_run_raw(v).expect("restore run value"),
            None => delete_run_raw().expect("cleanup run value"),
        }
        assert_eq!(read_run_raw(), original);
    }
}

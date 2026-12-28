//! Windows shell integration: single instance, window activation,
//! AppUserModelID, process memory, local time and process supervision
//! (hidden spawn, job objects, stale-process sweep, port waits).

pub mod autostart;
pub mod clipboard;
pub mod dnsguard;
pub mod proc;
pub mod proxy;
pub mod tun;

use std::ffi::OsStr;
use std::os::windows::ffi::OsStrExt;
use windows_sys::Win32::Foundation::{
    CloseHandle, ERROR_ALREADY_EXISTS, GetLastError, HANDLE, HWND, SYSTEMTIME,
};
use windows_sys::Win32::System::ProcessStatus::{GetProcessMemoryInfo, PROCESS_MEMORY_COUNTERS};
use windows_sys::Win32::System::SystemInformation::GetLocalTime;
use windows_sys::Win32::System::Threading::{CreateMutexW, GetCurrentProcess};
use windows_sys::Win32::UI::Shell::SetCurrentProcessExplicitAppUserModelID;
use windows_sys::Win32::UI::WindowsAndMessaging::{
    FindWindowW, IsIconic, SW_RESTORE, SW_SHOW, SetForegroundWindow, ShowWindow,
};

fn wide(s: &str) -> Vec<u16> {
    OsStr::new(s).encode_wide().chain(std::iter::once(0)).collect()
}

/// Result of trying to become the single running instance.
pub enum SingleInstance {
    /// We own the mutex; keep the guard alive for the whole process lifetime.
    Owner(InstanceGuard),
    /// Another instance already owns the mutex.
    AlreadyRunning,
}

/// Owns the single-instance mutex handle; dropping it releases the name.
pub struct InstanceGuard {
    handle: HANDLE,
}

impl Drop for InstanceGuard {
    fn drop(&mut self) {
        // SAFETY: handle was returned by CreateMutexW and is still owned here.
        unsafe {
            CloseHandle(self.handle);
        }
    }
}

/// Create-or-open a named mutex. The first process becomes [`SingleInstance::Owner`];
/// later processes get [`SingleInstance::AlreadyRunning`].
pub fn acquire_single_instance(name: &str) -> std::io::Result<SingleInstance> {
    let name = wide(name);
    // SAFETY: `name` is a NUL-terminated UTF-16 buffer that outlives the call;
    // null attributes and initial-owner = TRUE are valid arguments.
    let handle = unsafe { CreateMutexW(std::ptr::null(), 1, name.as_ptr()) };
    if handle.is_null() {
        return Err(std::io::Error::last_os_error());
    }
    // SAFETY: GetLastError has no preconditions and is read immediately after the call.
    let last = unsafe { GetLastError() };
    if last == ERROR_ALREADY_EXISTS {
        // SAFETY: we hold a handle to the existing mutex; close our duplicate.
        unsafe {
            CloseHandle(handle);
        }
        Ok(SingleInstance::AlreadyRunning)
    } else {
        Ok(SingleInstance::Owner(InstanceGuard { handle }))
    }
}

/// Restore and foreground a top-level window by exact title.
/// Returns `false` when no such window exists.
pub fn activate_window(title: &str) -> bool {
    let title = wide(title);
    // SAFETY: `title` is a NUL-terminated UTF-16 buffer; null class name searches all classes.
    let hwnd: HWND = unsafe { FindWindowW(std::ptr::null(), title.as_ptr()) };
    if hwnd.is_null() {
        return false;
    }
    // SAFETY: `hwnd` is a live top-level window handle returned by FindWindowW.
    unsafe {
        if IsIconic(hwnd) != 0 {
            ShowWindow(hwnd, SW_RESTORE);
        } else {
            ShowWindow(hwnd, SW_SHOW);
        }
        SetForegroundWindow(hwnd);
    }
    true
}

/// Set the process-wide AppUserModelID (taskbar icon and grouping identity).
pub fn set_app_user_model_id(id: &str) -> bool {
    let id = wide(id);
    // SAFETY: `id` is a NUL-terminated UTF-16 buffer that outlives the call.
    unsafe { SetCurrentProcessExplicitAppUserModelID(id.as_ptr()) == 0 }
}

/// Process memory snapshot in MiB.
#[derive(Clone, Copy)]
pub struct MemoryStats {
    /// Resident working set.
    pub working_set_mb: f64,
    /// Private committed bytes (heap, stacks, private mappings).
    pub private_mb: f64,
}

/// Snapshot the current process's memory counters.
pub fn memory_stats() -> Option<MemoryStats> {
    // SAFETY: all-zero is a valid bit pattern for PROCESS_MEMORY_COUNTERS.
    let mut counters: PROCESS_MEMORY_COUNTERS = unsafe { std::mem::zeroed() };
    counters.cb = std::mem::size_of::<PROCESS_MEMORY_COUNTERS>() as u32;
    // SAFETY: GetCurrentProcess returns a valid pseudo handle; `counters` is
    // initialized and its `cb` field is set to its own size.
    let ok = unsafe { GetProcessMemoryInfo(GetCurrentProcess(), &mut counters, counters.cb) };
    if ok == 0 {
        None
    } else {
        const MIB: f64 = 1024.0 * 1024.0;
        Some(MemoryStats {
            working_set_mb: counters.WorkingSetSize as f64 / MIB,
            private_mb: counters.PagefileUsage as f64 / MIB,
        })
    }
}

/// Local wall-clock time formatted as `YYYY-MM-DD HH:MM:SS.mmm`.
pub fn local_timestamp() -> String {
    // SAFETY: GetLocalTime fills the provided SYSTEMTIME and cannot fail.
    let mut st: SYSTEMTIME = unsafe { std::mem::zeroed() };
    // SAFETY: `st` is a valid writable SYSTEMTIME.
    unsafe {
        GetLocalTime(&mut st);
    }
    format!(
        "{:04}-{:02}-{:02} {:02}:{:02}:{:02}.{:03}",
        st.wYear, st.wMonth, st.wDay, st.wHour, st.wMinute, st.wSecond, st.wMilliseconds
    )
}

/// Open an `https://` URL in the user's default browser (strict scheme allowlist).
pub fn open_url(url: &str) -> std::io::Result<()> {
    use std::os::windows::process::CommandExt;
    use std::process::{Command, Stdio};
    use windows_sys::Win32::System::Threading::CREATE_NO_WINDOW;

    let u = url.trim();
    if !u.starts_with("https://") || u.chars().any(|c| c.is_whitespace() || c.is_control()) {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "only clean https:// URLs are allowed",
        ));
    }
    Command::new("rundll32.exe")
        .args(["url.dll,FileProtocolHandler", u])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .creation_flags(CREATE_NO_WINDOW)
        .spawn()?;
    Ok(())
}

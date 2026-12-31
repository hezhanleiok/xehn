//! Process supervision primitives for sidecars.
//!
//! * [`Job`] — a Windows job object with `KILL_ON_JOB_CLOSE`: when the job handle
//!   is closed (explicit drop, process exit, or crash/abort) every process in
//!   the job is terminated, so a killed shell can never leave an orphan trusted
//!   to hold the mixed/API ports.
//! * [`spawn_hidden`] — spawn a console child without a window, with optional
//!   log redirection, attached to a fresh job.
//! * [`list_processes`] / [`kill_stale_by_name`] — snapshot-based stale sidecar
//!   sweep (the Rust counterpart of Go's `KillStaleCores`).

use std::fs::OpenOptions;
use std::io;
use std::os::windows::io::AsRawHandle;
use std::os::windows::process::CommandExt;
use std::path::Path;
use std::process::{Child, Command, Stdio};

use windows_sys::Win32::Storage::FileSystem::SYNCHRONIZE;

use windows_sys::Win32::Foundation::{CloseHandle, HANDLE, INVALID_HANDLE_VALUE};
use windows_sys::Win32::System::Diagnostics::ToolHelp::{
    CreateToolhelp32Snapshot, PROCESSENTRY32W, Process32FirstW, Process32NextW, TH32CS_SNAPPROCESS,
};
use windows_sys::Win32::System::JobObjects::{
    AssignProcessToJobObject, CreateJobObjectW, JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
    JOBOBJECT_EXTENDED_LIMIT_INFORMATION, JobObjectExtendedLimitInformation,
    SetInformationJobObject, TerminateJobObject,
};
use windows_sys::Win32::System::Threading::{
    CREATE_NO_WINDOW, DETACHED_PROCESS, GetCurrentProcess, INFINITE, OpenProcess,
    PROCESS_QUERY_LIMITED_INFORMATION, PROCESS_TERMINATE, TerminateProcess, WaitForSingleObject,
};

const WAIT_TIMEOUT: u32 = 0x102;

/// A Windows job object owning a sidecar process tree.
pub struct Job {
    handle: HANDLE,
}

// SAFETY: a job object handle is a kernel handle that may be used from any
// thread; all methods take `&self` and only call thread-safe Win32 APIs.
unsafe impl Send for Job {}
// SAFETY: see above — the handle can be shared across threads for assignment
// and termination.
unsafe impl Sync for Job {}

impl Job {
    /// Create an anonymous job configured to kill all members when the last
    /// handle closes (i.e. when this value is dropped or the process dies).
    pub fn new() -> io::Result<Self> {
        // SAFETY: null attributes/name is a valid request for an anonymous job.
        let handle = unsafe { CreateJobObjectW(std::ptr::null(), std::ptr::null()) };
        if handle.is_null() {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: all-zero is a valid bit pattern for this plain-old-data struct.
        let mut info: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = unsafe { std::mem::zeroed() };
        info.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        // SAFETY: `info` is initialized and its size is passed exactly; the job
        // handle is valid and owned by us.
        let ok = unsafe {
            SetInformationJobObject(
                handle,
                JobObjectExtendedLimitInformation,
                (&raw const info).cast(),
                std::mem::size_of::<JOBOBJECT_EXTENDED_LIMIT_INFORMATION>() as u32,
            )
        };
        if ok == 0 {
            let err = io::Error::last_os_error();
            // SAFETY: `handle` was created above and is not used afterwards.
            unsafe { CloseHandle(handle) };
            return Err(err);
        }
        Ok(Self { handle })
    }

    /// Assign an already-spawned child to this job. Its descendants inherit the
    /// job, so the whole tree dies with us.
    pub fn assign(&self, child: &Child) -> io::Result<()> {
        // SAFETY: both handles are valid: the job is owned by `self` and the
        // child handle comes from a live `Child`.
        let ok = unsafe { AssignProcessToJobObject(self.handle, child.as_raw_handle() as HANDLE) };
        if ok == 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(())
        }
    }

    /// Terminate every process currently in the job.
    pub fn terminate(&self, exit_code: u32) -> io::Result<()> {
        // SAFETY: `self.handle` is a valid job handle owned by `self`.
        let ok = unsafe { TerminateJobObject(self.handle, exit_code) };
        if ok == 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(())
        }
    }
}

impl Drop for Job {
    fn drop(&mut self) {
        // SAFETY: `self.handle` was created by CreateJobObjectW and is only
        // closed here once. With KILL_ON_JOB_CLOSE this also terminates members.
        unsafe { CloseHandle(self.handle) };
    }
}

/// Description of a hidden console child to spawn.
pub struct SpawnSpec<'a> {
    pub program: &'a Path,
    pub args: &'a [String],
    pub cwd: Option<&'a Path>,
    pub env: &'a [(String, String)],
    /// File the child's stdout and stderr are appended to (`None` = discard).
    pub log_path: Option<&'a Path>,
}

/// A spawned child together with the job that owns it.
pub struct Spawned {
    pub child: Child,
    pub job: Job,
    pub pid: u32,
}

/// Spawn `spec.program` with no console window, redirected output and a fresh
/// kill-on-close job.
pub fn spawn_hidden(spec: &SpawnSpec<'_>) -> io::Result<Spawned> {
    let mut cmd = Command::new(spec.program);
    cmd.args(spec.args);
    if let Some(cwd) = spec.cwd {
        cmd.current_dir(cwd);
    }
    for (key, value) in spec.env {
        cmd.env(key, value);
    }
    cmd.stdin(Stdio::null());
    if let Some(log_path) = spec.log_path {
        if let Some(parent) = log_path.parent() {
            let _ = std::fs::create_dir_all(parent);
        }
        let file = OpenOptions::new()
            .create(true)
            .append(true)
            .open(log_path)?;
        let err_file = file.try_clone()?;
        cmd.stdout(Stdio::from(file));
        cmd.stderr(Stdio::from(err_file));
    } else {
        cmd.stdout(Stdio::null());
        cmd.stderr(Stdio::null());
    }
    // Console programs launched from a GUI process must never flash a window.
    cmd.creation_flags(CREATE_NO_WINDOW);
    let child = cmd.spawn()?;
    let job = Job::new()?;
    job.assign(&child)?;
    let pid = child.id();
    Ok(Spawned { child, job, pid })
}

/// Open a process handle with the rights we need for liveness/termination.
fn open_process(pid: u32, access: u32) -> io::Result<HANDLE> {
    // SAFETY: OpenProcess with an explicit pid and access mask has no pointer
    // arguments; a null handle result is reported as an error.
    let handle = unsafe { OpenProcess(access, 0, pid) };
    if handle.is_null() {
        Err(io::Error::last_os_error())
    } else {
        Ok(handle)
    }
}

/// Whether `pid` still refers to a running process.
pub fn pid_alive(pid: u32) -> bool {
    match open_process(pid, PROCESS_QUERY_LIMITED_INFORMATION | SYNCHRONIZE) {
        Ok(handle) => {
            // SAFETY: `handle` is a valid process handle with query rights.
            let wait = unsafe { WaitForSingleObject(handle, 0) };
            // SAFETY: closing our own handle once.
            unsafe { CloseHandle(handle) };
            wait == WAIT_TIMEOUT
        }
        Err(_) => false,
    }
}

/// Terminate one process by pid.
pub fn kill_pid(pid: u32) -> io::Result<()> {
    let handle = open_process(pid, PROCESS_TERMINATE)?;
    // SAFETY: `handle` has PROCESS_TERMINATE access.
    let ok = unsafe { TerminateProcess(handle, 1) };
    let err = if ok == 0 {
        Some(io::Error::last_os_error())
    } else {
        None
    };
    // SAFETY: closing our own handle once.
    unsafe { CloseHandle(handle) };
    match err {
        Some(e) => Err(e),
        None => Ok(()),
    }
}

/// Snapshot of `(pid, exe name)` for every process in the system.
pub fn list_processes() -> io::Result<Vec<(u32, String)>> {
    // SAFETY: TH32CS_SNAPPROCESS with pid 0 snapshots all processes.
    let snap = unsafe { CreateToolhelp32Snapshot(TH32CS_SNAPPROCESS, 0) };
    if snap == INVALID_HANDLE_VALUE {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: all-zero is a valid initial value for PROCESSENTRY32W.
    let mut entry: PROCESSENTRY32W = unsafe { std::mem::zeroed() };
    entry.dwSize = std::mem::size_of::<PROCESSENTRY32W>() as u32;
    let mut out = Vec::new();
    // SAFETY: `snap` is a valid snapshot handle and `entry` is initialized with
    // its own size.
    let mut ok = unsafe { Process32FirstW(snap, &mut entry) };
    while ok != 0 {
        let len = entry
            .szExeFile
            .iter()
            .position(|&c| c == 0)
            .unwrap_or(entry.szExeFile.len());
        let name = String::from_utf16_lossy(&entry.szExeFile[..len]);
        out.push((entry.th32ProcessID, name));
        // SAFETY: same valid handles as above; Process32NextW advances the
        // iterator in `entry`.
        ok = unsafe { Process32NextW(snap, &mut entry) };
    }
    // SAFETY: closing the snapshot handle once.
    unsafe { CloseHandle(snap) };
    Ok(out)
}

/// Pid of every process whose exe name matches `name` (case-insensitive),
/// excluding `exclude_pid`.
pub fn find_pids_by_name(name: &str, exclude_pid: u32) -> Vec<u32> {
    let mut pids = Vec::new();
    if let Ok(list) = list_processes() {
        for (pid, exe) in list {
            if pid != exclude_pid && exe.eq_ignore_ascii_case(name) {
                pids.push(pid);
            }
        }
    }
    pids
}

/// Terminate stray processes by image name (Go: `KillStaleCores`). Returns how
/// many kills succeeded.
pub fn kill_stale_by_name(name: &str, exclude_pid: u32) -> usize {
    let mut killed = 0;
    for pid in find_pids_by_name(name, exclude_pid) {
        if kill_pid(pid).is_ok() {
            killed += 1;
        }
    }
    killed
}

/// Wait until no process answers on `127.0.0.1:port` (i.e. the port can be
/// bound) or `timeout` expires. Returns `true` when the port is free.
pub fn wait_port_free(port: u16, timeout: std::time::Duration) -> bool {
    use std::net::{SocketAddr, TcpListener};
    let addr = SocketAddr::from(([127, 0, 0, 1], port));
    let started = std::time::Instant::now();
    loop {
        if TcpListener::bind(addr).is_ok() {
            return true;
        }
        if started.elapsed() >= timeout {
            return false;
        }
        std::thread::sleep(std::time::Duration::from_millis(50));
    }
}

/// Whether `127.0.0.1:port` currently accepts connections.
pub fn port_accepts(port: u16) -> bool {
    use std::net::{SocketAddr, TcpStream};
    use std::time::Duration;
    let addr = SocketAddr::from(([127, 0, 0, 1], port));
    TcpStream::connect_timeout(&addr, Duration::from_millis(200)).is_ok()
}

/// Wait until something accepts on `127.0.0.1:port` or timeout expires.
pub fn wait_port_open(port: u16, timeout: std::time::Duration) -> bool {
    let started = std::time::Instant::now();
    loop {
        if port_accepts(port) {
            return true;
        }
        if started.elapsed() >= timeout {
            return false;
        }
        std::thread::sleep(std::time::Duration::from_millis(50));
    }
}

/// Spawn a detached, hidden helper that survives the caller (watchdog). Unlike
/// [`spawn_hidden`] the child is NOT placed in a kill-on-close job.
pub fn spawn_detached(program: &Path, args: &[String]) -> io::Result<u32> {
    let mut cmd = Command::new(program);
    cmd.args(args);
    cmd.stdin(Stdio::null());
    cmd.stdout(Stdio::null());
    cmd.stderr(Stdio::null());
    cmd.creation_flags(CREATE_NO_WINDOW | DETACHED_PROCESS);
    let child = cmd.spawn()?;
    Ok(child.id())
}

/// Block until `pid` exits. Returns `true` immediately when the process is
/// already gone.
pub fn wait_for_pid_exit(pid: u32) -> bool {
    let Ok(handle) = open_process(pid, SYNCHRONIZE) else {
        return true;
    };
    // SAFETY: `handle` is a valid handle with SYNCHRONIZE access.
    let wait = unsafe { WaitForSingleObject(handle, INFINITE) };
    // SAFETY: closing our own handle once.
    unsafe { CloseHandle(handle) };
    wait == 0
}

/// Whether the current process runs with an elevated (administrator) token.
pub fn is_elevated() -> bool {
    use windows_sys::Win32::Security::{
        GetTokenInformation, TOKEN_ELEVATION, TOKEN_QUERY, TokenElevation,
    };
    use windows_sys::Win32::System::Threading::OpenProcessToken;
    let mut token: HANDLE = std::ptr::null_mut();
    // SAFETY: `GetCurrentProcess` returns a pseudo handle; `token` is a valid
    // out pointer.
    let ok = unsafe { OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut token) };
    if ok == 0 {
        return false;
    }
    let mut elevation: TOKEN_ELEVATION = TOKEN_ELEVATION { TokenIsElevated: 0 };
    let mut len: u32 = std::mem::size_of::<TOKEN_ELEVATION>() as u32;
    // SAFETY: `elevation` is writable for `len` bytes and `token` is valid.
    let ok = unsafe {
        GetTokenInformation(
            token,
            TokenElevation,
            (&raw mut elevation).cast(),
            len,
            &mut len,
        )
    };
    // SAFETY: closing our token handle once.
    unsafe { CloseHandle(token) };
    ok != 0 && elevation.TokenIsElevated != 0
}

/// Relaunch the current executable with UAC elevation (`runas`).
/// Returns `true` when Windows accepted the launch (caller should exit so the
/// elevated process can acquire the single-instance mutex).
pub fn relaunch_elevated(args: &[&str]) -> bool {
    use windows_sys::Win32::UI::Shell::ShellExecuteW;
    use windows_sys::Win32::UI::WindowsAndMessaging::SW_SHOWNORMAL;

    let Ok(exe) = std::env::current_exe() else {
        return false;
    };
    let joined = args
        .iter()
        .map(|a| {
            if a.contains(' ') {
                format!("\"{a}\"")
            } else {
                (*a).to_string()
            }
        })
        .collect::<Vec<_>>()
        .join(" ");
    let to_wide = |s: &str| -> Vec<u16> { s.encode_utf16().chain(std::iter::once(0)).collect() };
    let verb = to_wide("runas");
    let file = to_wide(&exe.to_string_lossy());
    let params = to_wide(&joined);
    // SAFETY: all pointers reference valid null-terminated UTF-16 buffers for
    // the duration of ShellExecuteW.
    let h = unsafe {
        ShellExecuteW(
            std::ptr::null_mut(),
            verb.as_ptr(),
            file.as_ptr(),
            if joined.is_empty() {
                std::ptr::null()
            } else {
                params.as_ptr()
            },
            std::ptr::null(),
            SW_SHOWNORMAL,
        )
    };
    (h as isize) > 32
}

/// Wait until the named TUN adapter exists, is Up, and owns a default IPv4
/// route (mihomo creates the wintun adapter ~1 s after its API is ready).
/// Hidden helper; returns Ok once the routes are installed.
pub fn wait_tun_ready(name: &str, timeout: std::time::Duration) -> Result<(), String> {
    if name.is_empty() || name.contains('\'') {
        return Err("invalid adapter name".into());
    }
    let script = format!(
        "$ErrorActionPreference='SilentlyContinue'; $end=(Get-Date).AddMilliseconds({}); \
         do {{ $a=Get-NetAdapter -Name '{name}' -ErrorAction SilentlyContinue; \
         if ($a -and $a.Status -eq 'Up') {{ \
           $r=Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue | Where-Object {{ $_.InterfaceAlias -eq '{name}' }}; \
           if ($r) {{ exit 0 }} }}; \
         Start-Sleep -Milliseconds 250 }} while ((Get-Date) -lt $end); exit 1",
        timeout.as_millis()
    );
    let mut cmd = Command::new("powershell.exe");
    cmd.args(["-NoProfile", "-NonInteractive", "-Command", &script]);
    cmd.creation_flags(CREATE_NO_WINDOW);
    let out = cmd.output().map_err(|e| format!("wait tun: {e}"))?;
    if out.status.success() {
        Ok(())
    } else {
        Err(format!("TUN 适配器 {name} 在超时内未就绪"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;
    use std::time::Duration;

    #[test]
    fn pid_alive_and_kill_roundtrip() {
        let program = PathBuf::from(std::env::var("COMSPEC").unwrap_or_else(|_| r"C:/Windows/System32/cmd.exe".into()));
        let args = vec!["/c".to_string(), "ping -n 30 127.0.0.1 >nul".to_string()];
        let spec = SpawnSpec { program: &program, args: &args, cwd: None, env: &[], log_path: None };
        let mut sp = spawn_hidden(&spec).expect("spawn");
        let pid = sp.pid;
        println!("spawned pid {pid}");
        let list = list_processes().unwrap();
        println!("in list: {}", list.iter().any(|(p, _)| *p == pid));
        println!("alive: {}", pid_alive(pid));
        let h = open_process(pid, PROCESS_QUERY_LIMITED_INFORMATION).unwrap();
        // SAFETY: `h` is a live handle with SYNCHRONIZE access.
        let w = unsafe { WaitForSingleObject(h, 0) };
        println!("wait returned {w}");
        // SAFETY: closing our own handle once.
        unsafe { CloseHandle(h) };
        assert!(pid_alive(pid));
        kill_pid(pid).unwrap();
        std::thread::sleep(Duration::from_millis(300));
        assert!(!pid_alive(pid));
        let _ = sp.child.wait();
        let _ = sp.job;
    }
}

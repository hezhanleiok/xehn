//! Anti-replay filters (`common/replay` parity) and service registry / filemanager / pause / memory.

use std::any::{Any, TypeId};
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use parking_lot::{Mutex, RwLock};
use tokio::sync::{broadcast, Notify};

use crate::cancel::CancelToken;

/// Double-buffered TTL anti-replay filter (`common/replay.NewSimple` / `Cuckoo` parity).
pub struct ReplayFilter {
    interval: Duration,
    state: Mutex<ReplayState>,
}

struct ReplayState {
    last_swap: Instant,
    current: std::collections::HashSet<Vec<u8>>,
    previous: std::collections::HashSet<Vec<u8>>,
}

impl ReplayFilter {
    pub fn new(interval: Duration) -> Self {
        let interval = if interval.is_zero() {
            Duration::from_secs(60)
        } else {
            interval
        };
        Self {
            interval,
            state: Mutex::new(ReplayState {
                last_swap: Instant::now(),
                current: std::collections::HashSet::new(),
                previous: std::collections::HashSet::new(),
            }),
        }
    }

    /// Returns `true` if `token` is fresh (not seen within the active window) and records it;
    /// returns `false` if replayed.
    pub fn check(&self, token: &[u8]) -> bool {
        let now = Instant::now();
        let mut st = self.state.lock();
        let elapsed = now.saturating_duration_since(st.last_swap);
        if elapsed >= self.interval.saturating_mul(2) {
            st.current.clear();
            st.previous.clear();
            st.last_swap = now;
        } else if elapsed >= self.interval {
            let old_current = std::mem::take(&mut st.current);
            st.previous = old_current;
            st.last_swap = now;
        }
        if st.current.contains(token) || st.previous.contains(token) {
            return false;
        }
        st.current.insert(token.to_vec());
        true
    }
}

/// Type-safe dependency container (`sing/service.Registry` parity).
#[derive(Clone, Default)]
pub struct ServiceRegistry {
    map: Arc<RwLock<HashMap<TypeId, Arc<dyn Any + Send + Sync>>>>,
}

impl ServiceRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn insert<T: Send + Sync + 'static>(&self, service: Arc<T>) {
        self.map.write().insert(TypeId::of::<T>(), service);
    }

    pub fn get<T: Send + Sync + 'static>(&self) -> Option<Arc<T>> {
        self.map
            .read()
            .get(&TypeId::of::<T>())
            .cloned()
            .and_then(|any| any.downcast::<T>().ok())
    }
}

/// Cross-platform base/working/temp path resolver (`service/filemanager` parity + Windows drive detection `87c33f1`).
#[derive(Clone, Debug)]
pub struct FileManager {
    pub working_dir: PathBuf,
    pub temp_dir: PathBuf,
    pub default_uid: Option<u32>,
    pub default_gid: Option<u32>,
}

impl Default for FileManager {
    fn default() -> Self {
        Self {
            working_dir: std::env::current_dir().unwrap_or_else(|_| PathBuf::from(".")),
            temp_dir: std::env::temp_dir(),
            default_uid: None,
            default_gid: None,
        }
    }
}

impl FileManager {
    /// Returns `true` if `path` is an absolute Unix or Windows (`C:\` / `C:/` / `\\server\share`) path.
    pub fn is_absolute_cross_platform(path: &str) -> bool {
        if Path::new(path).is_absolute() || path.starts_with('/') || path.starts_with("\\\\") {
            return true;
        }
        let b = path.as_bytes();
        b.len() >= 3
            && b[0].is_ascii_alphabetic()
            && b[1] == b':'
            && (b[2] == b'\\' || b[2] == b'/')
    }

    pub fn base_path(&self, file_name: &str) -> PathBuf {
        if Self::is_absolute_cross_platform(file_name) {
            PathBuf::from(file_name)
        } else {
            self.working_dir.join(file_name)
        }
    }

    pub fn temp_path(&self, file_name: &str) -> PathBuf {
        if Self::is_absolute_cross_platform(file_name) {
            PathBuf::from(file_name)
        } else {
            self.temp_dir.join(file_name)
        }
    }
}

/// Race-free, cancellable device/network pause coordinator (`service/pause` + Hiddify `5dc452e`).
#[derive(Clone, Default)]
pub struct PauseManager {
    inner: Arc<PauseInner>,
}

#[derive(Default)]
struct PauseInner {
    counts: Mutex<(u32, u32)>, // (device_pause_count, network_pause_count)
    notify: Notify,
}

impl PauseManager {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn device_pause(&self) {
        self.inner.counts.lock().0 += 1;
    }

    pub fn device_wake(&self) {
        let unpaused = {
            let mut c = self.inner.counts.lock();
            c.0 = c.0.saturating_sub(1);
            c.0 == 0 && c.1 == 0
        };
        if unpaused {
            self.inner.notify.notify_waiters();
        }
    }

    pub fn network_pause(&self) {
        self.inner.counts.lock().1 += 1;
    }

    pub fn network_recover(&self) {
        let unpaused = {
            let mut c = self.inner.counts.lock();
            c.1 = c.1.saturating_sub(1);
            c.0 == 0 && c.1 == 0
        };
        if unpaused {
            self.inner.notify.notify_waiters();
        }
    }

    pub fn is_paused(&self) -> bool {
        let c = self.inner.counts.lock();
        c.0 > 0 || c.1 > 0
    }

    /// Waits without race conditions until unpaused or `cancel` is triggered (`5dc452e`).
    pub async fn wait_active(&self, cancel: &CancelToken) -> Result<(), String> {
        loop {
            let notified = self.inner.notify.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            if !self.is_paused() {
                return Ok(());
            }
            tokio::select! {
                _ = cancel.cancelled() => {
                    return Err(cancel.cause().unwrap_or_else(|| "cancelled".to_string()));
                }
                _ = notified => {}
            }
        }
    }
}

/// Broadcast event bus (`common/observable` parity).
#[derive(Clone)]
pub struct Observable<T: Clone + Send + 'static> {
    sender: broadcast::Sender<T>,
}

impl<T: Clone + Send + 'static> Observable<T> {
    pub fn new(capacity: usize) -> Self {
        let (sender, _) = broadcast::channel(capacity.max(16));
        Self { sender }
    }

    pub fn emit(&self, event: T) {
        let _ = self.sender.send(event);
    }

    pub fn subscribe(&self) -> broadcast::Receiver<T> {
        self.sender.subscribe()
    }
}

static MEMORY_LIMIT_BYTES: AtomicU64 = AtomicU64::new(0);

/// Sets an advisory process memory ceiling (`common/memory.SetLimit`, `20c6946`).
pub fn set_memory_limit_bytes(bytes: u64) {
    MEMORY_LIMIT_BYTES.store(bytes, Ordering::Release);
}

pub fn memory_limit_bytes() -> u64 {
    MEMORY_LIMIT_BYTES.load(Ordering::Acquire)
}

/// Queries approximate resident memory in bytes on Unix/macOS/Linux (`common/memory.Inuse` / `Total`).
pub fn resident_memory_bytes() -> u64 {
    #[cfg(target_os = "macos")]
    unsafe {
        let mut info: libc::mach_task_basic_info_data_t = std::mem::zeroed();
        let mut count = (std::mem::size_of::<libc::mach_task_basic_info_data_t>()
            / std::mem::size_of::<libc::natural_t>())
            as libc::mach_msg_type_number_t;
        #[allow(deprecated)]
        let kr = libc::task_info(
            libc::mach_task_self(),
            libc::MACH_TASK_BASIC_INFO,
            (&mut info as *mut libc::mach_task_basic_info_data_t).cast(),
            &mut count,
        );
        if kr == libc::KERN_SUCCESS {
            return info.resident_size;
        }
        0
    }
    #[cfg(any(target_os = "linux", target_os = "android"))]
    {
        if let Ok(statm) = std::fs::read_to_string("/proc/self/statm") {
            if let Some(rss_pages) = statm.split_whitespace().nth(1) {
                if let Ok(pages) = rss_pages.parse::<u64>() {
                    let page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) }.max(4096) as u64;
                    return pages.saturating_mul(page_size);
                }
            }
        }
        0
    }
    #[cfg(not(any(target_os = "macos", target_os = "linux", target_os = "android")))]
    {
        0
    }
}

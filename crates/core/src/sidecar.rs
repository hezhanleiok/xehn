//! Sidecar process supervision (mihomo / psiphon / helper processes).
//!
//! A [`Sidecar`] owns one child process tree inside a kill-on-close job
//! object (`xehnext_sys::proc::Job`), waits for a readiness probe before
//! reporting `Running`, and detects/recover from unexpected exits through
//! [`Sidecar::tick`] using a bounded restart policy (N restarts per sliding
//! window, then `Failed`).

use std::collections::VecDeque;
use std::path::PathBuf;
use std::process::Child;
use std::time::{Duration, Instant};

use xehnext_sys::proc::{
    Job, SpawnSpec, port_accepts, spawn_hidden, wait_port_free,
};
pub use xehnext_sys::proc::pid_alive;

use crate::http;

/// How the supervisor decides the child is ready to serve.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReadyProbe {
    /// Poll an HTTP URL until it answers 2xx/3xx (mihomo external-controller).
    Http { url: String },
    /// Poll a TCP address ("127.0.0.1:7890") until it accepts.
    Tcp { addr: String },
    /// Ready as soon as the process exists.
    Immediate,
}

/// Restart policy for unexpected exits.
#[derive(Clone, Debug)]
pub struct RestartPolicy {
    /// Maximum restarts allowed inside `window` before giving up.
    pub max_restarts: u32,
    /// Sliding window the restart counter is measured over.
    pub window: Duration,
}

impl Default for RestartPolicy {
    fn default() -> Self {
        Self {
            max_restarts: 3,
            window: Duration::from_secs(60),
        }
    }
}

/// Static description of a supervised program.
#[derive(Clone, Debug)]
pub struct SidecarSpec {
    /// Short identifier used in log lines ("mihomo", "helper").
    pub id: String,
    pub program: PathBuf,
    pub args: Vec<String>,
    pub cwd: Option<PathBuf>,
    /// Extra environment entries (e.g. `GOGC`, `GOMEMLIMIT`, `XEHN_RPC_TOKEN`).
    pub env: Vec<(String, String)>,
    /// File the child's stdout/stderr are appended to.
    pub log_path: Option<PathBuf>,
    pub ready: ReadyProbe,
    pub start_timeout: Duration,
    pub stop_timeout: Duration,
    pub restart: RestartPolicy,
    /// Local ports the child binds; checked free before spawning.
    pub ports: Vec<u16>,
}

impl SidecarSpec {
    pub fn new(id: &str, program: PathBuf) -> Self {
        Self {
            id: id.into(),
            program,
            args: Vec::new(),
            cwd: None,
            env: Vec::new(),
            log_path: None,
            ready: ReadyProbe::Immediate,
            start_timeout: Duration::from_secs(15),
            stop_timeout: Duration::from_secs(5),
            restart: RestartPolicy::default(),
            ports: Vec::new(),
        }
    }
}

/// Observable supervisor state.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum SidecarState {
    Stopped,
    Running { pid: u32 },
    Failed { reason: String },
}

/// Events returned by [`Sidecar::tick`] and `start`/`stop` callers.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum SidecarEvent {
    Started { pid: u32 },
    Exited { code: Option<i32> },
    Restarted { pid: u32, attempt: u32 },
    GaveUp { reason: String },
    Stopped,
}

struct RunningProc {
    child: Child,
    job: Job,
    pid: u32,
}

/// Supervisor for one sidecar program.
pub struct Sidecar {
    spec: SidecarSpec,
    state: SidecarState,
    proc: Option<RunningProc>,
    crash_times: VecDeque<Instant>,
    started_at: Option<Instant>,
}

impl Sidecar {
    pub fn new(spec: SidecarSpec) -> Self {
        Self {
            spec,
            state: SidecarState::Stopped,
            proc: None,
            crash_times: VecDeque::new(),
            started_at: None,
        }
    }

    pub fn spec(&self) -> &SidecarSpec {
        &self.spec
    }

    pub fn state(&self) -> &SidecarState {
        &self.state
    }

    pub fn pid(&self) -> Option<u32> {
        match self.state {
            SidecarState::Running { pid } => Some(pid),
            _ => None,
        }
    }

    pub fn uptime(&self) -> Option<Duration> {
        self.started_at.map(|t| t.elapsed())
    }

    /// True when we believe the child is running and the OS still agrees.
    pub fn is_running(&self) -> bool {
        match (&self.state, &self.proc) {
            (SidecarState::Running { pid }, Some(p)) => *pid == p.pid && pid_alive(p.pid),
            _ => false,
        }
    }

    fn ready_now(&self) -> bool {
        match &self.spec.ready {
            ReadyProbe::Immediate => true,
            ReadyProbe::Tcp { addr } => {
                if let Some((_, port)) = addr.rsplit_once(':') {
                    port.parse::<u16>().is_ok_and(port_accepts)
                } else {
                    false
                }
            }
            ReadyProbe::Http { url } => {
                let deadline = Instant::now() + Duration::from_millis(800);
                matches!(http::probe_url_direct(url, deadline), Ok(code) if http::is_ok_status(code))
            }
        }
    }

    /// Start the sidecar (idempotent: returns the pid when already running).
    /// Blocks until the readiness probe passes or `start_timeout` expires; on
    /// failure the child is killed and the state becomes `Failed`.
    pub fn start(&mut self, log: &mut dyn FnMut(&str)) -> Result<u32, String> {
        if let SidecarState::Running { pid } = self.state
            && self.is_running()
        {
            return Ok(pid);
        }
        if !self.spec.program.is_file() {
            let msg = format!("{}: binary not found: {}", self.spec.id, self.spec.program.display());
            self.state = SidecarState::Failed { reason: msg.clone() };
            return Err(msg);
        }
        // Nothing may still be listening on the child's ports.
        for &port in &self.spec.ports {
            if !wait_port_free(port, Duration::from_secs(3)) {
                let msg = format!("{}: port 127.0.0.1:{port} still in use", self.spec.id);
                self.state = SidecarState::Failed { reason: msg.clone() };
                return Err(msg);
            }
        }
        log(&format!(
            "{}: starting {} {}",
            self.spec.id,
            self.spec.program.display(),
            self.spec.args.join(" ")
        ));
        let spawned = spawn_hidden(&SpawnSpec {
            program: &self.spec.program,
            args: &self.spec.args,
            cwd: self.spec.cwd.as_deref(),
            env: &self.spec.env,
            log_path: self.spec.log_path.as_deref(),
        })
        .map_err(|e| {
            let msg = format!("{}: spawn failed: {e}", self.spec.id);
            self.state = SidecarState::Failed { reason: msg.clone() };
            msg
        })?;
        let pid = spawned.pid;
        self.proc = Some(RunningProc {
            child: spawned.child,
            job: spawned.job,
            pid,
        });
        let deadline = Instant::now() + self.spec.start_timeout;
        loop {
            // Bail out early when the child dies during startup.
            if let Some(p) = self.proc.as_mut() {
                match p.child.try_wait() {
                    Ok(Some(status)) => {
                        let code = status.code();
                        self.proc = None;
                        let msg = format!("{}: exited during startup (code {code:?})", self.spec.id);
                        self.state = SidecarState::Failed { reason: msg.clone() };
                        return Err(msg);
                    }
                    Ok(None) => {}
                    Err(e) => {
                        let msg = format!("{}: wait failed: {e}", self.spec.id);
                        self.kill_current();
                        self.state = SidecarState::Failed { reason: msg.clone() };
                        return Err(msg);
                    }
                }
            }
            if self.ready_now() {
                self.state = SidecarState::Running { pid };
                self.started_at = Some(Instant::now());
                log(&format!("{}: ready (pid {pid})", self.spec.id));
                return Ok(pid);
            }
            if Instant::now() >= deadline {
                let msg = format!(
                    "{}: not ready within {:?}",
                    self.spec.id, self.spec.start_timeout
                );
                self.kill_current();
                self.state = SidecarState::Failed { reason: msg.clone() };
                return Err(msg);
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    fn kill_current(&mut self) {
        if let Some(mut p) = self.proc.take() {
            // Terminating the job kills the whole tree; dropping the Job below
            // is a second guarantee (KILL_ON_JOB_CLOSE).
            let _ = p.job.terminate(1);
            let deadline = Instant::now() + self.spec.stop_timeout;
            loop {
                match p.child.try_wait() {
                    Ok(Some(_)) => break,
                    Ok(None) if Instant::now() < deadline => {
                        std::thread::sleep(Duration::from_millis(25));
                    }
                    _ => {
                        let _ = p.child.kill();
                        let _ = p.child.wait();
                        break;
                    }
                }
            }
        }
    }

    /// Stop the sidecar and wait for the process to exit. Idempotent.
    pub fn stop(&mut self, log: &mut dyn FnMut(&str)) {
        if self.proc.is_some() {
            log(&format!("{}: stopping", self.spec.id));
            self.kill_current();
        }
        self.started_at = None;
        self.state = SidecarState::Stopped;
    }

    /// Poll the child: detect unexpected exits, apply the restart policy.
    /// Call periodically (e.g. every 200 ms from the engine loop).
    pub fn tick(&mut self, log: &mut dyn FnMut(&str)) -> Vec<SidecarEvent> {
        let mut events = Vec::new();
        let (code, pid) = match self.proc.as_mut() {
            None => return events,
            Some(p) => match p.child.try_wait() {
                Ok(None) => return events,
                Ok(Some(status)) => (status.code(), p.pid),
                Err(e) => {
                    log(&format!("{}: wait failed: {e}", self.spec.id));
                    (None, p.pid)
                }
            },
        };
        self.proc = None;
        self.started_at = None;
        events.push(SidecarEvent::Exited { code });
        log(&format!(
            "{}: exited unexpectedly (pid {pid}, code {code:?})",
            self.spec.id
        ));
        let now = Instant::now();
        self.crash_times.push_back(now);
        while let Some(&front) = self.crash_times.front() {
            if now.duration_since(front) > self.spec.restart.window {
                self.crash_times.pop_front();
            } else {
                break;
            }
        }
        let attempt = self.crash_times.len() as u32;
        if attempt > self.spec.restart.max_restarts {
            let reason = format!(
                "{}: crashed {} times within {:?}, giving up",
                self.spec.id, attempt, self.spec.restart.window
            );
            log(&reason);
            self.state = SidecarState::Failed { reason: reason.clone() };
            events.push(SidecarEvent::GaveUp { reason });
            return events;
        }
        log(&format!(
            "{}: restarting (attempt {attempt}/{})",
            self.spec.id, self.spec.restart.max_restarts
        ));
        match self.start(log) {
            Ok(new_pid) => events.push(SidecarEvent::Restarted {
                pid: new_pid,
                attempt,
            }),
            Err(err) => {
                self.state = SidecarState::Failed { reason: err.clone() };
                events.push(SidecarEvent::GaveUp { reason: err });
            }
        }
        events
    }
}

impl Drop for Sidecar {
    fn drop(&mut self) {
        // Dropping the RunningProc closes the job handle, which terminates the
        // child tree because of KILL_ON_JOB_CLOSE.
        if let Some(mut p) = self.proc.take() {
            let _ = p.job.terminate(1);
            let _ = p.child.kill();
            let _ = p.child.wait();
        }
    }
}

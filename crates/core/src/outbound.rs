//! Unified outbound layer — the control plane only.
//!
//! Exits are enumerated ([`ExitKind`]: direct / warp / psiphon / mihomo), each
//! driven through an [`ExitDriver`] that knows how to start, stop, health
//! check and tick its own mechanism. [`OutboundManager`] owns the active exit:
//!
//! * `switch_to` is **idempotent** (switching to the healthy active exit is a
//!   no-op) and **transactional**: the previous exit is kept running until the
//!   target answers a health probe; on exhaustion of the retry budget the
//!   previous exit is re-verified (or restarted) and becomes active again —
//!   or the manager reports that no exit is usable.
//! * Every attempt is logged through the caller's log sink so the UI/日志 page
//!   shows exactly why a switch failed.

use std::time::{Duration, Instant};

/// The exits the client knows about.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum ExitKind {
    Direct,
    Warp,
    Psiphon,
    OpenVpn,
    Mihomo,
}

impl ExitKind {
    pub const ALL: [ExitKind; 5] = [
        ExitKind::Direct,
        ExitKind::Warp,
        ExitKind::Psiphon,
        ExitKind::OpenVpn,
        ExitKind::Mihomo,
    ];

    pub fn as_str(self) -> &'static str {
        match self {
            ExitKind::Direct => "direct",
            ExitKind::Warp => "warp",
            ExitKind::Psiphon => "psiphon",
            ExitKind::OpenVpn => "openvpn",
            ExitKind::Mihomo => "mihomo",
        }
    }

    pub fn label(self) -> &'static str {
        match self {
            ExitKind::Direct => "直连",
            ExitKind::Warp => "WARP",
            ExitKind::Psiphon => "Psiphon",
            ExitKind::OpenVpn => "OpenVPN",
            ExitKind::Mihomo => "Mihomo",
        }
    }
}

/// One outbound mechanism under the manager's control.
pub trait ExitDriver: Send {
    fn kind(&self) -> ExitKind;
    /// Whether this exit can be used at all right now (binary present, etc.).
    fn available(&mut self) -> Result<(), String>;
    /// Bring the exit up; `deadline` bounds the whole operation.
    fn start(&mut self, deadline: Instant, log: &mut dyn FnMut(&str)) -> Result<(), String>;
    /// Tear the exit down; must be idempotent.
    fn stop(&mut self, log: &mut dyn FnMut(&str));
    /// End-to-end data-plane probe; returns the measured latency in ms.
    fn health(&mut self, deadline: Instant) -> Result<u64, String>;
    fn is_running(&self) -> bool;
    /// Periodic housekeeping (crash restart etc.).
    fn tick(&mut self, log: &mut dyn FnMut(&str)) {
        let _ = log;
    }
    /// Current relay identifier for chained exits (OpenVPN), used for
    /// degradation memory and UI hints.
    fn current_relay(&self) -> Option<String> {
        None
    }
    /// Optional in-session throughput sample (bytes/sec) for degradation
    /// detection; `None` when the exit does not implement it.
    fn bandwidth(&mut self) -> Option<f64> {
        None
    }
    /// True when the exit's TUN adapter carries its own DNS server, so the
    /// host adapters' resolvers must NOT be rewritten (X-Core TUN).
    fn tun_self_dns(&self) -> bool {
        false
    }
}

/// Retry budget for `switch_to`.
#[derive(Clone, Copy, Debug)]
pub struct RetryPolicy {
    pub attempts: u32,
    /// Budget for one attempt (start + health together).
    pub per_attempt: Duration,
}

impl Default for RetryPolicy {
    fn default() -> Self {
        // WARP handshakes (WG/AWG/MASQUE) can exceed mihomo's 5 s outbound
        // dial timeout on a cold path, and one anycast endpoint can flap; four
        // attempts let the WARP exit rotate through candidate endpoints.
        Self {
            attempts: 4,
            per_attempt: Duration::from_secs(10),
        }
    }
}

/// Successful switch description.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SwitchReport {
    pub from: Option<ExitKind>,
    pub to: ExitKind,
    /// False when the target was already the healthy active exit.
    pub changed: bool,
    pub latency_ms: u64,
    pub attempts: u32,
}

/// Enumeration entry.
#[derive(Clone, Debug)]
pub struct ExitInfo {
    pub kind: ExitKind,
    pub available: Result<(), String>,
    pub running: bool,
    pub active: bool,
}

/// Health snapshot for one exit.
#[derive(Clone, Debug)]
pub struct HealthReport {
    pub kind: ExitKind,
    pub up: bool,
    pub detail: String,
    pub latency_ms: u64,
}

/// Control-plane manager over a set of exits.
pub struct OutboundManager {
    exits: Vec<Box<dyn ExitDriver>>,
    active: Option<ExitKind>,
    pub retry: RetryPolicy,
    history: Vec<(Instant, ExitKind, bool)>,
    max_history: usize,
}

impl OutboundManager {
    pub fn new(exits: Vec<Box<dyn ExitDriver>>, retry: RetryPolicy) -> Self {
        Self {
            exits,
            active: None,
            retry,
            history: Vec::new(),
            max_history: 64,
        }
    }

    pub fn active(&self) -> Option<ExitKind> {
        self.active
    }

    /// Most recent switch outcomes (newest last).
    pub fn history(&self) -> &[(Instant, ExitKind, bool)] {
        &self.history
    }

    fn record(&mut self, kind: ExitKind, ok: bool) {
        self.history.push((Instant::now(), kind, ok));
        if self.history.len() > self.max_history {
            self.history.remove(0);
        }
    }

    fn index_of(&self, kind: ExitKind) -> Option<usize> {
        self.exits.iter().position(|e| e.kind() == kind)
    }

    /// Enumerate every exit with availability, running and active flags.
    pub fn enumerate(&mut self) -> Vec<ExitInfo> {
        let active = self.active;
        self.exits
            .iter_mut()
            .map(|e| {
                let kind = e.kind();
                ExitInfo {
                    kind,
                    available: e.available(),
                    running: e.is_running(),
                    active: active == Some(kind),
                }
            })
            .collect()
    }

    /// Probe one exit's data plane (does not change the active exit).
    pub fn health(&mut self, kind: ExitKind, timeout: Duration) -> HealthReport {
        let Some(idx) = self.index_of(kind) else {
            return HealthReport {
                kind,
                up: false,
                detail: "unknown exit".into(),
                latency_ms: 0,
            };
        };
        let exit = &mut self.exits[idx];
        match exit.health(Instant::now() + timeout) {
            Ok(ms) => HealthReport {
                kind,
                up: true,
                detail: "ok".into(),
                latency_ms: ms,
            },
            Err(e) => HealthReport {
                kind,
                up: false,
                detail: e,
                latency_ms: 0,
            },
        }
    }

    /// Current relay id of `kind` (OpenVPN), if any.
    pub fn current_relay(&self, kind: ExitKind) -> Option<String> {
        self.exits
            .iter()
            .find(|e| e.kind() == kind)
            .and_then(|e| e.current_relay())
    }

    /// Whether exit `kind` provides its own TUN DNS server.
    pub fn tun_self_dns(&self, kind: ExitKind) -> bool {
        self.exits
            .iter()
            .find(|e| e.kind() == kind)
            .is_some_and(|e| e.tun_self_dns())
    }

    /// In-session throughput sample (bytes/sec) of `kind`, if supported.
    pub fn bandwidth(&mut self, kind: ExitKind) -> Option<f64> {
        self.exits
            .iter_mut()
            .find(|e| e.kind() == kind)
            .and_then(|e| e.bandwidth())
    }

    /// Switch the active exit to `target`.
    pub fn switch_to(
        &mut self,
        target: ExitKind,
        log: &mut dyn FnMut(&str),
    ) -> Result<SwitchReport, String> {
        let Some(tidx) = self.index_of(target) else {
            return Err(format!("unknown exit: {}", target.as_str()));
        };
        let prev = self.active;
        log(&format!(
            "switch {} -> {}",
            prev.map(|k| k.as_str()).unwrap_or("none"),
            target.as_str()
        ));
        // Availability gate (does not disturb the active exit).
        if let Err(err) = self.exits[tidx].available() {
            let msg = format!("{} unavailable: {err}", target.as_str());
            log(&msg);
            self.record(target, false);
            return Err(msg);
        }
        // Idempotent fast path: already active, running and healthy.
        if prev == Some(target) && self.exits[tidx].is_running() {
            let probe_deadline = Instant::now() + self.retry.per_attempt;
            if let Ok(ms) = self.exits[tidx].health(probe_deadline) {
                log(&format!(
                    "{} already active and healthy ({ms} ms)",
                    target.as_str()
                ));
                self.record(target, true);
                return Ok(SwitchReport {
                    from: prev,
                    to: target,
                    changed: false,
                    latency_ms: ms,
                    attempts: 0,
                });
            }
            log(&format!(
                "{} active but unhealthy, restarting",
                target.as_str()
            ));
            self.exits[tidx].stop(log);
        }
        let attempts = self.retry.attempts.max(1);
        let mut last_err = String::from("no attempt made");
        for attempt in 1..=attempts {
            let deadline = Instant::now() + self.retry.per_attempt;
            let start_res = if self.exits[tidx].is_running() {
                Ok(())
            } else {
                self.exits[tidx].start(deadline, log)
            };
            if let Err(err) = start_res {
                last_err = err;
                log(&format!(
                    "{} start failed (attempt {attempt}/{attempts}): {last_err}",
                    target.as_str()
                ));
                self.exits[tidx].stop(log);
                if target == ExitKind::OpenVpn && last_err.contains("AUTH_FAILED") {
                    break;
                }
                continue;
            }
            // Give the final health probe a small independent budget when `start`
            // already consumed most of `per_attempt` (common on OpenVPN TCP relays).
            let health_deadline = deadline.max(Instant::now() + Duration::from_secs(5));
            match self.exits[tidx].health(health_deadline) {
                Ok(ms) => {
                    // Target verified: now retire the previous exit.
                    if let Some(prev_kind) = prev
                        && prev_kind != target
                        && let Some(pidx) = self.index_of(prev_kind)
                    {
                        self.exits[pidx].stop(log);
                    }
                    self.active = Some(target);
                    self.record(target, true);
                    log(&format!(
                        "{} active ({ms} ms, attempt {attempt})",
                        target.as_str()
                    ));
                    return Ok(SwitchReport {
                        from: prev,
                        to: target,
                        changed: prev != Some(target),
                        latency_ms: ms,
                        attempts: attempt,
                    });
                }
                Err(err) => {
                    last_err = err;
                    log(&format!(
                        "{} health failed (attempt {attempt}/{attempts}): {last_err}",
                        target.as_str()
                    ));
                    self.exits[tidx].stop(log);
                }
            }
        }
        // Rollback: keep the previous exit serving if at all possible.
        let mut rollback = String::new();
        if let Some(prev_kind) = prev
            && prev_kind != target
            && let Some(pidx) = self.index_of(prev_kind)
        {
            let deadline = Instant::now() + self.retry.per_attempt;
            let restored = if self.exits[pidx].is_running() {
                self.exits[pidx].health(deadline).is_ok()
            } else {
                self.exits[pidx].start(deadline, log).is_ok()
                    && self.exits[pidx].health(deadline).is_ok()
            };
            if restored {
                self.active = Some(prev_kind);
                rollback = format!("; kept {}", prev_kind.as_str());
                log(&format!(
                    "switch failed, rolled back to {}",
                    prev_kind.as_str()
                ));
            } else {
                self.active = None;
                rollback = format!("; previous {} also unavailable", prev_kind.as_str());
                log(&format!(
                    "switch failed and {} could not be restored",
                    prev_kind.as_str()
                ));
            }
        } else {
            self.active = None;
        }
        self.record(target, false);
        Err(format!(
            "switch to {} failed after {attempts} attempt(s): {last_err}{rollback}",
            target.as_str()
        ))
    }

    /// Tear down every running exit and clear the active one (disconnect).
    pub fn disconnect(&mut self, log: &mut dyn FnMut(&str)) {
        for exit in self.exits.iter_mut() {
            if exit.is_running() {
                exit.stop(log);
            }
        }
        if let Some(kind) = self.active.take() {
            log(&format!("disconnected {}", kind.as_str()));
        }
    }

    /// Periodic tick for every exit (crash restarts etc.). Returns log lines
    /// produced by the exits.
    pub fn tick(&mut self, log: &mut dyn FnMut(&str)) {
        for exit in self.exits.iter_mut() {
            exit.tick(log);
        }
    }

    /// Shutdown path: stop everything unconditionally.
    pub fn shutdown(&mut self, log: &mut dyn FnMut(&str)) {
        self.disconnect(log);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{Arc, Mutex};

    /// Scriptable fake exit for control-plane tests.
    struct FakeExit {
        kind: ExitKind,
        available: Result<(), String>,
        running: bool,
        start_failures: u32,
        health_failures: u32,
        starts: Arc<Mutex<u32>>,
        stops: Arc<Mutex<u32>>,
    }

    impl FakeExit {
        fn new(
            kind: ExitKind,
            start_failures: u32,
            health_failures: u32,
        ) -> (Self, Arc<Mutex<u32>>, Arc<Mutex<u32>>) {
            let starts = Arc::new(Mutex::new(0));
            let stops = Arc::new(Mutex::new(0));
            (
                Self {
                    kind,
                    available: Ok(()),
                    running: false,
                    start_failures,
                    health_failures,
                    starts: starts.clone(),
                    stops: stops.clone(),
                },
                starts,
                stops,
            )
        }
    }

    impl ExitDriver for FakeExit {
        fn kind(&self) -> ExitKind {
            self.kind
        }
        fn available(&mut self) -> Result<(), String> {
            self.available.clone()
        }
        fn start(&mut self, _deadline: Instant, _log: &mut dyn FnMut(&str)) -> Result<(), String> {
            *self.starts.lock().unwrap() += 1;
            if self.start_failures > 0 {
                self.start_failures -= 1;
                return Err("start failed".into());
            }
            self.running = true;
            Ok(())
        }
        fn stop(&mut self, _log: &mut dyn FnMut(&str)) {
            if self.running {
                *self.stops.lock().unwrap() += 1;
            }
            self.running = false;
        }
        fn health(&mut self, _deadline: Instant) -> Result<u64, String> {
            if !self.running {
                return Err("not running".into());
            }
            if self.health_failures > 0 {
                self.health_failures -= 1;
                return Err("health failed".into());
            }
            Ok(7)
        }
        fn is_running(&self) -> bool {
            self.running
        }
    }

    fn manager(exits: Vec<FakeExit>) -> OutboundManager {
        OutboundManager::new(
            exits.into_iter().map(|e| Box::new(e) as Box<dyn ExitDriver>).collect(),
            RetryPolicy {
                attempts: 2,
                per_attempt: Duration::from_millis(50),
            },
        )
    }

    fn noop(_: &str) {}

    #[test]
    fn switch_is_idempotent_and_stops_previous_after_success() {
        let (a, _, a_stops) = FakeExit::new(ExitKind::Direct, 0, 0);
        let (b, _, _) = FakeExit::new(ExitKind::Mihomo, 0, 0);
        let mut m = manager(vec![a, b]);
        let r = m.switch_to(ExitKind::Direct, &mut noop).unwrap();
        assert!(r.changed);
        assert_eq!(m.active(), Some(ExitKind::Direct));
        // Second switch to the same exit: unchanged, no start attempt.
        let r = m.switch_to(ExitKind::Direct, &mut noop).unwrap();
        assert!(!r.changed);
        assert_eq!(r.attempts, 0);
        // Switching to another exit stops the old one only after the new one is healthy.
        m.switch_to(ExitKind::Mihomo, &mut noop).unwrap();
        assert_eq!(m.active(), Some(ExitKind::Mihomo));
        assert_eq!(*a_stops.lock().unwrap(), 1);
        // Disconnect stops everything.
        m.disconnect(&mut noop);
        assert_eq!(m.active(), None);
        m.tick(&mut noop);
    }

    #[test]
    fn retry_then_success() {
        let (a, starts, _) = FakeExit::new(ExitKind::Direct, 0, 0);
        let (b, b_starts, _) = FakeExit::new(ExitKind::Mihomo, 1, 1);
        let mut m = OutboundManager::new(
            vec![Box::new(a), Box::new(b)],
            RetryPolicy {
                attempts: 3,
                per_attempt: Duration::from_millis(50),
            },
        );
        let report = m.switch_to(ExitKind::Mihomo, &mut noop).unwrap();
        assert_eq!(report.attempts, 3);
        assert_eq!(*starts.lock().unwrap(), 0);
        assert!(*b_starts.lock().unwrap() >= 2);
    }

    #[test]
    fn failure_rolls_back_to_previous_exit() {
        let (a, _, _) = FakeExit::new(ExitKind::Direct, 0, 0);
        let (b, _, _) = FakeExit::new(ExitKind::Mihomo, 0, 5); // health always fails
        let mut m = manager(vec![a, b]);
        m.switch_to(ExitKind::Direct, &mut noop).unwrap();
        let err = m.switch_to(ExitKind::Mihomo, &mut noop).unwrap_err();
        assert!(err.contains("failed"), "{err}");
        assert!(err.contains("kept direct"), "{err}");
        assert_eq!(m.active(), Some(ExitKind::Direct));
        // History recorded one failure for Mihomo.
        assert!(m.history().iter().any(|(_, k, ok)| *k == ExitKind::Mihomo && !ok));
    }

    #[test]
    fn unavailable_exit_does_not_disturb_active() {
        let (a, _, _) = FakeExit::new(ExitKind::Direct, 0, 0);
        let (mut b, _, _) = FakeExit::new(ExitKind::Psiphon, 0, 0);
        b.available = Err("not configured".into());
        let mut m = manager(vec![a, b]);
        m.switch_to(ExitKind::Direct, &mut noop).unwrap();
        let err = m.switch_to(ExitKind::Psiphon, &mut noop).unwrap_err();
        assert!(err.contains("unavailable"));
        assert_eq!(m.active(), Some(ExitKind::Direct));
    }

    #[test]
    fn ten_switches_leave_only_the_active_exit_running() {
        let (a, _, _) = FakeExit::new(ExitKind::Direct, 0, 0);
        let (b, _, _) = FakeExit::new(ExitKind::Mihomo, 0, 0);
        let mut m = manager(vec![a, b]);
        for i in 0..10 {
            let target = if i % 2 == 0 {
                ExitKind::Mihomo
            } else {
                ExitKind::Direct
            };
            m.switch_to(target, &mut noop).unwrap();
            let running: Vec<ExitKind> = m
                .enumerate()
                .into_iter()
                .filter(|e| e.running)
                .map(|e| e.kind)
                .collect();
            assert_eq!(running, vec![target], "iteration {i}");
            assert_eq!(m.history().len(), i + 1);
        }
    }
}

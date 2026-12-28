//! Connection health guard: schedules periodic data-plane probes while a
//! session is up and counts consecutive failures so the engine thread can
//! rebuild a dead tunnel (Phase 5 self-healing).

use std::time::{Duration, Instant};

/// Pure state machine, independent of the probe itself (injectable for tests).
pub struct HealthGuard {
    interval: Duration,
    fail_threshold: u32,
    consecutive: u32,
    last_check: Option<Instant>,
}

impl HealthGuard {
    pub fn new(interval: Duration, fail_threshold: u32) -> Self {
        Self {
            interval,
            fail_threshold: fail_threshold.max(1),
            consecutive: 0,
            last_check: None,
        }
    }

    /// Whether a probe is due at `now` (first call arms the timer and returns
    /// false so the first probe happens one interval after connecting).
    pub fn should_check(&mut self, now: Instant) -> bool {
        match self.last_check {
            None => {
                self.last_check = Some(now);
                false
            }
            Some(last) => {
                if now.duration_since(last) >= self.interval {
                    self.last_check = Some(now);
                    true
                } else {
                    false
                }
            }
        }
    }

    /// Record one probe result. Returns `true` exactly when the consecutive
    /// failure count reaches the threshold (the caller should attempt recovery
    /// and then call [`reset`](Self::reset) or [`record`](Self::record)).
    pub fn record(&mut self, ok: bool) -> bool {
        if ok {
            self.consecutive = 0;
            false
        } else {
            self.consecutive += 1;
            // Fire exactly on the crossing so repeated failures do not re-trigger
            // while a recovery attempt is in flight.
            self.consecutive == self.fail_threshold
        }
    }

    /// Reset after a successful recovery / new session.
    pub fn reset(&mut self) {
        self.consecutive = 0;
        self.last_check = None;
    }

    pub fn consecutive_failures(&self) -> u32 {
        self.consecutive
    }
}

/// Sliding-window degradation report produced by [`SlidingHealth`].
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Degradation {
    pub total: u32,
    pub failures: u32,
    pub oks: u32,
    /// Fraction of successful probes inside the window (0.0..=1.0).
    pub ok_ratio: f64,
    /// True when every probe in the window failed (tunnel really dead).
    pub all_failed: bool,
}

/// Sliding-window health tracker for flaky exits (OpenVPN relays): unlike the
/// consecutive-failure [`HealthGuard`], a tunnel that alternates success and
/// timeout never reaches two consecutive failures, so it is judged on the
/// failure count and success ratio inside a time window instead.
pub struct SlidingHealth {
    window: Duration,
    min_samples: u32,
    min_failures: u32,
    min_ok_ratio: f64,
    samples: std::collections::VecDeque<(Instant, bool)>,
}

impl SlidingHealth {
    /// `min_samples`: minimum probes in the window before the ratio rule can
    /// fire. `min_failures`: absolute failure count that fires immediately.
    /// `min_ok_ratio`: success ratio below which the exit is degraded.
    pub fn new(
        window: Duration,
        min_samples: u32,
        min_failures: u32,
        min_ok_ratio: f64,
    ) -> Self {
        Self {
            window,
            min_samples: min_samples.max(1),
            min_failures: min_failures.max(1),
            min_ok_ratio: min_ok_ratio.clamp(0.0, 1.0),
            samples: std::collections::VecDeque::new(),
        }
    }

    /// Record one probe outcome at `now` and return a degradation report when
    /// the window currently violates the failure count or success-ratio rule.
    pub fn record(&mut self, now: Instant, ok: bool) -> Option<Degradation> {
        self.samples.push_back((now, ok));
        let cutoff = now.checked_sub(self.window);
        while let Some(&(at, _)) = self.samples.front() {
            match cutoff {
                Some(c) if at < c => {
                    self.samples.pop_front();
                }
                _ => break,
            }
        }
        let total = self.samples.len() as u32;
        if total == 0 {
            return None;
        }
        let oks = self.samples.iter().filter(|(_, ok)| *ok).count() as u32;
        let failures = total - oks;
        let ok_ratio = oks as f64 / total as f64;
        let degraded = failures >= self.min_failures
            || (total >= self.min_samples && ok_ratio < self.min_ok_ratio);
        if degraded {
            Some(Degradation {
                total,
                failures,
                oks,
                ok_ratio,
                all_failed: oks == 0 && total >= 2,
            })
        } else {
            None
        }
    }

    pub fn reset(&mut self) {
        self.samples.clear();
    }

    pub fn stats(&self) -> (u32, u32) {
        let total = self.samples.len() as u32;
        let oks = self.samples.iter().filter(|(_, ok)| *ok).count() as u32;
        (total, total - oks)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sliding_window_detects_intermittent_failures_and_recovers() {
        let mut w = SlidingHealth::new(Duration::from_secs(40), 4, 3, 0.6);
        let t0 = Instant::now();
        // Alternating ok/fail: the consecutive guard would never fire.
        assert!(w.record(t0, false).is_none());
        assert!(w.record(t0 + Duration::from_secs(8), true).is_none());
        assert!(w.record(t0 + Duration::from_secs(16), false).is_none());
        let deg = w.record(t0 + Duration::from_secs(24), false).expect("3 failures in window");
        assert_eq!((deg.total, deg.failures, deg.oks), (4, 3, 1));
        assert!(!deg.all_failed);
        assert!(deg.ok_ratio < 0.6);
        // A success does not clear the window while the ratio is still bad.
        assert!(w.record(t0 + Duration::from_secs(32), true).is_some());
        // Out-of-window failures age out: only the recent successes remain.
        let later = t0 + Duration::from_secs(80);
        assert!(w.record(later, true).is_none());
        assert!(w.record(later + Duration::from_secs(8), true).is_none());
        // Dead tunnel: every sample failed.
        w.reset();
        w.record(later, false);
        w.record(later + Duration::from_secs(8), false);
        let dead = w.record(later + Duration::from_secs(16), false).expect("dead");
        assert!(dead.all_failed);
        w.reset();
        assert_eq!(w.stats(), (0, 0));
    }

    #[test]
    fn sliding_window_ratio_rule_needs_min_samples() {
        let mut w = SlidingHealth::new(Duration::from_secs(40), 4, 5, 0.7);
        let t0 = Instant::now();
        assert!(w.record(t0, false).is_none());
        assert!(w.record(t0 + Duration::from_secs(8), true).is_none());
        // 1 of 2 failed but min_samples=4 not reached and failures < 5.
        assert!(w.record(t0 + Duration::from_secs(16), true).is_none());
        // 4 samples: 1 failure, 3 ok -> ratio 0.75 fine.
        assert!(w.record(t0 + Duration::from_secs(24), true).is_none());
        // 5th sample fails -> 2/5 = 0.6 < 0.7 -> degraded by ratio.
        let deg = w.record(t0 + Duration::from_secs(32), false).expect("ratio degraded");
        assert_eq!((deg.total, deg.failures), (5, 2));
    }

    #[test]
    fn probes_follow_interval_and_threshold_triggers_once() {
        let mut g = HealthGuard::new(Duration::from_secs(20), 2);
        let t0 = Instant::now();
        assert!(!g.should_check(t0)); // arms timer
        assert!(!g.should_check(t0 + Duration::from_secs(19)));
        assert!(g.should_check(t0 + Duration::from_secs(20)));
        assert!(!g.should_check(t0 + Duration::from_secs(25)));
        assert!(g.should_check(t0 + Duration::from_secs(40)));
        // Two consecutive failures reach the threshold.
        assert!(!g.record(false));
        assert_eq!(g.consecutive_failures(), 1);
        assert!(g.record(false));
        // An ok probe clears the streak.
        assert!(!g.record(false));
        assert!(!g.record(true));
        assert_eq!(g.consecutive_failures(), 0);
        assert!(!g.record(false));
        // reset() re-arms the timer for the next session.
        g.reset();
        assert_eq!(g.consecutive_failures(), 0);
        assert!(!g.should_check(t0 + Duration::from_secs(100)));
        assert!(g.should_check(t0 + Duration::from_secs(120)));
    }
}

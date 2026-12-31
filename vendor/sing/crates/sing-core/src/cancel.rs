//! Hierarchical cancellation token with optional cause (`context.WithCancelCause` + `CancellationToken`).

use std::sync::Arc;
use std::time::Duration;

use parking_lot::Mutex;
use tokio_util::sync::{CancellationToken, WaitForCancellationFuture};

/// Thread-safe, hierarchical async cancellation token with optional cancellation cause.
#[derive(Clone, Debug, Default)]
pub struct CancelToken {
    token: CancellationToken,
    cause: Arc<Mutex<Option<String>>>,
}

impl CancelToken {
    #[inline]
    pub fn new() -> Self {
        Self {
            token: CancellationToken::new(),
            cause: Arc::new(Mutex::new(None)),
        }
    }

    /// Creates a child token cancelled when either the parent or the child is cancelled.
    #[inline]
    pub fn child(&self) -> Self {
        Self {
            token: self.token.child_token(),
            cause: Arc::new(Mutex::new(None)),
        }
    }

    /// Spawns a timer that cancels a child token after `duration`.
    pub fn with_timeout(&self, duration: Duration) -> Self {
        let child = self.child();
        if !duration.is_zero() {
            let timer_target = child.clone();
            tokio::spawn(async move {
                tokio::select! {
                    _ = timer_target.cancelled() => {}
                    _ = tokio::time::sleep(duration) => {
                        timer_target.cancel_with_cause("deadline exceeded");
                    }
                }
            });
        }
        child
    }

    #[inline]
    pub fn cancel(&self) {
        self.token.cancel();
    }

    pub fn cancel_with_cause(&self, reason: impl Into<String>) {
        {
            let mut guard = self.cause.lock();
            if guard.is_none() {
                *guard = Some(reason.into());
            }
        }
        self.token.cancel();
    }

    #[inline]
    pub fn is_cancelled(&self) -> bool {
        self.token.is_cancelled()
    }

    #[inline]
    pub fn cancelled(&self) -> WaitForCancellationFuture<'_> {
        self.token.cancelled()
    }

    pub fn cause(&self) -> Option<String> {
        self.cause.lock().clone()
    }

    #[inline]
    pub fn inner(&self) -> &CancellationToken {
        &self.token
    }
}

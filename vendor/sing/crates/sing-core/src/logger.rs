//! Structured logger traits and username/password authentication (`common/logger` & `common/auth`).

use std::collections::HashMap;
use std::sync::Arc;

use subtle::ConstantTimeEq;

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u8)]
pub enum LogLevel {
    Trace = 0,
    Debug = 1,
    Info = 2,
    Warn = 3,
    Error = 4,
    Fatal = 5,
    Panic = 6,
}

/// Core logger interface (`common/logger.Logger` + `ContextLogger` parity).
pub trait Logger: Send + Sync + 'static {
    fn log(&self, level: LogLevel, conn_id: Option<u64>, message: &str);

    fn trace(&self, msg: &str) {
        self.log(LogLevel::Trace, None, msg);
    }
    fn debug(&self, msg: &str) {
        self.log(LogLevel::Debug, None, msg);
    }
    fn info(&self, msg: &str) {
        self.log(LogLevel::Info, None, msg);
    }
    fn warn(&self, msg: &str) {
        self.log(LogLevel::Warn, None, msg);
    }
    fn error(&self, msg: &str) {
        self.log(LogLevel::Error, None, msg);
    }
}

/// Zero-overhead no-op logger (`logger.NOP()`).
#[derive(Clone, Copy, Debug, Default)]
pub struct NopLogger;

impl Logger for NopLogger {
    #[inline]
    fn log(&self, _level: LogLevel, _conn_id: Option<u64>, _message: &str) {}
}

pub fn nop_logger() -> Arc<dyn Logger> {
    Arc::new(NopLogger)
}

/// Standard stderr logger filtered by minimum [`LogLevel`].
#[derive(Clone, Debug)]
pub struct StdLogger {
    pub min_level: LogLevel,
}

impl Default for StdLogger {
    fn default() -> Self {
        Self {
            min_level: LogLevel::Info,
        }
    }
}

impl Logger for StdLogger {
    fn log(&self, level: LogLevel, conn_id: Option<u64>, message: &str) {
        if level < self.min_level {
            return;
        }
        let tag = match level {
            LogLevel::Trace => "TRACE",
            LogLevel::Debug => "DEBUG",
            LogLevel::Info => "INFO",
            LogLevel::Warn => "WARN",
            LogLevel::Error => "ERROR",
            LogLevel::Fatal => "FATAL",
            LogLevel::Panic => "PANIC",
        };
        if let Some(id) = conn_id {
            eprintln!("[{tag}] [{id}] {message}");
        } else {
            eprintln!("[{tag}] {message}");
        }
    }
}

/// Multi-user credential entry (`auth.User`).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AuthUser {
    pub username: String,
    pub password: String,
}

/// Multi-password username/password verifier (`common/auth.Authenticator`), supporting
/// multiple passwords per username and constant-time comparison.
#[derive(Clone, Debug, Default)]
pub struct Authenticator {
    user_map: HashMap<String, Vec<Vec<u8>>>,
}

impl Authenticator {
    pub fn new<I>(users: I) -> Self
    where
        I: IntoIterator<Item = AuthUser>,
    {
        let mut user_map: HashMap<String, Vec<Vec<u8>>> = HashMap::new();
        for user in users {
            user_map
                .entry(user.username)
                .or_default()
                .push(user.password.into_bytes());
        }
        Self { user_map }
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.user_map.is_empty()
    }

    pub fn verify(&self, username: &str, password: &str) -> bool {
        let Some(candidates) = self.user_map.get(username) else {
            return false;
        };
        let pw_bytes = password.as_bytes();
        candidates.iter().any(|stored| {
            stored.len() == pw_bytes.len() && bool::from(stored.ct_eq(pw_bytes))
        })
    }

    pub fn users(&self) -> impl Iterator<Item = &str> {
        self.user_map.keys().map(String::as_str)
    }
}

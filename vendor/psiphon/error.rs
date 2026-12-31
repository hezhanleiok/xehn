use std::io;
use thiserror::Error;

pub const NO_ACTIVE_TUNNELS: &str = "no active tunnels";

#[derive(Debug, Error)]
pub enum PsiphonError {
    #[error("I/O error: {0}")]
    Io(#[from] io::Error),
    #[error("Config error: {0}")]
    Config(String),
    #[error("ServerEntry / AuthPackage error: {0}")]
    ServerEntry(String),
    #[error("Obfuscator error: {0}")]
    Obfuscator(String),
    #[error("Meek transport error: {0}")]
    Meek(String),
    #[error("SSH tunnel error: {0}")]
    Ssh(String),
    #[error("no active tunnels")]
    NoActiveTunnels,
}

impl From<PsiphonError> for io::Error {
    fn from(err: PsiphonError) -> Self {
        match err {
            PsiphonError::Io(e) => e,
            PsiphonError::NoActiveTunnels => {
                io::Error::new(io::ErrorKind::NotConnected, NO_ACTIVE_TUNNELS)
            }
            other => io::Error::other(other.to_string()),
        }
    }
}

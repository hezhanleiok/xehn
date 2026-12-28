//! Client wrapper for helper sidecars that speak the named-pipe JSON-RPC
//! protocol (`xehn.exe rpc-helper --pipe <name>`).
//!
//! Phase 3 uses it to prove the IPC + token handshake + env-injection path
//! end-to-end; Phase 7 can reuse it for a Go WARP helper process.

use std::collections::hash_map::RandomState;
use std::hash::{BuildHasher, Hasher};
use std::path::PathBuf;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde_json::Value;

use xehnext_ipc::{PipeClient, PipeServer, TOKEN_ENV};

use crate::sidecar::{ReadyProbe, Sidecar, SidecarEvent, SidecarSpec};

/// Generate a 32-hex-character handshake token from process/time entropy.
pub fn generate_token() -> String {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0);
    let mut h1 = RandomState::new().build_hasher();
    h1.write_u128(now);
    h1.write_u32(std::process::id());
    h1.write_usize(&h1 as *const _ as usize);
    let a = h1.finish();
    let mut h2 = RandomState::new().build_hasher();
    h2.write_u64(a);
    h2.write_u128(now.rotate_left(29));
    let b = h2.finish();
    format!("{a:016x}{b:016x}")
}

/// Supervised helper process plus its RPC client.
pub struct HelperRpc {
    sidecar: Sidecar,
    pipe_name: String,
    token: String,
    client: Option<PipeClient>,
}

impl HelperRpc {
    pub fn new(
        program: PathBuf,
        pipe_name: &str,
        token: &str,
        extra_env: Vec<(String, String)>,
    ) -> Self {
        let mut spec = SidecarSpec::new("helper", program);
        spec.args = vec![
            "rpc-helper".into(),
            "--pipe".into(),
            pipe_name.to_string(),
        ];
        let mut env = vec![(TOKEN_ENV.to_string(), token.to_string())];
        env.extend(extra_env);
        spec.env = env;
        spec.ready = ReadyProbe::Immediate;
        spec.start_timeout = Duration::from_secs(5);
        spec.stop_timeout = Duration::from_secs(3);
        Self {
            sidecar: Sidecar::new(spec),
            pipe_name: pipe_name.to_string(),
            token: token.to_string(),
            client: None,
        }
    }

    pub fn pid(&self) -> Option<u32> {
        self.sidecar.pid()
    }

    pub fn is_running(&self) -> bool {
        self.sidecar.is_running()
    }

    pub fn state(&self) -> &crate::sidecar::SidecarState {
        self.sidecar.state()
    }

    /// Start the helper and complete the pipe handshake. The shell owns the
    /// pipe (server side); the helper connects to it with the token from its
    /// environment.
    pub fn start(&mut self, log: &mut dyn FnMut(&str)) -> Result<(), String> {
        let pid = self.sidecar.start(log)?;
        let server = PipeServer::new(&self.pipe_name);
        let token = self.token.clone();
        let (tx, rx) = std::sync::mpsc::channel();
        let accept_thread = std::thread::spawn(move || {
            let _ = tx.send(server.accept(&token));
        });
        match rx.recv_timeout(Duration::from_secs(5)) {
            Ok(Ok(conn)) => {
                log(&format!("helper: handshake ok (helper pid {pid})"));
                self.client = Some(PipeClient::from_connection(conn, pid));
                let _ = accept_thread.join();
                Ok(())
            }
            Ok(Err(e)) => {
                let _ = accept_thread.join();
                self.sidecar.stop(log);
                Err(format!("helper: handshake failed: {e}"))
            }
            Err(_) => {
                self.sidecar.stop(log);
                Err("helper: handshake timed out".into())
            }
        }
    }

    /// Issue one JSON-RPC call.
    pub fn call(&mut self, method: &str, params: Value, timeout: Duration) -> Result<Value, String> {
        let Some(client) = self.client.as_mut() else {
            return Err("helper: not connected".into());
        };
        client
            .invoke(method, params, timeout)
            .map_err(|e| format!("helper rpc {method}: {e}"))
    }

    /// Ask the helper to exit cleanly, then stop/reap the process.
    pub fn shutdown(&mut self, log: &mut dyn FnMut(&str)) {
        if let Some(mut client) = self.client.take() {
            let _ = client.invoke("shutdown", Value::Null, Duration::from_secs(2));
        }
        self.sidecar.stop(log);
    }

    pub fn stop(&mut self, log: &mut dyn FnMut(&str)) {
        self.client = None;
        self.sidecar.stop(log);
    }

    /// Poll the helper process for crashes (invalidates the client on exit).
    pub fn tick(&mut self, log: &mut dyn FnMut(&str)) -> Vec<SidecarEvent> {
        let events = self.sidecar.tick(log);
        if events
            .iter()
            .any(|e| matches!(e, SidecarEvent::Exited { .. } | SidecarEvent::GaveUp { .. }))
        {
            self.client = None;
        }
        events
    }
}

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};
use std::time::{SystemTime, UNIX_EPOCH};

use parking_lot::Mutex;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct NoticeEvent {
    #[serde(rename = "noticeType")]
    pub notice_type: String,
    #[serde(rename = "data", default)]
    pub data: Map<String, Value>,
    #[serde(rename = "timestamp", default)]
    pub timestamp: String,
}

type RawNoticeCallback = Arc<dyn Fn(&[u8]) + Send + Sync>;
type EventListenerCallback = Arc<dyn Fn(&NoticeEvent) + Send + Sync>;

struct GlobalNoticeHub {
    next_id: AtomicU64,
    raw_writer: Mutex<Option<RawNoticeCallback>>,
    listeners: Mutex<HashMap<u64, EventListenerCallback>>,
}

static HUB: OnceLock<GlobalNoticeHub> = OnceLock::new();

fn hub() -> &'static GlobalNoticeHub {
    HUB.get_or_init(|| GlobalNoticeHub {
        next_id: AtomicU64::new(1),
        raw_writer: Mutex::new(None),
        listeners: Mutex::new(HashMap::new()),
    })
}

pub fn reset_notice_writer() {
    *hub().raw_writer.lock() = None;
}

pub fn set_notice_writer<F>(cb: F)
where
    F: Fn(&[u8]) + Send + Sync + 'static,
{
    *hub().raw_writer.lock() = Some(Arc::new(cb));
}

pub struct NoticeSubscription {
    id: u64,
}

impl Drop for NoticeSubscription {
    fn drop(&mut self) {
        hub().listeners.lock().remove(&self.id);
    }
}

pub fn subscribe_notices<F>(listener: F) -> NoticeSubscription
where
    F: Fn(&NoticeEvent) + Send + Sync + 'static,
{
    let id = hub().next_id.fetch_add(1, Ordering::Relaxed);
    hub().listeners.lock().insert(id, Arc::new(listener));
    NoticeSubscription { id }
}

pub fn notice_listener_count() -> usize {
    hub().listeners.lock().len()
}

fn rfc3339_millis_now() -> String {
    let dur = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    let secs = dur.as_secs();
    let millis = dur.subsec_millis();
    format!("{secs}.{millis:03}Z")
}

/// Escapes `.` and `:` as `\.` and `\:` matching `common.EscapeRedactIPAddressString` in
/// `psiphon-tunnel-core/psiphon/frontedMeekCDNScan.go`.
pub fn escape_redact_ip_string(ip: &str) -> String {
    ip.replace('.', r"\.").replace(':', r"\:")
}

pub fn emit_notice(notice_type: &str, data: Value, is_diagnostic: bool, emit_diagnostic: bool) {
    if is_diagnostic && !emit_diagnostic {
        return;
    }
    let data_map = match data {
        Value::Object(m) => m,
        _ => Map::new(),
    };
    let ev = NoticeEvent {
        notice_type: notice_type.to_string(),
        data: data_map,
        timestamp: rfc3339_millis_now(),
    };

    // Snapshot callbacks outside locks to guarantee zero lock-inversion deadlocks on Close().
    let raw_cb = hub().raw_writer.lock().clone();
    let event_cbs: Vec<EventListenerCallback> = hub().listeners.lock().values().cloned().collect();

    if let Some(w) = raw_cb
        && let Ok(mut line) = serde_json::to_vec(&ev)
    {
        line.push(b'\n');
        w(&line);
    }
    for cb in event_cbs {
        cb(&ev);
    }
}

pub fn emit_tunnels(count: usize) {
    emit_notice("Tunnels", json!({ "count": count }), false, true);
}

pub fn emit_active_tunnel(diagnostic_id: &str, protocol: &str, emit_diagnostic: bool) {
    emit_notice(
        "ActiveTunnel",
        json!({
            "diagnosticID": diagnostic_id,
            "protocol": protocol,
        }),
        true,
        emit_diagnostic,
    );
}

pub fn emit_cdn_fronting_scan_found(ip: &str, sni: &str, emit_diagnostic: bool) {
    let escaped_ip = escape_redact_ip_string(ip);
    let sni_label = if sni.is_empty() { "none" } else { sni };
    let msg = format!("cdn fronting scan found (ip: {escaped_ip}, sni: {sni_label})");
    emit_notice("Info", json!({ "message": msg }), true, emit_diagnostic);
}

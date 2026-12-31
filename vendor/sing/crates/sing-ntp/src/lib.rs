//! RFC 5905 Simple NTP v4 client and background clock offset service (`common/ntp` parity + `9779f53`).

use std::io;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use parking_lot::RwLock;
use rand::RngCore;
use sing_core::{CancelToken, Logger, PacketBuf, Socksaddr};
use sing_io::Dialer;

/// Seconds between NTP epoch (1900-01-01) and Unix epoch (1970-01-01).
pub const NTP_UNIX_EPOCH_DIFF_SECS: u64 = 2_208_988_800;
pub const DEFAULT_NTP_PORT: u16 = 123;
pub const DEFAULT_NTP_TIMEOUT: Duration = Duration::from_secs(5);
const MAX_STRATUM: u8 = 16;
const MAX_DISPERSION: Duration = Duration::from_secs(16);
const MAX_POLL_INTERVAL: Duration = Duration::from_secs(1 << 17);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum LeapIndicator {
    NoWarning = 0,
    AddSecond = 1,
    DelSecond = 2,
    NotInSync = 3,
}

impl LeapIndicator {
    fn from_u8(v: u8) -> Self {
        match v & 0x03 {
            0 => Self::NoWarning,
            1 => Self::AddSecond,
            2 => Self::DelSecond,
            _ => Self::NotInSync,
        }
    }
}

/// Q32.32 fixed-point NTP timestamp.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub struct NtpTimestamp(pub u64);

impl NtpTimestamp {
    pub fn from_system_time(t: SystemTime) -> Self {
        let unix = t.duration_since(UNIX_EPOCH).unwrap_or_default();
        let ntp_secs = unix.as_secs().wrapping_add(NTP_UNIX_EPOCH_DIFF_SECS);
        let frac = ((u128::from(unix.subsec_nanos()) << 32) + 500_000_000) / 1_000_000_000;
        Self((ntp_secs << 32) | (frac as u64 & 0xffff_ffff))
    }

    pub fn to_system_time(self) -> SystemTime {
        let ntp_secs = self.0 >> 32;
        let frac = self.0 & 0xffff_ffff;
        let nanos = ((u128::from(frac) * 1_000_000_000) >> 32) as u32;
        if ntp_secs >= NTP_UNIX_EPOCH_DIFF_SECS {
            UNIX_EPOCH + Duration::new(ntp_secs - NTP_UNIX_EPOCH_DIFF_SECS, nanos)
        } else {
            UNIX_EPOCH
        }
    }

    pub fn signed_diff_nanos(self, earlier: Self) -> i128 {
        let a_secs = (self.0 >> 32) as i128;
        let a_ns = (((self.0 & 0xffff_ffff) as i128) * 1_000_000_000) >> 32;
        let b_secs = (earlier.0 >> 32) as i128;
        let b_ns = (((earlier.0 & 0xffff_ffff) as i128) * 1_000_000_000) >> 32;
        (a_secs - b_secs) * 1_000_000_000 + (a_ns - b_ns)
    }
}

/// Parsed SNTP response (`ntp.Response` parity).
#[derive(Clone, Debug)]
pub struct NtpResponse {
    pub time: SystemTime,
    /// Signed clock offset in nanoseconds (`server_time - local_time`).
    pub clock_offset_nanos: i128,
    pub rtt: Duration,
    pub stratum: u8,
    pub reference_id: u32,
    pub reference_time: SystemTime,
    pub root_delay: Duration,
    pub root_dispersion: Duration,
    pub leap: LeapIndicator,
    pub kiss_code: String,
}

impl NtpResponse {
    pub fn validate(&self) -> io::Result<()> {
        if self.stratum == 0 {
            return Err(io::Error::other(format!(
                "kiss of death received: {}",
                self.kiss_code
            )));
        }
        if self.stratum >= MAX_STRATUM {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid stratum in NTP response",
            ));
        }
        if self.leap == LeapIndicator::NotInSync {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid leap second (unsynchronized)",
            ));
        }
        match self.time.duration_since(self.reference_time) {
            Ok(freshness) if freshness > MAX_POLL_INTERVAL => {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "server clock not fresh",
                ));
            }
            Err(_) => {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "invalid time reported",
                ));
            }
            Ok(_) => {}
        }
        if self.root_delay / 2 + self.root_dispersion > MAX_DISPERSION {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "invalid NTP dispersion",
            ));
        }
        Ok(())
    }

    pub fn adjusted_now(&self) -> SystemTime {
        apply_offset(SystemTime::now(), self.clock_offset_nanos)
    }
}

pub fn build_client_request_packet(random_xmit: u64) -> [u8; 48] {
    let mut pkt = [0u8; 48];
    // Leap = 3 (NotInSync), Version = 4, Mode = 3 (Client)
    pkt[0] = (3 << 6) | (4 << 3) | 3;
    pkt[40..48].copy_from_slice(&random_xmit.to_be_bytes());
    pkt
}

pub fn parse_server_response_packet(
    raw: &[u8],
    client_send: NtpTimestamp,
    client_recv: NtpTimestamp,
) -> io::Result<NtpResponse> {
    if raw.len() < 48 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "truncated NTP packet",
        ));
    }
    let li_vn_mode = raw[0];
    let stratum = raw[1];
    let root_delay_short = u32::from_be_bytes(raw[4..8].try_into().unwrap());
    let root_disp_short = u32::from_be_bytes(raw[8..12].try_into().unwrap());
    let ref_id = u32::from_be_bytes(raw[12..16].try_into().unwrap());
    let ref_ts = NtpTimestamp(u64::from_be_bytes(raw[16..24].try_into().unwrap()));
    let rec_ts = NtpTimestamp(u64::from_be_bytes(raw[32..40].try_into().unwrap()));
    let xmt_ts = NtpTimestamp(u64::from_be_bytes(raw[40..48].try_into().unwrap()));

    let org_ts = client_send;
    let dst_ts = client_recv;

    // rtt = max(0, (dst - org) - (xmt - rec))
    let total_ns = dst_ts.signed_diff_nanos(org_ts);
    let server_proc_ns = xmt_ts.signed_diff_nanos(rec_ts);
    let rtt_ns = (total_ns - server_proc_ns).max(0) as u64;

    // offset = ((rec - org) + (xmt - dst)) / 2
    let offset_ns = (rec_ts.signed_diff_nanos(org_ts) + xmt_ts.signed_diff_nanos(dst_ts)) / 2;

    let kiss_code = if stratum == 0 {
        let bytes = ref_id.to_be_bytes();
        if bytes.iter().all(|&b| (32..=126).contains(&b)) {
            String::from_utf8_lossy(&bytes).into_owned()
        } else {
            String::new()
        }
    } else {
        String::new()
    };

    Ok(NtpResponse {
        time: xmt_ts.to_system_time(),
        clock_offset_nanos: offset_ns,
        rtt: Duration::from_nanos(rtt_ns),
        stratum,
        reference_id: ref_id,
        reference_time: ref_ts.to_system_time(),
        root_delay: short_to_duration(root_delay_short),
        root_dispersion: short_to_duration(root_disp_short),
        leap: LeapIndicator::from_u8(li_vn_mode >> 6),
        kiss_code,
    })
}

fn short_to_duration(v: u32) -> Duration {
    let secs = u64::from(v >> 16);
    let nanos = ((u64::from(v & 0xffff) * 1_000_000_000) >> 16) as u32;
    Duration::new(secs, nanos)
}

fn apply_offset(base: SystemTime, offset_nanos: i128) -> SystemTime {
    if offset_nanos >= 0 {
        let secs = (offset_nanos / 1_000_000_000) as u64;
        let nanos = (offset_nanos % 1_000_000_000) as u32;
        base + Duration::new(secs, nanos)
    } else {
        let abs = (-offset_nanos) as u128;
        let secs = (abs / 1_000_000_000) as u64;
        let nanos = (abs % 1_000_000_000) as u32;
        base.checked_sub(Duration::new(secs, nanos)).unwrap_or(base)
    }
}

/// Performs a single async SNTP exchange over `dialer` (`ntp.Exchange` parity).
pub async fn exchange<D: Dialer + ?Sized>(
    cancel: &CancelToken,
    dialer: &D,
    mut server: Socksaddr,
) -> io::Result<NtpResponse> {
    if server.port == 0 {
        server.port = DEFAULT_NTP_PORT;
    }
    let conn = dialer.listen_packet(cancel, &server).await?;
    let mut rnd = [0u8; 8];
    rand::thread_rng().fill_bytes(&mut rnd);
    let req = build_client_request_packet(u64::from_be_bytes(rnd));
    let send_ts = NtpTimestamp::from_system_time(SystemTime::now());

    let fut = async {
        conn.write_packet(PacketBuf::from(&req[..]), &server).await?;
        let mut recv_buf = PacketBuf::with_size(128);
        let _ = conn.read_packet(&mut recv_buf).await?;
        let recv_ts = NtpTimestamp::from_system_time(SystemTime::now());
        let resp = parse_server_response_packet(recv_buf.bytes(), send_ts, recv_ts)?;
        resp.validate()?;
        Ok(resp)
    };

    let res = tokio::select! {
        _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "ntp cancelled")),
        r = tokio::time::timeout(DEFAULT_NTP_TIMEOUT, fut) => {
            r.map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "ntp timeout"))?
        }
    };
    let _ = conn.close().await;
    res
}

/// Background clock offset service (`ntp.Service` parity + non-blocking update `9779f53`).
pub struct TimeService {
    offset_nanos: RwLock<i128>,
    cancel: CancelToken,
}

impl TimeService {
    pub fn new() -> Arc<Self> {
        Arc::new(Self {
            offset_nanos: RwLock::new(0),
            cancel: CancelToken::new(),
        })
    }

    pub fn now(&self) -> SystemTime {
        apply_offset(SystemTime::now(), *self.offset_nanos.read())
    }

    pub fn offset_nanos(&self) -> i128 {
        *self.offset_nanos.read()
    }

    pub fn start_polling(
        self: &Arc<Self>,
        dialer: Arc<dyn Dialer>,
        server: Socksaddr,
        interval: Duration,
        logger: Arc<dyn Logger>,
    ) {
        let this = Arc::clone(self);
        let poll_interval = if interval.is_zero() {
            Duration::from_secs(1800)
        } else {
            interval
        };
        tokio::spawn(async move {
            loop {
                match exchange(&this.cancel, dialer.as_ref(), server.clone()).await {
                    Ok(resp) => {
                        *this.offset_nanos.write() = resp.clock_offset_nanos;
                    }
                    Err(e) => {
                        logger.warn(&format!("ntp sync failed ({server}): {e}"));
                    }
                }
                tokio::select! {
                    _ = this.cancel.cancelled() => break,
                    _ = tokio::time::sleep(poll_interval) => {}
                }
            }
        });
    }

    pub fn close(&self) {
        self.cancel.cancel();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_ntp_timestamp_and_packet_parse() {
        let t0 = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let ts0 = NtpTimestamp::from_system_time(t0);
        let roundtrip = ts0.to_system_time();
        let diff = roundtrip
            .duration_since(t0)
            .unwrap_or_else(|e| e.duration());
        assert!(diff < Duration::from_micros(5));

        let server_time = t0 + Duration::from_secs(2);
        let server_ts = NtpTimestamp::from_system_time(server_time);
        let mut raw = [0u8; 48];
        raw[0] = (4 << 3) | 4; // NoWarning (0), v4, Server
        raw[1] = 2; // Stratum 2
        raw[16..24].copy_from_slice(&server_ts.0.to_be_bytes());
        raw[32..40].copy_from_slice(&server_ts.0.to_be_bytes());
        raw[40..48].copy_from_slice(&server_ts.0.to_be_bytes());

        let resp = parse_server_response_packet(&raw, ts0, ts0).unwrap();
        resp.validate().unwrap();
        assert!((resp.clock_offset_nanos - 2_000_000_000).abs() < 5_000);
    }
}

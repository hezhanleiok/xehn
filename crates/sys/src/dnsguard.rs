//! Host DNS guard (Phase 5b, requires administrator): snapshot every adapter's
//! resolvers, point them at the tunnel-side resolver while TUN is active, and
//! restore the snapshot afterwards.
//!
//! Uses the DnsClient cmdlets (`Get-DnsClientServerAddress` /
//! `Set-DnsClientServerAddress`) driven by a helper command launched hidden,
//! captured as JSON in a snapshot file so a killed session can be repaired on
//! the next start (Go `dns-guard.json`). Everything here is elevation-gated by
//! the caller: without an elevated token the shell skips the guard and logs it
//! (same contract as the Go client).

use std::path::Path;

use serde::{Deserialize, Serialize};

/// Default TUN-side resolver addresses (non-local peers inside the TUN
/// subnets; `.1` is the host itself so it must be `.2`).
pub const TUN_DNS_V4: &str = "198.18.0.2";
pub const TUN_DNS_V6: &str = "fdfe:dcba:9876::2";

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct AdapterDns {
    pub index: u32,
    pub alias: String,
    #[serde(default)]
    pub v4: Vec<String>,
    #[serde(default)]
    pub v6: Vec<String>,
    /// Adapter was Up when the snapshot was taken (only Up adapters are
    /// guarded and restored; old snapshots without the field default to true).
    #[serde(default = "default_true")]
    pub up: bool,
}

fn default_true() -> bool {
    true
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct DnsGuardSnapshot {
    pub resolver: String,
    pub adapters: Vec<AdapterDns>,
}

/// Save a snapshot file.
pub fn save_snapshot(path: &Path, snap: &DnsGuardSnapshot) -> Result<(), String> {
    let json = serde_json::to_vec_pretty(snap).map_err(|e| format!("encode dns snapshot: {e}"))?;
    if let Some(parent) = path.parent() {
        let _ = std::fs::create_dir_all(parent);
    }
    // Write to a temp file then rename so a crash mid-write cannot leave a
    // truncated snapshot that would make restore impossible.
    let tmp = path.with_extension("json.tmp");
    std::fs::write(&tmp, &json).map_err(|e| format!("write {}: {e}", tmp.display()))?;
    std::fs::rename(&tmp, path).map_err(|e| format!("rename {}: {e}", path.display()))
}

/// Load a snapshot file if present.
pub fn load_snapshot(path: &Path) -> Option<DnsGuardSnapshot> {
    let raw = std::fs::read(path).ok()?;
    serde_json::from_slice(&raw).ok()
}

#[cfg(windows)]
mod win {
    use super::*;
    use std::net::{Ipv4Addr, Ipv6Addr};

    use windows_sys::Win32::NetworkManagement::IpHelper::{
        ConvertInterfaceIndexToLuid, ConvertInterfaceLuidToGuid, GetAdaptersAddresses,
        SetInterfaceDnsSettings, DNS_INTERFACE_SETTINGS, DNS_INTERFACE_SETTINGS_VERSION1,
        DNS_SETTING_IPV6, DNS_SETTING_NAMESERVER, GAA_FLAG_INCLUDE_ALL_INTERFACES,
        GAA_FLAG_SKIP_ANYCAST, GAA_FLAG_SKIP_MULTICAST, IP_ADAPTER_ADDRESSES_LH,
    };
    use windows_sys::Win32::NetworkManagement::Ndis::{IfOperStatusUp, NET_LUID_LH};
    use windows_sys::Win32::Networking::WinSock::{AF_INET, AF_INET6, AF_UNSPEC};

    fn wide(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(std::iter::once(0)).collect()
    }

    fn alias_skipped(alias: &str) -> bool {
        let a = alias.to_ascii_lowercase();
        [
            "loopback",
            "xehn",
            "wintun",
            "meta",
            "tailscale",
            "zerotier",
            "wfp",
            "lightweight",
            "filter",
            "native mac",
            "scheduler",
            "pseudo",
        ]
        .iter()
        .any(|k| a.contains(k))
    }

    /// Only real network interfaces carry resolvers that matter for host DNS.
    /// GetAdaptersAddresses also lists WFP / QoS filter pseudo-adapters that
    /// reject DNS configuration; IfType separates them from Ethernet (6),
    /// IEEE 802.11 (71), PPP (23), WWAN (243/244), WiMAX (237) and tunnels (131).
    fn iftype_relevant(if_type: u32) -> bool {
        // Exclude tunnel pseudo-adapters (131) so we never hijack VPN/virtual tunnels.
        matches!(if_type, 6 | 71 | 23 | 243 | 244 | 237)
    }

    /// Snapshot every non-virtual adapter's current DNS server lists via
    /// `GetAdaptersAddresses` (no external helper process: runs in ~10 ms).
    pub fn snapshot_adapters() -> Result<Vec<AdapterDns>, String> {
        let flags =
            GAA_FLAG_INCLUDE_ALL_INTERFACES | GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST;
        let mut size: u32 = 16 * 1024;
        let mut buf: Vec<u8> = Vec::new();
        let mut ok = false;
        for _ in 0..4 {
            buf.resize(size as usize, 0);
            // SAFETY: buf has `size` bytes and the out-size pointer is valid.
            let rc = unsafe {
                GetAdaptersAddresses(
                    AF_UNSPEC as u32,
                    flags,
                    std::ptr::null(),
                    buf.as_mut_ptr() as *mut IP_ADAPTER_ADDRESSES_LH,
                    &mut size,
                )
            };
            if rc == 0 {
                ok = true;
                break;
            }
            // ERROR_BUFFER_OVERFLOW = 111: `size` now holds the required size.
            if rc != 111 {
                return Err(format!("GetAdaptersAddresses failed ({rc})"));
            }
            if buf.len() >= 4 * 1024 * 1024 {
                return Err("GetAdaptersAddresses: adapter table too large".into());
            }
        }
        if !ok {
            return Err("GetAdaptersAddresses: buffer too small".into());
        }
        let mut out: Vec<AdapterDns> = Vec::new();
        let mut cur = buf.as_ptr() as *const IP_ADAPTER_ADDRESSES_LH;
        while !cur.is_null() {
            // SAFETY: linked list nodes live inside `buf` until the next call.
            let a = unsafe { &*cur };
            // SAFETY: FriendlyName is a NUL-terminated UTF-16 string owned by the buffer.
            let alias = unsafe { wide_ptr_to_string(a.FriendlyName) };
            // SAFETY: union accessor for the IfIndex member.
            let index = unsafe { a.Anonymous1.Anonymous.IfIndex };
            let up = a.OperStatus == IfOperStatusUp;
            if index != 0
                && !alias.is_empty()
                && !alias_skipped(&alias)
                && iftype_relevant(a.IfType)
            {
                let mut v4 = Vec::new();
                let mut v6 = Vec::new();
                let mut dns = a.FirstDnsServerAddress;
                while !dns.is_null() {
                    // SAFETY: DNS server list nodes are valid while `buf` is alive.
                    let d = unsafe { &*dns };
                    let sa = d.Address;
                    if !sa.lpSockaddr.is_null() && sa.iSockaddrLength >= 2 {
                        // SAFETY: lpSockaddr points to iSockaddrLength readable bytes.
                        let bytes = unsafe {
                            std::slice::from_raw_parts(
                                sa.lpSockaddr as *const u8,
                                sa.iSockaddrLength as usize,
                            )
                        };
                        let family = u16::from_ne_bytes([bytes[0], bytes[1]]);
                        if family == AF_INET as u16 && bytes.len() >= 8 {
                            let ip = Ipv4Addr::new(bytes[4], bytes[5], bytes[6], bytes[7]);
                            let s = ip.to_string();
                            if !v4.contains(&s) {
                                v4.push(s);
                            }
                        } else if family == AF_INET6 as u16 && bytes.len() >= 24 {
                            let mut oct = [0u8; 16];
                            oct.copy_from_slice(&bytes[8..24]);
                            let ip = Ipv6Addr::from(oct);
                            let s = ip.to_string();
                            if !v6.contains(&s) {
                                v6.push(s);
                            }
                        }
                    }
                    dns = d.Next;
                }
                out.push(AdapterDns {
                    index,
                    alias,
                    v4,
                    v6,
                    up,
                });
            }
            cur = a.Next;
        }
        Ok(out)
    }

    unsafe fn wide_ptr_to_string(p: *const u16) -> String {
        if p.is_null() {
            return String::new();
        }
        let mut len = 0usize;
        // SAFETY: the pointer comes from GetAdaptersAddresses and is NUL-terminated.
        unsafe {
            while *p.add(len) != 0 {
                len += 1;
                if len > 512 {
                    break;
                }
            }
            String::from_utf16_lossy(std::slice::from_raw_parts(p, len))
        }
    }

    fn adapter_guid(index: u32) -> Result<windows_sys::core::GUID, String> {
        let mut luid = NET_LUID_LH::default();
        // SAFETY: valid out-pointer for the duration of the call.
        let rc = unsafe { ConvertInterfaceIndexToLuid(index, &mut luid) };
        if rc != 0 {
            return Err(format!("ConvertInterfaceIndexToLuid({index}) failed ({rc})"));
        }
        // SAFETY: zero-initialized GUID output struct.
        let mut guid: windows_sys::core::GUID = unsafe { std::mem::zeroed() };
        // SAFETY: `luid` is initialized and `guid` is a valid out-pointer.
        let rc = unsafe { ConvertInterfaceLuidToGuid(&luid, &mut guid) };
        if rc != 0 {
            return Err(format!("ConvertInterfaceLuidToGuid({index}) failed ({rc})"));
        }
        Ok(guid)
    }

    /// Replace one family's resolver list on an adapter via the IP Helper API.
    /// An empty list resets that family to automatic.
    fn apply_family(
        guid: windows_sys::core::GUID,
        v6: bool,
        servers: &[String],
    ) -> Result<(), String> {
        let mut s = DNS_INTERFACE_SETTINGS::default();
        s.Version = DNS_INTERFACE_SETTINGS_VERSION1;
        s.Flags = (DNS_SETTING_NAMESERVER | if v6 { DNS_SETTING_IPV6 } else { 0 }) as u64;
        let joined = servers.join(" ");
        let w = if joined.is_empty() {
            None
        } else {
            Some(wide(&joined))
        };
        s.NameServer = w
            .as_ref()
            .map(|v| v.as_ptr() as *mut u16)
            .unwrap_or(std::ptr::null_mut());
        // SAFETY: the settings struct and the wide string live for the call.
        let rc = unsafe { SetInterfaceDnsSettings(guid, &s) };
        if rc != 0 {
            return Err(format!(
                "SetInterfaceDnsSettings({}, v6={v6}) failed ({rc})",
                servers.join(",")
            ));
        }
        Ok(())
    }

    pub fn apply_adapter(index: u32, v4: &[String], v6: &[String]) -> Result<(), String> {
        let guid = adapter_guid(index)?;
        apply_family(guid, false, v4)?;
        apply_family(guid, true, v6)?;
        Ok(())
    }

    pub fn apply_adapter_family(index: u32, v6: bool, servers: &[String]) -> Result<(), String> {
        let guid = adapter_guid(index)?;
        apply_family(guid, v6, servers)
    }
}

#[cfg(not(windows))]
pub fn snapshot_adapters() -> Result<Vec<AdapterDns>, String> {
    Ok(Vec::new())
}

#[cfg(windows)]
pub fn snapshot_adapters() -> Result<Vec<AdapterDns>, String> {
    win::snapshot_adapters()
}

/// Adapters that actually have resolvers configured (physical LAN/Wi-Fi).
/// Virtual pseudo-adapters (Wi-Fi Direct "本地连接* N", WFP filters) report
/// Up but have no DNS configuration and reject read-back, so they must not
/// be guarded or restored.
fn adapter_has_resolvers(a: &AdapterDns) -> bool {
    a.up && (!a.v4.is_empty() || !a.v6.is_empty())
}

/// Point every Up adapter's IPv4 resolver at `resolver_v4` (198.18.0.2) and
/// IPv6 resolver at `resolver_v6` (fdfe:dcba:9876::2), persist the snapshot,
/// then read back to verify. Any failure rolls the snapshot back. Caller must
/// be elevated.
pub fn guard_dns(
    resolver_v4: &str,
    resolver_v6: &str,
    snapshot_path: &Path,
) -> Result<usize, String> {
    let adapters = snapshot_adapters()?;
    if adapters.is_empty() {
        return Err("未找到可设置的网络适配器".into());
    }
    let snap = DnsGuardSnapshot {
        resolver: resolver_v4.to_string(),
        adapters: adapters.clone(),
    };
    save_snapshot(snapshot_path, &snap)?;
    let v4 = vec![resolver_v4.to_string()];
    let v6 = vec![resolver_v6.to_string()];
    let mut guarded: Vec<&AdapterDns> = Vec::new();
    let mut count = 0usize;
    #[cfg(windows)]
    for a in adapters.iter().filter(|a| adapter_has_resolvers(a)) {
        if !a.v4.is_empty() {
            if let Err(e) = win::apply_adapter_family(a.index, false, &v4) {
                for g in &guarded {
                    if !g.v4.is_empty() {
                        let _ = win::apply_adapter_family(g.index, false, &g.v4);
                    }
                    if !g.v6.is_empty() {
                        let _ = win::apply_adapter_family(g.index, true, &g.v6);
                    }
                }
                let _ = std::fs::remove_file(snapshot_path);
                return Err(format!("设置适配器 {} IPv4 DNS 失败: {e}", a.alias));
            }
        }
        if !a.v6.is_empty() {
            if let Err(e) = win::apply_adapter_family(a.index, true, &v6) {
                if !a.v4.is_empty() {
                    let _ = win::apply_adapter_family(a.index, false, &a.v4);
                }
                for g in &guarded {
                    if !g.v4.is_empty() {
                        let _ = win::apply_adapter_family(g.index, false, &g.v4);
                    }
                    if !g.v6.is_empty() {
                        let _ = win::apply_adapter_family(g.index, true, &g.v6);
                    }
                }
                let _ = std::fs::remove_file(snapshot_path);
                return Err(format!("设置适配器 {} IPv6 DNS 失败: {e}", a.alias));
            }
        }
        guarded.push(a);
        count += 1;
    }
    if count == 0 {
        let _ = std::fs::remove_file(snapshot_path);
        return Err("未找到已配置 DNS 的在线适配器".into());
    }
    // Read-back verification: only check the address families we actually modified.
    let after = snapshot_adapters().unwrap_or_default();
    for a in &guarded {
        let Some(b) = after.iter().find(|b| b.index == a.index) else {
            let _ = restore_dns(snapshot_path);
            return Err(format!("适配器 {} 回读失败", a.alias));
        };
        if (!a.v4.is_empty() && b.v4 != v4) || (!a.v6.is_empty() && b.v6 != v6) {
            let _ = restore_dns(snapshot_path);
            return Err(format!(
                "适配器 {} 回读校验失败: v4={:?} v6={:?}",
                a.alias, b.v4, b.v6
            ));
        }
    }
    Ok(count)
}

/// Restore every adapter to the snapshot and remove the snapshot file.
pub fn restore_dns(snapshot_path: &Path) -> Result<(), String> {
    let Some(snap) = load_snapshot(snapshot_path) else {
        return Ok(());
    };
    let mut first_err: Option<String> = None;
    #[cfg(windows)]
    for a in snap.adapters.iter().filter(|a| adapter_has_resolvers(a)) {
        if !a.v4.is_empty() {
            if let Err(e) = win::apply_adapter_family(a.index, false, &a.v4) {
                first_err.get_or_insert(format!("{}: {e}", a.alias));
            }
        }
        if !a.v6.is_empty() {
            if let Err(e) = win::apply_adapter_family(a.index, true, &a.v6) {
                first_err.get_or_insert(format!("{}: {e}", a.alias));
            }
        }
    }
    #[cfg(not(windows))]
    let _ = &snap;
    if first_err.is_none() {
        let _ = std::fs::remove_file(snapshot_path);
    }
    match first_err {
        Some(e) => Err(e),
        None => Ok(()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn snapshot_serde_roundtrip() {
        let dir = std::env::temp_dir().join(format!("xehnext-dnsguard-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("dns-guard.json");
        let snap = DnsGuardSnapshot {
            resolver: "198.18.0.2".into(),
            adapters: vec![AdapterDns {
                index: 12,
                alias: "WLAN".into(),
                v4: vec!["192.168.1.1".into()],
                v6: vec!["fe80::1".into()],
                up: true,
            }],
        };
        save_snapshot(&file, &snap).unwrap();
        let loaded = load_snapshot(&file).expect("load");
        assert_eq!(loaded.resolver, "198.18.0.2");
        assert_eq!(loaded.adapters.len(), 1);
        assert_eq!(loaded.adapters[0].alias, "WLAN");
        assert_eq!(loaded.adapters[0].v4, vec!["192.168.1.1"]);
        let _ = std::fs::remove_dir_all(&dir);
    }
}

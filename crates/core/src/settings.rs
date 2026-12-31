//! Persistent user settings (`%LOCALAPPDATA%\XEHN\settings.json`) and their
//! mapping onto the mihomo render options. `XEHN_SETTINGS_PATH` overrides the
//! file location (tests / portable runs).

use std::path::PathBuf;

use serde::{Deserialize, Serialize};

use crate::config::RenderOptions;

/// One remembered subscription source (Phase 6d): URL or local file, a display
/// name and an optional group.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
pub struct SubSource {
    pub id: String,
    pub name: String,
    /// URL for `kind == "url"`, path for `kind == "file"`.
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub group: String,
    #[serde(default)]
    pub kind: String,
}

/// Settings model exposed by the settings page (Phase 5/6).
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(default)]
pub struct Settings {
    /// light | light2 | dark | auto
    pub theme: String,
    /// zh | en
    pub lang: String,
    /// small | medium | large
    pub font_scale: String,
    /// v4 | v6 | both
    pub family: String,
    /// warp | subscription (which connection mode the shell drives).
    #[serde(default = "default_conn_mode")]
    pub conn_mode: String,
    /// wg | awg | masque (WARP protocol picked in the home pill).
    #[serde(default = "default_warp_proto")]
    pub warp_proto: String,
    /// bypass | blacklist | global | direct | custom
    pub proxy_mode: String,
    /// ping | speed
    pub endpoint_rank: String,
    /// Psiphon egress region (ISO code) or ""
    pub region: String,
    /// OpenVPN (VPN Gate) selected country filter (ISO code) or ""
    #[serde(default)]
    pub openvpn_region: String,
    /// OpenVPN selected relay id (`ip:port:proto`) or "" for automatic
    #[serde(default)]
    pub openvpn_node: String,
    pub allow_lan: bool,
    pub lan_user: String,
    pub lan_pass: String,
    pub tun_mode: bool,
    pub autostart: bool,
    pub auto_connect: bool,
    pub close_to_tray: bool,
    pub openvpn: bool,
    pub psiphon: bool,
    pub domain_direct: String,
    pub domain_proxy: String,
    pub default_node: String,
    pub active_proxy: String,
    pub mixed_port: u16,
    pub api_port: u16,
    /// Engine backend for direct/subscription mode: mihomo (default) | xcore.
    #[serde(default = "default_core_engine")]
    pub core_engine: String,
    /// Remembered subscription sources and the active source filter ("" = all).
    #[serde(default)]
    pub sub_sources: Vec<SubSource>,
    #[serde(default)]
    pub active_sub: String,
}

fn default_conn_mode() -> String {
    "warp".into()
}
fn default_warp_proto() -> String {
    "wg".into()
}
fn default_core_engine() -> String {
    "xcore".into()
}

impl Default for Settings {
    fn default() -> Self {
        Self {
            // Default look is the dark theme (user: "默认深色背景"); light and
            // light2 stay one click away in Settings -> Theme.
            theme: "dark".into(),
            lang: "zh".into(),
            font_scale: "medium".into(),
            family: "v4".into(),
            conn_mode: "warp".into(),
            warp_proto: "wg".into(),
            proxy_mode: "global".into(),
            endpoint_rank: "speed".into(),
            region: String::new(),
            openvpn_region: String::new(),
            openvpn_node: String::new(),
            allow_lan: false,
            lan_user: String::new(),
            lan_pass: String::new(),
            tun_mode: false,
            autostart: false,
            auto_connect: false,
            close_to_tray: true,
            openvpn: false,
            psiphon: false,
            domain_direct: String::new(),
            domain_proxy: String::new(),
            default_node: "自动（延迟最低）".into(),
            active_proxy: String::new(),
            mixed_port: 7890,
            api_port: 9090,
            core_engine: "xcore".into(),
            sub_sources: Vec::new(),
            active_sub: String::new(),
        }
    }
}

/// Split a comma/Chinese-comma/whitespace separated domain list.
pub fn split_domains(s: &str) -> Vec<String> {
    s.split([',', '，', '\n', ' ', '\t', ';', '；'])
        .map(|p| p.trim().to_string())
        .filter(|p| !p.is_empty())
        .collect()
}

impl Settings {
    /// Snapshot file location (`XEHN_SETTINGS_PATH` overrides).
    pub fn path() -> PathBuf {
        if let Some(p) = std::env::var_os("XEHN_SETTINGS_PATH") {
            return PathBuf::from(p);
        }
        crate::data_dir().join("settings.json")
    }

    /// Load settings; a missing or corrupt file yields defaults.
    /// Tolerates a leading UTF-8 BOM (PowerShell `Set-Content -Encoding UTF8`).
    pub fn load() -> Settings {
        let path = Self::path();
        let mut s: Settings = match std::fs::read(&path) {
            Ok(raw) => {
                let body = raw.strip_prefix(&[0xEF, 0xBB, 0xBF]).unwrap_or(&raw);
                match serde_json::from_slice(body) {
                    Ok(v) => v,
                    Err(e) => {
                        log::warn!("settings: failed to parse {}: {e}; using defaults", path.display());
                        Settings::default()
                    }
                }
            }
            Err(_) => Settings::default(),
        };
        // Migrate the old default ("mihomo") to the Rust core. mihomo stays
        // available as the fallback and via XEHN_CORE=mihomo.
        if s.core_engine.is_empty() || s.core_engine.eq_ignore_ascii_case("mihomo") {
            s.core_engine = "xcore".into();
        }
        s
    }

    /// Persist atomically (temp file + rename).
    pub fn save(&self) -> Result<(), String> {
        let path = Self::path();
        if let Some(parent) = path.parent()
            && !parent.as_os_str().is_empty()
        {
            std::fs::create_dir_all(parent)
                .map_err(|e| format!("create {}: {e}", parent.display()))?;
        }
        let json = serde_json::to_vec_pretty(self).map_err(|e| format!("encode settings: {e}"))?;
        let tmp = path.with_extension("json.tmp");
        std::fs::write(&tmp, json).map_err(|e| format!("write {}: {e}", tmp.display()))?;
        std::fs::rename(&tmp, &path).map_err(|e| format!("rename {}: {e}", path.display()))?;
        Ok(())
    }

    /// `user:pass` for the LAN listener; empty unless both halves make sense
    /// (Go applies the same rule: half a pair authenticates nothing).
    pub fn lan_auth(&self) -> String {
        if self.lan_user.trim().is_empty() || self.lan_pass.trim().is_empty() {
            String::new()
        } else {
            format!("{}:{}", self.lan_user.trim(), self.lan_pass.trim())
        }
    }

    /// Build the subscription-mode render options from these settings.
    pub fn render_options(&self, geo_ready: bool, geo_ip_trusted: bool) -> RenderOptions {
        RenderOptions {
            conn_mode: "subscription".into(),
            mixed_port: self.mixed_port,
            api_port: self.api_port,
            allow_lan: self.allow_lan,
            lan_auth: self.lan_auth(),
            proxy_mode: self.proxy_mode.clone(),
            domain_direct: split_domains(&self.domain_direct),
            domain_proxy: split_domains(&self.domain_proxy),
            dns: String::new(),
            dns_foreign_default: String::new(),
            no_dns: false,
            dns_leak: true,
            tun_mode: self.tun_mode,
            tun_device: if self.tun_mode { "XEHN".into() } else { String::new() },
            mtu: 0,
            ipv6: self.family != "v4",
            family: self.family.clone(),
            psiphon_mode: self.psiphon,
            psiphon_socks_port: 0,
            openvpn_mode: self.openvpn,
            openvpn_proxy_yaml: String::new(),
            custom_proxies: Vec::new(),
            active_proxy: self.active_proxy.clone(),
            geo_ready,
            geo_ip_trusted,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn save_load_roundtrip_and_render_mapping() {
        let dir = std::env::temp_dir().join(format!("xehnext-settings-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("settings.json");
        // SAFETY: unit tests in this binary run single-threaded under the
        // workspace test command; no concurrent reader.
        unsafe { std::env::set_var("XEHN_SETTINGS_PATH", &file) };
        let s = Settings {
            theme: "dark".into(),
            family: "both".into(),
            proxy_mode: "bypass".into(),
            allow_lan: true,
            lan_user: "u".into(),
            lan_pass: "p".into(),
            tun_mode: true,
            domain_direct: "a.com, b.com，c.com".into(),
            domain_proxy: "p.com;q.com".into(),
            mixed_port: 17890,
            ..Settings::default()
        };
        s.save().expect("save");
        let loaded = Settings::load();
        assert_eq!(loaded.theme, "dark");
        assert_eq!(loaded.family, "both");
        assert_eq!(loaded.proxy_mode, "bypass");
        assert_eq!(loaded.mixed_port, 17890);
        assert!(loaded.allow_lan && loaded.tun_mode);
        assert_eq!(loaded.lan_auth(), "u:p");
        let opts = loaded.render_options(true, true);
        assert_eq!(opts.mixed_port, 17890);
        assert_eq!(opts.proxy_mode, "bypass");
        assert_eq!(opts.family, "both");
        assert!(opts.ipv6);
        assert!(opts.allow_lan);
        assert_eq!(opts.lan_auth, "u:p");
        assert!(opts.tun_mode);
        assert_eq!(opts.tun_device, "XEHN");
        assert_eq!(opts.domain_direct, vec!["a.com", "b.com", "c.com"]);
        assert_eq!(opts.domain_proxy, vec!["p.com", "q.com"]);
        // A missing file falls back to defaults.
        std::fs::remove_file(&file).unwrap();
        let d = Settings::load();
        assert_eq!(d.theme, "dark");
        assert_eq!(d.conn_mode, "warp");
        assert_eq!(d.warp_proto, "wg");
        assert_eq!(d.mixed_port, 7890);
        // UTF-8 BOM (e.g. written by PowerShell) must still parse cleanly.
        let mut bom = vec![0xEF, 0xBB, 0xBF];
        bom.extend_from_slice(br#"{"proxy_mode":"bypass","mixed_port":17891}"#);
        std::fs::write(&file, bom).unwrap();
        let b = Settings::load();
        assert_eq!(b.proxy_mode, "bypass");
        assert_eq!(b.mixed_port, 17891);
        // SAFETY: cleanup for the single-threaded test.
        unsafe { std::env::remove_var("XEHN_SETTINGS_PATH") };
        let _ = std::fs::remove_dir_all(&dir);
    }
}

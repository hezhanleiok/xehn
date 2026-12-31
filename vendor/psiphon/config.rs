use std::fs;
use std::path::{Path, PathBuf};

use base64::Engine;
use base64::engine::general_purpose::STANDARD as BASE64_STD;
use rand::RngCore;
use regex::Regex;
use serde::{Deserialize, Serialize};

use crate::error::PsiphonError;

pub const PSIPHON_DATA_SUBDIR: &str = "ca.psiphon.PsiphonTunnel.tunnel-core";
pub const DEFAULT_SSH_CHANNEL_WINDOW_SIZE: u32 = 8 * 1024 * 1024;
pub const MIN_SSH_CHANNEL_WINDOW_SIZE: u32 = 256 * 1024;
pub const MAX_SSH_CHANNEL_WINDOW_SIZE: u32 = 16 * 1024 * 1024;
pub const MAX_TUNNEL_POOL_SIZE: usize = 6;

pub const FIRST_HOP_PROTOCOLS: &[&str] = &[
    "SSH",
    "OSSH",
    "TLS-OSSH",
    "UNFRONTED-MEEK-OSSH",
    "UNFRONTED-MEEK-HTTPS-OSSH",
    "UNFRONTED-MEEK-SESSION-TICKET-OSSH",
    "QUIC-OSSH",
    "SHADOWSOCKS-OSSH",
    "FRONTED-MEEK-OSSH",
    "FRONTED-MEEK-CDN-OSSH",
    "FRONTED-MEEK-HTTP-OSSH",
    "FRONTED-MEEK-CDN-HTTP-OSSH",
    "FRONTED-MEEK-QUIC-OSSH",
    "FRONTED-MEEK-CDN-QUIC-OSSH",
];

pub const CHAINED_PROTOCOLS: &[&str] = &[
    "SSH",
    "OSSH",
    "TLS-OSSH",
    "UNFRONTED-MEEK-OSSH",
    "UNFRONTED-MEEK-HTTPS-OSSH",
    "UNFRONTED-MEEK-SESSION-TICKET-OSSH",
    "SHADOWSOCKS-OSSH",
    "FRONTED-MEEK-OSSH",
    "FRONTED-MEEK-CDN-OSSH",
    "FRONTED-MEEK-HTTP-OSSH",
    "FRONTED-MEEK-CDN-HTTP-OSSH",
];

pub fn tunnel_protocol_base(proto: &str) -> &str {
    match proto {
        "FRONTED-MEEK-CDN-OSSH" => "FRONTED-MEEK-OSSH",
        "FRONTED-MEEK-CDN-HTTP-OSSH" => "FRONTED-MEEK-HTTP-OSSH",
        "FRONTED-MEEK-CDN-QUIC-OSSH" => "FRONTED-MEEK-QUIC-OSSH",
        other => other,
    }
}

pub fn tunnel_protocol_uses_ossh(proto: &str) -> bool {
    proto != "SSH"
}

pub fn tunnel_protocol_uses_quic(proto: &str) -> bool {
    matches!(
        proto,
        "QUIC-OSSH" | "FRONTED-MEEK-QUIC-OSSH" | "FRONTED-MEEK-CDN-QUIC-OSSH"
    )
}

pub fn tunnel_protocol_uses_meek(proto: &str) -> bool {
    proto.contains("MEEK")
}

pub fn tunnel_protocol_uses_fronted_meek_cdn(proto: &str) -> bool {
    proto.starts_with("FRONTED-MEEK-CDN-")
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TransferUrl {
    #[serde(rename = "URL", default)]
    pub url_base64: String,
    #[serde(rename = "SkipVerify", default)]
    pub skip_verify: bool,
    #[serde(rename = "OnlyAfterAttempts", default)]
    pub only_after_attempts: usize,
}

impl TransferUrl {
    pub fn decoded_url(&self) -> Result<String, PsiphonError> {
        let bytes = BASE64_STD
            .decode(self.url_base64.trim())
            .map_err(|e| PsiphonError::Config(format!("TransferURL base64: {e}")))?;
        String::from_utf8(bytes).map_err(|e| PsiphonError::Config(format!("TransferURL utf8: {e}")))
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct FrontedMeekCdnScanSpec {
    #[serde(rename = "IPCandidates", default)]
    pub ip_candidates: Vec<String>,
    #[serde(rename = "SNIServerNames", default)]
    pub sni_server_names: Vec<String>,
}

impl FrontedMeekCdnScanSpec {
    pub fn is_empty(&self) -> bool {
        self.ip_candidates.is_empty() && self.sni_server_names.is_empty()
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct FrontedMeekDialOverride {
    #[serde(rename = "OverrideID", default, skip_serializing_if = "String::is_empty")]
    pub override_id: String,
    #[serde(
        rename = "MatchFrontingProviderIDRegexes",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub match_fronting_provider_id_regexes: Vec<String>,
    #[serde(
        rename = "MatchDialAddressRegexes",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub match_dial_address_regexes: Vec<String>,
    #[serde(
        rename = "MatchHostHeaderRegexes",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub match_host_header_regexes: Vec<String>,
    #[serde(rename = "DialAddresses", default)]
    pub dial_addresses: Vec<String>,
    #[serde(rename = "DisableSNI", default)]
    pub disable_sni: bool,
    #[serde(
        rename = "SNIServerName",
        default,
        skip_serializing_if = "String::is_empty"
    )]
    pub sni_server_name: String,
    #[serde(
        rename = "VerifyServerNames",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub verify_server_names: Vec<String>,
    #[serde(
        rename = "VerifyPins",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub verify_pins: Vec<String>,
    #[serde(
        rename = "ALPNProtocols",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub alpn_protocols: Vec<String>,
    #[serde(
        rename = "TLSProfile",
        default,
        skip_serializing_if = "String::is_empty"
    )]
    pub tls_profile: String,
    #[serde(rename = "SkipCertVerify", default)]
    pub skip_cert_verify: bool,
}

impl FrontedMeekDialOverride {
    pub fn validate(&self) -> Result<(), PsiphonError> {
        if self.match_fronting_provider_id_regexes.is_empty()
            && self.match_dial_address_regexes.is_empty()
            && self.match_host_header_regexes.is_empty()
        {
            return Err(PsiphonError::Config(
                "FrontedMeekDialOverride requires at least one Match*Regexes".into(),
            ));
        }
        if self.dial_addresses.is_empty() || self.dial_addresses.iter().any(|a| a.is_empty()) {
            return Err(PsiphonError::Config(
                "FrontedMeekDialOverride requires non-empty DialAddresses".into(),
            ));
        }
        if self.disable_sni && !self.sni_server_name.is_empty() {
            return Err(PsiphonError::Config(
                "DisableSNI and SNIServerName are mutually exclusive".into(),
            ));
        }
        for pat in self
            .match_fronting_provider_id_regexes
            .iter()
            .chain(self.match_dial_address_regexes.iter())
            .chain(self.match_host_header_regexes.iter())
        {
            if pat.is_empty() {
                return Err(PsiphonError::Config("empty regex in FrontedMeekDialOverride".into()));
            }
            Regex::new(pat)
                .map_err(|e| PsiphonError::Config(format!("invalid override regex {pat}: {e}")))?;
        }
        Ok(())
    }

    pub fn matches(
        &self,
        fronting_provider_id: &str,
        dial_candidates: &[String],
        host_header: &str,
    ) -> bool {
        if !self.match_fronting_provider_id_regexes.is_empty()
            && !self.match_fronting_provider_id_regexes.iter().any(|r| {
                Regex::new(r)
                    .map(|re| re.is_match(fronting_provider_id))
                    .unwrap_or(false)
            })
        {
            return false;
        }
        if !self.match_host_header_regexes.is_empty()
            && !self.match_host_header_regexes.iter().any(|r| {
                Regex::new(r)
                    .map(|re| re.is_match(host_header))
                    .unwrap_or(false)
            })
        {
            return false;
        }
        if !self.match_dial_address_regexes.is_empty() {
            let matched = self.match_dial_address_regexes.iter().any(|r| {
                let Ok(re) = Regex::new(r) else { return false };
                dial_candidates.iter().any(|cand| re.is_match(cand))
            });
            if !matched {
                return false;
            }
        }
        true
    }
}

/// Client `psiphon.Config` with exact Go PascalCase JSON schema parity.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct Config {
    #[serde(rename = "PropagationChannelId", default)]
    pub propagation_channel_id: String,
    #[serde(rename = "SponsorId", default)]
    pub sponsor_id: String,
    #[serde(rename = "NetworkID", default)]
    pub network_id: String,
    #[serde(rename = "ClientPlatform", default)]
    pub client_platform: String,
    #[serde(rename = "ClientVersion", default)]
    pub client_version: String,
    #[serde(rename = "EgressRegion", default)]
    pub egress_region: String,
    #[serde(rename = "UpstreamProxyURL", default)]
    pub upstream_proxy_url: String,
    #[serde(rename = "RemoteServerListUrl", default)]
    pub remote_server_list_url: String,
    #[serde(rename = "RemoteServerListURLs", default)]
    pub remote_server_list_urls: Vec<TransferUrl>,
    #[serde(rename = "RemoteServerListDownloadFilename", default)]
    pub remote_server_list_download_filename: String,
    #[serde(rename = "RemoteServerListSignaturePublicKey", default)]
    pub remote_server_list_signature_public_key: String,
    #[serde(rename = "DisableRemoteServerListFetcher", default)]
    pub disable_remote_server_list_fetcher: bool,
    #[serde(rename = "TargetServerEntry", default)]
    pub target_server_entry: String,
    #[serde(rename = "ServerEntrySignaturePublicKey", default)]
    pub server_entry_signature_public_key: String,
    #[serde(rename = "LimitTunnelProtocols", default)]
    pub limit_tunnel_protocols: Vec<String>,
    #[serde(rename = "InitialLimitTunnelProtocols", default)]
    pub initial_limit_tunnel_protocols: Vec<String>,
    #[serde(rename = "InitialLimitTunnelProtocolsCandidateCount", default)]
    pub initial_limit_tunnel_protocols_candidate_count: usize,
    #[serde(rename = "EstablishTunnelTimeoutSeconds", default)]
    pub establish_tunnel_timeout_seconds: Option<i64>,
    #[serde(rename = "DisableTactics", default)]
    pub disable_tactics: bool,
    #[serde(rename = "DisableApi", default)]
    pub disable_api: bool,
    #[serde(rename = "EmitDiagnosticNotices", default)]
    pub emit_diagnostic_notices: bool,
    #[serde(rename = "FrontedMeekDialOverrides", default)]
    pub fronted_meek_dial_overrides: Vec<FrontedMeekDialOverride>,
    #[serde(rename = "FrontedMeekCDNScanSpec", default)]
    pub fronted_meek_cdn_scan_spec: FrontedMeekCdnScanSpec,
    #[serde(rename = "FrontedMeekCDNScanUseBuiltInSpec", default)]
    pub fronted_meek_cdn_scan_use_built_in_spec: bool,
    #[serde(rename = "FrontedMeekCDNScanBuiltInSets", default)]
    pub fronted_meek_cdn_scan_built_in_sets: Vec<String>,
    #[serde(rename = "InproxyTunnelProtocolSelectionProbability", default)]
    pub inproxy_tunnel_protocol_selection_probability: Option<f64>,
    #[serde(rename = "InproxyTunnelProtocolPreferProbability", default)]
    pub inproxy_tunnel_protocol_prefer_probability: Option<f64>,
    #[serde(rename = "AllowDefaultDNSResolverWithBindToDevice", default)]
    pub allow_default_dns_resolver_with_bind_to_device: bool,
    #[serde(rename = "DataRootDirectory", default)]
    pub data_root_directory: String,
    #[serde(rename = "MigrateDataStoreDirectory", default)]
    pub migrate_data_store_directory: String,
    #[serde(rename = "MigrateObfuscatedServerListDownloadDirectory", default)]
    pub migrate_obfuscated_server_list_download_directory: String,
    #[serde(rename = "MigrateRemoteServerListDownloadFilename", default)]
    pub migrate_remote_server_list_download_filename: String,
    #[serde(rename = "DisableLocalHTTPProxy", default)]
    pub disable_local_http_proxy: bool,
    #[serde(rename = "DisableLocalSocksProxy", default)]
    pub disable_local_socks_proxy: bool,
    #[serde(rename = "LocalSocksProxyPort", default)]
    pub local_socks_proxy_port: u16,
    #[serde(rename = "LocalHttpProxyPort", default)]
    pub local_http_proxy_port: u16,
    #[serde(rename = "AggressiveEstablishment", default)]
    pub aggressive_establishment: bool,
    #[serde(rename = "ConnectionWorkerPoolSize", default)]
    pub connection_worker_pool_size: usize,
    #[serde(rename = "TunnelPoolSize", default)]
    pub tunnel_pool_size: usize,
    #[serde(rename = "SSHChannelWindowSize", default)]
    pub ssh_channel_window_size: u32,
    #[serde(rename = "SessionID", default)]
    pub session_id: String,
}

impl Config {
    pub fn load_json(raw: &[u8]) -> Result<Self, PsiphonError> {
        serde_json::from_slice(raw)
            .map_err(|e| PsiphonError::Config(format!("parse Psiphon config JSON: {e}")))
    }

    pub fn psiphon_data_dir(&self) -> PathBuf {
        let root = if self.data_root_directory.is_empty() {
            PathBuf::from(".")
        } else {
            PathBuf::from(&self.data_root_directory)
        };
        root.join(PSIPHON_DATA_SUBDIR)
    }

    pub fn remote_server_list_path(&self) -> PathBuf {
        self.psiphon_data_dir().join("remote_server_list")
    }

    pub fn datastore_path(&self) -> PathBuf {
        self.psiphon_data_dir().join("datastore").join("store.json")
    }

    /// Validates configuration, promotes legacy fields, generates `SessionID`, and prepares directories.
    pub fn commit(&mut self, migrate_from_legacy_fields: bool) -> Result<(), PsiphonError> {
        if self.propagation_channel_id.trim().is_empty() {
            return Err(PsiphonError::Config("PropagationChannelId is required".into()));
        }
        if self.sponsor_id.trim().is_empty() {
            return Err(PsiphonError::Config("SponsorId is required".into()));
        }
        if self.network_id.trim().is_empty() {
            self.network_id = "UNKNOWN".into();
        }
        if self.client_version.trim().is_empty() {
            self.client_version = "0".into();
        }
        self.client_version.parse::<i64>().map_err(|_| {
            PsiphonError::Config(format!(
                "ClientVersion must be an integer string, got {:?}",
                self.client_version
            ))
        })?;

        if !self.remote_server_list_url.is_empty() && self.remote_server_list_urls.is_empty() {
            self.remote_server_list_urls.push(TransferUrl {
                url_base64: BASE64_STD.encode(self.remote_server_list_url.as_bytes()),
                skip_verify: false,
                only_after_attempts: 0,
            });
        }
        if !self.remote_server_list_download_filename.is_empty()
            && self.migrate_remote_server_list_download_filename.is_empty()
        {
            self.migrate_remote_server_list_download_filename =
                self.remote_server_list_download_filename.clone();
        }

        if !self.disable_remote_server_list_fetcher
            && !self.remote_server_list_urls.is_empty()
            && self.target_server_entry.is_empty()
            && self.remote_server_list_signature_public_key.trim().is_empty()
        {
            return Err(PsiphonError::Config(
                "RemoteServerListSignaturePublicKey is required".into(),
            ));
        }

        for ov in &self.fronted_meek_dial_overrides {
            ov.validate()?;
        }

        if self.session_id.len() != 32 {
            let mut rnd = [0u8; 16];
            rand::thread_rng().fill_bytes(&mut rnd);
            self.session_id = hex::encode(rnd);
        }

        let data_dir = self.psiphon_data_dir();
        fs::create_dir_all(data_dir.join("datastore"))?;

        let sentinel = data_dir.join("migration_complete");
        if migrate_from_legacy_fields && !sentinel.exists() {
            if !self.migrate_remote_server_list_download_filename.is_empty() {
                let legacy_rsl = Path::new(&self.migrate_remote_server_list_download_filename);
                let dst_rsl = self.remote_server_list_path();
                if legacy_rsl.exists() && !dst_rsl.exists() {
                    let _ = fs::copy(legacy_rsl, &dst_rsl);
                }
            }
            let _ = fs::write(&sentinel, b"1");
        }

        Ok(())
    }

    pub fn effective_ssh_window_size(&self) -> u32 {
        if self.ssh_channel_window_size == 0 {
            DEFAULT_SSH_CHANNEL_WINDOW_SIZE
        } else {
            self.ssh_channel_window_size
                .clamp(MIN_SSH_CHANNEL_WINDOW_SIZE, MAX_SSH_CHANNEL_WINDOW_SIZE)
        }
    }

    pub fn effective_tunnel_pool_size(&self) -> usize {
        if self.tunnel_pool_size == 0 {
            1
        } else {
            self.tunnel_pool_size.clamp(1, MAX_TUNNEL_POOL_SIZE)
        }
    }

    pub fn effective_protocols(&self, candidate_index: usize) -> Vec<String> {
        let base_list: Vec<String> = if self.initial_limit_tunnel_protocols_candidate_count > 0
            && !self.initial_limit_tunnel_protocols.is_empty()
            && candidate_index < self.initial_limit_tunnel_protocols_candidate_count
        {
            self.initial_limit_tunnel_protocols.clone()
        } else if !self.limit_tunnel_protocols.is_empty() {
            self.limit_tunnel_protocols.clone()
        } else {
            FIRST_HOP_PROTOCOLS.iter().map(|s| (*s).to_string()).collect()
        };

        let using_upstream_proxy = !self.upstream_proxy_url.trim().is_empty();
        base_list
            .into_iter()
            .filter(|p| {
                if p.starts_with("INPROXY-") || p == "TAPDANCE-OSSH" {
                    return false;
                }
                if using_upstream_proxy && tunnel_protocol_uses_quic(p) {
                    return false;
                }
                true
            })
            .collect()
    }
}

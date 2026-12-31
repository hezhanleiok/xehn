use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::io::Read;
use std::net::IpAddr;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use base64::Engine;
use base64::engine::general_purpose::STANDARD as BASE64_STD;
use bytes::Bytes;
use ed25519_dalek::{Signature as EdSignature, Verifier, VerifyingKey as EdVerifyingKey};
use flate2::read::ZlibDecoder;
use hmac::{Hmac, Mac};
use http::{Method, Request};
use http_body_util::{BodyExt, Empty};
use hyper_util::rt::TokioIo;
use parking_lot::Mutex;
use rand::seq::SliceRandom;
use rsa::RsaPublicKey;
use rsa::pkcs1v15::Pkcs1v15Sign;
use rsa::pkcs8::DecodePublicKey;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use sing::{CancelToken, Dialer, SocksHost, Socksaddr, TlsClientOptions};
use url::Url;

use crate::config::{Config, tunnel_protocol_base};
use crate::error::PsiphonError;

pub const SERVER_ENTRY_SOURCE_EMBEDDED: &str = "EMBEDDED";
pub const SERVER_ENTRY_SOURCE_REMOTE: &str = "REMOTE";
pub const SERVER_ENTRY_SOURCE_TARGET: &str = "TARGET";

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ServerEntry {
    #[serde(rename = "tag", default)]
    pub tag: String,
    #[serde(rename = "ipAddress", default)]
    pub ip_address: String,
    #[serde(rename = "region", default)]
    pub region: String,
    #[serde(rename = "providerID", default)]
    pub provider_id: String,
    #[serde(rename = "frontingProviderID", default)]
    pub fronting_provider_id: String,
    #[serde(rename = "configurationVersion", default)]
    pub configuration_version: i64,
    #[serde(rename = "capabilities", default)]
    pub capabilities: Vec<String>,
    #[serde(rename = "webServerPort", default)]
    pub web_server_port: String,
    #[serde(rename = "webServerSecret", default)]
    pub web_server_secret: String,
    #[serde(rename = "webServerCertificate", default)]
    pub web_server_certificate: String,
    #[serde(rename = "sshPort", default)]
    pub ssh_port: u16,
    #[serde(rename = "sshUsername", default)]
    pub ssh_username: String,
    #[serde(rename = "sshPassword", default)]
    pub ssh_password: String,
    #[serde(rename = "sshHostKey", default)]
    pub ssh_host_key: String,
    #[serde(rename = "sshObfuscatedPort", default)]
    pub ssh_obfuscated_port: u16,
    #[serde(rename = "sshObfuscatedQUICPort", default)]
    pub ssh_obfuscated_quic_port: u16,
    #[serde(rename = "sshObfuscatedKey", default)]
    pub ssh_obfuscated_key: String,
    #[serde(rename = "sshShadowsocksPort", default)]
    pub ssh_shadowsocks_port: u16,
    #[serde(rename = "sshShadowsocksKey", default)]
    pub ssh_shadowsocks_key: String,
    #[serde(rename = "tlsOSSHPort", default)]
    pub tls_ossh_port: u16,
    #[serde(rename = "meekServerPort", default)]
    pub meek_server_port: u16,
    #[serde(rename = "meekCookieEncryptionPublicKey", default)]
    pub meek_cookie_encryption_public_key: String,
    #[serde(rename = "meekObfuscatedKey", default)]
    pub meek_obfuscated_key: String,
    #[serde(rename = "meekFrontingHost", default)]
    pub meek_fronting_host: String,
    #[serde(rename = "meekFrontingHosts", default)]
    pub meek_fronting_hosts: Vec<String>,
    #[serde(rename = "meekFrontingDomain", default)]
    pub meek_fronting_domain: String,
    #[serde(rename = "meekFrontingAddresses", default)]
    pub meek_fronting_addresses: Vec<String>,
    #[serde(rename = "meekFrontingAddressesRegex", default)]
    pub meek_fronting_addresses_regex: String,
    #[serde(rename = "meekFrontingDisableSNI", default)]
    pub meek_fronting_disable_sni: bool,
    #[serde(rename = "signature", default)]
    pub signature: String,
    #[serde(rename = "localSource", default)]
    pub local_source: String,
    #[serde(rename = "isLocalDerivedTag", default)]
    pub is_local_derived_tag: bool,
}

impl ServerEntry {
    pub fn generate_tag(ip_address: &str, web_server_secret: &str) -> String {
        type HmacSha256 = Hmac<Sha256>;
        let mut mac = HmacSha256::new_from_slice(web_server_secret.as_bytes())
            .expect("HMAC accepts arbitrary key length");
        mac.update(ip_address.as_bytes());
        BASE64_STD.encode(mac.finalize().into_bytes())
    }

    pub fn diagnostic_id(&self) -> String {
        self.tag.chars().take(8).collect()
    }

    pub fn supports_ssh_api_requests(&self) -> bool {
        self.capabilities
            .iter()
            .any(|c| c.eq_ignore_ascii_case("ssh-api-requests"))
    }

    pub fn supports_protocol(&self, protocol: &str) -> bool {
        let base = tunnel_protocol_base(protocol);
        let target_cap = base.strip_suffix("-OSSH").unwrap_or(base);

        for cap in &self.capabilities {
            let clean = cap
                .strip_suffix("-PASSTHROUGH-v2")
                .or_else(|| cap.strip_suffix("-PASSTHROUGH"))
                .unwrap_or(cap);
            if clean.eq_ignore_ascii_case(target_cap) {
                return true;
            }
            if target_cap == "QUIC" && clean.eq_ignore_ascii_case("QUICv1") {
                return true;
            }
            if target_cap == "TLS"
                && (cap == "UNFRONTED-MEEK-HTTPS-PASSTHROUGH-v2"
                    || cap == "UNFRONTED-MEEK-SESSION-TICKET-PASSTHROUGH-v2")
            {
                return true;
            }
        }
        false
    }

    pub fn effective_tls_ossh_port(&self) -> u16 {
        if self.tls_ossh_port != 0 {
            self.tls_ossh_port
        } else {
            self.meek_server_port
        }
    }

    pub fn fronting_host(&self) -> &str {
        self.meek_fronting_hosts
            .first()
            .map(String::as_str)
            .filter(|s| !s.is_empty())
            .unwrap_or(&self.meek_fronting_host)
    }

    pub fn fronting_dial_candidates(&self) -> Vec<String> {
        let mut out = Vec::new();
        for addr in &self.meek_fronting_addresses {
            if !addr.is_empty() {
                out.push(addr.clone());
            }
        }
        if !self.meek_fronting_domain.is_empty() {
            out.push(self.meek_fronting_domain.clone());
        }
        if !self.meek_fronting_addresses_regex.is_empty() {
            out.push(self.meek_fronting_addresses_regex.clone());
        }
        out
    }
}

/// Decodes a hex-encoded Psiphon `ServerEntry` line (`"<ip> <webPort> <secret> <cert> <JSON>"`).
pub fn decode_server_entry(
    hex_encoded: &str,
    source: &str,
) -> Result<(ServerEntry, BTreeMap<String, Value>), PsiphonError> {
    let raw = hex::decode(hex_encoded.trim())
        .map_err(|e| PsiphonError::ServerEntry(format!("hex decode server entry: {e}")))?;
    let text = std::str::from_utf8(&raw)
        .map_err(|e| PsiphonError::ServerEntry(format!("utf8 server entry: {e}")))?;

    let mut parts = text.splitn(5, ' ');
    let (_p0, _p1, _p2, _p3, Some(json_str)) = (
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
    ) else {
        return Err(PsiphonError::ServerEntry(
            "expected 4 space-delimited prefix tokens + JSON".into(),
        ));
    };

    let raw_map: BTreeMap<String, Value> = serde_json::from_str(json_str)
        .map_err(|e| PsiphonError::ServerEntry(format!("parse ServerEntry JSON map: {e}")))?;
    let mut entry: ServerEntry = serde_json::from_str(json_str)
        .map_err(|e| PsiphonError::ServerEntry(format!("parse ServerEntry struct: {e}")))?;

    entry
        .ip_address
        .parse::<IpAddr>()
        .map_err(|e| PsiphonError::ServerEntry(format!("invalid ServerEntry ipAddress: {e}")))?;

    if entry.tag.is_empty() {
        entry.tag = ServerEntry::generate_tag(&entry.ip_address, &entry.web_server_secret);
        entry.is_local_derived_tag = true;
    }
    entry.local_source = source.to_string();
    Ok((entry, raw_map))
}

/// Encodes a `ServerEntry` into the canonical hex-encoded 5-field Psiphon format.
pub fn encode_server_entry(entry: &ServerEntry) -> Result<String, PsiphonError> {
    let json = serde_json::to_string(entry)
        .map_err(|e| PsiphonError::ServerEntry(format!("marshal ServerEntry: {e}")))?;
    let line = format!("0 0 0 0 {json}");
    Ok(hex::encode(line.as_bytes()))
}

/// Verifies an individual `ServerEntry`'s Ed25519 signature (`[8B sha256(pubkey) || 64B sig]`)
/// over canonical sorted-key JSON.
pub fn verify_server_entry_ed25519(
    raw_fields: &BTreeMap<String, Value>,
    pubkey_b64: &str,
) -> Result<(), PsiphonError> {
    let pk_bytes = BASE64_STD
        .decode(pubkey_b64.trim())
        .map_err(|e| PsiphonError::ServerEntry(format!("Ed25519 pubkey b64: {e}")))?;
    let pk_arr: [u8; 32] = pk_bytes
        .try_into()
        .map_err(|_| PsiphonError::ServerEntry("Ed25519 pubkey != 32B".into()))?;
    let verifying_key = EdVerifyingKey::from_bytes(&pk_arr)
        .map_err(|e| PsiphonError::ServerEntry(format!("Ed25519 key: {e}")))?;

    let sig_b64 = raw_fields
        .get("signature")
        .and_then(Value::as_str)
        .ok_or_else(|| PsiphonError::ServerEntry("missing signature field".into()))?;
    let sig_blob = BASE64_STD
        .decode(sig_b64)
        .map_err(|e| PsiphonError::ServerEntry(format!("Ed25519 sig b64: {e}")))?;
    if sig_blob.len() != 72 {
        return Err(PsiphonError::ServerEntry("Ed25519 sig blob != 72B".into()));
    }

    let expected_key_id = &Sha256::digest(pk_arr)[..8];
    if &sig_blob[..8] != expected_key_id {
        return Err(PsiphonError::ServerEntry("Ed25519 key ID mismatch".into()));
    }
    let mut sig_arr = [0u8; 64];
    sig_arr.copy_from_slice(&sig_blob[8..72]);
    let ed_sig = EdSignature::from_bytes(&sig_arr);

    let mut clean = raw_fields.clone();
    clean.remove("localSource");
    clean.remove("localTimestamp");
    clean.remove("signature");
    if clean
        .get("isLocalDerivedTag")
        .and_then(Value::as_bool)
        .unwrap_or(false)
    {
        clean.remove("tag");
    }
    clean.remove("isLocalDerivedTag");

    let canonical_json = serde_json::to_vec(&clean)
        .map_err(|e| PsiphonError::ServerEntry(format!("canonical JSON: {e}")))?;
    verifying_key
        .verify(&canonical_json, &ed_sig)
        .map_err(|e| PsiphonError::ServerEntry(format!("Ed25519 verify failed: {e}")))
}

#[derive(Debug, Deserialize, Serialize)]
pub struct AuthenticatedDataPackage {
    pub data: String,
    #[serde(rename = "signingPublicKeyDigest")]
    pub signing_public_key_digest: String,
    pub signature: String,
}

/// Decompresses (RFC 1950 `zlib` if `is_compressed`) and verifies an RSA-signed Psiphon
/// `AuthenticatedDataPackage` (`RSASSA-PKCS1-v1_5` with SHA-256 + base64-string key digest check).
pub fn read_authenticated_data_package(
    raw: &[u8],
    is_compressed: bool,
    signing_public_key_b64: &str,
) -> Result<String, PsiphonError> {
    let json_bytes = if is_compressed {
        let mut z = ZlibDecoder::new(raw);
        let mut out = Vec::new();
        z.read_to_end(&mut out)
            .map_err(|e| PsiphonError::ServerEntry(format!("zlib decompress RSL: {e}")))?;
        out
    } else {
        raw.to_vec()
    };

    let pkg: AuthenticatedDataPackage = serde_json::from_slice(&json_bytes)
        .map_err(|e| PsiphonError::ServerEntry(format!("AuthenticatedDataPackage JSON: {e}")))?;

    let key_trimmed = signing_public_key_b64.trim();
    let expected_key_digest = Sha256::digest(key_trimmed.as_bytes());
    let got_key_digest = BASE64_STD
        .decode(pkg.signing_public_key_digest.trim())
        .map_err(|e| PsiphonError::ServerEntry(format!("signingPublicKeyDigest b64: {e}")))?;
    if got_key_digest.as_slice() != expected_key_digest.as_slice() {
        return Err(PsiphonError::ServerEntry(
            "signingPublicKeyDigest mismatch".into(),
        ));
    }

    let der_pub = BASE64_STD
        .decode(key_trimmed)
        .map_err(|e| PsiphonError::ServerEntry(format!("RSA pubkey b64: {e}")))?;
    let rsa_pub = RsaPublicKey::from_public_key_der(&der_pub)
        .map_err(|e| PsiphonError::ServerEntry(format!("parse PKIX RSA pubkey: {e}")))?;

    let sig_bytes = BASE64_STD
        .decode(pkg.signature.trim())
        .map_err(|e| PsiphonError::ServerEntry(format!("RSA signature b64: {e}")))?;
    let data_digest = Sha256::digest(pkg.data.as_bytes());

    rsa_pub
        .verify(Pkcs1v15Sign::new::<Sha256>(), &data_digest, &sig_bytes)
        .map_err(|e| PsiphonError::ServerEntry(format!("RSA PKCS1v15 verify failed: {e}")))?;

    Ok(pkg.data)
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
struct PersistedStore {
    entries: HashMap<String, ServerEntry>,
    promoted_by_network: HashMap<String, String>,
}

struct GlobalStoreRegistry {
    ref_count: usize,
    stores: HashMap<String, PersistedStore>,
}

static DATA_STORES: OnceLock<Mutex<GlobalStoreRegistry>> = OnceLock::new();

fn store_registry() -> &'static Mutex<GlobalStoreRegistry> {
    DATA_STORES.get_or_init(|| {
        Mutex::new(GlobalStoreRegistry {
            ref_count: 0,
            stores: HashMap::new(),
        })
    })
}

pub fn open_data_store(config: &Config) -> Result<(), PsiphonError> {
    let path = config.datastore_path();
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)?;
    }
    let key = path.to_string_lossy().into_owned();
    let loaded = if path.exists() {
        let bytes = fs::read(&path)?;
        serde_json::from_slice::<PersistedStore>(&bytes).unwrap_or_default()
    } else {
        PersistedStore::default()
    };

    let mut reg = store_registry().lock();
    reg.ref_count += 1;
    reg.stores.entry(key).or_insert(loaded);

    // Import cached remote_server_list on disk if already downloaded previously
    let rsl_path = config.remote_server_list_path();
    if rsl_path.exists()
        && !config.remote_server_list_signature_public_key.is_empty()
        && let Ok(raw) = fs::read(&rsl_path)
        && let Ok(text) = read_authenticated_data_package(
            &raw,
            true,
            &config.remote_server_list_signature_public_key,
        )
    {
        drop(reg);
        let _ = import_server_entry_lines(config, &text, SERVER_ENTRY_SOURCE_REMOTE, true);
    }
    Ok(())
}

pub fn close_data_store() {
    let mut reg = store_registry().lock();
    reg.ref_count = reg.ref_count.saturating_sub(1);
}

pub fn import_embedded_server_entries(
    config: &Config,
    embedded_filename: &str,
    embedded_list: &str,
) -> Result<usize, PsiphonError> {
    let content = if !embedded_filename.is_empty() {
        fs::read_to_string(embedded_filename)?
    } else {
        embedded_list.to_string()
    };
    if content.trim().is_empty() {
        return Ok(0);
    }
    import_server_entry_lines(config, &content, SERVER_ENTRY_SOURCE_EMBEDDED, false)
}

pub fn import_server_entry_lines(
    config: &Config,
    lines_text: &str,
    source: &str,
    replace_if_exists: bool,
) -> Result<usize, PsiphonError> {
    let path = config.datastore_path();
    let key = path.to_string_lossy().into_owned();
    let mut imported = 0usize;

    let serialized = {
        let mut reg = store_registry().lock();
        let st = reg.stores.entry(key).or_default();
        for line in lines_text.lines() {
            let trimmed = line.trim();
            if trimmed.is_empty() {
                continue;
            }
            let Ok((entry, raw_map)) = decode_server_entry(trimmed, source) else {
                continue;
            };
            if !config.server_entry_signature_public_key.is_empty()
                && !entry.signature.is_empty()
                && verify_server_entry_ed25519(&raw_map, &config.server_entry_signature_public_key)
                    .is_err()
            {
                continue;
            }
            match st.entries.get(&entry.tag) {
                Some(existing)
                    if !replace_if_exists
                        && existing.configuration_version >= entry.configuration_version => {}
                _ => {
                    st.entries.insert(entry.tag.clone(), entry);
                    imported += 1;
                }
            }
        }
        serde_json::to_vec(st).ok()
    };

    if let Some(bytes) = serialized {
        let _ = fs::write(&path, bytes);
    }
    Ok(imported)
}

fn promotion_scope_key(config: &Config) -> String {
    let region = config.egress_region.trim();
    if region.is_empty() {
        format!("{}|AUTO", config.network_id)
    } else {
        format!("{}|{}", config.network_id, region.to_ascii_uppercase())
    }
}

pub fn promote_server_entry(config: &Config, tag: &str) {
    let path = config.datastore_path();
    let key = path.to_string_lossy().into_owned();
    let promo_key = promotion_scope_key(config);
    let serialized = {
        let mut reg = store_registry().lock();
        let st = reg.stores.entry(key).or_default();
        st.promoted_by_network
            .insert(promo_key, tag.to_string());
        serde_json::to_vec(st).ok()
    };
    if let Some(bytes) = serialized {
        let _ = fs::write(&path, bytes);
    }
}

pub fn candidate_server_entries(config: &Config) -> Result<Vec<ServerEntry>, PsiphonError> {
    if !config.target_server_entry.trim().is_empty() {
        let (entry, _) =
            decode_server_entry(&config.target_server_entry, SERVER_ENTRY_SOURCE_TARGET)?;
        if !config.egress_region.is_empty()
            && !entry.region.eq_ignore_ascii_case(&config.egress_region)
        {
            return Err(PsiphonError::Config(
                "TargetServerEntry region does not match EgressRegion".into(),
            ));
        }
        return Ok(vec![entry]);
    }

    let key = config.datastore_path().to_string_lossy().into_owned();
    let promo_key = promotion_scope_key(config);
    let reg = store_registry().lock();
    let Some(st) = reg.stores.get(&key) else {
        return Ok(Vec::new());
    };
    let promoted = st.promoted_by_network.get(&promo_key);

    let mut promoted_entries: Vec<ServerEntry> = Vec::new();
    let mut rest_entries: Vec<ServerEntry> = Vec::new();
    for e in st.entries.values().filter(|e| {
        config.egress_region.is_empty() || e.region.eq_ignore_ascii_case(&config.egress_region)
    }) {
        if promoted.is_some_and(|t| t == &e.tag) {
            promoted_entries.push(e.clone());
        } else {
            rest_entries.push(e.clone());
        }
    }
    drop(reg);

    rest_entries.shuffle(&mut rand::thread_rng());
    // In `Auto` (`egress_region == ""`), keep the promoted server as one of the parallel worker
    // candidates, while still racing shuffled servers alongside it so changing the underlying
    // proxy node (e.g. US -> JP) naturally switches to a faster nearby Psiphon server if one wins.
    promoted_entries.extend(rest_entries);
    Ok(promoted_entries)
}

async fn http_get_bytes_via_dialer(
    dialer: &Arc<dyn Dialer>,
    raw_url: &str,
    skip_tls_verify: bool,
    cancel: &CancelToken,
) -> Result<Vec<u8>, PsiphonError> {
    let mut current_url = raw_url.trim().to_string();
    for _redirect in 0..4 {
        let parsed = Url::parse(&current_url)
            .map_err(|e| PsiphonError::ServerEntry(format!("invalid RSL URL {current_url:?}: {e}")))?;
        let use_tls = match parsed.scheme() {
            "https" => true,
            "http" => false,
            other => {
                return Err(PsiphonError::ServerEntry(format!(
                    "unsupported RSL URL scheme: {other}"
                )));
            }
        };
        let host = parsed
            .host_str()
            .ok_or_else(|| PsiphonError::ServerEntry("RSL URL missing host".into()))?;
        let host_clean = host.trim_matches(&['[', ']'][..]);
        let port = parsed.port().unwrap_or(if use_tls { 443 } else { 80 });
        let dest = match host_clean.parse::<IpAddr>() {
            Ok(ip) => Socksaddr::from_ip(ip, port),
            Err(_) => Socksaddr {
                host: SocksHost::Fqdn(host_clean.to_string()),
                port,
            },
        };

        let raw_stream = tokio::time::timeout(
            Duration::from_secs(15),
            dialer.dial_stream(cancel, &dest),
        )
        .await
        .map_err(|_| PsiphonError::ServerEntry(format!("RSL TCP connect timeout to {host}:{port}")))?
        .map_err(PsiphonError::Io)?;

        let io_stream: sing::BoxStream = if use_tls {
            let tls = TlsClientOptions {
                server_name: host_clean.to_string(),
                alpn: vec![b"http/1.1".to_vec()],
                insecure: skip_tls_verify,
                ..Default::default()
            }
            .build()?;
            let ts = tokio::time::timeout(Duration::from_secs(12), tls.connect(cancel, raw_stream))
                .await
                .map_err(|_| PsiphonError::ServerEntry("RSL TLS handshake timeout".into()))??;
            ts as sing::BoxStream
        } else {
            raw_stream
        };

        let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(io_stream))
            .await
            .map_err(|e| PsiphonError::ServerEntry(format!("RSL HTTP handshake: {e}")))?;
        tokio::spawn(async move {
            let _ = conn.await;
        });

        let mut req_target = if parsed.path().is_empty() {
            "/".to_string()
        } else {
            parsed.path().to_string()
        };
        if let Some(q) = parsed.query() {
            req_target.push('?');
            req_target.push_str(q);
        }
        let host_hdr = match parsed.port() {
            Some(p) if (use_tls && p != 443) || (!use_tls && p != 80) => format!("{host}:{p}"),
            _ => host.to_string(),
        };

        let req = Request::builder()
            .method(Method::GET)
            .uri(&req_target)
            .header("Host", host_hdr)
            .header("User-Agent", "Mozilla/5.0")
            .header("Accept", "*/*")
            .header("Connection", "close")
            .body(Empty::<Bytes>::new())
            .map_err(|e| PsiphonError::ServerEntry(format!("build RSL HTTP request: {e}")))?;

        let resp = tokio::time::timeout(Duration::from_secs(20), sender.send_request(req))
            .await
            .map_err(|_| PsiphonError::ServerEntry("RSL HTTP response header timeout".into()))?
            .map_err(|e| PsiphonError::ServerEntry(format!("RSL HTTP send_request: {e}")))?;

        let status = resp.status().as_u16();
        if matches!(status, 301 | 302 | 303 | 307 | 308)
            && let Some(loc) = resp.headers().get("location").and_then(|v| v.to_str().ok())
        {
            if let Ok(next_u) = parsed.join(loc) {
                current_url = next_u.to_string();
                continue;
            }
        }
        if !(200..300).contains(&status) {
            return Err(PsiphonError::ServerEntry(format!(
                "RSL download returned HTTP {status}"
            )));
        }

        let collected = tokio::time::timeout(Duration::from_secs(30), resp.into_body().collect())
            .await
            .map_err(|_| PsiphonError::ServerEntry("RSL HTTP body download timeout".into()))?
            .map_err(|e| PsiphonError::ServerEntry(format!("RSL HTTP body read: {e}")))?;
        return Ok(collected.to_bytes().to_vec());
    }
    Err(PsiphonError::ServerEntry("too many RSL HTTP redirects".into()))
}

/// Downloads, RSA-verifies, decompresses, caches, and imports remote Psiphon server entries
/// from `RemoteServerListURLs` / `RemoteServerListUrl` via `dialer`.
pub async fn fetch_remote_server_list(
    config: &Config,
    dialer: &Arc<dyn Dialer>,
    cancel: &CancelToken,
) -> Result<usize, PsiphonError> {
    if config.disable_remote_server_list_fetcher {
        return Ok(0);
    }
    let mut urls: Vec<(String, bool)> = Vec::new();
    for tu in &config.remote_server_list_urls {
        if let Ok(u) = tu.decoded_url()
            && !u.trim().is_empty()
        {
            urls.push((u, tu.skip_verify));
        }
    }
    if urls.is_empty() && !config.remote_server_list_url.trim().is_empty() {
        urls.push((config.remote_server_list_url.trim().to_string(), false));
    }
    if urls.is_empty() {
        return Ok(0);
    }

    let mut last_err = None;
    for (url_str, skip_tls_verify) in urls {
        if cancel.is_cancelled() {
            return Err(PsiphonError::ServerEntry("RSL download cancelled".into()));
        }
        let raw = match http_get_bytes_via_dialer(dialer, &url_str, skip_tls_verify, cancel).await {
            Ok(b) => b,
            Err(e) => {
                last_err = Some(e);
                continue;
            }
        };
        let pubkey = config.remote_server_list_signature_public_key.trim();
        let verified_text = read_authenticated_data_package(&raw, true, pubkey)
            .or_else(|_| read_authenticated_data_package(&raw, false, pubkey));
        match verified_text {
            Ok(text) => {
                let rsl_path = config.remote_server_list_path();
                if let Some(parent) = rsl_path.parent() {
                    let _ = fs::create_dir_all(parent);
                }
                let _ = fs::write(&rsl_path, &raw);
                let count = import_server_entry_lines(config, &text, SERVER_ENTRY_SOURCE_REMOTE, true)?;
                if count > 0 {
                    return Ok(count);
                }
                last_err = Some(PsiphonError::ServerEntry(
                    "RSL package verified but contained 0 valid server entries".into(),
                ));
            }
            Err(e) => {
                last_err = Some(e);
            }
        }
    }
    Err(last_err.unwrap_or_else(|| PsiphonError::ServerEntry("no RSL URLs succeeded".into())))
}

#[cfg(test)]
mod region_promotion_tests {
    use super::*;

    fn hex_entry(ip: &str, region: &str) -> String {
        let json = serde_json::json!({
            "ipAddress": ip,
            "webServerPort": "443",
            "webServerSecret": "sec",
            "webServerCertificate": "cert",
            "sshPort": 22,
            "sshUsername": "u",
            "sshPassword": "p",
            "sshHostKey": "",
            "sshObfuscatedPort": 443,
            "sshObfuscatedKey": "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
            "region": region,
            "capabilities": ["OSSH", "ssh-api-requests"]
        })
        .to_string();
        hex::encode(format!("0 0 0 0 {json}"))
    }

    #[test]
    fn specific_region_promotion_does_not_pin_auto_region() {
        let dir = std::env::temp_dir().join(format!(
            "psiphon_promo_test_{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let _ = fs::create_dir_all(&dir);

        let mut cfg_us = Config {
            data_root_directory: dir.to_string_lossy().into_owned(),
            propagation_channel_id: "FFFFFFFFFFFFFFFF".into(),
            sponsor_id: "FFFFFFFFFFFFFFFF".into(),
            network_id: "test".into(),
            egress_region: "US".into(),
            ..Default::default()
        };
        cfg_us.commit(true).unwrap();
        open_data_store(&cfg_us).unwrap();

        let lines = [
            hex_entry("198.51.100.1", "US"),
            hex_entry("203.0.113.10", "JP"),
            hex_entry("203.0.113.11", "SG"),
            hex_entry("203.0.113.12", "TW"),
        ]
        .join("\n");
        import_server_entry_lines(&cfg_us, &lines, "EMBEDDED", true).unwrap();

        let us_cands = candidate_server_entries(&cfg_us).unwrap();
        assert_eq!(us_cands.len(), 1);
        promote_server_entry(&cfg_us, &us_cands[0].tag);

        let mut cfg_auto = cfg_us.clone();
        cfg_auto.egress_region.clear();
        cfg_auto.commit(true).unwrap();

        // Promoting JP under AUTO must keep JP promoted for AUTO without overwriting US's promotion.
        let auto_cands = candidate_server_entries(&cfg_auto).unwrap();
        assert_eq!(auto_cands.len(), 4);
        let jp_tag = auto_cands
            .iter()
            .find(|e| e.region == "JP")
            .unwrap()
            .tag
            .clone();
        promote_server_entry(&cfg_auto, &jp_tag);

        let auto_after = candidate_server_entries(&cfg_auto).unwrap();
        assert_eq!(auto_after[0].tag, jp_tag);
        let us_after = candidate_server_entries(&cfg_us).unwrap();
        assert_eq!(us_after[0].region, "US");

        let _ = fs::remove_dir_all(&dir);
    }
}

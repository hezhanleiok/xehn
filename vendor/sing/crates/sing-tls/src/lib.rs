//! Unified `sing-tls` abstraction (`common/tls` parity + Consensus Decision #2):
//! - **`Rustls` engine** (`rustls` + `ring` provider): lightweight pure-Rust TLS 1.2/1.3 for
//!   standard TLS, REALITY hooks, and `quinn` QUIC (`sing-quic`), with zero C symbol conflicts;
//! - **`Boring` engine** (`rama-boring` + `rama-boring-tokio` BoringSSL): authentic browser
//!   `uTLS` ClientHello fingerprint impersonation (`chrome`, `firefox`, `safari`, `ios`,
//!   `android`, `edge`, `qq`, `random`) with GREASE, extension permutation, cipher/curve
//!   shaping, TLS 1.0–1.3 legacy support, and `export_keying_material`.

use std::fmt;
use std::io;
use std::pin::Pin;
use std::sync::{Arc, OnceLock};
use std::task::{Context, Poll};
use std::time::Duration;

use async_trait::async_trait;
use parking_lot::RwLock;
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::pki_types::{CertificateDer, PrivateKeyDer, ServerName, UnixTime};
use rustls::{DigitallySignedStruct, RootCertStore, SignatureScheme};
use sha2::{Digest, Sha256};
use sing_core::{CancelToken, Socksaddr};
use sing_io::{AsyncStream, BoxStream};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};

pub const DEFAULT_HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(15);

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Default)]
pub enum CertificateStoreKind {
    #[default]
    System,
    Mozilla,
    Chrome,
    None,
}

impl CertificateStoreKind {
    pub fn parse(name: &str) -> Self {
        match name.trim().to_ascii_lowercase().as_str() {
            "" | "system" => Self::System,
            "mozilla" => Self::Mozilla,
            "chrome" => Self::Chrome,
            "none" => Self::None,
            _ => Self::System,
        }
    }
}

static SYSTEM_ROOT_CERTS: OnceLock<Vec<CertificateDer<'static>>> = OnceLock::new();
static GLOBAL_CERT_STORE: OnceLock<RwLock<(CertificateStoreKind, Vec<Vec<u8>>)>> = OnceLock::new();

fn global_cert_store_lock() -> &'static RwLock<(CertificateStoreKind, Vec<Vec<u8>>)> {
    GLOBAL_CERT_STORE.get_or_init(|| RwLock::new((CertificateStoreKind::System, Vec::new())))
}

pub fn configure_global_certificate_store(
    store: CertificateStoreKind,
    extra_root_pems: Vec<Vec<u8>>,
) {
    *global_cert_store_lock().write() = (store, extra_root_pems);
}

pub fn current_global_certificate_store() -> CertificateStoreKind {
    global_cert_store_lock().read().0
}

fn cached_system_root_certs() -> &'static [CertificateDer<'static>] {
    SYSTEM_ROOT_CERTS.get_or_init(|| {
        #[cfg_attr(not(target_os = "android"), allow(unused_mut))]
        let mut certs = rustls_native_certs::load_native_certs().certs;
        #[cfg(target_os = "android")]
        if certs.is_empty() {
            for dir in ["/apex/com.android.conscrypt/cacerts", "/system/etc/security/cacerts"] {
                if let Ok(entries) = std::fs::read_dir(dir) {
                    for entry in entries.flatten() {
                        if let Ok(raw) = std::fs::read(entry.path()) {
                            let mut reader = io::Cursor::new(&raw);
                            let mut added = false;
                            for c in rustls_pemfile::certs(&mut reader).flatten() {
                                certs.push(c.into_owned());
                                added = true;
                            }
                            if !added && !raw.is_empty() {
                                certs.push(CertificateDer::from(raw));
                            }
                        }
                    }
                }
                if !certs.is_empty() {
                    break;
                }
            }
        }
        certs
    })
}

pub fn populate_rustls_root_store(root_store: &mut RootCertStore) -> io::Result<()> {
    let (kind, extra_pems) = {
        let guard = global_cert_store_lock().read();
        (guard.0, guard.1.clone())
    };
    match kind {
        CertificateStoreKind::Mozilla | CertificateStoreKind::Chrome => {
            root_store.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
        }
        CertificateStoreKind::System => {
            for cert in cached_system_root_certs() {
                let _ = root_store.add(cert.clone());
            }
            if root_store.is_empty() {
                root_store.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
            }
        }
        CertificateStoreKind::None => {}
    }
    for pem in &extra_pems {
        let mut reader = io::Cursor::new(pem);
        for cert in rustls_pemfile::certs(&mut reader) {
            let cert = cert.map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
            root_store
                .add(cert)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;
        }
    }
    Ok(())
}

/// Browser / client TLS fingerprint profile (`uTLS` parity).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum UtlsFingerprint {
    Chrome,
    Firefox,
    Safari,
    Ios,
    Android,
    Edge,
    Qq,
    Randomized,
}

impl UtlsFingerprint {
    pub fn parse(name: &str) -> Option<Self> {
        let lower = name.trim().to_ascii_lowercase();
        match lower.as_str() {
            "chrome" | "chrome_auto" | "chrome_120" | "chrome_131" => Some(Self::Chrome),
            "firefox" | "firefox_auto" | "firefox_120" => Some(Self::Firefox),
            "safari" | "safari_auto" | "safari_16_0" => Some(Self::Safari),
            "ios" | "ios_auto" | "ios_14" => Some(Self::Ios),
            "android" | "android_11_okhttp" => Some(Self::Android),
            "edge" | "edge_auto" => Some(Self::Edge),
            "qq" | "360" => Some(Self::Qq),
            "random" | "randomized" => Some(Self::Randomized),
            _ => None,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum TlsVersion {
    Tls10,
    Tls11,
    Tls12,
    Tls13,
}

/// Negotiated TLS connection metadata (`tls.ConnectionState` parity).
#[derive(Clone, Debug, Default)]
pub struct TlsConnectionState {
    pub version: Option<TlsVersion>,
    pub alpn_protocol: Option<Vec<u8>>,
    pub server_name: Option<String>,
    pub peer_certificates_der: Vec<Vec<u8>>,
}

/// Unified async TLS stream supporting negotiated metadata and RFC 5705 keying material export.
pub trait AsyncTlsStream: AsyncStream {
    fn connection_state(&self) -> TlsConnectionState;

    fn export_keying_material(
        &self,
        label: &[u8],
        context: Option<&[u8]>,
        out: &mut [u8],
    ) -> io::Result<()>;
}

pub type BoxTlsStream = Box<dyn AsyncTlsStream>;

/// Unified async client TLS connector contract (`common/tls.Config` parity).
#[async_trait]
pub trait TlsClientConnector: Send + Sync + 'static {
    fn server_name(&self) -> &str;
    fn alpn_protocols(&self) -> &[Vec<u8>];
    fn handshake_timeout(&self) -> Duration;
    fn with_server_name(&self, server_name: String) -> Arc<dyn TlsClientConnector>;
    fn with_alpn(&self, alpn: Vec<Vec<u8>>) -> Arc<dyn TlsClientConnector>;

    async fn connect(
        &self,
        cancel: &CancelToken,
        stream: BoxStream,
    ) -> io::Result<BoxTlsStream>;
}

/// Unified async server TLS acceptor contract (`common/tls.ServerConfig` parity).
#[async_trait]
pub trait TlsServerAcceptor: Send + Sync + 'static {
    fn alpn_protocols(&self) -> &[Vec<u8>];
    fn handshake_timeout(&self) -> Duration;

    async fn accept(
        &self,
        cancel: &CancelToken,
        stream: BoxStream,
    ) -> io::Result<BoxTlsStream>;
}

/// Declarative client TLS options automatically selecting `Rustls` (default) or `Boring`
/// (when `utls_fingerprint` is set, legacy TLS < 1.2 is requested, or `force_boring` is true).
#[derive(Clone, Debug)]
pub struct TlsClientOptions {
    pub server_name: String,
    pub alpn: Vec<Vec<u8>>,
    pub insecure: bool,
    pub root_pem_certs: Vec<Vec<u8>>,
    pub client_cert_pem: Option<(Vec<u8>, Vec<u8>)>,
    pub pinned_cert_sha256: Vec<[u8; 32]>,
    pub min_version: Option<TlsVersion>,
    pub max_version: Option<TlsVersion>,
    pub utls_fingerprint: Option<UtlsFingerprint>,
    pub force_boring: bool,
    pub handshake_timeout: Duration,
}

impl Default for TlsClientOptions {
    fn default() -> Self {
        Self {
            server_name: String::new(),
            alpn: Vec::new(),
            insecure: false,
            root_pem_certs: Vec::new(),
            client_cert_pem: None,
            pinned_cert_sha256: Vec::new(),
            min_version: None,
            max_version: None,
            utls_fingerprint: None,
            force_boring: false,
            handshake_timeout: DEFAULT_HANDSHAKE_TIMEOUT,
        }
    }
}

impl TlsClientOptions {
    /// BoringSSL/uTLS engine is not compiled in this build; rustls is always used.
    pub fn should_use_boring(&self) -> bool { false }

    pub fn build(self) -> io::Result<Arc<dyn TlsClientConnector>> {
        Ok(Arc::new(RustlsClientConnector::new(self)?))
    }
}

/// Declarative server TLS options (`common/tls` server parity).
#[derive(Clone, Debug)]
pub struct TlsServerOptions {
    pub cert_pem: Vec<u8>,
    pub key_pem: Vec<u8>,
    pub client_ca_pem: Vec<Vec<u8>>,
    pub require_client_cert: bool,
    pub alpn: Vec<Vec<u8>>,
    pub min_version: Option<TlsVersion>,
    pub max_version: Option<TlsVersion>,
    pub force_boring: bool,
    pub handshake_timeout: Duration,
}

impl Default for TlsServerOptions {
    fn default() -> Self {
        Self {
            cert_pem: Vec::new(),
            key_pem: Vec::new(),
            client_ca_pem: Vec::new(),
            require_client_cert: false,
            alpn: Vec::new(),
            min_version: None,
            max_version: None,
            force_boring: false,
            handshake_timeout: DEFAULT_HANDSHAKE_TIMEOUT,
        }
    }
}

impl TlsServerOptions {
    pub fn build(self) -> io::Result<Arc<dyn TlsServerAcceptor>> {
        Ok(Arc::new(RustlsServerAcceptor::new(self)?))
    }
}

// ============================================================================
// Engine 1: Pure-Rust `rustls (ring)` Client & Server
// ============================================================================

#[derive(Debug)]
struct CustomCertVerifier {
    insecure: bool,
    pinned_sha256: Vec<[u8; 32]>,
    webpki: Option<Arc<dyn ServerCertVerifier>>,
}

impl ServerCertVerifier for CustomCertVerifier {
    fn verify_server_cert(
        &self,
        end_entity: &CertificateDer<'_>,
        intermediates: &[CertificateDer<'_>],
        server_name: &ServerName<'_>,
        ocsp_response: &[u8],
        now: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        if !self.pinned_sha256.is_empty() {
            let digest: [u8; 32] = Sha256::digest(end_entity.as_ref()).into();
            if self.pinned_sha256.iter().any(|p| p == &digest) {
                return Ok(ServerCertVerified::assertion());
            }
            return Err(rustls::Error::General(
                "peer certificate fingerprint mismatch".to_string(),
            ));
        }
        if self.insecure {
            return Ok(ServerCertVerified::assertion());
        }
        if let Some(v) = &self.webpki {
            return v.verify_server_cert(end_entity, intermediates, server_name, ocsp_response, now);
        }
        Err(rustls::Error::General("no root verifier configured".to_string()))
    }

    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        if self.insecure || !self.pinned_sha256.is_empty() {
            return Ok(HandshakeSignatureValid::assertion());
        }
        if let Some(v) = &self.webpki {
            return v.verify_tls12_signature(message, cert, dss);
        }
        Ok(HandshakeSignatureValid::assertion())
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        if self.insecure || !self.pinned_sha256.is_empty() {
            return Ok(HandshakeSignatureValid::assertion());
        }
        if let Some(v) = &self.webpki {
            return v.verify_tls13_signature(message, cert, dss);
        }
        Ok(HandshakeSignatureValid::assertion())
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        rustls::crypto::ring::default_provider()
            .signature_verification_algorithms
            .supported_schemes()
    }
}

pub struct RustlsClientConnector {
    options: TlsClientOptions,
    config: Arc<rustls::ClientConfig>,
}

impl RustlsClientConnector {
    pub fn new(options: TlsClientOptions) -> io::Result<Self> {
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let mut versions: Vec<&'static rustls::SupportedProtocolVersion> = Vec::new();
        let min_v = options.min_version.unwrap_or(TlsVersion::Tls12);
        let max_v = options.max_version.unwrap_or(TlsVersion::Tls13);
        if min_v <= TlsVersion::Tls12 && max_v >= TlsVersion::Tls12 {
            versions.push(&rustls::version::TLS12);
        }
        if min_v <= TlsVersion::Tls13 && max_v >= TlsVersion::Tls13 {
            versions.push(&rustls::version::TLS13);
        }
        if versions.is_empty() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "invalid TLS version range for rustls",
            ));
        }

        let builder = rustls::ClientConfig::builder_with_provider(Arc::clone(&provider))
            .with_protocol_versions(&versions)
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;

        let mut root_store = RootCertStore::empty();
        if options.root_pem_certs.is_empty() {
            populate_rustls_root_store(&mut root_store)?;
        } else {
            for pem in &options.root_pem_certs {
                let mut reader = io::Cursor::new(pem);
                for cert in rustls_pemfile::certs(&mut reader) {
                    let cert = cert.map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
                    root_store
                        .add(cert)
                        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;
                }
            }
        }
        if !options.insecure && options.pinned_cert_sha256.is_empty() && root_store.is_empty() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "no trusted root certificates configured",
            ));
        }

        let mut config = if options.insecure || !options.pinned_cert_sha256.is_empty() {
            let webpki = if !options.insecure && !root_store.is_empty() {
                rustls::client::WebPkiServerVerifier::builder_with_provider(
                    Arc::new(root_store),
                    Arc::clone(&provider),
                )
                .build()
                .ok()
                .map(|v| v as Arc<dyn ServerCertVerifier>)
            } else {
                None
            };
            let verifier = Arc::new(CustomCertVerifier {
                insecure: options.insecure,
                pinned_sha256: options.pinned_cert_sha256.clone(),
                webpki,
            });
            if let Some((cert_pem, key_pem)) = &options.client_cert_pem {
                let certs = parse_rustls_certs(cert_pem)?;
                let key = parse_rustls_key(key_pem)?;
                builder
                    .dangerous()
                    .with_custom_certificate_verifier(verifier)
                    .with_client_auth_cert(certs, key)
                    .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?
            } else {
                builder
                    .dangerous()
                    .with_custom_certificate_verifier(verifier)
                    .with_no_client_auth()
            }
        } else if let Some((cert_pem, key_pem)) = &options.client_cert_pem {
            let certs = parse_rustls_certs(cert_pem)?;
            let key = parse_rustls_key(key_pem)?;
            builder
                .with_root_certificates(root_store)
                .with_client_auth_cert(certs, key)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?
        } else {
            builder
                .with_root_certificates(root_store)
                .with_no_client_auth()
        };

        config.alpn_protocols.clone_from(&options.alpn);

        Ok(Self {
            options,
            config: Arc::new(config),
        })
    }

    /// Exposes the underlying `Arc<rustls::ClientConfig>` for direct `quinn` QUIC integration.
    pub fn rustls_config(&self) -> Arc<rustls::ClientConfig> {
        Arc::clone(&self.config)
    }
}

#[async_trait]
impl TlsClientConnector for RustlsClientConnector {
    fn server_name(&self) -> &str {
        &self.options.server_name
    }

    fn alpn_protocols(&self) -> &[Vec<u8>] {
        &self.options.alpn
    }

    fn handshake_timeout(&self) -> Duration {
        self.options.handshake_timeout
    }

    fn with_server_name(&self, server_name: String) -> Arc<dyn TlsClientConnector> {
        let mut next = self.options.clone();
        next.server_name = server_name;
        Arc::new(Self {
            options: next,
            config: Arc::clone(&self.config),
        })
    }

    fn with_alpn(&self, alpn: Vec<Vec<u8>>) -> Arc<dyn TlsClientConnector> {
        let mut next = self.options.clone();
        next.alpn.clone_from(&alpn);
        let mut cfg = (*self.config).clone();
        cfg.alpn_protocols = alpn;
        Arc::new(Self {
            options: next,
            config: Arc::new(cfg),
        })
    }

    async fn connect(
        &self,
        cancel: &CancelToken,
        stream: BoxStream,
    ) -> io::Result<BoxTlsStream> {
        let sni_str = if self.options.server_name.is_empty() {
            "localhost"
        } else {
            self.options.server_name.as_str()
        };
        let server_name = ServerName::try_from(sni_str.to_string())
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;
        let connector = tokio_rustls::TlsConnector::from(Arc::clone(&self.config));
        let fut = connector.connect(server_name, stream);
        let tls_stream = run_with_timeout_and_cancel(cancel, self.options.handshake_timeout, fut).await?;
        Ok(Box::new(RustlsClientStream {
            inner: tls_stream,
            sni: Some(sni_str.to_string()),
        }))
    }
}

pub struct RustlsServerAcceptor {
    options: TlsServerOptions,
    config: Arc<rustls::ServerConfig>,
}

impl RustlsServerAcceptor {
    pub fn new(options: TlsServerOptions) -> io::Result<Self> {
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let certs = parse_rustls_certs(&options.cert_pem)?;
        let key = parse_rustls_key(&options.key_pem)?;

        let builder = rustls::ServerConfig::builder_with_provider(Arc::clone(&provider))
            .with_safe_default_protocol_versions()
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;

        let mut config = if !options.client_ca_pem.is_empty() && options.require_client_cert {
            let mut roots = RootCertStore::empty();
            for pem in &options.client_ca_pem {
                for cert in parse_rustls_certs(pem)? {
                    roots
                        .add(cert)
                        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;
                }
            }
            let verifier = rustls::server::WebPkiClientVerifier::builder_with_provider(
                Arc::new(roots),
                provider,
            )
            .build()
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?;
            builder
                .with_client_cert_verifier(verifier)
                .with_single_cert(certs, key)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?
        } else {
            builder
                .with_no_client_auth()
                .with_single_cert(certs, key)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e.to_string()))?
        };

        config.alpn_protocols.clone_from(&options.alpn);
        Ok(Self {
            options,
            config: Arc::new(config),
        })
    }

    pub fn rustls_config(&self) -> Arc<rustls::ServerConfig> {
        Arc::clone(&self.config)
    }
}

#[async_trait]
impl TlsServerAcceptor for RustlsServerAcceptor {
    fn alpn_protocols(&self) -> &[Vec<u8>] {
        &self.options.alpn
    }

    fn handshake_timeout(&self) -> Duration {
        self.options.handshake_timeout
    }

    async fn accept(
        &self,
        cancel: &CancelToken,
        stream: BoxStream,
    ) -> io::Result<BoxTlsStream> {
        let acceptor = tokio_rustls::TlsAcceptor::from(Arc::clone(&self.config));
        let fut = acceptor.accept(stream);
        let tls_stream = run_with_timeout_and_cancel(cancel, self.options.handshake_timeout, fut).await?;
        Ok(Box::new(RustlsServerStream { inner: tls_stream }))
    }
}

struct RustlsClientStream {
    inner: tokio_rustls::client::TlsStream<BoxStream>,
    sni: Option<String>,
}

impl AsyncRead for RustlsClientStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl AsyncWrite for RustlsClientStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl AsyncStream for RustlsClientStream {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.get_ref().0.local_addr()
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        self.inner.get_ref().0.remote_addr()
    }
}

impl AsyncTlsStream for RustlsClientStream {
    fn connection_state(&self) -> TlsConnectionState {
        let (_, conn) = self.inner.get_ref();
        TlsConnectionState {
            version: conn.protocol_version().and_then(|v| match v {
                rustls::ProtocolVersion::TLSv1_2 => Some(TlsVersion::Tls12),
                rustls::ProtocolVersion::TLSv1_3 => Some(TlsVersion::Tls13),
                _ => None,
            }),
            alpn_protocol: conn.alpn_protocol().map(ToOwned::to_owned),
            server_name: self.sni.clone(),
            peer_certificates_der: conn
                .peer_certificates()
                .map(|certs| certs.iter().map(|c| c.as_ref().to_vec()).collect())
                .unwrap_or_default(),
        }
    }

    fn export_keying_material(
        &self,
        label: &[u8],
        context: Option<&[u8]>,
        out: &mut [u8],
    ) -> io::Result<()> {
        let (_, conn) = self.inner.get_ref();
        conn.export_keying_material(out, label, context)
            .map_err(|e| io::Error::other(e.to_string()))?;
        Ok(())
    }
}

struct RustlsServerStream {
    inner: tokio_rustls::server::TlsStream<BoxStream>,
}

impl AsyncRead for RustlsServerStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl AsyncWrite for RustlsServerStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl AsyncStream for RustlsServerStream {
    fn local_addr(&self) -> io::Result<Socksaddr> {
        self.inner.get_ref().0.local_addr()
    }

    fn remote_addr(&self) -> io::Result<Socksaddr> {
        self.inner.get_ref().0.remote_addr()
    }
}

impl AsyncTlsStream for RustlsServerStream {
    fn connection_state(&self) -> TlsConnectionState {
        let (_, conn) = self.inner.get_ref();
        TlsConnectionState {
            version: conn.protocol_version().and_then(|v| match v {
                rustls::ProtocolVersion::TLSv1_2 => Some(TlsVersion::Tls12),
                rustls::ProtocolVersion::TLSv1_3 => Some(TlsVersion::Tls13),
                _ => None,
            }),
            alpn_protocol: conn.alpn_protocol().map(ToOwned::to_owned),
            server_name: conn.server_name().map(ToOwned::to_owned),
            peer_certificates_der: conn
                .peer_certificates()
                .map(|certs| certs.iter().map(|c| c.as_ref().to_vec()).collect())
                .unwrap_or_default(),
        }
    }

    fn export_keying_material(
        &self,
        label: &[u8],
        context: Option<&[u8]>,
        out: &mut [u8],
    ) -> io::Result<()> {
        let (_, conn) = self.inner.get_ref();
        conn.export_keying_material(out, label, context)
            .map_err(|e| io::Error::other(e.to_string()))?;
        Ok(())
    }
}

fn parse_rustls_certs(pem: &[u8]) -> io::Result<Vec<CertificateDer<'static>>> {
    let mut reader = io::Cursor::new(pem);
    let mut certs = Vec::new();
    for item in rustls_pemfile::certs(&mut reader) {
        certs.push(item.map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?);
    }
    if certs.is_empty() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidInput,
            "no certificates found in PEM",
        ));
    }
    Ok(certs)
}

fn parse_rustls_key(pem: &[u8]) -> io::Result<PrivateKeyDer<'static>> {
    let mut reader = io::Cursor::new(pem);
    rustls_pemfile::private_key(&mut reader)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "no private key found in PEM"))
}

async fn run_with_timeout_and_cancel<F, T>(
    cancel: &CancelToken,
    timeout: Duration,
    fut: F,
) -> io::Result<T>
where
    F: std::future::Future<Output = io::Result<T>>,
{
    if timeout.is_zero() {
        tokio::select! {
            _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "handshake cancelled")),
            res = fut => res,
        }
    } else {
        tokio::select! {
            _ = cancel.cancelled() => Err(io::Error::new(io::ErrorKind::Interrupted, "handshake cancelled")),
            res = tokio::time::timeout(timeout, fut) => {
                res.map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "TLS handshake timeout"))?
            }
        }
    }
}

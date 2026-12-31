use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::Duration;

use aes::Aes256;
use base64::Engine;
use base64::engine::general_purpose::STANDARD as BASE64_STD;
use bytes::Bytes;
use crypto_box::aead::Aead;
use crypto_box::{PublicKey as BoxPublicKey, SalsaBox, SecretKey as BoxSecretKey};
use ctr::cipher::{KeyIvInit, StreamCipher};
use hkdf::Hkdf;
use http::{Method, Request, Uri};
use http_body_util::{BodyExt, Full};
use hyper_util::rt::{TokioExecutor, TokioIo};
use rand::{Rng, RngCore};
use serde::{Deserialize, Serialize};
use sha2::Sha256;
use sing::{
    AsyncStream, BoxStream, CancelToken, Dialer, SocksHost, Socksaddr, TlsClientOptions,
    UtlsFingerprint,
};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, DuplexStream, ReadBuf};

use crate::config::tunnel_protocol_base;
use crate::error::PsiphonError;
use crate::obfuscator::{OBFUSCATE_MIN_PADDING, deobfuscate_client_blob, obfuscate_client_blob};

pub const MEEK_PROTOCOL_VERSION: u8 = 4;
pub const MEEK_COOKIE_MAX_PADDING: usize = 256;
pub const MEEK_MAX_REQUEST_PAYLOAD: usize = 65_536;

type Aes256Ctr = ctr::Ctr128BE<Aes256>;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MeekCookieData {
    #[serde(rename = "v")]
    pub version: u8,
    #[serde(rename = "p", default, skip_serializing_if = "std::ops::Not::not")]
    pub payload_padding: bool,
    #[serde(rename = "t")]
    pub tunnel_protocol: String,
}

/// Builds the initial Psiphon Meek cookie `(cookie_name, base64_cookie_value)`:
/// `JSON(MeekCookieData) -> NaCl SalsaBox(ephemeral_priv, server_pub, nonce=[0;24]) -> OSSH RC4(meek_obf_key, pad 32..256) -> Base64`.
pub fn build_meek_initial_cookie(
    protocol: &str,
    payload_padding: bool,
    cookie_pubkey_b64: &str,
    meek_obfuscated_key: &str,
) -> Result<(String, String), PsiphonError> {
    let srv_pub_bytes = BASE64_STD
        .decode(cookie_pubkey_b64.trim())
        .map_err(|e| PsiphonError::Meek(format!("Meek cookie pubkey b64: {e}")))?;
    let srv_pub_arr: [u8; 32] = srv_pub_bytes
        .try_into()
        .map_err(|_| PsiphonError::Meek("Meek cookie pubkey != 32B".into()))?;

    let cookie_json = serde_json::to_vec(&MeekCookieData {
        version: MEEK_PROTOCOL_VERSION,
        payload_padding,
        tunnel_protocol: tunnel_protocol_base(protocol).to_string(),
    })
    .map_err(|e| PsiphonError::Meek(format!("marshal MeekCookieData: {e}")))?;

    let mut eph_raw = [0u8; 32];
    let mut rng = rand::thread_rng();
    rng.fill_bytes(&mut eph_raw);
    eph_raw[0] &= 248;
    eph_raw[31] = (eph_raw[31] & 127) | 64;

    let eph_sk = BoxSecretKey::from(eph_raw);
    let eph_pk = eph_sk.public_key();
    let srv_pk = BoxPublicKey::from(srv_pub_arr);
    let salsa = SalsaBox::new(&srv_pk, &eph_sk);
    let zero_nonce = crypto_box::Nonce::from([0u8; 24]);
    let boxed = salsa
        .encrypt(&zero_nonce, cookie_json.as_slice())
        .map_err(|_| PsiphonError::Meek("Meek cookie SalsaBox seal failed".into()))?;

    let mut encrypted_cookie = Vec::with_capacity(32 + boxed.len());
    encrypted_cookie.extend_from_slice(eph_pk.as_bytes());
    encrypted_cookie.extend_from_slice(&boxed);

    let obfuscated = obfuscate_client_blob(
        meek_obfuscated_key,
        OBFUSCATE_MIN_PADDING,
        MEEK_COOKIE_MAX_PADDING,
        &encrypted_cookie,
    );
    let cookie_val = BASE64_STD.encode(obfuscated);
    let cookie_name = pick_meek_cookie_name(&mut rng);
    Ok((cookie_name, cookie_val))
}

/// Decodes a client's initial Meek cookie (used for server verification in E2E tests).
pub fn open_meek_initial_cookie(
    cookie_val_b64: &str,
    server_priv_clamped: &[u8; 32],
    meek_obfuscated_key: &str,
) -> Result<MeekCookieData, PsiphonError> {
    let obf = BASE64_STD
        .decode(cookie_val_b64.trim())
        .map_err(|e| PsiphonError::Meek(format!("cookie b64: {e}")))?;
    let encrypted = deobfuscate_client_blob(meek_obfuscated_key, MEEK_COOKIE_MAX_PADDING, &obf)?;
    if encrypted.len() < 48 {
        return Err(PsiphonError::Meek("encrypted cookie < 48B".into()));
    }
    let mut eph_arr = [0u8; 32];
    eph_arr.copy_from_slice(&encrypted[..32]);
    let eph_pk = BoxPublicKey::from(eph_arr);
    let srv_sk = BoxSecretKey::from(*server_priv_clamped);
    let salsa = SalsaBox::new(&eph_pk, &srv_sk);
    let zero_nonce = crypto_box::Nonce::from([0u8; 24]);
    let plain = salsa
        .decrypt(&zero_nonce, &encrypted[32..])
        .map_err(|_| PsiphonError::Meek("Meek cookie SalsaBox open failed".into()))?;
    serde_json::from_slice(&plain)
        .map_err(|e| PsiphonError::Meek(format!("MeekCookieData JSON: {e}")))
}

fn pick_meek_cookie_name<R: Rng>(rng: &mut R) -> String {
    if rng.gen_bool(0.5) {
        let ch = (b'A' + rng.gen_range(0..26)) as char;
        ch.to_string()
    } else {
        let len = rng.gen_range(2..=8);
        const ALPHABET: &[u8] = b"abcdefghijklmnopqrstuvwxyz_";
        (0..len)
            .map(|_| ALPHABET[rng.gen_range(0..ALPHABET.len())] as char)
            .collect()
    }
}

/// Meekv4 stateful `AES-256-CTR` payload padding codec (`"p": true`).
pub struct MeekPayloadPadder {
    tx_ctr: Aes256Ctr,
    rx_ctr: Aes256Ctr,
}

impl MeekPayloadPadder {
    pub fn new_client(meek_obfuscated_key: &str, initial_cookie_b64: &str) -> Self {
        let req_key = derive_pad_key(
            meek_obfuscated_key,
            initial_cookie_b64,
            b"meek-payload-padding-requests",
        );
        let resp_key = derive_pad_key(
            meek_obfuscated_key,
            initial_cookie_b64,
            b"meek-payload-padding-responses",
        );
        Self {
            tx_ctr: Aes256Ctr::new((&req_key).into(), (&[0u8; 16]).into()),
            rx_ctr: Aes256Ctr::new((&resp_key).into(), (&[0u8; 16]).into()),
        }
    }

    pub fn new_server(meek_obfuscated_key: &str, initial_cookie_b64: &str) -> Self {
        let req_key = derive_pad_key(
            meek_obfuscated_key,
            initial_cookie_b64,
            b"meek-payload-padding-requests",
        );
        let resp_key = derive_pad_key(
            meek_obfuscated_key,
            initial_cookie_b64,
            b"meek-payload-padding-responses",
        );
        Self {
            tx_ctr: Aes256Ctr::new((&resp_key).into(), (&[0u8; 16]).into()),
            rx_ctr: Aes256Ctr::new((&req_key).into(), (&[0u8; 16]).into()),
        }
    }

    pub fn frame_outgoing(&mut self, data: &[u8], empty_pad_len: usize) -> Vec<u8> {
        if !data.is_empty() {
            let mut hdr = [0x00u8];
            self.tx_ctr.apply_keystream(&mut hdr);
            let mut out = Vec::with_capacity(1 + data.len());
            out.push(hdr[0]);
            out.extend_from_slice(data);
            out
        } else if empty_pad_len == 0 {
            Vec::new()
        } else {
            let clamped = empty_pad_len.min(u16::MAX as usize);
            let len_be = (clamped as u16).to_be_bytes();
            let mut hdr = [0x01u8, len_be[0], len_be[1]];
            self.tx_ctr.apply_keystream(&mut hdr);
            let mut out = Vec::with_capacity(3 + clamped);
            out.extend_from_slice(&hdr);
            out.resize(3 + clamped, 0);
            rand::thread_rng().fill_bytes(&mut out[3..]);
            out
        }
    }

    pub fn unframe_incoming(&mut self, wire: &[u8]) -> Result<Vec<u8>, PsiphonError> {
        if wire.is_empty() {
            return Ok(Vec::new());
        }
        let mut flag = [wire[0]];
        self.rx_ctr.apply_keystream(&mut flag);
        match flag[0] {
            0x00 => Ok(wire[1..].to_vec()),
            0x01 => {
                if wire.len() < 3 {
                    return Err(PsiphonError::Meek("truncated Meekv4 padding header".into()));
                }
                let mut len_bytes = [wire[1], wire[2]];
                self.rx_ctr.apply_keystream(&mut len_bytes);
                let pad_len = u16::from_be_bytes(len_bytes) as usize;
                if wire.len() != 3 + pad_len {
                    return Err(PsiphonError::Meek("Meekv4 padding length mismatch".into()));
                }
                Ok(Vec::new())
            }
            other => Err(PsiphonError::Meek(format!(
                "unknown Meekv4 frame prefix: 0x{other:02x}"
            ))),
        }
    }
}

fn derive_pad_key(meek_obf_key: &str, initial_cookie_b64: &str, info: &[u8]) -> [u8; 32] {
    let hk = Hkdf::<Sha256>::new(
        Some(initial_cookie_b64.as_bytes()),
        meek_obf_key.as_bytes(),
    );
    let mut key = [0u8; 32];
    hk.expand(info, &mut key).expect("32B Meek pad key");
    key
}

#[derive(Debug, Clone)]
pub struct MeekDialSpec {
    pub protocol: String,
    pub dial_host: String,
    pub dial_port: u16,
    pub use_tls: bool,
    pub sni_server_name: String,
    pub alpn_protocols: Vec<String>,
    pub skip_cert_verify: bool,
    pub host_header: String,
    pub cookie_pubkey_b64: String,
    pub meek_obfuscated_key: String,
    pub payload_padding: bool,
}

pub struct DuplexBoxStream(pub DuplexStream);

impl AsyncRead for DuplexBoxStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_read(cx, buf)
    }
}

impl AsyncWrite for DuplexBoxStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        Pin::new(&mut self.0).poll_write(cx, buf)
    }
    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_flush(cx)
    }
    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.0).poll_shutdown(cx)
    }
}

impl AsyncStream for DuplexBoxStream {}

/// Dials an HTTP/1.1 or HTTP/2 Meek session (`UNFRONTED-MEEK-*` / `FRONTED-MEEK-*` / `FRONTED-MEEK-CDN-*`),
/// returning a full-duplex `BoxStream` backed by Psiphon's sequential `POST /` relay loop.
pub async fn dial_meek_stream(
    cancel: &CancelToken,
    dialer: Arc<dyn Dialer>,
    spec: MeekDialSpec,
) -> Result<BoxStream, PsiphonError> {
    let (cookie_name, initial_cookie_val) = build_meek_initial_cookie(
        &spec.protocol,
        spec.payload_padding,
        &spec.cookie_pubkey_b64,
        &spec.meek_obfuscated_key,
    )?;

    let mut padder = spec
        .payload_padding
        .then(|| MeekPayloadPadder::new_client(&spec.meek_obfuscated_key, &initial_cookie_val));

    let target = {
        let sa = Socksaddr::parse(&format!("{}:{}", spec.dial_host, spec.dial_port));
        if sa.host == SocksHost::Empty {
            Socksaddr {
                host: SocksHost::Fqdn(spec.dial_host.clone()),
                port: spec.dial_port,
            }
        } else {
            sa
        }
    };

    let raw = dialer.dial_stream(cancel, &target).await?;
    let mut negotiated_h2 = false;
    let transport: BoxStream = if spec.use_tls {
        let alpn = if spec.alpn_protocols.is_empty() {
            vec![b"http/1.1".to_vec()]
        } else {
            spec.alpn_protocols
                .iter()
                .map(|a| a.as_bytes().to_vec())
                .collect()
        };
        let tls = TlsClientOptions {
            server_name: spec.sni_server_name.clone(),
            alpn,
            insecure: spec.skip_cert_verify,
            utls_fingerprint: Some(UtlsFingerprint::Chrome),
            force_boring: true,
            ..Default::default()
        }
        .build()?;
        let tls_stream = tls.connect(cancel, raw).await?;
        negotiated_h2 = tls_stream
            .connection_state()
            .alpn_protocol
            .as_deref()
            == Some(b"h2");
        tls_stream as BoxStream
    } else {
        raw
    };

    let mut h1_sender = None;
    let mut h2_sender = None;
    if negotiated_h2 {
        let (sender, conn) = hyper::client::conn::http2::handshake(
            TokioExecutor::new(),
            TokioIo::new(transport),
        )
        .await
        .map_err(|e| PsiphonError::Meek(format!("Meek H2 handshake: {e}")))?;
        tokio::spawn(async move {
            let _ = conn.await;
        });
        h2_sender = Some(sender);
    } else {
        let (sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(transport))
            .await
            .map_err(|e| PsiphonError::Meek(format!("Meek H1 handshake: {e}")))?;
        tokio::spawn(async move {
            let _ = conn.await;
        });
        h1_sender = Some(sender);
    }

    let (caller_side, mut worker_side) = tokio::io::duplex(128 * 1024);
    let loop_cancel = cancel.child();

    tokio::spawn(async move {
        let mut active_cookie_val = initial_cookie_val;
        let mut poll_delay = Duration::from_millis(20);
        let mut out_buf = vec![0u8; MEEK_MAX_REQUEST_PAYLOAD];

        loop {
            let n_read = if poll_delay.is_zero() {
                match tokio::time::timeout(Duration::from_millis(2), worker_side.read(&mut out_buf))
                    .await
                {
                    Ok(Ok(0)) => break,
                    Ok(Ok(n)) => n,
                    Ok(Err(_)) => break,
                    Err(_) => 0,
                }
            } else {
                tokio::select! {
                    _ = loop_cancel.cancelled() => break,
                    res = tokio::time::timeout(poll_delay, worker_side.read(&mut out_buf)) => {
                        match res {
                            Ok(Ok(0)) => break,
                            Ok(Ok(n)) => n,
                            Ok(Err(_)) => break,
                            Err(_) => 0,
                        }
                    }
                }
            };

            let raw_slice = &out_buf[..n_read];
            let wire_req_body = match padder.as_mut() {
                Some(p) => p.frame_outgoing(raw_slice, if raw_slice.is_empty() { 32 } else { 0 }),
                None => raw_slice.to_vec(),
            };

            let cookie_hdr = format!("{cookie_name}={active_cookie_val}");
            let roundtrip_res = if let Some(ref mut s2) = h2_sender {
                send_meek_h2(s2, &spec.host_header, &cookie_hdr, wire_req_body).await
            } else if let Some(ref mut s1) = h1_sender {
                send_meek_h1(s1, &spec.host_header, &cookie_hdr, wire_req_body).await
            } else {
                break;
            };

            let Ok((new_session_opt, resp_bytes)) = roundtrip_res else {
                break;
            };
            if let Some(sess_id) = new_session_opt {
                active_cookie_val = sess_id;
            }

            let downstream = match padder.as_mut() {
                Some(p) => match p.unframe_incoming(&resp_bytes) {
                    Ok(d) => d,
                    Err(_) => break,
                },
                None => resp_bytes.to_vec(),
            };

            let had_traffic = n_read > 0 || !downstream.is_empty();
            if !downstream.is_empty() && worker_side.write_all(&downstream).await.is_err() {
                break;
            }

            if had_traffic {
                poll_delay = Duration::ZERO;
            } else if poll_delay.is_zero() {
                poll_delay = Duration::from_millis(50);
            } else {
                poll_delay = (poll_delay * 3 / 2).min(Duration::from_secs(2));
            }
        }
    });

    Ok(Box::new(DuplexBoxStream(caller_side)))
}

async fn send_meek_h1(
    sender: &mut hyper::client::conn::http1::SendRequest<Full<Bytes>>,
    host_header: &str,
    cookie_header: &str,
    body: Vec<u8>,
) -> Result<(Option<String>, Bytes), PsiphonError> {
    let req = Request::builder()
        .method(Method::POST)
        .uri("/")
        .header("Host", host_header)
        .header("Cookie", cookie_header)
        .header("Content-Type", "application/octet-stream")
        .header("Content-Length", body.len().to_string())
        .body(Full::new(Bytes::from(body)))
        .map_err(|e| PsiphonError::Meek(format!("build H1 Meek POST: {e}")))?;
    let resp = sender
        .send_request(req)
        .await
        .map_err(|e| PsiphonError::Meek(format!("send H1 Meek POST: {e}")))?;
    if !resp.status().is_success() {
        return Err(PsiphonError::Meek(format!(
            "Meek HTTP status {}",
            resp.status()
        )));
    }
    let set_cookie = extract_set_cookie_value(resp.headers());
    let resp_body = resp
        .into_body()
        .collect()
        .await
        .map_err(|e| PsiphonError::Meek(format!("read H1 Meek response: {e}")))?
        .to_bytes();
    Ok((set_cookie, resp_body))
}

async fn send_meek_h2(
    sender: &mut hyper::client::conn::http2::SendRequest<Full<Bytes>>,
    authority: &str,
    cookie_header: &str,
    body: Vec<u8>,
) -> Result<(Option<String>, Bytes), PsiphonError> {
    let uri: Uri = format!("https://{authority}/")
        .parse()
        .map_err(|e| PsiphonError::Meek(format!("H2 URI: {e}")))?;
    let req = Request::builder()
        .method(Method::POST)
        .uri(uri)
        .header("cookie", cookie_header)
        .header("content-type", "application/octet-stream")
        .body(Full::new(Bytes::from(body)))
        .map_err(|e| PsiphonError::Meek(format!("build H2 Meek POST: {e}")))?;
    let resp = sender
        .send_request(req)
        .await
        .map_err(|e| PsiphonError::Meek(format!("send H2 Meek POST: {e}")))?;
    if !resp.status().is_success() {
        return Err(PsiphonError::Meek(format!(
            "Meek H2 status {}",
            resp.status()
        )));
    }
    let set_cookie = extract_set_cookie_value(resp.headers());
    let resp_body = resp
        .into_body()
        .collect()
        .await
        .map_err(|e| PsiphonError::Meek(format!("read H2 Meek response: {e}")))?
        .to_bytes();
    Ok((set_cookie, resp_body))
}

fn extract_set_cookie_value(headers: &http::HeaderMap) -> Option<String> {
    let sc = headers.get("set-cookie")?.to_str().ok()?;
    let kv = sc.split(';').next()?.trim();
    let (_name, val) = kv.split_once('=')?;
    Some(val.trim().to_string())
}

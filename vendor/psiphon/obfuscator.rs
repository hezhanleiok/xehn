use std::io;
use std::pin::Pin;
use std::task::{Context, Poll};
use std::time::{SystemTime, UNIX_EPOCH};

use chacha20::ChaCha20;
use chacha20::cipher::{KeyIvInit, StreamCipher};
use chacha20poly1305::aead::{Aead, KeyInit};
use chacha20poly1305::{ChaCha20Poly1305, Nonce};
use hkdf::Hkdf;
use hmac::{Hmac, Mac};
use md5::{Digest as Md5Digest, Md5};
use rand::{Rng, RngCore};
use sha1::Sha1;
use sha2::Sha256;
use sing::{AsyncStream, BoxStream};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};

use crate::error::PsiphonError;

pub const OBFUSCATE_SEED_LEN: usize = 16;
pub const OBFUSCATE_KEY_LEN: usize = 16;
pub const OBFUSCATE_HASH_ITERATIONS: usize = 6000;
pub const OBFUSCATE_MIN_PADDING: usize = 32;
pub const OBFUSCATE_MAX_PADDING: usize = 8192;
pub const OBFUSCATE_MAGIC_VALUE: u32 = 0x0BF5_CA7E;
pub const CLIENT_TO_SERVER_IV: &[u8] = b"client_to_server";
pub const SERVER_TO_CLIENT_IV: &[u8] = b"server_to_client";
pub const SSH_MSG_NEWKEYS: u8 = 21;
pub const SSH_MAX_PACKET_LEN: usize = 256 * 1024;

/// Pure-Rust `#![forbid(unsafe_code)]` RC4 stream cipher for Psiphon OSSH & Meek cookies.
pub struct Rc4 {
    s: [u8; 256],
    i: u8,
    j: u8,
}

impl Rc4 {
    pub fn new(key: &[u8]) -> Self {
        let mut s = [0u8; 256];
        for (idx, slot) in s.iter_mut().enumerate() {
            *slot = idx as u8;
        }
        let mut j = 0u8;
        for idx in 0..256 {
            j = j
                .wrapping_add(s[idx])
                .wrapping_add(key[idx % key.len()]);
            s.swap(idx, usize::from(j));
        }
        Self { s, i: 0, j: 0 }
    }

    pub fn apply_keystream(&mut self, data: &mut [u8]) {
        for byte in data {
            self.i = self.i.wrapping_add(1);
            let si = self.s[usize::from(self.i)];
            self.j = self.j.wrapping_add(si);
            let sj = self.s[usize::from(self.j)];
            self.s[usize::from(self.i)] = sj;
            self.s[usize::from(self.j)] = si;
            let k = self.s[usize::from(si.wrapping_add(sj))];
            *byte ^= k;
        }
    }
}

/// Derives a 16-byte OSSH RC4 key via initial SHA-1 + 6000 additional SHA-1 iterations.
pub fn derive_ossh_rc4_key(seed: &[u8; 16], keyword: &[u8], iv: &[u8]) -> [u8; 16] {
    let mut h = Sha1::new();
    h.update(seed);
    h.update(keyword);
    h.update(iv);
    let mut digest = h.finalize();

    for _ in 0..OBFUSCATE_HASH_ITERATIONS {
        digest = Sha1::digest(digest);
    }

    let mut key = [0u8; 16];
    key.copy_from_slice(&digest[..16]);
    key
}

/// Wraps `payload` in a client OSSH RC4 preamble + continuous RC4 stream (`Meek` cookie & preamble helper).
pub fn obfuscate_client_blob(
    keyword: &str,
    min_pad: usize,
    max_pad: usize,
    payload: &[u8],
) -> Vec<u8> {
    let mut rng = rand::thread_rng();
    let mut seed = [0u8; 16];
    rng.fill_bytes(&mut seed);

    let key = derive_ossh_rc4_key(&seed, keyword.as_bytes(), CLIENT_TO_SERVER_IV);
    let mut rc4 = Rc4::new(&key);

    let pad_len = rng.gen_range(min_pad..=max_pad.max(min_pad));
    let mut encrypted = Vec::with_capacity(8 + pad_len + payload.len());
    encrypted.extend_from_slice(&OBFUSCATE_MAGIC_VALUE.to_be_bytes());
    encrypted.extend_from_slice(&(pad_len as u32).to_be_bytes());
    let pad_start = encrypted.len();
    encrypted.resize(pad_start + pad_len, 0);
    rng.fill_bytes(&mut encrypted[pad_start..pad_start + pad_len]);
    encrypted.extend_from_slice(payload);
    rc4.apply_keystream(&mut encrypted);

    let mut out = Vec::with_capacity(16 + encrypted.len());
    out.extend_from_slice(&seed);
    out.extend_from_slice(&encrypted);
    out
}

/// Unwraps a client OSSH RC4 preamble + payload blob (used by server mode & unit tests).
pub fn deobfuscate_client_blob(
    keyword: &str,
    max_pad: usize,
    wire: &[u8],
) -> Result<Vec<u8>, PsiphonError> {
    if wire.len() < 24 {
        return Err(PsiphonError::Obfuscator("OSSH blob < 24B".into()));
    }
    let mut seed = [0u8; 16];
    seed.copy_from_slice(&wire[..16]);
    let key = derive_ossh_rc4_key(&seed, keyword.as_bytes(), CLIENT_TO_SERVER_IV);
    let mut rc4 = Rc4::new(&key);
    let mut dec = wire[16..].to_vec();
    rc4.apply_keystream(&mut dec);

    let magic = u32::from_be_bytes([dec[0], dec[1], dec[2], dec[3]]);
    if magic != OBFUSCATE_MAGIC_VALUE {
        return Err(PsiphonError::Obfuscator(format!(
            "bad OSSH magic 0x{magic:08x}"
        )));
    }
    let pad_len = u32::from_be_bytes([dec[4], dec[5], dec[6], dec[7]]) as usize;
    if pad_len > max_pad || dec.len() < 8 + pad_len {
        return Err(PsiphonError::Obfuscator("invalid OSSH padding length".into()));
    }
    Ok(dec[8 + pad_len..].to_vec())
}

/// Generates the 32-byte Psiphon TLS anti-probing `ClientHello.Random` message:
/// `[16B nonce] || HMAC-SHA256(key = HKDF-SHA256(obf_key, salt), nonce)[0..16]`.
pub fn make_tls_passthrough_random(use_time_factor: bool, obfuscated_key: &str) -> [u8; 32] {
    let mut salt = b"passthrough-obfuscation-key".to_vec();
    if use_time_factor {
        let now_secs = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_secs();
        let rounded_period = (now_secs + 600) / 1200;
        salt.extend_from_slice(&rounded_period.to_le_bytes());
    }
    let hk = Hkdf::<Sha256>::new(Some(&salt), obfuscated_key.as_bytes());
    let mut pt_key = [0u8; 32];
    hk.expand(b"", &mut pt_key).expect("32B HKDF-SHA256");

    let mut nonce = [0u8; 16];
    rand::thread_rng().fill_bytes(&mut nonce);

    type HmacSha256 = Hmac<Sha256>;
    let mut mac = <HmacSha256 as Mac>::new_from_slice(&pt_key).expect("32B HMAC key");
    mac.update(&nonce);
    let tag = mac.finalize().into_bytes();

    let mut out = [0u8; 32];
    out[..16].copy_from_slice(&nonce);
    out[16..32].copy_from_slice(&tag[..16]);
    out
}

/// Obfuscates a single QUIC UDP packet with ChaCha20 (`QUIC-OSSH` `OBFUSCATED-QUICv1` wire format).
pub fn obfuscate_quic_datagram(ssh_obfuscated_key: &str, quic_pkt: &[u8]) -> Vec<u8> {
    let hk = Hkdf::<Sha256>::new(Some(b"quic-obfuscation-key"), ssh_obfuscated_key.as_bytes());
    let mut key = [0u8; 32];
    hk.expand(b"", &mut key).expect("32B QUIC obf key");

    let mut rng = rand::thread_rng();
    let max_pad = 1280usize.saturating_sub(quic_pkt.len()).min(255);
    let pad_len = if max_pad > 0 {
        rng.gen_range(0..=max_pad) as u8
    } else {
        0
    };

    let mut nonce = [0u8; 12];
    rng.fill_bytes(&mut nonce);

    let mut body = Vec::with_capacity(1 + usize::from(pad_len) + quic_pkt.len());
    body.push(pad_len);
    body.resize(1 + usize::from(pad_len), 0);
    if pad_len > 0 {
        rng.fill_bytes(&mut body[1..1 + usize::from(pad_len)]);
    }
    body.extend_from_slice(quic_pkt);

    let mut cipher = ChaCha20::new((&key).into(), (&nonce).into());
    cipher.apply_keystream(&mut body);

    let mut out = Vec::with_capacity(12 + body.len());
    out.extend_from_slice(&nonce);
    out.extend_from_slice(&body);
    out
}

pub fn deobfuscate_quic_datagram(
    ssh_obfuscated_key: &str,
    datagram: &[u8],
) -> Result<Vec<u8>, PsiphonError> {
    if datagram.len() < 13 {
        return Err(PsiphonError::Obfuscator("QUIC obf datagram < 13B".into()));
    }
    let hk = Hkdf::<Sha256>::new(Some(b"quic-obfuscation-key"), ssh_obfuscated_key.as_bytes());
    let mut key = [0u8; 32];
    hk.expand(b"", &mut key).expect("32B QUIC obf key");

    let mut nonce = [0u8; 12];
    nonce.copy_from_slice(&datagram[..12]);
    let mut body = datagram[12..].to_vec();
    let mut cipher = ChaCha20::new((&key).into(), (&nonce).into());
    cipher.apply_keystream(&mut body);

    let pad_len = usize::from(body[0]);
    if body.len() < 1 + pad_len {
        return Err(PsiphonError::Obfuscator("QUIC obf pad overflow".into()));
    }
    Ok(body[1 + pad_len..].to_vec())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum OsshTxPhase {
    BannerLine,
    KexPackets,
    Passthrough,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum OsshRxPhase {
    ServerWaitSeed,
    ServerWaitPreambleHdr,
    ServerSkipPadding(usize),
    BannerLines,
    KexPackets,
    Passthrough,
}

/// Stateful Psiphon `OSSH` stream (`AsyncRead + AsyncWrite + AsyncStream`) encrypting the
/// SSH banner and KEX packets with RC4 until `SSH_MSG_NEWKEYS` (`21`), then zero-copy passthrough.
pub struct OsshStream {
    inner: BoxStream,
    keyword: Vec<u8>,
    is_server: bool,
    tx_rc4: Option<Rc4>,
    rx_rc4: Option<Rc4>,
    tx_phase: OsshTxPhase,
    rx_phase: OsshRxPhase,
    tx_stage: Vec<u8>,
    tx_wire_buf: Vec<u8>,
    tx_wire_pos: usize,
    rx_wire_buf: Vec<u8>,
    rx_line_buf: Vec<u8>,
    rx_kex_hdr: Option<[u8; 5]>,
    rx_plain_buf: Vec<u8>,
    rx_plain_pos: usize,
}

impl OsshStream {
    pub fn new_client(inner: BoxStream, ssh_obfuscated_key: &str) -> Self {
        let mut rng = rand::thread_rng();
        let mut seed = [0u8; 16];
        rng.fill_bytes(&mut seed);

        let kw = ssh_obfuscated_key.as_bytes().to_vec();
        let c2s_key = derive_ossh_rc4_key(&seed, &kw, CLIENT_TO_SERVER_IV);
        let s2c_key = derive_ossh_rc4_key(&seed, &kw, SERVER_TO_CLIENT_IV);
        let mut tx_rc4 = Rc4::new(&c2s_key);
        let rx_rc4 = Rc4::new(&s2c_key);

        let pad_len = rng.gen_range(OBFUSCATE_MIN_PADDING..=256);
        let mut enc_preamble = Vec::with_capacity(8 + pad_len);
        enc_preamble.extend_from_slice(&OBFUSCATE_MAGIC_VALUE.to_be_bytes());
        enc_preamble.extend_from_slice(&(pad_len as u32).to_be_bytes());
        enc_preamble.resize(8 + pad_len, 0);
        rng.fill_bytes(&mut enc_preamble[8..8 + pad_len]);
        tx_rc4.apply_keystream(&mut enc_preamble);

        let mut tx_wire_buf = Vec::with_capacity(16 + enc_preamble.len());
        tx_wire_buf.extend_from_slice(&seed);
        tx_wire_buf.extend_from_slice(&enc_preamble);

        Self {
            inner,
            keyword: kw,
            is_server: false,
            tx_rc4: Some(tx_rc4),
            rx_rc4: Some(rx_rc4),
            tx_phase: OsshTxPhase::BannerLine,
            rx_phase: OsshRxPhase::BannerLines,
            tx_stage: Vec::new(),
            tx_wire_buf,
            tx_wire_pos: 0,
            rx_wire_buf: Vec::new(),
            rx_line_buf: Vec::new(),
            rx_kex_hdr: None,
            rx_plain_buf: Vec::new(),
            rx_plain_pos: 0,
        }
    }

    pub fn new_server(inner: BoxStream, ssh_obfuscated_key: &str) -> Self {
        Self {
            inner,
            keyword: ssh_obfuscated_key.as_bytes().to_vec(),
            is_server: true,
            tx_rc4: None,
            rx_rc4: None,
            tx_phase: OsshTxPhase::BannerLine,
            rx_phase: OsshRxPhase::ServerWaitSeed,
            tx_stage: Vec::new(),
            tx_wire_buf: Vec::new(),
            tx_wire_pos: 0,
            rx_wire_buf: Vec::new(),
            rx_line_buf: Vec::new(),
            rx_kex_hdr: None,
            rx_plain_buf: Vec::new(),
            rx_plain_pos: 0,
        }
    }

    fn process_tx_stage(&mut self) -> io::Result<()> {
        if self.is_server && self.tx_phase != OsshTxPhase::Passthrough && self.tx_rc4.is_none() {
            // Wait until client seed arrives before encrypting server's SSH banner!
            return Ok(());
        }
        loop {
            match self.tx_phase {
                OsshTxPhase::BannerLine => {
                    let Some(nl_pos) = self.tx_stage.iter().position(|&b| b == b'\n') else {
                        break;
                    };
                    let mut line: Vec<u8> = self.tx_stage.drain(..=nl_pos).collect();
                    if let Some(ref mut rc4) = self.tx_rc4 {
                        if self.is_server {
                            let mut anti_probe = b"anti-probe-line\r\n".to_vec();
                            rc4.apply_keystream(&mut anti_probe);
                            self.tx_wire_buf.extend_from_slice(&anti_probe);
                        }
                        rc4.apply_keystream(&mut line);
                    }
                    self.tx_wire_buf.extend_from_slice(&line);
                    self.tx_phase = OsshTxPhase::KexPackets;
                }
                OsshTxPhase::KexPackets => {
                    if self.tx_stage.len() < 5 {
                        break;
                    }
                    let pkt_len = u32::from_be_bytes([
                        self.tx_stage[0],
                        self.tx_stage[1],
                        self.tx_stage[2],
                        self.tx_stage[3],
                    ]) as usize;
                    if pkt_len > SSH_MAX_PACKET_LEN {
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            format!("OSSH tx KEX packet too large: {pkt_len}"),
                        ));
                    }
                    let total = 4 + pkt_len;
                    if self.tx_stage.len() < total {
                        break;
                    }
                    let mut pkt: Vec<u8> = self.tx_stage.drain(..total).collect();
                    let msg_type = pkt.get(5).copied().unwrap_or(0);
                    if let Some(ref mut rc4) = self.tx_rc4 {
                        rc4.apply_keystream(&mut pkt);
                    }
                    self.tx_wire_buf.extend_from_slice(&pkt);
                    if msg_type == SSH_MSG_NEWKEYS {
                        self.tx_rc4 = None;
                        self.tx_phase = OsshTxPhase::Passthrough;
                    }
                }
                OsshTxPhase::Passthrough => {
                    if self.tx_stage.is_empty() {
                        break;
                    }
                    self.tx_wire_buf.append(&mut self.tx_stage);
                    break;
                }
            }
        }
        Ok(())
    }

    fn process_rx_wire(&mut self) -> io::Result<()> {
        loop {
            match self.rx_phase {
                OsshRxPhase::ServerWaitSeed => {
                    if self.rx_wire_buf.len() < 16 {
                        break;
                    }
                    let mut seed = [0u8; 16];
                    seed.copy_from_slice(&self.rx_wire_buf[..16]);
                    self.rx_wire_buf.drain(..16);
                    let c2s_key = derive_ossh_rc4_key(&seed, &self.keyword, CLIENT_TO_SERVER_IV);
                    let s2c_key = derive_ossh_rc4_key(&seed, &self.keyword, SERVER_TO_CLIENT_IV);
                    self.rx_rc4 = Some(Rc4::new(&c2s_key));
                    self.tx_rc4 = Some(Rc4::new(&s2c_key));
                    self.rx_phase = OsshRxPhase::ServerWaitPreambleHdr;
                    // Flush any server banner staged before client seed arrived
                    self.process_tx_stage()?;
                }
                OsshRxPhase::ServerWaitPreambleHdr => {
                    if self.rx_wire_buf.len() < 8 {
                        break;
                    }
                    let mut hdr = [0u8; 8];
                    hdr.copy_from_slice(&self.rx_wire_buf[..8]);
                    self.rx_wire_buf.drain(..8);
                    if let Some(ref mut rc4) = self.rx_rc4 {
                        rc4.apply_keystream(&mut hdr);
                    }
                    let magic = u32::from_be_bytes([hdr[0], hdr[1], hdr[2], hdr[3]]);
                    if magic != OBFUSCATE_MAGIC_VALUE {
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            "bad OSSH client magic",
                        ));
                    }
                    let pad_len = u32::from_be_bytes([hdr[4], hdr[5], hdr[6], hdr[7]]) as usize;
                    if pad_len > OBFUSCATE_MAX_PADDING {
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            "OSSH client padding > 8192",
                        ));
                    }
                    self.rx_phase = OsshRxPhase::ServerSkipPadding(pad_len);
                }
                OsshRxPhase::ServerSkipPadding(rem) => {
                    if rem == 0 {
                        self.rx_phase = OsshRxPhase::BannerLines;
                        continue;
                    }
                    if self.rx_wire_buf.is_empty() {
                        break;
                    }
                    let take = rem.min(self.rx_wire_buf.len());
                    let mut pad: Vec<u8> = self.rx_wire_buf.drain(..take).collect();
                    if let Some(ref mut rc4) = self.rx_rc4 {
                        rc4.apply_keystream(&mut pad);
                    }
                    self.rx_phase = OsshRxPhase::ServerSkipPadding(rem - take);
                }
                OsshRxPhase::BannerLines => {
                    if self.rx_wire_buf.is_empty() {
                        break;
                    }
                    let mut b = [self.rx_wire_buf.remove(0)];
                    if let Some(ref mut rc4) = self.rx_rc4 {
                        rc4.apply_keystream(&mut b);
                    }
                    self.rx_line_buf.push(b[0]);
                    if self.rx_line_buf.len() > 1024 {
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            "OSSH banner line > 1024B",
                        ));
                    }
                    if b[0] == b'\n' {
                        if self.rx_line_buf.starts_with(b"SSH-") {
                            self.rx_plain_buf.append(&mut self.rx_line_buf);
                            self.rx_phase = OsshRxPhase::KexPackets;
                        } else {
                            self.rx_line_buf.clear();
                        }
                    }
                }
                OsshRxPhase::KexPackets => {
                    if self.rx_kex_hdr.is_none() {
                        if self.rx_wire_buf.len() < 5 {
                            break;
                        }
                        let mut hdr = [0u8; 5];
                        hdr.copy_from_slice(&self.rx_wire_buf[..5]);
                        self.rx_wire_buf.drain(..5);
                        if let Some(ref mut rc4) = self.rx_rc4 {
                            rc4.apply_keystream(&mut hdr);
                        }
                        self.rx_kex_hdr = Some(hdr);
                    }
                    let hdr = self.rx_kex_hdr.unwrap();
                    let pkt_len = u32::from_be_bytes([hdr[0], hdr[1], hdr[2], hdr[3]]) as usize;
                    if !(1..=SSH_MAX_PACKET_LEN).contains(&pkt_len) {
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            format!("OSSH rx KEX invalid length {pkt_len}"),
                        ));
                    }
                    let body_rem = (4 + pkt_len) - 5;
                    if self.rx_wire_buf.len() < body_rem {
                        break;
                    }
                    let mut body: Vec<u8> = self.rx_wire_buf.drain(..body_rem).collect();
                    if let Some(ref mut rc4) = self.rx_rc4 {
                        rc4.apply_keystream(&mut body);
                    }
                    let msg_type = body.first().copied().unwrap_or(0);
                    self.rx_plain_buf.extend_from_slice(&hdr);
                    self.rx_plain_buf.extend_from_slice(&body);
                    self.rx_kex_hdr = None;
                    if msg_type == SSH_MSG_NEWKEYS {
                        self.rx_rc4 = None;
                        self.rx_phase = OsshRxPhase::Passthrough;
                    }
                }
                OsshRxPhase::Passthrough => {
                    if self.rx_wire_buf.is_empty() {
                        break;
                    }
                    self.rx_plain_buf.append(&mut self.rx_wire_buf);
                    break;
                }
            }
        }
        Ok(())
    }

    fn flush_wire(&mut self, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        while self.tx_wire_pos < self.tx_wire_buf.len() {
            match Pin::new(&mut self.inner).poll_write(cx, &self.tx_wire_buf[self.tx_wire_pos..]) {
                Poll::Ready(Ok(0)) => {
                    return Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::WriteZero,
                        "OSSH EOF writing",
                    )));
                }
                Poll::Ready(Ok(n)) => self.tx_wire_pos += n,
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Pending => return Poll::Pending,
            }
        }
        self.tx_wire_buf.clear();
        self.tx_wire_pos = 0;
        Poll::Ready(Ok(()))
    }
}

impl AsyncRead for OsshStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        loop {
            if self.rx_plain_pos < self.rx_plain_buf.len() {
                let avail = &self.rx_plain_buf[self.rx_plain_pos..];
                let take = avail.len().min(buf.remaining());
                buf.put_slice(&avail[..take]);
                self.rx_plain_pos += take;
                if self.rx_plain_pos >= self.rx_plain_buf.len() {
                    self.rx_plain_buf.clear();
                    self.rx_plain_pos = 0;
                }
                return Poll::Ready(Ok(()));
            }

            // If server banner was queued waiting for client seed, drive pending wire writes too!
            if !self.tx_wire_buf.is_empty() {
                let _ = self.flush_wire(cx)?;
            }

            if self.rx_phase == OsshRxPhase::Passthrough && self.rx_wire_buf.is_empty() {
                return Pin::new(&mut self.inner).poll_read(cx, buf);
            }

            let mut scratch = [0u8; 8192];
            let mut rbuf = ReadBuf::new(&mut scratch);
            match Pin::new(&mut self.inner).poll_read(cx, &mut rbuf) {
                Poll::Ready(Ok(())) => {
                    let filled = rbuf.filled();
                    if filled.is_empty() {
                        return Poll::Ready(Ok(()));
                    }
                    self.rx_wire_buf.extend_from_slice(filled);
                    self.process_rx_wire()?;
                    if !self.tx_wire_buf.is_empty() {
                        let _ = self.flush_wire(cx)?;
                        let _ = Pin::new(&mut self.inner).poll_flush(cx);
                    }
                }
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Pending => return Poll::Pending,
            }
        }
    }
}

impl AsyncWrite for OsshStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        if self.flush_wire(cx).is_pending() {
            return Poll::Pending;
        }
        if buf.is_empty() {
            return Poll::Ready(Ok(0));
        }
        if self.tx_phase == OsshTxPhase::Passthrough && self.tx_stage.is_empty() {
            return Pin::new(&mut self.inner).poll_write(cx, buf);
        }
        self.tx_stage.extend_from_slice(buf);
        self.process_tx_stage()?;
        let _ = self.flush_wire(cx)?;
        Poll::Ready(Ok(buf.len()))
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        if self.flush_wire(cx).is_pending() {
            return Poll::Pending;
        }
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        if self.flush_wire(cx).is_pending() {
            return Poll::Pending;
        }
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl AsyncStream for OsshStream {}

// ============================================================================
// SHADOWSOCKS-OSSH (Raw AEAD_CHACHA20_POLY1305 without SOCKS5 target header)
// ============================================================================

pub fn evp_bytes_to_key_md5_32(password: &[u8]) -> [u8; 32] {
    let d0 = Md5::digest(password);
    let mut h1 = Md5::new();
    h1.update(d0);
    h1.update(password);
    let d1 = h1.finalize();
    let mut out = [0u8; 32];
    out[..16].copy_from_slice(&d0);
    out[16..32].copy_from_slice(&d1);
    out
}

pub fn derive_ss_subkey(master_key: &[u8; 32], salt: &[u8; 32]) -> [u8; 32] {
    let hk = Hkdf::<Sha1>::new(Some(salt), master_key);
    let mut subkey = [0u8; 32];
    hk.expand(b"ss-subkey", &mut subkey).expect("32B ss-subkey");
    subkey
}

fn ss_le_nonce(counter: u64) -> Nonce {
    let mut b = [0u8; 12];
    b[..8].copy_from_slice(&counter.to_le_bytes());
    Nonce::from(b)
}

/// Raw Shadowsocks `AEAD_CHACHA20_POLY1305` stream without target address header (`SHADOWSOCKS-OSSH`).
pub struct ShadowsocksOsshStream {
    inner: BoxStream,
    master_key: [u8; 32],
    tx_cipher: ChaCha20Poly1305,
    tx_nonce: u64,
    rx_cipher: Option<ChaCha20Poly1305>,
    rx_nonce: u64,
    rx_chunk_len: Option<usize>,
    tx_wire_buf: Vec<u8>,
    tx_wire_pos: usize,
    rx_wire_buf: Vec<u8>,
    rx_plain_buf: Vec<u8>,
    rx_plain_pos: usize,
}

impl ShadowsocksOsshStream {
    pub fn new(inner: BoxStream, password: &str) -> Self {
        let master_key = evp_bytes_to_key_md5_32(password.as_bytes());
        let mut tx_salt = [0u8; 32];
        rand::thread_rng().fill_bytes(&mut tx_salt);
        let tx_subkey = derive_ss_subkey(&master_key, &tx_salt);

        Self {
            inner,
            master_key,
            tx_cipher: ChaCha20Poly1305::new((&tx_subkey).into()),
            tx_nonce: 0,
            rx_cipher: None,
            rx_nonce: 0,
            rx_chunk_len: None,
            tx_wire_buf: tx_salt.to_vec(),
            tx_wire_pos: 0,
            rx_wire_buf: Vec::new(),
            rx_plain_buf: Vec::new(),
            rx_plain_pos: 0,
        }
    }

    fn flush_tx(&mut self, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        while self.tx_wire_pos < self.tx_wire_buf.len() {
            match Pin::new(&mut self.inner).poll_write(cx, &self.tx_wire_buf[self.tx_wire_pos..]) {
                Poll::Ready(Ok(0)) => {
                    return Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::WriteZero,
                        "SS-OSSH EOF writing",
                    )));
                }
                Poll::Ready(Ok(n)) => self.tx_wire_pos += n,
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Pending => return Poll::Pending,
            }
        }
        self.tx_wire_buf.clear();
        self.tx_wire_pos = 0;
        Poll::Ready(Ok(()))
    }

    fn decode_rx_chunks(&mut self) -> io::Result<()> {
        if self.rx_cipher.is_none() {
            if self.rx_wire_buf.len() < 32 {
                return Ok(());
            }
            let mut rx_salt = [0u8; 32];
            rx_salt.copy_from_slice(&self.rx_wire_buf[..32]);
            self.rx_wire_buf.drain(..32);
            let subkey = derive_ss_subkey(&self.master_key, &rx_salt);
            self.rx_cipher = Some(ChaCha20Poly1305::new((&subkey).into()));
        }

        loop {
            let cipher = self.rx_cipher.as_ref().unwrap();
            if self.rx_chunk_len.is_none() {
                if self.rx_wire_buf.len() < 18 {
                    break;
                }
                let nonce = ss_le_nonce(self.rx_nonce);
                self.rx_nonce += 1;
                let len_pt = cipher
                    .decrypt(&nonce, &self.rx_wire_buf[..18])
                    .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "SS len auth fail"))?;
                self.rx_wire_buf.drain(..18);
                let clen = (u16::from_be_bytes([len_pt[0], len_pt[1]]) & 0x3fff) as usize;
                self.rx_chunk_len = Some(clen);
            }
            let clen = self.rx_chunk_len.unwrap();
            if self.rx_wire_buf.len() < clen + 16 {
                break;
            }
            let nonce = ss_le_nonce(self.rx_nonce);
            self.rx_nonce += 1;
            let pt = cipher
                .decrypt(&nonce, &self.rx_wire_buf[..clen + 16])
                .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "SS data auth fail"))?;
            self.rx_wire_buf.drain(..clen + 16);
            self.rx_chunk_len = None;
            self.rx_plain_buf.extend_from_slice(&pt);
        }
        Ok(())
    }
}

impl AsyncRead for ShadowsocksOsshStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        loop {
            if self.rx_plain_pos < self.rx_plain_buf.len() {
                let avail = &self.rx_plain_buf[self.rx_plain_pos..];
                let take = avail.len().min(buf.remaining());
                buf.put_slice(&avail[..take]);
                self.rx_plain_pos += take;
                if self.rx_plain_pos >= self.rx_plain_buf.len() {
                    self.rx_plain_buf.clear();
                    self.rx_plain_pos = 0;
                }
                return Poll::Ready(Ok(()));
            }

            let mut scratch = [0u8; 16_384];
            let mut rbuf = ReadBuf::new(&mut scratch);
            match Pin::new(&mut self.inner).poll_read(cx, &mut rbuf) {
                Poll::Ready(Ok(())) => {
                    let filled = rbuf.filled();
                    if filled.is_empty() {
                        return Poll::Ready(Ok(()));
                    }
                    self.rx_wire_buf.extend_from_slice(filled);
                    self.decode_rx_chunks()?;
                }
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Pending => return Poll::Pending,
            }
        }
    }
}

impl AsyncWrite for ShadowsocksOsshStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        if self.flush_tx(cx).is_pending() {
            return Poll::Pending;
        }
        if buf.is_empty() {
            return Poll::Ready(Ok(0));
        }
        let chunk_len = buf.len().min(0x3fff);
        let len_nonce = ss_le_nonce(self.tx_nonce);
        self.tx_nonce += 1;
        let enc_len = self
            .tx_cipher
            .encrypt(&len_nonce, (chunk_len as u16).to_be_bytes().as_ref())
            .map_err(|_| io::Error::other("SS len encrypt"))?;

        let data_nonce = ss_le_nonce(self.tx_nonce);
        self.tx_nonce += 1;
        let enc_data = self
            .tx_cipher
            .encrypt(&data_nonce, &buf[..chunk_len])
            .map_err(|_| io::Error::other("SS data encrypt"))?;

        self.tx_wire_buf.extend_from_slice(&enc_len);
        self.tx_wire_buf.extend_from_slice(&enc_data);
        let _ = self.flush_tx(cx)?;
        Poll::Ready(Ok(chunk_len))
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        if self.flush_tx(cx).is_pending() {
            return Poll::Pending;
        }
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        if self.flush_tx(cx).is_pending() {
            return Poll::Pending;
        }
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl AsyncStream for ShadowsocksOsshStream {}

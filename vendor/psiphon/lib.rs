#![forbid(unsafe_code)]

pub mod builtin_cdn_sets;
pub mod config;
pub mod controller;
pub mod error;
pub mod meek;
pub mod notice;
pub mod obfuscator;
pub mod server_entry;

pub use builtin_cdn_sets::{BUILTIN_CDN_SCAN_SETS, BuiltInCdnSet};
pub use config::{
    CHAINED_PROTOCOLS, Config, DEFAULT_SSH_CHANNEL_WINDOW_SIZE, FIRST_HOP_PROTOCOLS,
    FrontedMeekCdnScanSpec, FrontedMeekDialOverride, MAX_SSH_CHANNEL_WINDOW_SIZE,
    MAX_TUNNEL_POOL_SIZE, MIN_SSH_CHANNEL_WINDOW_SIZE, PSIPHON_DATA_SUBDIR, TransferUrl,
    tunnel_protocol_base, tunnel_protocol_uses_fronted_meek_cdn, tunnel_protocol_uses_meek,
    tunnel_protocol_uses_ossh, tunnel_protocol_uses_quic,
};
pub use controller::{Controller, SshPasswordPayload, TUNNEL_CHECK_TARGET, TunnelStats};
pub use error::{NO_ACTIVE_TUNNELS, PsiphonError};
pub use meek::{
    MEEK_PROTOCOL_VERSION, MeekCookieData, MeekDialSpec, MeekPayloadPadder,
    build_meek_initial_cookie, dial_meek_stream, open_meek_initial_cookie,
};
pub use notice::{
    NoticeEvent, NoticeSubscription, emit_active_tunnel, emit_cdn_fronting_scan_found,
    emit_notice, emit_tunnels, escape_redact_ip_string, notice_listener_count,
    reset_notice_writer, set_notice_writer, subscribe_notices,
};
pub use obfuscator::{
    OBFUSCATE_MAGIC_VALUE, OsshStream, Rc4, ShadowsocksOsshStream, deobfuscate_client_blob,
    deobfuscate_quic_datagram, derive_ossh_rc4_key, derive_ss_subkey, evp_bytes_to_key_md5_32,
    make_tls_passthrough_random, obfuscate_client_blob, obfuscate_quic_datagram,
};
pub use server_entry::{
    AuthenticatedDataPackage, SERVER_ENTRY_SOURCE_EMBEDDED, SERVER_ENTRY_SOURCE_REMOTE,
    SERVER_ENTRY_SOURCE_TARGET, ServerEntry, candidate_server_entries, close_data_store,
    decode_server_entry, encode_server_entry, fetch_remote_server_list,
    import_embedded_server_entries, import_server_entry_lines, open_data_store,
    promote_server_entry, read_authenticated_data_package, verify_server_entry_ed25519,
};

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;
    use std::sync::Arc;

    use base64::Engine;
    use base64::engine::general_purpose::STANDARD as BASE64_STD;
    use crypto_box::SecretKey as BoxSecretKey;
    use flate2::Compression;
    use flate2::write::ZlibEncoder;
    use parking_lot::Mutex;
    use rand::RngCore;
    use rsa::pkcs1v15::Pkcs1v15Sign;
    use rsa::pkcs8::EncodePublicKey;
    use rsa::{RsaPrivateKey, RsaPublicKey};
    use russh::ChannelId;
    use russh::keys::{Algorithm, PrivateKey};
    use russh::server::{Auth, Msg, Session};
    use sha2::{Digest, Sha256};
    use sing::CancelToken;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::{TcpListener, TcpStream};

    #[test]
    fn test_rsl_auth_package_meek_cookie_and_obfuscators() {
        // 1. AuthenticatedDataPackage zlib + RSA PKCS1v15 SHA-256 verification
        let mut rng = rand::thread_rng();
        let rsa_priv = RsaPrivateKey::new(&mut rng, 2048).unwrap();
        let rsa_pub = RsaPublicKey::from(&rsa_priv);
        let pub_der = rsa_pub.to_public_key_der().unwrap();
        let pub_b64 = BASE64_STD.encode(pub_der.as_bytes());
        let key_digest_b64 = BASE64_STD.encode(Sha256::digest(pub_b64.as_bytes()));

        let entry = ServerEntry {
            ip_address: "127.0.0.1".into(),
            region: "DE".into(),
            web_server_secret: "deadbeef".into(),
            capabilities: vec!["OSSH".into(), "FRONTED-MEEK".into()],
            ssh_obfuscated_port: 4433,
            ssh_obfuscated_key: "0123456789abcdef0123456789abcdef".into(),
            ..Default::default()
        };
        let hex_line = encode_server_entry(&entry).unwrap();
        let data_digest = Sha256::digest(hex_line.as_bytes());
        let sig = rsa_priv
            .sign(Pkcs1v15Sign::new::<Sha256>(), &data_digest)
            .unwrap();
        let pkg_json = serde_json::to_vec(&AuthenticatedDataPackage {
            data: hex_line.clone(),
            signing_public_key_digest: key_digest_b64,
            signature: BASE64_STD.encode(sig),
        })
        .unwrap();

        let mut z = ZlibEncoder::new(Vec::new(), Compression::default());
        z.write_all(&pkg_json).unwrap();
        let compressed = z.finish().unwrap();

        let verified_data = read_authenticated_data_package(&compressed, true, &pub_b64).unwrap();
        assert_eq!(verified_data, hex_line);
        let (decoded_entry, _) = decode_server_entry(&verified_data, SERVER_ENTRY_SOURCE_REMOTE).unwrap();
        assert_eq!(decoded_entry.region, "DE");
        assert!(decoded_entry.supports_protocol("OSSH"));
        assert!(decoded_entry.supports_protocol("FRONTED-MEEK-CDN-OSSH"));

        // 2. Meek initial cookie NaCl SalsaBox + OSSH RC4 roundtrip + Meekv4 AES-256-CTR padding
        let mut cookie_priv = [0u8; 32];
        rng.fill_bytes(&mut cookie_priv);
        cookie_priv[0] &= 248;
        cookie_priv[31] = (cookie_priv[31] & 127) | 64;
        let cookie_pub_b64 = BASE64_STD.encode(BoxSecretKey::from(cookie_priv).public_key().as_bytes());

        let (_cname, cval) = build_meek_initial_cookie(
            "FRONTED-MEEK-CDN-OSSH",
            true,
            &cookie_pub_b64,
            "meek-secret-hex-key",
        )
        .unwrap();
        let opened = open_meek_initial_cookie(&cval, &cookie_priv, "meek-secret-hex-key").unwrap();
        assert_eq!(opened.version, 4);
        assert!(opened.payload_padding);
        assert_eq!(opened.tunnel_protocol, "FRONTED-MEEK-OSSH");

        let mut cli_pad = MeekPayloadPadder::new_client("meek-secret-hex-key", &cval);
        let mut srv_pad = MeekPayloadPadder::new_server("meek-secret-hex-key", &cval);
        let empty_wire = cli_pad.frame_outgoing(&[], 40);
        assert!(srv_pad.unframe_incoming(&empty_wire).unwrap().is_empty());
        let data_wire = cli_pad.frame_outgoing(b"ossh-bytes", 0);
        assert_eq!(srv_pad.unframe_incoming(&data_wire).unwrap(), b"ossh-bytes");

        // 3. QUIC ChaCha20 UDP datagram obfuscator roundtrip
        let q_wire = obfuscate_quic_datagram("quic-key", b"quic-v1-initial");
        assert_eq!(
            deobfuscate_quic_datagram("quic-key", &q_wire).unwrap(),
            b"quic-v1-initial"
        );
    }

    struct MockPsiphonSshServer {
        expected_user: String,
        expected_pw: String,
    }

    #[async_trait::async_trait]
    impl russh::server::Handler for MockPsiphonSshServer {
        type Error = russh::Error;

        async fn auth_password(
            &mut self,
            user: &str,
            password: &str,
        ) -> Result<Auth, Self::Error> {
            let Ok(parsed) = serde_json::from_str::<SshPasswordPayload>(password) else {
                return Ok(Auth::Reject {
                    proceed_with_methods: None,
                });
            };
            if user == self.expected_user && parsed.ssh_password == self.expected_pw {
                Ok(Auth::Accept)
            } else {
                Ok(Auth::Reject {
                    proceed_with_methods: None,
                })
            }
        }

        async fn channel_open_direct_tcpip(
            &mut self,
            _channel: russh::Channel<Msg>,
            host_to_connect: &str,
            port_to_connect: u32,
            _originator_address: &str,
            _originator_port: u32,
            session: &mut Session,
        ) -> Result<bool, Self::Error> {
            let target = format!("{host_to_connect}:{port_to_connect}");
            let _ = target;
            let _ = session;
            Ok(true)
        }

        async fn data(
            &mut self,
            channel: ChannelId,
            data: &[u8],
            session: &mut Session,
        ) -> Result<(), Self::Error> {
            // Echo back "psiphon-echo:" + data over the direct-tcpip channel
            let mut reply = b"psiphon-echo:".to_vec();
            reply.extend_from_slice(data);
            session.data(channel, reply.into())?;
            Ok(())
        }
    }

    #[tokio::test]
    async fn test_controller_ossh_tunnel_direct_tcpip_and_notices_e2e() {
        let host_priv = PrivateKey::random(&mut rand::thread_rng(), Algorithm::Ed25519).unwrap();
        let host_pub_wire = host_priv.public_key().to_bytes().unwrap();
        let host_pub_b64 = BASE64_STD.encode(&host_pub_wire);

        let ossh_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let ossh_port = ossh_listener.local_addr().unwrap().port();
        let ossh_key = "aabbccddeeff00112233445566778899";

        let srv_cfg = Arc::new(russh::server::Config {
            keys: vec![host_priv],
            ..Default::default()
        });

        tokio::spawn(async move {
            while let Ok((tcp, _)) = ossh_listener.accept().await {
                let cfg_clone = Arc::clone(&srv_cfg);
                tokio::spawn(async move {
                    let ossh_srv = OsshStream::new_server(Box::new(tcp), ossh_key);
                    let handler = MockPsiphonSshServer {
                        expected_user: "psi_user".into(),
                        expected_pw: "psi_secret_hex".into(),
                    };
                    if let Ok(session) =
                        russh::server::run_stream(cfg_clone, ossh_srv, handler).await
                    {
                        let _ = session.await;
                    }
                });
            }
        });

        let entry = ServerEntry {
            ip_address: "127.0.0.1".into(),
            region: "US".into(),
            web_server_secret: "01020304".into(),
            capabilities: vec!["OSSH".into(), "SSH-API-REQUESTS".into()],
            ssh_username: "psi_user".into(),
            ssh_password: "psi_secret_hex".into(),
            ssh_host_key: host_pub_b64,
            ssh_obfuscated_port: ossh_port,
            ssh_obfuscated_key: ossh_key.into(),
            ..Default::default()
        };
        let encoded_entry = encode_server_entry(&entry).unwrap();

        let tmp_dir = std::env::temp_dir().join(format!(
            "psiphon-rs-test-{}",
            rand::RngCore::next_u64(&mut rand::thread_rng())
        ));
        let mut cfg = Config {
            propagation_channel_id: "FFFFFFFFFFFFFFFF".into(),
            sponsor_id: "FFFFFFFFFFFFFFFF".into(),
            network_id: "WIFI-test".into(),
            client_platform: "macOS_hiddify".into(),
            target_server_entry: encoded_entry,
            limit_tunnel_protocols: vec!["OSSH".into()],
            emit_diagnostic_notices: true,
            data_root_directory: tmp_dir.to_string_lossy().into_owned(),
            ..Default::default()
        };
        cfg.commit(true).unwrap();
        open_data_store(&cfg).unwrap();

        let seen_notices: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
        let seen_bg = Arc::clone(&seen_notices);
        let (connected_tx, connected_rx) = tokio::sync::oneshot::channel();
        let connected_tx = Arc::new(Mutex::new(Some(connected_tx)));
        let _sub = subscribe_notices(move |ev| {
            seen_bg.lock().push(ev.notice_type.clone());
            if ev.notice_type == "Tunnels"
                && ev.data.get("count").and_then(|v| v.as_u64()) == Some(1)
                && let Some(tx) = connected_tx.lock().take()
            {
                let _ = tx.send(());
            }
        });

        let ctl = Controller::new(cfg).unwrap();
        let cancel = CancelToken::new();
        let run_cancel = cancel.child();
        let ctl_bg = Arc::clone(&ctl);
        let run_task = tokio::spawn(async move {
            ctl_bg.run(run_cancel).await;
        });

        tokio::time::timeout(std::time::Duration::from_secs(5), connected_rx)
            .await
            .expect("Psiphon OSSH E2E connect timed out")
            .unwrap();
        assert!(ctl.has_active_tunnel());
        assert_eq!(ctl.active_protocol().as_deref(), Some("OSSH"));

        // Verify port-0 readiness probe + real SSH direct-tcpip stream echo
        let _probe = ctl.dial(TUNNEL_CHECK_TARGET).await.unwrap();
        let mut stream = ctl.dial("example.com:80").await.unwrap();
        stream.write_all(b"hello-through-ossh").await.unwrap();
        stream.flush().await.unwrap();

        let mut buf = [0u8; 64];
        let n = stream.read(&mut buf).await.unwrap();
        assert_eq!(&buf[..n], b"psiphon-echo:hello-through-ossh");

        cancel.cancel();
        run_task.await.unwrap();
        close_data_store();
        let _ = std::fs::remove_dir_all(&tmp_dir);

        let notices = seen_notices.lock().clone();
        assert!(notices.contains(&"Tunnels".to_string()));
        assert!(notices.contains(&"ActiveTunnel".to_string()));
    }

    #[tokio::test]
    async fn test_shadowsocks_ossh_stream_roundtrip() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = listener.local_addr().unwrap().port();
        tokio::spawn(async move {
            let (tcp, _) = listener.accept().await.unwrap();
            let mut srv_ss = ShadowsocksOsshStream::new(Box::new(tcp), "ss-secret-key");
            let mut buf = [0u8; 32];
            let n = srv_ss.read(&mut buf).await.unwrap();
            srv_ss.write_all(&buf[..n]).await.unwrap();
            srv_ss.flush().await.unwrap();
        });

        let tcp = TcpStream::connect(("127.0.0.1", port)).await.unwrap();
        let mut cli_ss = ShadowsocksOsshStream::new(Box::new(tcp), "ss-secret-key");
        cli_ss.write_all(b"ss-ossh-frame").await.unwrap();
        cli_ss.flush().await.unwrap();
        let mut out = [0u8; 32];
        let n = cli_ss.read(&mut out).await.unwrap();
        assert_eq!(&out[..n], b"ss-ossh-frame");
    }

    #[tokio::test]
    async fn test_fetch_remote_server_list_http_and_persist() {
        let mut rng = rand::thread_rng();
        let rsa_priv = RsaPrivateKey::new(&mut rng, 2048).unwrap();
        let rsa_pub = RsaPublicKey::from(&rsa_priv);
        let pub_der = rsa_pub.to_public_key_der().unwrap();
        let pub_b64 = BASE64_STD.encode(pub_der.as_bytes());
        let key_digest_b64 = BASE64_STD.encode(Sha256::digest(pub_b64.as_bytes()));

        let entry = ServerEntry {
            ip_address: "127.0.0.1".into(),
            region: "JP".into(),
            web_server_secret: "secret123".into(),
            capabilities: vec!["OSSH".into()],
            ssh_obfuscated_port: 443,
            ..Default::default()
        };
        let encoded_line = format!("{}\n", encode_server_entry(&entry).unwrap());
        let data_hash = Sha256::digest(encoded_line.as_bytes());
        let sig = rsa_priv
            .sign(Pkcs1v15Sign::new::<Sha256>(), &data_hash)
            .unwrap();
        let pkg_json = serde_json::to_vec(&AuthenticatedDataPackage {
            data: encoded_line,
            signing_public_key_digest: key_digest_b64,
            signature: BASE64_STD.encode(sig),
        })
        .unwrap();

        let mut z = ZlibEncoder::new(Vec::new(), Compression::default());
        z.write_all(&pkg_json).unwrap();
        let compressed_rsl = Arc::new(z.finish().unwrap());

        let rsl_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let rsl_port = rsl_listener.local_addr().unwrap().port();
        let body_srv = Arc::clone(&compressed_rsl);
        tokio::spawn(async move {
            if let Ok((mut s, _)) = rsl_listener.accept().await {
                let mut req_buf = [0u8; 1024];
                let n = s.read(&mut req_buf).await.unwrap_or(0);
                let req_str = String::from_utf8_lossy(&req_buf[..n]);
                assert!(req_str.starts_with("GET //psiphon/web/mjr4-p23r-puwl/server_list_compressed HTTP/1.1"));
                let hdr = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body_srv.len()
                );
                let _ = s.write_all(hdr.as_bytes()).await;
                let _ = s.write_all(&body_srv).await;
                let _ = s.shutdown().await;
            }
        });

        let tmp_dir = std::env::temp_dir().join(format!("psiphon-rsl-fetch-{}", rng.next_u64()));
        let mut cfg = Config {
            propagation_channel_id: "FFFFFFFFFFFFFFFF".into(),
            sponsor_id: "FFFFFFFFFFFFFFFF".into(),
            remote_server_list_url: format!(
                "http://127.0.0.1:{rsl_port}//psiphon/web/mjr4-p23r-puwl/server_list_compressed"
            ),
            remote_server_list_signature_public_key: pub_b64,
            data_root_directory: tmp_dir.to_string_lossy().into_owned(),
            ..Default::default()
        };
        cfg.commit(true).unwrap();
        open_data_store(&cfg).unwrap();
        assert!(candidate_server_entries(&cfg).unwrap().is_empty());

        let dialer: Arc<dyn sing::Dialer> = Arc::new(sing::SystemDialer::default());
        let imported = fetch_remote_server_list(&cfg, &dialer, &CancelToken::new())
            .await
            .unwrap();
        assert_eq!(imported, 1);
        assert!(cfg.remote_server_list_path().exists());
        let cands = candidate_server_entries(&cfg).unwrap();
        assert_eq!(cands.len(), 1);
        assert_eq!(cands[0].region, "JP");

        close_data_store();
        let _ = std::fs::remove_dir_all(&tmp_dir);
    }

    #[test]
    fn test_window_and_pool_config_defaults_and_clamps() {
        let mut cfg = Config::default();
        assert_eq!(cfg.effective_ssh_window_size(), DEFAULT_SSH_CHANNEL_WINDOW_SIZE);
        assert_eq!(cfg.effective_tunnel_pool_size(), 1);

        cfg.ssh_channel_window_size = 1024;
        assert_eq!(cfg.effective_ssh_window_size(), MIN_SSH_CHANNEL_WINDOW_SIZE);
        cfg.ssh_channel_window_size = 64 * 1024 * 1024;
        assert_eq!(cfg.effective_ssh_window_size(), MAX_SSH_CHANNEL_WINDOW_SIZE);
        cfg.ssh_channel_window_size = 4 * 1024 * 1024;
        assert_eq!(cfg.effective_ssh_window_size(), 4 * 1024 * 1024);

        cfg.tunnel_pool_size = 99;
        assert_eq!(cfg.effective_tunnel_pool_size(), MAX_TUNNEL_POOL_SIZE);
        cfg.tunnel_pool_size = 3;
        assert_eq!(cfg.effective_tunnel_pool_size(), 3);
    }

    #[tokio::test]
    async fn test_controller_multi_tunnel_pool_balancing_and_peer_stats() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        struct TaggedMockSsh {
            label: &'static str,
            expected_user: String,
            expected_pw: String,
            sent_prefix: bool,
        }

        #[async_trait::async_trait]
        impl russh::server::Handler for TaggedMockSsh {
            type Error = russh::Error;

            async fn auth_password(
                &mut self,
                user: &str,
                password: &str,
            ) -> Result<Auth, Self::Error> {
                let Ok(parsed) = serde_json::from_str::<SshPasswordPayload>(password) else {
                    return Ok(Auth::Reject {
                        proceed_with_methods: None,
                    });
                };
                if user == self.expected_user && parsed.ssh_password == self.expected_pw {
                    Ok(Auth::Accept)
                } else {
                    Ok(Auth::Reject {
                        proceed_with_methods: None,
                    })
                }
            }

            async fn channel_open_direct_tcpip(
                &mut self,
                _channel: russh::Channel<Msg>,
                _host_to_connect: &str,
                _port_to_connect: u32,
                _originator_address: &str,
                _originator_port: u32,
                _session: &mut Session,
            ) -> Result<bool, Self::Error> {
                Ok(true)
            }

            async fn data(
                &mut self,
                channel: ChannelId,
                data: &[u8],
                session: &mut Session,
            ) -> Result<(), Self::Error> {
                let mut reply = if !self.sent_prefix {
                    self.sent_prefix = true;
                    format!("{}:", self.label).into_bytes()
                } else {
                    Vec::new()
                };
                reply.extend_from_slice(data);
                session.data(channel, reply.into())?;
                Ok(())
            }
        }

        let host_priv = PrivateKey::random(&mut rand::thread_rng(), Algorithm::Ed25519).unwrap();
        let host_pub_b64 = BASE64_STD.encode(host_priv.public_key().to_bytes().unwrap());
        let ossh_key = "11223344556677889900aabbccddeeff";
        let mut lines = Vec::new();
        for (label, secret) in [("s1", "aa01"), ("s2", "bb02")] {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            let port = listener.local_addr().unwrap().port();
            let srv_cfg = Arc::new(russh::server::Config {
                keys: vec![host_priv.clone()],
                window_size: 4 * 1024 * 1024,
                maximum_packet_size: 32_768,
                ..Default::default()
            });
            tokio::spawn(async move {
                while let Ok((tcp, _)) = listener.accept().await {
                    let cfg_clone = Arc::clone(&srv_cfg);
                    tokio::spawn(async move {
                        let ossh_srv = OsshStream::new_server(Box::new(tcp), ossh_key);
                        let handler = TaggedMockSsh {
                            label,
                            expected_user: "u".into(),
                            expected_pw: "p".into(),
                            sent_prefix: false,
                        };
                        if let Ok(session) =
                            russh::server::run_stream(cfg_clone, ossh_srv, handler).await
                        {
                            let _ = session.await;
                        }
                    });
                }
            });
            let entry = ServerEntry {
                ip_address: "127.0.0.1".into(),
                region: "US".into(),
                web_server_secret: secret.into(),
                capabilities: vec!["OSSH".into()],
                ssh_username: "u".into(),
                ssh_password: "p".into(),
                ssh_host_key: host_pub_b64.clone(),
                ssh_obfuscated_port: port,
                ssh_obfuscated_key: ossh_key.into(),
                ..Default::default()
            };
            lines.push(encode_server_entry(&entry).unwrap());
        }

        let tmp_dir = std::env::temp_dir().join(format!(
            "psiphon-rs-pool-test-{}",
            rand::RngCore::next_u64(&mut rand::thread_rng())
        ));
        let mut cfg = Config {
            propagation_channel_id: "FFFFFFFFFFFFFFFF".into(),
            sponsor_id: "FFFFFFFFFFFFFFFF".into(),
            network_id: "WIFI-pool".into(),
            limit_tunnel_protocols: vec!["OSSH".into()],
            disable_remote_server_list_fetcher: true,
            disable_api: true,
            tunnel_pool_size: 2,
            ssh_channel_window_size: 8 * 1024 * 1024,
            data_root_directory: tmp_dir.to_string_lossy().into_owned(),
            ..Default::default()
        };
        cfg.commit(true).unwrap();
        open_data_store(&cfg).unwrap();
        import_server_entry_lines(&cfg, &lines.join("\n"), SERVER_ENTRY_SOURCE_REMOTE, false)
            .unwrap();

        let ctl = Controller::new(cfg).unwrap();
        let cancel = CancelToken::new();
        let ctl_bg = Arc::clone(&ctl);
        let run_tok = cancel.child();
        let run_task = tokio::spawn(async move {
            ctl_bg.run(run_tok).await;
        });

        let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(5);
        while ctl.active_tunnel_count() < 2 && tokio::time::Instant::now() < deadline {
            tokio::time::sleep(std::time::Duration::from_millis(50)).await;
        }
        assert_eq!(ctl.active_tunnel_count(), 2, "pool did not reach size 2");

        // Keep both streams open concurrently so least-in-flight routes them to distinct tunnels.
        let mut st1 = ctl.dial("example.com:80").await.unwrap();
        let mut st2 = ctl.dial("example.com:80").await.unwrap();
        st1.write_all(b"ping").await.unwrap();
        st2.write_all(b"ping").await.unwrap();
        let mut b1 = [0u8; 32];
        let mut b2 = [0u8; 32];
        let n1 = st1.read(&mut b1).await.unwrap();
        let n2 = st2.read(&mut b2).await.unwrap();
        let r1 = String::from_utf8_lossy(&b1[..n1]).to_string();
        let r2 = String::from_utf8_lossy(&b2[..n2]).to_string();
        assert_ne!(r1, r2, "expected distinct tunnels for concurrent streams: {r1} vs {r2}");

        let stats = ctl.tunnel_stats();
        assert_eq!(stats.len(), 2);
        assert!(stats.iter().all(|s| s.local_window_size == 8 * 1024 * 1024));
        assert!(stats.iter().all(|s| s.peer_window_size == 4 * 1024 * 1024));
        assert!(stats.iter().all(|s| s.peer_max_packet_size == 32_768));

        // Large payload roundtrip (> 128 KiB) exercises OSSH zero-copy passthrough.
        let big = vec![0x5au8; 160 * 1024];
        st1.write_all(&big).await.unwrap();
        st1.flush().await.unwrap();
        let mut got = vec![0u8; big.len()];
        st1.read_exact(&mut got).await.unwrap();
        assert_eq!(got.as_slice(), big.as_slice());

        drop(st1);
        drop(st2);
        let seen_zero = Arc::new(AtomicUsize::new(0));
        let wait_drop = tokio::time::Instant::now() + std::time::Duration::from_secs(2);
        while ctl.tunnel_stats().iter().any(|s| s.in_flight != 0)
            && tokio::time::Instant::now() < wait_drop
        {
            tokio::time::sleep(std::time::Duration::from_millis(20)).await;
        }
        for s in ctl.tunnel_stats() {
            seen_zero.fetch_add(s.in_flight, Ordering::Relaxed);
        }
        assert_eq!(seen_zero.load(Ordering::Relaxed), 0);

        cancel.cancel();
        run_task.await.unwrap();
        close_data_store();
        let _ = std::fs::remove_dir_all(&tmp_dir);
    }
}

//! `sing-core`: Foundational buffers, `Socksaddr` metadata, cancellation, JSON/ABX codecs,
//! varints, anti-replay, and service primitives for the pure-Rust `sing` ecosystem.

pub mod abx;
pub mod buf;
pub mod cancel;
pub mod json;
pub mod logger;
pub mod metadata;
pub mod service;
pub mod varbin;

pub use buf::{
    is_low_memory, preferred_stream_buffer_size, preferred_udp_buffer_size, set_low_memory, Buffer,
    PacketBuf, BUFFER_SIZE, LOW_MEMORY_BUFFER_SIZE, LOW_MEMORY_UDP_BUFFER_SIZE, UDP_BUFFER_SIZE,
};
pub use cancel::CancelToken;
pub use json::{
    from_str_jsonc, merge_json_values, strip_json_comments, HumanDuration, JsonObject, Listable,
    MemoryBytes,
};
pub use logger::{nop_logger, AuthUser, Authenticator, LogLevel, Logger, NopLogger, StdLogger};
pub use metadata::{
    is_domain_name, AddressFamily, AddressSerializer, SocksHost, Socksaddr,
    MAX_IP_SOCKSADDR_LENGTH, MAX_SOCKSADDR_LENGTH, SOCKSADDR_SERIALIZER,
};
pub use service::{
    memory_limit_bytes, resident_memory_bytes, set_memory_limit_bytes, FileManager, Observable,
    PauseManager, ReplayFilter, ServiceRegistry,
};

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::{Ipv4Addr, Ipv6Addr};
    use std::time::Duration;

    #[test]
    fn test_packet_buf_headroom_and_low_memory() {
        let mut pkt = PacketBuf::from_slice_with_headroom(16, b"payload", 8);
        assert_eq!(pkt.front_headroom(), 16);
        assert_eq!(pkt.bytes(), b"payload");
        let hdr = pkt.extend_header(4);
        hdr.copy_from_slice(b"ABCD");
        assert_eq!(pkt.bytes(), b"ABCDpayload");
        pkt.over_cap(4);
        pkt.extend(4).copy_from_slice(b"TAIL");
        assert_eq!(pkt.bytes(), b"ABCDpayloadTAIL");

        set_low_memory(true);
        assert_eq!(preferred_stream_buffer_size(), LOW_MEMORY_BUFFER_SIZE);
        set_low_memory(false);
        assert_eq!(preferred_stream_buffer_size(), BUFFER_SIZE);
    }

    #[test]
    fn test_socksaddr_v4_mapped_and_serializers() {
        let mapped = Ipv4Addr::new(1, 1, 1, 1).to_ipv6_mapped();
        let addr = Socksaddr::from_ipv6(mapped, 443);
        assert!(addr.is_ipv4());
        assert_eq!(addr.to_string(), "1.1.1.1:443");

        let domain = Socksaddr::parse("example.com:8443");
        assert!(domain.is_domain());
        assert!(domain.is_fqdn());

        for target in [
            addr,
            domain,
            Socksaddr::from_ipv6(Ipv6Addr::LOCALHOST, 1080),
        ] {
            let mut wire = Vec::new();
            SOCKSADDR_SERIALIZER
                .write_addr_port(&mut wire, &target)
                .unwrap();
            let parsed = SOCKSADDR_SERIALIZER
                .read_addr_port(&mut wire.as_slice())
                .unwrap();
            assert_eq!(parsed, target);

            let vless = AddressSerializer::vless();
            wire.clear();
            vless.write_addr_port(&mut wire, &target).unwrap();
            let parsed_vless = vless.read_addr_port(&mut wire.as_slice()).unwrap();
            assert_eq!(parsed_vless, target);
        }
    }

    #[test]
    fn test_jsonc_comments_and_human_duration() {
        let raw = r#"
        {
            // single-line comment
            "timeout": "1m30s", /* inline
            multiline comment */
            # hash comment
            "url": "https://example.com/a//b/*not-a-comment*/",
            "ports": 443
        }/"#;
        // Strip trailing slash test first:
        let stripped = strip_json_comments(&raw[..raw.len() - 1]);
        #[derive(serde::Deserialize)]
        struct Cfg {
            timeout: HumanDuration,
            url: String,
            ports: Listable<u16>,
        }
        let cfg: Cfg = serde_json::from_str(&stripped).unwrap();
        assert_eq!(cfg.timeout.0, Duration::from_secs(90));
        assert_eq!(cfg.url, "https://example.com/a//b/*not-a-comment*/");
        assert_eq!(cfg.ports.as_slice(), &[443]);
    }

    #[tokio::test]
    async fn test_pause_manager_cancellable() {
        let pm = PauseManager::new();
        pm.network_pause();
        assert!(pm.is_paused());

        let token = CancelToken::new();
        token.cancel_with_cause("aborted");
        assert!(pm.wait_active(&token).await.is_err());

        let token2 = CancelToken::new();
        let pm2 = pm.clone();
        tokio::spawn(async move {
            tokio::time::sleep(Duration::from_millis(15)).await;
            pm2.network_recover();
        });
        pm.wait_active(&token2).await.unwrap();
        assert!(!pm.is_paused());
    }
}

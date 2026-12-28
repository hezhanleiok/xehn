//! Native WARP through X-Core: render the same WireGuard config the mihomo
//! exit receives and run it on the in-process X-Core engine instead.

use std::net::TcpListener;
use std::time::{Duration, Instant};

use xehnext_core::settings::Settings;
use xehnext_core::warpconf::{self, WarpProto};
use xehnext_core::warpreg;

fn free_port() -> u16 {
    let l = TcpListener::bind("127.0.0.1:0").expect("bind ephemeral");
    l.local_addr().unwrap().port()
}

#[test]
fn xcore_runs_warp_wireguard_config() {
    let geo = std::path::PathBuf::from(r"D:\work\xhwarp\xcore\testdata\geo");
    if !geo.join("geoip.dat").is_file() {
        eprintln!("skip: xcore geo files missing");
        return;
    }
    // SAFETY: single scenario in one test process.
    unsafe { std::env::set_var("XEHN_XCORE_GEO_DIR", &geo) };
    let acct = match warpreg::ensure_account(&mut |m| eprintln!("[warp] {m}")) {
        Ok((_, a)) => a,
        Err(e) => {
            eprintln!("skip: no warp account: {e}");
            return;
        }
    };
    for proto in [WarpProto::Wg, WarpProto::Awg] {
        let endpoint = warpreg::ranked_candidates(proto, "v4", "")
            .into_iter()
            .next()
            .unwrap_or_else(|| "162.159.192.1:2408".to_string());
        let mixed = free_port();
        let api = free_port();
        let yaml = warpconf::render_warp_config(&acct, proto, &endpoint, "v4", 1280, mixed, api)
            .expect("render warp config");
        let settings = Settings::default();
        let mut template = settings.render_options(false, false);
        template.proxy_mode = "global".into();
        let yaml = warpconf::apply_routing_rules(&yaml, &template, "WARP", &[]);
        eprintln!("[warp] {} endpoint {endpoint}, mixed {mixed}", proto.name());

        let svc = match xcore::xcore::service::XcoreService::start_with_node(&yaml, mixed, None) {
            Ok(s) => s,
            Err(e) => panic!("xcore warp {} start failed: {e}", proto.name()),
        };
        eprintln!("[warp] xcore listening {}", svc.socks_addr);
        let deadline = Instant::now() + Duration::from_secs(15);
        let mut last = String::new();
        let mut ok = false;
        for i in 0..5 {
            match xehnext_core::http::probe_url_via_http_proxy(
                mixed,
                "http://www.gstatic.com/generate_204",
                deadline,
            ) {
                Ok(code) if xehnext_core::http::is_ok_status(code) => {
                    eprintln!("[warp] {} attempt {i}: HTTP {code} -> native WARP works", proto.name());
                    ok = true;
                    break;
                }
                Ok(code) => last = format!("HTTP {code}"),
                Err(e) => last = e,
            }
            eprintln!("[warp] {} attempt {i}: {last}", proto.name());
            std::thread::sleep(Duration::from_secs(2));
        }
        drop(svc);
        assert!(ok, "native WARP {} probe failed: {last}", proto.name());
    }
}

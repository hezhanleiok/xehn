//! Helper: render the WARP WireGuard config to testdata for standalone
//! xcore-run TUN debugging.

use xehnext_core::warpconf::{self, WarpProto};
use xehnext_core::warpreg;

#[test]
fn dump_warp_yaml() {
    let Ok((_, acct)) = warpreg::ensure_account(&mut |_| {}) else {
        eprintln!("skip: no warp account");
        return;
    };
    let ep = warpreg::ranked_candidates(WarpProto::Wg, "v4", "")
        .into_iter()
        .next()
        .unwrap_or_else(|| "8.39.125.251:2408".into());
    let yaml =
        warpconf::render_warp_config(&acct, WarpProto::Wg, &ep, "v4", 1280, 17890, 19090).unwrap();
    let settings = xehnext_core::settings::Settings::load();
    let mut t = settings.render_options(true, true);
    // keep settings proxy_mode
    t.tun_mode = true;
    t.tun_device = "XEHN".into();
    t.mtu = 1280;
    let yaml = warpconf::apply_routing_rules(&yaml, &t, "WARP", &[]);
    let out = std::path::Path::new(r"D:\work\xhwarp\xcore\testdata\e2e\warp-bypass.yaml");
    std::fs::write(out, yaml).unwrap();
    eprintln!("wrote {} (endpoint {ep})", out.display());
}

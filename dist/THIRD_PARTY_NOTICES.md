# Third-Party Notices

This Windows x64 distribution of **XEHN (`xehnext`)** is pure Rust and ships
**no `mihomo.exe` and no `psiphon.exe`**. The distribution is provided under the
**GNU General Public License v3.0 (GPL-3.0)**; see `GPL-3.0.txt` for the full
license text.

---

## 1. Linked Core & Vendored Protocol Components

| Component | License | Upstream / Origin | Usage |
|---|---|---|---|
| **X-Core (`xcore-run.exe`)** | GPL-3.0 | Project Rust core (`xcore`) | Proxy, routing, DNS, TUN, WARP (WG / AWG / MASQUE), OpenVPN |
| **mihomo** (reference/port) | GPL-3.0 | https://github.com/MetaCubeX/mihomo | Wire-format & config/rule compatibility referenced by `xcore` |
| **sing-quic** (reference) | GPL-3.0 | https://github.com/SagerNet/sing-quic | Hysteria 2 wire-format reference in `xcore` |
| **psiphon-tunnel-core** (Rust port) | GPL-3.0 | https://github.com/Psiphon-Labs/psiphon-tunnel-core (original spec) / vendored Rust stack | In-process pure-Rust Psiphon exit (`tunnel_pool_size = 3`, `8 MiB` SSH window) |
| **sing** (vendored Rust crates) | GPL-3.0-or-later | https://github.com/hdjfhfjejrjfjs-byte/sing | Support runtime/primitives used by pure-Rust `psiphon-tunnel-core` |
| **russh** (`0.49.2`, vendored) | Apache-2.0 | https://github.com/warp-tech/russh | Pure-Rust SSH transport used by `psiphon-tunnel-core` |
| **Slint** (`1.19.1`) | GPL-3.0 / Royalty-free / Commercial | https://github.com/slint-ui/slint | Desktop GUI framework (`xehn.exe`) |

---

## 2. Permissive Upstream References & Dependencies

| Component | License | Repository | Usage |
|---|---|---|---|
| **amneziawg-go** | MIT | https://github.com/amnezia-vpn/amneziawg-go | AWG obfuscation semantics in `xcore` |
| **usque** | MIT | https://github.com/Diniboy1123/usque | MASQUE TLS setup & pinning design in `xcore` |
| **connect-ip-go** | MIT | https://github.com/quic-go/connect-ip-go | RFC 9484 CONNECT-IP framing in `xcore` |
| **meow-rs** | MIT | https://github.com/shadowsocks/meow-rs | `.mrs` binary rule-set parser reference |
| **Hysteria 2** (spec) | MIT | https://github.com/apernet/hysteria | Protocol specification |
| **boringtun** | BSD-3-Clause | https://github.com/cloudflare/boringtun | WireGuard Noise IK handshake & transport |
| **hyperium/h3** | MIT | https://github.com/hyperium/h3 | Vendored HTTP/3 crate (`h3 0.0.9`) |
| **Xray-core** | MPL-2.0 | https://github.com/XTLS/Xray-core | XHTTP splithttp / xmux protocol semantics |
| **REALITY** | MPL-2.0 | https://github.com/XTLS/REALITY | Handshake protocol semantics |

---

## 3. Bundled Runtime Data & Driver

| File | Origin | Notes |
|---|---|---|
| `core\wintun.dll` | [WireGuard Wintun](https://www.wintun.net/) | Precompiled Windows TUN driver; original signature retained |
| `core\geoip.dat` / `geoip.metadb` / `geosite.dat` | [MetaCubeX/meta-rules-dat](https://github.com/MetaCubeX/meta-rules-dat) | Routing rule databases |
| `core\client.config` / `server_list.dat` | Psiphon client configuration & initial server list | Loaded by the in-process pure-Rust Psiphon stack |

---

## Notice

This file is an engineering attribution inventory, not formal legal advice.
Retain this file and `GPL-3.0.txt` in all redistributions.

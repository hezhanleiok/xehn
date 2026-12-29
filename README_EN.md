<p align="center">
  <a href="README.md">简体中文</a> · <a href="README_EN.md"><strong>English</strong></a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main">Go (main)</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust"><strong>Rust (rust)</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">Android (xehn-android)</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN Rust" height="86" />
  </picture>
</p>

<p align="center">
  <a href="https://github.com/hezhanleiok/xehn/tree/rust"><img src="https://img.shields.io/badge/branch-rust%20(v0.1.0)-E85D3F?style=flat-square" alt="Rust Branch v0.1.0" /></a>
  <a href="https://github.com/hezhanleiok/xehn/releases"><img src="https://img.shields.io/github/downloads/hezhanleiok/xehn/total?style=flat-square&label=repo%20downloads&color=2EA44F" alt="Repo Downloads" /></a>
  <a href="https://github.com/hezhanleiok/xehn/stargazers"><img src="https://img.shields.io/github/stars/hezhanleiok/xehn?style=flat-square&color=1F6FEB" alt="Stars" /></a>
  <a href="https://github.com/hezhanleiok/xehn/commits/rust"><img src="https://img.shields.io/github/last-commit/hezhanleiok/xehn/rust?style=flat-square&color=0EA5E9" alt="Last Commit" /></a>
  <a href="dist/GPL-3.0.txt"><img src="https://img.shields.io/badge/distribution-GPL--3.0-blue?style=flat-square" alt="GPL-3.0" /></a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11%20(x64)-0078D4?style=flat-square&logo=windows11&logoColor=white" alt="Windows" />
  <img src="https://img.shields.io/badge/UI-Slint%201.19-3B82F6?style=flat-square" alt="Slint" />
  <img src="https://img.shields.io/badge/core-X--Core%20(Rust)-CE422B?style=flat-square&logo=rust&logoColor=white" alt="X-Core Rust" />
</p>

## What is XEHN Rust?

**XEHN Rust (`xehnext`)** is the **Rust rewrite** of the XEHN desktop client. It pairs a modern **Slint** UI with the custom pure-Rust **X-Core** proxy engine (`xcore-run.exe`). Distribution packages **no longer ship `mihomo.exe`** — only `psiphon.exe` is optionally retained as the Psiphon exit sidecar.

> Maintained alongside the original Go client on [`main`](https://github.com/hezhanleiok/xehn/tree/main). Free and open source for educational and research purposes.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Rust Client Home UI" width="880" />
  </picture>
</p>

---

## 🚀 Main features

- 🦀 **Pure-Rust client + custom X-Core**: Slint desktop shell driving `xcore-run.exe`; `mihomo.exe` has been removed, while `psiphon.exe` stays optional.
- ⚡ **High-throughput userspace TCP stack**: RFC 2018 SACK, NewReno/SACK fast recovery, 16 MiB receive window and congestion cap, plus in-tunnel hedged DNS resolution for strong WARP uplink and downlink speeds.
- 🌐 **Comprehensive protocol suite**: Built-in **WireGuard**, **AmneziaWG (AWG)**, **MASQUE H3**, **VLESS**, **VMess**, **Trojan**, **Shadowsocks / SS2022**, **Hysteria2**, **TUIC**, **AnyTLS**, and **XHTTP / REALITY / Vision / WebSocket** transports.
- 📎 **Multi-format subscriptions**: Parses **Clash YAML**, **Sing-Box JSON**, and **V2Ray share links / Base64** subscriptions with fronting management and fast delay testing.
- 🔀 **Dual chained exits**: Supports **Psiphon** and native **OpenVPN / VPN Gate** exits; node fetching and dialing ride the active front proxy.
- 🛡️ **System proxy, TUN & DNS leak protection**: WinINET system proxy with exit watchdog, `wintun.dll` TUN global routing, split-routing rules, and DNS leak protection.
- 🎨 **Modern Home UI & world map**: Luminous connection status button, dot-matrix world map, latency sorting, Light / Dark themes, Chinese / English switch, and system tray.
- 📦 **Two package formats**: Wizard-style **GUI Installer** (scope, license, custom path, tasks) and a **portable ZIP**.

---

## 🛠️ Project layout & build notes

> **Build prerequisite**: `Cargo.toml` references the companion private core repository **`hezhanleiok/xcore`** at `../xcore`. Place `xcore` alongside this branch before building locally.

<details>
<summary>Expand: Workspace layout, build commands, and history</summary>

### Workspace

```text
xehnext/
├── crates/
│   ├── app/     # Entry point, tray, settings, UI bindings
│   ├── core/    # Engine control plane, WARP / subscription / exit orchestration, Geo
│   ├── ipc/     # Named-pipe JSON-RPC 2.0
│   ├── sys/     # System proxy, watchdog, single instance, elevation
│   └── ui/      # Slint 1.19 desktop UI
├── assets/      # Application icons
├── docs/        # Development history (DEVELOPMENT-HISTORY.md) & README assets
├── tools/       # UI screenshot script
└── Cargo.toml
```

### Build & test

```powershell
$env:CARGO_INCREMENTAL = "0"
cargo test --workspace -- --test-threads=1
cargo build --release    # outputs target/release/xehn.exe
```

> Uses `x86_64-pc-windows-gnu` (`rust-lld` + MinGW-w64) by default; adjust `.cargo/config.toml` to match your local toolchain.

### Development history

See [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md) for Phase 2–7 and subsequent iteration notes.

</details>

---

## 📄 License & Third-Party Notices

- Both `xcore` and optional `psiphon.exe` are licensed under **GPL-3.0**; release bundles follow [GPL-3.0](dist/GPL-3.0.txt).
- See [`dist/THIRD_PARTY_NOTICES.md`](dist/THIRD_PARTY_NOTICES.md) for the attribution inventory.
- For the original Go Windows client, see [`main`](https://github.com/hezhanleiok/xehn/tree/main). For mobile, see [`xehn-android`](https://github.com/hezhanleiok/xehn/tree/xehn-android).

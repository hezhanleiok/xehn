<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN Rust" height="86" />
  </picture>
</p>

<p align="center">
  <a href="README.md">简体中文</a> · <a href="README_EN.md"><strong>English</strong></a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main">main</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust"><strong>rust</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">xehn-android</a>
</p>

<p align="center">
  <a href="https://github.com/hezhanleiok/xehn/tree/rust"><img src="https://img.shields.io/badge/version-v0.1.0-E85D3F?style=flat-square" alt="Version v0.1.0" /></a>
  <a href="https://github.com/hezhanleiok/xehn/stargazers"><img src="https://img.shields.io/github/stars/hezhanleiok/xehn?style=flat-square&color=1F6FEB" alt="Stars" /></a>
  <a href="dist/GPL-3.0.txt"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="GPL-3.0" /></a>
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11-0078D4?style=flat-square&logo=windows11&logoColor=white" alt="Windows" />
  <img src="https://img.shields.io/badge/core-X--Core%20(Rust)-CE422B?style=flat-square&logo=rust&logoColor=white" alt="X-Core Rust" />
</p>

Rust rewrite of XEHN (`xehnext`): Slint UI driving the custom Rust core `xcore-run.exe`. Builds no longer include `mihomo.exe`; `psiphon.exe` is kept only as an optional Psiphon exit sidecar.

Maintained separately from the Go branch ([`main`](https://github.com/hezhanleiok/xehn/tree/main)). For learning and research only.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Rust Home" width="880" />
  </picture>
</p>

## Features

- Core: Slint desktop shell running `xcore-run.exe`, without `mihomo.exe`.
- Protocols: WireGuard, AmneziaWG (AWG), MASQUE H3, VLESS, VMess, Trojan, Shadowsocks / SS2022, Hysteria2, TUIC, AnyTLS, plus XHTTP / REALITY / Vision / WebSocket.
- Subscriptions: Clash YAML, Sing-Box JSON, and V2Ray share links / Base64.
- Exits: Psiphon sidecar and native OpenVPN / VPN Gate; fetching and dialing go through the active front proxy.
- Performance: userspace TCP stack with RFC 2018 SACK, NewReno/SACK fast recovery, 16 MiB receive window, and in-tunnel hedged DNS.
- Capture & routing: system proxy with exit watchdog, `wintun.dll` TUN mode, split routing, and DNS leak protection.
- UI: node map, latency sorting, light/dark themes, Chinese/English switch, and tray icon.
- Packaging: GUI setup wizard (scope, license, custom path) and portable ZIP.

## Build from source

`Cargo.toml` references the companion private repo `hezhanleiok/xcore` at `../xcore`. Clone `xcore` next to this branch before building.

<details>
<summary>Layout and build commands</summary>

```text
xehnext/
├── crates/
│   ├── app/     startup, tray, settings, UI bindings
│   ├── core/    control plane, WARP / subscription / exit orchestration, Geo
│   ├── ipc/     named-pipe JSON-RPC 2.0
│   ├── sys/     system proxy, watchdog, single instance, elevation
│   └── ui/      Slint 1.19 UI
├── assets/      icons
├── docs/        development log (DEVELOPMENT-HISTORY.md) and images
├── tools/       screenshot script
└── Cargo.toml
```

```powershell
$env:CARGO_INCREMENTAL = "0"
cargo test --workspace -- --test-threads=1
cargo build --release
```

Defaults to `x86_64-pc-windows-gnu` (`rust-lld` + MinGW-w64); adjust `.cargo/config.toml` for your toolchain.

History: [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md).

</details>

## License

`xcore` and optional `psiphon.exe` are GPL-3.0; release bundles follow [GPL-3.0](dist/GPL-3.0.txt). See [`dist/THIRD_PARTY_NOTICES.md`](dist/THIRD_PARTY_NOTICES.md).

Other branches: [Go (`main`)](https://github.com/hezhanleiok/xehn/tree/main) · [Android (`xehn-android`)](https://github.com/hezhanleiok/xehn/tree/xehn-android).

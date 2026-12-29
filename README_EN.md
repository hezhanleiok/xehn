<p align="center">
  <a href="README.md">简体中文</a> · <a href="README_EN.md"><strong>English</strong></a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main"><strong>Go (main)</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust">Rust (rust)</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">Android (xehn-android)</a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN" height="86" />
  </picture>
</p>

<p align="center">
  <a href="https://github.com/hezhanleiok/xehn/releases/latest"><img src="https://img.shields.io/github/v/release/hezhanleiok/xehn?style=flat-square&label=release&color=E85D3F" alt="Release" /></a>
  <a href="https://github.com/hezhanleiok/xehn/releases"><img src="https://img.shields.io/github/downloads/hezhanleiok/xehn/total?style=flat-square&label=downloads&color=2EA44F" alt="Downloads" /></a>
  <a href="https://github.com/hezhanleiok/xehn/stargazers"><img src="https://img.shields.io/github/stars/hezhanleiok/xehn?style=flat-square&color=1F6FEB" alt="Stars" /></a>
  <a href="https://github.com/hezhanleiok/xehn/commits/main"><img src="https://img.shields.io/github/commit-activity/m/hezhanleiok/xehn?style=flat-square&color=0EA5E9" alt="Commit Activity" /></a>
  <a href="third_party/GPL-3.0.txt"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="GPL-3.0" /></a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11%20(x64)-0078D4?style=flat-square&logo=windows11&logoColor=white" alt="Windows" />
  <img src="https://img.shields.io/badge/core-warpscout%20%2B%20mihomo-5B6CF9?style=flat-square" alt="Core" />
  <img src="https://img.shields.io/badge/source%20baseline-1.1.80-6B7280?style=flat-square" alt="Source Baseline 1.1.80" />
</p>

## What is XEHN?

**XEHN** is a free, open-source, ad-free **Windows** client for Cloudflare WARP and multi-exit proxying. Built on [`vernette/warpscout`](https://github.com/vernette/warpscout) for endpoint discovery and the **mihomo** core for routing, it offers one-click account registration, endpoint optimization, optional **Psiphon** and **OpenVPN (VPN Gate)** exits, and **Clash subscription** fronting.

> For networking research and educational use only. Free and open source — resale is prohibited.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Windows Client Home UI" width="880" />
  </picture>
</p>

---

## 🚀 Main features

- 🖥️ **Native portable Windows app**: Self-drawn UI powered by `lxn/walk` (no browser or WebView dependency), DPI-aware scaling, and system tray support.
- 🎁 **One-click setup**: Auto-registers a WARP device on first run with 2-phase endpoint probing, tunnel verification, and a 6-hour local TTL cache.
- 🌐 **Multiple protocols & nesting**: Supports **WireGuard**, **AmneziaWG (AWG)**, **MASQUE (HTTP/3 & HTTP/2)**, and **WARP-in-WARP** dialer-proxy chains.
- 🔀 **Dual optional exits**: Stack **Psiphon** (isolated sidecar with concurrent region probing) or **OpenVPN / VPN Gate** (official API fetch, dual-API residential/datacenter classification, real handshake & throughput probing, auto or pinned relay).
- 📎 **Subscription fronting**: Import Clash YAML or share links as the front proxy and pair with exits; list fetching and probing ride the active front.
- 🛡️ **System proxy & TUN mode**: WinINET system proxy with restore guard by default, plus optional admin TUN global mode with embedded wintun.
- 🔒 **Split routing & DNS leak protection**: Built-in Global / Bypass CN / Blacklist / Custom presets, auto-updating Geo databases, DNS Guard, and IPv6 fail-closed protection.
- 🗺️ **World map & themes**: Live dot-matrix exit map, latency sorting, Light / Dark / System theme, Chinese / English live switch, and UI font scaling.
- 🔄 **Decoupled core & auto-update**: Manages `mihomo.exe` independently with one-click core updates and client release checks.
- ⌨️ **Shared GUI / CLI engine**: Double-click opens the GUI; pass arguments for `register`, `connect`, `status`, `list`, `disconnect`, or `scan`.

---

## 📦 Download & Quick start

1. Download the portable ZIP from [Releases](https://github.com/hezhanleiok/xehn/releases/latest) (source baseline on `main` is **1.1.80**).
2. Extract to any writable folder and double-click `xehn.exe`.
3. Click **Connect** to automatically register a WARP account, pick the best endpoint, and start routing.

> In portable mode, `WARP_CLIENT_HOME` anchors to the executable's folder — account, caches, configs, and logs stay self-contained inside it.

---

## 🛠️ Build from source & notes

<details>
<summary>Expand: Build commands, CLI usage, tests, and remote control list</summary>

### Requirements

- Go 1.26+ (`go.mod` targets `1.26.3`)
- [`akavel/rsrc`](https://github.com/akavel/rsrc) for embedding `app.manifest` and `logo.ico` via `pack.ps1`

### Build & package

```powershell
# Single binary (GUI on double-click, CLI with arguments)
go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=1.1.80 -X main.windowsGUIBuild=1" -o xehn.exe .

# Full portable ZIP via pack.ps1
powershell -ExecutionPolicy Bypass -File .\pack.ps1 [-MihomoPath <mihomo.exe>] [-PsiphonExePath <psiphon.exe>] [-PsiphonConfigPath <client.config>]
```

### CLI examples

```powershell
xehn register                   # register a WARP account
xehn connect -p awg             # connect with AWG (or wg / masque / masque-h2)
xehn connect -p awg --psiphon   # AWG front + Psiphon exit
xehn connect --tun              # TUN global mode (administrator required)
xehn status                     # show exit IP / latency / region
xehn list                       # list cached endpoints
xehn disconnect                 # stop core and restore system proxy
```

### Tests

```powershell
go test ./...

$env:WARP_TEST_MIHOMO='path\to\mihomo.exe'
go test -v -run TestMihomoAcceptsRenderedConfig .
```

### Licence notice & remote control list

Each install displays a machine-derived control code (`XXXX-XXXX-XXXX-XXXX`) on the About page and checks [`control.json`](control.json) at startup and every 15 minutes (fail-open when unreachable, caching the last verdict locally).

### Changelog

Root causes and verification records live in [`docs/CHANGELOG.md`](docs/CHANGELOG.md).

</details>

---

## 📄 License & Third-Party Notices

- Ships **GPL-3.0** components (`mihomo.exe`, `psiphon.exe`); distributions follow [GPL-3.0](third_party/GPL-3.0.txt).
- See [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md) for the full attribution inventory.
- Looking for the Rust rewrite? Switch to the [`rust` branch](https://github.com/hezhanleiok/xehn/tree/rust). For mobile, see [`xehn-android`](https://github.com/hezhanleiok/xehn/tree/xehn-android).

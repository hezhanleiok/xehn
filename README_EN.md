<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN" height="86" />
  </picture>
</p>

<p align="center">
  <a href="README.md">简体中文</a> · <a href="README_EN.md"><strong>English</strong></a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main"><strong>main</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust">rust</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">xehn-android</a>
</p>

<p align="center">
  <a href="https://github.com/hezhanleiok/xehn/releases/latest"><img src="https://img.shields.io/github/v/release/hezhanleiok/xehn?style=flat-square&label=release&color=E85D3F" alt="Release" /></a>
  <a href="https://github.com/hezhanleiok/xehn/releases"><img src="https://img.shields.io/github/downloads/hezhanleiok/xehn/total?style=flat-square&label=downloads&color=2EA44F" alt="Downloads" /></a>
  <a href="https://github.com/hezhanleiok/xehn/stargazers"><img src="https://img.shields.io/github/stars/hezhanleiok/xehn?style=flat-square&color=1F6FEB" alt="Stars" /></a>
  <a href="third_party/GPL-3.0.txt"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="GPL-3.0" /></a>
  <img src="https://img.shields.io/badge/platform-Windows%2010%2F11-0078D4?style=flat-square&logo=windows11&logoColor=white" alt="Windows" />
</p>

XEHN is a Windows Cloudflare WARP client. It reuses [`vernette/warpscout`](https://github.com/vernette/warpscout) for endpoint scanning and runs mihomo for routing. Extract, run, and click Connect — the first run registers a fresh device account automatically.

Free and open source, for learning and research only. Resale is prohibited.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Home" width="880" />
  </picture>
</p>

## Features

- Protocols: WireGuard, AmneziaWG (AWG), MASQUE (H3 / H2), and WARP-in-WARP chaining.
- Exits: optional Psiphon sidecar (concurrent region probing) and OpenVPN / VPN Gate (official API fetch, residential/datacenter classification, handshake and throughput probe, auto or pinned relay).
- Subscriptions: import Clash YAML or share links as the front proxy; fetching and probing run through the active front.
- Capture: WinINET system proxy by default with restore on exit; optional TUN mode (admin required, embedded wintun).
- Routing & DNS: Global, Bypass CN, Blacklist, and Custom presets, auto-updating Geo files, DNS Guard, and IPv6 fail-closed handling.
- UI: native `lxn/walk` canvas with no WebView; exit map, latency sorting, light/dark themes, Chinese/English switch, font scaling, and tray support.
- Single binary for GUI and CLI: double-click launches the window, arguments run commands.
- Decoupled `mihomo.exe` with in-app update checks and replacement.

## Download

1. Grab the portable ZIP from [Releases](https://github.com/hezhanleiok/xehn/releases/latest) (source baseline on `main` is `1.1.80`).
2. Extract to a writable folder and run `xehn.exe`.
3. Click Connect to register a WARP account and scan endpoints.

Account, caches, config, and logs stay inside the app folder by default (`WARP_CLIENT_HOME` overrides it).

## Build from source

<details>
<summary>Build, CLI, and tests</summary>

Requires Go 1.26+ (`go.mod` targets `1.26.3`) and [`akavel/rsrc`](https://github.com/akavel/rsrc) for embedding the icon and manifest.

```powershell
go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=1.1.80 -X main.windowsGUIBuild=1" -o xehn.exe ./cmd/xehn

powershell -ExecutionPolicy Bypass -File .\pack.ps1 [-MihomoPath <mihomo.exe>] [-PsiphonExePath <psiphon.exe>] [-PsiphonConfigPath <client.config>]
```

CLI examples:

```powershell
xehn register
xehn connect -p awg             # wg / masque / masque-h2
xehn connect -p awg --psiphon
xehn connect --tun              # administrator required
xehn status
xehn list
xehn disconnect
```

Tests:

```powershell
go test ./...

$env:WARP_TEST_MIHOMO='path\to\mihomo.exe'
go test -v -run TestMihomoAcceptsRenderedConfig ./cmd/xehn
```

History and root-cause notes: [`docs/CHANGELOG.md`](docs/CHANGELOG.md).

</details>

## Runtime notes

Each install shows a machine-derived control code on the About page and checks [`control.json`](control.json) at startup and every 15 minutes (fail-open when unreachable, keeping the cached verdict).

## License

Distributions bundle `mihomo.exe` and `psiphon.exe` (GPL-3.0) and are released under [GPL-3.0](third_party/GPL-3.0.txt). See [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md).

Other branches: [Rust (`rust`)](https://github.com/hezhanleiok/xehn/tree/rust) · [Android (`xehn-android`)](https://github.com/hezhanleiok/xehn/tree/xehn-android).

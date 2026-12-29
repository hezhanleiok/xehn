<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN Rust" height="86" />
  </picture>
</p>

<p align="center">
  <a href="README.md"><strong>简体中文</strong></a> · <a href="README_EN.md">English</a>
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

XEHN 的 Rust 重写分支（`xehnext`）：Slint 界面 + 自研 Rust 核心 `xcore-run.exe`。发行包已移除 `mihomo.exe`，仅保留可选的 `psiphon.exe` 作为赛风出口组件。

与 Go 版（[`main`](https://github.com/hezhanleiok/xehn/tree/main)）分开维护，互不影响。仅供学习交流。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Rust 首页" width="880" />
  </picture>
</p>

## 功能

- 核心：Slint 桌面壳调用自研 `xcore-run.exe`，不含 `mihomo.exe`。
- 协议：WireGuard、AmneziaWG (AWG)、MASQUE H3、VLESS、VMess、Trojan、Shadowsocks / SS2022、Hysteria2、TUIC、AnyTLS，支持 XHTTP / REALITY / Vision / WebSocket。
- 订阅：识别 Clash YAML、Sing-Box JSON 和 V2Ray 分享链接 / Base64。
- 出口：支持 Psiphon 赛风（sidecar）与原生 OpenVPN / VPN Gate，节点拉取和连接都经前置代理走。
- 性能：用户态 TCP 栈支持 RFC 2018 SACK、NewReno/SACK 快速恢复、16 MiB 接收窗口及隧道内并发 DNS。
- 接管与分流：系统代理（带 watchdog 还原）、`wintun.dll` TUN 模式、分流规则库和 DNS 防泄漏。
- 界面：节点地图、延迟排序、浅深主题、中英文切换、系统托盘。
- 打包：提供向导式 GUI 安装包（支持安装范围、协议确认、自定义路径）和绿色便携 ZIP。

## 从源码构建

`Cargo.toml` 通过 `../xcore` 引用配套私有仓库 `hezhanleiok/xcore`，编译前需将 `xcore` 放到同级目录。

<details>
<summary>目录结构与编译命令</summary>

```text
xehnext/
├── crates/
│   ├── app/     启动入口、托盘、设置与界面绑定
│   ├── core/    控制面、WARP/订阅/出口编排、Geo
│   ├── ipc/     命名管道 JSON-RPC 2.0
│   ├── sys/     系统代理、watchdog、单实例、权限
│   └── ui/      Slint 1.19 界面
├── assets/      图标
├── docs/        开发记录（DEVELOPMENT-HISTORY.md）与图片
├── tools/       截图脚本
└── Cargo.toml
```

```powershell
$env:CARGO_INCREMENTAL = "0"
cargo test --workspace -- --test-threads=1
cargo build --release
```

默认目标为 `x86_64-pc-windows-gnu`（`rust-lld` + MinGW-w64），按本机环境修改 `.cargo/config.toml` 即可。

迭代记录见 [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md)。

</details>

## 许可

配套 `xcore` 与可选 `psiphon.exe` 均为 GPL-3.0，发行包按 [GPL-3.0](dist/GPL-3.0.txt) 分发。第三方组件清单见 [`dist/THIRD_PARTY_NOTICES.md`](dist/THIRD_PARTY_NOTICES.md)。

其他分支：[Go 版 (`main`)](https://github.com/hezhanleiok/xehn/tree/main) · [Android 版 (`xehn-android`)](https://github.com/hezhanleiok/xehn/tree/xehn-android)。

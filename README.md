<p align="center">
  <a href="README.md"><strong>简体中文</strong></a> · <a href="README_EN.md">English</a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main">Go 主分支 (main)</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust"><strong>Rust 分支 (rust)</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">Android 分支 (xehn-android)</a>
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

## 什么是 XEHN Rust 版？

**XEHN Rust 版（`xehnext`）** 是 XEHN 桌面客户端的 **Rust 重写分支**：采用 **Slint** 现代桌面界面与自研 **X-Core** 纯 Rust 代理核心（`xcore-run.exe`），发行包**已移除 `mihomo.exe`**，仅按需保留 `psiphon.exe` 作为可选赛风出口组件。

> 本分支与原有 Go 主分支（[`main`](https://github.com/hezhanleiok/xehn/tree/main)）并存维护，互不覆盖。开源免费，仅供学习交流使用。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Rust 客户端首页界面" width="880" />
  </picture>
</p>

---

## 🚀 主要特性

- 🦀 **纯 Rust 客户端 + 自研 X-Core 核心**：Slint 界面驱动 `xcore-run.exe` 独立核心进程，彻底移除 `mihomo.exe`；保留 `psiphon.exe` 作为可选赛风出口。
- ⚡ **高吞吐用户态 TCP 栈**：内置 RFC 2018 SACK 解析、NewReno/SACK 快速恢复、16 MiB 接收窗口与拥塞上限及隧道内并发 DNS，WARP 直连吞吐大幅提升。
- 🌐 **全栈协议支持**：内置 **WireGuard**、**AmneziaWG (AWG)**、**MASQUE H3**、**VLESS**、**VMess**、**Trojan**、**Shadowsocks / SS2022**、**Hysteria2**、**TUIC**、**AnyTLS**，以及 **XHTTP / REALITY / Vision / WebSocket** 传输层。
- 📎 **多格式订阅识别**：统一解析 **Clash YAML**、**Sing-Box JSON** 与 **V2Ray 分享链接 / Base64** 订阅，支持前置节点管理与快速测速。
- 🔀 **链式双出口**：支持 **Psiphon 赛风出口** 与原生 **OpenVPN / VPN Gate 出口**；节点拉取与连接均经前置代理完成。
- 🛡️ **系统代理、TUN 与 DNS 防泄漏**：支持系统代理（带 watchdog 退出还原）、`wintun.dll` TUN 全局接管、分流规则库与 DNS 防泄漏保护。
- 🎨 **现代双主题首页与节点地图**：实时连接状态光晕按钮、点阵世界地图、延迟排序、浅色 / 深色主题、中英文切换与系统托盘。
- 📦 **双形态安装发布**：支持向导式 **GUI 安装包**（支持用户范围、协议确认、自定义路径与附加任务）以及 **绿色便携 ZIP**。

---

## 🛠️ 源码结构与构建说明

> **构建前置条件**：本分支 `Cargo.toml` 通过相对路径 `../xcore` 引用配套的私有核心仓库 **`hezhanleiok/xcore`**。本地编译前需先将 `xcore` 检出到同级目录。

<details>
<summary>展开查看：工程目录、编译命令与第三方组件</summary>

### 工作区目录

```text
xehnext/
├── crates/
│   ├── app/     # 启动入口、托盘、设置与界面绑定
│   ├── core/    # 引擎控制面、WARP/订阅/出口编排、Geo 管理
│   ├── ipc/     # 命名管道 JSON-RPC 2.0
│   ├── sys/     # 系统代理、watchdog、单实例与权限管理
│   └── ui/      # Slint 1.19 桌面界面
├── assets/      # 应用图标资源
├── docs/        # 历史演进记录（DEVELOPMENT-HISTORY.md）与 README 素材
├── tools/       # 界面截图工具
└── Cargo.toml
```

### 编译与测试

```powershell
# 同级目录放置 xcore 与本分支源码后执行
$env:CARGO_INCREMENTAL = "0"
cargo test --workspace -- --test-threads=1
cargo build --release    # 输出 target/release/xehn.exe
```

> 本分支默认使用 `x86_64-pc-windows-gnu`（`rust-lld` + MinGW-w64），请根据本机工具链调整 `.cargo/config.toml`。

### 历史开发记录

Phase 2–7 及后续各轮调试记录详见 [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md)。

</details>

---

## 📄 开源许可与第三方声明

- 配套核心 `xcore` 与可选组件 `psiphon.exe` 均遵循 **GPL-3.0**；整体发行包按 [GPL-3.0](dist/GPL-3.0.txt) 分发。
- 第三方组件与致谢清单见 [`dist/THIRD_PARTY_NOTICES.md`](dist/THIRD_PARTY_NOTICES.md)。
- 返回原版 Go 桌面客户端请访问 [`main` 分支](https://github.com/hezhanleiok/xehn/tree/main)；安卓版请访问 [`xehn-android` 分支](https://github.com/hezhanleiok/xehn/tree/xehn-android)。

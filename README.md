<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/brand-lockup-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/brand-lockup-light.png" />
    <img src="docs/assets/brand-lockup-light.png" alt="XEHN" height="86" />
  </picture>
</p>

<p align="center">
  <a href="README.md"><strong>简体中文</strong></a> · <a href="README_EN.md">English</a>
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

XEHN 是 Windows 下的 Cloudflare WARP 客户端，基于 [`vernette/warpscout`](https://github.com/vernette/warpscout) 做端点扫描，搭配 mihomo 负责流量转发。解压即用，首次连接自动注册设备账号。

仅供学习交流，开源免费，禁止售卖。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN 首页" width="880" />
  </picture>
</p>

## 功能

- 协议：WireGuard、AmneziaWG (AWG)、MASQUE (H3 / H2) 和 WARP-in-WARP 嵌套。
- 出口：支持叠加 Psiphon 赛风（独立进程，多地区测速）或 OpenVPN / VPN Gate（官方 API 拉取、家宽/机房分类、真实握手与吞吐测速、可固定节点）。
- 订阅：导入 Clash YAML 或分享链接作为前置节点，拉取和测速都经前置走。
- 接管方式：默认 WinINET 系统代理（退出自动还原）；可选 TUN 全局模式（需管理员权限，内嵌 wintun）。
- 分流与 DNS：全局、绕过大陆、黑名单、自定义预设，Geo 规则自动更新，带 DNS Guard 和 IPv6 fail-closed。
- 界面：`lxn/walk` 原生自绘，无 WebView；支持节点地图、延迟排序、浅深主题、中英文切换、字号调整和系统托盘。
- CLI / GUI 共用同一二进制：双击进界面，带参数走命令行。
- `mihomo.exe` 独立存放，支持界面内一键检查更新和替换。

## 下载

1. 在 [Releases](https://github.com/hezhanleiok/xehn/releases/latest) 下载便携 ZIP（当前 `main` 源码基线 `1.1.80`）。
2. 解压到可写目录，双击 `xehn.exe`。
3. 点连接，首启会自动注册 WARP 账号并缓存优选端点。

默认便携模式，账号、缓存、配置和日志都在程序所在目录（`WARP_CLIENT_HOME` 可覆盖）。

## 从源码构建

<details>
<summary>构建、命令行与测试</summary>

依赖 Go 1.26+（`go.mod` 目标 `1.26.3`），打包图标与 manifest 需要 [`akavel/rsrc`](https://github.com/akavel/rsrc)。

```powershell
# 编译（无控制台窗口，带参数仍可作为 CLI 使用）
go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=1.1.80 -X main.windowsGUIBuild=1" -o xehn.exe ./cmd/xehn

# 打包便携 ZIP
powershell -ExecutionPolicy Bypass -File .\pack.ps1 [-MihomoPath <mihomo.exe>] [-PsiphonExePath <psiphon.exe>] [-PsiphonConfigPath <client.config>]
```

常用命令：

```powershell
xehn register
xehn connect -p awg             # 可选 wg / masque / masque-h2
xehn connect -p awg --psiphon
xehn connect --tun              # 需要管理员权限
xehn status
xehn list
xehn disconnect
```

测试：

```powershell
go test ./...

$env:WARP_TEST_MIHOMO='path\to\mihomo.exe'
go test -v -run TestMihomoAcceptsRenderedConfig ./cmd/xehn
```

版本历史与排查记录见 [`docs/CHANGELOG.md`](docs/CHANGELOG.md)。

</details>

## 运行说明

启动时会提示免费开源声明，“关于”页可查看本机控制码。客户端启动时及每 15 分钟读取 [`control.json`](control.json)（连不上时沿用本地缓存，不影响使用）。

## 许可

发行包包含 `mihomo.exe` 和 `psiphon.exe`（GPL-3.0），整体按 [GPL-3.0](third_party/GPL-3.0.txt) 分发。第三方组件清单见 [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)。

其他分支：[Rust 版 (`rust`)](https://github.com/hezhanleiok/xehn/tree/rust) · [Android 版 (`xehn-android`)](https://github.com/hezhanleiok/xehn/tree/xehn-android)。

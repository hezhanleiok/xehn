<p align="center">
  <a href="README.md"><strong>简体中文</strong></a> · <a href="README_EN.md">English</a>
  &nbsp;|&nbsp;
  <a href="https://github.com/hezhanleiok/xehn/tree/main"><strong>Go 主分支 (main)</strong></a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/rust">Rust 分支 (rust)</a> ·
  <a href="https://github.com/hezhanleiok/xehn/tree/xehn-android">Android 分支 (xehn-android)</a>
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

## 什么是 XEHN？

**XEHN** 是一款开源、免费、无广告的 **Windows** Cloudflare WARP 与多出口代理客户端。基于 [`vernette/warpscout`](https://github.com/vernette/warpscout) 端点扫描引擎与 **mihomo** 核心构建，解压即用、自动注册设备账号、一键优选端点并连接，同时支持 **Psiphon 赛风**、**OpenVPN（VPN Gate）** 出口及 **Clash 订阅前置**。

> 本项目仅用于网络协议研究与学习交流，开源免费，禁止售卖。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/hero-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/hero-light.png" />
    <img src="docs/assets/hero-light.png" alt="XEHN Windows 客户端首页界面" width="880" />
  </picture>
</p>

---

## 🚀 主要特性

- 🖥️ **原生绿色便携客户端**：基于 `lxn/walk` 自绘 Windows 界面，无浏览器 / WebView 依赖，支持 DPI 高清缩放与系统托盘驻留。
- 🎁 **开箱即用，自动优选**：首次连接自动注册 WARP 设备账号，两阶段端点探测 + 隧道校验，6 小时本地 TTL 缓存。
- 🌐 **多传输协议与嵌套链式**：支持 **WireGuard**、**AmneziaWG (AWG)**、**MASQUE (HTTP/3 / HTTP/2)** 以及 **WARP-in-WARP** 嵌套链式代理。
- 🔀 **双出口自由叠加**：支持 **Psiphon 赛风出口**（独立进程，多地区并发测速）与 **OpenVPN / VPN Gate 出口**（官方 API 直拉、双 API 家宽/机房分类、真实握手与吞吐测速、自动/固定节点）。
- 📎 **订阅前置模式**：支持导入 Clash YAML / 分享链接作为前置节点，与出口灵活组合，统一走前置拉取与测速。
- 🛡️ **系统代理与 TUN 全局模式**：默认 WinINET 系统代理并带退出还原守卫；可选 TUN 虚拟网卡接管（管理员权限，内嵌 wintun）。
- 🔒 **分流规则与 DNS 防泄漏**：内置全球 / 绕过大陆 / 黑名单 / 自定义分流、Geo 自动更新、DNS Guard 与 IPv6 fail-closed 防泄漏。
- 🗺️ **节点点阵地图与双主题**：实时出口位置地图、延迟测速排序、浅色 / 深色 / 跟随系统主题、中文 / English 实时切换与字号调节。
- 🔄 **核心分离与在线更新**：客户端与 `mihomo.exe` 分离管理，支持一键下载/替换核心及客户端自动更新检查。
- ⌨️ **GUI / CLI 同源**：无参数双击打开图形界面，带参数直接执行 `register` / `connect` / `status` / `list` / `disconnect` / `scan`。

---

## 📦 下载与快速开始

1. 前往 [Releases](https://github.com/hezhanleiok/xehn/releases/latest) 下载便携包 ZIP（当前 `main` 分支源码基线为 **1.1.80**）。
2. 解压到任意可写目录，双击 `xehn.exe` 启动图形界面。
3. 点击 **连接** 即可自动完成 WARP 账号注册、端点优选并建立代理。

> 便携模式下 `WARP_CLIENT_HOME` 默认锚定在程序目录，账号、缓存、配置与日志均保存在本地文件夹内。

---

## 🛠️ 从源码构建与说明

<details>
<summary>展开查看：构建命令、CLI 用法、测试与运行控制说明</summary>

### 环境要求

- Go 1.26+（`go.mod` 目标版本 `1.26.3`）
- Windows 下打包资源对象需要 [`akavel/rsrc`](https://github.com/akavel/rsrc)

### 构建与打包

```powershell
# 编译单文件（双击无黑框启动 GUI，带参数作为 CLI 运行）
go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=1.1.80 -X main.windowsGUIBuild=1" -o xehn.exe .

# 使用官方打包脚本生成便携 ZIP（可指定 mihomo / psiphon 路径）
powershell -ExecutionPolicy Bypass -File .\pack.ps1 [-MihomoPath <mihomo.exe>] [-PsiphonExePath <psiphon.exe>] [-PsiphonConfigPath <client.config>]
```

### 常用 CLI 命令

```powershell
xehn register                   # 注册 WARP 账号
xehn connect -p awg             # 使用 AWG 连接（可选 wg / masque / masque-h2）
xehn connect -p awg --psiphon   # AWG 前置 + Psiphon 出口
xehn connect --tun              # TUN 全局模式（需管理员权限）
xehn status                     # 查看出口 IP / 延迟 / 地区
xehn list                       # 查看缓存端点列表
xehn disconnect                 # 断开连接并还原系统代理
```

### 测试

```powershell
go test ./...

# 真实 mihomo 核心集成测试
$env:WARP_TEST_MIHOMO='path\to\mihomo.exe'
go test -v -run TestMihomoAcceptsRenderedConfig .
```

### 许可提示与远程控制码

程序启动时会展示开源免费声明，并在“关于”页显示本机控制码（`XXXX-XXXX-XXXX-XXXX`）。客户端在启动时及每 15 分钟读取默认分支的 [`control.json`](control.json)（采用 fail-open 策略，网络不可达时保持本地缓存结果，不影响正常使用）。

### 版本记录

历次修复根因与验证细节见 [`docs/CHANGELOG.md`](docs/CHANGELOG.md)。

</details>

---

## 📄 开源许可与第三方声明

- 本项目因集成并分发 **GPL-3.0** 组件（`mihomo.exe`、`psiphon.exe`），发行包遵循 [GPL-3.0](third_party/GPL-3.0.txt)。
- 详细第三方组件与致谢清单见 [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md)。
- 正在探索纯 Rust 重写版本？请切换至 [`rust` 分支](https://github.com/hezhanleiok/xehn/tree/rust)；移动端请查看 [`xehn-android` 分支](https://github.com/hezhanleiok/xehn/tree/xehn-android)。

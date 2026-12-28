> **分支说明**：本分支（`rust`）为 XEHN 纯 Rust 重写客户端（`xehnext`）源码；原有 Go 客户端保留在 `main` 分支。
> 本地编译需将配套私有核心仓库 `hezhanleiok/xcore` 检出到同级目录 `../xcore`（`Cargo.toml` 引用 `../xcore`）。
# XEHN Rust 客户端（xehnext）

XEHN 的 Rust 重写版：Slint 桌面界面 + 自研引擎控制面 + mihomo / Psiphon sidecar 数据面。
当前为可运行版本（最新构建：`dist/xehn.exe`，sha256 `CC372A38E4727BEE…`；`dist/core/xcore-run.exe`，sha256 `8D0979390117D5DC…`，2026-12-28）。

> 旧 Go 客户端已按清理要求删除；历史修改记录（Phase 2–7、第一轮～第十轮修复细节）完整保留在
> [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md)。

---

## 1. 快速运行

```
xehnext/
├── dist/
│   ├── xehn.exe              # 最终 release 二进制（无黑框 windows 子系统）
│   ├── core/                 # 运行所需 sidecar 与 Geo 数据
│   │   ├── mihomo.exe        # 第三方 Clash/mihomo 内核（Go）
│   │   ├── psiphon.exe       # 第三方赛风客户端（Go，可选出口）
│   │   ├── client.config     # 赛风配置模板
│   │   ├── server_list.dat   # 赛风初始服务器列表
│   │   ├── geosite.dat       # 域名分流库
│   │   ├── geoip.metadb      # IP 分流库（mihomo）
│   │   ├── geoip.dat         # IP 分流库（X-Core / v2ray 格式）
│   │   └── wintun.dll        # X-Core TUN 模式驱动（Windows）
│   ├── THIRD_PARTY_NOTICES.md
│   └── GPL-3.0.txt
├── crates/                   # Rust 源码（app / core / ui / sys / ipc）
├── assets/                   # 图标资源
├── tools/shot.ps1            # 界面截图脚本
├── docs/DEVELOPMENT-HISTORY.md
├── Cargo.toml / Cargo.lock
└── .cargo/config.toml        # rust-lld + w64devkit 编译器配置
```

直接运行 `dist\xehn.exe` 即可：`core/` 位于 exe 同级目录，客户端按以下顺序查找核心目录：

1. 环境变量 `XEHN_CORE_DIR`；
2. `<exe 所在目录>/core`；
3. `%LOCALAPPDATA%\XEHN\core`；
4. 旧开发目录回退路径（`D:\work\xhwarp\warp-client\core`，已删除，仅作兼容保留）。

用户数据在 `%LOCALAPPDATA%\XEHN\`：`settings.json`、日志、WARP 账号、端点缓存、VPN Gate 节点缓存、中继质量记忆等。
日志文件：`%LOCALAPPDATA%\XEHN\logs\shell.log`。

隐藏子命令：`xehn rpc-helper --pipe <name>`（sidecar JSON-RPC 助手）、`xehn watchdog --client-pid <pid>`（客户端退出后还原系统代理）。

### 1.1 X-Core 自研引擎（可选，Windows）

自研 Rust 核心位于工作区 `../xcore`（从 Android `rust-engine` 只读移植的平台无关模块：`selfstack` / `proto` / `xcore` / `socks5`，另加 Windows wintun 数据面）。`xehnext-core` 通过 path 依赖直接链接，不经过 FFI。

- 启用：默认引擎为 `xcore`（兼容迁移旧 `settings.json` 中的 `mihomo`）；环境变量 `XEHN_CORE=mihomo` 可回退。
- 回退：`XEHN_CORE_FALLBACK=1`（默认开）在 X-Core 启动失败时回退 mihomo；`=0` 关闭。
- 代理模式：X-Core 绑定与 mihomo 相同的 mixed 端口（SOCKS5 + HTTP），系统代理与健康探测无需改动。
- 原生 WARP：`XEHN_CORE=xcore` 时 WARP `wg` / `awg` 直接由 X-Core 运行（已实测 Cloudflare 204）；MASQUE 暂不稳定、GOOL / MASQUE-in-MASQUE 仍走 mihomo。
- TUN 模式：X-Core 用 `wintun.dll` 创建适配器（`198.18.0.1/30` + `fdfe:dcba:9876::1/126`、默认路由），需要管理员权限；`wintun.dll` 位于 `dist/core/`。
- Geo 数据：`XEHN_XCORE_GEO_DIR` 指定目录（默认 work dir / exe 目录），读取 `geoip.dat` / `geosite.dat`；缺失时带 15 秒超时在线下载，不阻塞启动。
- 独立运行：`xcore/target/release/xcore-run.exe --config <clash.yaml> [--socks-port 1080] [--node NAME] [--tun]`。
- 集成测试：`cargo test -p xehnext-app --test xcore_engine`（本地 Xray VLESS+WS 端到端）、`--test xcore_engine_warp`（Engine 原生 WARP WG/AWG）、`--test xcore_warp`。

---

## 2. 工程结构

```
crates/
├── core/   引擎与业务核心（23 个文件，约 12,300 行）
│   ├── engine.rs      引擎门面：装配出口、订阅/WARP/Psiphon/OpenVPN 分支、连接/断开
│   ├── outbound.rs    统一出站控制面：ExitKind、ExitDriver trait、OutboundManager
│   ├── drivers.rs     出口驱动：Direct / Mihomo / Warp / Psiphon / OpenVpn + 健康与测速
│   ├── sidecar.rs     sidecar 监督：Job 对象、就绪探测、崩溃重启滑窗
│   ├── warpconf.rs    WARP 模式 mihomo 配置生成（6 协议 + 赛风/OpenVPN 链式 + 分流规则）
│   ├── warpreg.rs     WARP 账号自动注册（WG + MASQUE）、端点缓存与扫描
│   ├── psiphon.rs     赛风 sidecar 配置覆盖、stdout/stderr 通知解析
│   ├── vpngate.rs     VPN Gate 列表/镜像池、双 API 分类、测速、质量记忆、健康
│   ├── sub.rs         订阅与分享链接解析（Go 逐函数移植）
│   ├── config.rs      订阅模式 mihomo 配置生成（与 Go 金样逐字节一致）
│   ├── geo.rs         Geo 数据校验、CDN 自动下载/更新、回滚
│   ├── delay.rs       mihomo REST 延迟/组延迟测试
│   ├── settings.rs    设置模型（settings.json）与 RenderOptions 映射
│   ├── host.rs        系统代理快照持久化/还原
│   ├── health.rs      HealthGuard（连续失败）与 SlidingHealth（滑动窗口）
│   ├── helper.rs      sidecar helper 的命名管道 JSON-RPC 客户端
│   ├── http.rs        最小 HTTP 状态探测（直连/经代理）
│   ├── mihomo.rs      最小配置渲染 + 原子写
│   ├── paths.rs       core/work/data 目录解析
│   └── regions.rs     赛风地区表
├── app/    xehn.exe 入口（6 个文件，约 5,900 行）
│   └── main.rs        日志、UI 回调、引擎线程、定时器、订阅/选择器模型、helper/watchdog
├── ui/     Slint 界面（4 个 .rs 约 1,100 行 + 12 个 .slint 约 4,500 行）
│   ├── ui/            app / home / nodes / logs / settings / about / vpnpicker /
│   │                  choicepopup / inputdialog / widgets / theme / i18n
│   └── src/           map.rs（点阵地图）、theme.rs（主题切换）、lib.rs
├── sys/    Windows 系统集成（6 个文件，约 1,700 行）
│   ├── proxy.rs       系统代理：WinINet/注册表 + 回读校验 + 快照/还原
│   ├── dnsguard.rs    TUN 模式主机 DNS 守护（netsh 设置/回读/快照/还原）
│   ├── proc.rs        Job 对象（KILL_ON_JOB_CLOSE）、隐藏进程、端口等待、TUN 就绪
│   ├── autostart.rs   HKCU Run 开机自启
│   ├── clipboard.rs   Win32 剪贴板读写
│   └── lib.rs         单实例互斥体、窗口激活、AppUserModelID、内存信息
└── ipc/    命名管道 IPC（1 个文件，约 550 行）：长度前缀 JSON 帧 + token 握手 + JSON-RPC 2.0
```

另有 `warp-poc/`（Rust，约 2,200 行）：独立原生 WARP 协议栈验证工程（gotatun WireGuard、AmneziaWG 混淆、quinn+h3 MASQUE、HTTP/2 CONNECT-IP 回退）。**仅用于验证协议可行性，未接入产品数据面**。

---

## 3. 架构与实现原理

### 3.1 线程与状态模型

```
UI 线程（Slint 事件循环 + 200ms 定时器）
   │  EngineCommand::Connect / Disconnect / Shutdown（mpsc channel）
   ▼
引擎线程（独占 Engine / OutboundManager / Sidecars）
   │  250ms 轮询：tick()、健康探测、带宽采样、自愈重连
   ▼
共享状态 Arc<Mutex<EngineShared>>：phase / last_error / notice / exit_ip / geo / latency
   ▲
UI 定时器读取并刷新 session_state、首页信息、日志页
```

- **慢操作绝不在共享锁内执行**：系统代理设置、watchdog 启动、TUN DNS guard（`LookupHost` 最长 6s）都在锁外完成，避免 UI 每 120–200ms 抢锁导致窗口卡顿/转圈。
- **UI 线程只发命令、读状态**；连接、切换出口、重试、配置重渲染都在引擎线程完成。
- 日志同时写入内存环形缓冲（12,000 行）和 `shell.log`；日志页按级别过滤、搜索、复制、导出、清空。

### 3.2 统一出站层（控制面）

- `ExitKind`：`Direct`、`Warp`、`Psiphon`、`OpenVpn`、`Mihomo`。
- 每个出口实现 `ExitDriver`：`available / start / stop / health / is_running / tick`，另提供 `current_relay / bandwidth`（OpenVPN 用）。
- `OutboundManager::switch_to` 是**幂等 + 事务式**的：
  1. 可用性门禁；
  2. 已是目标且健康 → 直接返回；
  3. 启动目标并做数据面健康探测；
  4. 目标健康后才停旧出口；全部失败则回滚到旧出口（必要时重启旧出口）；
  5. 每次尝试都有日志。
- `Sidecar` 监督：子进程进入 `KILL_ON_JOB_CLOSE` 的 Job 对象（shell 退出/被杀/崩溃时内核一并结束），`CREATE_NO_WINDOW` 启动，轮询就绪（HTTP `/version` 或 TCP），60 秒内最多重启 3 次后判失败。
- mihomo 配置通过临时文件 + 原子重命名写入 `work_dir/config.yaml`。

### 3.3 WARP 模式（6 种协议）

`warpreg.rs` 在首次启动时向 Cloudflare 注册新 WARP 设备（WG 与 MASQUE 设备写入同一个 `warpscout-account.json`），并扫描/缓存可用端点（`warp-endpoints.json`）。`warpconf.rs` 生成完整 mihomo 配置：

| 协议 | 渲染方式 |
|---|---|
| `wg` | `type: wireguard`，`ip-stack: mips` + `bbr`，`remote-dns-resolve` |
| `awg` | WireGuard + `amnezia-wg-option`（jc/jmin/jmax/h1–h4 等混淆参数） |
| `gool` | WARP-in-WARP：外层 `WG WARP OUTER` + 内层 `WG WARP-in-WARP`，内层 `dialer-proxy` 指外层，内层 MTU 1220，外层不带 DNS |
| `masque` | `type: masque`（HTTP/3 QUIC，SNI `consumer-masque.cloudflareclient.com`） |
| `masque_h2` | 同上 + `network: h2`（HTTP/2 over TCP） |
| `masque_mm` | MASQUE in MASQUE：外层 MASQUE + 内层 `dialer-proxy` 指外层 |

- GOOL / MASQUE in MASQUE 属于嵌套协议，**禁止叠加 Psiphon / OpenVPN 出口**（UI 禁用开关，引擎忽略旧设置）。
- 端点候选池与扫描规则：WG/AWG/GOOL 共享 WG 端点缓存，MASQUE 家族使用固定 `162.159.198.x` 列表不再扫描；切换协议不触发后台扫描（避免同账号多会话冲突与 CPU 抖动）。
- 路由预设（global / bypass / blacklist / direct / custom）通过 `apply_routing_rules` 注入；**端点轮换重渲染时同样保留预设规则**。

### 3.4 Psiphon 出口

- `psiphon.exe` 作为本地 SOCKS5 服务运行，它的上游拨号走 WARP / 订阅前置：
  - mihomo 配置增加专用 `socks-port` 入站、`find-process-mode: always`；
  - `IN-PORT,<underlay>,WARP` 与 `PROCESS-NAME,psiphon.exe,WARP` 把赛风自身拨号导到 WARP/订阅底座；
  - 客户端流量走 `PSIPHON` 选择组（本地 socks5 outbound），DNS 使用 `#PSIPHON`。
- 启动顺序：**先启动 mihomo 基础内核，再启动 psiphon.exe**（否则赛风首个服务器列表请求被拒会退避数十秒）。
- `psiphon.rs` 按 Go `buildPsiphonConfig` 覆盖 `LocalSocksProxyPort` / `UpstreamProxyURL` / `EgressRegion` / `LimitTunnelProtocols`，并解析 stdout/stderr 的 `ListeningSocksProxyPort` / `Tunnels` / `establishedTunnelsCount` 通知判断就绪。
- 赛风进程同样加入 kill-on-close Job，强杀客户端不会残留 `psiphon.exe`。

### 3.5 OpenVPN 出口（VPN Gate）

- **节点来源**：官方 VPN Gate 列表 + 社区镜像滚动池 `GeorgeXie2333/vpngate-list-mirror`（`pool/servers.json` 经 CDN 下载，通过前置代理拉取，不直连）。只保留 `vpn_probe.status=verified`、`protocol=tcp|udp`、7 天内验证过的节点；当前缓存约 **1,110 节点 / 41 国**。UDP 条目无 `probe_targets`，刷新时并发拉取配置解析端口。
- **配置懒加载**：节点只存 `profile_sha`，连接选中节点/按国家测速时从 CDN 并发拉取 `pool/configs/<sha>.json`，随后对子集做 **ip-api.com + ipwho.is 双 API** 家宽/机房交叉验证。
- **链式出站**：`render_openvpn_config` / `render_openvpn_exit_yaml` 生成 mihomo 原生 `type: openvpn` 出站，`dialer-proxy` 指向当前 WARP 协议（或订阅模式下的当前订阅节点）；内联 PEM、`ping: 10`、`ping-restart: 60`、`handshake-timeout`（UDP 上限 15s）。
- **固定节点 vs 自动模式**：
  - 固定节点（`openvpn_node` 非空）**只使用该节点**，失败/断流不切换其他节点；节点下线时明确报错提示刷新后重选或改自动。
  - 自动模式按质量分层排序：`fast+stable`（稳态 ≥300 KiB/s 且稳定性 ≥0.5）> 未测 > 可用偏慢 > 慢/不稳定 > 近期劣化（6h）；同级按稳态吞吐降序，再 TCP 优先于 UDP；近期失败节点跳过 10 分钟。
- **两阶段测速**：突发 3 MB / 5 秒 → 稳态 3 个 2 秒窗口（稳态取后两窗最小值，稳定性 = 最小/最大）；结果写入 `vpngate-relay-memory.json`（`quality` 24h、`degraded` 6h）。
- **握手门禁**：冷 OpenVPN 握手 7–28 秒，不能走 mihomo 混合端口入站（硬上限 5 秒）；启动后先经 REST `/proxies/OPENVPN|SUB-EXIT/delay` 等待握手（TCP 最多 32 秒 / UDP 17 秒），再做测速。
- **健康与自愈**：
  - 每 8 秒探测一次（6 秒超时），URL 为 IP 字面量 `http://1.1.1.1/generate_204`（不依赖隧道 DNS）；
  - 40 秒滑动窗口：失败 ≥3 次，或样本 ≥4 且成功率 <60% 判为劣化；
  - 每约 45 秒采样一次 1.5 MB 持续带宽，低于 180 KiB/s 计入健康窗口；
  - 自动模式劣化：标记 degraded 并自愈重连（自动轮换下一个中继）；固定节点劣化：不切换节点，首页状态行提示“固定节点质量差，建议切换节点或改用自动选择”，仅窗口内全部探测失败 ≥3 次时重连同一节点。
- **嵌套 MTU / UDP**：嵌套 TCP OpenVPN 的 TUN MTU 上限 1100（缓解 TCP-over-TCP 重传耦合），UDP 保持 1160。mihomo `dialer-proxy` 可通过 WireGuard/MASQUE 的 `ListenPacketContext` 转发 UDP，因此支持 UDP 中继；但当前镜像池 UDP 条目大多陈旧抖动，作为低优先级候选保留（TCP 优先、15 秒握手上限）。
- **按国家测延迟**：只测固定节点或所选国家节点；超过 90 个自动分波，使用单 mihomo 内核批量组延迟（`OVPN-PROBE` 组），不做直连测速。

### 3.6 订阅模式

- `sub.rs`：分享链接（ss / ssr / vmess / vless / trojan / hysteria2 / tuic / wireguard / socks5 / http(s)）、Clash YAML `proxies`、base64/纯文本 URI 列表解析；名称清洗去重、国旗/CC 识别、SSRF 安全校验与重试。
- `config.rs`：订阅模式 mihomo 配置渲染（DNS/TUN、路由规则、DNS guard 规则、国内/国外 DoH 列表等），**与 Go 金样逐字节一致**（`crates/core/tests/golden`）。
- 订阅模式下的赛风/OpenVPN 链式出口：赛风通过专用 socks 入站 + `SUB-BASE` 规则走当前订阅节点；OpenVPN 出站 `dialer-proxy` 指向当前订阅节点。
- 界面支持订阅源管理、导入（URL 或本地文件路径，可选分组）、切换、刷新、节点固定/选择与延迟测速。

### 3.7 分流、DNS 与 Geo

- 预设：`global`、`bypass`（绕过大陆）、`blacklist`、`direct`、`custom`。WARP / 赛风 / OpenVPN 配置均由 `apply_routing_rules` 重写规则，出口组名分别为 `WARP` / `PSIPHON` / `OPENVPN`（订阅为 `SUB-EXIT`）。
- bypass：输出 `GEOSITE,cn,DIRECT`、`GEOIP,CN,DIRECT,no-resolve`、`GEOSITE,geolocation-!cn,<出口>` 等规则，并把国内 DoH（`223.6.6.6` / `1.12.12.12`）显式加入 DIRECT 规则（否则 `respect-rules: true` 会让国内 DNS 绕道海外隧道，导致国内网站高延迟）。
- DNS：WARP/赛风/OpenVPN 配置的海外 DoH 使用 5 个并发解析器（8.8.8.8 / 8.8.4.4 / 1.1.1.1 / 1.0.0.1 / 9.9.9.9，全部走出口组），并启用 `cache-algorithm: arc`；mihomo `batchExchange` 并发查询全部 nameserver 取最快响应。
- Geo：`geo_data_ready` 做文件大小门槛，`geo_data_valid` 用 `mihomo -t` 解析校验；`geo::download_geo_data` 按 CDN 源顺序下载（.part 写入、尺寸/完整性检查、校验失败回滚备份）；60 小时周期检查（HEAD 比对），会话中只检查不替换；连接前把 geo 文件按大小同步到 mihomo `-d` 工作目录，避免内核自行去 GitHub 下载导致启动超时。

### 3.8 系统集成

- **系统代理**：`crates/sys/proxy.rs` 设置 WinINet/注册表代理并逐次回读校验；保存 `ProxySnapshot`（含 AutoConfigURL/AutoDetect 等）；启动时还原上次残留快照；`watchdog` 子进程在客户端异常退出后还原。
- **TUN 模式**：mihomo `tun:` 配置（IPv4 + IPv6 双栈地址、auto-route、auto-detect-interface），需要管理员权限（未提权时拒绝连接并提示）；`dnsguard.rs` 用 `netsh` 把在线适配器 DNS 指向 TUN 内非本机地址并回读 + `LookupHost` 验证，失败自动还原快照。
- **自启/托盘/单实例/剪贴板**：HKCU Run 自启；关闭到托盘；单实例互斥体 + 再次启动唤醒已有窗口；Win32 剪贴板读写；AppUserModelID 分组任务栏图标。
- **进程管理**：Job 对象、`CREATE_NO_WINDOW`、端口释放等待、TUN 适配器就绪等待、进程快照/存活检测。

### 3.9 UI（Slint）

- Slint 1.19 软件渲染（无 WebView/浏览器）；12 个 `.slint` 文件定义主题 token、控件、首页、节点、日志、设置、关于、出口地区选择器、输入对话框。
- 三套主题（浅色 / 浅色 2 / 深色）、中英文、字号三档；点阵地图由 Rust 在 `map.rs` 中按经纬度投影渲染（7px 点距），含 53 国国旗矢量绘制。
- 首页：状态圆环/计时/连接按钮、协议胶囊（6 种协议）、出口 IP/国家/延迟、地图卡、订阅胶囊与节点弹窗。
- 节点页：订阅/WARP 模式切换、搜索、筛选、排序、订阅源管理/导入/刷新、节点选择与固定、延迟测试。
- 设置页：主题/语言/字号、IP 协议、连接模式、WARP 协议、分流规则、DNS/端口/TUN/自启/自动连接/关闭到托盘、赛风地区、OpenVPN 出口地区/节点等；条件行联动与禁用态。
- 出口地区弹窗（`VpnPicker`）：国家列表（国旗/延迟/节点数）、展开全部中继（序号 + TCP/UDP 标签 + 延迟 + 速度 + 家宽/机房）、自动选择、刷新、按国家延迟测试进度与日志。

### 3.10 IPC

`crates/ipc` 实现命名管道传输：u32 LE 长度前缀 + JSON 帧；`Hello/Welcome` token 握手（token 走 `XEHN_RPC_TOKEN` 环境变量，不上命令行）；JSON-RPC 2.0 `invoke/notify`。目前用于隐藏的 `rpc-helper` 与 `watchdog` 子命令。

---

## 4. 功能状态

已实现：
- Slint 桌面界面（首页/节点/日志/设置/关于/弹窗/托盘/主题/中英文/字号）
- 统一出站层与 5 类出口驱动、事务切换/回滚/自愈、sidecar 监督
- WARP：WG / AWG / GOOL(WARP-in-WARP) / MASQUE H3 / MASQUE H2 / MASQUE in MASQUE；账号自动注册、端点扫描/缓存
- Psiphon 出口（WARP/订阅前置链式、地区列表、自动刷新）
- OpenVPN 出口（VPN Gate 官方 + 镜像池、固定/自动、双 API 分类、两阶段测速、滑动窗口健康、按国家测速）
- 订阅模式（解析 + 配置渲染 + 界面管理/导入/切换/刷新）
- 分流预设（含 bypass 分流 DNS）、Geo 校验与自动更新
- 系统代理/快照/watchdog、TUN 配置与管理员门禁、DNS guard、开机自启、托盘、单实例、剪贴板
- 命名管道 IPC（rpc-helper / watchdog）
- 日志页搜索/过滤/复制/导出/清空

已知缺口（相对旧 Go 客户端）：
- 关于页“检查更新/升级内核”按钮仅有界面，未接更新逻辑；无远程控制码/停用机制。
- 节点页“+”添加菜单（二维码/剪贴板/配置文件等）未接线，仅订阅管理弹窗支持 URL/本地文件导入。
- 无 TUN 残留 wintun 适配器清理（旧 Go 有 `fix-tun` / `reapOwnTunAdapters`）。
- 无完整 CLI 子命令与终端 TUI（仅隐藏 `rpc-helper` / `watchdog`）。
- 数据面仍依赖 Go 编写的 `mihomo.exe` 与 `psiphon.exe` sidecar；原生 Rust 协议栈仅在 `warp-poc` 验证，未接入产品。
- UDP OpenVPN 节点可经 WARP 握手，但当前镜像池 UDP 节点大多陈旧/不稳定，默认低优先级。

---

## 5. 构建与测试

环境（本机已配置）：
- `D:\soft\rust`：Rust 工具链，target `stable-x86_64-pc-windows-gnu`，不装 MSVC；
- `D:\soft\w64devkit`：MinGW-w64 GCC（编译 `ring` 等 -sys crate）；
- `.cargo/config.toml`：`linker = rust-lld` + `linker-flavor=ld.lld`；CC/AR/CXX 指向 w64devkit。

```powershell
cd D:\work\xhwarp\xehnext
$env:CARGO_INCREMENTAL = "0"   # 增量编译偶发挂死，统一关闭
cargo test --workspace -- --test-threads=1
cargo build --release          # 产物 target/release/xehn.exe
```

- 当前测试：49 项通过 + 3 项 ignored（`geo::tests::live_download_and_validate` 等联网实测），`cargo clippy --workspace --all-targets -- -D warnings` 通过。
- 界面截图：`tools/shot.ps1`（PrintWindow + 诊断环境变量，输出 PNG）。

---

## 6. 变更历史

完整细节见 [`docs/DEVELOPMENT-HISTORY.md`](docs/DEVELOPMENT-HISTORY.md)（保留 Phase 2–7 及第一轮～第十轮全部修复记录）。摘要：

- **Phase 2–7**：Slint 外壳、进程托管与统一出站层、订阅解析与 mihomo 配置（Go 金样一致）、Geo 校验、系统代理/watchdog/自启、设置持久化与界面绑定、WARP 配置生成与出口驱动。
- **第一～四轮（2026-12-17）**：WARP 速度栈修复（mips+bbr、QUIC REJECT-DROP）、端点扫描/自动注册、出口选择器；WARP 候选池对齐 Go 8.x SIN 子网、下载测速；出口互斥、OpenVPN 批量握手测速。
- **第五轮（2026-12-17 夜）**：GOOL 改为真 WARP-in-WARP、新增 `masque_h2`/`masque_mm`；修复协议切换扫描风暴；赛风数据面接通；VPN Gate 刷新代理优先 + 离线临时 WARP；全量节点展开与序号；UI 卡顿修复。
- **第六轮（2026-12-17 深夜）**：GOOL/MM 禁止出口；OpenVPN 出口数据面（WARP/订阅前置链式）；订阅模式接入引擎；刷新禁止直连；健康探测超时修正。
- **第七轮（2026-12-18 凌晨）**：地图 pin 图标修复；OpenVPN 真下载测速 + 速度记忆 + 慢节点轮换；ip-api + ipwho.is 双 API 家宽/机房校验；接入镜像滚动池调研。
- **第八轮（2026-12-18 凌晨）**：Geo 自动下载/定时更新；分流规则接入 WARP/Psiphon/OpenVPN；日志滚动方向修正；镜像池 1,110 节点/41 国；按国家测延迟；固定节点严格化。
- **第九轮（2026-12-18 凌晨）**：bypass 国内 DoH 直连修复；Geo 同步到工作目录；取消每国节点上限；临时前置目录并发修复；补齐 25 国国旗。
- **第十轮（2026-12-18 下午）**：OpenVPN 滑动窗口健康检测 + 带宽采样；两阶段测速与质量分层；握手门禁修复 5s 硬上限；嵌套 TCP MTU 1100；DNS 5 个 DoH 并发 + ARC 缓存；UDP OpenVPN 调研与低优先级支持；固定节点劣化提示。

---

## 7. 备注：第三方组件

- `core/mihomo.exe`：MetaCubeX mihomo（GPL-3.0），数据面内核，负责协议出站、规则、DNS、TUN。
- `core/psiphon.exe`：Psiphon 客户端（GPL-3.0），可选赛风出口。
- 许可证与声明见 `dist/THIRD_PARTY_NOTICES.md`、`dist/GPL-3.0.txt`。


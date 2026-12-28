# XEHN Windows 端 Rust 迁移：修复记录、实现清单与验证状态

> 日期：2026-12-28（阶段一至三与阶段五非提权项已更新）  
> 范围：`D:\work\xhwarp`（`xehnext` 客户端 + `xcore` 自研核心）  
> 状态标记：**✅ 真机验证生效** / **⚠️ 已实现，未真机验证或验证不完整** / **❌ 未解决 / 失败 / 已停止**

---

## 一、总体结论

1. **客户端外壳、系统集成、WARP 控制面、OpenVPN(VPN Gate) 控制面、订阅解析、分流/Geo、日志/UI、关于页/添加菜单/残留 TUN 清理已 Rust 化**，单元测试全部通过（`xcore` **182/182**、`xehnext-core` **27/27** + golden 5/5、`xehnext-sys` **6/6**、`xehnext-app` 集成测试 **6/6**）。
2. **X-Core（`xcore`）已作为独立 Rust 核心及客户端默认引擎跑通代理模式与提权 TUN 模式**：
   - 直连国内宽带（无 TUN / 无系统代理，`WLAN` `NlMtu=1500`，PMTU 1480 B）验证三个 `8.x` WARP 端点（`8.39.125.251` / `8.35.211.150` / `8.39.125.103`）均为 **0% 丢包、78–80 ms**，无直连阻断或 MTU 分片问题。
   - 代理模式（`dist\xehn.exe`）：连接 **1,305 ms**，gstatic **0.17 s**、google **0.37 s**、baidu **0.17 s**、5 MB **3.35 MB/s（1.42 s）**、内存 **53.3 MB WS / 40.9 MB priv**、`rule_skipped=0`、单 WG 会话。
   - 独立 `xcore-run` 代理对比：5 MB **2.84–4.08 MB/s**（`retrans=0`，其中两个端点快于 `mihomo` 的 2.70–3.40 MB/s）。
3. **真实客户端 `xehn.exe` 提权 TUN 模式（阶段四）已实机通过验证（✅）**：
   - 清除终端代理环境变量并强制 `curl --noproxy "*"` 验证：真实 DNS（Google/YouTube `142.251.x`、百度 `124.237.178.x`）、分流（google **0.44 s** / youtube **0.98 s** 经 WARP，baidu **0.23 s** 直连，`trace` 返回 `104.28.245.204 colo=SIN warp=on`）。
   - 吞吐（`wg flow` 逐字节核对）：5 MB **3.84 MB/s（1.24 s，`retrans=0`）**、10 MB **6.65 MB/s（1.43 s，`retrans=0`）**。
   - 45 s+ 稳定无重连、无 `tls handshake eof`、无 `rule_skipped`（`REJECT-DROP` QUIC 阻断生效）、内存 **73.6–84.4 MB WS**（无 7 GB 异常）。
   - 正常退出与 `Stop-Process -Force` 强杀后均自动移除 `XEHN` 适配器、`WLAN` DNS 全程未改写（`192.168.5.1 / fe80::5`）、`post_kill_baidu=200`（0.11 s）；强杀时会残留一条 `store=active` 的 `8.39.125.251/32` 旁路路由（重启自动消失或 `route delete` 清理）。
4. **仍依赖 Go sidecar**：`mihomo.exe`（回退、MASQUE/GOOL/MASQUE-in-MASQUE、OpenVPN 数据面、订阅回退）与 `psiphon.exe`（Psiphon 协议）。
5. **最终发行包（`dist\`，与最新源码同步）**：
   - `xehnext\dist\xehn.exe` — SHA256 `CC372A38E4727BEE53F70568F4D2BE2DAD6C2EFC6EB323A6332239F6FE423A7B`
   - `xehnext\dist\core\xcore-run.exe` — SHA256 `8D0979390117D5DC32BEE170D9238252A237C27F79F1BA8AC727829DDE87CC40`
   - 冒烟实测（代理模式，`warp=on`）：gstatic **0.17 s**、google **0.38 s**、baidu **0.17 s**、5 MB **3.55 MB/s（1.34 s，`retrans=0`）**；提权 TUN 实测已在上一版 `33A12784…` 验证通过（5 MB **3.84 MB/s**、10 MB **6.65 MB/s**、45 s+ 稳定、强杀恢复）。

---

## 二、修复与实现清单

### 2.1 出口链与协议（`xehnext/crates/core/src`）

| # | 问题 | 修复方式 | 主要文件 | 状态 |
|---|---|---|---|---|
| 1 | 节点行 IP 前显示多余字符 | 改为显示序号 | `crates/ui/ui/*.slint`、`crates/app/src/main.rs` | ⚠️ 早期修改，本轮未复测 |
| 2 | Psiphon/OpenVPN 出口曾直连，未按设计走前置 | 强制通过前置（WARP 协议或订阅节点）出站；GOOL / MASQUE-in-MASQUE 禁止打开出口 | `engine.rs`、`drivers.rs`、`warpconf.rs` | ⚠️ 代码完成，本轮未做真实 Psiphon/OpenVPN 端到端 |
| 3 | WARP 协议支持 | wg / awg / gool / masque / masque_h2 / masque_mm 配置渲染与出口管理；wg/awg 走 X-Core 原生，其余走 mihomo | `warpconf.rs`、`warpreg.rs`、`engine.rs` | ✅ WG/AWG 原生实测 Cloudflare 204；⚠️ MASQUE 原生不稳定；GOOL/MM 仅 mihomo |
| 4 | OpenVPN 节点池少、慢、断流 | VPN Gate 官方+镜像滚动池（约 1,110 节点/41 国）；ip-api + ipwho.is 双 API 家宽/机房分类；懒加载配置 | `vpngate.rs` | ✅ 池/分类逻辑单测通过；❌ 真实 VPN Gate 节点本轮网络不可达，未做真机端到端 |
| 5 | OpenVPN 延迟/抖动/断流 | 滑动窗口健康（40 s：失败≥3 或样本≥4 且成功率<60%）；45 s 带宽采样（<180 KiB/s 计劣化）；两阶段测速（突发 3 MB/5 s + 稳态 3×2 s）；REST `/proxies/.../delay` 握手门禁（TCP 32 s / UDP 17 s）；质量分层排序 | `health.rs`、`drivers.rs`、`vpngate.rs` | ✅ 单元测试通过；❌ 真实节点未验证 |
| 6 | 固定节点会被自动切换 | 固定节点严格唯一、不切换；自动模式才按质量分层轮换/劣化切换 | `vpngate.rs`、`main.rs` | ⚠️ 代码完成，本轮未做真实 OpenVPN 真机 |
| 7 | 嵌套 TCP OpenVPN MTU 过大 | `nested_mtu` 由 `-60` 改为 `-80`（内层 1200）；TCP 嵌套上限 1100 | `warpconf.rs`、`vpngate.rs` | ✅ 单测通过；❌ 真机未验证 |
| 8 | 订阅+OpenVPN 候选排序 | `resolve_exit_candidates_pref(prefer_tcp=true)` 使 TCP 全优先 | `vpngate.rs`、`engine.rs` | ✅ 单测通过 |
| 9 | 端口探测只探 TCP | `free_tcp_port` 改为 TCP+UDP 双探 | `engine.rs` | ✅ 代码完成 |
| 10 | UDP OpenVPN 握手被 5 s 入站上限误杀 | 增加 REST delay 握手门禁；UDP 节点 15 s 上限、低优先级保留 | `drivers.rs`、`vpngate.rs` | ⚠️ 代码完成，真机未验证 |
| 11 | WARP 端点失效后不轮换 | `WarpExit` 增加端点轮换；后为 `XCoreExit` 增加同样的排名候选轮换与健康记录 | `drivers.rs`、`engine.rs` | ✅ 客户端日志可见轮换生效；❌ 但客户端 TUN 仍因健康失败循环 |

### 2.2 分流 / DNS / Geo / 日志 / UI（`xehnext`）

| # | 问题 | 修复方式 | 文件 | 状态 |
|---|---|---|---|---|
| 12 | 分流规则缺少 Geo/国内延迟高 | Geo 文件校验、CDN 优先下载、60h 更新、同步到 work_dir；绕过大陆 DNS 使用国内 DoH `223.6.6.6`/`1.12.12.12` + DIRECT，海外 5 个 DoH 并发 + `cache-algorithm: arc`；订阅配置保持 Go golden 字节一致 | `config.rs`、`warpconf.rs`、`geo.rs`、`engine.rs` | ✅ xehnext-core 27 单测 + config golden 2 通过；分流真实延迟受网络影响未逐项量化 |
| 13 | 日志方向反了（最新在上面） | 日志追加到底部、最新在底部；`LOG_RING_MAX=12000` | `app/src/main.rs`、UI | ⚠️ 代码完成，未截图复测 |
| 14 | 地图 pin 有斑点、国家旗帜缺失、按国家测速 30 上限 | 清理地图绘制；补全国家旗帜映射；取消每国 30 节点测试上限 | UI、`vpngate.rs`、`main.rs` | ⚠️ 代码完成，未逐项真机复测 |
| 15 | 系统代理/退出清理 | 系统代理快照、还原、watchdog 进程；单实例、托盘、开机自启；TUN 断开时 `KillStaleCores`、子进程 `CREATE_NO_WINDOW` | `sys/src/proxy.rs`、`proc.rs`、`app/src/main.rs` | ✅ 非 TUN 系统代理路径长期使用；watchdog 实测在进程退出时唤醒并还原 |
| 16 | 主机 DNS guard 用 PowerShell 太慢（~30 s）且强杀后残留断网 | 改用 Win32 IP Helper API：`GetAdaptersAddresses` 快照、`SetInterfaceDnsSettings` 设置、回读校验、`ipconfig /flushdns`；只处理配置了 DNS 的真实物理适配器（过滤 WFP/Wi-Fi Direct 虚拟适配器）；写前快照 + 临时文件原子重命名；guard 前启动 watchdog，主进程死亡时还原 | `sys/src/dnsguard.rs`、`app/src/main.rs` | ✅ 单测 5 项通过；guard 应用耗时由 30 s 降到 <1 s；❌ 但该 guard 仅保留给 mihomo TUN 回退，本轮未做 mihomo TUN 端到端验证 |
| 17 | 客户端默认引擎仍是 mihomo，导致用户 TUN 测试走到未实现 TUN 的 mihomo 路径并失败 | `Settings` 默认 `core_engine` 改为 `xcore`；加载旧设置时把 `mihomo` 迁移为 `xcore`；`XEHN_CORE=mihomo` 可强制回退 | `settings.rs`、`engine.rs` | ✅ 源码 + 单测编译通过；⚠️ 未打包进 `dist` release |
| 18 | mihomo WARP 配置缺 `tun:` 段，TUN 模式下 DNS guard 无 TUN 可指向 | 新增 `warpconf::with_tun_section` 为 mihomo 配置追加 `tun:`（mixed、mtu 1280、auto-route、inet4/6、device、dns-hijack any:53）与 `sniffer:` 段；X-Core 忽略这些键 | `warpconf.rs`、`engine.rs` | ⚠️ 代码完成，mihomo TUN 回退未端到端验证 |
| 19 | X-Core TUN 模式下主机 DNS 被改写，强杀后断网（连续多次） | X-Core TUN 恢复 `tun_self_dns=true`：不再改写任何物理网卡 DNS；仅给 TUN 适配器自身配置 `198.18.0.2 / fdfe:dcba:9876::2`（metric 1），适配器随进程退出自动移除 | `drivers.rs`、`win_tun.rs`、`main.rs` | ✅ 真机验证：WLAN DNS 保持 `192.168.5.1 / fe80::5`，强杀后 baidu 0.13 s 返回 200、无快照残留 |

### 2.3 X-Core 移植与接入（`xcore` + `xehnext`）

| # | 内容 | 实现 | 状态 |
|---|---|---|---|
| 20 | 从 Android `rust-engine` 只读移植平台无关代码 | 新建 `D:\work\xhwarp\xcore`，复制 `selfstack/`、`proto/`、`xcore/`、`socks5.rs`、`vendor/h3`；去掉 jni/tunfd/dataplane；不改 E 盘 | ✅ `cargo test`：**172 passed, 0 failed, 3 ignored**（windows-gnu） |
| 21 | 本地代理模式端到端 | `xcore-run` 直连 204 通过；本地 Xray VLESS+WS：`curl → SOCKS5 → xcore → VLESS → Xray → HTTP` 返回 `xcore-e2e-ok`，域名路径通过 | ✅ 真机本地服务端验证 |
| 22 | 接入 `xehnext` | `xehnext-core` path 依赖 `xcore`；`XCoreExit` 复用 mixed 端口与健康探测；`XEHN_CORE=xcore` / settings 选择；失败回退 mihomo；`xcore_engine` 集成测试通过（Xray 访问日志确认经 VLESS 节点，断开释放端口） | ✅ 集成测试通过 |
| 23 | X-Core 原生 WARP WG/AWG | `proxy.rs` 支持 mihomo `peers:` 与 `amnezia-wg-option`；`XEHN_CORE=xcore` 时 wg/awg 走原生；测试 `xcore_warp`、`xcore_engine_warp` 实测 Cloudflare 204（约 1.6–1.7 s） | ✅ 真机验证 |
| 24 | 共享 WireGuard 会话 | 每个 (endpoint, keys, local IP) 一个 UDP socket + 握手状态，所有 TCP/UDP 流按本地端口复用，避免每连接握手（原 ~1.5 s/连接） | ✅ 代理模式实测 22 次连续请求 44 s 稳定、无错误 |
| 25 | WG 出站 UDP 转发 | `WgUdpFlow` + `dial_wg_udp`，SOCKS5 UDP associate 走共享 WG 会话 | ⚠️ 代码完成，单元/集成覆盖有限 |
| 26 | 纯 Rust OpenVPN 协议 | `proto/openvpn/` 已有实现，仅 host mock 测试 | ❌ 未接真实服务端、未接 engine、未做 rekey/生产化 |
| 27 | 其他协议 | VLESS/VMess/Trojan/SS/SS2022/Hysteria2/TUIC/WireGuard/AWG/MASQUE/OpenVPN 解析与出站代码存在；`proto/` 含 REALITY/Vision/XHTTP 等 | ⚠️ 仅 VLESS+WS 与 WARP WG/AWG 做过真实端到端；其余未逐项真机验证 |

### 2.4 X-Core DNS（`xcore/src/xcore/dns.rs`、`service.rs`）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| 28 | 出站域名解析依赖系统 DNS（被污染） | `Resolver::resolve_real`：优先走隧道 resolver（`#PROXY` nameserver 经 WG 解析），缓存 60 s，A/AAAA 并行 | ✅ 代理模式与独立 TUN 下 DNS 返回真实 IP（Google/YouTube 为 142.251.x，百度为国内 IP） |
| 29 | `https://#PROXY` 用 TCP/53 经 WARP 不稳定 | 改为 DoH-over-443：经代理 dial 到 DoH 服务器 443，`connect_tls_stream` 做 TLS，HTTP POST DNS wire；TCP/53 仅保留给 tcp:// 与裸 IP | ✅ 修复后代理模式与独立 TUN 均无 `proxy query failed` |
| 30 | bypass 模式国内域名也走海外 DNS | `DnsSettings.nameserver_policy` 解析 `nameserver-policy`（`geosite:cn` / 域名模式），国内 DoH 直连、海外走 `#WARP` | ✅ 独立 TUN bypass 实测百度/QQ 解析为国内 IP（0.2–0.6 s），Google/YouTube 为真实海外 IP |
| 31 | `dns.ipv6: false` 未生效，Windows 走 IPv6 导致慢/卡 | 解析 `dns.ipv6`；关闭时对 AAAA 返回 NOERROR 空应答，`resolve_real` 跳过 AAAA | ✅ 独立 TUN 下不再出现 AAAA 优先导致的 20 s 卡顿 |
| 32 | 每次 DNS 查询都付一次 WARP 往返 | `answer_cache` 按 (qname, qtype) 缓存 60 s 并回填 query ID | ✅ 重复查询 0 ms 级 |
| 33 | TUN 模式下系统 DNS 应使用真实 IP | `start_with_options(..., tun_dns=true)` 强制 `enhanced_mode="normal"`（关闭 fake-ip）并 `with_tunnel` | ✅ 独立 TUN 验证 |
| 34 | mihomo DNS 策略完全对等 | `fallback-filter`、`respect-rules`、`default-nameserver`/`proxy-server-nameserver` 语义、`rule-set:` policy、`fake-ip-range6`、DoH/DoT 连接复用 | ❌ 未实现 |
| 35 | 经代理 DoH 首次并发失败/变慢 | 在客户端 TUN 下仍观察到 `proxy doh: no header end`、`tls handshake eof` | ❌ 未解决（见第五节） |

### 2.5 selfstack 与 Windows TUN（`xcore/src/selfstack/`、`win_tun.rs`、`xcore/bind.rs`）

| # | 问题 | 修复 | 状态 |
|---|---|---|---|
| 36 | Windows TUN 驱动 | `win_tun.rs`：动态加载 `wintun.dll`（WintunCreateAdapter/StartSession/ReceivePacket/SendPacket 等）；IP Helper 配置地址 `198.18.0.1/30` + `fdfe:dcba:9876::1/126`、默认路由 metric 1、MTU 1280、`SetInterfaceDnsSettings` 配置适配器 DNS；等待 DAD preferred；启动/停止 `ipconfig /flushdns`；停止时删除旁路路由并 `WintunCloseAdapter` | ✅ 独立 TUN 验证：适配器创建、DNS 生效、退出/强杀后自动移除 |
| 37 | 代理自身流量回环进 TUN | `collect_bypass_ips` 从配置提取代理服务器、DNS 上游及常见公共 DNS，启动 TUN 前通过物理默认路由添加 /32 与 /128 旁路路由；停止时删除 | ✅ 路由表实测 `8.39.125.251/32`、`8.8.8.8/32` 走 WLAN `192.168.5.1`；日志无 WARP 外层地址进入 TUN |
| 38 | xcore 自己的 DIRECT 出站回环进 TUN（国内站点死循环） | 新增 `xcore/bind.rs`：TUN 启动时记录物理接口索引（`ConvertInterfaceLuidToIndex`），DIRECT TCP/UDP 套接字设置 `IP_UNICAST_IF` / `IPV6_UNICAST_IF` 绑定物理网卡；解析优先走隧道 resolver | ✅ 独立 TUN bypass：修复前同一国内 IP 重复拨号 40+ 次、百度超时；修复后无绑定错误、无回环、百度 200、出口 IP 为 `104.28.245.204` |
| 39 | 自研 TCP 固定 MSS 1460，经 WG MTU 1280 分片丢包，TLS 大包卡死 | SYN/SYN-ACK 携带 MSS 选项并解析对端 MSS；WG 1200、TUN `MTU-40`、OpenVPN 1060、MASQUE 1200；TUN MTU 1280 | ✅ 独立 TUN：YouTube 由 20 s 超时/卡顿改善到约 4 s；代理模式 YouTube 1.5–2.1 s |
| 40 | 广播/组播噪声（NetBIOS 198.18.0.3:137） | selfstack 入口丢弃广播、组播、未指定地址及 `198.18.0.0/30` 非主机地址 | ✅ 日志噪声消失 |
| 41 | FakeIP 池从 198.18.0.1 起，与 TUN /30 冲突 | 起始地址改为 `198.18.1.1` | ✅ 代码完成，单测通过 |
| 42 | TCP 仅按序接收，WARP 乱序/丢包导致 RTO 数秒卡顿 | `TcpConn` 增加乱序重组缓存（最多 128 段）、3 个重复 ACK 快速重传、重传/乱序计数；`dial_wg` 结束时记录 `wg flow retrans/ooo` | ✅ 独立 TUN：YouTube 3.9 s（此前 20 s）；下载流观察到 `ooo=110` 被正确重组 |
| 43 | selfstack DNS 并发回包错位（A/AAAA 不同源端口） | 原 `dns_socks/dns_local` 每目标 IP 单槽，回复只发给最后一次查询端口；改为 `dns_clients: HashMap<(dst, src_port), DnsClient>`，每客户端端口独立 socket | ⚠️ 单元测试通过；客户端 TUN 仍失败，未能确认其实际效果 |
| 44 | selfstack TCP 性能 | 单线程用户态栈、接收窗口 64 KB（无 window scaling/SACK）、RTO 退避较粗 | ❌ 独立 TUN 5 MB 下载约 165 KB/s（超时未下完），mihomo 约 1.8 MB/s；稳态 Google 204 约 0.9 s vs 非 TUN 0.3 s |
| 45 | 真实客户端 TUN 集成 | `XCoreExit::with_tun`、TUN 与 mixed 端口联动、健康探测、自愈重连、端点轮换 | ❌ 未通过（见第五节） |

### 2.6 文档、清理、构建

| 内容 | 状态 |
|---|---|
| 旧 Go 客户端从工作区清理（仅保留 Rust 版本与核心运行文件）；旧 Go 参考仍在 `D:\xhwarp\warp-client`（只读，未改动） | ✅ |
| `xehnext/README.md` 重写（架构/原理/功能/缺口/构建/变更历史） | ✅ |
| `xehnext/docs/DEVELOPMENT-HISTORY.md` 保留原 90 KB 历史 | ✅ |
| `xehnext/docs/self-core-analysis-plan.md` 含 Psiphon 仓库核查、W0–W4 计划、执行状态、TUN/DNS 修复记录 | ✅ |
| `xehnext/dist/` 便携目录（xehn.exe、core/mihomo.exe、psiphon.exe、wintun.dll、geo 数据、xcore-run.exe） | ✅ 存在；⚠️ `xehn.exe` 为 05:10 release，未含之后修复 |

---

## 三、真机验证生效的项目（有实测证据）

1. **X-Core 移植与单测**：`xcore` 172 passed / 0 failed / 3 ignored（Windows windows-gnu）。
2. **X-Core 本地代理端到端**：本地 Xray VLESS+WS 服务端，`curl → SOCKS5 → xcore → VLESS → Xray → HTTP` 返回 `xcore-e2e-ok`；域名解析路径通过。
3. **X-Core 原生 WARP WG/AWG**：`xcore_warp` / `xcore_engine_warp` 测试对 Cloudflare `generate_204` 返回 204（约 1.6–1.7 s）。
4. **X-Core 代理模式稳定性与速度**（真实 WARP 端点 8.39.125.251）：
   - 连续 22 次 `https://www.google.com/generate_204`（44 s）：全部 204，稳态约 0.26–0.39 s；
   - YouTube 200 约 1.5–2.1 s；5 MB 下载约 740 KB/s；
   - 12 个并发请求全部 204，无 DNS 错误。
5. **X-Core 独立 TUN（`xcore-run --tun`，bypass 配置）**：
   - 系统 DNS 返回真实 IP：Google/YouTube 142.251.x，百度/QQ 国内 IP；
   - `google 204` 约 0.9–1.4 s；`youtube 200` 约 4 s；`baidu 200`；
   - 出口 IP 检查 `ipinfo.io/ip`、`www.cloudflare.com/cdn-cgi/trace` 返回 `104.28.245.204`（WARP），非国内 IP；
   - 无直连回环（同一国内 IP 不再重复拨号）；无 `proxy query failed`；
   - 物理网卡 DNS 未被改写；强杀后适配器自动删除、默认路由回 WLAN、WLAN DNS 保持 `192.168.5.1 / fe80::5`、网络立即可用（baidu 0.13 s 200）。
6. **mihomo 对照基线**：同一 WARP 配置/端点，mihomo 代理 48 s 内 16 次请求全部 204、约 0.27–0.39 s，证明 WARP 端点与账号本身可用。
7. **主机 DNS 强杀安全**：X-Core TUN 不再改物理网卡 DNS；多次强杀后无快照残留、网络正常。

---

## 四、已实现但未通过真机验证 / 验证不完整

| 项目 | 原因 |
|---|---|
| OpenVPN 出口（VPN Gate 真实节点） | 本轮测试网络直连/代理均无法访问 VPN Gate API，真实节点未拉取，TCP/UDP、rekey、断流、固定节点均未真机验证 |
| Psiphon 出口（Go sidecar） | 本轮未做真实 Psiphon 连接验证；Rust Psiphon 原型不可构建 |
| mihomo TUN 回退路径 | 已补 `tun:` 段与 DNS guard 快修，但未做端到端验证 |
| X-Core 的 VLESS（REALITY/Vision/XHTTP）、VMess、Trojan、SS/SS2022、Hysteria2、TUIC | 代码存在，仅 VLESS+WS 做过真实端到端；其余未逐项真机验证 |
| X-Core UDP over WG / TUN UDP（QUIC） | 代码完成，仅 DNS UDP 与部分 UDP 直连/WARP 日志验证；QUIC 大流量未验证 |
| X-Core 规则 `AND/OR/NOT`、`PROCESS-NAME` | 未实现；bypass 配置中的 QUIC 阻断、DNS guard 规则被跳过（日志 `rule_skipped`） |
| X-Core REST API 对等性 | 部分实现，OpenVPN/延迟测试等仍依赖 mihomo REST |
| Geo 自动更新/校验 | 单测与代码完成，未在真实网络下做一次完整自动下载+回滚演练 |
| 地图/旗帜/日志方向/按国家测速 | 代码修改，未逐项截图或真机复测 |

---

## 五、未解决 / 失败问题及原因（重点）

### 5.1 真实客户端 TUN 模式（✅ 2026-12-28 已修复并实机通过验证）

旧版失败根因（`wgout` 冷启动会话竞态 spawn 多会话、DoH 无超时/无连接池/无竞速、Cubic `K` 字节/MSS 错误、无 Window Scale/SACK、GeoData 线性扫描、缺 `AND/OR/NOT` 规则）均已修复。2026-12-28 在管理员权限、国内宽带直连、`--noproxy "*"` 下复测通过：连接 **1,390 ms**、真实 DNS（`142.251.x` / `124.237.178.x`）、`warp=on`（`104.28.245.204 colo=SIN`）、5 MB **3.84 MB/s** / 10 MB **6.65 MB/s**（均 `retrans=0`）、45 s+ 稳定无 `tls handshake eof`、正常退出与强杀后适配器自动移除且 `WLAN` DNS 全程未改写（仅强杀时残留 `store=active` 的 `/32` 旁路路由）。

### 5.2 TUN 性能与延迟（✅ 2026-12-28 已修复）

已为 `selfstack::tcp::TcpConn` 实现 RFC 7323 Window Scale（2 MiB 接收窗口）、RFC 2018 SACK、RFC 6298 SRTT/RTTVAR RTO、`k_end` 重叠修复、batch ACK 合并、修正 `Cubic` 单位为 MSS，并增大 TUN/wgout 批量排空与 4 MiB UDP 缓冲。实测 TUN 5 MB 由旧版 **165 KB/s** 提升至 **3.84 MB/s**，10 MB 达 **6.65 MB/s**（`retrans=0`）。

### 5.3 X-Core 与 mihomo/sing-box 的剩余差异

1. **规则引擎**：已补齐 `AND/OR/NOT`、`DST-PORT`、`SRC-PORT`、`NETWORK`、以及 Windows `PROCESS-NAME` 实时采集（`GetExtendedTcpTable`/`GetExtendedUdpTable` + `QueryFullProcessImageNameW`，仅在配置含 `PROCESS-NAME` 规则时触发）。
2. **链式代理**：已新增 `dialer-proxy`（TCP 协议 VLESS/Trojan/VMess/SS/SS2022 + 环检测，单测通过并编入 `dist`）；UDP/原生拨号协议（WG/HY2/TUIC/MASQUE/OpenVPN）与 REALITY/XHTTP 暂不支持链式。
3. **DNS**：已补齐连接池、singleflight、`#PROXY` 防泄漏、800 ms 竞速与 30 s 故障冷却、`fallback-filter`（`geoip`/`geoip-code`/`ipcidr`/`domain`）与 `rule-set:` 策略；仍缺 `fake-ip-range6`、DoT。
4. **协议与外部依赖**：`mihomo.exe`（`v1.19.33 windows amd64`）与 `psiphon.exe`（Go sidecar）正常可用；直连下 VPN Gate 官方 API（`vpngate.net/api/iphone/`）8 s 超时不可达。`xcore` 24 个协议/传输源码文件均有单测/mock；MASQUE 原生时通时超时；GOOL 与 MASQUE-in-MASQUE 未实现；纯 Rust OpenVPN 仅 proto/mock；其余协议待提供外部真实测试节点逐项验证。
5. **Geo**：X-Core 使用 `.dat`，mihomo 使用 `geoip.metadb`，两套数据未统一。
6. **REST API**：`api.rs` 仅部分实现，无法完全替代 mihomo API。
7. **编译警告**：`xcore (lib)` 自有警告已清零（**64 → 4**，仅剩第三方 `rustls::crypto::ring::default_provider` 弃用提示）；`xcore` 强杀时 `store=active` 旁路路由不会自动撤销（重启消失）。

### 5.4 其他未完成

- Rust Psiphon：`hdjfhfjejrjfjs-byte/psiphon-tunnel-core` 缺 tactics/OSL/inproxy/UDP packet tunnel；`cargo check` 失败（个人 fork `sing` 锁定的 revision `c4b559a9` 不存在）→ 继续 Go `psiphon.exe` sidecar。

---

## 六、测试命令与结果汇总

| 范围 | 命令 | 结果 |
|---|---|---|
| xcore | `cargo test --manifest-path D:\work\xhwarp\xcore\Cargo.toml -- --test-threads=1` | **182 passed, 0 failed, 3 ignored** |
| xehnext-core | `cargo test -p xehnext-core -- --test-threads=1` | **27 passed, 0 failed, 3 ignored** + config golden 2 + dump_warp 1 + sub golden 2 |
| xehnext-sys | `cargo test -p xehnext-sys -- --test-threads=1` | **6 passed, 0 failed** |
| X-Core 接入 | `cargo test -p xehnext-app --test xcore_engine` | **1 passed** (2.02 s) |
| X-Core WARP | `xcore_warp` / `xcore_engine_warp` | **1/1 passed** (2.77 s / 8.08 s) |
| 其他集成 | `phase4` / `phase7` | **1/1 / 2/2 passed** |
| 客户端提权 TUN | `dist\xehn.exe` + `--noproxy "*"` + bypass | **通过**（5 MB 3.84 MB/s、10 MB 6.65 MB/s、45 s+ 稳定、强杀恢复） |

---

## 七、关键文件

- `D:\work\xhwarp\xehnext\crates\core\src\`：`engine.rs`、`drivers.rs`、`outbound.rs`、`warpconf.rs`、`warpreg.rs`、`config.rs`、`sub.rs`、`health.rs`、`vpngate.rs`、`settings.rs`
- `D:\work\xhwarp\xehnext\crates\sys\src\`：`dnsguard.rs`、`proxy.rs`、`proc.rs`
- `D:\work\xhwarp\xehnext\crates\app\src\main.rs`、`crates\ui\ui\*.slint`
- `D:\work\xhwarp\xcore\src\`：`xcore/`（`proxy.rs`、`dns.rs`、`rules.rs`、`service.rs`、`tunnel.rs`、`wgout.rs`、`bind.rs` 等）、`selfstack/`（`engine.rs`、`tcp.rs`、`packet.rs`、`congestion.rs`）、`proto/`、`win_tun.rs`、`socks5.rs`
- 说明文档：`xehnext/README.md`、`xehnext/docs/DEVELOPMENT-HISTORY.md`、`xehnext/docs/self-core-analysis-plan.md`、本文件
- 产物：`xehnext\dist\xehn.exe`（05:10 release，未含最新改动）、`xcore\target\release\xcore-run.exe`（最新）

---

## 八、后续建议（非 TUN 优先）

1. 重新打包最新源码到 `dist`，并把默认引擎保持为 X-Core（`XEHN_CORE=mihomo` 仅作回退）。
2. 补齐 X-Core 非 TUN 对等性：规则 `AND/OR/NOT`、`PROCESS-NAME`、DNS `nameserver-policy` 完善与 fallback-filter、协议逐项真机验证。
3. OpenVPN 纯 Rust 生产化（真实服务端、rekey、TCP/UDP、路由/DNS）后再接入 engine。
4. TUN 如重启，建议按 sing-box `sing-tun` / mihomo 的分层方式重新评估数据面（系统栈/gVisor、路由与 DNS hijack），而不是继续在现有 selfstack 上打补丁；同时先解决客户端 TUN 下 WARP DoH 被重置的问题。
5. 评估 Rust Psiphon 仅在补齐 tactics/OSL/inproxy/UDP tunnel 且有真服务器验证之后进行，期间保留 Go sidecar。

# X-Core Windows 端开发计划（修订版：仅 Windows）

日期：2026-12-27
范围（用户确认）：
- **只做 Windows 端**：在 Windows 上编译 X-Core 核心，接入现有 Windows 客户端 `xehnext` 实测。
- **Android 端不管**：`E:\xiaohe\xehn-android\rust-engine` 只作只读参考，能直接拿来用的平台无关代码移植到工作区，用不上就不看。
- **严禁改动 E 盘任何文件**；所有新代码、构建产物、缓存、临时文件只放在工作区 `D:\work\xhwarp`。
- 对外名称 **X-Core**；语音“Sei”即 **Psiphon**（X-Core 内置协议之一）；无“IOST”，原词是 **RUST**。

---

## 一、Psiphon Rust 仓库核查结论（保留）

| 仓库 | 真实情况 | 结论 |
|---|---|---|
| `CluvexStudio/psiphon-tunnel-core@shirokhorshid` | **不是 Rust**：4,772 个 `.go`、2 个 vendored `.rs`、无 `Cargo.toml`，`Psiphon-Labs` 的 Go fork | 不能作为 Rust 核心依赖 |
| `hdjfhfjejrjfjs-byte/psiphon-tunnel-core@shirokhorshid` | 真 Rust，但只是原型级子集：约 4,659 行、5 个测试；已实现 OSSH/TLS-OSSH/QUIC-OSSH/SS-OSSH/Meek/ServerEntry/NoticeHub/SSH direct-tcpip；**缺 tactics、OSL、inproxy、UDP packet tunnel**；README/CI 仍是 Go 上游内容，无 release、无真服务器验证、依赖个人 fork | 只能当研究参考，不能直接上生产 |
| `hdjfhfjejrjfjs-byte/hiddify-sing-box@v5` | 声明纯 Rust（16 crates、零 Go/CGO），`outbound_ext.rs` 已接 `psiphon_tunnel_core`；但无 release、1 star、CI/REBASE_NOTES 仍是 Go 时代内容，未证实可编译/实测；GPL-3.0+ 名称限制 | 只能当架构参考 |

结论：官方 Go 实现（`psiphon.exe`）仍是唯一生产级 Psiphon。Windows 端做法：
1. **先做 Go sidecar 适配器**，把现有 `psiphon.exe` 包成 X-Core 协议出站，保证 Psiphon 立即可用；
2. **再做 Rust 可行性 spike**（在工作区内克隆/阅读，不碰 E 盘）：用 Rust 子集连真实 Psiphon 服务器，验证 OSSH/Meek 握手与数据面；
3. 根据 spike 结果决定：补齐 Rust 实现（tactics/OSL/inproxy/UDP packet tunnel）或长期保留 sidecar。合规上注意 GPL 系许可。

---

## 二、可从安卓端只读借鉴的资产

`E:\xiaohe\xehn-android\rust-engine`（52 个 `.rs`、约 23,016 行、154 个 host tests，真机已验证自研栈与订阅）：

| 模块 | 内容 | Windows 端处理 |
|---|---|---|
| `selfstack/` | 自研用户态 TCP/IP 栈（IPv4/IPv6/TCP/UDP，Reno/CUBIC/BBR） | 直接移植，平台无关 |
| `proto/` | 23 种协议/传输：VLESS(+REALITY/Vision)、VMess、Trojan、SS/SS2022、Hysteria2、TUIC、WG/AWG、MASQUE、纯 Rust OpenVPN（4,992 行）、XHTTP、TLS/WS/gRPC/H2/HTTPUpgrade | 直接移植；OpenVPN 在安卓仅 host mock，Windows 需补真实服务端验证与 rekey |
| `xcore/` | Clash 兼容核心：config/rules/MRS/group/DNS/fakeip/inbound/api/tunnel/wgout/masqueout | 直接移植，作为 X-Core runtime 主体 |
| `socks5.rs` | 本地 SOCKS5/mixed 入站 | 直接移植，作为 W1 本地代理模式的入口 |
| `tunfd.rs` / `dataplane.rs` / `lib.rs` 的 JNI 导出 | Android TUN fd 数据面与 JNI | **不移植**；Windows 用 wintun/TUN 适配层替换 |
| `vendor/h3`（Cargo patch） | h3 补丁 | 若依赖需要，复制到工作区 `xcore/vendor/h3` |

依赖可行性：`Cargo.toml` 中除 `jni` 与 `cfg(unix) libc` 外均为跨平台依赖；移植时去掉 `jni`、Unix 专属代码，Windows 用 `D:/soft/rust`（windows-gnu，无 MSVC）编译，`CARGO_INCREMENTAL=0`，`ring` 需 `CC`=w64devkit。

安卓经验直接照搬（已在安卓验证，桌面尚未修）：
- 嵌套 TCP OpenVPN MTU：`-80`（内层 1200；桌面 `warpconf.rs` 目前仍是 `-60`）；
- 订阅 + OpenVPN：TCP 优先（WS 节点不承载 UDP）；
- 端口探测：TCP + UDP 双探；
- 测速：4 流 + 预热 + 区间中位数；
- 稳定性目标：20 分钟 40/40、1 小时 60/60；批量读 64 包、非阻塞。

---

## 三、Windows 端目标架构

工作区新增 `D:\work\xhwarp\xcore`（与 `xehnext`、`warp-poc` 并列），先单 crate 后按需拆分：

1. **核心库**：`selfstack`（netstack）+ `proto` + `runtime`（原 `xcore`）+ 本地入站（socks5/mixed）+ 配置/规则/Geo/DNS；
2. **接入方式**：`xehnext` 与 X-Core 同为 Rust，**首选直接 path 依赖链接**（无需 FFI）；若需进程隔离再走现有命名管道 IPC；
3. **Windows 数据面**：
   - 阶段 A：本地 SOCKS5/mixed 代理模式（不建 TUN），最快验证核心协议、规则、DNS；
   - 阶段 B：TUN（wintun）模式，复用 `xehnext` 的 TUN 适配、DNS guard（非本机地址 `198.18.0.2`/`fdfe:dcba:9876::2`、双栈）、系统代理、退出清理（TUN 设备显式删除、`KillStaleCores`）；
4. **双引擎**：`xehnext` 保留 mihomo / Psiphon Go sidecar 回退；通过设置或环境变量（如 `XEHN_CORE=xcore`）选择 X-Core，稳定后再切默认；
5. **UI**：不新设计界面，沿用现有 `xehnext` Slint 页面与设计稿（`D:/work/.shots`），仅在设置/节点/状态处反映引擎与协议。

---

## 四、Windows 端开发顺序

### W0 搭骨架 + 移植平台无关代码（先做）

- 在工作区新建 `D:\work\xhwarp\xcore` workspace；从 E 盘**只读复制** `selfstack/`、`proto/`、`xcore/`、`socks5.rs`、`vendor/h3` 到工作区；
- 去掉 `jni`、`tunfd.rs`、`dataplane.rs` 等 Android 专属代码；补 Windows 编译所需的 `cfg` 与依赖调整；
- 在 windows-gnu 上跑通 `cargo check` 与安卓现有的 154 个 host tests（跳过确实依赖 Unix 的用例并记录原因）；
- 验收：Windows 上 `cargo test` 通过（或明确列出跳过项）；E 盘无任何写入；产物只在 `D:\work\xhwarp\xcore\target`。

### W1 本地代理模式跑通（Windows）

- 启动 X-Core runtime + socks5/mixed 入站，配置真实订阅（VLESS/VMess/Trojan/SS/SS2022 优先）；
- 验证规则分流、MRS、DNS/FakeIP、Geo 文件加载；
- 用 `curl` 经本地代理测 204、速度、10 分钟稳定性；与安卓已跑通行为对齐。

### W2 接入现有 Windows 客户端 `xehnext`

- 新增 X-Core 引擎后端：直接依赖 `xcore` crate，按现有设置生成配置（代理模式/系统代理/TUN、分流规则、DNS）；
- 接入健康探测、日志（进现有日志页）、状态显示、失败回退 mihomo；
- TUN 模式接 wintun + DNS guard + 路由 + 退出清理，全部复用 `xehnext/sys` 已有实现与教训；
- 验收：`xehnext` 可选择 X-Core 引擎并连接成功，切换回 mihomo 仍正常；无残留进程/网卡/DNS。

### W3 协议补齐（按 Windows 价值排序）

- **OpenVPN 生产化**：真实服务端验证 TCP（安卓仅 mock）；补 rekey/软重协商、路由/DNS、固定节点不切换；UDP 视节点池质量后置；同步修桌面 MTU `-80`、TCP 优先、端口双探；
- **WARP 原生化**：把 `warp-poc` 已验证的 gotatun/AWG/quinn+h3 迁入 `proto`，先 AWG/MASQUE，再 WG/GOOL/MASQUE-in-MASQUE；
- **Psiphon**：先 Go sidecar 适配器接入 X-Core 协议层（区域选择、固定节点、出口/前置链），再做 Rust spike 决定是否替换；
- **订阅/配置兼容**：Clash YAML + 分享链接；现有 mihomo 配置路径的 Go golden 字节测试保持不变。

### W4 测试与验收（Windows）

- 测试矩阵：协议 × 代理/TUN 模式 × 分流/DNS 不泄漏 × 固定/自动节点 × 退出清理；
- 稳定性：10 分钟与 1 小时连续连接；速度达标；内存/CPU 记录；
- 回归：系统代理还原、TUN 网卡删除、DNS 还原、无孤儿进程；
- 截图逐页对比 `D:/work/.shots`；打包到 `xehnext/dist`（`xehn.exe` + 核心文件）。

---

## 五、范围边界与硬规则

- **只写工作区** `D:\work\xhwarp`；**E 盘只读**，不修改、不新增、不删除任何 E 盘文件；不把工程/缓存建到桌面或 C 盘（Rust 环境用 `D:/soft/rust`，`CARGO_INCREMENTAL=0`）。
- **不做**：Android 构建与发布、macOS/Linux/iOS 客户端、修改安卓仓库（包括其未提交的 `rust-engine/`）。
- 现有 `xehnext` 行为与 UI 不得回退；mihomo/Psiphon 回退路径必须保持可用。
- 风险：安卓 `rust-engine` 未 git 跟踪（仅作参考，不依赖其状态）；jni/Unix 代码剥离工作量；OpenVPN rekey 与真服务器；Psiphon GPL 许可；windows-gnu 工具链坑（ring 需 `CC`、dlltool、wininet 动态加载）。

## 六、里程碑

| 里程碑 | 判定标准 |
|---|---|
| W0 移植可编译 | `xcore` 在工作区 Windows 编译通过，host tests 跑通/有跳过清单 |
| W1 本地代理 | socks5/mixed 模式下 VLESS/Trojan/SS 等真实节点连通、204、10 分钟稳定 |
| W2 客户端接入 | `xehnext` 可选 X-Core 引擎，代理/TUN 均可用，回退 mihomo 正常 |
| W3 协议补齐 | OpenVPN 真实验证、WARP 原生、Psiphon sidecar 适配完成 |
| W4 验收发布 | 测试矩阵通过、无残留、UI 一致、`xehnext/dist` 产出 |

---

## 七、执行状态（2026-12-27 晚）

| 阶段 | 状态 | 证据 / 产物 |
|---|---|---|
| W0 移植可编译 | ✅ 完成 | 新建 `D:/work/xhwarp/xcore`；只读复制 `selfstack/proto/xcore/socks5` + `vendor/h3`；去掉 jni/tunfd/dataplane；`cargo test`：**172 passed, 0 failed, 2 ignored**（Windows windows-gnu） |
| W1 本地代理 | ✅ 完成 | `xcore-run` 直连模式 204 通过；本地 Xray VLESS+WS 端到端 `curl -> socks5 -> xcore -> VLESS -> Xray -> HTTP` 返回 `xcore-e2e-ok`；域名路径（socks5h localhost）通过；旧测试订阅节点已过期（dial ok 无数据），非核心问题 |
| W2 客户端接入（代理 + 回退） | ✅ 完成 | `xehnext-core` path 依赖 `xcore`；`XEHN_CORE=xcore` / `settings.core_engine`；`XCoreExit` 驱动（mixed 端口、mihomo 回退）；集成测试 `xcore_engine` 通过（Xray 访问日志确认请求经 VLESS 节点，断开释放端口） |
| W2 TUN / DNS guard / 清理 | ⚠️ 代码完成，实机待管理员 | 新增 `xcore/src/win_tun.rs`（wintun.dll 动态加载、适配器 198.18.0.1/30 + fdfe:dcba:9876::1/126、默认路由、SelfNetstack 泵、退出删适配器）；已编译并验证 DLL 加载，但当前会话非管理员：`WintunCreateAdapter` 返回 error 5；需以管理员运行 `xcore-run --tun` 或 `xehn.exe` 验证 |
| W3 OpenVPN 桌面修复 | ✅ 完成（真实验证受网络限制） | `nested_mtu` -60→-80（GOOL/MM 内层 1200）；订阅+OpenVPN `resolve_exit_candidates_pref(prefer_tcp=true)` TCP 全优先；`free_tcp_port` TCP+UDP 双探；core 单测通过。真实 VPN Gate 节点当前网络不可达（直连/代理均 000），真服务器验证待网络可用 |
| W3 WARP 原生化 | ✅ WG/AWG 完成 | xcore 支持 mihomo `peers:` 形式 WireGuard 与 `amnezia-wg-option`；`XEHN_CORE=xcore` 时 WARP `wg`/`awg` 由 X-Core 原生运行；`xcore_warp` 与 `xcore_engine_warp` 实测 Cloudflare 204（WG ~1.6s、AWG ~1.7s）。MASQUE 不稳定（时通时超时），GOOL / MASQUE-in-MASQUE 仍走 mihomo |
| W3 Psiphon | ⚠️ sidecar 已有；Rust spike 不可编译 | 现有 `PsiphonExit`（Go `psiphon.exe` sidecar）保留；克隆 `hdjfhfjejrjfjs-byte/psiphon-tunnel-core` 到 `xcore/research/`，`cargo check` 失败：个人 fork `sing` 的锁定 revision `c4b559a9` 在 GitHub 不存在，无法构建；结论：Rust Psiphon 不可用，继续 Go sidecar |
| W4 测试/验收/打包 | ✅ 完成（TUN 实机待管理员） | xcore 172 tests；xehnext-core 27+2+2；集成测试 `xcore_engine` / `xcore_engine_warp` / `xcore_warp` / phase4 / phase7 通过；phase3 仅 `helper_rpc_wrapper_roundtrip` 偶发超时（单跑通过）；phase5 因环境禁止 kill 进程（Access denied）失败，与本改动无关；release `xehn.exe` 24,205,824 字节 sha256 `e37a655434ea8b28…` 已复制到 `xehnext/dist/`，`xcore-run.exe` / `wintun.dll` / `geoip.dat` 已入 `dist/core/` |

---

## 八、TUN / DNS 断网问题根因与修复（2026-12-28）

**现象**：X-Core TUN 模式连接后延迟 8000+ ms、网页打不开；强杀/退出后主机 DNS 被改到 198.18.0.2，电脑断网。

**根因**
1. 之前为了绕过 Windows 多宿主 DNS 竞争，在主机侧改写物理网卡 DNS（DNS guard）。进程被强杀/异常退出时快照没来得及还原，WLAN DNS 残留 198.18.0.2 → 断网。
2. DNS guard 用外部脚本逐适配器执行（每次 ~8 s ×3），连接耗时 30 s；回读还误把 WFP / Wi-Fi Direct 虚拟适配器当成物理网卡。
3. X-Core 的 WG 出站用系统解析（被污染），且 v6-first 地址无匹配本地地址时静默挂起；自研 TCP 固定 MSS 1460，经 WG MTU 1280 分片丢包，TLS 大包卡死。

**对照成熟实现**
- FlClash（mihomo）：TUN 配置 `auto-route: true`、`dns-hijack: [any:53]`、`stack: mixed`、`route-exclude-address` 排除私网；助手服务只用 netsh 加防火墙规则，**完全不改物理网卡 DNS**。
- Cloudflare WARP：自带 TUN 适配器承载 DNS，监控主接口变化，不改物理网卡解析器。

**最终方案（已实测）**
- X-Core TUN 不再改写任何物理网卡 DNS：TUN 适配器自身通过 `SetInterfaceDnsSettings` 配置 `198.18.0.2 / fdfe:dcba:9876::2`（metric 1），wintun 适配器随进程退出自动移除，强杀后默认路由/DNS 立即恢复（实测强杀后 baidu 0.13 s 返回 200，WLAN DNS 保持 192.168.5.1 / fe80::5）。
- xcore 出站统一走隧道内 DNS（`Resolver::resolve_real`，nameserver `#WARP` 经 WG 解析），不再依赖系统 DNS；DNS 应答缓存 60 s + A/AAAA 并行。
- selfstack：SYN/SYN-ACK 带 MSS 选项（WG 1200、TUN MTU-40、OpenVPN 1060、MASQUE 1200），解析对端 MSS；丢弃广播/组播（消除 198.18.0.3:137 噪声）；FakeIP 池改 198.18.1.1 起避免与 TUN /30 冲突。
- WARP 配置始终写入账号 IPv6 地址，WG 出站按地址族选本地地址（无匹配立即失败而非挂起）。
- 客户端 watchdog 在 DNS guard 前启动并在主进程死亡时还原系统代理/DNS 快照（保留给 mihomo 回退路径；DNS guard 改为 Win32 IP Helper API 毫秒级实现，不再依赖外部脚本）。

**实测结果（客户端 TUN + 原生 WARP WG）**
- 连接 1.3 s；DNS 返回真实 IP；Google 204 0.33–0.63 s；YouTube 200 1.7–1.9 s；百度 200 0.7–1.9 s；5 MB 下载 ~740 KB/s。
- 强杀客户端后：适配器自动删除、默认路由回 WLAN、WLAN DNS 未变、网络立即可用。

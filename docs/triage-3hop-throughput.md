# OpenVPN / 赛风出口掉到几兆：归因与整改方案

> 排查日期：2026-12-03
> 对象：XEHN 桌面版（`D:\work\xhwarp\warp-client`，便携包核心 `core\mihomo.exe` 2026-10-22）
> 症状：基础协议 WARP(WireGuard) 下，OpenVPN 出口从 ~200 Mbps 掉到几兆；赛风出口新加坡从 30–40 Mbps 掉到几兆。WARP 直连出口未见明显恶化。

---

## 0. 结论先行

**不是"带宽没了"，也不是 mihomo 的配置写错了；是"三层用户态 TCP 叠在一条小窗口的 gVisor 栈上"，再被我们的选路/测速口径放大。**

分工大致是：

| 层次 | 占比 | 说明 |
|---|---|---|
| **核心传输栈（mihomo 侧，改配置改不动）** | **主因** | WARP 出站是 wireguard-go 的 `tun/netstack`（gVisor 用户态 TCP/IP）。它的接收窗口是自适应的（`TCPModerateReceiveBufferOption`），本轮拷得少就不涨窗口，于是长肥管道被钉在几十 KB：吞吐 ≈ 窗口 / RTT。叠加两层后 RTT 200–400 ms，正好是"几兆"。 |
| **我们的设计（放大）** | 次因 | ① OpenVPN/赛风都把整条链再套一层用户态 TCP，压在同一个小窗口出站上；② 基础端点按 ping 选，不按"能否承载 TCP 载荷"选；③ 中继测速是单流 256 KiB 冷启动样本，系统性低估，还缓存 6 小时；④ 赛风被"本地 SOCKS 上游"钉死成 TCP-over-TCP（QUIC 隧道走不了 SOCKS5 上游）。 |
| 环境 | 第三 | VPN Gate 志愿者中继本身拥塞、WARP 免费档 colo 波动、赛风服务器调度。 |

一句话：**同样的症状 77caad3 时在 MASQUE 基础上已经出现过并被 BBR+gVisor 治好了（`wgconf.go:671-679` 的注释就是那次结论）；换成 WARP(WireGuard) 基础协议后，那一层没有等价旋钮，所以现在又在 OpenVPN/赛风上复发了。**

---

## 1. 现在的数据面到底长什么样

### 1.1 三条链路的层数

```
WARP 直出      curl ─► mixed-port ─► [wireguard 出站: gVisor netstack] ─► CF 边缘 ─► 目标
                                     └ 1 层用户态 TCP

OpenVPN 出口   curl ─► mixed-port ─► [openvpn 出站: 自带用户态 tun] ─► 拨号经 dialer-proxy
                                     └► [wireguard 出站: gVisor netstack] ─► CF ─► VPN Gate 中继 ─► 目标
                                     └ 2 层用户态 TCP，RTT 相加

赛风出口       curl ─► mixed-port ─► [socks5 出站 → psiphon.exe] ─► Psiphon OSSH(TCP)
                                     └► 拨号经 UpstreamProxyUrl = socks5://127.0.0.1:mixed+1
                                        └► [wireguard 出站: gVisor netstack] ─► CF ─► Psiphon 服务器 ─► 目标
                                     └ 3 层 TCP（客户端 TCP + OSSH TCP + gVisor TCP）
```

关键代码：

| 位置 | 内容 |
|---|---|
| `client.go:545-572` | OpenVPN 出口渲染：`base = mihomoProxy(wireguard)`，`exit = mihomoOpenVPNProxy(profile, nestedMTU(opts.mtu))` + `dialer-proxy=base` |
| `wgconf.go:310-372` | `mihomoOpenVPNProxy`：`udp: true` + `handshake-timeout: 30`，`mtu` 只在 UDP 中继且 profile 没写时被 cap |
| `wgconf.go:292-299` | 赛风出口 = `type: socks5` 指到 `127.0.0.1:psPort`（**注意：没有 `udp: true`**） |
| `client.go:616-621` | 额外开 `socks-port: mixedPort+1`，专供 Psiphon 自己的拨号 |
| `client.go:647-663` | 防环：`IN-TYPE,SOCKS → WARP 组`、`PROCESS-NAME,psiphon.exe → WARP 组`，其余 `MATCH → PSIPHON 组` |
| `psiphon.go:178-203` | Psiphon 配置：`UpstreamProxyUrl=socks5://…`、`EgressRegion`、TCP-only 的 `LimitTunnelProtocols` 兜底 |

### 1.2 核心侧事实（已在本机打包核心上验证）

对 `dist\XEHN\core\mihomo.exe` 做符号扫描：

```
HIT  TCPModerateReceiveBufferOption      ← wireguard-go tun/netstack（gVisor）的自适应接收窗口
HIT  openvpn                             ← 原生 openvpn 出站
miss wireguard/tun/netstack (包路径字符串被裁剪，但上面的符号在)
```

而 `wgconf.go:643-714` 里：

- **`wireguard` 出站只渲染** `private-key / ip / peers / mtu? / udp / remote-dns-resolve / dns`；
- **只有 `masque` 出站**能渲染 `congestion-controller`（bbr）和 `ip-stack: gvisor`。

也就是说：**基础协议一旦是 WARP(WireGuard)，mihomo 不给我们任何窗口/拥塞控制旋钮**；gVisor 的自适应窗口就是全部。这与 `wgconf.go:671-679` 那段注释完全一致：*"one lost datagram then costs both the outer window and the inner TCP retransmit, which is what pinned a VPN Gate exit to a few Mbps here. BBR rides out loss instead."*

### 1.3 数量级对得上

吞吐 ≈ 窗口 / RTT：

| 场景 | 叠加 RTT | 有效窗口 | 预期单流 |
|---|---|---|---|
| WARP 直出 | ~200 ms | 几十–百 KB | 5–30 Mbps |
| OpenVPN 出口 | ~250–350 ms | 同量级，且更易被丢包打断 | **2–8 Mbps** |
| 赛风 SG | ~300–450 ms | 同上 + TCP-over-TCP 双倍退避 | **1–5 Mbps** |

同时"多线程下载加起来明显更快"是这一机制的指纹：窗口是**每流**的，流数一多总吞吐就上去。

### 1.4 几处确定存在的"账算错"

**（a）OpenVPN UDP 中继的 MTU 少扣了 OpenVPN 自己的封装**

`wgconf.go:600-608`：`nestedMTU(0) = 1280 - 60 = 1220`，60 只算了外层 WARP 的 UDP/IP 头。OpenVPN 自身每包还有 opcode + session-id + packet-id + AEAD tag，约 32–48 B。于是：

```
1220(数据) + 41(OpenVPN) + 28(内层 UDP/IP) = 1289
```

- 基础出站 `mtu` 渲染为 1408（`opts.mtu==0` 时不写该字段，用核心默认值）→ 1289 < 1408，**侥幸不分片**；
- 基础是 MASQUE（内层 1280）或以后把 MTU 写回 1280 → **每个满包都分片**，任一碎片丢失整包重传 → 直接塌到几兆。

`wgconf.go:304-309` 的注释自己写的是 "into a 1280-ish base tunnel"，跟实际渲染出来的 base（无 `mtu`）并不一致 —— 这是个会咬人的隐患，不是当前必然生效的 bug。

**（b）中继测速是"单流 256 KiB 冷启动"，而且结果缓存 6 小时**

- `connect.go:90-98`：`openvpnSpeedProbeBytes = 256 KiB`、`openvpnMinBps = 150 KB/s`、`openvpnSpeedRetries = 2`；
- `client.go:1268`：`probeThroughput` 单流 `bytes/elapsed`，样本落在 TCP 慢启动里；
- `vpngate.go:105-108 / 1570`：`MeasuredBps` 既用于排序，也用于"上一个好中继"的晋升判断 —— 低估一个健康中继，它就会被排到后面并长期不被选中。

在 300 ms RTT 的链路上，256 KiB 单流测出 40–120 KB/s 是常态，即使这条链路上限有 30 Mbps。**测速口径本身在制造"所有中继都很慢"的假象。**

**（c）赛风被结构性地钉在 TCP-over-TCP 上**

- `psiphon.go:149-158` 的 `psiphonV1Protocols` 只有 8 个 OSSH/TCP 协议，QUIC/UDP 被显式排除；
- 但 `PSIPHON_ISSUE_LANES_AND_PLAN.md:82`（B4）已经证明 tactics 会覆盖 `LimitTunnelProtocols`，所以"我们限制成 TCP"既不是保证，也不是唯一原因；
- **真正的硬约束**：underlay 是 `UpstreamProxyUrl = socks5://…`。SOCKS5 只能承载 TCP CONNECT，Psiphon 的 QUIC/WebRTC 类隧道**根本无法**走这条上游。选 SOCKS 上游 = 只能 TCP 隧道 = TCP-over-TCP。这是设计选型带来的上限，不是核心问题。

**（d）赛风出口把客户端 UDP 全丢了**

`mihomoSocksProxy` 没有 `udp: true`（`wgconf.go:292-299`），所以赛风出口下客户端所有 UDP 被 mihomo 直接丢弃：浏览器 QUIC 回落 TCP（慢一截），视频通话/游戏直接不可用。不是这次掉速的主因，但是同一处要一起改的缺陷。

---

## 2. 先做这 5 个判别实验（不改代码，10–15 分钟）

每一步只回答一个问题，答完就能定位到底是谁的问题。

### A. 并发判别（最关键，决定是"栈"还是"线路"）

同一出口、同一 URL，单流 vs 4 并发：

```powershell
# 单流
curl.exe -s -o NUL --max-time 20 -w "single_KBps=%{speed_download}`n" `
  -x http://127.0.0.1:7890 "https://speed.cloudflare.com/__down?bytes=104857600"

# 4 并发（PowerShell 5.1：起 4 个进程，不要用 -Parallel）
1..4 | ForEach-Object {
  Start-Process -NoNewWindow curl.exe -ArgumentList @('-s','-o','NUL','--max-time','20',
    '-w','%{speed_download}`n','-x','http://127.0.0.1:7890',
    'https://speed.cloudflare.com/__down?bytes=104857600')
}
```

- **4 流总和 ≫ 单流（≥3×）** → 窗口/RTT 上限，**核心栈 + 我们的叠加设计**，继续 B/C。
- **4 流总和 ≈ 单流** → 线路上限或中继本身就只有这么宽，走 D。

### B. OpenVPN：TCP 中继 vs UDP 中继 vs 改 MTU

- 同一地区，各挑一个 `proto: tcp` 和一个 `proto: udp` 的中继，比较 A 的结果；
- UDP 中继把 `mtu` 试 `1160`（手工改 `core\config.yaml` 里 openvpn 出站的 `mtu:` 字段，重启核心）；
- UDP 明显差于 TCP，或 1160 好于 1220 → 命中 §1.4(a)。

### C. 换基础协议（最可能一招见效）

基础协议从 `wg` 换成 `masque`（MASQUE-H3），**同一中继、同一地区**再跑一次 A。
预期：MASQUE 出站能带 BBR + 完整 gVisor 栈，VPN Gate 出口应该从几兆回到几十兆 —— 这就是 77caad3 修好时的同一手法。

### D. 中继真实上限（把责任切出去）

用官方 `openvpn.exe` 直连同一个 VPN Gate 中继（不经 WARP），跑一次 A。

- 官方也只有几兆 → 中继/线路问题，换地区或换中继池；
- 官方 50 Mbps+ → 问题在"我们把这条链路套进了两层用户态 TCP"，即设计。

### E. 赛风：协议与地区

- 看 `psiphon-data` 下的通知/日志，确认实际建立的隧道协议（`OSSH` vs `QUIC-OSSH`）与服务器地区；
- `EgressRegion` 从 `SG` 改成 automatic 复测一次；
- 若 automatic 明显更快 → 是我们钉死了拥塞地区，不是链路问题。

---

## 3. 整改方案

### P0 —— 立刻做，预期收益最大

**P0-1｜OpenVPN / 赛风出口默认用 MASQUE 承载，而不是 WARP(WireGuard)**

理由：只有 `masque` 出站能渲染 `congestion-controller: bbr` + `ip-stack: gvisor`（`wgconf.go:643-685`），这正是 77caad3 治好"VPN Gate 几兆"的手段。`wireguard` 出站没有任何窗口/拥塞旋钮。

- 落点：`connect.go` 的 `runConnectOpenVPN` / `runConnectPsiphon` 入口，在 `opts.proto` 为 `wg/awg` 且用户未显式固定时，把承载协议兜底为 `masque`；
- 或者更保守：GUI 里只给这两个出口开放 `masque`/`masque-h2` 作为基础协议，其它置灰并说明原因；
- 验收：同一中继整链单流 ≥ 25 Mbps、4 流 ≥ 80 Mbps。

**P0-2｜修 OpenVPN 的嵌套 MTU 账**

```go
// wgconf.go:603 现状
func nestedMTU(mtu int) int { if mtu == 0 { mtu = tunnelMTU }; return mtu - nestedOverhead } // 1280-60

// 应为：分别算 base MTU 与 OpenVPN over UDP 的封装
// baseMTU = opts.mtu(若>0) else 1408(wireguard 默认) / 1280(masque)
// ovpnMTU = baseMTU - 28(外层 WARP UDP/IP) - 28(内层 UDP/IP) - 48(OpenVPN AEAD/opcode/pktid) - 16(余量)
//         → base 1408 → 1288 ; base 1280 → 1160
```

- 同时给 base 出站**显式写 `mtu`**（1408 / 1280），别再依赖核心默认值 —— 两边的账必须能算；
- 只在 `proto: udp` 时 cap，`proto: tcp` 保持核心默认 1500（外层栈会自己分段，见 `wgconf.go:304-309` 的注释，这条判断是对的）；
- 落点：`wgconf.go:600-608`、`client.go:570`；测试 `openvpn_test.go:111-133`。

**P0-3｜测速口径改成"整链、多流、稳态"，并停止用短样本否决节点**

> **2026-12-10 更新：口径部分已在 1.1.65 完成，门槛部分刻意没动。**
>
> 已完成：`throughputAttemptOnce` / `probeDownloadFrom` 不再用 `bytes/elapsed`，
> 全部走 `sampleSteady`（丢 warmup / 固定段 / 中位数）。连接期 600ms + 1200ms，
> 节点池 200ms + 150ms。门禁与测速拆开（`connectGateBytes = 64 KiB`）。
> 实测 285 → 1221 KB/s（参照 1671），确定性单测 89 → 317 Mbps。
> 代价是每次连接多约 1.8s，`throughput_caliber_test.go` 钉住了上限。
>
> **没做，也不该盲做**：`openvpnMinBps` 150 → 400 KB/s。这个 150 是在"读数被慢启动
> 低估"的前提下定的，现在读数是真值，同一个 150 的含义已经变了。提到 400
> （3.2 Mbps）会误杀大量真实的家宽中继（实测多集中在 1–3 Mbps）。要改得先有一批
> 稳态读数做分布，否则就是拿一个估计换另一个估计。`openvpnSpeedRetries` 同理。
>
> 顺带解决：`MeasuredBps` 变准之后，`vpnGateSpeedTier` 的分档和
> `vpngate.go:1785` 的"last good 不提升低速节点"自动变准，不需要单独改。

- 复用已有的稳态口径 `speedsample.go` 的 `collectSegments`（1 s 预热 / 1 s 分段 / 6 s 窗口 / 4 并发取中位段），不要再用 `bytes/elapsed` 的单流冷启动值；
- `openvpnMinBps` 150 KB/s → 400 KB/s；`openvpnSpeedRetries` 2 → 3；
- `vpngate-speeds.json` 的 TTL 从"6 h 起算"降为"只作排序先验、连接时现场复测一次"，且**不允许**用低于门槛的历史值把中继降级（`vpngate.go:1570` 现在会这么做）；
- 落点：`connect.go:81-109`、`client.go:1263-1285`、`vpngate.go:105-108 / 1564-1580`。

### P1 —— 结构性改善

**P1-1｜把"单流/多流两个数字"打进诊断**
连接成功后同时采「单流 6 s」和「4 流 6 s」，两行写进 `state.json` 与日志。以后任何"慢了"的反馈，第一眼看这两个数就知道是栈还是线路 —— 这也是本次排查最缺的证据。

**P1-2｜基础端点排序改用"能承载 TCP 载荷的吞吐"**
OpenVPN / 赛风模式下强制 `endpointRank = rankSpeed`（`tuning.go:13-33`），并且扫描阶段的速度样本改成"经该端点跑一段 TCP 下载"而不是裸 UDP 探测。`baseprobe.go` 已有 `probeBaseEndpoint` 的骨架，只做连通性，扩展到吞吐即可。

**P1-3｜赛风 underlay 从"本地 SOCKS 上游"换成 TUN 承载**
现在的 `UpstreamProxyUrl = socks5://127.0.0.1:mixed+1` 决定了只能用 TCP 隧道。改成：Psiphon 进程流量由 TUN + `PROCESS-NAME,psiphon.exe → WARP` 规则接管，Psiphon 拿到的上游就是"直连"，它就能用 QUIC-OSSH / WebRTC 类隧道，同时少一层 TCP。

- 短期过渡：给 `mihomoSocksProxy` 补 `udp: true`（`wgconf.go:292-299`），至少别把客户端 UDP 静默丢掉。

**P1-4｜出口速度在首页标清口径**
首页吞吐图现在容易被读成"出口链路速度"。加一个标签区分「本机网卡」与「整链实测」，并把 P1-1 的整链数字显示在同一行。

### P2 —— 要么改核心，要么认

**P2-1｜如果必须保留 WARP(WireGuard) 承载**
唯一能动的就是核心本身：wireguard-go netstack 的 `TCPModerateReceiveBufferOption` 是正反馈（本轮拷得少就不涨窗口），Android 端那次就是关掉自适应、固定 4/8 MiB 窗口才从几兆回到 ~80 Mbps。桌面端要做到同样效果只能：
①维护一个打过补丁的 `core\mihomo.exe`（`pack.ps1` 已支持核心分离，改动成本可控）；
②或者放弃这条路，用 MASQUE 承载（P0-1）。

**P2-2｜出口统一 TUN 化**
`wintun` 已经在包里（TUN 模式已支持）。把"本地 SOCKS 上游 + 再套一层"整体换成"系统层路由"，能从根上少一层用户态 TCP —— 这是把这类问题一次性消掉的方向。

---

## 4. 验收指标

| 项 | 现状 | 目标 |
|---|---|---|
| OpenVPN 出口整链单流（同一中继） | ~3–8 Mbps | ≥ 25 Mbps |
| OpenVPN 出口整链 4 流 | 未测 | ≥ 80 Mbps |
| 赛风 SG 整链单流 | ~2–5 Mbps | ≥ 20 Mbps（回到历史水平） |
| 连接时因"速度过慢"轮换的次数 | 经常 2 次（撞满） | ≤ 1 次 |
| 赛风出口客户端 UDP | 全丢 | 可用（`udp: true` 或 TUN） |

## 5. 复现与留证

- 出口渲染样本：`.uitest\warphome\core\config.yaml`（WARP 直出基线，含 `tcp-concurrent`/`unified-delay`/DNS 段）
- 核心符号证据：`findstr /M /C:"TCPModerateReceiveBufferOption" core\mihomo.exe`
- 三层叠加的既有结论：`wgconf.go:671-679`（MASQUE 那次"几兆"的修复记录）
- 赛风协议/上游约束：`psiphon.go:149-158`、`PSIPHON_ISSUE_LANES_AND_PLAN.md` §B4

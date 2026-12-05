# 变更日志

按版本倒序。根因分析与日志样例见 [`docs/pitfalls.md`](docs/pitfalls.md)，
「慢在哪一层」的判据见 [`docs/kb-index.md`](docs/kb-index.md)。

---

## 0.2.110

真机日志 `xhwarp-log-20261203-231024.txt`：**纯 WARP（不开出口）只有三四十兆**
（此前三四百兆、好时七八百兆），叠加 OpenVPN 出口时「断开自动连接、断开自动连接」。

### 结论：不是转发层退化，是端点抽奖

同一晚同一台手机、同一份代码：

```
21:30  8.35.211.62:2408  上游多流 ≈15646 KB/s     ← 125 Mbps
23:10  8.6.112.80:2408   上游实测 ≈ 610 KB/s      ←   5 Mbps
23:10  [diag] 系统隧道 1 流 ≈ 82 KB/s，4 流 ≈ 568 KB/s
```

系统隧道（568 KB/s）≈ 上游（610 KB/s）→ 瓶颈在 WARP 链路，不在「系统 tun →
用户态 → 内核」这段转发。而 fd 模式的择优块要求 `tn.stack() != nil`，**从来没比过
速度**，于是取第一个握手成功的端点 —— 池子里 5 Mbps 与 125 Mbps 并存，抽到谁就是谁。

### 修法

- `warp/endpoint_speed.go`（新增）：fd 模式预扫描（临时 `tunFD=0` 起 netstack 会话，
  按 /24 展开，最多 3 个候选，4 流测速，15s 预算）；
- `warp/session.go`：把最快端点排到候选最前；`Options.KnownBps` 复用上一轮结果；
  **连上之后**用系统 tun 真实路径校准一次 → `OnVerified` 写回持久池；
- `warpbackend.go`：普通 WARP 接 `KnownBps`，`SpeedTries 1 → 3`；
- `engine.go`：`egressIdleLimit 30s → 90s`、`egressProbeTimeout 6s → 10s` ——
  30s 零流量兜底会在「用户刚连上、还没打开网页」时误杀出口，这正是断连循环；
  keepalive 在加密通道内，tun 上根本看不到，原来的前提不成立。

详见 [`docs/release-0.2.110.md`](docs/release-0.2.110.md)。

---

## 0.2.105

用户用 0.2.104 的日志（`xhwarp-log-20261202-115209`，669 行）证明**OpenVPN 出口直接
连不上了**：

```
[tunnel] WARP 前置改用内核出站（8.35.211.113:2408，awg jc=6）…
[tunnel] OpenVPN 出口：中继 kr-222.102.135.142-995 未能起来（出口在 32s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 kr-210.223.191.140-1232 未能起来（… Timeout）
[tunnel] OpenVPN 出口：中继 kr-220.124.16.159-995 未能起来（… Timeout）
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
```

日志里 `[WG](warp-base)` 确实起来了（UAPI / peer / Interface up / receive started
全都在），但**没有完成过一次握手**。

### 回退：WARP 前置回到本地 SOCKS 桥

`warpBase` 重新固定为 nil，`BuildConfig` 走原来的 `socks5` + `dialer-proxy: warp-bridge`。
0.2.104 那套渲染代码（`Options.WARPBase` / `renderWARPBase` / `warp.CurrentEgressBase`）
保留但**不接线**，并加了护栏 `TestKernelWARPBaseStaysOff`：谁再把它接回去，测试立刻红。

**失败原因的最可能解释**（写在调用点注释里）：同一把账号密钥同时跑了两条 WARP 会话 ——
本引擎的 netstack 已经用这份账号拨通了一个端点（桥要靠它），mihomo 又用同一把 key
拨第二个端点；Cloudflare 按 key 绑会话，第二条起不来。电脑版没有这个问题：它只有
mihomo 那一条。

要真正搬过来，得先让「本引擎的 WARP 会话」在切到内核出站时彻底让位（关掉 netstack +
桥），而桥现在同时承担「本地代理 / 局域网共享」。那是下一轮的事，**且必须先有可复现的
验证**，不能再让用户当测试机。

### 验证：数据面与 0.2.99 逐字节相同

用 `git worktree` 把 0.2.99 的代码树拉出来，两边用**同一份测试**渲染同一份出口配置
（端口全部固定），逐字节 diff：

```
WARP 模式 + OpenVPN 出口   80 行  → diff 为空（逐字节相同）
订阅模式   + OpenVPN 出口   90 行  → diff 为空（逐字节相同）
```

也就是说这一版交给 mihomo 的配置与用户说「快」的那一版**完全一致**，
0.2.100/0.2.101/0.2.102 的改动都不在渲染结果里（出口 IP 补全、流量读数、
wwarp MTU 都不改配置）。

---

## 0.2.104

用户反馈 0.2.103 比之前更差（没有一个能上 1 兆），并指出**电脑版同样是 mihomo 核心、
WARP 模式 OpenVPN 出口很快**。这一版把电脑版的结构搬过来。

### 一、差在哪：手机端比电脑版多了一跳

```
电脑版   app → mihomo tun → openvpn 出站 → dialer-proxy → wireguard 出站 → 物理网卡
手机端   app → mihomo tun → openvpn 出站 → dialer-proxy → 本地 SOCKS5 → 本引擎 netstack → 物理网卡
                                                          └────────── 多出来的一跳 ──────────┘
```

真机（xhwarp-log-20261202-195723）同一节点两条路径：

| 路径 | 读数 |
|---|---|
| 节点探测（本引擎自己的客户端 → WARP → 节点） | JP家宽02 **≈22.5 MB/s** |
| 出口（mihomo → SOCKS 桥 → netstack → 节点） | **≈329 KB/s** |

桥本身不慢（PC 实测经桥下载 10462 KB/s）。差的是结构：openvpn 的 **TCP 传输**
套在桥那条 TCP 上，两层 TCP 互相等，吞吐塌一个数量级。电脑版没有这一跳，所以同样
的节点在它那里是快的。

### 二、修法：WARP 前置渲染成内核自己的 wireguard 出站

`subout.BuildConfig` 新增 `Options.WARPBase`：给了就渲染一条 `type: wireguard`
出站（`warp-base`），出口的 `dialer-proxy` 直接指向它，**不再渲染 SOCKS 桥**。
字段名与电脑版 `wgconf.go` 的 `mihomoPeer` 一一对应（`ip`/`ipv6` / `private-key` /
`peers[].public-key` / `allowed-ips` / `persistent-keepalive`，awg 走
`amnezia-wg-option`）——这份内核 v1.19.34 确实支持 `amnezia-wg-option`
（`adapter/outbound/wireguard.go:86`），所以 awg 参数可以照搬。

引擎侧新增 `warp.CurrentEgressBase()`，把账号（私钥 / 对端公钥 / 地址 / awg 参数）
交给渲染层；端点是已经扫描验证过的那个。

**回落**：拿不到账号参数时传 nil，BuildConfig 自动回到 SOCKS 桥 —— 那条路是通的，
只是慢，不该因为这一项让整次连接失败。

### 三、撤掉 0.2.103 的「udp 中继优先」

那条排序是为「TCP-over-TCP 经桥」准备的。换成内核出站之后，openvpn 的 TCP 传输
直接走 wireguard 隧道，那层嵌套 TCP 不存在了 —— 排序失去理由，只会挑到更差的节点
（也是 0.2.103 体感更差的原因之一）。已回退到 0.2.99 的候选顺序。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
```

| 测试 | 它证明了什么 |
|---|---|
| `TestWARPBaseRendersKernelOutbound` | 渲染出 `type: wireguard` + `warp-base`，出口 `dialer-proxy: warp-base`，**并且内核真的能 Start 这份配置**（字段名写错是解析期失败） |
| `TestWARPBaseAbsentFallsBackToBridge` | 没有账号参数时回落到 `socks5` + `dialer-proxy: warp-bridge` |

---

## 0.2.103

现场日志 `xhwarp-log-20261202-195723`（3343 行，WARP + OpenVPN / 赛风）与
`xhwarp-log-20261202-193728`（62 行，WARP-in-WARP）。用户报：出口速度从
100–200 Mbps 掉到几兆甚至 1 兆以下；wwarp 能连但很慢、中间一直报错。

### 一、出口慢：TCP-over-TCP，不是 WARP 也不是 MTU

先把「是不是我的改动把 WARP 搞慢了」这件事测掉 —— 在 PC 上用**同一份引擎代码**
跑一条 WARP 上游并下载：

```
awg 已连接：出口 104.28.213.204 (CN)，本地 SOCKS 127.0.0.1:64868
https://speed.cloudflare.com/__down?bytes=20000000 → 20000000 字节，1.87s，10462 KB/s (85.7 Mbps)
```

WARP 那条链路没变慢。再看手机日志里**同一节点**的两条路径：

| 路径 | 读数 |
|---|---|
| 节点探测（我们的 OpenVPN 客户端 → WARP → 节点） | JP家宽02 实测 **≈22.5 MB/s** |
| 出口（mihomo → SOCKS 桥 → WARP → 节点） | 出口实测速度 **≈329 KB/s** |

同一节点、同一条 WARP 上游，差 **68 倍**。差别在 openvpn 的**传输层**：

```
[tunnel] WARP 前置候选：3 个 tcp + 0 个 udp（桥已支持 UDP ASSOCIATE）   ← 三次连接都是这样
[tunnel] WARP 前置候选：0 个 tcp + 1 个 udp（桥已支持 UDP ASSOCIATE）   ← 0.2.98 那次（用户测到 100+ 兆）
```

- **tcp 传输**：应用 TCP 套在 openvpn 里，openvpn 又套在一条 TCP 上
  （mihomo → SOCKS 桥 → WARP netstack → 节点）。两层 TCP 各自重传、互相等待，
  吞吐塌到几百 KB/s。这是 TCP-over-TCP 的经典失效模式，不是节点慢。
- **udp 传输**：只有应用那一层 TCP，丢包交给 openvpn 自己的可靠性层。

桥从 0.2.98 起支持 UDP ASSOCIATE，udp 中继不再是禁区。修法：**候选排序把
udp 提到前面**（同国范围内，不越过用户的地区选择），并记一行
`中继顺序已调整：udp 传输优先`。

> 顺带纠正一个口径：VPN Gate 的「自报速度」（日志里的 `自报 863577 KB/s`）
> 是节点自己编的，不能当基准。要比就比我们自己的实测。

### 二、wwarp 很慢、中间一直报错：验证预算对嵌套太紧

```
[tunnel] 8.6.112.168:2408 数据面不通（…https://1.0.0.1/cdn-cgi/trace: context deadline exceeded），换下一个
… 连续 14 个端点都是这句，第 15 个才通过
```

MTU 已经是对的（接口 1200、引擎内层 1200）。问题是 fd 模式出口验证的**单端点
上限 2.5 秒**：嵌套要多走一跳，RTT 是单层的两倍，2.5 秒里常常连 TLS 都握不完。
现在嵌套（`outer != nil`）放宽到 5 秒。

### 三、顺带修掉一个把我自己都骗了的日志 bug

wwarp 日志里同一张网卡打了两行：

```
[vpn] 系统 VPN 已启用（tun fd=194, MTU=1200）   ← 真正 establish 时打的
[vpn] 系统 VPN 已启用（tun fd=194, MTU=1280）   ← 建完之后又算了一遍
```

MTU 在两处各算一遍，0.2.101 只改了前者。排查时我一度以为「建了两次 tun、
后一次把前一次覆盖了」，白绕一圈。现在抽成 `tunMtuFor(...)` 唯一入口。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack   实网通过（11.56s）
PC 端 WARP 吞吐实测        10462 KB/s（85.7 Mbps）
```

新增护栏：`TestUDPFirstOrder`（5 种排布，含 `tcp-client` 与空协议）。

---

## 0.2.102

0.2.101 把 wwarp 的内层 MTU 定在 1220（1280-60）。收尾复核时把封装账重算了一遍，
发现 **60 这个数漏了 WireGuard 的载荷填充**：

```
外层 IP        20
外层 UDP        8
WG 头          16
Poly1305 标签   16
WG 载荷填充    ≤15   ← 60 漏了这一项
------------------
最坏           75
```

内层 1220 不是 16 的倍数，载荷补到 1232，再加 32 字节头和 28 字节外层 IP/UDP
= **1292 > 1280**，满尺寸包照样被丢。也就是说 0.2.101 只修好了「小包」，
TCP 能过（MSS 1180），但走满 MTU 的 UDP 仍会静默丢。

改成 `nestedOverhead = 80`：内层 1280-80 = **1200**（正好 16 的倍数，不需要填充），
封装后 1200+32+28 = 1260，留 20 字节余量。

`TestNestedMTUFitsOuter` 也改成按真实账算（补 16 + 32 + 28），而不是简单比
「内层 + 常量」—— 后者正是当初把 60 写成 60 的那个思路。

---

## 0.2.101

现场日志 `xhwarp-log-20261202-172949`（65 行，专门跑 WARP-in-WARP 的那一次）。

### WARP-in-WARP：MTU 少减了 60 字节

日志干净得只剩一条线索：

```
[tunnel] 数据面 = 系统 VPN（tun fd 190, MTU 1280）
[tunnel] 外层 wg 端点 8.6.112.112:2408 已上线
[tunnel] 外层已就绪（8.6.112.112:2408），在内层 wg 上选点…
[tunnel] 8.6.112.208:2408 握手成功，验证出口…
[tunnel] 8.6.112.208:2408 数据面不通（系统网络请求失败（数据面不通）），换下一个
… 13 个端点，全部同一个死法
```

**外层是通的**（`已上线` = 它的数据面验过了），**内层每个端点握手也都成功**，
只有「握手之后的第一个数据请求」全失败。

为了把「嵌套本身坏了」和「fd 模式坏了」分开，写了个实网测试
（`XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack`）在桌面上跑
**netstack 模式**的 wwarp —— 同一份代码、同一条链路，只是不碰系统 tun：

```
[warp] 外层已就绪（8.6.112.229:2408），在内层 wg 上选点…
[warp] 出口 104.28.213.203 (CN)
PASS (8.77s)
```

**嵌套没问题，问题在 fd 模式那一段。** 而 fd 模式与 netstack 模式唯一没对齐的
东西就是 MTU：

- 系统 tun 由 Kotlin 建，MTU = `s.mtu`（默认 **1280**）；
- 嵌套后内层的每个 IP 包还要再套一层封装（`nestedOverhead = 60`），
  所以内层最多只能装 **1220**；
- 内层密文包一旦超过外层 netstack 的 1280，就被整包丢掉。

握手包 ~150 字节能过（所以日志里全是「握手成功」），**TLS 证书包是满尺寸，
全被丢** —— 表现就是「数据面不通」。

顺带修掉引擎侧的一个隐患：旧写法

```go
mtu := tunnelMTU
if outer != nil { mtu -= nestedOverhead } else if tunMTU > 0 { mtu = tunMTU }
```

嵌套时**完全忽略 tunMTU**：内层永远是 `1280-60`，而外层用的是 `tunMTU`。
默认值下刚好对得上，用户一改 MTU 就错位。现在统一成
`tunnelMTUFor(nested, tunMTU)`：先取 tunMTU，嵌套再减 60。

### 顺带：fd 模式的出口验证不再吞错误

`fetchMetaViaLiteral` 原来把错误吞掉只返回 bool，失败时日志里只剩一句
「数据面不通」。wwarp 这次就是被这句话挡住 —— 分不清是「包没进 tun」、
「进了没送出去」还是「送出去回程被丢」，三者的修法完全不同。
现在会把最后一跳的真实错误（`dial tcp … i/o timeout` / `tls: …`）带进日志。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack   实网通过（8.77s，出口 104.28.213.203）
```

新增护栏：

- `TestTunnelMTUFor` —— 5 种组合（嵌套 × 是否设置 MTU）；
- `TestNestedMTUFitsOuter` —— 不变量：内层 MTU + 封装 ≤ 外层 MTU；
- `TestKotlinNestedOverheadMatchesEngine` —— Kotlin 的 `WWARP_NESTED_OVERHEAD`
  必须等于引擎的 `nestedOverhead`（跨语言常量，不一致就是这次这个 bug）。

---

## 0.2.100

现场日志 `xhwarp-log-20261202-161229`（2825 行，WARP + OpenVPN）与
`xhwarp-log-20261202-165201`（4758 行，订阅模式）。用户一次报了六个问题。
这一轮修掉三个能定位到根因的，另外三个的结论写在最后 —— 其中两个**没有日志**
（wwarp 那次尝试不在任何一份日志里），不猜。

### 1. 出口 IP 一直「获取中…」（已修 + 有测试）

首页显示「出口 🇯🇵 获取中… 日本 JP」，而速度已经跑到 100 多兆。日志：

```
[engine] 已连接，出口  (JP)                        ← IP 是空的
[engine] 出口信息：Open Computer Network · … · KIX  ← 元信息已经有了
```

WARP 模式 + 原生 OpenVPN 出口的 IP 是**异步**查的（`markNativeEgressReady`
里另起 goroutine 经 mixed-port 查），连接返回那一刻还没有值；而随后的
`fetchExitMeta` **只补 org/kind/colo，从来不补 IP**。界面判据是
`exitInfoState == "pending" || ip.isBlank()`，两条都命中 → 永远转圈。

修法：`fetchExitMeta` 拆出 `applyExitMeta`，**IP 为空时一并补上**；
已有 IP（WARP-only 的 /meta 探测结果）不覆盖。

### 2. 刷新节点列表后，上一轮的延迟/速度还在（已修）

`NodeProbeStore` / `NodeSpeedStore` 是**按节点 id 存盘**的，而刷新出来的往往
还是同一批节点（id 由 `ip:port` 组成），于是旧数据被原样贴回列表 ——
「刷新了，但每个国家还是上一轮的延迟」，排序也仍按旧数据。

修法：刷新成功（`已刷新 N 个节点`）后清空**当前链路**的探测记录与速度记忆，
并打一行 `[ui] 列表已更新：清空上一轮延迟 N 条、速度 M 条（排序回到默认）`，
下次日志能直接看到清了多少。

### 3. 删除订阅后节点还在（已修 + 有测试）

节点列表读的是引擎里那份「最近一次 `prepareSubNodes` 的产物」（`subPrepared`），
而删订阅只改了设置里的 URL 列表 —— 没有任何东西通知引擎，于是旧节点一直留着，
还能被选中，直到下一次 prepare 才发现配置没了。

修法：新增 `Engine.ClearSubNodes()`（清 `subPrepared` / `subPreparedKey` /
`subDelays`，**不动磁盘缓存** —— 它按订阅 URL 串的 sha1 存，源变了 key 就变了），
删除订阅后立刻调用并重载列表。

### 4. 点断开没反应、连点几次就闪退（机制已定位，已修）

`shuttingDown` 是一次性标记：`shutdown()` 里置 true，**全工程没有任何地方复位**。

正常路径下服务被 `stopSelf()` 销毁、下次是全新实例，所以看不出问题。但
`stopSelf()` 不保证立刻销毁 —— 如果紧接着又来一条 `startForegroundService`
（点完断开马上又点连接、或系统把服务重新拉起），Android 会**复用同一个实例**，
此时 `shuttingDown` 仍是 true：用户之后点断开，`shutdown()` 在第一行就 `return`，
表现就是「点断开完全没反应」，连点几次只能杀进程。

修法：`ACTION_CONNECT` / `ACTION_SWITCH_PROTO` 进来时复位该标记，并记一行
`[vpn] 上一次收尾未完成，已复位（本次重新连接）`。

### 5. WARP-in-WARP 连不上 —— **没有日志，本轮不猜**

两份日志里 `协议=` 只有 `awg`，`wwarp` 出现 0 次 —— 用户说的那次尝试没有落在
任何一份日志里。代码层面检查过：`dialOuter` 建外层时已经把全局 `tunFD` 临时
置 0（否则外层会去抢系统 tun、拿不到 netstack，内层的 `tunnelBind` 就没有落脚点），
`outer` 全局在 `Session.Close` 与 `Apply` 里都会清 —— 这两处都是对的。

**需要一份 wwarp 的尝试日志**（连一次、失败后导出）才能定位。

### 6. 订阅模式出口慢 —— 量到了，慢在**前置**，不在出口

同一份日志里两条链路的探测数据：

| 链路 | OpenVPN 握手 | 探测到的速度 |
|---|---|---|
| WARP 模式（log A） | 1.4 – 3.4 s | 1 – 15 MB/s |
| 订阅模式（log B） | 3.6 – 10.8 s | 200 – 600 KB/s |

握手时间是纯 RTT 量级，差 3–10 倍；吞吐差一个数量级。出口（赛风 / OpenVPN）
在两条链路里是同一个东西，所以瓶颈在前置那一跳：订阅模式的前置是一个
CDN 上的 vless/ws 节点，WARP 模式的前置是直连 Cloudflare 的 AWG（~200ms）。
赛风与 OpenVPN 的单流吞吐 ≈ 窗口/RTT，前置 RTT 涨 5 倍、吞吐就掉 5 倍。

这一轮**没有改**这条链路的参数 —— 在没量出「前置本身能跑多少」之前动它，
等于把 PC 上验证过的那套参数改成手机端的猜测。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
```

新增护栏（都能证伪）：

- `TestApplyExitMetaFillsMissingIP` —— IP 为空时必须补上，否则界面永远「获取中」；
- `TestApplyExitMetaKeepsExistingIP` —— 已有 IP（WARP-only 的 /meta 结果）不许被覆盖；
- `TestApplyExitMetaIgnoresWhenNotConnected` —— 未连接时不写；
- `TestClearSubNodesDropsPrepared` —— 清空后 `subNodeListJSON()` 必须是空数组；
- `TestClearSubNodesOnEmptyIsHarmless` —— 空列表上幂等。

Kotlin 侧没有测试框架（`app/src/test` 不存在），所以第 2、4 条靠编译 + 日志验证：
下次日志里应出现 `[ui] 列表已更新：清空上一轮延迟 N 条…`，
以及（如果触发过）`[vpn] 上一次收尾未完成，已复位`。

---

## 0.2.99

现场日志 `xhwarp-log-20261202-123307`（4640 行，WARP 模式 + OpenVPN 出口）。
用户报四件事：**连不上 / 连上不能上网 / 反复断开重连 / 闪退**。

先说好消息：0.2.98 的 UDP ASSOCIATE 生效了 —— 日志里第一次出现
`WARP 前置候选：0 个 tcp + 1 个 udp（桥已支持 UDP ASSOCIATE）`，
并且真的连上了（`OpenVPN 出口已开始转发`）。这一轮是它的三个下游问题。

### 1. 连上了但所有网页打不开：内核自己的 DNS 查询被自己接住

这是本轮最重的一条。日志里所有域名请求都是同一个形状：

```
[DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53
[TCP] dial 订阅出口 ... --> android.apis.google.com:443
      error: dial tcp 10.211.1.137:53761->198.19.0.10:443: context deadline exceeded
```

`10.211.1.137` 是隧道内的本机地址、`198.19.0.10` 是 fake-ip 池里的**假地址**。
等于往 VPN 里发一个只在本机有意义的地址，必然不通。而预热用的是字面 IP
（`http://1.1.1.1/`），所以「已开始转发」和「全部超时」能同时成立。

**根因**：两个列表撞了。

```yaml
tun:
  dns-hijack: [any:53]        # 把内核自己的上游查询也接住了
dns:
  nameserver: [1.1.1.1, 8.8.8.8]   # 正是应用用的那两个地址
```

内核解析域名 → 查询发往 1.1.1.1:53 → 进 tun → **被自己的 dns-hijack 抓走**
→ 自己的 fake-ip 中间件回一个 198.19.x.x → L3 出口把假地址塞进隧道。

订阅模式一直没暴露，是因为它的节点 `server` 已经是 IP 字面量，内核根本不用
解析域名；只有 L3 出口（openvpn）必须把域名解析成真实 IP。

**排查过程中的一次自我纠错**：一开始的判断是「fake-ip 把假地址写进了共享
缓存，L3 出站自己解析时又拿了回来」，对应的修法是给出口加
`remote-dns-resolve`。写了个本地 DNS 上游的实验去证实，结果是**反证**：
`resolver.ResolveIP` 返回的是真实地址（`subout/fakeip_test.go` 的
`TestInternalResolverIgnoresFakeIP`）。也就是说内部解析器是干净的，假地址
只能来自「上游查询被劫持」—— 而 `remote-dns-resolve` 配的 1.1.1.1 同样会被
劫持，那条修法是原地打转。**这个实验做在改代码之前，省了一版白改。**

**修法**（必须成对）：

- `dns-hijack` 收窄成 `["1.1.1.1:53", "8.8.8.8:53"]`（只接应用发往这两个地址的）；
- 内核自己的上游换成 `8.8.4.4` / `9.9.9.9`，避开这个劫持。

### 2. 反复断开重连：读数恒 0 被当成「出口死了」

```
[engine] 出口模式 36 秒内 tun 上零流量（保活也没有回包）：判定出口数据面已死
[vpn] 出口长时间无数据，自动重连（第 1 次）
```

可同一时刻 mihomo 还在 handshake、还在解析域名 —— 隧道是好的。

**根因是两层**：

1. `dataCounters` 用 `Egress == "sub"` 限定「能不能读内核的 /connections」。
   WARP 模式 + OpenVPN 的 `Egress` 是 `"openvpn"`，被挡在门外 → 回落到
   `Session.Counters()`；而 netstack 模式**没有** tun 设备计数器
   （`wgTunnel.byteCounter` 为 nil）→ 恒 0。
2. `egressIdleVerdictUsable` 靠 `NativeEgressActive()` 判断要不要豁免，而它
   要求 `subExitNodeID != ""`。真机上这个字段是空的（只有
   `markNativeEgressReady` 一处写），于是豁免没生效。

**修法**：`dataCounters` 按 nativeEgress 取内核读数；`NativeEgressActive`
改判「内核在跑」（`subPorts != nil`），并把判据打进日志，下次一眼能看出来。

### 3. 闪退：dup 失败后仍然用了失效的 fd

```
[app] 正常退出（服务停止）                                  ← 用户点了断开
[tunnel] 注意：dup tun fd 失败（bad file descriptor），仍直接用原 fd
[mihomo] [TUN] Tun adapter listening at: xehn-sub(fd=198)…
SIGABRT fdsan: fd 198 is owned by unique_fd 0x7be92bba3c, was expected to be unowned
```

用户点断开 → Kotlin 关掉 PFD → 连接协程还在跑 → `dup` 拿到 EBADF（这就是
「这个 fd 已经不归我们了」的直接证据）→ 0.2.98 只打了句警告就继续用 → mihomo
启动后又关了一次，而那个号已经被系统回收给别的对象 → fdsan abort。

**修法**：dup 失败**整次失败**（两条路径都改：WARP 模式与订阅模式），
并且在启动内核前先看 `ctx.Err()`。

### 4. 「延迟排名第一的节点连不上」就整条失败

```
[vpn] 固定节点 gb-80.76.58.193-8059（GB）同国没有其它可用节点：中继挂了只能整条重连
[engine] OpenVPN 出口 = GB家宽01（GB），候选 1 个
```

WARP 模式只把**一个**节点交给引擎（那是自研包泵时代的限制：每换一个节点要
重新 establish 一次系统 VPN）。原生出口不是这样：一次 establish、一个内核，
换中继只是把出口组切到配置里已渲染好的 `openvpn-exit~1/~2`。

**修法**：交给引擎**同国前 3 个**候选，由引擎在同一个内核里换。只取同国，
不越过用户的地区选择。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
```

本轮新增的验证都是**能证伪的**，不是「跑一下不报错」：

- `TestInternalResolverIgnoresFakeIP` —— 本地 DNS 上游（回 203.0.113.77）+
  fake-ip 内核：客户端拿到 198.19.0.4，内部解析器必须拿到 203.0.113.77。
  这条同时钉死「remote-dns-resolve 不是正确修法」。
- `TestResolverDNSMustNotCollideWithHijack` —— 两个列表不许有交集。
- `TestDNSHijackOnlyAppServers` —— 渲染结果里不许再出现 `any:53`。
- `TestMihomoAcceptsNarrowHijack` —— `ip:53` 这种写法这个版本的 mihomo 认。
- `TestSocksUDPAssociateRoundTrip`（0.2.98）继续守着 UDP 桥。

### 还没解决的

- **WARP 前置隧道要 19s 才就绪**（端点扫描 + 出口验证 + 上游测速）。
- **同国没有备选时仍然只能整条重连**（用户固定了一个冷门节点时）。
- 电脑版把 WARP 直接渲染成 mihomo 的 `wireguard` 出站，整条链在同一个内核里，
  没有 SOCKS 这一跳。手机端要拉平得把 awg 参数搬进 mihomo 出站，单独一轮。

---

## 0.2.98

现场日志 `xhwarp-log-20261201-212714`（512 行，WARP 模式 + OpenVPN 出口）。
用户报两件事：**点连接仍然失败，而且会闪退**。这一轮挖到四个根因，其中两个
是 0.2.96 新分支里从没在真机上跑过的代码路径。

### 1. 闪退：tun fd 双主，fdsan abort（tombstone 已定位）

```
SIGABRT  fdsan: failed to exchange ownership of file descriptor:
fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
```

171 是 Kotlin 这次 `establish()` 出来的 tun。0.2.96 新写的
`startNativeWARPOpenVPNKernel` 把它**原样**塞进了 mihomo 的
`tun.file-descriptor`；sing-tun 在 `Shutdown()` 时直接 `close(fd)`，
而它的 fdsan owner tag 仍属于 Kotlin 的 `ParcelFileDescriptor` ——
Kotlin 随后关同一个号就是「双主」，native abort，Java 层 catch 不到。

订阅模式那条路（`warpbackend.go` 的 `dupTunFD`）早就是这么做的，**这条新分支漏了**。
修法：dup 一份再交给内核，失败路径负责关掉副本。

顺带修掉一个静默 bug：原来写的是

```go
if serr := subout.Start(yamlText); err != nil {   // 检查的是命名返回值 err，不是 serr
```

内核启动失败根本不会被捕获，函数会带着「成功」继续往下走。

### 2. 连接失败：warp-bridge 只支持 TCP，把 21/22 个节点挡在门外

日志里这句话是全部线索：

```
[vpn] 固定节点 jp-60.100.42.123-1417（JP）同国备选 21 个：…
[engine] OpenVPN 出口 = JP家宽01（JP），候选 1 个
[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 … + 0 个备选中继）
```

**22 个同国候选，只有 1 个进了候选表。** 原因在
`buildWARPOpenVPNEgress` 里的一句过滤：

```go
if proto := normalizeOVPNProto(cfg.Proto); proto != "tcp" { skippedUDP++; continue }
```

warp-bridge 是我们自己的 SOCKS5，以前只实现 CONNECT，所以只能放行 tcp 节点。
而 VPN Gate 的节点**绝大多数是 udp**。于是「能不能连上」完全押在那唯一一个
TCP 节点上，它一旦拨不通，整次连接就是 100% 失败 —— 用户看到的就是
「刷新测速全正常、点连接必失败」。

修法：给 SOCKS5 补上 **UDP ASSOCIATE**（`warp/socks_udp.go`），并把桥的
`udp` 打开。现在 22 个候选都能进表，udp 节点经
`mihomo → UDP ASSOCIATE → netstack UDP → 端点` 拨出。

> 注意这个开关**只对 WARP 模式那条桥开**（`subout.Options.BridgeUDP`）。
> 订阅模式那条桥保持 `udp: false`：写 true 会让 mihomo 先试 UDP ASSOCIATE，
> 服务端不支持就整个 outbound 不可用（真机 2026-11-13 的 65535 全红）。

### 3. 连接失败：预热被入站的 5s 上限判死，还看不到原因

日志里预热失败的节奏是**每次恰好 5 秒**：

```
[tunnel] 订阅模式 + OpenVPN：出口握手中…（17s，第 3 次）
[tunnel] 订阅模式 + OpenVPN：出口握手中…（35s，第 6 次）
[tunnel] …中继 jp-60.100.42.123-1417 未能起来（出口在 32s 内没能开始转发: HTTP 502）
```

5 秒 = mihomo 的 `C.DefaultTCPTimeout`。`tunnel.HandleTCPConn` 给一次拨号
只有 5s，而它外面还套着 `retry(10 次)` —— 于是任何「需要超过 5s 才握手完」
的节点，**在这个探测方式下永远等不到成功**。

更糟的是这条路径没有注册 `subout.SetLogf`（只有订阅那三条路注册过），
mihomo 的日志**全被丢掉**。512 行真机日志里一条 `[mihomo]` 都没有，
而出口握不上手的原因只在那一层写着 —— 我们只能对着 502 猜。

修法：
- 预热改走内核 API `/proxies/{name}/delay`：超时由我们给（15s）、只拨一次、
  失败时把内核的原始错误文本带回来；
- 探测目标是**字面 IP**（`http://1.1.1.1/`），绕开 DNS —— 出口没起来时解析
  域名本身要经这条出口，是个死结，只会把失败伪装成「握手超时」；
- 这条路径接上 `SetLogf`，内核日志进 UI；
- 老的 mixed-port 探测保留为 API 不可用时的兜底。

### 4. proto 两处归一化，一处是错的（潜伏，两种模式都中）

`nativeOpenVPNProxy` 以前自己写了一套判断：

```go
if proto != "udp" && proto != "tcp" { proto = "udp" }
```

而 VPN Gate 的 TCP 节点写的是 `proto tcp-client` —— 它既不是 `udp` 也不是
`tcp`，于是**被静默改写成 udp**。上层的筛选用的是 `normalizeOVPNProto`
（认 tcp-client），所以放行；两层判断不一致，渲染出来就是「拿 UDP 去连一个
只开 TCP 的端口」。

修法：只保留 `normalizeOVPNProto` 一处，认不出来的协议**报错**而不是当成 udp。

### 5. 日志标签

`订阅模式 + OpenVPN：…` 这句在 WARP 模式下也照打，排查时误导性很强。
统一改成 `OpenVPN 出口：…`（两种模式共用同一套预热代码）。

### 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
新增护栏：
  TestSocksUDPAssociateRoundTrip        本地 UDP 回环，验握手/封装/回包
  TestParseSocksUDPDatagramRejectsFragments
  TestNormalizeOVPNProto                9 种写法
  TestNativeOpenVPNProxyKeepsTCPClient  tcp-client 必须渲染成 tcp
  TestWARPOpenVPNKernelTunIsDuped       BuildConfig 必须收到 dup 后的 fd
```

### 还没解决的

- **WARP 模式的前置隧道要 19s 才就绪**（端点扫描 + 出口验证 + 上游测速）。
  这一轮没动，属于「连接慢」的那一半。
- 电脑版的做法是把 WARP 直接渲染成 mihomo 的 `wireguard` 出站（`dialer-proxy`
  指向它），整条链在同一个内核里，没有 SOCKS 这一跳。手机端要这么做需要把
  awg 参数也搬进 mihomo 的出站，是单独一轮的活。

---

## 0.2.97

用户报三个问题，现场日志 `xhwarp-log-20261201-033208`（356 行，WARP 模式）。
**第一个是 0.2.96 引入的硬回归：WARP + OpenVPN 100% 连不上**；
第二个是链路物理上限（结论见下，不是 bug）；第三个是健康判据的第二个漏网之鱼。

### 1. WARP 模式 + OpenVPN：9 次连接全部倒在同一个内部错误（硬回归）

日志里三组「刷新 → 连 3 个节点」全部失败，**每一次的现场都一模一样**：

```
[tunnel] [warp] 8.6.112.189:2408 上游实测 ≈23088 KB/s，达标
[tunnel] [warp] 出口 104.28.245.200 (CN)
[tunnel] [warp] 本地 SOCKS5 已监听 127.0.0.1:38319（仅本机）
[engine] 连接失败: WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）
```

端口 **38319 就在上一行印着**，下一行却说没拿到。差在 `warp.Dial` 的两个参数：

| 参数 | 0.2.96 传入 | 作用 |
|---|---|---|
| `SocksRequired` | `true` | bind 失败就整次拨号失败 |
| `SocksInternal` | **漏了（=false）** | 决定监听记进 `s.ln` 还是 `s.userLn` |

`startSocksAt` 按 `SocksInternal` 选字段，不传就记进 `userLn`；而
`InternalSocksAddr()` **只认 `ln`**（它的语义就是「只取内部那个」），
于是 `s.ln == nil` → 返回 `""` → 每次都在「桥的真实端口取不回来」这一步退出。

0.2.96 把前置桥从「用户本地代理」改成独立的 `127.0.0.1:0` 时，只补了
`SocksRequired`，漏了 `SocksInternal` —— **端口本身是开出来的、也真的在听**，
只是被记到了另一个字段里。修法是补一行 `SocksInternal: true`（订阅模式 +
OpenVPN 那条原生路一直是这么传的，只有 WARP 模式这条漏了）。

新增 `TestWARPOpenVPNBridgeIsInternal` 钉住这个配对，同时守「用户本地代理
仍然另开」（`ListenUserSocks`）—— 改内部监听不能把局域网共享弄丢。

### 2. WARP + 赛风 5–6 MB/s vs 订阅 + 赛风 30–40 MB/s（**不是 bug，是链路**

**上限**，本轮不改代码）

同一个新加坡节点、两种模式的差别只有**前置**，日志第 30 行给出了答案：

```
[engine] 出口信息：Cloudflare WARP · AS13335 · 共享代理 · LAX
```

WARP 模式的落地是 **LAX（洛杉矶）**，也就是整条链路是

```
手机(CN) → WARP 边缘(LAX) → 赛风新加坡 → 目标
                    ↑ 两跳，且第一跳是「跨境 + 共享代理」
```

而订阅模式是

```
手机(CN) → 订阅节点 → 赛风新加坡 → 目标        一跳
```

赛风出口的**单流**吞吐 ≈ 有效窗口 / RTT，而 WARP 这一跳先加 ~170ms RTT，
再叠加「共享代理」的排队（同一边缘上所有免费用户共用一个出口）。
这正是 `speedprobe.go` 顶部那段注释讲的同一个现象：单流在 200–400ms
链路上会被慢启动和丢包拖死，所以测速用 4 流对齐 speedtest，但**真实浏览
一个 TCP 连接就是一条流** —— 用户体感自然是「五分之一」。

要提速只能缩短前置那一跳（换 WARP colo / 直接走订阅模式），改代码无济于事。
本轮只把这条结论落进文档，没有动协议层也没有调 `LimitTunnelProtocols`。

### 3. 订阅模式 + 赛风：空闲一阵后自动断开重连一次

0.2.95 修过一次「30 秒零流量 → 重连」，但只修了**第一类**成因。

| | 数字准不准 | 为 0 是否等于死 |
|---|---|---|
| 0.2.95 修的（`countersTrustworthy`） | 读不到时恒 0，是**假**的 0 | — |
| 本次修的（`egressIdleVerdictUsable`） | **准**，但它数的只是载荷 | **不等于** |

赛风的 `BytesTransferred` 数的是 packet tunnel 上的**载荷字节**
（tunnel-core `tunnel.go:2062` 的 `recentBytesSent.Swap(0)`），
而 SSH/OSSH 保活走隧道自己的控制通道，**一个载荷字节都不产生**。
用户挂着不动（看首页、锁屏、微信不动）→ 载荷恒 0 → 30 秒后判
「保活也没有回包」→ `markNeedsRecover` → 看门狗断开重连。

那句日志对赛风是**错的**：保活一直正常，只是它不进这个计数器。

修法：新增 `egressIdleVerdictUsable()` 作为判死前的第二道门闩 ——
赛风、以及原生 OpenVPN 出站（载体由 mihomo 自己保活/重连，
整条重连比自愈慢一个数量级）的「零流量」不再当死亡证据；
健康交给 `probeEgressHealth`（经出口发一次真请求，一次成功清零全部失败）。
**老路径的 OpenVPN 包泵仍然判死** —— 那条路的失败模式正是泵静默卡死。

新增 `TestEgressIdleNeedsVerdictGate` 守这道门闩。

---

## 0.2.96

用户报了四个问题，其中**第四个是 0.2.93/0.2.94 没生效的功能**。
完整现场见 [`docs/pitfalls.md`](docs/pitfalls.md) 第 65 节，
发布说明 [`docs/release-0.2.96.md`](docs/release-0.2.96.md)。

### 1. 端点扫三遍、结果不保存

`候选端点 29 个 × 端口 …` 在一次会话里出现 **13 次**。端点池是随机抽样的
（`expandV4` 里 `rand.Shuffle`），每次扫出来的赢家都不一样；而整批验证结果
从不落盘，只记了一个「上一次赢的」。

新增 `endpoint-pool.json` 记「所有通过出口验证的端点」（含 `proto` / `bps`），
下次按快→慢排到候选最前。四条路径全接：连接、节点测速、赛风上游、抓取上游。
只重排不排除 —— 缓存全失效时池子照试。

### 2. 端点「假失败」确有实证

同一端点 `8.35.211.218:2408` 前后两次实测 **54446 KB/s** 与 **1230 KB/s**，
差 44 倍；`8.6.112.92` 三次三个结论。探针只有 500ms 预热 + 1.2s 窗口，
跨境 TCP 慢启动没爬完。

低于地板时**复测一次取大的**：判据是「能不能跑起来」，不是「平均表现」。

### 3. OpenVPN 节点测延迟在误杀（31/48）

48 个失败里 19 个是 `经 WARP 连接节点失败`（我们拨不到）、6 个
`hard reset … context deadline exceeded`、6 个 `context deadline exceeded`，
全都不是节点的结论；而 **32 个失败耗时正好 12.0s**（打满预算）。
它们还被 `markOpenVPNFailed` 拉黑 10 分钟。

新增 `OpenVPNProbe.Upstream`：只有拿到节点**明确拒绝**（`AUTH_FAILED` 等）
才进黑名单，超时类写「未判定（前置未接通：…）」、下一轮照试。

### 4. OpenVPN 出口速度慢的根因：原生出站从未生效

日志里 9 次 `数据面地址替换`、**0 次原生出站**。0.2.93/0.2.94 做的原生化
一次都没跑起来。

引擎判据是 `tunFD > 0 && socksListen != ""`，而 Kotlin 的
`openvpn && !isSubscription` 分支写的是 `setTunFD(0)` + `setSocksListen("")`
—— 那两行是**自研包泵时代的前提**。

出口实测 339/333/745/245/83/281/290/256 KB/s，而同期 WARP 上游诊断是
`1 流 ≈1038 / 4 流 ≈4005 KB/s`，瓶颈就在自研包泵 + gVisor 外层单流。

改法：
- Kotlin 提前建 tun，走 `forMihomo = true`（MTU 1280 + 地址 **198.18.0.1/30**，
  必须等于 `subout/config.go` 的 `tun.inet4-address`，否则 gVisor 静默丢包）
- `socksListen` 设回环端口 0 当前置桥；用 `InternalSocksAddr()` 读回真实端口
- 用户的「本地代理/局域网共享」单独 `ListenUserSocks()` 开，不因改原生而失效
- 老路径保留为兜底分支

---

## 0.2.95

用户报的三个「读数不对」，根因是**同一类错误**：判据条件写太宽、或者该设的
标志位漏设。完整现场与日志行号见
[`docs/pitfalls.md`](docs/pitfalls.md) 第 64 节。

### 1. 订阅模式 + OpenVPN：延迟一直「测量中」

延迟测量整段被 `if hostProbe && …` 包住。而出口模式下 `hostProbe` **恒为
false**（进程被 `addDisallowedApplication` 排除出 VPN，真机日志第 711 行
写明「本进程的 socket 不进隧道」）→ 一次都没跑 → `latencyMS` 永远 0 →
首页显示「测量中…」。

可是订阅出口的延迟**本来就不走宿主栈**：它问的是 mihomo 的
`/proxies/订阅出口/delay`。把这段从 `hostProbe` 解耦，按出口类型分三条：

| 出口 | 延迟来源 | 依赖 hostProbe |
|---|---|---|
| 订阅 + 原生 OpenVPN | `/proxies/订阅出口/delay` | 否 |
| 订阅 + 赛风、WARP + 赛风 | 经出口自己的 SOCKS（新增 `ExitLatency`） | 否 |
| 普通 WARP / 纯节点 | `warp.ProbeLatency` | 是 |

健康判据那一段**保留** `hostProbe`：宿主探针在出口模式下确实不可信，
不能因为要显示延迟就放宽。

### 2. 订阅模式 + 赛风：上下行 0，还被自动重连两次

日志铁证：引擎判「30 秒零流量」，而 Psiphon 结束时报 `received=32082945`
（32 MB）。数据一直在走，是我们读不到。

赛风以前没有任何可靠的实时读数：网卡统计在 Android 上常读不到，
`TotalBytesTransferred` 只在会话结束时发一条。而 tunnel-core 自带一条
**每秒一条**的实时通知（`EmitBytesTransferred`），我们从来没打开。

- 打开 `EmitBytesTransferred`，`handleNotice` 累加 `sent`/`received`
  （字段是**每周期增量**，必须累加，直接赋值会让读数每秒归零）；
- 该通知有流量时每秒一条，从日志里静音，否则冲走真正有用的行；
- 判死前先问读数可不可信（`CountersTrustworthy()`）：赛风在收到第一帧通知
  之前读到的 0 只是「还没数据」。**读不到宁可漏判** —— 误杀健康隧道的代价
  远大于漏判一条真死的。

### 3. WARP 模式 + 赛风：上下行 0

`connectPsiphon`（WARP 模式走这条）**没有**调用 `setSubEgressKind`。
而引擎里几乎所有出口逻辑都读它：读数来源、`DataPlaneFailReason` 短路、
零流量判死、延迟来源判断。返回空 = 引擎不知道自己正在跑出口，
这些保护全部失效。补上一次调用即可。

### 4. 附带修复：备选中继从来没生效

日志固定出现「OpenVPN 出口候选 1 个（+ 0 个备选中继）」。原因是
`pickOpenVPNCandidates` 的「钉死节点」分支直接 `return listOf(fixed)`，
而换中继靠的是出口组里预渲染的备选 —— 候选只有 1 个，这个能力从上线起
就是死代码。

改成**同国家内补备选**（首选永远排第一）：既守住 2026-11-01「绝不越境」
的教训，又让换中继真正生效。日志会写出补了几个，或「同国没有其它可用节点」。

### 护栏

`engine/egress_latency_test.go` 四条用例各钉住一条必须存在的分支。
这类 bug 全是条件写宽/变量漏设，被「顺手简化」掉就会在真机复发。

---

## 0.2.90

用户要求的三件事，逐条落地。完整依据（含被排除的怀疑项）见
[`docs/release-0.2.90.md`](docs/release-0.2.90.md)。

### 1. 禁止出口模式自动切换前置节点

用户明确要求「禁止这种设计」。真机日志其实证明**这次运行并没有切换过前置**
（4 次连接都只有「按延迟排的第一个先用」，`换前置` 零命中）——用户感知的
「反复跳节点」是同一出口被反复重连。但自动切换这套设计本身是风险，一并移除：

| 改动 | 文件 |
|---|---|
| `reselectFrontByBandwidth` 删除 `SwitchGroup` + `CloseAllConnections`，只写日志 | `engine/warpbackend.go` |
| 删除 `probeFrontInBackground` 的生产调用点（会话期间不再换前置） | `engine/warpbackend.go` |

`rotateSubFront` 保留，但只用于**连接失败重试**（连不上换一个再试），
不属于会话期间切换。

### 2. 反复重连的真因：Android 缺了电脑版那一层健康判定

电脑版 `health.go` 的 `judgeHealth`：**一次成功清零全部失败，连续 3 次才修**，
靠 `checkDataPlane` 经 mixed-port 发真实请求判断。

Android 0.2.89 之前：订阅模式把自身排除出 VPN → `hostProbe=false` →
`startStats` 里 `if hostProbe && …` **整段探活被跳过** → 出口模式只剩「泵报错」
一个信号 → 而拿到回执就**立刻**重连。这就是「同一批节点，电脑版稳、手机版反复断」。

| 改动 | 文件 |
|---|---|
| 新增 `probeEgressHealth`：经 mixed-port 发真实请求（= 电脑版 `checkDataPlane`） | `engine/engine.go` |
| 出口模式每 8s 探一次，一次成功清零、连续 3 次才判死 | `engine/engine.go` |
| 出口模式零流量兜底 30s，只对 `SubEgressKind != ""` 生效 | `engine/engine.go` |
| `DataPlaneFailReason` 改为连续 2 轮确认才重连（原为一次就断） | `engine/engine.go` |

顺带修正一处**误导排查**的日志：`mux.write` 开头 `currentError()` 返回的是已存的
`closeErr`（只能由 `Run()` 的读错误写入），所以那个 `EOF` 是**读侧先死**，
不是「我们写不出去」。文案改为「与节点的连接已被对端关闭（读侧先出错）」。

### 3. 上一轮「发现了但没修」的两项

- **`counters()` 方向**：字段注释与累加代码恰好对调（`txBytes` 注释写「写进 tun」，
  而代码在「从 tun 读出」时加它），导致首页上下行报反。统一为 tx=上传、rx=下载，
  注释/累加点/`counters()`/`statLine` 四处一致，5 个用例锁死。
- **出口模式探活为空**：已由上面第 2 项一并解决。

### 测试

`go test ./...` 全绿，新增 8 个用例（`egress_probe_test.go` 4 个、
`egress_idle_test.go` 3 个、`warp/openvpn_counters_test.go` 5 个，
其中 `subfront_guard_test.go` 改写 1 个）。

### 没做的

- **吞吐参数一个没动**（`openVPNMSS=1080`、`openVPNTunMTU=1160` 从 0.2.85 起未变）。
  「卡」的主要来源是反复重连（每次 30–70s 网页打不开），本轮探活改造会显著减少它。
- **EOF 的最终源头仍未定位**（已排除 8 项，见 release 文档表格）。下一轮需要在
  `mux.closeWithErrorMode` 打调用栈，用真机复现一次。

---

## 0.2.89

只修一个问题：**OpenVPN 出口（订阅模式 / WARP 模式都算）用一会儿就断网，首页
上下行变成 0，日志停在那里不动。** 完整根因链见
[`docs/pitfalls.md`](docs/pitfalls.md) 第 60 节。

### 根因：OpenVPN 没有「死对端检测」

`openvpnExit` 的三条包泵只有一种出口 —— `ReadIPPacket` 返回错误。而
`third_party/mihomo/openvpn/mux.go` 的 `read()` 在没数据时**永久阻塞**，
整个文件没有任何 `SetReadDeadline`。所以对端静默丢包（NAT 映射被回收、
节点侧掐流）时：

- 读永远阻塞，不返回、不报错；
- 保活 ping 照发，写进内核 socket 照样"成功"（数据进黑洞）；
- 三条泵全活着，会话状态仍是 `connected`；
- 计数器不再增长 → 首页 0；日志一个字都没有 → 「挺在那里不动」。

客户端里本来有 `SinceReceive()`（`client.go:1120`），但 `grep -rn SinceReceive`
**全项目只有定义那一行、零调用**；配置里解析出来的 `ping-restart` 也只塞进
`ClientConfig`、内核从未执行。**缺的那一环就是 OpenVPN 官方的 ping-restart。**

第二层原因：出口模式下健康守护是空的。用户日志明写
`宿主栈没被路由进隧道`，于是 `hostProbe=false`，`engine.startStats` 里整段
探活被跳过；而 `Session.DataPlaneFailReason()` 当时只认 psiphon
（`if s.psiphon == nil { return "" }`），OpenVPN 分支永远是空串。
两条路同时断 → 出口模式等于没有健康守护。

### 改了什么（3 个文件，+148 −19 行）

| 改动 | 文件 |
|---|---|
| 新增 `openvpnSilentLimit = 60s`（6 个保活周期） | `engine/warp/openvpn.go` |
| 新增第 4 条泵：对端静默看门狗，用 `client.SinceReceive()` 补上 ping-restart | `engine/warp/openvpn.go` |
| 三条泵退出时 `setFail(...)` 记死因，不再静默 `return` | `engine/warp/openvpn.go` |
| `DataPlaneFailReason()` 增加 OpenVPN 分支 | `engine/warp/probe.go` |
| 引擎日志文案改成通用（不再只说赛风） | `engine/engine.go` |

`engine.startStats` 里已有那段「拿到回执就 `markNeedsRecover()`」的逻辑会自动
接上，所以**判定逻辑没动，只补了数据来源**。

用 `client.SinceReceive()` 而不是自己记「最后收到 IP 包」：`ReadIPPacket` 会把
对端的 ping 吃掉（`if IsPingPacket(plain) { continue }`），而 `markReceive()`
在丢掉 ping **之前**执行 —— 自己记时间会把「挂着不操作、服务器只发 ping」的
健康隧道判死。

阈值取 60s 而不是更短：移动网络切基站/进电梯典型丢 10–30s，取 30s 以内会误杀
好隧道，而安卓一次重连 30–70s，比断流更难用；OpenVPN 官方默认 120s，用户等不了。

### 验证

- `go test ./...` 全绿，新增 11 个用例（`warp/openvpn_silent_test.go` 7 个 +
  `warp/openvpn_recover_chain_test.go` 4 个），锁死「60s = 6×keepalive」、「>
  30s 覆盖移动网络切换」、「只记第一条死因」、「健康隧道永不报原因」。
- AAR 用 `tools/build-engine.ps1` 构建，so 90987480 B（0.2.88 是 90983096 B，
  只增 4.4 KB），dex 中 `对端已静默` 已编入。
- 待真机验证：连上 OpenVPN 出口后不做任何操作放 5 分钟，网页应保持可用；
  若要复现故障，日志里应出现 `出口数据面已失效：对端已静默 1m0s…` 并自动重连。

### 这次没有动（按「只修这一个问题」的要求）

1. `hostProbe=false` 时探活整段跳过 —— 结构性改动，留到下一轮。
2. `openvpnExit.counters()` 方向疑似颠倒（`tx` 实际是「写进 tun = 下载」）——
   既存行为、不是本 bug 根因，动了没法验证。
3. 分层修复（只重启出口、不动 tun）—— 仍是下一版的事。

---

## 0.2.88

0.2.87(90) 真机日志（2026-11-29 16:15）里用户报的五个问题。完整根因、日志证据
与电脑版逐条比对见 [`docs/release-0.2.88.md`](docs/release-0.2.88.md)，
工程结论在 [`docs/pitfalls.md`](docs/pitfalls.md) 第 59 节。

### 赛风挑到 FRONTED-MEEK-OSSH（问题 1、4）

同一次会话里两次连接的对照，只差一个字段：

| | 日本（失败） | 新加坡（成功） |
|---|---|---|
| `ActiveTunnel` | `FRONTED-MEEK-OSSH` | `SSH` |
| `received` | 337941（330 KB） | 48543098（46.3 MB） |

**140 倍**。MEEK 是 CDN 双向 relay，被掐时表现为「连上约 10 秒后整条隧道静默」。

根因：`client.config` 自带的 8 条协议表里有 4 条 MEEK，而我们写的
`LimitTunnelProtocols` 会被 tactics 覆盖 —— tunnel-core `controller.go:2696`
写明 `Initial- and LimitTunnelProtocols may be set by tactics`，
`config.go:2651` 只把 config 的值塞进参数，tactics 按
`LimitTunnelProtocolsProbability`（默认 1.0）100% 打回去。

修法：连接路径同时设 `DisableTactics=true` + 只留 3 条 OSSH。
**只收窄列表不加 DisableTactics 是无效的** —— 这正是上一版单测绿、真机坏的盲区，
所以新增用例专门断言这一条。

### 长任务残留导致 awg 成片「握手成功、数据面不通」（问题 2）

日志统计 **18 次握手成功、16 次数据面不通（89%）**。
`ResetTransient()` 只清 5 个跨会话指针；「地区测延迟 → 刷新节点 → 节点测速」
连着跑时，后一条复用前一条的 `outer`/`masqueNest`，新 UDP 被塞进已关闭的
netstack，握手能过、数据全丢。每条路径白烧 30–70 s 才回落 masque。

修法：三条长任务入口补 `warp.ResetTransient()`。

### 节点测速结果跨链路串味（问题 3）

`NodeProbeStore` 只按 node id 存。WARP 与订阅是两条链路，同一节点差一个数量级：
`kr-14.54.110.94` WARP ≈239 KB/s vs 订阅 ≈129 KB/s；`kr-222.106.62.185`
WARP ≈59 vs 订阅 ≈287（有反向）。混存的结果就是切模式后列表数据不变。

修法：键加 `sub|`/`warp|` 前缀，老记录按 WARP 兼容。

### 电脑版分析（问题 5，本轮不改代码）

结论：电脑版稳的不是参数，是 `health.go` 的分层修复能力 —— 普通 WARP 只换
endpoint（端口不变）、Psiphon underlay 好时只 `restartPsiphon`（同端口重启出口）、
OpenVPN 先换中继。我们只有「关 tun + 整条重连」一条路，一次 30–70 s，期间系统
VPN 消失、所有 App 断连。`grep -rn "restartPsiphon" engine/ app/` 在 Android 侧
**零命中**。

这些都动 tun 生命周期，改动面大，按用户要求留到下个版本单独验证。

### 构建

`tools/build-engine.ps1` 加 so 体积校验：漏 `-ldflags=-w -s` 时 gomobile
**退出码仍为 0**，但 libgojni.so 从 91 MB 涨到 173 MB（本轮实际踩到，
白打一个 52.7 MB 的 aar）。

---

## 0.2.87

0.2.86(89) 真机日志（2026-11-29 12:33）里用户一次提交的六个问题 + 两个附加要求。
完整根因与日志证据见 [`docs/release-0.2.87.md`](docs/release-0.2.87.md)。

前五条是同一个根因的两个侧面，后两条各自独立。

### masque 被永久钉在第一顺位（问题 1-5 共同根因）

日志第 2298 行：`[probe] 上游协议：上次 masque 成功，本轮先试它`。

`lastGoodUnderlay` 只有一条记忆：谁最后建成就永远先试谁。一次「awg 被封、
masque 通了」之后 masque 就锁死第一位，wg/awg 再没机会上。同一韩国节点：

| 场景 | 实测 |
|---|---|
| 订阅模式 | `≈19059 KB/s` |
| WARP 模式（masque 前置） | `≈90 KB/s` |

**212 倍**。masque / masque-h2 是用户态 HTTP/3，wg / awg 是内核态 WireGuard，
两者定位不对等 —— masque 是逃生通道，不是常规传输。

→ 换成「双记录 + 排序」：`lastGoodUnderlay`（提示）+ `lastFastProtoFail`
（快协议失败时刻，5 分钟窗口）。快协议默认优先，masque 只在「用户点名」
或「快协议刚失败过」时抢首位。四种场景的实测输出：

```
masque 成功过但快协议未失败 → [awg wg masque masque-h2]   ← 修复前是 [masque …]
快协议刚失败过              → [masque awg wg masque-h2]
用户选 masque               → [masque awg wg masque-h2]
无记忆                      → [awg wg masque masque-h2]
```

### 单流测速把 39 Mbps 判成 2 Mbps（问题 2、5、6）

日志第 2207-2215 行：

```
[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢），自动对比 masque 提速…
[tunnel] masque 单流 ≈247 KB/s（快于 awg ≈164 KB/s），切换为当前上游
```

而同一 awg 上游的多流实测是 `≈4877 KB/s`。**同一条链路差 30 倍**。

链路 RTT ≈ 250 ms，1 秒窗口只够 4 个往返，单流量到的是
`min(接收窗口, 拥塞窗口) / RTT`，不是带宽：

```
50 × 1460 B / 250 ms ≈ 292 KB/s
```

于是「单流 164 KB/s 偏慢」→ 切到 masque（247 KB/s 看着更快），
**实际把 39 Mbps 换成了 2 Mbps**。

→ `measureUnderlaySingleBps` 整个删除，四处调用点改 `measureUnderlayBps(4 流, 8s)`。
加源码级测试禁止生产代码再出现单流带宽探测。

### 出口就绪后还在后台测速换前置（问题 3、4）

日志第 2006 行，出口**已连上之后**：

```
[subout] 出口前置：后台实测后换成「JP-trojan」（单流 ≈39176 KB/s），原来是「KR-trojan」
[app] 正常退出（服务停止，OpenVPN establish 1 次）
```

后台复核（6 候选 × 8 流）在会话 connected 后才启动：既让「连上很慢」，
测速流又与出口载体抢同一条前置，测完还把 select 组切走，而载体长连接仍挂在
旧前置上。代码里原本就写着「出口模式下 rankSubExit 是不跑的」，是它自己没遵守。

→ 启动条件加 `egress == ""`。出口模式仍会选前置，只是走出口启动**之前**那条同步路径。

### 点按钮没反应：长任务锁永不释放（附加要求 A）

`TryLock()` + `defer Unlock()`，解锁依赖 goroutine 走到 defer；而长任务内部有
`net.LookupIP` / DNS / 底层 socket 等不响应 ctx 的阻塞调用，一旦卡住锁就永久持有，
之后每次点刷新/测延迟都返回「已有任务在进行」。只能重启 App。

→ 换 **channel 令牌 + 代数校验**，三条归还路径：正常释放、**ctx 取消即刻归还**、
超 90 秒强制接管。四个调用点统一「先建 ctx 再取令牌」。
`longTaskStuckAfter` 从 const 改 var，便于测试注入毫秒级阈值。

### 断开后整机断网：tun fd 等 mihomo Shutdown（附加要求 A）

`closeTun(sync=false)` 里 `p.close()` 排在 `stopSubExit()` 之后，而后者会进
`subout.Stop()` → `executor.Shutdown()`，日志停在 `Mihomo shutting down` 之后
能拖几十秒。**这期间 tun fd 一直开着、系统 VPN 的 0.0.0.0/0 路由仍然有效，
所有包塞进没有读者的 tun —— 界面「未连接」但整机上不了网。**

顺序不能简单调换（sing-tun 对着已关闭的 fd 读会刷 `use of closed file`），
所以加 2 秒看门狗兜底：超时就强制关 fd。正常运行不触发，无日志噪音。

顺带：`onRevoke` 和 `onDestroy` 都会调 `shutdown()`，日志里
`[app] 正常退出…` 每次成对两遍。加 `shuttingDown` 标志收敛（那是 CrashGuard
判断上次是否正常结束的唯一依据）。

### mihomo 内核升级评估（附加要求 B）

**v1.19.34 已是最新稳定版，没有可升级的更高版本。** `go list -m -versions` 与
`git ls-remote --tags` 两条路径互相确认，无更高 tag、无更高 alpha/beta。内嵌的是
`third_party/mihomo` 源码快照而非模块依赖，没有更高版本就没有升级动作。

---

## 0.2.86

0.2.85(88) 真机日志（2026-11-29 03:09 / 03:16 / 11:00）里的速度与断流问题。
这一版只动了两个根因 + 一处诊断，没有改用户没提的地方。

### 订阅 + 出口（赛风/OpenVPN）：连上几分钟后突然全断

日志铁证（L1 1900-1910 行）：

```
[psiphon] Psiphon 数据面通道已建立（tun@psiphon.ca），系统 tun 开始转发
[psiphon] 出口 178.128.53.5 (SG)，前置：订阅节点
…（几秒后）
[psiphon] Warning: operate tunnel error: xLqJVS7T: underlying conn is closed
[psiphon] Warning: tunnel failed: xLqJVS7T
[psiphon] Tunnels {"count":0}
```

`underlying conn is closed` 是**我们自己关的**。0.2.84 在
`probeFrontInBackground`（连接建立后跑的「后台带宽实测换前置」）末尾加了一次
`CloseAllConnections`（`DELETE /connections`），而出口（赛风/OpenVPN）的载体
就是一条经 mihomo 建的长连接 —— 一起被清掉了。

用户描述「切换 WARP 同一节点还可以正常使用」正好印证：WARP 前置不经过
mihomo，清连接碰不到它。

→ 后台换前置**不再清连接**。select 组切换只影响新建连接，已建立的连接继续
走旧节点直到自然结束，下一次重连自然用上新节点。出口启动**之前**那次切换
（`reselectFrontByBandwidth` ①）仍然清 —— 那时还没有隧道连接可断。

### 订阅 + 出口：只有几兆 / 几十 B（同一个根因的下半段）

日志里这一行就是全部答案：

```
[subout] 出口前置：「SG-trojan」已是最快（≈236 KB/s），不用换
```

出口自己不产生带宽：整条链路的上限就是这个前置节点的单流速度。而 236 KB/s
是**测速方法本身失真**量出来的，不是节点带宽：

| 环节 | 问题 |
|---|---|
| 测速源 | 三个源在真机上全灭：cachefly 返回 200 但读到 0 字节、tele2 超时、cloudflare TLS 直接 EOF。`downloadBps` 于是全返回 0 |
| 单流 | 链路 RTT ≈ 250ms，1.5 秒窗口只够 6 个往返，TCP 还在慢启动的 10→20→40 MSS 上爬 —— 量到的是「窗口/RTT」 |
| 无预热 | 建连 + 首字节 + 慢启动全算进平均值 |

本机实测（同一条订阅、同一个节点，`proof.ovh.net` 10 MB）：

```
1 流    3.4 MB/s  ( 27.8 Mbps)
2 流    6.8 MB/s  ( 55.5 Mbps)
4 流   13.6 MB/s  (111.1 Mbps)
8 流   27.1 MB/s  (221.9 Mbps)
```

完美线性 —— 单流完全被窗口钉死，跟节点带宽无关。

→ 三处一起改：
1. `proof.ovh.net` 提到 `speedURLs` 第一位（实测唯一可用的源）；
2. `PickByBandwidth` 改用 **8 流 + 500ms 预热 + 3s 窗口**；
3. 计时口径改成「各流实际耗时取最长」，不再固定除以窗口长度 ——
   10 MB 文件在 200 Mbps 上 0.4 秒就读完，固定除会把它算成慢节点。

本机实测 `PickByBandwidth` 4 个候选（16.7 秒，跑在后台）：

```
SG-vless 2   46994 KB/s（385.0 Mbps）
HK-vless     38524 KB/s（315.6 Mbps）
SG-vless     38039 KB/s（311.6 Mbps）
JP-vless     16928 KB/s（138.7 Mbps）
```

从 236 KB/s 到 385 Mbps，节点之间终于能真正排序。界面上的「测延迟」列表
仍走快速模式（20 个节点不能等 70 秒）。

### OpenVPN 出口：TCP 载体补 TCP_NODELAY

日志里节点是 `tcp/AES-128-CBC`（TCP 载体）。整个 openvpn 包里没有任何
`SetNoDelay` —— Nagle 会把「2 字节长度 + 包」里的小帧（PING / ACK / 重协商）
压住等 ACK。官方 openvpn 客户端在 TCP 模式下同样开这个选项。

> 注意：OpenVPN over TCP 本身有 TCP-over-TCP 的性能上限（内外层重传叠加），
> 同样条件下 UDP 节点会明显更快。这一条只能消掉「我们自己的」那部分损耗。

### 诊断：隧道 UDP socket 的实际缓冲进日志

「下行 700 兆、上行几兆」如果伴随 `snd` 很小，说明 `SetWriteBuffer` 一档都没
设上（Android 的 `net.core.wmem_max` 常常只有 1 MB 上下），而不是加密或
netstack 慢。现在连接成功时会打一行：

```
[engine] 隧道 UDP socket 缓冲 rcv=8192KB snd=4096KB
```

同时给 `SetReadBuffer` / `SetWriteBuffer` 补了 512K / 256K 两档 —— 原来只试
4M / 1M，两个都失败就一个字节都没设上。

---

## 0.2.85

0.2.84(87) 真机日志（2026-11-29 01:00）里的两个问题，其实是**同一个根因**：
`ws-opts.headers` 里同时出现了 `host` 和 `Host` 两个键。

用户描述：同一条订阅在电脑版 Clash 上 20 个节点只有一两个不通、延迟很低；
我们这边「只有三个节点有延迟，其他全部超时」。连上延迟最低那个节点后
「刚开始上传下载有数据，过一会都变成 0 了，所有网页无法打开」。换节点后能连上、
但速度慢。详见 [`docs/release-0.2.85.md`](docs/release-0.2.85.md)、
[`docs/pitfalls.md`](docs/pitfalls.md) 第 54 节。

### 订阅延迟测试 16/20 超时

根因不在网络，在 `patchTLSHost` 的键名大小写。订阅里写的是小写：

```yaml
ws-opts:
  path: /?ed=2560
  headers:
    host: abc.zey.kdns.fr     # 20 个节点全是小写
```

而 `patchTLSHost` 只查 `hdr["Host"]`（大写），判定「没配」后又补了一个
大写键，值取的是 `server` 原域名 —— 也就是**伪装域名**（mfa.gov.ua /
openai.com / cf.0sm.com …）：

```json
{"headers":{"Host":"mfa.gov.ua","host":"abc.zey.kdns.fr"}}
```

mihomo 的 vless 是 `for k,v := range Headers { Headers.Add(k,v) }`
（`adapter/outbound/vless.go`），`http.Header.Add` 会把两个键归一化到同一个，
取值退化成 `slice[0]` —— 而 **Go 的 map 遍历顺序是随机的**。2 万个样本实测：

```
正确（真实后端 abc.zey.kdns.fr）  606 次
错误（伪装域名 mfa.gov.ua）      4394 次   ← 87.9%
```

Host 一旦是伪装域名，Cloudflare 就把 WS 升级请求打回
`unexpected status: 403 Forbidden`。20 个节点每个独立抽一次签，按 87.9%
的失败率算，期望有 2.4 个节点能通 —— 用户看到的就是「只有三个节点有延迟」。

→ `patchTLSHost` / `normalizeTransport` 改为**大小写不敏感**匹配已有的 host 头
（`wsHeaderValue` 用 `strings.EqualFold`），已存在就不再补第二个键；
补值时**优先用 `servername`**，最后才退回 `server` 原域名 —— 对 CDN 反代节点
来说伪装域名从来不是正确的 Host。

本机实测同一条订阅（修复前 → 修复后）：

```
修复前：0/6 有响应，全部 An error occurred in the delay test
修复后：20/20 有响应，78ms ~ 1952ms（最快 HK 78ms）
```

### 连上之后过一会上下行归 0、网页全打不开

同一个根因的运行时表现。每次新建连接（网页的每个资源、每个 App 的每次请求）
都会重新走一遍 `Headers.Add`，也就重新抽一次宿命签。抽错就是 403，连接直接
失败；抽对就能传。所以现象是「刚开始有数据 → 过一会归 0」而不是「一直不通」：
第一批连接里侥幸抽对的把页面骨架拉下来了，后续资源全部 403。

→ 修掉双键后，真实流量连续 10 次新建连接（`DisableKeepAlives: true`，
每次都是全新握手）**10/10 成功**，见 `subout/live_traffic_test.go`。

---

## 0.2.84

0.2.83(86) 真机日志（2026-11-28 19:08）里的四个问题。其中「赛风连上打不开」
这一条是我 0.2.83 **修错了一次**的地方 —— 按「连接阶段等数据面回执」写，
会让健康的会话被判死重试三次，比原来的慢严重得多。详见
[`docs/release-0.2.84.md`](docs/release-0.2.84.md)、
[`docs/pitfalls.md`](docs/pitfalls.md) 第 53 节。

### 订阅导入 / 刷新节点很慢，FlClash 导入就能看到节点

日志 5277-5281 行：先完整拉订阅、解析 123 条、转 33 个域名，**最后**才说
「只用缓存，跳过订阅」。而且缓存 key 读写不一致（写用 `NodeCacheKey("sub",
subSources)`，`StartSubMode` 兜底用「节点名串」哈希），所以「命中缓存」其实是
碰巧走了另一条路。

→ `prepareSubNodes` 加 `fullList`：命中缓存直接返回、**不碰网络**（用
`*.invalid` 域名测过，零网络访问）。界面要全量的走 `PrepareSubNodesFull`。

### 订阅 + 赛风：连上、有流量，然后全打不开、上下行归 0

根因在 tunnel-core：tun 的承载通道（`tun@psiphon.ca`）拨号失败后
`NoticeWarning` 一句就 `return`（源码注释 `TODO: retry?`），之后 `getChannel()`
永久阻塞，tun 上的包全部丢弃。而 SOCKS 用的是另一条通道（`direct-tcpip`），
所以出口验证能过 —— 界面上一切正常。

关键修正：那条通道是**懒触发**的（有包才拨），连接阶段等不到回执。真机上两次
健康会话全程没有回执，唯一的失败回执出现在 `connecting -> connected` 之后。
→ 连接阶段只把关**已到达的失败回执**，其余放行；运行期由
`DataPlaneFailReason()` + 采样器立刻 `needRecover`，看门狗换前置重连。

读数归 0 是另一个根因：这条路上 `tn == nil && ovpn == nil`，`Counters()` 恒 0，
而 Psiphon 的字节统计只在会话结束时输出。→ 读 `/proc/net/dev`（主源，避开部分
ROM 对 `sysfs_net` 的限制）→ `/sys/class/net` 兜底，只统计 `tun*`。
出口叠加时不再用 mihomo 的 `/connections`（那只记「出口 → 前置」那一段）。

### 订阅 + OpenVPN：有延迟的节点全部连接失败

日志里三次失败同一句「没有选择 OpenVPN 节点」。订阅模式是「一次性 return」，
不经过 `connectLoop`，而 `setOpenVPNExit` 只写在 `connectLoop` 里 —— 引擎的
`openvpnIDs` 永远是空的。→ 在订阅分支里补选节点。修完后日志 5045-5092 行
真的连上了 `58.233.2.51 (KR)`，出口实测 939 KB/s。

### 连接比 FlClash 慢太多

两个来源都在「点连接」的阻塞路径上：一是上面第 1 条（无条件先拉订阅）；
二是带宽实测 —— `PickByBandwidth` 只能串行，4 个节点最坏 48 秒。
而且 `reselectFrontByBandwidth` 的 4 条分支**全部静默返回**，日志里连一行
「出口前置」都没有，之前根本分不清它跑没跑。
→ 有历史测速就同步挑（毫秒级）并**每支都留日志**；没有就先按延迟连上，
带宽探测甩到后台（`probeFrontInBackground`），测出更快的再换。

---

## 0.2.83

0.2.82 装到真机后（2026-11-28 14:48 日志）的六个问题。前四个是真 bug，
后两个是「按错指标做决策」——都属于只看代码看不出、必须对着日志才能定位的类型。

### 订阅模式：用一下就断流、谷歌打不开

日志 1084-1700 行全是同一句，而且同一时段只有「订阅出口[优选域名-49]」：

```
[mihomo] [TCP] dial 订阅出口 198.18.0.1:49560 --> 142.250.x.x:443
    error: 104.21.7.133:443 connect error: context deadline exceeded
```

`rankSubExit` 挑节点的依据是 `RankNodes` 的下载测速结果，而下载测速是在**切组
之后**跑的：测到 `Bps>0` 只能说明「那一刻、那个方向还能过一点数据」。CDN 前置
节点的典型故障是「测速瞬间通、随后 TCP 完全哑掉」（UDP/QUIC 还活着，所以看起来
不是死节点）。直接信 Bps 就切，等于把整条链路交给一个刚断的节点。

修法：切之前用 `probeSocksEgress` 发一次**真实 HTTP**，不通就依次试下一个（最多
3 个），全都不通就**保持当前节点不动**——至少它现在是通的。

### 订阅模式：断开重连连不上

连接流程每次都从第一顺位开始试，而第一顺位正是刚断的那个（日志里连续 5 次
`i/o timeout` 打同一个 IP），于是重连也连不上，只能手动换节点。

修法：新增失败记忆 `subFailed` + `markSubNodeFailed`，`preferResponsive` 把
TTL（10 分钟）内断过的节点**垫到最后**，后来验证确实能用的用 `clearSubNodeFailed`
撤掉——一次偶发抖动不该连累它 10 分钟。

### 订阅模式：手选节点根本不生效

日志里 6 次连接、6 次都是「手选节点已不在订阅里，改用自动选择」。缓存只存下载
测速最快的 5 个，用户点的第 6 个就被挤掉了。

修法：命中缓存后发现手选节点不在里面，就从 `prepared`（订阅完整清单）把它
**补回来并放第一位**——补的是完整配置，不是只补个名字（少了 server/uuid
mihomo 会直接解析失败）。

### 订阅模式 + 赛风：选日本节点连接失败

订阅前置下 tactics 下发 `InitialLimitTunnelProtocols=[INPROXY-WEBRTC-*]`，而
`TunnelProtocolSupportsUpstreamProxy` 的判据恰好把 in-proxy 全部剔除（它自己要
当传输层，不支持上游代理），候选从 410 掉到 14 再全部 `SkipServerEntry`。
WARP 前置是 410 个候选、`initialLimitTunnelProtocols=[]`——两行日志对照就是铁证。

修法：订阅前置时 `DisableTactics=true` + 显式 `LimitTunnelProtocols`（8 个
OSSH 族，全部支持上游代理）。WARP 前置不关 tactics（用单测锁住，见
`TestUpstreamProxyDisablesTactics`）。

### 订阅模式 + 赛风/OpenVPN：连上了但只有几兆

数据路径是 `系统 tun ← 出口 → 本地 SOCKS ← 订阅节点 → 目标`，**出口自己不产生
带宽**：整条链路的上限就是这一个前置节点的单流速度。而 `nodes` 是按**延迟**排的，
优选域名这类节点延迟 30ms、单流只有几百 KB/s。

出口模式下 `rankSubExit` 是不跑的（它测速会跟出口抢带宽），所以永远按延迟挑前置，
这个坑一直没被填上。

修法：新增 `reselectFrontByBandwidth` + `subout.PickByBandwidth`，出口叠加前先
按**带宽**挑前置。优先用已有的下载测速结果（缓存里就有），没有再现场测前 6 个
（每个 1.2s，最坏 8s）。赛风和 OpenVPN 共用这条路径。

### 换节点后旧连接还挂在死节点上

`mihomo` 的 select 组只影响**新建**连接。切到新节点之后，浏览器 / App / HTTP2
连接池里那些旧 TCP 仍然挂在上一个（已经死掉的）节点上，内核会继续往那条死链路
写——用户看到的是「刚换完节点还是打不开网页，要等半分钟甚至重连」。

（FlClash 的 `changeProxy` 也是这个套路：切完必调 `closeConnections` /
`resetConnections`。我们一直没做。）

修法：新增 `subout.CloseAllConnections`（`DELETE /connections`），所有切节点的
地方都跟着清一遍：`rankSubExit`、`switchVerified`、`rotateSubFront`、
`reselectFrontByBandwidth`。清理失败不算错误（内核可能在重启）。

### 赛风地区延迟：测完被清空、顺序不按延迟

`savePsiphonRegions` 原来直接覆盖，而 Psiphon 每次上报的集合会变（刷新 24 个、
连接时可能只报 22 个）——「连接一次」就把上次列表里有、这次没报到的国家从选择器
里抹掉，那些国家的延迟结果看起来就「没了」。

修法：落盘改为**只增不减**（合并旧列表）；界面侧新增
`filesDir/engine/psiphon-region-delays.json` 持久化 + 进页面读回，测完按
`ok / 未测 / 失败` 再按 `ms` 升序排列（测的过程中不排，否则行会跳）。

### OpenVPN 出口：延迟测试全部失败

37/37 全是 `read hard reset response after 0 retransmits: EOF`——`retransmits=0`
表示**第一包就 EOF**，不是超时。查 mihomo 日志发现 37 条流全部打在**同一个死
前置** `104.21.71.249:443` 上（临时内核的 select 组默认用 `proxies[0]`）。
对照 13:05 那批 98 个节点 54 个能握手，走的是 WARP 上游。

表面现象是「OpenVPN 节点全挂」，真凶在前置的选择上。修法见
`startSubCarrier`：`preferResponsive` 排头 + `probeSocksEgress` 真实验证 +
不通就换节点（最多 3 个），换到的节点还会被记住。

---

## 0.2.82

0.2.81 装到真机后的日志（2026-11-28 14:09）。两个问题都找到了确切原因，
而且都是**代码 bug**，不是网络：

### 延迟测试「点一下 1 秒内全部超时」

日志里 63 个节点全是一句话：

```
[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
```

`An error occurred in the delay test` 是 mihomo 在「URLTest 报错且 delay=0」时的
兜底文案，所以看不出真实原因。真正的原因在我们自己拼 URL 的代码里：

```go
probe := fmt.Sprintf("%s/proxies/%%s/delay?timeout=%d&url=%s",
    base, ms, url.QueryEscape(probeURL))
u := fmt.Sprintf(probe, url.PathEscape(name))   // ← 第二次格式化
```

第二次 `Sprintf` 会把已经转义好的 `%3A` / `%2F` 当成格式动词重新解释：

```
url=https%!A(MISSING)%!F(MISSING)%!F(MISSING)www.gstatic.com%!F(MISSING)generate_204
```

mihomo 拿到这个 url，`urlToMetadata` 直接报错 → delay=0 → 每个节点都**瞬间**
失败。所以是「点一下，1 秒内 63 个全部超时」，而不是真的在等网络。

修法：不再二次格式化，用字符串拼接 + `strconv`。

**本机用真实订阅验证过**（`go test -run TestLiveSubscriptionDelay`，用真实实现
`MeasureNodeDelaysStreamWith`）：修复后 24/63 能测出延迟（161–1051ms）。
剩下的确实是订阅里本身的坏节点 —— 死域名（`freeyx.cloudflare88.eu.org` 解析空
答案）、非 Cloudflare 的 IP（139.162.181.76 / 34.41.139.193 不承载这个 SNI，
TLS 直接被拒）、以及偶尔被 CF Worker 限流的。

### 连接成功但所有网页打不开

```
[mihomo] [DNS Server] Exchange ;app.market.xiaomi.com. IN A failed:
         all DNS requests failed, first error: ws closed: 1005
```

这条订阅的节点是 vless+ws 的 CDN 前置（同一个 Cloudflare Worker 的 63 个入口），
**不承载 UDP**。把 DNS 查询当 UDP 塞进 WS，服务端直接以 1005 关掉连接 ——
于是每个域名都解析失败，表现就是「显示已连接、网页全打不开」。
（本地实测：把 DNS 改成经节点的 DoH 也不稳，同一个节点回 403 / 502。）

改成 **fake-ip**：

- App 查 A/AAAA 时直接拿假地址（198.19.x.x），不发任何上游查询；
- 真正连接时 mihomo 把假地址还原成域名交给节点，**域名解析发生在出口侧**；
- 只有 DIRECT 规则里的域名和本地域名（`*.lan` / `*.local` 等，走
  `fake-ip-filter`）才用真实 DNS，且**直连**（不再 respect-rules）。

这也是 Clash for Android / FlClash 的默认形态 —— 安卓上没有 UDP 能力的节点
全靠它。`fake-ip-range` 用 198.19.0.1/16，避开 tun 自己的 198.18.0.1/30。

### 顺带

- 订阅节点域名的并发解析：10 路 / 4s → 16 路 / 3s（总上限 30s → 25s），
  导入订阅的等待时间明显缩短；
- 新增两个只在 `XEHN_LIVE=1` 时跑的真机复现测试（`subout/live_*_test.go`），
  下次可以直接拿真实订阅在本机跑延迟测试。

## 0.2.81

0.2.80 装到真机后的两份日志（2026-11-28 13:05 / 13:12）。订阅模式仍然是
0/63，连接也失败；另外确认了「订阅模式偷偷走 WARP」和「速度掉到几兆」的根因。

### 订阅延迟 0/63 + 连接失败：节点域名被国内 DNS 解析到死边缘

日志：

```
[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
…（63 个全同）
[subout] 订阅模式：当前节点不通，换下一个（2/3）…
```

`An error occurred in the delay test` 是 mihomo 在「URLTest 返回错误且 delay=0」
时的兜底文案，真正的错误被它吞掉了。对照电脑版 `subdelay.go` 的实测结论：

- 这条订阅的节点是 CDN 前置域名。**国内 DNS**（223.5.5.5 / 119.29.29.29）
  给回一个 Fastly 边缘（146.75.113.x）：TCP 能连上，但该边缘不承载这个 SNI，
  TLS 直接失败 → 每个节点都是 delay 0。
- 电脑版实测：`119.29.29.29 -> 146.75.113.242`（死路）、
  `1.1.1.1 -> 151.101.x.x`（可用，1349ms）。
- 更关键的是：mihomo 的解析器组**并行查询、取最快回来的答案**，不是按列表
  顺序。所以「国内打头、境外兜底」和「境外打头、国内兜底」在 mihomo 里是
  同一件事 —— 国内 DNS 一定赢。

修法（与电脑版完全对齐）：

| 位置 | 改成 |
|---|---|
| 宿主解析节点域名（`nodeDNSServers`） | 只留 `1.1.1.1:53` / `8.8.8.8:53`，**去掉国内** |
| 临时内核 `proxy-server-nameserver` | `1.1.1.1` / `8.8.8.8` |
| 正式内核 `proxy-server-nameserver` | `1.1.1.1` / `8.8.8.8` |
| 正式内核应用 DNS | `respect-rules: true` + `nameserver: 1.1.1.1/8.8.8.8` + 两条 `IP-CIDR` 把解析器钉到出口组 |

DNS 查询也不再走 DoH（日志里 `tls: handshake failure` / `unexpected EOF` 成片），
改用电脑版验证过的裸 UDP 53。

### 订阅模式还在走 WARP：刷新节点 / 握手测速 / 赛风地区

用户反馈第三次。之前只有「已连接」时测速才用订阅前置，**刷新 VPN Gate 列表
和赛风地区列表仍然建 WARP 隧道**。现在（对齐电脑版 `subscriptionCarrierConfig`）：

- 新增 `startSubCarrier`：起一个只有 mixed-port 的临时内核，把订阅节点当前置；
- 订阅模式下「刷新节点」经它抓 vpngate.net（`VPNGateFetchOptions.UnderlaySocks`），
  分类补证 / 节点延迟探测也经它；
- 订阅模式下「握手测速」没连接时也起它，不再建 WARP；
- 订阅模式下「赛风地区列表」经它叠加 Psiphon（`RefreshPsiphonRegions(subMode)`）；
- 界面把 `isSubscription` 作为参数传给这三个入口（`RefreshVPNGateNodes(subMode)`、
  `TestOpenVPNNodes(ids, subMode)`、`RefreshPsiphonRegions(subMode)`）。

### 赛风刷新节点要几分钟：随包铺入 Psiphon 种子数据

日志里赛风冷启动时 `CandidateServers count:0` → 必须下载 remote server list
（~320KB）→ 慢上游上 6.7s 只拿到 0 字节、EOF、重试 → 1m0s 超时。电脑版一直
带着一份预热好的 `core/psiphon-data`（datastore + 服务器列表），所以它秒开。

现在把这份数据随包放进 `assets/psiphon/seed/`，首次启动铺到
`filesDir/engine/psiphon/`（只在 datastore 不存在时铺一次，用户自己的更新优先）。
它来自电脑版的 psiphon.exe，版本可能不同：如果 `psi.Start` 报的是 datastore
打不开这一类错误，引擎会清掉种子重试一次（退回自己下载），不会因为一份预置
数据把赛风整个弄挂。

### 延迟结果「连接一次就清零」

`subDelays` 原来只在内存里，连接/切模式/重启进程后就没了，界面把「超时」
又显示成「未测」。现在落盘到 `sub-delays.json`（含 `-1` 超时），启动时读回。

### 速度只有几兆：端点速度相差 20 倍，以前是抽奖

同一条网络、同一份代码，两份日志的 WARP 上游吞吐：

```
0.2.79 03:33  1 流 ≈ 9708 KB/s   4 流 ≈ 17395 KB/s
0.2.80 13:12  1 流 ≈   16 KB/s   4 流 ≈   763 KB/s
```

差别只在**选到了哪个端点**，而 `Dial` 以前只取「第一个能过验证的」。
新增 `Options.MinSpeedBps` / `SpeedTries`：端点过验证后量一次 4 流吞吐，
低于地板就换下一个（赛风/OpenVPN 上游：1.5 MB/s × 2 个；普通连接：1.2 MB/s × 1 个），
全都不达标时回退到最快的那个（慢总比连不上强）。fd 模式没有进程内 netstack，
量不出来，直接放行。

## 0.2.80

这一版只处理两份真机日志（2026-11-28 03:33 / 11:06，0.2.79）里的失败项，
每一条都能在日志里指到具体行。

### 赛风地区测延迟：27 个地区全部 `no active tunnels`

日志：

```
[psiphon] 8.6.112.73:2408 握手成功，验证出口…
[psiphon] 警告：隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用
[psiphon] 地区测速 1/27：NL 失败：隧道建立超时：psiphon.(*Controller).Dial#1405: no active tunnels
…（27 个地区全同）
```

根因是两层：

1. **上游只通了 TCP 就被判「可用」**。宽松口径（`fetchReason`）是为了不误杀
   「单流冷启动慢、多流其实能跑」的端点，但拿它当 27 条 controller 的载体时，
   它连 Psiphon 的服务器列表都下不完 —— 所有 controller 都没有隧道。
   新增 `Options.RequireEgress`：严格口径下只通 TCP 不算通过，窗口也从 2.5s
   放宽到 6s（宁可多等，不误杀）。赛风上游、地区测速上游、VPN Gate 抓取上游
   全部打开它。
2. **每地区 10s 预算太短**。正常连接的 `readyTimeout` 是 25–60s，测速只给 10s，
   建不起隧道是必然。改成并发 3 路 × 每地区 22s × 总预算 150s，并且
   **只测延迟、不测下载速度**（用户要求）：
   - 就绪后在隧道里量 4 次 TCP 往返、取中位数（第一次丢掉），
   - 「连上了但测不出速度」不再算地区失败（这正是 27 个地区被判死的原因之一），
   - 界面只显示 `182ms`，不再显示速度；按钮改名「测延迟」。

另外加了一道兜底：地区测速的上游如果拿不到出口 IP，会拆掉重建一次
（`openRegionUnderlay`），而不是带着半死上游把 27 个地区全跑一遍。

### 订阅模式延迟测试 0/63：三个原因叠在一起

日志：

```
[subout] 订阅模式：可用节点 63 个（14 个域名转 IP，49 个留给内核解析）
[subout] 测延迟 2/63：优选域名-14 超时
…（63 个全超时，两轮都是 0/63）
[subout] 诊断：内核 REST API 正常，但所有节点都没响应（节点不通）
```

1. **宿主 DNS 解析被一个 8s 的 ctx 饿死**（`ResolveNodeServers`）：63 个节点
   串行解析、共用一个 8s 预算，前 14 个用光之后剩下的全部 `deadline exceeded`
   —— 这就是「49 个留给内核解析」的来源。而那 49 个交给内核时，内核的 DNS
   在这条网络里同样不通。现在改成每个域名独立 4s 超时、10 路并发、30s 总上限。
2. **单节点 5s 超时 + 24 并发**：Cloudflare 前置节点首包要走 DNS+TCP+TLS+WS，
   连接日志里实测要 20s 才握上手；24 条握手同时在手机网络上跑还会互相抢带宽。
   改成第一轮 10s / 并发 8，失败的再补测一轮（15s + 备用目标
   `cp.cloudflare.com/generate_204`），把「慢」和「死」分开。
3. **失败没有原因**：mihomo 的 `/proxies/{name}/delay` 失败时返回 HTTP 504 +
   `{"message":"..."}`，旧代码只看 `delay` 字段，日志里只剩「超时」。现在把
   message 读出来写进日志（前 6 条），全灭时诊断行会直接给出第一条原因
   （`dns resolve failed` / `tls handshake failed` / `dial timeout` 一眼可分）。

临时内核（TUNFD=0）的节点域名解析器也改了：国内 UDP 打头、DoH 兜底。
临时内核没有 tun，DoH 只能直连，而这条网络里 `1.1.1.1:443` 是
`tls: handshake failure`、`dns.google` 是 `unexpected EOF` —— 把两个必死的
解析器排在前面，每个节点都要先等它们失败。正式内核（有 tun）仍然 DoH 优先。

### 订阅模式 + 赛风 / OpenVPN：前置节点不再「一次失败就整轮失败」

日志：

```
[subout] [openvpn] 节点 112.144.29.173:995 第一次握手失败（…context deadline exceeded），换路重试一次…
[subout] [openvpn] OpenVPN 上游：订阅节点（本地 SOCKS 127.0.0.1:40041，不建 WARP）
[subout] 节点 kr-112.144.29.173-995 失败：…context deadline exceeded
```

「换路重试」换的只是 OpenVPN 节点，前置订阅节点还是同一个死节点
（`优选域名-01`），所以第二次必然还是超时 —— 日志里「试了 1 个 OpenVPN 节点
都失败」正是用户钉死了一个出口节点的情况，连换节点都没得换。现在：

- `OpenVPNOptions.OnRetry`：同一个节点重试之前先换前置（`subout.SwitchGroup`
  切到下一个订阅节点），用户钉死节点时也能换路；
- OpenVPN 出口每换一个节点之前也先轮换前置（`rotateSubFront`）；
- 赛风出口失败同样轮换前置（最多 3 个前置），而不是拿同一个死前置把预算烧完；
- 订阅模式的 OpenVPN 握手预算 4s → 8s（两跳链路上 4s 太短，节点测速那条路
  本来就是 12s）。

### 首页出口信息显示成前置节点（看起来像「前置还是 WARP」）

日志：OpenVPN 出口实际是 `112.150.223.49 (KR)`，首页却显示
`104.28.156.124 (SG) · Cloudflare WARP` —— 因为出口信息统一经 mihomo 的
mixed-port 查，那条路走的是**前置节点**。现在订阅模式 + 出口时直接用出口隧道
在隧道内实测的出口（`SubEgressInfo`），只有纯节点模式才经前置查。

另外：订阅模式已连接时，「OpenVPN 节点 → 握手测速」也改走订阅节点前置
（`ProbeOpenVPNSpeedViaSOCKS`）。以前它固定建一条 WARP 上游去测，测出来的
结论和用户随后连接走的链路无关 —— 日志里成片「经 WARP 连接节点失败:
context deadline exceeded」，而同一节点经订阅前置是能连的。

### 刷新 VPN Gate 连试三次全失败

日志：

```
[vpngate] 8.35.211.142:2408 握手成功，验证出口…
[vpngate] 警告：隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用
[engine] 刷新节点失败: … Get "https://www.vpngate.net/api/iphone/": context deadline exceeded
```

同一条半死上游连试三次。现在抓取失败会**换一个端点重建上游再试一次**
（第二轮不再用 last-endpoint 缓存），并且抓取上游也开 `RequireEgress`；
刷新彻底失败时清空端点缓存，下一次不会又从那个坏端点开始。

### 应用 DNS 全失败时没有兜底

`[mihomo] [DNS Server] Exchange … failed: all DNS requests failed`（两条 DoH 都
`tls: handshake failure` / `unexpected EOF`）→ 表现是「显示已连接、App 全部解析
不出域名」。正式内核的 `nameserver` 补了国内 UDP 兜底（`223.5.5.5` /
`119.29.29.29`）：宁可最后泄漏一次查询，也不能让整台手机没有 DNS。

### 界面

- 地区弹窗：按钮「测延迟」、只显示毫秒；
- OpenVPN 节点测速：引擎忙时不再开新一轮，也不再写「本轮 0/N 个已测」把上一轮
  进度清零（日志里这行连刷十几次）。新增 `Engine.LongTaskRunning()` 给界面查。

## 0.2.79

**订阅模式测延迟：转圈 + 测一个显示一个**

以前点「测延迟」：界面只有一行静止的「测试中…」，要等**整组**测完（63 个节点
15–20 秒）才把结果一次性刷出来，看起来像卡死。

原因在实现方式：走的是 mihomo 的 `/group/{组名}/delay` —— 一次请求、内核内部并发，
但它**只有全部节点都测完才返回一个 map**，中途没有任何可显示的东西。

- 引擎改成**逐节点流式**探测（`subout.MeasureNodeDelaysStream`，并发 24、
  单节点 5s）：每测完一个就写回瞬态表并打一行
  `测延迟 12/63：<节点名> 320 ms`；
- 界面每 400ms 读一次节点列表（IO 线程读、主线程赋值），所以数字是**一个一个**
  填上的；还没轮到的那行显示「测试中…」，测完显示 `xxx ms` / `超时`；
- 加了转圈动画：订阅区标题旁与「测延迟」按钮内各一个 `CircularProgressIndicator`，
  进度文案跟着日志走（`测延迟 12/63：…`）；
- 测试进行中**不重新排序**（`subNodeListJSON` 看 `subDelayTesting` 标志）：否则
  每 400ms 一次重排会让正在看的行不停跳。测完再按延迟升序排一次，一次归位。

单测：`subout/delay_stream_test.go` 用假 controller 断言「每个节点都回调一次」、
「delay=0 / HTTP 500 → -1」、「300ms 的慢节点必须最后回调」（改成攒齐一起返回
这条会先炸）。

## 0.2.78

**mihomo 内核升到 v1.19.34**（对齐 FlClash 0.9.4 的 `libclash.so`：go1.27.1 +
v1.19.34；我们原来停在 v1.19.32）。连带升级 sing/sing-tun/mipstack/tls/tfo-go/utls。

### 订阅模式闪退（SIGABRT）＝ tun fd 有两个主人

真机 tombstone（2026-11-25 12:21:41）：

```
Jcom.xiaohe.vpn  SIGABRT  fdsan: failed to exchange ownership of file descriptor:
fd 190 is owned by ParcelFileDescriptor 0xf07198a, was expected to be unowned
```

`fd 190` 就是这次订阅模式建的 tun。mihomo 的 sing-tun 把 `tun.file-descriptor`
当自己的 fd，`Stop()` 时直接 close；而同一个号归 Kotlin 的 ParcelFileDescriptor
所有并带 fdsan owner tag。内核把号回收复用之后，下一次 ParcelFileDescriptor 操作
就撞上「这个号已经有主」→ abort（Java 层 try/catch 抓不到，只能闪退）。

修法：交给内核的必须是**裸 dup(2)** 出来的副本（`engine/tunfd_unix.go`）。
dup 出来的新号**没有 owner tag**，内核关它不会留脏标记，之后号被复用也不炸。
不能用 `detachFd`（那条路会把 tag 留在号上 —— 0.2.7x 之前的 fdsan 就是这么撞的）。

### 订阅节点「解析成功但永远连不上」＝ 我们把 IPv6 写进了 server

真机日志里 570 行：

```
[TCP] dial 订阅出口 … error: [2606:4700:4700::8c37:4602]:443 connect error:
      dns resolve failed: ip version error
```

`LookupHost` 同时返回 A 和 AAAA，旧代码直接取 `ips[0]`。把 IPv6 写进节点 `server`
之后，mihomo 拨号问的是 IPv4 → `ErrIPVersion`（component/resolver/resolver.go），
而手机根本没有 v6 路由。63 个节点共用同一个 v6 前置域名 → **全线连不上**，
延迟测试只剩 5 个有响应。

- `ResolveNodeServers` 改为 **有 IPv4 必选 IPv4**（`pickV4First`）；
- 订阅直接给 v6 字面量、而本机没有 v6 路由时，**提前丢弃**并计数
  （「丢弃 N 个仅 IPv6 节点」），而不是让它在每一轮测试里刷超时；
- `ResolverHook` 的 `LookupHost` 结果同样按 v4 优先。

### 节点域名解析全部超时 ＝ 用了被墙的 DNS

真机日志里 `[DNS] xxx --> []` 出现 54 次：`proxy-server-nameserver` 是
`8.8.8.8/1.1.1.1` 的 UDP 53，这条网络里被墙。FlClash 的 `default-nameserver`
默认就是 223.5.5.5（它 UI 文案明写「如 223.5.5.5, tls://1.1.1.1 …」），同一个
内核在它那里能用，差别只在这份配置。

- `default-nameserver` / `proxy-server-nameserver`（**节点域名专用**）= 国内可达
  DNS 打头（223.5.5.5 / 119.29.29.29），境外 DNS 兜底；
- 应用 DNS（被 `dns-hijack any:53` 接住）改为 **经节点组的 DoH**
  （`https://1.1.1.1/dns-query#订阅出口`），既不泄漏也不受墙内 53/443 封锁影响
  （`#组名` 是 mihomo 的 URL fragment 语法，已用真实解析器在单测里验证）；
- 引擎自带的 `ResolverHook`（拉订阅时用）也从固定 1.1.1.1 改成同一个顺序。

### 「什么都很慢」＝ 每轮都先烧 80 秒在 awg 上

真机日志：awg 的 28 个候选全部「握手成功、数据面不通」，然后 wg 再 20s，
最后 masque 一次就通；但下一轮（刷新节点/测速/Psiphon/OpenVPN）又从 awg 开始。

- 记住**上次成功建起上游的协议**（`lastGoodUnderlay`），下一轮先试它；
- Psiphon 的上游协议表补上 masque / masque-h2（原来只到 awg 就结束，
  在这张网里 masque 常是唯一能过的）。

### 「不允许误杀节点」

- 隧道内验证按 **TCP 是否真的连上** 判定：SYN-ACK 回来就说明数据面在双向转发，
  只是这 2.5s 窗口里 HTTPS 没跑完 —— 真机诊断正是
  `1 流 ≈ 0 KB/s，4 流 ≈ 292 KB/s`（单流冷启动十几个字节都下不来）；
  现在判为可用并写一行警告，不再把成片能用的端点判死；
- 两个 trace 端点改成**并行**（以前串行各分一半预算，第一个超时就把时间吃光）；
- OpenVPN 节点握手测试单节点预算 7s → **12s**：上一版 7s 的失败原因一半是
  `read hard reset response after 6 retransmits`（还在重传就被我们掐了），
  而唯一成功的节点握手用了 4516ms。

### 订阅连接优先用「刚测出有响应」的节点

真机日志：先测延迟得到「5/63 有响应」，再点连接却按订阅原始顺序挑了前 3 个
（全是上面那批 v6 死节点），白试 55s。现在没有 rank 缓存时用内存里的
`subDelays` 把有响应的节点排到前面（只重排、不丢节点）。

## 0.2.77

**按 `android-audit-2026-11-25` 逐项排查后的修复**（每条都先核实再改；报告里两处
前提不成立的已标注，没有照着改）

### 账号注册被墙 → 硬失败，且把还能用的缓存删了

`LoadOrRegisterAccount` 旧逻辑：缓存超过 14 天 → **直接删文件** → 去注册 → 注册被墙
（`api.cloudflareclient.com` 国内常超时）→ 硬失败。等于「缓存过期 + 注册被墙 = 彻底
连不上」，而且那个凭据往往还能握手。

- 过期的账号**不再删除**，先留着；注册失败时回退用它继续连接，并写日志说明
  「注册被墙或超时，改用本地旧账号」；
- 只有「既没缓存、也注册不了」才报错；
- 真的失效时仍由既有机制兜底：连续两次账号相关失败会删缓存，下次自动重新注册。
- 单测：`account_test.go`（过期不删、有效判 fresh、缺文件、喂入 JSON 不联网）。

### §5「分享链接 path/host 留在顶层」——**在 Android 上不成立**（有测试为证）

报告推测 Android 也有 Windows 1.1.34 那个「WS 参数没折进 ws-opts」的 bug。核实结论：
**不成立**。`convert.ConvertsV2Ray`（mihomo v1.19.32 `common/convert/v.go` 的
`handleVShareLink`）自己就把 `?type=ws&path=/ws&host=x` 折成
`ws-opts.path` / `ws-opts.headers.Host`，顶层不会残留 `path`/`host`。
新增 `transport_test.go::TestVLESSWSFoldedByConverter` 把这件事锁住（换成别的解析器
或升级 mihomo 改变行为时会立刻失败）。

仍然加了**防御性** `normalizeTransport`：Clash YAML 订阅里若出现扁平 `path`/`host`
（非标准写法，mihomo 会静默忽略），折进 `ws-opts`/`h2-opts`/`grpc-opts`；
已有嵌套配置时只补缺、绝不覆盖。顺带保证它跑在 `patchTLSHost` 之前。

### `dnsGuard` 关闭时 DNS 没有任何路由保证 → 黑名单模式下必然解析失败

路由只在 `dnsGuard=true` 时补 `/32` 主机路由。黑名单模式只抓规则里写 `proxy` 的网段，
公网解析器（1.1.1.1/8.8.8.8）不在其中 → 查询从物理网卡出去 → 墙内被丢 →
「VPN 图标亮着、域名全解析不出来」。现在**不管防泄漏开没开**都给解析器加主机路由
（这是功能正确性，不是隐私选项），日志分开写清楚。

### 页面卡：日志列表每次发布复制两次全量 + 每秒一次无意义重组

- `LOG_KEEP` 5000 → **300**（界面只显示 40 行；完整日志在文件里，一行不丢）；
- 日志改用 `ArrayDeque` 环形缓冲，发布时只 `toList()` 快照**一次**（旧实现
  `logs + batch` 再 `takeLast` 是两次全量复制）；
- 「分享/导出日志」改成**读文件全量**（`VpnLog.readAll`），不再只导出界面那一段；
- `refresh()` 按 `statusJSON` 原文去重：引擎 2 秒才采样一次、首页按秒轮询，
  一半调用拿到的是同一份 JSON，以前照样整页重组一次；
- 设置页 `collectAsState` → `collectAsStateWithLifecycle`（后台停止收集）。

### JNI 边界 panic = 进程直接 abort

Go 的 panic 穿过 JNI 不会变成 Java 异常，只会让进程消失（crash.log 里连 Java 栈都没有）。

- `Connect` / `Disconnect` / `StatusJSON` / `Logs` 四个导出入口加 `recover`，转成
  error / 合法 JSON；
- 连接那条 goroutine 单独兜：panic 时关后端、状态转到 `error`，日志打完整栈。

### 报告里核实为「本来就对」的三项（未改动）

| 项 | 结论 |
|---|---|
| §1.2 A 端点扫描兜底 | **不适用**：端点池是内置静态表（`warp/pools.go` 14×/24，每次抽 28 个），不依赖 Cloudflare 扫描接口，不存在「扫描为空」 |
| §1.2 C MTU/IPv6 | 两条建 tun 路径都按 `v6OK = mtu >= 1280` 判断（`IPV6_MIN_MTU`），无遗漏分支 |
| §2.3 mihomo `inet4-address` | 仍是显式 `198.18.0.1/30`（`subout/config.go:163`），未被覆盖 |
| §2.4 补集路由完整性 | 用等价实现跑了性质检查：`covered == 2^32 - 排除量`、与排除段无交集，全通过 |
| §4.2 C `onRevoke`/`onDestroy` | 都走 `shutdown()`：invalidateConnect + disconnect + setVPNState(false) + closeTun + stopForeground，无残留 |

### 未做（需要真机，报告 P0 项）

`filesDir/logs/vpn.log` / `crash.log` / `adb logcat -b crash` 没取到 —— 本轮构建机上
`adb devices` 为空。闪退根因仍待这两份文件；代码里的 panic 面已按 §4.2 A 兜住。

## 0.2.76

**OpenVPN 出口「每个节点都没有真正转发流量」的根因：我们把自己排除出了 VPN**

0.2.74 为了修 mihomo「自己抓自己」，给**三条**建 tun 的路径都加了
`addDisallowedApplication(自身包名)`。订阅模式确实必须这么做，但 WARP / Psiphon /
OpenVPN 的每一条出站 socket 本来就在创建时 protect 过了，排除自身没有任何收益，却把
「宿主栈 = 隧道」这个前提推翻了 —— 出口验证（宿主栈的一次普通 HTTPS）变成直连，墙内
`1.1.1.1` 直连必超时，于是**每个节点**（含用户钉死的固定节点）都被判成
「没有真正转发流量」。真机日志里同一批节点测速是 7.1 MB/s，却连一个都连不上。

- `excludeSelf` 只在 `s.isSubscription` 时调用（进程内 mihomo 没有 protect 钩子）。
  附带修好：首页延迟探测不再误判「出口不可达」（订阅模式 + OpenVPN 出口原本每 5 秒
  被看门狗断开重连一次）、本地代理 / 局域网共享不再变成直连泄露。
- OpenVPN 出口改**两段验证**：
  1. `verifyOpenVPNInBand`：临时 gVisor netstack 当 tun（不经系统路由）拨一次 trace，
     证明节点在转发 IP 包，并拿到真实出口 IP/属地；
  2. 建 tun 起泵后再做**端到端复核**，复核前先用 `hostStackInTun()`（connect 一个 udp
     socket 看源地址，不发包）确认「宿主栈真的会进隧道」；不进就跳过并写清原因，
     绝不拿直连结果当出口证据。
- 失败日志带包泵计数（`本机发包 X B，节点回包 Y B`）：上行 0 = 内核没送进 tun；
  有上行没下行 = 节点/隧道的问题。两种以前在日志里一模一样。
- fd 模式的出口验证也加同一道判据：拿不到证据时**不给出口 IP**（界面显示「获取中」），
  而不是把本机 IP 当出口 IP 显示出来。
- 健康守护：宿主栈不进隧道时，延迟探测不再参与「出口不可达」的判定（只用隧道流量）。

**每条连接白建一次 tun：MTU < 1280 的接口不能配 IPv6 地址**

```
[vpn] 第 1 次 establish（1/4 保留地址 + v6，MTU=1160）→ establish 失败（Cannot set address）
[vpn] 第 2 次 establish（2/4 保留地址，不带 v6）      → 成功
```

不是「上一个接口残留了同一个地址」，而是内核硬约束 `IPV6_MIN_MTU = 1280`：OpenVPN
出口 MTU 1160、MASQUE 走 v6 传输时 1160，在这两种接口上 `addAddress(v6)` 必然 EINVAL，
整个 establish 一起失败。现在按 `mtu >= 1280` 决定要不要配 v6（并写日志说明）。
顺带修掉：`s.ipv6=true` 时旧代码只给一组带 v6 的候选、失败后没有回退 —— 开了 IPv6 的
OpenVPN 出口 / MASQUE-v6 **100% 连不上**。

**其他**

- 订阅模式不再硬要求「物理网卡名」：`interface-name` 在 0.2.75 已经去掉（非 root 的
  SO_BINDTODEVICE 是 EPERM），拿不到网卡名只写日志，不再让整次连接失败。
- 状态机允许 `error → stopping`：连接失败后收尾不再刷
  `Disconnect: session: 状态 error 不能转到 stopping`。
- 日志发布合并（120ms 一批）：一次连接会连着吐几十行，旧实现是**每行**复制 5000 行
  列表 + 重新解析一次 statusJSON + 让所有读日志的界面重组一次，是 ANR 的诱因之一。
  落盘仍是逐行同步写，行数一行不丢；导出的日志包含未发布的最后几行。

## 0.2.75

**「能连接但无法上网」的根因：mihomo 的 tun 本机地址与 VpnService 不一致**

mihomo 的 tun 在 fd 模式下**不读 fd 上的地址**，默认 `inet4-address: 172.19.0.1/30`；
而 `WarpVpnService` 给订阅模式建的是 `198.18.0.1/30`。gvisor 收到「发往
198.18.0.1」的包时发现不属于自己的地址，直接丢弃 —— 表现就是：连接成功、
（假）验证通过，但所有 App 一个字节都上不了网。

修法：`BuildConfig` 的 tun 段显式写 `inet4-address: ["198.18.0.1/30"]`，与
`WarpVpnService.SUB_TUN_V4` 完全一致。已用本机程序确认生成的 YAML 带
`inet4-address: - 198.18.0.1/30`。

**同时修掉两处被「排除自身」放大的问题**

- **去掉 `interface-name`**：上一版让 VpnService 排除自身包名后，内核出站已经
  天然直连，不需要绑定网卡；而 mihomo 的实现走 `SO_BINDTODEVICE`，非 root 的
  Android 上直接 EPERM —— 留着只会让节点出站失败。`BuildConfig` 不再要求
  Interface 非空。
- **出网验证改走 mixed-port**：排除自身后 Go 的 socket 是直连的，直接请求
  gstatic 只能证明「本机能上网」，会造出「显示已连接、App 全打不开」的假阳性。
  现在验证走 `socks5://127.0.0.1:<mixed-port>` → 组 → 节点，是真正的端到端。

## 0.2.74

**「有延迟却连不上」的根因：mihomo 的出站被自己的 tun 抓走（自己抓自己）**

订阅模式的 tun 由 VpnService 建立，而 mihomo 内核跑在**同一个进程**里。之前
VpnService 没有把自身包名排除，于是 mihomo 连订阅节点的 socket 也被路由进
tun → 又回到 mihomo 自己 → 死循环。表现完全吻合用户反馈：
- 测延迟的临时内核**没有 tun**，能正常连节点 → 显示有延迟；
- 正式内核**有 tun**，出站回环 → 「选中有延迟的节点，一连接就失败」。

修法：`WarpVpnService.excludeSelf()` —— 建 tun 时
`addDisallowedApplication(packageName)`（分应用「仅代理所选」模式除外）。三条
建 tun 路径（普通订阅 / OpenVPN 出口 / Psiphon 出口）全部加上。mihomo 官方没有
Android 的 protect 钩子，`interface-name` 走 SO_BINDTODEVICE 在非 root 上又是
EPERM，所以这是唯一可行解。

**延迟测试对齐电脑版最新结论（subdelay.go 2026-11-21 23:00）**

- **DNS 只用境外解析器** `8.8.8.8 / 1.1.1.1`，**去掉国内 fallback**：
  电脑版实测注释 —— 119.29.29.29 会把 CDN 前置域名解析到 Fastly 边缘
  `146.75.113.x`，该边缘 TCP 能连、**TLS 握手必失败**，于是整份订阅的节点在
  握手前全部超时；1.1.1.1 解析到 `151.101.x.x` 才可用（实测 1349/1657ms）。
  这条同时影响临时内核（`nameserver`）和正式内核（`proxy-server-nameserver`）。
- 临时内核加 `use-hosts: false`；`proxy-server-nameserver` 与电脑版一致。
- **等 REST API 就绪再测**（`waitController` 轮询 `/version`，最多 5s），
  替代盲等 400ms —— 内核启动耗时随节点数变化，太早请求就是 connection refused。
- 上一版已加的「超时不再显示成未测」「协议白名单放宽」「解析失败保留域名」
  保持不变。

## 0.2.73

**「17 个节点只有 1 个有响应」的根因：宿主预解析节点域名，失败的整批丢弃**

日志（`xhwarp-log-20261121-210413.txt`）：

```
[subout] 订阅「123」：Clash 订阅：共 125 条，可用 63 条
[subout] 订阅模式：1 个订阅源，可用节点 17 个（17 个域名转 IP，46 个解析失败…）
[subout] 节点延迟测试完成：1/17 个节点有响应
```

墙内宿主 DNS 解析节点域名：46 个失败被**直接丢弃**，剩下「解析成功」的 17 个
IP 里有相当一部分是**污染结果**（连不上）—— 所以只剩 1 个有响应。

对照电脑版 `subdelay.go`：临时内核 `mode: direct`、`log-level: error`、
`unified-delay: true`、`tcp-concurrent: true`、`nameserver: [1.1.1.1, 8.8.8.8]`（UDP）、
`proxy-server-nameserver: [1.1.1.1, 8.8.8.8, 119.29.29.29]`、测速 URL
`https://www.gstatic.com/generate_204`、单节点 5000ms、先组调用再 16 并发回退。
关键点：**它从不预解析节点域名**，交给内核在拨号时用 `proxy-server-nameserver` 解析。

本版对齐：

- `ResolveNodeServers(proxies, keepUDP)`：解析成功 → 换 IP（省一次解析）；**失败 →
  保留域名**交给内核，不再丢节点。订阅模式 `keepUDP=true`，hysteria2 / tuic /
  wireguard 全部保留（只有 WARP 前置的 SOCKS 桥才必须跳过 UDP 协议）。
- `BuildConfig` 两个 DNS 分支都加 `proxy-server-nameserver`
  （223.5.5.5 / 119.29.29.29 / 1.1.1.1）：节点域名直连解析，不进 tun。
- 协议白名单放宽：新增 hysteria(v1) / anytls / ssr / snell / ssh / mieru
  （订阅 125 条只「可用 63 条」的原因之一）。坏节点由 mihomo 自己跳过。
- 测速 URL 改 `https://www.gstatic.com/generate_204`（电脑版同款，防运营商
  HTTP 劫持把「非 204」当成失败）。
- 组测速总超时按节点数放宽（≤20：8s，≤60：15s，更多：20s），避免上百节点
  并发时成批「假超时」。
- **区分「超时」与「未测」**：新增瞬态延迟表 `subDelays`（含 -1），节点列表
  直接读它；以前超时节点没进 rank 缓存，界面一律显示「未测」。

## 0.2.72

**延迟测试全部超时的真正根因：临时内核的 DNS 是境外 DoH**

日志（`xhwarp-log-20261121-203313.txt`）第 65 行：

```
[mihomo] re-creating the http client due to requesting https://1.1.1.1:443/dns-query:
  Get "https://1.1.1.1:443/dns-query?dns=…": context deadline exceeded
```

临时内核（TUNFD=0）**没有 tun 承载 DNS**，只能直连；而 1.1.1.1/8.8.8.8 的 DoH
在墙内超时 → 测速域名 `www.gstatic.com` 解析不出来 → `/group/delay` 返回
`HTTP 504: all proxies timeout` → 所有节点「未测」。

修法：`BuildConfig` 按 `TUNFD` 分开配 DNS ——
- 正式内核（有 tun）：保持境外 443 DoH（查询进 tun → 节点 → 境外解析）；
- 临时内核（TUNFD=0，测速用）：用国内可达的 UDP DNS（223.5.5.5 / 119.29.29.29）直连。

已在本机验证：临时内核起内核 + `/group/delay` 不再出现 DNS `context deadline exceeded`。

**UI（按用户截图要求）**

- **订阅多选**：点订阅卡打蓝色勾；没选 = 显示全部订阅的节点，选 N 个 = 只显示
  这 N 个订阅的节点（`subActiveIds`，旧单选值自动迁移）。
- **节点分组可折叠**：点分组标题折叠/展开（默认展开，右侧箭头指示）。
- 订阅卡「⋮」菜单补齐：**延迟测试**、**隐藏无效节点**（按订阅生效，测过超时的
  节点不再显示）、刷新节点、**编辑**（不再叫「编辑分组」）、删除。
- 节点行副标题只显示协议类型（不再重复订阅名，分组标题已有）。
- **删除模式页所有说明性文字**（模式副标题、出口说明、WARP 模式提示等）。

## 0.2.71

**订阅「看不到节点」的根因：只认 Clash YAML**（日志 `xhwarp-log-20261121-200516.txt`）。

- 日志 `cannot unmarshal !!str \`dmxlc3M...\``：订阅内容是 **base64 的 vless 链接
  列表**（`dmxlc3M` = base64 的 "vless"），不是 Clash YAML。以前解析直接失败，
  所以「无法更新订阅、看不到节点」。
- `ParseClash` 重写为多格式解析（按顺序）：
  1. Clash YAML（`proxies:`）；
  2. base64 包裹的 Clash YAML；
  3. URI 列表订阅（vless / vmess / ss / trojan / hysteria2 / tuic …，可能整体
     base64）—— 用 mihomo 自带的 `convert.ConvertsV2Ray`，与 mihomo 客户端一致；
  4. **age 加密配置**（`-----BEGIN AGE ENCRYPTED FILE-----` / 二进制 age），
     用导入时填的 age 私钥解密后再解析。
  新增单测 `TestParseSubscriptionFormats` 覆盖这四种（含 age 加解密往返）。
- 新增 `subout.ParseSubscriptionWithSecret(buf, ageSecret)`；订阅源结构加
  `ageSecret`；引擎按订阅源各自的私钥解析。
- 导入对话框按 FlClash 改：**名称 / 链接 / age 私钥（可选）**，删除「分组」
  字段（用户指出这是我们自己加的、图片里没有）；订阅卡第二行只显示「远程」/「本地」。
- 手动导入的「链接」不是 http(s) 时按**内联内容**处理（base64 节点列表 /
  vless:// 单节点 / age 加密配置），不再直接拦掉。
- 解析失败会给出具体原因（哪种格式都不匹配 / age 缺私钥 / 解析错误详情）。

## 0.2.70

**根因修复：节点延迟测试一直 0 响应**（用户日志 `xhwarp-log-20261121-112123.txt`）。

- 日志里 mihomo 起来了（`Mixed proxy listening`），但**从来没有**
  `RESTful API listening` —— `subout.Start` 用的是 `executor.ApplyConfig`，
  它的注释写明 "dispatch configure to all parts **without ExternalController**"：
  REST 控制器根本没启动，`/proxies/{name}/delay`、`/group/{name}/delay`
  全部 connection refused，所以每次都是「0/N 个节点有响应」且几秒就"完成"。
  改成 `hub.ApplyConfig(cfg)`（= applyRoute + executor.ApplyConfig），API 才会监听。
  已用本机程序验证：修复后日志出现 `RESTful API listening at: 127.0.0.1:xxxx`，
  `/version` 可达，`/group/订阅出口/delay` 正常返回。
- **测速改为「一次请求 + 内核并发」**（与 FlClash / Clash Verge 同款）：
  新增 `subout.GroupDelays` 调 `/group/{组}/delay`，mihomo 内核自己并发探测，
  60 个节点通常 1-3 秒；全部超时（HTTP 504）时直接整体标记超时，不再逐节点重测。
  逐节点 `/proxies/{name}/delay` 只作为控制器不可用时的回退。
- **测完按延迟排序**：rank 缓存按延迟升序；节点列表输出「有延迟的升序 → 未测 → 超时」。
- 延迟测试失败时打印诊断：`内核 REST API 不可达`（配置问题）还是
  `所有节点都没响应`（节点问题）—— 两者表现都是 0 响应，修法完全不同。

**UI（按用户要求重做）**

- 设置页的「模式与订阅」整段**删除**：与抽屉「模式」页重复。
- 模式页顶部改成**下拉菜单**（不再是大卡片）：显示当前模式，点开切 WARP / 订阅；
  切换后整页内容随之变化。
- 订阅导入参考 FlClash：**右上角 + 号菜单** → 二维码扫描 / 剪贴板导入 /
  文件导入（.yaml/.txt，SAF 无需存储权限）/ 手动添加链接。
  新增 `zxing-android-embedded` 依赖与 CAMERA 权限。
- 订阅卡样式改成 FlClash 配置卡：名称 + 「远程/本地 · 分组」+ 「X 分钟前」+
  右侧蓝色勾（当前订阅）+ 「⋮」菜单（刷新节点 / 编辑名称分组 / 删除）。
- 顶部显示「当前订阅：名称」；点击卡片切换当前订阅。
- 引擎支持**内联内容订阅**（`SubSource.content`）：剪贴板/文件里的 Clash YAML
  直接解析，不联网拉取。

## 0.2.69

**按用户纠正的设计重做：订阅是「模式」，与 WARP 平行，不是第三种出口。**

- **顶层模式**（对齐电脑版 `conn_mode`）：`warp` / `subscription` 二选一，
  抽屉新增第一个入口「模式」（图标 ⇄）。进入后显示当前模式，可切换；
  订阅管理也在这个页面。
- **首页下拉随模式变化**：订阅模式下「连接协议」下拉变成**节点选择**下拉
  （按订阅分组显示、带延迟，含「自动（测速最快）」），切换节点会重连；
  WARP 模式下仍是协议下拉。与电脑版首页模式 pill 变成前置节点选择器同构。
- **出口与模式正交**：赛风 / OpenVPN 出口在两种模式下都可用。
  - WARP 模式 + 出口：WARP → 出口（原有路径）。
  - 订阅模式 + 出口：**订阅节点作前置，出口挂在节点之上**（电脑版
    `dialer-proxy` / `UpstreamProxyURL` 等价）：
    `客户端 → tun ← 出口 → 本地 SOCKS（mihomo）→ 订阅节点 → 目标`。
    实现上 mihomo 只当 mixed-port 载体（不接管 tun），Psiphon 用
    `UnderlaySocks`、OpenVPN 用 `UnderlaySocks`（TCP 节点）经它拨服务器；
    tun 由出口自己按正确参数建立。
- **订阅管理**（模式页）：每个订阅一条（名称 / 分组 / 地址），支持
  **添加、编辑名称与分组、删除**（删除同时移除其节点）；
  节点列表按订阅分组显示，**每个节点可测延迟**（mihomo 内核 16 并发
  `/proxies/{name}/delay`，保留超时标记），点节点即手选、再点取消回自动。
- 设置页原来的「订阅模式」开关与订阅地址输入**删除**，收敛为一行
  「当前模式」入口（重开一条设置入口只有重复和不同步）；缓存状态与
  「立即重测」保留。
- 引擎：`PrepareSubNodes(subSourcesJSON)` 支持多订阅源并给节点打
  `__sub/__subname/__subgroup` 标记（同名节点加订阅后缀，避免 mihomo 改名
  导致选不中）；新增 `TestSubNodeDelays`；`StartSubMode(tunFD, iface,
  selected, egress)`；`SubNodeList` 输出订阅归属与延迟。
- 旧设置自动迁移：`subExit=true` → `connMode=subscription`；旧的单值订阅地址
  转成一条订阅源（按域名起名）。

## 0.2.68

- **删除「订阅出口」，改为「订阅模式」（与电脑版 D:\work\xhwarp 同构）**：
  - **不再有 WARP 前置**：连接流程变成 `系统 tun → mihomo → 订阅节点（直连）`，
    mihomo 绑物理网卡直接拨节点，少一跳、少一次 WARP 握手，连接更快也更稳。
  - **支持添加多个 Clash 订阅**：设置 → 订阅模式 → 订阅地址（每行一个），
    多订阅节点合并去重后一起测速。
  - 连接两段式：先 `prepareSubNodes` 直连拉订阅（所有 socket 带 `VpnService.protect`，
    节点域名解析走 protect 直连 1.1.1.1，避免被自己的 tun 吞掉）→ 建 VPN →
    mihomo 接管 tun。
  - **节点手选**：设置 → 订阅模式 → 选择节点（列表带实测速度标注）；空 = 自动
    （测速最快的节点）。手选节点已不在订阅里时自动退回「自动」。
  - 已测节点缓存（延迟前 10 → 下载留 5）、30 分钟定时自动更新全部保留，
    但改为**直连**拉订阅 + 临时内核绑物理网卡测速（不再建 WARP 上游）。
- **订阅拉取带 GitHub 直链回退**（`github.com/.../raw/main/...` 失败时自动换
  `raw.githubusercontent.com/.../main/...`），重试 3 次。
- **安装包瘦身**：debug 构建开启 R8（`minifyEnabled` + `shrinkResources`），
  classes.dex 从 **42.6 MB → ~12 MB**；自有类与 gomobile bridge 全部 keep
  （`proguard-rules.pro`），JNI 绑定与 Go 回调不受影响。`.so` 此前已带 `-s -w`
  （86 MB 是 mihomo 全量 + Psiphon + gVisor + OpenVPN + WARP 的正常体积）。
- 引擎导出变化：新增 `PrepareSubNodes` / `StartSubMode` / `SubNodeList`；
  `SubNodeCacheInfo(subURLs)` / `RefreshSubNodeCache(subURLs, iface)` 改签名；
  删除 `StartSubExit`。

## 0.2.67

- **删除首页出口 IP 下方的「家宽 · 运营商 · 边缘」整行**（用户明确要求，截图确认）。
  数据仍留在快照/日志供排障，UI 不再渲染。
- **修 OpenVPN「speedtest 20 Mbps 但很多网页打不开/加载慢」**：
  - `applyDnsGuard` 以前在防泄漏开启、节点又 push 私有解析器（`10.211.254.254`）时
    **只下发这一个**；公共 VPN Gate 节点经常不提供 DNS，域名解析全超时，而测速用的是
    已解析地址所以照跑。现在同时下发用户 DNS（默认 1.1.1.1）+ 8.8.8.8 + 节点 DNS，
    公共优先、每个都加 /32 主机路由强制走隧道。
  - 新增 `clampTCPMSS`（双向 + 重算 TCP 校验和）：tun MTU 只有 1160，内核却可能仍按
    1500 通告 MSS=1460，本机发出的 TLS ClientHello/POST 大包经 WARP 封装后被丢。
    现在钳到 1080。新增单测 `TestClampTCPMSS`。
- **订阅出口按指定流程重构（延迟前 10 → 下载留 5）**：
  - 首次连接（无缓存）先起**不带 tun 的临时内核**，用 mihomo `/proxies/{name}/delay`
    **并发**测 TCP 延迟 → 延迟最好的 10 个进真实下载测速 → 只保留下载最快的 5 个写缓存；
    然后用这 5 个节点重启正式内核并验证出网。
  - **测试完成前不写任何缓存**：删掉了此前「出网验证通过就 seed 缓存」的逻辑。
  - 缓存命中 → 只连这 5 个节点（点击即连）；定时自动更新走完全相同的 10→5 流程。
  - 临时内核不带 tun、正式内核只有 5 个节点，解决日志里 118 个节点把内核压垮、
    验证阶段 controller API `connection refused` 的问题。
  - 订阅拉取加 `raw.githubusercontent.com` 直链回退，修定时刷新 `HTTP 404`。
  - 启动全程独占 `subCacheMu`，避免临时内核/正式内核/定时刷新互相 `subout.Stop()`；
    首次连接预算放宽（引擎 240s、编排 230s），缓存命中仍很快。

## 0.2.66

- **订阅出口改成「只连缓存里已测好的节点」**：新增 `engine/subout/nodes_cache.go`，把
  真实下载测速通过（`Bps>0`）、`server` 已解析成 IP 的**完整节点配置**按「国家 + 订阅
  地址」落盘（最多 12 个，硬过期 6 小时）。连接命中缓存就完全跳过「拉订阅 → 解析域名 →
  过滤 UDP → 排序」，只剩建 WARP 上游 + 启内核 + 真实 HTTP 出网验证，点击即连。
- **缓存自动生成**：首次连接出网验证通过时先用验证通过的节点建一份最小缓存；后台
  `rankSubExit` 下载测速完成后覆盖为按速度排序的完整列表；会话内每 10 分钟重测也更新。
- **客户端定时自动更新**：引擎新增 `SubNodeCacheInfo` / `RefreshSubNodeCache`；
  `EngineBridge` 起进程内定时器，每 30 分钟检查，缓存超过 1 小时且空闲时后台重新拉订阅
  + 起临时内核（**不带 tun**）真实测速并写回缓存。设置页显示缓存节点数/更新时间，
  并提供「立即更新」。
- 定时刷新与连接启动内核用 `subCacheMu` 串行，`StopSubExit` 会 cancel 正在跑的刷新，
  避免临时内核收尾的 `subout.Stop()` 停掉刚建立的会话内核。
- 统计/延迟读取加订阅出口会话守卫：缓存刷新的临时内核不再污染普通连接的速率与延迟。
- 新增 `TestNodeCacheRoundTrip`（挑选、持久化、key 隔离、过期失效）。

## 0.2.65

- **订阅出口「连上不能上网」**：旧出网验证只 `DialTimeout("tcp","www.gstatic.com:80")`，
  mihomo 在本地就接受连接，死节点也会报「出网验证通过」（真机：首页有 IP、网页全打不开）。
  现在必须拿到**真实 HTTP 响应**（`generate_204`），失败自动切组内下一个节点（最多 3 个）。
- **订阅出口延迟显示 1/2（假值）**：订阅出口下 `ProbeLatency` 的 TCP 在本地 mihomo
  就被接受，测到的是回环 RTT。现在改问 mihomo `/proxies/订阅出口/delay`（经节点真实
  请求），5 秒节流，失败不写入假值。
- **点断开闪退**：`closeTun()` 在主线程同步等 mihomo `Shutdown()`（它会等上百个节点连接
  收尾），真机日志停在 `Mihomo shutting down` 后进程消失。现在断开/失败路径把
  「停内核 → 关 fd」放到进程级 IO 作用域，主线程不等；只有「建新 tun 前」才同步关
  （否则旧接口占着地址会 `Cannot set address`）。
- **前置 WARP 失败 / 刷新节点慢**：出口验证不再试 DNS 档，只做 IP 字面量
  （1.1.1.1 / 1.0.0.1，2.5 秒封顶）。数据面通 1-2 秒返回，不通 2.5 秒换端点 ——
  真机日志里 awg 的 30s 只试了 3 个端点，现在能试 6-10 个，前置成功率和总耗时都改善。
- 节点握手超时 10s → 7s，35 个节点的测速从最坏 44s 降到约 31s。

## 0.2.64

- **赛风 / OpenVPN 建好系统 VPN 却报失败的真正原因**：`closeTun()` 每次换 tun 都会
  调 `MarkSubExitStopped()`，而它无条件把 connecting 转成 stopping→idle。于是
  `Connect` 的结果到达时被状态守卫判定为「会话已结束」而丢弃：
  `系统 VPN 已启用（tun fd=223）` → `connecting -> stopping -> idle` →
  `连接结果到达时会话已结束，丢弃结果`。赛风、韩国自动的 OpenVPN 都栽在这里。
  现在 `MarkSubExitStopped` 只在 `Proto=="sub"`（订阅出口自己的会话）时收敛状态，
  `MarkSubExitConnecting` 显式把 Proto 标成 sub。
  这是 0.2.59 加状态守卫后暴露出来的**老 bug**，与 mihomo 无关：0.2.58 只是没有
  守卫，把同样的状态错乱当成「已连接」显示出来了（假成功）。
- **订阅出口两轮并发**：`startSubExit` 是阻塞 gomobile 调用，取消协程停不下来，
  两轮各起一个 mihomo 抢同一个 tun（日志：fd 217 与 fd 211 两个 Tun adapter 并存，
  DoH 全部 `context deadline exceeded`，最后「节点已加载但无法出网」）。
  现在 Engine 保存 `StartSubExit` 的 cancel，`StopSubExit` 先取消它；Kotlin 用
  `subExitJob` 在新一轮里 join 旧一轮，保证同一时刻只有一个 `startSubExit`。
- **出口验证改为 IP 字面量优先 + 分档超时**：`fetchMetaVia` / `ipStack.fetchReason`
  以前先走 `/meta`（要 DNS），DNS 被节点拦时会把 8-10s 吃光，IP 字面量永远没机会
  跑 —— 这是「刷新节点从十几秒变一分多钟」「测速一直卡在数据面不通」的直接原因。
  现在先试 `https://1.1.1.1/cdn-cgi/trace`（不需要 DNS），1-2s 出结论；验证超时
  8/10s → 6s，失败更快换端点。
- **失败后系统 VPN 不退出**：看门狗每 5 秒兜底检查，会话已结束（idle/error）但
  tun 还开着就强制关闭，覆盖所有遗漏路径。
- **测速进度**：建上游阶段（之前几十秒只有静态的「建 WARP 上游…」）现在显示最后
  一条 `[probe]` 日志，能看出是在扫端点、换协议还是数据面验证。

## 0.2.63

- **全局 tunFD 竞态根治**：`warp` 包的 `tunFD` / `tunMTU` 是包级全局，Psiphon 上游、
  OpenVPN 上游、刷新节点、地区测速都会「保存 → 置 0 → Dial → 恢复」。并发时恢复的是
  过期值（A 存 225、B 存 0，B 先恢复 0，A 再恢复 225），这正是「握手成功、数据面不通」
  刷屏的根因。新增 `enterUnderlay(ctx)` 闸门（channel 实现，等待方可按 ctx 退出），
  四个入口串行进入；它们只调 `Dial`、互不嵌套，不会死锁。
- **普通连接也显示机房/商网/运营商**：以前只有订阅出口查出口附加信息，
  WARP / Psiphon / OpenVPN 连上后首页只有 IP 和属地。现在 `Connect` 成功后异步跑同一套
  查询（直连，fd 模式下系统栈就是隧道），只补 org/type/colo，不覆盖隧道自己测出的 IP。
- **连点连接不再并发**：`prepareAccounts` 那一轮协程单独持有并在 `invalidateConnect()`
  里取消（以前连点两次会并发注册账号，随后两个 `startConnect` 抢同一个 tun）。
- 连接开始前主动停掉正在跑的测速/刷新（它们会临时清全局 tunFD）。
- 客户端连接等待 180s → 200s，覆盖赛风 150s 总预算 + 单轮 60s 建隧道上限。

## 0.2.62

- **补完订阅出口的数据面**：订阅出口不走 `Engine.Connect`，所以 `startStats()` 从未启动
  —— 首页上下行速率/延迟恒 0，`needRecover` 也永远不会置位（节点死了不会自动重连）。
  现在 `MarkSubExitConnected` 启动采样器（先 `stopStats()` 收掉上一轮残留）、
  `MarkSubExitStopped` 停掉；`dataCounters` 在订阅出口下改问 mihomo `GET /connections`
  （引擎 Session 的计数器恒 0，因为 tun 是内核直接读写的），延迟仍用 `ProbeLatency`
  （走系统 tun → mihomo → 节点，是真实链路）。
- **fdsan 双重关闭的最后一处**：`tunPfd` / `tunFd` 会被 Go 连接回调线程（Psiphon /
  OpenVPN 的 TunProvider）和主线程同时读写；`closeTun()` 与两处建 tun 赋值现在共用
  一把锁，「取走 pfd」是原子的，只有一个线程能拿到非 null 引用去 close。此前
  `fdsan: fd 214 is owned by unique_fd ...` 的 SIGABRT 就是这条路径。
- **赛风「4.4 秒就判失败」**：`psiphonTotalBudget` 90s 被上游建链吃掉后，第二轮等隧道
  的窗口只剩 4.4s，而首次下载远程服务器列表要约 9s（日志：
  `Psiphon 在 4.448861334s 内没有建立隧道`；紧接着同一进程用缓存列表 10s 内就连上了）。
  总预算 90s → 150s，单轮建隧道窗口改为 25–60s（下限保证能下完列表，上限避免单轮
  静默等两分半）。
- 订阅出口新一轮连接会清 `needRecover`，避免上一轮的粘滞标记立刻触发看门狗重连。

## 0.2.61

- **修「为什么停止，还有很多没完成」**：0.2.60 为防「卡死」把三处预算压短，反而让流程
  没跑完就被强制收尾。防卡死的正确手段是**进度 + 可取消**，不是掐预算：
  - 节点测速从固定 4 分钟改成**按节点数动态预算**（上游 120s + 每节点 22s / 8 并发 +
    2 分钟余量，全量 97 个约 8.5 分钟）；上游协议回退总预算封顶 120s，保证
    `masque`（日志里常常是第 3 个协议才通）有机会试到。
  - 连接结果等待 100s → 180s（赛风两轮上游各 60s + Psiphon 建隧道）；订阅出口
    100/90s → 150/140s（建上游 + 拉订阅 + 解析节点 + 端到端验证）。
  - 测速按钮运行中不再变成「停止测试」（用户想看进度点第二下就把整轮取消了）；
    「停止」改成旁边独立的小按钮，主按钮保持禁用并显示「测试中…」。
  - 刷新节点 3 分钟 → 5 分钟：内部协议回退上限 75s，全失败还会重置账号再抓一次，
    再加上 90+ 个 IP 的分类补证，3 分钟会在第二轮抓到一半时被掐断。
  - 日志把「已测 N/M」「能握手 X 个」「未测 K 个」分开写；`NodeProbeStore.rememberAll`
    本来就是 merge，提前停止时未测节点保留旧结果。

## 0.2.60

- **修「卡死」＝所有长等待现在都有上限、有进度、能中止**：
  - 连接结果等待从 **6 分钟且超时只写日志**改成 **100 秒硬超时 + 主动断开引擎 +
    失败收尾**（关 tun / 停前台服务），每 10 秒写一行「已等待 Ns」；订阅出口连接
    同样每 10 秒报进度，Go 侧硬上限 130s → 100s（编排层 120s → 90s）。
  - 节点测速 ctx 从 10 分钟 → 4 分钟，新增 `CancelLongTask()`：设置页的「测延迟+速度」/
    「刷新」按钮在运行中变成「停止测试」/「停止刷新」，Go 侧派发循环与 semaphore 都
    检查 ctx（以前 8 个 worker 全忙时 `sem <-` 不响应取消，整次调用永远不返回），
    停止时已测结果照样返回并落盘。
  - 连接中点测速/刷新被拦时弹出 Toast，不再只写一行用户看不到的日志。
- 超时断开引擎放 IO 线程：`backend.Close()` 可能要等 Psiphon / 包泵退出，别卡主线程。

## 0.2.59

- **赛风/OpenVPN 连接失败后系统 VPN 图标不再残留**：`connectLoop` 的取消分支以前只打印
  「连接已取消」就返回，而 Psiphon/OpenVPN 的 tun 是 Go 回调在连接中途建的，取消后照样
  establish，fd 与状态栏钥匙全留下。现在取消与失败走同一条收尾，并用「连接代数」+
  `allowTunEstablish` 拦住取消后的建 tun 回调；断开、热切换、看门狗重连都会让旧轮失效，
  旧协程不再误伤新连接（也根除 fd 反复建立导致的 fdsan SIGABRT 温床）。
- **状态机竞态**：`Engine.Connect` 以前采样一次 `cancelled`，取消晚于采样时会把已废弃的
  连接写成「已连接」并启动一个没人停的采样器，持续误报 `needRecover`、触发重连风暴。
  现在实时查 ctx 与状态，转换失败即整条作废；采样器发现会话不在 connected 会自行退出；
  `Disconnect` 清 `needRecover`。看门狗只在「确实已连接且无连接协程在跑」时重连，重连前
  先取消旧协程并关 tun。
- **测延迟/刷新节点测不了**：UI 补 `try/finally`（异常后按钮永久停在「测试中…」）、
  Job 句柄防并发、连接中禁止抢占 tun；引擎侧同一时刻只放行一个长任务；测速上游补
  `awg → wg → masque → masque-h2` 协议回退（此前只试 awg，失败就整批报
  「WARP 上游建立失败」），出口验证超时 8s → 10s。
- **订阅出口连上后一直「获取 IP/机房/商网」**：这条路径不经过 `Engine.Connect`，
  `MarkSubExitConnected` 以前把 `ExitIP` 置空、国家写成设置值，首页就永远转圈。现在连上后
  经内核 mixed-port 并发查 `cdn-cgi/trace` + `ip-api` + `ipinfo.io`，写回真实出口 IP、属地、
  运营商/AS 与线路类型（机房/家宽/商网/共享代理），失败重试 3 次后明确显示「获取失败 · 点此重试」；
  首页新增出口详情行与手动重试入口。

## 0.2.41

- **新增第三种出口「订阅出口」**（内嵌 mihomo 内核）：`系统 tun → mihomo → 订阅节点 →
  本地 SOCKS 桥 → WARP`，与 OpenVPN 出口同构；前面选 WG/AWG/MASQUE 都成立
  （wwarp / masque-x2 嵌套场景不支持）。
- 内置按国家分片的免费订阅（`Au1rxx/free-vpn-subscriptions` 的 `by-country/clash-<CC>.yaml`，
  每小时更新），另加自定义订阅输入框；设置页只选国家，不展示节点列表。
- 为控制体积改打 **arm64 + `-ldflags=-w -s`**：APK 87.6 MB（mihomo 让 so 涨到 71 MB）。
- 待办：同国多节点测速选最快、失效自动切换（当前取订阅第一个）。

## 0.2.40

- **不再把「内层选点失败」和「用户主动取消」算进账号失败**：wwarp 外层已就绪、只有内层
  20 个端点没握上，也会触发「连续 2 次失败 → 重置本地 WARP 账号」，让用户以为要重新注册。
- MASQUE 连接后若落到美西/美东边缘（`colo=LAX/SJC/...`），日志直接提示「跨太平洋，
  下行只有几十兆，可换 AWG/WG 或重连换边缘」，避免把物理距离当成代码退化。

## 0.2.39

- **消除「慢节点被误判为测速失败」**：4 流口径要求每条流 5 秒内完成「穿透节点建连 + TLS」，
  慢节点只立得起 1–2 条就会被判死。新增单流兜底（1 流 + 8 秒建连 + 1 秒预热 + 2 秒采样），
  有数据就按实测速率报数，不再标红。
- 首字节超时文案改为带具体秒数（原「1 秒内没有收到首字节」有误导）。

## 0.2.38

- **修复 masque / masque-h2 / masque-x2 反复 `establish 异常: Cannot set address`**：
  WARP/MASQUE/Psiphon 共用的 `establishTun` 之前只有一组固定地址（`172.16.0.2` + `fd00::1`），
  上一个 tun 接口没回收时必然撞车；现在按「带 v6 → 不带 v6 → 不带 v6 且等 400ms」三档重试。
  （0.2.37 只覆盖了 OpenVPN 出口那条路径。）

## 0.2.37

- **关闭 gVisor 接收缓冲自适应，改固定大窗口（会话 8 MiB / 测速栈 4 MiB）**。
  `ModerateRecvBuf` 是「本轮拷得比上轮多才涨窗口」的正反馈，高 RTT 长连接被钉在几十 KB。
  实测固定韩国节点下行从「几兆」提升到 **≈80 Mbps**，赛风出口同步提升。
- 诊断升级为单流/四流两档：`[diag] WARP 上游 1 流 ≈ A，4 流 ≈ B`。

## 0.2.36

- netstack `WriteNotify` 改为**一次通知排空队列**，待发队列 64 → 256。
- 首次连 OpenVPN 出口时量一次「WARP 上游自身吞吐」，用于区分「上游限速」与「传输层慢」。

## 0.2.35

- 建 tun 地址改为**四组候选**依次尝试：`192.0.2.111 + v6` → 不带 v6 → 换地址 → 换网段。
  真机证实 `fd00::1` 会被上一个未回收的接口占住，导致 `Cannot set address`。
- 刷新节点对话框恢复进度说明（实时显示最近一条 `[vpngate]` 日志）。

## 0.2.34

- 撤销「刷新节点失败就重置 WARP 账号」，避免每次启动都重新注册设备。
- 错误包装改回 `%w`：建 tun 失败不再被当成账号失效（这是「反复注册」的真正根因）。

## 0.2.33

- **tun 地址替换（一对一 NAT）**：tun 用 `192.0.2.111`，包泵里换成节点下发的地址，
  绕开系统对 `10.211.x.x` 的拒绝。
- 刷新节点支持协议回退：`awg → wg → masque → masque-h2(TCP/443)`。

## 0.2.32

- 测速从「总字节 ÷ 时长」改为**每 250ms 采样、丢掉前两段、取中位数**，
  消除接收缓冲排空造成的假高速（曾出现 17 MB/s 的虚数）。
- tun 地址加前缀阶梯（后被 0.2.35 的四组候选取代）。

## 0.2.31

- **本地代理 / 局域网共享**在 VPN 模式下修好（`stack() != nil` 误判、出口分支清空地址、
  界面拿不到真实监听地址）。
- 新增 **DNS 防泄漏**：剔除国内公共解析器、解析器加 /32 主机路由、IPv6 fail-closed。

## 0.2.30

- 测速口径对齐 speedtest：**4 条并发流 + 800ms 预热 + 2s 稳态窗口**。
- 节点行重排：成功显示 `≈x MB/s · xxxms`，失败分「握手失败 / 测速失败」。
- OpenVPN 下行三处修复：接收窗口自适应、TCP_NODELAY、每包 64KB 分配。
- 赛风地区测速改为**每地区独立 controller + 4 路并发**，27 个地区约 1 分钟测完。

## 0.2.21 – 0.2.29（赛风地区测速阶段）

| 版本 | 内容 |
|---|---|
| 0.2.29 | 地区测速 110 秒硬预算、每国 8s/256KB、国家间 500ms 停稳 |
| 0.2.28 | 跳过本次会话不提供的地区、加 256KB 预热（慢启动） |
| 0.2.27 | 地区测速改用带 SOCKS 的上游（修全失败）、每国 15s 上限、逐国实时回调 |
| 0.2.26 | 复用单条上游 + 冷却 + 互斥（修测速后赛风连不上） |
| 0.2.25 | 赛风出口地区逐国测速（经 WARP 前置）、SOCKS 转发 128KB + TCP_NODELAY |
| 0.2.24 | Psiphon 建 tun 后回填 tunFD/VPNState（修首页误报未启用）、netstack TCP 缓冲 0→2MB |
| 0.2.23 | 出口验证误判（DialContext 尊重请求地址）、预注册改 SetCredsPaths、删除赛风直连 |
| 0.2.22 | 赛风直连优先、上游 netstack MTU 固定 1280 |
| 0.2.21 | 赛风数据面不通：连接前清理跨会话残留、newIPStack MTU 兜底 |

## 0.2.11 – 0.2.20（功能铺开阶段）

| 版本 | 内容 |
|---|---|
| 0.2.20 | 赛风「先建上游后建 tun」；出口地区列表可更新；首次启动即注册；重试收紧到 2 次/90s |
| 0.2.19 | 测速绕过隧道 DNS（主机解析 + 直连 IP + 固定 SNI），并记录失败原因 |
| 0.2.18 | 全量测速卡在第 8 个：限流 3 并发、单节点硬超时、先关 dev 再关 client、探测预算 10 分钟 |
| 0.2.17 | 节点分类二值化（双源交叉 + ASN 启发式）、测速计时修正、节点行三列显示 |
| 0.2.16 | 连接前预注册账号（修 MASQUE `no such host`）、VPN Gate 只走 WARP、超时 40s |
| 0.2.15 | 本机 IP 显示局域网地址；移除内置账号改自动注册；测速按国家/节点范围；MASQUE 日志带 colo |
| 0.2.14 | 协议热切换；局域网共享入口去重；VPN 模式 `direct` 网段生效 |
| 0.2.13 | 「测延迟」同时测速；双数据源节点分类；设置页清理；局域网共享 / 语言 / 健康守护 |
| 0.2.12 | MASQUE h2 修复与回退；OpenVPN 出口验证/重试/换点；MASQUEX2 外层 v4 + MTU 1300 |
| 0.2.11 | 连接失败收掉系统 VPN；Psiphon 本地端口与上游协议兜底；MASQUEX2；WG/AWG 收发缓冲 8MB |

## 0.2.2 – 0.2.10（打通阶段）

| 版本 | 内容 |
|---|---|
| 0.2.5–0.2.10 | 真握手测延迟；tun fd 所有权重构（修 fdsan 闪退）；MASQUE MTU；按实测速度选节点 |
| 0.2.4 | OpenVPN 出口实测速度记忆 + 150 KB/s 门槛；修侧滑退出 |
| 0.2.3 | 移除「直连节点」分支，上游只剩经 WARP（真机实测直连全超时） |
| 0.2.2 | 出口验证双端点 + IP 兜底；MTU 1160；建立每轮基线与 `docs/pitfalls.md` 纪律 |

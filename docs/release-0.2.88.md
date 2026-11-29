# 0.2.88 修复说明：赛风挑到 MEEK 断流、长任务残留导致 awg 全废、列表速度串味

## 现象（0.2.87 真机，日志 `xhwarp-log-20261129-161513.txt`）

用户报了五个问题，逐条对应到日志：

1. WARP 模式直接开赛风出口、不刷新不测延迟、选新加坡，测速下行 20 多兆 →
   断开刷新、测延迟、选延迟最低的日本 → **连上后网页打不开，首页上下行 0** →
   切回新加坡能打开但只有零点几兆。
2. WARP 模式赛风出口刷新节点耗时久、延迟测试更久，中途报「端点失败无效」；
   OpenVPN 出口同样慢；**仍在用 masque 当前置**（用户要求改 wg/awg）；
   第一次刷新已出 90 多个 IP 但出口地区列表没刷新，第二次才出来；
   选延迟最低的韩国节点连接，用时极长，连上后只有两三兆。
3. 切到订阅模式，OpenVPN 出口节点列表**没刷新就测速**，结果看着没变，
   怀疑还是 WARP 模式的数据。
4. 订阅模式连第一个节点提示成了速度测试，显示 67 兆，但测完网页打不开、
   首页变 0；换日本节点测速选第一名连接，刚开始谷歌能开，测速后降到几兆，
   刷新网页又打不开，反复多次。
5. 要求对比工作区电脑版（`D:\work\xhwarp\warp-client`），分析它为何能稳定不断。

## 根因一：赛风挑到 FRONTED-MEEK-OSSH，连上十几秒就静默断流（问题 1、4）

同一次会话里两次连接的对照，就差一个字段：

| | 日本（失败） | 新加坡（成功） |
|---|---|---|
| `ActiveTunnel` | `FRONTED-MEEK-OSSH` | `SSH` |
| `TotalBytesTransferred.received` | **337941**（330 KB） | **48543098**（46.3 MB） |
| 结果 | `close tunnel ssh error: MeekConn.Read#1129: meek connection has closed` | 跑完 4 MB 测速 |

**140 倍**。MEEK 是 CDN 双向 relay（客户端→CDN→fronting 域名→服务器），
多一跳 HTTPS 中间层，延迟和开销都大，被掐时表现为「连上约 10 秒后整条隧道静默」。

为什么会挑到 MEEK：我们写的 `LimitTunnelProtocols` 被 tactics 覆盖了。

`app/src/main/assets/psiphon/client.config` 自带 8 条（含 4 条 MEEK）：

```python
LimitTunnelProtocols = ['OSSH','TLS-OSSH','SHADOWSOCKS-OSSH',
  'UNFRONTED-MEEK-OSSH','UNFRONTED-MEEK-HTTPS-OSSH',
  'UNFRONTED-MEEK-SESSION-TICKET-OSSH','FRONTED-MEEK-OSSH','FRONTED-MEEK-HTTP-OSSH']
```

tunnel-core 的 `controller.go:2696` 写着：

> Initial- and LimitTunnelProtocols may be set by tactics.

而 `config.go:2651` 只把 config 里这条列表塞进参数，tactics 下发时按
`LimitTunnelProtocolsProbability`（默认 **1.0**）覆盖。也就是说：**连接阶段
我们在配置里收窄的协议表，会被 tactics 100% 打回去。**

**修法**（`engine/warp/psiphon.go`，连接路径 `preferFastProtocols` 分支）：

```go
// 必须同时 DisableTactics，否则这份收紧会被 tactics 覆盖掉。
cfg["DisableTactics"] = true
cfg["LimitTunnelProtocols"] = []string{"OSSH", "TLS-OSSH", "SHADOWSOCKS-OSSH"}
```

只收窄列表不加 `DisableTactics` 是无效的 —— 这正是上一版单元测试绿、真机却坏的盲区。
新增 `psiphon_proto_test.go` 三个用例，其中一个专门断言 `DisableTactics=true`：

```
TestConnectPathExcludesMeekProtocols   ── 连接路径不能有 MEEK，且必须 DisableTactics
TestRegionsPathKeepsMeekProtocols      ── 地区刷新要靠 tactics 拿服务器列表，不能收紧
TestSubscriptionPathAlsoExcludesMeek   ── 订阅前置同样不能留 MEEK
```

地区刷新路径**故意保留** MEEK 与 tactics：它需要 tactics 下发服务器列表，
且 MEEK 是过封锁的逃生通道。

## 根因二：长任务残留外层指针 → awg 成片「握手成功、数据面不通」（问题 2）

日志统计：**18 次握手成功、16 次「数据面不通」（89%）**。
典型一行：

```
[psiphon] 地区测速上游 awg 失败：在 45s 内没有找到可用端点
  （最后一个错误：8.39.125.83:2408 握手成功但数据面不通
   （隧道内 TCP 能连，但 HTTPS 没有任何响应（数据面不可用）））
```

成因：`warp.ResetTransient()` 只清 5 个跨会话指针（`metaAddr` / `pingAddr` /
`masqueNest` / `outer` / `outerAcct`），不清 `tunFD` / `tunMTU` / 凭据路径。
「地区测延迟 → 刷新节点 → 节点测速」连着跑时，后一条任务复用了前一条留下的
`outer` / `masqueNest`，新 UDP 被塞进已关闭的 netstack，发不出去 ——
握手能过（走的是另一条路），数据面全丢。

于是每条路径都要白烧 30–70 s 才回落 masque，这就是「刷新/测延迟特别慢，
还报端点失败无效」。

**修法**（`engine/warpbackend.go`，三处入口补 `warp.ResetTransient()`）：

| 函数 | 位置 |
|---|---|
| `RefreshVPNGateNodes` | 开头，`b.mu.Lock()` 之前 |
| `TestOpenVPNNodes` | `len(ids) == 0` 检查之后 |
| `ProbePsiphonRegions` | `cfg == "" \|\| len(regions) == 0` 检查之后 |

新增 `transient_reset_test.go` 两个用例：正向扫四个长任务入口必须含
`warp.ResetTransient()`；反向断言 `ResetTransient` 不能碰 `tunFD =` / `tunMTU =` /
`masqueCredsFile =` / `outerCredsFile =`（改错了会把当前连接的 fd 清掉）。

## 根因三：节点测速结果跨链路串味（问题 3）

`NodeProbeStore` 只按 node id 存，WARP 与订阅是**两条不同链路**，同一节点
吞吐差一个数量级，而且不总是同一方向：

| 节点 | WARP 模式 | 订阅模式 |
|---|---|---|
| `kr-14.54.110.94-1664` | ≈239 KB/s | ≈129 KB/s |
| `kr-222.106.62.185-995` | ≈59 KB/s（上次） | ≈287 KB/s |

混存的结果就是「切模式后列表里的速度和延迟还是之前那套」。

**修法**（`NodeSpeedStore.kt`）：键加链路前缀。

```kotlin
fun keyOf(subMode: Boolean, nodeId: String): String =
    (if (subMode) "sub|" else "warp|") + nodeId
```

`snapshot` 按前缀过滤，老记录（0.2.87 及以前，没有前缀）按 WARP 处理 ——
默认是 WARP 模式，历史上绝大多数测试都在 WARP 下做过。订阅模式读不到就是
「未测」，比张冠李戴安全。

调用点同步带 `subMode`：`EngineBridge.vpnGateNodes()` / `testOpenVpnNodes()` /
`WarpVpnService.pickOpenVPNCandidates()`。

## 问题 5：电脑版为什么不断线（分析结论，本轮不改代码）

用户明确要求「好好分析之后再决定修复和修改我们的这个代码」。完整比对见
`docs/pitfalls.md` 第 59 节，这里只放结论。

**电脑版的核心不是某个参数，而是 `health.go` 的分层修复能力。**

判定上我们并不更严：电脑版 `healthInterval=10s × healthFailLimit=3`（30s 窗口），
我们 `statsInterval=2s × probeFailLimit=5`（10s），而且我们多了「有流量就不计数」
这条保护。真机日志也证明是**真死**（330 KB 后 `MeekConn.Read` 关闭），不是误判。

差距在**恢复动作**：

| 会话 | 电脑版 | 我们 |
|---|---|---|
| 普通 WARP | 只换 endpoint，核心端口不变 | 关 tun → 整条重连 |
| Psiphon underlay 死 | 换基础端点 + 重启出口 | 同左（整条重连） |
| Psiphon underlay 好、出口死 | `restartPsiphon` 同端口重启 sidecar | **没有这个能力** |
| OpenVPN 中继死 | 先换中继，全失败才换端点 | 整条重连 |

`grep -rn "restartPsiphon" engine/ app/` 在 Android 侧**零命中**。电脑版换端点
几秒完成且系统代理端口始终不变（浏览器不用重连），我们重连一次 30–70 s、期间
系统 VPN 消失、所有 App 连接全断。

另外电脑版「重连时淘汰端点」是**显式传 `dead`**，且带一条我们没有的判断：

```go
coreWasAlive := prev.CorePID > 0 && processAlive(prev.CorePID)
if coreWasAlive { markEndpointDead(opts, ce) } else {
    logf("核心进程已消失（非端点问题），不淘汰 " + dead)
}
```

我们 `forgetEndpoint(req.Proto)` 是按 proto 删「上次成功端点」，且日志显示
`端点 ` 为空（`prev.Endpoint` 未设置），等于可能删掉一个用户根本没失败过的端点。

**这些都不在本轮修，理由**：都要动 tun 生命周期（`WarpVpnService`），改动面大，
必须单独一轮带真机验证。已写进 `pitfalls.md` 59.8 的待办。

## 关于「订阅模式测韩国节点十几兆」的核对结果

用户判断与日志不符，这里如实说明。同一批 25 个韩国节点的订阅模式实测：

```
[probe] 握手测试 1/25：kr-14.54.110.94-1664 握手成功 3723ms · ≈129 KB/s
[probe] 握手测试 7/25：kr-222.106.62.185-995 握手成功 3641ms · ≈287 KB/s
[probe] 握手测试 11/25：kr-180.68.163.145-1387 握手成功 4223ms · ≈13 KB/s
[probe] 握手测试 17/25：kr-114.29.91.101-1283 握手成功 6286ms · ≈13 KB/s
```

`≈13–287 KB/s`（0.08–2.3 Mbps），与 WARP 模式的 `≈10–239 KB/s` **同一量级**，
部分节点订阅反而更慢。

也就是说：**节点测速这一环不存在「订阅十几兆、WARP 几十 KB」的差距**；
瓶颈是 VPN Gate 家宽节点自身的质量与前置带宽。用户实测到的差异出现在
`speedtest` 那一步（连上之后的整条链路），那更多是与出口叠加方式有关，
不在本轮范围内。

## 改动清单

| 文件 | 改动 |
|---|---|
| `engine/warp/psiphon.go` | 连接路径加 `DisableTactics=true` + 只保留 3 条 OSSH |
| `engine/warpbackend.go` | `RefreshVPNGateNodes` / `TestOpenVPNNodes` / `ProbePsiphonRegions` 补 `warp.ResetTransient()` |
| `app/.../NodeSpeedStore.kt` | `NodeProbeStore` 加 `sub\|` / `warp\|` 链路维度 |
| `app/.../EngineBridge.kt` | `vpnGateNodes()` / `testOpenVpnNodes()` 带 `subMode` |
| `app/.../WarpVpnService.kt` | `pickOpenVPNCandidates` 带 `subMode` |
| `engine/warp/psiphon_proto_test.go` | 新增，3 个用例 |
| `engine/transient_reset_test.go` | 新增，2 个用例 |

## 验证

```
go build ./...                                          # 通过
go test ./...                                           # 全绿
  ok  github.com/xhwarp/android-engine          2.538s
  ok  github.com/xhwarp/android-engine/subout  10.787s
  ok  github.com/xhwarp/android-engine/warp     0.835s
gradlew :app:compileDebugKotlin                         # BUILD SUCCESSFUL
```

新增 5 个用例全部通过。其中 `TestConnectPathExcludesMeekProtocols` 在修复前
就会通过（单测不跑 tactics），所以额外加了 `DisableTactics` 断言堵住这个盲区。

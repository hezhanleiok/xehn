# 0.2.87 修复说明：masque 抢占上游、单流测速误判、连接/刷新慢、断开残留

## 现象（0.2.86 真机，用户一次性提交六个问题）

1. WARP 模式无论赛风还是 OpenVPN 出口，**刷新节点 / 测延迟都很慢**；
2. 订阅模式测 OpenVPN 韩国节点能到十几兆，WARP 模式测同一批节点只有几十到几百 KB/s；
3. 订阅模式连赛风 / OpenVPN 出口**很快就连上**，WARP 模式要等很久；
4. 出口模式下更新节点和延迟测试，订阅模式快、WARP 模式明显变长；
5. WARP 模式连上后 speedtest 下行只有一两兆；订阅模式同一赛风节点（新加坡）
   能跑三四十兆，OpenVPN 出口约一百兆；
6. 点启动 / 取消 / 断开偶尔**没反应**；连接失败显示「未连接」但 **VPN 没退干净，
   整机上不了网**，只能杀进程。

前五条是同一个根因的两个侧面，第六条是另外两个独立缺陷。

## 根因一：masque 被永久钉在第一顺位（问题 1-5 共同根因）

日志 L6 第 2298 行：

```
[probe] 上游协议：上次 masque 成功，本轮先试它
```

`lastGoodUnderlay` 只有一条记忆：**谁最后建成了上游，下一轮就永远先试谁**。
于是出现过一次「awg 被封、masque 通了」之后，masque 就锁死在第一位，wg/awg
再也没有机会上。同一个韩国节点（`kr-221.162.188.86-995`）的对照：

| 场景 | 实测 |
|---|---|
| 订阅模式（不经 WARP 上游） | `≈19059 KB/s`（152 Mbps） |
| WARP 模式（masque 前置） | `≈90 KB/s`（0.7 Mbps） |

**212 倍**，与用户「masque 在我这里非常慢，快的是 wg/awg」完全一致。

问题在于「上次成功」不等于「下次该优先」：`masque` / `masque-h2` 是**用户态
HTTP/3**（QUIC CONNECT-IP），加解密和一包一包的封装都在用户态；`wg` / `awg`
是内核态 WireGuard。两者的定位不该对等 —— masque 是**逃生通道**（wg/awg 被
运营封锁时唯一能过的路），不是常规传输。

**修法**：把「单一记忆」换成「双记录 + 排序函数」。

```go
var lastGoodUnderlay atomic.Value // string        // 上次建成的协议（仅作提示）
var lastFastProtoFail atomic.Value // time.Time    // 快协议最近一次失败的时刻

const fastProtoFailedWindow = 5 * time.Minute

func orderUnderlayProtos(pref, hint string, fastFailed bool) []string
```

规则：**快协议（wg/awg）默认优先**，masque 只在两种情况下能抢到第一位 ——

1. 用户显式选了 masque（`pref` 就是它）；
2. `hint` 是 masque **且**快协议刚刚失败过（5 分钟窗口内），这时先试它省时间。

窗口定 5 分钟而不是 30 分钟：够覆盖「刷新节点 → 测速 → 连接」这一串连续操作，
又不至于让用户在被封的那一小段之后还长跑 masque（差一个数量级受不了）。

返回列表**永远包含四个协议且无重复** —— 任何一个都可能是唯一能过的那条路。
排序函数的实际输出（单测打印，四种场景）：

```
真机现场 masque成功/快协议未失败  → [awg wg masque masque-h2]   ← 修复后 masque 掉到第三
快协议刚失败过                    → [masque awg wg masque-h2]   ← 逃生通道先上
用户选 masque                     → [masque awg wg masque-h2]
无记忆                            → [awg wg masque masque-h2]
```

第一行就是本次真机的现场状态：以前是 `[masque awg wg masque-h2]`。

## 根因二：单流测速把 39 Mbps 判成 2 Mbps（问题 2、5、6）

日志 L6 第 2207-2215 行：

```
[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢），自动对比 masque 提速…
[tunnel] masque 单流 ≈247 KB/s（快于 awg ≈164 KB/s），切换为当前上游
```

而在紧邻的另一处（同一 awg 上游、多流实测）：

```
[tunnel] awg 上游 ≈4877 KB/s，达标
```

**4877 KB/s 与 164 KB/s 是同一条链路**。差 30 倍的原因是测量方法：

链路 RTT ≈ 250 ms。1 秒窗口只够 4 个 TCP 往返，慢启动还在 10→20→40 MSS 上爬，
单流量到的是 `min(接收窗口, 拥塞窗口) / RTT`，**不是带宽**：

```
50 × 1460 B / 250 ms ≈ 292 KB/s
```

于是「单流 164 KB/s 偏慢」→ 自动切到 masque（单流 247 KB/s 看着更快）——
**实际上把 39 Mbps 换成了 2 Mbps**。这就是用户看到的「WARP 模式只有几十 KB/s」，
以及「订阅模式十几兆 / WARP 模式几十 KB」的差异：订阅模式走的是多流 + 长窗口，
WARP 上游这条判据走的是单流 + 1 秒。

**修法**：`measureUnderlaySingleBps` **整个函数删除**，四处调用点全部改为
`measureUnderlayBps(ctx, tn, 4 流, 8s)`。原位置留了注释记录这次的对照数据，
防止以后有人再写一个「快速单流探测」回来。

再加一条源码级测试 `TestNoSingleStreamBandwidthProbeInProduction`：扫描生产代码，
禁止再出现 `speedProbeVia(..., 1, ...)` —— 这类错误靠 review 拦不住，只能靠机器。

## 根因三：出口就绪后还在后台跑测速换前置（问题 3、4 与「用一下就断」）

日志 L6 第 2006 行，出口**已经连上之后**：

```
[subout] 出口前置：后台实测后换成「JP-trojan」（单流 ≈39176 KB/s），原来是「KR-trojan」
[app] 正常退出（服务停止，OpenVPN establish 1 次）
```

`reselectFrontByBandwidth` 的后台复核（6 个候选 × 8 流）在出口已就绪、
会话已 connected 之后仍然启动。后果有两个：

- **慢**：这段测速要十几秒，就发生在「连接成功」之后，用户感知成「连上很慢」；
- **断**：测速流与出口载体抢同一条前置链路，测完还把 select 组切到新节点，
  而 OpenVPN / 赛风的载体长连接仍挂在旧前置上。

代码里原本就有一句注释「出口模式下 rankSubExit 是不跑的（它测速会跟出口抢带宽）」，
是它自己没遵守。

**修法**：后台复核的启动条件加 `egress == ""`。

```go
if apiPort > 0 && mixedPort > 0 && len(names) > 1 && egress == "" {
    report("出口前置：后台再用多流精确测速复核一次（…）")
    go b.probeFrontInBackground(apiPort, mixedPort, nodes, current, report)
}
```

出口模式下的前置选择仍然有 —— 只是改成**同步**那条（出口启动之前跑，那时
还没有隧道连接可抢）。

## 根因四：点按钮没反应（长任务锁永不释放）

`tryLongTask` 用的是 `sync.Mutex.TryLock()` + `defer Unlock()`：

```go
if !longTaskMu.TryLock() {
    return nil, errors.New("已有任务在进行")
}
defer longTaskMu.Unlock()
```

解锁完全依赖这个 goroutine 走到 `defer`。而长任务内部有 `net.LookupIP`、
DNS、底层 socket 等**不响应 ctx 的阻塞调用** —— 一旦卡住，锁就永久持有，
之后每次点「刷新节点 / 测延迟」都直接返回「已有任务在进行」。界面上就是
「点了没反应」，只能重启 App。

**修法**：改成 **channel 令牌 + 代数校验**，并给出三条归还路径：

```go
longTaskToken = make(chan struct{}, 1)   // 原来是 sync.Mutex
longTaskState struct{ mu sync.Mutex; heldAt time.Time; gen uint64 }

func tryLongTaskCtx(ctx context.Context) (uint64, bool) {
    select {
    case longTaskToken <- struct{}{}:
    default:
        // 持有超过 longTaskStuckAfter 就强制接管（旧的 goroutine 已经不可能再用它）
    }
    // ctx 取消即刻归还 —— 不等 goroutine 自己走到 defer
    if ctx.Done() != nil {
        go func() { <-ctx.Done(); releaseLongTaskGen(gen) }()
    }
    ...
}
```

三条归还路径：正常 `defer 释放`、`ctx 取消时微秒级归还`、`超 90 秒强制接管`。
四个调用点（刷新赛风区域 / 测赛风区域 / 测 OpenVPN 节点 / 刷新 VPN Gate）统一改为
**先建 ctx 再取令牌**，让令牌和业务共用同一个 ctx 生命周期。

`longTaskStuckAfter` 从 `const` 改成 `var`，测试才能注入毫秒级阈值。

## 根因五：断开后整机断网（VPN 没退干净）

用户报「点断开或连接失败，显示未连接，但上不了网，只能杀进程」。

`closeTun(sync = false)` 把收尾放进异步协程：

```kotlin
val cleanup = {
    engine?.let { e ->
        runCatching { e.stopSubExit() }      // ← mihomo Shutdown，等所有连接收尾
        runCatching { e.markSubExitStopped() }
    }
    runCatching { p.close() }                // ← fd 关闭排在内核 Stop 之后
}
```

`subout.Stop()` → `executor.Shutdown()`，mihomo 要等上百条订阅节点连接收尾。
日志停在 `Mihomo shutting down` 之后能拖几十秒。而 `p.close()` 排在它后面 ——

**这段时间里 tun fd 一直开着，系统 VPN 的 `0.0.0.0/0` 路由仍然有效，
所有包被塞进这个没有读者的 tun，整机断网。**

截图现象完全对应：界面「未连接」，但 WiFi/流量都用不了。

顺序不能简单调换（sing-tun 对着已关闭的 fd 读会刷一串 `use of closed file`），
所以加**看门狗兜底**：

```kotlin
if (sync) {
    stopKernel(); p.close()
} else {
    cleanupScope.launch {
        val watchdog = launch {
            delay(KERNEL_STOP_WATCHDOG_MS)   // 2 秒
            EngineBridge.note("[vpn] 停内核超过 2000ms 仍未完成，强制关闭 tun fd（否则系统 VPN 残留会让整机断网）")
            runCatching { p.close() }        // close() 幂等
        }
        try { stopKernel() } finally { watchdog.cancel(); runCatching { p.close() } }
    }
}
```

正常运行（内核几毫秒就放手）看门狗根本不触发，所以平时没有日志噪音。

### 顺带修掉收尾重复执行

日志里 `[app] 正常退出（服务停止，OpenVPN establish N 次）` 每次都**成对出现两遍**：
系统撤销授权时 `onRevoke` 和 `onDestroy` 都会调 `shutdown()`。重复跑
disconnect/closeTun 本身无害（都幂等），但「正常退出」标记是 CrashGuard 判断
上次是否正常结束的**唯一依据**，不该被写两次。加 `shuttingDown` 标志收敛。

## 关于 mihomo 内核升级

结论：**v1.19.34 已是最新稳定版，没有可升级的更高版本。**

两条独立路径互相确认：

```
$ go list -m -versions github.com/metacubex/mihomo
… v1.19.30 v1.19.31 v1.19.32 v1.19.33 v1.19.34

$ git ls-remote --tags https://github.com/metacubex/mihomo
（最高 tag：v1.19.34，无 alpha / beta / rc 更高的 tag）
```

项目内嵌的是 `third_party/mihomo` 源码快照（不是 go.mod 依赖），所以「升级」
等于换整个目录 —— 在没有更高版本的前提下没有意义。真要有新版本，升级方式见
`docs/pitfalls.md` 的内核升级一节。

## 验证

```
go build ./...       通过
go test ./...        engine 2.549s / subout / warp 0.822s，全绿
gomobile bind        成功，30.17 MB，49 个 Java 方法核对通过
```

新增 13 个用例（都是先确认「修复前失败」再实现）：

| 文件 | 用例 | 钉住什么 |
|---|---|---|
| `engine/warp/underlay_order_test.go` | `TestOrderProtosMasqueHintDoesNotWinFirstSlot` | masque 成功过也不能抢首位（本次主 bug） |
| | `TestOrderProtosFastHintWinsFirstSlot` | 用户显式选的快协议优先，且另一个快协议不丢 |
| | `TestOrderProtosMasqueFirstWhenFastProtoRecentlyFailed` | 快协议刚失败时逃生通道才先上 |
| | `TestOrderProtosNoDuplicates` | 四个协议都在且无重复 |
| | `TestFastProtoFailedMemoryExpires` | 窗口过期后必须重新试快协议 |
| `engine/warp/speed_basis_test.go` | `TestNoSingleStreamBandwidthProbeInProduction` | 生产代码禁止单流带宽探测 |
| | `TestSingleStreamHelperStaysDeleted` | `measureUnderlaySingleBps` 不许复活 |
| `engine/longtask_test.go` | `TestLongTaskStuckDoesNotBlockNext` | 卡住超过阈值后可接管（原「点按钮没反应」） |
| | `TestLongTaskMutualExclusionStillHolds` | 阈值内仍然互斥（没把锁改坏） |
| | `TestLongTaskCancelClearsBusy` | ctx 取消即刻归还（不必等 defer） |
| | `TestLongTaskConcurrentOnlyOneWins` | 并发只有一个能拿到令牌 |
| `engine/subfront_guard_test.go` | `TestBackgroundFrontProbeSkippedForEgress` | 出口就绪后不启动后台测速 |
| | `TestReselectTakesEgress` | 判据里必须出现 egress（防被改回去） |

## 回滚

- git tag `backup-0.2.86-before-0.2.87`（commit `804e36c`）：本轮所有改动之前的完整快照
- 回到 0.2.86：`git reset --hard 41eda14`

单文件恢复：`git checkout backup-0.2.86-before-0.2.87 -- engine/warp/openvpn.go`

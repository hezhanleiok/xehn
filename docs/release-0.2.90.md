# 0.2.90

只做用户明确要求的三件事，每一条都有真机日志或电脑版代码作为依据。

---

## 一、禁止出口模式自动切换前置节点

用户原话：

> 我发现你的设计是自动的切换节点，就是在 OpenVPN 出口连接的时候会自动地切换
> 节点，**禁止这种设计**，它在反复地跳节点，不停的跳，用了不到 1 分钟，只是
> 浏览网页，它就断开了。

### 先说清一件事：日志里并没有发生「自动切换前置」

`xhwarp-log-20261129-211807.txt` 里 4 次连接，每次都只有这一行：

```
[subout] 出口前置：没有可用的下载测速记录（候选 20 个），按延迟排的第一个「HK-trojan」先用
```

`grep "换前置\|换节点"` **零命中**。也就是说：`rotateSubFront`（失败换前置）没跑过，
`probeFrontInBackground`（后台测完换更快的前置）也没跑过 —— 因为没有历史测速缓存。

那用户感知到的「反复跳节点」是什么？是**同一条出口被反复重连**：

```
560 [subout] 出口信息：122.21.44.249 (JP)（出口隧道实测，不是前置节点）
582 [engine] 出口数据面已失效：上行写进节点失败（EOF）
584 [vpn] 出口长时间无数据，自动重连（第 1 次）
585 [session] connected -> stopping
```

所以「跳节点」是表象，「反复重连」是机制，「EOF」是根因。但用户的要求依然必须
执行 —— 自动切换这套设计本身就是风险，即使这次没触发：

- `reselectFrontByBandwidth` ① 会 `SwitchGroup` + `CloseAllConnections`；
- `probeFrontInBackground` 会在**会话已 connected 之后**换掉 select 组；
- 出口（赛风 / OpenVPN）的载体是一条经 mihomo 建立的长连接，它挂在切换前那个
  节点上。清连接、换节点，掐的正是这条载体。

### 改了什么

| 位置 | 改动 |
|---|---|
| `reselectFrontByBandwidth` | 删除 `SwitchGroup` + `CloseAllConnections`，只写日志说明「用哪个前置、不自动切换」 |
| `probeFrontInBackground` | **删除生产调用点**（函数体保留给单测）。纯节点模式下也不再后台换前置 |
| `rotateSubFront` | 保留，但只在**连接失败重试**时用（连不上换一个再试是合理的，不属于「会话期间切换」） |

用例 `TestBackgroundFrontProbeIsGone` / `TestReselectTakesEgress` 会扫源码，
任何把后台切换接回来的改动都会失败。

---

## 二、反复自动重连：真正的原因与电脑版对比

用户原话：

> 电脑版你到底分析了没有？电脑版为什么我没遇到？

### 电脑版为什么没遇到：它有一层 Android 没有的东西

电脑版 `warp-client/health.go`：

```go
func judgeHealth(fails int, ok bool) healthVerdict {
	if ok {
		// 一次成功清零全部失败
		return healthVerdict{fails: 0, recovered: fails > 0}
	}
	fails++
	if fails < healthFailLimit {   // 3
		return healthVerdict{fails: fails}   // 只记，不动会话
	}
	return healthVerdict{fails: 0, repair: true}  // 连续 3 次才修
}
```

它靠 `checkDataPlane(mixedPort)` —— **经本地 mixed-port 发一次真实 HTTPS 请求** ——
来判断出口死活。一条真实请求能通，就把之前所有失败清零。

Android 0.2.89 之前的结构是：

1. 订阅模式为了让 mihomo 直连节点，把自己的包名 `addDisallowedApplication` 排除出 VPN；
2. 于是 `warp.HostStackProbeInTunnel()` 为假 → `hostProbe = false`；
3. `engine.startStats` 里健康判定整段写着 `if hostProbe && ...` → **一次都不跑**；
4. 出口模式唯一的信号只剩 `DataPlaneFailReason()`（泵自己报错）；
5. 而 0.2.89 里拿到这个回执就**立刻** `markNeedsRecover()` → 看门狗马上断开重连。

日志正好是这个链条：

```
561 [engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）：延迟探测不参与健康判断，只用隧道流量
582 [engine] 出口数据面已失效：上行写进节点失败（EOF）
584 [vpn] 出口长时间无数据，自动重连（第 1 次）
```

**一句话：电脑版是「探测 → 计数 → 连续 3 次才修」，Android 是「没有探测 → 一次
报错就修」。** 这就是同一批节点、同一台机器，电脑版稳定而手机版反复断的原因。

### 关于 EOF 的方向：原来的日志措辞误导了排查

`mux.write()`（`third_party/mihomo/openvpn/mux.go:129`）第一件事是：

```go
if err := m.currentError(); err != nil {
	return err
}
```

`currentError()` 返回的是**已经存下来的 `closeErr`**。而 `closeErr` 只能由
`Run()`（唯一的物理读者）在 `io.ReadFull` 失败时写入：

```go
func (m *PacketMux) Run() {
	for {
		packet, err := m.io.ReadPacket()
		...
		if err != nil {
			m.closeWithReadError(err)   // ← 写 closeErr
			return
		}
	}
}
```

所以 `WriteIPPacket` 返回的那个 `EOF`，绝大多数情况是**读侧先收到 EOF**，而不是
「我们写不出去」。原来写「上行写进节点失败（EOF）」会把人往 SOCKS 出口、订阅节点
质量上引 —— 方向就错了。现在改成：

```
与节点的连接已被对端关闭（读侧先出错，mux 已停：EOF）
```

### 改了什么（对齐电脑版那一层）

| 位置 | 改动 |
|---|---|
| `engine.go` 新增 `probeEgressHealth` | 经 mixed-port 发真实请求，等于电脑版 `checkDataPlane` |
| `engine.startStats` | 出口模式（`SubEgressKind != ""`）每 8s 探一次；**一次成功清零全部失败**，连续 3 次才判死 |
| `engine.startStats` | 出口模式零流量兜底 30s（`egressIdleLimit`），只对叠加出口生效 |
| `engine.startStats` | `DataPlaneFailReason` 由「一次就重连」改为连续 2 轮确认（`dataPlaneConfirmTicks`） |

为什么不用宿主探针：出口模式下进程不在隧道里，`ProbeLatency` 走物理网卡直连，
墙内 1.1.1.1 必超时 —— 会把健康出口判死（0.2.74 的老坑）。

为什么不用 `SubExitDelay`：它测的是**前置订阅节点**（`/proxies/订阅出口/delay`），
出口断流它照样返回正常延迟。拿它当出口健康判据是假阴性，会把死出口判成活。

### 还没解决的问题（诚实交代）

EOF 的**源头**还没定位到具体是哪一个动作。已排除的：

| 怀疑项 | 结论 |
|---|---|
| 配置热重载 | `Start initial configuration` 7 次，逐次对应 12/47/275/480/528/625/682 行的连接动作；连上之后无新内核 |
| `egressCancel()` 掐掉包泵 | `startPump(context.Background())` 三处都是 background，不受连接 ctx 影响 |
| `probeFrontInBackground` 换前置 | 日志零命中，且该路径本轮已删 |
| `rankSubExit` / `keepSubExitFresh` | 出口分支 `return nil` 在它们之前，出口模式下不跑 |
| 测速（漏洞期的 `measureExitBps`） | 每次都有 `订阅模式连接中…已等待 10s`，而测速日志一条都没有 |
| `dialViaSOCKS` 的 `dctx` 取消 | `socks.Dialer.DialContext` 返回裸 `net.Conn`，ctx 只约束拨号阶段 |
| 前置连接缺 TCP keepalive | Go `net.Dialer` 默认 15s keepalive 生效 |
| 100 条 `Closing outdated proxy` | `autoCloseProxyAdapter.Close()` 是 `runtime.SetFinalizer`，GC 时机不定；第 2 次建立时同位置一条都没有，排除因果 |

**下一轮该抓的证据**：在 `mux.closeWithErrorMode` 记录调用栈（临时调试版本），
确认是 `Run()` 的读错误，还是 `write()` 里的 ctx 取消分支先动手。这需要一次真机复现。

---

## 三、顺带修掉上一轮「发现了但没修」的两项

用户原话：

> 修复你上面提到的。说发现了什么问题没有修复，因为我上次要求只修复一个，
> 把你发现的问题给我同步修复了。

### 3.1 `hostProbe=false` 时探活整段被跳过

已在上面第二节一并处理：出口模式现在有独立的数据面探测 + 零流量兜底，不再依赖
宿主探针。

### 3.2 `counters()` 方向

原来字段注释写的是：

```go
txBytes atomic.Uint64 // 写进 tun 的字节 = 从节点收下来的
rxBytes atomic.Uint64 // 从 tun 读出的字节 = 发往节点的
```

而累加处实际是：

- `e.rxBytes.Add(n)` 在**从 tun 读出**之后（= 上传）；
- `e.txBytes.Add(len(pkt))` 在**写进 tun** 之后（= 下载）。

也就是说注释和代码恰好对调了。`counters()` 按字段顺序返回，外部约定是
`tx = 上传、rx = 下载` —— 实际返回的却是 `(上传, 下载)` 名字对、含义错的组合，
**首页上下行整个报反**。

现在统一成一条口径（tx=上传、rx=下载），注释、累加点、`counters()`、`statLine`
四处一致，并用 5 个用例锁死：

- `TestOpenVPNCountersReportUpDown`
- `TestOpenVPNCountersDownloadOnly`
- `TestOpenVPNCountersUploadOnly`
- `TestOpenVPNStatLineUsesUpDown`
- `TestOpenVPNCounterFieldCommentsStayCorrect`

---

## 关于「速度变卡」

用户要求「必须给我还原」。本轮**没有改任何吞吐相关参数**（`openVPNMSS = 1080`、
`openVPNTunMTU = 1160` 从 0.2.85 起就没动过，`git log -S` 可查）。

现有证据指向两个**工程性**原因，不是参数退化：

1. **反复重连本身就是卡的来源**：每次重连要重新起内核、重新握手、重新 establish
   （日志里 `第 1 次 establish` / `第 2 次 establish` 各耗时 30–70s）。
   在这段时间里网页是打不开的 —— 用户感受到的「卡」很大一部分就是这个。
   本轮的探活改造会显著减少无谓重连，这条会随之改善。
2. **出口带宽上限 = 前置节点的单流速度**。出口自己不产生带宽，链路是
   `出口 → mihomo → 订阅节点 → 目标`。如果前置落在低带宽节点上，整条链路就只有那么多。
   本轮按用户要求**不再自动换**，改由用户在节点列表里显式选择（列表自带测速结果）。

如果 0.2.90 之后「连上了但速度仍然只有几兆」，那就是前置节点的选择问题，
不是代码退化 —— 需要在节点列表里手动换一个带宽更大的前置，或者把前置改成 WARP 协议族。

---

## 回滚

```bash
# 退回 0.2.89（本轮所有改动都在一个 commit 里）
git revert 774841b

# 或直接回到 0.2.89 的源码快照
cd /d/xehn-backup && tar -xzf src-0.2.89.tar.gz
```

源码备份：`/d/xehn-backup/src-0.2.90-pre.tar.gz`（本轮改动前）、
`/d/xehn-backup/src-0.2.89.tar.gz`（上一版）。

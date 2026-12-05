# XEHN Android 0.2.106

**测试范围**：出口速度回退（OpenVPN / 赛风）+ 前置协议必须与用户选择一致。
**不改的东西**：wwarp（WARP-in-WARP）的 80 字节嵌套账一行没动 —— 见第四节。

---

## 一、两个硬约束（用户提出，已落成代码约束）

> ① 选哪个协议，出口就必须用哪个协议做前置；订阅模式选哪个节点，就必须用哪个节点做前置。
> ② MTU 可以改，但 wwarp 必须还能连上。

### ① 协议：四处静默替换全部关掉

改动前，引擎里有四处会**在用户不知情的情况下换掉前置协议**：

| 位置 | 旧行为 |
|---|---|
| `warp/session.go` | 选 `masque-h2` 建不起来 → 自动改成 h3 再来一轮 |
| `warp/openvpn.go` `orderUnderlayProtos` | 用户协议后面无条件追加 `awg/wg/masque/masque-h2`，失败就换下一个 |
| `warp/psiphon.go` | 上游多流 < 500 KB/s → 拨一条 masque 对比，快就把整条上游换掉 |
| `warp/openvpn.go` fallback | 直接把 `UnderlayProto` 改成 hint / masque |

第三条的杀伤力在代码注释里就有实测：**39 Mbps 的 awg 被判「偏慢」，换成了 2 Mbps 的 masque** —— 用户看到的就是「WARP 模式什么协议都只有一两兆」。

现在：`warp/proto_strict.go` 提供唯一开关 `protoFallbackAllowed()`，默认 **false**。
`orderUnderlayProtos` 在严格模式下只返回用户选的那一个协议（`onlyProto`）。
四处替换全部改为「开关打开时才发生」。

- 需要做 A/B 对照时：`XEHN_ALLOW_PROTO_FALLBACK=1`（仅调试，不是产品行为）。
- 协议失败时不再偷换，日志里给的是「你选的这个协议建不起来」+ 失败原因。

## 二、MTU：出口 MTU 从「写死 1220」改成「按前置 MTU 推导」

### 旧账错在哪

```go
nativeOpenVPNMTUCap = 1220   // 0.2.92–0.2.105
```

1220 来自「1280 − 60」，而 60 只覆盖外层 `IP(20) + UDP(8) + WG 头尾(32)`，**漏掉了 OpenVPN 自己的封装**：

```
1220(mtu) + 41(opcode 1 + session 8 + pktid 8 + AEAD 16) + 28(外层 IP/UDP) = 1289 > 1280
```

→ 每个满尺寸包裂成两片。丢任一片，整包报废，openvpn 只能重传。表现就是
**「UDP 中继连上了，但只有几百 KB/s」**。

前置是 wwarp 时更糟：0.2.102 把嵌套开销从 60 改成 80（内层 1220 → 1200），
而出口还是写死 1220 —— **出口 MTU 比前置还大**，直接越界。这就是「改了 MTU 之后
OpenVPN/赛风出口也变慢」的时间点对应。

### 新账

```go
nativeOpenVPNUDPOverhead = 88   // 20+8 外层 + 1+8+8+16 OpenVPN + 16 余量
nativeOpenVPNMTUFor(frontMTU)   // = frontMTU − 88，整 8 字节；< 1100 则不压并报告
```

| 前置 | 前置实际 MTU | 出口 MTU | 外层满包 |
|---|---|---|---|
| `wg` / `awg` / `masque` / `masque-h2` | 1280 | **1192** | 1192+69 = 1261 ≤ 1280 ✅ |
| `wwarp`（内层） | 1200 | **1112** | 1112+69 = 1181 ≤ 1200 ✅ |

前置 MTU 由 `warp.FrontMTUFor(proto, tunMTU)` 给（新增导出函数），
出口渲染时打一行账：

```
出口 MTU：前置 1280 − 封装 88 = 1192（外层满包 1261 ≤ 1280，不分片）
```

TCP 中继不加 mtu：它是字节流，由前置的栈切段，压了只是白降吞吐。

## 三、为什么没有动「前置本身的数据面」

因为这次没有任何证据指向它：

- 本引擎的 gVisor netstack 已经是**固定 8 MiB 收发窗口**、`TCPModerateReceiveBufferOption` 关闭
  （`warp/netstackx/tun.go`），不是桌面版那种小窗口自适应。
- 0.2.103 在 PC 上用同一份引擎代码实测 WARP 上游 **10462 KB/s（85.7 Mbps）**，
  同一条链路的节点探测能跑 **22.5 MB/s**。前置不慢。

所以慢只能慢在「出口这一层怎么套上去」：协议被换掉（第一条）或包被分片（第二条）。

## 四、wwarp 为什么不受影响（约束②的证明）

`nestedOverhead`（80）只作用在两处：wwarp 的内层 WG/AWG 隧道 MTU、wwarp 的系统 tun。
这次改的是**出口的 MTU 常量**，两者的代码路径不相交：

```
wwarp 内层 MTU = tunnelMTUFor(true, tunMTU) = tunMTU − 80      ← 一行没动
出口 MTU       = FrontMTUFor(proto, tunMTU) − 88              ← 新增，只影响 OpenVPN 出站
```

实网回归（PC，`XEHN_LIVE_WWARP=1`）：

```
[warp] 外层 wg 端点 8.6.112.30:2408 已上线
[warp] 8.6.112.36:2408 握手成功，验证出口…
wwarp 已连接：endpoint=8.6.112.36:2408
```

## 五、验证

```
go build ./...      通过
go vet ./...        通过
go test ./...       全绿（GOTOOLCHAIN=go1.26.10，go1.27 会触发 psiphon-tls 的字段数 panic）
实网 wwarp          PASS 14.03s（外层上线 + 内层握手成功）
```

新增护栏：

| 用例 | 守什么 |
|---|---|
| `TestStrictProtoOnlyUserChoice` | 严格模式下 `orderUnderlayProtos` 只返回用户选的那一个协议 |
| `TestOpenVPNMTUNeverOverflowsFront` | 1200/1220/1280/1300/1400/1500 六种前置下，外层满包都不得越界 |
| `TestOpenVPNMTUDefaults` | 1280→1192、wwarp 1200→1112、未知→1192、过小→不压 |
| `TestOldMTUAccountWouldFragment` | 旧账 1220 在 1280 前置下必然分片（把「为什么要改」钉住） |
| `TestOrderProtos*`（4 个既有） | 对照实验路径的排序规则没被改坏 |

## 六、还需要真机验的三件事

1. **WARP + OpenVPN（udp 中继）**：看日志里新的 `出口 MTU：…` 与 `出口实测速度`。
   - 回到几十兆 → 就是分片，这次修对了。
   - 仍是几百 KB/s → 按 0.2.103 已经定好的下一步：**同一节点、udp 中继、两条客户端对照**
     （我们的客户端 vs mihomo 的 openvpn 出站），把范围收进一个函数。
2. **WARP + OpenVPN（前置选 wwarp）**：确认 wwarp 仍然能连，且出口 MTU 是 1112。
3. **赛风（前置选 wg/awg）**：日志里不应再出现「自动对比 masque提速 / 切换为当前上游」，
   而应只有 `当前 %s 上游多流 ≈N KB/s`。若速度仍低，则问题在 Psiphon 服务端/地区或
   「TCP 隧道套在 TCP 桥上」这一结构，不再是我们换协议导致的。

## 七、真机验证（0.2.106 实测，2026-12-03）

设备 M2102K1C（Xiaomi，Android 14，MIUI 14）。三组实跑暴露了**新的、比 MTU 更靠前的问题**，已按优先级追加修复：

### 7.1 卡死（ANR）+ 连接慢 + 网页打不开，是三个不同的问题

| # | 症状 | 证据 | 结论 / 修复 |
|---|---|---|---|
| A | 点连接后卡死 | ANR `Waited 5001ms for FocusEvent(hasFocus=true)`；native 栈 `ViewRootImpl.draw → ThreadedRenderer.draw → DrawFrameTask::drawFrame`（等渲染线程） | 主线程忙 + 连接时引擎吃满 CPU。已改：① `connectJob` 显式 `Dispatchers.IO`（连接流水线离开主线程）；② 首页无限动画只在 busy/connected 时读值，空闲零每帧重组，连接中停掉径向渐变呼吸 |
| B | 连接几十秒（以前几秒） | 日志 `8.6.112.132 上游实测 ≈610 KB/s（低于 1171 KB/s 地板），换下一个端点…`，一轮一轮重连 | 基础端点速度地板 1.2 MB/s 太高，移动网络把「能用」的端点判掉。降到 400 KB/s（`warpbackend.go` / `egress_native_warp_openvpn.go`） |
| C | 连接成功但网页打不开 | `出口实测速度 ≈18 KB/s`，`[mihomo][OpenVPN] error reading packet from OpenVPN link: unexpected EOF`；`socket: too many open files`、DNS `no such host` | 见 7.2 —— 尚未定位完 |
| D | 出口全走 TCP → 只有几百 KB/s | `WARP 前置候选：3 个 tcp + 0 个 udp`（连续三次），TCP-over-TCP | 已在 Kotlin `pickOpenVPNCandidates` 里做 udp 优先；修后日志 `2 个 tcp + 1 个 udp` |

### 7.2 仍未定位完：网页打不开（unexpected EOF + too many open files）

UDP 中继握手成功但数据面立刻死掉（`unexpected EOF`），与早先日志里的
`socket: too many open files` / DNS `no such host` 同时出现 —— 三者高度怀疑同源：
**连接/换点/断开循环里有 fd 泄漏，几个循环后进程 fd 被打满，新 socket 建不起来**。
fd 打满既能解释「网页打不开」，也能解释主线程卡死（渲染线程开文件失败）。

已加诊断（`engine/diag.go` + `engine.go` 三处埋点）：
```
[diag] 连接开始   fd=N goroutines=M
[diag] 连接结束（成功=…） fd=N goroutines=M
[diag] 断开后     fd=N goroutines=M
```
下一次连一次/断一次就能看出 fd 是否增长、长在哪一段。

### 7.3 环境干扰（记录，避免再绕路）

- MIUI 有 `com.xiaomi.misubscreenui`（小窗/悬浮屏）抢焦点：`mFocusedApp` 指向它而
  `mCurrentFocus` 是我们，tap 会「命中但无效果」。真机复现卡死前先确认 App 是全屏
  前台，不是小窗。
- 现场 WiFi 一度 `MiuiNetworkPolicy: tcp fail rate reach: 100`、`bandwidth: 2 KB/s`，
  网络本身在掉速 —— 部分「慢 / 打不开」是环境，不是 App。

### 7.4 下一步（按顺序）

1. 一次干净 connect+disconnect，读 `[diag]` 三行，确认 fd 是否泄漏、漏在哪段。
2. 若 fd 不涨：拿**同一个 udp 节点**、**两条客户端**（自研 ovpn.Client vs mihomo
   openvpn 出站）对照，把 `unexpected EOF` 收进一个函数（0.2.103 就定好的实验）。
3. 修完再做 MTU / 赛风 / wwarp 的最终验收。

### 7.5 卡死根因（最终定位，已修）

dropbox 里最近一次 ANR（PID 20771，前台，CPU 仅 6%、内存压力 0）的栈：

```
主线程  HardwareRenderer.nSyncAndDrawFrame → ThreadedRenderer.draw
        → ViewRootImpl.performDraw → performTraversals          ← 卡在等渲染线程
渲染线程 BufferQueueProducer::waitForFreeSlotThenRelock → dequeueBuffer
        → ReliableSurface::hook_dequeueBuffer → EglManager::beginFrame
```

**结论：不是 CPU 忙，是渲染管线在等 Surface 的空闲 buffer。** 触发点就是
「首次连接弹系统 VPN 授权框 / MIUI 小窗切换」把窗口切走、BufferQueue 短暂停摆；
而首页拨盘三个无限动画（转弧 + 呼吸 + 渐变）让 App **每帧都在提交新帧**，
于是「短暂停摆」立刻变成「主线程永远卡在下一帧 drawFrame」→ ANR，只能强杀。

修法：**拨盘改成静态绘制**（`HomeScreen.kt` 移除 `rememberInfiniteTransition`
与全部 `infiniteRepeatable`；连接中画一段固定弧，状态靠「连接中…」文案 + 一次
性 480ms 满环动画）。连接期间不再有 60fps 帧提交，窗口切换瞬间停摆也不会卡死。
配合上一轮的「连接流水线移出主线程（Dispatchers.IO）」，两处叠加消除卡死。

### 7.6 仍待修：连接时间长 + 上行 0.3 Mbps

- **连接几分钟**：WARP 基础端点扫描（`预算 1m0s`、31 个端点 × 4 端口）+ OpenVPN
  中继握手（30s × 换点）叠加。需要一次完整连/断拿到 `[diag]` 三行 + 各阶段时间戳，
  再决定砍扫描预算还是砍中继握手重试。
- **上行 0.3 Mbps / 下行 14 Mbps**：严重不对称，指向「客户端 → WARP → 中继」的
  上行路径（gVisor netstack 上传窗口 / 桥的 UDP 上行）单独有问题，属数据面，
  与下行是两条路。放在 fd 定位之后一起查。

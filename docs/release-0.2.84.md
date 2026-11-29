# 0.2.84 发布说明

- **版本**：versionCode 87 / versionName 0.2.84
- **包名**：com.xiaohe.vpn
- **包**：`release/xehn-0.2.84.apk`（89.4 MB）
- **SHA256**：`41c06fc8dd9e529ab0736ac570555c3828671161d4450b419ef0331a145c9b62`
- **构建**：`GOTOOLCHAIN=go1.26.10` / gomobile bind `android/arm64` / `:app:assembleDebug`
- **校验**：`go build`、`go vet`、`go test ./...` 全绿（新增 24 个测试）；
  APK 内 `libgojni.so` 确认含 `/proc/net/dev`、`出口前置`、`后台实测后换成`、
  `数据面通道建立失败`、`还没有下载测速记录`；dex 确认含 `prepareSubNodesFull`

---

## 这一版修的是什么

四个问题，全部来自 2026-11-28 19:08 的真机日志（0.2.83(86)）。
其中两个是我上一轮**自己写错**的地方，这版把它们改回来了 —— 单独说明，因为
「修错了比不修更糟」这件事本身值得记一笔。

### 1. 订阅导入 / 刷新节点要等很久，FlClash 导入就能看到节点

日志 5277-5281 行的顺序就是全部答案：

```
[subout] 订阅模式：拉取订阅「1」（1/1，直连，不建 WARP）…
[subout] 订阅「1」：Clash 订阅：共 123 条，可用 63 条
[subout] 订阅模式：1 个订阅源，可用节点 63 个（33 个域名转 IP，30 个留给内核解析）
[subout] 订阅模式：只用缓存的 5 个已测节点（更新于 11-28 10:52），跳过订阅与测速
```

**先完整拉了一遍订阅、解析了 123 条、转了 33 个域名，最后才说「用缓存，跳过」**——
白干的活全在用户等待里。更糟的是缓存 key 读写不一致：写用
`NodeCacheKey("sub", subSources)`，`StartSubMode` 的兜底分支用「节点名串」哈希，
两者必然不同，所以「跳过订阅」那句其实是碰巧命中了另一条路径。

修法：`prepareSubNodes` 加 `fullList` 参数，命中缓存时**直接返回、不碰网络**。
界面场景（测延迟、节点选择器）要全量清单，走 `PrepareSubNodesFull`；
连接场景只想要「能用的节点」，走 `PrepareSubNodes`。

依据是 `TestPrepareSubNodesUsesCacheWithoutFetching`：订阅地址用 `*.invalid`
域名，缓存命中时它依然成功 —— 证明**零网络访问**。如果哪天有人把这里改回
「先拉再说」，这个测试会立刻红。

### 2. 订阅 + 赛风：连上了、有流量，然后国内外全打不开、上下行归 0

这是本轮最难的一条，也是我上一轮**修错了一次**的那条。

真实根因在 tunnel-core：把系统 tun fd 交给 Psiphon 之后，tun 上的包要走一条
**独立**的 SSH 通道（`tun@psiphon.ca`）。那条通道拨号失败时：

```go
// psiphon/packetTunnelTransport.go:234
NoticeWarning("dial packet tunnel channel failed: %s", err)
return          // 源码注释：TODO: retry?
```

之后这个 controller 的 `getChannel()` **永久阻塞**，tun 上的包全部被静默丢弃。
隧道在、SOCKS 在、SOCKS 上的出口验证也能过（那是 `direct-tcpip` 通道，
和 tun 通道完全独立）——所以界面上一切正常，就是上不了网。

**我上一轮的错误**：以为「连接阶段必须等到成功回执，等不到就判失败」。
写完之后对着日志才发现这个假设不成立：

- 两次**真正能上网**的会话（订阅+赛风 SG、WARP+赛风 GB）**全程没有**任何
  `DialPacketTunnelChannel` notice；
- 唯一那条失败回执出现在 `[session] connecting -> connected` **之后**
  （日志 4319 行已启动、4320 行已连接、4342 行才报失败）。

原因很简单：那条通道是**懒触发**的 —— 有包要发的时候才去拨。连接阶段一个包
都没发，成功回执自然不会来。按「等不到就失败」写，健康的会话会被判死、
再重试三次，每次连接白等一分钟 —— 比原来的「慢」严重得多。

改回来的口径是**只把关已知的坏**：

| 连接阶段收到的 | 判定 |
|---|---|
| 失败回执（`dial packet tunnel channel failed`） | 立刻失败，换前置重连 |
| 成功回执 | 通过 |
| 什么都没收到 | **通过**（正常，交给运行期） |

对应的自愈放到运行期：`Session.DataPlaneFailReason()` 把失败回执暴露出来，
采样器读到就**立刻**置 `needRecover`（不等探测连败 —— 那要三十多秒），
由 `WarpVpnService` 的看门狗换前置重连。这条通道失败后 tunnel-core 自己不会
重试，换前置是唯一出路。

`TestWaitDataPlaneNoNoticeIsNotFailure` 和
`TestSessionDataPlaneFailReasonFromNotice` 分别钉住这两半。

### 2b. 上下行一直是 0（另一个独立根因）

数据路径是「系统 tun ← Psiphon ← 订阅节点」，这条路上 `Session.tn` 是 nil
（没有 WARP netstack）、`Session.ovpn` 也是 nil —— `Counters()` 一路
`return 0`，首页就写着「已连接、上下行 0 B/s」。

而 Psiphon 自己的 `packet_metrics` / `TotalBytesTransferred` **只在会话结束时**
输出（`common/tun/tun.go` 的 `Stop` 里 checkpoint），拿不到实时速率。
日志里能看到会话结束时 `received=5262721 sent=1380507` —— 数据一直在走，
是读数的问题。

修法：读网卡统计。优先级是 `/proc/net/dev` → `/sys/class/net/<iface>/statistics`：

- `/proc/net/dev` 是主源：untrusted_app 一定能读，不受厂商 SELinux 策略影响；
- `/sys` 那条只在 proc 读不到时兜底 —— 部分 ROM 对 `sysfs_net` 收得很紧。

两边都**只统计 `tun*`**：把 `wlan0` 一起算进来会让「隧道流量」把物理网卡流量
也算上，数字一直有、看着在跑，其实和隧道无关 —— 这比显示 0 更容易骗人。

同时修掉一个更容易骗人的读数：`dataCounters` 原本在 `Egress=="sub"` 时优先问
mihomo 的 `/connections`。但出口叠加时 mihomo 只当**前置 SOCKS**，它记的是
「出口 → 前置」这段加密隧道，既不是手机上真实的上下行，也会在出口已经断流时
继续有数字。现在用 `SubEgressKind()` 区分：出口叠加时一律走网卡统计。

### 3. 订阅 + OpenVPN：选前三个有延迟的节点全部连接失败

日志里失败的三次全是同一句：

```
[subout] 订阅模式失败：OpenVPN 出口失败: 没有选择 OpenVPN 节点
```

订阅模式这条路是「一次性 return」，不经过 `connectLoop` —— 而
`setOpenVPNExit` 只写在 `connectLoop` 里。于是引擎的 `openvpnIDs` 永远是空的。
用户明明刚测完 27 个节点、13 个能握手，节点和网络都没问题，是我们根本没把选中
的节点交给引擎。

修法：在订阅分支里补一次选节点（`pickOpenVPNCandidates` + `setOpenVPNExit`），
把候选按顺序交给引擎，由它在同一个前置里换节点重试。

修完之后日志 5045-5092 行是真的连上了：`58.233.2.51 (KR)`，出口实测 939 KB/s。

### 4. 每个节点连接都要跑一段时间，FlClash 几乎一秒就连上

两个来源，都在「点连接」的阻塞路径上。

**一是上面第 1 条**：连接前无条件先拉订阅（十几秒）。

**二是带宽实测被放在了连接路径上**。出口模式（赛风 / OpenVPN）下前置必须按
**带宽**挑，不能按延迟 —— 数据路径是「出口 → 本地 SOCKS → 订阅节点」，
出口自己不产生带宽，整条链路的上限就是这一个前置节点的单流速度。而
`PickByBandwidth` 只能**串行**做（切 select 组是全局状态，并发会互相抢），
单节点正常 1.5s、超时要等 12s，4 个节点最坏 48 秒。

真机日志里还有一个更要紧的发现：`reselectFrontByBandwidth` 的 4 条分支
（没有测速缓存 / 最优已经是第一个 / 切换失败 / 候选不够）**全部静默返回**，
日志里连一行「出口前置」都没有 —— 所以之前根本分不清「它跑没跑」。

改成：

- 有历史测速记录 → 同步挑（毫秒级），并且**每一支都留日志**；
- 没有记录 → 按延迟**先连上**，带宽探测甩到后台，测出更快的再换前置
  （`probeFrontInBackground`，切之前核对端口没变，避免把新会话的前置换掉）。

`TestReselectFrontNeverBlocksOnLiveProbe` 用必然连不上的端口（`1`）钉住
「调用方必须在毫秒级返回」—— 如果哪天实测又搬回阻塞路径，这个测试会超时失败。

---

## 相对 0.2.83 变了什么 / 没变什么

| 项 | 变化 |
|---|---|
| `libgojni.so` | **变了**：新增 `tunstat.go`、`parseProcNetDev`、`probeFrontInBackground`、`DataPlaneFailReason` |
| Kotlin 侧 | 变了一处：`prepareSubNodesNow` 改调 `prepareSubNodesFull`（界面要全量），新增 `prepareSubNodesForConnect`（连接走缓存快路） |
| 图标 / 应用名 | 未变（但仍 +1 versionCode，规矩见 `docs/pitfalls.md` 第 5 节） |
| 协议实现 | 未变（AWG / WG / MASQUE / Psiphon / OpenVPN 都没动握手逻辑） |
| 分流规则 | 未变 |

## 已知还没解决的

- **同一节点 WARP 40 Mbps、订阅+赛风 0.4 MB/s**：这版把前置带宽选择从「按延迟
  撞运气」改成「按实测带宽 + 后台优化」，应该能大幅缩小差距，但还没有真机数据
  确认。剩下的差距大概率在「赛风经 SOCKS 前置」这条两跳链路的额外开销上。
- **WARP 模式 + 赛风英国/荷兰连上打不开**：日志里 `AvailableEgressRegions`
  是空数组、三个出口探测全 `context deadline exceeded`。这条和订阅模式不是一条
  代码路径（走 netstack 上游），这版没动。
- **纯节点模式前置死掉**（日志 652-789 行全是 `104.21.7.133:443 connect error:
  context deadline exceeded`）：`preferResponsive` / `probeSocksEgress` 为什么
  没避开，还没核对完。

## 验证

```
$ GOTOOLCHAIN=go1.26.10 go build ./...     # OK
$ GOTOOLCHAIN=go1.26.10 go vet ./...       # 无输出
$ GOTOOLCHAIN=go1.26.10 go test ./...      # 三个包全绿
ok  github.com/xhwarp/android-engine        2.430s
ok  github.com/xhwarp/android-engine/subout (cached)
ok  github.com/xhwarp/android-engine/warp   0.707s
```

新增测试（按「钉住哪条错误会回来」分组）：

| 文件 | 守的是什么 |
|---|---|
| `engine/warp/psiphon_dataplane_test.go` | 连接阶段的口径：没回执不算失败；有失败回执立刻判死 |
| `engine/warp/dataplane_signal_test.go` | 运行期能读到失败回执并请求重连；`reset` 后不残留（否则无限重连） |
| `engine/warp/tunstat_test.go` | 网卡名被污染时不读任意路径；不存在的网卡不报错 |
| `engine/warp/procnetdev_test.go` | `/proc/net/dev` 只统计 `tun*`；畸形行不 panic |
| `engine/subcache_fastpath_test.go` | 缓存命中时**零网络访问**；全量模式忽略缓存 |
| `engine/front_bandwidth_test.go` | 带宽实测不在连接路径上；每条分支都留日志 |

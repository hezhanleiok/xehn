# 0.2.83 发布说明

- **版本**：versionCode 86 / versionName 0.2.83
- **包名**：com.xiaohe.vpn
- **包**：`release/xehn-0.2.83.apk`（93.8 MB）
- **SHA256**：`27598e5b6771d041f33312b7ce67ae4e8286774e8099b205a75d832b5ccf7942`
- **构建**：`GOTOOLCHAIN=go1.26.10` / gomobile bind `android/arm64` / `:app:assembleDebug`
- **校验**：`go build`、`go vet`、`go test ./...` 全绿；AAR 48 个 Java 方法核对通过；
  APK 内 `libgojni.so` 确认含 `CloseAllConnections`、`reselectFrontByBandwidth`、
  `highestBpsNode`、`markSubNodeFailed`、`PickByBandwidth`；dex 确认含
  `psiphon-region-delays.json`、`loadRegionProbes`、`saveRegionProbes`

---

## 这一版修的是什么

全部集中在**订阅模式**。六条现象，四种根因，共同点是「代码逻辑没错，但用来做
决策的指标是错的」——所以只读代码看不出来，得把日志和「这个指标到底证明了什么」
对齐。

### 1. 用一下断流、谷歌打不开

`rankSubExit` 按 `RankNodes` 的下载测速结果切节点，而下载测速是在**切组之后**跑的：
`Bps>0` 只证明「那一刻还能过一点数据」。CDN 前置节点的典型失效形态是「测速瞬间通、
随后 TCP 完全哑掉」，UDP/QUIC 还活着，所以看起来不像死节点。

日志证据（1084-1700 行，同一时段只有「订阅出口[优选域名-49]」）：

```
[mihomo] [TCP] dial 订阅出口 198.18.0.1:49560 --> 142.250.x.x:443
    error: 104.21.7.133:443 connect error: context deadline exceeded
```

→ 切之前用 `probeSocksEgress` 发**真实 HTTP**，不通就试下一个（最多 3 个），
全都不通就保持当前节点不动。

### 2. 断开重连连不上

连接永远从第一顺位开始试，而第一顺位正是刚断的那个（连续 5 次 `i/o timeout`
打同一 IP）。

→ 新增失败记忆 `subFailed`（TTL 10 分钟）：断过的节点垫到最后，后来验证能用
的撤掉。`preferResponsive` 变成三段排序 `good / rest / bad`。

### 3. 手选节点不生效（日志里 6 次连接 6 次报）

缓存只存下载测速最快的 5 个，用户点第 6 个就被挤掉。

→ 命中缓存后若手选节点不在里面，从 `prepared` 补回**完整配置**并放第一位。

### 4. 赛风选日本节点连接失败

订阅前置下 `UpstreamProxyURL` 让 tactics 下发
`InitialLimitTunnelProtocols=[INPROXY-WEBRTC-*]`，而 in-proxy 恰好在
`TunnelProtocolSupportsUpstreamProxy` 里被剔除（它自己要当传输层）。候选
410 → 14 → 全部 `SkipServerEntry`。

→ 订阅前置 `DisableTactics=true` + 显式 8 个 OSSH 族协议。WARP 前置不关
（单测 `TestUpstreamProxyDisablesTactics` 锁住）。

### 5. 赛风/OpenVPN 连上了但只有几兆

链路是 `系统 tun ← 出口 → 本地 SOCKS ← 订阅节点 → 目标`，**出口不产生带宽**：
上限就是这一个前置节点的单流速度。而 `nodes` 按延迟排，优选域名延迟 30ms、
单流只有几百 KB/s。出口模式下 `rankSubExit` 不跑，所以永远按延迟挑前置。

→ 新增 `reselectFrontByBandwidth` + `subout.PickByBandwidth`：叠加出口前按
**带宽**选前置。优先用已有的下载测速结果，没有再现场测前 6 个（每个 1.2s，
最坏 8s）。赛风和 OpenVPN 共用。

### 6. 换节点后旧连接还挂在死节点上

mihomo 的 select 组只影响新建连接。切完之后浏览器 / App / HTTP2 连接池里的
旧 TCP 还挂在被换掉的节点上（FlClash 的 `changeProxy` 切完必调
`closeConnections`，我们一直没做）。

→ 新增 `subout.CloseAllConnections`（`DELETE /connections`），所有切节点处都清：
`rankSubExit`、`switchVerified`、`rotateSubFront`、`reselectFrontByBandwidth`。

### 7. 赛风地区延迟：结果被清空 + 顺序不按延迟

`savePsiphonRegions` 原来直接覆盖，而 Psiphon 每次上报的集合会变（刷新 24 个、
连接时可能只报 22 个）——「连接一次」就把上次报到的国家从选择器里抹掉，那些
国家的延迟结果看起来就「没了」。

→ 落盘改为**只增不减**（合并旧列表）；界面侧落盘到
`filesDir/engine/psiphon-region-delays.json`，进页面读回；测完按
`ok / 未测 / 失败` 再按 `ms` 升序（测的过程中不排，否则行会跳）。

### 8. OpenVPN 出口延迟测试全部失败

37/37 全是 `read hard reset response after 0 retransmits: EOF`。
`retransmits=0` = **第一包就 EOF**，不是超时。查 mihomo 日志：37 条流全部打在
同一个死前置 `104.21.71.249:443` 上（临时内核 select 组默认 `proxies[0]`）。
对照 13:05 那批 98 个节点 54 个能握手（走 WARP 上游）。

→ `startSubCarrier` 里 `preferResponsive` 排头 + `probeSocksEgress` 真实验证 +
不通就换（最多 3 个），换到的节点记住。

---

## 待真机验证的项

这五条只能靠真机确认，代码侧无法自证：

1. 订阅模式连上后**持续使用**（不是刚连上那一分钟）不断流
2. 断流后点断开再连，能连上（不再撞同一个死节点）
3. 赛风 / OpenVPN 出口连上后的**实际下行速度**（看是否从几兆上到几十兆）
4. 赛风地区测延迟完成后，退出设置页再进来，**结果还在**且按延迟排序
5. OpenVPN 出口的延迟测试不再是「全部失败」

---

## FlClash 的延迟测试逻辑（对照参考）

拆 `flclash.apk` 拿不到源码（Flutter AOT，`libapp.so` 只有字符串），改读上游仓库
（`chen08209/FlClash`，`lib/providers/actions/proxies.dart`）：

| 项 | FlClash | 我们（0.2.83） |
|---|---|---|
| 测延迟接口 | 内核 `testDelay(proxyName, testUrl, timeout)` | 内核 `GET /proxies/{n}/delay` |
| 并发 | `TaskPool(maxConcurrentDelayTests)` = **32** | `Workers` = 8 |
| 单节点超时 | 默认 **8000ms**，可调 500–8000 | 10s（补测 15s） |
| 测速 URL | `https://www.gstatic.com/generate_204` | 同 |
| 结果刷新 | 300ms 节流（`renderThrottleDuration`）批量刷 UI | 逐节点回调，测一个显示一个 |
| 切节点后 | 必调 `closeConnections` / `resetConnections` | 0.2.82 之前**没有**，0.2.83 补上 |

「点启动秒连」的原因不是它有什么魔法，而是：**它不阻塞在验证上**。FlClash
`_startCore` 起内核后立即把状态置为 connected，节点选择直接写进 profile 的
`selectedMap`（配置层，内核启动时就读到），出网验证交给后台。我们是「必须真实
HTTP 通了才允许显示已连接」——这个差异是有意为之（用户明确要求「显示已连接就
表示可以上网」），代价是首连要多等几秒。

真正值得借鉴的是并发数：32 vs 8。我们在手机网络上给到 8 是为了避免整批被丢包
拖到超时，但代价是 63 个节点要 8 轮。如果真机上延迟测试整体偏慢，把 `Workers`
提到 16 是第一优先的调整点。

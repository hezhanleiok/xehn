# 0.2.86 修复说明：订阅+出口「过一会全断」「只有几兆」

## 现象

用户在 0.2.85(88) 真机上报告（三份日志：03:09 / 03:16 / 11:00）：

1. **订阅模式 + 出口，连上后过一会无法打开网页，几分钟就断**；
   有些节点显示几十 B 的上下行，非常慢。
2. 同样赛风出口：WARP 前置下行 6 兆、订阅前置 30-40 兆；而单独 WARP 或
   单独订阅都能跑 300+ 兆。
3. WARP 模式不开出口：下行 700-800 兆很好，**上行只有几兆**（此前 100+ 兆）。
4. OpenVPN 出口：此前 WARP/订阅两种前置都能跑 100+，现在只有几兆。

## 根因一：后台测速把出口隧道掐断了

日志 L1 1900-1910 行：

```
[psiphon] Psiphon 数据面通道已建立（tun@psiphon.ca），系统 tun 开始转发
[psiphon] 出口 178.128.53.5 (SG)，前置：订阅节点
[subout] 订阅模式 + 赛风已启动（前置 5 个订阅节点，出口 SG 178.128.53.5）
[session] connecting -> connected
…（几秒后）
[psiphon] Warning: dial packet tunnel channel failed: …unexpected EOF
[psiphon] Warning: operate tunnel error: xLqJVS7T: underlying conn is closed
[psiphon] Warning: tunnel failed: xLqJVS7T
[psiphon] Tunnels {"count":0}
```

`underlying conn is closed` 是**我们自己关的**。

0.2.84 为了修「换节点后旧连接还挂在死节点上」，在
`probeFrontInBackground` 末尾加了一次 `subout.CloseAllConnections(apiPort)`
（`DELETE /connections`）。而这条函数跑在**会话已经连上之后**，此时出口
（赛风 / OpenVPN）的载体就是一条经 mihomo 建立的长连接 —— 一起被清掉。

这解释了用户的对照实验：「切换 WARP 同一节点还可以正常使用」——WARP 前置
不经过 mihomo，`DELETE /connections` 碰不到它。

**修法**：后台换前置不再清连接。

```go
if err := subout.SwitchGroup(apiPort, "订阅出口", top.Name); err != nil {
    report(...)
    return
}
// **这里绝对不能调 CloseAllConnections**
report(fmt.Sprintf("出口前置：后台实测后换成「%s」…", top.Name, top.Bps/1024, names[0]))
```

理由：select 组切换只影响**新建**连接，已建立的连接继续走旧节点直到自然
结束，下一次重连自然用上新节点。后台优化本来就不需要打断现有连接。

出口启动**之前**那次切换（`reselectFrontByBandwidth` ①）仍然保留清理 ——
那时还没有隧道连接可断。

## 根因二：「按带宽挑前置」一直拿到垃圾数据

日志 L1 2704 行：

```
[subout] 出口前置：「SG-trojan」已是最快（≈236 KB/s），不用换
```

出口自己不产生带宽：整条链路的上限就是这个前置节点的单流速度。而 236 KB/s
不是节点带宽，是**测速方法本身失真**。

### 三个测速源在真机上全灭

本机用真实订阅逐源实测（`TestLiveSpeedTargets`）：

| 源 | 结果 |
|---|---|
| `http://cachefly.cachefly.net/10mb.test` | HTTP 200，读到 **0 字节** |
| `http://speedtest.tele2.net/10MB.zip` | 超时 |
| `https://speed.cloudflare.com/__down` | **EOF**（TLS 就被断） |
| `https://proof.ovh.net/files/10Mb.dat` | **正常，单流 3.4 MB/s** |

`downloadBps` 按顺序回退，三个源全返回 0 → 所有节点 Bps 都是 0 →
排序里等于「这个节点不能用」→ 出口被钉在延迟第一的那个节点上。

### 单流 1.5 秒量到的是 TCP 窗口

链路 RTT ≈ 250ms（手机 → CDN 边缘 → 反代后端）。1.5 秒只够 6 个往返，
TCP 还在慢启动的 10→20→40 MSS 上爬，平均窗口约 50 MSS：

```
50 × 1460 B / 250 ms ≈ 292 KB/s
```

实测 236 KB/s，完全吻合。同一节点多流实测：

```
1 流    3.4 MB/s  ( 27.8 Mbps)
2 流    6.8 MB/s  ( 55.5 Mbps)
4 流   13.6 MB/s  (111.1 Mbps)
8 流   27.1 MB/s  (221.9 Mbps)
```

**完美线性** —— 单流被窗口钉死，与节点带宽无关。

### 修法

1. `proof.ovh.net` 提到 `speedURLs` 第一位；
2. `PickByBandwidth` 改 8 流 + 500ms 预热 + 3s 窗口；
3. 计时口径改「各流实际耗时取最长」，不再固定除以窗口长度
   （10 MB 文件在 200 Mbps 上 0.4 秒读完，固定除会把它算成慢节点）；
4. 预热阶段就读完的流不再判 0（原来 `el > 0` 在纳秒精度下会失败）。

本机实测 `PickByBandwidth` 4 个候选，耗时 16.7 秒（跑在后台）：

```
SG-vless 2   46994 KB/s（385.0 Mbps）
HK-vless     38524 KB/s（315.6 Mbps）
SG-vless     38039 KB/s（311.6 Mbps）
JP-vless     16928 KB/s（138.7 Mbps）
```

**从 236 KB/s 到 385 Mbps，提升约 200 倍**，且节点之间终于能真正排序。

界面上的「测延迟」列表仍走快速模式（单流 1.5s）—— 20 个节点不能等 70 秒。

## 根因三：OpenVPN 的 TCP 载体没有 TCP_NODELAY

日志：

```
[subout] [openvpn] OpenVPN 节点 126.218.26.174:1284（tcp/AES-128-CBC）
```

TCP 载体。整个 openvpn 包里没有任何 `SetNoDelay`。OpenVPN over TCP 每写一帧
是「2 字节长度 + 一个 IP 包」，Nagle 会把「还有未确认数据时的小帧」压住等
ACK —— 数据帧接近 MSS 不受影响，但控制包（PING / ACK / 重协商）都是小帧，
被压住会拖慢整条流。官方 openvpn 客户端在 TCP 模式下同样开这个选项。

→ 新增 `tuneCarrierConn`，在两处构造 TCP `PacketIO` 之前调用。

> 注意：OpenVPN over TCP 本身有 TCP-over-TCP 的性能上限（内外层重传叠加），
> 同样条件下 UDP 节点会明显更快。这一条只能消掉「我们自己的」那部分损耗。

## 诊断增强：隧道 UDP socket 的实际缓冲进日志

「下行 700 兆、上行几兆」如果伴随 `snd` 很小，说明 `SetWriteBuffer` 一档都
没设上（Android 的 `net.core.wmem_max` 常常只有 1 MB 上下），而不是加密或
netstack 慢 —— 100 Mbps × 250ms RTT 要在途 3 MB。

现在连接成功时会打一行：

```
[engine] 隧道 UDP socket 缓冲 rcv=8192KB snd=4096KB
```

同时给 `SetReadBuffer` / `SetWriteBuffer` 补了 512K / 256K 两档 —— 原来只试
4M / 1M，两个都失败就一个字节都没设上。

## 关于「WARP 上行只有几兆」

本机用同一套代码（netstack 模式）实测 WARP：

```
下行 333.3 Mbps（41.7 MB/s，6 条流）
上行 145.4 Mbps（18.2 MB/s，6 条流）
```

上行正常，与用户说的「此前 100+ 兆」一致。所以问题在 Android 的 fd 模式
特有路径上，而不是加密或 netstack。

已验证并排除的假设：

| 假设 | 结论 |
|---|---|
| AWG 的垃圾包（Jc=6）拖慢每个数据包 | 排除：只在 `SendHandshakeInitiation` 里发，不在数据路径 |
| 加密/解密协程数不对称 | 排除：两者都是 `runtime.NumCPU()` |
| `deviceBind.BatchSize()` 太小 | 排除：实测改成 16 后**更慢**（下行 333→200、上行 145→112），已回滚 |
| MTU 与 VpnService 不一致 | 排除：日志里 WARP 1280 / OpenVPN 1160 / 赛风 1500，都是正确值 |
| `protect` 没生效导致自己抓自己 | 排除：那样会完全不通，不是慢 |

**仍需一次真机日志**：在 WARP 模式、不开出口的状态下跑一次上行测速，
把日志给我。重点看两行：

- `隧道 UDP socket 缓冲 rcv=…KB snd=…KB` —— snd 很小就是缓冲问题；
- 上行测速期间的 CPU/温度变化（如果是手机热降频，数字会随时间塌）。

## 验证

```
go vet ./...        clean
go test ./...       117 个用例全绿
```

新增测试（`subout/speed_measure_test.go`，4 条）：

| 测试 | 钉住什么 |
|---|---|
| `TestDownloadBpsMultiOneFastStreamIsNotZero` | 预热阶段就读完的流不能判 0（快节点不能因为快而被判「测不出来」） |
| `TestDownloadBpsMultiOneScalesWithStreams` | 4 流必须 ≥ 2× 单流（改回单流这条会失败） |
| `TestDownloadBpsOneWarmupHelpsSlowStart` | 「前段慢、后段快」的链路必须测出 ≥1.2 MB/s（无预热会被拖到 ~500 KB/s） |
| `TestSpeedURLsPreferWorkingSource` | 第一位测速源必须是实测可用的 `proof.ovh.net` |

## 回滚

- git tag `backup-0.2.85`：本轮所有改动之前的完整快照
- `D:/xehn-backup/`：`src-0.2.85.zip` / `xehn-0.2.85.apk` / `engine-0.2.85.aar`

任何一步出问题都能用 `git checkout backup-0.2.85 -- <file>` 精确恢复单个文件。

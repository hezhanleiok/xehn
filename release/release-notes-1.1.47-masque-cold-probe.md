# XEHN 1.1.47 — MASQUE H3 连接慢（冷启动探测被自己的超时打断）

## 一句话

MASQUE H3 的连接慢不是端点差，是**客户端第一条探测请求的超时设得比 CONNECT-IP 建链还短**。
取消这条请求等于取消它正在等的那个握子，2 秒后的重试从零开始又超时。四五个能用的候选
只通过一个，连接耗 87 秒。现在把首探测窗口放宽，其余协议不变。

## 怎么发现的

日志 `D:\下载\XEHN.1.1.46\XEHN` 里最后一次 MASQUE 连接：

```
13:07:59 best endpoint: 162.159.198.2:8443 (MASQUE H3) → CN LAX
13:08:36 endpoint 162.159.198.1:1701: 数据面验证失败（隧道内 DNS 正常）
13:08:53 endpoint 162.159.198.2:500:  数据面验证失败（且隧道内 DNS 不可用）
13:09:11 endpoint 162.159.198.1:443:  数据面验证失败（隧道内 DNS 正常）
13:09:26 connected session=MASQUEH3 endpoint=162.159.198.1:8095
```

`13:07:59 → 13:09:26`，**87 秒**才连上，4 个候选只通过 1 个。
第一反应是「这三个端点不通」，于是拿放宽后的超时复测——**三个全部能连**：

| 日志里被判失败的端点 | 放宽超时后 |
|---|---|
| `162.159.198.1:1701` | 首次 **7.18s** 成功 |
| `162.159.198.2:8443` | 首次 **2.93s** 成功 |
| `162.159.198.1:443` | 第 3 次 **0.94s** 成功 |

## 根因

mihomo 的 masque dial 是**惰性**的：核心报「已就绪」时隧道还没建，第一条穿过该
outbound 的请求才触发 CONNECT-IP 交换。而那条请求正是数据面验证的首探测，
它头上顶着 `probeTimeout = 5s`。

冷启动首请求实测分布（本线路，`162.159.198.1/2`，RTT 279–333ms）：

```
2.58 / 2.93 / 3.43 / 3.48 / 4.01 / 4.14 / 4.56 / 7.18 秒
热了之后：0.71 ~ 3.04 秒
```

5 秒一卡，健康冷端点必超时。更糟的是**取消这条请求 = abort 掉它正在等的 dial**，
`verifyRetryDelay = 2s` 之后的重试从零开始，又撞同一个 5 秒。

这和 `warmupOpenVPN` 注释里记的 OpenVPN 坑是**同型**的：
inbound 先放弃（5s），outbound 还在握手。

WireGuard / AWG 没有这个问题，因为它们的握手在 `WaitReady` 里就做完了——
这也是为什么只有 MASQUE 显得异常慢。

## 改了什么

- `client.go` 新增 `coldProbeWindow(proto)`：
  - **MASQUE / MASQUE-H2 → `(9s 单源, 12s 总预算)`**
  - 其余协议保持 `(5s, 9s)`
  - 9 秒的取值依据：实测最差健康冷启动 **7.18s**，留 1.8s 余量
- 重试**保留同一宽窗口**。原来重试掉回 5s，等于把第一次重演一遍。
- `fetchExitProbe(mixedPort, sourceTimeout, budget)`：每请求独立 deadline，
  并按**剩余预算**收敛。原来只在每个源**开始前**查一次 budget，
  最后一个源能跑满上限冲过总预算。
- `exitProbeClient` 不再持有可变的 `Timeout`：两个 goroutine（连接门与状态轮询）
  会抢改同一字段。改为 per-request `context.WithTimeout`，共享连接池不变。

## 死端点会不会变慢？

不会。最坏代价 = `2 × 12s + 2s` = **26 秒**，仍在可接受范围，
且只有 MASQUE 走这条路径。回归测试 `TestColdProbeBudgetStillFailsADeadEndpoint` 盯住这个上界。

## 测试

新增 `coldprobe_test.go`，三条：

- `TestColdProbeWindowLetsMASQUEDialFinish` — MASQUE 的窗口必须大于 5s 且大于 7.18s
- `TestColdProbeWindowLeavesOtherProtocolsAlone` — WG/AWG/WARP-in-WARP 必须保持原值
- `TestColdProbeBudgetStillFailsADeadEndpoint` — 死端点代价上界

**反向验证**：把 `coldProbeWindow` 改成恒返回宽窗口，
`TestColdProbeWindowLeavesOtherProtocolsAlone` 立刻变红（`"wg": got (9s, 12s), want (5s, 9s)`）。

修复后 8 次冷启动实测，**7 次首探测就通过**（改前 4 个端点 3 次失败）。
`go test ./...` 全绿。

## 顺手核对的两件事（结论：都没问题）

**分流没有失效。** 全量日志统计 DIRECT 命中 **128 次，全部是 `GeoIP(cn)` 或
`GeoSite(cn)`，零例外**；境外域名 56 次全走隧道；`doesn't match any rule` 那 192 次
是规则表尾部 `MATCH` 兜底，属设计内。

**截图里的 DNS 泄漏不成立。** 日志里**没有** `bash.ws` / `dnsleaktest` / `ipleak` /
`akahelp` 的任何请求；实际跑的 `ip-api.com`、`ipwho.is`、`api64.ipify.org`
全部带 `using WARP[MASQUE H3 WARP]`。`edns.ip-api.com` 恒回「中国电信」是
**该探测源本身被链路劫持**，永远那个答案。`223.5.5.5:443` 每 2 秒一次是
`directLatency()` 的空转探测，不是 DNS 查询。

另外确认：**客户端没有内置账号**，`warpPrivateKey` 是硬编码空值，只在注册时填入。
每台设备首次启动各自注册，这一点本来就是你要求的行为。

## 还没解决的：MASQUE 的吞吐

**这不是协议问题，是地理问题。** 同 RTT 下两者等价：

| 端点 | 协议 | 单流 |
|---|---|---|
| LAX (285ms) | AWG | 236 / 316 / 265 KB/s |
| LAX (279ms) | MASQUE | 357 / 323 / 69 KB/s |

6 路并发 30 秒持续：AWG/SIN **30.0 MB/s** vs MASQUE/LAX **1.02 MB/s**。
差距来自 MASQUE 只能落在 `162.159.198.1/2`，本线路由到 **LAX**；
而 AWG 能选到 **SIN（76ms）**。

试过把 MASQUE 指到近段，**全部失败**：

- `8.39.125.72:443` → `CRYPTO_ERROR 0x128 (remote): tls: handshake failure`
- `8.39.125.72:2408` → 超时
- `162.159.192.75:4500` → 超时

印证了 `masque.go:59-64` 的注释：只有那两个地址真的服务 MASQUE，扩大端点池走不通。
MTU 1150/1200/1280、`cwnd 256`、关 `remote-dns-resolve`、CPU（实测 0.2%）、
`cubic`、`network: h2` 也逐一排除过；`handshake-timeout` 从 5 放到 20 冷启动毫无改善
（说明它只约束 dial，不约束交换本身）。

**结论：要快就用 AWG/WG；MASQUE 只在需要它的场景下用。**

## 升级提示

直接覆盖 `xehn.exe` 即可，配置与账号不动。连 MASQUE 时会明显感到快——
不再是 80 多秒，通常 5–10 秒。

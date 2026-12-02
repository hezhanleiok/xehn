# XEHN Android 0.2.105

**这一版只做一件事：把 0.2.104 那个把出口搞挂的改动撤掉，让数据面回到你说「快」的 0.2.99。**

---

## 一、你给的日志证明了什么

`xhwarp-log-20261202-115209`（669 行，`UI 启动 0.2.104(107)`）：

```
[tunnel] WARP 前置改用内核出站（8.35.211.113:2408，awg jc=6）：出口不再经本地 SOCKS 桥
[tunnel] OpenVPN 出口：中继 kr-222.102.135.142-995 未能起来（出口在 32s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 kr-210.223.191.140-1232 未能起来（出口在 32s 内没能开始转发: Timeout）
[tunnel] OpenVPN 出口：中继 kr-220.124.16.159-995 未能起来（出口在 32s 内没能开始转发: Timeout）
[engine] 连接失败: 试了 3 个 OpenVPN 中继都没能开始转发
```

`[WG](warp-base)` 在日志里是起来的（`UAPI: Updating…` / `peer - UAPI: Created` /
`Interface up requested` / `receive incoming receive - started` 都在），但**一次握手都
没完成**。

**最可能的原因**：同一把账号密钥同时跑了两条 WARP 会话 —— 本引擎的 netstack 已经用这份
账号拨通了一个端点（SOCKS 桥要靠它），mihomo 又用同一把 key 拨第二个端点。Cloudflare
按 key 绑会话，第二条起不来。电脑版没有这个问题：它只有 mihomo 那一条。

**我不再拿这个当结论去改。** 这一版先把它关掉。

## 二、回退

`warpBase` 重新固定为 `nil`，`BuildConfig` 走原来的 `socks5` + `dialer-proxy: warp-bridge`。

0.2.104 的渲染代码保留但不接线，并加了护栏：

```go
func TestKernelWARPBaseStaysOff(t *testing.T) { ... }
```

谁再把它接回去、或者再调用 `warp.CurrentEgressBase()`，测试立刻红。要重新启用，
必须先解决「同一把 key 两条会话」，并且拿出可复现的验证。

## 三、验证：与 0.2.99 逐字节相同

这是这一版唯一值得看的东西。用 `git worktree` 把 0.2.99 的代码树拉出来，两边用
**同一份测试**渲染同一份出口配置（端口全部固定），逐字节 diff：

| 场景 | 行数 | 结果 |
|---|---|---|
| WARP 模式 + OpenVPN 出口 | 80 | **diff 为空** |
| 订阅模式 + OpenVPN 出口 | 90 | **diff 为空** |

也就是说这一版交给 mihomo 的配置，和你之前说「快」的那一版**完全一致**。
0.2.100 / 0.2.101 / 0.2.102 的改动都不出现在渲染结果里（出口 IP 补全、流量读数、
wwarp 的 MTU 都不改配置）。

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
```

## 四、这一版没做什么

- 没动 WARP 隧道的参数、没动出口的候选顺序、没动 DNS。
- 没动赛风那条链路。

赛风那条（新加坡节点下行 2 兆 / 上行 10 兆）这次**没有日志证据**，我不动它。
要查它需要一次带赛风出口的日志，我要看的是：

```
[tunnel] <端点> 上游实测 ≈X KB/s，达标
[tunnel] 上游就绪（awg 出口 …，本地 SOCKS …），叠加 Psiphon…
[vpn] 出口实测速度 …
```

上行比下行快一个量级，通常是「下行链路被限」而不是「节点慢」，但这句话在拿到
那三行之前只是猜测 —— 所以这一版不碰。

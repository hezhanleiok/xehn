# XEHN Android 0.2.97

**测试范围**：WARP 模式 + 订阅模式（用户实测日志 `xhwarp-log-20261201-033208`，356 行）。
本轮三个问题里，**两个是 bug（已修）**，**一个是物理上限（不修）**。

---

## 结论速览

| # | 现象 | 定性 | 处理 |
|---|---|---|---|
| 一 | WARP + OpenVPN 出口，刷新测试全绿，点连接 **9 次全失败** | **硬回归**（0.2.96 引入） | 补一行 `SocksInternal: true` |
| 二 | 同一新加坡节点：WARP 出口 5–6 MB/s，订阅出口 30–40 MB/s | **物理上限**，非 bug | 不改代码，写清链路 |
| 三 | 订阅模式 + 赛风出口，空闲一会儿就「自动断开重连」 | **误判**（0.2.95 只修了一半） | 加第二道判死门闩 |

---

## 一、刷新正常、连接失败 —— 两个参数只传了一个

### 现场

日志里同样四行，**重复出现 9 次**，每次点连接都是这个形状：

```
[tunnel] [warp] 8.6.112.189:2408 上游实测 ≈23088 KB/s，达标
[tunnel] [warp] 出口 104.28.245.200 (CN)
[tunnel] [warp] 本地 SOCKS5 已监听 127.0.0.1:38319（仅本机）
[engine] 连接失败: WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）
```

注意第三行 —— **端口明明白白印着 38319**，下一行却说「没拿到」。这不是「没开」，是「开好了但取不回来」。

### 根因

0.2.96 把 OpenVPN 出口的前置桥从「复用用户本地代理地址」改成独立监听 `127.0.0.1:0`（内核选端口）。
改的时候补了 `SocksRequired: true`，**漏了 `SocksInternal: true`**。

这两个参数管的是两件事，容易混：

| 参数 | 作用 | 漏传的后果 |
|---|---|---|
| `SocksRequired` | bind 失败就整次拨号失败，不静默降级 | 会拿到一条「WARP 通了、出口永远握不上手」的会话 |
| `SocksInternal` | 监听记进 `s.ln`（内部）还是 `s.userLn`（面向用户） | `InternalSocksAddr()` 只认 `s.ln` → 恒返回 `""` |

`warp/session.go:606`：

```go
if internal {
    s.ln = ln
} else {
    s.userLn = ln
}
```

`InternalSocksAddr()`（`session.go:775`）只读 `s.ln`，nil 时返回空串。
所以监听一直活着（所以日志印得出 38319），但 `InternalSocksAddr()` 取不回来，
代码在「桥的真实端口取不回来」这一步 `return` 了 —— 第 208 行那句报错。

### 为什么 0.2.96 会漏

不是系统性问题，是孤立漏传。`warp/psiphon.go` 的两处上游用法**本来就同时**传了两个参数
（第 1245、1470 行），只有新加的 OpenVPN 桥这一处漏了。

### 修法

`engine/egress_native_warp_openvpn.go`：

```go
SocksRequired: true,
// **必须是内部监听**（SocksInternal），否则下面 InternalSocksAddr() 恒为空。
SocksInternal: true,
```

### 护栏

`engine/endpoint_cache_test.go` 新增 `TestWARPOpenVPNBridgeIsInternal`，断言三件事：
出现 `SocksInternal: true`；它在 `SocksRequired: true` 之后且距离 < 4096 字节
（保证在同一个 `Dial` 字面量里，不是加到了别的调用上）；`ListenUserSocks` 仍在
（用户的「本地代理 / 局域网共享」不能因为这个改动丢掉）。

---

## 二、WARP 出口 5–6 MB/s vs 订阅出口 30–40 MB/s

### 这不是 bug

看第 30 行的落地信息：

```
[engine] 出口信息：Cloudflare WARP · AS13335 Cloudflare, Inc. · 共享代理 · LAX
```

`LAX` = 洛杉矶。本机在 CN，于是链路是：

```
手机(CN) → WARP(LAX) → 赛风新加坡 → 目标
                ↑ 多出来的一跳，约 +170ms RTT
```

订阅模式是：

```
手机(CN) → 赛风新加坡 → 目标
```

**少一跳，而且 WARP 那跳是「共享代理」** —— 同一个 colo 上所有人在排队。

### 为什么差这么多

赛风是 SSH/OSSH 隧道，单条 TCP 连接的吞吐 ≈ 窗口 / RTT。
真实浏览一个网页就是一条流，所以测出来的 5–6 MB/s **就是这条链路的单流上限**，
不是「我们哪里写错了」。

日志里刷新阶段有 95 个节点、43 个握手成功、43 个测到速度 —— 说明网络和节点都没问题，
差的是物理路径。

### 结论

**不改代码。** 能动的只有两件事：缩短前置那一跳（换 WARP colo / 不走 WARP），
或者改用订阅模式。本轮未动协议层，未调 `LimitTunnelProtocols`。

---

## 三、赛风出口「自动断开重连」是误判

### 0.2.95 修的是什么

0.2.95 加的门闩叫 `countersTrustworthy()`，解决的是「**读不到**字节」：
网卡统计被 SELinux 挡住，计数器恒 0，于是空闲判死。

本次是另一类：**读得到，但它天然就是 0**。

### 为什么天然是 0

赛风的实时字节来自 `BytesTransferred` 通知（`EmitBytesTransferred = true`），
tunnel-core 在 `tunnel.go:2062` 做 `recentBytesSent.Swap(0)`。
它数的是 **packet tunnel 上的 IP 载荷**，**不含 SSH/OSSH 保活**。

于是：用户什么都不做 → 没有载荷 → 计数器真的是 0 → 30s 后判死 → 重连。
可实际上隧道活得好好的，保活包一直在走。

日志里那句「保活也没有回包」对赛风是**错的** —— 保活根本不进这个计数器。

### 修法

`engine/engine.go` 新增 `egressIdleVerdictUsable()`，作为第二道门闩：

```go
func (e *Engine) egressIdleVerdictUsable() bool {
    switch e.subEgressKindNow() {
    case "psiphon":
        return false          // 计数不含保活，零流量 ≠ 出口死了
    case "openvpn":
        if wb := e.warpBackendOf(); wb != nil && wb.NativeEgressActive() {
            return false
        }
        return true
    }
    return true
}
```

接在 `startStats` 的零流量兜底分支里，和 0.2.95 的 `countersTrustworthy()` 串联：

```go
} else if !e.egressIdleVerdictUsable() {
    if !egressIdleVerdictWarned {
        egressIdleVerdictWarned = true
        e.sess.logf("[engine] 出口 %s 的字节计数只统计载荷、不含保活："+
            "「零流量」不作为判死依据（改为依赖真实探测）", egressKind)
    }
} else {
    // 原判死逻辑
}
```

### 两道门闩的分工

| 门闩 | 回答的问题 | 命中时 |
|---|---|---|
| `countersTrustworthy()` | 这个数字**准不准** | 不准 → 不看数字 |
| `egressIdleVerdictUsable()` | 数字准，但**能不能拿它判死** | 不能 → 不看数字 |

### 护栏

`engine/egress_idle_test.go` 新增 `TestEgressIdleNeedsVerdictGate`，断言
`egressIdleVerdictUsable()` 存在、真的接进判死分支、赛风被豁免、原生 OpenVPN 被豁免。

---

## 文件改动

```
CHANGELOG.md                        +95
docs/pitfalls.md                   +202   （第 66、67 节）
engine/engine.go                    +67
engine/egress_native_warp_openvpn.go +18
engine/egress_idle_test.go          +40
engine/endpoint_cache_test.go       +39
```

## 验证

```
go test ./...             全绿（需 GOTOOLCHAIN=go1.26.10）
aar 30.19 MB / so 86.84 MB   与 0.2.96 同量级，无膨胀
apk 89.53 MB / versionCode 100 / versionName 0.2.97
签名 286acfb85c10c75c67b543f80c55334c57ca44657ea65b2b1585e9fda3d5498d（可覆盖安装）
sha256 3d340177cc53eeb6b5b9734b32f2d29c841d094bbbcc2b1e34b045905e49b17d
```

> 测试必须钉 `GOTOOLCHAIN=go1.26.10`。本机默认 Go 1.27.3，而 psiphon-tls 在 `init`
> 里用反射校验 `crypto/tls.ConnectionState` 的字段布局，1.27 加了一个字段 → panic
> （`struct field count mismatch: 18 vs 17`）。

so 内已确认含本轮新文案：`的字节计数只统计载荷、不含保活`、`「零流量」不作为判死依据`、
`egressIdleVerdictUsable`、`WARP 前置的本地 SOCKS 没有拿到实际端口`。
（`SocksInternal` 是 Go 字段名，编译后不进二进制，不能用它做验证。）

## 还没解决的

- **赛风出口除首个节点外普遍 1–2 MB/s**（与 0.2.96 同一结论）。要提速得动协议层，单独一轮。
- **WARP colo 落在 LAX**。如果能固定到亚洲 colo（NRT/HKG/SIN），问题二的带宽能直接改善。
  这属于 WARP 注册与端点选择策略，需要单独立项。

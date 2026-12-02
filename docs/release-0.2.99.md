# XEHN Android 0.2.99

**测试范围**：WARP 模式 + OpenVPN 出口（用户实测日志 `xhwarp-log-20261202-123307`，4640 行）。

先说一句：0.2.98 的 UDP ASSOCIATE **生效了**。日志里第一次出现

```
[tunnel] WARP 前置候选：0 个 tcp + 1 个 udp（桥已支持 UDP ASSOCIATE）
[tunnel] OpenVPN 出口已开始转发（gb-80.76.58.193-8059，第 1 次探测，5s，538ms）
```

节点真的连上了。这一轮处理的是它下游暴露出来的四个问题。

---

## 结论速览

| # | 现象 | 根因 | 验证方式 |
|---|---|---|---|
| 一 | 连上但所有网页打不开 | 内核自己的 DNS 查询被自己的 `dns-hijack` 接住 | 本地 DNS 上游实验（可证伪） |
| 二 | 反复断开重连 | 读数恒 0 被当「出口死了」 | 日志 + 代码路径 |
| 三 | 闪退 | dup 失败后仍用失效 fd | tombstone + 日志时序 |
| 四 | 排名第一节点失败就整条失败 | 只给引擎 1 个候选 | 日志 `候选 1 个` |

---

## 一、连上了但所有网页打不开

### 现场

所有域名请求都是同一个形状：

```
[DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53
[TCP] dial 订阅出口 ... --> android.apis.google.com:443
      error: dial tcp 10.211.1.137:53761->198.19.0.10:443: context deadline exceeded
```

`10.211.1.137` 是隧道内的本机地址，`198.19.0.10` 是 fake-ip 池里的**假地址**。
等于往 VPN 里发一个只在本机有意义的地址，必然不通。

而预热用的是字面 IP（`http://1.1.1.1/`），所以「已开始转发」和「全部超时」
能同时成立 —— 这也解释了为什么 0.2.98 看起来「连上了」。

### 根因：两个列表撞了

```yaml
tun:
  dns-hijack: [any:53]              # 把内核自己的上游查询也接住了
dns:
  nameserver: [1.1.1.1, 8.8.8.8]   # 正是下发给应用的那两个地址
```

内核解析域名 → 查询发往 `1.1.1.1:53` → 进 tun → **被自己的 dns-hijack 抓走**
→ 自己的 fake-ip 中间件回一个 `198.19.x.x` → L3 出口把假地址塞进隧道。

订阅模式一直没暴露，是因为它的节点 `server` 已经是 IP 字面量，内核根本不用
解析域名；只有 L3 出口（openvpn）必须把域名解析成真实 IP。

### 一次自我纠错（这段比结论更重要）

最初的判断是「fake-ip 把假地址写进了共享缓存，L3 出站自己解析时又拿了回来」，
对应的修法是给出口加 `remote-dns-resolve` + `dns: [1.1.1.1, 8.8.8.8]`。

改完之后先写了个实验去证实它 —— 结果是**反证**：

```
客户端拿到假地址 198.19.0.4；FindHostByIP="xehn-fakeip-probe.example"(found=true)
内部解析器返回 203.0.113.77   ← 上游给的「真实地址」，不是假地址
```

（实验用本地 DNS 上游回 `203.0.113.77`，fake-ip 服务端回 `198.19.0.4`，
不依赖任何外网。）

所以内部解析器是干净的，假地址只能来自「上游查询被劫持」。而
`remote-dns-resolve` 配的 `1.1.1.1` 同样会被劫持 —— 那条修法原地打转，
已回退。

**教训：能在本地跑出「反证」的实验，要在改代码之前做。**

### 修法（必须成对）

- `dns-hijack` 收窄成 `["1.1.1.1:53", "8.8.8.8:53"]` —— 只接应用发往这两个地址的；
- 内核自己的上游换成 `8.8.4.4` / `9.9.9.9`，避开这个劫持。

应用侧不变：VpnService 下发的还是 1.1.1.1/8.8.8.8，照旧被接住、照旧拿 fake-ip。

---

## 二、反复断开重连

```
[engine] 出口模式 36 秒内 tun 上零流量（保活也没有回包）：判定出口数据面已死
[vpn] 出口长时间无数据，自动重连（第 1 次）
```

同一时刻 mihomo 还在 `handshake complete`、还在解析域名 —— 隧道是好的。

### 根因是两层

1. `dataCounters` 用 `Egress == "sub"` 限定「能不能读内核的 /connections」。
   WARP 模式 + OpenVPN 的 `Egress` 是 `"openvpn"`，被挡在门外 → 回落到
   `Session.Counters()`；而 netstack 模式**没有** tun 设备计数器
   （`wgTunnel.byteCounter` 为 nil）→ 恒 0。
2. `egressIdleVerdictUsable` 靠 `NativeEgressActive()` 决定要不要豁免，而它
   要求 `subExitNodeID != ""`。真机上这个字段是空的（全工程只有
   `markNativeEgressReady` 一处写），于是豁免没生效。

### 修法

- `dataCounters` 按 `nativeEgress` 取内核读数，不再要求 `Egress == "sub"`；
- `NativeEgressActive` 改判「内核在跑」（`subPorts != nil`），
  并把判据打进日志：`判定出口数据面已死（kind=openvpn，原生出口=true）`。

---

## 三、闪退

```
[app] 正常退出（服务停止）                                   ← 用户点了断开
[tunnel] 注意：dup tun fd 失败（bad file descriptor），仍直接用原 fd
[mihomo] [TUN] Tun adapter listening at: xehn-sub(fd=198)…
SIGABRT fdsan: fd 198 is owned by unique_fd 0x7be92bba3c, was expected to be unowned
```

时序清清楚楚：用户点断开 → Kotlin 关掉 PFD → 连接协程还在跑 → `dup` 拿到
`EBADF`（这就是「这个 fd 已经不归我们了」的直接证据）→ 0.2.98 只打了句警告
就继续用 → mihomo 启动后又关了一次，而那个号已经被系统回收给别的对象
（`unique_fd`）→ fdsan abort。

**修法**：

- dup 失败**整次失败**（WARP 模式与订阅模式两条路径都改）；
- 启动内核前先看 `ctx.Err()`，连接已被取消就不往下走。

---

## 四、排名第一的节点连不上就整条失败

```
[vpn] 固定节点 gb-80.76.58.193-8059（GB）同国没有其它可用节点：中继挂了只能整条重连
[engine] OpenVPN 出口 = GB家宽01（GB），候选 1 个
```

WARP 模式只把**一个**节点交给引擎 —— 那是自研包泵时代的限制（每换一个节点
要重新 `establish()` 一次系统 VPN，真机上第 3~5 次之后进程直接消失）。

原生出口不是这样：一次 establish、一个内核，换中继只是把出口组切到配置里
已经渲染好的 `openvpn-exit~1/~2`，不动 tun、不重建配置。

**修法**：交给引擎**同国前 3 个**候选。只取同国，不越过用户的地区选择。

---

## 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
aar 30.19 MB / so 86.87 MB   与 0.2.98 同量级
apk 89.55 MB / versionCode 102 / versionName 0.2.99
签名 286acfb85c10c75c67b543f80c55334c57ca44657ea65b2b1585e9fda3d5498d（可覆盖安装）
sha256 0e40ff556949f92e5a47b6858e8da19309e604ed5360f3b4ca3aec56058b6906
```

so 内已确认含本轮改动：`1.1.1.1:53`、`8.8.4.4`、`9.9.9.9`、`原生出口=`、
`系统 tun 已失效`、`桥已支持 UDP ASSOCIATE`。

本轮新增的验证都**能被证伪**，不是「跑一下不报错」：

| 测试 | 它证明了什么 |
|---|---|
| `TestInternalResolverIgnoresFakeIP` | 内部解析器拿到的是真实地址 —— 假地址只能来自劫持。同时钉死「remote-dns-resolve 不是正确修法」 |
| `TestResolverDNSMustNotCollideWithHijack` | 两个列表不许有交集（这次根因的最小不变量） |
| `TestDNSHijackOnlyAppServers` | 渲染结果里不许再出现 `any:53` |
| `TestMihomoAcceptsNarrowHijack` | `ip:53` 写法这个版本的 mihomo 认（格式错是解析期失败，内核根本起不来） |

## 还没解决的

- **WARP 前置隧道要 19s 才就绪**（端点扫描 + 出口验证 + 上游测速）。
- **同国没有备选时仍然只能整条重连**（用户固定了一个冷门节点时）。
- 电脑版把 WARP 直接渲染成 mihomo 的 `wireguard` 出站，整条链在同一个内核里，
  没有 SOCKS 这一跳。手机端要拉平得把 awg 参数搬进 mihomo 出站，单独一轮。

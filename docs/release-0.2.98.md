# XEHN Android 0.2.98

**测试范围**：WARP 模式 + OpenVPN 出口（用户实测日志 `xhwarp-log-20261201-212714`，512 行）。
用户报两件事：**点连接仍然失败，而且会闪退**。

---

## 结论速览

| # | 现象 | 定性 | 处理 |
|---|---|---|---|
| 一 | 点连接后闪退 | **tun fd 双主**，fdsan abort | dup 一份再交给内核 |
| 二 | 22 个候选只进 1 个，连不上 | **桥只支持 TCP**，把 95% 的节点扔了 | 补 UDP ASSOCIATE |
| 三 | 预热每次恰好 5 秒 | **判据比被测对象严**（入站 5s 上限） | 改走内核 API，15s 预算 |
| 四 | `tcp-client` 被渲染成 `udp` | 两处归一化，一处是错的 | 只留一处，认不出就报错 |
| 五 | 日志里一条 `[mihomo]` 都没有 | 这条路径没注册 logf | 接上 |

---

## 一、闪退：同一个 fd 两个主人

tombstone 原文：

```
SIGABRT  fdsan: failed to exchange ownership of file descriptor:
fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
```

`fd 171` 就是上一行日志里 `系统 VPN 已启用（tun fd=171, MTU=1280）` 那个 tun。

0.2.96 新写的 `startNativeWARPOpenVPNKernel` 把它**原样**塞进 mihomo 的
`tun.file-descriptor`。sing-tun 在 `Shutdown()` 时直接 `close(fd)`，而它的
fdsan owner tag 仍属于 Kotlin 的 `ParcelFileDescriptor` —— Kotlin 随后关同一个号
就是「双主」，native abort。**Java 层 catch 不到，只能从所有权上根治。**

订阅模式那条路（`warpbackend.go` 的 `dupTunFD`）早就是这么做的，这条新分支漏了。

修法：`dupTunFD` 一份再交给内核，失败路径负责关掉副本。

顺带修掉一个静默 bug：

```go
if serr := subout.Start(yamlText); err != nil {   // 检查的是 err，不是 serr
```

内核启动失败不会被捕获，函数会带着「成功」继续往下走。

---

## 二、连接失败：桥只支持一半协议

日志里这三行是全部线索：

```
[vpn] 固定节点 jp-60.100.42.123-1417（JP）同国备选 21 个：…
[engine] OpenVPN 出口 = JP家宽01（JP），候选 1 个
[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 … + 0 个备选中继）
```

**22 个同国候选，只有 1 个进了候选表。** 原因在 `buildWARPOpenVPNEgress`：

```go
if proto := normalizeOVPNProto(cfg.Proto); proto != "tcp" { skippedUDP++; continue }
```

注释写着「桥只支持 TCP」—— 这是实话：warp-bridge 是我们自己的 SOCKS5，当时
只实现了 CONNECT。而 VPN Gate 的节点**绝大多数是 udp**。

于是「能不能连上」完全押在那唯一一个 TCP 节点上，它一旦拨不通就是 100% 失败。
用户看到的正是「刷新测速全正常、点连接必失败」。

**这不是过滤写错了，是能力缺了一半、用过滤把它藏起来。** 过滤让代码看起来自洽，
代价是把 95% 的候选静默扔掉，日志里只剩一句「候选 1 个」。

修法：补上 **SOCKS5 UDP ASSOCIATE**（`warp/socks_udp.go`，RFC 1928 的单跳
无分片子集），然后删掉过滤。现在 udp 节点经

```
mihomo openvpn 出站(udp) → UDP ASSOCIATE → 本地 UDP socket
                          → WARP netstack 的 UDP → VPN Gate
```

拨出。mihomo 的数据报格式与 RFC 完全一致
（`transport/socks5/socks5.go:500` 的 `{0,0,0} + addr + payload`），可以直接对接。

> 这个开关**只对 WARP 模式那条桥开**（`subout.Options.BridgeUDP`）。
> 订阅模式那条桥保持 `udp: false`：写 true 会让 mihomo 先试 UDP ASSOCIATE，
> 服务端不支持就整个 outbound 不可用（真机 2026-11-13 的 health check 全 65535）。

---

## 三、预热：判据比被测对象还严

失败节奏是**每次恰好 5 秒**：

```
[tunnel] 订阅模式 + OpenVPN：出口握手中…（17s，第 3 次）
[tunnel] 订阅模式 + OpenVPN：出口握手中…（35s，第 6 次）
[tunnel] …（出口在 32s 内没能开始转发: HTTP 502）
```

`HTTP 502` 是 mihomo 的 HTTP 入站在**出口拨号失败**时回的，不是 API 错误。
5 秒 = `C.DefaultTCPTimeout`：

```go
// tunnel/tunnel.go:574
ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)  // 5s
remoteConn, err := retry(ctx, func(ctx) { return proxy.DialContext(ctx, dialMetadata) })
```

`retry` 还会在这个 5s 里重拨最多 10 次。**任何「握手需要超过 5s」的节点，
用「经 mixed-port 发 HTTP 请求」这种方式永远等不到成功** —— 判据比被测对象
还严格，日志上就是一个整齐的「每次 5 秒」。

修法：

- 预热改走内核 API `/proxies/{name}/delay`：超时**我们给**（15s）、只拨一次、
  失败时把内核的原始错误文本带回来；
- 目标是**字面 IP**（`http://1.1.1.1/`），绕开 DNS —— 出口没起来时解析域名
  本身要经这条出口，是个死结，只会把失败伪装成「握手超时」；
- 老的 mixed-port 探测保留为 API 不可用时的兜底。

### 顺带：这条路径原来没有日志

`subout.SetLogf` 只在 `PrepareSubNodes` / `StartSubMode` / `TestSubNodeDelays`
注册过。WARP+OpenVPN 走的是 `Connect`，没注册 —— 512 行真机日志里
**一条 `[mihomo]` 都没有**，而出口握不上手的原因只在那一层写着。

现在接上了。**日志被丢掉比日志报错更糟**：报错至少知道有错。

---

## 四、潜伏 bug：`tcp-client` 被渲染成 `udp`

```go
// 旧代码
proto := strings.ToLower(strings.TrimSpace(cfg.Proto))
if proto != "udp" && proto != "tcp" { proto = "udp" }
```

VPN Gate 的 TCP 节点写的是 `proto tcp-client`。它既不是 `udp` 也不是 `tcp`，
于是**被静默改写成 udp**。而上层筛选用的是 `normalizeOVPNProto`（认
tcp-client），所以放行 —— 两层判断不一致，渲染出来就是「拿 UDP 去连一个
只开 TCP 的端口」。

这次真机那个节点 proto 正好是 `tcp`，没被触发；但**订阅模式 + OpenVPN 一样中招**。

修法：只保留 `normalizeOVPNProto` 一个入口，认不出来的协议**报错**而不是兜底。
兜底会把配置错误变成运行时故障，而且故障现场离错误现场很远。

---

## 文件改动

```
engine/warp/socks_udp.go                    新增  UDP ASSOCIATE + 数据报封装
engine/warp/socks_udp_test.go               新增  本地 UDP 回环护栏
engine/warp/socks.go                        改    握手返回命令，分发 UDP
engine/warp/session.go                      改    socksPath 带上 dialUDP
engine/warp/netstackx/tun.go                改    新增 DialUDPContext
engine/egress_native_warp_openvpn.go        改    dup fd / 去掉 TCP 过滤 / logf / 标签
engine/egress_native_openvpn.go             改    proto 只走一处归一化
engine/egress_native_openvpn_connect.go     改    预热改走 API，拆出两种探测
engine/subout/config.go                     改    Options.BridgeUDP
engine/subout/speed.go                      改    新增 ProbeProxyDelay
engine/egress_native_warp_openvpn_test.go   改    三条新护栏
CHANGELOG.md / docs/pitfalls.md             改    第 68 节
```

## 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
aar 30.18 MB / so 86.87 MB   与 0.2.97 同量级（+0.03 MB）
apk 89.55 MB / versionCode 101 / versionName 0.2.98
签名 286acfb85c10c75c67b543f80c55334c57ca44657ea65b2b1585e9fda3d5498d（可覆盖安装）
sha256 c724b970a9de1ce9aa45bd9231086492e89d0fc543862dee127ff4ef61e04af4
```

so 内已确认含本轮新文案：`桥已支持 UDP ASSOCIATE`、`避免 fdsan 双主导致闪退`、
`delay 接口返回 HTTP`、`出口 delay API 不可用`、`OpenVPN 出口握手中`。

新增护栏：

- `TestSocksUDPAssociateRoundTrip` —— 本地 UDP 回环，验握手 / 地址解析 /
  数据报封装 / 回包路径。这条能力坏了，表现是「所有 udp 节点都拨不出去」，
  而日志里只会看到 502，与「节点质量差」完全分不开。
- `TestParseSocksUDPDatagramRejectsFragments`
- `TestNormalizeOVPNProto` —— 9 种写法
- `TestNativeOpenVPNProxyKeepsTCPClient` —— `tcp-client` 必须渲染成 `tcp`
- `TestWARPOpenVPNKernelTunIsDuped` —— `BuildConfig` 必须收到 dup 后的 fd

## 还没解决的

- **WARP 模式的前置隧道要 19s 才就绪**（端点扫描 + 出口验证 + 上游测速）。
  这一轮没动，属于「连接慢」的那一半。
- **电脑版没有这一跳。** 它把 WARP 直接渲染成 mihomo 的 `wireguard` 出站
  （`dialer-proxy` 指向它），整条链在同一个内核里；手机端是
  `openvpn 出站 → socks5 warp-bridge → 我们自己的 netstack`。
  要拉平需要把 awg 参数也搬进 mihomo 的出站，是单独一轮的活。
- **预热窗口 32s × 3 个候选 ≈ 115s**，加上 19s 前置，接近 Kotlin 侧 200s 的
  连接总预算。候选再多就得同步放大预算。

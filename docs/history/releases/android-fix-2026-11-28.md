# XEHN Android 0.2.79 问题排查与修复

> 时间：2026-11-28　对象：`D:\xehn-android`（Gemini 改过 UI 的版本）
> 依据：用户提供的 `xhwarp-log-20261128-021153.txt`（2834 行）+ 代码审查

---

## 已改（本次直接落地的三处）

### 1. 连上但只有百度能开 → IPv6 被抓进黑洞

**日志证据**

```
[vpn] 系统 VPN 已启用（tun fd=197, MTU=1280）
[dns] IPv6 未开启，但防泄漏已把 ::/0 抓进隧道（不会走物理网卡）
```

**根因**

`s.ipv6 == false` 时，代码仍执行了 `addRoute("::", 0)` + `addAddress(TUN_ADDR_V6)`。
但隧道**没有 v6 出口**（WARP/MASQUE 走 v4，mihomo tun 只配 `inet4-address`）。
于是所有 AAAA 连接进 tun 后**直接黑洞**：

- Chrome / Google / YouTube 优先解析 AAAA → 进 tun → 卡到超时才回退 v4
- 百度只有 A 记录 → 走 v4 → 正常

这就是"能开百度、打不开谷歌"的完整解释。

**改动**（`WarpVpnService.kt`，两处建 tun 分支）

```kotlin
// 改前：if (v.withV6) { addAddress(v6); addRoute(::/0) }
// 改后：只有用户真的开了 IPv6 才抓
if (v.withV6 && s.ipv6) {
    vpnStep("addAddress($TUN_ADDR_V6)") { b.addAddress(TUN_ADDR_V6, 128) }
    vpnStep("addRoute(::/0)") { b.addRoute("::", 0) }
} else if (v.withV6 && !s.ipv6) {
    EngineBridge.note("[vpn] IPv6 未开启：不抓 ::/0（避免 AAAA 连接进隧道黑洞）")
}
```

**取舍**：v6 关闭时不抓，v6 连接走物理网卡（属泄漏，但可用）。要既不泄漏又可用，
把设置里的 IPv6 打开（那时隧道会带 v6 出口，抓了才有意义）。

---

### 2. 订阅延迟测试 252/252 全部超时 → 节点域名用国内 DNS 解析

**日志证据**

```
[subout] 测延迟 1/252：🇺🇸 美国 (United States) 03 - xiaohe 超时
[subout] 测延迟 2/252：... 超时        ← 一秒内几十条，是"立即失败"不是"等超时"
```

**根因**

临时内核（TUNFD=0，测延迟用）的 DNS 三项全设成 `cnBootstrapDNS`：

```go
"default-nameserver":      cnBootstrapDNS,
"nameserver":              cnBootstrapDNS,
"proxy-server-nameserver": cnBootstrapDNS,   // ← 解析节点域名
```

`proxy-server-nameserver` 负责把**节点域名**解析成 IP。国内 DNS 对套 CDN 的前置域名
会返回一个"TCP 能连、但该边缘不承载这个 SNI"的地址 → TLS 握手被拒 → mihomo 记 delay 0。

桌面版 1.1.34 追了五个版本才定位到同一件事（见 `warp-client/docs/ENGINEERING-NOTES.md §2.4`）：
同一域名，国内 DNS 给 `146.75.113.242`（TLS 失败），境外给 `151.101.x.x`（正常）。

**改动**（`engine/subout/config.go`）

新增 `overseasResolverDNS`，并把**两条建配置路径**的 `proxy-server-nameserver` 都换掉：

```go
var overseasResolverDNS = []string{
    "https://1.1.1.1/dns-query",     // DoH 443：这条网络境外 53 被墙，443 通
    "https://dns.google/dns-query",
    "223.5.5.5",                     // 兜底：错边缘也好过整表 0 个有响应
}
```

`nameserver`（解析测速 URL 用）保持国内 —— 它只要求"解析得出来"，不关心边缘。

**编译验证**：`GOOS=android GOARCH=arm64 go build ./...` 通过，`go test ./subout/` 通过。

---

### 3. Psiphon 自动连接必然失败 → 没有内置服务器列表

**日志证据**

```
[psiphon] Psiphon[Info] {"message":"awaiting embedded server entry list import"}
[psiphon] Psiphon[CandidateServers] {"count":0, ...}      ← 候选服务器 0 个
[psiphon] Psiphon[AvailableEgressRegions] {"regions":[]}
[psiphon] Psiphon Warning: failed to fetch common remote server list: ... EOF
[engine] 连接失败: Psiphon 在 1m0s 内没有建立隧道
```

**根因**

`app/src/main/assets/psiphon/` 里**只有 `client.config`，没有 `server_list.dat`**。
Psiphon 启动后没有内置入口，只能去远程拉列表；远程列表又被墙（EOF），
于是 1 分钟超时、`count:0`、连接必然失败。

**这不是"前置没走对"**——日志里上游已经就绪：

```
[psiphon] 本地 SOCKS5 已监听 127.0.0.1:41361
[psiphon] 上游就绪（awg 出口 104.28.245.200，本地 SOCKS 127.0.0.1:41361），叠加 Psiphon…
```

问题纯粹是"没有服务器可试"。

**修法**（需要你或 codebuddy 补一个资源文件）

1. 从 Windows 包 `core/server_list.dat`（265 KB）复制到
   `app/src/main/assets/psiphon/server_list.dat`
2. 启动 Psiphon 时把它的路径塞进 Psiphon 配置（二选一，取决于这个 fork 读哪个键）：
   - `EmbeddedServerEntryList`（base64 文本），或
   - `RemoteServerListDownloadFilename` / `ServerEntryListFilename` 指向 assets 解出的临时文件
3. 判断标准：启动日志里 `CandidateServers count` 必须 > 0。仍是 0 就说明键名不对。

**为什么刷新地区列表也慢**：同一条链路 —— 先要建 Psiphon 隧道才能拉地区，
隧道建不起来就必然 1 分钟超时。补上 server_list 后这一步会一起好。

---

## 未改（需要你决定，都涉及策略取舍）

### 4. WARP 连接要 10s+

**日志**

```
[tunnel] 候选端点 28 个 × 端口 [2408 500 1701 4500]（wg），预算 1m0s
[vpn] 连接中…已等待 10s
[tunnel] 8.35.211.80:2408 握手成功，验证出口…
```

28 端点 × 4 端口 = **112 个组合**，逐个试。第 2 个就成功了，但前一个失败的重试占了 10 秒。

**建议**（桌面版的经验）：

- 端口只试 `2408` + `500`（1701/4500 命中率极低）
- 上次成功的端点**排最前**（已有 `forgetEndpoint` 的"下次优先"缓存，反向利用即可）
- 失败 2 个端点后立刻并行试 4 个

改这里会动 `engine/warp/discovery.go` 的探测循环，影响面比上面三处大，
所以我没直接动。

### 5. OpenVPN 出口的刷新与测速

从这份日志看是**正常的**：

```
22:28:30 开始延迟测试：指定国家 JP · 共 44 个（真实 OpenVPN 握手 + 下载）
22:30:35 [probe] 完成：28/44 个节点测速成功
```

44 个测出 28 个，速度 17–50 KB/s，符合 VPN Gate 家宽的实际水平。
节点刷新走的是订阅前置（`[订阅+VPN Gate] 前置节点 ... + 出口节点 jp-...`），
不是直连，这一点已经符合你的要求。

Gemini 那次"优化"如果动过 `engine/warp/openvpn.go` 的探测预算，建议对照
Windows 版的参数核一遍：**预检 6s / 单节点 42s / 并发 10**。低于这个值会误杀。

### 6. 固定节点

`0.2.76` 已经修过"固定节点全卡在 tun 上导致账号被重置"的问题
（`accountFailStreak` 排除了 `errTunEstablish`）。这次日志里没复现，
需要你指定一个固定节点再跑一次才能确认。

---

## 验证清单（改完必须跑）

```
1. WARP 模式连上后：浏览器开 google.com / youtube.com（v6 黑洞问题的判据）
2. 订阅模式点「测延迟」：应有大量节点有数值，而不是 252 全超时
3. 设置 → 出口 → Psiphon：启动日志里 CandidateServers count > 0
4. 订阅 + OpenVPN 出口：连接成功且出口 IP 是 VPN Gate 的地址
5. 连续开关 5 次，检查设置里 VPN 图标是否残留
```

## 改动文件

| 文件 | 改动 |
|---|---|
| `app/src/main/java/com/xiaohe/vpn/WarpVpnService.kt` | 两处 `::/0` 抓取改为仅 `s.ipv6` 时执行 |
| `engine/subout/config.go` | 新增 `overseasResolverDNS`；两处 `proxy-server-nameserver` 改用它 |

`engine` 编译与 `subout` 单测均已通过；Kotlin 侧未编译（本机没有 Android 构建链），
改动只有一处 if 条件，语法风险低。

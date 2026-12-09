# XEHN 1.1.52 — 分流、DNS 泄漏、延迟测试速度、启动闪烁

## 一句话

四个报告都定位到了具体代码并修好：订阅模式下的境内域名原本被送去境外解析（分流「正常」但大陆站点 6% 通）、
订阅+Psiphon 的 DNS 明文泄漏、延迟测试慢 3 倍、启动时窗口闪烁。

## 1. 订阅 + 绕过大陆：境内域名被送去境外解析

**症状** ipkkm 显示「分流正常」，但大陆站点连通 **6%**、国际站点 44%，两边都不通。

**根因**（渲染出的 config.yaml 是直接证据）

订阅模式的渲染器为了让 CDN front 域名不被国内解析器答成坏边缘，把 `opts.dns` 填成了境外列表：

```go
if opts.dns == "" { opts.dns = "8.8.8.8, 1.1.1.1" }
```

但 `domesticDNSList()` 用「`o.dns` 是否为空」来判断「用户有没有自己配解析器」。这一填，它便认为
用户显式选了境外 DNS，于是不再兜底返回国内解析器 → `haveCN` 变 false → 整条
`nameserver-policy: "geosite:cn"` **从配置里消失**。

实际渲染结果（修复前）：

```yaml
nameserver-policy:
  "geosite:geolocation-!cn": "https://8.8.8.8/dns-query#SUB-EXIT"   # 只有境外这条
```

而日志却打印 `dns=split(cn=223.5.5.5 ...)` —— 日志用的是原始 opts，渲染用的是改过的副本，两者不一致。

**后果** 境内域名也走境外 DoH 解析，而路由规则 `GEOIP,CN,DIRECT` 仍决定它直连 ——
于是每个大陆站点都在用「境外解析器给的地址」直连。

**修复** 用一个独立字段记住「这是模式默认值，不是用户选择」：

```go
if opts.dns == "" {
    opts.dnsForeignDefault = "8.8.8.8, 1.1.1.1"
    opts.dns = opts.dnsForeignDefault
}
```

`domesticDNSList` 判定时把「空」和「等于模式默认值」视为同一种情况，国内解析器回归。

修复后的配置：

```yaml
nameserver-policy:
  "geosite:cn": 223.5.5.5                                          # 回来了
  "geosite:geolocation-!cn": "https://8.8.8.8/dns-query#SUB-EXIT"
```

`TestSubscriptionBypassKeepsMainlandResolver` 盯住这条；`TestSubscriptionUserDNSIsStillHonoured`
保证用户真的配了解析器时不会被塞进国内条目。

## 2. 订阅 + Psiphon：DNS 明文泄漏

**症状** 日志里 `[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using DIRECT` 反复出现，
而同一条 `IP-CIDR,8.8.8.8/32` 规则下的 TCP 流量却正常走 `SUB-EXIT`。

**根因** `egressCarriesUDP` 先判断了订阅模式：

```go
if o.connMode == "subscription" { return true }   // ← 提前返回，没看 psiphonMode
return !o.psiphonMode
```

订阅的「载体」是用户节点，但**出口**仍然是 Psiphon 的 socks5（TCP-only）。返回 true 让 DNS 保持明文，
而 mihomo 的规则匹配器遇到 UDP + 不支持 UDP 的代理会 `continue` 到下一条规则，最终落到 DIRECT ——
查询从家宽地址明文发出，出口 IP 被藏起来了。这就是一次真泄漏。

**修复** 先看出口类型，再看载体：

```go
if o.psiphonMode { return false }      // 出口是 Psiphon，永远不带 UDP
if o.connMode == "subscription" { return true }
```

DNS 因此升级为 `https://8.8.8.8/dns-query#SUB-EXIT`（DoH 走 TCP，能过 Psiphon）。

`TestSubscriptionPsiphonDNSIsDoH` + `TestSubscriptionWithoutPsiphonKeepsPlaintext` 成对盯住：
有 Psiphon 必须 DoH，没 Psiphon 必须保持用户原样。

## 3. 延迟测试慢 3 倍

**症状** 20 个节点测一次要十几秒，FlClash 几乎立刻出结果。

**根因** 一次延迟测试启动了**两个**临时核心：第一个测延迟，第二个测国家。每个都要写配置、
起进程、轮询就绪，实测**单次核心启动就要 32 秒**（要复制 61 MB 核心 + 13 MB geo 数据并强制刷盘）。

**修复** 两次合并成一次：端口预留和 `listeners:` 一起渲染进同一份配置，延迟和国家在同一个核心里跑完。

同时发现一处纯浪费：节点名已经带国家（`HK-vless`、`SG-trojan 2`），`ParseSubscription` 早就把
`ProxySpec.CC` 填好了，但国家探测只按「测速是否有结果」过滤，把 20 个已知国家的节点又全探了一遍。

实测（20 节点真实订阅）：

| 版本 | 耗时 |
|---|---|
| 修复前 | **16.4s** |
| 合并核心 | 10.6s |
| 合并 + 跳过已知国家 | **5.2s** |

`TestPortsForSkipsNodesWithKnownCountry` 和 `TestPortsForAllKnownMeansNoProbe` 盯住跳过逻辑。

> 关于延迟数值本身：实测 FlClash 同一订阅显示 **781–7706ms**，我们显示 **~620ms** ——
> 我们的数值反而更低。这些是 CDN front + ws + tls 节点，握手要 4 个 RTT，慢是节点特性不是测量错误。
> 已用 A/B 排除：预解析 hosts（排除 DNS）、IP 直连、HTTP vs HTTPS 测试 URL，延迟都没变化；
> 关闭 `unified-delay` 反而涨到 2000–4700ms，说明该优化已经生效。

## 4. 启动时窗口闪烁

**症状** 打开程序时窗口明显闪一下。

**根因** 窗口**先显示**，然后才做三次可见调整：

```go
mw.Show()
u.stripCaptionBar()            // 去掉标题栏
u.fitDesignWindow()            // 改尺寸
u.constrainWindowToWorkArea()  // 移位
```

用户看到的是：窗口以默认大小带标题栏出现 → 尺寸跳一下 → 位置跳一下 → 标题栏消失。

**修复** 几何位置在显示前就摆好，`Show()` 成为唯一的可见时刻：

```go
u.fitDesignWindow()
u.constrainWindowToWorkArea()
mw.Show()
u.stripCaptionBar()   // 这一步必须留在 Show 之后：walk 在显示时才应用窗口样式
u.setWindowIcon()
u.invalidate()
```

## 5. 健康探测预算（影响 Psiphon 断线）

**症状** Psiphon 出口连一会儿就断，日志连续三次
`数据面探测失败: Get "https://api64.ipify.org": context deadline exceeded`，然后重启 Psiphon。

**根因** 探测预算 9 秒、单源超时 5 秒、源列表有 4 个。算术上只能试到 2 个：
第 1 个耗满 5 秒，第 2 个拿剩下 4 秒，预算就没了。而**从没被试到的第 3、4 个源**
（cloudflare trace、amazonaws）恰恰是能救回被过滤出口的那两个。

**修复** 预算放宽到 `3×5s+1s = 16s`，至少能试满 3 个源。

`TestProbeBudgetReachesTheSourcesItAdvertises` 盯住：预算必须覆盖 3 个源，又不能超过 3 个轮询间隔。

## 交付物

```
XEHN.1.1.52.zip   SHA256  F0FEE5750D31475CF6DD7DB4CEAC923C3AF0564F2B68C748C0047B1922F4DA2A
xehn.exe          SHA256  05D0B7788EB4484C6A227195EAD740BDE23B1C0613E8AB083B4BB41041FBA23B
```

> ⚠️ `xehn.exe` 哈希一旦发布不可重新构建：换哈希会重置 Microsoft 云信誉，被 Smart App Control 拦。

## 需要注意

- **延迟数值本身没有变快**，变快的是测试速度。数值高低取决于节点质量，不是测量方式。
- 本版没有改动任何协议或端点选择参数，连接行为与 1.1.51 一致。

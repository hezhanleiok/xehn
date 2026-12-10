# XEHN 1.1.63 — OpenVPN 出口的「支持 UDP」是假的，DNS 一直在泄漏

## 一句话

出口在日本的 OpenVPN 节点，DNS 查询却从河南电信的解析器发出去。原因是代码相信了 OpenVPN 出站的一个声明，而那个声明是假的。

---

## 一、你看到的

订阅模式 + 开 TUN + 分流全局，出口 `60.96.38.196`（日本）。

ipspot 报：

| # | 解析器 | 归属地 |
|---|---|---|
| 1 | 219.150.188.233 | China - Chinanet |
| 2 | 172.253.13.23 | Japan - Google LLC |
| 3 | 219.150.188.17 | China - Chinanet |
| 4 | 172.253.185.216 | Japan - Google LLC |
| 5 | 172.69.62.216 | Japan - Cloudflare |
| 6 | 219.150.188.29 | China - Chinanet |

**这是真泄漏**，不是误报。`219.150.188.x` 是河南电信的地址段。

## 二、日志里的那一行

```
CORE [UDP] mihomo --> 8.8.8.8:53 match Match using SUB-EXIT[OpenVPN Exit]
```

看起来一切正常：查询走了 OpenVPN 出口，规则匹配到了 `SUB-EXIT`。

**问题就藏在这行「看起来正常」里。**

## 三、根因：一个假声明

`egressCarriesUDP` 判断出口能不能承载 UDP，原来是这样写的：

```go
if o.connMode == "subscription" {
    if o.openvpnMode {
        return true        // ← 因为 openvpn 出站声明了 udp: true
    }
```

而 `third_party/mihomo/openvpn` **只有 TCP 通道，没有数据报路径**。声明是假的。

mihomo 的规则循环里有这么一段：

```go
if metadata.NetWork == C.UDP && !adapter.SupportUDP() { continue }
```

因为声明了 `udp: true`，`SupportUDP()` 返回 true，这个判断不成立，规则继续匹配到
`SUB-EXIT[OpenVPN Exit]`，然后数据报被丢进去 —— 那里没有路。

更糟的是 `continue` 的语义：它跳到的是**下一条规则**，不是下一个候选节点。
一旦解析器自己的 IP-CIDR 规则匹配上、而目标代理又接不住 UDP，剩下的规则全部被跳过，
最终落到 `MATCH → DIRECT`。

于是明文 UDP 53 从物理网卡直接出去，被 ISP 的透明劫持接住。**出口藏起来了，解析记录全被看见。**

## 四、这不是第一次

1.1.51 修过一模一样的机制，那次出口是 Psiphon 的 TCP-only socks5：

```
[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using DIRECT
```

当时把 `psiphonMode` 加进了 `egressCarriesUDP`。但 OpenVPN 这条被漏了，因为它的出站
**确实**声明了 `udp: true` —— 看起来和 Psiphon 不一样，实际上是同一种病。

而且这次连 `connMode` 都不该参与判断。WARP + OpenVPN 在函数末尾 `return true`，
泄漏方式完全相同，只是载体不是订阅节点而已。

## 五、修复

```go
func egressCarriesUDP(o options) bool {
	if o.psiphonMode {
		return false
	}
	if o.openvpnMode {
		return false      // 出口是 TCP-only，载体是什么都无关
	}
	if o.connMode == "subscription" {
		...
	}
	return true
}
```

判断放在 subscription 分支**之前**：决定能不能承载 UDP 的是出口，不是载体。

改完之后，DNS 渲染成：

```yaml
nameserver:
  - https://8.8.8.8/dns-query#SUB-EXIT
```

DoH 走 TCP，能穿过 OpenVPN 出站。

## 六、代价

DoH 比明文 UDP 53 多一次 TCP + TLS 握手。但 mihomo 有连接复用和 DNS 缓存，
实际感知很小。**这个代价换的是一个出口在境外、解析却在国内的链路** —— 值得。

## 七、测试也错了

`TestUDPCapableExitKeepsPlaintextResolvers` 原来把 OpenVPN 归进「UDP 可用」那一组，
断言它**必须保留明文解析器**。那条断言本身就是这个 bug 的镜像：它保证 bug 存在。

现在它只测 WARP（真的支持 UDP），OpenVPN 交给三个新测试：

- `TestSubscriptionOpenVPNDNSIsDoH` —— 订阅 + OpenVPN，三种分流预设都必须是 DoH
- `TestWARPOpenVPNDNSIsDoH` —— WARP + OpenVPN，同一出口同一结论
- `TestOpenVPNDoesNotMaskPsiphon` —— 两个 TCP-only 出口叠在一起，谁也不能替谁决定

把 `return false` 改回 `return true` 验证过，前两个测试立刻 FAIL。

## 八、怎么验证

用 1.1.63 连上（订阅 + OpenVPN + TUN），然后：

1. 看日志，DNS 相关应该是 `[TCP] mihomo --> 8.8.8.8:443`，**不该再有** `[UDP] mihomo --> 8.8.8.8:53`
2. 重新跑一次 ipspot 的 DNS 泄漏检测，6 个解析器里不该再出现任何 `219.150.188.x`

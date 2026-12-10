# XEHN 1.1.64 — 打开 TUN 之后，IPv6 整条都不在隧道里

## 你报的现象

TUN 开着，订阅模式和 WARP 模式**都**报 DNS 泄漏。ipspot 一次报出 4 台解析器：

```
219.150.188.225   China - Chinanet            2 次
219.150.188.153   China - Chinanet            2 次
172.70.141.36     Singapore - Cloudflare      1 次
172.69.166.166    Singapore - Cloudflare      1 次
```

出口是香港节点（`64.110.104.30`）或者 WARP（`104.28.245.200`），可一半解析器在国内。
而且这已经不是第一次：上一个版本（1.1.63）你发的报告里也是同一个 /24
（`.233 / .17 / .29`）—— 同一条通道，一直没被关掉。

## 根因：两个洞叠在一起

### 洞一：TUN 从来没有 IPv6 地址

内核启动时自己就把话说清楚了，只是没人注意那个空的方括号：

```
[TUN] Tun adapter listening at: XEHN([198.18.0.1/30],[]), mtu: 1280, auto route: true
                                       ^^^^^^^^^^^^^^  ^^
                                        IPv4 有了      IPv6 是空的
```

mihomo 的 `auto-route` **只会为「有地址」的协议族装默认路由**。TUN 只有 IPv4，
它就只装了 `0.0.0.0/0`。物理网卡那条 IPv6 默认路由原封不动留在原地：

```
WLAN  fe80::5402:5697:420c:758%23                       （链路本地）
WLAN  240e:33e:1722:c00:7085:a539:f8d:641               （公网 IPv6，中国电信）
::/0  WLAN  fe80::5   metric 256                        （默认路由还指着路由器）
```

**所以所有 IPv6 流量都在隧道外面。** 这不只是 DNS 的问题 —— 任何 IPv6 站点都是你的
真实地址直连出去的，出口 IP 藏得再好也没用。

### 洞二：「清空 IPv6 解析器」是个空操作

双栈网卡原来走这条分支，意思是「把网卡的 IPv6 解析器清掉，这样就不会有人来问它」：

```
netsh interface ipv6 set dnsservers name=WLAN source=static address=none register=none validate=no
```

我在你这台机器上实测了这条命令：

```
exit=0，没有任何输出
→ Get-DnsClientServerAddress -AddressFamily IPv6 -InterfaceAlias WLAN
→ 仍然返回 fe80::5
```

**退出码 0、什么都不改。** 守护看到「成功」就记了一笔「DNS 守护：on」，而机器上还留着
一台就在你局域网里的解析器。Windows 把查询发给它，路由器转给电信，权威服务器看到的
来源就是 `219.150.188.x`。

洞一让 IPv6 能出去，洞二让 IPv6 上有解析器可用。**只修一条都还漏。**

## 改了什么

1. **给 TUN 一个 IPv6 地址**，两个前缀都钉死，不再依赖内核默认值：

   ```yaml
   tun:
     inet4-address: [198.18.0.1/30]
     inet6-address: [fdfe:dcba:9876::1/126]
   ```

2. **IPv6 解析器指进 TUN**，不再「清空」也不再给公共地址。原来是
   `2400:3200::1 / 2402:4e00::`（阿里 DNS）—— 那本身就是泄漏，全局路由，查询直接从网卡出去。
   现在换成 `fdfe:dcba:9876::2`，和 IPv4 的 `198.18.0.2` 完全同构：在网段内、不是本机地址，
   内核不会环回，只能交给 TUN，由 `dns-hijack: any:53` 应答。

3. **连接后复查一遍**。新增的检查会重读网卡解析器，把仍在隧道外的写进日志。
   链路本地地址（`fe80::…`）是默认路由唯一抓不到的一类，值得单独盯一次。

## 我在你机器上实测的结果

| 步骤 | 结果 |
|---|---|
| 内核校验含 `inet6-address` 的配置 | 通过 |
| 起测试内核 | `XEHNTEST([198.18.0.1/30],[fdfe:dcba:9876::1/126])` |
| 看路由 | `::/0 → XEHNTEST  metric 0`，WLAN 那条 256 退居次席 |
| 网卡 IPv6 DNS 指向 `fdfe:dcba:9876::2` | `fe80::5` 被替换，只剩 TUN 地址 |
| 解析 A 记录 | `www.a.shifen.com 124.237.178.35` |
| 解析 AAAA 记录 | `www.a.shifen.com 240e:940:602:ffe:0:ff:b0ef:36e` |
| 泄漏检测（指向 TUN） | 空，不误报 |
| 泄漏检测（指向路由器） | `[WLAN -> fe80::5]`，抓得到 |

测试用的临时内核已经停掉，网卡 DNS 和路由都还原了，`::/0` 回到 WLAN，
`www.baidu.com` 正常解析。

## 你要知道的一个代价

**IPv6 现在真的进隧道了。** 出口能承载 IPv6（WARP、多数订阅节点）就一切正常；
不能承载的出口会快速失败，由浏览器的 Happy Eyeballs 回退到 IPv4 —— 页面照开，只是不用 IPv6。

这是我们主动选的：**失败可以，泄漏不行。**

## 怎么验证修好了

1. 连上之后看 `core.log` 里 TUN 那一行，第二个方括号不该再是空的：

   ```
   [TUN] Tun adapter listening at: XEHN([198.18.0.1/30],[fdfe:dcba:9876::1/126])
   ```

2. 日志里应该出现这条，且**不带**「still outside the tunnel」的警告：

   ```
   dns guard: host resolvers now leave through the tunnel
   ```

3. 重跑 ipspot：不该再有 `219.150.188.x`。境外解析器出现 Cloudflare / Google 都正常。

4. 顺手确认 IPv6 站点能开（比如 `test-ipv6.com`）。如果出口不支持 IPv6 会显示不可用，
   这是预期内的，不是故障。

## 这一版澄清的两件事

- **1.1.63 修的不是假的。** 那个 bug（openvpn 出站声明 `udp: true` 但只有 TCP 通道，
  UDP 包被 `continue` 甩给 DIRECT）是真问题，也确实在漏。但它只是**其中一条**通道，
  修完 IPv4 之后剩下的泄漏就是这里的 IPv6。
- **1.1.61 那三张截图确实是假泄漏。** 当时所有明文 :53 都标着 `using SUB-EXIT` 或
  `using OPENVPN`，包确实进了隧道。这次不一样。

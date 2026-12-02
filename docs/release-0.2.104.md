# XEHN Android 0.2.104

你指的那件事（电脑版同样是 mihomo 核心、WARP 模式 OpenVPN 出口很快）**是对的**，
而且就是这次问题的答案。这一版把电脑版的结构搬过来了。

---

## 一、手机端比电脑版多了一跳

```
电脑版   app → mihomo tun → openvpn 出站 → dialer-proxy → wireguard 出站 → 物理网卡
手机端   app → mihomo tun → openvpn 出站 → dialer-proxy → 本地 SOCKS5 → 本引擎 netstack → 物理网卡
                                                          └────────── 多出来的一跳 ──────────┘
```

真机（`xhwarp-log-20261202-195723`）同一个节点、同一条 WARP 上游：

| 路径 | 读数 |
|---|---|
| 节点探测（本引擎自己的客户端 → WARP → 节点） | JP家宽02 **≈22.5 MB/s** |
| 出口（mihomo → SOCKS 桥 → netstack → 节点） | **≈329 KB/s** |

**68 倍。** 桥本身不慢 —— PC 上经这条桥下载实测 10462 KB/s（85.7 Mbps）。
差的是结构：openvpn 的 **TCP 传输**套在桥那条 TCP 上，两层 TCP 各自重传、互相等，
吞吐塌一个数量级。电脑版没有这一跳，所以同样的节点在它那里是快的。

## 二、修法：WARP 前置渲染成内核自己的出站

`subout.BuildConfig` 新增 `Options.WARPBase`：

```yaml
proxies:
  - name: warp-base
    type: wireguard
    private-key: <账号私钥>
    ip: 172.16.0.2
    ipv6: 2606:4700:110:...
    udp: true
    mtu: 1280
    peers:
      - server: 8.6.112.105
        port: 2408
        public-key: <对端公钥>
        allowed-ips: [0.0.0.0/0, ::/0]
        persistent-keepalive: 25
    amnezia-wg-option: { jc, jmin, jmax, s1, s2, h1..h4, i1 }
  - name: openvpn-exit
    type: openvpn
    ...
    dialer-proxy: warp-base      # ← 直接指向内核出站，没有 SOCKS 跳
```

字段名与电脑版 `wgconf.go` 的 `mihomoPeer` 一一对应。这份内核 **v1.19.34 确实支持
`amnezia-wg-option`**（`adapter/outbound/wireguard.go:86`），所以 awg 参数可以照搬 ——
明文 wg 在目标网络里常被识别丢弃，这点不能省。

引擎侧新增 `warp.CurrentEgressBase()`，把账号（私钥 / 对端公钥 / 地址 / awg 参数）
交给渲染层；端点用的是**已经扫描验证过的那个**。

**回落**：拿不到账号参数时传 nil，`BuildConfig` 自动回到 SOCKS 桥 —— 那条路是通的，
只是慢，不该因为这一项让整次连接失败。

## 三、撤掉 0.2.103 的「udp 中继优先」

那条排序是为「TCP-over-TCP 经桥」准备的。换成内核出站之后，openvpn 的 TCP 传输
直接走 wireguard 隧道，那层嵌套 TCP 不存在了 —— 排序失去理由，只会挑到更差的节点
（这也是 0.2.103 体感更差的原因之一）。已回退到 0.2.99 的候选顺序。

---

## 四、验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
```

| 测试 | 它证明了什么 |
|---|---|
| `TestWARPBaseRendersKernelOutbound` | 渲染出 `type: wireguard` + `warp-base`，出口 `dialer-proxy: warp-base`，**并且内核真的能 Start 这份配置**（字段名写错是解析期失败，内核根本起不来） |
| `TestWARPBaseAbsentFallsBackToBridge` | 没有账号参数时回落到 `socks5` + `dialer-proxy: warp-bridge` |

## 五、装上后看这两行

```
[tunnel] WARP 前置改用内核出站（8.6.112.x:2408，awg jc=6）：出口不再经本地 SOCKS 桥
[tunnel] [mihomo] [TCP] ... match Match using 订阅出口[openvpn-exit]
```

第一行出现 = 走的是电脑版那条结构。然后看 `[vpn] 出口实测速度`。

如果这一版还是只有几百 KB/s，那就不是「结构」也不是「节点」，而是这个节点在这条
网络下就这么快 —— 到那一步我会拿 PC 版直接连**同一个节点**做对照，用它的数字做基准，
而不是继续在手机端猜。

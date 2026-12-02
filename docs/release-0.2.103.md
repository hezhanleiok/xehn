# XEHN Android 0.2.103

**测试范围**：`xhwarp-log-20261202-195723`（3343 行，WARP + OpenVPN / 赛风）、
`xhwarp-log-20261202-193728`（62 行，WARP-in-WARP）。

用户报：出口速度从 100–200 Mbps 掉到几兆甚至 1 兆以下；wwarp 能连但很慢、
中间一直报错。

---

## 一、先把「是不是我把 WARP 搞慢了」测掉

在 PC 上用**同一份引擎代码**跑一条 WARP 上游，经它自己的本地 SOCKS 下一个 20 MB 文件：

```
awg 已连接：出口 104.28.213.204 (CN)，本地 SOCKS 127.0.0.1:64868
https://speed.cloudflare.com/__down?bytes=20000000
  → 20000000 字节，1.87s，10462 KB/s (85.7 Mbps)
```

**WARP 那条链路没变慢。** 0.2.99/0.2.100 改的是 DNS 与流量读数，0.2.101/0.2.102
只动了 wwarp 的 MTU —— 都不在 WARP 的数据面上。

## 二、慢在哪：同一节点，两条路径差 68 倍

日志里同一个节点有两条路径的读数：

| 路径 | 读数 |
|---|---|
| 节点探测（我们的 OpenVPN 客户端 → WARP → 节点） | JP家宽02 实测 **≈22.5 MB/s** |
| 出口（mihomo → SOCKS 桥 → WARP → 节点） | 出口实测速度 **≈329 KB/s** |

再看三次出口连接的传输分布：

```
[tunnel] WARP 前置候选：3 个 tcp + 0 个 udp（桥已支持 UDP ASSOCIATE）   ← 三次都是这样
[tunnel] WARP 前置候选：0 个 tcp + 1 个 udp（桥已支持 UDP ASSOCIATE）   ← 0.2.98 那次（你测到 100+ 兆）
```

### 根因：openvpn 的 TCP 传输 = TCP-over-TCP

```
tcp 传输   应用 TCP → openvpn → 一条 TCP（mihomo → SOCKS 桥 → WARP netstack → 节点）
                              ↑ 两层 TCP 各自重传、互相等待
udp 传输   应用 TCP → openvpn → UDP
```

两层 TCP 叠加时，外层丢一个包会让内层超时重传，内层重传又加重外层拥塞 ——
吞吐塌到几百 KB/s 是这种结构的典型表现，**与节点本身多快无关**（所以节点探测
能跑 22.5 MB/s）。

桥从 0.2.98 起支持 UDP ASSOCIATE，udp 中继不再是禁区。**修法：候选排序把 udp
提到前面**（只在同国范围内调整，不越过你的地区选择），并在日志里记一行
`中继顺序已调整：udp 传输优先`。

> 顺带纠正一个口径：日志里的 `自报 863577 KB/s` 是 VPN Gate **节点自己报的**，
> 不是实测。要比就比我们自己的实测（`实测 ≈22.5 MB/s` 这种）。

## 三、wwarp 很慢、中间一直报错

```
[tunnel] 8.6.112.168:2408 数据面不通（…https://1.0.0.1/cdn-cgi/trace: context deadline exceeded），换下一个
… 连续 14 个端点都是这句，第 15 个才通过
```

MTU 已经是对的（接口 1200、引擎内层 1200）。问题是 fd 模式出口验证的
**单端点上限 2.5 秒**：嵌套要多走一跳，RTT 是单层的两倍，2.5 秒里常常连 TLS
都握不完。现在嵌套（`outer != nil`）放宽到 **5 秒**。

## 四、顺带修掉一个把我自己都骗了的日志 bug

wwarp 日志里同一张网卡打了两行：

```
[vpn] 系统 VPN 已启用（tun fd=194, MTU=1200）   ← 真正 establish 时打的
[vpn] 系统 VPN 已启用（tun fd=194, MTU=1280）   ← 建完之后又算了一遍
```

MTU 在两处各算一遍，0.2.101 只改了前者。排查时我一度以为「建了两次 tun、
后一次覆盖了前一次」，白绕一圈。现在抽成 `tunMtuFor(...)` 唯一入口。

---

## 五、验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack   实网通过（11.56s，出口 104.28.245.205）
PC 端 WARP 吞吐实测        10462 KB/s（85.7 Mbps）
```

| 测试 | 它证明了什么 |
|---|---|
| `TestUDPFirstOrder` | 5 种排布（全 udp / 全 tcp / 混排 / `tcp-client` / 空协议）都按 udp 优先、组内保持原序 |

## 六、还需要你验一次

装上后连一次 OpenVPN 出口，看日志里这两行：

```
[tunnel] WARP 前置候选：N 个 tcp + M 个 udp（桥已支持 UDP ASSOCIATE）
[tunnel] 中继顺序已调整：udp 传输优先（tcp 传输要套两层 TCP，实测吞吐只有几十分之一）
```

然后看 `[vpn] 出口实测速度`。

- **如果回到几十兆** → 就是 TCP-over-TCP，这条修对了。
- **如果还是几百 KB/s** → 那就不是传输层，而是 mihomo 的 openvpn 客户端本身
  （我们自己的客户端在同样的链路上能跑 22.5 MB/s）。那时我会拿
  「同一节点、udp 中继、两条客户端」做对照，把范围收到一个函数里再改 ——
  不在没有对照数据的情况下动数据面。

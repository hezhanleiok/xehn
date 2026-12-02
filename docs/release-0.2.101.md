# XEHN Android 0.2.101

**测试范围**：WARP-in-WARP（`xhwarp-log-20261202-172949`，65 行）。

---

## 一、结论

`wwarp` 的失败是 **MTU 少减了 60 字节**：嵌套后内层每个包还要再套一层封装，
而系统 tun 还是按不嵌套的 1280 建的 —— 内层密文包超过外层 netstack 的 1280
就被整包丢掉。

握手包 ~150 字节能过（所以日志里全是「握手成功」），TLS 证书包是满尺寸，
全被丢 —— 表现就是「数据面不通」。

---

## 二、怎么定位的

### 日志只给了一条线索

```
[tunnel] 数据面 = 系统 VPN（tun fd 190, MTU 1280）
[tunnel] 外层 wg 端点 8.6.112.112:2408 已上线
[tunnel] 外层已就绪（8.6.112.112:2408），在内层 wg 上选点…
[tunnel] 8.6.112.208:2408 握手成功，验证出口…
[tunnel] 8.6.112.208:2408 数据面不通（系统网络请求失败（数据面不通）），换下一个
… 13 个端点，全部同一个死法
```

两个事实：

1. **外层是通的** —— `已上线` 意味着它的数据面已经验过（`nest.go` 里对每个外层
   候选都做 `egressProbe`，通不过会打「外层 … 握手成功但数据面不通」）。
2. **内层每个端点握手都成功**，只有「握手之后的第一个数据请求」全失败。

所以既不是「wg 被墙」（外层就是 wg，通了），也不是「嵌套拨不出去」（握手都到了）。

### 用一次桌面实网实验把范围砍一半

新增 `engine/warp/live_wwarp_test.go`，在 PC 上跑**同一条链路**，只是不碰系统 tun
（netstack 模式）：

```
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack -v

[warp] 外层已就绪（8.6.112.229:2408），在内层 wg 上选点…
[warp] 出口 104.28.213.203 (CN)
PASS (8.77s)
```

**嵌套本身没问题。** 那问题只能在 fd 模式（系统 tun）那一段 —— 而 fd 模式与
netstack 模式唯一没对齐的东西就是 MTU。

### MTU 的账

```
应用 → 系统 tun（Kotlin 建，MTU = s.mtu = 1280）
     → 内层 wg 封装（+60：32 字节头 + 16 标签 + 填充）
     → 外层 netstack（MTU = 1280）
     → 外层 wg 封装 → 物理网卡
```

内层密文包 = 内层明文 + 60。外层只能收 1280，所以内层明文最多 **1220**。
但系统 tun 是 1280 —— 宿主栈会发出 1280 字节的包，内层封装后 1340，
超过外层 1280，**整包丢弃**。

引擎里其实一直写着这笔账（`nest.go` 的 `nestedOverhead = 60`），
只是它只影响**设备侧**的 MTU，改不了内核 tun 接口的 MTU —— 那个只有 Kotlin
建接口时能设。

---

## 三、改动

### 1. Kotlin：wwarp 的 tun MTU 减掉嵌套开销

```kotlin
proto == "wwarp" -> (s.mtu - WWARP_NESTED_OVERHEAD).coerceAtLeast(576)
```

`WWARP_NESTED_OVERHEAD = 60`，必须与引擎的 `nestedOverhead` 一致
（有测试守着，见下）。

### 2. 引擎：嵌套时也要尊重 tunMTU

旧写法：

```go
mtu := tunnelMTU
if outer != nil { mtu -= nestedOverhead } else if tunMTU > 0 { mtu = tunMTU }
```

嵌套时**完全忽略 tunMTU**：内层永远是 `1280-60`，而外层用的是 `tunMTU`。
默认值下刚好对得上，用户一改 MTU 就错位。现在统一成纯函数：

```go
func tunnelMTUFor(nested bool, tunMTU int) int {
	mtu := tunnelMTU
	if tunMTU > 0 { mtu = tunMTU }
	if nested { mtu -= nestedOverhead }
	return mtu
}
```

### 3. fd 模式的出口验证不再吞错误

`fetchMetaViaLiteral` 原来把错误吞掉只返回 bool，失败时日志里只剩一句
「数据面不通」。这次就是被这句话挡住 —— 分不清是「包没进 tun」、
「进了没送出去」还是「送出去回程被丢」，三者的修法完全不同。

现在会把最后一跳的真实错误带进日志：

```
162.159.195.55:2408 数据面不通（系统网络请求失败（数据面不通）：https://1.1.1.1/cdn-cgi/trace: dial tcp 1.1.1.1:443: i/o timeout），换下一个
```

万一 MTU 不是唯一原因，下一份日志会直接指出卡在哪一段。

---

## 四、验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack   实网通过（8.77s，出口 104.28.213.203）
```

| 测试 | 它证明了什么 |
|---|---|
| `TestTunnelMTUFor` | 5 种组合：普通/嵌套 × 未设/1280/1400 |
| `TestNestedMTUFitsOuter` | 不变量：内层 MTU + 60 ≤ 外层 MTU（这次根因的最小表述） |
| `TestKotlinNestedOverheadMatchesEngine` | Kotlin 的 `WWARP_NESTED_OVERHEAD` == 引擎的 `nestedOverhead` |
| `TestLiveWWarpNetstack`（实网） | 同一条链路的嵌套在 netstack 模式下能连上并拿到出口 IP |

### 这次没能在桌面复现的那一半

fd 模式（系统 tun）在 Windows 上跑不了，所以「MTU 是唯一原因」这一步靠的是
**排除 + 账算清楚**，不是端到端复现。判断依据有三条：

1. 桌面 netstack 全链路通 → 嵌套、外层载体、内层 bind 都没问题；
2. fd 模式与 netstack 模式的差异只有「谁提供 IP 层」和 MTU 这一格；
3. 现象精确符合「小包过、满尺寸包丢」（握手全成功、第一个数据请求全失败）。

如果装上新包后 wwarp 仍然不通，第 3 条改动会直接告诉我们卡在哪一段 —— 那时
就不是 MTU 的问题，需要按新日志继续查。

# XEHN 1.1.22

> 构建时间：2026-11-16（version `1.1.22`）
> 修掉「协议选仅 IPv6 后一直扫描端点、连不上」——**根因是把"仅 IPv6"理解成了
> "用 IPv6 端点扫描"**。参照同作者的 Android 版 xiaohe 0.1.39.5 实现修正：
> 端点仍走 IPv4，只有隧道内部是 v6-only，出口自然是真正的 IPv6 地址。
> 同时给两个出口加了 IPv6 门控。

## 校验

```
XEHN.1.1.22.zip  SHA256  bdfba646fc28ce016d0553a69865b0709601ad3cd079dcf6f9b8c3b37a5aa4e0
xehn.exe         SHA256  771f8aa6df3abac3eb80e6900d194b970b5cebdb46a06950f31dbae53f55cf15
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 根因

「仅 IPv6」被实现成**两个**独立的决定，而且绑在了一起：

| 决定 | 应该看什么 | 旧实现 |
|---|---|---|
| 隧道内分配哪些地址 | `ip_family` | ✅ 正确（v6-only 时只给 `/128`） |
| **用什么族的端点去连 Cloudflare** | **网络的出网能力** | ❌ 也跟着 `ip_family` 走 |

于是选了「仅 IPv6」之后，客户端跑去扫 `2606:4700:d0::/48` 这个 v6 端点池。
这个池在很多网络上不可达，扫描全超时，界面就停在「扫描 WARP 端点…」。

**Android 版 xiaohe 0.1.39.5 的做法**（连接日志原文）：

```
[Vpn] 建立 tun：mode=vpn mtu=1280 ip=v6 v6=2606:4700:110:899c:9301:218e:6607:a8a8
[NativeCore] 启动原生核心：protocol=wg endpoint=8.39.125.52:8854 mtu=1280
[Exit] 出口 2a09:bac5:21b4:25af::3c1:53 (CN)，经 Cloudflare trace（IPv6 字面量）探测
[Core] [DEBUG] [DUMP-TUN] no peer for dst=117.34.7.176 - dropped
```

端点 `8.39.125.52:8854` 是 **IPv4**，隧道接口 `ip=v6` 只给 v6 地址，
出口 `2a09:bac5:...` 是 IPv6，v4 目标在隧道里被丢弃。
**「仅 IPv6」= 隧道内只承载 IPv6，与怎么连端点无关。**

## 修复

### 1. 扫描族与隧道族解耦

```go
// 端点族看网络的出网能力，不看隧道承载什么
scanV6 := !haveAddrFamily(false) && haveAddrFamily(true)
pools = poolsFor(run, scanV6)
```

- 有 IPv4 出网 → 扫 IPv4 池（全球可达）
- 只有 IPv6 出网（纯 v6 网络）→ 才扫 v6 池

`ip_family` 仍然只控制隧道接口地址、`ipv6:` 配置项和探测目标，语义不变。

### 2. 扫描缓存键跟着改

缓存键原本用 `opts.ipv6`，现在用 `scanFamilyV6()`（派生的实际扫描族）。
不改的话，选「仅 IPv6」会去读一份 `ipv6=true` 的旧缓存（内容为空），
看起来像"扫到了但没有可用端点"。

### 3. 本机地址族判定排除 ULA

`haveAddrFamily` 原来把 `fc00::/7`（家用路由器下发的唯一本地地址）也算作
"有 IPv6"。ULA 出不了公网，据此进入扫描必然全超时。现在跳过。

### 4. IPv6 预检改多目标

原来只探测 `2606:4700:4700::1111:443` 一个地址。实测这台机器有公网 IPv6
（`240e:33e:...`，阿里/Google 的 v6 DNS 都通），但 Cloudflare 的 1.1.1.1 anycast
不可达 —— 单点探测会把"有 v6"误判成"没有"。
现在依次试阿里 DNS v6、DNSPod v6、Google DNS v6、Cloudflare、WARP 端点，**任一成功即通过**。

### 5. v6 扫描规模从 512 降到 128

`2606:4700:d0::/48` 与 `d1::/48` 是同一套 anycast 集群，每个 /48 采 256 个地址
和采 64 个找到的端点质量没有区别，但扫描时间差 4 倍。默认采样上限改为 64/前缀
（`-n` 显式指定仍然优先，`-target` 原样扫描）。

### 6. v6 端点全不通时不再扫 50 个备选端口

IPv4 下端口被封锁时扫备选端口有意义；v6 池是同一套 anycast，主端口全死时
备选端口不可能活，只多花一分钟。现在 v6 直接给出结论。

## 出口的 IPv6 门控（新增）

「仅 IPv6」时，两个出口的开关**置灰不可点**，副标题写明原因：

| 出口 | 仅 IPv6 时 | 原因 |
|---|---|---|
| Psiphon | ❌ 禁用，提示「仅 IPv6 下不可用：Psiphon 服务器经 IPv4 出网」 | Psiphon 自身服务器是 v4 目标 |
| OpenVPN | ❌ 禁用，提示「仅 IPv6 下不可用：VPN Gate 中继只有 IPv4」 | VPN Gate 中继纯 v4，且 mihomo 的 openvpn outbound 无法承载 v6 隧道 |

- IPv4 / 双栈下两个开关**照常可用**（已截图确认没有误伤）。
- 反向也拦：出口开着时切到「仅 IPv6」会被拒绝并提示"请先关闭出口"（原有逻辑，保留）。

## 验证（真机 @192 DPI / 200%，WARP 模式，wg）

连接日志与 state：

```
best endpoint: 8.39.125.249:2408 (WireGuard) → CN SIN
connected proto=wg endpoint=8.39.125.249:2408 exit=2a09:bac5:21b3:25af::3c1:55
          country=CN colo=SIN latency=83ms family=v6
```

| 项目 | 结果 |
|---|---|
| 端点族 | **IPv4** `8.39.125.249:2408`（与 Android 一致） |
| 隧道内 | v6-only（`Address = <v6>/128`，无 v4 地址） |
| 首页出口 IP | **`2a09:bac5:21b...`（IPv6）**，国家 中国·CN，延迟 86ms |
| 经代理访问 trace | `ip=2a09:bac5:21b3:25af::3c1:55` / `warp=on` / `colo=SIN` |
| 直连对比 | `ip=240e:33e:1760:2c00:...` / `warp=off`（本机自己的 v6） |
| v6 目标经代理 | `2a09:bac5:21b3:25af::3c1:55` ✓ |
| v4 目标经代理 | 无响应（被隧道丢弃）✓ 与 Android 的 `no peer for dst - dropped` 一致 |
| 出口门控（v6） | 两个开关置灰 + 原因文案 |
| 出口门控（v4） | 两个开关正常可用 |
| 本地代理 | `127.0.0.1:17890` 可用，出口走 WARP |
| 局域网访问 | `allow_lan=false` 时 `192.168.5.8:17890` 拒绝；`=true` 时可用且走 WARP 出口 |

## 订阅模式的 IPv6（检查结论）

客户端侧**已经支持**：`ipv6: true` 会写进订阅配置，v6-only 时探测走
`2606:4700:4700::1111` 字面量（不查 DNS），mihomo 日志可见流量走 `SUB-EXIT[节点]`。

**能否真正用 v6 取决于节点自身有没有 IPv6 出站。** 实测三份订阅共 265 个节点，
选中的节点 v6 不通，验证失败。现在这种失败会明确提示
「隧道内 DNS 正常，但节点出站不通 IPv6；该节点可能只支持 IPv4 出站」。

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.21 相同。
- 未改数据格式与设置项；选过「仅 IPv6」的配置无需改动，这次起会正常连接。
- 1.1.16 ~ 1.1.21 的包保持原样未动。

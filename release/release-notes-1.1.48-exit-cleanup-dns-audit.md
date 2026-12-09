# XEHN 1.1.48 — 退出后的环境清理 + DNS 泄漏复核

## 一句话

补掉四条「退出后没把机器还回去」的路径（其中三条是 DNS 守护、一条是提权不对称），
并用实跑日志复核了 DNS 没有泄漏。**没有任何协议或测速参数的改动**，行为与 1.1.47 一致。

---

## 一、为什么会有这一版

有用户反馈：**退出软件后整机上不了网 / 卡断**。这是最难查的一类问题——
用户看到的是浏览器超时，不是我们的日志。所以把「谁改机器状态、谁撤它」逐条对了一遍。

### 我们只动三样东西，后两样是整机的

| 层 | 作用域 | 改的入口 | 撤掉的方式 |
|---|---|---|---|
| 系统代理（WinINET / HKCU） | 当前用户 | `SetSystemProxy` | 还原快照 → 仍指向我们则强清 |
| 适配器 DNS（`netsh`） | **整机** | `guardHostDNS`（仅 TUN） | `restoreHostDNS` |
| TUN 虚拟网卡 | **整机路由** | mihomo | 核心退出即消失 |

不改 hosts、不改系统路由表；防火墙规则**全部是 `allow`**（只放行不阻断，
所以残留的规则不可能造成断网）。「上不了网」只可能来自上表这三层。

### 找到并修掉的四个缺口

1. **`giveUp`（所有端点都修复失败时）整段跳过 TUN 会话的清理。**
   它的代理分支是 `if !prev.TUN && len(prev.ProxySnap) > 0`，而 DNS 守护恰恰是
   **TUN-only** —— 所以这条路上两层一个都没撤。一个「放弃了」的函数却没把环境还回去，
   这是最讽刺的一处。现在无条件调 `restoreHostDNS()`，并加
   `SystemProxyEnabledAt(prev.MixedPort)` → `ClearSystemProxy()` 兜底。

2. **`reapStaleSession` 只清代理、不碰 DNS。**
   它在**每次订阅连接**时都跑，是高频路径，残留会累积。

3. **GUI 关闭的 10 秒超时分支只清代理、不清 DNS。**
   `runDisconnectCmd` 被超时放弃时，跳过的正是恢复 DNS 那一步——
   一个卡住的 UAC 弹窗或一次 hung 的进程结束就足够。

4. **提权不对称（最隐蔽的一个）。**
   `guardHostDNS` 只在 `core.IsElevated()` 时安装，但 `netsh` 设置和撤销**都需要管理员**。
   于是提权会话留下的 guard，**非提权启动永远撤不掉**：打印一行失败、`dns-guard.json`
   留在盘上、适配器一直指向已经消失的隧道，下次非提权启动撞同一堵墙。
   已补 `RestoreSystemDNSElevated` + `proxy-helper dns-restore`（daemon 与 one-shot
   两条路径），复用代理那边已有的单次 UAC 机制。

现在七条退出路径（`runDisconnectCmd` / GUI 关闭 / watchdog / 启动自愈 /
`reapStaleSession` / `giveUp` / `healProxyIfStale`）都对得上三层状态。

---

## 二、但要说清楚：症状与严重性

**DNS 残留不会造成「彻底上不了网」。** `dnsGuardResolvers` 特意选了真实可用的
`223.5.5.5` / `119.29.29.29`，所以即使客户端崩在还原之前，机器只是
「DNS 不走隧道 / 变慢」，**不是解析不了任何域名**。这是故意的设计边界：
宁可「慢」，不要「瘫」。

**真正会导致整机断网的是系统代理指向一个已经关掉的混合端口。** 而这条代码里
本来就有四层兜底：快照自中毒修正、`restoreHostProxy` 强清、`clearProxyIfOurs`、
启动时的 `healStaleProxy`（且特意先 `KillStaleCores` 再探测）。

所以那位用户遇到的**很可能是更早的版本**。这不是为代码开脱——四个缺口是真的，
我们只是要说清它们的性质：修复后**残余风险从「可能没网」降到「DNS 不走隧道」**。

---

## 三、DNS 泄漏：这次是实跑取证，不是读代码

环境：Windows，AWG 单层，系统代理模式，**全程非提权**（所以 TUN 的 guard 不涉及，
只看 mihomo 自身的解析路径）。

### 全局模式：所有 DNS 出站都走隧道

```
[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using AWG WARP
[UDP] mihomo --> 1.1.1.1:53 doesn't match any rule using AWG WARP
[UDP] mihomo --> 1.0.0.1:53 doesn't match any rule using AWG WARP
```

统计：`:53` 查询 **111 条，`using DIRECT` 0 条**。

### ECS 取证（唯一无法伪造的证据）

DNS 查询里携带的客户端子网，就是解析器「看到」的我们：

| 版本 | `edns0-client-subnet` | 含义 |
|---|---|---|
| 1.1.45（修复前） | `171.11.145.0/24` | **家宽真实地址 —— 泄漏** |
| 1.1.48（现在） | `104.28.213.0/24` | WARP 网段 —— 正确 |

`whoami.ds.akahelp.net` 与 `o-o.myaddr.l.google.com` 两个独立源结论一致。

### 「绕过大陆」模式：境内直连是设计，不是泄漏

```
[UDP] mihomo --> 223.5.5.5:53 match GeoIP(cn) using DIRECT
[TCP] --> www.baidu.com:443 match GeoSite(cn) using DIRECT
[TCP] --> github.com:443  match GeoSite(geolocation-!cn) using WARP[AWG WARP]
```

境内域名用国内解析器直连、境外域名走隧道 DoH，这是「绕过大陆」的定义。
**判断泄漏不能只看「有没有 DIRECT」，要看那个域名该不该直连。**

### 订阅模式：明文 nameserver 并没有真的离开主机

订阅模式渲染出的 `nameserver` 是明文 `8.8.8.8 / 1.1.1.1`，看着吓人。
但实跑日志显示该会话**一条 `:53` 拨号都没有**，全部解析走：

```
[TCP] --> dns.google:443 match Match using SUB-EXIT[日本-住宅-01-线1]
```

即 `respect-rules: true` + `proxy-server-nameserver: 223.5.5.5` 生效后，
DoH 走的是隧道内的出口。**明文列表只是声明，不是拨号目标。**

---

## 四、顺手修掉的一个测试事故（必须说）

写这版的新测试时，我犯了一个和本次修复**同型**的错误：
`TestSnapshotPreservesForeignProxyEnabled` 的 `defer` 用了空快照还原，
结果在真机上把开发者自己正在跑的 v2rayN 代理（`127.0.0.1:10808`）**关掉了**。

这正是我们要防的 bug，只是发生在测试里。已修：

- `internal/core` 新增 `ReadProxySnapshot()`（Windows 与 !Windows 两侧）
- 新增 `preserveProxyOnCleanup(t)`：测试**写任何东西之前**先抓一份真实快照，
  结束时原样还原
- 原有的 `proxy_cleanup_test.go` 两条也有同样隐患，一并改掉

现在跑完测试，`Enable=1 / Server=127.0.0.1:10808` 原样保留。

---

## 五、验证

### 测试

`go test ./...` 全绿。DNS / 清理相关 **17 条**全部通过。
新增：
- `giveup_cleanup_test.go`（2 条行为测试）
- `dns_restore_paths_test.go`（3 条结构性 + 1 条真跑）
- `proxy_snapshot_foreign_test.go`（外部代理不被关掉）

**反向验证做过**：把 `giveUp` 的修复换成注释，两个行为测试双双变红且报错精确：
```
giveUp left the host proxy pointing at a dead mixed port
giveUp did not run the resolver-guard restore: the record is still there ...
```

### 实跑 `giveUp` 真实路径

不是模拟——强杀核心后等修复链走完，日志里能看到完整过程：

```
[guard] 数据面探测失败 (1/3) … (2/3) … (3/3)
[guard] 修复失败：订阅模式没有可用节点
[guard] 所有备用端点均无法恢复：正在恢复系统代理并停止核心
[guard] 已断开
```

之后实测：代理回到 `Enable=1 / 127.0.0.1:10808`，7890 端口释放，
`dns-guard.json` 不存在。**这正是本次修复要保证的结果。**

### 发布包

- `dist/XEHN.1.1.48.zip`（43.6 MB）
- `xehn.exe` SHA256 **`F2A06F0BB4A4A469678D433B34DAD87602D48127EFE37FF53ED33D5AFC5EB5E8`**
- zip SHA256 `c9d08e12ca1cd590c36458bd137607d8702760c3d86a72756243bb8510bfbd15`
- 干净解压 10 个条目、无 account / state / cache / config / log 运行时文件
- 解压后 `version` → `1.1.48`；`connect -p awg` 一次通过（`188.114.97.200:2408` → AMS，223ms）
- `curl -x` 取 trace → `ip=104.28.245.200 warp=on`，隧道真通
- 断开后代理正确还原、核心残留 0

---

## 六、升级提示

直接覆盖 `xehn.exe` 即可，账号、订阅、配置全部不动。

**装了 1.1.47 的可以升，也可以不升**：1.1.47 的 MASQUE 冷启动修复不受影响，
两版的连接行为完全相同，差别只在「退出时清理得干不干净」。

如果你的机器同时跑着 v2rayN / Clash Verge，这版更值得升——
它会正确地把对方的代理还回去，而不是关掉。

# 0.2.78：五个问题的定位与修复

日志：`xhwarp-log-20261125-121848.txt`（WARP/Psiphon/OpenVPN）、
`xhwarp-log-20261125-122206.txt`（订阅模式，含 tombstone）
产物：`xehn-0.2.78.apk`（versionCode 81，arm64-v8a，88.56 MB）

---

## 〇、先回答「核是不是最新」和「FlClash 怎么做的」

### mihomo 内核：v1.19.32 → **v1.19.34**（已升级并验证进包）

FlClash 0.9.4 的 APK 里 `libclash.so`（70.5MB，Go 编出来的 mihomo 核心）内嵌版本串是
`go1.27.1 … v1.19.34`。我们停在 v1.19.32，已升级，连带 sing / sing-tun / mipstack /
tls / tfo-go / utls 一起。

验证方式：把新 APK 的 `lib/arm64-v8a/libgojni.so` 解出来做字符串比对 ——
`v1.19.34 = True`、`v1.19.32 = False`。不是「改了 go.mod 就算」。

（我们仍用 go1.26 构建：go.mod 里记着，Psiphon 的 psiphon-tls 在 init 里反射校验
`crypto/tls.ConnectionState` 字段布局，Go 1.27 给它加了一个字段 → 直接 panic。
FlClash 不跑 Psiphon，所以它可以用 1.27.1。）

### FlClash 的几个关键做法（读它的包读出来的，不是猜）

| 做法 | 证据 | 我们怎么对齐 |
|---|---|---|
| 内核就是 mihomo，同一份 Go 代码 | `libclash.so` 里有 `github.com/metacubex/mihomo/...` 全量符号 | 我们也是（只是绑定方式不同） |
| 节点域名用**国内可达 DNS** 解析 | Dart 侧配置模板里有 `default-nameserver`，UI 提示原文「如 223.5.5.5, tls://1.1.1.1 或 https://dns.google/dns-query」 | 见下面问题 3/4：改成 223.5.5.5 / 119.29.29.29 打头 |
| 有 `proxy-server-nameserver` / `proxy-server-nameserver-policy` 两级 | `libapp.so` 字符串 | 我们用它解析节点域名（原来填的是被墙的 8.8.8.8） |
| 延迟测试用内核自己的并发 API | 字符串里有 `TestDelayParams(proxyName: ...)` 与 `https://www.gstatic.com/generate_204` | 我们早在 0.2.x 就是这个形状（`/group/{name}/delay`）；这次修的是**喂给它的节点是坏的** |
| 自带 GEOIP/GEOSITE/ASN 数据 | `assets/flutter_assets/assets/data/GEOIP.dat` 等 | 我们不用 geo 规则（MATCH 全走组），不受影响 |

**说明**：REA 的图像分析 provider 这次不可用（Ghidra 要求 JDK21+ 而本机是 17、且 Windows
上的 Ghidra 不接受 ELF；Hopper 只有 macOS；IDA/Kuna 未配置），所以上面这些是从
APK 里**静态提取**到的字符串与版本信息，不是反编译出来的控制流。每个结论都能在你
自己机器上用同样的方法复核（解压 APK → grep 字符串）。

---

## 一、WARP + 赛风出口「连接非常缓慢」

**日志证据**

```
[tunnel] 候选端点 29 个 × 端口 [2408 500 1701 4500]（awg），预算 1m0s
[tunnel] 8.6.112.0:2408 握手成功，验证出口…       ← 12:13 这一刻通了
…
12:15 刷新节点：awg 6 个端点全部「数据面不通」→ 30s 用完 → wg 15s → masque 才通
12:16 测速上游：awg 10 个端点全不通 → 60s → wg 20s → masque 才通
```

awg 和 wg 在**这两分钟内**是坏的，而 masque 每次都通；但每一轮（刷新/测速/Psiphon/
OpenVPN）都从 awg 重新开始烧。

**改法**

1. 记住**上次成功建起上游的协议**（`lastGoodUnderlay`），下一轮先试它 ——
   `[tunnel] 上游协议：上次 masque 成功，本轮先试它`；
2. Psiphon 的上游协议表补上 masque / masque-h2（原来只到 `[用户协议, awg]` 就结束，
   而这张网里 masque 常是唯一能过的）；
3. 隧道内验证不再「单流 + 2.5s」一刀切（见问题 2 的同一条修复）。

改完后的预期：赛风首次连接仍需付一次探测成本（要试才知道哪条路通），
**之后每次连接直接走 masque，省掉 80 秒**。

---

## 二、WARP + OpenVPN 出口「连接失败、测试极慢、刷新极慢」

**日志证据**

```
[tunnel] 节点 184.82.74.0:1380 隧道内验证没通过（隧道内请求失败（数据面不通）），换下一个
[engine] 连接失败: 试了 1 个 OpenVPN 节点都失败…
[vpn] 固定节点连接失败，本次不再自动换别的节点…
[tunnel] 诊断：WARP 上游 1 流 ≈ 0 KB/s，4 流 ≈ 292 KB/s
[probe] 握手测试 2/7：… context deadline exceeded（7.0s）
[probe] 握手测试 3/7：… read hard reset response after 6 retransmits（7.0s）
[probe] 握手测试 7/7：握手成功 4516ms · ≈209 KB/s（11.1s）
```

这个节点**在测速里是 7271 KB/s**，连接时却被判「没有转发流量」——
「不是节点死，是我们的判据太急」。

**改法**

1. **单流 ≠ 数据面死**：`fetchLiteral` 现在额外返回「至少一条 TCP 真的连上了」
   （SYN-ACK 回来就证明双向转发）。真机诊断写着 1 流 0 KB/s、4 流 292 KB/s ——
   单条冷启动 TCP 在 2.5s 里可能一个字节都回不来。现在判为可用并写一行警告，
   不再误杀；
2. 两个 trace 端点**并行**（以前串行各分 1.25s，第一个超时就把时间吃光）；
3. OpenVPN 节点握手预算 7s → **12s**：上一版 7s 的失败原因一半是
   `read hard reset response after 6 retransmits`（还在重传就被掐），
   而唯一成功的那个握手用了 4516ms；
4. 上游协议记忆（同问题 1）—— 刷新节点和测速的上游不再各烧 80 秒。

**固定节点**：钉住的节点本来就不会被 `10 分钟失败记忆`挡住（连接路径会在全灭时
清空记忆重试），这次再加上「不误杀」的验证判据，它才真的能建起来。

---

## 三 & 四、订阅模式：刷新慢、延迟测试慢、误杀节点

**日志证据（三条，都是「看着像网络，其实是我们」）**

```
① 570 行：
   [TCP] dial 订阅出口 … error: [2606:4700:4700::8c37:4602]:443 connect error:
         dns resolve failed: ip version error

② 54 行：
   [DNS] f3058171cad.002404.xyz --> [] A from udp://1.1.1.1:53

③ [subout] 节点延迟测试完成：5/63 个节点有响应
```

**根因**

1. `ip version error` 是 mihomo 的 `resolver.ErrIPVersion`：**要 IPv4，给的是 IPv6
   字面量**。来源是我们自己的 `ResolveNodeServers` —— `LookupHost` 同时返回 A/AAAA，
   旧代码直接 `ips[0]`。63 个节点共用同一个 v6 前置域名 → 全部拨不通；
2. `--> []` 说明节点域名解析不出来：`proxy-server-nameserver` 填的是
   `8.8.8.8/1.1.1.1` 的 UDP 53，这条网络里被墙（FlClash 用 223.5.5.5，同一个内核在
   它那里就能用）；
3. 于是「5/63 有响应」——不是 58 个节点死了，是它们根本没法被解析/拨号。

**改法**

- `ResolveNodeServers`：**有 IPv4 必选 IPv4**；只有 v6 且本机没有全局 v6 时提前
  丢弃并计数（日志会写「丢弃 N 个仅 IPv6 节点」）；
- `ResolverHook`（拉订阅时解析节点域名）：DNS 顺序改成 223.5.5.5 / 119.29.29.29 /
  8.8.8.8 / 1.1.1.1，结果同样 v4 优先；
- mihomo 配置：
  - `default-nameserver` / `proxy-server-nameserver` = 国内可达 DNS 打头；
  - 应用 DNS（被 `dns-hijack any:53` 接住）= `https://1.1.1.1/dns-query#订阅出口`
    （经节点组的 DoH；`#组名` 是 mihomo 的 fragment 语法，用真实解析器在单测里验证过）；
- 连接时优先用「**刚测出有响应**」的节点：那天先测出 5 个好节点，点连接却按订阅
  原始顺序挑了前 3 个死的，白试 55 秒。

---

## 五、订阅模式「连不上 + 闪退」

**闪退根因（tombstone 原文）**

```
Jcom.xiaohe.vpn  SIGABRT  fdsan: failed to exchange ownership of file descriptor:
fd 190 is owned by ParcelFileDescriptor 0xf07198a, was expected to be unowned
```

`fd 190` 就是这次订阅模式建的 tun。链条：

1. `startSubMode(tunFD)` 把**原始** fd 号交给内嵌 mihomo；
2. mihomo 的 sing-tun 把它当自己的 fd，`Stop()` 时 `listener.Close()` → `close(2)`；
3. 这个号同时归 Kotlin 的 `ParcelFileDescriptor`，fdsan tag 还在；
4. 号被回收复用后，下一次 PFD 认领同一个号 → `fdsan_exchange_owner_tag` 失败 →
   **SIGABRT**（Java 层抓不到）。

**修法**：交给内核的必须是**裸 `dup(2)`** 出来的副本（`engine/tunfd_unix.go`）。
dup 出来的新号没有 owner tag，内核关它不留脏标记。
不能用 `detachFd()`（tag 留在号上），也不能 dup 成 PFD 再交（同样带 tag）。
另外：内核没接管时（`Start` 失败或验证阶段失败）由我们关掉副本，
不会留下「没人读的 tun」。

**连不上的根因**：就是上面问题三/四的 DNS + v6 ——
`[subout] 节点已加载但无法出网（Get "http://www.gstatic.com/generate_204": EOF）`
是节点拨号失败后的表现（`ip version error` 的下游）。

---

## 六、验证记录

```
go vet ./...                 通过
go build ./...               通过（含 windows 构建，验证 build tag）
go test ./...                全通过，新增：
  · subout/dns_config_test.go   DNS 配置能被真实 mihomo 解析；
                                nameserver 必须带 #组名；国内 DNS 必须在前；
                                pickV4First（v6 在前也选 v4 / 无 v6 路由则丢）
  · subout/transport_test.go    （0.2.77 遗留）WS 折叠锁定
gomobile bind                成功，47 个 Java 方法（API 未变）
:app:assembleDebug           成功
aapt2 dump badging           versionCode=81 versionName=0.2.78 arm64-v8a
libgojni.so 字符串            v1.19.34=True, v1.19.32=False
HTTP HEAD 下载               200，Length 与文件一致（92857868）
```

**没做**：真机端到端（构建机 `adb devices` 仍为空）。以下四条需要你在手机上确认，
每条都有对应的新日志可对照：

| 验收项 | 看这行日志 |
|---|---|
| 赛风/OpenVPN 不再每次烧 80s | `上游协议：上次 X 成功，本轮先试它` |
| 节点不再被误杀 | `隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用` |
| 订阅节点能解析 | 不再出现 `[DNS] xxx --> []`，`ip version error` 应为 0 |
| 订阅不再闪退 | 不应再有 `fdsan: failed to exchange ownership`；`订阅模式：内核用 tun fd N（dup 自 M …）` |

---

## 七、下载

同一 Wi-Fi，手机浏览器打开：

```
http://192.168.5.8:8765/
```

`xehn-0.2.78.apk`（88.56 MB）。手机打不开就是防火墙拦了 8765（当前没有管理员权限，
无法自动放行）：

```powershell
New-NetFirewallRule -DisplayName "xhwarp-android APK server (8765)" -Direction Inbound -Protocol TCP -LocalPort 8765 -Action Allow -Profile Any
```

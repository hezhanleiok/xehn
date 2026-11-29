# xhwarp Android 0.2.76 修复报告

日志来源：`xhwarp-log-20261124-164858.txt`（0.2.75 / versionCode 77）
构建产物：`app/build/outputs/apk/debug/xehn-0.2.76.apk`（versionCode 79，arm64-v8a，88.43 MB）

---

## 一、三个根因（都有日志证据）

### 1. 「固定节点连不上」＝ 我们把自己排除出了 VPN（主因）

日志里同一批节点在**测速阶段是 7.1 MB/s**：

```
[probe] 握手测试 18/23：kr-221.162.188.86-995 握手成功 1975ms · ≈7271 KB/s
```

真正连接时，23 个候选里 1/3 个写的是「没有真正转发流量」：

```
[tunnel] 数据面地址替换：tun 192.0.2.111 ↔ 节点 10.211.1.241
[tunnel] 出口验证未通过（3 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）
[tunnel] 节点 kr-221.162.188.86-995 失败：OpenVPN 已连接但出口验证失败（节点没有真正转发流量）
```

**差别只在验证方式**：

| 阶段 | 验证路径 | 结果 |
|---|---|---|
| 测速 | 临时 gVisor netstack 当 tun，OpenVPN 客户端直接接上去 | 正确（7 MB/s） |
| 连接 | **宿主栈**发一次 HTTPS，前提是「App 的流量被系统路由进新 tun」 | 前提不成立 → 必失败 |

0.2.74 为修 mihomo「自己抓自己」加了 `addDisallowedApplication(自身包名)`，但被一路用到了
WARP / Psiphon / OpenVPN 三条路径上。那三条路径的每条出站 socket 本来就在创建时
`protect()` 过，排除自身没有收益，却让「宿主栈 = 隧道」这个前提彻底失效：验证请求走物理
网卡直连，墙内 `1.1.1.1` 直连必超时 → 每个节点（含钉死的固定节点）都被判死。

连带坏掉的还有：

- 首页延迟探测没进隧道 → 连续 5 次失败 + 无流量 → 看门狗把**正常**隧道判成「出口不可达」
  （订阅模式 + OpenVPN 出口必中，每 5 秒重连一次）；
- 本地代理 / 局域网共享（设计上是「宿主 dial → 系统路由进 tun」）变成直连 —— 既不是节点
  出口，也是泄露；
- WARP fd 模式出口验证成假阳性：直连成功时把**本机 IP** 当出口 IP 显示。

### 2. 每次连接都白建一次 tun：MTU < 1280 的接口不能配 IPv6 地址

```
[vpn] 第 1 次 establish（1/4 保留地址 + v6：tun=192.0.2.111/32, MTU=1160）… → Cannot set address
[vpn] 第 2 次 establish（2/4 保留地址，不带 v6）…                          → 成功
```

6 次连接 6 次都是这个模式。不是旧注释说的「上一个接口残留了同一个地址」，而是内核硬约束
`IPV6_MIN_MTU = 1280`：MTU 1160 的接口上 `addAddress(v6)` 必然 EINVAL，整个 establish 一起
失败。OpenVPN（1160）与 MASQUE 走 v6 传输时（1160）都低于这条线。

顺带发现更严重的：`s.ipv6=true` 时旧代码只给**一组**带 v6 的候选，失败后没有任何回退 ——
开了 IPv6 的 OpenVPN 出口 / MASQUE-v6 是 100% 连不上的。

### 3. 验证结果本身会被连接池污染（假阳性）

`probeExitViaTun` / `fetchExitViaSystem` 用的是 `http.Client{}`（nil Transport）→ 共享
`http.DefaultTransport` 的连接池。池里可能有**建 tun 之前**就连上的 `1.1.1.1` 连接，复用它
等于绕过隧道 —— 隧道死的也能「验证通过」，出口 IP 也一直是本机 IP。

---

## 二、改法

| 出口 | 改动 |
|---|---|
| **OpenVPN** | 两段验证：① 建 tun 前 `verifyOpenVPNInBand`（临时 netstack 不经系统路由，证明节点在转发并拿真实出口 IP）；② 建 tun 起泵后再做**端到端复核**，复核前用 `hostStackInTun()`（connect 一个 udp socket 看源地址，不发包）确认「宿主栈真的会进隧道」，不进就跳过并写清原因 |
| **WARP / MASQUE / Psiphon** | `excludeSelf` 只在订阅模式调用 → 宿主栈重新进隧道，出口验证/延迟探测/局域网共享恢复正确 |
| **订阅模式** | 保留 `excludeSelf`（mihomo 无 protect 钩子）；不再硬要求「物理网卡名」（`interface-name` 早已去掉，拿不到只写日志） |
| 全部 fd 模式 | 拿不到证据时**不给出口 IP**（界面显示「获取中」），绝不把本机 IP 当出口 |
| 验证/探测 | 全部改用 `DisableKeepAlives` 的独立 Transport：每次新建连接才等于「此刻真走一遍」 |
| 建 tun | `v6OK = mtu >= 1280`，不满足则不配 v6 并写日志；`s.ipv6` 不再吃掉回退候选 |
| 健康守护 | 宿主栈不进隧道时，延迟探测不参与「出口不可达」判定（只用隧道流量） |

失败日志现在带包泵计数，下一次一眼就能分清是路由问题还是节点问题：

```
端到端复核失败（本机发包 0 B，节点回包 0 B）        → 内核没把包送进 tun
端到端复核失败（本机发包 12 KB，节点回包 0 B）      → 节点/隧道丢了
```

## 三、代码审查另修 4 处

1. 状态机允许 `error → stopping`：失败后收尾不再刷
   `Disconnect: session: 状态 error 不能转到 stopping`。
2. `openVPNTunFromPush(nil)` 会空指针崩溃 → 兜底返回「没有地址」（纯读操作上的崩溃）。
3. `push` 没有 IPv4 ifconfig / 上层没上报 tun 本机地址时明确失败，而不是交出一条
   「已连接、零流量」的会话。
4. 日志发布合并（120ms 一批）：旧实现**每行**日志都复制 5000 行列表 + 重新解析一次
   statusJSON + 让所有读日志的界面重组一次（设置页有 4 处 `logs.lastOrNull{}` 全量扫描），
   是日志里那条 ANR（`Input dispatching timed out ... 5000ms for MotionEvent(action=DOWN)`）
   的诱因之一。落盘仍逐行同步写，行数不丢；导出日志包含未发布的最后几行。

## 四、测试与验证

已做：

- `go vet ./...` 无告警；`go build ./...` 通过；`go test ./...` **全部通过**
- 新增单测：地址替换双向 + 校验和、无关报文不被改动、隧道内验证的空 client 契约、
  push 缺 v4 的兜底、宿主栈判据、keepalive 常量（7 个用例）
- `gomobile bind` 成功，自动核对 47 个 Java 方法（含 connect / statusJSON）
- APK 校验：`versionCode=79 versionName=0.2.76`、`native-code: arm64-v8a`、
  下载服务返回 `HEAD 200` 且 `Content-Length` 与文件一致

**没做（重要）**：本机没有连接 Android 设备（`adb devices` 为空），因此真实手机上的端到端
连通性无法在这里实测。本次修复的依据是代码路径 + 日志证据 + 单测；每个新判断点都写了日志，
下一次真机日志可以直接定位：

| 日志 | 含义 |
|---|---|
| `隧道内验证通过：出口 X` | 节点确实在转发 IP 包（最硬的证据） |
| `宿主栈没被路由进隧道（源地址 A，tun B）` | 进程被排除 / 分流没覆盖验证端点 |
| `端到端复核失败（本机发包 X B，节点回包 0 B）` | 内核没把包送进 tun |
| `端到端复核失败（本机发包 X B，节点回包 >0 B）` | 回包没到应用（地址替换/校验和） |
| `tun MTU=… < 1280：本轮不配 v6 地址` | 正常跳过，不是错误 |

## 五、下载

同一 Wi-Fi 下手机浏览器打开：

```
http://192.168.5.8:8765/
```

安装包：`xehn-0.2.76.apk`（88.43 MB）。安装需允许「安装未知应用」。
若手机打不开，是 Windows 防火墙拦了 8765（当前无管理员权限，无法自动放行）：
管理员 PowerShell 执行
`New-NetFirewallRule -DisplayName "xhwarp-android APK server (8765)" -Direction Inbound -Protocol TCP -LocalPort 8765 -Action Allow -Profile Any`

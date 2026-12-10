# 工程笔记：内存、DNS、订阅解析与代理生命周期

> 面向手机端（Android / iOS）复用这套协议与配置逻辑时的参考。
> 所有数字来自 Windows 客户端的实测，方法在每节末尾，可在手机上照做。
>
> 对应版本：1.1.35（2026-11-21）

---

## 0. 为什么要有这份文档

1.1.22 ~ 1.1.35 这十几个版本里，反复出现的故障几乎都不是"协议写错了"，
而是**四类系统性问题**：

1. **资源没复用**（每 2 秒泄漏一个连接池）
2. **DNS 解析器选错**（国内 DNS 在并发查询里永远赢）
3. **订阅字段没折叠**（mihomo 只认 `ws-opts`，顶层 `path`/`host` 被静默忽略）
4. **超时预算互相打架**（改了预检没改总预算）

手机端内存和 fd 更紧张，这四类问题会更早暴露。下面逐条给出**症状 → 根因 → 修法 → 测量**。

---

## 1. 内存与句柄（最重要）

### 1.0 全项目复查结论（1.1.53）

把所有 `&http.Client{` / `&http.Transport{` 创建点过了一遍，找出**还在轮询路径里新建**的两处，
都已改为按端口缓存：

| 位置 | 调用频率 | 处理 |
|---|---|---|
| `fetchV6State` → `checkDataPlane` | **每 10 秒**（健康守护） | 改为 `v6ProbeClient(port)` 缓存 |
| `probeDNSTunnel` | 每次连接 + 每次重试 | 复用 `exitProbeClient(port)` + 独立 deadline |

> `exitProbeClient` 刻意不带 Timeout（deadline 由 `fetchExitProbe` 逐请求给），
> 所以复用时必须自己挂 `context.WithTimeout`，否则死隧道上会永久挂住。

其余热点复查结论（都无需改）：

| 项 | 现状 |
|---|---|
| 日志面板 | 只在内存（`appendLog`），不逐行写盘；超 2 万行才裁剪一次 |
| `state.json` | 只在出口 IP/国家**变化时**写，不是每次轮询 |
| geo 数据复制 | `syncBundledResources` 目标已存在就跳过；探测内核直接指向原文件，不复制 |
| `spinLoop` | 隐藏窗口不重绘；首页 7.5fps、其它页 0fps；只有连接中才 60fps |
| 探测内核 | 26 MB/个，并发 14 约 370 MB，测完即回收 |
| 单次延迟测试 | 只启一个内核（1.1.52 从两个合并） |

### 1.1 症状

- 连接状态下内存缓慢上涨：4 分钟 +10 MB，不收敛
- 句柄数持续增长：4 分钟 +204
- 长时间运行（几小时）后界面卡顿、切换页面掉帧

**注意**：GDI/USER 对象数一直稳定（85 / 47），所以不是绘制泄漏——是网络层。

### 1.2 根因

`internal/core/httputil.go` 的 `httpClient(timeout)` **每次调用都新建一个 `http.Transport`**：

```go
// 错误写法
func httpClient(timeout time.Duration) *http.Client {
    return &http.Client{
        Timeout:   timeout,
        Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: timeout}).DialContext},
    }
}
```

而连接状态下有两处**每 2 秒**调一次：

| 调用点 | 用途 |
|---|---|
| `shareLoop` → `core.Connections(apiPort)` | 首页实时流量统计 |
| `statusLoop` → `fetchSessionProbe()` → `fetchExitProbe()` | 出口 IP 刷新 |

每个 `http.Transport` 自带**连接池 + 后台读协程**，`Transport` 没人引用后
它的 idle 连接和 goroutine **不会立刻回收**。每 2 秒一个 → 每分钟 30 个 →
4 分钟 120~200 个，正好对上实测的 +204 句柄。

同类问题还有两处：

- `localProbeClients()`（本地 IP 探测，12 秒一次）
- `fetchExitProbe()`（出口探测，2 秒一次）

### 1.3 修法

**A. 共享 Transport（最有效）**

```go
var (
    apiTransportOnce sync.Once
    apiTransport     *http.Transport
)

func httpClient(timeout time.Duration) *http.Client {
    apiTransportOnce.Do(func() {
        apiTransport = &http.Transport{
            DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
            MaxIdleConns:        16,
            MaxIdleConnsPerHost: 8,
            IdleConnTimeout:     90 * time.Second,
        }
    })
    // 每次仍返回独立 client（各自 timeout），但 Transport 共享 → 连接池复用
    return &http.Client{Timeout: timeout, Transport: apiTransport}
}
```

要点：
- `http.Client` 结构体很轻（几十字节），复制它不复制 Transport
- **每次调用只换 Timeout，不换 Transport**
- `IdleConnTimeout` 设 90s，让 keep-alive 连接活过两轮轮询

**B. 按 key 缓存 client（多端口场景）**

```go
var (
    exitProbeMu      sync.Mutex
    exitProbeClients = map[int]*http.Client{}
)

func exitProbeClient(mixedPort int) *http.Client {
    exitProbeMu.Lock()
    defer exitProbeMu.Unlock()
    if c, ok := exitProbeClients[mixedPort]; ok {
        return c
    }
    c := &http.Client{ /* ... */ }
    exitProbeClients[mixedPort] = c
    return c
}
```

**C. 探测 client 按代理 URL 缓存**（`probeClientFor(proxyURL)` 同理）

### 1.4 测量方法（可在手机上照做）

**Windows**：

```powershell
Add-Type -Namespace Win32 -Name Gui4 -MemberDefinition '
[DllImport("user32.dll")] public static extern uint GetGuiResources(IntPtr hProcess, uint uiFlags);'

$p = Get-Process -Name xehn | Where-Object { $_.MainWindowHandle -ne 0 } | Select-Object -First 1
$p.Refresh()
[Win32.Gui4]::GetGuiResources($p.Handle, 0)   # GDI
[Win32.Gui4]::GetGuiResources($p.Handle, 1)   # USER
$p.HandleCount                                 # 内核句柄
$p.WorkingSet64 / 1MB                          # 工作集 MB
```

**Android**：

```bash
# fd 数（对应 Windows 句柄）
ls /proc/<pid>/fd | wc -l
# 内存（PSS 比 RSS 更准）
adb shell dumpsys meminfo <package> | grep -E "TOTAL PSS|Java Heap|Native Heap"
# goroutine 数（如果开了 pprof）
curl http://127.0.0.1:<pprof-port>/debug/pprof/goroutine?debug=1 | head -1
```

**采样节奏**：连接后每 20 秒一次，至少跑 4 分钟。
**判据**：看**是否收敛**——涨 10 MB 后稳住不算泄漏；线性增长才是。

### 1.5 实测数字

| 指标 | 修复前（4 分钟） | 修复后（4 分钟） |
|---|---|---|
| Handles | 775 → 979（**+204**） | 696 → 680（**-16**） |
| WorkingSet | 56.3 → 66.6 MB（**+10.3**） | 52.1 → 51.4 MB（**-0.7**） |
| GDI | 85（稳定） | 85（稳定） |
| USER | 48（稳定） | 48（稳定） |

**副作用是好的**：连接复用后吞吐从 0.66–1.1 MB/s 提升到 1.43–1.74 MB/s。

### 1.6 手机端特别注意

| 项 | Windows | Android/iOS |
|---|---|---|
| 资源单位 | 内核句柄 | **fd**（`/proc/self/fd`） |
| 泄漏后果 | 卡顿 | **OOM 被杀 / fd 耗尽** |
| 常驻方式 | 托盘 | **前台服务**（跑几小时） |
| 轮询耗电 | 不敏感 | **很敏感** |

建议：
1. **轮询间隔从 2s 放宽到 5–10s**（手机上 2s 一次的网络请求显著耗电）
2. **任何轮询路径里禁止 `new http.Client{}` / `&http.Transport{}`**
3. 给 `Transport` 设 `MaxIdleConnsPerHost`（默认 2 太小，会频繁建连）
4. 前后台切换时**暂停轮询**，回前台再恢复

---

## 2. DNS

### 2.1 最反直觉的一条：nameserver 顺序不重要

mihomo 的 `dns.nameserver` 是**并发查询所有条目、取最快返回的**。

所以：

```yaml
# 这样写没用 —— 国内 DNS 靠 RTT 永远赢
nameserver:
  - 1.1.1.1
  - 223.5.5.5
```

**国内 DNS 必须从列表里删掉**，而不是往后排。

### 2.2 正确的配置

```yaml
dns:
  enable: true
  respect-rules: true            # DNS 请求的出站遵守 rules
  nameserver:                    # 用户查询
    - 8.8.8.8
    - 1.1.1.1
  proxy-server-nameserver:       # 解析节点域名，不走 rules
    - 8.8.8.8
    - 1.1.1.1

rules:
  - IP-CIDR,8.8.8.8/32,<出口组>   # 把解析器地址钉到隧道
  - IP-CIDR,1.1.1.1/32,<出口组>
  - ...
  - MATCH,<出口组>
```

三条缺一不可：

| 项 | 作用 | 缺失后果 |
|---|---|---|
| `respect-rules: true` | DNS 查询走规则 | 查询从本机直发 |
| `IP-CIDR,...,<出口>` | 解析器地址本身走隧道 | 匹配不到 → 回落到 MATCH（可能是 DIRECT） |
| `proxy-server-nameserver` | 解析节点域名 | 用系统 DNS，CDN 域名解析错 |

### 2.3 为什么 `proxy-server-nameserver` 必须不走 rules

它用来把**节点域名**解析成 IP。如果它也走隧道，就变成：
「要连节点 → 先解析节点域名 → 解析要走节点 → 死循环」。

所以 mihomo 让它**永远直连**。这是设计，不是 bug。

**推论**：日志里 `mihomo --> 1.1.1.1:53 doesn't match any rule using DIRECT`
**大概率是这一路**，不是用户查询泄漏。

### 2.4 CDN 前端域名的陷阱

国内 DNS 对套 CDN 的域名（Fastly / Cloudflare 前置）经常返回一个
**能完成 TCP 握手、但 TLS 不认这个 SNI** 的边缘 IP。

实测同一域名：

```
119.29.29.29  →  146.75.113.242        TCP 通，TLS 失败 → 502
223.5.5.5     →  146.75.113.242        同上
1.1.1.1       →  151.101.x.x           正常，1349ms
8.8.8.8       →  151.101.x.x           正常
```

表现就是：节点列表全超时，或者连上后每个请求都 `502 Bad Gateway`。

### 2.5 假泄露 vs 真泄露

| 检测结果特征 | 判定 | 能否消除 |
|---|---|---|
| 解析器全是 Cloudflare / Google，且出口也在同一网内 | **假泄露**（anycast 地理标注差异） | 换非 Cloudflare 的 DoH 可缓解，但无法保证 |
| 解析器出现 `China Telecom` / `China Unicom` / 地方运营商 IP | **真泄露** | 按 2.2 配置即可修 |

**快速自检**：

```bash
curl --proxy http://127.0.0.1:7890 https://www.cloudflare.com/cdn-cgi/trace
```

输出里 `ip=` 是你的出口、`warp=on/off` 是 WARP 状态。
如果整段结果里**没有任何本地 ISP 的痕迹**，就是假泄露。

### 2.6 订阅模式的 DNS 分层必须自己兜底

订阅模式有两个独立渲染器（`subconfig.go`），它为了让 CDN front 域名不被国内解析器答成坏边缘，
会把 `opts.dns` 填成境外列表。**这一步会连带毁掉分流**：

`domesticDNSList()` 用「`o.dns` 是否为空」判断「用户有没有自己配解析器」。
一旦被填成境外列表，它就认为用户显式选了境外 DNS，不再兜底返回国内解析器
→ `haveCN=false` → `nameserver-policy: "geosite:cn"` **整条不渲染**。

后果很隐蔽：`GEOIP,CN,DIRECT` 仍然让大陆域名直连，但解析是境外做的 ——
用「境外解析器给的地址」直连，于是 ipkkm 显示「分流正常」而大陆站点只通 6%。

**修法**：用 `dnsForeignDefault` 字段记住「这是模式默认值，不是用户选择」，
`domesticDNSList` 把「空」和「等于默认值」同等对待。

> 🚨 **排查这类问题时，日志和配置必须对照看。** 这次日志打印 `dns=split(cn=223.5.5.5 ...)`
> 而实际渲染的 config.yaml 里没有 `geosite:cn` —— 日志用的是原始 opts，渲染用的是改过的副本。
> 只看日志会得出「配置是对的」的错误结论。**永远打开 `core/config.yaml` 确认。**

### 2.7 出口是 TCP-only 时，DNS 不能是明文 UDP

mihomo 的规则匹配器遇到 `UDP` 且目标代理 `SupportUDP()==false` 时会 `continue` 到下一条规则，
**不是**下一条候选。所以一条指向 TCP-only 出口的 `IP-CIDR,...,SUB-EXIT` 规则，
对 UDP 查询等于不存在，最终落到 `MATCH` 的 DIRECT —— 明文查询从家宽发出，出口 IP 被藏起来。

日志特征：同一条 `IP-CIDR,8.8.8.8/32` 规则下，TCP 显示 `using SUB-EXIT`，
UDP 显示 `doesn't match any rule using DIRECT`。

**判定出口是否带 UDP**（`egressCarriesUDP`）：**先看出口类型，再看载体**。
Psiphon 是本地 socks5 且渲染时没有 `udp: true`，所以即使载体是订阅节点，出口也不带 UDP。

### 2.8 境内解析器必须是 DoH，不能是明文（1.1.54）

原设计：`nameserver-policy: "geosite:cn": 223.5.5.5` —— 明文 UDP 53。

**这是真泄漏**，不是「分流设计」。国内 ISP 会劫持**所有** UDP 53（不看到达地址），
所以查询实际由 ISP 的解析器回答。用户实测截图：出口在日本/新加坡，
解析器却是 `123.161.62.177`、`36.99.143.37`（都是河南电信）。

修法：境内也用 DoH —— `https://223.6.6.6/dns-query` + `https://1.12.12.12/dns-query`。

**为什么用备用 IP 而不是 223.5.5.5 / 119.29.29.29**：后者是 `dnsGuardResolvers`
（TUN 模式下适配器指向它们），而 `dnsGuardDoHBlockRules` 会 REJECT 到这些 IP 的
443/853，防止浏览器偷偷升级成 DoH 绕过 53 劫持。自己用同一个 IP 会被自己的规则拦掉 ——
实测日志 `223.5.5.5:443 ... using REJECT`，境内域名全部返回空。

AliDNS / DNSPod 的备用地址（223.6.6.6 / 1.12.12.12）提供同样的 DoH 且证书覆盖 IP，
不需要引导解析，也不在拦截名单里。

**`default-nameserver` 只能是纯 IP**：`dnsBootstrapList` 原先把境内列表整份拷进去，
列表改成 DoH 后它就成了 DoH —— 那是自相矛盾的（DoH 需要先能解析才能拨号）。
现在用 `plainIPsOf` 过滤，全是 IP 字面量时干脆不渲染。

> 📌 **改解析器类型时，必须同步检查「谁在拦它」。** 这次就是被自己的防泄漏规则拦住的。

### 2.9 断开只杀一个 PID 会留下十几个核心（1.1.54）

`runDisconnectCmd` 只杀 `state.CorePID`。但每次连接重试、健康修复、OpenVPN 探测、
延迟测试都会各起一个核心，只有最后一个的 pid 被记录 —— 其余全部存活。

用户实测：托盘退出后任务管理器里有十几个 mihomo。

修法：`runDisconnectCmd` 杀完记录 pid 后再 `core.KillStaleCores(bin)` 全量清扫
（它按镜像路径逐个复核，不会误杀别的程序的 mihomo）；GUI 退出的 10s 超时兜底里也加一次。

真机验证：手动起 3 个核心 → `KillStaleCores` 扫掉 3 个。

### 2.10 控制台子进程会让屏幕闪一下（1.1.54）

TUN 模式每次连接/断开都会删建 wintun 设备，走 `pnputil`。`runPnputil` 原来
**没有隐藏控制台**，于是每次都在屏幕上闪一个黑框 —— 用户描述为「点启动/断开，屏幕闪烁」。

`netsh`（`hiddenCmd`）、核心进程（`hideConsole`）、watchdog 都已经隐藏，只有 `pnputil` 漏了。

修法：`SysProcAttr{HideWindow: true, CreationFlags: CREATE_NO_WINDOW}`。

> 全项目扫 `exec.Command` 时，判据不是「它是不是命令行工具」，而是「它是不是控制台程序
> 且从 GUI 启动」。pnputil / netsh / mihomo / 自带的 watchdog 全都是。

---

## 3. 订阅解析

### 3.1 WebSocket 参数必须折叠

分享链接：

```
vless://uuid@cdn.example.com:443?type=ws&path=/ws&host=cdn.example.com&security=tls&fp=chrome
```

解析后**必须**生成：

```yaml
network: ws
ws-opts:
  path: /ws
  headers:
    Host: cdn.example.com
```

而不是：

```yaml
network: ws
path: /ws          # ← mihomo 忽略
host: cdn.example.com   # ← mihomo 忽略
```

**mihomo 的 VLESS 结构里只有 `ws-opts`**，顶层 `path`/`host` 会被静默丢弃。
后果：TCP 通、TLS 通、**WebSocket 升级发不出去** → `502 Bad Gateway` 或超时。

同样的折叠规则适用于：

| 传输 | 目标结构 |
|---|---|
| `ws` | `ws-opts.path` + `ws-opts.headers.Host` |
| `grpc` | `grpc-opts.grpc-service-name` |
| `h2` / `http` | `h2-opts.path` + `h2-opts.host[]` |

**这是"同一个订阅在 v2rayN/FlClash 正常、在我们这全超时"的最常见原因**——
那些客户端在解析阶段就做了这层折叠。

### 3.2 字段白名单

只保留 mihomo 认识的字段。未知字段会让**整个配置解析失败**（核心起不来），
而不是被忽略。

### 3.3 解析后自检

```go
// 折叠后必须没有顶层 path/host
if _, ok := fields["path"]; ok { /* bug */ }
if _, ok := fields["host"]; ok { /* bug */ }
opts, ok := fields["ws-opts"].(map[string]any)
if !ok || opts["path"] == nil { /* bug */ }
```

---

## 4. 系统代理的生命周期

> 这一节是 Windows 特有的（WinINET），但**思路对 Android 的 VpnService 同样适用**。

### 4.1 四道防线

| 时机 | 动作 |
|---|---|
| 连接前 | 读当前代理值存**快照** |
| 断开时 | 还原快照；**还原后仍指向我们**则强制清空 |
| 进程退出 | **无条件**再清一次（幂等，只清自己的端口） |
| 启动时 | 自愈：代理指向我们但端口没监听 → 清掉 |

### 4.2 为什么"还原快照"不够

最常见的死循环：

```
上次退出没清干净 → 代理仍指向 127.0.0.1:7890（死端口）
这次连接 → 快照记录的就是这个死端口
断开时"还原" → 又还原成死端口
```

所以还原后必须**再检查一次**：

```go
if core.SystemProxyEnabledAt(port) {
    // 快照本身就是死代理，强制清空而不是"还原"
    _ = core.UnsetSystemProxy(&core.ProxySnapshot{})
}
```

### 4.3 被其它客户端抢占

v2rayN / FlClash 会按自己的节奏重写 WinINET。检测到后：

1. **尝试夺回**（最多 2 次，避免无限打架）
2. 夺不回 → **结束会话**（`giveUp`：还原代理 + 停核心 + `connected=false`）
3. 界面显示「直连中」，**不能继续显示「已连接」**

**关键**：区分两种状态

| 状态 | 含义 | 动作 |
|---|---|---|
| `ProxyEnable=1` 但服务器是别人 | 被抢占 | 结束会话 |
| `ProxyEnable=0` | 用户自己关的 | 只告警，保留会话 |

### 4.4 清理清单：哪条退出路径撤掉哪一层

「退出后整机没网」的排查成本极高——用户看到的是浏览器超时，不是我们的日志。
所以每加一条**改机器状态**的代码，都要回答：谁撤它？

这台机器上我们只动三样东西，**后两样是全局的**：

| 层 | 作用域 | 谁改 | 撤掉的方式 |
|---|---|---|---|
| 系统代理（WinINET / HKCU） | 当前用户 | `SetSystemProxy` | 还原快照 → 仍指向我们则强清 |
| 适配器 DNS（`netsh`） | **整机** | `guardHostDNS`（仅 TUN） | `restoreHostDNS` |
| TUN 虚拟网卡（wintun 设备） | **整机设备树** | mihomo / sing-tun | `reapOwnTunAdapters`（1.1.51 起） |

> ⚠️ **第三行以前写的是「核心退出即消失」，那是错的。** 实测：创建一个 wintun 适配器、
> 正常 `Close()` 后退出，设备仍然留在系统里（`Status=Disconnected`）。
> 关句柄不等于删设备。1.1.51 之前没有任何代码删它，于是每连一次就永久多一个
> 「本地连接 N」——详见 4.6。

不改 hosts、不改系统路由表、防火墙规则**只有 allow**（拦不住流量），
所以「没网」只可能来自上面这张表。

每一层必须被**所有**退出路径覆盖，漏一条就是一台断网的机器：

| 退出路径 | 系统代理 | DNS guard | TUN 网卡 | 备注 |
|---|---|---|---|---|
| `runDisconnectCmd`（正常断开 / 关闭 GUI / `reconnect`） | ✓ | ✓ | ✓ | 先还原再杀核心，最后删网卡 |
| GUI 窗口关闭 | ✓ `clearProxyIfOurs` | ✓ `restoreHostDNS` | ✓ | 10s 超时后仍执行，三处都幂等 |
| `watchdog`（客户端被强杀） | ✓ | ✓ | — | 经由 `runDisconnectCmd` |
| `runNativeGUI` 启动 | ✓ `healStaleProxy` | ✓ `restoreHostDNS` | ✓ `reapStaleWintun` | 自愈上一次的残留 |
| `reapStaleSession`（每次订阅连接） | ✓ | ✓ | ✓ | 高频路径，见下 |
| **`giveUp`（所有端点都失败）** | ✓ | ✓ | — | 曾经整段跳过 TUN 会话 |
| `healProxyIfStale` | ✓ | — | — | 只关代理 |

**曾经的三个缺口**（1.1.48 修）：`giveUp` 的代理分支是
`if !prev.TUN && len(prev.ProxySnap) > 0`，而 DNS guard 恰恰是 **TUN-only** ——
所以「所有端点都失败」这条路上两层一个都没撤；`reapStaleSession` 只处理代理快照，
不碰适配器；GUI 关闭的 10s 超时分支只调 `clearProxyIfOurs`，而
`runDisconnectCmd` 被超时放弃时跳过的正是 DNS 那一步。

**提权不对称**（第四个缺口）：`guardHostDNS` 在 `!core.IsElevated()` 时直接返回，
`netsh` 的**设与撤都要管理员**。于是提权会话能留下一个非提权启动**永远撤不掉**的
guard——`restoreHostDNS` 打印失败、`dns-guard.json` 留在盘上、适配器一直指向
已经消失的隧道，下次非提权启动撞同一堵墙。现在失败时走
`RestoreSystemDNSElevated`（`proxy-helper dns-restore`，daemon 与 one-shot 两条路径），
复用代理那边已有的单次 UAC 提示。

**两条不能动的前提**：

1. `dnsGuardResolvers` 必须是**真实可用的公共解析器**（`223.5.5.5` / `119.29.29.29`）。
   这样即使客户端崩在还原之前，机器也只是「DNS 不走隧道」，不是「解析不了任何域名」。
   **不要改成内网或已下线的地址**——那就把「慢」升级成「瘫」。
2. `dns-guard.json` 在写第一个适配器**之前**落盘，且**只有还原成功才删**。
   还原失败留着，下次启动重试；解析不出来的才删（否则永远卡住）。

### 4.5 wintun 网卡：为什么必须删，以及怎么只删自己的

**事实一：正常退出也会留下设备。** 探针实测（创建 `XEHNPROBE` → `Close()` → 退出）：

```
pnputil → SWD\Wintun\{BEBC8731-…}  Status=Disconnected  Desc="sing-tun Tunnel"
注册表  → …\Control\Network\{类GUID}\{BEBC8731-…}\Connection\Name = "XEHNPROBE"
```

**事实二：设备名不在 `DeviceDescription` 里。** 所有 wintun 适配器的描述都是
`sing-tun Tunnel`（那是 sing-tun 的 `TunnelType` 常量）。**按描述匹配归属永远失败**，
而且失败得很安静：清理会报「已清理干净」，实际一个都没找到。

**正确的归属来源**是注册表里的连接名：

```
HKLM\SYSTEM\CurrentControlSet\Control\Network\{4d36e972-e325-11ce-bfc1-08002be10318}
  \{设备GUID}\Connection\Name          ← 适配器名（XEHN / 本地连接 5 / Tailscale）
  \{设备GUID}\Connection\PnpInstanceID ← 反查 SWD\Wintun\{GUID}
```

对 `SWD\Wintun\{GUID}` 形态，GUID 就在实例 ID 里，直接读；对 `ROOT\WINTUN\NNNN`
形态没有 GUID，只能扫 class key 用 `PnpInstanceID` 反查。

**删除规则（`deletable`），两条同时满足：**

1. `Started == false` —— 正在使用的**永远不删**。可能是我们自己的活隧道，
   也可能是别人的（删了就是把别人的连接撕了）。
2. 名字是 `XEHN` 或 `XEHN-*` —— Tailscale / WireGuard for Windows / 别人的 mihomo
   描述完全一样，靠名字才分得清。

名字解析不出来（注册表项缺失）的设备**也不删**：无法证明归属就不动。

**稳定名字 + 前后清理，三处配套：**

| 时机 | 做什么 | 为什么 |
|---|---|---|
| 连接前 | `CleanStaleWintun` | 固定名字会被上次的幽灵设备占住（`0xC0000035`），先清再复用 |
| 退出时 | `reapOwnTunAdapters` | Close 不删设备，必须显式删 |
| 启动时 | `reapStaleWintun` | 清理老版本 `XEHN-xxxxxx` 留下的历史残留 |

**别把 `newTunDeviceName()` 改回随机名。** 它现在返回常量 `XEHN`。随机名能绕开
`0xC0000035`，但代价是**每个会话永久多一个设备**——这正是 25 个「本地连接 N」的来源。

### 4.6 Android 的对应问题

Android 没有"系统代理"，但有类似残留：

- `VpnService.establish()` 后进程被杀 → **VPN 接口残留**，系统设置里一直显示已连接
- 必须用 `onRevoke()` / 前台服务保活 / 启动时检查 `VpnService.prepare()`

---

### 4.7 捕获方式 × 连接模式的实测矩阵（1.1.53）

真机跑过的组合，以及每种下"泄漏"的正确判据。**局域网共享与地址族是正交维度**，
`TestConfigMatrix` 静态覆盖 50 种组合（2 连接模式 × 2 捕获方式 × 3 地址族 × 4 分流预设 + LAN）。

| 组合 | DNS 出站实测 | 判定 |
|---|---|---|
| 订阅 + 系统代理 | 境内 → `223.5.5.5:53 DIRECT`；境外 → `1.1.1.1:443 using SUB-EXIT` | 无泄漏 |
| 订阅 + TUN | 同上，另有 `dns-hijack: any:53` | 无泄漏 |
| 订阅 + TUN + 双栈 | 8 次查询全 `DIRECT`（境内解析器），明文 8.8.8.8/1.1.1.1 **0 次** | 无泄漏 |
| WARP + 系统代理 | 全部 `using AWG WARP`（隧道内 UDP） | 无泄漏 |
| 订阅 + Psiphon | 必须 DoH（出口 TCP-only，见 2.7） | 修复后无泄漏 |

**分流实测**（TUN + 绕过大陆 + 订阅）：

```
[TCP] sg.tgalileo.com:443        match GeoSite(cn)               using DIRECT
[TCP] activity.windows.com:443   match GeoSite(geolocation-!cn)  using SUB-EXIT[SG-vless]
[TCP] www.workbuddy.ai:443       match GeoSite(cn)               using DIRECT
```

境内直连 0.07s，境外走出口。**这就是"分流生效"的判据**，比任何测速网站都直接。

**资源实测**（20 节点订阅 + TUN + OpenVPN）：

| 场景 | 工作集 | 句柄 | CPU |
|---|---|---|---|
| 系统代理 | 70 MB | 337 | 0.6s |
| TUN 单栈 | 92 MB | 473 | 1.9s |
| 单个探测内核 | 26 MB | — | — |

**IPv6**：`ipv6: true` 时 TUN 拿到 `fdfe:dcba:9876::1/126`，v6 出口地址是代理段
（`2a09:bac5:…`）而不是本机电信段（`240e:…`）—— 说明 v6 确实过了隧道。
`ipv6: false` 时 v6 不被捕获，此时 v6 流量走本机原生路径。

**局域网共享**三态（`settings.apply`）：

| 凭据 | 行为 |
|---|---|
| 都留空 | 开放代理，页面明示"局域网内任何人都能用"（用户的选择） |
| **只填一个** | **按关闭处理** —— 用户显然想设密码，渲染成开放代理是相反的结果 |
| 都填 | 监听 `0.0.0.0` + `[::]`，无认证 407、带认证 204（实测） |

> 🚨 第二行曾经是个洞：`lanAuth` 只在两个字段都非空时赋值，所以半填状态渲染的是
> **无认证的开放代理**，而提示语「需同时填写才生效」读起来像"共享没开"。

---

## 5. 测速参数

### 5.0 OpenVPN 出口的吞吐基线（2026-12-10 实测，同源同时刻）

| 路径 | 6 路并发 | 说明 |
|---|---|---|
| 本机直连（清华镜像） | **82 MB/s** | 本机带宽上限 |
| 裸 WARP 单层（jsdelivr） | **1612 KB/s（13.2 Mbps）** | 载体上限 |
| OpenVPN 出口（KR 家宽，TCP） | **464 KB/s（3.8 Mbps）** | 载体的 29% |
| OpenVPN 出口（JP 家宽，TCP） | **619 KB/s（5.1 Mbps）** | 载体的 38% |

**结论：出口慢在 relay 层，不在我们的栈。** 差值是「志愿者家宽带宽 + TCP-in-TCP
（OpenVPN proto=tcp，VPN Gate 的 84/98 个节点都是 TCP）」两项，不是配置能消掉的。
要更快只能换节点 —— 所以「固定节点」必须真的生效，用户才能用测速结果里快的那个。

⚠️ **测吞吐必须同时刻测直连对照**：`cdn.jsdelivr.net` 单流在本机直连和隧道下都是
**153 KB/s**（源站/国际链路限制），只测单流会得出「隧道和直连一样慢」的错误结论。

### 5.1 探测必须「拨号」，不能「取页面」

`probeBaseEndpoint` 曾用 `http://www.gstatic.com/generate_204` 判断底座是否转发数据，
而 mihomo inbound 的拨号上限是 **5 秒**，AWG 冷握手最差 **7.18 秒** →
**每一个健康端点都返回 502**，然后被 `markEndpointDead` 写进缓存，最终「no working endpoint found」。

现在改成经 SOCKS 拨 **IP 字面量 `1.1.1.1:80`**（不依赖刚起隧道里还没通的 DNS），
单次 9 秒、最多 3 次。**任何「刚起隧道就验证」的地方都要按这个形状写。**

| 参数 | 值 | 依据 |
|---|---|---|
| 端口预检超时 | **6s** | 跨国 TCP 建连实测 3–5s；2s 会误杀大量可用节点 |
| 单节点总预算 | **42s**（跳过预检时 36s） | 6（预检）+ 30（握手窗口）+ 4（下载）+ 2（余量） |
| 握手窗口 | 30s | OpenVPN 家宽中继实测 5–20s |
| 下载采样窗口 | 6s | 家宽线路要几秒才脱离慢启动；4s 在稳定到 30+ KB/s 的线路上只测到 11.6 |
| 采样口径 | 200ms warmup + 150ms 段 + 中位数 | 1.1.65 起不再用 `bytes/elapsed`（见下） |
| 单节点采样字节 | **512 KiB** | 200ms warmup 后在 10 Mbit/s 上还剩 0.15s 可采；96 节点 48 MB |
| 总下载预算 | **按节点数缩放**（上限 96 MiB） | 固定 16 MiB 时只够 32 个节点 |
| 并发 | **10** | 订阅模式每个探针内核都经同一前置节点拨号，14 路会把前置打到限流 |
| 判定"可用" | 握手成功 + 收到 ≥8 KiB | 8 KiB 只过滤噪声，不是速度门槛 |

⚠️ **采样字节是上限，不是目标**（1.1.65）。原来"必须收满 N 字节才算成功"把
「请求上限」和「门禁」绑成了一件事，于是载荷越大、慢节点越容易判死。
现在门禁只问「有没有数据在动」，速率由时间窗口内的中位数回答。

**预算必须联动**：预检从 2s 改到 6s，总预算就要从 35s 改到 42s，
否则预检放过的节点会在握手第 29 秒被掐断——**换个地方误杀**。

### 5.1 总预算绝不能变成判定依据（1.1.53）

`TotalBytes` 固定 16 MiB、`BytesPerNode` 512 KiB → **只够 32 个节点下载**。
第 33 个之后的节点拿到 `errProbeBudget`，而调用方只认 `Err == nil && Bps > 0` 为成功，
于是全部被画成红色「超时」。

99 个节点 → 32 个能测 → 用户看到「只有二三十个可用」。**数字完全吻合**，
而当时的第一反应是「节点质量下降了」。

现在：
- 预算按 `len(nodes) × BytesPerNode` 缩放，上限 96 MiB —— 它是**流量闸门，不是排名输入**。
- 预算用尽但握手成功的节点是 `partial` 状态：显示握手延迟、不显示速度、**不标红**。
  `ProbeOutcome.BudgetSkipped()` 是这条判据的唯一入口。

> 📌 **任何"全局计数器"都不该决定单个项目的成败。** 它表达的是资源上限，
> 一旦被当成判定条件，结果就会随列表长度漂移，而用户看到的是"这些节点坏了"。

### 5.2 下载测速必须走多源回退

`probeDownload` 原来只用 `speed.cloudflare.com/__down`。实测某些出口
（订阅 SG-vless，364 KB/s 正常转发）对它返回 **2xx + 空 body**，
而同一时刻 jsdelivr 拉 269 KB 毫无问题。单源 = 把「Cloudflare 限流」判成「节点不可用」。

现在走 `throughputFallbackURLs` 全链（cloudflare → jsdelivr → googleapis → unpkg），
任一成功即采纳。`probeThroughput` 一直是这样做的，探测路径漏了。

### 5.3 数据面探测必须并发，不能串行

`dataPlaneSources` 有 5 个源，串行 + 共享预算的写法让**判定取决于哪个源恰好慢**：

```
实测：源1 speed.cloudflare.com → 2xx 但 body 为空（被限流），耗掉整个单源上限
      源2 api64.ipify.org     → 超时
      预算耗尽 → 判定"隧道已死"
而同一时刻该出口用 jsdelivr 拉 269 KB 完全正常
```

健康守护连续 3 次判死后重启出口 —— 这就是「连上一会儿就断、自动重连」。
现在**5 个源并发，先成功者胜出**：慢源不再吃掉别人的预算，每个源每次都有机会。

`probeBudget` 也从 9s 放宽到 `3 × 单源上限 + 1s`（=16s），因为 9s ÷ 5s 只够试 2 个源，
而第 3、4 个（cloudflare trace、amazonaws）恰恰是能救回被过滤出口的。

### 5.4 探测源必须包含一个"只证可达"的源

IP 回显类源（ipify / amazonaws / cloudflare trace）都可能被某个出口拒绝。
加一个静态 CDN 对象作为**可达性兜底**：它不提供出口 IP，只证明"字节穿过了隧道"。

代价：这种情况下 UI 显示不出出口 IP。但「隧道活着但不知道 IP」远好于「把活的隧道判死」。

---

## 6. 踩坑清单（按踩到的顺序）


1. **每次新建 `http.Transport`** → 每 2 秒泄漏一个连接池
2. **国内 DNS 留在 `nameserver` 里** → 并发查询靠 RTT 必胜，删掉而不是后置
3. **顶层 `path`/`host`** → mihomo 只读 `ws-opts`，静默丢弃
4. **端口预检 2s** → 跨国节点在握手前就被判死
5. **预检加长了但总预算没加** → 误杀从"端口不可达"变成"握手超时"
6. **防火墙 `program=` 没加引号** → 路径含空格（`C:\Program Files\...`）时规则静默失败
7. **`proxy-server-nameserver:` 以 `nameserver:` 结尾** → 子串检查误判（写测试时踩到）
8. **`mode: direct` 下用 `/proxies/{name}/delay`** → 仍然能测（API 显式指定代理，不受 mode 影响），但 `MATCH,DIRECT` 会让真实流量直连
9. **提权重启的新副本继承了老进程的单实例互斥量** → 新副本判定"已在运行"，只把老窗口提到前台就退出。日志里表现为连着的几段 `=== startup diagnostics ===` 之后什么都没有。见第 8 节
10. **把单实例互斥量一直握到退出清理结束** → 就是第 9 条的成因：退出路径的 `runDisconnectCmd` 最长 10s，期间互斥量还在手上
11. **TUN 权限只在设置页拦一次** → 用户点了"连接"只看到一行红字，界面上没有任何可点的下一步
12. **出口模式（Psiphon / OpenVPN）的连接入口漏掉了 TUN 权限检查** → 会话正常建立、验证通过、报"已连接"，然后 mihomo 才因为无权限创建设备失败，日志里只剩核心侧驱动错误

---

## 8. TUN 提权链路（Windows）

TUN 的网卡由 core 用**本进程的令牌**创建，所以 `IsElevated()` 为假时 TUN 一定不可用。
这条链路上有三处必须同时正确，缺一处就表现为"点了连接只有红字"：

**① 新副本必须能接班。** `relaunchElevated` 用 `ShellExecuteExW` +
`-successor-pid=<pid>` 启动镜像，旧进程随后 `quitNow()`。
接手方在 `claimSingleInstance` 里用 `WaitForSingleObject` 等前任进程退出，
而不是一见 `ERROR_ALREADY_EXISTS` 就放弃。

**② 退出路径必须先放锁再慢慢清理。** `releaseSingleInstance()` 在
`runDisconnectCmd` **之前**调用。反过来的话，最长 10s 的清理期间互斥量仍在手里，
接手方一直等到超时，又退回"已在运行"。

**③ 每个连接入口都要拦。** `runConnectInner`、`runConnectSubscription`、
`runConnectPsiphon`、`runConnectOpenVPN` 四处，都在做完任何网络工作**之前**
返回同一个错误。GUI 侧 `doConnect` 把这个错误变成"现在以管理员身份重启？"的确认框，
并且**只有确认新副本真的起来了才退出自己**（`relaunchElevated` 会等 3s，
新副本秒退就报错并把控制权留在当前进程，否则用户会得到一个空桌面）。

诊断：`xehn.log` 的 startup diagnostics 里有一行
`elevated=false pid=... successor=...`，先看它，别再从三步之后的失败倒推。

---

## 9. TUN 幽灵网卡与「绕过大陆」的两个坑

### 9.1 同名网卡会撞 GUID

sing-tun 在 Windows 上用
`MD5("wintun" + deviceName)` 直接派生 wintun 设备 GUID。同一个名字永远是同一个
GUID；会话崩溃后设备节点会以 **phantom** 形式留在
`HKLM\SYSTEM\CurrentControlSet\Enum\SWD\WINTUN`，下一次
`WintunCreateAdapter` 报 `0xC0000035`（"Cannot create a file when that file
already exists"），而 `WintunOpenAdapter` 又打不开一个不存在的设备。

实测：`MD5("wintun" + "Meta")` = `{0AFD3ED9-02C8-0811-124D-1682118B6574}`，
与机器上幽灵设备 `Meta Tunnel` 的 InstanceId 完全一致。mihomo 的默认
`device` 是 `Meta`，所以每次都会撞上它。

**1.1.37–1.1.50 的做法**：每次连接生成 `tun.device: XEHN-xxxxxx`（`newTunDeviceName`）。
名字变 → GUID 变 → 绕开幽灵设备。

> 🚨 **这个做法已被推翻，不要再改回去。** 它绕开幽灵设备的代价是：
> 旧设备从此**没有任何代码会再打开它，也就永远不会被删除**。
> 而实测证明关句柄不删设备（见 4.5），所以**每连一次就永久多一个「本地连接 N」**。
> 一位用户因此攒了 25 个 wintun 设备。
>
> **现在的做法（1.1.51+）**：固定名字 `XEHN`，靠**连接前清理**（`CleanStaleWintun`）
> 解决同名撞车，靠**退出时删除**（`reapOwnTunAdapters`）解决残留。
> 只有清理失败（设备删不掉、名字仍被占）时才回退到随机名 —— 宁可多一个网卡，
> 也不能连不上网。

**另一个坑**：mihomo 把 TUN 创建失败当**非致命**错误——日志里一行
`Start TUN listening error`，进程继续提供 mixed 端口。于是 `WaitReady`
和隧道验证都通过，客户端报"已连接"，但系统流量根本没被接管。现在 GUI
通过 `coreTap` 抓这一行，在连接结果里单独报错；同时 `xehn.log` 会记录
`[core] ... level=error ...`，下次不用再靠猜。

### 9.2 预设只在重连时生效

`proxy_mode` 是渲染期参数：改了设置但不断开重连，运行中的 core 仍用旧配置。
设置页的 `setDirty` 只显示一行小字，很容易被忽略。

现在 `pickpreset:` 会：
1. 把 `规则预设已切换为「…」` 写进日志面板；
2. 如果当前已连接，弹确认框"需要重新连接才能生效。现在重连？"，确认后
   走 `reconnectForPreset()`（断开 → 重连）。

`xehn.log` 里每个会话有一行
`[connect] preset=bypass tun=true device=XEHN-xxxxxx`，排查"分流没生效"
先看它，而不是看设置页显示什么。

### 9.3 Geo 数据：大小不等于完整

`GeoDataReady` 只查文件大小；一个被截断的 `geosite.dat` 仍然能过 512KB 下限，
但 mihomo 在加载 `geolocation-!cn` 时会 fatal（`invalid wire-format data`）。
「绕过大陆」恰好要用这个分类，于是表现为"选了绕过大陆就连不上/TUN 起不来"。

现在：
- `core.GeoDataValid` 用 `mihomo -t -d <dir> -f <probe>` 真正解析
  `geosite:cn` + `geosite:geolocation-!cn` + `geoip:cn`，结果按文件
  size+mtime 缓存；
- `DownloadGeoData` 发现现有文件解析失败会**重新下载覆盖**，不再因为
  "大小够了"就跳过；
- `pack.ps1` 在打包时跑同一个探针，坏数据直接中止打包；
- startup diagnostics 多两行 `geodataValid=...` 和 `proxyMode=...`。

---

## 10. 界面帧预算（Windows 绘制，1.1.66）

### 10.1 一帧必须画进 16ms

`spinLoop` 用 16ms 的 ticker 驱动连接动画。界面线程只有一个，
**一帧画不完，点击消息就排在下一帧后面**——用户看到的就是「鼠标转圈」。
这不是某个操作慢，是每帧都超预算。

实测（1080×700，本机）：

| 版本 | 空闲单帧 | 连接中单帧 |
|---|---|---|
| 1.1.65 | 27–42ms（最长 210ms） | 25–30ms |
| 1.1.66 | 11–20ms | **9–10ms** |

1.1.65 的 27ms 拆开是：壁纸 ~19ms（290 次 GDI 填充）、重复的整面底色 ~6ms、
流量卡面积图 ~6ms（240 次 1px 填充）、其它 ~7ms。

### 10.2 三条硬规则

1. **静态的东西不许每帧重画**。壁纸（尺寸+主题）、logo、文字宽度都是静态的：
   壁纸进离屏位图 + `BitBlt`，logo 按宽度缓存，文字测量按 `(字体,字符串)` 缓存。
2. **整面填充只许一次**。`paintWallpaper` 返回「是否已铺满」，铺满了就不再填底色。
   同一块像素一帧填两遍是纯浪费，而且量级不小（~6ms）。
3. **画刷缓存必须有界**。动画每帧混出新颜色，按颜色缓存会**每秒泄漏 ~48 个 GDI 句柄**
   （实测 228 → 1660）。`sweepBrushes` 每帧推进代际，超过两帧没用到的释放。

### 10.3 动画只重画它自己那一块

连接/断开时真正变化的只有按键（光晕、脉冲环、状态字）和下面的会话时钟。
`invalidateKeyBox` 只标记按键方框（半径 1.45R，向下含时钟行），
帧耗时从 25ms 掉到 9–10ms。**返回 false 时必须退回整窗重绘**——
几何还没算出来（首帧前、别的页面）时不能只画一块。

配套：动画降到 30fps（光晕周期 2.2–4.5s，60fps 看不出差别，CPU 减半）。

### 10.4 怎么量（`XEHN_DIAG_FILE=<路径>` 开启，默认不输出）

| 探针 | 量什么 | 正常值 |
|---|---|---|
| `recordFrame` | 单帧耗时、超预算帧数 | 10–20ms |
| `startUIStallProbe` | `SendMessage(WM_NULL)` **阻塞**往返 = 用户点击要等多久 | < 40ms |
| `GetGuiResources` | GDI / USER 句柄数 | 不涨 |
| `span` | 分项耗时（壁纸/页面/按键/流量卡/填充/文字/测量/光晕） | — |
| `startAutoClick` | `XEHN_UI_AUTOCLICK=connect@7000,connect@40000` 脚本化点击 | — |

**三个踩过的坑：**

- 🚨 **`walk.Synchronize` 测不出卡顿**：它是 `PostMessage` + 队列，**投递即返回**，
  拿它做往返计时永远是 0ms。必须用 `win.SendMessage(hwnd, WM_NULL, 0, 0)`。
- 🚨 **分项平均要除以帧数，不是 span 调用次数**：一帧里有十几次 span 调用，
  除错分母会把每个分项缩成 1/11（1.4ms 对真值 15ms），
  于是得出「帧只要 1.4ms、慢在别处」的相反结论。
- 🚨 **窗口隐藏时 `spinLoop` 不出帧**：一次测量里 55 秒只有 1 帧，
  分项数据漂亮得像「优化成功」，其实是窗口根本没画。**先看帧数，再看耗时。**

---

## 7. 验证清单（每次改完跑一遍）

```bash
go vet ./...            # 期望：只有 2 处标准 Win32 unsafe 警告
go test ./...           # 期望：全绿
gofmt -l .              # 期望：无输出
```

然后真机跑：

1. 连接 → 每 20 秒采样 4 分钟 → **句柄和内存必须收敛**
2. 断开 → 检查系统代理**是否已还原**
3. 强杀进程 → 重启 → 检查代理**是否被自愈**
4. 订阅测速 → 看日志里 `probe group ok: N/M` 和每个失败节点的原因
5. DNS 检测站 → 对照 2.5 判断真假泄露
6. TUN + 开了 DNS 保护 → 连接后**强杀客户端和核心**，然后看两件事：
   - `Get-DnsClientServerAddress` 里物理网卡是否还指向隧道 DNS（`dns-guard.json` 还在？）
   - `Get-NetAdapter | ? Name -like 'XEHN*'` 是否为 0
   > 这两项是「退出后整机没网」的唯一真实来源，见 4.4。
7. 系统代理模式连一次 → 断开 → 换 TUN 模式连 → 断开 → **代理必须干净**
   （混合会话最容易漏，`giveUp` / `reapStaleSession` 都是为它补的）
8. **TUN 连一次 → 正常 `disconnect` → wintun 设备必须归零**（1.1.51 起）：

   ```powershell
   (pnputil /enum-devices /class Net /format xml |
     Select-String 'WINTUN').Count      # 期望 0
   ```

   连**三次**再断开，仍然要是 0。设备名必须始终是 `XEHN`，不能出现 `XEHN-xxxxxx`
   —— 出现就说明「连接前清理」没生效，退化成了每次新建。见 4.5。

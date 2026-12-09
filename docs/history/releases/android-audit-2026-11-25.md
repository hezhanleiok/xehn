# XEHN Android 问题排查报告

> 审查对象：`E:\xehn-android`（只读，未做任何改动）
> 对照基准：Windows 客户端 1.1.35（`D:\work\xhwarp\warp-client`）
> 审查时间：2026-11-25
> 当前源码版本：0.2.76（CHANGELOG 最后一条）

---

## 0. 先看这一节：报告的可信度边界

这次是**纯静态审查**——只读代码，没有真机日志、没有 logcat、没有复现。

所以下面每条都标了**确定度**：

| 标记 | 含义 |
|---|---|
| **已确认** | 代码里能直接看到的问题，改就对了 |
| **高度可疑** | 代码路径明显有问题，但需要日志确认触发条件 |
| **待验证** | 有嫌疑，需要特定信息才能判断 |

**开工前必须先拿到三样东西**，否则修完还是抓瞎：

1. `filesDir/logs/vpn.log`（完整连接日志）
2. `filesDir/logs/crash.log`（崩溃堆栈，`VpnLog` 已经在写了）
3. `adb logcat -b crash`（native crash 或 ANR 的 Java 栈）

**`VpnLog` 的实现很扎实**（每行 flush、未捕获异常写 `crash.log`），所以这两个文件一定存在，直接取就行。

---

## 1. WARP 协议连接失败

### 1.1 代码现状（这部分写得不错）

`engine/warpbackend.go:2257` 的 `warpBackend.Connect` 防御做得比 Windows 版还细：

- 失败时回收没人接管的 tun fd（`releaseLeftoverTunFD`）
- 连续 2 次「账号相关」失败才删本地账号缓存（`accountFailStreak`），且显式排除了 tun 建立失败 / 用户取消 / OpenVPN 节点失败 / Psiphon 失败 / 无可用端点
- 取消时实时查 `ctx.Err()` 和状态机，避免「连接结果到达时会话已结束」的幽灵状态

**所以问题不在编排层**，在更下面。

### 1.2 三个可疑点

#### A. 端点扫描的兜底不足（高度可疑）

`engine/warp/discovery.go` 负责扫 Cloudflare 边缘。Windows 版这里有个关键设计：
**扫描失败不等于连不上**——会用内置的默认端点列表兜底。

**检查 Android 是否也这样**：

```bash
grep -n "primaryWarpPorts\|defaultEndpoints\|fallback" engine/warp/discovery.go
```

如果扫描结果为空就直接返回「没有可用端点」，那么**只要 Cloudflare 的扫描接口被墙或超时，WARP 就必然连不上**——而订阅模式（走用户节点）不受影响。这正好符合用户描述「WARP 连不上、开端口能连」。

**修法**：扫描失败时用内置端点列表（`162.159.192.1` ~ `162.159.192.10` 的 2408/500/1701/4500 端口组合）兜底，日志写「扫描无结果，使用内置端点 N 个」。

#### B. 账号注册被墙（高度可疑）

`api.cloudflareclient.com` 在国内直连经常超时。Windows 版的处理是**注册失败也能用缓存账号继续连**。

**检查**：注册失败的分支是「直接返回错误」还是「有缓存就用缓存」。

```bash
grep -n "register\|Register" engine/warpbackend.go | head -20
```

如果是硬失败，那么**第一次安装时必然连不上**（没有缓存账号 + 注册被墙）。这能解释「WARP 从没成功过」。

**修法**：注册失败时，若本地有账号缓存（`warpscout-account.json`）就用缓存继续；两者都没有才报错，且错误文案要写清是「注册被墙」而不是笼统的「连接失败」。

#### C. MTU 与 IPv6 的组合（已确认修过，但检查是否漏分支）

CHANGELOG 0.2.76 记了：`MTU < 1280` 的接口不能配 IPv6 地址，否则 `establish()` 直接 EINVAL。

**检查是否所有建 tun 的路径都按 `mtu >= 1280` 判断**：

```bash
grep -n "addAddress.*::\|IPV6_MIN_MTU\|mtu >= 1280" app/src/main/java/com/xiaohe/vpn/WarpVpnService.kt
```

漏一条，那条路径就 100% 连不上。

---

## 2. 开端口连接成功，但无法访问网页

### 2.1 先确认是哪一层断了

「连接成功」在这个项目里有两种含义，必须分开看：

| 判定来源 | 可信度 |
|---|---|
| 状态机到 `connected` | **不可信**（只说明握手完成） |
| 出口验证拿到 `ip=` | 可信 |

0.2.75 修过一次「假验证」：排除自身包名后，Go 的 socket 是直连的，直接请求 gstatic 只能证明「本机能上网」。

**现在的出口验证走 `socks5://127.0.0.1:<mixed-port>` → 组 → 节点**，这个是对的。

所以如果日志里**有**「出口 IP: x.x.x.x」，说明隧道真的通了，问题在 **DNS 或路由**；
如果**没有**出口 IP 却显示已连接，问题在**验证逻辑**。

### 2.2 DNS 这块已经做得很好，但有一个洞

`WarpVpnService.kt:1790` 附近的 `dnsServers()`：

```kotlin
val dns = (userDns + listOf("1.1.1.1", "8.8.8.8") + pushedClean).distinct()
```

- 剔除国内解析器（`LEAKY_RESOLVERS` 含 223.5.5.5）✓
- 用户设置优先 ✓
- 公共兜底 ✓
- 防泄漏时给解析器加主机路由 ✓

**这个洞在 `dnsGuard = false` 的情况**：

```kotlin
if (s.dnsGuard) {
    // 给 dns 加主机路由
} else {
    EngineBridge.note("[dns] 下发 ...（防泄漏已关闭）")
}
```

**防泄漏关闭时，解析器的包没有任何路由保证**。在「绕过大陆」模式下，`0.0.0.0/0` 是分段加的（gaps 里补路由），如果 1.1.1.1 恰好落在被排除的 CN 网段之外没被覆盖，DNS 就会从物理网卡出去——**而 tun 是唯一出路的场景下，这个查询直接黑洞**。

**修法**：`dnsGuard` 关闭时也至少保证**解析器地址走 tun**（这是功能正确性问题，不是隐私问题）。

### 2.3 mihomo 的 tun 地址（已确认修过，检查回归）

0.2.75 的核心修复：mihomo 的 tun 在 fd 模式下不读 fd 上的地址，默认 `172.19.0.1/30`，
而 VpnService 建的是 `198.18.0.1/30`，gvisor 收到「发往 198.18.0.1」的包发现不属于自己，直接丢。

**检查 `BuildConfig` 是否仍显式写了 `inet4-address`**：

```bash
grep -n "inet4-address\|198.18.0.1" engine/subout/mihomo.go
```

这个如果被后续改动覆盖掉，会立刻复现「能连不能上」。

### 2.4 「绕过大陆」模式的路由空洞（高度可疑）

`WarpVpnService.kt:1615` 和 `1650`：

```kotlin
for ((net, len) in gaps) b.addRoute(intToIp(net), len)
```

这是「把 CN 网段从 tun 里排除，其余全走 tun」的实现。**要验证 gaps 的计算是否覆盖了全部 IPv4 空间**——
漏一个网段，那一段的所有网站就打不开，表现正是「有的网站能开、有的打不开」。

**验证方法**：连接后执行

```bash
adb shell ip route show table all | grep tun
```

对比 `0.0.0.0/0` 是否被完整拆分。

---

## 3. 页面经常卡

### 3.1 已经修过的（0.2.76）

> 日志发布合并（120ms 一批）：旧实现是**每行**复制 5000 行列表 + 重新解析一次 statusJSON + 让所有读日志的界面重组一次，是 ANR 的诱因之一。

这个修得对。**但要检查是否还有同类问题**。

### 3.2 日志列表的复制开销（**已确认**，这是卡顿的主因）

先排除一个误判：**渲染没问题**。`LogCard` 只画最近 40 行：

```kotlin
logs.takeLast(40).reversed().forEach { Text(...) }
```

问题在**数据层**。`EngineBridge.kt:684`：

```kotlin
_state.value = _state.value.copy(logs = (_state.value.logs + batch).takeLast(LOG_KEEP))
```

`LOG_KEEP = 5000`（`EngineBridge.kt:44`）。

这一行每次执行会：

1. `logs + batch` —— **复制整个 5000 元素列表**
2. `.takeLast(LOG_KEEP)` —— **再复制一次**

日志刷屏时批量间隔 120ms，也就是**每秒 8 次 × 2 次复制 = 每秒 16 次全量列表拷贝**。
5000 个 String 引用 × 16 = 每秒 8 万个元素搬运，全部落在主线程的 StateFlow 派发上。
这就是「页面卡」的直接来源，也解释了为什么只在**连接中/日志多**的时候卡。

**修法**（按推荐顺序）：

**A. 降低保留行数**（最小改动）

```kotlin
private const val LOG_KEEP = 300
```

界面只显示 40 行，300 行足够排查最近的上下文。

**但要同时改导出**：`logsText()` 现在读的是 `_state.value.logs`，降到 300 后导出的日志会缺。
改成从文件读（`VpnLog` 落的是全量，一行不丢）：

```kotlin
fun logsText(): String = VpnLog.readAll(appCtx)   // 新增，读整个 vpn.log
```

**B. 用可变容器 + 只读快照**（彻底）

```kotlin
private val logRing = ArrayDeque<String>(LOG_KEEP)
// 写入时
logRing.addLast(line)
if (logRing.size > LOG_KEEP) logRing.removeFirst()
// 派发时只快照一次
_state.value = _state.value.copy(logs = logRing.toList())
```

`ArrayDeque.addLast` 是 O(1)，`toList()` 仍然 O(n) 但**只做一次**（现在是两次）。

**C. 派生状态**（配合 §3.3）

界面只订阅「最近 40 行」，而不是整个 `logs`：

```kotlin
val recentLogs by remember { derivedStateOf { state.logs.takeLast(40) } }
```

这样 5000 行的变化不会触发整页重组。

### 3.3 2 秒轮询的连锁反应（待验证）

`engine.go:197`：

```go
const statsInterval = 2 * time.Second
```

每 2 秒采样一次状态，通过 StateFlow 推到 UI。**如果 UI 侧把整个 State 对象当成重组依赖**（而不是只订阅用到的字段），那么每 2 秒整个首页重组一次。

**检查**：

```bash
grep -n "collectAsState\|collectAsStateWithLifecycle" app/src/main/java/com/xiaohe/vpn/ui/HomeScreen.kt
```

**修法**：用 `collectAsStateWithLifecycle`（后台停止收集），并把 State 拆成多个小 StateFlow（或 `map` 出派生状态），避免整页重组。

### 3.4 手机上 2 秒轮询本身偏密

Windows 版用 2 秒没问题（插电、散热好）。手机上：

- 前台时 2 秒一次网络/统计采样，**耗电明显**
- 建议 **前台 3 秒、后台停止**

`statsInterval` 是常量，改成可配置或按前后台切换。

---

## 4. 闪退

### 4.1 先看 `crash.log`

`VpnLog` 已经在捕获未处理的 Java/Kotlin 异常。**这一步不做，后面全是猜。**

```bash
adb shell run-as com.xiaohe.vpn cat files/logs/crash.log
```

### 4.2 代码里三个高风险点

#### A. JNI 边界（`EngineBridge`）

Go 侧 panic 会直接杀进程，Kotlin 侧捕获不到。**检查 `EngineBridge` 的每个 native 调用是否包了 try-catch**：

```bash
grep -n "external fun\|System.loadLibrary" app/src/main/java/com/xiaohe/vpn/EngineBridge.kt
```

**修法**：Go 侧每个导出的函数加 `defer recover()`，panic 转成 error 返回，不要让它穿过 JNI。

#### B. 大数组/大字符串跨 JNI（高度可疑）

状态 JSON、日志行如果每次轮询都整块跨 JNI 传，GC 压力很大。5000 行日志 + 2 秒一次 → 容易 OOM。

**修法**：日志增量传递（只传新增行），状态只传变化字段。

#### C. `VpnService` 生命周期

`onRevoke()`（用户在其他 App 里关掉 VPN）、`onDestroy()`、进程被杀——这三条路径如果没把 Go 引擎和 tun fd 一起收掉，下次启动会拿到残留 fd。

**检查**：

```bash
grep -n "onRevoke\|onDestroy\|stopSelf\|releaseLeftoverTunFD" app/src/main/java/com/xiaohe/vpn/WarpVpnService.kt
```

`releaseLeftoverTunFD` 存在（`warpbackend.go:2272` 调了），但要确认 `onRevoke` 也走这条。

---

## 5. 一个跨平台的同类问题（重点）

Windows 版 1.1.34 修了一个**追了五个版本**的 bug：

> 分享链接 `vless://...?type=ws&path=/ws&host=xxx` 解析后，`path` 和 `host` 留在**顶层**，
> 而 mihomo 只读 `ws-opts.path` / `ws-opts.headers.Host`，顶层键被静默丢弃。
> 结果 TCP 通、TLS 通，但 WebSocket 升级发不出去 → **502 / 全超时**。

### 5.1 Android 版有没有同样的问题

**很可能有**。证据链：

1. `engine/subout/subscription.go:249` 用 `convert.ConvertsV2Ray(trimmed)` 解析 URI 列表
2. 解析结果直接进 `sanitizeProxies`（`subscription.go:260`），它只做三件事：
   - 类型白名单
   - `server` 非空
   - 名称去重
3. **没有任何一步把扁平的 `path`/`host` 折进 `ws-opts`**
4. `patchTLSHost`（`subscription.go:131`）只处理**已存在的** `ws-opts`：
   ```go
   if ws, ok := p["ws-opts"].(map[string]any); ok {
   ```
   扁平字段进来时这个 `if` 直接跳过

5. 测试 `subscription_formats_test.go:16` 用的就是
   `?type=ws&host=a.com&path=%2Fws`，但**只断言了 `type == "vless"`**，没验证 `ws-opts`

### 5.2 怎么确认

在 `engine/subout` 下加一个**临时**测试（不改生产代码）：

```go
func TestVLESSWSFolded(t *testing.T) {
    uri := "vless://uuid@cdn.example.com:443?type=ws&security=tls&path=%2Fws&host=cdn.example.com&sni=cdn.example.com#n"
    nodes, _, err := ParseSubscriptionWithSecret([]byte(uri), "")
    if err != nil { t.Fatal(err) }
    p := nodes[0]
    if _, ok := p["path"]; ok { t.Error("顶层 path 残留，mihomo 会忽略它") }
    if _, ok := p["host"]; ok { t.Error("顶层 host 残留") }
    ws, ok := p["ws-opts"].(map[string]any)
    if !ok { t.Fatalf("ws-opts 缺失: %#v", p) }
    if ws["path"] != "/ws" { t.Errorf("ws-opts.path=%#v", ws["path"]) }
}
```

**如果这个测试失败**，就确认了同一个 bug，按 5.3 修。

### 5.3 修法（照抄 Windows 版）

在 `engine/subout/subscription.go` 加：

```go
// normalizeTransport 把分享链接里的扁平键折进 mihomo 真正读取的嵌套结构。
// 分享链接是 ?type=ws&path=/ws&host=x，解析后 path/host 留在顶层；
// mihomo 的 VLESS 只读 ws-opts.path 和 ws-opts.headers.Host，顶层键被静默丢弃，
// 于是 WebSocket 升级请求发不出去，CDN 回 502 或直接超时。
func normalizeTransport(p map[string]any) {
	netw := strings.ToLower(strings.TrimSpace(fieldString(p["network"])))
	switch netw {
	case "ws", "websocket":
		path, host := fieldString(p["path"]), fieldString(p["host"])
		if path == "" && host == "" {
			return
		}
		ws, _ := p["ws-opts"].(map[string]any)
		if ws == nil {
			ws = map[string]any{}
		}
		if path != "" {
			if _, ok := ws["path"]; !ok {
				ws["path"] = path
			}
		}
		if host != "" {
			hdr, _ := ws["headers"].(map[string]any)
			if hdr == nil {
				hdr = map[string]any{}
			}
			if _, ok := hdr["Host"]; !ok {
				hdr["Host"] = host
			}
			ws["headers"] = hdr
		}
		p["ws-opts"] = ws
		p["network"] = "ws"
		delete(p, "path")
		delete(p, "host")
	case "grpc":
		if svc := fieldString(p["grpc-service-name"]); svc != "" {
			opts, _ := p["grpc-opts"].(map[string]any)
			if opts == nil {
				opts = map[string]any{}
			}
			if _, ok := opts["grpc-service-name"]; !ok {
				opts["grpc-service-name"] = svc
			}
			p["grpc-opts"] = opts
			delete(p, "grpc-service-name")
		}
	case "h2", "http":
		path, host := fieldString(p["path"]), fieldString(p["host"])
		if path == "" && host == "" {
			return
		}
		opts, _ := p["h2-opts"].(map[string]any)
		if opts == nil {
			opts = map[string]any{}
		}
		if path != "" {
			if _, ok := opts["path"]; !ok {
				opts["path"] = path
			}
		}
		if host != "" {
			if _, ok := opts["host"]; !ok {
				opts["host"] = []any{host}
			}
		}
		p["h2-opts"] = opts
		delete(p, "path")
		delete(p, "host")
	}
}

func fieldString(v any) string {
	s, _ := v.(string)
	return s
}
```

然后在 `sanitizeProxies` 的循环里、`out = append(out, p)` **之前**调用：

```go
normalizeTransport(p)
out = append(out, p)
```

**注意**：`patchTLSHost` 应该在 `normalizeTransport` **之后**调用（如果它也在同一路径上），
否则它看不到 `ws-opts`。

---

## 6. 修复优先级建议

| 优先级 | 项 | 理由 |
|---|---|---|
| P0 | 取 `crash.log` + `vpn.log` | 没有日志，后面全是猜 |
| P0 | 验证 §5 的 WS 折叠 | 一个 bug 影响所有 WS 节点 |
| P1 | WARP 端点扫描兜底（§1.2 A） | 决定 WARP 能不能连上 |
| P1 | 账号注册失败用缓存（§1.2 B） | 首次安装能否用 |
| P1 | 日志列表 `LazyColumn`（§3.2） | 卡顿最直观的来源 |
| P2 | `dnsGuard` 关闭时也保证解析器走 tun（§2.2） | 功能正确性 |
| P2 | `collectAsStateWithLifecycle` + 状态拆分（§3.3） | 减少重组 |
| P2 | JNI 边界 `recover`（§4.2 A） | 防闪退 |
| P3 | `statsInterval` 按前后台调整（§3.4） | 省电 |

---

## 7. 验证清单（改完必须跑）

```bash
# 1. 编译
cd engine && GOOS=android GOARCH=arm64 CGO_ENABLED=1 go build ./...

# 2. 单元测试（含新增的 WS 折叠测试）
go test ./engine/subout/...

# 3. 真机
#    - WARP 模式：连接成功 + 出口 IP 非空 + 浏览器能开 google.com
#    - 订阅模式：同上
#    - 订阅 + OpenVPN 出口：同上（这是历史上最容易「假成功」的组合）
#    - 连续开关 5 次，检查有没有残留 tun（设置里看 VPN 图标）
#    - 后台放 30 分钟再回来，看有没有闪退（取 crash.log）
```

---

## 8. 和 Windows 版的关键差异（供参考）

| 项 | Windows 1.1.35 | Android 0.2.76 |
|---|---|---|
| DNS 解析器 | `8.8.8.8, 1.1.1.1, 1.0.0.1`（纯国外） | 用户设置 + `1.1.1.1/8.8.8.8` 兜底 + 剔除国内 ✓ |
| DNS 走隧道 | `respect-rules` + `IP-CIDR` 钉出口 | 主机路由（`dnsGuard` 时）⚠ 关闭时无保证 |
| WS 参数折叠 | **已修**（`normalizeTransport`） | **很可能未修** ⚠ |
| 连接池复用 | **已修**（共享 Transport） | 不适用（Go 引擎不是长驻 HTTP 客户端） |
| 测速预算 | 预检 6s / 单节点 42s / 并发 10 | 待核对 `engine/subout/speed.go` |
| 系统代理 | 四道防线 + 抢占检测 | 不适用（`VpnService`） |
| 日志 | 写文件 | 写文件 + `crash.log` ✓ 比 Windows 好 |

**最后一件事**：测速参数（`engine/subout/speed.go`）我核对了各处超时，都不是 Windows 版
那个「预检 2 秒」的问题——`speed.go` 里是 3s / 5s / 6s（`APIAvailable` 那个 2s 是探本地控制器，
与节点无关）。所以**测速误杀这条在 Android 上不成立**，不用动。

真正要核对的是**并发数和单节点总预算**：

```bash
grep -n "Concurrency\|PerNodeTimeout\|sem :=" engine/subout/speed.go
```

Windows 版是并发 10、单节点 42s。如果 Android 还是 6 / 35s，46 个节点会慢一倍多，
但**不会误杀**（只是慢）。

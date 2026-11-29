# 0.2.77：按 `android-audit-2026-11-25` 逐项核实与修复

审查报告：`D:\work\xhwarp\release\android-audit-2026-11-25.md`（纯静态，无真机日志）
本次构建：`xehn-0.2.77.apk`（versionCode 80，arm64-v8a，88.44 MB）

原则：**先核实再改**。报告里两条推测经核实不成立，已标注并说明依据，没有照着改。

---

## 一、真机日志（报告 P0）— 本轮拿不到

`adb devices` 为空，构建机上没有设备；仓库里也没有落盘的 `vpn.log` / `crash.log`。
所以「闪退」的根因**仍未确认**，只能做报告里那类「不让它发生」的兜底（见 §4.2 A）。
下次接到手机直接取：

```
adb shell run-as com.xiaohe.vpn cat files/logs/vpn.log    > vpn.log
adb shell run-as com.xiaohe.vpn cat files/logs/crash.log  > crash.log
adb logcat -b crash -d                                     > crash-tombstone.txt
```

---

## 二、核实结果总表

| # | 报告项 | 结论 | 处置 |
|---|---|---|---|
| 1.2 A | 端点扫描无兜底 | **不适用** | 端点池是内置静态表，不依赖 Cloudflare 扫描接口 |
| 1.2 B | 注册被墙硬失败 | **确认，且更糟** | 过期不删 + 注册失败回退旧账号（+3 个单测） |
| 1.2 C | MTU/IPv6 漏分支 | **本来就对** | 两条建 tun 路径都有 `v6OK = mtu >= 1280` |
| 2.2 | `dnsGuard=false` 时 DNS 无路由 | **确认** | 主机路由改为无条件添加 |
| 2.3 | mihomo `inet4-address` 回归 | **未回归** | `198.18.0.1/30` 仍在 |
| 2.4 | 补集路由漏网段 | **算法正确** | 等价实现做性质检查：覆盖量 = 2³² − 排除量，零交集 |
| 3.2 | 日志列表复制开销 | **确认** | 5000→300 + 环形缓冲单次快照 + 导出读文件 |
| 3.3 | 每秒轮询整页重组 | **确认** | statusJSON 去重 + `collectAsStateWithLifecycle` |
| 3.4 | 2 秒采样耗电 | **未改** | 见「四、刻意没做的」 |
| 4.2 A | JNI 边界 panic | **确认（机制层面）** | 四个导出入口 + 连接 goroutine 加 recover |
| 4.2 B | 大字符串跨 JNI | **不适用** | `Logs()` 不在轮询路径上，statusJSON 很小 |
| 4.2 C | `onRevoke`/`onDestroy` 残留 | **本来就对** | 两者都走 `shutdown()`（含 closeTun） |
| 5 | WS 扁平键 | **不成立**（有测试） | 加防御性 `normalizeTransport` + 锁定测试 |

---

## 三、逐条说明（含证据）

### 1.2 A 端点扫描兜底 —— 不适用

`warp/pools.go` 的 `poolsV4` 是 14 个 `/24` 的**内置静态表**，`expandPools(2)` 每个网段
抽 2 个 → 固定 28 个候选，`candidates()` 里只有「`Endpoint` 钉死」和「`Skip` 排除」两种
空集，都会给出明确错误。不存在「扫描接口被墙 → 端点池为空」这条链路。

### 1.2 B 注册被墙 —— 确认，且旧代码会先毁掉还能用的凭据

旧逻辑（`warp/config.go`）：

```go
} else if serr == nil {
    _ = os.Remove(accountPath)     // 过期就删
}
a, err := registerWARP(ctx, client)
if err != nil { return "", fmt.Errorf("注册 WARP 账号失败…") }   // 硬失败
```

「缓存过期（14 天）+ 注册被墙」= 彻底没凭据，而那份缓存往往还能握手。现在：

- 过期**不删**，注册失败时回退使用，日志写「注册被墙或超时：改用本地旧账号继续连接」；
- 只有「既没缓存也注册不了」才报错；
- 真失效交给既有机制：连续 2 次账号相关失败 → 删缓存 → 下次重新注册。

单测 `engine/warp/account_test.go`：过期不删、有效判 fresh、缺文件、喂入 JSON 不联网。

### 2.2 `dnsGuard` 关闭 → DNS 必炸（黑名单模式）

路由三档里「黑名单」只抓规则里写 `proxy` 的网段，公网解析器不在其中；而解析器的 `/32`
主机路由以前只在 `dnsGuard=true` 时补 → 关掉防泄漏 = 下发 1.1.1.1 却不给它路由 →
查询从物理网卡出去 → 墙内被丢 → 「VPN 亮着、域名全解析不出来」。

现在**无条件**给每个解析器加 `/32`（`/128`）主机路由，日志分两句写清是否同时开了防泄漏。

### 3.2 卡顿：两次全量复制 + 每秒无意义重组

- `LOG_KEEP` 5000 → **300**；界面只显示 40 行，完整日志在文件里；
- `ArrayDeque` 环形缓冲，发布时 `toList()` **只快照一次**（旧：`logs + batch` 再一次
  `takeLast`，两次全量复制 × 8 次/秒）；
- 「分享日志」改读文件全量（`VpnLog.readAll`），不再只导出内存那一段；
- `refresh()` 按 `statusJSON` 原文去重：引擎 2 秒采样、首页秒级轮询，一半调用是同一份
  JSON，以前照样 merge 出新对象导致整页重组；
- 设置页 `collectAsState` → `collectAsStateWithLifecycle`。

### 4.2 A JNI 边界 panic

Go 的 panic 穿过 JNI 不会变成 Java 异常 → 进程直接 abort。已给 `Connect` / `Disconnect` /
`StatusJSON` / `Logs` 四个导出入口加 `recover`（转 error / 合法 JSON），连接 goroutine
单独兜（关后端 + 状态转 error + 打完整栈）。

### 5 WS 扁平键 —— Android 没有这个问题（附锁定测试）

报告推测 Android 与 Windows 1.1.34 同病。核实：URI 分支走 mihomo 自带的
`convert.ConvertsV2Ray`，而 mihomo v1.19.32 `common/convert/v.go::handleVShareLink` 已经：

```go
case "ws", "httpupgrade":
    wsOpts["path"] = query.Get("path")
    headers["Host"] = query.Get("host")
    proxy["ws-opts"] = wsOpts
```

顶层不会残留 `path`/`host`。`engine/subout/transport_test.go::TestVLESSWSFoldedByConverter`
把这条锁死（换解析器/升级 mihomo 会立刻炸）。

仍然加了防御性 `normalizeTransport`（Clash YAML 里出现扁平键时折叠；已有嵌套只补缺，
不覆盖订阅显式配置），并保证它跑在 `patchTLSHost` 之前 —— 后者只认已存在的 `ws-opts`。

---

## 四、刻意没做的

| 项 | 原因 |
|---|---|
| §3.4 `statsInterval` 改 3s / 按前后台切换 | 采样间隔同时是看门狗「连续 N 次失败才判死」的时间基准，改它等于改故障判定时长，必须单独真机验证。本轮没有设备，不动。 |
| §2.1 用出口 IP 区分「哪一层断了」 | 已经是现状（`ExitIP` 为空就不显示出口），不需要改代码。 |

---

## 五、验证记录（本轮实际跑过的）

```
go vet ./...               通过
go build ./...             通过
go test ./...              全通过
  · warp:    account_test.go + openvpn_pump_test.go + tunroute_test.go
  · subout:  transport_test.go（5 个用例，含「顶层无 path/host」）
gomobile bind              成功，自动核对 47 个 Java 方法（API 未变）
:app:assembleDebug         成功
aapt2 dump badging         versionCode=80 versionName=0.2.77 native-code=arm64-v8a
HTTP HEAD 下载            200，Content-Length 与文件一致
```

**没做**：真机端到端（无设备）。所以「WARP 能不能连上」「订阅能不能上网」「连续开关
5 次有没有残留 tun」这几条仍需你在手机上验证 —— 报告 §7 的清单可以直接照做，
新日志里新增了这些判据：

| 日志 | 含义 |
|---|---|
| `本地 WARP 账号已超过 14 天，先尝试重新注册（失败则沿用这份旧凭据）` | 缓存过期路径 |
| `注册被墙或超时（…）：改用本地旧账号继续连接` | **注册失败但仍有凭据**，能连 |
| `[dns] 下发 …（防泄漏已关闭；解析器仍走隧道：N 条主机路由）` | DNS 路由已保证 |
| `[engine] … 内部错误（已拦住）` | 发生过 panic，但进程活着 —— 有栈可直接定位 |
| `隧道内验证通过：出口 X` / `端到端复核失败（本机发包 X B，节点回包 Y B）` | 0.2.76 起的数据面判据 |

---

## 六、下载

同一 Wi-Fi，手机浏览器打开：

```
http://192.168.5.8:8765/
```

`xehn-0.2.77.apk`（88.44 MB）。手机打不开就是防火墙拦了 8765，管理员 PowerShell 跑一次：

```powershell
New-NetFirewallRule -DisplayName "xhwarp-android APK server (8765)" -Direction Inbound -Protocol TCP -LocalPort 8765 -Action Allow -Profile Any
```

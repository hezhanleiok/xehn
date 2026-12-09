# XEHN 1.1.21

> 构建时间：2026-11-16（version `1.1.21`）
> 本次是**发布前的全面审查版**：查了 CPU、内存、核心启动、卡死闪退四条线，
> 修掉 6 个问题（其中 2 个会导致闪退/数据竞争），并留下 30 分钟压测基线。
> 界面与 1.1.20 一致，未做视觉改动。

## 校验

```
XEHN.1.1.21.zip  SHA256  b6db8c1810d204a0df58dba450b6a9d576950c9059cd221a277e46d1bdf71783
xehn.exe         SHA256  404eb718384bbe36828e3478d6e6d449cb622c6ba1afe2f6a35f7c3a466c5e14
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 修掉的问题

### 1. 窗口最小化后还在画（CPU）

首页的呼吸光晕按约 7.8fps 重绘、连接按钮 60fps，**从不检查窗口是否可见**。
缩到任务栏后照画不误——对一台常驻的 VPN 客户端是白烧的 CPU。

现在 `windowHidden()` 检测最小化/隐藏，不可见时只推进动画计数不重绘。
压测里每 6 个周期最小化一次，最小化期间 CPU 采样为 **0%**。

### 2. 后台回调 panic 会让程序直接消失（闪退）

37 个 goroutine 里只有绘制路径有 `recover()`。任何一次回调 panic 都会让进程无声退出，
用户看到的是"它自己关了"。

所有 worker 的结果都经 `u.sync()` 回投 UI 线程，现在在这一层加了 `recover`：
记一条日志后继续，一个回调失败只损失一次更新，不丢连接、不闪退。

### 3. 两处数据竞争

| 位置 | 问题 |
|---|---|
| `runVPNProbe` | 后台 goroutine 裸读 `ConnMode`，用户同时改设置就是竞争 |
| `refreshSubscriptions` | 后台裸读节点表，`uniqueProxyName` 还读订阅表 |

都改成**启动前快照**，`uniqueProxyName` 重构成纯函数 `uniqueProxyNameIn`。

### 4. 刷新订阅时删除订阅，节点会"复活"

刷新在后台跑，期间删掉某订阅，刷新完成会用**删除前的快照**重建整张节点表，
被删订阅的节点原样回来。现在写回前按当前订阅表过滤；单订阅刷新同样先确认订阅还在。

### 5. `xehn.log` 会无限长大（磁盘）

日志以 append 打开，**被子进程 mihomo 继承**，核心的每条连接日志都写进去。
长期使用可积累到数百 MB。现在启动时超过 8MB 只保留最后 2MB（按行边界截断）。

### 6. 退出时漏放 glow sprite 的 GDI 资源

`freeGlowSprites()` 实现了但退出链没调用。已补上（进程退出 OS 会回收，属一致性修复）。

## 确认没问题的项

| 检查项 | 结论 |
|---|---|
| ticker 释放 | 6 个全部 `defer Stop()` |
| goroutine 退出 | 46 个启动点无"循环无退出"；阻塞 IO 随 ctx/EOF 结束 |
| 增长上限 | 延迟/速率样本 120、日志 20000、节点 512、订阅 64、glow sprite 8（超限全量释放） |
| 忙等 | 7 处疑似逐个确认，均为阻塞 IO 或单次 CAS |
| 句柄配对 | HTTP body / 文件句柄全部关闭（扫描 0 命中） |
| 强制退出 | GUI 运行时无 `os.Exit` |
| 订阅解析 | 16 类畸形输入全部不 panic；超 4MB 拒绝 |
| **核心能否加载** | 300 节点配置经内置 mihomo `-t` **通过**；同时验证核心确实拒绝重名（证明改名逻辑必需） |
| 核心启动链 | 端口占用自动换端口、防幽灵核心、换端口后系统代理同步、崩溃码上报 |

## 压测（30 分钟，265 节点真实数据）

每 15 秒采样，期间交替切换首页/模式/关于、每 6 个周期最小化并恢复一次。

（详细曲线见 `release/baseline-1.1.21.md`）

| 指标 | 结果 |
|---|---|
| GDI | 全程稳定，无增长 |
| USER | 稳定 |
| WorkingSet | 启动预热后进入平台期 |
| Handles | 预热后稳定 |
| CPU | 空闲 0–0.5%，翻页/切页瞬间峰值约 3% |

## 新增回归测试（8 个）

- `TestCoreChatterIsBounded` / `TestTrimKeepsClientLinesWhenCoreFloodsAlone` — 日志面板上限
- `TestTrimLogFileShrinksOversizedLog` / `TestTrimLogFileLeavesSmallLogsAlone` — 日志文件截断
- `TestParseSubscriptionSurvivesGarbage` / `TestParseSubscriptionRejectsOversizedInput` — 订阅解析健壮性
- `TestRenderedSubscriptionConfigLoads` — 300 节点配置能被核心加载
- `TestRenderedConfigRejectsDuplicateNames` — 钉住"核心拒绝重名"这一事实

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.20 相同。
- 未改数据格式、设置项或界面；配置可直接沿用。
- 1.1.16 ~ 1.1.20 的包保持原样未动。

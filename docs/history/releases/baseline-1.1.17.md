# 当前版本基线（1.1.17，第 15 轮修改前）

> 建立时间：2026-11-16
> 目的：在动「订阅管理（名字/分组/编辑/删除/切换）」和「延迟测试动画」之前，
> 用可复现的方式固定当前版本的行为与资源占用，改完用同一基准复测。
> 旧的 `baseline-probe-1.1.4.md` 只是 1.1.4 时代的测速探针基线，已过期，不作为本轮基准。

## 版本与构建

| 项 | 值 |
|---|---|
| 线上发布版本 | 1.1.17（`release/XEHN.1.1.17.zip`） |
| 发布 zip SHA-256 | `5eb1dafba4d56785b25a71f65b1da8cd40727ba9eb5206bc001a99096ff35beb` |
| 基线二进制 | `.uitest/xehn-baseline.exe`（当前 main 树构建，23,156,224 字节） |
| 基线 exe SHA-256 | `1fc2c0dd84cc41f2034599dcc781fbe89ac331d72eec4a1daa3025e52b4c13f8` |
| ldflags | `-s -w -H windowsgui -X main.version=1.1.17 -X main.windowsGUIBuild=1 -X main.buildStamp=baseline-soak` |
| 构建环境 | GOOS=windows GOARCH=amd64 CGO_ENABLED=0；GOMODCACHE/GOCACHE/GOPATH 指向 `.gomod/.gocache/.gopath`；GOPROXY=goproxy.cn |

## 资源占用基线（GDI soak，首页呼吸光晕重绘路径）

复现：`.uitest/soak117.ps1` —— 隔离 home（`WARP_CLIENT_HOME`/`XEHN_APP_HOME` 指向
`.uitest/soak117home`），订阅模式、不自动连接，启动基线 exe 后用
`user32!GetGuiResources` 轮询 GDI/USER 句柄 + WorkingSet + HandleCount，
t=6s 起每 15s 采样一次，共 12 次（约 3 分钟），结束只停 soak 进程。

| t | GDI | USER | Handles | WS |
|---|---|---|---|---|
| 6s | 83 | 56 | 450 | 81.4MB |
| 21s | 79 | 56 | 452 | 82.2MB |
| 36s | 76 | 43 | 495 | 84.2MB |
| 66s | 76 | 45 | 508 | 84.6MB |
| 96s | 76 | 44 | 509 | 85.0MB |
| 126s | 79 | 44 | 510 | 85.1MB |
| 156s | 76 | 44 | 511 | 85.1MB |
| 186s | 76 | 44 | 514 | 85.1MB |

**判读：GDI 句柄稳定在 76（起始 83 后回落），USER ~44，WorkingSet 85MB 平台期，
Handles 514 平台期，全程零增长。** 首页呼吸光晕是 ~7.5fps 的最高频重绘路径，
正是 1.16 每秒泄漏 ~3.3 个 GDI 对象的那条路径——1.17 已平。

## 1.16「运行久了卡死 + logo 消失」结论（任务 #67）

**1.17 不存在该问题，无需修复。**

- 根因（1.16）：每帧背景 brush 直接传 `FillRectanglePixels` 未 `Dispose`
  （≈3.3 GDI 对象/秒泄漏）；`penW` 粗笔保留 brush 存活（每道粗描边一个 GDI 句柄）。
  两处已在 #63 修复。
- logo 消失假说：GDI 耗尽 → `NewBitmapFromImage` 失败 → nil → shield 矢量回退 →
  若再失败则空白。1.17 GDI 平稳，该 cascade 不成立。
- 证据：(1) 逐帧 GDI 路径全量代码审查（brush/pen/font/glow/logo/wallpaper/icon/text）
  均 create+dispose 平衡；(2) 上面的 3 分钟真机 soak 零增长。

## 本轮（第 15 轮）要改的范围

1. **订阅管理**（#68）：导入 Clash 订阅时输入框除地址外还要填「订阅名字」；
   订阅支持「分组」；可导入 / 编辑订阅信息 / 删除订阅 / 在不同订阅间切换。
2. **延迟测试动画**（#69）：节点初始「未检测」→ 点延迟测试变「测试中」（带动画）
   → 显示延迟值（或「超时」）。
3. 回归 + 打包新版本 **1.1.18**（#70，版本连续性；不动已发布的 1.1.16/1.1.17）。

**状态：三项均已完成，1.1.18 已打包（见下「改后复测」）。**

## 改后复测（1.1.18）

复现：`.uitest/soak118.ps1` —— 同一隔离手法，改用发布二进制
`warp-client/dist/XEHN/xehn.exe`，订阅数据换成三份订阅（含分组）以覆盖新增的选择器/
弹窗代码路径，首页空闲重绘路径保持运行 3 分钟。

| t | GDI | USER | Handles | WS |
|---|---|---|---|---|
| 8s | 82 | 44 | 574 | 44.0MB |
| 23s | 77 | 43 | 574 | 44.9MB |
| 38s | 77 | 45 | 584 | 45.2MB |
| 53s | 80 | 44 | 584 | 45.6MB |
| 68s | 77 | 44 | 584 | 45.6MB |
| 83s | 81 | 44 | 584 | 45.7MB |
| 98s | 80 | 44 | 584 | 45.6MB |
| 113s | 80 | 44 | 584 | 45.7MB |
| 128s | 77 | 44 | 585 | 45.6MB |
| 143s | 77 | 43 | 579 | 46.2MB |
| 158s | 80 | 43 | 580 | 45.7MB |
| 173s | 77 | 43 | 580 | 45.9MB |
| 188s | 77 | 43 | 581 | 45.8MB |

**判读：GDI 77–82（与改前 76–83 同一区间，零趋势）、USER 43–45、Handles 574–585、
WorkingSet 44–46MB 平台期。新增的订阅选择器与弹窗绘制没有引入 GDI 或内存增长。**

1.1.18 产物：

| 项 | 值 |
|---|---|
| 发布 zip | `release/XEHN.1.1.18.zip`（45,605,983 字节） |
| zip SHA-256 | `86573e4ea73944c3c6e35e5a3078eb85144d630975ce925e05bde071f36f1b7e` |
| xehn.exe SHA-256 | `fda9a58ee2be1452cc761a3feb44af7d403c5c77b645d7f520309d274ec46325` |
| core/mihomo.exe | 哈希未变（1cde41cf…） |
| core/psiphon.exe | 哈希未变（3784500a…） |

## 已知行为（改前快照，供回归对照）

- 订阅数据模型：`clientSettings.Subscriptions []string`（仅 URL，无名字/分组）；
  `CustomProxies []ProxySpec`（扁平节点表，无来源链接）；`ActiveProxy`（选中前置节点）；
  `SubAutoSelect`。`ProxySpec` 无 SubID。
- 导入入口 `importSubscriptionURL` 只弹单字段 `promptText`（仅地址）。
- 节点页延迟列 `modeLatency`：未测显示「—」，超时显示「超时」，无「测试中」动画态。
- 延迟测试 `testSubscriptionDelays`：临时 mihomo 核心 + 组 PROBE delay API，
  失败回退逐节点（16 worker）；`subDelayBusy` 原子量保证单测。
- 连接管线只用 `ActiveProxy`，与订阅「视图过滤」无关（本轮新增 ActiveSub 仅为视图过滤）。
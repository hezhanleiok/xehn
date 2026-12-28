# xehnext — XEHN Rust 外壳（Phase 2–5b/6a）

Go 版客户端（`D:\work\xhwarp\warp-client`，v1.1.81）的 Rust 重写工程，当前完成 Phase 2「最小可运行外壳」、Phase 3「进程托管与统一出站层」、Phase 4 的订阅解析 / mihomo 配置生成（Go 金样逐字节一致）/ geo 校验 / 引擎接入，Phase 5a（系统代理 + watchdog 强杀还原 + 开机自启），Phase 5b/6a（设置持久化 + UI 状态绑定 + 引擎按设置重建 + TUN 未提权门禁 + 健康守护自愈），Phase 6b（节点页订阅列表接入真实订阅数据），Phase 6c（首页订阅胶囊/节点弹窗接入真实数据、节点固定点击、日志搜索/复制/导出/清空），以及 Phase 6d（订阅源管理/导入/刷新、编辑行输入对话框、字号三档即时生效、真实延迟测速与排序、日志滚动条）与 Phase 7 首批（WARP 模式配置生成 + `warp` 出口驱动）。

## 硬约束：外观与布局必须与旧客户端/效果图一致

Rust 版所有界面（窗口、页面、弹窗、菜单）的配色、字号、圆角、间距与布局，**一律以 Go 版源码与 `D:\work\.shots` 效果图为准**，不得自行发明主题或改动设计语言。唯一事实来源：

| 内容 | 来源 |
|---|---|
| 浅色/深色全部颜色 token（含 VPN 节点等级色） | `gui_theme_windows.go`（`paletteLight` / `paletteDark`、`vpnClassColor`） |
| 圆角（卡片 10.5 / 面板 15 / 控件 7 / 导航 10） | `gui_theme_windows.go` 常量 |
| 字号阶梯（效果图尺度 = Go point 阶梯 × 0.5625） | `theme.slint` + `gui_native_windows.go` `defaultFontSpecs` |
| 侧栏 208px、导航行 56 高 7 距、页头 52 高 | `gui_shell_windows.go` |
| 无边框窗口、34px 自绘标题栏、默认 960×600 / 最小 840×540 | `gui_chrome_windows.go` |
| 首页布局（主卡 / 信息条 / 地图卡、圆环按键、协议胶囊、协议弹窗） | `gui_page_home_windows.go` `homeLayout()`、`paintProtoPopup` |
| 圆环/对勾/电源符号比例 | 按 `D:\work\.shots\home-light.png`、`vpn-idle-dark.png` 实测标定 |
| 节点页（表头列宽、筛选、排序、模式弹窗、固定列） | `gui_page_nodes_windows.go` |
| 出口地区弹窗（VPN Gate 选择器） | `gui_page_home_windows.go` `paintVPNRegionPopup` 等 |
| 设置页分组、行高 50、条件行 | `gui_page_settings_windows.go` `settingsGroups()` |
| 日志页空态与禁用按钮态 | `gui_page_logs_windows.go` |
| 关于页结构与文案 | `gui_page_about_windows.go` |
| 图标形状（home/nodes/logs/settings/info/shield/pin/chevron/copy/refresh…） | `gui_draw_windows.go` `natUI.icon` |
| 托盘菜单（显示主窗口 / 退出）与关闭隐藏到托盘 | `gui_tray_windows.go` |

### 与效果图对齐时发现的三条渲染事实

- **字号**：效果图文字是 Go point 阶梯的 0.5625 倍（0.75²：mock px → 1080 grid → points），`theme.slint` 的 `f-*` token 直接按效果图尺度给出。
- **图标线宽**：Go 的加权笔在 200% DPI 下落到约 1 个逻辑像素，因此 `Icon` 组件把调用方传入的 Go 数值（1.4–2.2）乘 `0.58` 再作为 `stroke-width`。
- **Slint 布局坑**：`HorizontalLayout` 里的 `Rectangle` 子项保持自身高度并**顶对齐**，图标不会自动垂直居中 —— 所以带图标横排都要把布局高度折叠到图标高度，并用 `y=(parent.height-h)/2` 包一层。
- **Slint 软件渲染器不画描边 Path 弧**：连接中的旋转弧由 Rust 每 33 ms 生成填充扇形多边形（`spin_arc_path`）。

## 工程结构

```
xehnext/
├── Cargo.toml            workspace（app / core / ipc / sys / ui）
├── .cargo/config.toml    rust-lld 链接器 + w64devkit 环境
├── assets/               xehn-64.png / xehn-256.png / xehn.ico（由 logo.png 生成）
├── tools/shot.ps1        截图脚本（PrintWindow + 诊断环境变量，输出 PNG）
├── tools/go-golden/      Go 金样生成器（临时拷入 warp-client 后 `go test -run TestDumpPhase4SubGolden .`）
└── crates/
    ├── core/   应用身份与路径 + Phase 3 引擎层：
    │           engine.rs（Engine/EngineConfig：direct/warp/psiphon/mihomo 四出口装配）、
    │           sidecar.rs（Sidecar 监督者：就绪探测 Http/Tcp/Immediate、停止超时、
    │           tick 崩溃检测 + 滑动窗口内 N 次重启后放弃）、
    │           outbound.rs（OutboundManager：枚举/健康检查/事务式切换/重试/回滚/幂等/断开）、
    │           drivers.rs（DirectExit、MihomoExit、Warp/Psiphon 占位及原因）、
    │           mihomo.rs（最小直连配置渲染 + 原子写，Phase 4 扩全量生成器）、
    │           helper.rs（HelperRpc：Helper 侧车 + 命名管道握手 + RPC 调用）、
    │           http.rs（无依赖 HTTP 状态探测：直连/经 HTTP 代理/控制口）、
    │           paths.rs（core 目录/work 目录解析）；
    │           sub.rs（Phase 4a：订阅/分享链接解析，Go subscribe.go 的逐函数移植：
    │           ProxySpec 白名单/拒绝表/类型强制、名称清洗与去重、国旗/CC 识别、
    │           ss/ssr/vmess/vless/trojan/hysteria2/tuic/wireguard/socks5/http(s) 解析、
    │           Clash YAML proxies 列表、base64/纯文本 URI 列表、SSRF 安全的订阅拉取）；
    │           config.rs（Phase 4b：mihomo 订阅模式配置生成，Go renderSubscriptionConfig +
    │           writeDNSAndTun/routeRules/writeLanBlock/dnsGuardDoHBlockRules/dnsServerRules/
    │           foreignDoHList/dnsBootstrapList/subYAMLValue/go_quote 的逐函数移植）；
    │           geo.rs（Phase 4b：geo 文件大小门槛 + `mihomo -t` 解析校验）；
    │           host.rs（Phase 5a：系统代理快照文件持久化 / 还原 / 启动恢复）；
    │           settings.rs（Phase 5b/6a：settings.json 持久化 + RenderOptions 映射）；
    │           health.rs（Phase 5b：HealthGuard 定时探测/连续失败阈值状态机）
    ├── ipc/    命名管道 IPC：u32 LE 长度前缀 + JSON 帧；Hello/Welcome token 握手
    │           （token 走 XEHN_RPC_TOKEN 环境变量，不上命令行）；JSON-RPC 2.0
    │           （PipeClient::invoke/notify、serve、RpcRequest/RpcResponse/RpcError）
    ├── sys/    单实例互斥体、窗口激活、AppUserModelID、内存统计、本地时间；
    │           proxy.rs（系统代理：WinINet 逐连接 API → 注册表 → reg.exe 三路降级
    │           + 逐次回读校验、ProxySnapshot 快照与还原、AutoConfigURL/AutoDetect 保留、
    │           残留本端口的快照清洗）、autostart.rs（HKCU Run 开机自启）、
    │           clipboard.rs（Win32 CF_UNICODETEXT 读写，日志复制用）；
    │           proc.rs（Job 对象 KILL_ON_JOB_CLOSE、spawn_hidden：
    │           CREATE_NO_WINDOW + 日志重定向 + 入 Job、进程快照/按名清理/kill/存活、
    │           端口占用等待与探测）
    ├── ui/     Slint 界面：ui/theme.slint（token）、widgets.slint（Icon/Flag/Toggle/
    │           NavRow/CapButton/HeadButton/Chip）、choicepopup.slint（下拉选项弹窗）、
    │           app.slint（MainWindow/Tray）、home.slint、nodes.slint、logs.slint、
    │           settings.slint、about.slint、vpnpicker.slint；
    │           src/map.rs（点阵地图+国旗，Rust 渲染）、src/theme.rs（双主题）
    └── app/    xehn.exe 入口、资源（图标/清单/版本信息）、日志落盘、状态与定时器
```

### Phase 2 已实现的界面内容

- 外壳：无边框自绘标题栏（最小化/最大化/关闭）、208px 侧栏（logo、5 项导航、底部版本）、点阵世界地图（Rust 渲染、缩放 1.8/2.6/3.6、世界视图、地图/列表切换、定位标记与标签胶囊）、托盘图标与菜单、单实例。
- 首页：hero 卡（状态词、计时/副标题、圆环按键 已连接对勾 / 空闲电源符号 / 连接中旋转弧 / **失败态红色电源符号 + 「重试」按钮**、圆环**光晕**、协议胶囊）、信息条（出口/本机 IP、国旗+国家、延迟）、地图卡工具条；**协议下拉弹窗**（6 种协议 + 状态点，点击行切换并关闭）；**订阅模式**：胶囊显示当前前置节点（国旗/闪电块 + 名称 + 延迟）、点击弹出**节点选择弹窗**（自动选择行 + 按延迟排序的节点行 + 「管理节点与分组 → 模式页」页脚，跳转节点页订阅模式）。
- 节点页：页头标题 + 模式切换胶囊（WARP/订阅）+ 下拉弹窗（点击行切换模式）、工具条（搜索框、测速、排序、刷新、订阅模式 `+` 按钮与**订阅源胶囊 + 刷新按钮**）、表头、筛选胶囊（订阅模式先显示 全部/亚洲/欧洲/美洲/大洋洲 地区筛选，再是 可用/固定）、WARP 行或**订阅行**（国旗、名称+使用中、地区、服务器、延迟条/超时、协议标签、固定列，点击选中）、页脚统计（随当前订阅源变化）、**`+` 添加菜单弹窗**（6 项）、**订阅管理弹窗**（全部订阅 + 订阅源行 + 导入订阅页脚，可切换当前订阅源）。
- 日志页：页头三项动作（无日志时禁用为 faint 态）、等级胶囊（可点击切换过滤）、关键字框、空态（`暂无日志` / `没有匹配的日志行`）、**日志行**（时间 / 等级标签 pill：INFO inset·dim、WARN warnSoft·warn、ERROR badSoft·bad + 等宽消息）、页脚计数与日志路径。
- 设置页：5 组卡片 + 吸附滚动条；**条件行**跟随开关变化（局域网共享 → 共享认证用户名/密码；Psiphon/OpenVPN 出口 → 对应「出口地区」下拉）；IP 协议在叠加出口开启时显示禁用原因；**7 个下拉弹窗**（界面主题/界面语言/界面字号/IP 协议/分流规则/端点选择/赛风出口地区，选择后更新行值与联动状态：分流规则提示与直连/代理域名的可用性、端点选择提示）。
- 关于页：品牌 hero 卡（版本/许可证徽章、检查更新）、更新与更多分组、许可声明。
- 所有弹窗点击外部关闭；切换页面自动收起弹窗。
- **出口地区弹窗（`VpnPicker`）**：头部（出口地区 / 延迟测试 / 刷新节点）、延迟测试进度行与进度条、单行刷新日志、自动选择行、国家行（国旗/折叠箭头/选中 ✓/响应数/最低延迟）、展开后的国家作用域自动选择行与中继行（圆点、节点名按等级着色、TCP/UDP 胶囊、延迟、速度、选中态）。在窗口顶层绘制，位置按 Go `popupPlace` / `popupClampX` 贴合触发控件（设置页的 OpenVPN 出口地区行）；演示环境变量可按效果图锚点 (8,40) 摆放。

### 尚未实现（Phase 3+ 或后续 UI 迭代）

- 真实引擎：连接/断开、测速/延迟测试、节点池/订阅拉取、退出清理 —— 目前为 `XEHN_DEMO` 演示状态（连接中/失败态可演示）。
- 编辑类行的输入对话框（混合端口/直连域名/代理域名/默认节点；Go 用原生 Win32 输入框，非自绘界面）与订阅导入流程（订阅地址/单个节点/剪贴板/配置文件/二维码/导入订阅）。
- 日志页「复制 / 导出 / 清空」与搜索框输入、日志滚动条拖拽。
- 节点行固定（pin）点击切换、排序切换的列表重排、测速按钮实际执行。
- 取消连接（winding 警告色弧）；点击节点页/首页弹窗外部关闭已做，VpnPicker 在首页演示锚点时无外部关闭（实际入口在设置页，由设置页遮罩关闭）。

## Phase 3 已实现：进程托管与统一出站层

### 架构

- **引擎线程**（`crates/app`）：`Engine` 独占在后台线程，UI 线程经通道发送 `Connect/Disconnect/Shutdown`；状态（`Stopped/Connecting/Connected/Failed`）放在 `Arc<Mutex<…>>`，UI 200 ms 定时器同步到 `session_state`、运行时长与日志页。已连接时每 250 ms `manager.tick()` 让监督者发现崩溃并自动重启。
- **默认模式**：未设置 `XEHN_DEMO*` 时进入真实引擎模式（`XEHN_ENGINE=0` 可强制关闭，便于纯演示）；点击首页圆环按键即连接（当前出口 = `mihomo` 直连配置，总是经过统一出站层的 `switch_to`；WARP/Psiphon 驱动在枚举中返回明确原因，待 Phase 5/7 接入）。
- **日志**：`FileLogger` 同时写入内存日志环（2000 行，`LOG_SEQ` 递增），日志页在引擎模式下显示真实日志（可按 INFO/WARN/ERROR 过滤）；`XEHN_DEMO_LOGS=1` 仍使用 8 条演示日志。
- **隐藏子命令** `xehn rpc-helper --pipe <name>`：读取 `XEHN_RPC_TOKEN`，连回 shell 的命名管道完成 Hello/Welcome 握手，提供 JSON-RPC `ping` / `status`（回显 PID、uptime、注入的 `GOGC`/`GOMEMLIMIT`）/ `shutdown`。用于端到端验证 IPC 与监督者；Phase 7 的 WARP 助手可复用同一传输。

### 关键行为

| 机制 | 行为 |
|---|---|
| 孤儿进程防护 | 每个 sidecar 进入独立 Job 对象（`KILL_ON_JOB_CLOSE`）+ `CREATE_NO_WINDOW`；shell 正常退出、被杀或崩溃（panic=abort）时内核一并终止 |
| 启动 | 先等该内核端口空闲（bind 探测，3 s），再 spawn；轮询就绪（mihomo：`GET http://127.0.0.1:<api>/version` 2xx/3xx）直到 `start_timeout`（15 s）；启动期子进程退出立即报错 |
| 停止 | 终止 Job → 等 `stop_timeout`（5 s）→ 兜底 `kill`+`wait`；`stop()` 幂等 |
| 崩溃恢复 | `tick()` 发现子进程消失 → 记入滑动窗口（60 s 内最多 3 次重启）→ 自动 `start()`；超过上限进入 `Failed` 并给出原因；重启成功时 mihomo 重新写配置、重新探测就绪 |
| 出口切换 | 可用性门禁 → 幂等快路径（已是目标且健康 → `Unchanged`，0 次尝试）→ 每轮尝试 `start`（若未运行）+ 数据面健康探测（经混合端口 HTTP 代理 GET 探针；直连则直连）→ 目标健康后才停旧出口 → 切换成功记历史；全部失败则回滚（旧出口仍在运行则复检，否则重启），回滚也失败则 `active=None` 并明确报错 |
| 环境注入 | mihomo：`SKIP_SYSTEM_IPV6_CHECK=1`、`GOGC`（`XEHN_GOGC`）、`GOMEMLIMIT`（`XEHN_GOMEMLIMIT`，默认 `96MiB`）；helper：`XEHN_RPC_TOKEN` 等 |
| 核心目录 | `XEHN_CORE_DIR` → `exe目录/core` → `%LOCALAPPDATA%\XEHN\core` → 开发机回退 `D:\work\xhwarp\warp-client\core`；工作目录 `XEHN_WORK_DIR` 或 `%LOCALAPPDATA%\XEHN\core`（写 `config.yaml`/`mihomo.log`） |

### 测试（`cargo test --workspace -- --test-threads=1`）

- `crates/core` 单元测试 6 项：幂等切换、重试后成功、失败回滚到旧出口、不可用出口不扰动当前出口、10 次切换后仅当前出口在运行、直连配置字段。
- `crates/sys` 单元测试 1 项：隐藏 spawn + 存活检测 + kill。
- `crates/app/tests/phase3.rs` 集成测试 9 项（真实子进程/真实 mihomo/本地 HTTP 桩）：
  1. IPC 握手 + JSON-RPC（ping/status/未知方法 -32601/shutdown）与注入的 `GOGC=50`、`GOMEMLIMIT=48MiB` 回显；
  2. 错误 token 被拒（`PermissionDenied`，helper 非零退出）；
  3. `HelperRpc` 封装往返 + 关闭后进程退出；
  4. **mihomo 20 次启停**：每轮 pid 死亡、7890/9090 端口释放，结束时无新增 mihomo 进程；
  5. 崩溃检测 → 重试 1/2 → 超过上限 `GaveUp` + `Failed`；
  6. `drop(Sidecar)` 通过 Job 终止子进程；
  7. **出口切换 10 次**（direct ↔ mihomo）：每轮仅目标在运行，direct 轮无残留 mihomo 且端口空闲，幂等切换 0 次尝试，disconnect 后全部清理；
  8. 直接驱动 mihomo 出口：启动、经代理健康检查、幂等切换、断开；
  9. 外部杀死 mihomo 后 `tick` 自动重启（新 pid、健康恢复），断开后端口释放。

### Phase 3 验收结果（release，2026-12-16）

| 项 | 目标 | 实测 | 结论 |
|---|---|---|---|
| 连续启停 20 次无残留进程/端口 | 通过 | 集成测试 20 轮 mihomo 启停全部通过；端到端退出后无 mihomo、7890/9090 不接受连接 | 通过 |
| 外壳内存增量 ≤ 20 MB | ≤ 20 MB | 引擎模式空闲 31.9 MB（私有 14.5 MB，与 Phase 2 持平）；连接 mihomo 后 32.9 MB（私有 15.0 MB，+1.0 MB）；mihomo 内核另计 30.8 MB WS / 62.8 MB 私有（GOMEMLIMIT 生效） | 通过 |
| 空闲 CPU < 1% | < 1% | 空闲 4 s 采样 0.00%（单核）；连接态 0.39% 单核（0.05% / 8 核），mihomo 0.00% | 通过 |
| 断网/杀 sidecar 自动恢复或明确报错 | 通过 | 杀 mihomo 后自动重启并恢复健康（集成测试）；数据面探测失败按重试预算回滚并报明确错误（单元/集成测试） | 通过 |
| 出口切换 10 次无泄漏、无卡死 | 通过 | 集成测试 10 轮 direct↔mihomo 全部通过，连接耗时约 0.5–1.1 s/轮 | 通过 |
| IPC 握手 + JSON-RPC + 环境变量注入 | 通过 | 集成测试 + 端到端 | 通过 |

### 尚未接入（后续阶段）

- `warp`（Phase 7：把 `warp-poc` 的 gotatun / AmneziaWG / quinn+h3 产品化）、`psiphon`（需 `psiphon.exe` 配置生成与 SOCKS 出口）两个驱动目前为占位，`enumerate()`/`switch_to()` 返回明确原因。
- 设置页端口/分流等仍为演示值，尚未驱动引擎配置（Phase 4）；系统代理/TUN/DNS 与开机自启等（Phase 5）；前端继续使用演示节点列表（Phase 4/6 接入真实模型）。

## Phase 4 进展：订阅与配置

### 已完成 — 订阅/分享链接解析（`crates/core/src/sub.rs`）

- 逐函数移植 Go `subscribe.go`：
  - `ProxySpec { name, kind, fields, delay_ms, delay_err, cc, sub_id }`；字段白名单/拒绝表（拒绝 `dialer-proxy`/`interface-name`/`routing-mark` 等）、`normKey`/`canonicalKey`（`alterId`）、`coerceVal`（int/bool/list/intList 强制与 Go `ParseBool` 语义）。
  - `sanitize_name` / `strip_flag_emoji` / `country_from_name`（国旗 emoji → 前缀 ISO 码 → 国家词表，含 `nameCountryCodes` 白名单）/ `safe_proxy_name`（48 字符上限、保留名避让、`-N` 去重）。
  - 分享链接：SIP002 与旧式 `ss://`、`ssr://`（obfsparam/protoparam/remarks）、`vmess://`（base64 JSON 与 `uuid@host` 形式）、`vless://`/`trojan://`/`hysteria2|hy2://`/`tuic://`/`wireguard://`/`socks5://`/`http(s)://`；`copyQuery` 别名（`type→network`、`fp→client-fingerprint`、`security→tls`、`sni/peer→servername+sni` 等）与 `normalize_transport`（ws→`ws-opts.path/headers.Host`、grpc→`grpc-opts`、h2/http→`h2-opts`）。
  - 自动识别输入形态：单个 http(s) URL（→ 拉取再递归，深度 ≤ 3）、Clash YAML（`proxies:` 列表，仅取白名单字段，值保留原类型）、base64 URI 列表、纯文本 URI 行。
  - `fetch_subscription`：仅 http/https、逐跳 SSRF 校验（拒绝回环/私网/链路本地/未指定/多播，含重定向每跳）、跳转 ≤ 6、2 MiB 上限、单次超时 + 总预算内最多 3 次重试、`ureq` + rustls。
- **验收（同一输入下节点列表与 Go 版完全一致）**：`crates/core/tests/golden/sub_parse.json` 由 Go 客户端原函数生成（25 个用例：Clash YAML、base64 列表、纯文本列表、20+ 种分享链接、错误输入、SSRF 阻止 URL）；`crates/core/tests/sub_golden.rs` 逐字段比对 `{source, proxies[{name,type,fields,cc}]}` —— 25/25 通过；另有 SSRF 拒绝用例 6 个全部通过。
- 金样重生成：把 `tools/go-golden/zz_phase4_golden_test.go` 拷入 `warp-client/`，运行 `go test -run TestDumpPhase4SubGolden -count=1 .`，删掉临时文件即可。

### 已完成 — mihomo 配置生成（golden）+ geo 校验 + 引擎接入

- `crates/core/src/config.rs`：`render_subscription_config(RenderOptions)` 逐函数移植 Go `renderSubscriptionConfig` 与共享块：
  - 头部（`# generated by xehn (subscription mode)`、mixed-port / socks-port（Psiphon）/ find-process-mode / `writeLanBlock`（allow-lan / bind-address `"*"` / authentication）/ mode / log-level / ipv6 / external-controller / tcp-concurrent / unified-delay）；
  - `writeDNSAndTun`：dns enable/ipv6、bypass 分流（`nameserver-policy` geosite:cn / geolocation-!cn）、`respect-rules`、`default-nameserver`（bootstrap 仅纯 IP）、`proxy-server-nameserver`（强制含境内解析器否则回退内置双 DoH）、`nameserver`、TUN（stack/mtu/auto-route/auto-detect-interface/inet4+inet6 地址/device/dns-hijack/sniffer）、TUN 下 `dnsGuardDoHBlockRules`（浏览器 DoH 升级阻断 REJECT）；
  - `routeRules`：global / bypass / blacklist / custom / direct 五种预设、QUIC `REJECT-DROP` 规则（含/不含 CN 例外）、`dnsServerRules`（解析器自身地址钉到出口）、私网直连规则、代理/直连域名、bypass 的 GEOSITE/CN DNS 域名/GEOIP 规则（GEOIP 受 geoIPTrusted 门控）；
  - `foreignDoHList`（非境内解析器升级为 DoH 并加 `#SUB-EXIT` 出口组后缀 + 冗余公共 DoH 回退）、`domesticDNSList`、`dnsBootstrapList`、`dnsEgressGroup`、`routingFallback`；
  - proxy-groups（SUB-BASE / SUB-EXIT）、Psiphon socks 出口（`IN-PORT` + `PROCESS-NAME,psiphon.exe,SUB-BASE` 规则）、`writeProxySpecs` + `sub_yaml_value` + Go `%q` 兼容转义。
- `crates/core/src/geo.rs`：`geo_data_ready(dir)`（geosite.dat + geoip.metadb 各 ≥512 KiB，或旧版 geoip.dat）；`geo_data_valid(dir, mihomo)` 用内置 mihomo `-t -d dir -f probe` 校验 GEOSITE cn / geolocation-!cn / GEOIP CN 加载。
- `Engine::new`：启动时做 geo 大小 + 解析校验（失败仅关闭 GEOIP 规则并告警，同 Go `validateGeoOnStart`）；`XEHN_SUB_FILE` 指定订阅文件时自动解析（`parse_subscription`）→ `render_subscription_config`（`XEHN_PROXY_MODE`，默认 `global`；`XEHN_ACTIVE_PROXY` 指定活动节点）→ 写入 mihomo 配置；配置生成失败时 `connect()` 返回明确错误而不启动内核。
- **验收（配置关键字段 diff 为空 / golden test）**：
  - `crates/core/tests/golden/config_subscription.json` 由 Go 原函数生成（20 个用例矩阵：global/bypass/blacklist/custom/direct、TUN 开/关、geo 开/关、geoip 不可信、v4/v6/both、Psiphon、LAN 共享+认证、无 UDP 代理/WS 代理、无 DNS、自定义 DNS 等）；`crates/core/tests/config_golden.rs` **逐字节比对 20/20 通过**；
  - 真实 geo 文件 + mihomo 的 `geo_data_valid` 校验通过；
  - `crates/app/tests/phase4.rs`：订阅 YAML 文件（本地 http 代理节点）→ 解析 → 生成订阅模式配置 → mihomo 启动 / 健康探测 / 停止，并校验落盘 `config.yaml` 内容（SUB-BASE/SUB-EXIT/MATCH 等）；非法订阅返回「配置生成失败」且不启动内核 —— 通过。

## Phase 5 进展：系统代理 / 托盘 / 开机自启（5a 已完成，TUN/DNS 待做）

### 已完成（Phase 5a）

- **系统代理**（`crates/sys/src/proxy.rs`）：
  - 读写 `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`：`ProxyServer` / `ProxyOverride` / `ProxyEnable` / `AutoConfigURL` / `AutoDetect`，打开键带 5 次递增退避重试（对抗 WinINET 刷新风暴/安全软件的瞬时拒绝访问）。
  - 写路径三路降级：WinINet `INTERNET_OPTION_PER_CONN_OPTION`（wininet.dll 动态解析 `InternetSetOptionW`，MinGW 交叉 sysroot 不保证有 `libwininet.a`）→ 直接注册表写（Enable 最后写）→ 隐藏 `reg.exe`；每一路都必须**回读校验**通过才算成功，否则报三路失败明细；写后调用 `INTERNET_OPTION_SETTINGS_CHANGED` + `INTERNET_OPTION_REFRESH` 通知 shell。
  - `set_system_proxy(port)`：保留 `<local>` 绕过与既有 Override；若当前值已指向本机端口（上次崩溃残留）则捕获「干净无代理」基线而不是把死端口当归还值；`unset_system_proxy(snap)` 原样还原五个值；`clear_system_proxy()` 兜底；`system_proxy_enabled_at(port)` 判定。
- **强杀还原（watchdog）**：
  - `crates/core/src/host.rs`：快照文件 `%LOCALAPPDATA%\XEHN\proxy-snapshot.json`（`XEHN_PROXY_SNAPSHOT` 可覆盖）；`save/load/clear/restore_proxy_from_snapshot`（幂等；快照损坏时直接 ClearSystemProxy 再删文件）。
  - app 隐藏子命令 `xehn watchdog --client-pid <pid>`：以 `CREATE_NO_WINDOW | DETACHED_PROCESS` 脱离 Job 启动，`WaitForSingleObject(INFINITE)` 等客户端进程（零轮询）；客户端死亡后若有快照文件即还原系统代理并删除文件；客户端正常断开时快照已先删，watchdog 醒来为空操作。
  - 引擎线程：连接成功（隧道已过数据面健康探测）后才设置系统代理并落盘快照、首次启用时代拉起 watchdog；设置失败则断开内核并进入 `Failed`（错误信息「系统代理设置失败」）；断开 / 退出时先还原代理再停内核；应用启动（拿到单实例锁且初始化日志后）先恢复上次遗留的快照文件。
  - 环境变量：`XEHN_NO_SYSPROXY=1` 禁用系统代理处理；`XEHN_PROXY_SNAPSHOT` 覆盖快照路径。
- **开机自启**（`crates/sys/src/autostart.rs`）：`HKCU\...\Run` 下 `XEHN` 值（带引号的可执行路径），`autostart_enabled[_for]` / `set_autostart[_for]`；设置页开关接线留给 Phase 6 UI 绑定。
- **托盘 / 单实例唤醒**：Phase 2 已有（显示主窗口 / 退出、二次启动激活已有窗口）。

### Phase 5a 验收（2026-12-16）

| 项 | 结果 |
|---|---|
| 系统代理设置 → 回读 → 还原 | `crates/sys` 单测 `proxy::tests::set_and_restore_roundtrip` 在真实 HKCU 上往返并把开发机原设置完整还原（通过）；`autostart` 往返测试同样还原原值 |
| 强杀进程后系统代理自动还原 | `crates/app/tests/phase5.rs::watchdog_restores_proxy_after_client_is_killed` 通过（真实 watchdog 子进程 + 被杀的 dummy 客户端 + 快照文件 + 还原 + 退出码）；`target/phase5_e2e.py` 真实 GUI 进程：自动连接后代理指向 `127.0.0.1:7890`、快照存在、mihomo 运行 → `taskkill /F` 强杀 → watchdog 还原原代理（`ProxyEnable=0`、原 ProxyServer）、快照删除、无 mihomo 残留 |
| 启动恢复 | 同一测试第二场景：遗留快照 → `restore_proxy_from_snapshot` 返回 true、代理关闭、文件删除 |
| 无残留内核 | Job `KILL_ON_JOB_CLOSE`：强杀 GUI 后 mihomo 一并终止（e2e 验证 leftover=[]） |

### 已完成（Phase 5b / 6a）

- **设置持久化**（`crates/core/src/settings.rs`）：`%LOCALAPPDATA%\XEHN\settings.json`（`XEHN_SETTINGS_PATH` 可覆盖，原子写）；字段覆盖 常规（theme/lang/font_scale/autostart/auto_connect/close_to_tray）、网络（family/tun_mode/mixed_port/allow_lan/lan_user/lan_pass）、出口（proxy_mode/domain_direct/domain_proxy/active_proxy）、高级（endpoint_rank/region/default_node/psiphon/openvpn/api_port）；`render_options()` 把设置映射到 `RenderOptions`（分流预设/域名列表/双栈/TUN/LAN 认证/geo 信任）。
- **设置页与 Rust 双向绑定**：`Toggle` 增加 `toggled(bool)` 回调、`SetRow` 透传；`SettingsPage` 每个下拉选择与开关变更都触发 `settings-changed`；`MainWindow` 新增 `set-*` 状态属性与 `settings-changed` 回调；app 读取 UI 状态 → 保存 settings.json → 即时应用：主题切换（`apply_palette` + 地图重绘）、开机自启（写/删 HKCU Run 值）、共享给引擎线程。
- **引擎按设置重建**：`Engine::new` 的订阅渲染模板来自 `Settings::render_options`（端口、分流预设、域名列表、TUN、LAN、geo 信任；`XEHN_PROXY_MODE`/`XEHN_ACTIVE_PROXY` 仍可覆盖）；引擎线程在每次 Connect 前比较与上次构建相关的设置字段，有变化才重建（避免重复 geo 校验）；`启动即连接`（auto_connect）在启动 600 ms 后自动发 Connect。
- **TUN 未提权门禁**：`tun_mode=true` 且 `!is_elevated()` 时拒绝连接并明确报错「TUN 模式需要管理员权限，请以管理员身份运行」、进入 `Failed`（不会启动内核/改代理）。
- **健康守护自愈**（`crates/core/src/health.rs` `HealthGuard` + 引擎线程）：连接态每 20 s（`XEHN_HEALTH_SECS` 可调 5–3600）做一次数据面探测；连续 2 次失败 → 断开 + 重连自愈（`health: 自愈重连成功`），失败进入 `Failed` 并记录原因；断开/新连接重置状态机。

### 已完成（Phase 6d / 5b 代码项 / Phase 7 首批）

- **订阅源管理（多订阅/分组/刷新/导入/删除）**：
  - `Settings.sub_sources`（id/name/url/group/kind=url|file）+ `active_sub`；启动时加载 `settings.sub_sources` 与 `XEHN_SUB_FILE` 开发覆盖源，文件源同步解析、URL 源后台线程拉取（`fetch_subscription`，20 s 超时），120 ms 轮询定时器回填结果（不阻塞 UI）。
  - 节点页订阅管理弹窗数据驱动：`submgr-ids/names/subs/all-sub` 由 Rust 推送（无订阅时推演示 2 源）；支持切换当前订阅源（过滤节点/页脚统计）、删除源、导入订阅（输入对话框 `地址 | 分组`，自动推导名称：URL 取 host、文件取文件名；写入 settings 并异步加载）、刷新（订阅源胶囊刷新按钮与 `+` 菜单 `subrefresh` 重新拉取全部源）。
  - 首页节点弹窗/胶囊随活动节点同步；节点页筛选/固定/测速作用于当前订阅源视图。
- **编辑行输入对话框**：新增 `inputdialog.slint` 模态弹窗（标题/提示/错误行/输入框/取消/保存，主题 token 卡片），设置页 6 个编辑行（混合端口、共享认证用户名/密码、直连域名、代理域名、默认节点）点击打开，保存时校验（端口 1–65535）并写回 settings.json 与界面。
- **字号三档即时生效**：`Theme.font-scale`（1.0 中；小 0.9 / 大 1.12），13 个 `f-*` token 全部乘以该系数；`apply_font_scale` 在启动与设置变更时调用，无需重启。
- **延迟测速与「可用」筛选**：`crates/core/src/delay.rs`（mihomo REST `GET /proxies/<urlencoded name>/delay?timeout=&url=`，URL 编码/响应解析/错误信息）；节点页「测速」按钮在已连接时后台线程逐个测量（默认探针 `http://www.gstatic.com/generate_204`，单节点 3 s），结果经轮询定时器回填 `ms/err`；节点按「已测延迟升序（超时最后，未测次之）」排序，页脚可用/超时计数、可用/固定/地区筛选均基于真实数据；未测显示「—」。
- **日志滚动条**：日志页滚动模型 `log-total/log-rows/log-offset`；正文区 `TouchArea.scroll-event` 产生行级滚动（`logs-scrolled(delta-lines)`），Rust 按窗口高度计算可见行数并切片推送；右侧绘制轨道+按比例滑块（`sb-track-h/sb-max-scroll/sb-thumb-h`），新日志到达时保持跟随/滚动位置，清空/改筛选重置滚动。
- **Phase 5b 代码项（需管理员实测）**：`crates/sys/src/dnsguard.rs`（适配器 DNS 快照/指向 TUN 解析器 198.18.0.2/还原，JSON 快照文件 `dns-guard.json`、启动恢复与断开/退出还原；未提权时仍由连接前的 TUN 门禁拒绝）；TUN 模式连接后跳过系统代理设置；引擎线程检测到 250 ms 循环出现 >3 s 时间跳变（休眠/挂起后唤醒）时立即执行健康探测并触发自愈。当前会话非管理员，DNS guard / TUN 实机路径未在真实提权环境验证。
- **Phase 7 首批（WARP 模式）**：`crates/core/src/warpconf.rs`：读取 `warpscout-account.json`（exe 目录 / 数据目录 / `XEHN_WARP_ACCOUNT` / 开发机 dist 回退），生成 mihomo WARP 配置：WireGuard（`type: wireguard` + 账号私钥/地址/peer/allowed-ips/keepalive/mtu/ip-stack）、AmneziaWG（追加 `amnezia-wg-option` jc/jmin/jmax/s1/s2/h1..h4）、MASQUE（`type: masque` + PEM 公钥体转单行 base64 + SNI `consumer-masque.cloudflareclient.com` + bbr/gvisor/handshake-timeout）；`WarpExit` 驱动（复用监督 mihomo，kind=Warp）；`XEHN_WARP=1` + `XEHN_WARP_PROTO=wg|awg|masque` + `XEHN_WARP_ENDPOINT=host:port` 时 `Engine::connect` 走 WARP 出口。`crates/app/tests/phase7.rs` 验证三种协议生成的配置均通过内置 mihomo `-t` 校验。

### 出口选择器定位修复 + OpenVPN 固定国家（2026-12-17 晚）

- 现象：真实点击设置页“赛风出口地区 / OpenVPN 出口地区”只看到“自动选择”。
- 根因：设置页滚动后 `flick.content-y` 为负值，而锚点公式写成 `97 + rowY - flick.content-y + 8`（应为 `+`），滚动量被反向计算了两遍，弹窗被算到窗口底部之外，只露出顶部约 100px（标题+状态+第一行“自动选择”）。同样影响设置页其它下拉（`drop-ay-f`）。
- 修复：`settings.slint` 三个锚点公式改为 `+ flick.content-y`；`app.slint` 的 `vpn-ay-b` 增加 `[12, height-12]` 钳位，弹窗不会再因异常锚点跑出窗口。
- OpenVPN 选择器增加“国家行”：自动选择 → 10 个国家行（国旗、国家名、N 个节点、“固定”徽标、该国最佳延迟）→ 97 个节点行（可固定具体节点）；选择国家写入 `openvpn_region` 并清空 `openvpn_node`（固定国家），选择节点写入 `openvpn_node`；Psiphon 选择写入 `region`；设置行显示所选国家。
- 验证：demo/运行时路径截图 `r5-psiphon-picker.png`、`r5-openvpn-picker2.png`；39 项测试全过；clippy 通过；release `xehn.exe` 19,065,344 字节（sha256 80bb4b28df79f680…）。注：赛风/OpenVPN 出口数据面仍未接入引擎（见审计清单），当前选择已保存但不会改变实际出口。

### 出口归属修正（2026-12-17 傍晚）

- 现象：单层 WARP 时客户端显示荷兰/新加坡/美国，IP 检测网站实际显示国内 IP（104.28.x 归属中国，Cloudflare CDN 节点）。
- 根因：`probe_exit_info` 先取 Cloudflare `cdn-cgi/trace` 的 `colo`（终止 WARP 会话的机房代码 AMS/SJC/LAX）并按机房映射国家，而 `colo` 不是出口 IP 的地理归属；真实出口 IP 104.28.x 的 GeoIP 归属是中国（ip-api/ipinfo 均为 CN Zhengzhou）。
- 修复：改为以 `ip-api.com`（经隧道）查询真实出口 IP 的 `countryCode/city` 作为国家与城市（与 IP 检测网站一致），Cloudflare trace 仅作为地理接口失败时拿 IP 的兜底、不再用 colo 推断国家。实测日志：`exit: ip=104.28.213.202 cc=CN city=Zhengzhou` → 界面 `中国 · CN Zhengzhou`，地图标记回落中国。
- 验证：39 项测试全过、clippy 通过；release `xehn.exe` 19,061,760 字节（sha256 6645e23e8f206270…）；隐藏窗口实测单层 WG WARP 显示与 IP 网站一致。

### 第十轮修复（2026-12-18 下午）：OpenVPN 滑动窗口健康检测、两阶段测速、握手门禁、TCP MTU 下调、DNS 并发、UDP OpenVPN 调研与支持

- **OpenVPN 健康判定改为滑动窗口**：原连续 2 次失败阈值对“时通时断”永远不触发。新增 `health::SlidingHealth`（40s 窗口、≥3 次失败或样本≥4 且成功率<60% 即判劣化）：
  - 探测每 8s 一次、6s 上限，探测 URL 改为 IP 字面量 `http://1.1.1.1/generate_204`（不再依赖隧道 DNS）；
  - 每 ~45s 经 mixed-port 采样 1.5MB 持续带宽（低于 180 KiB/s ≈ 1.44 Mbps 视为劣化并计入窗口）；
  - 自动模式劣化：标记该中继 degraded 6h + 自愈重连（OpenVpnExit 自动轮换下一个中继）；固定节点劣化：不切换节点，首页状态行显示“固定节点质量差，建议切换节点或改用自动选择”，仅当窗口内全部探测失败≥3 次时重连同一节点。UI 新增 `home-notice-text`/`notice-text`（告警色显示）。
- **连接验证改为两阶段测速**：突发 3MB/5s + 稳态 3×2s 窗口（稳态取后两窗最小值、稳定性=最小/最大），中继记忆记录 burst/steady/jitter（`vpngate-relay-memory.json` 增加 `quality` 与 `degraded` 字段，兼容旧 `speeds`）；auto 候选分层排序：0 快且稳（steady≥300 KiB/s 且 jitter≥0.5）> 1 未测 > 2 可用但偏慢/抖动 > 3 慢/不稳定 > 4 近期劣化(6h)，同级按 steady 降序、再 TCP 优先于 UDP；近期失败仍跳过。
- **OpenVPN 握手门禁（重要 Bug 修复）**：冷 OpenVPN 握手 7–28s，经 mixed-port 探测有 5s 硬上限，UDP/慢 TCP 中继会被误判“无数据”。`OpenVpnExit.start` 现在先经 REST `/proxies/OPENVPN|SUB-EXIT/delay` 等握手完成（TCP 32s / UDP 17s 上限），再做测速；UDP 握手上限在渲染时收紧到 15s。
- **TCP-over-TCP 缓解**：嵌套 TCP OpenVPN 出站的 TUN MTU 由 1160 下调为 `TCP_NESTED_MTU_CAP = 1100`（减小内层 TCP 分段，降低重传耦合）；UDP 出站保持 1160。
- **DNS 抗抖**：WARP/Psiphon/OpenVPN 配置的 `nameserver` 由 2 个扩为 5 个 DoH（8.8.8.8、8.8.4.4、1.1.1.1、1.0.0.1、9.9.9.9，均走出口组），并显式 `cache-algorithm: arc`（mihomo `batchExchange` 并发查询全部 nameserver，取最先成功）。订阅渲染保持 Go golden 字节一致，未改。
- **UDP OpenVPN 调研与支持**（参考项目 + 源码确认）：
  - mihomo v1.19.33：`adapter/outbound/openvpn.go` 支持 `proto: udp`（经 `dialer.DialContext("udp")`）；`component/proxydialer/proxydialer.go` 用 `ListenPacket` 转发 UDP 到 `dialer-proxy`；`wireguard.go` 与 `masque.go` 均实现 `ListenPacketContext`，因此 UDP OpenVPN 可经 WARP WG/MASQUE 或支持 UDP 的订阅节点拨号。
  - 参考 usque-app（OpenVPN3 Core）：`pool_servers.json` 有 50 个 `verified` UDP 节点（15 国，`probe_source: render_warp`，无 `probe_targets`，端口需从配置解析）。
  - 实现：镜像池纳入 verified UDP（16 并发拉取配置解析端口，46 个入库，总计 1110 节点 / 41 国，新增 AR/DE/KZ/LA/MM/NZ/TR 7 个仅 UDP 国家）；`render_openvpn_exit_yaml` 接受 UDP；批量握手与国家测速允许 UDP；自动候选同级 TCP 优先于 UDP。
  - 实测：手工经 WARP 连 JP `124.219.223.150:1195` UDP 握手 ~1.4s、delay 600ms；客户端 debug 首次 18.9s 连上（burst 3.83 Mbps / steady 2.08 Mbps / stability 1.00）。但随后该节点握手约 50% 失败、8 个不同国家 UDP 节点 13s 超时 0/8、DE 国家测速 0/1：当前镜像池 UDP 条目大多陈旧/抖动，仅作低优先级候选（TCP 优先 + 15s 上限），不保证可用；刷新因多拉 ~50 个 UDP 配置变慢数秒。
- 验证：`cargo test --workspace -- --test-threads=1` 49 项全过（+3 ignored），clippy `-D warnings` 通过；release `xehn.exe` 20,240,384 字节（sha256 86a09f420cc9d11c…，PE subsystem 2）；release 实测固定 KR TCP `183.98.1.155:995`：burst 68.28 Mbps / steady 73.62 Mbps / stability 0.75，14.1s 连接成功，exit 121.133.77.237，gstatic 204，无残留进程。

### 第九轮修复（2026-12-18 凌晨）：分流 DNS 直连修复、Geo 同步到工作目录、取消每国 30 上限、补齐国旗

- **绕过大陆国内延迟高（根因+修复）**：分流 DNS 把国内域名交给国内 DoH（223.6.6.6/1.12.12.12），但规则里没有让这些 DoH 地址 DIRECT；`respect-rules: true` 下查询 223.6.6.6:443 命中 `MATCH,WARP` → 所有大陆域名 DNS 查询绕道海外隧道（多几百毫秒，且可能拿到远端 CDN IP）。已在 bypass 规则前置 `IP-CIDR,223.6.6.6/32,DIRECT,no-resolve`、1.12.12.12、223.5.5.5、119.29.29.29；实测 mihomo 日志 `www.baidu.com/qq.com/taobao.com match GeoSite(cn) using DIRECT`，`google match GeoSite(google) using WARP`；经 mixed-port 访问 baidu/taobao 总耗时 ~0.19–0.20s（本机直连基准 0.13–0.18s），不再多一跳。
- **Geo 数据同步到 WARP 工作目录**：mihomo 以 `-d work_dir`（`%LOCALAPPDATA%\XEHN\core`）启动，而 Geo 数据库在 core_dir（mihomo.exe 旁，且自动更新写这里）；之前工作目录没有 geosite.dat/geoip.metadb，bypass 配置会触发 mihomo 自己去 GitHub 下载 geodata，首次启动超过 15 秒被判失败（随后才靠缓存文件连上）。`Engine::new` 现在按文件大小把 geosite.dat/geoip.metadb/geoip.dat 从 core_dir 同步到 work_dir（更新后下次连接自动刷新）；全新工作目录实测：复制 13MB ~0.04s，Geo 校验 1.5s，mihomo ready 3.1s，attempt 1 连接成功。
- **取消每国 30 节点上限**：镜像池过滤不再截断每国节点数：4,949 原始 → 1,064 条已验证 TCP（34 国）全部保留（刷新约 4s，UI 显示“共 1064 个节点 · 34 个国家”）。按国家延迟测试也去掉 30 上限（`ensure_mirror_profiles` 上限 10000）：所选国家所有节点全部懒加载配置 + 双 API 校验 + 分批（每批 90）OpenVPN 握手；实测美国 42 个候选全部进入测试（37 个有配置；5 个在镜像仓库中配置本身 404/403 缺失，已跳过），KR 516 个节点展开/列表渲染正常（截图 `target/shots/r14-picker-kr-516.png`，3.4s 含启动）。
- **临时前置目录竞争修复**：`with_temp_warp` 与 `with_subscription_underlay` 原来固定用 `work_dir/temp-underlay`，启动时 Engine 初始化与延迟测试同时起临时 mihomo 会互相覆盖配置导致取配置失败；现在各自用 `temp-underlay-<pid>-<seq>` 独立目录，美国测试懒加载从 27/30 提升。
- **国家旗帜缺失**：`Flag` 组件只手工画了 28 国，OpenVPN 镜像池 34 国与赛风 26 地区共缺 25 面旗（AT BE BG CL CO CR CZ DK GD HR HU IE LT LV NO PA PL PT RO RS SA UA VE 等）。已按同一矢量风格补齐全部 25 国旗（横条/竖条/十字/三角/徽记）；截图 `target/shots/r14-picker-flags.png` 确认 HR/CO/CL 等正常显示，赛风地区（AT/BE/CZ/DK 等）同步生效。
- 验证：45 tests 全过（+3 ignored）、clippy `-D warnings` 通过；release `xehn.exe` 20,212,736 字节（sha256 3c415ec6eb34987b…，PE subsystem 2）。

### 第八轮修复（2026-12-18 凌晨）：Geo 自动下载/更新、分流规则接入 WARP/OpenVPN、日志方向、镜像池节点+按国家测速+固定节点严格化

- **Geo 规则自动下载/定时更新（按 Go geodata.go/geoupdate.go）**：
  - 根因之一：`app.slint` 没把 `SettingsPage.geo-ready` 绑到窗口属性，界面永远显示“缺少 Geo · 点击下载”（实际 `D://work//xhwarp//warp-client//core` 早已有 geosite.dat/geoip.metadb）。已绑定 `geo-ready <=> root.geo-ready`，启动时用 `geo_data_ready` 真实值初始化。
  - 新增 `geo::download_geo_data` / `ensure_geo_fresh` / `geo_auto_check_due`：源顺序与 Go 一致（jsDelivr → Fastly → ghproxy.net → gh-proxy.com → github.com），curl 写 `.part`、尺寸下限、Content-Length/转移完整性检查，下载后必须通过 `mihomo -t` 的 GEOSITE/GEOIP 探针校验，失败回滚 `.bak`；状态写 `geo-auto.json`，60 小时检查周期（HEAD 比对大小/ETag，未变则不下载）。
  - 触发：启动发现缺失 → 后台自动下载（优先当前隧道 mixed-port，其次按当前模式起临时 WARP/订阅前置走 CDN，最后才直连 CDN；实测经前置 jsDelivr 下载 geosite 4.2MB + geoip 8.1MB 并校验共 12 秒）；启动 2 分钟后若到期自动 HEAD 检查；每 30 分钟重试一次；会话进行中只检查不替换；点击下拉里的“绕过大陆”在缺少 Geo 时不再错误保存预设，而是触发下载、成功后自动切到「绕过大陆」。
  - 新增 ignored 实测 `geo::tests::live_download_and_validate`（通过，12.2s）。
- **分流规则真正作用于 WARP / 赛风 / OpenVPN 配置**：此前 `render_warp_config`/`render_psiphon_config`/`render_openvpn_config` 规则写死，切「绕过大陆」只改设置不生效。现在 `warpconf::apply_routing_rules` 用 `config::routing_rules_for` 按预设重写 rules（bypass 输出 `GEOSITE,cn,DIRECT`、`GEOIP,CN,DIRECT,no-resolve`、`GEOSITE,geolocation-!cn,WARP` 等 + 分流 DNS `nameserver-policy "geosite:cn"` 用 223.6.6.6/1.12.12.12、国外 DoH 走出口组），并且**端点轮换重渲染时同样应用**（之前切端点会丢规则）；实测 bypass 配置生成正确并成功连接。
- **切换模式后一直连不上（日志 00:54–01:04 分析）**：00:56 用 JP 固定节点连上（39.67 Mbps），00:57:33 健康探测 Timeout，随后 00:58–01:04 全部 10 个 JP 中继（含此前可用的同节点与 public-vpn-*）都“5 秒无数据”，直到约 01:07 WARP 恢复。根因是**基础 WARP 隧道在一段时间不可用/受限**（日志里同一中继两分钟前 39 Mbps、两分钟后 5 秒无数据），旧逻辑却把它当成中继而把所有中继写进失败记忆；加上 4 次 attempt × 3 中继 = 40 个 mihomo 会话在 6 分钟内反复重连，加剧问题。修复：OpenVPN 启动后先探前置组（WARP / SUB-BASE，5s），前置不可用直接报“前置不可用”并只让 manager 换底座端点、不标记中继失败；速度探测接受 curl 超时(28)返回的部分样本（避免慢中继被误杀），Cloudflare 测速宿主失败时换 cachefly，两路都失败再做一个 gstatic 204 连通性验证（通就保留该中继、速度未知）；失败记忆只在中继真正无数据时写入；固定节点不再做中继轮换；健康探测 8s/6s/2 次自愈。
- **日志方向**：确认日志行本身是按时间从旧（上）到新（下）追加（截图 `r12-logs-real.png` 可证），但滚动条滑块方向与 Go 相反——已改为 Go 语义：滑块顶部=最旧、底部=最新（`(max-offset)/max`），滚轮向上看旧、向下/自动跟随看最新；环形缓冲 2000→12000 行与页头“最近 12000 行”一致。
- **镜像滚动池接入**：`vpngate::fetch_mirror_pool` 经前置从 jsDelivr 拉 `GeorgeXie2333/vpngate-list-mirror@main/pool/servers.json`（7 MB，1.8s），过滤 `vpn_probe.status=verified` + `protocol=tcp` + 7 天内 + 每国按 (connect_ms, https_ms, score) 取前 30：**4,949 条原始 → 1,064 条已验证 TCP → 183 节点 / 34 国**（旧官方 API 仅 99/10–12 国）；刷新总耗时 ~4.7s。`profile_sha` 保存配置哈希，OpenVPN 配置文件 `pool/configs/<sha>.json` 只在**连接选中节点 / 测某国家 / 展开测速**时经 CDN 懒加载（6 并发；实测 KR 30 个配置约 5s），随后对该子集跑 ip-api + ipwho.is 双 API 校验并合并缓存；刷新时仅用 ip-api 批量做初分类。
- **按国家测延迟**：OpenVPN 延迟测试只测当前选中范围——固定节点只测该节点；选中国家只测该国节点（镜像池每国≤30），未选国家时提示先选择；KR 实测 30 节点（29 有配置）懒加载+双 API+批量握手共约 21s，只测该国不碰其余数千条。选中节点/国家后 `on_vp_delay` 结果回写全表并保存。
- **固定节点严格化**：`resolve_exit_candidates` 有 `openvpn_node` 时只返回该节点（`1 relay candidate`），不因失败/断流自动切到其他节点；节点下线则明确报错提示刷新后重选或改自动。自动模式（无固定节点）才按 fast>untested>slow 排序并轮换最多 10 个候选。release 实测固定 `183.98.1.155:995`：46.40 Mbps 验证、1.03s 连接、exit `121.133.77.237`（KR）。
- 验证：45 tests 全过（+3 ignored，其中 Geo 实测已通过）、clippy `-D warnings` 通过；release `xehn.exe` 19,906,560 字节（sha256 fe9cbbb32d4ca32d…，PE subsystem 2）。

### 第七轮修复（2026-12-18 凌晨）：地图 pin 图标修复、OpenVPN 慢/断流根因、双 API 家宽/机房校验

- **地图斑点**：地图卡片标题前与「定位」按钮里的 pin 图标在 Slint 软件渲染器下把弧线 Path 画成“圆点+竖线”（外加硬编码 px 的竖条）；`widgets.slint` 的 pin 图标改为纯直线多边形（12 边形圆 + 三角尖 + 白色内孔），不依赖弧线，首页/定位/节点页的 pin 全部恢复正常。截图 `target/shots/r11-home-light.png` 确认。
- **OpenVPN 慢/断流根因（来自实际 shell.log）**：23:43:58 连上 KR 中继 `211.33.204.9:995` → 23:46:45 数据面探测 Timeout → 23:47:11 第二次 Timeout → 23:47:15 自愈重连到 `119.202.83.192`；期间约 54 秒断流。原因 ① 选中继只看延迟/端口不看实际吞吐，家宽中继带宽低/会掉线；② 每次轮换只换 WARP 底座端点、没换中继；③ OpenVPN 健康探测 20s 间隔 + 28s 超时，要 ~1 分钟才发现。
- **修复**：
  - `OpenVpnExit.start` 每次起内核后经 mixed-port 真下载 `speed.cloudflare.com`（3MB / 5s 上限）验证：无数据 5s 内换下一个中继；低于 `openvpnMinBps = 150 KiB/s`（1.2 Mbps）且还有候选也换；单次 attempt 内最多试 3 个中继、最多 4 次 attempt（候选最多 10 个，WARP 底座端点同步轮换）。
  - 中继可靠性记忆 `vpngate-relay-memory.json`：测速 24h TTL、失败 10min TTL；`resolve_exit_candidates` 按 fast > untested > slow 分层再按延迟排序，跳过近期失败中继（固定节点 pin 仍优先）。实测：前 3 个 KR 中继 5s 无数据自动跳过，第 4 个 `14.45.235.224:995` 实测 **43.07 Mbps** 并连上（exit 121.182.14.89 KR Daegu）。
  - OpenVPN 健康探测改为 8s 间隔 / 6s 超时 / 2 次失败即自愈（约 15–20s 发现并换好中继，不再等 ~1 分钟）；自愈时轮换到下一个中继。
  - 也修正了之前健康超时补丁只改了 openvpn.rs 消息而 main.rs 仍为 4s 的问题（现 OpenVpn 6s / Psiphon 12s / 其它 8s）。
- **家宽/机房双 API 交叉验证**：`vpngate::enrich_classes_with_proxy` 在刷新时经同一前置调用 **ip-api.com/batch**（hosting/proxy/mobile/ASN/org）和 **ipwho.is**（connection.asn/org/isp/domain）两个独立 API；机房需两路独立信号（或单信号且无家宽证据），运营商品牌/移动网络信号可否决单次 hosting 判断；`public-vpn-*` 恒为机房。实测 98 节点 → 66 家宽 / 32 机房（旧启发式 14/83），约 18 个节点分类被修正；内置 `vpngate_default.json.gz` 已用交叉验证后的 98 节点更新（230 KB）。刷新因双 API 多花约 10–20s（ipwho 10 并发）。
- 验证：45 tests + clippy `-D warnings` 通过；release `xehn.exe` 19,741,696 字节（sha256 92e373ab59f3c164…，PE subsystem 2）。

### 补充修复（2026-12-17 23:15）：失效固定 OpenVPN 节点自动回退 + 多中继轮换 + 首页错误提示

- 现象：日志报“所选 OpenVPN 节点不在当前列表中或缺少配置，请点击「刷新节点」”，启动连接失败。原因：设置里固定了旧节点 `59.12.10.87:1471:tcp`，刷新后 VPN Gate 列表（99 节点/10 国）已不含该中继；原 `resolve_exit_node` 精确匹配失败即让整次连接失败。
- 修复：`vpngate::resolve_exit_candidates` 在固定节点消失时打 WARN 并回退到固定国家/自动候选（保留用户的固定选择，Go 行为一致），最多取 10 个 TCP 中继；`OpenVpnExit` 每次重试自动轮换下一个中继 + 下一个 WARP 底座端点（attempts 4 / per_attempt 40s），订阅模式与 WARP 模式都支持。
- 首页失败态现在显示引擎真实 `last_error`（新增 `home-error-text`），不再固定显示演示文案“用时 5.2 秒 · 连接超时”。
- 实测（release，用户原设置）：WARN 固定节点失效 → 回退韩国；relay 1/10 `121.136.113.227:443` 失败 → relay 2/10 `121.156.85.236:995` 成功（5.4s），exit `112.162.239.242`（KR Busan）；45 tests + clippy 通过；release `xehn.exe` 19,683,840 字节（sha256 2ba0a8548dca1006…）。

### 第六轮修复（2026-12-18 凌晨）：前置链式出口、订阅模式接入、GOOL/MM 禁止出口、刷新不直连

- **GOOL / MASQUE in MASQUE 禁止出口**：设置页两个出口开关在这两个协议下禁用并显示说明；切换协议时 `on_proto_picked` 清空 psiphon/openvpn 设置并同步 UI；启动 `push_settings` 也会把勾选强制置灰；引擎 `Engine::new` 对嵌套协议直接忽略出口设置（不再静默换 WireGuard 底座）。
- **OpenVPN 出口数据面（WARP 模式）**：新增 `vpngate::render_openvpn_exit_yaml`（对齐 Go `mihomoOpenVPNProxy`：内联 PEM、`ping 10`/`ping-restart 60`、MTU 1160、`handshake-timeout 30`、`dialer-proxy`）、`warpconf::render_openvpn_config`、`ExitKind::OpenVpn` 与 `OpenVpnExit` 驱动（端点轮换/健康走 `OPENVPN` 组）；`Engine::new` 解析 `settings.openvpn/openvpn_node/openvpn_region`，底座固定为首页选中的 WARP 协议（WG/AWG/MASQUE H3/H2），从不直连。release 实测：WG 底座 + JP 节点 → exit `219.100.37.243`、gstatic 204（8.3s，attempt 2）。
- **订阅模式真正接入引擎**：`Engine::new` 在 `conn_mode=subscription` 时读取 `settings.sub_sources` 当前源（文件或 URL 拉取）与 `active_proxy`（界面点选节点会写回 `active_proxy`）；节点页模式切换新增 `mode-picked` 回调并持久化 `conn_mode`；退出/重连时按当前设置重建引擎。
- **订阅模式前置链式出口**：`config.rs::render_subscription_config` 支持 `psiphon_mode`（真实 socks 端口）与 `openvpn_mode`（追加 `OpenVPN Exit` 出站，`dialer-proxy` = 当前订阅节点）；引擎在订阅模式启动 Psiphon/OpenVPN 驱动（健康组用 `SUB-EXIT`）。用外部 WARP 作为“订阅节点”实测：订阅 + OpenVPN → 6.0s 连接、exit JP `219.100.37.236`；订阅 + 赛风 → exit SG `167.99.66.214`、gstatic 204。
- **VPN Gate 刷新不再直连**：`vpngate::fetch_nodes` 删除直连路径，必须传前置端口；界面刷新在未连接时按当前模式起临时前置：WARP 模式用所选 WARP 协议最佳端点的临时内核（离线实测 2.9s），订阅模式用临时订阅内核（`engine::with_subscription_underlay`，实测 7.0s，99 节点/10 国家）。
- **健康探测修正**：`MihomoExit` 延迟查询上限 9s→30s，引擎数据面探测 OpenVPN 28s / 赛风 12s / 其它 8s，避免慢 OpenVPN 握手被误判死亡。
- 验证：`cargo test --workspace -- --test-threads=1` 45 项全过（+2 ignored live）；clippy `-D warnings` 通过；release `xehn.exe` 19,677,696 字节（sha256 86147e7c56adfa1f…，PE subsystem 2）。

### 第五轮修复（2026-12-17 夜）：GOOL/协议修正、赛风数据面、VPN Gate 快速刷新、全量节点展开、界面卡顿

- **GOOL 无法连接（根因）**：界面把 GOOL 错映射成 `masque`（MASQUE H3），并非 Go 的 WARP-in-WARP。现 `WarpProto` 拆为 6 种：`wg`/`awg`/`gool`(wwarp)/`masque`/`masque_h2`/`masque_mm`；GOOL 渲染外层 `WG WARP OUTER` + 内层 `WG WARP-in-WARP`（`dialer-proxy`，MTU 1220，外层不带 DNS，对齐 Go `mihomoProxies`）。实测 release/debug：GOOL 3.3s 连通（exit 104.28.213.203）、MASQUE in MASQUE 7.4s 连通（exit .204）、MASQUE H3 3.3s 连通（exit .200）。MASQUE H2 配置通过 `mihomo -t` 但当前网络/内核握手仍失败（已保留选项，待后续）。
- **MASQUE / 连接后失败的根因**：切换协议时自动触发 8 路并发端点扫描（8 个 mihomo 同时用同一 WARP 账号建会话）与正在连接/已连接的会话冲突并触发 Cloudflare 限流，同时造成 CPU 抖动。修复：WG/AWG/GOOL 共享 WG 端点缓存；MASQUE 家族固定 6 个 162.159.198.x 端点不再扫描；协议切换不再启动扫描；扫描并发 8→3；健康探测超时 4→8s。
- **赛风出口数据面（首次真正接通）**：新增 `core::psiphon`（按 Go `buildPsiphonConfig` 覆盖 `LocalSocksProxyPort`/`UpstreamProxyURL`/`EgressRegion`/`LimitTunnelProtocols`，解析 stdout/stderr 的 `ListeningSocksProxyPort`/`Tunnels`/`establishedTunnelsCount` 通知）+ `PsiphonExit` 驱动（先起 mihomo 基础内核再起 `psiphon.exe`，避免首个列表请求被拒后 30s 退避）+ `warpconf::render_psiphon_config`（`socks-port` 专用上游入站、`find-process-mode: always`、`IN-PORT`/`PROCESS-NAME,psiphon.exe` 指到 WARP 组、`PSIPHON` 组走 localhost socks5、`dns #PSIPHON`）。基础 WARP 出站保留 `remote-dns-resolve`，否则 psiphon 拉取服务器列表时 DNS 走 PSIPHON 形成循环死锁（已修复）。进程加入 kill-on-close Job，强杀客户端不残留 psiphon.exe。首次连接需经 WARP 下载服务器列表（约 50–65s），缓存后约 4–13s。实测 release：exit `SG 152.42.170.39`、gstatic 204、连接后自动刷新 26 个地区。
- **OpenVPN 节点刷新失败/很慢**：直连 vpngate.net 在本网络被阻断（20s 无响应），原实现先等 6s 直连再仅在有活动连接时走代理。改为代理优先（实测 1.4s），无活动连接时用最佳 WARP 端点起临时 mihomo 隧道（`warpreg::with_temp_warp`，最多 2 个候选）再拉取；实测离线状态 2.9s 完成（96 节点/12 国家）。
- **展开国家显示全部节点**：去掉每国 3 个节点上限，点击国家展开该国全部节点（韩国 30 个全部显示，Flickable 滚动）。节点行前的 pin 图标（显示为多余圆点/竖线）替换为两位序号 `01/02/…`（界面新增 `vp-tags`/序号列）。
- **界面卡顿/鼠标转圈**：根因 ① 引擎线程在 `shared_thread` 锁内执行系统代理设置 / watchdog / TUN DNS guard（`LookupHost` 最长 6s），而 UI 线程每 120–200ms 都要锁同一互斥量；② 协议切换触发 8 路并发 mihomo 扫描造成 CPU 与 WARP 会话风暴。修复：锁内只保留状态读写、慢操作全部移出锁；移除切换协议扫描；AWG/GOOL 共享 WG 缓存；扫描并发 3；MASQUE 免扫描。
- 验证：`cargo test --workspace -- --test-threads=1` 45 项全过（+2 ignored live）；clippy `-D warnings` 通过；release `xehn.exe` 19,602,944 字节（sha256 a307a3a3f4af3626…，PE subsystem 2）；截图 `target/shots/r8-openvpn-kr-all.png`、`r9-openvpn-us-seq.png`。

### 第四轮修复（2026-12-17 晚）：WARP 下载速度根因、出口互斥、OpenVPN 展开/分类/批量握手测速

- **WARP 下载只有十几兆的根因（已修复并实测 441.9 Mbps）**：
  - 根因 1：Rust 端点候选池只有 7 个固定地址（188.114.x / 162.159.192-195.x），缺少 Go `poolsV4` 的 8.x 段（8.39.125.x / 8.35.211.x 等，从本网络落到 SIN colo，延迟 ~80 ms）；而 162.159.195.1 / 188.114.96.1 落到 LAX/AMS（延迟 400–1800 ms）。实测同一账号单端点 4 流下载：162.159.195.1 = **5.3 Mbps**，8.39.125.251 = **194.7 Mbps**，8.35.211.80 = **280.3 Mbps**；Go 扫描缓存里 8.39.125.x/8.35.211.x 也是 SIN 最快段。
  - 根因 2：`warpreg::record_endpoint` 每次健康检查成功都把当前端点插到缓存最前（不按延迟/速度排序），`cached_endpoints` 也不排序，导致 1786 ms 的 162.159.195.1 长期排第一。
  - 修复：`warpconf` 增加与 Go 对齐的 `POOLS_V4`（14 个 /24）和 `WG_SEED_ENDPOINTS`（6 个 SIN 种子：8.39.125.251/110/83、8.35.211.80/129/150）；`warpreg` 缓存升级为 version 2（记录 `speed_mbps`）；`scan_endpoints` 改为 8 路并发（每端点独立 mihomo + 3 s 延迟探测，每子网随机 1 个 + 种子），再对延迟前 4 名做 4 流 `speed.cloudflare.com` 吞吐探测（3 s，带 Referer），按 Go `betterEndpoint` 规则排序（吞吐相差 ≥1.5x 分档，档内比延迟）；缓存旧版本整表清除；`record_endpoint` 只更新延迟并保持排序；`WarpExit::start` 首次启动前重读缓存，后台扫描完成后首次连接即用最新排名端点；启动与协议切换自动扫描（排队避免重复）。
  - 实测（release，隐藏窗口）：扫描到 16 个可用端点，8.39.125.251 吞吐 **433.3 Mbps**、8.35.211.150 276.1 Mbps；连接 613 ms；4 流下载 **441.9 Mbps**（80.7/145.2/106.6/109.4），旧端点同法仅 ~5 Mbps；出口 104.28.245.203 · CN Zhengzhou（colo SIN）。
- **赛风/OpenVPN 出口互斥**：`settings.slint` 两个开关互相取消 + `on_settings_changed` 强制只能开一个；出口地区行只显示当前开启的出口（一次只选一个）。
- **赛风出口**：选择器按 Go 布局**去掉「刷新节点」「延迟测试」按钮**；地区列表从 `psiphon-regions.json`（无缓存用内置 26 地区）读取；当赛风开启并连接成功后，后台调用 `regions::refresh()` 拉取官方 `server_list_compressed`（curl 35 s，先 raceegguxdas 后 S3；zlib→hex→`region` 解析，已实测 0.83 s 得到 26 个地区），保存缓存并即时更新选择器与设置行标签。
- **OpenVPN 出口**：
  - **国家可展开**：点国家行即选中该国家（等价“只在该国家范围内自动选择”），同时展开其下 **3 个节点**（按可测延迟/TCP 优先/端口/API ping 排序）；再点已选国家取消并收起；点节点固定该节点并关闭；`Auto Select` 清空选择。
  - **节点行显示**：`IP:端口`、`TCP/UDP` 徽标、**家宽/机房** 分类徽标（家宽绿色 ok-soft / 机房金色 warn-soft）、延迟（未测显示“未测”，不再显示 API 自报 1 ms）。
  - **刷新节点闪退根因**：轮询定时器里 `vp_refresh_rx.borrow_mut().take()` 产生的 `RefMut` 临时量在 `if let` 体内仍存活，`Empty` 分支再次 `borrow_mut()` 触发 `RefCell` 二次借用 panic；`vp_delay_rx` 同样。修复为先 `take()` 到局部变量再处理；实测刷新回调不再闪退。
  - **延迟测试改为 Go 的批量真实 OpenVPN 握手方法**：单 mihomo 内核承载 WARP 前置 + 最多 90 个 openvpn 出站（`dialer-proxy` 链到前置），调用 `/group/OPENVPN-PROBE/delay?timeout=10000` 由内核并发测所有节点（`delay::group_delay` 新接口）；前置端点预热失败自动重试下个候选，全部失败回退 TCP 连接探测。实测 97 节点（84 TCP）**11.4 秒**完成：40 成功 / 44 失败（15 s 窗口时 16.5 s、38 成功）；前置 ~85 ms。
  - **内置默认节点升级**：`crates/core/src/vpngate_default.json.gz`（97 节点完整 OpenVPN profile + class，gzip 246 KB；14 机房 public-vpn-* / 83 家宽）；`load_cached` 遇到无 profile 的旧缓存自动回退内置完整列表；`fetch_nodes` 解析 CSV 时按 `public-vpn`/运营商关键词做分类。
- 验证：`cargo test --workspace -- --test-threads=1` 43 项全过（+2 ignored live）；clippy `-D warnings` 通过；release `xehn.exe` 19,534,336 字节（sha256 6eb6da167fa16448…，PE subsystem 2，无内置账号）；截图 `target/shots/r6-psiphon-picker.png`、`r6-openvpn-picker.png`、`r7-openvpn-picker.png`、`r7-openvpn-kr.png`、`r7-openvpn-delay.png`。

### 第三轮修复（2026-12-17 下午）：速度栈、自动注册/扫描、出口选择器

- **速度坍塌根因（对齐 Go 配置）**：Rust 生成 WARP 配置时把 WG/AWG/MASQUE 的 `ip-stack` 全写成了 `gvisor`；Go 客户端实际用 `mips + bbr`（WG/AWG）与 `auto + bbr`（MASQUE）（见 Go `tuning.go` `defaultWGStack=mips/defaultIPStack=auto/defaultCC=bbr` 及保存的 `core/config.yaml`）。现改为同一套栈参数，并补上 Go 全局模式的 `AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP` QUIC 拦截规则。三协议当前实机均可连（隐藏窗口实测 WG/AWG/MASQUE + google 204）；本机此刻国际带宽被限到 ~2 Mbps，无法复测 500–800 Mbps，需用户在正常网络下用 speedtest.net 复测。
- **自动注册 + 首次扫描缓存（无内置账号/节点）**：删除 exe 旁随附的 `warpscout-account.json` 与 `find_account` 对开发目录/安装目录的兜底；新增 `core::warpreg`：首次启动在后台自动向 Cloudflare `/v0a4005/reg` 注册 WireGuard 设备（X25519，x25519-dalek）并 PATCH `warp_enabled`，同时向 `/v0a4471/reg` 注册 MASQUE 设备（ECDSA P-256，SEC1/SPKI DER 手工编码），账号保存到 `%LOCALAPPDATA%\\XEHN\\warpscout-account.json`；随后对候选端点逐一用临时 mihomo 做真实握手探测（`scan_endpoints`），把可用端点按延迟写入 `warp-endpoints.json`，连接时缓存端点优先并在失败时轮换（`WarpExit::with_rotation`，4 次重试，成功即回写缓存）。已实测：全新路径注册成功（WG id + MASQUE id 均返回）、首扫 6 个可用端点缓存、新账号三协议连接成功。
- **赛风出口地区**：从 Psiphon 官方 `server_list_compressed`（2026-12-17 拉取、zlib+hex 解码）提取 26 个可用 `region`，内置为 `core::regions::PSIPHON_REGIONS` 默认列表；“赛风出口地区”行不再用被截断的 13 项 ChoicePopup，改为打开共享出口选择器（带国旗/中英文名/自动选择/状态行），选择写入 `settings.region` 并持久化。
- **OpenVPN 出口节点**：新增 `core::vpngate`（解析 VPN Gate CSV、提取 OpenVPN profile 的端口/proto、缓存/内置默认快照 97 个节点 10 个国家）；出口选择器数据驱动（`vpnpicker.slint` 重写，Flickable 滚动列表），“OpenVPN 出口地区”打开后可见全部节点（国家/国旗、IP:端口、TCP/UDP、延迟），“刷新节点”经直连 6s→已连接时经 mixed-port 25s（用隐藏 curl 抓取，规避 rustls 对 vpngate TLS 握手被断）实测拉到 97 个节点，“延迟测试”后台 TCP 探测并回写；选择写入 `settings.openvpn_node/openvpn_region` 并显示在设置行。
- **验证**：`cargo test --workspace -- --test-threads=1` 39 项全过（+1 ignored live fetch，`vpngate::tests::fetch_live_via_local_proxy` 经 WARP 代理实测通过）；clippy `-D warnings` 通过；release `xehn.exe` 19,063,808 字节（sha256 79e908bdb50730de…，PE subsystem 2），`target/release` 不含 `warpscout-account.json`；截图 `target/shots/r3-psiphon-picker2.png`、`r3-openvpn-picker2.png`。
- **已知未生效功能（审计，待下一轮）**：见 `D:////xhwarp////docs////rust-rewrite-plan.md` 末尾审计清单（赛风/OpenVPN 出口数据面未接入引擎；订阅模式 GUI 切换与节点选择未接到引擎；WARP 模式忽略分流预设/域名表/默认节点/局域网共享/按速度选端点/TUN；关闭到托盘开关未生效；恢复默认/检查更新/升级内核按钮无回调；GOOL/H2 选项实际都映射到 MASQUE H3）。

### 修复与调整（2026-12-17 第二轮，用户实机反馈）

- **WARP 模式接入产品路径（关键修复）**：此前 `XEHN_WARP=1` 只在环境变量下生效，界面选「WireGuard」连接实际走的是 `MATCH,DIRECT` 的直连 mihomo 配置（所以“已连接”但出口是国内 IP、外网打不开）。现在 `Settings.conn_mode`（默认 `warp`）/`Settings.warp_proto`（`wg`/`awg`/`masque`，默认 `wg`）驱动 `EngineConfig.warp_mode/warp_proto`；首页协议胶囊选择写入设置并在下次连接生效；引擎在 WARP 模式下只走 WARP 出口，配置失败时直接报错而不再回退直连（`XEHN_WARP_FALLBACK=1` 仍可显式回退）。
- **WireGuard WARP 配置补全**：`render_warp_config` 为 WG/AWG 补 `remote-dns-resolve` + `dns`（8.8.8.8/1.1.1.1/1.0.0.1，双栈/仅 v6 相应调整）与 `ip-version: ipv6-prefer`，MASQUE 补 `remote-dns-resolve` + DoH dns（对齐 Go `mihomoPeer`）；默认 WG/AWG 端点改为 `188.114.96.1:2408`。**端点轮换重试**：`WarpExit::with_rotation` 在每次失败重连时切换候选端点（WG/AWG: 188.114.96.1 / 162.159.192.8 / 188.114.97.5 / 188.114.99.3 / 162.159.192.1 / 162.159.193.1 / 162.159.195.1；MASQUE: 198.1/198.2 × 443/8443/4443），重试 4 次；`XEHN_WARP_ENDPOINT` 显式指定时不轮换。
- **连接后真实出口信息**：连接成功后在后台经隧道查出口（Cloudflare `cdn-cgi/trace` 的 `ip`+`colo`，按 colo 映射国家/城市；curl 隐藏窗口调用，失败回退 `ip-api.com`），通过 `EngineShared` 推给 UI，首页「出口 IP / 国家/地区 / 延迟」与地图标记随之更新（如 `104.28.245.204 · 美国 · US · Los Angeles`）。
- **默认主题改为深色**：`Settings::default().theme = "dark"`；地图配色重新跟随主题（深色→深蓝地图，浅色/主题 2→浅色地图），不再出现浅色背景配深色地图的混搭。
- **字号放大**：`theme.slint` 字号阶梯由原 0.5625 倍（正文 7.5px / 导航 9px）提升到桌面可读尺寸（caption 9.5 / label 10.5 / body 11.5 / row 12 / nav 14 / title·state·value 15–16 / mono 10.5 / mono-value 16），中号即默认；节点页顶部模式胶囊、测速按钮随字号加宽。
- **侧边栏紧凑**：`NavRow` 高 56→42px，导航起点 y=148、步距 46px（原 63px）。
- **首页卡片与间距**：Hero 卡片与地图卡片等高（`cards-h = (height - 6 - 38 - info-h - 16) / 2`，`home_map_body_size` 同步），卡片间距 8px（原 12px）；info 条高 62–76px；圆环 96–116px、`ring-gap` 8 / `dd-gap` 10、重试按钮 34px；地图主体底角圆角透明过渡。
- **无黑框**：`main.rs` 增加 `#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]`，release `xehn.exe` PE subsystem=2（GUI），双击不再弹出控制台；`target/release/warpscout-account.json` 随 exe 放置。
- 验证：`cargo test --workspace -- --test-threads=1` 35 项全过；clippy `-D warnings` 通过；release 18,897,920 字节（PE subsystem 2）；release 隐藏窗口实测 WG 3/3 连接成功（2.9–3.3s，google 204，出口 `104.28.x` 美国/荷兰 colo）、MASQUE 1/1 成功（SJ），出口信息正确显示；默认无设置启动 `theme: dark`。截图：`target/shots/r2-home-dark.png`、`r2-home-light.png`、`r2-settings-light.png`、`r2-settings-dark.png`、`r2b-nodes-dark.png`、`r2b-home-960.png`、`r2b-about-dark.png`、`r2b-proto-dark.png`。

### 已完成（Phase 6 收尾：English 本地化 + 主题 2 + 布局收紧，2026-12-17）

- **English 全量本地化**：新增 `crates/ui/ui/i18n.slint` 的 `Tr` 全局（`en` 开关 + `pick` / `n-nodes` / `total-nodes` / `n-subs` 纯函数）；9 个 Slint 文件 303 处中文文案（205 条唯一）全部改为 `Tr.pick(Tr.en, 中文, English)`，绑定依赖 `Tr.en`，运行时切换即时重算；Rust 侧本地化国家名（`region_name(cc, en)`，港澳台用 ", China" 形式）、节点页页脚/订阅管理弹窗（单复数、未分组、加载失败）、默认节点、输入对话框标题/提示/校验错误、TUN 未提权错误、演示状态；节点页英文按钮宽度自适应（`WARP Mode` / `Subscription Mode` / `Test Speed`）。诊断 `XEHN_DEMO_LANG_SWITCH_MS` 验证运行时 zh→en 切换后界面与英文初始页一致。
- **首页布局（按用户参考图）**：Hero 卡片上移到 `y=38`（紧贴 34px 标题栏下），总高约 241px 且内容整体上移；顺序改为「圆环按钮 → ● 已连接/状态词 → 时间/状态行 → 协议胶囊」；连接键缩小（外环 96px / 内盘 76px），连接成功时显示绿色渐变填充 + 白色链环图标（全主题统一，不再用对号），状态词前加绿点；地图卡片填到窗口底部 6px 边距（此前底部空隙约 54px）；左侧 Logo 与 `XEHN` 标签上移 12px（y=42 / 122）。
- **主题 2（第二个浅色主题）**：`settings.theme` 新增取值 `light2`（界面主题下拉 4 项：浅色 / 浅色 2 / 深色 / 跟随系统；`0 light / 1 light2 / 2 dark / 3 auto`）；新增 `AQUA` 调色板与 `Theme.theme2` 开关：窗口/侧栏/卡片浅蓝渐变、Hero/信息条/地图卡片渐变、内容区右上与底部柔和蓝青光晕、地图浅蓝点阵配色；浅色 / 主题 2 / 深色 共用同一套布局几何，仅背景与表面色不同。`XEHN_THEME=dark|light2` 仍可诊断覆盖。
- **各页底边距统一**：日志页卡片、设置页滚动区、关于页滚动区、节点页卡片底边距由 20/15px 收到 8px（`root.height - 105px`），与首页地图底边距一致。
- 验证截图：`target/shots/final-home-light.png`、`final-home-theme2.png`、`new-home-dark.png`、`new-logs-light.png`、`new-settings-light.png`、`new-settings-theme2.png`、`new-theme-dropdown2.png`、`new-logs-theme2.png`、`new-nodes-theme2.png`；英文页 `en-page0..4.png`、`en-home2.png`、`en-nodes2.png`、`en-nodes-sub.png`、`en-submgr2.png`、`en-addmenu.png`、`en-homenode.png`、`en-vpnregion.png`、`switch-zh-to-en.png`。
- 测试：`cargo test --workspace -- --test-threads=1` **35 项全过**（phase3 9 / phase4 1 / phase5 1 / phase7 2 / core 13 / config_golden 2 / sub_golden 2 / sys 5）；新增 `config::tests::tun_config_renders_dual_stack_and_dns_hijack`（TUN 双栈地址 / dns-hijack / listen 渲染断言）；clippy 通过；release `xehn.exe` 18.8 MB（18,819,072 字节）；空闲 WS 32.6 MB（私有 14.6 MB）。

### 已完成（Phase 6c）

- **首页订阅模式真实数据**：`XEHN_SUB_FILE` 加载后，首页胶囊显示当前活动订阅节点（国旗 + 名称 + 延迟/「—」）；节点选择弹窗改为数组驱动（`hn-real-mode/hn-count/hn-names/hn-ccs/hn-ms/hn-errs`，最多展示前 6 个节点，弹窗高度随行数计算），点击行触发 `hn-node-picked(name)` 更新活动节点并同步节点页「使用中」；未测延迟显示「—」而非「0ms」；无订阅时仍为演示 5 行。
- **节点固定切换**：`SubNodeRow` 固定列可点击（`pin-clicked` → `sub-toggle-pin(name)`），真实订阅模式下切换 pinned 后重推行并更新页脚「固定」计数。
- **日志页交互**：
  - 关键字框改为真正的 `TextInput`（`log-query` 双向绑定，`edited` → `logs-query-changed`），app 侧按等级 + 关键字（大小写不敏感、含中文）过滤日志环/演示日志；定时刷新保持当前查询。
  - `复制`：把当前可见日志行（`HH:MM:SS.mmm LEVEL msg`）写入 Windows 剪贴板（`sys::clipboard`，CF_UNICODETEXT）；`导出`：写到 `%LOCALAPPDATA%\XEHN\logs\export-<时间戳>.log` 并记录日志；`清空`：清空内存日志环、刷新列表、按钮回到禁用态（演示日志模式忽略并记录）。
- 截图验证：`target/shots/home-real-sub-popup.png`（真实订阅 6 行 + 胶囊 + 勾选/高亮/「—」）、`target/shots/logs-search.png`（搜索占位与禁用按钮）。

### 已完成（Phase 6b）

- **节点页真实订阅行**（`crates/ui/ui/nodes.slint` + app）：设置 `XEHN_SUB_FILE` 时主线程用同一 `parse_subscription` 解析订阅，把节点映射为界面行（名称、国旗、中文国家名、服务器地址、协议标签 kind、延迟未测显示「—」、固定列、当前使用中行），通过并行数组（`sub-names/ccs/regions/ips/ms/errs/tags/pins/actives`）推给 `NodesPage`；无订阅时仍使用内置 5 行演示数据（`sub-real-mode` 切换）。
- **筛选/排序/选中回调**：地区胶囊（全部/亚洲/欧洲/美洲/大洋洲）、可用、固定、排序切换在真实模式下触发 `sub-filter-changed(region, up, star, sort_name)`，由 app 侧过滤（地区桶按国家码、可用 = 延迟 > 0、固定 = pinned、排序 = 名称不区分大小写）并重推连续行；页脚显示真实统计「共 N 个节点 · 可用 X · 超时 Y · 固定 Z」；点击行触发 `sub-node-picked(name)` 切换「使用中」并记录日志。
- 截图验证：`target/shots/nodes-real-sub.png` —— 8 个真实节点（JP/SG/US/DE/HK/TW/AU、vless/trojan/vmess/hysteria2/ss）在订阅模式表格中正确渲染，首行高亮使用中、页脚统计正确。

### Phase 5b/6a 验收（2026-12-16）

| 项 | 结果 |
|---|---|
| 设置持久化与映射 | `crates/core` 单测 `settings::save_load_roundtrip_and_render_mapping` 通过（往返、默认值、域名拆分、LAN 认证、TUN 映射） |
| 健康守护状态机 | `health::probes_follow_interval_and_threshold_triggers_once` 通过 |
| 设置驱动主题/端口/自动连接 | `target/phase6_e2e.py`：settings.json（theme=dark、auto_connect=true、mixed_port=17890）→ 日志 `theme: dark`、引擎内核端口 17890/19090、自动连接成功（mihomo active）、17890 端口开放；退出后端口关闭 |
| TUN 未提权拒绝 | 同一脚本第二场景：tun_mode=true + auto_connect → 日志 `engine: connect refused: TUN 模式需要管理员权限，请以管理员身份运行`，未启动内核 |

### Phase 5 待继续

- **DNS guard**：本机当前**非管理员**（`IsUserAnAdmin()=False`）；按 Go 设计，改适配器 DNS 需要提权，未提权时跳过并记录日志；实现 `GuardSystemDNS`（`netsh` 设置物理适配器解析器到 TUN 内非本机地址、快照/还原 `dns-guard.json`、恢复后 `LookupHost` 验证失败即回滚、`LeakyIPv6Resolvers` 检测）需要管理员权限实测。
- **TUN**：mihomo TUN（wintun，IPv4+IPv6 双栈 `inet4-address` + `inet6-address` 已在配置生成器就位）需要管理员权限与 wintun；启动前清理残留 TUN 网卡（`pnputil` + 按注册表 `Connection\Name` 判定归属）、`netsh` 改动回读验证。
- **Phase 7 实机验证与回退开关（续）**：
  - 修复 `Engine::new` 中 WARP 覆盖配置同时污染旧出口（`MihomoExit`）的问题：旧出口始终保留基础配置（直连/订阅），`WarpExit` 使用 WARP 配置；`XEHN_WARP_FALLBACK=1` 时 WARP 启动/健康探测失败会自动回退到旧出口（`crates/app/tests/phase7.rs::warp_failure_falls_back_to_legacy_exit` 验证：死端点 127.0.0.1:1 → 回退 mihomo 直连成功并记录「回退到旧出口」）。
  - 实机连接（真实账号 `warpscout-account.json` + mihomo 1.19.33，`target/phase7_live.py`）：**AWG WARP 连接成功**（第 2 次尝试 1842 ms）、**MASQUE WARP 连接成功**（第 1 次尝试 4326 ms，健康探测经混合端口访问 `http://example.com/` 成功）；纯 WG WARP 在本网络两次尝试均 HTTP 502（无 I1 混淆，Go 同样默认 AWG）。

- **仍未完成 / 说明**：
  - DNS guard / TUN 提权实机验证：当前会话非管理员；`sys::dnsguard`（DnsClient 快照/指向 198.18.0.2/还原）、TUN 双栈配置（`inet4-address` + `inet6-address`、`dns-hijack`、`listen`）、未提权门禁与休眠唤醒探测均已实现并有配置单测，真实 TUN 接管 / DNS 无泄漏需管理员会话实测。
  - Phase 7 数据面路径：产品路径为 mihomo 原生 `wireguard`/`amneziawg`/`masque` 出口（与 Go `mihomoProxy` 同构），AWG / MASQUE 实机通过、纯 WG 本网络 502；Phase 1 PoC 的 gotatun/AWG/quinn+h3 仅用于协议验证，未产品化为进程内用户态 TCP/IP 本地代理（需额外用户态网络栈）；`XEHN_WARP_FALLBACK=1` 为回退旧 mihomo 出口的开关。
  - WARP 20 次循环实测：`target/phase7_cycles.py` 两次 20 轮共 39 轮成功（1 轮连续 3 次冷握手均 502 超时），全部轮次无 mihomo 残留；WARP 健康探测已改走 mihomo REST `/proxies/WARP/delay?timeout=`（规避入站 5s 硬上限），`Engine::target_kind()` 修正健康守护探测目标，休眠检测改为 `wait_start` 避免阻塞 connect 误报。
  - `external-controller secret` 与 Go 对齐为双方均不设置。

### 待继续（Phase 4 剩余 → Phase 5+）

- WARP 模式配置生成（`renderClientConfig` + warpscout `mihomoProxy`，随 Phase 7 WARP 栈一起）；订阅节点列表/分组/订阅源管理接入节点页 UI 与设置（当前 UI 仍为演示数据）；订阅刷新异步化与 16 ms 帧预算；geo 下载/自动更新（当前只做校验，缺失时由后续阶段补下载）。

## Phase 5b 实机验证（管理员会话，2026-12-17）

- **双栈 DNS guard 修正**（`crates/sys/src/dnsguard.rs`）：
  - 之前 `Set-DnsClientServerAddress -ServerAddresses 198.18.0.2` 只替换 IPv4，WLAN 的 IPv6 解析器 `fe80::5` 仍在 → IPv6 DNS 旁路（实测确认 cmdlet 无 `-AddressFamily` 参数，v4/v6 分开替换；已修复为单次混合列表同时替换 `198.18.0.2` + `fdfe:dcba:9876::2`）。
  - 快照只保护 `Up` 适配器并记录 `up` 标志（旧快照缺字段默认 true），还原只处理 Up 适配器（退出还原耗时 15s→4s）；设置后回读校验 v4/v6 两族均精确匹配，再执行 `ToSocketAddrs` 域名解析验证（失败回滚并让 connect 失败）。
- **TUN 启动竞态修正**（`crates/core/src/drivers.rs`）：mihomo API `/version` 就绪早于 wintun 适配器与路由 ~1s；`MihomoExit::start` 现在解析生成的 TUN 配置（`tun:` + `device:`）并隐藏等待 `XEHN` 适配器 Up 且持有默认 IPv4 路由（8s 超时）+ 350ms 稳定期，再进入健康探测；失败明确报错而非 502 抖动。
- **实机端到端**（`target/tun_e2e2.py`，真实管理员会话，测试用 helper mihomo 以 MASQUE WARP + `interface-name: WLAN` 充当订阅测试节点）：
  - 适配器：`XEHN` Up，地址 `198.18.0.1/30` + `fdfe:dcba:9876::1/126`；默认路由 `0.0.0.0/0 → 198.18.0.2 XEHN metric 0`、`::/0 → fdfe:dcba:9876::2 XEHN metric 0`。
  - DNS guard：WLAN 与 XEHN 的 IPv4 解析器 = `198.18.0.2`，IPv6 解析器 = `fdfe:dcba:9876::2`；`LookupHost example.org` 验证通过。
  - DNS 泄漏：`example.org` A/AAAA 经 mihomo DoH 解析（日志 `mihomo --> 8.8.8.8:443 using SUB-EXIT[...]`）；直接向 `8.8.8.8:53` 与黑洞 `203.0.113.1:53` 发 UDP 查询均被 TUN `dns-hijack (any:53)` 接管并返回结果；`whoami.ds.akahelp.net` TXT `ip/ecs = 104.28.245.205`（Cloudflare WARP），`www.cloudflare.com/cdn-cgi/trace` → `ip=104.28.245.205 warp=on colo=SJC`（无本地 DNS 泄漏）。
  - 分流：`http://example.com/` 经 TUN 命中 `DomainSuffix(example.com) using DIRECT` 返回 200 真实页面；`https://www.cloudflare.com/cdn-cgi/trace` 命中 `DomainSuffix(www.cloudflare.com) using SUB-EXIT[LocalWarpProxy]` 返回 `warp=on`；mihomo 日志同时出现 IPv4 源 `198.18.0.1` 与 IPv6 源 `fdfe:dcba:9876::1` 的 TUN 连接（双栈路由均生效）。
  - 退出清理：WLAN DNS 还原为 `192.168.5.1` + `fe80::5, fe80::5`；默认路由回到 WLAN；`XEHN` 适配器无残留；无 mihomo/xehn 进程；`dns-guard.json` 已删除；退出后系统 DNS 解析正常。
  - 备注：TUN 连接从发起到 connected 约 10s（DNS guard 的 DnsClient 调用耗时，PowerShell 启动较慢）；退出清理约 4s。
- **真实订阅验证**：用户提供的 Clash 订阅解析 20 节点（10 vless + 10 trojan，全部 CF 优选域名 + WS/TLS）；首节点 SG-vless 当前不可用，JP/HK/SG/US 多数节点 delay 67–190ms。发现健康探测固定 `http://example.com/` 在这些节点上返回 HTTP 400（`gstatic generate_204` 为 204），已按 Go 客户端改为 `http://www.gstatic.com/generate_204`；`XEHN_ACTIVE_PROXY=JP-vless` 连接成功（452ms）。
- **WARP IPv6 端点（参考 usque-app）**：usque-app 使用 `endpoint_v4` / `endpoint_v6`（MASQUE IPv6 为 `2606:4700:102::2:443` 范围），开启 IPv6 时选择 endpoint_v6；Go 客户端因 `2606:4700:d0::/48` 在多数网络被拦截改为按主机路由选池（无 IPv4 才扫 v6）。xehnext 之前 WARP 模式无论 IP 协议都写死 IPv4 默认端点；现 `warpconf` 新增 IPv6 默认端点（MASQUE `2606:4700:102::2:443`、WG/AWG `2606:4700:d0::a29f:c001:2408`）与 `[v6]:port` 解析，`family=v6`（仅 IPv6）且未指定 `XEHN_WARP_ENDPOINT` 时使用 IPv6 端点，双栈仍用 IPv4 anycast 载体（隧道内仍承载 IPv6）。当前网络到 Cloudflare IPv6 WARP 端点的 TCP/UDP 被拦截（`2606:4700:102::2:443` 连接失败），与 Go 注释一致，IPv6 端点实机连通未能在本验证。
- 已知慢点：DNS guard 设置/校验/还原仍走多次 helper 调用（PowerShell 每次约 3–4s）；后续可合并为单脚本优化到 ~1–2s。

## 构建与运行

```powershell
cd D:\work\xhwarp\xehnext
cargo build --release          # 产物 target\release\xehn.exe（约 18.8 MB）
cargo clippy --release --workspace --all-targets -- -D warnings
.\target\release\xehn.exe
```

依赖工具链：`D:\soft\rust`（rustc/cargo 1.100.1，target `stable-x86_64-pc-windows-gnu`）、`D:\soft\w64devkit`（windres/GCC）。

日志：`%LOCALAPPDATA%\XEHN\logs\shell.log`（超过 4 MB 启动时轮转为 `shell.log.1`）。

### 诊断环境变量

| 变量 | 作用 |
|---|---|
| `XEHN_SHELL_DIAG_MS=<ms>` | 运行指定毫秒后自动退出，并记录空闲内存样本 |
| `XEHN_SHELL_HIDDEN=1` | 不显示窗口（测量基础占用） |
| `XEHN_SHELL_NO_TRAY=1` | 不创建托盘图标 |
| `XEHN_SHELL_SIZE=WxH` | 覆盖初始窗口逻辑尺寸 |
| `XEHN_THEME=dark` | 使用深色调色板（默认浅色） |
| `XEHN_START_PAGE=0..4` | 启动页：首页 / 节点 / 日志 / 设置 / 关于 |
| `XEHN_DEMO=connected\|connecting\|idle\|failed` | 演示会话状态（默认 connected） |
| `XEHN_DEMO_POPUP=…` | 打开对应弹窗：`mode`（节点模式）/ `proto` / `sub`（节点页订阅模式）/ `addmenu` / `submgr` / `homesub`（首页订阅模式）/ `homenode` / `vpnregion` / `vpnregion-expanded` / 设置下拉 `theme\|lang\|fontscale\|family\|preset\|rank\|region` |
| `XEHN_DEMO_SETTINGS=openvpn\|allowlan` | 预置设置页开关（显示条件行） |
| `XEHN_DEMO_LOGS=1` | 在日志页填充 8 条演示日志（8 行：6 INFO / 1 WARN / 1 ERROR，可按等级过滤） |
| `XEHN_ENGINE=0` | 即使未设 `XEHN_DEMO` 也强制纯演示模式（不启动引擎线程） |
| `XEHN_AUTO_CONNECT=1` | 启动 600 ms 后自动发送 Connect（诊断/自动化用） |
| `XEHN_CORE_DIR` / `XEHN_WORK_DIR` | 指定 sidecar 目录 / 工作目录（默认见上） |
| `XEHN_GOGC` / `XEHN_GOMEMLIMIT` | 注入 mihomo 的 `GOGC` / `GOMEMLIMIT`（后者默认 `96MiB`） |
| `XEHN_SUB_FILE` | 启动时从该文件加载订阅（YAML/base64/URI 列表）并渲染订阅模式配置；非法时 `connect()` 报错 |
| `XEHN_PROXY_MODE` | 订阅模式路由预设：`global`（默认）/`bypass`/`blacklist`/`custom`/`direct` |
| `XEHN_ACTIVE_PROXY` | 订阅模式的默认前置节点名（默认取第一个节点） |
| `XEHN_NO_SYSPROXY=1` | 连接时不修改 Windows 系统代理（测试/调试用） |
| `XEHN_PROXY_SNAPSHOT` | 覆盖系统代理快照文件路径（默认 `%LOCALAPPDATA%\XEHN\proxy-snapshot.json`） |
| `XEHN_SETTINGS_PATH` | 覆盖设置文件路径（默认 `%LOCALAPPDATA%\XEHN\settings.json`） |
| `XEHN_THEME=dark\|light2` | 诊断/截图时强制深色或主题 2（覆盖 settings.theme） |
| `XEHN_DEMO_LANG_SWITCH_MS=<n>` | 启动 n ms 后切换界面语言（验证运行时本地化） |
| `XEHN_WARP=1` | 启用 WARP 出口；`XEHN_WARP_PROTO=wg\|awg\|masque`（默认 awg）、`XEHN_WARP_ENDPOINT=host:port`、`XEHN_WARP_ACCOUNT` 覆盖账号文件 |
| `XEHN_WARP_FALLBACK=1` | WARP 出口启动/探测失败时回退旧出口（直连/订阅 mihomo） |

### 截图

```powershell
# 1014x632 逻辑窗口 → 2028x1264 PNG（与 user-*.png / short-*.png 效果图同尺寸）
.\tools\shot.ps1 -Out shots\home.png -Size 1014x632 -Theme light -Page 0
# 出口地区弹窗 + 展开（与 vpn-idle-dark.png / vpn-country-dark.png 同几何）
.\tools\shot.ps1 -Out shots\vpn.png -Size 1440x900 -Theme dark -Page 0 -Demo idle -Popup vpnregion
```

注：本机屏幕 2560×1600 @200%，逻辑最大 1280×800；`-Size 1440x900` 时窗口会被屏幕限制为 1280×800（PNG 仍为 2880×1800，右侧/底部留黑）。出口地区弹窗固定在窗口左上锚点，因此与 1440×900 效果图可逐像素对齐（外框物理像素 x=16..843、y=80..541 完全一致）。

## Phase 2 验收结果（release 构建，2026-12-16，2560×1600 @200%）

| 项 | 目标 | 实测 | 结论 |
|---|---|---|---|
| 首帧 | ≤ 200 ms | 窗口显示 10–50 ms（release），事件循环同刻 | 通过 |
| 空载内存（默认 960×600，方案 A） | ≤ 35 MB | 工作集 32.6 MB（私有 14.6 MB，引擎模式空闲）；连接 mihomo 后 32.9 MB | **通过** |
| 空载内存（1440×900 设计画布） | — | 工作集 47.8 MB（私有 30.4 MB） | 参考 |
| 隐藏窗口基础占用 | — | 工作集 18.5 MB（私有 4.8 MB） | 参考 |
| 无白边/闪烁、无系统标题栏 | — | 自绘 34px 标题栏 + 最小化/最大化/关闭实测可用 | 通过 |
| 托盘与任务栏图标 | 正确 | 资源图标 + AppUserModelID + 托盘菜单（显示主窗口/退出） | 通过 |
| 单实例 | 二次启动唤醒 | 第二进程 0.23 s 内退出并激活已有窗口 | 通过 |
| 外观一致 | 与效果图逐页一致 | 1014×632 全套（浅/深）及弹窗逐像素核对，对比图见 `target/shots/cmp-*.png` | 通过 |
| `cargo clippy -- -D warnings` | 通过 | 通过 | 通过 |

### 内存门槛说明（方案 A）

- 隐藏窗口时约 18.5 MB：可执行文件代码页 + 系统 DLL（shell32/dwrite/combase/winit 等）+ Slint 软件渲染初始化。
- 显示 960×600 窗口后增加约 13 MB：窗口像素缓冲（960×600×4 ≈ 2.3 MB）+ Slint 布局/字体/点阵地图图像（约 0.6 MB）等。
- 当前 release 体积 18.8 MB（18,819,072 字节）（Phase 4 起含订阅/配置模块与 rustls）（thin LTO + codegen-units=1 + strip + panic=abort）。
- 曾试过 `opt-level="s"` + fat LTO（工作集仅 −0.6 MB）与 `renderer-femtovg`（工作集 217 MB，已放弃）。
- 相比 Go 版基线 63.5 MB 降低约 50%，按方案 A「空载 ≤ 35 MB（960×600 默认窗口）」验收通过。

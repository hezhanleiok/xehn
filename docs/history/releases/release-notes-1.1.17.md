# XEHN 1.1.17

> 构建时间：2026-11-15（version `1.1.17`，重打包覆盖发布）
> 本次重打包在原 1.1.17（内存/GDI 泄漏修复、空闲降 CPU、出口开关置灰）基础上，
> 重点解决**订阅模式的出口问题**：
> 1. 订阅模式支持 Psiphon / OpenVPN 出口选择（沿用 1.1.16 的修复）；
> 2. 订阅+Psiphon 无法连接的根因修复（回环出口被错误地绕去远程节点）；
> 3. 重连时 underlay 瞬时失败自动重试，出口不再"一次探测失败就判死"；
> 4. Psiphon 出口地区列表**每连接一次更新一次**，不再是固定内置表。
> 内置 mihomo / Psiphon 核心二进制哈希不变；1.1.16 包保持原样未动。

## 校验（重打包）

```
XEHN.1.1.17.zip  SHA256  5eb1dafba4d56785b25a71f65b1da8cd40727ba9eb5206bc001a99096ff35beb
xehn.exe         SHA256  b3489672e2de433b13d72a9889f75134000704460499bf99d87fd0e4ef1d9d01
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 重打包修复 1：订阅模式出口启用

- 订阅模式没有 WARP 隧道，旧逻辑却用"链式协议不可叠加出口"的条件否决出口开关，
  导致订阅模式下 Psiphon / OpenVPN 两个开关都点不动。现改为 `exitOK()`：
  订阅模式恒可用；WARP 链式协议（如 wwarp 双层隧道）仍置灰并写明原因。

## 重打包修复 2：订阅+Psiphon 连接失败根因

- 根因：渲染的 mihomo 配置给 Psiphon 的 `127.0.0.1` SOCKS 出口条目挂了
  `dialer-proxy: <远程节点>` —— 连 127.0.0.1 的请求被绕去远程节点自己的回环，
  永远连不上。这正是 1.1.16 用户日志里赛风出口失败的原因（OpenVPN 出口是真实
  远程中继，挂 dialer-proxy 正确，故可用）。
- 修复：Psiphon 回环条目直连；Psiphon 自身出站改走专用 underlay SOCKS
  （mixed+1），规则 `IN-TYPE,SOCKS,SUB-BASE` + `PROCESS-NAME,psiphon.exe,SUB-BASE`
  让它骑订阅节点并防回环。新增回归测试钉死该配置形状。
- 真机：用户真实订阅节点下订阅+Psiphon 20–24s 连接成功，出口实测可达。

## 重打包修复 3：underlay 瞬时失败重试

- 现象：连接成功后切换出口/地区触发重连时，订阅节点偶发拒绝首次出站
  （冷启动 TLS+WS 握手超过 3s、或短间隔重连被限流），旧代码一次探测失败即判死。
- 修复：订阅+Psiphon 最多 3 次尝试（3s/6s 退避）；永久性错误（端口被占、
  Psiphon 被系统策略拦截）仍立即失败；underlay 探测超时 3s→5s。
- 真机：选地区 US 后热切换 16s 重连成功，出口 167.71.150.157（美国）。

## 重打包修复 4：Psiphon 出口地区动态更新

- 设计：**每连接一次更新一次**，不另设定时器。隧道建立后与 Psiphon 退出后，
  扫描 Psiphon 自己下载的服务器条目（bolt datastore 中明文 `"region":"XX"`），
  归一/去重/排序后原子写入 `psiphon-regions.json`；下拉读取该缓存（mtime 记忆化），
  首次连接前显示内置 12 地区兜底表。
- 为何不用 `AvailableEgressRegions` 通知：实测该通知每次运行只发一次、且早于
  服务器列表下载完成，载荷为空数组，无法作为数据源；通知处理保留为非空载荷的
  补充来源。
- UI：弹窗 13 行 + 滚轮滚动（实测 26–27 国），中英文名 + 国旗；打开时自动滚到
  已选地区；保存的地区若不在最新列表，连接时提示一次并改用自动选择。
- 真机：连接后缓存 26–27 国；弹窗/滚动/选 US 热切换均截图验证。

## 重打包验证（真机 @192 DPI / 200%，隔离 WARP_CLIENT_HOME，用户真实订阅配置）

| 项目 | 结果 |
|---|---|
| 订阅+Psiphon 连接 | 20–24s 成功，出口 IP 实测可达 |
| 订阅+OpenVPN 连接 | 成功（中继 502 时自动换节点），出口 121.184.123.115 · KR |
| 地区列表更新 | 每连接一次写入 26–27 国 |
| 地区弹窗 / 滚动 | 13 行 + 滚轮，中英文名 + 国旗 |
| 选地区热切换 | US 16s 成功，出口 167.71.150.157 |
| WARP+链式协议 | 两出口置灰 + 原因，无法误开 |
| 断开 | 系统代理还原，无残留进程 |
| `go build` / `go test ./...` | 通过（含 4 个地区/配置回归测试） |
| 安装包内容 | 10 条目；不含 account / state / settings / cache.db / config.yaml / vpngate-* / 日志 / psiphon-regions.json |

截图证据：`.uitest/sub117-01-conn-psiphon.png`、`sub117-02-region-popup.png`、
`sub117-03-region-scroll.png`、`sub117-04-conn-openvpn.png`、
`sub117-06-warp-chained.png`、`sub117b-02-us-connected.png`。

## 原 1.1.17 内容：问题与修复

用户反馈：老电脑上内存占用持续上涨、客户端越用越卡，侧栏 logo 消失、导航图标不见、
流量文字重叠，设置里出口开关无法点击，怀疑兼容性有问题。

**基线实测（1.1.16 长时间运行）**：GDI 句柄以约 12.5 个/秒的速度增长直至撞满系统
10000 配额；私有内存约 +0.5MB/s 涨到 ~475MB、工作集 ~516MB；空闲时单核 CPU 占用
~95–100%。GDI 耗尽后 `brush()`/`pen()` 返回 nil，**矢量绘制（logo、图标、开关轨道/
滑块）被静默跳过而文字仍能画出**——这就是"logo 消失、开关看起来点不动"的直接原因。
结论：不是系统兼容性问题，是资源泄漏；按"先基线、后修改"的顺序定位并修复如下。

### 1. 根因修复：walk bufferedPaint 的 GDI/metafile 泄漏

- 根因：walk `customwidget.go` 的 `bufferedPaint` 每帧创建缓冲 Canvas
  （`doNotDispose:true`）却从不释放，其中按需创建的 `measureTextMetafile`
  （文字测量用增强图元文件）**每次重绘泄漏一个**——GDI 句柄 + 内存双重泄漏。
- 修复：将 walk 以 `third_party/walk` 形式内置（go.mod `replace`），在
  `bufferedPaint` 中补一行 `defer buffered.Dispose()`。`Dispose` 在
  `doNotDispose` 时跳过外部 DC 的释放，但会正确释放测量图元文件，行为安全。
  walk 其余部分零改动。
- 效果：GDI 句柄稳定在 ~81–94 不再增长；私有内存稳定 ~59–62MB、工作集
  ~43–47MB，长时间运行不再上涨。logo、导航图标、六边形按钮、信息卡、流量板块
  全部正常渲染，不再出现元素消失/文字重叠。

### 2. 空闲重绘 15fps → 7.5fps（降 CPU，不损失连接性能）

- 首页空闲动画原为每 4 个 tick 重绘一次（~15fps），改为每 8 个 tick（~7.5fps）。
- **连接中/工作态仍保持 60fps**，页面切换动画不变；连接、测速、吞吐路径未动。
- 空闲单核 CPU：基线 ~95–100% → 仅修泄漏 ~43% → 再降帧后 **~24%**（约 4 倍改善）。

### 3. 出口开关：不可用时置灰并写明原因

- Psiphon / OpenVPN 出口开关在不可用场景（链式协议双层隧道、当前核心不支持
  OpenVPN）下，原先无任何提示，看起来像"坏了/点不动"。现在禁用行文字置灰、
  副标题写明原因（如「链式协议（双层隧道）下不可叠加 Psiphon」），点击不生效。
- 可用时开关行为不变，真机验证正常/小窗/最小窗口三档尺寸下均可正常切换。

### 4. 合规与工程

- 内置 walk 随附 LICENSE + AUTHORS（BSD-3-Clause），`THIRD_PARTY_NOTICES.md`
  新增链接库说明并记录这一处本地修复。
- `go build` / `go test ./...` 全部通过；排查期间临时加的单实例旁路已**完全移除**，
  发布二进制中确认不存在。

## 验证（真机 @192 DPI / 200%，隔离 WARP_CLIENT_HOME）

| 项目 | 基线 1.1.16 | 修复后 1.1.17 |
|---|---|---|
| GDI 句柄 | +~12.5/s → 撞满 10000 配额 | 稳定 ~81–94，不增长 |
| 私有内存 | +~0.5MB/s → ~475MB | 稳定 ~59–62MB |
| 工作集 | → ~516MB | 稳定 ~43–47MB |
| 空闲 CPU（单核） | ~95–100% | ~24% |
| 侧栏 logo / 导航图标 | 长时间运行后消失 | 正常渲染 |
| 流量文字 | 重叠 | 正常渲染 |
| 出口开关 | GDI 耗尽后画不出、"点不动" | 正常切换；禁用行置灰+原因 |
| 小窗 / 最小窗口 | — | 渲染与切换均正常 |
| `go build` / `go test ./...` | — | 通过 |
| 安装包内容 | — | 10 个条目，不含 account / state / settings / cache.db / config.yaml / vpngate-* / 日志 |
| 二进制字符串 | — | 含 `1.1.17`；单实例旁路字符串不存在 |

截图证据：`.uitest/fix12-00-home-normal.png`、`fix12-14-psiphon-rowclick.png`、
`diag-03-psiphon-on.png`、`diag-06-exit-small.png`、`diag-07-home-min.png`。

## 分发提醒

请发布本压缩包内的 exact 二进制，**不要重新构建或覆盖**：新哈希会重置 Microsoft 云信誉，
Smart App Control 会在重新索引前拦截。整文件夹拷贝给他人前请先删除
`warpscout-account.json`、`state.json`、`settings.json`、`core\cache.db`、`vpngate-*.json`。

> 本次为按用户要求重打包覆盖发布（2026-11-15）：`XEHN.1.1.17.zip` 已用修复后的新二进制替换，
> 哈希随之更新（见上方校验块），需要 Smart App Control 重新索引后才能放行；`XEHN.1.1.16.zip`
> 保持原样未动。上面的"不要重新构建"提醒针对后续常规分发，本次覆盖是用户明确指令的一次性例外。
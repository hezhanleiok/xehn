# XEHN 1.1.12

> 构建时间：2026-11-13（version `1.1.12`）
> 本版按用户反馈调整首页/侧栏两处显示：侧栏版本号单独一行、状态行只留状态不显示
> 时间；首页连接按钮下方的会话时长字体调大至清晰可读。另附 mihomo / Psiphon
> 官方核心更新调研结论：**本轮不更新两个核心**，内置二进制哈希与 1.1.11 完全一致。

## 校验

```
XEHN.1.1.12.zip  SHA256  acbe9083b7fcaf09ab7c01e810bb7814bc4d01fa459841746cc3cf88930ea604
xehn.exe         SHA256  fa4a165e8627d557f3d85aa815437156673547fe823d86cbd8f846fd810a231a
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 改动

### 1. 侧栏品牌区：版本号单独一行，状态行去时间

- logo 下方居中显示 `XEHN`；版本号（如 `v1.1.12`）改为**单独一行**的胶囊徽标，
  置于 XEHN 正下方；过窄时自动省略号截断，不溢出版心。
- 版本行下方的状态行只显示 `● 已连接` / `● 未连接`，**删除原先跟在状态后面的
  连接时长**（时长统一只在首页按钮下方显示一处）。
- 分隔线/导航起始位置随新行高顺延，导航五行（首页/模式/设置/关于/日志）间距不变。

### 2. 首页连接按钮下方会话时长字体调大

- 等宽时钟字体由 Consolas 10pt 提升到 **16pt**（新增 `fmonoL` 字号档），行高
  18→26（紧凑布局同步调整），200% DPI 下实测清晰可读（截图 `00:02:32`）。
- 仅连接态显示；未连接态按钮下方不显示时钟，行为不变。

## 核心更新调研（本轮不更新）

### mihomo（MetaCubeX/mihomo）

- 内置：`v1.19.33`；官方最新：`v1.19.34`（2026-11-11）。
- v1.19.34 内容：新增 SS 监听多用户、Snell v6、`ss-password` CLI；修复 tun
  auto-route、tfo-go 与 go1.26.9+/1.27.2+ 兼容、SOCKS 域名溢出、HTTP CONNECT
  早到字节、easytier drain、i386 结构体、age 空密钥、ssh close、httpupgrade→ws 等。
- 与本项目路径（WARP WireGuard/MASQUE 隧道 + mixed-port 本地代理 + 订阅探针）
  逐条对照：新增协议/监听特性均不使用；修复项中仅 HTTP CONNECT 早到字节、
  SOCKS 域名溢出与代理稳定性边际相关，收益有限。
- 结论：**不更新**。更新会改变核心 PE 哈希、重置 Smart App Control 云信誉，
  代价大于收益。

### Psiphon（Psiphon-Labs/psiphon-tunnel-core）

- 内置：master 提交 `d5b23279c4d2`（2026-10-05，含 PR#860 竞态修复）。
- 官方最新 tag `v2.0.42` 的分支点早于内置提交（release 分支与 master 分叉）；
  OSSH padding 修复、cipher 随机性修复均早于内置提交，**已包含**。
- 结论：内置版本实际比最新 tag 更新，**无需更新**。

### 将来若更新

需同步 `internal/core/download.go` 的 `defaultVersion` 与
`THIRD_PARTY_NOTICES.md` 的版本/哈希记录，并接受 SAC 重新索引期间的拦截风险。

## 验证（真机 @192 DPI / 200%）

| 项目 | 结果 |
|---|---|
| 侧栏（浅色/深色） | logo → XEHN → 版本胶囊单独一行 → `● 已连接`，无时间 |
| 首页连接态（浅色/深色） | 按钮下方大字号时钟 `00:02:32` / `00:02:36`，清晰可读 |
| 首页未连接态 | 侧栏 `● 未连接`、按钮下方无时钟，无回归 |
| 模式页 / 日志页 | 导航切换与渲染正常（节点列表、国旗、延迟、日志滚动） |
| 连接态渲染方式 | 本地回环桩应答核心 API 模拟会话，未发起真实连接，未触碰用户运行中的实例 |
| `go test ./...` | 通过 |
| 单实例逻辑 | 测试旁路已还原，发布构建恢复「重复启动仅唤起已有窗口」 |
| 安装包内容 | 10 个条目，**不含** account / state / settings / cache.db / config.yaml / vpngate-* / 日志 |
| 内置 WARP 凭据 | 无（pack 护栏扫描通过） |

截图证据：`.uitest/r25-home-connected-light.png`、`.uitest/r26-mode.png`、
`.uitest/r27-logs.png`、`.uitest/r28-home-connected-dark.png`。

## 分发提醒

请发布本压缩包内的 exact 二进制，**不要重新构建或覆盖**：新哈希会重置 Microsoft 云信誉，
Smart App Control 会在重新索引前拦截。整文件夹拷贝给他人前请先删除
`warpscout-account.json`、`state.json`、`settings.json`、`core\cache.db`、`vpngate-*.json`。
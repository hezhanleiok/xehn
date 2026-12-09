# XEHN 1.1.11

> 构建时间：2026-11-13（version `1.1.11`）
> 本版修复订阅模式两个实测问题：节点国家/国旗大面积缺失、每次新启动客户端做
> 延迟测试都弹出 mihomo 核心的 Windows 防火墙网络权限请求；并随包带上此前已验证
> 的测速/选路性能优化（S0/S1，默认行为不变）。

## 校验

```
XEHN.1.1.11.zip  SHA256  36d8ee27cdce1bf610b8b7673fc54d8b91469e52526473176d0133ef322e88e1
xehn.exe         SHA256  7c7c141c42ea8c3477519479000bc2f4b3e5de585e56b6ec39ffad13de6aad12
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 改动

### 1. 修复延迟测试触发 mihomo 防火墙弹窗（每次新启动都弹）

- 根因：mihomo 默认把监听绑到所有网卡（`bind-address: "*"`）。Windows 防火墙
  只对「非回环监听」弹网络权限请求；延迟测试的临时核心此前继承了该默认值，
  于是每次新启动后的首次测试都弹窗。
- 修复：所有渲染出口统一回环-only——主 WARP 配置、主订阅配置、5 处探针配置
  （订阅/运营商出口等）写入 `allow-lan: false` + `bind-address: 127.0.0.1`；
  逐节点国家识别的 SOCKS 监听加 `listen: 127.0.0.1`；OpenVPN 探针配置重写同样
  收敛 bind-address。仅当用户显式开启「允许局域网」时才保留 `bind-address: "*"`。
- 真机证据：捕获 GUI 实测写盘的临时核心配置（`allow-lan: false` /
  `bind-address: 127.0.0.1`）；核心存活期间对 mixed/API 两端口实测
  「127.0.0.1 可连、局域网 IP 不可连」连续 8 次采样全部成立；测试全程桌面
  无防火墙/安全中心警报窗口（全屏截图 + 全窗口标题枚举 0 命中）。

### 2. 修复订阅节点国家/国旗大面积缺失（「—」）

- 根因：国家识别经每个节点的 SOCKS 出口对 `www.cloudflare.com/cdn-cgi/trace`
  做 TLS 追踪；约半数存活出口在该 TLS 握手上停滞 → i/o timeout → 无国旗。
  延迟测试本身（gstatic）不受影响，故出现「有延迟、无国家」。
- 修复：CF 追踪失败后追加 plain-HTTP 兜底 `ip-api.com/json/?fields=status,countryCode`
  （无 TLS，6s 超时），识别结果持久化到 settings，后续测试不重复识别。
- 真机证据：135 节点订阅实测 51 个存活，51/51 全部写入国家码并显示国旗
  （修复前同环境约半数缺失）；用户截图中「—」的 多线-01 / 电信-05 现为
  新加坡旗 + SG。超时/死亡节点无法自报出口，仍诚实显示「—」。

### 3. 随包性能优化（S0/S1，此前已真机验证，默认行为不变）

- S0/S1-2：稳态中位数测速口径 + 多流排序探针，剔除握手尖峰与单流抖动。
- S1-1：端点优选吞吐分档 + `endpoint_rank` 开关（默认开启，可关）。
- S1-4：能力门补齐 `tcp-concurrent` / `unified-delay` / lazy / timeout，
  旧核心自动回退。
- S1-5：`ip_stack` / `congestion_controller` 选项化，默认值不变、能力门回退。

## 验证（真机 @200% DPI）

| 项目 | 结果 |
|---|---|
| 订阅延迟测试 135 节点 | 可用 51 / 超时 84，日志「延迟测试完成: 51/135」 |
| 国家/国旗 | 51/51 存活节点全部有国家码；列表显示日/德/荷/美/新等国旗 |
| 防火墙弹窗 | 多次新启动+测试全程 0 弹窗（全屏截图、窗口枚举） |
| 监听绑定 | 临时核心配置回环-only；loopback 可连 / LAN 不可连 实测成立 |
| `go test ./...` | 通过 |
| 安装包内容 | 10 个条目，**不含** account / state / settings / cache.db / config.yaml / vpngate-* / 日志 |
| 内置 WARP 凭据 | 无（pack 护栏扫描通过） |

## 分发提醒

请发布本压缩包内的 exact 二进制，**不要重新构建或覆盖**：新哈希会重置 Microsoft 云信誉，
Smart App Control 会在重新索引前拦截。整文件夹拷贝给他人前请先删除
`warpscout-account.json`、`state.json`、`settings.json`、`core\cache.db`、`vpngate-*.json`。
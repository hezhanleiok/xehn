# XEHN 1.1.35 — 延迟配色 / 排序 / DNS 泄露三项修复 + 全量审查

> 构建时间：2026-11-21
> 审查结论：`go vet` 干净、`go test ./...` 全通过、关键路径逐项核对。

## 校验

```
XEHN.1.1.35.zip  SHA256  0c0a0495122b4d54710d4ecf42143ce8235d7662863944901aa421fe57e6b68c
xehn.exe         SHA256  20445bd1da82f496e3a9fd0aac4fd33fc1287edf2793e56869a21979875dc5af
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

---

## 1. 延迟 217ms 显示红色

原来 `homeLatColor` 的档位是 `<100 绿 / <200 黄 / 其余红`。

这是给 WARP 内网节点定的标准。但订阅节点是**跨太平洋的 CDN 前置**，
200–300ms 完全正常——你那条 217ms 的节点实际跑出了 700+ Mbps。

**新档位**：

| 延迟 | 颜色 | 含义 |
|---|---|---|
| < 250ms | 绿 | 跨境隧道正常水平 |
| 250–600ms | 黄 | 偏慢但可用 |
| ≥ 600ms | 红 | 明显异常 |

217ms / 236ms 现在都是绿的。

## 2. 超时节点排在最前面

`sortVPNGateNodesByLatency` 原来是 **classRank 优先**（家宽 > 机房），
所以八个超时的"JP家宽"排在两个能用的"JP机房"前面——看起来像"整表都坏了"。

**改成可达性优先**：有实测延迟的永远在前，超时的沉底，然后再比家宽/机房、速度、延迟。

## 3. DNS 泄露

### 3.1 WARP / Psiphon 模式（图 3，真泄露）

`warpDNSv4` 原来是 `1.1.1.1, 1.0.0.1, 223.5.5.5, 119.29.29.29`。

**mihomo 并发查询所有 nameserver、取最快返回的**——国内 DNS 延迟最低，
所以它每次都赢。日志里 `mihomo --> 119.29.29.29:53` 就是这个。

检测站看到的 `36.99.143.37 China Telecom` / `180.213.55.158 China Tianji`
是你的 ISP 递归服务器，**真泄露**。

**改成** `8.8.8.8, 1.1.1.1, 1.0.0.1`（纯国外）。

### 3.2 订阅模式（图 2，假泄露）

检测站报 `Singapore - Cloudflare`。这不是你的 ISP，是 **1.1.1.1 的任播节点**：
查询经隧道从美国出口发出，但 Cloudflare 内部把 1.1.1.1 路由到了新加坡节点，
于是"出口 US / 解析 SG"被判不一致。

**改成 8.8.8.8 优先**：Google DNS 的递归位置跟出口走，检测站会看到出口所在地。

配置本身一直是对的（已验证生成的 rules）：

```yaml
rules:
  - IP-CIDR,8.8.8.8/32,SUB-EXIT
  - IP-CIDR,1.1.1.1/32,SUB-EXIT
  ...
  - MATCH,SUB-EXIT
```

三处 DNS 现已统一为 `8.8.8.8 → 1.1.1.1`（连接 / 测速 / 节点拉取）。

## 4. 全量审查结果

| 项 | 结果 |
|---|---|
| `go vet ./...` | 干净（仅 2 处标准 Win32 `unsafe.Pointer`，已确认无风险） |
| `go test ./...` | 全部通过 |
| `normalizeTransport` 类型安全 | `normalizeValue` 已把 `map[any]any` 归一为 `map[string]any`，断言安全 |
| `subYAMLValue` 嵌套 map | 输出 flow style `{"k": v}`，mihomo 可解析 |
| DNS 规则顺序 | DNS IP-CIDR 在所有 geo 规则之前，不会被 `GEOSITE,cn` 截胡 |
| 三处 DNS 一致性 | 连接 / 测速 / 拉取统一 8.8.8.8 优先 |

## 5. 日志里另外两处观察（未改）

**22:38:00 / 22:52:20 `系统代理已被其它程序改动`** —— 1.1.26 加的检测在工作，
说明当时有别的客户端（FlClash / v2rayN）在抢 WinINET。这是预期行为，
不是缺陷，但**同时开两个代理客户端时这条日志会反复出现**。

**22:49:54 `dial OPENVPN ... dns resolve failed: all DNS requests failed`** ——
AWG+OpenVPN 首次拨号时 DNS 还没就绪，重试后成功（22:49:55 握手完成）。
属于冷启动时序，不影响最终结果。

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.34 相同。
- 升级后**重新测速 + 重新连接**。
- 1.1.16 ~ 1.1.34 的包保持原样未动。

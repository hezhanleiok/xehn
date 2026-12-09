# XEHN 1.1.31 — 订阅节点全部超时（DNS 解析到错的 CDN 边缘）

> 构建时间：2026-11-21
> 你的判断没错：**节点没问题，是我们的解析给了错误 IP**。

## 校验

```
XEHN.1.1.31.zip  SHA256  27513d650b9952d75e5c77fa78e99e1592d33494658ede6b809a8776c5d28b81
xehn.exe         SHA256  fc5569287947fb074b78899579431b2a2344e6abb1499801cb4da5be672c44a2
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 现象

同一个订阅：

| 客户端 | 内核 | 结果 |
|---|---|---|
| v2rayN | Xray | 216ms / 215ms ✓ |
| FlClash | mihomo | 1325ms / 1618ms ✓ |
| 本程序 | mihomo 1.19.33 | **0/2 全部超时** ✗ |

节点是 `VLESS + WS + TLS + client-fingerprint: chrome`，域名挂在 Fastly CDN 上
（`guessable-turnpikes.cdn-content.com` / `fearfully-tilt.cdn-content.com`）。

## 排查过程

**先排除了三个可能的误判**：

1. **字段丢失**？把订阅喂给解析器，`fields=10` 全在——
   `ws-opts` / `servername` / `client-fingerprint: chrome` / `packet-encoding: xudp` 一个不少。
2. **超时太短**？`subDelayTimeoutMS = 5000`，1325ms 的节点绰绰有余。
3. **DNS 完全解析不出来**？不是。国内 DNS 也答了：

```
119.29.29.29  →  146.75.113.242            （单个 Fastly 边缘）
223.5.5.5     →  146.75.113.242
1.1.1.1       →  151.101.1.242 / 65 / 129 / 193   （Fastly 全球任播）
```

**关键实验**：用同样的节点、同样的 mihomo 1.19.33，只把 DNS 从国内换成 1.1.1.1：

```
group delay: {"Kansas City via CDN 1":1349,"Kansas City via CDN 2":1657}
per-proxy:   1349ms / 1657ms  ✓
```

**立刻通了。**

## 根因

**CDN 前端域名是按 SNI 路由的**。国内 DNS 返回的 `146.75.113.242` 确实能建立 TCP
（`Test-NetConnection` 返回 True），但这个边缘节点**不承载该主机名**，
TLS 握手阶段就被拒绝——于是表现为"连上了又断"，客户端记成超时。

v2rayN / FlClash 用的解析器拿到的是 `151.101.x.x`（Fastly 的全球任播地址），
能正常完成 TLS，所以它们有延迟。

## 修复

`proxy-server-nameserver`（负责把**节点域名**解析成 IP）从国内 DNS 改成
**1.1.1.1 → 8.8.8.8 → 119.29.29.29**（国内只作最后兜底）。

两处都改了：

- `subdelay.go` — 延迟测试用的临时核心
- `subconfig.go` — 订阅模式实际连接用的配置

上一版（1.1.30）我只改了 `nameserver`（用户查询），漏了 `proxy-server-nameserver`
（节点域名解析），所以 DNS 泄露修了、节点却还是连不上。

## 验证

- 本地 mihomo 实测：`1.1.1.1` → 1349ms / 1657ms，`119.29.29.29` → 超时
- 解析字段完整性测试：10 个字段全部保留
- `go test ./...` 通过

## 为什么之前"很多人导入就不能用"

他们用的多半也是 CDN 前置的订阅（Cloudflare / Fastly 套的 WS+TLS）。
这类域名对解析器特别敏感：**国内 DNS 经常给出一个"能连但不认这个域名"的边缘 IP**。
换到 1.1.1.1 之后，这一整类订阅都会恢复正常。

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.30 相同。
- 升级后**重新导入或重新测速**即可，不需要重新订阅。
- 如果你的网络屏蔽 1.1.1.1（少数校园网/企业网），配置里仍保留了 119.29.29.29 兜底。
- 1.1.16 ~ 1.1.30 的包保持原样未动。

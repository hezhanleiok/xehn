# 0.2.82：延迟测试「1 秒全超时」的真凶（URL 双重格式化）+ 网页打不开（节点不承载 UDP）

产物：`xehn-0.2.82.apk`（versionCode 85，arm64-v8a）

依据：0.2.81 真机日志（2026-11-28 14:09）。这次两个问题都是**代码 bug**，
并且都在本机用真实订阅复现、修复后验证过。

## 1. 延迟测试：点一下 1 秒内 63 个全部超时

日志里每个节点都是同一句：

```
[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
```

这句话是 mihomo 在「URLTest 报错且 delay=0」时的兜底文案（`hub/route/proxies.go`），
真实错误被它吞了。真正的错误在我们拼 URL 的代码（`engine/subout/speed.go`）：

```go
probe := fmt.Sprintf("%s/proxies/%%s/delay?timeout=%d&url=%s",
    base, ms, url.QueryEscape(probeURL))
u := fmt.Sprintf(probe, url.PathEscape(name))   // ← 第二次格式化
```

第二次 `Sprintf` 把已经转义好的 `%3A` / `%2F` 当成格式动词重新解释：

```
url=https%!A(MISSING)%!F(MISSING)%!F(MISSING)www.gstatic.com%!F(MISSING)generate_204
```

mihomo 拿到这个 url，`urlToMetadata` 直接返回错误 → `delay=0` → 每个节点
**瞬间**失败。所以是「点一下，1 秒内 63 个全部超时」，而不是真的在等网络超时。

修法：用字符串拼接 + `strconv.FormatInt`，不再二次格式化。

### 本机验证（真实订阅、真实实现）

```
XEHN_LIVE=1 go test ./subout/ -run TestLiveSubscriptionDelay
  → 修复后 24/63 有响应（161–1051ms）
```

剩下的 39 个是订阅本身的坏节点，与代码无关：

| 现象 | 例子 | 原因 |
|---|---|---|
| 域名解析空答案 | `freeyx.cloudflare88.eu.org --> []` | 域名已失效 |
| TLS 直接被拒 | `139.162.181.76` / `34.41.139.193` | 不是 Cloudflare 边缘，不承载这个 SNI |
| 10s 超时 | `8.218.208.240` | 节点本身不通 |
| 同一 IP 时好时坏 | `104.18.41.19`（01 通 / 22 不通） | CF Worker 限流 |

新增回归测试 `TestDelayProbeURLNotCorrupted`：断言 mihomo 收到的 `url`
必须和 `DelayProbeURL` 一字不差（旧的二次格式化会让它变成 `%!A(MISSING)…`）。

## 2. 连接成功但所有网页打不开

```
[mihomo] [DNS Server] Exchange ;app.market.xiaomi.com. IN A failed:
         all DNS requests failed, first error: ws closed: 1005
```

这条订阅的 63 个节点是**同一个 Cloudflare Worker 的 63 个入口**（vless+ws），
**不承载 UDP**。把 DNS 查询当 UDP 塞进 WS，服务端直接以 1005 关掉连接 →
每个域名都解析失败 → 「显示已连接、网页全打不开」。

本地实测：把 DNS 改成经节点的 DoH 也不稳 —— 同一个节点回 403 / 502
（Worker 转发 Cloudflare/Google 的 443 会被拒）。

改成 **fake-ip**：

```yaml
dns:
  enable: true
  enhanced-mode: fake-ip
  fake-ip-range: 198.19.0.1/16
  fake-ip-filter: [*.lan, *.local, *.localdomain, *.home.arpa, …]
  nameserver: [1.1.1.1, 8.8.8.8]              # 只给 DIRECT/本地域名用
  proxy-server-nameserver: [1.1.1.1, 8.8.8.8] # 只解析节点自己的域名
```

- App 查 A/AAAA → 直接拿假地址，**不发任何上游查询**；
- App 连假地址 → mihomo 还原成域名交给节点 → **解析发生在出口侧**；
- 只有 DIRECT 域名和 `fake-ip-filter` 里的本地域名才用真实 DNS，且直连
  （不再 `respect-rules`，也就不会再被塞进不承载 UDP 的节点）。

`fake-ip-range` 用 198.19.0.1/16 是为了避开 tun 自己的 198.18.0.1/30。

这也是 Clash for Android / FlClash 的默认形态：安卓上「节点不支持 UDP」非常
常见，fake-ip 是唯一不依赖节点 UDP 的方案。

## 3. 顺带

- 订阅节点域名的并发解析：10 路 / 4s → 16 路 / 3s，总上限 30s → 25s
  （导入订阅的等待时间明显缩短）；
- 新增 `subout/live_delay_test.go`、`live_dns_test.go`、`live_helpers_test.go`：
  只在 `XEHN_LIVE=1` 时跑，直接拿真实订阅在本机起内核、打 `/proxies/{name}/delay`
  和 `/dns/query`，下次排查不用再靠猜。

## 验证（本机已跑）

```
GOTOOLCHAIN=go1.26.10 go build ./...   通过
GOTOOLCHAIN=go1.26.10 go vet ./...     通过
GOTOOLCHAIN=go1.26.10 go test ./...    全通过
  · subout/delay_stream_test.go
      - TestDelayProbeURLNotCorrupted（新增）：URL 不能被 fmt 二次格式化
  · subout/dns_config_test.go
      - 正式内核必须 fake-ip、range 避开 198.18、必须放行 *.lan
      - 不许再出现 respect-rules / 把 1.1.1.1 钉到出口组
  · 真实订阅实测（XEHN_LIVE=1）：延迟 24/63 有响应
gomobile bind                          通过
:app:assembleDebug                     BUILD SUCCESSFUL
产物                                    xehn-0.2.82.apk（versionCode 85）
```

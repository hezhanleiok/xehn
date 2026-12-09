# XEHN 1.1.34 — 真正的根因：URL 导入时 WebSocket 参数被拍平了

> 构建时间：2026-11-21
> 你的 `settings.json` 一打开就看到了问题。

## 校验

```
XEHN.1.1.34.zip  SHA256  9553dd7e0920753b0444a636aee0f514f87cb6c98fe96723c2eb3417e0bd2746
xehn.exe         SHA256  9ba27ef1217a4c2fe865453aa9aa72aceea4cf9fc53f6e59b5b1874939efea8b
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

---

## 你的节点长这样（从 `D:\下载\XEHN.1.1.33\XEHN\settings.json` 读出来的）

```json
{
  "server": "guessable-turnpikes.cdn-content.com",
  "port": 443,
  "network": "ws",
  "path": "/ws",                                        ← 扁平
  "host": "guessable-turnpikes.cdn-content.com",        ← 扁平
  "tls": true,
  "servername": "...",
  "uuid": "...",
  "client-fingerprint": "chrome"
}
```

**`path` 和 `host` 是顶层字段。**

而 mihomo 的 VLESS 只认这个结构：

```yaml
network: ws
ws-opts:
  path: /ws
  headers:
    Host: guessable-turnpikes.cdn-content.com
```

**顶层那两个键它根本不读。** 结果：TCP 连上了、TLS 也握了手，但 **WebSocket 升级请求发不出去**，
CDN 回 `502 Bad Gateway`，或者干脆等到超时。

这就是你日志里那一串：

```
dial SUB-EXIT ... guessable-turnpikes.cdn-content.com:443
connect error: unexpected status: 502 Bad Gateway
```

## 为什么会变成扁平

订阅链接是 `vless://...?type=ws&path=/ws&host=xxx&security=tls&fp=chrome`。

`copyQuery` 把 query 参数逐个搬进节点字段：`type` 正确映射成了 `network`，
但 `path` 和 `host` 原样留在了顶层——**没人把它们折进 `ws-opts`**。

v2rayN / FlClash 自己在解析时做了这层折叠，所以同一个订阅在它们那儿正常。

## 1.1.34 的修复

新增 `normalizeTransport`，在 URL 解析后把扁平键折进嵌套结构：

| 传输 | 折叠结果 |
|---|---|
| `ws` | `ws-opts.path` + `ws-opts.headers.Host` |
| `grpc` | `grpc-opts.grpc-service-name` |
| `h2` / `http` | `h2-opts.path` + `h2-opts.host[]` |

折叠后删除顶层的 `path` / `host`，避免留下 mihomo 会误读的残键。

## 实测

**修复前**（你的 1.1.33）：`0/2 个有响应`

**修复后**（同一台机器、同一个 mihomo 1.19.33、同样的 URL 格式节点）：

```
parsed 2
probe group ok: 2/2 answered
延迟测试完成：2/2 个有响应
MS = {Kansas City via CDN 1: 272, Kansas City via CDN 2: 226}
```

连接侧也验证了生成的 YAML：

```yaml
proxies:
  - name: "Kansas City via CDN 1"
    type: "vless"
    network: "ws"
    ws-opts: {"headers": {"Host": "guessable-turnpikes.cdn-content.com"}, "path": "/ws"}
```

## 为什么"很多小伙伴导入就不能用"

**所有通过 `vless://` / `vmess://` / `trojan://` 链接导入、且走 WebSocket 的节点都受影响**——
而这恰好是套 CDN 的机场最常见的形式。不是个别节点的问题。

之前几版我一直在 DNS 上找原因，方向错了：DNS 确实也有问题（1.1.31~1.1.33 修的那些），
但**真正让 WebSocket 节点全灭的是这个字段折叠**。

## 新增测试

- `TestVLESSWSURLNormalized` — 解析 `vless://...?type=ws&path=...&host=...`，
  断言 `ws-opts` 存在、顶层 `path`/`host` 已删除
- 端到端：用两个 URL 格式节点跑完整测速，断言 `2/2`

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.33 相同。
- **升级后请重新导入订阅**（旧的扁平字段已经存进 settings.json，重新导入才会重写）。
- 1.1.16 ~ 1.1.33 的包保持原样未动。

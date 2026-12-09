# XEHN 1.1.58 — 规则下载不再走 GitHub 直连

你指出的问题成立：原来的下载地址就是 `github.com` 直连，而且**即使客户端连着，
下载也不走代理**。这一版把它彻底改掉。

---

## 1. 原来的问题

```
geoDataTagURL = "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/"
```

两个问题叠在一起：

1. **GitHub 直连**。国内经常连不上，`releases/download` 还会再跳一次域名，
   失败率更高。
2. **不走代理**。Go 的 `http.Client` 只读环境变量里的 `HTTP_PROXY`，
   **不读 Windows 的系统代理**。所以即使你已经连上了隧道，下载依然是从物理网卡
   直接发出去 —— 该失败还是失败。

## 2. 现在用哪些源（全部实测过）

| 源 | 实测结果 |
|---|---|
| `cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/` | **geosite 4.4 MB / geoip 8.5 MB，各约 1 秒下完** |
| `fastly.jsdelivr.net/...` | 可用 |
| `ghproxy.net` | 206，真实字节 |
| `gh-proxy.com` | 206，真实字节 |
| `github.com` 直连 | 最后兜底 |

**jsDelivr 是关键**：它直接服务仓库的 `release` 分支，**请求路径里根本没有
github.com**，所以国内直连就能下 —— 不需要先连代理。

我另外测了 `ghfast.top`、`gh.llkk.cc`、`hub.gitmirror.com`、`github.moeyy.xyz`、
`ghproxy.cc`、`ghp.ci`、`gh-proxy.org` 等 8 个常见镜像，**当前全部不可用**，
已经剔除，没有写进列表。

## 3. 已连接时真的走代理了

新增 `GeoHTTPClient(proxyAddr)`：把当前会话的 mixed port 设成 Transport 的代理。

这样「先连接，再更新」才真正成立 —— 之前那句话是错的，因为代码从来没读过系统代理。

## 4. 全部失败时的提示

下载失败会弹一个框：

> 规则数据下载失败：所有下载源都不可达。
>
> 请先连接任意协议（WARP / 订阅 / Psiphon 均可），连接成功后回到
> 「设置 → 分流」，重新选择一次「绕过大陆」—— 下载会自动走当前代理完成。

## 5. 顺带修掉的两个坑

**① 自动检查永远不会触发**

jsDelivr 的 HEAD 只返回 `Content-Length`，没有 ETag 和 Last-Modified。旧逻辑判断
「发布端未提供版本标识」就直接跳过 —— 等于**根本没有自动更新**。
现在用 `Content-Length` 作为主键，ETag 有则再比一次。

**② 每次启动都重下 13 MB**

不同 CDN 对同一个文件的校验值不同。如果不记录「上次用的是哪个源」，每次换源都会
被当成「有新版本」。现在把源记进 `geo-auto.json`，下次优先用同一个源比较。

---

## 验证方式

1. **不连接**，设置里选「绕过大陆」：日志应出现
   `下载 geosite.dat（jsDelivr）…` 并在几秒内完成。
2. **连接后**再触发一次更新：日志首行应是
   `规则下载经当前代理 127.0.0.1:7890（连接中）`。
3. 把网络断开再触发：应弹出上面那个提示框，而不是只留一行红字。

# 0.2.85 发布说明

## 版本信息

| 项 | 值 |
|---|---|
| 文件 | `release/xehn-0.2.85.apk` |
| 大小 | 93,787,267 字节（89.4 MB） |
| versionCode | 88 |
| versionName | 0.2.85 |
| SHA256 | `160613b7377b053461a54fd63f34117f5cf8a577158b3f45bc2d59546975141d` |
| 引擎 | `app/libs/engine.aar` 30.09 MB，含 `wsHeaderValue` / `setWSHeader` |

## 修了什么

**一个 bug，两个症状**：订阅延迟测试 16/20 超时；连上后过一会上下行归 0、
网页全打不开。

根因是 `ws-opts.headers` 里同时有 `host`（订阅原文，小写）和 `Host`（我们补的），
其中 `Host` 的值是伪装域名。mihomo 用 `http.Header.Add` 灌进去，两个键归一化成
同一个，取值看 `range` map 的随机顺序 —— 实测 87.9% 抽到伪装域名，Cloudflare
回 403。

详细根因、验证数据见 [`release-0.2.85.md`](release-0.2.85.md) 与
[`pitfalls.md`](pitfalls.md) 第 54 节。

## 实测效果（本机，同一条订阅）

| 指标 | 修复前 | 修复后 |
|---|---|---|
| 延迟测试通过 | 0/6（前三轮）→ 曾 3/20 | **20/20** |
| 最低延迟 | — | **78ms**（HK-trojan 2） |
| 延迟区间 | — | 78ms ~ 1952ms |
| 真实流量（10 次新建连接） | 断续 403 | **10/10 成功** |

## 变更文件

| 文件 | 改动 |
|---|---|
| `engine/subout/subscription.go` | `patchTLSHost` 改大小写不敏感；补值优先 `servername`；新增 `wsHeaderValue` / `setWSHeader`；`normalizeTransport` 同步 |
| `engine/subout/ws_host_test.go` | 新增 6 条测试（含双键随机性的反证） |
| `engine/subout/live_traffic_test.go` | 新增真实流量验证（10 次强制新建连接） |
| `app/build.gradle.kts` | versionCode 88 / versionName 0.2.85 |

## 测试

```
go vet ./...        clean
go test ./...       113 个用例全绿
XEHN_LIVE=1 go test ./subout/ -run TestLiveSubscriptionDelay   20/20
XEHN_LIVE=1 go test ./subout/ -run TestLiveRealTraffic         10/10
```

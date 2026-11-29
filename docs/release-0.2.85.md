# 0.2.85 修复说明：延迟测试 16/20 超时、连上后上下行归 0

## 现象

用户在 0.2.84(87) 真机上用一条订阅（20 个 `vless + ws + tls` 节点）报告两件事：

1. **只有 3 个节点有延迟，其余全部超时**。同一条订阅在电脑版 Clash 上
   「20 个节点有一两个不通，全部都通，最关键是延迟低」。
2. 连上延迟最低那个节点后「刚开始上传下载有数据，过一会都变成 0 了，
   所有网页无法打开」。手动换节点能连上、能打开网页，但速度比较慢。

日志（`xhwarp-log-20261129-010031.txt`）里对应的两行：

```
[TCP] dial 订阅出口 (match Match/) ... --> www.gstatic.com:80
  error: failed to dial WebSocket: unexpected status: 403 Forbidden

An error occurred in the delay test
```

## 结论

**两个现象是同一个根因，而且跟网络、跟节点、跟服务器都无关。**

`ws-opts.headers` 里同时存在 `host` 和 `Host` 两个键，取值随机。

## 根因

这条订阅的节点长这样（20 个节点，`host` 全是小写）：

```yaml
- name: SG-vless
  type: vless
  server: mfa.gov.ua              # 伪装域名，解析到 Cloudflare 边缘 IP
  port: 443
  tls: true
  servername: abc.zey.kdns.fr     # 真实后端
  network: ws
  ws-opts:
    path: /?ed=2560
    headers:
      host: abc.zey.kdns.fr       # 小写
  skip-cert-verify: true
```

`ResolveNodeServers` 会把 `server` 从域名换成 IP（避免 mihomo 在 tun 里
自己查 DNS 查不到），换完调用 `patchTLSHost(p, server)` 把原域名补回
SNI / Host 头。它当时是这样写的：

```go
if v, _ := hdr["Host"].(string); strings.TrimSpace(v) == "" {
    hdr["Host"] = host      // host = server 的原域名 = mfa.gov.ua
}
```

只查大写 `Host`，而订阅里是小写 `host` → 判定「没配置」→ 补一个大写键，
值还是伪装域名。于是节点变成：

```json
{"headers":{"Host":"mfa.gov.ua","host":"abc.zey.kdns.fr"}}
                        ↑ 伪装域名            ↑ 真实后端
```

mihomo 读这个 map 的方式（`adapter/outbound/vless.go:172`）：

```go
if len(v.option.WSOpts.Headers) != 0 {
    for key, value := range v.option.WSOpts.Headers {
        wsOpts.Headers.Add(key, value)     // http.Header.Add
    }
}
```

`http.Header.Add` 按 `textproto.CanonicalMIMEHeaderKey` 归一化键名，
`Host` 和 `host` 会落到**同一个 key**，值变成 `[]string` 的两个元素。
之后 `websocket.go:398` 取的是：

```go
if host := request.Header.Get("Host"); host != "" {
    request.Host = host        // Get 返回 slice[0]
}
```

`slice[0]` 是谁，取决于 **`range` 遍历 map 的顺序 —— Go 故意把它做成随机的**。
本机 2 万次采样：

```
正确（abc.zey.kdns.fr）    606 次
错误（mfa.gov.ua）        4394 次    87.9%
```

Host 头是伪装域名时，Cloudflare 找不到对应后端，WS 升级直接 403。

### 为什么表现为「三个节点通」而不是「全不通」

每个节点在延迟测试时独立抽一次签。87.9% 的失败率意味着 20 个节点里期望
**2.4 个**能通 —— 用户看到 3 个。这不是巧合。

### 为什么表现为「先有数据，过一会归 0」

抽签是**每次新建连接**都做的（`StreamConnContext` 每次拨号都重新
`Headers.Add`）。所以第一批连接里侥幸抽对的把页面骨架拉下来了，上下行
数字动起来；后续资源、后续请求逐个抽错，全部 403，数字就停在 0，
所有网页都打不开。换节点等于重新开局,又能侥幸跑一小会 —— 用户说「换节点后
可以连接可以打开网页但是速度比较慢」正是这个。速度慢是因为大部分请求
在 403 后重试。

## 修法

`subscription.go`：

```go
// 大小写不敏感地取 header 值
func wsHeaderValue(hdr map[string]any, key string) string {
    for k, v := range hdr {
        if strings.EqualFold(k, key) {
            s, _ := v.(string)
            if s = strings.TrimSpace(s); s != "" {
                return s
            }
        }
    }
    return ""
}

// 大小写不敏感地写，复用已存在的键名
func setWSHeader(hdr map[string]any, key, val string) {
    for k, v := range hdr {
        if strings.EqualFold(k, key) {
            if s, _ := v.(string); strings.TrimSpace(s) != "" {
                return
            }
            hdr[k] = val
            return
        }
    }
    hdr[key] = val
}
```

`patchTLSHost` 改成「已有 host 头就不动」，并且补值时**优先 `servername`**：

```go
if wsHeaderValue(hdr, "Host") == "" {
    fallback := existingServerName   // 真实后端
    if fallback == "" {
        fallback = host              // 订阅连 servername 都没配时才退回
    }
    setWSHeader(hdr, "Host", fallback)
}
```

为什么补值也要改：对 CDN 反代节点来说 `server` 就是**伪装域名**，
拿它当 Host 本来就是错的。mihomo 自己在 TLS 分支里也是用
`Headers.Get("Host")` 兜底当 SNI（`vless.go:180`），两者本就该一致。
只有订阅两个都没配（非 CDN 直连节点）时才该用原域名。

`normalizeTransport` 里的扁平 `host` 折叠同样改成大小写不敏感，
否则它也会造出重复键。

## 验证

同一条订阅、本机起临时内核、跑真实实现（`MeasureNodeDelaysStreamWith`）：

修复前

```
SG-vless     104.18.38.47    超时 An error occurred in the delay test
HK-vless     172.64.229.66   超时 An error occurred in the delay test
...（6 个全超时）
结果：0/6 有响应
```

修复后

```
SG-vless         104.18.38.47      498ms
HK-vless         172.64.229.66     106ms
SG-vless 2       104.18.40.152     478ms
JP-vless         104.18.33.45      310ms
US-vless         104.19.138.213    307ms
KR-vless         172.64.145.93     359ms
HK-vless 2       172.64.229.173    111ms
JP-vless 2       172.64.149.209    287ms
TW-vless         104.18.39.218     439ms
HK-vless 3       104.18.42.54     1952ms
SG-trojan        104.18.38.47      485ms
HK-trojan        172.64.229.66     176ms
SG-trojan 2      104.18.40.152     496ms
JP-trojan        104.18.33.45      165ms
US-trojan        104.19.138.213    315ms
KR-trojan        172.64.145.93     247ms
HK-trojan 2      172.64.229.173     78ms
JP-trojan 2      172.64.149.209    287ms
TW-trojan        104.18.39.218     204ms
HK-trojan 3      104.18.42.54      484ms
结果：20/20 有响应
```

真实流量验证（挑延迟最低节点切组，连续 10 次强制新建连接）：

```
最快节点：HK-vless 2 84ms
  第  1 次 HTTP=204
  ...
  第 10 次 HTTP=204
结果：10/10 次真实请求成功
```

## 新增测试

`subout/ws_host_test.go`（6 条）与 `subout/live_traffic_test.go`（真机链路）：

| 测试 | 钉住什么 |
|---|---|
| `TestPatchTLSHostKeepsSingleHostHeader` | 四种订阅写法下，headers 里 host 键只能有 1 个 |
| `TestPatchTLSHostSurvivesMihomoHeaderAdd` | 复刻 mihomo 的 `Add` 后 `Get("Host")` 必须是真实后端，且 Values 只有 1 个 |
| `TestWSHeaderValueCaseInsensitive` | `HOST` / 带空白 / 纯空白 都要正确处理 |
| `TestSetWSHeaderReusesExistingKey` | 复用已有小写键名；不覆盖订阅显式配置 |
| `TestNormalizeTransportNoDuplicateHost` | 扁平 `host` 折叠时不与嵌套的 `host` 撞车，且嵌套优先 |
| `TestDuplicateHostHeaderIsNondeterministic` | 反证：双键必然随机（两个结果都要出现过） |

`go test ./...` 共 113 个用例全绿，`go vet ./...` 干净。

## 用户可见变化

- 订阅延迟测试从「只有几个有延迟」变成「几乎全部有延迟」，数值与电脑版
  Clash 同一量级（最快可以到 78ms）。
- 连上之后不会再用一会儿就归 0。以前那种「换节点能救一下」的现象会消失，
  因为不再需要靠重开来重新抽签。

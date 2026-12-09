# XEHN 1.1.46 — TUN 模式下的 DNS 泄漏（默认解析器选错了）

## 一句话

TUN + WARP 单层时，**不属于 geosite 任何分类的域名**被国内解析器明文解析，
查询带着你家宽带的源地址出去了。现在默认解析器改成加密并固定在出口上。

## 怎么发现的

TUN 下系统解析器已经指向 `198.18.0.2`，裸 UDP 53 确实被 `dns-hijack` 拦住——
这部分本来就是好的。泄漏发生在 **mihomo 内部**。

用 Akamai 的权威回显取证（查 `whoami.ds.akahelp.net` 的 TXT）：

```
修复前:  "ns" "123.161.62.177"        ← 家用宽带地址
         "ecs" "171.11.145.0/24"      ← 河南移动
修复后:  "ip" "104.28.213.175"        ← WARP 出口
         "ecs" "104.28.213.0/24"      ← WARP 网段
```

同一时刻会话出口是 `104.28.245.200`，所以修复前那个答案来自**本机**，不是隧道。

## 根因

`nameserver-policy` **没有 catch-all 语义**：只写了 `geosite:cn` 和
`geosite:geolocation-!cn` 两条策略。于是：

```
不在任何 geosite 分类里的域名
        ↓
落到 nameserver 默认列表
        ↓
默认列表 = 223.5.5.5 / 119.29.29.29（国内明文）
        ↓
查询从本机发出 = 泄漏
```

用随机子域名复测确认：查 `xxx.akahelp.net` 时日志里**只有**
`223.5.5.5 using DIRECT` 和 `119.29.29.29 using DIRECT`，没有任何一条走 WARP。

这个错误是**上一版修另一个问题时引入的**：为了让国内站点不再绕远路，
bypass 模式把默认解析器换成了国内那对，只想到「国内域名要国内解析」，
没想到「没被分类的域名会掉进同一个坑」。

## 改法

split 模式下 `nameserver` 默认改为**境外 DoH + 固定出口**，国内域名交给 policy：

```go
defaultList := cn
if split && dnsLeakProtected(opts) {
    if intl := foreignDoH(opts, egress); intl != "" {
        defaultList = []string{intl}
    }
}
if len(defaultList) == 0 {
    defaultList = dns
}
```

渲染结果从：

```yaml
nameserver:
  - 223.5.5.5
  - 119.29.29.29
```

变成：

```yaml
nameserver:
  - https://8.8.8.8/dns-query#WARP
nameserver-policy:
  "geosite:cn": 223.5.5.5
  "geosite:geolocation-!cn": "https://8.8.8.8/dns-query#WARP"
```

## 速度没有牺牲

国内域名仍然走国内解析器，实测：

| 域名 | 耗时 | 解析结果 |
|---|---|---|
| www.baidu.com | 113ms | 124.237.178.35（河北电信） |
| www.qq.com | 115ms | 42.81.201.239（腾讯云） |
| www.taobao.com | 111ms | 1.195.203.74（移动） |

全是国内 CDN 地址，没有绕到境外。

## 一并修复

**订阅模式的 `proxy-server-nameserver` 泄漏。** 这个列表 mihomo 是关掉
`respectRules` 解析的，等于从本机直接发明文 UDP 53。订阅模式会把解析器列表
改写成纯境外（防止国内解析器把 CDN 前端域名答成 502），于是渲染出了：

```yaml
proxy-server-nameserver:
  - 8.8.8.8      ← 直连泄漏
  - 1.1.1.1
```

实测一个会话里 `8.8.8.8:53 using DIRECT` ×3 加 `1.1.1.1:53 using DIRECT` ×3，
共 **6 条**。现在 `hasDomesticResolver()` 兜底：列表里没有一条国内解析器就整体
换成 `defaultDomesticDNS`。修复后同样场景明文直连境外 = **0 条**。

## 测试

- `TestBypassDNSResolvesDomesticLocally` 的断言方向**原来是反的**（它要求默认
  必须是国内解析器，而那正是泄漏源），已改为「默认必须是带出口的 DoH、
  绝不能是国内明文」。
- 新增 `TestProxyServerResolverNeverForeign`（3 个 case）。
- 两个都做了反向验证：把旧逻辑放回去立刻变红，并复现出实测那份配置。

## 六种组合的实测结论（系统代理模式，无 TUN）

| 组合 | 明文53 出口/直连 | 泄漏 |
|---|---|---|
| 单 WARP | 150 / 27 | 无 |
| 单 WARP + 赛风 | 0 / 0 | 无 |
| 单 WARP + OpenVPN | 0 / 0 | 无 |
| 订阅 | 0 / 0（修前 6 条直连） | 修前有 |
| 订阅 + 赛风 | 0 / 0 | 无 |
| 订阅 + OpenVPN | 0 / 0 | 无 |

单 WARP 那 27 条直连全是 `223.5.5.5` / `119.29.29.29`，bypass 模式按设计解析
国内域名，不算泄漏。

## 升级提示

**如果你之前用 TUN 模式连过，建议升级后重连一次。** 旧版本的默认解析器是
国内那对，未分类域名一直在本机解析。

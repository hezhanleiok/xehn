# XEHN 1.1.41 — 绕过大陆的 DNS 分层

## 症状

TUN + Psiphon 出口 + 「绕过大陆」：

- 国内站点延迟 2000–2900 ms，国外站点同样 2100–2900 ms；
- DNS 泄露检测报「2/8 台解析器与出口国家不符」，其中
  `219.150.188.233 China - Chinanet` 出现 2 次、`219.150.188.153` 1 次。

分流规则本身是好的：站点测试里国内 17 个站点看到的出口是
`171.111.148.204 中国 Henan`，国外 48 个站点是 `132.42.200.31 新加坡`。
`core.log` 里也能看到 `match GeoSite(cn) using DIRECT` 和
`match GeoSite(geolocation-!cn) using PSIPHON`。问题不在规则，在 DNS。

## 根因

渲染出的 `dns:` 段是这样的：

```yaml
nameserver:
  - 8.8.8.8
  - 1.1.1.1
  - 1.0.0.1
nameserver-policy:
  "geosite:geolocation-!cn": 8.8.8.8
```

`domesticDNS()` 在默认列表里找不到国内解析器，返回空字符串，于是
`"geosite:cn"` 那条策略**根本没有生成**。这带来两个后果：

1. **所有域名都去问 8.8.8.8。** 而规则里有
   `IP-CIDR,8.8.8.8/32,PSIPHON`、`1.1.1.1/32,PSIPHON`、`1.0.0.1/32,PSIPHON`，
   `respect-rules: true` 让解析请求也走规则 → 每一次域名解析都要付一次
   **隧道往返**。国内域名也要付，所以国内站点和国外站点一样慢。
2. **明文 UDP 53 在国内不可靠。** 实测本机：向 `8.8.8.8` 查 `www.baidu.com`
   直接超时（黑洞），查 `www.google.com` 却在 **25 ms** 就「答」了——那是运营商
   劫持后的假应答，正是泄露检测里的河南电信。`1.1.1.1` 查百度要 141 ms。

所以「国内延迟高」和「DNS 泄露」是同一个缺口的两个表现，不是两个问题。

## 改了什么

DNS 段按目的地分层：

```yaml
dns:
  enable: true
  respect-rules: true
  default-nameserver:          # 引导用，只接受纯 IP
    - 223.5.5.5
    - 119.29.29.29
  proxy-server-nameserver:     # 代理服务器域名走国内解析
    - 223.5.5.5
    - 119.29.29.29
  nameserver:                  # 默认（国内域名）
    - 223.5.5.5
    - 119.29.29.29
  nameserver-policy:
    "geosite:cn": 223.5.5.5
    "geosite:geolocation-!cn": "https://8.8.8.8/dns-query#PSIPHON"
```

要点：

- **国内域名走国内解析器，直连**。`223.5.5.5` 命中 `GEOIP,CN,DIRECT`，
  不进隧道，实测 24–25 ms。
- **国外域名用 DoH，并用 `#PSIPHON` 钉在出口分组上**。不加这个后缀，
  mihomo 会从本机拨解析器——那就是泄露本身。用 DoH 而不是明文 UDP，
  是因为 SOCKS5 出口通常没有 UDP ASSOCIATE，而 DoH 走 TCP 443 一定能过。
- **出口死掉时解析失败而不是回退直连**。实测把出口换成死代理后，
  `www.google.com` 返回空答案（1–2 ms），没有偷偷走本地解析器。
- **用户自己配的 DNS 不被覆盖**：`dns_custom` 非空时按用户的选择来；
  只配了国外解析器时也不会凭空塞一个国内解析器，但国外那一半仍然钉出口。
- 连接日志新增字段，以后排查直接看这一行：

```
[connect] preset=bypass tun=true device=XEHN-72a142 dns=split(cn=223.5.5.5 intl=https://8.8.8.8/dns-query #PSIPHON)
```

## 验证

- 用真实账号和真实设置渲染整份配置，`mihomo -t` 通过，日志确认两条策略都加载：
  `Finished initial GeoSite rule cn => dns.nameserver-policy, records: 110177`
  和 `geolocation-!cn => dns.nameserver-policy, records: 27422`。
- 运行时对照（关 TUN、同端口口径）：

| 查询 | 修复前 | 修复后 |
|---|---|---|
| `www.baidu.com` | 85 ms（8.8.8.8 超时后换 1.1.1.1） | 24 ms |
| `www.qq.com` | 87 ms | 25 ms |
| `www.google.com` | 27 ms（劫持应答） | 2 ms，0 答案（钉出口，出口死则失败） |

- 新增 4 个测试：默认列表必须出国内解析器、显式配置不被覆盖、
  国外策略必须带 `#分组`、各模式的分组名映射。旧的 bypass 渲染断言同步更新。
- `go test ./...` 通过。`instance_handoff_windows_test.go` 的两个用例在客户端
  运行时会失败——那是全局互斥体被正在运行的实例占着，关掉客户端即通过。

## 如果延迟还是高

先看 `core.log` 里 DNS 的去向：

```
[UDP] mihomo --> 223.5.5.5:53 match GeoIP(cn) using DIRECT
```

出现这一行说明国内解析已经不走隧道。如果国内站点仍然慢，下一个怀疑对象是
TUN 栈：启动前 `set WARP_TUN_STACK=system` 再开客户端，对比默认的 `gvisor`。

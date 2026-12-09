# XEHN 1.1.30 — DNS 泄露排查与修复

> 构建时间：2026-11-21
> 结论：**4 种是真泄露（已修），1 种是假泄露（改不了，也不该改）**。

## 校验

```
XEHN.1.1.30.zip  SHA256  97aa1222c3de97840c08c3f3f829951e53136889df26fee346254eafa1272f6b
xehn.exe         SHA256  e50aca2158e2b6ef9458799a47aaffbf16915adc1517367d79fa3211608f6a47
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

---

## 六张图的判定

| # | 模式 | DNS 解析器（检测站看到） | 出口 | 判定 |
|---|---|---|---|---|
| 1 | WARP，无出口 | Cloudflare 162.158.x（SG）+ 阿里云 SG | China（WARP 104.28.x） | **假泄露** |
| 2 | 订阅，无出口 | 电信 36.99.143.37 | United States | **真泄露** |
| 3 | 订阅 + Psiphon | 电信 36.99.143.37 | Singapore | **真泄露** |
| 4 | 订阅 + OpenVPN | Cloudflare JP 141.101.93.170 | Japan | 无泄露 ✓ |
| 5 | WARP + OpenVPN | Cloudflare JP 172.69.x | Japan | 无泄露 ✓ |
| 6 | WARP + Psiphon | 电信 123.161.62.177 / 联通 49.7.71.150 | Singapore | **真泄露** |

## 为什么 4/5（OpenVPN）不泄露

日志里的区别很清楚：

```
OpenVPN 模式：  [UDP] mihomo --> 1.0.0.1:53 match IPCIDR(1.0.0.1/32) using OPENVPN[OpenVPN Exit]
其他模式：      [UDP] mihomo --> 1.0.0.1:53 doesn't match any rule using DIRECT
```

OpenVPN 出口时，解析器地址被 `IP-CIDR` 规则钉到了出口，查询走隧道。
其他模式没有这条规则 —— 这就是要修的东西。

## 根因（两个）

### 根因 1：默认解析器顺序反了

```go
// 改前
warpDNSv4 = "223.5.5.5, 119.29.29.29, 1.1.1.1, 1.0.0.1"
```

mihomo 会问**第一个可达的**解析器。国内 DNS 排在前面 → 只要它通，**所有查询都走国内**，
不管隧道出口在哪。检测站看到的自然是 China Telecom。

**修复**：

```go
// 改后
warpDNSv4 = "1.1.1.1, 1.0.0.1, 223.5.5.5, 119.29.29.29"
```

国外解析器在前（经隧道），国内两个保留作 fallback。
`modeBypass`（绕过大陆）仍然通过 `nameserver-policy` 给 CN 域名单独走国内解析器，速度不受影响。

### 根因 2：订阅模式完全没做 DNS 保护

`subconfig.go` 的订阅渲染是另一套，写的是：

```yaml
dns:
  enable: true
  nameserver:
    - 119.29.29.29     # 腾讯，国内
    - 223.5.5.5        # 阿里，国内
  proxy-server-nameserver:
    - 119.29.29.29
    - 223.5.5.5
```

**没有 `respect-rules`，没有任何 IP-CIDR 规则** → 解析请求绕过规则集，直接从本机发到国内 DNS。
出口在美国/新加坡，DNS 在中国 —— 这是**货真价实的泄露**，图 2、图 3 就是它。

**修复**：

```yaml
dns:
  enable: true
  respect-rules: true
  nameserver:
    - 1.1.1.1
    - 8.8.8.8
  proxy-server-nameserver:
    - 119.29.29.29     # 只用来解析节点域名，不承载用户查询
    - 223.5.5.5
rules:
  - IP-CIDR,1.1.1.1/32,<节点名>
  - IP-CIDR,8.8.8.8/32,<节点名>
  - MATCH,<节点名>
```

## 图 1 为什么是假泄露

WARP 的出口 `104.28.213.204` 和 DNS 服务器 `162.158.158.85` **都在 Cloudflare 网络内**：

- `104.28.x` 是 Cloudflare WARP 分配给客户端的出口地址，注册地标 CN（中国优化线路）
- `162.158.x` 是 Cloudflare 的**任播 DNS**，注册地标 SG

检测站的判定逻辑是「出口 IP 归属地 vs DNS 服务器归属地」，两者都在 Cloudflare 但标注不同地区，
于是判成"泄露"。**实际上流量一步都没离开 Cloudflare**。

**验证方法**：

```powershell
curl --proxy http://127.0.0.1:7890 https://www.cloudflare.com/cdn-cgi/trace
# 看到 ip=104.28.x.x 且 warp=on 就说明整条链路在 WARP 内
```

这类"泄露"无法消除 —— 除非让 WARP 出口和 DNS 服务器落在同一个地理标注里，
而那由 Cloudflare 的内部调度决定，客户端控制不了。

## 修复后各模式的预期

| 模式 | 修复后 DNS 路径 | 预期结果 |
|---|---|---|
| WARP，无出口 | 1.1.1.1 经 WARP → Cloudflare 解析 | 仍可能标 SG（假泄露，见上） |
| 订阅，无出口 | 1.1.1.1 经订阅节点 | **不泄露**（解析器跟随出口） |
| 订阅 + Psiphon | 1.1.1.1 经 Psiphon | **不泄露** |
| 订阅 + OpenVPN | 已是 Cloudflare JP | 不变 ✓ |
| WARP + OpenVPN | 已是 Cloudflare JP | 不变 ✓ |
| WARP + Psiphon | 1.1.1.1 经 Psiphon | **不泄露** |

## 如果修完还有泄露，看这里

**浏览器的 Secure DNS（DoH）会绕过系统代理**。Chrome / Edge 默认开启
"使用安全 DNS"，它用自己的加密通道查域名，**不经过 7890** —— 这时检测站看到的就是你的 ISP DNS。

检查：
- Chrome：设置 → 隐私和安全 → 安全 → **关闭**「使用安全 DNS」
- Edge：设置 → 隐私、搜索和服务 → **关闭**「使用安全 DNS」

这是浏览器行为，客户端改不了。想彻底接管，用 **TUN 模式**（全局路由，不依赖系统代理）。

## 验证（自动化）

新增三个测试，防止以后改回去：

```
TestDefaultResolversPreferOverseas     第一个解析器必须是国外
TestDNSResolversPinnedToEgress         每个解析器地址都要有 IP-CIDR 钉到出口
TestSubscriptionCarrierDNSStaysInTunnel 订阅配置必须 respect-rules + 无国内主解析器
```

写测试时还抓到一个自己的疏漏：`proxy-server-nameserver:` 以 `nameserver:` 结尾，
裸子串检查会误判 —— 已改成带缩进的锚定匹配。

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.29 相同。
- 升级后**先断开再重连**，配置才会重新生成。
- 1.1.16 ~ 1.1.29 的包保持原样未动。

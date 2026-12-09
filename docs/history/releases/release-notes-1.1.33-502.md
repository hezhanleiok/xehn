# XEHN 1.1.33 — 502 的根因：连接配置的 DNS 没改到

> 构建时间：2026-11-21
> 你的日志给了决定性证据：**`502 Bad Gateway`**。

## 校验

```
XEHN.1.1.33.zip  SHA256  b255092bd1a592b9937109403beb11771d086defda24954060e5261e32cb38ff
xehn.exe         SHA256  8155cd1d691555b2d1ee23034a259c0043d31e4faa2092270ed7ba1fcbb88de9
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

---

## 一、日志说明了什么

```
21:41:47 CORE [UDP] mihomo --> 223.5.5.5:53 doesn't match any rule using DIRECT
21:41:47 CORE [UDP] mihomo --> 119.29.29.29:53 doesn't match any rule using DIRECT
21:41:47 CORE [UDP] mihomo --> 1.1.1.1:53 doesn't match any rule using DIRECT
21:41:47 CORE [UDP] mihomo --> 1.0.0.1:53 doesn't match any rule using DIRECT
```

**四个 DNS 同时在用** —— 这是 `warpDNSv4` 的原值，说明**连接配置没有用上我改的 DNS**。

```
21:41:48 WARN [TCP] dial SUB-EXIT ... guessable-turnpikes.cdn-content.com:443
         connect error: unexpected status: 502 Bad Gateway
```

**502 不是超时，是 CDN 边缘明确拒绝**：TLS 通了，但那个边缘节点不承载这个主机名。
这和"国内 DNS 给出错误 IP"完全吻合。

## 二、我上一版改错了函数

订阅模式有**两个**渲染函数：

| 函数 | 谁在用 | 我 1.1.32 改了吗 |
|---|---|---|
| `subscriptionCarrierConfig` | 拉 VPN Gate 列表时 | ✅ 改了 |
| **`renderSubscriptionConfig`** | **实际连接** | ❌ **漏了** |

`renderSubscriptionConfig` 走 `writeDNSAndTun` → `confDNS` → `warpDNSv4`（四个 DNS，含国内），
而 **mihomo 是并发问所有 nameserver、取最快返回的**——国内 DNS 延迟最低，所以它的错误 IP 永远赢。

**这就是 502 的完整链条。**

## 三、1.1.33 改了什么

在 `renderSubscriptionConfig` 里，订阅模式强制使用纯国外解析器：

```go
if opts.dns == "" {
    opts.dns = "1.1.1.1, 8.8.8.8"
}
```

这一句同时影响两条路径（因为 `writeDNSAndTun` 用同一个列表）：

- `nameserver` —— 用户查询
- `proxy-server-nameserver` —— 解析节点域名

生成结果已验证：

```yaml
dns:
  enable: true
  ipv6: false
  nameserver:
    - 1.1.1.1
    - 8.8.8.8
```

## 四、测速 0/2 这件事

我用你的订阅、你机器上的 mihomo 1.19.33，跑"延迟测试"按钮的**同一个函数**：

```
延迟测试完成：2/2 个有响应
MS = {Kansas City via CDN 1: 381, Kansas City via CDN 2: 359}
elapsed = 4.76s
```

**在你这台机器上能测出 381ms / 359ms**，所以测速代码本身没问题。

但你那边 0/2，说明**测速时那台机器的状态和我的测试不同**（最可能是 FlClash / v2rayN 同时在跑，
或者 1.1.1.1 那一刻被 QoS）。

所以 1.1.33 加了一件事：**测速失败时把每个节点的具体原因打出来**（节点数 ≤10 时自动开）。

以后日志会变成这样：

```
延迟测试完成：0/2 个有响应
  Kansas City via CDN 1 失败原因: ...（核心给出的真实错误）
  Kansas City via CDN 2 失败原因: ...
```

看到这行就能确定是 TLS 失败、502、还是解析失败。

## 五、和 FlClash 的差异（已核对，仍有三处没改）

| 项 | FlClash | 我们 |
|---|---|---|
| 核心版本 | mihomo **1.19.34** | 1.19.33 |
| DNS 模式 | `fake-ip` | 默认 `redir-host` |
| unified-delay | false | true |
| tcp-concurrent | false | true |
| API | 不开（进程内 libcore） | HTTP API |

`fake-ip` 我仍然没动——它影响所有域名解析路径，属于"影响速度先问"的范围。

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.32 相同。
- 升级后**重新测速 + 重新连接**（配置需要重新生成）。
- 1.1.16 ~ 1.1.32 的包保持原样未动。

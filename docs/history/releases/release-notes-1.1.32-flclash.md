# XEHN 1.1.32 — 对照 FlClash 实证分析，去掉错误的 DNS 兜底

> 构建时间：2026-11-21
> 你让我别猜，所以这次全部用**你机器上的文件**和**实际执行结果**说话。

## 校验

```
XEHN.1.1.32.zip  SHA256  7ce60c448d1990efce4455cf6a0239bcd0d15eba1c7ce7bfeaf8ac2aff684a15
xehn.exe         SHA256  968b489b64101963da1a2de0260b9a2ae2d564a454d37b404505f0a53e096b50
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

---

## 一、FlClash 到底怎么测的（从你机器上读出来的）

### 1. 核心版本不一样

| | 核心文件 | 版本 |
|---|---|---|
| FlClash | `D:\SOFT\CLASH\FlClash\FlClashCore.exe`（71 MB） | **mihomo v1.19.34** |
| 我们 | `core\mihomo.exe`（58 MB） | **mihomo 1.19.33** |

### 2. 它根本不开 HTTP API

`C:\Users\hezha\AppData\Roaming\com.follow\clash\config.yaml` 里：

```yaml
external-controller: ""      ← 空
mixed-port: 7890
mode: "rule"
unified-delay: false
tcp-concurrent: false
```

它通过 **libcore（Go 库）进程内调用**测速，不经过 `/group/xxx/delay` 这个 HTTP 接口。

### 3. 它的 DNS 配置

```yaml
dns:
  enable: true
  respect-rules: false
  nameserver:
    - "1.1.1.1"
    - "8.8.8.8"
  enhanced-mode: "fake-ip"
  fake-ip-range: "198.18.0.1/16"
  # 注意：没有 proxy-server-nameserver
```

**它不设 `proxy-server-nameserver`**，节点域名直接走 `nameserver`（1.1.1.1）。
**它的解析器列表里一个国内 DNS 都没有。**

## 二、为什么我们一直超时（实测证据）

用你的订阅、你机器上的 mihomo 1.19.33，跑**我们自己的测速代码路径**
（`runSubscriptionDelayTest`，就是"延迟测试"按钮调的那个函数）：

```
延迟测试：2 个节点（核心内置并发）…
延迟测试完成：2/2 个有响应
MS = {Kansas City via CDN 1: 381, Kansas City via CDN 2: 359}
elapsed = 4.76s
```

**在你这台机器上，我们的代码能测出 381ms / 359ms。**

所以问题不在代码逻辑，而在**配置里的那个兜底**：

```yaml
# 1.1.31（失败的那版）
proxy-server-nameserver:
  - 1.1.1.1
  - 8.8.8.8
  - 119.29.29.29      ← 这一行
```

**mihomo 按顺序问，1.1.1.1 一旦慢（UDP 53 常被 QoS 限速）就回退到 119.29.29.29**，
而这个国内 DNS 对这个 CDN 域名返回的是 `146.75.113.242`：

```
119.29.29.29 → 146.75.113.242          TCP 能连，TLS 不认这个主机名 → 超时
1.1.1.1      → 151.101.x.x             Fastly 任播，TLS 正常 → 381ms
```

**所谓"安全兜底"，实际是把失败路径又接了回来。**

## 三、1.1.32 改了什么

**删掉 `119.29.29.29` 兜底**，`proxy-server-nameserver` 只留 `1.1.1.1` / `8.8.8.8`：

```yaml
proxy-server-nameserver:
  - 1.1.1.1
  - 8.8.8.8
```

两处都改了（测速的临时核心、订阅实际连接的配置）。

## 四、还有哪些差异（已知，暂未改）

| 项 | FlClash | 我们 | 影响 |
|---|---|---|---|
| 核心版本 | 1.19.34 | 1.19.33 | 未验证是否有差异（同版本我们已能测通） |
| DNS 模式 | `fake-ip` | 默认 `redir-host` | 未验证；可能影响首次解析速度 |
| unified-delay | false | true | 我们只算握手时间，数字比它小 |
| tcp-concurrent | false | true | 并发拨号，通常更快 |

`fake-ip` 我**没有动**——它会影响所有域名解析路径，属于你交代过"影响速度先问"的范围。
如果你希望完全对齐 FlClash，我可以加，但要先跟你确认。

## 五、如果 1.1.32 还超时，这样抓现场

我加了一个诊断开关。命令行启动：

```powershell
$env:XEHN_KEEP_PROBE_DIR="1"
.\xehn.exe
```

然后点一次延迟测试，它会**保留测速用的临时目录**（里面是生成的 config.yaml 和核心日志），
路径打印在 stderr，也在 `%TEMP%\xehn-probe-*` 下。把那个目录发我，我能看到：
- 实际生成的 YAML（DNS、节点字段）
- mihomo 自己的报错（TLS 握手失败？解析失败？）

## 升级说明

- 直接覆盖 `xehn.exe`；`core\` 与 1.1.31 相同。
- 升级后点一次"延迟测试"即可。
- 1.1.16 ~ 1.1.31 的包保持原样未动。

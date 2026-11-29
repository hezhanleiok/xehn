# 0.2.80：赛风地区测延迟 / 订阅延迟 0/63 / 前置轮换 / 抓取重试

产物：`xehn-0.2.80.apk`（versionCode 83，arm64-v8a）

依据：两份真机日志（`xhwarp-log-20261128-033350.txt`、`-110655.txt`，0.2.79）。
下面每一条都能在日志里指到具体行。

## 1. 赛风地区测延迟：27 个地区全部 `no active tunnels`

```
[psiphon] 8.6.112.73:2408 握手成功，验证出口…
[psiphon] 警告：隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用
[psiphon] 地区测速 1/27：NL 失败：… psiphon.(*Controller).Dial#1405: no active tunnels
```

两层原因：

1. **上游只通 TCP 就被判可用**（0.2.78 §48.5 的宽松判据被用在了「当载体」的
   流程上）。半死端点连 Psiphon 的服务器列表都下不完，27 条 controller 一条隧道
   都建不起来。新增 `Options.RequireEgress`：严格口径下只通 TCP 不算通过，
   单次窗口 2.5s → 6s（宁可多等，不误杀）。赛风上游 / 地区测速上游 /
   VPN Gate 抓取上游全部打开。
2. **每地区 10s 预算**：正常连接给的 `readyTimeout` 是 25–60s。改成并发 4 ×
   每地区 20s × 总预算 160s。

同时按用户要求**只测延迟、不测下载**：

- 就绪后在隧道里量 4 次 TCP 往返、取中位数（第一次丢掉）；
- 「连上了但测不出速度」不再算地区失败；
- 界面只显示 `182ms`，按钮改名「测延迟」。

兜底：地区测速的上游拿不到出口 IP 时拆掉重建一次（`openRegionUnderlay`）。

## 2. 订阅模式延迟测试 0/63

```
[subout] 可用节点 63 个（14 个域名转 IP，49 个留给内核解析）
[subout] 测延迟 2/63：优选域名-14 超时        … 63 个全超时（两轮）
[subout] 诊断：内核 REST API 正常，但所有节点都没响应（节点不通）
```

1. **宿主 DNS 解析被一个 8s 的 ctx 饿死**：`ResolveNodeServers` 串行解析 63 个
   域名、共用一个 8s 预算 → 前 14 个用光，剩下 49 个 `deadline exceeded`，只能
   交给内核；而内核的 DNS 在这条网络里同样不通。改成并发解析（每域名 4s、
   10 路、30s 总上限）。
2. **单节点 5s + 并发 24**：Cloudflare 前置节点首包要 DNS+TCP+TLS+WS，连接日志
   里实测 20s 才握上手。改成第一轮 10s / 并发 8，失败的最多补测 16 个
   （15s + 备用目标 `cp.cloudflare.com/generate_204`）。
3. **失败没有原因**：`/proxies/{name}/delay` 的 504 body 里有 `message`
   （`dns resolve failed` / `tls handshake failed` / `dial timeout`），现在写进
   日志（前 6 条），全灭时诊断行直接给出第一条。

临时内核（TUNFD=0）的节点域名解析器改为「国内 UDP 打头、DoH 兜底」：临时内核
没有 tun，DoH 只能直连，而这条网络里 `1.1.1.1:443` 是 `tls: handshake failure`、
`dns.google` 是 `unexpected EOF`。正式内核（有 tun）仍 DoH 优先。

## 3. 订阅模式 + 赛风 / OpenVPN：前置节点轮换

```
[subout] [openvpn] 节点 112.144.29.173:995 第一次握手失败（…），换路重试一次…
[subout] [openvpn] OpenVPN 上游：订阅节点（本地 SOCKS 127.0.0.1:40041，不建 WARP）
[subout] 节点 kr-112.144.29.173-995 失败：…context deadline exceeded
[subout] 订阅模式失败：… 试了 1 个 OpenVPN 节点都失败
```

前置一直是同一个死节点（`优选域名-01`），所以「重试」等于再撞一次同一堵墙；
用户钉死一个出口节点时连换节点都没得换。

- 新增 `OpenVPNOptions.OnRetry`：同一节点重试前先换前置（`rotateSubFront`）；
- 换出口节点之前也先轮换前置；
- 赛风出口失败最多轮换 3 个前置；
- 订阅模式 OpenVPN 握手预算 4s → 8s。

## 4. 首页出口信息显示成前置节点

OpenVPN 出口实际是 `112.150.223.49 (KR)`，首页却显示
`104.28.156.124 (SG) · Cloudflare WARP` —— 出口信息统一经 mixed-port 查，
那条路走的是前置节点。新增 `SubEgressInfo`：订阅模式 + 出口时直接用出口隧道
在隧道内实测的出口；纯节点模式才经前置查。

另外，订阅模式已连接时的「OpenVPN 节点握手测速」也改走订阅节点前置
（`ProbeOpenVPNSpeedViaSOCKS`），不再固定建 WARP 上游。

## 5. 刷新 VPN Gate 连试三次全失败

同一条「能握手、数据面半死」的上游连试三次。现在抓取失败会换端点重建上游再试
一次（第二轮不用 last-endpoint 缓存），抓取上游开 `RequireEgress`；彻底失败时
清空端点缓存。

## 6. 应用 DNS 全失败没有兜底

`all DNS requests failed`（两条 DoH 都 `tls: handshake failure`）→「显示已连接、
App 全部解析不出域名」。正式内核 `nameserver` 补国内 UDP 兜底
（`223.5.5.5` / `119.29.29.29`）。

## 7. 界面

- 地区弹窗：按钮「测延迟」、只显示毫秒；
- OpenVPN 节点测速：引擎忙时不开新一轮、不写「本轮 0/N」把上一轮进度清零。
  新增 `Engine.LongTaskRunning()`。

## 验证（本机已跑）

```
cd engine
GOTOOLCHAIN=go1.26.10 go build ./...     通过
GOTOOLCHAIN=go1.26.10 go vet ./...       通过
GOTOOLCHAIN=go1.26.10 go test ./...      全通过
  · subout/resolve_test.go（新增）
      - 20 个 400ms 域名在 5s 预算里全部解析出来（旧实现串行要 8s，后半段必失败）
      - 单个卡死的域名只吃自己的 150ms 超时，不影响别人
      - 解析失败的节点保留域名（不能丢）
  · subout/delay_stream_test.go（新增一条）
      - 504 + {"message":...} 必须把原因回调出来
tools\build-engine.ps1                   已重打 aar，javap 确认
                                         `public native boolean longTaskRunning();`
:app:assembleDebug                       BUILD SUCCESSFUL
产物                                      xehn-0.2.80.apk（versionCode 83，92.9 MB）
```

注意：**引擎必须用 `GOTOOLCHAIN=go1.26.10`**。本机默认的 go1.27.3 能编译，但
`go test` 会在 psiphon-tls 的 init 里 panic
（`tls.ConnectionState struct field count mismatch: 18 vs 17`）—— 这也是
`build-engine.ps1` 里钉住工具链的原因。

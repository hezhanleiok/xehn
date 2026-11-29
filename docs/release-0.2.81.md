# 0.2.81：订阅 0/63 的真根因、订阅模式不再走 WARP、上游端点速度择优

产物：`xehn-0.2.81.apk`（versionCode 84，arm64-v8a）

依据：0.2.80 装到真机后的两份日志（2026-11-28 13:05 / 13:12），以及工作区电脑版
（`warp-client`）里已经验证过的实现（`subdelay.go`、`subconfig.go`、`client.go`）。

## 1. 订阅延迟 0/63 + 连接失败：国内 DNS 把节点解析到了死边缘

```
[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
…（63 个全同）
[subout] 订阅模式：当前节点不通，换下一个（2/3）…
```

`An error occurred in the delay test` 是 mihomo 在「URLTest 报错且 delay=0」时的
兜底文案（`hub/route/proxies.go`），真正的错误被它吞了。

对照电脑版 `subdelay.go` 里写死的实测结论：

- 这条订阅的节点是 CDN 前置域名。**国内 DNS** 给回一个 Fastly 边缘
  （146.75.113.x）：TCP 能连、但该边缘不承载这个 SNI，TLS 直接失败。
- 电脑版实测：`119.29.29.29 -> 146.75.113.242`（死路）、
  `1.1.1.1 -> 151.101.x.x`（可用，1349ms / 1657ms）。
- 关键：mihomo 的 nameserver 组是**并行查询、取最快回来的答案**，不是按列表
  顺序 —— 国内 DNS 的 RTT 天然最低，排在最后也会赢。所以「国内打头、境外兜底」
  和「境外打头、国内兜底」在 mihomo 里是同一件事。

修法（三处都改成「只留境外」）：

| 位置 | 之前 | 现在 |
|---|---|---|
| 宿主解析节点域名 | 223.5.5.5 打头 | 只留 `1.1.1.1:53` / `8.8.8.8:53` |
| 临时内核 `proxy-server-nameserver` | 国内 UDP 打头 | `1.1.1.1` / `8.8.8.8` |
| 正式内核 `proxy-server-nameserver` | DoH 打头 + 国内兜底 | `1.1.1.1` / `8.8.8.8` |
| 正式内核应用 DNS | DoH#组 + 国内兜底 | `respect-rules: true` + `1.1.1.1/8.8.8.8` + 两条 IP-CIDR 钉到出口组 |

DNS 查询不再走 DoH（日志里 `tls: handshake failure` / `unexpected EOF` 成片），
改用电脑版验证过的裸 UDP 53。

## 2. 订阅模式不再偷偷建 WARP

用户反馈第三次。之前只有「已连接」时握手测速才用订阅前置，**刷新 VPN Gate
列表和赛风地区列表仍然建 WARP 隧道**。

新增 `startSubCarrier`：起一个只有 mixed-port 的临时内核（订阅节点 + `MATCH`），
和电脑版 `subscriptionCarrierConfig` 同构。三个入口全部改走它：

- `RefreshVPNGateNodes(subMode)`：抓 vpngate.net、ip-api 补证、节点 TCP 延迟探测；
  抓失败会换一个前置节点再抓一次。
- `TestOpenVPNNodes(ids, subMode)`：没连接时也起载体，不再建 WARP。
- `RefreshPsiphonRegions(subMode)`：赛风地区列表经订阅节点叠加。

界面把 `isSubscription` 作为参数传下去（不再让引擎猜）。

## 3. 赛风刷新几分钟：随包铺入 Psiphon 种子数据

日志：`CandidateServers count:0` → 下载 remote server list（320KB）→ 6.7s 拿到
0 字节 → EOF → 重试 → 60s 超时。电脑版一直带着预热好的 `core/psiphon-data`
（datastore + 服务器列表 + osl registry），所以它秒开。

现在把这份数据（2.4MB）放进 `assets/psiphon/seed/`，首次启动铺到
`filesDir/engine/psiphon/`，只在 datastore 不存在时铺一次。

它来自电脑版的 psiphon.exe，tunnel-core 版本可能不同。所以铺的时候写一个
`.seeded` 标记：`psi.Start` 如果报 datastore / bolt 打不开这一类错误，引擎会
清掉种子再试一次（退回自己下载），不会因为一份预置数据把赛风整个弄挂。

## 4. 延迟结果不再「连接一次就清零」

`subDelays` 落盘到 `sub-delays.json`（含 `-1` 超时），启动时读回。
以前只在内存里，连接/切模式/重启进程后就退回「未测」。

## 5. 速度只有几兆：端点速度差 20 倍，以前是抽奖

```
0.2.79 03:33  1 流 ≈ 9708 KB/s   4 流 ≈ 17395 KB/s
0.2.80 13:12  1 流 ≈   16 KB/s   4 流 ≈   763 KB/s
```

同一条网络、同一份代码，差别只在选到了哪个端点，而 `Dial` 以前只取「第一个
能过验证的」。新增 `Options.MinSpeedBps` / `SpeedTries`：端点过验证后量一次
**4 流**吞吐（单流会把好端点误判成坏端点），低于地板换下一个，全都不达标时
回退到最快的那一个。

- 赛风 / OpenVPN 上游：地板 1.5 MB/s，最多测 2 个端点；
- 普通连接：地板 1.2 MB/s，最多测 1 个端点；
- fd 模式没有进程内 netstack，量不出来时直接放行（不能把 0 当成太慢）。

## 6. 其它

- 刚 establish 时出口测速可能全部 5s 连不上（包泵还没起稳）：失败后隔 1.5 秒
  重测一次再判死。
- 用户点「连接」时，正在跑的刷新/测速会被取消（它们占着进程内唯一的内核），
  连接不用等测速结束。

## 验证（本机已跑）

```
GOTOOLCHAIN=go1.26.10 go build ./...   通过
GOTOOLCHAIN=go1.26.10 go vet ./...     通过
GOTOOLCHAIN=go1.26.10 go test ./...    全通过
  · subout/dns_config_test.go（重写）
      - 正式内核必须 respect-rules + 两条 IP-CIDR 把 1.1.1.1/8.8.8.8 钉到出口组
      - 临时内核的解析器里不能出现国内 DNS
      - mihomo 必须接受这份配置（config.Parse）
  · engine/warpbackend_state_test.go（新增）
      - nodeDNSServers 不能混进国内 DNS
      - subDelays 落盘/读回，-1（超时）必须保留
tools\build-engine.ps1 / gomobile bind   通过（javap 确认 boolean 参数的方法已生成）
:app:assembleDebug                        BUILD SUCCESSFUL
产物                                      xehn-0.2.81.apk（versionCode 84）
```

**引擎必须用 `GOTOOLCHAIN=go1.26.10`**：本机默认 go1.27.3 能编译，但 `go test`
会在 psiphon-tls 的 init 里 panic（`tls.ConnectionState` 字段数 18 vs 17）。

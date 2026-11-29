# 0.2.89 —— OpenVPN 出口「用一会儿就断网」的真正根因

版本：`0.2.89 (92)`
日期：2026-11-29
依据日志：

- `xhwarp-log-20261129-182031.txt`（订阅模式 + OpenVPN，第一次报告）
- `xhwarp-log-20261129-184712.txt`（订阅 + WARP 两种模式都有，补充）

用户原始描述：

> 订阅模式，连第一个 700 多 KB，测试下行 1 兆多，测试一半就断网了；连接第二个
> 排名第二 600 多 KB 的，测试跑到 17 兆下行，测试一半就断网了，还是同样问题
> 首页上下行变成 0，日志也挺在那里不动了。
>
> 补充：我说的测试是 speedtest 下载速度，跟这个关系不大，**不测速过一会也是
> 断网**，无法打开网页。而且我刚刚发现不知是订阅模式，**warp 模式也有同样问题**，
> 只不过 warp 模式连 openvpn 出口用得时间稍微长点，才断网。

---

## 1. 先排除的三个嫌疑（都不是原因）

| 嫌疑 | 排查结果 |
|---|---|
| 「测速触发了内核重载」 | `testOpenVPNNodes` → `subFrontSocks()`：已连接时直接复用当前 mixed-port，**不调 `subout.Start`**。用户也澄清了不测速照样断。 |
| 20 条 `Closing outdated proxy` | mihomo `adapter/outbound/base.go` 的 `runtime.SetFinalizer` 日志 = 旧配置对象被 GC。**是配置替换的后果，不是原因**；本次日志里它出现在 `出口信息` 之后、`正常退出` 之前，是断开时的回收噪声。 |
| 订阅链路 / mihomo 前置 | 用户补的「WARP 模式也一样」直接排除 —— 两条链路唯一共同点是 **OpenVPN 出口**。 |

`[app] 正常退出` 只由 `WarpVpnService.shutdown()` 写，而它只由
`onRevoke` / `onDestroy` / `ACTION_DISCONNECT` 触发 —— 说明是用户看网页打不开
后**手动点的断开**，不是进程崩溃。

## 2. 决定性的日志形状

订阅模式两次连接，中间**一行错误都没有**：

```
[session] connecting -> connected
[engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）：延迟探测不参与健康判断，只用隧道流量
[subout] 出口信息：211.248.145.162 (KR)（出口隧道实测，不是前置节点）
[mihomo] Closing outdated proxy [...] ×20
[app] 正常退出（服务停止，OpenVPN establish 1 次）
[session] connected -> stopping
```

WARP 模式那次更清楚（日志 980–1000 行）：

```
[session] connecting -> connected
[engine] 已连接，出口 60.117.91.66 (JP)
[vpn] 出口实测速度 ≈1.3 MB/s（JP家宽01）        ← 数据面这一刻是通的
[engine] 出口附加信息查询失败（不影响连接）：cdn-cgi/trace ... context deadline exceeded
                                              （ip-api / ipinfo.io 同样超时）
[app] 正常退出（服务停止，OpenVPN establish 1 次）
```

**没有任何 `连续 N 次探测失败`、没有 `出口已不可达`、没有 `needRecover`。**
健康守护不是判断错了，是**根本没判断**。

## 3. 根因一：OpenVPN 客户端没有「死对端检测」

`engine/warp/openvpn.go` 的 `openvpnExit` 起 3 条泵，每条形如：

```go
for {
	pkt, err := e.client.ReadIPPacket(pumpCtx)
	if err != nil { return }        // ← 唯一的出口：返回错误
	...
}
```

而 `third_party/mihomo/openvpn/mux.go`：

```go
func (m *PacketMux) read(ctx context.Context, packets <-chan []byte) ([]byte, error) {
	select {
	case packet := <-packets: return packet, nil
	case <-ctx.Done():        return nil, ctx.Err()
	case <-m.done:            return m.readAfterClose(packets)
	}
}
```

没有数据就**永久阻塞**。`grep SetReadDeadline third_party/mihomo/openvpn/mux.go`
零命中 —— 这条路径没有任何读超时。

于是对端静默丢包时（NAT 映射被回收 / 节点侧掐流 / 中间设备丢状态）：

1. `ReadIPPacket` 永远阻塞，不返回、不报错；
2. 保活 ping 照发，写进内核 socket 也照样"成功"（数据进黑洞）；
3. 三条泵全部活着，`e.close()` 不执行；
4. `Session.Counters()` 继续返回 `s.ovpn.counters()`，数值不再增长 → **首页 0**；
5. 状态仍是 `connected` → 界面「已连接」；
6. 日志一个字都没有 → **「挺在那里不动」**。

### 缺的那一环本该是 ping-restart

客户端里有：

```go
func (c *Client) SinceReceive() time.Duration   // client.go:1120
```

但 `grep -rn "SinceReceive" .` 在**整个项目只有定义那一行，零调用**。
`ParseOpenVPNConfig` 解析出来的 `ping-restart`（`openvpn.go:176`）也只是塞进
`ClientConfig`（`openvpn.go:210`），内核从未执行它。

## 4. 根因二：出口模式下健康守护是空的

```go
hostProbe := throughVPN && warp.HostStackProbeInTunnel()
...
if hostProbe && now.Sub(started) >= probeGrace {   // ← 整段探活被这个条件包住
```

用户日志明写 `宿主栈没被路由进隧道`（OpenVPN 建 tun 时进程被
`addDisallowedApplication` 排除）→ `hostProbe=false` → **探活整段跳过**，
只剩「数据面失败回执」这条路。

而 `Session.DataPlaneFailReason()` 当时是：

```go
if s == nil || s.psiphon == nil {
	return ""        // ← 只认赛风，OpenVPN 永远是空串
}
```

**两条路同时断。** 出口模式（赛风除外）等于完全没有健康守护 —— 这正是
0.2.88 的 `pitfalls.md` 第 59 节里「我们只有关 tun + 整条重连一条路」的另一面：
连"什么时候该重连"都不知道。

## 5. 修法

| 改动 | 文件 | 作用 |
|---|---|---|
| `openvpnSilentLimit = 60s`（6 个保活周期） | `warp/openvpn.go` | 静默多久判死 |
| 第 4 条泵：对端静默看门狗（`client.SinceReceive()`） | `warp/openvpn.go` | 补上缺失的 ping-restart |
| 三条泵退出时 `setFail(...)` | `warp/openvpn.go` | 死因可查，不再静默 return |
| `DataPlaneFailReason()` 加 OpenVPN 分支 | `warp/probe.go` | 把死因透给引擎 |
| 引擎日志文案改成通用 | `engine.go` | 两种出口共用一条判定 |

`engine.startStats` 里已有的「拿到回执就 `markNeedsRecover()`」会自动接上 ——
**判定逻辑一行没改，只补了数据来源**。

### 为什么用 `SinceReceive()` 而不是自己记时间

`ReadIPPacket` 内部会把对端 ping 吃掉：

```go
c.markReceive()                    // client.go:821 ← 先记时间
if IsPingPacket(plain) { continue } // ← 再丢包
```

自己记「最后一次收到 IP 包」会漏掉 ping，把「挂着 VPN 不操作、服务器只发 ping」
的健康隧道判死。`SinceReceive()` 包含 ping 应答，等价于 OpenVPN 自己的
ping-restart。

### 为什么阈值是 60s

- 移动网络切基站 / 进电梯典型丢 10–30s，取 30s 以内会**误杀好隧道**，
  而安卓一次重连 30–70s，比断流本身更难用；
- OpenVPN 官方 `ping-restart` 默认 120s，用户等不了；
- 60s = 6 个 10s 保活周期，连丢 6 个 ping 已经不是抖动。

## 6. 验证

```
go test ./...                                         全绿
go test ./warp/ -run "OpenVPNSilent|OpenVPNExit|..."  11 个新用例通过
```

新增用例锁死的不变量：

- `openvpnSilentLimit == 60s == 6 × openvpnKeepalive`
- `openvpnSilentLimit > 30s`（覆盖移动网络切换，防误杀）
- 只记**第一条**死因（几条泵会先后退出，后面都是「被取消」）
- 健康隧道 `DataPlaneFailReason()` 必须恒为空（否则看门狗每 20s 断开重连一次）
- 静默死因能从 `openvpnExit` → `Session` 一路透到引擎
- 并发读写不死锁
- `detach` 泵 3 条 / 正式泵 4 条，与 `wg.Add` 数量一致（不一致会让 `stopTemp`
  的 `Wait()` 永久阻塞）

构建产物：

| 项 | 值 |
|---|---|
| `libgojni.so` | 90987480 B（0.2.88 是 90983096 B，**只增 4.4 KB**） |
| `engine.aar` | 30.14 MB |
| APK | `xehn-0.2.89.apk` 89.46 MB |
| 编入确认 | so 中 `对端已静默`、`出口数据面已失效` 各命中 1 次 |

## 7. 真机验证要点

1. 连上 OpenVPN 出口（订阅或 WARP 都行）后**什么都不做**放 5 分钟，网页应保持
   可打开（旧版这里早就断了）。
2. 要复现故障时，日志应出现：
   ```
   [engine] 出口数据面已失效：对端已静默 1m0s（保活仍在发送但收不到任何包，含 ping 应答），判定隧道已死
   [engine] 会话仍是「已连接」但 tun 上的包没有出口通道 —— 这就是「上下行 0、网页全打不开、日志静止」，请求换出口重连
   [vpn] 出口长时间无数据，自动重连（第 1 次）
   ```
   而不是旧版那样静止到用户手动断开。
3. 若 60s 内看门狗误报，日志会出现上面第一行但网页其实正常 —— 那就说明该网络
   的丢包窗口超过 60s，需要把阈值上调（改 `openvpnSilentLimit` 一处即可）。

## 8. 这次没有动

1. **`hostProbe=false` 时探活整段跳过** —— 结构性改动（要改成「出口模式下用
   隧道内探针代替宿主探针」），比本 bug 大，留到下一轮单独验证。
2. **`openvpnExit.counters()` 方向疑似颠倒** —— `tx` 实际是「写进 tun = 下载」，
   而 `Session.Counters` 的约定是 `tx = 上传`。这是既存行为、不是本 bug 根因，
   动了会让首页数字变化但无法验证，等有对照数据再说。
3. 分层修复（只重启出口、不动 tun）—— 仍是下一版的事（见 pitfalls 59.8）。

## 9. 回滚

```bash
cd /d/xehn-android
git reset --hard backup-0.2.89          # 改动前快照
cp /d/xehn-backup/engine-0.2.88.aar app/libs/engine.aar
cp /d/xehn-backup/xehn-0.2.88.apk release/ 2>/dev/null
```

备份目录 `/d/xehn-backup/` 里已有 `engine-0.2.88.aar`、`src-0.2.88.tar.gz`、
`xehn-0.2.88.apk`，可直接回退。

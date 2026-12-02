# XEHN Android 0.2.100

**测试范围**：WARP + OpenVPN（`xhwarp-log-20261202-161229`，2825 行）、
订阅模式（`xhwarp-log-20261202-165201`，4758 行）。

用户一次报了六个问题。**这一轮修掉三个能定位到根因的**，另外三个的结论在最后 ——
其中两个没有日志，不猜。

---

## 结论速览

| # | 问题 | 结论 |
|---|---|---|
| 一 | 出口 IP 一直「获取中」 | **已修**，根因：只补运营商不补 IP |
| 二 | 刷新后延迟/速度没清 | **已修**，根因：按 id 存盘，旧数据被贴回来 |
| 三 | 删除订阅节点还在 | **已修**，根因：没通知引擎清 `subPrepared` |
| 四 | 点断开没反应、连点闪退 | **已修**，根因：`shuttingDown` 只置位不复位 |
| 五 | WARP-in-WARP 连不上 | **没有日志，本轮不猜** |
| 六 | 订阅模式出口慢 | **量到了：慢在前置，不在出口** |

---

## 一、出口 IP 一直「获取中…」

首页显示「出口 🇯🇵 获取中… 日本 JP」，速度却已经跑到 100 多兆。日志：

```
[engine] 已连接，出口  (JP)                        ← IP 是空的
[engine] 出口信息：Open Computer Network · … · KIX  ← 元信息已经有了
```

WARP 模式 + 原生 OpenVPN 出口的 IP 是**异步**查的（`markNativeEgressReady`
里另起 goroutine 经 mixed-port 查），连接返回那一刻还没有值，`Engine.Connect`
写进去的是空串；而随后的 `fetchExitMeta` **只补 org/kind/colo，从来不补 IP**。

界面判据是 `exitInfoState == "pending" || ip.isBlank()`，两条都命中，
所以那行永远转圈。

**修法**：`fetchExitMeta` 拆出 `applyExitMeta`，IP 为空时一并补上并记一行
`[engine] 出口 IP 已补全：…`；已有 IP（WARP-only 的 /meta 探测结果）不覆盖。

---

## 二、刷新列表后，上一轮的延迟/速度还在

`NodeProbeStore` / `NodeSpeedStore` 是**按节点 id 存盘**的（SharedPreferences，
6 小时 TTL）。刷新出来的往往还是同一批节点（id 由 `ip:port` 组成，VPN Gate 的
节点集合变化很慢），于是旧数据被原样贴回列表 —— 用户看到「刷新了，但每个国家
还是上一轮的延迟」，排序也仍按旧数据。

**修法**：刷新成功（返回值以 `已刷新` 开头）后清空**当前链路**的探测记录
（`NodeProbeStore.clear`）与速度记忆（`NodeSpeedStore.clear`），并记一行
`[ui] 列表已更新：清空上一轮延迟 N 条、速度 M 条（排序回到默认）`。

为什么只清当前链路：探测记录本来就是按 `warp|` / `sub|` 分开存的 —— 两条链路
的吞吐差一个数量级，混在一起会串味（这是 0.2.89 修过的问题）。

---

## 三、删除订阅后节点还在

节点列表读的是引擎里那份「最近一次 `prepareSubNodes` 的产物」（`subPrepared`），
而删订阅只改了设置里的 URL 列表 —— 没有任何东西通知引擎。于是被删掉的那条
订阅的节点一直留在列表里，还能被选中，直到下一次 prepare 才发现配置没了。

**修法**：新增 `Engine.ClearSubNodes()`：

- 清 `subPrepared` / `subPreparedKey` / `subDelays`；
- **不动磁盘上的节点缓存** —— 它按「订阅 URL 串的 sha1」存，源变了 key 就变了，
  天然不会命中旧数据；留着它反而能在重新添加同一份订阅时秒开。

界面在删除订阅后立刻调用并重载列表。

---

## 四、点断开没反应、连点几次就闪退

`shuttingDown` 是一次性标记：`shutdown()` 里置 true，**全工程没有任何地方复位**
（改之前 grep 只有两处：声明 + 置位）。

正常路径下服务被 `stopSelf()` 销毁、下次是全新实例，所以看不出问题。但
`stopSelf()` 不保证立刻销毁 —— 如果紧接着又来一条 `startForegroundService`
（点完断开马上又点连接、或系统把服务重新拉起），Android 会**复用同一个实例**。
此时 `shuttingDown` 仍是 true：用户之后点断开，`shutdown()` 在第一行就 `return`，
表现就是「点断开完全没反应」；连点几次只能杀进程。

**修法**：`ACTION_CONNECT` / `ACTION_SWITCH_PROTO` 进来时复位该标记，并记一行
`[vpn] 上一次收尾未完成，已复位（本次重新连接）`。

> 这条是**读代码定位**的：两份日志里都没有这个场景（用户是口头描述）。
> 下次真机日志里如果出现那行复位提示，就说明这条路径确实被走到了。

---

## 五、WARP-in-WARP 连不上 —— 需要日志

两份日志里 `协议=` 只有 `awg`，`wwarp` 出现 **0 次** —— 用户说的那次尝试没有
落在任何一份日志里。

代码层面检查过两处最可疑的地方，都是对的：

- `dialOuter` 建外层时把全局 `tunFD` 临时置 0 —— 否则外层会去抢系统 tun、
  拿不到 netstack，内层的 `tunnelBind` 就没有落脚点（这是 wwarp 的关键）；
- `outer` 全局在 `Session.Close` 与 `warp.Apply` 里都会清，不会留下死外层
  污染下一次连接。

**请提供一份 wwarp 的尝试日志**（选 wwarp → 点连接 → 失败后导出日志）。
有那几行（`外层已就绪…` / `连接失败: …`）就能直接定位，不需要再猜。

---

## 六、订阅模式出口慢 —— 量到了，慢在前置

同一批日志里两条链路的探测数据（都是「经前置拨 VPN Gate 节点」的同一套探针）：

| 链路 | OpenVPN 握手 | 探测到的速度 |
|---|---|---|
| WARP 模式（log A） | 1.4 – 3.4 s | 1 – 15 MB/s |
| 订阅模式（log B） | 3.6 – 10.8 s | 200 – 600 KB/s |

握手时间是纯 RTT 量级，差 3–10 倍；吞吐差一个数量级。

出口（赛风 / OpenVPN）在两条链路里是**同一个东西**，所以瓶颈在前置那一跳：

```
WARP 模式   手机 → AWG 直连 Cloudflare（~200ms）→ 节点
订阅模式    手机 → vless/ws/TLS over CDN → 节点
```

赛风与 OpenVPN 的单流吞吐 ≈ 窗口 / RTT。前置 RTT 涨 5 倍，单流吞吐就掉 5 倍 ——
这与用户观察到的「同一节点，WARP 下 30–40 MB/s，订阅下 3–4 MB/s」完全吻合。

这一轮**没有改**这条链路的参数：在没量出「前置本身能跑多少」之前动它，等于把
电脑版验证过的那套参数换成手机端的猜测。下一步应该加一个和 WARP 侧
`diagUnderlaySpeed` 对等的「前置自身吞吐」探针，量出来再决定是调参还是换前置。

---

## 验证

```
go build ./...            通过
go vet ./...              通过
go test ./...             全绿
aar 30.17 MB / so 86.87 MB
apk 89.56 MB / versionCode 103 / versionName 0.2.100
签名 286acfb85c10c75c67b543f80c55334c57ca44657ea65b2b1585e9fda3d5498d（可覆盖安装）
sha256 b82032dd69ae25e0a7ee8c5523c23e5b2e3ae32ea6358cf63c148c66071911de
```

新增护栏（都能证伪）：

| 测试 | 它证明了什么 |
|---|---|
| `TestApplyExitMetaFillsMissingIP` | IP 为空时必须补上，否则界面永远「获取中」 |
| `TestApplyExitMetaKeepsExistingIP` | 已有 IP（WARP-only 的 /meta 结果）不许被覆盖 |
| `TestApplyExitMetaIgnoresWhenNotConnected` | 未连接时不写 |
| `TestClearSubNodesDropsPrepared` | 清空后 `subNodeListJSON()` 必须是空数组 |
| `TestClearSubNodesOnEmptyIsHarmless` | 空列表上幂等 |

**Kotlin 侧没有测试框架**（`app/src/test` 不存在，加 JUnit/Robolectric 是另一件事），
所以第二、四条靠「编译通过 + 日志可验证」：

- 下次刷新后应出现 `[ui] 列表已更新：清空上一轮延迟 N 条、速度 M 条（排序回到默认）`；
- 如果走到了复位的分支，会出现 `[vpn] 上一次收尾未完成，已复位（本次重新连接）`。

这两行同时是「修复生效」的证据 —— 如果刷新后延迟仍然在，看 N 是不是 0，
就能判断是「没清」还是「清了又被贴回来」。

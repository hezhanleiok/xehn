# XEHN 版本历史与修复档案

> **这份文件是唯一的历史索引。** 每个版本的根因、实测数据和踩过的坑都在这里。
> 逐版本的原始发布说明在 `release/release-notes-*.md`，两者互为索引：
> 这份讲「为什么改、改完怎么验证」，发布说明讲「当时怎么跟用户解释」。
>
> 最后更新：2026-12-10（1.1.60）

---

## 0. 怎么用这份文件

排查一个「以前修过、现在又出现」的问题时：

1. 先在下面**按症状检索**找到版本号；
2. 再看该版本的「根因」一节 —— 里面写的是**当时验证过的机制**，不是猜测；
3. 如果结果是「这本来不是缺陷」，别再修一遍（这类结论反复被误报过，第 5 节列了清单）。

---

## 1. 按症状检索

| 你看到的 | 大概率是 | 版本 |
|---|---|---|
| 报的速度比实际低好几倍，还据此说「固定节点偏慢」 | 测速读固定 128/256 KiB 再除以总耗时，整个传输都在 TCP 慢启动里 | **1.1.65** |
| TUN 开着，WARP 和订阅都报 DNS 泄漏，解析器是 ISP | TUN 没有 IPv6 地址，`::/0` 还在物理网卡上；且清空 IPv6 解析器是空操作 | **1.1.64** |
| 订阅 + OpenVPN 出口下解析器是 ISP，出口 IP 正常 | openvpn 出站声明 `udp: true` 是假的，UDP 被 `continue` 甩给 DIRECT | **1.1.63** |
| 一次连接要几十秒，日志里有两个 32s 握手超时 | 握手窗口固定 32s，死中继各烧满一个窗口 | **1.1.60** |
| 全新安装连上后网页打不开 | 默认分流是「自定义」，规则集为空 | **1.1.60** |
| 节点永远只有九十几个、怎么刷都不涨 | VPN Gate 按来源 IP 返回子集，单视角上限就是全量 | **1.1.59** |
| 点「刷新」要等很久才开始干活 | 源是串行回退的，直连那 6 秒是纯等待 | **1.1.59** |
| 规则自动更新总是失败、只能停在旧库 | 下载走 GitHub 直连，且 Go 不读系统代理 | **1.1.58** |
| 国内站点延迟高、出口是境外 IP（分流只坏一半） | geoip.metadb 被截断，GEOIP 静默失效 | **1.1.57** |
| 首页国家/地区显示「—」 | 出口是 Cloudflare anycast，所有外部查询都失败 | **1.1.57** |
| speedtest 报 ERR_CONNECTION_CLOSED | QUIC 被 REJECT，Chrome 把 RST 当页面错误 | **1.1.57** |
| 有延迟的节点被判超时 | 握手成功但下载采样不足被当成失败 | **1.1.57** |
| 连上后数据面抖一下、像自动重连 | 会话中替换了 geosite/geoip | **1.1.57** |
| TUN 下 DNS 仍报泄漏，解析器是 ISP（出口在境外） | Windows DNS 客户端把 UDP/53 绑到物理网卡，查询没进 TUN | **1.1.56** |
| 谷歌能开，speedtest/fast.com 打不开 | Windows 11 把 223.5.5.5 升 DoH，被自己的规则永久 REJECT | **1.1.56** |
| OpenVPN 连接要 2–3 分钟 | 握手经 inbound，5 秒被掐断，32 秒窗口空转 | **1.1.56** |
| 测速把大半节点测成失败 | probe 同样被 5 秒掐断；中途取消被画成「失败」 | **1.1.56** |
| TUN 下点连接/断开黑框一闪 | `RemoveWintunDevice` 漏了 `CREATE_NO_WINDOW` | **1.1.56** |
| 固定了节点却连到别的节点 | 固定只存 id，列表刷新就丢；且失败后会换节点 | **1.1.55** |
| OpenVPN 连接要几分钟 / 最后报全部失败 | 底座自检用 5s HTTP 判冷隧道，健康端点被判死 | **1.1.55** |
| 固定了 UDP 节点，一直握手超时 | 内核 openvpn 出站只能走 TCP | **1.1.55** |
| 网络连接里堆了一堆「本地连接 N」 | wintun 适配器不回收 | 1.1.51 |
| 托盘退出后残留十几个 mihomo | 断开只杀记录的那一个 PID | **1.1.54** |
| TUN 下 DNS 全部泄漏（解析器是 ISP 的） | 境内解析器用明文 UDP 53，被 ISP 劫持 | **1.1.54** |
| 点启动/断开屏幕闪一下 | `pnputil` 没隐藏控制台窗口 | **1.1.54** |
| OpenVPN 刷新 90+ 节点只测出二三十个可用 | 总下载预算只够 32 个节点 | 1.1.53 |
| 连上一会儿就断、自动重连 | 探测串行 + 慢源吃掉预算 | **1.1.53** |
| 延迟测试十几秒 | 一次测试起两个核心 | 1.1.52 |
| 分流「正常」但大陆站点几乎不通 | 订阅模式丢了 `geosite:cn` 策略 | 1.1.52 |
| 订阅+Psiphon 时 DNS 泄漏 | 出口 TCP-only 但 DNS 仍是明文 UDP | 1.1.52 |
| 启动时窗口闪烁 | 先 Show 再改尺寸/移位/去标题栏 | 1.1.52 |
| 关闭软件后整机没网 | 代理/DNS/网卡没还原 | 1.1.48、1.1.45 |
| DNS 泄漏（解析走了家宽） | 默认解析器/nameserver-policy | 1.1.46、1.1.41、1.1.42 |
| MASQUE H3 连接很慢 | 冷启动探测超时太短 | 1.1.47 |
| 出口开关点不动 / 速率乱跳 | 禁用态没反馈、用错速率字段 | 1.1.44 |
| OpenVPN 断流后不恢复 | 修复路径没加载账号 | 1.1.43 |
| 升级后账号没了 | 账号文件不随目录迁移 | 1.1.40 |
| Psiphon 开了就全失败 | 基础端点选择 + 速度排序 | 1.1.39 |
| 内核不自动升级 | 只在文件缺失时才下载 | 1.1.38 |
| 改了分流预设但会话没变 | 没触发重连 | 1.1.37 |

---

## 2. 版本档案

### 基线 · 1.1.35（可回滚参照点）

`docs/BASELINE.md` 是完整快照，这里只记要点：

| 项 | 值 |
|---|---|
| 提交 | `6e9e864` · tag `baseline-1.1.35` |
| `XEHN.1.1.35.zip` | `0c0a0495…57e6b68c` |
| `xehn.exe` | `20445bd1…79875dc5af` |

**性能基线（超标即回归）**

| 指标 | 基线 | 视为回归 |
|---|---|---|
| 空闲连接态句柄增长 | ≈ 0 / 4min | > +50 |
| 空闲连接态内存增长 | ≈ 0 / 4min | > +5 MB |
| 连接态 CPU（8 核） | 2.5–2.8% | > 5% |
| 吞吐（HTTP/SOCKS5） | 1.43–1.74 MB/s | — |

**已知限制（不是缺陷，别修）**

1. **WARP 无出口的 DNS 检测会报「不一致」** —— 出口与解析器都在 Cloudflare 网内，只是 anycast 地理标注不同。假泄露，无法消除。
2. **同时开两个代理客户端** 时「系统代理已被其它程序改动」反复出现 —— 这是检测在工作。
3. **Psiphon / OpenVPN 出口的长期稳定性** 依赖外部中继，无法保证。
4. **mihomo 固定 1.19.33**，与 FlClash 的 1.19.34 差异未逐项验证。

---

### 1.1.36 — 断流与环境还原

无独立发布说明（并入 1.1.37 叙述）。要点：健康检查修复不再改动分流预设与 DNS 设置；
缺失内核时能说出缺的是哪一种；退出前先还原系统代理再杀进程，启动时自愈陈旧代理。

---

### 1.1.37 — 分流生效与 TUN 幽灵网卡

**症状**

- 切换「规则预设」后，界面显示已切换，但会话还在用旧配置。
- 已连接时改设置没有任何提示。

**根因**

`settings` 落盘了，但运行中的 mihomo 读的是**连接时渲染的那份 config.yaml**。
改预设不重连 = 改了个没人读的文件。

**修复**

- 切换预设写一行日志 `规则预设已切换为「绕过大陆」`。
- 已连接时弹「需要重新连接才能生效。现在重连？」，确认后自动断开重连。

> ⚠️ **这是 wintun 幽灵网卡第一次被记录**，但当时只当成「偶发」，没有根治 ——
> 真正的结构性问题在 1.1.51 才修好。

---

### 1.1.38 — 内核在线升级

**症状** 设置页点了升级内核，提示已是最新，但版本号没变。

**根因** `EnsureBinary` 只在 `core\mihomo.exe` **不存在**时下载，且固定下载
`defaultVersion`（v1.19.33）。文件已存在 → 直接跳过 → 永远不升级。

**修复** 拆成「确保存在」与「升级到指定版本」两条路径，已存在时按版本号比对。

---

### 1.1.39 — Psiphon 基础出口、速度排序、完整内核日志

**症状** 单层 AWG 能连；一开 Psiphon，5 个基础端点全部秒失败。

**根因** 基础端点选择把「冷但健康」的端点当成死的（首次 SOCKS 拨号同时触发
AWG/WG 握手，单次短超时直接判失败）；且没有按实测速度排序。

**修复**

- underlay 探测在 **15s 窗口内每 300ms 重试**，用 IP 字面量 `1.1.1.1:80` 做目标
  （隧道刚起时 DNS 还不通），`socks5Dial` 按 ATYP 0x01/0x04 发 IP 而不是当域名。
- 端点按实测速度排序，不再按延迟猜测。
- 内核日志完整落盘，便于事后归因。

---

### 1.1.40 — 账号不再随目录丢失

**症状** 升级到新目录后连接报错，账号像是没了。

**根因** 设备身份只存在工作目录里。换目录 = 换身份 = 判成新设备，触发重新注册
甚至限流。

**修复** 账号文件复制/迁移，与目录解耦；注册失败不再误判成「账号无效」。

---

### 1.1.41 — 绕过大陆的 DNS 分层

**症状** TUN + Psiphon 出口 + 绕过大陆，境内外解析行为都异常。

**根因** 单一 `nameserver` 列表承担了两种语义（境内直连 / 境外走出口），
且 `nameserver-policy` 没有 catch-all，未分类域名落到默认列表。

**修复** 境内解析器和境外 DoH 分开渲染；默认列表**绝不放国内解析器**。

---

### 1.1.42 — TUN 模式下的 DNS 守护

**结论先行** 用户那次「泄漏」很可能**根本没走隧道** —— 需要先证明流量确实在隧道里。

**修复** 引入 DNS 守护：TUN 模式下把物理网卡的解析器指向公共地址，让它们的查询
落到默认路由、由隧道回答。这是「第二解析器」（路由器）泄漏的唯一解法。

**配套** `dns-guard.json` 记录原值，退出时还原。

---

### 1.1.43 — OpenVPN 自愈修复 + 首次连接提速

**症状** OpenVPN 断流后彻底断开，日志显示修复路径跑了但没效果。

**根因** 修复路径**根本没加载账号** —— 没有凭据，重连必然失败，但日志看起来像
「端点坏了」。

**修复** 修复路径补齐账号加载；首次连接把不必要的串行步骤并行化。

---

### 1.1.44 — 出口开关可点了，速率读数不再是假的

**症状 A** 两个出口开关在禁用状态下**点击完全没反应**，连日志都不写。
**修复 A** 明确告知为什么开不了（画家与处理器共用同一个判断函数 `exitBlockReason`）。

**症状 B** 面板速率每秒乱跳、还会掉到 0。
**根因 B** 用的是 mihomo `/traffic` SSE 的 `up`/`down` 字段 —— 那是**上一个记账窗口的
增量，不是速率**。实测同一 transfer 内 9.8 KB/s ↔ 15 MB/s 乱跳。
**修复 B** 读 `upTotal/downTotal` 两次差分；首次采样 / 间隔 <0.5s / 计数器回退一律返回
`-1` 表示「未知」，不画。

---

### 1.1.45 — DNS 守护不再留下改不回去的状态

**症状** 非管理员启动后退出，机器**解不开任何域名**。

**根因** DNS 守护只做了一半：把 WLAN 解析器改成 `223.5.5.5/119.29.29.29`，
退出时因为没权限改回去。日志只有一行「请求的操作需要提升」。

**修复**

- 守护只在 `core.IsElevated()` 时安装，避免"半提交"。
- 提权会话留下的 guard，非提权启动也要能撤 —— 新增 `RestoreSystemDNSElevated`
  与 `proxy-helper dns-restore`。
- `dnsGuardResolvers` 必须是**真实可用的公共解析器**：即使崩在还原之前，机器只是
  「DNS 不走隧道」，不是「解析不了任何域名」。

---

### 1.1.46 — TUN 模式下的 DNS 泄漏（默认解析器选错了）

**一句话** 不属于 geosite 任何分类的域名被国内解析器明文解析，查询带着家宽源地址出去。

**决定性证据：ECS** `edns0-client-subnet` 无法伪造。

| 状态 | ECS |
|---|---|
| 泄漏时 | `171.11.145.0/24`（家宽真实地址） |
| 修复后 | `104.28.213.0/24`（WARP 网段） |

两源交叉验证：`whoami.ds.akahelp.net` 与 `o-o.myaddr.l.google.com`。

> ⚠️ **别用 `bash.ws/dnsleak/test/1` 判断** —— 固定 ID，返回别人的历史数据，会误报。
> 看 `core.log` 的 `[UDP] mihomo --> X:53 ... using Y`，或查 ECS。

---

### 1.1.47 — MASQUE H3 连接慢

**一句话** 不是端点差，是客户端**第一条探测请求的超时比 CONNECT-IP 建链还短**。

**根因** mihomo 的 masque dial 在首个请求时惰性触发。5s 探测上限取消请求 = **abort
掉它正在等的 CONNECT-IP 交换**；2s 后的重试从零开始又超时。

**取证** 最差健康冷启动 **7.18s**，热了 **0.71–3.04s**。

**修复** `coldProbeWindow(proto)`：MASQUE → `(9s, 12s)`，其余 `(5s, 9s)`。
`fetchExitProbe` 改为每请求独立 deadline，按剩余预算收敛。

> ⚠️ **看到「数据面验证失败」先用放宽超时复测**，别当端点质量结论。
> 曾据 5s 结论误判 3 个可用端点不通，还误归因到端点池。

---

### 1.1.48 — 退出后的环境清理 + DNS 泄漏复核

**一句话** 补掉四条「退出后没把机器还回去」的路径，并实跑复核 DNS 无泄漏。
**没有任何协议或测速参数改动**，行为与 1.1.47 一致。

**我们只改三样东西，后两样是整机的**

| 层 | 作用域 | 谁撤 |
|---|---|---|
| 系统代理 | HKCU（当前用户） | `restoreHostProxy` |
| 适配器 DNS | `netsh`（**整机**） | `restoreHostDNS` |
| TUN 网卡 | 整机路由 | 核心退出即消失（当时以为是这样） |

**四个缺口**

1. `giveUp` 的代理分支是 `if !prev.TUN && ...`，而 DNS guard 是 **TUN-only** → 这条路上两层都没撤。
2. `reapStaleSession`（每次订阅连接都跑）不恢复 DNS。
3. GUI 关闭的 10s 超时分支只清代理，而超时放弃的正是恢复 DNS 那一步。
4. **提权不对称**：`guardHostDNS` 只在提权时安装，但 `netsh` 设与撤**都要管理员**。提权会话留下的 guard，非提权启动**永远撤不掉**。

**DNS 复核结果（无泄漏）**

| 模式 | 结果 |
|---|---|
| 全局 | `:53` 查询 111 条，`using DIRECT` **0 条**，全 `using AWG WARP` |
| 绕过大陆 | 境内 `223.5.5.5 DIRECT` + `GeoSite(cn) DIRECT` —— 这是**设计** |
| 订阅 | 零条 `:53` 出站，全 `dns.google:443 using SUB-EXIT[日本]` |

**交付物**

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.48.zip` | `c9d08e12…0bfbd15` |
| `xehn.exe` | `F2A06F0B…FC5EB5E8` |

> 🚨 **`xehn.exe` 的 SHA256 一旦发布不能再重新构建**（重置 Microsoft 云信誉，
> 被 Smart App Control 拦）。1.1.48 的二进制不可覆盖重建，要改就发新版本号。

---

### 1.1.49 / 1.1.50 — 过渡版本

无独立发布说明。1.1.50 是当前用户手上最新的包（`2026-12-09 16:39` 构建），
**不含** wintun 的根治修复。

---

### 1.1.65 — 报的是慢启动，不是隧道

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.65.zip` | `8B0BCB58…746FEF64` |
| `xehn.exe` | `E472901C…5B9E53CD3` |

**症状** 速度数字比实际低一个数量级，而且程序拿它当判断依据。

- WARP 承载 + OpenVPN 出口，实测下行 100+ Mbps，程序报 **542 KB/s**（22 倍）。
- 订阅承载 + OpenVPN 出口，实测 6.8 Mbps，程序报 **413 KB/s**（约 2 倍）。
- 同一个数字还喂给中继排序，并在固定节点上打出「固定节点偏慢（≈N KB/s）」——
  于是「为什么这么慢」的日志本身是错的。

**根因 —— 载荷太小，整个传输都在慢启动里**

连接期的测速是这么写的：

```go
n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, int64(want)))
bps = int64(float64(n) / elapsed.Seconds())
```

`want` 是 128 KiB（普通出口）或 256 KiB（OpenVPN 出口）。在 100 Mbps 的链路上：

| 载荷 | 传完要多久 |
|---|---|
| 128 KiB | **10 ms** |
| 256 KiB | **20 ms** |

TCP 慢启动在这 10–20 ms 里连窗口都还没打开。所以测出来的不是隧道的速率，
而是「前 10 毫秒的速率」。慢启动不是隧道的属性。

更糟的是这个数字有两个下游消费者：`rememberVPNGateSpeed` 把它写回节点池排序，
`openvpnMinBps`/`warpMinBps` 拿它做门禁。一个 100 Mbps 的出口因为 542 KB/s
被打上「偏慢」，一个真慢的出口因为正好抖了一下而被保留。

**为什么「把载荷加大」不是答案**

256 KiB 是「比 128 KiB 大」推出来的，不是算出来的。任何固定字节数都只是
把慢启动的占比从 100% 降到某个数：1 MB 在 100 Mbps 上是 80 ms，仍在慢启动里。
问题的形状是**用字节数当时间**，换数字治不了。

**改法 —— 用时间窗口，不用字节数**

`sampleSteady`（`speedsample.go`）已经是项目里的稳态口径，之前只用在 WARP 端点排序上。
现在它成为所有测速的唯一入口：丢掉 warmup 前缀，按固定宽度分段，取**中位数**。

```go
connectWarmup = 600ms   // 丢弃的前缀
connectSeg    = 400ms   // 段宽
connectWindow = 1200ms  // 采样时长，3 段
connectCapBytes = 24MB  // 只是上限，且必须先采到 2 段
```

三个细节值得记：

1. **warmup 从首字节开始算，不是从请求开始算。** 这是第一次改完差点踩的坑：
   公共中继的 TTFB 常有 3–5 秒，从请求计时会让它「warmup 期间一个字节都没到」
   → 采不到段 → 被判成「无稳态」而失败。首字节延迟和慢启动是两个维度，
   一个想 4 秒然后跑 100 Mbps 的中继是好中继。
2. **门禁和测速是两件事，拆开了。** 原来「必须收满 want 字节」既是门禁又是测速。
   现在门禁是 `connectGateBytes = 64 KiB`（回答「有没有数据在动」），
   测速是窗口内的中位数（回答「多快」）。门禁必须远低于速度门槛
   （`openvpnMinBps = 150 KB/s`），否则「慢但能用」会在速度逻辑看到它之前就被判死。
3. **`want` 的含义从「必须收满」变成「请求上限」。** 请求 24 MB，1.8 秒后主动断开。
   对 Cloudflare 的 `?bytes=` 和 CDN 的 Range 都成立。

**节点池走另一套参数**

中继池每节点只有几百 KiB 预算（96 个节点要跑 4 分钟），套用连接期的 24 MB 上限
会把流量放大十倍。所以：

| | 连接期 | 节点池 |
|---|---|---|
| warmup | 600 ms | 200 ms |
| 段宽 | 400 ms | 150 ms |
| 每节点字节 | 24 MB 上限 | 512 KiB 上限（原 256 KiB） |
| 最少段数 | 2 | 1 |

`BytesPerNode` 从 256 KiB 翻倍到 512 KiB：200 ms warmup 之后在 10 Mbit/s 的中继上
还剩 0.15 秒可采。96 节点 = 48 MB，184 节点 = 92 MB，仍在 96 MB 上限内——
**预算永远不会成为判定**（1.1.59 那条铁律）。

**代价**

每次连接多约 1.8 秒。这是换准确数字的价格，没有别的办法：要观察稳态就必须
在稳态里待一会儿。`connectWindow` 由 `throughput_caliber_test.go` 钉住上限
（`warmup+window ≤ 2s`，且至少 3 段），防止以后被「优化」长。

**实测**

确定性证据在单元测试里（`TestSteadyCaliberSeesPastSlowStart`）：一条「前 1 秒
800 KB/s、之后 64 MB/s」的模拟链路，新口径报 **317 Mbit/s**，旧口径（整段平均）
报 **89 Mbit/s**——3.5 倍，与症状同量级。

真机对照（`TestLiveCaliberComparison`，订阅载体，本机）：

```
old caliber (256 KiB, n/elapsed):    285 KB/s
new caliber (steady median):        1221 KB/s
reference (100 MB whole average):   1671 KB/s
```

同一条隧道，旧口径低估 5.8 倍，新口径差 1.4 倍。后续几轮因为载体本身在抖
（参照值在 231–1091 KB/s 之间跳），单次数字不可比，但旧口径始终偏低。

**这不是「测速更准了」那么简单**

`MeasuredBps` 现在描述的是「连接这一刻这条隧道的稳态速率」，不是「这个节点的
最大能力」。抖动的链路上它仍会波动——那是链路的事实，不是测量的错误。
要判断节点能力应该看多次连接的分布，而不是一次数字。

**验证方法**

1. 日志里 `下行实测 ≈ N KB/s` 与 `speedtest.net` 同源测速应在同一量级。
2. WARP 承载 + OpenVPN 出口不该再出现「542 KB/s」这种数字。
3. 固定节点上「固定节点偏慢」的警告应该只在真的慢时出现。
4. 连接耗时应增加约 1.8 秒，`吞吐验证成功` 之前的那段。

---

### 1.1.64 — TUN 从来没有 IPv6 地址，所以整条 IPv6 都不在隧道里

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.64.zip` | `635B7F8B…324B0C5` |
| `xehn.exe` | `03925889…B680F1E89` |

**症状** TUN 打开，订阅模式和 WARP 模式**都**报 DNS 泄漏。ipspot 一次报 4 台解析器：

```
219.150.188.225   China - Chinanet   2 次
219.150.188.153   China - Chinanet   2 次
172.70.141.36     Singapore - Cloudflare   1 次
172.69.166.166    Singapore - Cloudflare   1 次
```

出口是 HK 节点（`64.110.104.30`）或 WARP（`104.28.245.200`），一半解析器却在国内。
**同一个 /24 在 1.1.63 的报告里也出现过**（`.233 / .17 / .29`），说明这是同一条通道。

**根因 —— 两个洞叠在一起**

1. **TUN 只建了 IPv4。** 内核启动时自己就把话说清楚了：

   ```
   [TUN] Tun adapter listening at: XEHN([198.18.0.1/30],[]), mtu: 1280, auto route: true
   ```

   第二个 `[]` 是 IPv6 地址列表，空的。mihomo 的 `auto-route` **只会为有地址的协议族**
   装默认路由，所以它只加了 `0.0.0.0/0`。物理网卡那条 `::/0`（`fe80::5`，metric 256）
   原封不动 —— 这台机器上有公网 IPv6：

   ```
   WLAN  fe80::5402:5697:420c:758%23
   WLAN  240e:33e:1722:c00:7085:a539:f8d:641   RouterAdvertisement
   ::/0  WLAN  fe80::5  256
   ```

   于是**所有 IPv6 流量都在隧道外面**。这不止是 DNS：任何 IPv6 网站都是真 IP 直连。

2. **清空 IPv6 解析器是空操作。** 双栈网卡原来走这条分支：

   ```go
   clearAdapterDNSv6(a.Alias)   // netsh interface ipv6 set dnsservers ... address=none
   ```

   实测（Windows 11 26200，路由器广告 `fe80::5`）：

   ```
   netsh interface ipv6 set dnsservers name=WLAN source=static address=none register=none validate=no
   → exit=0，无输出
   → Get-DnsClientServerAddress 仍然返回 fe80::5
   ```

   **退出码 0、什么都不改。** 守护因此报告「成功」，而机器上仍留着一台就在局域网里的
   解析器。Windows 把查询发给它，路由器转给电信，权威服务器看到的来源就是 `219.150.188.x`。

   第 1 条让 IPv6 出网，第 2 条让 IPv6 上有可用的解析器。**只修一条都还漏。**

**修复**

- `warp.go` 钉住两个前缀，`client.go` 显式渲染（不再依赖 mihomo 的默认值）：

  ```yaml
  tun:
    inet4-address: [198.18.0.1/30]
    inet6-address: [fdfe:dcba:9876::1/126]
  ```

  实测加了 `inet6-address` 之后 `auto-route` 会装上 `::/0 → TUN`，**metric 0**，
  压过网卡的 256；`fdfe:dcba:9876::/126` 是 on-link，只有 TUN 一条路。

- `dnsGuardResolversV6` 从公共 AliDNS（`2400:3200::1` / `2402:4e00::`，本身就是泄漏）
  改成 TUN 的 /126 对端 **`fdfe:dcba:9876::2`** —— 和 IPv4 的 `198.18.0.2` 完全同构：
  在网段内、不是本机地址，内核不会环回，只能交给 wintun，由 `dns-hijack: any:53` 应答。

- 双栈网卡不再「清空」，一律改成「替换」。`clearAdapterDNSv6` 删除。

- 新增 `LeakyIPv6Resolvers`：连接成功后重读一遍网卡解析器，把仍在隧道外的报进日志。
  链路本地地址（`fe80::…`）是默认路由**唯一抓不到**的一类，所以它值得单独盯一次。

**验证（全部本机实测，不是推断）**

| 步骤 | 结果 |
|---|---|
| `mihomo -t` 校验含 `inet6-address` 的配置 | 通过 |
| 起测试内核 | `XEHNTEST([198.18.0.1/30],[fdfe:dcba:9876::1/126])` |
| 看路由 | `::/0 → XEHNTEST  metric 0`，WLAN 那条 256 退居次席 |
| 网卡 IPv6 DNS 指向 `fdfe:dcba:9876::2` | `fe80::5` 被替换，只剩 TUN 地址 |
| 解析 A | `www.a.shifen.com 124.237.178.35` |
| 解析 AAAA | `www.a.shifen.com 240e:940:602:ffe:0:ff:b0ef:36e` |
| `LeakyIPv6Resolvers` 指向 TUN 时 | `[]`（不误报） |
| `LeakyIPv6Resolvers` 指向路由器时 | `[WLAN -> fe80::5]`（抓得到） |

**代价** IPv6 现在真的进隧道了。出口能承载 IPv6（WARP、多数订阅节点）就正常；
不能承载就快速失败、由 Happy Eyeballs 回退 IPv4 —— **失败可以，泄漏不行**。

**这一版澄清的三件事**

- 1.1.63 修的是 IPv4 那条（openvpn 假 `udp: true` → `continue` → DIRECT），是真 bug，但
  **不是唯一一条**。修完 IPv4 之后剩下的泄漏就是这里的 IPv6。
- 1.1.61 那三张截图确实是假泄漏（明文 :53 全部 `using SUB-EXIT`/`using OPENVPN`）。
- 「TUN 开比 TUN 关快」在 1.1.59 是巧合，与本版无关。

---

### 1.1.63 — OpenVPN 出口的「支持 UDP」是假的，DNS 一直在泄漏

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.63.zip` | `E5771741…AD28264` |
| `xehn.exe` | `7B4B8EED…976F9D3` |

**症状** 订阅 + OpenVPN + TUN，分流全局。出口 IP 是日本的 `60.96.38.196`，
但 ipspot 报 6 个解析器里 3 个是 `219.150.188.233 / .17 / .29` —— 河南电信。
「部分解析服务器归属地与出口国家不一致」。

**根因** `egressCarriesUDP` 认为 OpenVPN 出口能承载 UDP：

```go
if o.connMode == "subscription" {
    if o.openvpnMode {
        return true        // ← 因为 openvpn 出站声明了 udp: true
    }
```

但 `third_party/mihomo/openvpn` **只有 TCP 通道，没有数据报路径**。声明是假的，
`SupportUDP()` 却据此返回 true，于是：

```
CORE [UDP] mihomo --> 8.8.8.8:53 match Match using SUB-EXIT[OpenVPN Exit]
```

规则匹配到了 OpenVPN Exit，UDP 包却发不出去。mihomo 的规则循环里
`if metadata.NetWork == C.UDP && !adapter.SupportUDP() { continue }` 一旦命中，
`continue` 跳到的是**下一条规则**而不是下一个候选，最终落到 `MATCH → DIRECT`
—— 明文 UDP 53 从物理网卡出去，被 ISP 透明劫持。

**这跟 1.1.51 的 Psiphon 泄漏是同一个机制**，只是那次出口是 TCP-only 的 socks5，
这次是 TCP-only 的 OpenVPN。而且这次连 `connMode` 都不该参与判断：WARP+OpenVPN
在函数末尾 `return true`，泄漏方式一模一样。

**修复** `egressCarriesUDP` 在 `openvpnMode` 时返回 `false`，且判断放在
subscription 分支**之前**（出口决定一切，载体无关）。DNS 因此渲染成
`https://8.8.8.8/dns-query#SUB-EXIT`，走 TCP 穿过隧道。

**测试修正** `TestUDPCapableExitKeepsPlaintextResolvers` 原来把 OpenVPN 归进
「UDP 可用」那一组，断言它保留明文解析器 —— 那条断言本身就是这个 bug 的镜像。
现在它只测 WARP（真的支持 UDP），OpenVPN 由新增的三个测试断言必须走 DoH。

---

### 1.1.62 — 订阅模式下节点列表刷不出来

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.62.zip` | `126750B3…1E9CF9` |
| `xehn.exe` | `8D678FA5…97CB83` |

**症状** 订阅模式下点「刷新节点」，等很久列表不更新，日志是「其他出口 视角补充失败」。
连接本身正常（纯订阅能连上、能上网），只有节点列表这一路是死的。

**根因（三条叠在一起）**

1. **载荷 1.28 MB**。`/api/iphone/` 返回的 CSV 带每个节点的完整 ovpn 配置，实测
   `1,280,260` 字节。服务端**不支持压缩**：显式发 `Accept-Encoding: gzip` 仍然返回
   1,293,511 字节、`Content-Encoding` 为空，所以没有「请求压缩版」这条捷径。
2. **超时只有 6 秒**。通过订阅节点下载，实测 162 KB/s（7.7s）到 50 KB/s（25.3s）。
   6 秒必然失败，且失败是静默的（`supplementVPNGatePool` 设计成不打断刷新）。
3. **enrich 挤占同一个预算**。CSV 落地之后还有 `enrichVPNGateClasses` 的批量 POST
   （ip-api.com，每 100 个 IP 一次），客户端超时 15 秒，卡在同一个函数里阻塞返回。

1.1.61 把载体 DNS 从明文改成 DoH，解析 `www.vpngate.net` 要 2.5 秒（1.0s 连 1.1.1.1:443
+ 1.5s 连 8.8.8.8:443，都经节点），这 2.5 秒也进了同一个预算 —— 这是「1.1.61 之后才
刷不出来」的直接原因。明文 DNS 时代 UDP/53 只要几十毫秒，把这个问题藏住了。

**修复**

- 代理抓取独立超时 `vpnGateProxyFetchTimeout = 25s`（覆盖实测最坏 50 KB/s）；
  **直连仍是 6s**，封锁网络下那条路只会失败，多等一秒都是浪费。
- enrich 独立 3s 超时，拿不到分类信息就算了 —— 它只是排序的 tie-break。
- **并发竞速** `vpnGateSubFronts = 3`：三个订阅节点同时抓，先成功者胜，其余立即取消。
  串行时第一个节点（active，可能正是最慢的）会把超时吃满，用户要等 29–30 秒。

实测：修复前 3 个 front 全超时、18.6 秒、**0 节点**；修复后连续 5 次成功，
**10.9 / 11.7 / 12.0 / 12.5 / 15.8 秒**，每次 95–96 个节点。

**顺带修掉：状态栏延迟探测撞自己的拦截规则**

`directLatency()` 在 `st.Connected == false` 时每 2 秒跑一次，而**建连全程 `Connected`
都是 false** —— 于是整个 TUN 建连窗口里它一直在拨 `223.5.5.5:443`，正好撞上
`dnsGuardDoHBlockRules`（为防浏览器偷升 DoH 而 REJECT 该地址）。日志实证 14:04:33/:35/
:37/:39/:41 每 2 秒一条 `198.18.0.1 --> 223.5.5.5:443 using REJECT`，连接成功即停。
现在探测 `223.6.6.6:443`（同一 anycast 的备用地址，我们自己的 DoH 就在用、规则允许 DIRECT）。

---

### 1.1.61 — 订阅载体的 DNS 也加密，UDP 承载按实际能力判定

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.61.zip` | `E0BE4D5E…4966F16` |

- `subscriptionCarrierConfig` 的 `nameserver` 从明文 `1.1.1.1` / `8.8.8.8` 改成
  `https://1.1.1.1/dns-query#<node>`。载体那一层原来还是明文 UDP 53：出口在境外、
  DNS 在国内，整条链路的隐私是假的。`respect-rules: true` 加上把这两个 IP 钉到出口节点的
  规则，查询才真的跟着隧道走。
- `egressCarriesUDP` 改为按订阅代理的**实际能力**判定：`udp: true`，且传输不是
  ws/h2/http/grpc（这些跑在 CDN 上，UDP 常被中间层丢掉）。不支持 UDP 的代理下，
  mihomo 的 `SupportUDP()` 为 false，UDP/53 会跳过规则匹配直接 DIRECT —— 那才是真泄漏。
- 新增 `activeSubscriptionProxy` / `proxyCarriesUDP`，`renderSubscriptionConfig` 与
  `subscriptionCarrierConfig` 共用同一套「当前节点」解析。
- **已知副作用**（1.1.62 修掉）：DoH 解析 2.5 秒进了节点抓取的 6 秒预算，
  订阅模式因此刷不出节点列表。

---

### 1.1.60 — 死节点不再各烧 32 秒，默认分流改为「全局」

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.60.zip` | `0FD13364…B381DAA` |
| `xehn.exe` | `8D8F4839…A48145B` |

**症状** 一次连接要 84 秒；全新安装连上后网页打不开。

**根因（两条，互相独立）**

1. **握手窗口写死 32 秒**。1.1.59 实测一次 84 秒的连接里：
   `AUTH_FAILED` 3s + `AUTH_FAILED` 4s + **握手超时 32s** + **握手超时 32s** + 成功 3s。
   两个超时占 76%。但 `AUTH_FAILED` 已经证明底座通、中继活、TLS 在应答 ——
   之后再对「什么都不说」的中继等 32 秒，纯浪费。
2. **默认分流是「自定义」**，而全新安装的自定义规则集是空的 → 什么都不代理。

**修复**

1. 路径一旦被证明，后续节点的握手窗口 32s → **14s**。三种「已证明」：
   握手成功 / 返回 `AUTH_FAILED` / 端口从底座拨通。**第一个节点仍拿满 32s**
   （冷握手最慢见过 28s）。同一序列 84s → **约 43s**（握手 74s → 38s）。
   14s 不误杀的依据：实测成功握手 2–5s、死节点 31–32s 完全沉默，**双峰、无中间样本**。
2. 默认分流 `modeCustom` → `modeGlobal`；未知值也回退到全局。
   `legacyModeRule`（旧盘上的 `rule`）**仍映射到自定义** —— 用户当初选的就是它。
3. 固定节点低于 150 KB/s 时补一行提示：`固定节点偏慢…取消固定可自动选更快的出口`。
   仍然不会自动换掉固定节点。

**顺带澄清（1.1.59 日志）**

- **「TUN 开比 TUN 关快」是巧合**：慢的两次用的是固定节点 `us-98.199.42.72`（28 KB/s），
  快的几次是韩国节点（500+ KB/s）。测速记忆：US 4 个 17–29 KB/s，KR 30 个 261–644 KB/s。
  1.1.56 的 inbound 5s 修复对所有模式生效，不是只针对 TUN。
- **DNS 泄漏是假**：`core.log` 里所有明文 :53 全部 `using SUB-EXIT` / `using OPENVPN`，
  没有一条直连；三张图里没有任何境内解析器。出口韩国/解析器标日本是 Google anycast 的
  GeoIP 误标 + VPN Gate「韩国」节点实际落地日本。

---

### 1.1.59 — 节点池改为多出口并集，刷新不再等隧道

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.59.zip` | `D4CCB858…42C7143` |
| `xehn.exe` | `F39FB50E…B1EC936` |

**症状** 刷新节点永远只有九十几个；在封锁网络上点「刷新」要等很久才开始真正工作。

**根因（两条，互相独立）**

1. **串行回退**：直连 → 本机代理 → 订阅/WARP，一条失败才试下一条。封锁网络上第一条
   注定超时，那 6 秒是纯等待，等完才开始试能用的那条。
2. 🚨 **VPN Gate 按来源 IP 返回不同子集**。同一天同一时刻实测：

   | 视角 | 节点 | 国家 |
   |---|---|---|
   | 大陆（本机出口） | 99 | 11 |
   | GitHub Actions（Azure 美区） | 96 | 9 |
   | **重合** | **10** | — |
   | **并集** | **185** | **14** |

   runner 独有 HR / MX / PE，大陆独有 AR / ES / PH / UA / VN。
   **只从一个出口抓，上限就是 99**，剩下 86 个永远看不到。
   这也解释了为什么"多 API"没用：`vpngate.net` 302 跳 www、`api.vpngate.net` 不存在、
   `?country=` 参数被忽略 —— 只有一个源，但可以有很多视角。

**修复**

1. 便宜的源**并发竞速**（云端池 / 直连 / 本机代理），第一个成功的立刻上屏，
   1.5 秒内到齐的合并去重。不再有"等直连超时"那一段。
2. **第二视角补齐**：列表上屏之后，用另一个出口再抓一份并进来（订阅模式→导入节点，
   否则→临时 WARP 隧道）。`fetchVPNGatePoolViaWARP(allowScan=false)` 只用缓存端点，
   **绝不触发扫描**（1–2 分钟，用户没要求等）；失败静默，不把成功刷新变成报错。
3. 去重键 `IP + 协议 + 端口`（不是 IP）：同一志愿者常同时开 TCP 443 和 UDP 1194。
4. 端口权重：`TCP443` → `995/80/8080` → 高位 → UDP 垫底。只作同档 tie-break。
5. 云端节点池 `tools/vpnpool` + workflow，每 20 分钟发布 `nodes.json`。
   **镜像按新鲜度排**：`ghproxy.net`（1.5s，最新）→ jsDelivr（**分支别名有缓存**，
   purge 后仍返回 4 分钟前的快照）→ raw.githubusercontent（被墙）。

**不是累积** 两份数据都是"现在"的，存成一个快照、一个时间戳。上次刷新的节点不会带过来。

**已知限制** 18/99 个节点只有 UDP 配置，而内核 openvpn 出站只能拨 TCP —— 这部分结构性损失
要等内核支持 UDP 才能拿回。

---

### 1.1.58 — 规则下载改走 CDN 镜像，不再依赖 GitHub 直连

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.58.zip` | `7B971DA0…5496C02` |
| `xehn.exe` | `4C15D8D9…869B9059` |

**症状** 规则自动更新几乎每次都失败（`规则自动更新：检查失败`），用户只能停在旧库上。

**根因**

`geoDataTagURL` 是 `https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/`，
**GitHub 直连**。而且 `http.Client{Timeout}` 没有 Transport，Go 只读环境变量里的
`HTTP_PROXY`，**不读系统代理** —— 即使客户端已经连着，下载也不走隧道。

**修复**

1. **多源列表，CDN 优先**（实测结果）：

   | 源 | 结果 |
   |---|---|
   | `cdn.jsdelivr.net/gh/<repo>@release/` | **两个文件各 ~1s 下完（4.4 MB / 8.5 MB）** |
   | `fastly.jsdelivr.net/...` | 可用 |
   | `ghproxy.net` | 206 + 真实字节 |
   | `gh-proxy.com` | 206 + 真实字节 |
   | `github.com` 直连 | 最后兜底 |
   | `ghfast.top` / `gh.llkk.cc` / 其余 8 个 | **实测不可用，已剔除** |

   jsDelivr 直接服务仓库的 `release` 分支，**请求路径里没有 github.com**，
   所以国内直连就能下。

2. **已连接时走代理**：`GeoHTTPClient(proxyAddr)` 把 mixed port 设为 Transport 的
   Proxy。这才是「连接后就能更新」成立的前提 —— 之前 Go 根本没看系统代理。

3. **全部失败时弹框**：`ErrGeoNoRoute` 由 GUI 转成一条明确指令 ——
   先连接任意协议，再回「设置 → 分流」重选一次「绕过大陆」，下载会走当前代理。

4. **版本比较改用 Content-Length**：jsDelivr 的 HEAD 只给 `Content-Length`，
   没有 ETag/Last-Modified。原来的 `remote.empty()` 会把它判成「未提供版本标识」
   然后永远跳过检查 —— 等于没有更新器。现在 Size 是主键，ETag 有则再比一次。

5. **记录下载源**（`geo-auto.json` 的 `mirror`）：不同 CDN 对同一对象的校验值不同，
   不记录来源会导致每次启动都「发现新版本」并重下 13 MB。

---

### 1.1.57 — geoip 被截断导致分流半失效、国家不识别、QUIC 误伤、测速误杀

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.57.zip` | `AE0149F7…E25D95` |
| `xehn.exe` | `2CEB61B6…3428CF23` |

**症状**（1.1.56 实测）

1. 分流测试里**国内站点延迟 200–500ms，出口 IP 是境外 CDN** —— 分流「只坏了一半」。
2. 首页「国家/地区」一直是 `—`，转圈出不来。
3. `www.speedtest.net` 报 `ERR_CONNECTION_CLOSED`，谷歌正常。
4. 96 个节点测完剩不到一半可用。
5. 日志 `规则自动更新失败…: geoip.metadb: unexpected EOF`。
6. 会话进行中数据面探测失败一次（1/3），10 秒后恢复，看起来像「自动断开重连」。

**根因与修复**

**① geoip.metadb 被截断后写进了正式位置**

`fetchToFile` 只校验「最小字节数」（512 KB），而 geoip.metadb 约 8 MB。TCP 半关闭时
`io.Copy` 可能返回 nil，于是一个 2 MB 的截断文件通过了门槛、被 rename 到正式路径。

修复：加 `Content-Length` 校验（服务端声明多少就必须收到多少）；下载前备份旧文件，
校验失败自动回滚；成功才删备份。

**② 截断的 metadb 能加载，但 GEOIP,CN 什么都匹配不到**

mihomo 不会因为尾部截断就拒绝启动，`GEOIP,CN` 静默失效 —— 域名级分流（GEOSITE）
照常工作，所以「一半好一半坏」。这就是症状 1。

修复：启动时解析一次数据库（`validateGeoOnStart`），失败则
**本次分流只用域名规则**（丢掉 GEOIP 规则，而不是带着坏数据跑），并自动重新下载。

**③ 国家识别全靠外部 API，Cloudflare anycast 出口全部失败**

出口 IP 是 `104.28.x.x` 时，`cdn-cgi/trace` 走不通、`ipify`/`ip-api` 也 EOF，
国家就空着。修复：订阅模式下用**导入节点自带的 cc**（`HK-trojan 3` → HK）兜底。

**④ QUIC 用 REJECT，Chrome 把 RST 当成页面错误**

`www.speedtest.net` 用 Alt-Svc 声明 h3。UDP/443 被 REJECT 后 Chrome 直接报
`ERR_CONNECTION_CLOSED`，而不是安静地回退 TCP。改成 **REJECT-DROP**：数据报静默丢弃，
Chrome 的 QUIC 探测约 300ms 超时后走 TCP。

**⑤ 有延迟、没速度的节点被判成超时（用户明确指出的问题）**

握手成功但下载采样不足（4 秒内 < 8 KB）时，旧代码设 `Err`，列表画「超时」。
一条 12 秒握手、前几秒慢启动的家宽线路就此被丢掉 —— 这是 96 个节点剩不到一半的
主要原因。

修复：握手成功即视为**可用**，只标记「速率未测出」（`HandshakeOnly`），保留延迟、
计入成功数；下载窗口 4 → 6 秒。

**⑥ 握手预算被折半，20–28 秒的中继必然判死**

`probeAttemptBudget` 为了「留第二次机会」把 32 秒折成 16 秒，而实测中继需要 20–28 秒。
改成**一次 delay 调用用满 20 秒**（delay 不会「重头开始」，折半的理由已不存在），
单节点预算 32 → 36 秒。

**⑦ 会话进行中替换 geosite/geoip**

mihomo 把数据库读进内存后一直用着，运行中替换文件正是「连上后数据面抖一下」的来源。
现在**已连接时只检查不替换**。

---

### 1.1.56 — TUN 下 DNS 真泄漏、OpenVPN 握手被 5s 掐断、TUN 黑框

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.56.zip` | `C7D61ACB…007C7C74` |
| `xehn.exe` | `B8B7DF79…9D5677B1` |

**症状**（用户 1.1.55 实测，全部在订阅模式 + TUN + 绕过大陆下）

1. 不开出口：第一次连接很快，但 `speedtest.net` / `fast.com` 打不开，谷歌正常。
2. 断开重连同一节点明显更久。
3. OpenVPN 出口：刷新节点很快，但延迟/速度测试把大半节点测成失败（96 个只剩 14 个有速度）。
4. OpenVPN 连接要 2–3 分钟才成功。
5. DNS 泄漏：OpenVPN 出口报中国电信解析器；纯订阅也报；Psiphon 报「未泄漏」但解析器全是国内 ISP。
6. TUN 模式点连接/断开，黑框一闪。

**根因与修复**

**① DNS 泄漏是真的，根因是 Windows DNS 客户端按网卡绑定（不是 mihomo 配置）**

guard 把网卡解析器设成 `223.5.5.5 / 119.29.29.29`，理由是「公网地址会走默认路由进隧道」。
这对 TCP 成立，对 **Windows DNS 客户端的 UDP/53 不成立**：它用 `IP_UNICAST_IF` 把套接字
绑到**拥有该解析器的网卡**，源地址是 WLAN 的，路由查找因此选中物理网卡 —— 查询从头到尾
没进过 TUN，ISP 的透明 :53 劫持直接应答。

同一份 ipspot 报告里既有 Cloudflare/Google（TCP DoH，进隧道）又有 China Telecom
（UDP 明文，出网），就是这条路径分裂的签名。

修复：guard 指向 **TUN /30 的对端地址 `198.18.0.2`**。不是 `.1` —— 那是本机接口地址，
Windows 会内核环回，包不进 wintun。`.2` 在网段内但不是本机地址，路由只有 TUN 一条，
`dns-hijack: any:53` 直接应答。设置后立刻解析一次国内域名，失败就还原快照
（宁可泄漏也不要断网）。

**② 网站打不开：Windows 11 的 DoH 自动升级被我们自己的规则永久 REJECT**

`223.5.5.5` 是「已知公网解析器」，Windows 11 会自动把它升级成 DoH，而
`dnsGuardDoHBlockRules` 把 `223.5.5.5:443` REJECT 掉。core.log 里每 **2 秒**一条
`--> 223.5.5.5:443 ... using REJECT`，从连接一直持续到断开。DNS 客户端卡在 DoH 探测，
部分域名解析超时 → 页面打不开；谷歌因为走 Chrome 自己的 Secure DNS 反而正常。

换成 benchmark 网段地址后，它不再是 DoH 候选，循环从根上消失。

**③ QUIC 规则误伤国内**

`AND,(DST-PORT,443),(NETWORK,UDP)),(NOT,(GEOSITE,cn)),REJECT` 在没有 QUIC sniffer 时
拿不到域名，`NOT GEOSITE,cn` 恒真 —— core.log 实证 `220.181.174.98:443`（百度）也被
REJECT。修复：sniffer 增加 `QUIC: ports: [443]`，规则才能真正只拦境外 QUIC。

**④ OpenVPN 连接 2–3 分钟：握手被 inbound 的 5 秒上限掐断**

预热经 mixed-port 发 HTTP，mihomo inbound 5 秒就放弃拨号，而冷中继要 7–28 秒。
于是每次请求 5 秒收 502、重试从头开始，32 秒窗口纯空转；6 个候选 × 32 秒。
日志实证：`03:11:03 → 03:13:22`（139 秒），5 个节点各 32 秒超时。

修复：改用核心自己的 `/proxies/OpenVPN Exit/delay` —— 它跑**出站自己的握手**，超时由
调用方给，完全不经过 inbound。窗口对齐 `handshake-timeout`，候选 6 → 4。

**⑤ 测速误杀同源**

`probeHandshake` 也经 mixed-port（同样 5 秒上限），且 `probeHandshakeAttempt` 只有 9 秒，
冷中继根本握不上 —— 这不是节点死，是探针不等它活。

修复：同样走 delay 接口，单次 20 秒；`PerNodeTimeout` 42 → 32 秒；并发 14 → 10
（14 路并发把同一个前置节点打到限流，后面批次失败与中继质量无关）；
**取消不再标失败** —— 之前中途取消会把没测到的节点画成「失败」，看起来就是「节点被测没了」。

**⑥ TUN 黑框**

`RemoveWintunDevice` 直接 `exec.Command("pnputil", ...).Run()`，**没设**
`CREATE_NO_WINDOW`。同文件的 `runPnputil` 有，这个函数漏了。它每次连接（清理残留）
和每次断开（删自己的网卡）都会被调用 —— 正好是用户说的「点连接或断开都闪一下」。

修复：改用 `runPnputil`。

**待真机验证**

| 检查 | 通过标准 |
|---|---|
| 三种出口的 ipspot DNS 检测 | 解析器全部在出口侧，无国内 ISP |
| OpenVPN 连接耗时 | 首个候选成功时 < 15s |
| 96 节点测速 | 成功率显著高于 14/96，且中途取消不产生「失败」 |
| 连接/断开 | 无黑框闪烁 |

---

### 1.1.55 — 固定节点真正生效、底座自检误杀、UDP 节点

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.55.zip` | `65EAA062…2E4DA10C` |
| `xehn.exe` | `F0C4C34E…7DE32BD7` |



这一版只解决一件事：**用户固定哪个节点，就必须用哪个节点**。顺带挖出两个让
「连接要几分钟」的真凶。

#### ① 固定节点形同虚设（三处独立原因）

| 原因 | 证据 |
|---|---|
| 固定只存 `country-ip-port` 字符串，VPN Gate 刷新后该地址不在新列表里 → 退回自动选点 | 无头复现：`connect --openvpn` 忽略了 settings 里的 `openvpn_node`，日志显示「固定节点 X 不在当前列表中」后连到了 `fi-84.251.51.12` |
| **CLI 路径根本不读设置**（只有 GUI 调 `s.apply(&o)`） | `grep "\.apply("` 只有 3 处，全在 GUI；health 路径另读一次，CLI 没有 |
| 固定节点失败后会**换别的节点**继续试 | 代码里 `pinGaveUp` 之后接着遍历其余 relay，用户看到的是「设置里还显示我固定的那个，实际出口是别的国家」 |

修法：
- 新增 `pinned-relay.json`，固定时**连节点本体一起存**（地址、端口、整份 .ovpn）。
  列表里没有就把它补回候选表，排序时仍然排第一。
- `runConnectOpenVPN` 自己读设置补 `region`/`pin`（没有对应命令行参数，不存在覆盖冲突）。
- **硬固定**：固定后只试这一个 relay，只换基础端点（载体）。全部失败就**明确报错**，
  不再偷偷换节点 —— 报错文案直接说明「已按你的固定选择停止」。

真机验证：固定 `jp-220.57.96.201-1946` → 44 秒连上，出口 IP `220.57.96.201`，
吞吐 619 KB/s。固定 `jp-118.240.172.98-1472`（已下线）→ 报「在 5 个基础端点上都没握手成功」，
没有换节点。

#### ② 底座自检把健康端点判死（连接几分钟的主因）

`probeBaseEndpoint` 用 `http://www.gstatic.com/generate_204` 判断底座能不能转发数据，
而 mihomo 的 inbound 拨号超时是 **5 秒**，AWG 冷握手实测最差 **7.18 秒**。

于是自检在**每一个**健康端点上返回 502 → `markEndpointDead` 写进扫描缓存 →
下一次扫描少一个端点 → 最终「no working endpoint found」。

真机证据：一次连接里 5 个基础端点全部报「无法转发数据（HTTP 502）」，
而同一时刻用第一个端点建立的会话正在正常跑流量。

修法：自检改成**经 SOCKS 拨 `1.1.1.1:80`（IP 字面量，不依赖 DNS）**，
单次 9 秒、最多 3 次 —— 就是 `docs/ENGINEERING-NOTES.md` 里早写下的
「underlay 探测必须重试，单次 5s 会把冷但健康的端点判死」，这条规则之前只用在
Psiphon 探测上，底座自检漏了。

#### ③ UDP 传输的节点永远连不上

VPN Gate 列表里 14/98 个节点的 profile 是 `proto udp`。实测 3 个（JP×2、KR）
全部烧满 32 秒握手窗口、核心日志里 24 条 `context deadline exceeded`，
而同载体的 TCP 节点 10–20 秒建链。

mihomo 的 openvpn 出站经 `dialer-proxy` 拨号，是 TCP 形状的 dialer，UDP 传输建不起来。

修法：
- 候选排序把 UDP 节点**降级到最后**（不删除，将来内核支持还能用）；
- 节点测速遇到 UDP 直接返回原因，不再白烧 42 秒；
- 固定了 UDP 节点时**立刻**报错并说明，不再重试 5 次（实测 220 秒 → 8 秒）。

#### ④ 附带：固定节点失败不再把 5 个载体全试一遍

中继自检确认「端口可拨通、失败在握手」之后，第 2 个载体失败就停 ——
死中继在每个载体上都一样死，实测 187 秒降到约 75 秒。

#### ⑤ 阶段日志进 `xehn.log`

`stageMsg` 原来只喂 GUI 内存面板，CLI 完全没有 sink。现在同时 `log.Printf`，
GUI 下进 `xehn.log`、CLI 下进 stderr —— 「连接失败」的报告终于能自带决策链路。

---

### 1.1.54 — DNS 泄漏根治、进程残留、控制台闪烁

三个都是实测定位的，附真机凭证。

#### ① TUN 下 DNS 全部泄漏（截图证据：解析器是 ISP 的）

用户截图：出口日本/新加坡，DNS 解析器却是 `123.161.62.177`、`36.99.143.37`
（都是河南电信）。日志证实 `223.5.5.5:53 match GeoIP(cn) using DIRECT`。

**根因**：境内解析器用明文 UDP 53。国内 ISP 劫持**所有** UDP 53（不看到达地址），
所以查询实际由 ISP 回答 —— 出口藏起来了，解析记录却全被看见。

**修复**：境内也走 DoH（`223.6.6.6` / `1.12.12.12`）。

用**备用** IP 而不是 223.5.5.5/119.29.29.29，是因为后者是 host DNS guard 指向的地址，
而 `dnsGuardDoHBlockRules` 会 REJECT 到它们的 443/853（防浏览器偷升 DoH 绕过劫持）。
自己用同一 IP 会被自己的规则拦掉 —— 实测 `223.5.5.5:443 ... using REJECT`，
境内域名全部返回空。

真机验证：`223.6.6.6:443 match GeoIP(cn) using DIRECT`，明文 `:53` 计数 **0**，
百度 200/0.12s、Google 200/1.2s。

#### ② 托盘退出残留十几个 mihomo

`runDisconnectCmd` 只杀 `state.CorePID` 一个。但每次连接重试、健康修复、
OpenVPN 探测、延迟测试都各起一个核心，只有最后一个的 pid 被记录。

**修复**：杀完记录 pid 后再全量清扫（按镜像路径逐个复核，不误杀别人的 mihomo）；
GUI 退出的 10s 超时兜底里也加一次。

真机验证：手动起 3 个核心 → 全部扫掉。

#### ③ 点启动/断开屏幕闪一下

TUN 每次连接/断开都删建 wintun 设备，走 `pnputil`，而 `runPnputil` **没隐藏控制台** ——
每次都闪一个黑框。`netsh`、核心进程、watchdog 都已隐藏，只有它漏了。

**修复**：`CREATE_NO_WINDOW`。

#### 仍待定位（需要现场日志）

- **MASQUE H3 连接十几分钟、3–4 MB/s**（此前 15 秒、30–40 MB/s）
- **Psiphon / OpenVPN 出口速度低**

这两项本轮没有可复现的日志凭证，不做猜测性修改。

#### 交付物

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.54.zip` | `17945957…C1D5F9` |
| `xehn.exe` | `BD3B44B1…6EBC55E3` |

---

### 1.1.53 — OpenVPN 误杀、探测误判、资源复查

#### ① 90+ 节点只测出二三十个可用（最主要）

**算术**：`TotalBytes` 固定 16 MiB，`BytesPerNode` 512 KiB → **只够 32 个节点下载**。
第 33 个之后拿到 `errProbeBudget`，而调用方只认 `Err == nil && Bps > 0` 为成功 →
全部画成红色「超时」。99 个节点 → 32 个能测，与用户看到的「二三十个」完全吻合。

**修复**：预算按节点数缩放（上限 96 MiB）；预算用尽但**握手成功**的节点是新状态
`partial` —— 显示握手延迟、不显示速度、不标红。`BudgetSkipped()` 是唯一判据。

> 教训：**全局计数器不能决定单个项目的成败**，否则结果随列表长度漂移。

#### ② 连上一会儿就断、自动重连

两个独立原因：

**a. 探测串行，判定取决于哪个源恰好慢。** 实测某订阅出口（364 KB/s 正常）：
`speed.cloudflare.com` 返回 2xx 但 **body 为空**（被限流），耗掉整个单源上限；
`api64.ipify.org` 超时；预算耗尽 → 判「隧道已死」。而同一时刻 jsdelivr 拉 269 KB 完全正常。
健康守护连续 3 次判死 → 重启出口。

**修复**：5 个源**并发，先成功者胜出**；预算 9s → 16s（9÷5 只够试 2 个源）。

**b. 下载测速只有 Cloudflare 一个源。** 同上被限流时判「下载测速失败」。
**修复**：走 `throughputFallbackURLs` 全链（cloudflare → jsdelivr → googleapis → unpkg）。

另外新增一个**只证可达**的源（静态 CDN 对象）：不提供出口 IP，只证明字节穿过了隧道。
「隧道活着但不知道 IP」远好于「把活的隧道判死」。

#### ③ 测试时间过长

99 节点 / 并发 10 / 单节点 42s = 最坏 7 分钟。
**修复**：并发 → 14（探测内核 26 MB/个，14 个约 370 MB）；
跳过端口预检时回收那 6s（42 → 36s）；单节点采样 512 → 256 KiB（99 节点从 50 MB 降到 25 MB）。
最坏 **4.3 分钟**。

#### ④ 轮询路径里还剩两处新建 http.Client

| 位置 | 频率 | 处理 |
|---|---|---|
| `fetchV6State`（经 `checkDataPlane`） | 每 10 秒 | 按端口缓存 |
| `probeDNSTunnel` | 每次连接/重试 | 复用 `exitProbeClient` + 独立 deadline |

`exitProbeClient` 刻意不带 Timeout，复用时必须自挂 `context.WithTimeout`，否则死隧道上永久挂住。

#### ⑤ 局域网共享：半填凭据曾是开放代理

`lanAuth` 只在两个字段都非空时赋值 → **只填用户名**时渲染的是**无认证开放代理**，
而提示语「需同时填写才生效」读起来像"共享没开"。现在半填 = 按关闭处理，提示语也改明。

#### ⑥ CLI 的 `--dns-leak` 默认值改成 true

原来默认 false，headless `xehn connect` 渲染的配置比 GUI 弱（无 respect-rules、
无 proxy-server-nameserver）。现在与 GUI 一致，`-dns-leak=false` 可显式关闭。

#### 全矩阵实测（真机）

| 组合 | DNS 出站 | 判定 |
|---|---|---|
| 订阅 + 系统代理 | 境内 `223.5.5.5:53 DIRECT`；境外 `1.1.1.1:443 using SUB-EXIT` | 无泄漏 |
| 订阅 + TUN | 同上 + `dns-hijack: any:53` | 无泄漏 |
| 订阅 + TUN + 双栈 | 8 次全 DIRECT（境内），明文 8.8.8.8/1.1.1.1 **0 次** | 无泄漏 |
| WARP + 系统代理 | 全部 `using AWG WARP` | 无泄漏 |
| 局域网共享 | 监听 `0.0.0.0`+`[::]`，无认证 407 / 带认证 204 | 正常 |
| IPv6 双栈 | TUN 拿到 `fdfe:dcba:9876::1/126`，v6 出口为代理段非本机段 | 过隧道 |

分流实测（TUN + 绕过大陆 + 订阅）：

```
sg.tgalileo.com        GeoSite(cn)              → DIRECT      （0.07s）
activity.windows.com   GeoSite(geolocation-!cn) → SUB-EXIT
```

资源实测：系统代理 70 MB / TUN 92 MB / 探测内核 26 MB。

静态矩阵测试覆盖 **50 种组合**（2 连接模式 × 2 捕获 × 3 地址族 × 4 分流预设 + LAN），
并用核心自身的 `-t` 校验每种渲染结果都能被解析。

#### 交付物

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.53.zip` | `F7816268…DF795C` |
| `xehn.exe` | `7DDFAB17…7D41F59C` |

---

### 1.1.52 — 分流、DNS 泄漏、延迟测试速度、启动闪烁

四个用户报告，四个独立的根因。

#### ① 订阅 + 绕过大陆：`geosite:cn` 策略整条消失

**渲染出的 config.yaml 是直接证据**：只有 `"geosite:geolocation-!cn"` 一条策略，
`"geosite:cn"` 不存在，而日志却打印 `dns=split(cn=223.5.5.5 ...)`。

根因在 `renderSubscriptionConfig`：

```go
if opts.dns == "" { opts.dns = "8.8.8.8, 1.1.1.1" }   // 为了 CDN front 不被国内解析器答成坏边缘
```

而 `domesticDNSList` 用「`o.dns` 是否为空」判断「用户有没有自己配」。这一填，它就认为用户选了境外 DNS，
不再兜底 → `haveCN=false` → `nameserver-policy: "geosite:cn"` 整条不渲染。

**后果**：境内域名走境外 DoH 解析，`GEOIP,CN,DIRECT` 仍让它直连 —— 每个大陆站点都在用境外解析器给的地址直连。
ipkkm 因此显示「分流正常」但大陆站点 6%。

**修复**：`dnsForeignDefault` 记住「这是模式默认值」，`domesticDNSList` 把「空」和「等于默认值」同等对待。

> ⚠️ **日志与实际渲染必须同源**。这次日志说 cn=223.5.5.5、配置里却没有，排查时差点被日志骗过去。
> 现在渲染和日志用同一判据。

#### ② 订阅 + Psiphon：DNS 明文泄漏

`egressCarriesUDP` 先判断了 `connMode == "subscription"` 就返回 true，**没看 psiphonMode**。
订阅的载体是用户节点，但出口是 Psiphon 的 socks5（TCP-only）。于是 DNS 保持明文 8.8.8.8，
mihomo 的匹配器遇到 UDP + 不支持 UDP 的代理会 `continue` 到末尾落 DIRECT。

日志证据：同一 `IP-CIDR,8.8.8.8/32` 规则下，TCP 走 `SUB-EXIT`，UDP 却 `doesn't match any rule using DIRECT`。

**修复**：先看出口类型再看待载体 —— `if o.psiphonMode { return false }`。

#### ③ 延迟测试慢 3 倍：一次测试起了两个核心

实测**单次核心启动要 32 秒**（复制 61 MB 核心 + 13 MB geo 并强制刷盘）。而一次延迟测试起两个：
一个测延迟，一个测国家。

**修复**：合并成一个核心（端口预留 + `listeners:` 一起渲染）。

顺带发现纯浪费：节点名已带国家（`HK-vless`），`ProxySpec.CC` 早就填好了，但国家探测只按
「测速是否有结果」过滤，把 20 个已知国家的节点全探了一遍（5.4 秒）。

| 阶段 | 耗时 |
|---|---|
| 修复前（两个核心） | 16.4s |
| 合并核心 | 10.6s |
| 合并 + 跳过已知国家 | **5.2s** |

> 📌 **延迟数值本身不是 bug**。实测 FlClash 同一订阅显示 781–7706ms，我们 ~620ms（更低）。
> 已用 A/B 排除：预解析 hosts（排除 DNS）、IP 直连、HTTP vs HTTPS URL —— 延迟都没变化。
> 关闭 `unified-delay` 反而涨到 2000–4700ms，说明该优化已生效。慢是 CDN front + ws + tls 的 4 RTT 特性。

#### ④ 启动闪烁：窗口先显示再调整

```go
mw.Show()                      // ← 用户已经看见了
u.stripCaptionBar()            // 标题栏消失
u.fitDesignWindow()            // 尺寸跳一下
u.constrainWindowToWorkArea()  // 位置跳一下
```

**修复**：几何在 Show 前摆好，`Show()` 成为唯一可见时刻。`stripCaptionBar` 必须留在 Show 后
（walk 在显示时才应用窗口样式）。

#### ⑤ 探测预算算不过来（影响 Psiphon 断线）

预算 9s、单源 5s、4 个源 → 只能试 2 个。第 3、4 个（cloudflare trace、amazonaws）从没被试到，
而它们恰恰是能救回被过滤出口的。日志里三次失败全指向第 2 个源 `api64.ipify.org`，然后无谓重启 Psiphon。

**修复**：`probeBudget = 3*probeTimeout + 1s = 16s`，至少试满 3 个源。

#### 交付物

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.52.zip` | `F0FEE575…F4DA2A` |
| `xehn.exe` | `05D0B778…1FBA23B` |

---

### 1.1.51 — wintun 适配器不再累积（本轮）
#### 症状

Windows「网络连接」里堆了 **18 个「本地连接 N」**，描述全是 `Wintun Userspace Tunnel`。

#### 根因（实测，不是推断）

**实测样本**：创建一个名为 `XEHNPROBE` 的 wintun 适配器，**正常 Close 后退出**，
设备仍然留在系统里：

```
pnputil → SWD\Wintun\{BEBC8731-…}  Status=Disconnected  Desc="sing-tun Tunnel"
注册表  → …\Control\Network\{类GUID}\{BEBC8731-…}\Connection\Name = "XEHNPROBE"
```

**所以正常会话也会留下一个适配器，不只是崩溃。** 而旧代码为了躲开残留设备，
`newTunDeviceName()` **每次连接都生成随机名** `XEHN-xxxxxx`（sing-tun 用
`MD5("wintun"+name)` 派生设备 GUID，名字变则 GUID 变，绕开 `0xC0000035`）。
于是旧设备再也没有人打开、也没有人删除 —— **一次会话 = 一个永久网卡**。

清点当时机器：**25 个** wintun 设备（18 个 `ROOT\WINTUN\0000..0017` +
7 个 `SWD\Wintun\{GUID}` 无连接的幽灵），安装时间戳集中在 `12-09 14:08:55~56`。

#### 修复：三处，缺一不可

**① 稳定名字**（`connect.go`）

```go
const tunDeviceName = "XEHN"   // 所有会话复用同一个设备
func newTunDeviceName() string { return tunDeviceName }
```

**② 连接前清孤儿**（`connect.go`，仅在提权时）

稳定名字会被上次崩溃留下的幽灵设备占住。连接前先 `CleanStaleWintun()`，
再复用名字 —— 这正好把「制造残留」变成了「回收残留」。

**③ 退出时删除自己的适配器**（`connect.go` / `gui_native_windows.go` /
`connect_sub.go`，挂在与 `restoreHostDNS()` 相同的收尾点）

即使 Close 干净也会留下设备，所以**断开时必须删**。三处入口：

| 路径 | 位置 |
|---|---|
| CLI 断开 | `runDisconnectCmd` 末尾（核心已停之后） |
| GUI 关闭窗口 | `restoreHostDNS()` 之后 |
| 订阅连接前 | `reapStaleSession` |

#### 归属判断：这是最容易写错的一行

`pnputil` 的 `DeviceDescription` 对**所有** wintun 适配器都是 `sing-tun Tunnel`
（tunnelType 参数），**不含设备名**。所以第一版按描述匹配 `XEHN-*` 的代码
**永远匹配不上** —— 会报"已清理干净"而实际一个都没找到。

正确做法：从注册表 `Control\Network\{类GUID}\{设备GUID}\Connection\Name` 读**连接名**。
实测验证：

```
id=SWD\Wintun\{BEBC8731-…}  name="XEHNPROBE"  ours=false
                                                ↑ 探针名不在 XEHN/XEHN-* 规则内，正确判为"不是我们的"
```

**只删同时满足两个条件的设备：**

- `Started == false`（正在被使用的**永远**不删 —— 可能是我们自己的活隧道，也可能是别人的）
- 名字是 `XEHN` 或 `XEHN-*`（Tailscale / WireGuard for Windows / 别人的 mihomo
  描述完全一样，删了就是破坏别人的隧道）

名字解析不出来（注册表项缺失）的设备也**不删** —— 无法证明归属就不动。

#### 交付物

`fix-tun` 手动命令（默认只列出，`-y` 才删）、启动自愈 `reapStaleWintun`、
以及上述三处收尾。实测清掉 **25 / 25** 个，复查剩余 **0** 个。

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.51.zip` | `a5bbb21d…a5931e0` |
| `xehn.exe` | `279C6D92…4B0BD96C` |

**端到端实测**（打包后解压运行）

| 步骤 | 结果 |
|---|---|
| `connect --tun` | `device=XEHN`，出口 `104.28.245.200`，`warp=on` |
| 连接中 | `SWD\Wintun\{9E4AA1D2-…}` `Status=Started`，网卡 `XEHN` `Up` |
| `disconnect` | 日志 `removed 1 adapter(s) left by this session` |
| 断开后 | wintun 设备 **0**、网卡 **0**、路由只剩 WLAN、代理已还原 |

> ⚠️ **删除必须提权**。不提权时 `pnputil /remove-device` 一律「拒绝访问」，
> 25 个全会 FAIL。`fix-tun` 用 UAC 拉起的临时控制台一退出就没了，
> 所以报告要落盘到 `tun-cleanup.log`。

---

## 3. 每一版都要做的验证

```bash
cd warp-client
go vet ./... && go test ./... && gofmt -l .
```

外加真机三项（缺一不可）：

| 检查 | 通过标准 |
|---|---|
| `curl --noproxy '*' https://cloudflare.com/cdn-cgi/trace` | `warp=on` |
| ECS（`o-o.myaddr.l.google.com` TXT） | `104.28.x.x`，**不是**家宽网段 |
| 退出后 `ProxyEnable` | 回到会话前的真实值（外部代理不能被关掉） |

---

## 4. 工程约定（踩出来的）

完整的坑在 `docs/ENGINEERING-NOTES.md` 和 Android 仓库的 `docs/pitfalls.md`。这里只列**最容易再犯**的：

1. **任何轮询路径里禁止 `new http.Client{}` / `&http.Transport{}`** —— 内存泄漏根因。
2. **测试只要写了系统代理，`defer` 必须还原「测试前读到的真实值」**，绝不能用空快照。
   否则跑一次测试就把开发者自己的 v2rayN 关掉（真实踩到过）。
3. **分支影响用户可见结果时，每一支都要留日志**，尤其是「为什么没做那件事」。
4. **测量口径必须对齐用户用的那一个**：用户所有速度读数来自 speedtest.net（Ookla），
   不是 `speed.cloudflare.com`，也不是面板。
5. **怀疑代理被动过时先做时间线采样**（50ms 一次连续采），别靠两次读数对比。
6. **判断「泄漏」要看该域名该不该直连**，不是看有没有 DIRECT。

---

## 5. 反复被误报的「缺陷」（别再修一遍）

| 现象 | 真相 |
|---|---|
| 订阅模式渲染出明文 `nameserver: 8.8.8.8/1.1.1.1` | `respect-rules: true` 下它是**声明不是拨号目标**，实测该会话零条 `:53` 出站 |
| `223.5.5.5:53 match GeoIP(cn) using DIRECT` | 绕过大陆模式下这是**设计** |
| WARP 下 DNS 测试报「出口与解析器不一致」 | 都在 Cloudflare 网内，anycast 地理标注不同，假泄露 |
| `bash.ws/dnsleak` 报泄漏 | 固定测试 ID，返回**别人的历史数据** |
| 面板速率乱跳 | 已修（1.1.44），若复现是读了 `up`/`down` 而非 `upTotal/downTotal` |

---

## 6. 相关文档

| 文件 | 内容 |
|---|---|
| `docs/ENGINEERING-NOTES.md` | 内存 / DNS / 订阅解析 / 代理生命周期 / 测速参数 / 退出清理表 |
| `docs/BASELINE.md` | 1.1.35 完整基线快照 |
| `docs/history/` | 2026-10 的三份架构审计（Psiphon 接入、健康检查），保留作决策依据 |
| `release/release-notes-*.md` | 逐版本发布说明（面向用户） |
| `D:\xehn-android\docs\pitfalls.md` | 逐条踩坑记录（**在 Android 仓库**，不在本仓库） |

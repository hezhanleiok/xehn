# 踩坑记录 · Pitfalls

> 用途：把已经踩过的坑固定下来，避免同一个问题反复出现。
> 用法：出问题先按第 1–4 节的「症状」查找；每轮改代码前先看第 5 节的基线与版本纪律。
> 维护规则：**修一个坑就补一条**，写清「症状 → 根因 → 正确做法」，并标注是哪次真机实测踩到的。

---

## 1. 出口验证类：把能用的判成不能用

这一类最坑，因为它和「节点真的坏了」在日志里长得一模一样。

### 1.1 单端点 + 只试一次（OpenVPN 节点）

- **症状**：`OpenVPN 已连接但出口验证失败（节点 X 没有真正转发流量）`，但同一节点改天/换个前置能连；界面「出口 IP」空白。
- **根因**（2026-10-22 真机）：
  1. 只请求 `https://1.1.1.1/cdn-cgi/trace` 一次；
  2. `VpnService.establish()` 返回后路由/接口还会飘 1–2 秒，那一瞬的请求必然失败；
  3. 部分线路 `1.1.1.1` 直连被拦、经隧道才通。
- **正确做法**（`engine/warp/openvpn.go` → `probeExitViaTun`）：
  - 两个 **IP 字面量**端点轮流打（`1.1.1.1` / `1.0.0.1`）；
  - 在 `VerifyTimeout` 预算内每 700ms 重试一轮，单次请求上限 4s；
  - 任一轮拿到 `ip=` 即通过，日志写「出口验证第 N 轮通过」，失败写「出口验证未通过（N 轮：原因）」。

### 1.2 WARP 端点验证依赖 DNS

- **症状**：`<endpoint> 数据面不通`，但隧道其实是通的（换个客户端/换时段就通）。
- **根因**：验证用的两档（`speed.cloudflare.com/meta`、`www.cloudflare.com/cdn-cgi/trace`）**都要解析域名**；DNS 一挂就返回 `false`，被当成「隧道死了」。
- **正确做法**：
  - `engine/warp/probe.go` 增加 `traceIPURLs`（`https://1.1.1.1/cdn-cgi/trace`、`1.0.0.1`）作为第三档，不依赖 DNS；
  - netstack 侧（`ipStack.fetchReason` / `fetchLiteral`）同样要有一档 IP 字面量；
  - 失败必须带原因：`（隧道内请求超时）` vs `（DNS 或被出口拒绝）`，否则永远分不清。

---

## 2. 数据面类

### 2.1 `VpnService.protect()` 在 establish 之前可能无效

- **症状**：直连节点「握手成功 → 建 tun → 出口验证零流量」，看起来节点不转发数据。
- **根因**：`protect()` 在 VPN 还没建立时可能拿不到 fwmark 直接返回 false。节点连接是握手前建的 socket，等 tun 起来后它就被自己的隧道抓回去。
- **正确做法**（`engine/warp/openvpn.go` → `reProtect`）：建 tun 成功之后，对同一个 fd **再 protect 一次**；日志会写 `节点连接已补打 protect（系统 VPN 建好后）`。打不上要显式警告。

### 2.2 gVisor TCP 缓冲上限 8MB 会让数据面卡死 ⚠

- **症状**：握手成功、tun 建好（`MTU=1160`）、出口验证失败；关掉后**一次就连上**。
- **根因**（2026-10-22 深夜，真机二分确认）：给外层 netstack 设 `TCPReceive/SendBufferSizeRangeOption{Max: 8MB}` 之后数据面不通。为什么坏还没深挖（疑似窗口/拥塞状态异常）。
- **正确做法**：`engine/warp/tunnel.go` 的 `netstackTCPBufferMax = 0`（= 用上游默认）。要重开必须从 **2MB** 起步、每次真机验证；别一步上 8MB。
- **注**：`engine/warp/netstackx/` 是为此 fork 的 netstack（唯一改动是新增 `CreateNetTUNBuffered`），留着方便以后调参，默认传 0 即与上游等价。

### 2.3 内层 MTU 要和外层对齐（但这项**不是**故障源）

- 经 WARP 时外层 netstack MTU 1280 → MSS 1240；一个内层 IP 包还要套 ~55 字节 OpenVPN 头（长度 2 + opcode 1 + HMAC 20 + IV 16 + CBC 填充 ≤16）。
- 内层 1400 会被拆成 1240+160 两段（包量、加密次数接近翻倍）；现在用 **1160** 正好 1:1。
- 记录这一点是为了避免误会：`MTU=1160` 的构建跑到过 17.4 Mbps，**它不是“数据面不通”的原因**。

### 2.4 直连节点（已移除，别再捡回来）

- **症状**：`dial tcp <ip>:<port>: i/o timeout`；偶尔握手成功但过不了数据。
- **历史**：0.2.2 曾提供「直连 / 经 WARP / 自动」三档，指望直连能拿到桌面版那种几十 Mbps。
- **实测结论**（2026-10-22 晚，真机）：这条网络里**直连节点的 TCP 全部 i/o timeout**，当次连接的失败**全部**由直连分支引入；偶尔握手成功的也过不了数据（DPI 只放握手、掐数据）。而经 WARP 的同节点能达到 17.4 Mbps。
- **处理**：0.2.3 起删除直连分支（`dialHostNode` / `reProtect` / `直接上游` / 设置里的「连节点方式」全部移除），上游只剩「先进 WARP 再从隧道里拨节点」。
- **教训**：**先证伪再实现**。这条路只有在网络允许直连 VPN Gate 时才有意义，而实测一次都没成功过，却贡献了整晚的失败日志。

### 2.5 MASQUE 下行只有十几兆：包封不下，不是带宽不够（2026-11-03）

- **症状**：同一手机、同一网络，官方客户端下行 100+ Mb/s，本 App 的 MASQUE 只有
  十几兆；不是断，就是慢。
- **根因**：MASQUE 走 CONNECT-IP，**一个 IP 包 = 一个 QUIC DATAGRAM**。系统 tun
  MTU 是 1280，封装后 = 1280 + contextID 4 + DATAGRAM 帧头 + QUIC 头 + UDP 8 +
  IPv6 40 ≈ **1340 字节**；而日志里选中的边缘是 `[2606:4700:103::1]:443`，
  **v6 路径 MTU 就是 1280**。超限的 datagram 被 quic-go 以 `DatagramTooLargeError`
  拒掉，而我们的泵把这个错误（以及本该回写给内核的 ICMP「包太大」）直接丢弃 ——
  内层 TCP 只看到丢包，反复重传、拥塞窗口塌陷，实测就稳定在十几兆。
- **修法（0.2.9）**：
  1. MASQUE 的 tun MTU 压到 **1200**（`MASQUE_TUN_MTU` / `masqueMaxTunMTU`，两边
     必须同值），留给外层 ~80 字节封装余量；
  2. `WritePacket` 返回的 ICMP 必须**写回 tun**，让内核自己把 MSS 调小；
  3. 第一次触发时记一行日志（`tooLarge` 计数），下次真机上还慢就能直接看出是不是
     这个原因，不用再猜；
  4. 顺带：UDP 读写缓冲提到 4–8 MB（默认 208 KB，高带宽下会丢包）、接收侧用零拷贝
     `ReadPacketZeroCopy`、发送侧用 `WritePacketBuffer` 原地封装、接收侧两条
     goroutine 并发读。
- **教训**：这类"能用但慢"的问题，先看**封装后尺寸 vs 路径 MTU**，再看带宽。
  把"静默丢弃"改成"计数 + 回写 ICMP"，比继续调参数有用。

---

## 3. 配置与状态类

### 3.1 `.ovpn` 原文必须落盘（sidecar）

- **症状**：进程重启后每个节点都「配置不在缓存里」，连接直接失败。
- **根因**：`VPNGateNode.Config` 是 `json:"-"`（列表要保持小、能整份搬给 UI），结果只存了元数据。
- **正确做法**：配置原文单独存 `files/engine/vpn-gate-configs.json`（原子写），`LoadVPNGateCache` 读列表时挂回去。

### 3.2 绝不能静默降级成普通隧道

- **症状**：界面显示「已连接」，出口却是 `104.28.x`（WARP），用户以为在走节点。
- **根因**：`enabled` 用 `len(ids)>0` 推导，节点配置全丢时被当成「关闭 OpenVPN」。
- **正确做法**：`openvpnWanted`（用户意图）与 `openvpnIDs`（可用配置）分开记；没有可用配置时 `Connect` 直接报错。

### 3.3 节点失效必须能自动切

- 候选阶梯：手动节点 → 同国同类（延迟升序）→ 同国其他类 → 他国同类 → 他国其他类，最多 24 个；
- 引擎侧失败记忆 10 分钟（`freshOpenVPNIDs`），下一轮自然落到更后面的节点；
- 服务侧最多 3 轮（`OPENVPN_CONNECT_ROUNDS`）。

### 3.4 `e.connect()` 是异步的，`try/catch` 包不住连接失败（2026-11-01）

- **症状**：OpenVPN 出口候选全失败时，日志里只有引擎自己的 5 次尝试，
  `OPENVPN_CONNECT_ROUNDS` 那 3 轮「自动换下一批」一次都没出现；连接失败也从不进
  Kotlin 的 catch。
- **根因**：`Engine.Connect` 只把活儿丢进 goroutine 就 `return nil`。所以
  `try { e.connect(…) } catch { }` 里永远不会抛，`while` 第一轮就 `break` 了。
- **正确做法**（`WarpVpnService.connectLoop`）：发起 → 轮询 `statusJSON` 等
  `connected / error / idle` → 再决定「保留、换一批、还是收手」。顺带两个约束：
  - 换点前必须 `e.disconnect()` 并**等回 idle**，状态机不允许从 `stopping` 直接连；
  - 结果要认「哪个节点通的」：引擎一次试 5 个，成功的不一定是首位那个；
    引擎没把节点 id 报上来（aar 接口），所以用出口 IP 反查节点。

### 3.5 侧滑返回直接退出 App（2026-11-01）

- **症状**：在设置/关于/隐私等子页面里，从屏幕边缘划一下返回，App 直接退到桌面，
  而不是回到上一页。
- **根因**：页面只是同一个 Compose 树里的分支（`current == null` 才是首页），
  系统并不知道「还有上一页」；而全程没有任何 `BackHandler`，没人消费返回事件，
  系统就按「Activity 到底了」处理 → finish()。
- **正确做法**（`MainActivity`）：按「进来得越晚越先退」装一个 `BackHandler`：
  分应用选择 → 抽屉 → 子页面 → 首页；只有首页时 `enabled=false`，才让它退出。
  弹窗（节点/地区选择）在独立 Dialog 窗口里，自己消费返回，不需要在这里判。

### 3.6 闪退之后日志一起消失（2026-11-01）

- **症状**：点连接后 App 直接闪退；重新打开，日志面板是空的 —— 现场没了，
  只剩用户手快复制出来的一段。
- **根因**：日志只活在 `EngineBridge._state`（内存 StateFlow）里。进程一死，
  缓冲跟着消失；而且没有任何未捕获异常兜底，Java 层崩溃连堆栈都不留。
- **正确做法**（`VpnLog` / `CrashGuard`）：
  - 每一行**立刻 append + flush** 到 `filesDir/logs/vpn.log`，进程启动时读回界面；
  - **不做任何自动清理**（退出、重启、重连都不删），只有设置页「清空日志」删；
  - `Thread.setDefaultUncaughtExceptionHandler` 把堆栈写进同一份日志 + `crash.log`；
  - 每次启动写 `[app] 启动 x.y.z(code)`，若上一行没有 `[app] 正常退出` 就明确写
    「上次进程没有正常结束（崩溃或被系统杀掉）」——闪退自己不会说话，得让它留痕。
  - 边界：Go 侧原生崩溃（SIGSEGV/abort）不会被这个处理器抓到，只能靠最后一行的位置定位。
- **同批加的定位点**：OpenVPN 建 tun 前写「第 N 次 establish（地址/MTU/分流）」。
  真机上第 5 次 establish 之后就没了进程，因此 `N` 本身是关键证据。

### 3.7 一次连接里连建 3~5 次系统 VPN，进程就没了（2026-11-01）

- **症状**：`0.2.4` 在本次连接第 5 次 `establish()` 之后、`0.2.5` 在第 4 次和第 3 次
  之后，进程直接消失；日志最后一行都是「OpenVPN 系统 VPN 已启用」。同一批日志里
  韩国节点连上后一切正常（实测 83 KB/s），说明数据面本身没坏。
- **当时的触发条件**：引擎一次 connect 会按候选列表连试 5 个节点，每个节点握手成功
  就 `Builder.establish()` 一次系统 VPN；失败后关闭 tun fd，再试下一个。
- **处理**：
  1. 一次 connect 只给引擎 **1 个节点**，Kotlin 侧循环换点，单次点击上限 3 个
     （`OPENVPN_MAX_TRIES`）——先把「反复 establish」这个变量摘掉；
  2. 启动时读 `ApplicationExitInfo`（`getHistoricalProcessExitReasons(包名, 0, 5)`），
     把上次退出原因写进日志：LMK / Java 崩溃 / **原生崩溃 + tombstone 摘要** / ANR。
     方法名很容易记错（没有 `getHistoricalProcessExitInfos`，只有 `...ExitReasons`）。
- **仍未定论**：到底是反复 establish、还是内存被 LMK、还是引擎里原生崩溃，要看
  0.2.6 那行「上次退出原因」。如果是原生崩溃，就必须改引擎（§6.1 的 aar 重建）。

### 3.8 §3.7 结案：tun fd 被两边各关一次 → fdsan SIGABRT（2026-11-03）

- **证据**（0.2.8 真机日志，`ApplicationExitInfo` 抓到的 tombstone 摘要）：

  ```
  signal SIGABRT (SI_QUEUE)
  fdsan: failed to exchange ownership of file descriptor: fd 193 is owned by
  unique_fd 0x7ad8acf33c, was expected to be unowned
  ```

  两次崩溃报的都是**上一次 establish 的 fd 号**（193、211），而崩溃前最后一行是
  「OpenVPN 系统 VPN 已启用（fd=220）」—— 说明新的 tun 刚建好，旧的 fd 号被内核
  复用，然后某个 ParcelFileDescriptor 操作发现这个号"已经有主了"。
- **根因**：tun fd 的**所有权被记了两份**。Kotlin 侧 `pfd.detachFd()` 把裸 fd 的
  fdsan tag 清成 unowned 交给 Go，Go 用 `os.NewFile` 包起来、Close 时 `syscall.Close`；
  而 Java 的 `ParcelFileDescriptor`（带 fdsan tag）还活在这个进程里。换点几次之后
  就一定撞上「fd 号已复用 + tag 不一致」→ `__libc_fatal` → SIGABRT。
  **Java 层 try/catch 抓不到**，所以只能从所有权上根治。
- **修法（0.2.9）**：所有权只留一份 —— **`ParcelFileDescriptor` 持有并关闭**
  （`WarpVpnService.closeTun()`），引擎侧全部改成"只借用、绝不 close"
  （`engine/warp/pktfile_android.go`，用裸 `syscall.Read/Write`，Close 只置标志）。
  `ClaimTunFD` / `ReleaseTunFD` 退役成 no-op。
- **另一条同类闪退**（同一次日志里还有一条 Java 崩溃）：
  `go.Universe$proxyerror: session: 状态 connecting 不能转到 connecting` ——
  `scope.launch` 跑在 `Dispatchers.Main.immediate` 上，引擎状态机拒绝重复 connect
  时抛的 RuntimeException 直接冒到 main 线程。修法：`connectSafely()` 先等 idle
  再调、并接住异常；整个 `connectLoop` 外面再包一层 catch。

### 3.9 速度地板不能照搬电脑版（2026-11-03）

- **症状**：OpenVPN 出口「连接成功立刻就断开」，反复闪一下「已连接」。
- **原因**：`OPENVPN_MIN_BPS` 沿用电脑版的 150 KB/s，而真机实测的 KR 家宽节点是
  94 / 79 / 72 KB/s —— **每一个都低于地板**，于是每连上一个就立刻断开换下一个，
  每次换点又 establish 一次系统 VPN（正好踩在 §3.8 的崩溃路径上）。
- **修法**：地板与排序分档线统一到 `NodeSpeedStore.MIN_BPS` = **100 KB/s**
  （0.2.9 先降到 40 只是止血；40 太低，58 KB/s 的节点会被当成"够快"留下来，
  用户看到的就是 0.x 兆）。

### 3.10 「自动选最快」不能只按握手延迟猜（2026-11-03）

- **症状**：用户选「日本自动」，连上的节点只有 0.x 兆；换一个还是 0.x 兆。
- **原因**（0.2.9 的排序顺序）：`家宽 → 握手 → **吞吐档** → 延迟`。因为地板
  150 KB/s 谁都过不了，**所有实测过的节点都进「慢」档**，于是「没测过」的节点
  永远排在它们前面 —— 自动模式一路去赌没测过的节点，而赌的结果只有 58 KB/s。
  日志证据：`JP家宽01（254ms，实测 未测）` 被选中，测速 58 KB/s。
- **修法（0.2.10）**：
  1. 排序改成 `家宽 → 能握手 → 吞吐档 → **实测速度降序** → 握手耗时 → 延迟`：
     测过的快的排最前，没测过的排它后面，最后才是测过但慢的；
  2. 分档线与换点地板同源（都是 100 KB/s），不会出现"排序说它慢、连接却留着"；
  3. 测速改成 **4 条并发流**：单流在 200ms RTT 的线路上被慢启动压到几十 KB/s，
     读数只有真实能力的一小部分，按那个读数挑节点等于瞎挑；
  4. 节点列表行里直接显示实测速度（`握手 254ms · ≈58 KB/s`），用户能看出到底
     测没测、测出来多少。

---

## 4. 真机调试类（省时间用）

### 4.1 MIUI 装包

- `adb install` 会报 `INSTALL_FAILED_USER_RESTRICTED`；改用 `adb push apk /data/local/tmp/x.apk` + `pm install -r /data/local/tmp/x.apk`。
- **装机时屏幕必须点亮且解锁**，否则返回 `Failure [INSTALL_FAILED_USER_RESTRICTED: Install canceled by user]`；严重时应用会被**连数据一起清掉**（设置、节点缓存全丢，需重新刷新节点）。

### 4.2 点亮屏幕

- `KEYCODE_WAKEUP` 有时无效（设备停在 Dozing）；用 `input keyevent 26`（电源）切一次，再 `wm dismiss-keyguard`。
- `input tap` **不会**唤醒睡眠屏，别以为点没生效是坐标问题。
- 测试前 `settings put system screen_off_timeout 600000`，结束时恢复 `30000`。

### 4.3 抓屏与坐标

- 设备可能报“Multiple displays”，`screencap` 默认抓第一个 display（可能是 AOD，截出来全黑/锁屏）。
- `uiautomator dump` 的 `bounds` 是真实坐标（1440×3200），截图显示尺寸是缩放的，按截图量坐标要乘缩放比。

### 4.4 改设置的最快路径

```powershell
adb shell am force-stop com.xiaohe.vpn
adb shell run-as com.xiaohe.vpn cat shared_prefs/xiaohe-settings.xml > prefs.xml
# 本地改 XML
adb push prefs.xml /data/local/tmp/p.xml
adb shell run-as com.xiaohe.vpn cp /data/local/tmp/p.xml shared_prefs/xiaohe-settings.xml
```

- 首次安装后 `shared_prefs/xiaohe-settings.xml` 可能**不存在**（要 UI 写过一次才有）。
- 注意别用 `sed 's/auto/warp/'` 这种模糊替换（`autoConnect` 会被误伤）。

### 4.5 判断设备上装的是哪一版

- REA 的后端在这台机器都没配（Ghidra 未安装 / Hopper 只支持 macOS / IDA、Kuna 未配置），`open_binary` 能开但任何字符串查询都返回 `provider_unavailable`。
- 可行办法：从 APK 抽 `lib/arm64-v8a/libgojni.so` 和 `classes*.dex`，按字节查特征串，见第 6 节。

---

## 5. 基线与版本纪律（每轮必做）

1. **改代码之前先建基线**：

   ```powershell
   .\tools\baseline.ps1 -Name r3 -Message "改什么/为什么"
   ```

   它会：`git add -A` → 提交 → 打标签 `baseline-<日期>-<Name>` → 把源码快照 zip 到 `E:\备份`。**不会 push**（本仓库没有 remote，也不允许 push）。

2. **每次必须递增版本号**：改 `app/build.gradle.kts` 的 `versionCode`（+1）和 `versionName`。
   启动器按「包名 + versionCode」缓存图标，不递增会继续显示旧图标；也方便对照「设备上装的是哪版」。

3. **回滚**：

   ```powershell
   git diff baseline-<tag> -- engine app       # 先看差了什么
   git checkout baseline-<tag> -- engine app   # 只回滚这两棵子树
   git checkout baseline-<tag>                 # 或整树回到某个基线
   ```

4. **每一轮真机验证都要留结论**：什么构建、什么网络、跑了哪条路径、数字是多少。没有数字的“感觉快了/慢了”不算结论。

---

## 6. 版本特征表（用来定位设备上装的是哪版）

| 特征串（在 `.so` 或 `.dex` 里） | 说明 |
|---|---|
| `出口验证第`、`1.1.1.1/cdn-cgi/trace`、`1.0.0.1/cdn-cgi/trace` | 出口验证双端点 + 重试（2026-10-22 16:35 之后） |
| `家宽` 且 **没有** `🏠 家宽` | 节点列表改成 `JP家宽01` 命名、行内删掉 IP 的那版 |
| `个最近失败过的节点`、`自动换下一批` | 节点失败记忆 + 多轮重试 |
| `直连节点`、`dialHostNode`、`reProtect`、`SetOpenVPNUpstream` | 直连优先 / 上游三选（0.2.2 才有，**0.2.3 已移除**；见到这些串说明是旧包） |
| `CreateNetTUNBuffered`、`netstackx` | gVisor 缓冲实验版 —— **数据面会坏，别拿这版当基线** |
| `数据面不通（` | 验证失败会带原因的输出 |
| `出口实测速度`、`中继速度记忆`、`node-speeds` | **0.2.4**：OpenVPN 出口实测吞吐记忆 + 150 KB/s 速度地板换点（移植电脑版） |
| `关闭系统 VPN（失败不留残留）`、`收掉系统 VPN` | **0.2.11**：连接失败/看门狗放弃时关 tun + 停服务（失败不再留残余 VPN） |
| `改用 amneziawg 再试`、`本地 SOCKS %s` | **0.2.11**：Psiphon 上游临时端口 + 失败自动换协议 |
| `masque-x2`、`MASQUEX2`、`masque-outer.json` | **0.2.11**：MASQUE(HTTP/3) 套 MASQUE(HTTP/3) |
| `改用 HTTP/3 再试一轮`、`按流分发`、`上行并行` | **0.2.12**：h2 回退 h3 + MASQUE 上行三条会话并行 |
| `ipwho.is`、`未分类`、`握手 + 测速完成`、`局域网共享` | **0.2.13**：双数据源分类 + 探测测速 + 设置重构 |
| `协议热切换`、`direct 网段`、`补集路由` | **0.2.14**：热切换 + VPN 模式 direct 规则 + 文案精简 |

---

## 7. 0.2.11：三个真机现场

### 7.1 连接失败，系统 VPN 一直连着

现象：日志最后是 `[session] connecting -> error`，之后没有一行收尾，状态栏的 VPN 钥匙
一直亮着，只能杀进程。

根因：VPN 模式（wg / awg / masque / wwarp / psiphon）的系统 VPN 是在 `connect()` **之前**
由 `VpnService.Builder.establish()` 建好的；引擎失败时只把会话状态打成 `error`，而
`Session.Close()` 刻意**不关** tun fd（fd 归 Kotlin 的 `ParcelFileDescriptor`，见
`engine/warp/tunfd_owner.go` —— 引擎关它会触发 fdsan abort）。于是谁都不关：
`warpbackend.Connect` 里的 `releaseLeftoverTunFD` 自 2026-11-03 起是 no-op，
Kotlin 侧原来也只在用户点「断开」时才 `closeTun()`。

修法：`WarpVpnService.teardownAfterFailure()`（断开引擎 → `closeTun()` → 停前台服务），
在以下位置调用：非 OpenVPN 分支等不到 `connected`、OpenVPN 分支的三种终止失败、
看门狗放弃自动重连、连接协程抛异常。

> 判别：`grep 关闭系统 VPN` 命中就是修好的包。

### 7.2 赛风（Psiphon）反复连不上

两个独立原因，都在「上游」这一层：

1. **本地 SOCKS 端口钉死 1081**。上一个监听没收拾干净（或别的进程占着）时，bind 失败
   只写一行日志就继续，Psiphon 的 `UpstreamProxyURL` 于是指向一个没人监听（或指向别人）
   的端口，tunnel-core 一遍遍拨它、一遍遍失败，日志里只剩 meek/TLS 错误。
   改成 `127.0.0.1:0`（内核分配）+ `Options.SocksRequired`：bind 失败直接让这次尝试失败，
   下一次是全新端口。
2. **上游选了 wg，而 wg 在这张网里只有握手能过**。日志证据：
   `8.6.112.74:2408 握手成功，验证出口…` → `数据面不通（隧道内请求超时）`，连续 6 个端点
   一样，最后 `在 1m0s 内没有找到可用端点`。同一时刻 awg 是通的。
   改成 `underlayProtos()`：用户选的协议先试，建不起来自动退到 AmneziaWG 再试一轮；
   每次尝试的 budget 按剩余预算收敛，总预算仍是 150s。

### 7.3 WG/AWG 吞吐与 MASQUEX2

- WG/AWG：`deviceBind.Open` 里把隧道 UDP socket 的收发缓冲拉到 8 MB/4 MB
  （`tuneUDPBuffers`）。默认 rmem 只有 200 KB 量级，手机下行突发几百毫秒就能灌满，
  满了就是内核丢包 → wireguard-go 重传 → 拥塞退避，表现为「速度上不去还抖」。
- MASQUEX2（`masque-x2`）：外层一条普通 MASQUE(HTTP/3)（**第二套设备**，`masque-outer.json`），
  内层 QUIC 的 UDP socket 开在外层隧道的 netstack 里（`netstackPacketConn`）。
  外层 MTU 取 1300（0.2.12 修正）：QUIC 规定客户端 Initial 包至少 1200 字节，内层写进
  外层的 IP 包约 1228 字节，所以外层不能是 1200；但也不能太大 —— 0.2.11 用的 1400
  封装后约 1460，已经压到很多移动网络的 1400 路径 MTU 之上，真机 8 个外层候选全部
  「已建立 CONNECT-IP、数据面不通」。1300 两头都留了余量（Aether 用 1350）。

---

## 8. 0.2.12：h2 / OpenVPN / X2 / 上行四件事

### 8.1 MASQUE(HTTP/2) 连不上

日志里 h2 从来没有成功记录，只有一句 `拨号失败：...`。修了三处：

1. **CONNECT 的 `:authority` 试两种**：先端点自己（`https://<ip>:<port>`，Aether 的
   `connect_ip_request(authority=端点)` 就是这条），再退 `cloudflareaccess.com`
   （usque / connect-ip-go 的默认）。两条在 CF 的不同边缘上都出现过。
2. **补 `capsule-protocol: ?1`**（RFC 9297 声明）。h3 由 connect-ip-go 自己加，h2 这条路
   不加，边缘可能直接拒。
3. **h2 全灭自动回退 h3**：`Dial` 里在 h2 失败后改协议再试 30s。用户要的是能上网，
   不是协议执念。
4. 失败时把 HTTP 状态码 + 响应体前 160 字节写进日志（`httpRespSnippet`），下次能直接
   看出是 401/404 还是 GOAWAY。

### 8.2 OpenVPN「连上马上断」

三个独立原因叠在一起：

1. **出口验证预算 8s 太短**。日志：`出口验证未通过（2 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）`
   —— 8s 只够跑 2 轮，而这个节点其实能用（用户实测有下载）。这里要付的是
   TCP(OpenVPN over WARP netstack) + TLS 的完整往返，改成至少 20s。
2. **同节点不重试**。98 个节点里 36 个是 `hard reset response` / `EOF` 这类瞬时失败，
   同一个节点下一次就过。现在握手失败会重试一次。
3. **为速度换点换到「没测过」的节点**。日志：65 KB/s 的节点被换掉 → 117 KB/s → 第三个
   直接握手失败。改成只换「**有实测记录、且比当前快 1.5 倍**」的候选，没有就留着
   （慢总比连不上强）。固定节点仍然不因速度换。

### 8.3 MASQUEX2 连不上

日志证据：外层 8 轮全是 `[2606:4700:103::1]:443 已建立 CONNECT-IP` → `数据面不通`。

- 外层候选里混进了 **v6 边缘**：v6 路径 MTU 1280，装不下「内层 1228 的 IP 包 + 外层
  封装」。现在外层 `IPv6=false`（只 v4），预算也只给一半。
- 外层 MTU 1400 → 1300（见 7.3）。

### 8.4 MASQUE 上行只有十几 Mb/s（下行正常）

机理：**一条 QUIC 连接的上行受它自己的拥塞窗口限制**。我们是发送方，Cubic 在手机网络
的上行丢包率下会把单连接卡在十几 Mb/s；下行不受这个限制（我们是接收方，只有对端的
cwnd 在管），所以「下行满速、上行很慢」是必然的不对称。WG/AWG 没有拥塞控制，所以
上行也是满的 —— 这和观测完全一致。

Aether（Rust + quiche）同样是 Cubic、同样没有 BBR，它的优势不在拥塞控制。

0.2.12 做两件事：

1. **上行 3 条 CONNECT-IP 会话并行**（`masqueUploadConns`）：第一条握手时建，其余在
   后台补齐（`growConns`，不拖慢「连上」）。上行按 **IP 五元组哈希** 分发
   （`flowIndex`）—— 同一条流固定走同一条会话，不同的流才分散。实测同一账号所有
   隧道出口都是同一个 104.28.x.x，所以即便会话数变化也不会换源 IP。
2. **MTU 按传输族分档**：v4 → 1300，v6 → 1160（原来一律 1200）。包数少 8%，
   配合 `quic.Config.InitialPacketSize` 直接按该尺寸起步，省掉 DPLPMTUD 的爬坡。

> 验证点：日志里应出现 `上行并行：3 条 CONNECT-IP 会话就绪（按流分发）`。

---

## 9. 0.2.13：测速、分类与设置页审计

### 9.1 「测延迟」改成「握手 + 真下载」

只测握手看不出「能握手但只有几 KB/s」的节点 —— 而那正是最该筛掉的（用户在
2026-11-07 的日志里就碰到：65 KB/s 的节点连上后立刻被换掉）。

做法：`ProbeOpenVPNSpeed` 在握手成功后，用 **gVisor netstack 当 tun** 把 OpenVPN
的包泵接上，再经它下载 1 MiB 测吞吐。这样测速**不需要建系统 VPN**，不会把用户
正在用的连接踢掉；代价是每个节点多 4 秒。

结果同时写进速度记忆（`NodeSpeedStore`）：列表里的 `握手 3341ms · ≈94 KB/s`
和下次排序、自动选点用的是同一份数据。

### 9.2 家宽识别：两个数据源 + 「未分类」

原来只查 ip-api，判不出来就写 `unknown`，界面显示成 `US未知01` —— 用户以为程序坏了。

现在：

1. ip-api（批量）先判；
2. **只对仍然是 unknown 的 IP** 再查 ipwho.is（免费、无需 key），看它的顶层
   `type`（isp / hosting / business）与 `security.hosting`；
3. 两个源都给不出证据时写「**未分类**」—— 这是中性结论，不是错误。

判定口径没有放宽：`business` / `education` 这类既不是托管也不确定是居民宽带的，
仍然保持未分类。宁可少说，也不把机房说成家宽。

### 9.3 设置页清理（含「有没有真的生效」审计）

删除：

| 项 | 原因 |
|---|---|
| 启动后自动连接 / 开机自启 | 安卓没有开机自启；「打开 App 就自动连」在未授权时会弹授权框，容易误解 |
| 不下发 DNS | 与「自定义 DNS」互相打脸；要跟随系统就把自定义 DNS 留空 |
| 连接前重新扫描端点 | 置灰的假开关（安卓每次连接本来就会重新抽样） |
| 设置页的「关于」节 | 版本/引擎/账号/目录/日志路径与侧边栏「关于」完全重复 —— 全部收进关于页 |
| 顶部品牌块的版本号 | 同上 |
| 「尚未搬运」里的语言、健康守护 | 这一版真做出来了，不能再挂在未实现表里 |

新增：

- **本地代理**（VPN 模式也能开）＋ 侧边栏 **局域网共享** 页：手机这条隧道借给
  同一 Wi-Fi 的电脑，地址/端口/监听状态都写在一页里。
- **语言**：中 / 英 / 跟随系统。**诚实说明**：英文覆盖抽屉、页面标题、设置分区与
  主要按钮，大段说明文字仍是中文（副标题里写着）。
- **健康守护**：关掉后出口异常只记录、不自动重连（按流量计费/要绝对稳定时用）。

审计结论（设置的每一项到底有没有生效）：

| 设置项 | 生效点 |
|---|---|
| 连接模式 vpn/proxy | `WarpVpnService.startConnect` 分支 |
| 连接超时 | `e.setTimeout()` → 引擎单端点握手预算 |
| Psiphon / 出口地区 | `setPsiphonRegion` / `PsiphonOptions.EgressRegion` |
| OpenVPN / 地区 / 节点 | `setOpenVPNExit` + 引擎候选 |
| 分应用 | `VpnService.Builder.addAllowed/DisallowedApplication` |
| 本地代理 / 端口 / 局域网 | `setSocksListen`（VPN 模式按 `localProxy`） |
| IPv6 / MTU / 自定义 DNS | `Builder.addRoute` / `setMtu` / `addDnsServer` |
| 主题 / 日志自动滚动 | `XiaoheTheme` / `HomeScreen` 冻结日志 |
| 语言 | 抽屉与页面标题、设置分区 |
| 健康守护 | `startWatchdog()` |
| 分流规则 | 仅「仅代理」的本地 SOCKS 执行（VPN 模式只有 IP 级路由表） |
| 清空日志 | `EngineBridge.clearLogs()` |

---

## 10. 0.2.14：热切换、入口去重、VPN 模式的 direct 规则

### 10.1 协议热切换

安卓没有「换隧道而系统 VPN 不动」的接口：协议变了，tun 的 MTU/地址就得跟着变
（MASQUE 1300、Psiphon 1500、其它 1280），只能重建 tun。

所以「热」的定义是：**服务不退出、通知不重建、用户不用先点断开**。
`ACTION_SWITCH_PROTO` → `switchProto()`：断开引擎会话 → 等状态机回 idle（最多 3 秒）
→ `startConnect()` 用新协议重建。全过程约 1–3 秒，首页协议下拉在已连接时也可点，
右侧提示改成「切换会重连」。

### 10.2 入口去重

「局域网共享」不再占抽屉入口，改为 **设置 → 本地代理 → 局域网共享**。两处入口会
让人以为这是两个功能。

### 10.3 删除「电脑版有、安卓没搬」与解释性文案

设置页里那整节「尚未搬运」已删除（`NotYet` 组件一并删掉），各设置项的副标题压到
一句话。详细说明改在文档与回复里，不塞进 App。

### 10.4 VPN 模式的 `direct,网段` 之前没生效

`applyRoutePolicy` 原来只处理 `proxy,`：全局模式下 `direct,1.2.3.0/24` 被忽略。
现在：

- **API 33+**：`addRoute(0/0)` + `excludeRoute(该网段)`；
- **API 24–32**：算 `0/0 减去 direct` 的补集，逐条 `addRoute`（`complementV4`）。

域名形式的 direct 在 VPN 模式仍然无效 —— 内核按 IP 路由，看不到域名，这是
平台限制，不是漏做。

### 10.5 产物命名：`xehn-<版本号>.apk`

在 `app/build.gradle.kts` 里用 `androidComponents { onVariants { ... } }` 把
`VariantOutputImpl.outputFileName` 改成 `xehn-$buildVersionName.apk`。

注意两件事：

- **不能用老的 `applicationVariants.all`**：AGP 8 已废弃，而且它改的是「输出对象」
  的旧实现；`androidComponents` 是官方路径。
- **`Variant.versionName` 不存在**（只有 `applicationVariants` 的
  `mergedFlavor.versionName`）。这里从 `android.defaultConfig.versionName` 读，
  一处定义、两处使用（APK 名和 `BuildConfig.VERSION_NAME`）。

---

## 11. 0.2.15：本机 IP、账号、测速范围、出口归属地

### 11.1 「本机 IP」显示局域网地址

原来首页那一栏调 `probeLocalJSON` 显示**公网出口 IP** —— 它和「出口 IP」几乎相同，
用户既没法用它确认自己在哪个局域网，也没法据此给别的设备填局域网共享地址。
现在直接读系统网卡的 IPv4（`LocalNetwork.ipv4`），不发请求、立刻返回。

### 11.2 不再内置 WARP 账号

删掉 `assets/account.json`。每台设备首次连接自己注册，凭据落在
`filesDir/engine/account.json`，两条失效兜底：

- **14 天过期**（`accountMaxAge`）：到期删除并重新注册 —— CF 会注销长期不用的设备，
  之后握手一直失败，表象和「网络不通」完全一样；
- **连续 2 次整体失败**：`accountFailStreak` 达到 2 就删缓存，下次连接重新注册。

### 11.3 测速范围

「测延迟+速度」按当前选择决定范围：钉了节点 → 只测它；选了国家 → 只测该国；
都没选 → 全部。并发 8、测速预算 2s，98 个最坏约 2.5 分钟。

### 11.4 MASQUE 出口「上海变郑州」

出口 IP `104.28.245.200` 是 Cloudflare 的共享 NAT 地址，与 WG/AWG **相同是正常的**
（同一个 CF 出口）。不同地理库对同一 IP 会给出不同城市（上海/郑州都出现过），
这不是协议问题。

真正能区分线路的是 `/cdn-cgi/trace` 里的 `colo`（接入的边缘机场代码），现在连接
日志会写：`出口 104.28.245.200 (CN, colo=HKG)`。

---

## 12. 0.2.16：MASQUE 注册失败的真正原因

真机日志（2026-11-08 16:29）：

```
[tunnel] 准备 MASQUE 账号（首次需要注册 + 登记 ECDSA 公钥）…
[engine] 连接失败: MASQUE 注册失败: POST /reg:
         dial tcp: lookup api.cloudflareclient.com: no such host
```

**因果链**：`WarpVpnService.startConnect()` 先 `establish()` 建系统 VPN，再
`connect()`；账号注册发生在 connect 内部。此时系统 DNS 已经被路由进 tun，
而隧道还没通 —— 域名解析直接失败。WG/AWG 之所以能连，是因为它们的账号早就有
缓存，根本不需要联网注册。

修法：把账号准备**提到建 tun 之前**。

- 引擎新增 `Engine.PrepareAccounts(proto)` → `warpBackend.PrepareAccounts`
  → `warp.EnsureMasqueAccount`（MASQUE 时）；
- `WarpVpnService` 的 `ACTION_CONNECT` 改成协程：先在 IO 线程预注册，
  再 `startConnect()`。首次会慢几秒（注册 + ECDSA 登记），之后走缓存。

顺带把 VPN Gate 抓取改成**只走 WARP**（原先是 8s 直连超时后再走 WARP，纯白等），
超时从 20s 提到 40s（经 WARP 到日本回源经常 20s 以上）。

> 对照：官方 Cloudflare One Client 的 `conf.json` 里也是**匿名免费账号**
> （`account_type: free` + `license`，无登录），`tunnel_key_data` 为
> `secp256r1/masque`，MASQUE 端点只有 `162.159.198.2`（7 个端口），
> 并且用 `always_exclude` 把 `162.159.197.3` 永久排除出隧道 —— 正是为了避免
> 「建隧道后连不上控制面」这类死锁。

---

## 13. 0.2.17：分类只剩两类、测速真正出数

### 13.1 「未分类」必须消失

用户要求节点只有**家宽 / 机房**两类。原来两源都给不出强证据就写 `unknown`，
界面显示成 `JP未分类01`。

现在：

1. **两个源对所有 IP 都查**（ip-api 批量 + ipwho.is 逐个），不再只补 unknown；
2. 判定顺序：任一源说 hosting → 机房；ipwho 说 `type=isp` → 家宽；
   冲突（一个说 hosting、一个说 isp）→ 判**机房**（误标家宽的代价更大）；
3. 仍然没有强证据 → `heuristicClass()`：命中硬机房 ASN / 机房关键词判机房，
   否则判家宽（VPN Gate 节点绝大多数是住宅/小 ISP 接入）；
4. 最后再兜一遍，保证 `Class` 不会是 `unknown`。

### 13.2 测速全是「速度未测」的原因

真机日志（2026-11-08 16:48）里 33 个握手成功的节点**全部**「速度未测」：

```
[probe] 握手测试 1/49：jp-60.73.70.60-1941 握手成功 3037ms · 速度未测
```

原因不是网络，是**预算**：`probeDownloadBps` 原来只有 2 秒，而这条链路光
OpenVPN 握手就要 3–7 秒（日志里 3037ms、4983ms、7535ms），2 秒连 TLS 都没
完成；而且计时从 `client.Do` **之前**开始，握手时间被算进了「下载速度」。

改成：

- 总预算 8 秒（DNS + TCP + TLS + 首字节 + 2 秒下载窗口）；
- `start` 移到 `client.Do` 之后，**只统计真正在收数据的 2 秒**；
- 样本短于 0.3 秒判为不可信（返回 0，界面显示「—」）。

### 13.3 节点行布局

`名称 ｜ 速度 ｜ 握手延迟`：速度单独一列夹在中间（用户指定位置），
`JP家宽01` 的宽度从 84dp 放到 100dp 并加 ellipsis，避免「JP未分类」被截掉数字。

---

## 14. 0.2.18：全量测速停在 8/N

真机日志（2026-11-08 21:14）最后一行是 `握手测试 8/97`，之后再无输出、App 也没崩。

根因：探测有 **8 个 worker**，而每个「握手成功」的节点都会走 `measureThroughOpenVPN`
—— 它要起一个**完整的 gVisor netstack**（TCP/IP 栈 + goroutine）+ 一条 OpenVPN
数据通道。8 个并发 netstack 把手机 CPU/内存压满，worker 卡在泵里出不来（`dev.Read`
阻塞，`client.Close()` 又在等读循环），于是 8 个 worker 全部丢失，队里剩下 89 个
永远等不到 worker。

四处修法：

1. **测速限流**：`probeSpeedSlots` 容量 3 —— 握手仍并发 8（很轻），只有测速受限；
   等槽位最多 30 秒（正常排队 3×6=18s 足够），超时才放弃。
2. **硬超时**：`time.AfterFunc(budget+3s, forceClose)`，到点强制收掉，任何一步卡住
   都不会拖死 worker。
3. **关闭顺序**：`dev.Close()` → `ex.close()`。先关 dev 让泵里卡在 Read/Write 的
   goroutine 立刻返回，`client.Close()` 才不会等一个永远不返回的读循环。
4. **探测预算 6→10 分钟**，日志每行带单节点耗时（`… 握手成功 3767ms · ≈152 KB/s（7.2s）`），
   下次再出问题能直接看出是某个节点拖住、还是整体停摆。

---

## 15. 0.2.19：握手成功但没有速度

真机日志（2026-11-08 21:49）：

```
[probe] 握手测试 95/97：au-112.213.191.252-53956 握手成功 2430ms · 速度未测（8.4s）
[probe] 握手测试完成：97 个节点里 58 个能握手
[ui]   握手 + 测速完成：58/97 个能握手，50 个测到了速度
```

8.4 秒 = 握手 2.4 秒 + **测速 6 秒一个字节都没收到**。

原因：`probeDownloadBps` 原来把域名交给 netstack 解析（`stack.tnet.DialContext`），
而 **VPN Gate 节点普遍不转发 UDP 53** —— 6 秒全花在 DNS 上，TCP 都没开始。

修法：测速端点改用**主机 DNS 解析一次（缓存）+ 直连 IP + 固定 SNI**
（`DialTLSContext` 里 `tls.Config{ServerName: "speed.cloudflare.com"}`），
彻底绕开隧道内 DNS；失败原因（`tcp:` / `tls:` / `已连上但 2 秒内没有收到数据`）
写进 `OpenVPNProbe.Note`，日志会显示 `速度未测（tcp: i/o timeout）`。

> **为什么连上之后又有速度**：那是另一条链路。探测走「WARP 上游 → 节点 → CF」的
> 临时 netstack（6 秒预算），连接后走的是真实数据面（`measureExitBps`，20 秒 +
> 1 MiB 预热），后者当然能测出数。两者互不矛盾，**连接后的结果会写回本节点的
> 速度记忆**，所以再打开出口地区就能看到。

---

## 16. 0.2.20：赛风连不上（提前建 tun）与地区列表

### 16.1 赛风 14 个端点全「数据面不通」

真机日志（2026-11-09 12:37）：Psiphon 的上游连续 14 个端点
`握手成功，验证出口…` → `数据面不通（隧道内请求超时）`，最后 60 秒失败；
**同一时刻 OpenVPN 出口用同一条 awg 上游却是通的**（`上游就绪，出口 104.28.245.200`）。

两者唯一的差别是**建 tun 的时机**：

- OpenVPN 分支：`e.setTunFD(0)` → 引擎先建上游 → 回调 `TunProvider` 建 tun；
- Psiphon 分支：Kotlin **先** `establish()` 建 tun（整机路由立刻被接管），再建上游。

系统 VPN 一建立，即使 socket 被 `protect`，在「VPN 刚起来」的窗口里这条上游的
UDP 仍会被丢。修法是把顺序反过来：`psiphonTunProvider`（`warp/psiphon.go` 的
`psiphonTunProvider` + `SetPsiphonTunProvider`），上游就绪后才向 Android 要 fd。

顺带把重试从 3 次 / 150 秒收紧到 **2 次 / 90 秒** —— 根因修了，不必再用 150 秒
去赌第三个端点（用户明确要求连接时间短）。

### 16.2 出口地区列表首次为空

Psiphon 的可用地区是 tunnel-core 运行时上报的，没有独立 API：没连过就一定是空的。

新增 `RefreshPsiphonRegions()`（引擎）：

1. 起一条 WARP 上游（netstack）；
2. 以 `PsiphonOptions.RegionsOnly` 启动 Psiphon —— 不建 tun、不接管流量、不做
   出口测速，只在拿到 `AvailableEgressRegions` 后立即返回；
3. 落盘 `psiphon-regions.json`（`savePsiphonRegions`），下次启动直接预置。

UI：出口地区弹窗右上角「更新列表」；**首次打开且列表为空时自动拉一次**（只自动
尝试一次，失败后等用户手动点，避免每次弹窗都白等 30 秒）。

### 16.3 首次启动就注册账号

`MainActivity.onCreate` 起一个后台线程调 `EngineBridge.prepareAccountsOnFirstLaunch`
——只在本地没有 `account.json` / `masque.json` 时才联网注册，之后走缓存。日志有
`[ui] 首次启动：正在注册本机 WARP 账号…`，注册过程引擎会写 `[acct] …`。

> APK 内**不打包任何账号或节点**：`assets/` 只有 `psiphon/client.config`（官方
> Psiphon 客户端配置，必需且不含身份）。账号、节点、大陆路由表全部是运行时生成
> 并缓存在 `filesDir/engine/`。

---

## 17. 0.2.21：赛风「握手成功、数据面全不通」的残留状态

真机日志（2026-11-09 14:03）里有一段几乎是实验对照：

```
[psiphon] 8.6.112.92:2408  握手成功，验证出口… 出口 104.28.245.200 (CN)   ← 更新地区列表时，通
[tunnel]  8.6.112.172:2408 握手成功，验证出口… 数据面不通（隧道内请求超时）← 紧接着连接，14 个端点全死
```

两次相隔不到一分钟、同为 awg、同一个账号。差别只有两个：

1. 前者**没有系统 VPN**（`tun fd = 0`，RegionsOnly 模式）；
2. 后者紧跟在一次 Psiphon 会话之后。

三处修复：

- **`warp.ResetTransient()`**：连接前清掉 `outer` / `outerAcct` / `masqueNest` /
  `metaAddr` / `pingAddr`。这些是跨会话的指针，指向上一条已关闭的 netstack 时，
  新上游的 UDP 会被塞进死隧道 —— 表现正是「握手过、数据全丢」。
- **`newIPStack` 的 MTU 兜底**：`mtu < 576` 一律用 1280。gVisor 在 MTU=0 时连一个
  包都发不出去，而调用方完全看不出原因（`warp.Apply(Config{})` 会把 `tunMTU`
  置 0，这类空 Config 调用很容易踩到）。
- **诊断日志**：`Psiphon 上游：netstack 数据面（全局 tunFD %d→0, tunMTU %d）`。
  下次再失败，这一行就能确认是不是 MTU / tunFD 的锅。

> 建议的验证顺序：**先直接连接（不要先点「更新列表」）**。如果这样能连、而
> 「先更新再连接」连不上，就说明残留状态那一层还没清干净，把新日志里
> `netstack 数据面（… tunMTU …）` 那行发过来即可定位。

---

## 18. 0.2.22：赛风直连优先 + 上游 MTU 固定 1280

日志里那行诊断直接给出了答案：

```
[tunnel] Psiphon 上游：netstack 数据面（全局 tunFD 0→0, tunMTU 1500）
[tunnel] 8.6.112.156:2408 握手成功，验证出口… 数据面不通（隧道内请求超时）
```

**`tunMTU 1500`**：WARP 的 MTU 是 1280，而 gVisor netstack 被设成 Psiphon 自己
tun 的 1500 —— 每个包都超出 WARP 能承载的大小，握手（小包）能过，数据（大包）
一个字节也发不出去。对照 Aether 的日志：它根本不做这层上游
（`starting psiphon with no tunnel underneath it`），2 秒拿到地区、6 秒就绪。

两处改动（A+B）：

- **A：直连优先**。`DialPsiphon` 先跑 `dialPsiphonDirect`（不建上游，45 秒上限），
  失败才退到原有的「WARP 前置」。直连路径与 Aether 完全一致 —— Psiphon 本就是
  抗审查隧道，直连是它的设计用法。
- **B：上游 netstack 固定 1280**。`dialPsiphonOnce` 里 `tunMTU = 1280`（defer 还原），
  不再让 Psiphon 的 1500 泄漏到上游。

预期日志：

```
[psiphon] Psiphon 直连（不建上游隧道），等就绪上限 3m0s…
[psiphon] Psiphon can leave from: AT AU BE …        ← 约 2 秒
[psiphon] Psiphon 隧道已建立（1 条）
[psiphon] Psiphon 出口 … (…)
```

---

## 19. 0.2.23：出口验证误判（真正的原因）

0.2.22 的直连日志证明：**隧道其实是通的，是验证把它判死了。**

```
[tunnel] Psiphon 隧道已建立（1 条）
[tunnel] Psiphon[ConnectedServerRegion] {"serverRegion":"FR"}
[tunnel] Psiphon[TotalBytesTransferred] {"received":62,"sent":20693}
[tunnel] Psiphon 直连没成功（出口验证失败（SOCKS 127.0.0.1:41029））
```

### 19.1 `newIPStack` 的 DialContext 丢掉了请求地址

```go
DialContext: func(ctx, network, _ string) (net.Conn, error) {
    return tnet.DialContext(ctx, "tcp", metaDialAddr())
}
```

第三个参数（请求自己的地址）被丢弃，一律用全局 `metaDialAddr()`。当 `metaAddr`
为空时它返回 **空串** → `Dial("tcp", "")` 必失败 → 连
`https://1.1.1.1/cdn-cgi/trace` 这种 **IP 字面量**也拨不出去 → `verifyEgress`
三档全灭 → 报「数据面不通」。

### 19.2 谁把 metaAddr 清空的：`PrepareAccounts`

0.2.16 加的「连接前预注册账号」里调了完整的 `warp.Apply(Config{})`，它会
`metaAddr.Store(nil)`。于是**每次连接前**缓存必被清 → 必须重新解析 → WARP 刚
起来时解析经常失败 → 必误判。

这解释了两个场景的差别：

- 「更新地区列表」不经过 `PrepareAccounts` → metaAddr 还是上次的 → 通过；
- 连接必经过 `PrepareAccounts` → metaAddr 被清 → 全灭。

### 19.3 与基线的对比

```powershell
git show 3e9caba:engine/warp/tunnel.go | Select-String metaDialAddr
```

基线（`3e9caba`，2026-10-22 可运行状态）里 `DialContext` 也是 `metaDialAddr()`，
但**基线能连** —— 因为那时没有 `PrepareAccounts`，`metaAddr` 从上次会话一直
保留着。所以问题不是基线写法，而是 0.2.16 引入的「连接前 Apply」。

### 19.4 本版修复

1. **删除赛风直连**（按要求，只走 WARP 前置）；
2. `DialContext` 尊重传入地址：`metaAddr` 为空时用它 → IP 字面量档恢复可用；
3. `probeViaSocks` 加第三档 IP 字面量（`https://1.1.1.1/cdn-cgi/trace`）；
4. `PrepareAccounts` 改用 `warp.SetCredsPaths()`，只设凭据路径，**不再清 metaAddr**；
5. 保留上游 netstack MTU 固定 1280。

---

## 20. 0.2.24：赛风连上了，但界面说「系统 VPN 未启用」

### 20.1 状态没回填（不是隧道的问题）

0.2.20 把 Psiphon 改成「先上游、后 tun」之后，tun 是在 `psiphonTunProvider`
里建的，而 `startConnect` 里那段「建完 tun 回填 `setTunFD` / `setVPNState(true)`」
**根本没机会执行**。于是：

- 隧道真的通（能上网、出口 IP 是 Psiphon 的 45.33.64.181）；
- 引擎快照里 `vpn=false` → 首页显示「系统 VPN 未启用（流量不会走隧道）」；
- 出口看门狗（`needRecover`）也不工作。

修法：`psiphonTunProvider` 建完 tun 立即回填 `setTunFD` / `setVPNState(true)` 并
`refresh`。

> 顺带一句：首页的 ↑↓ 速率与总量在 Psiphon 模式下恒为 0 是正常的 —— tun fd 直接
> 交给了 Psiphon 的 packet tunnel，引擎不经过任何数据包，统计不到。

### 20.2 速度慢：netstack TCP 缓冲一直是 0

`netstackTCPBufferMax = 0` 意味着 gVisor TCP 用上游默认缓冲（1MB 量级）。
`tunnel.go` 里自己的注释写着：**「实测把 WARP→节点 这条链锁在 17 Mbps」** —— 和
用户反馈的「能连但慢」完全吻合。

当时关成 0 的理由是「开到 8MB 后出现握手成功但数据面不通」，而那件事的真正原因
是出口验证的 DialContext 丢地址（第 19 节）。现在按注释里给自己留的建议：

```go
const netstackTCPBufferMax = 2 << 20   // 2MB ⇒ RTT 250ms 时约 64 Mbps
```

> 再往上（4/8MB）要真机对照，不要一次跳上去。

---

## 21. 0.2.25：赛风地区测速 + SOCKS 转发优化

### 21.1 出口地区「测速」

新增 `Engine.ProbePsiphonRegions(regionsCSV)`：逐个国家走一遍 **WARP 前置 + Psiphon**
（`RegionsOnly`，不建 tun、不接管流量），拿到该地区的 SOCKS 后用
`warp.ProbeSpeedViaSocks` 下载 512 KB 计算速度；`ms` 是「开始拨号 → Psiphon 就绪」
的耗时。

UI：出口地区弹窗右上角 **「测速」**，结果直接写在每个国家行上
（`320ms · ≈1.2 MB/s`）。慢：每个国家 8–15 秒。

### 21.2 SOCKS 转发：128 KB 缓冲 + TCP_NODELAY

`serveSOCKS` / `dialDirect` 原来是裸 `io.Copy`（32 KB 缓冲、不碰 Nagle）。
Psiphon 的整个上游都走这个 SOCKS，32 KB 的小缓冲 + Nagle 会把高 RTT 链路的吞吐
压得很低。改成 `pipeBoth()`：两边 `SetNoDelay(true)`，`io.CopyBuffer` 用 128 KB。

> 观察到但**没有改**的一点：Psiphon 的 tun MTU 是 1500，而它的上游 WARP 只有
> 1280。内层 1500 的包在外层会被切成两段，理论上有约 10% 的效率损失。要不要
> 降到 1280 需要真机对照（改小会让终端的 MSS 变小，可能反而更慢），先看测速数据。

---

## 22. 0.2.26：地区测速把资源耗光，导致随后连不上赛风

真机日志（2026-11-09 15:22）的顺序很清楚：先测了 27 个地区，然后连接失败。

**测速侧完全正常**（每个地区都有值）：

```
[psiphon] 地区测速 AT：≈99 KB/s
[psiphon] 地区测速 AU：≈84 KB/s
[psiphon] 地区测速 BE：≈274 KB/s
[psiphon] 地区测速 CA：≈6 KB/s
[psiphon] 地区测速 BR：失败  Psiphon 本次不提供 BR 地区的出口
```

**紧接着的连接失败**：

```
[tunnel] Psiphon[RemoteServerListResourceDownloadedBytes] {"bytes":0,...}
[tunnel] Psiphon[CandidateServers] {"count":13,"initialCount":0,...}
[engine] 连接失败: Psiphon 在 1m29.999s 内没有建立隧道
```

`bytes:0` = 远程服务器列表没下载到；候选只剩 13 个（正常是 20+）。根因是
`ProbePsiphonRegions` 对**每个地区**都 `DialPsiphon` 一次 —— 27 次「建 WARP 上游
+ 启动/停止 Psiphon」，把 socket / netstack / tunnel-core 的进程内全局状态全耗光。

三条修法：

1. **一条上游复用给所有地区**：`warp.OpenUnderlay` 只建一次，每个地区改用
   `warp.ProbePsiphonRegion(ctx, …, upSocks, region, …)`（同一上游 SOCKS 上起停
   Psiphon）。27 条上游 → 1 条。
2. **测速结束后冷却 2 秒**再放行正式连接（`psi` 是进程内单例，刚 `Stop` 完立刻
   `Start` 拿不到服务器列表）。
3. **测速进行中拒绝连接**（`probingRegions`）：两者共用同一个 `psi`，同时跑只会
   互相破坏，明确报错比静默失败好。

UI 也加了进度：`测速中… 3/27`（从引擎日志里取），27 个地区要 5 分钟以上，没有
进度看起来就是卡死。

---

## 23. 0.2.27：测速「全部失败」是我用错了上游函数

真机日志（2026-11-09 15:49）：

```
[psiphon] 地区测速：先建一条 WARP 上游（各地区共用）…
[psiphon] 8.35.211.16:2408  握手成功，验证出口… 数据面不通（隧道内请求超时）
[psiphon] 8.35.211.157:2408 握手成功，验证出口… 数据面不通（隧道内请求超时）
```

0.2.26 为了「一条上游复用」调了 `warp.OpenUnderlay` —— 但那个函数是给**「经
WARP 拨 OpenVPN 节点」**用的，它的 `Dial` 参数里**没有 `SocksListen`**。也就是说
这条上游根本没有本地 SOCKS，Psiphon 无处挂载，紧接着的验证自然全灭。

修法：新增 `warp.OpenPsiphonUnderlay`（`Dial` + `SocksListen: 127.0.0.1:0` +
`SocksRequired: true`），和单国测速 `dialPsiphonOnce` 走的是同一条路径。

另外两点：

- **每国上限 45s → 15s**。成功的地区实测 6–10s 就绪；拖满 45s 的地区基本就是要
  失败，白等只会让 25 个国家变成十分钟。
- **边测边显示**：新增 `RegionProbeSink` 接口，引擎每测完一个国家回调一次
  （`OnRegionProbe(region, ms, bps, ok, err)`），Kotlin 切主线程更新那一行。以前是
  等全部跑完才一次性刷新，看起来就是「一直转圈，最后冒出一片失败」。

---

## 24. 0.2.28：国家数 27 vs 25、测速偏慢

### 24.1 刷新列表 27 个，测速时只有 25 个

真机日志同一份里就同时存在：

```
[psiphon] Psiphon 上报可用地区 27 个                    ← 刷新列表那次会话
[psiphon] Psiphon 可用出口地区 25 个：AT AU BE CA … US  ← 测速时每次会话
```

这不是我们的 bug：**Psiphon 每次会话连到的服务器集合不同，能落地的地区就不同**。
27 是上一次的、25 是这一次的，差的是 BR 这类「本轮没有服务器」的地区。

改进：测速跑完**第一个国家**后就把本次会话的上报列表记下来（`known`），
后续不在列表里的地区直接标「本次会话不提供该地区」并跳过 —— 以前 BR 要白等
十几秒才失败。

### 24.2 测速只有 200–350 KB/s

`ProbeSpeedViaSocks` 原来一上来就计时：前 512 KB 基本全在 **TCP 慢启动**里，
测出来只有稳态的几分之一。正式出口测速（`measureExitBps`）一直是「1 MiB 预热
+ 3 秒采样」，探测这边漏了预热。

现在先丢 **256 KB** 不计数，再计时读 512 KB。同一条链路测出来的数字会明显更接近
真实值（也更能区分「真的慢」和「还没起来」）。

---

## 25. 0.2.29：测速压到 2 分钟，并修「共用上游后更慢」

### 25.1 为什么 2 分钟内测不完 25 个国家

Psiphon 的 `psi` 是**进程内单例**，两个国家不能同时跑（`psi.Start` 会直接拒绝）。
一个国家最少要「启动隧道 5–8s + 测速 1.5s」，25 × 7s ≈ 3 分钟 —— 这是物理下限，
不是实现问题。

所以改成**硬预算 110 秒**：到点就停，已测的照常显示，剩下标「超时未测（2 分钟
预算用尽）」。同时把每国上限 15s → **8s**，采样 512KB → **256KB**（预热 128KB），
测速超时 8s → 6s。

### 25.2 共用上游之后变慢：`psi` 没停稳

两份日志对比很清楚：

| 版本 | 上游 | 结果 |
|---|---|---|
| 16:09 | 每国独立 | AT 276、AU 356、BE 232、DE 264 KB/s |
| 16:26 | 共用一条 | AT 失败、AU 70、BE 失败、DE 73、DK 46 KB/s |

共用上游省掉了 24 次建隧道的时间，但每国 `Stop → 立刻 Start`，Psiphon 内部
还没收拾完就被重新拉起，于是「8–15s 内没有建立隧道」或者「连上了但测不出速度」，
成功的那些也只剩几十 KB/s。

修法：每国之间等 **500ms** 再进下一个。仍然共用一条上游（省时间），但给 `psi`
一个停稳的窗口。

> 查法：解压 APK 取 `libgojni.so` / `classes*.dex`，转 Latin1 后按 UTF-8 字节做 `IndexOf`（PowerShell 一行即可），比逐个装上试快得多。

---

## 26. 0.2.30：测速口径、节点行排版、OpenVPN 下行、赛风地区全测

四个问题来自同一份真机日志（2026-11-09 17:03）。前三个是「数字不可信」，
第四个是「只测了一部分」。

### 26.1 单流测速与 speedtest 差 25 倍（必须多流）

日志：`jp-219.75.197.22-1596 握手成功 3434ms · ≈79 KB/s`，而同一节点用 speedtest
实测下行 **17 Mbps**（≈2 MB/s）。差的不是节点，是测法：

- 单流在「手机 → WARP → 跨境节点」这条 200–400ms RTT 的链路上会同时被三件事拖死：
  慢启动（2 秒窗口基本全在爬坡）、丢一个包 cwnd 腰斩、以及「窗口/RTT」的物理上限；
- speedtest 用的是 4–8 条并发流，它给出的是**线路能给多少**，不是**一条流能给多少**。

修法：`engine/warp/speedprobe.go` 的 `speedProbeVia`——**4 条并发 HTTP 流 +
预热 800ms + 稳态窗口 2s**，取窗口内所有流的总字节数。节点测速、赛风地区测速、
串行兜底路径全部走它，保证「同一个数字」的口径一致。

> 判据：日志里同一节点从「≈79 KB/s」变成与 speedtest 同量级（MB/s 级）。

### 26.2 节点行排版：成功不再出现「握手」两个字

旧文案是 `握手 3341ms` + 单独一列速度，两个数字来自**不同的存储**（握手来自
`NodeProbeStore`、速度来自 `NodeSpeedStore`，后者是「上次连上它时」的出口速度，
6 小时有效）。于是出现「握手成功、只有延迟、速度是别人的」这种行 —— 用户明确
不接受。

现在的排版（`SettingsScreen.kt` 的 `OpenVpnNodeRow`）：左边节点名，右边一列：

| 状态 | 显示 |
|---|---|
| 握手成功且有速度 | `≈2.0 MB/s · 3214ms`（**不出现「握手」**） |
| 握手成功但一个字节都下不来 | `测速失败`（标红，不再伪装成成功） |
| 握手失败 | `握手失败`（标红） |
| 没测过 | `未测`（有历史实测速度时会带上） |

配套：`NodeProbeStore.Probe` 增加 `bps` 字段（`ms|ok|bps|at`，3 段旧格式按 bps=0
兼容读取），`VpnGateNode.probeBps` 只代表**这一次探测**测到速度。

### 26.3 OpenVPN 出口下行只剩几兆：三处叠加

用户反馈「以前有 100 兆，现在几兆，好的十几兆」。逐个查下来是三处：

1. **gVisor 的接收缓冲自适应默认是关的**（最致命）。`tcpip.TCPReceiveBufferSizeRangeOption`
   的 `Max` 只在自适应打开时才有意义 —— `endpoint.go` 的 `ModerateRecvBuf` 第一句就是
   `if e.RcvAutoParams.Disabled { return }`。所以 0.2.24 把 Max 从 0 调到 2 MiB 根本没生效，
   窗口永远停在 `Default`（1 MiB）：1 MiB / 400ms ≈ **20 Mbps 封顶**，正是「几兆到十几兆」。
   修法：`netstackx/tun.go` 里显式 `TCPModerateReceiveBufferOption(true)`，并把正式会话的
   Max 提到 **8 MiB**（8 MiB / 0.3s ≈ 213 Mbps），测速用的临时栈 4 MiB。
2. **OpenVPN over TCP 没关 Nagle**。协议是「一个 IP 包一次 Write」，1217 字节 < MSS 1240，
   在 Nagle 眼里是「小段」，高 RTT 下要等 ACK 才发下一段。修法：`dialThroughStack`
   里对 TCP 连接 `SetNoDelay(true)`。
3. **每包 64 KB 分配**。`datagramPacketIO.ReadPacket` 每读一个包就 `make([]byte, 64*1024)`：
   1160 字节的包、每秒 1 万包 = 每秒 640 MB 垃圾，GC 直接把吞吐压在几兆。
   修法：复用 64 KB scratch 缓冲，只按实际长度拷一份（垃圾降到 1/55）。
   另外把 `netstackx` 的 `incomingPacket` 从无缓冲改成 64 缓冲，突发时不再逐包阻塞。

### 26.4 赛风地区：串行只能测前 10 个 → 每个地区一条 controller

`MobileLibrary/psi` 的 `controller` 是**进程内全局变量**，串行 27 个地区（每个 8–10 秒）
在 110 秒预算里只够跑前 10 个，剩下的只能标「超时未测」。

修法：`engine/warp/psiphon_region.go` 直接用 tunnel-core 的 `psiphon` 包 ——
`NewController` 是实例级的，`OpenDataStore`/`CloseDataStore` 是**引用计数**的
（`psiphon/dataStore.go` 明确支持嵌套打开），所以 4 个地区可以并行。
27 个地区 4 路并发 ≈ 1 分钟跑完，**全部地区都有结果**。

三个边界：

- 建 controller 的准备工作（Commit / OpenDataStore / NewController）用
  `psiphonSetupMu` 串起来 —— `Commit` 里那段 `if !FileExists { os.Mkdir }` 并发会撞车；
- notice writer 是进程级的，测速期间 `MutePsiphonNotices()` 静音，正式连接时
  `psi.Start` 会重新装上自己的 writer；
- 所有地区都是「基础设施起不来」时，自动回退到原来的串行实现（慢，但不会整块失效）。

---

## 27. 0.2.31：本地代理 / 局域网共享在 VPN 模式下「开了也没用」

用户反馈两件事：局域网共享连不上、VPN 模式下 DNS 泄露。第一个不是配置问题，
是四处**互不相干的门槛**把功能整条掐断了。

### 27.1 四个门槛（任何一个都足以让端口不存在）

1. **`session.go` 里的 `tn.stack() != nil`**。fd 模式（系统 VPN）的隧道根本没有
   netstack（`newWGTunnel` 在 `tunFD > 0` 时 stack 是 nil），于是
   `startSocks` 永远不执行 —— 设置里开关是开的、日志里一行也不写、端口不存在。
   MASQUE 路径（`masque.go`）有同一句，一起删掉。
2. **Kotlin 侧把地址清空了**。Psiphon / OpenVPN 两个分支里写着
   `e.setSocksListen("")`，等于「这两种出口下永远不要本地代理」。现在改成按设置
   传 `proxyListenAddr()`。
3. **界面拿不到真实地址**。`VpnState.socks` 这个字段一直存在，但 `merge()` 从来
   没从引擎状态里读过它 —— 界面永远显示设置里那个「预期地址」，端口没起来也照显。
   现在引擎 `StatusJSON` 回填 `socks`（真实监听地址，端口可能是内核临时给的），
   断开时清空。
4. **Psiphon 的 SOCKS 只绑 127.0.0.1**。就算前三条都修好，局域网电脑也只能连到
   一个回环监听。所以给 Psiphon 会话单独开一个面向用户的监听，**链式经
   Psiphon 的 SOCKS** 出去（`Session.userLn` 与内部 `ln` 分开存）；OpenVPN 会话
   同样在 `DialOpenVPN` 结束后开一个。

拨号路径（`engine/warp/socks.go` 的 `socksPath`）按会话种类分三支，这一支必须
分对，否则「能连上但出口不对」：

| 会话 | 拨号 |
|---|---|
| Psiphon | 链式经 psiphon 自己的本地 SOCKS |
| OpenVPN 节点 | 宿主 dial（会被系统路由进 tun → 走节点）；**不能**用上游 netstack，那是 WARP 的出口 |
| 仅代理（netstack） | netstack dial，域名在隧道内解析 |
| 其它 fd 模式 | 宿主 dial（同样靠系统路由进 tun） |

> 关键点：fd 模式下这些 socket **不要** protect。protect 之后流量会绕开隧道
> 直接从物理网卡出去 —— 用户以为在用代理，实际是直连。

### 27.2 DNS 泄露：默认列表里就有一个「国内解析器」

leak 测试（ipleak / dnsleaktest）判的是「最终是谁替你解析的」。三处叠加：

1. 默认 DNS 是 `1.1.1.1, 223.5.5.5`。查询哪怕走了隧道，落地解析器仍是阿里 DNS，
   测试站点直接判泄露；
2. **「绕过大陆」分流会把 CN 网段从 tun 里排除**，223.5.5.5 正在 CN 网段里 ——
   查询根本不进隧道，从物理网卡直发。这是**真泄露**，不是显示问题；
3. **「黑名单」分流**只抓规则里写 proxy 的网段，默认路由不加，DNS 一样直连；
4. 没开 IPv6 时不加 `::/0`，v6 里的解析器查询也绕过隧道。

修法（设置 → 网络 → DNS 防泄漏，默认开）：

- 默认列表改成只有 `1.1.1.1`；开启防泄漏时，从候选里**剔除已知的国内公共解析器**
  （`LEAKY_RESOLVERS`，阿里 / 114 / DNSPod / 百度 / CNNIC / 字节 / 各地电信），
  顺序是「服务器 push 的 > 用户列表（已过滤）> 1.1.1.1」；
- 给每个下发的解析器加 **/32（/128）主机路由**：黑名单模式下也强制进隧道；
- 防泄漏开启且没开 IPv6 时，仍然抓 `::/0`（fail closed）。不抓的话，v6 流量
  （含 v6 解析器查询）走物理网卡，是「明明开了 VPN 还泄露」的常见原因；
- 永不下发空列表 —— 空列表时系统会退回物理网络的 DNS，等于没开 VPN。

日志里能直接核对：`[dns] 防泄漏：下发 1.1.1.1（1 条主机路由强制走隧道），已剔除国内解析器 223.5.5.5`。

---

## 28. 0.2.32/0.2.33：固定节点「Cannot set address」、十几兆的假高速、DNS 告警到底在说什么

### 28.1 固定节点全失败：`Cannot set address`

真机日志（2026-11-10 12:10）四次固定节点全部停在同一句：

```
[tunnel] OpenVPN 已握手，下发地址 10.211.1.9/32 …
[vpn] 第 1 次 establish（10.211.1.9/32, MTU=1160, 分流=global）…
[vpn] OpenVPN 建 tun 失败: Cannot set address
```

这不是节点坏了，是**系统拒绝把 10.211.1.x 配到 tun 上**。0.2.32 加了「换前缀」
（/32→/24→/16），真机日志证明**三个前缀全被拒** —— 所以不是前缀问题，是这个地址
本身在系统眼里不可用（10.0.0.0/8 同时是家用宽带与运营商 CGNAT 的常用网段）：

```
[vpn] establish 失败（IllegalArgumentException: Cannot set address / Remote stack trace:
    at com.android.server.connectivity.Vpn.jniSetAddresses(Native Method)
    at com.android.server.Vpn.establish(Vpn.java:1860)
），换前缀 /24 再试
```

0.2.33 改成**地址替换（一对一 NAT）**，这才是正解：

- 系统 tun 上放 `192.0.2.111/32` —— 192.0.2.0/24 是 RFC 5737 的 TEST-NET-1（保留给
  文档），任何真实网络都不会分配，**永远不会冲突**；
- 节点认的仍是它下发的地址，所以由引擎在包泵里替换
  （`engine/warp/iprewrite.go`）：出去的包把**源**地址换成节点下发的，回来的包把
  **目的**地址换回来；
- 替换只改地址（IPv4 头 + TCP/UDP 校验和一起重算），不改端口/序列号，对节点和
  应用都透明。

```
[vpn] 第 1 次 establish（tun=192.0.2.111/32，节点下发=10.211.1.145/32, MTU=1160, 分流=global）…
[tunnel] 数据面地址替换：tun 192.0.2.111 ↔ 节点 10.211.1.145（节点侧看到的仍是它分配的地址）
[vpn] OpenVPN 系统 VPN 已启用（tun=192.0.2.111/32 ← 节点 10.211.1.145, tun fd=203, MTU=1160）
```

> 判据：固定节点能连上并出数据；`ipinfo.io` 显示节点所在国；DNS 走
> `10.211.254.254`（节点侧解析器）。
>
> 为什么不能用「换个地址但不做替换」：节点按 ifconfig 做回程 NAT，源地址不是它
> 分配的那个，回程包就找不到我们 —— 表现是「连上了、什么都打不开」。

### 28.2 「十几兆/秒」是缓冲排空造成的假高速

0.2.30 的测速是「窗口内总字节 ÷ 窗口时长」，但**窗口开始前**每条流在本端（gVisor /
内核）的接收缓冲里已经攒了几 MB（测速栈缓冲上限 4 MiB × 4 流 = 十几 MB）。这些字节
是预热阶段收到的，却会在窗口前半段被飞快读出来并计入窗口 —— 一条 2 MB/s 的链路能
报出 17 MB/s。

现在改成**逐区间采样（250ms）× 中位数**：丢掉前两个区间（排空缓冲 + 慢启动尾巴），
其余区间的速率取中位数。中位数对「某条流提前读完」这种掉速也免疫。

> 判据：同一节点在 speedtest 与这里的数字应在同一量级；真正的日本 10G 家宽仍可能
> 报 10 MB/s 以上 —— 那是真的，不是算错。

### 28.3 DNS 告警：它判的是「国家不一致」，不是「查询出了隧道」

用户截图里的三条解析器是 `162.158.185.202/.203/.28` —— 全是 **Cloudflare**，
说明查询确实走了隧道并在 Cloudflare 解析（没有落到运营商）。告警文案是
「解析器在 US，出口在 CN，不一致」，而出口 `104.28.245.200` 是 Cloudflare WARP
的出口 IP，只是它的**注册地**是 CN。

所以：

- 查询路径没问题（`/32` 主机路由把它钉在 tun 里）；
- 不一致来自「WARP 出口 IP 注册地 = CN」而「Cloudflare 递归出口注册地 = US」。

能真正对齐的只有一条路：**用出口那台机器自己的解析器**（它一定和出口同国）。
0.2.32 起，服务器下发的 DNS 里只要有私有地址（10/8、100.64/10 等），就只保留它、
丢掉 `8.8.8.8` 这类公共解析器 —— 于是「JP 节点 + JP 节点自己的解析器」，
测试显示的国家就一致了：

```
[dns] 防泄漏：下发 10.211.254.254（来源：服务器下发，1 条主机路由强制走隧道）
```

反过来，**不要**为了这个分数改用运营商 DNS：它的递归查询本身在墙内，被污染的
域名会拿到错误 IP —— 那是拿「能不能上网」换一个测试分数。

---

## 29. 0.2.34：刷新节点拉不到列表（WARP 上游起不来）

真机日志（2026-11-10 16:06）两连败，形态很典型：

```
[vpngate] 候选端点 28 个 × 端口 [2408 500 1701 4500]（awg），预算 1m0s
[engine] 刷新节点失败: … 在 1m0s 内没有找到可用端点（试了 20 次）
--- 再点一次 ---
[vpngate] 8.35.211.155:2408 握手成功，验证出口…
[vpngate] 8.35.211.155:2408 数据面不通（隧道内请求超时），换下一个
```

「20 个端点一个都握不上」= 这条网络在拦 UDP；「握手成功、数据面不通」= 小包能过、
数据大包被掐。刷新节点是**整条功能的第一步**，卡在这里等于什么都用不了，所以不能
只试一种传输：

1. **协议回退**（`dialFetchUnderlay`）：用户选的协议 → `awg` → `wg` → `masque`
   （H3/UDP）→ `masque-h2`（**TCP/443**，运营商整段封 UDP 时它是唯一的活路）。
   首个协议 30s、其余 15s，总上限 75s，不会把「换条路」拖成几分钟。
2. **账号兜底**（`RefreshVPNGateNodes`）：全部协议都失败时，删掉本地 WARP 账号、
   重新注册，再抓一次。被 Cloudflare 注销/限速的设备，握手照样成功、数据一个字节
   都不给 —— 表象和「网络不通」完全一样，靠换协议救不回来，只能换设备身份。

> 判据：日志里出现 `awg 上游失败：… → 换 wg 再试一次上游… → wg 上游成功` 或
> `重置账号后刷新成功`，节点列表正常刷出。
>
> 记住一条：**测速能测出几十/几百 KB/s、连接却失败**，多半不是节点问题，而是
> 「握手路径」和「数据路径」被分开对待了（DNS/DPI/地址冲突都可能）。看日志里失败
> 停在哪一步，再决定是换协议、换地址还是换账号。

---

## 30. 0.2.35：建 tun 被拒的第二种形态、反复注册账号、刷新进度

### 30.1 连 192.0.2.111 也被拒 → 地址不能写死

0.2.33 把 tun 地址换成保留地址后，真机日志（16:40）**还是同一句**：

```
[vpn] 第 1 次 establish（tun=192.0.2.111/32, 节点下发=10.211.1.1/32 …）…
[vpn] OpenVPN 建 tun 失败（IllegalArgumentException: Cannot set address /
    at Vpn.jniSetAddresses(Native Method) … at Vpn.establish(Vpn.java:1860)）
```

说明撞的不是「网段被占用」，而是**上一个 tun 接口还没回收时残留的同一个地址**
（`fd00:1:fd00:1:fd00:1:fd00:1/128` 每次都一样，最容易撞）。所以地址不能写死：

| # | tun 地址 | 带 v6 | 用途 |
|---|---|---|---|
| ① | 192.0.2.111 | 是 | 正常情况，v6 也抓（防泄漏） |
| ② | 192.0.2.111 | 否 | 排除「v6 地址残留」 |
| ③ | 192.0.2.x（随机） | 否 | 排除「v4 地址残留」 |
| ④ | 198.18.0.x（随机） | 否 | 整个网段都被系统记着 |

成功的那组地址会通过 `Engine.SetOpenVPNLocalAddr` 回填给引擎，包泵按它做
源/目的替换 —— 所以走哪一组都不影响连通性，日志里会看到：

```
[vpn] 第 1 次 establish（2/4 保留地址，不带 v6：tun=192.0.2.111/32 …）…
[vpn] OpenVPN 系统 VPN 已启用（tun=192.0.2.111/32 ← 节点 10.211.1.1, tun fd=203 …，本轮未抓 v6）
```

### 30.2 「每次启动都在重新注册 WARP 账号」

根因是**错误包装用了 `%v`**：`试了 N 个 OpenVPN 节点都失败（最后一个错误：%v）`
把 `errTunEstablish` 这条链切断了，于是 0.2.34 里那句「建 tun 失败不算账号问题」的
豁免从来没生效 —— 两次失败就把 `account.json` 删掉，下次启动重新注册一台设备。
用户看到的就是「每次都在注册」。

修法三条：
1. 改成 `%w`，`errors.Is(err, errTunEstablish)` 才能真正命中；
2. 只有「基础 WARP 隧道自己的失败」才计入 streak —— 节点出口（OpenVPN/Psiphon）
   连不上是节点/网络的事；
3. **刷新节点失败不再重置账号**（0.2.34 加的那条已删）：换协议已经在
   `dialFetchUnderlay` 做了，账号是启动时注册好的，不该因为一次抓取失败就换设备。

### 30.3 刷新节点没有进度说明

刷新走的是引擎日志（`[vpngate] 候选端点… → 握手成功… → 换 wg 再试…`），但选择器
对话框里只写了「刷新中…」。现在把最近一条 `[vpngate]` 日志同步显示在对话框里，
和「测延迟」的进度条同一套做法。

### 30.4 关于 CFNEW（byjoey/cfnew）能不能直接借鉴

读它的 README 后可以确认两件事：

1. **CFNEW 本身不是 mihomo 核心**，它是跑在 Cloudflare Workers 上的 JS 脚本
   （edgetunnel 改造）：入站 VLESS/Trojan、在 Worker 里生成各客户端订阅。
   「家宽链式」靠的是**客户端** mihomo（≥1.19.25）的 `type: openvpn` +
   `dialer-proxy` —— 也就是 mihomo 负责 OpenVPN 出站和 tun 数据面。
2. **它的延迟测试不是 OpenVPN 握手**：测的是 Cloudflare 优选 IP 的 TCP/TLS 延迟
   （并发 1–50、自动扣掉 DNS+TLS 时间）。所以「几秒测上百个」和「节点能不能连」
   本来就是两个问题。

我们这边 `engine/third_party/mihomo` 只 vendored 了 `openvpn`（客户端）和 `common`，
**没有** adapter / tunnel / listener(sing-tun) —— 要照搬「OpenVPN 作为 mihomo 出站、
tun 由内核建」这套，等于把大半个 mihomo 内核引进来（数万行 + 依赖）。这是可选项，
不是这一轮能顺手做完的事；本轮先把「建 tun 被系统拒绝」这条硬伤解决掉。

---

## 31. 0.2.36：先量清楚「慢在哪一层」

用户固定韩国节点，手机下行只有几兆，而**同一节点桌面版（mihomo 内核 + WARP 前置）
能跑到 100 Mbps**。两边链路结构其实一样：

```
桌面：应用 → wintun(内核 TCP) → mihomo 出站 → openvpn 客户端 → dialer-proxy(WARP) → UDP
手机：应用 → 系统 tun(内核 TCP) → 包泵 → openvpn 客户端 → netstack(WARP) → UDP
```

差异在「外层」：桌面 Windows 上 WARP 前端常是内核 WireGuard（或带批处理的
sing-wireguard），我们外层是**用户态 gVisor TCP**。所以手机上限天然低一截 ——
但 10 Mbps 对 100 Mbps 差了十倍，不能只用「手机 CPU 慢」解释。

**不能靠猜。** 0.2.36 在每次进程内第一次连 OpenVPN 出口时，先用**同一条 WARP 上游**
量一次它自己的下载吞吐（4 流，600ms 预热 + 1500ms 窗口），日志里一行：

```
[diag] WARP 上游自身吞吐 ≈ 8200 KB/s（4 流）
```

判据：

| 这一行的值 | 说明 | 下一步 |
|---|---|---|
| 几百 KB/s | 上游本身就被限速（国内直连 WARP 很常见） | 换端点/协议，或加中转，优化节点没用 |
| 几 MB/s，节点只有几百 KB/s | 瓶颈在 OpenVPN 传输层（用户态 TCP 窗口/丢包） | 做批处理/GSO（sing-tun 那套），或换 UDP 外层 |
| 十几 MB/s 以上，节点也慢 | 节点上传有限（VPN Gate 是志愿者家宽） | 换节点，不用改代码 |

同时做了两处**与诊断无关、但确定有益**的改动：

1. `netstackx` 的 `WriteNotify` 从「一次通知只取一个包」改成**把队列排空**，
   并把 `incomingPacket` 从 64 加深到 256 —— 上游 wireguard-go 的写法在高 pps
   下会把通知开销放大，突发时队列越积越多；
2. 保持 4 流测速口径不变，避免又出现「数字变了但没人知道为什么」。

### 31.1 诊断结果与它的含义（0.2.37）

真机（17:48）第一次量出来：

```
[tunnel] 诊断：WARP 上游自身吞吐 ≈ 36719 KB/s（4 流）     ← 294 Mbps
[tunnel] OpenVPN 出口 218.48.52.240 (KR)（节点路径 583 KB/s）
[vpn]    出口实测速度 ≈854 KB/s（KR家宽01）
```

**WARP 层完全不是瓶颈**（用户自己用 WireGuard 单层测也是 200–700 Mbps）。
但 18 个不同韩国节点（不同 ISP）全都落在 300–600 KB/s —— 这么整齐，不像节点上传，
更像「一条长连接被窗口钉住」：单条 gVisor TCP、RTT 60–80ms、窗口若只有 64–90 KB，
上限就是 1–1.4 MB/s，正好对上。

所以 0.2.37 把 gVisor 的**接收缓冲自适应关掉，改回固定大窗口**
（`Default = Max = 4/8 MiB`）：

- `ModerateRecvBuf` 是「本轮拷给用户的字节比上一轮多才抬窗口」的正反馈，
  窗口小 → 拷得少 → 不再增长。低 RTT 的短连接看不出问题，高 RTT 的长连接就被压住；
- 固定大窗口会在握手时协商窗口缩放（>64 KiB 才开），BDP 一次给足；
- 缓冲按实际到达的数据分配段，不是一上来就吃掉 4/8 MiB。

同时把诊断升级成**单流 + 四流**两档：

```
[diag] WARP 上游 1 流 ≈ 9000 KB/s，4 流 ≈ 36000 KB/s
```

- 单流就不低、节点仍低 → 问题在节点/跨境那一段；
- 单流很低、四流高 → 每条流的窗口/拥塞控制仍是瓶颈（继续优化传输层）。

---

## 32. 0.2.37 定论：速度问题解决了，以后按这张表判断

真机复测（2026-11-10 傍晚，0.2.37）：固定韩国节点 **下行 ≈ 80 Mbps**（此前同节点只有几兆），
赛风出口的速度同步提升。结论：**这轮踩的不是节点、不是测速算法，而是「用户态 TCP 的窗口」**。

### 32.1 四个决定性改动（按贡献排序）

| 序 | 改动 | 为什么是它 |
|---|---|---|
| ① | **关掉 gVisor 接收缓冲自适应，改固定大窗口（4/8 MiB）** | `ModerateRecvBuf` 是正反馈（本轮拷得少就不涨窗口），高 RTT 长连接被钉在几十 KB；固定窗口在握手时协商缩放，BDP 一次给足 |
| ② | netstack `WriteNotify` **一次排空队列** + 待发队列 64→256 | 上游 wireguard-go 一次通知只取一个包，高 pps 下通知开销把下行摊薄 |
| ③ | `ReadPacket` **复用 64 KB scratch**，不再每包 `make(64KB)` | 1 万包/秒 = 每秒 640 MB 垃圾，GC 直接压吞吐 |
| ④ | tun 地址替换（192.0.2.111 ↔ 节点地址）+ 四组候选地址 | 先让「连得上」成立：系统会拒绝 10.211.x.x，v6 地址还会被残留接口占用 |

### 32.2 判定「慢在哪一层」的顺序（照这个顺序看日志）

```
1) [diag] WARP 上游 1 流 ≈ A，4 流 ≈ B
      A、B 都很低（几百 KB/s）        → 上游/运营商限速，换节点没用
      A 低、B 高                      → 单流窗口/拥塞控制问题（本轮的 ①）
2) [probe] 节点测速（4 流）
      和 B 同量级                     → 正常，节点能跑满
      只有几百 KB/s                   → 节点上传 or 跨境路径
3) [vpn] 出口实测速度（连上后 512 KB × 4 短测）
      明显低于 2)                     → 多半是「TCP 套 TCP」+ 短测只覆盖启动段
```

> 第 3 条要特别注意：`出口实测速度` 是**512 KB × 4 的短测**，包含 TCP 慢启动，
> 天生偏低（实测同节点短测 854 KB/s，speedtest 稳定值 80 Mbps）。**不要拿它当最终速度**，
> 只当「有没有数据在流」的检查。

### 32.3 与桌面版仍存的差距（下一轮方向）

| 层 | 桌面（mihomo 内核） | 手机（本项目） | 差距原因 |
|---|---|---|---|
| 应用侧 tun | wintun（内核设备）+ 批量读写 | 系统 tun（内核）+ 每包一次 syscall | 手机 tun 无 VNET_HDR 批量接口，影响有限 |
| 外层传输 | gVisor + 批处理/GSO（QUIC 段还有 BBR） | gVisor + 单包通知 | 批处理/GSO 是下一步 |
| 拥塞控制 | QUIC 侧可开 BBR | 只有 CUBIC/RENO（gVisor 无 BBR） | 高丢包长链路上 BBR 优势明显 |

### 32.4 改网络栈前的检查清单（防重复踩坑）

1. 先量上游（`[diag]` 两档），再改任何参数；
2. 改缓冲前确认「自适应开关」的真实状态 —— gVisor 里 `Disabled` 时 `Max` 完全不生效；
3. 任何「一次只处理一个包」的循环都要问：突发时谁来吸收？（信道缓冲 + 排空循环）
4. 高频路径禁止按包分配大块内存，改成 scratch + 按实际长度拷；
5. 短测 ≠ 稳态：报告用户速度前，先确认采样窗口已经越过慢启动。

---

## 33. 0.2.38：masque 系列反复 `establish 异常: Cannot set address`

用户日志（2026-11-11 00:02，从 0.2.8 直接升到 0.2.36）形态非常整齐：

```
[vpn] 本次连接：协议=masque …
[dns] 防泄漏：下发 1.1.1.1（来源：用户设置，1 条主机路由强制走隧道），已剔除国内解析器 223.5.5.5
[vpn] establish 异常: Cannot set address
[vpn] 系统 VPN 建立失败（未授权或被系统拒绝），已中止连接
```

规律：

| 协议 | 结果 |
|---|---|
| masque / masque-h2 / masque-x2 | **全部** `Cannot set address` |
| wg / awg | 正常（`tun fd = 148 / 130 / 154`） |
| wwarp | `外层隧道没有可用端点`（另一个问题，见下） |
| 0.2.8 时代的 masque | 能连（`tun fd = 150`、`已建立 CONNECT-IP`） |

**根因不是协议，是地址。** 同一个 `establishTun` 里，v4 固定 `172.16.0.2/32`、
v6 固定 `fd00:1:.../128`；只要上一个 tun 接口还没被系统回收，新接口再配同一组
地址就会被 `Vpn.jniSetAddresses` 拒掉。触发场景在日志里都能对上：

- **协议热切换**：`[vpn] 协议热切换 → masque` → `connected -> stopping` → 立刻
  `establish`，旧接口还在关闭路上；
- **进程被杀后重启**：0.2.8 最后状态是 masque「已连接」，升级到 0.2.36 重启后
  第一次 establish 就撞上残留接口；
- v6 地址每次都一样，所以它是最容易撞的那一个。

0.2.37 只在 **OpenVPN 出口**（`establishOpenVpnTun`）加了四组候选地址，
WARP / MASQUE / Psiphon 共用的 `establishTun` 那条路径**漏了**。

**修法（0.2.38）**：`establishTun` 也按候选梯子建，失败换下一组：

| 序 | 地址 | 带 v6 | 用途 |
|---|---|---|---|
| 1 | 172.16.0.2/32 | 是 | 正常情况（v6 也抓，防泄漏） |
| 2 | 172.16.0.2/32 | 否 | 排除「v6 地址被残留接口占着」 |
| 3 | 172.16.0.2/32 | 否 | 先等 400ms 让系统回收旧接口，再试一次 |

> **v4 地址不能换**：引擎 netstack 的设备地址固定是 `172.16.0.2`，tun 上换成别的
> 之后，回程包在内核里没有归属，表现是「连上了、什么都打不开」。
> 与 OpenVPN 出口不同 —— 那条路有包泵做地址替换，所以能随便换。

日志判据：

```
[vpn] establish 失败（1/3 默认地址 + v6）：IllegalArgumentException: Cannot set address，换下一组再试
[vpn] 系统 VPN 已启用（tun fd=203, MTU=1280，第 2 组：不带 v6）
```

顺带记录两个**尚未修**的现象（同一份日志）：

1. `wwarp` 协议报 `外层隧道没有可用端点` —— 它需要一条外层 WARP，而当时端点池
   只剩 5 个候选（失败记忆把大部分端点标记掉了），随后 `复用已登记的外层设备`
   也没救回来；
2. 后期 `候选端点 5 个`（早期 28/29 个）—— 端点失败记忆的有效期偏长，网络恢复
   后需要等它过期；点「刷新节点」或重启 App 可立刻重置。

---

## 34. 0.2.39：我们有没有「误杀慢节点」？（有，但不是字节门槛）

用户问的是电脑版那个坑：**4 秒窗口内收满 64 KB 才算成功（=16 KB/s 下限）**，
`us-142.254.51.93` 收了 46480 字节就被判失败，其实能用。

### 34.1 我们没有字节门槛

`engine/warp/speedprobe.go` 的判定只有四条，**全都不是速度门槛**：

| 判定 | 含义 |
|---|---|
| `total == 0`（等首字节超时后） | 一个字节都没收到 |
| `len(rates) < 2` | 采样区间不足（窗口被提前截断） |
| `median(rates) <= 0` | 预热后没有任何新数据 |
| 其余 | **按实测速率报数**，哪怕只有几 KB/s |

`speedProbeBytes = 64 MiB` 只是「每条流申请下载多少」，不是成功门槛；
采样是 250ms 一档、丢掉前两档后取中位数。所以桌面那种「收了 46 KB 判失败」
在我们这里会显示 `≈11 KB/s`，不会标红。

### 34.2 但有一处**时间型**误杀（已修）

4 条流**各自**都要在 5 秒内完成「穿透节点建 TCP + TLS」：

```go
dctx, dcancel := context.WithTimeout(runCtx, connectTO)  // 默认 5s
```

慢节点（尤其 TCP-over-userspace 的出口）经常只来得及立起 1–2 条流，另外两三条
直接 `context deadline exceeded`；只要总量还是 0，整节点就被标成「测速失败」。
真机日志（2026-11-10）里的原话：

```
jp-219.100.37.62-443 握手成功 1381ms · 速度未测（没有收到数据（连接: context deadline exceeded））
kr-... 握手成功 · 速度未测（没有收到数据（TLS: context deadline exceeded））
```

握手只花 1.4 秒，说明节点是活的 —— 这就是误杀。

**修法（0.2.39）**：4 流失败后加一次**单流兜底**：

| 轮次 | 流数 | 建连超时 | 预热/采样 | 预算 |
|---|---|---|---|---|
| 第一次 | 4 | 5s | 800ms / 2s | 12s |
| 兜底 | **1** | **8s** | 1s / 2s | 15s |

单流对慢节点的建连压力小得多；只要兜底能拿到数据，就按实测速率报数
（单流数值偏低，但它只用于「能不能用」的判断，不改变 4 流的主口径）。
硬超时上限同步从 `budget+12s` 调到 `budget+16s`，避免兜底跑到一半被关。

### 34.3 仍然存在的边界（记录在案，不算误杀）

| 场景 | 表现 | 说明 |
|---|---|---|
| 握手 > 10s | `OpenVPN 握手失败: context deadline exceeded` | 控制通道都建不起来，判失败合理 |
| 首字节 > 建连超时+2s | `首字节超时（等待 8s+2s）` | 文案已改成带具体秒数，不再写「1 秒」 |
| 单流兜底也只有几 KB/s | 正常报 `≈N KB/s`，排序靠后 | 可用但慢，不标红 |
| 节点只转发特定端口 | 测速端点不通、浏览正常 | 测速端点固定 `speed.cloudflare.com`，属于口径限制 |

> 一句话：**判失败只看「有没有数据」，不看「数据够不够多」**。速度只影响排序，
> 不影响可用性判定 —— 这是 0.2.30 起就定下的口径，0.2.39 补上了「慢节点也要
> 有机会把第一个字节吐出来」这条时限。

---

## 35. 0.2.40：wwarp / masque-x2 连不上，是不是账号问题？不是

2026-11-11 20:02 日志里两个「连不上」+ 一个「变慢」，三件事互不相干。

### 35.1 wwarp：外层通了，内层选点全灭 —— 却被当成账号失败删了账号

```
[tunnel] 外层 wg 端点 8.6.112.61:2408 已上线
[tunnel] 外层已就绪（8.6.112.61:2408），在内层 wg 上选点…
[tunnel] 候选端点 28 个 × 端口 [...]（wg），预算 1m0s
[tunnel] 连续 2 次连接失败，已重置本地 WARP 账号      ← 冤枉
[engine] 连接失败: 在 1m0s 内没有找到可用端点（试了 20 次）
```

外层已经上线、账号明明可用，只是**内层**（套在外层隧道里的第二条 wg）20 个端点
一个没握上 —— 这是 UDP-in-UDP 的路径问题，跟账号无关。但 0.2.34 里那条
「只有基础 WARP 自身失败才怀疑账号」的过滤器，只排除了建 tun / OpenVPN / Psiphon，
**没排除「内层选点失败」和「用户主动取消」**，于是 streak 到 2 就把 `account.json`
删了。用户看到的就是「怎么又要注册账号」。

**修法（0.2.40）**：`accountRelated` 再排除两类：

- 错误里含「可用端点」（wwarp / masque-x2 内层选点失败）；
- `errors.Is(err, context.Canceled)`（自己点的断开）。

### 35.2 masque-x2：外层成功，内层「连上但数据面不通」

```
MASQUEX2：先拨外层 MASQUE(HTTP/3)…
162.159.198.1:500 已建立 CONNECT-IP，出口 104.28.245.200 (CN, colo=LAX)   ← 外层 OK
外层 MASQUE 已就绪，在内层 MASQUE 上选点…
162.159.198.1:443 已建立 CONNECT-IP → 数据面不通
162.159.198.2:1701 → 数据面不通
162.159.198.1:4500 → 数据面不通
162.159.198.2:8443 → 数据面不通
```

外层 CONNECT-IP 建得起来、出口也验证通过，说明**账号、凭据、ECDSA 登记全都正常**。
内层 4 个端点全是「CONNECT-IP 建立成功 → 数据面验证超时」，这是嵌套数据面的问题：
内层跑在系统 VPN 上（`MASQUE 数据面 = 系统 VPN`），它的验证请求要经过 tun →
包泵 → 内层加密 → 外层 netstack。这条链现在有一环没接上。

**本轮未修**，只记录。临时办法：用 `masque`（单层）而不是 `masque-x2`。

### 35.3 masque H3 变慢：落地 LAX，不是代码退化

```
出口 104.28.245.200 (CN, colo=LAX)
```

出口 IP 一直是同一个（CF 共享 NAT），**决定速度的是落在哪个边缘**。这次中国网络到
`162.159.198.x` 被路由去了洛杉矶，跨太平洋跑几十兆属于正常；之前跑几百兆时
落的是 HKG/NRT 这类近处边缘。客户端改不了 colo 的路由选择。

**0.2.40 加了一行提示**，避免用户对着「以前能跑几百兆」反复重试：

```
提示：本次落地 LAX（跨太平洋），下行通常只有几十兆；想跑满可以换 AWG/WG，
或断开重连换一个边缘
```

判据：**看日志里的 `colo=`**。`colo=LAX/SJC/SEA` → 慢是物理距离；`colo=HKG/NRT/SIN`
还慢，才是真问题（那时再看 `[diag] WARP 上游 1/4 流`）。

---

## 36. 0.2.41：订阅出口（内嵌 mihomo）骨架

目标：新增第三种出口「订阅出口」，与 OpenVPN / 赛风同级，**叠加在 WARP 之上**：

```
应用 → 系统 tun(fd) → mihomo(tun 入站) → 订阅节点(VLESS/Trojan/HY2…)
                                          └─ dialer-proxy: warp-bridge（本地 SOCKS5）
                                               └─ 本引擎的 WARP netstack → 节点
```

### 36.1 为什么是「WARP → 订阅」，不是「订阅 → WARP」

`dialer-proxy` 的语义是「**这个 outbound 自己的连接**先经过指定代理」。挂在订阅节点上，
就是「订阅节点经 WARP 拨号」= WARP 前置、订阅节点做最后一跳，出口 IP 是节点所在国。
反过来（订阅做前置、WARP 做出口）不成立：WARP 是 L3 隧道，没有可供前置拨号的服务器地址，
而且出口仍是 `104.28.x`（国家不变）。

与电脑版 `type: openvpn` + `dialer-proxy: WARP` 完全同构，只是把 OpenVPN 换成订阅协议。

### 36.2 关键实现：不注册自定义 outbound

mihomo 的 `adapter.ParseProxy` 是固定 switch，没有对外注册扩展点。所以**不写新 outbound**，
而是用一个 `127.0.0.1` 的 socks5 桥：

```yaml
proxies:
  - {name: warp-bridge, type: socks5, server: 127.0.0.1, port: <引擎内部 SOCKS>}
  - {name: jp-1, type: vless, ..., dialer-proxy: warp-bridge}
```

这个桥就是引擎已有的「socksPath → WARP netstack」（Psiphon 出口用的同一套），
`Session.StartInternalSocks` 起监听，`Session.HTTPGet` 负责经 WARP 拉订阅（GitHub raw
国内直连常被墙）。

### 36.3 三个必须写对的参数

| 参数 | 值 | 不写会怎样 |
|---|---|---|
| `tun.file-descriptor` | VpnService 建好的 fd | 内核自己建网卡 → Android 上没有权限，直接失败 |
| `tun.auto-route` / `auto-detect-interface` | `false` | 内核去改系统路由，和 VpnService 的路由表打架 |
| `interface-name` | 物理网卡（wlan0/rmnet_data0） | 内核的 DNS/直连被自己的 VPN 抓回去 → 死循环 |

### 36.3b 真机踩到：`interface-name` 取到了 `tun0`

第一次连接日志是 `物理网卡 = wlan0`（正常），第二次变成 **`tun0`** —— 因为
`ConnectivityManager.activeNetwork` 在 VPN 建起来之后就是**我们自己的 tun**。
把它当 `interface-name` 交给 mihomo，内核所有出口 socket 会写回自己的 tun：
表现正是用户报的「状态栏有 VPN 图标、首页显示未连接、所有网站打不开」。

修法：遍历 `allNetworks`，**排除 `TRANSPORT_VPN`**，优先 Wi-Fi、其次蜂窝。

同一轮还修了「点了按钮没反应」：订阅出口不走 `Engine.connect`，会话状态一直停在
idle，首页因此永远显示「未连接」。新增 `MarkSubExitConnected/Stopped`，
在启动成功/关闭时显式转 `connecting → connected` 与 `stopping → idle`。

### 36.4 体积

mihomo 全家桶（含 sing-tun、sing、quic、bbolt）让 `libgojni.so` 从 20 MB 涨到 71 MB。
处理：**只打 arm64 + `-ldflags=-w -s`**，APK 从 170 MB 降到 **87.6 MB**（原来 69 MB）。
代价是不再支持 armeabi-v7a（2026 年的设备基本是 arm64）。

### 36.5 本轮做到哪、没做到哪

| 项 | 状态 |
|---|---|
| 内嵌 mihomo、按国家分片拉订阅（内置 by-country + 自定义地址） | ✅ |
| tun fd 接管、WARP 前置（socks5 桥）、防环路 | ✅ |
| 设置页：开关 + 国家下拉 + 自定义订阅输入 | ✅ |
| **测速选最快**（同国多个节点里挑最快的） | ⬜ 下一轮（当前取订阅里的第一个） |
| **失效自动切换**（同国顺延 / 整国回退 WARP） | ⬜ 下一轮 |

> 判据：选「日本」连上后，`https://chatgpt.com/cdn-cgi/trace` 的 `loc=JP`。
> 注意公开订阅节点大量被 AI 风控拉黑，`loc` 对了也可能提示 unusual activity。

---

## 37. 0.2.59：连接失败后 VPN 图标不消失、测延迟测不了、订阅出口出口信息永远「获取中」

真机日志 `xhwarp-log-20261114-020308.txt` 三个问题其实是三处「异步结果没人收」：

### 37.1 取消分支漏收尾（图标残留 + fdsan）

```
[session] connecting -> stopping → idle      ← 用户点了断开
[vpn] 连接已取消                             ← connectLoop 只打印就 return
[vpn] 系统 VPN 已启用（tun fd=225, MTU=1500） ← Go 回调随后照样 establish
```

Psiphon/OpenVPN 是**两段式**：上游就绪后才由 `TunProvider` 回调建系统 VPN。回调跑在 Go 的
连接 goroutine 上，`psi.Start` 是进程级单例、不认 Kotlin 的 Job 取消。旧代码取消时既不关
tun、也不停前台服务，且反复 establish 会让 fd 号复用，正是 tombstone 里
`fdsan: failed to exchange ownership of file descriptor: fd 214 ...`（SIGABRT）的温床。

修法：**连接代数**（`connectGeneration`）+ `allowTunEstablish` 守卫 + 取消/失败统一走
`cleanupCancelled()`（关 tun、`setVPNState(false)`、停前台服务、`stopSelf`）。断开、热切换、
看门狗重连都先 `invalidateConnect()` 让旧轮失效；收尾只在「代数仍匹配」时执行，避免旧协程
把刚重连的新 tun 一起关掉。

### 37.2 状态机竞态喂出野采样器（重连风暴）

`Engine.Connect` 以前在 goroutine 开头采一次 `cancelled := ctx.Err() != nil`，取消晚于采样就
漏判：`Disconnect` 已把状态收成 idle，这里却照样 `setExit` + `startStats` + 打印「已连接」，
状态转换只记一行日志不 return。于是日志里出现
`状态 idle 不能转到 connected` 与 `已连接，出口 … (SG)` 相邻，还留下一个没人 stop 的采样器，
持续 `markNeedsRecover()`。看门狗又不检查 state/connectJob，每 5 秒叠一轮新连接
（`[subout]` 和 `[tunnel] Psiphon` 同时跑）。

修法：实时查 ctx 与 `snapshot().State`，转换失败整条作废（`clearExit` + `Close`，绝不
`startStats`）；采样器连续 3 轮发现不在 connected 自行退出；`Disconnect` 清 `needRecover`；
看门狗只在「已连接且没有连接协程在跑」时重连，且先取消旧协程、关 tun，20 秒防抖。

### 37.3 测延迟与刷新节点

- UI 的 `probing/refreshing` 只在**正常结尾**复位，抛异常后按钮永久停在「测试中…」；
  布尔快照也挡不住重组后的旧 lambda → 同一个 38 节点测速被连开 3 次。
  现在存 Job 句柄 + `try/finally` + 连接中禁止触发。
- 引擎侧 `tryLongTask()` 同一时刻只放行一个长任务（这些任务都会临时把 warp 包的全局
  `tunFD` 清 0 再恢复，并发时互相写回过期值）。
- 测速上游**此前只试 awg**，失败就整批报「WARP 上游建立失败」，而同一时刻刷新节点能靠
  `awg → wg → masque → masque-h2` 回退成功。现在测速复用同一套回退，验证超时 8s → 10s。

### 37.4 订阅出口的出口信息

订阅出口不经过 `Engine.Connect`，`MarkSubExitConnected` 以前 `setExit("sub", …, "", country)`
—— `ExitIP` 是空串、`Country` 只是设置里选的国家码。首页 `IpPill` 空 IP 就显示「获取中…」，
而每秒轮询只重读快照、不会发任何请求，于是**永远**转圈；上一轮的 `egress` 也残留在首页。

现在连上后经内核 mixed-port 并发查 `cdn-cgi/trace`（IP/loc/colo）、`ip-api`（ISP/AS/hosting/
proxy → 机房・家宽・商网・共享代理）、`ipinfo.io`（兜底），异步写回 `Snapshot` 的
`exitIP/country/exitOrg/exitType/exitColo/exitInfoState`；失败重试 3 次后明确显示
「获取失败 · 点此重试」（`RefreshSubExitInfo`），不再拿 WARP 上游的 `104.28.245.200 (CN)`
冒充出口。查询用代数绑定会话，断开/重连后旧结果不会写回新会话。

> 判据：连订阅出口后日志出现 `[subout] 出口信息：<IP> (<CC>) · <运营商> · <线路类型>`；
> 取消赛风连接后日志必出现 `[vpn] 已关闭系统 VPN（取消/失败不留残留）`，状态栏钥匙消失；
> 测延迟日志出现 `测速上游换 <proto> 再试一次…` 而不是整批 `WARP 上游（awg）建立失败`。

---

## 38. 0.2.60：「卡死了」＝没有上限、没有进度、不能中止的等待

0.2.59 修的是「失败之后不留残留」，但用户点完按钮之后的**等待过程**仍然可能几分钟
没有任何反馈，看起来和界面死掉一模一样。三处硬等待：

1. `awaitConnectOutcome` 等结果的上限是 **6 分钟**，超时后还只写一行
   「交给看门狗继续观察」——引擎若卡在 Psiphon 单例 / 上游验证，界面就一直停在
   「连接中」，tun 也可能已经建好却没人关。改成 100 秒硬超时 → `e.disconnect()`
   （放 IO 线程，`backend.Close()` 可能要等包泵退出）→ 返回 `timeout` 让 connectLoop
   走 `teardownAfterFailure`；每 10 秒补一行进度日志。订阅出口启动同样加进度，
   Go 侧 130s/120s 上限收到 100s/90s。
2. `TestOpenVPNNodes` 的 ctx 是 **10 分钟**且没有任何取消入口；更糟的是派发循环里
   `sem <- struct{}{}`（8 个 worker 的信号量）**不响应 ctx**：即使超时/被取消，调用也
   卡在 semaphore 上永远不返回，UI 的「测试中…」就再也不会变。现在派发前检查
   `ctx.Err()`、`sem <-` 改成 `select` 带 `ctx.Done()`，停止时把已测结果原样返回。
3. `tryLongTask()` 只防并发，没提供「停止」。新增 `Engine.CancelLongTask()`（导出给
   Kotlin），把当前长任务的 `context.CancelFunc` 注册在 Engine 上；设置页按钮在
   运行中变成「停止测试 / 停止刷新」，点一下同时取消 Go ctx 与 Kotlin Job，
   `try/finally` 负责复位按钮。连接中禁止触发时补 Toast，不再只写日志。

> 判据：连接超过 10 秒能看到 `[vpn] 连接中…已等待 Ns`；到预算上限才出现
> `强制收尾（不再挂着系统 VPN 继续等）`；点「停止」后日志出现
> `测速已停止：完成 N/M 个，X 个能握手（已测结果保留）`，按钮立刻变回可点。

### 38.1 0.2.61 修正：掐预算 ≠ 防卡死

0.2.60 把「不卡死」理解成「缩短等待」，于是测速固定 4 分钟、连接 100 秒、
订阅出口 100 秒。真机上表现变成**「为什么停止，还有很多没完成」**：
赛风两轮上游各 60s 就吃光 100 秒；全量 97 节点按 8 并发 × 22s 至少要 4.5 分钟，
4 分钟必然测到一半被 `break dispatch` 掐掉；上游回退还要再吃掉 120 秒。

正确口径：**给足以跑完的预算 + 每 10 秒阶段日志 + 随时可取消**。修法：

- 测速预算按节点数算 `120s 上游 + N×22s/8 + 2min`，clamp 到 5–15 分钟
  （97 个约 8.5 分钟）；上游回退总预算封顶 120s，`masque` 仍有机会试到。
- 连接等待 180s、订阅出口 150/140s，都保留进度日志与断开取消。
- 主按钮运行中保持禁用「测试中…」，「停止」拆成独立小按钮：0.2.60 把主按钮
  变成「停止测试」，用户想再看一眼进度点第二下就把整轮测速取消了。
- 日志区分「已测 N/M」「能握手 X」「未测 K」；`NodeProbeStore.rememberAll` 是
  merge，提前停止不会抹掉未测节点的旧记录。

> 记住一条：**用户说「卡死」时要给反馈和中止手段，不要偷偷缩短任务预算**；
> 否则下一句反馈就是「为什么停止，还有很多没完成」。

### 38.2 0.2.62：订阅出口的数据面从来没有被采样

`MarkSubExitConnected` 只把状态写成 connected，**没有调用 `startStats()`** ——
因为那条路径不经过 `Engine.Connect`（数据面交给 mihomo），而 `startStats()` 全仓
只有 Connect 成功分支在调。后果：

- 首页上下行速率、累计流量、延迟在订阅出口下恒为 0；
- `needRecover` 永远不置位 → 节点死了不会自动重连，用户只能手动断开重连；
- `dataCounters()` 走 `warpBackend.Counters()` → `Session.Counters()`，而订阅出口的
  tun 是 **mihomo 直接读写的**，引擎 Session 根本没接管那个 fd，计数必然是 0。

修法：
1. `MarkSubExitConnected` 里 `stopStats()`（清掉上一轮残留的野采样器）再
   `startStats()`；`MarkSubExitStopped` 里 `stopStats()`。
2. `dataCounters()` 在订阅出口下改问 `GET http://127.0.0.1:<api>/connections` 的
   `uploadTotal` / `downloadTotal`（800ms 超时，拿不到就退回原计数器）。
3. 延迟继续用 `ProbeLatency(1.1.1.1:443)`：它走宿主栈 → 系统 tun → mihomo → 节点，
   是用户实际链路；`throughVPN` 只在 `tunFD>0` 时探测，订阅出口已回填 fd。

同轮补掉 fdsan 的最后一处并发：`tunPfd` / `tunFd` 由 Go 回调线程与主线程同时读写，
`closeTun()` 和两处建 tun 赋值现在共用 `tunLock`，取走 pfd 是原子的（否则同一 PFD
被 close 两次 → `failed to exchange ownership of file descriptor` → SIGABRT）。

> 判据：订阅出口连上后首页上下行会随真实流量变化、`ping` 有数值；拔掉节点流量后
> 约 40 秒出现 `[engine] 隧道连续 5 次探测失败且无数据流动` 与 `[vpn] 出口长时间无数据，
> 自动重连`。日志里 `[subout] 出口信息：...` 与这些统计互不干扰。

### 38.3 赛风「连接失败」的真相：预算被上游吃光

日志 `Psiphon 在 4.448861334s 内没有建立隧道` 不是「连不上」，是「没给够时间」：

- `psiphonTotalBudget = 90s`；
- 第一次尝试先花几十秒建 WARP 上游（扫端点 + 验证出口），Psiphon 启动后又要先
  下载远程服务器列表（真机 2026-11-14：8.9s）再逐协议试拨；
- 第二轮 attempt 的 `remaining` 只剩 4.4s，`readyTimeout` 被压成 4.4s → 必然失败；
- 紧接着同一进程里再点一次（远程列表已缓存），10 秒内就连上了 —— 同一条网络。

修法：总预算 90s → 150s；单轮 `readyTimeout` clamp 到 **25–60s**（下限保证能下完
列表，上限避免单轮静默等两分半）。客户端 180s 的连接等待仍是总闸门。

> 判据：失败日志里不再出现个位数秒的「N 秒内没有建立隧道」；正常连接 20–60s 内
> 出现 `Psiphon 隧道已建立（1 条）`。

### 38.4 0.2.63：全局 tunFD 的最后一条竞态

`warp` 包的 `tunFD` / `tunMTU` 是包级全局，四个入口都会「保存 → 置 0 → Dial → 恢复」：
`OpenUnderlay`（OpenVPN 测速/订阅出口）、`dialPsiphonUnderlay`、`OpenPsiphonUnderlay`
（地区测速/地区列表）、`dialFetchUnderlay`（刷新节点）。

并发时恢复的是**过期值**：A 保存 225 → B 保存 0 → B 先恢复 0 → A 再恢复 225，
把新一轮已经建好的 fd 覆盖成上一轮的（或 0）。后果不是崩溃，而是新 netstack
被接进一条已关闭的隧道：端点「握手成功、验证出口超时」，日志里成片
`数据面不通（隧道内请求超时）`。

修法：`warp/underlay_gate.go` 的 `enterUnderlay(ctx)`（容量 1 的 channel，等待方可按
ctx 取消），四个入口各自获取/释放。它们只调 `Dial`、互不调用，所以不会嵌套死锁；
`OpenUnderlayWithFallback` 是逐个调 `OpenUnderlay`，每次独立获取。

同轮还补了两处一致性：
- 普通连接（WARP/Psiphon/OpenVPN）成功后也跑一遍出口附加信息查询（直连，`proxyPort=0`），
  首页才能显示「机房/商网 · 运营商」；只补 org/type/colo，不改隧道自己测出的 IP。
- `prepareAccounts` 协程单独持有：连点两次连接时第二次会取消第一次，不再并发注册账号
  或抢同一个 tun；`startConnect` 开头还会 `cancelLongTask()` 停掉正在跑的测速/刷新。

> 判据：并发点「刷新节点」+ 连接时，日志不再出现成片的「握手成功…数据面不通」；
> 任何出口连上后首页出口 IP 下方都有「机房/家宽/商网 · 运营商」一行（查询失败则不显示，
> 不影响连接）。

---

## 39. 0.2.64：「赛风/OpenVPN 建好了却报失败」「订阅出口两轮 mihomo」「刷新变慢」的真相

日志 `xhwarp-log-20261114-140302.txt` 把四个问题连成了一条线，**与 mihomo 没有关系**。

### 39.1 关旧 tun 时把会话状态打回 idle（赛风/OpenVPN 失败的根因）

```
[vpn] 系统 VPN 已启用（tun fd=223）        ← Psiphon 回调刚建好 tun
[session] connecting -> stopping / stopping -> idle   ← closeTun() 里的 markSubExitStopped()
[engine] 连接结果到达时会话已结束，丢弃结果并回收隧道
```

`closeTun()` 在**每次换 tun** 时都会调 `MarkSubExitStopped()`，而它无条件把
connecting 打回 idle。0.2.59 加的状态守卫（「结果到达时会话必须还是 connecting」）
于是把这次连接判死。OpenVPN 那条完全同构：

```
第 1 次 establish 失败 → connecting -> stopping -> idle
第 2 次 establish 成功（fd 201）→ [vpn] 连接已取消 → 关 VPN
```

**这是老 bug**：0.2.58 也有 `connecting -> stopping -> idle`，只是当时没有守卫，
`setExit()` 照样把状态写成「已连接」——用户看到的是假成功。0.2.59 的守卫把它暴露成
失败，看起来就像「引入 mihomo 后坏了」。

修法：`MarkSubExitStopped` 只在 `snap.Proto == "sub"` 时收敛状态（订阅出口自己在
`MarkSubExitConnecting` 里显式把 Proto 标成 sub）；其他出口换 tun 只是换 fd，不动会话。

### 39.2 订阅出口起了两个 mihomo

```
[mihomo] [TUN] Tun adapter listening at: xehn-sub(fd=217)...
[mihomo] [TUN] Tun adapter listening at: tun0(fd=211)...      ← 第二个实例
[subout] 连接中…已等待 40s / 50s / 60s（两条进度线交错）
...DoH 全部 context deadline exceeded...
[subout] 订阅出口失败：节点已加载但无法出网（DNS 或 TCP 不通）
```

`startSubExit` 是 gomobile 的阻塞调用，Kotlin 取消协程停不下来；两轮各起一个内核、
各自接管一个 fd（217 是订阅出口的 tun，211 是随后普通连接重建的 tun），互相把
DNS/出网验证打空。

修法：
1. Engine 保存 `StartSubExit` 的 `cancel`，`StopSubExit` 先 `cancel()`（取消的是
   `upCtx`，拉订阅/建上游都会响应），再停内核。
2. Kotlin 新增 `subExitJob`：新一轮先 `e.stopSubExit()` 取消旧 ctx，再在新协程里
   `prevSubExit.join()`，然后才 `startSubExit` —— 同一时刻只有一个阻塞调用。

### 39.3 刷新节点从十几秒变一分多钟

`fetchMetaVia` / `ipStack.fetchReason` 的验证顺序是 `/meta`（要 DNS）→ `/trace` →
IP 字面量，三档共用一个 `reqCtx`。节点不放行 DNS 时，前两档把 8-10s 吃光，IP 字面量
永远没机会跑，于是每个端点都记成「数据面不通」，awg 的 30s 只够试 2-3 个端点，
只能一路回退到 masque（注册 + 15s），总耗时 60s+。

修法：**先试 `https://1.1.1.1/cdn-cgi/trace`（不需要 DNS）**，1-2s 出结论；每档独立
超时、总时长受控；验证超时 8/10s → 6s。数据面真通的端点基本 1 秒内通过，刷新回到
十几秒；真不通的也能更快换端点。

### 39.4 失败后 VPN 图标不消失

根因是 39.2 的并发把进程拖死（日志在「订阅出口失败」后直接结束，没有 `Mihomo
shutting down` / `stopSelf`），以及部分失败路径只打日志不关 tun。现在：
- 订阅出口失败分支 `stopSubExit → markSubExitStopped → closeTun → setVPNState(false)
  → stopForeground → stopSelf` 一路 runCatching；
- 看门狗每 5 秒兜底：`state ∈ {idle,error}` 但 `tunPfd != null` → 强制关 tun + 停前台服务。

> 判据：赛风连上时日志顺序必须是 `系统 VPN 已启用` → `Psiphon 隧道已建立` →
> `[engine] 已连接`，中间不出现 `connecting -> stopping`；OpenVPN establish 之后
> 不再出现 `连接已取消`；订阅出口只会有一个 `[mihomo] [TUN] Tun adapter listening`；
> 任何失败/断开后 5 秒内必有 `已关闭系统 VPN` 或兜底的 `会话已结束但系统 VPN 仍开启`。

---

## 40. 0.2.65：订阅出口的「假连接」、假延迟、断开闪退、前置 WARP 慢

日志 `xhwarp-log-20261114-144143.txt` 四个问题，三次「验证方式不对」：

### 40.1 出网验证只测 TCP → 死节点也算「通过」

旧代码：

```go
c, derr := net.DialTimeout("tcp", "www.gstatic.com:80", 4*time.Second)
if derr == nil { ok = true }
```

mihomo 在 **本地**（198.18.0.1 → 订阅节点）就把 TCP 三次握手接掉了，节点是否转发
完全没被验证。真机日志里 `出网验证通过（DNS + TCP）` 之后，所有 `[TCP] ... -->
ipinfo.io:443 match Match using 订阅出口[shadowsocks-1870576255]` 全是 EOF / 502 ——
节点接受连接但不转发。用户看到的就是「连上了、有 IP、网页全打不开」。

修法：必须拿到**真实 HTTP 响应**（`http://www.gstatic.com/generate_204` 的 204/200，
并读一小段 body）；失败自动 `SwitchGroup` 到组内下一个节点，最多 3 个。

### 40.2 订阅出口的延迟是回环 RTT（1/2ms）

`warp.ProbeLatency(1.1.1.1:443)` 在订阅出口下走系统 tun → mihomo，**TCP 在本地
就被接受**，测出来是 1-2ms 的假值。改用 mihomo 的
`/proxies/订阅出口/delay?url=generate_204`（真正经节点发请求），5 秒节流；
拿不到就不写延迟，而不是显示一个假数字。

### 40.3 点断开闪退

`closeTun()` 在主线程同步调 `e.stopSubExit()` → mihomo `executor.Shutdown()`，
它会等上百个节点的连接收尾。真机日志停在 `Mihomo shutting down` 之后就没有下文，
进程被系统判 ANR/杀掉。修法：

- `closeTun(sync=false)`（断开/失败/取消）：把「停内核 → 关 fd」丢到进程级
  `cleanupScope`（IO，不随 onDestroy 取消），主线程立刻继续收尾；
- `closeTun(sync=true)`（建新 tun 前）：必须等旧 fd 真正关掉，否则旧接口占着
  `192.0.2.111` 会让新的 establish 报 `Cannot set address`。

### 40.4 前置 WARP 失败、刷新节点慢

`fetchReason` / `fetchMetaVia` 以前先走 `/meta`（要 DNS），DNS 被节点拦时每个死端点
要等满 8-10s；awg 的 30s 预算只够试 3 个端点，失败后一路回退 wg（15s）→ masque
（注册 + 15s），总耗时 60s+，日志里就是「一直在更换前置 WARP」。

修法：出口验证**只做 IP 字面量**（`traceIPURLs`，1.1.1.1 / 1.0.0.1），
两档共 2.5 秒、失败立即换端点。数据面真通的端点 1-2 秒就返回；不通的 2.5 秒就淘汰。
30s 能试 6-10 个端点，前置成功率与总耗时同时改善。节点握手超时也从 10s 降到 7s。

> 判据：订阅出口连上后能真正打开网页（不是只有 IP）；首页延迟不再是 1/2ms；
> 点断开后进程还在（日志有第二次 `[app] 正常退出` 或至少没有 ANR）；
> 刷新节点日志里每个端点最多 2-3 行（握手成功 → 数据面不通/出口 IP），不再出现
> 连续 8-10 秒的「验证出口…」。

---

## 41. 0.2.66：订阅出口「只连缓存里已测好的节点」

用户要求：节点都是测好的、有缓存，点击就直接连，每次连接只从缓存节点连，缓存由
客户端定时自动更新。

### 41.1 旧流程为什么慢

`StartSubExit` 每次连接都要：建 WARP 上游 → 经 WARP 拉订阅（216 条）→
`ResolveNodeServers` 解析域名（真机 68 个失败）→ 过滤 UDP → `LoadRank` 排序 →
把 145 个节点全塞进 mihomo → 验证。`speed.go` 的 rank 缓存只存「名字 + 速度」，
**不存配置**，所以下次还得重新拉一遍订阅才凑得出节点。

### 41.2 缓存的内容与边界

`subout/nodes_cache.go` 存的是**完整节点配置**（`[]map[string]any`，server 已是 IP），
按 `sha1(country + subURL)` 分文件，最多 `NodeCacheLimit=12` 个，硬过期 6 小时、
软过期（触发自动更新）1 小时。只允许 `Bps>0` 的节点进缓存 —— 延迟通但下载失败的
不算「测试好」，否则「点击即连」会退化成「连上一个不转发的节点」。

写入时机三处：
1. 首次连接出网验证通过 → 用验证通过的节点建最小缓存（第二次连接就能命中）；
2. 后台 `rankSubExit` 下载测速完成 → 覆盖成按速度排序的完整列表；
3. 会话内 `keepSubExitFresh` 每 10 分钟重测 → 持续更新。

### 41.3 定时自动更新与并发

`Engine.RefreshSubNodeCache` 在空闲时拉订阅，起一个 **TUNFD=0 的临时内核**（只有
mixed/controller，不接管系统流量）做真实下载测速，写回缓存后立即 `subout.Stop()`。
`EngineBridge` 进程内定时器每 30 分钟检查一次，缓存超过 1 小时且当前未连接就刷新；
设置页提供「立即更新」并显示节点数/更新时间。

**坑**：`subout.Start/Stop` 是进程级单例。刷新收尾的 `subout.Stop()` 若与用户刚启动的
会话内核交错，会把用户的内核停掉。修法是 `subCacheMu` 串行化「刷新」与「连接启动
内核」——连接在 `subout.Start` 前先取一次锁等待刷新完全退出；`StopSubExit` 同时
cancel 正在跑的刷新，让它尽快释放锁。

另外，刷新期间的临时内核会让 `subout.Running()` 为 true。`dataCounters` 与 `startStats`
读 mihomo 的 `/connections`、`/proxies/.../delay` 时必须同时确认
`snapshot().Egress == "sub"`，否则普通连接（赛风/OpenVPN）的速率和延迟会被刷新的
临时内核污染。

> 判据：第二次连订阅出口的日志出现
> `订阅出口：只用缓存的 N 个已测节点（更新于 …），跳过拉订阅/解析`，
> 且**不再出现** `拉取订阅` / `可用节点 145 个`；设置页「已测节点缓存」显示节点数与
> 更新时间；自动刷新日志出现 `节点缓存：已更新 N 个已测节点`。

---

## 42. 0.2.67：能测速却打不开网页，与订阅出口「延迟 10 → 下载 5」

### 42.1 speedtest 20 Mbps、网页全超时（OpenVPN 出口）

日志 `xhwarp-log-20261114-171535.txt`：
`[dns] 防泄漏：下发 10.211.254.254（来源：服务器下发，1 条主机路由强制走隧道）`。
`applyDnsGuard` 在 `dnsGuard` 开启且节点 push 了私有解析器时会**只留它**（为了 leak
测试里「解析器与出口同国」）。但公共 VPN Gate 节点经常根本不跑 DNS 服务，于是所有
域名解析超时；speedtest 用已解析的地址/IP，所以带宽完全正常。用户描述「不是网速
问题」非常准确。

修法：多个解析器一起下发（用户设置 → 1.1.1.1 → 8.8.8.8 → 节点 DNS），公共优先，
每个都加 /32 主机路由。Android resolver 会在某个解析器超时后自动切下一个。

### 42.2 MSS 与 tun MTU 不一致

同一条链路上 tun MTU 只有 1160（OpenVPN 经 WARP 封装算出来的），但 Android 内核在
tun 设备上仍可能按 1500 的路由 MTU 通告 `MSS=1460`。后果是**接收方向**（测速下载）
没事，**本机发出**的 TLS ClientHello / POST / 上传大包被丢或分片 —— 网页加载失败。

修法：`clampTCPMSS` 在 `openvpnExit.startPump` 的**出方向 SYN** 与**入方向 SYN-ACK**
都把 MSS 选项钳到 1080（1160 - 40 头 - 40 封装余量），并调用 `fixTCPChecksum` 重算
校验和。只处理首片、只改 MSS 选项、非 SYN 不动。`TestClampTCPMSS` 覆盖这些分支。

### 42.3 订阅出口按「延迟 10 → 下载 5」重构

上一版（0.2.66）虽然有了节点缓存，但首次连接还是把 118 个节点**全塞进带 tun 的
正式内核**：系统 DNS hijack 洪水 + 每个节点的健康检查把内核压住，验证阶段
`Mihomo shutting down` → `Put /proxies/订阅出口: connection refused`，整次连接失败。
定时刷新还撞上 GitHub `/raw/main/` 返回 404。

用户给的流程直接解决了这个结构问题：

```
① 拉订阅 + 域名解析
② 起一个 TUNFD=0 的临时内核（不接管系统流量，收不到 DNS 洪水）
③ mihomo /proxies/{name}/delay 并发测 TCP 延迟 → 延迟最好的 10 个
④ 这 10 个逐个切组做真实下载测速 → 只留最快的 5 个
⑤ 停临时内核；用这 5 个节点启动正式内核（带 tun）→ 真实 HTTP 出网验证
⑥ 测速完成才写缓存；以后每次连接只用这 5 个
```

关键点：
- **测试之前不缓存**：删掉了 0.2.66 里「出网验证通过就 seed 一份未测速缓存」的逻辑，
  缓存只能由 ③+④ 产生。
- `rankTop=10`、`NodeCacheLimit=5`；定时自动更新走同一个 `testSubNodes`，结果一致。
- `subout.Start/Stop` 是进程级单例：临时内核、正式内核、定时刷新三者不能交错。
  `StartSubExit` 全程独占 `subCacheMu`，`StopSubExit` 会 cancel 正在跑的刷新。
- 订阅地址在 `github.com/.../raw/main/...` 失败时自动回退
  `raw.githubusercontent.com/.../main/...`。
- 首次测速要 30–90 秒，预算放宽到引擎 240s / 编排 230s；缓存命中仍是十几秒。

> 判据：首次连接日志依次出现 `订阅测速：mihomo 并发 TCP 延迟测试，选有延迟的前 10 个…`
> → `订阅测速：延迟通过 N 个，下载测速后保留最快的 5 个` → `订阅出口：出网验证通过`；
> 首次连接**不出现**「已建立初始缓存」；第二次连接只出现 `只用缓存的 5 个已测节点`；
> OpenVPN 连上后 `[dns] 防泄漏：下发 1.1.1.1,8.8.8.8,...（多条主机路由）`，网页可打开。

---

## 43. 0.2.68：订阅出口 → 订阅模式（直连），以及 debug 开 R8

### 43.1 为什么删除「订阅出口」

订阅出口的数据路径是 `WARP → 本地 SOCKS 桥 → mihomo → 节点`，每条连接都要先建
WARP 上游（握手 8–30s），再经 WARP 拉订阅、经 WARP 拨节点 —— 两跳，任何一段抖动
整条链就废。电脑版 xhwarp 的订阅模式早就证明了不需要前置：mihomo 直接从物理网卡
连节点（`connect_sub.go`：「不使用 WARP」），订阅直连拉取。安卓照搬即可。

### 43.2 两个「自己抓自己」的新坑

改成直连后 VPN 已经开着，Go 进程自己的流量会被自己的 tun 吞掉，两处必须带 protect：

1. **拉订阅**：`fetchSubscription` 用 `warp.ProtectedDialer()`（Dialer.Control 里
   调 VpnService.protect）构造 http.Transport。桌面/未开 VPN 时 protect 是空操作。
2. **节点域名解析**：`ResolveNodeServers` 用 `net.DefaultResolver`（UDP 53 → 系统
   DNS → 进 tun → 此时 mihomo 还没起来没人读 tun → 全超时）。新增
   `subout.ResolverHook`，由 warpbackend 的 init() 注入带 protect 的 resolver
   （PreferGo + Dial 直连 1.1.1.1:53）。

缓存的直连测速（RefreshSubNodeCache）只能在**未连接**时跑 —— 刷新期间内核直连，
开着 VPN 会把自己抓走；`subout.Running()` + `subPorts != nil` 双重守卫。

### 43.3 连接编排

Kotlin 2.5 分支内两段式（都在同一个 IO 协程）：

```
e.prepareSubNodes(subUrls)   → 失败直接报「订阅模式失败：…」走清理
e.startSubMode(tunFd, iface, selectedNode)
```

- `prepareSubNodes`：多订阅合并、同名去重（mihomo 会给重名节点加后缀，
  SwitchGroup 按名字找不到）、域名解析成 IP、按上次测速排序，暂存 `subPrepared`。
- `StartSubMode`：**绝不**再拉订阅（VPN 已开）—— 有缓存用缓存，没缓存用
  prepared 节点，连接成功后后台 rankSubExit 补测写缓存。
- BuildConfig 的 `BridgeAddr` 留空 = 直连模式：不渲染 SOCKS 桥、删掉订阅里可能带
  的 dialer-proxy、`interface-name` 绑物理网卡、DNS 加 default-nameserver。

### 43.4 debug 开 R8 瘦身

APK 107 MB 的构成：`libgojni.so` 86 MB（已 -s -w，mihomo+Psiphon+gVisor+OpenVPN+
WARP 全在内，mihomo 是外部 module 依赖裁不动）+ `classes.dex` 42.6 MB —— 大头是
未压缩的 Compose / androidx 库代码。给 debug 开 `minifyEnabled + shrinkResources`，
`proguard-rules.pro` 里 keep 整个 `com.xiaohe.engine.**`（gomobile JNI）与
`com.xiaohe.vpn.**`（Go 回调的实现类），R8 只裁库代码：dex 42.6 → ~12 MB，
APK 预期降到 ~80 MB。

---

## 45. 0.2.70：延迟测试 0 响应 —— REST 控制器从未启动

### 45.1 现象与证据

用户日志 `xhwarp-log-20261121-112123.txt`：

```
[subout] 节点延迟测试：起临时内核并发测试…
[mihomo] Start initial configuration in progress
[mihomo] Initial configuration complete, total time: 2ms
[mihomo] Mixed(http+socks) proxy listening at: 127.0.0.1:40643
[subout] 节点延迟测试完成：0/14 个节点有响应      ← 几秒内"完成"，没有一条 [TCP]
```

**关键**：mihomo 起来了，但整个日志里**没有 `RESTful API listening` 那一行**。

### 45.2 根因

`subout.Start` 用的是 `executor.ParseWithBytes` + `executor.ApplyConfig`。
mihomo 源码里 `executor.ApplyConfig` 的注释是：

> ApplyConfig dispatch configure to all parts **without ExternalController**

也就是说它**不启动 REST 控制器**。控制器只在 `hub.ApplyConfig` 里启动：

```go
// hub/hub.go
func ApplyConfig(cfg *config.Config) {
	applyRoute(cfg)              // route.ReCreateServer → REST API 监听
	executor.ApplyConfig(cfg, true)
}
```

所以 `/proxies/{name}/delay` 与 `/group/{name}/delay` 全部 connection refused，
`MeasureNodeDelays` 里每个请求立即失败 → 0 响应、耗时几乎为 0。

**修法**：`subout.Start` 改成 `hub.ApplyConfig(cfg)`。

**验证**（本机程序，Windows 上直接跑 subout）：修复后
`RESTful API listening at: 127.0.0.1:62051`、`API_OK`、
`/group/订阅出口/delay` 返回 `HTTP 504: all proxies timeout`（节点是 127.0.0.1:1，
接口本身通了）。这个 504 语义很重要：**全部超时**时 mihomo 返回 504 而不是
200 空 map。

### 45.3 测延迟的正确姿势（FlClash / Clash Verge 同款）

1. 一次 `GET /group/{组名}/delay?timeout=5000&url=http://www.gstatic.com/generate_204`
   —— **内核内部并发**探测整组，60 个节点 1-3 秒。
2. 返回 `{name: delayMs}`；**没出现的节点 = 超时**。
3. HTTP 504 = 全部超时 → 直接整体标记，**不要**逐节点重测（那要几十秒）。
4. 逐节点 `/proxies/{name}/delay` 只在控制器不可用/组接口异常时回退。
5. 测完按延迟升序写 rank 缓存；界面显示「有延迟的升序 → 未测 → 超时」。

> 判据：设置 → 模式 → 节点 → 「测延迟」，日志出现
> `RESTful API listening at: 127.0.0.1:…` 与 `节点延迟测试完成：N/M 个节点有响应`
> （N>0），节点行显示 `123 ms`；列表按延迟从小到大排列。

---

## 44. 0.2.69：订阅是「模式」，不是第三种出口（用户纠正）

### 44.1 设计错在哪

0.2.68 把订阅做成了设置页里与「赛风 / OpenVPN」平级的第三个出口开关，
还强制互斥。电脑版不是这样：`settings.go` 的 `ConnMode` 是**顶层二值**
（`warp` / `subscription`，normalize 强制），出口是**正交**的第二个维度 ——
`gui_native_windows.go:1655 exitOK()` 直接写死「订阅模式下出口永远可用」。

结构区别：

```
电脑版：conn_mode ∈ {warp, subscription}   ← 决定「前置」
        openvpn / psiphon 开关             ← 决定「最后一跳」，两种模式都能开
```

### 44.2 订阅模式 + 出口的数据路径（关键）

电脑版 `subconfig.go:70-104` 生成：

```yaml
proxies: [ …订阅节点…, {name: "OpenVPN Exit", type: openvpn, dialer-proxy: "<节点名>"} ]
proxy-groups:
  - {name: SUB-BASE, type: select, proxies: ["<选中节点>"]}
  - {name: SUB-EXIT, type: select, proxies: ["OpenVPN Exit"]}
rules: [ IN-TYPE,SOCKS,SUB-BASE, MATCH,SUB-EXIT ]
```

即：**节点作前置，出口挂在节点之上**，出口 IP 是最后一跳。

安卓的出口是自研实现（openvpn 包泵 / Psiphon tunnel-core），不是 mihomo
的 outbound，所以用等价形态：

```
客户端 → tun ← 出口（Psiphon / OpenVPN）→ 本地 SOCKS（mihomo）→ 订阅节点 → 目标
```

- mihomo 以 `TUNFD=0` 启动，只当 mixed-port 载体（不接管 tun）。
- Psiphon：`PsiphonOptions.UnderlaySocks` 注入 mihomo 的 mixed-port，
  走它自己的 `UpstreamProxyURL`（`socks5://…`），tun 由 `psiphonTunProvider`
  按 Psiphon 的 1500 MTU 建。
- OpenVPN：`OpenVPNOptions.UnderlaySocks` 注入；握手用 `dialViaSOCKS`
  （`golang.org/x/net/proxy`）**只支持 TCP 节点** —— UDP 需要 netstack 前置，
  这一版明确报错不静默降级。tun 用服务器下发的 ifconfig 建。
- 因此订阅 + 出口时 Kotlin **不能预先 establishTun**（参数不对），
  建 tun 交给出口自己的 TunProvider。

### 44.3 多订阅与节点分组

- 订阅源 `SubSource{id,name,url,group}` 存 `sub_sources`（JSON，SharedPreferences）。
  `id` 稳定，改名字/分组/地址不会让节点换归属（电脑版 `newSubID` 同思路）。
- `prepareSubNodes` 给每个节点打 `__sub / __subname / __subgroup`，**同名节点
  加「(订阅名)」后缀** —— mihomo 对组内重名会自动改名，界面按名字选节点就会
  选不中。`BuildConfig` 写 YAML 前复制一份并剥掉 `__` 前缀键。
- 节点延迟：`subout.MeasureNodeDelays` 16 并发打 `/proxies/{name}/delay`，
  **保留失败节点（-1）**，界面显示「超时」而不是空白；结果合并进 rank 缓存时
  保留旧的下载速度（延迟更新不擦掉 bps）。

### 44.4 UI 落点

- 抽屉第一个入口「模式」（`Page.Mode`）：当前模式卡 + 两个模式选项 + 订阅管理
  + 节点列表（分组标题 + 延迟 + 点选/取消手选）+ 「测延迟」。
- 首页 `ConnectionCard`：`isSubscription` 时协议下拉换成**节点下拉**
  （与电脑版首页 pill 变成前置节点选择器同构）；换节点 = 重连。
- 设置页删掉旧订阅开关，只留「当前模式」入口 + 缓存状态（两处都能改必然不同步）。

> 判据：抽屉第一个是「模式」；切到订阅模式后首页下拉标题是「节点」；
> 模式页能看到订阅（名称/分组）与节点（分组 + 延迟），可编辑/删除/测延迟；
> 订阅模式下打开赛风或 OpenVPN 出口能连上（日志有
> `订阅模式：先起 mihomo 前置…` → `[psiphon] Psiphon 上游：订阅节点…` 或
> `[openvpn] OpenVPN 上游：订阅节点…` → 出口就绪）。

> 判据：订阅模式连接日志依次出现
> `订阅模式：直连拉取订阅…`（或缓存命中 `只用缓存的 5 个已测节点`）
> → `订阅模式：验证能否出网…` → `出网验证通过`
> → `订阅模式已启动（N 个节点，直连不经 WARP，mixed-port …）`；
> **不再出现** `先建 WARP 上游` / `WARP 已就绪`；连接时间从 30–90s 降到十几秒；
> 设置页有「订阅地址（每行一个）」与「选择节点」；APK 明显变小（~80 MB）且
> 装上启动、连接正常（R8 keep 规则验证）。

## 46. 0.2.76：OpenVPN 出口「每个节点都没有真正转发流量」＝ 我们把自己排除出了 VPN

真机日志 `xhwarp-log-20261124-164858`（0.2.75 / versionCode 77）：

```
[probe] 握手测试 18/23：kr-221.162.188.86-995 握手成功 1975ms · ≈7271 KB/s（6.0s）
…
[tunnel] OpenVPN 已握手，下发地址 10.211.1.241/32，建立系统 VPN…
[tunnel] 数据面地址替换：tun 192.0.2.111 ↔ 节点 10.211.1.241
[tunnel] 出口验证未通过（3 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）
[tunnel] 节点 kr-221.162.188.86-995 失败：OpenVPN 已连接但出口验证失败（节点没有真正转发流量）
[engine] 连接失败: 试了 1 个 OpenVPN 节点都失败
```

**同一批节点在测速阶段是 7.1 MB/s**（`[vpn] 实测 ≈7.1 MB/s`），所以「节点没转发流量」
这个结论一定是错的。差别只在验证方式：

- 测速阶段：`measureThroughOpenVPN` 起一个临时 gVisor netstack 当 tun，把 OpenVPN
  客户端接上去拨 HTTPS —— **完全不依赖系统路由**，所以它是对的；
- 连接阶段：`probeExitViaTun` 用**宿主栈**发一次 HTTPS，前提是「App 自己的流量被系统
  路由进新 tun」。

0.2.74 为了修 mihomo「自己抓自己」，给三条建 tun 路径都加了
`excludeSelf → addDisallowedApplication(自身包名)`。订阅模式确实必须这么做，但它被一起
用到了 **WARP / Psiphon / OpenVPN** 上 —— 那三条路径的每一条出站 socket 都在创建时
protect 过了（`warp/bind.go` 的 `protectControl`、masque 的 `ListenConfig.Control`、
Psiphon 的 `BindToDevice`），排除自身没有任何收益，却把「宿主栈 = 隧道」这个前提整个
推翻了：验证请求走物理网卡直连，墙内 `1.1.1.1` 直连必超时 → 每个节点（包括用户钉死的
固定节点）都被判死。同一处排除还连带坏了三件事：

1. 首页延迟探测（`ProbeLatency`）没进隧道 → 连续 5 次失败 + 没流量 → 看门狗把**正常**
   隧道判成「出口不可达」，每 5 秒重连一次（订阅模式 + OpenVPN 出口必中）；
2. 本地代理 / 局域网共享（`socksPath` 注释写明「宿主 dial 会被系统路由进 tun」）变成
   直连 —— 既不是节点出口，也是泄露；
3. WARP fd 模式的出口验证成了假阳性：直连成功时把**本机 IP** 当成出口 IP 显示出来。

**正确做法（0.2.76）**：

- `excludeSelf` 只在 `s.isSubscription` 时调用（进程内 mihomo 没有 protect 钩子）；
- OpenVPN 出口改成**两段验证**：先 `verifyOpenVPNInBand`（临时 netstack，不经系统路由，
  证明节点在转发并拿到真实出口 IP），建 tun 起泵后再做一次**端到端复核**；
- 端到端复核前先用 `hostStackInTun(tunLocal)` 问清楚「宿主栈到底进不进隧道」
  （connect 一个 udp socket 看源地址，不发包）—— 不进就跳过并写清原因，绝不拿直连的
  结果当出口证据；
- 失败日志必须带包泵计数（`本机发包 X B，节点回包 Y B`）：上行 0 说明内核没把包送进
  tun（路由/排除问题），有上行没下行才是节点的问题。这两种旧日志里长得一模一样。

### 46.1 附带修掉：MTU < 1280 的 tun 不能配 IPv6 地址

```
[vpn] 第 1 次 establish（1/4 保留地址 + v6：tun=192.0.2.111/32，MTU=1160）…
[vpn] establish 失败（IllegalArgumentException: Cannot set address）
[vpn] 第 2 次 establish（2/4 保留地址，不带 v6）… → 成功
```

**不是「上一个接口残留了同一个地址」**（旧注释的判断），而是内核硬约束：IPv6 要求接口
MTU ≥ 1280（`IPV6_MIN_MTU`），在 mtu=1160 的接口上 `ip addr add <v6>` 直接 EINVAL，
Android 侧就是 `jniSetAddresses: Cannot set address`，而且**整个 establish 一起失败**。
日志里 6 次连接 6 次都是这个模式，每次白建一次 tun（还多 400ms 等待）。

OpenVPN 出口 MTU=1160、MASQUE 走 v6 传输时 1160，都低于这条线。现在的规则：
`v6OK = mtu >= 1280`，不满足就这轮不配 v6 并写一行日志说明。

顺带修掉一个更严重的：旧代码在 `s.ipv6=true` 时**只给一组**候选（带 v6），一旦被拒就
没有任何回退 —— 开了 IPv6 的 OpenVPN 出口 / MASQUE-v6 是 100% 连不上的。

### 46.2 判据表（以后按这个查）

| 日志 | 含义 | 下一步 |
|---|---|---|
| `隧道内验证通过：出口 X` | 节点在转发 IP 包（最硬的证据） | 继续建 tun |
| `宿主栈没被路由进隧道（源地址 A，tun B）` | 进程被排除 / 分流没覆盖验证端点 | 看 `excludeSelf` 与分流规则 |
| `端到端复核失败（本机发包 X B，节点回包 0 B）` | 内核没把包送进 tun | 查 tun 路由 / 地址替换 |
| `端到端复核失败（本机发包 X B，节点回包 >0 B）` | 节点回来但没到应用 | 查地址替换 / 校验和 |
| `tun MTU=… < 1280：本轮不配 v6 地址` | 内核不允许，正常跳过 | 无需处理 |

## 47. 0.2.77：按外部审查报告逐项核实（含两处「报告猜错、代码本来是对的」）

审查报告：`D:\work\xhwarp\release\android-audit-2026-11-25.md`（纯静态审查，无真机日志）。
原则：**先核实再改**。下面把「报告说的」「实际代码」「怎么处置」列清楚，避免下次又照着
报告改一遍已经正确的东西。

### 47.1 报告 §5：分享链接 `path`/`host` 留在顶层 —— Android **没有**这个问题

报告推测 Android 和 Windows 1.1.34 一样，`vless://...?type=ws&path=/ws&host=x` 解析后
`path`/`host` 留在顶层被 mihomo 静默丢弃。

核实：`subout.ParseSubscriptionWithSecret` 的 URI 分支走的是 mihomo 自带的
`convert.ConvertsV2Ray`，而 mihomo v1.19.32 的 `common/convert/v.go::handleVShareLink`
**已经**把它折成机器可读的结构：

```go
case "ws", "httpupgrade":
    wsOpts["path"] = query.Get("path")
    headers["Host"] = query.Get("host")
    proxy["ws-opts"] = wsOpts
```

顶层不会出现 `path`/`host`。Windows 那个 bug 来自它自己的解析器，不是 mihomo。
证据留在 `engine/subout/transport_test.go::TestVLESSWSFoldedByConverter`（断言顶层无
path/host、`ws-opts.path == /ws`、`headers.Host` 正确）。**这个测试要长期留着**：
它锁的是「我们喂给内核的结构」，换解析器或升级 mihomo 改变行为时会立刻炸。

另外加了防御性 `normalizeTransport`（Clash YAML 里出现扁平键时折叠，已有嵌套只补缺），
必须跑在 `patchTLSHost` **之前** —— 后者只认已存在的 `ws-opts`。

### 47.2 报告 §1.2 A：端点扫描兜底 —— 不适用，端点池是内置静态表

端点不来自 `api.cloudflareclient.com` 扫描接口，而是 `warp/pools.go` 的 `poolsV4`
（14 个 /24，每次每个网段抽 2 个 = 28 个候选）。`expandPools` 永远返回非空，
不存在「扫描结果为空的硬失败」。日志里 `[probe]` 扫的是这些内置端点。

### 47.3 报告 §1.2 B：注册被墙 —— 真的是硬失败，而且更糟：把还能用的缓存删了

旧代码（0.2.76 及以前）：

```go
} else if serr == nil {
    _ = os.Remove(accountPath)   // 过期就删
}
a, err := registerWARP(ctx, client)
if err != nil { return "", fmt.Errorf("注册 WARP 账号失败…") }   // 硬失败
```

「缓存过期（14 天） + 注册被墙」= 彻底没凭据，而那份缓存往往还能握手（Cloudflare 不会
因为我们本地记了 14 天就真注销设备）。现在：过期**不删**，注册失败回退用它继续，日志写
「注册被墙或超时，改用本地旧账号」；只有「既没缓存也注册不了」才报错。真失效仍由
`accountFailStreak`（连续 2 次账号相关失败删缓存）兜底。

### 47.4 报告 §2.2：`dnsGuard=false` 时 DNS 没有任何路由保证 —— 黑名单模式下必炸

`applyRoutePolicy` 三档里，只有「全局」和「绕过大陆」会给公网地址留路由；**黑名单**只抓
规则里写 `proxy` 的网段。而 `applyDnsGuard` 的 `/32` 主机路由只在 `dnsGuard=true` 时补 →
关掉防泄漏就等于：系统解析器被下发 1.1.1.1，但 1.1.1.1 不在 tun 路由里 → 查询从物理网卡
出去 → 墙内被丢 → 「VPN 亮着、域名全解析不出来」。

修法：**不管 dnsGuard 开没开**都给解析器加主机路由（功能正确性 ≠ 隐私选项），日志分开写。

### 47.5 报告 §3.2 / §3.3：卡顿的两个真实来源

1. `LOG_KEEP=5000` 且每次发布 `logs + batch` 再 `takeLast` —— **两次**全量复制
   （`_state.value` 的派发在 Compose 侧还要走一遍快照）。降到 300 行 + `ArrayDeque`
   环形缓冲 + 只 `toList()` 一次；导出改读文件（全量仍在 `vpn.log`）。
2. 引擎每 2 秒采样一次，首页**每秒**轮询 `statusJSON`：一半调用拿到完全相同的 JSON，
   以前照样 `merge` 出新对象 → 整页重组。现在按 JSON 原文去重。

### 47.6 报告 §4.2 A：JNI 边界的 panic 必须自己兜

Go 的 panic 穿过 JNI 不会变成 Java 异常，进程直接 abort（crash.log 里只有 SIGABRT）。
已给 `Connect` / `Disconnect` / `StatusJSON` / `Logs` + 连接 goroutine 加 `recover`，
panic 转成 error / 合法 JSON / `error` 状态，并打完整栈。

### 47.7 核实为「本来就对」，不要改的三项

| 项 | 依据 |
|---|---|
| 两条建 tun 路径都按 `v6OK = mtu >= 1280` | `WarpVpnService.kt` 只有 `establishOpenVpnTun` / `establishTun` 两处 `addAddress(v6)`，各自都有 `v6OK` 分支 |
| mihomo `inet4-address` = `198.18.0.1/30` | `subout/config.go:163` 显式写死，0.2.75 的修复没被覆盖 |
| `onRevoke` / `onDestroy` 收干净 | 两者都走 `shutdown()`：invalidateConnect → disconnect → setVPNState(false) → closeTun → stopForeground |

**补集路由（`complementV4`）用一个等价 Go 实现做了性质检查**（因为项目里没有 JVM 测试
环境）：对「全空间/两个半区/带重叠+相邻+首尾单点/空集」四种输入，输出前缀覆盖量
恰好等于 `2^32 - 排除量`，且与任何排除段无交集 —— 说明「绕过大陆」在 API<33 上不会
漏网段。这个检查脚本没有进仓库（一次性工具），逻辑照抄 Kotlin 实现。

### 47.8 仍然待办

审计的 P0 项「取 `crash.log` / `vpn.log` / `adb logcat -b crash`」需要真机，本轮构建机
`adb devices` 为空，没取到。闪退根因仍只能等这两份文件；能提前做的（JNI panic 兜底）
已经做了。

## 48. 0.2.78：订阅模式的四个「看起来像网络问题」的自身 bug

两天真机日志（`xhwarp-log-20261125-121848` / `-122206`）一共暴露四件事，全部在
我们自己的代码/配置里，节点和网络都是好的。这一节按「日志证据 → 根因 → 判据」记，
以后看到同样的行别再往网络上找。

### 48.1 订阅模式闪退 = tun fd 两个主人（fdsan）

tombstone 摘要（`[crash] 上次原生崩溃的 tombstone 摘要`）：

```
Jcom.xiaohe.vpn  SIGABRT  fdsan: failed to exchange ownership of file descriptor:
fd 190 is owned by ParcelFileDescriptor 0xf07198a, was expected to be unowned
```

`fd 190` = 这次订阅模式 `establish()` 出来的 tun。链条：

1. `startSubMode(tunFD)` 把**原始** fd 号交给内嵌 mihomo；
2. mihomo 的 sing-tun 把它当自己的 fd，`Stop()` 时 `listener.Close()` → `close(2)`；
3. 这个号同时归 Kotlin 的 `ParcelFileDescriptor`，fdsan tag 还在（tag 是进程级、
   按 fd 号记的，别人 close 了也不清）；
4. 号被内核回收复用后，任何一次「认领这个号」的操作（下一次 establish 的 PFD）
   都会 `fdsan_exchange_owner_tag(fd, 0, tag)` 失败 → **SIGABRT**。

**唯一正确的做法**：给会自己 close 的消费者一份**裸 dup(2)** 出来的副本
（`engine/tunfd_unix.go`）。新号没有 owner tag，关掉不留脏标记。
**不能用** `detachFd()`（tag 留在号上）、也不能 `dup` 成 `ParcelFileDescriptor`
再交出去（同样是带 tag 的号）。

### 48.2 `ip version error` = 我们把 IPv6 写进了节点 server

```
[TCP] dial 订阅出口 … error: [2606:4700:4700::8c37:4602]:443 connect error:
      dns resolve failed: ip version error        ← 570 行
```

mihomo 的 `resolver.ErrIPVersion` 只在一种情况下抛：**要的是 IPv4，给的却是
IPv6 字面量**（`component/resolver/resolver.go` 的 LookupIPv4）。也就是说节点
`server` 是一个 v6 地址。

来源是我们自己的 `ResolveNodeServers`：`LookupHost` 同时返回 A/AAAA，旧代码
`p["server"] = ips[0]` 取到 AAAA 就写进去了。后果：63 个节点共用同一个 v6 前置
域名 → 全部连不上 → 延迟测试只剩 5/63 有响应 → 用户看到的是「误杀节点」。

规则：**有 IPv4 必选 IPv4**（`pickV4First`）；只有 v6 且本机没有全局 v6 时直接
丢弃并计数。判据：日志里出现 `ip version error` 就是这个毛病。

### 48.3 `[DNS] xxx --> []` = 用了被墙的 DNS

```
[DNS] resolve f3058171cad.002404.xyz A from udp://1.1.1.1:53
[DNS] f3058171cad.002404.xyz --> [] A from udp://1.1.1.1:53    ← 54 次
```

`proxy-server-nameserver`（**节点域名专用**）配的是 8.8.8.8/1.1.1.1 的 UDP 53，
这条网络里被墙 → 空答案 → 节点连不上。

对照 FlClash 0.9.4（解开 APK 看的）：它 ship 的是 mihomo **v1.19.34**
（`libclash.so` 里 `go1.27.1 … v1.19.34`），Dart 侧生成的配置里
`default-nameserver` 默认就是 223.5.5.5（UI 提示原文「如 223.5.5.5, tls://1.1.1.1
或 https://dns.google/dns-query」）。同一个内核在它那里能用，差别只在这份配置。

现在：
- 节点域名 → 国内可达 DNS 打头（223.5.5.5 / 119.29.29.29），境外兜底；
- 应用 DNS → `https://1.1.1.1/dns-query#订阅出口`（经节点组的 DoH，fragment
  里写组名是 mihomo 的语法，`TestBuildConfigDNSRouting` 用真实解析器锁住了）。

### 48.4 「什么都很慢」= 每轮先烧 80 秒在 awg 上

```
[vpngate] awg 上游失败：在 30s 内没有找到可用端点 …
[vpngate] awg 上游不通，改用 masque 成功
[probe]  awg 失败 60s → wg 失败 20s → masque 成功
```

masque 次次都能建起来，但下一轮又从 awg 开始。现在 `lastGoodUnderlay` 记住上次
成功的协议并排到最前；Psiphon 的上游协议表也补上 masque / masque-h2（原来只到
awg 就结束）。

### 48.5 隧道内验证的判据：TCP 通了就算活

真机诊断一行：

```
[tunnel] 诊断：WARP 上游 1 流 ≈ 0 KB/s，4 流 ≈ 292 KB/s
```

单条**冷启动** TCP 在 2.5s 窗口里可能一个字节都不回来，而同一时刻 4 条并发流能
跑几百 KB/s。拿「单流 + 2.5s」当生死判据 → 成片能用的端点被判死（用户原话
「不允许误杀节点」）。

现在 `fetchLiteral` 额外返回 `dialed`（至少有一条 TCP 真的建起来了 = 数据面在
双向转发），两个 trace 端点也改成并行。判据变成：

| 现象 | 结论 |
|---|---|
| HTTPS 有响应 | 可用 |
| TCP 三次握手成功、HTTPS 没跑完 | **可用**（这一跳偏慢），写警告 |
| TCP 都建不起来 | 数据面不通，换下一个 |

---

## 49. 0.2.80：两份真机日志里的四类失败（地区测延迟 / 订阅延迟 / 前置轮换 / 抓取重试）

### 49.1 「TCP 通了就算活」当上游载体 = 后面每一步全死

0.2.78 为了「不误杀节点」把判据放宽成「TCP 三次握手成功 = 可用」（§48.5），
对**连接**是对的；但同一个判据被用在了「拿这条隧道当载体」的流程上：

```
[psiphon] 8.6.112.73:2408 握手成功，验证出口…
[psiphon] 警告：隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用
[psiphon] 地区测速 1/27：NL 失败：… no active tunnels   ← 27 个地区全同
[vpngate] 警告：… 判为可用                              ← 紧接着抓取 deadline exceeded
```

- **根因**：半死端点连 Psiphon 的服务器列表（320KB）都下不完，27 条 controller
  自然一条隧道都建不起来；日志里只有 `no active tunnels`，看不出是上游的问题。
- **正确做法**：`Options.RequireEgress`（严格口径）。只通 TCP 不算通过，
  单次窗口 2.5s → 6s 避免误杀慢端点。赛风上游、地区测速上游、VPN Gate 抓取
  上游必须打开；普通连接保持宽松。

### 49.2 一个 ctx 管一整个列表 = 后面的元素全部被饿死

```
[subout] 可用节点 63 个（14 个域名转 IP，49 个留给内核解析）
```

- **根因**：`ResolveNodeServers` 给整段解析只开了一个 8s 的 ctx，前 14 个域名把
  预算用光，剩下 49 个立刻 `deadline exceeded`，只能留给内核；而内核的 DNS 在
  这条网络里同样不通 → 延迟测试 0/63。
- **正确做法**：先收集域名 → 并发解析（每域名独立 4s、10 路、30s 总上限）。
  列表类操作永远不要共用一个短 ctx。

### 49.3 延迟测试的预算要按「首包成本」给，不是按「ping」

Cloudflare 前置节点从国内拨出去，首包要走 DNS + TCP + TLS + WS，连接日志里
实测 20s 才握上手。用 5s 单节点超时 + 24 并发去测，等于把「慢」全判成「死」，
而用户随后点连接用的正是这些「超时」节点。

- 第一轮 10s / 并发 8；失败的第二轮 15s / 并发 6 + 备用目标（`cp.cloudflare.com`）。
- 失败必须带原因：`/proxies/{name}/delay` 的 504 body 里有 `message`
  （`dns resolve failed` / `tls handshake failed` / `dial timeout`），
  只读 `delay` 字段就永远只有「超时」两个字。

### 49.4 订阅模式 + 出口：前置节点也要轮换，出口信息要取出口隧道

- 前置死了却只换出口节点（`换路重试一次`），第二次必然还是超时。现在
  `rotateSubFront` 用 `PUT /proxies/订阅出口` 切到下一个订阅节点再试。
- 首页出口信息以前统一经 mixed-port 查，那条路走的是**前置节点** ——
  OpenVPN 出口是 `112.150.223.49 (KR)`，界面却显示前置的
  `104.28.156.124 (SG) · Cloudflare WARP`，看起来像「前置还是 WARP」。
  出口模式下必须用出口隧道实测的 `SubEgressInfo`。

---

## 50. 0.2.81：订阅 0/63 的真正原因（国内 DNS）、订阅模式偷偷走 WARP、上游端点抽奖

### 50.1 mihomo 的解析器是「并行取最快」，所以「国内兜底」= 必然踩坑

- **症状**：63 个节点全部 `An error occurred in the delay test`，连接时
  「当前节点不通，换下一个」；同一份订阅在电脑版上正常。
- **根因**：节点是 CDN 前置域名。国内 DNS（223.5.5.5 / 119.29.29.29）给回一个
  Fastly 边缘（146.75.113.x）—— TCP 能连、但该边缘不承载这个 SNI，TLS 直接拒。
  mihomo 的 nameserver 组是**并行查询、取最快回来的答案**，不是按列表顺序，
  所以国内 DNS 即使排在最后也会赢。「国内打头 + 境外兜底」和「境外打头 +
  国内兜底」在 mihomo 里是同一件事。
- **证据**（电脑版 subdelay.go 的实测注释）：`119.29.29.29 -> 146.75.113.242`
  （死路）、`1.1.1.1 -> 151.101.x.x`（可用，1349ms）。
- **正确做法**：节点域名解析器**只留境外**（1.1.1.1 / 8.8.8.8），宿主解析、
  临时内核、正式内核三处都要改；正式内核的应用 DNS 用
  `respect-rules: true` + `IP-CIDR,1.1.1.1/32,<出口组>` 把解析请求送进隧道。
- **另一个坑**：mihomo 的 `/proxies/{name}/delay` 在「URLTest 报错且 delay=0」时
  只回 `An error occurred in the delay test`，真正的错误被吞掉。看到这句话
  先怀疑「节点域名解析到了错误边缘」，不要去调超时。

### 50.2 「订阅模式」必须全程只用订阅节点

用户要求过三次，代码里三次漏在不同的入口：

| 入口 | 之前 | 现在 |
|---|---|---|
| 刷新 VPN Gate 列表 | 建 WARP 隧道 | 起临时内核（订阅节点）当载体 |
| OpenVPN 节点握手测速 | 建 WARP 隧道 | 同上（已连接时直接用会话的 mixed-port） |
| 赛风地区列表 | 建 WARP 上游 | 同上 |

电脑版的对应实现是 `subscriptionCarrierConfig`：**一个选中的节点 + mixed-port，
MATCH 到它**，专门用来在「vpngate.net 直连被墙、又不许建 WARP」时抓列表。
判断「是不是订阅模式」由界面把 `isSubscription` 作为参数传给引擎，不靠引擎猜。

### 50.3 赛风冷启动慢：电脑版带着预热的 datastore，手机版没有

- **症状**：赛风「更新地区」1–2 分钟，日志里
  `CandidateServers count:0` → 下载 remote server list（320KB）→ 6.7s 拿到 0 字节
  → EOF → 重试 → 60s 超时。
- **根因**：`DataRootDirectory` 是空的，tunnel-core 必须先下载服务器列表；
  而这条 WARP 上游单流只有 16 KB/s。
- **正确做法**：把电脑版 `core/psiphon-data`（datastore + remote_server_list +
  osl registry，2.4MB）随包放进 `assets/psiphon/seed/`，首次启动铺到
  `filesDir/engine/psiphon/`（只在 datastore 不存在时铺）。

### 50.4 上游端点速度差 20 倍，而 Dial 只取「第一个能过验证的」

同一网络、同一份代码的两份日志：

```
0.2.79 03:33  1 流 ≈ 9708 KB/s   4 流 ≈ 17395 KB/s
0.2.80 13:12  1 流 ≈   16 KB/s   4 流 ≈   763 KB/s
```

- **根因**：端点池里好端点/坏端点混在一起，`dialWGTunnel` 以前只取第一个
  通过出口验证的端点，赛风/OpenVPN 的上游速度全看运气。
- **正确做法**：`Options.MinSpeedBps` / `SpeedTries` —— 通过验证后量一次
  **4 流**吞吐（单流会把好端点误判成坏端点），低于地板换下一个，全都不达标
  时回退到最快的那一个。fd 模式没有进程内 netstack，量不出来时必须放行。

---

## 51. 0.2.82：延迟测试「1 秒全超时」＝ 我们自己的 URL 被 fmt 二次格式化

### 51.1 症状与假象

```
[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
…63 个全同，点一下 1 秒内全部结束
```

- 「1 秒结束」说明**根本没在等网络**，失败发生在发请求之前；
- `An error occurred in the delay test` 是 mihomo 在「URLTest 报错且 delay=0」
  时的兜底文案（`hub/route/proxies.go`），真实错误被它吞掉，所以日志里看不出
  任何线索；
- 手机日志里既没有 `[DNS] resolve`、也没有 `use specified fingerprint`
  —— 证明连拨号都没开始。

### 51.2 根因

`engine/subout/speed.go` 拼 URL 时用了两次 `fmt.Sprintf`：

```go
probe := fmt.Sprintf("%s/proxies/%%s/delay?timeout=%d&url=%s",
    base, ms, url.QueryEscape(probeURL))   // url 里已经有 %3A %2F
u := fmt.Sprintf(probe, url.PathEscape(name))  // 第二次把 %3A 当格式动词
```

结果：

```
url=https%!A(MISSING)%!F(MISSING)%!F(MISSING)www.gstatic.com%!F(MISSING)generate_204
```

mihomo 的 `urlToMetadata` 解析失败 → `delay=0` → 每个节点瞬间失败。

### 51.3 正确做法

- 用字符串拼接 + `strconv.FormatInt`，**任何含用户数据/转义结果的字符串都不能
  再当格式串用**；
- 回归测试 `TestDelayProbeURLNotCorrupted`：起一个 httptest 假 controller，
  断言它收到的 `url` 查询参数必须等于 `DelayProbeURL`；
- 诊断这类问题不要靠读代码猜 —— 本机用真实订阅起内核、直接打
  `/proxies/{name}/delay`（`XEHN_LIVE=1 go test ./subout -run TestLiveSubscriptionDelay`），
  一次就能把「代码问题」和「节点问题」分开：修复后 24/63 有响应，其余是
  订阅里的死域名/非 CF IP/被限流。

### 51.4 另一个同源坑：节点不承载 UDP

同一份日志里「连接成功但网页打不开」：

```
[DNS Server] Exchange ;app.market.xiaomi.com. IN A failed:
             all DNS requests failed, first error: ws closed: 1005
```

vless+ws 的 CDN 前置不转发 UDP，DNS 查询被当 UDP 塞进 WS → 服务端 1005 关闭。
经节点做 DoH（TCP）也不稳（Worker 转发 Cloudflare/Google 的 443 回 403/502）。
正确做法是 **fake-ip**：A/AAAA 不发上游查询，域名交给出口侧解析 ——
这也是 Clash for Android / FlClash 在安卓上的默认形态。

---

## 52. 0.2.83：订阅模式的四个「指标选错了」（断流 / 重连 / 慢 / 全失败）

这一批的共同点：**代码逻辑本身没写错，但用来做决策的指标是错的**。所以读代码
看不出来，必须把日志和「这个指标到底证明了什么」对齐才看得出来。

### 52.1 下载测速 `Bps>0` 不能证明「TCP 还能用」

`RankNodes` 的流程是「切组 → 下载 1.5s → 按 Bps 排序」，`rankSubExit` 拿
`ranked[0]` 直接切。但下载测速是在**切过去之后**跑的，`Bps>0` 只能说明
「那一刻、那个方向还能过一点数据」。

CDN 前置节点有一种非常常见的失效形态：**测速瞬间通、随后 TCP 完全哑掉**，
而 UDP/QUIC 还活着（所以从外面看不像死节点）。于是：

```
[mihomo] [TCP] dial 订阅出口 198.18.0.1:49560 --> 142.250.x.x:443
    error: 104.21.7.133:443 connect error: context deadline exceeded
```

用户看到的就是「连上用一下就断流、谷歌打不开」。

**判据要换**：切之前发一次**真实 HTTP**（`probeSocksEgress` →
`http://www.gstatic.com/generate_204`）。不通就试下一个（最多 3 个），全都不通
就**保持当前节点不动** —— 至少它现在是通的，别把它换掉。

同理，`startSubCarrier` 里也有同一类坑：临时内核的 select 组默认选中
`proxies[0]`，第一个常常是死节点，于是 37 个 OpenVPN 节点全部
`read hard reset response after 0 retransmits: EOF`（`retransmits=0` = 第一包就
EOF，不是超时）。表面是「节点全挂」，真凶是前置。修法同样是「排头 + 真实验证 +
换节点」。

### 52.2 切节点之后必须清理旧连接

`mihomo` 的 select 组只影响**新建**连接。切到新节点之后，浏览器 / App / HTTP2
连接池里的旧 TCP 还挂在上一个（已死的）节点上，内核继续往那条死链路写。

用户感受：「刚换完节点还是打不开网页，要等半分钟甚至重连才行」。

`DELETE /connections` 就是干这个的（mihomo `hub/route/connections.go`
`closeAllConnections`），FlClash 的 `changeProxy` 也是切完必调
`closeConnections` / `resetConnections`。所有切节点的位置都要跟着清：
`rankSubExit`、`switchVerified`、`rotateSubFront`、`reselectFrontByBandwidth`。

清理失败不要当错误处理 —— 内核可能正在重启，不该因为清理失败就放弃换节点。

### 52.3 出口模式的链路带宽 = 前置节点的单流带宽

数据路径：

```
系统 tun ← 出口（赛风/OpenVPN）→ 本地 SOCKS ← 订阅节点 → 目标
```

**出口自己不产生带宽**，它只是把流量转进这个 SOCKS。所以整条链路的上限就是
**这一个前置节点的单流速度**。

而 `nodes` 是按**延迟**排的（延迟缓存 / `preferResponsive`），「优选域名」这类
CDN 前置延迟低到 30ms、单流却只有几百 KB/s。按延迟挑前置 = 稳定地挑到最慢的。

出口模式下 `rankSubExit` 是**不跑的**（注释写着「出口模式下节点测速会抢带宽」），
所以这个坑一直没人填：纯节点模式按速度排，出口模式按延迟排，而出口模式恰恰
对单流带宽最敏感。

**修法**：出口叠加前先 `reselectFrontByBandwidth`——优先用已有的下载测速结果
（缓存里 `Bps>0` 的就是真下载过数据的），没有再现场测前 6 个（每个 1.2s，
最坏 8s）。这条路径赛风和 OpenVPN 共用。

### 52.4 延迟低 ≠ 值得先试：要记住「刚断过的」

断流后点断开再连，连接流程换了一批端口重新起内核，但节点顺序还是老样子 ——
第一顺位正是刚断的那个（日志里连续 5 次 `i/o timeout` 打同一个 IP），于是
「重连也连不上」，只能手动换节点。

`subFailed map[string]time.Time` + `subFailTTL = 10min`：
- `markSubNodeFailed` 在**真实使用**失败时记一笔（连接验证失败、切组后发不出流量）；
- `clearSubNodeFailed` 在后来验证确实能用时撤掉 —— 一次偶发抖动不该连累它 10 分钟；
- `preferResponsive` 排序变成三段：`good`（延迟>0，按延迟升序）→ `rest`（未测）
  → `bad`（TTL 内断过）。

---

## 53. 0.2.84：赛风数据面通道是「懒触发」的 —— 我上一轮把它当成连接阶段能等到的东西

这一节的重点不是「又一个 bug」，而是**我上一轮修的版本是错的**，以及为什么
「让健康的连接失败」比原来的 bug 更糟。

### 53.1 真正的失败机制

把系统 tun fd 交给 Psiphon 之后，tun 上的包要走一条**独立**的 SSH 通道
（`tun@psiphon.ca`），和 SOCKS 用的 `direct-tcpip` 完全是两条通道。这条通道
拨号失败时：

```go
// psiphon/packetTunnelTransport.go:234
NoticeWarning("dial packet tunnel channel failed: %s", err)
return          // 源码注释：TODO: retry?
```

之后这个 controller 的 `getChannel()` **永久阻塞**，tun 上的包全部被静默丢弃。

于是出现最难查的一种形态：

| 观察项 | 状态 |
|---|---|
| SSH 隧道 | 有（`Tunnels{"count":1}`） |
| 本地 SOCKS | 在听（`ListeningSocksProxyPort`） |
| SOCKS 上的出口验证 | **通过**（`probeViaSocks` 拿到出口 IP） |
| 系统 tun 上的包 | **全部丢弃** |

界面显示「已连接、出口 SG 159.65.4.109」，用户打开网页，国内外全部打不开，
上下行归 0。这就是 2026-11-28 真机那一幕。

### 53.2 我上一轮的错误

我加了一个 `waitDataPlane(ctx, 20s)`：隧道就绪后再等这条通道的回执，
等不到就判失败、重建 controller 重试 3 次。

写完对着日志一核，前提就不成立：

```
4319  [subout] 订阅模式已启动
4320  [session] connecting -> connected
4342  [psiphon] Psiphon Warning: dial packet tunnel channel failed: ...#678: EOF
```

失败回执在 `connected` **之后** 22 行才出现。再看那两次真正能上网的会话
（订阅+赛风 SG 5277 行起、WARP+赛风 GB 5119 行起）——**全程没有任何**
`DialPacketTunnelChannel: established channel`。

原因是那条通道**懒触发**：它是数据面在有包要发的时候才去拨的，连接阶段一个包
都没发。所以：

- 「连接阶段等成功回执」→ 永远等不到 → 每次连接空等 20s，再重试 3 次 →
  **健康的会话被判死，一分钟起不来**。这比原来的「慢」严重得多。
- 而且 `psi.Stop()` 重建 controller 时，`already started` 的窗口本来就很紧，
  连续三次重建会把这个风险放大。

### 53.3 正确的口径：只把关已知的坏

| 连接阶段收到的 | 判定 |
|---|---|
| 失败回执 | 立刻失败（这种情况确实上不了网，换前置有意义） |
| 成功回执 | 通过 |
| 什么都没收到 | **通过**，交给运行期 |

运行期那一段必须有兜底，否则真出问题时没人管：

1. `Session.DataPlaneFailReason()` 把失败回执暴露出来；
2. 采样器（每 2 秒）读到非空就**立刻** `markNeedsRecover()`，不等
   `probeFailLimit` 次探测连败（那要三十多秒，用户早以为卡死了）；
3. `WarpVpnService` 的看门狗断开 → 换前置 → 重连。

第 3 步是唯一出路：tunnel-core 对这条通道不重试，只能整个 controller 重来。

**教训**：「等一个回执」之前先确认它**什么时候会来**。异步的、懒触发的回执
不能当成连接条件 —— 能等到的只有确定会来的东西。

### 53.4 同一个 bug 的第二个根因：读数恒为 0

数据路径 `系统 tun ← Psiphon ← 订阅节点` 上，`Session.tn` 是 nil（没有 WARP
netstack）、`Session.ovpn` 也是 nil，`Counters()` 一路 `return 0`。

Psiphon 自己的 `packet_metrics` / `TotalBytesTransferred` **只在会话结束时**
输出（`common/tun/tun.go` 的 `Stop` 里 checkpoint）。日志末尾能看到
`received=5262721 sent=1380507` —— 数据一直在走，只是拿不到实时值。

修法：读网卡统计。**优先级是 `/proc/net/dev` → `/sys/class/net/<iface>/statistics`**：

- `/proc/net/dev` 是主源，untrusted_app 一定能读；
- `/sys` 那条只在 proc 不可读时兜底 —— 部分 ROM 对 `sysfs_net` 收得很紧。
  只靠 `/sys` 会让这些机器重新回到「上下行永远 0」。

两边都**只统计 `tun*`**。把 `wlan0` 算进去会让数字一直有、看着在跑，
其实和隧道无关 —— 比显示 0 更容易骗人。

同一类「假读数」还有一处：出口叠加（赛风/OpenVPN）时 mihomo 只当**前置 SOCKS**，
它的 `/connections` 记的是「出口 → 前置」这段加密隧道。以前 `dataCounters` 在
`Egress=="sub"` 时无条件优先用它，于是出口已经断流了首页还在跳数字。
现在用 `SubEgressKind()` 区分，出口叠加时一律走网卡统计。

### 53.5 「静默返回」让排查变成猜谜

`reselectFrontByBandwidth` 有 4 条静默返回的路径（没有测速缓存 / 最优已经是
第一个 / 切换失败 / 候选不够）。真机日志里连一行「出口前置」都没有，于是
「它到底跑没跑」完全没法判断 —— 而它直接决定出口是 0.4 MB/s 还是 40 MB/s。

**规矩**：分支影响用户可见结果时，每一支都要留一行日志，说清「为什么没做
那件事」。日志的价值不在成功路径，在「什么都没发生」的时候。

### 53.6 阻塞路径上不能做带宽实测

`PickByBandwidth` **只能串行**（切 select 组是全局状态，并发会互相抢），
单节点正常 1.5s、超时等 12s，4 个节点最坏 48 秒 —— 全部压在「点连接」之后的
等待里。这就是用户说的「每个节点连接都要跑一段时间」的第二半（第一半是连接前
无条件拉订阅，见 0.2.84 发布说明第 1 条）。

改成「有历史测速就同步挑（毫秒级），没有就先按延迟连上、后台测完再换前置」。
`TestReselectFrontNeverBlocksOnLiveProbe` 用必然连不上的端口（`1`）钉住这条：
如果实测又搬回阻塞路径，测试会超时失败。

---

## 54. HTTP 头名大小写：map 里两个键，取值就是随机的

标记：`vless+ws` / `ws-opts.headers` / `403 Forbidden` / 延迟测试全超时

### 症状

一条 `vless + ws + tls` 的订阅（20 个节点，Cloudflare 反代），在电脑版
Clash 上 20 个里只有一两个不通，手机端「只有 3 个节点有延迟，其余全部超时」。
连上延迟最低那个节点后「刚开始有数据，过一会上下行归 0，所有网页打不开」。

日志里两行看着像两件事，其实是一件事：

```
error: failed to dial WebSocket: unexpected status: 403 Forbidden
An error occurred in the delay test
```

### 根因

`ws-opts.headers` 里同时存在 `host`（订阅原文，小写）和 `Host`（我们补的，大写）：

```json
{"headers":{"Host":"mfa.gov.ua","host":"abc.zey.kdns.fr"}}
```

`mfa.gov.ua` 是**伪装域名**（`server` 字段），`abc.zey.kdns.fr` 是**真实后端**
（`servername` 字段）。

我们的 `patchTLSHost` 只查 `hdr["Host"]`，订阅里是小写 `host` → 判定成
「没配」→ 补一个大写键。而 mihomo 读它的方式是：

```go
// adapter/outbound/vless.go:172
for key, value := range v.option.WSOpts.Headers {
    wsOpts.Headers.Add(key, value)      // http.Header.Add 会归一化键名
}
```

```go
// transport/vmess/websocket.go:398
if host := request.Header.Get("Host"); host != "" {
    request.Host = host                 // Get 返回 slice[0]
}
```

`Add` 把 `Host` / `host` 归一化成**同一个 key**，两个值进同一个 slice；
`Get` 返回 `slice[0]` —— 而 **`range` 遍历 map 的顺序是随机的**（Go 故意如此，
每次进程/每次遍历都不同）。

2 万次采样：真实后端胜出 606 次，伪装域名胜出 4394 次 —— **87.9% 的拨号
带着错误 Host**。Cloudflare 认不出后端，WS 升级 403。

### 为什么刚好「三个节点通」

每个节点独立抽一次签，87.9% 失败率 × 20 个节点 ≈ 期望 2.4 个能通。

### 为什么是「过一会才归 0」

抽签发生在**每次新建连接**（`StreamConnContext` 每次拨号都重新 `Add`）。
第一批请求侥幸抽对的把页面骨架拉下来了，数字动起来；后续资源逐个抽错、
全部 403，数字停在 0。换节点 = 重新开局，又能跑一小会 —— 所以「换节点能救
一下、但很慢」（慢在 403 后的重试）。

### 规矩

**HTTP 头名大小写不敏感，判「有没有配」必须用 `strings.EqualFold`。**

写这类 map 时的标准动作：

```go
// 取：大小写不敏感，顺手 trim
func wsHeaderValue(hdr map[string]any, key string) string {
    for k, v := range hdr {
        if strings.EqualFold(k, key) {
            if s, _ := v.(string); strings.TrimSpace(s) != "" {
                return strings.TrimSpace(s)
            }
        }
    }
    return ""
}

// 写：无则补，且复用已存在的键名（别造第二种写法）
func setWSHeader(hdr map[string]any, key, val string) {
    for k, v := range hdr {
        if strings.EqualFold(k, key) {
            if s, _ := v.(string); strings.TrimSpace(s) != "" { return }
            hdr[k] = val
            return
        }
    }
    hdr[key] = val
}
```

`normalizeTransport` 里把扁平 `host` 折进 `ws-opts.headers` 时同样要这样写 ——
否则同一个 bug 会从另一个入口再犯一次。

### 补值也不能乱补

修键名之后还有个更容易漏的点：**补什么值**。

对 CDN 反代节点，`server` 是伪装域名（`mfa.gov.ua` / `openai.com` /
`cf.0sm.com`），拿它当 Host 去升级 WS 一定 403。正确的值在 `servername`
（`abc.zey.kdns.fr`）。mihomo 自己在 TLS 分支里也是用 Host 头兜底当 SNI：

```go
// adapter/outbound/vless.go:180
serverName := host                                   // host = server 的 IP
if v.option.ServerName != "" {
    serverName = v.option.ServerName
} else if host := wsOpts.Headers.Get("Host"); host != "" {
    serverName = host                                // ← 两者本就该一致
}
```

所以补值顺序是 **`servername` → `sni` → 原域名**，只有订阅两个都没配
（非 CDN 的直连节点）才该退回原域名。

### 验证方式

这条 bug **不会在单元测试里自然暴露**，因为它是「map 顺序随机」这类概率问题。
必须用真实订阅起临时内核实测（`XEHN_LIVE=1`）：

```
# 延迟：修复前 0/6，修复后 20/20（78ms ~ 1952ms）
XEHN_LIVE=1 go test ./subout/ -run TestLiveSubscriptionDelay -v

# 真实流量：连续 10 次强制新建连接，必须 10/10
XEHN_LIVE=1 go test ./subout/ -run TestLiveRealTraffic -v
```

注意「延迟测试通过」不等于「数据能搬」：延迟只证明 WS 握手能过。**能传数据
才算修好**，所以必须跑 `TestLiveRealTraffic`（`DisableKeepAlives: true`，
每次都是全新握手，正好覆盖抽签场景）。

---

## 55. 「连上几分钟后全断」与「只有几兆」：两个都出在自己人手上

标记：`订阅+出口` / `underlying conn is closed` / `CloseAllConnections` / 单流测速

### 55.1 后台换前置把出口隧道掐断了

日志形状（0.2.85 真机）：

```
[psiphon] Psiphon 数据面通道已建立（tun@psiphon.ca），系统 tun 开始转发
[psiphon] 出口 178.128.53.5 (SG)，前置：订阅节点
…（几秒后）
[psiphon] Warning: operate tunnel error: xLqJVS7T: underlying conn is closed
[psiphon] Warning: tunnel failed: xLqJVS7T
[psiphon] Tunnels {"count":0}
```

`underlying conn is closed` 是**我们自己关的**。

0.2.84 在 `probeFrontInBackground`（连上之后跑的「后台带宽实测换前置」）末尾
加了一次 `DELETE /connections`，本意是让「换节点后旧连接别挂在死节点上」。
但出口（赛风 / OpenVPN）的载体**就是一条经 mihomo 建的长连接** ——
一起被清掉，隧道随之 `tunnel failed`。

**规矩**：`CloseAllConnections` 只能用在「还没有隧道连接」的时刻
（出口启动之前）。会话已经连上之后的任何后台优化都不许清连接。

判据很好记：**用户没点任何东西、网络却突然全断，先查有没有人替他清了连接。**

反过来也能用来验证：用户说「切到 WARP 同一节点就正常」，而 WARP 前置不经过
mihomo —— 这就是「清连接」这个动作的特征。

### 55.2 单流 1.5 秒测出来的是 TCP 窗口，不是带宽

日志里这一行是全部答案：

```
[subout] 出口前置：「SG-trojan」已是最快（≈236 KB/s），不用换
```

链路 RTT ≈ 250ms，1.5 秒只够 6 个往返，TCP 还在慢启动的 10→20→40 MSS 上爬，
平均窗口约 50 MSS：

```
50 × 1460 B / 250 ms ≈ 292 KB/s
```

实测 236 KB/s。同一节点多流：

```
1 流    3.4 MB/s  ( 27.8 Mbps)
2 流    6.8 MB/s  ( 55.5 Mbps)
4 流   13.6 MB/s  (111.1 Mbps)
8 流   27.1 MB/s  (221.9 Mbps)
```

**完美线性** —— 单流被窗口钉死，跟节点带宽无关。用它挑前置等于随机挑。

**规矩**：凡是拿来做「关键决策」（选出口前置、判断节点能不能用）的带宽测量，
必须 **多流 + 预热 + 按实际耗时算**。单流短窗口只适合排相对顺序。

三个坑一起记：

1. **必须预热**（≥400ms）。不预热的话建连、首字节、慢启动全算进平均值。
2. **必须按实际耗时算分母**。10 MB 文件在 200 Mbps 上 0.4 秒就读完，
   固定除以 3 秒窗口会把快节点算成慢节点。
3. **预热阶段就读完的流不能判 0**。`time.Since` 在极快链路上会给出 0，
   `el > 0` 判断会失败 —— 结果是「越快越测不出来」。给个 10ms 地板。

### 55.3 测速源会失效，而且失效时「看起来正常」

同一条订阅、同一个节点逐源实测：

| 源 | 结果 |
|---|---|
| `cachefly.cachefly.net/10mb.test` | **HTTP 200，读到 0 字节** |
| `speedtest.tele2.net/10MB.zip` | 超时 |
| `speed.cloudflare.com/__down` | **EOF**（TLS 就被断） |
| `proof.ovh.net/files/10Mb.dat` | 正常，单流 3.4 MB/s |

`downloadBps` 按顺序回退，三个源全 0 → 所有节点 Bps 都是 0 → 排序里等于
「这个节点不能用」。**表面上没报错，实际上整条决策链已经废了。**

**规矩**：测速源列表要定期用真机复核，而且**第一位必须是当前实测可用的那个**。
`TestSpeedURLsPreferWorkingSource` 钉住这一点。

排查手法：`XEHN_LIVE=1 go test ./subout/ -run TestLiveSpeedTargets -v`
会把每个源的 HTTP 状态码和实际字节数打出来。

### 55.4 「下行满速、上行几兆」的排查顺序

先分清「我们慢」还是「链路慢」：

1. 看日志里 `隧道 UDP socket 缓冲 rcv=…KB snd=…KB`（0.2.86 起）。
   snd 很小 = `SetWriteBuffer` 一档都没设上（Android 的 `net.core.wmem_max`
   常常只有 1 MB 上下），而 100 Mbps × 250ms RTT 要在途 3 MB。
2. 在桌面上用 netstack 模式跑 `TestLiveThroughput`。本机实测
   下行 333 Mbps / 上行 145 Mbps —— **上行正常**，说明瓶颈在 Android 的
   fd 模式特有路径，不在加密或 netstack。
3. 已排除的假设（别再重走一遍）：
   - AWG 的 `Jc=6` 垃圾包：只在 `SendHandshakeInitiation` 里发，不在数据路径；
   - 加解密协程数：两者都是 `runtime.NumCPU()`，对称；
   - `deviceBind.BatchSize()` 太小：实测改成 16 后**更慢**（下行 333→200、
     上行 145→112），已回滚；
   - MTU 不一致：日志里 WARP 1280 / OpenVPN 1160 / 赛风 1500，都对。

---

## 56. 0.2.87：「上次成功的协议」被当成「下次优先的协议」

用户现象：WARP 模式无论赛风还是 OpenVPN 出口，刷新节点/测延迟都慢，连上后
下行只有一两兆；而订阅模式测同一批节点能到十几兆。

日志第一句就是答案：

```
[probe] 上游协议：上次 masque 成功，本轮先试它
```

### 56.1 一条记忆带来的锁死

`lastGoodUnderlay` 原本只有一条记忆：谁最后建成上游，下一轮就永远先试谁。
在用户网络里发生过一次「awg 被封、masque 通了」之后，masque 就被钉死在第一顺位，
wg/awg 再没有机会上。同一韩国节点的对照：

| 场景 | 实测 |
|---|---|
| 订阅模式（不经 WARP 上游） | `≈19059 KB/s` |
| WARP 模式（masque 前置） | `≈90 KB/s` |

**212 倍。**

关键认知：`masque` / `masque-h2` 是**用户态 HTTP/3**（QUIC CONNECT-IP，
一包一包封装全在用户态），`wg` / `awg` 是**内核态 WireGuard**。这两类不该对等 ——
masque 的定位是**逃生通道**（wg/awg 被运营封锁时唯一能过的路），不是常规传输。

**规矩**：协议排序里「快协议」和「逃生协议」必须分开对待。逃生协议只在
「用户点名」或「快协议刚失败过」时才能抢首位，且窗口要有保质期
（`fastProtoFailedWindow = 5 分钟`）—— 太长等于永久降级，太短等于白烧 60s+20s。

排序函数的实际输出（单测打印）：

```
masque 成功过但快协议未失败 → [awg wg masque masque-h2]   ← 修复前是 [masque …]
快协议刚失败过              → [masque awg wg masque-h2]
用户选 masque               → [masque awg wg masque-h2]
无记忆                      → [awg wg masque masque-h2]
```

### 56.2 单流测速：量到的是窗口，不是带宽

同一份日志里，同一条 awg 上游出现两个数字：

```
[tunnel] awg 上游 ≈4877 KB/s，达标              ← 多流
[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢）     ← 单流，1 秒窗口
```

差 30 倍。RTT ≈ 250 ms 时，1 秒窗口只够 4 个往返，慢启动还在 10→20→40 MSS 上爬，
单流量到的是 `min(接收窗口, 拥塞窗口) / RTT`：

```
50 × 1460 B / 250 ms ≈ 292 KB/s
```

**这个数字与节点带宽无关**，只与 RTT 有关。拿它做「快慢对比」的结论就是：
`164 KB/s`（实际 39 Mbps）被 `247 KB/s`（实际 2 Mbps）判成「更慢」，于是切过去，
**39 Mbps 换成 2 Mbps**。

**规矩**：量带宽只能用多流（≥4 流 + 预热 + 长窗口）。单流只适合量「通不通」和延迟。
`measureUnderlaySingleBps` 已删除，`TestNoSingleStreamBandwidthProbeInProduction`
扫描生产代码禁止 `speedProbeVia(..., 1, ...)` 复活 —— 这类错误 review 拦不住。

### 56.3 出口就绪后不能再跑「后台测速换前置」

日志里出口**已经连上之后**还有这一行：

```
[subout] 出口前置：后台实测后换成「JP-trojan」（单流 ≈39176 KB/s），原来是「KR-trojan」
```

两个后果：① 这十几秒测速发生在「连接成功」之后，用户感知成「连上很慢」；
② 测速流与出口载体抢同一条前置链路，测完还把 select 组切走，而 OpenVPN / 赛风
的载体长连接仍挂在旧前置上。

代码里原本就写着「出口模式下 rankSubExit 是不跑的（它测速会跟出口抢带宽）」，
是它自己没遵守。

**规矩**：`reselectFrontByBandwidth` 的后台复核启动条件必须含 `egress == ""`。
出口模式仍然选前置，但走出口启动**之前**那条同步路径（那时还没有隧道连接可抢）。
`TestReselectTakesEgress` 做源码扫描，防止这个判据被改回去。

---

## 57. 0.2.87：长任务锁靠 defer 释放 = 界面「点了没反应」

`tryLongTask` 原本是 `TryLock()` + `defer Unlock()`：

```go
if !longTaskMu.TryLock() {
    return nil, errors.New("已有任务在进行")
}
defer longTaskMu.Unlock()
```

解锁完全依赖 goroutine 走到 `defer`。而长任务内部有 `net.LookupIP`、DNS、
底层 socket 等**不响应 ctx 的阻塞调用** —— 一旦卡住，锁永久持有，之后每次点
「刷新节点 / 测延迟」都返回「已有任务在进行」。表现就是「点了没反应」，
只能重启 App。

### 57.1 修法：channel 令牌 + 代数校验 + 三条归还路径

```go
longTaskToken = make(chan struct{}, 1)   // 不再是 sync.Mutex
longTaskState struct{ mu sync.Mutex; heldAt time.Time; gen uint64 }
```

1. **正常释放**：defer 里按代数释放；
2. **ctx 取消即刻归还**：`go func(){ <-ctx.Done(); releaseLongTaskGen(gen) }()`，
   微秒级，不等 goroutine 自己走到 defer；
3. **超阈值强制接管**：持有超过 `longTaskStuckAfter`（90s）就换新代数强行接管。

代数（gen）用来防止「旧 goroutine 的 defer 把新持有者的令牌放掉」——
释放时校验 gen 是否还是自己那一代。

**踩过的坑**：第一版用 `TryLock()` 失败后再 `Lock()`，而 `Lock()` 会**阻塞** ——
`go test` 卡住 20s 后被 SIGTERM。channel 令牌配 `select ... default` 才是非阻塞的。

**另一个坑**：`longTaskStuckAfter` 原来是 `const`，测试没法验证 90 秒逻辑。
改成 `var` 才能注入 50ms 跑通用例。包级全局状态在测试间会互相污染，
`resetLongTaskForTest(t)` + `t.Cleanup` 必须每个用例都调。

---

## 58. 0.2.87：断开后整机断网 —— tun fd 排在 mihomo Shutdown 后面

用户报「点断开或连接失败，显示未连接，但上不了网，只能杀进程」。

`closeTun(sync = false)` 把收尾放进异步协程：

```kotlin
val cleanup = {
    engine?.let { e ->
        runCatching { e.stopSubExit() }      // ← mihomo Shutdown，等所有连接收尾
        runCatching { e.markSubExitStopped() }
    }
    runCatching { p.close() }                // ← fd 关闭排在内核 Stop 之后
}
```

`subout.Stop()` → `executor.Shutdown()` 要等上百条订阅节点连接收尾，日志停在
`Mihomo shutting down` 之后能拖几十秒。**这期间 tun fd 一直开着，
系统 VPN 的 `0.0.0.0/0` 路由仍然有效，所有包被塞进这个没有读者的 tun ——
界面「未连接」，整机断网。**

### 58.1 为什么不能简单调换顺序

「先关 fd 再停内核」会让 sing-tun 对着已关闭的 fd 读，刷一串
`use of closed file`（0.2.84 之前的真机日志里就有）。

### 58.2 修法：看门狗兜底

保持原顺序，但加超时：

```kotlin
cleanupScope.launch {
    val watchdog = launch {
        delay(KERNEL_STOP_WATCHDOG_MS)   // 2 秒
        EngineBridge.note("[vpn] 停内核超过 2000ms 仍未完成，强制关闭 tun fd（否则系统 VPN 残留会让整机断网）")
        runCatching { p.close() }        // close() 幂等
    }
    try { stopKernel() } finally { watchdog.cancel(); runCatching { p.close() } }
}
```

正常运行（内核几毫秒就放手）看门狗不触发，没有日志噪音。

### 58.3 顺带：收尾重复执行

日志里 `[app] 正常退出（服务停止，OpenVPN establish N 次）` **每次成对出现两遍**：
系统撤销授权时 `onRevoke` 和 `onDestroy` 都会调 `shutdown()`。

重复跑 disconnect/closeTun 本身无害（都幂等），但「正常退出」标记是 CrashGuard
判断上次是否正常结束的**唯一依据**，不该被写两次。加 `shuttingDown` 标志收敛。

**排查手法**：日志里同一条 `[app] 正常退出` 连续出现两次，就是这条路径。

---

## 59. 0.2.88：电脑版为什么「不断线」，我们为什么断 —— 逐条比对

用户要求先查工作区电脑版（`D:\work\xhwarp\warp-client`），分析它为何稳定，再决定改什么。
结论是：**我们缺的不是某一个参数，而是四层结构**。逐条对着代码说。

### 59.1 电脑版真正的稳定来源：`health.go` 的数据面守卫

`health.go:24` 那段注释把契约写得很直白：

> the only honest definition of connected is "a real request through the proxy
> completed just now". Everything nearer the tunnel —— a WG handshake, a
> listening mixed port, mihomo answering /version —— is a precondition, never
> proof: an endpoint torn down after connect keeps every sign of life while
> dropping payloads

它的判定是 `checkDataPlane(mixedPort, family)`（`health.go:195`）：**经本地代理端口
发一个真的 HTTPS 请求**，连得通才算活着。周期 `healthInterval = 10s`，
容错 `healthFailLimit = 3`。

关键是 `judgeHealth`（`health.go:175`）这个三态判决：

```go
func judgeHealth(fails int, ok bool) healthVerdict {
	if ok {
		// 一次成功 clears the lot：DNS 抖动、单个 EOF、一次慢响应都不算死
		return healthVerdict{fails: 0, recovered: fails > 0}
	}
	fails++
	if fails < healthFailLimit { return healthVerdict{fails: fails} }
	return healthVerdict{fails: 0, repair: true}
}
```

**一次成功清零全部失败**，三次连续失败才动手。这就是「网页一直能打开」的体感来源：
短暂的抖动不会被当成断线。

### 59.2 我们这边对应的是什么

`engine.go:1330` 的采样器注释已经写对了三件事：

```
3) 只要 tun 还在进出字节（flowed），探测失败就不计数 —— 那是探测包
   被丢（DNS/ICMP/端口被拦都会这样），不是隧道死了。
```

参数：`statsInterval = 2s`、`probeFailLimit = 5`、`probeFlowSlack = 512`。
**窗口上比电脑版更宽松**（5 次 × 2s = 10s vs 3 次 × 10s = 30s，都远比「一秒判死」温和），
而且多了「有流量就不计数」这条电脑版没有的保护。

所以「判死太快」这个假设**不成立**，真机日志也印证：
判死前后 Psiphon 的 `TotalBytesTransferred` 只有 `received: 337941`（330 KB），
`ActiveTunnel: FRONTED-MEEK-OSSH`，`close tunnel ssh error: MeekConn.Read#1129:
meek connection has closed` —— 隧道是真的死了，不是误判。

### 59.3 真正的差距一：恢复动作只有「整条重连」

电脑版分三层修（`health.go:857` 主循环）：

| 会话类型 | 坏在哪 | 电脑版动作 |
|---|---|---|
| 普通 WARP | 端点死 | `repairOnce` → 换缓存里下一个端点，核心里只换 endpoint，**端口不变** |
| Psiphon | underlay 死 | `repairOnce(psiphonMode)` → 换基础端点 + 重启 Psiphon |
| Psiphon | underlay 好、出口死 | `restartPsiphon`（`psiphon_health.go`）→ **同端口重启 sidecar，不碰 underlay** |
| OpenVPN | 中继死 | `repairOpenVPNOnce` → 先换 VPN Gate 中继，全失败才换 WARP 端点 |

我们只有一条路：`WarpVpnService.startWatchdog()` → `invalidateConnect()` →
`e.disconnect()` → `closeTun()` → `delay(600)` → `startConnect(...)`。

**这是整条重建**：关 tun（系统 VPN 消失，所有 App 的连接全断）→ 重连 → 重扫端点
→ 重新握手 → 重新叠出口。日志里一次重连要 30–70 s，而电脑版换端点只需几秒，
且**系统代理端口始终不变**，浏览器不用重连。

`grep -rn "restartPsiphon" engine/ app/` 在 Android 侧**零命中** —— 我们没有
「只重启出口层」这个能力，这是结构性缺失，不是参数问题。

### 59.4 真正的差距二：重连时不排除刚死的端点

`Connect` 里有这段（`engine.go:1568`）：

```go
if prev := e.sess.snapshot(); prev.NeedRecover {
	if wb := e.warpBackendOf(); wb != nil {
		wb.forgetEndpoint(req.Proto)     // ← 按 proto 删 lastGood
	}
	...
}
```

两个问题：

1. **`forgetEndpoint` 按 `proto` 删「上次成功端点」，不保证等于这次实际失败的那个。**
   日志两次都是 `协议=wg`、实际跑的是 masque 上游（`复用已登记的 MASQUE 凭据`），
   而 `rememberEndpoint(req.Proto, sess.Endpoint)` 在 1719 行记的是 req.Proto——
   键能对上，但删掉的是「上次成功的」，不是「刚刚失败的」。
2. **日志里的端点是空的**：`[engine] 自动重连：wg 端点  已从优选缓存移除`
   （`端点 ` 后两个空格）。`prev.Endpoint` 为空说明 `setExit` 没被调到——
   因为取消竞态下 `连接结果到达时会话已结束，丢弃结果并回收隧道` 走了另一条返回。
   端点为空时 `forgetEndpoint` 仍然按 proto 删掉了一个**用户根本没失败过**的端点。

电脑版是显式传 `dead`（`repairOnce(ctx, opts, st.Endpoint, ...)`，`health.go:411`），
并且只在「核心进程还活着」时才标记死亡（`health.go:457`）：

```go
coreWasAlive := perr == nil && prev.CorePID > 0 && processAlive(prev.CorePID)
if coreWasAlive {
    markEndpointDead(opts, ce)     // 核心死了就不是端点的错
} else {
    logf("核心进程已消失（非端点问题），不淘汰 " + dead)
}
```

这条判断我们完全没有。

### 59.5 真正的差距三：快协议 60s 预算 + 5 分钟失败记忆 = 长期挂在 masque

日志（161513）里 awg/wg 的失败模式高度一致：

```
[psiphon] 候选端点 29 个 × 端口 [2408 500 1701 4500]（awg），预算 45s
[psiphon] 地区测速上游 awg 失败：在 45s 内没有找到可用端点
          （最后一个错误：8.39.125.83:2408 握手成功但数据面不通）
[psiphon] 地区测速上游换 wg 再试…          ← 又 20s
[psiphon] 地区测速上游 wg 失败：在 20s 内没有找到可用端点
[psiphon] 地区测速上游换 masque 再试…
```

单个 awg 端点「握手成功但数据面不通」= 白烧 **45s**；加上 wg 的 20s，
一次决策要 **65s 才轮到 masque**。这正是用户说的「刷新节点、测延迟特别慢，
还报端点失败无效」。

而一旦失败，`fastProtoFailedWindow = 5 * time.Minute`（`openvpn.go:826`）内
后续每条路径都会先试 masque：

```
[vpngate] 抓取上游：awg 刚失败过，这轮先试 masque（稍后会再试 awg）
[probe]   上游协议：awg 刚失败过，这轮先试 masque（省时间，稍后会再试 awg）
```

用户观察到的「它还是用 masque 端点当前置」就是这个窗口。**注释里 821 行
已经写明「太长：换了网络还一直不试 wg/awg，等于永久降级到 masque（就是本次的
bug）」** —— 上一轮已经从 30 分钟收到 5 分钟，但 5 分钟对「刷新 → 测延迟 → 测速
→ 连接」这一串连续操作来说，仍然覆盖了全过程。

根因不在窗口长度，在 **awg 单端点判定太慢**：45s 预算 × 29 个候选，
只要前几个都是「握手成功、数据面不通」，就必然吃满预算。

### 59.6 真正的差距四：电脑版的任务根本没有「串行长任务抢全局状态」

电脑版每个动作是独立进程（`guard` 子进程、`connect` 进程），状态在 `state.json`。
互斥靠 `health-owner` 文件（`health.go:102` `claimHealthOwner`，O_EXCL + pid 存活校验）。

我们把 mihomo / OpenVPN 泵 / Psiphon 全放在 App 同一个进程里，共享
`tunFD` / `tn` / `outer` / `masqueNest` 这些全局指针。于是「地区测延迟 → 刷新节点
→ 节点测速 → 连接」这几条长任务必须靠 `ResetTransient()` 手工清场
（本轮已补三处，第 59.7）。

### 59.7 本轮据此做的三处修改（都有真机日志依据）

| 修改 | 依据 |
|---|---|
| `psiphon.go` 连接路径 `DisableTactics=true` + 3 条 OSSH | 日本失败那次 `ActiveTunnel: FRONTED-MEEK-OSSH`、传输 330 KB；新加坡成功那次 `ActiveTunnel: SSH`、传输 46.3 MB。**140 倍** |
| `RefreshVPNGateNodes` / `TestOpenVPNNodes` / `ProbePsiphonRegions` 补 `warp.ResetTransient()` | 连续跑三条路径后 awg 18 次里 16 次「握手成功、数据面不通」（89%），每条白烧 30–70s |
| `NodeProbeStore` 加 `sub|` / `warp|` 前缀 | 同一节点两条链路速度差一个数量级：`kr-14.54.110.94` WARP ≈239 KB/s vs 订阅 ≈129 KB/s；`kr-222.106.62.185` WARP ≈59 vs 订阅 ≈287（有反向） |

**关于 `DisableTactics` 与电脑版的分歧，必须记清楚**：电脑版 `psiphon.go:201`
反而是「config 有就不覆盖」：

```go
// Respect the base config's own protocol list when it has one; only fall back
// to the V1 TCP set when it does not.
if _, ok := cfg["LimitTunnelProtocols"]; !ok {
	cfg["LimitTunnelProtocols"] = append([]string(nil), psiphonV1Protocols...)
}
```

它不设 `DisableTactics`。两者的差别在于**我们这份 client.config 自带 8 条含 4 条
MEEK**，而电脑版注释假设的是「config 里那条列表是可信的」。tactics 一旦下发
（`LimitTunnelProtocolsProbability` 默认 1.0，`controller.go:2696`
`Initial- and LimitTunnelProtocols may be set by tactics`），
`config.makeConfigParameters()`（`config.go:2651`）塞进去的列表会被 tactics 覆盖，
MEEK 重新回到候选池 —— 这就是日本那次挑到 `FRONTED-MEEK-OSSH` 的路径。

### 59.8 还没改、需要下个版本验证的（用户要求先只修这五个问题）

1. **增量热切换端点**：把「关 tun + 整条重连」换成「只换 WARP 端点，tun 不动」。
   这是电脑版秒级恢复的核心，也是 30–70s 重连耗时的唯一解。改动面大（要动
   `WarpVpnService` 的 tun 生命周期），必须单独一轮 + 真机验证。
2. **`restartPsiphon` 等价能力**：underlay 正常时只重启出口层，不碰 tun。
3. **`probeFailLimit` 是否该按会话类型分**：现在是全局 5，Psiphon 出口
   （tunnel-core 自己不重试那条 packet tunnel 通道）也许该更快触发。
4. **awg 单端点「数据面不通」的加速**：45s 预算 × 29 候选是慢的直接原因。
   可以考虑「连续 N 个端点同样错因就提前跳出」，但要防止误杀慢网。

**排查手法**：下次再看到「刷新/测延迟只出 masque」，先 `grep "刚失败过"` 日志，
确认是不是 5 分钟窗口；再数 `握手成功但数据面不通` 出现过几次 —— 超过 5 次
基本就是吃满预算了。

---

## 60. 0.2.89：OpenVPN 出口「用一会儿就断网、上下行 0、日志静止」

用户 2026-11-29 18:20 的日志（`xhwarp-log-20261129-182031.txt`）和 18:47 的补充
日志（`xhwarp-log-20261129-184712.txt`），两份都是**出口 = OpenVPN**。

### 60.1 现象被「测速」这个说法带偏了

用户最初说「测速一般就断网」，我先去查测速路径（`testOpenVPNNodes` →
`subFrontSocks` → 已连接时复用订阅前置），发现它**不重载内核**，20 条
`Closing outdated proxy` 也只是 mihomo 的 GC finalizer 噪声（旧配置对象被回收），
不是配置替换。差点改错地方。

用户随后自己澄清：「跟这个关系不大，不测速，过一会也是断网」，并且补了一句
**「不知是订阅模式，warp 模式也有同样问题」**。这句话直接把范围砍到只剩一个：
**两种模式的共同点只有 OpenVPN 出口**。mihomo、订阅节点、订阅链路全部排除。

### 60.2 日志里的决定性证据

两次连接（订阅模式）都是同一个形状，中间**一行错误都没有**：

```
[session] connecting -> connected
[engine] 本进程的 socket 不进隧道：延迟探测不参与健康判断，只用隧道流量
[subout] 出口信息：211.248.145.162 (KR)（出口隧道实测，不是前置节点）
[mihomo] Closing outdated proxy [...] ×20            ← GC 噪声，不是原因
[app] 正常退出（服务停止，OpenVPN establish 1 次）    ← 用户手点断开
```

WARP 模式那次更清楚（日志 980–1000 行）：连上后引擎测到
`[vpn] 出口实测速度 ≈1.3 MB/s`（**数据面当时是通的**），紧接着三个出口查询
全部 `context deadline exceeded`，然后用户断开。

关键点：**没有任何 `连续 N 次探测失败`、没有 `出口已不可达`、没有 `needRecover`**。
健康守护根本没说话 —— 它不是「判断错了」，而是**压根没判断**。

### 60.3 根因：OpenVPN 客户端没有「死对端检测」

`engine/warp/openvpn.go` 的 `openvpnExit` 起 3 条泵（上行 / 下行 / 保活 ping），
每条都是这个形状：

```go
go func() {
	defer e.wg.Done()
	defer e.close()
	for {
		pkt, err := e.client.ReadIPPacket(pumpCtx)
		if err != nil { return }        // ← 只有「返回错误」这一种出口
		...
	}
}()
```

而 `third_party/mihomo/openvpn/mux.go` 的 `read()` 在没数据时**永久阻塞**，
`grep SetReadDeadline third_party/mihomo/openvpn/mux.go` 零命中 —— 这条路径
**没有任何读超时**。

于是对端静默丢包（NAT 映射被回收、节点侧限速掐流、中间设备丢状态）时：

1. `ReadIPPacket` 永远阻塞，不返回、不报错；
2. 保活 ping 照发，写进内核 socket 也照样"成功"（数据进了黑洞）；
3. 三条泵全部活着，`e.close()` 不会执行；
4. `Session.Counters()` 继续返回 `s.ovpn.counters()`，数值不再增长 → 首页 0；
5. 会话状态仍是 `connected` → 界面显示"已连接"；
6. 日志里一个字都没有 → **就是用户说的「日志挺在那里不动」**。

**缺的那一环本该是 OpenVPN 的 `ping-restart`。** 客户端里有：

```go
func (c *Client) SinceReceive() time.Duration   // client.go:1120
```

但 `grep -rn "SinceReceive" .` 在**整个项目只有定义那一行，零调用**。
`ParseOpenVPNConfig` 解析出来的 `ping-restart` 也只是塞进 `ClientConfig`
（`openvpn.go:210`），内核从未执行它。

### 60.4 还有一层：健康守护在出口模式下是空的

即使数据面死了，`engine.startStats` 也不一定能发现：

```go
hostProbe := throughVPN && warp.HostStackProbeInTunnel()
...
if hostProbe && now.Sub(started) >= probeGrace {   // ← 整段判定被这个条件包住
```

用户日志里明写 `宿主栈没被路由进隧道`（OpenVPN 建 tun 时进程被
`addDisallowedApplication` 排除），于是 `hostProbe=false`，**探活整段跳过**，
只剩「数据面失败回执」这一条路。

而 `Session.DataPlaneFailReason()` 当时写的是：

```go
if s == nil || s.psiphon == nil {
	return ""        // ← 只认赛风，OpenVPN 永远是空
}
```

两条路同时断：探测被 `hostProbe` 挡住，回执只认 psiphon。**出口模式（赛风
除外）等于没有健康守护。**

### 60.5 修法（只动这一件事）

| 改动 | 文件 | 作用 |
|---|---|---|
| 新增 `openvpnSilentLimit = 60s`（6 个保活周期） | `warp/openvpn.go` | 静默多久判死 |
| 新增第 4 条泵：对端静默看门狗 | `warp/openvpn.go` | 用 `client.SinceReceive()` 补上 ping-restart |
| 三条泵退出时 `setFail(...)` 记原因 | `warp/openvpn.go` | 死因可查，不再是静默 return |
| `DataPlaneFailReason` 增加 OpenVPN 分支 | `warp/probe.go` | 把死因透给引擎 |
| 引擎日志文案改成通用（不再只说赛风） | `engine.go` | 两种出口共用一条判定 |

`engine.startStats` 里已有的那段逻辑会自动接上（它每 2s 调
`wb.DataPlaneFailReason()`，非空就 `markNeedsRecover()`，看门狗随即重连），
所以**没有改判定逻辑，只补了数据来源**。

**必须用 `client.SinceReceive()` 而不是自己记「最后一次收到 IP 包」**：
`ReadIPPacket` 内部会把对端的 ping 吃掉（`if IsPingPacket(plain) { continue }`），
而 `markReceive()` 在丢掉 ping **之前**执行（`client.go:821`）。自己记时间会
把「挂着 VPN 不操作、服务器只发 ping」的健康隧道判死。

### 60.6 为什么阈值是 60s 而不是更短

- 移动网络切基站 / 进电梯典型丢包 10–30s，取 30s 以内会**误杀好隧道**，
  而安卓一次重连 30–70s，比断流本身更难用；
- OpenVPN 官方 `ping-restart` 默认 120s，用户等不了；
- 60s = 6 个 10s 保活周期，丢 6 个连续 ping 已经不是抖动。

测试里锁死了这两条：`TestOpenVPNSilentLimitIsSixKeepalives`（等于 60s 且等于
6×keepalive）与 `TestSilentLimitCoversMobileHandover`（必须 > 30s）。

### 60.7 这次没有改的（按用户「只修这一个问题」的要求）

1. **`hostProbe=false` 时探活整段跳过** —— 这是结构性问题，要改成「出口模式下
   用隧道内探针代替宿主探针」，改动面比本 bug 大，留到下一轮单独验证。
2. **`openvpnExit.counters()` 的方向疑似颠倒**（`tx` 实际是「写进 tun = 下载」，
   而 `Session.Counters` 的约定是 `tx = 上传`）。这是既存行为、不是本 bug 的
   根因，动了会让首页数字变化但无法验证，等有对照数据再说。
3. 分层修复（只重启出口、不动 tun）—— 见第 59.8 节，仍是下一版的事。

**排查手法**：下次再遇到「已连接但打不开网页」，先在日志里搜
`出口数据面已失效`。有这一行就是本机制抓到了（带具体死因）；没有这一行而
`connected` 之后直接静止，说明静默时间还没到 60s 或者泵根本没起来。



---

## 61. 0.2.90：把上一轮「发现了但没修」的两项修掉，并禁止自动换前置

这一节是第 60.7 节的结转。三件事：用户要求禁止自动切换节点；把 60.7 里的
第 1、2 项修掉；顺带查清「电脑版为什么没遇到反复断线」。

### 61.1 先纠正一个误判：日志里并没有发生「自动切换前置」

用户说「它在反复地跳节点」，但在 `xhwarp-log-20261129-211807.txt` 里：

```
$ grep -c "换前置\|换节点"   → 0
```

4 次连接，每次都只有这一行：

```
[subout] 出口前置：没有可用的下载测速记录（候选 20 个），按延迟排的第一个「HK-trojan」先用
```

`rotateSubFront`（失败换前置）没跑过，`probeFrontInBackground`（后台测完换）也没
跑过 —— 因为没有历史测速缓存，`highestBpsNode` 返回空。

那「跳节点」是什么？是**同一条出口被反复重连**：

```
560 [subout] 出口信息：122.21.44.249 (JP)（出口隧道实测，不是前置节点）
582 [engine] 出口数据面已失效：上行写进节点失败（EOF）
584 [vpn] 出口长时间无数据，自动重连（第 1 次）
```

**教训**：用户的描述是**体验**（「在跳节点」），不是**机制**。不能拿体验当机制去
改代码；要先去日志里找机制，找不到机制就先回答「没有发生这件事」，再解释体验
从哪来。这次如果直接照着「有自动切换」去删代码，会把一个真问题（反复重连）留在
原地。

不过用户的要求本身仍然成立并且已经执行：自动切换这套设计是风险，即使这次没触发。

### 61.2 电脑版为什么没遇到：少了一层 `checkDataPlane`

`warp-client/health.go`：

```go
func judgeHealth(fails int, ok bool) healthVerdict {
	if ok {
		return healthVerdict{fails: 0, recovered: fails > 0}   // 一次成功清零全部
	}
	fails++
	if fails < healthFailLimit {          // 3
		return healthVerdict{fails: fails} // 只记，不动会话
	}
	return healthVerdict{fails: 0, repair: true}
}
```

它判断出口死活的依据是 `checkDataPlane(mixedPort)` —— **经本地 mixed-port 发一次
真实 HTTPS 请求**。这条路和用户流量完全同一条：`mixed-port → mihomo → 前置 →
出口 → 目标`。

Android 侧的链条是：

1. 订阅模式必须让 mihomo 直连节点，于是 `addDisallowedApplication` 把自身排除出 VPN；
2. `warp.HostStackProbeInTunnel()` 为假 → `hostProbe = false`；
3. `engine.startStats` 的健康判定整段被 `if hostProbe && now.Sub(started) >= probeGrace`
   包住 → **一次都不跑**；
4. 出口模式只剩 `DataPlaneFailReason()`（泵自己报错）；
5. 0.2.89 拿到这个回执就**立刻** `markNeedsRecover()`。

对照表：

| | 电脑版 | Android 0.2.89 |
|---|---|---|
| 判据 | 经 mixed-port 真实请求 | 泵是否报错 |
| 抖动容忍 | 一次成功清零全部失败 | 无（一次报错即断） |
| 动手门槛 | 连续 3 次 | 1 次 |
| 出口断流但泵未报错 | 探测会发现 | **永远发现不了** |

这就是「同一批节点、同一台机器，电脑版稳、手机版反复断」的完整解释。

### 61.3 EOF 的方向：`currentError()` 返回的是已存的读错误

`mux.write()`（`third_party/mihomo/openvpn/mux.go:129`）第一句：

```go
if err := m.currentError(); err != nil {
	return err
}
```

`currentError()` → `terminalError()` → 返回 `m.closeErr`。而 `closeErr` 只有两个
写入点：

- `Run()` 读到错误 → `closeWithReadError(err)` ← **物理读侧**
- `write()` 里自己的 ctx 取消 / 写失败 → `closeWithError(err)`

`Run()` 是唯一的物理读者（注释写明 "Run is the sole physical reader"）。
所以只要看到 `EOF`（不是 `use of closed network connection`），基本可以判定是
**读侧先收到 EOF** —— 对端（前置节点或 mihomo）关掉了这条 TCP 流。

原来写「上行写进节点失败（EOF）」，会让人去查「SOCKS 出口写不进去」「订阅节点
质量差」——方向完全错了。现在这条日志是：

```
与节点的连接已被对端关闭（读侧先出错，mux 已停：EOF）
```

**排查手法**：以后看到这条，不要查出口节点质量，要查「谁关了那条长连接」。
如果错误是 `net.ErrClosed` 而不是 `EOF`，那才是我们自己关的。

### 61.4 counters 方向：注释与代码对调，导致首页上下行报反

字段注释原写：

```go
txBytes atomic.Uint64 // 写进 tun 的字节 = 从节点收下来的
rxBytes atomic.Uint64 // 从 tun 读出的字节 = 发往节点的
```

实际累加点：

- `e.rxBytes.Add(uint64(n))` 在 `e.file.Read(buf)`（**从 tun 读出**）之后；
- `e.txBytes.Add(uint64(len(pkt)))` 在 `e.file.Write(pkt)`（**写进 tun**）之后。

即：**注释写反了，代码是对的**。而 `counters()` 按字段顺序
`return e.txBytes, e.rxBytes`，外部约定是 `tx=上传、rx=下载`，于是返回的
`(tx, rx)` 实际含义是 `(上传, 下载)` —— 名字对，但被注释误导的人会以为要对调，
一改就把数字整个报反。

这里踩过一个坑：修的时候先按「注释是对的」去对调 `counters()`，写完 5 个用例
才发现是自己把方向搞反了 —— 用例直接把矛盾暴露出来（`tx=2222, 期望 1111`）。
**这就是「先写用例再改实现」的价值：它挡住了我自己的错误推断。**

现在的口径（四处一致，看 `docs` 与 `openvpn.go` 的注释）：

```
tx = 从 tun 读出 = 手机上传
rx = 写进 tun   = 手机下载
```

### 61.5 出口模式的两条判据，分工必须清楚

改完之后出口模式有三条判据，各管一段，**不要合并**：

| 判据 | 触发时间 | 能发现什么 | 不能发现什么 |
|---|---|---|---|
| `DataPlaneFailReason` | 泵报错后 ≤4s（2 轮确认） | 泵退出、对端关闭（EOF） | 泵静默卡死 |
| `probeEgressHealth` | 每 8s，连续 3 次 ≈ 24s | 端到端不能出网（含泵静默） | 单次抖动（会被下次成功清零） |
| 零流量兜底 | 30s | 连保活都没回包 | 用户没在用 vs 出口死了 |

**为什么不能只用 `SubExitDelay`**：它打的是
`/proxies/订阅出口/delay`，测的是**前置订阅节点**经 mihomo 的延迟。出口
（OpenVPN 隧道）断流时，这条请求照样正常返回 —— 拿它当出口健康判据是假阴性，
会把死出口判成活。

**为什么不能只用宿主探针**：出口模式下进程被排除出 VPN，`warp.ProbeLatency` 走
物理网卡直连，墙内 1.1.1.1 必超时（0.2.74 的老坑），会把健康出口判死。

### 61.6 仍然没解决的：EOF 的源头

已排除 8 项（见 `docs/release-0.2.90.md` 的表格），包括最像的「配置热重载」
（`Start initial configuration` 7 次逐次对应连接动作，连上之后无新内核）和
「`egressCancel()` 掐包泵」（`startPump` 三处都是 `context.Background()`）。

下一步该做的取证：在 `mux.closeWithErrorMode` 里 `debug.Stack()` 打一次调用栈
（只打第一次，避免刷屏），跑一次真机复现，就能确定是 `Run()` 的读错误还是
`write()` 的 ctx 取消分支先动手。**这条留到下一轮，因为需要真机复现才有意义。**

---

## 62. 0.2.91：adb 直接读真机日志打通，一次抓出两个真 bug

这一节的价值不在「修了什么」，而在**取证方式变了**：以前每一轮都要用户点
「分享日志」再导文件出来，一轮几分钟；现在是 `adb logcat -s XEHN:I` 直接抓，
断开的瞬间就能拿到现场。**先说通道，再说从通道里看到的东西。**

### 62.1 为什么之前读不到真机日志

三重限制同时存在，少一个都不行：

| 限制 | 表现 |
|---|---|
| 设备无 root | `su: inaccessible or not found` |
| release 包不是 debuggable | `run-as: package not debuggable: com.xiaohe.vpn` |
| 日志写在私有目录 | `filesDir/logs/vpn.log`，`/data/data/...` 直接 `Permission denied` |

注意 `adb shell ls /sdcard/Android/data/` 是**能读的**（shell 在 `ext_data_rw`
组里），所以 `externalFilesDir` 那条路本来可行；但改存储位置会动到
`VpnLog` 的既有约定（`filesDir/logs/vpn.log`、重装才消失、用户手动清空才删），
不值得为一个调试便利去改。**选的是旁路镜像**：`VpnLog.append` 里加一行
`Log.i("XEHN", line)`，文件仍是权威来源，logcat 只是影子。

顺带一个坑：`logcat` 单条消息上限约 4 KB，超了**静默截断**（不报错）。
崩溃堆栈那种长行要按 3000 字符切块，否则尾巴丢得无声无息。

### 62.2 bug 一：`counters()` 上下行报反（真机数据钉死的）

0.2.91 的失败行带上了现场三要素，第一次抓到就露馅了：

```
已存活 3m25s，上行 10396840 B，下行 1517181 B
```

**只是浏览网页，上行不可能比下行大 6.8 倍。** 四次断开全是这个形状
（2.0 MB / 0.96 MB、10.4 MB / 1.5 MB、109 KB / 62 KB、1.54 MB / 263 KB）。

根因在累加点，字段名与`Session.Counters` 的对外口径正好相反：

| 位置 | 物理事实 | 累加到 | 对外应该是 |
|---|---|---|---|
| `e.file.Read(buf)` 之后 | 从 tun 读出 = 手机发出的包 | `e.rxBytes` | **上传** |
| `e.file.Write(pkt)` 之后 | 写进 tun = 节点发回的包 | `e.txBytes` | **下载** |

所以 `counters()` 必须 `return e.rxBytes.Load(), e.txBytes.Load()`。
0.2.89 与 0.2.90 都是 `return e.txBytes, e.rxBytes` —— **一行代码没改过**
（`git log -S` 可查），0.2.90 那次所谓「修复方向」只改了字段注释。

### 62.3 我自己在 0.2.90 犯的错：同义反复的用例

0.2.90 我写了 `openvpn_counters_test.go`，还断言「字段注释必须说清方向」。
它一路是绿的，因为**拿自己的假设验证自己**：

```go
e.txBytes.Store(upBytes)   // 注释说 txBytes 是上传，于是当上传赋值
tx, rx := e.counters()     // 断言 tx == upBytes → 恒成立
```

只要注释和代码自洽，这组用例就永远通过，无论方向对不对。
**判据必须站在物理事实上**（tun 的读写方向是客观的），不能站在字段注释上。
新版用例按真实语义赋值：`rxBytes.Store(上传量)`、`txBytes.Store(下载量)`，
方向反了立刻红。另外加一条结构断言钉住 `return e.rxBytes.Load(), e.txBytes.Load()`。

**通用教训**：一个用例如果只是「把被测代码的假设抄进断言」，它的绿色没有信息量。

### 62.4 bug 二：出口探测测的是前置节点，不是出口

0.2.90 给 `probeEgressHealth` 写的注释声称探测路径是：

```
经 mixed-port → mihomo → 前置订阅节点 → OpenVPN/赛风出口 → 目标
```

真机日志否掉了后半段。121 条探测请求，**全部**是：

```
[mihomo] [TCP] 127.0.0.1:43xxx --> ipinfo.io:443 match Match using 订阅出口[HK-vless]
[mihomo] [TCP] 127.0.0.1:43xxx --> www.cloudflare.com:443 match Match using 订阅出口[HK-vless]
```

`订阅出口` 就是**前置订阅节点本身**。mihomo 的 `MATCH` 规则把它送到
`订阅出口[HK-vless]`，探测流量在前置节点就出网了，**一个字节都没经过
OpenVPN 出口**。

后果：OpenVPN 出口断流时这条探测照常成功 → `egressProbeFails` 一直被清零 →
**出口死了但体检显示健康**。所以四次断开全靠 `DataPlaneFailReason` 这条
失败回执发现（延迟 ≤4s，这次够快），探测那 24 秒判定线是空的。

`docs/pitfalls.md` 61.5 那张表里「`probeEgressHealth` 能发现端到端不能出网」
这一行，**对出口模式不成立**，得改成「只证明前置节点活着」。

**正确做法只能走 tun**：出口模式下 tun 里的流量才会被前面的路由规则抓进
OpenVPN 出口。这与 61.5 已经记下的「出口模式下唯一可用的判据是数据面失败
回执，不是探针」是同一个结论 —— 0.2.90 想用探针绕过它，没绕过去。

### 62.5 四个数据点：断开是随机间隔，且不是静默

```
断开①  存活 2m22s  up 2.0MB  down 0.96MB  距上次收包 0s   EOF
断开②  存活 3m25s  up 10.4MB down 1.52MB  距上次收包 0s   unexpected EOF
断开③  存活 29s    up 109KB  down 62KB    距上次收包 5s   EOF
断开④  存活 1m0s   up 1.54MB down 263KB   距上次收包 2s   EOF
```

三点结论：

1. **不是静默看门狗**（`openvpnSilentLimit` = 60s）。三处 `距上次收到包` 是
   0–5s，对端是在正常收发的过程中直接把流掐了，不是不理我们。
2. **间隔随机**（29s ~ 3m25s），不是定时的会话过期，也不是「用满某个时长就断」。
3. **前置节点一直是同一个** `HK-vless`，出口节点一直是同一个
   `KR家宽01 183.102.165.228:995`（4/4 次）。用户担心的「自动换节点导致跳」
   **这次没发生** —— 0.2.90 删掉自动换前置的改动生效了。

`unexpected EOF`（②）是 `io.ReadFull` 读到半个长度前缀就断了，比干净的 EOF
更像**中间设备强拆连接**；干净 EOF 则像对端主动 FIN。

### 62.6 下一步：三个候选，都还没验证

按可能性排序，**都未证实，不要当结论用**：

| 候选 | 为什么像 | 怎么验 |
|---|---|---|
| 同一证书重复登录，节点踢旧会话 | 四次断开前都有探测/测速活动；用同一份证书再握手一次，OpenVPN 服务端通常只留一条会话 | 在测速日志里加「正在测的节点 == 当前出口节点」标记，抓一次现场 |
| 前置 `HK-vless`（VLESS over TCP）被中间设备掐长连接 | `unexpected EOF` 的位置是长度前缀；稳定跑 30s~3min 后断，符合大流量连接被识别 | 换成 trojan/其他协议的前置节点做对照实验 |
| 节点侧 idle/session 策略 | 断开与流量无关（29s 到 3m25s 都有） | 同上，换节点对照 |

### 62.6.1 已排除：「连接后后台自动测速」

`warpbackend.go:1842` 那句文案「连接后后台自动测速补缓存」是**假的**，
没有对应实现。真正会跑测速的只有 `EngineBridge.refreshSubNodeCacheIfStale`，
而它开头就有：

```kotlin
if (state.value.isBusy || state.value.isConnected) return   // 连接中/已连接时不动缓存
```

手动「立即更新节点缓存」同样被 `请先断开连接` 拦住。所以**连接状态下不存在
后台测速**，这条候选排除。

### 62.6.2 已排除：探测频率导致断开

四次断开前紧邻的都是探测批次（`ipinfo.io` / `ip-api.com` /
`www.cloudflare.com` 三件套），看着像元凶，但时间上不成立：探测是**每 8 秒
一批**（`egressProbeEvery`），而断开间隔是 29s / 1m0s / 2m22s / 3m25s 随机分布。
如果是探测踢的，应该每 8 秒附近就断一次。

而且探测**走 `订阅出口[HK-vless]`**（见 62.4），根本不碰 OpenVPN 出口那条
TCP，没有能力踢掉它。

### 62.6.3 取证手段：`isCurrentEgress`

为了让「是否重复登录」变成可观测事实，`warpbackend.go` 加了
`isCurrentEgress(id)`，在后台测速的两处（握手前、测速后）各记一行：

```
[测速] 注意：正在测的节点「xxx」就是当前 OpenVPN 出口 —— 这一步会用同一份证书再握手一次，可能踢掉正在用的会话
[测速] 上面这个节点是当前出口：测速结束（<nil>，123456 B/s），若随后出现 EOF 应与这次重复登录有关
```

**只记录、不改行为**（用户明确要求先验证再动手）。判定口径：`openvpnIDs`
是「本次连接可尝试的候选，按顺序」，第一个即当前出口；为防漏报，候选里的
其它节点以及 `openvpnLabel` 也算命中 —— 第一个失败会退到第二个，那时它就成了
出口，宁可多报一行也不漏。

下次真机复现时，只要断开前出现过这两行之一，就说明确实二次登录了，
才值得去改「测速跳过当前出口」。

### 62.7 「比电脑版慢太多」还没动

日志里没有任何测速读数，`暂无已测节点缓存` 出现 4/4 次，**没有任何吞吐证据**。
按规矩「所有修复都要有依据」，这一项等真机对照数据，不猜着改。

另外必须先分清两件事：**每次断开重连是 30–70 秒完全不可用**，用户体感的
「慢」很可能一半来自这里，而不是带宽本身。先修断开，再谈带宽，顺序不能反。

---

## 63. 0.2.91 第二轮：8 次断开都有统计数据了，指向自研 mux 而非节点

用户说「韩国节点一直能用没断，换日本才反复断」。日志否掉了这个印象，而且
这一轮的数据比上一轮完整得多（每条都带存活时长 + 上下行字节 + 静默秒数）。

### 63.1 事实：韩国也断，而且断得更多

| 存活 | 上传 KB | 下载 KB | 静默 | 错误 | 出口 |
|---|---|---|---|---|---|
| 1m43s | 1615 | 10759 | 0s | EOF | KR |
| 1m16s | 1989 | 18258 | 0s | EOF | KR |
| 58s | 773 | 4947 | 0s | EOF | KR |
| 1m4s | 875 | 4512 | 3s | EOF | KR |
| 59s | 1024 | 4725 | 0s | EOF | KR |
| 0s | 1 | 0 | 0s | EOF | KR |
| 2m1s | 1722 | 6175 | 0s | unexpected EOF | JP |
| 57s | 1586 | 17728 | 0s | unexpected EOF | JP |

KR 6 次、JP 2 次，**总共 8 次**。用户没感觉到，是因为每次重连只要 5–8 秒，
而每次重连后的「隧道内验证」都通过、网页能继续开 —— 断的那一下就表现成「卡了
一下」。其中 `0s / 1 KB` 那条说明有一条连接握手成功、建完 tun 立刻就断了。

**结论：不是日本节点的问题，换节点只是碰巧。**

### 63.2 这一轮新增的排除项

**「同一证书重复登录」正式排除**：0.2.91 加的 `[测速]` 取证标记（见 62.6.3）
全程**一条都没输出**，说明测速从没测到当前出口节点。

**「探测踢掉连接」再次确认排除**：断开前一秒的日志是
`[TCP] --> ipinfo.io:443 using 订阅出口[HK-trojan]`，探测刚成功、3 秒后出口就
断了；而且探测走 `订阅出口`，与 OpenVPN 出口那条 TCP 无关。

**前置节点与出口节点全程没变**：前置 10/10 都是 `HK-trojan`，出口 6 次 KR
+ 2 次 JP。0.2.90 禁止自动换前置的改动是生效的。

### 63.3 方向修复确认生效

`上传 1615 KB / 下载 10759 KB` —— 下载终于大于上传了。0.2.90 之前是反的
（`上行 10396840 B，下行 1517181 B`）。62.2 那个 counters 修复是对的。

### 63.4 真正的吞吐数据（第一次有）

按「总字节 ÷ 存活时间」粗算：

| 存活 | 合计 KB/s |
|---|---|
| 1m43s | 120 |
| 1m16s | 266 |
| 58s | 99 |
| 1m4s | 84 |
| 59s | 97 |
| 2m1s | 65 |
| 57s | 339 |

**平均 153 KB/s ≈ 1.2 Mbps，最高 339 KB/s。** 这就是用户说的「慢」的量化值。

### 63.5 与电脑版的根本差异：不是参数，是架构

用户要求「分析电脑版，不要一直改手机在瞎猜」。逐项比对的结果：

| | 电脑版 | 手机版 |
|---|---|---|
| OpenVPN 出口实现 | **mihomo 原生 `type: openvpn` outbound** | 自研 OpenVPN 客户端（`third_party/mihomo/openvpn`） |
| 链路形态 | 内核内建 outbound + `dialer-proxy`，全在 mihomo 里 | 自研客户端 → 本地 SOCKS(1080) → mihomo → 前置节点 → 节点 |
| 多一跳 | 无 | **有**：自研 mux 这一层 |
| `ping` / `ping-restart` | 作为 outbound 参数交给 mihomo 处理 | **只解析、只校验，从未执行** |
| 连接生命周期 | mihomo outbound 管理 | 我们自己写的 4 条 goroutine 包泵 |

**手机端只 vendor 了 mihomo 的 `openvpn` 包（客户端协议实现），没有
`adapter/outbound` 那一层**（`ls third_party/mihomo/` 只有 `common` 和
`openvpn`）。电脑版的稳定性来自 mihomo 主程序的 outbound 实现，而我们用的是
自己拼的 mux —— **稳定性完全取决于自研代码的质量，不能拿「电脑版也这样」来解释。**

代码确认（`third_party/mihomo/openvpn/config.go`）：

```go
PingInterval  time.Duration   // 只有声明 + 负数校验（config.go:323），零执行点
PingRestart   time.Duration   // 只有声明 + 负数校验（config.go:326），零执行点
```

`grep -rn "PingInterval" *.go` 只有三行：声明、校验、赋值。
**保活只能靠 `warp/openvpn.go` 里我们自己写的 ticker + `WritePing`。**

### 63.6 已排除的两个「看起来很像」的点

**① ping 包不合规？—— 排除。** `data.go:33` 的 `openVPNPingPacket` 是
明文 16 字节 `PING_STRING`（与上游 OpenVPN 一致），`writeDataPacket` 里
`outbound.Encrypt(packet)` **每次都重新加密**，不是硬编码密文。

**② `peer-id` 缺失导致性能差？—— 部分成立，但不是断开主因。**
日志里每次都是 `peer-id 16777215`（= `0xFFFFFF` = `PeerIDUnset`），说明这个
TCP 节点不支持 peer-id，走 `PDataV1` 头部格式。这只影响每包 3 字节头部，
**解释不了「60–120 秒后被 FIN」这个时间规律**，但可能贡献了一部分带宽损失。

### 63.7 下一步：三个方向，按「能一次定案」排序

| 方向 | 为什么值得试 | 代价 |
|---|---|---|
| **换 UDP 节点做对照** | 日志显示当前是 `tcp/AES-128-CBC`。UDP 没有 TCP 的中途 FIN 语义，如果 UDP 节点能撑过 5 分钟，就锁定「TCP 前置 + 非标准加密」这条链 | 只需换节点重连，不动代码 |
| **换前置协议做对照** | 前置从 `HK-trojan` 换成 vless/其他，验证是不是前置的 TCP 长连接被中途设备掐 | 只需在设置里换前置 |
| **把 OpenVPN 出口改走 mihomo 原生 outbound** | 直接消除「自研 mux」这一层差异，与电脑版同构。工程量大，但这是根治方向 | 大改，需要一轮完整开发 |

**必须先做前两个对照实验**，否则无法判断第三个方向是否必要 —— 如果换 UDP
节点就好了，那问题在节点侧，重写 mux 是白费。

---

## 64. 0.2.95：三个「读数不对」其实是一个病 —— 判据条件写太宽 / 变量漏设

标记：`延迟一直测量中` / `上下行 0` / `赛风自动重连` / `备选中继 0 个`

### 64.1 现场（2026-11-30，两份真机日志，4708 + 5503 行）

用户报了三件事，看着互不相关：

1. **订阅模式 + OpenVPN**：上下行有数据，但**延迟从头到尾「测量中」**。日本、韩国两次
   都是我手动断开的，没有自动断。
2. **订阅模式 + 赛风**：**上下行都没数据、也没有延迟**，但能上网。选新加坡节点后
   **自动断开重连了几次**。
3. **WARP 模式 + 赛风**：**上下行没数据**，但延迟有（OpenVPN 出口下一切正常）。

三件事的根因不是三个 bug，而是**同一类错误的三种表现**：判据条件写得太宽，
或者该设的标志位漏设。

### 64.2 问题 1：延迟测量被 `hostProbe` 整段挡掉

`engine.startStats` 里延迟那一段原来长这样：

```go
if hostProbe && now.Sub(started) >= probeGrace {
    // 订阅出口：问 mihomo 的 /proxies/<组>/delay
    // 其它：warp.ProbeLatency（宿主栈）
}
```

而出口模式下 `hostProbe` **恒为 false** —— 进程被 `addDisallowedApplication`
排除出 VPN，`HostStackProbeInTunnel()` 为假。日志第 711 行就是这句话：

```
[engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）：延迟探测不参与健康判断
```

于是延迟一次都不测，`latencyMS` 永远是 0，首页 `pingLabel(bars=0)` 落到 else
分支 → 显示「测量中…」。

**关键认识**：订阅出口的延迟**本来就不走宿主栈**。它问的是 mihomo 的
`/proxies/订阅出口/delay`，由内核经节点发一次真实 HTTP 请求。这条路和
「进程在不在隧道里」毫无关系，被 `hostProbe` 一起挡掉纯粹是条件写太宽。

**修法**：把「显示用的延迟」从 `hostProbe` 解耦，按出口类型分三条：

| 出口 | 延迟怎么来 | 要不要 hostProbe |
|---|---|---|
| 订阅 + 原生 OpenVPN | `/proxies/订阅出口/delay` | 不要 |
| 订阅 + 赛风 / WARP + 赛风 | 经出口自己的 SOCKS 拨一次 `ProbeLatencyViaSocks` | 不要 |
| 普通 WARP / 纯节点 | `warp.ProbeLatency`（隧道内往返） | 要 |

健康判据那一段**保留** `hostProbe` —— 宿主探针在出口模式下确实不可信，
不能因为要显示延迟就把它放宽。

### 64.3 问题 2：读数恒 0，于是「健康的出口」被自己的看门狗杀掉

日志铁证（第二份，第 4957 行）：

```
[mihomo] [TCP] 127.0.0.1:43494 --> ip-api.com:80 match Match using 订阅出口[TW-trojan]
[engine] 出口模式 30 秒内 tun 上零流量（保活也没有回包）：判定出口数据面已死
[vpn] 出口长时间无数据，自动重连（第 1 次）
[subout] [psiphon] Psiphon[TotalBytesTransferred] {"received":32082945,"sent":2581842}
```

**引擎判它零流量，Psiphon 自己报 32 MB。** 数据一直在走，是我们读不到。

读数为什么读不到：赛风的实时字节以前只有两条路，两条都不成立 ——

- `/sys/class/net/<iface>/statistics`：Android 对 VPN 接口常不给读；
- `/proc/net/dev` 里 `tun0`：packet tunnel 自己 hold fd 时计数不一定涨；
- `TotalBytesTransferred`：**只在会话结束时发**（tunnel-core 的 `Stop` 里
  checkpoint），做不了实时速率。

而 tunnel-core **自带**一条频繁通知，我们从来没打开过它（`psiphon/tunnel.go:2062`）：

```go
if tunnel.config.EmitBytesTransferred && (sent > 0 || received > 0) {
    NoticeBytesTransferred(diagnosticID, sent, received)
}
```

**修法两层**：

1. 配置里 `cfg["EmitBytesTransferred"] = true`，`handleNotice` 解析
   `BytesTransferred`（字段是 `sent` / `received`，**每个 ticker 周期的增量**，
   必须累加，不能直接赋值 —— 直接赋值会让读数每秒归零，首页速率先冲高再掉回 0）。
2. 判死前先问「读数可信吗」（`CountersTrustworthy()`）。赛风在收到第一帧通知
   之前读到的 0 只是「还没数据」，不代表「没在传」。**读不到时宁可漏判** ——
   漏判一条真死的代价是用户手动重连一次，误杀一条健康隧道的代价是用户正用着
   就断网。

注意 `BytesTransferred` 有流量时每秒一条，**必须从日志里静音**
（`forwardNotice` 里直接 return），否则会把真正有用的行全冲走。

### 64.4 问题 3：WARP 模式漏设「出口类型」，所有出口专属逻辑被跳过

`connectPsiphon`（WARP 模式走这条）原来**没有**调用 `setSubEgressKind`。
而引擎里几乎所有出口逻辑都读它：

- `dataCounters`：出口叠加时不要用 mihomo 的 `/connections`；
- `DataPlaneFailReason`：原生出口短路；
- 零流量判死：只有 `egressKind != ""` 才生效；
- 延迟来源判断：就是 64.2 那条分支。

`SubEgressKind()` 返回空 = 引擎**不知道自己在跑出口**，这些保护全部失效。
真机表现就是「WARP 模式 + 赛风：上下行没数据」（延迟有是因为那条走了
另一条路径）。

**修法**：`connectPsiphon` 成功返回前补一次 `b.setSubEgressKind("psiphon")`。
订阅模式的 `StartSubMode` 早就调了，WARP 模式这条当时漏了。

### 64.5 附带发现：备选中继从来没生效

日志固定出现：

```
[subout] 订阅模式：OpenVPN 出口候选 1 个（首选 jp-118.105.84.229-1744 + 0 个备选中继）
```

查到 `pickOpenVPNCandidates` 的「钉死节点」分支直接 `return listOf(fixed)`。
用户点的是**具体节点**（日志：`OpenVPN 出口 = JP家宽01`），所以候选永远 1 个。
而换中继靠的是出口组里预渲染的备选（`nativeEgressAltCount = 2`），
候选只有 1 个 = 这个能力从上线起就是死代码，中继一挂只能整条重连。

**修法**：钉死节点时**在同国家内**补备选，首选永远排第一。守住 2026-11-01
的教训（不越境），又让换中继真正生效。日志会明确写出补了几个、以及
「同国没有其它可用节点」这种情况。

### 64.6 这四条共同的教训

**「读数为 0」和「确实没有」是两件完全不同的事。**

四处的错误都是把「没读到」当成「不存在」：

| 位置 | 把什么当成了不存在 | 后果 |
|---|---|---|
| 延迟段 | `hostProbe` 为假 → 认为「不能测延迟」 | 延迟永远测量中 |
| Counters | 读到 0 → 认为「没在传数据」 | 健康出口被重连 |
| SubEgressKind | 没设 → 认为「不是出口模式」 | 所有出口保护失效 |
| 候选列表 | 只有 1 个 → 认为「只有一次机会」 | 换中继能力是死代码 |

对应的护栏测试写在 `engine/egress_latency_test.go`，四条各一个用例，
钉住「哪条分支必须存在」：这类 bug 全是条件写宽/变量漏设，一旦被人
「顺手简化」掉，真机立刻复发。




---

## 65. 0.2.96：改对了引擎，改漏了调用方 —— 功能静默失效 3 个版本

标记：`数据面地址替换` / `原生出站 0 次` / `OpenVPN 出口速度 0.3 MB/s`

### 65.1 现场

0.2.93 和 0.2.94 两轮都在做「WARP 模式 + OpenVPN 走 mihomo 原生出站」。
代码写完了、测试也过了、日志里也有「出口自带握手/保活」这种话。但 0.2.95 的
真机日志（`xhwarp-log-20261201-003553`，751 行）里：

```
[tunnel] 数据面地址替换：tun 192.0.2.111 ↔ 节点 10.211.1.x   ← 出现 9 次
原生 openvpn 出站 / 原生出站                                  ← 出现 0 次
```

**两轮开发，一次都没生效。**

### 65.2 根因

引擎侧的入口判据（`warpbackend.go:439`）：

```go
if tunFD > 0 && socksListen != "" {
    return b.connectNativeOpenVPNWARPMode(ctx, req, report, tunFD, socksListen)
}
```

Kotlin 侧的同一个分支（`WarpVpnService.kt`，`openvpn && !s.isSubscription`）：

```kotlin
e.setTunFD(0)
e.setSocksListen(if (s.localProxy || s.proxyLan) s.proxyListenAddr() else "")
```

两个条件全都是假。原因是那两行代码写于**自研包泵时代**，注释也写清了当时的
理由（「VPN Gate 服务端按 PUSH_REPLY 下发的 ifconfig 回程，用 WARP 的
172.16.0.2 建 tun 会被丢」）—— 那个理由对老路径是对的，但原生出站把地址
实现收进内核自己的 netstack 了，系统 tun 只是「把 App 的包喂给 mihomo」的入口。

**没人回头改这两行**，因为引擎侧改了、编译过了、单元测试也过了。
单元测试不跨 Kotlin，这是结构性盲区。

### 65.3 第二个坑：tun 地址

即使把 `setTunFD(0)` 改掉，直接复用现有的 `establishTun(s, false, proto)`
仍然不通。它给的是 `172.16.0.2/32`（WARP netstack 的设备地址），而
mihomo 的 tun 入站写死：

```go
// subout/config.go:415
"inet4-address": []string{"198.18.0.1/30"},
```

gVisor 收到「发往 172.16.0.2」的包发现不属于自己，直接丢弃 —— 表现是
「连接成功、验证也过，但所有 App 上不了网」（第 19 节踩过一次，同一个坑）。

所以必须加 `forMihomo` 参数，把 MTU 与地址都切到订阅模式那一套。

### 65.4 第三个坑：传了 :0 却没读回来

前置桥要先起一个内部 SOCKS5，为了让内核选端口传 `"127.0.0.1:0"`。
但**必须**用 `Session.InternalSocksAddr()` 把实际端口读回来再喂给 mihomo：

```go
bridgeAddr := baseSess.InternalSocksAddr()
```

直接用传进去的 `"127.0.0.1:0"`，mihomo 会去连 `:0`，而日志里只看得到
「前置就绪」，完全看不出问题。

顺带：`SocksAddr()` 优先返回**面向用户**的监听（可能是 0.0.0.0），
不能用来取桥地址。为此单独加了 `InternalSocksAddr()`。

### 65.5 第四个坑：改原生把用户功能弄丢了

`socksListen` 这一个字段以前承担两个职责：「出口前置」和「本地代理/局域网共享」。
原生路径下它被前置桥占用了，用户的开关就静默失效。补了
`Session.ListenUserSocks()` 单独开一个，并且**必须**用
`startSocksAt(internal=false)` —— 它把监听记进 `userLn`，而 `SocksAddr()`
优先取 `userLn`，界面显示、局域网判断全靠它。

### 65.6 教训

**改了「实现」，必须回头检查每个「调用方」的前置条件是否还成立。**

这次的形状是：实现层（引擎）改对了，调用层（Kotlin）还停在旧前提上，
而且调用层的旧前提**写得很清楚、很有道理**，所以没人怀疑它。

三个可操作的护栏：

1. **跨语言/跨层的判据，不能只在一边改。** 引擎入口的 `if` 条件里的每个变量，
   都要确认另一侧真的设了。最好把这个条件本身写成显式函数（`nativeOpenVPNWARPMode()`），
   让两边都能被测试引用。
2. **老路径的注释要标版本有效期。** 那些「不能提前建 tun，因为…」的注释在
   0.2.93 之后就只对兜底分支成立；没标明的话，它看起来永远是对的。
3. **功能切换要留一行「切换成功了」的日志。** 本轮加的
   `WARP 前置桥就绪：<addr>` 与
   `WARP 模式 + OpenVPN：mihomo 原生出站接管 tun（fd=…）` 就是为了让
   「到底走了哪条路」在日志里一眼可见 —— 这次正是因为只有老路径的日志、
   没有新路径的日志，才拖了三个版本。

护栏测试：`engine/endpoint_cache_test.go` 的
`TestWARPOpenVPNSharesSubscribeTunAddress`（钉住三处前提）和
`TestBridgeAddrComesFromSession`（钉住端口读回）。

---

## 66. 0.2.97：端口印在上一行，下一行说没拿到 —— 两个参数只传了一个

标记：`没有拿到实际端口（内部错误）` / `本地 SOCKS5 已监听` / `9 次连接全失败`

### 66.1 现场

真机日志 `xhwarp-log-20261201-033208`（356 行，WARP 模式）。用户报的是
「刷新测试正常、连接失败」。日志里点了三轮，每轮试 3 个节点，
**9 次全部失败，而且每一次的现场一模一样**：

```
[tunnel] [warp] 8.6.112.189:2408 上游实测 ≈23088 KB/s，达标
[tunnel] [warp] 出口 104.28.245.200 (CN)
[tunnel] [warp] 本地 SOCKS5 已监听 127.0.0.1:38319（仅本机）
[engine] 连接失败: WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）
```

注意这两行的关系：**端口 38319 就印在上一行，下一行却说没拿到。**

同时「刷新 + 测速」是好的（43/95 个节点握手成功、测到速度），
所以不是网络问题，也不是节点问题 —— 是这两条路唯一的分歧：
刷新走 `dialFetchUnderlay`（不传 `SocksListen`），连接走
`connectNativeOpenVPNWARPMode`（传 `127.0.0.1:0`）。

### 66.2 根因：`SocksRequired` 传了，`SocksInternal` 漏了

`warp.Dial` 有两个看起来很像、作用完全不同的开关：

| 参数 | 语义 | 0.2.96 传入 |
|---|---|---|
| `SocksRequired` | bind 失败时整个拨号失败（而不是写行日志继续） | `true` |
| `SocksInternal` | 这个监听是**内部上游**（记 `s.ln`）还是**面向用户**（记 `s.userLn`） | **漏传 → false** |

`startSocksAt` 完全按 `SocksInternal` 决定记哪个字段（`warp/session.go:606`）：

```go
if internal {
    s.ln = ln          // 内部：InternalSocksAddr() 读它
} else {
    s.userLn = ln      // 面向用户：SocksAddr() 优先读它
}
```

而 `InternalSocksAddr()` **只认 `ln`**（它存在的全部理由就是「只取内部那个，
不要被 0.0.0.0 的用户监听顶掉」）：

```go
func (s *Session) InternalSocksAddr() string {
    if s == nil || s.ln == nil { return "" }
    return s.ln.Addr().String()
}
```

于是调用方拿到 `""` → 走 `if bridgeAddr == ""` 分支 → 报「内部错误」→
`baseSess.Close()`。**监听本身是开出来的、也真的在听**（所以日志里印得出
38319），只是被记到了另一个字段里，取端口的地方看不见它。

### 66.3 为什么 0.2.96 会漏

0.2.96 把前置桥从「复用用户的本地代理地址」改成独立的 `127.0.0.1:0`：

```diff
- _, cands, err := b.connectNativeWARPOpenVPN(ctx, tunFD, "", socksListen, report)
+ bridgeListen := warpBridgeListen   // "127.0.0.1:0"
+ _, cands, err := b.connectNativeWARPOpenVPN(ctx, tunFD, "", bridgeListen, report)
```

改的是「传什么地址」，但同一个 `Dial` 字面量里的**另一个参数**也得跟着改 ——
以前的地址是用户监听那一路（本来就该进 `userLn`），改成内部桥却还是没声明
`internal`。订阅模式 + OpenVPN 那条原生路一直是
`SocksInternal: true`（见 `warp/psiphon.go:1246` 的上游用法），
只有 WARP 模式这条漏了。

这是一个典型的「**同一个结构体里两个同前缀字段，只改了一个**」——
`SocksRequired` 和 `SocksInternal` 名字差三个字母，语义正交，
漏了不报错、编译也过、类型也对。

### 66.4 修法与护栏

```go
SocksRequired: true,
SocksInternal: true,   // 补上：否则 InternalSocksAddr() 恒为空
```

新增 `TestWARPOpenVPNBridgeIsInternal`（`engine/endpoint_cache_test.go`）：

1. 必须出现 `SocksInternal: true`；
2. 它必须紧跟在 `SocksRequired: true` 后面（同一个 `Dial` 字面量，距离 < 4 KB）；
3. 用户的「本地代理 / 局域网共享」必须仍然走 `ListenUserSocks` 另开
   —— 改内部监听不能把这个开关弄丢（这正是 0.2.96 一并做对的事，别再改回去）。

### 66.5 「刷新正常、连接失败」这个形状本身就是线索

用户给的第一句话非常有用：**同一个网络、同一批节点，刷新能测出速度，
连接却全失败**。这说明问题不在链路质量，而在两条路的**代码路径分歧**上。

排查方法：把两条路的 `Dial` 参数打出来对比，而不是继续测端点。
刷新走 `dialFetchUnderlay`（`warp/vpngate.go:771`），连接走
`connectNativeOpenVPNWARPMode`（`egress_native_warp_openvpn.go`）。
两者差的就是 `SocksListen` / `SocksRequired` / `SocksInternal` 这一组，
答案就在其中。

---

## 67. 0.2.97：赛风空转三十秒就被判死 —— 计数器只数载荷，不数保活

标记：`出口长时间无数据，自动重连` / `订阅模式 + 赛风` / `BytesTransferred`

### 67.1 现场

用户报：「订阅模式，赛风出口出现一次自动断开重连」。
日志里是这两行成对出现：

```
[engine] 出口模式 30 秒内 tun 上零流量（保活也没有回包）：判定出口数据面已死
[vpn] 出口长时间无数据，自动重连（第 1 次）
```

注意日志说「**保活也没有回包**」——**这句话对赛风是错的**。
赛风一直好好的，保活也一直在跑，只是保活不进我们读的那个计数器。

### 67.2 这是 0.2.95 修过的问题的**第二类**成因

0.2.95 已经修过「30 秒零流量 → 重连」，但它只堵了一个洞。两个问题的形状很像，
**判据完全不同**，必须分开看：

| | 数字准不准？ | 数字为 0 是否等于出口死了？ |
|---|---|---|
| 0.2.95 修的（`countersTrustworthy`） | 读不到时恒 0 —— 是**假**的 0 | — |
| 0.2.97 修的（`egressIdleVerdictUsable`） | **准**，但它数的只是载荷 | **不等于** |

第一类是「**读不到**」：网卡统计在 Android 上被 SELinux 挡住，
`Counters()` 恒返回 0，而隧道正在跑 32 MB（2026-11-30 真机）。
修法是「读数不可信就不许判死」。

第二类是「**读得到，但它天然就是 0**」：读数完全准确，只是在用户空闲时
它本来就该是 0。这是 0.2.97 用户报的这一条。

### 67.3 根因：`BytesTransferred` 数的是载荷

赛风的实时字节来自 tunnel-core 的 `BytesTransferred` 通知
（`psiphon/tunnel.go:2062`）：

```go
sent := tunnel.recentBytesSent.Swap(0)
received := tunnel.recentBytesReceived.Swap(0)
if tunnel.config.EmitBytesTransferred && (sent > 0 || received > 0) {
    NoticeBytesTransferred(...)
}
```

这两个计数器数的是 **packet tunnel 上的 IP 载荷**。而赛风的 SSH/OSSH
**保活（keepalive）走隧道自己的控制通道**，不产生任何 IP 载荷 ——
所以「保活正常 + 载荷为 0」是完全健康的组合，却正好命中
`egressIdleLimit = 30s` 那条判死。

用户场景极其常见：连上之后看首页、切到微信不动、锁屏 —— 三十秒没有新载荷，
就被断开重连一次。用户感受是「用着用着自己断了」，日志里是一场谋杀。

### 67.4 修法：判死前加第二道门闩

```go
} else if !e.countersTrustworthy() {
    // 第一道（0.2.95）：读不到 → 不许判死
} else if !e.egressIdleVerdictUsable() {
    // 第二道（0.2.97）：读得到但这个 0 不算证据 → 不判死，交给真实探测
} else {
    // 两道都过才判死
}
```

豁免名单与理由：

| 出口 | 豁免？ | 理由 |
|---|---|---|
| 赛风 | 是 | 计数口径是载荷，保活不进计数器 |
| OpenVPN 原生出站 | 是 | 载体由 mihomo 自己保活/重连，整条重连比自愈慢一个数量级 |
| OpenVPN 老路径（自研包泵） | **否** | 它的失败模式正是「泵静默卡在 `ReadIPPacket`，保活 ping 也进黑洞」，除了重连没有出路 |

两类出口的健康改由 `probeEgressHealth` 判：经出口发一次真请求，
**一次成功清零全部失败**，连续 3 次才动手（对齐电脑版 `healthFailLimit`）。
这比「数字节」准得多 —— 它问的是「现在到底能不能出网」，
而不是「刚才有没有人用」。

### 67.5 教训：同一个现象，两种成因

「零流量 → 重连」这个 bug 修了两次，因为第一次只想到了「读不到」。
判断一个健康判据能不能用，要问**两个**问题，缺一不可：

1. 这个数字**准不准**？（采样是否成功、口径是否对）
2. 这个数字**为 0 是否等于故障**？（口径里包含的东西，在空闲时会不会天然为 0）

第 2 问比第 1 问更容易漏，因为它要求你去读被计数对象的**语义**，
而不只是读我们的代码。赛风这一条要翻到 tunnel-core 的 `Swap(0)` 才知道
「它数的是载荷」。

护栏：`TestEgressIdleNeedsVerdictGate`（`engine/egress_idle_test.go`）钉住
门闩存在、真的接在判死分支上、赛风与原生出口都在豁免名单里、
而老路径的包泵没有被一起豁免掉。

---

## 68. 0.2.98：闪退是「同一个 fd 两个主人」，连接失败是「桥只支持一半协议」

这一轮两个症状，四个根因，都在 0.2.96 新写的 WARP+OpenVPN 分支里 —— 而那条
分支在真机上**从来没跑通过一次**（0.2.93 起 Kotlin 一直传 `setTunFD(0)`，
判据不成立，永远退回自研包泵）。新代码第一次上真机，就是这种形状：
几个独立的、各自都致命的坑同时暴露。

### 现场一：点连接后闪退

```
[app] 上次退出原因：原生崩溃（Native）
[crash] SIGABRT  fdsan: failed to exchange ownership of file descriptor:
        fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
```

`fd 171` 是 Kotlin `establish()` 出来的 tun，日志上一行还印着
`系统 VPN 已启用（tun fd=171, MTU=1280）`。

### 根因一：把「借来的 fd」交给了会自己关它的消费者

`startNativeWARPOpenVPNKernel` 写的是 `TUNFD: tunFD` —— 原始 fd。
sing-tun 把它当自己的，`Shutdown()` 时直接 `close()`。而它的 fdsan owner tag
仍属于 Kotlin 的 `ParcelFileDescriptor`，Kotlin 随后关同一个号就撞上「双主」。

**这类 abort 在 Java 层 catch 不到**，只能从所有权上根治。订阅模式那条路
（`warpbackend.go` 的 `dupTunFD`）早就是这么做的，本文件是新分支，漏了。

规矩：**凡是把 fd 交给会自己 close 的第三方（sing-tun、tunnel-core），
必须传 `syscall.Dup` 出来的副本**。dup 出来的新号没有 owner tag，关它不会
留脏标记，号被复用也不会再撞 fdsan。

顺带挖出一个静默 bug：

```go
if serr := subout.Start(yamlText); err != nil {   // ← 检查的是命名返回值 err
```

`err` 此时恒为 nil，内核启动失败会被当成成功继续往下走。**`if x := f(); cond`
里 cond 写错变量，编译器不会提醒。**

### 现场二：候选 22 个，进表 1 个

```
[vpn] 固定节点 jp-60.100.42.123-1417（JP）同国备选 21 个：…
[engine] OpenVPN 出口 = JP家宽01（JP），候选 1 个
[tunnel] WARP 模式：OpenVPN 出口候选 1 个（首选 … + 0 个备选中继）
```

### 根因二：能力边界写在了筛选里，而能力本身没实现

`buildWARPOpenVPNEgress` 有一句 `if proto != "tcp" { skip }`，注释写着
「桥只支持 TCP」。这是实话 —— warp-bridge 是我们自己的 SOCKS5，当时只实现了
CONNECT。可 VPN Gate 的节点**绝大多数是 udp**，于是「能不能连上」完全押在
那唯一一个 TCP 节点上。

**这不是「过滤写错了」，是「能力缺了一半，用过滤把它藏起来」。** 过滤让
代码看起来是自洽的（不会去拨一个拨不通的东西），代价是把 95% 的候选
静默扔掉，而日志里只有一句「候选 1 个」。

修法是补上 SOCKS5 的 UDP ASSOCIATE（RFC 1928 的单跳无分片子集），
然后把过滤删掉。mihomo 的数据报格式与 RFC 一致
（`transport/socks5/socks5.go:500` 的 `{0,0,0} + addr + payload`），
可以直接对接。

> **开关只对 WARP 模式那条桥开**。订阅模式那条桥保持 `udp: false`：
> 写 true 会让 mihomo 先试 UDP ASSOCIATE，服务端不支持就整个 outbound 不可用
> （真机 2026-11-13 的 health check 全 65535）。

### 现场三：每次恰好 5 秒，32 秒窗口一次都没成功

```
[tunnel] 订阅模式 + OpenVPN：出口握手中…（17s，第 3 次）
[tunnel] 订阅模式 + OpenVPN：出口握手中…（35s，第 6 次）
[tunnel] …（出口在 32s 内没能开始转发: HTTP 502）
```

### 根因三：探测方式本身给了一个「健康节点也过不去」的门槛

`HTTP 502` 是 mihomo 的 HTTP 入站在**出口拨号失败**时回的，不是 API 错误。
而 5 秒 = `C.DefaultTCPTimeout`：

```go
// tunnel/tunnel.go:574
ctx, cancel := context.WithTimeout(context.Background(), C.DefaultTCPTimeout)  // 5s
remoteConn, err := retry(ctx, func(ctx) { return proxy.DialContext(ctx, dialMetadata) })
```

`retry` 会在这个 5s 里重拨最多 10 次。**任何「握手需要超过 5s」的节点，
用「经 mixed-port 发 HTTP 请求」这种方式永远等不到成功** —— 判据比被测对象
还严格，这在日志上就是一个整齐的「每次 5 秒」。

更麻烦的是**这条路径没有注册 `subout.SetLogf`**（只有 `PrepareSubNodes` /
`StartSubMode` / `TestSubNodeDelays` 注册过）。512 行真机日志里一条
`[mihomo]` 都没有 —— 我们等于蒙着眼睛调了一整轮。

修法：预热改走内核 API `/proxies/{name}/delay`（超时我们给、只拨一次、
失败带原始错误），目标用**字面 IP** 绕开 DNS，并把 logf 接上。

> 为什么目标不能用域名：出口还没起来时，解析域名本身要经这条出口 ——
> 一个先有鸡还是先有蛋的死结，最后伪装成「握手超时」。

### 现场四（潜伏）：`tcp-client` 被渲染成 `udp`

```go
// 旧代码
proto := strings.ToLower(strings.TrimSpace(cfg.Proto))
if proto != "udp" && proto != "tcp" { proto = "udp" }
```

VPN Gate 的 TCP 节点写的是 `proto tcp-client`。它既不是 `udp` 也不是 `tcp`，
于是**被静默改成 udp**。上层筛选用的是 `normalizeOVPNProto`（认 tcp-client）
所以放行 —— 两层判断不一致，渲染出来就是「拿 UDP 去连一个只开 TCP 的端口」。

这次真机那个节点的 proto 正好是 `tcp`，所以它没被触发；但**订阅模式 +
OpenVPN 一样中招**，只是还没人跑到。

规矩：**归一化只能有一个入口。** 认不出来的值要报错，不要「兜底成某个值」——
兜底会把配置错误变成运行时故障，而且故障现场离错误现场很远。

### 教训

1. **新分支第一次上真机前，先把「所有权」和「能力边界」这两类问题清掉。**
   它们都不会在桌面上暴露：Windows 没有 fdsan，也没有 VpnService 的 fd。
2. **判据比被测对象还严格，就是一种 bug。** 「5s 内没成功 = 节点死了」这句话
   在节点需要 6s 时是错的，而日志会整齐得像一个确定的结论。
3. **日志被丢掉比日志报错更糟。** 报错至少知道有错；丢掉会让人以为「什么都没发生」。
4. **同一现象两种成因时，先看节奏。** 「每次恰好 5 秒」指向超时，
   「几百毫秒就失败」指向拒绝 —— 节奏比错误文本更早暴露性质。

---

## 69. 0.2.99：内核的 DNS 查询被自己的 dns-hijack 接住 —— 假地址是怎么进隧道的

这一轮四个问题，最重的一条是「连上了但所有网页打不开」。它同时也是
**「先做实验、再改代码」救回来的一次**，值得完整记下来。

### 现场：所有域名请求都发往一个假地址

```
[DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53
[TCP] dial 订阅出口 ... --> android.apis.google.com:443
      error: dial tcp 10.211.1.137:53761->198.19.0.10:443: context deadline exceeded
```

`10.211.1.137` 是隧道内的本机地址（VPN Gate 的 PUSH_REPLY 给的），
`198.19.0.10` 是 fake-ip 池里的假地址。等于往 VPN 里发一个只在本机有意义的
地址，必然不通。

而同一时刻预热是成功的：

```
[tunnel] OpenVPN 出口已开始转发（gb-80.76.58.193-8059，第 1 次探测，5s，538ms）
```

因为预热打的是 `http://1.1.1.1/` —— **字面 IP，不需要解析**。
「已开始转发」和「全部超时」同时成立，就是这么来的。

### 第一个假设（错的）：fake-ip 污染了共享缓存

看着 `--> [198.19.0.10]` 和「缓存」这两个词，很自然想到：
DNS 服务端把假地址写进了缓存，L3 出站自己解析时又拿了回来。

对应的修法是给 openvpn 出站加 `remote-dns-resolve: true` + `dns: [...]`，
让它用一份独立缓存的解析器。代码都改完了。

**改完先写了个实验去证实它**，结果直接反证：

```
客户端拿到假地址 198.19.0.4；FindHostByIP="xehn-fakeip-probe.example"(found=true)
内部解析器返回 203.0.113.77   ← 上游给的「真实地址」
```

（实验用本地 DNS 上游回 `203.0.113.77`、fake-ip 服务端回 `198.19.0.4`，
不依赖外网 —— 否则「上游不可达」会把「没污染」伪装成「解析失败」。）

也就是说 `resolver.ResolveIP` 本来就是干净的。那条修法已回退。

**如果没做这个实验，会白改一版，而且下一版日志仍然打不开网页。**

### 真根因：两个列表撞了

```yaml
tun:
  dns-hijack: [any:53]              # 把内核自己的上游查询也接住
dns:
  nameserver: [1.1.1.1, 8.8.8.8]   # 正是下发给应用的那两个地址
```

链条：

```
内核要解析 android.apis.google.com
  → 发 UDP 查询到 1.1.1.1:53
  → 这个 socket 属于本进程，而本进程在隧道里（没有 addDisallowedApplication）
  → 查询进 tun
  → dns-hijack: any:53 命中
  → 交给内核自己的 DNS 服务端
  → fake-ip 中间件：A 查询一律回池里的假地址
  → 内核拿到 198.19.0.10，缓存，写进 metadata.DstIP
  → openvpn 出站把假地址塞进隧道
```

订阅模式一直没暴露，是因为它的节点 `server` 已经是 IP 字面量（订阅解析时就
换成 IP 了），内核根本不需要解析域名。**只有 L3 出口（openvpn）必须把域名
解析成真实 IP 才能往隧道里发。**

### 修法：两个列表必须互不相交

- `dns-hijack` 收窄成 `["1.1.1.1:53", "8.8.8.8:53"]` —— 只接应用发往这两个地址的；
- 内核自己的上游换成 `8.8.4.4` / `9.9.9.9`，避开这个劫持。

应用侧不变：VpnService 下发的还是 1.1.1.1/8.8.8.8，照旧被接住、照旧拿 fake-ip。

`TestResolverDNSMustNotCollideWithHijack` 把这条钉成不变量：
以后谁为了「多覆盖几个 DNS」把 1.1.1.1 加回上游，测试立刻红。

### 同轮另外三个（都是「判据/所有权」类问题）

**反复断开重连** —— `[engine] 出口模式 36 秒内 tun 上零流量`。两层：
`dataCounters` 用 `Egress == "sub"` 把 WARP+OpenVPN 挡在门外（它的 Egress 是
`"openvpn"`），回落到 `Session.Counters()`；而 netstack 模式**没有** tun 设备
计数器（`wgTunnel.byteCounter` 为 nil），恒 0。同时
`NativeEgressActive()` 要求 `subExitNodeID != ""`，真机上它是空的，豁免没生效。

**闪退** —— `dup tun fd 失败（bad file descriptor）` 之后**仍然用了原 fd**。
dup 拿到 EBADF 就是「这个 fd 已经不归我们了」的直接证据（用户点了断开，
Kotlin 关了 PFD）；继续用它的结果，是 mihomo 关了一个已经被系统回收、
分配给别的对象的号 → `fd 198 is owned by unique_fd` → fdsan abort。
dup 失败必须整次失败，这不是「可以降级」的情况。

**排名第一的节点连不上就整条失败** —— WARP 模式只给引擎 1 个候选，那是
自研包泵时代的限制（每换一个节点要重新 establish 一次系统 VPN）。原生出口
一次 establish、一个内核，换中继只是切出口组。改成给同国前 3 个。

### 教训

1. **「看着像缓存污染」不等于缓存污染。** 本地能跑出反证的实验，要在改代码
   之前做 —— 这一次省了一版白改。
2. **fake-ip 与 dns-hijack 是一对必须一起设计的开关。** 劫持范围一旦覆盖到
   内核自己的上游，内核就会拿到自己编的答案。
3. **`dup` 失败不是「降级可用」，是「这个资源已经没了」。** 继续用等于把
   一个野指针当指针。
4. **同一轮里四个 bug，三个都是「判据写得太窄」。** `Egress == "sub"`、
   `subExitNodeID != ""`、`any:53` —— 都是把一个「够用」的条件当成了「完整」
   的条件。

---

## 70. 0.2.100：三个「状态没同步」，一个「一次性标记」

这一轮四个问题里三个是同一个病：**界面读的那份数据和实际状态之间没有同步点**。

### 一、出口 IP：异步查的东西，没人写回快照

```
[engine] 已连接，出口  (JP)                        ← IP 是空的
[engine] 出口信息：Open Computer Network · … · KIX  ← 元信息已经有了
```

WARP + 原生 OpenVPN 的 IP 是**异步**查的（`markNativeEgressReady` 另起
goroutine 经 mixed-port 查），连接返回那一刻还没有值。随后 `fetchExitMeta`
查到了完整信息（含 IP），但**只写了 org/kind/colo**，IP 那一格永远空着。

界面判据是 `exitInfoState == "pending" || ip.isBlank()` —— 两条都命中，
于是「获取中…」永远不消失，而速度已经跑到 100 多兆。

**教训：异步产出的字段，要有一个「谁负责写回」的明确答案。**
这里两个异步源（隧道 /meta、内核查询）都只写自己关心的那几格，
中间的空白没人认领。

### 二、刷新列表：按 id 存盘的旧结论

`NodeProbeStore` / `NodeSpeedStore` 按节点 id 存盘（6 小时 TTL）。刷新出来的
往往还是同一批节点（id = `ip:port`），于是旧延迟/旧速度被原样贴回列表。

用户的预期是「刷新 = 重新来过」，而代码的语义是「刷新 = 换一份节点清单，
结论按 id 复用」。两者都没错，但**没有对齐**，所以看起来像 bug。

**教训：凡是「按实体 id 缓存」的东西，都要问一句「这份缓存的有效期是谁定义的」。**
这里 id 稳定、TTL 6 小时，而用户的刷新动作隐含「作废」—— 缺的就是这个挂钩。

### 三、删除订阅：只改了设置，没通知持有方

节点列表读引擎里的 `subPrepared`，删订阅只改了设置里的 URL 列表。
两边都「各自正确」，中间没有通知 —— 被删掉的订阅的节点一直留着，还能选中。

**教训：同一份数据有两个持有者时，删除必须两边都走。**
「磁盘缓存不用清」这条要说清楚为什么（key 是 URL 串的 sha1，源变了就不命中），
否则下一个人会连缓存一起清掉，然后「重新添加同一份订阅」又要等一次全量拉取。

### 四、一次性标记：`shuttingDown` 只置位不复位

`shutdown()` 里 `shuttingDown = true`，**全工程没有第二处赋值**（改之前 grep
只有声明 + 置位两行）。

正常路径下服务被 `stopSelf()` 销毁、下次是全新实例，所以这个标记「看起来」
够用。但 `stopSelf()` 不保证立刻销毁：紧接着又来一条 `startForegroundService`
时 Android 会复用实例，标记还是 true —— 之后点断开，`shutdown()` 第一行就
`return`，表现是「点断开完全没反应」。

**教训：用一个布尔量表示「正在进行的状态」时，必须有与之配对的复位点，
而且复位点要写在「新的一轮开始」处，而不是指望对象被销毁。**
依赖生命周期来隐式复位的标记，只要生命周期被复用一次就永远错下去。

### 五、量出来的慢，和猜出来的慢

用户报「订阅模式出口只有 2–30 MB/s，WARP 模式同一节点 150 MB/s」。
同一批日志里两条链路的探针数据摆在一起就很清楚：

| 链路 | OpenVPN 握手 | 探测速度 |
|---|---|---|
| WARP | 1.4 – 3.4 s | 1 – 15 MB/s |
| 订阅 | 3.6 – 10.8 s | 200 – 600 KB/s |

握手时间是纯 RTT 量级，差 3–10 倍。出口在两条链路里是同一个东西，
所以瓶颈在前置那一跳 —— 单流吞吐 ≈ 窗口/RTT，RTT 涨 5 倍吞吐就掉 5 倍。

**没有在量清楚之前去调参数。** 这一条比前四条更值得记：
「感觉订阅模式慢」可以编出十个原因，而两个数字摆在一起只有一个结论。

---

## 71. 0.2.101：握手全成功、数据全失败 —— 少减了 60 字节

wwarp 的日志只有 65 行，但形状极其干净：

```
[tunnel] 数据面 = 系统 VPN（tun fd 190, MTU 1280）
[tunnel] 外层 wg 端点 8.6.112.112:2408 已上线
[tunnel] 8.6.112.208:2408 握手成功，验证出口…
[tunnel] 8.6.112.208:2408 数据面不通（系统网络请求失败（数据面不通）），换下一个
… 13 个端点，全部同一个死法
```

**「握手全成功、数据全失败」是一个很强的指纹**：它说明链路是通的（包能来回），
只是「大包」过不去。

### 先砍掉一半假设：桌面实网实验

`nest.go` 从 0.2.2 起没改过，光读代码看不出问题。于是加了一个实网测试，
在 PC 上跑**同一条链路**，只是不碰系统 tun（netstack 模式）：

```
XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack -v
[warp] 出口 104.28.213.203 (CN)
PASS (8.77s)
```

一次就把「嵌套坏了 / 外层载体坏了 / 内层 bind 坏了」这三个假设全砍掉，
只剩「fd 模式那一段」。

### MTU 的账

```
应用 → 系统 tun（Kotlin 建，MTU = 1280）
     → 内层 wg 封装（+60）
     → 外层 netstack（MTU = 1280）   ← 这里丢
```

内层密文包 = 内层明文 + 60，外层只能收 1280，所以内层明文最多 1220。
而系统 tun 是 1280 —— 宿主栈照发 1280，封装后 1340，超过外层，整包丢。

握手包 ~150 字节 → 过；TLS 证书包是满尺寸 → 全丢。**指纹对上了。**

### 为什么之前没发现

引擎里一直写着这笔账（`nestedOverhead = 60`），但它只影响**设备侧**的 MTU，
改不了**内核 tun 接口**的 MTU —— 那个只有 Kotlin 建接口时能设。
两边各算各的，默认值下刚好凑巧对得上，所以「以前能连」；
一旦哪一边动了，就对不上。

顺带发现引擎侧的写法也有隐患：

```go
mtu := tunnelMTU
if outer != nil { mtu -= nestedOverhead } else if tunMTU > 0 { mtu = tunMTU }
```

嵌套时**完全忽略 tunMTU** —— 内层永远 1280-60，外层用 tunMTU。
默认值下一致，用户把 MTU 改成 1400 就错位。

### 教训

1. **「握手成功但数据不通」优先怀疑 MTU / 分片，而不是怀疑链路。**
   握手是固定的小包，数据是满尺寸包，两者的命运可以完全不同。
2. **同一个量在两个语言里各算一遍，就必须有一个跨语言断言。**
   这次加了 `TestKotlinNestedOverheadMatchesEngine`：读 Kotlin 源码里的
   `WWARP_NESTED_OVERHEAD`，和 Go 的 `nestedOverhead` 比。常量对不上是
   最容易发生、也最难从日志里看出来的那类 bug。
3. **桌面能复现的那一半要先复现。** 这次靠一次 8 秒的实网测试砍掉了三个假设；
   如果只在手机上试，每轮要等一分钟且结论还是模糊的。
4. **验证函数不要吞错误。** `fetchMetaViaLiteral` 只返回 bool，于是日志里
   只剩一句「数据面不通」，把「包没进 tun / 进了没送出 / 送出回程被丢」
   三种完全不同的故障压成了同一句话。

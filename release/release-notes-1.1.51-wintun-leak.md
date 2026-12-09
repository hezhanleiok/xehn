# XEHN 1.1.51 — wintun 网卡不再累积

## 一句话

「网络连接」里越堆越多的「本地连接 N」修好了。根因是**每次会话都会留下一个
wintun 适配器**（不只是崩溃），而旧代码为了躲开残留设备，每次都换一个新名字 ——
于是每连一次就永久多一个网卡。现在固定用同一个设备名，连完就删。

## 症状

Windows「网络连接」里堆了十几个甚至几十个「本地连接 N」，描述都是
`Wintun Userspace Tunnel`。删不掉、也不影响上网，但列表已经完全没法看了。

实测样本：一台机器上清出 **25 个** wintun 设备（18 个有名字的适配器 +
7 个无连接的幽灵设备节点），安装时间戳集中在同一秒 —— 某次启动批量创建的。

## 根因（实测，不是推断）

用一个探针程序创建名为 `XEHNPROBE` 的适配器，**正常 Close 后退出**，设备仍在：

```
pnputil → SWD\Wintun\{BEBC8731-…}  Status=Disconnected  Desc="sing-tun Tunnel"
注册表  → …\Control\Network\{类GUID}\{BEBC8731-…}\Connection\Name = "XEHNPROBE"
```

**关键结论：正常会话也会留下适配器，不只是崩溃。** 关闭 wintun 句柄不会删除设备。

而旧代码为了绕开上次留下的残留设备，`newTunDeviceName()` 每次都生成随机名
`XEHN-xxxxxx`。sing-tun 用 `MD5("wintun" + name)` 派生设备 GUID，名字变则 GUID 变，
确实绕开了 `0xC0000035` 冲突 —— 但**旧设备从此再没有任何代码会去打开它，也就永远不会被删除**。

一次会话 = 一个永久网卡。

## 修了什么

三处，缺一不可：

**① 固定设备名**

```go
const tunDeviceName = "XEHN"   // 所有会话复用同一个设备
```

不再每次换名字，所以设备只有一张，反复复用。

**② 连接前清掉孤儿**

固定名字会被上次留下的幽灵设备占住（这正是当年换名字要躲的问题）。所以连接前先扫一遍，
删掉未连接且属于我们的设备，再复用这个名字 —— 把「制造残留」变成了「回收残留」。

**③ 退出时删除自己的适配器**

即使 Close 干净也会留下设备，所以断开时必须删。三个入口都接上了：

| 路径 | 位置 |
|---|---|
| 命令行断开 | `disconnect` 末尾（核心已停之后） |
| 图形界面关窗口 | 与 DNS 还原同一个收尾点 |
| 订阅连接前 | `reapStaleSession` |

## 只删我们自己的，别人的一律不动

这是最容易写错、也最危险的一行。

`pnputil` 的 `DeviceDescription` 对**所有** wintun 适配器都是 `sing-tun Tunnel`
（那是 tunnelType 参数），**根本不含设备名**。第一版按描述匹配 `XEHN-*` 的代码
**永远匹配不上** —— 它会报「已清理干净」，而实际一个都没找到。

正确做法是从注册表 `Control\Network\{类GUID}\{设备GUID}\Connection\Name` 读**连接名**。
真机验证：

```
id=SWD\Wintun\{BEBC8731-…}  name="XEHNPROBE"  ours=false
```

只删同时满足两个条件的设备：

- **未连接**（`Started == false`）—— 正在使用中的**永远**不删，那可能是我们自己的活隧道，
  也可能是别人的
- **名字是 `XEHN` 或 `XEHN-*`** —— Tailscale、WireGuard for Windows、别人的 mihomo
  描述完全一样，删了就是破坏别人的隧道

名字解析不出来（注册表项缺失）的设备也**不删**：无法证明归属就不动。

## 新增 `fix-tun` 命令

手动清理入口，默认**只列出不删除**：

```
xehn fix-tun        # 只列出：哪些可清、哪些在用、哪些是别的软件的
xehn fix-tun -y     # 确认删除
```

输出会分三组说明，因为控制台在 UAC 退出后就没了，必须当场讲清楚：

```
发现 3 个 wintun 设备：
可清理的残留网卡（2 个，本程序崩溃遗留）：
  XEHN                   ROOT\WINTUN\0017
  XEHN-a1b2c3            SWD\Wintun\{2E0B3207-…}
正在使用中，跳过（1 个）：
  XEHN                   SWD\Wintun\{9E4AA1D2-…}
```

报告同时写入 `tun-cleanup.log`，方便事后核对。

## 实测结果

打包后解压运行，走完整链路：

| 步骤 | 结果 |
|---|---|
| `xehn connect --tun` | `device=XEHN`，出口 `104.28.245.200`，`warp=on` |
| 连接中设备 | `SWD\Wintun\{9E4AA1D2-…}` `Status=Started`，网卡名 `XEHN` `Up` |
| `xehn disconnect` | 日志 `tun cleanup: removed 1 adapter(s) left by this session` |
| 断开后设备 | **0 个** |
| 断开后网卡 | **0 个** |
| 默认路由 | 只剩 WLAN |
| 系统代理 | 已还原（`ProxyEnable=0`，`10808` 原样保留） |

另外在实测机器上清理了历史残留：**25 / 25 全部删除成功**，复查剩余 **0 个**。

## 需要注意

- **删除网卡需要管理员权限。** 不提权时 `pnputil /remove-device` 一律「拒绝访问」。
  启动自愈和 `fix-tun` 都会检查权限，没权限时静默跳过（不刷错误）。
- **升级后第一次启动会自动清掉历史残留。** 老版本留下的 `XEHN-xxxxxx` 也在清理范围内 ——
  不需要手动做什么。
- 本版**没有改动任何协议、端点选择或测速参数**，连接行为与 1.1.50 一致。

## 交付物

```
XEHN.1.1.51.zip   SHA256  a5bbb21d1f7c7e04f4fd2811b6f1f1252545e0aa9ce119bd4f170d065a5931e0
xehn.exe          SHA256  279C6D926D931863AAC493EB06670B4B54403BB6805272105C1BE3D44B0BD96C
```

> ⚠️ `xehn.exe` 的哈希一旦发布**不可重新构建**：换哈希会重置 Microsoft 云信誉，
> 被 Smart App Control 拦下，直到重新收录。

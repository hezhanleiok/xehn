# XEHN 1.1.45 — DNS 守护不再留下改不回去的状态

## 一句话

非管理员启动时，DNS 守护只做了一半：把 WLAN 的解析器改成 `223.5.5.5/119.29.29.29`，
退出时因为没权限改回去，于是**机器被留在一个自己解不开的状态**，而日志只有一行
「cannot restore the host resolvers」。现在没有管理员权限就**直接不接管**，并在日志里说明。

## 怎么发现的

现场验证 1.1.44 时用命令行跑了一次 `xehn connect -psiphon`，退出后：

```
2026/12/08 02:31:40 dns guard: cannot restore the host resolvers:
    WLAN: exit status 1: 请求的操作需要提升(作为管理员运行)。
```

查下去 WLAN 的 DNS 停在 `223.5.5.5 / 119.29.29.29`，本应是 DHCP 的 `192.168.5.1`。

根因是**能力不对称**：改解析器要管理员权限，改回去也要。非管理员的一次运行
注定只能改一半——它能把 hosts 指向守护地址，却永远还不回去。

同时确认了两件事不是 bug：

- `dns-guard.json` **没有**被删掉（`RestoreSystemDNS` 失败时保留记录是设计正确的），
  所以下次以管理员身份启动，启动路径会自动重试还原；
- 那个状态**不影响上网**：`223.5.5.5` 和 `119.29.29.29` 是阿里/腾讯的公共解析器，
  实测百度 200 / 200ms，正常。

## 改法

`guardHostDNS` 在动任何东西之前先查权限：

```go
if !core.IsElevated() {
    log.Printf("dns guard: skipped, changing the host resolvers needs administrator " +
        "rights (restart as administrator to enable it)")
    return
}
```

宁可让这条会话暴露 DNS 泄漏，也不让机器停在一个本进程解不开的状态里——
泄漏下次还能修，改不回去的解析器要等用户碰巧以管理员启动才会好。

日志也补上了，否则「DNS 还在泄漏」的报告无从对照：现在能直接看出这次会话到底有没有
启用守护、没启用是因为什么。

测试 `dns_guard_elevation_test.go` 两条：权限检查必须在 `GuardSystemDNS` **之前**
（顺序断言，不是只看有没有出现），以及跳过时必须写明缺少哪个权限。
反向验证过——把这段删掉，测试立刻红。

## 顺带说明：1.1.44 的速率修复已验证

同一条链路、同一时段，两种算法并列：

| 轮次 | 新逻辑（累计差分） | 旧逻辑（单字段） |
|---|---|---|
| 1 | 2.96 MB/s（24.8 Mbps） | **0.07 MB/s（0.6 Mbps）** |
| 2 | 3.98 MB/s（33.3 Mbps） | 8.74 MB/s（73.3 Mbps） |
| 3 | 2.01 MB/s（16.9 Mbps） | **0.06 MB/s（0.5 Mbps）** |
| 4 | 3.97 MB/s（33.3 Mbps） | 9.51 MB/s（79.8 Mbps） |
| 5 | 2.03 MB/s（17.0 Mbps） | **0.10 MB/s（0.8 Mbps）** |

单字段在 0.5–79.8 Mbps 之间跳了 **160 倍**，差分给的是稳定的 17–33 Mbps，
与 curl 单流 2.9–3.1 MB/s（23–24 Mbps）吻合。

隧道内 Ookla（自动选印尼 Palembang）：下行 344 / 178 / 210 Mbps，上行 69 / 95 / 85 Mbps。

## 一个使用提醒

**不要用 `xehn connect` 去接管一个 GUI 已经连上的会话** —— 它会输出
`killed stale core` 并杀掉那个会话。这是设计如此（同一套端口和状态文件不能有两个主人），
但做测试时容易踩到。想测就先用 GUI 断开，或者干脆只做只读探测。

## 升级方式

解压覆盖即可，账号在 `%APPDATA%\xehn\warpscout-account.json`。
如果你之前用非管理员跑过命令行，`dns-guard.json` 可能还在；**这次以管理员身份启动一次**
它会自动把 WLAN 的解析器还原成 DHCP。

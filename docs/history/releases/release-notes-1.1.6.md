# XEHN 1.1.6

> 构建时间：2026-11-10 17:35（buildStamp `20261110-1735`）
> 本版移除源码里内置的 WARP 设备身份，其它行为不变。

## 校验

```
XEHN.1.1.6.zip   SHA256  38ac972b586e1e926268a83daa5c8a22a4f1efd5804817accc542362fbd41779
xehn.exe         SHA256  e5127a7b534e2bd0b86a72a2e1554c23d670045c3bc5445ce66ef824d7f64010
core/mihomo.exe  SHA256  1cde41cfffd3de0aedad63c0a8515e1ce5eea507e8133aed0f637d316c93800a  （未变）
core/psiphon.exe SHA256  3784500a0f734f7b8efc93f2a64fe581e4a5e0c82cd91814fb01f402536a81b2  （未变）
```

## 查到的问题

`warp.go` 里原本写死了一套 WARP 设备身份：

```go
warpPrivateKey = "4OnO86dDLpqJ2U10ODwX3tarx6xlRGLfkmbSBtMgaHg="
warpAddressV6  = "2606:4700:110:8d87:b0ba:4148:5a61:4873"   // 注释原文：someone else's device address
```

注册成功后 `applyAccount` 会覆盖它，所以正常流程看不出来；但注册失败（离线、API 被墙、被限流）
时程序会继续用这套身份去连——等于所有用户共用一个设备。Cloudflare 的 IPv6 是按设备路由的，
借来的地址发出去会被丢弃，表现就是「连上了但不通」。

## 改动

1. **删除内置身份**：`warpPrivateKey`、`warpAddressV6` 默认改为空。
   保留 `warpPublicKey`（Cloudflare 服务端公钥，公开常量）和 `warpAddress = 172.16.0.2`
   （WARP 客户端的固定 IPv4，每台设备相同，且会被账号里的值覆盖）。
2. **护栏** `validateAccountFor`：没有私钥就报
   `尚未注册 WARP 账号：首次连接会自动注册…`；选了 IPv6 但账号没有 v6 地址时提示改用 IPv4，
   不再借用别人的地址。
3. `startAndVerify` 在渲染前校验一次（覆盖自动修复等非连接入口）；
   `repairOnce` 先 `ensureAccount`，避免「重启后自动修复」时进程里没有身份。
4. `newWGTunnel` 不再对地址用 `MustParseAddr`（空值会 panic），改为可选拼接。
5. 订阅模式不需要 WARP 账号，校验对它放行。

## 验证

| 项目 | 结果 |
|---|---|
| 源码残留旧私钥/旧 v6 | 无 |
| 新 `xehn.exe` 内是否含旧私钥 / 旧 v6 | **都不含** |
| 新 `xehn.exe` 内是否含新护栏文案 | 含（证明这是新构建） |
| 空目录首次 `register` | 成功，生成 44 字符新私钥 + **本机专属 v6** `2606:4700:110:831b:…`（与旧值不同） |
| 空目录首次 `scan` | 成功扫出端点并给出延迟（证明「先注册、再扫描」链路完好） |
| 安装包内容 | 10 个条目，**不含** account / state / settings / cache.db / config.yaml / vpngate-* / 日志 |

## 分发提醒

安装包本身是干净的；但**整个文件夹直接拷给别人**时，会把 `warpscout-account.json`、
`state.json`、`settings.json`、`core\cache.db`、`vpngate-*.json` 一起带过去——那就是把本机账号
和设备缓存送人了。README 里已写明这五个文件要先删。

# XEHN 1.1.39 — Psiphon 基础出口、速度排序、完整内核日志

## 1. Psiphon 出口失败

现场：单层 AWG 能连，开 Psiphon 后 5 个基础端点全部秒失败：

```
underlay 数据面不可用 (socks 127.0.0.1:7891): underlay 无响应
（基础协议 outbound 未承载流量）: read tcp ...: wsarecv: ...
```

用实际 Psiphon 配置做本地实验：关掉 TUN、换成单层已验证可用的
`8.35.211.155:500` 后，SOCKS 7891 立刻返回 `HTTP 301/204`，说明规则
`IN-TYPE,SOCKS,WARP` 和配置本身没问题。问题是**基础 AWG 冷启动时只探一次**，
第一次 SOCKS 拨号同时触发 AWG 握手，握手没完成就被判死，于是 5 个端点全被轮换掉。

修复：

- `underlayProbeTimeout` 5s → **15s**，并在窗口内每 300ms 重试，单次最多 4s。
- 探测目标从 `www.gstatic.com:80` 改为 **`1.1.1.1:80`**，不再依赖隧道内的 DNS。
- `socks5Dial` 支持 IP 字面量（ATYP 0x01/0x04），不再把 `1.1.1.1` 当域名解析。
- Psiphon 配置增加 `find-process-mode: always`，保证 `PROCESS-NAME,psiphon.exe,WARP`
  真的命中；否则 psiphon.exe 自己的流量会落到 `MATCH,PSIPHON` 形成回环。

## 2. WARP 单层速度

现场：speedtest 下行 24 Mbps、上行 127 Mbps；客户端自己的 512KB 探针只有
126–496 KB/s。`endpoint_rank` 是 `ping`，端点按延迟挑，低延迟不等于高吞吐。

修复：

- 设置 → 分流规则 → 新增 **「节点排序」** 开关：
  - 关：延迟优先（历史行为）
  - 开：**速度优先**，扫描时对前 4 个候选做吞吐实测，再按速度分层排序
- 已连接时切换会提示「需要重新连接才能生效」，确认后自动重连。

说明：WARP 免费出口的吞吐随端点/时段波动很大；24/127 Mbps 这种上下行不对称
更像是端点下行拥塞或 ISP 对 UDP 的限速。建议先开「速度优先」重连，再对比
`AWG` 与 `WG` 两种协议。

TUN 栈仍默认 `gvisor`。想验证是不是用户态 TCP 栈限制了高 BDP 吞吐，可以在
启动前设置环境变量做 A/B：

```bat
set WARP_TUN_STACK=mixed
xehn.exe
```

`mixed` = 系统 TCP + gvisor UDP；也接受 `system`。默认不设置时行为不变。

## 3. 日志不完整

之前 `xehn.log` 只记录启动诊断、`[connect]` 和 core 的 error/fatal；完整 core
日志只在内存面板里，面板会裁剪（3000 行）并在队列满时丢弃，失败原因很容易被吞掉。

修复：

- 新增 **`core.log`**：每个会话一个分隔头，完整写入 core 的每一行；
- 超过 20 MB 自动轮转为 `core.log.1`；
- `xehn.log` 继续保留程序级日志，两者分工明确。

排查时直接看 `XEHN\core.log`，里面能看到 `match InType/SOCKS`、
`dial WARP ...`、`[TUN] ...` 等完整链路。

## 验证

- `go test ./...` 全绿。
- SOCKS5 IP 目标单测通过（ATYP=0x01 + 1.1.1.1）。
- 真实 Psiphon 配置 + 可用端点：SOCKS 7891 返回 `301`（1.1.1.1）和 `204`（gstatic）。
- `mihomo -t` 接受 `find-process-mode: always`。

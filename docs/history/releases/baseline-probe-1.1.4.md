# 测速基线（1.1.4，修改前）

> 建立时间：2026-11-10 16:55
> 目的：在改「失败阈值」和「握手超时」之前，用可复现的方式记录当前行为，改完用同一基准复测。

## 复现方法

固定三样东西：**同一批节点、同一个前置、同一份代码**。

- 节点：`D:\下载\XEHN.1.1.4\XEHN\vpngate-nodes-v2.json` 里 **韩国 30 个 TCP 中继**（即你 16:26 那轮测的那批）
- 前置：`电信-80-WS 4`（你当时选中的订阅节点）
- 渲染：`probeSubscriptionExitConfig`（订阅节点 + OpenVPN 出站 `dialer-proxy`），与线上同一函数
- 参数：`DefaultProbeConfig()`（TopN=0 全测、512KiB 样本、4s 窗口、单节点 25s、并发 6）

命令（在 warp-client 目录）：

```bash
go test -c -o zzbaseline.exe .
WARP_CLIENT_HOME=<app目录> XEHN_APP_HOME=<app目录> \
XEHN_PROBE_CORE=<app目录>/core/mihomo.exe \
XEHN_BASELINE_TEST=1 XEHN_BASELINE_OUT=baseline.json \
./zzbaseline.exe -test.run TestZZBaselineProbe -test.v
```

## 基线结果

| 指标 | 值 |
|---|---|
| 成功 / 失败 | **23 / 7** |
| 总耗时 | **1 分 07 秒** |
| 最快 | 744 KB/s |
| 中位 | 522 KB/s |
| 最慢（成功） | 99 KB/s（kr-123.109.244.227-1911） |
| 失败原因 | 7 个全部是「OpenVPN 握手未完成: context deadline exceeded」 |

逐节点明细见 `baseline-before.json`（同目录）。

## 本轮要改的两个参数（改前值）

| 参数 | 位置 | 改前 |
|---|---|---|
| `probeMinSampleBytes` | probe_openvpn.go | 64 KiB（4s 窗口内 → 下限 16 KB/s） |
| `openvpnHandshakeTimeout` | wgconf.go | 20 秒（`openvpnWarmupWindow` 自动 = 22 秒） |
| `PerNodeTimeout` | probe_openvpn.go `DefaultProbeConfig` | 25 秒 |

## 已知的判定偏差（本轮要修的）

- 你日志里 `us-142.254.51.93-1395` 在 4 秒窗口收到 **46,480 字节**（≈11.6 KB/s），
  低于 64 KiB 下限 → 被判「失败」。它其实是能用的慢节点。
- 握手超时 20 秒：中继在 20~30 秒之间才握上的会被判死；cfnew 用的是 30 秒。

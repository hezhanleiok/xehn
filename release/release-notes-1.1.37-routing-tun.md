# XEHN 1.1.37 — 分流生效与 TUN 幽灵网卡

## 分流（绕过大陆）

- 切换「规则预设」现在会写一行日志：`规则预设已切换为「绕过大陆」`。
- 如果当前已连接，会弹确认框「需要重新连接才能生效。现在重连？」；确认后自动断开重连，不再出现"设置改了但会话还用旧配置"。
- 每个会话在 `xehn.log` 写一行 `[connect] preset=... tun=... device=...`，排查"分流没生效"先看它。
- Geo 数据不再只查大小：`GeoDataValid` 会用 `mihomo -t` 真正加载 `geosite:cn`、`geosite:geolocation-!cn`、`geoip:cn`。被截断的文件会被拒绝，`DownloadGeoData` 会重新下载覆盖，不再因为"大小够了"跳过。
- `pack.ps1` 打包时跑同一个探针，坏数据直接中止打包。

## TUN

- 根因：sing-tun 用 `MD5("wintun" + deviceName)` 派生 wintun 设备 GUID。默认名字 `Meta` 的 GUID 是 `{0AFD3ED9-02C8-0811-124D-1682118B6574}`，与机器上残留的幽灵设备 `Meta Tunnel` 完全一致。`WintunCreateAdapter` 报 `0xC0000035`（文件已存在），`WintunOpenAdapter` 又打不开幽灵设备，TUN 创建失败。
- 修复：每次连接生成 `tun.device: XEHN-xxxxxx`。名字变 → GUID 变 → 绕开幽灵设备。
- mihomo 把 TUN 创建失败当非致命错误（进程继续提供 mixed 端口）。现在 GUI 通过 `coreTap` 抓 `Start TUN listening error`，连接结果会单独报「TUN 网卡创建失败」；同时 `xehn.log` 记录 `[core] ... level=error ...`。

## 验证

- `go test ./...` 全绿；`go vet` 只有两处既有 unsafe 警告。
- `mihomo -t` 通过 `geosite:cn`（110,177 条）+ `geolocation-!cn`（27,422 条）。
- 解压 1.1.37 启动：`geodataReady=true`、`geodataValid=true`、`proxyMode=custom`。
- 包内 `geosite.dat`：4,353,539 字节，SHA256 `BA8968847BFB82A4F9B0C33DA77B6D95F4F8FE1D7D3BB241A7EBAC6C23B71631`。

## 注意

- TUN 仍需管理员权限；首次点连接会弹「现在以管理员身份重启？」。
- 旧的 `Meta Tunnel` 幽灵设备可以留在设备管理器，不影响新名字；如果其他客户端也用默认 `Meta`，它们仍会撞上它。

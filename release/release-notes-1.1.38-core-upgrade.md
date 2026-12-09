# XEHN 1.1.38 — 内核在线升级

## 之前的行为

`EnsureBinary` 只在 `core\mihomo.exe` **不存在**时下载，而且固定下载
`defaultVersion`/`BundledCoreVersion`（v1.19.33）。已有内核时，设置页的
「检查/下载内核」只会重新探测，不会升级。想换内核只能手动替换文件。

## 现在的行为

设置 → 关于 → **「检查/升级内核」**：

1. 查询 GitHub 最新 mihomo release（`releasesAPI/latest`）。
2. 用 `mihomo -v` 读当前版本，按语义版本比较；不新就直接提示「已是最新」。
3. 有新版本时下载对应资产，优先 plain build，其次 `v1`，再次 `compatible`；
   跳过 `v2`/`v3`（AVX2/AVX-512）和 `go1xx` 变体。
4. 解压到 `core\.core-upgrade-*` 临时目录，先跑 `mihomo -v`，再跑
   `mihomo -t` 的 TUN/DNS/规则探针；两项都通过才替换。
5. 旧内核改名为 `mihomo.exe.bak`，新内核原子替换；替换失败自动回滚。
6. 升级后清空能力探测缓存并重新 `probeCore`。

约束：

- **升级前必须断开连接**：Windows 不允许替换正在运行的 exe。已连接时点按钮
  会提示「升级内核前请先断开连接」。
- GitHub 不可达且本地没有内核时，回退到固定版本下载；本地已有内核则保留不动。
- 内置内核仍是 v1.19.33；在线最新为 v1.19.34（2026-11-11），包含
  `fix: auto route rules for tun`。

## 验证

- `go test ./...` 全绿。
- `LatestRelease` 实测返回 `tag=v1.19.34`，
  asset=`mihomo-windows-amd64-v1.19.34.zip`。
- 本地 HTTP 模拟下载 → 解压 → `mihomo -v` → `mihomo -t` → 替换，全流程通过。
- 资产选择单测：plain build 优先于 compatible/v3/go1xx。

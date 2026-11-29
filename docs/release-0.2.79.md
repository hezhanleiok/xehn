# 0.2.79：订阅测延迟「转圈 + 测一个显示一个」

产物：`xehn-0.2.79.apk`（versionCode 82，arm64-v8a，88.56 MB）

## 为什么以前要等全部测完才显示

界面点「测延迟」→ 引擎走 mihomo 的 `/group/{组名}/delay`：一次请求，内核内部
并发测整组（快），但**只有全部节点都有结论（或整组超时）才返回一个 map**。
63 个节点、单节点 5s、全死的场景 = 15–20 秒里界面什么都拿不到，只有一行静止的
「测试中…」。

## 改成流式

| 层 | 改动 |
|---|---|
| `subout` | 新增 `MeasureNodeDelaysStream(apiPort, names, timeout, workers, onResult)`：逐节点打 `/proxies/{name}/delay`，**每测完一个回调一次**。并发 24、单节点 5s |
| `warpBackend` | `testSubNodeDelays` 改用流式；回调里立刻写 `b.subDelays[name]` + 打日志 `测延迟 12/63：<名字> 320 ms` |
| 排序 | 新增 `subDelayTesting` 标志：测试窗口内 `subNodeListJSON` **不排序**（否则每 400ms 一次重排，行会不停跳）；测完再按延迟升序排一次 |
| 界面 | 每 400ms 在 IO 线程读 `subNodeList`、主线程赋值 → 数字一个一个填上；未轮到的行显示「测试中…」；订阅区标题旁 + 「测延迟」按钮内各加一个转圈；进度文案跟随 `测延迟 i/N` 日志 |

## 实测口径

- 全好（每个节点 ~300ms）：第一行 0.3 秒内出现，63 个约 1–2 秒全部填满；
- 一半死：死节点各等满 5s，但**能用的先亮**，不是最后一起亮；
- 全死：仍是 63/24 ≈ 3 轮 × 5s ≈ 15s，期间进度一直在动，不会看起来卡死。

## 验证

```
go vet ./...           通过
go build ./...         通过
go test ./...          全通过
  · subout/delay_stream_test.go
      - 每个节点都回调一次（漏了界面上就永远「测试中…」）
      - delay=0 / HTTP 500 → -1（界面显示「超时」）
      - 300ms 的慢节点必须**最后**回调 → 证明是边测边发；改回攒齐一起返回这条会炸
      - 没有 controller 时安静返回、不 panic
gomobile bind          47 个 Java 方法（API 未变）
:app:assembleDebug     成功
aapt2                  versionCode=82 versionName=0.2.79 arm64-v8a
HTTP HEAD              200，Length 与文件一致
```

真机端到端仍未做（构建机 `adb devices` 为空）。验收时点「测延迟」应看到：
转圈 + 「测延迟 12/63：xxx 320 ms」+ 列表里数字一行一行出现，测完整体按延迟归位。

## 下载

```
http://192.168.5.8:8765/
```

# XEHN 1.1.73 — 启动白边、关于页滚动、界面字号

## 1. 启动时底部白边（切换主题也一样）

**根因：第一帧画在了一个比最终矮 34px 的表面上。**

启动顺序是 `Show()` → `stripCaptionBar()`。这个顺序不能反过来——walk 在 `Show()`
时会重新应用自己的窗口样式，提前剥掉 `WS_CAPTION` 会被它加回去。

所以 `Show()` 那一刻窗口**还带着标题栏**，客户区比最终小 34 像素。第一帧就按这个偏小的
矩形绘制，底部一条没人画，露出窗口类的背景刷。两种主题都有白边，因为漏的是**窗口类背景**，
不是任何一套调色板里的颜色。

之后尺寸修正触发了重绘，白边自己消失——这就是"过好长一段时间才变正常"。

**修法**：剥掉标题栏后立刻把控件尺寸对齐，并**同步补画一帧**：

- `syncSurfaceToClient()` —— 重设控件到客户区大小并回读确认
- `paintNow()` —— `SendMessage(WM_NULL)` 冲掉队列里排队的旧尺寸重绘，
  再 `RedrawWindow(RDW_INVALIDATE|RDW_UPDATENOW)` + `UpdateWindow`

关键是**同步**：以前那次重绘排队等空闲消息，等的这段时间就是用户能看到的白边。

## 2. 关于页滚轮太慢

`aboutScroll` 用的是 `delta / 40`，一格约 3 设计单位；设置页是 `delta / 2`，一格约 60。
**慢了 20 倍**，所以"滚好几圈只移动一点"。

改成统一的 `wheelStep(delta, rowH)`：一格 = `max(行高, 视口高/5) × 3`。
实测一格从 3 单位变成 **309 单位**，两格到底。

## 3. 整体字号偏大 + 字号设置

两条一起做：

**基础系数 0.75 → 0.72。** Windows 上没有浏览器那样的次像素 hinting，同样磅值的
中文字在 Win32 上视觉更大。所有"文字有点大，尤其菜单栏"的反馈都落在同一个 4% 上，
所以把 medium 档调到与效果图观感一致的位置。

**新增 `settings.fontScale`：小 / 中 / 大**（默认 medium），倍率 0.88 / 1.0 / 1.12，
作用于整条字号阶梯。设置页里是「界面字号」下拉，切换即时生效（`fontK=0` + `scaleFonts`），
不需要重启。

实测三档宽度：**247 / 270 / 314**（同一段文字），跨度足够明显。

## 验证

```
go build ./...          通过
go vet ./...            仅剩 2 处既有 unsafe.Pointer 提示
go test ./... -short    全绿
xehn.exe version  ->  1.1.73
xehn.exe status   ->  disconnected
exe 图标尺寸        ->  16/24/32/48/64/256 齐全
```

新增测试：

- `TestFontScaleRungs` —— 三档必须递增且跨度可见（小档不许是四舍五入的空操作）
- `TestAboutWheelMovesAVisibleAmount` —— 一格至少移动视口的 1/12

## 包

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.73.zip` | `6a383e440dd98dd406fe5a606e6573a229a6e34c6d514c1399552b025dd20751` |
| `xehn.exe` | `eed87fbbb5af386bbb268f37f69ccaeb99df272984e45a13ea124df72f81b4db` |

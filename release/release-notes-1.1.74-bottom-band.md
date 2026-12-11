# XEHN 1.1.74 — 启动底部白边（真正的原因）

前两版都没修对，这次先说清楚为什么。

## 你截图里的 47 像素

我量了你两张截图：**2384×1364**，白条在 `y=1317..1363`，高度 **47px**。
深色主题下那条是纯白 `rgb(255,255,255)`，画布色是 `rgb(6,9,13)`。

47 正好是 **200% 缩放下 `SM_CYCAPTION` 的高度**。白条高度等于标题栏高度——这不是巧合，
它直接指出了原因。

## 根因：读到了一个过期的客户区高度

启动顺序是 `Show()` → `stripCaptionBar()`（顺序不能反，walk 会在 `Show()` 时把样式加回去）。
`stripCaptionBar` 里调用 `SetWindowPos(..., SWP_FRAMECHANGED)` 去掉 `WS_CAPTION`。

**但 `SetWindowPos` 只把非客户区的变更投递给消息队列。** 这整段代码跑在 `mw.Run()` 之前，
队列里没有任何消息被处理过，所以 `ClientBoundsPixels()` 仍然回答**剥标题栏之前**的高度——
矮了正好一个标题栏（200% 下 47px）。

于是：

1. 控件被设成矮 47px；
2. 1.1.73 加的 `syncSurfaceToClient()` 读到这个过期值，和控件当前尺寸一比较——**相等**，
   判定"不需要调整"，直接返回，什么都没做；
3. 首帧按这个偏小的矩形绘制，底部 47px 没人画，露出**窗口类背景刷**（白色）；
4. 消息循环一跑起来，尺寸修正被处理，重绘，白边"自己好了"。

白边在明暗两套主题下都存在，也印证了漏的是**窗口类背景**而不是任何一套调色板。

## 这次的修法（三层）

**第一层：不再相信那个过期值。**
新增 `clientSizeNow()`：用 `GetWindowRect` + `GetClientRect`（不可信时退回
`GetSystemMetrics` 的边框metrics）**直接测量**，不等消息循环。
`stripCaptionBar` 和 `syncSurfaceToClient` 都改用它。

**第二层：绘制路径的尺寸自愈改成"只向大对齐"。**
以前它拿 `ClientBoundsPixels()` 和控件比，两边都是过期值，比较永远相等。
现在拿 `clientSizeNow()` 比，且只增长不缩小。

**第三层：物理兜底 `fillUnderflow()`。**
每帧画完后，把控件**尚未覆盖**的所有行填成画布色。
即使前面两层因为任何未知原因算错了，那一块也只是"没有样式"，不可能再是白色。
正常情况下高度为 0，是一次纯 no-op。

## 验证方式

没有靠"改完就说好了"。写了一个测试**故意按矮 47px 渲染**，复现你截图的状态：

```
short-dark.png  2028x1217
  y 1156..1216  rgb(6,9,13)      <- 底行是画布色，不是白色

short-light.png
  y 1156..1216  rgb(227,234,243) <- 同理
```

另外两个断言：

- `TestNoWhiteBandWhenSurfaceIsShort` —— 两套主题下 underflow 覆盖的行数必须等于差额
- `TestRenderShortSurface` —— 端到端按短表面出图，实测底行颜色

## 验证

```
go build ./...          通过
go vet ./...            仅剩 2 处既有 unsafe.Pointer 提示
go test ./... -short    全绿
xehn.exe version  ->  1.1.74
```

## 包

| 文件 | SHA256 |
|---|---|
| `XEHN.1.1.74.zip` | `9709e303e42d6dac22a2fd1a16f7ec1656b55cecb9e7bf3cf698f86cec45c740` |
| `xehn.exe` | `fa18bee3db313656622ba43b4b4cdff61e4273034dfa1f5efd4980dccf165ebb` |

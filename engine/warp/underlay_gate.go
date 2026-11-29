package warp

import "context"

// underlayGate 串行化「临时把全局 tunFD 清 0 再拨号」的入口。
//
// warp 包的 tunFD / tunMTU 是包级全局：Psiphon 上游、OpenVPN 上游、刷新节点、
// 地区测速都会「保存 → 置 0 → Dial → 恢复」。并发时恢复的是过期值：
// A 保存 225、B 保存 0，B 先恢复 0，A 再恢复 225 覆盖掉新一轮的 fd —— 真机日志里
// 同一批端点反复「握手成功、数据面不通」，就是这条竞态。
//
// 用 channel 而不是 sync.Mutex：等待方可以按 ctx 退出（用户点断开 / 超时），
// 不会卡死在锁上。四个入口只调 Dial、不互相调用，所以不会嵌套死锁
// （OpenUnderlayWithFallback 是逐个调 OpenUnderlay，每次各自获取/释放）。
var underlayGate = make(chan struct{}, 1)

// enterUnderlay 拿到「独占改全局 tunFD」的许可；返回的函数必须 defer 调用。
func enterUnderlay(ctx context.Context) (func(), error) {
	select {
	case underlayGate <- struct{}{}:
		return func() { <-underlayGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

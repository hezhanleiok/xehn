package engine

import (
	"context"
	"sync"
	"testing"
	"time"
)

// 这一组用例锁住「长任务互斥不能因为某次卡住就把界面永久卡死在忙」。
//
// 2026-11-29 用户报：「软件节点偶尔出现卡顿，点击启动按钮取消或启动会没反应」，
// 以及「测速点了没反应」。
//
// 现场的机制是这样的（见 tryLongTask / registerLongTask）：
//
//	release, busy := tryLongTask()   // TryLock 全局 longTaskMu
//	if busy { return "已有任务在进行" }
//	defer release()                  // 只有 goroutine 正常返回到这里才会解锁
//
// 解锁完全依赖那个 goroutine 走到 defer。而长任务里有很多「不响应 ctx 的阻塞
// 调用」（DNS 解析、net.LookupIP、底层 socket 读写、gomobile 回调）。只要有一次
// 卡在里面，longTaskMu 就一直被持有 —— 之后**所有**刷新 / 测速都会立刻返回
// 「已有任务在进行」，用户在界面上看到的就是「点了没反应」，而且重启 App 才好
// （进程内全局锁）。
//
// 正确的形状：互斥锁只保护「登记/摘除」这个瞬时操作，卡住的任务由 ctx 取消 +
// 一个独立的 watchdog 负责，不能让 UI 的可操作性依赖某个 goroutine 是否返回。

// resetLongTaskForTest 清空长任务状态，避免用例之间互相污染（令牌是包级全局）。
func resetLongTaskForTest(t *testing.T) {
	t.Helper()
	(&Engine{}).forceReleaseLongTask()
	t.Cleanup(func() { (&Engine{}).forceReleaseLongTask() })
}

// withStuckAfter 临时把卡死阈值调到毫秒级：生产值是 90s，测试里等不起，
// 但「卡住会被接管」这条逻辑必须验证。
func withStuckAfter(t *testing.T, d time.Duration) {
	t.Helper()
	old := longTaskStuckAfter
	longTaskStuckAfter = d
	t.Cleanup(func() { longTaskStuckAfter = old })
}

// 卡住的任务不应该永久阻塞后续任务（当前实现会阻塞，这个用例就是要暴露它）。
func TestLongTaskStuckDoesNotBlockNext(t *testing.T) {
	resetLongTaskForTest(t)
	withStuckAfter(t, 50*time.Millisecond)
	e := &Engine{}
	// 模拟一个「拿到令牌之后永远不返回」的任务。
	stuckRelease, busy := e.tryLongTaskCtx(context.Background())
	if busy {
		t.Fatal("第一个任务不该被判忙")
	}
	_ = stuckRelease // 故意不调用：模拟 goroutine 卡死在不可中断的阻塞调用里

	// 立刻（阈值内）应该还是忙 —— 不能一卡就无脑接管，那等于没有互斥。
	if _, b := e.tryLongTaskCtx(context.Background()); !b {
		t.Fatal("阈值内不该接管：那等于取消了互斥，两个任务会抢同一个全局 tunFD")
	}
	// 超过阈值之后必须能接管，否则界面永久卡在「忙」。
	time.Sleep(80 * time.Millisecond)
	release2, busy2 := e.tryLongTaskCtx(context.Background())
	if busy2 {
		t.Fatal("上一个任务卡住超过阈值，仍然被判忙 —— 用户看到的就是「点了没反应」。" +
			"互斥不能依赖前一个 goroutine 返回")
	}
	release2()
}

// 两个任务确实不能并发跑（这条约束要保留：它们会抢全局 tunFD）。
func TestLongTaskMutualExclusionStillHolds(t *testing.T) {
	resetLongTaskForTest(t)
	e := &Engine{}
	release1, busy1 := e.tryLongTaskCtx(context.Background())
	if busy1 {
		t.Fatal("第一个任务不该被判忙")
	}
	if _, busy2 := e.tryLongTaskCtx(context.Background()); !busy2 {
		t.Fatal("两个长任务同时跑会互相覆盖全局 tunFD，必须互斥")
	}
	release1()
	// 释放之后必须能再拿。
	release3, busy3 := e.tryLongTaskCtx(context.Background())
	if busy3 {
		t.Fatal("上一个任务正常释放后，下一个不该被判忙")
	}
	release3()
}

// ctx 取消就该让「忙」消失：用户点了「停止」之后不该还一直被拒。
func TestLongTaskCancelClearsBusy(t *testing.T) {
	resetLongTaskForTest(t)
	e := &Engine{}
	ctx, cancel := context.WithCancel(context.Background())
	release, busy := e.tryLongTaskCtx(ctx)
	if busy {
		t.Fatal("第一个任务不该被判忙")
	}
	// 模拟「用户点停止」：任务被取消，但它自己还没走到 release。
	cancel()
	// 给取消传播一点时间。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, b := e.tryLongTaskCtx(context.Background()); !b {
			// 已经能拿到：把这次试探的锁还回去，避免影响后续断言。
			e.forceReleaseLongTask()
			release()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	release()
	t.Fatal("任务被取消后仍然判忙：用户点了停止却还是「点了没反应」")
}

// 并发争抢时只能有一个赢家（不能因为改了实现就丢掉互斥）。
func TestLongTaskConcurrentOnlyOneWins(t *testing.T) {
	resetLongTaskForTest(t)
	e := &Engine{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	releases := make([]func(), 0, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, busy := e.tryLongTaskCtx(context.Background()); !busy {
				mu.Lock()
				wins++
				releases = append(releases, r)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d 个并发任务里 %d 个拿到了锁，必须只有 1 个", 8, wins)
	}
	for _, r := range releases {
		r()
	}
}

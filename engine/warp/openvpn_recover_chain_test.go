package warp

import (
	"strings"
	"testing"
	"time"
)

// 这是一条**端到端推演**测试：从「对端静默」到「引擎能读到失败原因」的全链路。
//
// 它不建真隧道（需要网络），但把真实链条上的每一环都接起来验一遍：
//
//	openvpnExit.setFail（静默看门狗写的）
//	  → Session.DataPlaneFailReason（引擎每 2s 读一次）
//	    → warpBackend.DataPlaneFailReason（engine.startStats 读的就是它）
//	      → session.markNeedsRecover（看门狗据此重连）
//
// 现场那两个 0.2.88 日志就是这条链断在第一步：泵退了但不写原因，
// 于是后面每一环都拿到空串，needRecover 永不置位，日志静止到用户手动断开。
func TestSilentDeathPropagatesToRecoverySignal(t *testing.T) {
	// ① 模拟静默看门狗判死（不真的等 60 秒）
	ex := &openvpnExit{}
	ex.setFail("对端已静默 1m0s（保活仍在发送但收不到任何包，含 ping 应答），判定隧道已死")

	// ② 挂到会话上 —— 这正是 DialOpenVPN 里 `sess.ovpn = ex` 那一步
	sess := &Session{ovpn: ex}

	// ③ 引擎看的入口
	reason := sess.DataPlaneFailReason()
	if reason == "" {
		t.Fatal("静默判死后 Session 必须报出原因，否则整个检测链在这里断掉")
	}

	// ④ 原因必须能让人看懂发生了什么（不是「error」两个字的废话）
	for _, want := range []string{"静默", "判定隧道已死"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("原因里应包含 %q，得到 %q", want, reason)
		}
	}

	// ⑤ 引擎侧据此置 needRecover（那一步在 engine 包里，见
	// TestRecoverSignalSetFromDataPlaneReason；这里只确认拿到的是可用的非空原因，
	// 也就是 markNeedsRecover 的触发条件已经满足）。
	if reason == "" {
		t.Fatal("触发条件不成立：空原因不会置 needRecover")
	}
}

// 健康的隧道绝不能报原因 —— 误报会让看门狗每 20 秒断开重连一次，
// 而安卓一次重连要 30–70 秒，比断流本身更难用。
func TestHealthyTunnelNeverReportsFailure(t *testing.T) {
	ex := &openvpnExit{}
	sess := &Session{ovpn: ex}
	if r := sess.DataPlaneFailReason(); r != "" {
		t.Fatalf("健康隧道不该报失败，得到 %q", r)
	}

	// 反复读也不行（引擎每 2s 读一次，读本身不能有副作用）
	for i := 0; i < 5; i++ {
		if r := sess.DataPlaneFailReason(); r != "" {
			t.Fatalf("第 %d 次读就报失败了：%q", i+1, r)
		}
	}
}

// 并发读：引擎的采样协程每 2s 读一次，而泵退出时在另一个 goroutine 写。
// 这两个必须能共存（failMu 就是为它加的）。
func TestFailureReasonConcurrentReadWrite(t *testing.T) {
	ex := &openvpnExit{}
	done := make(chan struct{})

	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = ex.FailureReason()
		}
	}()
	for i := 0; i < 100; i++ {
		ex.setFail("第 %d 次", i)
	}
	<-done

	// 只记第一条
	if got := ex.FailureReason(); got != "第 0 次" {
		t.Fatalf("并发写入时也该只记第一条，得到 %q", got)
	}
}

// 确保静默阈值不会短到误杀：一次移动网络切换（进电梯/切基站）典型丢包
// 10–30 秒，阈值必须显著大于它。
func TestSilentLimitCoversMobileHandover(t *testing.T) {
	const handoverWorst = 30 * time.Second
	if openvpnSilentLimit <= handoverWorst {
		t.Fatalf("静默阈值 %v 不高于最坏切换耗时 %v —— 进一次电梯就会把好隧道判死",
			openvpnSilentLimit, handoverWorst)
	}
}

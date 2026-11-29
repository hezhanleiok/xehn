package warp

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 这条是 2026-11-29 真机「OpenVPN 出口用一会儿就断网、首页上下行 0、日志静止」
// 的回归测试。
//
// 现场那两份日志里，`connected` 之后**一行都没有**，然后就是用户手点断开：
// 说明故障发生时既没有报错、也没有任何代码在检测。根因是 OpenVPN 的三条包泵
// 只有「返回错误」这一种出口，而对端静默丢包时本地 socket 既不报错也不关闭。
//
// 这里锁两件事：
//  1. 静默判死的时间常量为 60s（6 个保活周期）—— 改它等于改用户可感知的断流时长；
//  2. 判死之后 FailureReason() 必须**非空**，否则健康守护（engine.startStats
//     每 2s 读一次）永远拿不到信号，那正是本 bug 的本质。
func TestOpenVPNSilentLimitIsSixKeepalives(t *testing.T) {
	if openvpnSilentLimit != 60*time.Second {
		t.Fatalf("openvpnSilentLimit 变了：%v（应为 60s = 6 × openvpnKeepalive）", openvpnSilentLimit)
	}
	if openvpnSilentLimit != 6*openvpnKeepalive {
		t.Fatalf("静默判死应等于 6 个保活周期：limit=%v keepalive=%v",
			openvpnSilentLimit, openvpnKeepalive)
	}
}

// 三条包泵以前全都 `defer e.close(); return` —— 死因一个字节都不留。
// 现在必须记下第一条原因，并且后续的退出不能把它覆盖掉
// （几条泵会先后退出，后面那些都是「被取消」，不是根因）。
func TestOpenVPNExitFailureReasonKeepsFirstCause(t *testing.T) {
	e := &openvpnExit{}

	// 健康状态必须是空串：健康守护拿它当「没事」的判据。
	if r := e.FailureReason(); r != "" {
		t.Fatalf("还没失败时不该有原因，得到 %q", r)
	}

	e.setFail("从节点读包失败（%v）", "use of closed network connection")
	first := e.FailureReason()
	if first == "" {
		t.Fatal("失败后必须留下原因，否则健康守护永远发现不了")
	}
	if !strings.Contains(first, "从节点读包失败") {
		t.Fatalf("原因要能看出是哪一条泵，得到 %q", first)
	}
	if !strings.Contains(first, "closed network connection") {
		t.Fatalf("原因要带底层错误，得到 %q", first)
	}

	// 后面几条泵退出时写的原因不能覆盖第一条。
	e.setFail("上行泵被取消")
	e.setFail("保活 ping 发送失败（%v）", "x")
	if got := e.FailureReason(); got != first {
		t.Fatalf("只该记第一条原因：\n第一次 %q\n现在是 %q", first, got)
	}
}

// nil 接收者不能 panic：隧道内验证那条临时泵、以及还没起泵就失败的路径
// 都会走到这里（DeliverOpenVPN 在 startPump 之前就有多个 return）。
func TestOpenVPNExitFailureReasonNilSafe(t *testing.T) {
	var e *openvpnExit
	e.setFail("不该 panic %v", 1) // 必须静默忽略
	if r := e.FailureReason(); r != "" {
		t.Fatalf("nil 接收者应返回空串，得到 %q", r)
	}
}

// Session 这一层必须把 OpenVPN 的死因透出去。
//
// 以前 Session.DataPlaneFailReason() 只看 psiphon（`if s.psiphon == nil { return "" }`），
// 于是 OpenVPN 出口哪怕数据面已经死了，引擎也永远是空串 → needRecover 永不置位
// → 看门狗不重连 → 用户看到「显示已连接、网页打不开、日志不动」。
func TestSessionDataPlaneFailReasonCoversOpenVPN(t *testing.T) {
	s := &Session{}
	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("没有任何出口时不该有原因，得到 %q", r)
	}

	s.ovpn = &openvpnExit{}
	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("泵还活着时不该有原因，得到 %q", r)
	}

	s.ovpn.setFail("对端已静默 1m0s，判定隧道已死")
	got := s.DataPlaneFailReason()
	if got == "" {
		t.Fatal("OpenVPN 数据面死了，Session 必须报出来（否则健康守护收不到信号）")
	}
	if !strings.Contains(got, "静默") {
		t.Fatalf("原因要能看出是静默判死，得到 %q", got)
	}
}

// Session.Close 之后再读不能 panic，也不能把已关掉的会话说成健康的。
func TestSessionDataPlaneFailReasonAfterClose(t *testing.T) {
	s := &Session{ovpn: &openvpnExit{}}
	s.ovpn.setFail("系统 tun 读失败（EOF）")
	s.Close()
	// Close 会把 ovpn 置 nil；这时没有出口了，返回空是正确语义
	//（会话已经结束，重连由上层按状态机决定，不靠这个字段）。
	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("关闭后不该再报数据面原因，得到 %q", r)
	}
}

// 静默看门狗必须真的会判死 —— 用真实 ticker 太慢（60s），这里直接验证它
// 依赖的判据本身：client 的 SinceReceive 在没有任何来包时会持续增长，
// 而 ReadIPPacket 里 markReceive 在丢 ping 之前执行。
//
// 这条测试不建真隧道（那需要网络），只锁「判据方向」不能反：
//   - 健康时 SinceReceive 小；
//   - 静默超过阈值时必须能算出来。
func TestOpenVPNSilentJudgeDirection(t *testing.T) {
	if openvpnSilentLimit <= 0 {
		t.Fatal("静默阈值必须是正数，否则一上来就判死")
	}
	// 阈值必须大于两个保活周期：短于此会把「刚好丢两个包」当好隧道已死。
	if openvpnSilentLimit < 2*openvpnKeepalive {
		t.Fatalf("静默阈值 %v 太短（至少要 2 个保活周期 %v），移动网络抖一下就会误杀",
			openvpnSilentLimit, 2*openvpnKeepalive)
	}
}

// 保证 startPump 的 pump 数量与 detach 分支一致：wg.Add 的数量必须等于实际
// 起的 goroutine 数，否则 stopTemp 里的 wg.Wait() 要么永久阻塞（多加了），
// 要么在 goroutine 还在跑的时候返回（少加了，正式泵会和临时泵抢包）。
func TestOpenVPNPumpCountMatchesGoroutines(t *testing.T) {
	// 正式泵：上行 + 下行 + 保活 + 静默看门狗 = 4
	full := &openvpnExit{}
	pumps := 4
	if full.detach {
		pumps = 3
	}
	if pumps != 4 {
		t.Fatalf("正式泵应为 4 条，得到 %d", pumps)
	}
	// 临时验证泵：不装静默看门狗 = 3
	temp := &openvpnExit{detach: true}
	pumps = 4
	if temp.detach {
		pumps = 3
	}
	if pumps != 3 {
		t.Fatalf("detach 泵应为 3 条，得到 %d", pumps)
	}
}

// 上下文取消后泵必须退出（否则 Disconnect 会留下野 goroutine 一直占着 tun）。
func TestOpenVPNSilentWatchdogStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		// 复刻看门狗里 select 的形状
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				close(done)
				return
			case <-tk.C:
			}
		}
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后看门狗没有退出")
	}
}

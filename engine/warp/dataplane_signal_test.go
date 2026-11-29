package warp

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestSessionDataPlaneFailReasonWithoutPsiphonIsEmpty 确认非赛风会话不会误报。
//
// 这个判据会让看门狗**立刻断开重连**，误报的代价是一次无谓的重连（几十秒），
// 所以只有真的叠了 Psiphon 才允许有值。
func TestSessionDataPlaneFailReasonWithoutPsiphonIsEmpty(t *testing.T) {
	s := &Session{}
	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("普通会话不该报数据面失败，得到 %q", r)
	}
	var nilSess *Session
	if r := nilSess.DataPlaneFailReason(); r != "" {
		t.Fatalf("nil 会话不该报数据面失败，得到 %q", r)
	}
}

// TestSessionDataPlaneFailReasonFromNotice 走一遍真机那条 warning 的完整路径。
//
// 真机日志（2026-11-28，订阅 + 赛风 NL）：
//
//	[session] connecting -> connected
//	[psiphon] Psiphon Warning: dial packet tunnel channel failed: ...#678: EOF
//
// 注意这条回执**在 connected 之后**才到 —— 所以判据必须能在运行期读到，
// 而不是只在连接阶段读一次（那就是我第一版写错的地方）。
func TestSessionDataPlaneFailReasonFromNotice(t *testing.T) {
	ex := newPsiphonExit("NL")
	ex.packetTunnel = true
	s := &Session{psiphon: ex}

	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("还没失败回执时不该报，得到 %q", r)
	}
	ex.handleNotice(noticeJSON("Warning",
		`{"message":"dial packet tunnel channel failed: psiphon.(*Tunnel).DialPacketTunnelChannel#605: psiphon.(*Tunnel).dialChannel#692: psiphon.(*Tunnel).dialChannel.func2#678: EOF"}`), nil)

	r := s.DataPlaneFailReason()
	if r == "" {
		t.Fatal("收到失败回执后必须能报出原因，否则「已连接、上下行 0」永远不会被自愈")
	}
	if !strings.Contains(r, "EOF") {
		t.Fatalf("原因里应保留底层错误（便于定位），得到 %q", r)
	}
}

// TestSessionDataPlaneFailReasonClearedByReset 确认重连前的 reset 会清掉失败态。
//
// 不清的话：换前置重连成功后，采样器仍读到上一轮的失败回执，立刻再要求重连 ——
// 变成无限重连循环，比不修更糟。
func TestSessionDataPlaneFailReasonClearedByReset(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	ex.handleNotice(noticeJSON("Warning",
		`{"message":"dial packet tunnel channel failed: boom"}`), nil)
	s := &Session{psiphon: ex}
	if s.DataPlaneFailReason() == "" {
		t.Fatal("前置条件不成立：应该已经记录失败")
	}
	ex.resetDataPlane()
	if r := s.DataPlaneFailReason(); r != "" {
		t.Fatalf("reset 之后必须清空，否则会无限重连；得到 %q", r)
	}
}

// TestSessionDataPlaneFailReasonSurvivesAfterReady 确认「就绪」不会掩盖数据面失败。
//
// readyNow()（SOCKS + 隧道）和数据面是两件事：真机上这两个条件**同时成立**，
// 而网页依然打不开。如果判据被就绪状态挡住，这个 bug 就永远抓不到。
func TestSessionDataPlaneFailReasonSurvivesAfterReady(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	ex.socksPort.Store(45678)
	ex.readyFlag.Store(1) // 隧道已建立
	ex.handleNotice(noticeJSON("Warning",
		`{"message":"dial packet tunnel channel failed: EOF"}`), nil)
	s := &Session{psiphon: ex}

	if !ex.readyNow() {
		t.Fatal("前置条件不成立：应该已经就绪")
	}
	if s.DataPlaneFailReason() == "" {
		t.Fatal("就绪不等于能用：数据面失败必须仍然可见")
	}
	// 反过来也成立：数据面失败不影响「就绪」判断，两个维度不能混。
	if !ex.readyNow() {
		t.Fatal("数据面失败不该改写就绪状态（否则重试逻辑会混乱）")
	}
}

// TestWaitDataPlaneZeroTimeoutIsFast 守住「连接阶段不等待」。
//
// 这是连接速度的直接相关项：真机对比 FlClash 时，每个节点连接都要多跑一段时间。
// 只要这里退化成「等满窗口」，每次连接就会多花几秒到一分钟。
func TestWaitDataPlaneZeroTimeoutIsFast(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	start := time.Now()
	if err := ex.waitDataPlane(context.Background(), 0); err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("timeout=0 必须立即返回，实际用了 %s", d)
	}
}

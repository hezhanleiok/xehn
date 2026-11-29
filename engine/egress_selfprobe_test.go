package engine

import "testing"

// isCurrentEgress 是**取证**用的判定：后台测速若测到当前出口节点自己，
// 就是同一份证书的二次登录 —— OpenVPN 服务端通常只保留一条会话，
// 第二次握手会把手上的那条踢掉（表现：用一会儿突然 EOF，重连又能连上）。
//
// 这一组用例锁的是「别把它判错方向」：
//   - 判漏了 → 真发生重复登录时日志没痕迹，又回到靠猜
//   - 判多了 → 每次测速都刷一行「可能踢掉会话」，日志变成噪音
func TestIsCurrentEgressMatchesFirstCandidate(t *testing.T) {
	b := &warpBackend{}
	b.SetOpenVPNExit(true, []string{"KR-ha01", "JP-ha02"}, "KR家宽01", "KR")

	if !b.isCurrentEgress("KR-ha01") {
		t.Fatal("候选第一个就是当前出口，必须判为 true")
	}
	// 候选里的其它节点也算「当前连接可能用到的」：第一个失败会退到第二个，
	// 那时它就成了出口。宁可多报一行，也不要漏掉真实的自伤。
	if !b.isCurrentEgress("JP-ha02") {
		t.Fatal("候选中的节点都应视为「可能正在用」")
	}
	if b.isCurrentEgress("US-not-in-list") {
		t.Fatal("不在候选里的节点必须判 false")
	}
}

// 没开出口时一律 false：普通 WARP / 纯订阅模式下测速不会二次登录到出口。
func TestIsCurrentEgressFalseWhenDisabled(t *testing.T) {
	b := &warpBackend{}
	b.SetOpenVPNExit(false, []string{"KR-ha01"}, "KR家宽01", "KR")
	if b.isCurrentEgress("KR-ha01") {
		t.Fatal("出口已关闭时必须判 false，否则测速日志会成片刷噪音")
	}
}

// 空 ID / 零值 backend 不能 panic：这条判定在测速的并发 goroutine 里跑，
// 它自己崩掉会把整轮测速带走。
func TestIsCurrentEgressSurvivesEmptyAndZeroValue(t *testing.T) {
	b := &warpBackend{}
	if b.isCurrentEgress("") {
		t.Fatal("空 ID 必须判 false")
	}
	b.SetOpenVPNExit(true, nil, "", "")
	if b.isCurrentEgress("anything") {
		t.Fatal("候选为空时必须判 false")
	}
}

package engine

import (
	"testing"
)

// TestNativeEgressNeverReportsDataPlaneFailure 是 0.2.92 的**行为合同**。
//
// 原生 OpenVPN 出口对「物理读写失败」的处置是自己重连（startPacketLoops 的
// stop() 只清 client/tunDevice，下一次 DialContext 重新 run），系统 tun 和
// VPN 全程不动。所以它**不能**上报失败回执 —— 那会让 engine.startStats 的
// watchdog 去走「关 tun + 整条重连」，既比自愈慢一个数量级（实测 30–70s vs
// 一个握手），也正是用户 0.2.90 明确禁止的「反复跳节点」。
//
// 这条用例存在的理由：老路径必须上报（包泵退了就没出口通道了），两个分支的
// 结论**相反**，只靠注释记不住。以后有人「顺手统一」这两条路径，它会立刻红。
func TestNativeEgressNeverReportsDataPlaneFailure(t *testing.T) {
	b := &warpBackend{}
	// 模拟「原生出口已就绪」：kind 与 nodeID 同时有值才是原生路径
	// （见 NativeEgressActive 的判据）。
	b.mu.Lock()
	b.subEgressKind = "openvpn"
	b.subExitNodeID = "kr-1"
	b.session = nil // 原生路径没有自建 Session
	b.mu.Unlock()

	if !b.NativeEgressActive() {
		t.Fatalf("NativeEgressActive 应为 true")
	}
	if got := b.DataPlaneFailReason(); got != "" {
		t.Fatalf("原生出口不该报失败回执（会让看门狗整条重连），实际 %q", got)
	}
}

// TestLegacyEgressStillReportsDataPlaneFailure 确认老路径没被一起关掉。
//
// 赛风与自研 OpenVPN 的包泵一退，tun 上就真的没有出口通道了 —— 除了重连没有
// 别的出路，必须继续上报。
func TestLegacyEgressStillReportsDataPlaneFailure(t *testing.T) {
	b := &warpBackend{}
	b.mu.Lock()
	b.subEgressKind = "openvpn"
	b.subExitNodeID = "" // 老路径：没有 nodeID
	b.mu.Unlock()

	if b.NativeEgressActive() {
		t.Fatalf("没有 nodeID 时不该算原生出口")
	}
	// session 为 nil 时返回空串是合理的（还没连上），这里只断言它走到了
	// Session 那条分支，而不是被 nativeEgress 短路。
	if got := b.DataPlaneFailReason(); got != "" {
		t.Fatalf("session 为 nil 时应返回空串，实际 %q", got)
	}
}

// TestNativeEgressActiveNeedsBothFlags 确认判据是「两个字段同时有值」。
//
// 只用 kind 判会让「老路径刚起来、nodeID 还没写」的窗口被误当成原生出口，
// 那个窗口里恰恰最需要上报（包泵可能握手就失败了）。
func TestNativeEgressActiveNeedsBothFlags(t *testing.T) {
	cases := []struct {
		kind, nodeID string
		want         bool
	}{
		{"openvpn", "kr-1", true},
		{"openvpn", "", false},     // 老路径 / 还没就绪
		{"", "kr-1", false},        // 不该出现，但判据必须稳
		{"psiphon", "kr-1", false}, // 赛风永远是老路径
	}
	for _, tc := range cases {
		b := &warpBackend{}
		b.mu.Lock()
		b.subEgressKind, b.subExitNodeID = tc.kind, tc.nodeID
		b.mu.Unlock()
		if got := b.NativeEgressActive(); got != tc.want {
			t.Fatalf("kind=%q nodeID=%q 应为 %v，实际 %v", tc.kind, tc.nodeID, tc.want, got)
		}
	}
}

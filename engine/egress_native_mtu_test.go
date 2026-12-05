package engine

import (
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

// 这一组用例把「OpenVPN(UDP) 出口的 MTU 账」钉死。
//
// 背景：0.2.92–0.2.106 把出口 MTU 写死成 1220，算式是「1280 - 60」，而 60 只
// 覆盖了外层 IP(20)+UDP(8)+WG 头尾，**漏掉了 OpenVPN 自己的封装**。于是：
//
//	1280 前置：1220 + 41(OpenVPN) + 28(外层 IP/UDP) = 1289 > 1280 → 每个满包分片
//	1200 前置（wwarp 内层）：1220 > 1200 直接越界
//
// 分片的后果不是「慢一点」：丢任一片整包报废，openvpn 只能重传，真机表现就是
// 「连上了，只有几百 KB/s」。用户报的「改了 MTU 之后 OpenVPN/赛风出口变慢」，
// 时间点与这次 MTU 改动重合，所以这一层必须能被测试守住。

// TestOpenVPNMTUNeverOverflowsFront 是核心合同：满尺寸的外层 IP 包不能超过前置 MTU。
func TestOpenVPNMTUNeverOverflowsFront(t *testing.T) {
	// 0.2.107 的封装预算（外层 IP/UDP + opcode + session-id + packet-id + AEAD + 余量）。
	const budget = nativeOpenVPNUDPOverhead + 41 - 16 // 88 + 最坏 OpenVPN 41 − 已含余量 16
	for _, front := range []int{1200, 1220, 1280, 1300, 1400, 1500} {
		capMTU := nativeOpenVPNMTUFor(front)
		if capMTU == 0 {
			continue // 前置过小：不写 mtu，由调用方报告
		}
		if capMTU%8 != 0 {
			t.Fatalf("前置 %d → mtu %d 不是 8 的倍数", front, capMTU)
		}
		// 满包 = mtu(IP 包) + OpenVPN 封装 41 + 外层 IP/UDP 28
		if outer := capMTU + 41 + 28; outer > front {
			t.Fatalf("前置 %d → mtu %d，外层满包 %d 已越界（必分片）", front, capMTU, outer)
		}
		if capMTU >= front {
			t.Fatalf("前置 %d → mtu %d 根本没压", front, capMTU)
		}
	}
	_ = budget
}

// TestOpenVPNMTUDefaults 锁住两个已知前置的具体数字，避免「顺手改一改」。
func TestOpenVPNMTUDefaults(t *testing.T) {
	// 普通前置（wg/awg/masque 系统 tun 都是 1280）：1280 − 88 = 1192。
	if got := nativeOpenVPNMTUFor(1280); got != 1192 {
		t.Fatalf("前置 1280 的出口 MTU 应为 1192，得到 %d", got)
	}
	// wwarp 前置（内层 1280 − 80 = 1200）：1200 − 88 = 1112。
	if got := warp.FrontMTUFor("wwarp", 1280); got != 1200 {
		t.Fatalf("wwarp 前置 MTU 应为 1200，得到 %d", got)
	}
	if got := nativeOpenVPNMTUFor(warp.FrontMTUFor("wwarp", 1280)); got != 1112 {
		t.Fatalf("wwarp 前置下出口 MTU 应为 1112，得到 %d", got)
	}
	// 未知（0）按 1280 算，不能返回 0（那会退回内核默认 1500，必然分片）。
	if got := nativeOpenVPNMTUFor(0); got != 1192 {
		t.Fatalf("前置未知时应按 1280 算得 1192，得到 %d", got)
	}
	// 前置过小时不压（返回 0 由调用方报告），不能给出 1000 以下的荒谬值。
	if got := nativeOpenVPNMTUFor(1100); got != 0 {
		t.Fatalf("前置 1100（< 下限+封装）应返回 0，得到 %d", got)
	}
}

// TestOldMTUAccountWouldFragment 把旧账的失败钉成断言：1220 在 1280 前置下越界。
// 这条用例不改产品行为，只保证「为什么必须改」这件事不会在文档里被忘掉。
func TestOldMTUAccountWouldFragment(t *testing.T) {
	const oldCap = 1220
	if outer := oldCap + 41 + 28; outer <= 1280 {
		t.Fatalf("旧账 1220 在 1280 前置下居然没越界（%d），那这次改动的前提就不成立", outer)
	}
}

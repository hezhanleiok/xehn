package warp

import (
	"testing"
	"time"
)

// 这一组用例锁住「WARP 前置协议该按什么顺序试」。
//
// 2026-11-29 真机根因：一条网络里只要 masque 成功过一次，
// rememberUnderlayHint() 就把它钉在第一位，之后每一轮（连接 / 刷新节点 /
// 测速）都先试 masque，wg/awg 根本没机会上。用户实测同一个韩国节点：
//
//	订阅模式（不经 WARP）      ≈19059 KB/s
//	WARP 模式（masque 前置）   ≈90 KB/s
//
// 而 wg/awg 是内核态 WireGuard、masque 是用户态 HTTP/3 CONNECT-IP，
// 在用户的网络里前者快一个量级。所以「上次成功」不能无条件等于「下次优先」：
// masque 是逃生通道，它成功只说明快协议当时走不通。

func containsProto(list []string, p string) bool {
	for _, x := range list {
		if x == p {
			return true
		}
	}
	return false
}

// masque 当 hint 时不能被提到第一位（它只是逃生通道）。
func TestOrderProtosMasqueHintDoesNotWinFirstSlot(t *testing.T) {
	got := orderUnderlayProtos(protoAWG, protoMASQUE, false)
	if len(got) == 0 {
		t.Fatal("返回空列表")
	}
	if got[0] == protoMASQUE {
		t.Fatalf("masque 被提到第一位：%v（hint 是逃生通道，不该抢快协议的位置）", got)
	}
	if got[0] != protoAWG {
		t.Fatalf("第一位应是用户选的 awg，得到 %v", got)
	}
	// 仍必须保留 masque 作为回退：wg/awg 全不通时还要靠它。
	if !containsProto(got, protoMASQUE) {
		t.Fatalf("masque 从回退列表里丢了：%v（awg 被封时就没逃生通道了）", got)
	}
}

// wg/awg 当 hint 时，用户显式选的协议仍排第一（都是快协议，尊重选择）。
func TestOrderProtosFastHintWinsFirstSlot(t *testing.T) {
	// 用户选 wg、历史 hint 是 awg：两个都是快协议，按用户选的走。
	got := orderUnderlayProtos(protoWG, protoAWG, false)
	if len(got) == 0 || got[0] != protoWG {
		t.Fatalf("用户选的 wg 应排第一，得到 %v", got)
	}
	if !containsProto(got, protoAWG) {
		t.Fatalf("hint 的 awg 不该从列表里丢掉：%v", got)
	}
	// 用户没选（pref 空 → 默认 awg）、hint 是另一个快协议时，hint 也不该
	// 把 awg 挤掉：默认协议本身就是快协议。
	got = orderUnderlayProtos(protoAWG, protoAWG, false)
	if len(got) == 0 || got[0] != protoAWG {
		t.Fatalf("awg 作为 hint 应排第一，得到 %v", got)
	}
}

// 「快协议刚失败过」时，才允许把 masque 提到前面 —— 这正是 hint 机制
// 原本要省的 60s+20s 白烧。
func TestOrderProtosMasqueFirstWhenFastProtoRecentlyFailed(t *testing.T) {
	got := orderUnderlayProtos(protoAWG, protoMASQUE, true)
	if len(got) == 0 || got[0] != protoMASQUE {
		t.Fatalf("wg/awg 刚失败时应先试 masque 省时间，得到 %v", got)
	}
}

// 列表里不能有重复项（重复会让预算被同一个协议吃掉两遍）。
func TestOrderProtosNoDuplicates(t *testing.T) {
	for _, hint := range []string{"", protoAWG, protoWG, protoMASQUE, protoMASQUEH2} {
		for _, pref := range []string{protoAWG, protoWG, protoMASQUE} {
			for _, failed := range []bool{false, true} {
				got := orderUnderlayProtos(pref, hint, failed)
				seen := make(map[string]bool, len(got))
				for _, p := range got {
					if p == "" {
						t.Fatalf("列表里出现空协议名：%v（pref=%s hint=%s）", got, pref, hint)
					}
					if seen[p] {
						t.Fatalf("协议重复 %q：%v（pref=%s hint=%s）", p, got, pref, hint)
					}
					seen[p] = true
				}
				// 四个协议一个都不能少：任何一个都可能是唯一能过的那条路。
				for _, want := range []string{protoAWG, protoWG, protoMASQUE, protoMASQUEH2} {
					if !seen[want] {
						t.Fatalf("少了 %q：%v（pref=%s hint=%s failed=%v）", want, got, pref, hint, failed)
					}
				}
			}
		}
	}
}

// 「快协议最近失败过」的记忆必须会过期：网络换了一条（换了 Wi-Fi / 换运营商）
// 之后还一直不试 wg/awg，就等于永久降级到 masque。
func TestFastProtoFailedMemoryExpires(t *testing.T) {
	now := time.Now()
	if !fastProtoFailedRecently(now.Add(-30*time.Second), now) {
		t.Fatal("30 秒前失败应算「最近」")
	}
	if !fastProtoFailedRecently(now.Add(-2*time.Minute), now) {
		t.Fatal("2 分钟前失败仍应算「最近」（覆盖刷新/测速/连接这一串操作）")
	}
	if fastProtoFailedRecently(now.Add(-10*time.Minute), now) {
		t.Fatal("10 分钟前失败不该再算「最近」（网络可能已经换了）")
	}
	if fastProtoFailedRecently(time.Time{}, now) {
		t.Fatal("零值（从未失败）不能算「最近失败」")
	}
}

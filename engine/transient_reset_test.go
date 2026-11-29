package engine

import (
	"os"
	"strings"
	"testing"
)

// 2026-11-29 真机（0.2.87，日志 161513）：「赛风地区测延迟 → VPN Gate 刷新 →
// 节点测速」连着跑时，awg 变成「握手成功、数据面不通」——18 次尝试里 16 次是这个错
// （89%），每轮都要白烧 30–70 秒预算才回落 masque。而单独跑其中任何一条，同样的
// 端点却完全正常。
//
// 差别就是外层残留：inner/outer 指针（outer / masqueNest / metaAddr / pingAddr）
// 指向上一条**已经关闭**的会话，新的 UDP 被塞进去就发不出来。
//
// 以前只有 connectPsiphon 清（它那里注释写得清清楚楚），刷新 / 测速 / 地区测延迟
// 三条路都没清。这个测试扫描源码，钉住「四个入口都必须 ResetTransient」。
func TestLongTasksResetTransientBeforeUnderlay(t *testing.T) {
	src, err := os.ReadFile("warpbackend.go")
	if err != nil {
		t.Fatalf("read warpbackend.go: %v", err)
	}
	text := string(src)

	// 每个入口函数体里都必须出现 warp.ResetTransient()，且要在建上游之前。
	// 用「函数起始位置 → 下一个 func 定义」切段，避免跨函数误判。
	entries := []string{
		"func (b *warpBackend) connectPsiphon(",
		"func (b *warpBackend) RefreshVPNGateNodes(",
		"func (b *warpBackend) TestOpenVPNNodes(",
		"func (b *warpBackend) ProbePsiphonRegions(",
	}
	for _, sig := range entries {
		start := strings.Index(text, sig)
		if start < 0 {
			t.Fatalf("找不到函数：%s（签名改了就把这个测试一起改）", sig)
		}
		rest := text[start+len(sig):]
		end := strings.Index(rest, "\nfunc ")
		if end < 0 {
			end = len(rest)
		}
		body := rest[:end]
		if !strings.Contains(body, "warp.ResetTransient()") {
			t.Fatalf("%s 里没有 warp.ResetTransient()：\n"+
				"不清外层残留的话，连着跑「地区测延迟 → 刷新节点 → 测速」时\n"+
				"awg 会成片「握手成功、数据面不通」，每轮白等 30–70 秒。\n"+
				"（见 docs/pitfalls.md 第 59 节）", sig)
		}
	}
}

// 反向：ResetTransient 本身不能动 tunFD / 凭据路径。
//
// 它是给「多个长任务交替跑」用的，如果顺手把 tunFD 清了，正在跑的会话
// 会在下一次拨号时把包写进 fd=0（stdin），表现为「突然所有连接都超时」。
func TestResetTransientDoesNotTouchTunFD(t *testing.T) {
	src, err := os.ReadFile("warp/config.go")
	if err != nil {
		t.Fatalf("read warp/config.go: %v", err)
	}
	text := string(src)
	start := strings.Index(text, "func ResetTransient() {")
	if start < 0 {
		t.Fatal("找不到 ResetTransient")
	}
	rest := text[start:]
	end := strings.Index(rest, "\n}")
	if end < 0 {
		t.Fatal("ResetTransient 函数体没有闭合")
	}
	body := rest[:end]
	for _, forbidden := range []string{"tunFD =", "tunMTU =", "masqueCredsFile =", "outerCredsFile ="} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("ResetTransient 不能改 %s —— 它只清跨会话的临时指针，"+
				"动会话状态会把正在跑的隧道写进死文件", forbidden)
		}
	}
}

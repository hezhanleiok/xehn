package engine

import (
	"os"
	"strings"
	"testing"
)

// 这一组用例锁住「出口叠加期间不许跑前置带宽复核」这条约束。
//
// 2026-11-29 真机（订阅模式 + OpenVPN 出口，用户原话「用一下就断，无法打开网页」）：
//
//	[subout] 订阅模式 + OpenVPN 已启动（前置 5 个订阅节点，出口 KR 128.134.220.216）
//	[session] connecting -> connected
//	[mihomo] [TCP] 127.0.0.1:33882 --> proof.ovh.net:443 …[JP-vless 2]   ← 后台测速的 8 条流
//	[mihomo] [TCP] 127.0.0.1:33888 --> proof.ovh.net:443 …[SG-vless]     ← 又 8 条
//	[subout] 出口前置：后台实测后换成「JP-trojan」，原来是「KR-trojan」
//
// 出口（赛风 / OpenVPN）自己不产生带宽：整条链路的上限就是那一个前置节点。
// 会话已经 connected 之后还去跑 6 候选 × 8 流的测速，等于跟用户的实际流量抢同一条
// 隧道；测完还换掉前置，而 OpenVPN 的载体长连接正挂在旧前置上 —— 用户那边就是
// 「用了一下就断」。
//
// 代码里本来就写着「出口模式下 rankSubExit 是不跑的（它测速会跟出口抢带宽）」，
// 这两处必须一致。

// 后台复核的启动条件里必须带 egress 判据。
func TestBackgroundFrontProbeSkippedForEgress(t *testing.T) {
	data, err := os.ReadFile("warpbackend.go")
	if err != nil {
		t.Fatalf("读不到 warpbackend.go：%v", err)
	}
	src := string(data)

	// 找到起后台复核的那一行，确认它在同一个条件表达式里带了 egress 判据。
	const call = "go b.probeFrontInBackground("
	idx := strings.Index(src, call)
	if idx < 0 {
		t.Fatal("找不到 probeFrontInBackground 的启动点（函数被重构了？请同步本用例）")
	}
	// 往回找最近的 if 语句头。
	head := src[:idx]
	ifIdx := strings.LastIndex(head, "if ")
	if ifIdx < 0 {
		t.Fatal("后台复核不在 if 条件里")
	}
	cond := head[ifIdx:]
	if !strings.Contains(cond, "egress") {
		t.Fatalf("后台前置复核的启动条件里没有 egress 判据：\n%s\n"+
			"出口（赛风/OpenVPN）就绪后跑 8 流测速会抢用户带宽，还会换掉载体挂在的那个前置", cond)
	}
}

// reselectFrontByBandwidth 必须接收 egress，才能做上面那个判断。
func TestReselectTakesEgress(t *testing.T) {
	data, err := os.ReadFile("warpbackend.go")
	if err != nil {
		t.Fatalf("读不到 warpbackend.go：%v", err)
	}
	src := string(data)
	const sig = "func (b *warpBackend) reselectFrontByBandwidth("
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatal("找不到 reselectFrontByBandwidth")
	}
	end := strings.Index(src[i:], ") bool")
	if end < 0 {
		t.Fatal("签名异常")
	}
	sigText := src[i : i+end]
	if !strings.Contains(sigText, "egress") {
		t.Fatalf("reselectFrontByBandwidth 没有 egress 参数，无法区分「纯节点模式」和「出口叠加」：\n%s", sigText)
	}
}

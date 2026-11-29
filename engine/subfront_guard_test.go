package engine

import (
	"os"
	"strings"
	"testing"
)

// 这一组用例锁住「会话期间不许自动切换前置节点」这条约束。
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
// 0.2.89 之后用户进一步明确要求「禁止在 OpenVPN 出口连接时自动切换节点……它在
// 反复地跳节点，不停的跳」，于是约束又收紧了一档：**后台复核这条路彻底移除**，
// 不再是「出口模式下跳过」，而是根本没有调用点。

// 后台前置复核必须不存在调用点（0.2.90 起彻底移除）。
//
// 比上一版更强的断言：以前只要求「出口模式下跳过」，可纯节点模式下它仍然会在
// 会话中途换掉 select 组 —— 而用户的诉求是「不要替我换节点」，不是「只在某种
// 模式下别换」。
func TestBackgroundFrontProbeIsGone(t *testing.T) {
	data, err := os.ReadFile("warpbackend.go")
	if err != nil {
		t.Fatalf("读不到 warpbackend.go：%v", err)
	}
	src := string(data)

	if strings.Contains(src, "go b.probeFrontInBackground(") {
		t.Fatal("后台前置带宽复核又被接回去了：会话期间换前置会掐断出口载体长连接，" +
			"用户看到的就是「反复跳节点、不到一分钟就断」。用户明确要求禁止自动切换节点")
	}
	// 函数体本身留着无害（还有单测在引用），但不能有生产调用点。
	if !strings.Contains(src, "func (b *warpBackend) probeFrontInBackground(") {
		// 函数被彻底删掉也可以，只要没有调用点。
		t.Log("probeFrontInBackground 已删除，符合预期")
	}
}

// reselectFrontByBandwidth 必须接收 egress（保留参数用于日志/兼容），
// 但它不得再调用 SwitchGroup 去换前置。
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
		t.Fatalf("reselectFrontByBandwidth 没有 egress 参数：\n%s", sigText)
	}
	// 函数体里不许出现切换动作。
	body := src[i+end:]
	bodyEnd := strings.Index(body, "\n}\n")
	if bodyEnd < 0 {
		t.Fatal("函数体边界异常")
	}
	body = body[:bodyEnd]
	if strings.Contains(body, "subout.SwitchGroup(") {
		t.Fatal("reselectFrontByBandwidth 里又在切前置了：会话期间切 select 组会掐断" +
			"出口的载体长连接，用户明确要求禁止自动切换节点")
	}
	if strings.Contains(body, "subout.CloseAllConnections(") {
		t.Fatal("reselectFrontByBandwidth 里又清连接了：DELETE /connections 会把出口" +
			"载体那条长连接一起断掉（0.2.86 真机根因）")
	}
}

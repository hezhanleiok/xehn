package engine

// 出口 IP 补全的护栏（0.2.100）。
//
// 现场（xhwarp-log-20261202-161229）：
//
//	[engine] 已连接，出口  (JP)                        ← IP 是空的
//	[engine] 出口信息：Open Computer Network · … · KIX  ← 元信息已经有了
//
// 首页那行一直是「出口 🇯🇵 获取中… 日本 JP」。界面判据是
// `exitInfoState == "pending" || ip.isBlank()`，两条都命中。
//
// 根因：WARP 模式 + 原生 OpenVPN 出口的 IP 是**异步**查的
// （markNativeEgressReady 另起 goroutine 经 mixed-port 查），连接返回那一刻还
// 没有值；而随后的 fetchExitMeta 只补 org/kind/colo，从来不补 IP。

import (
	"os"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/subout"
)

// connectedSession 造一个「已连接」的会话，IP 按参数给。
func connectedSession(t *testing.T, ip, country string) *Engine {
	t.Helper()
	e := &Engine{sess: newSession()}
	if err := e.sess.transition(StateConnecting, nil); err != nil {
		t.Fatalf("转到 connecting 失败: %v", err)
	}
	if err := e.sess.transition(StateConnected, func(s *Snapshot) {
		s.ExitIP = ip
		s.Country = country
		s.ExitInfoState = "pending"
	}); err != nil {
		t.Fatalf("转到 connected 失败: %v", err)
	}
	return e
}

func TestApplyExitMetaFillsMissingIP(t *testing.T) {
	e := connectedSession(t, "", "JP")
	e.applyExitMeta(subout.EgressInfo{
		IP: "203.0.113.9", Country: "JP",
		Org: "Open Computer Network", Kind: "家宽", Colo: "KIX",
	})
	snap := e.sess.snapshot()
	if snap.ExitIP != "203.0.113.9" {
		t.Fatalf("IP 没补上：%q（界面会一直显示「获取中…」）", snap.ExitIP)
	}
	if snap.ExitInfoState != "ok" {
		t.Fatalf("exitInfoState = %q，期望 ok", snap.ExitInfoState)
	}
	if snap.ExitOrg == "" || snap.ExitType != "家宽" || snap.ExitColo != "KIX" {
		t.Fatalf("元信息没写全：org=%q kind=%q colo=%q",
			snap.ExitOrg, snap.ExitType, snap.ExitColo)
	}
}

func TestApplyExitMetaKeepsExistingIP(t *testing.T) {
	// WARP-only 连接的 IP 来自隧道自己的 /meta 探测，不能被这里的查询覆盖。
	e := connectedSession(t, "104.28.245.200", "CN")
	e.applyExitMeta(subout.EgressInfo{
		IP: "198.51.100.7", Country: "US",
		Org: "Some ISP", Kind: "机房", Colo: "LAX",
	})
	snap := e.sess.snapshot()
	if snap.ExitIP != "104.28.245.200" {
		t.Fatalf("已存在的 IP 被覆盖成 %q", snap.ExitIP)
	}
	if snap.ExitOrg == "" {
		t.Fatal("元信息应该照常补上")
	}
	if snap.ExitInfoState != "ok" {
		t.Fatalf("exitInfoState = %q，期望 ok", snap.ExitInfoState)
	}
}

func TestApplyExitMetaIgnoresWhenNotConnected(t *testing.T) {
	e := &Engine{sess: newSession()} // idle
	e.applyExitMeta(subout.EgressInfo{IP: "203.0.113.9", Org: "X"})
	if got := e.sess.snapshot().ExitIP; got != "" {
		t.Fatalf("未连接时不该写出口信息，却写入了 %q", got)
	}
}

// TestKernelWARPBaseStaysOff 守「暂时不要把 WARP 渲染成内核出站」（0.2.105）。
//
// 0.2.104 试过一次，真机日志证明它连不上：三个中继全部
// 「出口在 32s 内没能开始转发: Timeout」，而 [WG](warp-base) 明明已经 up。
// 最可能的原因写在调用点：同一把账号密钥同时跑两条 WARP 会话（本引擎 netstack
// 一条、mihomo 一条），Cloudflare 按 key 绑会话，第二条起不来。
//
// 在「让 netstack 彻底让位」这件事做完、并且有可复现验证之前，这条必须保持关。
func TestKernelWARPBaseStaysOff(t *testing.T) {
	b, err := os.ReadFile("egress_native_warp_openvpn.go")
	if err != nil {
		t.Fatalf("读源码失败: %v", err)
	}
	src := string(b)
	if !strings.Contains(src, "var warpBase *subout.WARPBase // 保持 nil") {
		t.Fatal("warpBase 不再是显式 nil：内核出站又被接回去了？" +
			"接之前先解决「同一把 key 两条会话」的问题，并拿出可复现的验证")
	}
	if strings.Contains(src, "warp.CurrentEgressBase()") {
		t.Fatal("又把账号交给内核出站了：0.2.104 的失败就是这一步")
	}
}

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

// TestKernelWARPBaseHandoffGuards 守住 WARP 前置移交 mihomo 原生 wireguard 出站的
// 三条前置前提，防止退回 0.2.104 真机超时的现场：
//  1. 必须在起内核前 baseSess.Close() 让位（绝不同一私钥并存两条会话）；
//  2. SetProtector 必须接入 subout.SetSocketHook(warp.ProtectControl)（进程留在隧道内时
//     mihomo 自建的 wireguard UDP socket 也必须 VpnService.protect，否则自环进 tun）；
//  3. 启动内核前同步写入 198.18.0.1 让 HostStackProbeInTunnel 识别正确地址。
func TestKernelWARPBaseHandoffGuards(t *testing.T) {
	egressBytes, err := os.ReadFile("egress_native_warp_openvpn.go")
	if err != nil {
		t.Fatalf("读 egress_native_warp_openvpn.go 失败: %v", err)
	}
	egressSrc := string(egressBytes)
	idxClose := strings.Index(egressSrc, "baseSess.Close()")
	idxKernel := strings.Index(egressSrc, "b.startNativeWARPOpenVPNKernel(")
	if idxClose < 0 || idxKernel < 0 || idxClose > idxKernel {
		t.Fatalf("WARPBase 交接必须在 startNativeWARPOpenVPNKernel 之前调用 baseSess.Close()（close=%d, kernel=%d）",
			idxClose, idxKernel)
	}
	if !strings.Contains(egressSrc, `warp.SetOpenVPNLocalAddr("198.18.0.1")`) {
		t.Fatal("WARP + OpenVPN 启动前必须 SetOpenVPNLocalAddr(\"198.18.0.1\")")
	}

	engBytes, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读 engine.go 失败: %v", err)
	}
	engSrc := string(engBytes)
	if !strings.Contains(engSrc, "subout.SetSocketHook(warp.ProtectControl)") {
		t.Fatal("SetProtector 必须同步安装 subout.SetSocketHook(warp.ProtectControl)，否则内核 WireGuard 出站会被系统 tun 抓回去")
	}
}

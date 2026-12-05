package warp

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"time"
)

// diagSystemOnce 每个进程只量一次：这是诊断，不是常驻功能。
var diagSystemOnce atomic.Bool

// DiagSystemTunnelSpeed 量一次「用户真正在用的那条路」——系统 tun——的下载吞吐。
//
// 为什么必须量它（2026-12-03 真机，0.2.107）：
//
// 同一场会话里，App 自己的数字是好的，用户测出来的是坏的：
//
//	17:12:15 8.6.112.15:2408 上游实测 ≈9615 KB/s，达标      ← 进程内 netstack，4 流
//	17:12:17 当前 awg 上游多流 ≈4194 KB/s                    ← 同上，复测
//	17:12:23 Psiphon 出口 152.42.191.179 (SG)
//	            用户用 Speedtest 测：下行 4 Mbps             ← 这条路只有 ≈500 KB/s
//
// 两个数字差 8 倍。可能的原因只有两类，但日志里分不出来：
//
//	A. 端点/运营商：这条 WARP 链路只有几百 KB/s；
//	B. 我们这一层：包从系统 tun 进来、经用户态转发出去这段慢（gVisor 窗口、
//	   MTU 分片、wireguard-go 单线程……）。
//
// 上面的 [diag] 走的是「进程内 netstack」，和用户实际走的路**不是同一条**：
// 用户的浏览器走的是系统 tun（fd 模式）。所以必须再量一次**宿主栈经 tun**：
//
//	[diag] 系统隧道 1 流 ≈ X KB/s，4 流 ≈ Y KB/s
//
// 判据：
//   - 系统隧道 ≈ 上游（都是几 MB/s）而用户仍说慢 → 瓶颈在浏览器那侧/单线程应用；
//   - 系统隧道只有几百 KB/s、上游却是几 MB/s → **B**，问题在我们这段转发，
//     换节点永远没用，别再让用户白试节点。
//   - 两者都只有几百 KB/s → **A**，端点/运营商，换节点才是正解。
func DiagSystemTunnelSpeed(ctx context.Context, report func(string)) {
	if report == nil {
		return
	}
	if !diagSystemOnce.CompareAndSwap(false, true) {
		return
	}
	one := measureSystemTunnelBps(ctx, 1)
	four := measureSystemTunnelBps(ctx, speedProbeStreams)
	if one <= 0 && four <= 0 {
		report("诊断：系统隧道吞吐测不出来（下载没数据，可能这条隧道确实不通或测速端点被墙）")
		return
	}
	report(fmt.Sprintf("诊断：系统隧道 1 流 ≈ %d KB/s，4 流 ≈ %d KB/s", one/1024, four/1024))
}

// measureSystemTunnelBps 量一次「宿主栈经系统 tun」的下载吞吐，单位 B/s。
//
// 与 DiagSystemTunnelSpeed 走同一条路（故意不 protect 的 net.Dialer），但**不**
// 受 diagSystemOnce 限制：0.2.110 起 fd 模式连上之后用它给端点打分——这是用户
// 真实在走的那条路，比进程内 netstack 的预扫描更可信（0.2.108 真机两份口径
// 差 8 倍）。测不到返回 0。
func measureSystemTunnelBps(ctx context.Context, streams int) int64 {
	ip := lookupProbeSpeedIP()
	open := func(d context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(probeSpeedHost, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		// 普通 net.Dialer：**故意不 protect** —— 我们要的就是「宿主栈被系统路由
		// 进 tun」这条路，也就是用户浏览器走的那条。用隧道自己的 socket 测出来的
		// 是这个进程的数据面，不是用户的。
		dl := &net.Dialer{Timeout: 3 * time.Second}
		return dl.DialContext(d, "tcp", addr)
	}
	// 预算必须留够：speedProbeVia 内部单次拨号超时 5s，再加预热 600ms 与
	// 采样窗口 1200ms。0.2.108 给了 6s，4 条流连拨号都没跑完，于是永远
	// 打印「测不出来」（真机 21:30 日志 line 33），等于白测一次。
	dctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	bps, _ := speedProbeVia(dctx, open, probeSpeedHost, streams,
		600*time.Millisecond, 1200*time.Millisecond)
	return bps
}

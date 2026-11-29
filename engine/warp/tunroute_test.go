package warp

import (
	"net/netip"
	"testing"
)

// 「宿主栈会不会进隧道」的判据必须是确定性的，不能在拿不到地址时乱答。
//
// 这个函数的返回值决定两件事，答错任何一边都会出真机故障：
//   - 出口验证要不要相信「宿主栈 probe」的结果（答成 true 会在进程被排除时
//     把直连的出口 IP 当成节点出口，界面开始骗人）；
//   - 健康守护要不要用延迟探测当「出口不可达」的证据（答成 true 会在订阅模式
//     下把一条正常隧道每 5 秒判死一次）。
func TestHostStackInTunRejectsUnknownLocal(t *testing.T) {
	if hostStackInTun(netip.Addr{}) {
		t.Fatal("零值地址必须判为「不在隧道里」，否则调用方会拿不到 tun 地址还去信宿主 probe")
	}
}

// 一个不可能是本机 tun 地址的地址：宿主 socket 的源地址绝不会是它。
// 不依赖网络是否可用 —— 连不上（拿不到源地址）时同样返回 false。
func TestHostStackInTunRejectsForeignLocal(t *testing.T) {
	foreign := netip.MustParseAddr("203.0.113.9") // RFC 5737 TEST-NET-3
	if hostStackInTun(foreign) {
		t.Fatalf("%s 不是本机地址，必须返回 false", foreign)
	}
}

// 引擎在每次 startStats 时都会调它：任何情况下都不能 panic，
// 也不能因为没有默认路由而卡住（udp connect 是纯本地操作）。
func TestHostStackProbeInTunnelDoesNotPanic(t *testing.T) {
	_ = HostStackProbeInTunnel()
}

// 源地址查询失败时要给出可读的字符串，而不是空串（日志里要能区分
// 「没走隧道」和「查不出来」）。
func TestHostRouteSourceStringNotEmpty(t *testing.T) {
	if got := hostRouteSourceString(); got == "" {
		t.Fatal("源地址描述不能是空串")
	}
}

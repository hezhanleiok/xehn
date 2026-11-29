package warp

// 「宿主栈的普通 dial 到底会不会被系统路由进 tun」的运行时判据。
//
// 为什么必须有这个判据（2026-11-24 真机日志 xhwarp-log-20261124-164858）：
// 0.2.74 给三条建 tun 的路径都加了 excludeSelf（addDisallowedApplication(自身包名)），
// 目的是让进程内的 mihomo 不被自己的 tun 抓走 —— 它没有 VpnService.protect 钩子，
// 不排除就是「自己抓自己」。但这条规则被一起用到了 WARP / Psiphon / OpenVPN 出口上，
// 那三条路径的每一条出站 socket 都在创建时 protect 过了，把自身排除出 VPN 没有任何
// 收益，却把「宿主栈 = 隧道」这个前提整个推翻。日志里的后果：
//
//	[tunnel] 出口验证未通过（3 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）
//	[tunnel] 节点 kr-221.162.188.86-995 失败：OpenVPN 已连接但出口验证失败
//	[engine] 连接失败: 试了 1 个 OpenVPN 节点都失败
//
// 那条验证是「宿主栈的一次普通 HTTPS」。进程被排除后它走物理网卡直连，墙内
// 1.1.1.1 直连必超时，于是每个节点（包括用户钉死的那个）都被判成「没有真正
// 转发流量」。同一份代码在桌面版不可能出现这种局面 —— 那里没有 excludeSelf。
//
// 判据用「看一眼源地址」实现：connect() 一个 udp socket（不发包），内核在
// connect 时就完成路由查找并绑定源地址。源地址 == tun 的本机地址 说明这个
// 请求会进隧道；是物理网卡的地址则说明进程被排除了。

import (
	"context"
	"net"
	"net/netip"
	"time"
)

// routeProbeEndpoint 是路由探测的目的地址。
//
// 用 1.1.1.1:53 而不是任意地址：它正是出口验证用的两个 IP 字面量端点所在的
// 主机，所以「这个地址会不会进隧道」与「验证请求会不会进隧道」是同一个问题。
const routeProbeEndpoint = "1.1.1.1:53"

// warpTunLocalV4 是系统 tun 在**普通 WARP / MASQUE / Psiphon 模式**下的本机地址。
//
// 必须与 WarpVpnService.TUN_ADDR_V4 一致（那边是 172.16.0.2），而**不是**
// warpAddress（那是 WARP 账号分配给设备的地址，外层/嵌套时会被临时改掉，
// 拿来判路由会误判成「没进隧道」）。
const warpTunLocalV4 = "172.16.0.2"

// hostRouteSource 返回「宿主栈发往 dst 的包会用哪个源地址」。
//
// 只做 connect()，不发送任何字节：udp 的 connect 只是把目的地址记下来并完成
// 一次路由查找，因此这个函数不产生流量，也不会被节点的策略影响。
func hostRouteSource(dst string) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(dst)
	if err != nil {
		return netip.Addr{}, false
	}
	// 2s 只是形式上的上限：udp connect 是纯本地操作，正常在微秒级返回。
	d := net.Dialer{Timeout: 2 * time.Second}
	c, err := d.DialContext(context.Background(), "udp4", ap.String())
	if err != nil {
		return netip.Addr{}, false
	}
	defer c.Close()
	la, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	a, ok := netip.AddrFromSlice(la.IP)
	if !ok {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// hostStackInTun 报告「宿主栈发往出口验证端点的包会不会被路由进 tun」。
//
// tunLocal 是系统 tun 上实际配置的本机地址（WARP 是 172.16.0.2，OpenVPN 出口是
// 上层挑中的保留地址）。返回 false 说明进程被 VpnService 排除了，或者分流规则
// 没覆盖验证端点 —— 这两种情况下「宿主栈 probe」既可能是假阳性（直连成功，
// 出口 IP 其实是本机 IP）也可能是假阴性（直连被墙，能用的隧道被判死），
// 一律不能作为「隧道在转发流量」的证据。
func hostStackInTun(tunLocal netip.Addr) bool {
	if !tunLocal.IsValid() {
		return false
	}
	src, ok := hostRouteSource(routeProbeEndpoint)
	return ok && src == tunLocal
}

// hostRouteSourceString 只给日志用：把源地址写清楚，「验证失败」时才分得清
// 是「节点没转发」还是「我们根本没走隧道」。
func hostRouteSourceString() string {
	if src, ok := hostRouteSource(routeProbeEndpoint); ok {
		return src.String()
	}
	return "未知"
}

// HostStackProbeInTunnel 报告「本进程的一条普通 socket 会不会被系统路由进当前隧道」。
//
// 引擎的健康守护（engine.startStats）靠它决定「延迟探测」这个信号可不可信：
// 探测是一条普通的 TCP connect（warp.ProbeLatency）。进程被排除出 VPN、或者
// 分流规则没把 1.1.1.1 抓进 tun 时，它测的是物理网卡 —— 墙内直连 1.1.1.1 必超时，
// 于是「连着 5 次探测失败 + 没有流量」会把一条**完全正常**的隧道判成死掉，
// 看门狗每 5 秒重连一次（订阅模式 + OpenVPN 出口就是这个组合）。
//
// 地址取值：OpenVPN 出口用上层挑中的保留地址；其它模式（WARP / MASQUE / Psiphon）
// 固定是 warpTunLocalV4。订阅出口的实际地址是 198.18.0.1，但那时进程一定被排除
// 出 VPN（isSubscription），源地址不可能等于 172.16.0.2，判据照样成立。
func HostStackProbeInTunnel() bool {
	local := netip.MustParseAddr(warpTunLocalV4)
	if a, ok := openVPNLocalAddrNow(); ok {
		local = a
	}
	return hostStackInTun(local)
}

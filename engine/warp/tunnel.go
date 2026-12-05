package warp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/conn"
	"github.com/amnezia-vpn/amneziawg-go/device"
	"github.com/amnezia-vpn/amneziawg-go/tun"
	netstack "github.com/xhwarp/android-engine/warp/netstackx"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

type ipStack struct {
	tnet   *netstack.Net
	client *http.Client
	// lastDialed 记录最近一次出口验证里「TCP 有没有真的建起来」。
	// 上层（probe.go）拿它判断要不要用并发流量再复判一次，见
	// egressProbeReasonStrict 里 0.2.108 的那段说明。
	lastDialed atomic.Bool
	// lastLiteralErr 记录最近一次 fetchLiteral 里的真实底层错误（超时/TLS/EOF 等），
	// 让上层不再只看到笼统的「HTTPS 没有任何响应」。
	lastLiteralErr atomic.Value // string
}

// 外层 gVisor TCP 的收/发缓冲上限。
//
// 吞吐 ≈ 窗口/RTT。2026-11-09 之前一直是 2 MiB，而 gVisor 的「接收缓冲自适应」
// 默认是**关**的（见 netstackx/tun.go 的说明）：不打开它，Max 设多大都没用，
// 窗口永远停在 Default（1 MiB）。1 MiB / 300~400ms RTT ≈ 20~27 Mbps —— 正好是
// 用户反复反馈的「几兆到十几兆」。
//
// 现在两件事一起改：
//  1. 打开 TCPModerateReceiveBufferOption，让窗口按实测 BDP 往上长到 Max；
//  2. 正式会话给 8 MiB（8MiB / 0.3s ≈ 213 Mbps），测速用的临时栈给 4 MiB。
//
// 那次「开到 8MB 之后数据面不通」的真正原因是出口验证的 DialContext 丢掉了请求
// 地址（见 pitfalls 第 19 节），跟缓冲大小无关。
const (
	// netstackProbeBufferMax 给「测速用的临时 netstack」：一次探测最多 4 个节点
	// × 4 条流在跑，每条都给 8 MiB 会把这台手机的堆打满。
	netstackProbeBufferMax = 4 << 20
	// netstackSessionBufferMax 给正式会话的外层（OpenVPN / Psiphon 的上游）：
	// 整条带宽都压在这**一条**外层连接上，窗口必须按 BDP 给足。
	netstackSessionBufferMax = 8 << 20
)

// netstackTCPBufferMax 保留旧名字（测速路径默认值），避免调用方散落常量。
const netstackTCPBufferMax = netstackProbeBufferMax

func newIPStack(local []netip.Addr, mtu int) (tun.Device, *ipStack, error) {
	return newIPStackBuffered(local, mtu, netstackProbeBufferMax)
}

// newIPStackBuffered 用指定的 TCP 收/发缓冲上限建一个 gVisor netstack。
func newIPStackBuffered(local []netip.Addr, mtu, maxBuffer int) (tun.Device, *ipStack, error) {
	// MTU 为 0 时 gVisor 连一个 IP 包都发不出去，表现正是「隧道握手成功、
	// 数据面全不通」——而调用方完全看不出原因。这里兜底成标准值。
	if mtu < 576 {
		mtu = 1280
	}
	tunDev, tnet, err := netstack.CreateNetTUNBuffered(
		local, []netip.Addr{netip.MustParseAddr(tunnelDNS)}, mtu, maxBuffer)
	if err != nil {
		return nil, nil, err
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// 有缓存就用缓存 IP（省一次 DNS），没有就用请求本身给的地址。
			//
			// 以前这里无条件用 metaDialAddr()：解析失败时它返回空串，于是
			// 连 `https://1.1.1.1/cdn-cgi/trace` 这种 IP 字面量也拨不出去 ——
			// 一条完全正常的隧道被判成「数据面不通（隧道内请求超时）」。
			// 真机日志里 14 个端点全被误判，就是这么来的。
			if m := metaDialAddr(); m != "" {
				addr = m
			}
			return tnet.DialContext(ctx, "tcp", addr)
		},
	}
	return tunDev, &ipStack{tnet: tnet, client: &http.Client{Transport: transport}}, nil
}

type tunnel interface {
	handshake(ctx context.Context, endpoint string, timeout time.Duration) bool
	ports() []int
	attempts() int
	// stack is nil when the data plane is the OS tun device (fd mode).
	stack() *ipStack
	// counters reports cumulative tx/rx bytes, or zeros without an OS device.
	counters() (tx, rx uint64)
	Close()
}

// newTunnel 建 WG/AWG（及嵌套模式的 WG/AWG）隧道。MASQUE 不走这里：
// Dial 在更早的一层就把 masque/masque-h2 分派给了 dialMasque → newMasqueTunnel，
// 所以 MASQUE 落到这里只可能是一个没被拦截的 bug —— 明确报错而不是悄悄退化。
// WARP-in-WARP（wwarp）也走这里：内层隧道用同一套 WG/AWG 设备，只是把 bind
// 换成跑在外层隧道 netstack 里的 tunnelBind（见 nest.go）。
func newTunnel(run protoRun) (tunnel, error) {
	if run.isMASQUE() {
		return nil, fmt.Errorf("MASQUE 必须经 newMasqueTunnel 创建，不应进入 newTunnel")
	}
	return newWGTunnel(run.isAWG())
}

type wgTunnel struct {	// ipStack is nil in fd mode: there is no userspace netstack because the
	// packets come from the OS tun device instead.
	*ipStack
	dev *device.Device
	// byteCounter is the tun device's byte counter (nil in netstack mode).
	byteCounter tunCounter
}

// tunnelMTUFor 计算一条隧道该用多大 MTU。
//
// **嵌套时必须减掉 nestedOverhead**（0.2.101）：内层的每个 IP 包还要再套一层
// 封装，而外层 netstack 的 MTU 就是 tunMTU —— 内层密文包一旦超过它就被整包丢掉。
//
// 旧写法是 `mtu := tunnelMTU; if outer != nil { mtu -= 60 } else if tunMTU > 0 { mtu = tunMTU }`，
// 嵌套时完全忽略 tunMTU：内层永远是 1280-60，而外层用的是 tunMTU。
// 默认值下两者刚好对得上，用户一改 MTU 就错位。
//
// 真机（xhwarp-log-20261202-172949）：wwarp 外层已上线、内层 13 个端点全部
// 「握手成功、数据面不通」—— 握手包 ~150 字节能过，TLS 证书包是满尺寸，
// 全被外层丢掉。同一条链路在桌面 netstack 模式下是通的。
func tunnelMTUFor(nested bool, tunMTU int) int {
	mtu := tunnelMTU
	if tunMTU > 0 {
		mtu = tunMTU
	}
	if nested {
		mtu -= nestedOverhead
	}
	return mtu
}

// FrontMTUFor 返回「用户选定的前置协议」这条隧道给对方留出的 IP MTU。
//
// 出口（OpenVPN 的 tun-mtu）必须按它算，不能用常量：wwarp 是唯一会吃掉封装
// 开销的前置（内层 1280 → 1200），其余协议本身就是最外层。
//
// 这是引擎里唯一需要导出 MTU 的地方 —— egress_native_openvpn*.go 在渲染出口时
// 要把这个值减掉 OpenVPN 自己的封装预算。
func FrontMTUFor(proto string, tunMTU int) int {
	return tunnelMTUFor(proto == protoWWARP, tunMTU)
}

func newWGTunnel(awg bool) (*wgTunnel, error) {
	base, err := baseUAPI(awg)
	if err != nil {
		return nil, err
	}

	// 内层隧道（WARP-in-WARP）要给外层封装留 MTU；外层本身用满 MTU。
	mtu := tunnelMTUFor(outer != nil, tunMTU)

	// Two data planes, chosen by whether the platform gave us a tun device:
	//
	//   fd >= 1  → the Android system VPN. VpnService built the interface and
	//              handed over its fd, so the OS does routing and TCP/IP and our
	//              job is only to encrypt what appears in the device.
	//   fd == 0  → the gVisor netstack. No interface exists, nothing outside
	//              this process sees the tunnel; used by the desktop live test
	//              and by the "just prove it can connect" path.
	var tunDev tun.Device
	var stack *ipStack
	var counters tunCounter
	if tunFD > 0 {
		tunDev, counters, err = newFdTunDevice(tunFD, mtu)
	} else {
		// 这里是「外层数据面」：OpenVPN 出口与 Psiphon 出口的外层连接都跑在这条
		// netstack 上，整条带宽压在一条 TCP 上，所以用会话级的窗口上限。
		tunDev, stack, err = newIPStackBuffered([]netip.Addr{
			netip.MustParseAddr(warpAddress),
			netip.MustParseAddr(warpAddressV6),
		}, mtu, netstackSessionBufferMax)
	}
	if err != nil {
		return nil, err
	}
	// Not conn.NewDefaultBind(): its BatchSize is 128 on Linux, so each receive
	// routine would pre-allocate 128 MaxMessageSize buffers during multi-tunnel scans.
	// deviceBind uses a balanced BatchSize=16 (recvmmsg/sendmmsg on Android/Linux)
	// plus SO_BINDTODEVICE + VpnService.protect, cutting syscall overhead in bursts
	// without inflating heap memory.
	// 默认直连主机：socket 绑到系统接口（SO_BINDTODEVICE + protect）。内层
	// 隧道（outer != nil）则把 UDP 包送进外层隧道的 netstack，而不是主机栈。
	var bind conn.Bind = conn.Bind(newDeviceBind(scanInterface))
	if outer != nil {
		bind = newTunnelBind(outer)
	}
	dev := device.NewDevice(tunDev, bind, device.NewLogger(device.LogLevelSilent, ""))

	if err := dev.IpcSet(base); err != nil {
		dev.Close()
		return nil, err
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, err
	}
	return &wgTunnel{ipStack: stack, dev: dev, byteCounter: counters}, nil
}

func (t *wgTunnel) Close()          { t.dev.Close() }
func (t *wgTunnel) ports() []int    { return warpPorts }
func (t *wgTunnel) attempts() int   { return 1 }
func (t *wgTunnel) stack() *ipStack { return t.ipStack }

func (t *wgTunnel) counters() (uint64, uint64) {
	if t.byteCounter == nil {
		return 0, 0
	}
	return t.byteCounter.Counters()
}

func (t *wgTunnel) handshake(ctx context.Context, endpoint string, timeout time.Duration) bool {
	peer, err := peerUAPI(endpoint)
	if err != nil {
		return false
	}
	if err := t.dev.IpcSet(peer); err != nil {
		return false
	}
	return waitHandshake(ctx, t.dev, timeout)
}

type probeTarget struct {
	ip   netip.Addr
	port int // 0 means "try the tunnel's whole port list"
}

func probeTargets(run protoRun, perPort bool, ips []netip.Addr, ports []int) []probeTarget {
	if !run.isMASQUE() && !perPort {
		targets := make([]probeTarget, len(ips))
		for i, ip := range ips {
			targets[i] = probeTarget{ip: ip}
		}
		return targets
	}
	targets := make([]probeTarget, 0, len(ips)*len(ports))
	for _, ip := range ips {
		for _, port := range ports {
			targets = append(targets, probeTarget{ip: ip, port: port})
		}
	}
	return targets
}

func tunnelProbe(ctx context.Context, t tunnel, target probeTarget, timeout time.Duration, pings int, wantMeta bool) (tr metaResult, endpoint string, ok bool, rtt time.Duration, loss float32, torn bool) {
	ports := t.ports()
	if target.port != 0 {
		ports = []int{target.port}
	}
	for _, port := range ports {
		endpoint = net.JoinHostPort(target.ip.String(), strconv.Itoa(port))
		for attempt := 0; attempt < max(t.attempts(), 1); attempt++ {
			if ctx.Err() != nil {
				return metaResult{}, endpoint, false, 0, 0, false
			}
			if tr, rtt, loss, torn, ok = probeEndpoint(ctx, t, endpoint, timeout, pings, wantMeta); ok {
				return tr, endpoint, true, rtt, loss, torn
			}
		}
	}
	return metaResult{}, endpoint, false, 0, 0, false
}

func tunnelConnect(ctx context.Context, t tunnel, ip netip.Addr, timeout time.Duration) bool {
	for _, port := range t.ports() {
		if t.handshake(ctx, net.JoinHostPort(ip.String(), strconv.Itoa(port)), timeout) {
			return true
		}
	}
	return false
}

// measureUnderlayBps 在一条**已经验证过出口**的隧道里量一次多流吞吐（字节/秒）。
//
// 为什么要它（2026-11-28 两份日志对比）：
//
//	0.2.79 03:33：WARP 上游 1 流 ≈ 9708 KB/s，4 流 ≈ 17395 KB/s
//	0.2.80 13:12：WARP 上游 1 流 ≈   16 KB/s，4 流 ≈   763 KB/s
//
// 同一条网络、同一份代码，差别只在**选到了哪个端点**。端点池里既有 17 MB/s
// 的好端点，也有 0.7 MB/s 的坏端点，而 Dial 以前只取「第一个能过验证的」——
// 于是赛风/OpenVPN 的上游速度全看运气。
//
// 用 4 流而不是 1 流：单流受窗口/拥塞控制影响极大（真机 1 流 16 KB/s、4 流
// 763 KB/s），单流数字会把好端点误判成坏端点。
func measureUnderlayBps(ctx context.Context, tn tunnel, streams int, timeout time.Duration) int64 {
	bps, _ := measureUnderlayBpsReason(ctx, tn, streams, timeout)
	return bps
}

func measureUnderlayBpsReason(ctx context.Context, tn tunnel, streams int, timeout time.Duration) (int64, string) {
	if tn == nil {
		return 0, "隧道未建立"
	}
	st := tn.stack()
	if st == nil || st.tnet == nil {
		return 0, "测速网络栈未就绪"
	}
	if streams <= 0 {
		streams = 4
	}
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	ip := resolveProbeSpeedIP(ctx, st)
	open := func(dctx context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(ip, "443")
		return st.tnet.DialContext(dctx, "tcp", addr)
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bps, why := speedProbeVia(dctx, open, probeSpeedHost, streams,
		500*time.Millisecond, 1200*time.Millisecond)
	return bps, why
}

func probeEndpoint(ctx context.Context, t tunnel, endpoint string, timeout time.Duration, pings int, wantMeta bool) (tr metaResult, rtt time.Duration, loss float32, torn, ok bool) {
	if !t.handshake(ctx, endpoint, timeout) {
		return metaResult{}, 0, 0, false, false
	}
	st := t.stack()
	if st == nil {
		// fd 模式下没有 netstack，扫描路径的隧道内探测无从谈起。返回未通过，
		// 而不是解引用空指针 —— 连接路径自己有走真实系统网络的验证。
		return metaResult{}, 0, 0, false, false
	}

	// find-junk only asks whether the peer comes up, and the durability ping
	// already proves the tunnel passes data - the meta fetch adds nothing.
	if !wantMeta {
		if pings <= 0 {
			return metaResult{}, 0, 0, false, true
		}
		rtt, loss, torn = st.durability(pings, timeout)
		return metaResult{}, rtt, loss, torn, true
	}

	body, ok := st.fetch(ctx, timeout)
	if !ok {
		return metaResult{}, 0, 0, false, false
	}
	if pings <= 0 {
		return parseMeta(body), 0, 0, false, true
	}
	rtt, loss, torn = st.durability(pings, timeout)
	return parseMeta(body), rtt, loss, torn, true
}

// A real DPI teardown stays dead across both bursts; transient loss does not,
// so the second burst's numbers are the ones reported when the first was noise.
// Running right after the meta fetch lets the burst read the tunnel's state once a
// real request has already given DPI something to kill.
func (s *ipStack) durability(count int, timeout time.Duration) (time.Duration, float32, bool) {
	rtt, loss, torn := s.tunnelPing(count, timeout)
	if !torn {
		return rtt, loss, false
	}
	rtt2, loss2, torn2 := s.tunnelPing(count, timeout)
	if !torn2 {
		return rtt2, loss2, false
	}
	return rtt, loss, true
}

func (s *ipStack) fetch(ctx context.Context, timeout time.Duration) (string, bool) {
	body, _, ok := s.fetchReason(ctx, timeout)
	return body, ok
}

// fetchReason 与 fetch 相同，但把失败原因带出来。
//
// 没有原因时，「DNS 挂了」「出口拒了 /meta」「隧道真的没通」三种情况在日志里
// 一模一样（都写成「数据面不通」），而它们的处理方式完全不同 —— 前两种会
// 把能用的端点误判成死端点，真机已经踩过两次。
func (s *ipStack) fetchReason(ctx context.Context, timeout time.Duration) (string, string, bool) {
	return s.fetchReasonOpt(ctx, timeout, false)
}

// fetchReasonOpt 是 fetchReason 的可配置版本。
//
// strict=true：只通了 TCP、HTTPS 一个字节都没回来 → 判**不可用**。
// 默认 false 保留「TCP 通了就算活」的宽松口径（不误杀慢端点，见下）。
func (s *ipStack) fetchReasonOpt(ctx context.Context, timeout time.Duration, strict bool) (string, string, bool) {
	// **只做 IP 字面量，失败即判死**。
	//
	// 数据面真通时 1-2 秒就返回；不通时最多 2.5 秒判失败，立刻换下一个端点。
	// 不再试隧道内 DNS：节点拦 DNS 时那一步会把每个死端点拖到 8-10 秒，
	// 真机日志里 awg 的 30s 预算只试了 3 个端点，只能一路回退 masque ——
	// 这就是「更新节点/测延迟要一分多钟」的直接原因。
	lit := 2500 * time.Millisecond
	if strict {
		// 严格口径下把窗口放宽到 6s：宁可多等这一跳，也不能把「其实能过数据、
		// 只是冷启动慢」的端点当成死的（用户明确要求不允许误杀节点）。
		lit = 6 * time.Second
	}
	if timeout > 0 && timeout < lit {
		lit = timeout
	}
	litCtx, litCancel := context.WithTimeout(ctx, lit)
	body, dialed, ok := s.fetchLiteral(litCtx, lit)
	litCancel()
	s.lastDialed.Store(dialed)
	if ok {
		return body, "", true
	}
	if ctx.Err() != nil {
		return "", "隧道内请求超时", false
	}
	// TCP 三次握手过了就说明数据面在**双向转发** —— 通道是活的，只是这个
	// 2.5s 窗口里 HTTPS 没跑完。真机诊断（2026-11-25）：
	//
	//	WARP 上游 1 流 ≈ 0 KB/s，4 流 ≈ 292 KB/s
	//
	// 单条冷启动 TCP 十几秒一个字节都不回来，而同一时刻 4 条并发流能跑满。
	// 拿「单流 + 2.5s」当生死判据，会把成片能用的端点判死（用户原话：
	// 「不允许误杀节点」），也是「刷新节点/测速要一分多钟」的直接原因。
	// 所以这里按「TCP 通了 = 可用」放行，只写一条警告，出口 IP 留空由上层显示。
	//
	// strict 模式（RequireEgress）例外：调用方明确要「这条上游真的能传数据」，
	// 只通 TCP 就放行会让它后面每一步都失败（见 Options.RequireEgress）。
	if dialed {
		if strict {
			if errMsg, _ := s.lastLiteralErr.Load().(string); errMsg != "" {
				return "", fmt.Sprintf("隧道内 TCP 能连，但 HTTPS 无响应（%s）（数据面不可用）", errMsg), false
			}
			return "", "隧道内 TCP 能连，但 HTTPS 没有任何响应（数据面不可用）", false
		}
		return "", "隧道内 TCP 已连通，但 HTTPS 没在预算内跑完（这一跳偏慢），判为可用", true
	}
	if errMsg, _ := s.lastLiteralErr.Load().(string); errMsg != "" {
		return "", fmt.Sprintf("隧道内请求失败（%s）（数据面不通）", errMsg), false
	}
	return "", "隧道内请求失败（数据面不通）", false
}

// fetchLiteral 在隧道里直连 IP 字面量的 trace 端点，绕开 DNS。
//
// 两个端点**并行**（以前是各给一半预算、串行）：共用同一个上下文时，
// 第一个端点超时就把时间吃光，第二个等于没试。并行之后每个都拿满 timeout，
// 墙钟仍是 timeout。
//
// dialed 表示「至少有一条 TCP 连接真的建起来了」—— 它是「数据面活着」的
// 直接证据（SYN 出去、SYN-ACK 回来），比 HTTPS 是否读完更稳。
func (s *ipStack) fetchLiteral(ctx context.Context, timeout time.Duration) (body string, dialed, ok bool) {
	var dialedFlag atomic.Bool
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: timeout,
		DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
			// addr 是 URL 里的 host:port；traceIPURLs 全是 IP 字面量，
			// 所以这里不会触发解析。
			c, err := s.tnet.DialContext(dctx, "tcp", addr)
			if err == nil {
				dialedFlag.Store(true)
			}
			return c, err
		},
	}}
	if len(traceIPURLs) == 0 {
		return "", false, false
	}
	s.lastLiteralErr.Store("")
	type res struct {
		body string
		ok   bool
		err  string
	}
	ch := make(chan res, len(traceIPURLs))
	for _, u := range traceIPURLs {
		url := u
		go func() {
			b, err := fetchMetaErr(ctx, client, url)
			if err != nil {
				ch <- res{err: fmt.Sprintf("%s: %s", url, shortLiteralErr(err))}
				return
			}
			if ip, _ := parseExitIPCountry(b); ip == "" {
				ch <- res{err: fmt.Sprintf("%s: 响应里没有 ip", url)}
				return
			}
			ch <- res{body: b, ok: true}
		}()
	}
	var lastErr string
	for range traceIPURLs {
		r := <-ch
		if r.ok {
			s.lastLiteralErr.Store("")
			return r.body, true, true
		}
		if r.err != "" {
			lastErr = r.err
		}
	}
	if lastErr != "" {
		s.lastLiteralErr.Store(lastErr)
	}
	return "", dialedFlag.Load(), false
}

func shortLiteralErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 96 {
		return msg[:96] + "…"
	}
	return msg
}

// fetchHTTPSFallback queries domain-based metadata/trace endpoints inside the
// tunnel stack without failing when literal IPs return non-200 or lack `ip=`.
// When probeHostIP is non-empty, Cloudflare hosts dial that IP directly with
// TLS SNI so broken node UDP:53 DNS never stalls verification.
func (s *ipStack) fetchHTTPSFallback(ctx context.Context, probeHostIP string) (ip, country string, ok bool) {
	if s == nil || s.tnet == nil {
		return "", "", false
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()

	makeClient := func(useProbeIP bool) *http.Client {
		return &http.Client{
			Timeout: 6 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives:   true,
				TLSHandshakeTimeout: 5 * time.Second,
				DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
					if useProbeIP && probeHostIP != "" {
						if _, port, err := net.SplitHostPort(addr); err == nil {
							return s.tnet.DialContext(dctx, "tcp", net.JoinHostPort(probeHostIP, port))
						}
					}
					return s.tnet.DialContext(dctx, "tcp", addr)
				},
			},
		}
	}

	type target struct {
		url        string
		useProbeIP bool
	}
	targets := []target{
		{metaURL, true},
		{traceURL, true},
		{"https://api.ipify.org?format=json", false},
		{"http://ip-api.com/json/?fields=status,query,countryCode", false},
	}
	type hit struct {
		ip, country string
	}
	ch := make(chan hit, len(targets))
	for _, tg := range targets {
		tg := tg
		go func() {
			cli := makeClient(tg.useProbeIP)
			b, good := fetchMeta(fctx, cli, tg.url)
			if !good {
				ch <- hit{}
				return
			}
			parsedIP, parsedCC := parseExitIPCountry(b)
			if parsedIP != "" {
				ch <- hit{parsedIP, parsedCC}
				return
			}
			ch <- hit{}
		}()
	}
	for range targets {
		select {
		case h := <-ch:
			if h.ip != "" {
				return h.ip, h.country, true
			}
		case <-ctx.Done():
			return "", "", false
		}
	}
	return "", "", false
}

// measureUnderlaySingleBps 已删除（2026-11-29）。
//
// 它是「1 条流、500ms 预热、1s 窗口」的快速采样，曾用来判断「当前上游是不是
// 被限速了，要不要换 masque」。这个用途是错的：在 RTT≈250ms 的跨境链路上，
// 1 秒只够 4 个往返，量到的是 min(rcv窗口, cwnd)/RTT，不是带宽。
//
// 真机证据（同一时刻、同一条 awg 上游）：
//
//	[psiphon] 8.6.112.86:2408 上游实测 ≈4877 KB/s，达标          ← 4 流，正确
//	[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢），自动对比 masque 提速… ← 1 流，误判
//	[tunnel] masque 单流 ≈247 KB/s（快于 awg ≈164 KB/s），切换为当前上游
//
// 结果是 39 Mbps 的 awg 被判成「偏慢」，换成了 2 Mbps 的 masque。用户看到的就是
// 「WARP 模式什么协议都只有一两兆」。
//
// 需要「这条上游能给多少带宽」一律用 measureUnderlayBps（4 流、500ms 预热、
// 1.2s 窗口）。需要「这个端点通不通」用 egressProbeReasonStrict，不要顺手测速。

func (s *ipStack) speedTest(ctx context.Context) (float64, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, speedTimeout)
	defer cancel()
	if !resolveMetaAddr(reqCtx, s.tnet) {
		return 0, false
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, speedURL, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Referer", metaReferer)

	s.client.Timeout = speedTimeout
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	return sampleThroughput(resp.Body)
}

func sampleThroughput(body io.Reader) (float64, bool) {
	buf := make([]byte, 64<<10)
	var got int64
	var start time.Time
	for {
		n, err := body.Read(buf)
		got += int64(n)
		if start.IsZero() && got >= speedWarmupBytes {
			got, start = 0, time.Now()
		}
		if err != nil {
			break
		}
		if !start.IsZero() && time.Since(start) >= speedSample {
			break
		}
	}
	if start.IsZero() || got == 0 {
		return 0, false
	}
	return mbits(got, time.Since(start)), true
}

func mbits(bytes int64, d time.Duration) float64 {
	if d <= 0 || bytes <= 0 {
		return 0
	}
	return float64(bytes) * 8 / 1e6 / d.Seconds()
}

var metaAddr atomic.Pointer[string]

func metaDialAddr() string {
	if p := metaAddr.Load(); p != nil {
		return *p
	}
	return ""
}

// Resolved through the tunnel, not on the host: a host resolver can answer with
// an address that only routes outside the tunnel. The first worker to get
// through fills it in for the rest of the run. Deliberately not under a lock:
// on a network where the lookup fails, workers holding one would time out one
// after another instead of all at once.
func resolveMetaAddr(ctx context.Context, tnet *netstack.Net) bool {
	if metaAddr.Load() != nil {
		return true
	}
	ips, err := tnet.LookupContextHost(ctx, metaHost)
	if err != nil || len(ips) == 0 {
		return false
	}
	addr := net.JoinHostPort(preferV4(ips), "443")
	metaAddr.CompareAndSwap(nil, &addr)
	return true
}

// The tunnel carries both families, but the meta fetch stays on v4
func preferV4(ips []string) string {
	for _, ip := range ips {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
			return ip
		}
	}
	return ips[0]
}

// The netstack resolver is a separate knob from the ping destination: -ping-target
// moves what TUN PING measures to, not where the tunnel resolves names.
const tunnelDNS = "1.1.1.1"

// pingTarget is set from -ping-target (flags.go) before any tunnel runs and may be
// a hostname, which pingDst resolves inside the tunnel for the reason
// resolveMetaAddr resolves metaHost: a host resolver can answer with an address
// that only routes outside the tunnel.
var (
	pingTarget = tunnelDNS
	pingAddr   atomic.Pointer[netip.Addr]
)

func pingDst(tnet *netstack.Net, timeout time.Duration) (netip.Addr, bool) {
	if a := pingAddr.Load(); a != nil {
		return *a, true
	}
	if a, err := netip.ParseAddr(pingTarget); err == nil {
		pingAddr.CompareAndSwap(nil, &a)
		return a, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, err := tnet.LookupContextHost(ctx, pingTarget)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(preferV4(ips))
	if err != nil {
		return netip.Addr{}, false
	}
	pingAddr.CompareAndSwap(nil, &a)
	return a, true
}

// The name plus what it resolved to: only the address explains the number next to
// it, and an unresolved name explains a whole column of 100% loss.
func pingTargetLabel() string {
	if a := pingAddr.Load(); a != nil && a.String() != pingTarget {
		return fmt.Sprintf("%s (%s)", pingTarget, a)
	}
	if _, err := netip.ParseAddr(pingTarget); err != nil {
		return pingTarget + " (unresolved)"
	}
	return pingTarget
}

const (
	pingInterval    = 200 * time.Millisecond
	durabilityPings = 10
	// torn down = the tunnel passes data and is then cut mid-stream, never recovering,
	// i.e. a trailing run of dropped pings. Sporadic single drops are loss, not a teardown, so we
	// key off a run of consecutive tail failures rather than a loss percentage.
	tornTailFails = 3
	// A burst of tornTailFails echoes technically fits a tail run, but with no
	// margin at all for a single stray drop:
	// measured 13 of 70 dead wg peers reported as working at 3 echoes, none at 10.
	minDurabilityPings = 5
)

// Echoes are spread over time to give DPI traffic to react to, but replies are
// matched by sequence in a shared window: a reply merely delayed by a contended
// netstack (many userspace tunnels at once) still counts instead of scoring as
// a loss.
func (s *ipStack) tunnelPing(count int, timeout time.Duration) (time.Duration, float32, bool) {
	dst, ok := pingDst(s.tnet, timeout)
	if !ok {
		return 0, 1, false
	}
	pc, err := s.tnet.DialPingAddr(netip.Addr{}, dst)
	if err != nil {
		return 0, 1, false
	}
	defer pc.Close()

	sent := make([]time.Time, count)
	got := make([]bool, count)
	buf := make([]byte, 1500)
	n := 0
	var total time.Duration

	drain := func(deadline time.Time) {
		for n < count {
			pc.SetReadDeadline(deadline)
			m, err := pc.Read(buf)
			if err != nil {
				return
			}
			seq, ok := parseEchoSeq(buf[:m])
			if !ok || seq < 0 || seq >= count || got[seq] || sent[seq].IsZero() {
				continue
			}
			got[seq] = true
			total += time.Since(sent[seq])
			n++
		}
	}

	for seq := 0; seq < count; seq++ {
		if s.sendEcho(pc, seq) {
			sent[seq] = time.Now()
		}
		drain(time.Now().Add(pingInterval))
	}
	drain(time.Now().Add(timeout)) // final window for stragglers before scoring loss

	return pingSummary(total, n), lossFraction(n, count), teardown(got)
}

func (s *ipStack) sendEcho(pc *netstack.PingConn, seq int) bool {
	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Body: &icmp.Echo{ID: 0xbeef, Seq: seq, Data: []byte("warpscout")},
	}
	wire, err := msg.Marshal(nil)
	if err != nil {
		return false
	}
	_, err = pc.Write(wire)
	return err == nil
}

func parseEchoSeq(b []byte) (int, bool) {
	m, err := icmp.ParseMessage(ipv4.ICMPTypeEchoReply.Protocol(), b)
	if err != nil {
		return 0, false
	}
	echo, ok := m.Body.(*icmp.Echo)
	if !ok || m.Type != ipv4.ICMPTypeEchoReply {
		return 0, false
	}
	return echo.Seq, true
}

func pingSummary(total time.Duration, got int) time.Duration {
	if got == 0 {
		return 0
	}
	return total / time.Duration(got)
}

func lossFraction(got, count int) float32 {
	if count == 0 {
		return 0
	}
	return float32(count-got) / float32(count)
}

// A trailing run of at least tornTailFails unanswered echoes means the tunnel
// stopped passing traffic and did not come back.
func teardown(results []bool) bool {
	if len(results) < tornTailFails {
		return false
	}
	for _, ok := range results[len(results)-tornTailFails:] {
		if ok {
			return false
		}
	}
	return true
}

// A live endpoint answers in one RTT, so a flat 50ms poll spent most of its wait
// on an already-finished handshake. The poll starts short and backs off: an
// IpcGet is 2.9us (measured), so the extra early polls cost nothing, while a
// dead endpoint still ends up polling rarely until -timeout.
const (
	handshakePollStart = 2 * time.Millisecond
	handshakePollMax   = 50 * time.Millisecond
)

func waitHandshake(ctx context.Context, dev *device.Device, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	wait := handshakePollStart
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		conf, err := dev.IpcGet()
		if err == nil && handshakeDone(conf) {
			return true
		}
		time.Sleep(wait)
		if wait < handshakePollMax {
			wait *= 2
		}
	}
	return false
}

const handshakeKey = "last_handshake_time_sec="

func handshakeDone(conf string) bool {
	i := strings.Index(conf, handshakeKey)
	if i < 0 {
		return false
	}
	v := i + len(handshakeKey)
	return v < len(conf) && conf[v] != '0'
}

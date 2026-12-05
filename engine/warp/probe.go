package warp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// traceURL is Cloudflare's plain-text echo. It is the second opinion when
// speed.cloudflare.com/meta refuses this egress, which it does for some CN
// colos - and a refused probe is not a failed tunnel, so the exit card must not
// go blank because one URL said 403.
const traceURL = "https://www.cloudflare.com/cdn-cgi/trace"

// traceIPURLs 是**不需要 DNS** 的 trace 端点，出口验证的最后一档。
//
// 为什么必须有这一档：上面两档（/meta 和 traceURL）都是域名，DNS 一挂，
// verify 就返回「数据面不通」——把一条能用的隧道判死。真机踩过两次
// （2026-10-22 白天和晚上各一次），表现和「节点没转发流量」完全一样。
// IP 字面量只要隧道还在转发就一定通，与 DNS 无关。
var traceIPURLs = []string{
	"https://1.1.1.1/cdn-cgi/trace",
	"https://1.0.0.1/cdn-cgi/trace",
}

// HostInSystemTunnel 报告当前进程发往隧道公网目标的路由是否确实落入系统 VPN 的 tun0。
//
// 用于刷新节点/辅助探测时判断「能不能直接经当前已连接的系统 VPN 发请求」：
// 若用户做了分应用放行把自己排除在 VPN 外，这里返回 false，避免直连墙外域名挂死。
func HostInSystemTunnel() bool {
	return hostStackInTun(netip.MustParseAddr(warpTunLocalV4))
}

// egressProbe answers one question: does this tunnel actually carry traffic, and
// where does it come out?
//
// It is deliberately split by data plane, because "carries traffic" means two
// different things:
//
//	netstack mode - the request is dialled *inside* the tunnel by gVisor.
//	fd mode       - the request is made by the ordinary OS network stack,
//	                which routes it into our tun because VpnService said so.
//
// The fd branch is the stronger claim of the two: it fails unless the system VPN
// is really up, really routing, and really protected, which is exactly what the
// user sees on the phone.
func egressProbe(ctx context.Context, tn tunnel, timeout time.Duration) (string, bool) {
	body, _, ok := egressProbeReason(ctx, tn, timeout)
	return body, ok
}

// egressProbeReason 与 egressProbe 相同，额外返回失败原因（写进日志用）。
func egressProbeReason(ctx context.Context, tn tunnel, timeout time.Duration) (string, string, bool) {
	return egressProbeReasonStrict(ctx, tn, timeout, false)
}

// egressProbeReasonStrict 是 egressProbeReason 的严格版：strict=true 时，
// 「TCP 连上了但 HTTPS 没有响应」**不算通过**。
//
// 为什么需要两种口径：宽松口径是为了不误杀慢端点（见 ipStack.fetchReason），
// 但把「只通了 TCP」的端点当上游载体时，赛风/抓取会在后面几十秒里全部超时，
// 而且日志里看不出是上游的问题（真机 2026-11-28：27 个地区全
// "no active tunnels"、刷新 VPN Gate 连试 3 次 deadline exceeded）。
func egressProbeReasonStrict(ctx context.Context, tn tunnel, timeout time.Duration, strict bool) (string, string, bool) {
	if st := tn.stack(); st != nil {
		// 0.2.108 这里曾经加过一个「4 条并发流复判」的兜底，**它是错的，已删**：
		//
		//	measureUnderlayBps(ctx, tn, 4, 2500ms)
		//
		// 而 speedProbeVia 内部单次拨号超时就有 5s，还要 500ms 预热 + 1200ms
		// 采样窗口 —— 2.5s 的整个预算连拨号都跑不完，永远返回 0。于是一边
		// 一个端点都救不回来，一边又从 30s 的刷新预算里白吃掉 2.5s（真机
		// 0.2.108 日志：每轮只试到 2–4 个端点就超时）。
		//
		// 真正该放宽的是**已经证明过能跑数据的端点**，那件事放在了
		// dialWGTunnel 的 proven 集合里（见 session.go），因为它知道哪些端点
		// 是历史验证过的；这一层只负责如实报告判据结果。
		return st.fetchReasonOpt(ctx, timeout, strict)
	}
	// fd 模式的验证完全押在「宿主栈会被系统路由进 tun」这一个前提上。
	//
	// 进程被 VpnService 排除（excludeSelf）或分流规则没覆盖验证端点时，这条请求
	// 走的是物理网卡：直连成功 → 把「本机 IP」当成出口 IP（假阳性，界面开始骗人）；
	// 直连被墙 → 把一个好端点判成「数据面不通」（假阴性）。两种都比不验证更坏，
	// 所以先看一眼源地址，把这件事说清楚。
	tunLocal := netip.MustParseAddr(warpTunLocalV4)
	if !hostStackInTun(tunLocal) {
		return "", fmt.Sprintf("宿主栈没被路由进隧道（发往 %s 的源地址是 %s，tun 是 %s：进程被 VpnService 排除或分流规则没覆盖验证端点）",
			routeProbeEndpoint, hostRouteSourceString(), tunLocal), true
	}
	if body, ok := fetchExitViaSystem(ctx, timeout); ok {
		return body, "", true
	}
	if ctx.Err() != nil {
		return "", "系统网络请求超时", false
	}
	// 把**最后一跳的真实错误**带出来（0.2.101）。
	//
	// 以前这里只有一句「数据面不通」，于是 wwarp 失败时（外层 wg 已上线、
	// 内层 13 个端点全部握手成功但数据面不通）完全分不清是：
	//   · 宿主栈的包没进 tun（路由/排除名单问题）；
	//   · 进了 tun 但内层设备没往上送（bind / 嵌套问题）；
	//   · 送出去了但回程被丢（MTU / 对端策略）。
	// 这三类的修法完全不同，日志里必须能分开。
	return "", "系统网络请求失败（数据面不通）：" + lastSystemProbeErr(), false
}

// lastSystemProbeErr 返回最近一次 fd 模式出口验证的底层错误（可能为空）。
func lastSystemProbeErr() string {
	systemProbeErrMu.Lock()
	defer systemProbeErrMu.Unlock()
	if systemProbeErr == "" {
		return "没有拿到具体错误"
	}
	return systemProbeErr
}

// fetchExitViaSystem 只做「IP 字面量」的出口验证。
//
// 数据面真通时 1-2 秒就返回；不通时最多 2.5 秒就判失败，能立刻换下一个端点。
// 这里**不再试 DNS 档**：节点拦 DNS 不代表数据面死，但等 DNS 超时会把每个死端点
// 拖到 8-10 秒 —— 真机日志里 awg 的 30s 预算只来得及试 3 个端点，只能一路回退
// 到 masque（再注册 + 15s），这就是「更新节点要一分多钟」的直接原因。
//
// **嵌套隧道（wwarp）放宽到 5s**（0.2.103）：内层要多走一跳，RTT 是单层的两倍，
// 2.5s 里常常连 TLS 都握不完。真机（xhwarp-log-20261202-193728）内层连续 14 个
// 端点都是 `context deadline exceeded`、第 15 个才通过 —— 用户看到的就是
// 「连得很慢，中间一直在报错」。
func fetchExitViaSystem(ctx context.Context, timeout time.Duration) (string, bool) {
	limit := 2500 * time.Millisecond
	if outer != nil {
		limit = 5 * time.Second
	}
	if timeout <= 0 || timeout > limit {
		timeout = limit
	}
	deadline := time.Now().Add(timeout)
	first := timeout / 2
	if first < 800*time.Millisecond {
		first = timeout
	}
	if body, ok := fetchMetaViaLiteral(ctx, first, "tcp4"); ok {
		return body, true
	}
	left := time.Until(deadline)
	if left < 300*time.Millisecond {
		return "", false
	}
	return fetchMetaViaLiteral(ctx, left, "")
}

// freshTransport 返回一个**不复用连接**的 Transport（network 为空 = 双栈）。
//
// 为什么必须每次新建连接：不带 Transport 的 http.Client 用 http.DefaultTransport，
// 它的连接池里可能有一条**系统 VPN 建立之前**就建好的连接（例如首页「本机 IP」
// 那次探测）。复用它 = 绕过隧道，于是「隧道在转发流量」这个结论变成假阳性
// （出口 IP 显示成本机 IP），正是 0.2.75 之前那种「连上了、出口却不对」的形态。
func freshTransport(timeout time.Duration, network string) *http.Transport {
	tr := &http.Transport{
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: timeout,
	}
	if network != "" {
		dialer := &net.Dialer{Timeout: timeout}
		tr.DialContext = func(dctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dctx, network, addr)
		}
	}
	return tr
}

// fetchMetaViaLiteral 只走 IP 字面量（traceIPURLs 全是 IP，不触发解析）。
func fetchMetaViaLiteral(ctx context.Context, timeout time.Duration, network string) (string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: timeout, Transport: freshTransport(timeout, network)}
	var lastErr error
	for _, u := range traceIPURLs {
		body, err := fetchMetaErr(reqCtx, client, u)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", u, err)
			continue
		}
		if ip, _ := parseExitIPCountry(body); ip != "" {
			setSystemProbeErr("")
			return body, true
		}
		lastErr = fmt.Errorf("%s: 响应里没有 ip", u)
	}
	if lastErr != nil {
		setSystemProbeErr(lastErr.Error())
	}
	return "", false
}

// systemProbeErr 记录 fd 模式出口验证**最后一次**的底层错误。
//
// 为什么要有：`fetchMetaViaLiteral` 把错误吞掉只返回 bool，失败时日志里只剩
// 一句「数据面不通」。wwarp 那次（外层 wg 已上线、内层 13 个端点全握手成功
// 但数据面不通）就是被这句话挡住，分不清是「包没进 tun」还是「进了没送出去」
// 还是「送出去回程被丢」—— 三者的修法完全不同。
var (
	systemProbeErrMu sync.Mutex
	systemProbeErr   string
)

func setSystemProbeErr(s string) {
	systemProbeErrMu.Lock()
	systemProbeErr = s
	systemProbeErrMu.Unlock()
}

// fetchViaSystem fetches the exit metadata over the normal network stack.
//
// 先强制 IPv4，拿不到再退回双栈。原因：手机是双栈时 Go 的拨号会先选 IPv6，
// Cloudflare 于是把 240e:… 那一长串回给我们，界面「本机 IP」就变成了 v6 ——
// 而用户（与运营商账单）认的是那个 IPv4。纯 v6 网络里第一步必然失败，这时
// 仍要能出数，所以保留双栈兜底，而不是把 v6 网络直接判死。
func fetchViaSystem(ctx context.Context, timeout time.Duration) (string, bool) {
	if body, ok := fetchMetaVia(ctx, timeout, "tcp4"); ok {
		return body, true
	}
	return fetchMetaVia(ctx, timeout, "")
}

// fetchMetaVia 用指定 network（"tcp4" 或空=双栈）取一次出口元数据。
func fetchMetaVia(ctx context.Context, timeout time.Duration, network string) (string, bool) {
	// 同样用不复用连接的 Transport：这条路径既是「本机 IP」也是出口信息，
	// 复用一条建隧道之前的连接会一直报旧的出口（见 freshTransport 的说明）。
	client := &http.Client{Timeout: timeout, Transport: freshTransport(timeout, network)}
	// **先试 IP 字面量，并且每档独立超时**。
	//
	// 以前顺序是 metaURL → traceURL → IP 字面量，三档共用一个 reqCtx。DNS 被墙
	// 或节点不放行 53 时，前两档会把整个 timeout 吃光，IP 字面量永远没机会跑 ——
	// 真机日志里成片的「握手成功…数据面不通（隧道内请求超时）」就是这么来的，
	// 而同一批端点其实数据面是通的。IP 字面量不需要 DNS，1-2 秒就能证明通不通，
	// 失败也能更快换下一个端点。
	deadline := time.Now().Add(timeout)
	per := timeout / 2
	if per < 2*time.Second {
		per = 2 * time.Second
	}
	if per > 4*time.Second {
		per = 4 * time.Second
	}
	try := func(u string) (string, bool) {
		left := time.Until(deadline)
		if left <= 0 {
			return "", false
		}
		d := per
		if d > left {
			d = left
		}
		if d < 500*time.Millisecond {
			return "", false
		}
		reqCtx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		return fetchMeta(reqCtx, client, u)
	}
	for _, u := range traceIPURLs {
		if body, ok := try(u); ok {
			return body, true
		}
	}
	// 剩余预算再给 DNS 档：meta 字段最全，trace 是轻量兜底。
	for _, u := range []string{metaURL, traceURL} {
		if body, ok := try(u); ok {
			return body, true
		}
	}
	return "", false
}

// traceValue pulls one "key=value" line out of a /cdn-cgi/trace body.
func traceValue(body, key string) string {
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// parseExitIPCountry extracts an exit IP and country code from Cloudflare trace,
// /meta JSON, ip-api JSON, or ipinfo/ipify JSON responses.
func parseExitIPCountry(body string) (ip, country string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", ""
	}
	if strings.HasPrefix(body, "{") {
		var m struct {
			ClientIP    string `json:"clientIp"`
			IP          string `json:"ip"`
			Query       string `json:"query"`
			Country     string `json:"country"`
			CountryCode string `json:"countryCode"`
			Colo        struct {
				CCA2 string `json:"cca2"`
			} `json:"colo"`
		}
		if json.Unmarshal([]byte(body), &m) == nil {
			ip = m.ClientIP
			if ip == "" {
				ip = m.IP
			}
			if ip == "" {
				ip = m.Query
			}
			country = m.Country
			if country == "" {
				country = m.CountryCode
			}
			if country == "" {
				country = m.Colo.CCA2
			}
			if ip != "" || country != "" {
				return strings.TrimSpace(ip), strings.TrimSpace(country)
			}
		}
	}
	ip = traceValue(body, "ip")
	country = traceValue(body, "loc")
	return strings.TrimSpace(ip), strings.TrimSpace(country)
}

// latencyTarget is a Cloudflare anycast address: it is one hop from any WARP
// egress, so what the measurement mostly contains is our own tunnel, not the
// far side of the internet.
const latencyTarget = "1.1.1.1:443"

// ProbeLatency measures one TCP round trip to Cloudflare.
//
// In fd mode this really does travel through the tunnel (the OS routes it into
// our tun), so the number on the home screen is the latency of the connection
// the user is actually using. In netstack mode it would measure the phone's own
// uplink instead, which is why the sampler only runs while a session is up.
func ProbeLatency(ctx context.Context, timeout time.Duration) (int64, bool) {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	conn, err := (&net.Dialer{}).DialContext(reqCtx, "tcp", latencyTarget)
	if err != nil {
		return 0, false
	}
	conn.Close()
	return time.Since(start).Milliseconds(), true
}

// CountersTrustworthy 报告 Counters() 的读数是否可信到能用来判「零流量 = 出口已死」。
//
// 只有赛风这一支需要判断：它的字节数来自 tunnel-core 自己上报的
// BytesTransferred 通知，第一帧到达之前读到的 0 只是「还没数据」，
// 不代表「隧道没在传」。
func (s *Session) CountersTrustworthy() bool {
	if s == nil {
		return true
	}
	if s.psiphon != nil {
		return s.psiphon.bytesSeen.Load()
	}
	return true
}

// ExitLatency 经**当前出口**测一次真实往返延迟（毫秒）。
//
// 为什么需要它（2026-11-30 真机两份日志的两个问题）：
//
//   - 订阅模式 + OpenVPN 出口：首页延迟从开始到结束都是「测量中」；
//   - WARP 模式 + 赛风出口：延迟有、上下行 0（延迟来自别处，见下）。
//
// 引擎里原有的延迟来源在出口模式下**都不成立**：
//
//  1. warp.ProbeLatency —— 走宿主栈。出口模式下进程被 addDisallowedApplication
//     排除出 VPN（真机日志第 711 行：「本进程的 socket 不进隧道…」），源地址是
//     wlan0 的 192.168.x，发往隧道内地址必超时；而 hostsProbe 为假时整段被跳过。
//  2. mihomo 的 /proxies/<组>/delay —— 只对「订阅出口」成立（出口是 mihomo
//     里一个出站）。WARP 模式 + 赛风时出口在 mihomo 之外，没有这个组。
//
// 正确做法：经**出口自己的本地 SOCKS** 拨一次（Psiphon 的 127.0.0.1:xxxxx）。
// 那是数据真正经过的那条路，且不受「进程是否在隧道内」影响。
//
// ok=false 表示「这次没测通」（出口还没就绪 / 请求超时），调用方应保留上一次
// 的数值 —— 清零在首页等于退回「测量中」，正是要修的那个现象。
func (s *Session) ExitLatency(tries int, perTry time.Duration) (int64, bool) {
	if s == nil {
		return 0, false
	}
	// 订阅模式的出口组延迟走 warpBackend.SubExitDelay（mihomo /delay），更贴近
	// 内核自己的统计口径，不由这里负责。
	if s.psiphon != nil {
		if addr := s.psiphon.SocksAddr(); addr != "" {
			return ProbeLatencyViaSocks(context.Background(), addr, tries, perTry)
		}
	}
	return 0, false
}

// DataPlaneFailReason 报告出口数据面通道「确定建不起来」的原因（没有则为空）。
//
// 两种出口会走到这里，原因不同但后果一样（隧道显示已连接、一个网页都打不开）：
//
//   - Psiphon：tun 的承载通道是隧道之上另开的一条 SSH 通道，失败后 tunnel-core
//     永不重试（见 psiphon.go 里 waitDataPlane 的长注释）。
//   - OpenVPN：包泵退了但 socket 没报错。最常见的是**对端静默丢包** ——
//     本地既不报错也不关闭，ReadIPPacket 永远阻塞，保活 ping 写进内核也"成功"
//     （数据进了黑洞）。2026-11-29 真机的「用一会儿就断网、首页上下行 0、
//     日志静止」就是这一种，以前完全没有检测手段（见 openvpnExit 的
//     lastRecvNano / silentFor 与 openvpnSilentLimit）。
func (s *Session) DataPlaneFailReason() string {
	if s == nil {
		return ""
	}
	if s.psiphon != nil {
		return s.psiphon.dataPlaneError()
	}
	if s.ovpn != nil {
		return s.ovpn.FailureReason()
	}
	return ""
}

// Counters reports cumulative (tx, rx) bytes of the data plane since the session
// was created. Zeros when the tunnel has no OS device to count.
func (s *Session) Counters() (tx, rx uint64) {
	if s == nil {
		return 0, 0
	}
	// OpenVPN 出口时 tn 是外层 netstack，它数的是加密后的包（含封装），跟用户在
	// 界面上看到的「上下行流量」不是一回事；直接数 tun 与节点之间的 IP 包更准。
	if s.ovpn != nil {
		return s.ovpn.counters()
	}
	// Psiphon packet tunnel 独占系统 tun：没有 netstack 也没有 OpenVPN 泵，
	// 只能从那张网卡的统计里读（见 tunstat.go 的说明）。
	// 以前这里直接落到下面的 tn == nil 分支返回 (0,0)，于是「订阅 + 赛风」
	// 首页永远显示上下行 0 —— 用户据此以为没流量，其实数据在走。
	if s.psiphon != nil {
		// **首选 Psiphon 自己的实时字节通知**（0.2.95）。
		//
		// 读网卡统计（下面两条）在真机上不可靠：Android 对 VPN 接口的
		// /sys/class/net/<iface>/statistics 常被 SELinux 挡住，而 /proc/net/dev
		// 里 tun0 的计数在「packet tunnel 自己 hold fd」时也不一定涨。
		// 2026-11-30 两份真机日志就是铁证：Psiphon 结束时报 received=32 MB，
		// 而这里读出 0，于是采样器判「30 秒零流量」→ 自动重连两次。
		if tx, rx, ok := s.psiphon.liveBytes(); ok {
			return tx, rx
		}
		// 网卡名的解析放在 psiphonExit 里（内部用 atomic 缓存，可并发调用）：
		// Counters 由采样协程每 2 秒调一次，不在这里改 Session 字段就不会有竞态。
		if iface := s.psiphon.tunIfaceForCounters(); iface != "" {
			if rx, tx, ok := tunIfaceCounters(iface); ok {
				// 口径与其它出口对齐：tx = 手机上传，rx = 手机下载。
				return tx, rx
			}
		}
		if rx, tx, ok := anyTunIfaceCounters(); ok {
			return tx, rx
		}
	}
	if s.tn == nil {
		return 0, 0
	}
	return s.tn.counters()
}

// ProbeNetwork reports the address the internet sees for this phone right now.
//
// With the tunnel up that is the exit; with it down it is the carrier or Wi-Fi
// address, which is what the home screen shows as "your IP" before connecting.
// One function for both keeps the two numbers comparable: they come from the
// same probe, so "connected" cannot show a value measured some other way.
func ProbeNetwork(ctx context.Context, timeout time.Duration) (ip, country string, ok bool) {
	body, ok := fetchViaSystem(ctx, timeout)
	if !ok {
		return "", "", false
	}
	var m struct {
		ClientIP string `json:"clientIp"`
		IP       string `json:"ip"`
		Country  string `json:"country"`
	}
	if err := json.Unmarshal([]byte(body), &m); err == nil {
		ip, country = m.ClientIP, m.Country
		if ip == "" {
			ip = m.IP
		}
	}
	if ip == "" {
		ip = traceValue(body, "ip")
	}
	if country == "" {
		country = traceValue(body, "loc")
	}
	if ip == "" {
		return "", "", false
	}
	return ip, country, true
}

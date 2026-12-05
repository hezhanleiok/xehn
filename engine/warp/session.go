package warp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	urlpkg "net/url"
	"strconv"
	"strings"
	"time"
)

// 协议 id 与桌面版 flags.go 里的常量逐字一致 —— 以后两边要互相转发配置时
// 不会因为字符串不同而失效。
//
// protoWG/protoAWG/protoMASQUE/protoMASQUEH2 已由 warp.go 定义（它在同一包里
// 维护 protoRuns 与 parseProto，是这些常量的唯一归属）；这里只补 WARP-in-WARP
// 这一个「会话层」才有的协议名，避免重复声明。
const protoWWARP = "wwarp"

// isMasqueProto 判断是否走 MASQUE（CONNECT-IP；h3 与 h2 只是底层传输不同，
// 上层隧道与拨号流程完全一样）。masque-x2（H3 套 H3）也在这里分派，它的内外
// 两层用的都是同一套 CONNECT-IP 流程，见 masque_nest.go。
func isMasqueProto(p string) bool {
	return p == protoMASQUE || p == protoMASQUEH2 || p == protoMASQUEX2
}

// protoRunFor 只放行库里真的实现了的两种协议。默认 awg：WARP 的 AZWG/混淆参数
// 在受限网络里比裸 WG 更容易出去，桌面版也是这个默认。
func protoRunFor(p string) (protoRun, error) {
	if p == "" {
		p = protoAWG
	}
	switch p {
	case protoWG, protoAWG:
		return parseProto(p)
	}
	return protoRun{}, fmt.Errorf("不支持的协议 %q（安卓版当前支持 %s / %s）", p, protoWG, protoAWG)
}

// Options 是一次拨号尝试的参数。
type Options struct {
	Proto    string // "wg" | "awg" | "masque" | "masque-h2" | "wwarp"
	Endpoint string // 可选：钉死 ip:port；空则从内置端点池里试
	// Prefer 是「上一次成功用过的端点」（ip:port）：它会被排到候选最前面，但**不是**
	// 唯一候选 —— 它也可能已经失效，后面的池子照试。受限网络里端点质量差异很大，
	// 不记这个的话每次连接都要重新扫一遍、试掉一大半预算才碰到能过数据的端点。
	Prefer string
	// PreferList 是「历史上验证过能用」的端点列表（ip 或 ip:port），按好到差排。
	//
	// 与 Prefer 的区别是它记的是**整批**，不是一个：真机日志里每次连接都重新扫
	// 29 个端点、每次扫出来的赢家还不一样（8.6.112.92 / .50 / .96 / .104 …），
	// 因为池子是随机抽样的。只记一个赢家时，下一个赢家又得从头试一遍。
	//
	// 这里的端点全部来自 OnVerified 的实测（握手成功 + 出口验证通过），
	// 所以直接排到候选最前面试，命中率高、省掉整轮扫描。
	PreferList []string
	// OnVerified 在某个端点**通过出口验证**时回调（不管速度是否达到地板）。
	//
	// 调用方用它把端点记进持久缓存：下一轮连接/刷新/测延迟就不用再扫一遍池子。
	// bps 是本轮量到的吞吐，0 表示「没测速（未开速度地板或测不出来）」。
	OnVerified func(endpoint string, bps int64)
	// Skip 是本次不要试的端点（ip 或 ip:port）。Psiphon 叠加失败后「换一个端点
	// 重试」用它跳过刚刚被掐断的那个 —— 同一个端点再试，大概率还是一样。
	Skip string
	// SkipList 是多轮重试时累计跳过的端点集合（ip 或 ip:port）。
	SkipList []string
	// 端点地址族偏好：false = v4 优先（默认），true = v6 优先。MASQUE 的
	// 候选列表与 WG 的端点池都按它排序；与 Config.IPv6 语义一致。
	IPv6 bool
	// —— 以下只在 Proto == "wwarp"（WARP-in-WARP）时有意义 ——
	// InnerProto 是内层隧道协议（默认 wg）；外层协议用 ThroughProto（默认 wg）。
	// Through 可选，钉死外层端点 ip:port；空则按 v4/v6 偏好从池子里试。
	InnerProto   string
	ThroughProto string
	Through      string
	// 每个 /24 取几个候选。库里的池子每个 /24 有 256 个地址，全试一遍要很久，
	// 所以按需抽样（和桌面版 scan 的 -per-subnet 是同一个思路）。
	Sample int
	// 单个端点握手超时。太小会把好端点误判，太大又让失败很慢。
	HandshakeTimeout time.Duration
	// 出口验证超时（隧道内一次真实 HTTPS 往返）。
	VerifyTimeout time.Duration
	// RequireEgress 要求出口验证**必须真的拿到 HTTPS 响应**才算通过。
	//
	// 默认 false（宽松）：隧道内 TCP 拨号成功就判可用，只写一行警告。这是为了
	// 不误杀「单流冷启动慢、多流其实能跑」的端点（真机 1 流 ≈0 KB/s、4 流
	// ≈292 KB/s）。但这条宽松规则对「拿它当载体」的流程是有害的：
	//
	//	赛风地区测速：上游只通了 TCP、HTTPS 一个字节都没回来，27 个地区的
	//	controller 全部「no active tunnels」—— 真机 2026-11-28 日志。
	//	刷新 VPN Gate：同一条上游，抓取直接 context deadline exceeded，
	//	连试 3 次全失败。
	//
	// 所以「上游要真的传数据」的调用方（赛风上游 / 抓取上游）必须显式打开它，
	// 让坏端点当场被跳过，而不是带着它把后面几十步全拖死。
	RequireEgress bool
	// MinSpeedBps > 0 时，端点通过出口验证后还要量一次 4 流吞吐；低于这个值
	// 就换下一个端点（最多 SpeedTries 个），全都不达标时回退到最快的那一个。
	//
	// 为什么要它：端点池里既有 17 MB/s 的好端点，也有 0.7 MB/s 的坏端点
	// （2026-11-28 两份日志对比），而以前只取「第一个能过验证的」—— 上游速度
	// 全看运气，用户看到的就是「以前 100 多兆，现在几兆」。
	MinSpeedBps int64
	// SpeedTries 是最多测几个端点的速度（默认 2）。
	SpeedTries int
	// KnownBps 是持久缓存里的「端点（ip:port）→ 实测吞吐」。
	//
	// fd 模式（系统 VPN）没有进程内 netstack，本隧道量不出速度，只能靠
	// scanUnderlaySpeeds 的预扫描和上一轮写进缓存的结果。见 endpoint_speed.go。
	KnownBps map[string]int64
	// 整次拨号的时间预算。手机网络里端点成功率不高（这个网络实测约 20%），
	// 如果不设上限，一个被墙的网络可以让界面转十几分钟。到点就老实报失败。
	Budget time.Duration
	// 端口尝试顺序；空则用 2408 → 500 → 1701 → 4500。
	Ports []int
	// 本地 SOCKS5 监听地址，例如 "127.0.0.1:1080"；空则不监听。
	// 端口写 0（"127.0.0.1:0"）就是让内核选一个空闲端口，实际端口用
	// Session.SocksAddr() 读回来 —— 固定端口在「上一个监听还没收干净」时
	// 会 bind 失败，而这正是 Psiphon 上游反复连不上端口的那类现场。
	SocksListen string
	// SocksRequired 表示「这个本地 SOCKS 是后续流程的必经之路」：bind 失败时
	// 整个拨号必须失败，而不是像仅代理模式那样写一行日志继续。
	//
	// Psiphon 的上游就是这种：它的 UpstreamProxyURL 指向这个端口，端口没开
	// 或者开在别人手里，tunnel-core 只会一遍遍拨一个死端口，最后报「隧道一个
	// 都建立不起来」，看不出真正原因是本地端口。
	SocksRequired bool
	// SocksInternal 表示这个监听只给内部流程用（目前只有 Psiphon 的上游），
	// 不是「本地代理 / 局域网共享」给用户的入口 —— 界面不该显示它的地址。
	SocksInternal bool
	// MTU 覆盖这次拨号的隧道 MTU（0 = 按协议默认）。
	// 只有 MASQUEX2 的外层用它：外层要装得下内层 1200 字节的 QUIC 初始包，
	// 必须比内层大，见 masque_nest.go 的 masqueX2OuterMTU。
	MTU int
	// NoParallelUplink 关掉「上行多条 CONNECT-IP 会话并行」。
	// 嵌套（MASQUEX2）的内层必须关：它的所有会话都挤在外层那一条隧道里，
	// 多开只会让三条 QUIC 互相抢外层的一个拥塞窗口。
	NoParallelUplink bool
	// NoHedge 关掉「并发拨号竞速」（目前只有 MASQUE 用）。
	//
	// Psiphon 的上游必须关：它只有一个本地 SOCKS 端口，同时拨三个端点等于让
	// Psiphon 自己跟自己抢那一条上游，只会更慢更不稳。
	NoHedge bool
	// Rules 是分流规则（仅代理模式用）。nil = 全部走隧道。
	// **不要**给 Psiphon 的上游 SOCKS 传规则：上游必须无条件全部走隧道。
	Rules *RuleSet
	// 进度回调，用于把每一步写进 App 日志。
	Report func(string)
}

// Session 是一条已经建立并验证过数据的隧道。
//
// ExitIP/Country/Colo 是通过隧道真实请求 Cloudflare /meta 得到的，不是猜的：
// 桌面版的历史 bug 就是拿「基础协议端点的国家」当出口国家，结果 Psiphon 出口
// 在澳洲却显示成别的国家。
type Session struct {
	tn            tunnel
	UnderlayProto string
	// ln 是「内部」监听：目前只有 Psiphon 的上游用它（tunnel-core 必须有一个
	// 本地 SOCKS 才能挂上去）。它对用户没有意义，地址也不会暴露给界面。
	ln net.Listener
	// userLn 是**面向用户**的监听（本地代理 / 局域网共享）。
	//
	// 单独一个字段是必要的：Psiphon 会话里两个监听同时存在，界面要显示的是
	// 「局域网里的电脑能不能连」的那一个（可能是 0.0.0.0），而不是内部那条。
	userLn net.Listener
	// hostResolveFirst：内部 SOCKS 桥连的是节点域名，先宿主解析（见 socksPath）。
	hostResolveFirst bool
	Endpoint         string
	ExitIP           string
	Country          string
	Colo             string
	// 隧道内一次 HTTPS 往返的耗时。
	RTT time.Duration
	// outer 是 WARP-in-WARP 的外层隧道（普通会话为 nil）。它只承载内层
	// WireGuard 的 UDP，系统看不到，所以必须跟着本 Session 一起回收。
	outer *nest
	// tunFD 是本会话占用的系统 tun fd（只有 Psiphon 会话才有）。Psiphon 的
	// packet tunnel 会 dup 一份自己用（psiphon/common/tun/tun_unix.go 的
	// fileFromFD），**原 fd 始终留在我们手上**：不在这里关掉，系统 VPN 就会一直
	// 挂着 —— 实测断开后「设置 → VPN」仍是已连接，只有杀进程才恢复。
	tunFD int
	// psiphon 非 nil 时，本会话的最终出口是进程内 Psiphon（见 psiphon.go）：
	// tn 只是它的上游载体，系统 tun fd 归 Psiphon 的 packet tunnel。
	psiphon *psiphonExit
	// ovpn 非 nil 时，本会话的最终出口是 OpenVPN 节点（见 openvpn.go）：
	// tn 只是外层载体（netstack），系统 tun fd 由本文件的包泵读写。
	ovpn *openvpnExit
}

func (o *Options) fill() {
	if o.Sample <= 0 {
		o.Sample = 2
	}
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = 2500 * time.Millisecond
	}
	if o.VerifyTimeout <= 0 {
		o.VerifyTimeout = 8 * time.Second
	}
	if o.Budget <= 0 {
		o.Budget = 45 * time.Second
	}
	if len(o.Ports) == 0 {
		o.Ports = []int{2408, 500, 1701, 4500}
	}
}

func (o *Options) report(msg string) {
	if o.Report != nil {
		o.Report(msg)
	}
}

// Dial 建立并验证一条隧道。所有协议都从这里分派，WG/AWG 在 dialWGTunnel 里。
func Dial(ctx context.Context, o Options) (*Session, error) {
	o.fill()
	// WARP-in-WARP（wwarp）先拨外层、再把内层套进去，所以要在 protoRunFor
	// 之前分派：它不是一条独立传输，而是一种「组合」。
	if o.Proto == protoWWARP {
		return dialWWarp(ctx, o)
	}
	// MASQUE 是另一条传输：端点来自登记响应而不是扫描池，也不需要 amneziawg-go。
	// 所以它在协议分派这一层就分开走，WG 那条路一行都不用动。
	if isMasqueProto(o.Proto) {
		s, err := dialMasque(ctx, o)
		// 0.2.107：用户选了 h2 就当 h2 用。以前这里会静默改成 h3 —— 那等于
		// 用户选的协议不是最终前置，与「选哪个就用哪个」冲突。对照实验可开
		// XEHN_ALLOW_PROTO_FALLBACK=1 恢复旧行为。
		if err == nil || o.Proto != protoMASQUEH2 || !protoFallbackAllowed() {
			return s, err
		}
		// HTTP/2 这条传输在部分网络/边缘上根本建不起 CONNECT-IP 流（TCP 被拦、
		// 边缘不认这个 authority）。对照实验时明确写一条日志，再用 HTTP/3 试一轮。
		o.report(fmt.Sprintf("MASQUE(HTTP/2) 没建起来（%v）；改用 HTTP/3 再试一轮…", err))
		o.Proto = protoMASQUE
		if o.Budget <= 0 || o.Budget > 30*time.Second {
			o.Budget = 30 * time.Second
		}
		return dialMasque(ctx, o)
	}
	run, err := protoRunFor(o.Proto)
	if err != nil {
		return nil, err
	}
	return dialWGTunnel(ctx, o, run)
}

// stackDialedAlive 报告最近一次出口验证里 TCP 有没有真的双向通（SYN-ACK 回来）。
// fd 模式（系统 VPN）没有进程内 stack，一律 false —— 那条路不做这种放行。
func stackDialedAlive(tn tunnel) bool {
	st := tn.stack()
	return st != nil && st.lastDialed.Load()
}

// dialWGTunnel 建立并验证一条 WG/AWG 隧道。它会依次尝试候选端点，第一个
// 「握手成功且能真正过数据」的端点胜出；只握手不传数据的端点会被跳过，
// 而不是报成功。WARP-in-WARP 的内层也走这里（此时全局 outer 非 nil，
// newWGTunnel 会把 bind 换成跑在外层 netstack 里的 socket）。
func dialWGTunnel(ctx context.Context, o Options, run protoRun) (*Session, error) {
	// 上次成功的端点优先试（IP 与端口都提前），见 Options.Prefer。
	o.Ports = preferPortFirst(o.Ports, o.Prefer)
	cands, err := candidates(o)
	if err != nil {
		return nil, err
	}
	o.report(fmt.Sprintf("候选端点 %d 个 × 端口 %v（%s），预算 %s", len(cands), o.Ports, o.Proto, o.Budget))
	deadline := time.Now().Add(o.Budget)

	// fd 模式（系统 VPN / 纯 WARP）的上游择优 —— 见 endpoint_speed.go。
	//
	// **必须在 newTunnel(run) 建立 fd 隧道之前完成**：如果先建 fd 隧道，同一个
	// WARP 账号私钥同时存在两条活跃 WireGuard 设备，会互相竞争对端会话并把刚建好
	// 的状态踢乱。
	var pick endpointPick
	if o.MinSpeedBps > 0 && tunFD > 0 && o.Endpoint == "" && len(o.Ports) > 0 && len(cands) > 0 {
		budget := 15 * time.Second
		if left := time.Until(deadline); left < budget {
			budget = left
		}
		if budget > 5*time.Second {
			if o.KnownBps == nil {
				o.KnownBps = make(map[string]int64, 4)
			}
			pick = scanUnderlaySpeeds(ctx, run.isAWG(), cands, o.Ports[0],
				o.SpeedTries, budget, o.KnownBps, o.report)
			if pick.Bps > 0 {
				o.KnownBps[pick.Endpoint] = pick.Bps
				if a, pok := parseEndpointIP(pick.Endpoint); pok {
					a = a.Unmap()
					head := make([]netip.Addr, 0, len(cands))
					head = append(head, a)
					for _, ip := range cands {
						if ip != a {
							head = append(head, ip)
						}
					}
					cands = head
					o.report(fmt.Sprintf("本轮从最快的 %s（≈%d KB/s）开始", pick.Endpoint, pick.Bps/1024))
				}
			}
		}
	}

	tn, err := newTunnel(run)
	if err != nil {
		return nil, fmt.Errorf("初始化 %s 隧道失败: %w", o.Proto, err)
	}
	// 出错路径统一由各自的 return 关闭；成功路径把 tn 交给 Session。
	ok := false
	defer func() {
		if !ok {
			tn.Close()
		}
	}()

	// 端口在外层、端点在内存：先在同一个端口上把候选试一遍，再换端口。
	// 这样「端口被墙」的网络能在第一轮就排掉端口，而不用为每个端点把
	// 四个端口都等一遍。
	attempts := 0
	var lastErr error

	// 「历史已证明能跑数据」的端点：Prefer（上次成功）＋ PreferList（复用缓存）。
	//
	// 它们不该被本次的严格验证一票否决（0.2.109，真机 2026-12-03 21:30）：
	//
	//	[vpngate] 8.6.112.229:2408 握手成功，验证出口…
	//	[vpngate] 8.6.112.229:2408 数据面不通（隧道内 TCP 能连，但 HTTPS 没有任何
	//	          响应（数据面不可用）），换下一个
	//	… 8.6.112.90 / .154 / .35 / .66 / .236 / 8.34.70.101 全部同样的下场
	//
	// 而同一份日志里 8.6.112.47 / .98 / .172 刚刚在连接路径上被验证可用。判据
	// 本身没错（要求「隧道内真的跑完一个 HTTPS」），错在**用它去否决已经证明
	// 过的端点**：这条网络上单条冷启动 TCP 常常十几秒才回第一个字节
	// （见 tunnel.go 414–422），6s 的窗口对它太短，于是「刚验证过可用」的端点
	// 在下一分钟就被判死 —— 用户看到的就是「刷新节点一直失败，可直连秒连」。
	//
	// 所以：放宽的只是「历史证明过」的端点，且只在 TCP 已经双向通（SYN-ACK 回来
	// = 数据面活着）时放行；没证明过的端点仍旧严格判死。
	proven := make(map[string]bool, len(o.PreferList)+1)
	addProven := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			proven[s] = true
		}
	}
	addProven(o.Prefer)
	for _, p := range o.PreferList {
		addProven(p)
	}

	// accept 把一条已通过验证的隧道封装成 Session（出口信息、本地 SOCKS 都在这里）。
	accept := func(endpoint, body, why string, start time.Time) (*Session, error) {
		s := &Session{
			tn:            tn,
			UnderlayProto: o.Proto,
			Endpoint:      endpoint,
			RTT:           time.Since(start),
		}
		s.applyMeta(body)
		if s.ExitIP == "" && s.Country == "" {
			if why != "" {
				// why 非空说明这次「通过」没有证据：不是端点拒了 /meta，
				// 而是我们根本没法验证（最典型的就是进程被排除出 VPN）。
				// 绝不能顺手填一个 IP —— 那正是「显示已连接、出口却是本机 IP」。
				o.report("警告：" + why + "；本次不给出口 IP（界面会显示「获取中」）")
			} else {
				o.report("警告：出口信息解析为空（/meta 被拒），但数据面已验证")
			}
		} else {
			o.report(fmt.Sprintf("出口 %s (%s)", s.ExitIP, s.Country))
		}
		// 本地 SOCKS 两种模式都要开：仅代理模式是唯一入口，fd 模式是
		// 「本地代理 / 局域网共享」的入口（以前这里按 stack() != nil 跳过，
		// 导致 VPN 模式的开关形同虚设）。
		if o.SocksListen != "" {
			if !s.startSocksAt(ctx, o.SocksListen, o.report, o.Rules, o.SocksInternal) && o.SocksRequired {
				// 端口是后续流程的必经之路（Psiphon 上游）：不能静默降级，
				// 否则调用方会拿到一条「隧道通了、但没人能用」的会话。
				return nil, fmt.Errorf("本地 SOCKS 端口 %s 起不来，而它这次是必需的（后续流程要连它）", o.SocksListen)
			}
		}
		// 【0.2.110】fd 模式连上之后，用「用户真实在走的那条路」（宿主栈经系统 tun）
		// 给这个端点打分，写回持久缓存。
		//
		// 为什么必须在**连上之后**量：fd 模式下这个进程里没有 netstack，连接前的
		// 预扫描只能临时起一条 netstack 会话，量的是「我们这一侧」的转发能力，和
		// 用户浏览器走的路差 8 倍（0.2.108 真机两份口径：上游 9615 KB/s vs 用户
		// 实测 4 Mbps）。参数一致、代码一致，21:30 抽到 8.35.211.62 是 15646 KB/s、
		// 23:10 抽到 8.6.112.80 只有 610 KB/s —— 池子里既有 125 Mbps 也有 5 Mbps，
		// 「之前几百兆、现在几十兆」只是抽奖结果不同，不是哪段转发退化了。
		//
		// 打分之后 rememberVerified 取历史最大值（只升不降），下一轮 loadVerifiedBps
		// 按速度降序把它排到候选最前，于是「用过一次好端点」= 以后都能命中它。
		if o.OnVerified != nil && tn.stack() == nil && endpoint != "" &&
			(o.Proto == "" || o.Proto == protoWG || o.Proto == protoAWG) {
			go func() {
				select {
				case <-time.After(3 * time.Second):
				case <-ctx.Done():
					return
				}
				// ctx 是这次连接的上下文，连上之后可能已经被取消，测速自己用新的
				// 背景上下文（12s 上限），失败返回 0 不影响已建立的隧道。
				bps := measureSystemTunnelBps(context.Background(), speedProbeStreams)
				if bps <= 0 {
					return
				}
				o.OnVerified(endpoint, bps)
				o.report(fmt.Sprintf("当前端点真实速度 ≈%d KB/s（已记入优选池，下次直接连最快的）", bps/1024))
			}()
		}
		return s, nil
	}

	// 速度择优的记账：测过的端点里最快的那个（全都不达标时回退到它）。
	speedTries := o.SpeedTries
	if speedTries <= 0 {
		speedTries = 2
	}
	speedTried := 0
	var bestEndpoint string
	var bestBps int64

	for _, port := range o.Ports {
		for _, ip := range cands {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if time.Now().After(deadline) {
				if lastErr != nil {
					return nil, fmt.Errorf("在 %s 内没有找到可用端点（最后一个错误：%v）", o.Budget, lastErr)
				}
				return nil, fmt.Errorf("在 %s 内没有找到可用端点（试了 %d 次）", o.Budget, attempts)
			}
			attempts++
			endpoint := net.JoinHostPort(ip.String(), strconv.Itoa(port))
			if !tn.handshake(ctx, endpoint, o.HandshakeTimeout) {
				continue
			}
			o.report(fmt.Sprintf("%s 握手成功，验证出口…", endpoint))
			start := time.Now()
			body, why, passed := verifyCandidateEgress(ctx, tn, endpoint, o, proven)
			if !passed {
				// 握手成功但过不了数据 —— 这正是「连上了却打不开网页」的那类
				// 半死端点，继续换下一个，绝不报成功。
				lastErr = fmt.Errorf("%s 握手成功但数据面不通（%s）", endpoint, why)
				o.report(fmt.Sprintf("%s 数据面不通（%s），换下一个", endpoint, why))
				continue
			}
			// 速度门槛：端点池里既有 17 MB/s 的好端点，也有 0.7 MB/s 的坏端点
			// （同一条网络，见 measureUnderlayBps 的注释）。只取「第一个能过验证
			// 的」等于抽奖 —— 赛风/OpenVPN 的上游速度全看运气。
			//
			// 只在 netstack 模式下自己测；fd 模式（系统 VPN）的隧道没有进程内
			// stack，量不出来 —— 那种情况用预扫描/持久缓存里的实测值（KnownBps），
			// 两者都没有就放行，不能把 0 当成「太慢」。
			var verifiedBps int64
			bps := int64(0)
			haveBps := false
			if o.MinSpeedBps > 0 && speedTried < speedTries {
				if tn.stack() != nil {
					bps, haveBps = measureUnderlayBps(ctx, tn, 4, 6*time.Second), true
				} else if kb, ok := o.KnownBps[endpoint]; ok {
					bps, haveBps = kb, true
				}
			}
			if haveBps {
				speedTried++
				verifiedBps = bps
				// **低于地板时要复测一次再判**（0.2.96）。
				//
				// 探针方差极大，真机日志（2026-12-01 003553）里同一端点
				// 8.35.211.218:2408 前后两次实测 54446 KB/s 与 1230 KB/s，
				// 相差 44 倍；8.6.112.92 更是三次三个结论（2890 / 数据面不通 /
				// 560）。只测一次就判死，等于把好端点按运气扔掉，然后继续往后扫
				// —— 这正是用户说的「连接用时长」和「有些能用的被判超时」。
				//
				// 复测取两次里**大的**：我们要判断的是「它能不能跑起来」，
				// 而不是「它的平均表现」。一次跑到地板以上就说明链路支持这个速度。
				// fd 模式复测不了（预扫描已经比过一批），只有进程内 stack 才复测。
				if bps > 0 && bps < o.MinSpeedBps && tn.stack() != nil {
					if bps2 := measureUnderlayBps(ctx, tn, 4, 6*time.Second); bps2 > bps {
						o.report(fmt.Sprintf("%s 复测 ≈%d KB/s（首次 ≈%d KB/s）",
							endpoint, bps2/1024, bps/1024))
						bps = bps2
						verifiedBps = bps2
					}
				}
				// bps == 0 = 测不出来（测速端点不可达等），不是「太慢」：
				// 没有证据就不能否决一个已经通过出口验证的端点。
				if bps > 0 && bps < o.MinSpeedBps && endpoint != pick.Endpoint {
					if bps > bestBps {
						bestBps, bestEndpoint = bps, endpoint
					}
					o.report(fmt.Sprintf("%s 上游实测 ≈%d KB/s（低于 %d KB/s 地板），换下一个端点…",
						endpoint, bps/1024, o.MinSpeedBps/1024))
					// **没达到地板也要记账**：它已经过出口验证、是真能用的端点。
					// 只记「达标」的话，下一轮还会从池子里重新抽一遍，把这个
					// 已经证明可用的端点再找一次（真机日志里 13 次连接扫了 13 遍）。
					if o.OnVerified != nil {
						o.OnVerified(endpoint, bps)
					}
					continue
				}
				if bps > 0 && bps < o.MinSpeedBps {
					// 预扫描已经比过 SpeedTries 个端点，它就是最快的那个：
					// 再往后扫只会更慢（fd 模式每比一个 ~4s），直接用它。
					o.report(fmt.Sprintf("%s 上游实测 ≈%d KB/s（低于 %d KB/s 地板，但已是本轮最快），用它",
						endpoint, bps/1024, o.MinSpeedBps/1024))
				} else if bps > 0 {
					o.report(fmt.Sprintf("%s 上游实测 ≈%d KB/s，达标", endpoint, bps/1024))
				} else {
					o.report(fmt.Sprintf("%s 上游吞吐测不出来，按可用处理", endpoint))
				}
			}
			if o.OnVerified != nil {
				o.OnVerified(endpoint, verifiedBps)
			}
			s, aerr := accept(endpoint, body, why, start)
			if aerr != nil {
				return nil, aerr
			}
			ok = true
			return s, nil
		}
	}

	// 所有测过的端点都没达到速度地板：回到最快的那个再握一次手。
	// 不这么做的话，一次「全是慢端点」的扫描会把整次连接变成失败，
	// 而慢总比连不上强。
	if bestEndpoint != "" && ctx.Err() == nil {
		o.report(fmt.Sprintf("没有端点达到 %d KB/s 地板，改用最快的 %s（≈%d KB/s）",
			o.MinSpeedBps/1024, bestEndpoint, bestBps/1024))
		if tn.handshake(ctx, bestEndpoint, o.HandshakeTimeout) {
			start := time.Now()
			body, why, passed := egressProbeReasonStrict(ctx, tn, o.VerifyTimeout, o.RequireEgress)
			if passed {
				if o.OnVerified != nil {
					o.OnVerified(bestEndpoint, bestBps)
				}
				s, aerr := accept(bestEndpoint, body, why, start)
				if aerr != nil {
					return nil, aerr
				}
				ok = true
				return s, nil
			}
			o.report(fmt.Sprintf("%s 复测没通过（%s）", bestEndpoint, why))
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("没有可用端点（%d 次尝试，最后一个错误：%v）", attempts, lastErr)
	}
	return nil, fmt.Errorf("没有可用端点：%d 次尝试都没握手成功", attempts)
}

// candidates 组装要试的端点 IP。钉了 Endpoint 就只试它。
func candidates(o Options) ([]netip.Addr, error) {
	if o.Endpoint != "" {
		host, _, err := net.SplitHostPort(o.Endpoint)
		if err != nil {
			host = o.Endpoint
		}
		a, perr := netip.ParseAddr(host)
		if perr != nil {
			return nil, fmt.Errorf("endpoint %q 不是合法的 IP 或 ip:port", o.Endpoint)
		}
		return []netip.Addr{a.Unmap()}, nil
	}
	ips := expandPools(o.Sample)
	if len(ips) == 0 {
		return nil, fmt.Errorf("端点池为空")
	}
	// 把「历史验证过能用」的端点整体排到池子前面（PreferList），再把「上一次
	// 成功的那个」提到最前（Prefer）。两者都只是重排，不减少候选：
	// 缓存也可能集体失效（换了网络、Cloudflare 调整），后面的池子照试。
	if len(o.PreferList) > 0 {
		head := make([]netip.Addr, 0, len(o.PreferList))
		seen := make(map[netip.Addr]bool, len(o.PreferList))
		for _, s := range o.PreferList {
			if a, ok := parseEndpointIP(s); ok {
				a = a.Unmap()
				if !seen[a] {
					seen[a] = true
					head = append(head, a)
				}
			}
		}
		if len(head) > 0 {
			tail := make([]netip.Addr, 0, len(ips))
			for _, ip := range ips {
				if !seen[ip] {
					tail = append(tail, ip)
				}
			}
			ips = append(head, tail...)
			o.report(fmt.Sprintf("端点复用缓存：%d 个历史可用端点排到最前", len(head)))
		}
	}
	if a, ok := parseEndpointIP(o.Prefer); ok {
		out := make([]netip.Addr, 0, len(ips)+1)
		out = append(out, a)
		for _, ip := range ips {
			if ip != a {
				out = append(out, ip)
			}
		}
		ips = out
	}
	// 重试时排除刚死掉的端点。池子里只剩它一个时（钉死端点）就老实报空，
	// 不要退回「再试同一个」——那正是要避免的等待。
	skipSet := make(map[netip.Addr]bool, 1+len(o.SkipList))
	var singleSkip netip.Addr
	if skip, ok := parseEndpointIP(o.Skip); ok {
		skipSet[skip] = true
		singleSkip = skip
	}
	for _, s := range o.SkipList {
		if skip, ok := parseEndpointIP(s); ok {
			skipSet[skip] = true
		}
	}
	if len(skipSet) > 0 {
		kept := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if !skipSet[ip] {
				kept = append(kept, ip)
			}
		}
		if len(kept) == 0 {
			if singleSkip.IsValid() && len(skipSet) == 1 {
				return nil, fmt.Errorf("候选端点已全部排除（刚失败的是 %s）", singleSkip)
			}
			return nil, errors.New("候选端点已全部排除")
		}
		ips = kept
	}
	return ips, nil
}

// parseEndpointIP 从 "ip:port"（或裸 ip）里取出地址。
var (
	egressProbeStrictFn = egressProbeReasonStrict
	stackDialedAliveFn  = stackDialedAlive
)

// verifyCandidateEgress evaluates egress readiness for a dialed candidate tunnel.
// When o.RequireEgress is true, cached "proven" status must never override a failed
// HTTPS probe — otherwise a cached dead endpoint bypasses scanning and stalls real requests.
func verifyCandidateEgress(ctx context.Context, tn tunnel, endpoint string, o Options, proven map[string]bool) (string, string, bool) {
	body, why, passed := egressProbeStrictFn(ctx, tn, o.VerifyTimeout, o.RequireEgress)
	if !passed && !o.RequireEgress && proven[endpoint] && stackDialedAliveFn(tn) {
		o.report(fmt.Sprintf("%s 本次严格验证没跑完（%s），但它在验证缓存里、且 TCP 已双向通，"+
			"按可用处理（出口信息交给后面的真实请求）", endpoint, why))
		why = "冷启动较慢，本次没取到出口信息"
		passed = true
	}
	return body, why, passed
}

func parseEndpointIP(endpoint string) (netip.Addr, bool) {
	if endpoint == "" {
		return netip.Addr{}, false
	}
	host := endpoint
	if h, _, err := net.SplitHostPort(endpoint); err == nil {
		host = h
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// preferPortFirst 把上次成功端点用的端口挪到端口列表最前面：端口在外层循环，
// 先试它省一整轮候选，其余端口顺序不变。
func preferPortFirst(ports []int, endpoint string) []int {
	if endpoint == "" {
		return ports
	}
	_, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		return ports
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return ports
	}
	out := make([]int, 0, len(ports)+1)
	out = append(out, p)
	for _, x := range ports {
		if x != p {
			out = append(out, x)
		}
	}
	return out
}

// applyMeta 从隧道内拿到的 /meta 里读出真实出口。
func (s *Session) applyMeta(body string) {
	var m struct {
		ClientIP string `json:"clientIp"`
		Country  string `json:"country"`
		Colo     struct {
			IATA string `json:"iata"`
			CCA2 string `json:"cca2"`
		} `json:"colo"`
	}
	if err := json.Unmarshal([]byte(body), &m); err == nil {
		s.ExitIP = m.ClientIP
		s.Country = m.Country
		s.Colo = m.Colo.IATA
		if s.Country == "" {
			s.Country = m.Colo.CCA2
		}
	}
	if s.Country == "" {
		// /meta 的 JSON 形状变过，用 trace 形式的解析兜一次。
		if loc := parseMeta(body).loc; loc != "" {
			s.Country = loc
		}
	}
	// 第二个来源是 /cdn-cgi/trace 的纯文本。它只在 /meta 被拒时才用得上，
	// 但被拒恰恰是某些 CN 出口的常态 —— 那时候界面不该空着。
	if s.ExitIP == "" {
		s.ExitIP = traceValue(body, "ip")
	}
	if s.Country == "" {
		s.Country = traceValue(body, "loc")
	}
}

// startSocks 在本地开一个 SOCKS5，把流量导进这条会话的出口。
//
// 两种模式都要开：
//   - 仅代理（netstack）：这是用户唯一的入口；
//   - 系统 VPN（fd）：这是「本地代理 / 局域网共享」的入口 —— 以前这里有一句
//     `tn.stack() != nil`，而 fd 模式的隧道根本没有 netstack，于是设置了也永远
//     不起监听（真机现象：界面写「本地代理已开启」，电脑连 1080 却连不上）。
//
// 返回 false 表示监听没起来（端口被占、地址不可用）。调用方按 SocksRequired
// 决定是「只写日志继续」还是「整次拨号失败」。
func (s *Session) startSocks(ctx context.Context, listen string, report func(string), rules *RuleSet) bool {
	return s.startSocksAt(ctx, listen, report, rules, false)
}

// startSocksAt 是 startSocks 的实现，internal 区分「内部上游 SOCKS」与
// 「面向用户的本地代理」（两者可能同时存在，见 Session.userLn）。
func (s *Session) startSocksAt(
	ctx context.Context, listen string, report func(string), rules *RuleSet, internal bool,
) bool {
	path := s.socksPath()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		report(fmt.Sprintf("本地 SOCKS 监听失败（%s：%v），隧道仍然可用", listen, err))
		return false
	}
	if internal {
		s.ln = ln
	} else {
		s.userLn = ln
	}
	scope := "仅本机"
	if host, _, herr := net.SplitHostPort(ln.Addr().String()); herr == nil && host != "" {
		if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
			scope = "局域网可访问"
		}
	}
	report(fmt.Sprintf("本地 SOCKS5 已监听 %s（%s）", ln.Addr().String(), scope))
	if rules.RuleCount() > 0 || rules.Policy() != PolicyGlobal {
		report(fmt.Sprintf("分流：策略=%s，自定义规则 %d 条", rules.Policy(), rules.RuleCount()))
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSOCKS(ctx, conn, path, rules)
		}
	}()
	return true
}

// StartInternalSocks 在这条会话上起一个**内部** SOCKS5（只绑回环）。
//
// 订阅出口用它当 mihomo 的 dialer-proxy：订阅节点的出站连接先到这个 SOCKS，
// 再由本引擎的 netstack 送进 WARP —— 这就是「WARP 前置 → 订阅节点」。
// 与 Psiphon 上游那条监听同性质（内部，不暴露给界面）。
func (s *Session) StartInternalSocks(ctx context.Context) (string, error) {
	if s == nil || s.tn == nil || s.tn.stack() == nil {
		return "", errors.New("这条会话没有 netstack，不能作为订阅出口的上游")
	}
	// 先宿主解析节点域名（见 socksPath.hostResolveFirst 的说明）。
	s.hostResolveFirst = true
	if !s.startSocksAt(ctx, "127.0.0.1:0", func(string) {}, nil, true) {
		s.hostResolveFirst = false
		return "", errors.New("本地 SOCKS5 监听失败（端口不可用）")
	}
	if s.ln == nil {
		return "", errors.New("本地 SOCKS5 未就绪")
	}
	return s.ln.Addr().String(), nil
}

// HTTPGet 经这条会话的 netstack 拉一个 URL。
//
// 订阅（GitHub raw）在国内经常直连不通，必须借 WARP 这条隧道去拉；
// 不能复用 ipStack.client —— 那个 Transport 会把地址改写成出口验证端点。
func (s *Session) HTTPGet(ctx context.Context, url string, max int64) ([]byte, error) {
	if s == nil || s.tn == nil {
		return nil, errors.New("会话未就绪")
	}
	st := s.tn.stack()
	if st == nil || st.tnet == nil {
		return nil, errors.New("这条会话没有 netstack")
	}
	if max <= 0 {
		max = 8 << 20
	}
	// 域名先在**宿主**解析，再让隧道拨 IP。
	//
	// 为什么不能只靠隧道 DNS（真机 2026-11-13 21:14）：
	//   `拉取订阅失败: dial: lookup github.com. on 1.1.1.1: no such host`
	// 隧道里的 1.1.1.1 一旦超时/被污染，整次刷新就废了；而宿主解析至少能拿到
	// 一个 IP（被墙的是 TCP，不是 DNS），拿到 IP 后再走 WARP 出去就能通。
	// 解析失败就回退原样（交给隧道 DNS），不改变原有行为。
	if u, uerr := urlpkg.Parse(url); uerr == nil {
		host := u.Hostname()
		port := u.Port()
		if port == "" {
			port = "443"
		}
		if ips, lerr := net.DefaultResolver.LookupHost(ctx, host); lerr == nil && len(ips) > 0 {
			fixed := net.JoinHostPort(ips[0], port)
			tr := &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
					return st.tnet.DialContext(dctx, network, fixed)
				},
			}
			return doGet(tr, ctx, url, max)
		}
	}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext:       st.tnet.DialContext,
	}
	return doGet(tr, ctx, url, max)
}

// doGet 用给定 Transport 拉一次 URL（订阅 / 出口验证共用）。
func doGet(tr *http.Transport, ctx context.Context, url string, max int64) ([]byte, error) {
	defer tr.CloseIdleConnections()
	cli := &http.Client{Transport: tr, Timeout: 40 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "xehn-sub/1")
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("订阅返回 HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

// socksPath 选出这条会话的本地 SOCKS 拨号路径（见 socks.go 的 socksPath）。
func (s *Session) socksPath() socksPath {
	// Psiphon 会话：最终出口是 psiphon 自己，必须经它的本地 SOCKS 链式出去。
	// 这条路径在两种模式下都成立，而且不用管 tun 到底在不在。
	if s.psiphon != nil {
		if addr := s.psiphon.SocksAddr(); addr != "" {
			if d, ok := socks5DialFunc(addr); ok {
				return socksPath{dial: d}
			}
		}
	}
	if s.tn != nil {
		// OpenVPN 节点出口：数据面是「系统 tun fd + 包泵」，`tn` 只是它的上游
		// WARP（有 netstack）。这里必须用宿主 dial —— 它会被系统路由进 tun，
		// 也就是真的走这条节点；用 tn 的 netstack 就绕开了节点，出口地区全错。
		if s.ovpn == nil {
			if st := s.tn.stack(); st != nil {
				return socksPath{
					dial:     st.tnet.DialContext,
					dialUDP:  st.tnet.DialUDPContext,
					inTunnel: true,
					tnet:     st.tnet,
					hostResolveFirst: s.hostResolveFirst,
				}
			}
		}
	}
	// fd 模式：普通 dial 会被系统路由进 tun（引擎自己不是 VPN 例外）。
	// 这里**不要** protect 这些 socket —— protect 之后流量会绕开隧道走物理网卡，
	// 那等于用户以为在用代理、实际是直连。
	d := &net.Dialer{Timeout: socksDialTimeout}
	return socksPath{dial: d.DialContext}
}

// SocksAddr 返回本地 SOCKS 监听地址（没开则为空）。
//
// 优先级：面向用户的监听（可能是 0.0.0.0，局域网可连）→ Psiphon 自己的 SOCKS
// （只绑 127.0.0.1）→ 内部上游监听。界面要显示的是「别人到底能不能连上」的那个。
func (s *Session) SocksAddr() string {
	if s.userLn != nil {
		return s.userLn.Addr().String()
	}
	if s.psiphon != nil {
		return s.psiphon.SocksAddr()
	}
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return ""
}

// InternalSocksAddr 返回**内部** SOCKS 监听的真实地址（没开则为空）。
//
// 与 SocksAddr 的区别：SocksAddr 优先返回面向用户的那个（可能是 0.0.0.0），
// 而这里只认内部监听 —— WARP + OpenVPN 原生出站要靠它把 mihomo 的
// warp-bridge 指向「前置桥」。传 "127.0.0.1:0" 时真实端口只有这里能拿到。
func (s *Session) InternalSocksAddr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// ListenUserSocks 在 addr 上开一个面向用户的 SOCKS5（本地代理 / 局域网共享）。
//
// 老路径（自研包泵）是把这个地址直接传给 Dial 的 SocksListen，原生路径下
// 那个参数被内部前置桥占用了，所以必须单独开一个 —— 否则 WARP + OpenVPN
// 走原生之后「本地代理 / 局域网共享」这个开关就静默失效了。
//
// 失败不致命（返回 false 并写日志）：出口本身已经可用，不能因为一个可选功能
// 起不来就把整次连接判失败。
func (s *Session) ListenUserSocks(ctx context.Context, addr string, report func(string)) bool {
	if s == nil || addr == "" {
		return false
	}
	if s.userLn != nil {
		return true
	}
	// **必须用 startSocksAt(internal=false)**：它把监听记进 userLn，
	// 而 SocksAddr()（界面显示、局域网共享判断都读它）优先取 userLn。
	// 直接调 StartInternalSocks 会记进 ln，把前置桥的地址顶掉。
	if !s.startSocksAt(ctx, addr, report, nil, false) {
		return false
	}
	if report != nil {
		report(fmt.Sprintf("本地 SOCKS5 已监听 %s（经 WARP + 出口）", s.userLn.Addr().String()))
	}
	return true
}

// NewHandoffSession 创建一条交接给外部内核（如 mihomo WARPBase）后的轻量级会话句柄。
// 它不再持有底层 wireguard netstack（tn=nil），因此不会占用同私钥的第二条会话，
// 同时保留 Endpoint 记录以及经系统 tun 的用户 SOCKS5 共享入口能力。
func NewHandoffSession(proto, endpoint string) *Session {
	return &Session{
		UnderlayProto: proto,
		Endpoint:      endpoint,
	}
}

// Close 拆掉隧道与本地监听。
// PsiphonSocks 返回 Psiphon 自己的本地 SOCKS 地址（没有则空串）。
//
// 「出口地区」里的测速要用它：RegionsOnly 模式不建 tun，但 Psiphon 的 SOCKS 已经
// 可用，经它发请求就等价于「这个地区真实落地时的速度」。
func (s *Session) PsiphonSocks() string {
	if s == nil || s.psiphon == nil {
		return ""
	}
	return s.psiphon.SocksAddr()
}

func (s *Session) Close() {
	if s == nil {
		return
	}
	if s.userLn != nil {
		_ = s.userLn.Close()
		s.userLn = nil
	}
	if s.ln != nil {
		_ = s.ln.Close()
		s.ln = nil
	}
	// Psiphon 必须先停：它的 packet tunnel 还握着 tun fd，晚于上游停会让它在
	// 一个已经关掉的上游 SOCKS 上做重连/心跳。
	if s.psiphon != nil {
		s.psiphon.stop()
		s.psiphon = nil
	}
	// OpenVPN：泵只借用 tun fd，Close 不会关它。
	if s.ovpn != nil {
		s.ovpn.close()
		s.ovpn = nil
	}
	// 系统 tun fd **不在这里关**：它归 Kotlin 的 ParcelFileDescriptor 所有，
	// 由 WarpVpnService.closeTun() 统一关闭（见 tunfd_owner.go 的 fdsan 记录）。
	// 引擎这边关一次、Java 那边再关一次正是闪退的根源。
	s.tunFD = 0
	if s.tn != nil {
		s.tn.Close()
		s.tn = nil
	}
	if s.outer != nil {
		s.outer.tunnel.Close()
		s.outer = nil
	}
	// 全局状态也要收干净：newWGTunnel 靠 outer 非 nil 判断「这是内层隧道」，
	// 留着它会让下一次普通会话误用嵌套 bind。
	outer = nil
	outerAcct = nil
}

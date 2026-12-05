package warp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Psiphon-Labs/psiphon-tunnel-core/MobileLibrary/psi"
	"golang.org/x/net/proxy"
)

// Psiphon 出口（协议层的「叠加」开关，不是一条独立传输）。
//
// 桌面版是起一个 psiphon.exe 子进程 + 本地 SOCKS 端口驱动；APK 里没有可执行
// 文件，所以这里改成**进程内**跑官方的 psiphon-tunnel-core（用户已确认接受
// GPL-3.0）。数据面用的是 tunnel-core 自带的 packet tunnel：
//
//	系统 tun fd ──▶ Psiphon packet tunnel ──▶ Psiphon 服务器 ──▶ 互联网
//	                       ▲
//	                     上游 = 基础协议隧道暴露的本地 SOCKS（默认 WARP）
//
// 也就是说，tun fd 归 Psiphon 所有，基础 WARP 隧道退到 netstack 模式只当上游
// 载体 —— 这正是桌面版「mihomo 做数据面 + Psiphon 做出口」的等价形态，出口
// 国家/城市也就真的是 Psiphon 的出口，而不是 WARP 端点的。
//
// 为什么要有上游：在受限网络里 Psiphon 直连它的服务器同样会被拦，桌面版一直
// 是「WARP 打底、Psiphon 做出口」。UpstreamProxyURL 指向基础隧道的本地 SOCKS，
// Psiphon 自己的 socket 被 BindingToDevice 排除出系统 VPN 后连到 127.0.0.1，
// 环回不进 tun，所以不会绕回自己。

// psiphonUnderlayListen 是基础协议隧道为 Psiphon 暴露的本地 SOCKS 地址。
//
// 端口必须写 0，让内核分配一个空闲端口。以前钉死 1081，结果是一整类「赛风
// 连不上」的现场：上一次会话的监听还没收干净（或者别的进程正好占着 1081）时，
// bind 失败只写一行日志就继续，于是 Psiphon 的 UpstreamProxyURL 指向一个
// 没有监听（或指向别人的监听）的端口，tunnel-core 就一遍遍地拨它、一遍遍地
// 失败 —— 日志里只有一堆 meek/TLS 错误，看不出根因是本地端口。
// 每次拨号都开新的临时端口，这类冲突就彻底消失了。
//
// 不用 1080：那是（netstack 模式下）给用户自测用的常规入口，两个监听撞一起
// 会让「谁是谁」彻底说不清。
const psiphonUnderlayListen = "127.0.0.1:0"

// psiphonNetworkID 是给 tunnel-core 的「当前网络标识」。官方接口要求必须始终
// 返回一个值（取不到就 "UNKNOWN"），因为用它的逻辑（含 tactics）无论如何都要
// 继续走下去。
const psiphonNetworkID = "UNKNOWN"

// noticeTypeLimit 是每种 notice 最多写几行日志，避免诊断行刷屏卡顿 UI。
const noticeTypeLimit = 3

// psiphonReadyTimeout 是「下完 tun fd 到第一条隧道可用」的上限。
const psiphonReadyTimeout = 180 * time.Second

// 上游看门狗（见 DialPsiphon）：8s × 3 的取舍既能发现真断线，又不会在
// Psiphon 启动初期拉服务器列表（约 8–12s）的拥塞窗口里误杀正常上游。
const (
	psiphonUnderlayProbeGap  = 8 * time.Second
	psiphonUnderlayFailLimit = 3
)

// 叠加失败后的重试。
//
// 0.2.20 收紧到「2 次 / 90s」是为了缩短连接时间，但 0.2.62 的真机日志暴露了它的
// 副作用：第一次尝试里 Psiphon 要先下载远程服务器列表（约 9s）再逐协议试拨，
// 上游建链又吃掉几十秒，第二轮的 readyTimeout 只剩 4.4s —— 日志就是
// `Psiphon 在 4.448861334s 内没有建立隧道`；紧接着同一进程里用已缓存的列表
// 10 秒内就连上了。这不是「连不上」，是「预算不够」。
//
// 150s：够两轮 60s 上游 + 每轮 25s 建隧道，仍小于客户端 180s 的连接等待上限。
const (
	psiphonMaxAttempts = 2
	psiphonTotalBudget = 150 * time.Second
)

// errUnderlayUnstable 标记「上游数据面不稳/被掐断」这一类失败：它值得换端点重试。
// 配置缺失、地区不提供、Psiphon 服务器一个都连不上 —— 这些换端点没用，直接报。
var errUnderlayUnstable = errors.New("上游数据面不稳")

// underlayHint 给「上游失败」补一句可操作的建议。
//
// WireGuard 在受限网络里最容易被识别/掐断（这也正是 AmneziaWG 存在的理由：
// 多几个混淆参数）。踩过的现场就是 wg 通不了、换成 awg 一次过。
func underlayHint(proto string) string {
	if proto == protoWG {
		return "；WireGuard 在这里最容易被识别，建议把协议换成 AmneziaWG 再试"
	}
	return ""
}

// PsiphonOptions 是一次「基础隧道 + Psiphon 出口」会话的参数。
type PsiphonOptions struct {
	// ClientConfigJSON 是官方 client.config 的内容（SponsorId / 服务器列表 URL /
	// 签名公钥都在里面）。缺它就没有服务器可拨，必须由调用方提供。
	ClientConfigJSON string
	// DNS 是给 tunnel-core 用的 DNS 服务器（逗号分隔）。空则让它用系统解析器。
	DNS string
	// EgressRegion 是期望的落地地区（ISO-3166-1 alpha-2，大写）。空串 = 自动，
	// 由 Psiphon 自己挑。只在「它本次确实提供该地区」时才下发（见 RegionOffered）。
	EgressRegion string
	// DataDir 是 tunnel-core 的 DataRootDirectory：datastore、服务器列表缓存都在
	// 这里。必须可写，否则 Commit 直接失败。
	DataDir string
	// TunFD 是 VpnService 建好的 tun 设备 fd，交给 Psiphon 的 packet tunnel。
	// 0 表示"上游建好后再向 Android 要"（见 psiphonTunProvider）。
	TunFD int
	// RegionsOnly 只启动隧道、不接管流量、不做出口测速，拿到可用地区列表就返回。
	// 用于「出口地区」里的「更新国家列表」：不需要 tun fd，也不需要真的上网。
	RegionsOnly bool
	// SocksListen 是**面向用户**的本地 SOCKS5 监听地址（本地代理 / 局域网共享）。
	// 空 = 不开。Psiphon 自己的 SOCKS 只绑 127.0.0.1，局域网连不上，所以必须
	// 由我们另开一个并链式转发（见 dialPsiphonOnce 的结尾）。
	SocksListen string

	// UnderlaySocks 非空 = **不用 WARP 上游**，直接用这个本地 SOCKS5 当载体
	// （订阅模式的 mihomo mixed-port）。与电脑版「订阅节点作前置、出口挂在
	// 节点之上」完全等价：Psiphon 的所有流量先进 mihomo、再经订阅节点出去。
	UnderlaySocks string

	// SuppressTactics 关掉 Psiphon 的 tactics 协商。
	//
	// 只在**订阅节点做前置**时置 true，理由见 buildPsiphonConfigWithMode。
	// WARP 前置时保持 false：那条路上 tactics 是能正常用的，关掉反而丢参数。
	SuppressTactics bool

	// SocksOnly = true 时不接管系统 tun fd（PacketTunnelTunFileDescriptor=0），
	// 只在 LocalSocksProxyPort 暴露多隧道并发 SOCKS5 代理池给上层内核使用
	// （仅用于订阅模式 + 赛风，WARP 模式仍走 packet tunnel 保持不变）。
	SocksOnly        bool
	SocksPort        int
	TunnelPoolSize   int
	SSHChannelWindow int

	// ---- 上游（基础协议隧道）----
	UnderlayProto    string // wg | awg | masque | masque-h2 | wwarp，默认 awg
	UnderlayEndpoint string // 可选：钉死 ip:port
	// UnderlayPrefer 是上游上一次成功的端点，会被排到候选最前（见 Options.Prefer）。
	UnderlayPrefer string
	// UnderlayPreferList / UnderlayOnVerified 见 Options.PreferList 与 OnVerified：
	// 把「实测能过数据」的端点整批复用，避免每次连接都把 29 个端点重扫一遍。
	UnderlayPreferList []string
	UnderlayOnVerified func(endpoint string, bps int64)
	IPv6               bool
	HandshakeTimeout   time.Duration
	VerifyTimeout      time.Duration
	Budget             time.Duration
	Report             func(string)
}

func (o *PsiphonOptions) report(msg string) {
	if o.Report != nil {
		o.Report(msg)
	}
}

// psiphonExit 是一次 Psiphon 运行的句柄：SOCKS 端口、就绪信号、以及最近一次
// 出错原因（失败时要能说出「为什么」而不是干等超时）。
type psiphonExit struct {
	socksPort atomic.Int32
	// readyFlag 1 = 「SOCKS 端口在听 + 至少一条隧道」。用原子标志而不是 close(chan)：
	// 数据面失败后我们要把整个 controller 推倒重建（见 startPsiphonWithMode），
	// 而 notice goroutine 与重建是并发的 —— chan 在这里必须能被重置，一旦重置就会
	// 和读到旧 chan 的 goroutine 撞成数据竞态。标志位只增不减、可 Load/Store，
	// 两侧等待本来就是 100~200ms 轮询，不需要即时唤醒。
	readyFlag atomic.Int32
	lastErr   atomic.Pointer[string]
	// reqRegion 是本会话请求的落地地区（"" = 自动）。
	reqRegion string
	// regionErr 非空表示「选中的地区本次它根本不去」：waitReady 立刻失败，
	// 不必干等 psiphonReadyTimeout（默认 180s）。
	regionErr atomic.Pointer[string]

	// 每种 notice 已经写过多少行（限流用）。
	noticeMu   sync.Mutex
	noticeSeen map[string]int

	// ---- 数据面（packet tunnel 通道）----
	//
	// 2026-11-28 真机「显示已连接、上下行 0、所有网站打不开」的根因就在这里。
	//
	// tunnel-core 的数据面不是 SSH 隧道本身，而是隧道之上**另开的一条** SSH 通道
	// （channel type `tun@psiphon.ca`），系统 tun 的每个包都从这条通道走：
	//
	//	controller.packetTunnelTransport.UseTunnel(tunnel)
	//	  → tunnel.DialPacketTunnelChannel()      // packetTunnelTransport.go:229
	//	  → 失败只打一句 NoticeWarning 然后 return // 源码里写着 "TODO: retry?"
	//
	// 也就是说：SSH 隧道建好了、SOCKS 端口也在听、**SOCKS 上的出口验证还能过**
	// （那是 `direct-tcpip` 通道，和 tun 通道完全独立），但 tun 这条通道一次没
	// 建起来之后，getChannel() 就永久阻塞，系统 tun 上的包全部被静默丢弃。
	// 用户看到的就是「已连接、上下行 0、国内外全打不开」。
	//
	// 所以「隧道就绪」不等于「能用」：必须在 tun fd 模式（packet tunnel）下再等
	// 一次这条通道的建立回执，等不到就当成失败去换前置重试，而不是假装连上了。
	//
	// 成功回执来自 NoticeInfo("DialPacketTunnelChannel: established channel")；
	// 失败回执来自 NoticeWarning("dial packet tunnel channel failed: ...")。
	packetTunnel  bool
	dataPlaneFlag atomic.Int32
	dataPlaneErr  atomic.Pointer[string]
	// tunIface 是 packet tunnel 独占的那张网卡的缓存名（见 tunIfaceForCounters）。
	// 用 atomic.Pointer 而不是 string：Counters 在采样协程上每 2 秒调一次，
	// 而这里可能同时被连接协程写入，普通字段就是数据竞争。
	tunIface atomic.Pointer[string]

	// ---- 实时字节（来自 BytesTransferred notice，0.2.95）----
	//
	// 这是**唯一可靠的实时读数**。网卡统计那条路在真机上读不到（VPN 接口的
	// statistics 常被 SELinux 挡住），而 TotalBytesTransferred 只在会话结束时发。
	//
	// 存的都是**累计值**：notice 上报的是每个 ticker 周期的增量
	// （tunnel.go 里 recentBytesSent.Swap(0)），这里累加，口径与
	// Session.Counters 一致（tx=上传, rx=下载），换出口/重连也不会回退。
	bytesUp   atomic.Uint64
	bytesDown atomic.Uint64
	// bytesSeen 标记「至少收到过一次字节通知」。
	// 用它区分「真的零流量」和「通知还没到」：没收到过通知时不能拿 0 去判死，
	// 否则刚连上的头一两秒就会被当成断流。
	bytesSeen atomic.Bool
}

func newPsiphonExit(reqRegion string) *psiphonExit {
	return &psiphonExit{reqRegion: NormalizeRegion(reqRegion)}
}

// tunIfaceForCounters 返回 packet tunnel 正在用的 tun 网卡名（找不到返回空）。
//
// 为什么自己去 sysfs 找，而不是让 Kotlin 把 VpnService 建好的网卡名传进来：
//
//	建 tun 的回调（psiphonTunProvider）跑在 Go 的 goroutine 上，回调里再反向
//	调一次 Kotlin 拿 NetworkInterface 名字，等于多一条跨语言调用链；而 Android
//	上「VPN 的 tun」只可能叫 tun0（极少数 ROM 是 tun1），扫 /sys/class/net 就能
//	定位，且 untrusted_app 对 sysfs_net 有读权限。少一条链路就少一处会静默失败
//	的地方 —— 这个计数器的全部意义就是「别再静默显示 0」。
//
// 结果缓存起来：tun 在整个会话里不会改名，每 2 秒扫一次目录纯属浪费。
// 缓存空值也要记住「这次没找到」—— 但只在**建好之后**才缓存，
// 免得建 tun 之前的一次探测把空结果永久固化了。
func (p *psiphonExit) tunIfaceForCounters() string {
	if v := p.tunIface.Load(); v != nil {
		return *v
	}
	// 建好通道之前不缓存：那时 tun 可能还没建立。
	names := tunIfaceNames()
	if len(names) == 0 {
		if p.dataPlaneNow() {
			empty := ""
			p.tunIface.Store(&empty)
		}
		return ""
	}
	name := names[0]
	p.tunIface.Store(&name)
	return name
}

// dataPlaneNow 返回 packet tunnel 通道是否已经建好。
func (p *psiphonExit) dataPlaneNow() bool { return p.dataPlaneFlag.Load() == 1 }

// liveBytes 返回 Psiphon 自己上报的累计收发字节（tx=上传, rx=下载）。
//
// ok=false 表示「还没收到过任何字节通知」—— 此时调用方必须退回网卡统计，
// 而不是把 0 当成真实读数：刚连上的头一两秒本来就没有通知，
// 拿 0 去判「30 秒零流量」会把健康会话直接杀掉（0.2.94 之前的自动重连就是这么来的）。
//
// 为什么不用 TotalBytesTransferred：它只在会话结束时发一条（tunnel.go 的
// Stop 里 checkpoint），做不了实时速率。BytesTransferred 才是每秒一条的增量。
func (p *psiphonExit) liveBytes() (tx, rx uint64, ok bool) {
	if !p.bytesSeen.Load() {
		return 0, 0, false
	}
	return p.bytesUp.Load(), p.bytesDown.Load(), true
}

// resetDataPlane 在重建 controller 之前把「就绪 / 数据面」判据清回初始态。
//
// 不清的话上一轮残留的判据会让新一轮一上来就被当成「已就绪」或「已失败」——
// 标志位全部归零，等新 controller 自己重新上报。
func (p *psiphonExit) resetDataPlane() {
	p.readyFlag.Store(0)
	p.dataPlaneFlag.Store(0)
	p.dataPlaneErr.Store(nil)
	p.regionErr.Store(nil)
	p.socksPort.Store(0)
}

// dataPlaneError 返回建通道失败的原因（还没有则为空）。
func (p *psiphonExit) dataPlaneError() string {
	if e := p.dataPlaneErr.Load(); e != nil {
		return *e
	}
	return ""
}

// waitDataPlane 在连接阶段给 packet tunnel 通道一个短暂的「不健康就早点失败」窗口。
//
// 只在 packetTunnel 为 true（把系统 tun fd 交给了 Psiphon）时有意义：那条路上
// 通道不通 = 用户完全上不了网，即使隧道和 SOCKS 都「看起来正常」。
//
// **判定口径（2026-11-28 真机日志推翻了我最初的写法）**：
//
//	DialPacketTunnelChannel 是**懒触发**的 —— 它是数据面在有包要发时才去拨的
//	一条 SSH 通道，不是连接过程的一部分。真机日志里：
//	  · 两次真正能上网的会话（订阅+赛风 SG、WARP+赛风 GB）**全程没有**任何
//	    `DialPacketTunnelChannel` notice —— 用户开网页时通道建成功了，但那条
//	    NoticeInfo 没被转发出来（notice 有类型限流，且它和连接不同步）；
//	  · 唯一那条失败回执出现在 `[session] connecting -> connected` **之后**，
//	    是用户开始上网时才拨的。
//
//	所以「连接阶段必须等到成功回执」是错的：它永远等不到，只会把健康会话
//	判死重试三次。正确口径是**只把关已知的坏**：
//	  · 已经收到失败回执 → 立刻判死（这种情况确实上不了网，换前置有意义）；
//	  · 已经收到成功回执 → 通过；
//	  · 窗口内什么都没收到 → 放行，交给运行期健康守护。
//
// 运行期那一段是有保障的：数据面真不通时，首页采样器会看到「探测失败 + 零流量」，
// 连续 probeFailLimit 次后置 needRecover，由 WarpVpnService 的看门狗断开重连
// （见 engine.go 的 startStats 与 WarpVpnService 的出口看门狗）。
func (p *psiphonExit) waitDataPlane(ctx context.Context, timeout time.Duration) error {
	if !p.packetTunnel {
		return nil
	}
	// timeout <= 0 = 只看此刻状态，不等待（连接阶段的用法，见调用点说明）。
	if timeout <= 0 {
		if p.dataPlaneNow() {
			return nil
		}
		if e := p.dataPlaneError(); e != "" {
			return fmt.Errorf("Psiphon 数据面通道建立失败（系统 tun 上的包会被全部丢弃）: %s", e)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		if p.dataPlaneNow() {
			return nil
		}
		// 失败回执到得比成功早：通道拨号失败的 warning 是同步发出的，直接判死。
		if e := p.dataPlaneError(); e != "" {
			return fmt.Errorf("Psiphon 数据面通道建立失败（系统 tun 上的包会被全部丢弃）: %s", e)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			// 窗口内既没成功也没失败 = 期间没有包触发拨号。这是**正常**的，
			// 不能当失败（见上面的口径说明）。
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// regionErrNow 返回「选中的地区本次不可用」的原因（没有则为空）。
func (p *psiphonExit) regionErrNow() string {
	if e := p.regionErr.Load(); e != nil {
		return *e
	}
	return ""
}

// SocksAddr 是 Psiphon 本地 SOCKS 的地址（就绪前为空）。
func (p *psiphonExit) SocksAddr() string {
	port := p.socksPort.Load()
	if port <= 0 {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
}

// stop 停掉进程内的 controller（幂等：psi.Stop 对未启动的 controller 是 no-op）。
func (p *psiphonExit) stop() { psi.Stop() }

func (p *psiphonExit) readyNow() bool {
	if p.socksPort.Load() <= 0 {
		return false
	}
	return p.readyFlag.Load() == 1
}

func (p *psiphonExit) lastError() string {
	if e := p.lastErr.Load(); e != nil {
		return *e
	}
	return ""
}

// forwardNotice 把一条 notice 写进 App 日志，按类型限流（错误类不限）。
func (p *psiphonExit) forwardNotice(kind, raw string, report func(string)) {
	if report == nil || kind == "" {
		return
	}
	// Error/Warning/InternalError 由 handleNotice 的 switch 分支去噪后统一写一行，
	// 不再同时打两遍（Psiphon[Warning] + Psiphon Warning:）。
	if kind == "Error" || kind == "InternalError" || kind == "Warning" {
		return
	}
	trimmed := trimNotice(raw)
	// Memory metrics / netlinkrib 权限提示对用户无操作价值且刷屏严重。
	if strings.Contains(trimmed, "Memory metrics") || strings.Contains(trimmed, "netlinkrib") {
		return
	}
	// **BytesTransferred 一律不进日志**（0.2.95）：
	// 它是「流量显示」用的功能通知，有流量时每秒一条（tunnel-core 的
	// EmitBytesTransferred 语义），限流上限也没意义 —— 首页的上下行已经从
	// 它取到了数，日志里再写一遍只是把真正有用的行冲走。
	if kind == "BytesTransferred" {
		return
	}
	p.noticeMu.Lock()
	if p.noticeSeen == nil {
		p.noticeSeen = map[string]int{}
	}
	p.noticeSeen[kind]++
	n := p.noticeSeen[kind]
	p.noticeMu.Unlock()

	loud := kind == "Tunnels" || kind == "ListeningSocksProxyPort" || kind == "ConnectedServer" || kind == "ActiveTunnel"
	if !loud && n > noticeTypeLimit {
		return
	}
	report("Psiphon[" + kind + "] " + trimmed)
}

// trimNotice 只取 notice 里的 message / data，并截断：完整的一条诊断 notice 可以
// 带上整组网络参数，直接塞进日志面板会淹掉别的东西。
func trimNotice(raw string) string {
	var n struct {
		Data    json.RawMessage `json:"data"`
		Message string          `json:"message"`
	}
	if json.Unmarshal([]byte(raw), &n) != nil {
		return clipText(raw, 240)
	}
	if n.Message != "" {
		return clipText(n.Message, 240)
	}
	if len(n.Data) > 0 {
		return clipText(string(n.Data), 240)
	}
	return ""
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// handleNotice 解析一条 notice。这里是「就绪」的唯一判据，形状与官方一致：
//
//	{"noticeType":"ListeningSocksProxyPort","data":{"port":N},"timestamp":"..."}
//	{"noticeType":"Tunnels","data":{"count":N},"timestamp":"..."}
//
// 只有 SOCKS 端口**和**至少一条隧道同时到齐才算就绪：只听端口会得到一个
// 「端口开着、每个请求都被丢弃」的假成功，正是出口读数最容易骗人的形态。
func (p *psiphonExit) handleNotice(raw string, report func(string)) {
	var n struct {
		Notice string          `json:"noticeType"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		return
	}
	// 先把 notice 本身写进日志（按类型限流）：Psiphon 的失败原因几乎全部只出现在
	// notice 里 —— 服务器列表抓不到、tactics 失败、每个协议的拨号失败。之前关掉
	// 诊断 notice 又不记录，等于把唯一能定位问题的信息丢了。
	p.forwardNotice(n.Notice, raw, report)

	switch n.Notice {
	case "Info":
		// 数据面通道建成的唯一回执。
		//
		// packetTunnelTransport.go 在 DialPacketTunnelChannel 成功后由
		// DialPacketTunnelChannel 自己发 NoticeInfo("DialPacketTunnelChannel:
		// established channel")；在这之前系统 tun 上的包一条都出不去。
		var d struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(n.Data, &d) == nil &&
			strings.Contains(d.Message, "DialPacketTunnelChannel") {
			p.dataPlaneFlag.Store(1)
			if report != nil {
				report("Psiphon 数据面通道已建立（tun@psiphon.ca），系统 tun 开始转发")
			}
		}
	case "ListeningSocksProxyPort":
		var d struct {
			Port int `json:"port"`
		}
		if json.Unmarshal(n.Data, &d) == nil && d.Port > 0 {
			p.socksPort.Store(int32(d.Port))
			if report != nil {
				report(fmt.Sprintf("Psiphon 本地 SOCKS 已监听 127.0.0.1:%d", d.Port))
			}
		}
	case "Tunnels":
		var d struct {
			Count int `json:"count"`
		}
		if json.Unmarshal(n.Data, &d) == nil && d.Count > 0 {
			p.readyFlag.Store(1)
			if report != nil {
				report(fmt.Sprintf("Psiphon 隧道已建立（%d 条）", d.Count))
			}
		}
	case "BytesTransferred":
		// 实时字节（上面 EmitBytesTransferred 打开后每 1s 一条，仅在有流量时发）。
		//
		// 字段是**本周期增量**，不是累计值 —— tunnel.go:2062 传的是
		// recentBytesSent.Swap(0)/recentBytesReceived.Swap(0) 的结果。
		// 所以这里必须累加，不能直接赋值（直接赋值会让读数在 1s 内归零，
		// 首页速率先冲高再掉回 0，比显示 0 更像故障）。
		var d struct {
			Sent     int64 `json:"sent"`
			Received int64 `json:"received"`
		}
		if json.Unmarshal(n.Data, &d) == nil {
			if d.Sent > 0 {
				p.bytesUp.Add(uint64(d.Sent))
				p.bytesSeen.Store(true)
			}
			if d.Received > 0 {
				p.bytesDown.Add(uint64(d.Received))
				p.bytesSeen.Store(true)
			}
		}
	case "TotalBytesTransferred":
		// 会话结束时的一条累计值，只用来兜底校正：它数的是整条隧道从建立到现在的
		// 总字节，正常情况下早被 BytesTransferred 累加到了同量级。
		// **只在「一次实时通知都没收到」时采用**，否则会把累计值和增量值加起来翻倍。
		var d struct {
			Sent     int64 `json:"sent"`
			Received int64 `json:"received"`
		}
		if json.Unmarshal(n.Data, &d) == nil && !p.bytesSeen.Load() {
			if d.Sent > 0 {
				p.bytesUp.Store(uint64(d.Sent))
			}
			if d.Received > 0 {
				p.bytesDown.Store(uint64(d.Received))
			}
			if d.Sent > 0 || d.Received > 0 {
				p.bytesSeen.Store(true)
			}
		}
	case "ConnectingServer":
		// 这一条带 establishedTunnelsCount，是「已经有隧道在跑」的另一个来源；
		// 版本之间 notice 名字变过，多认一个就少一种「明明通了却报超时」。
		var d struct {
			Count    int    `json:"establishedTunnelsCount"`
			Protocol string `json:"protocol"`
			Region   string `json:"region"`
		}
		if json.Unmarshal(n.Data, &d) == nil && d.Count > 0 {
			p.readyFlag.Store(1)
			if report != nil {
				report(fmt.Sprintf("Psiphon 出口 %s (%s)", d.Region, d.Protocol))
			}
		}
	case "AvailableEgressRegions":
		// 这是「它这次能去哪些国家」的唯一权威来源：登录后约 6s 到达，早于隧道。
		// 记下来给选择器用（并落盘），同时立刻校验用户选的地区 —— 不再等服务端
		// 一个个候选拨完才报超时。
		var d struct {
			Regions []string `json:"regions"`
		}
		if json.Unmarshal(n.Data, &d) == nil && len(d.Regions) > 0 {
			set := normalizeRegions(d.Regions)
			SetPsiphonRegions(set)
			if report != nil {
				report(fmt.Sprintf("Psiphon 可用出口地区 %d 个：%s", len(set), strings.Join(set, " ")))
			}
			if r := p.reqRegion; r != "" && !RegionOffered(set, r) {
				msg := fmt.Sprintf("Psiphon 本次不提供 %s 地区的出口（它现在只会从 %s 落地）；"+
					"请改选列表里的地区，或把出口地区设为「自动」", r, strings.Join(set, " "))
				p.regionErr.Store(&msg)
				if report != nil {
					report(msg)
				}
			}
		}
	case "Error", "InternalError", "Warning":
		var d struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(n.Data, &d)
		msg := d.Message
		if msg == "" {
			msg = string(n.Data)
		}
		s := n.Notice + ": " + msg
		if strings.Contains(s, "netlinkrib: permission denied") {
			return
		}
		// 数据面通道拨号失败：记下原因，让 waitDataPlane 立刻判死。
		//
		// 这一句是 2026-11-28 真机日志里唯一暴露问题的线索：
		//	Psiphon Warning: dial packet tunnel channel failed: ...#678: EOF
		// 它紧跟在 "connecting -> connected" 之后，说明外壳全绿、数据面根本没建。
		// 以前它只是被当成又一条 warning 写进日志，没人据此判定失败。
		if strings.Contains(msg, "dial packet tunnel channel failed") {
			txt := clipText(msg, 200)
			p.dataPlaneErr.Store(&txt)
			if report != nil {
				report("Psiphon 数据面通道建立失败：" + txt)
			}
		}
		p.lastErr.Store(&s)
		if report != nil {
			report("Psiphon " + clipText(s, 220))
		}
	}
}

// waitReady 等到「有隧道 + SOCKS 端口」都就绪，或超时/取消。
func (p *psiphonExit) waitReady(ctx context.Context, timeout time.Duration, report func(string)) error {
	deadline := time.Now().Add(timeout)
	for {
		if p.readyNow() {
			return nil
		}
		// 「选中的地区它不去」是确定性失败：越早说越好，别耗满 180s。
		if e := p.regionErrNow(); e != "" {
			return errors.New(e)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			if e := p.lastError(); e != "" {
				return fmt.Errorf("Psiphon 在 %s 内没有建立隧道（最近错误：%s）", timeout, e)
			}
			return fmt.Errorf("Psiphon 在 %s 内没有建立隧道", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// psiphonProvider 是 tunnel-core 回调宿主的实现（官方 MobileLibrary 里那一套的
// 进程内版本）。BindToDevice 是其中唯一不能省的一个：Psiphon 自己的 socket 若不
// 排除出系统 VPN，它会连到我们自己的 tun 上，形成自噬环，表现为「已连接、什么都
// 打不开」。这里直接复用引擎里已经装好的 VpnService.protect。
type psiphonProvider struct {
	ex     *psiphonExit
	dns    string
	report func(string)
}

func (p *psiphonProvider) Notice(noticeJSON string) { p.ex.handleNotice(noticeJSON, p.report) }

func (p *psiphonProvider) OnAccessToken(string) {}

// 1 = 有网络。宿主侧的联通性判断在安卓上没有额外信息可用，而 tunnel-core 自己
// 会按 notice 重试。
func (p *psiphonProvider) HasNetworkConnectivity() int { return 1 }

func (p *psiphonProvider) BindToDevice(fd int) (string, error) {
	if pr := currentProtector(); pr != nil && pr.Protect(fd) {
		return "", nil
	}
	// 保护失败仍返回 nil：让 tunnel-core 自己按拨号失败去报错，比在这里把
	// 整条链路打断更容易看出「到底哪一步不通」。
	return "", nil
}

func (p *psiphonProvider) IPv6Synthesize(string) string { return "" }

func (p *psiphonProvider) HasIPv6Route() int { return 0 }

// 网络标识（用于 tactics 选择与缓存键）。
//
// 官方接口文档写得很死：**必须始终返回一个值**，取不到就返回 "UNKNOWN" ——
// 因为用它的逻辑（含 tactics）无论如何都要继续。之前这里返回空串，属于违约。
func (p *psiphonProvider) GetNetworkID() string { return psiphonNetworkID }

func (p *psiphonProvider) GetDNSServersAsString() string { return p.dns }

// buildPsiphonConfig 从官方 client.config 出发，只覆盖运行期必须改的字段。
//
// 凭据（SponsorId / PropagationChannelId / 服务器列表 URL 与签名公钥）全部沿用
// 官方文件，一个字都不动 —— 少了它们 Psiphon 会报「零个可用服务器」。
func buildPsiphonConfig(baseJSON string, tunFD int, dataDir, upstream, dns, region string) (string, error) {
	return buildPsiphonConfigWithMode(baseJSON, tunFD, dataDir, upstream, dns, region, false, false)
}

// buildPsiphonConfigTactics 与 buildPsiphonConfig 相同，但可以关掉 tactics 协商。
//
// 地区测延迟走订阅前置时必须关：那条路和正式连接是同一条链路，同样会被
// InitialLimitTunnelProtocols=[INPROXY-WEBRTC-*] 把候选清空。
func buildPsiphonConfigTactics(
	baseJSON string, tunFD int, dataDir, upstream, dns, region string, suppressTactics bool,
) (string, error) {
	return buildPsiphonConfigWithMode(baseJSON, tunFD, dataDir, upstream, dns, region, false, suppressTactics)
}

type psiphonSocksConfig struct {
	enabled    bool
	socksPort  int
	poolSize   int
	chanWindow int
}

func buildPsiphonConfigWithMode(
	baseJSON string, tunFD int, dataDir, upstream, dns, region string,
	preferFastProtocols, suppressTactics bool,
) (string, error) {
	return buildPsiphonConfigWithSocks(baseJSON, tunFD, dataDir, upstream, dns, region,
		preferFastProtocols, suppressTactics, psiphonSocksConfig{})
}

func buildPsiphonConfigWithSocks(
	baseJSON string, tunFD int, dataDir, upstream, dns, region string,
	preferFastProtocols, suppressTactics bool, socks psiphonSocksConfig,
) (string, error) {
	if baseJSON == "" {
		return "", fmt.Errorf("缺少官方 client.config（SponsorId / 服务器列表 URL / 签名公钥都在里面）")
	}
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(baseJSON), &cfg); err != nil {
		return "", fmt.Errorf("解析 client.config: %w", err)
	}

	if socks.enabled {
		// mihomo 接管系统 tun：Psiphon 以本地 SOCKS5 池跑多隧道并发 + 大 SSH 流控窗口。
		delete(cfg, "PacketTunnelTunFileDescriptor")
		pool := socks.poolSize
		if pool <= 0 {
			pool = 3
		}
		cfg["TunnelPoolSize"] = pool
		cfg["LocalSocksProxyPort"] = socks.socksPort
		win := socks.chanWindow
		if win <= 0 {
			win = 128
		}
		cfg["SSHChannelWindowSize"] = win
	} else {
		// 数据面：packet tunnel 直接吃 VpnService 的 tun fd。TunnelPoolSize 必须为 1。
		cfg["PacketTunnelTunFileDescriptor"] = tunFD
		cfg["TunnelPoolSize"] = 1

		// 本地 SOCKS 端口交给系统选，端口从 ListeningSocksProxyPort notice 读回来；
		cfg["LocalSocksProxyPort"] = 0
	}
	// HTTP 代理关掉，没有消费者，少一个监听少一份出错面。
	cfg["LocalHttpProxyPort"] = 0
	cfg["DisableLocalHTTPProxy"] = true

	// 安卓端不下载 Windows .exe 升级包，也不传回遥测，省下死链重试和日志噪音。
	cfg["EnableUpgradeDownload"] = false
	cfg["EnableFeedbackUpload"] = false

	// 让 CDN 镜像（Fastly 等）首轮即可参与拉取，不再先死等 S3 失败两轮（每次浪费 20s）。
	clearOnlyAfterAttempts(cfg, "RemoteServerListURLs")
	clearOnlyAfterAttempts(cfg, "ObfuscatedServerListRootURLs")

	// **有上游代理时必须关掉 tactics**（2026-11-28 真机，订阅模式赛风连不上的根因）。
	//
	// 走的链路是这样断的：
	//
	//	① 配了 UpstreamProxyURL → tunnel-core 判定「隧道拨号要经上游代理」
	//	   （config.TunnelDialsUseUpstreamProxy）。
	//	② tactics 请求照常走，服务端下发的 InitialLimitTunnelProtocols 是
	//	   [INPROXY-WEBRTC-SSH, INPROXY-WEBRTC-OSSH, INPROXY-WEBRTC-QUIC-OSSH]。
	//	   in-proxy 是 Psiphon 自己的浏览器中继协议族（走 WebRTC），只在
	//	   「客户端同时当代理节点」这类场景用。
	//	③ dialParameters 里再过一道 TunnelProtocolSupportsUpstreamProxy：
	//	   in-proxy 协议**恰恰不支持**上游代理（它自己要当传输层），
	//	   于是被这条规则反过来全部剔掉 —— 一个候选都不剩。
	//
	// 真机日志的两行对照就是铁证：
	//	WARP 前置：count=410，initialLimitTunnelProtocols=[]
	//	订阅前置：count=14，initialLimitTunnelProtocols=[INPROXY-WEBRTC-*]
	// 14 个候选逐个被 SkipServerEntry 掉，1 分钟后报「没有建立隧道」。
	// 这就是「更新节点和延迟测试都行、选日本节点连接却失败」的原因 ——
	// 地区刷新是单独一条 Psiphon（能通），真正连接时协议族已经被清空了。
	//
	// 关掉 tactics 之后就不再有 InitialLimitTunnelProtocols，协议集合回到
	// client.config 里的 LimitTunnelProtocols（OSSH / TLS-OSSH / MEEK / SHADOWSOCKS
	// 全都能过上游代理），候选数和 WARP 前置一致。
	//
	// 代价：tactics 还会下发服务器列表、端口、指纹等参数，关掉后这些用默认值。
	// 但走上游代理时这些参数本来就取不到（in-proxy 那套参数与上游代理互斥），
	// 用默认值反而更稳。
	if suppressTactics && upstream != "" {
		cfg["DisableTactics"] = true
		// 显式收窄到「能过上游代理」的协议族。不写也可以（client.config 里已有
		// 8 个 OSSH 族协议，全部支持上游代理），写出来是为了让日志一眼能看出
		// 这次用的是哪一族 —— 排查时不用再去翻 client.config。
		cfg["LimitTunnelProtocols"] = upstreamProxyTunnelProtocols
	}

	if preferFastProtocols && upstream != "" {
		// 流量已经在 WARP 上游里，不需要 MEEK CDN 轮询降速；优先高速直连 OSSH 族。
		//
		// **必须同时 DisableTactics，否则这份收紧会被 tactics 覆盖掉。**
		//
		// 2026-11-29 真机（0.2.87，日志 161513）铁证：WARP 前置 + 赛风选日本，
		// 连上约 10 秒后整条隧道静默 → 探测连续失败 → 出口不可达 → 自动重连，
		// 反复。日志里用的协议是：
		//
		//	[tunnel] Psiphon[ActiveTunnel] {"protocol":"FRONTED-MEEK-OSSH","region":"JP"}
		//
		// 而同一次会话里能把 4 MB 跑完的新加坡用的是 SSH：
		//
		//	[tunnel] Psiphon[ActiveTunnel] {"protocol":"SSH"}
		//	[tunnel] Psiphon[TotalBytesTransferred] {"received":4129167,...}
		//
		// 为什么会挑到 MEEK —— 看 tunnel-core 的实现：
		//
		//	controller.go:  p := controller.config.GetParameters().Get()
		//	                limitTunnelProtocols: p.TunnelProtocols(parameters.LimitTunnelProtocols)
		//	parameters.go:  p.snapshot.getValue(name, &value)   // 读的是 tactics 合并后的快照
		//
		// 也就是说**配置里写的 LimitTunnelProtocols 只在 tactics 没下发时有效**。
		// tactics 一下发（LimitTunnelProtocolsProbability 默认 1.0），我们收窄
		// 到三条直连协议的意图就被整个替换回 client.config 的 8 条（含 4 条 MEEK）。
		// 日志里那条 initialLimitTunnelProtocols=[INPROXY-WEBRTC-*] 就是 tactics 在生效。
		//
		// 单测 TestConnectPathExcludesMeekProtocols 之所以是绿的，正是因为它不跑
		// tactics —— 只有真机才会暴露。所以这行 DisableTactics 不是可选项。
		cfg["DisableTactics"] = true
		cfg["LimitTunnelProtocols"] = []string{"OSSH", "TLS-OSSH", "SHADOWSOCKS-OSSH"}
	}

	cfg["DataRootDirectory"] = dataDir
	cfg["UpstreamProxyURL"] = upstream

	// 落地地区。选了才下发；选「自动」时必须把官方 config 里可能带的 EgressRegion
	// 删掉 —— 留着就会出现「界面上是自动、实际被钉在某个国家」，正是要修的那类错觉。
	if r := NormalizeRegion(region); r != "" {
		cfg["EgressRegion"] = r
	} else {
		delete(cfg, "EgressRegion")
	}

	// 诊断 notice 必须打开。关掉它 = 把「为什么连不上」全部藏起来：服务器列表抓取
	// 失败、Tactics 失败、每个协议的拨号失败都在诊断 notice 里，只剩一句「没建立
	// 隧道」。日志量由 handleNotice 的按类型限流兜住。
	cfg["EmitDiagnosticNotices"] = true
	cfg["EmitDiagnosticNetworkParameters"] = false

	// **实时字节通知**（0.2.95）：开启 BytesTransferred notice。
	//
	// 为什么必须有它（2026-11-30 真机两个问题同一个根因）：
	//
	//   · 订阅模式 + 赛风：首页上下行全 0，还因为「30 秒零流量」被自动重连了
	//     两次 —— 而 Psiphon 自己结束时报 received=32082945（32 MB）。数据一直在走，
	//     只是我们拿不到实时值。
	//   · WARP 模式 + 赛风：同样上下行全 0（延迟有）。
	//
	// 以前的可选读数只有两条，都不成立：
	//   1. /proc/net/dev 或 /sys/class/net/<iface>/statistics —— 依赖 system tun
	//      的网卡统计，Android 对 VPN 接口的 statistics 常常整个文件不可读；
	//   2. TotalBytesTransferred —— 只在**会话结束**时发（tunnel.go 的 Stop 里
	//      checkpoint），拿不到实时速率。
	//
	// tunnel-core 其实自带一条频繁通知（psiphon/tunnel.go:2062）：
	//
	//	if tunnel.config.EmitBytesTransferred && (sent > 0 || received > 0) {
	//	    NoticeBytesTransferred(diagnosticID, sent, received)
	//	}
	//
	// `sent` / `received` 是**这一段 ticker 周期的增量**（recentBytesSent.Swap(0)），
	// ticker 周期 1s，且只在「有流量」时发。这就是最准的实时读数：它数的是
	// Psiphon 自己读写 tun 的字节，不依赖任何系统文件权限。
	cfg["EmitBytesTransferred"] = true

	// 迁移字段指向本机其它 Psiphon 安装的 datastore，安卓上必然不存在，
	// 留着只会让它去 adopt 一个不该碰的目录。
	for _, k := range []string{
		"MigrateDataStoreDirectory",
		"MigrateObfuscatedServerListDownloadDirectory",
		"MigrateRemoteServerListDownloadFilename",
		"MigrateUpgradeDownloadFilename",
	} {
		delete(cfg, k)
	}

	b, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func clearOnlyAfterAttempts(cfg map[string]any, key string) {
	rawList, ok := cfg[key].([]any)
	if !ok {
		return
	}
	for _, item := range rawList {
		if m, ok := item.(map[string]any); ok {
			m["OnlyAfterAttempts"] = 0
		}
	}
}

// startPsiphon 装配配置、启动 controller 并等到就绪。
//
// readyTimeout 由调用方给：Psiphon 叠加会重试上游端点，单次尝试不能吃掉全部预算。
// psiphonTunProvider 在**上游已经建好之后**才向 Android 要一个 tun fd。
//
// 顺序很重要：系统 VPN 一旦建立，VpnService 立刻接管全部路由，而我们这条
// WARP 上游的 UDP 虽然被 protect，实测在「VPN 刚建立」的窗口里仍然会被丢掉
// —— 真机日志里 Psiphon 上游连续 14 个端点全部「握手成功、数据面不通」，而同
// 一刻 OpenVPN 出口（不提前建 tun）用的是同一条 awg 上游却是通的。
// 所以 Psiphon 也改成「先建上游、再建 tun」。
var psiphonTunProvider func() (int, error)

// SetPsiphonTunProvider 安装「按需建系统 VPN」的回调（Kotlin 侧实现）。
func SetPsiphonTunProvider(f func() (int, error)) { psiphonTunProvider = f }

func startPsiphon(ctx context.Context, o PsiphonOptions, underlaySocks string, readyTimeout time.Duration) (*psiphonExit, error) {
	return startPsiphonWithMode(ctx, o, underlaySocks, readyTimeout, false)
}

func startPsiphonWithMode(ctx context.Context, o PsiphonOptions, underlaySocks string, readyTimeout time.Duration, preferFastProtocols bool) (*psiphonExit, error) {
	if o.TunFD <= 0 && !o.RegionsOnly && !o.SocksOnly {
		// 上游已经通了，现在才接管流量。
		if psiphonTunProvider == nil {
			return nil, fmt.Errorf("Psiphon 需要系统 tun fd，但 Android 侧没有安装建 tun 回调（当前 fd=%d）", o.TunFD)
		}
		fd, err := psiphonTunProvider()
		if err != nil {
			return nil, fmt.Errorf("建立系统 VPN 失败: %w", err)
		}
		if fd <= 0 {
			return nil, fmt.Errorf("建立系统 VPN 失败（fd=%d）", fd)
		}
		o.TunFD = fd
		o.report(fmt.Sprintf("系统 VPN 已建立（tun fd=%d），把流量交给 Psiphon", fd))
	}
	if o.DataDir == "" {
		return nil, fmt.Errorf("Psiphon 缺少可写的数据目录")
	}
	if err := os.MkdirAll(o.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 Psiphon 数据目录: %w", err)
	}

	upstream := ""
	if underlaySocks != "" {
		upstream = "socks5://" + underlaySocks
	}
	cfgJSON, err := buildPsiphonConfigWithSocks(
		o.ClientConfigJSON, o.TunFD, o.DataDir, upstream, o.DNS, o.EgressRegion,
		preferFastProtocols, o.SuppressTactics,
		psiphonSocksConfig{
			enabled:    o.SocksOnly,
			socksPort:  o.SocksPort,
			poolSize:   o.TunnelPoolSize,
			chanWindow: o.SSHChannelWindow,
		},
	)
	if err != nil {
		return nil, err
	}
	if r := NormalizeRegion(o.EgressRegion); r != "" {
		o.report("Psiphon 出口地区 = " + r)
	}

	ex := newPsiphonExit(o.EgressRegion)
	// 把 tun fd 交给 Psiphon = 走 packet tunnel，数据面还要单独等一条 SSH 通道。
	// fd 为 0（RegionsOnly）或 SocksOnly（mihomo 管 tun）时不存在这条通道，waitDataPlane 直接放行。
	ex.packetTunnel = o.TunFD > 0 && !o.RegionsOnly && !o.SocksOnly
	provider := &psiphonProvider{ex: ex, dns: o.DNS, report: o.report}

	// **数据面重试**（2026-11-28 真机根因的兜底）。
	//
	// tunnel-core 对 packet tunnel 通道只有一次机会：DialPacketTunnelChannel 失败
	// 后 packetTunnelTransport.UseTunnel 直接 return（源码注释 "TODO: retry?"），
	// 之后这个 controller 的 getChannel 永远返回不了，系统 tun 的包全部丢弃。
	// 也就是说**失败是粘住的**，只能整个 controller 重来。
	//
	// 只在**确实拿到失败回执**时才重来（waitDataPlane 的 timeout=0 形态）：
	// 通道是懒触发的，连接阶段通常根本没有包去触发它，回执也就不会来。
	// 这一点必须钉住 —— 按「等满 20 秒没有回执就重试」写过一版，结果健康的
	// 会话也要重试三次，每次连接白白多花一分钟，比原来的慢更糟。
	retries := 1
	if ex.packetTunnel {
		// 失败回执的形态是真机日志里的
		// `dial packet tunnel channel failed: ...#678: EOF`：到得晚、且只在
		// 用户开始用网之后。给它 3 次机会，但每次都**只查已到达的回执**。
		retries = 3
	}
	var lastErr error
	for try := 0; try < retries; try++ {
		if try > 0 {
			o.report(fmt.Sprintf("Psiphon 数据面通道报错，重建隧道重试（%d/%d）…", try+1, retries))
			psi.Stop()
			// 给 controller 时间释放 datastore 锁与监听端口：紧接着 Start 会
			// 直接得到 "already started"（见下面那段 already started 处理）。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			// 每次重试都是新的 controller，判据也要重置，否则上一轮的失败回执
			// 会让 waitDataPlane 立刻再失败一次。
			ex.resetDataPlane()
		}
		if lastErr = startPsiphonController(cfgJSON, provider, o); lastErr != nil {
			continue
		}
		if err := ex.waitReady(ctx, readyTimeout, o.report); err != nil {
			lastErr = err
			// 「地区不提供」是确定性失败，重试没有任何意义。
			if ex.regionErrNow() != "" {
				break
			}
			continue
		}
		// **隧道就绪 ≠ 能用**：把 tun fd 交给 Psiphon 时，系统 tun 上的包走的是
		// 隧道之上另开的一条 SSH 通道（tun@psiphon.ca）。这条通道建不起来时，
		// tunnel-core 只发一条 warning 就放弃（源码 "TODO: retry?"），之后
		// getChannel 永久阻塞 —— 隧道在、SOCKS 在、SOCKS 上的出口验证也能过，
		// 但系统 tun 一个包都不转发。用户看到的就是「已连接、上下行 0、
		// 国内外全打不开」（2026-11-28 真机，日志里
		// `dial packet tunnel channel failed: ... EOF`）。
		//
		// 但**不能在这里等成功回执**：那条通道是懒触发的（有包要发才拨），
		// 连接阶段通常一个包都没发，成功回执根本不会来（真机两次健康会话都没有）。
		// 所以这里只做一件事：把**已经异步到达的失败回执**转成错误，让上层换前置。
		// 真正的数据面健康交给运行期看门狗（见 waitDataPlane 的说明）。
		if err := ex.waitDataPlane(ctx, 0); err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		psi.Stop()
		return nil, lastErr
	}
	return ex, nil
}

// startPsiphonController 起一次 controller（含 already started / datastore 两种
// 已知失败的补救）。失败时返回错误，成功时 controller 已经在跑。
func startPsiphonController(cfgJSON string, provider *psiphonProvider, o PsiphonOptions) error {
	// 第四个参数 useDeviceBinder=true：Psiphon 的 socket 必须被排除出系统 VPN。
	// 后两个 false：不使用 IPv6 合成器与 IPv6 路由探测。
	startErr := psi.Start(cfgJSON, "", "", provider, true, false, false)
	if startErr != nil && strings.Contains(startErr.Error(), "already started") {
		// psi 是**进程级单例**：上一次会话的 Stop 还没走完就重连，Start 会直接
		// 拒绝（真机 2026-11-14 00:47：`启动 Psiphon 失败: already started`，
		// 用户看到的就是「赛风出口再也连不上」）。
		// 停掉再上一次，给它一点时间释放端口和 controller。
		psi.Stop()
		time.Sleep(400 * time.Millisecond)
		startErr = psi.Start(cfgJSON, "", "", provider, true, false, false)
	}
	if startErr != nil && looksLikeDatastoreError(startErr) && resetSeededPsiphonData(o.DataDir) {
		// 随包的种子 datastore 与当前 tunnel-core 不兼容（它来自电脑版的
		// psiphon.exe，版本可能不同）。清掉它退回「自己下载服务器列表」——
		// 慢一点，但不能因为一份预置数据把赛风整个弄挂。
		o.report("Psiphon 预置数据打不开，已清除并重试（首次会重新下载服务器列表）")
		startErr = psi.Start(cfgJSON, "", "", provider, true, false, false)
	}
	if startErr != nil {
		return fmt.Errorf("启动 Psiphon 失败: %w", startErr)
	}
	return nil
}

// looksLikeDatastoreError 判断启动失败是不是「datastore 打不开」这一类。
//
// 只有这一类才值得清掉随包种子重试：网络问题、服务器列表签名问题清掉它也没用，
// 反而把一份能用的预置数据删了。
func looksLikeDatastoreError(err error) bool {
	s := strings.ToLower(err.Error())
	for _, k := range []string{"datastore", "boltdb", "bolt", "database", "mmap"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// resetSeededPsiphonData 在「随包种子 datastore 打不开」时把它清掉，返回是否清过。
//
// 只在 Kotlin 侧写过 `.seeded` 标记时动手（见 EngineBridge.seedPsiphonData）：
// 用户自己跑出来的 datastore 绝不删。
func resetSeededPsiphonData(dataDir string) bool {
	if dataDir == "" {
		return false
	}
	marker := filepath.Join(dataDir, ".seeded")
	if _, err := os.Stat(marker); err != nil {
		return false
	}
	_ = os.RemoveAll(filepath.Join(dataDir, "ca.psiphon.PsiphonTunnel.tunnel-core"))
	_ = os.Remove(marker)
	return true
}

// underlayProtos 给出 Psiphon 上游要按顺序试的协议。
//
// 用户选的协议先试；它没建起来就自动退到 AmneziaWG —— 这台网络里唯一
// 「加了混淆、能过 DPI」的传输。真机日志里的典型现场：wg 的 6 个端点全部
// 「握手成功但数据面不通」（握手能过、数据一到就被掐），Psiphon 因此一个隧道
// 都起不来，而同一时刻 awg 是通的。不自动退的话，用户看到的就是「赛风永远连
// 不上」，还得自己去猜要换协议 —— 这不该由用户来猜。
func underlayProtos(proto string) []string {
	// 「谁该排第一」的决策统一在 orderUnderlayProtos 里（2026-11-29 修正）：
	// masque 只在快协议刚失败过时才抢到首位，不能因为「上次它成功了」就长期
	// 占坑 —— 用户网络里 masque 比 wg/awg 慢一个数量级。
	return orderUnderlayProtos(proto, rememberUnderlayHint(), fastFailedNow())
}

// DialPsiphon establishes "underlay tunnel + in-process Psiphon exit" and makes
// one real exit measurement through the Psiphon SOCKS.
//
// Exported for the engine package, which binds it to the Psiphon switch.
func DialPsiphon(ctx context.Context, o PsiphonOptions) (*Session, error) {
	if o.UnderlayProto == "" {
		o.UnderlayProto = protoAWG
	}
	// 订阅模式：载体是外部 SOCKS（mihomo → 订阅节点），没有 WARP 上游可换，
	// 直接单次尝试；失败原因原样抛出（节点不通 / client.config 缺失）。
	if strings.TrimSpace(o.UnderlaySocks) != "" {
		sess, _, err := dialPsiphonOnce(ctx, o, "", psiphonTotalBudget, !o.RegionsOnly)
		if err != nil {
			return nil, err
		}
		return sess, nil
	}
	deadline := time.Now().Add(psiphonTotalBudget)
	protos := underlayProtos(o.UnderlayProto)
	var lastErr error
	tried := 0
	masqueSpeedChecked := false

	// 只走 WARP 前置：不用直连。
	for pi, proto := range protos {
		o.UnderlayProto = proto
		skip := ""
		perProto := 0
		for attempt := 1; attempt <= psiphonMaxAttempts; attempt++ {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			tried++
			perProto++
			preferFast := !o.RegionsOnly && attempt == 1
			sess, used, err := dialPsiphonOnceSpeedAware(ctx, o, skip, remaining, preferFast, &masqueSpeedChecked)
			if err == nil {
				return sess, nil
			}
			lastErr = err
			// 只有「上游不稳」值得换端点重试。地区不提供、缺 client.config、
			// Psiphon 服务器一个都连不上 —— 换端点不会有任何区别。
			if !errors.Is(err, errUnderlayUnstable) {
				break
			}
			// 下一次跳过刚死掉的端点：同一个端点再试，大概率还是一样。
			skip = used
			if attempt == psiphonMaxAttempts {
				break
			}
			o.report(fmt.Sprintf("第 %d 次叠加没稳住，换一个上游端点再试…", perProto))
		}
		if lastErr != nil && !errors.Is(lastErr, errUnderlayUnstable) {
			// 硬错误（缺 client.config、地区不提供、Psiphon 侧起不来）：换协议
			// 不会有任何区别，别再白等一轮。
			return nil, fmt.Errorf("（共试了 %d 次上游）%w", tried, lastErr)
		}
		if pi+1 < len(protos) {
			o.report(fmt.Sprintf("Psiphon 上游（%s）没建起来：%v；改用 %s 再试…",
				proto, lastErr, protos[pi+1]))
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("预算 %s 内没等到可用的上游", psiphonTotalBudget)
	}
	return nil, fmt.Errorf("%w（共试了 %d 次上游）%s", lastErr, tried, underlayHint(o.UnderlayProto))
}

// dialPsiphonOnceSpeedAware 与 dialPsiphonOnce 相同，但当默认 WG/AWG 上游单流明显受限
// 时会顺手拉一条 masque 做 1.5s 对比，择优后再叠加 Psiphon（避免死盯限速通道）。
func dialPsiphonOnceSpeedAware(
	ctx context.Context, o PsiphonOptions, skip string, remaining time.Duration,
	preferFastProtocols bool, masqueChecked *bool,
) (*Session, string, error) {
	return dialPsiphonOnceImpl(ctx, o, skip, remaining, preferFastProtocols, masqueChecked)
}

// dialPsiphonOnce 是一次完整的「拨上游 → 叠加 Psiphon → 出口实测」。
//
// 返回的 used 是本次用到的上游端点：失败时上层要靠它把端点排除掉再重试。
func dialPsiphonOnce(ctx context.Context, o PsiphonOptions, skip string, remaining time.Duration, preferFastProtocols bool) (*Session, string, error) {
	return dialPsiphonOnceImpl(ctx, o, skip, remaining, preferFastProtocols, nil)
}

func dialPsiphonOnceImpl(
	ctx context.Context, o PsiphonOptions, skip string, remaining time.Duration,
	preferFastProtocols bool, masqueChecked *bool,
) (*Session, string, error) {
	underlayProto := o.UnderlayProto

	// 订阅模式：载体是外部 SOCKS（mihomo mixed-port → 订阅节点），
	// 不建 WARP 上游、不动全局 tunFD —— 与电脑版 SUB-EXIT 选 Psiphon 同构。
	if strings.TrimSpace(o.UnderlaySocks) != "" {
		upSocks := strings.TrimSpace(o.UnderlaySocks)
		under := &Session{}
		o.report("Psiphon 上游：订阅节点（本地 SOCKS " + upSocks + "，不建 WARP）")
		// 就绪窗口与 WARP 那条路一致（25–60s）：以前固定 180s，一次尝试就能把
		// 外层的 180s 预算吃光，上层「换一个前置再试」根本没机会执行。
		readyTimeout := psiphonReadyTimeout
		if remaining > 0 && remaining < readyTimeout {
			readyTimeout = remaining
		}
		if readyTimeout > 60*time.Second {
			readyTimeout = 60 * time.Second
		}
		if readyTimeout < 25*time.Second {
			readyTimeout = 25 * time.Second
		}
		ex, err := startPsiphonWithMode(ctx, o, upSocks, readyTimeout, preferFastProtocols)
		if err != nil {
			return nil, "", err
		}
		ip, country, ok := probeViaSocks(ctx, ex.SocksAddr(), o.VerifyTimeout)
		if !ok {
			ex.stop()
			return nil, "", fmt.Errorf("Psiphon 已连接但出口验证失败（SOCKS %s）", ex.SocksAddr())
		}
		under.ExitIP, under.Country = ip, country
		under.psiphon = ex
		under.tunFD = o.TunFD
		o.report(fmt.Sprintf("Psiphon 出口 %s (%s)，前置：订阅节点", ip, country))
		return under, "", nil
	}

	budget := o.Budget
	if budget <= 0 || (remaining > 0 && remaining < budget) {
		budget = remaining
	}
	// 与刷新/测速/其他连接串行：改全局 tunFD 的窗口不能被并发进入。
	release, err := enterUnderlay(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	savedTunFD := tunFD
	savedMTU := tunMTU
	tunFD = 0 // 系统 tun fd 这一轮归 Psiphon 的 packet tunnel，上游退成 netstack
	tunMTU = 1280
	defer func() { tunMTU = savedMTU }()
	o.report(fmt.Sprintf("Psiphon 上游：netstack 数据面（全局 tunFD %d→0, tunMTU %d）", savedTunFD, tunMTU))
	dialOpts := Options{
		Proto:            underlayProto,
		Endpoint:         o.UnderlayEndpoint,
		Prefer:           o.UnderlayPrefer,
		PreferList:       o.UnderlayPreferList,
		OnVerified:       o.UnderlayOnVerified,
		Skip:             skip,
		IPv6:             o.IPv6,
		Sample:           2,
		HandshakeTimeout: o.HandshakeTimeout,
		VerifyTimeout:    o.VerifyTimeout,
		Budget:           budget,
		SocksListen:      psiphonUnderlayListen,
		SocksRequired:    true,
		SocksInternal:    true,
		NoHedge:          true,
		// 上游必须真的能过数据：只通 TCP 的端点在 Psiphon 这里表现为
		// 「controller 一个隧道都建不起来」，日志只有 no active tunnels。
		RequireEgress: true,
		// 速度地板：端点池里 17 MB/s 和 0.7 MB/s 的端点同时存在，只取「第一个
		// 能过验证的」等于抽奖（用户：以前 100 多兆、现在几兆）。
		MinSpeedBps: 1_500_000,
		SpeedTries:  2,
		Report:      o.Report,
	}
	under, err := Dial(ctx, dialOpts)
	if err == nil && !o.RegionsOnly && o.UnderlayEndpoint == "" && masqueChecked != nil && !*masqueChecked &&
		(underlayProto == protoAWG || underlayProto == protoWG) && under.tn != nil && under.tn.stack() != nil {
		// **必须用多流量，不能用单流**（2026-11-29 真机根因）。
		//
		// 这里原先用 measureUnderlaySingleBps：1 条流、1 秒窗口。在「手机 →
		// WARP → 跨境」这条 RTT≈250ms 的链路上，1 秒只够 4 个往返，量到的
		// 是 min(rcv窗口, cwnd)/RTT 而不是带宽。真机日志里同一时刻、同一条 awg：
		//
		//	[psiphon] 8.6.112.86:2408 上游实测 ≈4877 KB/s，达标   ← 4 流（MinSpeedBps 那次）
		//	[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢），自动对比 masque 提速… ← 1 流
		//
		// 于是 39 Mbps 的 awg 被判成「偏慢」，换成了 2 Mbps 的 masque。用户看到
		// 的就是「WARP 模式什么协议都只有一两兆，订阅模式同一节点三十多兆」。
		//
		// 多流、500ms 预热、1.2s 窗口（measureUnderlayBps 的口径）才和下面
		// 用户实际用 speedtest 量到的数字同量级。
		baseBps := measureUnderlayBps(ctx, under.tn, 4, 8*time.Second)
		if baseBps > 0 {
			// 每轮都留一行现场：这是判断「上游到底多快」的唯一读数，换不换协议都要有。
			o.report(fmt.Sprintf("当前 %s 上游多流 ≈%d KB/s", underlayProto, baseBps/1024))
		}
		// **0.2.107：默认不再自动换协议。**
		//
		// 用户的要求是「选哪个协议，赛风出口就必须用哪个协议做前置」。历史上这段
		// 的杀伤力见上面注释：39 Mbps 的 awg 被判「偏慢」，然后整条上游换成
		// 2 Mbps 的 masque —— 用户看到的就是「什么协议都只有一两兆」。
		// 需要 A/B 时用 XEHN_ALLOW_PROTO_FALLBACK=1 打开（见 proto_strict.go）。
		if protoFallbackAllowed() && baseBps > 0 && baseBps < 500*1024 {
			*masqueChecked = true
			o.report(fmt.Sprintf("当前 %s 上游多流 ≈%d KB/s（偏慢），自动对比 masque 提速…", underlayProto, baseBps/1024))
			mBudget := 15 * time.Second
			if remaining > 0 && remaining/2 < mBudget {
				mBudget = remaining / 2
			}
			mOpts := dialOpts
			mOpts.Proto = protoMASQUE
			mOpts.Prefer = ""
			mOpts.Skip = ""
			mOpts.Budget = mBudget
			if mSess, merr := Dial(ctx, mOpts); merr == nil && mSess.SocksAddr() != "" {
				mBps := measureUnderlayBps(ctx, mSess.tn, 4, 8*time.Second)
				if mBps >= 500*1024 || mBps > baseBps*3/2 {
					o.report(fmt.Sprintf("masque 多流 ≈%d KB/s（快于 %s ≈%d KB/s），切换为当前上游",
						mBps/1024, underlayProto, baseBps/1024))
					under.Close()
					under = mSess
					underlayProto = protoMASQUE
				} else {
					mSess.Close()
					o.report(fmt.Sprintf("masque 多流 ≈%d KB/s 未明显优于 %s，保持当前上游", mBps/1024, underlayProto))
				}
			}
		}
	}
	tunFD = savedTunFD
	if err != nil {
		return nil, "", fmt.Errorf("%w: Psiphon 上游（%s）建立失败: %v",
			errUnderlayUnstable, underlayProto, err)
	}
	under.UnderlayProto = underlayProto
	used := under.Endpoint
	upSocks := under.SocksAddr()
	if upSocks == "" {
		under.Close()
		return nil, used, fmt.Errorf("%w: 上游隧道握手成功但本地 SOCKS 端口没起来（Psiphon 没有可用载体）",
			errUnderlayUnstable)
	}
	o.report(fmt.Sprintf("上游就绪（%s 出口 %s，本地 SOCKS %s），叠加 Psiphon…",
		underlayProto, under.ExitIP, upSocks))

	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	var underlayDead atomic.Bool
	go func() {
		fails := 0
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-time.After(psiphonUnderlayProbeGap):
			}
			if probeWatchdogSocks(watchCtx, upSocks, 8*time.Second) {
				fails = 0
				continue
			}
			fails++
			o.report(fmt.Sprintf("上游探测失败 %d/%d", fails, psiphonUnderlayFailLimit))
			if fails >= psiphonUnderlayFailLimit {
				underlayDead.Store(true)
				watchCancel()
				return
			}
		}
	}()

	readyTimeout := psiphonReadyTimeout
	if remaining < readyTimeout {
		readyTimeout = remaining
	}
	if readyTimeout > 60*time.Second {
		readyTimeout = 60 * time.Second
	}
	if readyTimeout < 25*time.Second {
		readyTimeout = 25 * time.Second
	}
	ex, err := startPsiphonWithMode(watchCtx, o, upSocks, readyTimeout, preferFastProtocols)
	if err != nil {
		under.Close()
		if underlayDead.Load() {
			return nil, used, fmt.Errorf("%w: 上游（%s）在 Psiphon 建立前被掐断（连续 %d 次探测无响应）: %v",
				errUnderlayUnstable, underlayProto, psiphonUnderlayFailLimit, err)
		}
		return nil, used, err
	}
	watchCancel()

	// 「只取地区列表」：隧道已就绪，列表已经上报，没必要接管流量或测出口。
	if o.RegionsOnly {
		rememberUnderlayProto(underlayProto)
		under.psiphon = ex
		under.tunFD = 0
		o.report(fmt.Sprintf("Psiphon 上报可用地区 %d 个", len(PsiphonRegions())))
		return under, used, nil
	}

	// 出口实测必须走 Psiphon 的 SOCKS：这样界面上的 IP/国家就是 Psiphon 的出口，
	// 而不是上游 WARP 的。
	ip, country, ok := probeViaSocks(ctx, ex.SocksAddr(), o.VerifyTimeout)
	if !ok {
		_, _, upOK := probeViaSocks(ctx, upSocks, 8*time.Second)
		psi.Stop()
		under.Close()
		if !upOK {
			return nil, used, fmt.Errorf("%w: Psiphon 隧道建立后随即失联，且上游（%s）同时不通", errUnderlayUnstable, underlayProto)
		}
		return nil, used, fmt.Errorf("Psiphon 已连接但出口验证失败（/meta 与 /trace 都没通过 SOCKS %s）", ex.SocksAddr())
	}

	rememberUnderlayProto(underlayProto)
	under.ExitIP, under.Country = ip, country
	under.psiphon = ex
	under.tunFD = o.TunFD
	o.report(fmt.Sprintf("Psiphon 出口 %s (%s)", ip, country))

	if o.SocksListen != "" {
		if !under.startSocksAt(ctx, o.SocksListen, o.report, nil, false) {
			o.report("注意：Psiphon 已连接，但本地代理端口没起来（局域网共享不可用）")
		}
	}
	return under, used, nil
}

// RememberedUnderlayOr returns the last known working underlay protocol, or fallback.
func RememberedUnderlayOr(fallback string) string {
	if h := rememberUnderlayHint(); h != "" {
		return h
	}
	return fallback
}

// OpenPsiphonUnderlayWithFallback 建一条带本地 SOCKS 的 WARP 上游（按最近可用协议优先并自动回退），
// 供「地区测速」在多个国家之间复用。
func OpenPsiphonUnderlayWithFallback(ctx context.Context, o PsiphonOptions) (*Session, error) {
	protos := underlayProtos(o.UnderlayProto)
	var lastErr error
	for i, proto := range protos {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		attempt := o
		attempt.UnderlayProto = proto
		if i > 0 {
			attempt.UnderlayPrefer = ""
			attempt.Budget = 20 * time.Second
			o.report(fmt.Sprintf("地区测速上游换 %s 再试…", proto))
		}
		sess, err := OpenPsiphonUnderlay(ctx, attempt)
		if err == nil {
			rememberUnderlayProto(proto)
			return sess, nil
		}
		lastErr = err
		o.report(fmt.Sprintf("地区测速上游 %s 失败：%v", proto, err))
		if isFastProto(proto) {
			rememberFastProtoFail()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的 WARP 上游协议")
	}
	return nil, lastErr
}

// OpenPsiphonUnderlay 建一条**带本地 SOCKS 端口**的 WARP 上游，供「地区测速」
// 在多个国家之间复用。
//
// 不能用 OpenUnderlay：那个是给「经 WARP 拨 OpenVPN 节点」用的，不监听 SOCKS，
// 而 Psiphon 必须有一个上游 SOCKS 才能挂上去（真机现象：复用它建上游，随后
// 每个端点都「数据面不通」，因为根本没有 SOCKS 可给 Psiphon）。
func OpenPsiphonUnderlay(ctx context.Context, o PsiphonOptions) (*Session, error) {
	release, err := enterUnderlay(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	saved := tunFD
	tunFD = 0
	sess, err := Dial(ctx, Options{
		Proto:            o.UnderlayProto,
		Endpoint:         o.UnderlayEndpoint,
		Prefer:           o.UnderlayPrefer,
		PreferList:       o.UnderlayPreferList,
		OnVerified:       o.UnderlayOnVerified,
		IPv6:             o.IPv6,
		Sample:           2,
		HandshakeTimeout: o.HandshakeTimeout,
		VerifyTimeout:    o.VerifyTimeout,
		Budget:           o.Budget,
		SocksListen:      psiphonUnderlayListen,
		SocksRequired:    true,
		SocksInternal:    true,
		NoHedge:          true,
		// 地区测速的上游要带 27 条 controller 的流量：只通 TCP 的端点会让
		// 所有地区一起报 no active tunnels（真机 2026-11-28）。
		RequireEgress: true,
		Report:        o.Report,
	})
	tunFD = saved
	if err != nil {
		return nil, err
	}
	if sess.SocksAddr() == "" {
		sess.Close()
		return nil, errors.New("上游起来了但本地 SOCKS 端口没开（Psiphon 没有载体）")
	}
	return sess, nil
}

// ProbePsiphonRegion 用**一条已经就绪的上游 SOCKS** 把 Psiphon 拉到指定地区，
// 量一次隧道内 TCP 往返延迟后停掉。返回 (延迟 ms, 0, error)。
//
// 只测延迟（用户 2026-11-28 要求）：地区列表用来选落地国家，用户要的是「连上
// 之后一跳多久」；下载测速要多跑 3 条流 3–4 秒，而且「连上了但测不出速度」会
// 把好地区判成失败（真机日志里 27 个地区就是这么全灭的）。
//
// 为什么要复用上游：真机日志（2026-11-09 15:22）里，逐个地区各建一条上游测完
// 27 个之后，紧接着连接就失败了 —— `RemoteServerListResourceDownloadedBytes
// bytes:0`、候选只剩 13 个、1m29s 建不起隧道。27 次「建上游 + 起 Psiphon + 停」
// 把 socket / netstack / tunnel-core 的全局状态全耗掉了。
func ProbePsiphonRegion(
	ctx context.Context, cfg, dns, dataDir, upSocks, region string,
	timeout time.Duration, report func(string),
) (int64, int64, error) {
	o := PsiphonOptions{
		ClientConfigJSON: cfg,
		DNS:              dns,
		DataDir:          dataDir,
		// RegionsOnly：不建 tun、不接管流量，只借 Psiphon 的 SOCKS 测一次。
		RegionsOnly:   true,
		EgressRegion:  region,
		VerifyTimeout: 8 * time.Second,
		Report:        report,
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	started := time.Now()
	ex, err := startPsiphon(ctx, o, upSocks, timeout)
	if err != nil {
		return 0, 0, err
	}
	ms := time.Since(started).Milliseconds()
	// 就绪之后隧道里量 TCP 往返（中位数），不再做下载测速。
	rtt, ok := ProbeLatencyViaSocks(ctx, ex.SocksAddr(), 4, 6*time.Second)
	ex.stop()
	if !ok {
		if ms <= 0 {
			ms = 1
		}
		// 隧道建起来了但探测不通：保留就绪耗时，明确说「测不出延迟」。
		return 0, 0, fmt.Errorf("隧道已建立但探测请求全部失败（就绪 %dms）", ms)
	}
	return rtt, 0, nil
}

// ProbeLatencyViaSocks 经 SOCKS5 连续拨 tries 次同一目标，返回中位数延迟（毫秒）。
//
// 第一次丢掉：它包含 SOCKS 握手 + 目标侧冷启动，不代表稳定延迟。
func ProbeLatencyViaSocks(ctx context.Context, socksAddr string, tries int, perTry time.Duration) (int64, bool) {
	if socksAddr == "" {
		return 0, false
	}
	if tries < 2 {
		tries = 2
	}
	if perTry <= 0 {
		perTry = 6 * time.Second
	}
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
	if err != nil {
		return 0, false
	}
	cd, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return 0, false
	}
	addr := net.JoinHostPort(probeSpeedHost, "443")
	samples := make([]int64, 0, tries)
	for i := 0; i < tries; i++ {
		if ctx.Err() != nil {
			break
		}
		dctx, cancel := context.WithTimeout(ctx, perTry)
		t0 := time.Now()
		c, derr := cd.DialContext(dctx, "tcp", addr)
		cancel()
		if derr != nil || c == nil {
			continue
		}
		_ = c.Close()
		if i == 0 {
			continue
		}
		ms := time.Since(t0).Milliseconds()
		if ms <= 0 {
			ms = 1
		}
		samples = append(samples, ms)
	}
	if len(samples) == 0 {
		return 0, false
	}
	for i := 1; i < len(samples); i++ {
		for j := i; j > 0 && samples[j] < samples[j-1]; j-- {
			samples[j], samples[j-1] = samples[j-1], samples[j]
		}
	}
	return samples[len(samples)/2], true
}

// ProbeSpeedViaSocks 经一个 SOCKS5 用多流并发量一次稳态吞吐（0 = 测不出）。
//
// 用于「出口地区」里的测速（串行兜底路径）：RegionsOnly 模式下 Psiphon 只有
// SOCKS、没有 tun，但经 SOCKS 下载就是它真实落地时能给到的速度。
//
// 单流 + 字节预热的老做法测出来只有真实值的几分之一（真机：单流 70 KB/s，
// speedtest 同一节点 17 Mbps），现在统一走 speedProbeVia（多流 + 时间预热）。
func ProbeSpeedViaSocks(ctx context.Context, socksAddr string, timeout time.Duration) int64 {
	if socksAddr == "" {
		return 0
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
	if err != nil {
		return 0
	}
	cd, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return 0
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	open := func(dctx context.Context) (net.Conn, error) {
		return cd.DialContext(dctx, "tcp", net.JoinHostPort(probeSpeedHost, "443"))
	}
	bps, _ := speedProbeVia(reqCtx, open, probeSpeedHost, psiphonRegionStreams, speedProbeWarmup, speedProbeWindow)
	return bps
}

// ProbeExitViaSocks 通过本地 Psiphon SOCKS5 发送真实请求并返回出口 IP 与国家代码。
//
// 供 watchdog 在赛风叠加模式下替代 HTTP mixed-port 探测使用：WARP+赛风没有 mihomo，
// 订阅+赛风的 mixed-port 也只覆盖前置节点，只有经 Psiphon SOCKS5 才能验真出口。
func ProbeExitViaSocks(ctx context.Context, socksAddr string, timeout time.Duration) (string, string, bool) {
	return probeViaSocks(ctx, socksAddr, timeout)
}

var socksProbeURLsOverride []string

// probeViaSocks 通过一个本地 SOCKS5 真发一次请求，拿回出口 IP 与归属。
//
// 用 x/net/proxy 而不是自己写握手：它对域名走 ATYP_DOMAIN，也就是 DNS 在出口侧
// 解析，不会把查询泄漏到本机网络。
// 并行先试直连 IP 字面量与 /meta（谁先回且有效就用谁），避免单一域名挂死占满超时。
func probeViaSocks(ctx context.Context, socksAddr string, timeout time.Duration) (string, string, bool) {
	if socksAddr == "" {
		return "", "", false
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
	if err != nil {
		return "", "", false
	}
	cd, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return "", "", false
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return cd.DialContext(ctx, network, addr)
			},
		},
	}

	tryParse := func(probeCtx context.Context, u string) (string, string, bool) {
		body, ok := fetchMeta(probeCtx, client, u)
		if !ok {
			return "", "", false
		}
		s := &Session{}
		s.applyMeta(body)
		if s.ExitIP == "" && s.Country == "" {
			return "", "", false
		}
		return s.ExitIP, s.Country, true
	}

	if len(socksProbeURLsOverride) > 0 {
		for _, u := range socksProbeURLsOverride {
			if ip, country, ok := tryParse(reqCtx, u); ok {
				return ip, country, true
			}
		}
		return "", "", false
	}

	// 先并行试 IP 字面量（不依赖 DNS）与 /meta；任一拿到有效结果立即取消另一路。
	type probeRes struct {
		ip, country string
		ok          bool
	}
	fastURLs := make([]string, 0, 2)
	if len(traceIPURLs) > 0 {
		fastURLs = append(fastURLs, traceIPURLs[0])
	}
	fastURLs = append(fastURLs, metaURL)

	fastCtx, fastCancel := context.WithCancel(reqCtx)
	ch := make(chan probeRes, len(fastURLs))
	for _, u := range fastURLs {
		u := u
		go func() {
			ip, country, ok := tryParse(fastCtx, u)
			ch <- probeRes{ip: ip, country: country, ok: ok}
		}()
	}
	for range fastURLs {
		res := <-ch
		if res.ok {
			fastCancel()
			return res.ip, res.country, true
		}
	}
	fastCancel()

	if ip, country, ok := tryParse(reqCtx, traceURL); ok {
		return ip, country, true
	}
	for i := 1; i < len(traceIPURLs); i++ {
		if ip, country, ok := tryParse(reqCtx, traceIPURLs[i]); ok {
			return ip, country, true
		}
	}
	return "", "", false
}

// probeWatchdogSocks 并行探测直连 IP literal 与 /meta，避免单一网址拥塞导致上游被误杀。
func probeWatchdogSocks(ctx context.Context, socksAddr string, timeout time.Duration) bool {
	if socksAddr == "" {
		return false
	}
	dialer, err := proxy.SOCKS5("tcp", socksAddr, nil, proxy.Direct)
	if err != nil {
		return false
	}
	cd, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(c context.Context, network, addr string) (net.Conn, error) {
				return cd.DialContext(c, network, addr)
			},
		},
	}
	urls := []string{traceIPURLs[0], metaURL}
	ch := make(chan bool, len(urls))
	for _, u := range urls {
		u := u
		go func() {
			_, ok := fetchMeta(reqCtx, client, u)
			ch <- ok
		}()
	}
	for range urls {
		if <-ch {
			cancel()
			return true
		}
	}
	return false
}

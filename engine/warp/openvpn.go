package warp

// OpenVPN 出口（VPN Gate）。
//
// 形态与 Psiphon 出口一致，都是「基础协议打底 + 另一种隧道做最终出口」：
//
//	系统 tun fd ──▶ 本文件的包泵 ──▶ OpenVPN 客户端 ──▶ 节点 ──▶ 互联网
//	                     ▲
//	                     └── 外层连接跑在基础协议（WARP）的 netstack 里
//
// 与 Psiphon 的**关键区别**：Psiphon 自带 packet tunnel，把 fd 交给它就行；
// OpenVPN 协议本身只负责加解密 IP 包，fd 的读写必须我们自己做。而且 OpenVPN
// 是**路由式**隧道：服务端按它 PUSH_REPLY 下发的 ifconfig 地址回程。若 tun 上
// 还是 WARP 的 172.16.0.2，服务端内核会把回程包发到 172.16.0.2、根本到不了我们，
// 表现就是「握手成功、什么都打不开」。所以建 VPN 必须分两步：
//
//	① 先起 WARP netstack（tunFD=0，不建系统 VPN）→ 经它拨节点 → OpenVPN 握手
//	② 拿到 PushReply 里的 ifconfig/route/dns → 回调上层建系统 VPN → 拿 fd → 起泵
//
// 客户端实现直接引用 mihomo 的 transport/openvpn（纯 Go、GPL-3.0）：
// 电脑版 1.19.32 的 `type: openvpn` 出站就是它，VPN Gate 的 AES-128-CBC/SHA1、
// 内联 ca/cert/key、tcp/udp、tls-auth/tls-crypt 都由它处理。重协商依赖
// github.com/metacubex/tls（标准库客户端不支持自由重协商，满一小时必断）。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ovpn "github.com/xhwarp/android-engine/third_party/mihomo/openvpn"
)

// openvpnTunWait 是「握手完成后等上层建好系统 VPN」的上限。建 tun 只是一次
// VpnService.Builder.establish()，正常在几十毫秒内；给 30s 是为了覆盖用户在
// 系统弹窗上点「允许」的慢路径。
const openvpnTunWait = 30 * time.Second

// openvpnKeepalive 是空闲多久发一次 ping。NAT 会丢弃长时间没有反向流量的映射，
// 而 OpenVPN 的 ping 就是协议自带的保活包（mihomo 也按配置里的 ping 做同一件事）。
const openvpnKeepalive = 10 * time.Second

// openvpnSilentLimit 是「对端静默多久判死」。
//
// **这是 2026-11-29 真机「OpenVPN 出口用一会儿就断网、首页上下行变 0、日志静止」
// 的直接修复点。**
//
// 三种失效形态里只有前两种能被代码发现：
//
//	① 读/写返回错误（TCP RST、fd 被关、mux 关闭）→ 泵 return；
//	② up 明文保活失败 → 泵 return；
//	③ 对端静默丢包 —— 不返回任何错误，ReadIPPacket 永远阻塞，
//	   泵不退出、也不报错。日志里就是「连上之后一行都没有了」，
//	   而首页上下行因为计数器不再增长而变成 0。用户遇到的正是这一种。
//
// 客户端里本来就有 SinceReceive()，但从 0.2.x 起**没有任何地方调用它**
// （`grep -rn SinceReceive` 只有定义那一行），ParseOpenVPNConfig 解析出来的
// ping-restart 也只是塞进 ClientConfig、从未被执行 —— 于是第 ③ 种形态
// 完全没有检测手段。
//
// 60s = 6 个保活周期。不取更短：移动网络切基站、进电梯会丢几个包，
// 一丢就判死会把好隧道断开重连（安卓一次重连 30–70s，比断流更糟）。
// 不取更长：OpenVPN 官方 ping-restart 默认 120s，用户等不了。
const openvpnSilentLimit = 6 * openvpnKeepalive

// OpenVPNConfig 是从 .ovpn 文本里解析出来的连接参数。
//
// 字段与 mihomo 的 ClientConfig 对齐：VPN Gate 的配置就是 hwdsl2/openvpn-install
// 生成的子集（dev tun / proto tcp|udp / cipher / auth / 内联证书）。
type OpenVPNConfig struct {
	RemoteHost string
	RemotePort int
	Proto      string
	Cipher     string
	Auth       string
	Dev        string
	CompLZO    string

	CA       string
	Cert     string
	Key      string
	TLSAuth  string
	TLSCrypt string

	KeyDirection string
	Username     string
	Password     string
	Ping         int
	PingRestart  int
}

// NormalizeOpenVPNProto 把 OpenVPN 的 proto 字段归一成 "tcp" / "udp"。
//
// VPN Gate 与 RiseupVPN 的配置普遍写 tcp-client / udp4 / tcp6-client，而
// mihomo 的 transport/openvpn 只认精确的 "tcp" / "udp"（见 ovpn.ProtoTCP /
// ovpn.ProtoUDP）。之前只有原生出站那条路做了归一化，节点探测与包泵没有对齐，
// 导致 tcp-client 节点在 0.0s 报「不支持的 OpenVPN 传输协议 "tcp-client"」。
func NormalizeOpenVPNProto(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "tcp", "tcp-client", "tcp4", "tcp4-client", "tcp6", "tcp6-client":
		return ovpn.ProtoTCP
	case "udp", "udp4", "udp6", "":
		return ovpn.ProtoUDP
	}
	return strings.ToLower(strings.TrimSpace(p))
}

// ParseOpenVPNConfig 解析 .ovpn 文本。
//
// 只认 VPN Gate 实际会用到的指令；未知指令一律忽略（OpenVPN 配置里大量
// `resolv-retry infinite` / `nobind` / `verb 3` 之类与数据面无关）。
// 内联块（<ca>…</ca>）必须原样保留 PEM，因为证书校验要它。
func ParseOpenVPNConfig(text string) (OpenVPNConfig, error) {
	var c OpenVPNConfig
	c.Proto = ovpn.ProtoUDP
	c.Dev = "tun"

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var block string // 当前正在收集的内联块名
	var buf []string // 内联块内容
	flush := func() {
		if block == "" {
			return
		}
		body := strings.Join(buf, "\n")
		switch block {
		case "ca":
			c.CA = body
		case "cert":
			c.Cert = body
		case "key":
			c.Key = body
		case "tls-auth":
			c.TLSAuth = body
		case "tls-crypt":
			c.TLSCrypt = body
		}
		block, buf = "", nil
	}

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if block != "" {
			if strings.EqualFold(line, "</"+block+">") {
				flush()
				continue
			}
			buf = append(buf, raw)
			continue
		}
		if strings.HasPrefix(line, "<") && strings.HasSuffix(line, ">") {
			name := strings.ToLower(strings.Trim(line, "<>"))
			switch name {
			case "ca", "cert", "key", "tls-auth", "tls-crypt":
				block, buf = name, nil
			}
			continue
		}

		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := strings.ToLower(fields[0])
		arg := func(i int) string {
			if i < len(fields) {
				return fields[i]
			}
			return ""
		}
		switch key {
		case "remote":
			// 只取第一条：VPN Gate 的配置里通常只有一条，remote-random 只是打乱。
			if c.RemoteHost == "" {
				c.RemoteHost = arg(1)
				if p, err := strconv.Atoi(arg(2)); err == nil && p > 0 {
					c.RemotePort = p
				}
			}
		case "proto":
			c.Proto = NormalizeOpenVPNProto(arg(1))
		case "cipher":
			c.Cipher = arg(1)
		case "auth":
			c.Auth = arg(1)
		case "dev":
			c.Dev = strings.ToLower(arg(1))
		case "comp-lzo":
			c.CompLZO = arg(1)
			if c.CompLZO == "" {
				c.CompLZO = "yes"
			}
		case "key-direction":
			c.KeyDirection = arg(1)
		case "auth-user-pass":
			// VPN Gate 用证书认证；这里只记录，凭据由调用方另给。
			c.Username = "vpn"
			c.Password = "vpn"
		case "ping":
			if n, err := strconv.Atoi(arg(1)); err == nil {
				c.Ping = n
			}
		case "ping-restart":
			if n, err := strconv.Atoi(arg(1)); err == nil {
				c.PingRestart = n
			}
		}
	}
	flush()

	if c.RemoteHost == "" || c.RemotePort == 0 {
		return c, errors.New("ovpn 配置里没有可用的 remote host/port")
	}
	if strings.TrimSpace(c.CA) == "" {
		return c, errors.New("ovpn 配置里没有内联 <ca>（VPN Gate 的配置都带，缺了无法校验证书）")
	}
	return c, nil
}

// clientConfig 把解析结果转成 mihomo 的 ClientConfig。
func (c OpenVPNConfig) clientConfig() (*ovpn.ClientConfig, error) {
	cfg := &ovpn.ClientConfig{
		RemoteHost:   c.RemoteHost,
		RemotePort:   uint16(c.RemotePort),
		Proto:        NormalizeOpenVPNProto(c.Proto),
		Dev:          c.Dev,
		Cipher:       c.Cipher,
		Auth:         c.Auth,
		CompLZO:      c.CompLZO,
		CA:           []byte(c.CA),
		Cert:         []byte(c.Cert),
		Key:          []byte(c.Key),
		TLSAuth:      []byte(c.TLSAuth),
		TLSCrypt:     []byte(c.TLSCrypt),
		KeyDirection: c.KeyDirection,
		Username:     c.Username,
		Password:     c.Password,
		PingInterval: time.Duration(c.Ping) * time.Second,
		PingRestart:  time.Duration(c.PingRestart) * time.Second,
	}
	if err := cfg.Prepare(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// OpenVPNTun 是服务器下发的、建系统 VPN 必须用的参数。
//
// Address 就是 PushReply 的 ifconfig 地址 —— 服务端按它回程，改成别的值必然丢包。
type OpenVPNTun struct {
	Address   string
	PrefixLen int
	Routes    []string
	DNS       []string
	MTU       int
}

// OpenVPNOptions 是一次「基础协议 + OpenVPN 节点」会话的参数。
type OpenVPNOptions struct {
	// Config 是 .ovpn 原文（含内联证书）。
	Config string
	// Label 只用于日志（节点名/国家）。
	Label string

	UnderlayProto    string
	UnderlayEndpoint string
	UnderlayPrefer   string
	// UnderlayPreferList 是「历史验证过能用」的上游端点，整体排到候选最前。
	// 见 warp.Options.PreferList：只重排不排除，失效了后面的池子照试。
	UnderlayPreferList []string
	// UnderlayOnVerified 在某个上游端点通过出口验证时回调（用于落盘复用）。
	UnderlayOnVerified func(endpoint string, bps int64)
	IPv6               bool

	// UnderlaySocks 非空 = **不用 WARP 上游**，经这个本地 SOCKS5（订阅模式的
	// mihomo mixed-port → 订阅节点）拨 OpenVPN 服务器。与电脑版「节点作前置、
	// 出口挂在节点之上」等价；只支持 TCP 节点（UDP 需要 netstack 前置）。
	UnderlaySocks string

	HandshakeTimeout time.Duration
	VerifyTimeout    time.Duration
	Budget           time.Duration
	// MinSpeedBps / SpeedTries 传给上游 Dial 的速度择优（见 warp.Options）。
	// 只给「正式连接」用：节点测速那条路（OpenUnderlayWithFallback）不设，
	// 否则每个节点都要多测一次上游吞吐。
	MinSpeedBps int64
	SpeedTries  int

	// PrepareTun 在握手成功后调用：上层用这些参数建系统 VPN 并返回 fd。
	// 这是本流程唯一需要回调 Android 的地方（VpnService.Builder 只能在 Java 侧调）。
	PrepareTun func(OpenVPNTun) (int, error)

	// SocksListen 是面向用户的本地 SOCKS5（本地代理 / 局域网共享）；空 = 不开。
	// 监听用**宿主** dial：fd 模式下它会被系统路由进 tun，也就是走这条 OpenVPN
	// 出口；仅代理模式下宿主 dial 就是直连（OpenVPN 出口本来也不支持仅代理）。
	SocksListen string

	// OnRetry 在「第一次握手失败、准备重试同一个节点」之前调用。
	//
	// 订阅模式用它换前置订阅节点：真机日志里同一个前置「优选域名-01」连续两次
	// 握手超时（`read hard reset response ... context deadline exceeded`），
	// 而出口节点只有用户钉死的那一个 —— 不换前置，重试就是白等。
	// 返回 false 表示没有别的前置可用，不再重试。
	OnRetry func() bool

	Report func(string)
}

func (o *OpenVPNOptions) report(msg string) {
	if o.Report != nil {
		o.Report(msg)
	}
}

// packetStream 是 tun 侧的最小读写接口。
//
// 真实连接用 packetFile（借用 VpnService 的 fd，不拥有、不关闭）；
// 「测延迟时顺便测速」用 gVisor netstack 设备（tunDeviceStream），这样不必为
// 测一个节点的速度而去建系统 VPN（那会把用户正在用的连接踢掉）。
type packetStream interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close() error
}

// tunDeviceStream 把 amneziawg-go 的 tun.Device（这里是 gVisor netstack）适配成
// packetStream：设备的 Read/Write 是「批量 + offset」形状，这里退化成单包。
type tunDeviceStream struct {
	dev interface {
		Read([][]byte, []int, int) (int, error)
		Write([][]byte, int) (int, error)
	}
}

func (t *tunDeviceStream) Read(p []byte) (int, error) {
	bufs := [][]byte{p}
	sizes := []int{0}
	if _, err := t.dev.Read(bufs, sizes, 0); err != nil {
		return 0, err
	}
	return sizes[0], nil
}

func (t *tunDeviceStream) Write(p []byte) (int, error) {
	return t.dev.Write([][]byte{p}, 0)
}

// Close 什么都不做：netstack 设备由调用方关闭。
func (t *tunDeviceStream) Close() error { return nil }

// openVPNLocalSurrogate 是系统 tun 默认使用的本机地址（192.0.2.0/24 = RFC 5737 的
// TEST-NET-1，任何真实网络都不会分配）。
//
// 但**不能写死**：真机日志（2026-11-10 16:40）里 192.0.2.111/32 同样被系统拒绝
// （Vpn.jniSetAddresses: Cannot set address），说明撞的不是「网段」，而是上一个
// tun 接口还没回收时残留的同一个地址。所以上层会带一串候选地址挨个试，成功之后
// 用 SetOpenVPNLocalAddr 告诉我们实际用了哪个 —— 包泵按这个地址做替换。
var ovpnLocalAddr atomic.Value // string

// SetOpenVPNLocalAddr 记录系统 tun 实际使用的本机地址（上层 establish 成功后调用）。
func SetOpenVPNLocalAddr(addr string) {
	ovpnLocalAddr.Store(addr)
}

// openVPNLocalAddrNow 返回当前 tun 的本机地址（未设置或非法时 ok=false）。
func openVPNLocalAddrNow() (netip.Addr, bool) {
	v, _ := ovpnLocalAddr.Load().(string)
	if v == "" {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(v)
	if err != nil || !a.Is4() {
		return netip.Addr{}, false
	}
	return a, true
}

// openvpnExit 是一条已经跑起来的 OpenVPN 数据面。
type openvpnExit struct {
	client *ovpn.Client
	// file 只借用 tun fd，不拥有、不关闭（关闭权在 Kotlin 的 ParcelFileDescriptor）。
	file   packetStream
	cancel context.CancelFunc
	once   sync.Once

	// detach 为 true 时 close() **不关 client**：隧道内验证那一段用的是临时
	// netstack 当 tun，验证完要把 client 原样交给接下来的正式数据面。
	// 不这样分，验证一结束就会把刚握好手的会话关掉（表现是「握手成功、
	// 建 tun 时 socket 已关闭」）。
	detach bool
	// wg 数包泵 goroutine（正式泵 4 条、隧道内验证的临时泵 3 条，见 startPump）。
	// 隧道内验证必须在起正式泵之前等到它们全部退出，否则两个读者会抢同一个
	// mux 队列（包被谁读走是不可预测的）。
	wg sync.WaitGroup

	// natTo 是节点下发的地址。tun 侧的本机地址由上层用 SetOpenVPNLocalAddr 告诉我们
	// （每次 establish 可能不同），包泵每包读一次全局值。
	// 零值 = 不做替换（测速用的 netstack 路径就是这样）。
	natTo netip.Addr

	// txBytes / rxBytes 按**物理读写方向**命名，与对外口径（tx=上传、rx=下载）
	// **正好相反**，所以 counters() 出口处必须对调：
	//
	//	txBytes += 写进 tun 的包 → 节点发给手机 = 手机**下载**
	//	rxBytes += 从 tun 读出的包 → 手机发给节点 = 手机**上传**
	//
	// 名字为什么这么反：历史遗留。这一对字段最初只给 statLine 用，那里关心的是
	// 「数据面搬了多少」，命名跟着 syscall 视图走（syscall.NetlinkRIB 的
	// TunTap{Read,Write} 字段同样是「从 tun 读 / 往 tun 写」）。对外接口是后来
	// 才接上 Session.Counters 的，交接处就漏了对调。
	//
	// 2026-11-30 真机日志把这个 bug 钉死了：「已存活 3m25s，上行 10396840 B，
	// 下行 1517181 B」——只是浏览网页，上行不可能比下行大 6.8 倍。
	// 修之前 0.2.90 的用例是靠「把字段注释写成自己期望的方向」通过的
	// （同义反复：用它自己的假设去验证它自己），所以一直绿着漏着。
	// 现在的用例改为按真实语义给字段赋值：txBytes 代表下载、rxBytes 代表上传。
	txBytes atomic.Uint64 // 写进 tun = 手机下载（从节点收下）
	rxBytes atomic.Uint64 // 从 tun 读出 = 手机上传（发往节点）

	// failReason 记录**泵为什么退出**。空 = 还活着。
	//
	// 以前三条泵全部 `defer e.close(); return`，一个字节的诊断信息都不留：
	// 用户看到的就是「日志静止、网页打不开」，而现场没有任何证据。
	// 现在把原因留在会话上，由健康守护读出来写日志并触发重连。
	failMu     sync.Mutex
	failReason string

	// startedAt 是这条数据面开始搬包的时刻，只用于给失败原因补上
	// 「活了多久」。真机日志里「连上就用一会儿断」到底是 3 秒还是 3 分钟，
	// 光看日志行时间戳只能靠人算，而这两者的根因完全不同：
	// 秒级多是握手/认证被拒或前置节点立刻掐流，分钟级才是链路被中途掐。
	startedAt time.Time
}

// setFail 记下泵的退出原因（只记第一次：几条泵会先后退出，第一条才是根因）。
func (e *openvpnExit) setFail(format string, args ...any) {
	if e == nil {
		return
	}
	e.failMu.Lock()
	if e.failReason == "" {
		e.failReason = fmt.Sprintf(format, args...)
	}
	e.failMu.Unlock()
}

// FailureReason 报告数据面是否已经死了（空 = 还活着）。
func (e *openvpnExit) FailureReason() string {
	if e == nil {
		return ""
	}
	e.failMu.Lock()
	defer e.failMu.Unlock()
	return e.failReason
}

// counters 返回 (tx, rx) = (手机上传, 手机下载)，与 Session.Counters 口径一致。
//
// **必须对调**：txBytes 累加的是「写进 tun」＝手机下载，rxBytes 累加的是
// 「从 tun 读出」＝手机上传。字段名跟着 syscall 视图走（从 tun 读 / 往 tun 写），
// 与对外口径正好相反，交接处漏了这一次对调。
//
// 这段历史必须记住，否则会反复改错：0.2.90 曾经把字段注释改成「txBytes = 从 tun
// 读出」，让**注释和代码自洽** —— 但代码本身就是错的，注释一改，那个用自己假设
// 验证自己的用例就绿了，bug 原样留在真机上。
//
// 真正的判据只有真机数据：浏览网页时下行必须远大于上行。
func (e *openvpnExit) counters() (tx, rx uint64) {
	return e.rxBytes.Load(), e.txBytes.Load()
}

func (e *openvpnExit) close() {
	if e == nil {
		return
	}
	e.once.Do(func() {
		if e.cancel != nil {
			e.cancel()
		}
		if e.client != nil && !e.detach {
			_ = e.client.Close()
		}
		if e.file != nil {
			_ = e.file.Close()
		}
	})
}

// stopTemp 停掉「临时 netstack」那条泵，并把 client 留给调用方。
//
// 顺序不能换：先关 tun 设备（让卡在 Read 的 goroutine 立刻返回），再 close()
// （cancel + 关本地流），最后等全部 goroutine 退出。少最后一步，正式泵
// 就会和临时泵同时读 mux，包会被随机分掉一半。
//
// detach 泵的条数必须与 startPump 里 wg.Add 的数量一致（3 条：上行、下行、
// 保活，不装静默看门狗），否则这里的 Wait 会永久阻塞。
func (e *openvpnExit) stopTemp(dev interface{ Close() error }) {
	if e == nil {
		return
	}
	if dev != nil {
		_ = dev.Close()
	}
	e.close()
	e.wg.Wait()
}

// statLine 是「这条泵到底搬了多少字节」的一行摘要。
//
// 出口验证失败时必须带上它：本机发包 0 B 说明内核根本没把包送进 tun（路由/
// 排除自身的问题），有上行没下行才是节点或隧道的问题 —— 这两种在旧日志里
// 长得一模一样，全靠后面这一行区分。
//
// counters() 现在返回的是 (上传, 下载)，所以这里直接按语义取，不用再对调。
func (e *openvpnExit) statLine() string {
	up, down := e.counters()
	return fmt.Sprintf("本机发包 %d B，节点回包 %d B", up, down)
}

// diagLine 给出这条数据面的现场摘要：活了多久、搬了多少字节、多久没收到包。
//
// 为什么必须带：真机日志里所有失败路径原来只写一个错误值（EOF / ErrClosed），
// 而「连上就用一会儿断」在不同的存活时长下根因完全不同，只靠日志行的时间戳
// 让人自己相减，排查时几乎必然走弯路（这个 EOF 已经被误读成「写不出去」过）。
//
// 任何一项取不到都退化成占位符，绝不返回空串、也不因为 nil 指针 panic：
// 这条路径本身就在故障处理里，诊断代码自己再崩就什么证据都没了。
func (e *openvpnExit) diagLine() string {
	if e == nil {
		return "无诊断信息"
	}
	alive := "未知"
	if !e.startedAt.IsZero() {
		alive = time.Since(e.startedAt).Truncate(time.Second).String()
	}
	up, down := e.counters()
	silent := "未知"
	if e.client != nil {
		silent = e.client.SinceReceive().Truncate(time.Second).String()
	}
	return fmt.Sprintf("已存活 %s，上行 %d B，下行 %d B，距上次收到包 %s",
		alive, up, down, silent)
}

// startPump 在 tun fd 与 OpenVPN 客户端之间双向搬运 IP 包。
//
// ctx 用**会话级**的 background context，不能用这次 Connect 的 ctx：Connect
// 成功后引擎会把那个 ctx cancel 掉，泵会立刻退出（表现是「连上就断」）。
func (e *openvpnExit) startPump(ctx context.Context) {
	pumpCtx, cancel := context.WithCancel(ctx)
	e.cancel = cancel
	if e.startedAt.IsZero() {
		e.startedAt = time.Now()
	}
	// 4 条：上行、下行、保活 ping、对端静默看门狗。
	// detach（隧道内验证的临时泵）只跑 3 条：它活在一个 8s 预算里，由验证
	// 自己超时收尾，不需要第二条判死线；而且它的 close 会把 client 留着交给
	// 正式泵（见 openvpnExit.detach），不能让看门狗在里面先把它判死。
	pumps := 4
	if e.detach {
		pumps = 3
	}
	e.wg.Add(pumps)

	go func() {
		defer e.wg.Done()
		defer e.close()
		buf := make([]byte, 65535)
		for {
			n, err := e.file.Read(buf)
			if n > 0 {
				e.rxBytes.Add(uint64(n))
				pkt := buf[:n]
				// tun 上的源地址是本机保留地址，节点只认它下发的那个 → 出去时换掉。
				if e.natTo.IsValid() {
					if local, ok := openVPNLocalAddrNow(); ok {
						rewriteIPv4Addr(pkt, true, local, e.natTo)
					}
				}
				// 出方向 SYN：把通告给对端的 MSS 钳到封装后的安全值，否则对端
				// 会按 1460 发大包，经 WARP 封装后被丢 —— 网页加载失败的根因。
				clampTCPMSS(pkt, openVPNMSS)
				if werr := e.client.WriteIPPacket(pumpCtx, pkt); werr != nil {
					// **措辞要点**：PacketMux.write 一开头就 `currentError()`，
					// 命中时返回的是**已经存下来的 closeErr** —— 而 closeErr 只能由
					// 唯一的物理读者 Run() 在 io.ReadFull 失败时写入（mux.go 的
					// Run 已把来源标成「物理读侧先失败」）。
					// 所以在这个位置看到 EOF / ErrClosed，绝大多数情况是
					// **读侧先死**（对端或本机 mihomo 关掉了这条 TCP 流），
					// 而不是「我们写不出去」。写「上行写进节点失败」会把人往
					// SOCKS 出口/订阅节点质量上引，方向就错了。
					//
					// 附上三项现场数据：活了多久 / 搬了多少字节 / 多久没收到包。
					// 这三项一次就能把根因分开：
					//   - 活了 2 秒、几乎零字节 → 认证/会话冲突，节点立刻关旧会话
					//   - 活了 30 秒、上行远大于下行 → 前置节点单向掐流
					//   - 活了很久、刚静默 60 秒 → 链路空闲被中间设备回收
					e.setFail("与节点的连接已被对端关闭（读侧先出错，mux 已停：%v；%s）",
						werr, e.diagLine())
					return
				}
			}
			if err != nil {
				// 读 tun 出错 = 系统 VPN 那头没了（用户断开 / 系统回收 fd）。
				// 这条路径以前完全静默，现在说清楚是哪一端先断的。
				e.setFail("系统 tun 读失败（%v）", err)
				return
			}
			if pumpCtx.Err() != nil {
				e.setFail("上行泵被取消")
				return
			}
		}
	}()

	go func() {
		defer e.wg.Done()
		defer e.close()
		for {
			pkt, err := e.client.ReadIPPacket(pumpCtx)
			if err != nil {
				// **这里就是「用一会儿就断网、日志静止」的落点**：对端被掐时
				// mux 返回错误（或永久阻塞，由下面的静默看门狗兜住）。
				// 同样带上现场数据，和上行那条路径的口径保持一致。
				e.setFail("从节点读包失败（%v；%s）", err, e.diagLine())
				return
			}
			// 节点发回来的目的地址是它下发的那个 → 换回 tun 上的本机地址，
			// 否则内核没有这张网卡、包会被直接丢掉（表现是「连上了、什么都打不开」）。
			if e.natTo.IsValid() {
				if local, ok := openVPNLocalAddrNow(); ok {
					rewriteIPv4Addr(pkt, false, e.natTo, local)
				}
			}
			// 入方向 SYN-ACK：对端通告的 MSS 同样要钳，否则本机按 1460 发包，
			// 超过 tun MTU 1160 后整包被丢（上传/POST/TLS 握手尤其明显）。
			clampTCPMSS(pkt, openVPNMSS)
			if _, werr := e.file.Write(pkt); werr != nil {
				e.setFail("写回系统 tun 失败（%v）", werr)
				return
			}
			e.txBytes.Add(uint64(len(pkt)))
		}
	}()

	// 保活：空闲超过 openvpnKeepalive 就发一个 ping。服务端也会发，但我们这边
	// 的 NAT 映射是「发出去」才刷新的，只靠收包不够。
	go func() {
		defer e.wg.Done()
		defer e.close()
		t := time.NewTicker(openvpnKeepalive)
		defer t.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-t.C:
				if e.client.SinceSend() >= openvpnKeepalive {
					if err := e.client.WritePing(pumpCtx); err != nil {
						e.setFail("保活 ping 发送失败（%v）", err)
						return
					}
				}
			}
		}
	}()

	// **对端静默看门狗**（2026-11-29）。
	//
	// 上面三条泵只能发现「返回了错误」。真实断流里最常见的是对端不再回包、
	// 而本地 socket 既不报错也不关闭：ReadIPPacket 永远阻塞在 mux 上，
	// 保活 ping 写进内核 socket 也照样"成功"（数据进了黑洞）。
	// 于是泵全活着、日志静止、计数器不涨 —— 正是用户看到的
	// 「首页上下行 0、日志挺在那里不动」。
	//
	// 客户端自带 SinceReceive() 但**全项目没有任何调用点**，OpenVPN 协议里
	// 本该由 ping-restart 干的活在这里是空的。这个 goroutine 就是补上它：
	// 连续 openvpnSilentLimit 收不到任何包就判死，主动 close 让阻塞的读
	// 立刻返回，再由健康守护完成重连。
	//
	// **必须用 client.SinceReceive()，不能用 lastRecvNano**：ReadIPPacket 内部
	// 会把对端的保活 ping 吃掉（`if IsPingPacket(plain) { continue }`），
	// 我们拿到的时间永远停在最后一次**真实数据**上。用户挂着 VPN 不操作时
	// 服务器只发 ping，用 lastRecvNano 会把一条完全健康的隧道判死。
	// client.markReceive() 在丢掉 ping 之前就执行了，所以 SinceReceive 包含
	// 保活应答 —— 它才等价于 OpenVPN 自己的 ping-restart。
	//
	// detach（隧道内验证的临时泵）不装这条看门狗：它只跑一个 8s 预算，
	// 由验证自己超时收尾，多一条判死线只会和 stopTemp 抢着关 client。
	if e.detach {
		return
	}
	go func() {
		defer e.wg.Done()
		defer e.close()
		t := time.NewTicker(openvpnKeepalive)
		defer t.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-t.C:
				idle := e.client.SinceReceive()
				if idle >= openvpnSilentLimit {
					e.setFail("对端已静默 %s（保活仍在发送但收不到任何包，含 ping 应答），判定隧道已死",
						idle.Truncate(time.Second))
					return
				}
			}
		}
	}()
}

// openvpnInBandVerify 是隧道内验证的预算。
//
// 两个 IP 字面量端点、各 1.25s（fetchReason 内部对半切），最坏 2.5s；
// 给 6s 是为了覆盖「节点刚握完手、TCP 还没热」的那一两秒 —— 真机日志里
// openvpnInBandVerify 是隧道内验证的总上限。先跑直连 IP trace（1–2s），没拿到 IP 再
// 走预解析 Cloudflare IP / HTTPS 兜底，8s 足够覆盖两条路径且不拖慢失败切换。
const openvpnInBandVerify = 8 * time.Second

func verifyOpenVPNInBand(
	ctx context.Context, client *ovpn.Client, push *ovpn.PushReply, timeout time.Duration,
) (ip, country string, ok bool, reason string) {
	if client == nil {
		return "", "", false, "OpenVPN 客户端为空（内部错误）"
	}
	tun := openVPNTunFromPush(push)
	addr, err := netip.ParseAddr(tun.Address)
	if err != nil || !addr.Is4() {
		return "", "", false, "服务器没有下发可用的 IPv4 ifconfig 地址"
	}
	if timeout <= 0 || timeout > openvpnInBandVerify {
		timeout = openvpnInBandVerify
	}
	dev, stack, err := newIPStack([]netip.Addr{addr}, tun.MTU)
	if err != nil {
		return "", "", false, "建验证网络栈失败：" + err.Error()
	}
	// detach：这条泵结束时只停自己，不关 client。
	ex := &openvpnExit{client: client, file: &tunDeviceStream{dev: dev}, detach: true}
	ex.startPump(context.Background())
	// 无论成功失败都必须把临时泵收干净：它和正式泵共用 client 的读队列，
	// 留一个活着的读者会把正式会话的包抢走一半（表现是「连上了、速度只有一半」）。
	defer ex.stopTemp(dev)

	vctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, why, got := stack.fetchReason(vctx, timeout)
	if body != "" {
		ip, country = parseExitIPCountry(body)
		if ip != "" {
			return ip, country, true, ""
		}
	}
	// 1.1.1.1/1.0.0.1 trace 可能返回 403/非 trace 内容或单流超时，但节点其实能正常走
	// speed.cloudflare.com / www.cloudflare.com（测速已验证同一节点能跑通 HTTPS）。
	// 这里走预解析宿主 Cloudflare IP + SNI 与通用出口 API 兜底，不靠节点 UDP:53 DNS。
	if fip, fcc, fok := stack.fetchHTTPSFallback(vctx, lookupProbeSpeedIP()); fok {
		return fip, fcc, true, ""
	}
	if !got {
		if why == "" {
			why = "隧道内请求失败"
		}
		return "", "", false, why
	}
	// TCP 已连通（或有非 trace 响应），再用 1 条小流验证节点确实在转发 HTTPS 载荷。
	if smallBps := measureSmallTransferBps(vctx, stack); smallBps > 0 {
		return "", "", true, "隧道内 HTTPS 已通（出口信息待异步补齐）"
	}
	return "", "", false, "验证端点无可用出口响应且测速载荷未返回数据"
}

func measureSmallTransferBps(ctx context.Context, stack *ipStack) int64 {
	if stack == nil || stack.tnet == nil {
		return 0
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	ip := lookupProbeSpeedIP()
	open := func(dctx context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(probeSpeedHost, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		return stack.tnet.DialContext(dctx, "tcp", addr)
	}
	bps, _ := speedProbeViaTO(reqCtx, open, probeSpeedHost, 1,
		250*time.Millisecond, 600*time.Millisecond, 2500*time.Millisecond)
	return bps
}

// DialOpenVPN 建「基础协议（WARP）→ OpenVPN 节点」的出口。
//
// 返回的 Session 已经把系统 tun fd 接管（Session.Close 会关掉它，系统 VPN 随之消失）。
func DialOpenVPN(ctx context.Context, o OpenVPNOptions) (*Session, error) {
	if strings.TrimSpace(o.Config) == "" {
		return nil, errors.New("缺少 OpenVPN 节点配置")
	}
	if o.PrepareTun == nil {
		return nil, errors.New("缺少建 tun 的回调（Android 侧必须先装好 TunProvider）")
	}
	if o.UnderlayProto == "" {
		o.UnderlayProto = protoAWG
	}
	if o.Budget <= 0 {
		o.Budget = 60 * time.Second
	}

	cfgText, err := ParseOpenVPNConfig(o.Config)
	if err != nil {
		return nil, err
	}
	clientCfg, err := cfgText.clientConfig()
	if err != nil {
		return nil, fmt.Errorf("ovpn 配置不受支持: %w", err)
	}
	nodeAddr := net.JoinHostPort(cfgText.RemoteHost, strconv.Itoa(cfgText.RemotePort))
	o.report(fmt.Sprintf("OpenVPN 节点 %s（%s/%s）", nodeAddr, cfgText.Proto, firstNonEmpty(cfgText.Cipher, "默认加密")))

	// ①② 上游只有一条：先进 WARP，再从隧道里拨节点。
	//
	// 曾经有过「宿主 socket 直连节点」的模式（理论上更快，因为它省掉了 WARP 和
	// gVisor 用户态 TCP），但 2026-10-22 真机实测：这条网络里直连节点的 TCP
	// 全部 i/o timeout，连接失败**全部**由它引入，而直连成功的那几个也过不了数据。
	// 所以整条直连分支（含设置里的「连节点方式」）在 0.2.3 移除，不再作为选项。
	under, client, push, err := dialOpenVPNUpstream(ctx, o, cfgText, clientCfg, nodeAddr)
	if err != nil {
		// 同一节点重试一次；直连失败且无外部 SOCKS 载体时允许切换到可用的备选 WARP 协议
		// （例如 awg 被限流/阻断时切到 masque），避免死盯同一条坏上游。
		o.report(fmt.Sprintf("节点 %s 第一次握手失败（%v），换路重试一次…", nodeAddr, err))
		retryOpts := o
		if strings.TrimSpace(o.UnderlaySocks) == "" {
			retryOpts.UnderlayPrefer = ""
			under, client, push, err = dialOpenVPNUpstreamWithFallback(ctx, retryOpts, cfgText, clientCfg, nodeAddr, o.UnderlayProto)
		} else {
			// 订阅模式：前置是订阅节点。先换一个前置再重试同一个出口节点 ——
			// 用同一个死前置重试，结果只会一样（真机日志里连续两次 4s 超时）。
			if o.OnRetry != nil && !o.OnRetry() {
				o.report("没有别的订阅前置节点可换，重试同一个前置")
			}
			under, client, push, err = dialOpenVPNUpstream(ctx, retryOpts, cfgText, clientCfg, nodeAddr)
		}
		if err != nil {
			return nil, fmt.Errorf("连接 OpenVPN 节点 %s 失败：%w", nodeAddr, err)
		}
	}
	// ok 只在真正把会话交出去之后置位；中途任何 return 都要把上游隧道关掉，
	// 否则一条 netstack 隧道会留在后台空转（系统看不到，日志里也看不出来）。
	ok := false
	defer func() {
		if !ok && under != nil {
			under.Close()
		}
	}()

	// ③ 隧道内先验一遍数据面（**不依赖系统路由**）。
	//
	// 这一步是 0.2.76 的核心改动。原先只有「establish 之后用一次宿主栈 HTTPS 验证」
	// 这一道：它要求「App 自己的流量被系统路由进新 tun」。0.2.74 给建 tun 加了
	// excludeSelf 之后这个前提就不成立了 —— 进程被 addDisallowedApplication 排除，
	// 那条请求走物理网卡直连，墙内 1.1.1.1 直连必超时，于是**每个节点**（包括用户
	// 钉死的固定节点）都被判成「没有真正转发流量」，日志就是：
	//
	//	[tunnel] 出口验证未通过（3 轮：Get "https://1.1.1.1/cdn-cgi/trace": context deadline exceeded）
	//
	// 现在改成先在这里证明节点在转发 IP 包：临时起一个 gVisor netstack 当 tun
	// （设备地址 = 服务器下发的 ifconfig），把刚握好手的 client 接上去拨一次
	// IP 字面量 trace。这条路径就是测速用的那条，真机实测 13 个韩国节点
	// 都有几百 KB/s ~ 7 MB/s，不存在「代码没跑通过」的风险。
	tun := openVPNTunFromPush(push)
	vip, vcountry, vok, vwhy := verifyOpenVPNInBand(ctx, client, push, o.VerifyTimeout)
	if !vok {
		o.report(fmt.Sprintf("节点 %s 隧道内验证没通过（%s），换下一个", nodeAddr, vwhy))
		_ = client.Close()
		return nil, fmt.Errorf("OpenVPN 节点 %s 握手成功但没有转发流量（%s）", nodeAddr, vwhy)
	}
	o.report(fmt.Sprintf("隧道内验证通过：出口 %s (%s)（不经系统路由，节点确实在转发 IP 包）", vip, vcountry))

	// ④ 建系统 VPN：地址必须用服务器下发的那个。
	o.report(fmt.Sprintf("OpenVPN 已握手，下发地址 %s/%d（peer-id %d），建立系统 VPN…",
		tun.Address, tun.PrefixLen, push.PeerID))
	tunCtx, tunCancel := context.WithTimeout(ctx, openvpnTunWait)
	fdCh := make(chan struct {
		fd  int
		err error
	}, 1)
	go func() {
		fd, perr := o.PrepareTun(tun)
		fdCh <- struct {
			fd  int
			err error
		}{fd, perr}
	}()
	var fd int
	select {
	case r := <-fdCh:
		fd, err = r.fd, r.err
	case <-tunCtx.Done():
		err = fmt.Errorf("建系统 VPN 超时（%s）", openvpnTunWait)
	}
	tunCancel()
	if err != nil || fd <= 0 {
		_ = client.Close()
		if err == nil {
			err = fmt.Errorf("建系统 VPN 失败（fd=%d）", fd)
		}
		return nil, err
	}

	// ⑤ 起泵。
	//
	// fd 归 Kotlin 的 ParcelFileDescriptor 所有，这里只借用（见 pktfile_android.go
	// 的 fdsan 记录）。以前是 os.NewFile + file.Close，Go 关一次、Java 侧对象还
	// 认为自己是 owner —— 换点几次后必然撞上 fdsan abort（真机 SIGABRT 闪退）。
	f := newPacketFile(fd)
	ex := &openvpnExit{client: client, file: f}
	// 一对一地址替换（见 iprewrite.go）：系统 tun 上放的是本机保留地址（由上层
	// 挑，成功后 SetOpenVPNLocalAddr 告诉我们），而节点认的是它下发的地址。
	// 出去的包换成下发的，回来的包换回来。
	localAddr, haveLocal := openVPNLocalAddrNow()
	if peer, peerErr := netip.ParseAddr(tun.Address); peerErr == nil {
		ex.natTo = peer
	}
	if !haveLocal || !ex.natTo.IsValid() {
		// 没有本机地址就换不了源地址，节点会把每一个包都丢掉 —— 那正是
		// 「握手成功、什么都打不开」。这只能是内部错误（Kotlin 侧每次
		// establish 成功都会 setOpenVPNLocalAddr），必须在建泵前就报出来，
		// 而不是交出一条「已连接、零流量」的会话。
		ex.close()
		return nil, fmt.Errorf("数据面缺少 tun 本机地址（上层未上报）：无法做地址替换，节点会丢弃全部数据包")
	}
	o.report(fmt.Sprintf("数据面地址替换：tun %s ↔ 节点 %s（节点侧看到的仍是它分配的地址）",
		localAddr, tun.Address))
	ex.startPump(context.Background())

	sess := under
	sess.ovpn = ex
	sess.tunFD = fd

	// 本地代理 / 局域网共享：监听不在隧道里（TCP 监听是宿主的事），拨号由
	// socksPath 决定 —— fd 模式下宿主 dial 会被系统路由进 tun，正好走这条节点。
	if o.SocksListen != "" {
		if !sess.startSocksAt(ctx, o.SocksListen, o.report, nil, false) {
			o.report("注意：节点已连接，但本地代理端口没起来（局域网共享不可用）")
		}
	}

	// ⑥ 端到端复核：只有当「宿主栈的普通 dial 真的会进隧道」时才有意义。
	//
	// 节点在转发流量（③ 已证明）之后，剩下可能坏掉的只有这一层：系统 tun 的路由、
	// 包泵、地址替换。这次请求走的就是用户手机真实走的那条路，所以它同时证明了
	// 这四件事。反过来，进程被排除 / 分流规则没覆盖验证端点时，这条请求是直连 ——
	// 直连成功会把「本机 IP」当成出口 IP（假阳性），直连失败会把好节点判死
	// （假阴性，0.2.75 的真机日志就是这种）。所以先用源地址把这件事问清楚。
	verify := o.VerifyTimeout
	if verify < 12*time.Second {
		verify = 12 * time.Second
	}
	ip, country := vip, vcountry
	switch {
	case !hostStackInTun(localAddr):
		o.report(fmt.Sprintf(
			"注意：宿主栈没被路由进隧道（发往 %s 的源地址是 %s，tun 是 %s）——"+
				"进程被 VpnService 排除或分流规则没覆盖验证端点，本次跳过端到端复核；"+
				"出口信息以隧道内验证为准", routeProbeEndpoint, hostRouteSourceString(), localAddr))
	default:
		hip, hcountry, passed := probeExitViaTun(ctx, verify, o.Report)
		if !passed {
			o.report(fmt.Sprintf("端到端复核失败（%s），断开这个节点", ex.statLine()))
			ex.close()
			sess.ovpn = nil
			sess.tunFD = 0
			// ok 保持 false：让 defer 把上游隧道也关掉，不留后台空转的 netstack。
			return nil, fmt.Errorf(
				"OpenVPN 已连接但端到端复核失败（节点 %s 的包没走通系统 tun；%s）",
				nodeAddr, ex.statLine())
		}
		if hip != "" {
			ip, country = hip, hcountry
		}
	}
	if ip == "" && country == "" {
		o.report("警告：出口信息解析为空，但数据面已验证（界面会显示「获取中」）")
	} else {
		o.report(fmt.Sprintf("OpenVPN 出口 %s (%s)", ip, country))
	}
	sess.ExitIP, sess.Country = ip, country
	rememberUnderlayProto(under.UnderlayProto)
	ok = true
	return sess, nil
}

// lastGoodUnderlay 记住「上一次真正建成上游的协议」，下一轮优先考虑它。
//
// 为什么值得记（2026-11-25 真机，两份日志都有）：
//
//	[vpngate] awg 上游失败：在 30s 内没有找到可用端点 …
//	[vpngate] awg 上游不通，改用 masque 成功
//	[probe]  awg 失败 60s → wg 失败 20s → masque 成功
//
// 同一条网络、同一分钟内，masque 次次都能建起来，但下一轮（刷新节点 / 测速 /
// Psiphon 上游 / OpenVPN 上游）又从 awg 开始，每次都白烧 60s+20s。
// 用户看到的就是「什么都很慢」。记住上次成功的协议，把 80s 变成 ~2s。
var lastGoodUnderlay atomic.Value // string

// lastFastProtoFail 是「wg/awg 这类快协议最近一次失败的时刻」。
//
// **这是 2026-11-29 真机「WARP 模式只有几十 KB/s」的根因修正。**
//
// 原先只用 lastGoodUnderlay 一个变量：谁最后建成了就永远排第一。于是出现过
// 一次「awg 被封、masque 通了」之后，masque 就被钉死在第一顺位，之后每一轮都先试
// 它，wg/awg 再没机会上。用户网络里这两类协议差一个数量级 —— 同一个韩国节点：
//
//	订阅模式（不经 WARP）     ≈19059 KB/s
//	WARP 模式（masque 前置）  ≈90 KB/s
//
// 日志里那句话就是证据：`上游协议：上次 masque 成功，本轮先试它`。
//
// 所以「上次成功」不等于「下次优先」：masque/masque-h2 是**用户态 HTTP/3**，
// 天生比内核态 WireGuard 慢，它的定位是逃生通道（wg/awg 被封时唯一能过的路）。
// 只有当快协议**刚刚**失败过（见 fastProtoFailedWindow）才该让它先上，
// 省掉那 60s+20s；过了这个窗口必须重新试快协议 —— 用户可能已经换了
// Wi-Fi / 换了运营商。
var lastFastProtoFail atomic.Value // time.Time

// fastProtoFailedWindow 是「快协议失败」记忆的有效期。
//
// 太短：刚失败完下一轮又白烧 60s+20s。
// 太长：换了网络还一直不试 wg/awg，等于永久降级到 masque（就是本次的 bug）。
//
// 定 5 分钟：够覆盖「刷新节点 / 测速 / 连接」这一串连续操作（它们通常在一两分钟
// 内跑完），又不至于让用户在被封的那一小段时间之后还长跑 masque —— 用户实测
// masque 比 wg/awg 慢一个数量级，30 分钟挂在 masque 上是不可接受的。
const fastProtoFailedWindow = 5 * time.Minute

func rememberUnderlayProto(proto string) {
	if proto != "" {
		lastGoodUnderlay.Store(proto)
	}
}

// rememberFastProtoFail 记下「wg/awg 刚刚失败」，供 orderUnderlayProtos 决策。
func rememberFastProtoFail() {
	lastFastProtoFail.Store(time.Now())
}

// fastProtoFailedRecently 报告 failedAt 是否落在有效窗口内。
//
// 抽成纯函数是为了能单测：窗口边界直接决定「下次先试谁」。
func fastProtoFailedRecently(failedAt, now time.Time) bool {
	if failedAt.IsZero() {
		return false
	}
	return now.Sub(failedAt) < fastProtoFailedWindow
}

// rememberUnderlayHint 返回「下次优先试哪个协议」（空 = 没有记忆）。
func rememberUnderlayHint() string {
	if v, ok := lastGoodUnderlay.Load().(string); ok {
		return v
	}
	return ""
}

// fastFailedNow 报告「wg/awg 是否刚刚失败过」（见 fastProtoFailedWindow）。
func fastFailedNow() bool {
	v, _ := lastFastProtoFail.Load().(time.Time)
	return fastProtoFailedRecently(v, time.Now())
}

// isFastProto 报告 p 是不是内核态 WireGuard 系（wg / awg）。
//
// 这两条是「快协议」：加解密在内核/接近内核的路径上，单流吞吐远高于
// 用户态 HTTP/3 的 masque。用户实测同一节点两者差一个数量级。
func isFastProto(p string) bool {
	return p == protoWG || p == protoAWG
}

// orderUnderlayProtos 决定「本轮按什么顺序试上游协议」。
//
// 规则（2026-11-29 真机）：快协议（wg/awg）默认优先，masque 只在两种情况下
// 抢到第一位 ——
//
//	① hint 是 masque 且快协议**刚刚**失败过（窗口内），这时先试它省时间；
//	② 用户显式选了 masque（pref 就是它）。
//
// 其余情况一律把快协议放前面：它是这条链路上唯一能给到几十兆的传输，
// masque 只保留在回退位，不能因为「上次它成功了」就长期占坑。
//
// 返回的列表**永远包含四个协议**且无重复：任何一个都可能是唯一能过的那条路。
//
// **0.2.107 起默认只返回用户选定的那一个**（见 proto_strict.go）。用户明确要求
// 「选哪个协议，出口就必须用哪个协议做前置」，所以这里的「多协议排序」只在
// XEHN_ALLOW_PROTO_FALLBACK=1 的对照实验里生效。
func orderUnderlayProtos(pref, hint string, fastFailed bool) []string {
	if !protoFallbackAllowed() {
		return onlyProto(pref)
	}
	return buildUnderlayProtoOrder(pref, hint, fastFailed)
}

// orderFetchProtos 专为「刷新节点列表」这类引导抓取使用：不改变用户正式连接时的
// orderUnderlayProtos 严格单协议约束，但允许目录抓取在 awg 数据面不可用时自动尝试
// wg → masque → masque-h2，避免把整个节点列表刷新卡死在单一传输上。
func orderFetchProtos(pref, hint string, fastFailed bool) []string {
	return buildUnderlayProtoOrder(pref, hint, fastFailed)
}

func buildUnderlayProtoOrder(pref, hint string, fastFailed bool) []string {
	if pref == "" {
		pref = protoAWG
	}
	out := make([]string, 0, 4)
	add := func(p string) {
		if p == "" {
			return
		}
		for _, x := range out {
			if x == p {
				return
			}
		}
		out = append(out, p)
	}

	// masque 系只有在「用户点名」或「快协议刚趴下」时才排第一位。
	masqueFirst := isMasqueProto(pref) ||
		(isMasqueProto(hint) && isFastProto(pref) && fastFailed)

	if masqueFirst {
		add(hint)
		add(pref)
	}

	add(pref)
	// hint 只在它确实是快协议时提前 —— masque 的 hint 在这里被忽略，
	// 它已经由上面的 masqueFirst 分支处理过了。
	if isFastProto(hint) {
		add(hint)
	}
	add(protoAWG)
	add(protoWG)
	add(protoMASQUE)
	// masque-h2 走 TCP/443：运营商整体封 UDP 时，只有它有机会通。
	add(protoMASQUEH2)
	return out
}

// OpenUnderlay 起一条「只当外层载体」的 WARP 隧道（系统 tun fd 不参与）。
//
// 单独抽出来是因为「真延迟测试」要复用同一条上游去握手几十个节点：
// 每测一个节点就重拨一次 WARP（28 个端点 × 60s 预算）既慢又没必要 ——
// 一条上游本来就是纯用户态 netstack，谁都能往上拨。
//
// 调用方负责 Close 返回的 Session。
func OpenUnderlay(ctx context.Context, o OpenVPNOptions) (*Session, error) {
	if o.UnderlayProto == "" {
		o.UnderlayProto = protoAWG
	}
	// 独占「把全局 tunFD 清 0」的窗口：并发的刷新/测速/另一条连接会把恢复值
	// 写成过期 fd，导致本轮 netstack 被接进一条已关闭的隧道。
	release, err := enterUnderlay(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	savedTunFD := tunFD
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
		MinSpeedBps:      o.MinSpeedBps,
		SpeedTries:       o.SpeedTries,
		NoHedge:          true,
		Report:           o.Report,
	})
	tunFD = savedTunFD
	if err != nil {
		return nil, fmt.Errorf("WARP 上游（%s）建立失败: %w", o.UnderlayProto, err)
	}
	if sess.tn.stack() == nil {
		sess.Close()
		return nil, errors.New("上游没有 netstack，OpenVPN 外层连接无处可拨（内部错误）")
	}
	sess.UnderlayProto = o.UnderlayProto
	o.report(fmt.Sprintf("上游就绪（%s 出口 %s），经 WARP 拨节点…", o.UnderlayProto, sess.ExitIP))
	return sess, nil
}

// OpenUnderlayWithFallback 给「真握手测速」用的上游，带协议回退。
//
// 此前测速只试 awg 一种（engine.go 传 proto=""），失败就整批报
// `WARP 上游（awg）建立失败`，于是 38 个节点一个都测不了；同一时刻「刷新节点」
// 却能靠 awg → wg → masque 回退成功（真机日志 2026-11-14）。测速和刷新面对的是
// 同一条网络，没有理由只有一边能换路。
//
// 整个上游阶段封顶 120s：够把 4 个协议都试一遍（awg 常要耗满 60s，masque
// 往往是第 3 个才通），又不至于吃掉节点测试的时间。外层 ctx 仍是总闸门，
// 按节点数动态计算（见 Engine.TestOpenVPNNodes）。
func OpenUnderlayWithFallback(ctx context.Context, o OpenVPNOptions) (*Session, error) {
	if o.UnderlayProto == "" {
		o.UnderlayProto = protoAWG
	}
	protos := orderUnderlayProtos(o.UnderlayProto, rememberUnderlayHint(), fastFailedNow())
	// 快协议刚失败过、而 hint 是 masque 时，orderUnderlayProtos 已经把 masque
	// 排到第一位了（省掉白烧的 60s+20s）。这里只把决策结果说清楚。
	if len(protos) > 0 && isMasqueProto(protos[0]) && isFastProto(o.UnderlayProto) {
		o.report(fmt.Sprintf("上游协议：%s 刚失败过，这轮先试 %s（省时间，稍后会再试 %s）",
			o.UnderlayProto, protos[0], o.UnderlayProto))
	}
	const upstreamCap = 120 * time.Second
	started := time.Now()
	var lastErr error
	for i, proto := range protos {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		left := upstreamCap - time.Since(started)
		if left < 10*time.Second {
			if lastErr == nil {
				lastErr = errors.New("上游预算用尽")
			}
			o.report("测速上游预算用尽，不再换协议（把时间留给节点测试）")
			break
		}
		attempt := o
		attempt.UnderlayProto = proto
		budget := o.Budget
		if i > 0 {
			// 优选端点是按首选协议记住的，换协议后不一定适用；让 Dial 自己按
			// 新协议取上次成功的端点。换协议只是换条路，给 20s 足够。
			attempt.UnderlayPrefer = ""
			budget = 20 * time.Second
			o.report(fmt.Sprintf("测速上游换 %s 再试一次…", proto))
		}
		if budget > left {
			budget = left
		}
		attempt.Budget = budget
		sess, err := OpenUnderlay(ctx, attempt)
		if err == nil {
			rememberUnderlayProto(attempt.UnderlayProto)
			if i > 0 {
				o.report(fmt.Sprintf("测速上游改用 %s 成功", proto))
			}
			return sess, nil
		}
		lastErr = err
		o.report(fmt.Sprintf("测速上游 %s 失败：%v", proto, err))
		// 快协议失败要记时刻：下一轮据此决定「先试 masque 省时间」还是
		// 「回来再试 wg/awg」（见 orderUnderlayProtos）。
		if isFastProto(proto) {
			rememberFastProtoFail()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的上游协议")
	}
	return nil, lastErr
}

// ProbeOpenVPNHandshake 只做「经已有上游拨节点 + OpenVPN 握手」，返回握手耗时。
//
// 与 DialOpenVPN 的区别只有一个：**握手成功后立刻关掉，不建系统 tun、不验证数据面**。
// 这正是「延迟」两个字的正确含义 —— 列表里原来那个延迟是同域名 TCP 连接时间，
// 跟这个节点能不能握手、握手多久几乎没有关系（2026-11-01 实测：显示 193~214ms 的
// 美国节点三个全死）。
//
// 注意它证明不了「能转发流量」：握手成功但一个字节都不转的节点在 VPN Gate 上很常见，
// 所以这只是**筛掉死的**，真正能不能用还得靠连接时的出口验证。
func ProbeOpenVPNHandshake(ctx context.Context, under *Session, configText string, timeout time.Duration) (time.Duration, error) {
	client, _, elapsed, err := probeOpenVPNHandshake(ctx, under, configText, timeout)
	if client != nil {
		_ = client.Close()
	}
	return elapsed, err
}

// ProbeOpenVPNSpeed 在握手之后，经**同一个节点**真下载一小段，返回
// (握手耗时, 字节/秒, error)。
//
// bps == 0 且 err == nil 表示「握手成功但测不出速度」（节点慢、测速端点不可达）：
// 这种情况**不要判节点失败** —— 没有证据说明它不能用，界面显示「握手成功 ·
// 速度未测」即可，和连接时 measureExitBps 的取舍一致。
//
// 数据面用进程内 gVisor netstack 当 tun：OpenVPN 的包泵往它写，HTTPS 从它拨。
// 这样测速不需要建系统 VPN，也就不会把用户正在用的连接踢掉。
func ProbeOpenVPNSpeed(
	ctx context.Context, under *Session, configText string,
	timeout, budget time.Duration,
) (time.Duration, int64, string, error) {
	client, push, elapsed, err := probeOpenVPNHandshake(ctx, under, configText, timeout)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return elapsed, 0, "", err
	}
	closed := false
	defer func() {
		if !closed {
			_ = client.Close()
		}
	}()
	bps, stage := measureThroughOpenVPN(client, push, budget)
	closed = true
	return probeResultForSpeed(elapsed, bps, stage)
}

// ProbeOpenVPNSpeedViaSOCKS 与 ProbeOpenVPNSpeed 相同，但外层连接走本地 SOCKS5。
//
// 订阅模式必须用它：节点前置是**订阅节点**，不是 WARP。经 WARP 测出来的结果
// 和用户真正连接时的链路无关（真机日志里成片「经 WARP 连接节点失败:
// context deadline exceeded」，而同一节点经订阅前置能连上）。
func ProbeOpenVPNSpeedViaSOCKS(
	ctx context.Context, socksAddr, configText string,
	timeout, budget time.Duration,
) (time.Duration, int64, string, error) {
	client, push, elapsed, err := probeOpenVPNHandshakeViaSOCKS(ctx, socksAddr, configText, timeout)
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		return elapsed, 0, "", err
	}
	closed := false
	defer func() {
		if !closed {
			_ = client.Close()
		}
	}()
	bps, stage := measureThroughOpenVPNOpts(client, push, budget, true)
	closed = true
	return probeResultForSpeed(elapsed, bps, stage)
}

// probeResultForSpeed 统一整理「握手成功 + 下载测速」的返回口径：
// bps <= 0 时保留 stage 作为诊断原因，err 返回 nil，避免把已通过握手的
// 可用节点误判成失败并拉黑（与 TestOpenVPNNodes 的 p.Note 分支对齐）。
func probeResultForSpeed(elapsed time.Duration, bps int64, stage string) (time.Duration, int64, string, error) {
	if bps <= 0 {
		if stage == "" {
			stage = "测速端点不可达或节点较慢"
		}
		return elapsed, 0, stage, nil
	}
	return elapsed, bps, stage, nil
}

// probeOpenVPNHandshake 拨号并完成握手，把可用的 client 交给调用方关闭。
func probeOpenVPNHandshake(
	ctx context.Context, under *Session, configText string, timeout time.Duration,
) (*ovpn.Client, *ovpn.PushReply, time.Duration, error) {
	if under == nil {
		return nil, nil, 0, errors.New("没有上游隧道")
	}
	stack := under.tn.stack()
	if stack == nil {
		return nil, nil, 0, errors.New("上游没有 netstack（内部错误）")
	}
	return probeOpenVPNHandshakeWith(ctx, configText, timeout, "经 WARP",
		func(dctx context.Context, proto, addr string, t time.Duration) (net.Conn, error) {
			return dialThroughStack(dctx, stack, proto, addr, t)
		})
}

// probeOpenVPNHandshakeViaSOCKS 与 probeOpenVPNHandshake 相同，但外层连接走
// **本地 SOCKS5**（订阅模式：前置是订阅节点，不是 WARP）。
func probeOpenVPNHandshakeViaSOCKS(
	ctx context.Context, socksAddr, configText string, timeout time.Duration,
) (*ovpn.Client, *ovpn.PushReply, time.Duration, error) {
	if strings.TrimSpace(socksAddr) == "" {
		return nil, nil, 0, errors.New("缺少订阅节点前置（本地 SOCKS 地址为空）")
	}
	return probeOpenVPNHandshakeWith(ctx, configText, timeout, "经订阅节点",
		func(dctx context.Context, proto, addr string, t time.Duration) (net.Conn, error) {
			if NormalizeOpenVPNProto(proto) != ovpn.ProtoTCP {
				return dialUDPViaSOCKS5(dctx, socksAddr, addr, t)
			}
			return dialViaSOCKS(dctx, socksAddr, addr, t)
		})
}

// probeOpenVPNHandshakeWith 用给定的拨号函数连接节点并完成握手。
func probeOpenVPNHandshakeWith(
	ctx context.Context, configText string, timeout time.Duration, via string,
	dial func(ctx context.Context, proto, addr string, timeout time.Duration) (net.Conn, error),
) (*ovpn.Client, *ovpn.PushReply, time.Duration, error) {
	cfgText, err := ParseOpenVPNConfig(configText)
	if err != nil {
		return nil, nil, 0, err
	}
	clientCfg, err := cfgText.clientConfig()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("ovpn 配置不受支持: %w", err)
	}
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	nodeAddr := net.JoinHostPort(cfgText.RemoteHost, strconv.Itoa(cfgText.RemotePort))
	conn, err := dial(ctx, cfgText.Proto, nodeAddr, timeout)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("%s 连接节点失败: %w", via, err)
	}
	packetIO := ovpn.NewDatagramPacketIO(conn)
	if NormalizeOpenVPNProto(cfgText.Proto) == ovpn.ProtoTCP {
		tuneCarrierConn(conn)
		packetIO = ovpn.NewTCPPacketIO(conn)
	}
	client, err := ovpn.NewClient(clientCfg, packetIO)
	if err != nil {
		_ = conn.Close()
		return nil, nil, 0, fmt.Errorf("OpenVPN 客户端初始化失败: %w", err)
	}

	hsCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	push, err := client.Handshake(hsCtx)
	elapsed := time.Since(start)
	if err != nil {
		_ = client.Close()
		return nil, nil, elapsed, fmt.Errorf("OpenVPN 握手失败: %w", err)
	}
	if push == nil || len(push.Prefixes) == 0 {
		_ = client.Close()
		return nil, nil, elapsed, errors.New("握手成功但服务器没有下发 ifconfig 地址")
	}
	return client, push, elapsed, nil
}

// probeSpeedSlots 限制「同时做测速」的节点数。
//
// 每一个测速都要起一个完整的 gVisor netstack（TCP/IP 栈 + goroutine 池）再叠
// 一条 OpenVPN 数据通道，而每条节点现在要**并发 4 条流**下载（与 speedtest 同口径）。
// 握手探测本身很轻（一个控制通道），但测速很重：真机现象是「测到第 8 个就再也不动」
// —— 并发 netstack 把手机 CPU/内存压满，后面的节点永远等不到 worker。
// 握手仍并发 8，只把**测速**限到 4（每节点 4 流 × 4 节点 = 16 条 TCP）。
var probeSpeedSlots = make(chan struct{}, 4)

// measureThroughOpenVPN 用 gVisor netstack 当 tun，把 OpenVPN 的包泵接上去，
// 然后做一次真实下载（多流并发，和 speedtest 同口径）。0 = 测不出来。
func measureThroughOpenVPN(client *ovpn.Client, push *ovpn.PushReply, budget time.Duration) (int64, string) {
	return measureThroughOpenVPNOpts(client, push, budget, false)
}

func measureThroughOpenVPNOpts(client *ovpn.Client, push *ovpn.PushReply, budget time.Duration, multiURL bool) (int64, string) {
	if budget <= 0 {
		budget = 10 * time.Second
	}
	// 等一个测速槽位。
	//
	// 这里**不能**只等 budget：8 个握手 worker 里只有 4 个能同时测速，其余 4 个
	// 若 10 秒就放弃，界面会有一大半节点「速度未测」（用户明确不接受）。正常排队
	// 最多 4×10=40 秒，所以给 45 秒的等待上限：足够排队，又不会把 worker 永久占住。
	select {
	case probeSpeedSlots <- struct{}{}:
		defer func() { <-probeSpeedSlots }()
	case <-time.After(45 * time.Second):
		return 0, "测速队列等待超时"
	}

	tun := openVPNTunFromPush(push)
	addr, err := netip.ParseAddr(tun.Address)
	if err != nil || !addr.Is4() {
		return 0, "节点没有下发 IPv4 地址"
	}
	dev, stack, err := newIPStack([]netip.Addr{addr}, tun.MTU)
	if err != nil {
		return 0, "建测速网络栈失败"
	}
	ex := &openvpnExit{client: client, file: &tunDeviceStream{dev: dev}}
	// 硬超时 + 关闭顺序都必须是「先关 dev、再关 client」：
	//   dev.Close() 让包泵里卡在 Read/Write 的 goroutine 立刻返回，
	//   之后 client.Close() 才不会等一个永远不返回的读循环。
	// 没有这层保护时，某个节点一旦卡在泵里，这个 worker 就永久丢失 ——
	// 8 个 worker 全部卡住 = 探测停在 8/N 再也不动（真机现场）。
	var once sync.Once
	forceClose := func() {
		once.Do(func() {
			_ = dev.Close()
			ex.close()
		})
	}
	timer := time.AfterFunc(budget+10*time.Second, forceClose)
	ex.startPump(context.Background())
	defer func() {
		timer.Stop()
		forceClose()
	}()

	bps, note := measureThroughOpenVPNSpeed(stack, multiURL)
	if bps > 0 {
		return bps, ""
	}
	// 最后再验证一次轻量数据通路：只有在真实转发数据时才返回正值，否则判不可用。
	vctx, vcancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer vcancel()
	if tinyBps := measureSmallTransferBps(vctx, stack); tinyBps > 0 {
		return tinyBps, ""
	}
	return 0, note
}

func measureThroughOpenVPNSpeed(stack *ipStack, multiURL bool) (int64, string) {
	bps, note := probeDownloadBps(stack, 7500*time.Millisecond)
	if bps > 0 {
		return bps, ""
	}
	if multiURL && shouldFallbackSpeedSource(note) {
		if fbBps, fbNote := probeDownloadBpsFallback(stack, 8*time.Second); fbBps > 0 {
			return fbBps, ""
		} else if fbNote != "" {
			note = fbNote
		}
	}
	if bps2, note2 := probeDownloadBpsSlow(stack, 6500*time.Millisecond); bps2 > 0 {
		return bps2, ""
	} else if note2 != "" {
		note = note2
	}
	if multiURL {
		if fbBps, fbNote := probeDownloadBpsFallback(stack, 8*time.Second); fbBps > 0 {
			return fbBps, ""
		} else if fbNote != "" {
			note = fbNote
		}
	}
	return 0, note
}

func shouldFallbackSpeedSource(note string) bool {
	return strings.Contains(note, "429") || strings.Contains(note, "HTTP ") || strings.Contains(note, "首字节")
}

// probeSpeedHost 是探测用的测速端点主机名（正式出口测速另有 speedURL）。
//
// 单条流下载多少由 speedprobe.go 的 speedProbeBytes 决定，这里不再写死 1 MiB：
// 1 MiB 在 17 Mbps 的线路上 0.5 秒就读完，样本必然落在慢启动段里。
const probeSpeedHost = "speed.cloudflare.com"

// probeSpeedFallbackIPv4 是经过线上加密 DNS 验证的 speed.cloudflare.com 任播 IPv4 兜底，
// 仅在隧道内 DNS 超时且尚未缓存到可信解析结果时使用（TLS 仍严格校验证书与 SNI）。
const probeSpeedFallbackIPv4 = "162.159.140.220"

// probeSpeedIP 缓存经可信隧道 DNS 解析到的测速端点 IPv4。
// 只允许从隧道内（或直连未建黑洞 tun 时已验证）的结果写入，避免国内宿主 DNS 污染
// 永久锁死整个进程的测速探测。
var probeSpeedIP atomic.Value

func seedProbeSpeedIP(raw string) string {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return ""
	}
	v4 := ip.To4()
	if v4 == nil || v4.IsLoopback() || v4.IsPrivate() || v4.IsUnspecified() {
		return ""
	}
	s := v4.String()
	probeSpeedIP.Store(s)
	return s
}

func resolveProbeSpeedIP(ctx context.Context, st *ipStack) string {
	if v, ok := probeSpeedIP.Load().(string); ok && v != "" {
		return v
	}
	if st != nil && st.tnet != nil {
		rctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		ips, err := st.tnet.LookupContextHost(rctx, probeSpeedHost)
		cancel()
		if err == nil {
			for _, candidate := range ips {
				if s := seedProbeSpeedIP(candidate); s != "" {
					return s
				}
			}
		}
	}
	return probeSpeedFallbackIPv4
}

// lookupProbeSpeedIP 返回测速端点 IPv4（不把未验证的宿主污染地址持久化）。
// 当系统 tunFD 已开启但宿主路由可能尚无对端或受污染时，优先使用隧道内解析缓存，
// 宿主解析失败时回退至任播地址。
func lookupProbeSpeedIP() string {
	if v, ok := probeSpeedIP.Load().(string); ok && v != "" {
		return v
	}
	if tunFD <= 0 {
		lctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		ips, err := net.DefaultResolver.LookupIP(lctx, "ip4", probeSpeedHost)
		cancel()
		if err == nil {
			for _, ip := range ips {
				if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsPrivate() && !v4.IsUnspecified() {
					return v4.String()
				}
			}
		}
	}
	return probeSpeedFallbackIPv4
}

// probeDownloadBps 经 netstack 用**多流并发**下载一段并算出稳态字节/秒。
//
// 第二个返回值是「为什么没测出来」，由调用方写进日志 —— 只写「速度未测」的话，
// 下次还是分不清是 DNS 不通、TLS 失败，还是节点真的没带宽。
//
// 多流不是可选项：单流测出来只有节点真实能力的几十分之一（见 speedprobe.go 顶部
// 的说明），用它排序会把「实测 17 Mbps 的家宽节点」判成 70 KB/s 的慢节点。
func probeDownloadBps(stack *ipStack, budget time.Duration) (int64, string) {
	if stack == nil || stack.tnet == nil {
		return 0, "测速网络栈未就绪"
	}
	if budget <= 0 {
		budget = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	// 主机 DNS 解析一次，之后所有流直接拨 IP + 固定 SNI：绕过隧道内 DNS。
	// 经 VPN Gate 节点解析 speed.cloudflare.com 经常整段不通（不转发 UDP 53），
	// 那会让测速「一个字节都收不到」。
	ip := lookupProbeSpeedIP()
	open := func(dctx context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(probeSpeedHost, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		return stack.tnet.DialContext(dctx, "tcp", addr)
	}
	return speedProbeViaTO(ctx, open, probeSpeedHost, speedProbeStreams,
		600*time.Millisecond, 1500*time.Millisecond, 4500*time.Millisecond)
}

// probeDownloadBpsSlow 是「慢节点兜底」：**单流 + 5 秒建连超时**。
func probeDownloadBpsSlow(stack *ipStack, budget time.Duration) (int64, string) {
	if stack == nil || stack.tnet == nil {
		return 0, "测速网络栈未就绪"
	}
	if budget <= 0 {
		budget = 7500 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	ip := lookupProbeSpeedIP()
	open := func(dctx context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(probeSpeedHost, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		return stack.tnet.DialContext(dctx, "tcp", addr)
	}
	return speedProbeViaTO(ctx, open, probeSpeedHost, 1,
		500*time.Millisecond, 1200*time.Millisecond, 5*time.Second)
}

type subSpeedSource struct {
	host string
	path string
}

var subOpenVPNSpeedFallbackURLs = []subSpeedSource{
	{host: "proof.ovh.net", path: "/files/10Mb.dat"},
	{host: "cachefly.cachefly.net", path: "/10mb.test"},
}

// probeDownloadBpsFallback 在主测速源被 HTTP 429 限流/不通时切到备用下载源（仅订阅测速路径）。
func probeDownloadBpsFallback(stack *ipStack, budget time.Duration) (int64, string) {
	if stack == nil || stack.tnet == nil {
		return 0, "测速网络栈未就绪"
	}
	if budget <= 0 {
		budget = 8 * time.Second
	}
	var lastNote string
	for _, src := range subOpenVPNSpeedFallbackURLs {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		hostIP := ""
		lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
		if ips, err := net.DefaultResolver.LookupIP(lctx, "ip4", src.host); err == nil && len(ips) > 0 {
			hostIP = ips[0].String()
		} else if tips, terr := stack.tnet.LookupContextHost(lctx, src.host); terr == nil {
			hostIP = preferV4(tips)
		}
		lcancel()
		open := func(dctx context.Context) (net.Conn, error) {
			addr := net.JoinHostPort(src.host, "443")
			if hostIP != "" {
				addr = net.JoinHostPort(hostIP, "443")
			}
			return stack.tnet.DialContext(dctx, "tcp", addr)
		}
		bps, note := speedProbePathViaTO(ctx, open, src.host, src.path, speedProbeStreams,
			600*time.Millisecond, 1500*time.Millisecond, 4500*time.Millisecond)
		cancel()
		if bps > 0 {
			return bps, ""
		}
		if note != "" {
			lastNote = src.host + ": " + note
		}
	}
	return 0, lastNote
}

// diagUnderlaySpeed 量一次「WARP 上游自身」的下载吞吐（每个进程只量一次）。
//
// 为什么需要它：用户反馈「同一个韩国节点，桌面版 WARP 前置能跑 100 Mbps，
// 手机上只有几兆」。桌面版那套是 mihomo 内核（外层走系统内核 TCP），我们外层是
// 用户态 gVisor TCP —— 到底是上游本身慢、还是这一层慢，必须先量出来，否则所有
// 优化都是猜。日志里一行：
//
//	[diag] WARP 上游自身吞吐 ≈ 8200 KB/s（4 流 1.5s）
//
// 判据：这一行要是也只有几百 KB/s，瓶颈在上游/运营商，换节点没用；
// 要是几 MB/s 而节点只有几百 KB/s，问题才在 OpenVPN 传输这一层。
func diagUnderlaySpeed(ctx context.Context, stack *ipStack, report func(string)) {
	if stack == nil || report == nil {
		return
	}
	if !diagUpstreamOnce.CompareAndSwap(false, true) {
		return
	}
	ip := lookupProbeSpeedIP()
	open := func(d context.Context) (net.Conn, error) {
		addr := net.JoinHostPort(probeSpeedHost, "443")
		if ip != "" {
			addr = net.JoinHostPort(ip, "443")
		}
		return stack.tnet.DialContext(d, "tcp", addr)
	}
	measure := func(streams int) int64 {
		dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		bps, _ := speedProbeVia(dctx, open, probeSpeedHost, streams,
			600*time.Millisecond, 1200*time.Millisecond)
		return bps
	}
	one := measure(1)
	four := measure(speedProbeStreams)
	if one <= 0 && four <= 0 {
		report("诊断：WARP 上游吞吐测不出来（下载没数据）")
		return
	}
	// 单流 / 四流一起报：单流远低于四流 → 每条流的窗口/拥塞控制在拖后腿；
	// 两者接近且都很低 → 整条 WARP 链路被限速（换节点没用）。
	report(fmt.Sprintf("诊断：WARP 上游 1 流 ≈ %d KB/s，4 流 ≈ %d KB/s",
		one/1024, four/1024))
}

var diagUpstreamOnce atomic.Bool

// dialOpenVPNUpstream 起 WARP 上游 → 经它拨节点 → 完成 OpenVPN 握手。
//
// 上游**只有这一条**：不进 WARP 的「直连节点」模式在 0.2.3 被删掉了 ——
// 真机实测那条路在本网络里全是 i/o timeout（连接失败全部由它引入），
// 偶尔握手成功也过不了数据，留着只是给用户多一个失败面。
//
// 失败时自己清理：conn / 上游隧道 / 客户端都不留给调用方，避免残留一条
// netstack 隧道（这种残留系统看不到，只能靠内存涨和日志里少一行察觉）。
// tuneCarrierConn 给 OpenVPN 的 **TCP** 载体开 TCP_NODELAY。
//
// 为什么必须开（2026-11-29 真机）：OpenVPN over TCP 每写一帧是「2 字节长度
// + 一个 IP 包」，而 Nagle 会把「还有未确认数据时的小帧」压住等 ACK。数据帧
// 本身接近 MSS 不受影响，但控制包（PING / ACK / 重协商）都是小帧，被压住就
// 会拖慢整条流 —— 官方 openvpn 客户端在 TCP 模式下同样开这个选项。
//
// UDP 载体没有 Nagle，也不需要这个调用：类型断言失败直接跳过（WARP netstack
// 的 gonet.TCPConn 就没有 SetNoDelay，它的 Nagle 在 gvisor 里默认关闭）。
func tuneCarrierConn(conn net.Conn) {
	if nc, ok := conn.(interface{ SetNoDelay(bool) error }); ok {
		_ = nc.SetNoDelay(true)
	}
}

func handshakeOpenVPNConn(
	ctx context.Context,
	conn net.Conn,
	under *Session,
	cfg OpenVPNConfig,
	clientCfg *ovpn.ClientConfig,
	handshakeTimeout time.Duration,
) (*ovpn.Client, *ovpn.PushReply, error) {
	packetIO := ovpn.NewDatagramPacketIO(conn)
	if NormalizeOpenVPNProto(cfg.Proto) == ovpn.ProtoTCP {
		tuneCarrierConn(conn)
		packetIO = ovpn.NewTCPPacketIO(conn)
	}
	client, err := ovpn.NewClient(clientCfg, packetIO)
	if err != nil {
		_ = conn.Close()
		under.Close()
		return nil, nil, fmt.Errorf("OpenVPN 客户端初始化失败: %w", err)
	}

	hsCtx, hsCancel := context.WithTimeout(ctx, handshakeWindow(handshakeTimeout))
	push, err := client.Handshake(hsCtx)
	hsCancel()
	if err != nil {
		_ = client.Close()
		under.Close()
		return nil, nil, fmt.Errorf("OpenVPN 握手失败: %w", err)
	}
	if push == nil || len(push.Prefixes) == 0 {
		_ = client.Close()
		under.Close()
		return nil, nil, errors.New("OpenVPN 握手成功但服务器没有下发 ifconfig 地址")
	}
	return client, push, nil
}

func dialOpenVPNUpstreamWithFallback(
	ctx context.Context,
	o OpenVPNOptions,
	cfg OpenVPNConfig,
	clientCfg *ovpn.ClientConfig,
	nodeAddr string,
	skipProto string,
) (under *Session, client *ovpn.Client, push *ovpn.PushReply, err error) {
	fbOpts := o
	// 换协议只在对照实验里允许（见 proto_strict.go）：用户选的协议失败时
	// 悄悄改成 hint/masque，等于把「前置协议」这个用户选择作废。
	if protoFallbackAllowed() && skipProto != "" && fbOpts.UnderlayProto == skipProto {
		// Force trying alternate protocols when preferred failed.
		if hint := rememberUnderlayHint(); hint != "" && hint != skipProto {
			fbOpts.UnderlayProto = hint
		} else {
			fbOpts.UnderlayProto = protoMASQUE
		}
	}
	under, err = OpenUnderlayWithFallback(ctx, fbOpts)
	if err != nil {
		return nil, nil, nil, err
	}
	stack := under.tn.stack()
	if stack == nil {
		under.Close()
		return nil, nil, nil, errors.New("上游没有 netstack，OpenVPN 外层连接无处可拨（内部错误）")
	}
	c, derr := dialThroughStack(ctx, stack, cfg.Proto, nodeAddr, o.HandshakeTimeout)
	if derr != nil {
		under.Close()
		return nil, nil, nil, fmt.Errorf("经 WARP(%s) 连接节点失败: %w", under.UnderlayProto, derr)
	}
	client, push, err = handshakeOpenVPNConn(ctx, c, under, cfg, clientCfg, o.HandshakeTimeout)
	if err != nil {
		return nil, nil, nil, err
	}
	return under, client, push, nil
}

func dialOpenVPNUpstream(
	ctx context.Context,
	o OpenVPNOptions,
	cfg OpenVPNConfig,
	clientCfg *ovpn.ClientConfig,
	nodeAddr string,
) (under *Session, client *ovpn.Client, push *ovpn.PushReply, err error) {
	var conn net.Conn
	if socksAddr := strings.TrimSpace(o.UnderlaySocks); socksAddr != "" {
		// 订阅模式：载荷是「经订阅节点的 SOCKS5」，不建 WARP 上游。
		// 与电脑版 `dialer-proxy: <订阅节点>` 等价（数据先经节点再拨 VPN Gate）。
		if NormalizeOpenVPNProto(cfg.Proto) != ovpn.ProtoTCP {
			return nil, nil, nil, errors.New("订阅模式下 OpenVPN 出口只支持 TCP 节点（UDP 需要 netstack 前置，暂不支持）")
		}
		under = &Session{}
		o.report("OpenVPN 上游：订阅节点（本地 SOCKS " + socksAddr + "，不建 WARP）")
		c, derr := dialViaSOCKS(ctx, socksAddr, nodeAddr, o.HandshakeTimeout)
		if derr != nil {
			return nil, nil, nil, fmt.Errorf("经订阅节点连接 OpenVPN 服务器失败: %w", derr)
		}
		conn = c
	} else {
		// 系统 tun fd 这一轮归 OpenVPN 的包泵，基础协议退成 netstack。
		under, err = OpenUnderlay(ctx, o)
		if err != nil {
			return nil, nil, nil, err
		}
		stack := under.tn.stack()
		if stack == nil {
			under.Close()
			return nil, nil, nil, errors.New("上游没有 netstack，OpenVPN 外层连接无处可拨（内部错误）")
		}
		// 一次性诊断：量「WARP 上游自己」能跑多快（每个进程只量一次）。
		diagUnderlaySpeed(ctx, stack, o.Report)

		// TCP/UDP 都走 gVisor，系统的路由表完全不参与，所以这一步在系统 VPN
		// 建起来之前就能完成。
		c, derr := dialThroughStack(ctx, stack, cfg.Proto, nodeAddr, o.HandshakeTimeout)
		if derr != nil {
			under.Close()
			return nil, nil, nil, fmt.Errorf("经 WARP 连接节点失败: %w", derr)
		}
		conn = c
	}
	client, push, err = handshakeOpenVPNConn(ctx, conn, under, cfg, clientCfg, o.HandshakeTimeout)
	if err != nil {
		return nil, nil, nil, err
	}
	return under, client, push, nil
}

// dialThroughStack 在隧道 netstack 里拨一个 TCP/UDP 连接。
func dialThroughStack(ctx context.Context, stack *ipStack, proto, addr string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch NormalizeOpenVPNProto(proto) {
	case ovpn.ProtoTCP:
		conn, err := stack.tnet.DialContext(dialCtx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		// 关掉 Nagle：OpenVPN over TCP 是「一个 IP 包一次 Write」（还带 2 字节
		// 长度前缀），1217 字节小于 MSS 1240，属于 Nagle 眼里的「小段」。高 RTT
		// 链路上它会攒着等 ACK，吞吐能掉到几十 KB/s。
		if nd, ok := conn.(interface{ SetNoDelay(bool) error }); ok {
			_ = nd.SetNoDelay(true)
		}
		return conn, nil
	case ovpn.ProtoUDP:
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, err
		}
		// 域名在隧道内解析：宿主解析器给出的地址可能只有隧道外才路由得到。
		var ip netip.Addr
		if a, perr := netip.ParseAddr(host); perr == nil {
			ip = a
		} else {
			ips, lerr := stack.tnet.LookupContextHost(dialCtx, host)
			if lerr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("隧道内解析 %s 失败: %v", host, lerr)
			}
			ip, err = netip.ParseAddr(preferV4(ips))
			if err != nil {
				return nil, err
			}
		}
		return stack.tnet.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(ip, uint16(port)))
	default:
		return nil, fmt.Errorf("不支持的 OpenVPN 传输协议 %q", proto)
	}
}

// handshakeWindow 给单次 OpenVPN 握手一个上限。VPN Gate 节点的握手实测
// 4.8–12.5s，给 25s 既不会把慢节点误杀，也不会让界面无休止转。
func handshakeWindow(d time.Duration) time.Duration {
	if d <= 0 {
		return 25 * time.Second
	}
	if d < 10*time.Second {
		return 10 * time.Second
	}
	return d * 2
}

// openVPNTunMTU 是 OpenVPN 出口的系统 tun MTU（取值理由见 openVPNTunFromPush）。
//
// 必须 < 1280：**不要**为了「能配 IPv6」把它抬到 1280 以上 —— 内层一个包要装进
// 外层 netstack 的 1240 字节 MSS，超了就要在用户态再切一刀（包量与加密次数翻倍）。
// IPv6 在 1160 上配不了是内核硬约束，由 Kotlin 侧按 MTU 判断后跳过（见
// WarpVpnService.IPV6_MIN_MTU）。
const openVPNTunMTU = 1160

// openVPNMSS 是经 WARP 封装后 TCP 段的安全上限。
//
// tun MTU 1160 减去 IPv4(20) + TCP(20) = 1120，再留 40 字节给 OpenVPN 头、
// WARP 外层封装与可选 TCP 选项（时间戳/SACK 会占掉 MSS 之外的空间）。
// 不钳的话 Android 内核可能仍按 1500 的路由 MTU 通告 1460，大包必丢。
const openVPNMSS = 1080

// openVPNTunFromPush 把 PUSH_REPLY 转成 VpnService 需要的参数。
func openVPNTunFromPush(p *ovpn.PushReply) OpenVPNTun {
	// 1160 是算出来的，不是拍的：
	//   经 WARP 时外层 netstack MTU 1280 → MSS 1240；
	//   一个内层 IP 包要再套 OpenVPN 头（2 字节长度 + 1 字节 opcode + 20 HMAC
	//   + 16 IV + ≤16 的 CBC 填充 ≈ 55），所以内层最多 1240-55 ≈ 1185。
	// 原来写 1400，每个包都被外层拆成 1240+160 两段，包量和加密次数接近翻倍。
	t := OpenVPNTun{MTU: openVPNTunMTU}
	if p == nil {
		// 握手失败时调用方本来就不该走到这里，但一个 nil 会让整个进程崩在
		// 一个纯读操作上 —— 兜底成「没有地址」，由调用方按「缺少 ifconfig」处理。
		return t
	}
	for _, pfx := range p.Prefixes {
		if pfx.Addr().Is4() {
			t.Address = pfx.Addr().String()
			t.PrefixLen = pfx.Bits()
			break
		}
	}
	for _, r := range p.Routes {
		if r.Addr().Is4() {
			t.Routes = append(t.Routes, r.String())
		}
	}
	for _, d := range p.DNS {
		if d.Is4() {
			t.DNS = append(t.DNS, d.String())
		}
	}
	return t
}

// exitProbeEndpoints 是出口验证用的端点，按尝试顺序排列。
//
// 两个都是 IP 字面量：系统 VPN 刚 establish 时隧道内的 DNS 是最不可靠的一环，
// 而这里要回答的问题只是「节点有没有在转发 IP 包」。
var exitProbeEndpoints = []string{
	"https://1.1.1.1/cdn-cgi/trace",
	"https://1.0.0.1/cdn-cgi/trace",
	metaURL,
	traceURL,
}

// exitProbeAttempt 是单次请求的上限。整轮验证的预算由 timeout 控制，
// 这个值只防止一个卡住的端点把整轮预算吃光。
const exitProbeAttempt = 4 * time.Second

// exitProbeRetryGap 是两轮之间的间隔。
//
// 实测（真机 2026-10-22）：VpnService.establish() 返回后路由/接口还会飘 1–2 秒，
// 期间同一个 URL 可能立刻失败、也可能超时；而 curl 在同一块 tun0 上晚几秒就 200。
// 所以「一次失败就判节点死刑」会把大量本来能用的节点丢掉 —— 必须在预算内重试。
const exitProbeRetryGap = 700 * time.Millisecond

// probeExitViaTun 验证隧道是否真的在转发流量，并顺手取出口 IP。
//
// 判定标准是「拿到一份带 ip= 的 trace」，而不是「TCP 能握手」：VPN Gate 上存在
// 握手成功、控制通道正常、但数据面被节点自己丢掉的情况，只有端到端请求能分清。
func probeExitViaTun(ctx context.Context, timeout time.Duration, report func(string)) (string, string, bool) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	deadline := time.Now().Add(timeout)
	lastErr := "预算内一次都没发出去"
	round := 0

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			lastErr = ctx.Err().Error()
			break
		}
		round++
		for _, ep := range exitProbeEndpoints {
			remain := time.Until(deadline)
			if remain < 300*time.Millisecond {
				break
			}
			attempt := remain
			if attempt > exitProbeAttempt {
				attempt = exitProbeAttempt
			}
			reqCtx, cancel := context.WithTimeout(ctx, attempt)
			// 必须 DisableKeepAlives：不带 Transport 的 http.Client 会用
			// http.DefaultTransport 的连接池，而池里可能有一条**建 tun 之前**
			// 就已经连上的 1.1.1.1 连接 —— 复用它等于绕过隧道，验证立刻变成
			// 假阳性（隧道死的也能「通过」）。每次新建连接，才等于「此刻走一遍
			// 用户真实走的路」。
			body, err := fetchMetaErr(reqCtx, &http.Client{
				Timeout: attempt,
				Transport: &http.Transport{
					DisableKeepAlives:   true,
					TLSHandshakeTimeout: attempt,
				},
			}, ep)
			cancel()
			if err != nil {
				lastErr = shortErr(err)
				continue
			}
			ip, country := parseExitIPCountry(body)
			if ip == "" {
				lastErr = "端点有响应但没有 ip 字段"
				continue
			}
			if round > 1 && report != nil {
				report(fmt.Sprintf("出口验证第 %d 轮通过（%s）", round, ip))
			}
			return ip, country, true
		}
		select {
		case <-ctx.Done():
			lastErr = ctx.Err().Error()
		case <-time.After(exitProbeRetryGap):
		}
	}

	if report != nil {
		report(fmt.Sprintf("出口验证未通过（%d 轮：%s）", round, lastErr))
	}
	return "", "", false
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

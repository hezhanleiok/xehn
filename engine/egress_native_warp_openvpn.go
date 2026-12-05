package engine

// WARP 模式 + OpenVPN 出口的原生实现（0.2.93）。
//
// 与订阅模式的区别只有「前置是谁」：
//
//	订阅模式 + OpenVPN
//	  系统 tun → mihomo(tun 入站) → openvpn 出站
//	              └─ dialer-proxy: 订阅节点组 → 订阅节点 → 物理网卡
//
//	WARP 模式 + OpenVPN
//	  系统 tun → mihomo(tun 入站) → openvpn 出站
//	              └─ dialer-proxy: warp-bridge(本地 SOCKS) → 本引擎 WARP netstack
//
// 出口出站本身是同一个东西（mihomo 的 `type: openvpn`），参数口径也完全一样
// （都走 nativeOpenVPNProxy）。所以这里只需要把「前置」换成 warp-bridge，
// 不需要第二套渲染逻辑。
//
// **为什么这条路要一起改**：0.2.92 只改了订阅模式，WARP 模式仍然是自研包泵
// （warp.DialOpenVPN）。用户的要求是「完整原生」，不能一半原生一半自研 ——
// 两条路的数据面不同，同一个「用一下就断」的问题会在 WARP 模式下继续存在，
// 而且日志里两种行为的成因互相干扰，没法判断。
//
// 前置 SOCKS 的差别（重要，别写成一样的）：
//
//	warp-bridge 只支持 TCP（udp: false）。而 OpenVPN 的 udp 传输要发 UDP 包。
//	所以这里**必须**用 proto tcp 的出口，或者让 UDP 回落到 TCP 承载 —— 见
//	nativeOpenVPNProxy 对 proto 的处理。若节点只提供 udp，则它无法经
//	warp-bridge 拨出（SOCKS5 UDP ASSOCIATE 不被支持），必须在候选里跳过。
//
// 这不是新问题：老路径同样把 UnderlaySocks 指向这个 SOCKS，而
// warp.DialOpenVPN 只在 TCP 上跑 OpenVPN（UnderlayProto: "subscription"）。
// 区别是老路径把 OpenVPN 自己的传输也塞进 SOCKS 的 TCP 流；原生出站是让
// mihomo 用 dialer-proxy 拨，所以 udp 节点在这里就是不可用的，必须显式过滤。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// nativeWARPOpenVPNReady 是 WARP 模式原生出口的启动结果。
type nativeWARPOpenVPNReady struct {
	// Session 保留给上层做「出口信息 / 断开」等收尾。原生路径下它只有元数据，
	// 真正的隧道在内核里。
	ExitIP   string
	Country  string
	Endpoint string
	NodeID   string
}

// buildWARPOpenVPNEgress 从候选里挑出可用的节点，渲染出口。
//
// 0.2.98 起不再按传输协议过滤：桥实现了 SOCKS5 UDP ASSOCIATE
// （warp/socks_udp.go），udp 传输的节点也能经它拨出。以前只放行 tcp，
// 而 VPN Gate 绝大多数节点是 udp，22 个同国候选只剩 1 个 —— 那个拨不通
// 就整次连接失败。
func (b *warpBackend) buildWARPOpenVPNEgress(
	ids []string, bridgeAddr string, frontMTU int, report func(string),
) (*nativeEgressCandidates, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("OpenVPN 出口已开启，但没有可用的节点配置")
	}
	capMTU := nativeOpenVPNMTUFor(frontMTU)
	want := 1 + nativeEgressAltCount
	cfgs := make([]warp.OpenVPNConfig, 0, want)
	nodeIDs := make([]string, 0, want)
	tcpN, udpN := 0, 0
	var lastErr error
	for _, id := range ids {
		if len(cfgs) >= want {
			break
		}
		raw := b.VPNGateNodeConfig(id)
		if raw == "" {
			report(fmt.Sprintf("节点 %s 的配置不在缓存里，跳过", id))
			continue
		}
		cfg, err := warp.ParseOpenVPNConfig(raw)
		if err != nil {
			lastErr = fmt.Errorf("节点 %s 的配置无法解析: %w", id, err)
			report(lastErr.Error())
			continue
		}
		if _, err := nativeOpenVPNProxy(cfg, capMTU); err != nil {
			lastErr = fmt.Errorf("节点 %s 不能作为原生出口: %w", id, err)
			report(lastErr.Error())
			continue
		}
		if normalizeOVPNProto(cfg.Proto) == "tcp" {
			tcpN++
		} else {
			udpN++
		}
		cfgs = append(cfgs, cfg)
		nodeIDs = append(nodeIDs, id)
	}
	if len(cfgs) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("候选节点里没有一份可用的 .ovpn 配置")
		}
		return nil, lastErr
	}
	report(fmt.Sprintf("WARP 前置候选：%d 个 tcp + %d 个 udp（桥已支持 UDP ASSOCIATE）",
		tcpN, udpN))

	reportOpenVPNMTU(frontMTU, capMTU, cfgs[0].Proto, report)
	spec, err := nativeOpenVPNEgressWithAlts(cfgs[0], cfgs[1:], false, frontMTU)
	if err != nil {
		return nil, err
	}
	return &nativeEgressCandidates{Spec: spec, NodeIDs: nodeIDs}, nil
}

// normalizeOVPNProto 归一化 OpenVPN 的传输协议名。
//
// **这是全工程唯一的 proto 归一化入口**（0.2.98）。以前 nativeOpenVPNProxy
// 自己又写了一套 `if proto != "udp" && proto != "tcp" { proto = "udp" }`，
// 于是 `proto tcp-client`（VPN Gate 的 TCP 节点全都是这个写法）在筛选那一层
// 被认成 tcp 放行、到渲染那一层却被改成 udp —— 拿 UDP 去连一个只开 TCP 的
// 端口，再经只支持 TCP 的 warp-bridge，必然立刻失败。
//
// 症状特别好认：mihomo 的入站在 5s 上限内 retry(10 次) 全是快速失败，
// 日志里就是「每次恰好 5 秒、整窗 32s 一次都没成功」的 502。
//
// OpenVPN 允许带 4/6 后缀（tcp4 / udp6 / tcp6-client），一律按前缀归一。
func normalizeOVPNProto(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "tcp", "tcp-client", "tcp4", "tcp4-client", "tcp6", "tcp6-client":
		return "tcp"
	case "udp", "udp4", "udp6", "":
		return "udp"
	}
	return strings.ToLower(strings.TrimSpace(p))
}

// warpBridgeListen 是 WARP 前置 SOCKS5 的监听地址（内部用，不是给用户的）。
//
// 与 psiphonUnderlayListen 同一套思路：这个监听只服务「mihomo 拨出站」这一件事，
// 不该占用用户的「本地代理 / 局域网共享」配置项（那是 b.socksListen，要绑
// 0.0.0.0 的时候还得绑）。端口写 0 让内核选空闲端口，避免上一轮监听没收回时
// bind 失败 —— 真机上这个坑在 Psiphon 上游踩过（见 session.go 的说明）。
const warpBridgeListen = "127.0.0.1:0"

// connectNativeOpenVPNWARPMode 是 WARP 模式 + OpenVPN 的完整入口。
//
// 顺序（每一步都是下一步的前提，不能换）：
//
//	① 起 WARP 基础隧道（netstack 模式：不给它 tun，fd 留给 mihomo）
//	   并在 socksListen 上开本地 SOCKS5 → 这就是出口的前置
//	② 渲染「原生 openvpn 出站 + dialer-proxy: warp-bridge」的配置
//	③ 起 mihomo（tun 入站接系统 tun，出口指 bridge），预热验证、必要时换中继
//
// ① 必须在 ③ 之前：warp-bridge 是 mihomo 拨出口的必经之路，桥没起来
// 出口必然握手超时；而 ②③ 又必须在 ① 之后才知道 socksListen 能不能用。
func (b *warpBackend) connectNativeOpenVPNWARPMode(
	ctx context.Context, req Request, report func(string),
	tunFD int, userSocksListen string,
) (Result, error) {
	// 前置桥用自己的回环端口，不占用户的本地代理配置；用户的那个（可能绑
	// 0.0.0.0）在 WARP 基隧道里另开，见下面 Dial 的传参。
	bridgeListen := warpBridgeListen
	if userSocksListen != "" && userSocksListen != bridgeListen {
		report(fmt.Sprintf("本地代理监听 %s 在 WARP 前置就绪后另开（前置桥用 %s）",
			userSocksListen, bridgeListen))
	}
	// 出口的 MTU 必须按「用户选定的前置协议」的实际隧道 MTU 算，不能用常量：
	// wwarp 的内层是 1280-80=1200，其它协议是 1280。写死 1220 时，1280 前置下
	// 每个满包 1289 字节必分片，1200 前置下更是直接越界。
	frontMTU := warp.FrontMTUFor(req.Proto, req.MTU)
	_, cands, err := b.connectNativeWARPOpenVPN(ctx, tunFD, "", bridgeListen, frontMTU, report)
	if err != nil {
		return Result{}, err
	}
	spec := cands.Spec
	// WARP 基础隧道：fd 交给我们（mihomo），所以基础协议走进程内 netstack。
	// 这一步本身就会在 socksListen 起 SOCKS5（session.go:283 注释：fd 模式
	// 也要开，它是「本地代理 / 局域网共享」的唯一入口 —— 这里正好被我们复用
	// 成出口的前置）。
	//
	// 必须在 warp.Apply 之后：Apply 会重设 fd / MTU 等全局状态。
	baseSess, berr := warp.Dial(ctx, warp.Options{
		Proto:            req.Proto,
		Endpoint:         req.Endpoint,
		Prefer:           b.preferEndpoint(req.Proto),
		PreferList:       b.loadVerified(req.Proto, 8),
		OnVerified: func(endpoint string, bps int64) {
			b.rememberVerified(req.Proto, endpoint, bps)
		},
		IPv6:             req.IPv6,
		Sample:           2,
		HandshakeTimeout: 20 * time.Second,
		VerifyTimeout:    8 * time.Second,
		// 上游速度地板：**400 KB/s，不是 1.17 MB/s**（0.2.106）。
		//
		// 1_200_000 是纯 WARP 会话的门槛，搬到「出口前置」上就变成了连接慢的
		// 主因：真机日志里 8.6.112.132 实测 610 KB/s 被判「低于地板」，于是
		// 换端点重来一轮 —— 每次换点 = 6s 测速 + 握手 + 验证，用户看到的是
		// 「点连接后 40 秒还在连接中」。
		//
		// 底部这条隧道只需要扛住出口那条流（OpenVPN 的 UDP/TCP），400 KB/s
		// 已经远高于「不可用」；真正该拦的慢出口由连上之后的出口实测速度门
		// （见 verifyNativeOpenVPNEgress）来判，而不是在这里反复重连。
		MinSpeedBps: 400_000,
		SpeedTries:       1,
		Budget:           60 * time.Second,
		SocksListen:      bridgeListen,
		// 前置是后续流程的必经之路：起不来就不能静默降级，否则我们会拿到一条
		// 「WARP 通了、但出口永远握不上手」的会话。
		SocksRequired: true,
		// **必须是内部监听**（SocksInternal），否则下面 InternalSocksAddr() 恒为空。
		//
		// 这就是 0.2.96 真机「点连接 3 个节点全失败、每次都报内部错误」的根因：
		// startSocksAt 按这个标志决定把 listener 记进 s.ln 还是 s.userLn，
		// 不传就是 false → 记进 userLn → s.ln 保持 nil → InternalSocksAddr()
		// 返回 ""（它只认 ln）→ 每次都在「桥的真实端口取不回来」这一步退出。
		//
		// 日志里那几行是这个 bug 的完整现场：隧道明明建好了，出口 IP 也验证到了
		//
		//	[tunnel] [warp] 8.6.112.189:2408 上游实测 ≈23088 KB/s，达标
		//	[tunnel] [warp] 出口 104.28.245.200 (CN)
		//	[tunnel] [warp] 本地 SOCKS5 已监听 127.0.0.1:38319（仅本机）
		//	[engine] 连接失败: WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）
		//
		// 端口 38319 就在上一行印着 —— 只是被记在了「面向用户」的那个字段里，
		// 而取端口的地方只读内部字段。两条路要的语义不同，不能混用（见 session.go
		// 的 startSocksAt 与 InternalSocksAddr 的注释）。
		SocksInternal: true,
		Rules:         b.rules,
		Report:        func(s string) { report("[warp] " + s) },
	})
	if berr != nil {
		return Result{}, fmt.Errorf("WARP 前置隧道建立失败: %w", berr)
	}
	b.rememberEndpoint(req.Proto, baseSess.Endpoint)

	// **桥的真实端口必须取回来**：传进去的是 "127.0.0.1:0"，内核选完端口后
	// 只有 Session 知道实际地址。不取回来的话 mihomo 会去连 :0 —— 表现为
	// 「出口永远握不上手」，而日志里只看得到「前置就绪」，看不出问题。
	bridgeAddr := baseSess.InternalSocksAddr()
	if bridgeAddr == "" {
		baseSess.Close()
		return Result{}, fmt.Errorf("WARP 前置的本地 SOCKS 没有拿到实际端口（内部错误）")
	}
	report(fmt.Sprintf("WARP 前置桥就绪：%s", bridgeAddr))

	// 用户的「本地代理 / 局域网共享」：原生出口跑起来之后，再在用户指定的
	// 地址上开一个监听，链式经 warp-bridge + OpenVPN 出口。不开的话这个开关
	// 在 WARP + OpenVPN 下等于失效（老路径是开着的，不能因为改原生就丢功能）。
	if userSocksListen != "" {
		if !baseSess.ListenUserSocks(ctx, userSocksListen, report) {
			report(fmt.Sprintf("本地代理监听 %s 起不来（不影响出口本身）", userSocksListen))
		}
	}

	// **内核日志必须接进 UI**（0.2.98）。
	//
	// 以前这条路径没有注册 logf（只有 PrepareSubNodes / StartSubMode /
	// TestSubNodeDelays 注册过），于是 mihomo 的日志全被丢掉 —— 真机日志里
	// 一条 `[mihomo]` 都没有，而出口握不上手的原因只在那一层写着。
	// 结果是用户只能看到一句「HTTP 502」，我们只能靠猜。
	subout.SetLogf(func(s string) { report(s) })

	// **WARP 前置暂时仍走本地 SOCKS 桥**（0.2.105 回退 0.2.104）。
	//
	// 0.2.104 试过把 WARP 渲染成内核自己的 wireguard 出站（电脑版的结构），
	// 真机日志证明它连不上：
	//
	//	[tunnel] WARP 前置改用内核出站（8.35.211.113:2408，awg jc=6）…
	//	[tunnel] OpenVPN 出口：中继 kr-222.102.135.142-995 未能起来（出口在 32s 内没能开始转发: Timeout）
	//	… 三个中继全部 Timeout
	//
	// 日志里 [WG](warp-base) 起来了（UAPI/peer/Interface up 都在），但没有完成过
	// 一次握手。最可能的原因：**同一把账号密钥同时跑了两条 WARP 会话** ——
	// 本引擎的 netstack 已经用这份账号拨通了一个端点（桥要靠它），mihomo 又用
	// 同一把 key 拨第二个端点，Cloudflare 侧按 key 绑定会话，第二条起不来。
	// 电脑版没有这个问题：它只有 mihomo 那一条。
	//
	// 要真正搬过来，得先让「本引擎的 WARP 会话」在切到内核出站时彻底让位
	// （关掉 netstack + 桥），而桥现在同时承担「本地代理 / 局域网共享」。
	// 那是下一轮的事，且必须先有可复现的验证，不能靠改完让用户试。
	var warpBase *subout.WARPBase // 保持 nil：见上面的说明，暂不启用内核出站
	apiPort, mixedPort, kerr := b.startNativeWARPOpenVPNKernel(
		ctx, spec, cands, tunFD, "", bridgeAddr, warpBase, 1280, report)
	if kerr != nil {
		// 内核已经起来了但出口没验过：必须收掉。
		//
		// 不收的后果有两层：
		//   · sing-tun 继续持有 tun 的副本（dup 出来的那个号），下一次连接
		//     再 dup 一份，两个内核抢同一个 tun；
		//   · 上一份配置里的 openvpn 出站会继续按 ping-restart 重连，
		//     白白占着节点。
		// 注意 Stop 之后那份副本由 sing-tun 关闭，我们不再碰它。
		subout.Stop()
		baseSess.Close()
		return Result{}, kerr
	}
	_ = apiPort
	_ = mixedPort

	b.mu.Lock()
	b.session = baseSess
	b.subEgressKind = "openvpn"
	b.mu.Unlock()

	exitIP, exitCountry := b.SubEgressInfo()
	if exitCountry == "" {
		exitCountry = b.openvpnCountryLocked()
	}
	return Result{
		ExitIP:   exitIP,
		Country:  exitCountry,
		Endpoint: baseSess.Endpoint,
		Egress:   "openvpn",
	}, nil
}

// openvpnCountryLocked 读节点列表里自报的国家（实测解析不到时兜底）。
func (b *warpBackend) openvpnCountryLocked() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openvpnCountry
}
// connectNativeWARPOpenVPN 用原生出站建 WARP + OpenVPN 出口。
//
// 数据面：系统 tun（Kotlin 已建）→ mihomo tun 入站 → openvpn 出站
//         → warp-bridge SOCKS → 本引擎 WARP netstack → VPN Gate 服务器
//
// 与老路径相比，改变的是「流量谁在搬」：
//
//	老：系统 tun ← 自研包泵 ← ovpn.Client ← SOCKS ← WARP
//	新：系统 tun ← mihomo(tun 入站 + openvpn 出站) ← SOCKS ← WARP
func (b *warpBackend) connectNativeWARPOpenVPN(
	ctx context.Context, tunFD int, iface, bridgeAddr string, frontMTU int,
	report func(string),
) (*nativeWARPOpenVPNReady, *nativeEgressCandidates, error) {
	if tunFD <= 0 {
		// WARP 模式下 Kotlin 侧已经建了 tun（openvpnTunProvider 那一路），
		// 拿不到 fd 就没有 tun 入站，原生出站收不到任何流量。
		return nil, nil, fmt.Errorf("WARP + OpenVPN 原生出口需要系统 tun fd，但这次没有拿到")
	}
	b.mu.Lock()
	ids := append([]string(nil), b.openvpnIDs...)
	b.mu.Unlock()
	ids = b.freshOpenVPNIDs(ids, report)
	cands, err := b.buildWARPOpenVPNEgress(ids, bridgeAddr, frontMTU, report)
	if err != nil {
		return nil, nil, err
	}
	report(fmt.Sprintf("WARP 模式：OpenVPN 出口候选 %d 个（首选 %s + %d 个备选中继）",
		len(cands.NodeIDs), cands.NodeIDs[0], len(cands.NodeIDs)-1))
	return &nativeWARPOpenVPNReady{NodeID: cands.NodeIDs[0]}, cands, nil
}

// startNativeWARPOpenVPNKernel 启动承载原生出口的内核并完成预热验证。
//
// 与订阅模式的区别：这里要额外渲染一个 socks5 类型的 warp-bridge 出站，
// 让所有节点（含出口）都经 WARP netstack 出去 —— 这正是 WARP 模式的定义。
func (b *warpBackend) startNativeWARPOpenVPNKernel(
	ctx context.Context, spec *subout.EgressSpec, cands *nativeEgressCandidates,
	tunFD int, iface, bridgeAddr string, warpBase *subout.WARPBase,
	mtu int, report func(string),
) (apiPort, mixedPort int, err error) {
	apiPort = freeLoopbackPort()
	mixedPort = freeLoopbackPort()
	dnsPort := freeLoopbackPort()
	if apiPort == 0 || mixedPort == 0 || dnsPort == 0 {
		return 0, 0, fmt.Errorf("分配本地端口失败")
	}
	// **tun fd 必须先 dup 再交给内核**（0.2.98 真机 SIGABRT 根因）。
	//
	// tombstone 原文：
	//
	//	SIGABRT  fdsan: failed to exchange ownership of file descriptor:
	//	fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
	//
	// 171 正是 Kotlin 这次 establish 出来的 tun。sing-tun 在 Stop()/Shutdown()
	// 时直接 close 这个 fd，而它的 fdsan owner tag 仍属于 Kotlin 的
	// ParcelFileDescriptor —— Kotlin 随后关同一个号就是「双主」，native abort，
	// Java 层 catch 不到，用户看到的就是点连接后闪退。
	//
	// 订阅模式那条路（warpbackend.go 的 dupTunFD）早就是这么做的，本文件是
	// 0.2.96 新写的分支，漏了这一步。dup 出来的新号没有 owner tag，内核关它
	// 不会留脏标记，号被复用也不会再撞 fdsan。
	kernelTunFD := tunFD
	dupOwned := false
	// 连接已经被取消（用户点断开 / 看门狗重连 / 系统撤销）时不要往下走：
	// 这一刻 Kotlin 可能已经把 PFD 关了，我们手里的号随时会失效。
	if cerr := ctx.Err(); cerr != nil {
		return 0, 0, cerr
	}
	if d, derr := dupTunFD(tunFD); derr == nil {
		kernelTunFD, dupOwned = d, true
		report(fmt.Sprintf("内核用 tun fd %d（dup 自 %d，避免 fdsan 双主导致闪退）", d, tunFD))
	} else {
		// **dup 失败必须整次失败**（0.2.98 真机闪退根因）。
		//
		// 0.2.98 这里只打了一句警告就继续用原始 fd。真机现场：
		//
		//	[app] 正常退出（服务停止）            ← 用户点了断开，Kotlin 关掉 tun
		//	[tunnel] 注意：dup tun fd 失败（bad file descriptor），仍直接用原 fd
		//	[mihomo] [TUN] Tun adapter listening at: xehn-sub(fd=198)…
		//	SIGABRT fdsan: fd 198 is owned by unique_fd 0x7be92bba3c,
		//	        was expected to be unowned
		//
		// 那个号在 Kotlin 关掉 PFD 之后已经被系统回收、分配给了别的对象；
		// mihomo 启动后又把它当自己的 tun 关了一次 → fdsan abort。
		// dup 拿到 EBADF 就是「这个 fd 已经不归我们了」的直接证据，此时
		// 唯一安全的动作是放弃这次连接。
		return 0, 0, fmt.Errorf(
			"系统 tun 已失效（%v）：连接多半已被取消，请重新连接", derr)
	}
	// 内核没接管之前，副本归我们关；一旦 Start 成功，它归 sing-tun，
	// 再关一次就会误伤被复用的号。
	closeDup := func() {
		if dupOwned {
			closeTunFD(kernelTunFD)
			dupOwned = false
		}
	}
	yamlText, berr := subout.BuildConfig(subout.Options{
		TUNFD: kernelTunFD,
		MTU:   mtu,
		// 桥模式：节点（含出口的拨号）全部 dialer-proxy 到 warp-bridge。
		BridgeAddr: bridgeAddr,
		// 本引擎的 SOCKS5 已经实现 UDP ASSOCIATE（见 warp/socks_udp.go），
		// 所以 udp 传输的 OpenVPN 节点也能经这条桥拨出。不声明的话 mihomo
		// 会拒绝 udp 出站，等于只剩极少数 tcp 节点可用。
		BridgeUDP: true,
		// **WARP 前置优先渲染成内核自己的 wireguard 出站**（0.2.104）。
		//
		// 这是电脑版的结构：openvpn 出站的 dialer-proxy 直接指向 wireguard 出站，
		// 中间没有本地 SOCKS 跳。真机实测同一节点两条路径差 68 倍
		// （本引擎客户端 22.5 MB/s vs 经桥的出口 329 KB/s），差别就在这一跳。
		// warpBase 为空时 BuildConfig 会回落到 warp-bridge，行为与以前一致。
		WARPBase:   warpBase,
		MixedPort:  mixedPort,
		DNSPort:    dnsPort,
		APIPort:    apiPort,
		Interface:  iface,
		// **节点列表留空**：WARP 模式的前置不是订阅节点，而是 warp-bridge。
		// BuildConfig 在没有节点但有出口时会让出口直接 dialer-proxy 到 bridge，
		// 不建「订阅节点」组（见那边 len(names)==0 的分支）。
		Proxies: nil,
		Group:   "订阅出口",
		Egress:  spec,
	})
	if berr != nil {
		closeDup()
		return 0, 0, berr
	}
	if serr := subout.Start(yamlText); serr != nil {
		closeDup()
		return 0, 0, fmt.Errorf("内核启动失败: %w", serr)
	}
	// 从这里开始 tun fd 归内核（sing-tun 会在 Shutdown 时 close 它），
	// 我们不再持有副本。
	dupOwned = false
	b.mu.Lock()
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口"}
	b.mu.Unlock()
	if !waitController(apiPort, 5*time.Second) {
		report("内核 REST API 5s 内未就绪（预热可能失败）")
	}
	if verr := b.verifyNativeOpenVPNEgress(ctx, apiPort, mixedPort, cands, report); verr != nil {
		return apiPort, mixedPort, verr
	}
	return apiPort, mixedPort, nil
}

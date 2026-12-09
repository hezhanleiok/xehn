package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// warpBackend 是真正干活的 tunnelBackend：读/注册 WARP 账号 → 建 WG/AWG 隧道
// → 真实请求一次 Cloudflare 拿出口 IP 与归属。
//
// 它是从桌面版 warpscout 引擎搬过来的（见 docs/porting-analysis.md 的 P1）：
// 数据面是 amneziawg-go 的 device + gVisor netstack，**不需要 TUN 设备、
// 不需要 root**。桌面版把这一层交给 mihomo.exe 子进程，安卓上没有子进程可用。
type warpBackend struct {
	workDir string

	mu             sync.Mutex
	session        *warp.Session
	psiphonSocksFn func() string
	tunFD          int
	// 单端点握手超时，来自设置里的「连接超时（秒）」。
	handshake time.Duration
	// 账号在第一次连接时解析并缓存；后续连接（换端点、重连）不再走注册。
	accountJSON string
	// 连续整体失败次数。达到 2 就重置本地账号缓存（下次自动重新注册）——
	// Cloudflare 注销设备后的表象和「网络不通」一模一样，只能靠这个兜底。
	accountFailStreak int
	// 地区测速进行中。tunnel-core 的 psi 是**进程内单例**，测速与连接同时跑
	// 会互相踩（真机日志：测速后立刻连接，远程服务器列表 0 字节、1m29s 建不起
	// 隧道）。这里让连接在测速期间明确拒绝，而不是两个流程互相破坏。
	probingRegions atomic.Bool
	// Psiphon 出口的官方 client.config 内容与系统 DNS，由 Kotlin 随包喂入。
	// 为空表示没有随包配置，这时选 Psiphon 会明确报错而不是静默按基础协议走。
	psiphonConfig string
	psiphonDNS    string
	// Psiphon 期望的落地地区（"" = 自动，否则 ISO-2 大写）。只影响下一次连接：
	// tunnel-core 的 EgressRegion 是启动参数，改不了运行中的会话。
	psiphonRegion string
	// 本地 SOCKS5 监听地址（"host:port"，"" = 不开）。
	// 「仅代理」模式靠它给用户一个入口；VPN 模式它是「本地代理 / 局域网共享」的
	// 入口（以前这里被 `stack() != nil` 挡住，VPN 模式下等于永远不开）。
	socksListen string
	// 分流规则（仅代理 / 订阅模式共用规则原文与策略）。nil = 全部走隧道。
	rules      *warp.RuleSet
	rulePolicy string
	ruleText   string
	// OpenVPN 出口（VPN Gate）的候选节点 ID 列表（按尝试顺序）。
	// 空 = 未选择该出口。与 psiphonConfig 一样只在连接前由 Kotlin 下发。
	//
	// 为什么是「列表」而不是单个节点：电脑版实测 VPN Gate 的握手成功率只有
	// 37.5%，只试一个节点的话用户有一多半机会看到「连接失败」。这里按顺序
	// 逐个真握手，第一个能过数据的胜出。
	openvpnIDs     []string
	openvpnLabel   string
	openvpnCountry string
	// openvpnWanted = 用户要求 OpenVPN 出口（与实际有没有可用配置无关）。
	// 分开的原因见 SetOpenVPNExit / Connect 里的注释：不能让「有列表没配置」
	// 变成静默降级。
	openvpnWanted bool
	// ovpnFailed 记录最近失败过的节点（id → 失败时间）。Kotlin 侧给的候选顺序是稳定的，
	// 靠这里把它们跳过去，下一轮才会落到「同国同类的下一个」。
	ovpnFailed map[string]time.Time
	// 注：曾经有过「直连节点 / 经 WARP」两种上游（openvpnUpstream + directBlockedAt），
	// 0.2.3 起只剩经 WARP 一条 —— 见 warp/openvpn.go 里 dialOpenVPNUpstream 的注释。
	// 建系统 VPN 的回调。OpenVPN 必须先握手拿到服务器下发的 ifconfig，
	// 才能用那个地址 establish —— 所以 tun 要由引擎在连接过程中回调 Kotlin 建。
	openvpnTun func(warp.OpenVPNTun) (int, error)
	// 每个协议上一次成功用过的端点（proto -> "ip:port"），落盘在 workDir。
	// 下次连接把它排到候选最前面，避免每次重扫一遍才碰上能过数据的端点。
	lastGood map[string]string
	// 每个协议**整批**验证过能用的端点（proto -> ["ip:port", ...]，好到差），
	// 落盘在 workDir 的 endpoint-pool.json。
	//
	// 与 lastGood 的分工：lastGood 只记「上一次赢的那个」，用于把它提到队首；
	// 这里是「所有实测过能过数据的」，用于让下一轮跳过整池扫描 ——
	// 真机日志里 13 次连接各扫了一遍 29 个端点，赢家每次都不一样，只记冠军
	// 等于每轮都要重新发现一次。
	verified []verifiedEndpoint
	// VPN Gate 节点缓存（OpenVPN 出口的候选池）。懒加载，落盘在 workDir。
	vpnGate *warp.VPNGateCache

	// subExit 是订阅出口的 WARP 上游（netstack 模式 + 内部 SOCKS5）。
	// 0.2.68 起订阅模式直连、不再建 WARP 上游，这个字段只会是 nil；
	// 保留是为了 StopSubExit 的统一收尾逻辑不特判。
	subExit *warp.Session
	// subPorts 是订阅出口的本地端口（controller / mixed），测速与重测用。
	subPorts *subPorts

	// subEgressIP / subEgressCountry 是订阅模式下**出口（赛风 / OpenVPN）**
	// 实测到的出口，不是前置订阅节点的。
	//
	// 为什么要单独存：首页的出口信息以前统一经 mihomo 的 mixed-port 查，而那条
	// 路走的是**前置节点** —— 订阅模式 + OpenVPN 时，界面显示的是前置节点的
	// 104.28.156.124 (SG)（Cloudflare WARP），用户看到就以为「前置还是 WARP」，
	// 而真正的出口是 112.150.223.49 (KR)。真机 2026-11-28 日志。
	subEgressIP      string
	subEgressCountry string
	// subExitNodeID 是原生 OpenVPN 出口（0.2.92）当前实际在用的节点 ID。
	//
	// 老路径把节点记在 Session 里（sess.ovpn），原生路径没有自建 Session，
	// 出口完全活在 mihomo 内部，所以「现在用的是哪个节点」必须单独记一份 ——
	// 它决定了重连时从第几个候选开始试（已经挂掉的放最后）。
	subExitNodeID string
	// subEgressKind 是订阅模式下正在跑的出口类型（"" = 纯节点模式，
	// "psiphon" / "openvpn" = 出口叠加）。
	//
	// 为什么需要它：出口叠加时 mihomo 只当**前置 SOCKS**，它的 /connections
	// 统计的是「出口 → 前置」这段加密后的隧道流量 —— 既不是手机上真实的
	// 上下行（含封装、重传），也可能在出口断流时仍有数字。这种读数比「0」更坏，
	// 因为它会让首页看起来正常、看门狗也以为数据在流动。
	subEgressKind string

	// subDelays 是最近一次延迟测试的**全部结果**（含超时 -1）。
	// 只靠 rank 缓存不够：rank 只存测出延迟的节点，超时节点没有记录，界面就会
	// 把「超时」显示成「未测」（用户真机反馈：测完一堆节点还是「未测」）。
	subDelays map[string]int64

	// subPrepared 是 prepareSubNodes 拉好并解析完的节点（订阅模式直连用）。
	// 必须在系统 VPN 建立**之前**准备：VPN 一开，Go 自己的直连 socket 会被
	// 自己的 tun 抓走（自己抓自己），拉订阅就死了。与电脑版一致：订阅模式
	// 没有 WARP 前置，节点从物理网卡直接拨出。
	subPrepared []map[string]any
	// subPreparedKey 是本轮 prepared 对应的节点缓存 key（订阅 URL 串的 sha1）。
	subPreparedKey string

	// subDelayTesting 为 true 表示「正在逐节点测延迟」。
	//
	// 界面在这段时间里每 400ms 拉一次 subNodeList（为了「测一个显示一个」），
	// 如果每次拉取都按延迟重排，正在看的行会不停跳。所以窗口内保持订阅原序，
	// 测完再排一次。
	subDelayTesting bool

	// subFailed 记住「最近在真实使用中断掉的订阅节点」以及断掉的时间。
	//
	// 为什么需要（2026-11-28 真机「断开重连连不上」）：用户遇到断流后点断开
	// 再连，连接流程又从第一顺位开始试 —— 而第一顺位正是刚断的那个节点
	// （1084-1700 行日志：连续 5 次 i/o timeout 全打在同一个 IP 上），
	// 于是「重连不上」。有这份记忆就能把最近断过的节点排到后面。
	//
	// TTL 给 10 分钟：CDN 前置节点的失效通常持续几分钟到几十分钟，
	// 又不至于把一次偶发抖动变成永久拉黑。
	subFailed map[string]time.Time
}

// setDelayTestRunning 切换「正在测延迟」窗口（subNodeListJSON 会看它决定排不排序）。
func (b *warpBackend) setDelayTestRunning(v bool) {
	b.mu.Lock()
	b.subDelayTesting = v
	b.mu.Unlock()
}

func (b *warpBackend) delayTestRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subDelayTesting
}

// vpnGatePath 是 VPN Gate 节点缓存文件。
//
// 节点接口 30 分钟就会变一轮，但配置原文有 1 MB 上下，不适合塞进
// SharedPreferences；放 filesDir 下的 JSON，随 App 卸载消失。
func (b *warpBackend) vpnGatePath() string {
	return filepath.Join(b.workDir, "vpn-gate-nodes.json")
}

// VPNGateNodesJSON 返回节点列表（不含配置原文），首次调用时读磁盘缓存。
func (b *warpBackend) VPNGateNodesJSON() string {
	b.mu.Lock()
	c := b.vpnGate
	b.mu.Unlock()
	if c == nil {
		c = warp.LoadVPNGateCache(b.vpnGatePath())
		if c == nil {
			return `{"fetchedAt":0,"nodes":[]}`
		}
		b.mu.Lock()
		b.vpnGate = c
		b.mu.Unlock()
	}
	return c.NodesJSON()
}

// VPNGateNodeConfig 按节点 ID 取 .ovpn 原文（连接时用）。
func (b *warpBackend) VPNGateNodeConfig(id string) string {
	b.mu.Lock()
	c := b.vpnGate
	b.mu.Unlock()
	if c == nil {
		c = warp.LoadVPNGateCache(b.vpnGatePath())
		b.mu.Lock()
		b.vpnGate = c
		b.mu.Unlock()
	}
	if c == nil {
		return ""
	}
	for _, n := range c.Nodes {
		if n.ID == id {
			return n.Config
		}
	}
	return ""
}

// RefreshVPNGateNodes 抓一轮节点并落盘。**阻塞**，调用方要放到后台线程。
//
// subMode=true（用户选的是订阅模式）时**不建 WARP**：起一个只有 mixed-port 的
// 临时内核，把订阅节点当前置，经它抓 vpngate.net —— 与电脑版
// subscriptionCarrierConfig 一致。用户已经明确要求过三次「订阅模式只能走订阅
// 节点」，这里不能再偷偷走 WARP。
func (b *warpBackend) RefreshVPNGateNodes(ctx context.Context, subMode bool, report func(string)) (int, error) {
	// 清掉上一轮留下的外层状态（outer / masqueNest / metaAddr）。
	//
	// 真机 2026-11-29 日志（161513）：连续跑「赛风地区测延迟 → VPN Gate 刷新 →
	// 节点测速」三条路径后，awg 变成「握手成功、数据面不通」，18 次尝试里 16 次
	// 是这个错（89%），每条路径都要白烧 30–70 秒预算才回落 masque。而单独跑其中
	// 任何一条时同样的端点却正常 —— 差别就是这一层残留：这些指针指向上一条已经
	// 关闭的会话，新的 UDP 被塞进去就发不出来。
	//
	// 以前只有 connectPsiphon 清（见那边的注释），刷新/测速两条路没清。
	warp.ResetTransient()

	b.mu.Lock()
	handshake := b.handshake
	accountJSON := b.accountJSON
	b.mu.Unlock()
	if handshake <= 0 {
		handshake = defaultHandshakeTimeout
	}

	var (
		underlaySocks   string
		activeSocks     string
		activeSystemVPN bool
	)
	carrierAPI := 0
	if subMode {
		socks, api, stop, err := b.startSubCarrier(ctx, report)
		if err != nil {
			return 0, err
		}
		defer stop()
		underlaySocks, carrierAPI = socks, api
	} else {
		activeSocks = b.SocksAddr()
		b.mu.Lock()
		hasSess := b.session != nil
		curFD := b.tunFD
		b.mu.Unlock()
		if hasSess && activeSocks == "" && curFD > 0 && warp.HostInSystemTunnel() {
			activeSystemVPN = true
		}
		// 只有当前没有可直接复用的活跃隧道时，才去准备临时 WARP 账号；
		// 不过即使活跃隧道抓取失败回退到临时 WARP，也依然需要先备好账号，所以
		// 非订阅模式下缓存账号存在就直接加载（无网络消耗）。
		raw, err := warp.LoadOrRegisterAccount(ctx, b.accountPath(), accountJSON, report)
		if err != nil && activeSocks == "" && !activeSystemVPN {
			return 0, err
		}
		if err == nil {
			b.mu.Lock()
			b.accountJSON = raw
			b.mu.Unlock()
		}
	}

	// 读取本地已有节点缓存与近期失败记录，让本轮抓取能跨源/跨时间片去重合并并剔除坏点。
	var existingNodes []warp.VPNGateNode
	var existingAt int64
	if prev := warp.LoadVPNGateCache(b.vpnGatePath()); prev != nil {
		existingNodes = prev.Nodes
		existingAt = prev.FetchedAt
	}
	excludeIDs := b.recentFailedOpenVPNIDs()

	fetch := func() ([]warp.VPNGateNode, error) {
		return warp.FetchVPNGate(ctx, warp.VPNGateFetchOptions{
			UnderlayProto:    "awg",
			UnderlayPrefer:     b.preferEndpoint("awg"),
			UnderlayPreferList: b.loadVerified("awg", 8),
			UnderlayOnVerified: func(endpoint string, bps int64) {
				b.rememberVerified("awg", endpoint, bps)
			},
			UnderlayOnDead: func(endpoint string) {
				b.forgetEndpointIf("awg", endpoint)
				b.forgetVerifiedEndpoint("awg", endpoint)
			},
			UnderlaySocks:     underlaySocks,
			UseActiveSocks:    activeSocks,
			UseActiveVPN:      activeSystemVPN,
			ExistingNodes:     existingNodes,
			ExistingFetchedAt: existingAt,
			ExcludeIDs:        excludeIDs,
			HandshakeTimeout:  handshake,
			// 40s：vpngate.net 经 WARP 到日本再回源，实测经常 20s 以上；
			// 20s 会在「其实能拉到」的情况下报超时。
			Timeout: 40 * time.Second,
			Report:  report,
		})
	}
	nodes, err := fetch()
	if err != nil && subMode && carrierAPI > 0 {
		// 前置节点死了就换一个再抓一次：临时内核的 select 组默认用第一个节点，
		// 而公共订阅的第一个节点经常是死的。
		b.mu.Lock()
		frontNodes := append([]map[string]any(nil), b.subPrepared...)
		b.mu.Unlock()
		// 载体默认用组里第一个节点，轮换时必须把它标成「已试过」，
		// 否则 rotateSubFront 会把同一个死节点再切一次。
		triedFront := map[string]bool{}
		if names := subNames(frontNodes); len(names) > 0 {
			triedFront[names[0]] = true
		}
		if name, ok := b.rotateSubFront(carrierAPI, frontNodes, triedFront); ok {
			report(fmt.Sprintf("订阅模式：换前置节点「%s」再抓一次…", name))
			nodes, err = fetch()
		}
	}
	// 这里**不重置账号**：账号是启动时注册好、缓存在本机的，用户明确不接受
	// 「每次刷新都重新注册一台设备」。刷新失败时只报告原因（协议回退已经在
	// dialFetchUnderlay 里做过），把「换协议」和「换账号」彻底分开。
	if err != nil {
		if !subMode {
			// 失败多半是「缓存的那个端点能握手、数据面半死」：把它清掉，
			// 下一次刷新才不会又从一个坏端点开始。
			b.forgetAllEndpoints()
		}
		return 0, err
	}
	// 抓取用的临时隧道会把 awg 的成功端点记下来吗？没有 —— 它不落 lastGood，
	// 这里也不必补记：它只是抓列表，不代表用户接下来要走这个端点。
	c := &warp.VPNGateCache{FetchedAt: time.Now().UnixMilli(), Nodes: nodes}
	if err := warp.SaveVPNGateCache(b.vpnGatePath(), c); err != nil {
		return len(nodes), fmt.Errorf("节点已抓取（%d 个）但写缓存失败: %w", len(nodes), err)
	}
	b.mu.Lock()
	b.vpnGate = c
	b.mu.Unlock()
	return len(nodes), nil
}

// PrepareAccounts 在建系统 VPN **之前**把账号准备好（必要时注册）。
//
// 顺序很重要：VpnService.establish() 之后，系统的 DNS 查询会被路由进 tun，而
// 那时隧道还没通 —— 注册请求的域名解析直接失败。真机日志里 MASQUE 连不上就是
// 这一条（`lookup api.cloudflareclient.com: no such host`）。
func (b *warpBackend) PrepareAccounts(ctx context.Context, proto string, report func(string)) error {
	if proto == "" {
		proto = "awg"
	}
	// 只为让 EnsureMasqueAccount 知道凭据路径；**不能**用完整的 Apply：
	// 那会把 metaAddr 一起清掉，导致紧接着的连接必须重做一次 DNS 解析，
	// 解析失败就会把好隧道误判成「数据面不通」。
	warp.SetCredsPaths(
		filepath.Join(b.workDir, "masque.json"),
		filepath.Join(b.workDir, "masque-outer.json"),
		filepath.Join(b.workDir, "outer.json"),
	)

	b.mu.Lock()
	accountJSON := b.accountJSON
	b.mu.Unlock()
	raw, err := warp.LoadOrRegisterAccount(ctx, b.accountPath(), accountJSON, report)
	if err != nil {
		return fmt.Errorf("注册 WARP 账号失败：%w", err)
	}
	b.mu.Lock()
	b.accountJSON = raw
	b.mu.Unlock()

	if strings.HasPrefix(proto, "masque") {
		if err := warp.EnsureMasqueAccount(ctx, report); err != nil {
			return fmt.Errorf("注册 MASQUE 账号失败：%w", err)
		}
	}
	return nil
}

// SetOpenVPNExit 选择 OpenVPN 出口。enabled=false 时清空，回到普通会话。
//
// ids 是 VPN Gate 节点 ID（按尝试顺序）；配置原文由引擎自己从节点缓存里取，
// 不需要经过 Kotlin（一份 .ovpn 约 13 KB，来回搬没有意义）。
func (b *warpBackend) SetOpenVPNExit(enabled bool, ids []string, label, country string) {
	b.mu.Lock()
	// enabled 记的是「用户要 OpenVPN 出口」这件事，ids 记的是「眼下有几份能用的
	// 配置」。两者必须分开：ids 为空时若把 enabled 也当 false，连接就会静默
	// 退回普通隧道（见 connect 里的同名判断）。
	b.openvpnWanted = enabled
	if enabled {
		b.openvpnIDs = append([]string(nil), ids...)
		b.openvpnLabel, b.openvpnCountry = label, country
	} else {
		b.openvpnIDs, b.openvpnLabel, b.openvpnCountry = nil, "", ""
	}
	b.mu.Unlock()
}

// isCurrentEgress 判断某个 OpenVPN 节点 ID 是不是「当前正在用的出口」。
//
// 用途只有一个：**取证**。OpenVPN 服务端通常只保留同证书的一条会话，用同一份
// 证书再握手一次会把手上那条踢掉（表现：用一会儿突然 EOF，重连又能连上）。
// 后台测速恰好会对候选节点做真实握手 —— 如果测到当前出口自己，就会自伤。
//
// 为什么现在只记日志不改行为：真机日志里每次断开前都有探测活动，但那些探测
// 走的是 `订阅出口[前置节点]`，一个字节都不经过 OpenVPN 出口，和出口无关。
// 只有真的二次登录才能解释 EOF，而这一点还没有现场证据。按「先取证再动手」
// 的约定，先把事实变成可观测的日志，确认之后再决定要不要跳过（用户要求）。
//
// 判定口径：openvpnIDs 是「本次连接可尝试的候选，按顺序」，第一个即当前出口
// （真机日志：候选 1 个 + 出口标签 4/4 次一致）。配置 ID 与节点名不同，
// 这里两种都比一次，宁可多报一行日志，也不要漏掉。
func (b *warpBackend) isCurrentEgress(id string) bool {
	if id == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.openvpnWanted || len(b.openvpnIDs) == 0 {
		return false
	}
	// 第一个就是当前在用的那个（见函数注释的口径说明）。
	if b.openvpnIDs[0] == id {
		return true
	}
	// 也容忍按名字匹配：调用方可能传节点名而不是配置 ID。
	if b.openvpnLabel != "" && b.openvpnLabel == id {
		return true
	}
	for _, want := range b.openvpnIDs {
		if want == id {
			return true
		}
	}
	return false
}

// SetOpenVPNTunProvider 装上「用服务器下发参数建系统 VPN」的回调。
func (b *warpBackend) SetOpenVPNTunProvider(fn func(warp.OpenVPNTun) (int, error)) {
	b.mu.Lock()
	b.openvpnTun = fn
	b.mu.Unlock()
}

// connectOpenVPN 建「基础隧道（WARP）+ OpenVPN 节点」出口。
//
// 出口 IP/国家来自经新 tun 的一次真实 HTTPS（见 warp/openvpn.go），
// 所以界面显示的是节点自己的出口，而不是 WARP 的。
func (b *warpBackend) connectOpenVPN(
	ctx context.Context, req Request, report func(string),
	handshake time.Duration, tunFD int) (Result, error) {

	b.mu.Lock()
	ids := append([]string(nil), b.openvpnIDs...)
	country := b.openvpnCountry
	prepare := b.openvpnTun
	socksListen := b.socksListen
	b.mu.Unlock()

	if len(ids) == 0 {
		return Result{}, fmt.Errorf("没有选择 OpenVPN 节点")
	}
	// **原生出站不需要 TunProvider**（0.2.93）：它自己 newIPStack，不向系统要网卡。
	// 老路径必须有 prepare 才能建 tun，所以这个检查只对老路径有意义。

	// 原生路径：tun 已经由 Kotlin 建好（openvpnTunProvider 那一路），
	// 我们直接把它交给 mihomo 的 tun 入站，出口用原生 openvpn 出站。
	if tunFD > 0 && socksListen != "" {
		return b.connectNativeOpenVPNWARPMode(ctx, req, report, tunFD, socksListen)
	}
	if prepare == nil {
		return Result{}, fmt.Errorf("引擎没有装 OpenVPN 建 tun 回调（Kotlin 侧未设置 TunProvider）")
	}

	// 按顺序逐个真握手。实测 VPN Gate 只有约四成节点能完成握手，只试一个
	// 等于把网络质量的随机性直接甩给用户；这里最多试 openvpnMaxTries 个。
	const openvpnMaxTries = 5
	prefer := b.preferEndpoint(req.Proto)
	preferList := b.loadVerified(req.Proto, 8)
	ids = b.freshOpenVPNIDs(ids, report)

	tried := 0
	var lastErr error
	for _, id := range ids {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if tried >= openvpnMaxTries {
			break
		}
		cfg := b.VPNGateNodeConfig(id)
		if cfg == "" {
			report(fmt.Sprintf("节点 %s 的配置不在缓存里，跳过", id))
			continue
		}
		tried++
		report(fmt.Sprintf("尝试 OpenVPN 节点 %s（第 %d/%d 个）", id, tried, min(len(ids), openvpnMaxTries)))
		sess, err := warp.DialOpenVPN(ctx, warp.OpenVPNOptions{
			Config:           cfg,
			Label:            id,
			UnderlayProto:    req.Proto,
			UnderlayEndpoint: req.Endpoint,
			UnderlayPrefer:   prefer,
			UnderlayPreferList: preferList,
			UnderlayOnVerified: func(endpoint string, bps int64) {
				b.rememberVerified(req.Proto, endpoint, bps)
			},
			IPv6:             req.IPv6,
			HandshakeTimeout: handshake,
			VerifyTimeout:    10 * time.Second,
			Budget:           60 * time.Second,
			// 上游速度地板：端点池里 17 MB/s 和 0.7 MB/s 的端点同时存在，
			// 以前只取「第一个能过验证的」，速度全看运气。
			MinSpeedBps: 1_500_000,
			SpeedTries:  2,
			PrepareTun:  prepare,
			// 本地代理 / 局域网共享（节点出口时也要能开）。
			SocksListen: socksListen,
			Report:      report,
		})
		if err == nil {
			b.rememberEndpoint(req.Proto, sess.Endpoint)
			b.clearOpenVPNFailure(id)

			// 出口国家以实测为准；节点列表里自报的国家只在实测解析不到时兜底。
			exitCountry := sess.Country
			if exitCountry == "" {
				exitCountry = country
			}
			b.mu.Lock()
			b.session = sess
			b.mu.Unlock()
			return Result{
				ExitIP:   sess.ExitIP,
				Country:  exitCountry,
				Endpoint: sess.Endpoint,
				Egress:   "openvpn",
			}, nil
		}
		lastErr = err
		report(fmt.Sprintf("节点 %s 失败：%v", id, err))
		b.markOpenVPNFailed(id)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有任何可用节点配置")
	}
	// %w 不是笔误：外层要靠 errors.Is 区分「节点/系统侧失败」和「WARP 账号失效」。
	// 用 %v 的时候，「Android 侧建 tun 失败」会被当成账号问题，两次之后把好账号删了
	// —— 用户看到的就是「每次启动都在重新注册 WARP 账号」。
	return Result{}, fmt.Errorf("试了 %d 个 OpenVPN 节点都失败（最后一个错误：%w）", tried, lastErr)
}

// connectOpenVPNWithUnderlay 订阅模式下的 OpenVPN 出口：不经 WARP，经订阅节点
// （mihomo 的 mixed-port SOCKS）拨 VPN Gate 服务器。数据路径与电脑版一致：
// 客户端 → tun ← OpenVPN → SOCKS(mihomo) → 订阅节点 → VPN Gate → 目标。
//
// frontAPI / frontNodes 非空时，每个节点失败后会**换一个前置订阅节点**再试：
// 真机日志（2026-11-28）里同一个前置「优选域名-01」连续两次握手超时，而换节点
// 后立刻能连 —— 失败的大头是前置，不是 VPN Gate 节点。
func (b *warpBackend) connectOpenVPNWithUnderlay(
	ctx context.Context, report func(string), handshake time.Duration, tunFD int, underlaySocks string,
	frontAPI int, frontNodes []map[string]any,
) (Result, error) {
	b.mu.Lock()
	ids := append([]string(nil), b.openvpnIDs...)
	country := b.openvpnCountry
	prepare := b.openvpnTun
	socksListen := b.socksListen
	b.mu.Unlock()

	if len(ids) == 0 {
		return Result{}, fmt.Errorf("没有选择 OpenVPN 节点")
	}
	if prepare == nil {
		return Result{}, fmt.Errorf("引擎没有装 OpenVPN 建 tun 回调（Kotlin 侧未设置 TunProvider）")
	}
	const openvpnMaxTries = 5
	ids = b.freshOpenVPNIDs(ids, report)

	tried := 0
	var lastErr error
	triedFront := map[string]bool{}
	for _, id := range ids {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if tried >= openvpnMaxTries {
			break
		}
		cfg := b.VPNGateNodeConfig(id)
		if cfg == "" {
			report(fmt.Sprintf("节点 %s 的配置不在缓存里，跳过", id))
			continue
		}
		// 换前置：第一个节点失败之后，每次尝试都先切到下一个订阅节点。
		// 不换的话「重试」只是拿同一个死前置再撞一次（真机日志里连续两次
		// 4s 超时，白等 8 秒）。
		if tried > 0 && frontAPI > 0 {
			if name, ok := b.rotateSubFront(frontAPI, frontNodes, triedFront); ok {
				report(fmt.Sprintf("订阅模式：换前置节点「%s」再试 OpenVPN…", name))
			}
		}
		tried++
		report(fmt.Sprintf("尝试 OpenVPN 节点 %s（第 %d/%d 个）", id, tried, min(len(ids), openvpnMaxTries)))
		sess, err := warp.DialOpenVPN(ctx, warp.OpenVPNOptions{
			Config:           cfg,
			Label:            id,
			UnderlayProto:    "subscription",
			UnderlaySocks:    underlaySocks,
			HandshakeTimeout: handshake,
			VerifyTimeout:    10 * time.Second,
			Budget:           60 * time.Second,
			PrepareTun:       prepare,
			SocksListen:      socksListen,
			// 同一节点重试前先换一个订阅前置：用户钉死一个出口节点时（日志里
			// 「试了 1 个 OpenVPN 节点」），不换前置的话重试等于再撞一次同一堵墙。
			OnRetry: func() bool {
				_, ok := b.rotateSubFront(frontAPI, frontNodes, triedFront)
				return ok
			},
			Report: func(s string) { report("[openvpn] " + s) },
		})
		if err == nil {
			b.clearOpenVPNFailure(id)
			exitCountry := sess.Country
			if exitCountry == "" {
				exitCountry = country
			}
			b.mu.Lock()
			b.session = sess
			b.mu.Unlock()
			return Result{ExitIP: sess.ExitIP, Country: exitCountry, Endpoint: sess.Endpoint, Egress: "openvpn"}, nil
		}
		lastErr = err
		report(fmt.Sprintf("节点 %s 失败：%v", id, err))
		b.markOpenVPNFailed(id)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有任何可用节点配置")
	}
	return Result{}, fmt.Errorf("试了 %d 个 OpenVPN 节点都失败（最后一个错误：%w）", tried, lastErr)
}

// openvpnFailTTL 是节点失败记忆的有效期。
//
// 太短（比如 1 分钟）等于没有：用户手动重连会立刻又撞上同一个死节点；
// 太长（比如 1 小时）会把只是临时抖动的节点长期拉黑。
const openvpnFailTTL = 10 * time.Minute

func (b *warpBackend) markOpenVPNFailed(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ovpnFailed == nil {
		b.ovpnFailed = make(map[string]time.Time, 8)
	}
	b.ovpnFailed[id] = time.Now()
}

func (b *warpBackend) clearOpenVPNFailure(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.ovpnFailed, id)
}

func (b *warpBackend) recentFailedOpenVPNIDs() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.ovpnFailed) == 0 {
		return nil
	}
	now := time.Now()
	out := make(map[string]bool, len(b.ovpnFailed))
	for id, at := range b.ovpnFailed {
		if now.Sub(at) < openvpnFailTTL {
			out[id] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// freshOpenVPNIDs 过滤掉 openvpnFailTTL 内失败过的节点。
//
// 全都失败过时（例如用户刚切到一个整体不可用的国家）清空记忆、原样返回：
// 宁可再试一遍，也不要让「再点一次连接」变成永远没有候选。
func (b *warpBackend) freshOpenVPNIDs(ids []string, report func(string)) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.ovpnFailed) == 0 {
		return ids
	}
	now := time.Now()
	fresh := make([]string, 0, len(ids))
	skipped := 0
	for _, id := range ids {
		if at, ok := b.ovpnFailed[id]; ok && now.Sub(at) < openvpnFailTTL {
			skipped++
			continue
		}
		fresh = append(fresh, id)
	}
	if len(fresh) == 0 {
		report(fmt.Sprintf("全部 %d 个候选都在 %v 内失败过，清空失败记忆后重试", len(ids), openvpnFailTTL))
		b.ovpnFailed = make(map[string]time.Time, 8)
		return ids
	}
	if skipped > 0 {
		report(fmt.Sprintf("跳过 %d 个最近失败过的节点（%v 内不重试）", skipped, openvpnFailTTL))
	}
	return fresh
}

// OpenVPNProbe 是一次「真握手 + 真下载」的结果。
type OpenVPNProbe struct {
	ID string `json:"id"`
	// MS 是真实 OpenVPN 握手耗时。
	MS int64 `json:"ms"`
	// Bps 是握手后经该节点下载实测的吞吐（字节/秒）；0 = 握手成功但测不出。
	Bps int64 `json:"bps,omitempty"`
	// Note 是「握手成功但没测到速度」的具体原因（DNS/TCP/TLS/没数据），只写日志。
	Note string `json:"-"`
	// Upstream 表示这次失败发生在**外层拨号**（我们连不到节点），不是节点拒绝。
	//
	// 两者的处理完全不同：节点拒绝（AUTH_FAILED / 握手被拒）说明它真的不可用，
	// 进 10 分钟黑名单；外层超时说明我们自己的前置没通，节点的真实状态未知，
	// 绝不能记账 —— 否则 WARP 上游抖一下就把整批节点拉黑了。
	Upstream bool   `json:"upstream,omitempty"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

// isUnderlayFailure 判断一次节点失败是否**没有拿到节点的结论**。
//
// 真机日志（2026-12-01 003553）里 48 个失败的两个大类：
//
//	经 WARP 连接节点失败: context deadline exceeded   19  ← 我们拨不到（前置没通）
//	OpenVPN 握手失败: read hard reset response after 11 retransmits:
//	                 context deadline exceeded         6  ← 传输层还在重传，时间到了被掐
//	OpenVPN 握手失败: context deadline exceeded        6  ← 同上
//	OpenVPN 握手失败: AUTH_FAILED                     15  ← 节点明确拒绝，这才是真死
//
// 前两类共 31 个**都不是节点的结论**：32 个失败节点的耗时全都打满 12s，
// 说明它们是「时间到了」而不是「对面说了不行」。只有 AUTH_FAILED（以及
// 明确的协议拒绝）才是节点真实的回应。
//
// 所以判据是「有没有拿到明确的拒绝」：没有 → 未判定，不进黑名单。
func isUnderlayFailure(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	// 外层拨号没通 / 前置能力未开启：节点状态完全未知，不能拉黑。
	if strings.Contains(s, "连接节点失败") ||
		strings.Contains(s, "未开启 UDP 转发") ||
		strings.Contains(s, "UDP ASSOCIATE") ||
		strings.Contains(s, "订阅模式下只支持 TCP 节点") {
		return true
	}
	// 超时类：时间到了被我们掐掉，不是对端的结论。
	if strings.Contains(s, "context deadline exceeded") ||
		strings.Contains(s, "timeout") ||
		strings.Contains(s, "i/o timeout") {
		return true
	}
	return false
}

// TestOpenVPNNodes 对一组节点做**真实 OpenVPN 握手**测试：只握手，不建系统 VPN、
// 不验证数据面、不动当前连接。
//
// 为什么需要它：列表里显示的「延迟」是 api/iphone 同域名的 TCP 连接时间，
// 跟这个节点能不能握手、握手多久基本无关。2026-11-01 用户实测：列表显示
// 193~214ms 的三个美国节点全部连不上（两个控制通道无响应、一个握手成功但
// 不转发流量），而 JP/KR 节点多的国家能连上 —— 只有真握手才分得清。
//
// 上游只用一条并复用（见 warp.OpenUnderlay）：重拨一次要扫 28 个端点、最多 60s，
// 为每个节点各拨一次完全没必要。订阅模式已连接时改用订阅节点前置（mixed-port），
// 因为用户随后连接走的就是那条路。
//
// 结果同时记账：握手失败的进 10 分钟失败记忆，连接时直接跳过；成功的清掉记忆。
func (b *warpBackend) TestOpenVPNNodes(
	ctx context.Context, ids []string, proto string,
	handshake time.Duration, subMode bool, report func(string),
) ([]OpenVPNProbe, error) {
	if len(ids) == 0 {
		return nil, errors.New("没有要测试的节点")
	}
	// 见 RefreshVPNGateNodes 开头的说明：这条路径同样要清外层残留，
	// 否则 awg 会成片「握手成功、数据面不通」，每个节点都白等到超时。
	warp.ResetTransient()
	cfgByID := make(map[string]string, len(ids))
	order := make([]string, 0, len(ids))
	for _, id := range ids {
		cfg := b.VPNGateNodeConfig(id)
		if cfg == "" {
			continue
		}
		cfgByID[id] = cfg
		order = append(order, id)
	}
	if len(order) == 0 {
		return nil, errors.New("这些节点的配置都不在缓存里，先刷新节点列表")
	}
	if handshake <= 0 {
		handshake = defaultHandshakeTimeout
	}
	// 订阅模式已经连上（内核在跑）时，握手测速必须走**订阅节点前置**：
	// 用户随后就是经前置连这些节点的，经 WARP 测出来的结果与真实链路无关
	// （真机日志里成片「经 WARP 连接节点失败: context deadline exceeded」，
	// 而同一节点经订阅前置能连上）。没连订阅时仍用 WARP 上游。
	frontSocks := b.subFrontSocks()
	if subMode && frontSocks == "" {
		// 订阅模式但没连接：起一个临时内核当载体，仍然不走 WARP。
		socks, _, stop, cerr := b.startSubCarrier(ctx, report)
		if cerr != nil {
			return nil, fmt.Errorf("订阅模式下的握手测速需要订阅节点当前置：%w", cerr)
		}
		defer stop()
		frontSocks = socks
	}
	var under *warp.Session
	var err error
	if frontSocks != "" {
		report(fmt.Sprintf("准备测 %d 个节点的真实握手（经订阅节点前置 %s，不建 WARP）…", len(order), frontSocks))
	} else {
		report(fmt.Sprintf("准备测 %d 个节点的真实握手（先建一条 WARP 上游，随后复用）…", len(order)))
		under, err = warp.OpenUnderlayWithFallback(ctx, warp.OpenVPNOptions{
			UnderlayProto:    proto,
			UnderlayPrefer:   b.preferEndpoint(proto),
			UnderlayPreferList: b.loadVerified(proto, 8),
			UnderlayOnVerified: func(endpoint string, bps int64) {
				b.rememberVerified(proto, endpoint, bps)
			},
			HandshakeTimeout: handshake,
			// 出口验证现在先试 IP 字面量（不需要 DNS），1-2 秒就能出结论；
			// 6s 足够两个 IP 档各试一次，失败也能更快换端点（原来 8s 被 DNS 吃满，
			// 60s 预算只够试 3-4 个端点）。
			VerifyTimeout: 6 * time.Second,
			Budget:        60 * time.Second,
			Report:        report,
		})
		if err != nil {
			return nil, err
		}
	}
	defer under.Close()

	// 并发 8、单节点 12s（2026-11-25 真机调回 12s）：
	//
	// 上一版压到 7s 是为了缩短总时长，代价是**成片误杀**——那天 7 个节点里
	// 5 个的失败原因是 `read hard reset response after 6 retransmits:
	// context deadline exceeded`，也就是「传输层还在重传、时间到了被我们掐掉」，
	// 而唯一成功的那个握手用了 4516ms（离 7s 只差 2.5s）。用户的原话是
	// 「不允许误杀节点」，所以宁可总时长多一点：
	//   8 个 worker × 12s → 7 个节点约 12s、96 个节点约 2.5 分钟（只有全部
	//   节点都超时才这么慢；能握手的几秒就返回）。
	const probeTimeout = 12 * time.Second
	// 并发 8：每个节点是「握手 + 2s 测速」，98 个最坏约 98×(10+2)/8 ≈ 2.5 分钟。
	const workers = 8
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	results := make(map[string]OpenVPNProbe, len(order))
dispatch:
	for _, id := range order {
		if ctx.Err() != nil {
			report("测速已停止，剩余节点不再测")
			break dispatch
		}
		// 8 个 worker 全忙时 `sem <-` 会一直阻塞：以前 ctx 已经取消了也照样
		// 卡在这里，整次调用永远不返回，界面就一直停在「测试中…」。
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			report("测速已停止，剩余节点不再测")
			break dispatch
		}
		id, cfg := id, cfgByID[id]
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// 握手 + 真下载：只测握手的话，界面上「3341ms」这种数字看不出
			// 「能握手但只有几 KB/s」的节点，而那正是用户最需要筛掉的。
			//
			// 预算 12s 是**整次测速**（每条流各自 TCP+TLS+首字节，然后预热 0.8s +
			// 采样 2s）。2026-11-09 起测速改成「4 条并发流 + 稳态窗口」，与
			// speedtest 同口径：单流在跨境链路上只能测到真实值的几十分之一
			//（真机：日本家宽节点单流 70 KB/s，speedtest 实测 17 Mbps）。
			// 时间从这个预算里出，所以给 12s；测速本身还有并发槽位
			//（见 warp.measureThroughOpenVPN）。
			started := time.Now()
			var d time.Duration
			var bps int64
			var stage string
			var perr error
			// **是否在测「当前正在用的那个出口节点」**（2026-11-30）。
			//
			// 为什么必须记：OpenVPN 服务端通常只保留同证书的一条会话，第二次
			// 握手会把手上的那条踢掉 —— 表现就是「用一会儿突然 EOF，重连后又
			// 能连上」。真机日志里每次断开前都有探测/测速活动，需要能区分
			// 「只是探测（走前置节点，与出口无关）」和「真的二次登录了同一个节点」。
			//
			// 这里只**记录**，不改变行为：先取证，确认是不是这条路径再决定
			// 要不要跳过（用户明确要求「先别改，等验证完再说」）。
			if b.isCurrentEgress(id) {
				report(fmt.Sprintf(
					"[测速] 注意：正在测的节点「%s」就是当前 OpenVPN 出口 —— "+
						"这一步会用同一份证书再握手一次，可能踢掉正在用的会话", id))
			}
			if frontSocks != "" {
				d, bps, stage, perr = warp.ProbeOpenVPNSpeedViaSOCKS(ctx, frontSocks, cfg, probeTimeout, 12*time.Second)
			} else {
				d, bps, stage, perr = warp.ProbeOpenVPNSpeed(ctx, under, cfg, probeTimeout, 12*time.Second)
			}
			if b.isCurrentEgress(id) {
				report(fmt.Sprintf(
					"[测速] 上面这个节点是当前出口：测速结束（%v，%d B/s），"+
						"若随后出现 EOF 应与这次重复登录有关", perr, bps))
			}
			p := OpenVPNProbe{ID: id, MS: d.Milliseconds(), Bps: bps, OK: perr == nil}
			if perr == nil && bps <= 0 {
				// 「握手成功但没测到速度」必须说清是哪一步失败：DNS/TCP/TLS 还是
				// 真的没数据。只写「速度未测」的话，下次还是没法判断。
				p.Note = stage
			}
			if perr != nil {
				p.Error = perr.Error()
				p.Upstream = isUnderlayFailure(perr)
				// **上游没接通不等于节点坏了**（0.2.96）。
				//
				// 真机日志（2026-12-01 003553）里 48 个失败节点中 19 个是
				// `经 WARP 连接节点失败: context deadline exceeded` —— 这是我们
				// 拨不到节点，节点的真实状态未知。把它们也拉黑 10 分钟，等于
				// 「WARP 前置抖了一下，整批节点被判死」，用户看到的就是
				// 「我总感觉有些能用的节点被判超时了」。
				//
				// 所以这一支只报告、不记账：下一轮连接照样会试它们。
				if !p.Upstream {
					b.markOpenVPNFailed(id)
				} else {
					b.clearOpenVPNFailure(id)
				}
			} else {
				b.clearOpenVPNFailure(id)
			}
			mu.Lock()
			results[id] = p
			done++
			n := done
			mu.Unlock()
			// 带上单节点总耗时：下次再出现「卡在 N/M」时，能直接看出是某个
			// 节点拖住了 worker，还是整体停摆。
			report(fmt.Sprintf("握手测试 %d/%d：%s %s（%.1fs）",
				n, len(order), id, probeSummary(p), time.Since(started).Seconds()))
		}()
	}
	wg.Wait()

	out := make([]OpenVPNProbe, 0, len(order))
	for _, id := range order {
		if p, ok := results[id]; ok {
			out = append(out, p)
		}
	}
	okCount := 0
	for _, p := range out {
		if p.OK {
			okCount++
		}
	}
	if ctx.Err() != nil {
		report(fmt.Sprintf("测速已停止：完成 %d/%d 个，%d 个能握手（已测结果保留）",
			len(out), len(order), okCount))
	} else {
		report(fmt.Sprintf("握手测试完成：%d 个节点里 %d 个能握手", len(out), okCount))
	}
	// 中途停止不算失败：已测出的结果照样交给 UI 落盘，下次排序能用上。
	return out, nil
}

// preferResponsive 把「本轮延迟测试有响应（>0）」的节点稳定地排到前面。
// 只在**没有 rank 缓存**时用（有缓存时那一份就是按实测速度排的，更准）。
// 只是重排，不丢节点：没响应/没测过的保持原顺序跟在后面 —— 它们的「超时」
// 可能只是当轮 DNS 抖动，连接时仍值得一试。
func (b *warpBackend) preferResponsive(nodes []map[string]any) []map[string]any {
	b.mu.Lock()
	delays := make(map[string]int64, len(b.subDelays))
	for k, v := range b.subDelays {
		delays[k] = v
	}
	// 最近断过的节点（TTL 内）单独拎出来垫底，见 subFailed 的注释。
	failed := make(map[string]bool, len(b.subFailed))
	now := time.Now()
	for k, at := range b.subFailed {
		if now.Sub(at) < subFailTTL {
			failed[k] = true
		}
	}
	b.mu.Unlock()
	if len(delays) == 0 && len(failed) == 0 {
		return nodes
	}
	good := make([]map[string]any, 0, len(nodes))
	rest := make([]map[string]any, 0, len(nodes))
	bad := make([]map[string]any, 0, len(nodes))
	for _, n := range nodes {
		name, _ := n["name"].(string)
		switch {
		case failed[name]:
			bad = append(bad, n)
		case delays[name] > 0:
			good = append(good, n)
		default:
			rest = append(rest, n)
		}
	}
	if len(good) == 0 && len(bad) == 0 {
		return nodes
	}
	// 有响应的一组按延迟升序：用户要的就是「延迟最低的第一个先连」。
	// 不排的话 order 完全取决于订阅原序，测出来的延迟就白测了。
	sort.SliceStable(good, func(i, j int) bool {
		a, _ := good[i]["name"].(string)
		c, _ := good[j]["name"].(string)
		return delays[a] < delays[c]
	})
	out := make([]map[string]any, 0, len(nodes))
	out = append(out, good...)
	out = append(out, rest...)
	out = append(out, bad...)
	return out
}

// subFailTTL 是「刚断过的节点」被排到后面的有效期。
const subFailTTL = 10 * time.Minute

// markSubNodeFailed 记录一个刚在真实使用中失败的订阅节点（连接失败 / 断流）。
func (b *warpBackend) markSubNodeFailed(name string) {
	if name == "" {
		return
	}
	b.mu.Lock()
	if b.subFailed == nil {
		b.subFailed = make(map[string]time.Time, 8)
	}
	b.subFailed[name] = time.Now()
	b.mu.Unlock()
}

// clearSubNodeFailed 把一个「后来验证确实能用」的节点从失败名单里撤掉。
func (b *warpBackend) clearSubNodeFailed(name string) {
	if name == "" {
		return
	}
	b.mu.Lock()
	delete(b.subFailed, name)
	b.mu.Unlock()
}

// containsName 判断节点列表里有没有这个名字。
func containsName(nodes []map[string]any, name string) bool {
	for _, n := range nodes {
		if s, _ := n["name"].(string); s == name {
			return true
		}
	}
	return false
}

// probeSummary 是日志里每个节点的一句话结果。
func probeSummary(p OpenVPNProbe) string {
	if p.OK {
		if p.Bps > 0 {
			return fmt.Sprintf("握手成功 %dms · ≈%d KB/s", p.MS, p.Bps/1024)
		}
		if p.Note != "" {
			return fmt.Sprintf("握手成功 %dms · 速度未测（%s）", p.MS, p.Note)
		}
		return fmt.Sprintf("握手成功 %dms · 速度未测", p.MS)
	}
	if p.Upstream {
		// 明确写「未判定」：这条不是节点的结论，是我们前置没通。
		// 用户看到的「有些能用的节点被判超时」大半是这一类。
		return "未判定（前置未接通：" + p.Error + "）"
	}
	return "失败：" + p.Error
}

// lastGoodPath 是「上次成功端点」缓存文件。放在 App 私有目录，随 App 卸载消失。
func (b *warpBackend) lastGoodPath() string {
	return filepath.Join(b.workDir, "last-endpoint.json")
}

// preferEndpoint 取出某协议上次成功的端点（没有则为空串）。
func (b *warpBackend) preferEndpoint(proto string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastGood == nil {
		b.lastGood = loadEndpointCache(b.lastGoodPath())
	}
	return b.lastGood[proto]
}

// rememberEndpoint 记下某协议本次成功的端点并落盘。
func (b *warpBackend) rememberEndpoint(proto, endpoint string) {
	if proto == "" || endpoint == "" {
		return
	}
	b.mu.Lock()
	if b.lastGood == nil {
		b.lastGood = loadEndpointCache(b.lastGoodPath())
	}
	if b.lastGood[proto] == endpoint {
		b.mu.Unlock()
		return
	}
	b.lastGood[proto] = endpoint
	snapshot := make(map[string]string, len(b.lastGood))
	for k, v := range b.lastGood {
		snapshot[k] = v
	}
	b.mu.Unlock()
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(b.lastGoodPath()), 0o755)
	_ = os.WriteFile(b.lastGoodPath(), data, 0o600)
}

// forgetEndpoint 把某协议的上次成功端点从缓存里删掉。
//
// 自动重连时用它：那个端点刚刚被判定死掉，还留着它只会让下一轮**先试同一个**
// —— 用户看到的就是「一直卡在同一个断点上，不会自动换点」。
// forgetEndpointIf 在 lastGood[proto] 刚好指向 endpoint 时清除该单条缓存。
func (b *warpBackend) forgetEndpointIf(proto, endpoint string) {
	if proto == "" || endpoint == "" {
		return
	}
	b.mu.Lock()
	if b.lastGood == nil {
		b.lastGood = loadEndpointCache(b.lastGoodPath())
	}
	match := b.lastGood[proto] == endpoint
	b.mu.Unlock()
	if match {
		b.forgetEndpoint(proto)
	}
}

func (b *warpBackend) forgetEndpoint(proto string) {
	if proto == "" {
		return
	}
	b.mu.Lock()
	if b.lastGood == nil {
		b.lastGood = loadEndpointCache(b.lastGoodPath())
	}
	if _, ok := b.lastGood[proto]; !ok {
		b.mu.Unlock()
		return
	}
	delete(b.lastGood, proto)
	snapshot := make(map[string]string, len(b.lastGood))
	for k, v := range b.lastGood {
		snapshot[k] = v
	}
	b.mu.Unlock()
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(b.lastGoodPath()), 0o755)
	_ = os.WriteFile(b.lastGoodPath(), data, 0o600)
}

// forgetAllEndpoints 清空「上次成功端点」缓存。
//
// 刷新节点连续失败时用：那条缓存里的端点刚被证明「能握手、数据面半死」，
// 留着它只会让下一次刷新又从同一个端点开始，再失败一次。
func (b *warpBackend) forgetAllEndpoints() {
	b.mu.Lock()
	if b.lastGood == nil {
		b.lastGood = loadEndpointCache(b.lastGoodPath())
	}
	if len(b.lastGood) == 0 {
		b.mu.Unlock()
		return
	}
	b.lastGood = map[string]string{}
	b.mu.Unlock()
	_ = os.Remove(b.lastGoodPath())
}

// loadEndpointCache 读缓存；文件不存在或损坏都当作空（下次重新记住即可）。
func loadEndpointCache(path string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return map[string]string{}
	}
	return out
}

// defaultHandshakeTimeout 与电脑版 TimeoutSec 的默认值（2s）同量级，但手机
// 网络 RTT 更大，给到 3s，否则好端点会被自己的超时误判掉。
const defaultHandshakeTimeout = 3 * time.Second

// ---------------------------------------------------------------------------
// 已验证端点池（endpoint-pool.json）
//
// 为什么需要它：真机日志（2026-12-01 003553）里，一次「刷新节点 → 测延迟 →
// 连接」串下来，`候选端点 29 个` 这行出现了 13 次，每次都要从随机抽样的池子里
// 重新发现「哪个端点能过数据」。而每次扫出来的赢家还都不一样，因为
// expandV4 每次都 rand.Shuffle 后取前 N 个。
//
// 更糟的是扫描成本：8.35.211.218 那次 54 MB/s 的端点，换个时刻只量到 1.2 MB/s
// 就被判「低于地板」扔掉 —— 也就是说**每轮都在重新抽奖，而抽奖又不准**。
//
// 所以把「通过出口验证」这件事落盘：不管速度达不达标，能过数据就是能过数据。
// 下一轮直接把这一批排到候选最前面，省掉整池扫描；它们真失效了，后面的池子照试。
// ---------------------------------------------------------------------------

// verifiedEndpoint 是端点池里的一条记录。
type verifiedEndpoint struct {
	// Addr 是 "ip:port"。
	Addr string `json:"addr"`
	// Proto 记它是经哪种协议验证的（awg / wg / masque…）。同一台服务器上
	// awg 通不代表 masque 通，混用会让「复用」变成「必然超时」。
	Proto string `json:"proto"`
	// Bps 是那次量到的吞吐（0 = 当时没测速）。
	Bps int64 `json:"bps"`
	// At 是最后一次验证成功的时间（Unix 秒），用于淘汰老记录。
	At int64 `json:"at"`
}

// verifiedPoolPath 是端点池缓存文件。
func (b *warpBackend) verifiedPoolPath() string {
	return filepath.Join(b.workDir, "endpoint-pool.json")
}

// verifiedPoolTTL 是端点记录的有效期。
//
// 6 小时：Cloudflare 的 anycast 端点在一天内的可用性变化不大，但运营商层面
// 的封锁/CDN 调度会变。太短等于没缓存，太长会让「全都失效了」的连接卡在
// 一批死端点上一遍遍重试（`PreferList` 只重排、不排除，所以最坏情况是多花
// 几个握手超时，不会连不上）。
const verifiedPoolTTL = 6 * time.Hour

// verifiedPoolMax 是池子最多留几条。每条一个握手就能试完，多了没意义。
const verifiedPoolMax = 24

// loadVerified 读出某协议的可用端点，按「快→慢、新→旧」排好，最多 limit 条。
func (b *warpBackend) loadVerified(proto string, limit int) []string {
	b.mu.Lock()
	if b.verified == nil {
		b.verified = loadVerifiedPool(b.verifiedPoolPath())
	}
	list := append([]verifiedEndpoint(nil), b.verified...)
	b.mu.Unlock()

	now := time.Now().Unix()
	type cand struct {
		addr string
		bps  int64
		at   int64
	}
	kept := make([]cand, 0, len(list))
	for _, v := range list {
		if v.Proto != proto || v.Addr == "" {
			continue
		}
		if now-v.At > int64(verifiedPoolTTL/time.Second) {
			continue
		}
		kept = append(kept, cand{v.Addr, v.Bps, v.At})
	}
	// 快的在前；没测出速度的（0）当作中等，别因为「没数据」把好端点排到最后。
	sort.SliceStable(kept, func(i, j int) bool {
		bi, bj := kept[i].bps, kept[j].bps
		if bi == 0 {
			bi = 1
		}
		if bj == 0 {
			bj = 1
		}
		if bi != bj {
			return bi > bj
		}
		return kept[i].at > kept[j].at
	})
	if limit > 0 && len(kept) > limit {
		kept = kept[:limit]
	}
	out := make([]string, 0, len(kept))
	for _, c := range kept {
		out = append(out, c.addr)
	}
	return out
}

// loadVerifiedBps 与 loadVerified 读同一份缓存，但要的是「端点 → 实测吞吐」。
//
// 给 fd 模式（系统 VPN）的上游择优用：那种会话没有进程内 netstack，本进程
// 量不出速度，只能靠预扫描（warp.scanUnderlaySpeeds）和这里的历史数字。
// 只返回测出过速度的记录（bps > 0）—— bps=0 是「那次没测」，不是「很慢」。
func (b *warpBackend) loadVerifiedBps(proto string, limit int) map[string]int64 {
	b.mu.Lock()
	if b.verified == nil {
		b.verified = loadVerifiedPool(b.verifiedPoolPath())
	}
	list := append([]verifiedEndpoint(nil), b.verified...)
	b.mu.Unlock()

	now := time.Now().Unix()
	out := make(map[string]int64, limit)
	for _, v := range list {
		if v.Proto != proto || v.Addr == "" || v.Bps <= 0 {
			continue
		}
		if now-v.At > int64(verifiedPoolTTL/time.Second) {
			continue
		}
		if old, ok := out[v.Addr]; ok && old >= v.Bps {
			continue
		}
		out[v.Addr] = v.Bps
	}
	if limit > 0 && len(out) > limit {
		// 只留最快的 limit 条：预扫描按这个顺序试。
		type kv struct {
			addr string
			bps  int64
		}
		all := make([]kv, 0, len(out))
		for a, s := range out {
			all = append(all, kv{a, s})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].bps > all[j].bps })
		trimmed := make(map[string]int64, limit)
		for i := 0; i < limit && i < len(all); i++ {
			trimmed[all[i].addr] = all[i].bps
		}
		return trimmed
	}
	return out
}

// rememberVerified 把一个「实测能过数据」的端点记进池子并落盘。
func (b *warpBackend) rememberVerified(proto, endpoint string, bps int64) {
	if proto == "" || endpoint == "" {
		return
	}
	b.mu.Lock()
	if b.verified == nil {
		b.verified = loadVerifiedPool(b.verifiedPoolPath())
	}
	now := time.Now().Unix()
	updated := false
	for i := range b.verified {
		if b.verified[i].Addr == endpoint && b.verified[i].Proto == proto {
			// 同一条记录：刷新时间与速度。速度取历史最大值 —— 探针本身
			// 方差极大（同一端点实测 54 MB/s 与 1.2 MB/s，相差 44 倍），
			// 记最小值会把好端点永久标成慢端点。
			if bps > b.verified[i].Bps {
				b.verified[i].Bps = bps
			}
			b.verified[i].At = now
			updated = true
			break
		}
	}
	if !updated {
		b.verified = append(b.verified, verifiedEndpoint{
			Addr: endpoint, Proto: proto, Bps: bps, At: now,
		})
	}
	// 淘汰：先按协议分组，每组超出的按「慢且旧」删。
	if len(b.verified) > verifiedPoolMax*4 {
		b.trimVerifiedLocked(now)
	}
	snapshot := append([]verifiedEndpoint(nil), b.verified...)
	b.mu.Unlock()

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(b.verifiedPoolPath()), 0o755)
	_ = os.WriteFile(b.verifiedPoolPath(), data, 0o600)
}

// trimVerifiedLocked 裁掉过期与过多的记录。调用方必须持有 b.mu。
func (b *warpBackend) trimVerifiedLocked(now int64) {
	ttl := int64(verifiedPoolTTL / time.Second)
	byProto := map[string][]verifiedEndpoint{}
	for _, v := range b.verified {
		if now-v.At <= ttl {
			byProto[v.Proto] = append(byProto[v.Proto], v)
		}
	}
	out := make([]verifiedEndpoint, 0, len(b.verified))
	for _, list := range byProto {
		sort.SliceStable(list, func(i, j int) bool {
			bi, bj := list[i].Bps, list[j].Bps
			if bi == 0 {
				bi = 1
			}
			if bj == 0 {
				bj = 1
			}
			return bi > bj
		})
		if len(list) > verifiedPoolMax {
			list = list[:verifiedPoolMax]
		}
		out = append(out, list...)
	}
	b.verified = out
}

// forgetVerified 把某协议的端点池整体清掉（端点集体失效时用）。
func (b *warpBackend) forgetVerified(proto string) {
	b.pruneVerified(func(v verifiedEndpoint) bool {
		return v.Proto == proto
	})
}

// forgetVerifiedEndpoint 从端点池里精准移除单个失效端点，保留同协议的其它可用候选。
func (b *warpBackend) forgetVerifiedEndpoint(proto, endpoint string) {
	if proto == "" || endpoint == "" {
		return
	}
	b.pruneVerified(func(v verifiedEndpoint) bool {
		return v.Proto == proto && v.Addr == endpoint
	})
}

func (b *warpBackend) pruneVerified(drop func(verifiedEndpoint) bool) {
	b.mu.Lock()
	if b.verified == nil {
		b.verified = loadVerifiedPool(b.verifiedPoolPath())
	}
	kept := make([]verifiedEndpoint, 0, len(b.verified))
	changed := false
	for _, v := range b.verified {
		if drop(v) {
			changed = true
			continue
		}
		kept = append(kept, v)
	}
	if !changed {
		b.mu.Unlock()
		return
	}
	b.verified = kept
	snapshot := append([]verifiedEndpoint(nil), b.verified...)
	b.mu.Unlock()
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(b.verifiedPoolPath()), 0o755)
	_ = os.WriteFile(b.verifiedPoolPath(), data, 0o600)
}

// loadVerifiedPool 读端点池文件（读不到/解析失败都当空池）。
func loadVerifiedPool(path string) []verifiedEndpoint {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []verifiedEndpoint
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

// SetTimeout 设置单端点握手超时（秒）。0 表示用默认值。
func (b *warpBackend) SetTimeout(sec int) {
	b.mu.Lock()
	if sec <= 0 {
		b.handshake = 0
	} else {
		b.handshake = time.Duration(sec) * time.Second
	}
	b.mu.Unlock()
}

// SetTunFD 记录 VpnService 建好的 tun 设备 fd。fd 为 0 表示退回 netstack
// 模式（进程内隧道，系统看不到），只有自测才这么用。
func (b *warpBackend) SetTunFD(fd int) {
	// 覆盖之前先把上一次遗留的、没人接管的 fd 收掉：引用一旦被覆盖就再也找不到
	// 它了，而 VpnService 的接口只要还有 fd 打开就一直挂着（只有杀进程才恢复）。
	_, _ = b.releaseLeftoverTunFD()
	b.mu.Lock()
	b.tunFD = fd
	b.mu.Unlock()
}

// CountersTrustworthy 报告当前会话的字节计数器是否**可信到能用来判死**。
//
// 只有赛风出口这一支会返回 false：
//
// 赛风的数据面是 tunnel-core 自己 hold 的 tun fd，我们只能从外部观察。
// 两条观察路径都可能静默失败 ——
//   - /sys/class/net/<iface>/statistics：Android 对 VPN 接口常不给读；
//   - /proc/net/dev 里 tun0：packet tunnel 自己持 fd 时计数不一定涨。
//
// 两条都失败时 Counters() 恒 0，采样器就会把一条正在跑几十 MB 的隧道判成
// 「30 秒零流量」（2026-11-30 真机：received=32 MB 却触发两次自动重连）。
//
// 0.2.95 起赛风开了 EmitBytesTransferred，有了可靠读数；在**收到第一帧通知之前**
// （就绪后几百毫秒内）仍然读不到 —— 这段窗口不能当「确实是 0」。
func (b *warpBackend) CountersTrustworthy() bool {
	b.mu.Lock()
	sess := b.session
	subOwned := b.subPorts != nil
	b.mu.Unlock()
	if subOwned || sess == nil {
		return true
	}
	// 其它出口（OpenVPN 泵 / WARP netstack / 原生出站的 mihomo 读数）都自带计数，
	// 不需要额外判断。
	return sess.CountersTrustworthy()
}

// Counters 报告 tun 设备累计进出的字节数（fd 模式下才有）。
func (b *warpBackend) Counters() (uint64, uint64) {
	b.mu.Lock()
	sess := b.session
	b.mu.Unlock()
	if sess == nil {
		return 0, 0
	}
	return sess.Counters()
}

// DataPlaneFailReason 报告「出口的数据面通道已经确定建不起来」的原因（没有则为空）。
//
// 为什么需要它（2026-11-28 真机「赛风已连接、网页全打不开」）：
// Psiphon 把系统 tun fd 接过去之后，tun 上的包要走一条**独立**的 SSH 通道
// （tun@psiphon.ca）。那条通道拨号失败时 tunnel-core 只发一条 warning 就放弃
// （源码注释 "TODO: retry?"），之后 getChannel() 永久阻塞 —— 隧道、SOCKS、
// 出口 IP 全都正常，但 tun 上一个包都出不去。
//
// 更麻烦的是它是**懒触发**的：连接阶段没有包，通道不会被拨；等用户开了网页才
// 拨、才失败。所以连接阶段的握手检测不可能抓到它（真机两次健康会话都没有任何
// DialPacketTunnelChannel 回执），只能由运行期的健康守护来发现。
//
// 有了这个判据，"探测失败 + 零流量" 就不再是「可能网络不好」，而是**确定坏了**，
// 可以直接触发 needRecover 让看门狗换前置重连，不必等满 probeFailLimit 次。
func (b *warpBackend) DataPlaneFailReason() string {
	b.mu.Lock()
	sess := b.session
	nativeEgress := b.subEgressKind == "openvpn" && b.subExitNodeID != ""
	b.mu.Unlock()
	// 原生 OpenVPN 出口（0.2.92）**永远不返回失败回执**，这是刻意的。
	//
	// 老路径必须回执：包泵一退，tun 上就没有出口通道了，除了重连没有别的出路
	// （所以那时「拿到回执 → 两轮确认 → markNeedsRecover」是对的）。
	//
	// 原生出口不一样 —— 它对「物理读写失败」的处置是**自己重连**：
	// startPacketLoops 的 stop() 只清 client/tunDevice，下一次 DialContext 会
	// 重新 run() 握手（adapter/outbound/openvpn.go:301/411）。系统 tun 和 VPN
	// 全程不动，用户感受到的只是一两个请求失败。
	//
	// 所以对原生出口，把失败回执报上去等于让看门狗去「关 tun + 整条重连」——
	// 那正是用户 0.2.90 明确禁止的「反复跳节点」，而且比它自愈慢一个数量级
	// （实测整条重连 30–70s，自愈是一个握手的时间）。原生出口的健康判据交给
	// 「长时间零流量」那条兜底（见 engine.go 的 noFlowSince 分支）：它自愈失败时
	// 流量会一直是 0，那时才需要动整条会话。
	if nativeEgress {
		return ""
	}
	if sess == nil {
		return ""
	}
	return sess.DataPlaneFailReason()
}

func newWarpBackend(workDir string) *warpBackend {
	b := &warpBackend{workDir: workDir, socksListen: "127.0.0.1:1080"}
	b.loadPsiphonRegions()
	b.loadSubDelays()
	return b
}

// subDelaysPath 是「上一次延迟测试结果」的落盘文件。
//
// 为什么要落盘（用户反馈「测完只要连接一次就清零」）：subDelays 原来只在内存里，
// 连接/切模式/重启进程之后就没了，界面把「超时」又显示成「未测」，用户以为
// 测试白做。落盘之后跨会话保留，只有下一次测延迟才会覆盖。
func (b *warpBackend) subDelaysPath() string {
	return filepath.Join(b.workDir, "sub-delays.json")
}

// loadSubDelays 读回上次的延迟结果（含 -1 超时）。
func (b *warpBackend) loadSubDelays() {
	raw, err := os.ReadFile(b.subDelaysPath())
	if err != nil {
		return
	}
	var m map[string]int64
	if json.Unmarshal(raw, &m) != nil || len(m) == 0 {
		return
	}
	b.mu.Lock()
	b.subDelays = m
	b.mu.Unlock()
}

// saveSubDelays 把最近一次延迟结果落盘（失败只影响下次显示，不报错）。
func (b *warpBackend) saveSubDelays() {
	b.mu.Lock()
	m := make(map[string]int64, len(b.subDelays))
	for k, v := range b.subDelays {
		m[k] = v
	}
	b.mu.Unlock()
	if len(m) == 0 {
		return
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = os.MkdirAll(b.workDir, 0o755)
	_ = os.WriteFile(b.subDelaysPath(), raw, 0o644)
}

// nodeDNSServers 是「解析订阅节点域名」用的 DNS 顺序：**只留境外**。
//
// 2026-11-28 真机 0/63 的根因（与电脑版 subdelay.go 的结论一致）：
//
//	· 这条订阅的节点是 CDN 前置域名。国内解析器（223.5.5.5 / 119.29.29.29）
//	  给回一个 Fastly 边缘（146.75.113.x）—— TCP 能连上，但该边缘不承载这个
//	  SNI，TLS 直接被拒。表现就是**每个节点**都
//	  `An error occurred in the delay test`，连接也全部不通。
//	· 电脑版实测：119.29.29.29 -> 146.75.113.242（死路），
//	  1.1.1.1 -> 151.101.x.x（可用）。
//
// 所以这里不能留国内兜底：解析失败时节点会保留域名、交给内核用
// proxy-server-nameserver 再解析（那条路也是境外），而用国内答案换来的
// 「解析成功」只会得到一个连不上的 IP。
var nodeDNSServers = []string{
	"1.1.1.1:53",
	"8.8.8.8:53",
}

// preferIPv4 把 IPv4 排到前面（同族保持原顺序）。
//
// 必须做：订阅模式的节点拨号只走 IPv4（mihomo 的 dns.ipv6 关着、手机也常常
// 没有 v6 路由），把 v6 放前面等于把节点做成「解析成功但永远连不上」。
func preferIPv4(ips []string) []string {
	if len(ips) < 2 {
		return ips
	}
	out := make([]string, 0, len(ips))
	for _, s := range ips {
		if a, err := netip.ParseAddr(s); err == nil && a.Unmap().Is4() {
			out = append(out, s)
		}
	}
	for _, s := range ips {
		if a, err := netip.ParseAddr(s); err == nil && !a.Unmap().Is4() {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return ips
	}
	return out
}

// init 注入订阅模式的「绕开系统 VPN 的 DNS 解析」：VPN 开着拉订阅时，节点域名的
// 解析不能走系统 DNS（会被自己的 tun 抓走、而 mihomo 还没起来没人读 tun）。
// 用带 VpnService.protect 的 resolver，按 [nodeDNSServers] 的顺序逐个试。
func init() {
	subout.ResolverHook = func(ctx context.Context, host string) ([]string, error) {
		var lastErr error
		for _, srv := range nodeDNSServers {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			addr := srv
			r := &net.Resolver{
				PreferGo: true,
				Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
					return warp.ProtectedDialer().DialContext(dctx, network, addr)
				},
			}
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			ips, err := r.LookupHost(cctx, host)
			cancel()
			if err == nil && len(ips) > 0 {
				return preferIPv4(ips), nil
			}
			if err != nil {
				lastErr = err
			}
		}
		if lastErr == nil {
			lastErr = errors.New("所有 DNS 服务器都没有返回地址")
		}
		return nil, lastErr
	}
}

// SetSocksListen 设置本地 SOCKS5 监听地址（仅代理模式用；"" = 不开）。
// addr 形如 "127.0.0.1:1080" 或 "0.0.0.0:1080"（允许局域网访问）。
func (b *warpBackend) SetSocksListen(addr string) {
	b.mu.Lock()
	b.socksListen = addr
	b.mu.Unlock()
}

// SetRules 设置分流策略与自定义规则（仅代理模式执行）。
//
// policy：global / bypass-cn / blacklist；text 每行一条 `direct|proxy,域名或CIDR`。
// 返回解析时跳过的行数（写错的行不能静默丢弃，由调用方写进日志）。
func (b *warpBackend) SetRules(policy, text string) int {
	cidrs, _ := b.loadCNRoutes()
	rs, skipped := warp.NewRuleSetWithCIDRs(policy, text, cidrs)
	b.mu.Lock()
	b.rules = rs
	b.rulePolicy = policy
	b.ruleText = text
	b.mu.Unlock()
	return skipped
}

func (b *warpBackend) rebuildRules(cidrs []string) {
	b.mu.Lock()
	policy := b.rulePolicy
	text := b.ruleText
	b.mu.Unlock()
	if policy == "" && text == "" {
		return
	}
	rs, _ := warp.NewRuleSetWithCIDRs(policy, text, cidrs)
	b.mu.Lock()
	b.rules = rs
	b.mu.Unlock()
}

// psiphonRegionsPath 是「上次 Psiphon 上报的可用地区」缓存。
func (b *warpBackend) psiphonRegionsPath() string {
	return filepath.Join(b.workDir, "psiphon-regions.json")
}

// loadPsiphonRegions 用磁盘缓存预置地区表：这样在「还没连过一次」或离线打开
// 设置页时，地区选择器列出来的也是它真能去的地方，而不是只有内置兜底表。
func (b *warpBackend) loadPsiphonRegions() {
	raw, err := os.ReadFile(b.psiphonRegionsPath())
	if err != nil {
		return
	}
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		return
	}
	warp.SetPsiphonRegions(list)
}

// savePsiphonRegions 在 Psiphon 起来之后落盘。只存真实上报的列表：
// 把兜底表当「上报」存下来会让下次启动误以为上次连过。
//
// **只增不减**（2026-11-28 用户反馈「更新节点后之前的延迟结果被清空」）：
// Psiphon 每次上报的集合会变（日志里刷新是 24 个、连接时可能只报到 22 个）。
// 以前直接覆盖，于是「连接一次」就把上一次列表里有、这次没报到的那些国家
// 从选择器里抹掉 —— 那些国家已经测过延迟，界面上看起来就是「结果没了」。
// 合并保留：新报的并进来，老的一个不丢。真正下线的地区在连接时会失败，
// 由实测结果标红，而不是悄悄从列表里消失。
func (b *warpBackend) savePsiphonRegions() {
	if !warp.PsiphonRegionsReported() {
		return
	}
	merged := warp.PsiphonRegions()
	if raw, err := os.ReadFile(b.psiphonRegionsPath()); err == nil {
		var old []string
		if json.Unmarshal(raw, &old) == nil {
			seen := make(map[string]bool, len(merged))
			for _, cc := range merged {
				seen[cc] = true
			}
			for _, cc := range old {
				if !seen[cc] {
					merged = append(merged, cc)
					seen[cc] = true
				}
			}
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return
	}
	_ = os.MkdirAll(b.workDir, 0o755)
	_ = os.WriteFile(b.psiphonRegionsPath(), raw, 0o644)
}

// RefreshPsiphonRegions 通过 WARP 前置启动一次 Psiphon，只为拿到最新地区列表。
//
// 为什么需要它：Psiphon 的地区表是 tunnel-core 在运行中上报的，没有独立 API；
// 从没连过 Psiphon 的设备上这张表是空的（第一次进「出口地区」什么都选不到）。
// 这里用 RegionsOnly 模式跑一次：不接管流量、不需要 tun fd、不做出口测速。
func (b *warpBackend) RefreshPsiphonRegions(ctx context.Context, subMode bool, report func(string)) ([]string, error) {
	b.mu.Lock()
	cfg := b.psiphonConfig
	dns := b.psiphonDNS
	b.mu.Unlock()
	if cfg == "" {
		return nil, errors.New("缺少官方 Psiphon client.config")
	}
	var underlaySocks string
	if subMode {
		// 订阅模式：赛风的上游也必须走订阅节点（用户要求过三次）。
		socks, _, stop, serr := b.startSubCarrier(ctx, report)
		if serr != nil {
			if cached := warp.PsiphonRegions(); len(cached) > 0 {
				return cached, serr
			}
			return nil, serr
		}
		defer stop()
		underlaySocks = socks
	}
	sess, err := warp.DialPsiphon(ctx, warp.PsiphonOptions{
		ClientConfigJSON: cfg,
		DNS:              dns,
		DataDir:          filepath.Join(b.workDir, "psiphon"),
		UnderlayProto:    "awg",
		UnderlaySocks:    underlaySocks,
		HandshakeTimeout: 3 * time.Second,
		Budget:           70 * time.Second,
		RegionsOnly:      true,
		Report:           report,
	})
	if err != nil {
		// 失败也把上次的列表返回去，总比一个空列表强。
		if cached := warp.PsiphonRegions(); len(cached) > 0 {
			return cached, err
		}
		return nil, err
	}
	defer sess.Close()
	b.savePsiphonRegions()
	return warp.PsiphonRegions(), nil
}

// PsiphonRegionProbe 是「某个地区」的实测结果。
type PsiphonRegionProbe struct {
	Region string `json:"region"`
	// MS 是隧道内实测的 TCP 往返延迟（3 次中位数），界面显示的就是它。
	MS int64 `json:"ms,omitempty"`
	// ReadyMS 是「从拨号到隧道就绪」的耗时，只用于日志（不代表延迟）。
	ReadyMS int64 `json:"readyMs,omitempty"`
	// Bps 保留字段（旧缓存/UI 兼容）：地区测速只测延迟，恒为 0。
	Bps int64 `json:"bps,omitempty"`
	OK  bool  `json:"ok"`
	// Error 只在失败时有值。
	Error string `json:"error,omitempty"`
}

// ProbePsiphonRegions 实测**全部**地区的延迟：经 WARP 前置把 Psiphon 拉到该地区，
// 在隧道里量一次 TCP 往返（只测延迟，不测下载速度）。
//
// 并发不是优化而是必需：`MobileLibrary/psi` 的 controller 是进程内单例，串行测
// 27 个地区（每个 8–10 秒）在 2 分钟预算里只能跑完前 10 个 —— 用户明确要求
// 「全部都要测、时间不能变长、可以并发」。所以这里用 tunnel-core 的 psiphon 包
// 直接起多个 controller（实例级，datastore 引用计数支持并存），3 路并行。
//
// 用 RegionsOnly 的等价物：不建 tun、不接管流量，所以可以在**未连接**状态下跑，
// 也不会打断用户正在用的会话。
func (b *warpBackend) ProbePsiphonRegions(
	ctx context.Context, regions []string, subMode bool,
	report func(string), sink func(PsiphonRegionProbe),
) []PsiphonRegionProbe {
	b.mu.Lock()
	cfg := b.psiphonConfig
	dns := b.psiphonDNS
	b.mu.Unlock()
	out := make([]PsiphonRegionProbe, 0, len(regions))
	if cfg == "" || len(regions) == 0 {
		return out
	}
	// 见 RefreshVPNGateNodes 开头的说明：这条路径同样要清外层残留。
	// 地区测延迟是「连着跑 24 个地区」的长任务，残留会让整批上游都判成数据面不通。
	warp.ResetTransient()
	b.probingRegions.Store(true)
	defer b.probingRegions.Store(false)

	// 总预算 160 秒：27 个地区 / 4 路并发 = 7 轮，每轮「就绪 5–20s + 测延迟 1s」。
	// 以前是 120s / 4 路 / 每地区 10s，10s 根本不够建隧道（正常连接给的
	// readyTimeout 是 25–60s），于是 27 个地区全部报 no active tunnels ——
	// 真机 2026-11-28 日志。宁可多给 40 秒，也不能整块功能失效。
	budgetCtx, cancel := context.WithTimeout(ctx, 160*time.Second)
	defer cancel()

	// **一条上游复用给所有地区**（见 warp.OpenPsiphonUnderlay 的注释）。
	// 每个地区都重建一条 WARP 上游，测完 27 个之后资源耗尽，紧接着的连接会
	// 直接失败（真机日志 15:22：远程服务器列表 0 字节、1m29s 建不起隧道）。
	//
	// 订阅模式下上游必须是**订阅节点**（用户要求过四次「订阅模式只能走订阅节点」）。
	// 2026-11-28 真机就是这里漏了：日志写着「开始赛风地区测延迟：24 个地区
	// （经 WARP 前置）」—— 界面在订阅模式，测延迟却偷偷建了 WARP。
	upSocks := ""
	var under *warp.Session
	var stopCarrier func()
	if subMode {
		report("地区测延迟：先起订阅节点前置（不建 WARP）…")
		socks, _, stop, cerr := b.startSubCarrier(budgetCtx, report)
		if cerr != nil {
			for _, region := range regions {
				out = append(out, PsiphonRegionProbe{
					Region: region, Error: "订阅前置建立失败：" + shortErrStr(cerr)})
			}
			return out
		}
		upSocks, stopCarrier = socks, stop
		defer stopCarrier()
	} else {
		report("地区测延迟：先建一条 WARP 上游（各地区共用，必须是真能过数据的端点）…")
		var err error
		under, err = b.openRegionUnderlay(budgetCtx, report)
		if err != nil {
			for _, region := range regions {
				out = append(out, PsiphonRegionProbe{Region: region, Error: "上游建立失败：" + shortErrStr(err)})
			}
			return out
		}
		defer under.Close()
		upSocks = under.SocksAddr()
	}
	dir := filepath.Join(b.workDir, "psiphon")
	report(fmt.Sprintf("地区测延迟：%d 个地区并发测（每个地区只量一次隧道内 TCP 往返，不测下载）…", len(regions)))

	// 并发测延迟：每个地区一条独立 controller（见 warp/psiphon_region.go）。
	results, parallelOK := warp.ProbePsiphonRegionsConcurrent(
		budgetCtx, cfg, dir, upSocks, dns, regions,
		4, 20*time.Second,
		report,
		func(r warp.PsiphonRegionResult) {
			if sink == nil {
				return
			}
			sink(PsiphonRegionProbe{
				Region: r.Region, MS: r.MS, ReadyMS: r.ReadyMS, Bps: r.Bps,
				OK: r.Err == "", Error: r.Err,
			})
		},
	)
	if parallelOK {
		for _, r := range results {
			out = append(out, PsiphonRegionProbe{
				Region: r.Region, MS: r.MS, ReadyMS: r.ReadyMS, Bps: r.Bps,
				OK: r.Err == "", Error: r.Err,
			})
		}
		okCount := 0
		for _, p := range out {
			if p.OK {
				okCount++
			}
		}
		report(fmt.Sprintf("地区测延迟完成：%d 个地区里 %d 个测到延迟（全部地区都已测）", len(out), okCount))
		coolDownPsiphon(budgetCtx)
		return out
	}

	// 兜底：并发设施整体不可用时退回串行（慢，但功能不会整块失效）。
	return b.probePsiphonRegionsSerial(budgetCtx, regions, cfg, dns, dir, upSocks, report, sink)
}

// openRegionUnderlay 建「地区测延迟」共用的上游，并保证它**真的能过数据**。
//
// 为什么单独包一层：真机 2026-11-28 的失败链是
//
//	上游只通了 TCP（HTTPS 一个字节没回来）→ 判为可用
//	→ 27 个 controller 全部 no active tunnels
//	→ 用户看到「直接选新加坡能连，但测速全部超时」
//
// warp.Dial 的 RequireEgress 已经会把这种端点跳过；这里再补一道「拿到出口 IP
// 才算数」的兜底 + 换端点重试，避免上游刚好是 fd 模式（无法验证）时又带病开工。
func (b *warpBackend) openRegionUnderlay(ctx context.Context, report func(string)) (*warp.Session, error) {
	var lastErr error
	prefer := warp.RememberedUnderlayOr("awg")
	for attempt := 0; attempt < 2; attempt++ {
		proto := prefer
		preferEndpoint := ""
		if attempt == 0 {
			preferEndpoint = b.preferEndpoint(proto)
		} else {
			// 第二轮不再用「上次成功的端点」：上一次就是它没拿到出口 IP。
			proto = ""
			report("地区测延迟：换一个上游端点重建（上一次的上游没拿到出口 IP）…")
		}
		under, err := warp.OpenPsiphonUnderlayWithFallback(ctx, warp.PsiphonOptions{
			UnderlayProto:    proto,
			UnderlayPrefer:   preferEndpoint,
			HandshakeTimeout: 3 * time.Second,
			VerifyTimeout:    8 * time.Second,
			Budget:           45 * time.Second,
			Report:           report,
		})
		if err != nil {
			lastErr = err
			continue
		}
		if under.ExitIP != "" {
			return under, nil
		}
		under.Close()
		lastErr = errors.New("上游建起来了，但没有任何端点能给出出口 IP（数据面不可用）")
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的 WARP 上游")
	}
	return nil, lastErr
}

// probePsiphonRegionsSerial 是 0.2.29 之前的逐个国家测速，仅作并发路径的兜底。
//
// known 是**本次会话**真正能用的地区（第一次成功启动后拿到）。Psiphon 每次上报
// 的集合会变：日志里刷新列表时是 27 个，测速时只上报 25 个，差的那两个（BR 等）
// 每次都要白等十几秒才失败。拿到列表后直接跳过。
func (b *warpBackend) probePsiphonRegionsSerial(
	ctx context.Context, regions []string,
	cfg, dns, dir, upSocks string,
	report func(string), sink func(PsiphonRegionProbe),
) []PsiphonRegionProbe {
	out := make([]PsiphonRegionProbe, 0, len(regions))
	var known []string
	deadline := time.Now().Add(150 * time.Second)
	skippedByTime := 0
	for i, region := range regions {
		if ctx.Err() != nil {
			break
		}
		if time.Now().After(deadline) {
			p := PsiphonRegionProbe{Region: region, Error: "超时未测（160 秒预算用尽）"}
			out = append(out, p)
			if sink != nil {
				sink(p)
			}
			skippedByTime++
			continue
		}
		if len(known) > 0 && !warp.RegionOffered(known, region) {
			p := PsiphonRegionProbe{Region: region, Error: "本次会话不提供该地区"}
			report(fmt.Sprintf("地区测速 %s：跳过（本次会话不提供）", region))
			out = append(out, p)
			if sink != nil {
				sink(p)
			}
			continue
		}
		report(fmt.Sprintf("地区测延迟 %d/%d：%s…", i+1, len(regions), region))
		p := PsiphonRegionProbe{Region: region}
		ms, _, perr := warp.ProbePsiphonRegion(ctx, cfg, dns, dir, upSocks, region, 22*time.Second, report)
		p.MS = ms
		if perr != nil {
			p.Error = shortErrStr(perr)
		} else {
			p.OK = ms > 0
			if !p.OK {
				p.Error = "隧道已建立但测不出延迟"
			}
		}
		report(fmt.Sprintf("地区测延迟 %s：%s", region,
			map[bool]string{true: fmt.Sprintf("%d ms", p.MS), false: "失败 " + p.Error}[p.OK]))
		out = append(out, p)
		if known == nil && perr == nil {
			known = warp.PsiphonRegions()
			report(fmt.Sprintf("本次会话可用地区 %d 个，其余地区直接跳过", len(known)))
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
		if sink != nil {
			sink(p)
		}
	}
	if skippedByTime > 0 {
		report(fmt.Sprintf("地区测延迟：160 秒预算用尽，%d 个地区未测完（已测的照常显示）", skippedByTime))
	}
	coolDownPsiphon(ctx)
	return out
}

// coolDownPsiphon 让 tunnel-core 彻底停稳再放行正式连接：psi 是进程内单例，
// 刚 Stop 完立刻 Start 会拿不到服务器列表（日志里就是 bytes:0）。
func coolDownPsiphon(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
}

// shortErrStr 把错误压到一行（日志/界面用）。
func shortErrStr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 90 {
		s = s[:90]
	}
	return s
}

// SetPsiphonRegion 设置 Psiphon 的落地地区：""（或 "auto"）= 自动，否则 ISO-2。
// 只影响下一次连接，理由见字段注释。
func (b *warpBackend) SetPsiphonRegion(region string) {
	b.mu.Lock()
	b.psiphonRegion = warp.NormalizeRegion(region)
	b.mu.Unlock()
}

// accountPath 是缓存的账号文件。放在 App 的 filesDir 下，
// 对应桌面版的 WARP_CLIENT_HOME/warpscout-account.json。
func (b *warpBackend) accountPath() string {
	return filepath.Join(b.workDir, "account.json")
}

// SetAccountJSON 让上层（Kotlin）直接喂一份账号，跳过网络注册。
//
// 这份 JSON 还可以内嵌 masque / outer 两台附加设备（见 assets/account.json）。
// 拆出来落盘后，MASQUE 与 WARP-in-WARP 也能复用随包凭据，而不是在被墙的网络里
// 现注册 —— 那一步几乎必然失败。
func (b *warpBackend) SetAccountJSON(raw string) {
	b.mu.Lock()
	b.accountJSON = raw
	workDir := b.workDir
	b.mu.Unlock()
	warp.SplitEmbeddedAccounts(workDir, raw)
}

// AccountJSON 返回当前账号（可能为空），供上层持久化或展示。
func (b *warpBackend) AccountJSON() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.accountJSON
}

// SetPsiphonConfig 喂入官方的 Psiphon client.config 与系统 DNS。
//
// 这是进程内 Psiphon 能不能起来的唯一前提：client.config 里带着 SponsorId、
// 服务器列表 URL 与签名公钥，缺了它 tunnel-core 会报「零个可用服务器」。
//
//	dns 逗号分隔（gobind 不支持切片），空则让 tunnel-core 用系统解析器。
func (b *warpBackend) SetPsiphonConfig(clientConfigJSON, dns string) {
	b.mu.Lock()
	b.psiphonConfig = clientConfigJSON
	b.psiphonDNS = dns
	b.mu.Unlock()
}

// connectPsiphon 建「基础隧道（上游）+ 进程内 Psiphon 出口」。
//
// 这里的出口 IP/国家来自**通过 Psiphon SOCKS 的实测**，所以界面显示的就是
// Psiphon 的出口，而不是上游 WARP 端点的 —— 桌面版历史上正是把两者混在一起，
// 才出现「Psiphon 出口在澳洲，显示的却不是」。
func (b *warpBackend) connectPsiphon(
	ctx context.Context, req Request, report func(string),
	handshake time.Duration, tunFD int) (Result, error) {

	if b.probingRegions.Load() {
		return Result{}, errors.New("赛风地区测速正在进行，请等它结束再连接（两者共用同一个进程内 Psiphon 实例）")
	}

	// 先把上一轮留下的临时状态清干净。
	//
	// 真机现场：点过「更新地区列表」（它会跑一次 Psiphon + 一条 WARP 上游）之后
	// 立刻连接，上游就变成「每个端点都握手成功、但数据面全不通」；而单独跑
	// 「更新列表」时同样的端点却完全正常。差别就是这一层残留 —— outer /
	// masqueNest / metaAddr 指向上一条已关闭的会话。
	warp.ResetTransient()

	// 上游可以是任意一种传输：它在这里的角色只是「一个能出网的本地 SOCKS」，
	// WG / AWG / MASQUE / WARP-in-WARP 都满足（见 warp/psiphon.go 的 DialPsiphon）。
	// 空 proto 由 warp 侧按 awg 处理。
	b.mu.Lock()
	clientConfig := b.psiphonConfig
	dns := b.psiphonDNS
	region := b.psiphonRegion
	socksListen := b.socksListen
	b.mu.Unlock()
	if clientConfig == "" {
		return Result{}, fmt.Errorf("缺少官方 Psiphon client.config（需随包提供，并调用 SetPsiphonConfig 喂入）")
	}
	if tunFD <= 0 {
		// 允许 0：上游建好之后再通过 psiphonTunProvider 向 Android 要 tun fd。
		// 提前建 tun 会让 VpnService 立刻接管路由，实测那条 WARP 上游的 UDP 即使
		// protect 了也会在建立窗口里丢包（真机日志：14 个端点全部「握手成功、数据面
		// 不通」），所以顺序必须是「先上游、后 tun」。
		report("Psiphon：先建上游，再建系统 VPN")
	}
	// 地区预检：拿「最近一次上报」的列表先判一次。选了个它根本不去的国家，
	// 这里直接说清楚并给出可选值，而不是等 tun 起来、180s 之后再失败。
	// （连接过程中还会用本次会话上报的列表再判一次 —— 见 warp/psiphon.go。）
	if region != "" {
		available := warp.PsiphonRegions()
		if !warp.RegionOffered(available, region) {
			return Result{}, fmt.Errorf("Psiphon 不提供 %s 地区的出口；可选：%s（列表来自上一次连接时它自己上报的，重新连接一次可刷新）",
				region, strings.Join(available, " "))
		}
	}

	sess, err := warp.DialPsiphon(ctx, warp.PsiphonOptions{
		ClientConfigJSON: clientConfig,
		DNS:              dns,
		EgressRegion:     region,
		DataDir:          filepath.Join(b.workDir, "psiphon"),
		TunFD:            tunFD,
		UnderlayProto:    req.Proto,
		UnderlayEndpoint: req.Endpoint,
		UnderlayPrefer:   b.preferEndpoint(req.Proto),
		UnderlayPreferList: b.loadVerified(req.Proto, 8),
		UnderlayOnVerified: func(endpoint string, bps int64) {
			b.rememberVerified(req.Proto, endpoint, bps)
		},
		IPv6:             req.IPv6,
		HandshakeTimeout: handshake,
		VerifyTimeout:    8 * time.Second,
		Budget:           60 * time.Second,
		// 本地代理 / 局域网共享：Psiphon 自己的 SOCKS 只绑回环，必须由引擎
		// 另开一个面向用户的监听（见 warp/psiphon.go）。
		SocksListen: socksListen,
		Report:      report,
	})
	if err != nil {
		return Result{}, err
	}
	b.rememberEndpoint(req.Proto, sess.Endpoint)
	// 这一次它自己报的可用地区已经留在 warp 里了：落盘给下次的选择器用。
	b.savePsiphonRegions()

	b.mu.Lock()
	b.session = sess
	b.mu.Unlock()

	// **WARP 模式 + 赛风出口也必须登记出口类型**（0.2.95）。
	//
	// 这是 2026-11-30 真机「WARP 模式 + 赛风：首页上下行没有数据，延迟有」的
	// 根因之一。以前只有订阅模式那条分支调 setSubEgressKind，WARP 模式这条
	// 走完就散了，于是：
	//
	//   · SubEgressKind() 返回 ""  → dataCounters 里那条「出口叠加时不要用
	//     mihomo 的 /connections」的保护不生效（这条影响小，WARP 模式没有内核）；
	//   · 但 DataPlaneFailReason / 零流量判死 / 延迟来源判断全都读它 → 全部没做；
	//   · 更关键的是「出口模式下 tun 上的流量该从哪儿读」没有判据，
	//     Counters() 落到的仍是 Session.Counters()，而赛风的实时读数要靠
	//     BytesTransferred 通知（见 warp/probe.go 的 Counters）。
	//
	// 不登记就等于「引擎不知道自己在跑出口」，所有出口专属的逻辑都被跳过。
	b.setSubEgressKind("psiphon")

	return Result{
		ExitIP:   sess.ExitIP,
		Country:  sess.Country,
		Endpoint: sess.Endpoint,
		Egress:   "psiphon",
	}, nil
}

// StartSubMode 启动「订阅模式」（直连，与电脑版一致：**不建 WARP 前置**）。
//
//	系统 tun → mihomo 内核 → 订阅节点 → 外网（mihomo 绑物理网卡直连节点）
//
// 前置条件：prepareSubNodes 已在系统 VPN 建立**之前**成功（订阅拉好、节点解析完）。
// VPN 一开本进程的直连 socket 就会被自己的 tun 抓走，所以这里**绝不**再拉订阅。
//
// BLOCKING：启内核 + 端到端验证可能十几秒，UI 必须放后台线程。
func (b *warpBackend) StartSubMode(
	ctx context.Context, tunFD int, iface, selected, egress string, report func(string),
) error {
	switch egress {
	case "", "psiphon", "openvpn":
	default:
		return fmt.Errorf("未知出口 %q（只支持 赛风 / OpenVPN）", egress)
	}
	if tunFD <= 0 && egress == "" {
		return errors.New("订阅模式需要系统 tun fd（先建 VPN）")
	}
	// iface 从 0.2.75 起只用于日志：内核不再写 interface-name（SO_BINDTODEVICE
	// 在非 root 上是 EPERM），直连靠「Kotlin 侧把自身排除出 VPN」。以前这里
	// 硬要求网卡名不为空，只要 `activeInterfaceName()` 那一刻没拿到物理网络
	// （比如刚切 Wi-Fi / 双 VPN 叠加），整次订阅连接就直接失败 —— 一个纯日志
	// 参数不该有这个权力。
	if iface == "" {
		report("订阅模式：没拿到物理网卡名（内核不再绑网卡，直连靠「排除自身」；只影响日志）")
	}
	if report == nil {
		report = func(string) {}
	}
	b.StopSubExit()
	// 整个启动期间独占缓存刷新锁：临时内核（测速）与正式内核都是进程级
	// subout 单例，定时刷新不能在中间插进来把刚启动的内核 Stop 掉。
	subCacheMu.Lock()
	defer subCacheMu.Unlock()

	b.mu.Lock()
	prepared := b.subPrepared
	cacheKey := b.subPreparedKey
	b.mu.Unlock()
	if len(prepared) == 0 {
		return errors.New("订阅还没准备好（必须先在建 VPN 之前调用 PrepareSubNodes 并成功）")
	}
	if cacheKey == "" {
		// 兜底：没有任何 key 时用节点名串哈希。正常路径不会走到这里 ——
		// prepareSubNodes 两条分支（缓存 / 全量）都会写 subPreparedKey。
		//
		// **不能靠它当主判据**（2026-11-28 排查）：缓存是按「订阅 URL 串」的
		// sha1 落盘的，而节点名串的哈希必然不同 —— 以前这里就是拿它当 key，
		// 于是 StartSubMode 永远读不到缓存，只能先拉一遍全量订阅再「发现」
		// 有缓存，白等几十秒。用户看到的正是「导入/刷新节点用很久」。
		cacheKey = subout.NodeCacheKey("sub", strings.Join(subNames(prepared), "|"))
	}

	// 到这一步只剩「启内核 + 验证」，通常十几秒。
	upCtx, cancel := context.WithTimeout(ctx, 230*time.Second)
	defer cancel()

	// 给内核的 tun fd 副本（见 tunfd_unix.go）。0 = 没有副本（用原 fd 或不用 tun）。
	//
	// 声明在 fail 之前：fail 要用它做「内核没接管时由我们关」的收尾。
	var subDup int
	fail := func(e error) error {
		// 取消/失败可能发生在 subout.Start 之后（验证阶段），内核已经跑起来了：
		// 不在这里停掉，断开后的 mihomo 会继续对着已关闭的 tun fd 读写。
		subout.Stop()
		b.mu.Lock()
		b.subPorts = nil
		b.mu.Unlock()
		// 走到这里说明内核**没有**接管这个 fd（接管成功后我们会把它置 0）：
		// 不关就是一条没人读的 tun，系统 VPN 图标会一直挂着。
		if subDup > 0 {
			closeTunFD(subDup)
			subDup = 0
		}
		return e
	}

	// **缓存优先**：缓存里只有「并发延迟 + 下载测速」筛出来的节点（最多 5 个），
	// 命中就点击即连。VPN 已经建立，此时**绝不能**再拉订阅/起临时内核测速
	// （直连 socket 会被自己的 tun 抓走）—— 没缓存就用 prepared 节点（已按
	// 上次测速排序），连接成功后交给后台 rankSubExit 补测写缓存。
	nodes := prepared
	cacheHit := false
	if cached, ok := subout.LoadNodes(cacheKey); ok && len(cached.Nodes) >= 1 {
		cacheHit = true
		nodes = cached.Nodes
		report(fmt.Sprintf(
			"订阅模式：只用缓存的 %d 个已测节点（更新于 %s），跳过订阅与测速",
			len(nodes), cached.SavedAt.Format("01-02 15:04")))
		// **用户手选的节点必须能连上**（2026-11-28 真机，反复出现）。
		//
		// 缓存里只有「下载测速最快的 5 个」。用户在节点页点的是第 6 个（或
		// 手选了一个延迟没那么低、但想用的），缓存一命中就把它挤出 nodes，
		// 下面那段校验必然报「手选节点已不在订阅里，改用自动选择」——
		// 日志里 6 次连接 6 次都是这句，用户看到的则是「我选的节点根本不生效」。
		//
		// 处理：手选节点在 prepared（订阅完整清单）里就把它**补回**来并放到
		// 第一位。补的是 prepared 里那份**完整配置**（server/端口/uuid 都在），
		// 不是只补个名字 —— 少了配置 mihomo 会直接解析失败。
		if selected != "" && !containsName(nodes, selected) {
			for _, p := range prepared {
				if name, _ := p["name"].(string); name == selected {
					nodes = append([]map[string]any{p}, nodes...)
					report(fmt.Sprintf(
						"订阅模式：手选节点「%s」不在测速缓存里，已从订阅清单补回并优先使用", selected))
					break
				}
			}
		}
	} else {
		report(fmt.Sprintf(
			"订阅模式：暂无已测节点缓存，先用解析好的 %d 个节点连接（已按上次测速排序），连接后后台自动测速补缓存",
			len(nodes)))
		// 没有 rank 缓存时，把**刚刚测出有响应**的节点提到前面。
		//
		// 2026-11-25 真机：用户先点了「测延迟」（5/63 有响应），再点连接，
		// 日志却是「暂无已测节点缓存，先用解析好的 63 个节点」→ 按订阅原始顺序
		// 挑了前 3 个（全是被 `ip version error` 打死的），白白试了 55s 才失败。
		// 那 5 个好节点的结论就在内存里（b.subDelays），不用白不用。
		nodes = b.preferResponsive(nodes)
		if selected == "" {
			if ranked := subout.LoadRank("sub"); len(ranked) > 0 {
				nodes = subout.SortByRank(nodes, ranked)
			}
		}
		if n := subNames(nodes); len(n) > 0 {
			report(fmt.Sprintf("订阅模式：优先用历史测速/响应更佳的节点（当前第一顺位：%s）", n[0]))
		}
	}

	mixedPort := freeLoopbackPort()
	dnsPort := freeLoopbackPort()
	apiPort := freeLoopbackPort()
	if mixedPort == 0 || dnsPort == 0 || apiPort == 0 {
		return fail(errors.New("分配本地端口失败"))
	}
	psiphonMihomo := egress == "psiphon"
	nativeEgress := egress == "openvpn"
	var underlaySocksPort, psiphonPort int
	needColdRankPort := (nativeEgress || psiphonMihomo) && !cacheHit && selected == "" && len(nodes) > 1 && len(subout.LoadRank("sub")) == 0
	if psiphonMihomo || nativeEgress {
		underlaySocksPort = freeLoopbackPort()
		if underlaySocksPort == 0 {
			return fail(errors.New("分配前置专用端口失败"))
		}
	}
	if psiphonMihomo {
		psiphonPort = freeLoopbackPort()
		if psiphonPort == 0 {
			return fail(errors.New("分配赛风代理池本地端口失败"))
		}
	}
	// 用户手选的节点（设置页节点列表）：必须真实存在于本轮节点里，
	// 否则 mihomo 解析配置会直接失败。
	useSelect := ""
	if selected != "" {
		for _, n := range subNames(nodes) {
			if n == selected {
				useSelect = selected
				break
			}
		}
		if useSelect == "" {
			report("订阅模式：手选节点已不在订阅里，改用自动选择")
		}
	}
	initialFront := useSelect
	if initialFront == "" {
		if n := subNames(nodes); len(n) > 0 {
			initialFront = n[0]
		}
	}
	// 订阅模式下所有出口（纯节点 / 赛风 / OpenVPN）均由 mihomo 接管系统 tun，
	// 统一执行 BypassCN、fake-ip DNS 与规则分流；赛风作为本地多隧道 SOCKS 池出站。
	subTunFD := tunFD
	mihomoOwnsTun := egress == "" || nativeEgress || psiphonMihomo
	if nativeEgress {
		report("订阅模式：OpenVPN 出口走 mihomo 原生 openvpn 出站（tun 由内核接管，" +
			"出口自带握手/保活/自动重连）")
	} else if psiphonMihomo {
		report(fmt.Sprintf("订阅模式：赛风出口走 mihomo tun + 多隧道 SOCKS 池（socks-port %d -> psiphon-exit %d）",
			underlaySocksPort, psiphonPort))
	}
	if !mihomoOwnsTun {
		subTunFD = 0
	} else if tunFD > 0 {
		// 内核会在 Stop() 时 close 这个 fd；给它一份**裸 dup** 的副本，
		// 原始 fd 仍归 Kotlin 的 ParcelFileDescriptor（见 tunfd_unix.go）。
		//
		// dup 失败 = 这个 fd 已经不归我们了（典型：连接过程中用户点了断开，
		// Kotlin 把 PFD 关了）。**必须整次失败**，不能拿原 fd 硬上 ——
		// 0.2.98 真机就是这么闪退的（见 egress_native_warp_openvpn.go 同一处注释）。
		if cerr := ctx.Err(); cerr != nil {
			return fail(cerr)
		}
		d, derr := dupTunFD(tunFD)
		if derr != nil {
			return fail(fmt.Errorf("系统 tun 已失效（%v）：连接多半已被取消，请重新连接", derr))
		}
		subTunFD, subDup = d, d
		report(fmt.Sprintf("订阅模式：内核用 tun fd %d（dup 自 %d，避免 fdsan 双主导致闪退）", d, tunFD))
	}

	// 原生 OpenVPN 出口：先把节点配置渲染成出站定义。
	//
	// 候选顺序沿用老路径的 freshOpenVPNIDs（「最近失败过的垫后/剔除」）——
	// 公共 VPN Gate 节点掉得很快，同一个死节点重试只是白等。
	//
	// 一次渲染「首选 + 2 个备选」，换中继时只切出口组、不重建配置
	// （依据见 subout 里 egressAltSuffix 的注释）。
	var nativeSpec *subout.EgressSpec
	var nativeCands *nativeEgressCandidates
	if psiphonMihomo && tunFD <= 0 {
		return fail(errors.New("订阅模式 + 赛风需要系统 tun fd（内核的 tun 入站），" +
			"但这次没有拿到：请确认订阅模式已建立系统 VPN 后重连"))
	}
	if nativeEgress {
		// **没有 tun 入站就没有原生出口**（0.2.93）。
		//
		// 原生 openvpn 出站是 mihomo 的一个出站，流量只能从内核的 tun 入站进来。
		// tunFD 为 0 时内核只起 mixed-port，用户流量根本不进 mihomo —— 那样
		// 「原生出口」只是一份没被用到的配置，实际效果等于「订阅模式 + 什么都没叠」。
		//
		// 这种情况必须直接失败，不能假装成功：以前 Kotlin 侧出口模式把 tun 传成 0，
		// 引擎照样报「已启动」，从界面看是连上了，实际数据面完全不同。
		if tunFD <= 0 {
			return fail(errors.New("OpenVPN 原生出口需要系统 tun fd（内核的 tun 入站），" +
				"但这次没有拿到：请确认订阅模式已建立系统 VPN 后重连"))
		}
		b.mu.Lock()
		nodeIDs := append([]string(nil), b.openvpnIDs...)
		b.mu.Unlock()
		nodeIDs = b.freshOpenVPNIDs(nodeIDs, report)
		// 订阅模式的前置是订阅节点本身（不叠加 WARP），系统 tun 的 MTU 由
		// Kotlin 的 SUB_TUN_MTU（1280）决定，所以出口 MTU 按 1280 算。
		cands, serr := b.buildNativeOpenVPNEgress(nodeIDs, warp.FrontMTUFor("", 1280), report)
		if serr != nil {
			return fail(serr)
		}
		withSubIPStack(cands.Spec)
		nativeCands = cands
		nativeSpec = cands.Spec
		report(fmt.Sprintf("订阅模式：OpenVPN 出口候选 %d 个（首选 %s + %d 个备选中继）",
			len(cands.NodeIDs), cands.NodeIDs[0], len(cands.NodeIDs)-1))
	}

	b.mu.Lock()
	rulePolicy := b.rulePolicy
	ruleText := b.ruleText
	b.mu.Unlock()
	var cnCIDRs []string
	var cnDomains []string
	if strings.EqualFold(strings.TrimSpace(rulePolicy), string(warp.PolicyBypassCN)) {
		cnCIDRs, _ = b.loadCNRoutes()
		cnDomains = warp.BuiltinCNDomains()
	}
	egressSpec := nativeSpec
	if psiphonMihomo {
		egressSpec = &subout.EgressSpec{
			Direct: true,
			Proxy: map[string]any{
				"type":   "socks5",
				"server": "127.0.0.1",
				"port":   psiphonPort,
				"udp":    false,
			},
		}
	}
	yamlText, err := subout.BuildConfig(subout.Options{
		TUNFD:     subTunFD,
		MTU:       1280,
		MixedPort: mixedPort,
		DNSPort:   dnsPort,
		APIPort:   apiPort,
		// **直连模式**：BridgeAddr 留空，内核绑物理网卡直接拨节点（不经 WARP）。
		Interface:         iface,
		Proxies:           nodes,
		Group:             "订阅出口",
		Select:            useSelect,
		Egress:            egressSpec,
		RulePolicy:        rulePolicy,
		RuleText:          ruleText,
		CNCIDRs:           cnCIDRs,
		CNDomains:         cnDomains,
		UnderlaySocksPort: underlaySocksPort,
	})
	if err != nil {
		return fail(err)
	}
	// 启动正式内核前再检查一次取消：prepare 阶段用户可能点了断开。
	if upCtx.Err() != nil {
		return fail(fmt.Errorf("订阅模式启动已取消: %w", upCtx.Err()))
	}
	if err := subout.Start(yamlText); err != nil {
		return fail(fmt.Errorf("内核启动失败: %w", err))
	}
	// 内核已经接管 tun fd：之后由它的 Stop() 关闭，我们不再碰这个号。
	subDup = 0
	// 端口登记**紧跟着内核启动**做，不放验证之后。
	//
	// 原生出口（0.2.92）的验证就是「预热 + 查出口 IP」，两件事都要用 mixed-port，
	// 而出口信息的异步查询又要在验证成功那一刻就能拿到端口快照。以前这一步在
	// 验证之后，原生路径就只能读到 nil。
	b.mu.Lock()
	b.subExit = nil
	b.subPorts = &subPorts{api: apiPort, mixed: mixedPort, group: "订阅出口", underlay: underlaySocksPort}
	b.mu.Unlock()
	// 等 REST API 真正就绪（比盲等 400ms 可靠：内核启动时间随节点数变化，
	// 太早请求会 connection refused，整批测速/验证直接失败）。
	if !waitController(apiPort, 5*time.Second) {
		report("内核 REST API 5s 内未就绪（测速/验证可能失败）")
	}
	if needColdRankPort {
		if picked := b.preselectFrontBeforeEgress(
			upCtx, apiPort, underlaySocksPort, cacheKey, initialFront, nodes, report,
		); picked != "" {
			initialFront = picked
		}
	}

	// **端到端验证**：只有真的能出网，才允许界面显示「已连接」。
	//
	// 用户的反馈很明确：「显示已连接就表示可以上网」。之前是先置已连接、再让内核
	// 自己慢慢测节点，于是出现「已连接 + 出口 IP 获取中 + 上下行 0」。
	// 0.2.75 起验证**必须经内核的 mixed-port**（socks5 → 组 → 节点）：Kotlin 侧
	// 把自身包名排除出 VPN 之后，本进程的 socket 是直连的，直接请求 gstatic
	// 只能证明「本机能上网」—— 那正是「显示已连接、App 全打不开」的假阳性。
	if nativeEgress {
		// 原生出口的「验证」就是预热：两者的动作是同一件事 —— 经 mixed-port
		// 发真实请求，逼出口完成握手并转发。区别是预热有窗口、有重试、失败会
		// 换节点，这正是电脑版的做法（warmupOpenVPN + openvpnMaxAttempts）。
		//
		// **必须换节点重试**：VPN Gate 只有约四成节点能完成握手，选中一个
		// 握不上的就整次连接失败，等于把网络质量的随机性甩给用户。
		if err := b.verifyNativeOpenVPNEgress(
			upCtx, apiPort, mixedPort, nativeCands, report); err != nil {
			return fail(err)
		}
	} else if egress != "" {
		// 出口自己做端到端验证：Psiphon 经自己的 SOCKS 探 /meta，OpenVPN 用
		// 服务器下发的新 tun 做真实 HTTPS。这里的 mihomo 只是 SOCKS 载体。
		report("订阅模式：节点前置已就绪，开始叠加出口…")
	} else {
		report("订阅模式：验证能否出网（真实 HTTP，最多试 3 个节点）…")

		// **必须是真实 HTTP 响应，不能只看 TCP 握手**：mihomo 在本地就会接受连接
		// （198.18.0.1 → 订阅节点），节点不转发时 TCP 也是「成功」的。旧验证正是
		// 这样把死节点报成「出网验证通过」—— 真机现象就是连上后首页有 IP、网页全打不开。
		// **验证必须经过内核**（2026-11-23）：Kotlin 侧把自身包名排除出 VPN 之后，
		// 本进程的 socket 是直连的 —— 直接请求 gstatic 只能证明「本机能上网」，
		// 会出现「显示已连接、App 全打不开」的假阳性。
		// 走 mixed-port（socks5）→ 组 → 节点，才是真正的端到端验证。
		verifyProxy, _ := url.Parse(fmt.Sprintf("socks5://127.0.0.1:%d", mixedPort))
		verifyCli := &http.Client{
			Timeout: 8 * time.Second,
			Transport: &http.Transport{
				Proxy:             http.ProxyURL(verifyProxy),
				DisableKeepAlives: true,
			},
		}
		tryVerify := func() (bool, error) {
			var lastErr error
			for i := 0; i < 3; i++ {
				resp, derr := verifyCli.Get("http://www.gstatic.com/generate_204")
				if derr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
					_ = resp.Body.Close()
					if resp.StatusCode == 204 || resp.StatusCode == 200 {
						return true, nil
					}
					derr = fmt.Errorf("HTTP %d", resp.StatusCode)
				}
				lastErr = derr
				if upCtx.Err() != nil {
					return false, upCtx.Err()
				}
				time.Sleep(2 * time.Second)
			}
			return false, lastErr
		}

		// 组内第一个节点常常是死的（公共订阅掉得很快）。验证失败就切下一个，最多 3 个；
		// 不换的话整次连接就废了（真机日志：shadowsocks-1870576255 接受连接但不转发，
		// 出网验证「通过」、实际网页全打不开）。
		names := subNames(nodes)
		maxTries := len(names)
		if maxTries == 0 {
			maxTries = 1
		}
		if maxTries > 3 {
			maxTries = 3
		}
		ok := false
		var dialErr error
		for attempt := 0; attempt < maxTries; attempt++ {
			if attempt > 0 {
				report(fmt.Sprintf("订阅模式：当前节点不通，换下一个（%d/%d）…", attempt+1, maxTries))
				if err := subout.SwitchGroup(apiPort, "订阅出口", names[attempt]); err != nil {
					dialErr = err
					continue
				}
				time.Sleep(300 * time.Millisecond)
			}
			var verr error
			ok, verr = tryVerify()
			if ok {
				// 这次通了：把它从「刚断过」名单里撤掉。
				// 不清的话，一次偶发抖动会让这个节点连 10 分钟都被垫底，
				// 而它其实正是当下少数能用的节点之一。
				b.clearSubNodeFailed(names[attempt])
				break
			}
			dialErr = verr
			// **记住它断了**（2026-11-28 真机「断开重连连不上」根因）。
			//
			// 用户断流后点断开再连，连接流程换了一批端口重新起内核，但节点顺序
			// 还是老样子 —— 第一顺位正是刚断的那个（日志 1084-1700 行连续 5 次
			// i/o timeout 全打同一个 IP），于是「重连也连不上」，只能靠手动换节点。
			// 记下时间，下次 preferResponsive 会把它垫到最后。
			b.markSubNodeFailed(names[attempt])
			if upCtx.Err() != nil {
				break
			}
		}
		if !ok {
			return fail(fmt.Errorf(
				"节点已加载但无法出网（真实 HTTP 请求失败：%v），已取消连接", dialErr))
		}
		report("订阅模式：出网验证通过（真实 HTTP 响应）")
	}

	// 缓存只允许由「并发延迟 + 下载测速」产生（见上面的 testSubNodes），
	// 出网验证通过不等于测过速度 —— 用户明确要求「测试之前不要缓存节点」。

	// 验证期间用户可能已经断开/切换（StopSubExit 取消了 upCtx）：这时不能把
	// 结果当成成功写回去，否则界面会显示「已连接」但内核已经被停掉。
	if upCtx.Err() != nil {
		return fail(fmt.Errorf("订阅出口启动已取消: %w", upCtx.Err()))
	}

	// 记下内核端口（测速 / 延迟 / 流量统计都靠它）。
	//
	// 已经在内核启动后登记过了（原生出口的预热阶段就要用），这里只补一次
	// 「验证期间端口没被换掉」的确认：验证过程中用户可能断开又连，那会起一套
	// 新端口，旧快照写回去会让界面读到新内核的、却以为是这一轮的。
	b.mu.Lock()
	b.subExit = nil
	cur := b.subPorts
	b.mu.Unlock()
	if cur == nil || cur.api != apiPort || cur.mixed != mixedPort {
		return fail(errors.New("验证期间内核被换掉了（可能已断开重连），本次启动作废"))
	}

	// 出口叠加：数据路径与电脑版一致 ——
	//   客户端 → tun ← 出口（Psiphon / OpenVPN）→ 本地 SOCKS（mihomo）→ 订阅节点 → 目标
	// 出口接管系统 tun，mihomo 只当「前置拨号」的 SOCKS 服务器。
	//
	// **原生 OpenVPN 出口除外**（0.2.92）：它已经是 mihomo 的一个出站，出口与前置
	// 都在同一个内核里，上面这段「出口 ← SOCKS → 前置」的双组件结构不再成立。
	// 它的验证已经在上面的 nativeEgress 分支里做完（预热成功 = 真的在转发），
	// 这里只剩「记状态 + 查出口信息」—— 都由 markNativeEgressReady 负责。
	if nativeEgress {
		report(fmt.Sprintf("订阅模式 + OpenVPN 已启动（原生出站，前置 %d 个订阅节点）",
			len(nodes)))
		return nil
	}
	if egress != "" {
		egressCtx, egressCancel := context.WithTimeout(upCtx, 180*time.Second)
		defer egressCancel()
		// **出口模式下前置必须按带宽挑，不能只按延迟**（2026-11-28 真机
		// 「赛风换节点能连但只有几兆」的根因）。
		//
		// 数据路径是「出口 → 本地 SOCKS → 订阅节点」，出口自己不产生带宽，
		// 整条链路的速度上限就是**这一个前置节点的单流速度**。而 nodes 是按
		// 延迟排的（延迟缓存 / preferResponsive），优选域名这类节点延迟低到
		// 30ms、单流却只有几百 KB/s —— 于是「连上了、只有几兆」。
		// 出口模式下 rankSubExit 是不跑的（它测速会跟出口抢带宽），所以这里
		// 必须补一次「按带宽选前置」，否则永远按延迟挑。
		//
		// 优先用已有的下载测速结果（缓存里就有），没有再实测 —— 实测 6 个节点
		// 要十几秒，命中缓存时没必要让用户等。
		b.reselectFrontByBandwidth(apiPort, mixedPort, nodes, egress, report)
		switch egress {
		case "psiphon":
			b.mu.Lock()
			clientConfig := b.psiphonConfig
			dns := b.psiphonDNS
			region := b.psiphonRegion
			b.mu.Unlock()
			if clientConfig == "" {
				return fail(errors.New("缺少官方 Psiphon client.config（需随包提供）"))
			}
			hs := 4 * time.Second
			// 前置节点轮换：赛风失败多半是前置节点死了。每次失败切到下一个订阅节点再叠加，
			// 注意带 Egress 时订阅节点在「订阅节点」组内，不在「订阅出口」组内。
			triedFront := map[string]bool{}
			if initialFront != "" {
				triedFront[initialFront] = true
			}
			var sess *warp.Session
			var perr error
			for attempt := 0; attempt < 3; attempt++ {
				if attempt > 0 {
					name, ok := b.rotateSubFrontGroup(apiPort, subout.BaseGroupName, nodes, triedFront)
					if !ok {
						break
					}
					report(fmt.Sprintf("订阅模式 + 赛风：换前置节点「%s」再试（%d/3）…", name, attempt+1))
				}
				sess, perr = warp.DialPsiphon(egressCtx, warp.PsiphonOptions{
					ClientConfigJSON: clientConfig,
					DNS:              dns,
					EgressRegion:     region,
					DataDir:          filepath.Join(b.workDir, "psiphon"),
					TunFD:            0, // mihomo 已接管系统 tun，Psiphon 以多隧道 SOCKS5 池出站
					SocksOnly:        true,
					SocksPort:        psiphonPort,
					TunnelPoolSize:   3,
					SSHChannelWindow: 128,
					// **订阅节点作前置**：经专用 socks-port（IN-PORT 直入「订阅节点」组），彻底与出口/分流隔离。
					UnderlaySocks:    fmt.Sprintf("127.0.0.1:%d", underlaySocksPort),
					UnderlayProto:    "subscription",
					HandshakeTimeout: hs,
					VerifyTimeout:    8 * time.Second,
					Budget:           60 * time.Second,
					// 订阅前置必须关 tactics（见 buildPsiphonConfigWithMode）
					SuppressTactics: true,
					Report:          func(s string) { report("[psiphon] " + s) },
				})
				if perr == nil {
					break
				}
				report(fmt.Sprintf("订阅模式 + 赛风：前置节点失败（%v）", perr))
				if egressCtx.Err() != nil {
					break
				}
			}
			if perr != nil {
				return fail(fmt.Errorf("赛风出口失败: %w", perr))
			}
			b.mu.Lock()
			b.session = sess
			b.mu.Unlock()
			b.setSubEgressInfo(sess.ExitIP, sess.Country)
			b.setSubEgressKind("psiphon")
			report(fmt.Sprintf("订阅模式 + 赛风已启动（mihomo tun + 赛风 3 隧道 SOCKS 池，前置「%s」，出口 %s %s）",
				initialFront, sess.Country, sess.ExitIP))
		case "openvpn":
			// 8s 握手预算：4s 在「前置 → VPN Gate」这条两跳链路上太短（真机日志里
			// 两次尝试都在 4s 卡掉），而节点测速那条路用的是 12s。
			res, perr := b.connectOpenVPNWithUnderlay(egressCtx, report, 8*time.Second, tunFD,
				fmt.Sprintf("127.0.0.1:%d", mixedPort), apiPort, nodes)
			if perr != nil {
				return fail(fmt.Errorf("OpenVPN 出口失败: %w", perr))
			}
			b.setSubEgressInfo(res.ExitIP, res.Country)
			b.setSubEgressKind("openvpn")
			report(fmt.Sprintf("订阅模式 + OpenVPN 已启动（前置 %d 个订阅节点，出口 %s %s）",
				len(nodes), res.Country, res.ExitIP))
		}
		// 出口模式下节点测速会抢带宽，只在纯节点模式跑后台排名。
		return nil
	}

	// 后台按速度测一轮并把「测过的完整配置」写进节点缓存（测过才写，
	// 用户明确要求「测试之前不要缓存节点」）。
	go b.rankSubExit("sub", cacheKey, nodes, report)
	// 会话内每 10 分钟重测一次：公共订阅节点掉得快，别一直跑在死节点上。
	go b.keepSubExitFresh("sub", cacheKey, nodes, 10*time.Minute)
	report(fmt.Sprintf("订阅模式已启动（%d 个节点，直连不经 WARP，mixed-port %d）", len(nodes), mixedPort))
	return nil
}

// waitController 等内核 REST API 就绪。
//
// 盲等固定时间不可靠：内核启动耗时随节点数变化（几十个节点要几百毫秒），
// 太早发请求就是 connection refused —— 延迟测试会整批 0 响应。
func waitController(apiPort int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if subout.ProbeController(apiPort) == nil {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// freeLoopbackPort 向内核要一个空闲的本地端口（拿到后立刻释放，交给 mihomo 用）。
func freeLoopbackPort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer l.Close()
	if a, ok := l.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}

// SubEgressLatency 经**当前叠加的出口**测一次真实往返延迟（毫秒）。
//
// 两种出口走两条完全不同的路，必须分开：
//
//   - 原生 OpenVPN 出口：出口是 mihomo 的一个出站，/proxies/订阅出口/delay
//     就是最准的读数（内核自己发的请求，含节点与中继两跳）；
//   - 赛风出口（订阅模式与 WARP 模式都一样）：出口在 mihomo 之外，mihomo 里
//     只有一个「订阅出口」组指向**前置节点**，问它得到的是前置的延迟，
//     不是用户实际链路的延迟。必须经 Psiphon 自己的 SOCKS 拨。
//
// 为什么要这个方法（2026-11-30 真机）：
//
//	订阅模式 + OpenVPN：延迟从头到尾「测量中」（hostProbe=false 把整段挡掉）；
//	WARP 模式 + 赛风：延迟有但上下行 0（延迟其实来自另一条路径）。
//
// 返回值 ok=false = 这次没测通，调用方应保留上一次的数值。
func (b *warpBackend) SubEgressLatency() (int64, bool) {
	b.mu.Lock()
	sess := b.session
	kind := b.subEgressKind
	native := kind == "openvpn" && b.subExitNodeID != ""
	b.mu.Unlock()

	// 赛风出口：经它自己的 SOCKS 拨，这条路与 hostProbe 无关。
	if kind == "psiphon" && sess != nil {
		if ms, ok := sess.ExitLatency(3, 6*time.Second); ok {
			return ms, true
		}
		return 0, false
	}
	if native {
		return b.SubExitDelay()
	}
	// 纯节点订阅：出口组就是节点本身，问 mihomo 即可。
	if kind == "" && b.SubExitKindNode() {
		return b.SubExitDelay()
	}
	return 0, false
}

// SubExitKindNode 报告「当前订阅会话是纯节点模式（没有叠加出口）」。
func (b *warpBackend) SubExitKindNode() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subEgressKind == "" && b.subPorts != nil
}

// SubExitDelay 问 mihomo 要「当前订阅出口组」的真实延迟（经节点发一次 HTTP）。
//
// 订阅出口下不能用 warp.ProbeLatency：那个 TCP 在本地 mihomo 上就被接受了，
// 返回的是 1-2ms 的假值（真机日志里首页显示 1/2）。mihomo 的 /delay 是真正
// 经节点请求，才是用户实际链路的延迟。
func (b *warpBackend) SubExitDelay() (int64, bool) {
	b.mu.Lock()
	ports := b.subPorts
	b.mu.Unlock()
	if ports == nil || ports.api <= 0 || ports.group == "" {
		return 0, false
	}
	u := fmt.Sprintf("http://127.0.0.1:%d/proxies/%s/delay?timeout=5000&url=%s",
		ports.api, url.PathEscape(ports.group),
		url.QueryEscape(subout.DelayProbeURL))
	cli := &http.Client{Timeout: 6 * time.Second}
	resp, err := cli.Get(u)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	var out struct {
		Delay int64 `json:"delay"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || out.Delay <= 0 {
		return 0, false
	}
	return out.Delay, true
}

// SubExitTraffic 返回订阅出口内核的累计上传/下载字节数（来自 mihomo 的
// /connections）。订阅出口的数据面是 mihomo 直接读 tun，引擎的 Session 计数
// 恒为 0；没有这个，首页的上下行速率永远显示 0 B/s。
//
// 返回值方向与 warpBackend.Counters 一致：(tx=上传, rx=下载)。
// 内核没起来 / API 暂不可达时返回 0，调用方会退回原有计数器。
func (b *warpBackend) SubExitTraffic() (uint64, uint64) {
	b.mu.Lock()
	ports := b.subPorts
	b.mu.Unlock()
	if ports == nil || ports.api <= 0 {
		return 0, 0
	}
	cli := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/connections", ports.api))
	if err != nil {
		return 0, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0
	}
	var out struct {
		DownloadTotal uint64 `json:"downloadTotal"`
		UploadTotal   uint64 `json:"uploadTotal"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return 0, 0
	}
	return out.UploadTotal, out.DownloadTotal
}

// 节点缓存刷新的串行保护。
var (
	// subCacheMu 让「缓存刷新」与「连接启动内核」不重叠：刷新收尾会
	// subout.Stop()，绝不能停掉刚启动的会话内核。连接会在启动内核前等这把锁。
	subCacheMu sync.Mutex
	// subCancelMu 保护 subCacheCancel；StopSubExit 会 cancel 正在跑的刷新。
	subCancelMu    sync.Mutex
	subCacheCancel context.CancelFunc
)

// pickLoopbackPorts 取 n 个互不相同的空闲本地端口（拿到后立刻释放，交给 mihomo）。
func pickLoopbackPorts(n int) []int {
	out := make([]int, 0, n)
	seen := map[int]bool{}
	for len(out) < n {
		p := freeLoopbackPort()
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
			continue
		}
		if len(out) > 0 && p == 0 {
			return out // 实在分配不出来，交给调用方判定
		}
	}
	return out
}

// fetchSubscription 直连拉取一份订阅（**不经 WARP、不经 VPN**：订阅模式在系统
// VPN 建立之前调用，此刻直连是安全的，也与电脑版行为一致）。GitHub 的
// /raw/main/ 地址偶尔 404，raw.githubusercontent.com 同一份文件的直链自动回退。
func fetchSubscription(ctx context.Context, subURL string, report func(string)) ([]byte, error) {
	urls := []string{subURL}
	if strings.Contains(subURL, "github.com/") && strings.Contains(subURL, "/raw/") {
		alt := strings.Replace(subURL, "github.com/", "raw.githubusercontent.com/", 1)
		alt = strings.Replace(alt, "/raw/", "/", 1)
		if alt != subURL {
			urls = append(urls, alt)
		}
	}
	// 带 protect 的直连：订阅模式在系统 VPN 已经开着的时候拉订阅，socket 不
	// protect 就会被自己的 tun 抓走（黑洞）。桌面/未开 VPN 时 protect 是空操作。
	direct := &http.Client{
		Timeout: 45 * time.Second,
		Transport: &http.Transport{
			DialContext:         warp.ProtectedDialer().DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
	var lastErr error
	for _, u := range urls {
		for i := 0; i < 3; i++ {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if rerr != nil {
				return nil, rerr
			}
			resp, err := direct.Do(req)
			if err == nil {
				if resp.StatusCode != http.StatusOK {
					resp.Body.Close()
					lastErr = fmt.Errorf("订阅返回 HTTP %d", resp.StatusCode)
				} else {
					buf, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
					resp.Body.Close()
					if rerr == nil {
						return buf, nil
					}
					lastErr = rerr
				}
			} else {
				lastErr = err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			report(fmt.Sprintf("拉取订阅失败（第 %d/3 次）：%v，1 秒后重试…", i+1, lastErr))
			time.Sleep(time.Second)
		}
		if len(urls) > 1 {
			report("订阅地址返回错误，换 raw.githubusercontent.com 直链再试…")
		}
	}
	if lastErr == nil {
		lastErr = errors.New("订阅地址不可用")
	}
	return nil, lastErr
}

// splitSubURLs 把多行 / 逗号分隔的订阅地址拆成列表（支持一次添加多个订阅）。
func splitSubURLs(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// SubSourceSpec 是一条订阅源（与 Kotlin 的 SubSource 一一对应）。
type SubSourceSpec struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	URL   string `json:"url"`
	Group string `json:"group"`
	// Content 非空 = 内联的 Clash YAML（剪贴板 / 文件导入），不联网拉取。
	Content string `json:"content"`
	// AgeSecret 是 age 私钥（AGE-SECRET-KEY-1…），用于解密 age 加密的订阅。
	AgeSecret string `json:"ageSecret"`
}

// parseSubSources 解析订阅源 JSON；兼容旧的多行 URL 文本（每行一个地址）。
func parseSubSources(raw string) []SubSourceSpec {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var list []SubSourceSpec
		if err := json.Unmarshal([]byte(raw), &list); err == nil {
			out := make([]SubSourceSpec, 0, len(list))
			for _, s := range list {
				if strings.TrimSpace(s.URL) == "" && strings.TrimSpace(s.Content) == "" {
					continue
				}
				if s.Name == "" {
					if s.URL != "" {
						s.Name = s.URL
					} else {
						s.Name = "本地订阅"
					}
				}
				out = append(out, s)
			}
			return out
		}
	}
	// 旧格式：换行/逗号分隔的纯 URL。
	var out []SubSourceSpec
	for i, u := range splitSubURLs(raw) {
		out = append(out, SubSourceSpec{ID: fmt.Sprintf("legacy-%d", i), Name: u, URL: u})
	}
	return out
}

// prepareSubNodes 直连拉取**全部**订阅并解析成节点列表。必须在系统 VPN 建立
// **之前**调用（VPN 一开，本进程的直连 socket 会被自己的 tun 抓走）。
//
// 流程与电脑版 subscribe.go 一致：逐个源拉取 → 取 Clash YAML 顶层 proxies →
// 域名解析成 IP → 跨订阅按名字去重（mihomo 对重名节点会自动加后缀，导致
// SwitchGroup 按名字找不到）。结果暂存在 backend 内存里等 StartSubMode 使用；
// 这里**不选节点、不写缓存** —— 缓存只能由下载测速产生。
//
// fullList 为 false 时允许走「已测节点缓存」快路（见下面的注释）；为 true 时
// 一定拉全量订阅 —— 测延迟、选节点这些界面操作需要完整的节点清单。
func (b *warpBackend) prepareSubNodes(
	ctx context.Context, subSources string, fullList bool, report func(string),
) ([]map[string]any, string, error) {
	sources := parseSubSources(subSources)
	if len(sources) == 0 {
		return nil, "", errors.New("没有订阅源：先在「模式 → 订阅管理」里添加 Clash 订阅")
	}
	// **已测速缓存优先**（2026-11-28 用户：订阅导入 / 刷新节点用很久，FlClash
	// 导入进去立刻就能看到节点）。
	//
	// 以前这里无条件先拉订阅：哪怕 StartSubMode 马上就要走「只用缓存的 5 个
	// 已测节点，跳过订阅与测速」，也照样先花掉一次完整的
	// 「HTTP 拉取 + YAML 解析 123 条 + 33 个域名解析成 IP」。
	// 真机日志里那四行（拉取 → 共 123 条 → 可用 63 个 ×2 → 然后才说「只用缓存」）
	// 就是这个浪费，耗时全落在点连接之后的第一秒到几十秒之间。
	//
	// 缓存里存的是**完整节点配置**（server 已经是 IP），直接拿来当 prepared 足够
	// 让 StartSubMode 启内核。
	cacheKey := subout.NodeCacheKey("sub", subSources)
	if !fullList {
		if cached, ok := subout.LoadNodes(cacheKey); ok && len(cached.Nodes) >= 1 {
			report(fmt.Sprintf(
				"订阅模式：命中已测节点缓存（%d 个，更新于 %s），直接使用，不拉订阅",
				len(cached.Nodes), cached.SavedAt.Format("01-02 15:04")))
			b.mu.Lock()
			b.subPrepared = cached.Nodes
			b.subPreparedKey = cacheKey
			b.mu.Unlock()
			return cached.Nodes, fmt.Sprintf("订阅模式：%d 个已测节点（本地缓存）", len(cached.Nodes)), nil
		}
	}
	var all []map[string]any
	parsedCount, failed := 0, 0
	for i, src := range sources {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		label := src.Name
		if label == "" {
			label = src.URL
		}
		var buf []byte
		var err error
		if strings.TrimSpace(src.Content) != "" {
			// 内联内容（剪贴板 / 文件导入）：直接用，不联网。
			report(fmt.Sprintf("订阅模式：解析本地订阅「%s」（%d/%d）…", label, i+1, len(sources)))
			buf = []byte(src.Content)
		} else {
			report(fmt.Sprintf("订阅模式：拉取订阅「%s」（%d/%d，直连，不建 WARP）…", label, i+1, len(sources)))
			buf, err = fetchSubscription(ctx, src.URL, report)
		}
		if err != nil {
			failed++
			report(fmt.Sprintf("订阅「%s」拉取失败：%v（跳过，继续下一个）", label, err))
			continue
		}
		parsed, note, err := subout.ParseSubscriptionWithSecret(buf, src.AgeSecret)
		if err != nil {
			failed++
			report(fmt.Sprintf("订阅「%s」解析失败：%v（跳过，继续下一个）", label, err))
			continue
		}
		report(fmt.Sprintf("订阅「%s」：%s", label, note))
		// 给每个节点打上归属标记（界面按订阅分组显示），名字跨订阅重名时加后缀。
		for _, p := range parsed {
			p["__sub"] = src.ID
			p["__subname"] = label
			p["__subgroup"] = src.Group
		}
		all = append(all, parsed...)
		parsedCount++
	}
	if len(all) == 0 {
		if failed > 0 {
			return nil, "", fmt.Errorf("%d 个订阅全部拉取/解析失败（直连被墙时请用可直连的订阅地址）", len(sources))
		}
		return nil, "", errors.New("订阅里没有可用节点")
	}
	// 跨订阅去重：同名节点加「(订阅名)」后缀，否则 mihomo 会自动改名，
	// 导致界面里选中的名字在组里找不到。
	seen := map[string]bool{}
	nodes := make([]map[string]any, 0, len(all))
	for _, p := range all {
		name, _ := p["name"].(string)
		if name == "" {
			continue
		}
		if seen[name] {
			subName, _ := p["__subname"].(string)
			if subName == "" {
				subName = "订阅"
			}
			candidate := fmt.Sprintf("%s (%s)", name, subName)
			for n := 2; seen[candidate]; n++ {
				candidate = fmt.Sprintf("%s (%s) %d", name, subName, n)
			}
			p["name"] = candidate
			name = candidate
		}
		seen[name] = true
		nodes = append(nodes, p)
	}
	// 节点域名 → IP：**解析失败保留域名**（交给 mihomo 的 proxy-server-nameserver
	// 在拨号时解析）—— 墙内宿主 DNS 经常解析失败/被污染，丢掉它们等于丢掉大半节点
	// （真机 2026-11-21：43 个解析失败、剩下 20 个只有 1 个能连）。
	// 订阅模式是直连 + 自有 tun，hysteria2 / tuic / wireguard 全部保留。
	var resolved, dnsLeft, udpSkipped, v6Skipped int
	nodes, resolved, dnsLeft, udpSkipped, v6Skipped = subout.ResolveNodeServers(nodes, true)
	if len(nodes) == 0 {
		return nil, "", errors.New("订阅里没有可用节点")
	}
	summary := fmt.Sprintf("订阅模式：%d 个订阅源，可用节点 %d 个（%d 个域名转 IP，%d 个留给内核解析）",
		parsedCount, len(nodes), resolved, dnsLeft)
	if v6Skipped > 0 {
		summary += fmt.Sprintf("，丢弃 %d 个仅 IPv6 节点（本机没有 v6 路由）", v6Skipped)
	}
	_ = udpSkipped
	report(summary)
	// 上次的测速结果排序：最快在前（下载测速写回的 rank）。
	if ranked := subout.LoadRank("sub"); len(ranked) > 0 {
		nodes = subout.SortByRank(nodes, ranked)
	}
	b.mu.Lock()
	b.subPrepared = nodes
	b.subPreparedKey = subout.NodeCacheKey("sub", subSources)
	b.mu.Unlock()
	return nodes, summary, nil
}

// ClearSubNodes 丢掉已解析的订阅节点与它们的延迟结果（0.2.100）。
//
// 什么时候调：删除 / 编辑订阅之后。
//
// 为什么必须有：subPrepared 是「最近一次 prepareSubNodes 的产物」，而界面的
// 节点列表直接读它（subNodeList）。删掉一条订阅只是改了设置里的 URL 列表，
// 没有任何东西通知引擎 —— 于是节点列表里那些节点**照旧显示**，点进去还能选，
// 选了之后连接才发现配置已经没了。真机反馈（2026-12-02）：「删除订阅，但节点
// 并没有被同步删除」。
//
// 这里只清内存里的解析结果（subPrepared / subPreparedKey）和延迟表；
// **不动磁盘上的节点缓存** —— 那是按「订阅 URL 串的 sha1」存的，源变了 key 就
// 变了，天然不会命中旧数据；留着它反而能在重新添加同一份订阅时秒开。
func (b *warpBackend) ClearSubNodes() int {
	b.mu.Lock()
	n := len(b.subPrepared)
	b.subPrepared = nil
	b.subPreparedKey = ""
	b.subDelays = nil
	b.mu.Unlock()
	return n
}

// subNodeListJSON 把最近一次 prepareSubNodes 的节点列表编码给界面：
// 按订阅分组显示需要 subId/subName/subGroup，延迟/速度来自测速缓存。
func (b *warpBackend) subNodeListJSON() string {
	b.mu.Lock()
	nodes := append([]map[string]any(nil), b.subPrepared...)
	transient := make(map[string]int64, len(b.subDelays))
	for k, v := range b.subDelays {
		transient[k] = v
	}
	b.mu.Unlock()
	rank := map[string]subout.RankResult{}
	for _, r := range subout.LoadRank("sub") {
		rank[r.Name] = r
	}
	out := make([]map[string]any, 0, len(nodes))
	for _, p := range nodes {
		name, _ := p["name"].(string)
		if name == "" {
			continue
		}
		typ, _ := p["type"].(string)
		subID, _ := p["__sub"].(string)
		subName, _ := p["__subname"].(string)
		group, _ := p["__subgroup"].(string)
		r := rank[name]
		delay := r.Delay.Milliseconds()
		// 瞬态结果优先：它含「超时 -1」，能让界面区分「超时」和「未测」。
		if v, ok := transient[name]; ok {
			delay = v
		}
		out = append(out, map[string]any{
			"name":    name,
			"type":    typ,
			"subId":   subID,
			"subName": subName,
			"group":   group,
			"bps":     r.Bps,
			"delayMs": delay,
		})
	}
	if b.delayTestRunning() {
		// 测延迟期间的**轮询**不能重新排序：界面每 400ms 读一次这份列表，
		// 边测边排会让正在看的行不停跳（刚跳到第一行，下一批又把它挤下去）。
		// 保持订阅原序，等测完（标志位清掉）再排一次 —— 用户看到的是
		// 「数字一个一个填上，最后整体归位」。
		buf, _ := json.Marshal(out)
		return string(buf)
	}
	// 测过延迟的按延迟升序在前，未测的中间，超时（0）的垫底 —— 用户要求
	// 「延迟测完按结果排序」。
	sort.SliceStable(out, func(i, j int) bool {
		di, _ := out[i]["delayMs"].(int64)
		dj, _ := out[j]["delayMs"].(int64)
		rankOf := func(d int64) int {
			if d > 0 {
				return 0
			}
			if d == 0 {
				return 1
			}
			return 2
		}
		ri, rj := rankOf(di), rankOf(dj)
		if ri != rj {
			return ri < rj
		}
		if ri == 0 && di != dj {
			return di < dj
		}
		return false
	})
	buf, _ := json.Marshal(out)
	return string(buf)
}

// delayText 是「测延迟 i/N」那行日志里的结果描述。
func delayText(ms int64) string {
	switch {
	case ms > 0:
		return fmt.Sprintf("%d ms", ms)
	case ms == 0:
		return "未测"
	default:
		return "超时"
	}
}

// testSubNodeDelays 对订阅里的全部节点做一次延迟测试（节点页的「测延迟」）。
//
// 若已有内核在跑（连接中/已连接）就用它的 controller，否则起一个 TUNFD=0 的
// 临时内核（绑物理网卡直连），跑完立即停掉。结果写回 rank 缓存（保留旧的
// 下载速度，只更新延迟），并返回带 ok 标记的完整列表。
func (b *warpBackend) testSubNodeDelays(
	ctx context.Context, subSources, iface string, report func(string),
) ([]map[string]any, error) {
	b.mu.Lock()
	nodes := append([]map[string]any(nil), b.subPrepared...)
	b.mu.Unlock()
	if len(nodes) == 0 {
		var err error
		// 测延迟要列出**全部**节点：缓存里只有最快的 5 个，用它测会显示「只有 5 个」。
		nodes, _, err = b.prepareSubNodes(ctx, subSources, true, report)
		if err != nil {
			return nil, err
		}
	}
	names := subNames(nodes)
	if len(names) == 0 {
		return nil, errors.New("订阅里没有可测的节点")
	}

	b.mu.Lock()
	sp := b.subPorts
	b.mu.Unlock()

	// 标记「正在测」：界面会在这个窗口里每 400ms 拉一次列表，
	// subNodeListJSON 在窗口内**不排序**（否则行会边测边跳）。
	b.setDelayTestRunning(true)
	defer b.setDelayTestRunning(false)

	// 逐节点**流式**测试：每测完一个就写进 b.subDelays 并打一行日志，
	// 界面轮询 subNodeList 就能「测一个显示一个」，而不是等整组测完才刷新。
	//
	// 为什么放弃 `/group/{组名}/delay`（一次请求、内核内部并发，理论上更快）：
	// 那个接口只有在**全部节点**测完（或整组超时）才返回一个 map，界面上就只能
	// 干等 15–20 秒 —— 用户明确要求「测试一个显示一个」。
	delays := make(map[string]int64, len(names))
	var dmu sync.Mutex
	done := 0
	onResult := func(name string, ms int64) {
		b.mu.Lock()
		if b.subDelays == nil {
			b.subDelays = make(map[string]int64, len(names))
		}
		b.subDelays[name] = ms
		b.mu.Unlock()

		dmu.Lock()
		delays[name] = ms
		done++
		n := done
		dmu.Unlock()
		// 一行一个节点：界面拿它显示「正在测 xxx（12/63）」。
		report(fmt.Sprintf("测延迟 %d/%d：%s %s", n, len(names), name, delayText(ms)))
	}

	// 失败原因只打前 6 条（63 个全死时会刷屏），足够定位是哪一类问题。
	var reasonMu sync.Mutex
	reasonLogged := 0
	firstReasonText := ""
	onReason := func(name, reason string) {
		reasonMu.Lock()
		show := reasonLogged < 6
		if show {
			reasonLogged++
		}
		if firstReasonText == "" {
			firstReasonText = name + "：" + reason
		}
		reasonMu.Unlock()
		if show {
			report(fmt.Sprintf("测延迟 %s 失败原因：%s", name, reason))
		}
	}
	firstReason := func() string {
		reasonMu.Lock()
		defer reasonMu.Unlock()
		return firstReasonText
	}

	// 单节点 10s / 并发 8：以前是 5s / 24。24 条 TLS 握手同时在手机网络上跑，
	// 丢包会把整批拖到超时；5s 又短于 Cloudflare 前置节点真实的首次握手耗时。
	const delayProbeTimeout = 10 * time.Second
	const delayWorkers = 8
	probeAPI := 0
	if subout.Running() && sp != nil {
		probeAPI = sp.api
		report(fmt.Sprintf("节点延迟测试：复用当前内核，逐节点测（共 %d 个，测完一个显示一个）…", len(names)))
	} else {
		if strings.TrimSpace(iface) == "" {
			return nil, errors.New("拿不到物理网卡名，无法直连测延迟")
		}
		subCacheMu.Lock()
		defer subCacheMu.Unlock()
		ports := pickLoopbackPorts(3)
		if len(ports) < 3 {
			return nil, errors.New("分配本地端口失败")
		}
		yamlText, err := subout.BuildConfig(subout.Options{
			TUNFD:     0,
			MTU:       1280,
			MixedPort: ports[0],
			DNSPort:   ports[1],
			APIPort:   ports[2],
			Interface: iface, // 直连模式
			Proxies:   nodes,
			Group:     "订阅出口",
		})
		if err != nil {
			return nil, err
		}
		report(fmt.Sprintf("节点延迟测试：起临时内核，逐节点测（共 %d 个，测完一个显示一个）…", len(names)))
		if err := subout.Start(yamlText); err != nil {
			return nil, fmt.Errorf("临时内核启动失败: %w", err)
		}
		defer subout.Stop()
		if !waitController(ports[2], 5*time.Second) {
			return nil, errors.New("临时内核 REST API 5s 内未就绪")
		}
		probeAPI = ports[2]
	}

	subout.MeasureNodeDelaysStreamWith(probeAPI, names, subout.DelayProbe{
		URL:      subout.DelayProbeURL,
		Timeout:  delayProbeTimeout,
		Workers:  delayWorkers,
		OnReason: onReason,
	}, onResult)

	// 第二轮：只补测第一轮失败的节点。
	//
	// 为什么需要（2026-11-28 真机 0/63）：Cloudflare 前置节点从国内拨出去，
	// 首包要走 DNS + TCP + TLS + WS 一整套，连接日志里实测要 20s 才握上手。
	// 单轮 10s 判死等于把「慢」当「死」，而用户随后点连接用的正是这些「超时」
	// 节点，还能连上。补测给 15s + 换一个更容易通的目标，把两者分开。
	var retryNames []string
	for _, name := range names {
		dmu.Lock()
		ms := delays[name]
		dmu.Unlock()
		if ms <= 0 {
			retryNames = append(retryNames, name)
		}
	}
	if len(retryNames) > 0 && probeAPI > 0 {
		// 补测最多 16 个：临时内核跑着的时候 subCacheMu 一直被占，连接会被挡住，
		// 63 个全死时无限补测会把「点连接没反应」变成新问题（16 个 / 8 路 =
		// 两轮，最坏 30 秒）。剩下的保持「超时」，日志里说清楚。
		firstOK := len(names) - len(retryNames)
		skippedRetry := 0
		if len(retryNames) > 16 {
			skippedRetry = len(retryNames) - 16
			retryNames = retryNames[:16]
		}
		note := ""
		if skippedRetry > 0 {
			note = fmt.Sprintf("，其余 %d 个不再补测", skippedRetry)
		}
		report(fmt.Sprintf("测延迟：第一轮 %d/%d 有响应，补测 %d 个（15s 超时 + 备用目标）%s",
			firstOK, len(names), len(retryNames), note))
		var rmu sync.Mutex
		retryDone := 0
		subout.MeasureNodeDelaysStreamWith(probeAPI, retryNames, subout.DelayProbe{
			URL:     subout.DelayProbeFallbackURL,
			Timeout: 15 * time.Second,
			Workers: 8,
		}, func(name string, ms int64) {
			rmu.Lock()
			retryDone++
			n := retryDone
			rmu.Unlock()
			if ms > 0 {
				b.mu.Lock()
				if b.subDelays == nil {
					b.subDelays = make(map[string]int64, len(names))
				}
				b.subDelays[name] = ms
				b.mu.Unlock()
				dmu.Lock()
				delays[name] = ms
				dmu.Unlock()
			}
			report(fmt.Sprintf("补测 %d/%d：%s %s", n, len(retryNames), name, delayText(ms)))
		})
	}

	// 全部没响应时给出可定位的诊断：是控制器没起来，还是节点全不可用。
	allDead := true
	for _, ms := range delays {
		if ms > 0 {
			allDead = false
			break
		}
	}
	if allDead && probeAPI > 0 {
		if verr := subout.ProbeController(probeAPI); verr != nil {
			report(fmt.Sprintf("诊断：内核 REST API 不可达（%v）—— 延迟测试无法进行", verr))
		} else if r := firstReason(); r != "" {
			// 有原因就照实说：域名解析失败 / TLS 被拒 / 拨号超时 的修法完全不同。
			report(fmt.Sprintf("诊断：内核 REST API 正常，但所有节点都没响应。第一条失败原因：%s", r))
		} else {
			report("诊断：内核 REST API 正常，但所有节点都没响应（节点不通）")
		}
	}

	// 兜底：任何一个没拿到结果的节点都记 -1（超时），界面靠它区分「超时」和「未测」。
	b.mu.Lock()
	if b.subDelays == nil {
		b.subDelays = make(map[string]int64, len(names))
	}
	for _, name := range names {
		if _, ok := delays[name]; !ok {
			b.subDelays[name] = -1
		}
	}
	b.mu.Unlock()

	// 合并进 rank 缓存：延迟更新，下载速度保留（没测速过就还是 0）。
	old := map[string]int64{}
	for _, r := range subout.LoadRank("sub") {
		old[r.Name] = r.Bps
	}
	merged := make([]subout.RankResult, 0, len(names))
	okCount := 0
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		ms := delays[name]
		if ms > 0 {
			okCount++
			merged = append(merged, subout.RankResult{
				Name:  name,
				Delay: time.Duration(ms) * time.Millisecond,
				Bps:   old[name],
			})
		}
		out = append(out, map[string]any{"name": name, "delayMs": ms, "ok": ms > 0})
	}
	if len(merged) > 0 {
		// 用户要求「测完按延迟结果排序」：rank 缓存按延迟升序，连接时
		// SortByRank 会优先用低延迟节点。
		sort.SliceStable(merged, func(i, j int) bool { return merged[i].Delay < merged[j].Delay })
		subout.SaveRank("sub", merged)
	}
	// 完整结果（含超时 -1）落盘：连接一次 / 切模式 / 重启进程之后仍然显示
	// 「123 ms」「超时」，而不是退回「未测」。
	b.saveSubDelays()
	report(fmt.Sprintf("节点延迟测试完成：%d/%d 个节点有响应", okCount, len(names)))
	return out, nil
}

// testSubNodes 是订阅模式的「先测后用」流程（与电脑版一致，全程直连）：
//
//	① prepareSubNodes 拉订阅 + 解析；
//	② 起一个**不带 tun** 的临时内核，用 mihomo 的 /delay 并发测 TCP 延迟；
//	③ 延迟最好的 10 个（rankTop）进真实下载测速；
//	④ 只留下载速度最好的 5 个（NodeCacheLimit）的完整配置。
//
// **测试完成前不写任何缓存**：缓存里只能是测过的节点。
// 临时内核不带 tun、绑物理网卡直连，不会被系统 DNS/连接洪水压垮。
// 返回的节点可直接交给正式内核使用；调用方负责在返回后重新启动内核。
func (b *warpBackend) testSubNodes(
	ctx context.Context, subURLs, iface string, report func(string),
) ([]map[string]any, []int64, []subout.RankResult, error) {
	// 测速同样要全量清单（缓存里的 5 个是上一轮的结论，不是这次要测的对象）。
	nodes, _, err := b.prepareSubNodes(ctx, subURLs, true, report)
	if err != nil {
		return nil, nil, nil, err
	}

	ports := pickLoopbackPorts(3)
	if len(ports) < 3 {
		return nil, nil, nil, errors.New("分配本地端口失败")
	}
	yamlText, err := subout.BuildConfig(subout.Options{
		TUNFD:     0, // 临时内核不接管系统流量
		MTU:       1280,
		MixedPort: ports[0],
		DNSPort:   ports[1],
		APIPort:   ports[2],
		// 直连模式（BridgeAddr 空）：临时内核绑物理网卡，直接对节点做延迟/下载测试。
		Interface: iface,
		Proxies:   nodes,
		Group:     "订阅出口",
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if err := subout.Start(yamlText); err != nil {
		return nil, nil, nil, fmt.Errorf("临时内核启动失败: %w", err)
	}
	defer subout.Stop()
	if !waitController(ports[2], 5*time.Second) {
		return nil, nil, nil, errors.New("临时内核 REST API 5s 内未就绪")
	}

	report("订阅测速：mihomo 并发 TCP 延迟测试，选有延迟的前 10 个…")
	// 每节点下载预算 6s：10 个最多 60s，加上并发延迟测试约 30s，
	// 首次连接总时长仍在可控范围内（用户接受首次慢一点）。
	ranked, rankNote := subout.RankNodes(ports[2], ports[0], "订阅出口", subNames(nodes), 6*time.Second)
	if len(ranked) == 0 {
		return nil, nil, nil, fmt.Errorf("没有节点通过延迟测试（%s）", rankNote)
	}
	picked, bps := subout.SelectTestedNodes(nodes, ranked, subout.NodeCacheLimit)
	if len(picked) == 0 {
		return nil, nil, nil, errors.New("延迟能通但没有一个节点能下载数据")
	}
	report(fmt.Sprintf("订阅测速：延迟通过 %d 个，下载测速后保留最快的 %d 个", len(ranked), len(picked)))
	return picked, bps, ranked, nil
}

// RefreshSubNodeCache 在**空闲时**直连拉一次订阅，用临时内核真实下载测速，
// 把「测过且能下载」的节点完整配置写进缓存。
//
// 这是「客户端定时自动更新缓存」的执行体：不建系统 tun（TUNFD=0）、不建 WARP
// 上游，临时内核绑物理网卡直连测速，跑完立刻把内核停掉，不影响用户当前连接。
// 只能在**未连接**时调用（刷新期间内核直连测速，开着 VPN 会被自己抓走）。
// BLOCKING：调用方必须放后台线程。
func (b *warpBackend) RefreshSubNodeCache(
	ctx context.Context, subURLs, iface string, report func(string),
) (int, error) {
	if report == nil {
		report = func(string) {}
	}
	subCacheMu.Lock()
	defer subCacheMu.Unlock()

	if subout.Running() {
		return 0, errors.New("订阅模式正在运行，跳过缓存刷新")
	}
	b.mu.Lock()
	busy := b.subPorts != nil
	b.mu.Unlock()
	if busy {
		return 0, errors.New("订阅模式会话未结束，跳过缓存刷新")
	}
	if strings.TrimSpace(iface) == "" {
		return 0, errors.New("拿不到物理网卡名，无法直连测速")
	}

	refreshCtx, cancel := context.WithTimeout(ctx, 200*time.Second)
	defer cancel()
	subCancelMu.Lock()
	if subCacheCancel != nil {
		subCancelMu.Unlock()
		return 0, errors.New("已有缓存刷新在进行")
	}
	subCacheCancel = cancel
	subCancelMu.Unlock()
	defer func() {
		subCancelMu.Lock()
		subCacheCancel = nil
		subCancelMu.Unlock()
	}()

	cacheKey := subout.NodeCacheKey("sub", subURLs)
	report("节点缓存：定时刷新开始（直连拉订阅 + 临时内核测速）…")

	// 与首次连接完全同一套流程：并发 mihomo 延迟测试 → 前 10 个下载测速 →
	// 只保留最快的 5 个。测速完成才写缓存（测试之前不缓存）。
	picked, bps, ranked, terr := b.testSubNodes(refreshCtx, subURLs, iface,
		func(s string) { report("节点缓存：" + s) })
	if terr != nil {
		return 0, terr
	}
	subout.SaveRank("sub", ranked)
	if !subout.SaveNodes(subout.NodeCache{
		Key:      cacheKey,
		Country:  "sub",
		Source:   "auto-refresh",
		SavedAt:  time.Now(),
		TestedAt: time.Now(),
		Nodes:    picked,
		Bps:      bps,
	}) {
		return 0, errors.New("缓存写入失败")
	}
	report(fmt.Sprintf("节点缓存：已更新 %d 个已测节点（下次连接点击即用）", len(picked)))
	return len(picked), nil
}

// subExitMixedPort 返回订阅出口内核当前的 mixed-port（出口信息查询用它）。
// 内核没起来时返回 0；StopSubExit 会把 subPorts 清空，所以不会拿到失效端口。
func (b *warpBackend) subExitMixedPort() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subPorts == nil {
		return 0
	}
	return b.subPorts.mixed
}

// startSubCarrier 起一个「只有 mixed-port」的临时内核，把订阅节点当唯一出口。
//
// 订阅模式下，刷新 VPN Gate 列表 / 握手测速 / 赛风地区列表都必须经订阅节点：
// 用户选的是订阅模式，就不该偷偷建一条 WARP 隧道（电脑版
// subscriptionCarrierConfig 就是「用选中的那个节点当载体」）。
//
// 返回 (SOCKS 地址, 收尾函数, error)。调用方必须 defer stop()。
//
// 注意：整个使用期间持有 subCacheMu —— 进程里只有一个 subout 内核实例，
// 不锁的话用户中途点连接会把临时内核换掉，抓取到一半就断。
func (b *warpBackend) startSubCarrier(ctx context.Context, report func(string)) (string, int, func(), error) {
	b.mu.Lock()
	nodes := append([]map[string]any(nil), b.subPrepared...)
	b.mu.Unlock()
	if len(nodes) == 0 {
		return "", 0, nil, errors.New("订阅模式还没有可用节点：先到「模式 → 订阅管理」点一次「刷新订阅」")
	}
	// **载体必须用「测出来有响应」的节点打头**（2026-11-28 真机根因）。
	//
	// 临时内核的 select 组默认选中 proxies[0]，而 prepared 是订阅原序（或上次
	// rank 序），第一个经常是个死节点。真机日志里这一条把整轮测速全废掉了：
	//
	//	[mihomo] [TCP] dial 订阅出口 127.0.0.1:43684 --> 211.250.149.89:995
	//	    error: 104.21.71.249:443 connect error: i/o timeout   ← 死的是前置！
	//	[probe] 握手测试 1/37：... 失败：OpenVPN 握手失败: read hard reset ...
	//
	// 37 个 VPN Gate 节点看起来「全部握手失败」，实际是 37 条流全部卡在同一个
	// 死前置上。表面现象是「OpenVPN 延迟测试全部失败」，真凶在前置的选择上。
	preferred := b.preferResponsive(nodes)
	if n := subNames(preferred); len(n) > 0 && len(n) == len(nodes) {
		nodes = preferred
		report(fmt.Sprintf("订阅前置：优先用已测出响应的节点（当前第一顺位：%s）", n[0]))
	}
	subCacheMu.Lock()
	ports := pickLoopbackPorts(3)
	if len(ports) < 3 {
		subCacheMu.Unlock()
		return "", 0, nil, errors.New("分配本地端口失败")
	}
	yamlText, err := subout.BuildConfig(subout.Options{
		TUNFD:     0,
		MTU:       1280,
		MixedPort: ports[0],
		DNSPort:   ports[1],
		APIPort:   ports[2],
		Proxies:   nodes,
		Group:     "订阅出口",
	})
	if err != nil {
		subCacheMu.Unlock()
		return "", 0, nil, err
	}
	report(fmt.Sprintf("订阅模式：起临时内核做前置（%d 个节点，不建 WARP）…", len(nodes)))
	if err := subout.Start(yamlText); err != nil {
		subCacheMu.Unlock()
		return "", 0, nil, fmt.Errorf("临时内核启动失败: %w", err)
	}
	if !waitController(ports[2], 5*time.Second) {
		subout.Stop()
		subCacheMu.Unlock()
		return "", 0, nil, errors.New("临时内核 REST API 5s 内未就绪")
	}
	stop := func() {
		subout.Stop()
		subCacheMu.Unlock()
	}

	// **验证这条载体真能出网，不能出网就逐个换节点**。
	//
	// 只「内核起来了」不代表载体可用：mihomo 在本地就会接受 SOCKS 连接，
	// 节点不转发时 SOCKS 握手照样成功。上游一旦是死节点，后面所有测速都会
	// 被误判成「目标节点全挂」（真机 2026-11-28：37 个 OpenVPN 节点 100% 失败）。
	//
	// 只试前 3 个（最多 3 × 8s）：这是连接前的辅助步骤，不能把「点测延迟」
	// 变成几十秒的等待；3 个都不行就直接把真实原因报出去，而不是让调用方
	// 拿着一堆「节点失败」的假象去猜。
	mixedAddr := fmt.Sprintf("127.0.0.1:%d", ports[0])
	names := subNames(nodes)
	verified := false
	var lastErr error
	for i := 0; i < 3 && i < len(names); i++ {
		if ctx.Err() != nil {
			break
		}
		if i > 0 {
			if serr := subout.SwitchGroup(ports[2], "订阅出口", names[i]); serr != nil {
				lastErr = serr
				continue
			}
			report(fmt.Sprintf("订阅前置：当前节点不通，换「%s」再验证（%d/3）…", names[i], i+1))
		}
		if ok, verr := probeSocksEgress(mixedAddr, 8*time.Second); ok {
			verified = true
			b.clearSubNodeFailed(names[i])
			if i > 0 {
				// 记住这次换到的节点，正式连接时也优先它。
				report(fmt.Sprintf("订阅前置：已切到可用节点「%s」", names[i]))
			}
			break
		} else {
			lastErr = verr
			// 前置死了：既让下次连接别再用它打头，也让「测延迟全失败」
			// 这种误导性结论少一点（真凶是前置，不是被测量的节点）。
			b.markSubNodeFailed(names[i])
		}
	}
	if !verified {
		stop()
		msg := "订阅节点当前都出不了网"
		if lastErr != nil {
			msg += "（" + shortErrStr(lastErr) + "）"
		}
		return "", 0, nil, fmt.Errorf("%s，先刷新订阅或换个网络再试", msg)
	}
	return mixedAddr, ports[2], stop, nil
}

// probeSocksEgress 经本地 SOCKS 发一次真实 HTTP，确认这条链路能出网。
//
// 必须走 HTTP 而不是「TCP 连上就算通」：mihomo 的 mixed-port 在本地接受连接，
// 节点不转发时 TCP 也是成功的 —— 那正是「显示连上、网页全打不开」的假阳性。
func probeSocksEgress(socksAddr string, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	proxyURL, err := url.Parse("socks5://" + socksAddr)
	if err != nil {
		return false, err
	}
	cli := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
	}
	// generate_204 只回状态码、没有正文，跨境也只要一个 RTT。
	resp, err := cli.Get("http://www.gstatic.com/generate_204")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode > 0, nil
}

// subFrontSocks 返回订阅模式内核的 mixed-port（作为「前置 SOCKS」用）。
//
// 空 = 订阅内核没在跑（纯 WARP 场景），调用方应回退到 WARP 上游。
func (b *warpBackend) subFrontSocks() string {
	if !subout.Running() {
		return ""
	}
	b.mu.Lock()
	sp := b.subPorts
	kind := b.subEgressKind
	b.mu.Unlock()
	if sp == nil {
		return ""
	}
	if sp.underlay > 0 {
		return fmt.Sprintf("127.0.0.1:%d", sp.underlay)
	}
	if kind != "" || sp.mixed <= 0 {
		return ""
	}
	return fmt.Sprintf("127.0.0.1:%d", sp.mixed)
}

// SubEgressInfo 返回订阅模式下**出口隧道**（赛风 / OpenVPN）实测的出口 IP 与国家。
//
// 空 = 当前不是「订阅模式 + 出口」，调用方应回退到「经前置节点查询」。
func (b *warpBackend) SubEgressInfo() (ip, country string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subEgressIP, b.subEgressCountry
}

// setSubEgressInfo 记录/清空订阅模式的出口信息（StartSubMode 用）。
func (b *warpBackend) setSubEgressInfo(ip, country string) {
	b.mu.Lock()
	b.subEgressIP, b.subEgressCountry = ip, country
	b.mu.Unlock()
}

// SubEgressKind 返回订阅模式当前叠加的出口类型（""/"psiphon"/"openvpn"）。
//
// 调用方（Engine.dataCounters）用它决定流量该从哪儿读：出口叠加时 mihomo 的
// /connections 只是前置隧道那一段的计数，不能当手机上下行。
func (b *warpBackend) SubEgressKind() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subEgressKind
}

// psiphonSocksAddr 返回当前 Psiphon 出口的本地 SOCKS5 地址（非赛风或未就绪则空串）。
func (b *warpBackend) psiphonSocksAddr() string {
	b.mu.Lock()
	fn := b.psiphonSocksFn
	sess := b.session
	b.mu.Unlock()
	if fn != nil {
		return fn()
	}
	if sess == nil {
		return ""
	}
	return sess.PsiphonSocks()
}

// NativeEgressActive 报告当前订阅会话的 OpenVPN 出口是否是 mihomo 原生出站
// （0.2.92 起）。
//
// 用途只有一个：决定流量读数从哪来。原生出口住在内核里，/connections 记的
// 就是用户真实的上下行；老路径（自研包泵）住在内核之外，/connections 记的是
// 「出口 → 前置」那段，读它会得出错误结论。两条路径的数据面所有权不同，
// 不能共用同一个判据。
func (b *warpBackend) NativeEgressActive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	// 判据是「内核正在跑我们这份出口配置」，而不是「节点 ID 非空」。
	//
	// 0.2.98 真机（xhwarp-log-20261202-123307）里这条判据返回了 false，
	// 后果是一连串：
	//   · dataCounters 回落到 Session.Counters()，而 netstack 模式**没有**
	//     tun 设备计数器（wgTunnel.byteCounter 为 nil）→ 恒 0；
	//   · egressIdleVerdictUsable 于是认为「零流量可以判死」；
	//   · 36 秒后 [engine] 判定出口数据面已死 → 看门狗断开重连 → 用户看到
	//     「反复断开重连」，而 mihomo 那边隧道一直是好的（日志里同时在
	//     handshake complete、在解析域名）。
	//
	// subPorts 是「内核已经起来了」的直接证据（启动内核的地方写、StopSubExit 清），
	// 比 subExitNodeID 可靠：后者只在 markNativeEgressReady 里写一次，任何一条
	// 漏调的路径都会让它静默为空。两个条件取或，保留旧语义。
	return b.subEgressKind == "openvpn" && (b.subPorts != nil || b.subExitNodeID != "")
}

func (b *warpBackend) setSubEgressKind(kind string) {
	b.mu.Lock()
	b.subEgressKind = kind
	b.mu.Unlock()
}

// highestBpsNode 在 nodes 里挑出「测速缓存中带宽最大」的那个。
//
// 只认**当前这批节点**：缓存按订阅 key 存，换订阅后会残留上一份的名字，
// 那些名字在本轮节点里不存在，不能参与比较。
// 返回空名表示「没有可用的速度数据」——调用方应去实测，而不是瞎选一个。
func highestBpsNode(nodes []map[string]any, ranked []subout.RankResult) (string, int64) {
	if len(nodes) == 0 || len(ranked) == 0 {
		return "", 0
	}
	// Bps<=0 的直接不要：那是「延迟通、下载下不动」的节点，做前置必然带不动出口。
	byName := make(map[string]int64, len(ranked))
	for _, r := range ranked {
		if r.Bps > 0 {
			byName[r.Name] = r.Bps
		}
	}
	if len(byName) == 0 {
		return "", 0
	}
	var best string
	var bestBps int64
	for _, n := range nodes {
		name, _ := n["name"].(string)
		if bps, ok := byName[name]; ok && bps > bestBps {
			best, bestBps = name, bps
		}
	}
	return best, bestBps
}

// reselectFrontByBandwidth 是出口模式的**前置节点选择**入口。
//
// 2026-11-29 用户明确要求「禁止在 OpenVPN 出口连接时自动切换节点」，所以这个
// 函数**不再自己动手切换**，只做两件事：
//
//  1. 把「这次用的是哪个前置」写进日志（用户要能看出来，而不是靠猜）；
//  2. 提示一条事实：出口的带宽上限就是这个前置节点的单流速度。
//
// 为什么必须去掉自动切换（真机证据）：
//
//	[subout] 出口信息：122.21.44.249 (JP)（出口隧道实测，不是前置节点）
//	[engine] 出口数据面已失效：上行写进节点失败（EOF）
//	[engine] 会话仍是「已连接」但 tun 上的包没有出口通道 —— 请求换出口重连
//	[vpn] 出口长时间无数据，自动重连（第 1 次）
//
// 而用户手工重连**同一个**出口节点立刻就能通 —— 说明前置节点和出口节点都是好的，
// 断的是那条「出口 → 本地 SOCKS → 订阅节点」的载体长连接。既然节点本身没问题，
// 就没理由在会话期间去动 select 组：切组 + CloseAllConnections 掐的正是这条载体，
// 用户看到的就是「反复跳节点、不到一分钟就断」。
//
// 前置带宽该由用户在节点列表里显式选择（列表本身就带测速结果与延迟），
// 引擎不替用户换。
func (b *warpBackend) reselectFrontByBandwidth(apiPort, mixedPort int, nodes []map[string]any, egress string, report func(string)) bool {
	names := subNames(nodes)
	if len(names) == 0 {
		return false
	}
	current := names[0]
	// 只报告、不切换。**无论走哪条分支都必须留一行日志**（2026-11-28 教训：
	// 这里以前四种原因全都静默返回，日志里连一行都没有，排查只能靠猜）。
	if best, bestBps := highestBpsNode(nodes, subout.LoadRank("sub")); best != "" && best != current {
		report(fmt.Sprintf("出口前置：用「%s」（历史测速最快的「%s」≈%d KB/s 不自动切换，用户未选它）",
			current, best, bestBps/1024))
	} else {
		report(fmt.Sprintf("出口前置：用「%s」（候选 %d 个，不自动切换前置节点）", current, len(names)))
	}
	// ② 后台多流复核：**出口模式下永久关闭**（2026-11-29 用户要求 + 真机证据）。
	//
	// 曾经在这里 `go probeFrontInBackground(...)`：连上之后在后台测 6 个候选 ×
	// 8 条流，测出更快的就 SwitchGroup 换前置。两个后果都是真实的：
	//
	//   · 抢带宽：那 48 条流和用户的实际流量走的是**同一条**前置隧道；
	//   · 换前置 = 换掉载体：出口（赛风 / OpenVPN）的载体是一条经 mihomo 建立的
	//     长连接，它挂在切换前那个节点上。新建连接走新节点，旧连接还挂在旧的上面，
	//     而出口的载体正是旧的那条 —— 表现就是「连上几分钟后突然全断」。
	//
	// 用户的原话是「禁止这种设计……它在反复地跳节点，不停的跳，用了不到 1 分钟
	// 就断开了」。所以这里不再有「先连、后台测、测完再切」这条路：
	// **会话期间绝不动 select 组。**
	//
	// 纯节点模式（egress == ""）的 rankSubExit / keepSubExitFresh 仍会跑，
	// 那是纯节点模式下用户要的「自动选最快」，与出口载体无关。
	_ = apiPort
	_ = mixedPort
	_ = egress
	return current != names[0]
}

// probeFrontInBackground 在连接建立之后把前置换成带宽最大的那个。
//
// 为什么必须放到后台：见 reselectFrontByBandwidth 里 ② 的说明。连接速度是
// 用户第一优先的体验（FlClash 点启动一秒就连上），而带宽探测天然要几秒到几十秒，
// 只有「先连上、再优化」能同时满足两者。
//
// 安全性：
//   - 探测前后都核对端口没变（换了会话 / 断开重连会让 subPorts 变或变 nil）；
//   - 只在确实测出更快的节点时切换，否则保持原样。
//
// current 是「探测开始前实际选中的节点名」。不能用 names[0] 代替：调用方可能
// 已经按历史缓存切过一次（见 reselectFrontByBandwidth ①），那时组里选中的是
// best 而不是延迟排第一的那个 —— 拿 names[0] 比会误判成「要换」，白切一次。
func (b *warpBackend) probeFrontInBackground(apiPort, mixedPort int, nodes []map[string]any, current string, report func(string)) {
	names := subNames(nodes)
	if len(names) < 2 {
		return
	}
	// 探测本身要几十秒，期间用户可能已经断开：拿一份当时的端口快照，事后核对。
	stillCurrent := func() bool {
		b.mu.Lock()
		ports := b.subPorts
		b.mu.Unlock()
		return ports != nil && ports.api == apiPort && ports.mixed == mixedPort
	}
	if !stillCurrent() {
		return
	}
	// 测 6 个：延迟排序的前 4 个不一定包含带宽最大的那个，而这一步本来就是
	// 「宁可多花几秒也要挑对」——它跑在后台，不挡用户上网。
	chosen := subout.PickByBandwidth(apiPort, mixedPort, "订阅出口", names, 6)
	if len(chosen) == 0 {
		report("出口前置：后台带宽实测没测出结果，沿用当前节点")
		return
	}
	top := chosen[0]
	if top.Name == current {
		report(fmt.Sprintf("出口前置：后台多流实测「%s」最快（≈%d KB/s），不用换", top.Name, top.Bps/1024))
		return
	}
	// 测完可能已经不是同一个会话了：这时切组只会把新会话的前置换掉。
	if !stillCurrent() {
		report(fmt.Sprintf("出口前置：后台测出「%s」≈%d KB/s，但会话已变，放弃切换",
			top.Name, top.Bps/1024))
		return
	}
	if err := subout.SwitchGroup(apiPort, "订阅出口", top.Name); err != nil {
		report(fmt.Sprintf("出口前置：后台实测最快是「%s」（≈%d KB/s）但切换失败：%v",
			top.Name, top.Bps/1024, err))
		return
	}
	// **这里绝对不能调 CloseAllConnections**（0.2.86 真机根因）。
	//
	// 0.2.84 为了让「换节点后旧连接还挂在死节点上」尽快生效，在这里加了一次
	// `DELETE /connections`。但这条路径跑在**会话已经连上之后**，而此时出口
	// （赛风 / OpenVPN）的载体就是一条经 mihomo 建的长连接：
	//
	//	[psiphon] Psiphon 数据面通道已建立（tun@psiphon.ca），系统 tun 开始转发
	//	[psiphon] 出口 178.128.53.5 (SG)，前置：订阅节点
	//	…（几秒后）
	//	[psiphon] Warning: operate tunnel error: underlying conn is closed
	//	[psiphon] Warning: tunnel failed: xLqJVS7T
	//	[psiphon] Tunnels {"count":0}
	//
	// `underlying conn is closed` 就是被我们自己清掉的。用户看到的是「连上、
	// 头几十兆有速度，然后过一会全断、几分钟一次」，而切到 WARP 前置同样节点
	// 却没事 —— 因为 WARP 前置不经过 mihomo，清连接碰不到它。
	//
	// 后台优化本来就不需要打断现有连接：select 组切换只影响**新建**连接，
	// 已建立的连接继续走旧节点直到自然结束，下一次重连自然用上新节点。
	report(fmt.Sprintf("出口前置：后台实测后换成「%s」（单流 ≈%d KB/s），原来是「%s」",
		top.Name, top.Bps/1024, names[0]))
}

// rotateSubFront 把 mihomo 的 select 组切到**下一个还没试过**的订阅节点。
//
// 订阅模式 + 赛风/OpenVPN 的失败经常是前置节点死了，而不是出口节点死了：
// 真机日志里 OpenVPN 节点 112.144.29.173 经「优选域名-01」握手超时，重试
// 还是同一个前置，再超时 —— 两次都白费，用户看到的就是「连不上」。
// 换一个前置再试，成功率完全不一样。
func (b *warpBackend) rotateSubFront(apiPort int, nodes []map[string]any, tried map[string]bool) (string, bool) {
	return b.rotateSubFrontGroup(apiPort, "订阅出口", nodes, tried)
}

func (b *warpBackend) rotateSubFrontGroup(apiPort int, group string, nodes []map[string]any, tried map[string]bool) (string, bool) {
	if apiPort <= 0 {
		return "", false
	}
	if group == "" {
		group = "订阅出口"
	}
	for _, name := range subNames(nodes) {
		if name == "" || tried[name] {
			continue
		}
		if err := subout.SwitchGroup(apiPort, group, name); err != nil {
			continue
		}
		// 换前置同样要清理旧连接：出口（赛风/OpenVPN）的隧道是新建的，
		// 但它下面那条 mihomo → 订阅节点 的连接还挂在死前置上，不清理会
		// 表现为「前置换了、出口还是不通」。
		_ = subout.CloseAllConnections(apiPort)
		tried[name] = true
		return name, true
	}
	return "", false
}

// preselectFrontBeforeEgress 在冷启动且未手动指定前置节点时，仅在出口启动前对前 3 个候选
// 经专用 socks-port 测一遍真实带宽并选中最快节点，随后写入缓存；会话期间绝不再切换。
func (b *warpBackend) preselectFrontBeforeEgress(
	ctx context.Context, apiPort, underlaySocksPort int, cacheKey, fallback string,
	nodes []map[string]any, report func(string),
) string {
	names := subNames(nodes)
	if len(names) <= 1 || apiPort <= 0 || underlaySocksPort <= 0 {
		return fallback
	}
	report("订阅前置：冷启动且无测速缓存，先预测前 3 个候选带宽…")
	ranked := subout.PickByBandwidthSocks(ctx, apiPort, underlaySocksPort, subout.BaseGroupName, names, 3)
	_ = subout.CloseAllConnections(apiPort)
	if len(ranked) == 0 || ranked[0].Bps <= 0 {
		if fallback != "" {
			_ = subout.SwitchGroup(apiPort, subout.BaseGroupName, fallback)
		}
		report("订阅前置：候选测速无结果，保持默认顺位「" + fallback + "」")
		return fallback
	}
	top := ranked[0]
	if err := subout.SwitchGroup(apiPort, subout.BaseGroupName, top.Name); err != nil {
		return fallback
	}
	_ = subout.CloseAllConnections(apiPort)
	_ = subout.SaveRank("sub", ranked)
	_ = saveSubNodeCache("sub", cacheKey, nodes, ranked)
	report(fmt.Sprintf("订阅前置：预选最快「%s」≈%d KB/s（连接期间不再切换）", top.Name, top.Bps/1024))
	return top.Name
}

// StopSubExit 关掉订阅出口（内核 + 上游 + 定时重测）。
func (b *warpBackend) StopSubExit() {
	b.mu.Lock()
	var subSess *warp.Session
	if b.subPorts != nil && b.session != nil {
		subSess = b.session
		b.session = nil
	}
	u := b.subExit
	b.subExit = nil
	b.subPorts = nil
	b.mu.Unlock()
	// 出口信息属于这一轮会话，断开就作废（否则下次纯节点模式会显示上一轮的
	// OpenVPN 出口，看起来像「节点没换」）。
	b.setSubEgressInfo("", "")
	b.setSubEgressKind("")
	// 正在跑的缓存刷新必须立刻停：它持有 subCacheMu，而连接启动内核前要等这把锁。
	subCancelMu.Lock()
	c := subCacheCancel
	subCacheCancel = nil
	subCancelMu.Unlock()
	if c != nil {
		c()
	}
	subout.Stop()
	// 定时重测的循环：关掉它，避免换出口后还在往旧端口上切节点。
	subRankMu.Lock()
	if subRankStop != nil {
		close(subRankStop)
		subRankStop = nil
	}
	subRankMu.Unlock()
	if subSess != nil {
		subSess.Close()
	}
	if u != nil {
		u.Close()
	}
}

// Connect 建隧道。失败时**必须**把系统 VPN 一起收掉 —— 见下面 defer 里的说明。
func (b *warpBackend) Connect(ctx context.Context, req Request, report func(string)) (result Result, err error) {
	// 连接失败时收掉还挂在系统 VPN 上的 tun fd。
	//
	// VpnService 的接口是「只要还有 fd 打开就一直挂着」。建立成功时 fd 会交给
	// 隧道设备或 Psiphon 的 packet tunnel（由它们在自己的 Close 里关），但失败时
	// 可能谁都还没接管 —— 例如带 Psiphon 时上游在 netstack 里就失败了。这时没人
	// 关 fd，表现就是**界面显示未连接、系统 VPN 却一直开着**，手机所有流量都流进
	// 一个没人读的 tun；用户实测只有退出 App 才恢复（进程消失，fd 被系统回收）。
	defer func() {
		if err == nil {
			b.mu.Lock()
			b.accountFailStreak = 0
			b.mu.Unlock()
			return
		}
		if fd, released := b.releaseLeftoverTunFD(); released {
			report(fmt.Sprintf("已关闭系统 tun（fd %d）：没人接管的 fd 会让系统 VPN 一直挂着", fd))
		}
		// 账号失效的兜底：Cloudflare 注销设备后，用旧凭据握手会一直失败，
		// 表象和「网络不通」完全一样。连续两次整体失败就把本地账号缓存删掉，
		// 下次连接自动重新注册一台设备 —— 用户不需要知道有「账号」这回事。
		//
		// 「Android 侧建 tun 失败」不计入：隧道已经通了，账号是好的，删了只会
		// 多一次注册（真机日志 12:10：固定节点全卡在 tun 上，账号却被重置）。
		// 只有「基础 WARP 隧道」自己的失败才可能与账号有关：节点出口（OpenVPN /
		// Psiphon）连不上是节点或网络的事，算到账号头上就会「每次启动都在重新注册」
		// 一台新设备（真机日志：4 次固定节点失败之后账号被删掉）。
		// 反例（2026-11-11 20:02 真机日志，都真实发生过）：
		//   · wwarp：外层已上线（`外层已就绪`），只是**内层** 20 个端点没握上
		//     —— 账号是好的，删掉只会让下次又要重新注册；
		//   · 用户点「断开」触发的 context.Canceled —— 更不该算账号失败。
		accountRelated := err != nil &&
			!errors.Is(err, errTunEstablish) &&
			!errors.Is(err, context.Canceled) &&
			!strings.Contains(err.Error(), "OpenVPN 节点") &&
			!strings.Contains(err.Error(), "Psiphon") &&
			!strings.Contains(err.Error(), "可用端点")
		b.mu.Lock()
		if accountRelated {
			b.accountFailStreak++
		}
		streak := b.accountFailStreak
		b.mu.Unlock()
		if streak >= 2 {
			// 重置必须连内存副本一起清：LoadOrRegisterAccount 的优先级是
			// 「外部喂入的 JSON → 缓存文件 → 现注册」，只删文件的话下次连接
			// 仍会把 b.accountJSON 里那份（可能已被注销的）账号原样喂回去，
			// 删了等于没删，进程不死就永远连不上（2026-12-10 审查发现）。
			// 同理不能把重置系在 os.Remove 成功上：文件已不存在时旧写法
			// 连 streak 都不清，会反复卡在这一支。
			if p := b.accountPath(); p != "" {
				_ = os.Remove(p)
			}
			b.mu.Lock()
			b.accountFailStreak = 0
			b.accountJSON = ""
			b.mu.Unlock()
			report("连续 2 次连接失败，已重置本地 WARP 账号；下次连接会自动重新注册")
		}
	}()

	if req.Proto == "" {
		req.Proto = "awg"
	}
	mtu := req.MTU
	if mtu <= 0 {
		mtu = 1280
	}

	b.mu.Lock()
	accountJSON := b.accountJSON
	b.mu.Unlock()

	// 1) 账号：本地缓存 → 外部喂入 → 现注册。注册要联网，在部分网络里会失败，
	//    所以错误里必须写清「怎么办」。
	report("准备 WARP 账号…")
	raw, err := warp.LoadOrRegisterAccount(ctx, b.accountPath(), accountJSON, report)
	if err != nil {
		return Result{}, err
	}
	b.mu.Lock()
	b.accountJSON = raw
	b.mu.Unlock()
	report("账号就绪")

	// 2) 隧道参数。TunFD 决定数据面：有 fd 就是系统 VPN（系统负责路由，
	//    我们只加解密），没有就是 netstack（进程内隧道，系统看不到）。
	b.mu.Lock()
	tunFD := b.tunFD
	handshake := b.handshake
	socksListen := b.socksListen
	rules := b.rules
	b.mu.Unlock()
	if handshake <= 0 {
		handshake = defaultHandshakeTimeout
	}
	b.mu.Lock()
	openvpnOn := len(b.openvpnIDs) > 0
	openvpnWanted := b.openvpnWanted
	b.mu.Unlock()
	// 选了 OpenVPN 出口但一个可用节点都没有时**必须失败**，不能悄悄退回普通隧道：
	// 那样界面会显示「已连接」，出口却是 WARP 的 104.28.x，用户以为自己在走节点。
	// 真机就是这么踩到的 —— 进程重启后配置丢了，列表还在，于是连上去的是 WARP。
	if openvpnWanted && !openvpnOn {
		return Result{}, fmt.Errorf("OpenVPN 出口已开启，但没有可用的节点配置（到设置 → OpenVPN 出口 → 刷新节点列表）")
	}
	if req.Psiphon && openvpnOn {
		return Result{}, fmt.Errorf("Psiphon 与 OpenVPN 都是最终出口，只能选一个")
	}

	// Psiphon 出口时系统 tun fd 归 tunnel-core 的 packet tunnel：基础隧道必须退成
	// 进程内 netstack，只当 Psiphon 的上游载体（见 warp/psiphon.go）。
	//
	// OpenVPN 出口同理，但**原因不同**（0.2.93 起）：tun 不再归我们的包泵，
	// 而是归 mihomo 的 tun 入站（原生 openvpn 出站要它）。基础协议退成 netstack，
	// 只当 WARP 前置；它的本地 SOCKS（warp-bridge）就是出口 dialer-proxy 的落点。
	// 所以这里仍然要置 0 —— 否则基础协议会去接管系统 tun，和 mihomo 抢同一个 fd。
	backendTunFD := tunFD
	if req.Psiphon || openvpnOn {
		backendTunFD = 0
	}
	warp.Apply(warp.Config{
		IPv6:            req.IPv6,
		TunFD:           backendTunFD,
		MTU:             mtu,
		MasqueCredsPath: filepath.Join(b.workDir, "masque.json"),
		// MASQUEX2 的外层还要第三套设备（masque 家族的第二台）。和 outer.json
		// 分开存：那一份是 WARP( curve25519 ) 设备，不能拿去登 MASQUE。
		MasqueOuterCredsPath: filepath.Join(b.workDir, "masque-outer.json"),
		OuterCredsPath:       filepath.Join(b.workDir, "outer.json"),
	})
	if req.Psiphon {
		return b.connectPsiphon(ctx, req, report, handshake, tunFD)
	}
	if openvpnOn {
		return b.connectOpenVPN(ctx, req, report, handshake, tunFD)
	}
	if tunFD > 0 {
		report(fmt.Sprintf("数据面 = 系统 VPN（tun fd %d, MTU %d）", tunFD, mtu))
	} else {
		report("数据面 = 进程内 netstack（系统 VPN 未启用）")
	}

	// 3) 拨号 + 验证。fd 模式下这一步的出口验证是走**真实系统网络**做的，
	//    所以它同时证明了「系统 VPN 真的在路由」，而不只是握手成功。
	sess, err := warp.Dial(ctx, warp.Options{
		Proto:    req.Proto,
		Endpoint: req.Endpoint,
		Prefer:   b.preferEndpoint(req.Proto),
		// **0.2.109：普通 WARP 连接也必须写验证缓存。**
		//
		// 真机 2026-12-03 21:30 的日志把这条链断在哪写得清清楚楚：
		//
		//	21:xx [tunnel] 8.6.112.47:2408 握手成功，验证出口… → 已连接   ← 本条路径
		//	21:xx [vpngate] 候选端点 28 个 × 端口 [2408 500 1701 4500]，预算 30s
		//	21:xx [vpngate] 8.6.112.229:2408 数据面不通（…），换下一个
		//	21:xx [vpngate] 8.6.112.90:2408  数据面不通（…），换下一个
		//	21:xx [vpngate] awg 上游失败：在 30s 内没有找到可用端点
		//
		// 刷新节点时 `loadVerified("awg", 8)` 是空的（日志里连「端点复用缓存」
		// 那一行都没有），于是 28 个候选按原始顺序从 229、90 这种没试过的端点
		// 开始，6s 一个、30s 只够试 4 个 —— 而刚刚验证可用的 47/98/172 完全
		// 没进候选。
		//
		// 原因就是这个 Dial 调用：全项目只有 OpenVPN / Psiphon / vpngate 三条
		// 路径传了 OnVerified，**用户最常用的普通 WARP 连接一条都没记**。
		PreferList: b.loadVerified(req.Proto, 8),
		OnVerified: func(endpoint string, bps int64) {
			b.rememberVerified(req.Proto, endpoint, bps)
		},
		// **0.2.110：fd 模式的上游择优。**
		//
		// 真机 2026-12-03 同一晚的两个数字：21:30 端点 8.35.211.62 实测
		// ≈15646 KB/s（125 Mbps），23:10 端点 8.6.112.80 实测 ≈610 KB/s
		// （5 Mbps），而 23:10 的诊断行「系统隧道 4 流 ≈568 KB/s」说明用户
		// 真实路径就是 5 Mbps —— 25 倍差距，全看这次抽到哪个端点。
		//
		// 原因：fd 模式（系统 VPN）的 TCP 由内核终止，进程内没有 netstack，
		// 下面那段速度地板整段跳过（session.go 要求 tn.stack() != nil），
		// 于是取「第一个握手成功」的。KnownBps 让上一轮量到的速度能复用，
		// SpeedTries=2 让本次能真比两个端点。
		KnownBps: b.loadVerifiedBps(req.Proto, 8),
		IPv6:   req.IPv6,
		Sample: 2, // 14 个 /24 × 2 = 28 个候选
		// 单次尝试短一点，才能在被墙的端口上快速换下一个；具体值来自设置。
		HandshakeTimeout: handshake,
		VerifyTimeout:    8 * time.Second,
		// 上游速度地板（见 warp.Options.MinSpeedBps）：只测第一个端点，
		// 太慢就换下一个，避免每次连接都挑到 0.7 MB/s 的端点。
		//
		// 0.2.106：1.2 MB/s → 400 KB/s。真机日志证明 1.2 MB/s 在地铁/移动网络上
		// 把「能用」的端点也判掉了，换一轮就要几十秒，用户看到的是「连接很久」。
		MinSpeedBps: 400_000,
		// 0.2.110：1 → 3。fd 模式要靠预扫描真比几个端点才有意义（只比一个
		// 等于还是抽奖）；进程内 stack 模式本来就会边试边比，多 2 次也无妨。
		// 每个候选 ~3s（握手 ≤2s + 4 流测速 2–3s），命中 ≥2 MB/s 或比上一个
		// 赢家快 3 倍就提前停，所以正常只多花 3–6s。
		SpeedTries: 3,
		// 到点就报失败，不能让界面一直转。
		Budget: 60 * time.Second,
		// 只有 netstack 模式（「仅代理」）才会真的开这个监听；fd 模式下 Dial 会
		// 自己跳过（整个系统已经在隧道里，多开一个端口没人用）。
		SocksListen: socksListen,
		// 规则只在本地 SOCKS 上执行；VPN 模式的规则（IP 级路由表）还没做。
		Rules:  rules,
		Report: report,
	})
	if err != nil {
		// 连不上时把这个「上次成功端点」从优选缓存里删掉：它多半已经死了，
		// 留着只会让下一次连接又从它开始（用户看到的就是「一直卡在同一个断点」）。
		//
		// **但用户自己取消不算「它死了」**（0.2.109）：真机 21:30 日志里
		// `WarpService: 用户取消连接` 紧跟着 `[tunnel] 用户取消，停止扫描`，
		// 紧接着这里就会把刚刚验证可用的 8.6.112.47 删掉 —— 于是切换协议、
		// 点两下开关，优选缓存就被自己清空了，刷新节点只能从冷门端点开始扫。
		if ctx.Err() == nil {
			b.forgetEndpoint(req.Proto)
		}
		return Result{}, err
	}
	// 记住这个能用的端点，下次连接直接先试它。
	b.rememberEndpoint(req.Proto, sess.Endpoint)

	// 隧道 UDP socket 的实际缓冲只打一次（诊断「下行满速、上行几兆」用）。
	// snd 很小说明 SetWriteBuffer 一档都没设上 —— 那是上行被压死的常见原因
	// （100 Mbps × 250ms RTT 要在途 3 MB），和加密/netstack 慢要分开看。
	if note := warp.BindDiagNote(); note != "" {
		report(note)
	}

	b.mu.Lock()
	b.session = sess
	b.mu.Unlock()

	return Result{
		ExitIP:   sess.ExitIP,
		Country:  sess.Country,
		Endpoint: sess.Endpoint,
	}, nil
}

// releaseLeftoverTunFD 关掉一个**还没有被隧道设备/Psiphon 接管**的 tun fd，
// 返回 (fd, 是否真的关了)。接线见 warp.ReleaseTunFD 与 warp/tunfd_owner.go。
//
// 关成功后把记录清成 0：这个 fd 号随时可能被系统复用给别的 socket，留着它
// 就等于留了一次「重复关闭无关 fd」的机会。
func (b *warpBackend) releaseLeftoverTunFD() (int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fd := b.tunFD
	if !warp.ReleaseTunFD(fd) {
		return fd, false
	}
	b.tunFD = 0
	return fd, true
}

func (b *warpBackend) Close() error {
	warp.SetOpenVPNLocalAddr("")
	b.mu.Lock()
	sess := b.session
	b.session = nil
	isSubExit := (b.subEgressKind == "openvpn" || b.subEgressKind == "psiphon") && b.subPorts != nil
	if isSubExit {
		b.subPorts = nil
		b.subEgressKind = ""
	}
	b.mu.Unlock()
	if isSubExit {
		subout.Stop()
	}
	if sess == nil {
		// 没有会话 = 上一次连接是失败的：失败路径已经尽力关过 fd，这里是第二道
		// 保险（例如用户在「连接失败」状态下直接点断开）。已经被设备接管时
		// ReleaseTunFD 是空操作，不会误关别人的 fd。
		_, _ = b.releaseLeftoverTunFD()
		return nil
	}
	sess.Close()
	return nil
}

// SocksAddr 报告本地 SOCKS 监听地址（没有会话时为空）。
func (b *warpBackend) SocksAddr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session == nil {
		return ""
	}
	return b.session.SocksAddr()
}

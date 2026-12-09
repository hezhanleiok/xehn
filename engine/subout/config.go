package subout

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Options 是一次「订阅出口」启动所需的全部参数。
type Options struct {
	// TUNFD 是 VpnService 建好的 tun fd，交给 mihomo 的 tun（file-descriptor 模式）。
	//
	// 关键前提：**引擎必须用 `-tags cmfa` 编译**。mihomo 的
	// `listener/sing_tun/server_android.go` 构建条件是 `android && !cmfa`，它会在建
	// tun 时读 /data/system/packages.xml 生成 UID 分应用规则 —— 非 root 必然
	// `permission denied`，而且返回 error 导致 tun 根本起不来（真机日志：
	// `Start TUN listening error: build android rules: ... permission denied`）。
	// 带 cmfa 后走空实现，tun 正常启动（CMFA 官方同款做法）。
	TUNFD int
	// MixedPort 是 mihomo 的 SOCKS/HTTP 入站（保留：本地代理/调试可用）。
	MixedPort int
	// DNSPort 是 mihomo 的 DNS 监听端口。
	DNSPort int
	// APIPort 是 external-controller（只绑回环）。测速要逐个节点试，
	// 只能靠这个 API 切 select 组；没有它就只能按订阅原序连。
	APIPort int
	// Interface 是物理网卡名（wlan0 / rmnet_data0 …）。
	//
	// 必须绑它：mihomo 的出口 socket、DNS 查询都要绕开 VPN 路由，否则会
	// 「自己抓自己」—— 表现是连上就卡死、DNS 解析超时。
	Interface string
	// MTU 与 tun 一致（WARP 1280 / 订阅出口同样 1280）。
	MTU int
	// BridgeAddr 是本引擎提供的本地 SOCKS5（127.0.0.1:port），出站经 WARP。
	// 订阅节点全部以它为 dialer-proxy。
	//
	// **留空 = 直连模式（订阅模式，与电脑版一致）**：不渲染 SOCKS 桥、节点直接
	// 从物理网卡拨出，此时必须给 Interface 绑定物理网卡，否则内核的所有出站
	// 会被自己的 tun 抓走（自己抓自己，连上就卡死）。
	BridgeAddr string
	// WARPBase 非空时，前置渲染成**内核自己的 wireguard 出站**，不再用
	// BridgeAddr 那条 SOCKS 桥（见 WARPBase 的说明）。两者互斥。
	WARPBase *WARPBase
	// BridgeUDP 声明这条桥支持 SOCKS5 UDP ASSOCIATE（0.2.98）。
	//
	// 只有「本引擎自己的 netstack 桥」能给 true；订阅模式那条桥连的是
	// mihomo 自己的 mixed-port，保持 false。
	BridgeUDP bool
	// Proxies 是 Clash 格式的节点定义（来自订阅，字段原样透传）。
	Proxies []map[string]any
	// Egress 是叠加在订阅节点之上的**最终出口**，与电脑版的
	// `openvpn outbound + dialer-proxy` 完全同构：
	//
	//	应用 → tun → mihomo → 出口 outbound（原生 openvpn）
	//	                        └─ dialer-proxy: 订阅节点组 → 节点
	//
	// 与老路径的区别（老路径还在，见 warp/openvpn.go 的自研包泵）：
	//
	//	老：系统 tun ← 我们自己的包泵 ← ovpn.Client ← 本地 SOCKS ← mihomo ← 节点
	//	新：系统 tun ← mihomo(tun 入站) → openvpn outbound ← dialer-proxy 组 ← 节点
	//
	// 新路径的关键收益不是「不断」（保活我们并不比原生弱），而是**断开后的
	// 恢复代价**：原生 outbound 在物理读写失败时只清掉 client/tunDevice
	// （openvpn.go startPacketLoops 的 stop()），下一次 DialContext 会重新
	// run() 握手 —— 系统 tun 和 VPN 全程不动。老路径读侧一死，整个会话就判
	// 失败，看门狗要走「关 tun + 整条重连」，真机实测 30–70 秒。
	Egress *EgressSpec
	// Group 是策略组名（默认 "订阅出口"）。
	Group string
	// Select 指定默认选中的节点名；空 = 组的第一个。
	Select string
	// RulePolicy / RuleText / CNCIDRs / CNDomains 让订阅模式也真正执行分流规则。
	RulePolicy string
	RuleText   string
	CNCIDRs    []string
	CNDomains  []string
	// UnderlaySocksPort > 0 时额外开一个只走订阅前置组的 socks-port（给赛风子进程用），
	// 并通过 IN-PORT 规则把它的流量直接钉进订阅节点组，彻底与出口组/分流规则隔离。
	UnderlaySocksPort int
}

// bridgeName 是本地 SOCKS5 桥在配置里的名字。
const bridgeName = "warp-bridge"

// warpBaseName 是「WARP 前置渲染成内核出站」时那条出站的名字。
//
// 与 bridgeName 二选一：有 WARPBase 就用内核出站，没有才用 SOCKS 桥。
const warpBaseName = "warp-base"

// WARPBase 把 WARP 前置渲染成 mihomo 的原生 wireguard 出站（0.2.104）。
//
// 这是电脑版的结构：一个进程里两条出站，`openvpn` 的 `dialer-proxy` 直接指向
// 这条 `wireguard`，中间没有本地 SOCKS 跳。
//
// 手机端以前是 `openvpn` 出站 → 本地 SOCKS5 → 本引擎 netstack，多一跳。
// 真机（xhwarp-log-20261202-195723）同一节点：本引擎自己的客户端 22.5 MB/s，
// 经桥的出口 329 KB/s —— 68 倍。桥本身能跑 10 MB/s（PC 实测），所以差的不
// 是桥的转发能力，而是「openvpn 的 TCP 传输套在桥的 TCP 上」这件事；
// 把 WARP 搬进内核之后，这一层 TCP 就不存在了。
type WARPBase struct {
	PrivateKey    string
	PeerPublicKey string
	Address4      string
	Address6      string
	// Endpoint 是选好的 WARP 端点，形如 "8.6.112.105:2408"。
	Endpoint string
	MTU      int
	// AmneziaWG 参数；Jc 为 0 时按普通 wireguard 渲染。
	Jc, Jmin, Jmax int
	I1             string
}

// renderWARPBase 把 WARPBase 渲染成 mihomo 的 wireguard 出站。
//
// 字段名与电脑版 wgconf.go 的 mihomoPeer 一一对应（那边已经在用同一份内核
// 跑通了）：ip/ipv6、private-key、peers[].public-key / allowed-ips /
// persistent-keepalive，awg 走 amnezia-wg-option。
func renderWARPBase(b *WARPBase) (map[string]any, error) {
	host, portStr, err := net.SplitHostPort(b.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("WARP 端点 %q: %w", b.Endpoint, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("WARP 端点 %q: %w", b.Endpoint, err)
	}
	allowed := []string{"0.0.0.0/0"}
	if strings.TrimSpace(b.Address6) != "" {
		allowed = append(allowed, "::/0")
	}
	peer := map[string]any{
		"server":      host,
		"port":        port,
		"public-key":  b.PeerPublicKey,
		"allowed-ips": allowed,
	}
	p := map[string]any{
		"name":                 warpBaseName,
		"type":                 "wireguard",
		"private-key":          b.PrivateKey,
		"persistent-keepalive": 25,
		"udp":                  true,
		"peers":                []map[string]any{peer},
	}
	if strings.TrimSpace(b.Address4) != "" {
		p["ip"] = b.Address4
	}
	if strings.TrimSpace(b.Address6) != "" {
		p["ipv6"] = b.Address6
	}
	if b.MTU > 0 {
		p["mtu"] = b.MTU
	}
	if b.Jc > 0 {
		awg := map[string]any{
			"jc": b.Jc, "jmin": b.Jmin, "jmax": b.Jmax,
			"s1": 0, "s2": 0,
			"h1": 1, "h2": 2, "h3": 3, "h4": 4,
		}
		if strings.TrimSpace(b.I1) != "" {
			awg["i1"] = b.I1
		}
		p["amnezia-wg-option"] = awg
	}
	return p, nil
}

// baseProxyName 返回出口的 dialer-proxy 该指向谁。
func baseProxyName(o Options) string {
	if o.WARPBase != nil {
		return warpBaseName
	}
	return bridgeName
}

// openvpnEgressName 是原生 openvpn 出站在配置里的名字。
//
// **必须与策略组名不同**：mihomo 会拒绝「select 组里列出它自己」
// （`loop is detected in ProxyGroup`）。电脑版同样分成
// mihomoOpenVPNName="OpenVPN Exit" / mihomoOpenVPNGroup="OPENVPN" 两个名字。
const openvpnEgressName = "openvpn-exit"

// psiphonEgressName 是赛风本地 SOCKS5 出站在 mihomo 配置里的名字。
const psiphonEgressName = "psiphon-exit"

// baseGroupName 是「订阅节点」策略组，原生出站的 dialer-proxy 指向它。
//
// **指向组而不是某一个节点**，这是有意的：组的选中项可以由 controller API
// 热切换（`PUT /proxies/{组}`），而 dialer-proxy 里的名字是配置期解析的。
// 指向组 = 换前置不用重建整份配置、不用重启内核，也不用把用户的连接踢掉。
const baseGroupName = "订阅节点"

// 导出给上层与测试用：出口名与前置组名是**跨包合同**（引擎要拿它们调
// controller API 换前置、测试要断言解析结果），重复写字符串迟早会不一致。
const (
	OpenVPNEgressName = openvpnEgressName
	PsiphonEgressName = psiphonEgressName
	BaseGroupName     = baseGroupName
)

// EgressSpec 描述一个「原生 outbound 出口」。
//
// 只放**与协议无关的公共字段 + 一份 Clash 出站定义**：本包不认识 OpenVPN 的
// 具体参数，它只负责把这份定义接进 mihomo 配置、把 dialer-proxy 串好。
// 具体字段由上层（engine）按电脑版 mihomoOpenVPNProxy 的同一套口径生成，
// 这样「哪些参数透传」只有一个地方需要维护。
type EgressSpec struct {
	// Proxy 是 Clash 格式的出口出站定义（`type: openvpn` 等），由上层生成。
	// 这里**不填 dialer-proxy**：本包会按实际选中的前置补上。
	Proxy map[string]any
	// Direct 为真时出口直接拨出（不经前置节点），用于「出口直连」的排障对比。
	Direct bool
}

// egressAltSuffix 是备选出口名字的后缀分隔符。
//
// 换出口节点为什么是「预先渲染多个备选」而不是「换掉那一个再重载配置」——
// 两条依据都来自 mihomo v1.19.34 源码，缺一条这个设计就不成立：
//
//	① 重载不会关闭旧实例：hub/executor.ApplyConfig → tunnel.UpdateProxies
//	   只是 `proxies = newProxies`（tunnel/tunnel.go:230-235）整体替换 map，
//	   全项目**没有任何地方对旧 proxy 调 Close**（`grep -rn "Close()"` 在
//	   tunnel/ 与 hub/ 里只有连接级的调用）。原生 openvpn 出站的 runCtx 是
//	   `context.WithCancel(context.Background())`，不挂在配置生命周期上 ——
//	   所以每重载一次，旧出口的包泵 + ping ticker 就永久泄漏一份，而且那条
//	   旧隧道还挂在同一个前置节点上继续跑。
//
//	② 未选中的出站是**惰性**的：adapter/outbound/openvpn.go 的 `run()` 只在
//	   DialContext 里被调用（:301），配置加载时不握手、不起 goroutine。
//	   所以多渲染两个备选，在没切过去之前零成本。
//
// 于是「换节点」= 在出口组里切一下（PUT /proxies/订阅出口），不重建配置、
// 不重启内核、不泄漏、用户的 tun 全程不动。
const egressAltSuffix = "~"

// NativeEgressAltName 返回第 i 个备选出口在配置里的名字（i 从 1 开始）。
//
// 引擎侧切中继必须用这个名字，不能让两边各写一遍拼串规则 —— 写错就是
// `PUT /proxies/订阅出口` 返回 400，而错误信息只有一句「切换节点返回 HTTP 400」。
func NativeEgressAltName(i int) string {
	return fmt.Sprintf("%s%s%d", openvpnEgressName, egressAltSuffix, i)
}

// EgressAlts 返回备选出口的出站定义列表（不含首选）。
//
// 数据放在 Proxy 的 `__alts` 键里（`__` 前缀是本包的内部约定，BuildConfig
// 不会把它写进 YAML）。每个元素是完整的 Clash 出站定义，与首选同构。
func (e *EgressSpec) EgressAlts() []map[string]any {
	if e == nil || e.Proxy == nil {
		return nil
	}
	switch v := e.Proxy["__alts"].(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// Name 返回这个出口出站在配置里的名字。
func (e *EgressSpec) Name() string {
	if e == nil || e.Proxy == nil {
		return ""
	}
	if n, _ := e.Proxy["name"].(string); n != "" {
		return n
	}
	return openvpnEgressName
}

// groupMembers 返回「出口组」的成员列表。
//
// 有出口时**只放出口**：用户流量必须真的从出口出去，把节点也列进去等于给了
// 一个「看起来切到了节点、实际绕过出口」的选项 —— 而界面上这个组叫「订阅出口」，
// 选它的人期望的就是「走出口」。回滚到老路径要靠引擎侧的开关，不该让用户在
// 组里手动切。
//
// altNames 是同一个出口的备选实例（不同 .ovpn 节点）。它们**不是**「绕过出口
// 的另一个选择」—— 每一个都是真的 OpenVPN 出口，只是连的中继不同。所以放进
// 这个组是安全的，也正是换节点要用的入口。
func groupMembers(nodeNames []string, egressName string, altNames []string) []string {
	if egressName == "" {
		return nodeNames
	}
	out := make([]string, 0, 1+len(altNames))
	out = append(out, egressName)
	out = append(out, altNames...)
	return out
}

// BuildConfig 生成一份最小可用的 mihomo 配置。
//
// 只做三件事：tun 接 fd、节点全部经 warp-bridge 出去、所有流量走一个 select 组。
// 分流规则、DNS 策略都保持最简 —— 先把「能出去、出口是国家」跑通。
func BuildConfig(o Options) (string, error) {
	if o.MixedPort <= 0 {
		return "", fmt.Errorf("缺少 mixed-port，订阅出口无法接管数据面")
	}
	// TUNFD 允许为 0：那种情况下只渲染 mixed-port + 节点（不接管 tun），
	// 用于临时内核测速 / 桌面链路自测。真机必须给 fd。
	// 节点可以为空，只要**有出口**（WARP 模式 + 原生出口：前置是 warp-bridge，
	// 不需要订阅节点）。没有出口时仍然必须有节点，否则这份配置什么都不通。
	if len(o.Proxies) == 0 && o.Egress == nil {
		return "", fmt.Errorf("订阅里没有可用节点")
	}
	// 两种模式：
	//   桥模式（BridgeAddr 非空）：WARP 前置，节点全部 dialer-proxy 到本地 SOCKS；
	//   直连模式（BridgeAddr 空）：订阅模式，节点直接拨出，必须绑物理网卡。
	direct := strings.TrimSpace(o.BridgeAddr) == "" && o.WARPBase == nil
	// 直连模式不再要求 Interface：Kotlin 侧已经把自身包名排除出 VPN，
	// 本进程的出站天然直连（见文件末尾「不写 interface-name」）。
	_ = o.Interface

	group := o.Group
	if group == "" {
		group = "订阅出口"
	}

	proxies := make([]map[string]any, 0, len(o.Proxies)+1)
	names := make([]string, 0, len(o.Proxies))
	if !direct && o.WARPBase != nil {
		wb, err := renderWARPBase(o.WARPBase)
		if err != nil {
			return "", err
		}
		proxies = append(proxies, wb)
	} else if !direct {
		proxies = append(proxies, map[string]any{
			"name":   bridgeName,
			"type":   "socks5",
			"server": "127.0.0.1",
			"port":   portOf(o.BridgeAddr),
			// udp 只有桥真的实现了 UDP ASSOCIATE 才能开。
			//
			// 默认 false（订阅模式那条桥）：写 true 会让 mihomo 先试 UDP ASSOCIATE，
			// 服务端不支持就整个 outbound 不可用，表现为所有节点 health check 全
			// 65535（真机 2026-11-13）。
			//
			// WARP 模式 + OpenVPN 出口必须 true（0.2.98）：VPN Gate 的节点绝大多数
			// 是 udp 传输，只支持 TCP 的桥把它们全挡在门外 —— 22 个同国候选只剩
			// 1 个能进候选表，那一个拨不通就整次连接失败。
			"udp": o.BridgeUDP,
		})
	}
	for _, p := range o.Proxies {
		name, _ := p["name"].(string)
		if name == "" || name == bridgeName {
			continue
		}
		// 引擎内部标记（__sub / __subname…）只给界面分组用，mihomo 不认这些键：
		// 复制一份干净的配置再写 YAML，避免污染原节点（SubNodeList 还要用标记）。
		clean := make(map[string]any, len(p))
		for k, v := range p {
			if !strings.HasPrefix(k, "__") {
				clean[k] = v
			}
		}
		if direct {
			// 直连模式：**删掉订阅里可能带的 dialer-proxy**（引用不存在的桥会让
			// 节点整个不可用），节点从物理网卡直接拨出。
			delete(clean, "dialer-proxy")
			delete(clean, "interface-name")
			delete(clean, "routing-mark")
		} else {
			// 桥模式：节点的出站连接先经本地 SOCKS5 → WARP netstack。
			// 这就是「WARP 前置 → 订阅节点」，与电脑版 openvpn + dialer-proxy 同构。
			clean["dialer-proxy"] = bridgeName
		}
		proxies = append(proxies, clean)
		names = append(names, name)
	}
	if len(names) == 0 && o.Egress == nil {
		return "", fmt.Errorf("订阅里没有合法节点")
	}
	if o.Select != "" {
		for i, n := range names {
			if n == o.Select {
				if i > 0 {
					copy(names[1:i+1], names[0:i])
					names[0] = o.Select
				}
				break
			}
		}
	}
	// 有出口且没有节点：**合法场景**（WARP 模式 + OpenVPN 原生出口）。
	//
	// 那时前置不是订阅节点，而是 warp-bridge（WARP netstack）；出口自己直接
	// dialer-proxy 到 bridge，不需要「订阅节点」这一层中转。以前这里一律报错，
	// 结果是为了满足结构要塞一个占位节点进去 —— 而占位节点会被放进前置组，
	// 一旦被选中，流量就绕过出口从占位节点出去了（direct 占位 = 裸奔）。
	//
	// 所以：没有节点 + 有出口 → 出口自己指 bridge，不建前置组。

	// 出口（原生 outbound）：接在订阅节点之上，流量最终从它出去。
	//
	// 结构与电脑版一致：
	//
	//	proxies:      …节点…  +  openvpn-exit(dialer-proxy: 订阅节点)
	//	                          + openvpn-exit~1 / ~2（备选中继，惰性）
	//	proxy-groups: 订阅节点(select)  +  <group>(select → 出口/备选)
	//	rules:        MATCH,<group>
	var egressName string
	var egressAlts []string
	if o.Egress != nil {
		// 首选 + 备选共用同一份参数模板，只有 server/port/证书以及**名字**不同。
		// 备选的作用见 egressAltSuffix 的注释：换中继靠切出口组，不重载配置。
		rawAlts := o.Egress.EgressAlts()
		build := func(name string, src map[string]any) map[string]any {
			exit := make(map[string]any, len(src)+1)
			for k, v := range src {
				if !strings.HasPrefix(k, "__") {
					exit[k] = v
				}
			}
			// 名字固定成本文件说了算（不信任上层传的值）：它是 dialer-proxy
			// 与常量之间的唯一契约，写错就是「配置解析失败」。
			delete(exit, "dialer-proxy")
			exit["name"] = name
			// udp: true 告诉 mihomo 这个出站能承载 UDP 中继；它不是传输方式
			// （传输由 proto 决定）。订阅节点若本身不支持 UDP，mihomo 会在
			// ListenPacketContext 那里失败并回落到 TCP，不会把连接搞坏。
			if _, ok := exit["udp"]; !ok {
				exit["udp"] = true
			}
			if !o.Egress.Direct {
				// **关键**：出口自己的拨号（拨 VPN Gate 服务器）先经前置。
				// 这就是电脑版 `dialer-proxy: <base>` 那一步 —— 少了它，出口会
				// 从物理网卡直连，既暴露真实 IP 又绕过了用户选的前置。
				//
				// 前置有两种（按有没有节点区分）：
				//   有节点 → 订阅节点组（可热切换节点，见 baseGroupName 注释）
				//   无节点 → warp-bridge（WARP 模式：前置就是 WARP netstack）
				if len(names) > 0 {
					exit["dialer-proxy"] = baseGroupName
				} else if !direct {
					exit["dialer-proxy"] = baseProxyName(o)
				}
			}
			return exit
		}
		egressExitName := openvpnEgressName
		if strings.EqualFold(fmt.Sprint(o.Egress.Proxy["type"]), "socks5") {
			egressExitName = psiphonEgressName
		}
		proxies = append(proxies, build(egressExitName, o.Egress.Proxy))
		egressName = egressExitName
		for i, src := range rawAlts {
			if src == nil {
				continue
			}
			alt := NativeEgressAltName(i + 1)
			proxies = append(proxies, build(alt, src))
			egressAlts = append(egressAlts, alt)
		}
	}

	// 策略组。
	//
	// 没有出口时只有一组（订阅出口 → 节点），与 0.2.91 完全一致；
	// 有出口时多一组：订阅节点（出口的载体）+ 出口组（用户流量落点）。
	//
	// **没有节点时不建订阅节点组**（WARP 模式 + 原生出口）：那时的前置是
	// warp-bridge，出口自己指过去，多一个空组反而会让 mihomo 报
	// 「proxy group has no proxies」。
	groups := make([]map[string]any, 0, 2)
	if egressName != "" && len(names) > 0 {
		groups = append(groups, map[string]any{
			"name":    baseGroupName,
			"type":    "select",
			"proxies": names,
		})
	}
	groups = append(groups, map[string]any{
		"name": group,
		"type": "select",
		// 有出口时，这一组的成员是「首选出口 + 各备选出口」：用户流量必须
		// 真的经过某个出口，所以不列节点；而备选本身也是真出口，列进来正是
		// 连接期「换一个中继再试」和运行期「出口挂了换一个」的入口。
		"proxies": groupMembers(names, egressName, egressAlts),
	})

	// 日志级别：纯节点模式用 warning（节点多、连接多，info 会刷屏）；
	// **有原生出口时用 info**。
	//
	// 实测依据（0.2.92 核对 mihomo v1.19.34 源码，不要再"凭印象"改回去）：
	//
	//	func Debugln(...) { logCh <- event; print(event) }   // log/log.go:55
	//	func print(e)    { if e.LogLevel < level { return } ... }  // :82
	//
	// `logCh` 在**级别过滤之前**投递，而我们的日志泵（subout.startLogPump）
	// 订阅的就是 logCh —— 所以 `handshake complete`（Debugln）**无论如何都能
	// 进 UI 日志**，不受 log-level 影响。
	//
	// 那 info 还有什么用？只对**回落到 stdout 的那一份**有用（logcat 里
	// `[mihomo]` 之外的那类行）。而 UI 日志是主要排查通道，所以这一项对
	// 我们要回答的问题（"出口断开后有没有自己爬起来"）其实不是决定性的。
	// 保留 info 的理由变成：出口模式只有一个节点在跑，info 的增量很小，
	// 且能让 stdout 那份也带上握手行，两路日志口径一致。
	logLevel := "warning"
	if o.Egress != nil {
		logLevel = "info"
	}
	cfg := map[string]any{
		"mixed-port":        o.MixedPort,
		"allow-lan":         false,
		"mode":              "rule",
		"log-level":         logLevel,
		"ipv6":              false,
		"find-process-mode": "off",
		"geodata-mode":      false,
		"unified-delay":     true,
		"tcp-concurrent":    true,
		"proxies":           proxies,
		// 组用 **select**（与电脑版一致）：默认节点 = proxies 第一个，所以把测速
		// 最快的那几个排前面就等于「默认用最快的」；而且只有 select 支持通过
		// controller API 手动切换，测速要逐个试节点，别的组型切不了。
		"proxy-groups": groups,
		"rules":        buildClashRules(o, group),
	}
	// 控制器：测速要切 select 组（PUT /proxies/{组}），只有 select 支持。
	if o.APIPort > 0 {
		cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", o.APIPort)
	}
	if o.UnderlaySocksPort > 0 {
		cfg["socks-port"] = o.UnderlaySocksPort
	}
	// tun 只在给了 fd 时才配（真机）；桌面上做链路自测时只用 mixed-port，
	// 这样「WARP → SOCKS 桥 → mihomo → 节点」这段能脱离 Android 单独验证。
	if o.TUNFD > 0 {
		cfg["tun"] = map[string]any{
			"enable":          true,
			"device":          "xehn-sub",
			"stack":           "gvisor",
			"mtu":             mtuOrDefault(o.MTU),
			"file-descriptor": o.TUNFD,
			// **必须显式写 tun 的本机地址**（2026-11-23 真机根因）：
			// mihomo 不读 fd 上的地址，默认是 172.19.0.1/30；而 VpnService 建的
			// tun 是 198.18.0.1/30。gvisor 收到「发往 198.18.0.1」的包时发现不属于
			// 自己，直接丢弃 —— 表现就是「连接成功、验证也过，但所有 App 上不了网」。
			// 必须与 WarpVpnService 的 SUB_TUN_V4 完全一致。
			"inet4-address": []string{"198.18.0.1/30"},
			// 路由由 VpnService 管，内核不要碰系统路由表。
			"auto-route":            false,
			"auto-detect-interface": false,
			// 应用的 DNS（UDP:53）必须被内核接住：节点是 L4 代理时 UDP:53 直接
			// 走节点会**全部失败**，表现就是「TCP 能通、但所有域名解析不出来 →
			// 网页打不开」。
			//
			// **只接住下发给应用的那两个地址，不要 any:53**（0.2.99 根因）。
			//
			// any:53 会把**内核自己**的上游查询也接进来：内核解析域名用的
			// nameserver 一旦也是 1.1.1.1/8.8.8.8，它的查询就会被自己的
			// fake-ip 中间件答成一个 198.19.x.x 的假地址；L3 出口（openvpn）
			// 再把这个假地址塞进隧道 —— 真机日志里所有域名请求都是
			// `dial tcp 10.211.1.137:xxxx->198.19.0.10:443: context deadline exceeded`。
			//
			// 收窄之后：应用（用 VpnService 下发的 1.1.1.1/8.8.8.8）照旧被接住、
			// 拿到 fake-ip；内核自己的上游换成了另外两个地址（见 overseasResolverDNS），
			// 查询进 tun → 走出口 → 拿到真实地址。
			"dns-hijack": hijackAddrs(),
		}
	}
	// 内核 DNS：
	//
	// 桥模式（WARP 前置）：上游必须是 443 DoH —— TCP 53 经节点基本被拦，
	//   `tcp://1.1.1.1`（53）会 context deadline exceeded（真机 2026-11-14）。
	// 直连模式：同样用 DoH（443 不会被运营商/节点侧拦），且加 default-nameserver
	//   引导。查询绑定物理网卡直连出网，不进隧道也不经节点。
	//
	// **DNS 必须按「有没有 tun」分开配**（2026-11-21 真机根因）：
	//
	//   · 正式内核（TUNFD > 0）：查询进 tun → 节点 → 境外 DoH，解析器与出口同国，
	//     也不泄漏，用 443 的 DoH（TCP 53 经节点基本都被拦）。
	//   · 临时内核（TUNFD == 0，延迟/下载测速）：**没有 tun 可以承载 DNS**，
	//     只能直连出网；而 1.1.1.1/8.8.8.8 的 DoH 在墙内会
	//     `context deadline exceeded`（真机日志 `re-creating the http client due
	//     to requesting https://1.1.1.1:443/dns-query: context deadline exceeded`），
	//     于是测速 URL 解析不出来 → 所有节点 delay 全部超时、0 个有响应。
	//     测速只需要解析一个测速域名，用国内可达的 UDP DNS（阿里/腾讯）直连最稳。
	if o.TUNFD <= 0 {
		// 临时内核（TUNFD==0，延迟/下载测速）：没有 tun 可以承载 DNS，只能直连出网。
		//
		// **节点域名只能用境外解析器，且不能带国内兜底**（2026-11-28 真机 0/63 根因，
		// 与电脑版 subdelay.go 的结论一致）：
		//
		//   · mihomo 的解析器组是**并行查询、取最快回来的那个**，不是按列表顺序 ——
		//     国内 DNS 的 RTT 天然最低，排在最后也会赢；
		//   · 这条订阅的节点是 CDN 前置域名。国内解析器给回一个 Fastly 边缘
		//     （146.75.113.x），TCP 能连上、但该边缘不承载这个 SNI，TLS 直接被拒。
		//     表现就是**每个节点**都 `An error occurred in the delay test`（0/63），
		//     而同一份订阅在电脑版上用 8.8.8.8/1.1.1.1 解析就正常。
		//
		// 电脑版实测：119.29.29.29 -> 146.75.113.242（死路），
		// 1.1.1.1 -> 151.101.x.x（可用）。所以这里只留境外解析器。
		cfg["dns"] = map[string]any{
			"enable":                  true,
			"ipv6":                    false,
			"listen":                  "0.0.0.0:0",
			"enhanced-mode":           "redir-host",
			"use-hosts":               false,
			"default-nameserver":      overseasResolverDNS,
			"nameserver":              overseasResolverDNS,
			"proxy-server-nameserver": overseasResolverDNS,
		}
	} else {
		// 正式内核（有 tun）：**fake-ip**。
		//
		// 2026-11-28 真机「显示已连接、所有网页打不开」，日志：
		//
		//	[mihomo] [DNS Server] Exchange ;app.market.xiaomi.com. IN A failed:
		//	         all DNS requests failed, first error: ws closed: 1005
		//
		// 这条订阅的节点是 vless+ws 的 CDN 前置，**不承载 UDP**：DNS 查询被当
		// 成 UDP 塞进 WS，服务端直接 1005 关连接。而把 DNS 改成经节点的 DoH
		// 也不稳（本地实测同一条节点回 403 / 502 —— 它本身是个 Cloudflare
		// Worker，转发 Cloudflare/Google 的 443 会被拒）。
		//
		// fake-ip 从根上绕开这件事：App 查 A/AAAA 时直接拿一个假地址（不发任何
		// 上游查询），真正连接时 mihomo 把假地址还原成域名、交给节点去解析 ——
		// 也就是「域名解析发生在出口侧」。这也是 Clash for Android / FlClash
		// 的默认形态，安卓上没有 UDP 能力的节点全靠它。
		//
		// nameserver 的用途：DIRECT 规则里的域名、fake-ip-filter 放行的本地
		// 域名，以及一个旧注释漏掉的关键用途 —— **L3 出口（openvpn-exit）
		// 拨号前把目标域名解析成真实 IP**，走的也是 nameserver。这批查询
		// 必须加密且经出口（见 exitResolverDoH），所以 nameserver 与
		// proxy-server-nameserver 在这里分开配。整体仍**不写 respect-rules**
		//（那会把 DNS 一股脑塞进不承载 UDP 的节点）。
		cfg["dns"] = map[string]any{
			"enable":        true,
			"ipv6":          false,
			"enhanced-mode": "fake-ip",
			// 避开 tun 自己的地址（WarpVpnService 的 SUB_TUN_V4 = 198.18.0.1/30）。
			"fake-ip-range": "198.19.0.1/16",
			// 本地域名必须拿真实地址，否则路由器 / NAS / 打印机全打不开。
			"fake-ip-filter": []string{
				"*.lan",
				"*.local",
				"*.localdomain",
				"*.home.arpa",
				"+.msftconnecttest.com",
				"+.msftncsi.com",
				"localhost.ptlogin2.qq.com",
				"+.srv.nintendo.net",
				"+.stun.playstation.net",
				"xbox.*.microsoft.com",
				"+.xboxlive.com",
				"*.mcdn.bilivideo.cn",
			},
			"nameserver":              exitResolverDoH(group),
			"proxy-server-nameserver": overseasResolverDNS,
			"default-nameserver":      cnBootstrapDNS,
			// **不要 fallback / fallback-filter**：`fallback-filter.geoip: true`
			// 会要求加载 GeoIP 数据库，而 mihomo 在 tun 起来之前就去下载
			// `geoip.metadb`，那条请求走 UDP DNS → 必然超时 →
			// 整个配置解析失败、连接直接失败（真机 2026-11-13 21:51）。
		}
	}
	// **不写 interface-name**（2026-11-23）。两条原因：
	//  1. mihomo 的实现走 SO_BINDTODEVICE，非 root 的 Android 上直接 EPERM，
	//     出站会失败；
	//  2. 已经不需要了 —— Kotlin 侧建 tun 时把自身包名加了
	//     `addDisallowedApplication`，本进程的 socket 天然直连物理网卡，
	//     不会被自己的 tun 抓走。
	_ = direct
	_ = o.Interface

	buf, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("生成配置失败: %w", err)
	}
	return string(buf), nil
}

// cnBootstrapDNS 只用于「解析 nameserver 自己的主机名」这一件事。
//
// 我们的 nameserver 全是 IP 字面量，实际不会触发；mihomo 要求这一项存在，
// 且必须是可直连的 IP。**不要**把它当成节点域名的兜底 —— 原因见
// overseasResolverDNS 的注释（国内解析器会把 CDN 前置域名解析到死边缘）。
var cnBootstrapDNS = []string{"223.5.5.5", "119.29.29.29"}

// overseasResolverDNS 解析**节点域名**专用，也是应用 DNS 的上游。
//
// 2026-11-28 真机（0/63 全灭）与电脑版 subdelay.go 的结论完全一致：
//
//  1. mihomo 的解析器组**并行查询、取最快回来的答案**。国内 DNS 的 RTT 天然
//     最低，即使排在列表最后也会赢 —— 所以「国内打头、境外兜底」和「境外打头、
//     国内兜底」在 mihomo 里是**同一件事**，都会拿到国内答案。
//  2. 这条订阅的节点是 CDN 前置域名。国内解析器给回 Fastly 边缘
//     （146.75.113.x）：TCP 能连、但该边缘不承载这个 SNI，TLS 直接失败。
//     表现就是所有节点 `An error occurred in the delay test`，连接也全部不通。
//  3. 电脑版实测：119.29.29.29 -> 146.75.113.242（死路），
//     1.1.1.1 -> 151.101.x.x（可用）。所以**只能留境外解析器**。
//
// **地址不能和 dns-hijack 撞**（0.2.99 根因：连上了但所有网页打不开）。
//
// 这里原来写的是 1.1.1.1 / 8.8.8.8 —— 也就是 VpnService 下发给应用的那两个
// 地址，而 `dns-hijack: any:53` 会把**发往它们的所有 UDP:53** 接进内核自己的
// DNS 服务端。内核自己解析节点/目标域名时用的就是这两个地址，于是它的查询
// 也被自己的 fake-ip 中间件接住了，拿回一个 198.19.x.x 的假地址：
//
//	[DNS] android.apis.google.com --> [198.19.0.10] A from udp://1.1.1.1:53
//	[TCP] dial 订阅出口 ... error: dial tcp 10.211.1.137:53761->198.19.0.10:443
//
// 订阅模式一直没暴露这个问题，是因为它的节点 server 已经是 IP 字面量，
// 内核根本不需要解析域名；而 L3 出口（openvpn）必须把域名解析成真实 IP
// 才能往隧道里发，一解析就中招。预热用的是字面 IP（http://1.1.1.1/），
// 所以日志上「已开始转发」和「全部超时」能同时成立。
//
// 修法有两条，必须成对：
//   · dns-hijack 收窄到「只接应用发往 1.1.1.1/8.8.8.8 的查询」；
//   · 内核自己的上游换成另外两个境外地址，避开这个劫持。
var overseasResolverDNS = []string{
	"8.8.4.4", // Google 备用
	"9.9.9.9", // Quad9
}

// exitResolverDoH 是正式内核（有 tun）里 nameserver 用的解析器：与
// overseasResolverDNS 同一组境外解析器（Google / Quad9），但换成加密 DoH，
// 且用 `#组名` 后缀强制查询经出口组发出。两者分工不同，不要合并：
//
//   - overseasResolverDNS（明文 UDP）只留给 proxy-server-nameserver，解析
//     **节点域名**：那条路不能经节点（鸡生蛋）、不能用国内解析器（0/63
//     死边缘），明文问境外是已验证可行的组合。
//   - nameserver 解析的是**目标域名**。L3 出口（openvpn）拨号前必须先把
//     域名解析成真实 IP，走的正是 nameserver。2026-12-09 真机日志：
//
//         [DNS] youtubei.googleapis.com --> [74.86.17.48] A from udp://8.8.4.4:53
//         [TCP] dial 订阅出口 ... --> youtubei.googleapis.com:443
//               error: dial tcp 10.211.1.185:xxxxx->74.86.17.48:443: context deadline exceeded
//
//     74.86.17.48 / 157.240.7.20 / 199.16.156.11 是 SoftLayer / Meta /
//     Twitter 的地址 —— 明文 UDP 查询直连出网，答案被注入。YouTube 的接口
//     （youtubei）、缩略图（yt3.ggpht）、视频跳转（googlevideo）全中，
//     表现是「网页版正常（浏览器自带 DoH）、App 能登录刷不出视频」；
//     gstatic 这类没被盯上的域名照常解析，极易误判成节点/出口问题。
//
// DoH 走 TCP 443 且加密，路上改不了答案；`#组名` 让查询从出口侧发出，
// 连本地这一段都不经过。地址仍用 IP 字面量：不需要 default-nameserver
// 引导；dns-hijack 只接 :53 的 UDP，443 的 TCP 不会撞上 ——
// overseasResolverDNS 那条「不能和 hijack 撞」的约束只针对 UDP:53。
func exitResolverDoH(group string) []string {
	return []string{
		"https://8.8.4.4/dns-query#" + group, // Google DoH
		"https://9.9.9.9/dns-query#" + group, // Quad9 DoH
	}
}

// hijackDNS 是**下发给应用**的那两个地址，也是 dns-hijack 的唯一目标。
//
// 不能写 any:53：那会把内核自己的上游查询也接住（见 overseasResolverDNS）。
var hijackDNS = []string{"1.1.1.1", "8.8.8.8"}

// hijackAddrs 把 hijackDNS 展开成 dns-hijack 要的 "ip:53" 形式。
func hijackAddrs() []string {
	out := make([]string, 0, len(hijackDNS))
	for _, ip := range hijackDNS {
		out = append(out, ip+":53")
	}
	return out
}

// mtuOrDefault 归一化 tun MTU。
func mtuOrDefault(mtu int) int {
	if mtu < 576 || mtu > 9000 {
		return 1280
	}
	return mtu
}

// portOf 从 "host:port" 里取端口；取不到返回 0（BuildConfig 会因此报错）。
func portOf(addr string) int {
	i := strings.LastIndex(addr, ":")
	if i < 0 || i == len(addr)-1 {
		return 0
	}
	p := 0
	for _, c := range addr[i+1:] {
		if c < '0' || c > '9' {
			return 0
		}
		p = p*10 + int(c-'0')
	}
	return p
}

func buildClashRules(o Options, group string) []string {
	policy := strings.ToLower(strings.TrimSpace(o.RulePolicy))
	// 测速用临时内核且没传规则时保持单条 MATCH，最轻量。
	if o.TUNFD <= 0 && o.UnderlaySocksPort <= 0 && policy == "" && strings.TrimSpace(o.RuleText) == "" {
		return []string{"MATCH," + group}
	}
	var out []string
	// 0. 给本地下级引擎（赛风 SOCKS 池 / 节点测速）专用的 socks-port 必须先于任何自定义规则、
	//    BypassCN 和出口策略直接送进订阅前置组，同时按端口与入站名（兼容 UDP ASSOCIATE）匹配。
	if o.UnderlaySocksPort > 0 {
		underlayTarget := group
		if o.Egress != nil && len(o.Proxies) > 0 {
			underlayTarget = baseGroupName
		}
		out = append(out,
			fmt.Sprintf("IN-PORT,%d,%s", o.UnderlaySocksPort, underlayTarget),
			"IN-NAME,DEFAULT-SOCKS,"+underlayTarget,
		)
	}
	// 1. 用户自定义规则最优先，按编写顺序逐条匹配。
	for _, raw := range strings.Split(o.RuleText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if i := strings.IndexByte(line, '#'); i > 0 {
			line = strings.TrimSpace(line[:i])
		}
		act, target, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		var dest string
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "direct":
			dest = "DIRECT"
		case "proxy":
			dest = group
		default:
			continue
		}
		t := strings.TrimSpace(target)
		if t == "" {
			continue
		}
		if p, err := netip.ParsePrefix(t); err == nil {
			p = p.Masked()
			if p.Addr().Is4() {
				out = append(out, fmt.Sprintf("IP-CIDR,%s,%s,no-resolve", p.String(), dest))
			} else {
				out = append(out, fmt.Sprintf("IP-CIDR6,%s,%s,no-resolve", p.String(), dest))
			}
			continue
		}
		if a, err := netip.ParseAddr(t); err == nil {
			a = a.Unmap()
			if a.Is4() {
				out = append(out, fmt.Sprintf("IP-CIDR,%s/32,%s,no-resolve", a.String(), dest))
			} else {
				out = append(out, fmt.Sprintf("IP-CIDR6,%s/128,%s,no-resolve", a.String(), dest))
			}
			continue
		}
		d := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(t, "*"), "."))
		if d == "" || (!strings.Contains(d, ".") && d != "localhost") || strings.Contains(d, "/") {
			continue
		}
		if d == "localhost" {
			out = append(out, "DOMAIN,localhost,"+dest)
		} else {
			out = append(out, "DOMAIN-SUFFIX,"+d+","+dest)
		}
	}
	// 2. 策略内置分流与兜底。
	switch policy {
	case "bypass-cn":
		out = append(out,
			"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
			"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
			"DOMAIN-SUFFIX,cn,DIRECT",
		)
		for _, d := range o.CNDomains {
			d = strings.ToLower(strings.TrimSpace(d))
			if d != "" && d != "cn" {
				out = append(out, "DOMAIN-SUFFIX,"+d+",DIRECT")
			}
		}
		for _, c := range o.CNCIDRs {
			if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil && p.Addr().Is4() {
				out = append(out, "IP-CIDR,"+p.Masked().String()+",DIRECT,no-resolve")
			}
		}
		if o.TUNFD > 0 && !outboundSupportsUDP(o) {
			out = append(out, "NETWORK,UDP,REJECT")
		}
		out = append(out, "MATCH,"+group)
	case "blacklist":
		out = append(out,
			"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
			"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
			"MATCH,DIRECT",
		)
	default:
		if o.TUNFD > 0 && !outboundSupportsUDP(o) {
			out = append(out, "NETWORK,UDP,REJECT")
		}
		out = append(out, "MATCH,"+group)
	}
	return out
}

// outboundSupportsUDP 判断当前主出口（或纯订阅模式选定节点）是否具备 UDP 转发能力。
// 返回 false 时在 MATCH 前加 NETWORK,UDP,REJECT，让 QUIC 快速回落 TCP，防止走丢 UDP/回落直连。
func outboundSupportsUDP(o Options) bool {
	if o.Egress != nil && o.Egress.Proxy != nil {
		if v, ok := o.Egress.Proxy["udp"].(bool); ok {
			return v
		}
		return !strings.EqualFold(fmt.Sprint(o.Egress.Proxy["type"]), "socks5")
	}
	if len(o.Proxies) == 0 {
		return true
	}
	selected := o.Proxies[0]
	if o.Select != "" {
		for _, p := range o.Proxies {
			if fmt.Sprint(p["name"]) == o.Select {
				selected = p
				break
			}
		}
	}
	return proxySupportsUDP(selected)
}

func proxySupportsUDP(p map[string]any) bool {
	if p == nil {
		return true
	}
	if v, ok := p["udp"].(bool); ok {
		return v
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(p["type"]))) {
	case "wireguard", "hysteria", "hysteria2", "tuic", "openvpn":
		return true
	default:
		return false
	}
}

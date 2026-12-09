package engine

// 原生 OpenVPN 出口的配置渲染（0.2.92）。
//
// 这个文件把电脑版 wgconf.go 的 `mihomoOpenVPNProxy` 原样搬到手机端：
//
//	电脑版                                    手机端（本文件）
//	parseOVPNProfile(profile) → ovpnProfile   warp.ParseOpenVPNConfig(text)
//	mihomoOpenVPNProxy(profile, nestedMTU)    nativeOpenVPNProxy(cfg, mtu)
//	kv{"dialer-proxy", quoted(base)}          subout.EgressSpec 补上（见 config.go）
//
// **为什么是搬而不是重构**：电脑版那一份在真机上跑出 60–70 Mbps（用户 11-30
// 实测），手机端自研包泵只有 ~1.2 Mbps。参数集是同一个客户端的同一套解析器，
// 差在数据面路径（见 subout/config.go 里 EgressSpec 的注释）。所以这里要
// **一个字段都不省**地照抄，任何"顺手优化"都会让两边失去可比性。
//
// 移植时唯一新增的是 handshake-timeout：电脑版 wgconf.go:411 定 30s，手机端
// 订阅前置换成了「本地 mihomo → 订阅节点 → VPN Gate」，两跳比直连慢，但它给
// 的是**上限**不是等待时间，30s 仍然合适（真机老路径也是 8s 预算 × 3 次重试）。

import (
	"fmt"
	"strings"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

const (
	// nativeOpenVPNHandshakeTimeout 是原生出站自己的握手上限（秒）。
	// 与电脑版 openvpnHandshakeTimeout 同值：mihomo 把这个超时从入站拨号里
	// 解耦了（`run()` 在 handshake-timeout 内独立跑），所以它可以比入站的
	// 5s 长，而不必让客户端请求陪着等。
	nativeOpenVPNHandshakeTimeout = 30

	// nativeOpenVPNFrontMTUDefault 是前置隧道 MTU 未知时的默认值：系统 tun 与
	// warp 包 tunnelMTU 的默认都是 1280。
	nativeOpenVPNFrontMTUDefault = 1280

	// nativeOpenVPNUDPOverhead 是一个 OpenVPN(UDP) 数据包在外层隧道里额外占用的
	// 字节数。出口 MTU **必须**按它从「前置 MTU」里扣：
	//
	//	外层 IP             20
	//	外层 UDP             8
	//	OpenVPN opcode       1   (P_DATA_V2)
	//	OpenVPN session-id   8
	//	OpenVPN packet-id    8   (tls-auth/tls-crypt 用 8；否则 4，这里取最大)
	//	AEAD tag            16
	//	余量                16
	//	-----------------------
	//	最坏                77  → 取 88（再给 IPv6 外层留 12）
	//
	// **0.2.92–0.2.106 的账是错的**：那时写死 1220，只按「1280 - 60」算，60 只
	// 覆盖外层 IP/UDP，漏了 OpenVPN 自己的 41+ 字节。1280 前置下实际外层包
	// = 1220 + 41 + 28 = 1289 > 1280 → 每个满尺寸包裂成两片，丢任一片整包报废；
	// 前置是 wwarp（内层 1200）时更糟，1220 直接越过 1200。
	// 真机表现：「UDP 中继连上了，但只有几百 KB/s」。
	nativeOpenVPNUDPOverhead = 88

	// nativeOpenVPNMTUFloor 是出口 MTU 的下限。前置小到这个程度说明嵌套层数或
	// MTU 配置本身有问题；这时不写 mtu（交给内核默认）比压到 1000 以下好 ——
	// 后者头部占比过高，吞吐反而更差。
	nativeOpenVPNMTUFloor = 1100
)

// nativeOpenVPNMTUFor 是出口 MTU 的唯一算法：前置 MTU 减封装预算，整 8 字节。
// 返回 0 表示不写 mtu 字段（前置未知/过小）。
func nativeOpenVPNMTUFor(frontMTU int) int {
	if frontMTU <= 0 {
		frontMTU = nativeOpenVPNFrontMTUDefault
	}
	mtu := frontMTU - nativeOpenVPNUDPOverhead
	if mtu < nativeOpenVPNMTUFloor {
		return 0
	}
	return mtu &^ 7
}

// nativeOpenVPNProxy 把一个 .ovpn 配置渲染成 mihomo 原生 openvpn 出站的定义。
//
// 返回的是 **Clash 格式的 map**（subout 负责转 YAML）：字段名与 mihomo 的
// `OpenVPNOption` 的 proxy tag 一一对应，写错任何一个都是「配置解析失败」。
//
// mtuCap 见 nativeOpenVPNUDPOverhead / nativeOpenVPNMTUFor —— 它由「前置 MTU」
// 推导，不是常量。
func nativeOpenVPNProxy(cfg warp.OpenVPNConfig, mtuCap int) (map[string]any, error) {
	if strings.TrimSpace(cfg.RemoteHost) == "" || cfg.RemotePort <= 0 {
		return nil, fmt.Errorf("节点配置里没有 remote host/port")
	}
	if strings.TrimSpace(cfg.CA) == "" {
		return nil, fmt.Errorf("节点配置里没有内联 <ca>，原生出站无法校验证书")
	}
	// **必须走 normalizeOVPNProto**（0.2.98 根因）。
	//
	// 以前这里是自己一套判断：`if proto != "udp" && proto != "tcp" { proto = "udp" }`。
	// 而 VPN Gate 的 TCP 节点写的是 `proto tcp-client` —— 它不是 "tcp"，
	// 于是被静默改写成 udp。上层筛选（buildWARPOpenVPNEgress）用的是
	// normalizeOVPNProto，认得出 tcp-client 所以放行，两层判断不一致：
	//
	//	筛选：tcp-client → tcp → 放行（这是对的，桥只支持 TCP）
	//	渲染：tcp-client → 不是 udp 也不是 tcp → 强行改成 udp → 必然失败
	//
	// 真机表现：mihomo 拿 UDP 去连一个只开 TCP 的端口，还要经 udp:false 的
	// warp-bridge 拨，立刻失败；入站的 retry(10 次) 把它包成「每次 5 秒、
	// 32 秒窗口一次都不成功」，界面上只看到一句 502。
	proto := normalizeOVPNProto(cfg.Proto)
	if proto != "udp" && proto != "tcp" {
		return nil, fmt.Errorf("节点配置的传输协议 proto=%q 无法识别（只支持 udp/tcp）", cfg.Proto)
	}
	dev := strings.ToLower(strings.TrimSpace(cfg.Dev))
	if dev == "" {
		dev = "tun"
	}
	// 原生出站只支持 dev tun（ClientConfig.ValidateInstallScriptSubset）。
	if dev != "tun" {
		return nil, fmt.Errorf("节点配置的 dev=%q，原生出站只支持 tun", dev)
	}

	out := map[string]any{
		"type":   "openvpn",
		"server": strings.TrimSpace(cfg.RemoteHost),
		"port":   cfg.RemotePort,
		"proto":  proto,
		"dev":    dev,
	}
	// 加密参数：空值不写，让内核用默认（写空串反而可能覆盖掉默认值）。
	if cfg.Cipher != "" {
		out["cipher"] = cfg.Cipher
	}
	if cfg.Auth != "" {
		out["auth"] = cfg.Auth
	}
	if cfg.CompLZO != "" && cfg.CompLZO != "no" {
		out["comp-lzo"] = cfg.CompLZO
	}
	// 内联证书：**必须原样**。YAML 序列化会把多行字符串转成带 \n 的单行，
	// mihomo 的 pem.Decode 认这种形式（电脑版注释：raw 多行串会把 YAML 文档撕开）。
	out["ca"] = cfg.CA
	if cfg.Cert != "" {
		out["cert"] = cfg.Cert
	}
	if cfg.Key != "" {
		out["key"] = cfg.Key
	}
	// tls-auth 与 tls-crypt 互斥（ClientConfig 会校验），但原样透传两份也安全：
	// 配置里本来就只会有一个。
	if cfg.TLSAuth != "" {
		out["tls-auth"] = cfg.TLSAuth
	}
	if cfg.TLSCrypt != "" {
		out["tls-crypt"] = cfg.TLSCrypt
	}
	if cfg.KeyDirection != "" {
		out["key-direction"] = cfg.KeyDirection
	}
	// 账号密码：VPN Gate 用证书认证，但有的节点仍带 auth-user-pass。
	// 老路径 warp.ParseOpenVPNConfig 在遇到 auth-user-pass 时填 vpn/vpn。
	if cfg.Username != "" {
		out["username"] = cfg.Username
		out["password"] = cfg.Password
	}

	// **保活必须透传，这是自研路径最大的空洞。**
	//
	// 自研包（third_party/mihomo/openvpn）里 PingInterval / PingRestart 只有
	// 声明和负数校验，全项目零执行点（`grep -rn PingInterval *.go` 只有 3 行)——
	// 所以老路径的保活是我们自己在 openvpnExit.startPump 里另写的
	// （openvpnKeepalive=10s / openvpnSilentLimit=60s）。
	// 原生出站是真实现的（adapter/outbound/openvpn.go:454/478 起 ticker）。
	//
	// VPN Gate 的 .ovpn 通常带 `ping 10` / `ping-restart 60`，原样透传即可；
	// 万一某个节点两行都没有，也补上同样的值 —— 移动网络下没有保活必被 NAT 回收。
	ping := cfg.Ping
	if ping <= 0 {
		ping = 10
	}
	out["ping"] = ping
	pingRestart := cfg.PingRestart
	if pingRestart <= 0 {
		pingRestart = 60
	}
	out["ping-restart"] = pingRestart

	// MTU 上限：只在 UDP 时压（TCP 是字节流，由基础栈切段，不需要）。
	// OpenVPNConfig 没有 MTU 字段 —— VPN Gate 的 .ovpn 不写这一行，内核默认
	// 1500，见 nativeOpenVPNUDPOverhead 的账。
	if proto == "udp" && mtuCap > 0 {
		out["mtu"] = mtuCap
	}
	// 关于「连上了但所有网页打不开」（0.2.99）：
	//
	// 这里曾经试过加 `remote-dns-resolve: true` + `dns: [1.1.1.1, 8.8.8.8]`，
	// 想让 L3 出站自带解析器绕开 fake-ip。**但实测证明那条路是错的**：
	// mihomo 的内部解析器本来就不返回假地址（见 subout/fakeip_test.go 的
	// TestInternalResolverIgnoresFakeIP，用本地 DNS 上游验过），假地址来自
	// 「内核自己的上游查询被自己的 dns-hijack 接住」—— 而 remote-dns-resolve
	// 配的 1.1.1.1 同样会被接住，等于原地打转。
	//
	// 真正的修法在 subout/config.go：dns-hijack 收窄 + 内核上游换地址。

	// 握手上限：从入站拨号里解耦（见常量注释）。
	out["handshake-timeout"] = nativeOpenVPNHandshakeTimeout
	return out, nil
}

// nativeOpenVPNEgress 把节点配置包成 subout.EgressSpec。
//
// frontMTU 是「前置隧道实际给出的 IP MTU」（WARP 模式用 warp.FrontMTUFor，
// 订阅模式用系统 tun 的 MTU）。传 0 表示未知，按 1280 算。
func nativeOpenVPNEgress(cfg warp.OpenVPNConfig, direct bool, frontMTU int) (*subout.EgressSpec, error) {
	proxy, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUFor(frontMTU))
	if err != nil {
		return nil, err
	}
	return &subout.EgressSpec{Proxy: proxy, Direct: direct}, nil
}

// nativeOpenVPNIPv6MinMTU 是「服务器下发了 IPv6 地址时」协议栈能建起来的
// 最小 MTU：mipstack 对带 IPv6 的本地地址硬性要求 MTU ≥ 1280，否则建栈
// 直接报错（mipstack: IPv6 requires an MTU of at least 1280）。
//
// 而前置 1280 的常态下，防分片算法给 UDP 出口的 MTU 是 1192 —— 于是一切
// 下发 IPv6 前缀的 UDP 节点（Riseup 补充节点、开了 v6 的 VPN Gate 节点）
// 握手全过、转发永远起不来、延迟探测全灭（2026-12-10 真机日志实锤）。
// 本端是纯 IPv4 设计（系统 tun 都不抓 ::/0），那份 v6 地址毫无用处，
// 却能把整个节点废掉。
const nativeOpenVPNIPv6MinMTU = 1280

// nativeOpenVPNEgressWithAlts 把候选节点渲染成「首选 + 备选」出口定义。
//
// cfgs 与 nodeIDs 一一对应（顺序即尝试顺序）；返回的 expandedIDs 与渲染
// 出的代理列表一一对应，长度可以比入参长，见下面的孪生备选。
//
// **孪生备选（2026-12-10）**：每个 UDP 候选在常规 MTU（防分片，前置
// 1280 时为 1192）之后紧跟一份同节点的 MTU=1280 版本。节点不下发 IPv6
// 时第一份就通，孪生永远轮不到；下发了 IPv6 时第一份必死（见
// nativeOpenVPNIPv6MinMTU 的注释），候选循环接着试孪生 —— 代价只是
// 外层包要分片，换一个本来 100% 不可用的节点变得可用。TCP 候选是
// 字节流、没有这个问题，不渲染孪生。
//
// 每一份都是完整可用的 openvpn 出站定义（各自的 server/port/证书），
// subout 会把它们命名成 `openvpn-exit~1`… 一起写进配置，并只让**首选**成为
// 出口组的当前成员。切换靠 `PUT /proxies/订阅出口`，不重建配置 ——
// 为什么必须这样做，见 subout/config.go 里 egressAltSuffix 的注释
// （重载不会关闭旧实例，会泄漏一条永远在跑的旧隧道）。
func nativeOpenVPNEgressWithAlts(
	cfgs []warp.OpenVPNConfig, nodeIDs []string, direct bool, frontMTU int,
) (*subout.EgressSpec, []string, error) {
	if len(cfgs) == 0 || len(cfgs) != len(nodeIDs) {
		return nil, nil, fmt.Errorf("候选节点与 ID 数量不一致（%d vs %d）", len(cfgs), len(nodeIDs))
	}
	capMTU := nativeOpenVPNMTUFor(frontMTU)
	proxies := make([]map[string]any, 0, len(cfgs)*2)
	expandedIDs := make([]string, 0, len(cfgs)*2)
	for i, cfg := range cfgs {
		p, err := nativeOpenVPNProxy(cfg, capMTU)
		if err != nil {
			if i == 0 {
				return nil, nil, err
			}
			// 单个备选不可用不该让整次连接失败：首选已经能用，备选只是退路。
			continue
		}
		proxies = append(proxies, p)
		expandedIDs = append(expandedIDs, nodeIDs[i])
		if normalizeOVPNProto(cfg.Proto) == "udp" && capMTU > 0 && capMTU < nativeOpenVPNIPv6MinMTU {
			if twin, terr := nativeOpenVPNProxy(cfg, nativeOpenVPNIPv6MinMTU); terr == nil {
				proxies = append(proxies, twin)
				expandedIDs = append(expandedIDs, nodeIDs[i])
			}
		}
	}
	if len(proxies) == 0 {
		return nil, nil, fmt.Errorf("候选节点没有一份能渲染成原生出口")
	}
	spec := &subout.EgressSpec{Proxy: proxies[0], Direct: direct}
	if len(proxies) > 1 {
		spec.Proxy["__alts"] = proxies[1:]
	}
	return spec, expandedIDs, nil
}

// withSubIPStack 只为「订阅模式 + OpenVPN 原生出站」启用 mihomo mips + BBR 协议栈，
// 降低丢包/高延迟前置于跨境OpenVPN链路上的吞吐劣化；WARP 模式保持不动。
func withSubIPStack(spec *subout.EgressSpec) {
	if spec == nil || spec.Proxy == nil {
		return
	}
	setStack := func(p map[string]any) {
		if p == nil {
			return
		}
		p["ip-stack"] = map[string]any{
			"mode":                  "mips",
			"congestion-controller": "bbr",
		}
	}
	setStack(spec.Proxy)
	if alts, ok := spec.Proxy["__alts"].([]map[string]any); ok {
		for _, alt := range alts {
			setStack(alt)
		}
	}
}

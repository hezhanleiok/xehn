package subout

import (
	"fmt"
	"net/netip"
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
	// Proxies 是 Clash 格式的节点定义（来自订阅，字段原样透传）。
	Proxies []map[string]any
	// Group 是策略组名（默认 "订阅出口"）。
	Group string
	// Select 指定默认选中的节点名；空 = 组的第一个。
	Select string
	// RulePolicy / RuleText / CNCIDRs / CNDomains 让订阅模式也真正执行分流规则。
	RulePolicy string
	RuleText   string
	CNCIDRs    []string
	CNDomains  []string
}

// bridgeName 是本地 SOCKS5 桥在配置里的名字。
const bridgeName = "warp-bridge"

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
	if len(o.Proxies) == 0 {
		return "", fmt.Errorf("订阅里没有可用节点")
	}
	// 两种模式：
	//   桥模式（BridgeAddr 非空）：WARP 前置，节点全部 dialer-proxy 到本地 SOCKS；
	//   直连模式（BridgeAddr 空）：订阅模式，节点直接拨出，必须绑物理网卡。
	direct := strings.TrimSpace(o.BridgeAddr) == ""
	// 直连模式不再要求 Interface：Kotlin 侧已经把自身包名排除出 VPN，
	// 本进程的出站天然直连（见文件末尾「不写 interface-name」）。
	_ = o.Interface

	group := o.Group
	if group == "" {
		group = "订阅出口"
	}

	proxies := make([]map[string]any, 0, len(o.Proxies)+1)
	names := make([]string, 0, len(o.Proxies))
	if !direct {
		proxies = append(proxies, map[string]any{
			"name":   bridgeName,
			"type":   "socks5",
			"server": "127.0.0.1",
			"port":   portOf(o.BridgeAddr),
			// **不能写 udp: true**：那会让 mihomo 先尝试 UDP ASSOCIATE，而本引擎的
			// SOCKS5 服务端只做 TCP CONNECT —— 握手被拒后整个 outbound 都不可用，
			// 表现是所有节点 health check 全 65535（真机 2026-11-13）。
			"udp": false,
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
	if len(names) == 0 {
		return "", fmt.Errorf("订阅里没有合法节点")
	}

	cfg := map[string]any{
		"mixed-port":        o.MixedPort,
		"allow-lan":         false,
		"mode":              "rule",
		"log-level":         "warning",
		"ipv6":              false,
		"find-process-mode": "off",
		"geodata-mode":      false,
		"unified-delay":     true,
		"tcp-concurrent":    true,
		"proxies":           proxies,
		// 组用 **select**（与电脑版一致）：默认节点 = proxies 第一个，所以把测速
		// 最快的那几个排前面就等于「默认用最快的」；而且只有 select 支持通过
		// controller API 手动切换，测速要逐个试节点，别的组型切不了。
		"proxy-groups": []map[string]any{{
			"name":    group,
			"type":    "select",
			"proxies": names,
		}},
		"rules": buildClashRules(o, group),
	}
	// 控制器：测速要切 select 组（PUT /proxies/{组}），只有 select 支持。
	if o.APIPort > 0 {
		cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", o.APIPort)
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
			// 应用的 DNS（UDP:53）必须被内核接住：我们的 SOCKS 桥只支持 TCP
			// （`udp: false`），UDP:53 直接走节点会**全部失败**，表现就是
			// 「TCP 能通、但所有域名解析不出来 → 网页打不开」。
			"dns-hijack": []string{"any:53"},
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
			"enable":                 true,
			"ipv6":                   false,
			"listen":                 "0.0.0.0:0",
			"enhanced-mode":          "redir-host",
			"use-hosts":              false,
			"default-nameserver":     overseasResolverDNS,
			"nameserver":             overseasResolverDNS,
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
		// nameserver 只用于两类少数场景：DIRECT 规则里的域名、fake-ip-filter
		// 放行的本地域名。它们都不该经节点，所以**不写 respect-rules**。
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
			"nameserver":              overseasResolverDNS,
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
// 裸 UDP 53（不用 DoH）：DoH 在这条网络里是 `tls: handshake failure` /
// `unexpected EOF`（2026-11-28 日志成片出现），而 UDP 53 在电脑版上稳定可用。
var overseasResolverDNS = []string{
	"1.1.1.1",
	"8.8.8.8",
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
	if o.TUNFD <= 0 && policy == "" && strings.TrimSpace(o.RuleText) == "" {
		return []string{"MATCH," + group}
	}
	var out []string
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
		out = append(out, "MATCH,"+group)
	}
	return out
}

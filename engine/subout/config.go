package subout

import (
	"fmt"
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
	BridgeAddr string
	// Proxies 是 Clash 格式的节点定义（来自订阅，字段原样透传）。
	Proxies []map[string]any
	// Group 是策略组名（默认 "订阅出口"）。
	Group string
	// Select 指定默认选中的节点名；空 = 组的第一个。
	Select string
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
	// 用于**桌面上的链路自测**（WARP → 内部 SOCKS → mihomo → 订阅节点 → 外网）。
	// 真机必须给 fd，Kotlin 侧的 StartSubExit 会保证这一点。
	if strings.TrimSpace(o.BridgeAddr) == "" {
		return "", fmt.Errorf("缺少本地 SOCKS5 桥地址")
	}
	if len(o.Proxies) == 0 {
		return "", fmt.Errorf("订阅里没有可用节点")
	}

	group := o.Group
	if group == "" {
		group = "订阅出口"
	}

	proxies := make([]map[string]any, 0, len(o.Proxies)+1)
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

	names := make([]string, 0, len(o.Proxies))
	for _, p := range o.Proxies {
		name, _ := p["name"].(string)
		if name == "" || name == bridgeName {
			continue
		}
		// 关键：节点的出站连接先经本地 SOCKS5 → WARP netstack。
		// 这就是「WARP 前置 → 订阅节点」，与电脑版 openvpn + dialer-proxy 同构。
		p["dialer-proxy"] = bridgeName
		proxies = append(proxies, p)
		names = append(names, name)
	}
	if len(names) == 0 {
		return "", fmt.Errorf("订阅里没有合法节点")
	}

	cfg := map[string]any{
		"mixed-port":       o.MixedPort,
		"allow-lan":        false,
		"mode":             "rule",
		"log-level":        "info",
		"ipv6":             false,
		"find-process-mode": "off",
		"geodata-mode":     false,
		"unified-delay":    true,
		"tcp-concurrent":   true,
		"proxies": proxies,
		// 组用 **select**（与电脑版一致）：默认节点 = proxies 第一个，所以把测速
		// 最快的那几个排前面就等于「默认用最快的」；而且只有 select 支持通过
		// controller API 手动切换，测速要逐个试节点，别的组型切不了。
		"proxy-groups": []map[string]any{{
			"name":    group,
			"type":    "select",
			"proxies": names,
		}},
		"rules": []string{"MATCH," + group},
	}
	// 控制器：测速要切 select 组（PUT /proxies/{组}），只有 select 支持。
	if o.APIPort > 0 {
		cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", o.APIPort)
	}
	// tun 只在给了 fd 时才配（真机）；桌面上做链路自测时只用 mixed-port，
	// 这样「WARP → SOCKS 桥 → mihomo → 节点」这段能脱离 Android 单独验证。
	if o.TUNFD > 0 {
		cfg["tun"] = map[string]any{
			"enable":                true,
			"device":                "xehn-sub",
			"stack":                 "gvisor",
			"mtu":                   mtuOrDefault(o.MTU),
			"file-descriptor":       o.TUNFD,
			// 路由由 VpnService 管，内核不要碰系统路由表。
			"auto-route":            false,
			"auto-detect-interface": false,
			// 应用的 DNS（UDP:53）必须被内核接住：我们的 SOCKS 桥只支持 TCP
			// （`udp: false`），UDP:53 直接走节点会**全部失败**，表现就是
			// 「TCP 能通、但所有域名解析不出来 → 网页打不开」。
			"dns-hijack": []string{"any:53"},
		}
	}
	// 内核 DNS：**上游必须是 TCP**。
	//
	// 为什么（2026-11-13 真机日志）：
	//   · TCP 经节点是通的（`[TCP] ... ` 里有 17 条正常记录）；
	//   · hysteria2（QUIC/UDP）全部 `quic: transport closed` —— 我们的 SOCKS 桥
	//     只支持 TCP，节点侧 UDP 转发不了；
	//   · 所以 `nameserver: 1.1.1.1`（UDP 查询）必然超时，而 `tcp://1.1.1.1`
	//     走的是已经验证可通的那条路。
	// 这些查询会进 tun → MATCH → 节点 → 境外解析，出口与解析器同国，也不泄漏。
	//
	// 没有 tun（桌面自测）时同样需要：客户端拉 HTTP 时要解析域名。
	cfg["dns"] = map[string]any{
		"enable":        true,
		"ipv6":          false,
		"listen":        "0.0.0.0:0",
		"enhanced-mode": "redir-host",
		// **必须用 443 端口的 DoH**，不能用 `tcp://1.1.1.1`（53）。
		//
		// 真机 2026-11-14 00:47：`[DNS Server] Exchange ... failed: context deadline
		// exceeded` 刷满日志，端到端验证报
		// `lookup www.gstatic.com: no such host` —— 因为 TCP 53 经节点基本都被拦，
		// 而哪些节点允许 53 完全不可控。DoH 走 443，是所有节点都会放行的端口。
		// 这些查询会进 tun → MATCH → 节点 → 境外解析，出口与解析器同国，不泄漏。
		"nameserver": []string{"https://1.1.1.1/dns-query", "https://8.8.8.8/dns-query"},
		// **不要 fallback / fallback-filter**：`fallback-filter.geoip: true`
		// 会要求加载 GeoIP 数据库，而 mihomo 在 tun 起来之前就去下载
		// `geoip.metadb`，那条请求走 UDP DNS → 必然超时 →
		// 整个配置解析失败、连接直接失败（真机 2026-11-13 21:51）。
	}
	// **不绑 interface-name**：内核的所有出站都先到本地 SOCKS 桥（127.0.0.1），
	// 绑到 wlan0 会让连回环的那一步直接失败（2026-11-13 真机：所有节点
	// health check 全 65535）。内核不再需要任何直连，也就不需要绑网卡。

	buf, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("生成配置失败: %w", err)
	}
	return string(buf), nil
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

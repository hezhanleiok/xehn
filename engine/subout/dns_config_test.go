package subout

import (
	"strings"
	"testing"

	"github.com/metacubex/mihomo/config"
)

// 订阅模式的 DNS 配置有三条硬要求，缺一条就是「节点全部超时 / 连上了上不了网」。
//
// 2026-11-28 真机 0/63（两份日志）：
//
//	[subout] 测延迟 优选域名-01 失败原因：An error occurred in the delay test
//	…63 个全同；连接时「当前节点不通，换下一个（2/3）」
//
// 根因是节点域名被**国内 DNS** 解析到一个不承载该 SNI 的 Fastly 边缘
// （电脑版实测 119.29.29.29 -> 146.75.113.242 死路、1.1.1.1 -> 151.101.x.x 可用）。
// mihomo 的解析器组是并行取最快，国内 DNS 必然赢，所以「国内兜底」= 必然踩坑。
func TestBuildConfigDNSRouting(t *testing.T) {
	mk := func(tunFD int) string {
		t.Helper()
		yamlText, err := BuildConfig(Options{
			TUNFD:     tunFD,
			MTU:       1280,
			MixedPort: 7890,
			Group:     "订阅出口",
			Proxies: []map[string]any{{
				"name": "jp-1", "type": "trojan", "server": "203.0.113.8",
				"port": 443, "password": "pw", "sni": "example.org",
			}},
		})
		if err != nil {
			t.Fatalf("BuildConfig(TUNFD=%d) 失败: %v", tunFD, err)
		}
		return yamlText
	}

	tun := mk(1)
	// 应用 DNS 必须是境外任播地址 + respect-rules（查询按规则集走节点）。
	// fake-ip 下不需要把 DNS 送进隧道：A/AAAA 根本不发上游查询，剩下的
	// 少数查询（DIRECT 域名 / 本地域名）本来就该直连。
	if strings.Contains(tun, "respect-rules: true") {
		t.Errorf("fake-ip 模式不该再开 respect-rules（会把 DNS 送进不承载 UDP 的节点）：\n%s", tun)
	}
	if strings.Contains(tun, "IP-CIDR,1.1.1.1/32,订阅出口") {
		t.Errorf("fake-ip 模式下不该再把 1.1.1.1 钉到出口组：\n%s", tun)
	}
	// 关键：节点域名解析器里**不能**出现国内 DNS（并行取最快，它一定赢）。
	if strings.Contains(tun, "proxy-server-nameserver:\n    - 223.5.5.5") {
		t.Errorf("tun 模式的 proxy-server-nameserver 混进了国内 DNS（会把节点解析到死边缘）：\n%s", tun)
	}
	// 正式内核必须是 fake-ip：这条订阅的节点不承载 UDP，把 DNS 塞进节点会被
	// 服务端以 `ws closed: 1005` 关掉 —— 表现就是「连接成功但所有网页打不开」。
	// fake-ip 让 App 根本不需要真实 DNS，域名交给出口侧解析。
	if !strings.Contains(tun, "enhanced-mode: fake-ip") {
		t.Errorf("tun 模式不是 fake-ip（DNS 经节点会全挂）：\n%s", tun)
	}
	if !strings.Contains(tun, "fake-ip-range: 198.19.0.1/16") {
		t.Errorf("fake-ip-range 必须避开 tun 的 198.18.0.1/30：\n%s", tun)
	}
	if !strings.Contains(tun, "*.lan") {
		t.Errorf("fake-ip-filter 必须放行本地域名（否则路由器/NAS 打不开）：\n%s", tun)
	}
	// 关键：mihomo 必须真的接受这份 DNS 配置。
	cfg, err := config.Parse([]byte(tun))
	if err != nil {
		t.Fatalf("mihomo 拒绝了这份 DNS 配置: %v\n%s", err, tun)
	}
	if cfg.DNS == nil || len(cfg.DNS.NameServer) == 0 {
		t.Fatalf("DNS 没生效: %#v", cfg.DNS)
	}
	// proxy-server-nameserver 也必须被解析出来（respect-rules 要求它非空）。
	if len(cfg.DNS.ProxyServerNameserver) == 0 {
		t.Error("proxy-server-nameserver 没生效（respect-rules 会直接拒绝启动）")
	}

	noTun := mk(0)
	if strings.Contains(noTun, "223.5.5.5") {
		t.Errorf("临时内核的解析器里不该有国内 DNS（0/63 的根因）：\n%s", noTun)
	}
	// 境外解析器，且**不能**是下发给应用、被 dns-hijack 接住的那两个地址
	// （0.2.99：撞了就会让内核自己拿到 fake-ip，见 dns_hijack_test.go）。
	for _, ip := range overseasResolverDNS {
		if !strings.Contains(noTun, ip) {
			t.Errorf("临时内核必须用境外解析器 %s：\n%s", ip, noTun)
		}
	}
	if _, err := config.Parse([]byte(noTun)); err != nil {
		t.Fatalf("临时内核的配置解析失败: %v", err)
	}
}

// 节点地址选择：**有 IPv4 必选 IPv4**。
//
// 旧代码直接取 ips[0]，真机上把 AAAA 写进了 63 个节点的 server，mihomo 拨号
// 走 IPv4 → `ip version error` → 全线连不上。
func TestPickV4First(t *testing.T) {
	old := hasIPv6
	defer func() { hasIPv6 = old }()

	cases := []struct {
		name  string
		ips   []string
		hasV6 bool
		want  string
	}{
		{"纯 v4", []string{"1.2.3.4"}, false, "1.2.3.4"},
		{"v6 在前也选 v4", []string{"2606:4700::1", "1.2.3.4"}, true, "1.2.3.4"},
		{"只有 v6 且本机有 v6", []string{"2606:4700::1"}, true, "2606:4700::1"},
		{"只有 v6 但本机没 v6", []string{"2606:4700::1"}, false, ""},
		{"空", nil, true, ""},
	}
	for _, c := range cases {
		hasIPv6 = func() bool { return c.hasV6 }
		if got := pickV4First(c.ips); got != c.want {
			t.Errorf("%s: pickV4First(%v)=%q want %q", c.name, c.ips, got, c.want)
		}
	}
}

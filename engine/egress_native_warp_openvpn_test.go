package engine

// WARP 模式原生出口的配置合同测试（0.2.93）。
//
// WARP 模式与订阅模式的关键差别是**没有订阅节点**：前置是 warp-bridge
// （本地 SOCKS，指向本引擎的 WARP netstack）。所以这份配置里：
//
//	proxies:      warp-bridge(socks5) + openvpn-exit(dialer-proxy: warp-bridge) + 备选
//	proxy-groups: 只有出口组（**没有**「订阅节点」组）
//	rules:        MATCH,订阅出口
//
// 这里断言的是「mihomo 真的能解析并构造出这个结构」，而不是字符串包含 ——
// 「订阅节点」组在无节点时若还被渲染出来，mihomo 会以
// `proxy group has no proxies` 拒绝整份配置，表现是「点了连接，日志只有一行
// 配置解析失败」。

import (
	"os"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// warpModeYAML 渲染 WARP 模式（无订阅节点）的原生出口配置。
func warpModeYAML(t *testing.T) (string, *nativeEgressCandidates) {
	t.Helper()
	primary, err := warp.ParseOpenVPNConfig(sampleVPNGateOVPN)
	if err != nil {
		t.Fatalf("解析 .ovpn 失败: %v", err)
	}
	// WARP 前置只支持 TCP，样例本身是 udp —— 这里强制改成 tcp，
	// 模拟「候选里真的有 tcp 节点」的情形。
	primary.Proto = "tcp"
	spec, err := nativeOpenVPNEgress(primary, false)
	if err != nil {
		t.Fatalf("渲染出口失败: %v", err)
	}
	yamlText, err := subout.BuildConfig(subout.Options{
		TUNFD:      99, // 非 0 才会渲染 tun 段（值本身不会被用到，只做解析）
		MTU:        1280,
		MixedPort:  7890,
		APIPort:    19090,
		BridgeAddr: "127.0.0.1:1080",
		// **故意留空**：WARP 模式没有订阅节点
		Proxies: nil,
		Group:   "订阅出口",
		Egress:  spec,
	})
	if err != nil {
		t.Fatalf("BuildConfig 失败: %v", err)
	}
	return yamlText, &nativeEgressCandidates{Spec: spec, NodeIDs: []string{"relay-a"}}
}

// TestWARPModeEgressParsesWithoutNodes 是这一轮最关键的护栏。
func TestWARPModeEgressParsesWithoutNodes(t *testing.T) {
	yamlText, _ := warpModeYAML(t)

	if !strings.Contains(yamlText, "type: socks5") {
		t.Fatalf("WARP 模式配置里没有 warp-bridge 出站:\n%s", yamlText)
	}
	// 无节点时**不能**出现「订阅节点」组：空组会让 mihomo 拒绝整份配置。
	if strings.Contains(yamlText, "name: "+subout.BaseGroupName) {
		t.Fatalf("无节点时不应渲染「订阅节点」组:\n%s", yamlText)
	}

	parsed, err := parseMihomoConfig(yamlText)
	if err != nil {
		t.Fatalf("mihomo 拒绝 WARP 模式的配置: %v\n--- YAML ---\n%s", err, yamlText)
	}
	exit, ok := parsed.Proxies[subout.OpenVPNEgressName]
	if !ok {
		t.Fatal("解析后没有 openvpn-exit")
	}
	if got := exit.Type().String(); got != "OpenVPN" {
		t.Fatalf("openvpn-exit 类型是 %q，期望 OpenVPN", got)
	}
	// **核心断言**：无节点时出口的 dialer-proxy 必须直接指向 warp-bridge，
	// 而不是那个不存在的「订阅节点」组（指过去会解析失败/拨号失败）。
	if got := exit.ProxyInfo().DialerProxy; got != "warp-bridge" {
		t.Fatalf("出口 dialer-proxy = %q，期望 warp-bridge", got)
	}
}

// TestNormalizeOVPNProto 守的是「proto 只有一处归一化」这件事。
//
// 0.2.98 的根因就是两处判断不一致：筛选用 normalizeOVPNProto（认 tcp-client），
// 渲染用自己那套（不认，直接改成 udp）。这里把两处都钉住。
func TestNormalizeOVPNProto(t *testing.T) {
	cases := map[string]string{
		"tcp":          "tcp",
		"tcp-client":   "tcp",
		"TCP":          "tcp",
		"tcp4":         "tcp",
		"tcp6-client":  "tcp",
		"udp":          "udp",
		"udp6":         "udp",
		"":             "udp",
		"  tcp-client": "tcp",
	}
	for in, want := range cases {
		if got := normalizeOVPNProto(in); got != want {
			t.Fatalf("normalizeOVPNProto(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestNativeOpenVPNProxyKeepsTCPClient 是 0.2.98 那条真机 bug 的护栏。
//
// VPN Gate 的 TCP 节点写的是 `proto tcp-client`。渲染器以前把它改成 udp，
// 于是 mihomo 拿 UDP 去连一个只开 TCP 的端口 —— 立刻失败，入站的 retry(10 次)
// 把它包成「每次恰好 5 秒、32 秒窗口一次都没成功」，界面上只有一句 502。
func TestNativeOpenVPNProxyKeepsTCPClient(t *testing.T) {
	base := warp.OpenVPNConfig{
		RemoteHost: "203.0.113.9",
		RemotePort: 1417,
		Dev:        "tun",
		CA:         "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----",
	}
	for _, proto := range []string{"tcp", "tcp-client", "TCP", "tcp6-client"} {
		cfg := base
		cfg.Proto = proto
		got, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUCap)
		if err != nil {
			t.Fatalf("proto=%q: %v", proto, err)
		}
		if got["proto"] != "tcp" {
			t.Fatalf("proto=%q 渲染成 %v，期望 tcp（被错误地改成了 udp）", proto, got["proto"])
		}
	}
	for _, proto := range []string{"udp", "", "udp6"} {
		cfg := base
		cfg.Proto = proto
		got, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUCap)
		if err != nil {
			t.Fatalf("proto=%q: %v", proto, err)
		}
		if got["proto"] != "udp" {
			t.Fatalf("proto=%q 渲染成 %v，期望 udp", proto, got["proto"])
		}
	}
	// 认不出来的协议必须报错，不能静默当成 udp。
	cfg := base
	cfg.Proto = "sctp"
	if _, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUCap); err == nil {
		t.Fatal("未知 proto 应该报错，而不是静默改成 udp")
	}
}

// TestWARPOpenVPNKernelTunIsDuped 守的是 0.2.98 那次闪退。
//
// tombstone：
//
//	SIGABRT fdsan: failed to exchange ownership of file descriptor:
//	fd 171 is owned by ParcelFileDescriptor 0x86742cc, was expected to be unowned
//
// 171 是 Kotlin establish 出来的 tun。把**原始 fd** 交给 mihomo 后，sing-tun
// 在 Shutdown 时直接 close 它；Kotlin 随后关同一个号就是双主 → native abort，
// Java 层 catch 不到，用户看到的是点连接后闪退。
//
// 订阅模式那条路早就 dup 了（warpbackend.go 的 dupTunFD），这条新分支漏了。
// 这里做源码级断言：BuildConfig 必须收到 dup 出来的 fd，而不是原始 fd。
func TestWARPOpenVPNKernelTunIsDuped(t *testing.T) {
	b, rerr := os.ReadFile("egress_native_warp_openvpn.go")
	if rerr != nil {
		t.Fatalf("读 egress_native_warp_openvpn.go 失败: %v", rerr)
	}
	src := string(b)
	if !strings.Contains(src, "dupTunFD(tunFD)") {
		t.Fatal("WARP+OpenVPN 的内核启动没有 dup tun fd：会把 Kotlin 的 fd 交给 sing-tun，Shutdown 时 fdsan abort")
	}
	if !strings.Contains(src, "TUNFD: kernelTunFD") {
		t.Fatal("BuildConfig 收到的不是 dup 后的 fd（kernelTunFD）")
	}
	if strings.Contains(src, "TUNFD: tunFD,") {
		t.Fatal("BuildConfig 又直接用原始 tunFD 了")
	}
	// 失败路径必须把副本关掉，否则每次连接失败都漏一个 fd。
	if !strings.Contains(src, "closeDup()") {
		t.Fatal("dup 出来的副本在失败路径没有关闭，会泄漏 fd")
	}
}

// TestUDPFirstOrder 守「udp 中继优先」这条排序（0.2.103）。
//
// 真机（xhwarp-log-20261202-195723）同一批节点、同一条 WARP 上游：
//
//	节点探测（我们的 OpenVPN 客户端 → WARP → 节点）  JP家宽02 实测 ≈22.5 MB/s
//	出口（mihomo → SOCKS 桥 → WARP → 节点）          出口实测速度 ≈329 KB/s
//
// 三次出口连接全是「3 个 tcp + 0 个 udp」，而历史上测到 100+ 兆的那次是 udp。
// openvpn 走 tcp 传输时是 TCP-over-TCP，吞吐塌到几十分之一。
func TestUDPFirstOrder(t *testing.T) {
	cases := []struct {
		name   string
		in     []string
		want   []int
	}{
		{"全 udp 保持原序", []string{"udp", "udp", "udp"}, []int{0, 1, 2}},
		{"全 tcp 保持原序", []string{"tcp", "tcp"}, []int{0, 1}},
		{"混排：udp 提到前面", []string{"tcp", "udp", "tcp", "udp"}, []int{1, 3, 0, 2}},
		{"tcp-client 算 tcp", []string{"tcp-client", "udp"}, []int{1, 0}},
		{"空协议算 udp", []string{"tcp", ""}, []int{1, 0}},
	}
	for _, c := range cases {
		got := udpFirstOrder(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("%s: 长度 %d，期望 %d", c.name, len(got), len(c.want))
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: 顺序 %v，期望 %v", c.name, got, c.want)
			}
		}
	}
}

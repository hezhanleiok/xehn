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

// TestWARPModeRequiresTCPRelay 守的是 WARP 前置的能力边界：
// warp-bridge 只支持 TCP，udp 传输的 OpenVPN 节点在这里不可用。
func TestWARPModeRequiresTCPRelay(t *testing.T) {
	b := &warpBackend{}
	// 直接验证归一化函数，避免依赖节点缓存。
	cases := map[string]string{
		"tcp":        "tcp",
		"tcp-client": "tcp",
		"udp":        "udp",
		"":           "udp",
	}
	for in, want := range cases {
		if got := normalizeOVPNProto(in); got != want {
			t.Fatalf("normalizeOVPNProto(%q) = %q，期望 %q", in, got, want)
		}
	}
	_ = b
}

package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/warp"
)

// testVPNGateConfig 是一份贴近 VPN Gate 真实输出的配置（末尾那几个字段是
// 服务器随机生成的，这里用短一点的假值 —— 本文件只测「哪些字段进了出站」，
// 不测 PEM 内容）。
func testVPNGateConfig() warp.OpenVPNConfig {
	return warp.OpenVPNConfig{
		RemoteHost:  "160.16.99.1",
		RemotePort:  1194,
		Proto:       "udp",
		Dev:         "tun",
		Cipher:      "AES-128-CBC",
		Auth:        "SHA1",
		CompLZO:     "no",
		CA:          "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n",
		Cert:        "-----BEGIN CERTIFICATE-----\nBBBB\n-----END CERTIFICATE-----\n",
		Key:         "-----BEGIN PRIVATE KEY-----\nCCCC\n-----END PRIVATE KEY-----\n",
		TLSAuth:     "-----BEGIN OpenVPN Static key V1-----\nDDDD\n-----END OpenVPN Static key V1-----\n",
		Ping:        10,
		PingRestart: 60,
	}
}

// TestNativeOpenVPNProxyCarriesEveryField 是本次改造的**合同测试**：
// 上层能解析出来的字段，一个都不能在渲染时丢掉。
//
// 写这条用例的原因：老路径（自研包泵）曾经因为「ping 只声明不执行」让隧道
// 静默死掉整一轮排查。原生出站的好处正是它真执行这些参数 —— 但如果渲染层
// 漏传，好处就一条都拿不到，而现象和"原生不可靠"完全一样，没法分辨。
func TestNativeOpenVPNProxyCarriesEveryField(t *testing.T) {
	out, err := nativeOpenVPNProxy(testVPNGateConfig(), nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault))
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	// mihomo 的 OpenVPNOption proxy tag：这些键名写错就是解析失败。
	want := map[string]any{
		"type":              "openvpn",
		"server":            "160.16.99.1",
		"port":              1194,
		"proto":             "udp",
		"dev":               "tun",
		"cipher":            "AES-128-CBC",
		"auth":              "SHA1",
		"ping":              10,
		"ping-restart":      60,
		"mtu":               nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault),
		"handshake-timeout": nativeOpenVPNHandshakeTimeout,
	}
	for k, v := range want {
		got, ok := out[k]
		if !ok {
			t.Fatalf("出站缺少字段 %q —— 原生能力拿不到", k)
		}
		if got != v {
			t.Fatalf("字段 %q 应为 %v，实际 %v", k, v, got)
		}
	}
	// 内联证书必须原样（不能被 trim 或转义掉换行）。
	for _, k := range []string{"ca", "cert", "key", "tls-auth"} {
		s, _ := out[k].(string)
		if !strings.Contains(s, "-----BEGIN") || !strings.Contains(s, "\n") {
			t.Fatalf("内联块 %q 没有原样保留：%q", k, s)
		}
	}
	// comp-lzo=no 不该写进去（写了反而可能让内核当"要求压缩"处理）。
	if _, ok := out["comp-lzo"]; ok {
		t.Fatalf("comp-lzo=no 不该透传，实际 %v", out["comp-lzo"])
	}
}

// TestNativeOpenVPNProxyFillsMissingKeepalive 确认配置里没有 ping 行时也补上。
//
// VPN Gate 大部分节点带 `ping 10` / `ping-restart 60`，但不能假设全带：
// 移动网络下没有保活，NAT 映射会被回收，隧道在"看起来正常"的状态下死掉。
func TestNativeOpenVPNProxyFillsMissingKeepalive(t *testing.T) {
	cfg := testVPNGateConfig()
	cfg.Ping, cfg.PingRestart = 0, 0
	out, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault))
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if out["ping"] != 10 {
		t.Fatalf("缺省 ping 应为 10，实际 %v", out["ping"])
	}
	if out["ping-restart"] != 60 {
		t.Fatalf("缺省 ping-restart 应为 60，实际 %v", out["ping-restart"])
	}
}

// TestNativeOpenVPNProxyRejectsUnusableConfig 确认坏配置在渲染期就报错，
// 而不是等内核 ApplyConfig 之后"日志全绿、网络不通"。
func TestNativeOpenVPNProxyRejectsUnusableConfig(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*warp.OpenVPNConfig)
		want string
	}{
		{"没有 remote", func(c *warp.OpenVPNConfig) { c.RemoteHost = "" }, "remote"},
		{"没有 ca", func(c *warp.OpenVPNConfig) { c.CA = "" }, "ca"},
		{"dev 不是 tun", func(c *warp.OpenVPNConfig) { c.Dev = "tap" }, "tun"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testVPNGateConfig()
			tc.mut(&cfg)
			if _, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault)); err == nil {
				t.Fatalf("应报错，但成功了")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应提到 %q，实际 %v", tc.want, err)
			}
		})
	}
}

// TestNativeOpenVPNProxyTCPKeepsDefaultMTU 确认 TCP 节点不压 MTU。
//
// 电脑版处理得对：TCP 中继把同样大小的包当**字节流**送，由基础栈自己切段，
// 所以不需要把 MTU 压到嵌套预算里 —— 压了反而白降吞吐。
func TestNativeOpenVPNProxyTCPKeepsDefaultMTU(t *testing.T) {
	cfg := testVPNGateConfig()
	cfg.Proto = "tcp"
	out, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault))
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if _, ok := out["mtu"]; ok {
		t.Fatalf("TCP 节点不该写 mtu，实际 %v", out["mtu"])
	}
}

// TestNativeOpenVPNEgressSetsDirectFlag 确认 direct 开关透传到 EgressSpec。
func TestNativeOpenVPNEgressSetsDirectFlag(t *testing.T) {
	spec, err := nativeOpenVPNEgress(testVPNGateConfig(), true, 0)
	if err != nil {
		t.Fatalf("渲染失败: %v", err)
	}
	if !spec.Direct {
		t.Fatalf("Direct 没透传")
	}
	if spec.Proxy["type"] != "openvpn" {
		t.Fatalf("出站 type 应为 openvpn，实际 %v", spec.Proxy["type"])
	}
}

func TestNativeOpenVPNProxySupportsCertWithoutUsername(t *testing.T) {
	cfg := testVPNGateConfig()
	cfg.Proto = "tcp-client"
	cfg.Cipher = "AES-256-GCM"
	cfg.Auth = "SHA512"
	cfg.TLSAuth = ""
	cfg.Username, cfg.Password = "", ""

	out, err := nativeOpenVPNProxy(cfg, nativeOpenVPNMTUFor(nativeOpenVPNFrontMTUDefault))
	if err != nil {
		t.Fatalf("client-cert openvpn render failed: %v", err)
	}
	if _, hasUser := out["username"]; hasUser {
		t.Fatalf("cert-only config must not inject empty username, got %v", out["username"])
	}
	if out["proto"] != "tcp" || out["cert"] != cfg.Cert || out["key"] != cfg.Key || out["ca"] != cfg.CA {
		t.Fatalf("missing expected cert/key/ca/proto fields in %+v", out)
	}
}

func TestWithSubIPStackAppliesMIPSAndBBRWithoutTouchingWARP(t *testing.T) {
	primary := testVPNGateConfig()
	alt := testVPNGateConfig()
	alt.RemoteHost = "160.16.99.2"
	spec, _, err := nativeOpenVPNEgressWithAlts(
		[]warp.OpenVPNConfig{primary, alt}, []string{"relay-a", "relay-b"}, false, 1280)
	if err != nil {
		t.Fatalf("nativeOpenVPNEgressWithAlts: %v", err)
	}
	if _, has := spec.Proxy["ip-stack"]; has {
		t.Fatalf("默认/WARP 路径不应注入 ip-stack，实际 %v", spec.Proxy["ip-stack"])
	}
	withSubIPStack(spec)
	checkStack := func(label string, p map[string]any) {
		t.Helper()
		st, ok := p["ip-stack"].(map[string]any)
		if !ok {
			t.Fatalf("%s 缺少 ip-stack map: %+v", label, p["ip-stack"])
		}
		if st["mode"] != "mips" || st["congestion-controller"] != "bbr" {
			t.Fatalf("%s ip-stack 异常 = %+v，want mode=mips bbr", label, st)
		}
	}
	checkStack("primary", spec.Proxy)
	alts, _ := spec.Proxy["__alts"].([]map[string]any)
	// 两个 UDP 候选各带一份 MTU=1280 孪生备选：备选 = 首选孪生 + 备选 + 备选孪生。
	if len(alts) != 3 {
		t.Fatalf("备选数 = %d，want 3（含孪生）", len(alts))
	}
	for i, alt := range alts {
		checkStack(fmt.Sprintf("alt[%d]", i), alt)
	}
}

package warp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"

	tc "github.com/Psiphon-Labs/psiphon-tunnel-core/psiphon"
	ovpn "github.com/xhwarp/android-engine/third_party/mihomo/openvpn"
)

// sampleVPNGateConfig 是 VPN Gate 的 .ovpn 形状（内联 ca/cert/key + tls-auth），
// 证书内容是占位符：解析只关心块的位置与字段，不校验 PEM（校验在 clientConfig
// 里，由 mihomo 的 Prepare 做）。
const sampleVPNGateConfig = `client
dev tun
proto tcp
remote 60.103.240.103 1855
resolv-retry infinite
nobind
persist-key
persist-tun
cipher AES-128-CBC
auth SHA1
verb 3
<ca>
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIUfake
-----END CERTIFICATE-----
</ca>
<cert>
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIUfake
-----END CERTIFICATE-----
</cert>
<key>
-----BEGIN PRIVATE KEY-----
MIIBfake
-----END PRIVATE KEY-----
</key>
key-direction 1
<tls-auth>
#
# 2048 bit OpenVPN static key
#
-----BEGIN OpenVPN Static key V1-----
deadbeef
-----END OpenVPN Static key V1-----
</tls-auth>
`

func TestParseOpenVPNConfig(t *testing.T) {
	c, err := ParseOpenVPNConfig(sampleVPNGateConfig)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if c.RemoteHost != "60.103.240.103" || c.RemotePort != 1855 {
		t.Fatalf("remote 解析错误: %s:%d", c.RemoteHost, c.RemotePort)
	}
	if c.Proto != "tcp" {
		t.Fatalf("proto = %q，期望 tcp", c.Proto)
	}
	if c.Cipher != "AES-128-CBC" || c.Auth != "SHA1" {
		t.Fatalf("加密参数解析错误: cipher=%q auth=%q", c.Cipher, c.Auth)
	}
	if c.KeyDirection != "1" {
		t.Fatalf("key-direction = %q", c.KeyDirection)
	}
	if c.CA == "" || c.Cert == "" || c.Key == "" || c.TLSAuth == "" {
		t.Fatalf("内联块缺失: ca=%d cert=%d key=%d tls-auth=%d",
			len(c.CA), len(c.Cert), len(c.Key), len(c.TLSAuth))
	}
}

func TestParseOpenVPNConfigRejectsMissingRemote(t *testing.T) {
	if _, err := ParseOpenVPNConfig("client\ndev tun\n"); err == nil {
		t.Fatal("没有 remote 的配置应当报错")
	}
}

// openVPNTunFromPush 决定建 tun 用的地址。地址取错就是「握手成功但打不开」，
// 所以这里锁住 PushReply 里的第一个 IPv4 ifconfig。
func TestOpenVPNTunFromPush(t *testing.T) {
	p := &ovpn.PushReply{
		Prefixes: []netip.Prefix{
			netip.MustParsePrefix("10.211.1.6/24"),
			netip.MustParsePrefix("fd00::6/64"),
		},
		Routes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/1")},
		DNS:    []netip.Addr{netip.MustParseAddr("10.211.1.1")},
	}
	tun := openVPNTunFromPush(p)
	if tun.Address != "10.211.1.6" || tun.PrefixLen != 24 {
		t.Fatalf("ifconfig = %s/%d，期望 10.211.1.6/24", tun.Address, tun.PrefixLen)
	}
	if len(tun.Routes) != 1 || tun.Routes[0] != "0.0.0.0/1" {
		t.Fatalf("routes = %v", tun.Routes)
	}
	if len(tun.DNS) != 1 || tun.DNS[0] != "10.211.1.1" {
		t.Fatalf("dns = %v", tun.DNS)
	}
	// 1160 不是随手写的：经 WARP 时外层 MSS 是 1240，一个内层包还要套 ~55 字节的
	// OpenVPN 头（长度 2 + opcode 1 + HMAC 20 + IV 16 + CBC 填充），1400 会被拆成
	// 两段，包量和加密次数接近翻倍。
	if tun.MTU != 1160 {
		t.Fatalf("MTU = %d，期望 1160（外层 MSS 1240 - OpenVPN 头 ~55）", tun.MTU)
	}
}

func TestFetchMetaErrRejectsHTTPNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/403" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html>forbidden</html>"))
			return
		}
		_, _ = w.Write([]byte("ip=203.0.113.9\nloc=KR\n"))
	}))
	defer srv.Close()

	if _, err := fetchMetaErr(context.Background(), srv.Client(), srv.URL+"/403"); err == nil {
		t.Fatal("fetchMetaErr must reject HTTP 403 error pages")
	}
	body, err := fetchMetaErr(context.Background(), srv.Client(), srv.URL+"/ok")
	if err != nil {
		t.Fatalf("fetchMetaErr failed on 200: %v", err)
	}
	ip, cc := parseExitIPCountry(body)
	if ip != "203.0.113.9" || cc != "KR" {
		t.Fatalf("parseExitIPCountry = (%q, %q)", ip, cc)
	}
}

func TestParseExitIPCountryFormats(t *testing.T) {
	if ip, cc := parseExitIPCountry(`{"clientIp":"198.51.100.1","country":"SG"}`); ip != "198.51.100.1" || cc != "SG" {
		t.Fatalf("meta json failed: %q %q", ip, cc)
	}
	if ip, _ := parseExitIPCountry(`{"ip":"198.51.100.2"}`); ip != "198.51.100.2" {
		t.Fatalf("ipify json failed: %q", ip)
	}
	if ip, cc := parseExitIPCountry("<html>no ip here</html>"); ip != "" || cc != "" {
		t.Fatalf("expected empty on html error body, got %q %q", ip, cc)
	}
}

func TestBuildPsiphonConfigLoadsCleanly(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Fatalf("read client.config: %v", err)
	}
	out, err := buildPsiphonConfigWithMode(string(raw), 0, t.TempDir(), "socks5://127.0.0.1:1080", "1.1.1.1", "SG", true, true)
	if err != nil {
		t.Fatalf("buildPsiphonConfigWithMode: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, _ := parsed["EnableUpgradeDownload"].(bool); v {
		t.Fatal("expected EnableUpgradeDownload=false")
	}
	if _, err := tc.LoadConfig([]byte(out)); err != nil {
		t.Fatalf("psiphon LoadConfig rejected modified config: %v", err)
	}
}

// TestUpstreamProxyDisablesTactics 守住「订阅前置必须关 tactics」这条修复。
//
// 2026-11-28 真机根因：配了 UpstreamProxyURL 之后 tactics 下发的
// InitialLimitTunnelProtocols 是 INPROXY-WEBRTC-* 一族，而 tunnel-core 的
// TunnelProtocolSupportsUpstreamProxy 恰好把这一族全部剔掉 —— 候选从 410
// 掉到 14 再全部被 SkipServerEntry，日志就是「1m0s 内没有建立隧道」。
func TestUpstreamProxyDisablesTactics(t *testing.T) {
	raw, err := os.ReadFile("../../app/src/main/assets/psiphon/client.config")
	if err != nil {
		t.Fatalf("read client.config: %v", err)
	}
	out, err := buildPsiphonConfigTactics(string(raw), 0, t.TempDir(),
		"socks5://127.0.0.1:42015", "1.1.1.1", "JP", true)
	if err != nil {
		t.Fatalf("buildPsiphonConfigTactics: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, _ := parsed["DisableTactics"].(bool); !v {
		t.Fatal("订阅前置（有 UpstreamProxyURL）必须 DisableTactics=true，否则协议族会被裁成 INPROXY-WEBRTC-*")
	}
	protos, _ := parsed["LimitTunnelProtocols"].([]any)
	if len(protos) == 0 {
		t.Fatal("订阅前置必须显式给出支持上游代理的协议族")
	}
	for _, p := range protos {
		s, _ := p.(string)
		if strings.HasPrefix(s, "INPROXY") {
			t.Fatalf("协议族里不能有 in-proxy 协议（不支持上游代理）：%s", s)
		}
		if strings.Contains(s, "QUIC") || strings.Contains(s, "CONJURE") {
			t.Fatalf("协议族里不能有 UDP 族协议（上游代理只做 TCP）：%s", s)
		}
	}
	// 配置必须仍能被 tunnel-core 接受（写错字段名会在这里暴露）。
	if _, err := tc.LoadConfig([]byte(out)); err != nil {
		t.Fatalf("psiphon LoadConfig rejected config: %v", err)
	}

	// WARP 前置（suppressTactics=false）不能被误伤：那边 tactics 是能用的。
	out2, err := buildPsiphonConfigTactics(string(raw), 0, t.TempDir(),
		"socks5://127.0.0.1:37725", "1.1.1.1", "JP", false)
	if err != nil {
		t.Fatalf("buildPsiphonConfigTactics(warp): %v", err)
	}
	var parsed2 map[string]any
	if err := json.Unmarshal([]byte(out2), &parsed2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, _ := parsed2["DisableTactics"].(bool); v {
		t.Fatal("WARP 前置不应关闭 tactics（那条路上 tactics 正常，关掉会丢参数）")
	}
}

func TestNormalizeOpenVPNProtoAndParseClientVariants(t *testing.T) {
	cases := map[string]string{
		"tcp":         ovpn.ProtoTCP,
		"tcp-client":  ovpn.ProtoTCP,
		"TCP4-CLIENT": ovpn.ProtoTCP,
		"tcp6":        ovpn.ProtoTCP,
		"udp":         ovpn.ProtoUDP,
		"udp4":        ovpn.ProtoUDP,
		"udp6":        ovpn.ProtoUDP,
		"":            ovpn.ProtoUDP,
	}
	for in, want := range cases {
		if got := NormalizeOpenVPNProto(in); got != want {
			t.Fatalf("NormalizeOpenVPNProto(%q) = %q, want %q", in, got, want)
		}
		raw := strings.Replace(sampleVPNGateConfig, "proto tcp", "proto "+in, 1)
		if in == "" {
			raw = strings.Replace(sampleVPNGateConfig, "proto tcp\n", "", 1)
		}
		cfg, err := ParseOpenVPNConfig(raw)
		if err != nil {
			t.Fatalf("ParseOpenVPNConfig(%q) err: %v", in, err)
		}
		if cfg.Proto != want {
			t.Fatalf("ParseOpenVPNConfig(%q).Proto = %q, want %q", in, cfg.Proto, want)
		}
	}
}

func TestProbeResultForSpeedDoesNotFailZeroBpsAfterHandshake(t *testing.T) {
	dur, bps, stage, err := probeResultForSpeed(1234, 0, "首字节超时")
	if err != nil {
		t.Fatalf("握手成功但测不出速度不应返回 error（会误拉黑节点），got %v", err)
	}
	if dur != 1234 || bps != 0 || stage != "首字节超时" {
		t.Fatalf("unexpected probeResultForSpeed: dur=%v bps=%d stage=%q", dur, bps, stage)
	}
	dur, bps, stage, err = probeResultForSpeed(500, 0, "")
	if err != nil || dur != 500 || bps != 0 || stage == "" {
		t.Fatalf("empty stage fallback broken: dur=%v bps=%d stage=%q err=%v", dur, bps, stage, err)
	}
	dur, bps, stage, err = probeResultForSpeed(500, 256000, "")
	if err != nil || dur != 500 || bps != 256000 || stage != "" {
		t.Fatalf("positive speed result broken: dur=%v bps=%d stage=%q err=%v", dur, bps, stage, err)
	}
}

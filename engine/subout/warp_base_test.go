package subout

// WARP 前置渲染成内核 wireguard 出站的护栏（0.2.104）。
//
// 这是电脑版的结构：一个进程里两条出站，openvpn 的 dialer-proxy 直接指向
// wireguard。手机端以前多一跳「本地 SOCKS5 → 本引擎 netstack」，真机实测
// 同一节点差 68 倍（22.5 MB/s vs 329 KB/s）。
//
// 这里守两件事：
//  1. 渲染出来的字段名是这份内核认的（写错是**解析期**失败，内核根本起不来）；
//  2. 出口的 dialer-proxy 指向 warp-base，而不是 warp-bridge。

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func warpBaseFixture() *WARPBase {
	return &WARPBase{
		PrivateKey:    "yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=",
		PeerPublicKey: "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo=",
		Address4:      "172.16.0.2",
		Address6:      "2606:4700:110:8a36:df92:102a:9602:fa18",
		Endpoint:      "8.6.112.105:2408",
		MTU:           1280,
		Jc:            6,
		Jmin:          10,
		Jmax:          50,
		I1:            "<r 2><b 0x8580>",
	}
}

func TestWARPBaseRendersKernelOutbound(t *testing.T) {
	yamlText, err := BuildConfig(Options{
		TUNFD:     1, // 只要渲染出 tun 段，不真的建接口
		MTU:       1280,
		MixedPort: freePort(),
		APIPort:   freePort(),
		DNSPort:   freePort(),
		Group:     "订阅出口",
		Egress: &EgressSpec{Proxy: map[string]any{
			"type": "openvpn", "server": "203.0.113.9", "port": 1194,
			"proto": "udp", "dev": "tun", "udp": true,
			"ca":       selfSignedPEM(t),
			"username": "vpn", "password": "vpn",
		}},
		WARPBase: warpBaseFixture(),
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}

	// 1) 渲染出的是 wireguard 出站，不是 socks5 桥。
	if !strings.Contains(yamlText, "type: wireguard") {
		t.Fatalf("没有渲染 wireguard 出站：\n%s", yamlText)
	}
	if strings.Contains(yamlText, "type: socks5") {
		t.Fatalf("有 WARPBase 时不该再渲染 SOCKS 桥：\n%s", yamlText)
	}
	// 2) 关键字段一个都不能少。
	for _, want := range []string{
		"name: warp-base",
		"private-key:",
		"public-key:",
		"allowed-ips:",
		"persistent-keepalive:",
		"amnezia-wg-option:",
		"server: 8.6.112.105",
	} {
		if !strings.Contains(yamlText, want) {
			t.Fatalf("配置里缺少 %q：\n%s", want, yamlText)
		}
	}
	// 3) 出口的 dialer-proxy 必须指向 warp-base。
	if !strings.Contains(yamlText, "dialer-proxy: warp-base") {
		t.Fatalf("出口的 dialer-proxy 没指向 warp-base：\n%s", yamlText)
	}
	if strings.Contains(yamlText, "dialer-proxy: warp-bridge") {
		t.Fatalf("出口仍然指向了 SOCKS 桥：\n%s", yamlText)
	}
	// persistent-keepalive 必须在 wireguard 出站顶层，而不是塞进 peers[] 里（否则 mihomo WireGuardOption 读不到）。
	var parsed struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(yamlText), &parsed); err != nil || len(parsed.Proxies) == 0 {
		t.Fatalf("yaml unmarshal failed: %v", err)
	}
	wb := parsed.Proxies[0]
	if ka, _ := wb["persistent-keepalive"].(int); ka != 25 {
		t.Fatalf("顶层 persistent-keepalive = %v，期望 25", wb["persistent-keepalive"])
	}
	if peers, ok := wb["peers"].([]any); ok && len(peers) > 0 {
		if p0, ok := peers[0].(map[string]any); ok {
			if _, dup := p0["persistent-keepalive"]; dup {
				t.Fatalf("persistent-keepalive 不应放在 peers[0] 里：%v", p0)
			}
		}
	}

	// 4) 内核真的能解析这份配置（字段名/类型错都会在这里失败）。
	if err := Start(yamlText); err != nil {
		t.Fatalf("内核不接受这份配置: %v", err)
	}
	Stop()
}

func TestWARPBaseAbsentFallsBackToBridge(t *testing.T) {
	// 没有账号参数时必须回落到 SOCKS 桥 —— 那条路是通的，只是慢，
	// 不该因为「拿不到账号」让整次连接失败。
	yamlText, err := BuildConfig(Options{
		TUNFD:      1,
		MTU:        1280,
		MixedPort:  freePort(),
		APIPort:    freePort(),
		DNSPort:    freePort(),
		Group:      "订阅出口",
		BridgeAddr: "127.0.0.1:12345",
		BridgeUDP:  true,
		Egress: &EgressSpec{Proxy: map[string]any{
			"type": "openvpn", "server": "203.0.113.9", "port": 1194,
			"proto": "udp", "dev": "tun", "udp": true,
			"ca":       selfSignedPEM(t),
			"username": "vpn", "password": "vpn",
		}},
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if !strings.Contains(yamlText, "type: socks5") {
		t.Fatalf("没有 WARPBase 时应该回落 SOCKS 桥：\n%s", yamlText)
	}
	if !strings.Contains(yamlText, "dialer-proxy: warp-bridge") {
		t.Fatalf("出口没有指向 SOCKS 桥：\n%s", yamlText)
	}
}

// selfSignedPEM 造一份自签证书：openvpn 出站要求有 ca（或 cert+key），
// 否则 NewOpenVPN 直接拒绝。测试只关心「字段能不能解析」，不校验证书链。
func selfSignedPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "xehn-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签证书失败: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

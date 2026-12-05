package engine

// 让 mihomo 自己解析我们渲染出来的配置（0.2.92）。
//
// 前面两组用例（egress_native_openvpn_test.go / subout/config_egress_test.go）
// 断言的是「map 里有这个键」「YAML 里有这个值」—— 那是同一份代码自证同一件事，
// 只要两边一起写错就永远绿。真机上「配置解析失败」是最常见的失败模式，而
// subout.Start 拿到的是**解析错误字符串**，没有堆栈、没有行号，只能靠猜。
//
// 所以这里把整条链路串起来跑一遍：
//
//	真实 .ovpn 文本 → warp.ParseOpenVPNConfig → nativeOpenVPNEgress
//	    → subout.BuildConfig（YAML）→ config.Parse（mihomo 自己的解析器）
//	    → 断言 runtime 视图里的字段
//
// 断言对象全部来自 `*config.Config`（解析结果），不是我们写进去的 map。

import (
	"strings"
	"testing"

	"github.com/metacubex/mihomo/config"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// parseMihomoConfig 用 mihomo 自己的解析器读一份 YAML。
//
// 只做 Parse（纯解析，不起内核、不监听端口、不碰 tun），所以可以放心在
// 单元测试里跑。解析失败的字符串就是真机上 `配置解析失败: ...` 的内容。
func parseMihomoConfig(yamlText string) (*config.Config, error) {
	return config.Parse([]byte(yamlText))
}

// sampleVPNGateOVPN 是 VPN Gate 真实 .ovpn 的裁剪版：保留了内置出站会走到的
// 每一条指令（含内联 PEM 块），只把正文换成**长度合法**的最小样例 ——
// 解析器会真的校验密钥字节数（tls-auth 必须 256 字节，否则
// `parse tls-auth key: invalid static key length`），所以不能随便填。
var sampleVPNGateOVPN = `
client
dev tun
proto udp
remote 219.100.37.117 1194
resolv-retry infinite
nobind
persist-key
persist-tun
cipher AES-128-CBC
auth SHA1
verb 3
ping 10
ping-restart 60

<ca>
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIJAO0q1 example
-----END CERTIFICATE-----
</ca>

<cert>
-----BEGIN CERTIFICATE-----
MIIBszCCAVmgAwIBAgIJAO0q2 example
-----END CERTIFICATE-----
</cert>

<key>
-----BEGIN PRIVATE KEY-----
MIIBszCCAVmgAwIBAgIJAO0q3 example
-----END PRIVATE KEY-----
</key>

key-direction 1
<tls-auth>
#
# 2048 bit OpenVPN static key
#
-----BEGIN OpenVPN Static key V1-----
` + sampleTLSKeyHex + `
-----END OpenVPN Static key V1-----
</tls-auth>
`

// sampleTLSKeyHex 是 256 字节（32 行 × 16 个十六进制字符）的合法静态密钥。
var sampleTLSKeyHex = strings.Repeat(
	"0123456789abcdef\n", 32)

// nativeEgressYAML 走完「.ovpn → EgressSpec → YAML」全程，返回渲染结果。
func nativeEgressYAML(t *testing.T, ovpnText string, direct bool) string {
	t.Helper()
	cfg, err := warp.ParseOpenVPNConfig(ovpnText)
	if err != nil {
		t.Fatalf("解析 .ovpn 失败: %v", err)
	}
	if cfg.RemoteHost == "" {
		t.Fatal("样例 .ovpn 没解析出 remote，样例本身有问题")
	}
	spec, err := nativeOpenVPNEgress(cfg, direct, 0)
	if err != nil {
		t.Fatalf("渲染原生出站失败: %v", err)
	}
	yamlText, err := subout.BuildConfig(subout.Options{
		Proxies: []map[string]any{
			// 节点必须是**完整可解析**的：mihomo 会逐个校验（缺 uuid 就报
			// `proxy 0: '' has unset fields: uuid`），一个坏节点会让整份配置
			// 解析失败，看起来像「出口配置写错了」。
			{
				"name": "香港 01", "type": "vless", "server": "hk01.example.com",
				"port": 443, "uuid": "11111111-1111-1111-1111-111111111111",
				"network": "ws", "tls": true, "udp": true,
				"ws-opts": map[string]any{"path": "/", "headers": map[string]any{"Host": "hk01.example.com"}},
			},
			{
				"name": "日本 01", "type": "vless", "server": "jp01.example.com",
				"port": 443, "uuid": "22222222-2222-2222-2222-222222222222",
				"network": "ws", "tls": true, "udp": true,
				"ws-opts": map[string]any{"path": "/", "headers": map[string]any{"Host": "jp01.example.com"}},
			},
		},
		MixedPort: 7890,
		APIPort:   19090,
		TUNFD:     0, // 桌面解析：不给 fd，跳过 tun 段
		MTU:       1280,
		Egress:    spec,
	})
	if err != nil {
		t.Fatalf("BuildConfig 失败: %v", err)
	}
	return yamlText
}

// TestNativeEgressConfigParsesFully 让 mihomo 解析完整配置。
//
// 如果字段名写错（比如把 `comp-lzo` 写成 `compLZO`、把 `key-direction` 写成
// `keyDirection`），config.Parse 会报 `unsupported proxy: ...` 或者代理构造
// 失败 —— 这一步在手机上表现为「点了连接，日志只有一行『配置解析失败』」。
func TestNativeEgressConfigParsesFully(t *testing.T) {
	yamlText := nativeEgressYAML(t, sampleVPNGateOVPN, false)
	if !strings.Contains(yamlText, "type: openvpn") {
		t.Fatalf("渲染结果里没有 openvpn 出站:\n%s", yamlText)
	}

	parsed, err := parseMihomoConfig(yamlText)
	if err != nil {
		t.Fatalf("mihomo 拒绝了我们渲染的配置: %v\n--- YAML ---\n%s", err, yamlText)
	}

	// 断言解析后的运行时视图（不是 YAML 文本）。
	proxies := parsed.Proxies
	if _, ok := proxies[subout.OpenVPNEgressName]; !ok {
		names := make([]string, 0, len(proxies))
		for n := range proxies {
			names = append(names, n)
		}
		t.Fatalf("解析后的 proxies 里没有 %q，实际有 %v", subout.OpenVPNEgressName, names)
	}
	// 关键：解析器真的把这个出站构造出来了（Type 必须是 OpenVPN）。
	if got := proxies[subout.OpenVPNEgressName].Type().String(); got != "OpenVPN" {
		t.Fatalf("%s 的类型是 %q，期望 OpenVPN（说明字段解析跑到了别的出站）",
			subout.OpenVPNEgressName, got)
	}
	// 前置必须指到组名，且这个组也得能构造出来。
	if got := proxies[subout.OpenVPNEgressName].ProxyInfo().DialerProxy; got != subout.BaseGroupName {
		t.Fatalf("%s 的 dialer-proxy = %q，期望 %q", subout.OpenVPNEgressName, got, subout.BaseGroupName)
	}
	if _, ok := proxies[subout.BaseGroupName]; !ok {
		t.Fatalf("前置组 %q 没被构造出来", subout.BaseGroupName)
	}
}

// TestNativeEgressConfigParsesDirect 覆盖排障用的直连变体。
func TestNativeEgressConfigParsesDirect(t *testing.T) {
	yamlText := nativeEgressYAML(t, sampleVPNGateOVPN, true)
	parsed, err := parseMihomoConfig(yamlText)
	if err != nil {
		t.Fatalf("直连变体被 mihomo 拒绝: %v\n--- YAML ---\n%s", err, yamlText)
	}
	if got := parsed.Proxies[subout.OpenVPNEgressName].ProxyInfo().DialerProxy; got != "" {
		t.Fatalf("直连变体的 dialer-proxy 应为空，实际 %q", got)
	}
}

// TestNativeEgressNoTAPConfiguration 回归护栏：dev tap 的配置必须被我们拦掉，
// 而不是渲染出来让 mihomo 在 ValidateInstallScriptSubset 里报错。
//
// 真机上这个错误发生在 ApplyConfig 内部（void），用户只看到「连不上」。
func TestNativeEgressNoTAPConfiguration(t *testing.T) {
	ovpnText := strings.Replace(sampleVPNGateOVPN, "dev tun", "dev tap0", 1)
	cfg, err := warp.ParseOpenVPNConfig(ovpnText)
	if err != nil {
		t.Fatalf("解析 .ovpn 失败: %v", err)
	}
	if _, err := nativeOpenVPNEgress(cfg, false, 0); err == nil {
		t.Fatal("dev=tap0 的配置应被拒绝，实际通过了")
	}
}

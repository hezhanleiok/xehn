package subout

import (
	"strings"
	"testing"

	"github.com/metacubex/mihomo/config"
)

// TestBuildConfigParses 用真实节点形态的配置走一遍 mihomo 的解析器。
//
// 存在的意义（2026-11-13 真机）：`dns.fallback-filter.geoip: true` 会让 mihomo
// 在 tun 起来之前下载 geoip.metadb，那条请求走 UDP DNS 必然超时，于是整个配置
// 解析失败、连接直接失败 —— 这种错误在手机上试一次要两分钟，在单测里 0.1 秒。
// 以后凡是改 BuildConfig 的 YAML，都先过这个测试。
func TestBuildConfigParses(t *testing.T) {
	yamlText, err := BuildConfig(Options{
		TUNFD:      1,
		MTU:        1280,
		MixedPort:  7890,
		BridgeAddr: "127.0.0.1:7891",
		Group:      "订阅出口",
		Proxies: []map[string]any{
			{
				"name": "jp-1", "type": "vless", "server": "203.0.113.7", "port": 443,
				"uuid": "11111111-2222-3333-4444-555555555555", "tls": true,
				"servername": "example.com", "network": "ws",
				"ws-opts": map[string]any{"path": "/x", "headers": map[string]any{"Host": "example.com"}},
			},
			{
				"name": "jp-2", "type": "trojan", "server": "203.0.113.8", "port": 443,
				"password": "pw", "sni": "example.org",
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildConfig 失败: %v", err)
	}
	if _, err := config.Parse([]byte(yamlText)); err != nil {
		t.Fatalf("mihomo 解析配置失败（这类错误在手机上表现为「订阅出口失败：配置解析失败」）:\n%v\n\n--- 配置 ---\n%s", err, yamlText)
	}
}

// TestBuildConfigRejectsEmpty 保证缺关键参数时明确报错，而不是生成一份坏配置。
func TestBuildConfigRejectsEmpty(t *testing.T) {
	if _, err := BuildConfig(Options{MixedPort: 7890, BridgeAddr: "127.0.0.1:1"}); err == nil {
		t.Fatal("没有 tun fd 时应当报错")
	}
	if _, err := BuildConfig(Options{TUNFD: 1, BridgeAddr: "127.0.0.1:1"}); err == nil {
		t.Fatal("没有 mixed-port 时应当报错")
	}
	if _, err := BuildConfig(Options{TUNFD: 1, MixedPort: 7890, BridgeAddr: "127.0.0.1:1"}); err == nil {
		t.Fatal("没有节点时应当报错")
	}
}

func TestBuildConfigSplitRules(t *testing.T) {
	baseProxies := []map[string]any{{
		"name": "hk-1", "type": "trojan", "server": "203.0.113.8", "port": 443, "password": "pw",
	}}
	// bypass-cn emits CN CIDRs + custom rules + MATCH,group
	cnYAML, err := BuildConfig(Options{
		TUNFD:      1,
		MixedPort:  7890,
		Group:      "订阅出口",
		Proxies:    baseProxies,
		RulePolicy: "bypass-cn",
		RuleText:   "direct,example.org\nproxy,8.8.8.8\n",
		CNCIDRs:    []string{"1.2.0.0/16"},
		CNDomains:  []string{"qq.com"},
	})
	if err != nil {
		t.Fatalf("bypass-cn BuildConfig failed: %v", err)
	}
	if _, err := config.Parse([]byte(cnYAML)); err != nil {
		t.Fatalf("bypass-cn mihomo parse failed: %v\n%s", err, cnYAML)
	}
	for _, want := range []string{"DOMAIN-SUFFIX,example.org,DIRECT", "IP-CIDR,8.8.8.8/32,订阅出口,no-resolve", "IP-CIDR,1.2.0.0/16,DIRECT,no-resolve", "MATCH,订阅出口"} {
		if !strings.Contains(cnYAML, want) {
			t.Fatalf("expected rule %q in config:\n%s", want, cnYAML)
		}
	}

	// blacklist ends with MATCH,DIRECT
	blYAML, err := BuildConfig(Options{
		TUNFD:      1,
		MixedPort:  7890,
		Group:      "订阅出口",
		Proxies:    baseProxies,
		RulePolicy: "blacklist",
		RuleText:   "proxy,blocked.example\n",
	})
	if err != nil {
		t.Fatalf("blacklist BuildConfig failed: %v", err)
	}
	if _, err := config.Parse([]byte(blYAML)); err != nil {
		t.Fatalf("blacklist mihomo parse failed: %v\n%s", err, blYAML)
	}
	if !strings.Contains(blYAML, "DOMAIN-SUFFIX,blocked.example,订阅出口") || !strings.Contains(blYAML, "MATCH,DIRECT") {
		t.Fatalf("unexpected blacklist rules:\n%s", blYAML)
	}
}

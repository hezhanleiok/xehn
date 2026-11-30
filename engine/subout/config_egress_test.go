package subout

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// parseEgress renders a config with an egress and decodes it back, so an
// assertion can look at the same structure mihomo will.
func parseEgress(t *testing.T, o Options) map[string]any {
	t.Helper()
	text, err := BuildConfig(o)
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("渲染出来的 YAML 解析不回去: %v\n%s", err, text)
	}
	return doc
}

// testNodes 是两个最小节点，只保 BuildConfig 会读到 name 的部分。
func testNodes() []map[string]any {
	return []map[string]any{
		{"name": "HK-1", "type": "vless", "server": "a.example", "port": 443},
		{"name": "JP-2", "type": "trojan", "server": "b.example", "port": 443},
	}
}

// testEgress 是上层会传给 EgressSpec 的形状。
func testEgress() *EgressSpec {
	return &EgressSpec{Proxy: map[string]any{
		"name":              "whatever-the-caller-put", // 必须被本包改写
		"type":              "openvpn",
		"server":            "160.16.99.1",
		"port":              1194,
		"proto":             "udp",
		"cipher":            "AES-128-CBC",
		"auth":              "SHA1",
		"ping":              10,
		"ping-restart":      60,
		"handshake-timeout": 30,
		"dialer-proxy":      "上层不该自己填，本包会覆盖",
	}}
}

// TestBuildConfigEgressChainsBehindNodeGroup 是本次改造的核心断言。
//
// 它钉死三件事，任何一条写错都会让流量**绕过出口**或者**配置解析失败**：
//  1. 出站名被改写成 openvpnEgressName（配置里的唯一契约）；
//  2. 出站的 dialer-proxy 指向「订阅节点」组（= 出口经节点拨出，不暴露真实 IP）；
//  3. 「订阅出口」组里只有出口 —— 有节点成员的话用户会切到节点，绕过出口。
func TestBuildConfigEgressChainsBehindNodeGroup(t *testing.T) {
	doc := parseEgress(t, Options{
		TUNFD:     42,
		MixedPort: 17890,
		APIPort:   17891,
		MTU:       1280,
		Proxies:   testNodes(),
		Group:     "订阅出口",
		Egress:    testEgress(),
	})

	// 1. 出站名与透传字段。
	exit := findProxy(t, doc, openvpnEgressName)
	if got := exit["type"]; got != "openvpn" {
		t.Fatalf("出口 type 应为 openvpn，实际 %v", got)
	}
	if got := exit["server"]; got != "160.16.99.1" {
		t.Fatalf("出口 server 没透传：%v", got)
	}
	for _, k := range []string{"ping", "ping-restart", "handshake-timeout", "cipher", "auth", "proto"} {
		if _, ok := exit[k]; !ok {
			t.Fatalf("出口缺少字段 %q（保活/握手参数必须原样透传给原生出站）", k)
		}
	}

	// 2. dialer-proxy 必须指向节点组。
	if got := exit["dialer-proxy"]; got != baseGroupName {
		t.Fatalf("出口的 dialer-proxy 应为 %q，实际 %v —— 不串节点就等于绕过订阅、暴露真实 IP",
			baseGroupName, got)
	}

	// 3. 组结构。
	groups := groupMap(doc)
	base, ok := groups[baseGroupName]
	if !ok {
		t.Fatalf("缺少节点组 %q（出口的载体），实际有 %v", baseGroupName, keysOf(groups))
	}
	if got := base["proxies"]; len(got.([]any)) != 2 {
		t.Fatalf("节点组应含 2 个节点，实际 %v", got)
	}
	exitGroup, ok := groups["订阅出口"]
	if !ok {
		t.Fatalf("缺少出口组，实际有 %v", keysOf(groups))
	}
	members := exitGroup["proxies"].([]any)
	if len(members) != 1 || members[0] != openvpnEgressName {
		t.Fatalf("出口组必须只含出口 %q，实际 %v（含节点会让用户切到节点、绕过出口）",
			openvpnEgressName, members)
	}

	// 4. 规则仍落到出口组。
	rules, _ := doc["rules"].([]any)
	if len(rules) == 0 || !strings.Contains(asString(rules[len(rules)-1]), "订阅出口") {
		t.Fatalf("兜底规则没有指向出口组：%v", rules)
	}
}

// TestBuildConfigEgressDirectSkipsDialerProxy 覆盖「出口直连」的排障模式。
func TestBuildConfigEgressDirectSkipsDialerProxy(t *testing.T) {
	e := testEgress()
	e.Direct = true
	doc := parseEgress(t, Options{
		TUNFD: 42, MixedPort: 17890, MTU: 1280,
		Proxies: testNodes(), Group: "订阅出口", Egress: e,
	})
	exit := findProxy(t, doc, openvpnEgressName)
	if _, ok := exit["dialer-proxy"]; ok {
		t.Fatalf("Direct 出口不该有 dialer-proxy，实际 %v", exit["dialer-proxy"])
	}
}

// TestBuildConfigWithoutEgressKeepsLegacyShape 是**回归护栏**。
//
// 没有出口时必须与 0.2.91 完全一致：只有一组、成员是全部节点。这条用例挂了
// 说明改动波及了纯节点订阅模式 —— 那是用户天天在用的路径。
func TestBuildConfigWithoutEgressKeepsLegacyShape(t *testing.T) {
	doc := parseEgress(t, Options{
		TUNFD: 42, MixedPort: 17890, MTU: 1280,
		Proxies: testNodes(), Group: "订阅出口",
	})
	groups := groupMap(doc)
	if len(groups) != 1 {
		t.Fatalf("纯节点模式应只有 1 个组，实际 %v", keysOf(groups))
	}
	g, ok := groups["订阅出口"]
	if !ok {
		t.Fatalf("缺少组「订阅出口」，实际 %v", keysOf(groups))
	}
	if n := len(g["proxies"].([]any)); n != 2 {
		t.Fatalf("组里应有 2 个节点，实际 %d", n)
	}
	// 也不该凭空多出一条 openvpn 出站。
	for _, p := range doc["proxies"].([]any) {
		if m, _ := p.(map[string]any); m["type"] == "openvpn" {
			t.Fatalf("纯节点模式不该渲染 openvpn 出站")
		}
	}
}

// TestBuildConfigEgressIgnoresEngineInternalKeys 确认 __ 前缀标记不会漏进 YAML。
func TestBuildConfigEgressIgnoresEngineInternalKeys(t *testing.T) {
	e := testEgress()
	e.Proxy["__node"] = "kr-1"
	e.Proxy["__subname"] = "某某订阅"
	doc := parseEgress(t, Options{
		TUNFD: 42, MixedPort: 17890, MTU: 1280,
		Proxies: testNodes(), Group: "订阅出口", Egress: e,
	})
	exit := findProxy(t, doc, openvpnEgressName)
	for k := range exit {
		if strings.HasPrefix(k, "__") {
			t.Fatalf("内部标记 %q 漏进了出站定义", k)
		}
	}
}

// findProxy 按名字取一个出站。
func findProxy(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	list, _ := doc["proxies"].([]any)
	for _, p := range list {
		m, _ := p.(map[string]any)
		if m["name"] == name {
			return m
		}
	}
	t.Fatalf("找不到出站 %q（实际有 %v）", name, proxyNames(doc))
	return nil
}

// groupMap 把 proxy-groups 转成「名字 → 组」。
func groupMap(doc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := doc["proxy-groups"].([]any)
	for _, g := range list {
		m, _ := g.(map[string]any)
		if n, _ := m["name"].(string); n != "" {
			out[n] = m
		}
	}
	return out
}

func proxyNames(doc map[string]any) []string {
	list, _ := doc["proxies"].([]any)
	var out []string
	for _, p := range list {
		m, _ := p.(map[string]any)
		if n, _ := m["name"].(string); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func keysOf(m map[string]map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

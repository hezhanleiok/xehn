package subout

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/mihomo/config"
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

// TestBuildConfigPsiphonSocksEgress 钉住「订阅 + 赛风 SOCKS5 池」时的 mihomo 配置契约：
// 1. 打开 UnderlaySocksPort 作为独立 socks-port，并在规则第 0 条用 IN-PORT 将其固定送进「订阅节点」组，防止回环与绕过前置；
// 2. 出站使用 Direct:true 的 psiphon-exit（不再套 dialer-proxy）；
// 3. 在 BypassCN 之后、MATCH 之前插入 NETWORK,UDP,REJECT，让 QUIC 快速回落 TCP。
func TestBuildConfigPsiphonSocksEgress(t *testing.T) {
	o := Options{
		TUNFD:             42,
		MixedPort:         17890,
		APIPort:           19090,
		UnderlaySocksPort: 18080,
		MTU:               1280,
		Proxies: []map[string]any{
			{"name": "HK-1", "type": "vless", "server": "a.example", "port": 443, "uuid": "11111111-1111-1111-1111-111111111111"},
			{"name": "JP-2", "type": "trojan", "server": "b.example", "port": 443, "password": "secret"},
		},
		Group:             "订阅出口",
		RulePolicy:        "bypass-cn",
		Egress: &EgressSpec{
			Direct: true,
			Proxy: map[string]any{
				"type":   "socks5",
				"server": "127.0.0.1",
				"port":   18081,
				"udp":    false,
			},
		},
	}
	text, err := BuildConfig(o)
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if _, err := config.Parse([]byte(text)); err != nil {
		t.Fatalf("mihomo config.Parse 失败: %v\n%s", err, text)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if got, _ := doc["socks-port"].(int); got != 18080 {
		t.Fatalf("socks-port = %v，want 18080", doc["socks-port"])
	}
	exit := findProxy(t, doc, PsiphonEgressName)
	if exit["type"] != "socks5" {
		t.Fatalf("exit type = %v，want socks5", exit["type"])
	}
	if _, has := exit["dialer-proxy"]; has {
		t.Fatalf("psiphon-exit Direct:true 不该带 dialer-proxy: %v", exit)
	}
	groups := groupMap(doc)
	if _, ok := groups[baseGroupName]; !ok {
		t.Fatalf("缺少前置组 %q", baseGroupName)
	}
	exitGroup := groups["订阅出口"]
	members, _ := exitGroup["proxies"].([]any)
	if len(members) != 1 || members[0] != PsiphonEgressName {
		t.Fatalf("出口组成员 = %v，want [%s]", members, PsiphonEgressName)
	}
	rawRules, _ := doc["rules"].([]any)
	var rules []string
	for _, r := range rawRules {
		rules = append(rules, strings.TrimSpace(r.(string)))
	}
	wantFirst := "IN-PORT,18080," + baseGroupName
	wantSecond := "IN-NAME,DEFAULT-SOCKS," + baseGroupName
	if len(rules) < 2 || rules[0] != wantFirst || rules[1] != wantSecond {
		t.Fatalf("前两条规则 = %v，want [%q, %q]\n全部规则=%v", rules, wantFirst, wantSecond, rules)
	}
	udpRejectIdx := slices.Index(rules, "NETWORK,UDP,REJECT")
	matchIdx := slices.Index(rules, "MATCH,订阅出口")
	cnIdx := slices.Index(rules, "DOMAIN-SUFFIX,cn,DIRECT")
	if udpRejectIdx < 0 || matchIdx < 0 || cnIdx < 0 {
		t.Fatalf("缺少预期规则: rules=%v", rules)
	}
	if !(cnIdx < udpRejectIdx && udpRejectIdx < matchIdx) {
		t.Fatalf("规则顺序不对（应在 CN DIRECT 后、MATCH 前拒绝 UDP）: cn=%d udpReject=%d match=%d\nrules=%v",
			cnIdx, udpRejectIdx, matchIdx, rules)
	}
}

// TestBuildConfigOpenVPNKeepsUDPAllowed 确认支持 UDP 的 OpenVPN 出口不会误插 NETWORK,UDP,REJECT。
func TestBuildConfigOpenVPNKeepsUDPAllowed(t *testing.T) {
	doc := parseEgress(t, Options{
		TUNFD: 42, MixedPort: 17890, MTU: 1280,
		Proxies: testNodes(), Group: "订阅出口", Egress: testEgress(),
	})
	rawRules, _ := doc["rules"].([]any)
	for _, r := range rawRules {
		if r == "NETWORK,UDP,REJECT" {
			t.Fatalf("UDP 出口不应出现 NETWORK,UDP,REJECT: %v", rawRules)
		}
	}
}

// TestBuildConfigPureSubUDPDisabledEmitsReject 确认纯订阅节点未开启 UDP 时也会在 MATCH 前拒绝 UDP。
func TestBuildConfigPureSubUDPDisabledEmitsReject(t *testing.T) {
	doc := parseEgress(t, Options{
		TUNFD: 42, MixedPort: 17890, MTU: 1280,
		Proxies: []map[string]any{
			{"name": "TCP-Only", "type": "vless", "server": "a.example", "port": 443, "udp": false},
		},
		Group:      "订阅出口",
		RulePolicy: "bypass-cn",
	})
	rawRules, _ := doc["rules"].([]any)
	found := false
	for _, r := range rawRules {
		if r == "NETWORK,UDP,REJECT" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("仅 TCP 订阅节点时缺少 NETWORK,UDP,REJECT: %v", rawRules)
	}
}

// TestBuildConfigSubOpenVPNWithBBRStack 确认 mihomo config.Parse 接受 OpenVPN 出站的 ip-stack: {mode: mips, congestion-controller: bbr}。
func TestBuildConfigSubOpenVPNWithBBRStack(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))

	e := testEgress()
	e.Proxy["ca"] = certPEM
	e.Proxy["cert"] = certPEM
	e.Proxy["key"] = keyPEM
	e.Proxy["cipher"] = "AES-128-CBC"
	e.Proxy["auth"] = "SHA1"
	e.Proxy["username"] = "vpn"
	e.Proxy["password"] = "vpn"
	e.Proxy["ip-stack"] = map[string]any{
		"mode":                  "mips",
		"congestion-controller": "bbr",
	}
	text, err := BuildConfig(Options{
		TUNFD:             42,
		MixedPort:         17890,
		APIPort:           19090,
		UnderlaySocksPort: 18080,
		MTU:               1280,
		Proxies: []map[string]any{
			{"name": "HK-1", "type": "vless", "server": "a.example", "port": 443, "uuid": "11111111-1111-1111-1111-111111111111"},
		},
		Group:  "订阅出口",
		Egress: e,
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if _, err := config.Parse([]byte(text)); err != nil {
		t.Fatalf("mihomo config.Parse 拒绝了带 BBR ip-stack 的 OpenVPN 配置: %v\n%s", err, text)
	}
}

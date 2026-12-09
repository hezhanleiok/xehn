package engine

// 备选出口（换中继）的合同测试（0.2.92）。
//
// 这一组守的是本轮修掉的一个真实 bug：换中继曾经写成
// `SwitchGroup(apiPort, "订阅节点", <VPN Gate 节点 ID>)` —— 那个组的成员是
// **订阅节点名**，而传进去的是 **VPN Gate 的节点 ID**，两个命名空间完全不同，
// 切换必然失败（HTTP 400/404），于是「换个中继再试」永远不生效，只能报
// 「试了 N 个 OpenVPN 节点都没能开始转发」。
//
// 所以这里断言的重点不是"函数被调用了"，而是**切换目标必须是配置里真实
// 存在的那个出站名**。

import (
	"strings"
	"testing"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// twoRelayEgress 渲染一个「首选 + 1 个备选」的出口。
func twoRelayEgress(t *testing.T) (*subout.EgressSpec, *nativeEgressCandidates) {
	t.Helper()
	primary, err := warp.ParseOpenVPNConfig(sampleVPNGateOVPN)
	if err != nil {
		t.Fatalf("解析首选 .ovpn 失败: %v", err)
	}
	altText := strings.Replace(sampleVPNGateOVPN, "219.100.37.117 1194", "1.2.3.4 443", 1)
	alt, err := warp.ParseOpenVPNConfig(altText)
	if err != nil {
		t.Fatalf("解析备选 .ovpn 失败: %v", err)
	}
	if alt.RemoteHost == primary.RemoteHost {
		t.Fatal("备选没有被替换成另一个服务器，样例有问题")
	}
	// frontMTU=0 → 按 1280 算 → UDP 候选各带一份 MTU=1280 孪生备选，
	// expandedIDs = [relay-a, relay-a, relay-b, relay-b]。
	spec, expandedIDs, err := nativeOpenVPNEgressWithAlts(
		[]warp.OpenVPNConfig{primary, alt}, []string{"relay-a", "relay-b"}, false, 0)
	if err != nil {
		t.Fatalf("渲染出口+备选失败: %v", err)
	}
	return spec, &nativeEgressCandidates{Spec: spec, NodeIDs: expandedIDs}
}

// TestEgressAltsAreRenderedAndSelectable 断言备选真的进了配置、并且能被出口组选中。
func TestEgressAltsAreRenderedAndSelectable(t *testing.T) {
	spec, cands := twoRelayEgress(t)

	yamlText, err := subout.BuildConfig(subout.Options{
		Proxies: []map[string]any{{
			"name": "香港 01", "type": "vless", "server": "hk01.example.com",
			"port": 443, "uuid": "11111111-1111-1111-1111-111111111111",
			"network": "ws", "tls": true, "udp": true,
			"ws-opts": map[string]any{"path": "/", "headers": map[string]any{"Host": "hk01.example.com"}},
		}},
		MixedPort: 7890,
		APIPort:   19090,
		MTU:       1280,
		Egress:    spec,
	})
	if err != nil {
		t.Fatalf("BuildConfig 失败: %v", err)
	}

	altName, ok := cands.AltName(1)
	if !ok {
		t.Fatal("AltName(1) 应当存在")
	}
	if !strings.Contains(yamlText, "name: "+altName) {
		t.Fatalf("配置里没有备选出口 %q:\n%s", altName, yamlText)
	}

	// **最关键的一条**：备选必须能被出口组选中，否则切换时 mihomo 会以
	// 「该组没有这个成员」拒绝，切换永远失败。ProxyInfo 不暴露成员列表，
	// 所以走 Adapter 视图问组当前选中的是谁。
	parsed, err := parseMihomoConfig(yamlText)
	if err != nil {
		t.Fatalf("mihomo 解析失败: %v", err)
	}
	group, ok := parsed.Proxies["订阅出口"]
	if !ok {
		t.Fatal("配置里没有出口组")
	}
	grp, ok := group.Adapter().(interface{ Now() string })
	if !ok {
		t.Fatal("出口组不是可切换的组型")
	}
	if got := grp.Now(); got != subout.OpenVPNEgressName {
		t.Fatalf("出口组的当前成员应为首选 %q，实际 %q", subout.OpenVPNEgressName, got)
	}
}

// TestAltNameNeverCollidesWithRelayID 守的就是那个 bug：切换目标必须是出口名，
// 不能是 VPN Gate 的节点 ID。
func TestAltNameNeverCollidesWithRelayID(t *testing.T) {
	_, cands := twoRelayEgress(t)
	for i := range cands.NodeIDs {
		name, ok := cands.AltName(i)
		if !ok {
			t.Fatalf("AltName(%d) 应当存在", i)
		}
		// 出口名必须带 openvpn 前缀（是代理出站名），不能等于节点 ID。
		if !strings.HasPrefix(name, subout.OpenVPNEgressName) {
			t.Fatalf("AltName(%d)=%q 不是出口出站名（应以 %q 开头）",
				i, name, subout.OpenVPNEgressName)
		}
		if name == cands.NodeIDs[i] {
			t.Fatalf("AltName(%d) 等于节点 ID %q —— 这正是被修掉的那个 bug",
				i, name)
		}
	}
	// 越界要老实返回 false，不能返回空串让上层拿去发请求。
	if _, ok := cands.AltName(len(cands.NodeIDs)); ok {
		t.Fatal("AltName 越界时应返回 false")
	}
}

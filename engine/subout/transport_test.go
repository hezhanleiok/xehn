package subout

import "testing"

// 报告（android-audit-2026-11-25 §5）要求核实：分享链接的 path/host 会不会
// 留在顶层、被 mihomo 静默丢弃（Windows 1.1.34 追了五个版本的 bug）。
//
// 结论（本测试就是证据）：**节点链接订阅没有这个问题** —— mihomo v1.19.32 的
// convert.ConvertsV2Ray 自己就把 ?type=ws&path=/ws&host=x 折进了
// ws-opts.path / ws-opts.headers.Host，顶层不会残留 path/host。
// 也就是说 Windows 那个 bug 来自它自己的解析器，不是 mihomo。
//
// 这个测试必须长期留着：它锁的是「我们喂给内核的结构」而不是我们自己的实现，
// 一旦以后换成别的解析器/升级 mihomo 改变行为，这里会第一时间炸。
func TestVLESSWSFoldedByConverter(t *testing.T) {
	uri := "vless://uuid@cdn.example.com:443?type=ws&security=tls&path=%2Fws&host=cdn.example.com&sni=cdn.example.com#n"
	nodes, _, err := ParseSubscriptionWithSecret([]byte(uri), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 {
		t.Fatalf("want 1 node, got %d", len(nodes))
	}
	p := nodes[0]
	if v, ok := p["path"]; ok {
		t.Errorf("顶层 path 残留（mihomo 会忽略它）：%#v", v)
	}
	if v, ok := p["host"]; ok {
		t.Errorf("顶层 host 残留：%#v", v)
	}
	ws, ok := p["ws-opts"].(map[string]any)
	if !ok {
		t.Fatalf("ws-opts 缺失: %#v", p)
	}
	if ws["path"] != "/ws" {
		t.Errorf("ws-opts.path=%#v want /ws", ws["path"])
	}
	hdr, _ := ws["headers"].(map[string]any)
	if hdr == nil || hdr["Host"] != "cdn.example.com" {
		t.Errorf("ws-opts.headers.Host=%#v want cdn.example.com", hdr)
	}
	if netw, _ := p["network"].(string); netw != "ws" {
		t.Errorf("network=%#v want ws", p["network"])
	}
}

// 防御性对齐：Clash YAML 订阅里如果写的是扁平 path/host，必须折进 ws-opts，
// 否则那批节点在 mihomo 里全是「TCP 通、升级失败」。
func TestNormalizeTransportFoldsFlatKeys(t *testing.T) {
	p := map[string]any{
		"name":    "flat-ws",
		"type":    "vless",
		"server":  "cdn.example.com",
		"port":    443,
		"network": "ws",
		"path":    "/ws",
		"host":    "cdn.example.com",
	}
	normalizeTransport(p)

	if _, ok := p["path"]; ok {
		t.Error("扁平 path 应被删除")
	}
	if _, ok := p["host"]; ok {
		t.Error("扁平 host 应被删除")
	}
	ws, ok := p["ws-opts"].(map[string]any)
	if !ok {
		t.Fatalf("ws-opts 没生成: %#v", p)
	}
	if ws["path"] != "/ws" {
		t.Errorf("ws-opts.path=%#v", ws["path"])
	}
	hdr, _ := ws["headers"].(map[string]any)
	if hdr == nil || hdr["Host"] != "cdn.example.com" {
		t.Errorf("ws-opts.headers.Host=%#v", hdr)
	}
}

// 订阅显式写了 ws-opts 时**绝不能**被扁平键覆盖：那是最懂这个节点的配置。
func TestNormalizeTransportKeepsExplicitOptions(t *testing.T) {
	p := map[string]any{
		"name":    "explicit",
		"type":    "vless",
		"server":  "x",
		"port":    443,
		"network": "ws",
		"path":    "/wrong",
		"host":    "wrong.example.com",
		"ws-opts": map[string]any{
			"path":    "/right",
			"headers": map[string]any{"Host": "right.example.com"},
		},
	}
	normalizeTransport(p)
	ws := p["ws-opts"].(map[string]any)
	if ws["path"] != "/right" {
		t.Errorf("显式 path 被覆盖了：%#v", ws["path"])
	}
	hdr := ws["headers"].(map[string]any)
	if hdr["Host"] != "right.example.com" {
		t.Errorf("显式 Host 被覆盖了：%#v", hdr["Host"])
	}
}

// grpc / h2 是同一类问题：扁平键名不同，宿主要读的字段也不同。
func TestNormalizeTransportGrpcAndH2(t *testing.T) {
	g := map[string]any{"type": "vless", "network": "grpc", "grpc-service-name": "gs"}
	normalizeTransport(g)
	if _, ok := g["grpc-service-name"]; ok {
		t.Error("扁平 grpc-service-name 应被删除")
	}
	opts, ok := g["grpc-opts"].(map[string]any)
	if !ok || opts["grpc-service-name"] != "gs" {
		t.Fatalf("grpc-opts=%#v", g["grpc-opts"])
	}

	h := map[string]any{"type": "trojan", "network": "h2", "path": "/h2", "host": "h.example.com"}
	normalizeTransport(h)
	hopts, ok := h["h2-opts"].(map[string]any)
	if !ok {
		t.Fatalf("h2-opts 没生成: %#v", h)
	}
	if hopts["path"] != "/h2" {
		t.Errorf("h2-opts.path=%#v", hopts["path"])
	}
	hosts, _ := hopts["host"].([]any)
	if len(hosts) != 1 || hosts[0] != "h.example.com" {
		t.Errorf("h2-opts.host=%#v", hopts["host"])
	}
}

// tcp 节点不能被塞进任何 *-opts（那会让 mihomo 走错传输）。
func TestNormalizeTransportLeavesTCPAlone(t *testing.T) {
	p := map[string]any{"type": "vless", "network": "tcp", "path": "/keep"}
	normalizeTransport(p)
	if _, ok := p["ws-opts"]; ok {
		t.Error("tcp 节点不该生成 ws-opts")
	}
	if p["path"] != "/keep" {
		t.Error("tcp 节点的其他字段不该被动")
	}
}

package engine

import (
	"strings"
	"testing"
	"time"
)

// 节点域名解析器里不能出现国内 DNS。
//
// 2026-11-28 真机 0/63：mihomo 的解析器组是**并行查询、取最快**，国内 DNS
// 一定赢；而这条订阅的 CDN 前置域名被国内 DNS 解析到一个不承载该 SNI 的
// Fastly 边缘（TCP 通、TLS 拒），于是每个节点都是
// `An error occurred in the delay test`，连接也全部不通。
func TestNodeDNSServersOverseasOnly(t *testing.T) {
	if len(nodeDNSServers) == 0 {
		t.Fatal("节点域名解析器不能为空")
	}
	for _, s := range nodeDNSServers {
		if strings.HasPrefix(s, "223.5.5.5") || strings.HasPrefix(s, "119.29.29.29") {
			t.Fatalf("节点域名解析器混进了国内 DNS：%s（会把 CDN 前置解析到死边缘）", s)
		}
	}
}

// 延迟结果必须能跨进程存活。
//
// 用户反馈「测完的结果只要连接一次就清零」：subDelays 原来只在内存里，
// 连接 / 切模式 / 重启进程之后就退回「未测」。这条测试锁住落盘 + 读回，
// 并且要保留 -1（超时），否则界面分不清「超时」和「没测过」。
func TestSubDelaysPersist(t *testing.T) {
	dir := t.TempDir()
	b := &warpBackend{workDir: dir}
	b.subDelays = map[string]int64{
		"优选域名-01": 123,
		"优选域名-02": -1,
	}
	b.saveSubDelays()

	// 新实例（模拟重启进程）必须读回同一份结果。
	b2 := newWarpBackend(dir)
	b2.mu.Lock()
	got := map[string]int64{}
	for k, v := range b2.subDelays {
		got[k] = v
	}
	b2.mu.Unlock()

	if len(got) != 2 {
		t.Fatalf("读回 %d 条，want 2: %v", len(got), got)
	}
	if got["优选域名-01"] != 123 {
		t.Errorf("优选域名-01 = %d，want 123", got["优选域名-01"])
	}
	if v, ok := got["优选域名-02"]; !ok || v != -1 {
		t.Errorf("优选域名-02 必须是 -1（超时），得到 %d（存在=%v）", v, ok)
	}
}

// preferResponsive 必须把「测出有响应」的节点提到最前，且一个都不丢。
//
// 2026-11-28 真机：临时载体的 select 组默认用 proxies[0]，而第一个是个死节点
// （104.21.71.249:443 i/o timeout），于是 37 个 OpenVPN 节点「全部握手失败」——
// 真凶是前置，不是节点。载体重排后第一个必须是活的。
func TestPreferResponsiveKeepsAllNodes(t *testing.T) {
	b := &warpBackend{subDelays: map[string]int64{
		"A": -1,
		"B": 180,
		"C": -1,
		"D": 240,
	}}
	nodes := []map[string]any{
		{"name": "A"}, {"name": "B"}, {"name": "C"}, {"name": "D"},
	}
	got := b.preferResponsive(nodes)
	if len(got) != 4 {
		t.Fatalf("重排后节点数 %d，want 4（不能丢节点）", len(got))
	}
	first, _ := got[0]["name"].(string)
	if first != "B" && first != "D" {
		t.Fatalf("第一顺位是 %s，want 有响应的 B 或 D", first)
	}
	// 有响应的必须整体排在没响应的前面。
	seenDead := false
	for _, n := range got {
		name, _ := n["name"].(string)
		if b.subDelays[name] <= 0 {
			seenDead = true
		} else if seenDead {
			t.Fatalf("有响应的节点 %s 排到了没响应的后面：%v", name, subNames(got))
		}
	}
}

// 手选节点被缓存挤出时必须能补回来。
//
// 2026-11-28 真机日志 6 次连接 6 次都是「手选节点已不在订阅里，改用自动选择」：
// 缓存只存下载测速最快的 5 个，用户点的第 6 个就被挤掉了，界面看起来「手选无效」。
func TestContainsNameFindsSelectedNode(t *testing.T) {
	nodes := []map[string]any{{"name": "优选域名-01"}, {"name": "优选域名-14"}}
	if !containsName(nodes, "优选域名-14") {
		t.Fatal("手选节点在列表里却判成不在，会被误改成自动选择")
	}
	if containsName(nodes, "优选域名-99") {
		t.Fatal("不存在的节点不该判成存在")
	}
}

// 刚断过的节点必须垫到最后，且过了 TTL 就恢复正常顺位。
//
// 2026-11-28 真机「断开重连连不上」：断流后点断开再连，第一顺位还是刚断的那个，
// 于是重连也连不上（日志里连续 5 次 i/o timeout 打同一个 IP），只能手动换节点。
func TestPreferResponsiveDeprioritizesFailed(t *testing.T) {
	b := &warpBackend{subDelays: map[string]int64{
		"A": 100, // 延迟最低，但刚断过
		"B": 300,
		"C": 200,
	}}
	nodes := []map[string]any{{"name": "A"}, {"name": "B"}, {"name": "C"}}
	b.markSubNodeFailed("A")

	got := subNames(b.preferResponsive(nodes))
	if len(got) != 3 {
		t.Fatalf("重排后 %v，want 3 个节点", got)
	}
	if got[len(got)-1] != "A" {
		t.Fatalf("刚断过的 A 应垫到最后，得到 %v", got)
	}
	if got[0] != "C" {
		t.Fatalf("第一顺位应是延迟最低的可信节点 C，得到 %v", got)
	}

	// 过期后应恢复成按延迟排序（A 最高优先）。
	b.mu.Lock()
	b.subFailed["A"] = time.Now().Add(-subFailTTL - time.Minute)
	b.mu.Unlock()
	got = subNames(b.preferResponsive(nodes))
	if got[0] != "A" {
		t.Fatalf("TTL 过期后 A 应回到第一顺位，得到 %v", got)
	}
}

// 后来验证确实能用的节点要从失败名单里撤掉，否则一次抖动会连累 10 分钟。
func TestClearSubNodeFailed(t *testing.T) {
	b := &warpBackend{}
	b.markSubNodeFailed("A")
	b.mu.Lock()
	n := len(b.subFailed)
	b.mu.Unlock()
	if n != 1 {
		t.Fatalf("失败名单 %d 条，want 1", n)
	}
	b.clearSubNodeFailed("A")
	b.mu.Lock()
	n = len(b.subFailed)
	b.mu.Unlock()
	if n != 0 {
		t.Fatalf("撤掉后还剩 %d 条，want 0", n)
	}
	// 撤一个不存在的不能 panic（断流时可能对没记过的节点调用）。
	b.clearSubNodeFailed("不存在")
}

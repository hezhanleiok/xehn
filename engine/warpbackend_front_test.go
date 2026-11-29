package engine

import (
	"testing"

	"github.com/xhwarp/android-engine/subout"
)

// 出口模式的前置必须按**带宽**挑，不能只按延迟。
//
// 2026-11-28 真机「赛风换节点能连但只有几兆」的根因就在这里：数据路径是
//
//	系统 tun ← 出口（赛风/OpenVPN）→ 本地 SOCKS ← 订阅节点 → 目标
//
// 出口自己不产生带宽，整条链路的上限 = 这一个前置节点的单流速度。而 nodes
// 是按延迟排的（延迟缓存 / preferResponsive），优选域名这类节点延迟 30ms、
// 单流只有几百 KB/s —— 于是「连上了、只有几兆」。
//
// 这条测试锁住「按测速缓存里的 Bps 挑，而不是按 nodes 的顺序挑」。
func TestHighestBpsNodePicksFastestNotFirst(t *testing.T) {
	// "low-latency" 在 nodes 里排第一（延迟序），但带宽只有 200KB/s；
	// "fat" 排在后面，带宽 5MB/s —— 出口模式必须选后者。
	ranked := []subout.RankResult{
		{Name: "fat", Bps: 5_000_000},
		{Name: "low-latency", Bps: 200_000},
	}
	nodes := []map[string]any{
		{"name": "low-latency"},
		{"name": "fat"},
	}
	best, bestBps := highestBpsNode(nodes, ranked)
	if best != "fat" {
		t.Fatalf("选中了 %q，want fat（延迟第一的那个单流只有 200KB/s）", best)
	}
	if bestBps != 5_000_000 {
		t.Fatalf("带宽 %d，want 5000000", bestBps)
	}
}

// 缓存里没有的节点不能被选中：缓存按订阅 key 存，可能来自另一份订阅。
func TestHighestBpsNodeIgnoresUnknownNames(t *testing.T) {
	nodes := []map[string]any{{"name": "A"}, {"name": "B"}}
	ranked := []subout.RankResult{
		{Name: "已不在订阅里", Bps: 99_000_000},
		{Name: "B", Bps: 1_000_000},
	}
	if best, _ := highestBpsNode(nodes, ranked); best != "B" {
		t.Fatalf("选中了 %q，want B（别的订阅的节点不能参与）", best)
	}
}

// 全都没有 Bps 时不能瞎选，要交回调用方去实测。
func TestHighestBpsNodeNoData(t *testing.T) {
	nodes := []map[string]any{{"name": "A"}, {"name": "B"}}
	if best, bps := highestBpsNode(nodes, nil); best != "" || bps != 0 {
		t.Fatalf("无测速数据时应返回空，得到 %q/%d", best, bps)
	}
	// 有记录但 Bps=0（延迟通、下载没数据）同样不算 —— 那正是带不动出口的节点。
	if best, _ := highestBpsNode(nodes, []subout.RankResult{{Name: "A", Bps: 0}}); best != "" {
		t.Fatalf("Bps=0 的节点不该被选中，得到 %q", best)
	}
}

// 只有一个能选且已经在第一顺位时不该报「换过」（避免无谓地断一次连接）。
func TestReselectFrontNoChangeWhenBestAlreadyFirst(t *testing.T) {
	dir := t.TempDir()
	saved := subout.RankDir
	subout.RankDir = dir
	t.Cleanup(func() { subout.RankDir = saved })

	subout.SaveRank("sub", []subout.RankResult{
		{Name: "fat", Bps: 5_000_000},
		{Name: "thin", Bps: 100_000},
	})
	// nodes 第一顺位就是带宽最大的 —— 不该再切。
	nodes := []map[string]any{{"name": "fat"}, {"name": "thin"}}

	// 端口 0：一旦走到 SwitchGroup 就会失败。返回 false 说明它认为「不用动」。
	b := &warpBackend{}
	if changed := b.reselectFrontByBandwidth(0, 0, nodes, "", func(string) {}); changed {
		t.Fatal("带宽最大的已经在第一顺位，不该再切一次")
	}
}

// PickByBandwidth 在没有可用端口时必须安全返回 nil（不能 panic、不能卡）。
func TestPickByBandwidthNoPorts(t *testing.T) {
	if got := subout.PickByBandwidth(0, 0, "订阅出口", []string{"a", "b"}, 6); got != nil {
		t.Fatalf("端口为 0 应返回 nil，得到 %v", got)
	}
	if got := subout.PickByBandwidth(1, 1, "订阅出口", nil, 6); got != nil {
		t.Fatalf("空节点列表应返回 nil，得到 %v", got)
	}
}

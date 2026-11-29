package engine

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// captureLog 收集 report 输出的行，方便断言「静默路径也留了日志」。
type captureLog struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureLog) add(s string) {
	c.mu.Lock()
	c.lines = append(c.lines, s)
	c.mu.Unlock()
}

func (c *captureLog) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

// TestReselectFrontNeverBlocksOnLiveProbe 是「连接速度」的核心守卫。
//
// 2026-11-28 真机：用户对比 FlClash「点启动几乎一秒连上」，我们每个节点都要
// 跑一段时间。根因之一是这条路径上**同步**做带宽实测 ——
// PickByBandwidth 只能串行（切 select 组是全局状态），单节点正常 1.5s、
// 超时要等到 12s，4 个节点最坏 48 秒，全压在点连接之后的等待里。
//
// 这个测试钉住：没有测速缓存时必须**立刻返回**，实测要甩到后台。
// 注意 apiPort/mixedPort 传的是必然连不上的端口，所以后台那支也测不出东西，
// 但关键是它不能阻塞调用方。
func TestReselectFrontNeverBlocksOnLiveProbe(t *testing.T) {
	b := newWarpBackend(t.TempDir())
	var log captureLog
	nodes := []map[string]any{
		{"name": "优选域名-01"},
		{"name": "优选域名-02"},
		{"name": "日本01"},
		{"name": "新加坡01"},
	}
	// 端口故意给 1（必然连不上）：调用方仍必须立刻返回，后台去慢慢失败。
	start := time.Now()
	done := make(chan struct{})
	go func() {
		b.reselectFrontByBandwidth(1, 1, nodes, "", log.add)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("reselectFrontByBandwidth 阻塞了：实测必须放到后台，否则连接要等几十秒")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("耗时 %s，不该在连接路径上做带宽实测", d)
	}
	// 静默返回是这次要修的另一半问题：日志里必须能看出「为什么没换前置」。
	if got := log.all(); !strings.Contains(got, "出口前置") {
		t.Fatalf("没有留下任何「出口前置」日志，后续排查又只能靠猜；得到：%q", got)
	}
}

// TestReselectFrontEmptyNodesIsNoop 没有候选时不该 panic、也不该去打内核。
func TestReselectFrontEmptyNodesIsNoop(t *testing.T) {
	b := newWarpBackend(t.TempDir())
	if b.reselectFrontByBandwidth(1, 1, nil, "", func(string) {}) {
		t.Fatal("没有节点时不该报告「换了前置」")
	}
	if b.reselectFrontByBandwidth(1, 1, []map[string]any{{}}, "", func(string) {}) {
		t.Fatal("节点没有 name 时不该报告「换了前置」")
	}
}

// TestHighestBpsNodeIgnoresForeignNames 确认「只认当前这批节点」。
//
// 缓存按订阅 key 存，换订阅后会残留上一份的名字。那些名字本轮不存在，
// 参与比较会把前置切到一个根本不在这份订阅里的节点，内核直接切不过去。
func TestHighestBpsNodeIgnoresForeignNames(t *testing.T) {
	nodes := []map[string]any{{"name": "A"}, {"name": "B"}}
	ranked := []subout.RankResult{
		{Name: "A", Bps: 1000},
		{Name: "已删掉的旧节点", Bps: 9_000_000},
	}
	best, bps := highestBpsNode(nodes, ranked)
	if best != "A" {
		t.Fatalf("应选当前订阅里的 A，得到 %q", best)
	}
	if bps != 1000 {
		t.Fatalf("带宽应为 A 的 1000，得到 %d", bps)
	}
}

// TestHighestBpsNodeSkipsZeroBps 0 带宽（握手通但下不动）不能当前置。
func TestHighestBpsNodeSkipsZeroBps(t *testing.T) {
	nodes := []map[string]any{{"name": "A"}, {"name": "B"}}
	ranked := []subout.RankResult{
		{Name: "A", Bps: 0},
		{Name: "B", Bps: 5000},
	}
	best, _ := highestBpsNode(nodes, ranked)
	if best != "B" {
		t.Fatalf("应跳过 0 带宽的 A 选 B，得到 %q", best)
	}
}

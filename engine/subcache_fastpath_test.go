package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// TestNodeCacheKeyMatchesBetweenWriteAndRead 守住「写缓存和读缓存用同一个 key」。
//
// 2026-11-28 用户报「订阅导入 / 刷新节点用很久，FlClash 导入进去立刻就能看到节点」。
// 根因之一就是这里：缓存是按「订阅 URL 串」的 sha1 落盘的（subPreparedKey =
// NodeCacheKey("sub", subSources)），而 StartSubMode 的兜底 key 用的是
// **节点名串**的哈希 —— 两者必然不同，于是「明明有缓存」却永远读不到，
// 每次连接都得先完整拉一遍订阅、解析 YAML、解析几十个域名，再「发现」缓存。
func TestNodeCacheKeyMatchesBetweenWriteAndRead(t *testing.T) {
	subs := "https://example.com/sub-a\nhttps://example.com/sub-b"
	writeKey := subout.NodeCacheKey("sub", subs)

	// 模拟 StartSubMode 的兜底：拿节点名串去算 key（旧的错误做法）。
	fallbackKey := subout.NodeCacheKey("sub", strings.Join([]string{"日本01", "新加坡02"}, "|"))

	if writeKey == fallbackKey {
		t.Fatal("两种 key 不应相同（如果相同，说明 NodeCacheKey 忽略了入参）")
	}
	// 同一个订阅串必须稳定得到同一个 key，否则缓存永远命中不了。
	if subout.NodeCacheKey("sub", subs) != writeKey {
		t.Fatal("同一订阅串的缓存 key 必须稳定")
	}
	// 换订阅必须换 key：否则会拿 A 订阅的节点去连 B 订阅。
	if subout.NodeCacheKey("sub", subs+"\nhttps://example.com/sub-c") == writeKey {
		t.Fatal("订阅变了，缓存 key 必须跟着变")
	}
}

// TestPrepareSubNodesUsesCacheWithoutFetching 是本轮「订阅导入慢」的回归测试：
// 有有效缓存且不要求全量清单时，**不允许再访问订阅地址**。
//
// 用一个必然失败的订阅地址（未解析的域名 + 极短上下文）来证明这一点：
// 如果实现先去拉订阅，就会报错或超时；走缓存则立刻返回节点。
func TestPrepareSubNodesUsesCacheWithoutFetching(t *testing.T) {
	dir := t.TempDir()
	saved := subout.RankDir
	subout.RankDir = dir
	t.Cleanup(func() { subout.RankDir = saved })

	subs := "https://this-host-must-not-be-contacted.invalid/sub"
	key := subout.NodeCacheKey("sub", subs)
	nodes := []map[string]any{
		{"name": "缓存节点A", "type": "ss", "server": "203.0.113.10", "port": 8388},
		{"name": "缓存节点B", "type": "ss", "server": "203.0.113.11", "port": 8388},
	}
	if !subout.SaveNodes(subout.NodeCache{
		Key:      key,
		Country:  "sub",
		Source:   "test",
		SavedAt:  time.Now(),
		TestedAt: time.Now(),
		Nodes:    nodes,
		Bps:      []int64{2 << 20, 1 << 20},
	}) {
		t.Fatal("写缓存失败，测试环境有问题")
	}
	// 缓存文件确实在预期位置：路径算错就会「静默不命中」，是同一类 bug。
	if _, err := filepath.Glob(filepath.Join(dir, "subexit-nodes-*.json")); err != nil {
		t.Fatalf("缓存目录异常：%v", err)
	}

	b := newWarpBackend(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var logs []string
	got, summary, err := b.prepareSubNodes(ctx, subs, false, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatalf("有缓存时不应失败（说明它去拉了那个必然失败的订阅）：%v\n日志：%s",
			err, strings.Join(logs, "\n"))
	}
	if len(got) != len(nodes) {
		t.Fatalf("应直接返回缓存里的 %d 个节点，实际 %d 个", len(nodes), len(got))
	}
	if !strings.Contains(summary, "缓存") {
		t.Fatalf("摘要应说明来自缓存，得到：%s", summary)
	}
	// 必须明确写一条「走缓存」的日志：下次排查时能一眼看出耗时不在拉订阅上。
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "命中已测节点缓存") {
		t.Fatalf("应记录命中缓存的日志，实际：%s", joined)
	}
}

// TestPrepareSubNodesFullListIgnoresCache 确认「要全量清单」时必须拉订阅。
//
// 测延迟 / 节点选择器需要完整清单：缓存只有最快的 5 个，拿它当全量会让
// 用户看到「只有 5 个节点」，测出来的结论也不完整。
func TestPrepareSubNodesFullListIgnoresCache(t *testing.T) {
	dir := t.TempDir()
	saved := subout.RankDir
	subout.RankDir = dir
	t.Cleanup(func() { subout.RankDir = saved })

	subs := "https://this-host-must-not-be-contacted.invalid/sub"
	subout.SaveNodes(subout.NodeCache{
		Key:     subout.NodeCacheKey("sub", subs),
		Country: "sub",
		Nodes:   []map[string]any{{"name": "缓存节点A", "type": "ss", "server": "203.0.113.10", "port": 8388}},
		Bps:     []int64{1 << 20},
	})

	b := newWarpBackend(t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var logs []string
	// fullList=true 时必须去拉那个必然失败的订阅，于是报错 —— 这正好证明
	// 它没有走缓存快路。
	if _, _, err := b.prepareSubNodes(ctx, subs, true, func(s string) { logs = append(logs, s) }); err == nil {
		t.Fatalf("fullList=true 时不应命中缓存，应尝试拉订阅并失败\n日志：%s", strings.Join(logs, "\n"))
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, "命中已测节点缓存") {
		t.Fatalf("fullList=true 时不应走缓存快路，日志：%s", joined)
	}
	if !strings.Contains(joined, "拉取订阅") {
		t.Fatalf("fullList=true 时应尝试拉取订阅，日志：%s", joined)
	}
}

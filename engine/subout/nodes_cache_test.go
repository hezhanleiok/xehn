package subout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNodeCacheRoundTrip 保证「只用缓存节点、点击即连」的依据真的能落盘读回：
// 只存测过速度的节点、完整配置不丢、换订阅不串、过期自动失效。
func TestNodeCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	saved := RankDir
	RankDir = dir
	t.Cleanup(func() { RankDir = saved })

	nodes := []map[string]any{
		{"name": "fast", "type": "vless", "server": "1.2.3.4", "port": 443},
		{"name": "slow", "type": "trojan", "server": "5.6.7.8", "port": 443},
		{"name": "dead", "type": "ss", "server": "9.9.9.9", "port": 8388},
	}
	ranked := []RankResult{
		{Name: "dead", Bps: 0}, // 延迟通但下载失败：不许进缓存
		{Name: "fast", Bps: 9000},
		{Name: "slow", Bps: 1000},
	}
	picked, bps := SelectTestedNodes(nodes, ranked, NodeCacheLimit)
	if len(picked) != 2 {
		t.Fatalf("应挑出 2 个已测节点，实际 %d", len(picked))
	}
	if picked[0]["name"] != "fast" || bps[0] != 9000 {
		t.Fatalf("缓存没有按速度降序：%v / %v", picked[0]["name"], bps)
	}

	key := NodeCacheKey("SG", "https://example.com/sub")
	c := NodeCache{Key: key, Country: "SG", Source: "test", Nodes: picked, Bps: bps}
	if !SaveNodes(c) {
		t.Fatal("节点缓存写入失败")
	}
	got, ok := LoadNodes(key)
	if !ok {
		t.Fatal("节点缓存读不回来")
	}
	if len(got.Nodes) != 2 || got.Nodes[0]["server"] != "1.2.3.4" {
		t.Fatalf("完整节点配置丢失：%+v", got.Nodes)
	}
	if got.Bps[0] != 9000 {
		t.Fatalf("速度记忆丢失：%v", got.Bps)
	}

	// 换订阅地址必须换 key，不能拿另一个订阅的节点来连。
	if _, wrong := LoadNodes(NodeCacheKey("SG", "https://other/sub")); wrong {
		t.Fatal("不同订阅共用了同一份节点缓存")
	}
	// 换国家同理。
	if _, wrong := LoadNodes(NodeCacheKey("JP", "https://example.com/sub")); wrong {
		t.Fatal("不同国家共用了同一份节点缓存")
	}

	info := NodeCacheInfo(key)
	var parsed map[string]any
	if json.Unmarshal([]byte(info), &parsed) != nil {
		t.Fatalf("缓存状态不是合法 JSON: %s", info)
	}
	if parsed["count"].(float64) != 2 || parsed["stale"].(bool) {
		t.Fatalf("刚写的缓存不该是 stale: %s", info)
	}

	// 硬过期：写一个 7 小时前的缓存，LoadNodes 必须拒绝。
	c.SavedAt = time.Now().Add(-NodeCacheTTL - time.Hour)
	if !SaveNodes(c) {
		t.Fatal("覆写缓存失败")
	}
	buf, err := os.ReadFile(filepath.Join(dir, "subexit-nodes-"+key+".json"))
	if err != nil {
		t.Fatal(err)
	}
	// SaveNodes 会刷新 SavedAt，这里直接改文件模拟旧缓存。
	var raw map[string]any
	if json.Unmarshal(buf, &raw) != nil {
		t.Fatal("缓存文件不是合法 JSON")
	}
	raw["saved_at"] = time.Now().Add(-NodeCacheTTL - time.Hour).Format(time.RFC3339Nano)
	buf, _ = json.Marshal(raw)
	if os.WriteFile(filepath.Join(dir, "subexit-nodes-"+key+".json"), buf, 0o644) != nil {
		t.Fatal("改写缓存失败")
	}
	if _, fresh := LoadNodes(key); fresh {
		t.Fatal("过期缓存仍被当成有效")
	}
	if !strings.Contains(NodeCacheInfo(key), `"stale":true`) {
		t.Fatal("过期缓存没有标记为待更新")
	}
}

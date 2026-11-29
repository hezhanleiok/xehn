package subout

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 「已测速验证 + 已解析 IP」的节点缓存。
//
// 用户明确要求：订阅出口只用测试过的节点，点击即连，缓存由客户端定时自动更新。
// 与 speed.go 的 rankCache 不同 —— 那边只存「名字 + 速度」，每次连接还是得
// 拉订阅、解析域名、过滤 UDP 才能凑出配置；这里直接把**完整节点配置**落盘，
// 连接时不需要访问订阅就能把内核起起来（只剩「建 WARP 上游」这一必经步骤）。
//
// 缓存里的节点保证：
//   - server 已经是 IP（ResolveNodeServers 处理过）；
//   - 都是真实下载测速拿过速度（Bps > 0）的，按速度降序；
//   - 数量受 NodeCacheLimit 限制，mihomo 启动/健康检查都很快。

const (
	// NodeCacheTTL 是硬过期：超过它连接时不再使用缓存，回落全量流程。
	NodeCacheTTL = 6 * time.Hour
	// NodeCacheRefreshAfter 是软过期：客户端定时器发现缓存老于它就自动更新。
	NodeCacheRefreshAfter = 1 * time.Hour
	// NodeCacheLimit 是缓存节点数：下载测速后只保留最快的 5 个。
	// 用户明确要求「把下载速度最好 5 个，保留缓存节点」。
	NodeCacheLimit = 5
)

// NodeCache 是落盘结构。Nodes[i] 与 Bps[i] 一一对应。
type NodeCache struct {
	Key      string           `json:"key"`
	Country  string           `json:"country"`
	Source   string           `json:"source"`
	SavedAt  time.Time        `json:"saved_at"`
	Nodes    []map[string]any `json:"nodes"`
	Bps      []int64          `json:"bps"`
	TestedAt time.Time        `json:"tested_at"`
}

// NodeCacheKey 用「国家 + 订阅地址」做 key：换国家或换自定义订阅后不会误用
// 另一份订阅的节点。URL 用 sha1 前 8 位，避免把长地址/特殊字符塞进文件名。
func NodeCacheKey(country, subURL string) string {
	cc := strings.ToUpper(strings.TrimSpace(country))
	if cc == "" {
		cc = "DEFAULT"
	}
	h := sha1.Sum([]byte(strings.TrimSpace(subURL)))
	return cc + "-" + hex.EncodeToString(h[:])[:8]
}

func nodeCachePath(key string) string {
	dir := strings.TrimSpace(RankDir)
	if dir == "" || key == "" {
		return ""
	}
	return filepath.Join(dir, "subexit-nodes-"+key+".json")
}

// SaveNodes 写入缓存（失败只影响下次连接速度，不影响当前连接）。
func SaveNodes(c NodeCache) bool {
	p := nodeCachePath(c.Key)
	if p == "" || len(c.Nodes) == 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false
	}
	c.SavedAt = time.Now()
	if c.TestedAt.IsZero() {
		c.TestedAt = c.SavedAt
	}
	buf, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return false
	}
	// 先写临时文件再 rename：定时器刷新时正好被杀，不会留下半截 JSON。
	tmp := p + ".tmp"
	if os.WriteFile(tmp, buf, 0o644) != nil {
		return false
	}
	return os.Rename(tmp, p) == nil
}

// LoadNodes 读回有效缓存。不存在 / 损坏 / 硬过期 / 空都返回 false。
func LoadNodes(key string) (NodeCache, bool) {
	p := nodeCachePath(key)
	if p == "" {
		return NodeCache{}, false
	}
	buf, err := os.ReadFile(p)
	if err != nil {
		return NodeCache{}, false
	}
	var c NodeCache
	if json.Unmarshal(buf, &c) != nil || len(c.Nodes) == 0 {
		return NodeCache{}, false
	}
	if c.Key != key || time.Since(c.SavedAt) > NodeCacheTTL {
		return NodeCache{}, false
	}
	return c, true
}

// NodeCacheInfo 给 UI / 定时器看的缓存状态（JSON 字符串，gomobile 友好）。
//   - count: 缓存节点数
//   - stale: 是否该自动更新（空缓存或超过 NodeCacheRefreshAfter）
//   - ageSec / savedAt: 便于界面显示「xx 分钟前更新」
func NodeCacheInfo(key string) string {
	c, ok := LoadNodes(key)
	age := time.Duration(0)
	if ok {
		age = time.Since(c.SavedAt)
	}
	stale := !ok || age > NodeCacheRefreshAfter
	saved := ""
	if ok {
		saved = c.SavedAt.Format("2006-01-02 15:04")
	}
	buf, _ := json.Marshal(map[string]any{
		"ok":      ok,
		"count":   len(c.Nodes),
		"savedAt": saved,
		"ageSec":  int64(age.Seconds()),
		"stale":   stale,
		"ttlSec":  int64(NodeCacheTTL.Seconds()),
	})
	return string(buf)
}

// SelectTestedNodes 按测速结果挑出「真下过数据」的节点完整配置。
//
// ranked 里可能有 Bps=0 的（延迟通但下载失败）—— 这些不算「测试好」，
// 一律不进缓存。返回的 bps 与 nodes 下标对齐。
func SelectTestedNodes(nodes []map[string]any, ranked []RankResult, limit int) ([]map[string]any, []int64) {
	byName := make(map[string]map[string]any, len(nodes))
	for _, n := range nodes {
		if name, ok := n["name"].(string); ok && name != "" {
			byName[name] = n
		}
	}
	ordered := make([]RankResult, len(ranked))
	copy(ordered, ranked)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Bps > ordered[j].Bps })

	out := make([]map[string]any, 0, limit)
	bps := make([]int64, 0, limit)
	used := make(map[string]bool, limit)
	for _, r := range ordered {
		if r.Bps <= 0 || used[r.Name] {
			continue
		}
		n, found := byName[r.Name]
		if !found {
			continue
		}
		out = append(out, n)
		bps = append(bps, r.Bps)
		used[r.Name] = true
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, bps
}

// CacheSummary 给日志用的一句话。
func CacheSummary(c NodeCache) string {
	return fmt.Sprintf("%d 个已测节点，最近更新 %s", len(c.Nodes), c.SavedAt.Format("15:04"))
}

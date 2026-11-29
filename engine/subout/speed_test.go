package subout

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// TestRankCacheRoundTrip 验证测速缓存能存能读，并且真的改变了节点顺序。
//
// 这条缓存是「第二次连接不用等 20–40 秒」的全部依据：写不进去或读不回来，
// 用户每次连都得重新测速，体验会退化回第一版。
func TestRankCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	saved := RankDir
	RankDir = dir
	t.Cleanup(func() { RankDir = saved })

	ranked := []RankResult{
		{Name: "slow", Bps: 1000},
		{Name: "fast", Bps: 9000},
	}
	if !SaveRank("ZZ", ranked) {
		t.Fatal("测速结果没写进缓存")
	}
	got := LoadRank("ZZ")
	if len(got) != 2 {
		t.Fatalf("缓存读回来 %d 条，期望 2", len(got))
	}

	nodes := []map[string]any{
		{"name": "slow", "type": "vless", "server": "1.2.3.4", "port": 443},
		{"name": "other", "type": "vless", "server": "1.2.3.5", "port": 443},
		{"name": "fast", "type": "vless", "server": "1.2.3.6", "port": 443},
	}
	sorted := SortByRank(nodes, got)
	if len(sorted) != 3 {
		t.Fatalf("排序后节点数变了：%d", len(sorted))
	}
	if sorted[0]["name"] != "fast" {
		t.Fatalf("最快的没排第一，实际是 %v", sorted[0]["name"])
	}
	if sorted[len(sorted)-1]["name"] != "other" {
		t.Fatalf("没测到的节点应排最后，实际是 %v", sorted[len(sorted)-1]["name"])
	}
}

// TestSortByRankIgnoresBadOrder 验证即使缓存的顺序是乱的，也按速度重排
// （旧版本写进去的数据没排好，不能照着用）。
func TestSortByRankIgnoresBadOrder(t *testing.T) {
	nodes := []map[string]any{
		{"name": "a", "type": "vless"},
		{"name": "b", "type": "vless"},
	}
	ranked := []RankResult{{Name: "a", Bps: 10}, {Name: "b", Bps: 900}}
	sorted := SortByRank(nodes, ranked)
	if sorted[0]["name"] != "b" {
		t.Fatalf("没按速度重排，第一名是 %v", sorted[0]["name"])
	}
}

// CloseAllConnections 打到正确的路由上。
//
// 这条是「切完节点必须清理旧连接」的落地校验：mihomo 的 select 组只影响新建
// 连接，旧 TCP 还挂在被换掉的节点上（真机表现为「换了节点还是打不开网页」）。
// 接口写错（比如少了个 s、用了 POST）会静默失败，用户只会觉得「换节点没用」。
func TestCloseAllConnectionsRequestsDelete(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port := portOf(u.Host)

	if err := CloseAllConnections(port); err != nil {
		t.Fatalf("CloseAllConnections 返回错误：%v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("用了 %s，mihomo 只接受 DELETE", gotMethod)
	}
	if gotPath != "/connections" {
		t.Errorf("路径是 %q，want /connections", gotPath)
	}
}

// 端口非法时不能真的发请求，也不能 panic。
func TestCloseAllConnectionsNoPort(t *testing.T) {
	if err := CloseAllConnections(0); err != nil {
		t.Fatalf("端口为 0 应直接返回 nil，得到 %v", err)
	}
}

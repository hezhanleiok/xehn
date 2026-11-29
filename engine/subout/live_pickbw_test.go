package subout

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// 验证「按带宽挑前置」这条完整路径：真实订阅 + 真实内核 + 8 流精确测速。
//
// 要回答两个问题：
//  1. 测出来的数字是否终于到了「Mbps 量级」（旧代码是 236 KB/s）；
//  2. 4 个候选要多久（它跑在后台，但也不能拖到用户已经断开）。
func TestLivePickByBandwidth(t *testing.T) {
	if os.Getenv("XEHN_LIVE") != "1" {
		t.Skip("set XEHN_LIVE=1 to run")
	}
	nodes, err := liveNodes(t)
	if err != nil {
		t.Fatalf("拉订阅失败: %v", err)
	}
	kept, _, _, _, _ := ResolveNodeServers(nodes, true)
	ports := []int{freePort(), freePort(), freePort()}
	yamlText, err := BuildConfig(Options{
		TUNFD: 0, MTU: 1280,
		MixedPort: ports[0], DNSPort: ports[1], APIPort: ports[2],
		Proxies: kept, Group: "订阅出口",
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	SetLogf(func(s string) {})
	if err := Start(yamlText); err != nil {
		t.Fatalf("启动内核: %v", err)
	}
	defer Stop()
	for i := 0; i < 40; i++ {
		if ProbeController(ports[2]) == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	names := make([]string, 0, len(kept))
	for _, p := range kept {
		if n, _ := p["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	start := time.Now()
	ranked := PickByBandwidth(ports[2], ports[0], "订阅出口", names, 4)
	el := time.Since(start)
	fmt.Printf("\n== PickByBandwidth 4 个候选，耗时 %.1fs ==\n", el.Seconds())
	if len(ranked) == 0 {
		t.Fatal("一个都没测出带宽 —— 测速源仍然不可用")
	}
	for _, r := range ranked {
		fmt.Printf("  %-14s %7d KB/s（%.1f Mbps）\n", r.Name, r.Bps/1024, float64(r.Bps)*8/1e6)
	}
	if ranked[0].Bps < 1<<20 {
		t.Errorf("最快的只有 %d KB/s，低于 1 MB/s —— 测速仍然失真", ranked[0].Bps/1024)
	}
}

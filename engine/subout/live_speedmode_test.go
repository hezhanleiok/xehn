package subout

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// 对比「快速模式（单流 1.5s，无预热）」和「精确模式（4 流 + 预热）」的测量结果。
//
// 存在的理由：真机日志里 20 个节点「最快的」只有 236 KB/s，而同一批节点单独用
// 订阅模式能跑 300+ 兆。差两个数量级的测量值会让「按带宽挑前置」变成随机挑。
// 这条测试把两种模式的数字并排打出来，差值就是这次修复的收益。
func TestLiveSpeedMeasurementModes(t *testing.T) {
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
	// 先按延迟挑 3 个节点（延迟测试很快）。
	type cand struct {
		name string
		ms   int64
	}
	var cands []cand
	MeasureNodeDelaysStreamWith(ports[2], names,
		DelayProbe{URL: DelayProbeURL, Timeout: 8 * time.Second, Workers: 8},
		func(name string, ms int64) {
			if ms > 0 && len(cands) < 3 {
				cands = append(cands, cand{name, ms})
			}
		})
	if len(cands) == 0 {
		t.Fatal("没有可用节点")
	}

	pu, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ports[0]))
	if err != nil {
		t.Fatalf("解析代理地址: %v", err)
	}
	newCli := func() *http.Client {
		return &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true},
		}
	}
	for _, c := range cands {
		if err := SwitchGroup(ports[2], "订阅出口", c.name); err != nil {
			t.Logf("%s 切组失败: %v", c.name, err)
			continue
		}
		fast := downloadBps(newCli())
		exact := downloadBpsExact(newCli(), 4)
		ratio := 0.0
		if fast > 0 {
			ratio = float64(exact) / float64(fast)
		}
		fmt.Printf("%-14s 延迟%4dms  快速(单流) %7d KB/s   精确(4流) %7d KB/s   %.1fx\n",
			c.name, c.ms, fast/1024, exact/1024, ratio)
	}
}

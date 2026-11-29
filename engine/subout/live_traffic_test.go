package subout

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// 真实流量验证：延迟测试只证明「WS 握手能过」，不代表数据能搬。
//
// 0.2.85 真机问题二是「连上后一开始有数据、过一会儿上下行归 0」——那是
// Host 头随机导致的每条新连接独立失败。这条测试直接经 mixed-port 发真实
// HTTP 请求，并且**连续多次**（每次都是新建连接，都会重新抽一次 Host 头），
// 只有全部成功才能证明修复到位。
func TestLiveRealTraffic(t *testing.T) {
	if os.Getenv("XEHN_LIVE") != "1" {
		t.Skip("set XEHN_LIVE=1 to run")
	}
	nodes, err := liveNodes(t)
	if err != nil {
		t.Fatalf("拉订阅失败: %v", err)
	}
	kept, resolved, failed, _, _ := ResolveNodeServers(nodes, true)
	fmt.Printf("解析 %d 条，可用 %d 条（域名转 IP %d，留给内核 %d）\n", len(nodes), len(kept), resolved, failed)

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

	// 挑延迟最低的节点（用户就是「测延迟最低那个节点」遇到的问题）。
	names := make([]string, 0, len(kept))
	for _, p := range kept {
		if n, _ := p["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	best, bestMs := "", int64(1<<62)
	MeasureNodeDelaysStreamWith(ports[2], names,
		DelayProbe{URL: DelayProbeURL, Timeout: 10 * time.Second, Workers: 8},
		func(name string, ms int64) {
			if ms > 0 && ms < bestMs {
				best, bestMs = name, ms
			}
		})
	fmt.Printf("最快节点：%s %dms\n", best, bestMs)
	if best == "" {
		t.Fatal("没有可用节点，无法验证流量")
	}
	if err := SwitchGroup(ports[2], "订阅出口", best); err != nil {
		t.Fatalf("切组失败: %v", err)
	}

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ports[0]))
	cli := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true},
	}
	// 连续 10 次，每次新连接（DisableKeepAlives）—— 对应「用一会儿就归 0」。
	ok := 0
	for i := 1; i <= 10; i++ {
		req, _ := http.NewRequest(http.MethodGet, "https://www.gstatic.com/generate_204", nil)
		resp, err := cli.Do(req)
		if err != nil {
			fmt.Printf("  第 %2d 次失败: %v\n", i, err)
			continue
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		fmt.Printf("  第 %2d 次 HTTP=%d 读到 %d 字节\n", i, resp.StatusCode, n)
		if resp.StatusCode == 204 || resp.StatusCode == 200 {
			ok++
		}
	}
	fmt.Printf("结果：%d/10 次真实请求成功\n", ok)
	if ok < 10 {
		t.Fatalf("真实流量只有 %d/10 成功", ok)
	}
}

package subout

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// 诊断：经真实订阅节点，哪些「大文件测速源」真的能下。
//
// 背景：现有 speedURLs 三个源在真机上全部失败（cachefly 读到 24 字节就 EOF、
// tele2 返回 400、cloudflare 直接 EOF）。如果测速源本身不可用，
// 「按带宽挑前置」拿到的就是垃圾数据 —— 出口被钉在一个随机节点上，
// 用户看到的就是「订阅 + 出口只有几兆」。
func TestLiveSpeedTargets(t *testing.T) {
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
	best, bestMs := "", int64(1<<62)
	MeasureNodeDelaysStreamWith(ports[2], names,
		DelayProbe{URL: DelayProbeURL, Timeout: 8 * time.Second, Workers: 8},
		func(name string, ms int64) {
			if ms > 0 && ms < bestMs {
				best, bestMs = name, ms
			}
		})
	if best == "" {
		t.Fatal("没有可用节点")
	}
	fmt.Printf("最快节点：%s %dms\n", best, bestMs)
	if err := SwitchGroup(ports[2], "订阅出口", best); err != nil {
		t.Fatalf("切组: %v", err)
	}

	pu, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ports[0]))
	cli := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true},
	}
	targets := []string{
		"http://cachefly.cachefly.net/10mb.test",
		"http://speedtest.tele2.net/10MB.zip",
		"https://speed.cloudflare.com/__down?bytes=20000000",
		"https://proof.ovh.net/files/10Mb.dat",
		"https://ash-speed.hetzner.com/10MB.bin",
		"https://speedtest.chi01.softlayer.com/downloadfiles/10MB.bin",
		"https://download.thinkbroadband.com/10MB.zip",
		"https://www.gstatic.com/generate_204",
		"https://www.cloudflare.com/cdn-cgi/trace",
		"https://ipinfo.io/json",
	}
	for _, u := range targets {
		start := time.Now()
		resp, gerr := cli.Get(u)
		if gerr != nil {
			fmt.Printf("  %-58s 失败: %v\n", u, gerr)
			continue
		}
		// 读 1.2 秒看能搬多少（小文件会读完）
		deadline := time.Now().Add(1200 * time.Millisecond)
		buf := make([]byte, 32<<10)
		var n int64
		for time.Now().Before(deadline) {
			k, rerr := resp.Body.Read(buf)
			n += int64(k)
			if rerr != nil {
				break
			}
		}
		resp.Body.Close()
		el := time.Since(start).Seconds()
		fmt.Printf("  %-58s HTTP=%d  %6.1f KB  %.0f KB/s\n",
			u, resp.StatusCode, float64(n)/1024, float64(n)/1024/el)
	}

	// 唯一可用的源：量一下「单流 vs 多流」到底差多少 —— 这就是修复的收益上限。
	fmt.Println("\n== proof.ovh.net：单流 vs 多流（各预热 500ms + 计时 3s）==")
	for _, streams := range []int{1, 2, 4, 8} {
		bps := measureRaw(cli, "https://proof.ovh.net/files/10Mb.dat", 3*time.Second, 16<<10, streams)
		fmt.Printf("  %d 流：%6d KB/s（%.1f Mbps）\n", streams, bps/1024, float64(bps)*8/1e6)
	}
}

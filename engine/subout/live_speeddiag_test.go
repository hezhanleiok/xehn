package subout

import (
	"fmt"

	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// 诊断：逐个测速源、逐个模式，把真实数字打出来。
//
// 目的：找出「为什么快速模式只有几十 KB/s」——是节点真的慢，还是测速方法
// （HTTP/80 被限速、64KB 缓冲憋住、单流窗口）的问题。
func TestLiveSpeedSourceDiag(t *testing.T) {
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
	newCli := func() *http.Client {
		return &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true},
		}
	}

	sources := append([]string{}, speedURLs...)
	sources = append(sources, "https://speed.cloudflare.com/__down?bytes=100000000")
	for _, u := range sources {
		// 单流、8 秒窗口、16KB 缓冲 —— 排除「缓冲憋住」和「窗口太短」两个因素。
		bps := measureRaw(newCli(), u, 8*time.Second, 16<<10, 1)
		// 4 流
		multi := measureRaw(newCli(), u, 4*time.Second, 16<<10, 4)
		fmt.Printf("  %-56s 单流 %7d KB/s   4流 %7d KB/s\n", u, bps/1024, multi/1024)
	}
}

// measureRaw 用指定窗口/缓冲/流数测一次真实下载速率。
func measureRaw(cli *http.Client, u string, window time.Duration, bufSize, streams int) int64 {
	type res struct {
		n   int64
		err string
	}
	out := make(chan res, streams)
	for i := 0; i < streams; i++ {
		go func() {
			resp, err := cli.Get(u)
			if err != nil {
				out <- res{err: "get: " + err.Error()}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				out <- res{err: fmt.Sprintf("http %d", resp.StatusCode)}
				return
			}
			buf := make([]byte, bufSize)
			// 预热 500ms：只吞数据、不计时。
			warmEnd := time.Now().Add(500 * time.Millisecond)
			var warm int64
			for time.Now().Before(warmEnd) {
				k, e := resp.Body.Read(buf)
				warm += int64(k)
				if e != nil {
					out <- res{n: 0, err: "warm eof after " + fmt.Sprint(warm)}
					return
				}
			}
			deadline := time.Now().Add(window)
			var n int64
			for time.Now().Before(deadline) {
				k, e := resp.Body.Read(buf)
				n += int64(k)
				if e != nil {
					break
				}
			}
			out <- res{n: n}
		}()
	}
	var total int64
	var firstErr string
	for i := 0; i < streams; i++ {
		r := <-out
		total += r.n
		if r.err != "" && firstErr == "" {
			firstErr = r.err
		}
	}
	if total <= 0 {
		if firstErr != "" {
			fmt.Printf("      ↳ %s\n", firstErr)
		}
		return 0
	}
	return int64(float64(total) / window.Seconds())
}

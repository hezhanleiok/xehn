package subout

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// 真机复现用：拉真实订阅、起临时内核、打 /proxies/{name}/delay。
// 只在 XEHN_LIVE=1 时跑（默认 skip，不拖慢 CI）。
func TestLiveSubscriptionDelay(t *testing.T) {
	if os.Getenv("XEHN_LIVE") != "1" {
		t.Skip("set XEHN_LIVE=1 to run against the live subscription")
	}
	subURL := os.Getenv("XEHN_SUB_URL")
	if subURL == "" {
		subURL = "https://mihomo.xiaolei.qzz.io/f42cc5e2-5342-413b-af0e-fce43c2866e1/sub?target=vg"
	}
	cli := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, subURL, nil)
	req.Header.Set("User-Agent", "clash.meta")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("拉订阅失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	nodes, format, err := ParseSubscriptionWithSecret(raw, "")
	if err != nil {
		t.Fatalf("解析失败(%s): %v", format, err)
	}
	kept, resolved, failed, _, _ := ResolveNodeServers(nodes, true)
	fmt.Printf("解析 %d 条，可用 %d 条（域名转 IP %d，留给内核 %d）\n", len(nodes), len(kept), resolved, failed)

	ports := []int{freePort(), freePort(), freePort()}
	yamlText, err := BuildConfig(Options{
		TUNFD:     0,
		MTU:       1280,
		MixedPort: ports[0],
		DNSPort:   ports[1],
		APIPort:   ports[2],
		Proxies:   kept,
		Group:     "订阅出口",
	})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if os.Getenv("XEHN_DUMP_CFG") == "1" {
		fmt.Println(yamlText)
	}
	SetLogf(func(s string) { fmt.Println("  " + s) })
	if err := Start(yamlText); err != nil {
		t.Fatalf("启动内核失败: %v", err)
	}
	defer Stop()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ProbeController(ports[2]) == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	for i, p := range kept {
		if i >= 6 {
			break
		}
		b, _ := json.Marshal(p)
		fmt.Printf("NODE %d: %s\n", i, string(b))
	}
	names := make([]string, 0, len(kept))
	for _, p := range kept {
		if n, _ := p["name"].(string); n != "" {
			names = append(names, n)
		}
	}
	if n := os.Getenv("XEHN_LIMIT"); n != "" {
		var lim int
		fmt.Sscanf(n, "%d", &lim)
		if lim > 0 && lim < len(names) {
			names = names[:lim]
		}
	}
	serverOf := map[string]string{}
	for _, p := range kept {
		n, _ := p["name"].(string)
		sv, _ := p["server"].(string)
		serverOf[n] = sv
	}
	// 用**真实实现**（MeasureNodeDelaysStreamWith）跑，而不是手拼 URL ——
	// 2026-11-28 的 0/63 就是手拼逻辑里的双重格式化 bug，手拼测试会漏掉它。
	var (
		mu     sync.Mutex
		got    = map[string]int64{}
		reason = map[string]string{}
	)
	MeasureNodeDelaysStreamWith(ports[2], names, DelayProbe{
		URL:     DelayProbeURL,
		Timeout: 10 * time.Second,
		Workers: 8,
		OnReason: func(name, why string) {
			mu.Lock()
			reason[name] = why
			mu.Unlock()
		},
	}, func(name string, ms int64) {
		mu.Lock()
		got[name] = ms
		mu.Unlock()
	})
	okCount := 0
	for _, name := range names {
		mu.Lock()
		ms, why := got[name], reason[name]
		mu.Unlock()
		mark := "超时"
		if ms > 0 {
			mark = fmt.Sprintf("%dms", ms)
			okCount++
		}
		fmt.Printf("%-16s %-40s %s %s\n", name, serverOf[name], mark, why)
	}
	fmt.Printf("结果：%d/%d 有响应\n", okCount, len(names))

}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

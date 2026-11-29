package engine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// WARP 上下行吞吐实测：默认跳过，WARP_LIVE=1 才跑。
//
//	$env:WARP_LIVE='1'; go test -run TestLiveThroughput -v -timeout 400s .
//
// 存在的理由：用户报「下行 700-800 兆很好，上行只有几兆」。上下行是两条完全
// 不同的代码路径（上行 = tun 读 → 加密 → bind.Send；下行 = bind.receive →
// 解密 → tun 写），只看下行分不出瓶颈在哪。这条测试把两个方向分开量，
// 并且**多流**（单条 TCP 在 250ms RTT 上本来就受窗口限制，量到的是窗口不是链路）。
//
// 口径：每轮发一个固定大小的请求，**只有成功收完/传完才计入**，所以数字是
// 「真实搬运的字节 / 墙钟时间」，不含建立连接的开销。
func TestLiveThroughput(t *testing.T) {
	if os.Getenv("WARP_LIVE") != "1" {
		t.Skip("设置 WARP_LIVE=1 才跑真实连接测试")
	}
	account := os.Getenv("WARP_ACCOUNT_JSON")
	if account == "" {
		for _, p := range []string{`d:\xhwarp\warp-client\warpscout-account.json`} {
			if b, err := os.ReadFile(p); err == nil {
				account = string(b)
				t.Logf("使用桌面版账号文件: %s", p)
				break
			}
		}
	}
	proto := os.Getenv("WARP_LIVE_PROTO")
	if proto == "" {
		proto = "awg"
	}

	b := newWarpBackend(t.TempDir())
	if account != "" {
		b.SetAccountJSON(account)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if _, err := b.Connect(ctx, Request{Proto: proto, MTU: 1280}, func(m string) { t.Logf("  | %s", m) }); err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	defer b.Close()
	socks := b.SocksAddr()
	if socks == "" {
		t.Fatal("没有 SOCKS 端口")
	}
	proxyURL, _ := url.Parse("socks5://" + socks)

	const streams = 6
	const dur = 6 * time.Second

	down := pump(t, proxyURL, streams, dur, func(cli *http.Client) int64 {
		resp, err := cli.Get("https://speed.cloudflare.com/__down?bytes=25000000")
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		n, _ := io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != 200 || n < 20_000_000 {
			return 0 // 不完整的流不计入，否则「断流」会被算成「慢」
		}
		return n
	})

	// 上传：每次 POST 8 MB 随机数据，Cloudflare 的 __up 会读完并回 200。
	payload := bytes.Repeat([]byte("x"), 8<<20)
	up := pump(t, proxyURL, streams, dur, func(cli *http.Client) int64 {
		req, err := http.NewRequest(http.MethodPost, "https://speed.cloudflare.com/__up",
			bytes.NewReader(payload))
		if err != nil {
			return 0
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := cli.Do(req)
		if err != nil {
			return 0
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return 0
		}
		return int64(len(payload))
	})

	mbps := func(n int64) float64 { return float64(n) / dur.Seconds() * 8 / 1e6 }
	t.Logf("==> 下行 %.1f Mbps（%.1f MB/s，%d 条流）", mbps(down), float64(down)/dur.Seconds()/1e6, streams)
	t.Logf("==> 上行 %.1f Mbps（%.1f MB/s，%d 条流）", mbps(up), float64(up)/dur.Seconds()/1e6, streams)
	if up > 0 && down > 0 && down/up > 20 {
		t.Errorf("上下行严重不对称：下行是上行的 %.0f 倍 —— 上行路径有问题", float64(down)/float64(up))
	}
}

// pump 并发跑 n 条流，持续 dur，返回累计成功搬运的字节数。
func pump(t *testing.T, proxyURL *url.URL, n int, dur time.Duration, one func(*http.Client) int64) int64 {
	t.Helper()
	var total atomic.Int64
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cli := &http.Client{
				Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if v := one(cli); v > 0 {
					total.Add(v)
				} else {
					// 失败就歇一下，避免空转把 CPU 打满掩盖真实数字
					time.Sleep(100 * time.Millisecond)
				}
			}
		}()
	}
	time.Sleep(dur)
	close(stop)
	wg.Wait()
	return total.Load()
}

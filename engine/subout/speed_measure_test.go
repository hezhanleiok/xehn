package subout

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 本地「限速下载」服务器：按 chunkSize/interval 的节奏吐数据，模拟一条真实链路。
//
// 用它才能把「慢启动被窗口钉住」这件事变成可重复的测试 —— 真机复现要起内核、
// 拉订阅、还要网络配合。
func rateLimitedServer(t *testing.T, totalBytes, chunkSize int, interval time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		chunk := make([]byte, chunkSize)
		sent := 0
		for sent < totalBytes {
			n, err := w.Write(chunk)
			if err != nil {
				return
			}
			sent += n
			w.(http.Flusher).Flush()
			time.Sleep(interval)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// 快节点（文件在预热阶段就读完）不能被判 0。
//
// 旧实现里预热循环遇到 EOF 直接 return，counts 保持 0 —— 结果是「越快的节点
// 越容易被判成测不出来」。真机上 10 MB 的测速文件在 200 Mbps 上 0.4 秒就读完，
// 正好落在预热窗口里。
func TestDownloadBpsMultiOneFastStreamIsNotZero(t *testing.T) {
	// 128 KB，一次就能吐完：预热阶段必然 EOF。
	srv := rateLimitedServer(t, 128<<10, 128<<10, 0)
	bps := downloadBpsMultiOne(srv.Client(), srv.URL, 2)
	if bps <= 0 {
		t.Fatalf("快速读完的流被判 0 —— 快节点会被当成测不出来")
	}
	t.Logf("128KB 瞬时返回 → %d KB/s", bps/1024)
}

// 多流的测量值必须显著高于单流。
//
// 这条钉住「必须多流」这个结论：如果以后有人把它改回单流，
// 这条测试会因为 4 流不比 1 流快而失败。
func TestDownloadBpsMultiOneScalesWithStreams(t *testing.T) {
	// 每秒 40 块 × 16KB ≈ 640 KB/s 的源，总量给足（不会 EOF）。
	srv := rateLimitedServer(t, 64<<20, 16<<10, 25*time.Millisecond)

	one := downloadBpsMultiOne(srv.Client(), srv.URL, 1)
	four := downloadBpsMultiOne(srv.Client(), srv.URL, 4)
	if one <= 0 || four <= 0 {
		t.Fatalf("测量失败：单流=%d 四流=%d", one, four)
	}
	t.Logf("单流 %d KB/s，4 流 %d KB/s（%.1fx）", one/1024, four/1024, float64(four)/float64(one))
	if four < one*2 {
		t.Fatalf("4 流只有单流的 %.1f 倍，多流没有生效", float64(four)/float64(one))
	}
}

// 预热确实让「首段慢、之后快」的链路测出更高数字。
//
// 模拟慢启动：前 400ms 只给很慢的速率，之后放开。旧实现（无预热、直接计时）
// 会把这段慢速算进平均值，量出来的就是「窗口/RTT」而不是链路带宽。
func TestDownloadBpsOneWarmupHelpsSlowStart(t *testing.T) {
	slowUntil := time.Now().Add(400 * time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 16<<10)
		for {
			n, err := w.Write(chunk)
			if err != nil {
				return
			}
			_ = n
			w.(http.Flusher).Flush()
			// 前 400ms 每块等 40ms（≈400 KB/s），之后每块等 2ms（≈8 MB/s）。
			if time.Now().Before(slowUntil) {
				time.Sleep(40 * time.Millisecond)
			} else {
				time.Sleep(2 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()

	bps := downloadBpsOne(srv.Client(), srv.URL)
	if bps <= 0 {
		t.Fatal("测速返回 0")
	}
	// 无预热时平均会被前 400ms 拖到 ~500 KB/s；预热后应明显更高。
	if bps < 1_200_000 {
		t.Fatalf("预热后仍只有 %d KB/s，慢启动没有被排除在计时窗口外", bps/1024)
	}
	t.Logf("预热后 %d KB/s", bps/1024)
}

// 测速源列表的第一位必须是实测可用的那个。
//
// 2026-11-29 真机：三个旧源全灭（cachefly 返回 200 但零字节、tele2 超时、
// cloudflare EOF），downloadBps 全返回 0 —— 「按带宽挑前置」拿到全零，
// 出口被钉在延迟第一的节点上。这条测试防止有人把 proof.ovh.net 挪走。
func TestSpeedURLsPreferWorkingSource(t *testing.T) {
	if len(speedURLs) == 0 {
		t.Fatal("speedURLs 为空")
	}
	if speedURLs[0] != "https://proof.ovh.net/files/10Mb.dat" {
		t.Fatalf("第一位测速源是 %q，实测唯一可用的是 proof.ovh.net", speedURLs[0])
	}
}

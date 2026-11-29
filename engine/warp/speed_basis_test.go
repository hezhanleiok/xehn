package warp

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// 这一组用例锁住「量带宽必须多流」这条约束（2026-11-29 真机根因）。
//
// 问题的形状：单流在 RTT≈250ms 的跨境链路上，1 秒窗口只够 4 个往返，
// 量到的是 min(rcv窗口, cwnd)/RTT —— 不是带宽。用它做「要不要换协议」
// 的判据，会把 39 Mbps 的 awg 判成偏慢（164 KB/s），换成 2 Mbps 的 masque。
//
// 真机日志（同一时刻、同一条 awg 上游）：
//
//	[psiphon] 8.6.112.86:2408 上游实测 ≈4877 KB/s，达标          ← 4 流
//	[tunnel] 当前 awg 上游单流 ≈164 KB/s（偏慢），自动对比 masque 提速… ← 1 流
//
// 这类 bug 的特点是「代码能编、测试能过、日志自洽」，只有拿两个数字放一起
// 对照才看得出来。所以用源码扫描把它钉住，避免以后又有人图快写单流。

// countSingleStreamProbes 数出生产代码里「1 条流」的测速调用点。
//
// 只扫非测试文件：测试里为了构造场景用单流是合理的。
func countSingleStreamProbes(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读不到 %s：%v", path, err)
	}
	src := string(data)
	// speedProbeVia(..., 1, ...) 或 speedProbeViaTO(..., 1, ...)
	re := regexp.MustCompile(`speedProbeVia(?:TO)?\([^)]*?,\s*1\s*,`)
	// 注释里的说明不算调用点：逐行剔除纯注释行。
	n := 0
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		if re.MatchString(line) {
			n++
		}
	}
	return n
}

// 生产代码里不允许再用单流测速做「带宽」判断。
func TestNoSingleStreamBandwidthProbeInProduction(t *testing.T) {
	// psiphon.go / tunnel.go 是历史上出问题的地方，重点盯这两处。
	for _, f := range []string{"psiphon.go", "tunnel.go"} {
		if n := countSingleStreamProbes(t, f); n > 0 {
			t.Errorf("%s 里有 %d 处单流测速：单流量到的是 TCP 窗口/RTT，不是带宽。"+
				"量带宽请用 measureUnderlayBps（4 流、500ms 预热、1.2s 窗口）", f, n)
		}
	}
}

// measureUnderlaySingleBps 必须保持删除状态：它是本次 bug 的直接来源。
func TestSingleStreamHelperStaysDeleted(t *testing.T) {
	data, err := os.ReadFile("tunnel.go")
	if err != nil {
		t.Fatalf("读不到 tunnel.go：%v", err)
	}
	src := string(data)
	// 函数定义（不是注释里的提及）不能再出现。
	if regexp.MustCompile(`(?m)^func measureUnderlaySingleBps\(`).MatchString(src) {
		t.Fatal("measureUnderlaySingleBps 又被加回来了：单流测速会把快协议误判成慢协议，" +
			"导致每次连接都降级到 masque（见 psiphon.go 里 4877 vs 164 的对照）")
	}
}

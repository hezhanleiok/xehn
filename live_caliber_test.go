package main

import (
	"io"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestLiveCaliberComparison is a manual check, not a gate: point it at a
// running mihomo mixed port and it reports the same tunnel under both calibers
// plus an independent long-transfer reference.
//
//	XEHN_LIVE_MIXED=17893 go test . -run TestLiveCaliberComparison -v
//
// It exists because the whole point of the change is a number, and a unit test
// can only assert the shape. The reference is a 100 MB transfer averaged over
// its whole duration — long enough that slow start cannot decide it.
func TestLiveCaliberComparison(t *testing.T) {
	port := os.Getenv("XEHN_LIVE_MIXED")
	if port == "" {
		t.Skip("set XEHN_LIVE_MIXED=<mixed port> to compare calibers on a live tunnel")
	}
	mixed, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("bad XEHN_LIVE_MIXED: %v", err)
	}

	// The old path, verbatim: 256 KiB through io.Copy, bytes over elapsed.
	oldBps := legacyDownBps(mixed, 256<<10, 25*time.Second)

	// The shipped path.
	newBps, err := probeThroughput(mixed, connectCapBytes, 25*time.Second)
	if err != nil {
		t.Fatalf("probeThroughput: %v", err)
	}

	// Independent reference.
	refBps := legacyDownBps(mixed, 100<<20, 90*time.Second)

	t.Logf("old caliber (256 KiB, n/elapsed): %6d KB/s", oldBps/1024)
	t.Logf("new caliber (steady median):      %6d KB/s", newBps/1024)
	t.Logf("reference (100 MB whole average): %6d KB/s", refBps/1024)
	if oldBps > 0 && newBps > 0 && refBps > 0 {
		t.Logf("old off by %.1fx, new off by %.1fx",
			float64(refBps)/float64(oldBps), float64(refBps)/float64(newBps))
	}
}

// legacyDownBps is the caliber this change replaced, kept here so the
// comparison is against the real thing and not a paraphrase of it.
func legacyDownBps(mixedPort, want int, timeout time.Duration) int64 {
	client := newProxyHTTPClient(mixedPort, timeout)
	for i := 0; i <= len(throughputFallbackURLs); i++ {
		req, err := newThroughputProbeRequest(i, want)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			continue
		}
		start := time.Now()
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, int64(want)))
		elapsed := time.Since(start).Seconds()
		resp.Body.Close()
		if n > 0 && elapsed > 0 {
			return int64(float64(n) / elapsed)
		}
	}
	return 0
}

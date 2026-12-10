package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The connect-time number is what the user reads ("下行实测 ≈ N KB/s"), what
// the relay ranking stores, and what decides "固定节点偏慢". All three inherited
// a single figure: bytes divided by the whole transfer's elapsed time. On a
// 100 Mbit/s tunnel that number was 542 KB/s, because the transfer it measured
// (128 KiB) finished inside TCP slow start. These tests hold the path to the
// steady-state caliber so it cannot quietly slide back.

func readSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func TestThroughputAttemptUsesSteadyCaliber(t *testing.T) {
	body := readSource(t, "client.go")
	if !strings.Contains(body, "sampleSteady(resp.Body, connectWarmup, connectSeg, connectWindow") {
		t.Error("throughputAttemptOnce no longer reads through sampleSteady: the reported speed is " +
			"back to bytes/elapsed, which measures TCP slow start rather than the tunnel")
	}
	if strings.Contains(body, "io.Copy(io.Discard, io.LimitReader(resp.Body") {
		t.Error("io.Copy(io.Discard, io.LimitReader(...)) is back in client.go: a fixed payload " +
			"averaged over its own elapsed time cannot describe a tunnel that outlives it")
	}
}

func TestOpenVPNNodeProbeUsesSteadyCaliber(t *testing.T) {
	body := readSource(t, "probe_openvpn.go")
	if !strings.Contains(body, "sampleSteady(resp.Body, probeSampleWarmup, probeSampleSeg") {
		t.Error("probeDownloadFrom no longer reads through sampleSteady: relay ranking is back to " +
			"a whole-transfer average, so a relay is ranked by how fast it left slow start")
	}
}

// TestConnectGateIsBelowTheSpeedFloors keeps the two questions apart. The gate
// asks "does this tunnel move bytes"; the floors ask "is it fast enough to
// browse". A gate set at or above a floor turns every slow-but-working relay
// into "隧道能握手但无法传输数据" before the speed logic ever sees it.
func TestConnectGateIsBelowTheSpeedFloors(t *testing.T) {
	if connectGateBytes >= openvpnMinBps {
		t.Fatalf("connect gate %d B >= openvpnMinBps %d B/s: a slow-but-working relay fails "+
			"as unusable instead of being ranked low", connectGateBytes, openvpnMinBps)
	}
	if connectGateBytes >= warpMinBps {
		t.Fatalf("connect gate %d B >= warpMinBps %d B/s", connectGateBytes, warpMinBps)
	}
}

// TestConnectWindowIsShortEnoughToConnect bounds the cost of measuring properly.
// Every connect now spends the window on a transfer; if that grows past a couple
// of seconds it shows up as "连接变慢了" for every user, on every attempt.
func TestConnectWindowIsShortEnoughToConnect(t *testing.T) {
	total := connectWarmup + connectWindow
	if total > 2*time.Second {
		t.Fatalf("connect-time sampling takes %v; the whole point of the 128 KiB payload was that "+
			"a connect must not wait on its own measurement", total)
	}
	if total < 3*connectSeg {
		t.Fatalf("connect window %v holds fewer than %d segments of %v; a median over fewer is "+
			"a single sample wearing a median's name", total, 3, connectSeg)
	}
}

// TestConnectCaliberKeepsEnoughForAMedian is the arithmetic behind the constant
// above: warmup must outlast slow start on the links this program carries, and
// the window must hold enough segments for the median to reject one outlier.
func TestConnectCaliberKeepsEnoughForAMedian(t *testing.T) {
	if connectWarmup < 400*time.Millisecond {
		t.Fatalf("warmup %v is too short to leave slow start on a public relay", connectWarmup)
	}
	if segs := int(connectWindow / connectSeg); segs < 3 {
		t.Fatalf("window/seg = %d segments, want at least 3", segs)
	}
}

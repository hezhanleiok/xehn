package main

import (
	"strings"
	"testing"
	"time"
)

// rateFromTotals is the fix for the traffic card showing nonsense speeds. The
// core's /traffic stream carries per-event "up"/"down" fields that are the delta
// of mihomo's last accounting window, not the throughput of the transfer in
// flight; painting those as the live rate is what made a 12 MB/s session read
// "20-30 Mbps down / 120+ up".

func TestRateFromTotalsDifferencesTheCounters(t *testing.T) {
	var m natModel
	t0 := time.Unix(1000, 0)

	// First sample: no rate is knowable, both directions must read -1 so the
	// caller paints nothing instead of a spike.
	if up, down := m.rateFromTotals(1000, 5000, t0); up != -1 || down != -1 {
		t.Fatalf("first sample must report no rate, got up=%d down=%d", up, down)
	}

	// 2 s later, 2 MB up and 24 MB down: 1 MB/s and 12 MB/s.
	up, down := m.rateFromTotals(1000+2*1024*1024, 5000+24*1024*1024, t0.Add(2*time.Second))
	if want := int64(1024 * 1024); up != want {
		t.Errorf("up = %d, want %d", up, want)
	}
	if want := int64(12 * 1024 * 1024); down != want {
		t.Errorf("down = %d, want %d", down, want)
	}

	// Session totals track the counters, not the rate.
	if m.sessionDown != 5000+24*1024*1024 {
		t.Errorf("sessionDown = %d, want the cumulative counter", m.sessionDown)
	}
}

func TestRateFromTotalsIgnoresTooShortAWindow(t *testing.T) {
	var m natModel
	t0 := time.Unix(2000, 0)
	m.rateFromTotals(0, 0, t0)
	// 0.2 s apart: dividing by that turns ordinary jitter into a wild rate.
	if up, down := m.rateFromTotals(0, 100, t0.Add(200*time.Millisecond)); up != -1 || down != -1 {
		t.Fatalf("a 0.2s window must not produce a rate, got up=%d down=%d", up, down)
	}
}

func TestRateFromTotalsHandlesCounterReset(t *testing.T) {
	var m natModel
	t0 := time.Unix(3000, 0)
	m.rateFromTotals(9<<30, 40<<30, t0)
	// A reconnect restarts mihomo's counters; a negative delta must not be
	// reported as a huge negative rate or a wrapped positive one.
	up, down := m.rateFromTotals(1024, 2048, t0.Add(2*time.Second))
	if up != -1 || down != -1 {
		t.Fatalf("counter reset must suppress the rate, got up=%d down=%d", up, down)
	}
	// The sample after the reset establishes a new baseline.
	if up, down := m.rateFromTotals(1024+1024, 2048+2048, t0.Add(4*time.Second)); up != 512 || down != 1024 {
		t.Fatalf("after reset: up=%d down=%d, want 512/1024", up, down)
	}
}

// The painter must only show non-negative samples: -1 means "unknown" and used
// to reach the rate tiles as a negative bar.
func TestNegativeRateIsFilteredByTheCaller(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	body := funcBody(src, "func (u *natUI) statusLoop(")
	if body == "" {
		t.Fatal("statusLoop not found")
	}
	if !strings.Contains(body, "rateFromTotals(") || !strings.Contains(body, "if up >= 0 && down >= 0") {
		t.Fatal("statusLoop must gate the sampled rate on `up >= 0 && down >= 0` before appending it")
	}
}

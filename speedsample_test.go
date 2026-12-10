package main

import (
	"io"
	"testing"
	"time"
)

func TestMedianMbps(t *testing.T) {
	cases := []struct {
		name string
		in   []float64
		want float64
	}{
		{"empty", nil, 0},
		{"single", []float64{42}, 42},
		{"odd", []float64{30, 10, 20}, 20},
		{"even", []float64{10, 20, 30, 40}, 25},
		// One stalled segment must not drag the median the way a mean would.
		{"stall outlier", []float64{100, 102, 98, 101, 3}, 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := medianMbps(tc.in); got != tc.want {
				t.Fatalf("medianMbps(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// pacedReader delivers a fixed chunk every delay, then EOF — a stand-in for a
// tunnel carrying a steady download.
type pacedReader struct {
	chunk     []byte
	delay     time.Duration
	remaining int
}

func (r *pacedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	r.remaining--
	n := copy(p, r.chunk)
	return n, nil
}

func TestCollectSegmentsSteady(t *testing.T) {
	// ~32KB every 2ms ≈ 128 Mbit/s. Warmup 30ms, 20ms segments, 120ms window.
	r := &pacedReader{chunk: make([]byte, 32<<10), delay: 2 * time.Millisecond, remaining: 200}
	segs := collectSegments(r, 30*time.Millisecond, 20*time.Millisecond, 120*time.Millisecond)
	if len(segs) < 2 {
		t.Fatalf("expected several steady segments, got %d", len(segs))
	}
	m := medianMbps(segs)
	if m < 60 || m > 220 {
		t.Fatalf("median %v Mbit/s outside the plausible band for a ~128 Mbit/s stream", m)
	}
}

func TestCollectSegmentsStalledYieldsNothing(t *testing.T) {
	// EOF arrives before warmup elapses: the tunnel never proved steady state,
	// so there must be no sample (unmeasured), not a fabricated zero-capacity one.
	r := &pacedReader{chunk: make([]byte, 1024), delay: time.Millisecond, remaining: 3}
	segs := collectSegments(r, time.Hour, 20*time.Millisecond, 120*time.Millisecond)
	if len(segs) != 0 {
		t.Fatalf("a stream that never warms up must yield no segments, got %v", segs)
	}
	if m := medianMbps(segs); m != 0 {
		t.Fatalf("median of no segments = %v, want 0", m)
	}
}

func TestCollectSegmentsDoesNotMutateInput(t *testing.T) {
	in := []float64{50, 10, 40, 20, 30}
	_ = medianMbps(in)
	for i, want := range []float64{50, 10, 40, 20, 30} {
		if in[i] != want {
			t.Fatalf("medianMbps reordered its input: %v", in)
		}
	}
}

// startupReader models a link in TCP slow start: a first phase at a fraction of
// the rate the link settles at, then the steady rate. This is the shape that
// made the old n/elapsed probe report 542 KB/s on a tunnel carrying 100 Mbit/s.
type startupReader struct {
	slowChunk []byte
	slowDelay time.Duration
	slowLeft  int
	fastChunk []byte
	fastDelay time.Duration
	fastLeft  int
}

func (r *startupReader) Read(p []byte) (int, error) {
	var (
		chunk []byte
		delay time.Duration
	)
	switch {
	case r.slowLeft > 0:
		r.slowLeft--
		chunk, delay = r.slowChunk, r.slowDelay
	case r.fastLeft > 0:
		r.fastLeft--
		chunk, delay = r.fastChunk, r.fastDelay
	default:
		return 0, io.EOF
	}
	time.Sleep(delay)
	return copy(p, chunk), nil
}

// TestSteadyBpsPrefersMedianOverAverage pins the choice that fixes the 22x
// understatement: when segments exist, the answer is their median, never
// bytes/elapsed. Hand-built so it is exact and instant.
func TestSteadyBpsPrefersMedianOverAverage(t *testing.T) {
	s := steadySample{Segs: []float64{98, 100, 102}, Bytes: 1 << 20, Steady: true}
	// bytes/elapsed over a 10s read would say 0.8 Mbit/s; the segments say 100.
	if got := s.bps(10 * time.Second); got != 12500000 {
		t.Fatalf("bps = %d, want the 100 Mbit/s median (12500000), not the 0.8 Mbit/s average", got)
	}
	// No segments: fall back to the whole-read average, which is a floor.
	floor := steadySample{Bytes: 1 << 20}
	if got := floor.bps(time.Second); got != 1<<20 {
		t.Fatalf("fallback bps = %d, want the whole-read average %d", got, 1<<20)
	}
}

// TestSteadyCaliberSeesPastSlowStart is the end-to-end shape of the bug: a link
// that spends its first second at 800 KB/s and then runs at 64 MB/s. The old
// caliber — a small fixed payload averaged over its own elapsed time — landed
// inside the slow phase and called it the rate. The steady caliber drops the
// warmup and reports what the link settles at.
func TestSteadyCaliberSeesPastSlowStart(t *testing.T) {
	if testing.Short() {
		t.Skip("takes ~1.5s of real time")
	}
	r := &startupReader{
		// 8 KiB every 10ms = 800 KB/s for 1000ms (~800 KB of slow start).
		slowChunk: make([]byte, 8<<10), slowDelay: 10 * time.Millisecond, slowLeft: 100,
		// 64 KiB every 1ms = 64 MB/s steady.
		fastChunk: make([]byte, 64<<10), fastDelay: time.Millisecond, fastLeft: 400,
	}
	start := time.Now()
	s := sampleSteady(r, 1000*time.Millisecond, 100*time.Millisecond, 400*time.Millisecond, 0, 0)
	elapsed := time.Since(start)
	if !s.Steady {
		t.Fatalf("no steady segments after a 1s warmup; sample=%+v", s)
	}
	steady := medianMbps(s.Segs)
	whole := float64(s.Bytes) * 8 / 1e6 / elapsed.Seconds()
	t.Logf("steady median %.1f Mbit/s, whole-transfer average %.1f Mbit/s", steady, whole)
	if steady < 20 {
		t.Fatalf("steady median %.1f Mbit/s: the sample never left the slow phase", steady)
	}
	if whole >= steady/2 {
		t.Fatalf("whole-transfer average %.1f Mbit/s did not understate the steady %.1f Mbit/s — "+
			"the two calibers are indistinguishable, so this test proves nothing", whole, steady)
	}
}

// TestSteadySampleCountsWarmupBytes guards the connect gate's input: Bytes is
// everything that crossed, warmup included, because the gate asks "did data
// move", not "did the sampled part move".
func TestSteadySampleCountsWarmupBytes(t *testing.T) {
	r := &pacedReader{chunk: make([]byte, 4<<10), delay: 5 * time.Millisecond, remaining: 100}
	s := sampleSteady(r, 20*time.Millisecond, 10*time.Millisecond, 30*time.Millisecond, 0, 0)
	if s.Bytes < 40<<10 {
		t.Fatalf("Bytes = %d, want the full transfer including warmup", s.Bytes)
	}
	if !s.Steady {
		t.Fatal("expected steady segments from a 100-read stream")
	}
}

// TestSteadyCapWaitsForSegments stops a fast link from ending its sample on the
// opening burst: the cap may not end the read until minSegs segments exist.
func TestSteadyCapWaitsForSegments(t *testing.T) {
	// 1 MB per read, 1ms apart: the byte cap (64 KiB) is crossed on the first
	// read, but a median needs segments first.
	r := &pacedReader{chunk: make([]byte, 1<<20), delay: time.Millisecond, remaining: 50}
	s := sampleSteady(r, 5*time.Millisecond, 20*time.Millisecond, time.Second, 64<<10, 2)
	if len(s.Segs) < 2 {
		t.Fatalf("cap ended the read with %d segments, want at least 2", len(s.Segs))
	}
}

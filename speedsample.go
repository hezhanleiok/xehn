package main

import (
	"io"
	"sort"
	"time"
)

// Unified throughput caliber (S0). A ranking number has to describe the steady
// state of a tunnel, not the luck of its first second: TCP slow-start, a QUIC
// window opening, or one retransmit can swing a single whole-transfer average
// by 2-3x while the tunnel's real capacity is unchanged. So every measurement
// here drops a warmup prefix, buckets the remainder into fixed segments, and
// reports the median segment — one stalled segment cannot drag the number down
// the way a mean would, and one burst cannot inflate it.
const (
	// rankStreams is how many concurrent downloads the ranking probe opens. A
	// single stream under-fills a fat tunnel (one loss halves its window); four
	// ride out loss the way a browser's parallel fetches do.
	rankStreams = 4
	// rankSeg is the segment width. 500ms is short enough to localise a stall
	// and long enough that timer jitter is noise.
	rankSeg = 500 * time.Millisecond
	// rankWarmup is the prefix discarded before sampling begins.
	rankWarmup = 1 * time.Second
	// rankWindow is how long steady-state sampling runs after warmup. Kept short
	// so ranking the top few endpoints costs seconds, not the standalone scan's
	// full speedtest budget.
	rankWindow = 2 * time.Second
)

// The connect-time caliber. Same shape as the ranking one above — drop the
// warmup prefix, bucket into fixed segments, take the median — but on a shorter
// window, because a connect must not spend three seconds measuring itself.
//
// The window matters more than the byte count. A fixed payload measures the
// luck of its own size: 128 KiB is a tenth of a second on a 100 Mbit/s link, so
// the number it produced was almost entirely TCP slow start and slow-start is
// not a property of the tunnel. Measured on this machine: a WARP+OpenVPN exit
// carrying 100 Mbit/s reported 542 KB/s through the old path, a 22x
// understatement that then fed the relay ranking and the "pinned node is slow"
// warning.
const (
	// connectWarmup is the prefix discarded before sampling. 600ms is enough
	// for slow start to open on any link that will carry a page.
	connectWarmup = 600 * time.Millisecond
	// connectSeg is the segment width.
	connectSeg = 400 * time.Millisecond
	// connectWindow is how long steady sampling runs after warmup — three
	// segments, enough for a median to mean something.
	connectWindow = 1200 * time.Millisecond
	// connectCapBytes ends a fast link's sample early instead of letting it
	// download its way through the whole window. It is a cap, not a target:
	// the read also needs connectMinSegs segments first, so a gigabit line
	// still measures rather than stopping on its opening burst.
	connectCapBytes = 24 << 20
	// connectMinSegs is how many steady segments a median needs before the
	// byte cap may end the read.
	connectMinSegs = 2
	// connectGateBytes is the floor a transfer must cross to count as proof
	// that the tunnel carries data at all. It is deliberately far below the
	// speed gates: this answers "does it move bytes", not "is it fast".
	connectGateBytes = 64 << 10
)

// steadySample is one steady-state read: the segment samples, the byte total,
// and whether the stream ever reached steady state. Bytes counts everything
// read including the warmup prefix, because the connect gate cares about how
// much actually crossed the tunnel, not about what was sampled.
type steadySample struct {
	Segs   []float64
	Bytes  int64
	Steady bool
}

// sampleSteady is collectSegments plus the bookkeeping a gate needs. capBytes
// (0 = no cap) ends the read once it has both crossed the cap and collected
// minSegs segments.
//
// The warmup clock starts at the first byte, not at the request: time to first
// byte is a different property of a link than slow start, and a public relay
// that thinks for four seconds and then runs at 100 Mbit/s is a good relay.
// Timing from the request made that relay measure as "no steady state" and fail
// the gate — which is how a large cap turns into a regression.
func sampleSteady(body io.Reader, warmup, seg, window time.Duration, capBytes int64, minSegs int) steadySample {
	buf := make([]byte, 64<<10)
	var (
		out       steadySample
		segBytes  int64
		segStart  time.Time
		firstByte time.Time
		warmed    bool
	)
	flush := func(now time.Time) {
		if segBytes > 0 && !segStart.IsZero() {
			if d := now.Sub(segStart); d > 0 {
				out.Segs = append(out.Segs, mbits(segBytes, d))
			}
		}
		segBytes, segStart = 0, now
	}
	for {
		n, err := body.Read(buf)
		now := time.Now()
		out.Bytes += int64(n)
		if n > 0 && firstByte.IsZero() {
			firstByte = now
		}
		if !warmed {
			if !firstByte.IsZero() && now.Sub(firstByte) >= warmup {
				warmed = true
				segStart = now
			}
		} else {
			segBytes += int64(n)
			if now.Sub(segStart) >= seg {
				flush(now)
				if now.Sub(firstByte) >= warmup+window {
					break
				}
				if capBytes > 0 && out.Bytes >= capBytes && len(out.Segs) >= minSegs {
					break
				}
			}
		}
		if err != nil {
			if warmed {
				flush(time.Now())
			}
			break
		}
	}
	out.Steady = len(out.Segs) > 0
	return out
}

// collectSegments reads body, discards everything received during warmup, then
// buckets the following bytes into seg-wide windows and returns each window's
// throughput in Mbit/s. Sampling stops once window has elapsed after warmup, or
// at EOF. The final partial window is included when it carries data so a short
// transfer still yields a sample. A reader that never warms up (stalled tunnel)
// returns no segments, which the caller reads as "unmeasured", never as zero
// capacity proven.
func collectSegments(body io.Reader, warmup, seg, window time.Duration) []float64 {
	return sampleSteady(body, warmup, seg, window, 0, 0).Segs
}

// steadyBps converts a steady sample to bytes per second. When the stream never
// reached steady state — a transfer too short to outlast the warmup — it falls
// back to the whole-read average, which is a floor rather than a measurement;
// callers that care about the difference check Steady.
func (s steadySample) bps(elapsed time.Duration) int64 {
	if m := medianMbps(s.Segs); m > 0 {
		return int64(m * 1e6 / 8)
	}
	if s.Bytes <= 0 || elapsed <= 0 {
		return 0
	}
	return int64(float64(s.Bytes) / elapsed.Seconds())
}

// medianMbps returns the median of the segment samples, or 0 when there are
// none. The median, not the mean: a ranking must not be decided by a single
// stalled or bursty segment.
func medianMbps(segs []float64) float64 {
	if len(segs) == 0 {
		return 0
	}
	s := append([]float64(nil), segs...)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}

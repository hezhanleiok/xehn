//go:build windows

package main

import (
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lxn/walk"
)

func TestConnectSpinLoopPageTransitionInvalidatesFullPage(t *testing.T) {
	now := time.Now()
	u := &natUI{
		m: &natModel{
			page:       "home",
			connecting: true,
		},
		pageAnimAt: now,
	}

	// Returning to Home while connecting must invalidate the full window on every
	// frame while the slide animation runs, preventing an upward jump once it ends.
	if got := u.nextSpinAction(now.Add(40*time.Millisecond), false); got != spinFull {
		t.Fatalf("during connect+pageAnim: got %v, want spinFull", got)
	}

	// After the page transition settles, Home while connecting drops back to
	// ~30fps key-box-only invalidations so background controls stay responsive.
	u.m.spin = 0
	if got := u.nextSpinAction(now.Add(250*time.Millisecond), false); got != spinNone {
		t.Fatalf("odd settled connect tick: got %v, want spinNone", got)
	}
	if got := u.nextSpinAction(now.Add(266*time.Millisecond), false); got != spinKeyBox {
		t.Fatalf("even settled connect tick: got %v, want spinKeyBox", got)
	}

	// Non-Home pages while connecting must not repaint every 32ms once settled.
	u.m.page = pageLogs
	if got := u.nextSpinAction(now.Add(282*time.Millisecond), false); got != spinNone {
		t.Fatalf("settled connect on logs page: got %v, want spinNone", got)
	}

	// Returning to Home when idle must also slide at 60fps during pageAnim.
	u.m.connecting = false
	u.m.page = "home"
	if got := u.nextSpinAction(now.Add(80*time.Millisecond), false); got != spinFull {
		t.Fatalf("idle pageAnim on home: got %v, want spinFull", got)
	}

	// Hidden window never paints, though spin still advances.
	beforeSpin := u.m.spin
	if got := u.nextSpinAction(now.Add(80*time.Millisecond), true); got != spinNone {
		t.Fatalf("hidden window: got %v, want spinNone", got)
	}
	if u.m.spin != beforeSpin+1 {
		t.Fatalf("expected spin to advance while hidden: before=%d after=%d", beforeSpin, u.m.spin)
	}
}

func TestLogFilterCacheAndClip(t *testing.T) {
	u := &natUI{m: &natModel{}}
	u.appendLog("MASQUE ok", 0, false, false)
	u.appendLog("handshake timeout", 2, false, true)
	u.appendLog("retry warning", 1, true, false)
	u.appendLog("another MASQUE error", 2, true, false)

	u.m.logFilter = "err"
	first := u.logLines()
	if len(first) != 2 {
		t.Fatalf("filtered error count = %d, want 2", len(first))
	}
	rev1 := u.m.logFilterRev
	if rev1 == 0 || rev1 != u.m.logRev {
		t.Fatalf("expected filter cache rev %d == logRev %d", rev1, u.m.logRev)
	}

	// Appending invalidates the cache on the next read.
	u.appendLog("third error", 2, true, false)
	second := u.logLines()
	if len(second) != 3 || u.m.logFilterRev != u.m.logRev {
		t.Fatalf("expected updated filtered count 3 after appendLog, got %d", len(second))
	}

	// Switching query invalidates and recomputes cleanly.
	u.m.logQuery = "masque"
	third := u.logLines()
	if len(third) != 1 || third[0].text != "another MASQUE error" {
		t.Fatalf("unexpected query result: %+v", third)
	}

	// Rune-safe clipping preserves valid UTF-8 on multi-byte lines.
	short := "正常日志行"
	if got := clipLogDisplay(short, 300); got != short {
		t.Fatalf("short string modified: %q", got)
	}
	long := strings.Repeat("中", 340)
	clipped := clipLogDisplay(long, 300)
	if !utf8.ValidString(clipped) || utf8.RuneCountInString(clipped) != 301 {
		t.Fatalf("clipped string invalid or wrong rune len: valid=%v runes=%d",
			utf8.ValidString(clipped), utf8.RuneCountInString(clipped))
	}
}

func TestOnLandNearLandBoundsMatchBruteForce(t *testing.T) {
	bruteOn := func(lon, lat float64) bool {
		for _, poly := range landPolys {
			inside := false
			for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
				yi, yj := poly[i].lat, poly[j].lat
				if (yi > lat) == (yj > lat) {
					continue
				}
				xi, xj := poly[i].lon, poly[j].lon
				if lon < (xj-xi)*(lat-yi)/(yj-yi)+xi {
					inside = !inside
				}
			}
			if inside {
				return true
			}
		}
		return false
	}
	bruteNear := func(lon, lat, tol float64) bool {
		for _, poly := range landPolys {
			for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
				if segDist(lon, lat, poly[j].lon, poly[j].lat, poly[i].lon, poly[i].lat) <= tol {
					return true
				}
			}
		}
		return false
	}

	for lat := -60.0; lat <= 84.0; lat += 2.5 {
		for lon := -179.0; lon <= 179.0; lon += 2.5 {
			if got, want := onLand(lon, lat), bruteOn(lon, lat); got != want {
				t.Fatalf("onLand(%.1f, %.1f) = %v, want %v", lon, lat, got, want)
			}
			if got, want := nearLand(lon, lat, 1.2), bruteNear(lon, lat, 1.2); got != want {
				t.Fatalf("nearLand(%.1f, %.1f, 1.2) = %v, want %v", lon, lat, got, want)
			}
		}
	}
	if len(landPolyBounds) != len(landPolys) {
		t.Fatalf("landPolyBounds len = %d, want %d", len(landPolyBounds), len(landPolys))
	}
	for _, b := range landPolyBounds {
		if math.IsNaN(b.minLon) || b.minLon > b.maxLon || b.minLat > b.maxLat {
			t.Fatalf("invalid bounds: %+v", b)
		}
	}
}

func TestPenCacheSweepAndDispose(t *testing.T) {
	u := &natUI{}
	c1 := walk.RGB(12, 34, 56)
	p1 := u.linePen(c1)
	p2 := u.linePen(c1)
	if p1 == nil || p1 != p2 {
		t.Fatalf("expected linePen handle reuse, got %p vs %p", p1, p2)
	}
	pw1 := u.linePenW(c1, 2)
	pw2 := u.linePenW(c1, 2)
	if pw1 == nil || pw1 != pw2 {
		t.Fatalf("expected linePenW handle reuse, got %p vs %p", pw1, pw2)
	}

	for i := 0; i < 130; i++ {
		c := walk.RGB(byte(i), byte(i*3), byte(i*7))
		if u.linePen(c) == nil || u.linePenW(c, 2) == nil {
			t.Fatalf("failed creating pen %d", i)
		}
	}
	u.brushGen += 5
	u.sweepBrushes()
	if len(u.penCache) != 0 || len(u.penWCache) != 0 {
		t.Fatalf("expected stale pens above watermark swept, got pen=%d penW=%d", len(u.penCache), len(u.penWCache))
	}

	if u.linePen(c1) == nil || u.linePenW(c1, 1.5) == nil {
		t.Fatal("expected pen recreate after sweep")
	}
	u.disposeBrushes()
	if u.penCache != nil || u.penWCache != nil {
		t.Fatalf("expected disposeBrushes to clear pen caches")
	}
}

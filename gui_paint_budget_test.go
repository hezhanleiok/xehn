package main

import (
	"os"
	"strings"
	"testing"
)

// The GUI's paint path has a 16ms budget: the connect key animates on a 16ms
// tick, so a frame that costs more than that keeps the message queue full and
// the window answers clicks late — reported as "点连接/断开时鼠标一直转圈".
// The three properties below are what keeps a frame cheap, and each of them was
// silently absent before:
//
//   - the wallpaper is a cached bitmap, not ~290 brush fills per frame;
//   - the window background is not filled a second time underneath it;
//   - the brush cache is swept, because animated tints mint a new colour every
//     frame and the cache otherwise leaked GDI handles (~48/second measured).

func TestWallpaperIsBlittedFromCache(t *testing.T) {
	body := readSource(t, "gui_shell_windows.go")
	if !strings.Contains(body, "win.BitBlt(c.HDC()") {
		t.Error("paintWallpaper no longer blits a cached bitmap: repainting the wave bands and " +
			"glows every frame costs ~290 GDI fills and blows the 16ms frame budget")
	}
	if strings.Contains(body, "func (u *natUI) paintWallpaper(c *walk.Canvas, pxW, pxH int) {") {
		t.Error("paintWallpaper no longer reports whether it covered the client area, so paint() " +
			"cannot skip its own full-surface fill")
	}
}

func TestPaintDoesNotFillTheBackgroundTwice(t *testing.T) {
	body := readSource(t, "gui_native_windows.go")
	if !strings.Contains(body, "if !u.paintWallpaper(c, pxW, pxH) {") {
		t.Error("paint() fills the window colour unconditionally again: the wallpaper already " +
			"covers the client area, so that is a second full-surface fill per frame")
	}
}

func TestBrushCacheIsSwept(t *testing.T) {
	body := readSource(t, "gui_draw_windows.go")
	if !strings.Contains(body, "func (u *natUI) sweepBrushes()") {
		t.Error("the paint-path brush cache is no longer swept: the connect key blends a new tint " +
			"every frame, so an unbounded cache leaks GDI handles until drawing fails")
	}
	if !strings.Contains(readSource(t, "gui_native_windows.go"), "u.sweepBrushes()") {
		t.Error("nothing calls sweepBrushes, so the generation sweep never runs")
	}
	if strings.Contains(body, "brushCache map[walk.Color]*walk.SolidColorBrush") {
		t.Error("brushCache is keyed to a bare brush again: without the last-used generation " +
			"there is nothing to sweep on")
	}
}

func TestConnectAnimationRepaintsOnlyTheKeyBox(t *testing.T) {
	body := readSource(t, "gui_native_windows.go")
	if !strings.Contains(body, "u.invalidateKeyBox()") {
		t.Error("the connect animation invalidates the whole window again: every 16ms tick then " +
			"pays for the cards, the rail and the wallpaper, which is what made a click wait")
	}
	home := readSource(t, "gui_page_home_windows.go")
	if !strings.Contains(home, "func (u *natUI) invalidateKeyBox() bool") {
		t.Error("invalidateKeyBox is gone")
	}
	// The box has to cover everything that animates, or the frame leaves stale
	// pixels behind: the halo reaches R+30 and the outer pulse ring R*1.22.
	if !strings.Contains(home, "g.discR * 1.45") {
		t.Error("the key box no longer reaches past the pulse rings and the halo")
	}
	if !strings.Contains(home, "g.uptimeY + g.uptimeH") {
		t.Error("the key box no longer covers the session clock, which ticks while it animates")
	}
}

func TestTextMeasurementIsMemoised(t *testing.T) {
	body := readSource(t, "gui_native_windows.go")
	if !strings.Contains(body, "u.measureCache[key]") {
		t.Error("measure() calls walk's MeasureTextPixels (a metafile round trip) on every call " +
			"again; the paint path measures the same labels every frame")
	}
	if !strings.Contains(body, "len(u.measureCache) > 1024") {
		t.Error("the measurement cache is unbounded: labels carry live numbers, so it would grow " +
			"without limit")
	}
}

// The probes are how this class of bug gets measured on a real machine. They are
// env-gated so a shipped build never writes them, but they must exist.
func TestFrameProbesExist(t *testing.T) {
	body := readSource(t, "gui_native_windows.go")
	for _, want := range []string{
		"func (u *natUI) recordFrame(",
		"func (u *natUI) startUIStallProbe()",
		"win.SendMessage(h, win.WM_NULL, 0, 0)",
		"func (u *natUI) startAutoClick()",
		"func gdiObjects() int",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing frame probe %q: without it the next regression is unmeasurable", want)
		}
	}
	// walk's Synchronize is fire-and-forget, so it cannot measure responsiveness.
	if strings.Contains(body, "u.sync(func() {})\n\t\t\td :=") {
		t.Error("the stall probe measures walk's Synchronize again, which returns immediately and " +
			"reports a permanent zero")
	}
}

func TestDiagFileIsEnvGated(t *testing.T) {
	body := readSource(t, "gui_native_windows.go")
	if !strings.Contains(body, `os.Getenv("XEHN_DIAG_FILE")`) {
		t.Fatal("the diagnostics sink is no longer env-gated")
	}
	// diagLogf must fall back to the normal log rather than dropping the line.
	if !strings.Contains(body, "log.Printf(format, args...)") {
		t.Error("diagLogf no longer falls back to log.Printf, so probe lines disappear in a " +
			"normal run")
	}
}

// The paint-path primitive wrappers must not create a brush per call: that was
// the 3.3 GDI objects/second leak the cache replaced.
func TestPaintPrimitivesUseTheBrushCache(t *testing.T) {
	body := readSource(t, "gui_draw_windows.go")
	for _, fn := range []string{"fillRect", "fillRound"} {
		i := strings.Index(body, "func (u *natUI) "+fn+"(")
		if i < 0 {
			t.Fatalf("%s is gone", fn)
		}
		end := strings.Index(body[i:], "\n}\n")
		if end < 0 {
			t.Fatalf("%s has no end", fn)
		}
		body2 := body[i : i+end]
		if !strings.Contains(body2, "u.fillBrush(col)") {
			t.Errorf("%s creates a one-shot brush again instead of using the cache", fn)
		}
		if strings.Contains(body2, ".Dispose()") {
			t.Errorf("%s disposes a cached brush, leaving a dead handle in brushCache", fn)
		}
	}
	_ = os.Getenv
}

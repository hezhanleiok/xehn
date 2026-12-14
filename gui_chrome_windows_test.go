//go:build windows

package main

import (
	"math"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

func TestDefaultClientSize(t *testing.T) {
	cases := []struct {
		name                 string
		dpi                  float64
		workW, workH, fw, fh int32
		wantW, wantH         int32
	}{
		// Roomy 100% screen: the mock's own 1440x900 exactly.
		{"96dpi", 96, 1920, 1040, 16, 16, 1440, 900},
		// 150%: 1440 at 1.5 is 2160 and 94% of the width allows it, so the
		// design size wins and the window is DPI-scaled, not shrunk.
		{"144dpi", 144, 2560, 1504, 24, 24, 2160, 1350},
		// 200% on a big screen: the height cap bites first.
		{"192dpi-capped", 192, 2560, 1504, 24, 24, 2384, 1362},
		// 200% on 1080p: the caps fall below the 960x600 logical floor.
		{"192dpi-1080p", 192, 1920, 1080, 24, 24, 1896, 1056},
		// Small laptop: width is lifted to the 960 logical floor.
		{"96dpi-small", 96, 1024, 768, 16, 16, 960, 692},
		// Tiny screen: the floor gives way to the physical work area.
		{"96dpi-tiny", 96, 800, 600, 16, 16, 784, 584},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, h := defaultClientSize(c.dpi, c.workW, c.workH, c.fw, c.fh)
			if w != c.wantW || h != c.wantH {
				t.Fatalf("client = %dx%d, want %dx%d", w, h, c.wantW, c.wantH)
			}
		})
	}
}

// The startup window must never spill off the screen, at any DPI or resolution,
// and on any screen big enough for the floor it must not open below it.
func TestDefaultClientSizeMatrix(t *testing.T) {
	works := [][2]int32{
		{1366, 768}, {1920, 1080}, {2560, 1440}, {3840, 2160}, {1024, 600},
	}
	for _, dpi := range []float64{96, 120, 144, 192} {
		for _, wa := range works {
			w, h := defaultClientSize(dpi, wa[0], wa[1], 16, 16)
			if w <= 0 || h <= 0 {
				t.Fatalf("dpi %.0f work %v: empty client %dx%d", dpi, wa, w, h)
			}
			if w+16 > wa[0] || h+16 > wa[1] {
				t.Fatalf("dpi %.0f work %v: client %dx%d overflows", dpi, wa, w, h)
			}
			k := dpi / 96
			if float64(wa[0]-16) >= minW*k && float64(w) < minW*k-0.5 {
				t.Fatalf("dpi %.0f work %v: width %d below floor %.0f", dpi, wa, w, minW*k)
			}
			if float64(wa[1]-16) >= minH*k && float64(h) < minH*k-0.5 {
				t.Fatalf("dpi %.0f work %v: height %d below floor %.0f", dpi, wa, h, minH*k)
			}
		}
	}
}

// TestCaptionStripSyncsParentCompositeAndBottomPixels verifies the full live
// startup sequence (fitDesignWindow -> Show -> stripCaptionBar ->
// syncSurfaceToClient -> paintNow -> PumpUntil) on a real MainWindow:
//   - walk's internal clientComposite must match the post-strip client size
//     (not stay 47px short at 200% DPI and clip u.cw);
//   - the queued Show() layout must not shrink u.cw back during PumpUntil;
//   - the bottom-most row of the client area in dark theme must match the
//     sidebar/canvas palette rather than pure white rgb(255,255,255);
//   - WM_ERASEBKGND on MainWindow must paint the installed class brush.
func TestCaptionStripSyncsParentCompositeAndBottomPixels(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mw, err := walk.NewMainWindow()
	if err != nil {
		t.Fatalf("NewMainWindow: %v", err)
	}
	defer mw.Dispose()

	if tb := mw.ToolBar(); tb != nil {
		tb.SetVisible(false)
	}
	if sb := mw.StatusBar(); sb != nil {
		sb.SetVisible(false)
	}
	dpi := windowDPI(uintptr(mw.Handle()))
	_ = mw.SetClientSizePixels(walk.Size{
		Width:  int(math.Round(defaultW * dpi / 96)),
		Height: int(math.Round(defaultH * dpi / 96)),
	})

	u := &natUI{
		mw: mw,
		m:  newNatModel(),
		sp: make([]spot, 0, 64),
	}
	u.m.set.Theme = themeDark
	u.m.set.normalize()
	u.applyTheme()
	defer func() {
		u.disposeWallpaper()
		u.disposeBrushes()
		u.disposeFonts()
		u.freeGlowSprites()
		if u.classBrush != 0 {
			// Restore default brush before deleting the custom one so the
			// window class never retains a dangling handle across tests.
			const gclpHBRBackground = ^uintptr(9)
			proc("SetClassLongPtrW").Call(uintptr(mw.Handle()), gclpHBRBackground, uintptr(win.COLOR_BTNFACE+1))
			windows.NewLazySystemDLL("gdi32.dll").NewProc("DeleteObject").Call(u.classBrush)
			u.classBrush = 0
		}
	}()

	u.fonts = defaultFontSpecs(u)
	if err := u.rebuildFonts(1); err != nil {
		t.Fatalf("rebuildFonts: %v", err)
	}

	cw, err := walk.NewCustomWidgetPixels(mw, 0, u.paint)
	if err != nil {
		t.Fatalf("NewCustomWidgetPixels: %v", err)
	}
	cw.SetPaintMode(walk.PaintBuffered)
	cw.SetBoundsPixels(mw.ClientBoundsPixels())
	u.cw = cw

	layout := walk.NewVBoxLayout()
	_ = layout.SetMargins(walk.Margins{})
	_ = layout.SetSpacing(0)
	if err := mw.SetLayout(layout); err != nil {
		t.Fatalf("SetLayout: %v", err)
	}
	mw.SizeChanged().Attach(func() {
		b := mw.ClientBoundsPixels()
		u.syncSurfaceHost(b.Width, b.Height, false)
		cw.Invalidate()
	})

	u.fitDesignWindow()
	u.constrainWindowToWorkArea()
	mw.Show()
	u.stripCaptionBar()
	u.syncSurfaceToClient()
	u.cw.Invalidate()
	u.paintNow()

	// Drain any queued WalkSync layout results (same pump showStartupNotice uses).
	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		mw.PumpUntil(func() bool { return time.Now().After(deadline) })
		time.Sleep(10 * time.Millisecond)
	}

	cliW, cliH := u.clientSizeNow()
	par, _, _ := proc("GetParent").Call(uintptr(cw.Handle()))
	if par == 0 || par == uintptr(mw.Handle()) {
		t.Fatalf("expected intermediate clientComposite parent, got %#x", par)
	}
	var pr winRect
	proc("GetClientRect").Call(par, uintptr(unsafe.Pointer(&pr)))
	parW, parH := int(pr.right-pr.left), int(pr.bottom-pr.top)
	if parW != cliW || parH != cliH {
		t.Fatalf("clientComposite size = %dx%d, want %dx%d (bottom clipped by %dpx)",
			parW, parH, cliW, cliH, cliH-parH)
	}
	if wb := cw.BoundsPixels(); wb.Width != cliW || wb.Height != cliH {
		t.Fatalf("cw size = %dx%d, want %dx%d", wb.Width, wb.Height, cliW, cliH)
	}

	// Render live window client area via PrintWindow and verify the bottom-most
	// row is painted with the dark palette rather than un-erased white.
	scrDC := win.GetDC(0)
	defer win.ReleaseDC(0, scrDC)
	memDC := win.CreateCompatibleDC(scrDC)
	defer win.DeleteDC(memDC)
	bmp := win.CreateCompatibleBitmap(scrDC, int32(cliW), int32(cliH))
	defer win.DeleteObject(win.HGDIOBJ(bmp))
	old := win.SelectObject(memDC, win.HGDIOBJ(bmp))
	defer win.SelectObject(memDC, old)

	const pwClientAndFull = 0x3
	if ok, _, _ := proc("PrintWindow").Call(uintptr(mw.Handle()), uintptr(memDC), pwClientAndFull); ok == 0 {
		t.Fatal("PrintWindow failed")
	}
	getPixel := windows.NewLazySystemDLL("gdi32.dll").NewProc("GetPixel")
	wantCol := func(c walk.Color) uint32 {
		return uint32(c.R()) | uint32(c.G())<<8 | uint32(c.B())<<16
	}
	botLeft, _, _ := getPixel.Call(uintptr(memDC), 10, uintptr(cliH-1))
	botMid, _, _ := getPixel.Call(uintptr(memDC), uintptr(cliW/2), uintptr(cliH-1))
	if got := uint32(botLeft) & 0xffffff; got != wantCol(paletteDark.sidebar) {
		t.Fatalf("bottom-left pixel = %#06x, want sidebar %#06x", got, wantCol(paletteDark.sidebar))
	}
	if got := uint32(botMid) & 0xffffff; got != wantCol(paletteDark.window) {
		t.Fatalf("bottom-mid pixel = %#06x, want window %#06x", got, wantCol(paletteDark.window))
	}

	// Also verify WM_ERASEBKGND on MainWindow paints the installed class brush.
	eraseBmp := win.CreateCompatibleBitmap(scrDC, 8, 8)
	defer win.DeleteObject(win.HGDIOBJ(eraseBmp))
	eraseDC := win.CreateCompatibleDC(scrDC)
	defer win.DeleteDC(eraseDC)
	oldErase := win.SelectObject(eraseDC, win.HGDIOBJ(eraseBmp))
	defer win.SelectObject(eraseDC, oldErase)
	const wmEraseBkgnd = 0x0014
	if erased := win.SendMessage(mw.Handle(), wmEraseBkgnd, uintptr(eraseDC), 0); erased == 0 {
		t.Fatal("WM_ERASEBKGND on MainWindow returned 0; class brush did not erase")
	}
	erasePx, _, _ := getPixel.Call(uintptr(eraseDC), 2, 2)
	if got := uint32(erasePx) & 0xffffff; got != wantCol(paletteDark.window) {
		t.Fatalf("WM_ERASEBKGND pixel = %#06x, want %#06x", got, wantCol(paletteDark.window))
	}
}
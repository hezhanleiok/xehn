//go:build windows

package main

import (
	"math"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/lxn/walk"
)

const (
	// The design grid is the mock, 1:1: one design unit is one mock CSS pixel,
	// which is also one DIP. That is the whole point — the mock is authored at
	// 1440x900 CSS px, so 1440x900 DIPs reproduces it exactly, and a font that
	// is 15px in the mock is 15/96 inch on screen at any DPI.
	designW = 1440.0
	designH = 900.0
)

// The window is adaptive: it opens near 1280x860 logical pixels, resizes freely
// on both axes, and the pages re-layout through breakpoints instead of keeping
// one fixed ratio. These are the preferred startup size and the smallest layout
// the pages support, all in 96-DPI logical pixels.
const (
	// The mock's own aspect ratio (16:10), which is also what a Windows client
	// of this family uses. The window opens at the design size where the work
	// area allows it, and shrinks from there.
	defaultW = 1440.0
	defaultH = 900.0
	minW     = 960.0
	minH     = 600.0
)

// The window has no OS caption: the reference draws only three round buttons in
// the top-right corner over the same background as the page, and no title text
// on the left. capH is that band, in design units; every page is offset below it
// (see natUI.sy), so nothing has to know the caption exists.
const capH = 34.0  // the mock's caption band, in design units (= CSS px)

// Caption button metrics: three 46x34 hit areas flush with the right edge.
const (
	capBtnW = 46.0
	capBtnH = capH
)

var user32 = windows.NewLazySystemDLL("user32.dll")

func proc(name string) *windows.LazyProc { return user32.NewProc(name) }

// windowDPI is the display scale the window is on. Design units are 96-DPI
// logical pixels, so this is what turns the 1080x734 grid into the device-pixel
// client size that keeps the same apparent size at any Windows scaling.
func windowDPI(hwnd uintptr) float64 {
	if p := proc("GetDpiForWindow"); p.Find() == nil {
		if dpi, _, _ := p.Call(hwnd); dpi >= 72 && dpi <= 480 {
			return float64(dpi)
		}
	}
	if p := proc("GetDpiForSystem"); p.Find() == nil {
		if dpi, _, _ := p.Call(); dpi >= 72 && dpi <= 480 {
			return float64(dpi)
		}
	}
	return 96
}

// stripCaptionBar removes WS_CAPTION from the window, which turns the native
// title bar into client area (the frame stays, so resizing and maximise keep
// working) and gives the page the whole top edge. Everything that used to be
// drawn by Windows — title, icon, buttons — is now ours.
// clientSizeNow measures the client area directly from the window rectangle and
// the non-client metrics, instead of trusting ClientBoundsPixels().
//
// This is the fix for the band that survived every earlier attempt: SetWindowPos
// with SWP_FRAMECHANGED only POSTS a change to the non-client area, and
// ClientBoundsPixels() keeps answering with the OLD value until that message is
// processed. Since this all runs before mw.Run(), nothing is processed yet — so
// the re-fit read the pre-strip height and did exactly nothing. Asking the
// system for the frame metrics gives the post-strip answer immediately.
func (u *natUI) clientSizeNow() (int, int) {
	if u.mw == nil {
		return 0, 0
	}
	hwnd := uintptr(u.mw.Handle())
	var r winRect
	proc("GetWindowRect").Call(hwnd, uintptr(unsafe.Pointer(&r)))
	ww, wh := int(r.right-r.left), int(r.bottom-r.top)
	if ww <= 0 || wh <= 0 {
		b := u.mw.ClientBoundsPixels()
		return b.Width, b.Height
	}
	var cr winRect
	if ok, _, _ := proc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&cr))); ok != 0 {
		cw, ch := int(cr.right-cr.left), int(cr.bottom-cr.top)
		// GetClientRect reflects the CURRENT styles; if it already agrees with
		// the window rectangle minus a plausible frame, trust it.
		if cw > 0 && ch > 0 && ww-cw < 200 && wh-ch < 200 {
			return cw, ch
		}
	}
	// Fall back to the frame metrics: the styles just changed, so the caption is
	// gone and only the borders remain.
	sx := metricsInt(5)  // SM_CXBORDER
	sy := metricsInt(4)  // SM_CYBORDER
	sxp := metricsInt(45) // SM_CXPADDEDBORDER
	syp := metricsInt(46)
	if sx <= 0 {
		sx = 1
	}
	if sy <= 0 {
		sy = 1
	}
	return ww - 2*(sx+sxp), wh - 2*(sy+syp)
}

// metricsInt reads a GetSystemMetrics value.
func metricsInt(index int) int {
	v, _, _ := proc("GetSystemMetrics").Call(uintptr(index))
	return int(int32(uint32(v)))
}

func (u *natUI) stripCaptionBar() {
	if u.mw == nil {
		return
	}
	hwnd := uintptr(u.mw.Handle())
	const (
		gwlStyle      = ^uintptr(15) // -16
		wsCaption     = 0x00C00000
		swpFrameChang = 0x0020
		swpNoMove     = 0x0002
		swpNoSize     = 0x0001
		swpNoZOrder   = 0x0004
	)
	get := proc("GetWindowLongPtrW")
	set := proc("SetWindowLongPtrW")
	setPos := proc("SetWindowPos")

	st, _, _ := get.Call(hwnd, gwlStyle)
	style := uint32(st) &^ uint32(wsCaption)
	set.Call(hwnd, gwlStyle, uintptr(style))
	setPos.Call(hwnd, 0, 0, 0, 0, 0,
		uintptr(swpNoMove|swpNoSize|swpNoZOrder|swpFrameChang))

	// The client area just grew by the caption's height; the paint widget owns
	// the whole client area, so re-fit it here instead of waiting for a resize
	// notification that will not come (the size did not change — the non-client
	// area did). Without this the widget stayed one caption shorter than the
	// window, which showed up as a white band under the page and pushed the
	// sidebar's version line off the bottom.
	if u.cw != nil {
		// NOT ClientBoundsPixels(): the style change above only POSTED a
		// non-client update, so that call still answers with the pre-strip
		// height. clientSizeNow() asks the system directly.
		w, h := u.clientSizeNow()
		if w > 10 && h > 10 {
			u.syncSurfaceHost(w, h, false)
		}
		u.cw.Invalidate()
	}

	// Match the frame to the palette where the OS lets us: rounded corners and
	// a border colour drawn from the canvas instead of the system accent.
	dwm := windows.NewLazySystemDLL("dwmapi.dll")
	attr := dwm.NewProc("DwmSetWindowAttribute")
	round := int32(2) // DWMWCP_ROUND
	attr.Call(hwnd, 33, uintptr(unsafe.Pointer(&round)), 4)
	border := uint32(th.window.B())<<16 | uint32(th.window.G())<<8 | uint32(th.window.R())
	attr.Call(hwnd, 34, uintptr(unsafe.Pointer(&border)), 4)
}

// Window-message types for the minimise/maximise clamp.
type winPoint struct{ x, y int32 }
type winRect struct{ left, top, right, bottom int32 }

type minMaxInfo struct {
	ptReserved, ptMaxSize, ptMaxPosition, ptMinTrackSize, ptMaxTrackSize winPoint
}

type monitorInfo struct {
	cbSize            uint32
	rcMonitor, rcWork winRect
	dwFlags           uint32
}

var (
	wndProcOld uintptr
	wndProcNew uintptr
)

// frameDeltas is how much larger the window is than its client area. With the
// OS caption stripped this is only the thin resize frame, and it is constant
// for the current DPI and style.
func frameDeltas(hwnd uintptr) (int32, int32) {
	var wr, cr winRect
	proc("GetWindowRect").Call(hwnd, uintptr(unsafe.Pointer(&wr)))
	proc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&cr)))
	return (wr.right - wr.left) - (cr.right - cr.left),
		(wr.bottom - wr.top) - (cr.bottom - cr.top)
}

// defaultClientSize is the startup client area in physical pixels: the
// preferred 1440x900 logical window scaled by the display DPI, shrunk to fit
// the work area (94% wide, 92% tall) but never below the 960x600 logical floor
// unless the screen itself is smaller. Width and height shrink independently —
// the layout is adaptive, so the window carries no fixed aspect ratio.
func defaultClientSize(dpi float64, workW, workH, fw, fh int32) (int32, int32) {
	availW := math.Max(float64(workW-fw), 1)
	availH := math.Max(float64(workH-fh), 1)
	k := dpi / 96
	// 94% / 92% of the work area, not 80 / 85. On a 200% display the available
	// logical width is only ~1014, and 80% of it (811) is far below the design's
	// 1440 — the client opened at 1014x632, where a faithful 1440x900 layout has
	// no room to breathe. The window now takes nearly the whole work area and
	// caps at the design size, so a big screen opens at 1440x900 exactly.
	cw := math.Min(availW*0.94, defaultW*k)
	ch := math.Min(availH*0.92, defaultH*k)
	cw = math.Max(cw, math.Min(minW*k, availW))
	ch = math.Max(ch, math.Min(minH*k, availH))
	return int32(math.Round(cw)), int32(math.Round(ch))
}

// fitDesignWindow sizes the client for the current display and centres it. The
// preferred size is scaled by the display DPI before it is capped to the work
// area; without that a 200% screen shows the whole window at half its intended
// apparent size. The pages adapt to whatever size results.
func (u *natUI) fitDesignWindow() {
	if u.mw == nil {
		return
	}
	hwnd := uintptr(u.mw.Handle())

	mon, _, _ := proc("MonitorFromWindow").Call(hwnd, 2) // nearest
	var mi monitorInfo
	mi.cbSize = uint32(unsafe.Sizeof(mi))
	if ok, _, _ := proc("GetMonitorInfoW").Call(mon, uintptr(unsafe.Pointer(&mi))); ok == 0 {
		return
	}
	workW := mi.rcWork.right - mi.rcWork.left
	workH := mi.rcWork.bottom - mi.rcWork.top

	// Physical pixels: defaultClientSize already resolved the DPI, so using the
	// DIP API here would scale the result a second time.
	fw, fh := frameDeltas(hwnd)
	cw, ch := defaultClientSize(windowDPI(hwnd), workW, workH, fw, fh)
	_ = u.mw.SetClientSizePixels(walk.Size{Width: int(cw), Height: int(ch)})

	var wr winRect
	proc("GetWindowRect").Call(hwnd, uintptr(unsafe.Pointer(&wr)))
	w, h := wr.right-wr.left, wr.bottom-wr.top
	x := mi.rcWork.left + (workW-w)/2
	y := mi.rcWork.top + (workH-h)/2
	if x < mi.rcWork.left {
		x = mi.rcWork.left
	}
	if y < mi.rcWork.top {
		y = mi.rcWork.top
	}
	const (
		swpNoSize     = 0x0001
		swpNoZOrder   = 0x0004
		swpNoActivate = 0x0010
	)
	proc("SetWindowPos").Call(hwnd, 0, uintptr(uint32(x)), uintptr(uint32(y)), 0, 0,
		swpNoSize|swpNoZOrder|swpNoActivate)

	if u.cw != nil {
		b := u.mw.ClientBoundsPixels()
		u.syncSurfaceHost(b.Width, b.Height, false)
		u.cw.Invalidate()
	}
}

// constrainWindowToWorkArea installs a minimum track size so the window cannot
// be dragged below the smallest layout the pages support. Maximise is left to
// the OS, which already keeps the window inside the work area; the pages are
// adaptive, so no aspect clamp is needed any more.
func (u *natUI) constrainWindowToWorkArea() {
	hwnd := uintptr(u.mw.Handle())
	callOld := proc("CallWindowProcW")
	setLong := proc("SetWindowLongPtrW")

	if wndProcNew == 0 {
		wndProcNew = windows.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
			const wmEraseBkgnd = 0x0014
			if msg == wmEraseBkgnd {
				// walk's WindowBase.WndProc swallows WM_ERASEBKGND and returns 0
				// for non-Widget forms (MainWindow), which prevented
				// installCanvasClassBackground's GCLP_HBRBACKGROUND brush from
				// ever painting uncovered pixels. Forward to DefWindowProcW so
				// the installed class brush actually paints any exposed strip.
				r, _, _ := proc("DefWindowProcW").Call(h, msg, wp, lp)
				return r
			}
			r, _, _ := callOld.Call(wndProcOld, h, msg, wp, lp)
			const wmGetMinMaxInfo = 0x0024
			if msg == wmGetMinMaxInfo && lp != 0 {
				fw, fh := frameDeltas(h)
				k := windowDPI(h) / 96
				mm := (*minMaxInfo)(unsafe.Pointer(lp))
				mm.ptMinTrackSize.x = int32(math.Round(minW*k)) + fw
				mm.ptMinTrackSize.y = int32(math.Round(minH*k)) + fh
			}
			return r
		})
	}
	// GWLP_WNDPROC = -4
	if old, _, _ := setLong.Call(hwnd, ^uintptr(3), wndProcNew); old != 0 && wndProcOld == 0 {
		wndProcOld = old
	}
}

// styleDialogChrome tints a modal's caption to the dialog surface where the OS
// supports it (Windows 11). Older builds ignore the attributes and keep the
// system caption, so the dialog still works there.
func styleDialogChrome(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	dwm := windows.NewLazySystemDLL("dwmapi.dll")
	attr := dwm.NewProc("DwmSetWindowAttribute")
	caption := uint32(0x00FCF9F8) // COLORREF of rgb(248, 249, 252)
	text := uint32(0x0028201C)    // COLORREF of rgb(28, 32, 40)
	attr.Call(hwnd, 35, uintptr(unsafe.Pointer(&caption)), 4)
	attr.Call(hwnd, 36, uintptr(unsafe.Pointer(&text)), 4)
	attr.Call(hwnd, 34, uintptr(unsafe.Pointer(&caption)), 4)
}

// setFrameColor re-applies the DWM border colour after a theme switch.
func (u *natUI) setFrameColor() {
	if u.mw == nil {
		return
	}
	dwm := windows.NewLazySystemDLL("dwmapi.dll")
	attr := dwm.NewProc("DwmSetWindowAttribute")
	col := uint32(th.window.B())<<16 | uint32(th.window.G())<<8 | uint32(th.window.R())
	attr.Call(uintptr(u.mw.Handle()), 34, uintptr(unsafe.Pointer(&col)), 4)
}

// paintCaption draws the three window buttons on the band the OS caption used
// to occupy. They are drawn as thin glyphs in the page's own text colour, so
// the strip keeps the same material as everything under it.
func (u *natUI) paintCaption(c *walk.Canvas, w float64) {
	ids := []string{"cap:min", "cap:max", "cap:close"}
	kinds := []string{"min", "max", "close"}
	for i := range ids {
		x := w - float64(len(ids)-i)*capBtnW
		r := u.capR(x, 0, capBtnW, capBtnH)
		if u.m.hover == ids[i] {
			bg := mix(th.window, th.card, 0.55)
			if ids[i] == "cap:close" {
				bg = th.bad
			}
			u.fillRound(c, bg, r, 8)
		}
		col := th.dim
		if u.m.hover == ids[i] && ids[i] == "cap:close" {
			col = rx(255, 255, 255)
		} else if u.m.hover == ids[i] {
			col = th.text
		}
		cx, cy := x+capBtnW/2, capBtnH/2
		switch kinds[i] {
		case "min":
			u.capLine(c, col, cx-5, cy, cx+5, cy, 1.3)
		case "max":
			u.thickRound(c, col, u.capR(cx-5, cy-5, 10, 10), 2, 1.3)
		default:
			u.capLine(c, col, cx-4.5, cy-4.5, cx+4.5, cy+4.5, 1.3)
			u.capLine(c, col, cx+4.5, cy-4.5, cx-4.5, cy+4.5, 1.3)
		}
		u.addSpot(ids[i], r, true)
	}
}

// capR is a rectangle inside the caption band: y is measured from the top of the
// window, not from the top of the content grid.
func (u *natUI) capR(x, y, w, h float64) walk.Rectangle {
	return walk.Rectangle{X: u.sx(x), Y: u.oy + u.s(y), Width: u.s(w), Height: u.s(h)}
}

// capPoint / capLine are the caption-band equivalents of u.p / u.thickLine.
// Using the page helpers here would push the glyphs down by the caption band,
// because sy() skips it for page content.
func (u *natUI) capPoint(x, y float64) walk.Point {
	return walk.Point{X: u.sx(x), Y: u.oy + u.s(y)}
}

func (u *natUI) capLine(c *walk.Canvas, col walk.Color, x1, y1, x2, y2, w float64) {
	p := u.penW(col, w)
	if p == nil {
		return
	}
	defer p.Dispose()
	_ = c.DrawLinePixels(p, u.capPoint(x1, y1), u.capPoint(x2, y2))
}

// startWindowDrag hands the drag to Windows: with the caption gone, the only
// way to move the window is to synthesise a caption-area button press.
func (u *natUI) startWindowDrag() {
	rel := proc("ReleaseCapture")
	send := proc("SendMessageW")
	rel.Call()
	const (
		wmNCLButtonDown = 0x00A1
		htCaption       = 2
	)
	send.Call(uintptr(u.mw.Handle()), wmNCLButtonDown, htCaption, 0)
}

// windowAction runs one of the caption buttons.
func (u *natUI) windowAction(id string) bool {
	hwnd := uintptr(u.mw.Handle())
	show := proc("ShowWindow")
	switch id {
	case "cap:min":
		show.Call(hwnd, 6) // SW_MINIMIZE
	case "cap:max":
		zoomed := proc("IsZoomed")
		if r, _, _ := zoomed.Call(hwnd); r != 0 {
			show.Call(hwnd, 9) // SW_RESTORE
		} else {
			show.Call(hwnd, 3) // SW_MAXIMIZE
		}
	case "cap:close":
		u.mw.Close()
	default:
		return false
	}
	return true
}

// inCaption reports whether a device point is inside the caption band. The
// buttons live there too, and they register their own spots first.
func (u *natUI) inCaption(x, y int) bool {
	return y >= u.oy && y < u.oy+u.s(capH)
}

// syncSurfaceHost resizes both the intermediate container (walk.FormBase's
// internal clientComposite) and the paint widget to (w, h). walk.MainWindow
// parents every child widget inside clientComposite rather than mw itself, so
// resizing u.cw alone leaves clientComposite at its pre-strip height (short by
// SM_CYCAPTION) and Win32 clips the bottom of u.cw to that shorter parent.
//
// When onlyGrow is true (the paint-path self-heal), both windows are grown to
// at least (w, h) and never shrunk.
func (u *natUI) syncSurfaceHost(w, h int, onlyGrow bool) (int, int) {
	if u.cw == nil || w <= 10 || h <= 10 {
		return 0, 0
	}
	const (
		swpNoZOrder   = 0x0004
		swpNoActivate = 0x0010
	)
	cwHwnd := uintptr(u.cw.Handle())
	var mwHwnd uintptr
	if u.mw != nil {
		mwHwnd = uintptr(u.mw.Handle())
	}
	if par, _, _ := proc("GetParent").Call(cwHwnd); par != 0 && par != mwHwnd {
		var pr winRect
		proc("GetClientRect").Call(par, uintptr(unsafe.Pointer(&pr)))
		pw, ph := int(pr.right-pr.left), int(pr.bottom-pr.top)
		tw, th := w, h
		if onlyGrow {
			if pw > tw {
				tw = pw
			}
			if ph > th {
				th = ph
			}
		}
		if pw != tw || ph != th {
			proc("SetWindowPos").Call(par, 0, 0, 0, uintptr(tw), uintptr(th), swpNoZOrder|swpNoActivate)
		}
	}
	wb := u.cw.BoundsPixels()
	tw, th := w, h
	if onlyGrow {
		if wb.Width > tw {
			tw = wb.Width
		}
		if wb.Height > th {
			th = wb.Height
		}
	}
	if wb.Width != tw || wb.Height != th {
		u.cw.SetBoundsPixels(walk.Rectangle{X: 0, Y: 0, Width: tw, Height: th})
		if nb := u.cw.BoundsPixels(); nb.Width > 10 && nb.Height > 10 && (!onlyGrow || (nb.Width >= wb.Width && nb.Height >= wb.Height)) {
			return nb.Width, nb.Height
		}
		return tw, th
	}
	return wb.Width, wb.Height
}

// syncSurfaceToClient re-fits the paint widget and its host container to the
// form's client area and makes the corrected size take effect immediately.
//
// It exists for the one moment the rectangles disagree: stripCaptionBar removes
// WS_CAPTION after Show(), the client area grows by the caption height, and no
// WM_SIZE follows because the WINDOW's size did not change. Leaving the host
// container (walk's internal clientComposite) at the older, shorter rectangle
// clips the bottom of u.cw and exposes the uncovered strip of mw.
func (u *natUI) syncSurfaceToClient() {
	if u.mw == nil || u.cw == nil {
		return
	}
	w, h := u.clientSizeNow()
	if w <= 10 || h <= 10 {
		return
	}
	// Re-fit both clientComposite and u.cw synchronously, then re-run walk's
	// layout against the post-strip client size so the async layout queued by
	// mw.Show() (with the pre-strip height) is cancelled instead of shrinking
	// u.cw back on the next message-loop tick.
	sw, sh := u.syncSurfaceHost(w, h, false)
	if sw > 10 && sh > 10 {
		u.surfaceW, u.surfaceH = sw, sh
	} else {
		u.surfaceW, u.surfaceH = w, h
	}
	if cb := u.mw.AsContainerBase(); cb != nil {
		cb.RequestLayout()
	}
}

// paintNow paints the widget synchronously, so the next frame the user sees is
// the corrected one instead of waiting for an idle message.
func (u *natUI) paintNow() {
	if u.cw == nil {
		return
	}
	// SendMessage rather than PostMessage: the frame must be on screen before
	// this returns. WM_NULL first flushes anything already queued for the
	// widget, otherwise the paint we are about to force can be coalesced into
	// an older, smaller one.
	const (
		wmPaint   = 0x000F
		wmNull    = 0x0000
		rdwAll    = 0x0085 // RDW_INVALIDATE | RDW_ALLCHILDREN | RDW_UPDATENOW...
		rdwUpdate = 0x0100
	)
	hwnd := uintptr(u.cw.Handle())
	proc("SendMessageW").Call(hwnd, wmNull, 0, 0)
	proc("RedrawWindow").Call(hwnd, 0, 0, uintptr(rdwAll|rdwUpdate))
	proc("UpdateWindow").Call(hwnd)
	_ = wmPaint
}

// fillUnderflow covers any part of the widget that this frame did not paint.
//
// The painted height comes from a rectangle the painter computed; the widget's
// own height comes from the OS. When the two disagree — and they did, for two
// releases, because a queued caption change made the computed height 47px short
// at 200% — the uncovered strip shows the window class brush, which is white in
// both themes. This paints that strip with the canvas colour instead, so a bad
// frame is merely un-styled for one frame rather than glaringly white.
func (u *natUI) fillUnderflow(c *walk.Canvas, pxW, pxH int) {
	if u.cw == nil {
		return
	}
	// The widget's live size, not u.surfaceH: the point is to cover what the
	// painter did not.
	wb := u.cw.BoundsPixels()
	rows := u.underflowHeight(pxH, wb.Height)
	if wb.Width <= 0 || rows == 0 {
		return
	}
	// Cover full width: a short frame can miss a column on the right as well as
	// rows at the bottom, and one rectangle is cheaper than two.
	u.fillRect(c, th.window, pxRect(0, pxH, wb.Width, rows))
}

// underflowHeight is the number of rows fillUnderflow has to cover: the widget's
// height minus what this frame painted. Split out so a test can assert the
// arithmetic without a live window.
func (u *natUI) underflowHeight(paintedH, widgetH int) int {
	if widgetH <= paintedH {
		return 0
	}
	return widgetH - paintedH
}

// diagGeometry writes the window/client/widget rectangles to the on-disk log.
//
// The bottom band cannot be reproduced offscreen: it depends on the order in
// which the OS applies a non-client change relative to this process's message
// loop. Reading the three real rectangles out of a live run is the only way to
// know which one is short, and by how much. Called on the first few frames and
// whenever the surface size changes.
func (u *natUI) diagGeometry(tag string) {
	if u.mw == nil {
		return
	}
	hwnd := uintptr(u.mw.Handle())
	var wr, cr winRect
	proc("GetWindowRect").Call(hwnd, uintptr(unsafe.Pointer(&wr)))
	proc("GetClientRect").Call(hwnd, uintptr(unsafe.Pointer(&cr)))
	winW, winH := int(wr.right-wr.left), int(wr.bottom-wr.top)
	cliW, cliH := int(cr.right-cr.left), int(cr.bottom-cr.top)
	wx, wy, www, www2 := 0, 0, 0, 0
	px, py, pw, ph := 0, 0, 0, 0
	if u.cw != nil {
		wb := u.cw.BoundsPixels()
		wx, wy, www, www2 = wb.X, wb.Y, wb.Width, wb.Height
		if par, _, _ := proc("GetParent").Call(uintptr(u.cw.Handle())); par != 0 {
			var pr, pcr winRect
			proc("GetWindowRect").Call(par, uintptr(unsafe.Pointer(&pr)))
			proc("GetClientRect").Call(par, uintptr(unsafe.Pointer(&pcr)))
			px, py = int(pr.left-wr.left), int(pr.top-wr.top)
			pw, ph = int(pcr.right-pcr.left), int(pcr.bottom-pcr.top)
		}
	}
	nw, nh := u.clientSizeNow()
	diagLogf("[geom] %s window=%dx%d client=%dx%d(%d,%d) parent=%dx%d@%d,%d widget=%dx%d@%d,%d "+
		"clientSizeNow=%dx%d surface=%dx%d k=%.2f capH=%.1f gap=%d parentGap=%d",
		tag, winW, winH, cliW, cliH, int(cr.left), int(cr.top),
		pw, ph, px, py, www, www2, wx, wy, nw, nh, u.surfaceW, u.surfaceH, u.k, capH,
		cliH-www2, cliH-ph)
}

// installCanvasClassBackground replaces the window class's background brush with
// the canvas colour.
//
// This is the last line of defence for the bottom band, and the only one that
// acts BEFORE the first paint instead of after it. walk registers its window
// classes with a white (COLOR_WINDOW) brush, so any pixel the custom widget does
// not cover is painted WHITE by the system — which is why the band was pure
// rgb(255,255,255) in the dark theme, a colour that exists nowhere in the
// palette.
//
// SetClassLongPtrW writes the class brush, which affects the whole process and
// every frame painted from then on, including the very first one. A class brush
// cannot be per-instance, so the other windows of the same class (the overlays)
// get the same colour — they paint their own surfaces anyway.
func (u *natUI) installCanvasClassBackground() {
	if u.mw == nil {
		return
	}
	hwnd := uintptr(u.mw.Handle())
	// GCLP_HBRBACKGROUND is -10; as uintptr that is all-ones minus nine.
	const gclpHBRBackground = ^uintptr(9)
	r, g, b := th.window.R(), th.window.G(), th.window.B()
	// COLORREF is 0x00BBGGRR.
	colorRef := uintptr(uint32(r) | uint32(g)<<8 | uint32(b)<<16)
	gdi32 := windows.NewLazySystemDLL("gdi32.dll")
	brush, _, _ := gdi32.NewProc("CreateSolidBrush").Call(colorRef)
	if brush == 0 {
		return
	}
	user32 := windows.NewLazySystemDLL("user32.dll")
	prev, _, _ := user32.NewProc("SetClassLongPtrW").
		Call(hwnd, gclpHBRBackground, brush)
	if prev == 0 {
		gdi32.NewProc("DeleteObject").Call(brush)
		return
	}
	// The class now owns `brush`; the previous one is released so a theme change
	// does not leak a handle per switch. Leaking the CURRENT brush is required —
	// deleting it would leave the class with a dangling handle and the system
	// would fall back to... white, which is the bug.
	if u.classBrush != 0 {
		gdi32.NewProc("DeleteObject").Call(u.classBrush)
	}
	u.classBrush = brush
}

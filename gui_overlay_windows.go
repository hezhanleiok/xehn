//go:build windows

package main

// Self-drawn modal overlay.
//
// Why not walk.Dialog: this window is one CustomWidget that paints every pixel
// itself, and a native dialog sitting on top of it was a foreign material — a
// light Win32 box with system-grey buttons on a dark aurora page, and its
// colours were hard-coded (dialogSurface returns a literal near-white), so the
// theme switch could not reach it. Every prompt the app opens has to belong to
// the same family as the page underneath, including after the user flips to
// light mode.
//
// So an overlay is NOT another window. It is state on natUI that the paint pass
// draws last:
//
//	paintWallpaper -> paintShell (page) -> paintOverlay (scrim + card)
//
// and input is intercepted the same way: onDown/onMove consult the overlay
// first, so a click that lands on a dialog never reaches the page underneath.
// That keeps one window, one paint pass, one theme source, and no z-order bugs
// to fight.

import (
	"time"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// overlayKind selects which body an overlay draws. Each kind has its own
// content; they share the scrim, the card, the header and the button row.
type overlayKind int

const (
	ovNotice  overlayKind = iota // 使用须知: statement + one acknowledgement
	ovText                       // one labelled field + OK/Cancel
	ovConfirm                    // question + OK/Cancel
)

// overlayField is the single editable line an ovText overlay carries. Numeric
// fields (the proxy port) keep the same shape; the validator decides what is
// legal, so the drawing code never grows a second special case.
type overlayField struct {
	label       string
	value       string
	placeholder string
	suffix      string // right-aligned range hint, e.g. "1024 – 65535"
	mono        bool
	maxLen      int
	validate    func(string) string // returns an error message, "" when valid
}

// overlay is the one modal slot. Only one can be open at a time, which is what
// a modal means; nesting is handled by opening the next one after this closes.
type overlay struct {
	kind    overlayKind
	title   string
	sub     string   // one line under the title
	body    []string // statement lines (ovNotice) / question lines (ovConfirm)
	field   *overlayField
	okText  string
	noText  string
	danger  bool // OK button uses the failure colour
	created time.Time

	// Runtime state, owned by the paint and input passes.
	err     string // validation message under the field
	focus   bool   // the field is focused (draws the accent ring)
	caretOn bool
	cursor  int // caret index in runes
	selAll  bool
	scroll  int // first visible rune, for values wider than the field

	// answer is how the caller gets the result: nil for a notice, otherwise
	// called with (typed value, accepted) exactly once as the overlay closes.
	answer func(string, bool)
}

// overlayRect is where the card lands, in logical units. Centred on the client
// area, with the width chosen per kind so a two-field form is not as wide as a
// wall of licence text.
type overlayGeom struct {
	x, y, w, h float64
	header     float64
	fieldH     float64
	footH      float64
}

const (
	ovRadius    = 14.0
	ovPadX      = 26.0
	ovFieldH    = 44.0
	ovBtnH      = 38.0
	ovTitleSize = 16.0
)

// openOverlay pushes a new overlay. It assumes the GUI goroutine (every caller
// is an action handler) and invalidates once so the frame shows it.
//
// Pushing rather than replacing is deliberate: a second prompt can arrive while
// the first is still on screen (a background failure, a save result). Replacing
// would strand the earlier caller inside pumpUntil with no one left to answer it.
func (u *natUI) openOverlay(o *overlay) {
	o.created = time.Now()
	if o.okText == "" {
		o.okText = tr("确定")
	}
	u.m.overlays = append(u.m.overlays, o)
	u.repaintOverlay()
}

// closeOverlay answers the top overlay and pops it. Answering before popping
// matters: the callback may open the next overlay (a wizard step, or the save
// result after a field submission), and that child must survive this pop.
func (u *natUI) closeOverlay(value string, accepted bool) {
	n := len(u.m.overlays)
	if n == 0 {
		return
	}
	o := u.m.overlays[n-1]
	u.m.overlays = u.m.overlays[:n-1]
	if o.answer != nil {
		o.answer(value, accepted)
	}
	u.repaintOverlay()
}

// repaintOverlay invalidates the client area. A modal changes the whole frame
// (the scrim covers everything), so there is no smaller box to redraw.
func (u *natUI) repaintOverlay() {
	u.sync(func() { u.invalidate() })
}

// notify asks for the frame needed by a one-shot change (a caret blink).
func (u *natUI) notifyRepaint() {
	u.sync(func() { u.invalidate() })
}

// overlayOpen reports whether a modal is up. Pages use it to skip work that a
// click cannot reach anyway.
func (u *natUI) overlayOpen() bool { return u.m.topOverlay() != nil }

// glyphsPerScale is unused placeholder kept out of the layout maths; the field
// scrolls by rune count because the font here is monospaced for numbers.
var _ = walk.RGB

// ---------------------------------------------------------------------------
// Geometry
// ---------------------------------------------------------------------------

// overlayGeomFor computes the card rectangle and the two dynamic heights. The
// card is centred on the logical client area; dh already excludes the caption
// band, so "centred" here means centred in the part the user sees.
func (u *natUI) overlayGeomFor(o *overlay) overlayGeom {
	w := 508.0
	switch o.kind {
	case ovText:
		w = 428
	case ovConfirm:
		w = 392
	}
	g := overlayGeom{w: w}

	// Every part is measured from the same constants the painter advances by,
	// so the card can never be taller or shorter than its content. The old code
	// mixed a hard-coded 44 with a body height it forgot to subtract, which
	// clipped the licence text and left an empty band under the button row.
	const (
		padTop   = 20.0
		titleH   = 28.0
		subH     = 24.0
		lineH    = 22.0
		blankH   = 10.0
		gapBody  = 12.0
		fieldLab = 24.0
		errLine  = 16.0
		footPadT = 22.0
		footPadB = 20.0
	)
	g.header = padTop + titleH
	if o.sub != "" {
		g.header += subH
	}
	g.header += gapBody
	for _, ln := range o.body {
		if ln == "" {
			g.header += blankH
		} else {
			g.header += lineH
		}
	}
	if o.field != nil {
		g.fieldH = fieldLab + ovFieldH + 8 + errLine
	}
	g.footH = footPadT + ovBtnH + footPadB
	g.h = g.header + g.fieldH + g.footH

	if u.dw > 80 && g.w > u.dw-40 {
		g.w = u.dw - 40
	}
	g.x = (u.dw - g.w) / 2
	g.y = (u.dh - g.h) / 2
	if g.x < 12 {
		g.x = 12
	}
	if g.y < 12 {
		g.y = 12
	}
	// Never let the card hang past the bottom of the visible client area: with
	// the caption band subtracted, dh is what the user can actually see.
	if maxY := u.dh - g.h - 12; g.y > maxY && maxY > 12 {
		g.y = maxY
	}
	if diagFile != "" {
		diagLogf("[overlay] dw=%.1f dh=%.1f card=%.0fx%.0f at (%.0f,%.0f) kind=%d body=%d",
			u.dw, u.dh, g.w, g.h, g.x, g.y, o.kind, len(o.body))
	}
	return g
}

// ---------------------------------------------------------------------------
// Paint
// ---------------------------------------------------------------------------

// paintOverlay draws the modal stack. It runs at the very end of the frame,
// after the page, so no page element can paint over it.
//
// The scrim is painted once, not per card: a stack of two prompts dims the page
// a single time, which is how Windows stacks dialogs. Painting per card would
// compound the wash and make the lower card look greyed out rather than simply
// covered.
func (u *natUI) paintOverlay(c *walk.Canvas) {
	if len(u.m.overlays) == 0 {
		return
	}

	// Scrim. Dark needs a firm wash to separate the card from an aurora canvas;
	// light needs much less, or the pale page behind turns into mud and the
	// modal reads as a full-screen takeover instead of an overlay.
	//
	// It must be a real alpha composite, not a fillRect of a pre-mixed colour:
	// GDI brushes carry no alpha, so "mix toward black then fill" paints an
	// opaque flat sheet and deletes the page underneath — the modal then looks
	// like a separate grey window, and every theme-coloured pixel behind it is
	// gone. AlphaBlend over the already-painted frame is the only way to dim it.
	scrimAmt := 0.55
	if th.window.R() >= 128 {
		scrimAmt = 0.34
	}
	u.scrimOver(c, rx(0, 0, 0), scrimAmt)

	for i, o := range u.m.overlays {
		// Only the top card is interactive. A lower card can still be partially
		// visible around the one covering it, and a button there must not fire:
		// the click belongs to whatever is on top.
		u.paintOverlayCard(c, o, i == len(u.m.overlays)-1)
	}
}

// paintOverlayCard draws one card of the stack. Split out of paintOverlay so a
// stacked prompt costs a card, not a second full-window wash.
func (u *natUI) paintOverlayCard(c *walk.Canvas, o *overlay, active bool) {
	g := u.overlayGeomFor(o)

	// Card. A soft drop shadow is what separates a modal from the page even in
	// light mode, where the scrim alone is barely visible on a pale canvas.
	card := u.r(g.x, g.y, g.w, g.h)
	u.shadowRound(c, card, ovRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, card, ovRadius)
	u.strokeRound(c, th.line2, card, ovRadius)

	x := g.x + ovPadX
	y := g.y + 20

	// Header: title, then an optional one-line subtitle. The notice kind leads
	// with the app mark — it is the app introducing itself, not an error.
	if o.kind == ovNotice {
		if logo := u.overlayLogo(); logo != nil {
			u.fillRound(c, th.inset, u.r(x, y-2, 32, 32), 9)
			_ = c.DrawImageStretchedPixels(logo, u.r(x+4, y+2, 24, 24))
			u.txt(c, x+42, y-2, g.w-2*ovPadX-42, 32, o.title, u.f.f16b, th.text)
		} else {
			u.txt(c, x, y, g.w-2*ovPadX, 28, o.title, u.f.f16b, th.text)
		}
	} else {
		u.txt(c, x, y, g.w-2*ovPadX, 28, o.title, u.f.f16b, th.text)
	}
	y += 28
	if o.sub != "" {
		u.txt(c, x, y, g.w-2*ovPadX, 20, o.sub, u.f.f10, th.dim)
		y += 24
	}
	y += 12

	// Body lines.
	for _, ln := range o.body {
		if ln == "" {
			y += 10
			continue
		}
		u.txt(c, x, y, g.w-2*ovPadX, 22, ln, u.f.f10, th.dim)
		y += 22
	}

	// Field.
	if o.field != nil {
		u.paintOverlayField(c, o, x, y, g.w-2*ovPadX, active)
	}

	// Footer: buttons right-aligned, primary last.
	by := g.y + g.h - 20 - ovBtnH
	cancelW := u.overlayBtnWidth(o.noText)
	okW := u.overlayBtnWidth(o.okText)
	okX := g.x + g.w - ovPadX - okW
	cancelX := okX - 9 - cancelW

	if o.noText != "" {
		u.paintOverlayBtn(c, o, "ov:cancel", o.noText, cancelX, by, cancelW, false, active)
	}
	u.paintOverlayBtn(c, o, "ov:ok", o.okText, okX, by, okW, true, active)
}

// overlayLogo is the app mark for the notice header, scaled once and cached on
// the UI value so a repaint does not re-decode the PNG.
func (u *natUI) overlayLogo() *walk.Bitmap {
	if u.ovLogo != nil {
		return u.ovLogo
	}
	src := logoImage()
	if src == nil {
		return nil
	}
	bmp, err := walk.NewBitmapFromImageForDPI(resizeImage(src, 48, 48), 96)
	if err != nil {
		return nil
	}
	u.ovLogo = bmp
	return bmp
}

// overlayBtnWidth estimates a button's width from its label. CJK runs are near
// one em wide, latin narrower; a fixed 92 clipped longer translations.
func (u *natUI) overlayBtnWidth(label string) float64 {
	w := 0.0
	for _, r := range label {
		if r > 0x2E80 {
			w += 13.5
		} else {
			w += 7.2
		}
	}
	if w < 30 {
		w = 30
	}
	return w + 40
}

// paintOverlayBtn draws one footer button and registers its hit area.
func (u *natUI) paintOverlayBtn(c *walk.Canvas, o *overlay, id, label string, x, y, w float64, primary, active bool) {
	r := u.r(x, y, w, ovBtnH)
	bg, fg, line := th.card, th.text, th.line
	if primary {
		if o.danger {
			bg, fg, line = th.bad, rx(255, 255, 255), th.bad
		} else {
			bg, fg, line = th.accent, th.accentText, th.accent
		}
	} else if u.m.hover == id {
		bg = th.cardHover
	}
	u.fillRound(c, bg, r, 9)
	if !primary {
		u.strokeRound(c, line, r, 9)
	}
	u.textC(c, label, u.f.f10, fg, r)
	if active {
		u.addSpot(id, r, true)
	}
}

// paintOverlayField draws the single input: label row, box with the accent ring
// when focused, then either the validation error or the neutral hint.
func (u *natUI) paintOverlayField(c *walk.Canvas, o *overlay, x, y, w float64, active bool) {
	f := o.field
	// Label + right-aligned range.
	u.txt(c, x, y, w, 18, f.label, u.f.f9, th.dim)
	if f.suffix != "" {
		sw := u.overlayBtnWidth(f.suffix)
		u.textR(c, f.suffix, u.f.f8, th.faint, u.r(x+w-sw, y, sw, 18))
	}
	y += 24
	box := u.r(x, y, w, ovFieldH)
	bg, line := th.input, th.line
	if o.err != "" {
		line = th.bad
	} else if o.focus {
		line = th.accent
	}
	u.fillRound(c, bg, box, 10)
	u.strokeRound(c, line, box, 10)
	// Focus ring: a second, inset-light outline reads as a glow without the
	// cost of a real blur.
	if o.focus && o.err == "" {
		u.strokeRound(c, th.accentLine, u.r(x-1, y-1, w+2, ovFieldH+2), 11)
	}
	u.addSpot("ov:field", box, active)

	// Value or placeholder, clipped to the box's inner width.
	text := f.value
	col, font := th.text, u.f.f10
	if text == "" {
		text, col = f.placeholder, th.faint
	}
	if f.mono {
		font = u.f.fmono
	}
	inner := u.r(x+14, y, w-28, ovFieldH)
	u.textL(c, text, font, col, inner)

	// Caret: a thin bar at the text's end, blinking from the frame clock.
	if o.focus && o.caretOn {
		tw := float64(u.measure(c, text, font))
		cx := x + 14 + tw + 1
		if cx > x+w-14 {
			cx = x + w - 14
		}
		u.fillRect(c, th.accent, u.r(cx, y+12, 1.5, ovFieldH-24))
	}
	y += ovFieldH + 8

	// Error or hint line. The height is reserved either way so the layout never
	// jumps when a message appears.
	if o.err != "" {
		u.txt(c, x, y, w, 16, "⚠ "+o.err, u.f.f8, th.bad)
	}
}

// ---------------------------------------------------------------------------
// Input
// ---------------------------------------------------------------------------

// overlayAction runs one click inside the modal.
func (u *natUI) overlayAction(id string) {
	o := u.m.topOverlay()
	if o == nil {
		return
	}
	switch id {
	case "ov:ok":
		// A field-backed dialog validates before it answers; an error keeps the
		// modal open so the user can fix the value, which is the whole reason
		// this is not a native message box.
		if o.field != nil && o.field.validate != nil {
			if msg := o.field.validate(o.field.value); msg != "" {
				o.err = msg
				u.notifyRepaint()
				return
			}
		}
		val := ""
		if o.field != nil {
			val = o.field.value
		}
		u.closeOverlay(val, true)
	case "ov:cancel":
		u.closeOverlay("", false)
	case "ov:field":
		o.focus = true
		u.notifyRepaint()
	}
}

// overlayKey routes a keystroke to the modal. It returns true when consumed, so
// the page's own keyboard handling never sees a key that belonged to a dialog.
func (u *natUI) overlayKey(key string, r rune, ctrl bool) bool {
	o := u.m.topOverlay()
	if o == nil {
		return false
	}
	switch key {
	case "escape":
		u.closeOverlay("", false)
		return true
	case "return":
		u.overlayAction("ov:ok")
		return true
	}
	if o.field == nil {
		return true // a notice eats every key rather than leaking to the page
	}
	f := o.field
	switch key {
	case "backspace":
		if len(f.value) > 0 {
			f.value = f.value[:len(f.value)-1]
			o.err = ""
			u.notifyRepaint()
		}
		return true
	}
	if r == 0 || r < 32 {
		return true
	}
	if f.maxLen > 0 && len([]rune(f.value)) >= f.maxLen {
		return true
	}
	f.value += string(r)
	// Re-validate on every keystroke once an error is showing: a message that
	// stays until submit reads as "still wrong" after it has been fixed.
	if o.err != "" && f.validate != nil {
		o.err = f.validate(f.value)
	}
	u.notifyRepaint()
	return true
}

// caretLoop blinks the field's caret while a field dialog is open, and only
// then: a timer running for the app's whole life would burn a wakeup per 500ms
// for nothing.
func (u *natUI) caretLoop() {
	t := time.NewTicker(530 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-u.ctx.Done():
			return
		case <-t.C:
			o := u.m.topOverlay()
			if o == nil || o.field == nil || !o.focus {
				continue
			}
			o.caretOn = !o.caretOn
			u.notifyRepaint()
		}
	}
}

// scrimOver dims whatever is already on the canvas with a true alpha composite.
//
// The tile is a single premultiplied pixel stretched to the window and modulated
// by SourceConstantAlpha, which is exact for a flat wash and costs one tiny
// cached DIB per colour instead of a window-sized bitmap per frame. A fillRect
// of mix(base, black, a) cannot substitute: GDI brushes have no alpha channel,
// so it paints an opaque sheet and the page behind the modal disappears.
func (u *natUI) scrimOver(c *walk.Canvas, col walk.Color, a float64) {
	if a <= 0 {
		return
	}
	if a > 1 {
		a = 1
	}
	dc, old, ok := u.scrimTile(col)
	if !ok {
		// No AlphaBlend available: falling back to a solid fill is ugly but
		// still leaves the card legible, which is the property that matters.
		u.fillRect(c, col, u.r(0, 0, u.dw, u.dh))
		return
	}
	r := u.r(0, 0, u.dw, u.dh)
	win.AlphaBlend(c.HDC(), int32(r.X), int32(r.Y), int32(r.Width), int32(r.Height),
		dc, 0, 0, 1, 1,
		win.BLENDFUNCTION{SourceConstantAlpha: byte(a*255 + 0.5), AlphaFormat: win.AC_SRC_ALPHA})
	_ = old
}

// scrimTile returns a 1x1 premultiplied DIB of col, cached for the process.
// col is fully opaque here (the blend strength lives in SourceConstantAlpha),
// so the tile never needs rebuilding as the scrim amount changes.
func (u *natUI) scrimTile(col walk.Color) (win.HDC, win.HGDIOBJ, bool) {
	const px = 2
	key := uint32(col.R())<<16 | uint32(col.G())<<8 | uint32(col.B())
	if s := u.scrimSpr[key]; s != nil {
		return s.dc, s.old, true
	}
	dc := win.CreateCompatibleDC(0)
	if dc == 0 {
		return 0, 0, false
	}
	bi := win.BITMAPINFOHEADER{
		BiSize:        uint32(unsafe.Sizeof(win.BITMAPINFOHEADER{})),
		BiWidth:       px,
		BiHeight:      -px,
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: win.BI_RGB,
	}
	var bits unsafe.Pointer
	bmp := win.CreateDIBSection(dc, &bi, win.DIB_RGB_COLORS, &bits, 0, 0)
	if bmp == 0 || bits == nil {
		win.DeleteDC(dc)
		return 0, 0, false
	}
	old := win.SelectObject(dc, win.HGDIOBJ(bmp))
	pix := (*[1 << 28]byte)(bits)[: px*px*4 : px*px*4]
	for i := 0; i < px*px*4; i += 4 {
		// Premultiplied by alpha = 255, so the channels are the plain colour.
		pix[i] = col.B()
		pix[i+1] = col.G()
		pix[i+2] = col.R()
		pix[i+3] = 255
	}
	if u.scrimSpr == nil {
		u.scrimSpr = map[uint32]*scrimSprite{}
	}
	if len(u.scrimSpr) > 4 {
		for k, s := range u.scrimSpr {
			win.SelectObject(s.dc, s.old)
			win.DeleteObject(win.HGDIOBJ(s.bmp))
			win.DeleteDC(s.dc)
			delete(u.scrimSpr, k)
		}
	}
	u.scrimSpr[key] = &scrimSprite{dc: dc, bmp: bmp, old: old}
	return dc, old, true
}

// scrimSprite is the cached 2x2 premultiplied tile behind scrimOver.
type scrimSprite struct {
	dc  win.HDC
	bmp win.HBITMAP
	old win.HGDIOBJ
}

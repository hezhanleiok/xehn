//go:build windows

package main

import (
	"fmt"
	"math"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// The shell: a fixed rail on the left and the active page on the right, laid out
// the way ui-redesign-v2/web/s-*.html draws it (1440x900) scaled to this
// client's 1080-wide design grid.
//
// Two properties of the mock drive every number below:
//
//   - the rail is a PANE, not a card and not a collapsible strip: a flat --side
//     fill, a hairline on its right edge, the logo centred at the top, one white
//     "active" row with a 3px accent bar, and the version pinned to the foot;
//   - the page column is a single vertical stack of cards with one 20px gutter,
//     and every page's head is a title plus a subtitle on the same line, with
//     that page's own actions pushed to the right edge.
//
// The nav never collapses to icons: a nav without labels is not usable, so the
// rail keeps its width at every window size and the page column absorbs the
// extra pixels instead.
const (
	// railW is the pane width, straight from the mock: 208 at 1440.
	railW = 208.0

	// Page column padding: the mock's own 26 / 20 / 16.
	shellPadX = 26.0
	shellPadY = 16.0

	// The page head band: a 20px title, a 12px subtitle on the same baseline,
	// and the page's actions on the right edge. The body starts right below it.
	shellHeadH = 52.0
	shellBodyY = shellHeadH + 11

	// shellBodyFoot is the breathing room under a page's last card, so its
	// shadow stays inside the window.
	shellBodyFoot = 20.0

	// Nav rows: the mock's 56 high, 7 apart, radius 10.
	navRowH   = 56.0
	navRowGap = 7.0
	navRowR   = 10.0
)

// sidebarW is the rail width. Constant on purpose: stepping it with the window
// made the nav change size between a restored and a maximised window.
func (u *natUI) sidebarW() float64 {
	if u.dw <= 0 {
		return railW
	}
	sw := math.Round(u.dw * railW / 1440.0)
	if sw < 140 {
		sw = 140
	}
	if sw > 260 {
		sw = 260
	}
	return sw
}

func (u *natUI) contentX() float64 { return u.sidebarW() + shellPadX }

// bodyH is the height a page's content box may use, measured from the live
// window rather than from the design grid. It used to be the constant
// 700-shellBodyY-14, which is only correct when the window happens to be
// exactly 700 design units tall: on a shorter window every page overflowed
// (and the settings page's scrollbar lied about the range), and on a taller one
// the cards stopped short of the foot.
func (u *natUI) bodyH() float64 {
	h := u.dh - shellBodyY - shellBodyFoot
	if h < 160 {
		h = 160
	}
	return h
}

// contentW is the page column width in design units. It reads the live window,
// so maximising widens the cards instead of leaving a blank strip.
func (u *natUI) contentW() float64 { return u.dw - u.contentX() - shellPadX }

type navItem struct {
	page, icon, label string
}

// navItems is the mock's order: 首页 / 节点 / 日志 / 设置 / 关于. The node page
// is labelled 节点 (not 模式) because it owns the node list; the mode switch
// moved onto that page's own head band, where the mock puts it.
var navItems = []navItem{
	{pageHome, "home", "首页"},
	{pageNodes, "nodes", "节点"},
	{pageLogs, "logs", "日志"},
	{pageSettings, "settings", "设置"},
	{pageAbout, "info", "关于"},
}

func (u *natUI) paintShell(c *walk.Canvas) {
	u.paintSidebar(c)
	// Page-switch transition: the incoming page rises ~14 design px into place
	// over 240ms on an ease-out curve. Only the page (head + body) moves — the
	// rail, wallpaper, popups and caption stay pinned — and spinLoop keeps the
	// frames coming until the window closes.
	u.ay = 0
	if d := time.Since(u.pageAnimAt); d < 180*time.Millisecond {
		t := float64(d) / float64(180*time.Millisecond)
		e := 1 - (1-t)*(1-t)*(1-t)
		u.ay = int((1 - e) * 10 * u.k)
	}
	// Home is the poster view: no head of its own, its hero card starts directly
	// under the page padding.
	if u.m.page != pageHome {
		u.paintPageHead(c)
	}
	switch u.m.page {
	case pageNodes:
		u.paintNodes(c)
	case pageSettings:
		u.paintSettings(c)
	case pageAbout:
		u.paintAbout(c, u.contentX(), shellBodyY, u.contentW())
	case pageLogs:
		u.paintLogs(c)
	default:
		u.paintHome(c)
	}
	u.ay = 0
	// Open dropdown overlays next, so they sit above the page (and hit-testing
	// scans spots back to front), and the window buttons above everything.
	u.paintDropdownPopups(c)
	u.paintCaption(c, u.dw)
}

// paintWallpaper draws the window background and reports whether it covered the
// whole client area, so paint() can skip its own full-surface fill.
//
// The approved mock replaced the v4/v5 wallpapers (aurora glow, flowing wave
// bands) with a FLAT canvas colour: the cards and the rail are what carry the
// structure, and a tinted wash behind them fought the hairline borders. Flat is
// also the cheap answer to the frame budget — one fill instead of ~290 brush
// fills and ~70 ellipses per frame — but the off-screen bitmap stays, because a
// full-surface fill still costs a few milliseconds per frame that the connect
// animation cannot spare.
func (u *natUI) paintWallpaper(c *walk.Canvas, pxW, pxH int) bool {
	if u.blitWallpaper(c, pxW, pxH) {
		return true
	}
	if pxW <= 0 || pxH <= 0 {
		return false
	}
	u.paintWallpaperDirect(c, pxW, pxH)
	return true
}

// blitWallpaper copies the cached background, rebuilding it when the window size
// or the palette changed. Returns false when a bitmap could not be made, so the
// caller can fall back to painting directly rather than showing a blank window.
func (u *natUI) blitWallpaper(c *walk.Canvas, pxW, pxH int) bool {
	if pxW <= 0 || pxH <= 0 {
		return false
	}
	sig := fmt.Sprintf("%d|%d|%v", pxW, pxH, th.window)
	if u.wallBmp == nil || u.wallCV == nil || u.wallSig != sig {
		u.rebuildWallpaper(pxW, pxH, sig)
	}
	if u.wallBmp == nil || u.wallCV == nil {
		return false
	}
	return win.BitBlt(c.HDC(), 0, 0, int32(pxW), int32(pxH), u.wallCV.HDC(), 0, 0, win.SRCCOPY)
}

func (u *natUI) rebuildWallpaper(pxW, pxH int, sig string) {
	u.disposeWallpaper()
	bmp, err := walk.NewBitmapForDPI(walk.Size{Width: pxW, Height: pxH}, 96)
	if err != nil {
		return
	}
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		bmp.Dispose()
		return
	}
	u.paintWallpaperDirect(cv, pxW, pxH)
	u.wallBmp, u.wallCV = bmp, cv
	u.wallW, u.wallH, u.wallSig = pxW, pxH, sig
}

// disposeWallpaper releases the cached background. Must run when the window goes
// away; a stale bitmap is otherwise held for the life of the process.
func (u *natUI) disposeWallpaper() {
	if u.wallCV != nil {
		u.wallCV.Dispose()
		u.wallCV = nil
	}
	if u.wallBmp != nil {
		u.wallBmp.Dispose()
		u.wallBmp = nil
	}
	u.wallSig = ""
	u.wallW, u.wallH = 0, 0
}

func (u *natUI) paintWallpaperDirect(c *walk.Canvas, pxW, pxH int) {
	u.fillRect(c, th.window, pxRect(0, 0, pxW, pxH))
}

// wallpaperAt is the painted background colour at a design point. It used to
// reproduce the aurora/wave blend analytically so the connect key's halo could
// fade into it; the canvas is flat now, so this is the canvas colour and the
// halo blends into exactly what is behind it.
func (u *natUI) wallpaperAt(x, y float64) walk.Color { return th.window }

func clampScale(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// navRowBg paints the active/hover backing for one nav row: the mock draws the
// active row as a white card lifted off the rail, with a 3px accent bar on its
// left edge. Hover is the same card one shade quieter.
func (u *natUI) navRowBg(c *walk.Canvas, r walk.Rectangle, page string, x, y, w, h, rowR float64) {
	switch {
	case u.m.page == page:
		u.fillRound(c, th.card, r, rowR)
		padV := 8.0 * (h / navRowH)
		u.fillRound(c, th.accent, u.r(x, y+padV, 3, h-2*padV), 1.5)
	case u.m.hover == "nav:"+page:
		u.fillRound(c, th.cardHover, r, rowR)
	}
}

// paintSidebar is the rail: brand, nav, and the version pinned to the foot.
func (u *natUI) paintSidebar(c *walk.Canvas) {
	// The rail is a PANE: it must cover the window edge to edge. Taking the
	// height from the widget (the surface being painted) rather than from the
	// form keeps the rail and the version line flush with the bottom at every
	// window size — the form's client rectangle is briefly shorter while the
	// caption strip is applied, which left both a white band and a missing
	// version line.
	h := u.surfacePxH()
	if h <= 0 {
		h = u.sx(u.dh + capH)
	}
	sw := u.sidebarW()
	rs := sw / railW
	sep := u.sx(sw)

	// The rail runs the full height of the window — a pane, not a card — so it
	// is painted in device pixels and keeps its edge at any window size.
	u.fillRect(c, th.sidebar, pxRect(0, 0, sep, h))
	u.fillRect(c, th.line, pxRect(sep-1, 0, 1, h))

	// Brand: the mark centred at the top, the wordmark under it. The mock's
	// logo is 76 at 1440 (scales proportionally with the rail).
	logoW := 76.0 * rs
	brandTop := 20.0 * clampScale(rs, 0.78, 1.15)
	u.drawLogo(c, (sw-logoW)/2, brandTop, logoW)
	logoH := logoW * logoAspect
	nameY := brandTop + logoH + 4*clampScale(rs, 0.78, 1.15)
	u.textC(c, "XEHN", u.f.f10b, th.text, u.r(0, nameY, sw, 16))

	// Navigation. The active row is the only one with a backing; the rest are
	// icon + label in --t2, brightening to --t1 on hover. All spacing scales
	// proportionally with the rail so resizing the window never cramps labels.
	navPadX := 12.0 * rs
	navInX := 16.0 * rs
	navIcon := 22.0 * clampScale(rs, 0.76, 1.15)
	navGap := 14.0 * clampScale(rs, 0.70, 1.15)
	rowH := navRowH * clampScale(rs, 0.76, 1.12)
	rowGap := navRowGap * clampScale(rs, 0.76, 1.12)
	rowR := navRowR * clampScale(rs, 0.76, 1.12)
	navFont := u.f.f15
	if sw < 148 {
		navFont = u.f.f13
	} else if sw < 168 {
		navFont = u.f.f14
	}
	navY := nameY + 16 + 10*clampScale(rs, 0.75, 1.15)
	for i, n := range navItems {
		y := navY + float64(i)*(rowH+rowGap)
		r := u.r(navPadX, y, sw-2*navPadX, rowH)
		u.navRowBg(c, r, n.page, navPadX, y, sw-2*navPadX, rowH, rowR)
		iconCol, txtCol := th.dim, th.dim
		switch {
		case u.m.page == n.page:
			iconCol, txtCol = th.accent, th.text
		case u.m.hover == "nav:"+n.page:
			iconCol, txtCol = th.dim, th.text
		}
		u.icon(c, n.icon, navPadX+navInX, y+(rowH-navIcon)/2, navIcon, iconCol)
		tx := navPadX + navInX + navIcon + navGap
		u.txt(c, tx, y, sw-navPadX-tx-4, rowH, tr(n.label), navFont, txtCol)
		u.addSpot("nav:"+n.page, r, true)
	}

	// Foot: a hairline and the running version, centred — the mock's 42px band.
	//
	// footY is a DESIGN coordinate and every design y goes through sy(), which
	// adds capH to reach the surface. Adding capH here as well pushed the whole
	// band one title bar below the window, so the version line was clipped away
	// on every size — the "侧栏没有版本号" report. Use the body height (dh already
	// excludes the caption) and let sy() do the offset once.
	fullH := u.dh
	if b := u.surfacePxH(); b > 0 {
		fullH = float64(b)/u.k - capH
	}
	footH := 31.5
	footY := fullH - footH
	u.hline(c, 0, footY, sw-1, th.line)
	u.textC(c, shortVersion(), u.f.f8, th.faint, u.r(0, footY, sw, footH))
}

// pageHeadAction is one button on the right edge of a page's head band.
type pageHeadAction struct {
	id, label, icon string
	primary         bool
	enabled         bool
}

// paintPageHead draws the title + subtitle pair every page starts with, plus
// that page's own actions on the right edge. One function so the head's
// baseline, the hairline and the right-edge padding cannot drift between pages.
func (u *natUI) paintPageHead(c *walk.Canvas) {
	x, w := u.contentX(), u.contentW()
	const y = 4.0
	titleY, titleH := y, 20.0

	titleW := float64(u.measure(c, tr(u.pageTitle()), u.f.f15b))/u.k + 4
	u.txt(c, x, titleY, titleW, titleH, tr(u.pageTitle()), u.f.f15b, th.text)
	if u.m.page == pageNodes {
		// The node page's head carries the connection-mode switch where the other
		// pages carry a subtitle: the switch IS that page's subtitle (it says
		// which list you are looking at), and the counts moved into the table's
		// own footer where they describe the visible rows. Its measured width
		// becomes the left limit the tool group may not cross, so a narrow window
		// drops tools instead of drawing them over the switch.
		sw := u.paintConnModeSwitch(c, x+titleW+14, y, 25.5)
		u.nodesHeadLeft = x + titleW + 14 + sw + 12
	} else {
		subX := x + titleW + 12
		u.txt(c, subX, titleY+2, w-titleW-16, 16, tr(u.pageSubtitle()), u.f.f9, th.faint)
	}

	switch u.m.page {
	case pageSettings:
		acts := []pageHeadAction{{"set:reset", tr("恢复默认"), "refresh", false, true}}
		u.paintHeadActions(c, x, w, acts)
	case pageLogs:
		u.paintLogHeadActions(c, x, w)
	case pageNodes:
		u.paintNodesHeadTools(c, x, w)
	case pageAbout:
		// The mock keeps the About head empty: the version pill and the update
		// button live inside the hero card.
	}
	u.hline(c, x, shellHeadH-1, w, th.line)
}

// headActionsWidth measures a button group before drawing it, so the caller can
// reserve room and the group can be laid out right-to-left.
func headActionsWidth(acts []pageHeadAction) float64 {
	total := 0.0
	for i, a := range acts {
		if i > 0 {
			total += 8
		}
		total += headBtnW(a.label, a.icon != "")
	}
	return total
}

// headBtnW is a head button's width: the label plus its icon and padding, with a
// floor so the icon-only variants stay square.
func headBtnW(label string, withIcon bool) float64 {
	w := chipWidth(label) + 4
	if withIcon {
		w += 13.5
	}
	if len(label) == 0 {
		w = 25.5
	}
	if w < 54 && len(label) > 0 {
		w = 54
	}
	return w
}

// paintHeadActions draws a right-aligned group of head buttons.
func (u *natUI) paintHeadActions(c *walk.Canvas, x, w float64, acts []pageHeadAction) {
	bx := x + w - headActionsWidth(acts)
	for _, a := range acts {
		bw := headBtnW(a.label, a.icon != "")
		u.headButton(c, bx, 4, bw, 34, a)
		bx += bw + 8
	}
}

// headButton is the one bordered action button used in every page head: white
// card, hairline, optional leading glyph. It is deliberately the same shape as
// the mock's 复制 / 导出 / 清空 / 恢复默认 buttons.
func (u *natUI) headButton(c *walk.Canvas, x, y, w, h float64, a pageHeadAction) {
	r := u.r(x, y, w, h)
	bg, fg, line := th.card, th.text, th.line
	if a.primary {
		bg, fg, line = th.accent, th.accentText, th.accent
	} else if u.m.hover == a.id && a.enabled {
		bg = th.cardHover
	}
	if !a.enabled {
		fg = th.faint
	}
	u.fillRound(c, bg, r, ctrlRadius-1)
	u.strokeRound(c, line, r, ctrlRadius-1)
	if a.icon != "" {
		const is = 10.5
		tw := float64(u.measure(c, a.label, u.f.f10))/u.k + 2
		gx := x + (w-(is+5+tw))/2
		u.icon(c, a.icon, gx, y+(h-is)/2, is, fg)
		u.txt(c, gx+is+5, y, tw+2, h, a.label, u.f.f10, fg)
	} else {
		u.textC(c, a.label, u.f.f10, fg, r)
	}
	if a.enabled {
		u.addSpot(a.id, r, true)
	}
}

// setResetBtn is the settings page's header button (恢复默认). It sits in the
// head rather than as a row because a destructive reset is not a preference.
func (u *natUI) setResetBtn(c *walk.Canvas, x, y float64) {
	u.headButton(c, x, y, 104, 32, pageHeadAction{"set:reset", tr("恢复默认"), "refresh", false, true})
}

func (u *natUI) pageTitle() string {
	switch u.m.page {
	case pageNodes:
		return "节点"
	case pageSettings:
		return "设置"
	case pageAbout:
		return "关于"
	case pageLogs:
		return "日志"
	default:
		return "首页"
	}
}

func (u *natUI) pageSubtitle() string {
	switch u.m.page {
	case pageNodes:
		total, _, _, _ := u.modeCounts(u.m.set.ConnMode == "subscription")
		regions := u.nodeRegionCount()
		if u.m.set.ConnMode == "subscription" {
			return trf("%d 个节点 · %d 个地区 · 订阅模式", total, regions)
		}
		return trf("%d 个节点 · %d 个地区 · WARP 模式", total, regions)
	case pageSettings:
		return "改动即时保存"
	case pageAbout:
		return "本程序 · 开源许可 · 客户端更新 · 内核"
	case pageLogs:
		// The mock's "最近 2000 行" describes its own sample data. This client
		// keeps trimLogTarget lines, so the head states the real ceiling: a
		// retention claim the panel does not honour is worse than no claim.
		return trf("最近 %d 行 · 自动滚动已开启", trimLogTarget)
	default:
		return "快速概览 · 连接状态 · 节点信息"
	}
}

// nodeRegionCount is how many distinct countries the active mode's list covers,
// for the nodes head's subtitle. Derived from the same rows the table draws, so
// the count can never disagree with the visible list.
func (u *natUI) nodeRegionCount() int {
	seen := map[string]bool{}
	if u.m.set.ConnMode == "subscription" {
		for _, p := range u.subscriptionRows() {
			cc := p.CC
			if cc == "" {
				continue
			}
			seen[cc] = true
		}
		return len(seen)
	}
	for _, r := range u.modeRows(false) {
		cc := r.ce.NodeISO
		if cc == "" {
			cc = r.ce.Country
		}
		if cc == "" {
			continue
		}
		seen[cc] = true
	}
	return len(seen)
}

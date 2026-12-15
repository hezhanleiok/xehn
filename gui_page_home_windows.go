//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

// Home is the approved mock's poster layout: one hero card carrying the state
// word, the session line and the ring key; a single 3-cell info bar (exit IP /
// country / latency); and the node map card filling whatever height is left.
//
// Everything here is derived from the live logical window (u.dw/u.dh), so the
// page re-lays out instead of letterboxing. Business logic (connect
// orchestration, node picking, protocol switching) is reused unchanged — only
// the geometry and the painting live in this file.
//
// Two things from the previous layout are deliberately gone:
//
//   - the v5 hexagonal key. The mock replaces it with a thin track + a state
//     arc, which is also the honest answer to "how far along is this": the arc
//     is the only progress affordance on the page and it animates only while
//     the pipeline is actually running.
//   - the traffic chart / rate tiles / share donut. Their numbers survive as
//     the map card's header readout (live ↓/↑ plus the session total), which is
//     what a user checks at a glance; the per-category split moved out of the
//     poster view rather than being faked at a size nobody could read.

// homeGeo is one frame's resolved home layout, in design units.
type homeGeo struct {
	cx, x, w float64 // content centre, card-box left and width

	// Hero card and its vertical stack.
	heroY, heroH float64
	wordY        float64 // state word
	wordH        float64
	uptimeY      float64 // session line under the word
	uptimeH      float64
	discCY       float64 // ring centre
	discR        float64 // radius to the stroke's centre line
	ringW        float64 // stroke width
	ringSize     float64 // outer diameter, for the hit box
	ddX          float64 // protocol / node pill
	ddY          float64
	ddW          float64
	ddH          float64
	retryY       float64 // failed-state retry button
	retryH       float64
	showRetry    bool

	infoY, infoH float64

	mapY, mapH   float64
	mapHeadH     float64

	failed bool
	wwarp  bool
}

// homeLayout resolves the page against the live design grid. The vertical
// budget is spent top-down: the hero and the info bar take fixed, comfortable
// heights and the map card only ever receives the remainder — so a short window
// shrinks the map, never the connect key.
func (u *natUI) homeLayout() homeGeo {
	g := homeGeo{}
	g.x = u.contentX()
	g.w = u.contentW()
	g.cx = g.x + g.w/2
	g.failed = u.m.connFail && !u.m.connected && !u.m.connecting && !u.m.working
	g.wwarp = u.m.proto == protoWWarp

	const (
		// The mock's main column, 1:1: padding 16 / 26 / 20 with a 12px gap.
		padTop    = 16.0
		padBottom = 20.0
		gap       = 12.0
	)
	// Vertical budget. The mock's 322 / 88 are the heights at ITS window
	// (1440x900). Applying them as absolutes to a 1014x632 window made the hero
	// 51% of the page instead of 36% and left the map a 90px sliver — the
	// "启动按钮占的区域太大 / 地图被压缩没了" report.
	//
	// So the two fixed blocks keep the mock's PROPORTION and the map keeps a
	// guaranteed share. Clamped at both ends: never so tall that the map dies,
	// never so short that the ring and the pill do not fit.
	avail := u.dh - padTop - padBottom
	g.infoH = math.Round(avail * 0.098) // 88/900
	if g.infoH < 64 {
		g.infoH = 64
	}
	if g.infoH > 92 {
		g.infoH = 92
	}
	g.heroY = padTop
	// 36% of the body, the mock's own ratio, but always leaving the map at
	// least 26% of the page.
	heroShare := avail * 0.358
	if g.failed {
		heroShare = avail * 0.407
	}
	if maxHero := avail - g.infoH - 2*gap - math.Max(avail*0.26, 150); heroShare > maxHero {
		heroShare = maxHero
	}
	g.heroH = math.Round(heroShare)

	// Hero internals, from the mock: a 26px state word, a 14px line 7 below it,
	// the 170px key 14 under that, then the 400x46 pill 18 under the key. The
	// failed state adds a 46px retry button 18 below the pill.
	//
	// The key is whatever is LEFT after the text lines, the pill and the gaps,
	// so the stack always fits the card exactly. Gaps tighten first (they are
	// decoration), the key shrinks second (it is the page's primary control).
	const wordH, subH, pillH, retryH, retryG = 26.0, 14.0, 46.0, 46.0, 18.0
	// heroPadB is the clearance the pill keeps from the card's bottom edge. The
	// mock puts the pill 26 above it; anything under ~14 reads as touching.
	heroPadB := 26.0
	gap1, gap2, gap3 := 7.0, 14.0, 18.0
	controls := wordH + subH + pillH
	if g.failed {
		controls += retryG + retryH
		g.showRetry = true
	}

	// Tighten the gaps when the card is short enough that the mock's 170 key
	// would not fit; keep a floor so the blocks never touch.
	if g.heroH-(controls+gap1+gap2+gap3+170) < 0 {
		deficit := controls + gap1 + gap2 + gap3 + 170 - g.heroH
		take := math.Min(deficit, 9.0) // gap3 18 -> 9
		gap3 -= take
		deficit -= take
		if deficit > 0 {
			take = math.Min(deficit, 6.0) // gap2 14 -> 8
			gap2 -= take
			deficit -= take
		}
		if deficit > 0 {
			take = math.Min(deficit, 3.0) // gap1 7 -> 4
			gap1 -= take
			deficit -= take
		}
		if deficit > 0 {
			// Nothing left but the key: it takes the remaining cut, down to a
			// legibility floor. The card is then grown to keep the stack inside.
			g.heroH = math.Min(math.Max(g.heroH, controls+gap1+gap2+gap3+110), g.heroH+deficit)
		}
	}
	// The key's size is capped as a SHARE of the card's width as well as an
	// absolute 148. The mock's 170 was drawn on a 1440 page; on a 1014-wide
	// window the same 170 dominates the card ("启动按钮太大了"). 0.19 of the
	// card width keeps the mock's visual weight at every size.
	ringCap := math.Min(148, g.w*0.19)
	if ringCap < 96 {
		ringCap = 96
	}
	ring := g.heroH - (controls + gap1 + gap2 + gap3)
	if ring > ringCap {
		ring = ringCap
	}
	if ring < 96 {
		ring = 96
	}
	// The card is exactly its contents (plus a 2px hairline of clearance), so
	// nothing can be painted outside it. It was 4px short here before: the
	// stack's last element ended past the card's bottom edge and the pill was
	// clipped by it.
	if need := controls + gap1 + gap2 + gap3 + ring + 2; need > g.heroH {
		g.heroH = need
	}
	g.ringSize = ring
	g.ringW = math.Max(8, ring*12.0/170.0) // the mock's 12 on a 170 circle
	g.discR = ring/2 - g.ringW/2 - 1

	// The stack plus the card's own bottom padding is what the card must hold.
	// heroPadB is not optional decoration: without it the pill sits ON the
	// card's bottom edge ("快和第一个卡片的底边重合了").
	stackH := controls + gap1 + gap2 + gap3 + ring
	if h := g.heroY + stackH + heroPadB - g.heroY; h > g.heroH {
		g.heroH = h
	}
	top := g.heroY + (g.heroH-stackH)/2
	// Centring, but never so high that the bottom padding is spent on the top.
	if lim := g.heroY + g.heroH - stackH - heroPadB; top > lim {
		top = lim
	}
	if top < g.heroY+8 {
		top = g.heroY + 8
	}
	g.wordY, g.wordH = top, wordH
	g.uptimeY, g.uptimeH = top+wordH+gap1, subH
	g.discCY = top + wordH + gap1 + subH + gap2 + ring/2
	g.ddH = pillH
	// The pill is sized to its CONTENT (paintHomeDropdown measures it and
	// publishes the result back into g.ddW's own field): the mock's fixed 400
	// was drawn on a 1440 page, and on a 1014 window it reads as an empty bar
	// with a word in the middle. ddW here is only the fallback used before the
	// first measurement.
	g.ddW = math.Min(400, g.w-30)
	g.ddX = g.cx - g.ddW/2
	// The pill sits gap3 under the key, and the card reserves its own bottom
	// padding below it — the pill used to touch the card's bottom edge, which
	// is what "快和第一个卡片的底边重合了" describes.
	g.ddY = top + wordH + gap1 + subH + gap2 + ring + gap3
	g.retryH = retryH
	g.retryY = g.ddY + pillH + retryG

	g.infoY = g.heroY + g.heroH + gap
	g.mapY = g.infoY + g.infoH + gap
	g.mapH = u.dh - padBottom - g.mapY
	if g.mapH < 96 {
		g.mapH = 96
	}
	g.mapHeadH = 46
	if g.mapH < 170 {
		g.mapHeadH = 34
	}
	return g
}

// invalidateKeyBox asks for a repaint of just the region the ring key animates
// in — its halo, the arc, the state word and the session clock. Everything else
// on the page is unchanged from the frame already on screen.
//
// Returns false when the geometry is not usable yet (before the first frame, on
// another page, or a zero-size client area), so the caller can fall back to a
// whole-window repaint instead of leaving a stale frame up.
func (u *natUI) invalidateKeyBox() bool {
	if u.m.page != pageHome || u.mw == nil || u.k <= 0 || u.dw <= 0 {
		return false
	}
	g := u.homeLayout()
	if g.discR <= 0 {
		return false
	}
	// The halo reaches R+30 design px; 1.45 leaves margin for it at every
	// breakpoint, and the box is widened upward to cover the state word.
	reach := g.discR * 1.45
	x := u.sx(g.cx - reach)
	y := u.sy(g.wordY)
	w := u.s(reach * 2)
	h := u.sy(g.discCY+reach) - y
	if bottom := u.sy(g.uptimeY + g.uptimeH); bottom > y+h {
		h = bottom - y
	}
	return u.invalidateRect(walk.Rectangle{X: x, Y: y, Width: w, Height: h})
}

// paintHome paints the page.
func (u *natUI) paintHome(c *walk.Canvas) {
	g := u.homeLayout()
	t := time.Now()
	u.paintHero(c, g)
	u.span("主卡", t)
	t = time.Now()
	u.paintInfoBar(c, g)
	u.span("信息条", t)
	t = time.Now()
	u.paintMapCard(c, g)
	u.span("地图卡", t)
}

// ---------------------------------------------------------------------------
// Hero card: state word, session line, ring key, protocol pill
// ---------------------------------------------------------------------------

// paintHero is the mock's hero card: one white surface with the state word, a
// measured second line, the ring key and the protocol pill, all centred on the
// card's own axis.
func (u *natUI) paintHeroWord(c *walk.Canvas, g homeGeo) {
	// State word. The colour is the state, so the word alone answers "what is
	// happening" from across the room; 直连中 is its own state because a tunnel
	// that is up while the host proxy points elsewhere must not say 已连接.
	connecting := u.m.connecting || u.m.working
	word, col := tr("未连接"), th.dim
	switch {
	case u.m.connected && connecting:
		word, col = tr("正在断开"), th.warn
	case u.m.connected && u.m.proxyLost:
		word, col = tr("直连中"), th.warn
	case u.m.connected:
		word, col = tr("已连接"), th.ok
	case connecting:
		word, col = tr("正在连接"), th.text
	case g.failed:
		word, col = tr("连接失败"), th.bad
	}
	u.textC(c, word, u.f.f17b, col, u.r(g.x, g.wordY, g.w, g.wordH))
}

func (u *natUI) canPaintKeyBoxOnly(bounds walk.Rectangle, pxW, pxH int) bool {
	if u.m == nil || u.m.page != pageHome || u.m.dropOpen != "" || u.m.topOverlay() != nil || u.mapNeedSettle {
		return false
	}
	if bounds.Width <= 0 || bounds.Height <= 0 || (bounds.Width >= pxW && bounds.Height >= pxH) {
		return false
	}
	g := u.homeLayout()
	// Stay strictly inside the Hero card's solid interior so rounded corners,
	// shadow, border, info bar and map card remain untouched in the backbuffer.
	minX, minY := u.sx(g.x)+3, u.sy(g.heroY)+3
	maxX, maxY := u.sx(g.x+g.w)-3, u.sy(g.heroY+g.heroH)-3
	if bounds.X < minX || bounds.Y < minY || bounds.X+bounds.Width > maxX || bounds.Y+bounds.Height > maxY {
		return false
	}
	return !g.showRetry || bounds.Y+bounds.Height <= u.sy(g.retryY)
}

func (u *natUI) paintKeyBoxOnly(c *walk.Canvas, bounds walk.Rectangle) {
	g := u.homeLayout()
	u.fillRect(c, th.card, bounds)
	u.paintHeroWord(c, g)
	u.paintHomeLine(c, g)
	u.paintRingKey(c, g)
	if bounds.Y+bounds.Height > u.sy(g.ddY) {
		if w, ok := u.homeDropdownWidth(c, g); ok {
			g.ddW = w
			g.ddX = g.cx - w/2
		}
		u.paintHomeDropdown(c, g.ddX, g.ddY, g.ddW, g.ddH)
	}
}

func (u *natUI) paintHero(c *walk.Canvas, g homeGeo) {
	u.cardPlain(c, g.x, g.heroY, g.w, g.heroH)
	u.paintHeroWord(c, g)

	// Second line: the session clock once up, the elapsed attempt while one is
	// running, the last attempt's duration otherwise.
	u.paintHomeLine(c, g)

	u.paintRingKey(c, g)

	// Measure the pill's content and centre it, so the pill hugs what it says
	// instead of being a 400-wide bar with a word in the middle.
	if w, ok := u.homeDropdownWidth(c, g); ok {
		g.ddW = w
		g.ddX = g.cx - w/2
	}
	u.paintHomeDropdown(c, g.ddX, g.ddY, g.ddW, g.ddH)

	if g.showRetry {
		label := tr("重试")
		bw := float64(u.measure(c, label, u.f.f13b))/u.k + 45
		if bw < 90 {
			bw = 90
		}
		r := u.r(g.cx-bw/2, g.retryY, bw, g.retryH)
		bg := th.accent
		if u.m.hover == "connect" {
			bg = mix(th.accent, rx(255, 255, 255), 0.12)
		}
		u.fillRound(c, bg, r, pillRad(g.retryH))
		u.textC(c, label, u.f.f13b, th.accentText, r)
		u.addSpot("connect", r, true)
	}
}

// paintHomeLine is the hero's second line: mono for anything that is a clock,
// so the digits do not jitter between frames as the width changes.
func (u *natUI) paintHomeLine(c *walk.Canvas, g homeGeo) {
	connecting := u.m.connecting || u.m.working
	box := u.r(g.x+16, g.uptimeY, g.w-32, g.uptimeH)
	switch {
	case u.m.connected && !connecting:
		u.textC(c, clockText(sessionUptime(u.m.status)), u.f.fmonoM, th.faint, box)
	case connecting && !u.m.connected && !u.m.connectAt.IsZero():
		d := time.Since(u.m.connectAt)
		s := int64(d.Seconds())
		u.textC(c, trf("用时 %02d:%02d", s/60, s%60), u.f.fmonoM, th.faint, box)
	case u.m.connected && connecting:
		u.textC(c, tr("本次连接 ")+clockText(sessionUptime(u.m.status)), u.f.fmonoM, th.faint, box)
	case g.failed:
		line := trf("用时 %.1f 秒", u.m.connFailDur.Seconds())
		if note := oneLine(u.m.connFailMsg, 46); note != "" {
			line += " · " + note
		}
		u.textC(c, line, u.f.fmonoM, th.faint, box)
	case u.m.connFailDur > 0:
		u.textC(c, trf("上次连接用时 %.1f 秒", u.m.connFailDur.Seconds()), u.f.fmonoM, th.faint, box)
	default:
		u.textC(c, tr("点击圆形按键开始连接"), u.f.fmonoM, th.faint, box)
	}
}

// paintRingKey is the mock's connect control: a full --track groove with a
// state-coloured arc on top, a recessed inner disc, and the glyph. There is no
// gradient, no scan band and no rotation of the body — the arc is the motion.
func (u *natUI) paintRingKey(c *walk.Canvas, g homeGeo) {
	connecting := u.m.connecting || u.m.working
	connected := u.m.connected && !connecting
	winding := connecting && (!u.m.connecting || u.m.cancelling)
	failed := g.failed && !connecting
	clickable := (!u.m.working || u.m.connecting) && !u.m.cancelling

	t := float64(time.Now().UnixNano()) / 1e9
	cx, cy, r, sw := g.cx, g.discCY, g.discR, g.ringW

	// Which state colour the arc and glyph take.
	arc, glyph := th.accent, th.text
	switch {
	case connected:
		arc, glyph = th.ok, th.ok
	case failed:
		arc, glyph = th.bad, th.bad
	case winding:
		arc, glyph = th.warn, th.text
	case connecting:
		arc, glyph = th.accent, th.text
	}

	// Halo: a soft breath behind the disc, only while something is in flight or
	// the tunnel is up. Idle draws none — a glow around a button that is not
	// doing anything is decoration that reads as activity.
	if connected || connecting {
		str, period := 0.10, 3.4
		if connecting {
			str, period = 0.13, 2.0
		}
		str += 0.03 * (0.5 + 0.5*math.Sin(2*math.Pi*t/period))
		u.glowAlpha(c, cx, cy, r+26, r+26, arc, str, 0)
	}

	// Track, then the arc.
	u.circleStrokeW(c, th.track, cx, cy, r, sw)
	frac, start := u.ringFraction(t, connected, connecting, winding, failed)
	if frac > 0 {
		if frac >= 0.999 {
			u.circleStrokeW(c, arc, cx, cy, r, sw)
		} else {
			u.arcW(c, arc, cx, cy, r, sw, start, start+360*frac)
		}
	}

	// Inner disc + glyph.
	inner := r - sw/2 - 2
	u.circleFill(c, th.inset, cx, cy, inner)
	gs := inner * 1.18
	switch {
	case connected:
		u.polylineW(c, glyph, []walk.Point{
			u.p(cx-gs*0.24, cy+gs*0.02),
			u.p(cx-gs*0.05, cy+gs*0.21),
			u.p(cx+gs*0.26, cy-gs*0.20),
		}, math.Max(2.4, gs*0.10))
	default:
		u.powerGlyph(c, cx, cy, gs*0.82, glyph)
	}

	// Hit area is the ring's bounding circle plus a small margin; it stays
	// clickable while connecting so that click cancels the attempt.
	u.addSpot("connect", u.r(cx-g.ringSize/2-8, cy-g.ringSize/2-8, g.ringSize+16, g.ringSize+16), clickable)
}

// ringFraction returns how much of the circle the state arc covers and where it
// starts (degrees, 0 = 3 o'clock). The values are the mock's dash lengths over
// its 392 circumference; connecting is animated because the pipeline has no
// percentage to report and a frozen arc reads as a hung attempt.
func (u *natUI) ringFraction(t float64, connected, connecting, winding, failed bool) (frac, start float64) {
	const top = -90.0
	switch {
	case connected:
		return 1, top
	case failed:
		return 0, top
	case winding:
		return 0.30, top
	case connecting:
		// A constant-length arc travelling at constant speed. The previous
		// version modulated the length with a sine AND rotated the start, so the
		// arc visibly rocked back and forth ("正一下倒一下"); a fixed sweep that
		// only rotates reads as a spinner, which is what an unpriced wait is.
		return 0.30, top + math.Mod(t*220, 360)
	default:
		// Idle draws NO arc. The mock's idle frame has an 88/392 dash, but on
		// screen it reads as "a fifth of the way connected" on a button that is
		// doing nothing — the approved light/dark idle shots show a bare track,
		// and a stray blue arc there was the first thing reported as a bug.
		return 0, top
	}
}

// ---------------------------------------------------------------------------
// Protocol / node pill
// ---------------------------------------------------------------------------

// homeDropdownWidth measures the pill's natural width: the widest label it can
// show in this mode, plus the icon, the caption and its own padding. Reported in
// design units, clamped to a sane range so a long node name cannot turn the pill
// into a bar that spans the card.
func (u *natUI) homeDropdownWidth(c *walk.Canvas, g homeGeo) (float64, bool) {
	if g.ddH <= 0 {
		return 0, false
	}
	// widest = the content that will actually be drawn, not a fixed guess.
	var label string
	caption := tr("协议")
	if u.m.set.ConnMode == "subscription" {
		name, _, _, _ := u.homeActiveProxy()
		label = tr("自动选择")
		if name != "" {
			label = clipName(name)
		}
	} else {
		label = protoDisplayName(u.m.proto)
	}
	tw := float64(u.measure(c, label, u.f.f14))/u.k
	cw := float64(u.measure(c, caption, u.f.f8))/u.k
	// icon 13.5 + gap 6.75 + label + 6 + caption, then 96 of pill padding and
	// the chevron well.
	w := 13.5 + 6.75 + tw + 6 + cw + 96
	if w < 240 {
		w = 240
	}
	if max := math.Min(400, g.w-30); w > max {
		w = max
	}
	return w, true
}

// paintHomeDropdown is the wide pill under the key. In subscription mode it is
// the front-node picker — flag (or the auto bolt) + name + measured latency,
// opening the latency-sorted node list; in WARP mode it is the protocol picker —
// shield + protocol name + the 协议 caption, opening the six-protocol list. One
// pill, two meanings, both wired to the same actions the node page uses.
func (u *natUI) paintHomeDropdown(c *walk.Canvas, x, y, w, h float64) {
	box := u.r(x, y, w, h)
	u.fillRound(c, th.inset, box, pillRad(h))
	u.strokeRound(c, th.line, box, pillRad(h))
	enabled := !u.m.connecting && !u.m.cancelling
	sub := u.m.set.ConnMode == "subscription"
	hoverID := "drop:proto"
	if sub {
		hoverID = "drop:homenode"
	}
	if u.m.hover == hoverID && enabled {
		u.strokeRound(c, th.accentLine, box, pillRad(h))
	}

	const padX = 34.5 // the mock's 46 on a 400-wide pill
	if sub {
		name, cc, ms, hasMS := u.homeActiveProxy()
		lx := x + padX
		switch {
		case u.m.set.SubAutoSelect:
			bs := h - 13.5
			u.fillRound(c, mix(th.accent2, th.inset, 0.82), u.r(lx, y+6.75, bs, bs), 6)
			u.icon(c, "bolt", lx+bs*0.24, y+6.75+bs*0.24, bs*0.52, th.accent2)
			lx += bs + 6.75
		case cc != "":
			u.flagChip(c, lx, y+(h-12)/2, 18, 12, cc)
			lx += 18 + 6.75
		default:
			u.icon(c, "globe", lx, y+h/2-6.75, 13.5, th.accent)
			lx += 13.5 + 6.75
		}
		label := tr("自动选择")
		switch {
		case name != "" && u.m.set.SubAutoSelect:
			label = tr("自动 · ") + clipName(name)
		case name != "":
			label = clipName(name)
		case len(u.m.set.CustomProxies) == 0:
			label = tr("订阅节点 · 未导入")
		}
		latW := 0.0
		if hasMS {
			latW = u.textW(itoa(int64(ms))+"ms", 10) + 10
		}
		labelW := w - (lx - x) - latW - 26
		u.textL(c, label, u.f.f14, th.text, u.r(lx, y, labelW, h))
		if hasMS {
			u.textR(c, itoa(int64(ms))+"ms", u.f.f10b, homeLatColor(ms), u.r(x+w-latW-24, y, latW, h))
		}
		u.icon(c, "chevron", x+w-19, y+h/2-5, 10, th.faint)
		u.addSpot("drop:homenode", box, enabled)
		return
	}

	// WARP mode: icon + name, centred as one group like the mock's
	// layers-icon / WireGuard / 协议 row.
	name := protoDisplayName(u.m.proto)
	cap := tr("协议")
	nw := float64(u.measure(c, name, u.f.f14)) / u.k
	cw := float64(u.measure(c, cap, u.f.f8)) / u.k
	const (
		is  = 13.5
		gap = 6.75
	)
	groupW := is + gap + nw + 6 + cw
	gx := x + (w-groupW)/2
	u.icon(c, "shield", gx, y+h/2-is/2, is, th.dim)
	u.txt(c, gx+is+gap, y, nw+4, h, name, u.f.f14, th.text)
	u.txt(c, gx+is+gap+nw+6, y+2, cw+4, h, cap, u.f.f8, th.faint)
	u.icon(c, "chevron", x+w-19, y+h/2-5, 10, th.dim)
	u.addSpot("drop:proto", box, enabled)
}

// ---------------------------------------------------------------------------
// Info bar: exit IP / country / latency in one card
// ---------------------------------------------------------------------------

// paintInfoBar is the mock's single 88-tall strip: three equal cells separated by
// hairline dividers, each a small caption over a mono value. One card instead of
// three tiles — the three numbers answer one question ("where am I coming from,
// and how good is it"), so they belong on one surface.
func (u *natUI) paintInfoBar(c *walk.Canvas, g homeGeo) {
	u.cardPlain(c, g.x, g.infoY, g.w, g.infoH)
	cw := g.w / 3
	divH := 30.0
	for i := 1; i < 3; i++ {
		x := g.x + cw*float64(i)
		u.fillRect(c, th.line, u.r(x, g.infoY+(g.infoH-divH)/2, 1, divH))
	}
	capH2 := 11.0
	capY := g.infoY + g.infoH/2 - 16
	valY := capY + capH2 + 6

	// Cell 1: exit IP (the LAN address while idle). The mock draws the address
	// alone; the copy affordance is the whole cell's click target, so no icon
	// sits next to the digits (it read as a smudge on the address).
	cellX := g.x
	ipLabel := tr("本机 IP")
	if u.m.connected {
		ipLabel = tr("出口 IP")
	}
	u.textC(c, ipLabel, u.f.f8, th.dim, u.r(cellX, capY, cw, capH2))
	ip := u.displayIP()
	if ip == "" {
		u.textC(c, "—", u.f.fmonoV, th.faint, u.r(cellX, valY, cw, 20))
	} else {
		font := u.f.fmonoV
		if len(ip) > 20 {
			font = u.f.fmono
		}
		u.textC(c, ip, font, th.text, u.r(cellX, valY, cw, 20))
		u.addSpot("copyip", u.r(cellX, g.infoY, cw, g.infoH), true)
	}

	// Cell 2: country + its second name. Gated on the tunnel: the cached
	// geolocation describes the last EXIT address, so printing it beside a LAN
	// IP claimed a country the machine was not in ("192.168.5.8 · 美国").
	cellX = g.x + cw
	u.textC(c, tr("国家 / 地区"), u.f.f8, th.dim, u.r(cellX, capY, cw, capH2))
	cc, city := "", ""
	if u.m.connected {
		cc, city = u.displayGeo()
	}
	if cc == "" {
		u.textC(c, "—", u.f.f17, th.faint, u.r(cellX, valY, cw, 20))
	} else {
		name := regionLabel(cc)
		sub := regionSubName(cc)
		if city != "" {
			sub = strings.TrimSpace(regionSubName(cc) + " · " + city)
		}
		nw := float64(u.measure(c, name, u.f.f17)) / u.k
		sw := 0.0
		if sub != "" {
			sw = float64(u.measure(c, sub, u.f.f8))/u.k + 6
		}
		const flagW = 16.5
		groupW := flagW + 6 + nw + sw
		gx := cellX + (cw-groupW)/2
		u.flagChip(c, gx, valY+2, flagW, flagW, cc)
		u.txt(c, gx+flagW+6, valY, nw+4, 20, name, u.f.f17, th.text)
		if sub != "" {
			u.txt(c, gx+flagW+6+nw, valY+3, sw+4, 16, sub, u.f.f8, th.faint)
		}
	}

	// Cell 3: latency.
	cellX = g.x + 2*cw
	u.textC(c, tr("延迟"), u.f.f8, th.dim, u.r(cellX, capY, cw, capH2))
	ms := u.m.latency
	switch {
	case u.m.connected && ms > 0:
		u.textC(c, itoa(ms)+" ms", u.f.fmonoV, homeLatColor(int(ms)), u.r(cellX, valY, cw, 20))
	case u.m.connected:
		u.textC(c, tr("检测中…"), u.f.f9, th.faint, u.r(cellX, valY, cw, 20))
	default:
		u.textC(c, "—", u.f.fmonoV, th.faint, u.r(cellX, valY, cw, 20))
	}
}

// ---------------------------------------------------------------------------
// Node map card
// ---------------------------------------------------------------------------

// paintMapCard is the mock's map panel: a head row (title, node count, live
// rates) over a dot-matrix world map with one marker per country that actually
// has nodes.
//
// The dot matrix is a cached bitmap, not a per-frame scan: point-in-polygon over
// ~5000 grid points times twelve land masses is a few million operations, which
// is more than a whole frame's budget. The bitmap is rebuilt only when its size
// or the palette changes, exactly like the window wallpaper.
func (u *natUI) paintMapCard(c *walk.Canvas, g homeGeo) {
	u.cardPlain(c, g.x, g.mapY, g.w, g.mapH)

	// Head: title + node count on the left, the mock's tool cluster on the
	// right (地图/列表 switch, zoom pair, locate).
	headCY := g.mapY + g.mapHeadH/2
	padX := 13.5
	pinS := 11.25
	u.icon(c, "pin", g.x+padX, headCY-pinS/2, pinS, th.accent)
	title := tr("节点地图")
	tw := float64(u.measure(c, title, u.f.f10))/u.k + 4
	tx := g.x + padX + pinS + 6
	u.txt(c, tx, g.mapY, tw, g.mapHeadH, title, u.f.f10, th.text)
	countries := u.mapNodeCountries()
	total := 0
	for _, n := range countries {
		total += n
	}
	u.txt(c, tx+tw+4, g.mapY, 150, g.mapHeadH, trf("共 %d 个节点", total), u.f.f8, th.faint)
	u.paintMapTools(c, g, tx+tw+4)

	u.hline(c, g.x+1, g.mapY+g.mapHeadH, g.w-2, th.line)

	bodyY := g.mapY + g.mapHeadH
	bodyH := g.mapH - g.mapHeadH
	if bodyH < 30 {
		return
	}
	// The body is a rectangle inside a rounded card: clip it to the card's own
	// outline, or its square corners paint over the two bottom rounded ones and
	// over the 1px border, which is what the mock's overflow:hidden prevents.
	restore := u.clipRoundedCard(c, g.x, g.mapY, g.w, g.mapH, g.x+1, bodyY, g.w-2, bodyH)
	defer restore()
	if u.m.mapList {
		u.paintMapList(c, g.x+1, bodyY, g.w-2, bodyH, countries)
		return
	}
	u.paintNodeMap(c, g.x+1, bodyY, g.w-2, bodyH, countries)
	// The map is a draggable surface, not a picture: registering the body as one
	// spot is what lets onDown/onMove grab it. The head's own buttons are
	// registered later (paintMapTools) and therefore win the hit test.
	u.addSpot("map:pan", u.r(g.x+1, bodyY, g.w-2, bodyH), true)
}

// paintMapTools draws the head's right cluster, right to left: 定位, the zoom
// pair, then the 地图/列表 switch. Each control is a real spot — a dead button on
// a card that looks interactive is worse than no button.
func (u *natUI) paintMapTools(c *walk.Canvas, g homeGeo, reserveX float64) {
	cy := g.mapY + g.mapHeadH/2
	right := g.x + g.w - 13.5
	btnH := 18.0
	if g.mapHeadH < 30 {
		btnH = 16.0
	}
	// 定位: a pill with an icon and a label.
	locLabel := tr("定位")
	lw := float64(u.measure(c, locLabel, u.f.f8))/u.k + 26
	lr := u.r(right-lw, cy-btnH/2, lw, btnH)
	u.fillRound(c, th.inset, lr, btnH/2)
	u.strokeRound(c, th.line, lr, btnH/2)
	u.icon(c, "pin", right-lw+7, cy-4.5, 9, th.dim)
	u.txt(c, right-lw+17, cy-btnH/2, lw-19, btnH, locLabel, u.f.f8, th.dim)
	u.addSpot("map:locate", lr, true)
	right -= lw + 6

	// Zoom pair, right to left: + then −, the way the mock draws them.
	plusX := right - btnH
	minusX := plusX - 3 - btnH
	for _, b := range []struct {
		id     string
		x      float64
		isPlus bool
	}{{"map:zoomout", minusX, false}, {"map:zoomin", plusX, true}} {
		r := u.r(b.x, cy-btnH/2, btnH, btnH)
		u.circleFill(c, th.inset, b.x+btnH/2, cy, btnH/2)
		u.circleStrokeW(c, th.line, b.x+btnH/2, cy, btnH/2, 1)
		u.fillRect(c, th.dim, u.r(b.x+5, cy-0.6, btnH-10, 1.2))
		if b.isPlus {
			u.fillRect(c, th.dim, u.r(b.x+btnH/2-0.6, cy-5, 1.2, btnH-10))
		}
		u.addSpot(b.id, r, true)
	}
	right = minusX - 6

	// 地图 / 列表 switch. Each half names the view it selects, so clicking the
	// half you are already on is a no-op instead of a flip.
	labels := []struct {
		id, label string
		on        bool
	}{
		{"map:view:map", tr("地图"), !u.m.mapList},
		{"map:view:list", tr("列表"), u.m.mapList},
	}
	widths := make([]float64, len(labels))
	segW := 0.0
	for i, it := range labels {
		widths[i] = float64(u.measure(c, it.label, u.f.f8))/u.k + 18
		segW += widths[i]
	}
	segH := btnH + 4
	sr := u.r(right-segW-4, cy-segH/2, segW+4, segH)
	u.fillRound(c, th.inset, sr, 7)
	u.strokeRound(c, th.line, sr, 7)
	sx := right - segW
	for i, it := range labels {
		tr := u.r(sx, cy-segH/2+2, widths[i], segH-4)
		if it.on {
			u.fillRound(c, th.overlay, tr, 5)
		}
		col := th.dim
		if it.on {
			col = th.text
		}
		u.textC(c, it.label, u.f.f8, col, tr)
		u.addSpot(it.id, tr, true)
		sx += widths[i]
	}
	_ = reserveX
}

// paintMapList is the 列表 half of the head switch: the same countries the map
// plots, as a compact table. It exists because the switch is in the mock and a
// switch that does nothing is a lie.
func (u *natUI) paintMapList(c *walk.Canvas, x, y, w, h float64, countries map[string]int) {
	u.fillRect(c, th.inset, u.r(x, y, w, h))
	type row struct {
		cc    string
		n     int
		label string
	}
	rows := make([]row, 0, len(countries))
	for cc, n := range countries {
		rows = append(rows, row{cc, n, regionLabel(cc)})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].n != rows[j].n {
			return rows[i].n > rows[j].n
		}
		return rows[i].label < rows[j].label
	})
	const rowH = 26.0
	padX := 13.5
	max := int((h - 6) / rowH)
	if max > len(rows) {
		max = len(rows)
	}
	if max <= 0 {
		return
	}
	for i := 0; i < max; i++ {
		ry := y + 3 + float64(i)*rowH
		if i%2 == 1 {
			u.fillRect(c, mix(th.inset, th.card, 0.55), u.r(x, ry, w, rowH))
		}
		r := rows[i]
		u.flagChip(c, x+padX, ry+(rowH-11)/2, 16.5, 11, r.cc)
		u.txt(c, x+padX+22, ry, 140, rowH, r.label, u.f.f9, th.text)
		u.textR(c, itoa(int64(r.n)), u.f.fmono, th.dim, u.r(x+w-padX-80, ry, 80, rowH))
	}
}

// mapView is the lon/lat window the map is projected through. Zooming narrows
// it around the focused point, which is what makes 定位 meaningful: the map
// re-centres on the node you are actually exiting through.
type mapView struct{ lon0, lon1, lat0, lat1 float64 }

// mapFocus is the point the map is centred on, and it follows the session: the
// EXIT country once a tunnel is up, the machine's own country before that. That
// is the whole point of the panel — connecting must visibly move the map from
// "here" to "there", and a map that never moves is a picture, not a map.
//
// It deliberately does not fall back to m.status.Country while disconnected:
// that field still holds the previous session's exit, which is how the info bar
// once claimed "192.168.x.x · 美国".
func (u *natUI) mapFocus() (float64, float64) {
	cc, _ := u.displayGeo()
	if !u.m.connected {
		// displayGeo already returns the local country while idle; only look at
		// the exit when a tunnel is actually up.
		cc = u.m.localCC
	}
	if lon, lat, ok := countryLonLat(cc); ok {
		return lon, lat
	}
	return 15, 25 // middle of the populated world, not the empty Pacific
}

func (u *natUI) mapWindow() mapView {
	// The map is always framed on the focus country — 1.8x is the default view,
	// so the exit moving shows up as the land sliding under the marker instead
	// of a dot moving across a world that fills the card anyway. 定位 drops back
	// to the whole world.
	zoom := 1.8
	switch u.m.mapZoom {
	case 0:
		zoom = 1.8
	case 1:
		zoom = 2.6
	case 2:
		zoom = 3.6
	}
	if u.m.mapWorld {
		return mapView{-180, 180, -58, 84}
	}
	flon, flat := u.mapFocusAnimated()
	lonSpan := 360.0 / zoom
	latSpan := 142.0 / zoom
	lon0 := flon - lonSpan/2
	lat0 := flat - latSpan/2
	// Keep the window inside the projection's own bounds instead of letting it
	// run off the edge and paint an empty margin.
	if lon0 < -180 {
		lon0 = -180
	}
	if lon0+lonSpan > 180 {
		lon0 = 180 - lonSpan
	}
	if lat0 < -58 {
		lat0 = -58
	}
	if lat0+latSpan > 84 {
		lat0 = 84 - latSpan
	}
	return mapView{lon0, lon0 + lonSpan, lat0, lat0 + latSpan}
}

// mapMoveDur is how long the map takes to slide from the old focus to the new
// one. Long enough to read as movement (the point of the panel), short enough
// that it is not something to wait for.
const mapMoveDur = 520 * time.Millisecond

// mapFocusAnimated is mapFocus plus the two things the user asked for: the
// user's own drag, and an easing transition when the focus changes (connect,
// disconnect, or a switch to another exit country).
//
// The transition is driven by wall-clock time, not by a frame counter, so the
// result is identical at any frame rate — and it costs nothing when idle: once
// mapMoveDur has elapsed this is just mapFocus plus a constant, with no
// allocation and no ticker.
func (u *natUI) mapFocusAnimated() (float64, float64) {
	targetLon, targetLat := u.mapFocus()
	now := time.Now()
	// Start a transition whenever the target moved. lastFocus is what the map was
	// heading to last frame, so a country change mid-slide retargets cleanly.
	if u.m.lastFocusLon != 0 || u.m.lastFocusLat != 0 {
		if math.Abs(targetLon-u.m.lastFocusLon) > 0.01 || math.Abs(targetLat-u.m.lastFocusLat) > 0.01 {
			// Start from wherever the map is RIGHT NOW, not from the previous
			// target: otherwise a retarget mid-slide snaps back first.
			u.m.fromLon, u.m.fromLat = u.mapEasedFocus()
			u.m.focusAt = now
		}
	}
	u.m.lastFocusLon, u.m.lastFocusLat = targetLon, targetLat
	lon, lat := u.mapEasedFocus()
	return lon + u.m.panLon, lat + u.m.panLat
}

// mapEasedFocus interpolates from fromLon/fromLat to the live target with an
// ease-out curve. t>=1 returns the target exactly, so a settled map is stable.
func (u *natUI) mapEasedFocus() (float64, float64) {
	tLon, tLat := u.mapFocus()
	if u.m.focusAt.IsZero() {
		return tLon, tLat
	}
	t := float64(time.Since(u.m.focusAt)) / float64(mapMoveDur)
	if t >= 1 {
		return tLon, tLat
	}
	if t < 0 {
		t = 0
	}
	// Ease-out cubic: fast at first, settling gently — reads as a camera move
	// rather than as a linear scroll.
	e := 1 - math.Pow(1-t, 3)
	// Take the short way round the antimeridian, or a move from Japan to the
	// US west coast would sweep across Asia instead of the Pacific.
	dLon := tLon - u.m.fromLon
	if dLon > 180 {
		dLon -= 360
	}
	if dLon < -180 {
		dLon += 360
	}
	return u.m.fromLon + dLon*e, u.m.fromLat + (tLat-u.m.fromLat)*e
}

// mapMoving reports whether the focus transition is still in flight, so the
// frame loop knows it has to keep ticking. Idle maps cost nothing.
func (u *natUI) mapMoving() bool {
	if u.m.focusAt.IsZero() {
		return false
	}
	if time.Since(u.m.focusAt) >= mapMoveDur {
		return false
	}
	return true
}

// paintNodeMap draws the dot-matrix land and the node markers.
func (u *natUI) paintNodeMap(c *walk.Canvas, x, y, w, h float64, countries map[string]int) {
	r := u.r(x, y, w, h)
	if r.Width < 8 || r.Height < 8 {
		return
	}
	v := u.mapWindow()
	sig := fmt.Sprintf("%d|%d|%v|%v|%.2f|%.2f|%.2f|%.2f",
		r.Width, r.Height, th.inset, th.land, v.lon0, v.lon1, v.lat0, v.lat1)
	// A full rebuild costs 45-65ms (measured: TestMapRebuildCost), which is
	// three to four frames. Rebuilding per pointer move would make the map lag
	// behind the drag, so while the pan is in flight the CACHED bitmap is
	// copied with a pixel offset and only the newly exposed strip is left to
	// the background fill. It is slightly wrong at the edges for the duration of
	// the drag and is rebuilt crisply the moment the pointer comes up.
	if (u.m.mapDrag || u.mapMoving()) && u.mapCV != nil && u.mapSig != "" && u.mapW == r.Width && u.mapH == r.Height && !u.mapReceding(v) {
		dx := int(math.Round((u.mapShownLon0 - v.lon0) / (v.lon1 - v.lon0) * float64(r.Width)))
		dy := int(math.Round((v.lat1 - u.mapShownLat1) / (v.lat1 - v.lat0) * float64(r.Height)))
		u.fillRect(c, th.inset, r)
		win.BitBlt(c.HDC(), int32(r.X+dx), int32(r.Y+dy), int32(r.Width), int32(r.Height),
			u.mapCV.HDC(), 0, 0, win.SRCCOPY)
		if u.mapMoving() {
			u.mapNeedSettle = true
		}
	} else {
		u.mapNeedSettle = false
		if u.mapCV == nil || u.mapSig != sig {
			if u.rebuildMap(r.Width, r.Height, v, sig) == nil {
				u.fillRect(c, th.inset, r)
				return
			}
			u.mapShownLon0, u.mapShownLat1 = v.lon0, v.lat1
		}
		win.BitBlt(c.HDC(), int32(r.X), int32(r.Y), int32(r.Width), int32(r.Height),
			u.mapCV.HDC(), 0, 0, win.SRCCOPY)
	}

	// Markers, drawn live because they move with the session.
	pxOf := func(lon float64) float64 { return x + (lon-v.lon0)/(v.lon1-v.lon0)*w }
	pyOf := func(lat float64) float64 { return y + (v.lat1-lat)/(v.lat1-v.lat0)*h }

	activeCC, _ := u.displayGeo()
	if activeCC == "" && u.m.connected {
		activeCC = u.m.status.Country
	}
	for cc, n := range countries {
		lon, lat, ok := countryLonLat(cc)
		if !ok || strings.EqualFold(cc, activeCC) {
			continue
		}
		px, py := pxOf(lon), pyOf(lat)
		if px < x+4 || px > x+w-4 || py < y+4 || py > y+h-4 {
			continue
		}
		rad := 2.6
		if n > 1 {
			rad = 3.1
		}
		u.circleFill(c, mix(th.ok, th.inset, 0.55), px, py, rad+1.5)
		u.circleFill(c, th.ok, px, py, rad)
	}
	if lon, lat, ok := countryLonLat(activeCC); ok {
		px, py := pxOf(lon), pyOf(lat)
		if px >= x+14 && px <= x+w-14 && py >= y+10 && py <= y+h-10 {
			u.paintMapActive(c, px, py, activeCC)
		}
	}
}

// paintMapActive draws the focused node: the mock's double ring around a small
// gradient dot, with the country and city on a pill beside it.
func (u *natUI) paintMapActive(c *walk.Canvas, px, py float64, cc string) {
	t := float64(time.Now().UnixNano()) / 1e9
	pulse := 0.5 + 0.5*math.Sin(2*math.Pi*t/2.4)
	u.circleStrokeW(c, mix(th.inset, th.ok, 0.45+0.35*pulse), px, py, 12, 1)
	u.circleStrokeW(c, mix(th.inset, th.ok, 0.6), px, py, 8.6, 1)
	u.circleFill(c, th.ok, px, py, 5.6)
	u.circleFill(c, rx(255, 255, 255), px, py, 1.6)

	// Label pill: flag + country + city, like the mock's 东京 01 chip.
	label := regionLabel(cc)
	city := u.m.status.NodeCity
	if city == "" {
		city = regionSubName(cc)
	}
	lw := float64(u.measure(c, label, u.f.f9))/u.k + 34
	cw := 0.0
	if city != "" {
		cw = float64(u.measure(c, city, u.f.f8))/u.k + 6
	}
	total := lw + cw
	lx := px + 14
	if lx+total > u.contentX()+u.contentW()-8 {
		lx = px - 14 - total
	}
	r := u.r(lx, py-9, total, 18)
	u.fillRound(c, th.card, r, 9)
	u.strokeRound(c, th.line, r, 9)
	u.flagChip(c, lx+5, py-4.5, 13.5, 9, cc)
	u.txt(c, lx+22, py-9, lw-18, 18, label, u.f.f9, th.text)
	if city != "" {
		u.txt(c, lx+lw, py-9, cw+4, 18, city, u.f.f8, th.faint)
	}
}

// rebuildMap renders the land dot matrix into an offscreen bitmap. Returns nil
// when no bitmap could be made, so the caller can fall back to a flat fill
// rather than showing a hole.
func (u *natUI) rebuildMap(pxW, pxH int, v mapView, sig string) *walk.Bitmap {
	u.disposeMap()
	if pxW < 8 || pxH < 8 {
		return nil
	}
	bmp, err := walk.NewBitmapForDPI(walk.Size{Width: pxW, Height: pxH}, 96)
	if err != nil {
		return nil
	}
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		bmp.Dispose()
		return nil
	}
	u.fillRect(cv, th.inset, pxRect(0, 0, pxW, pxH))

	// Dots are ~7 device px apart at 100%; while the map is being DRAGGED the
	// pitch relaxes to 10, which nearly halves the onLand() evaluations and the
	// ellipse fills. The difference is invisible at drag speed and keeps the
	// pointer glued to the map instead of stepping behind it.
	pitch := math.Max(3, 7*u.k)
	rad := math.Max(0.9, 1.55*u.k)
	if u.m.mapDrag {
		pitch = math.Max(4, 10*u.k)
		rad = math.Max(0.8, 1.25*u.k)
	}
	fw, fh := float64(pxW), float64(pxH)
	// Select the solid brush and NULL_PEN once into cv.HDC() instead of doing
	// 3,000+ SelectObject round-trips through cv.FillEllipsePixels.
	hdc := cv.HDC()
	hBrush := win.CreateBrushIndirect(&win.LOGBRUSH{LbStyle: win.BS_SOLID, LbColor: win.COLORREF(th.land)})
	if hBrush != 0 {
		oldBrush := win.SelectObject(hdc, win.HGDIOBJ(hBrush))
		oldPen := win.SelectObject(hdc, win.GetStockObject(win.NULL_PEN))
		dotSpan := int32(2*rad+1) + 1 // match FillEllipsePixels' sizeCorrection=1
		for gy := pitch / 2; gy < fh; gy += pitch {
			lat := v.lat1 - gy/fh*(v.lat1-v.lat0)
			y0 := int32(gy - rad)
			for gx := pitch / 2; gx < fw; gx += pitch {
				lon := v.lon0 + gx/fw*(v.lon1-v.lon0)
				if !onLand(lon, lat) && !nearLand(lon, lat, 1.2) {
					continue
				}
				x0 := int32(gx - rad)
				win.Ellipse(hdc, x0, y0, x0+dotSpan, y0+dotSpan)
			}
		}
		win.SelectObject(hdc, oldPen)
		win.SelectObject(hdc, oldBrush)
		win.DeleteObject(win.HGDIOBJ(hBrush))
	} else if brush := u.fillBrush(th.land); brush != nil {
		for gy := pitch / 2; gy < fh; gy += pitch {
			lat := v.lat1 - gy/fh*(v.lat1-v.lat0)
			for gx := pitch / 2; gx < fw; gx += pitch {
				lon := v.lon0 + gx/fw*(v.lon1-v.lon0)
				if !onLand(lon, lat) && !nearLand(lon, lat, 1.2) {
					continue
				}
				cv.FillEllipsePixels(brush, walk.Rectangle{
					X: int(gx - rad), Y: int(gy - rad),
					Width: int(2*rad + 1), Height: int(2*rad + 1),
				})
			}
		}
	}
	u.mapBmp, u.mapCV, u.mapW, u.mapH, u.mapSig = bmp, cv, pxW, pxH, sig
	u.mapShownLon0, u.mapShownLat1 = v.lon0, v.lat1
	u.mapSpanLon, u.mapSpanLat = v.lon1-v.lon0, v.lat1-v.lat0
	return bmp
}

// mapReceding reports whether the current view is a different SPAN than the
// cached bitmap (a zoom or a resize), in which case an offset copy would smear
// the dots and a rebuild is the only correct answer. Only a pure pan — same
// span, different origin — can be copied.
func (u *natUI) mapReceding(v mapView) bool {
	if u.mapSpanLon <= 0 || u.mapSpanLat <= 0 {
		return true
	}
	dLon := math.Abs((v.lon1 - v.lon0) - u.mapSpanLon)
	dLat := math.Abs((v.lat1 - v.lat0) - u.mapSpanLat)
	return dLon > 0.5 || dLat > 0.5
}

// disposeMap releases the cached land bitmap. Must run when the window goes away
// or the palette changes; a stale bitmap is otherwise held for the process's
// life and would paint the previous theme's land colour.
func (u *natUI) disposeMap() {
	if u.mapCV != nil {
		u.mapCV.Dispose()
		u.mapCV = nil
	}
	if u.mapBmp != nil {
		u.mapBmp.Dispose()
		u.mapBmp = nil
	}
	u.mapW, u.mapH = 0, 0
	u.mapSig = ""
}

// mapNodeCountries counts the nodes per country for the active mode, so the map
// plots what the list actually contains.
func (u *natUI) mapNodeCountries() map[string]int {
	out := map[string]int{}
	if u.m.set.ConnMode == "subscription" {
		// Straight over the stored list rather than subscriptionRows(): the map
		// only needs a per-country count, and that helper sorts the whole list on
		// every call — which on this page would mean a sort per frame.
		for _, p := range u.m.set.CustomProxies {
			if u.m.set.ActiveSub != "" && p.SubID != u.m.set.ActiveSub {
				continue
			}
			if p.CC != "" {
				out[p.CC]++
			}
		}
		return out
	}
	for _, ce := range u.m.endpoints {
		cc := ce.NodeISO
		if cc == "" {
			cc = ce.Country
		}
		if cc != "" {
			out[cc]++
		}
	}
	return out
}


// oneLine clips s to at most n runes and strips newlines, for the single-line
// failure note under the state word.
func oneLine(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ---------------------------------------------------------------------------
// Open popups (painted above the pages by the shell)
// ---------------------------------------------------------------------------

func (u *natUI) paintDropdownPopups(c *walk.Canvas) {
	switch u.m.dropOpen {
	case "region":
		ax, ay, aw, ah := u.regionAnchor()
		u.paintRegionPopup(c, ax, ay, aw, ah)
	case "vpnregion":
		ax, ay, aw, ah := u.openvpnRegionAnchor()
		u.paintVPNRegionPopup(c, ax, ay, aw, ah)
	case "family":
		ax, ay, aw, ah := u.familyAnchor()
		u.paintFamilyPopup(c, ax, ay, aw, ah)
	case "preset":
		ax, ay, aw, ah := u.presetAnchor()
		u.paintPresetPopup(c, ax, ay, aw, ah)
	case "rank":
		ax, ay, aw, ah := u.rankAnchor()
		u.paintRankPopup(c, ax, ay, aw, ah)
	case "lang":
		ax, ay, aw, ah := u.settingsFieldAnchor()
		u.paintLangPopup(c, ax, ay, aw, ah)
	case "fontscale":
		ax, ay, aw, ah := u.settingsFieldAnchor()
		u.paintFontScalePopup(c, ax, ay, aw, ah)
	case "theme":
		ax, ay, aw, ah := u.settingsFieldAnchor()
		u.paintThemePopup(c, ax, ay, aw, ah)
	case "proto":
		g := u.homeLayout()
		u.paintProtoPopup(c, g.ddX, g.ddY, g.ddW, g.ddH)
	case "homenode":
		g := u.homeLayout()
		u.paintHomeNodePopup(c, g.ddX, g.ddY, g.ddW, g.ddH)
	case "connmode":
		ax, ay, aw, ah := u.connModeAnchor()
		u.paintConnModePopup(c, ax, ay, aw, ah)
	case "addmenu":
		ax, ay, aw, ah := u.modeAddAnchor()
		u.paintAddMenuPopup(c, ax, ay, aw, ah)
	case "submgr":
		ax, ay, aw, ah := u.modeSubAnchor(u.contentX(), u.contentW())
		u.paintSubMgrPopup(c, ax, ay, aw, ah)
	}
}

// paintHomeNodePopup is the subscription front-node picker opened from the home
// pill: a header, an auto-select row (lowest measured latency), the latency-sorted
// node list with flag + name + delay + tick, and a footer link to the mode page.
// It flips above the pill when below would clip, and the wheel scrolls the list.
func (u *natUI) paintHomeNodePopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	rows := u.homeNodeRows()
	visible := u.homeNodeVisible()
	const (
		headH = 30.0
		autoH = 44.0
		rowH  = 36.0
		footH = 32.0
		pad   = 8.0
	)
	listH := float64(visible) * rowH
	ph := pad*2 + headH + autoH + listH + footH
	pw := aw
	if pw < 320 {
		pw = 320
	}
	px := ax
	if px+pw > u.dw-8 {
		px = u.dw - 8 - pw
	}
	if px < 8 {
		px = 8
	}
	py := ay + ah + 8
	if py+ph > u.dh-8 {
		py = ay - 8 - ph
	}
	if py < 8 {
		py = 8
	}
	box := u.r(px, py, pw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.overlay, box, panelRadius)
	u.strokeRound(c, th.line, box, panelRadius)

	// Header.
	u.txt(c, px+16, py+pad, pw-140, headH, tr("选择节点 · 按延迟排序"), u.f.f9, th.faint)
	u.textR(c, trf("%d 个节点", len(rows)), u.f.f8, th.faint, u.r(px+pw-118, py+pad, 102, headH))

	// Auto-select row.
	autoY := py + pad + headH
	u.hline(c, px+12, autoY, pw-24, th.line2)
	autoR := u.r(px+8, autoY+4, pw-16, autoH-8)
	if u.m.hover == "subauto" {
		u.fillRound(c, th.cardHover, autoR, ctrlRadius)
	}
	bs := 30.0
	bx := px + 16
	by := autoY + (autoH-bs)/2
	u.fillRound(c, mix(th.accent2, th.card, 0.82), u.r(bx, by, bs, bs), 9)
	u.icon(c, "bolt", bx+bs*0.24, by+bs*0.24, bs*0.52, th.accent2)
	tx := bx + bs + 12
	u.txt(c, tx, autoY+6, pw-(tx-px)-50, 18, tr("自动选择"), u.f.f10b, th.text)
	sub := tr("当前最低延迟") + " · " + tr("未测")
	if best := bestMeasuredProxy(rows); best != "" {
		sub = tr("当前最低延迟") + " · " + clipName(best)
	}
	u.txt(c, tx, autoY+24, pw-(tx-px)-50, 14, sub, u.f.f8, th.dim)
	if u.m.set.SubAutoSelect {
		u.textC(c, "✓", u.f.f12b, th.accent2, u.r(px+pw-44, autoY, 32, autoH))
	}
	u.addSpot("subauto", autoR, true)

	// Node list (scrollable).
	listY := autoY + autoH
	maxScroll := len(rows) - visible
	if maxScroll < 0 {
		maxScroll = 0
	}
	if u.m.homeNodeScroll > maxScroll {
		u.m.homeNodeScroll = maxScroll
	}
	if u.m.homeNodeScroll < 0 {
		u.m.homeNodeScroll = 0
	}
	activeName, _, _, _ := u.homeActiveProxy()
	for i := 0; i < visible; i++ {
		idx := u.m.homeNodeScroll + i
		if idx >= len(rows) {
			break
		}
		p := rows[idx]
		ry := listY + float64(i)*rowH
		id := "subpick:" + p.Name
		rr := u.r(px+8, ry+2, pw-16, rowH-4)
		if p.Name == activeName {
			u.fillRound(c, mix(th.accent2, th.card, 0.90), rr, ctrlRadius)
		} else if u.m.hover == id {
			u.fillRound(c, th.cardHover, rr, ctrlRadius)
		}
		fx := px + 16
		if p.CC != "" {
			u.flagChip(c, fx, ry+(rowH-16)/2, 24, 16, p.CC)
		} else {
			u.icon(c, "globe", fx+2, ry+(rowH-16)/2, 16, th.faint)
		}
		nx := fx + 34
		msW := 64.0
		u.textL(c, clipName(p.Name), u.f.f10, th.text, u.r(nx, ry, pw-(nx-px)-msW-40, rowH))
		latTxt, latCol := tr("未测"), th.faint
		if p.DelayMS > 0 {
			latTxt = itoa(int64(p.DelayMS)) + "ms"
			latCol = homeLatColor(p.DelayMS)
		} else if p.DelayErr {
			latTxt, latCol = tr("超时"), th.bad
		}
		u.textR(c, latTxt, u.f.f9, latCol, u.r(px+pw-msW-30, ry, msW, rowH))
		if p.Name == activeName {
			u.textC(c, "✓", u.f.f10, th.accent2, u.r(px+pw-30, ry, 24, rowH))
		}
		u.addSpot(id, rr, true)
	}
	if maxScroll > 0 {
		thumbH := listH * float64(visible) / float64(len(rows))
		if thumbH < 20 {
			thumbH = 20
		}
		thumbY := listY + (listH-thumbH)*float64(u.m.homeNodeScroll)/float64(maxScroll)
		u.fillRound(c, th.line, u.r(px+pw-7, listY, 3, listH), 2)
		u.fillRound(c, th.faint, u.r(px+pw-7, thumbY, 3, thumbH), 2)
	}

	// Footer link to the mode page.
	footY := listY + listH
	u.hline(c, px+12, footY, pw-24, th.line2)
	u.txt(c, px+16, footY, pw-32, footH, tr("管理节点与分组 → 模式页"), u.f.f9, th.accent2)
	u.addSpot("subnodes", u.r(px+8, footY, pw-16, footH), true)
}

func (u *natUI) paintProtoPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 30.0
		pad  = 6.0
	)
	protos := []string{protoWG, protoAWG, protoWWarp, protoMASQUE, protoMASQUEH2, protoMASQUEMASQUE}
	ph := pad*2 + float64(len(protos))*rowH
	px, py := ax, ay+ah+6
	box := u.r(px, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	for i, p := range protos {
		ry := py + pad + float64(i)*rowH
		id := "proto:" + p
		r := u.r(px+6, ry, aw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if u.m.proto == p {
			col = th.accent
		}
		u.txt(c, px+16, ry+10, aw-120, 20, protoDisplayName(p), u.f.f10, col)
		// Core capability, so a protocol the installed mihomo cannot parse is
		// visibly marked before it is picked.
		state, stCol := tr("不可用"), th.bad
		if u.m.capab == nil {
			state, stCol = tr("未探测"), th.faint
		} else if u.protoOK(p) {
			state, stCol = tr("可用"), th.ok
		}
		u.statusDot(c, px+aw-74, ry+rowH/2, 3, stCol)
		u.txt(c, px+aw-64, ry+10, 50, 20, state, u.f.f8, th.dim)
		u.addSpot(id, r, !u.m.working && !u.m.connecting)
	}
}

// ---------------------------------------------------------------------------
// Region popup (settings proxy tab) and the region table
// ---------------------------------------------------------------------------

// settingsFieldAnchor is the rectangle of the control that opened the current
// dropdown. The settings rows have per-row control widths (176 for the IP-family
// box, 148 for the language box, 228 for the domain fields) and the column
// scrolls, so a recomputed offset table would drift from where the control was
// actually drawn. The paint pass publishes each control's design-space rectangle
// to ctrlRect when a dropdown is open, and every anchor below returns it — one
// source of truth for all popups.
func (u *natUI) settingsFieldAnchor() (x, y, w, h float64) {
	r := u.m.ctrlRect
	if r.Width <= 0 {
		return 0, 0, 0, 0
	}
	return float64(r.X), float64(r.Y), float64(r.Width), float64(r.Height)
}

// regionAnchor is the Psiphon egress dropdown.
func (u *natUI) regionAnchor() (x, y, w, h float64) { return u.settingsFieldAnchor() }

// openvpnRegionAnchor is the VPN Gate egress dropdown.
func (u *natUI) openvpnRegionAnchor() (x, y, w, h float64) { return u.settingsFieldAnchor() }

// familyAnchor is the address-family box.
func (u *natUI) familyAnchor() (x, y, w, h float64) { return u.settingsFieldAnchor() }

// presetAnchor is the routing-preset dropdown.
func (u *natUI) presetAnchor() (x, y, w, h float64) { return u.settingsFieldAnchor() }

// rankAnchor is the WARP endpoint-selection dropdown.
func (u *natUI) rankAnchor() (x, y, w, h float64) { return u.settingsFieldAnchor() }

// regionPopupRows is how many rows the Psiphon region popup shows at once; the
// wheel scrolls the rest (the live egress set can exceed 30 countries).
const regionPopupRows = 13

func (u *natUI) paintRegionPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 34.0
		pad  = 6.0
		pw   = 300.0
	)
	regions := currentPsiphonRegions()
	items := 1 + len(regions) // automatic + countries
	visible := items
	if visible > regionPopupRows {
		visible = regionPopupRows
	}
	ph := pad*2 + float64(visible)*rowH
	px := ax + aw - pw
	if px < 8 {
		px = 8
	}
	py := ay + ah + pad
	if py+ph > 686 {
		py = ay - pad - ph // open upward when below would clip
	}
	if py < 4 {
		py = 4
	}
	box := u.r(px, py, pw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	maxScroll := items - visible
	if u.m.regionScroll > maxScroll {
		u.m.regionScroll = maxScroll
	}
	if u.m.regionScroll < 0 {
		u.m.regionScroll = 0
	}
	cur := u.m.set.PsiphonRegion
	ry := py + pad
	for i := u.m.regionScroll; i < u.m.regionScroll+visible; i++ {
		cc := ""
		if i > 0 {
			cc = regions[i-1].cc
		}
		u.regionPopupRow(c, px, ry, pw, rowH, cc, cur == cc)
		ry += rowH
	}
}

// regionEnsureSelectedVisible scrolls the popup just enough to show the saved
// region when it opens (row 0 is automatic).
func (u *natUI) regionEnsureSelectedVisible() {
	cur := u.m.set.PsiphonRegion
	if cur == "" {
		return
	}
	for i, r := range currentPsiphonRegions() {
		if r.cc != cur {
			continue
		}
		idx := i + 1
		if idx < u.m.regionScroll {
			u.m.regionScroll = idx
		}
		if idx >= u.m.regionScroll+regionPopupRows {
			u.m.regionScroll = idx - regionPopupRows + 1
		}
		return
	}
}

func (u *natUI) regionPopupRow(c *walk.Canvas, x, y, w, h float64, cc string, cur bool) {
	id := "pickregion:" + cc
	r := u.r(x+6, y, w-12, h)
	if u.m.hover == id {
		u.fillRound(c, th.cardHover, r, ctrlRadius)
	}
	if cc == "" {
		u.icon(c, "globe", x+16, y+h/2-8, 16, th.dim)
	} else {
		u.flagChip(c, x+16, y+(h-18)/2, 26, 18, cc)
	}
	col := th.text
	if cur {
		col = th.accent
	}
	u.txt(c, x+54, y+(h-20)/2, w-190, 20, regionName(cc), u.f.f10, col)
	u.textR(c, regionSubName(cc), u.f.f8, th.faint, u.r(x+w-140, y+(h-18)/2, 124, 18))
	u.addSpot(id, r, true)
}

// paintRegionDropdownSmall is the settings-page region control: a compact
// edit-box-sized dropdown on one line.
func (u *natUI) paintRegionDropdownSmall(c *walk.Canvas, x, y, w, h float64, enabled bool) {
	box := u.r(x, y, w, h)
	u.fillRound(c, th.input, box, ctrlRadius)
	if u.m.hover == "drop:region" && enabled {
		u.strokeRound(c, th.accentLine, box, ctrlRadius)
	}
	cc := u.m.set.PsiphonRegion
	col := th.text
	if !enabled {
		col = th.faint
	}
	if cc == "" {
		u.icon(c, "globe", x+10, y+h/2-8, 16, col)
	} else {
		u.flagChip(c, x+10, y+(h-18)/2, 24, 18, cc)
	}
	u.textL(c, regionName(cc), u.f.f10, col, u.r(x+42, y, w-60, h))
	u.icon(c, "chevron", x+w-22, y+h/2-6, 12, th.faint)
	u.addSpot("drop:region", box, enabled)
}

// ---------------------------------------------------------------------------
// OpenVPN / VPN Gate region control
// ---------------------------------------------------------------------------

// vpnRegionPopupRows is how many rows the country popup shows at once; the
// wheel scrolls the rest (VPN Gate can expose 30+ countries).
const vpnRegionPopupRows = 9

func (u *natUI) paintOpenVPNRegionDropdownSmall(c *walk.Canvas, x, y, w, h float64, enabled bool) {
	box := u.r(x, y, w, h)
	u.fillRound(c, th.input, box, ctrlRadius)
	if u.m.hover == "drop:vpnregion" && enabled {
		u.strokeRound(c, th.accentLine, box, ctrlRadius)
	}
	cc := u.m.set.OpenVPNRegion
	col := th.text
	if !enabled {
		col = th.faint
	}
	if cc == "" {
		u.icon(c, "globe", x+10, y+h/2-8, 16, col)
	} else {
		u.flagChip(c, x+10, y+(h-18)/2, 24, 18, cc)
	}
	label := tr("自动选择（延迟最低）")
	if cc != "" {
		label = u.vpnCountryLabel(cc)
		if pin := u.m.set.OpenVPNNode; pin != "" {
			if n, ok := u.vpnNodeByID(pin); ok {
				label = u.vpnCountryLabel(n.CountryShort) + " · " + u.vpnNodeSlot(n)
			}
		}
	}
	u.textL(c, label, u.f.f10, col, u.r(x+42, y, w-60, h))
	u.icon(c, "chevron", x+w-22, y+h/2-6, 12, th.faint)
	u.addSpot("drop:vpnregion", box, enabled)
}

// VPN Gate picker rows. The popup is a small tree, not a flat list: a country
// collapses to one row, and expanding it adds an "auto" row plus every relay in
// that country with its measured latency — the same shape as the phone client's
// picker.
const (
	vpnRowAuto = iota
	vpnRowCountry
	vpnRowCountryAuto
	vpnRowNode
)

type vpnPopupRow struct {
	kind    int
	cc      string
	country vpnGateCountry
	node    vpnGateNode
}

func (u *natUI) vpnPopupRows() []vpnPopupRow {
	rows := make([]vpnPopupRow, 0, 1+len(u.m.vpnCountries))
	rows = append(rows, vpnPopupRow{kind: vpnRowAuto})
	for _, co := range u.m.vpnCountries {
		rows = append(rows, vpnPopupRow{kind: vpnRowCountry, cc: co.CC, country: co})
		if !strings.EqualFold(u.m.vpnExpanded, co.CC) {
			continue
		}
		rows = append(rows, vpnPopupRow{kind: vpnRowCountryAuto, cc: co.CC, country: co})
		for _, n := range u.vpnNodesIn(co.CC) {
			rows = append(rows, vpnPopupRow{kind: vpnRowNode, cc: co.CC, node: n})
		}
	}
	return rows
}

// vpnNodesIn is the per-country node list in the phone client's order: class
// (residential before datacenter), then measured latency, then the API's
// self-reported ping. The slice is a copy — the popup must not reorder the pool.
func (u *natUI) vpnNodesIn(cc string) []vpnGateNode {
	var out []vpnGateNode
	for _, n := range u.m.vpnNodes {
		if strings.EqualFold(n.CountryShort, cc) {
			out = append(out, u.withProbeResult(n))
		}
	}
	sortVPNGateNodesByLatency(out)
	return out
}

// withProbeResult overlays this session's measured state onto a pool node.
// A pool refresh rebuilds every vpnGateNode with empty probe fields, so the
// list would fall back to 未检测 while the results still existed — reading them
// from the id-keyed table keeps the rows truthful across rebuilds.
func (u *natUI) withProbeResult(n vpnGateNode) vpnGateNode {
	r, ok := u.m.probeResults[n.id()]
	if !ok {
		return n
	}
	n.ProbeState = r.State
	n.ProbeMS = r.MS
	n.MeasuredBps = r.Bps
	n.ProbeErr = r.Err
	if r.State == "ok" {
		n.LatencyMS = r.MS
	}
	return n
}

func (u *natUI) vpnNodeByID(id string) (vpnGateNode, bool) {
	for _, n := range u.m.vpnNodes {
		if n.id() == id {
			return n, true
		}
	}
	return vpnGateNode{}, false
}

// vpnEnsureRowVisible scrolls the popup just enough to keep idx on screen.
func (u *natUI) vpnEnsureRowVisible(idx int) {
	if idx < 0 {
		return
	}
	if idx < u.m.vpnScroll {
		u.m.vpnScroll = idx
	}
	if idx >= u.m.vpnScroll+vpnRegionPopupRows {
		u.m.vpnScroll = idx - vpnRegionPopupRows + 1
	}
	if u.m.vpnScroll < 0 {
		u.m.vpnScroll = 0
	}
}

// vpnNodeSlot numbers a relay inside its country and class, in the order the
// expanded list shows it: JP家宽01, JP家宽02, JP机房01… The phone client's
// reasoning applies verbatim: the class tag is part of the name because that is
// what the user picks between, and numbering each block separately keeps the
// number stable when a different class sorts above it.
func (u *natUI) vpnNodeSlot(n vpnGateNode) string {
	key := n.classKey()
	var same []vpnGateNode
	for _, x := range u.vpnNodesIn(n.CountryShort) {
		if x.classKey() == key {
			same = append(same, x)
		}
	}
	idx := -1
	for i := range same {
		if same[i].id() == n.id() {
			idx = i
			break
		}
	}
	label := strings.ToUpper(n.CountryShort) + n.classTag()
	if idx >= 0 {
		return fmt.Sprintf("%s%02d", label, idx+1)
	}
	return label
}

// vpnNodeLatencyLabel is the node row's right-hand label. A refresh only
// fetches the list, so rows start at 未检测. The MANUAL OpenVPN handshake test
// is the only thing that produces the three required values: 类型 / 延迟 / 速度
// (or 失败). Self-reported Ping/Score are deliberately never shown here —
// they are not measurements.
//
// The row paints the three parts in separate columns (see vpnNodePopupRow), so
// this function is no longer what the picker draws; it stays as the one-place
// summary used by tests and any caller that wants the whole line at once.
func vpnNodeLatencyLabel(n vpnGateNode) string {
	switch n.ProbeState {
	case "fail":
		// The user asked for one word here: 超时, in red. The stage detail
		// (端口不可达 / 握手超时 / 下载中断) stays in the log where it is
		// actionable, instead of widening a 96px column.
		return tr("超时")
	case "ok":
		return trf("%s·%dms·%s", n.classTag(), n.ProbeMS, vpnProbeSpeedText(n.MeasuredBps))
	case "partial":
		// Handshake proved the relay works; only the speed sample was skipped.
		// Show the latency it did measure rather than a red 超时.
		return trf("%s·%dms·%s", n.classTag(), n.ProbeMS, tr("未测速"))
	default:
		return tr("未检测")
	}
}

// vpnNodeLatencyText is the latency column alone.
func vpnNodeLatencyText(n vpnGateNode) string {
	switch n.ProbeState {
	case "fail":
		return tr("超时")
	case "ok", "partial":
		// "partial" measured a handshake but skipped the speed sample; the
		// latency is real, so it belongs in this column.
		return trf("%dms", n.ProbeMS)
	default:
		return tr("未检测")
	}
}

// vpnNodeSpeedText is the throughput column alone. It is empty unless a real
// download was measured: printing "0KB/s" next to a node that was never tested
// claims a measurement that does not exist.
func vpnNodeSpeedText(n vpnGateNode) string {
	if n.ProbeState != "ok" || n.MeasuredBps <= 0 {
		return ""
	}
	return vpnProbeSpeedText(n.MeasuredBps)
}

func vpnProbeSpeedText(bps int64) string {
	switch {
	case bps >= 1<<20:
		return trf("%.1fMB/s", float64(bps)/(1<<20))
	case bps > 0:
		return trf("%dKB/s", bps/1024)
	default:
		return "0KB/s"
	}
}

// vpnCountrySub is the country row's right-hand line, matching the phone
// client: the pool size and how many of its relays answered the probe.
func vpnCountrySub(c vpnGateCountry) string {
	if c.Responded > 0 {
		return trf("%d 个 · %d 有响应", c.Count, c.Responded)
	}
	return trf("%d 个", c.Count)
}

// vpnPopupWidth sizes the picker to its CONTENT instead of a fixed 520: the
// widest country name, the node columns (name / transport / latency / speed),
// and the two header buttons, whichever needs more. A fixed 520 left a big
// empty gutter on every row ("空白地方太多") while still being able to clip a
// long name.
func (u *natUI) vpnPopupWidth(c *walk.Canvas) float64 {
	// Node row: flag+chevron gutter, name, transport chip, latency, speed.
	node := 68.0 + 120.0 + 46.0 + 74.0 + 86.0 + 20.0
	// Country row: flag, chevron, name, count/responded, min latency.
	country := 68.0 + 90.0 + 132.0 + 74.0 + 32.0
	w := math.Max(node, country)
	// The widest country name sets the floor, so no row ever truncates it.
	for _, co := range u.m.vpnCountries {
		nw := 68.0 + float64(u.measure(c, vpnCountryName(co), u.f.f10))/u.k + 12
		nw += 132 + 10 + 74 + 32 // right-hand columns
		if nw > w {
			w = nw
		}
	}
	// Header: title + 延迟测试 + 刷新节点, plus the padding they need.
	if hw := 16.0 + 60 + 8 + 82 + 8 + 96 + 16; hw > w {
		w = hw
	}
	// The probe progress line is the longest thing in the popup: it carries the
	// scope, the counter and the node id. Give it room to be read whole, and
	// clamp the result so the popup stays a popover.
	// Measured from the real format, not a translated sample: the longest the
	// progress line ever gets is one full run with failures.
	progSample := trf("延迟测试完成 %d/%d · %s · 成功 %d / 失败 %d", 999, 999,
		trf("指定国家 %s · 共 %d 个", "JP", 999), 999, 999)
	prog := float64(u.measure(c, progSample, u.f.f9))/u.k + 64
	if prog > w {
		w = prog
	}
	if w < 380 {
		w = 380
	}
	if w > 620 {
		w = 620
	}
	return w
}

func (u *natUI) paintVPNRegionPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH      = 34.0
		pad       = 6.0
		headerH   = 34.0
		progressH = 22.0 // 延迟测试进度条
	)
	pw := u.vpnPopupWidth(c)
	empty := len(u.m.vpnCountries) == 0
	logPanel := u.vpnPoolLogPanelH()
	panelH := progressH + logPanel
	rows := u.vpnPopupRows()
	visible := len(rows)
	if visible > vpnRegionPopupRows {
		visible = vpnRegionPopupRows
	}
	bodyRows := visible
	if empty {
		// The empty state keeps a note row under the header: the refresh button
		// is the one control that must stay reachable when there is no list.
		bodyRows = 1
	}
	ph := pad*2 + headerH + panelH + float64(bodyRows)*rowH
	px := ax + aw - pw
	if px < 8 {
		px = 8
	}
	py := ay + ah + pad
	if py+ph > 686 {
		py = ay - pad - ph // open upward when below would clip
	}
	if py < 4 {
		py = 4
	}
	box := u.r(px, py, pw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	u.vpnPickerHeader(c, px, py+pad, pw, headerH)
	u.vpnProbeProgressRow(c, px, py+pad+headerH, pw, progressH)
	if logPanel > 0 {
		u.vpnPoolLogPanel(c, px, py+pad+headerH+progressH, pw, logPanel)
	}
	if empty {
		note := u.m.vpnPoolNote
		if note == "" {
			note = tr("暂无 VPN Gate 节点，点右上角「刷新节点」获取")
		}
		col := th.faint
		if !u.m.vpnPoolBusy {
			col = th.accent
		}
		u.txt(c, px+16, py+pad+headerH+panelH+(rowH-20)/2, pw-32, 20, note, u.f.f9, col)
		return
	}

	maxScroll := len(rows) - visible
	if u.m.vpnScroll > maxScroll {
		u.m.vpnScroll = maxScroll
	}
	if u.m.vpnScroll < 0 {
		u.m.vpnScroll = 0
	}
	cur := u.m.set.OpenVPNRegion
	pin := u.m.set.OpenVPNNode
	top := py + pad + headerH + panelH
	for i := u.m.vpnScroll; i < u.m.vpnScroll+visible && i < len(rows); i++ {
		ry := top + float64(i-u.m.vpnScroll)*rowH
		row := rows[i]
		switch row.kind {
		case vpnRowAuto:
			u.vpnRegionPopupRow(c, px, ry, pw, rowH, "", tr("自动选择"), "", cur == "" && pin == "")
		case vpnRowCountry:
			// The country row carries the scope: clicking it SELECTS that
			// country's nodes for the next 延迟测试 and leaves the popup open
			// and expanded, so the newly tested numbers are visible. Only 自动选择
			// (and picking a single node) closes the popup.
			u.vpnCountryPopupRow(c, px, ry, pw, rowH, row.country, cur == row.cc, strings.EqualFold(u.m.vpnExpanded, row.cc))
		case vpnRowCountryAuto:
			// This row and the country name above it do the SAME thing (select
			// that country as the scope, popup stays open). It is kept because
			// the mock has it and because it is the obvious target once the list
			// is expanded — but it must not behave like the global 自动选择,
			// which closes the popup.
			u.vpnRegionPopupRowScoped(c, px, ry, pw, rowH, row.cc, tr("自动选择"), vpnCountrySub(row.country), cur == row.cc && pin == "")
		case vpnRowNode:
			u.vpnNodePopupRow(c, px, ry, pw, rowH, row.node, pin != "" && pin == row.node.id())
		}
	}
}

// vpnPoolLogPanelH is the height the refresh log needs right now. Zero hides
// the panel entirely: an idle picker with nothing to say must not carry an
// empty box, which is what makes a popover look unfinished.
// vpnPoolLogPanelH is the height of the refresh tail: ONE line, always.
//
// It used to grow a row per step (5-8 rows on a real refresh), which pushed the
// country list down by more than 100px every time the button was pressed — the
// list visibly jumped and the popup had to be re-read. A single line with the
// newest step answers "is it still working?" without moving anything.
func (u *natUI) vpnPoolLogPanelH() float64 {
	if len(u.m.vpnPoolLog) == 0 {
		return 0
	}
	const lineH = 15.0
	return 8 + lineH + 4
}

// vpnPoolLogPanel draws the 刷新节点 progress tail directly under the probe
// row: one compact line per step, newest at the bottom, the error step in the
// bad colour. It mirrors the 日志 page's anatomy (time + message) at popover
// scale, so the same run reads the same way in both places.
func (u *natUI) vpnPoolLogPanel(c *walk.Canvas, x, y, w, h float64) {
	const lineH = 15.0
	box := u.r(x+16, y+2, w-32, h-6)
	u.fillRound(c, th.inset, box, 6)
	// ONE line, no timestamp. The clock column answered "when did this happen"
	// for a list of steps that the 日志 page still keeps in full; here the only
	// question is "what is it doing right now", and a bare sentence reads
	// better than a sentence squeezed next to a time it does not need.
	ln := u.m.vpnPoolLog[len(u.m.vpnPoolLog)-1]
	col := th.dim
	if ln.err {
		col = th.bad
	}
	u.txt(c, x+26, y+5, w-26-16, lineH, oneLine(ln.text, 110), u.f.f8, col)
}

// vpnProbeProgressRow sits directly under the 延迟测试 button. It shows the
// scope (全部 / 指定国家 / 指定节点), the done/total counter, the node currently
// being tested and a thin progress bar. Nothing here runs automatically: the
// counters are only set by a manual button press.
//
// The refresh log (vpnPoolLogPanel) hangs below this row, so the row is kept to
// one line: two stacked progress boxes read as a broken layout, not as two
// separate features.
func (u *natUI) vpnProbeProgressRow(c *walk.Canvas, x, y, w, h float64) {
	bar := u.r(x+16, y+1, w-32, h-4)
	u.fillRound(c, th.chip, bar, 5)
	text := ""
	switch {
	case u.m.vpnProbeBusy:
		text = trf("延迟测试 %d/%d · %s · %s", u.m.vpnProbeDone, u.m.vpnProbeTotal,
			u.m.vpnProbeNote, u.m.vpnProbeCurrent)
	case u.m.vpnProbeTotal > 0:
		text = trf("延迟测试完成 %d/%d · %s · 成功 %d / 失败 %d",
			u.m.vpnProbeDone, u.m.vpnProbeTotal, u.m.vpnProbeNote, u.m.vpnProbeOK, u.m.vpnProbeFail)
	default:
		text = tr("节点未检测 · 点「延迟测试」做真实 OpenVPN 握手与下载测速")
	}
	u.txt(c, x+24, y+1, w-48, h-3, text, u.f.f9, th.text)
	if u.m.vpnProbeTotal > 0 {
		ratio := float64(u.m.vpnProbeDone) / float64(u.m.vpnProbeTotal)
		if ratio > 1 {
			ratio = 1
		}
		if ratio < 0 {
			ratio = 0
		}
		u.fillRound(c, th.accent, u.r(x+16, y+h-5, (w-32)*ratio, 3), 2)
	}
}

// vpnPickerHeader 是出口地区弹窗的标题行：固定的「出口地区」标签、池子规模，
// 加两枚常驻按钮——「延迟测试」(vpnprobe) 与「刷新节点」(vpnrefresh)。
//
// 刷新节点必须在这里：VPN Gate 的列表是活快照，用户在选中某个国家之前就得先
// 把列表刷成当下的，否则选到的是上一次运行残留的死中继。赛风出口没有这枚按钮，
// 它的地区列表随每次连接自动重建（refreshPsiphonRegionsFromDataStore）。
func (u *natUI) vpnPickerHeader(c *walk.Canvas, x, y, w, h float64) {
	const (
		bh   = 26.0
		gap  = 8.0
		padX = 16.0
	)
	by := y + (h-bh)/2

	// 右起：刷新节点（主操作，带图标）→ 延迟测试。
	refreshW := 96.0
	probeW := 82.0
	refreshR := u.r(x+w-padX-refreshW, by, refreshW, bh)
	probeR := u.r(x+w-padX-refreshW-gap-probeW, by, probeW, bh)

	u.txt(c, x+padX, y+(h-20)/2, w-2*padX-refreshW-probeW-gap-10, 20,
		tr("出口地区"), u.f.f10b, th.text)

	// 延迟测试：busy 时置灰并显示「测试中…」，同时不再注册热区（禁用）。
	plabel := tr("延迟测试")
	pcol := th.accent
	pbg := th.accentSoft
	if u.m.vpnProbeBusy {
		plabel = tr("测试中…")
		pcol = th.faint
		pbg = th.chip
	}
	u.fillRound(c, pbg, probeR, ctrlRadius)
	u.textC(c, plabel, u.f.f9, pcol, probeR)
	if !u.m.vpnProbeBusy {
		u.addSpot("vpnprobe", probeR, true)
	}

	// 刷新节点：是主操作，用实心强调色 + 图标，和「延迟测试」区分开。
	rlabel := tr("刷新节点")
	rfg := th.accentText
	rbg := th.accent
	if u.m.vpnPoolBusy {
		rlabel = tr("刷新中…")
		rfg = th.faint
		rbg = th.chip
	}
	u.fillRound(c, rbg, refreshR, ctrlRadius)
	// 图标 + 文字整体居中：先量出这一组的宽度，再各自定位。
	const iSize = 14.0
	tw := float64(u.measure(c, rlabel, u.f.f9)) / u.k
	groupW := iSize + 5 + tw
	gx := x + w - padX - refreshW + (refreshW-groupW)/2
	u.icon(c, "refresh", gx, by+(bh-iSize)/2, iSize, rfg)
	u.txt(c, gx+iSize+5, by, tw+2, bh, rlabel, u.f.f9, rfg)
	if !u.m.vpnPoolBusy {
		u.addSpot("vpnrefresh", refreshR, true)
	}
}

// vpnProbeCancelFn 保存当前在飞的测速取消函数。它只在 GUI 线程被读写
// （runVPNProbe 入口、经 u.sync 回投的完成回调、重复点击入口），无需加锁。
// 窗口退出时 u.cancel() 取消 u.ctx，由此派生的 ctx 会随之结束。
var vpnProbeCancelFn context.CancelFunc

// vpnProbeCandidates 决定这一轮测速测哪些节点：
//   - 指定节点 → 只测那一个；
//   - 选了国家（或弹窗里展开了某国）→ 该国全部节点；
//   - 都没选 → 整个池子的全部节点，不再截断。
//
// 数据源是 picker 现有的 u.m.vpnNodes（model 里并无名为 vpnPool 的字段）。
func (u *natUI) vpnProbeCandidates() ([]vpnGateNode, string) {
	// 1) A pinned node wins: test exactly that one.
	if id := u.m.set.OpenVPNNode; id != "" {
		for i := range u.m.vpnNodes {
			if u.m.vpnNodes[i].id() == id {
				return []vpnGateNode{u.m.vpnNodes[i]}, tr("指定节点")
			}
		}
	}
	// 2) A chosen country (or the country row currently expanded in the
	//    picker) restricts the test to that country only.
	cc := u.m.set.OpenVPNRegion
	if cc == "" {
		cc = u.m.vpnExpanded
	}
	var nodes []vpnGateNode
	if cc != "" {
		nodes = u.vpnNodesIn(cc) // 已按延迟/测速排序
	}
	if len(nodes) == 0 {
		nodes = append([]vpnGateNode(nil), u.m.vpnNodes...)
		sortVPNGateNodesByLatency(nodes)
	}
	// 3) Nothing selected = every node in the pool. Truncating here is what made
	//    「全部」 look broken: only the first N were probed, every other row kept
	//    未检测, and the user read that as "整批测试失败".
	if cc != "" {
		return nodes, trf("指定国家 %s · 共 %d 个", strings.ToUpper(cc), len(nodes))
	}
	return nodes, trf("全部节点 · 共 %d 个", len(nodes))
}

// probeCarrier is the WARP base an OpenVPN probe dials through: the same
// outbound a real session uses, resolved once per run.
type probeCarrier struct {
	opts options
	ce   cachedEndpoint
	run  protoRun
}

// prepareProbeCarrier resolves a WARP endpoint + account for the probe. It runs
// off the GUI thread (account registration / a scan can take seconds).
func (u *natUI) prepareProbeCarrier() (*probeCarrier, error) {
	proto := u.m.proto
	if protoChained(proto) {
		if u.m.outerProto != "" && !protoChained(u.m.outerProto) {
			proto = u.m.outerProto
		} else {
			proto = protoAWG
		}
	}
	switch proto {
	case protoWG, protoAWG, protoMASQUE, protoMASQUEH2:
	default:
		proto = protoAWG
	}
	o := defaultConnectOptions(proto, false, false)
	u.m.set.apply(&o)
	if err := ensureAccount(u.ctx, o); err != nil {
		return nil, err
	}
	var results []cachedEndpoint
	if cs, ok := cachedScanFor(proto, scanFamilyV6()); ok {
		results = cs.Results
	}
	if len(results) == 0 {
		u.sync(func() {
			u.addLog(tr("缓存里没有可用 WARP 端点，正在自动扫描以选出最快前置…"), false)
		})
		fresh, _, serr := runCachedScan(u.ctx, o)
		if serr == nil && len(fresh) > 0 {
			results = fresh
		}
	}
	if u.m.pin != "" {
		if ce, ok := pickForced(results, u.m.pin); ok {
			return &probeCarrier{opts: o, ce: ce, run: mustParseProto(proto)}, nil
		}
	}
	if fastest, ok := pickFastestWorking(results); ok {
		return &probeCarrier{opts: o, ce: fastest, run: mustParseProto(proto)}, nil
	}
	best, ok := pickBest(results)
	if !ok {
		return nil, fmt.Errorf("未找到可用的 WARP 端点")
	}
	return &probeCarrier{opts: o, ce: best, run: mustParseProto(proto)}, nil
}

// probeRenderConfig 是测速 Render 回调的占位实现：生成一个含 openvpn 出站与
// MATCH 规则的最小 mihomo YAML。端口取 DefaultProbeConfig 的独立端口，
// rewriteProbePorts 会在每个节点/并发槽上再覆盖成真正隔离的端口。
//
// 注意：这里只搭出配置骨架，openvpn 出站真正需要的证书、加密参数来自
// vpnGateNode.Profile，尚未接入——握手不会成功。需主代理后续接真实渲染：
// 用 nodeID 找回节点并展开 mihomo 的 openvpn 字段，替换本方法即可。
// probeRenderConfig renders a REAL OpenVPN outbound for one relay. The probe
// must prove an actual OpenVPN handshake and carry real download bytes, so a
// stub proxy with only an IP and port is not enough: the certificate/cipher
// material comes from the cached VPN Gate profile, exactly as a connect does.
// The probe runner overwrites mixed-port / external-controller with isolated
// ports, so the values written here only have to be syntactically valid.
// No GEOIP/GEOSITE rules: the isolated WorkDir has no geodata.
func (u *natUI) probeRenderConfig(nodeID string) ([]byte, error) {
	cfg := DefaultProbeConfig()
	var node *vpnGateNode
	for i := range u.m.vpnNodes {
		if u.m.vpnNodes[i].id() == nodeID {
			node = &u.m.vpnNodes[i]
			break
		}
	}
	if node == nil {
		return nil, fmt.Errorf("测速找不到节点 %s，请先刷新节点列表", nodeID)
	}
	// Subscription mode: the relay has to be dialled through the front node,
	// exactly like the real session does. Probing it directly measured a route
	// the session never takes — and on a network where vpngate.net is blocked,
	// every row failed while the session itself was fine.
	if u.m.set.ConnMode == "subscription" {
		o := options{}
		u.m.set.apply(&o)
		prof, perr := parseOVPNProfile(node.Profile)
		if perr != nil {
			return nil, fmt.Errorf("节点 %s 的 OpenVPN 配置无效: %w", nodeID, perr)
		}
		return probeSubscriptionExitConfig(o, prof, cfg.MixedPort, cfg.APIPort)
	}
	// WARP mode: probe through the same WARP base the session uses. A direct
	// dial says nothing about a relay that is only reachable through the tunnel.
	if c := u.probeCarrier; c != nil {
		prof, perr := parseOVPNProfile(node.Profile)
		if perr != nil {
			return nil, fmt.Errorf("节点 %s 的 OpenVPN 配置无效: %w", nodeID, perr)
		}
		return probeCarrierExitConfig(c.opts, c.ce, c.run, prof, cfg.MixedPort, cfg.APIPort)
	}
	profile, err := parseOVPNProfile(node.Profile)
	if err != nil {
		return nil, fmt.Errorf("节点 %s 的 OpenVPN 配置无效: %w", nodeID, err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "mixed-port: %d\n", cfg.MixedPort)
	fmt.Fprintf(&b, "external-controller: 127.0.0.1:%d\n", cfg.APIPort)
	b.WriteString("mode: rule\nlog-level: info\nproxies:\n")
	writeYAML(&b, mihomoOpenVPNProxy(profile, 0), "  ", "- ")
	fmt.Fprintf(&b, "rules:\n  - MATCH,%s\n", mihomoOpenVPNName)
	return []byte(b.String()), nil
}

// runVPNProbe 对当前地区 Top 8 节点做真实 OpenVPN 测速。异步范式与
// refreshVPNGatePool 一致：置 busy → goroutine → u.sync 回投 → invalidate。
// ctx 由 u.ctx 派生，窗口退出自动取消；busy 时再次触发则取消上一次测速。
func (u *natUI) runVPNProbe() {
	if u.m.vpnProbeBusy {
		// 重复点击（或重绘前命中的旧热区）：取消上一次，不启动新的测速。
		if vpnProbeCancelFn != nil {
			vpnProbeCancelFn()
		}
		u.addLog(tr("延迟测试已取消"), false)
		u.invalidate()
		return
	}
	nodes, scope := u.vpnProbeCandidates()
	if len(nodes) == 0 {
		u.addLog(tr("暂无可测速节点，请先点「刷新」获取节点"), true)
		return
	}
	u.m.vpnProbeBusy = true
	u.m.vpnProbeDone = 0
	u.m.vpnProbeOK = 0
	u.m.vpnProbeFail = 0
	u.m.vpnProbeTotal = len(nodes)
	u.m.vpnProbeCurrent = tr("准备中")
	u.m.vpnProbeNote = scope
	u.addLog(trf("开始延迟测试：%s，共 %d 个节点（单核并发检测）", scope, len(nodes)), false)
	u.invalidate()

	ctx, cancel := context.WithCancel(u.ctx)
	vpnProbeCancelFn = cancel

	cfg := DefaultProbeConfig()
	cfg.Render = u.probeRenderConfig
	cfg.Log = func(s string) {
		u.sync(func() { u.addLog(s, false) })
	}
	cfg.Progress = func(done, total int, current string) {
		u.sync(func() {
			u.m.vpnProbeDone = done
			u.m.vpnProbeTotal = total
			u.m.vpnProbeCurrent = current
			u.invalidate()
		})
	}
	pnodes := make([]ProbeNode, 0, len(nodes))
	for _, n := range nodes {
		pnodes = append(pnodes, ProbeNode{
			ID:      n.id(),
			Region:  strings.ToUpper(n.CountryShort),
			Server:  n.IP,
			Port:    n.Port,
			Proto:   n.Proto,
			Profile: n.Profile,
		})
	}
	setCopy := u.m.set
	subMode := setCopy.ConnMode == "subscription"
	go func() {
		var frontYAML string
		var frontName string
		var frontErr error
		if subMode {
			fronts, snapSet, serr := u.ensureSubscriptionFrontReady(setCopy)
			if serr != nil || len(fronts) == 0 {
				if serr == nil {
					serr = fmt.Errorf("订阅模式没有可用前置节点")
				}
				frontErr = serr
			} else {
				frontName = fronts[0]
				var pb strings.Builder
				writeProxySpecs(&pb, snapSet.CustomProxies)
				frontYAML = pb.String()
				modeDesc := tr("自动最快")
				if !snapSet.SubAutoSelect {
					modeDesc = tr("固定前置")
				}
				u.sync(func() {
					u.addLog(trf("OpenVPN 延迟测试前置（%s）：%s", modeDesc, frontName), false)
				})
			}
		} else if c, cerr := u.prepareProbeCarrier(); cerr == nil {
			u.probeCarrier = c
			ro := c.opts
			ro.confType = confTypeMihomo
			ep := c.ce.Endpoint
			if _, _, serr := net.SplitHostPort(ep); serr != nil {
				ep = net.JoinHostPort(ep, strconv.Itoa(primaryWarpPorts[0]))
			}
			const warpFront = "WARP"
			base, berr := mihomoProxy(ro, warpFront, ep, c.run, ro.mtu, nil)
			if berr != nil {
				frontErr = berr
			} else {
				var wb strings.Builder
				writeYAML(&wb, base, "  ", "- ")
				frontYAML = wb.String()
				frontName = warpFront
				u.sync(func() {
					u.addLog(trf("OpenVPN 延迟测试前置（WARP 最快节点）：%s", c.ce.Endpoint), false)
				})
			}
		} else {
			frontErr = cerr
		}

		if frontErr != nil {
			u.probeCarrier = nil
			u.sync(func() {
				cancel()
				vpnProbeCancelFn = nil
				u.m.vpnProbeBusy = false
				u.m.vpnProbeCurrent = ""
				u.addLog(tr("OpenVPN 延迟测试启动失败：")+frontErr.Error(), true)
				u.invalidate()
			})
			return
		}
		cfg.SkipReachCheck = true
		cfg.BuildBatchYAML = func(batch []ProbeNode, mixedPort, apiPort int) ([]byte, string, map[string]int, error) {
			raw, nameMap, err := buildOpenVPNBatchYAML(frontYAML, frontName, batch, mixedPort, apiPort)
			return raw, frontName, nameMap, err
		}

		outcomes := RunOpenVPNProbe(ctx, cfg, pnodes)
		u.probeCarrier = nil
		var toSave []vpnGateNode
		u.sync(func() {
			cancel()
			vpnProbeCancelFn = nil
			u.m.vpnProbeBusy = false
			u.m.vpnProbeDone = len(outcomes)
			u.m.vpnProbeCurrent = ""
			okN, failN := 0, 0
			for _, o := range outcomes {
				class := ""
				for i := range u.m.vpnNodes {
					if u.m.vpnNodes[i].id() != o.NodeID {
						continue
					}
					class = u.m.vpnNodes[i].classTag()
					if u.m.probeResults == nil {
						u.m.probeResults = map[string]probeResult{}
					}
					if o.Err == nil && (o.Bps > 0 || (o.HandshakeMS > 0 && !o.HandshakeOnly)) {
						okN++
						if o.Bps > 0 {
							rememberVPNGateSpeed(o.NodeID, o.Bps)
						}
						u.m.probeResults[o.NodeID] = probeResult{State: "ok", MS: o.HandshakeMS, Bps: o.Bps}
						u.m.vpnNodes[i].ProbeState = "ok"
						u.m.vpnNodes[i].ProbeMS = o.HandshakeMS
						u.m.vpnNodes[i].LatencyMS = o.HandshakeMS
						u.m.vpnNodes[i].MeasuredBps = o.Bps
						u.m.vpnNodes[i].ProbeErr = ""
					} else if o.HandshakeOnly {
						okN++
						u.m.probeResults[o.NodeID] = probeResult{State: "partial", MS: o.HandshakeMS}
						u.m.vpnNodes[i].ProbeState = "partial"
						u.m.vpnNodes[i].ProbeMS = o.HandshakeMS
						u.m.vpnNodes[i].LatencyMS = o.HandshakeMS
						u.m.vpnNodes[i].MeasuredBps = 0
						u.m.vpnNodes[i].ProbeErr = ""
					} else if o.BudgetSkipped() {
						okN++
						u.m.probeResults[o.NodeID] = probeResult{State: "partial", MS: o.HandshakeMS}
						u.m.vpnNodes[i].ProbeState = "partial"
						u.m.vpnNodes[i].ProbeMS = o.HandshakeMS
						u.m.vpnNodes[i].LatencyMS = o.HandshakeMS
						u.m.vpnNodes[i].MeasuredBps = 0
						u.m.vpnNodes[i].ProbeErr = ""
					} else if errors.Is(o.Err, context.Canceled) {
						u.m.probeResults[o.NodeID] = probeResult{State: "skip"}
						u.m.vpnNodes[i].ProbeState = ""
						u.m.vpnNodes[i].ProbeErr = ""
					} else {
						failN++
						u.m.probeResults[o.NodeID] = probeResult{State: "fail", Err: probeFailReason(o)}
						u.m.vpnNodes[i].ProbeState = "fail"
						u.m.vpnNodes[i].ProbeMS = 0
						u.m.vpnNodes[i].MeasuredBps = 0
						u.m.vpnNodes[i].ProbeErr = probeFailReason(o)
					}
					break
				}
				prefix := o.NodeID
				if class != "" {
					prefix += "[" + class + "]"
				}
				u.addLog(prefix+" "+o.Summary(), o.Err != nil)
			}
			u.m.vpnCountries = vpnGateCountries(u.m.vpnNodes)
			u.m.vpnProbeOK = okN
			u.m.vpnProbeFail = failN
			u.m.vpnMeasured = true
			if ctx.Err() == nil {
				u.addLog(trf("延迟测试完成：成功 %d / 失败 %d（共 %d 个节点）", okN, failN, len(outcomes)), false)
				toSave = append([]vpnGateNode(nil), u.m.vpnNodes...)
			}
			u.invalidate()
		})
		if len(toSave) > 0 {
			saveVPNGateCache(toSave)
		}
	}()
}

func (u *natUI) vpnCountryPopupRow(c *walk.Canvas, x, y, w, h float64, co vpnGateCountry, cur, expanded bool) {
	id := "vpncountry:" + co.CC
	r := u.r(x+6, y, w-12, h)
	switch {
	case cur:
		u.fillRound(c, th.accentSoft, r, ctrlRadius)
	case u.m.hover == id:
		u.fillRound(c, th.cardHover, r, ctrlRadius)
	}
	u.flagChip(c, x+16, y+(h-18)/2, 26, 18, co.CC)
	if expanded {
		u.icon(c, "chevron", x+48, y+h/2-6, 12, th.accent)
	} else {
		u.icon(c, "chevron", x+48, y+h/2-6, 12, th.faint)
	}
	col := th.text
	if cur {
		col = th.accent
	}
	// A tick after the name is the whole "this country is the test scope"
	// signal: the row stays expanded, the list stays open, and the next
	// 延迟测试 runs against exactly these relays.
	if cur {
		nameW := float64(u.measure(c, vpnCountryName(co), u.f.f10)) / u.k
		u.textL(c, "✓", u.f.f10, th.accent, u.r(x+68+nameW+6, y, 20, h))
	}
	// 加宽后的列：名称（自适应）· 节点数/有响应 · 最低延迟（右对齐等宽数字）。
	const (
		latW = 74.0
		subW = 132.0
	)
	latX := x + w - 16 - latW
	subX := latX - 10 - subW
	u.txt(c, x+68, y+(h-20)/2, subX-8-(x+68), 20, vpnCountryName(co), u.f.f10, col)
	u.textR(c, vpnCountrySub(co), u.f.f8, th.faint, u.r(subX, y+(h-18)/2, subW, 18))
	if co.Responded > 0 && co.MinLatency > 0 {
		u.textR(c, trf("%d ms", co.MinLatency), u.f.f8, th.dim, u.r(latX, y+(h-18)/2, latW, 18))
	} else {
		u.textR(c, tr("未测"), u.f.f8, th.faint, u.r(latX, y+(h-18)/2, latW, 18))
	}
	u.addSpot(id, r, true)
}

// vpnClassColor is the phone client's slot colour: residential green, the
// datacenter fleet gold. Dark mode lightens the two accents; the light values
// are the phone's own #1B7F3B / #8A6D3B.
func (u *natUI) vpnClassColor(class string) walk.Color {
	dark := darkNow(u.m.set)
	switch class {
	case "residential":
		if dark {
			return rx(110, 205, 150)
		}
		return rx(27, 127, 59)
	case "datacenter":
		if dark {
			return rx(205, 170, 105)
		}
		return rx(138, 109, 59)
	}
	return th.text
}

// vpnRowCols is the node row's column geometry, in canvas coordinates. It is a
// separate value (and a separate function) so the layout can be asserted
// without a canvas: the previous fixed offsets overlapped silently, and nothing
// in the test suite could have noticed.
type vpnRowCols struct {
	nameX, nameW        float64
	protoX, protoW      float64
	latX, latW          float64
	speedX, speedW      float64
	checkX, checkW      float64
	rightmostNameEdge   float64
	leftmostLatencyEdge float64
}

// vpnNodeRowColumns lays out one relay row left to right: dot, name, transport
// chip, latency, speed, then the current-pick check.
//
// The right-hand three are anchored to the row's right edge and the name takes
// whatever is left, so the numbers keep their decimal alignment no matter how
// long a slot name is. Every gap is the same `gap`, which is what the old
// layout lacked: it ended the name at w-34-124 and began the label at w-150,
// i.e. the label started 16px BEFORE the name ended.
func vpnNodeRowColumns(x, w float64) vpnRowCols {
	const (
		colCheck = 22.0
		colSpeed = 78.0
		colLat   = 66.0
		colProto = 36.0
		gap      = 8.0
		startX   = 34.0
		margin   = 10.0
	)
	var g vpnRowCols
	g.checkW = colCheck
	g.checkX = x + w - margin - colCheck
	g.speedW = colSpeed
	g.speedX = g.checkX - gap - colSpeed
	g.latW = colLat
	g.latX = g.speedX - gap - colLat
	g.protoW = colProto
	g.protoX = g.latX - gap - colProto
	g.nameX = x + startX
	g.nameW = g.protoX - gap - g.nameX
	if g.nameW < 40 {
		g.nameW = 40
	}
	g.rightmostNameEdge = g.nameX + g.nameW
	g.leftmostLatencyEdge = g.latX
	return g
}

// vpnNodePopupRow paints one relay row as five fixed slots — dot, name,
// transport chip, latency, throughput — with the right-hand three right-anchored
// to the row's right edge.
func (u *natUI) vpnNodePopupRow(c *walk.Canvas, x, y, w, h float64, n vpnGateNode, cur bool) {
	id := "pickvpnnode:" + n.id()
	r := u.r(x+6, y, w-12, h)
	switch {
	case cur:
		u.fillRound(c, th.accentSoft, r, ctrlRadius)
	case u.m.hover == id:
		u.fillRound(c, th.cardHover, r, ctrlRadius)
	}
	u.circleFill(c, th.faint, x+20, y+h/2, 3)

	g := vpnNodeRowColumns(x, w)
	// Slot name, coloured by class; the class word is inside the name.
	u.txt(c, g.nameX, y+(h-20)/2, g.nameW, 20, u.vpnNodeSlot(n), u.f.f10, u.vpnClassColor(n.classKey()))

	// Transport chip. Colour, not just text: a udp relay is the one that dies
	// behind a throttling middlebox, so it is worth noticing at a glance.
	chipBg := th.accentSoft
	if n.transport() == "udp" {
		chipBg = th.line
	}
	chipR := u.r(g.protoX, y+(h-18)/2, g.protoW, 18)
	u.fillRound(c, chipBg, chipR, 4)
	u.textC(c, strings.ToUpper(n.transport()), u.f.f8, th.dim, chipR)

	latCol := th.faint
	switch n.ProbeState {
	case "ok":
		latCol = th.ok
	case "partial":
		// Usable, just not speed-ranked: the neutral colour, never the red
		// that means "this relay did not answer".
		latCol = th.dim
	case "fail":
		latCol = rx(214, 69, 69)
	}
	u.textR(c, vpnNodeLatencyText(n), u.f.f8, latCol, u.r(g.latX, y+(h-18)/2, g.latW, 18))
	if spd := vpnNodeSpeedText(n); spd != "" {
		u.textR(c, spd, u.f.f8, th.dim, u.r(g.speedX, y+(h-18)/2, g.speedW, 18))
	}
	if cur {
		u.textC(c, "✓", u.f.f10, th.accent, u.r(g.checkX, y, g.checkW, h))
	}
	u.addSpot(id, r, true)
}

// vpnRegionPopupRowScoped is the per-country 自动选择 row: identical paint,
// different hit id. Clicking it selects that country for the next 延迟测试 and
// keeps the popup open, exactly like clicking the country name.
func (u *natUI) vpnRegionPopupRowScoped(c *walk.Canvas, x, y, w, h float64, cc, name, sub string, cur bool) {
	u.vpnRegionPopupRowId(c, x, y, w, h, "pickvpnscope:"+cc, cc, name, sub, cur)
}

func (u *natUI) vpnRegionPopupRow(c *walk.Canvas, x, y, w, h float64, cc, name, sub string, cur bool) {
	// cc == "" is the global 自动选择: picking it means "no country, no node",
	// and it is one of the two actions that legitimately close the popup.
	u.vpnRegionPopupRowId(c, x, y, w, h, "pickvpnregion:"+cc, cc, name, sub, cur)
}

func (u *natUI) vpnRegionPopupRowId(c *walk.Canvas, x, y, w, h float64, id, cc, name, sub string, cur bool) {
	r := u.r(x+6, y, w-12, h)
	switch {
	case cur:
		u.fillRound(c, th.accentSoft, r, ctrlRadius)
	case u.m.hover == id:
		u.fillRound(c, th.cardHover, r, ctrlRadius)
	}
	if cc == "" {
		u.icon(c, "globe", x+16, y+h/2-8, 16, th.dim)
	} else {
		u.icon(c, "globe", x+30, y+h/2-7, 14, th.dim)
	}
	col := th.text
	if cur {
		col = th.accent
	}
	if sub == "" {
		// Phone parity: the top auto row is one full-width label with only a
		// tick on the right, so it never gets truncated by a side note.
		u.txt(c, x+54, y+(h-20)/2, w-54-54, 20, name, u.f.f10, col)
		if cur {
			u.textC(c, "✓", u.f.f10, th.accent, u.r(x+w-46, y, 28, h))
		}
	} else {
		u.txt(c, x+54, y+(h-20)/2, w-54-140, 20, name, u.f.f10, col)
		u.textR(c, sub, u.f.f8, th.faint, u.r(x+w-134, y+(h-18)/2, 118, 18))
	}
	u.addSpot(id, r, true)
}

// vpnRegionNames covers the countries VPN Gate actually serves, in the same
// Chinese the rest of the UI uses. The pool's own CountryLong is the fallback:
// a country outside this table still gets a usable row instead of a bare code.
var vpnRegionNames = map[string]string{
	"JP": "日本", "KR": "韩国", "US": "美国", "GB": "英国", "DE": "德国",
	"FR": "法国", "CA": "加拿大", "NL": "荷兰", "RU": "俄罗斯", "SG": "新加坡",
	"HK": "中国香港", "TW": "中国台湾", "TH": "泰国", "VN": "越南", "IN": "印度",
	"AU": "澳大利亚", "BR": "巴西", "TR": "土耳其", "PL": "波兰", "SE": "瑞典",
	"CH": "瑞士", "IT": "意大利", "ES": "西班牙", "MY": "马来西亚", "ID": "印度尼西亚",
	"PH": "菲律宾", "UA": "乌克兰", "RO": "罗马尼亚", "CZ": "捷克", "AT": "奥地利",
	"BE": "比利时", "DK": "丹麦", "NO": "挪威", "FI": "芬兰", "IE": "爱尔兰",
	"PT": "葡萄牙", "MX": "墨西哥", "AR": "阿根廷", "CL": "智利", "ZA": "南非",
	"EG": "埃及", "AE": "阿联酋", "IL": "以色列", "SA": "沙特阿拉伯", "KZ": "哈萨克斯坦",
	"GE": "格鲁吉亚", "MD": "摩尔多瓦", "BG": "保加利亚", "HU": "匈牙利", "GR": "希腊",
	"RS": "塞尔维亚", "HR": "克罗地亚", "SK": "斯洛伐克", "SI": "斯洛文尼亚", "LT": "立陶宛",
	"LV": "拉脱维亚", "EE": "爱沙尼亚", "IS": "冰岛", "NZ": "新西兰", "CO": "哥伦比亚",
	"PE": "秘鲁", "IR": "伊朗", "IQ": "伊拉克", "JO": "约旦", "LB": "黎巴嫩",
	"CY": "塞浦路斯", "MT": "马耳他", "LU": "卢森堡", "MO": "中国澳门", "KH": "柬埔寨",
	"MM": "缅甸", "NP": "尼泊尔", "BD": "孟加拉国", "PK": "巴基斯坦", "LK": "斯里兰卡",
	"MN": "蒙古",
}

// vpnRegionName is the dropdown label for a VPN Gate country: the Chinese name
// when known, otherwise the pool's English country name, otherwise the code.
func vpnRegionName(cc string) string {
	cc = strings.ToUpper(cc)
	if zh, ok := vpnRegionNames[cc]; ok {
		return tr(zh)
	}
	return cc
}

// vpnCountryName names one pool entry, using its CountryLong when the Chinese
// table does not know the code.
func vpnCountryName(c vpnGateCountry) string {
	if zh, ok := vpnRegionNames[c.CC]; ok {
		return tr(zh)
	}
	if c.Name != "" {
		return c.Name
	}
	return c.CC
}

// vpnCountryLabel is vpnCountryName for a code whose pool entry may not be
// loaded right now (the dropdown redraws before the first pool refresh).
func (u *natUI) vpnCountryLabel(cc string) string {
	for _, c := range u.m.vpnCountries {
		if c.CC == cc {
			return vpnCountryName(c)
		}
	}
	return vpnRegionName(cc)
}

// regionOption is one Psiphon egress country. The Chinese name is the i18n
// key; the English name doubles as the popup's second line.
type regionOption struct{ cc, zh, en string }

// psiphonRegionsFallback is the built-in egress table shown before the first
// successful Psiphon run. Afterwards the dropdown uses the live list Psiphon
// itself reports (see currentPsiphonRegions).
var psiphonRegionsFallback = []regionOption{
	{"US", "美国", "United States"},
	{"GB", "英国", "United Kingdom"},
	{"DE", "德国", "Germany"},
	{"FR", "法国", "France"},
	{"NL", "荷兰", "Netherlands"},
	{"CA", "加拿大", "Canada"},
	{"JP", "日本", "Japan"},
	{"KR", "韩国", "South Korea"},
	{"SG", "新加坡", "Singapore"},
	{"HK", "中国香港", "Hong Kong"},
	{"IN", "印度", "India"},
	{"AU", "澳大利亚", "Australia"},
}

// regionEnglishNames is the popup's second line for every country the shared
// Chinese table knows; codes outside it fall back to the code itself.
var regionEnglishNames = map[string]string{
	"JP": "Japan", "KR": "South Korea", "US": "United States", "GB": "United Kingdom", "DE": "Germany",
	"FR": "France", "CA": "Canada", "NL": "Netherlands", "RU": "Russia", "SG": "Singapore",
	"HK": "Hong Kong", "TW": "Taiwan, China", "TH": "Thailand", "VN": "Vietnam", "IN": "India",
	"AU": "Australia", "BR": "Brazil", "TR": "Turkey", "PL": "Poland", "SE": "Sweden",
	"CH": "Switzerland", "IT": "Italy", "ES": "Spain", "MY": "Malaysia", "ID": "Indonesia",
	"PH": "Philippines", "UA": "Ukraine", "RO": "Romania", "CZ": "Czechia", "AT": "Austria",
	"BE": "Belgium", "DK": "Denmark", "NO": "Norway", "FI": "Finland", "IE": "Ireland",
	"PT": "Portugal", "MX": "Mexico", "AR": "Argentina", "CL": "Chile", "ZA": "South Africa",
	"EG": "Egypt", "AE": "United Arab Emirates", "IL": "Israel", "SA": "Saudi Arabia", "KZ": "Kazakhstan",
	"GE": "Georgia", "MD": "Moldova", "BG": "Bulgaria", "HU": "Hungary", "GR": "Greece",
	"RS": "Serbia", "HR": "Croatia", "SK": "Slovakia", "SI": "Slovenia", "LT": "Lithuania",
	"LV": "Latvia", "EE": "Estonia", "IS": "Iceland", "NZ": "New Zealand", "CO": "Colombia",
	"PE": "Peru", "IR": "Iran", "IQ": "Iraq", "JO": "Jordan", "LB": "Lebanon",
	"CY": "Cyprus", "MT": "Malta", "LU": "Luxembourg", "MO": "Macao, China", "KH": "Cambodia",
	"MM": "Myanmar", "NP": "Nepal", "BD": "Bangladesh", "PK": "Pakistan", "LK": "Sri Lanka",
	"MN": "Mongolia",
}

// psiphonRegionOption names one live region code: Chinese from the shared
// country table, English from the English table, otherwise the code itself.
func psiphonRegionOption(cc string) regionOption {
	zh, en := cc, cc
	if name, ok := vpnRegionNames[cc]; ok {
		zh = name
	}
	if name, ok := regionEnglishNames[cc]; ok {
		en = name
	}
	return regionOption{cc: cc, zh: zh, en: en}
}

// currentPsiphonRegions is the dropdown's live list: the latest egress set
// Psiphon reported (cached in psiphon-regions.json, refreshed on every run),
// falling back to the built-in table before the first successful run. Memoized
// by file mtime so repaints do not re-read the file; all callers run on the UI
// thread, so no lock is needed.
var (
	regionCacheMTime time.Time
	regionCacheList  []regionOption
	regionCacheInit  bool
)

func currentPsiphonRegions() []regionOption {
	var mt time.Time
	if p := psiphonRegionsPath(); p != "" {
		if fi, err := os.Stat(p); err == nil {
			mt = fi.ModTime()
		}
	}
	if regionCacheInit && mt.Equal(regionCacheMTime) {
		return regionCacheList
	}
	regionCacheInit = true
	regionCacheMTime = mt
	codes := loadPsiphonRegions()
	if len(codes) == 0 {
		regionCacheList = psiphonRegionsFallback
		return regionCacheList
	}
	list := make([]regionOption, 0, len(codes))
	for _, cc := range codes {
		list = append(list, psiphonRegionOption(cc))
	}
	regionCacheList = list
	return list
}

// displayRegions covers codes shown on the home geo tile that are not
// selectable Psiphon egress options (the exit table must not offer the local
// country, but the tile still has to name it).
var displayRegions = map[string]regionOption{
	"CN": {"CN", "中国", "China"},
}

func regionOptionByCC(cc string) (regionOption, bool) {
	for _, r := range currentPsiphonRegions() {
		if r.cc == cc {
			return r, true
		}
	}
	if r, ok := displayRegions[cc]; ok {
		return r, true
	}
	// A saved region Psiphon no longer offers still deserves a real name.
	if _, ok := vpnRegionNames[cc]; ok {
		return psiphonRegionOption(cc), true
	}
	return regionOption{}, false
}

// regionName is the main display name: automatic, the translated country
// name, or the raw code when it is not in the table.
func regionName(cc string) string {
	if cc == "" {
		return tr("自动选择")
	}
	if r, ok := regionOptionByCC(cc); ok {
		return tr(r.zh)
	}
	return cc
}

// regionLabel is the info card's country line: the Chinese name plus the ISO
// code, so the row identifies the country in either language ("中国 · CN").
func regionLabel(cc string) string {
	if cc == "" {
		return tr("自动选择")
	}
	return regionName(cc) + " · " + strings.ToUpper(cc)
}

// regionSubName is the popup's second line: the English name, always in
// English — it is a proper noun.
func regionSubName(cc string) string {
	if cc == "" {
		return "Automatic"
	}
	if r, ok := regionOptionByCC(cc); ok {
		return r.en
	}
	return ""
}

// protoDisplayName is the human protocol name used by the dropdown: the names
// the user asked for — WireGuard / AWG / GOOL / MASQUE H2 / MASQUE H3.
func protoDisplayName(p string) string {
	switch p {
	case protoWG:
		return "WireGuard"
	case protoAWG:
		return "AWG"
	case protoMASQUE:
		return "MASQUE H3"
	case protoMASQUEH2:
		return "MASQUE H2"
	case protoWWarp:
		return "GOOL"
	case protoMASQUEMASQUE:
		return "MASQUE in MASQUE"
	default:
		return strings.ToUpper(p)
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// textW estimates a string's rendered width in design units for a given font
// size in points. MeasureTextPixels answers in device pixels and a canvas is
// not always at hand at layout time, so the estimate is character-class based,
// same as chipWidth.
func (u *natUI) textW(s string, pt float64) float64 {
	w := 0.0
	for _, r := range s {
		switch {
		case r > 0x2E80: // CJK and fullwidth forms
			w += pt * 1.0
		case r >= 'A' && r <= 'Z':
			w += pt * 0.62
		case r >= '0' && r <= '9':
			w += pt * 0.58
		default:
			w += pt * 0.52
		}
	}
	return w
}

// sessionUptime is how long the recorded session has been up, from the state
// file's start stamp.
func sessionUptime(st clientState) time.Duration {
	if !st.Connected || st.StartedAt == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, st.StartedAt)
	if err != nil {
		return 0
	}
	return time.Since(t)
}

func clockText(d time.Duration) string {
	if d <= 0 {
		return "00:00:00"
	}
	s := int64(d.Seconds())
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, (s/60)%60, s%60)
}

func lastOf(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	return v[len(v)-1]
}


// probeFailReason turns a probe outcome into the three words a row can show.
// The stage is the most useful part: it tells the user whether the relay was
// dead on arrival (端口不可达), never linked (握手超时) or linked but could not
// carry bytes (下载中断) — the difference between "this node is dead" and
// "this node is slow", which a bare 失败 cannot express.
func probeFailReason(o ProbeOutcome) string {
	msg := ""
	if o.Err != nil {
		msg = o.Err.Error()
	}
	switch o.Stage {
	case "start":
		if strings.Contains(msg, "不可达") {
			return tr("端口不可达")
		}
		return tr("启动失败")
	case "handshake":
		if strings.Contains(msg, "deadline") || strings.Contains(msg, "超时") {
			return tr("握手超时")
		}
		return tr("握手失败")
	case "download":
		if strings.Contains(msg, "deadline") || strings.Contains(msg, "超时") {
			return tr("下载超时")
		}
		return tr("下载中断")
	}
	return tr("失败")
}

// beginMapDrag grabs the map surface. The pan at grab time is remembered, so
// dragging is absolute: the map follows the pointer exactly instead of
// accumulating rounding errors per move event.
func (u *natUI) beginMapDrag(x, y int) {
	if u.m.mapList || u.m.mapWorld {
		// 列表 mode has no map, and the world view is a fixed frame.
		return
	}
	u.m.mapDrag = true
	u.m.mapDragX, u.m.mapDragY = x, y
	u.m.mapDragLon, u.m.mapDragLat = u.m.panLon, u.m.panLat
}

// dragMapTo converts a pointer delta in device pixels into degrees and moves the
// pan. The sign is inverted on purpose: dragging right should push the world
// right, i.e. show what is to the WEST, which is how every map behaves.
func (u *natUI) dragMapTo(x, y int) {
	g := u.homeLayout()
	bodyH := g.mapH - g.mapHeadH
	if g.w <= 0 || bodyH <= 0 || u.k <= 0 {
		return
	}
	bodyY := g.mapY + g.mapHeadH
	_ = bodyY
	zoom := 1.8
	switch u.m.mapZoom {
	case 1:
		zoom = 2.6
	case 2:
		zoom = 3.6
	}
	lonSpan := 360.0 / zoom
	latSpan := 142.0 / zoom
	// Degrees per device pixel.
	dPerPxX := lonSpan / (g.w * u.k)
	dPerPxY := latSpan / (bodyH * u.k)
	dx := float64(x - u.m.mapDragX)
	dy := float64(y - u.m.mapDragY)
	u.m.panLon = u.m.mapDragLon - dx*dPerPxX
	u.m.panLat = u.m.mapDragLat + dy*dPerPxY
	// Clamp so the map cannot be dragged into empty space beyond the projection.
	u.clampMapPan(lonSpan, latSpan)
	u.invalidate()
}

// clampMapPan keeps the focus point (plus the user's pan) inside the
// projection, so a drag can never show a frame with no land in it.
func (u *natUI) clampMapPan(lonSpan, latSpan float64) {
	flon, flat := u.mapFocus()
	lon := flon + u.m.panLon
	lat := flat + u.m.panLat
	// Half a span of slack: the focus sits in the middle, so the window's edges
	// reach the projection's bounds at exactly this offset.
	maxLon := 180 - lonSpan/2
	maxLat := 84 - latSpan/2
	minLat := -58 + latSpan/2
	if lon > maxLon {
		u.m.panLon = maxLon - flon
	}
	if lon < -maxLon {
		u.m.panLon = -maxLon - flon
	}
	if lat > maxLat {
		u.m.panLat = maxLat - flat
	}
	if lat < minLat {
		u.m.panLat = minLat - flat
	}
}

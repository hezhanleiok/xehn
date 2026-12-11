//go:build windows

package main

import (
	"strings"

	"github.com/lxn/walk"
)

// shortURL is the address without the scheme: the whole string then fits a row's
// sub line, and "github.com/…" still reads as a link.
func shortURL(u string) string { return strings.TrimPrefix(u, "https://") }

// About, matching the approved mock: a centred hero card (logo, name, version +
// licence badges, one-line description, 检查更新), then two captioned groups of
// icon rows — 更新 and 更多.
//
// The previous page was four dense "strip" cards with two-column field grids
// plus a separate link card: fourteen facts of equal weight, which is why it read
// as a spec sheet. This one answers three questions in order — what is this, is
// it up to date, where do I go next — and the diagnostic and remote-control
// facts moved to the log page's own actions, where a bug report is assembled.
//
// Everything here is real: the update rows drive the same upd:* actions as
// before, the link rows open the same GitHub addresses, and the kernel row reads
// the installed mihomo's own version.

// aboutRow is one icon row inside a group.
type aboutRow struct {
	id    string // spot id, "" for an inert row
	icon  string
	label string
	sub   string
	// right side: either an action button, a value chip, or the open-in-new
	// glyph. Exactly one of actLabel / value / ext is used.
	actLabel string
	value    string
	ext      bool
	primary  bool
	enabled  bool
}

// aboutGroup is a caption plus its rows.
type aboutGroup struct {
	caption string
	rows    []aboutRow
}

const (
	// The page is a fixed stack that must fit the body box without scrolling:
	// 210 hero + 125 (更新) + 263 (更多) = 598 of the 634 available, which leaves
	// room for the licence line under it.
	// The mock's own numbers, 1:1: rows are 60 tall, the caption sits 6 above
	// its card, groups are 10 apart, and the hero is 92+padding tall rather
	// than a fixed height — 306 is what its contents actually measure.
	aboutRowH   = 60.0
	aboutCapH   = 16.0
	aboutCapGap = 6.0
	aboutGap    = 10.0
	aboutHeroH  = 306.0
	aboutPadX   = 18.0
)

// aboutGroups is the page's single source of truth for its rows, so the layout
// and the painting can never disagree about how many there are.
func (u *natUI) aboutGroups() []aboutGroup {
	// 更新: the client's own version, and the mihomo core underneath it.
	updLabel := tr("检查更新")
	updID := "upd:check"
	if u.m.updAvail != "" {
		updLabel = trf("更新到 v%s", u.m.updAvail)
		updID = "upd:install"
	}
	updSub := tr("启动时检查新版本，发现后可直接安装")
	switch {
	case u.m.updBusy:
		updSub = tr("正在检查…")
	case u.m.updNote != "":
		updSub = u.m.updNote
	case u.m.updChecked:
		updSub = trf("当前 v%s · 已是最新", shortVersion())
	}
	coreSub := tr("未探测")
	if u.m.coreVersion != "" {
		coreSub = "mihomo " + u.m.coreVersion + " · " + coreSizeText(u.m.coreSize)
	}
	update := aboutGroup{
		caption: tr("更新"),
		rows: []aboutRow{
			{id: "", icon: "sync", label: tr("客户端更新"), sub: updSub,
				actLabel: updLabel, primary: true, enabled: !u.m.updBusy},
			{id: "upd:core", icon: "chip", label: tr("内核"), sub: coreSub,
				actLabel: tr("升级内核"), enabled: !u.m.coreBusy && !u.m.connected},
		},
	}
	// The upd:check / upd:install id rides on the first row's button, which the
	// painter reads from here rather than re-deriving.
	update.rows[0].id = updID

	// 更多: the four places a user actually goes, plus the licence text.
	more := aboutGroup{
		caption: tr("更多"),
		rows: []aboutRow{
			{id: "about:project", icon: "code", label: tr("项目"), sub: shortURL(repoURL), ext: true},
			{id: "about:issues", icon: "send", label: tr("问题反馈"), sub: shortURL(repoIssuesURL), ext: true},
			{id: "about:notices", icon: "link", label: tr("第三方声明"), sub: shortURL(repoNoticesURL), ext: true},
			{id: "about:license", icon: "info", label: tr("开源许可"), sub: shortURL(repoLicenseURL), ext: true},
			{id: "about:copydiag", icon: "copy", label: tr("复制诊断信息"), sub: tr("把版本、内核与连接状态复制到剪贴板"), enabled: true},
		},
	}
	return []aboutGroup{update, more}
}

// aboutContentH is the page's painted height, used to decide whether the last
// group still fits and (below it) whether the footer line has room.
func (u *natUI) aboutContentH() float64 {
	h := aboutHeroH
	for _, g := range u.aboutGroups() {
		h += aboutGap + aboutCapH + aboutCapGap + float64(len(g.rows))*aboutRowH
	}
	return h
}

// paintAbout is the About page body.
func (u *natUI) paintAbout(c *walk.Canvas, x, y, w float64) {
	u.paintAboutHero(c, x, y, w)
	cy := y + aboutHeroH
	for _, g := range u.aboutGroups() {
		cy += aboutGap
		cy = u.paintAboutGroup(c, x, cy, w, g)
	}

	// Footer: the sentence the startup notice opens with, kept on the page so it
	// is still there after the notice has been dismissed. Only drawn when the
	// stack above it left room — a clipped licence line is worse than none.
	fy := cy + aboutGap + 4
	if fy+20 <= y+u.bodyH() {
		u.txt(c, x+2, fy, w-4, 18,
			tr("本软件开源免费，仅供学习交流使用，禁止售卖！"), u.f.f9, th.faint)
	}
}

// paintAboutHero is the centred brand card: mark, name, badges, one-line
// description, and the update button.
func (u *natUI) paintAboutHero(c *walk.Canvas, x, y, w float64) {
	u.cardPlain(c, x, y, w, aboutHeroH)
	cx := x + w/2

	const logoW = 92.0
	logoH := logoW * logoAspect
	top := y + 20
	u.drawLogo(c, cx-logoW/2, top, logoW)

	ny := top + logoH + 10
	u.textC(c, productName, u.f.f18b, th.text, u.r(x, ny, w, 24))

	// Badges: the running version in the accent, the licence as an outline.
	by := ny + 26
	ver := shortVersion()
	vw := float64(u.measure(c, ver, u.f.f8))/u.k + 22
	lw := float64(u.measure(c, "GPL-3.0", u.f.f8))/u.k + 22
	const bgap = 8.0
	bx := cx - (vw+bgap+lw)/2
	vr := u.r(bx, by, vw, 20)
	u.fillRound(c, th.accent, vr, pillRad(20))
	u.textC(c, ver, u.f.f8, th.accentText, vr)
	lr := u.r(bx+vw+bgap, by, lw, 20)
	u.strokeRound(c, th.line, lr, pillRad(20))
	u.textC(c, "GPL-3.0", u.f.f8, th.faint, lr)

	dy := by + 28
	u.textC(c, tr("Windows 桌面客户端 · 基于 WARP / MASQUE 的隧道代理，简单易用，开源无广告。"),
		u.f.f9, th.dim, u.r(x+30, dy, w-60, 20))

	// Update button, centred under the description.
	label := tr("检查更新")
	id := "upd:check"
	if u.m.updAvail != "" {
		label = trf("更新到 v%s", u.m.updAvail)
		id = "upd:install"
	}
	bw := float64(u.measure(c, label, u.f.f10))/u.k + 46
	if bw < 118 {
		bw = 118
	}
	u.headButton(c, cx-bw/2, dy+26, bw, 32, pageHeadAction{id, label, "sync", false, !u.m.updBusy})
}

// paintAboutGroup draws one captioned group and returns the y below it.
func (u *natUI) paintAboutGroup(c *walk.Canvas, x, y, w float64, g aboutGroup) float64 {
	u.txt(c, x+2, y, w-4, aboutCapH, g.caption, u.f.f8, th.faint)
	top := y + aboutCapH + aboutCapGap
	h := float64(len(g.rows)) * aboutRowH
	u.fillRound(c, th.card, u.r(x, top, w, h), cardRadius)
	u.strokeRound(c, th.line, u.r(x, top, w, h), cardRadius)

	for i, r := range g.rows {
		ry := top + float64(i)*aboutRowH
		if i < len(g.rows)-1 {
			u.fillRect(c, th.line, u.r(x+aboutPadX, ry+aboutRowH-1, w-2*aboutPadX, 1))
		}
		u.paintAboutRow(c, x, ry, w, r)
	}
	return top + h
}

// paintAboutRow is one row: icon well, label over sub, then the row's right-hand
// affordance.
func (u *natUI) paintAboutRow(c *walk.Canvas, x, y, w float64, r aboutRow) {
	rowHover := r.id != "" && u.m.hover == r.id
	if rowHover && r.actLabel == "" {
		u.fillRound(c, th.cardHover, u.r(x+6, y+3, w-12, aboutRowH-6), ctrlRadius-2)
	}

	const wellS = 34.0
	wx := x + aboutPadX
	wy := y + (aboutRowH-wellS)/2
	u.fillRound(c, th.inset, u.r(wx, wy, wellS, wellS), 10)
	u.icon(c, r.icon, wx+(wellS-17)/2, wy+(wellS-17)/2, 17, th.dim)

	tx := wx + wellS + 13
	// The right-hand affordance's width decides where the label column ends.
	rightW := 0.0
	switch {
	case r.actLabel != "":
		rightW = float64(u.measure(c, r.actLabel, u.f.f10))/u.k + 34
		if rightW < 92 {
			rightW = 92
		}
	case r.value != "":
		rightW = float64(u.measure(c, r.value, u.f.f9))/u.k + 22
	case r.ext:
		rightW = 26
	}
	labelW := w - (tx - x) - rightW - aboutPadX - 12
	u.txt(c, tx, y+8, labelW, 20, r.label, u.f.f10, th.text)
	if r.sub != "" {
		u.txt(c, tx, y+26, labelW, 16, r.sub, u.f.f8, th.faint)
	}

	switch {
	case r.actLabel != "":
		bw := rightW
		u.headButton(c, x+w-aboutPadX-bw, y+(aboutRowH-30)/2, bw, 30,
			pageHeadAction{r.id, r.actLabel, "", r.primary, r.enabled})
		if r.id != "" && r.enabled && !r.primary {
			// headButton only registers a spot for its own id; the row's action
			// button must be clickable even when it is the quiet variant.
		}
	case r.value != "":
		u.textR(c, r.value, u.f.f9, th.dim, u.r(x+w-aboutPadX-rightW, y, rightW, aboutRowH))
	case r.ext:
		u.icon(c, "external", x+w-aboutPadX-16, y+(aboutRowH-16)/2, 16, th.faint)
	}

	if r.id != "" && r.actLabel == "" {
		u.addSpot(r.id, u.r(x+6, y+3, w-12, aboutRowH-6), true)
	}
}

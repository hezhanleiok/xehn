//go:build windows

package main

import (
	"strings"

	"github.com/lxn/walk"
)

// Settings is one column of grouped white cards, per the approved mock: a small
// caption, then a card whose rows are 50 design-px tall with the control pinned
// to the right edge. The old layout (three tall cards, one control offset table)
// grew a row every time a knob was internalized, and its fixed offsets could not
// describe rows whose control widths differ.
//
// Everything the user cannot act on is INTERNALIZED instead of drawn: API port,
// MTU, timeout, DNS resolver list, DNS-leak switch, QUIC blocking, rescan and
// auto-repair all resolve to fixed values in settings.normalize. The page shows
// the two that a user may reasonably want to see as read-only rows (DNS 防泄漏,
// QUIC 拦截) because "is it on?" is a fair question, and answers it in place
// rather than sending them to a page that no longer exists.
const (
	// The mock's own numbers (1440 grid, 1:1): 20 / 16 / 50 / 8 / 18 / 228 / 34.
	setCardGap   = 20.0 // caption + gap between two groups
	setCapH      = 16.0 // the group caption above a card
	setRowH      = 50.0
	setGroupGap  = 8.0
	setRowPadX   = 18.0
	setCtrlW     = 228.0 // widest control; narrower rows shrink only the box
	setCtrlH     = 34.0
	setFieldWide = 176.0
	setFieldMid  = 148.0
	setFieldSlim = 108.0
)

// setRow describes one row of the settings column. kind picks the control, and
// the layout is derived from the slice rather than hand-counted offsets — a new
// row cannot land on top of the previous one.
type setRowKind int

const (
	setRowToggle setRowKind = iota // pill switch
	setRowSelect                   // dropdown
	setRowEdit                     // opens the text dialog
	setRowStatic                   // read-only value, not interactive
	setRowAction                   // a button-like row
)

type setRowDef struct {
	kind  setRowKind
	id    string // action id ("" for a static row)
	label string
	sub   string
	// value is what the row's control shows: the current selection for a
	// select, the value for an edit, the fixed text for a static row.
	value string
	boxW  float64 // control width; 0 means the default wide box
	// on is the switch state (toggle rows) or the accent colour flag (static).
	on      bool
	enabled bool
}

// ctrlW is the row's control width. Named differently from the field so the
// two do not collide (a field and a method cannot share a name in Go).
func (r setRowDef) ctrlW() float64 {
	if r.boxW > 0 {
		return r.boxW
	}
	if r.kind == setRowStatic {
		return setFieldWide
	}
	return setCtrlW
}

// setGroup is a caption plus its rows.
type setGroup struct {
	caption string
	rows    []setRowDef
}

// settingsGroups builds the page from the live model. It is one function so the
// paint pass and the control-anchor lookup cannot describe two different pages.
func (u *natUI) settingsGroups() []setGroup {
	s := u.m.set
	sub := s.ConnMode == "subscription"

	// 常规
	common := []setRowDef{
		{kind: setRowToggle, id: "set:autostart", label: tr("开机自动启动"),
			on: s.AutoStart, enabled: true},
		{kind: setRowToggle, id: "set:autoconnect", label: tr("启动即连接"),
			on: s.AutoConnect, enabled: true},
		{kind: setRowToggle, id: "set:closetotray", label: tr("关闭时最小化到托盘"),
			on: s.CloseToTray, enabled: true},
		{kind: setRowSelect, id: "drop:theme", label: tr("界面主题"),
			value: themeLabel(s.Theme), boxW: setFieldMid, enabled: true},
		{kind: setRowSelect, id: "drop:lang", label: tr("界面语言"),
			value: langLabel(s.Lang), boxW: setFieldMid, enabled: true},
		{kind: setRowSelect, id: "drop:fontscale", label: tr("界面字号"),
			value: fontScaleLabel(s.FontScale), boxW: setFieldSlim, enabled: true},
	}

	// 网络
	famOK := u.familyV6OK()
	// The subtitle is kept ONLY when it is the reason a control is unavailable:
	// silently greying a row out is what produced "开关点了没反应". Everything
	// else is just a description of a label the user can read.
	famNote := ""
	switch {
	case u.m.psiphon || u.m.openvpn:
		famNote = tr("叠加出口仅支持 IPv4")
	case !famOK:
		famNote = tr("当前协议仅支持 IPv4")
	case sub:
		famNote = tr("订阅节点需自身支持 IPv6")
	}
	net := []setRowDef{
		{kind: setRowSelect, id: "drop:family", label: tr("IP 协议"),
			sub: famNote, value: familyLabel(s.IPFamily), boxW: setFieldWide, enabled: famOK},
		{kind: setRowToggle, id: "set:capturetun", label: tr("TUN 模式"),
			on: s.CaptureMode == captureTun, enabled: true},
		{kind: setRowEdit, id: "set:mixedport", label: tr("混合端口"),
			value: itoa(int64(s.MixedPort)), boxW: setFieldMid, enabled: true},
		{kind: setRowToggle, id: "set:allowlan", label: tr("局域网共享"),
			on: s.AllowLan, enabled: true},
	}
	if s.AllowLan {
		net = append(net,
			setRowDef{kind: setRowEdit, id: "set:lanuser", label: tr("共享认证用户名"),
				sub: tr("留空不验证"), value: s.LanUser, boxW: setCtrlW, enabled: true},
			setRowDef{kind: setRowEdit, id: "set:lanpass", label: tr("共享认证密码"),
				sub: tr("留空不验证"), value: maskPassword(s.LanPass), boxW: setCtrlW, enabled: true},
		)
	}

	// DNS 与分流. The two switches here are read-only: DNS 防泄漏 is forced on
	// in normalize (there is no safe way to run this client with it off) and
	// QUIC blocking is part of the bypass preset's rule set. Drawing them as
	// live switches invited the user to turn off the thing that keeps DNS
	// inside the tunnel.
	routeSub := presetHint(s.ProxyMode)
	route := []setRowDef{
		{kind: setRowStatic, id: "", label: tr("DNS 防泄漏"),
			value: tr("已内置启用"), on: true},
		{kind: setRowSelect, id: "drop:preset", label: tr("分流规则"),
			sub: routeSub, value: presetLabel(s.ProxyMode), boxW: setFieldMid, enabled: true},
		{kind: setRowEdit, id: "set:domdirect", label: tr("直连域名"),
			value: s.DomainDirect,
			boxW: setCtrlW, enabled: s.ProxyMode != modeGlobal && s.ProxyMode != modeDirect && s.ProxyMode != modeBlacklist},
		{kind: setRowEdit, id: "set:domproxy", label: tr("代理域名"),
			value: s.DomainProxy,
			boxW: setCtrlW, enabled: s.ProxyMode != modeGlobal && s.ProxyMode != modeDirect},
		{kind: setRowStatic, id: "", label: tr("QUIC 拦截"),
			value: tr("已内置启用"), on: true},
	}

	// 协议引擎. Endpoint selection only means anything in WARP mode: the
	// subscription path picks its front node on the mode page.
	rankSub := tr("延迟优先：扫描完端点即用，连接最快")
	if s.EndpointRank == rankSpeed {
		rankSub = tr("速度优先：额外测速后选最快出口，首次连接多花几秒")
	}
	nodeVal, nodePh := orEmpty(u.m.pin, u.m.status.Endpoint), tr("自动（延迟最低）")
	if sub {
		rankSub = tr("订阅模式不扫描端点，此项不生效")
		nodeVal, nodePh = "", tr("订阅模式：前置节点在模式页选择")
	}
	if nodeVal == "" {
		nodeVal = nodePh
	}
	engine := []setRowDef{
		{kind: setRowSelect, id: "drop:rank", label: tr("端点选择"),
			sub: rankSub, value: rankLabel(s.EndpointRank), boxW: setFieldWide, enabled: !sub},
		{kind: setRowEdit, id: "set:picknode", label: tr("默认节点"),
			value: nodeVal, boxW: setCtrlW, enabled: !sub},
		{kind: setRowStatic, id: "", label: tr("内核版本"),
			value: orEmpty(u.m.coreVersion, tr("未探测"))},
		{kind: setRowAction, id: "core:update", label: tr("检查内核更新"),
			enabled: !u.m.connected && !u.m.coreBusy, value: tr("检查")},
	}

	return []setGroup{
		{caption: tr("常规"), rows: common},
		{caption: tr("网络"), rows: net},
		{caption: tr("出口"), rows: u.exitRows(sub)},
		{caption: tr("DNS 与分流"), rows: route},
		{caption: tr("协议引擎"), rows: engine},
	}
}

// exitRows is the 出口 group: the two stacked exits and the region each one
// shapes. Both switches used to live on the old settings card and were dropped
// when the page was rewritten — the actions and the whole connect path were
// still there, so the feature became unreachable from the UI. Each row explains
// why it is unavailable instead of silently disabling itself, because "the
// switch does nothing" is the report that follows a silent disable.
func (u *natUI) exitRows(sub bool) []setRowDef {
	psiReason := u.exitBlockReason("psiphon")
	ovpnReason := u.exitBlockReason("openvpn")
	psiOn := u.m.psiphon
	ovpnOn := u.m.openvpn

	// Only the blocking reason is worth a line under the label; "已叠加" is
	// already visible from the switch being on.
	psiSub, ovpnSub := psiReason, ovpnReason

	rows := []setRowDef{
		{kind: setRowToggle, id: "psiphon", label: tr("Psiphon 出口"),
			sub: psiSub, on: psiOn,
			// The row stays clickable while blocked so the press is answered
			// with the reason rather than doing nothing (see the click handler).
			enabled: u.exitV6OK() && u.exitOK()},
	}
	// The region picker only appears for the exit that is actually on: a
	// country list for a tunnel that is not carrying anything is a promise the
	// page does not keep.
	if psiOn && psiReason == "" {
		rows = append(rows, setRowDef{
			kind: setRowSelect, id: "drop:region", label: tr("赛风出口地区"),
			value: regionLabel(u.m.set.PsiphonRegion), boxW: setFieldWide, enabled: true})
	}
	rows = append(rows, setRowDef{
		kind: setRowToggle, id: "openvpn", label: tr("OpenVPN 出口"),
		sub: ovpnSub, on: ovpnOn, enabled: ovpnReason == ""})
	if ovpnOn && ovpnReason == "" {
		rows = append(rows, setRowDef{
			kind: setRowSelect, id: "drop:vpnregion", label: tr("OpenVPN 出口地区"),
			value: vpnRegionLabel(u.m.set.OpenVPNRegion), boxW: setFieldWide, enabled: true})
	}
	return rows
}

// vpnRegionLabel is the OpenVPN region row's value. OpenVPNRegion stores the
// VPN Gate CountryShort code ("JP"), which is too opaque to put in front of a
// user, so it is shown as the country name with the code after it.
func vpnRegionLabel(cc string) string {
	if cc == "" {
		return tr("自动选择")
	}
	if r, ok := regionOptionByCC(cc); ok {
		return tr(r.zh) + " · " + strings.ToUpper(cc)
	}
	return strings.ToUpper(cc)
}

// lanSub spells out the address other devices must use. "127.0.0.1:7890" is the
// single most common way this feature looks broken: on a phone that loopback is
// the phone itself.
func (u *natUI) lanSub() string {
	if !u.m.set.AllowLan {
		return tr("允许同一局域网内的其他设备经本机代理上网")
	}
	addr := "本机IP"
	if ip := u.m.localLan; ip != "" {
		addr = ip
	}
	return trf("其它设备填 %s:%d（HTTP 与 SOCKS5 同端口）", addr, u.m.set.MixedPort)
}

// groupHeight is one group's painted height: optional caption plus its card.
func setGroupHeight(g setGroup) float64 {
	return setCapH + setGroupGap + float64(len(g.rows))*setRowH
}

func (u *natUI) settingsContentH() float64 {
	h := 0.0
	for i, g := range u.settingsGroups() {
		if i > 0 {
			h += setCardGap
		}
		h += setGroupHeight(g)
	}
	return h
}

// clampSetScroll keeps the scroll offset inside the content and records the
// maximum so the wheel and the scrollbar agree on the same range.
func (u *natUI) clampSetScroll() {
	max := int(u.settingsContentH() - u.bodyH() + 0.5)
	if max < 0 {
		max = 0
	}
	u.m.setScrollMax = max
	if u.m.setScroll > max {
		u.m.setScroll = max
	}
	if u.m.setScroll < 0 {
		u.m.setScroll = 0
	}
}

func (u *natUI) paintSettings(c *walk.Canvas) {
	u.clampSetScroll()
	x, w := u.contentX(), u.contentW()
	clip := u.r(u.contentX(), shellBodyY, u.contentW(), u.bodyH())
	start := len(u.sp)
	u.clipCanvas(c, clip, func() {
		y := shellBodyY - float64(u.m.setScroll)
		for i, g := range u.settingsGroups() {
			if i > 0 {
				y += setCardGap
			}
			u.paintSetGroup(c, x, y, w, g)
			y += setGroupHeight(g)
		}
	})
	u.clipSpots(start, clip)
	u.paintSetScrollbar(c)
}

// paintSetGroup draws one caption + card pair.
func (u *natUI) paintSetGroup(c *walk.Canvas, x, y, w float64, g setGroup) {
	if g.caption != "" {
		u.txt(c, x+2, y, w-4, setCapH, g.caption, u.f.f8, th.faint)
	}
	top := y + setCapH + setGroupGap
	h := float64(len(g.rows)) * setRowH
	// A mock-style flat card: one rounded panel, hairline border, no shadow —
	// the page already sits on the tinted canvas, and 4 stacked cards with
	// shadows turned the column into a pile of separate boxes.
	panel := u.r(x, top, w, h)
	u.fillRound(c, th.card, panel, cardRadius)
	u.strokeRound(c, th.line, panel, cardRadius)

	for i, row := range g.rows {
		ry := top + float64(i)*setRowH
		if i < len(g.rows)-1 {
			// Hairline separator, inset by the row padding like the mock.
			u.fillRect(c, th.line, u.r(x+setRowPadX, ry+setRowH-1, w-2*setRowPadX, 1))
		}
		u.paintSetRow(c, x, ry, w, row)
	}
}

// paintSetRow draws one row: label + subtitle on the left, control on the right.
func (u *natUI) paintSetRow(c *walk.Canvas, x, y, w float64, row setRowDef) {
	lcol, scol := th.text, th.faint
	if !row.enabled && row.kind != setRowStatic {
		lcol, scol = th.faint, th.faint
	}
	labelW := w - 2*setRowPadX - row.ctrlW() - 24
	if row.sub != "" {
		// Only a blocking reason carries a second line, so the pair is centred
		// as one block inside the row instead of always sitting high.
		const (
			lh = 17.0
			sh = 13.0
			ag = 1.0
		)
		top := y + (setRowH-(lh+ag+sh))/2
		u.txt(c, x+setRowPadX, top, labelW, lh, row.label, u.f.f10, lcol)
		u.txt(c, x+setRowPadX, top+lh+ag, labelW, sh, row.sub, u.f.f8, scol)
	} else {
		u.txt(c, x+setRowPadX, y, labelW, setRowH, row.label, u.f.f10, lcol)
	}

	switch row.kind {
	case setRowToggle:
		u.switchAt(c, row.id, x+w-setRowPadX-44, y+(setRowH-26)/2, row.on, row.enabled)
		// The whole row is the hit target: a 44px pill is a small click for a
		// 50px row, and the label is the part people aim at.
		u.addSpot(row.id, u.r(x, y, w, setRowH), row.enabled)
	case setRowStatic:
		col := th.dim
		if row.on {
			col = th.ok
		}
		u.textR(c, row.value, u.f.f10, col, u.r(x+w-setRowPadX-row.ctrlW(), y, row.ctrlW(), setRowH))
	case setRowAction:
		w2 := row.ctrlW()
		box := u.r(x+w-setRowPadX-w2, y+(setRowH-setCtrlH)/2, w2, setCtrlH)
		u.fillRound(c, th.accentSoft, box, ctrlRadius)
		fg := th.accent
		if !row.enabled {
			fg = th.faint
		}
		u.textC(c, row.value, u.f.f10, fg, box)
		u.addSpot(row.id, box, row.enabled)
	case setRowSelect, setRowEdit:
		u.paintSetControl(c, x+w-setRowPadX-row.ctrlW(), y+(setRowH-setCtrlH)/2, row.ctrlW(), setCtrlH, row)
	}
}

// paintSetControl draws the box on the right of a row. A dropdown and an
// editable value share one shape — the mock draws them identically — so the
// only difference is the chevron versus the pencil that says "opens a dialog".
func (u *natUI) paintSetControl(c *walk.Canvas, x, y, w, h float64, row setRowDef) {
	box := u.r(x, y, w, h)
	u.fillRound(c, th.input, box, ctrlRadius)
	// Publish the design-space rectangle while this row owns the open dropdown,
	// so its popup is drawn against the control that actually opened it rather
	// than a recomputed offset.
	if which, ok := dropdownOf(row.id); ok && u.m.dropOpen == which {
		u.m.ctrlRect = walk.Rectangle{X: int(x), Y: int(y), Width: int(w), Height: int(h)}
	}
	if u.m.hover == row.id && row.enabled {
		u.strokeRound(c, th.accentLine, box, ctrlRadius)
	}
	col := th.text
	if !row.enabled {
		col = th.faint
	}
	iconW := 14.0
	u.textL(c, orEmpty(row.value, "—"), u.f.f10, col,
		u.r(x+10, y, w-10-iconW-10, h))
	if row.enabled {
		if row.kind == setRowSelect {
			u.icon(c, "chevron", x+w-iconW-8, y+h/2-6, 12, th.faint)
		} else {
			u.icon(c, "edit", x+w-iconW-8, y+h/2-7, 13, th.faint)
		}
	}
	if row.id != "" {
		u.addSpot(row.id, box, row.enabled)
	}
}

// scrollbarGeom returns the settings scrollbar in design units: the track's
// top and height, the thumb's top and height. Paint and hit-testing both read
// it, so the handle can never drift away from where it is drawn.
func (u *natUI) scrollbarGeom() (trackTop, trackH, thumbTop, thumbH float64) {
	trackTop = shellBodyY + 2
	trackH = u.bodyH() - 4
	if u.m.setScrollMax <= 0 {
		return trackTop, trackH, 0, 0
	}
	total := u.bodyH() + float64(u.m.setScrollMax)
	thumbH = trackH * u.bodyH() / total
	if thumbH < 42 {
		thumbH = 42
	}
	off := float64(u.m.setScroll) / float64(u.m.setScrollMax)
	thumbTop = trackTop + off*(trackH-thumbH)
	return
}

// beginScrollDrag starts a drag on the settings scrollbar. Pressing the handle
// keeps the pointer's offset inside it; pressing the track jumps the handle
// there first, so a click means "go to this position" and a drag carries on
// from that point.
func (u *natUI) beginScrollDrag(py int) {
	if u.m.setScrollMax <= 0 {
		return
	}
	_, _, thumbTop, thumbH := u.scrollbarGeom()
	y := u.uy(py) - capH
	if y >= thumbTop && y <= thumbTop+thumbH {
		u.scrollGrabDY = y - thumbTop
	} else {
		u.scrollGrabDY = thumbH / 2
	}
	u.scrollDrag = true
	u.dragScrollTo(py)
}

// dragScrollTo maps the pointer's position on the track onto the scroll offset.
func (u *natUI) dragScrollTo(py int) {
	if u.m.setScrollMax <= 0 {
		return
	}
	trackTop, trackH, _, thumbH := u.scrollbarGeom()
	y := u.uy(py) - capH
	top := y - u.scrollGrabDY
	if top < trackTop {
		top = trackTop
	}
	if maxTop := trackTop + trackH - thumbH; top > maxTop {
		top = maxTop
	}
	span := trackH - thumbH
	if span <= 0 {
		u.m.setScroll = 0
	} else {
		u.m.setScroll = int((top - trackTop) / span * float64(u.m.setScrollMax))
	}
	u.clampSetScroll()
	u.invalidate()
}

// paintSetScrollbar is the slim indicator on the outer margin. It only appears
// when the column actually overflows, so the page does not look scrollable on a
// tall window.
func (u *natUI) paintSetScrollbar(c *walk.Canvas) {
	if u.m.setScrollMax <= 0 {
		return
	}
	trackX := u.dw - 12
	top, h, thumbY, thumbH := u.scrollbarGeom()
	u.fillRound(c, mix(th.line, th.card, 0.45), u.r(trackX, top, 4, h), 2)
	u.fillRound(c, mix(th.accent, th.card, 0.28), u.r(trackX, thumbY, 4, thumbH), 2)
	// A 4px bar is impossible to grab, so the clickable area is 18px wide and
	// spans the whole track: click to jump, drag the handle to follow.
	u.addSpot("set:scrollbar", u.r(trackX-7, top, 18, h), true)
}

// maskPassword renders a stored password as dots in the settings list. The edit
// dialog still shows the real value, so the user can change it; only the row
// label is masked.
func maskPassword(p string) string {
	if p == "" {
		return ""
	}
	n := len([]rune(p))
	if n > 24 {
		n = 24
	}
	return strings.Repeat("•", n)
}

// lanAuthHint says what the credential pair will do right now, including the
// half-filled case that would otherwise look configured but authenticate
// nothing.
func lanAuthHint(s clientSettings) string {
	if !s.AllowLan {
		return tr("开启局域网共享后可设置")
	}
	switch {
	case s.LanUser == "" && s.LanPass == "":
		return tr("留空表示不验证，局域网内任何人都能用")
	case s.LanUser == "" || s.LanPass == "":
		// Half a pair does not authenticate anything, and publishing an open
		// proxy is the opposite of what the user typed a password for. The
		// render treats it as disabled (settings.apply), so say that plainly.
		return tr("用户名和密码需同时填写才会开启共享（现在未开启）")
	default:
		return trf("已启用：其它设备需输入用户名 %s 与密码", s.LanUser)
	}
}

func captureLabel(m string) string {
	if m == captureTun {
		return tr("TUN 虚拟网卡")
	}
	return tr("系统代理")
}

// familyV6OK is the live capability gate for the family selector. Stacked
// exits are v4-only; subscription mode has no WARP tunnel so the imported node
// decides (the selector stays open); otherwise the base protocol's inner MTU
// decides.
func (u *natUI) familyV6OK() bool {
	if u.m.psiphon || u.m.openvpn {
		return false
	}
	if u.m.set.ConnMode == "subscription" {
		return true
	}
	return protoV6Capable(u.m.proto)
}

// familyLabel is the user-facing name of a tunnel family.
func familyLabel(f string) string {
	switch f {
	case famV6:
		return tr("仅 IPv6")
	case famBoth:
		return tr("IPv4 + IPv6（双栈）")
	default:
		return tr("仅 IPv4")
	}
}

// paintLangPopup is the language dropdown. Each language is named in itself —
// the one label a translated UI must not translate.
// paintThemePopup lists the three appearance choices. 跟随系统 reads the
// Windows app-mode preference, so it is a real third option rather than a
// synonym for one of the other two.
func (u *natUI) paintThemePopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 33.0
		pad  = 6.0
	)
	items := []struct{ code, label, hint, icon string }{
		{themeLight, tr("浅色"), tr("始终使用浅色界面"), "sun"},
		{themeDark, tr("深色"), tr("始终使用深色界面"), "moon"},
		{themeAuto, tr("跟随系统"), tr("跟随 Windows 的应用主题"), "monitor"},
	}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := u.m.set.Theme
	for i, it := range items {
		ry := py + pad + float64(i)*rowH
		id := "theme:" + it.code
		r := u.r(ax+6, ry, aw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == it.code {
			col = th.accent
		}
		u.icon(c, it.icon, ax+16, ry+12, 18, col)
		u.txt(c, ax+42, ry+4, aw-74, 20, it.label, u.f.f10, col)
		u.txt(c, ax+42, ry+22, aw-74, 16, it.hint, u.f.f8, th.faint)
		if cur == it.code {
			u.statusDot(c, ax+aw-24, ry+rowH/2, 3.5, th.accent)
		}
		u.addSpot(id, r, true)
	}
}

func (u *natUI) paintLangPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 33.0
		pad  = 6.0
	)
	items := []struct{ code, label, hint string }{
		{langZH, "简体中文", tr("Chinese (Simplified)")},
		{langEN, "English", tr("英语")},
	}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := u.m.set.Lang
	for i, it := range items {
		ry := py + pad + float64(i)*rowH
		id := "lang:" + it.code
		r := u.r(ax+6, ry, aw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == it.code {
			col = th.accent
		}
		u.txt(c, ax+16, ry+4, aw-44, 20, it.label, u.f.f10, col)
		u.txt(c, ax+16, ry+22, aw-44, 16, it.hint, u.f.f8, th.faint)
		if cur == it.code {
			u.statusDot(c, ax+aw-24, ry+rowH/2, 3.5, th.accent)
		}
		u.addSpot(id, r, true)
	}
}

// dropdownOf maps a row's action id to the dropdown name it opens. The paint
// pass uses it to publish ctrlRect only for the control that owns the open
// popup, so two rows can never fight over the same anchor.
func dropdownOf(id string) (string, bool) {
	switch id {
	case "drop:theme":
		return "theme", true
	case "drop:lang":
		return "lang", true
	case "drop:fontscale":
		return "fontscale", true
	case "drop:family":
		return "family", true
	case "drop:preset":
		return "preset", true
	case "drop:rank":
		return "rank", true
	case "drop:region":
		return "region", true
	case "drop:vpnregion":
		return "vpnregion", true
	}
	return "", false
}

// rankLabel is the user-facing name of an endpoint ranking mode.
func rankLabel(r string) string {
	if normalizeRank(r) == rankSpeed {
		return tr("按速度选择")
	}
	return tr("按延迟选择")
}

// themeLabel is the appearance row's value.
func themeLabel(t string) string {
	switch t {
	case themeDark:
		return tr("深色")
	case themeAuto:
		return tr("跟随系统")
	default:
		return tr("浅色")
	}
}

// langLabel is the language's own name, in that language: "简体中文" reads
// correctly to a Chinese speaker and "English" to an English one, which is the
// one label a translated UI should never translate.
// fontScaleLabel is the 界面字号 row's value, in the user's language.
func fontScaleLabel(v string) string {
	switch v {
	case fontSmall:
		return tr("小")
	case fontLarge:
		return tr("大")
	default:
		return tr("中")
	}
}

func langLabel(l string) string {
	if l == langEN {
		return "English"
	}
	return "简体中文"
}

// paintFontScalePopup is the 界面字号 dropdown: three rungs, each previewed in
// its own size so the choice is visible before it is applied.
func (u *natUI) paintFontScalePopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 40.0
		pad  = 6.0
	)
	items := []struct{ code, label string }{
		{fontSmall, tr("小")},
		{fontMedium, tr("中")},
		{fontLarge, tr("大")},
	}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := u.m.set.FontScale
	for i, it := range items {
		ry := py + pad + float64(i)*rowH
		id := "fontscale:" + it.code
		r := u.r(ax+6, ry, aw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == it.code {
			col = th.accent
		}
		u.txt(c, ax+14, ry+(rowH-20)/2, aw-40, 20, it.label, u.f.f10, col)
		if cur == it.code {
			u.textC(c, "✓", u.f.f10, th.accent, u.r(ax+aw-32, ry, 24, rowH))
		}
		u.addSpot(id, r, true)
	}
}

// paintRankPopup is the endpoint-selection dropdown (按延迟 / 按速度).
func (u *natUI) paintRankPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 27.0
		pad  = 6.0
	)
	items := []struct{ mode, label, hint string }{
		{rankPing, tr("按延迟选择"), tr("扫描端点后直接用延迟最低的，连接最快")},
		{rankSpeed, tr("按速度选择"), tr("额外做一次测速，选实际吞吐最高的出口")},
	}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := normalizeRank(u.m.set.EndpointRank)
	for i, it := range items {
		ry := py + pad + float64(i)*rowH
		id := "pickrank:" + it.mode
		r := u.r(ax+6, ry, aw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == it.mode {
			col = th.accent
		}
		u.txt(c, ax+16, ry+6, aw-44, 20, it.label, u.f.f10, col)
		u.txt(c, ax+16, ry+26, aw-44, 16, it.hint, u.f.f8, th.faint)
		if cur == it.mode {
			u.statusDot(c, ax+aw-24, ry+rowH/2, 3.5, th.accent)
		}
		u.addSpot(id, r, true)
	}
}

// presetLabel / presetHint are the names and one-line explanations of the five
// routing presets.
func presetLabel(p string) string {
	switch p {
	case modeBypass:
		return tr("绕过大陆")
	case modeBlacklist:
		return tr("黑名单")
	case modeGlobal:
		return tr("全局")
	case modeDirect:
		return tr("直连")
	default:
		return tr("自定义")
	}
}

func presetHint(p string) string {
	switch p {
	case modeBypass:
		if !geoDataReady() {
			return tr("缺少 Geo 数据：点开「规则预设」选「绕过大陆」会自动下载")
		}
		return tr("国内站点与 IP 直连，其余流量走代理")
	case modeBlacklist:
		return tr("仅「代理域名」走代理，其余直连")
	case modeGlobal:
		return tr("所有流量走代理，域名列表不生效")
	case modeDirect:
		return tr("所有流量直连，不使用代理")
	default:
		return tr("代理域名走代理、直连域名绕过，其余走代理")
	}
}

// controlStatus is the About card's verdict line: stopped outranks everything,
// then "checked and fine", then "never reached the list".
func (u *natUI) controlStatus() (string, walk.Color) {
	switch {
	case u.m.control.Stopped:
		return tr("已停用"), th.warn
	case u.m.control.Reached:
		return tr("正常"), th.ok
	default:
		return tr("未检查"), th.dim
	}
}

// controlCheckedText renders the last check as a compact timestamp, and says so
// when that check never got an answer.
func controlCheckedText(st controlState) string {
	if st.CheckedAt.IsZero() {
		return tr("尚未检查")
	}
	s := st.CheckedAt.Format("01-02 15:04")
	if !st.Reached {
		s += " · " + tr("未连上")
	}
	return s
}

// ---------------------------------------------------------------------------
// Settings dropdown popups
// ---------------------------------------------------------------------------

// paintFamilyPopup lists the three families. The v6 rows are inert for a
// protocol whose inner MTU cannot carry v6.
func (u *natUI) paintFamilyPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 36.0
		pad  = 6.0
	)
	items := []string{famV4, famV6, famBoth}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := u.m.set.IPFamily
	v6ok := u.familyV6OK()
	noV6 := tr("协议不支持")
	if u.m.psiphon || u.m.openvpn {
		noV6 = tr("出口仅 IPv4")
	}
	for i, f := range items {
		ry := py + pad + float64(i)*rowH
		id := "pickfamily:" + f
		r := u.r(ax+6, ry, aw-12, rowH)
		enabled := f == famV4 || v6ok
		if u.m.hover == id && enabled {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == f {
			col = th.accent
		} else if !enabled {
			col = th.faint
		}
		tw := aw - 40
		if !enabled {
			tw = aw - 130
		}
		u.txt(c, ax+16, ry+8, tw, 20, familyLabel(f), u.f.f10, col)
		if !enabled {
			u.txt(c, ax+aw-110, ry+10, 94, 18, noV6, u.f.f8, th.faint)
		} else if cur == f {
			u.statusDot(c, ax+aw-24, ry+rowH/2, 3.5, th.accent)
		}
		u.addSpot(id, r, enabled)
	}
}

// paintPresetPopup lists the presets. Bypass mainland needs the geo databases;
// when they are missing the row stays clickable and downloads them, because a
// greyed-out row that only says "missing" leaves the user with nothing to do.
func (u *natUI) paintPresetPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 28.5
		pad  = 6.0
	)
	items := []string{modeBypass, modeBlacklist, modeGlobal, modeDirect, modeCustom}
	ph := pad*2 + float64(len(items))*rowH
	py := popupBelow(ay, ah, ph)
	box := u.r(ax, py, aw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	cur := u.m.set.ProxyMode
	geo := geoDataReady()
	for i, p := range items {
		ry := py + pad + float64(i)*rowH
		id := "pickpreset:" + p
		r := u.r(ax+6, ry, aw-12, rowH)
		needsGeo := p == modeBypass && !geo
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		col := th.text
		if cur == p {
			col = th.accent
		}
		tw := aw - 40
		if needsGeo {
			tw = aw - 160
		}
		u.txt(c, ax+16, ry+9, tw, 20, presetLabel(p), u.f.f10, col)
		if needsGeo {
			u.txt(c, ax+aw-150, ry+11, 134, 18, tr("缺少 Geo · 点击下载"), u.f.f8, th.accent)
		} else if cur == p {
			u.statusDot(c, ax+aw-24, ry+rowH/2, 3.5, th.accent)
		}
		u.addSpot(id, r, true)
	}
}

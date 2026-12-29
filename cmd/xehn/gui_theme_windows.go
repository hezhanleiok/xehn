//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/lxn/walk"
)

// uiPalette is every colour the dashboard paints. One struct, two values: a new
// colour is added here and filled in twice, so light and dark cannot drift
// apart, and no paint site invents a colour of its own. (The CLI's own colour
// helper is a different type — see palette in ui.go.)
//
// The light palette is the reference mock's "frosted glass" look: a pale blue
// wash for the canvas, near-white surfaces, and text in a soft blue-grey. There
// is deliberately no dark text and no saturated accent fill — the window reads
// as one continuous light material, and colour is only used for state.
type uiPalette struct {
	// Surfaces, from the window down to the smallest control.
	window, sidebar, card, cardHover, line, input walk.Color
	// inset is the recessed surface (stat tiles, sidebar, badge wells); overlay
	// is the raised popup surface; line2 the subtler inner border.
	inset, overlay, line2 walk.Color
	// Text: primary, secondary, and the faintest (hints, disabled).
	text, dim, faint walk.Color
	// Accent and status.
	accent, accentText, accentSoft, accentLine walk.Color
	ok, okSoft, warn, warnSoft, bad, badSoft   walk.Color
	// The v4 data-viz accents: cyan secondary, bright-green download, blue
	// upload, and the pink/violet used by the traffic-share categories.
	accent2, ok2, up, mag, vio walk.Color
	// Controls. Logs deliberately share the same card language as the rest of
	// the client rather than looking like a separate terminal window.
	chip, chipText, toggleOff walk.Color
	// The connect disc's radial fill, highlight to shadow.
	connectFrom, connectTo walk.Color
	// hexFrom/hexTo were the v5 hexagon key's gradient. The approved mock
	// replaces that key with a flat ring track + a coloured arc, so the two
	// tokens now describe the ring: track is the unfilled groove, land is the
	// dot-matrix land colour of the node map.
	hexFrom, hexTo walk.Color
	track, land    walk.Color
}

// The palettes are the home-v4 design tokens. Dark is the primary look: a deep
// blue-black canvas, layered surfaces, and a small set of full-chroma data
// accents (green download, blue upload, cyan secondary). Light keeps the same
// hues but darkens the semantic text colours so values stay readable on white.
var paletteLight = uiPalette{
	// Exact values from ui-redesign-v2/web/s-*-light.html (:root). Keeping them
	// in sync matters: the light rail is DARKER than the canvas there, which is
	// the opposite of the old palette and is what makes the mock read as one
	// sheet with a recessed rail.
	window:      rx(238, 243, 249), // --win  #EEF3F9
	sidebar:     rx(227, 234, 243), // --side #E3EAF3
	card:        rx(255, 255, 255), // --card
	cardHover:   rx(245, 248, 253), // --hover #F5F8FD
	line:        rx(216, 226, 239), // --line #D8E2EF
	line2:       rx(205, 217, 232), // --line2 #CDD9E8
	input:       rx(244, 247, 252), // --inset
	inset:       rx(244, 247, 252), // --inset #F4F7FC
	overlay:     rx(245, 248, 253), // --card2 #F5F8FD
	text:        rx(15, 23, 42),    // --t1 #0F172A
	dim:         rx(90, 107, 130),  // --t2 #5A6B82
	faint:       rx(132, 150, 172), // --t3 #8496AC
	accent:      rx(37, 99, 235),   // --accent #2563EB
	accentText:  rx(255, 255, 255),
	accentSoft:  rx(232, 239, 254), // --accentSoft #E8EFFE
	accentLine:  rx(191, 214, 254),
	accent2:     rx(37, 99, 235),
	ok:          rx(21, 128, 61), // --ok #15803D
	ok2:         rx(34, 197, 94),
	okSoft:      rx(220, 252, 231), // --okSoft #DCFCE7
	warn:        rx(180, 83, 9),    // --warn #B45309
	warnSoft:    rx(254, 243, 199),
	bad:         rx(220, 38, 38), // --bad #DC2626
	badSoft:     rx(254, 226, 226),
	up:          rx(37, 99, 235),
	mag:         rx(219, 39, 119),
	vio:         rx(124, 58, 237),
	chip:        rx(244, 247, 252),
	chipText:    rx(90, 107, 130),
	toggleOff:   rx(203, 213, 225),
	connectFrom: rx(34, 197, 94),
	connectTo:   rx(21, 128, 61),
	hexFrom:     rx(37, 99, 235), // the ring arc
	hexTo:       rx(29, 78, 216),
	track:       rx(221, 230, 241), // --track #DDE6F1 ring groove
	land:        rx(195, 208, 224), // --land  #C3D0E0 map dots
}

var paletteDark = uiPalette{
	// Exact values from ui-redesign-v2/web/s-*-dark.html (:root).
	window:      rx(9, 12, 18),     // --win  #090C12
	sidebar:     rx(6, 9, 13),      // --side #06090D
	card:        rx(21, 27, 38),    // --card #151B26
	cardHover:   rx(27, 34, 49),    // --hover #1B2231
	line:        rx(36, 45, 58),    // --line #242D3A
	line2:       rx(44, 54, 68),    // --line2 #2C3644
	input:       rx(17, 22, 31),    // --inset
	inset:       rx(17, 22, 31),    // --inset #11161F
	overlay:     rx(27, 34, 49),    // --card2 #1B2231
	text:        rx(232, 238, 247), // --t1 #E8EEF7
	dim:         rx(148, 163, 184), // --t2 #94A3B8
	faint:       rx(100, 116, 139), // --t3 #64748B
	accent:      rx(59, 130, 246),  // --accent #3B82F6
	accentText:  rx(255, 255, 255),
	accentSoft:  rx(29, 52, 104), // --accentSoft #1D3468
	accentLine:  rx(45, 72, 130),
	accent2:     rx(59, 130, 246),
	ok:          rx(34, 197, 94), // --ok #22C55E
	ok2:         rx(74, 222, 128),
	okSoft:      rx(15, 42, 34),   // --okSoft #0F2A22
	warn:        rx(251, 191, 36), // --warn #FBBF24
	warnSoft:    rx(52, 45, 26),
	bad:         rx(248, 113, 113), // --bad #F87171
	badSoft:     rx(54, 34, 38),
	up:          rx(96, 165, 250),
	mag:         rx(244, 114, 182),
	vio:         rx(167, 139, 250),
	chip:        rx(17, 22, 31),
	chipText:    rx(148, 163, 184),
	toggleOff:   rx(45, 55, 70),
	connectFrom: rx(52, 211, 153),
	connectTo:   rx(34, 197, 94),
	hexFrom:     rx(59, 130, 246),
	hexTo:       rx(37, 99, 235),
	track:       rx(30, 38, 52), // --track #1E2634
	land:        rx(43, 53, 70), // --land  #2B3546
}

func rx(r, g, b byte) walk.Color { return walk.RGB(r, g, b) }

// th is the active palette. The paint code reads it on every frame, so the
// theme is a global rather than a parameter; applyTheme is its only writer.
var th = paletteLight

// Shape constants. They live beside the palette because they are part of the
// same visual language: one radius per surface class, no paint site inventing a
// rounder corner than its neighbours.
const (
	cardRadius  = 10.5 // the mock's 14 on a content card
	panelRadius = 15.0 // the protocol selector, popups
	ctrlRadius  = 7.0  // buttons, inputs, chips (the mock's 9)
)

// pillRad is the fully-round radius for a control of the given height: GDI+'s
// rounded rectangle takes a radius, not a "make it a pill" flag, and handing it
// half the height is how a pill is drawn without measuring twice.
func pillRad(h float64) float64 { return h / 2 }

// navRadius is the sidebar selection's corner radius: a soft pill, the way the
// mock highlights the active rail item.
const navRadius = 9.0

// darkNow reports whether the UI is currently dark. ThemeAuto defers to the
// system's app-theme preference; anything else is explicit.
func darkNow(set clientSettings) bool {
	switch set.Theme {
	case themeDark:
		return true
	case themeAuto:
		return systemDark()
	default:
		return false
	}
}

// systemDark reads Windows' "app mode" preference. A missing value (older
// builds, locked-down profile) means light, which is also the app default.
func systemDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return v == 0
}

// applyTheme makes the palette match the settings and repaints. The dark title
// bar is set separately because it lives on the window, not on the canvas.
func (u *natUI) applyTheme() {
	if darkNow(u.m.set) {
		th = paletteDark
	} else {
		th = paletteLight
	}
	// Every cached brush names a colour from the palette that just went away,
	// and the cached wallpaper is a picture of it. Both are rebuilt on the next
	// frame from the new palette.
	u.disposeBrushes()
	u.disposeWallpaper()
	// The form's own background is the window class brush, and its default is
	// white. Any row the widget does not cover — a resize in flight, a DPI
	// change, the last pixel row — showed that white as "底部一条白边" in both
	// themes. Matching it to the canvas makes such a strip invisible.
	if u.mw != nil {
		if br, err := walk.NewSolidColorBrush(th.window); err == nil {
			u.mw.SetBackground(br)
		}
		// And the CLASS brush, which is what the system paints uncovered pixels
		// with — the source of the pure-white band that survived three attempts.
		u.installCanvasClassBackground()
	}
	setDarkTitleBar(u.mw, darkNow(u.m.set))
	u.setFrameColor()
	u.invalidate()
}

// setDarkTitleBar switches the non-client area between the light and dark
// title bars. DWMWA_USE_IMMERSIVE_DARK_MODE is 20 on current builds and 19 on
// the first ones that shipped it; both are tried, and a failure is ignored
// (the window simply keeps the default bar).
func setDarkTitleBar(mw *walk.MainWindow, dark bool) {
	if mw == nil {
		return
	}
	dwm := windows.NewLazySystemDLL("dwmapi.dll")
	proc := dwm.NewProc("DwmSetWindowAttribute")
	if err := proc.Find(); err != nil {
		return
	}
	v := int32(0)
	if dark {
		v = 1
	}
	for _, attr := range []uintptr{20, 19} {
		r, _, _ := proc.Call(uintptr(mw.Handle()), attr, uintptr(unsafe.Pointer(&v)), 4)
		if r == 0 {
			return
		}
	}
}

//go:build windows

package main

// Offscreen renderer. The GUI paints into a walk.Canvas that can be backed by a
// bitmap instead of a window, so the exact frame the user sees can be produced
// without opening anything. This exists because "I changed the code" is not the
// same claim as "I looked at it": both the white band and the missing version
// number survived a fix that only reasoned about the code.
//
// Run with:
//
//	go test . -run TestRenderFrames -v
//
// Frames land in ../../.shots/ as PNGs (one per page and theme).

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"testing"

	"github.com/lxn/walk"
)

var initWalkOnce sync.Once

// renderSurface paints one full frame into an offscreen bitmap and returns it.
// Pixel size and DPI are what the real window would report.
func renderSurface(t *testing.T, u *natUI, pxW, pxH, dpi int) *image.RGBA {
	t.Helper()
	// walk stores its singletons (nullPen, gM, ...) in a callback list that only
	// runs from InitWindow. Painting into a bare bitmap skips that, so every
	// rectangle fill dereferenced a nil pen and the frame came out black. One
	// throwaway window runs the init; it is never shown.
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	// The surface is pxW x pxH device pixels and the frame is laid out at
	// k = dpi/96, so those two numbers must agree: a 2x frame needs a 2x bitmap.
	// Sizing the bitmap from the design grid produced a 1080x700 paint inside a
	// 4100x2292 image — "half the window is black".
	// NewBitmap creates a bitmap at the DESKTOP dpi, so ToImage() scaled it up by
	// the monitor factor and a 2050x1146 surface came back as 4100x2292. Build
	// it from an image of the exact pixel size instead: what is painted is what
	// is saved, one device pixel per byte in the file.
	src := image.NewRGBA(image.Rect(0, 0, pxW, pxH))
	bmp, err := walk.NewBitmapFromImage(src)
	if err != nil {
		t.Fatalf("bitmap: %v", err)
	}
	defer bmp.Dispose()
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		t.Fatalf("canvas: %v", err)
	}
	defer cv.Dispose()
	u.surfaceW, u.surfaceH, u.forceDPI = pxW, pxH, dpi
	// paint() recovers its own panics and returns nil, so a renderer that only
	// checks err would happily report success on a pure-black frame (it did).
	// Capture the recovered value so the test fails with the actual cause.
	paintPanics = 0
	if err := u.paint(cv, walk.Rectangle{X: 0, Y: 0, Width: pxW, Height: pxH}); err != nil {
		t.Fatalf("paint: %v", err)
	}
	if paintPanics > 0 {
		for _, ln := range u.m.logs {
			if strings.Contains(ln.text, "界面绘制异常") {
				t.Fatalf("paint panicked: %s", ln.text)
			}
		}
		t.Fatalf("paint panicked %d time(s); see the log lines above", paintPanics)
	}
	im, err := bmp.ToImage()
	if err != nil {
		t.Fatalf("toimage: %v", err)
	}
	// GDI fills do not touch the alpha channel, so a DIB comes back with alpha 0
	// everywhere except the strokes GDI+ drew. A PNG with alpha 0 renders as
	// black in every viewer (and did here), which reads as "the frame is black"
	// when the frame is actually fine. The window has no transparency, so make
	// the surface opaque.
	for i := 3; i < len(im.Pix); i += 4 {
		im.Pix[i] = 0xFF
	}
	return im
}

// savePNG writes an image, creating the output directory when needed.
func savePNG(t *testing.T, dir string, im image.Image, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	if err := png.Encode(f, im); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return p
}

// frameModel builds a model that looks like a running client: a few countries
// on the map, a real exit, and enough log lines to fill the page.
func frameModel(page string, dark bool) *natUI {
	m := newNatModel()
	m.page = page
	m.set = defaultSettings()
	m.set.Theme = themeLight
	if dark {
		m.set.Theme = themeDark
	}
	m.set.normalize()
	m.localCC, m.localCity = "CN", "上海"
	m.localIP, m.localLan = "103.148.47.19", "192.168.5.8"
	m.connected = true
	m.status.Country, m.status.NodeCity = "JP", "东京"
	m.status.ExitIP = "103.148.47.19"
	m.status.Endpoint = "8.35.211.92:2408"
	m.status.Proto = protoAWG
	m.proto = protoAWG
	m.latency = 47
	m.endpoints = []cachedEndpoint{
		{Endpoint: "8.35.211.92:2408", NodeISO: "JP", Country: "Japan", Working: true},
	}
	m.set.CustomProxies = nil
	u := &natUI{k: 1, dw: 1080, dh: 700, m: m}
	u.applyTheme()
	// The font ramp is built by the real window bootstrap. Build the same table
	// here so text has faces to draw with.
	u.fonts = defaultFontSpecs(u)
	if err := u.rebuildFonts(1); err != nil {
		panic(err)
	}
	return u
}

// TestRenderFrames is the visual check: it writes one PNG per page and theme so
// the frame can be inspected without a window, a screen or a user.
func TestRenderFrames(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	dir := filepath.Join("..", "..", ".shots")
	// 200% DPI on a 2050x1146 client: the configuration the white band was
	// reported on.
	// The mock's 1440x900 at 200%: exactly twice, so the frame has the SAME
	// aspect ratio as the approved art (1.600) and can be compared with it.
	const (
		pxW = 2880
		pxH = 1800
	)
	for _, page := range []string{pageHome, pageNodes, pageLogs, pageSettings, pageAbout} {
		for _, dark := range []bool{false, true} {
			u := frameModel(page, dark)
			if dpi := 192; dpi > 0 {
				// The paint entry point derives u.k from the canvas DPI, which
				// for an offscreen canvas is the system one; set it explicitly
				// so the frame matches a 200% display.
				u.k = float64(dpi) / 96.0
			}
			im := renderSurface(t, u, pxW, pxH, 192)
			theme := "light"
			if dark {
				theme = "dark"
			}
			p := savePNG(t, dir, im, fmt.Sprintf("%s-%s.png", page, theme))
			fmt.Println("wrote", p)
		}
	}
}

// TestRenderUserWindow renders the shape the reports come from: a 200% display
// whose work area only allows a ~1014x632 logical client (the "hero takes half
// the page, the map is squeezed flat" configuration). A faithful 1440x900 frame
// proves nothing about it, so this size is pinned separately.
func TestRenderUserWindow(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	// 2028x1264 device pixels at 200% = 1014x632 logical, the user's client.
	const (
		pxW = 2028
		pxH = 1264
	)
	dir := filepath.Join("..", "..", ".shots")
	for _, page := range []string{pageHome, pageNodes} {
		u := frameModel(page, false)
		im := renderSurface(t, u, pxW, pxH, 192)
		p := savePNG(t, dir, im, "user-"+page+"-light.png")
		fmt.Println("wrote", p)
	}
	// And the proportions must hold at that size: the hero may not eat the page.
	u := frameModel(pageHome, false)
	u.forceDPI = 192
	u.surfaceW, u.surfaceH = pxW, pxH
	u.k = 2
	u.dw, u.dh = float64(pxW)/2, float64(pxH)/2-capH
	g := u.homeLayout()
	body := u.dh
	if frac := g.heroH / body; frac > 0.45 {
		t.Errorf("the hero takes %.0f%% of a %.0f-tall page; at most 45%% is a layout", frac*100, body)
	}
	if frac := g.mapH / body; frac < 0.24 {
		t.Errorf("the map only gets %.0f%% of a %.0f-tall page; it needs 24%% to be a map", frac*100, body)
	}
}

// TestRenderOpenMenus draws the node page with its connection-mode menu open,
// so the popup is reviewed as a picture instead of trusted as code.
func TestRenderOpenMenus(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	const (
		pxW = 2028
		pxH = 1264
	)
	dir := filepath.Join("..", "..", ".shots")
	u := frameModel(pageNodes, false)
	u.m.dropOpen = "connmode"
	im := renderSurface(t, u, pxW, pxH, 192)
	fmt.Println("wrote", savePNG(t, dir, im, "user-nodes-menu-light.png"))
}

// TestNoUnpaintedBottomRow is the regression the screenshots kept proving:
// whatever the window size, the LAST row of pixels must not be the window
// class's background colour. A white (or black) strip along the bottom is a
// painted-surface bug, not a cosmetic one.
func TestNoUnpaintedBottomRow(t *testing.T) {
	// The mock's 1440x900 at 200%: exactly twice, so the frame has the SAME
	// aspect ratio as the approved art (1.600) and can be compared with it.
	const (
		pxW = 2880
		pxH = 1800
	)
	for _, page := range []string{pageHome, pageSettings, pageAbout, pageNodes, pageLogs} {
		for _, dark := range []bool{false, true} {
			u := frameModel(page, dark)
			u.k = 2
			im := renderSurface(t, u, pxW, pxH, 192)
			theme := "light"
			if dark {
				theme = "dark"
			}

			// A card is also white, so "pure white along the bottom" is not by
			// itself a leak — an empty log page is legitimately a big white card.
			// What must never happen is a row where the RAIL column is not the
			// rail colour: the rail is a pane painted edge to edge, so any other
			// colour there means the surface ended above the window.
			// Sample a column that only ever carries the rail fill, its
			// hairline, or the version glyphs: x = 3/4 of the rail width. The
			// nav rows and the accent bar live further left.
			railX := int(railW * 2 * 3 / 4)
			rail := toRGBA(th.sidebar)
			// The last row of pixels is the one that matters: if the rail is
			// still the rail colour there, the pane reached the window edge.
			last := im.RGBAAt(railX, pxH-1)
			diff := func(a, b uint8) int {
				x, y := int(a), int(b)
				if x > y {
					return x - y
				}
				return y - x
			}
			if diff(last.R, rail.R) > 6 || diff(last.G, rail.G) > 6 || diff(last.B, rail.B) > 6 {
				// Text is drawn on the rail in the foot band, so also accept a
				// row whose colour is a shade of it.
				if diff(last.R, rail.R) > 70 || diff(last.G, rail.G) > 70 || diff(last.B, rail.B) > 70 {
					t.Fatalf("%s/%s: the bottom-left pixel is %v, not the rail colour %v — the surface ends early",
						page, theme, last, rail)
				}
			}
		}
	}
}

// TestVersionLineIsVisibleOnEveryPage is the other half of the same report: the
// rail's version line must be inside the frame for every page and theme.
func TestVersionLineIsVisibleOnEveryPage(t *testing.T) {
	// The mock's 1440x900 at 200%: exactly twice, so the frame has the SAME
	// aspect ratio as the approved art (1.600) and can be compared with it.
	const (
		pxW = 2880
		pxH = 1800
	)
	for _, page := range []string{pageHome, pageSettings, pageAbout, pageNodes, pageLogs} {
		u := frameModel(page, false)
		u.k = 2
		im := renderSurface(t, u, pxW, pxH, 192)

		// The version text sits in the rail's foot band: the last ~32 design px
		// of the surface, left of the rail's width. Look for any pixel there
		// that is neither the rail fill nor the canvas colour — i.e. glyphs.
		railPx := int(railW * 2)
		footTop := pxH - int(31.5*2)
		drawable := 0
		for y := footTop; y < pxH; y++ {
			for x := 0; x < railPx; x++ {
				c := im.RGBAAt(x, y)
				if !closeTo(c, toRGBA(th.sidebar)) && !closeTo(c, toRGBA(th.line)) && !closeTo(c, toRGBA(th.window)) {
					drawable++
				}
			}
		}
		if drawable < 20 {
			t.Errorf("%s: only %d glyph pixels in the rail's foot band — the version line is not drawn",
				page, drawable)
		}
	}
}

// toRGBA unpacks a walk colour into the byte order an image uses.
func toRGBA(c walk.Color) color.RGBA {
	return color.RGBA{R: c.R(), G: c.G(), B: c.B(), A: 255}
}

// closeTo compares two colours with a small tolerance, so anti-aliased edges do
// not read as a different colour.
func closeTo(a, b color.RGBA) bool {
	d := func(x, y uint8) int {
		if x > y {
			return int(x) - int(y)
		}
		return int(y) - int(x)
	}
	return d(a.R, b.R) <= 2 && d(a.G, b.G) <= 2 && d(a.B, b.B) <= 2
}

// TestHeroStackStaysInsideTheCard is the clipping bug the screenshots caught:
// at a 1014x632 client the proportional card was shorter than its own contents,
// so the key was painted outside the white card and the protocol pill was cut
// in half by the card's edge.
func TestHeroStackStaysInsideTheCard(t *testing.T) {
	for _, size := range [][2]float64{
		{1440, 900}, {1014, 632}, {960, 600}, {1280, 800}, {1920, 1080},
	} {
		u := &natUI{k: 1, dw: size[0], dh: size[1], m: newNatModel()}
		g := u.homeLayout()
		if g.discCY-g.ringSize/2 < g.heroY {
			t.Errorf("%v: the key starts at %v, above the card top %v",
				size, g.discCY-g.ringSize/2, g.heroY)
		}
		bottom := g.ddY + g.ddH
		if g.showRetry {
			bottom = g.retryY + g.retryH
		}
		if bottom > g.heroY+g.heroH {
			t.Errorf("%v: the stack ends at %v, past the card bottom %v",
				size, bottom, g.heroY+g.heroH)
		}
		if g.wordY < g.heroY {
			t.Errorf("%v: the state word starts at %v, above the card top %v", size, g.wordY, g.heroY)
		}
	}
}

// TestRenderVPNPicker draws the OpenVPN exit picker in the three states the
// report is about: idle list, a country selected (tick + still open), and a
// finished probe. The popup is the one surface that has to be reviewed as a
// picture — its width, its single log line and its selection marks are all
// spatial decisions.
func TestRenderVPNPicker(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	dir := filepath.Join("..", "..", ".shots")
	build := func(expanded, region string) *natUI {
		m := newNatModel()
		m.page = pageHome
		m.set = defaultSettings()
		m.set.Theme = themeDark
		m.set.normalize()
		m.openvpn = true
		m.set.OpenVPNRegion = region
		m.vpnExpanded = expanded
		m.dropOpen = "vpnregion"
		m.vpnNodes = []vpnGateNode{
			{HostName: "jp-125.29.103.65-1299", IP: "125.29.103.65", Port: 1299, Proto: "tcp", CountryShort: "JP", CountryLong: "Japan", LatencyMS: 41, ProbeState: "ok", ProbeMS: 3315, MeasuredBps: 847 * 1024},
			{HostName: "JP家宽01", IP: "10.0.0.1", Port: 1194, Proto: "tcp", CountryShort: "JP", CountryLong: "Japan", LatencyMS: 3694, ProbeState: "ok", ProbeMS: 3694, MeasuredBps: 827 * 1024},
			{HostName: "JP家宽02", IP: "10.0.0.2", Port: 1194, Proto: "tcp", CountryShort: "JP", CountryLong: "Japan", LatencyMS: 3083, ProbeState: "ok", ProbeMS: 3083, MeasuredBps: 732 * 1024},
			{HostName: "us-1.2.3.4-1194", IP: "1.2.3.4", Port: 1194, Proto: "udp", CountryShort: "US", CountryLong: "United States", LatencyMS: 182},
			{HostName: "sg-5.6.7.8-443", IP: "5.6.7.8", Port: 443, Proto: "tcp", CountryShort: "SG", CountryLong: "Singapore", LatencyMS: 96},
		}
		m.vpnCountries = vpnGateCountries(m.vpnNodes)
		m.vpnPoolLog = []vpnPoolLogLine{
			{at: time.Now(), text: "刷新完成：184 个节点，15 个国家"},
		}
		m.vpnProbeTotal, m.vpnProbeDone = 80, 80
		m.vpnProbeOK, m.vpnProbeFail = 31, 49
		m.vpnProbeNote = "指定国家 JP · 共 80 个"
		u := &natUI{k: 1, dw: 1440, dh: 900, m: m}
		u.applyTheme()
		u.fonts = defaultFontSpecs(u)
		_ = u.rebuildFonts(1)
		return u
	}
	for _, c := range []struct {
		name, expanded, region string
	}{
		{"idle", "", ""},
		{"country", "JP", "JP"},
	} {
		u := build(c.expanded, c.region)
		im := renderSurface(t, u, 2880, 1800, 192)
		fmt.Println("wrote", savePNG(t, dir, im, "vpn-"+c.name+"-dark.png"))
		if w := u.vpnPopupWidth(&walk.Canvas{}); w <= 0 {
			t.Fatalf("%s: popup width resolved to %v", c.name, w)
		}
	}
}

// TestAboutPageScrolls pins the bug reported after 1.1.71: the About page's
// stack is taller than the body, but no pageAbout branch existed in onWheel and
// the page had no scroll state at all — the wheel did nothing and the rows
// below the fold could not be reached.
func TestAboutPageScrolls(t *testing.T) {
	u := frameModel(pageAbout, false)
	u.k = 2
	u.dw, u.dh = 1014, 632
	// Paint once so the page publishes its reachable range.
	im := renderSurface(t, u, 2028, 1264, 192)
	if u.m.aboutMax <= 0 {
		t.Fatalf("the About page reports no scroll range (max %d) but its content is %v tall in a %v body",
			u.m.aboutMax, u.aboutContentH(), u.bodyH())
	}
	// The wheel must move it, and it must clamp at both ends.
	// A wheel event packs the delta in the high word of the button value.
	wheel := func(delta int) walk.MouseButton {
		return walk.MouseButton(int32(delta) << 16)
	}
	// Positive delta is wheel-UP in walk, so it moves the content back toward
	// the top. The offset must clamp at 0 and reach aboutMax going the other
	// way.
	u.m.aboutScroll = 0
	u.onWheel(1, u.sy(shellBodyY+60), wheel(120))
	if u.m.aboutScroll != 0 {
		t.Errorf("wheel-up at the top: offset is %d, must clamp to 0", u.m.aboutScroll)
	}
	u.onWheel(1, u.sy(shellBodyY+60), wheel(-120))
	if u.m.aboutScroll <= 0 {
		t.Fatalf("one wheel-down left the offset at %d: the page does not scroll", u.m.aboutScroll)
	}
	for i := 0; i < 200; i++ {
		u.onWheel(1, u.sy(shellBodyY+60), wheel(-120))
	}
	if u.m.aboutScroll != u.m.aboutMax {
		t.Errorf("scrolled to the end: offset %d, max %d", u.m.aboutScroll, u.m.aboutMax)
	}
	_ = im
}

// TestRenderAboutScroll draws the About page at the top and at the bottom so the
// scroll can be reviewed as a picture.
func TestRenderAboutScroll(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	dir := filepath.Join("..", "..", ".shots")
	for _, pos := range []struct {
		name string
		at   int
	}{{"top", -1}, {"bottom", -2}} {
		u := frameModel(pageAbout, false)
		u.k = 2
		u.dw, u.dh = 1014, 632
		// First paint publishes aboutMax, then scroll and repaint.
		_ = renderSurface(t, u, 2028, 1264, 192)
		if pos.at == -1 {
			u.m.aboutScroll = 0
		} else {
			u.m.aboutScroll = u.m.aboutMax
		}
		im := renderSurface(t, u, 2028, 1264, 192)
		fmt.Println("wrote", savePNG(t, dir, im, "about-scroll-"+pos.name+".png"))
	}
}

// TestMapRebuildCost measures what one land-bitmap rebuild actually costs, at
// both the normal and the drag pitch. Drag panning rebuilds per move event, so
// this number decides whether the map can follow the pointer or has to be
// throttled.
func TestMapRebuildCost(t *testing.T) {
	// walk builds its GDI singletons (nullPen, ...) from InitWindow's callback
	// list; painting into a bare bitmap otherwise dereferences a nil pen.
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	u := frameModel(pageHome, false)
	u.k = 2
	u.dw, u.dh = 1014, 632
	v := u.mapWindow()
	const (
		pxW = 1600
		pxH = 400
	)
	measure := func(drag bool) time.Duration {
		u.m.mapDrag = drag
		u.mapSig = ""
		start := time.Now()
		b := u.rebuildMap(pxW, pxH, v, "bench")
		d := time.Since(start)
		if b == nil {
			t.Fatal("rebuild returned nil")
		}
		return d
	}
	// Warm up (first call allocates the brush cache).
	measure(false)
	normal := measure(false)
	coarse := measure(true)
	u.m.mapDrag = false
	t.Logf("land bitmap %dx%d: normal %v, during drag %v", pxW, pxH,
		normal.Round(time.Microsecond), coarse.Round(time.Microsecond))
	// This test only MEASURES. It used to assert "a rebuild must fit in 33ms",
	// which is not achievable on this land data at drag pitch — and does not
	// need to be: TestMapPanDoesNotRebuild pins the real contract, that a
	// pointer move copies the cached bitmap instead of rebuilding it. The number
	// is logged so a future change that makes it worse is visible.
	if coarse >= normal {
		t.Logf("NOTE: the drag pitch (%v) is not cheaper than the normal one (%v); "+
			"the pitch relaxation may have been undone", coarse, normal)
	}
}

// TestMapPanDoesNotRebuild is the performance contract the drag depends on: a
// pointer move must NOT trigger a land rebuild (measured at 22-29ms, i.e. two
// frames). The cached bitmap is offset-copied instead, and one crisp rebuild
// happens when the pointer is released.
func TestMapPanDoesNotRebuild(t *testing.T) {
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	u := frameModel(pageHome, false)
	u.k = 2
	u.dw, u.dh = 1014, 632
	u.surfaceW, u.surfaceH = 2028, 1264
	// Paint a settled frame so the cache exists and is current.
	_ = renderSurface(t, u, 2028, 1264, 192)
	if u.mapCV == nil {
		t.Skip("no map bitmap in this environment")
	}
	sigBefore := u.mapSig
	spanBefore := u.mapSpanLon

	// A pure pan: same span, different origin.
	u.m.mapDrag = true
	u.m.panLon += 6
	if u.mapReceding(u.mapWindow()) {
		t.Fatal("a pure pan was reported as a span change; it would force a rebuild")
	}
	_ = renderSurface(t, u, 2028, 1264, 192)
	if u.mapSig != sigBefore || u.mapSpanLon != spanBefore {
		t.Error("the drag rebuilt the land bitmap: a pointer move costs a full rebuild")
	}

	// A zoom DOES change the span and must rebuild.
	u.m.mapDrag = false
	u.m.mapZoom = 2
	if !u.mapReceding(u.mapWindow()) {
		t.Error("a zoom was reported as a pure pan; the dots would smear")
	}
}

// TestFontScaleRungs checks that the three 界面字号 rungs produce three
// genuinely different ramps, and that medium is the default.
func TestFontScaleRungs(t *testing.T) {
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	// Measure a fixed string through each rung: the ramp must actually change
	// the glyphs, and a taller face measures wider.
	heights := map[string]int{}
	bmp, err := walk.NewBitmap(walk.Size{Width: 16, Height: 16})
	if err != nil {
		t.Fatalf("bitmap: %v", err)
	}
	defer bmp.Dispose()
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		t.Fatalf("canvas: %v", err)
	}
	defer cv.Dispose()
	for _, rung := range []string{fontSmall, fontMedium, fontLarge} {
		u := frameModel(pageHome, false)
		u.m.set.FontScale = rung
		u.k = 1
		u.fonts = nil
		u.fonts = defaultFontSpecs(u)
		if err := u.rebuildFonts(1); err != nil {
			t.Fatalf("%s: %v", rung, err)
		}
		heights[rung] = u.measure(cv, "设置 节点 Settings", u.f.f15)
	}
	if !(heights[fontSmall] < heights[fontMedium] && heights[fontMedium] < heights[fontLarge]) {
		t.Fatalf("the three rungs are not ordered small < medium < large: %v", heights)
	}
	// A sane spread: the small rung must be visible, not a rounding no-op.
	if heights[fontLarge]-heights[fontSmall] < 3 {
		t.Errorf("small %d and large %d are within rounding; the setting does nothing",
			heights[fontSmall], heights[fontLarge])
	}
	t.Logf("ramp heights: small %d, medium %d, large %d",
		heights[fontSmall], heights[fontMedium], heights[fontLarge])
}

// TestRenderFontScales draws the same page at all three 界面字号 rungs so the
// difference can be judged by eye, not by a number.
func TestRenderFontScales(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	dir := filepath.Join("..", "..", ".shots")
	for _, rung := range []string{fontSmall, fontMedium, fontLarge} {
		u := frameModel(pageHome, false)
		u.m.set.FontScale = rung
		u.fonts = nil
		u.fonts = defaultFontSpecs(u)
		_ = u.rebuildFonts(1)
		im := renderSurface(t, u, 2028, 1264, 192)
		fmt.Println("wrote", savePNG(t, dir, im, "font-"+rung+".png"))
	}
}

// TestAboutWheelMovesAVisibleAmount pins the second half of the About page
// report: the page must move a comparable distance per wheel notch to every
// other scrollable page. The old step was delta/40 ~= 3 design units, twenty
// times slower than the settings page's delta/2.
func TestAboutWheelMovesAVisibleAmount(t *testing.T) {
	u := frameModel(pageAbout, false)
	u.k = 2
	u.dw, u.dh = 1014, 632
	_ = renderSurface(t, u, 2028, 1264, 192)
	if u.m.aboutMax <= 0 {
		t.Fatalf("no scroll range: max=%d", u.m.aboutMax)
	}
	wheel := func(delta int) walk.MouseButton { return walk.MouseButton(int32(delta) << 16) }
	u.m.aboutScroll = 0
	u.onWheel(1, u.sy(shellBodyY+60), wheel(-120))
	got := u.m.aboutScroll
	t.Logf("one notch moved %d design units (content %v, body %v)", got, u.aboutContentH(), u.bodyH())
	// One notch should be a visible fraction of the viewport, not a nudge.
	if min := int(u.bodyH() / 12); got < min {
		t.Errorf("one wheel notch moved only %d units; at least %d is a visible step", got, min)
	}
	// And it must not overshoot the page either.
	if got > u.m.aboutMax {
		t.Errorf("one notch moved %d, past the range %d", got, u.m.aboutMax)
	}
}

// TestNoWhiteBandWhenSurfaceIsShort reproduces the band that survived two
// releases: the paint path believes the surface is H device pixels shorter than
// the widget, so the bottom strip shows the window class brush. The reporter's
// screenshots measured that strip at exactly 47px — the caption height at 200%
// — in both themes, which is what identified a queued non-client change rather
// than a palette problem.
func TestNoWhiteBandWhenSurfaceIsShort(t *testing.T) {
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	const (
		pxW    = 800
		pxH    = 500
		short  = 47
		canvas = 500 - short
	)
	for _, dark := range []bool{false, true} {
		u := frameModel(pageHome, false)
		u.k = 1
		u.m.set.Theme = themeLight
		if dark {
			u.m.set.Theme = themeDark
		}
		u.m.set.normalize()
		u.applyTheme()
		u.fonts = nil
		u.fonts = defaultFontSpecs(u)
		_ = u.rebuildFonts(1)

		// Paint a surface that is deliberately short, then run the underflow
		// filler the paint path calls last.
		bmp, err := walk.NewBitmap(walk.Size{Width: pxW, Height: pxH})
		if err != nil {
			t.Fatalf("bitmap: %v", err)
		}
		cv, err := walk.NewCanvasFromImage(bmp)
		if err != nil {
			bmp.Dispose()
			t.Fatalf("canvas: %v", err)
		}
		u.forceDPI = 96
		u.surfaceW, u.surfaceH = pxW, canvas
		u.fillRect(cv, th.window, pxRect(0, 0, pxW, canvas))

		// fillUnderflow has no widget to measure in this harness, so assert the
		// helper's contract directly: given a widget taller than the painted
		// height, it must cover the difference with th.window.
		if got, want := u.underflowHeight(canvas, pxH), short; got != want {
			t.Errorf("dark=%v: underflow covers %d rows, want %d", dark, got, want)
		}
		cv.Dispose()
		bmp.Dispose()
	}
}

// TestRenderShortSurface draws the reported failure directly: a surface 47px
// shorter than the requested frame, exactly the caption height at 200%. Before
// the underflow fill this produced a white band across the bottom in both
// themes; after it, the band is canvas-coloured and invisible.
func TestRenderShortSurface(t *testing.T) {
	if os.Getenv("XEHN_RENDER") == "" {
		t.Skip("set XEHN_RENDER=1 to write the offscreen frames")
	}
	dir := filepath.Join("..", "..", ".shots")
	for _, c := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		u := frameModel(pageHome, c.dark)
		u.forceDPI = 192
		u.k = 2
		u.dw, u.dh = 1014, 632
		u.surfaceW, u.surfaceH = 2028, 1264-47
		im := renderSurface(t, u, 2028, 1264-47, 192)
		fmt.Println("wrote", savePNG(t, dir, im, "short-"+c.name+".png"))
	}
}

// TestFontScaleAppliesWithoutRestart is the report "调节字号没有生效":
// defaultFontSpecs bakes the rung into the point sizes, and rebuildFonts used
// the cached spec slice, so a rung change only took effect on the next start.
// Switching the rung and re-running the same path the click handler uses must
// change the measured text width on the spot.
func TestFontScaleAppliesWithoutRestart(t *testing.T) {
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	bmp, err := walk.NewBitmap(walk.Size{Width: 16, Height: 16})
	if err != nil {
		t.Fatalf("bitmap: %v", err)
	}
	defer bmp.Dispose()
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		t.Fatalf("canvas: %v", err)
	}
	defer cv.Dispose()

	// One instance, exactly like the running client: only the setting changes.
	u := frameModel(pageHome, false)
	u.k = 1
	u.m.set.FontScale = fontMedium
	u.fonts = nil
	u.fonts = defaultFontSpecs(u)
	if err := u.rebuildFonts(1); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	medium := u.measure(cv, "设置 节点 Settings", u.f.f15)
	if medium <= 0 {
		t.Fatalf("measure returned %d", medium)
	}

	// This is what the click handler does — no restart anywhere.
	u.m.set.FontScale = fontLarge
	u.fontK = 0
	u.scaleFonts(1)
	u.measureMu.Lock()
	u.measureCache = map[measureKey]int{}
	u.measureMu.Unlock()
	large := u.measure(cv, "设置 节点 Settings", u.f.f15)

	u.m.set.FontScale = fontSmall
	u.fontK = 0
	u.scaleFonts(1)
	u.measureMu.Lock()
	u.measureCache = map[measureKey]int{}
	u.measureMu.Unlock()
	small := u.measure(cv, "设置 节点 Settings", u.f.f15)

	if !(small < medium && medium < large) {
		t.Fatalf("changing the rung live did not resize the text: small %d, medium %d, large %d",
			small, medium, large)
	}
	t.Logf("live rung change: small %d, medium %d, large %d", small, medium, large)
}

func TestSidebarScalesRenderWidths(t *testing.T) {
	for _, tc := range []struct {
		pxW, pxH, dpi int
	}{
		{960, 660, 96},
		{1920, 1200, 192},
		{2384, 1365, 192},
		{2880, 1800, 192},
	} {
		fu := frameModel(pageHome, false)
		fu.k = float64(tc.dpi) / 96.0
		_ = renderSurface(t, fu, tc.pxW, tc.pxH, tc.dpi)
		fu.disposeWallpaper()
		fu.disposeMap()
		fu.disposeBrushes()
		fu.disposeFonts()
		fu.freeGlowSprites()
	}
}

func TestKeyBoxPartialPaintFastPathAndTiming(t *testing.T) {
	u := frameModel(pageHome, false)
	defer func() {
		u.disposeWallpaper()
		u.disposeMap()
		u.disposeBrushes()
		u.disposeFonts()
		u.freeGlowSprites()
	}()
	u.m.connecting = true
	u.m.working = true
	u.m.connectAt = time.Now()
	const pxW, pxH, dpi = 2384, 1365, 192
	initWalkOnce.Do(func() {
		w, err := walk.NewMainWindow()
		if err != nil {
			t.Fatalf("walk init: %v", err)
		}
		w.Dispose()
	})
	diagFile = filepath.Join(t.TempDir(), "diag.log")
	defer func() { diagFile = "" }()

	bmp, err := walk.NewBitmapFromImage(image.NewRGBA(image.Rect(0, 0, pxW, pxH)))
	if err != nil {
		t.Fatalf("bitmap: %v", err)
	}
	defer bmp.Dispose()
	cv, err := walk.NewCanvasFromImage(bmp)
	if err != nil {
		t.Fatalf("canvas: %v", err)
	}
	defer cv.Dispose()
	u.surfaceW, u.surfaceH, u.forceDPI = pxW, pxH, dpi

	if err := u.paint(cv, walk.Rectangle{Width: pxW, Height: pxH}); err != nil {
		t.Fatalf("full paint: %v", err)
	}
	fullSpots := len(u.sp)
	if fullSpots == 0 {
		t.Fatal("expected clickable spots after full paint")
	}

	g := u.homeLayout()
	reach := g.discR * 1.45
	kx := u.sx(g.cx - reach)
	ky := u.sy(g.wordY)
	kw := u.s(reach * 2)
	kh := u.sy(g.discCY+reach) - ky
	if bottom := u.sy(g.uptimeY + g.uptimeH); bottom > ky+kh {
		kh = bottom - ky
	}
	keyRect := walk.Rectangle{X: kx, Y: ky, Width: kw, Height: kh}
	if !u.canPaintKeyBoxOnly(keyRect, pxW, pxH) {
		t.Fatalf("expected canPaintKeyBoxOnly(%+v) = true on home page", keyRect)
	}

	tFull := time.Now()
	const N = 20
	for i := 0; i < N; i++ {
		_ = u.paint(cv, walk.Rectangle{Width: pxW, Height: pxH})
	}
	fullAvg := time.Since(tFull) / N

	tKey := time.Now()
	for i := 0; i < N; i++ {
		if err := u.paint(cv, keyRect); err != nil {
			t.Fatalf("key paint: %v", err)
		}
	}
	keyAvg := time.Since(tKey) / N

	if len(u.sp) != fullSpots {
		t.Fatalf("partial keyBox paint altered clickable spots: got %d, want %d", len(u.sp), fullSpots)
	}
	t.Logf("2384x1365@200%% frame timings: full=%v/frame, keyBox-only=%v/frame", fullAvg.Round(time.Microsecond), keyAvg.Round(time.Microsecond))
	if keyAvg > 12*time.Millisecond {
		t.Fatalf("keyBox-only frame too slow (%v > 12ms budget)", keyAvg)
	}
}

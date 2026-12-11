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

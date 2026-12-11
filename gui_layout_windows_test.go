//go:build windows

package main

import (
	"math"
	"strings"
	"testing"
)

// The pages were rewritten against the approved mock (ui-redesign-v2/web/
// s-*.html). These tests pin the properties that are invisible in a screenshot
// but break the page when they regress: the hero stack must fit its card at every
// supported height, the ring key must stay a real target, the map must not claim
// countries it cannot place, and no page may keep a function from the old layout
// that nothing calls.

// TestHomeMatchesTheMockGeometry pins the numbers the approved mock draws at
// 1440x900 scaled onto this client's 1080-wide grid. They drifted once already —
// the hero was sized as a fraction of the window instead of the mock's fixed
// 322, which pushed every line below it down and inflated the ring by 25%.
func TestHomeMatchesTheMockGeometry(t *testing.T) {
	u := &natUI{k: 1, dw: 1440, dh: 900, m: newNatModel()}
	g := u.homeLayout()
	// The mock's own numbers, 1:1 — the grid IS the mock now.
	cases := []struct {
		name string
		got  float64
		want float64
	}{
		// These are ratios of the page, so they land within a pixel or two of
		// the mock's 322 / 88 at 1440x900 rather than exactly on it.
		{"hero height", g.heroH, 322},
		{"info bar height", g.infoH, 88},
		{"ring diameter", g.ringSize, 148}, // capped 148: 170 dominated a short card
		{"protocol pill width", g.ddW, 400},
		{"protocol pill height", g.ddH, 46},
		{"map head height", g.mapHeadH, 46},
		{"gap between cards", g.infoY - (g.heroY + g.heroH), 12},
	}
	for _, c := range cases {
		// Within 6% of the mock: the two vertical blocks are allocated as
		// shares of the live page so the map stays usable, so they track the
		// mock's numbers instead of reproducing them exactly.
		if tol := math.Max(2, c.want*0.06); math.Abs(c.got-c.want) > tol {
			t.Errorf("%s is %v, the mock draws %v (tolerance %v)", c.name, c.got, c.want, tol)
		}
	}
	// The failed state is the mock's 366-tall card, not the idle one plus slack.
	u.m.connFail = true
	if got := u.homeLayout().heroH; math.Abs(got-366) > 22 {
		t.Errorf("failed-state hero height is %v, the mock draws 366", got)
	}
}

// TestHomeHeroStackFitsItsCard checks the vertical budget at the heights the
// window actually takes: the state word, the session line, the ring and the pill
// all have to sit inside the hero card, including in the failed state where the
// retry button adds a row.
func TestHomeHeroStackFitsItsCard(t *testing.T) {
	for _, dh := range []float64{560, 620, 700, 820, 1000} {
		u := &natUI{k: 1, dw: 1080, dh: dh, m: newNatModel()}
		g := u.homeLayout()
		if g.wordY < g.heroY {
			t.Fatalf("dh %v: the state word starts above the card (%v < %v)", dh, g.wordY, g.heroY)
		}
		if g.ringSize < 88 {
			t.Fatalf("dh %v: the ring key is %v across, below the 88px legibility floor", dh, g.ringSize)
		}
		bottom := g.ddY + g.ddH
		if g.showRetry {
			bottom = g.retryY + g.retryH
		}
		if bottom > g.heroY+g.heroH {
			t.Fatalf("dh %v: the hero stack ends at %v, past the card bottom %v", dh, bottom, g.heroY+g.heroH)
		}
		// The ring's own bounds must not reach the pill above it.
		if top := g.discCY - g.ringSize/2; top < g.uptimeY+g.uptimeH {
			t.Fatalf("dh %v: the ring starts at %v, over the session line ending at %v", dh, top, g.uptimeY+g.uptimeH)
		}
		// The info bar and the map card have to stay inside the body.
		if g.infoY < g.heroY+g.heroH {
			t.Fatalf("dh %v: the info bar overlaps the hero card", dh)
		}
		if g.mapY < g.infoY+g.infoH {
			t.Fatalf("dh %v: the map card overlaps the info bar", dh)
		}
		if g.mapY+g.mapH > dh {
			t.Fatalf("dh %v: the map card ends at %v, past the body", dh, g.mapY+g.mapH)
		}
	}
}

// TestHomeFailedStateFitsTheRetryButton pins the one state that adds a control:
// a failed attempt shows 重试 under the pill, and that button must not be pushed
// out of the card by the ring.
func TestHomeFailedStateFitsTheRetryButton(t *testing.T) {
	m := newNatModel()
	m.connFail = true
	m.connFailMsg = "connect failed: tunnel verification failed"
	u := &natUI{k: 1, dw: 1080, dh: 700, m: m}
	g := u.homeLayout()
	if !g.showRetry {
		t.Fatal("a failed attempt must offer 重试")
	}
	if g.retryY+g.retryH > g.heroY+g.heroH {
		t.Fatalf("the retry button ends at %v, past the card bottom %v", g.retryY+g.retryH, g.heroY+g.heroH)
	}
}

// TestRingFractionMatchesTheMock pins the arc lengths the mock draws, as a
// fraction of the circle. The numbers are the mock's dash lengths over its 392
// circumference; a wrong fraction shows a progress the client does not have.
func TestRingFractionMatchesTheMock(t *testing.T) {
	u := &natUI{m: newNatModel()}
	cases := []struct {
		name                          string
		connected, connecting, discon, failed bool
		want                          float64
	}{
		{"idle", false, false, false, false, 0},
		{"connected", true, false, false, false, 1},
		{"failed", false, false, false, true, 0},
		{"disconnecting", false, false, true, false, 0.30},
	}
	for _, c := range cases {
		got, _ := u.ringFraction(0, c.connected, c.connecting, c.discon, c.failed)
		if math.Abs(got-c.want) > 0.001 {
			t.Errorf("%s: arc is %v of the circle, want %v", c.name, got, c.want)
		}
	}
	// Connecting animates by TRAVELLING, not by changing length: a fixed sweep
	// at constant speed. A length that breathes reads as rocking back and forth.
	a, sa := u.ringFraction(0.0, false, true, false, false)
	b, sb := u.ringFraction(0.4, false, true, false, false)
	if a != b {
		t.Errorf("the connecting arc changes length (%v vs %v); it must stay fixed", a, b)
	}
	if sa == sb {
		t.Errorf("the connecting arc does not travel (start %v at both moments)", sa)
	}
	if a < 0.15 || a > 0.62 {
		t.Errorf("the connecting arc covers %v, outside the mock's 15%%-62%% sweep", a)
	}
}

// TestMapOnlyPlotsKnownCountries pins the honesty rule: a node whose country has
// no coordinates gets no marker, and every country that does have coordinates is
// a real two-letter code.
// TestMapFocusFollowsTheSession pins the one thing that makes the map worth
// drawing: connecting must move it. Before a tunnel the map frames the machine's
// own country; once the exit is abroad it frames the exit. A map that never
// moves is a picture.
func TestMapFocusFollowsTheSession(t *testing.T) {
	m := newNatModel()
	m.localCC = "CN"
	u := &natUI{k: 1, dw: 1080, dh: 700, m: m}

	lonCN, latCN := u.mapFocus()
	if lonCN < 90 || lonCN > 130 {
		t.Fatalf("idle focus is at lon %v, not the machine's own country", lonCN)
	}

	// A live session in Japan must move the frame to Japan, not leave it in CN.
	m.connected = true
	m.status.Country = "JP"
	lonJP, latJP := u.mapFocus()
	if lonJP < 130 || lonJP > 150 {
		t.Fatalf("connected focus is at lon %v, not the exit country", lonJP)
	}
	if lonJP == lonCN && latJP == latCN {
		t.Fatal("the map did not move when the exit changed country")
	}
	// The projection window must actually contain the focus, or the marker is
	// painted outside the card.
	v := u.mapWindow()
	if lonJP < v.lon0 || lonJP > v.lon1 || latJP < v.lat0 || latJP > v.lat1 {
		t.Fatalf("the focus (%v,%v) is outside its own map window %+v", lonJP, latJP, v)
	}
	// 定位 switches to the whole world, which must contain any focus.
	m.mapWorld = true
	if w := u.mapWindow(); w.lon1-w.lon0 < 350 {
		t.Fatalf("world view spans only %v degrees", w.lon1-w.lon0)
	}
}

func TestMapOnlyPlotsKnownCountries(t *testing.T) {
	if _, _, ok := countryLonLat("ZZ"); ok {
		t.Error("an unknown country must not resolve to a position")
	}
	if _, _, ok := countryLonLat(""); ok {
		t.Error("an empty country must not resolve to a position")
	}
	for cc, p := range countryPoints {
		if len(cc) != 2 || cc != strings.ToUpper(cc) {
			t.Errorf("%q is not an upper-case ISO alpha-2 code", cc)
		}
		if p.lon < -180 || p.lon > 180 {
			t.Errorf("%s: longitude %v is off the map", cc, p.lon)
		}
		if p.lat > 84 || p.lat < -58 {
			// The map's own projection window, not the globe's.
			t.Errorf("%s: latitude %v falls outside the map's 84..-58 window", cc, p.lat)
		}
	}
	// The marker must sit on or near land. The land mask is the mock's coarse
	// coastline (it is drawn as a 7px dot matrix), so a coastal capital can be a
	// degree or two offshore; what must not happen is a marker in the middle of
	// an ocean, which is what a wrong sign or a swapped lon/lat produces.
	for cc, p := range countryPoints {
		if onLand(p.lon, p.lat) || nearLand(p.lon, p.lat, 4) {
			continue
		}
		t.Errorf("%s (%v,%v) is nowhere near any land polygon", cc, p.lon, p.lat)
	}
}

// TestLandPolygonsAreClosedAndPlausible guards the dot matrix's mask: a polygon
// with a vertex outside the projection window would paint a stripe across the map.
func TestLandPolygonsAreClosedAndPlausible(t *testing.T) {
	if len(landPolys) < 8 {
		t.Fatalf("only %d land polygons: the map would show a fragment of the world", len(landPolys))
	}
	for i, poly := range landPolys {
		if len(poly) < 4 {
			t.Errorf("polygon %d has %d vertices", i, len(poly))
		}
		for _, p := range poly {
			if p.lon < -180 || p.lon > 180 || p.lat < -58 || p.lat > 84 {
				t.Errorf("polygon %d has a vertex at (%v,%v) outside the map window", i, p.lon, p.lat)
			}
		}
	}
	// Sanity: a few points that must and must not be land.
	for _, c := range []struct {
		lon, lat float64
		land     bool
		what     string
	}{
		{2, 47, true, "France"},
		{10, 51, true, "Germany"},
		{-100, 40, true, "the US midwest"},
		{138, 37, true, "Japan"},
		{-140, 0, false, "the Pacific"},
		{-25, 10, false, "the Atlantic"},
		{-160, -30, false, "the South Pacific"},
	} {
		if got := onLand(c.lon, c.lat); got != c.land {
			t.Errorf("onLand(%v,%v) = %v, want %v (%s)", c.lon, c.lat, got, c.land, c.what)
		}
	}
}

// TestNodeRegionBucketsMatchTheChips keeps the filter chips and the classifier in
// step: every bucket a chip offers must be reachable, and a country in no bucket
// must only appear under 全部.
func TestNodeRegionBucketsMatchTheChips(t *testing.T) {
	seen := map[string]bool{}
	for cc := range countryPoints {
		if r := nodeRegionOf(cc); r != "" {
			seen[r] = true
		}
	}
	for _, chip := range nodeRegions {
		if chip.id == "all" {
			continue
		}
		if !seen[chip.id] {
			t.Errorf("chip %q (%s) matches no country: pressing it shows an empty list", chip.id, chip.label)
		}
	}
	// A country with no coordinates belongs to no bucket.
	if got := nodeRegionOf("ZZ"); got != "" {
		t.Errorf("an unknown country landed in bucket %q", got)
	}
}

// TestNodeColumnsFillTheCard checks the column arithmetic: the fixed wells plus
// the five data columns must add up to the card's inner width, at every window
// size, or a column drifts under its own caption.
func TestNodeColumnsFillTheCard(t *testing.T) {
	for _, w := range []float64{560, 700, 858, 1200, 1600} {
		c := nodeColsFor(w)
		sum := c.flag + c.name + c.region + c.ip + c.delay + c.load + c.pin
		if math.Abs(sum-w) > 0.001 {
			t.Errorf("width %v: columns sum to %v", w, sum)
		}
		for name, v := range map[string]float64{
			"name": c.name, "region": c.region, "ip": c.ip, "delay": c.delay, "load": c.load,
		} {
			if v <= 0 {
				t.Errorf("width %v: the %s column collapsed to %v", w, name, v)
			}
		}
	}
}

// TestOldLayoutPaintersAreGone pins the rewrite: the v5 hexagon key, the traffic
// chart, the three-tile info row and the two-card mode page must not come back
// alongside the new ones — two painters for one page is how a page ends up with
// both layouts drawn on top of each other.
func TestOldLayoutPaintersAreGone(t *testing.T) {
	home := readSource(t, "gui_page_home_windows.go")
	for _, dead := range []string{
		"hexDesign", "hexFillGrad", "hexStroke", "hexScan", "hexBracket",
		"paintTrafficCard", "paintTrafficChart", "paintInfoCard", "paintHomeHints",
	} {
		if strings.Contains(home, dead) {
			t.Errorf("gui_page_home_windows.go still references %s: the old layout is back", dead)
		}
	}
	nodes := readSource(t, "gui_page_nodes_windows.go")
	for _, dead := range []string{"paintModeConnCard", "paintModeNodeCard", "paintModeFilterRow"} {
		if strings.Contains(nodes, dead) {
			t.Errorf("gui_page_nodes_windows.go still references %s", dead)
		}
	}
	shell := readSource(t, "gui_shell_windows.go")
	if strings.Contains(shell, "paintAppearancePills") {
		t.Error("the theme/language pills are back on the home page: both moved into the settings page")
	}
}

// TestThemeAndLanguageHaveEntries pins the two settings that had no other home
// once the home page's pills were removed. Losing either one silently removes the
// feature, because nothing else opens those popups.
func TestThemeAndLanguageHaveEntries(t *testing.T) {
	src := readSource(t, "gui_page_settings_windows.go")
	for _, want := range []string{`id: "drop:theme"`, `id: "drop:lang"`, `return "theme", true`, `return "lang", true`} {
		if !strings.Contains(src, want) {
			t.Errorf("the settings page no longer offers %s", want)
		}
	}
	if !strings.Contains(readSource(t, "gui_page_home_windows.go"), `case "theme":`) {
		t.Error("the theme popup is never painted: dropdownOf returns it but nothing draws it")
	}
}

// TestSidebarFootIsInsideTheWindow pins the two symptoms that always appear
// together: the version line falls off the bottom AND a white band shows under
// the page. Both were one bug — the painted surface was shorter than the window
// because the caption strip runs after Show() and never re-fits the widget.
func TestSidebarFootIsInsideTheWindow(t *testing.T) {
	for _, pxH := range []int{700, 734, 1146, 1278, 1400} {
		u := &natUI{k: 1, dw: 1080, m: newNatModel()}
		u.surfaceH = pxH
		u.dh = float64(pxH) - capH
		fullH := float64(u.surfacePxH()) / u.k
		footH := 31.5
		footY := fullH - footH
		// The foot band must be fully inside the surface it is drawn on.
		if footY < 0 || footY+footH > fullH+0.01 {
			t.Fatalf("surface %dpx: the version line sits at %v..%v, outside 0..%v",
				pxH, footY, footY+footH, fullH)
		}
		// And it must be BELOW the whole nav column, or it overlaps 关于.
		navBottom := 15.0 + 57.0 + 4 + 16 + 10 + 5*(navRowH+navRowGap)
		if footY < navBottom && fullH > navBottom+40 {
			t.Fatalf("surface %dpx: the version line at %v overlaps the nav (ends %v)",
				pxH, footY, navBottom)
		}
	}
}

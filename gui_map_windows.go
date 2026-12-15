//go:build windows

package main

import "math"

// World map data for the home page's node panel. Two tables:
//
//   - landPolys are coarse continent outlines in lon/lat, transcribed from the
//     approved mock. They are deliberately crude: the panel draws them as a dot
//     matrix at a 7px pitch, where a coastline is a row of dots and a faithful
//     outline would be invisible.
//   - countryLonLat is where a country's node marker goes. Every code the
//     client's own region tables know is here, so a node can be plotted without
//     a geolocation lookup.
//
// Both are static data; nothing here touches the network.

// lonLatPoint is one vertex of a land polygon.
type lonLatPoint struct{ lon, lat float64 }

// landPolys is the dot matrix's land mask: North America, Greenland, South
// America, Africa, Eurasia, Arabia, Australia, Indonesia, Japan, the British
// Isles, the Philippines, Iceland, New Zealand and Madagascar.
var landPolys = [][]lonLatPoint{
	{ // North America
		{-168, 65}, {-160, 71}, {-140, 70}, {-125, 70}, {-110, 68}, {-95, 70},
		{-85, 73}, {-75, 68}, {-65, 60}, {-55, 52}, {-60, 47}, {-70, 45},
		{-75, 38}, {-81, 31}, {-80, 25}, {-84, 30}, {-90, 29}, {-97, 26},
		{-105, 20}, {-110, 23}, {-114, 28}, {-117, 32}, {-124, 40}, {-128, 50},
		{-135, 58}, {-150, 60}, {-165, 60},
	},
	{ // Greenland
		{-45, 60}, {-52, 66}, {-58, 72}, {-50, 80}, {-30, 83}, {-20, 78},
		{-22, 70}, {-35, 63},
	},
	{ // South America
		{-81, 8}, {-75, 10}, {-60, 10}, {-52, 5}, {-50, 0}, {-44, -3},
		{-35, -6}, {-38, -13}, {-42, -23}, {-48, -26}, {-53, -34}, {-58, -38},
		{-62, -41}, {-65, -45}, {-68, -52}, {-73, -54}, {-75, -48}, {-73, -40},
		{-71, -30}, {-70, -20}, {-75, -15}, {-78, -8}, {-80, -2}, {-79, 3},
	},
	{ // Africa
		{-17, 15}, {-16, 21}, {-10, 28}, {0, 32}, {10, 34}, {20, 32},
		{32, 31}, {34, 28}, {38, 22}, {43, 12}, {51, 12}, {48, 5},
		{41, -2}, {40, -10}, {35, -20}, {32, -26}, {28, -32}, {22, -34},
		{18, -34}, {15, -28}, {12, -18}, {9, -1}, {9, 5}, {3, 6},
		{-8, 5}, {-13, 9},
	},
	{ // Eurasia
		{-10, 37}, {-9, 43}, {0, 49}, {2, 51}, {8, 54}, {5, 58},
		{10, 64}, {18, 70}, {28, 71}, {40, 68}, {60, 70}, {80, 74},
		{100, 77}, {140, 73}, {160, 70}, {170, 66}, {180, 65}, {170, 60},
		{160, 58}, {155, 50}, {140, 45}, {130, 42}, {128, 35}, {122, 31},
		{120, 25}, {110, 21}, {105, 10}, {100, 5}, {98, 8}, {95, 16},
		{92, 21}, {90, 22}, {80, 15}, {77, 8}, {73, 17}, {68, 24},
		{62, 25}, {57, 22}, {52, 28}, {48, 30}, {43, 37}, {36, 36},
		{30, 37}, {23, 37}, {15, 38}, {12, 45}, {3, 43}, {-2, 36},
	},
	{ // Arabian peninsula
		{35, 30}, {48, 30}, {56, 26}, {58, 22}, {52, 15}, {44, 12},
		{40, 17}, {35, 25},
	},
	{ // Australia
		{113, -22}, {114, -28}, {118, -34}, {126, -32}, {132, -32}, {138, -35},
		{145, -38}, {150, -37}, {153, -28}, {146, -19}, {142, -11}, {136, -12},
		{130, -11}, {125, -14}, {122, -17},
	},
	{ // Indonesia
		{95, 5}, {100, 1}, {106, -6}, {115, -8}, {120, -9}, {130, -8},
		{140, -8}, {141, -2}, {133, 0}, {120, 0}, {110, 2}, {100, 4},
	},
	{ // Japan
		{130, 31}, {134, 33}, {138, 36}, {141, 40}, {145, 44}, {145, 45},
		{141, 42}, {137, 38}, {133, 34}, {130, 32},
	},
	{ // British Isles
		{-10, 51.5}, {-11, 53.5}, {-10, 55}, {-6, 58.5}, {-2, 58}, {-1.5, 54},
		{1, 52.5}, {0, 51}, {-4, 50}, {-8, 51},
	},
	{ // Philippines
		{119.5, 10.5}, {122, 8.5}, {126, 7}, {126.5, 11}, {124, 13.5},
		{122, 14}, {120.5, 18}, {119.5, 16},
	},
	{ // Iceland
		{-24, 63}, {-22, 66}, {-16, 66}, {-13, 64}, {-18, 62},
	},
	{ // New Zealand
		{167, -44}, {174, -41}, {178, -38}, {174, -36}, {168, -42},
	},
	{ // Madagascar
		{44, -16}, {50, -15}, {50, -25}, {45, -25},
	},
}

type lonLatBox struct {
	minLon, maxLon float64
	minLat, maxLat float64
}

var landPolyBounds = func() []lonLatBox {
	out := make([]lonLatBox, len(landPolys))
	for i, poly := range landPolys {
		if len(poly) == 0 {
			continue
		}
		b := lonLatBox{
			minLon: poly[0].lon, maxLon: poly[0].lon,
			minLat: poly[0].lat, maxLat: poly[0].lat,
		}
		for _, pt := range poly[1:] {
			if pt.lon < b.minLon {
				b.minLon = pt.lon
			} else if pt.lon > b.maxLon {
				b.maxLon = pt.lon
			}
			if pt.lat < b.minLat {
				b.minLat = pt.lat
			} else if pt.lat > b.maxLat {
				b.maxLat = pt.lat
			}
		}
		out[i] = b
	}
	return out
}()

// onLand reports whether a lon/lat point falls inside any land polygon.
//
// A plain even-odd crossing test: the polygons never overlap, so there is no
// winding to resolve, and the whole thing only runs when the map bitmap is
// rebuilt (on resize or a theme change), not per frame.
func onLand(lon, lat float64) bool {
	for idx, poly := range landPolys {
		b := landPolyBounds[idx]
		if lon < b.minLon || lon > b.maxLon || lat < b.minLat || lat > b.maxLat {
			continue
		}
		inside := false
		for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
			yi, yj := poly[i].lat, poly[j].lat
			if (yi > lat) == (yj > lat) {
				continue
			}
			xi, xj := poly[i].lon, poly[j].lon
			if lon < (xj-xi)*(lat-yi)/(yj-yi)+xi {
				inside = !inside
			}
		}
		if inside {
			return true
		}
	}
	return false
}

// countryLonLat places a country's node marker. Values are the country's
// population/connectivity centre rather than its capital, so a cluster of
// European nodes spreads across the continent instead of stacking on one point.
var countryPoints = map[string]lonLatPoint{
	// Asia-Pacific
	"JP": {139.7, 35.7}, "KR": {127.8, 36.5}, "CN": {104.2, 35.9},
	"HK": {114.2, 22.3}, "MO": {113.5, 22.2}, "TW": {121.0, 23.7},
	"SG": {103.8, 1.35}, "MY": {102.0, 4.2}, "TH": {100.9, 15.9},
	"VN": {108.3, 14.1}, "PH": {121.8, 12.9}, "ID": {113.9, -0.8},
	"IN": {78.9, 20.6}, "PK": {69.3, 30.4}, "BD": {90.4, 23.7},
	"LK": {80.8, 7.9}, "NP": {84.1, 28.4}, "MM": {96.0, 21.9},
	"KH": {104.9, 12.6}, "MN": {103.8, 46.9}, "AU": {133.8, -25.3},
	"NZ": {172.0, -41.0},
	// Europe
	"GB": {-1.5, 52.6}, "IE": {-8.0, 53.2}, "FR": {2.4, 46.6},
	"DE": {10.4, 51.2}, "NL": {5.6, 52.2}, "BE": {4.6, 50.6},
	"LU": {6.1, 49.8}, "CH": {8.2, 46.8}, "AT": {14.6, 47.6},
	"IT": {12.6, 42.8}, "ES": {-3.7, 40.3}, "PT": {-8.2, 39.6},
	"SE": {15.6, 62.2}, "NO": {9.0, 61.5}, "DK": {9.5, 56.0},
	"FI": {26.0, 63.5}, "IS": {-19.0, 65.0}, "PL": {19.1, 52.1},
	"CZ": {15.3, 49.8}, "SK": {19.5, 48.7}, "HU": {19.5, 47.2},
	"RO": {25.0, 45.9}, "BG": {25.2, 42.7}, "GR": {22.0, 39.1},
	"HR": {16.4, 45.3}, "SI": {14.9, 46.2}, "RS": {20.8, 44.2},
	"UA": {31.2, 49.0}, "MD": {28.5, 47.2}, "RU": {60.0, 57.0},
	"BY": {28.0, 53.5}, "LT": {23.9, 55.3}, "LV": {24.9, 56.9},
	"EE": {25.8, 58.7}, "KZ": {68.0, 48.0}, "GE": {43.5, 42.0},
	"CY": {33.1, 35.1}, "MT": {14.4, 35.9}, "TR": {35.2, 39.0},
	// Americas
	"US": {-98.5, 39.5}, "CA": {-100.0, 58.0}, "MX": {-102.5, 23.6},
	"BR": {-51.9, -10.8}, "AR": {-63.6, -34.0}, "CL": {-71.0, -35.7},
	"CO": {-74.3, 4.6}, "PE": {-75.0, -9.2},
	// Middle East / Africa
	"AE": {54.4, 24.0}, "QA": {51.2, 25.3}, "KW": {47.6, 29.3},
	"SA": {45.1, 23.9}, "IL": {35.0, 31.5}, "JO": {36.5, 31.2},
	"LB": {35.9, 33.9}, "IQ": {43.7, 33.2}, "IR": {53.7, 32.4},
	"EG": {30.0, 26.8}, "ZA": {24.0, -29.0}, "KE": {37.9, 0.2},
	"NG": {8.7, 9.1}, "MA": {-7.1, 31.8},
}

// nearLand reports whether a point is within tol degrees of any land polygon's
// edge. The mask is deliberately coarse, so a coastal marker can land a degree
// or two offshore; this keeps that from being treated as a misplaced dot.
func nearLand(lon, lat, tol float64) bool {
	for idx, poly := range landPolys {
		b := landPolyBounds[idx]
		if lon < b.minLon-tol || lon > b.maxLon+tol || lat < b.minLat-tol || lat > b.maxLat+tol {
			continue
		}
		for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
			if segDist(lon, lat, poly[j].lon, poly[j].lat, poly[i].lon, poly[i].lat) <= tol {
				return true
			}
		}
	}
	return false
}

// segDist is the distance from a point to a line segment, in degrees. Good
// enough for a tolerance test on a stylised map.
func segDist(px, py, x1, y1, x2, y2 float64) float64 {
	dx, dy := x2-x1, y2-y1
	if dx == 0 && dy == 0 {
		return math.Hypot(px-x1, py-y1)
	}
	t := ((px-x1)*dx + (py-y1)*dy) / (dx*dx + dy*dy)
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return math.Hypot(px-(x1+t*dx), py-(y1+t*dy))
}

// countryLonLat resolves a code to a marker position. Unknown codes simply do
// not get a marker: inventing a position would put a node in the wrong country,
// which is worse than drawing nothing at all.
func countryLonLat(cc string) (lon, lat float64, ok bool) {
	p, ok := countryPoints[cc]
	if !ok {
		return 0, 0, false
	}
	return p.lon, p.lat, true
}

//! Dot-matrix world map, country coordinates and projection.
//!
//! Data and projection are copied 1:1 from the Go client:
//! * `warp-client/gui_map_windows.go` — `landPolys`, `countryPoints`,
//!   `onLand`, `nearLand`, `segDist`, `countryLonLat`.
//! * `warp-client/gui_page_home_windows.go` — `mapWindow` (zoom 1.8 / 2.6 /
//!   3.6, world view `{-180, 180, -58, 84}`, focus country or `(15, 25)`),
//!   `rebuildMap` (7px dot pitch, 1.55px dot radius, `nearLand(…, 1.2)`).

use std::collections::HashMap;

use slint::{Image, Rgba8Pixel, SharedPixelBuffer};

/// One vertex in degrees.
#[derive(Clone, Copy)]
pub struct LonLat {
    pub lon: f32,
    pub lat: f32,
}

const fn ll(lon: f32, lat: f32) -> LonLat {
    LonLat { lon, lat }
}

/// Land polygons: North America, Greenland, South America, Africa, Eurasia,
/// Arabia, Australia, Indonesia, Japan, British Isles, Philippines, Iceland,
/// New Zealand, Madagascar.
const LAND_POLYS: &[&[LonLat]] = &[
    // North America
    &[
        ll(-168.0, 65.0), ll(-160.0, 71.0), ll(-140.0, 70.0), ll(-125.0, 70.0),
        ll(-110.0, 68.0), ll(-95.0, 70.0), ll(-85.0, 73.0), ll(-75.0, 68.0),
        ll(-65.0, 60.0), ll(-55.0, 52.0), ll(-60.0, 47.0), ll(-70.0, 45.0),
        ll(-75.0, 38.0), ll(-81.0, 31.0), ll(-80.0, 25.0), ll(-84.0, 30.0),
        ll(-90.0, 29.0), ll(-97.0, 26.0), ll(-105.0, 20.0), ll(-110.0, 23.0),
        ll(-114.0, 28.0), ll(-117.0, 32.0), ll(-124.0, 40.0), ll(-128.0, 50.0),
        ll(-135.0, 58.0), ll(-150.0, 60.0), ll(-165.0, 60.0),
    ],
    // Greenland
    &[
        ll(-45.0, 60.0), ll(-52.0, 66.0), ll(-58.0, 72.0), ll(-50.0, 80.0),
        ll(-30.0, 83.0), ll(-20.0, 78.0), ll(-22.0, 70.0), ll(-35.0, 63.0),
    ],
    // South America
    &[
        ll(-81.0, 8.0), ll(-75.0, 10.0), ll(-60.0, 10.0), ll(-52.0, 5.0),
        ll(-50.0, 0.0), ll(-44.0, -3.0), ll(-35.0, -6.0), ll(-38.0, -13.0),
        ll(-42.0, -23.0), ll(-48.0, -26.0), ll(-53.0, -34.0), ll(-58.0, -38.0),
        ll(-62.0, -41.0), ll(-65.0, -45.0), ll(-68.0, -52.0), ll(-73.0, -54.0),
        ll(-75.0, -48.0), ll(-73.0, -40.0), ll(-71.0, -30.0), ll(-70.0, -20.0),
        ll(-75.0, -15.0), ll(-78.0, -8.0), ll(-80.0, -2.0), ll(-79.0, 3.0),
    ],
    // Africa
    &[
        ll(-17.0, 15.0), ll(-16.0, 21.0), ll(-10.0, 28.0), ll(0.0, 32.0),
        ll(10.0, 34.0), ll(20.0, 32.0), ll(32.0, 31.0), ll(34.0, 28.0),
        ll(38.0, 22.0), ll(43.0, 12.0), ll(51.0, 12.0), ll(48.0, 5.0),
        ll(41.0, -2.0), ll(40.0, -10.0), ll(35.0, -20.0), ll(32.0, -26.0),
        ll(28.0, -32.0), ll(22.0, -34.0), ll(18.0, -34.0), ll(15.0, -28.0),
        ll(12.0, -18.0), ll(9.0, -1.0), ll(9.0, 5.0), ll(3.0, 6.0),
        ll(-8.0, 5.0), ll(-13.0, 9.0),
    ],
    // Eurasia
    &[
        ll(-10.0, 37.0), ll(-9.0, 43.0), ll(0.0, 49.0), ll(2.0, 51.0),
        ll(8.0, 54.0), ll(5.0, 58.0), ll(10.0, 64.0), ll(18.0, 70.0),
        ll(28.0, 71.0), ll(40.0, 68.0), ll(60.0, 70.0), ll(80.0, 74.0),
        ll(100.0, 77.0), ll(140.0, 73.0), ll(160.0, 70.0), ll(170.0, 66.0),
        ll(180.0, 65.0), ll(170.0, 60.0), ll(160.0, 58.0), ll(155.0, 50.0),
        ll(140.0, 45.0), ll(130.0, 42.0), ll(128.0, 35.0), ll(122.0, 31.0),
        ll(120.0, 25.0), ll(110.0, 21.0), ll(105.0, 10.0), ll(100.0, 5.0),
        ll(98.0, 8.0), ll(95.0, 16.0), ll(92.0, 21.0), ll(90.0, 22.0),
        ll(80.0, 15.0), ll(77.0, 8.0), ll(73.0, 17.0), ll(68.0, 24.0),
        ll(62.0, 25.0), ll(57.0, 22.0), ll(52.0, 28.0), ll(48.0, 30.0),
        ll(43.0, 37.0), ll(36.0, 36.0), ll(30.0, 37.0), ll(23.0, 37.0),
        ll(15.0, 38.0), ll(12.0, 45.0), ll(3.0, 43.0), ll(-2.0, 36.0),
    ],
    // Arabian peninsula
    &[
        ll(35.0, 30.0), ll(48.0, 30.0), ll(56.0, 26.0), ll(58.0, 22.0),
        ll(52.0, 15.0), ll(44.0, 12.0), ll(40.0, 17.0), ll(35.0, 25.0),
    ],
    // Australia
    &[
        ll(113.0, -22.0), ll(114.0, -28.0), ll(118.0, -34.0), ll(126.0, -32.0),
        ll(132.0, -32.0), ll(138.0, -35.0), ll(145.0, -38.0), ll(150.0, -37.0),
        ll(153.0, -28.0), ll(146.0, -19.0), ll(142.0, -11.0), ll(136.0, -12.0),
        ll(130.0, -11.0), ll(125.0, -14.0), ll(122.0, -17.0),
    ],
    // Indonesia
    &[
        ll(95.0, 5.0), ll(100.0, 1.0), ll(106.0, -6.0), ll(115.0, -8.0),
        ll(120.0, -9.0), ll(130.0, -8.0), ll(140.0, -8.0), ll(141.0, -2.0),
        ll(133.0, 0.0), ll(120.0, 0.0), ll(110.0, 2.0), ll(100.0, 4.0),
    ],
    // Japan
    &[
        ll(130.0, 31.0), ll(134.0, 33.0), ll(138.0, 36.0), ll(141.0, 40.0),
        ll(145.0, 44.0), ll(145.0, 45.0), ll(141.0, 42.0), ll(137.0, 38.0),
        ll(133.0, 34.0), ll(130.0, 32.0),
    ],
    // British Isles
    &[
        ll(-10.0, 51.5), ll(-11.0, 53.5), ll(-10.0, 55.0), ll(-6.0, 58.5),
        ll(-2.0, 58.0), ll(-1.5, 54.0), ll(1.0, 52.5), ll(0.0, 51.0),
        ll(-4.0, 50.0), ll(-8.0, 51.0),
    ],
    // Philippines
    &[
        ll(119.5, 10.5), ll(122.0, 8.5), ll(126.0, 7.0), ll(126.5, 11.0),
        ll(124.0, 13.5), ll(122.0, 14.0), ll(120.5, 18.0), ll(119.5, 16.0),
    ],
    // Iceland
    &[
        ll(-24.0, 63.0), ll(-22.0, 66.0), ll(-16.0, 66.0), ll(-13.0, 64.0),
        ll(-18.0, 62.0),
    ],
    // New Zealand
    &[
        ll(167.0, -44.0), ll(174.0, -41.0), ll(178.0, -38.0), ll(174.0, -36.0),
        ll(168.0, -42.0),
    ],
    // Madagascar
    &[
        ll(44.0, -16.0), ll(50.0, -15.0), ll(50.0, -25.0), ll(45.0, -25.0),
    ],
];

struct Bounds {
    min_lon: f32,
    max_lon: f32,
    min_lat: f32,
    max_lat: f32,
}

fn bounds(poly: &[LonLat]) -> Bounds {
    let mut b = Bounds {
        min_lon: poly[0].lon,
        max_lon: poly[0].lon,
        min_lat: poly[0].lat,
        max_lat: poly[0].lat,
    };
    for p in &poly[1..] {
        b.min_lon = b.min_lon.min(p.lon);
        b.max_lon = b.max_lon.max(p.lon);
        b.min_lat = b.min_lat.min(p.lat);
        b.max_lat = b.max_lat.max(p.lat);
    }
    b
}

/// Even-odd crossing test against every land polygon.
fn on_land(lon: f32, lat: f32) -> bool {
    for poly in LAND_POLYS {
        let b = bounds(poly);
        if lon < b.min_lon || lon > b.max_lon || lat < b.min_lat || lat > b.max_lat {
            continue;
        }
        let mut inside = false;
        let mut j = poly.len() - 1;
        for i in 0..poly.len() {
            let (xi, yi) = (poly[i].lon, poly[i].lat);
            let (xj, yj) = (poly[j].lon, poly[j].lat);
            if (yi > lat) != (yj > lat) && lon < (xj - xi) * (lat - yi) / (yj - yi) + xi {
                inside = !inside;
            }
            j = i;
        }
        if inside {
            return true;
        }
    }
    false
}

fn seg_dist(px: f32, py: f32, x1: f32, y1: f32, x2: f32, y2: f32) -> f32 {
    let (dx, dy) = (x2 - x1, y2 - y1);
    if dx == 0.0 && dy == 0.0 {
        return (px - x1).hypot(py - y1);
    }
    let t = (((px - x1) * dx + (py - y1) * dy) / (dx * dx + dy * dy)).clamp(0.0, 1.0);
    (px - (x1 + t * dx)).hypot(py - (y1 + t * dy))
}

/// Within `tol` degrees of any land polygon edge (coastal dots).
fn near_land(lon: f32, lat: f32, tol: f32) -> bool {
    for poly in LAND_POLYS {
        let b = bounds(poly);
        if lon < b.min_lon - tol
            || lon > b.max_lon + tol
            || lat < b.min_lat - tol
            || lat > b.max_lat + tol
        {
            continue;
        }
        let mut j = poly.len() - 1;
        for i in 0..poly.len() {
            if seg_dist(lon, lat, poly[j].lon, poly[j].lat, poly[i].lon, poly[i].lat) <= tol {
                return true;
            }
            j = i;
        }
    }
    false
}

/// Country marker positions (population / connectivity centre), from Go's
/// `countryPoints`.
pub fn country_point(cc: &str) -> Option<(f32, f32)> {
    let p = match cc.to_ascii_uppercase().as_str() {
        // Asia-Pacific
        "JP" => (139.7, 35.7),
        "KR" => (127.8, 36.5),
        "CN" => (104.2, 35.9),
        "HK" => (114.2, 22.3),
        "MO" => (113.5, 22.2),
        "TW" => (121.0, 23.7),
        "SG" => (103.8, 1.35),
        "MY" => (102.0, 4.2),
        "TH" => (100.9, 15.9),
        "VN" => (108.3, 14.1),
        "PH" => (121.8, 12.9),
        "ID" => (113.9, -0.8),
        "IN" => (78.9, 20.6),
        "PK" => (69.3, 30.4),
        "BD" => (90.4, 23.7),
        "LK" => (80.8, 7.9),
        "NP" => (84.1, 28.4),
        "MM" => (96.0, 21.9),
        "KH" => (104.9, 12.6),
        "MN" => (103.8, 46.9),
        "AU" => (133.8, -25.3),
        "NZ" => (172.0, -41.0),
        // Europe
        "GB" => (-1.5, 52.6),
        "IE" => (-8.0, 53.2),
        "FR" => (2.4, 46.6),
        "DE" => (10.4, 51.2),
        "NL" => (5.6, 52.2),
        "BE" => (4.6, 50.6),
        "LU" => (6.1, 49.8),
        "CH" => (8.2, 46.8),
        "AT" => (14.6, 47.6),
        "IT" => (12.6, 42.8),
        "ES" => (-3.7, 40.3),
        "PT" => (-8.2, 39.6),
        "SE" => (15.6, 62.2),
        "NO" => (9.0, 61.5),
        "DK" => (9.5, 56.0),
        "FI" => (26.0, 63.5),
        "IS" => (-19.0, 65.0),
        "PL" => (19.1, 52.1),
        "CZ" => (15.3, 49.8),
        "SK" => (19.5, 48.7),
        "HU" => (19.5, 47.2),
        "RO" => (25.0, 45.9),
        "BG" => (25.2, 42.7),
        "GR" => (22.0, 39.1),
        "HR" => (16.4, 45.3),
        "SI" => (14.9, 46.2),
        "RS" => (20.8, 44.2),
        "UA" => (31.2, 49.0),
        "MD" => (28.5, 47.2),
        "RU" => (60.0, 57.0),
        "BY" => (28.0, 53.5),
        "LT" => (23.9, 55.3),
        "LV" => (24.9, 56.9),
        "EE" => (25.8, 58.7),
        "KZ" => (68.0, 48.0),
        "GE" => (43.5, 42.0),
        "CY" => (33.1, 35.1),
        "MT" => (14.4, 35.9),
        "TR" => (35.2, 39.0),
        // Americas
        "US" => (-98.5, 39.5),
        "CA" => (-100.0, 58.0),
        "MX" => (-102.5, 23.6),
        "BR" => (-51.9, -10.8),
        "AR" => (-63.6, -34.0),
        "CL" => (-71.0, -35.7),
        "CO" => (-74.3, 4.6),
        "PE" => (-75.0, -9.2),
        // Middle East / Africa
        "AE" => (54.4, 24.0),
        "QA" => (51.2, 25.3),
        "KW" => (47.6, 29.3),
        "SA" => (45.1, 23.9),
        "IL" => (35.0, 31.5),
        "JO" => (36.5, 31.2),
        "LB" => (35.9, 33.9),
        "IQ" => (43.7, 33.2),
        "IR" => (53.7, 32.4),
        "EG" => (30.0, 26.8),
        "ZA" => (24.0, -29.0),
        "KE" => (37.9, 0.2),
        "NG" => (8.7, 9.1),
        "MA" => (-7.1, 31.8),
        _ => return None,
    };
    Some(p)
}

/// The lon/lat window the map is projected through.
#[derive(Clone, Copy, PartialEq)]
pub struct MapView {
    pub lon0: f32,
    pub lon1: f32,
    pub lat0: f32,
    pub lat1: f32,
}

/// Go `mapWindow`: zoom 1.8 (0) / 2.6 (1) / 3.6 (2), framed on the focus
/// country (or the middle of the populated world) and clamped to the
/// projection bounds; `world` is the whole map.
pub fn map_view(focus_cc: &str, zoom: u8, world: bool) -> MapView {
    if world {
        return MapView {
            lon0: -180.0,
            lon1: 180.0,
            lat0: -58.0,
            lat1: 84.0,
        };
    }
    let z = match zoom {
        0 => 1.8,
        1 => 2.6,
        _ => 3.6,
    };
    let (flon, flat) = country_point(focus_cc).unwrap_or((15.0, 25.0));
    let lon_span = 360.0 / z;
    let lat_span = 142.0 / z;
    let mut lon0 = flon - lon_span / 2.0;
    let mut lat0 = flat - lat_span / 2.0;
    if lon0 < -180.0 {
        lon0 = -180.0;
    }
    if lon0 + lon_span > 180.0 {
        lon0 = 180.0 - lon_span;
    }
    if lat0 < -58.0 {
        lat0 = -58.0;
    }
    if lat0 + lat_span > 84.0 {
        lat0 = 84.0 - lat_span;
    }
    MapView {
        lon0,
        lon1: lon0 + lon_span,
        lat0,
        lat1: lat0 + lat_span,
    }
}

/// A rendered map frame: the dot matrix image plus where the active marker
/// sits in logical px relative to the map body's top-left corner.
#[derive(Clone)]
pub struct MapFrame {
    pub image: Image,
    pub marker_x: f32,
    pub marker_y: f32,
    pub marker_visible: bool,
}

/// Renders the dot-matrix map and caches the last pixel buffer by signature.
pub struct MapRenderer {
    sig: String,
    image: Option<Image>,
}

impl Default for MapRenderer {
    fn default() -> Self {
        Self::new()
    }
}

impl MapRenderer {
    pub fn new() -> Self {
        Self {
            sig: String::new(),
            image: None,
        }
    }

    /// Render (or reuse) the map for a body of `w`×`h` logical px at `scale`
    /// device px per logical px. `bg`/`fg` are 0xRRGGBB.
    #[allow(clippy::too_many_arguments)]
    pub fn frame(
        &mut self,
        w: f32,
        h: f32,
        scale: f32,
        focus_cc: &str,
        zoom: u8,
        world: bool,
        dark: bool,
        marker_cc: &str,
        bg: u32,
        fg: u32,
    ) -> MapFrame {
        let w = w.max(8.0);
        let h = h.max(8.0);
        let view = map_view(focus_cc, zoom, world);
        let w_px = (w * scale).round().max(8.0) as u32;
        let h_px = (h * scale).round().max(8.0) as u32;
        let sig = format!(
            "{w_px}|{h_px}|{scale:.3}|{:.2}|{:.2}|{:.2}|{:.2}|{dark}",
            view.lon0, view.lon1, view.lat0, view.lat1
        );
        if self.sig != sig || self.image.is_none() {
            let buf = render_dots(w_px, h_px, &view, bg, fg, scale);
            self.image = Some(Image::from_rgba8(buf));
            self.sig = sig;
        }
        let (marker_x, marker_y, marker_visible) = match country_point(marker_cc) {
            Some((lon, lat)) => {
                let px = (lon - view.lon0) / (view.lon1 - view.lon0) * w;
                let py = (view.lat1 - lat) / (view.lat1 - view.lat0) * h;
                let visible = px >= 14.0 && px <= w - 14.0 && py >= 10.0 && py <= h - 10.0;
                (px, py, visible)
            }
            None => (0.0, 0.0, false),
        };
        MapFrame {
            image: self.image.clone().expect("map image rendered above"),
            marker_x,
            marker_y,
            marker_visible,
        }
    }
}

fn unpack(rgb: u32) -> [u8; 3] {
    [
        ((rgb >> 16) & 0xff) as u8,
        ((rgb >> 8) & 0xff) as u8,
        (rgb & 0xff) as u8,
    ]
}

/// Rasterise the land dot matrix into an opaque RGBA buffer. Mirrors Go's
/// `rebuildMap`: pitch 7·k px, radius 1.55·k px, dots on land or within 1.2°
/// of a coastline.
fn render_dots(w_px: u32, h_px: u32, view: &MapView, bg: u32, fg: u32, k: f32) -> SharedPixelBuffer<Rgba8Pixel> {
    let bg = unpack(bg);
    let fg = unpack(fg);
    let mut buf = SharedPixelBuffer::<Rgba8Pixel>::new(w_px, h_px);
    let bytes = buf.make_mut_bytes();
    for px in bytes.as_chunks_mut::<4>().0 {
        px[0] = bg[0];
        px[1] = bg[1];
        px[2] = bg[2];
        px[3] = 255;
    }
    let fw = w_px as f32;
    let fh = h_px as f32;
    let pitch = (7.0 * k).max(3.0);
    let rad = (1.55 * k).max(0.9);
    let mut gy = pitch / 2.0;
    while gy < fh {
        let lat = view.lat1 - gy / fh * (view.lat1 - view.lat0);
        let mut gx = pitch / 2.0;
        while gx < fw {
            let lon = view.lon0 + gx / fw * (view.lon1 - view.lon0);
            if on_land(lon, lat) || near_land(lon, lat, 1.2) {
                let y0 = ((gy - rad - 1.0).floor().max(0.0)) as u32;
                let y1 = ((gy + rad + 1.0).ceil().min(fh - 1.0)) as u32;
                let x0 = ((gx - rad - 1.0).floor().max(0.0)) as u32;
                let x1 = ((gx + rad + 1.0).ceil().min(fw - 1.0)) as u32;
                for y in y0..=y1 {
                    for x in x0..=x1 {
                        let dx = x as f32 + 0.5 - gx;
                        let dy = y as f32 + 0.5 - gy;
                        let dist = dx.hypot(dy);
                        let a = (rad + 0.5 - dist).clamp(0.0, 1.0);
                        if a <= 0.0 {
                            continue;
                        }
                        let idx = ((y * w_px + x) * 4) as usize;
                        for c in 0..3 {
                            let bgc = bg[c] as f32;
                            let fgc = fg[c] as f32;
                            bytes[idx + c] = (bgc + (fgc - bgc) * a).round() as u8;
                        }
                    }
                }
            }
            gx += pitch;
        }
        gy += pitch;
    }
    // Round the bottom corners (inner card radius ~9 logical px) so the dark
    // map body sits cleanly inside the light map card.
    let corner = (9.0 * k).max(1.0);
    let fw32 = w_px as f32;
    let fh32 = h_px as f32;
    if fw32 > corner * 2.0 + 2.0 && fh32 > corner * 2.0 + 2.0 {
        let y_start = ((fh32 - corner - 1.0).floor().max(0.0)) as u32;
        for y in y_start..h_px {
            let py = y as f32 + 0.5;
            let dy = py - (fh32 - corner);
            if dy <= 0.0 {
                continue;
            }
            for x in 0..w_px {
                let px = x as f32 + 0.5;
                let dx = if px < corner {
                    px - corner
                } else if px > fw32 - corner {
                    px - (fw32 - corner)
                } else {
                    continue;
                };
                if dx * dx + dy * dy > corner * corner {
                    let idx = ((y * w_px + x) * 4) as usize;
                    bytes[idx + 3] = 0;
                }
            }
        }
    }
    buf
}

/// Map body size in logical px for a window of `win_w`×`win_h` logical px,
/// mirroring `HomePage`'s port of Go's `homeLayout()`.
pub fn home_map_body_size(win_w: f32, win_h: f32) -> (f32, f32) {
    let w = win_w - 208.0;
    let dh = win_h - 34.0;
    let gw = w - 52.0;
    let avail = dh - 36.0;
    // Keep in sync with HomePage in home.slint: the hero card and the map
    // card split the free height equally, with 8px gaps and a 6px bottom edge.
    let info_h = (avail * 0.10).clamp(62.0, 76.0);
    let hero_y = 38.0;
    let card_gap = 8.0;
    let fixed = win_h - 6.0 - hero_y - info_h - 2.0 * card_gap;
    let hero_h = (fixed / 2.0).max(212.0);
    let map_y = hero_y + hero_h + card_gap + info_h + card_gap;
    let map_h = (win_h - 6.0 - map_y).max(96.0);
    (gw - 2.0, (map_h - 46.0).max(8.0))
}

/// Theme colours the map renderer needs (inset background, land dots).
pub fn map_palette(dark: bool, theme2: bool) -> (u32, u32) {
    if dark {
        // Dark theme: deep navy inset with slate blue land dots.
        (0x0F_17_2A, 0x3B_52_73)
    } else if theme2 {
        (0xF2_F8FF, 0xB8_CA_E5)
    } else {
        (0xF4_F7_FC, 0xC3_D0_E0)
    }
}

/// Small flag rasteriser used by the UI: `cc` → RGBA image cached in memory.
pub struct FlagRenderer {
    cache: HashMap<String, Image>,
}

impl Default for FlagRenderer {
    fn default() -> Self {
        Self::new()
    }
}

impl FlagRenderer {
    pub fn new() -> Self {
        Self {
            cache: HashMap::new(),
        }
    }

    /// Returns a `w`×`h` logical-px flag at `scale` device px per logical px.
    pub fn get(&mut self, cc: &str, w: f32, h: f32, scale: f32) -> Image {
        let cc = cc.to_ascii_uppercase();
        let w_px = (w * scale).round().max(4.0) as u32;
        let h_px = (h * scale).round().max(4.0) as u32;
        let key = format!("{cc}|{w_px}x{h_px}");
        if let Some(img) = self.cache.get(&key) {
            return img.clone();
        }
        let img = Image::from_rgba8(draw_flag(&cc, w_px, h_px));
        self.cache.insert(key, img.clone());
        img
    }
}

fn put_px(bytes: &mut [u8], w: u32, x: i32, y: i32, rgb: [u8; 3]) {
    if x < 0 || y < 0 {
        return;
    }
    let idx = ((y as u32 * w + x as u32) * 4) as usize;
    if idx + 3 < bytes.len() {
        bytes[idx] = rgb[0];
        bytes[idx + 1] = rgb[1];
        bytes[idx + 2] = rgb[2];
        bytes[idx + 3] = 255;
    }
}

#[allow(clippy::too_many_arguments)]
fn fill_rect(bytes: &mut [u8], w: u32, h: u32, x0: f32, y0: f32, x1: f32, y1: f32, rgb: [u8; 3]) {
    let xa = (x0 * w as f32).round() as i32;
    let xb = (x1 * w as f32).round() as i32;
    let ya = (y0 * h as f32).round() as i32;
    let yb = (y1 * h as f32).round() as i32;
    for y in ya..yb {
        for x in xa..xb {
            put_px(bytes, w, x, y, rgb);
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn fill_disc(bytes: &mut [u8], w: u32, h: u32, cx: f32, cy: f32, rx: f32, ry: f32, rgb: [u8; 3]) {
    let wf = w as f32;
    let hf = h as f32;
    let (px, py) = (cx * wf, cy * hf);
    let (prx, pry) = (rx * wf, ry * hf);
    let x0 = ((px - prx).floor().max(0.0)) as i32;
    let x1 = ((px + prx).ceil().min(wf - 1.0)) as i32;
    let y0 = ((py - pry).floor().max(0.0)) as i32;
    let y1 = ((py + pry).ceil().min(hf - 1.0)) as i32;
    for y in y0..=y1 {
        for x in x0..=x1 {
            let dx = (x as f32 + 0.5 - px) / prx;
            let dy = (y as f32 + 0.5 - py) / pry;
            if dx * dx + dy * dy <= 1.0 {
                put_px(bytes, w, x, y, rgb);
            }
        }
    }
}

/// Procedural flags mirroring the Go client's `drawFlag` (simplified where
/// the Go version draws stars as text glyphs).
fn draw_flag(cc: &str, w: u32, h: u32) -> SharedPixelBuffer<Rgba8Pixel> {
    let mut buf = SharedPixelBuffer::<Rgba8Pixel>::new(w, h);
    let bytes = buf.make_mut_bytes();
    let white = [255u8, 255, 255];
    let stripes = |bytes: &mut [u8], cols: &[[u8; 3]]| {
        let n = cols.len() as f32;
        for (i, c) in cols.iter().enumerate() {
            fill_rect(bytes, w, h, 0.0, i as f32 / n, 1.0, (i + 1) as f32 / n, *c);
        }
    };
    match cc {
        "CN" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [238, 28, 37]);
            fill_disc(bytes, w, h, 0.17, 0.25, 0.10, 0.15, [255, 222, 0]);
            for (fx, fy) in [(0.34, 0.10), (0.41, 0.20), (0.41, 0.35), (0.34, 0.45)] {
                fill_disc(bytes, w, h, fx, fy, 0.045, 0.07, [255, 222, 0]);
            }
        }
        "SG" => {
            stripes(bytes, &[[239, 51, 64], white]);
            fill_disc(bytes, w, h, 0.2, 0.25, 0.08, 0.12, white);
        }
        "US" => {
            let cols = [
                [178, 34, 52],
                white,
                [178, 34, 52],
                white,
                [178, 34, 52],
                white,
                [178, 34, 52],
            ];
            stripes(bytes, &cols);
            fill_rect(bytes, w, h, 0.0, 0.0, 0.42, 0.55, [60, 59, 110]);
        }
        "JP" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, white);
            fill_disc(bytes, w, h, 0.48, 0.5, 0.22, 0.28, [188, 0, 45]);
        }
        "DE" => stripes(bytes, &[[0, 0, 0], [221, 0, 0], [255, 206, 0]]),
        "FR" => {
            for (i, c) in [[0, 35, 149], white, [237, 41, 57]].iter().enumerate() {
                fill_rect(bytes, w, h, i as f32 / 3.0, 0.0, (i + 1) as f32 / 3.0, 1.0, *c);
            }
        }
        "IT" => {
            for (i, c) in [[0, 146, 70], white, [206, 43, 55]].iter().enumerate() {
                fill_rect(bytes, w, h, i as f32 / 3.0, 0.0, (i + 1) as f32 / 3.0, 1.0, *c);
            }
        }
        "NL" => stripes(bytes, &[[174, 28, 40], white, [33, 70, 139]]),
        "RU" => stripes(bytes, &[white, [0, 57, 166], [213, 43, 30]]),
        "GB" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [1, 33, 105]);
            fill_rect(bytes, w, h, 0.0, 0.4, 1.0, 0.6, white);
            fill_rect(bytes, w, h, 0.4, 0.0, 0.6, 1.0, white);
            fill_rect(bytes, w, h, 0.0, 0.44, 1.0, 0.56, [200, 16, 46]);
            fill_rect(bytes, w, h, 0.44, 0.0, 0.56, 1.0, [200, 16, 46]);
        }
        "KR" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, white);
            fill_disc(bytes, w, h, 0.42, 0.45, 0.17, 0.24, [205, 46, 58]);
            fill_disc(bytes, w, h, 0.42, 0.59, 0.17, 0.24, [0, 71, 160]);
        }
        "HK" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [222, 41, 16]);
            fill_disc(bytes, w, h, 0.5, 0.5, 0.16, 0.22, white);
        }
        "TW" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [254, 0, 0]);
            fill_rect(bytes, w, h, 0.0, 0.0, 0.5, 0.5, [0, 0, 149]);
            fill_disc(bytes, w, h, 0.25, 0.25, 0.09, 0.13, white);
        }
        "IN" => stripes(bytes, &[[255, 153, 51], white, [19, 136, 8]]),
        "BR" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [0, 156, 59]);
            fill_disc(bytes, w, h, 0.5, 0.5, 0.32, 0.4, [255, 223, 0]);
            fill_disc(bytes, w, h, 0.5, 0.5, 0.2, 0.25, [0, 39, 118]);
        }
        "CA" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, white);
            fill_rect(bytes, w, h, 0.0, 0.0, 0.25, 1.0, [216, 6, 33]);
            fill_rect(bytes, w, h, 0.75, 0.0, 1.0, 1.0, [216, 6, 33]);
            fill_disc(bytes, w, h, 0.5, 0.5, 0.12, 0.18, [216, 6, 33]);
        }
        "SE" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [0, 106, 167]);
            fill_rect(bytes, w, h, 0.25, 0.0, 0.39, 1.0, [252, 204, 2]);
            fill_rect(bytes, w, h, 0.0, 0.42, 1.0, 0.58, [252, 204, 2]);
        }
        "CH" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [218, 41, 28]);
            fill_rect(bytes, w, h, 0.42, 0.15, 0.58, 0.85, white);
            fill_rect(bytes, w, h, 0.15, 0.42, 0.85, 0.58, white);
        }
        "ES" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 0.25, [170, 21, 27]);
            fill_rect(bytes, w, h, 0.0, 0.25, 1.0, 0.75, [241, 191, 0]);
            fill_rect(bytes, w, h, 0.0, 0.75, 1.0, 1.0, [170, 21, 27]);
        }
        "MX" => {
            for (i, c) in [[0, 104, 71], white, [206, 17, 38]].iter().enumerate() {
                fill_rect(bytes, w, h, i as f32 / 3.0, 0.0, (i + 1) as f32 / 3.0, 1.0, *c);
            }
        }
        "VN" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [218, 37, 29]);
            fill_disc(bytes, w, h, 0.5, 0.5, 0.14, 0.2, [255, 205, 0]);
        }
        "TH" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 0.15, [165, 25, 49]);
            fill_rect(bytes, w, h, 0.0, 0.15, 1.0, 0.3, white);
            fill_rect(bytes, w, h, 0.0, 0.3, 1.0, 0.7, [45, 42, 74]);
            fill_rect(bytes, w, h, 0.0, 0.7, 1.0, 0.85, white);
            fill_rect(bytes, w, h, 0.0, 0.85, 1.0, 1.0, [165, 25, 49]);
        }
        "AE" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [0, 129, 63]);
            fill_rect(bytes, w, h, 0.25, 0.333, 1.0, 0.666, white);
            fill_rect(bytes, w, h, 0.25, 0.666, 1.0, 1.0, [0, 0, 0]);
            fill_rect(bytes, w, h, 0.0, 0.0, 0.25, 1.0, [239, 51, 64]);
        }
        "TR" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [227, 10, 23]);
            fill_disc(bytes, w, h, 0.35, 0.5, 0.16, 0.25, white);
            fill_disc(bytes, w, h, 0.39, 0.5, 0.13, 0.2, [227, 10, 23]);
        }
        "AU" | "NZ" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [1, 33, 105]);
            fill_rect(bytes, w, h, 0.0, 0.18, 0.45, 0.32, white);
            fill_rect(bytes, w, h, 0.16, 0.0, 0.3, 0.55, white);
            fill_rect(bytes, w, h, 0.19, 0.0, 0.27, 0.55, [200, 16, 46]);
            fill_rect(bytes, w, h, 0.0, 0.21, 0.45, 0.29, [200, 16, 46]);
            let star = if cc == "AU" { white } else { [200, 16, 46] };
            fill_disc(bytes, w, h, 0.7, 0.5, 0.09, 0.13, star);
        }
        "ID" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 0.5, [206, 17, 38]);
            fill_rect(bytes, w, h, 0.0, 0.5, 1.0, 1.0, white);
        }
        "MY" => {
            let cols = [
                [255, 0, 0],
                white,
                [255, 0, 0],
                white,
                [255, 0, 0],
                white,
                [255, 0, 0],
            ];
            stripes(bytes, &cols);
            fill_rect(bytes, w, h, 0.0, 0.0, 0.4, 0.55, [1, 0, 102]);
            fill_disc(bytes, w, h, 0.16, 0.28, 0.06, 0.09, [255, 222, 0]);
        }
        "PH" => {
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 0.5, [0, 56, 168]);
            fill_rect(bytes, w, h, 0.0, 0.5, 1.0, 1.0, [206, 17, 38]);
            fill_disc(bytes, w, h, 0.2, 0.5, 0.15, 0.22, white);
        }
        _ => {
            // Unknown country: neutral chip with the ISO code is drawn by the
            // Slint `Flag` component; here just a flat chip colour.
            fill_rect(bytes, w, h, 0.0, 0.0, 1.0, 1.0, [244, 247, 252]);
        }
    }
    buf
}

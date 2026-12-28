//! Light and dark palettes, copied 1:1 from the Go client's `gui_theme_windows.go`
//! (`paletteLight` / `paletteDark`). Both are kept here so a new token is added
//! twice and the two themes cannot drift apart.

use slint::{Color, ComponentHandle};

use crate::{MainWindow, Theme, Tr};

struct Palette {
    window: u32,
    sidebar: u32,
    card: u32,
    card_hover: u32,
    line: u32,
    line2: u32,
    input: u32,
    inset: u32,
    overlay: u32,
    text: u32,
    dim: u32,
    faint: u32,
    accent: u32,
    accent_text: u32,
    accent_soft: u32,
    accent_line: u32,
    accent2: u32,
    ok: u32,
    ok2: u32,
    ok_soft: u32,
    warn: u32,
    warn_soft: u32,
    bad: u32,
    bad_soft: u32,
    up: u32,
    mag: u32,
    vio: u32,
    chip: u32,
    chip_text: u32,
    toggle_off: u32,
    connect_from: u32,
    connect_to: u32,
    hex_from: u32,
    hex_to: u32,
    track: u32,
    land: u32,
    vpn_res: u32,
    vpn_dc: u32,
    /// `mix(window, card, 0.55)` — caption button hover backing.
    cap_hover: u32,
    /// Card shadow tint with alpha (Go: `shadowTint()`).
    shadow: u32,
}

const fn rgb(r: u8, g: u8, b: u8) -> u32 {
    ((r as u32) << 16) | ((g as u32) << 8) | (b as u32)
}

/// Exact values from `paletteLight` (home-v4 light).
const LIGHT: Palette = Palette {
    window: rgb(238, 243, 249), // #EEF3F9
    sidebar: rgb(227, 234, 243), // #E3EAF3
    card: rgb(255, 255, 255),   // #FFFFFF
    card_hover: rgb(245, 248, 253), // #F5F8FD
    line: rgb(216, 226, 239),   // #D8E2EF
    line2: rgb(205, 217, 232),  // #CDD9E8
    input: rgb(244, 247, 252),  // #F4F7FC
    inset: rgb(244, 247, 252),  // #F4F7FC
    overlay: rgb(245, 248, 253), // #F5F8FD
    text: rgb(15, 23, 42),      // #0F172A
    dim: rgb(90, 107, 130),     // #5A6B82
    faint: rgb(132, 150, 172),  // #8496AC
    accent: rgb(37, 99, 235),   // #2563EB
    accent_text: rgb(255, 255, 255),
    accent_soft: rgb(232, 239, 254), // #E8EFFE
    accent_line: rgb(191, 214, 254), // #BFD6FE
    accent2: rgb(37, 99, 235),
    ok: rgb(21, 128, 61), // #15803D
    ok2: rgb(34, 197, 94),
    ok_soft: rgb(220, 252, 231), // #DCFCE7
    warn: rgb(180, 83, 9),       // #B45309
    warn_soft: rgb(254, 243, 199),
    bad: rgb(220, 38, 38), // #DC2626
    bad_soft: rgb(254, 226, 226),
    up: rgb(37, 99, 235),
    mag: rgb(219, 39, 119),
    vio: rgb(124, 58, 237),
    chip: rgb(244, 247, 252),
    chip_text: rgb(90, 107, 130),
    toggle_off: rgb(203, 213, 225),
    connect_from: rgb(34, 197, 94),
    connect_to: rgb(21, 128, 61),
    hex_from: rgb(37, 99, 235),
    hex_to: rgb(29, 78, 216),
    track: rgb(221, 230, 241), // #DDE6F1
    land: rgb(195, 208, 224),  // #C3D0E0
    vpn_res: rgb(27, 127, 59), // #1B7F3B
    vpn_dc: rgb(138, 109, 59), // #8A6D3B
    cap_hover: rgb(247, 250, 252), // #F7FAFC
    shadow: 0x66_C0_CB_D8, // #C0CBD8 @ 40%
};

/// Exact values from `paletteDark` (home-v4 dark).
const DARK: Palette = Palette {
    window: rgb(9, 12, 18),    // #090C12
    sidebar: rgb(6, 9, 13),    // #06090D
    card: rgb(21, 27, 38),     // #151B26
    card_hover: rgb(27, 34, 49), // #1B2231
    line: rgb(36, 45, 58),     // #242D3A
    line2: rgb(44, 54, 68),    // #2C3644
    input: rgb(17, 22, 31),    // #11161F
    inset: rgb(17, 22, 31),    // #11161F
    overlay: rgb(27, 34, 49),  // #1B2231
    text: rgb(232, 238, 247),  // #E8EEF7
    dim: rgb(148, 163, 184),   // #94A3B8
    faint: rgb(100, 116, 139), // #64748B
    accent: rgb(59, 130, 246), // #3B82F6
    accent_text: rgb(255, 255, 255),
    accent_soft: rgb(29, 52, 104), // #1D3468
    accent_line: rgb(45, 72, 130),
    accent2: rgb(59, 130, 246),
    ok: rgb(34, 197, 94), // #22C55E
    ok2: rgb(74, 222, 128),
    ok_soft: rgb(15, 42, 34), // #0F2A22
    warn: rgb(251, 191, 36),  // #FBBF24
    warn_soft: rgb(52, 45, 26),
    bad: rgb(248, 113, 113), // #F87171
    bad_soft: rgb(54, 34, 38),
    up: rgb(96, 165, 250),
    mag: rgb(244, 114, 182),
    vio: rgb(167, 139, 250),
    chip: rgb(17, 22, 31),
    chip_text: rgb(148, 163, 184),
    toggle_off: rgb(45, 55, 70),
    connect_from: rgb(52, 211, 153),
    connect_to: rgb(34, 197, 94),
    hex_from: rgb(59, 130, 246),
    hex_to: rgb(37, 99, 235),
    track: rgb(30, 38, 52), // #1E2634
    land: rgb(43, 53, 70),  // #2B3546
    vpn_res: rgb(110, 205, 150), // #6ECD96
    vpn_dc: rgb(205, 170, 105),  // #CDAA69
    cap_hover: rgb(16, 20, 29), // #10141D
    shadow: 0x80_05_07_0A, // #05070A @ 50%
};

/// Theme 2 (second light theme): soft azure / aqua gradient backdrop with
/// slightly blue-tinted surfaces. Layout tokens are identical to LIGHT; only
/// background / surface colours differ ("这是背景颜色不一样").
const AQUA: Palette = Palette {
    window: rgb(234, 240, 254),     // #EAF0FE
    sidebar: rgb(228, 236, 254),    // #E4ECFE
    card: rgb(251, 253, 255),       // #FBFDFF
    card_hover: rgb(241, 247, 255), // #F1F7FF
    line: rgb(217, 228, 247),       // #D9E4F7
    line2: rgb(203, 217, 240),      // #CBD9F0
    input: rgb(240, 245, 255),      // #F0F5FF
    inset: rgb(240, 245, 255),      // #F0F5FF
    overlay: rgb(246, 250, 255),    // #F6FAFF
    text: rgb(15, 23, 42),          // #0F172A
    dim: rgb(85, 101, 127),         // #55657F
    faint: rgb(127, 144, 172),      // #7F90AC
    accent: rgb(37, 99, 235),       // #2563EB
    accent_text: rgb(255, 255, 255),
    accent_soft: rgb(227, 237, 255), // #E3EDFF
    accent_line: rgb(191, 214, 254), // #BFD6FE
    accent2: rgb(37, 99, 235),
    ok: rgb(18, 148, 91),           // #12945B
    ok2: rgb(34, 197, 94),          // #22C55E
    ok_soft: rgb(221, 251, 234),    // #DDFBEA
    warn: rgb(180, 83, 9),
    warn_soft: rgb(254, 243, 199),
    bad: rgb(220, 38, 38),
    bad_soft: rgb(254, 226, 226),
    up: rgb(59, 130, 246),
    mag: rgb(219, 39, 119),
    vio: rgb(124, 58, 237),
    chip: rgb(238, 244, 255),       // #EEF4FF
    chip_text: rgb(85, 101, 127),   // #55657F
    toggle_off: rgb(197, 211, 234), // #C5D3EA
    connect_from: rgb(34, 197, 94),
    connect_to: rgb(18, 148, 91),
    hex_from: rgb(37, 99, 235),
    hex_to: rgb(29, 78, 216),
    track: rgb(220, 232, 250),      // #DCE8FA
    land: rgb(199, 216, 238),       // #C7D8EE
    vpn_res: rgb(15, 143, 85),      // #0F8F55
    vpn_dc: rgb(138, 109, 59),      // #8A6D3B
    cap_hover: rgb(243, 248, 255),  // #F3F8FF
    shadow: 0x66_8F_A8_CC,          // #8FA8CC @ 40%
};

fn opaque(rgb: u32) -> Color {
    Color::from_rgb_u8(
        ((rgb >> 16) & 0xff) as u8,
        ((rgb >> 8) & 0xff) as u8,
        (rgb & 0xff) as u8,
    )
}

fn argb(argb: u32) -> Color {
    Color::from_argb_u8(
        ((argb >> 24) & 0xff) as u8,
        ((argb >> 16) & 0xff) as u8,
        ((argb >> 8) & 0xff) as u8,
        (argb & 0xff) as u8,
    )
}

/// Apply the light or dark palette to the window's `Theme` global.
/// Apply the 界面字号 multiplier (1.0 medium, 0.9 small, 1.12 large) to every
/// font token in the Theme global. Layout boxes stay fixed like the Go client.
/// Apply the interface language to the `Tr` global (zh = Chinese, en =
/// English). Every localized Slint binding calls `Tr.pick(Tr.en, ...)`, so
/// flipping this property re-evaluates all of them immediately.
pub fn apply_language(ui: &MainWindow, en: bool) {
    let t = ui.global::<Tr>();
    t.set_en(en);
}

pub fn apply_font_scale(ui: &MainWindow, factor: f32) {
    let t = ui.global::<Theme>();
    t.set_font_scale(factor);
}

pub fn apply_palette(ui: &MainWindow, dark: bool, theme2: bool) {
    let p = if dark {
        &DARK
    } else if theme2 {
        &AQUA
    } else {
        &LIGHT
    };
    let t = ui.global::<Theme>();
    t.set_theme2(theme2 && !dark);
    t.set_window(opaque(p.window));
    t.set_sidebar(opaque(p.sidebar));
    t.set_card(opaque(p.card));
    t.set_card_hover(opaque(p.card_hover));
    t.set_line(opaque(p.line));
    t.set_line2(opaque(p.line2));
    t.set_input(opaque(p.input));
    t.set_inset(opaque(p.inset));
    t.set_overlay(opaque(p.overlay));
    t.set_text(opaque(p.text));
    t.set_dim(opaque(p.dim));
    t.set_faint(opaque(p.faint));
    t.set_accent(opaque(p.accent));
    t.set_accent_text(opaque(p.accent_text));
    t.set_accent_soft(opaque(p.accent_soft));
    t.set_accent_line(opaque(p.accent_line));
    t.set_accent2(opaque(p.accent2));
    t.set_ok(opaque(p.ok));
    t.set_ok2(opaque(p.ok2));
    t.set_ok_soft(opaque(p.ok_soft));
    t.set_warn(opaque(p.warn));
    t.set_warn_soft(opaque(p.warn_soft));
    t.set_bad(opaque(p.bad));
    t.set_bad_soft(opaque(p.bad_soft));
    t.set_up(opaque(p.up));
    t.set_mag(opaque(p.mag));
    t.set_vio(opaque(p.vio));
    t.set_chip(opaque(p.chip));
    t.set_chip_text(opaque(p.chip_text));
    t.set_toggle_off(opaque(p.toggle_off));
    t.set_connect_from(opaque(p.connect_from));
    t.set_connect_to(opaque(p.connect_to));
    t.set_hex_from(opaque(p.hex_from));
    t.set_hex_to(opaque(p.hex_to));
    t.set_track(opaque(p.track));
    t.set_land(opaque(p.land));
    t.set_vpn_res(opaque(p.vpn_res));
    t.set_vpn_dc(opaque(p.vpn_dc));
    t.set_cap_hover(opaque(p.cap_hover));
    t.set_shadow(argb(p.shadow));
}

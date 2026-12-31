//! Shared Win32 native wizard helpers, palette, and self-contained payload format.

#![allow(dead_code)]

use std::ffi::c_void;
use std::os::windows::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::Command;

use windows_sys::Win32::Foundation::{COLORREF, HINSTANCE, HWND, LPARAM, RECT, WPARAM};

pub const APP_NAME: &str = "XEHN";
pub const APP_VERSION: &str = env!("CARGO_PKG_VERSION");
pub const UNINSTALL_REG_KEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Uninstall\XEHN";
pub const CREATE_NO_WINDOW: u32 = 0x0800_0000;
pub const PAYLOAD_MAGIC: &[u8; 9] = b"XEHNINST1";

// Crisp neutral Windows desktop palette (restrained single muted-blue accent).
pub const COL_BG: COLORREF = rgb(0xFF, 0xFF, 0xFF);
pub const COL_FOOTER: COLORREF = rgb(0xF5, 0xF6, 0xF8);
pub const COL_LINE: COLORREF = rgb(0xE2, 0xE5, 0xEB);
pub const COL_TEXT: COLORREF = rgb(0x18, 0x18, 0x1B);
pub const COL_MUTED: COLORREF = rgb(0x64, 0x74, 0x8B);
pub const COL_FAINT: COLORREF = rgb(0x94, 0xA3, 0xB8);
pub const COL_ACCENT: COLORREF = rgb(0x25, 0x63, 0xEB);
pub const COL_ACCENT_HOVER: COLORREF = rgb(0x1D, 0x4E, 0xD8);
pub const COL_ACCENT_PRESS: COLORREF = rgb(0x1E, 0x40, 0xAF);
pub const COL_TRACK: COLORREF = rgb(0xE5, 0xE7, 0xEB);
pub const COL_OK: COLORREF = rgb(0x16, 0xA3, 0x4A);
pub const COL_ERR: COLORREF = rgb(0xDC, 0x26, 0x26);
pub const COL_BTN_SEC_HOVER: COLORREF = rgb(0xEB, 0xEE, 0xF3);

pub const fn rgb(r: u8, g: u8, b: u8) -> COLORREF {
    (r as u32) | ((g as u32) << 8) | ((b as u32) << 16)
}

pub const BS_OWNERDRAW: u32 = 0x0000_000B;
pub const BS_AUTOCHECKBOX: u32 = 0x0000_0003;
pub const ES_AUTOHSCROLL: u32 = 0x0000_0080;
pub const WS_TABSTOP: u32 = 0x0001_0000;
pub const BM_GETCHECK: u32 = 0x00F0;
pub const BM_SETCHECK: u32 = 0x00F1;
pub const BST_CHECKED: usize = 1;
pub const WM_DRAWITEM: u32 = 0x002B;
pub const WM_CTLCOLORSTATIC: u32 = 0x0138;
pub const WM_CTLCOLOREDIT: u32 = 0x0133;
pub const WM_CTLCOLORBTN: u32 = 0x0135;
pub const WM_SETFONT: u32 = 0x0030;
pub const WM_TIMER: u32 = 0x0113;
pub const WM_COMMAND: u32 = 0x0111;
pub const WM_PAINT: u32 = 0x000F;
pub const WM_ERASEBKGND: u32 = 0x0014;
pub const WM_DESTROY: u32 = 0x0002;
pub const WM_CLOSE: u32 = 0x0010;
pub const WM_GETMINMAXINFO: u32 = 0x0024;
pub const WM_APP_PROGRESS: u32 = 0x8001;
pub const WM_APP_DONE: u32 = 0x8002;
pub const ODS_SELECTED: u32 = 0x0001;
pub const ODS_DISABLED: u32 = 0x0004;
pub const DT_LEFT: u32 = 0x0000_0000;
pub const DT_CENTER: u32 = 0x0000_0001;
pub const DT_RIGHT: u32 = 0x0000_0002;
pub const DT_VCENTER: u32 = 0x0000_0004;
pub const DT_SINGLELINE: u32 = 0x0000_0020;
pub const DT_WORDBREAK: u32 = 0x0000_0010;
pub const DT_END_ELLIPSIS: u32 = 0x0000_8000;
pub const TRANSPARENT: i32 = 1;
pub const PS_SOLID: i32 = 0;
pub const FW_NORMAL: i32 = 400;
pub const FW_SEMIBOLD: i32 = 600;
pub const FW_BOLD: i32 = 700;
pub const CLEARTYPE_QUALITY: u32 = 5;
pub const DEFAULT_CHARSET: u32 = 1;
pub const IMAGE_ICON: u32 = 1;
pub const DI_NORMAL: u32 = 0x0003;
pub const BIF_RETURNONLYFSDIRS: u32 = 0x0000_0001;
pub const BIF_NEWDIALOGSTYLE: u32 = 0x0000_0040;
pub const SRCCOPY: u32 = 0x00CC_0020;

#[repr(C)]
pub struct PAINTSTRUCT {
    pub hdc: *mut c_void,
    pub f_erase: i32,
    pub rc_paint: RECT,
    pub f_restore: i32,
    pub f_inc_update: i32,
    pub rgb_reserved: [u8; 32],
}

#[repr(C)]
pub struct DRAWITEMSTRUCT {
    pub ctl_type: u32,
    pub ctl_id: u32,
    pub item_id: u32,
    pub item_action: u32,
    pub item_state: u32,
    pub hwnd_item: HWND,
    pub hdc: *mut c_void,
    pub rc_item: RECT,
    pub item_data: usize,
}

#[repr(C)]
pub struct BROWSEINFOW {
    pub hwnd_owner: HWND,
    pub pidl_root: *const c_void,
    pub display_name: *mut u16,
    pub title: *const u16,
    pub flags: u32,
    pub lpfn: *const c_void,
    pub lparam: LPARAM,
    pub image: i32,
}

#[link(name = "user32")]
unsafe extern "system" {
    pub fn BeginPaint(hwnd: HWND, ps: *mut PAINTSTRUCT) -> *mut c_void;
    pub fn EndPaint(hwnd: HWND, ps: *const PAINTSTRUCT) -> i32;
    pub fn FillRect(hdc: *mut c_void, rc: *const RECT, brush: *mut c_void) -> i32;
    pub fn DrawTextW(hdc: *mut c_void, s: *const u16, len: i32, rc: *mut RECT, fmt: u32) -> i32;
    pub fn DrawIconEx(
        hdc: *mut c_void,
        x: i32,
        y: i32,
        icon: *mut c_void,
        cx: i32,
        cy: i32,
        step: u32,
        flicker: *mut c_void,
        flags: u32,
    ) -> i32;
    pub fn LoadImageW(
        inst: HINSTANCE,
        name: *const u16,
        kind: u32,
        cx: i32,
        cy: i32,
        load: u32,
    ) -> *mut c_void;
    pub fn SetTimer(hwnd: HWND, id: usize, elapse_ms: u32, func: *const c_void) -> usize;
    pub fn KillTimer(hwnd: HWND, id: usize) -> i32;
    pub fn InvalidateRect(hwnd: HWND, rc: *const RECT, erase: i32) -> i32;
    pub fn GetClientRect(hwnd: HWND, rc: *mut RECT) -> i32;
    pub fn GetWindowTextW(hwnd: HWND, buf: *mut u16, max: i32) -> i32;
    pub fn SetWindowTextW(hwnd: HWND, text: *const u16) -> i32;
    pub fn EnableWindow(hwnd: HWND, enable: i32) -> i32;
    pub fn ShowWindow(hwnd: HWND, cmd: i32) -> i32;
    pub fn GetDpiForWindow(hwnd: HWND) -> u32;
    pub fn GetSystemMetrics(idx: i32) -> i32;
    pub fn AdjustWindowRectEx(rc: *mut RECT, style: u32, menu: i32, ex_style: u32) -> i32;
    pub fn SetWindowPos(
        hwnd: HWND,
        after: HWND,
        x: i32,
        y: i32,
        cx: i32,
        cy: i32,
        flags: u32,
    ) -> i32;
    pub fn MessageBoxW(hwnd: HWND, text: *const u16, cap: *const u16, kind: u32) -> i32;
    pub fn SendMessageW(hwnd: HWND, msg: u32, wp: WPARAM, lp: LPARAM) -> isize;
    pub fn PostMessageW(hwnd: HWND, msg: u32, wp: WPARAM, lp: LPARAM) -> i32;
    pub fn PostQuitMessage(code: i32);
    pub fn DestroyWindow(hwnd: HWND) -> i32;
}

#[link(name = "gdi32")]
unsafe extern "system" {
    pub fn CreateSolidBrush(color: COLORREF) -> *mut c_void;
    pub fn CreatePen(style: i32, width: i32, color: COLORREF) -> *mut c_void;
    pub fn CreateFontW(
        h: i32,
        w: i32,
        esc: i32,
        ori: i32,
        weight: i32,
        italic: u32,
        underline: u32,
        strike: u32,
        charset: u32,
        out_prec: u32,
        clip_prec: u32,
        quality: u32,
        pitch: u32,
        face: *const u16,
    ) -> *mut c_void;
    pub fn SelectObject(hdc: *mut c_void, obj: *mut c_void) -> *mut c_void;
    pub fn DeleteObject(obj: *mut c_void) -> i32;
    pub fn SetBkMode(hdc: *mut c_void, mode: i32) -> i32;
    pub fn SetTextColor(hdc: *mut c_void, color: COLORREF) -> COLORREF;
    pub fn SetBkColor(hdc: *mut c_void, color: COLORREF) -> COLORREF;
    pub fn RoundRect(
        hdc: *mut c_void,
        l: i32,
        t: i32,
        r: i32,
        b: i32,
        w: i32,
        h: i32,
    ) -> i32;
    pub fn MoveToEx(hdc: *mut c_void, x: i32, y: i32, pt: *mut c_void) -> i32;
    pub fn LineTo(hdc: *mut c_void, x: i32, y: i32) -> i32;
    pub fn CreateCompatibleDC(hdc: *mut c_void) -> *mut c_void;
    pub fn CreateCompatibleBitmap(hdc: *mut c_void, w: i32, h: i32) -> *mut c_void;
    pub fn DeleteDC(hdc: *mut c_void) -> i32;
    pub fn BitBlt(
        dst: *mut c_void,
        x: i32,
        y: i32,
        w: i32,
        h: i32,
        src: *mut c_void,
        sx: i32,
        sy: i32,
        rop: u32,
    ) -> i32;
    pub fn Ellipse(hdc: *mut c_void, l: i32, t: i32, r: i32, b: i32) -> i32;
    pub fn GetStockObject(idx: i32) -> *mut c_void;
}

#[link(name = "shell32")]
unsafe extern "system" {
    pub fn SHBrowseForFolderW(bi: *mut BROWSEINFOW) -> *mut c_void;
    pub fn SHGetPathFromIDListW(pidl: *const c_void, path: *mut u16) -> i32;
}

#[link(name = "ole32")]
unsafe extern "system" {
    pub fn CoTaskMemFree(pv: *mut c_void);
    pub fn CoInitializeEx(reserved: *const c_void, co_init: u32) -> i32;
}

pub fn wide(s: &str) -> Vec<u16> {
    s.encode_utf16().chain(std::iter::once(0)).collect()
}

pub fn from_wide_buf(buf: &[u16]) -> String {
    let end = buf.iter().position(|&c| c == 0).unwrap_or(buf.len());
    String::from_utf16_lossy(&buf[..end])
}

pub fn dpi_scale(hwnd: HWND) -> f32 {
    // SAFETY: GetDpiForWindow returns 96 when hwnd is null or default DPI.
    let dpi = unsafe { GetDpiForWindow(hwnd) };
    if dpi == 0 {
        1.0
    } else {
        dpi as f32 / 96.0
    }
}

pub fn px(v: i32, s: f32) -> i32 {
    (v as f32 * s).round() as i32
}

pub fn make_font(pt: i32, weight: i32, scale: f32) -> *mut c_void {
    let face = wide("Microsoft YaHei UI");
    // SAFETY: valid font family name and parameters.
    unsafe {
        CreateFontW(
            -px(pt, scale),
            0,
            0,
            0,
            weight,
            0,
            0,
            0,
            DEFAULT_CHARSET,
            0,
            0,
            CLEARTYPE_QUALITY,
            0,
            face.as_ptr(),
        )
    }
}

pub fn draw_text(
    hdc: *mut c_void,
    text: &str,
    mut rc: RECT,
    font: *mut c_void,
    color: COLORREF,
    fmt: u32,
) {
    let w = wide(text);
    // SAFETY: hdc, font, and wide string live for the call.
    unsafe {
        let old_f = SelectObject(hdc, font);
        SetBkMode(hdc, TRANSPARENT);
        SetTextColor(hdc, color);
        DrawTextW(hdc, w.as_ptr(), (w.len().saturating_sub(1)) as i32, &mut rc, fmt);
        SelectObject(hdc, old_f);
    }
}

pub fn fill_rect(hdc: *mut c_void, rc: RECT, color: COLORREF) {
    // SAFETY: brush is deleted before returning.
    unsafe {
        let br = CreateSolidBrush(color);
        FillRect(hdc, &rc, br);
        DeleteObject(br);
    }
}

pub fn fill_round_rect(hdc: *mut c_void, rc: RECT, radius: i32, fill: COLORREF, border: Option<COLORREF>) {
    // SAFETY: GDI objects restored and deleted before returning.
    unsafe {
        let br = CreateSolidBrush(fill);
        let pen = match border {
            Some(c) => CreatePen(PS_SOLID, 1, c),
            None => CreatePen(PS_SOLID, 1, fill),
        };
        let old_b = SelectObject(hdc, br);
        let old_p = SelectObject(hdc, pen);
        RoundRect(hdc, rc.left, rc.top, rc.right, rc.bottom, radius * 2, radius * 2);
        SelectObject(hdc, old_b);
        SelectObject(hdc, old_p);
        DeleteObject(br);
        DeleteObject(pen);
    }
}

pub fn draw_hline(hdc: *mut c_void, x1: i32, x2: i32, y: i32, color: COLORREF) {
    // SAFETY: pen is restored and deleted.
    unsafe {
        let pen = CreatePen(PS_SOLID, 1, color);
        let old = SelectObject(hdc, pen);
        MoveToEx(hdc, x1, y, std::ptr::null_mut());
        LineTo(hdc, x2, y);
        SelectObject(hdc, old);
        DeleteObject(pen);
    }
}

pub fn draw_progress_bar(hdc: *mut c_void, rc: RECT, pct: f32, scale: f32, color: COLORREF) {
    let r = ((rc.bottom - rc.top) / 2).max(px(3, scale));
    fill_round_rect(hdc, rc, r, COL_TRACK, Some(COL_TRACK));
    let clamped = pct.clamp(0.0, 1.0);
    let fill_w = ((rc.right - rc.left) as f32 * clamped).round() as i32;
    if fill_w > 2 {
        let mut inner = rc;
        inner.right = (inner.left + fill_w.max(r * 2)).min(rc.right);
        fill_round_rect(hdc, inner, r, color, Some(color));
    }
}

pub fn draw_check_circle(hdc: *mut c_void, cx: i32, cy: i32, r: i32, color: COLORREF) {
    // SAFETY: GDI objects restored and deleted.
    unsafe {
        let bg = CreateSolidBrush(rgb(0xEC, 0xFD, 0xF3));
        let ring = CreatePen(PS_SOLID, 2, color);
        let ob = SelectObject(hdc, bg);
        let op = SelectObject(hdc, ring);
        Ellipse(hdc, cx - r, cy - r, cx + r, cy + r);
        MoveToEx(hdc, cx - r * 2 / 5, cy, std::ptr::null_mut());
        LineTo(hdc, cx - r / 10, cy + r * 3 / 10);
        LineTo(hdc, cx + r * 2 / 5, cy - r * 3 / 10);
        SelectObject(hdc, ob);
        SelectObject(hdc, op);
        DeleteObject(bg);
        DeleteObject(ring);
    }
}

pub fn draw_owner_button(dis: &DRAWITEMSTRUCT, text: &str, font: *mut c_void, primary: bool, scale: f32) {
    let pressed = dis.item_state & ODS_SELECTED != 0;
    let disabled = dis.item_state & ODS_DISABLED != 0;
    let (bg, border, fg) = if primary {
        if disabled {
            (rgb(0xBF, 0xDB, 0xFE), rgb(0xBF, 0xDB, 0xFE), rgb(0xFF, 0xFF, 0xFF))
        } else if pressed {
            (COL_ACCENT_PRESS, COL_ACCENT_PRESS, rgb(0xFF, 0xFF, 0xFF))
        } else {
            (COL_ACCENT, COL_ACCENT, rgb(0xFF, 0xFF, 0xFF))
        }
    } else if disabled {
        (rgb(0xF8, 0xFA, 0xFC), COL_LINE, COL_FAINT)
    } else if pressed {
        (COL_BTN_SEC_HOVER, rgb(0xCB, 0xD5, 0xE1), COL_TEXT)
    } else {
        (rgb(0xFF, 0xFF, 0xFF), rgb(0xD1, 0xD5, 0xDB), COL_TEXT)
    };
    fill_rect(dis.hdc, dis.rc_item, COL_FOOTER);
    fill_round_rect(dis.hdc, dis.rc_item, px(6, scale), bg, Some(border));
    draw_text(
        dis.hdc,
        text,
        dis.rc_item,
        font,
        fg,
        DT_CENTER | DT_VCENTER | DT_SINGLELINE,
    );
}

pub fn draw_header(
    hdc: *mut c_void,
    w: i32,
    s: f32,
    icon: *mut c_void,
    title: &str,
    sub: &str,
    steps: &[&str],
    active_step: usize,
    f_title: *mut c_void,
    f_sub: *mut c_void,
    f_step: *mut c_void,
) {
    let hdr_h = px(76, s);
    fill_rect(hdc, RECT { left: 0, top: 0, right: w, bottom: hdr_h }, COL_BG);
    if !icon.is_null() {
        // SAFETY: valid icon handle and hdc.
        unsafe {
            DrawIconEx(hdc, px(24, s), px(16, s), icon, px(44, s), px(44, s), 0, std::ptr::null_mut(), DI_NORMAL);
        }
    }
    draw_text(
        hdc,
        title,
        RECT { left: px(80, s), top: px(16, s), right: w - px(180, s), bottom: px(42, s) },
        f_title,
        COL_TEXT,
        DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
    );
    draw_text(
        hdc,
        sub,
        RECT { left: px(80, s), top: px(41, s), right: w - px(24, s), bottom: px(60, s) },
        f_sub,
        COL_MUTED,
        DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
    );
    // Subtle step indicator on top-right of header.
    let mut rx = w - px(24, s);
    for (i, label) in steps.iter().enumerate().rev() {
        let cell_w = px(56, s);
        let color = if i == active_step {
            COL_ACCENT
        } else if i < active_step {
            COL_TEXT
        } else {
            COL_FAINT
        };
        let text = if i < steps.len() - 1 {
            format!("{label}  ›")
        } else {
            (*label).to_string()
        };
        draw_text(
            hdc,
            &text,
            RECT { left: rx - cell_w, top: px(18, s), right: rx, bottom: px(36, s) },
            f_step,
            color,
            DT_RIGHT | DT_VCENTER | DT_SINGLELINE,
        );
        rx -= cell_w;
    }
    draw_hline(hdc, 0, w, hdr_h - 1, COL_LINE);
}

pub fn pick_folder(owner: HWND, title: &str) -> Option<PathBuf> {
    let title_w = wide(title);
    let mut display = vec![0u16; 260];
    let mut bi = BROWSEINFOW {
        hwnd_owner: owner,
        pidl_root: std::ptr::null(),
        display_name: display.as_mut_ptr(),
        title: title_w.as_ptr(),
        flags: BIF_RETURNONLYFSDIRS | BIF_NEWDIALOGSTYLE,
        lpfn: std::ptr::null(),
        lparam: 0,
        image: 0,
    };
    // SAFETY: standard Shell browse dialog.
    unsafe {
        let _ = CoInitializeEx(std::ptr::null(), 2);
        let pidl = SHBrowseForFolderW(&mut bi);
        if pidl.is_null() {
            return None;
        }
        let mut out = vec![0u16; 32768];
        let ok = SHGetPathFromIDListW(pidl, out.as_mut_ptr());
        CoTaskMemFree(pidl);
        if ok != 0 {
            let p = from_wide_buf(&out);
            if !p.is_empty() {
                return Some(PathBuf::from(p));
            }
        }
    }
    None
}

pub fn default_install_dir() -> PathBuf {
    std::env::var_os("LOCALAPPDATA")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(r"C:\Users\Default\AppData\Local"))
        .join("Programs")
        .join(APP_NAME)
}

pub fn user_data_dir() -> PathBuf {
    std::env::var_os("LOCALAPPDATA")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(r"C:\Users\Default\AppData\Local"))
        .join(APP_NAME)
}

pub fn create_shortcut(lnk_path: &Path, target: &Path, work_dir: &Path, desc: &str) {
    if let Some(parent) = lnk_path.parent() {
        let _ = std::fs::create_dir_all(parent);
    }
    let esc = |p: &str| p.replace('\'', "''");
    let script = format!(
        "$s=(New-Object -ComObject WScript.Shell).CreateShortcut('{}');$s.TargetPath='{}';$s.WorkingDirectory='{}';$s.IconLocation='{},0';$s.Description='{}';$s.Save()",
        esc(&lnk_path.to_string_lossy()),
        esc(&target.to_string_lossy()),
        esc(&work_dir.to_string_lossy()),
        esc(&target.to_string_lossy()),
        esc(desc),
    );
    let _ = Command::new("powershell")
        .args(["-NoProfile", "-WindowStyle", "Hidden", "-Command", &script])
        .creation_flags(CREATE_NO_WINDOW)
        .status();
}

pub fn desktop_shortcut_path() -> Option<PathBuf> {
    let profile = std::env::var_os("USERPROFILE")?;
    Some(PathBuf::from(profile).join("Desktop").join("XEHN.lnk"))
}

pub fn start_menu_shortcut_path() -> Option<PathBuf> {
    let appdata = std::env::var_os("APPDATA")?;
    Some(
        PathBuf::from(appdata)
            .join(r"Microsoft\Windows\Start Menu\Programs\XEHN\XEHN.lnk"),
    )
}

pub fn reg_add_sz(key: &str, name: &str, val: &str) {
    let _ = Command::new("reg")
        .args(["add", key, "/v", name, "/t", "REG_SZ", "/d", val, "/f"])
        .creation_flags(CREATE_NO_WINDOW)
        .status();
}

pub fn reg_add_dword(key: &str, name: &str, val: u32) {
    let _ = Command::new("reg")
        .args(["add", key, "/v", name, "/t", "REG_DWORD", "/d", &val.to_string(), "/f"])
        .creation_flags(CREATE_NO_WINDOW)
        .status();
}

pub fn register_uninstall(install_dir: &Path, est_kb: u32) {
    let key = format!(r"HKCU\{UNINSTALL_REG_KEY}");
    let exe = install_dir.join("xehn.exe");
    let uninst = install_dir.join("uninstall.exe");
    reg_add_sz(&key, "DisplayName", APP_NAME);
    reg_add_sz(&key, "DisplayVersion", APP_VERSION);
    reg_add_sz(&key, "Publisher", APP_NAME);
    reg_add_sz(&key, "InstallLocation", &install_dir.to_string_lossy());
    reg_add_sz(&key, "DisplayIcon", &format!("{},0", exe.to_string_lossy()));
    reg_add_sz(&key, "UninstallString", &format!("\"{}\"", uninst.to_string_lossy()));
    reg_add_dword(&key, "EstimatedSize", est_kb);
    reg_add_dword(&key, "NoModify", 1);
    reg_add_dword(&key, "NoRepair", 1);
}

pub fn remove_uninstall_reg() {
    let key = format!(r"HKCU\{UNINSTALL_REG_KEY}");
    let _ = Command::new("reg")
        .args(["delete", &key, "/f"])
        .creation_flags(CREATE_NO_WINDOW)
        .status();
}

pub fn kill_running_xehn() {
    for name in ["xehn.exe", "xcore-run.exe"] {
        let _ = Command::new("taskkill")
            .args(["/IM", name, "/F"])
            .creation_flags(CREATE_NO_WINDOW)
            .status();
    }
}

pub fn disable_local_proxy_if_set() {
    let key = r"HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings";
    if let Ok(out) = Command::new("reg")
        .args(["query", key, "/v", "ProxyServer"])
        .creation_flags(CREATE_NO_WINDOW)
        .output()
    {
        let txt = String::from_utf8_lossy(&out.stdout);
        if txt.contains("127.0.0.1:") {
            let _ = Command::new("reg")
                .args(["add", key, "/v", "ProxyEnable", "/t", "REG_DWORD", "/d", "0", "/f"])
                .creation_flags(CREATE_NO_WINDOW)
                .status();
        }
    }
}

pub fn load_app_icon(inst: HINSTANCE, size: i32) -> *mut c_void {
    // SAFETY: resource id 1 is compiled into both executables via installer.rc.
    unsafe { LoadImageW(inst, 1usize as *const u16, IMAGE_ICON, size, size, 0) }
}

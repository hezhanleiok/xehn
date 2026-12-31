//! XEHN native Windows Setup Wizard (`xehn-setup.exe`).
//! Reads an appended `XEHNINST1` gzip payload, extracts files smoothly on a
//! worker thread, installs `uninstall.exe`, creates optional shortcuts, and
//! registers the HKCU Uninstall entry — with zero console windows.

#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod common;

use std::ffi::c_void;
use std::fs::{self, File};
use std::io::{Read, Seek, SeekFrom, Write};
use std::os::windows::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};

use common::*;
use flate2::read::GzDecoder;
use windows_sys::Win32::Foundation::{HINSTANCE, HWND, LPARAM, RECT, WPARAM};
use windows_sys::Win32::System::LibraryLoader::GetModuleHandleW;
use windows_sys::Win32::UI::WindowsAndMessaging::{
    CreateWindowExW, DefWindowProcW, DispatchMessageW, GetMessageW, LoadCursorW,
    RegisterClassW, TranslateMessage, CW_USEDEFAULT, IDC_ARROW, MSG, SW_HIDE, SW_SHOW,
    WNDCLASSW, WS_CAPTION, WS_CHILD, WS_MINIMIZEBOX, WS_SYSMENU, WS_VISIBLE, WS_BORDER,
};

const WIN_W: i32 = 540;
const WIN_H: i32 = 380;

const ID_EDIT_PATH: i32 = 101;
const ID_BTN_BROWSE: i32 = 102;
const ID_CHK_DESKTOP: i32 = 103;
const ID_CHK_STARTMENU: i32 = 104;
const ID_CHK_LAUNCH: i32 = 105;
const ID_BTN_CANCEL: i32 = 201;
const ID_BTN_PRIMARY: i32 = 202;

struct ProgressState {
    target_pct: f32,
    shown_pct: f32,
    status: String,
    detail: String,
    done_ok: Option<Result<u32, String>>,
}

struct AppState {
    hwnd: HWND,
    scale: f32,
    page: usize, // 0 config, 1 installing, 2 done
    icon: *mut c_void,
    f_title: *mut c_void,
    f_body: *mut c_void,
    f_sub: *mut c_void,
    f_step: *mut c_void,
    f_btn: *mut c_void,
    edit_path: HWND,
    btn_browse: HWND,
    chk_desktop: HWND,
    chk_startmenu: HWND,
    chk_launch: HWND,
    btn_cancel: HWND,
    btn_primary: HWND,
    install_dir: PathBuf,
    opt_desktop: bool,
    opt_startmenu: bool,
    prog: Arc<Mutex<ProgressState>>,
    err_msg: String,
}

static mut STATE: *mut AppState = std::ptr::null_mut();

fn read_u16(r: &mut impl Read) -> std::io::Result<u16> {
    let mut b = [0u8; 2];
    r.read_exact(&mut b)?;
    Ok(u16::from_le_bytes(b))
}

fn read_u32(r: &mut impl Read) -> std::io::Result<u32> {
    let mut b = [0u8; 4];
    r.read_exact(&mut b)?;
    Ok(u32::from_le_bytes(b))
}

fn read_u64(r: &mut impl Read) -> std::io::Result<u64> {
    let mut b = [0u8; 8];
    r.read_exact(&mut b)?;
    Ok(u64::from_le_bytes(b))
}

fn extract_payload(
    install_dir: &Path,
    prog: &Arc<Mutex<ProgressState>>,
    hwnd_raw: usize,
) -> Result<u32, String> {
    let exe = std::env::current_exe().map_err(|e| format!("无法读取安装包路径: {e}"))?;
    let mut f = File::open(&exe).map_err(|e| format!("无法打开安装包: {e}"))?;
    let len = f.metadata().map_err(|e| e.to_string())?.len();
    if len < (8 + PAYLOAD_MAGIC.len()) as u64 {
        return Err("安装包未包含数据载荷（请使用 build-installer.ps1 打包）".into());
    }
    f.seek(SeekFrom::End(-((8 + PAYLOAD_MAGIC.len()) as i64)))
        .map_err(|e| e.to_string())?;
    let start_off = read_u64(&mut f).map_err(|e| e.to_string())?;
    let mut magic = [0u8; 9];
    f.read_exact(&mut magic).map_err(|e| e.to_string())?;
    if &magic != PAYLOAD_MAGIC || start_off >= len {
        return Err("安装包数据载荷无效或已损坏".into());
    }
    f.seek(SeekFrom::Start(start_off)).map_err(|e| e.to_string())?;
    let count = read_u32(&mut f).map_err(|e| format!("读取载荷头失败: {e}"))?;
    if count == 0 {
        return Err("安装包载荷为空".into());
    }
    fs::create_dir_all(install_dir).map_err(|e| format!("无法创建安装目录: {e}"))?;

    let mut total_bytes: u64 = 0;
    let mut done_bytes: u64 = 0;
    let mut entries: Vec<(String, u64, u64, u64)> = Vec::with_capacity(count as usize);
    for _ in 0..count {
        let plen = read_u16(&mut f).map_err(|e| e.to_string())? as usize;
        let mut pbuf = vec![0u8; plen];
        f.read_exact(&mut pbuf).map_err(|e| e.to_string())?;
        let rel = String::from_utf8(pbuf).map_err(|e| e.to_string())?;
        let raw_len = read_u64(&mut f).map_err(|e| e.to_string())?;
        let gz_len = read_u64(&mut f).map_err(|e| e.to_string())?;
        let data_off = f.stream_position().map_err(|e| e.to_string())?;
        f.seek(SeekFrom::Current(gz_len as i64)).map_err(|e| e.to_string())?;
        total_bytes = total_bytes.saturating_add(raw_len.max(1));
        entries.push((rel, raw_len, gz_len, data_off));
    }

    for (rel, raw_len, gz_len, data_off) in entries {
        if rel.contains("..") || Path::new(&rel).is_absolute() {
            return Err(format!("非法文件路径: {rel}"));
        }
        if let Ok(mut g) = prog.lock() {
            g.status = "正在安装程序文件…".into();
            g.detail = rel.clone();
        }
        unsafe { PostMessageW(hwnd_raw as HWND, WM_APP_PROGRESS, 0, 0) };

        let dest = install_dir.join(&rel);
        if let Some(parent) = dest.parent() {
            fs::create_dir_all(parent).map_err(|e| format!("创建目录失败 {}: {e}", parent.display()))?;
        }
        f.seek(SeekFrom::Start(data_off)).map_err(|e| e.to_string())?;
        let gz_reader = (&mut f).take(gz_len);
        let mut decoder = GzDecoder::new(gz_reader);
        let mut out = File::create(&dest).map_err(|e| format!("写入 {} 失败: {e}", dest.display()))?;
        let mut buf = [0u8; 64 * 1024];
        loop {
            let n = decoder.read(&mut buf).map_err(|e| format!("解压 {rel} 失败: {e}"))?;
            if n == 0 {
                break;
            }
            out.write_all(&buf[..n]).map_err(|e| format!("写入 {rel} 失败: {e}"))?;
            done_bytes = done_bytes.saturating_add(n as u64);
            let frac = 0.08 + 0.80 * (done_bytes as f32 / total_bytes.max(1) as f32);
            if let Ok(mut g) = prog.lock() {
                g.target_pct = frac.min(0.88);
            }
        }
        let _ = raw_len;
    }
    Ok((total_bytes / 1024).min(u32::MAX as u64) as u32)
}

fn run_install(
    hwnd: HWND,
    install_dir: PathBuf,
    desktop: bool,
    startmenu: bool,
    prog: Arc<Mutex<ProgressState>>,
) {
    let hwnd_raw = hwnd as usize;
    std::thread::spawn(move || {
        if let Ok(mut g) = prog.lock() {
            g.status = "正在准备安装环境…".into();
            g.detail = "关闭可能正在运行的旧版本".into();
            g.target_pct = 0.06;
        }
        unsafe { PostMessageW(hwnd_raw as HWND, WM_APP_PROGRESS, 0, 0) };
        kill_running_xehn();

        let res = extract_payload(&install_dir, &prog, hwnd_raw).map(|est_kb| {
            if let Ok(mut g) = prog.lock() {
                g.status = "正在创建快捷方式与卸载信息…".into();
                g.detail = "写入系统「应用」卸载项".into();
                g.target_pct = 0.92;
            }
            unsafe { PostMessageW(hwnd_raw as HWND, WM_APP_PROGRESS, 0, 0) };
            let exe = install_dir.join("xehn.exe");
            if desktop && let Some(lnk) = desktop_shortcut_path() {
                create_shortcut(&lnk, &exe, &install_dir, "XEHN");
            }
            if startmenu && let Some(lnk) = start_menu_shortcut_path() {
                create_shortcut(&lnk, &exe, &install_dir, "XEHN");
            }
            register_uninstall(&install_dir, est_kb);
            if let Ok(mut g) = prog.lock() {
                g.status = "安装完成".into();
                g.detail = install_dir.to_string_lossy().into_owned();
                g.target_pct = 1.0;
            }
            est_kb
        });

        if let Ok(mut g) = prog.lock() {
            g.done_ok = Some(res);
        }
        unsafe { PostMessageW(hwnd_raw as HWND, WM_APP_DONE, 0, 0) };
    });
}

unsafe fn set_page_visibility(st: &AppState) {
    let show = |h: HWND, vis: bool| {
        if !h.is_null() {
            unsafe { ShowWindow(h, if vis { SW_SHOW } else { SW_HIDE }) };
        }
    };
    match st.page {
        0 => {
            show(st.edit_path, true);
            show(st.btn_browse, true);
            show(st.chk_desktop, true);
            show(st.chk_startmenu, true);
            show(st.chk_launch, false);
            show(st.btn_cancel, true);
            unsafe {
                EnableWindow(st.btn_cancel, 1);
                EnableWindow(st.btn_primary, 1);
                SetWindowTextW(st.btn_primary, wide("立即安装").as_ptr());
                SetWindowTextW(st.btn_cancel, wide("取消").as_ptr());
            }
        }
        1 => {
            show(st.edit_path, false);
            show(st.btn_browse, false);
            show(st.chk_desktop, false);
            show(st.chk_startmenu, false);
            show(st.chk_launch, false);
            show(st.btn_cancel, true);
            unsafe {
                EnableWindow(st.btn_cancel, 0);
                EnableWindow(st.btn_primary, 0);
                SetWindowTextW(st.btn_primary, wide("安装中…").as_ptr());
            }
        }
        _ => {
            show(st.edit_path, false);
            show(st.btn_browse, false);
            show(st.chk_desktop, false);
            show(st.chk_startmenu, false);
            show(st.chk_launch, st.err_msg.is_empty());
            show(st.btn_cancel, false);
            unsafe {
                EnableWindow(st.btn_primary, 1);
                SetWindowTextW(st.btn_primary, wide("完成").as_ptr());
            }
        }
    }
    unsafe { InvalidateRect(st.hwnd, std::ptr::null(), 1) };
}

unsafe fn paint(st: &AppState, hdc_screen: *mut c_void) {
    let mut rc = RECT { left: 0, top: 0, right: 0, bottom: 0 };
    unsafe { GetClientRect(st.hwnd, &mut rc) };
    let w = rc.right - rc.left;
    let h = rc.bottom - rc.top;
    let s = st.scale;

    let mem_dc = unsafe { CreateCompatibleDC(hdc_screen) };
    let bmp = unsafe { CreateCompatibleBitmap(hdc_screen, w, h) };
    let old_bmp = unsafe { SelectObject(mem_dc, bmp) };

    fill_rect(mem_dc, rc, COL_BG);
    let sub = match st.page {
        0 => "选择安装位置与快捷方式选项",
        1 => "正在安装文件，请稍候…",
        _ if st.err_msg.is_empty() => "安装已顺利完成",
        _ => "安装未完成",
    };
    draw_header(
        mem_dc,
        w,
        s,
        st.icon,
        &format!("安装 XEHN {APP_VERSION}"),
        sub,
        &["配置", "安装", "完成"],
        st.page,
        st.f_title,
        st.f_sub,
        st.f_step,
    );

    let foot_y = h - px(56, s);
    fill_rect(mem_dc, RECT { left: 0, top: foot_y, right: w, bottom: h }, COL_FOOTER);
    draw_hline(mem_dc, 0, w, foot_y, COL_LINE);
    draw_text(
        mem_dc,
        &format!("v{APP_VERSION}"),
        RECT { left: px(24, s), top: foot_y, right: px(160, s), bottom: h },
        st.f_sub,
        COL_FAINT,
        DT_LEFT | DT_VCENTER | DT_SINGLELINE,
    );

    match st.page {
        0 => {
            draw_text(
                mem_dc,
                "安装目录",
                RECT { left: px(28, s), top: px(102, s), right: w - px(28, s), bottom: px(122, s) },
                st.f_body,
                COL_TEXT,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE,
            );
            draw_text(
                mem_dc,
                "将自动随包安装图形化卸载程序（uninstall.exe），升级安装不会覆盖已有用户配置与订阅。",
                RECT { left: px(28, s), top: px(266, s), right: w - px(28, s), bottom: px(306, s) },
                st.f_sub,
                COL_MUTED,
                DT_LEFT | DT_WORDBREAK,
            );
        }
        1 => {
            let (pct, status, detail) = st
                .prog
                .lock()
                .map(|g| (g.shown_pct, g.status.clone(), g.detail.clone()))
                .unwrap_or((0.0, String::new(), String::new()));
            draw_text(
                mem_dc,
                &status,
                RECT { left: px(28, s), top: px(136, s), right: w - px(96, s), bottom: px(158, s) },
                st.f_body,
                COL_TEXT,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE,
            );
            draw_text(
                mem_dc,
                &format!("{}%", (pct * 100.0).round() as i32),
                RECT { left: w - px(90, s), top: px(136, s), right: w - px(28, s), bottom: px(158, s) },
                st.f_body,
                COL_ACCENT,
                DT_RIGHT | DT_VCENTER | DT_SINGLELINE,
            );
            draw_progress_bar(
                mem_dc,
                RECT { left: px(28, s), top: px(170, s), right: w - px(28, s), bottom: px(180, s) },
                pct,
                s,
                COL_ACCENT,
            );
            draw_text(
                mem_dc,
                &detail,
                RECT { left: px(28, s), top: px(194, s), right: w - px(28, s), bottom: px(216, s) },
                st.f_sub,
                COL_MUTED,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
            );
        }
        _ => {
            if st.err_msg.is_empty() {
                draw_check_circle(mem_dc, px(48, s), px(140, s), px(18, s), COL_OK);
                draw_text(
                    mem_dc,
                    &format!("XEHN {APP_VERSION} 已成功安装"),
                    RECT { left: px(78, s), top: px(120, s), right: w - px(28, s), bottom: px(146, s) },
                    st.f_title,
                    COL_TEXT,
                    DT_LEFT | DT_VCENTER | DT_SINGLELINE,
                );
                draw_text(
                    mem_dc,
                    &format!("安装位置：{}", st.install_dir.display()),
                    RECT { left: px(78, s), top: px(148, s), right: w - px(28, s), bottom: px(168, s) },
                    st.f_sub,
                    COL_MUTED,
                    DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
                );
                draw_text(
                    mem_dc,
                    "后续可在 Windows「设置 → 应用 → 已安装的应用」或安装目录中的 uninstall.exe 启动卸载向导。",
                    RECT { left: px(28, s), top: px(202, s), right: w - px(28, s), bottom: px(236, s) },
                    st.f_sub,
                    COL_MUTED,
                    DT_LEFT | DT_WORDBREAK,
                );
            } else {
                draw_text(
                    mem_dc,
                    "安装失败",
                    RECT { left: px(28, s), top: px(122, s), right: w - px(28, s), bottom: px(148, s) },
                    st.f_title,
                    COL_ERR,
                    DT_LEFT | DT_VCENTER | DT_SINGLELINE,
                );
                draw_text(
                    mem_dc,
                    &st.err_msg,
                    RECT { left: px(28, s), top: px(158, s), right: w - px(28, s), bottom: px(250, s) },
                    st.f_body,
                    COL_TEXT,
                    DT_LEFT | DT_WORDBREAK,
                );
            }
        }
    }

    unsafe {
        BitBlt(hdc_screen, 0, 0, w, h, mem_dc, 0, 0, SRCCOPY);
        SelectObject(mem_dc, old_bmp);
        DeleteObject(bmp);
        DeleteDC(mem_dc);
    }
}

unsafe extern "system" fn wnd_proc(hwnd: HWND, msg: u32, wp: WPARAM, lp: LPARAM) -> isize {
    let st_ptr = unsafe { STATE };
    if st_ptr.is_null() {
        return unsafe { DefWindowProcW(hwnd, msg, wp, lp) };
    }
    let st = unsafe { &mut *st_ptr };

    match msg {
        WM_ERASEBKGND => 1,
        WM_PAINT => {
            let mut ps = unsafe { std::mem::zeroed::<PAINTSTRUCT>() };
            let hdc = unsafe { BeginPaint(hwnd, &mut ps) };
            unsafe { paint(st, hdc) };
            unsafe { EndPaint(hwnd, &ps) };
            0
        }
        WM_CTLCOLORSTATIC | WM_CTLCOLORBTN => {
            let hdc = wp as *mut c_void;
            unsafe {
                SetBkColor(hdc, COL_BG);
                SetTextColor(hdc, COL_TEXT);
                GetStockObject(0) as isize // WHITE_BRUSH
            }
        }
        WM_CTLCOLOREDIT => {
            let hdc = wp as *mut c_void;
            unsafe {
                SetBkColor(hdc, COL_BG);
                SetTextColor(hdc, COL_TEXT);
                GetStockObject(0) as isize
            }
        }
        WM_DRAWITEM => {
            let dis = unsafe { &*(lp as *const DRAWITEMSTRUCT) };
            match dis.ctl_id as i32 {
                ID_BTN_BROWSE => draw_owner_button(dis, "浏览...", st.f_btn, false, st.scale),
                ID_BTN_CANCEL => draw_owner_button(dis, "取消", st.f_btn, false, st.scale),
                ID_BTN_PRIMARY => {
                    let lbl = match st.page {
                        0 => "立即安装",
                        1 => "安装中…",
                        _ => "完成",
                    };
                    draw_owner_button(dis, lbl, st.f_btn, true, st.scale);
                }
                _ => {}
            }
            1
        }
        WM_COMMAND => {
            let id = (wp & 0xFFFF) as i32;
            match id {
                ID_BTN_BROWSE if st.page == 0 => {
                    if let Some(dir) = pick_folder(hwnd, "选择 XEHN 安装目录") {
                        let chosen = if dir
                            .file_name()
                            .is_some_and(|n| n.to_string_lossy().eq_ignore_ascii_case(APP_NAME))
                        {
                            dir
                        } else {
                            dir.join(APP_NAME)
                        };
                        st.install_dir = chosen.clone();
                        unsafe {
                            SetWindowTextW(st.edit_path, wide(&chosen.to_string_lossy()).as_ptr());
                        }
                    }
                }
                ID_BTN_CANCEL if st.page != 1 => {
                    unsafe { DestroyWindow(hwnd) };
                }
                ID_BTN_PRIMARY => match st.page {
                    0 => {
                        let mut buf = vec![0u16; 1024];
                        let n = unsafe { GetWindowTextW(st.edit_path, buf.as_mut_ptr(), 1024) };
                        let p = String::from_utf16_lossy(&buf[..n.max(0) as usize]).trim().to_string();
                        if p.is_empty() {
                            return 0;
                        }
                        st.install_dir = PathBuf::from(p);
                        st.opt_desktop = unsafe { SendMessageW(st.chk_desktop, BM_GETCHECK, 0, 0) } == BST_CHECKED as isize;
                        st.opt_startmenu = unsafe { SendMessageW(st.chk_startmenu, BM_GETCHECK, 0, 0) } == BST_CHECKED as isize;
                        st.page = 1;
                        unsafe { set_page_visibility(st) };
                        unsafe { SetTimer(hwnd, 1, 30, std::ptr::null()) };
                        run_install(
                            hwnd,
                            st.install_dir.clone(),
                            st.opt_desktop,
                            st.opt_startmenu,
                            st.prog.clone(),
                        );
                    }
                    2 => {
                        if st.err_msg.is_empty() {
                            let launch = unsafe { SendMessageW(st.chk_launch, BM_GETCHECK, 0, 0) } == BST_CHECKED as isize;
                            if launch {
                                let exe = st.install_dir.join("xehn.exe");
                                if exe.is_file() {
                                    let _ = Command::new(&exe)
                                        .current_dir(&st.install_dir)
                                        .creation_flags(0x0000_0008) // DETACHED_PROCESS
                                        .spawn();
                                }
                            }
                        }
                        unsafe { DestroyWindow(hwnd) };
                    }
                    _ => {}
                },
                _ => {}
            }
            0
        }
        WM_TIMER => {
            if let Ok(mut g) = st.prog.lock() {
                let diff = g.target_pct - g.shown_pct;
                if diff > 0.002 {
                    g.shown_pct += diff * 0.22 + 0.004;
                    if g.shown_pct > g.target_pct {
                        g.shown_pct = g.target_pct;
                    }
                }
            }
            unsafe { InvalidateRect(hwnd, std::ptr::null(), 0) };
            0
        }
        WM_APP_PROGRESS => {
            unsafe { InvalidateRect(hwnd, std::ptr::null(), 0) };
            0
        }
        WM_APP_DONE => {
            let done = st.prog.lock().ok().and_then(|mut g| g.done_ok.take());
            if let Some(Err(e)) = done {
                st.err_msg = e;
            }
            if let Ok(mut g) = st.prog.lock() {
                g.shown_pct = 1.0;
                g.target_pct = 1.0;
            }
            unsafe { KillTimer(hwnd, 1) };
            st.page = 2;
            unsafe { set_page_visibility(st) };
            0
        }
        WM_CLOSE => {
            if st.page != 1 {
                unsafe { DestroyWindow(hwnd) };
            }
            0
        }
        WM_DESTROY => {
            unsafe { PostQuitMessage(0) };
            0
        }
        _ => unsafe { DefWindowProcW(hwnd, msg, wp, lp) },
    }
}

fn main() {
    let inst: HINSTANCE = unsafe { GetModuleHandleW(std::ptr::null()) };
    let cls_name = wide("XEHNSetupWizard");
    let wc = WNDCLASSW {
        style: 0,
        lpfnWndProc: Some(wnd_proc),
        cbClsExtra: 0,
        cbWndExtra: 0,
        hInstance: inst,
        hIcon: load_app_icon(inst, 32),
        hCursor: unsafe { LoadCursorW(std::ptr::null_mut(), IDC_ARROW) },
        hbrBackground: std::ptr::null_mut(),
        lpszMenuName: std::ptr::null(),
        lpszClassName: cls_name.as_ptr(),
    };
    unsafe { RegisterClassW(&wc) };

    let style = WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX;
    let hwnd = unsafe {
        CreateWindowExW(
            0,
            cls_name.as_ptr(),
            wide(&format!("安装 XEHN {APP_VERSION}")).as_ptr(),
            style,
            CW_USEDEFAULT,
            CW_USEDEFAULT,
            WIN_W,
            WIN_H,
            std::ptr::null_mut(),
            std::ptr::null_mut(),
            inst,
            std::ptr::null(),
        )
    };
    if hwnd.is_null() {
        return;
    }

    let s = dpi_scale(hwnd);
    let mut rc = RECT { left: 0, top: 0, right: px(WIN_W, s), bottom: px(WIN_H, s) };
    unsafe { AdjustWindowRectEx(&mut rc, style, 0, 0) };
    let win_w = rc.right - rc.left;
    let win_h = rc.bottom - rc.top;
    let sx = (unsafe { GetSystemMetrics(0) } - win_w) / 2;
    let sy = (unsafe { GetSystemMetrics(1) } - win_h) / 2;
    unsafe { SetWindowPos(hwnd, std::ptr::null_mut(), sx.max(0), sy.max(0), win_w, win_h, 0x0004) };

    let w = px(WIN_W, s);
    let h = px(WIN_H, s);
    let foot_y = h - px(56, s);
    let f_title = make_font(15, FW_BOLD, s);
    let f_body = make_font(12, FW_NORMAL, s);
    let f_sub = make_font(11, FW_NORMAL, s);
    let f_step = make_font(10, FW_SEMIBOLD, s);
    let f_btn = make_font(12, FW_SEMIBOLD, s);

    let install_dir = default_install_dir();
    let ctrl = |cls: &str, text: &str, st: u32, x: i32, y: i32, cw: i32, ch: i32, id: i32| -> HWND {
        let hwnd_c = unsafe {
            CreateWindowExW(
                0,
                wide(cls).as_ptr(),
                wide(text).as_ptr(),
                WS_CHILD | WS_VISIBLE | st,
                px(x, s),
                px(y, s),
                px(cw, s),
                px(ch, s),
                hwnd,
                id as usize as *mut c_void,
                inst,
                std::ptr::null(),
            )
        };
        unsafe { SendMessageW(hwnd_c, WM_SETFONT, f_body as usize, 1) };
        hwnd_c
    };

    let edit_path = ctrl(
        "EDIT",
        &install_dir.to_string_lossy(),
        WS_BORDER | WS_TABSTOP | ES_AUTOHSCROLL,
        28,
        128,
        WIN_W - 28 - 28 - 94,
        30,
        ID_EDIT_PATH,
    );
    let btn_browse = ctrl("BUTTON", "浏览...", WS_TABSTOP | BS_OWNERDRAW, WIN_W - 28 - 84, 128, 84, 30, ID_BTN_BROWSE);
    let chk_desktop = ctrl("BUTTON", "创建桌面快捷方式", WS_TABSTOP | BS_AUTOCHECKBOX, 28, 178, 260, 24, ID_CHK_DESKTOP);
    let chk_startmenu = ctrl("BUTTON", "创建开始菜单快捷方式", WS_TABSTOP | BS_AUTOCHECKBOX, 28, 208, 260, 24, ID_CHK_STARTMENU);
    let chk_launch = ctrl("BUTTON", "立即启动 XEHN", WS_TABSTOP | BS_AUTOCHECKBOX, 28, 256, 260, 24, ID_CHK_LAUNCH);
    let btn_cancel = ctrl(
        "BUTTON",
        "取消",
        WS_TABSTOP | BS_OWNERDRAW,
        (w - px(24 + 98 + 10 + 84, s)) as i32 * 100 / (s * 100.0) as i32,
        ((foot_y + px(12, s)) as f32 / s).round() as i32,
        84,
        32,
        ID_BTN_CANCEL,
    );
    let btn_primary = ctrl(
        "BUTTON",
        "立即安装",
        WS_TABSTOP | BS_OWNERDRAW,
        ((w - px(24 + 98, s)) as f32 / s).round() as i32,
        ((foot_y + px(12, s)) as f32 / s).round() as i32,
        98,
        32,
        ID_BTN_PRIMARY,
    );

    unsafe {
        SendMessageW(chk_desktop, BM_SETCHECK, BST_CHECKED, 0);
        SendMessageW(chk_startmenu, BM_SETCHECK, BST_CHECKED, 0);
        SendMessageW(chk_launch, BM_SETCHECK, BST_CHECKED, 0);
    }

    let boxed = Box::new(AppState {
        hwnd,
        scale: s,
        page: 0,
        icon: load_app_icon(inst, px(44, s)),
        f_title,
        f_body,
        f_sub,
        f_step,
        f_btn,
        edit_path,
        btn_browse,
        chk_desktop,
        chk_startmenu,
        chk_launch,
        btn_cancel,
        btn_primary,
        install_dir,
        opt_desktop: true,
        opt_startmenu: true,
        prog: Arc::new(Mutex::new(ProgressState {
            target_pct: 0.0,
            shown_pct: 0.0,
            status: String::new(),
            detail: String::new(),
            done_ok: None,
        })),
        err_msg: String::new(),
    });
    let st_ptr = Box::into_raw(boxed);
    unsafe {
        STATE = st_ptr;
        set_page_visibility(&*st_ptr);
        ShowWindow(hwnd, SW_SHOW);
    }

    let mut msg = unsafe { std::mem::zeroed::<MSG>() };
    while unsafe { GetMessageW(&mut msg, std::ptr::null_mut(), 0, 0) } > 0 {
        unsafe {
            TranslateMessage(&msg);
            DispatchMessageW(&msg);
        }
    }
    let _ = unsafe { Box::from_raw(st_ptr) };
}

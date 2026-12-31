//! XEHN native Windows GUI Uninstaller Wizard (`uninstall.exe`).
//! Multi-step confirmation -> animated progress -> completion, with zero black
//! console windows and hidden self-removal of the install directory on exit.

#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod common;

use std::ffi::c_void;
use std::fs;
use std::os::windows::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use common::*;
use windows_sys::Win32::Foundation::{HINSTANCE, HWND, LPARAM, RECT, WPARAM};
use windows_sys::Win32::System::LibraryLoader::GetModuleHandleW;
use windows_sys::Win32::UI::WindowsAndMessaging::{
    CreateWindowExW, DefWindowProcW, DispatchMessageW, GetMessageW, LoadCursorW,
    RegisterClassW, TranslateMessage, CW_USEDEFAULT, IDC_ARROW, MSG, SW_HIDE, SW_SHOW,
    WNDCLASSW, WS_CAPTION, WS_CHILD, WS_MINIMIZEBOX, WS_SYSMENU, WS_VISIBLE,
};

const WIN_W: i32 = 520;
const WIN_H: i32 = 350;

const ID_CHK_DATA: i32 = 101;
const ID_BTN_CANCEL: i32 = 201;
const ID_BTN_PRIMARY: i32 = 202;

struct ProgressState {
    target_pct: f32,
    shown_pct: f32,
    status: String,
    detail: String,
    done: bool,
}

struct AppState {
    hwnd: HWND,
    scale: f32,
    page: usize, // 0 confirm, 1 uninstalling, 2 done
    icon: *mut c_void,
    f_title: *mut c_void,
    f_body: *mut c_void,
    f_sub: *mut c_void,
    f_step: *mut c_void,
    f_btn: *mut c_void,
    chk_data: HWND,
    btn_cancel: HWND,
    btn_primary: HWND,
    install_dir: PathBuf,
    remove_data: bool,
    prog: Arc<Mutex<ProgressState>>,
}

static mut STATE: *mut AppState = std::ptr::null_mut();

fn detect_install_dir() -> PathBuf {
    std::env::current_exe()
        .ok()
        .and_then(|p| p.parent().map(|d| d.to_path_buf()))
        .unwrap_or_else(default_install_dir)
}

fn schedule_self_cleanup(install_dir: &Path) {
    // Only delete when we appear to live in a real XEHN install directory.
    if install_dir.parent().is_none() {
        return;
    }
    let marker = install_dir.join("uninstall.exe");
    if !marker.is_file() {
        return;
    }
    let dir_s = install_dir.to_string_lossy().replace('"', "");
    if dir_s.len() <= 3 || dir_s.ends_with(':') || dir_s.ends_with(":\\") {
        return;
    }
    let raw = format!("/C ping -n 2 127.0.0.1 >nul & rmdir /s /q \"{dir_s}\"");
    let _ = Command::new("cmd.exe")
        .raw_arg(&raw)
        .creation_flags(CREATE_NO_WINDOW)
        .spawn();
}

fn run_uninstall(
    hwnd: HWND,
    install_dir: PathBuf,
    remove_data: bool,
    prog: Arc<Mutex<ProgressState>>,
) {
    let hwnd_raw = hwnd as usize;
    let set_step = move |prog: &Arc<Mutex<ProgressState>>, pct: f32, status: &str, detail: &str| {
        if let Ok(mut g) = prog.lock() {
            g.target_pct = pct;
            g.status = status.into();
            g.detail = detail.into();
        }
        unsafe { PostMessageW(hwnd_raw as HWND, WM_APP_PROGRESS, 0, 0) };
    };

    std::thread::spawn(move || {
        set_step(&prog, 0.15, "正在关闭运行中的 XEHN…", "结束主程序与内置内核进程");
        kill_running_xehn();
        std::thread::sleep(Duration::from_millis(260));

        set_step(&prog, 0.35, "正在还原系统代理设置…", "清理残留的本地代理配置");
        disable_local_proxy_if_set();
        std::thread::sleep(Duration::from_millis(220));

        set_step(&prog, 0.55, "正在移除快捷方式与卸载注册表项…", "桌面快捷方式 / 开始菜单 / HKCU Uninstall");
        if let Some(lnk) = desktop_shortcut_path() {
            let _ = fs::remove_file(lnk);
        }
        if let Some(lnk) = start_menu_shortcut_path() {
            let _ = fs::remove_file(&lnk);
            if let Some(p) = lnk.parent() {
                let _ = fs::remove_dir(p);
            }
        }
        remove_uninstall_reg();
        std::thread::sleep(Duration::from_millis(220));

        set_step(&prog, 0.78, "正在清理程序文件…", &install_dir.to_string_lossy());
        let self_exe = std::env::current_exe().ok();
        if let Ok(rd) = fs::read_dir(&install_dir) {
            for ent in rd.flatten() {
                let path = ent.path();
                if self_exe.as_ref().is_some_and(|s| s == &path) {
                    continue;
                }
                if path.is_dir() {
                    let _ = fs::remove_dir_all(&path);
                } else {
                    let _ = fs::remove_file(&path);
                }
            }
        }
        std::thread::sleep(Duration::from_millis(220));

        if remove_data {
            let data = user_data_dir();
            set_step(&prog, 0.92, "正在移除用户配置与缓存…", &data.to_string_lossy());
            let _ = fs::remove_dir_all(&data);
            std::thread::sleep(Duration::from_millis(200));
        }

        if let Ok(mut g) = prog.lock() {
            g.target_pct = 1.0;
            g.status = "卸载完成".into();
            g.detail = "已清理完毕".into();
            g.done = true;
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
            show(st.chk_data, true);
            show(st.btn_cancel, true);
            unsafe {
                EnableWindow(st.btn_cancel, 1);
                EnableWindow(st.btn_primary, 1);
                SetWindowTextW(st.btn_primary, wide("下一步").as_ptr());
                SetWindowTextW(st.btn_cancel, wide("取消").as_ptr());
            }
        }
        1 => {
            show(st.chk_data, false);
            show(st.btn_cancel, true);
            unsafe {
                EnableWindow(st.btn_cancel, 0);
                EnableWindow(st.btn_primary, 0);
                SetWindowTextW(st.btn_primary, wide("卸载中…").as_ptr());
            }
        }
        _ => {
            show(st.chk_data, false);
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
        0 => "向导将从您的计算机中移除 XEHN",
        1 => "正在卸载，请稍候…",
        _ => "卸载已顺利完成",
    };
    draw_header(
        mem_dc,
        w,
        s,
        st.icon,
        "卸载 XEHN",
        sub,
        &["确认", "卸载", "完成"],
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
                &format!("将卸载安装目录：{}", st.install_dir.display()),
                RECT { left: px(28, s), top: px(108, s), right: w - px(28, s), bottom: px(132, s) },
                st.f_body,
                COL_TEXT,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
            );
            draw_text(
                mem_dc,
                "卸载过程中将自动关闭正在运行的 XEHN，还原系统代理设置，并移除快捷方式与卸载注册表项。",
                RECT { left: px(28, s), top: px(140, s), right: w - px(28, s), bottom: px(182, s) },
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
                RECT { left: px(28, s), top: px(124, s), right: w - px(96, s), bottom: px(146, s) },
                st.f_body,
                COL_TEXT,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE,
            );
            draw_text(
                mem_dc,
                &format!("{}%", (pct * 100.0).round() as i32),
                RECT { left: w - px(90, s), top: px(124, s), right: w - px(28, s), bottom: px(146, s) },
                st.f_body,
                COL_ACCENT,
                DT_RIGHT | DT_VCENTER | DT_SINGLELINE,
            );
            draw_progress_bar(
                mem_dc,
                RECT { left: px(28, s), top: px(158, s), right: w - px(28, s), bottom: px(168, s) },
                pct,
                s,
                COL_ACCENT,
            );
            draw_text(
                mem_dc,
                &detail,
                RECT { left: px(28, s), top: px(182, s), right: w - px(28, s), bottom: px(204, s) },
                st.f_sub,
                COL_MUTED,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE | DT_END_ELLIPSIS,
            );
        }
        _ => {
            draw_check_circle(mem_dc, px(48, s), px(136, s), px(18, s), COL_OK);
            draw_text(
                mem_dc,
                "XEHN 已从这台计算机移除",
                RECT { left: px(78, s), top: px(116, s), right: w - px(28, s), bottom: px(142, s) },
                st.f_title,
                COL_TEXT,
                DT_LEFT | DT_VCENTER | DT_SINGLELINE,
            );
            let note = if st.remove_data {
                "程序文件及本地用户配置、账号与缓存均已清除。点击「完成」关闭向导并清理剩余目录。"
            } else {
                "程序文件已移除，本地用户配置与订阅数据已保留（%LOCALAPPDATA%\\XEHN）。点击「完成」关闭向导。"
            };
            draw_text(
                mem_dc,
                note,
                RECT { left: px(28, s), top: px(178, s), right: w - px(28, s), bottom: px(228, s) },
                st.f_sub,
                COL_MUTED,
                DT_LEFT | DT_WORDBREAK,
            );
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
                GetStockObject(0) as isize
            }
        }
        WM_DRAWITEM => {
            let dis = unsafe { &*(lp as *const DRAWITEMSTRUCT) };
            match dis.ctl_id as i32 {
                ID_BTN_CANCEL => draw_owner_button(dis, "取消", st.f_btn, false, st.scale),
                ID_BTN_PRIMARY => {
                    let lbl = match st.page {
                        0 => "下一步",
                        1 => "卸载中…",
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
                ID_BTN_CANCEL if st.page != 1 => {
                    unsafe { DestroyWindow(hwnd) };
                }
                ID_BTN_PRIMARY => match st.page {
                    0 => {
                        st.remove_data = unsafe { SendMessageW(st.chk_data, BM_GETCHECK, 0, 0) } == BST_CHECKED as isize;
                        st.page = 1;
                        unsafe { set_page_visibility(st) };
                        unsafe { SetTimer(hwnd, 1, 30, std::ptr::null()) };
                        run_uninstall(hwnd, st.install_dir.clone(), st.remove_data, st.prog.clone());
                    }
                    2 => {
                        schedule_self_cleanup(&st.install_dir);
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
                    g.shown_pct += diff * 0.18 + 0.004;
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
            if st.page == 2 {
                schedule_self_cleanup(&st.install_dir);
            }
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
    let cls_name = wide("XEHNUninstallWizard");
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
            wide("卸载 XEHN").as_ptr(),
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

    let f_title = make_font(15, FW_BOLD, s);
    let f_body = make_font(12, FW_NORMAL, s);
    let f_sub = make_font(11, FW_NORMAL, s);
    let f_step = make_font(10, FW_SEMIBOLD, s);
    let f_btn = make_font(12, FW_SEMIBOLD, s);
    let foot_y = WIN_H - 56;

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

    let chk_data = ctrl(
        "BUTTON",
        "同时删除本地配置、账号与订阅数据（%LOCALAPPDATA%\\XEHN）",
        WS_TABSTOP | BS_AUTOCHECKBOX,
        28,
        196,
        WIN_W - 56,
        26,
        ID_CHK_DATA,
    );
    let btn_cancel = ctrl("BUTTON", "取消", WS_TABSTOP | BS_OWNERDRAW, WIN_W - 24 - 98 - 10 - 84, foot_y + 12, 84, 32, ID_BTN_CANCEL);
    let btn_primary = ctrl("BUTTON", "下一步", WS_TABSTOP | BS_OWNERDRAW, WIN_W - 24 - 98, foot_y + 12, 98, 32, ID_BTN_PRIMARY);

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
        chk_data,
        btn_cancel,
        btn_primary,
        install_dir: detect_install_dir(),
        remove_data: false,
        prog: Arc::new(Mutex::new(ProgressState {
            target_pct: 0.0,
            shown_pct: 0.0,
            status: String::new(),
            detail: String::new(),
            done: false,
        })),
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

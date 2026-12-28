//! Minimal Win32 clipboard helper (CF_UNICODETEXT) used by the logs page's
//! 复制 action.

use windows_sys::Win32::Foundation::{GlobalFree, HANDLE};
use windows_sys::Win32::System::DataExchange::{
    CloseClipboard, EmptyClipboard, GetClipboardData, OpenClipboard, SetClipboardData,
};
use windows_sys::Win32::System::Memory::{GMEM_MOVEABLE, GlobalAlloc, GlobalLock, GlobalUnlock};
use windows_sys::Win32::System::Ole::CF_UNICODETEXT;

fn open_clipboard() -> Result<(), String> {
    for _ in 0..12 {
        // SAFETY: a null owner window is valid for OpenClipboard.
        if unsafe { OpenClipboard(std::ptr::null_mut()) } != 0 {
            return Ok(());
        }
        std::thread::sleep(std::time::Duration::from_millis(15));
    }
    Err("OpenClipboard failed (clipboard busy)".into())
}

/// Replace the clipboard contents with `text`.
pub fn set_clipboard_text(text: &str) -> Result<(), String> {
    open_clipboard()?;
    // SAFETY: the clipboard is open on this thread.
    if unsafe { EmptyClipboard() } == 0 {
        // SAFETY: balance the open above.
        unsafe { CloseClipboard() };
        return Err("EmptyClipboard failed".into());
    }
    let wide: Vec<u16> = text.encode_utf16().chain(std::iter::once(0)).collect();
    let bytes = wide.len() * 2;
    // SAFETY: allocating movable global memory of the given size.
    let hglobal = unsafe { GlobalAlloc(GMEM_MOVEABLE, bytes) };
    if hglobal.is_null() {
        // SAFETY: balance the open above.
        unsafe { CloseClipboard() };
        return Err("GlobalAlloc failed".into());
    }
    // SAFETY: `hglobal` is a valid global memory handle.
    let ptr = unsafe { GlobalLock(hglobal) };
    if ptr.is_null() {
        // SAFETY: free our allocation and close the clipboard.
        unsafe {
            GlobalUnlock(hglobal);
            GlobalFree(hglobal);
            CloseClipboard();
        }
        return Err("GlobalLock failed".into());
    }
    // SAFETY: the locked block is at least `bytes` bytes; source is `bytes` bytes.
    unsafe {
        std::ptr::copy_nonoverlapping(wide.as_ptr().cast::<u8>(), ptr.cast::<u8>(), bytes);
        GlobalUnlock(hglobal);
    }
    // SAFETY: on success SetClipboardData takes ownership of `hglobal`.
    let ok = unsafe { SetClipboardData(CF_UNICODETEXT as u32, hglobal as HANDLE) };
    // SAFETY: close the clipboard opened above.
    unsafe { CloseClipboard() };
    if ok.is_null() {
        // SAFETY: ownership stayed with us on failure.
        unsafe { GlobalFree(hglobal) };
        return Err("SetClipboardData failed".into());
    }
    Ok(())
}

/// Read the clipboard as text (empty when it holds no text or cannot be opened).
pub fn get_clipboard_text() -> String {
    if open_clipboard().is_err() {
        return String::new();
    }
    // SAFETY: the clipboard is open; a null return means no such format.
    let handle = unsafe { GetClipboardData(CF_UNICODETEXT as u32) };
    let mut out = String::new();
    if !handle.is_null() {
        // SAFETY: the handle is a valid global memory block owned by the clipboard.
        let ptr = unsafe { GlobalLock(handle as _) };
        if !ptr.is_null() {
            let wide = ptr.cast::<u16>();
            let mut len = 0usize;
            // SAFETY: the CF_UNICODETEXT block is NUL-terminated UTF-16.
            unsafe {
                while *wide.add(len) != 0 {
                    len += 1;
                }
                out = String::from_utf16_lossy(std::slice::from_raw_parts(wide, len));
                GlobalUnlock(handle as _);
            }
        }
    }
    // SAFETY: close the clipboard opened above.
    unsafe { CloseClipboard() };
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn clipboard_roundtrip() {
        let previous = get_clipboard_text();
        set_clipboard_text("xehn 剪贴板测试 123").expect("set clipboard");
        assert_eq!(get_clipboard_text(), "xehn 剪贴板测试 123");
        if !previous.is_empty() {
            let _ = set_clipboard_text(&previous);
        }
    }
}

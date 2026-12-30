//! 自绘一体化窗口栏的原生外壳协同：
//! - Windows 11：同步 DWM 1px 外框色（DWMWA_BORDER_COLOR）与顶部 1px 非客户区防闪烁底色（DWMWA_CAPTION_COLOR），
//!   同时提供右键系统菜单（还原/移动/大小/最小化/最大化/关闭）以保持完整原生手感；
//! - 保留窗口标题和任务栏图标（不清空 WM_SETICON 或窗口名），仅抑制非客户区品牌绘制作为兜底。

/// 将 `#RRGGBB`（忽略前后空白与大小写）转为 Win32 `COLORREF`（`0x00BBGGRR`）。
pub fn parse_hex_colorref(hex: &str) -> Option<u32> {
    let raw = hex.trim().strip_prefix('#')?;
    if raw.len() != 6 || !raw.is_ascii() {
        return None;
    }
    let r = u8::from_str_radix(&raw[0..2], 16).ok()?;
    let g = u8::from_str_radix(&raw[2..4], 16).ok()?;
    let b = u8::from_str_radix(&raw[4..6], 16).ok()?;
    Some((r as u32) | ((g as u32) << 8) | ((b as u32) << 16))
}

#[cfg(windows)]
pub fn hide_branding(window: &tauri::WebviewWindow) -> Result<(), Box<dyn std::error::Error>> {
    use std::mem::size_of;
    use windows::Win32::Foundation::HWND;
    use windows::Win32::UI::Controls::{
        SetWindowThemeAttribute, WTA_NONCLIENT, WTA_OPTIONS, WTNCA_NODRAWCAPTION, WTNCA_NODRAWICON,
    };

    let hwnd = HWND(window.hwnd()?.0);
    let flags = WTNCA_NODRAWCAPTION | WTNCA_NODRAWICON;
    let options = WTA_OPTIONS {
        dwFlags: flags,
        dwMask: flags,
    };
    // 不清空窗口标题或 WM_SETICON：任务切换、无障碍名称和主题图标仍使用 Ferry。
    // https://learn.microsoft.com/windows/win32/controls/wtnca
    unsafe {
        SetWindowThemeAttribute(
            hwnd,
            WTA_NONCLIENT,
            (&options as *const WTA_OPTIONS).cast(),
            size_of::<WTA_OPTIONS>() as u32,
        )?;
    }
    Ok(())
}

/// 同步 Windows 11 DWM 非客户区色板（1px 顶部 inset 底色与 1px 外描边色），
/// 在 Windows 10 或不支持的系统版本上静默降级，不报错。
#[tauri::command]
pub fn sync_window_chrome(
    webview: tauri::Webview,
    app: tauri::AppHandle,
    caption_color: Option<String>,
    border_color: Option<String>,
) -> Result<(), String> {
    crate::main_only(&webview)?;
    #[cfg(windows)]
    {
        use std::mem::size_of;
        use tauri::Manager;
        use windows::Win32::Foundation::{COLORREF, HWND};
        use windows::Win32::Graphics::Dwm::{
            DwmSetWindowAttribute, DWMWA_BORDER_COLOR, DWMWA_CAPTION_COLOR,
        };

        let Some(window) = app.get_webview_window("main") else {
            return Ok(());
        };
        let caption = caption_color.as_deref().and_then(parse_hex_colorref);
        let border = border_color.as_deref().and_then(parse_hex_colorref);
        if caption.is_none() && border.is_none() {
            return Ok(());
        }
        let target = window.clone();
        window
            .run_on_main_thread(move || {
                let Ok(raw_hwnd) = target.hwnd() else {
                    return;
                };
                let hwnd = HWND(raw_hwnd.0);
                unsafe {
                    if let Some(rgb) = caption {
                        let color = COLORREF(rgb);
                        let _ = DwmSetWindowAttribute(
                            hwnd,
                            DWMWA_CAPTION_COLOR,
                            (&color as *const COLORREF).cast(),
                            size_of::<COLORREF>() as u32,
                        );
                    }
                    if let Some(rgb) = border {
                        let color = COLORREF(rgb);
                        let _ = DwmSetWindowAttribute(
                            hwnd,
                            DWMWA_BORDER_COLOR,
                            (&color as *const COLORREF).cast(),
                            size_of::<COLORREF>() as u32,
                        );
                    }
                }
            })
            .map_err(|e| e.to_string())?;
    }
    #[cfg(not(windows))]
    {
        let _ = (app, caption_color, border_color);
    }
    Ok(())
}

/// 在自定义标题栏右键时弹出 Windows 原生窗口系统菜单（还原/移动/大小/最小化/最大化/关闭）。
#[tauri::command]
pub fn show_window_menu(webview: tauri::Webview, app: tauri::AppHandle) -> Result<(), String> {
    crate::main_only(&webview)?;
    #[cfg(windows)]
    {
        use tauri::Manager;
        use windows::Win32::Foundation::{HWND, LPARAM, POINT, WPARAM};
        use windows::Win32::UI::WindowsAndMessaging::{
            EnableMenuItem, GetCursorPos, GetSystemMenu, IsZoomed, PostMessageW,
            SetForegroundWindow, TrackPopupMenu, MF_BYCOMMAND, MF_ENABLED, MF_GRAYED, SC_CLOSE,
            SC_MAXIMIZE, SC_MINIMIZE, SC_MOVE, SC_RESTORE, SC_SIZE, TPM_LEFTALIGN, TPM_RETURNCMD,
            TPM_RIGHTBUTTON, TPM_TOPALIGN, WM_SYSCOMMAND,
        };

        let Some(window) = app.get_webview_window("main") else {
            return Ok(());
        };
        let target = window.clone();
        window
            .run_on_main_thread(move || {
                let Ok(raw_hwnd) = target.hwnd() else {
                    return;
                };
                let hwnd = HWND(raw_hwnd.0);
                unsafe {
                    let hmenu = GetSystemMenu(hwnd, false);
                    if hmenu.is_invalid() {
                        return;
                    }
                    let maximized = IsZoomed(hwnd).as_bool();
                    let set_item = |cmd: u32, enabled: bool| {
                        let _ = EnableMenuItem(
                            hmenu,
                            cmd,
                            MF_BYCOMMAND | if enabled { MF_ENABLED } else { MF_GRAYED },
                        );
                    };
                    set_item(SC_RESTORE, maximized);
                    set_item(SC_MOVE, !maximized);
                    set_item(SC_SIZE, !maximized);
                    set_item(SC_MINIMIZE, true);
                    set_item(SC_MAXIMIZE, !maximized);
                    set_item(SC_CLOSE, true);

                    let mut pt = POINT::default();
                    if GetCursorPos(&mut pt).is_err() {
                        return;
                    }
                    let _ = SetForegroundWindow(hwnd);
                    let cmd = TrackPopupMenu(
                        hmenu,
                        TPM_LEFTALIGN | TPM_TOPALIGN | TPM_RETURNCMD | TPM_RIGHTBUTTON,
                        pt.x,
                        pt.y,
                        None,
                        hwnd,
                        None,
                    );
                    if cmd.0 > 0 {
                        let _ = PostMessageW(
                            Some(hwnd),
                            WM_SYSCOMMAND,
                            WPARAM(cmd.0 as usize),
                            LPARAM(0),
                        );
                    }
                }
            })
            .map_err(|e| e.to_string())?;
    }
    #[cfg(not(windows))]
    {
        let _ = app;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_hex_colorref_converts_rrggbb_to_win32_bgr() {
        // #f2f5fa -> R=0xf2, G=0xf5, B=0xfa -> COLORREF 0x00faf5f2
        assert_eq!(parse_hex_colorref("#f2f5fa"), Some(0x00fa_f5f2));
        assert_eq!(parse_hex_colorref("  #0D1421 "), Some(0x0021_140d));
        assert_eq!(parse_hex_colorref("#050507"), Some(0x0007_0505));
        assert_eq!(parse_hex_colorref("#ffffff"), Some(0x00ff_ffff));
        assert_eq!(parse_hex_colorref("#000000"), Some(0x0000_0000));
    }

    #[test]
    fn parse_hex_colorref_rejects_malformed_inputs() {
        for bad in ["", "f2f5fa", "#fff", "#12345", "#1234567", "#zzzzzz", "#12345g"] {
            assert_eq!(parse_hex_colorref(bad), None, "must reject {bad:?}");
        }
    }
}

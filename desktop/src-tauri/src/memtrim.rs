//! 主窗口最小化时的 WebView2 低内存档位管理（仅 Windows 生效，其他平台为零开销空操作）：
//! - 仅在主窗口真正最小化且持续超过防抖时间后，向主 WebView 下发
//!   `COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW`（只提示 Chromium 回收闲置缓存与工作集，
//!   绝不调用 `TrySuspend`，因此部署进度、终端会话、通知与后台事件消费完全不受影响）；
//! - 窗口仅仅失焦（例如副屏或分屏并排查看）时保持 `NORMAL`，避免切换窗口造成缓存抖动；
//! - 主窗口恢复显示或重新获得焦点时立即取消待触发定时器并切回 `NORMAL`。

#[cfg(any(windows, test))]
use std::sync::Mutex;
#[cfg(windows)]
use std::time::Duration;

/// 持续最小化超过该时长后再切入低内存档位，避免短时误点最小化/立即恢复触发缓存抖动。
#[cfg(windows)]
const LOW_MEMORY_DELAY: Duration = Duration::from_secs(15);

#[cfg(any(windows, test))]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Phase {
    Normal,
    PendingLow(u64),
    Low,
}

#[cfg(any(windows, test))]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Transition {
    Noop,
    ScheduleLow(u64),
    RestoreNormal,
}

#[cfg(any(windows, test))]
#[derive(Debug)]
struct Inner {
    phase: Phase,
    next_token: u64,
}

#[cfg(any(windows, test))]
impl Default for Inner {
    fn default() -> Self {
        Self {
            phase: Phase::Normal,
            next_token: 0,
        }
    }
}

/// 主窗口内存档位状态机，由 Tauri `manage` 托管，线程安全且无锁重入风险。
#[derive(Default)]
pub struct MainMemoryState {
    #[cfg(any(windows, test))]
    inner: Mutex<Inner>,
}

#[cfg(any(windows, test))]
impl MainMemoryState {
    fn on_minimized(&self, minimized: bool) -> Transition {
        let mut s = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if minimized {
            match s.phase {
                Phase::Normal => {
                    s.next_token = s.next_token.wrapping_add(1).max(1);
                    let tok = s.next_token;
                    s.phase = Phase::PendingLow(tok);
                    Transition::ScheduleLow(tok)
                }
                Phase::PendingLow(_) | Phase::Low => Transition::Noop,
            }
        } else {
            match s.phase {
                Phase::Normal => Transition::Noop,
                Phase::PendingLow(_) => {
                    s.next_token = s.next_token.wrapping_add(1).max(1);
                    s.phase = Phase::Normal;
                    Transition::Noop
                }
                Phase::Low => {
                    s.next_token = s.next_token.wrapping_add(1).max(1);
                    s.phase = Phase::Normal;
                    Transition::RestoreNormal
                }
            }
        }
    }

    fn is_pending_token(&self, token: u64) -> bool {
        let s = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        s.phase == Phase::PendingLow(token)
    }

    /// 在主线程准备下发 `LOW` 前再次确认代次与实时最小化状态；
    /// 确认后先释放互斥锁，由调用方在无锁状态下执行 COM 调用，防止 Win32 消息重入死锁。
    fn commit_low_if_valid(&self, token: u64, still_minimized: bool) -> bool {
        let mut s = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if s.phase != Phase::PendingLow(token) {
            return false;
        }
        if !still_minimized {
            s.phase = Phase::Normal;
            return false;
        }
        s.phase = Phase::Low;
        true
    }

    /// 若 COM 调用失败（如旧版 WebView2 不支持 ICoreWebView2_19），仅在仍处于本次 Low 态时回退。
    fn revert_low_on_error(&self, token: u64) {
        let mut s = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if s.phase == Phase::Low && s.next_token == token {
            s.phase = Phase::Normal;
        }
    }

    fn on_destroyed(&self) {
        let mut s = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        s.next_token = s.next_token.wrapping_add(1).max(1);
        s.phase = Phase::Normal;
    }
}

#[cfg(windows)]
unsafe fn apply_memory_level(
    controller: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2Controller,
    low: bool,
) -> bool {
    use webview2_com::Microsoft::Web::WebView2::Win32::{
        ICoreWebView2_19, COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW,
        COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL,
    };
    use windows::core::Interface;

    let Ok(core) = controller.CoreWebView2() else {
        return false;
    };
    let Ok(c) = core.cast::<ICoreWebView2_19>() else {
        return false;
    };
    let level = if low {
        COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW
    } else {
        COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL
    };
    c.SetMemoryUsageTargetLevel(level).is_ok()
}

#[cfg(windows)]
pub fn sync_main_window(app: &tauri::AppHandle, minimized: bool) {
    use tauri::Manager;

    let Some(state) = app.try_state::<MainMemoryState>() else {
        return;
    };
    match state.on_minimized(minimized) {
        Transition::Noop => {}
        Transition::RestoreNormal => {
            if let Some(win) = app.get_webview_window("main") {
                let _ = win.with_webview(|pw| unsafe {
                    let _ = apply_memory_level(&pw.controller(), false);
                });
            }
        }
        Transition::ScheduleLow(token) => {
            let handle = app.clone();
            std::thread::spawn(move || {
                std::thread::sleep(LOW_MEMORY_DELAY);
                let Some(st) = handle.try_state::<MainMemoryState>() else {
                    return;
                };
                if !st.is_pending_token(token) {
                    return;
                }
                let Some(win) = handle.get_webview_window("main") else {
                    st.on_destroyed();
                    return;
                };
                let cb_handle = handle.clone();
                let _ = win.with_webview(move |pw| {
                    let Some(st) = cb_handle.try_state::<MainMemoryState>() else {
                        return;
                    };
                    let Some(w) = cb_handle.get_webview_window("main") else {
                        st.on_destroyed();
                        return;
                    };
                    let still_minimized = w.is_minimized().unwrap_or(false);
                    if !st.commit_low_if_valid(token, still_minimized) {
                        return;
                    }
                    let applied = unsafe { apply_memory_level(&pw.controller(), true) };
                    if !applied {
                        st.revert_low_on_error(token);
                    }
                });
            });
        }
    }
}

#[cfg(not(windows))]
pub fn sync_main_window(_app: &tauri::AppHandle, _minimized: bool) {}

#[cfg(windows)]
pub fn on_main_destroyed(app: &tauri::AppHandle) {
    use tauri::Manager;
    if let Some(state) = app.try_state::<MainMemoryState>() {
        state.on_destroyed();
    }
}

#[cfg(not(windows))]
pub fn on_main_destroyed(_app: &tauri::AppHandle) {}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normal_events_are_noop_and_minimize_is_idempotent() {
        let st = MainMemoryState::default();
        assert_eq!(st.on_minimized(false), Transition::Noop);
        assert_eq!(st.on_minimized(false), Transition::Noop);

        let Transition::ScheduleLow(tok) = st.on_minimized(true) else {
            panic!("首次最小化应触发延迟调度");
        };
        assert!(tok > 0);
        // 连续最小化事件不得重复启动定时器
        assert_eq!(st.on_minimized(true), Transition::Noop);
        assert!(st.is_pending_token(tok));
    }

    #[test]
    fn quick_restore_cancels_pending_low_without_thrashing() {
        let st = MainMemoryState::default();
        let Transition::ScheduleLow(tok) = st.on_minimized(true) else {
            panic!("应进入待降档状态");
        };
        // 防抖时间内恢复：无需发 RestoreNormal，且旧 token 彻底作废
        assert_eq!(st.on_minimized(false), Transition::Noop);
        assert!(!st.is_pending_token(tok));
        assert!(!st.commit_low_if_valid(tok, true));
    }

    #[test]
    fn commit_low_and_restore_normal_roundtrip() {
        let st = MainMemoryState::default();
        let Transition::ScheduleLow(tok) = st.on_minimized(true) else {
            panic!("应进入待降档状态");
        };
        assert!(st.commit_low_if_valid(tok, true));
        // 已处于 Low 时再次最小化为 Noop，过期的重复提交也拒绝
        assert_eq!(st.on_minimized(true), Transition::Noop);
        assert!(!st.commit_low_if_valid(tok, true));
        // 恢复时必须立即下发 RestoreNormal
        assert_eq!(st.on_minimized(false), Transition::RestoreNormal);
        assert_eq!(st.on_minimized(false), Transition::Noop);
    }

    #[test]
    fn commit_rejects_if_window_restored_at_last_moment() {
        let st = MainMemoryState::default();
        let Transition::ScheduleLow(tok) = st.on_minimized(true) else {
            panic!("应进入待降档状态");
        };
        assert!(!st.commit_low_if_valid(tok, false));
        // 已回落 Normal，后续再次最小化应重新调度新 token
        let Transition::ScheduleLow(tok2) = st.on_minimized(true) else {
            panic!("回落 Normal 后再次最小化应重新调度");
        };
        assert_ne!(tok, tok2);
    }

    #[test]
    fn error_revert_and_destroyed_cancel_safely() {
        let st = MainMemoryState::default();
        let Transition::ScheduleLow(tok) = st.on_minimized(true) else {
            panic!("应进入待降档状态");
        };
        assert!(st.commit_low_if_valid(tok, true));
        st.revert_low_on_error(tok);
        // 回退后恢复不触发多余 RestoreNormal
        assert_eq!(st.on_minimized(false), Transition::Noop);

        let Transition::ScheduleLow(tok2) = st.on_minimized(true) else {
            panic!("应进入待降档状态");
        };
        st.on_destroyed();
        assert!(!st.is_pending_token(tok2));
        assert!(!st.commit_low_if_valid(tok2, true));
    }
}

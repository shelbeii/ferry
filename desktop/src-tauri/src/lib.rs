//! Ferry 桌面版：界面在 WebView 里，所有部署操作交给 sidecar（ferry 命令行，--json 输出）。
//! Rust 这边只负责窗口、插件，读写 ferry.yaml 的两个受限命令，以及内置浏览器（browser.rs）。

mod secretclip;
mod browser;
mod memtrim;
mod uicache;
mod shellicon;
mod windowchrome;

use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

use tauri::{WebviewUrl, WebviewWindowBuilder};

static NEXT_TMP_SEQ: AtomicU64 = AtomicU64::new(0);

#[cfg(any(not(target_os = "macos"), test))]
fn abs_path(p: &Path) -> PathBuf {
    if p.is_absolute() {
        p.to_path_buf()
    } else if let Ok(cwd) = std::env::current_dir() {
        cwd.join(p)
    } else {
        p.to_path_buf()
    }
}

/// 探测目录是否存在（或可创建）且当前进程可写，并确保 webview 子路径不会在 WebView2 初始化时触发致命错误。
#[cfg(any(not(target_os = "macos"), test))]
fn is_dir_usable(dir: &Path) -> bool {
    let probe_write = |target: &Path| -> bool {
        if std::fs::create_dir_all(target).is_err() {
            return false;
        }
        let pid = std::process::id();
        for _ in 0..8 {
            let seq = NEXT_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
            let probe = target.join(format!(".write-test-{pid}-{seq}"));
            match std::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .open(&probe)
            {
                Ok(file) => {
                    drop(file);
                    let _ = std::fs::remove_file(&probe);
                    return true;
                }
                Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => continue,
                Err(_) => return false,
            }
        }
        false
    };

    if !probe_write(dir) {
        return false;
    }
    let webview = dir.join("webview");
    match std::fs::symlink_metadata(&webview) {
        Ok(meta) if meta.is_dir() => probe_write(&webview),
        Ok(_) => false,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => true,
        Err(_) => false,
    }
}

/// 与 Go 侧 internal/appdir.UserDir() 对齐的用户配置目录（安装目录只读时用于读取 location.json）。
#[cfg(not(target_os = "macos"))]
fn user_config_dir() -> Option<PathBuf> {
    #[cfg(windows)]
    {
        if let Some(appdata) = std::env::var_os("APPDATA").filter(|v| !v.is_empty()) {
            return Some(PathBuf::from(appdata).join("Ferry"));
        }
        std::env::var_os("USERPROFILE")
            .filter(|v| !v.is_empty())
            .map(|u| PathBuf::from(u).join("AppData").join("Roaming").join("Ferry"))
    }
    #[cfg(not(windows))]
    {
        if let Some(xdg) = std::env::var_os("XDG_CONFIG_HOME").filter(|v| !v.is_empty()) {
            let p = PathBuf::from(xdg);
            if p.is_absolute() {
                return Some(p.join("ferry"));
            }
        }
        std::env::var_os("HOME")
            .filter(|v| !v.is_empty())
            .map(|h| PathBuf::from(h).join(".config").join("ferry"))
    }
}

#[cfg(any(not(target_os = "macos"), test))]
fn read_location_file(dir: &Path) -> Option<PathBuf> {
    let text = std::fs::read_to_string(dir.join("location.json")).ok()?;
    let v: serde_json::Value = serde_json::from_str(&text).ok()?;
    let d = v.get("dataDir")?.as_str()?.trim();
    if d.is_empty() {
        return None;
    }
    Some(PathBuf::from(d))
}

/// Ferry 的数据目录解析（纯逻辑便于单测），与 Go 侧 internal/appdir.resolve() 对齐：
/// 1. 环境变量 FERRY_HOME（校验可写，不可用时安全回退）
/// 2. 手动设置的 location.json（安装目录可写时优先读安装目录 data/location.json，兼容旧版用户目录；
///    安装目录只读时回退读用户配置目录的 location.json；目标离线/只读时安全回退，绝不导致启动崩溃）
/// 3. 默认：安装目录下的 data（不可写时返回 None，由 WebView 使用系统默认位置）。
#[cfg(any(not(target_os = "macos"), test))]
fn resolve_data_dir_with(
    ferry_home: Option<&str>,
    exe_dir: Option<&Path>,
    user_dir: Option<&Path>,
) -> Option<PathBuf> {
    let resolve_install_data = || {
        exe_dir.and_then(|ed| {
            let d = ed.join("data");
            is_dir_usable(&d).then_some(d)
        })
    };

    if let Some(h) = ferry_home.map(str::trim).filter(|s| !s.is_empty()) {
        let p = abs_path(Path::new(h));
        if is_dir_usable(&p) {
            return Some(p);
        }
        eprintln!(
            "FERRY_HOME 数据目录不可用，已回退默认位置：{}",
            p.display()
        );
        return resolve_install_data();
    }

    let install_data = resolve_install_data();
    let custom = install_data
        .as_deref()
        .and_then(read_location_file)
        .or_else(|| user_dir.and_then(read_location_file));
    if let Some(d) = custom {
        let p = abs_path(&d);
        if is_dir_usable(&p) {
            return Some(p);
        }
        eprintln!(
            "自定义数据目录不可用（离线或无写权限），已回退默认位置：{}",
            p.display()
        );
    }

    install_data
}

/// Ferry 的数据目录，与 ferry 命令行（sidecar）的规则一致；
/// macOS 上不用：数据不能放进 .app 包，ferry 用 ~/Library/Application Support/Ferry，WebView 用系统默认位置。
#[cfg(not(target_os = "macos"))]
fn data_dir() -> Option<PathBuf> {
    let ferry_home = std::env::var("FERRY_HOME").ok();
    let exe_dir = std::env::current_exe().ok().and_then(|exe| {
        let exe = std::fs::canonicalize(&exe).unwrap_or(exe);
        exe.parent().map(Path::to_path_buf)
    });
    let user_dir = user_config_dir();
    resolve_data_dir_with(
        ferry_home.as_deref(),
        exe_dir.as_deref(),
        user_dir.as_deref(),
    )
}

/// 主窗口允许的导航源：仅允许 Tauri 自身界面（tauri://localhost、http(s)://tauri.localhost）、about:blank
/// 以及开发模式下的 devUrl（http://localhost:1420），阻止主窗口被外链或拖拽劫持导航。
fn main_navigation_allowed(url: &tauri::Url, dev_url: Option<&tauri::Url>) -> bool {
    if url.as_str().eq_ignore_ascii_case("about:blank") {
        return true;
    }
    match url.scheme() {
        "tauri" => {
            matches!(
                url.host_str().map(|h| h.to_ascii_lowercase()).as_deref(),
                Some("localhost")
            ) && url.port().is_none()
        }
        "http" | "https" => {
            let is_tauri_origin = matches!(
                url.host_str().map(|h| h.to_ascii_lowercase()).as_deref(),
                Some("tauri.localhost")
            ) && url.port().is_none();
            if is_tauri_origin {
                return true;
            }
            if let Some(dev) = dev_url {
                return url.origin() == dev.origin();
            }
            false
        }
        _ => false,
    }
}

/// 只允许读写 .yaml / .yml 文件（配置编辑器用），不开放通用文件系统权限给前端。
fn check_config_path_buf(p: &Path, display: &str) -> Result<(), String> {
    if !p.is_absolute() {
        return Err(format!("必须是绝对路径：{display}"));
    }
    match p
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| e.to_ascii_lowercase())
    {
        Some(ref e) if e == "yaml" || e == "yml" => Ok(()),
        _ => Err(format!("只能读写 YAML 配置文件：{display}")),
    }
}

/// 解析目标配置路径：若本身是符号链接则追踪真实路径并复核仍为 YAML 文件（防止断链与软链越权读写非 YAML 文件）。
fn resolve_config_target(path: &str, must_exist: bool) -> Result<PathBuf, String> {
    let p = Path::new(path);
    check_config_path_buf(p, path)?;
    match std::fs::symlink_metadata(p) {
        Ok(meta) => {
            if meta.file_type().is_symlink() {
                let real = std::fs::canonicalize(p)
                    .map_err(|e| format!("解析配置文件符号链接 {path} 失败：{e}"))?;
                check_config_path_buf(&real, path)?;
                if real.is_dir() {
                    return Err(format!("不能把目录当作配置文件：{path}"));
                }
                Ok(real)
            } else if meta.is_dir() {
                Err(format!("不能把目录当作配置文件：{path}"))
            } else {
                Ok(p.to_path_buf())
            }
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            if must_exist {
                Err(format!("读取 {path} 失败：{e}"))
            } else {
                Ok(p.to_path_buf())
            }
        }
        Err(e) => Err(format!("访问 {path} 失败：{e}")),
    }
}

fn read_config_file(path: &str) -> Result<String, String> {
    let target = resolve_config_target(path, true)?;
    std::fs::read_to_string(&target).map_err(|e| format!("读取 {path} 失败：{e}"))
}

/// 独占创建同目录随机临时文件（O_CREAT|O_EXCL，绝不跟随软链、避免命名冲突），
/// 保留原有普通文件权限位并 sync_all 落盘后再原子替换目标文件。
fn write_atomic_to_target(
    target: &Path,
    display: &str,
    content: &str,
    reject_symlink_target: bool,
) -> Result<(), String> {
    let parent = target
        .parent()
        .ok_or_else(|| format!("无效的文件路径：{display}"))?;
    let base_name = target
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("ferry.tmp");
    #[cfg(unix)]
    let orig_perms = std::fs::symlink_metadata(target)
        .ok()
        .filter(|m| m.file_type().is_file())
        .map(|m| m.permissions());

    let pid = std::process::id();
    let mut opened: Option<(PathBuf, std::fs::File)> = None;
    let mut last_err: Option<std::io::Error> = None;
    for _ in 0..64 {
        let seq = NEXT_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let candidate = parent.join(format!(".{base_name}.tmp-{pid}-{seq}-{nanos:x}"));
        let mut opts = std::fs::OpenOptions::new();
        opts.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
            if let Some(ref perms) = orig_perms {
                opts.mode(perms.mode() & 0o777);
            }
        }
        match opts.open(&candidate) {
            Ok(file) => {
                opened = Some((candidate, file));
                break;
            }
            Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {
                last_err = Some(e);
                continue;
            }
            Err(e) => {
                last_err = Some(e);
                break;
            }
        }
    }

    let (tmp, mut file) = match opened {
        Some(pair) => pair,
        None => {
            let e = last_err
                .map(|e| e.to_string())
                .unwrap_or_else(|| "无法创建唯一临时文件".into());
            return Err(format!("写入 {display} 失败：{e}"));
        }
    };

    let write_res = (|| -> std::io::Result<()> {
        file.write_all(content.as_bytes())?;
        #[cfg(unix)]
        if let Some(perms) = orig_perms {
            file.set_permissions(perms)?;
        }
        file.sync_all()?;
        Ok(())
    })();
    drop(file);
    if let Err(e) = write_res {
        let _ = std::fs::remove_file(&tmp);
        return Err(format!("写入 {display} 失败：{e}"));
    }

    if reject_symlink_target {
        if let Ok(meta) = std::fs::symlink_metadata(target) {
            if meta.file_type().is_symlink() || meta.is_dir() || !meta.file_type().is_file() {
                let _ = std::fs::remove_file(&tmp);
                return Err(format!("不允许覆盖符号链接或非普通文件：{display}"));
            }
        }
    }

    std::fs::rename(&tmp, target).map_err(|e| {
        let _ = std::fs::remove_file(&tmp);
        format!("保存 {display} 失败：{e}")
    })
}

fn write_config_atomic(path: &str, content: &str) -> Result<(), String> {
    let target = resolve_config_target(path, false)?;
    write_atomic_to_target(&target, path, content, false)
}

/// 只允许保存 .log / .txt 日志文件（日志导出专用），拒绝相对路径、上级目录引用、符号链接与目录。
fn check_log_path_buf(p: &Path, display: &str) -> Result<(), String> {
    if !p.is_absolute() {
        return Err(format!("必须是绝对路径：{display}"));
    }
    if p.components()
        .any(|c| matches!(c, std::path::Component::ParentDir))
    {
        return Err(format!("路径不能包含上级目录引用：{display}"));
    }
    #[cfg(windows)]
    if p.file_name()
        .is_some_and(|n| n.to_string_lossy().contains(':'))
    {
        return Err(format!("无效的日志文件名：{display}"));
    }
    match p
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| e.to_ascii_lowercase())
    {
        Some(ref e) if e == "log" || e == "txt" => Ok(()),
        _ => Err(format!("只能保存 .log 或 .txt 日志文件：{display}")),
    }
}

fn check_log_entry_not_symlink_or_dir(p: &Path, display: &str) -> Result<(), String> {
    match std::fs::symlink_metadata(p) {
        Ok(meta) => {
            if meta.file_type().is_symlink() {
                Err(format!("不允许覆盖符号链接：{display}"))
            } else if meta.is_dir() {
                Err(format!("不能把目录当作日志文件：{display}"))
            } else if !meta.file_type().is_file() {
                Err(format!("目标路径不是普通文件：{display}"))
            } else {
                Ok(())
            }
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(format!("访问 {display} 失败：{e}")),
    }
}

fn resolve_log_target(path: &str) -> Result<PathBuf, String> {
    let p = Path::new(path);
    check_log_path_buf(p, path)?;
    check_log_entry_not_symlink_or_dir(p, path)?;
    let parent = p
        .parent()
        .ok_or_else(|| format!("无效的日志文件路径：{path}"))?;
    let file_name = p
        .file_name()
        .ok_or_else(|| format!("无效的日志文件路径：{path}"))?;
    let real_parent = std::fs::canonicalize(parent)
        .map_err(|e| format!("日志保存目录不可用 {path}：{e}"))?;
    if !real_parent.is_dir() {
        return Err(format!("日志保存父路径不是目录：{path}"));
    }
    let target = real_parent.join(file_name);
    check_log_path_buf(&target, path)?;
    check_log_entry_not_symlink_or_dir(&target, path)?;
    Ok(target)
}

fn save_log_file_atomic(path: &str, content: &str) -> Result<(), String> {
    let target = resolve_log_target(path)?;
    write_atomic_to_target(&target, path, content, true)
}

/// 读写配置只给 Ferry 的界面用（内置浏览器里的网页不行）
fn main_only(webview: &tauri::Webview) -> Result<(), String> {
    if webview.label() == "main" {
        Ok(())
    } else {
        Err("不允许从这里调用".into())
    }
}

#[tauri::command]
fn read_config(webview: tauri::Webview, path: String) -> Result<String, String> {
    main_only(&webview)?;
    read_config_file(&path)
}

#[tauri::command]
fn write_config(webview: tauri::Webview, path: String, content: String) -> Result<(), String> {
    main_only(&webview)?;
    write_config_atomic(&path, &content)
}

#[tauri::command]
async fn save_log_file(
    webview: tauri::Webview,
    path: String,
    content: String,
) -> Result<(), String> {
    main_only(&webview)?;
    tauri::async_runtime::spawn_blocking(move || save_log_file_atomic(&path, &content))
        .await
        .map_err(|e| format!("保存日志失败：{e}"))?
}

/// 用系统的浏览器打开网址（「软件」页「打开网页」、AI 助手回复里的链接）：只认 Ferry 自己的界面、只开 http / https。
/// 不放宽 opener 插件的 open-url 权限：那个权限只给 GitHub（更新、项目主页）
#[tauri::command]
fn open_external(webview: tauri::Webview, app: tauri::AppHandle, url: String) -> Result<(), String> {
    main_only(&webview)?;
    let u = tauri::Url::parse(&url).map_err(|e| format!("网址不对：{e}"))?;
    if !matches!(u.scheme(), "http" | "https") {
        return Err("只能打开 http / https 的网址".into());
    }
    use tauri_plugin_opener::OpenerExt;
    app.opener()
        .open_url(u.as_str(), None::<&str>)
        .map_err(|e| format!("打不开系统的浏览器：{e}"))
}

/// 退出 Ferry（更新：安装程序已经启动，由它装好后重新打开）。不经过关闭窗口的确认。
#[tauri::command]
fn exit_app(webview: tauri::Webview, app: tauri::AppHandle) -> Result<(), String> {
    main_only(&webview)?;
    app.exit(0);
    Ok(())
}

/// 清理安装目录下因旧进程占用而改名留下的 ferry.exe.old-*，返回仍被占用删不掉的文件名列表。
#[cfg(any(windows, test))]
fn cleanup_old_binaries_in(dir: &Path) -> Vec<String> {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return Vec::new();
    };
    let mut locked = Vec::new();
    for entry in entries.flatten() {
        let Ok(kind) = entry.file_type() else {
            continue;
        };
        if !kind.is_file() {
            continue;
        }
        let name = entry.file_name().to_string_lossy().into_owned();
        if !name.to_ascii_lowercase().starts_with("ferry.exe.old-") {
            continue;
        }
        let path = entry.path();
        if std::fs::remove_file(&path).is_err() && path.exists() {
            locked.push(name);
        }
    }
    locked.sort();
    locked
}

/// 清理残留的旧版 sidecar 并返回仍被外部进程（如 ferry mcp）占用的文件列表。
#[tauri::command]
async fn cleanup_old_binaries(webview: tauri::Webview) -> Result<Vec<String>, String> {
    main_only(&webview)?;
    #[cfg(windows)]
    {
        let dir = std::env::current_exe()
            .ok()
            .and_then(|p| p.parent().map(|d| d.to_path_buf()));
        let Some(dir) = dir else {
            return Ok(Vec::new());
        };
        tauri::async_runtime::spawn_blocking(move || cleanup_old_binaries_in(&dir))
            .await
            .map_err(|e| e.to_string())
    }
    #[cfg(not(windows))]
    {
        Ok(Vec::new())
    }
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        // 只开一个 Ferry：再次打开时切到已经开着的窗口（两个窗口各有一个 ferry serve，任务、确认框会分散在两边）。要放在最前面
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
            use tauri::Manager;
            if let Some(w) = app.get_webview_window("main") {
                let _ = w.unminimize();
                let _ = w.show();
                let _ = w.set_focus();
                memtrim::sync_main_window(app, false);
            }
        }))
        .plugin(tauri_plugin_shell::init())
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_store::Builder::new().build())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_notification::init())
        .manage(browser::Browser::default())
        .manage(memtrim::MainMemoryState::default())
        .invoke_handler(tauri::generate_handler![
            read_config,
            write_config,
            save_log_file,
            exit_app,
            cleanup_old_binaries,
            shellicon::sync_shell_icon,
            shellicon::refresh_shell_icon,
            windowchrome::sync_window_chrome,
            windowchrome::show_window_menu,
            open_external,
            secretclip::copy_secret,
            browser::browser_allow_cert,
            browser::browser_tabs,
            browser::browser_new_tab,
            browser::browser_select_tab,
            browser::browser_close_tab,
            browser::browser_navigate,
            browser::browser_action,
            browser::browser_layout,
            browser::browser_release,
            browser::browser_sync,
            browser::browser_data_usage,
            browser::browser_clear_data,
            uicache::ui_cache_usage,
            uicache::ui_cache_clear
        ])
        .setup(|app| {
            let main_dev_url = if cfg!(debug_assertions) {
                app.config().build.dev_url.clone()
            } else {
                None
            };
            browser::init_dev_port(
                app.handle(),
                main_dev_url.as_ref().and_then(|u| u.port_or_known_default()),
            );
            // 主窗口在这里创建：WebView2 的缓存放在 Ferry 的数据目录里（默认安装目录下），不放到系统盘的用户目录
            #[cfg_attr(target_os = "macos", allow(unused_mut))] // macOS 上不改 WebView 数据目录
            let mut w = WebviewWindowBuilder::new(app, "main", WebviewUrl::default())
                .title("Ferry")
                .inner_size(1320.0, 840.0)
                .min_inner_size(1000.0, 620.0)
                // 开着 devtools 功能是给内置浏览器用的（macOS）；Ferry 自己的界面照旧只在开发版里能打开
                .devtools(cfg!(debug_assertions))
                // 先不显示：界面画好、主题切好后由页面显示（main.ts），免得先闪白底或浅色
                .visible(false)
                .on_navigation(move |u| main_navigation_allowed(u, main_dev_url.as_ref()))
                .on_new_window(|_, _| tauri::webview::NewWindowResponse::Deny);
            #[cfg(target_os = "macos")]
            {
                w = w
                    .title_bar_style(tauri::TitleBarStyle::Overlay)
                    .hidden_title(true)
                    .traffic_light_position(tauri::LogicalPosition::new(14.0, 20.0));
            }
            #[cfg(not(target_os = "macos"))]
            {
                // 自绘一体化窗口栏：关闭系统标题栏绘制但保留原生阴影、Win11 圆角与贴边缩放能力
                w = w.decorations(false).shadow(true);
            }
            #[cfg(not(target_os = "macos"))]
            let redirected = data_dir();
            #[cfg(windows)]
            if let Some(d) = &redirected {
                uicache::clear_if_upgraded(
                    &d.join("webview"),
                    &app.package_info().version.to_string(),
                );
            }
            #[cfg(not(target_os = "macos"))]
            if let Some(d) = &redirected {
                w = w.data_directory(d.join("webview"));
            }
            let win = w.build()?;
            // 适配 1080p@125%/150% 等高分笔记本工作区：初始尺寸不超出当前屏幕可用区域，避免底边被任务栏挡住
            if let Some(monitor) = win
                .current_monitor()
                .ok()
                .flatten()
                .or_else(|| win.primary_monitor().ok().flatten())
            {
                let scale = monitor.scale_factor().max(1.0);
                let work = monitor.work_area();
                let max_w = (work.size.width as f64 / scale - 24.0).max(760.0);
                let max_h = (work.size.height as f64 / scale - 40.0).max(520.0);
                if 1320.0 > max_w || 840.0 > max_h {
                    let target_w = 1320.0_f64.min(max_w);
                    let target_h = 840.0_f64.min(max_h);
                    if target_w < 1000.0 || target_h < 620.0 {
                        let _ = win.set_min_size(Some(tauri::LogicalSize::new(
                            1000.0_f64.min(target_w),
                            620.0_f64.min(target_h),
                        )));
                    }
                    let _ = win.set_size(tauri::LogicalSize::new(target_w, target_h));
                    let _ = win.center();
                }
            }
            #[cfg(windows)]
            if let Some(dir) = std::env::current_exe()
                .ok()
                .and_then(|p| p.parent().map(|d| d.to_path_buf()))
            {
                std::thread::spawn(move || {
                    let _ = cleanup_old_binaries_in(&dir);
                });
            }
            #[cfg(windows)]
            if let Err(e) = windowchrome::hide_branding(&win) {
                eprintln!("隐藏窗口标题栏图标失败：{e}");
            }
            {
                use tauri::Manager;
                // 内置浏览器的网页用单独的目录，能单独清理
                #[cfg(not(target_os = "macos"))]
                let dir = redirected.as_ref().map(|d| d.join("browser"));
                #[cfg(target_os = "macos")]
                let dir = None;
                app.manage(browser::BrowserDir(dir));
                #[cfg(not(target_os = "macos"))]
                let ui = redirected.as_ref().map(|d| d.join("webview"));
                #[cfg(target_os = "macos")]
                let ui = None;
                app.manage(uicache::UiDir(ui));
            }
            // 页面出错没能显示窗口时：3 秒后照样显示
            std::thread::spawn(move || {
                std::thread::sleep(std::time::Duration::from_secs(3));
                if !win.is_visible().unwrap_or(true) {
                    let _ = win.show();
                }
            });
            // 旧版本把界面缓存（EBWebView）放在系统盘的 %LOCALAPPDATA%\<identifier>，已经不用了：清掉。
            // 只在 Windows：其他系统上这个目录也是插件保存数据的地方
            #[cfg(windows)]
            // 显式隔离的数据目录不清理其他用户配置目录（也用于独立的桌面验收）。
            if redirected.is_some() && std::env::var_os("FERRY_HOME").is_none() {
                use tauri::Manager;
                if let Ok(old) = app.path().app_local_data_dir() {
                    std::thread::spawn(move || {
                        let _ = std::fs::remove_dir_all(old);
                    });
                }
            }
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("启动 Ferry 失败")
        .run(|app, event| {
            match &event {
                tauri::RunEvent::WindowEvent { label, event, .. } if label == "main" => match event {
                    tauri::WindowEvent::ScaleFactorChanged { .. } => {
                        browser::on_window_scale_changed(app);
                    }
                    tauri::WindowEvent::Moved(_) => {
                        browser::on_window_moved(app);
                    }
                    tauri::WindowEvent::Resized(size) => {
                        use tauri::Manager;
                        let minimized = (size.width == 0 && size.height == 0)
                            || app
                                .get_webview_window("main")
                                .and_then(|w| w.is_minimized().ok())
                                .unwrap_or(false);
                        memtrim::sync_main_window(app, minimized);
                    }
                    tauri::WindowEvent::Focused(true) => {
                        use tauri::Manager;
                        let minimized = app
                            .get_webview_window("main")
                            .and_then(|w| w.is_minimized().ok())
                            .unwrap_or(false);
                        if !minimized {
                            memtrim::sync_main_window(app, false);
                        }
                    }
                    tauri::WindowEvent::Destroyed => {
                        memtrim::on_main_destroyed(app);
                    }
                    _ => {}
                },
                // macOS 上窗口被隐藏（⌘H）或最小化后，点击 Dock 图标重新显示并聚焦主窗口
                #[cfg(target_os = "macos")]
                tauri::RunEvent::Reopen { .. } => {
                    use tauri::Manager;
                    if let Some(w) = app.get_webview_window("main") {
                        let _ = w.unminimize();
                        let _ = w.show();
                        let _ = w.set_focus();
                    }
                }
                _ => {}
            }
        });
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU64, Ordering};

    static NEXT_TEST: AtomicU64 = AtomicU64::new(0);

    fn temp_dir() -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "ferry-lib-test-{}-{}",
            std::process::id(),
            NEXT_TEST.fetch_add(1, Ordering::Relaxed)
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn cleanup_old_binaries_removes_unlocked_and_preserves_others() {
        let dir = temp_dir();
        std::fs::write(dir.join("ferry.exe"), b"new").unwrap();
        std::fs::write(dir.join("ferry-desktop.exe"), b"ui").unwrap();
        std::fs::write(dir.join("ferry.exe.old-100"), b"old1").unwrap();
        std::fs::write(dir.join("FERRY.EXE.OLD-200"), b"old2").unwrap();
        std::fs::create_dir_all(dir.join("ferry.exe.old-dir")).unwrap();

        let locked = cleanup_old_binaries_in(&dir);
        assert!(locked.is_empty(), "未占用的旧文件应全部清理：{locked:?}");
        assert!(!dir.join("ferry.exe.old-100").exists());
        assert!(!dir.join("FERRY.EXE.OLD-200").exists());
        assert!(dir.join("ferry.exe").exists());
        assert!(dir.join("ferry-desktop.exe").exists());
        assert!(dir.join("ferry.exe.old-dir").is_dir());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(windows)]
    #[test]
    fn cleanup_old_binaries_reports_locked_files() {
        use std::os::windows::fs::OpenOptionsExt;

        let dir = temp_dir();
        let locked_path = dir.join("ferry.exe.old-999");
        let unlocked_path = dir.join("ferry.exe.old-111");
        std::fs::write(&locked_path, b"locked").unwrap();
        std::fs::write(&unlocked_path, b"unlocked").unwrap();

        // share_mode(1) = FILE_SHARE_READ（不共享 DELETE，模拟运行中的旧 exe）
        let hold = std::fs::OpenOptions::new()
            .read(true)
            .share_mode(1)
            .open(&locked_path)
            .unwrap();

        let locked = cleanup_old_binaries_in(&dir);
        assert_eq!(locked, vec!["ferry.exe.old-999".to_string()]);
        assert!(!unlocked_path.exists());
        assert!(locked_path.exists());

        drop(hold);
        let locked_after = cleanup_old_binaries_in(&dir);
        assert!(locked_after.is_empty());
        assert!(!locked_path.exists());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn capabilities_and_csp_enforce_webview_isolation_and_sidecar_kill() {
        let cap: serde_json::Value =
            serde_json::from_str(include_str!("../capabilities/default.json")).unwrap();
        assert!(
            cap.get("windows").is_none(),
            "capabilities/default.json 绝不能设置 windows（否则子浏览器 WebView 会继承主界面权限）"
        );
        let webviews = cap["webviews"].as_array().expect("missing webviews array");
        assert_eq!(webviews, &vec![serde_json::json!("main")]);
        let perms = cap["permissions"]
            .as_array()
            .expect("missing permissions array");
        assert!(
            perms.iter().any(|p| p.as_str() == Some("shell:allow-kill")),
            "capabilities/default.json 必须包含 shell:allow-kill 以支持 sidecar 超时强杀"
        );
        for required in [
            "core:window:allow-minimize",
            "core:window:allow-toggle-maximize",
            "core:window:allow-close",
            "core:window:allow-start-dragging",
            "core:window:allow-start-resize-dragging",
        ] {
            assert!(
                perms.iter().any(|p| p.as_str() == Some(required)),
                "capabilities/default.json 必须包含 {required} 以支持自绘一体化窗口栏"
            );
        }

        let conf: serde_json::Value =
            serde_json::from_str(include_str!("../tauri.conf.json")).unwrap();
        let csp = conf["app"]["security"]["csp"]
            .as_str()
            .expect("missing app.security.csp");
        assert!(
            csp.contains("frame-ancestors 'none'"),
            "CSP 必须声明 frame-ancestors 'none' 防止被 iframe 嵌入：{csp}"
        );
    }

    #[test]
    fn main_window_navigation_policy_allows_app_origins_and_blocks_external() {
        let dev = tauri::Url::parse("http://localhost:1420").unwrap();
        for ok_prod in [
            "about:blank",
            "tauri://localhost/",
            "tauri://localhost/index.html",
            "http://tauri.localhost/",
            "https://tauri.localhost/settings",
        ] {
            let u = tauri::Url::parse(ok_prod).unwrap();
            assert!(main_navigation_allowed(&u, None), "prod must allow {ok_prod}");
            assert!(main_navigation_allowed(&u, Some(&dev)), "dev must allow {ok_prod}");
        }

        let dev_page = tauri::Url::parse("http://localhost:1420/projects").unwrap();
        assert!(main_navigation_allowed(&dev_page, Some(&dev)));
        assert!(!main_navigation_allowed(&dev_page, None));

        for blocked in [
            "https://evil.example.com/",
            "http://127.0.0.1:9222/json",
            "http://tauri.localhost:9999/",
            "http://tauri.localhost./",
            "file:///C:/Windows/win.ini",
            "blob:http://tauri.localhost/550e8400-e29b-41d4-a716-446655440000",
            "blob:null/1234",
            "data:text/html,<script>alert(1)</script>",
            "javascript:alert(1)",
        ] {
            let u = tauri::Url::parse(blocked).unwrap();
            assert!(!main_navigation_allowed(&u, None), "prod must block {blocked}");
            assert!(!main_navigation_allowed(&u, Some(&dev)), "dev must block {blocked}");
        }
    }

    #[test]
    fn write_config_atomic_avoids_fixed_tmp_and_yaml_yml_collision() {
        let dir = temp_dir();
        let yaml_path = dir.join("ferry.yaml");
        let yml_path = dir.join("ferry.yml");
        let decoy_tmp = dir.join("ferry.yaml.tmp");
        std::fs::write(&decoy_tmp, "do-not-overwrite").unwrap();

        write_config_atomic(yaml_path.to_str().unwrap(), "name: yaml-v1\n").unwrap();
        write_config_atomic(yml_path.to_str().unwrap(), "name: yml-v1\n").unwrap();

        assert_eq!(std::fs::read_to_string(&yaml_path).unwrap(), "name: yaml-v1\n");
        assert_eq!(std::fs::read_to_string(&yml_path).unwrap(), "name: yml-v1\n");
        // 预先存在的固定 ferry.yaml.tmp 绝不会被覆盖或跟随
        assert_eq!(std::fs::read_to_string(&decoy_tmp).unwrap(), "do-not-overwrite");

        // 不应残留任何隐藏临时文件
        let leftovers: Vec<_> = std::fs::read_dir(&dir)
            .unwrap()
            .flatten()
            .filter(|e| e.file_name().to_string_lossy().starts_with('.'))
            .collect();
        assert!(leftovers.is_empty(), "不应残留临时文件：{leftovers:?}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn write_config_atomic_preserves_yaml_symlink_and_rejects_non_yaml_symlink() {
        let dir = temp_dir();
        let real_yaml = dir.join("shared.yaml");
        std::fs::write(&real_yaml, "old: true\n").unwrap();
        let link_yaml = dir.join("ferry.yaml");

        let secret_txt = dir.join("secret.txt");
        std::fs::write(&secret_txt, "top-secret").unwrap();
        let evil_link = dir.join("evil.yaml");

        let make_symlink = |src: &Path, dst: &Path| -> std::io::Result<()> {
            #[cfg(unix)]
            {
                std::os::unix::fs::symlink(src, dst)
            }
            #[cfg(windows)]
            {
                std::os::windows::fs::symlink_file(src, dst)
            }
        };

        // Windows 无开发者模式/管理员权限时 symlink_file 可能返回 ERROR_PRIVILEGE_NOT_HELD，优雅跳过符号链接创建部分
        if make_symlink(&real_yaml, &link_yaml).is_ok() {
            write_config_atomic(link_yaml.to_str().unwrap(), "new: true\n").unwrap();
            assert!(
                std::fs::symlink_metadata(&link_yaml)
                    .unwrap()
                    .file_type()
                    .is_symlink(),
                "保存软链配置时必须保持符号链接不断链"
            );
            assert_eq!(std::fs::read_to_string(&real_yaml).unwrap(), "new: true\n");

            make_symlink(&secret_txt, &evil_link).unwrap();
            assert!(
                write_config_atomic(evil_link.to_str().unwrap(), "pwned").is_err(),
                "指向非 YAML 文件的软链必须拒绝写入"
            );
            assert!(
                read_config_file(evil_link.to_str().unwrap()).is_err(),
                "指向非 YAML 文件的软链必须拒绝读取"
            );
            assert_eq!(std::fs::read_to_string(&secret_txt).unwrap(), "top-secret");
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[test]
    fn write_config_atomic_preserves_unix_permissions() {
        use std::os::unix::fs::PermissionsExt;

        let dir = temp_dir();
        let yaml_path = dir.join("ferry.yaml");
        std::fs::write(&yaml_path, "secret: 1\n").unwrap();
        std::fs::set_permissions(&yaml_path, std::fs::Permissions::from_mode(0o600)).unwrap();

        write_config_atomic(yaml_path.to_str().unwrap(), "secret: 2\n").unwrap();
        let mode = std::fs::metadata(&yaml_path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600, "原 0600 配置文件权限不应被降级");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_data_dir_validates_writability_and_aligns_readonly_install_with_appdir() {
        let dir = temp_dir();
        let exe_dir = dir.join("install");
        let user_dir = dir.join("user-config");
        let custom_ok = dir.join("custom-data");
        std::fs::create_dir_all(&exe_dir).unwrap();
        std::fs::create_dir_all(&user_dir).unwrap();
        std::fs::create_dir_all(&custom_ok).unwrap();

        // 构造一个必然不可写的路径（以普通文件作为父路径，跨平台包括 root/Windows 均必然失败）
        let blocker_file = dir.join("not-a-dir");
        std::fs::write(&blocker_file, b"x").unwrap();
        let impossible_dir = blocker_file.join("offline-drive");

        // 1. FERRY_HOME 可写 -> 直接生效，且绝不触碰或创建 <exe_dir>/data
        let env_dir = dir.join("env-home");
        assert_eq!(
            resolve_data_dir_with(env_dir.to_str(), Some(&exe_dir), Some(&user_dir)),
            Some(env_dir.clone())
        );
        assert!(
            !exe_dir.join("data").exists(),
            "FERRY_HOME 有效时不应提前创建或探测 <exe_dir>/data"
        );

        // 2. FERRY_HOME 不可写 -> 安全回退到安装目录 data，绝不返回不可写路径导致启动崩溃
        assert_eq!(
            resolve_data_dir_with(impossible_dir.to_str(), Some(&exe_dir), Some(&user_dir)),
            Some(exe_dir.join("data"))
        );

        // 3. 安装目录可写 + location.json 指向离线/不可写路径 -> 安全回退到安装目录 data
        let inst_data = exe_dir.join("data");
        std::fs::create_dir_all(&inst_data).unwrap();
        std::fs::write(
            inst_data.join("location.json"),
            serde_json::json!({ "dataDir": impossible_dir }).to_string(),
        )
        .unwrap();
        assert_eq!(
            resolve_data_dir_with(None, Some(&exe_dir), Some(&user_dir)),
            Some(inst_data.clone())
        );

        // 4. 安装目录只读/不可写（用普通文件模拟只读安装目录，无法创建 data）+ 用户目录 location.json 指向有效自定义目录 -> 返回自定义目录（与 Go appdir 一致）
        std::fs::write(
            user_dir.join("location.json"),
            serde_json::json!({ "dataDir": custom_ok }).to_string(),
        )
        .unwrap();
        assert_eq!(
            resolve_data_dir_with(None, Some(&blocker_file), Some(&user_dir)),
            Some(custom_ok.clone())
        );

        // 5. 安装目录只读 + 用户目录 location.json 指向离线/不可写目录 -> 安全回退到 None（系统默认 WebView 目录）
        std::fs::write(
            user_dir.join("location.json"),
            serde_json::json!({ "dataDir": impossible_dir }).to_string(),
        )
        .unwrap();
        assert_eq!(
            resolve_data_dir_with(None, Some(&blocker_file), Some(&user_dir)),
            None
        );

        // 6. 安装目录只读 + 无 location.json -> 返回 None
        let empty_user = dir.join("empty-user");
        std::fs::create_dir_all(&empty_user).unwrap();
        assert_eq!(
            resolve_data_dir_with(None, Some(&blocker_file), Some(&empty_user)),
            None
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_data_dir_with_valid_ferry_home_does_not_create_exe_data_dir() {
        let dir = temp_dir();
        let exe_dir = dir.join("install-clean");
        let missing_exe_dir = dir.join("install-nonexistent");
        let user_dir = dir.join("user-config");
        let env_home = dir.join("isolated-ferry-home");
        std::fs::create_dir_all(&exe_dir).unwrap();
        std::fs::create_dir_all(&user_dir).unwrap();

        let padded_home = format!("  {}  ", env_home.display());
        assert_eq!(
            resolve_data_dir_with(Some(&padded_home), Some(&exe_dir), Some(&user_dir)),
            Some(env_home.clone())
        );
        assert!(
            !exe_dir.join("data").exists(),
            "显式设置了有效 FERRY_HOME 时，绝不应在安装目录下创建 data 目录"
        );
        assert!(
            std::fs::read_dir(&exe_dir).unwrap().next().is_none(),
            "安装目录应保持完全未被触碰"
        );

        assert_eq!(
            resolve_data_dir_with(env_home.to_str(), Some(&missing_exe_dir), Some(&user_dir)),
            Some(env_home)
        );
        assert!(!missing_exe_dir.exists());
        assert!(!missing_exe_dir.join("data").exists());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_log_file_atomic_validates_extension_relative_dir_symlink_and_writes_atomically() {
        let dir = temp_dir();

        // 1. 允许 .log / .txt（大小写不敏感），支持新建与原子覆写，且不留临时文件
        let log_path = dir.join("app-prod.log");
        let txt_path = dir.join("Export.TXT");
        save_log_file_atomic(log_path.to_str().unwrap(), "line1\nline2\n").unwrap();
        save_log_file_atomic(txt_path.to_str().unwrap(), "hello log\n").unwrap();
        assert_eq!(std::fs::read_to_string(&log_path).unwrap(), "line1\nline2\n");
        assert_eq!(std::fs::read_to_string(&txt_path).unwrap(), "hello log\n");

        // 覆写已有普通 .log 文件
        save_log_file_atomic(log_path.to_str().unwrap(), "line3\n").unwrap();
        assert_eq!(std::fs::read_to_string(&log_path).unwrap(), "line3\n");

        let leftovers: Vec<_> = std::fs::read_dir(&dir)
            .unwrap()
            .flatten()
            .filter(|e| e.file_name().to_string_lossy().starts_with('.'))
            .collect();
        assert!(leftovers.is_empty(), "不应残留隐藏临时文件：{leftovers:?}");

        // 2. 拒绝非法扩展名、无扩展名、相对路径、包含 .. 的路径、目录及不存在父目录
        for bad in [
            dir.join("payload.exe"),
            dir.join("ferry.yaml"),
            dir.join("ferry.yml"),
            dir.join("script.sh"),
            dir.join("plain"),
            dir.join(".log"),
            PathBuf::from("relative.log"),
            PathBuf::from("./relative.txt"),
            dir.join("sub").join("..").join("escape.log"),
            dir.join("missing-parent").join("app.log"),
        ] {
            assert!(
                save_log_file_atomic(bad.to_str().unwrap(), "nope").is_err(),
                "must reject invalid log path: {}",
                bad.display()
            );
        }

        // 目录名以 .log 结尾必须拒绝
        let dir_as_log = dir.join("folder.log");
        std::fs::create_dir_all(&dir_as_log).unwrap();
        assert!(
            save_log_file_atomic(dir_as_log.to_str().unwrap(), "nope").is_err(),
            "必须拒绝把目录当作日志文件"
        );

        #[cfg(windows)]
        {
            let ads = dir.join("evil.exe:hidden.log");
            assert!(
                save_log_file_atomic(ads.to_str().unwrap(), "nope").is_err(),
                "Windows 必须拒绝含冒号的 NTFS ADS 文件名"
            );
        }

        // 3. 拒绝覆盖指向合法或敏感目标的符号链接（含悬空软链）
        let target_log = dir.join("real.log");
        std::fs::write(&target_log, "keep-me").unwrap();
        let link_log = dir.join("link.log");
        let dangling_link = dir.join("dangling.log");
        let make_symlink = |src: &Path, dst: &Path| -> std::io::Result<()> {
            #[cfg(unix)]
            {
                std::os::unix::fs::symlink(src, dst)
            }
            #[cfg(windows)]
            {
                std::os::windows::fs::symlink_file(src, dst)
            }
        };
        if make_symlink(&target_log, &link_log).is_ok() {
            assert!(
                save_log_file_atomic(link_log.to_str().unwrap(), "overwrite").is_err(),
                "必须拒绝覆盖符号链接"
            );
            assert_eq!(std::fs::read_to_string(&target_log).unwrap(), "keep-me");

            let _ = make_symlink(&dir.join("nonexistent.exe"), &dangling_link);
            if std::fs::symlink_metadata(&dangling_link).is_ok() {
                assert!(
                    save_log_file_atomic(dangling_link.to_str().unwrap(), "overwrite").is_err(),
                    "必须拒绝覆盖悬空符号链接"
                );
            }
        }

        let _ = std::fs::remove_dir_all(&dir);
    }
}

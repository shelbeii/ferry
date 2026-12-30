//! 内置浏览器：在主窗口右侧的抽屉里（BrowserDrawer.vue）。标签、地址栏是 Ferry 自己的界面；
//! 每个标签页是一个网页视图，开发者工具是另一个网页视图（DevTools 的界面，连到这个标签），都盖在抽屉里留出的位置上。
//! 位置由界面算好传过来（browser_layout），抽屉关着、上面有别的对话框时界面让这里藏起来。
//! 一个窗口里放多个网页视图要用 Tauri 的 unstable 功能（Window::add_child），版本由 Cargo.lock 固定。
//!
//! 浏览器的网页视图用单独的数据目录（数据目录下的 browser，和 Ferry 界面的分开，能单独清理），
//! 并打开只听本机的调试端口（随机端口）：停靠在页面里的开发者工具通过它连到网页。Ferry 界面不在这个端口上。
//!
//! 安全：网页是远程地址，Tauri 不允许远程页面调用 Ferry 的命令；这里的命令也都只认主窗口。
//! 标签页不能跳到 Ferry 界面的地址（tauri.localhost 等）和调试端口。

use std::collections::{HashMap, HashSet, VecDeque};
use std::io::{Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
#[cfg(not(windows))]
use tauri::webview::NewWindowResponse;
use tauri::webview::{PageLoadEvent, WebviewBuilder};
use tauri::window::Color;
use tauri::{
    AppHandle, Emitter, LogicalPosition, LogicalSize, Manager, Rect, Url, Webview, WebviewUrl,
};

const MAIN: &str = "main";
const TAB_PREFIX: &str = "browser-tab-";
const DEVTOOLS_PREFIX: &str = "browser-dt-";
const MAX_TABS: usize = 20;
const POPUP_WINDOW: Duration = Duration::from_secs(5);
const POPUP_MAX_PER_WINDOW: usize = 3;
const POPUP_MAX_PER_WINDOW_USER: usize = 10;
const POPUP_NOTICE_COOLDOWN: Duration = Duration::from_secs(2);
const MAX_CDP_RESPONSE: usize = 2 * 1024 * 1024;

/// 点 target=_blank 的链接（以及 Ctrl / Shift + 点击）时，opener、shell 插件放进每个网页视图的脚本会拦下来，
/// 改成「用系统浏览器打开」，而网页没有权限调用它，结果什么都不发生。
/// 这里在捕获阶段先处理（比插件早）：改成 window.open，由 on_new_window 开成新标签；中键点击也一样
const LINK_SCRIPT: &str = r#"(() => {
  const open = (e, force) => {
    if (e.defaultPrevented) return;
    const a = e.composedPath().find((n) => n instanceof HTMLAnchorElement || n instanceof SVGAElement);
    if (!a) return;
    const href = typeof a.href === 'string' ? a.href : a.href && a.href.baseVal;
    const target = a.getAttribute('target') || '';
    if (!href || !/^https?:/i.test(new URL(href, location.href).protocol) || a.hasAttribute('download')) return;
    if (!force && target.toLowerCase() !== '_blank') return;
    e.preventDefault();
    // shell 插件的脚本不看 defaultPrevented，只看 target：这次点击处理完之前先去掉，免得它再去调用（会在控制台报错）
    if (target) {
      a.removeAttribute('target');
      setTimeout(() => a.setAttribute('target', target));
    }
    window.open(new URL(href, location.href).href, '_blank', 'noopener');
  };
  addEventListener('click', (e) => { if (e.button === 0 && !e.altKey) open(e, e.ctrlKey || e.metaKey || e.shiftKey); }, true);
  addEventListener('auxclick', (e) => { if (e.button === 1) open(e, true); }, true);
})();"#;

/// 自动登录：在登录页里找到密码框和它前面的账号框，填好后点「登录」。单页网站的登录框常在加载完之后才画出来，最多等 20 秒。
/// 同一个标签（同一个网站）只自动点一次登录（sessionStorage 记着），密码不对时不会反复提交，之后再加载只填不点。
/// 填值用原生的 value 设置器再发 input / change 事件，React、Vue 的输入框才会认。
const FILL_SCRIPT: &str = r#"((u, p) => {
  const KEY = 'ferry.autologin';
  let tried = false;
  try { tried = sessionStorage.getItem(KEY) === '1'; } catch (e) {}
  const shown = (el) => el && el.getClientRects().length > 0 && !el.disabled && !el.readOnly;
  const put = (el, v) => {
    const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, v);
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  };
  const find = () => {
    const pw = [...document.querySelectorAll('input[type=password]')].find(shown);
    if (!pw) return null;
    const all = [...document.querySelectorAll('input')].filter(shown);
    const user = all.slice(0, all.indexOf(pw)).reverse().find((el) => /^(text|email|tel|)$/i.test(el.getAttribute('type') || ''));
    return { pw, user };
  };
  const submit = (pw) => {
    const form = pw.form;
    const scope = form || document;
    const btns = [...scope.querySelectorAll('button, input[type=submit], [role=button]')].filter(shown);
    const btn = btns.find((b) => /^(登\s*录|登\s*入|log\s*in|sign\s*in|login)$/i.test((b.textContent || b.value || '').trim()))
      || btns.find((b) => (b.getAttribute('type') || '').toLowerCase() === 'submit');
    if (btn) btn.click();
    else if (form && form.requestSubmit) form.requestSubmit();
    else pw.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', keyCode: 13, which: 13, bubbles: true }));
  };
  const start = Date.now();
  const tick = () => {
    const f = find();
    if (!f) {
      if (Date.now() - start < 20000) setTimeout(tick, 300);
      return;
    }
    if (f.user && u) put(f.user, u);
    put(f.pw, p);
    if (tried) return;
    try { sessionStorage.setItem(KEY, '1'); } catch (e) {}
    setTimeout(() => submit(f.pw), 400);
  };
  tick();
})"#;

/// 浏览器网页视图的数据目录（数据目录下的 browser）；None = 用系统默认位置（macOS）
pub struct BrowserDir(pub Option<PathBuf>);

#[derive(Default)]
pub struct Browser(Mutex<Tabs>);

#[derive(Default)]
struct Tabs {
    next: u32,
    active: u32,
    list: Vec<Tab>,
    /// 单调递增的释放纪元：每次 browser_release 递增，用于在途异步建视图/建 DevTools 返回时识别已失效代次
    release_epoch: u64,
    /// 单调递增的异步建视图令牌
    next_create_token: u64,
    /// 正在异步创建标签网页视图的登记：tab_id -> (release_epoch, create_token)
    creating_tabs: HashMap<u32, (u64, u64)>,
    /// 标签网页视图创建期间收到的最新导航目标（例如空白页连按两次回车）：建好后自动导航过去
    pending_nav: HashMap<u32, Url>,
    /// 开发者工具连接用的本机调试端口，无存活子视图重建时会复核或重选新鲜空闲端口
    port: Option<u16>,
    /// 仅在释放/最后一个视图关闭/创建失败且无存活或在途视图时置 true，避免并发创建期间重复探活覆盖活跃端口
    port_recheck_needed: bool,
    /// 开发模式 devUrl 端口（仅 debug_assertions 生效），阻止内置浏览器导航或嵌入主界面开发服务
    dev_port: Option<u16>,
    /// 页面触发新窗口（window.open / target=_blank）的滑动时间窗口，防止脚本弹窗刷爆 WebView2
    popup_times: VecDeque<Instant>,
    /// 最近一次弹窗被拦截提示的时间与原因（节流防止脚本死循环刷屏）
    last_popup_notice: Option<(PopupDecision, Instant)>,
    /// 界面给的位置：网页、开发者工具；None = 藏起来
    page: Option<Bounds>,
    devtools: Option<Bounds>,
    /// 藏起来、已经挂起 / 降低内存的网页视图（标签）
    parked: HashSet<String>,
    /// 正在异步创建开发者工具子视图的标签登记：tab_id -> (release_epoch, create_token)
    creating_devtools: HashMap<u32, (u64, u64)>,
    /// 打开时要自动登录的标签（「软件」页「打开网页」选了账号）：网页加载完时填好、点登录
    logins: HashMap<u32, Login>,
    /// 用户同意了证书不受信任也打开的网站（origin）：Ferry 这次运行期间有效
    cert_ok: HashSet<String>,
    /// 已经问过用户的（同一个网站的几个请求只问一次）
    cert_asked: HashSet<String>,
}

#[derive(Debug, PartialEq, Eq)]
enum TabCreateOutcome {
    Committed { pending_nav: Option<Url> },
    DiscardOrphan,
    FailedCurrent,
    Stale,
}

#[derive(Debug, PartialEq, Eq)]
enum DevToolsCreateOutcome {
    Committed,
    DiscardOrphan,
    FailedCurrent,
    Stale,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PopupDecision {
    Allow,
    MaxTabs,
    RateLimited,
}

struct ActivatePlan {
    blank: bool,
    create_req: Option<(Url, u64, u64)>,
}

struct DevToolsTogglePlan {
    open: bool,
    create_req: Option<(u64, u64)>,
}

impl Tabs {
    fn is_tab_creating(&self, id: u32) -> bool {
        self.creating_tabs
            .get(&id)
            .is_some_and(|&(epoch, _)| epoch == self.release_epoch)
    }

    fn begin_tab_create(&mut self, id: u32, has_existing_view: bool) -> Option<(u64, u64)> {
        if has_existing_view
            || self.is_tab_creating(id)
            || !self.list.iter().any(|x| x.id == id)
        {
            return None;
        }
        self.next_create_token += 1;
        let pair = (self.release_epoch, self.next_create_token);
        self.creating_tabs.insert(id, pair);
        Some(pair)
    }

    fn finish_tab_create(
        &mut self,
        id: u32,
        epoch: u64,
        token: u64,
        succeeded: bool,
    ) -> TabCreateOutcome {
        let matched = self.creating_tabs.get(&id) == Some(&(epoch, token));
        if matched {
            self.creating_tabs.remove(&id);
        }
        let still_valid =
            matched && self.release_epoch == epoch && self.list.iter().any(|x| x.id == id);
        if succeeded {
            if still_valid {
                let pending_nav = self.pending_nav.remove(&id);
                TabCreateOutcome::Committed { pending_nav }
            } else {
                if self.release_epoch == epoch {
                    self.pending_nav.remove(&id);
                }
                TabCreateOutcome::DiscardOrphan
            }
        } else if still_valid {
            self.pending_nav.remove(&id);
            TabCreateOutcome::FailedCurrent
        } else {
            TabCreateOutcome::Stale
        }
    }

    fn is_devtools_creating(&self, id: u32) -> bool {
        self.creating_devtools
            .get(&id)
            .is_some_and(|&(epoch, _)| epoch == self.release_epoch)
    }

    fn begin_devtools_create(&mut self, id: u32, has_existing_view: bool) -> Option<(u64, u64)> {
        let wanted = self.list.iter().any(|x| x.id == id && x.devtools);
        if !wanted || has_existing_view || self.is_devtools_creating(id) {
            return None;
        }
        self.next_create_token += 1;
        let pair = (self.release_epoch, self.next_create_token);
        self.creating_devtools.insert(id, pair);
        Some(pair)
    }

    fn finish_devtools_create(
        &mut self,
        id: u32,
        epoch: u64,
        token: u64,
        succeeded: bool,
    ) -> DevToolsCreateOutcome {
        let matched = self.creating_devtools.get(&id) == Some(&(epoch, token));
        if matched {
            self.creating_devtools.remove(&id);
        }
        let same_epoch = matched && self.release_epoch == epoch;
        let still_wanted =
            same_epoch && self.list.iter().any(|x| x.id == id && x.devtools);
        if succeeded {
            if still_wanted {
                DevToolsCreateOutcome::Committed
            } else {
                DevToolsCreateOutcome::DiscardOrphan
            }
        } else if same_epoch && self.list.iter().any(|x| x.id == id) {
            DevToolsCreateOutcome::FailedCurrent
        } else {
            DevToolsCreateOutcome::Stale
        }
    }

    fn has_in_flight_creators(&self) -> bool {
        !self.creating_tabs.is_empty() || !self.creating_devtools.is_empty()
    }

    fn mark_port_recheck_if_idle(&mut self, has_live_views: bool) {
        if !has_live_views && !self.has_in_flight_creators() {
            self.port_recheck_needed = true;
        }
    }

    fn remove_tab(&mut self, id: u32) -> Option<u32> {
        let i = self.list.iter().position(|x| x.id == id)?;
        self.list.remove(i);
        self.logins.remove(&id);
        self.creating_tabs.remove(&id);
        self.pending_nav.remove(&id);
        self.creating_devtools.remove(&id);
        let next = match self.list.len() {
            0 => {
                self.active = 0;
                if !self.has_in_flight_creators() {
                    self.port_recheck_needed = true;
                }
                0
            }
            n if self.active == id => self.list[i.min(n - 1)].id,
            _ => self.active,
        };
        Some(next)
    }

    fn mark_released(&mut self) {
        self.release_epoch += 1;
        self.parked.clear();
        self.creating_tabs.clear();
        self.pending_nav.clear();
        self.creating_devtools.clear();
        self.logins.clear();
        self.port_recheck_needed = true;
        for tab in &mut self.list {
            tab.devtools = false;
            tab.loading = false;
        }
    }

    fn allow_popup(&mut self, now: Instant, user_initiated: bool) -> PopupDecision {
        if self.list.len() >= MAX_TABS {
            return PopupDecision::MaxTabs;
        }
        while self
            .popup_times
            .front()
            .is_some_and(|&ts| now.saturating_duration_since(ts) >= POPUP_WINDOW)
        {
            self.popup_times.pop_front();
        }
        let limit = if user_initiated {
            POPUP_MAX_PER_WINDOW_USER
        } else {
            POPUP_MAX_PER_WINDOW
        };
        if self.popup_times.len() >= limit {
            return PopupDecision::RateLimited;
        }
        self.popup_times.push_back(now);
        PopupDecision::Allow
    }

    fn should_emit_popup_notice(&mut self, decision: PopupDecision, now: Instant) -> bool {
        if decision == PopupDecision::Allow {
            return false;
        }
        let suppress = self.last_popup_notice.is_some_and(|(prev, ts)| {
            prev == decision && now.saturating_duration_since(ts) < POPUP_NOTICE_COOLDOWN
        });
        if suppress {
            return false;
        }
        self.last_popup_notice = Some((decision, now));
        true
    }

    fn plan_activate(&mut self, id: u32, has_existing_view: bool) -> Option<ActivatePlan> {
        let tab = self.list.iter().find(|x| x.id == id)?;
        let blank = tab.url.is_empty();
        let url = tab.url.clone();
        let (port, dev_port) = (self.port, self.dev_port);
        self.active = id;
        // 网页视图释放掉了（抽屉收起太久，browser_release）：按记住的地址重新打开，并用 creating_tabs 去重
        let create_req = if !blank && !has_existing_view {
            parse(&url, port, dev_port).ok().and_then(|u| {
                self.begin_tab_create(id, has_existing_view)
                    .map(|(epoch, token)| (u, epoch, token))
            })
        } else {
            None
        };
        if create_req.is_some() {
            if let Some(tab) = self.list.iter_mut().find(|x| x.id == id) {
                tab.loading = true;
            }
        }
        Some(ActivatePlan { blank, create_req })
    }

    fn plan_toggle_devtools(
        &mut self,
        id: u32,
        has_existing_dt: bool,
    ) -> Result<DevToolsTogglePlan, String> {
        let tab = self.list.iter_mut().find(|x| x.id == id).ok_or("没有标签页")?;
        tab.devtools = !tab.devtools;
        let open = tab.devtools;
        let create_req = if open {
            self.begin_devtools_create(id, has_existing_dt)
        } else {
            None
        };
        Ok(DevToolsTogglePlan { open, create_req })
    }
}

fn popup_reject_notice(decision: PopupDecision) -> Option<String> {
    match decision {
        PopupDecision::Allow => None,
        PopupDecision::MaxTabs => Some(format!("已达 {MAX_TABS} 个标签页上限，请先关闭部分标签页")),
        PopupDecision::RateLimited => Some("新标签打开过于频繁，请稍后再试".into()),
    }
}

pub fn init_dev_port(app: &AppHandle, dev_port: Option<u16>) {
    lock(app).dev_port = dev_port;
}

/// 界面传来的账号密码
#[derive(Clone, Deserialize)]
pub struct LoginIn {
    user: String,
    password: String,
}

/// 一个标签的自动登录：只在打开的那个网站（origin）上填，最多填 left 次、until 之前有效（之后从内存里删掉）
struct Login {
    origin: String,
    user: String,
    password: String,
    left: u8,
    until: Instant,
}

fn set_login(t: &mut Tabs, id: u32, url: &Url, login: Option<LoginIn>) {
    match login {
        Some(l) => {
            t.logins.insert(
                id,
                Login {
                    origin: url.origin().ascii_serialization(),
                    user: l.user,
                    password: l.password,
                    left: 3,
                    until: Instant::now() + Duration::from_secs(120),
                },
            );
        }
        None => {
            t.logins.remove(&id);
        }
    }
}

/// 网页加载完：这个标签要自动登录、还是打开时的那个网站，就填账号密码
fn autofill(app: &AppHandle, v: &Webview, url: &Url) {
    let Some(id) = tab_id(v.label()) else { return };
    let script = {
        let mut t = lock(app);
        let Some(l) = t.logins.get_mut(&id) else { return };
        if Instant::now() > l.until {
            t.logins.remove(&id);
            return;
        }
        if url.origin().ascii_serialization() != l.origin {
            return;
        }
        l.left = l.left.saturating_sub(1);
        let js = format!(
            "{FILL_SCRIPT}({}, {});",
            serde_json::to_string(&l.user).unwrap_or_default(),
            serde_json::to_string(&l.password).unwrap_or_default()
        );
        if l.left == 0 {
            t.logins.remove(&id);
        }
        js
    };
    let _ = v.eval(&script);
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Tab {
    id: u32,
    /// 空 = 新标签页（还没打开网页，也还没建网页视图，界面显示起始页）
    url: String,
    title: String,
    loading: bool,
    /// 开发者工具开着
    devtools: bool,
    /// 网页图标（data:image/png;base64,…），没有时为空
    icon: String,
}

#[derive(Clone, Serialize)]
pub struct Snapshot {
    tabs: Vec<Tab>,
    active: u32,
}

/// 抽屉里的位置（主窗口里的逻辑像素，和网页的 CSS 像素一样）
#[derive(Clone, Copy, Deserialize, PartialEq)]
pub struct Bounds {
    x: f64,
    y: f64,
    width: f64,
    height: f64,
}

impl Bounds {
    fn rect(&self) -> Rect {
        Rect {
            position: LogicalPosition::new(self.x, self.y).into(),
            size: LogicalSize::new(self.width.max(1.0), self.height.max(1.0)).into(),
        }
    }
}

fn tab_label(id: u32) -> String {
    format!("{TAB_PREFIX}{id}")
}

fn devtools_label(id: u32) -> String {
    format!("{DEVTOOLS_PREFIX}{id}")
}

fn tab_id(label: &str) -> Option<u32> {
    label
        .strip_prefix(TAB_PREFIX)
        .or_else(|| label.strip_prefix(DEVTOOLS_PREFIX))?
        .parse()
        .ok()
}

fn main_only(webview: &Webview) -> Result<(), String> {
    if webview.label() == MAIN {
        Ok(())
    } else {
        Err("不允许从这里调用".into())
    }
}

fn lock(app: &AppHandle) -> std::sync::MutexGuard<'_, Tabs> {
    app.state::<Browser>().inner().0.lock().unwrap()
}

fn is_blocked_tauri_domain(url: &Url) -> bool {
    match url.host() {
        Some(url::Host::Domain(d)) => {
            let norm = d.trim_end_matches('.').to_ascii_lowercase();
            matches!(
                norm.as_str(),
                "tauri.localhost" | "ipc.localhost" | "asset.localhost"
            ) || norm.ends_with(".tauri.localhost")
                || norm.ends_with(".ipc.localhost")
                || norm.ends_with(".asset.localhost")
        }
        _ => false,
    }
}

fn is_local_host(url: &Url) -> bool {
    match url.host() {
        Some(url::Host::Domain(d)) => {
            let norm = d.trim_end_matches('.').to_ascii_lowercase();
            norm == "localhost" || norm.ends_with(".localhost")
        }
        Some(url::Host::Ipv4(ip)) => ip.is_loopback() || ip.is_unspecified(),
        Some(url::Host::Ipv6(ip)) => {
            ip.is_loopback()
                || ip.is_unspecified()
                || ip
                    .to_ipv4_mapped()
                    .is_some_and(|v4| v4.is_loopback() || v4.is_unspecified())
        }
        None => false,
    }
}

fn allowed_network_url(url: &Url, port: Option<u16>, dev_port: Option<u16>) -> bool {
    if is_blocked_tauri_domain(url) {
        return false;
    }
    if is_local_host(url) {
        let target_port = url.port_or_known_default();
        if port.is_some() && target_port == port {
            return false;
        }
        if dev_port.is_some() && target_port == dev_port {
            return false;
        }
    }
    true
}

/// 标签页（含其内部 iframe）可以打开的地址：http / https，以及安全内联协议 about:blank、about:srcdoc、data:、blob:；
/// Ferry 界面自己的地址（含尾点/子域变体）、开发模式 devUrl 端口和所有指向本机调试端口的回环/未指定地址均拒绝
fn allowed(url: &Url, port: Option<u16>, dev_port: Option<u16>) -> bool {
    match url.scheme() {
        "http" | "https" => allowed_network_url(url, port, dev_port),
        "about" => matches!(
            url.path().to_ascii_lowercase().as_str(),
            "blank" | "srcdoc"
        ),
        "data" => true,
        "blob" => match Url::parse(url.path()) {
            Ok(inner) if matches!(inner.scheme(), "http" | "https" | "ws" | "wss") => {
                allowed_network_url(&inner, port, dev_port)
            }
            Ok(inner) if inner.scheme() == "null" => true,
            Ok(_) => false,
            Err(_) => true,
        },
        _ => false,
    }
}

fn is_about_blank(url: &Url) -> bool {
    url.as_str().eq_ignore_ascii_case("about:blank")
}

#[cfg(any(windows, test))]
fn bootstrap_blank_url() -> Url {
    Url::parse("about:blank").expect("about:blank is a valid URL")
}

/// Windows 首跳 about:blank 引导守卫：确保在挂齐全部 WebView2 钩子前的 about:blank
/// 导航/加载/标题事件不会覆写 tab.url 或提前结束 loading 状态，且不影响后续真实导航。
#[cfg(any(windows, test))]
struct BootstrapGuard {
    nav_pending: std::sync::atomic::AtomicBool,
    load_pending: std::sync::atomic::AtomicBool,
}

#[cfg(any(windows, test))]
impl BootstrapGuard {
    fn new() -> Self {
        Self {
            nav_pending: std::sync::atomic::AtomicBool::new(true),
            load_pending: std::sync::atomic::AtomicBool::new(true),
        }
    }

    fn should_ignore_nav(&self, url: &Url) -> bool {
        use std::sync::atomic::Ordering;
        if is_about_blank(url) && self.nav_pending.load(Ordering::Acquire) {
            return true;
        }
        self.nav_pending.store(false, Ordering::Release);
        false
    }

    fn should_ignore_load(&self, url: &Url) -> bool {
        use std::sync::atomic::Ordering;
        if is_about_blank(url) && self.load_pending.load(Ordering::Acquire) {
            return true;
        }
        self.load_pending.store(false, Ordering::Release);
        false
    }

    fn should_ignore_title(&self, current_url: Option<&Url>) -> bool {
        use std::sync::atomic::Ordering;
        self.load_pending.load(Ordering::Acquire) && current_url.is_some_and(is_about_blank)
    }
}

#[cfg(any(windows, test))]
fn devtools_nav_allowed(url: &Url, base: &str) -> bool {
    is_about_blank(url) || url.as_str().starts_with(base)
}

#[cfg(any(windows, test))]
fn frame_url_allowed(raw: &str, port: Option<u16>, dev_port: Option<u16>) -> bool {
    let Ok(u) = Url::parse(raw.trim()) else {
        return false;
    };
    allowed(&u, port, dev_port)
}

#[cfg(any(windows, test))]
fn devtools_frame_allowed(raw: &str, port: Option<u16>) -> bool {
    let Ok(u) = Url::parse(raw.trim()) else {
        return false;
    };
    if is_blocked_tauri_domain(&u) {
        return false;
    }
    match u.scheme() {
        "http" => port.is_some_and(|p| u.as_str().starts_with(&format!("http://127.0.0.1:{p}/devtools/"))),
        "about" => matches!(
            u.path().to_ascii_lowercase().as_str(),
            "blank" | "srcdoc"
        ),
        "data" | "devtools" => true,
        "blob" => match Url::parse(u.path()) {
            Ok(inner) if inner.scheme() == "http" => {
                port.is_some_and(|p| {
                    inner.as_str().starts_with(&format!("http://127.0.0.1:{p}/"))
                })
            }
            Ok(inner) if inner.scheme() == "null" => true,
            Ok(_) => false,
            Err(_) => true,
        },
        _ => false,
    }
}

fn parse(url: &str, port: Option<u16>, dev_port: Option<u16>) -> Result<Url, String> {
    let u = Url::parse(url.trim()).map_err(|e| format!("网址不对：{e}"))?;
    if !matches!(u.scheme(), "http" | "https") || !allowed(&u, port, dev_port) {
        return Err(format!("只能打开 http / https 网址：{url}"));
    }
    Ok(u)
}

fn parse_cert_url(url: &str, port: Option<u16>, dev_port: Option<u16>) -> Result<Url, String> {
    let u = Url::parse(url.trim()).map_err(|e| format!("网址不对：{e}"))?;
    if !matches!(u.scheme(), "http" | "https" | "ws" | "wss")
        || !allowed_network_url(&u, port, dev_port)
    {
        return Err(format!("不允许放行该地址的证书：{url}"));
    }
    Ok(u)
}

#[cfg(any(windows, test))]
fn same_nav_url(a: &Url, b: &str) -> bool {
    let Ok(bu) = Url::parse(b.trim()) else {
        return false;
    };
    if a.scheme() != bu.scheme() || a.origin() != bu.origin() || a.query() != bu.query() {
        return false;
    }
    a.path().trim_end_matches('/') == bu.path().trim_end_matches('/')
}

#[cfg(any(windows, test))]
fn is_top_level_cert_request(
    req: &Url,
    tracked_tab_url: Option<&str>,
    sender_source: Option<&str>,
) -> bool {
    if matches!(req.scheme(), "ws" | "wss") {
        return false;
    }
    if let Some(tracked) = tracked_tab_url.filter(|s| !s.is_empty()) {
        if same_nav_url(req, tracked) {
            return true;
        }
        if let Some(src) = sender_source.filter(|s| !s.is_empty()) {
            return same_nav_url(req, src);
        }
        return false;
    }
    if let Some(src) = sender_source.filter(|s| !s.is_empty()) {
        return same_nav_url(req, src);
    }
    true
}

fn snapshot(app: &AppHandle) -> Snapshot {
    let t = lock(app);
    Snapshot {
        tabs: t.list.clone(),
        active: t.active,
    }
}

fn changed(app: &AppHandle) {
    let _ = app.emit_to(MAIN, "browser-tabs", snapshot(app));
}

fn update(app: &AppHandle, label: &str, f: impl FnOnce(&mut Tab)) {
    let Some(id) = tab_id(label) else { return };
    {
        let mut t = lock(app);
        match t.list.iter_mut().find(|t| t.id == id) {
            Some(tab) => f(tab),
            None => return,
        }
    }
    changed(app);
}

/// 按界面给的位置摆放：只显示当前标签的网页和它的开发者工具，其他的藏起来
fn layout(app: &AppHandle) {
    let Some(w) = app.get_window(MAIN) else {
        return;
    };
    let (active, page, devtools, show_devtools) = {
        let t = lock(app);
        let tab = t.list.iter().find(|x| x.id == t.active);
        (
            t.active,
            t.page,
            t.devtools,
            tab.is_some_and(|x| x.devtools),
        )
    };
    for v in w.webviews() {
        let label = v.label();
        let Some(id) = tab_id(label) else { continue };
        let target = if label.starts_with(TAB_PREFIX) {
            page
        } else if show_devtools {
            devtools
        } else {
            None
        };
        match target.filter(|_| id == active) {
            Some(b) => {
                let _ = v.set_bounds(b.rect());
                let _ = v.show();
                if lock(app).parked.remove(label) {
                    park(&v, false);
                }
            }
            None => {
                let _ = v.hide();
                if lock(app).parked.insert(label.to_string()) {
                    park(&v, true);
                }
            }
        }
    }
}

/// 主窗口跨不同 DPI 显示器或缩放变化后，按新屏 DPI 强制重排活跃的子 WebView2（绕过逻辑坐标相等缓存）
pub fn on_window_scale_changed(app: &AppHandle) {
    layout(app);
}

/// 主窗口位置移动后，通知活跃子 WebView2 同步父窗口坐标，防止网页原生 <select>/日期弹框留在旧位置
#[cfg(windows)]
pub fn on_window_moved(app: &AppHandle) {
    let Some(w) = app.get_window(MAIN) else {
        return;
    };
    let (active, page_visible, show_devtools) = {
        let t = lock(app);
        let tab = t.list.iter().find(|x| x.id == t.active);
        (t.active, t.page.is_some(), tab.is_some_and(|x| x.devtools))
    };
    if !page_visible {
        return;
    }
    for v in w.webviews() {
        let label = v.label();
        let Some(id) = tab_id(label) else { continue };
        if id != active {
            continue;
        }
        if label.starts_with(TAB_PREFIX) || show_devtools {
            let _ = v.with_webview(|pw| unsafe {
                let _ = pw.controller().NotifyParentWindowPositionChanged();
            });
        }
    }
}

#[cfg(not(windows))]
pub fn on_window_moved(_: &AppHandle) {}

/// 藏起来的网页省资源：网页挂起（脚本、定时器停下，不占 CPU），并让浏览器尽量少占内存；再显示时恢复。
/// 开发者工具只降内存，不挂起（它和网页之间连着调试连接）
#[cfg(windows)]
fn park(v: &Webview, on: bool) {
    use webview2_com::Microsoft::Web::WebView2::Win32::{
        ICoreWebView2_19, ICoreWebView2_3, COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW,
        COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL,
    };
    use webview2_com::TrySuspendCompletedHandler;
    use windows::core::Interface;

    let page = v.label().starts_with(TAB_PREFIX);
    let _ = v.with_webview(move |pw| unsafe {
        let Ok(core) = pw.controller().CoreWebView2() else {
            return;
        };
        if let Ok(c) = core.cast::<ICoreWebView2_19>() {
            let _ = c.SetMemoryUsageTargetLevel(if on {
                COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW
            } else {
                COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL
            });
        }
        if !page {
            return;
        }
        if let Ok(c) = core.cast::<ICoreWebView2_3>() {
            if on {
                // 放音乐、视频时等情况 WebView2 会不挂起，那就照样跑
                let _ = c.TrySuspend(&TrySuspendCompletedHandler::create(Box::new(|_, _| Ok(()))));
            } else {
                let _ = c.Resume();
            }
        }
    });
}

#[cfg(not(windows))]
fn park(_: &Webview, _: bool) {}

fn decode_chunked_body(mut src: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    loop {
        let crlf = src.windows(2).position(|w| w == b"\r\n")?;
        let line = std::str::from_utf8(&src[..crlf]).ok()?.trim();
        let hex = line.split(';').next()?.trim();
        let len = usize::from_str_radix(hex, 16).ok()?;
        src = &src[crlf + 2..];
        if len == 0 {
            return Some(out);
        }
        if src.len() < len + 2 || &src[len..len + 2] != b"\r\n" {
            return None;
        }
        if out.len().saturating_add(len) > MAX_CDP_RESPONSE {
            return None;
        }
        out.extend_from_slice(&src[..len]);
        src = &src[len + 2..];
    }
}

fn http_get_local_json(port: u16, path: &str, timeout: Duration) -> Option<serde_json::Value> {
    let addr = SocketAddr::from(([127, 0, 0, 1], port));
    let mut stream = TcpStream::connect_timeout(&addr, timeout).ok()?;
    let _ = stream.set_read_timeout(Some(timeout));
    let _ = stream.set_write_timeout(Some(timeout));
    let req = format!("GET {path} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nConnection: close\r\n\r\n");
    stream.write_all(req.as_bytes()).ok()?;

    let mut raw = Vec::new();
    let mut buf = [0u8; 4096];
    loop {
        match stream.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => {
                if raw.len().saturating_add(n) > MAX_CDP_RESPONSE {
                    return None;
                }
                raw.extend_from_slice(&buf[..n]);
            }
            Err(_) => break,
        }
    }
    let sep = raw.windows(4).position(|w| w == b"\r\n\r\n")?;
    let header_str = std::str::from_utf8(&raw[..sep]).ok()?;
    let status_line = header_str.lines().next()?;
    let mut parts = status_line.split_whitespace();
    let proto = parts.next()?;
    let code = parts.next()?;
    if !proto.starts_with("HTTP/1.") || code != "200" {
        return None;
    }
    let chunked = header_str.lines().skip(1).any(|line| {
        let lower = line.to_ascii_lowercase();
        lower.starts_with("transfer-encoding:") && lower.contains("chunked")
    });
    let body = &raw[sep + 4..];
    if chunked {
        let decoded = decode_chunked_body(body)?;
        serde_json::from_slice(&decoded).ok()
    } else {
        serde_json::from_slice(body).ok()
    }
}

fn is_live_cdp_server(port: u16) -> bool {
    let Some(v) = http_get_local_json(port, "/json/version", Duration::from_millis(250)) else {
        return false;
    };
    let Some(obj) = v.as_object() else {
        return false;
    };
    let has_browser = obj
        .get("Browser")
        .and_then(|x| x.as_str())
        .is_some_and(|s| !s.is_empty());
    let has_ws = obj
        .get("webSocketDebuggerUrl")
        .and_then(|x| x.as_str())
        .is_some_and(|s| s.starts_with("ws://"));
    has_browser && has_ws
}

#[cfg(any(windows, test))]
fn verify_cdp_target(port: u16, target_id: &str) -> Result<(), String> {
    let v = http_get_local_json(port, "/json/list", Duration::from_millis(500)).ok_or_else(
        || {
            "调试端口无响应或已被其他本机程序占用，已拒绝连接开发者工具，请关闭内置浏览器中的所有标签页后重新打开，或重启 Ferry 后再试"
                .to_string()
        },
    )?;
    let matched = v.as_array().is_some_and(|arr| {
        arr.iter()
            .any(|item| item.get("id").and_then(|x| x.as_str()) == Some(target_id))
    });
    if !matched {
        return Err(
            "调试端口归属校验失败（可能已被其他本机服务占用），已拒绝连接开发者工具，请关闭内置浏览器中的所有标签页后重新打开，或重启 Ferry 后再试"
                .into(),
        );
    }
    Ok(())
}

fn pick_free_port() -> Option<u16> {
    TcpListener::bind("127.0.0.1:0")
        .and_then(|l| l.local_addr())
        .map(|a| a.port())
        .ok()
}

fn port_is_free(p: u16) -> bool {
    TcpListener::bind(("127.0.0.1", p)).is_ok()
}

fn resolve_cdp_port_with<FIsCdp, FPick>(
    current: Option<u16>,
    has_live_views: bool,
    is_cdp: FIsCdp,
    pick: FPick,
) -> Option<u16>
where
    FIsCdp: FnOnce(u16) -> bool,
    FPick: FnOnce() -> Option<u16>,
{
    if has_live_views {
        return current.or_else(pick);
    }
    if let Some(p) = current {
        // 旧子视图全部关闭后：
        // - 若旧端口已释放空闲，说明旧 WebView2 进程已完全退出，重新分配新鲜端口避免长期复用陈旧随机端口；
        // - 若旧端口仍在占用且经 /json/version 确认是正在退出中的 WebView2 CDP，则暂留该端口避免 ERROR_INVALID_STATE；
        // - 若旧端口已被无关本地服务占走，立刻丢弃并重选空闲端口。
        if !port_is_free(p) && is_cdp(p) {
            return Some(p);
        }
    }
    pick()
}

fn has_live_browser_views(app: &AppHandle) -> bool {
    app.get_window(MAIN)
        .map(|w| w.webviews().into_iter().any(|v| tab_id(v.label()).is_some()))
        .unwrap_or(false)
}

fn port_with<FHasLive, FIsCdp, FPick>(
    tabs: &Mutex<Tabs>,
    has_live_views: FHasLive,
    is_cdp: FIsCdp,
    pick: FPick,
) -> Option<u16>
where
    FHasLive: Fn() -> bool,
    FIsCdp: FnOnce(u16) -> bool,
    FPick: FnOnce() -> Option<u16>,
{
    let live = has_live_views();
    let current = {
        let mut t = tabs.lock().unwrap();
        if t.port.is_some() && (live || !t.port_recheck_needed) {
            t.port_recheck_needed = false;
            return t.port;
        }
        t.port
    };
    let resolved = resolve_cdp_port_with(current, live, is_cdp, pick);
    let mut t = tabs.lock().unwrap();
    // 若并发建视图时另一线程已选好并提交新端口（或清除了复核标记），保持同一端口以避免同目录 WebView2 参数不一致
    if t.port == current && (t.port.is_none() || t.port_recheck_needed) {
        t.port = resolved;
        t.port_recheck_needed = resolved.is_none();
    }
    t.port
}

/// 选一个本机空闲的端口给开发者工具用（不在持锁期间执行网络探活）
fn port(app: &AppHandle) -> Option<u16> {
    if !cfg!(windows) {
        return None;
    }
    port_with(
        &app.state::<Browser>().inner().0,
        || has_live_browser_views(app),
        is_live_cdp_server,
        pick_free_port,
    )
}

/// 浏览器网页视图共用的设置（同一个数据目录的网页视图，启动参数必须一样）
fn configure(app: &AppHandle, mut b: WebviewBuilder<tauri::Wry>) -> WebviewBuilder<tauri::Wry> {
    if let Some(d) = &app.state::<BrowserDir>().0 {
        b = b.data_directory(d.clone());
    }
    if let Some(p) = port(app) {
        // 前两项是 Tauri 默认的参数（指定了就不再加默认的）
        b = b.additional_browser_args(&format!(
            "--disable-features=msWebOOUI,msPdfOOUI,msSmartScreenProtection --remote-debugging-address=127.0.0.1 --remote-debugging-port={p} --remote-allow-origins=http://127.0.0.1:{p}"
        ));
    }
    // F12 等不打开 WebView2 自己的开发者工具窗口，由这里转给界面（hook_keys），在抽屉里打开
    b.devtools(!cfg!(windows))
}

fn create_view(app: &AppHandle, id: u32, url: Url) -> Result<Webview, String> {
    let win = app.get_window(MAIN).ok_or("主窗口不在")?;
    let (a1, a2, a3) = (app.clone(), app.clone(), app.clone());
    // Windows 上先用 about:blank 启动子 WebView2，再于单次 with_webview 闭包内同步挂齐全部事件钩子后
    // 立即调用 core.Navigate(target_url)，彻底消除首屏 iframe / 证书校验 TOCTOU 窗口并合并主线程调度。
    #[cfg(windows)]
    let initial_url = bootstrap_blank_url();
    #[cfg(not(windows))]
    let initial_url = url;
    #[cfg(windows)]
    let bs_nav = std::sync::Arc::new(BootstrapGuard::new());
    #[cfg(windows)]
    let bs_load = bs_nav.clone();
    #[cfg(windows)]
    let bs_title = bs_nav.clone();

    #[cfg_attr(windows, allow(unused_mut))]
    let mut b = WebviewBuilder::new(tab_label(id), WebviewUrl::External(initial_url))
        .zoom_hotkeys_enabled(true)
        .initialization_script(LINK_SCRIPT)
        .background_color(Color(255, 255, 255, 255))
        .on_navigation(move |u| {
            let (port, dev_port) = {
                let t = lock(&a1);
                (t.port, t.dev_port)
            };
            if !allowed(u, port, dev_port) {
                return false;
            }
            #[cfg(windows)]
            if bs_nav.should_ignore_nav(u) {
                return true;
            }
            let u = u.to_string();
            update(&a1, &tab_label(id), |t| {
                t.url = u;
                t.loading = true;
            });
            true
        })
        .on_page_load(move |v, p| {
            #[cfg(windows)]
            if bs_load.should_ignore_load(p.url()) {
                return;
            }
            let url = p.url().to_string();
            let done = p.event() == PageLoadEvent::Finished;
            if done {
                autofill(&a2, &v, p.url());
            }
            update(&a2, v.label(), |t| {
                t.url = url;
                t.loading = !done;
            });
        })
        .on_document_title_changed(move |v, title| {
            let url = v.url().ok();
            #[cfg(windows)]
            if bs_title.should_ignore_title(url.as_ref()) {
                return;
            }
            let url = url.map(|u| u.to_string());
            update(&a3, v.label(), |t| {
                t.title = title;
                if let Some(u) = url {
                    t.url = u;
                }
            });
        });
    #[cfg(not(windows))]
    {
        let a4 = app.clone();
        b = b.on_new_window(move |u, _| new_window(&a4, u));
    }
    let v = win
        .add_child(
            configure(app, b),
            LogicalPosition::new(0.0, 0.0),
            LogicalSize::new(1.0, 1.0),
        )
        .map_err(|e| format!("打开网页失败：{e}"))?;
    let _ = v.hide();
    #[cfg(windows)]
    if let Err(e) = attach_windows_hooks_and_navigate(app, &v, url, false) {
        let _ = v.close();
        return Err(format!("打开网页失败：{e}"));
    }
    Ok(v)
}

fn emit_notice(app: &AppHandle, message: &str) {
    let _ = app.emit_to(
        MAIN,
        "browser-notice",
        serde_json::json!({ "message": message }),
    );
}

fn open_popup_tab(app: &AppHandle, u: Url, user_initiated: bool) {
    let now = Instant::now();
    let (decision, notify) = {
        let mut t = lock(app);
        if !matches!(u.scheme(), "http" | "https") || !allowed(&u, t.port, t.dev_port) {
            return;
        }
        let decision = t.allow_popup(now, user_initiated);
        let notify = t.should_emit_popup_notice(decision, now);
        (decision, notify)
    };
    match decision {
        PopupDecision::Allow => {
            let app = app.clone();
            tauri::async_runtime::spawn(async move {
                if let Err(err) = new_tab(&app, Some(u), None) {
                    emit_notice(&app, &err);
                }
            });
        }
        other => {
            if notify {
                if let Some(msg) = popup_reject_notice(other) {
                    emit_notice(app, &msg);
                }
            }
        }
    }
}

/// 非 Windows 路径（macOS / Linux）：网页要开新窗口（target=_blank、window.open）时受标签上限与弹窗频控保护
#[cfg(not(windows))]
fn new_window(app: &AppHandle, u: Url) -> NewWindowResponse<tauri::Wry> {
    open_popup_tab(app, u, false);
    NewWindowResponse::Deny
}

fn new_tab(app: &AppHandle, url: Option<Url>, login: Option<LoginIn>) -> Result<(), String> {
    let (id, create_req) = {
        let mut t = lock(app);
        if t.list.len() >= MAX_TABS {
            return Err(format!("最多同时打开 {MAX_TABS} 个标签页，请先关闭不需要的标签"));
        }
        t.next += 1;
        let id = t.next;
        if let Some(u) = &url {
            set_login(&mut t, id, u, login);
        }
        t.list.push(Tab {
            id,
            url: url.as_ref().map(|u| u.to_string()).unwrap_or_default(),
            title: String::new(),
            loading: url.is_some(),
            devtools: false,
            icon: String::new(),
        });
        t.active = id;
        let create_req = url.and_then(|u| {
            t.begin_tab_create(id, false)
                .map(|(epoch, token)| (u, epoch, token))
        });
        (id, create_req)
    };
    if let Some((u, epoch, token)) = create_req {
        let res = create_view(app, id, u);
        let outcome = lock(app).finish_tab_create(id, epoch, token, res.is_ok());
        match (res, outcome) {
            (Ok(v), TabCreateOutcome::DiscardOrphan) => {
                let _ = v.close();
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                return Ok(());
            }
            (
                Ok(v),
                TabCreateOutcome::Committed {
                    pending_nav: Some(next_u),
                },
            ) => {
                let _ = v.navigate(next_u);
            }
            (Err(e), TabCreateOutcome::FailedCurrent) => {
                let live = has_live_browser_views(app);
                {
                    let mut t = lock(app);
                    t.list.retain(|x| x.id != id);
                    t.logins.remove(&id);
                    if t.active == id {
                        t.active = t.list.last().map(|x| x.id).unwrap_or(0);
                    }
                    t.mark_port_recheck_if_idle(live);
                }
                changed(app);
                return Err(e);
            }
            (Err(_), TabCreateOutcome::Stale) => {
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                return Ok(());
            }
            _ => {}
        }
    }
    activate(app, id);
    Ok(())
}

fn activate(app: &AppHandle, id: u32) {
    let Some(ActivatePlan { blank, create_req }) = ({
        let mut t = lock(app);
        // 在 Tabs 锁内检查子视图是否存在（与 browser_release / browser_navigate 串行一致），避免读到刚被释放的陈旧快照
        let has_existing = app.get_webview(&tab_label(id)).is_some();
        t.plan_activate(id, has_existing)
    }) else {
        return;
    };
    if let Some((u, epoch, token)) = create_req {
        let res = create_view(app, id, u);
        let outcome = lock(app).finish_tab_create(id, epoch, token, res.is_ok());
        match (res, outcome) {
            (Ok(v), TabCreateOutcome::DiscardOrphan) => {
                let _ = v.close();
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                layout(app);
                changed(app);
                return;
            }
            (
                Ok(v),
                TabCreateOutcome::Committed {
                    pending_nav: Some(next_u),
                },
            ) => {
                let _ = v.navigate(next_u);
            }
            (Err(_), TabCreateOutcome::FailedCurrent) => {
                let live = has_live_browser_views(app);
                let mut t = lock(app);
                if let Some(tab) = t.list.iter_mut().find(|x| x.id == id) {
                    tab.loading = false;
                }
                t.mark_port_recheck_if_idle(live);
            }
            (Err(_), TabCreateOutcome::Stale) => {
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                return;
            }
            _ => {}
        }
    }
    layout(app);
    changed(app);
    // 仅当抽屉已展开且网页区域可见、且该标签仍是当前激活标签时才切焦点
    let (page_visible, still_active) = {
        let t = lock(app);
        (t.page.is_some(), t.active == id)
    };
    if still_active && (blank || page_visible) {
        let target = if blank { MAIN.into() } else { tab_label(id) };
        if let Some(v) = app.get_webview(&target) {
            let _ = v.set_focus();
        }
    }
}

fn active_view(app: &AppHandle) -> Option<Webview> {
    let id = lock(app).active;
    app.get_webview(&tab_label(id))
}

// ---------- 开发者工具 ----------

/// 网页视图在调试端口上的编号（WebView2 的 Target.getTargetInfo）
#[cfg(windows)]
fn target_id(v: &Webview) -> Result<String, String> {
    use webview2_com::CallDevToolsProtocolMethodCompletedHandler;
    use windows::core::w;

    let (tx, rx) = std::sync::mpsc::channel::<Result<String, String>>();
    let tx2 = tx.clone();
    v.with_webview(move |pw| unsafe {
        let r = pw.controller().CoreWebView2().and_then(|core| {
            core.CallDevToolsProtocolMethod(
                w!("Target.getTargetInfo"),
                w!("{}"),
                &CallDevToolsProtocolMethodCompletedHandler::create(Box::new(move |hr, json| {
                    let _ = tx2.send(hr.map(|_| json).map_err(|e| e.to_string()));
                    Ok(())
                })),
            )
        });
        if let Err(e) = r {
            let _ = tx.send(Err(e.to_string()));
        }
    })
    .map_err(|e| e.to_string())?;
    let json = rx
        .recv_timeout(std::time::Duration::from_secs(5))
        .map_err(|_| "等网页回应超时".to_string())??;
    let v: serde_json::Value = serde_json::from_str(&json).map_err(|e| e.to_string())?;
    v["targetInfo"]["targetId"]
        .as_str()
        .map(str::to_string)
        .ok_or_else(|| "没拿到网页的调试编号".into())
}

/// 当前标签的开发者工具：开着就关，关着就开（停靠在抽屉里网页的右边）
fn toggle_devtools(app: &AppHandle) -> Result<(), String> {
    if !cfg!(windows) {
        let page = {
            let t = lock(app);
            app.get_webview(&tab_label(t.active))
        };
        let Some(page) = page else {
            return Ok(()); // 新标签页还没有网页
        };
        // 其他系统：系统自带的开发者工具窗口
        if page.is_devtools_open() {
            page.close_devtools();
        } else {
            page.open_devtools();
        }
        return Ok(());
    }
    let (id, page, open, create_req) = {
        let mut t = lock(app);
        let id = t.active;
        // 在 Tabs 锁内统一检查主视图与 DevTools 视图是否存在，避免与 browser_release 竞态留出空白 DevTools 区域
        let Some(page) = app.get_webview(&tab_label(id)) else {
            return Ok(()); // 新标签页还没有网页（或视图刚被释放）
        };
        let has_existing_dt = app.get_webview(&devtools_label(id)).is_some();
        let DevToolsTogglePlan { open, create_req } = t.plan_toggle_devtools(id, has_existing_dt)?;
        (id, page, open, create_req)
    };
    if let Some((epoch, token)) = create_req {
        let res = create_devtools(app, id, &page);
        let outcome = lock(app).finish_devtools_create(id, epoch, token, res.is_ok());
        match (res, outcome) {
            (Ok(v), DevToolsCreateOutcome::DiscardOrphan) => {
                let _ = v.close();
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                return Ok(());
            }
            (Err(e), DevToolsCreateOutcome::FailedCurrent) => {
                let live = has_live_browser_views(app);
                {
                    let mut t = lock(app);
                    if let Some(tab) = t.list.iter_mut().find(|x| x.id == id) {
                        tab.devtools = false;
                    }
                    t.mark_port_recheck_if_idle(live);
                }
                changed(app);
                return Err(e);
            }
            (Err(_), DevToolsCreateOutcome::Stale) => {
                let live = has_live_browser_views(app);
                lock(app).mark_port_recheck_if_idle(live);
                // 旧纪元超时返回绝不覆盖新纪元的状态
                return Ok(());
            }
            _ => {}
        }
    }
    layout(app);
    changed(app);
    let focus = if open {
        devtools_label(id)
    } else {
        tab_label(id)
    };
    if let Some(v) = app.get_webview(&focus) {
        let _ = v.set_focus();
    }
    Ok(())
}

#[cfg(windows)]
fn create_devtools(app: &AppHandle, id: u32, page: &Webview) -> Result<Webview, String> {
    let port = lock(app).port.ok_or("没有调试端口")?;
    let target = target_id(page)?;
    verify_cdp_target(port, &target)?;
    let base = format!("http://127.0.0.1:{port}/devtools/");
    let url = Url::parse(&format!(
        "{base}devtools_app.html?ws=127.0.0.1:{port}/devtools/page/{target}"
    ))
    .map_err(|e| e.to_string())?;
    let win = app.get_window(MAIN).ok_or("主窗口不在")?;
    let b = WebviewBuilder::new(devtools_label(id), WebviewUrl::External(bootstrap_blank_url()))
        // 开发者工具自己只在调试端口上的页面里跳转（含首跳 about:blank 引导）；里面的链接（文档等）由 NewWindowRequested 开成新标签
        .on_navigation(move |u| devtools_nav_allowed(u, &base));
    let v = win
        .add_child(
            configure(app, b),
            LogicalPosition::new(0.0, 0.0),
            LogicalSize::new(1.0, 1.0),
        )
        .map_err(|e| format!("打开开发者工具失败：{e}"))?;
    let _ = v.hide();
    if let Err(e) = attach_windows_hooks_and_navigate(app, &v, url, true) {
        let _ = v.close();
        return Err(format!("打开开发者工具失败：{e}"));
    }
    Ok(v)
}

#[cfg(not(windows))]
fn create_devtools(_: &AppHandle, _: u32, _: &Webview) -> Result<Webview, String> {
    Err("当前系统使用原生开发者工具窗口".into())
}

/// 在单次 UI 线程闭包内一次性同步挂齐全部 WebView2 事件钩子并立即发起首跳 Navigate，
/// 消除首屏 iframe / 证书校验 TOCTOU 窗口并将多次 with_webview 调度合并为 1 次。
#[cfg(windows)]
fn attach_windows_hooks_and_navigate(
    app: &AppHandle,
    v: &Webview,
    target_url: Url,
    is_devtools: bool,
) -> Result<(), String> {
    use windows::core::HSTRING;

    let app = app.clone();
    let label = v.label().to_string();
    v.with_webview(move |pw| unsafe {
        let controller = pw.controller();
        let Ok(core) = controller.CoreWebView2() else {
            return;
        };
        if attach_frame_navigation(&app, &core, is_devtools).is_err() {
            return;
        }
        attach_new_window(&app, &core);
        attach_keys(&app, &controller);
        if !is_devtools {
            attach_favicon(&app, &core, label.clone());
            attach_cert(&app, &core, label);
        }
        let _ = core.Navigate(&HSTRING::from(target_url.as_str()));
    })
    .map_err(|e| e.to_string())
}

/// 拦截 WebView2 子框架（iframe）导航：wry 的 on_navigation 仅挂接顶层 NavigationStarting，
/// 这里额外挂接 FrameNavigationStarting，杜绝第三方网页通过 iframe 嵌入 tauri.localhost、devUrl 或本机 CDP 调试端口。
#[cfg(windows)]
unsafe fn attach_frame_navigation(
    app: &AppHandle,
    core: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2,
    is_devtools: bool,
) -> windows::core::Result<()> {
    use webview2_com::NavigationStartingEventHandler;
    use windows::core::PWSTR;

    let app = app.clone();
    let handler = NavigationStartingEventHandler::create(Box::new(move |_, args| {
        let Some(args) = args else { return Ok(()) };
        let mut uri = PWSTR::null();
        let url_str = if args.Uri(&mut uri).is_ok() && !uri.is_null() {
            let s = uri.to_string().unwrap_or_default();
            windows::Win32::System::Com::CoTaskMemFree(Some(uri.0 as _));
            s
        } else {
            String::new()
        };
        let allow = {
            let (port, dev_port) = {
                let t = lock(&app);
                (t.port, t.dev_port)
            };
            if is_devtools {
                devtools_frame_allowed(&url_str, port)
            } else {
                frame_url_allowed(&url_str, port, dev_port)
            }
        };
        if !allow {
            let _ = args.SetCancel(true);
        }
        Ok(())
    }));
    let mut token = Default::default();
    core.add_FrameNavigationStarting(&handler, &mut token)
}

/// Windows 路径拦截新窗口请求：强制检查 IsUserInitiated()，拒绝无用户手势的脚本自动弹窗（防 window.open 刷屏 DoS），
/// 对已确认的用户主动点击放宽突发限流，并在超限或满标签时向主窗口发出 browser-notice 提示。
#[cfg(windows)]
unsafe fn attach_new_window(
    app: &AppHandle,
    core: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2,
) {
    use webview2_com::NewWindowRequestedEventHandler;
    use windows::core::{BOOL, PWSTR};

    let app = app.clone();
    let handler = NewWindowRequestedEventHandler::create(Box::new(move |_, args| {
        let Some(args) = args else { return Ok(()) };
        let _ = args.SetHandled(true);
        let mut user_initiated = BOOL(0);
        if args.IsUserInitiated(&mut user_initiated).is_err() || !user_initiated.as_bool() {
            return Ok(());
        }
        let mut uri = PWSTR::null();
        let url_str = if args.Uri(&mut uri).is_ok() && !uri.is_null() {
            let s = uri.to_string().unwrap_or_default();
            windows::Win32::System::Com::CoTaskMemFree(Some(uri.0 as _));
            s
        } else {
            String::new()
        };
        if let Ok(u) = Url::parse(&url_str) {
            open_popup_tab(&app, u, true);
        }
        Ok(())
    }));
    let mut token = Default::default();
    let _ = core.add_NewWindowRequested(&handler, &mut token);
}

/// 焦点在网页里时的快捷键：F12 / Ctrl+Shift+I 开关开发者工具，Ctrl+T / Ctrl+W / Ctrl+L 和在工具栏里一样。
/// 拦下来交给界面（browser-key 事件），WebView2 自己不再处理
#[cfg(windows)]
unsafe fn attach_keys(
    app: &AppHandle,
    controller: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2Controller,
) {
    use webview2_com::AcceleratorKeyPressedEventHandler;
    use webview2_com::Microsoft::Web::WebView2::Win32::{
        COREWEBVIEW2_KEY_EVENT_KIND, COREWEBVIEW2_KEY_EVENT_KIND_KEY_DOWN,
        COREWEBVIEW2_KEY_EVENT_KIND_SYSTEM_KEY_DOWN, COREWEBVIEW2_PHYSICAL_KEY_STATUS,
    };
    use windows::Win32::UI::Input::KeyboardAndMouse::{
        GetKeyState, VK_CONTROL, VK_F12, VK_MENU, VK_SHIFT,
    };

    let app = app.clone();
    let handler = AcceleratorKeyPressedEventHandler::create(Box::new(move |_, args| {
        let Some(args) = args else { return Ok(()) };
        let mut kind = COREWEBVIEW2_KEY_EVENT_KIND::default();
        args.KeyEventKind(&mut kind)?;
        if kind != COREWEBVIEW2_KEY_EVENT_KIND_KEY_DOWN
            && kind != COREWEBVIEW2_KEY_EVENT_KIND_SYSTEM_KEY_DOWN
        {
            return Ok(());
        }
        let mut vk = 0u32;
        args.VirtualKey(&mut vk)?;
        let ctrl = GetKeyState(VK_CONTROL.0 as i32) < 0;
        let shift = GetKeyState(VK_SHIFT.0 as i32) < 0;
        // 排除 Alt / AltGr（国际键盘 AltGr 会同时触发 Ctrl+Alt），避免误截输入字符
        let alt = GetKeyState(VK_MENU.0 as i32) < 0;
        let key = match vk {
            k if k == VK_F12.0 as u32 => Some("devtools"),
            0x49 | 0x4A | 0x43 if ctrl && shift && !alt => Some("devtools"), // I J C
            0x54 if ctrl && !shift && !alt => Some("new-tab"),               // T
            0x57 if ctrl && !shift && !alt => Some("close-tab"),             // W
            0x4C if ctrl && !shift && !alt => Some("address"),               // L
            _ => None,
        };
        if let Some(key) = key {
            args.SetHandled(true)?;
            let mut status = COREWEBVIEW2_PHYSICAL_KEY_STATUS::default();
            let _ = args.PhysicalKeyStatus(&mut status);
            if !status.WasKeyDown.as_bool() {
                // 要在地址栏里输入：把键盘焦点还给界面
                // （换个线程再切：在 WebView2 的事件回调里直接切焦点会重入）
                if matches!(key, "new-tab" | "address") {
                    if let Some(m) = app.get_webview(MAIN) {
                        tauri::async_runtime::spawn(async move {
                            let _ = m.set_focus();
                        });
                    }
                }
                let _ = app.emit_to(MAIN, "browser-key", key);
            }
        }
        Ok(())
    }));
    let mut token = Default::default();
    let _ = controller.add_AcceleratorKeyPressed(&handler, &mut token);
}

/// 图标太大就不要了（每次标签变化都会把图标发给界面）
#[cfg(windows)]
const MAX_ICON: usize = 48 * 1024;

/// 网页图标：WebView2 的 FaviconChanged 通知时取 PNG，转成 data: 地址放到标签上
/// （界面的内容安全策略只允许 data: 图片，不能直接用网页里的图标地址）
#[cfg(windows)]
unsafe fn attach_favicon(
    app: &AppHandle,
    core: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2,
    label: String,
) {
    use base64::Engine;
    use webview2_com::Microsoft::Web::WebView2::Win32::{
        ICoreWebView2_15, COREWEBVIEW2_FAVICON_IMAGE_FORMAT_PNG,
    };
    use webview2_com::{FaviconChangedEventHandler, GetFaviconCompletedHandler};
    use windows::core::{Interface, PWSTR};

    let Ok(core) = core.cast::<ICoreWebView2_15>() else {
        return; // WebView2 太旧，没有图标接口
    };
    let app = app.clone();
    let handler = FaviconChangedEventHandler::create(Box::new(move |sender, _| {
        let Some(core) = sender.and_then(|s| s.cast::<ICoreWebView2_15>().ok()) else {
            return Ok(());
        };
        let mut uri = PWSTR::null();
        let has = core.FaviconUri(&mut uri).is_ok() && !uri.is_null() && {
            let s = uri.to_string().unwrap_or_default();
            windows::Win32::System::Com::CoTaskMemFree(Some(uri.0 as _));
            !s.is_empty()
        };
        if !has {
            update(&app, &label, |t| t.icon.clear());
            return Ok(());
        }
        let (app, label) = (app.clone(), label.clone());
        let done = GetFaviconCompletedHandler::create(Box::new(move |hr, stream| {
            let png = hr
                .ok()
                .and(stream)
                .and_then(|s| read_stream(&s))
                .filter(|b| !b.is_empty() && b.len() <= MAX_ICON);
            let icon = png
                .map(|b| {
                    "data:image/png;base64,".to_string()
                        + &base64::engine::general_purpose::STANDARD.encode(b)
                })
                .unwrap_or_default();
            update(&app, &label, |t| t.icon = icon);
            Ok(())
        }));
        let _ = core.GetFavicon(COREWEBVIEW2_FAVICON_IMAGE_FORMAT_PNG, &done);
        Ok(())
    }));
    let mut token = Default::default();
    let _ = core.add_FaviconChanged(&handler, &mut token);
}

/// 证书不受信任（自签名、过期、和域名对不上）：用户同意过的网站放行；没同意过的先不打开，问界面（browser-cert 事件），
/// 用户同意后由 browser_allow_cert 放行并重新打开。WebView2 自己的错误页不能「继续访问」。
#[cfg(windows)]
unsafe fn attach_cert(
    app: &AppHandle,
    core: &webview2_com::Microsoft::Web::WebView2::Win32::ICoreWebView2,
    label: String,
) {
    use webview2_com::Microsoft::Web::WebView2::Win32::{
        ICoreWebView2_14, COREWEBVIEW2_SERVER_CERTIFICATE_ERROR_ACTION_ALWAYS_ALLOW,
        COREWEBVIEW2_SERVER_CERTIFICATE_ERROR_ACTION_CANCEL,
    };
    use webview2_com::ServerCertificateErrorDetectedEventHandler;
    use windows::core::{Interface, PWSTR};

    let Ok(core) = core.cast::<ICoreWebView2_14>() else {
        return;
    };
    let app = app.clone();
    let handler =
        ServerCertificateErrorDetectedEventHandler::create(Box::new(move |sender, args| {
            let Some(args) = args else { return Ok(()) };
            let mut uri = PWSTR::null();
            let url = if args.RequestUri(&mut uri).is_ok() && !uri.is_null() {
                let s = uri.to_string().unwrap_or_default();
                windows::Win32::System::Com::CoTaskMemFree(Some(uri.0 as _));
                s
            } else {
                String::new()
            };
            let Ok(u) = Url::parse(&url) else {
                let _ = args.SetAction(COREWEBVIEW2_SERVER_CERTIFICATE_ERROR_ACTION_CANCEL);
                return Ok(());
            };
            let sender_source = sender.and_then(|core| {
                let mut src = PWSTR::null();
                if core.Source(&mut src).is_ok() && !src.is_null() {
                    let s = src.to_string().unwrap_or_default();
                    windows::Win32::System::Com::CoTaskMemFree(Some(src.0 as _));
                    Some(s)
                } else {
                    None
                }
            });
            let origin = u.origin().ascii_serialization();
            let id = tab_id(&label);
            let (ok, ask, tracked_url) = {
                let mut t = lock(&app);
                if !allowed_network_url(&u, t.port, t.dev_port) {
                    (false, false, None)
                } else {
                    let ok = t.cert_ok.contains(&origin);
                    let tracked = id
                        .and_then(|tid| t.list.iter().find(|x| x.id == tid))
                        .map(|x| x.url.clone());
                    (ok, !ok && t.cert_asked.insert(origin.clone()), tracked)
                }
            };
            if ok {
                let _ = args.SetAction(COREWEBVIEW2_SERVER_CERTIFICATE_ERROR_ACTION_ALWAYS_ALLOW);
            } else {
                let _ = args.SetAction(COREWEBVIEW2_SERVER_CERTIFICATE_ERROR_ACTION_CANCEL);
                if ask {
                    if let Some(id) = id {
                        let top_level = is_top_level_cert_request(
                            &u,
                            tracked_url.as_deref(),
                            sender_source.as_deref(),
                        );
                        let _ = app.emit_to(
                            MAIN,
                            "browser-cert",
                            CertAsk {
                                id,
                                url,
                                origin,
                                top_level,
                            },
                        );
                    }
                }
            }
            Ok(())
        }));
    let mut token = Default::default();
    let _ = core.add_ServerCertificateErrorDetected(&handler, &mut token);
}

#[cfg(windows)]
#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct CertAsk {
    id: u32,
    url: String,
    origin: String,
    top_level: bool,
}

/// 用户同意了这个网站的证书不受信任也打开：放行（这次运行期间）；顶层文档重新导航，子资源/WebSocket 仅重载当前页不劫持顶层地址
#[tauri::command]
pub async fn browser_allow_cert(
    app: AppHandle,
    webview: Webview,
    id: u32,
    origin: String,
    url: String,
    allow: bool,
    top_level: Option<bool>,
) -> Result<(), String> {
    main_only(&webview)?;
    if !allow {
        lock(&app).cert_asked.remove(&origin); // 以后再打开时再问
        return Ok(());
    }
    let (port, dev_port) = {
        let t = lock(&app);
        (t.port, t.dev_port)
    };
    let u = parse_cert_url(&url, port, dev_port)?;
    if u.origin().ascii_serialization() != origin {
        return Err("网址和网站对不上".into());
    }
    lock(&app).cert_ok.insert(origin);
    if let Some(v) = app.get_webview(&tab_label(id)) {
        if top_level == Some(false) || matches!(u.scheme(), "ws" | "wss") {
            v.reload().map_err(|e| e.to_string())?;
        } else {
            v.navigate(u).map_err(|e| e.to_string())?;
        }
    }
    Ok(())
}

/// 把 COM 流读完（最多读 MAX_ICON 多一点，超过的不要）
#[cfg(windows)]
unsafe fn read_stream(s: &windows::Win32::System::Com::IStream) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    let mut buf = [0u8; 8192];
    loop {
        let mut n = 0u32;
        let hr = s.Read(buf.as_mut_ptr() as _, buf.len() as u32, Some(&mut n));
        if hr.is_err() {
            return None;
        }
        if n == 0 {
            return Some(out);
        }
        out.extend_from_slice(&buf[..n as usize]);
        if out.len() > MAX_ICON {
            return None;
        }
    }
}

// ---------- 数据 ----------

pub(crate) fn dir_size(p: &Path) -> u64 {
    let Ok(rd) = std::fs::read_dir(p) else {
        return 0;
    };
    rd.flatten()
        .map(|e| match e.file_type() {
            Ok(t) if t.is_dir() => dir_size(&e.path()),
            Ok(t) if t.is_file() => e.metadata().map(|m| m.len()).unwrap_or(0),
            _ => 0,
        })
        .sum()
}

// ---------- 命令 ----------
// 都是 async：同步命令跑在界面线程上，add_child 要等界面线程，会卡死

#[tauri::command]
pub async fn browser_tabs(app: AppHandle, webview: Webview) -> Result<Snapshot, String> {
    main_only(&webview)?;
    Ok(snapshot(&app))
}

#[tauri::command]
pub async fn browser_new_tab(
    app: AppHandle,
    webview: Webview,
    url: Option<String>,
    login: Option<LoginIn>,
) -> Result<(), String> {
    main_only(&webview)?;
    let (port, dev_port) = {
        let t = lock(&app);
        (t.port, t.dev_port)
    };
    let url = url.as_deref().map(|u| parse(u, port, dev_port)).transpose()?;
    new_tab(&app, url, login)
}

#[tauri::command]
pub async fn browser_select_tab(app: AppHandle, webview: Webview, id: u32) -> Result<(), String> {
    main_only(&webview)?;
    activate(&app, id);
    Ok(())
}

/// 关掉一个标签：关的是当前标签时切到旁边那个
#[tauri::command]
pub async fn browser_close_tab(app: AppHandle, webview: Webview, id: u32) -> Result<(), String> {
    main_only(&webview)?;
    let next = {
        let mut t = lock(&app);
        let Some(next) = t.remove_tab(id) else {
            return Ok(());
        };
        for label in [devtools_label(id), tab_label(id)] {
            t.parked.remove(&label);
            if let Some(v) = app.get_webview(&label) {
                let _ = v.close();
            }
        }
        next
    };
    if next == 0 {
        {
            let mut t = lock(&app);
            if t.list.is_empty() {
                t.active = 0;
                if !t.has_in_flight_creators() {
                    t.port_recheck_needed = true;
                }
            }
        }
        changed(&app);
    } else {
        let live = has_live_browser_views(&app);
        lock(&app).mark_port_recheck_if_idle(live);
        activate(&app, next);
    }
    Ok(())
}

/// 当前标签打开网址（新标签页这时才建网页视图）
#[tauri::command]
pub async fn browser_navigate(
    app: AppHandle,
    webview: Webview,
    url: String,
    login: Option<LoginIn>,
) -> Result<(), String> {
    main_only(&webview)?;
    let (port, dev_port) = {
        let t = lock(&app);
        (t.port, t.dev_port)
    };
    let u = parse(&url, port, dev_port)?;
    enum NavPlan {
        Existing(u32, Box<Webview>),
        Coalesced,
        Create {
            id: u32,
            prev_url: String,
            epoch: u64,
            token: u64,
        },
    }
    let plan = {
        let mut t = lock(&app);
        let id = t.active;
        if !t.list.iter().any(|x| x.id == id) {
            return Err("没有标签页".into());
        }
        if let Some(v) = app.get_webview(&tab_label(id)) {
            set_login(&mut t, id, &u, login);
            NavPlan::Existing(id, Box::new(v))
        } else {
            let prev_url = {
                let tab = t.list.iter_mut().find(|x| x.id == id).ok_or("没有标签页")?;
                let prev = tab.url.clone();
                tab.url = u.to_string();
                tab.loading = true;
                prev
            };
            set_login(&mut t, id, &u, login);
            if t.is_tab_creating(id) {
                // 已有并发 create_view 在途：登记最新目标地址，绝不重入 add_child 触发重名回滚破坏 logins
                t.pending_nav.insert(id, u.clone());
                NavPlan::Coalesced
            } else if let Some((epoch, token)) = t.begin_tab_create(id, false) {
                NavPlan::Create {
                    id,
                    prev_url,
                    epoch,
                    token,
                }
            } else {
                NavPlan::Coalesced
            }
        }
    };
    match plan {
        NavPlan::Existing(id, v) => {
            if let Err(e) = v.navigate(u) {
                lock(&app).logins.remove(&id);
                return Err(e.to_string());
            }
            let _ = v.set_focus();
            Ok(())
        }
        NavPlan::Coalesced => {
            changed(&app);
            Ok(())
        }
        NavPlan::Create {
            id,
            prev_url,
            epoch,
            token,
        } => {
            let res = create_view(&app, id, u);
            let outcome = lock(&app).finish_tab_create(id, epoch, token, res.is_ok());
            match (res, outcome) {
                (Ok(v), TabCreateOutcome::DiscardOrphan) => {
                    let _ = v.close();
                    let live = has_live_browser_views(&app);
                    lock(&app).mark_port_recheck_if_idle(live);
                    return Ok(());
                }
                (
                    Ok(v),
                    TabCreateOutcome::Committed {
                        pending_nav: Some(next_u),
                    },
                ) => {
                    let _ = v.navigate(next_u);
                }
                (Err(e), TabCreateOutcome::FailedCurrent) => {
                    let live = has_live_browser_views(&app);
                    {
                        let mut t = lock(&app);
                        t.logins.remove(&id);
                        if let Some(tab) = t.list.iter_mut().find(|x| x.id == id) {
                            tab.url = prev_url;
                            tab.loading = false;
                        }
                        t.mark_port_recheck_if_idle(live);
                    }
                    changed(&app);
                    return Err(e);
                }
                (Err(_), TabCreateOutcome::Stale) => {
                    let live = has_live_browser_views(&app);
                    lock(&app).mark_port_recheck_if_idle(live);
                    return Ok(());
                }
                _ => {}
            }
            activate(&app, id);
            if let Some(v) = active_view(&app) {
                let _ = v.set_focus();
            }
            Ok(())
        }
    }
}

/// 后退、前进、刷新、停止、开发者工具、把焦点给网页
#[tauri::command]
pub async fn browser_action(
    app: AppHandle,
    webview: Webview,
    action: String,
) -> Result<(), String> {
    main_only(&webview)?;
    if action == "devtools" {
        return toggle_devtools(&app);
    }
    let Some(v) = active_view(&app) else {
        return Ok(());
    };
    match action.as_str() {
        "back" => v.eval("history.back()").map_err(|e| e.to_string())?,
        "forward" => v.eval("history.forward()").map_err(|e| e.to_string())?,
        "reload" => v.reload().map_err(|e| e.to_string())?,
        "stop" => v.eval("window.stop()").map_err(|e| e.to_string())?,
        "focus" => v.set_focus().map_err(|e| e.to_string())?,
        _ => return Err(format!("不认识的操作：{action}")),
    }
    Ok(())
}

/// 网页和开发者工具放在哪里（主窗口里的位置）；page 为空 = 都藏起来（抽屉关着、上面有对话框、新标签页）
#[tauri::command]
pub async fn browser_layout(
    app: AppHandle,
    webview: Webview,
    page: Option<Bounds>,
    devtools: Option<Bounds>,
) -> Result<(), String> {
    main_only(&webview)?;
    {
        let mut t = lock(&app);
        let devtools = devtools.filter(|_| page.is_some());
        t.page = page;
        t.devtools = devtools;
    }
    layout(&app);
    Ok(())
}

/// 抽屉收起很久了：关掉所有网页和开发者工具（浏览器的进程随之退出，不再占内存），标签和地址留着，
/// 再切到这个标签时重新打开（activate）
#[tauri::command]
pub async fn browser_release(app: AppHandle, webview: Webview) -> Result<(), String> {
    main_only(&webview)?;
    let released = {
        let mut t = lock(&app);
        let views: Vec<Webview> = app
            .get_window(MAIN)
            .map(|w| w.webviews())
            .unwrap_or_default()
            .into_iter()
            .filter(|v| tab_id(v.label()).is_some())
            .collect();
        if views.is_empty() && t.creating_tabs.is_empty() && t.creating_devtools.is_empty() {
            false
        } else {
            // 在 Tabs 锁内一次性递增 release_epoch 并注销/关闭全部子视图，
            // 使 activate / toggle_devtools / browser_navigate 锁内读取 get_webview 时严格串行一致
            t.mark_released();
            for v in views {
                let _ = v.close();
            }
            true
        }
    };
    if released {
        changed(&app);
    }
    Ok(())
}

/// 单页网站换页面时不触发加载事件：界面每秒问一次当前网页的地址
#[tauri::command]
pub async fn browser_sync(app: AppHandle, webview: Webview) -> Result<(), String> {
    main_only(&webview)?;
    let Some(v) = active_view(&app) else {
        return Ok(());
    };
    let Ok(url) = v.url() else { return Ok(()) };
    let url_str = url.to_string();
    let skip = {
        let t = lock(&app);
        t.list.iter().any(|x| {
            x.id == t.active
                && (x.url == url_str
                    || (is_about_blank(&url) && x.loading && !x.url.is_empty()))
        })
    };
    if !skip {
        update(&app, v.label(), |t| t.url = url_str);
    }
    Ok(())
}

/// 浏览器的数据（缓存、Cookie、登录状态、网站存的数据）占用多少字节；None = 不在 Ferry 的数据目录里（不能单独清理）
#[tauri::command]
pub async fn browser_data_usage(app: AppHandle, webview: Webview) -> Result<Option<u64>, String> {
    main_only(&webview)?;
    let Some(d) = app.state::<BrowserDir>().0.clone() else {
        return Ok(None);
    };
    tauri::async_runtime::spawn_blocking(move || Some(dir_size(&d)))
        .await
        .map_err(|e| e.to_string())
}

/// 清除浏览器的数据。开着网页时由 WebView2 清（文件被占用，不能直接删），没开时删掉整个目录
#[tauri::command]
pub async fn browser_clear_data(app: AppHandle, webview: Webview) -> Result<(), String> {
    main_only(&webview)?;
    let Some(d) = app.state::<BrowserDir>().0.clone() else {
        return Err("这个系统上浏览器的数据和 Ferry 界面的在一起，不能单独清理".into());
    };
    let open = app
        .get_window(MAIN)
        .map(|w| w.webviews())
        .unwrap_or_default()
        .into_iter()
        .find(|v| v.label().starts_with(TAB_PREFIX));
    if let Some(v) = open {
        return v
            .clear_all_browsing_data()
            .map_err(|e| format!("清除失败：{e}"));
    }
    tauri::async_runtime::spawn_blocking(move || {
        // 刚关掉最后一个网页时浏览器进程可能还没退出，等一会儿再试
        for i in 0..10 {
            match std::fs::remove_dir_all(&d) {
                Ok(()) => return Ok(()),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
                Err(e) if i == 9 => return Err(format!("清除失败：{e}")),
                Err(_) => std::thread::sleep(std::time::Duration::from_millis(500)),
            }
        }
        Ok(())
    })
    .await
    .map_err(|e| e.to_string())?
}

#[cfg(test)]
mod tests {
    use super::*;

    fn make_tab(id: u32, url: &str, devtools: bool) -> Tab {
        Tab {
            id,
            url: url.to_string(),
            title: String::new(),
            loading: false,
            devtools,
            icon: String::new(),
        }
    }

    #[test]
    fn allowed_blocks_trailing_dot_and_all_loopback_aliases_on_debug_port() {
        let p = Some(9222);
        let dev = Some(1420);
        // P1-39 & B186: Tauri internal origins (with trailing dot, uppercase, subdomains), devUrl, blob:, and CDP port
        for blocked in [
            "http://tauri.localhost/",
            "https://tauri.localhost./",
            "http://TAURI.LOCALHOST./index.html",
            "http://sub.tauri.localhost/",
            "http://ipc.localhost./",
            "http://asset.localhost./",
            "blob:http://tauri.localhost/550e8400-e29b-41d4-a716-446655440000",
            "blob:http://127.0.0.1:9222/550e8400-e29b-41d4-a716-446655440000",
            // Loopback / unspecified aliases targeting CDP debugging port or devUrl port
            "http://127.0.0.1:9222/json",
            "http://127.0.0.2:9222/json",
            "http://0.0.0.0:9222/json",
            "http://[::1]:9222/json",
            "http://[::]:9222/json",
            "http://[::ffff:127.0.0.1]:9222/json",
            "http://localhost.:9222/json",
            "http://nacos-8848.localhost.:9222/json",
            "http://localhost:1420/",
            "http://127.0.0.1:1420/index.html",
            "http://[::1]:1420/",
            "file:///C:/Windows/win.ini",
        ] {
            let u = Url::parse(blocked).unwrap();
            assert!(!allowed(&u, p, dev), "must block {blocked}");
            assert!(!frame_url_allowed(blocked, p, dev), "iframe must block {blocked}");
        }

        // Normal local forwarded web UI on non-CDP/non-dev port & external URLs remain allowed
        for ok in [
            "http://nacos-8848.localhost:8848/nacos",
            "http://127.0.0.1:8080/",
            "https://example.com:9222/",
            "about:blank",
            "about:srcdoc",
            "blob:https://example.com/1234",
            "data:text/html,<h1>ok</h1>",
        ] {
            let u = Url::parse(ok).unwrap();
            assert!(allowed(&u, p, dev), "must allow {ok}");
            assert!(frame_url_allowed(ok, p, dev), "iframe must allow {ok}");
        }

        // 生产模式下 dev_port = None，端口 1420 作为普通用户转发服务允许访问
        let prod_1420 = Url::parse("http://127.0.0.1:1420/app").unwrap();
        assert!(allowed(&prod_1420, p, None));

        // DevTools iframe 白名单仅允许本机调试端口的 /devtools/，拒绝 tauri.localhost 与外部页面
        assert!(devtools_frame_allowed(
            "http://127.0.0.1:9222/devtools/devtools_app.html",
            p
        ));
        assert!(!devtools_frame_allowed("http://tauri.localhost/", p));
        assert!(!devtools_frame_allowed("https://evil.example.com/", p));
    }

    #[test]
    fn cert_request_classification_and_wss_allow() {
        let p = Some(9222);
        let wss = Url::parse("wss://10.0.0.5:8443/ws").unwrap();
        assert!(parse_cert_url(wss.as_str(), p, None).is_ok());
        assert!(!is_top_level_cert_request(
            &wss,
            Some("https://10.0.0.5:8443/"),
            Some("https://10.0.0.5:8443/")
        ));

        let doc = Url::parse("https://10.0.0.5:8443/login").unwrap();
        assert!(is_top_level_cert_request(
            &doc,
            Some("https://10.0.0.5:8443/login"),
            Some("about:blank")
        ));

        let sub = Url::parse("https://api.internal:9443/v1/info").unwrap();
        assert!(!is_top_level_cert_request(
            &sub,
            Some("https://10.0.0.5:8443/login"),
            Some("https://10.0.0.5:8443/login")
        ));
    }

    #[test]
    fn tab_create_concurrency_guards_against_orphans_and_duplicate_navigation() {
        let mut t = Tabs::default();
        t.list.push(make_tab(1, "https://a.example/", false));
        t.active = 1;

        // 1. 并发去重：同一标签已在创建中时，第二次 begin_tab_create 返回 None，并可记录 pending_nav
        let (ep1, tok1) = t.begin_tab_create(1, false).expect("first create allowed");
        assert!(t.is_tab_creating(1));
        assert!(t.begin_tab_create(1, false).is_none());
        let latest = Url::parse("https://b.example/").unwrap();
        t.pending_nav.insert(1, latest.clone());
        assert_eq!(
            t.finish_tab_create(1, ep1, tok1, true),
            TabCreateOutcome::Committed {
                pending_nav: Some(latest)
            }
        );
        assert!(!t.is_tab_creating(1));

        // 2. 创建途中关闭标签：create_view 完成后必须返回 DiscardOrphan 以便立刻 close()
        let (ep2, tok2) = t.begin_tab_create(1, false).unwrap();
        t.list.retain(|x| x.id != 1);
        t.creating_tabs.remove(&1);
        assert_eq!(
            t.finish_tab_create(1, ep2, tok2, true),
            TabCreateOutcome::DiscardOrphan
        );

        // 3. 创建途中触发 browser_release：旧代次完成返回 DiscardOrphan，旧代次失败返回 Stale（绝不破坏新代次）
        t.list.push(make_tab(2, "https://c.example/", false));
        let (ep3, tok3) = t.begin_tab_create(2, false).unwrap();
        t.mark_released();
        let (ep4, tok4) = t.begin_tab_create(2, false).unwrap();
        assert_ne!(ep3, ep4);
        assert_eq!(
            t.finish_tab_create(2, ep3, tok3, true),
            TabCreateOutcome::DiscardOrphan
        );
        assert_eq!(
            t.finish_tab_create(2, ep3, tok3, false),
            TabCreateOutcome::Stale
        );
        // 新代次登记仍在且能正常提交
        assert!(t.is_tab_creating(2));
        assert_eq!(
            t.finish_tab_create(2, ep4, tok4, true),
            TabCreateOutcome::Committed { pending_nav: None }
        );
    }

    #[test]
    fn devtools_create_epoch_prevents_stale_timeout_from_clobbering_new_generation() {
        let mut t = Tabs::default();
        t.list.push(make_tab(1, "https://a.example/", true));

        // 第一代 F12 开始建 DevTools
        let (ep1, tok1) = t.begin_devtools_create(1, false).unwrap();
        assert!(t.begin_devtools_create(1, false).is_none());

        // 在途发生 browser_release，随后用户重开并再次按 F12
        t.mark_released();
        assert!(!t.list[0].devtools);
        t.list[0].devtools = true;
        let (ep2, tok2) = t.begin_devtools_create(1, false).unwrap();
        assert_ne!(ep1, ep2);

        // 旧一代超时失败返回：必须判定为 Stale，不能删掉新代次锁、也不能把新 tab.devtools 置为 false
        assert_eq!(
            t.finish_devtools_create(1, ep1, tok1, false),
            DevToolsCreateOutcome::Stale
        );
        assert!(t.is_devtools_creating(1));
        assert!(t.list[0].devtools);

        // 旧一代延迟成功返回：必须判定为 DiscardOrphan 立刻关闭孤儿，不影响新代次
        assert_eq!(
            t.finish_devtools_create(1, ep1, tok1, true),
            DevToolsCreateOutcome::DiscardOrphan
        );
        assert!(t.is_devtools_creating(1));

        // 新一代正常完成提交
        assert_eq!(
            t.finish_devtools_create(1, ep2, tok2, true),
            DevToolsCreateOutcome::Committed
        );
        assert!(!t.is_devtools_creating(1));
    }

    #[test]
    fn activate_and_toggle_devtools_stay_consistent_with_release_under_lock() {
        let mut t = Tabs::default();
        t.list.push(make_tab(1, "https://app.example.com/", false));
        t.active = 1;
        let mut live_views: HashSet<String> = HashSet::from([tab_label(1), devtools_label(1)]);

        // 1. 视图存活时 activate 不重复创建
        let plan = t.plan_activate(1, live_views.contains(&tab_label(1))).unwrap();
        assert!(!plan.blank);
        assert!(plan.create_req.is_none());
        assert!(!t.list[0].loading);

        // 2. 模拟 browser_release 在同一 Tabs 锁内释放全部子视图并标记 released
        t.mark_released();
        live_views.clear();

        // 3. 紧接着 activate 在锁内查询视图存在性：必须看到已释放并立即安排重建（绝不残留空白视图）
        let plan = t.plan_activate(1, live_views.contains(&tab_label(1))).unwrap();
        assert!(!plan.blank);
        let (url, ep, tok) = plan
            .create_req
            .expect("released tab must be recreated on activate");
        assert_eq!(url.as_str(), "https://app.example.com/");
        assert!(t.list[0].loading);
        assert_eq!(
            t.finish_tab_create(1, ep, tok, true),
            TabCreateOutcome::Committed { pending_nav: None }
        );
        live_views.insert(tab_label(1));

        // 4. 锁内切开 DevTools：DevTools 视图已被 release 清理，必须看到 has_existing_dt=false 并触发重建
        let dt_plan = t
            .plan_toggle_devtools(1, live_views.contains(&devtools_label(1)))
            .unwrap();
        assert!(dt_plan.open);
        let (dt_ep, dt_tok) = dt_plan
            .create_req
            .expect("released devtools view must be recreated");
        assert_eq!(
            t.finish_devtools_create(1, dt_ep, dt_tok, true),
            DevToolsCreateOutcome::Committed
        );
        live_views.insert(devtools_label(1));

        // 5. DevTools 视图仍存活时关再开不重复创建
        let dt_plan = t
            .plan_toggle_devtools(1, live_views.contains(&devtools_label(1)))
            .unwrap();
        assert!(!dt_plan.open);
        assert!(dt_plan.create_req.is_none());
        let dt_plan = t
            .plan_toggle_devtools(1, live_views.contains(&devtools_label(1)))
            .unwrap();
        assert!(dt_plan.open);
        assert!(dt_plan.create_req.is_none());
    }

    #[test]
    fn bootstrap_about_blank_safety_and_devtools_navigation_rules() {
        let blank = bootstrap_blank_url();
        let target = Url::parse("https://app.example.com/dashboard").unwrap();
        let p = Some(9222);
        let dev = Some(1420);

        // 1. about:blank 必须在标签页与 DevTools 的导航策略中放行（否则 Windows 首跳引导会被拦）
        assert!(is_about_blank(&blank));
        assert!(allowed(&blank, p, dev));
        let base = "http://127.0.0.1:9222/devtools/";
        assert!(devtools_nav_allowed(&blank, base));
        assert!(devtools_nav_allowed(
            &Url::parse("http://127.0.0.1:9222/devtools/devtools_app.html?ws=127.0.0.1:9222/devtools/page/T1").unwrap(),
            base
        ));
        // 拒绝带参数/片段的伪装 about:blank、about:srcdoc、CDP 其他路径、tauri.localhost 与外部地址
        for blocked in [
            "about:blank?x=1",
            "about:blank#hash",
            "about:srcdoc",
            "http://127.0.0.1:9222/json/list",
            "http://tauri.localhost/",
            "https://evil.example.com/",
        ] {
            let u = Url::parse(blocked).unwrap();
            assert!(
                !devtools_nav_allowed(&u, base),
                "devtools top-level nav must block {blocked}"
            );
        }

        // 2. BootstrapGuard 吸收首跳 about:blank 导航/加载/标题事件，防止覆写目标 URL 或提前结束 loading；
        //    即使 target 已先开始导航，先前被取消的 about:blank load 事件仍会被安全忽略；
        //    首次真实页面加载完成后，后续 about:blank 不再被吞掉。
        let guard = BootstrapGuard::new();
        assert!(guard.should_ignore_nav(&blank));
        assert!(guard.should_ignore_title(Some(&blank)));
        assert!(!guard.should_ignore_nav(&target));
        // 真实目标导航已启动，但首屏 about:blank 取消/完成的 load 回调滞后到达时仍忽略
        assert!(guard.should_ignore_load(&blank));
        assert!(guard.should_ignore_title(Some(&blank)));
        // 真实目标开始/完成加载后解除 load 守卫
        assert!(!guard.should_ignore_load(&target));
        assert!(!guard.should_ignore_title(Some(&blank)));
        assert!(!guard.should_ignore_nav(&blank));
        assert!(!guard.should_ignore_load(&blank));
    }

    #[test]
    fn popup_guard_enforces_user_vs_script_rate_limits_max_tabs_and_notice_text() {
        let t0 = Instant::now();

        // 1. 非用户手势/回退平台（user_initiated = false）：5 秒内允许 3 次，第 4 次拦截
        let mut t_script = Tabs::default();
        for i in 0..POPUP_MAX_PER_WINDOW {
            assert_eq!(
                t_script.allow_popup(t0 + Duration::from_millis(100 * i as u64), false),
                PopupDecision::Allow,
                "non-user popup #{i} within quota should pass"
            );
        }
        assert_eq!(
            t_script.allow_popup(t0 + Duration::from_secs(1), false),
            PopupDecision::RateLimited,
            "4th non-user popup within 5s must be rate-limited"
        );
        // 提示节流：首次拒绝立即通知，冷却期内同原因不刷屏，冷却过后再次通知
        assert!(t_script.should_emit_popup_notice(PopupDecision::RateLimited, t0 + Duration::from_secs(1)));
        assert!(!t_script.should_emit_popup_notice(
            PopupDecision::RateLimited,
            t0 + Duration::from_millis(1500)
        ));
        assert!(t_script.should_emit_popup_notice(
            PopupDecision::RateLimited,
            t0 + Duration::from_secs(1) + POPUP_NOTICE_COOLDOWN
        ));
        // 窗口过期后恢复配额
        assert_eq!(
            t_script.allow_popup(t0 + POPUP_WINDOW + Duration::from_millis(10), false),
            PopupDecision::Allow
        );

        // 2. Windows 已确认用户主动点击（user_initiated = true）：5 秒内允许 10 次，第 11 次拦截
        let mut t_user = Tabs::default();
        for i in 0..POPUP_MAX_PER_WINDOW_USER {
            assert_eq!(
                t_user.allow_popup(t0 + Duration::from_millis(100 * i as u64), true),
                PopupDecision::Allow,
                "user-initiated popup #{i} within burst quota should pass"
            );
        }
        assert_eq!(
            t_user.allow_popup(t0 + Duration::from_secs(2), true),
            PopupDecision::RateLimited,
            "11th user-initiated popup within 5s must be rate-limited"
        );

        // 3. 达到 MAX_TABS 上限后无论是否用户主动点击均拒绝并返回 MaxTabs
        for id in 1..=(MAX_TABS as u32) {
            t_user.list.push(make_tab(id, "https://example.com/", false));
        }
        assert_eq!(
            t_user.allow_popup(t0 + POPUP_WINDOW * 3, true),
            PopupDecision::MaxTabs
        );
        assert_eq!(
            t_user.allow_popup(t0 + POPUP_WINDOW * 3, false),
            PopupDecision::MaxTabs
        );

        // 4. 校验 browser-notice 提示文案准确可读
        assert!(popup_reject_notice(PopupDecision::Allow).is_none());
        let max_msg = popup_reject_notice(PopupDecision::MaxTabs).unwrap();
        assert!(max_msg.contains(&MAX_TABS.to_string()));
        let rate_msg = popup_reject_notice(PopupDecision::RateLimited).unwrap();
        assert!(rate_msg.contains("频繁"));
    }

    fn spawn_mock_http_server(
        routes: Vec<(&'static str, String)>,
    ) -> (u16, std::thread::JoinHandle<()>) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let handle = std::thread::spawn(move || {
            for (expected_path, response) in routes {
                let Ok((mut stream, _)) = listener.accept() else {
                    break;
                };
                let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                let mut req_buf = [0u8; 1024];
                let n = stream.read(&mut req_buf).unwrap_or(0);
                let req = String::from_utf8_lossy(&req_buf[..n]);
                assert!(
                    req.starts_with(&format!("GET {expected_path} ")),
                    "unexpected request: {req}"
                );
                let _ = stream.write_all(response.as_bytes());
                let _ = stream.flush();
            }
        });
        (port, handle)
    }

    #[test]
    fn cdp_port_verification_rejects_unrelated_service_and_picks_fresh_port_on_collision() {
        // 1. 无关本地 HTTP 服务占据旧端口：verify_cdp_target 拒绝连接，resolve_cdp_port_with 重选新鲜端口
        let unrelated_resp =
            "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nConnection: close\r\n\r\n<html>not cdp</html>"
                .to_string();
        let (occupied_port, h1) = spawn_mock_http_server(vec![
            ("/json/list", unrelated_resp.clone()),
            ("/json/version", unrelated_resp),
        ]);
        let err1 = verify_cdp_target(occupied_port, "TARGET-1").unwrap_err();
        assert!(
            err1.contains("请关闭内置浏览器中的所有标签页后重新打开，或重启 Ferry 后再试"),
            "unexpected verify_cdp_target unreachable hint: {err1}"
        );
        assert!(
            !err1.contains("请关闭抽屉重开"),
            "verify_cdp_target must not give misleading drawer-reopen hint: {err1}"
        );
        let chosen = resolve_cdp_port_with(
            Some(occupied_port),
            false,
            is_live_cdp_server,
            || Some(49999),
        );
        assert_eq!(chosen, Some(49999));
        h1.join().unwrap();

        // 2. 真正的 WebView2 CDP 服务：支持 chunked 编码，校验 targetId 精确匹配，退出前保留端口防 ERROR_INVALID_STATE
        let list_json = r#"[{"id":"TARGET-1","type":"page","webSocketDebuggerUrl":"ws://127.0.0.1/devtools/page/TARGET-1"}]"#;
        let list_chunked = format!(
            "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n{:x}\r\n{}\r\n0\r\n\r\n",
            list_json.len(),
            list_json
        );
        let version_json = r#"{"Browser":"Edg/130.0","webSocketDebuggerUrl":"ws://127.0.0.1/devtools/browser/abc"}"#;
        let version_resp = format!(
            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n{version_json}"
        );
        let (cdp_port, h2) = spawn_mock_http_server(vec![
            ("/json/list", list_chunked.clone()),
            ("/json/list", list_chunked),
            ("/json/version", version_resp),
        ]);
        assert!(verify_cdp_target(cdp_port, "TARGET-1").is_ok());
        let err2 = verify_cdp_target(cdp_port, "WRONG-TARGET").unwrap_err();
        assert!(
            err2.contains("请关闭内置浏览器中的所有标签页后重新打开，或重启 Ferry 后再试"),
            "unexpected verify_cdp_target mismatch hint: {err2}"
        );
        assert!(
            !err2.contains("请关闭抽屉重开"),
            "verify_cdp_target must not give misleading drawer-reopen hint: {err2}"
        );
        let kept = resolve_cdp_port_with(Some(cdp_port), false, is_live_cdp_server, || Some(49998));
        assert_eq!(kept, Some(cdp_port));
        h2.join().unwrap();

        // 3. 释放后旧端口已空闲（WebView2 进程已完全退出）：不再永久死守旧端口，重新挑选新鲜端口
        let stale_free_port = pick_free_port().unwrap();
        let fresh = resolve_cdp_port_with(
            Some(stale_free_port),
            false,
            |_| panic!("端口空闲时无需发起 HTTP 探测"),
            || Some(51234),
        );
        assert_eq!(fresh, Some(51234));
    }

    #[test]
    fn staggered_concurrent_port_calls_keep_committed_port_and_recheck_only_when_idle() {
        let tabs = Mutex::new(Tabs::default());
        let p1 = pick_free_port().unwrap();
        let p2 = (0..16)
            .filter_map(|_| pick_free_port())
            .find(|&p| p != p1)
            .unwrap_or(p1.wrapping_add(1));

        // 1. 首次启动错峰并发：线程 A 选中 p1 并提交，在 WebView2 尚未注册存活视图且尚未绑定 p1 期间，
        //    线程 B 进入 port_with 必须直接复用 p1，绝不调用 port_is_free / pick 覆盖为新端口
        let got_a = port_with(&tabs, || false, |_| panic!("首次无需探活"), || Some(p1));
        assert_eq!(got_a, Some(p1));
        assert!(!tabs.lock().unwrap().port_recheck_needed);
        assert!(port_is_free(p1), "模拟 WebView2 尚未绑定 p1 的窗口期");

        let got_b = port_with(
            &tabs,
            || false,
            |_| panic!("port_recheck_needed=false 时绝不应探活"),
            || panic!("port_recheck_needed=false 时绝不应重选端口"),
        );
        assert_eq!(got_b, Some(p1));
        assert_eq!(tabs.lock().unwrap().port, Some(p1));

        // 2. 仍有在途创建者时关闭其他标签，或存在存活视图时，均不应触发 port_recheck_needed
        {
            let mut t = tabs.lock().unwrap();
            t.list.push(make_tab(1, "https://a.example/", false));
            t.list.push(make_tab(2, "https://b.example/", false));
            t.active = 1;
            let _ = t.begin_tab_create(2, false).unwrap();
            assert_eq!(t.remove_tab(1), Some(2));
            t.active = 2;
            t.mark_port_recheck_if_idle(false);
            assert!(!t.port_recheck_needed, "仍有在途创建者时不应重置端口");
            t.mark_port_recheck_if_idle(true);
            assert!(!t.port_recheck_needed, "仍有存活视图时不应重置端口");
        }
        let got_while_creating = port_with(
            &tabs,
            || false,
            |_| panic!("仍在途创建期间不应探活"),
            || panic!("仍在途创建期间不应重选"),
        );
        assert_eq!(got_while_creating, Some(p1));

        // 3. 最后一个在途 create_view 失败且无存活视图：标记 port_recheck_needed = true，随后允许重选新端口 p2
        {
            let mut t = tabs.lock().unwrap();
            let &(ep, tok) = t.creating_tabs.get(&2).unwrap();
            assert_eq!(
                t.finish_tab_create(2, ep, tok, false),
                TabCreateOutcome::FailedCurrent
            );
            t.mark_port_recheck_if_idle(false);
            assert!(t.port_recheck_needed);
        }
        let after_fail = port_with(
            &tabs,
            || false,
            |_| panic!("p1 已空闲时无需 HTTP 探活"),
            || Some(p2),
        );
        assert_eq!(after_fail, Some(p2));
        assert!(!tabs.lock().unwrap().port_recheck_needed);

        // 4. 释放或关闭最后一个无在途创建者的标签后触发重查；
        //    同时测试双线程真实并发在提交瞬间交错（即使先提交线程保留旧端口 p2，后提交线程也绝不覆盖）
        {
            let mut t = tabs.lock().unwrap();
            assert_eq!(t.remove_tab(2), Some(0));
            assert!(t.port_recheck_needed);
        }

        // 用真实监听套接字模拟 p2 正在被旧 WebView2 占用
        let occupied = TcpListener::bind("127.0.0.1:0").unwrap();
        let occupied_port = occupied.local_addr().unwrap().port();
        {
            let mut t = tabs.lock().unwrap();
            t.port = Some(occupied_port);
            t.mark_released();
            assert!(t.port_recheck_needed);
        }

        let (entered_tx, entered_rx) = std::sync::mpsc::channel();
        let (proceed_tx, proceed_rx) = std::sync::mpsc::channel();
        let tabs_ref = &tabs;
        let (ret_a, ret_b) = std::thread::scope(|s| {
            let h_b = s.spawn(move || {
                port_with(
                    tabs_ref,
                    || false,
                    |_| {
                        entered_tx.send(()).unwrap();
                        proceed_rx.recv().unwrap();
                        false // 模拟线程 B 较晚探测时认为旧端口不可复用并挑出新端口
                    },
                    || Some(54321),
                )
            });
            entered_rx.recv().unwrap();
            // 线程 A 在线程 B 持有 current=Some(occupied_port) 期间抢先判定旧端口仍是 CDP 并提交保留
            let a = port_with(&tabs, || false, |_| true, || Some(55555));
            proceed_tx.send(()).unwrap();
            let b = h_b.join().unwrap();
            (a, b)
        });
        drop(occupied);

        assert_eq!(ret_a, Some(occupied_port));
        assert_eq!(
            ret_b,
            Some(occupied_port),
            "后到达的并发线程看到 port_recheck_needed 已清除，绝不能用 54321 覆盖已提交端口"
        );
        assert_eq!(tabs.lock().unwrap().port, Some(occupied_port));
        assert!(!tabs.lock().unwrap().port_recheck_needed);
    }
}

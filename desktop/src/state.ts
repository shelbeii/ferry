// 全局状态：设置（含项目列表，保存在 ferry 数据目录的 settings.json）、后台任务、主机公钥核对与密码请求。
import { markRaw, reactive, ref } from 'vue'
import { ElMessageBox } from 'element-plus'
import { call, ferry, isSecretKind, type AppSettings, type BusyItem, type Connection, type ErrorDetail, type FerryLine, type SELinuxBlock, type SELinuxStatus, type SettingsResponse } from './ferry'
import { getCurrentWindow, UserAttentionType } from '@tauri-apps/api/window'
import { getCurrentWebview } from '@tauri-apps/api/webview'
import { invoke } from '@tauri-apps/api/core'
import { isTauri, storeGet } from './platform'
import { glass, GLASS_TRANSPARENCY_DEFAULT, themeChanged } from './glass/runtime'
import { setParticles } from './fx/dialogParticles'
import { commandDbRequestContext, commandTarget } from './commandContext'
import { forgetCoverage, type Coverage } from './projectCoverage'
import { importHistory, taskFailureMessage, taskOperation } from './taskPolicy'
import { mergeRetries, queuedRequest } from './requestQueue'
import type { SettingsSecretChange } from './settingsSecrets'
import { syncAppIcon, syncFavicon, waitForAppIcon } from './appIcon'
import { currentResolvedTheme, isDarkTheme, isThemeSetting, resolveTheme, themeDef, type ResolvedTheme } from './theme'
import { normalizeAiStreamEffect } from './aiStreamEffect'
import type { CustomInstallDraft } from './customInstall'
import { dismissTaskPrompts, enqueueRolloutContinue, isContinueDialogMounted } from './pendingPrompts'

// ---------------------------------------------------------------- 设置

export const appSettings = ref<AppSettings | null>(null)
export const settingsInfo = ref<SettingsResponse | null>(null)

let settingsRead: Promise<AppSettings> | undefined
export function loadSettings(): Promise<AppSettings> {
  settingsRead ??= call<SettingsResponse>(['settings']).then(r => {
    acceptSettings(r)
    return r.settings
  }).finally(() => { settingsRead = undefined })
  return settingsRead
}

function acceptSettings(r: SettingsResponse) {
  r.settings.ui.glassTransparency ??= GLASS_TRANSPARENCY_DEFAULT // 旧版 ferry 没有这一项
  r.settings.ui.aiStreamEffect = normalizeAiStreamEffect(r.settings.ui.aiStreamEffect)
  settingsInfo.value = r
  appSettings.value = r.settings
  // 启动缓存只记录已保存的设置，设置窗口中的预览不写入。
  setUiPref('theme', r.settings.ui.theme)
  setUiPref('particles', r.settings.ui.particles !== false ? '1' : '0')
  setUiPref('glass', r.settings.ui.glass !== false ? '1' : '0')
  setUiPref('glassTransparency', String(r.settings.ui.glassTransparency))
  applyTheme(r.settings.ui.theme)
  glass.enabled = r.settings.ui.glass !== false
  glass.transparency = r.settings.ui.glassTransparency
  setParticles(r.settings.ui.particles !== false)
}

let settingsWrites: Promise<void> = Promise.resolve()
function queueSettingsWrite(write: () => Promise<void>): Promise<void> {
  const next = settingsWrites.then(write)
  settingsWrites = next.catch(() => undefined)
  return next
}

async function commitSettings(s: AppSettings, changes: SettingsSecretChange[] = []): Promise<void> {
  const batch = changes.length > 0
  if (batch && settingsInfo.value?.secretsTransaction !== 1) throw new Error('当前 Ferry 后台不支持设置与凭据一起保存，请重启更新后的桌面版再试；本次未保存')
  const r = await call<SettingsResponse>(['settings', 'save', ...(batch ? ['--with-secrets'] : [])], {
    FERRY_SETTINGS_VALUE: JSON.stringify(s),
    ...(batch ? { FERRY_SETTINGS_SECRETS: JSON.stringify(changes) } : {}),
  })
  // 保存结果包含规范化的完整设置，避免提交成功后又因额外读取失败而误报保存失败。
  acceptSettings(r)
}

/** 一次提交设置与凭据草稿；失败时不改变本机缓存，由调用方保留草稿。 */
export function saveSettings(s: AppSettings, changes: SettingsSecretChange[] = []): Promise<void> {
  const draft: AppSettings = JSON.parse(JSON.stringify(s))
  const secrets: SettingsSecretChange[] = JSON.parse(JSON.stringify(changes))
  return queueSettingsWrite(() => commitSettings({ ...draft, desktop: appSettings.value?.desktop ?? draft.desktop }, secrets))
}

// ---------------------------------------------------------------- 主题

export const resolvedTheme = ref<ResolvedTheme>(currentResolvedTheme())

const SYSTEM_ICON_DEBOUNCE_MS = 500
let media: MediaQueryList | undefined
let themeRevision = 0
let nativeThemeUpdate = Promise.resolve()
let appliedNativeMode: 'dark' | 'light' | null | undefined
let appliedNativeChrome: ResolvedTheme | undefined

async function syncNativeChrome(resolved: ResolvedTheme) {
  if (appliedNativeChrome === resolved) return
  appliedNativeChrome = resolved
  const def = themeDef(resolved)
  const bg = def.swatches.page
  try {
    const win = getCurrentWindow()
    await win.setBackgroundColor?.(bg)
  } catch { /* 测试环境或旧权限不支持时忽略 */ }
  try {
    const webview = getCurrentWebview()
    await webview.setBackgroundColor?.(bg)
  } catch { /* 同上 */ }
  try {
    await invoke('sync_window_chrome', {
      captionColor: def.chrome.caption,
      borderColor: def.chrome.border,
    })
  } catch { /* 测试环境或非支持平台忽略 */ }
}

export interface ApplyThemeOptions {
  /** 设置弹窗内实时预览：只切换界面、玻璃、favicon 与标题栏深浅色，不改桌面/任务栏快捷方式 */
  preview?: boolean
}

export function applyTheme(theme: string, options: ApplyThemeOptions = {}) {
  const current = ++themeRevision
  const preview = options.preview === true
  media ??= window.matchMedia('(prefers-color-scheme: dark)')
  const setDom = (resolved: ResolvedTheme) => {
    if (current !== themeRevision) return false
    const dark = isDarkTheme(resolved)
    const root = document.documentElement
    const prevTheme = root.dataset?.theme ?? root.getAttribute?.('data-theme')
    const changed = root.classList.contains('dark') !== dark || prevTheme !== resolved
    root.classList.toggle('dark', dark)
    if (root.dataset) root.dataset.theme = resolved
    else root.setAttribute?.('data-theme', resolved)
    resolvedTheme.value = resolved
    if (changed) themeChanged()
    syncFavicon?.(resolved)
    return true
  }
  media.onchange = theme === 'system'
    ? () => {
        const resolved: ResolvedTheme = media?.matches ? 'dark' : 'light'
        if (!setDom(resolved)) return
        if (isTauri) {
          nativeThemeUpdate = nativeThemeUpdate.then(async () => {
            if (current !== themeRevision) return
            await syncNativeChrome(resolved)
          }).catch(() => {})
        }
        if (!preview) void syncAppIcon(resolved, { debounceMs: SYSTEM_ICON_DEBOUNCE_MS })
      }
    : null
  const initialResolved = resolveTheme(theme, !!media.matches)
  const initialDark = isDarkTheme(initialResolved)
  setDom(initialResolved)
  // 固定主题（或非 Tauri 预览页）直接同步外壳图标；
  // Tauri 下的「跟随系统」等原生 window.theme() 权威结果回来后再同步一次，避免 WebView2 的 media.matches 滞后造成先错后改。
  if (!preview && (!isTauri || theme !== 'system')) {
    void syncAppIcon(initialResolved)
  }
  // 窗口标题栏跟着 Ferry 的主题基座（浅色 / 深色），不然会跟着 Windows 自己的深色 / 浅色设置走
  if (isTauri) {
    nativeThemeUpdate = nativeThemeUpdate.then(async () => {
      if (current !== themeRevision) return
      const window = getCurrentWindow()
      const nativeMode = theme === 'system' ? null : (initialDark ? 'dark' : 'light')
      if (appliedNativeMode !== nativeMode) {
        await window.setTheme(nativeMode)
        appliedNativeMode = nativeMode
      }
      // WebView2 的媒体查询会异步收到新主题；返回系统模式时以原生窗口的解析结果为准。
      if (theme === 'system') {
        const nativeResolved: ResolvedTheme = await window.theme() === 'dark' ? 'dark' : 'light'
        if (setDom(nativeResolved) && !preview) void syncAppIcon(nativeResolved)
        await syncNativeChrome(nativeResolved)
      } else {
        await syncNativeChrome(initialResolved)
      }
    }).catch(error => {
      console.warn('同步 Ferry 窗口主题失败', error)
      if (current === themeRevision && !preview && theme === 'system') {
        void syncAppIcon(media?.matches ? 'dark' : 'light')
      }
    })
  }
}

/**
 * 启动时定主题；返回的 Promise 完成后就可以显示窗口（main.ts）。
 * 上次保存的主题记在本机（theme-init.js 已经按它切好主题）：照它换好标题栏和图标就行，不等后台的 ferry 读设置。
 * ferry 刚装好、刚开机时启动慢（实测冷启动近 3 秒），等它的话窗口要晚这么久才出来。
 * 没记过（第一次打开、清过界面缓存）才等正式设置，免得先按系统的深浅色显示、读到设置又变。
 * 设置照常读（和 App 的项目初始化共用这一次）；读到的主题和记着的一样时什么都不用再做。
 */
export function startTheme(): Promise<void> {
  const cached = uiPref('theme')
  const known = isThemeSetting(cached)
  if (known) applyTheme(cached)
  // 与主题一样同步还原粒子与液态玻璃开关/透明度缓存，避免冷启动异步读设置前出现双重动画或 1–3s 玻璃跳变
  setParticles(uiPref('particles') !== '0')
  const cachedGlass = uiPref('glass')
  if (cachedGlass != null) glass.enabled = cachedGlass !== '0'
  const cachedTrans = uiPref('glassTransparency')
  if (cachedTrans != null && cachedTrans !== '' && Number.isFinite(Number(cachedTrans))) {
    glass.transparency = Math.max(0, Math.min(100, Number(cachedTrans)))
  }
  const settings = loadSettings().then(() => undefined, error => {
    console.warn('读取启动主题失败', error)
    if (!known) applyTheme('system')
  })
  return (known ? Promise.resolve() : settings).then(waitForTheme)
}

export async function waitForTheme(): Promise<void> {
  let pending: Promise<void>
  do {
    pending = nativeThemeUpdate
    await pending
    await waitForAppIcon()
  } while (pending !== nativeThemeUpdate)
}

// ---------------------------------------------------------------- 项目

export interface Project {
  path: string // ferry.yaml 绝对路径
  name: string // 项目名（inspect 得到；读取失败时用文件名）
}

export const projects = ref<Project[]>([])
export const currentPath = ref<string>('')

export async function loadProjects() {
  const s = await loadSettings()
  projects.value = s.desktop.projects ?? []
  currentPath.value = s.desktop.current || projects.value[0]?.path || ''
  if (projects.value.length === 0) {
    // 旧版本把项目列表存在 Tauri 自己的存储里：搬到 settings.json
    const legacy = await storeGet<Project[]>('projects').catch(() => undefined)
    if (legacy?.length) {
      projects.value = legacy
      currentPath.value = (await storeGet<string>('current').catch(() => undefined)) ?? legacy[0].path
      await saveProjects()
    }
  }
}

async function saveProjects() {
  await queueSettingsWrite(async () => {
    const s = appSettings.value ?? (await loadSettings())
    await commitSettings({ ...s, desktop: { projects: projects.value, current: currentPath.value } })
  })
}

export async function addProject(p: Project, options: { select?: boolean } = {}) {
  const i = projects.value.findIndex((x) => x.path === p.path)
  if (i >= 0) projects.value[i] = p
  else projects.value.push(p)
  if (options.select !== false) currentPath.value = p.path
  await saveProjects()
}

export async function removeProject(path: string) {
  projects.value = projects.value.filter((p) => p.path !== path)
  forgetCoverage(path)
  delete projectSummary[path]
  delete projectTraits[path]
  if (currentPath.value === path) currentPath.value = projects.value[0]?.path ?? ''
  await saveProjects()
}

/** 配置文件移动了（ferry move-config 已经搬好数据、改好设置里的列表）：界面上的列表、任务跟着改 */
export async function relocateProject(from: string, to: string) {
  for (const p of projects.value) if (p.path === from) p.path = to
  if (currentPath.value === from) currentPath.value = to
  for (const t of tasks) if (t.config === from) t.config = to
  forgetCoverage(from)
  forgetCoverage(to)
  delete projectSummary[from]
  delete projectSummary[to]
  if (projectTraits[from]) {
    projectTraits[to] = projectTraits[from]
    delete projectTraits[from]
  }
  await saveProjects()
}

export async function selectProject(path: string) {
  currentPath.value = path
  await saveProjects()
}

/** 左边项目列表里显示的「运行中 / 全部」：项目页读到状态后填（只算已经打开过、读过状态的服务器） */
export const projectSummary = reactive<Record<string, Coverage>>({})

/** 侧栏图案使用已读取的项目特征，不额外请求服务器，也不保存到配置。 */
export const projectTraits = reactive<Record<string, { types: string[]; servers: number }>>({})

/** 本机界面偏好（项目列表收起、各项目用卡片还是列表）：只是方便，读写失败就用默认 */
export function uiPref(key: string): string | null {
  try {
    return localStorage.getItem('ferry.' + key)
  } catch {
    return null
  }
}
export function setUiPref(key: string, value: string) {
  try {
    localStorage.setItem('ferry.' + key, value)
  } catch {
    // 存不了就算了，下次用默认
  }
}

// ---------------------------------------------------------------- 系统通知

/**
 * 发系统通知：只在窗口不在前台时（在别的程序里、最小化了）发，设置里可以关掉；任务栏图标同时闪一下。
 * 浏览器调试时不发。发不出来（系统关了通知）也不影响别的。
 */
export async function notifyUser(title: string, body: string, urgent = false) {
  if (!isTauri || appSettings.value?.ui.notify === false) return
  try {
    const w = getCurrentWindow()
    if ((await w.isFocused()) && !(await w.isMinimized())) return
    const n = await import('@tauri-apps/plugin-notification')
    let ok = await n.isPermissionGranted()
    if (!ok) ok = (await n.requestPermission()) === 'granted'
    if (ok) n.sendNotification({ title, body })
    await w.requestUserAttention(urgent ? UserAttentionType.Critical : UserAttentionType.Informational)
  } catch (e) {
    console.warn('系统通知发送失败', e)
  }
}

/** 用时多久的任务结束时才通知：很快结束的（看状态、开关几秒钟的操作）不打扰 */
const notifyAfterMs = 10_000

// ---------------------------------------------------------------- 任务

export interface TaskTargetState {
  target: string
  phase: 'pending' | 'connecting' | 'preflight' | 'runtime' | 'uploading' | 'switching' | 'ok' | 'failed' | 'reverted' | 'skipped' | string
  msg?: string
}

export interface Task {
  id: number
  /** 任务记录的 ID（数据目录 tasks/<hid>.json，重启后还在） */
  hid: string
  title: string
  /** interrupted：上次桌面版关闭时还没结束，结果未知 */
  status: 'running' | 'ok' | 'failed' | 'interrupted'
  sqlFile?: boolean
  operation?: string
  release?: string
  cancelled?: boolean
  saveError?: string
  reviewHint?: string
  review?: () => void
  lines: FerryLine[]
  /** 最近 5 条 step 阶段（增量维护，避免千行输出时每次重扫全量 lines） */
  recentSteps?: FerryLine[]
  /** 多台服务器部署时每台的实时阶段状态 */
  targetStates?: TaskTargetState[]
  /** 一共收到过几行输出（超过上限时较早的行会删掉，用它判断有没有新输出） */
  received?: number
  progress?: { label: string; done: number; total: number; speed?: number; eta?: number }
  /** 当前在做什么（最近一个步骤或等待事件），at 为开始时间 */
  step?: { text: string; at: number; waitMax?: number }
  /** 最近一次有输出（含进度）的时间 */
  lastAt: number
  startedAt: number
  endedAt?: number
  error?: string
  /** 失败时的结构化信息（如 java-mismatch） */
  detail?: ErrorDetail
  data?: unknown
  /** 用户已点击取消，等待后台收尾结束（保持停止中状态并冻结残余进度更新） */
  canceling?: boolean
  kill?: () => Promise<void>
  /** 重新执行同一个任务 */
  retry?: () => void
  /** 失败后带回上次配置并在弹窗中修改重装（自定义安装） */
  editRetry?: () => void
  /** 加上几个参数重新执行（如同意加权限的 --fix-parents） */
  retryWith?: (extra: string[]) => void
  /** 任务的 ferry.yaml */
  config?: string
  /** 任务作用的服务器（部署、启停等；「让 AI 看看」用）。 */
  target?: string
  installId?: string
  /** 以前的任务（从记录里读的）：输出等打开时才读，读之前为 false */
  loaded?: boolean
  loadingDetail?: boolean
  detailLoadError?: string
}

export const tasks = reactive<Task[]>([])
export const taskHistoryWarning = ref('')
export const drawerOpen = ref(false)
/** 内置浏览器的抽屉（BrowserDrawer.vue） */
export const browserOpen = ref(false)
/** 要在内置浏览器里打开的网址（「软件」页「打开网页」）：浏览器打开后接过去，开着这个网址的标签就切过去。
 *  login：网页加载完后替用户填好账号密码、点登录（只在这个网站上，Rust 那边只留两分钟） */
export const browserRequest = ref<{ url: string; login?: { user: string; password: string } } | null>(null)
/** 自定义安装失败后点击「修改配置并重新安装」，带回原表单与诊断信息 */
export const customInstallRequest = ref<{
  config: string
  target: string
  draft: CustomInstallDraft
  error?: string
  diagLines?: string[]
} | null>(null)
export const deployReviewRequest = ref<{ config: string; targets: string[]; apps: string[] } | null>(null)
export const selectedTaskId = ref<number | null>(null)
let nextId = 1

/** 启动一个后台 ferry 任务，过程显示在任务面板里。env：本次额外的环境变量（如一次性的密码）；opts.openDrawer：是否自动展开任务抽屉（默认 true）。 */
export function startTask(
  title: string,
  args: string[],
  onDone?: (t: Task) => void,
  env: Record<string, string> = {},
  opts: { openDrawer?: boolean; operation?: string; config?: string; target?: string } = {},
): Task {
  const now = Date.now()
  const migration = args[0] === 'db' && args[1] === 'migrate-run'
  const operation = opts.operation ?? taskOperation(args)
  const hid = now.toString(36) + '-' + Math.random().toString(36).slice(2, 8)
  const task = reactive<Task>({ id: nextId++, hid, title, operation, sqlFile: args[0] === 'db' && args[1] === 'import-sql', status: 'running', lines: [], startedAt: now, lastAt: now, step: { text: '启动 ferry', at: now } }) as Task
  if (operation === 'deploy') task.targetStates = args[1].split(',').filter(Boolean).map(target => ({ target, phase: 'pending' }))
  let killDelivered = false
  let pendingAnswer: boolean | undefined
  let snapshotQueued = false
  let sample: { t: number; done: number } | undefined
  let lineBuf: FerryLine[] = []
  let lineFlushTimer: ReturnType<typeof setTimeout> | undefined
  const flushBufferedLines = () => {
    if (lineFlushTimer !== undefined) {
      clearTimeout(lineFlushTimer)
      lineFlushTimer = undefined
    }
    if (!lineBuf.length) return
    const batch = lineBuf
    lineBuf = []
    pushLines(task, batch)
  }
  tasks.unshift(task)
  if (opts.openDrawer !== false || selectedTaskId.value === null) selectedTaskId.value = task.id
  trimTasks()
  if (opts.openDrawer !== false) drawerOpen.value = true
  const run = ferry(
    args,
    (l) => {
      const t = Date.now()
      task.lastAt = t
      if (l.kind === 'progress') {
        if (task.canceling) return
        if (l.done === undefined || l.total === undefined || (!l.total && l.done === 0 && !migration && !task.sqlFile) || (l.label === '' && l.done === l.total)) {
          task.progress = undefined
          sample = undefined
          return
        }
        // 上传速度：按 1 秒以上的间隔取样，平滑一下
        let speed = task.progress?.speed
        if (!sample || l.done < sample.done) sample = { t, done: l.done }
        else if (t - sample.t >= 1000) {
          const v = ((l.done - sample.done) * 1000) / (t - sample.t)
          speed = speed ? speed * 0.6 + v * 0.4 : v
          sample = { t, done: l.done }
        }
        const eta = l.total && l.total > l.done && speed && speed > 0 ? (l.total - l.done) / speed : undefined
        task.progress = { label: l.label ?? '', done: l.done, total: l.total, speed, eta }
        const label = l.label ?? ''
        if (label.startsWith('已执行 ') || label.startsWith('已处理 ')) task.step = { text: label, at: task.step?.at ?? t }
        return
      }
      if (l.kind === 'target-state' && l.target) {
        if (l.release) task.release = l.release
        const list = (task.targetStates ??= [])
        const phase = l.phase ?? ''
        const existing = list.find((x) => x.target === l.target)
        if (existing) {
          existing.phase = phase
          existing.msg = l.msg
        } else {
          list.push({ target: l.target, phase, msg: l.msg })
        }
        if (!snapshotQueued) {
          snapshotQueued = true
          queueMicrotask(() => {
            snapshotQueued = false
            if (task.status === 'running') saveTask(task)
          })
        }
        return
      }
      if (l.kind === 'result') {
        flushBufferedLines()
        return
      }
      if (l.kind === 'ask') {
        if (task.status !== 'running' || killDelivered) return
        flushBufferedLines()
        // 部署中途问用户（先发的已上线，继续部署剩下的？）：弹窗，回答交回 ferry
        pushLine(task, { ...l, kind: 'warn' })
        task.step = { text: '等你确认：继续部署剩下的？', at: t }
        notifyUser(`${title}：等你确认`, l.msg ?? '', true)
        askContinue(l.msg ?? '', task.id).then((yes) => {
          if (task.status !== 'running' || killDelivered) return
          if (task.canceling) pendingAnswer = yes
          else run.answer?.(yes)
        })
        return
      }
      // 普通高频构建/信息输出按 32ms 微批合并入列，减少千行刷屏时的响应式重绘；步骤、告警、错误与服务端事件立即冲刷保序
      if (l.kind === 'info' || l.kind === 'build') {
        lineBuf.push(l)
        if (lineFlushTimer === undefined) lineFlushTimer = setTimeout(flushBufferedLines, 32)
      } else {
        flushBufferedLines()
        pushLine(task, l)
      }
      if (l.kind === 'step') task.step = { text: l.msg ?? '', at: t }
      else if (l.kind === 'event' && l.code === 'INSTALL_TASK' && l.msg) {
        task.installId = l.msg
        task.target = l.target || task.target
        saveTask(task)
      } else if (l.kind === 'event' && l.code === 'INSTALL_PHASE') {
        task.step = { text: l.msg ?? '', at: t }
        task.progress = undefined
        sample = undefined
      }
      else if (l.kind === 'event' && l.code === 'WAIT') {
        // 「127.0.0.1:9201（最多 180s）」：记下最长等待
        const m = /最多 (\d+)s/.exec(l.msg ?? '')
        task.step = { text: `等待 ${l.app} 就绪：${(l.msg ?? '').replace(/（最多 \d+s）/, '')}`, at: t, waitMax: m ? Number(m[1]) : undefined }
      } else if (l.kind === 'event' && ['START', 'STOP', 'SWITCH', 'ASSEMBLE', 'VERIFY', 'ROLLBACK'].includes(l.code ?? '')) {
        const verbs: Record<string, string> = { START: '启动', STOP: '停止', SWITCH: '切换', ASSEMBLE: '拼装', VERIFY: '校验', ROLLBACK: '回滚' }
        task.step = { text: `${verbs[l.code!]} ${l.app ?? ''}`.trim(), at: t }
      }
    },
    args[0] === 'software' && args[1] === 'install' ? { FERRY_TASK_ID: hid, ...env } : env,
  )
  task.kill = async () => {
    if (task.canceling || task.status !== 'running') return
    task.canceling = true
    const previousStep = task.step
    task.step = { text: '正在取消任务…', at: Date.now() }
    saveTask(task)
    const markDelivered = () => {
      if (killDelivered) return
      killDelivered = true
      pendingAnswer = undefined
      dismissTaskPrompts(task.id)
    }
    try {
      await run.kill('report-failure', markDelivered)
      if (!run.wasCancelDelivered || run.wasCancelDelivered()) markDelivered()
    } catch (e) {
      if (task.status === 'running') {
        task.canceling = false
        task.step = previousStep
        if (pendingAnswer !== undefined) {
          run.answer?.(pendingAnswer)
          pendingAnswer = undefined
        }
        saveTask(task)
      }
      throw e
    }
  }
  const dbCtx = commandDbRequestContext(args, env)
  const explicitConfig = opts.config || configOf(args) || dbCtx?.worker?.config || dbCtx?.via?.config || ''
  const explicitTarget = opts.target || targetOf(args) || dbCtx?.worker?.target || dbCtx?.via?.target
  task.config = opts.config || configOf(args)
  task.target = opts.target || targetOf(args)
  const readOnly = ['status', 'logs', 'server-info', 'changes', 'app-info', 'app-runtimes', 'speedtest'].includes(operation)
  if (readOnly || operation === 'db backup') {
    // 备份可能是还原前置步骤。独立重做时绝不沿用还原回调。
    task.retry = () =>
      opts.config || opts.target
        ? startTask(title, args, undefined, {}, { config: opts.config, target: opts.target })
        : startTask(title, args)
  }
  if (operation === 'deploy' && task.config) {
    const config = task.config
    const targets = args[1].split(',')
    const apps = args[2] && !args[2].startsWith('-') ? args[2].split(',') : []
    task.review = () => {
      drawerOpen.value = false
      if (currentPath.value !== config) void selectProject(config)
      deployReviewRequest.value = { config, targets, apps }
    }
  }
  if (operation === 'software install' || operation === 'port install') {
    task.retryWith = (extra) => {
      const nextArgs = [...args]
      for (const flag of extra) {
        if (!nextArgs.includes(flag)) nextArgs.push(flag)
      }
      const next = startTask(title, nextArgs, onDone, env, opts)
      if (task.editRetry) next.editRetry = task.editRetry
    }
  }
  const resume = task.review ?? (readOnly || ['keygen', 'software install', 'port install'].includes(operation)
    ? () => {
        const next = startTask(title, args, onDone, env, opts)
        if (task.editRetry) next.editRetry = task.editRetry
      }
    : task.retry ?? (() => { task.reviewHint = '认证已更新，请回到原操作核对参数后重新提交。' }))
  saveTask(task)
  run.done.then((r) => {
    flushBufferedLines()
    const failures = task.sqlFile ? Number((r.data as { failed?: number } | undefined)?.failed ?? 0) : 0
    if (r.ok && failures > 0) {
      r.ok = false
      r.error = `SQL 文件部分失败，共 ${failures} 条出错，请核对提交状态`
    }
    task.status = r.ok ? 'ok' : 'failed'
    dismissTaskPrompts(task.id)
    task.error = r.error
    task.detail = r.detail
    task.data = r.data
    task.endedAt = Date.now()
    if (r.ok) task.progress = undefined
    task.cancelled = !r.ok && (r.error === '已取消' || killDelivered || !!run.wasCancelDelivered?.())
    task.canceling = false
    task.kill = undefined
    saveTask(task)
    if (!r.ok && task.installId && !r.detail) void reconcileInstallTask(task)
    if (task.endedAt - task.startedAt >= notifyAfterMs) {
      const took = Math.round((task.endedAt - task.startedAt) / 1000)
      if (r.ok) notifyUser(`${title}：完成`, `用时 ${took} 秒`)
      else notifyUser(`${title}：${task.cancelled ? '取消后待核对' : '失败'}`, taskFailureMessage(task), true)
    }
    // 用户已要求停止时，迟到的交互请求不能再次弹出或恢复任务。
    if (task.cancelled) {
      onDone?.(task)
      return
    }
    const d = r.detail
    const isUnknownHost = d?.kind === 'unknown-host' || (!d && !!r.error?.includes('未知主机'))
    const isSecretPrompt = !!d && isSecretKind(d.kind)
    const isSELinuxBlocked = d?.kind === 'selinux-blocked' && !!d.selinux
    const finishPrompt = (resolvedConfig: string, resolvedTarget: string) => {
      if (isUnknownHost) {
        if (resolvedTarget && resolvedConfig) {
          // 核对并记录后用同样的参数、同样的环境变量（如这次输入的密码，只在内存里）接着做，不用再点一次、再输一次密码
          trustRequest.value = { target: resolvedTarget, config: resolvedConfig, retry: resume }
        } else {
          task.reviewHint = '缺少该任务对应的 SSH 服务器配置，无法自动弹出主机公钥核对；请先在对应项目、连接或数据库设置中测试连接后再重试。'
        }
      } else if (d?.kind === 'busy-artifacts' && d.items?.length) {
        // 本机有程序占着要构建的 jar：弹窗列出来，可以结束它们后重新部署
        busyRequest.value = { config: resolvedConfig || configOf(args), target: d.target ?? '', items: d.items, retry: resume }
      } else if (d?.kind === 'app-secrets-required' && d.target && d.app) {
        appSecretsRequest.value = { config: resolvedConfig || configOf(args), target: d.target, apps: [d.app], retry: resume }
      } else if (isSecretPrompt && d) {
        if (resolvedConfig || d.env) {
          // 需要密码：弹框询问，填好后重新执行同一个任务（若无 config，SecretDialog 会隐藏「记住到凭据库」仅本次生效）
          secretRequest.value = { detail: d, config: resolvedConfig, retry: resume }
        } else {
          task.reviewHint = '缺少该任务对应的 SSH 凭据上下文，请在对应项目、连接或数据库设置中重新认证后再试。'
        }
      } else if (d?.kind === 'blocked-dirs' && !args.includes('--fix-parents')) {
        // 安装软件：运行用户进不了上级目录（还没上传、没改动）。问一下，同意就加上权限接着装
        askFixParents(d).then((yes) => yes && task.retryWith?.(['--fix-parents']))
      } else if (d?.kind === 'pkg-changes' && !args.includes('--allow-changes')) {
        // 安装软件：从软件源装包会顺带升级、删除已装的包（还没改动）。问一下，同意就接着装
        askPkgChanges(d).then((yes) => yes && task.retryWith?.(['--allow-changes']))
      } else if (isSELinuxBlocked && d?.selinux) {
        if (resolvedConfig && resolvedTarget) {
          // 操作被 SELinux 拦截：自动弹出快捷处理窗口，处理完后可一键重试原任务
          selinuxRequest.value = {
            config: resolvedConfig,
            target: resolvedTarget,
            block: d.selinux,
            status: d.selinux.status,
            retry: operation === 'software install' || operation === 'port install' ? resume : task.retry,
            editRetry: task.editRetry,
          }
        } else {
          task.reviewHint = '缺少该任务对应的服务器配置，请在项目或连接页中检查 SELinux 状态后再试。'
        }
      }
      onDone?.(task)
    }

    const baseTarget = d?.target || explicitTarget || guessTarget(args)
    const sshOrSelinux = isUnknownHost || isSecretPrompt || isSELinuxBlocked
    // 1) 优先采纳后端直接返回的权威 config + target（覆盖跨隧道 native-run / 跳板机 / 同名目标场景）
    if (sshOrSelinux && d?.config && d?.target) {
      finishPrompt(d.config, d.target)
      return
    }
    const targetMismatch = !!(d?.target && explicitTarget && d.target !== explicitTarget)
    const multiTunnelDb = !!dbCtx && (isUnknownHost || isSecretPrompt) && !!(dbCtx.worker || dbCtx.targetConnId)
    const needsDbViaLookup =
      !!dbCtx &&
      sshOrSelinux &&
      (!explicitConfig || !baseTarget || !!d?.config || targetMismatch || multiTunnelDb)
    if (needsDbViaLookup) {
      void resolveDbVia(dbCtx, d).then((via) => {
        const allowExplicit = !targetMismatch && !multiTunnelDb && !d?.config
        const resolvedConfig = via.config || d?.config || (allowExplicit ? explicitConfig : '')
        const resolvedTarget = via.target || d?.target || (allowExplicit ? baseTarget : '')
        finishPrompt(resolvedConfig, resolvedTarget)
      })
      return
    }
    finishPrompt(d?.config || explicitConfig, baseTarget)
  })
  return task
}

function normStateConfigPath(p: string): string {
  const norm = p.replace(/\\/g, '/').replace(/\/+/g, '/').replace(/\/$/, '')
  return /^[A-Z]:\//.test(norm) ? norm[0].toLowerCase() + norm.slice(1) : norm
}

async function resolveDbVia(
  dbCtx: ReturnType<typeof commandDbRequestContext>,
  detail?: ErrorDetail,
): Promise<{ config?: string; target?: string }> {
  if (!dbCtx) return {}
  if (detail?.config && detail?.target) {
    return { config: detail.config, target: detail.target }
  }
  type DbViaEntry = { id: string; container?: string; via?: { config?: string; target?: string } | null }
  const ids = [dbCtx.connId, dbCtx.targetConnId].filter((x): x is string => !!x)
  let conns: DbViaEntry[] = []
  let resolveRetryViaFn:
    | ((
        candidates: readonly { config: string; target: string }[],
        d?: ErrorDetail,
        inspectConfig?: undefined,
        opts?: { fallbackToFirst?: boolean },
      ) => Promise<{ config: string; target: string } | undefined>)
    | undefined
  try {
    const mod = await import('./db')
    if (Array.isArray(mod.dbConns?.value)) conns = mod.dbConns.value
    if (typeof mod.resolveRetryVia === 'function') resolveRetryViaFn = mod.resolveRetryVia
  } catch {
    // 独立单测未挂载 db 模块时回退到纯本地 db list
  }
  if (ids.some((id) => !conns.some((c) => c.id === id))) {
    try {
      const res = await call<{ connections?: DbViaEntry[] } | DbViaEntry[]>(['db', 'list'])
      const list = Array.isArray(res) ? res : res?.connections
      if (Array.isArray(list)) {
        const merged = [...conns]
        for (const item of list) {
          if (!merged.some((c) => c.id === item.id)) merged.push(item)
        }
        conns = merged
      }
    } catch {
      // 读取本地数据库连接失败时安全降级
    }
  }
  const candidates: { config: string; target: string }[] = []
  const addVia = (v?: { config?: string; target?: string } | null) => {
    if (!v?.config || !v?.target) return
    const cfg = normStateConfigPath(v.config)
    if (!candidates.some((x) => normStateConfigPath(x.config) === cfg && x.target === v.target)) {
      candidates.push({ config: v.config, target: v.target })
    }
  }
  const matchesDetailHint = (v: { config: string; target: string }) =>
    (!!detail?.target && v.target === detail.target) ||
    (!!detail?.config && normStateConfigPath(v.config) === normStateConfigPath(detail.config))

  if (dbCtx.worker) {
    for (const id of ids) {
      const c = conns.find((item) => item.id === id)
      if (!c?.via?.config || !c?.via?.target) continue
      const via = { config: c.via.config, target: c.via.target }
      // native-run 仅在启用中转或连接容器时额外打开 src/dst 隧道；若报错显式指向其 target/config 也一并纳入
      if (dbCtx.relay || !!c.container || matchesDetailHint(via)) addVia(via)
    }
    addVia(dbCtx.worker)
  } else {
    addVia(dbCtx.via)
    for (const id of ids) {
      const c = conns.find((item) => item.id === id)
      addVia(c?.via)
    }
  }
  if (!candidates.length) return {}
  if (resolveRetryViaFn) {
    return (await resolveRetryViaFn(candidates, detail, undefined, { fallbackToFirst: false })) ?? {}
  }
  if (detail?.config) {
    const wantCfg = normStateConfigPath(detail.config)
    const byCfg = candidates.filter((v) => normStateConfigPath(v.config) === wantCfg && (!detail.target || v.target === detail.target))
    if (byCfg.length === 1) return byCfg[0]
  }
  if (detail?.target) {
    const byTarget = candidates.filter((v) => v.target === detail.target)
    if (byTarget.length === 1) return byTarget[0]
  }
  return candidates.length === 1 ? candidates[0] : {}
}

/** 部署中途问要不要继续（先发的已上线）：继续 / 停下；桌面端挂载 ContinueDialog 时支持暂时收起去查看日志。 */
export async function askContinue(msg: string, taskId?: number): Promise<boolean> {
  if (isContinueDialogMounted()) {
    return enqueueRolloutContinue(msg, taskId)
  }
  try {
    await ElMessageBox.confirm(msg, '继续部署？', {
      type: 'warning',
      confirmButtonText: '继续部署',
      cancelButtonText: '停下',
      closeOnClickModal: false,
      closeOnPressEscape: false,
      distinguishCancelAndClose: false,
    })
    return true
  } catch {
    return false
  }
}

/** 从软件源装包会顺带升级、删除服务器上已装的包：列出来，问要不要继续 */
export async function askPkgChanges(d: ErrorDetail): Promise<boolean> {
  try {
    await ElMessageBox.confirm(
      `从软件源装 ${(d.packages ?? []).join(' ')} 时，还会改动服务器上已经装着的这些包：

${(d.changes ?? []).join('\n')}

` +
        `升级后，正在用这些包的程序要重启才会用上新版本；删除的包，用到它的程序会受影响。确认没问题再继续。

还没有安装，服务器上没有做任何改动。`,
      '会改动已装的包',
      { type: 'warning', confirmButtonText: '同意并继续安装', cancelButtonText: '不装了', customStyle: { whiteSpace: 'pre-line' } },
    )
    return true
  } catch {
    return false
  }
}

/** 运行用户进不了安装目录的上级目录：说明会改什么，问要不要改 */
export async function askFixParents(d: ErrorDetail): Promise<boolean> {
  const dirs = (d.dirs ?? []).join('、')
  try {
    await ElMessageBox.confirm(
      `运行用户 ${d.user} 进不了 ${dirs}（这一级目录不允许其他用户进入），软件装进去也启动不了。

` +
        `给 ${d.user} 加上进入 ${dirs} 的权限，然后继续安装？只能进入，看不到里面有哪些文件；服务器支持 ACL 时只对 ${d.user} 开放，否则对所有用户开放进入（o+x）。

` +
        `还没有上传安装包，服务器上没有做任何改动。`,
      '需要目录权限',
      { type: 'warning', confirmButtonText: '加上权限并继续安装', cancelButtonText: '不装了', customStyle: { whiteSpace: 'pre-line' } },
    )
    return true
  } catch {
    return false
  }
}

/** 每个任务最多保留的输出行数：超过时删掉较早的普通输出（步骤、提示、错误、服务器上的事件留着），开头注明省略了几行 */
export const maxTaskLines = 4000
const keptKinds = new Set(['step', 'warn', 'error', 'event'])
const omittedPrefix = '（前面省略了 '

export interface TaskLineMeta {
  uid: number
  fix?: [string, string]
}
let nextLineUid = 1
const lineMetaMap = new WeakMap<object, TaskLineMeta>()

/** 预解析并缓存每一行的稳定唯一键与「说明 / 修复：命令」拆分结果（不污染 JSON 落盘结构，渲染期 O(1) 读取） */
export function taskLineMeta(l: FerryLine): TaskLineMeta {
  let meta = lineMetaMap.get(l)
  if (meta) return meta
  let fix: [string, string] | undefined
  if ((l.kind === 'error' || l.kind === 'warn') && l.msg) {
    const i = l.msg.indexOf('\n修复：')
    if (i >= 0) fix = [l.msg.slice(0, i), l.msg.slice(i + 4)]
  }
  meta = { uid: nextLineUid++, fix }
  lineMetaMap.set(l, meta)
  return meta
}

export function pushLines(task: Task, batch: FerryLine[]) {
  if (!batch.length) return
  task.received = (task.received ?? task.lines.length) + batch.length
  for (const l of batch) {
    const raw = markRaw(l)
    taskLineMeta(raw)
    task.lines.push(raw)
    if (raw.kind === 'step' && raw.msg) {
      const steps = (task.recentSteps ??= [])
      steps.push(raw)
      if (steps.length > 5) steps.splice(0, steps.length - 5)
    }
  }
  if (task.lines.length <= maxTaskLines + 200) return // 攒一些再删，不用每行都删一次
  const head = task.lines[0]?.kind === 'info' && task.lines[0].msg?.startsWith(omittedPrefix) ? task.lines.shift()! : undefined
  let omitted = head ? Number(/\d+/.exec(head.msg!.slice(omittedPrefix.length))?.[0] ?? 0) : 0
  let extra = task.lines.length - maxTaskLines
  const kept: FerryLine[] = []
  // 先删最早的普通输出；全是步骤、提示、错误时再按先后删
  for (const x of task.lines) {
    if (extra > 0 && !keptKinds.has(x.kind)) {
      extra--
      omitted++
    } else kept.push(x)
  }
  if (extra > 0) {
    kept.splice(0, extra)
    omitted += extra
  }
  const omitLine = markRaw({ kind: 'info', msg: `${omittedPrefix}${omitted} 行较早的输出，没有保留）` })
  taskLineMeta(omitLine)
  kept.unshift(omitLine)
  task.lines = kept
}

export function pushLine(task: Task, l: FerryLine) {
  pushLines(task, [l])
}

/** 已完成的任务超过设置的保留数时，删掉最旧的 */
function trimTasks() {
  const keep = appSettings.value?.ui.taskKeep ?? 50
  let finished = 0
  for (let i = 0; i < tasks.length; i++) {
    if (tasks[i].status === 'running') continue
    if (++finished > keep) tasks.splice(i--, 1)
  }
}

// ---------------------------------------------------------------- 任务记录（重启后还在）

/** 每个任务上次保存时的输出行数，和保存的先后（一个接一个，后存的不会被先存的覆盖） */
const saved = new Map<string, { lines: number; progress?: number; chain: Promise<void> }>()
let saveTimer: number | undefined

/** 保存任务记录：开始时、进行中每 15 秒（有新输出时）、结束时各存一次。保存失败不影响任务本身。 */
function saveTask(t: Task) {
  // 历史任务尚未从磁盘加载完整 lines/data 时绝不允许全量覆写，防止把旧日志清空。
  if (t.loaded === false) return
  const s = saved.get(t.hid) ?? { lines: -1, chain: Promise.resolve() }
  s.lines = t.received ?? t.lines.length
  s.progress = t.progress?.done
  const rec = {
    id: t.hid,
    sqlFile: t.sqlFile,
    operation: t.operation,
    cancelled: t.cancelled || t.canceling,
    title: t.title,
    status: t.status,
    startedAt: t.startedAt,
    endedAt: t.endedAt,
    config: t.config,
    target: t.target,
    ...(importHistory(t) ?? {
      release: t.release,
      targetStates: t.targetStates?.map(s => ({ ...s })),
      error: t.error,
      installId: t.installId,
      progress: t.progress,
      step: t.step,
      detail: t.detail,
      data: t.data,
      lines: t.lines,
    }),
  }
  s.chain = s.chain
    .then(() => call<{ removed: string[]; warning?: string }>(['task-history', 'save'], { FERRY_TASK_VALUE: JSON.stringify(rec) }))
    .then((r) => { t.saveError = undefined; taskHistoryWarning.value = r.warning ?? ''; dropTasks(r.removed ?? []) })
    .catch((e) => { t.saveError = '任务记录保存失败，请检查可用空间。' + (e as Error).message })
  saved.set(t.hid, s)
  saveTimer ??= window.setInterval(() => {
    const live = tasks.filter((x) => x.status === 'running')
    for (const x of live) {
      const previous = saved.get(x.hid)
      if ((x.received ?? x.lines.length) !== previous?.lines || x.progress?.done !== previous?.progress) saveTask(x)
    }
    if (live.length === 0) {
      clearInterval(saveTimer)
      saveTimer = undefined
    }
  }, 15000)
}

/** 按设置清理掉的记录：面板里也去掉（进行中的不动） */
export function dropTasks(hids: string[]) {
  if (!hids.length) return
  const gone = new Set(hids)
  for (let i = tasks.length - 1; i >= 0; i--) if (tasks[i].status !== 'running' && gone.has(tasks[i].hid)) tasks.splice(i, 1)
}

interface TaskSummary {
  id: string
  title: string
  status: Task['status']
  startedAt: number
  endedAt?: number
  error?: string
  config?: string
  target?: string
  installId?: string
  operation?: string
  release?: string
  cancelled?: boolean
}

/** 桌面版启动时读以前的任务（只读概要，输出在打开时才读）；上次没跑完的标成中断。 */
export async function loadTaskHistory(interrupt = false) {
  const r = await call<{ items: TaskSummary[]; warning?: string }>(['task-history', 'list', ...(interrupt ? ['--interrupt'] : [])])
  taskHistoryWarning.value = r.warning ?? ''
  const have = new Set(tasks.map((t) => t.hid))
  for (const s of r.items ?? []) {
    if (have.has(s.id)) continue
    tasks.push(
      reactive<Task>({
        id: nextId++,
        hid: s.id,
        title: s.title,
        status: s.status,
        lines: [],
        startedAt: s.startedAt,
        endedAt: s.endedAt ?? s.startedAt,
        lastAt: s.endedAt ?? s.startedAt,
        error: s.error,
        config: s.config,
        target: s.target,
        installId: s.installId,
        operation: s.operation,
        release: s.release,
        cancelled: s.cancelled,
        loaded: false,
      }) as Task,
    )
  }
  tasks.sort((a, b) => b.startedAt - a.startedAt)
  for (const task of tasks) {
    if (task.status === 'interrupted' && task.installId) void reconcileInstallTask(task)
  }
}

// 重启后对中断的安装任务查状态：连续查询按 5 → 15 → 30 秒退避，别一直每 5 秒打服务器
const reconcileWaits = new Map<string, number>()
const reconcilingInstalls = new Set<string>()
/** 记录详情尚未加载成功时产生的新状态，待详情补读成功后立刻补写完整历史记录。 */
const reconcilePendingSave = new Set<string>()

/** 第 n 次查询之后隔多久再查（毫秒）。 */
export function installPollDelay(tries: number): number {
  return tries <= 1 ? 5000 : tries === 2 ? 15000 : 30000
}

export async function reconcileInstallTask(t: Task) {
  if (!t.installId || !t.target || !t.config || reconcilingInstalls.has(t.hid)) return
  reconcilingInstalls.add(t.hid)
  try {
    const state = await call<{ phase: string; status: 'ok' | 'failed' | 'running' | 'needs-confirmation' | 'interrupted' } | null>(
      ['software', 'status', t.target, t.installId, '-c', t.config],
    )
    if (!state?.status || !tasks.includes(t)) return
    const hadEnded = t.endedAt !== undefined
    if (state.status === 'running') {
      const changedPhase = t.step?.text !== state.phase
      // 先加载历史详情再应用新状态，既避免未加载完就 saveTask 擦除磁盘日志，也避免旧 r.error 回填覆盖清空后的错误。
      const detailLoaded = hadEnded || t.loaded === false ? await loadTaskDetail(t) : true
      if (!tasks.includes(t)) return
      t.status = 'running'
      t.cancelled = false
      t.error = undefined
      t.endedAt = undefined
      if (changedPhase) t.progress = undefined
      t.step = { text: state.phase, at: changedPhase ? Date.now() : (t.step?.at ?? Date.now()) }
      t.lastAt = Date.now()
      const needsSave = hadEnded || changedPhase || reconcilePendingSave.has(t.hid)
      if (detailLoaded && needsSave) {
        reconcilePendingSave.delete(t.hid)
        saveTask(t)
      } else if (!detailLoaded && needsSave) {
        reconcilePendingSave.add(t.hid)
      }
      const tries = (reconcileWaits.get(t.hid) ?? 0) + 1
      reconcileWaits.set(t.hid, tries)
      setTimeout(() => void reconcileInstallTask(t), installPollDelay(tries))
      return
    }
    reconcileWaits.delete(t.hid)
    if (!t.cancelled && t.status === 'failed' && state.status === 'failed') return // 保留当前任务的完整失败原因
    const detailLoaded = await loadTaskDetail(t)
    if (!tasks.includes(t)) return
    if (t.cancelled && state.status !== 'interrupted') {
      t.cancelled = false
      t.error = undefined
    }
    t.status = state.status === 'needs-confirmation' ? 'failed' : state.status
    t.endedAt = Date.now()
    t.progress = undefined
    t.error = t.status === 'ok' ? undefined : (
      t.error?.startsWith('桌面版关闭') || t.error?.startsWith('暂时无法查询') || !t.error
        ? `服务器安装任务${state.status === 'needs-confirmation' ? '需要确认包变更' : t.status === 'interrupted' ? '已退出，结果待核对' : '失败'}（${state.phase}）`
        : t.error
    )
    t.step = { text: state.phase, at: t.endedAt }
    if (detailLoaded) {
      reconcilePendingSave.delete(t.hid)
      saveTask(t)
    } else {
      // 详情读取失败时绝不写空 lines 覆盖磁盘日志；登记待补写，用户点「重新读取」成功后自动落盘完整状态。
      reconcilePendingSave.add(t.hid)
    }
  } catch {
    if (tasks.includes(t) && t.status === 'running' && !t.kill) {
      t.status = 'interrupted'
      t.error = '暂时无法查询服务器上的安装状态'
      t.endedAt = Date.now()
      if (t.loaded !== false) saveTask(t)
    }
  } finally {
    reconcilingInstalls.delete(t.hid)
  }
}

/** 并发共享在途的详情读取 Promise，避免并发调用提前返回空 lines。 */
const detailLoads = new Map<string, Promise<boolean>>()

/** 以前的任务：打开时读输出、结果。返回 true 表示已成功加载完整详情，false 表示加载失败。 */
export async function loadTaskDetail(t: Task): Promise<boolean> {
  if (t.loaded !== false) return true
  const inflight = detailLoads.get(t.hid)
  if (inflight) return inflight
  const run = (async (): Promise<boolean> => {
    t.loadingDetail = true
    t.detailLoadError = ''
    try {
      const r = await call<{ targetStates?: TaskTargetState[]; lines?: FerryLine[]; data?: unknown; detail?: ErrorDetail; error?: string; progress?: Task['progress']; step?: Task['step'] }>(['task-history', 'show', t.hid])
      t.lines = r.lines ?? []
      t.targetStates = r.targetStates
      t.data = r.data
      t.detail = r.detail
      // 只有任务仍为 interrupted 或本地尚未写错误时才回填磁盘旧 error，绝不用旧中断错误污染已对账为 ok/running 的任务。
      if (r.error && (t.status === 'interrupted' || (t.status === 'failed' && !t.error))) t.error = r.error
      if (!t.step) t.step = r.step
      if (t.status !== 'ok') t.progress = r.progress
      t.loaded = true
      if (reconcilePendingSave.delete(t.hid) && tasks.includes(t)) {
        saveTask(t)
      }
      return true
    } catch (e) {
      t.detailLoadError = `读取任务记录失败：${(e as Error).message}`
      return false
    } finally {
      t.loadingDetail = false
      detailLoads.delete(t.hid)
    }
  })()
  detailLoads.set(t.hid, run)
  return run
}

/** 从面板和记录里删掉这些任务（「清除已完成」） */
export async function removeTasks(list: Task[]) {
  const hids = list.filter(t => t.status !== 'running').map(t => t.hid)
  if (hids.length) {
    const result = await call<{ warning?: string }>(['task-history', 'delete', ...hids])
    taskHistoryWarning.value = result.warning ?? ''
  }
  dropTasks(hids)
}

function guessTarget(args: string[]): string {
  return commandTarget(args) ?? ''
}

function configOf(args: string[]): string {
  const i = args.indexOf('-c')
  return i >= 0 ? args[i + 1] : ''
}

// ---------------------------------------------------------------- 主机公钥核对

/** config 为空时用当前项目的配置文件（连接页没有当前项目，一定要带上）；retry：记录以后接着执行刚才的操作 */
export const trustRequest = queuedRequest<{ target: string; config?: string; retry?: () => void; cancel?: () => void }>({ key: r => JSON.stringify([r.config, r.target]), merge: mergeRetries })

/**
 * 每个连接删了几次（按名字）：连接页按它区分，删除后再建同名的连接是新的页面；
 * 被删的连接的页面（还在后台保留着）看到它变了就关掉自己的终端。
 */
export const connGen = reactive<Record<string, number>>({})

/** 「新建连接」的服务器连着的终端数（正在连接的也算） */
export function connTerminals(name: string): TermTab[] {
  return pageTerminals.filter((t) => t.config === connectionsPath.value && t.target === name && t.state !== 'closed')
}

/**
 * 手动断开一个连接：它的终端都断开（标签留着，按回车重新连接），再断开后台复用的 SSH 连接
 * （文件、登录用户也走这条连接，下次用到时自动重新连接）。
 */
export async function hangupConnection(name: string, title = name) {
  const open = connTerminals(name).filter((t) => t.state === 'open').length
  if (open) {
    try {
      await ElMessageBox.confirm(`断开「${title}」？${open} 个终端会断开，里面正在运行的命令会被结束。终端标签留着，按回车可以重新连接。`, '断开连接', {
        type: 'warning',
        confirmButtonText: '断开',
      })
    } catch {
      return
    }
  }
  for (const t of connTerminals(name)) t.hangup = (t.hangup ?? 0) + 1
  try {
    await call(['disconnect', name, '-c', connectionsPath.value])
  } catch {
    // 本来就没连着
  }
}

/** 「让 AI 看看」：打开这个项目、这台服务器的 AI 助手，新开一个对话问这句话（项目页接着处理） */
export const aiAskRequest = ref<{ config: string; target: string; text: string } | null>(null)

/** AI（Ferry 的助手、编程软件经 MCP）改了这个项目的配置：打开着的项目页重新读一遍 */
export const configWritten = ref<{ config: string; at: number } | null>(null)
export function noteConfigWritten(config: string) {
  configWritten.value = { config, at: Date.now() }
}

// 命令的第二项是服务器的（deploy prod-a,prod-b → prod-a）
function targetOf(args: string[]): string | undefined {
  return commandTarget(args)
}
/** 每记录一次主机公钥加一：页面据此重新读取状态 */
export const trustedTick = ref(0)

// ---------------------------------------------------------------- 终端

/** 一个终端标签：连到某个配置文件里的某个目标 */
export interface TermTab {
  id: number
  config: string
  target: string
  title: string
  state: 'connecting' | 'open' | 'closed'
  /** 旁边显示服务器上的文件 */
  files: boolean
  /** 同一台服务器的第几个终端（标题里的序号；关掉的序号会再用） */
  num?: number
  /** 加 1 = 断开这个终端（标签留着，按回车重新连接） */
  hangup?: number
}

/** 还没被占用的最小序号：开着 1、3 时是 2，全关了又从 1 开始 */
export function freeNumber(tabs: TermTab[]): number {
  const used = new Set(tabs.map((t) => t.num))
  let n = 1
  while (used.has(n)) n++
  return n
}

export const terminals = reactive<TermTab[]>([])
/** 终端窗口是否显示（最小化后终端仍然连着） */
export const terminalShown = ref(false)
export const activeTerminal = ref(0)
/** 终端窗口的高度（像素，可以拖动上边调整） */
export const terminalHeight = ref(0)
let nextTermId = 1

/** 新开一个连到 target 的终端标签。title：标签上显示的名字（默认目标名）；files：同时打开文件。 */
export function addTerminal(config: string, target: string, opts: { title?: string; files?: boolean } = {}) {
  const name = opts.title || target
  const num = freeNumber(terminals.filter((t) => t.config === config && t.target === target))
  const tab = reactive<TermTab>({
    id: nextTermId++,
    config,
    target,
    title: num > 1 ? `${name} (${num})` : name,
    state: 'connecting',
    files: !!opts.files,
    num,
  }) as TermTab
  terminals.push(tab)
  activeTerminal.value = tab.id
  // 第一次打开时定高度：窗口高度的 45%
  if (terminalHeight.value < 160) terminalHeight.value = Math.max(Math.round(window.innerHeight * 0.45), 240)
  terminalShown.value = true
}

export function removeTerminal(id: number) {
  const i = terminals.findIndex((t) => t.id === id)
  if (i < 0) return
  terminals.splice(i, 1)
  if (activeTerminal.value === id) activeTerminal.value = terminals[Math.min(i, terminals.length - 1)]?.id ?? 0
  if (terminals.length === 0) terminalShown.value = false
}

// ---------------------------------------------------------------- 新建连接保存的服务器

export const connections = ref<Connection[]>([])
/** 保存它们的文件（数据目录里的 connections.yaml），连接时用 -c 指定 */
export const connectionsPath = ref('')

/** 项目列表里选中的是连接时，currentPath 是 conn:<名字> */
export const CONN_PREFIX = 'conn:'

/** 连接页面里打开的终端（关窗前确认用）；底部终端窗口的在 terminals 里 */
export const pageTerminals = reactive<TermTab[]>([])

export function newTermTab(config: string, target: string, title: string, num?: number): TermTab {
  return reactive<TermTab>({ id: nextTermId++, config, target, title, state: 'connecting', files: false, num }) as TermTab
}

export async function loadConnections() {
  const r = await call<{ path: string; connections: Connection[] }>(['connection', 'list'])
  connectionsPath.value = r.path
  connections.value = r.connections
}

/** 侧栏「连接」项的悬停提示：首行显示完整连接名称，避免侧栏截断后看不到全名。 */
export function formatConnectionTip(
  c: Pick<Connection, 'name' | 'title' | 'user' | 'host' | 'port'>,
  s?: { open: number; connecting: number },
): { title: string; detail: string } {
  const state = !s ? '没有连接' : s.open ? `已连接（${s.open} 个终端）` : '正在连接…'
  return {
    title: c.title || c.name,
    detail: `${c.user}@${c.host}:${c.port} · ${state}`,
  }
}

// ---------------------------------------------------------------- 密码

/** 部署时本机有程序占着要构建的 jar；retry 重新部署 */
export const busyRequest = queuedRequest<{ config: string; target: string; items: BusyItem[]; retry: () => void }>()

/** 打开设置并切到某一页（如 AI 助手里点「模型设置」） */
export const settingsRequest = ref('')
/** 手动重新打开初次启动引导（从「设置 → 界面」触发） */
export const onboardingRequest = ref(false)

/** 需要用户输入密码 / 私钥密码；retry 在填好后重新执行原来的操作 */
/** 导入的配置在这台电脑上缺东西（别的电脑上的私钥、源码目录）：进入项目后打开「本机设置」 */
export const localRequest = ref<string | null>(null)

export const secretRequest = queuedRequest<{ detail: ErrorDetail; config: string; retry: () => void; cancel?: () => void }>({ key: r => JSON.stringify([r.config, r.detail.kind, r.detail.env, r.detail.target, r.detail.key, r.detail.account]), merge: mergeRetries })
export const appSecretsRequest = queuedRequest<{ config: string; target: string; apps: string[]; retry: () => void }>({
  key: (r) => JSON.stringify([r.config, r.target, r.apps]), merge: mergeRetries,
})

export interface SELinuxRequest {
  config: string
  target: string
  block?: SELinuxBlock
  status?: SELinuxStatus
  retry?: () => void
  editRetry?: () => void
  onUpdated?: (st: SELinuxStatus) => void
}

/** 操作被 SELinux 拦截，或用户在服务器信息/软件安装/预检中主动打开 SELinux 快捷管理弹窗。 */
export const selinuxRequest = queuedRequest<SELinuxRequest>({
  key: (r) => `${r.config}|${r.target}`,
  merge: (first, next) => {
    mergeRetries(first, next)
    if (next.block && !first.block) first.block = next.block
    if (next.status) first.status = next.status
    if (next.editRetry && !first.editRetry) first.editRetry = next.editRetry
    if (next.onUpdated) {
      const before = first.onUpdated
      const after = next.onUpdated
      first.onUpdated = before
        ? (st) => {
            before(st)
            after(st)
          }
        : after
    }
  },
})

/** SELinux 模式或策略发生变更时递增，供服务器信息页、软件页等被动刷新。 */
export const selinuxTick = ref(0)

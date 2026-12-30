<script setup lang="ts">
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { pickConfig, pickSaveFile } from './platform'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Plus, Delete, List, Setting, Monitor, Fold, Expand, FolderOpened, MoreFilled, EditPen, SwitchButton, Search, Compass, Coin, Download, Odometer, Share, Bell } from '@element-plus/icons-vue'
import { ask } from '@tauri-apps/plugin-dialog'
import { getCurrentWindow } from '@tauri-apps/api/window'
import { isTauri } from './platform'
import { isMac } from './os'
import { call, FerryError, type Connection, type Inspect, type SELinuxStatus } from './ferry'
import type { PaletteItem } from './commandPalette'
import { appSecretsRequest, connectionsPath as connPath, CONN_PREFIX, formatConnectionTip, pageTerminals, loadTaskHistory, selinuxRequest, selinuxTick, type SELinuxRequest } from './state'
import { projects, currentPath, loadProjects, addProject, removeProject, relocateProject, selectProject, connGen, hangupConnection, tasks, drawerOpen, browserOpen, browserRequest, localRequest, trustRequest, trustedTick, secretRequest, busyRequest, settingsRequest, onboardingRequest, appSettings, settingsInfo, terminals, terminalShown, terminalHeight, connections, loadConnections, projectSummary, projectTraits, uiPref, setUiPref } from './state'
import ProjectScene from './components/ProjectScene.vue'
import { complete, coverageLabel, useCoverageClock } from './projectCoverage'
import { closeWarning } from './taskPolicy'
import { activeFileJobs } from './fileTransfer'
import FerryLogo from './components/FerryLogo.vue'
import { completeRequest, requestKey } from './requestQueue'
import { dbOpen, dbRequest } from './db'
import { sweepQueryHistory } from './dbQueryHistory'
import { activeSpeedTarget, speedTestDialog } from './speedtest'
import { initTunnels, openTunnelDrawer, refreshSavedTunnels, resetAutoStartForServer, runningTunnelCount, tunnelDrawerOpen } from './tunnels'
import { openUpdateDialog, startAutoCheck, updater } from './update'
import { notifyLayoutChanged } from './glass/runtime'
import { dockHasDanger, dockPrimaryPrompt, dockTotalCount, hasDockPrompts, restoreDockPrompt } from './pendingPrompts'
import PendingPromptDock from './components/PendingPromptDock.vue'
import ContinueDialog from './components/ContinueDialog.vue'
import WindowTitlebar from './components/WindowTitlebar.vue'

// 用到时才加载（编辑器、终端、AI 助手和各个对话框不放进启动时加载的代码里；主项目工作台在首帧壳层挂载后与读取设置并行预热）
const loadProjectView = () => import('./components/ProjectView.vue')
const ProjectView = defineAsyncComponent(loadProjectView)
const TaskDrawer = defineAsyncComponent(() => import('./components/TaskDrawer.vue'))
const TrustDialog = defineAsyncComponent(() => import('./components/TrustDialog.vue'))
const SecretDialog = defineAsyncComponent(() => import('./components/SecretDialog.vue'))
const TerminalHost = defineAsyncComponent(() => import('./components/TerminalHost.vue'))
const ConnectionView = defineAsyncComponent(() => import('./components/ConnectionView.vue'))
const McpApprovals = defineAsyncComponent(() => import('./components/McpApprovals.vue'))
const SettingsDialog = defineAsyncComponent(() => import('./components/SettingsDialog.vue'))
const SpeedTestCard = defineAsyncComponent(() => import('./components/SpeedTestCard.vue'))
const WelcomeSetupDialog = defineAsyncComponent(() => import('./components/WelcomeSetupDialog.vue'))
const NewProjectDialog = defineAsyncComponent(() => import('./components/NewProjectDialog.vue'))
const ConnectionDialog = defineAsyncComponent(() => import('./components/ConnectionDialog.vue'))
const BusyDialog = defineAsyncComponent(() => import('./components/BusyDialog.vue'))
const AppSecretsDialog = defineAsyncComponent(() => import('./components/AppSecretsDialog.vue'))
const SELinuxDialog = defineAsyncComponent(() => import('./components/SELinuxDialog.vue'))
const BrowserDrawer = defineAsyncComponent(() => import('./components/BrowserDrawer.vue'))
const UpdateDialog = defineAsyncComponent(() => import('./components/UpdateDialog.vue'))
const OverviewView = defineAsyncComponent(() => import('./components/OverviewView.vue'))
const TunnelDrawer = defineAsyncComponent(() => import('./components/TunnelDrawer.vue'))
const CommandPalette = defineAsyncComponent(() => import('./components/CommandPalette.vue'))
const OVERVIEW_PATH = '__overview__'
const overviewOpen = computed(() => currentPath.value === OVERVIEW_PATH)
const tunnelOpen = tunnelDrawerOpen
const paletteOpen = ref(false)
const speedTestOpen = ref(false)
watch(speedTestDialog, (v) => { speedTestOpen.value = !!v }, { flush: 'sync' })
// 浏览器第一次打开后一直留着（关上抽屉网页还在，再打开接着用）
const browserUsed = ref(false)
watch(browserOpen, (v) => v && (browserUsed.value = true))
watch(browserRequest, (v) => v && (browserOpen.value = true))
const taskDrawerUsed = ref(false)
watch(drawerOpen, (v) => { if (v) taskDrawerUsed.value = true }, { immediate: true })
const terminalUsed = ref(false)
watch(() => terminals.length, (n) => { if (n > 0) terminalUsed.value = true }, { immediate: true })
// 「数据库」：同样第一次打开后留着（标签页、查询内容还在）；和浏览器同一个位置，打开一个就收起另一个
const DbDrawer = defineAsyncComponent(() => import('./components/db/DbDrawer.vue'))
const dbUsed = ref(false)
// 数据库抽屉按需加载，过期历史即使没有重新打开抽屉也要清理。
let historyTimer = 0
onMounted(() => {
  sweepQueryHistory()
  historyTimer = window.setInterval(sweepQueryHistory, 60000)
})
onBeforeUnmount(() => clearInterval(historyTimer))
watch(dbOpen, (v) => {
  if (!v) return
  dbUsed.value = true
  browserOpen.value = false
})
watch(browserOpen, (v) => v && (dbOpen.value = false))
watch(dbRequest, (v) => v && (dbOpen.value = true))

const settingsOpen = ref(false)
watch(settingsRequest, (t) => {
  if (t) settingsOpen.value = true
})
const onboardingOpen = ref<'first' | 'revisit' | false>(false)
watch(onboardingRequest, (v) => {
  if (!v) return
  onboardingRequest.value = false
  onboardingOpen.value = 'revisit'
})
const newOpen = ref(false)
/** 新建连接（null）/ 修改某个连接；undefined = 不显示 */
const connEdit = ref<Connection | null | undefined>(undefined)

/** 项目列表和保存的连接读完了：之前不显示「还没有项目」，免得启动时闪一下 */
const loaded = ref(false)
const startupError = ref('')
const navigationQuery = ref('')
const navigationSearch = ref<{ focus: () => void }>()
const asideScrolled = ref(false)
function onAsideScroll(e: Event) {
  const el = e.target as HTMLElement | null
  asideScrolled.value = (el?.scrollTop ?? 0) > 2
}
function focusNavigation(event: KeyboardEvent) {
  if (event.defaultPrevented) return
  if ((event.ctrlKey || event.metaKey) && !event.shiftKey && event.key.toLowerCase() === 'k' && paletteOpen.value) {
    event.preventDefault()
    paletteOpen.value = false
    return
  }
  if (event.target instanceof Element && event.target.closest('.el-dialog, .el-drawer')) return
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'k') {
    event.preventDefault()
    if (event.shiftKey) {
      listOpen.value = true
      nextTick(() => navigationSearch.value?.focus())
    } else {
      paletteOpen.value = true
    }
  }
}
onMounted(() => window.addEventListener('keydown', focusNavigation))
onBeforeUnmount(() => window.removeEventListener('keydown', focusNavigation))
const matchingProjects = computed(() => projects.value.filter((p) => `${p.name} ${p.path}`.toLowerCase().includes(navigationQuery.value.trim().toLowerCase())))
const matchingConnections = computed(() => connections.value.filter((c) => `${c.title} ${c.host} ${c.user}`.toLowerCase().includes(navigationQuery.value.trim().toLowerCase())))
const paletteItems = computed<PaletteItem[]>(() => {
  const items: PaletteItem[] = []
  if (hasDockPrompts.value && dockPrimaryPrompt.value) {
    items.push({
      id: 'act-restore-prompt',
      kind: 'action',
      title: `展开待处理弹窗：${dockPrimaryPrompt.value.title}`,
      subtitle: dockTotalCount.value > 1 ? `当前共有 ${dockTotalCount.value} 个已收起的确认或输入请求` : '恢复刚才暂时收起的确认或输入弹窗',
      keywords: 'mcp approval prompt secret confirm huifu zhankai daichuli',
      run: () => { restoreDockPrompt() },
    })
  }
  items.push(
    {
      id: 'act-overview',
      kind: 'action',
      title: '全局工作台总览',
      subtitle: '查看全部项目、连接、活跃隧道与任务',
      keywords: 'overview dashboard zonglan fleet',
      run: () => void selectProject(OVERVIEW_PATH),
    },
  )
  const speedTarget = currentConn.value
    ? { config: connPath.value, target: currentConn.value.name, title: currentConn.value.title }
    : current.value && activeSpeedTarget.value?.config === current.value.path
      ? activeSpeedTarget.value
      : null
  if (speedTarget) {
    items.push({
      id: 'act-speedtest',
      kind: 'action',
      title: `网络测速：${speedTarget.title || speedTarget.target}`,
      subtitle: '测试本机与当前服务器之间的延迟、单路/多路上传与下载速度',
      keywords: 'speedtest network bandwidth cesu wangsu Sudu',
      run: () => { speedTestDialog.value = speedTarget },
    })
  }
  items.push(
    {
      id: 'act-tunnels',
      kind: 'action',
      title: 'SSH 隧道管理',
      subtitle: '管理已保存的本地 (-L) / 反向 (-R) / SOCKS5 (-D) 端口映射规则与活跃隧道',
      keywords: 'tunnel forward socks proxy suidao',
      run: () => { openTunnelDrawer(null) },
    },
    {
      id: 'act-db',
      kind: 'action',
      title: '数据库客户端',
      subtitle: 'MySQL / PostgreSQL / Redis / MongoDB / SQLite',
      keywords: 'database sql redis mongo shujuku',
      run: () => { dbOpen.value = true },
    },
    {
      id: 'act-browser',
      kind: 'action',
      title: '内置浏览器',
      subtitle: '打开内置 Web 预览与管理台',
      keywords: 'browser web liulanqi',
      run: () => { browserOpen.value = true },
    },
    {
      id: 'act-tasks',
      kind: 'action',
      title: '任务列表',
      subtitle: running.value ? `${running.value} 个任务进行中` : '查看部署与后台任务记录',
      keywords: 'task job history renwu',
      run: () => { drawerOpen.value = true },
    },
    {
      id: 'act-new-project',
      kind: 'action',
      title: '新建项目…',
      subtitle: '引导创建 ferry.yaml 配置',
      keywords: 'new project create xinjian',
      run: () => { newOpen.value = true },
    },
    {
      id: 'act-new-conn',
      kind: 'action',
      title: '新建 SSH 连接…',
      subtitle: '添加独立服务器终端与文件连接',
      keywords: 'new connection ssh server lianjie',
      run: () => { connEdit.value = null },
    },
    {
      id: 'act-settings',
      kind: 'action',
      title: '设置',
      subtitle: '界面主题、凭据、AI 模型、告警通知与关于',
      keywords: 'settings preferences shezhi',
      run: () => { settingsOpen.value = true },
    },
  )
  for (const p of projects.value) {
    items.push({
      id: 'proj:' + p.path,
      kind: 'project',
      title: p.name,
      subtitle: p.path,
      keywords: folderOf(p.path),
      run: () => void selectProject(p.path),
    })
  }
  for (const c of connections.value) {
    items.push({
      id: 'conn:' + c.name,
      kind: 'connection',
      title: c.title,
      subtitle: `${c.user}@${c.host}:${c.port}`,
      keywords: c.name,
      run: () => void selectProject(CONN_PREFIX + c.name),
    })
  }
  return items
})

async function initialize() {
  loaded.value = false
  startupError.value = ''
  let connectionsLoadedOk = true
  try {
    await Promise.all([
      loadProjects(),
      loadConnections().catch((e) => {
        connectionsLoadedOk = false
        ElMessage.warning({ message: `读取保存的连接失败：${(e as Error).message}`, duration: 6000 })
      }),
    ])
    // 兜底修复历史上可能落盘的无效 currentPath（如已移除项目路径或误写入的 connections.yaml），避免重启后卡在空白欢迎页
    const cur = currentPath.value
    const validProject = projects.value.some((p) => p.path === cur)
    const validConn = cur.startsWith(CONN_PREFIX) && (!connectionsLoadedOk || connections.value.some((c) => CONN_PREFIX + c.name === cur))
    if (cur && cur !== OVERVIEW_PATH && !validProject && !validConn) {
      const fallback = projects.value[0]?.path || (connections.value[0] ? CONN_PREFIX + connections.value[0].name : '')
      await selectProject(fallback).catch(() => { currentPath.value = fallback })
    }
  } catch (e) {
    startupError.value = (e as Error).message
  } finally {
    loaded.value = true
  }
  void initTunnels()
  // 以前的任务（重启后还能看到）
  loadTaskHistory(true).catch((e) => ElMessage.warning({ message: `读取任务记录失败：${(e as Error).message}`, duration: 6000 }))
}
onMounted(async () => {
  void loadProjectView().catch(() => {})
  await initialize()
  if (!startupError.value && settingsInfo.value?.firstRun === true && !appSettings.value?.ui.onboardingDone && !projects.value.length && !connections.value.length) {
    onboardingOpen.value = 'first'
  }
  startAutoCheck() // GitHub 上有新版本时提示（设置 → 关于 →「自动检查更新」）
  if (isTauri) {
    // 有任务进行中时关闭窗口先确认（设置 → 界面）
    await getCurrentWindow().onCloseRequested(async (e) => {
      if (appSettings.value?.ui.confirmClose === false) return
      const nt = [...terminals, ...pageTerminals].filter(t => t.state === 'open').length
      const message = closeWarning(tasks, activeFileJobs(), nt)
      if (!message) return
      const ok = await ask(message, { title: 'Ferry', kind: 'warning' })
      if (!ok) e.preventDefault()
    })
  }
})

const current = computed(() => projects.value.find((p) => p.path === currentPath.value))
const coverageNow = useCoverageClock(projectSummary)
const currentCoverage = computed(() => {
  const s = current.value && projectSummary[current.value.path]
  return s && complete(s, coverageNow.value) ? s : undefined
})
watch(currentPath, () => {
  void nextTick(notifyLayoutChanged)
})
/** 选中的是「新建连接」保存的服务器 */
const currentConn = computed(() =>
  currentPath.value.startsWith(CONN_PREFIX) ? connections.value.find((c) => CONN_PREFIX + c.name === currentPath.value) : undefined,
)
// 防止缺少 config 或 target 的请求停留在 queuedRequest 队首被 v-if 静默隐藏，永久死锁后续所有认证/SELinux 弹窗
watch(
  [trustRequest, current],
  ([req, cur]) => {
    if (!req) return
    const cfg = req.config || cur?.path || ''
    if (!cfg || !req.target) {
      ElMessage.warning('无法确定主机公钥核对所属的服务器配置，请先在对应项目、连接或数据库设置中检查后再试')
      trustRequest.value = null
    }
  },
  { immediate: true },
)
watch(
  [selinuxRequest, current],
  ([req, cur]) => {
    if (!req) return
    const cfg = req.config || cur?.path || ''
    if (!cfg || !req.target) {
      ElMessage.warning('无法确定 SELinux 处理所属的服务器配置，请先打开对应项目或连接后再试')
      selinuxRequest.value = null
    }
  },
  { immediate: true },
)
const running = computed(() => tasks.filter((t) => t.status === 'running').length)

// 项目列表可以收起，只留最左边的图标栏（记在本机）
const RAIL = 56
const LIST = 230
const listOpen = ref(uiPref('listOpen') !== '0')
watch(listOpen, (v) => setUiPref('listOpen', v ? '1' : '0'))
// 终端面板等按左边栏的宽度定位
const sideWidth = computed(() => RAIL + (listOpen.value ? LIST : 0))

// 项目列表：每个项目一个带颜色的首字母方块，颜色按名字固定，好区分
const AVATAR_COLORS = ['#4f46e5', '#0891b2', '#059669', '#d97706', '#db2777', '#7c3aed', '#2563eb', '#dc2626']
// 记录了主机公钥：页面重新读取；是任务碰到的，接着执行那个任务（关窗口会清掉 trustRequest，先取出来）
function onTrusted() {
  if (trustRequest.value) completeRequest(trustRequest.value)
  const retry = trustRequest.value?.retry
  trustedTick.value++
  retry?.()
}
function onSecretDone() {
  const request = secretRequest.value
  if (!request) return
  completeRequest(request)
  request.retry()
}
function onAppSecretsDone() {
  const request = appSecretsRequest.value
  if (!request) return
  completeRequest(request)
  request.retry()
}
function onBusyRetry() {
  const request = busyRequest.value
  if (!request) return
  completeRequest(request)
  request.retry()
}
function onSELinuxUpdated(request: SELinuxRequest | null, st: SELinuxStatus) {
  if (request) {
    completeRequest(request)
    request.onUpdated?.(st)
  }
  selinuxTick.value++
}
function onSELinuxRetry(request: SELinuxRequest | null) {
  if (!request) return
  completeRequest(request)
  request.retry?.()
}
function onSELinuxEditRetry(request: SELinuxRequest | null) {
  if (!request) return
  completeRequest(request)
  request.editRetry?.()
}

function avatarStyle(name: string) {
  let h = 0
  for (const ch of name) h = (h * 31 + ch.charCodeAt(0)) >>> 0
  return { background: AVATAR_COLORS[h % AVATAR_COLORS.length] }
}
const initial = (name: string) => (name.trim()[0] ?? '?').toUpperCase()
// 第二行：还没读过状态时显示配置文件所在的文件夹
const folderOf = (path: string) => path.split(/[\\/]/).slice(-2, -1)[0] ?? ''

function onAdd(c: string) {
  if (c === 'new') newOpen.value = true
  else if (c === 'conn') connEdit.value = null
  else add()
}

async function add() {
  const path = await pickConfig()
  if (!path) return
  try {
    const info = await call<Inspect>(['inspect', '-c', path])
    await addProject({ path, name: info.project })
    if (info.problems?.length) localRequest.value = path // 这台电脑上缺私钥、源码目录：打开本机设置
  } catch (e) {
    // 配置有错误也允许添加，进入项目后可以在配置编辑器里修改
    await addProject({ path, name: path.split(/[\\/]/).slice(-2, -1)[0] ?? path })
    ElMessage.warning({ message: `配置有问题：${(e as Error).message}`, duration: 6000 })
  }
}

async function removeConn(c: Connection) {
  try {
    await ElMessageBox.confirm(`从列表里删除 ${c.title}（${c.user}@${c.host}）？记住的密码不会删除。`, '删除连接', { type: 'warning', confirmButtonText: '删除' })
  } catch {
    return
  }
  try {
    await call(['connection', 'remove', c.name])
    // 后台保留着的这个连接的页面关掉终端；再建同名的连接时是新的页面
    connGen[c.name] = (connGen[c.name] ?? 0) + 1
    resetAutoStartForServer(connPath.value, c.name)
    await loadConnections()
    void refreshSavedTunnels(true).catch(() => {})
    if (currentPath.value === CONN_PREFIX + c.name) await selectProject(projects.value[0]?.path ?? '')
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

// 连接的状态：有终端连着时头像右下角显示绿点，正在连接时显示橙点
const connState = computed(() => {
  const out: Record<string, { open: number; connecting: number }> = {}
  for (const t of pageTerminals) {
    if (t.config !== connPath.value || t.state === 'closed') continue
    const s = (out[t.target] ??= { open: 0, connecting: 0 })
    if (t.state === 'open') s.open++
    else s.connecting++
  }
  return out
})

function connTip(c: Connection) {
  return formatConnectionTip(c, connState.value[c.name])
}

// 列表每一行的操作收在「⋯」菜单里（右键也能打开）：选项目时不会误点到删除
// 覆盖 Element Plus 默认 fallback-placements: ['bottom', 'top']，窄高屏底部项向上翻转时仍与「⋯」右对齐（top-end）
const END_DROPDOWN_POPPER_OPTIONS = {
  modifiers: [{ name: 'flip', options: { fallbackPlacements: ['top-end', 'bottom-start', 'top-start'] } }],
}
const menus = new Map<string, { handleOpen: () => void }>()
const menuOpen = ref('')
function setMenu(key: string, el: unknown) {
  if (el) menus.set(key, el as { handleOpen: () => void })
  else menus.delete(key)
}
function openMenu(key: string) {
  menus.get(key)?.handleOpen()
}

async function remove(path: string) {
  try {
    await ElMessageBox.confirm('只是从列表中移除，不会删除配置文件。', '移除项目', { type: 'warning' })
  } catch {
    return
  }
  await removeProject(path)
}

// 移动配置文件：本机设置、部署历史、构建日志是按它的位置记的，由 ferry move-config 一起搬过去
async function moveConfig(path: string) {
  if (tasks.some((t) => t.status === 'running' && t.config === path)) {
    ElMessage.warning('这个项目还有任务在进行，等它们做完再移动')
    return
  }
  const to = await pickSaveFile('把 ferry.yaml 移到哪里', path, 'Ferry 配置', ['yaml', 'yml'])
  if (!to || to === path) return
  let force = false
  for (;;) {
    try {
      const r = await call<{ to: string; dataDir?: string }>(['move-config', to, '-c', path, ...(force ? ['--force'] : [])])
      await relocateProject(path, r.to)
      void refreshSavedTunnels(true).catch(() => {})
      ElMessage.success(r.dataDir ? `已移到 ${r.to}，本机设置、部署历史、构建日志都跟着搬过去了` : `已移到 ${r.to}`)
      return
    } catch (e) {
      const msg = (e as Error).message
      if (force || !(e instanceof FerryError) || !msg.includes('--force')) {
        ElMessageBox.alert(msg, '移动配置文件失败', { type: 'error', customStyle: { whiteSpace: 'pre-line' } })
        return
      }
      try {
        const text = msg.replace(/\n先把它们改成绝对路径再移动.*$/s, '\n建议先把它们改成绝对路径再移动；照样移动的话，移过去以后要自己改。')
        await ElMessageBox.confirm(text, '有按所在文件夹写的路径', {
          type: 'warning',
          confirmButtonText: '照样移动',
          cancelButtonText: '先不移动',
          customStyle: { whiteSpace: 'pre-line' },
        })
      } catch {
        return
      }
      force = true
    }
  }
}
</script>

<template>
  <div class="app-frame" :style="{ '--ferry-side': sideWidth + 'px' }">
    <WindowTitlebar v-if="isTauri" />
    <el-container class="shell">
    <!-- 最左边的图标栏：收起 / 展开项目列表、添加、数据库、浏览器、任务、设置 -->
    <nav class="rail" :data-tauri-drag-region="isTauri && !isMac ? '' : undefined" aria-label="主导航">
      <FerryLogo class="logo" />
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" content="全局总览" placement="right">
        <button class="rail-btn" :class="{ on: overviewOpen }" aria-label="全局总览" @click="selectProject(OVERVIEW_PATH)">
          <el-icon :size="18"><Odometer /></el-icon>
        </button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" :content="listOpen ? '收起项目列表' : '展开项目列表'" placement="right">
        <button class="rail-btn" :class="{ on: listOpen }" :aria-label="listOpen ? '收起项目列表' : '展开项目列表'" @click="listOpen = !listOpen">
          <el-icon :size="18"><Fold v-if="listOpen" /><Expand v-else /></el-icon>
        </button>
      </el-tooltip>
      <el-dropdown trigger="click" placement="right-start" @command="onAdd">
        <button class="rail-btn" aria-label="添加" title="新建项目、添加已有的 ferry.yaml 或新建连接">
          <el-icon :size="18"><Plus /></el-icon>
        </button>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="new">新建项目…</el-dropdown-item>
            <el-dropdown-item command="add">添加已有的 ferry.yaml</el-dropdown-item>
            <el-dropdown-item command="conn" divided>新建连接（终端、文件）…</el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
      <span class="rail-gap" :data-tauri-drag-region="isTauri && !isMac ? '' : undefined" />
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" :content="runningTunnelCount ? `SSH 隧道：${runningTunnelCount} 条运行中` : 'SSH 隧道'" placement="right">
        <button class="rail-btn" :class="{ on: tunnelOpen }" aria-label="SSH 隧道" @click="tunnelOpen ? (tunnelOpen = false) : openTunnelDrawer(null)">
          <el-badge :value="runningTunnelCount" :hidden="runningTunnelCount === 0" type="success" class="rail-badge">
            <el-icon :size="18"><Share /></el-icon>
          </el-badge>
        </button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" content="数据库" placement="right">
        <button class="rail-btn" :class="{ on: dbOpen }" aria-label="数据库" @click="dbOpen = !dbOpen">
          <el-icon :size="18"><Coin /></el-icon>
        </button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" content="浏览器" placement="right">
        <button class="rail-btn" :class="{ on: browserOpen }" aria-label="浏览器" @click="browserOpen = !browserOpen">
          <el-icon :size="18"><Compass /></el-icon>
        </button>
      </el-tooltip>
      <el-tooltip
        v-if="hasDockPrompts && dockPrimaryPrompt"
        :show-after="HOVER_DELAY"
        :trigger-keys="[]"
        :content="`待处理（${dockTotalCount}）：${dockPrimaryPrompt.title}，点击展开`"
        placement="right"
      >
        <button
          class="rail-btn rail-pending"
          :class="{ danger: dockHasDanger }"
          aria-label="展开已收起的待处理弹窗"
          @click="restoreDockPrompt()"
        >
          <el-badge :value="dockTotalCount" :type="dockHasDanger ? 'danger' : 'warning'" class="rail-badge">
            <el-icon :size="18"><Bell /></el-icon>
          </el-badge>
        </button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" :content="running ? `任务：${running} 个进行中` : '任务'" placement="right">
        <button class="rail-btn" aria-label="任务" @click="drawerOpen = true">
          <el-badge :value="running" :hidden="running === 0" type="primary" class="rail-badge">
            <el-icon :size="18"><List /></el-icon>
          </el-badge>
        </button>
      </el-tooltip>
      <el-tooltip v-if="updater.info?.newer || updater.mismatch" :show-after="HOVER_DELAY" :trigger-keys="[]" :content="updater.info?.newer ? `有新版本 ${updater.info.latest}，点这里更新` : '组件版本不一致，点这里修复更新'" placement="right">
        <button class="rail-btn rail-update" :aria-label="updater.info?.newer ? '有新版本' : '修复更新'" @click="openUpdateDialog">
          <el-badge is-dot class="rail-badge">
            <el-icon :size="18"><Download /></el-icon>
          </el-badge>
        </button>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" content="设置" placement="right">
        <button class="rail-btn" aria-label="设置" @click="settingsOpen = true">
          <el-icon :size="18"><Setting /></el-icon>
        </button>
      </el-tooltip>
    </nav>
    <aside v-show="listOpen" class="aside">
      <div class="aside-head" :class="{ scrolled: asideScrolled }" :data-tauri-drag-region="isTauri && !isMac ? '' : undefined">
        <ProjectScene
          v-if="listOpen"
          :identity="current?.path ?? currentConn?.name ?? ''"
          :name="current?.name ?? currentConn?.title ?? ''"
          :mode="current ? 'project' : currentConn ? 'connection' : 'welcome'"
          :traits="current ? projectTraits[current.path] : undefined"
          :summary="currentCoverage"
          :connected="!!(currentConn && connState[currentConn.name]?.open)"
          :running="running"
          @open-tasks="drawerOpen = true"
        />
        <div class="navigation-search"><el-input ref="navigationSearch" v-model="navigationQuery" :prefix-icon="Search" placeholder="搜索项目或连接" clearable size="small" aria-label="搜索项目或连接" title="Ctrl / ⌘ + K 快速定位" /></div>
      </div>
      <div class="aside-scroll" :data-tauri-drag-region="isTauri && !isMac ? '' : undefined" @scroll.passive="onAsideScroll">
      <div class="aside-title"><span>项目</span></div>
      <el-empty v-if="loaded && !startupError && projects.length === 0 && connections.length === 0" description="点最左边的 + 新建项目、添加已有的 ferry.yaml，或新建连接" :image-size="60" />
      <ul class="projects">
        <li
          v-for="p in matchingProjects"
          :key="p.path"
          :class="{ active: p.path === currentPath }"
          @contextmenu.prevent="openMenu(p.path)"
        >
          <button
            type="button"
            class="prow-btn"
            :aria-current="p.path === currentPath ? 'page' : undefined"
            @click="selectProject(p.path)"
          >
            <span class="pavatar" :style="avatarStyle(p.name)" aria-hidden="true">{{ initial(p.name) }}</span>
            <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" :content="projectSummary[p.path] ? p.path + ' · ' + coverageLabel(projectSummary[p.path], coverageNow) : p.path" placement="right">
              <span class="ptext">
                <span class="pname">{{ p.name }}</span>
                <span class="psub">{{ projectSummary[p.path] ? coverageLabel(projectSummary[p.path], coverageNow) : folderOf(p.path) }}</span>
              </span>
            </el-tooltip>
          </button>
          <el-dropdown
            :ref="(el: unknown) => setMenu(p.path, el)"
            trigger="click"
            placement="bottom-end"
            :popper-options="END_DROPDOWN_POPPER_OPTIONS"
            class="pmore"
            :class="{ open: menuOpen === p.path }"
            @visible-change="(v: boolean) => (menuOpen = v ? p.path : menuOpen === p.path ? '' : menuOpen)"
            @command="(c: string) => (c === 'move' ? moveConfig(p.path) : remove(p.path))"
          >
            <el-button :icon="MoreFilled" text size="small" :aria-label="`${p.name} 更多操作`" @click.stop />
            <template #dropdown>
              <el-dropdown-menu>
                <el-dropdown-item command="move" :icon="FolderOpened">移动配置文件…</el-dropdown-item>
                <el-dropdown-item command="remove" :icon="Delete" divided class="danger-item">从列表移除</el-dropdown-item>
              </el-dropdown-menu>
            </template>
          </el-dropdown>
        </li>
      </ul>
      <template v-if="connections.length">
        <div class="aside-title sub"><span>连接</span></div>
        <ul class="projects">
          <li
            v-for="c in matchingConnections"
            :key="CONN_PREFIX + c.name"
            :class="{ active: CONN_PREFIX + c.name === currentPath }"
            @contextmenu.prevent="openMenu(CONN_PREFIX + c.name)"
          >
            <button
              type="button"
              class="prow-btn"
              :aria-current="CONN_PREFIX + c.name === currentPath ? 'page' : undefined"
              @click="selectProject(CONN_PREFIX + c.name)"
            >
              <span class="pavatar conn" aria-hidden="true">
                <el-icon><Monitor /></el-icon>
                <span v-if="connState[c.name]" class="cdot" :class="connState[c.name].open ? 'on' : 'connecting'" />
              </span>
              <el-tooltip :show-after="HOVER_DELAY" :trigger-keys="[]" placement="right">
                <template #content>
                  <div class="conn-tip">
                    <div class="conn-tip-title">{{ connTip(c).title }}</div>
                    <div class="conn-tip-meta">{{ connTip(c).detail }}</div>
                  </div>
                </template>
                <span class="ptext">
                  <span class="pname">{{ c.title }}</span>
                  <span class="psub mono">{{ c.user }}@{{ c.host }}</span>
                </span>
              </el-tooltip>
            </button>
            <el-dropdown
              :ref="(el: unknown) => setMenu(CONN_PREFIX + c.name, el)"
              trigger="click"
              placement="bottom-end"
              :popper-options="END_DROPDOWN_POPPER_OPTIONS"
              class="pmore"
              :class="{ open: menuOpen === CONN_PREFIX + c.name }"
              @visible-change="(v: boolean) => (menuOpen = v ? CONN_PREFIX + c.name : menuOpen === CONN_PREFIX + c.name ? '' : menuOpen)"
              @command="(cmd: string) => (cmd === 'tunnels' ? openTunnelDrawer({ config: connPath, target: c.name, title: c.title }) : cmd === 'speedtest' ? (speedTestDialog = { config: connPath, target: c.name, title: c.title }) : cmd === 'edit' ? (connEdit = c) : cmd === 'hangup' ? (resetAutoStartForServer(connPath, c.name), hangupConnection(c.name, c.title)) : removeConn(c))"
            >
              <el-button :icon="MoreFilled" text size="small" :aria-label="`${c.title} 更多操作`" @click.stop />
              <template #dropdown>
                <el-dropdown-menu>
                  <el-dropdown-item command="tunnels" :icon="Share">SSH 隧道…</el-dropdown-item>
                  <el-dropdown-item command="speedtest" :icon="Odometer">网络测速…</el-dropdown-item>
                  <el-dropdown-item v-if="connState[c.name]" command="hangup" :icon="SwitchButton">断开连接</el-dropdown-item>
                  <el-dropdown-item command="edit" :icon="EditPen">修改连接…</el-dropdown-item>
                  <el-dropdown-item command="remove" :icon="Delete" divided class="danger-item">删除连接</el-dropdown-item>
                </el-dropdown-menu>
              </template>
            </el-dropdown>
          </li>
        </ul>
      </template>
      <p v-if="navigationQuery && !matchingProjects.length && !matchingConnections.length" class="nav-empty">没有找到匹配的项目或连接</p>
      </div>
    </aside>
    <div class="workspace-col">
      <div v-if="isTauri && !isMac" class="workspace-top-pad" aria-hidden="true" />
      <el-main class="main" :style="terminalShown && terminals.length ? { paddingBottom: `min(${terminalHeight + 16}px, max(0px, calc(100dvh - var(--ferry-titlebar-h, 0px) - 160px)))` } : {}">
      <!-- 切换项目时保留各项目页（状态、所选目标），切回来不用从头加载 -->
      <!-- 连接页也保留：切到别的项目再切回来，终端还连着 -->
      <KeepAlive :max="10">
        <ProjectView v-if="current && !startupError" :key="current.path" :project="current" class="ferry-view-enter" />
        <ConnectionView
          v-else-if="currentConn && !startupError"
          :key="`${CONN_PREFIX}${currentConn.name}#${connGen[currentConn.name] ?? 0}`"
          :conn="currentConn"
          :config="connPath"
          class="ferry-view-enter"
          @edit="connEdit = currentConn"
          @remove="removeConn(currentConn)"
        />
      </KeepAlive>
      <OverviewView
        v-if="overviewOpen && !startupError"
        class="ferry-view-enter"
        :tunnel-open="tunnelOpen"
        @open-tunnels="openTunnelDrawer(null)"
        @open-palette="paletteOpen = true"
        @new-project="newOpen = true"
        @add-project="add"
        @new-conn="connEdit = null"
      />
      <el-alert v-if="startupError" type="error" :closable="false" show-icon title="工作台加载失败" class="startup-error"><p>{{ startupError }}</p><el-button type="primary" size="small" @click="initialize">重新加载工作台</el-button></el-alert>
      <div v-else-if="loaded && !current && !currentConn && !overviewOpen" class="welcome ferry-view-enter">
        <span class="welcome-kicker">FERRY WORKSPACE</span>
        <h1>从代码，到稳定运行。</h1>
        <p>连接服务器，部署应用，让每一次上线都有迹可循。</p>
        <div class="welcome-actions"><el-button type="primary" :icon="Plus" @click="newOpen = true">新建项目</el-button><el-button :icon="FolderOpened" @click="add">添加已有项目</el-button><el-button @click="connEdit = null">连接服务器</el-button></div>
        <div class="welcome-features"><span><b>01</b> 自动识别应用</span><span><b>02</b> 部署前检查</span><span><b>03</b> 失败自动回滚</span></div>
      </div>
      </el-main>
    </div>
    <TaskDrawer v-if="taskDrawerUsed" />
    <TunnelDrawer v-model="tunnelOpen" />
    <CommandPalette v-model="paletteOpen" :items="paletteItems" />
    <el-dialog
      v-model="speedTestOpen"
      :title="speedTestDialog ? `网络测速：${speedTestDialog.title || speedTestDialog.target}` : '网络测速'"
      width="min(520px, 92vw)"
      append-to-body
      @closed="!speedTestOpen && (speedTestDialog = null)"
    >
      <SpeedTestCard
        v-if="speedTestDialog"
        :config="speedTestDialog.config"
        :target="speedTestDialog.target"
        compact
      />
    </el-dialog>
    <BrowserDrawer v-if="browserUsed" :side="sideWidth" />
    <DbDrawer v-if="dbUsed" :side="sideWidth" />
    <TerminalHost v-if="terminalUsed" />
    <McpApprovals />
    <ContinueDialog />
    <PendingPromptDock />
    <SettingsDialog v-if="settingsOpen" @close="settingsOpen = false" />
    <WelcomeSetupDialog v-if="onboardingOpen" :revisit="onboardingOpen === 'revisit'" @close="onboardingOpen = false" />
    <UpdateDialog v-if="updater.dialog" />
    <NewProjectDialog v-if="newOpen" @close="newOpen = false" />
    <TrustDialog
      v-if="trustRequest && trustRequest.target && (trustRequest.config || current)"
      :key="requestKey(trustRequest)"
      :config="trustRequest.config || current!.path"
      :target="trustRequest.target"
      :retrying="!!trustRequest.retry"
      @close="trustRequest = null"
      @trusted="onTrusted"
    />
    <ConnectionDialog v-if="connEdit !== undefined" :conn="connEdit ?? undefined" @close="connEdit = undefined" />
    <BusyDialog
      v-if="busyRequest"
      :key="requestKey(busyRequest)"
      :config="busyRequest.config"
      :target="busyRequest.target"
      :items="busyRequest.items"
      @retry="onBusyRetry"
      @close="busyRequest = null"
    />
    <SecretDialog
      v-if="secretRequest"
      :key="requestKey(secretRequest)"
      :detail="secretRequest.detail"
      :config="secretRequest.config"
      @done="onSecretDone"
      @close="secretRequest = null"
    />
    <AppSecretsDialog v-if="appSecretsRequest" :key="requestKey(appSecretsRequest)"
      :config="appSecretsRequest.config" :target="appSecretsRequest.target" :apps="appSecretsRequest.apps"
      can-retry @retry="onAppSecretsDone" @close="appSecretsRequest = null" />
    <SELinuxDialog
      v-if="selinuxRequest && selinuxRequest.target && (selinuxRequest.config || current)"
      :key="requestKey(selinuxRequest)"
      :request="selinuxRequest"
      :config="selinuxRequest.config || current!.path"
      :target="selinuxRequest.target"
      :block="selinuxRequest.block"
      :status="selinuxRequest.status"
      :retry="selinuxRequest.retry"
      :edit-retry="selinuxRequest.editRetry"
      @updated="(st, req) => onSELinuxUpdated(req ?? selinuxRequest, st)"
      @retry="(req) => onSELinuxRetry(req ?? selinuxRequest)"
      @edit-retry="(req) => onSELinuxEditRetry(req ?? selinuxRequest)"
      @close="selinuxRequest = null"
    />
    </el-container>
  </div>
</template>

<style scoped>
.startup-error { max-width: 740px; margin: 24px auto; }
.startup-error p { white-space: pre-wrap; overflow-wrap: anywhere; }
.navigation-search { padding: 0 12px 10px; }
.nav-empty { padding: 12px 16px; font-size: 12px; color: var(--el-text-color-secondary); }
.welcome { display: flex; flex-direction: column; align-items: flex-start; justify-content: center; max-width: 820px; min-height: 70vh; margin: auto; padding: 24px; box-sizing: border-box; }
.welcome-kicker { color: var(--el-color-primary); font-size: 11px; font-weight: 600; letter-spacing: 3px; }
.welcome h1 { font-size: clamp(30px, 3.2vw, 48px); letter-spacing: -1.6px; margin: 20px 0 12px; }
.welcome p { color: var(--el-text-color-secondary); line-height: 1.8; }
.welcome-actions { display: flex; gap: 10px; flex-wrap: wrap; margin-top: 20px; }
.welcome-actions .el-button { margin-left: 0; }
.welcome-features { display: flex; flex-wrap: wrap; gap: 28px; margin-top: 60px; color: var(--el-text-color-secondary); font-size: 12px; }
.welcome-features b { color: var(--el-color-primary); margin-right: 8px; font-family: monospace; }
.app-frame {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.shell {
  flex: 1;
  min-height: 0;
}
.workspace-col {
  flex: 1;
  min-width: 0;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.workspace-top-pad {
  flex: none;
  height: var(--ferry-titlebar-h, 28px);
}
:global(html.ferry-custom-titlebar:not(.ferry-titlebar-mac)) .main {
  padding-top: 4px;
}
.rail {
  width: 56px;
  flex-shrink: 0;
  background: var(--ferry-rail-bg);
  border-right: 1px solid var(--ferry-rail-border);
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  padding: 12px 0;
  box-sizing: border-box;
}
.logo {
  width: 38px;
  height: 38px;
  margin-bottom: 10px;
}
.rail-btn {
  width: 40px;
  height: 40px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--ferry-rail-icon);
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
}
.rail-btn:hover,
.rail-btn.on {
  background: var(--ferry-rail-hover);
  color: var(--ferry-rail-icon-on);
}
.rail-btn:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: 1px;
}
.rail-update {
  color: var(--el-color-primary);
}
.rail-pending {
  color: var(--el-color-warning-dark-2, var(--el-color-warning));
}
.rail-pending.danger {
  color: var(--el-color-danger);
}
.rail-gap {
  flex: 1;
}
.rail-badge :deep(.el-badge__content) {
  transform: translate(60%, -40%) scale(0.85);
}
.aside {
  width: 230px;
  flex-shrink: 0;
  box-sizing: border-box;
  background: var(--el-fill-color-extra-light);
  border-right: 1px solid var(--el-border-color-lighter);
  display: flex;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
}
.aside-head {
  flex-shrink: 0;
  padding: 12px 10px 0;
  border-bottom: 1px solid transparent;
  transition: border-color 160ms ease;
}
.aside-head.scrolled {
  border-bottom-color: var(--el-border-color-lighter);
}
.aside-scroll {
  flex: 1;
  min-height: 0;
  overflow-x: hidden;
  overflow-y: auto;
  padding: 6px 10px 16px;
}
.aside-scroll::-webkit-scrollbar-track {
  margin-block: 4px;
}
.aside-title {
  display: flex;
  align-items: center;
  justify-content: space-between;
  min-height: 28px;
  padding: 0 4px 6px 8px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.aside-title.sub {
  padding-top: 14px;
}
.projects {
  list-style: none;
  margin: 0;
  padding: 0;
}
/* 每一项像一张小卡片：带颜色的首字母、名字和第二行说明，之间留空 */
.projects {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.projects li {
  display: flex;
  align-items: center;
  gap: 2px;
  padding: 0 6px 0 0;
  border: 1px solid transparent;
  border-radius: 8px;
}
.prow-btn {
  flex: 1;
  min-width: 0;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 7px 4px 7px 8px;
  border: 0;
  border-radius: 7px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.prow-btn:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: -1px;
}
.projects li:hover {
  background: var(--el-fill-color-light);
}
.projects li.active {
  background: var(--el-color-primary-light-9);
  border-color: var(--el-color-primary-light-7);
}
.pavatar {
  width: 28px;
  height: 28px;
  flex-shrink: 0;
  border-radius: 7px;
  display: flex;
  align-items: center;
  justify-content: center;
  color: #fff;
  font-size: 13px;
  font-weight: 600;
}
.pavatar.conn {
  position: relative;
  background: var(--el-fill-color-darker);
  color: var(--el-text-color-regular);
  font-size: 15px;
}
.ptext {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 1px;
}
.pname {
  font-size: 13.5px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.projects li.active .pname {
  color: var(--el-color-primary);
  font-weight: 600;
}
.psub {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.psub.mono {
  font-size: 11px;
}
.cdot {
  position: absolute;
  right: -2px;
  bottom: -2px;
  width: 9px;
  height: 9px;
  border-radius: 50%;
  border: 2px solid var(--el-bg-color);
}
.cdot.on {
  background: var(--el-color-success);
}
.cdot.connecting {
  background: var(--el-color-warning);
  animation: cdot-blink 1s ease-in-out infinite;
}
@keyframes cdot-blink {
  50% {
    opacity: 0.35;
  }
}
/* 「⋯」只在鼠标移上来、焦点进入或菜单打开时显示；使用 opacity 避免 visibility:hidden 阻断 Shift+Tab 键盘焦点 */
.pmore {
  opacity: 0;
  flex-shrink: 0;
  transition: opacity 0.12s ease;
}
.projects li:hover .pmore,
.projects li:focus-within .pmore,
.pmore:focus-visible,
.pmore.open {
  opacity: 1;
}
:global(.danger-item) {
  color: var(--el-color-danger) !important;
}
.conn-tip {
  max-width: 360px;
  line-height: 1.5;
}
.conn-tip-title {
  font-weight: 600;
  overflow-wrap: anywhere;
}
.conn-tip-meta {
  margin-top: 2px;
  opacity: 0.78;
  overflow-wrap: anywhere;
}
.main {
  min-width: 0;
  padding: 16px 20px;
  overflow: auto;
  scrollbar-gutter: stable;
}
</style>

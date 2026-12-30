<script setup lang="ts">
import { computed, defineAsyncComponent, nextTick, onActivated, onBeforeUnmount, onDeactivated, onMounted, ref, watch } from 'vue'
import {
  Connection as ConnectionIcon,
  CopyDocument,
  FolderOpened,
  Grid,
  List,
  Menu,
  Monitor,
  Odometer,
  Plus,
  Refresh,
  RefreshRight,
  Search,
} from '@element-plus/icons-vue'
import { ElMessage } from 'element-plus'
import * as ferryApi from '../ferry'
import type { AppStatus, Connection, ForwardInfo, Inspect } from '../ferry'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
const { call } = ferryApi
import { beginSample, configureCoverage, forgetCoverage, expired, complete, detected, authorizedTargets } from '../projectCoverage'
import { taskBadge } from '../taskPolicy'
import { useCascade } from '../cascade'
import {
  addTerminal,
  CONN_PREFIX,
  connections,
  connectionsPath,
  drawerOpen,
  loadConnections,
  loadTaskHistory,
  pageTerminals,
  projectSummary,
  projectTraits,
  projects,
  selectedTaskId,
  selectProject,
  setUiPref,
  tasks,
  terminals,
  terminalShown,
  uiPref,
  type Task,
} from '../state'
import { speedTestDialog } from '../speedtest'
import {
  formatSavedRuleRoute,
  formatSavedRuleTitle,
  isTunnelLive,
  matchActiveTunnel,
  savedTunnels,
  startSavedTunnel,
  tunnelBusyIds,
  tunnelKindLabel,
} from '../tunnels'
import { useTaskList } from '../taskList'
import { HOVER_DELAY } from '../ui'
import {
  aggregateStackTypes,
  computeProjectHealth,
  filterOverviewConnections,
  folderOfPath,
  formatDurationMs,
  formatRelativeTime,
  formatSshCommand,
  latestTaskByProject,
  matchProjectForTask,
  parseTaskDisplay,
  projectAvatarColor,
  projectInitial,
  type ConnFilterMode,
  type ConnLiveState,
} from '../overview'

const FilesDrawer = defineAsyncComponent(() => import('./FilesDrawer.vue'))

const props = defineProps<{
  tunnelOpen?: boolean
}>()

const emit = defineEmits<{
  openTunnels: []
  openPalette: []
  newProject: []
  addProject: []
  newConn: []
}>()

const tunnels = ref<ForwardInfo[]>([])
const loadingTunnels = ref(false)
const tunnelError = ref('')
const tunnelLoaded = ref(false)
const refreshing = ref(false)
const connQuery = ref('')
const connFilter = ref<ConnFilterMode>('all')
const connView = ref<'table' | 'grid'>(uiPref('overview.connView') === 'grid' ? 'grid' : 'table')
const now = ref(Date.now())

const {
  statusFilter: taskFilter,
  filteredTasks,
  visibleTasks,
  hasMore: hasMoreTasks,
  loadMore: loadMoreTasks,
} = useTaskList(tasks)
const taskListRef = ref<HTMLElement>()
let taskListResize: ResizeObserver | undefined
let fillingTasks = false

const filesOpen = ref(false)
const filesTarget = ref<{ target: string; title: string } | null>(null)
const projectsSecRef = ref<HTMLElement>()
const tunnelsSecRef = ref<HTMLElement>()
const connsSecRef = ref<HTMLElement>()

const projectsCascade = useCascade(projectsSecRef, '.ov-proj-grid > .ov-proj-card')
const tunnelsCascade = useCascade(tunnelsSecRef, '.ov-tunnel-list > .ov-tunnel-item')
const connsCascade = useCascade(connsSecRef, () => connView.value === 'grid' ? '.ov-conn-grid > .ov-conn-tile' : '.ov-conn-table > .ov-conn-row')
const tasksCascade = useCascade(taskListRef, ':scope > .ov-task-item')

function playOverviewCascades() {
  if (projects.value.length) projectsCascade.play()
  if (tunnelLoaded.value && tunnels.value.length) tunnelsCascade.play()
  if (filteredConnections.value.length) connsCascade.play()
  if (visibleTasks.value.length) tasksCascade.play()
}

watch(connView, (mode) => {
  setUiPref('overview.connView', mode)
  if (filteredConnections.value.length) connsCascade.play()
}, { flush: 'post' })
watch(
  () => tunnelLoaded.value && tunnels.value.length > 0,
  (ready) => { if (ready) tunnelsCascade.play() },
  { flush: 'post' },
)
watch(
  () => projects.value.length > 0,
  (has) => { if (has) projectsCascade.play() },
  { flush: 'post' },
)
watch(
  () => connections.value.length > 0,
  (has) => { if (has) connsCascade.play() },
  { flush: 'post' },
)
watch(
  () => tasks.length > 0,
  (has) => { if (has) tasksCascade.play() },
  { flush: 'post' },
)

let tunnelLoadSeq = 0
async function loadTunnels(silent = true): Promise<boolean> {
  const seq = ++tunnelLoadSeq
  loadingTunnels.value = true
  try {
    const list = await overviewReads.run('tunnels', (signal) => overviewCall<ForwardInfo[]>(['forward', 'list', '--include-failed'], signal), { timeout: 15_000 })
    if (disposed || seq !== tunnelLoadSeq) return false
    tunnels.value = list ?? []
    tunnelError.value = ''
    tunnelLoaded.value = true
    return true
  } catch (e) {
    if (disposed || seq !== tunnelLoadSeq || e instanceof ReadCanceled) return false
    tunnelError.value = (e as Error).message || '读取失败'
    if (!silent) ElMessage.warning(`读取 SSH 隧道失败：${(e as Error).message}`)
    return false
  } finally {
    if (seq === tunnelLoadSeq) loadingTunnels.value = false
  }
}

// 进入项目后，旧总览的配置响应和排队任务不能重置或抢占项目页的读取编号。
let disposed = false
const overviewReads = useReadRequests()
const overviewCall = <T>(args: string[], signal: AbortSignal) =>
  Object.keys(ferryApi).includes('ferry') && typeof ferryApi.ferry === 'function'
    ? readCall<T>(args, signal)
    : call<T>(args)
async function refreshProjectTraits() {
  let failed = false
  let skipped = 0
  const jobs: Array<() => Promise<void>> = []
  await Promise.all(projects.value.map(async ({ path }) => {
    try {
      const info = await overviewReads.run(`inspect:${path}`, (signal) => overviewCall<Inspect>(['inspect', '-c', path], signal), { timeout: 15_000 })
      if (disposed) return
      projectTraits[path] = { types: info.apps.map(a => a.type), servers: info.targets.length }
      projectSummary[path] = configureCoverage(path, info)
      for (const target of authorizedTargets(path)) jobs.push(async () => {
        const finish = beginSample(path, target, projectSummary)
        try {
          const rows = await overviewReads.run(
            `status:${path}:${target}`,
            (signal) => overviewCall<AppStatus[]>(['status', target, '-c', path, '--background'], signal),
            { timeout: 15_000 },
          )
          if (disposed) return
          if (!Array.isArray(rows)) throw new Error('服务器未返回应用状态')
          finish(rows)
        } catch (e) {
          if (disposed || e instanceof ReadCanceled) return
          if ((e as Error)?.message?.includes('没有连着服务器，不自动连接')) {
            if (finish(null)) skipped++
            return
          }
          if (finish()) failed = true
        }
      })
    } catch (e) {
      if (disposed || e instanceof ReadCanceled) return
      failed = true
      forgetCoverage(path)
      delete projectSummary[path]
      delete projectTraits[path]
    }
  }))
  let next = 0
  await Promise.all(Array.from({ length: Math.min(3, jobs.length) }, async () => {
    while (!disposed && next < jobs.length) await jobs[next++]()
  }))
  return { failed, skipped }
}

/** 点击右上角刷新：同步重读隧道、独立连接、任务记录、项目本地特征与时间戳，并给出明确反馈。 */
async function refreshOverview() {
  if (refreshing.value) return
  refreshing.value = true
  const failures: string[] = []
  let skipped = 0
  try {
    const [tunnelsOk, connsRes, tasksRes, status] = await Promise.all([
      loadTunnels(true),
      loadConnections().then(() => true, () => false),
      loadTaskHistory().then(() => true, () => false),
      refreshProjectTraits(),
    ])
    if (!tunnelsOk) failures.push('SSH 隧道')
    if (status.failed) failures.push('项目或服务器状态')
    skipped = status.skipped
    if (!connsRes) failures.push('独立连接')
    if (!tasksRes) failures.push('任务记录')
    now.value = Date.now()
  } finally {
    refreshing.value = false
  }
  if (disposed) return
  const note = skipped ? `已跳过 ${skipped} 台断开的服务器，进入项目后可重新连接。` : ''
  if (failures.length) {
    ElMessage.warning(`部分数据刷新失败：${failures.join('、')}。${note}`)
  } else if (note) {
    ElMessage.info(note)
  } else {
    ElMessage.success({ message: '工作台总览已刷新', duration: 1500 })
  }
}

watch(
  () => props.tunnelOpen,
  (open, prev) => {
    if (prev && !open) void loadTunnels()
  },
)

function onTaskListScroll() {
  const box = taskListRef.value
  if (box && box.scrollTop > 0 && box.scrollHeight - box.scrollTop - box.clientHeight <= 80) {
    loadMoreTasks()
  }
}

// 大窗口或列表较短不足一屏时补齐，避免没有滚动条而无法触发滚动加载。
async function fillTaskViewport() {
  if (fillingTasks) return
  fillingTasks = true
  try {
    await nextTick()
    const box = taskListRef.value
    while (box && box.clientHeight > 0 && box.scrollHeight <= box.clientHeight && hasMoreTasks.value) {
      loadMoreTasks()
      await nextTick()
    }
  } finally {
    fillingTasks = false
  }
}

watch(taskListRef, (box) => {
  taskListResize?.disconnect()
  if (box) {
    taskListResize = new ResizeObserver(() => {
      void fillTaskViewport()
    })
    taskListResize.observe(box)
    void fillTaskViewport()
  }
})

watch(taskFilter, async () => {
  await nextTick()
  if (taskListRef.value) taskListRef.value.scrollTop = 0
  void fillTaskViewport()
})

watch(visibleTasks, () => {
  void fillTaskViewport()
})

let clockTimer: number | undefined
let overviewActive = true
const isDocHidden = () => typeof document !== 'undefined' && !!document.hidden
const onOverviewVisibility = () => {
  if (overviewActive && !isDocHidden()) now.value = Date.now()
}
onMounted(() => {
  void loadTunnels()
  playOverviewCascades()
  if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
    document.addEventListener('visibilitychange', onOverviewVisibility)
  }
  clockTimer = window.setInterval(() => {
    if (overviewActive && !isDocHidden()) now.value = Date.now()
  }, 30_000)
})
onActivated(() => {
  overviewActive = true
  now.value = Date.now()
  playOverviewCascades()
})
onDeactivated(() => {
  overviewActive = false
})
onBeforeUnmount(() => {
  disposed = true
  overviewActive = false
  overviewReads.cancelAll()
  if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
    document.removeEventListener('visibilitychange', onOverviewVisibility)
  }
  if (clockTimer !== undefined) clearInterval(clockTimer)
  taskListResize?.disconnect()
})

const shortcutHint = computed(() =>
  typeof navigator !== 'undefined' && /mac/i.test(navigator.platform || navigator.userAgent) ? '⌘ K' : 'Ctrl K',
)

const health = computed(() => computeProjectHealth(projects.value, projectSummary, now.value))
const activeTunnels = computed(() => tunnels.value.filter(t => !t.failure).length)
const tunnelCount = computed(() => tunnelError.value || !tunnelLoaded.value ? '—' : activeTunnels.value)
const stoppedSavedTunnels = computed(() =>
  savedTunnels.value.filter((rule) => !isTunnelLive(matchActiveTunnel(rule, tunnels.value))),
)
async function quickStartSavedTunnel(rule: (typeof savedTunnels.value)[number]) {
  const res = await startSavedTunnel(rule)
  if (res.ok) await loadTunnels(true)
}
const runningTasks = computed(() => tasks.filter((t) => t.status === 'running').length)
const failedTasks = computed(() => tasks.filter(t => taskBadge(t).state === 'failed').length)
const openTermsCount = computed(
  () => [...terminals, ...pageTerminals].filter((t) => t.state === 'open').length,
)

/** 合并连接页终端与底部快开终端，准确反映每台独立主机的活跃状态。 */
const connActiveMap = computed<Record<string, ConnLiveState>>(() => {
  const out: Record<string, ConnLiveState> = {}
  const cfg = connectionsPath.value
  for (const t of [...pageTerminals, ...terminals]) {
    if (cfg && t.config !== cfg) continue
    if (t.state === 'closed') continue
    const s = (out[t.target] ??= { open: 0, connecting: 0 })
    if (t.state === 'open') s.open++
    else s.connecting++
  }
  return out
})

const onlineConnCount = computed(() =>
  connections.value.filter((c) => {
    const s = connActiveMap.value[c.name]
    return !!(s && (s.open > 0 || s.connecting > 0))
  }).length,
)

const filteredConnections = computed(() =>
  filterOverviewConnections(connections.value, {
    query: connQuery.value,
    filter: connFilter.value,
    activeMap: connActiveMap.value,
  }),
)

const hasConnFilter = computed(() => connQuery.value.trim().length > 0 || connFilter.value !== 'all')

const projectLatestTasks = computed(() => latestTaskByProject(tasks, projects.value))

const taskEmptyText = computed(() => {
  if (taskFilter.value === 'running') return '当前没有运行中的任务。'
  if (taskFilter.value === 'failed') return '暂无失败的任务。'
  return '暂无任务记录。'
})

function openTerminalsPanel() {
  if (terminals.length) {
    terminalShown.value = true
    return
  }
  const pageTerm = pageTerminals.find((t) => t.state === 'open' && (!connectionsPath.value || t.config === connectionsPath.value))
  if (pageTerm) {
    void selectProject(CONN_PREFIX + pageTerm.target)
    return
  }
  ElMessage.info('当前没有活跃终端，点击下方任意主机的「终端」即可直连')
}

function scrollToSection(el?: HTMLElement) {
  el?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

function openQuickTerminal(c: Connection) {
  if (!connectionsPath.value) {
    void selectProject(CONN_PREFIX + c.name)
    return
  }
  addTerminal(connectionsPath.value, c.name, { title: c.title })
}

function openQuickFiles(c: Connection) {
  if (!connectionsPath.value) {
    void selectProject(CONN_PREFIX + c.name)
    return
  }
  filesTarget.value = { target: c.name, title: c.title }
  filesOpen.value = true
}

async function copySsh(c: Connection) {
  const cmd = formatSshCommand(c)
  try {
    await navigator.clipboard.writeText(cmd)
    ElMessage.success(`已复制：${cmd}`)
  } catch {
    ElMessage.warning(`无法写入剪贴板，命令为：${cmd}`)
  }
}

function openSpeedTest(c: Connection) {
  if (!connectionsPath.value) return
  speedTestDialog.value = { config: connectionsPath.value, target: c.name, title: c.title }
}

function openTask(tk: Task) {
  selectedTaskId.value = tk.id
  drawerOpen.value = true
}

function openProjectTasks(projectPath: string) {
  const latest = projectLatestTasks.value[projectPath]
  if (latest) selectedTaskId.value = latest.id
  drawerOpen.value = true
}

function taskProgressPercent(tk: Task): number | undefined {
  if (!tk.progress || !tk.progress.total) return undefined
  return Math.max(0, Math.min(100, Math.round((tk.progress.done / tk.progress.total) * 100)))
}

function taskStatusLabel(tk: Task): string {
  const badge = taskBadge(tk)
  const pct = badge.state === 'running' ? taskProgressPercent(tk) : undefined
  return pct === undefined ? badge.label : `${pct}%`
}

function tunnelKindTag(kind?: ForwardInfo['kind']): string {
  return kind === 'reverse' ? '-R' : kind === 'socks' ? '-D' : '-L'
}

function tunnelRouteText(t: ForwardInfo): string {
  const src = t.kind === 'reverse' ? `:${t.remotePort}` : `127.0.0.1:${t.local}`
  return t.kind === 'socks' ? `${src} (SOCKS5)` : `${src} → ${t.to}`
}

function clearConnFilters() {
  connQuery.value = ''
  connFilter.value = 'all'
}
</script>

<template>
  <div class="overview">
    <!-- 顶部标题栏 -->
    <header class="ov-head">
      <div class="ov-head-left">
        <div class="ov-title-row">
          <h2>全局工作台总览</h2>
          <span
            v-if="projects.length"
            class="ov-health-pill"
            :class="health.state"
          >
            <span class="ov-pulse-dot" :class="{ pulse: health.state === 'healthy' }" />
            <template v-if="health.state === 'healthy'">
              {{ health.up }}/{{ health.total }} 实例运行中
            </template>
            <template v-else-if="health.state === 'degraded'">
              {{ health.partial ? '已查 ' : '' }}{{ health.up }}/{{ health.total }} 实例运行中
            </template>
            <template v-else>
              已读 {{ health.detected }}/{{ projects.length }} 个项目 · 状态未核全
            </template>
          </span>
        </div>
        <p class="ov-subtitle">统一调度项目部署、独立 SSH 主机、活跃隧道与后台任务</p>
      </div>

      <div class="ov-actions">
        <button type="button" class="ov-palette-btn" @click="emit('openPalette')">
          <el-icon><Search /></el-icon>
          <span>全局跳转…</span>
          <kbd class="mono">{{ shortcutHint }}</kbd>
        </button>
        <el-button class="ov-head-btn" :icon="Monitor" @click="emit('newConn')">新建连接</el-button>
        <el-button class="ov-head-btn" type="primary" :icon="Plus" @click="emit('newProject')">新建项目</el-button>
        <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="刷新本机数据和隧道。服务器状态仅复用本次已读取的活跃连接，每次最多并发 3 台。断开后请进入项目重新连接。" placement="bottom">
          <el-button
            class="ov-head-btn icon-only"
            :icon="Refresh"
            :loading="refreshing || loadingTunnels"
            aria-label="刷新"
            @click="refreshOverview"
          />
        </el-tooltip>
      </div>
    </header>

    <!-- 紧凑状态脉冲条 -->
    <section class="ov-pulse-strip" :class="{ refreshing }" aria-label="工作台状态摘要">
      <div class="ov-pulse-items">
        <button type="button" class="ov-metric" @click="scrollToSection(projectsSecRef)">
          <span class="ov-metric-label">项目</span>
          <strong class="ov-metric-val">{{ projects.length }}</strong>
          <span
            v-if="health.state === 'healthy'"
            class="ov-metric-note ok"
          >全运行中</span>
          <span
            v-else-if="health.state === 'degraded'"
            class="ov-metric-note warn"
          >{{ health.partial ? '已查 ' : '' }}{{ health.up }}/{{ health.total }} 运行</span>
        </button>

        <span class="ov-sep" aria-hidden="true" />

        <button type="button" class="ov-metric" @click="scrollToSection(connsSecRef)">
          <span class="ov-metric-label">独立连接</span>
          <strong class="ov-metric-val">{{ connections.length }}</strong>
          <span class="ov-metric-note" :class="{ ok: onlineConnCount > 0 }">
            {{ onlineConnCount > 0 ? `${onlineConnCount} 台在线` : '待命' }}
          </span>
        </button>

        <span class="ov-sep" aria-hidden="true" />

        <button type="button" class="ov-metric" @click="openTerminalsPanel">
          <span class="ov-metric-label">活跃终端</span>
          <strong class="ov-metric-val" :class="{ muted: openTermsCount === 0, ok: openTermsCount > 0 }">
            {{ openTermsCount }}
          </strong>
        </button>

        <span class="ov-sep" aria-hidden="true" />

        <button type="button" class="ov-metric" @click="emit('openTunnels')">
          <span class="ov-metric-label">SSH 隧道</span>
          <strong
            class="ov-metric-val"
            :class="{ muted: !!tunnelError || !tunnelLoaded || activeTunnels === 0, primary: !tunnelError && tunnelLoaded && activeTunnels > 0 }"
          >
            {{ tunnelCount }}
          </strong>
        </button>

        <span class="ov-sep" aria-hidden="true" />

        <button type="button" class="ov-metric" @click="drawerOpen = true">
          <span class="ov-metric-label">进行中任务</span>
          <strong class="ov-metric-val" :class="{ muted: runningTasks === 0, primary: runningTasks > 0 }">
            {{ runningTasks }}
          </strong>
          <span v-if="runningTasks > 0" class="ov-pulse-dot primary pulse" aria-hidden="true" />
        </button>
      </div>
    </section>

    <!-- 四象限严格齐平的 2×2 指挥台网格：上行「项目 ↔ SSH 隧道」，下行「独立 SSH 连接 ↔ 最近任务」 -->
    <div class="ov-cockpit-grid" :class="{ refreshing }">
      <!-- Row 1 Left：项目面板 -->
      <section ref="projectsSecRef" class="ov-panel ov-quad-projects">
        <div class="ov-panel-head">
          <div class="ov-panel-title">
            <el-icon><FolderOpened /></el-icon>
            <h3>项目</h3>
            <span class="ov-count-badge mono">{{ projects.length }}</span>
          </div>
          <el-button link size="small" class="ov-sec-action" @click="emit('addProject')">
            + 导入已有 ferry.yaml
          </el-button>
        </div>

        <div class="ov-panel-body ov-proj-body">
          <div v-if="!projects.length" class="ov-empty-inset">
            <div>
              <div class="ov-empty-title">还没有添加任何项目</div>
              <div class="ov-empty-desc">新建项目向导会自动识别本地构建产物并生成 ferry.yaml</div>
            </div>
            <div class="ov-empty-btns">
              <el-button size="small" @click="emit('addProject')">导入已有配置</el-button>
              <el-button size="small" type="primary" :icon="Plus" @click="emit('newProject')">新建项目</el-button>
            </div>
          </div>

          <div v-else class="ov-proj-grid">
            <div
              v-for="p in projects"
              :key="p.path"
              class="ov-proj-card"
              @click="selectProject(p.path)"
            >
              <div class="ov-proj-top">
                <div class="ov-proj-ident">
                  <span
                    class="ov-proj-avatar"
                    :style="{ background: projectAvatarColor(p.name) }"
                    aria-hidden="true"
                  >
                    {{ projectInitial(p.name) }}
                  </span>
                  <div class="ov-proj-names">
                    <button type="button" class="ov-open ov-proj-title" :title="p.name" :aria-label="'进入项目 ' + p.name" @click.stop="selectProject(p.path)">{{ p.name }}</button>
                    <div class="ov-proj-sub mono" :title="p.path">
                      {{ folderOfPath(p.path) }}
                      <template v-if="projectTraits[p.path]">
                        · {{ projectTraits[p.path].servers }} 台服务器
                      </template>
                    </div>
                  </div>
                </div>
                <el-tag
                  v-if="detected(projectSummary[p.path])"
                  size="small"
                  :type="complete(projectSummary[p.path], now) && projectSummary[p.path].total > 0 && projectSummary[p.path].up === projectSummary[p.path].total ? 'success' : 'warning'"
                >
                  已查 {{ projectSummary[p.path].checked }}/{{ projectSummary[p.path].expected }} 台
                  <template v-if="projectSummary[p.path].failed"> · {{ projectSummary[p.path].failed }} 失败</template>
                  <template v-if="projectSummary[p.path].disconnected"> · {{ projectSummary[p.path].disconnected }} 已断开</template>
                  <template v-if="projectSummary[p.path].total"> · {{ projectSummary[p.path].up }}/{{ projectSummary[p.path].total }} 运行中</template>
                </el-tag>
                <el-tag v-else size="small" type="info">未检测</el-tag>
              </div>
              <div v-if="projectSummary[p.path]?.at" class="muted small">
                {{ expired(projectSummary[p.path], now) ? '已过期' : '最早检查' }} · {{ new Date(projectSummary[p.path].at).toLocaleString() }}
              </div>
              <!-- 聚合去重后的技术栈胶囊 -->
              <div v-if="aggregateStackTypes(projectTraits[p.path]?.types).length" class="ov-stack-row">
                <span
                  v-for="st in aggregateStackTypes(projectTraits[p.path]?.types)"
                  :key="st.key"
                  class="ov-stack-pill"
                >
                  <span class="ov-stack-dot" :style="{ background: st.color }" />
                  <span>{{ st.label }}</span>
                  <span v-if="st.count > 1" class="ov-stack-cnt mono">×{{ st.count }}</span>
                </span>
              </div>
              <div v-else class="ov-stack-hint mono" :title="p.path">{{ p.path }}</div>

              <!-- 底部上次任务 + 悬停快捷按钮 -->
              <div class="ov-proj-foot">
                <div class="ov-proj-last" :title="projectLatestTasks[p.path]?.title">
                  <template v-if="projectLatestTasks[p.path]">
                    <span class="t-dot" :class="taskBadge(projectLatestTasks[p.path]!).state" />
                    <span class="ov-ellipsis">
                      最近：{{ formatRelativeTime(projectLatestTasks[p.path]!.startedAt, now) }}
                      · {{ formatDurationMs(projectLatestTasks[p.path]!.startedAt, projectLatestTasks[p.path]!.endedAt, now) }}
                    </span>
                  </template>
                  <template v-else>
                    <span class="muted">点击进入项目工作区</span>
                  </template>
                </div>
                <div class="ov-hover-actions" @click.stop>
                  <button type="button" class="ov-mini-btn" @click="openProjectTasks(p.path)">任务</button>
                  <button type="button" class="ov-mini-btn primary" @click="selectProject(p.path)">进入</button>
                </div>
              </div>
            </div>
          </div>
        </div>
      </section>

      <!-- Row 1 Right：SSH 隧道面板（与左侧「项目」顶边、标题分隔线、底边完全齐平） -->
      <section ref="tunnelsSecRef" class="ov-panel ov-quad-tunnels">
        <div class="ov-panel-head">
          <div class="ov-panel-title">
            <el-icon><ConnectionIcon /></el-icon>
            <h3>SSH 隧道</h3>
            <span class="ov-count-badge mono">{{ tunnelCount }}</span>
          </div>
          <el-button link size="small" type="primary" @click="emit('openTunnels')">管理隧道</el-button>
        </div>

        <div class="ov-panel-body ov-tunnel-body">
          <div v-if="tunnelError" role="alert" class="ov-tunnel-error">
            <div class="ov-tunnel-empty-text">
              <div class="ov-tunnel-error-title">读取隧道失败，状态未知</div>
              <div class="ov-tunnel-error-sub">{{ tunnelError }}</div>
            </div>
            <el-button class="ov-tunnel-retry" size="small" :loading="loadingTunnels" @click="loadTunnels(false)">重试</el-button>
          </div>
          <div v-else-if="!tunnelLoaded" class="ov-tunnel-empty ov-tunnel-loading" role="status">正在读取隧道…</div>
          <template v-else-if="!tunnels.length && stoppedSavedTunnels.length">
            <ul class="ov-tunnel-list">
              <li
                v-for="rule in stoppedSavedTunnels.slice(0, 4)"
                :key="rule.id"
                class="ov-tunnel-item ov-tunnel-saved"
                @click="emit('openTunnels')"
              >
                <div class="ov-tunnel-row-top">
                  <div class="ov-tunnel-ident">
                    <span class="ov-chip primary mono">{{ tunnelKindLabel(rule.kind) }}</span>
                    <button
                      type="button"
                      class="ov-open ov-tunnel-name"
                      :title="formatSavedRuleTitle(rule)"
                      :aria-label="'管理隧道 ' + formatSavedRuleTitle(rule)"
                      @click.stop="emit('openTunnels')"
                    >{{ formatSavedRuleTitle(rule) }}</button>
                  </div>
                  <el-button
                    size="small"
                    type="primary"
                    plain
                    :loading="!!tunnelBusyIds[rule.id]"
                    @click.stop="quickStartSavedTunnel(rule)"
                  >开启</el-button>
                </div>
                <div class="ov-tunnel-route mono" :title="formatSavedRuleRoute(rule)">
                  {{ rule.target }} · {{ formatSavedRuleRoute(rule) }}
                </div>
              </li>
            </ul>
            <div v-if="stoppedSavedTunnels.length > 4" class="ov-tunnel-more">
              <el-button link size="small" type="primary" @click="emit('openTunnels')">
                查看全部 {{ stoppedSavedTunnels.length }} 条已保存规则 →
              </el-button>
            </div>
          </template>
          <div v-else-if="!tunnels.length" class="ov-tunnel-empty">
            <div class="ov-tunnel-empty-text">
              <div class="ov-tunnel-empty-title">暂无运行中隧道</div>
              <div class="ov-tunnel-empty-sub">支持保存常用端口映射，一键开启本地 (-L)、反向 (-R) 与 SOCKS5 (-D)</div>
            </div>
            <el-button size="small" @click="emit('openTunnels')">+ 新建</el-button>
          </div>

          <template v-else>
            <ul class="ov-tunnel-list">
              <li
                v-for="t in tunnels"
                :key="t.id || `${t.kind}:${t.local}`"
                class="ov-tunnel-item"
                @click="emit('openTunnels')"
              >
                <div class="ov-tunnel-row-top">
                  <div class="ov-tunnel-ident">
                    <span class="ov-chip primary mono">{{ tunnelKindTag(t.kind) }}</span>
                    <button type="button" class="ov-open ov-tunnel-name" :title="t.server || t.target" :aria-label="'管理隧道 ' + (t.server || t.target) + ' ' + tunnelRouteText(t)" @click.stop="emit('openTunnels')">{{ t.server || t.target }}</button>
                  </div>
                  <span v-if="t.failure" class="ov-chip warn" :title="t.failure">监听异常，已关闭</span>
                  <span v-else-if="t.draining" class="ov-chip warn mono">已停止接入，剩余 {{ t.active }} 连接</span>
                  <span v-else class="ov-chip ok mono">{{ t.active }} 连接</span>
                </div>
                <div class="ov-tunnel-route mono" :title="tunnelRouteText(t)">
                  {{ tunnelRouteText(t) }}
                </div>
              </li>
            </ul>
            <div v-if="stoppedSavedTunnels.length" class="ov-tunnel-more">
              <el-button link size="small" type="primary" @click="emit('openTunnels')">
                另有 {{ stoppedSavedTunnels.length }} 条已保存规则未开启 →
              </el-button>
            </div>
          </template>
        </div>
      </section>

      <!-- Row 2 Left：独立 SSH 连接面板 -->
      <section ref="connsSecRef" class="ov-panel ov-quad-conns">
        <div class="ov-panel-head">
          <div class="ov-panel-title">
            <el-icon><Monitor /></el-icon>
            <h3>独立 SSH 连接</h3>
            <span class="ov-count-badge mono">
              {{ hasConnFilter ? `${filteredConnections.length}/${connections.length}` : connections.length }}
            </span>
          </div>

          <div v-if="connections.length" class="ov-conn-controls">
            <el-input
              v-model="connQuery"
              size="small"
              clearable
              :prefix-icon="Search"
              placeholder="筛选名称、IP 或用户…"
              aria-label="筛选独立 SSH 连接"
              class="ov-conn-search"
            />
            <div class="ov-seg" role="tablist" aria-label="连接筛选">
              <button
                v-for="item in [
                  { key: 'all', label: '全部' },
                  { key: 'online', label: '在线' },
                  { key: 'jump', label: '跳板机' },
                  { key: 'key', label: '密钥' },
                ] as const"
                :key="item.key"
                type="button"
                role="tab"
                :aria-selected="connFilter === item.key"
                class="ov-seg-btn"
                :class="{ active: connFilter === item.key }"
                @click="connFilter = item.key"
              >
                {{ item.label }}
              </button>
            </div>
            <div class="ov-seg" role="group" aria-label="连接视图切换">
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="紧凑列表视图" placement="top">
                <button
                  type="button"
                  class="ov-seg-btn icon-only"
                  :class="{ active: connView === 'table' }"
                  aria-label="紧凑列表视图"
                  @click="connView = 'table'"
                >
                  <el-icon><Menu /></el-icon>
                </button>
              </el-tooltip>
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="紧凑卡片视图" placement="top">
                <button
                  type="button"
                  class="ov-seg-btn icon-only"
                  :class="{ active: connView === 'grid' }"
                  aria-label="紧凑卡片视图"
                  @click="connView = 'grid'"
                >
                  <el-icon><Grid /></el-icon>
                </button>
              </el-tooltip>
            </div>
          </div>
        </div>

        <!-- 无任何连接 -->
        <div v-if="!connections.length" class="ov-panel-empty">
          <span class="muted">还没有保存独立 SSH 主机，可一键连接任意服务器进行终端与文件管理。</span>
          <el-button size="small" :icon="Plus" @click="emit('newConn')">新建连接</el-button>
        </div>

        <!-- 筛选结果为空 -->
        <div v-else-if="!filteredConnections.length" class="ov-panel-empty">
          <span class="muted">没有匹配的 SSH 连接</span>
          <el-button link size="small" type="primary" @click="clearConnFilters">清空筛选</el-button>
        </div>

        <!-- 紧凑列表视图（等高 44px 单行对齐，徽章强制不换行） -->
        <div v-else-if="connView === 'table'" class="ov-conn-table">
          <div
            v-for="c in filteredConnections"
            :key="c.name"
            class="ov-conn-row"
            @click="selectProject(CONN_PREFIX + c.name)"
          >
            <span
              class="ov-conn-dot"
              :class="{
                online: (connActiveMap[c.name]?.open ?? 0) > 0,
                connecting: !(connActiveMap[c.name]?.open ?? 0) && (connActiveMap[c.name]?.connecting ?? 0) > 0,
              }"
            />
            <button type="button" class="ov-open ov-conn-name" :title="c.title" :aria-label="'进入连接 ' + (c.title || c.name)" @click.stop="selectProject(CONN_PREFIX + c.name)">{{ c.title || c.name }}</button>
            <span class="ov-conn-addr mono" :title="`${c.user}@${c.host}:${c.port}`">
              {{ c.user }}@{{ c.host }}:{{ c.port }}
            </span>
            <div class="ov-conn-tags">
              <span v-if="c.jump" class="ov-chip warn">跳板机</span>
              <span v-if="c.proxy" class="ov-chip warn">代理</span>
              <span v-if="(connActiveMap[c.name]?.open ?? 0) > 0" class="ov-chip ok">
                {{ connActiveMap[c.name]!.open }} 终端
              </span>
              <span v-else-if="(connActiveMap[c.name]?.connecting ?? 0) > 0" class="ov-chip warn">
                连接中
              </span>
              <span v-else-if="!c.jump && !c.proxy" class="ov-conn-auth">
                {{ c.auth === 'key' ? '密钥' : '密码' }}
              </span>
            </div>

            <div class="ov-conn-ops" @click.stop>
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="在底部直开 SSH 终端" placement="top">
                <button type="button" class="ov-op-btn" @click="openQuickTerminal(c)">
                  <el-icon><Monitor /></el-icon>
                  <span>终端</span>
                </button>
              </el-tooltip>
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="打开远程 SFTP 文件浏览" placement="top">
                <button type="button" class="ov-op-btn icon" aria-label="浏览文件" @click="openQuickFiles(c)">
                  <el-icon><FolderOpened /></el-icon>
                </button>
              </el-tooltip>
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" :content="`复制 ${formatSshCommand(c)}`" placement="top">
                <button type="button" class="ov-op-btn ghost" aria-label="复制 SSH 命令" @click="copySsh(c)">
                  <el-icon><CopyDocument /></el-icon>
                </button>
              </el-tooltip>
              <el-tooltip :trigger-keys="[]" :show-after="HOVER_DELAY" content="网络测速" placement="top">
                <button type="button" class="ov-op-btn ghost" aria-label="网络测速" @click="openSpeedTest(c)">
                  <el-icon><Odometer /></el-icon>
                </button>
              </el-tooltip>
            </div>
          </div>
        </div>

        <!-- 紧凑卡片视图 -->
        <div v-else class="ov-conn-grid">
          <div
            v-for="c in filteredConnections"
            :key="c.name"
            class="ov-conn-tile"
            @click="selectProject(CONN_PREFIX + c.name)"
          >
            <div class="ov-tile-top">
              <button type="button" class="ov-open ov-conn-name" :title="c.title" :aria-label="'进入连接 ' + (c.title || c.name)" @click.stop="selectProject(CONN_PREFIX + c.name)">{{ c.title || c.name }}</button>
              <div class="ov-tile-badges">
                <span v-if="c.jump" class="ov-chip warn">跳板</span>
                <span v-if="c.proxy" class="ov-chip warn">代理</span>
                <span v-if="(connActiveMap[c.name]?.open ?? 0) > 0" class="ov-chip ok">
                  {{ connActiveMap[c.name]!.open }} 在线
                </span>
                <span v-else-if="!c.jump && !c.proxy" class="ov-conn-dot" />
              </div>
            </div>
            <div class="ov-conn-addr mono" :title="`${c.user}@${c.host}:${c.port}`">
              {{ c.user }}@{{ c.host }}:{{ c.port }}
            </div>
            <div class="ov-tile-foot" @click.stop>
              <span class="ov-conn-auth">{{ c.auth === 'key' ? '密钥认证' : '密码认证' }}</span>
              <div class="ov-tile-ops">
                <button type="button" class="ov-mini-btn" @click="openQuickTerminal(c)">终端</button>
                <button type="button" class="ov-mini-btn" @click="openQuickFiles(c)">文件</button>
                <button type="button" class="ov-op-btn ghost" aria-label="复制 SSH 命令" @click="copySsh(c)">
                  <el-icon><CopyDocument /></el-icon>
                </button>
              </div>
            </div>
          </div>
        </div>
      </section>

      <!-- Row 2 Right：最近任务时间轴（与左侧「独立 SSH 连接」顶边、标题分隔线、底边完全齐平，内部自适应滚动） -->
      <section class="ov-panel ov-quad-tasks">
        <div class="ov-panel-head">
          <div class="ov-panel-title">
            <el-icon><List /></el-icon>
            <h3>最近任务</h3>
            <span class="ov-count-badge mono">
              {{ taskFilter === 'all' ? tasks.length : `${filteredTasks.length}/${tasks.length}` }}
            </span>
          </div>
          <div class="ov-seg" role="tablist" aria-label="任务状态筛选">
            <button
              type="button"
              role="tab"
              :aria-selected="taskFilter === 'all'"
              class="ov-seg-btn"
              :class="{ active: taskFilter === 'all' }"
              @click="taskFilter = 'all'"
            >
              全部
            </button>
            <button
              type="button"
              role="tab"
              :aria-selected="taskFilter === 'running'"
              class="ov-seg-btn"
              :class="{ active: taskFilter === 'running' }"
              @click="taskFilter = 'running'"
            >
              运行中
            </button>
            <button
              type="button"
              role="tab"
              :aria-selected="taskFilter === 'failed'"
              class="ov-seg-btn"
              :class="{ active: taskFilter === 'failed' }"
              @click="taskFilter = 'failed'"
            >
              <span>失败</span>
              <span v-if="failedTasks > 0" class="ov-seg-dot danger" aria-hidden="true" />
            </button>
          </div>
        </div>

        <div class="ov-tasks-scroll-wrap">
          <div v-if="!filteredTasks.length" class="ov-panel-empty small">
            <span class="muted">{{ taskEmptyText }}</span>
          </div>

          <ul
            v-else
            ref="taskListRef"
            class="ov-task-list"
            @scroll.passive="onTaskListScroll"
          >
            <li
              v-for="tk in visibleTasks"
              :key="tk.id"
              class="ov-task-item"
              @click="openTask(tk)"
            >
              <div class="ov-task-top">
                <div class="ov-task-left">
                  <span class="t-dot" :class="[taskBadge(tk).state, { pulse: taskBadge(tk).state === 'running' }]" />
                  <div class="ov-task-body">
                    <div class="ov-task-title-line">
                      <button type="button" class="ov-open ov-task-title" :title="tk.title" :aria-label="'查看任务 ' + tk.title + '，' + taskBadge(tk).label" @click.stop="openTask(tk)">
                        {{ parseTaskDisplay(tk.title).verb ? `${parseTaskDisplay(tk.title).verb} ${parseTaskDisplay(tk.title).primary}` : tk.title }}
                      </button>
                      <span v-if="matchProjectForTask(tk, projects)" class="ov-proj-chip">
                        {{ matchProjectForTask(tk, projects) }}
                      </span>
                    </div>
                    <div
                      v-if="parseTaskDisplay(tk.title).targetSummary"
                      class="ov-task-target mono"
                      :title="parseTaskDisplay(tk.title).targets.join(', ')"
                    >
                      {{ parseTaskDisplay(tk.title).targetSummary }}
                    </div>
                  </div>
                </div>
                <div class="ov-task-right">
                  <span class="ov-task-status" :class="taskBadge(tk).state">{{ taskStatusLabel(tk) }}</span>
                  <span class="ov-task-ago">{{ formatRelativeTime(tk.startedAt, now) }}</span>
                </div>
              </div>

              <!-- 进行中任务进度与步骤（与任务标题左对齐） -->
              <div v-if="tk.status === 'running'" class="ov-task-running">
                <div class="ov-progress-track">
                  <div
                    class="ov-progress-fill"
                    :class="{ indeterminate: taskProgressPercent(tk) === undefined }"
                    :style="taskProgressPercent(tk) !== undefined ? { width: `${taskProgressPercent(tk)}%` } : undefined"
                  />
                </div>
                <div v-if="tk.step?.text || tk.progress?.label" class="ov-task-step">
                  {{ tk.progress?.label || tk.step?.text }}
                </div>
              </div>

              <!-- 已结束任务耗时/失败原因 + 悬停重跑（与任务标题左对齐） -->
              <div v-else class="ov-task-foot">
                <span
                  v-if="taskBadge(tk).state === 'failed' && tk.error"
                  class="ov-task-err"
                  :title="tk.error"
                >
                  {{ tk.error.split('\n')[0] }}
                </span>
                <span v-else class="ov-task-dur">
                  耗时 {{ formatDurationMs(tk.startedAt, tk.endedAt, now) }}
                </span>
                <button
                  v-if="tk.retry && (tk.status === 'failed' || tk.status === 'interrupted')"
                  type="button"
                  class="ov-retry-btn"
                  @click.stop="tk.retry?.()"
                >
                  <el-icon><RefreshRight /></el-icon>
                  <span>{{ tk.operation === 'db backup' ? '仅重做备份，不还原' : '重试' }}</span>
                </button>
              </div>
            </li>
            <li class="ov-task-end">
              <template v-if="hasMoreTasks">
                <span>已加载 {{ visibleTasks.length }}/{{ filteredTasks.length }}，向下滚动加载更多</span>
                <el-button link type="primary" size="small" @click="loadMoreTasks">继续加载</el-button>
              </template>
              <span v-else>已加载全部 {{ filteredTasks.length }} 个任务</span>
            </li>
          </ul>
        </div>
      </section>
    </div>

    <!-- 快捷远程文件抽屉（供独立 SSH 连接行「文件」按钮直开） -->
    <FilesDrawer
      v-if="filesTarget && connectionsPath"
      :key="filesTarget.target"
      v-model="filesOpen"
      :config="connectionsPath"
      :target="filesTarget.target"
      :title="filesTarget.title"
    />
  </div>
</template>

<style scoped>
.overview {
  max-width: 1340px;
  margin: 0 auto;
  padding: 6px 8px 28px;
  display: flex;
  flex-direction: column;
  gap: 14px;
}

/* ---------------- 顶部标题栏 ---------------- */
.ov-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  flex-wrap: wrap;
}
.ov-head-left {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.ov-title-row {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.ov-head h2 {
  margin: 0;
  font-size: 20px;
  font-weight: 700;
  letter-spacing: -0.25px;
  color: var(--el-text-color-primary);
}
.ov-subtitle {
  margin: 0;
  font-size: 12.5px;
  color: var(--el-text-color-secondary);
}
.ov-health-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 2px 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 500;
  font-variant-numeric: tabular-nums;
  border: 1px solid transparent;
  white-space: nowrap;
}
.ov-health-pill.healthy {
  background: var(--el-color-success-light-9);
  color: var(--el-color-success);
  border-color: var(--el-color-success-light-8);
}
.ov-health-pill.degraded {
  background: color-mix(in srgb, var(--el-color-warning) 12%, transparent);
  color: var(--el-color-warning);
  border-color: color-mix(in srgb, var(--el-color-warning) 28%, transparent);
}
.ov-health-pill.unknown {
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
  border-color: var(--el-border-color-lighter);
}
.ov-pulse-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex-shrink: 0;
  background: currentColor;
}
.ov-pulse-dot.primary {
  background: var(--el-color-primary);
}
.ov-pulse-dot.pulse,
.t-dot.pulse {
  animation: ov-pulse 1.6s ease-in-out infinite;
}
@keyframes ov-pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50% { opacity: 0.4; transform: scale(0.82); }
}

.ov-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.ov-actions .el-button + .el-button {
  margin-left: 0;
}
.ov-head-btn {
  height: 30px;
  padding: 0 12px;
  font-size: 12.5px;
  border-radius: 8px;
}
.ov-head-btn.icon-only {
  width: 30px;
  padding: 0;
}
.ov-palette-btn {
  height: 30px;
  padding: 0 8px 0 10px;
  border-radius: 8px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-light));
  background: var(--ferry-surface, var(--el-bg-color));
  color: var(--el-text-color-secondary);
  display: inline-flex;
  align-items: center;
  gap: 7px;
  font-size: 12px;
  cursor: pointer;
  white-space: nowrap;
}
.ov-palette-btn:hover {
  border-color: var(--el-color-primary-light-5);
  color: var(--el-text-color-primary);
  background: var(--ferry-surface-raised, var(--el-bg-color));
}
.ov-palette-btn kbd {
  padding: 1px 5px;
  border-radius: 4px;
  font-size: 11px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
}

/* ---------------- 紧凑状态脉冲条 ---------------- */
.ov-pulse-strip {
  display: flex;
  align-items: center;
  padding: 10px 18px;
  border-radius: var(--ferry-card-radius, 12px);
  border: 1px solid var(--ferry-stroke, var(--el-border-color-lighter));
  background: var(--ferry-surface, var(--el-bg-color));
  box-shadow: var(--ferry-shadow);
}
.ov-pulse-items {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px 16px;
}
.ov-metric {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  padding: 2px 6px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  cursor: pointer;
  color: inherit;
  white-space: nowrap;
}
.ov-metric:hover {
  background: var(--el-fill-color-light);
}
.ov-metric-label {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.ov-metric-val {
  font-size: 16px;
  font-weight: 700;
  line-height: 1;
  font-variant-numeric: tabular-nums;
  color: var(--el-text-color-primary);
}
.ov-metric-val.muted {
  color: var(--el-text-color-placeholder);
}
.ov-metric-val.ok {
  color: var(--el-color-success);
}
.ov-metric-val.primary {
  color: var(--el-color-primary);
}
.ov-metric-note {
  font-size: 12px;
  color: var(--el-text-color-placeholder);
}
.ov-metric-note.ok {
  color: var(--el-color-success);
}
.ov-metric-note.warn {
  color: var(--el-color-warning);
}
.ov-sep {
  width: 1px;
  height: 15px;
  background: var(--ferry-stroke, var(--el-border-color-lighter));
}

.ov-pulse-strip,
.ov-cockpit-grid {
  transition: opacity 0.18s ease;
}
.ov-pulse-strip.refreshing,
.ov-cockpit-grid.refreshing {
  opacity: 0.78;
}

/* ---------------- 2×2 四象限严格齐平指挥台网格 ---------------- */
.ov-cockpit-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.85fr) minmax(320px, 1fr);
  gap: 16px;
  align-items: stretch;
}
@media (max-width: 1020px) {
  .ov-cockpit-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

/* ---------------- 通用面板容器（四象限统一头部高度与边框语言） ---------------- */
.ov-panel {
  border-radius: var(--ferry-card-radius, 12px);
  border: 1px solid var(--ferry-stroke, var(--el-border-color-lighter));
  background: var(--ferry-surface, var(--el-bg-color));
  box-shadow: var(--ferry-shadow);
  overflow: hidden;
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.ov-panel-head {
  min-height: 46px;
  padding: 8px 14px;
  border-bottom: 1px solid var(--el-border-color-lighter);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
  flex-shrink: 0;
}
.ov-panel-title {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: var(--el-text-color-primary);
  white-space: nowrap;
}
.ov-panel-title h3 {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
}
.ov-panel-body {
  padding: 14px;
  flex: 1;
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.ov-count-badge {
  padding: 1px 6px;
  border-radius: 5px;
  font-size: 11.5px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
}
.ov-sec-action {
  color: var(--el-text-color-secondary);
}
.ov-sec-action:hover {
  color: var(--el-color-primary);
}
.ov-panel-empty {
  padding: 28px 16px;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  flex-wrap: wrap;
  font-size: 13px;
  flex: 1;
}
.ov-panel-empty.small {
  padding: 24px 14px;
  font-size: 12.5px;
}

/* ---------------- Row 1 Left：项目面板 ---------------- */
.ov-empty-inset {
  flex: 1;
  padding: 16px 18px;
  border-radius: 10px;
  border: 1px dashed var(--ferry-stroke, var(--el-border-color));
  background: var(--el-fill-color-extra-light, var(--el-fill-color-lighter));
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 14px;
  flex-wrap: wrap;
}
.ov-empty-title {
  font-size: 13.5px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.ov-empty-desc {
  font-size: 12px;
  margin-top: 2px;
  color: var(--el-text-color-secondary);
}
.ov-empty-btns {
  display: flex;
  gap: 8px;
}
.ov-empty-btns .el-button + .el-button {
  margin-left: 0;
}

.ov-proj-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(250px, 1fr));
  gap: 12px;
  flex: 1;
}
.ov-open {
  padding: 0;
  max-width: 100%;
  border: 0;
  background: transparent;
  text-align: left;
  font: inherit;
  color: inherit;
  cursor: pointer;
}
.ov-panel button:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: -2px;
}
:is(.ov-proj-card, .ov-conn-row, .ov-conn-tile, .ov-task-item, .ov-tunnel-item):has(.ov-open:focus-visible) {
  outline: 2px solid var(--el-color-primary);
  outline-offset: -2px;
}
@supports selector(:has(button)) {
  .ov-panel .ov-open:focus-visible { outline: none; }
}
.ov-proj-card {
  padding: 13px 14px 11px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-extra-light, var(--el-fill-color-lighter));
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: 10px;
  cursor: pointer;
  transition: border-color 0.16s, box-shadow 0.18s, background-color 0.16s;
}
.ov-proj-card:hover {
  border-color: var(--el-color-primary-light-5);
  background: var(--ferry-surface-raised, var(--el-bg-color));
  box-shadow: 0 6px 18px -10px color-mix(in srgb, var(--el-color-primary) 26%, transparent);
}
.ov-proj-top {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 10px;
}
.ov-proj-ident {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.ov-proj-avatar {
  width: 34px;
  height: 34px;
  border-radius: 9px;
  flex-shrink: 0;
  color: #fff;
  font-size: 14px;
  font-weight: 700;
  display: flex;
  align-items: center;
  justify-content: center;
  box-shadow: 0 2px 6px rgb(0 0 0 / 0.12);
}
.ov-proj-names {
  min-width: 0;
}
.ov-proj-title {
  font-size: 14.5px;
  font-weight: 700;
  color: var(--el-text-color-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-proj-sub {
  font-size: 12px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  margin-top: 1px;
}
.ov-stack-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.ov-stack-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 8px;
  border-radius: 6px;
  font-size: 12px;
  font-weight: 500;
  background: var(--ferry-surface, var(--el-bg-color));
  border: 1px solid var(--el-border-color-lighter);
  color: var(--el-text-color-regular);
  white-space: nowrap;
}
.ov-stack-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex-shrink: 0;
}
.ov-stack-cnt {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
}
.ov-stack-hint {
  font-size: 11.5px;
  color: var(--el-text-color-placeholder);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-proj-foot {
  padding-top: 9px;
  border-top: 1px solid var(--el-border-color-lighter);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  min-height: 24px;
}
.ov-proj-last {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.ov-hover-actions {
  display: flex;
  align-items: center;
  gap: 5px;
  flex-shrink: 0;
  opacity: 0;
  transition: opacity 0.14s ease;
}
.ov-proj-card:hover .ov-hover-actions,
.ov-proj-card:focus-within .ov-hover-actions {
  opacity: 1;
}
.ov-mini-btn {
  padding: 2px 8px;
  border-radius: 6px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-light));
  background: var(--ferry-surface, var(--el-bg-color));
  color: var(--el-text-color-regular);
  font-size: 12px;
  line-height: 1.45;
  cursor: pointer;
  white-space: nowrap;
}
.ov-mini-btn:hover {
  border-color: var(--el-color-primary-light-5);
  color: var(--el-text-color-primary);
}
.ov-mini-btn.primary {
  background: var(--el-color-primary);
  border-color: var(--el-color-primary);
  color: var(--ferry-primary-fg, #fff);
}
.ov-mini-btn.primary:hover {
  filter: brightness(1.06);
}

/* ---------------- Row 1 Right：SSH 隧道面板 ---------------- */
.ov-tunnel-body {
  justify-content: center;
}
.ov-tunnel-empty {
  flex: 1;
  padding: 14px;
  border-radius: 10px;
  border: 1px dashed var(--ferry-stroke, var(--el-border-color));
  background: var(--el-fill-color-extra-light, var(--el-fill-color-lighter));
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.ov-tunnel-error {
  flex: 1;
  padding: 12px 14px;
  border-radius: 10px;
  border: 1px solid var(--el-color-danger-light-5);
  background: var(--el-color-danger-light-9);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.ov-tunnel-error-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-color-danger);
}
.ov-tunnel-error-sub {
  font-size: 12px;
  color: var(--el-text-color-regular);
  margin-top: 3px;
  overflow-wrap: anywhere;
  word-break: break-word;
}
.ov-tunnel-retry {
  flex-shrink: 0;
}
.ov-tunnel-loading {
  justify-content: center;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.ov-tunnel-empty-text {
  min-width: 0;
}
.ov-tunnel-empty-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-regular);
}
.ov-tunnel-empty-sub {
  font-size: 12px;
  color: var(--el-text-color-placeholder);
  margin-top: 3px;
}
.ov-tunnel-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
  flex: 1;
}
.ov-tunnel-item {
  padding: 10px 12px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-extra-light, var(--el-fill-color-lighter));
  cursor: pointer;
  display: flex;
  flex-direction: column;
  justify-content: center;
  gap: 5px;
  flex: 1;
  transition: border-color 0.14s, background-color 0.14s;
}
.ov-tunnel-item:hover {
  border-color: var(--el-color-primary-light-5);
  background: var(--ferry-surface-raised, var(--el-bg-color));
}
.ov-tunnel-row-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.ov-tunnel-ident {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}
.ov-tunnel-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-tunnel-route {
  font-size: 12px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-tunnel-more {
  margin-top: 6px;
  display: flex;
  justify-content: flex-end;
}

/* ---------------- 分段筛选条 ---------------- */
.ov-conn-controls {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.ov-conn-search {
  width: 152px;
}
.ov-seg {
  display: inline-flex;
  align-items: center;
  padding: 2px;
  border-radius: 8px;
  background: var(--el-fill-color-light);
  border: 1px solid var(--el-border-color-lighter);
  flex-shrink: 0;
}
.ov-seg-btn {
  padding: 3px 8px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  line-height: 1.3;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  white-space: nowrap;
}
.ov-seg-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex-shrink: 0;
}
.ov-seg-dot.danger {
  background: var(--el-color-danger);
}
.ov-seg-btn.icon-only {
  padding: 4px 6px;
}
.ov-seg-btn:hover {
  color: var(--el-text-color-primary);
}
.ov-seg-btn.active {
  background: var(--ferry-surface-raised, var(--el-bg-color));
  color: var(--el-text-color-primary);
  font-weight: 600;
  box-shadow: 0 1px 3px rgb(0 0 0 / 0.08);
}

/* ---------------- Row 2 Left：独立 SSH 紧凑列表（严格定列齐平、单行等高） ---------------- */
.ov-quad-conns {
  container-type: inline-size;
}
.ov-conn-table {
  display: flex;
  flex-direction: column;
  max-height: 540px;
  overflow-y: auto;
}
.ov-conn-row {
  display: grid;
  grid-template-columns: 8px minmax(110px, 1.15fr) minmax(130px, 1.05fr) 110px auto;
  align-items: center;
  gap: 8px;
  min-height: 44px;
  padding: 7px 14px;
  border-bottom: 1px solid var(--el-border-color-lighter);
  cursor: pointer;
  transition: background-color 0.14s;
}
@container (max-width: 580px) {
  .ov-conn-row {
    grid-template-columns: 8px minmax(0, 1fr) auto;
  }
  .ov-conn-row .ov-conn-addr,
  .ov-conn-row .ov-conn-tags {
    display: none;
  }
}
.ov-conn-row:last-child {
  border-bottom: 0;
}
.ov-conn-row:hover {
  background: var(--el-fill-color-extra-light, var(--el-fill-color-light));
}
.ov-conn-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-border-color);
}
.ov-conn-dot.online {
  background: var(--el-color-success);
}
.ov-conn-dot.connecting {
  background: var(--el-color-warning);
  animation: ov-pulse 1.1s ease-in-out infinite;
}
.ov-conn-name {
  font-size: 13px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.ov-conn-addr {
  font-size: 12px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.ov-conn-tags {
  display: inline-flex;
  align-items: center;
  justify-content: flex-end;
  gap: 4px;
  white-space: nowrap;
  flex-shrink: 0;
}
.ov-conn-auth {
  font-size: 12px;
  color: var(--el-text-color-placeholder);
  white-space: nowrap;
}
.ov-chip {
  display: inline-flex;
  align-items: center;
  padding: 2px 6px;
  border-radius: 5px;
  font-size: 11px;
  font-weight: 500;
  line-height: 1.35;
  flex-shrink: 0;
  white-space: nowrap;
}
.ov-chip.ok {
  background: var(--el-color-success-light-9);
  color: var(--el-color-success);
}
.ov-chip.warn {
  background: color-mix(in srgb, var(--el-color-warning) 14%, transparent);
  color: var(--el-color-warning);
}
.ov-chip.primary {
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
}

.ov-conn-ops {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
  white-space: nowrap;
}
.ov-op-btn {
  height: 26px;
  padding: 0 8px;
  border-radius: 6px;
  border: 1px solid var(--ferry-stroke, var(--el-border-color-light));
  background: var(--ferry-surface, var(--el-bg-color));
  color: var(--el-text-color-regular);
  font-size: 12px;
  display: inline-flex;
  align-items: center;
  gap: 4px;
  cursor: pointer;
  white-space: nowrap;
}
.ov-op-btn:hover {
  border-color: var(--el-color-primary-light-5);
  color: var(--el-color-primary);
  background: var(--ferry-surface-raised, var(--el-bg-color));
}
.ov-op-btn.icon {
  padding: 0 7px;
}
.ov-op-btn.ghost {
  border-color: transparent;
  background: transparent;
  padding: 0 6px;
  color: var(--el-text-color-secondary);
}
.ov-op-btn.ghost:hover {
  background: var(--el-fill-color-light);
  color: var(--el-text-color-primary);
}

/* ---------------- 独立 SSH 紧凑卡片 ---------------- */
.ov-conn-grid {
  padding: 12px;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(225px, 1fr));
  gap: 10px;
  max-height: 540px;
  overflow-y: auto;
}
.ov-conn-tile {
  padding: 11px 12px;
  border-radius: 10px;
  border: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-extra-light, var(--el-fill-color-lighter));
  display: flex;
  flex-direction: column;
  gap: 6px;
  cursor: pointer;
  transition: border-color 0.15s, background-color 0.15s;
}
.ov-conn-tile:hover {
  border-color: var(--el-color-primary-light-5);
  background: var(--ferry-surface-raised, var(--el-bg-color));
}
.ov-tile-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.ov-tile-badges {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}
.ov-tile-foot {
  margin-top: 2px;
  padding-top: 7px;
  border-top: 1px solid var(--el-border-color-lighter);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
}
.ov-tile-ops {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}

/* ---------------- Row 2 Right：最近任务时间轴（底边随左侧面板自适应齐平） ---------------- */
.ov-quad-tasks {
  min-height: 360px;
}
.ov-tasks-scroll-wrap {
  position: relative;
  flex: 1;
  min-height: 300px;
}
.ov-task-list {
  list-style: none;
  margin: 0;
  padding: 0;
  position: absolute;
  inset: 0;
  overflow-y: auto;
  overscroll-behavior: contain;
}
.ov-task-end {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 2px;
  padding: 10px 12px 12px;
  font-size: 11.5px;
  font-variant-numeric: tabular-nums;
  color: var(--el-text-color-placeholder);
}
@media (max-width: 1020px) {
  .ov-tasks-scroll-wrap {
    position: static;
    min-height: 0;
  }
  .ov-task-list {
    position: static;
    max-height: 440px;
  }
}
.ov-task-item {
  padding: 10px 14px;
  border-bottom: 1px solid var(--el-border-color-lighter);
  cursor: pointer;
  display: flex;
  flex-direction: column;
  gap: 5px;
  transition: background-color 0.14s;
}
.ov-task-item:last-child {
  border-bottom: 0;
}
.ov-task-item:hover {
  background: var(--el-fill-color-extra-light, var(--el-fill-color-light));
}
.ov-task-top {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}
.ov-task-left {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  min-width: 0;
  flex: 1;
}
.ov-task-left .t-dot {
  margin-top: 5px;
}
.ov-task-body {
  min-width: 0;
  flex: 1;
}
.ov-task-title-line {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: nowrap;
  min-width: 0;
}
.ov-task-title {
  font-size: 12.5px;
  font-weight: 600;
  color: var(--el-text-color-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.ov-proj-chip {
  padding: 0 5px;
  border-radius: 4px;
  font-size: 11px;
  line-height: 1.5;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-secondary);
  flex-shrink: 0;
  white-space: nowrap;
}
.ov-task-target {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  margin-top: 2px;
}
.ov-task-right {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 1px;
  flex-shrink: 0;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.ov-task-status {
  font-size: 12px;
  font-weight: 600;
}
.ov-task-status.ok { color: var(--el-color-success); }
.ov-task-status.running { color: var(--el-color-primary); }
.ov-task-status.failed { color: var(--el-color-danger); }
.ov-task-status.canceling, .ov-task-status.cancelled, .ov-task-status.interrupted { color: var(--el-color-warning); }
.ov-task-ago {
  font-size: 11px;
  color: var(--el-text-color-placeholder);
}
.ov-task-running {
  padding-left: 16px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.ov-progress-track {
  height: 5px;
  border-radius: 99px;
  background: var(--el-fill-color-light);
  overflow: hidden;
}
.ov-progress-fill {
  height: 100%;
  border-radius: 99px;
  background: var(--el-color-primary);
  background-image: linear-gradient(
    -45deg,
    rgb(255 255 255 / 0.24) 25%,
    transparent 25%,
    transparent 50%,
    rgb(255 255 255 / 0.24) 50%,
    rgb(255 255 255 / 0.24) 75%,
    transparent 75%,
    transparent
  );
  background-size: 20px 20px;
  animation: ov-bar-slide 0.8s linear infinite;
}
.ov-progress-fill.indeterminate {
  width: 45%;
  animation: ov-bar-indet 1.2s ease-in-out infinite;
}
@keyframes ov-bar-slide {
  from { background-position: 0 0; }
  to { background-position: 20px 0; }
}
@keyframes ov-bar-indet {
  0% { transform: translateX(-100%); }
  100% { transform: translateX(240%); }
}
.ov-task-step {
  font-size: 11.5px;
  color: var(--el-text-color-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ov-task-foot {
  padding-left: 16px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.ov-task-dur {
  font-size: 11px;
  font-variant-numeric: tabular-nums;
  color: var(--el-text-color-placeholder);
}
.ov-task-err {
  font-size: 11.5px;
  color: var(--el-color-danger);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.ov-retry-btn {
  border: 0;
  padding: 1px 4px;
  border-radius: 4px;
  background: transparent;
  color: var(--el-color-primary);
  font-size: 11.5px;
  display: inline-flex;
  align-items: center;
  gap: 3px;
  cursor: pointer;
  opacity: 0;
  transition: opacity 0.14s;
  white-space: nowrap;
}
.ov-task-item:hover .ov-retry-btn,
.ov-task-item:focus-within .ov-retry-btn {
  opacity: 1;
}
.ov-retry-btn:hover {
  background: var(--el-color-primary-light-9);
}

.ov-ellipsis {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.t-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-text-color-placeholder);
}
.t-dot.running { background: var(--el-color-primary); }
.t-dot.ok { background: var(--el-color-success); }
.t-dot.failed { background: var(--el-color-danger); }
.t-dot.canceling, .t-dot.cancelled, .t-dot.interrupted { background: var(--el-color-warning); }
</style>

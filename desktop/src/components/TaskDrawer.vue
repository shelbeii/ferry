<script setup lang="ts">
import { computed, h, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Loading, RefreshRight, Search } from '@element-plus/icons-vue'
import { tasks, taskHistoryWarning, drawerOpen, selectedTaskId as selectedId, loadTaskDetail, reconcileInstallTask, removeTasks, askFixParents, askPkgChanges, aiAskRequest, currentPath, selectProject, selinuxRequest, taskLineMeta, projects, connections, connectionsPath, CONN_PREFIX, type Task } from '../state'
import { bytes, call, evLabel, padWidth, type FerryLine, type DeployReport, type AppOutcome } from '../ferry'
import { selinuxCauseTitle } from '../selinux'
import { ElMessage, ElMessageBox, ElRadio, ElRadioGroup } from 'element-plus'
import { useTaskList } from '../taskList'
import { cancelEffect, computeVirtualLogWindow, dbImportFailureHint, formatTaskProgressSummary, importKind, LOG_ROW_EST, LOG_VIRTUAL_THRESHOLD, resolveTaskAiRoute, taskBadge, taskPhase, diagnosticTargets, diagnosticText, sqlImportSummary, progressPercent } from '../taskPolicy'

const { query, statusFilter, filteredTasks, visibleTasks, hasMore, reset, loadMore, reveal, ensureVisible } = useTaskList(tasks)
const selected = computed<Task | undefined>(() => {
  const id = selectedId.value
  if (id !== null) {
    const exact =
      visibleTasks.value.find((t) => t.id === id) ??
      filteredTasks.value.find((t) => t.id === id) ??
      tasks.find((t) => t.id === id)
    if (exact) return exact
  }
  return visibleTasks.value[0]
})
const sqlSummary = computed(() => sqlImportSummary(selected.value))
const listBox = ref<HTMLElement>()
let listResize: ResizeObserver | undefined
let listReady = false
let resettingList = false
let syncingFilter = 0

async function syncTaskList(opts: { preserveSelection: boolean }) {
  resettingList = true
  syncingFilter++
  try {
    reset()
    if (opts.preserveSelection) {
      if (!ensureVisible(selectedId.value)) {
        selectedId.value = visibleTasks.value[0]?.id ?? null
      }
    } else {
      reveal(selectedId.value)
      if (!visibleTasks.value.some((t) => t.id === selectedId.value)) {
        selectedId.value = visibleTasks.value[0]?.id ?? null
      }
    }
  } finally {
    syncingFilter--
  }
  await nextTick()
  const box = listBox.value
  if (box) {
    if (opts.preserveSelection) {
      const active = box.querySelector<HTMLElement>('.item.active')
      if (active) active.scrollIntoView({ block: 'nearest' })
      else box.scrollTop = 0
    } else {
      box.scrollTop = 0
    }
  }
  resettingList = false
}

// 外部指定选中任务时（如从总览点击某条失败任务）同步清掉冲突筛选并展开批次，避免 drawerOpen 先行重置将其覆盖。
watch(
  selectedId,
  (id) => {
    if (id === null) return
    syncingFilter++
    try {
      ensureVisible(id)
    } finally {
      syncingFilter--
    }
  },
  { flush: 'sync' },
)
watch(
  [query, statusFilter],
  () => {
    if (syncingFilter > 0) return
    void syncTaskList({ preserveSelection: false })
  },
  { flush: 'sync' },
)
watch(drawerOpen, (open) => {
  listReady = false
  if (open) void syncTaskList({ preserveSelection: true })
}, { immediate: true })
async function onDrawerOpened() {
  await syncTaskList({ preserveSelection: true })
  listReady = true
  void fillTaskViewport()
  if (followOutput.value) void followLatest()
}
function onTaskListScroll() {
  const box = listBox.value
  if (drawerOpen.value && listReady && !resettingList && box && box.scrollTop > 0 && box.scrollHeight - box.scrollTop - box.clientHeight <= 80) loadMore()
}
// 大窗口或列表变短后不足一屏时补齐，避免没有滚动条而无法继续加载。
let fillingList = false
async function fillTaskViewport() {
  if (fillingList) return
  fillingList = true
  try {
    await nextTick()
    const box = listBox.value
    while (drawerOpen.value && listReady && !resettingList && box && box.clientHeight > 0 && box.scrollHeight <= box.clientHeight && hasMore.value) {
      loadMore()
      await nextTick()
    }
  } finally {
    fillingList = false
  }
}
watch(listBox, (box) => {
  listResize?.disconnect()
  if (box) {
    listResize = new ResizeObserver(() => { void fillTaskViewport() })
    listResize.observe(box)
  }
})
watch([visibleTasks, drawerOpen], () => { void fillTaskViewport() })
onBeforeUnmount(() => {
  listResize?.disconnect()
  logResize?.disconnect()
  if (logScrollRaf) cancelAnimationFrame(logScrollRaf)
  clearLogScrollGuard()
})
watch(
  () => tasks.map((t) => t.id),
  () => { if (!tasks.some((t) => t.id === selectedId.value)) selectedId.value = visibleTasks.value[0]?.id ?? null },
)
// 以前的任务：选中时才读输出
watch(
  () => (drawerOpen.value ? selected.value : undefined),
  (t) => t && loadTaskDetail(t),
  { immediate: true },
)

const logBox = ref<HTMLElement>()
const followOutput = ref(true)
const logScrollTop = ref(0)
const logViewHeight = ref(360)
const measuredHeights = new Map<number, number>()
const measureVersion = ref(0)
let logScrollRaf = 0
let adjustClearRaf = 0
let adjustingLogScroll = false
let expectedScrollTop = 0
let lastObservedScrollTop = 0
let lastLogWidth = 0
let logResize: ResizeObserver | undefined

const recentStages = computed(() => {
  const s = selected.value
  if (!s) return []
  return s.recentSteps ?? s.lines.filter((l) => l.kind === 'step' && l.msg).slice(-5)
})

const virtualLog = computed(() => {
  void measureVersion.value
  const all = selected.value?.lines ?? []
  const win = computeVirtualLogWindow({
    count: all.length,
    viewHeight: logViewHeight.value,
    scrollTop: logScrollTop.value,
    followOutput: followOutput.value,
    getRowHeight: (i) => {
      const line = all[i]
      return line ? (measuredHeights.get(taskLineMeta(line).uid) ?? LOG_ROW_EST) : LOG_ROW_EST
    },
  })
  return {
    start: win.start,
    items: all.slice(win.start, win.end),
    padTop: win.padTop,
    padBottom: win.padBottom,
    offsets: win.offsets,
  }
})

function clearLogScrollGuard() {
  adjustingLogScroll = false
  if (adjustClearRaf) {
    cancelAnimationFrame(adjustClearRaf)
    adjustClearRaf = 0
  }
}

function setLogScrollTop(top: number) {
  const box = logBox.value
  if (!box) return
  const prevTop = box.scrollTop
  box.scrollTop = Math.max(0, top)
  const nextTop = box.scrollTop
  logScrollTop.value = nextTop
  lastObservedScrollTop = nextTop
  if (nextTop === prevTop) return
  expectedScrollTop = nextTop
  adjustingLogScroll = true
  if (adjustClearRaf) cancelAnimationFrame(adjustClearRaf)
  adjustClearRaf = requestAnimationFrame(() => {
    adjustClearRaf = 0
    adjustingLogScroll = false
  })
}

function measureVisibleLogRows() {
  const box = logBox.value
  const lines = selected.value?.lines
  if (!box || typeof box.querySelectorAll !== 'function' || !lines || lines.length <= LOG_VIRTUAL_THRESHOLD) return
  const win = virtualLog.value
  const offsets = win.offsets
  const rowEls = box.querySelectorAll<HTMLElement>('[data-log-uid]')
  if (!rowEls.length) return
  let changed = false
  let deltaAbove = 0
  const currentTop = box.scrollTop
  for (const el of rowEls) {
    const uid = Number(el.dataset.logUid)
    const idx = Number(el.dataset.logIdx)
    if (!Number.isFinite(uid) || !Number.isFinite(idx)) continue
    const h = el.getBoundingClientRect().height || el.offsetHeight
    if (!Number.isFinite(h) || h <= 0) continue
    const prev = measuredHeights.get(uid) ?? LOG_ROW_EST
    if (Math.abs(prev - h) >= 0.5) {
      measuredHeights.set(uid, h)
      changed = true
      if (!followOutput.value && offsets && idx >= 0 && idx < lines.length && offsets[idx] < currentTop) {
        deltaAbove += h - prev
      }
    }
  }
  if (!changed) return
  measureVersion.value++
  if (!followOutput.value && deltaAbove !== 0) {
    setLogScrollTop(currentTop + deltaAbove)
  }
}

watch(
  [() => virtualLog.value.start, () => virtualLog.value.items.length, () => selected.value?.id],
  () => {
    measureVisibleLogRows()
  },
  { flush: 'post' },
)

watch(logBox, (el) => {
  logResize?.disconnect()
  if (el) {
    logViewHeight.value = el.clientHeight || 360
    lastLogWidth = el.clientWidth
    logResize = new ResizeObserver(() => {
      logViewHeight.value = el.clientHeight || logViewHeight.value
      if (el.clientWidth > 0 && lastLogWidth > 0 && Math.abs(el.clientWidth - lastLogWidth) >= 2) {
        lastLogWidth = el.clientWidth
        measuredHeights.clear()
        measureVersion.value++
        void nextTick(measureVisibleLogRows)
      } else if (el.clientWidth > 0) {
        lastLogWidth = el.clientWidth
      }
    })
    logResize.observe(el)
  }
})

watch(() => selected.value?.id, () => {
  clearLogScrollGuard()
  measuredHeights.clear()
  measureVersion.value++
  logScrollTop.value = 0
  lastObservedScrollTop = 0
  followOutput.value = true
  void followLatest()
})
function onOutputScroll() {
  const box = logBox.value
  if (!box) return
  const currentTop = box.scrollTop
  if (adjustingLogScroll) {
    clearLogScrollGuard()
    if (Math.abs(currentTop - expectedScrollTop) <= 2) {
      logScrollTop.value = currentTop
      lastObservedScrollTop = currentTop
      return
    }
  }
  const distFromBottom = box.scrollHeight - currentTop - box.clientHeight
  const wasFollowing = followOutput.value
  if (distFromBottom >= 48) {
    followOutput.value = false
  } else if (followOutput.value || currentTop > lastObservedScrollTop) {
    // 仅在用户主动向下滚到底部时恢复跟尾，防止高度收缩触发浏览器截断 scrollTop 时反向弹回底部
    followOutput.value = true
  }
  lastObservedScrollTop = currentTop
  if (wasFollowing && !followOutput.value) {
    logScrollTop.value = currentTop
  }
  if (!logScrollRaf) {
    logScrollRaf = requestAnimationFrame(() => {
      logScrollRaf = 0
      if (logBox.value) logScrollTop.value = logBox.value.scrollTop
    })
  }
}
async function followLatest() {
  followOutput.value = true
  await nextTick()
  measureVisibleLogRows()
  await nextTick()
  if (logBox.value && followOutput.value) {
    setLogScrollTop(logBox.value.scrollHeight)
  }
}
watch(
  () => selected.value?.received ?? selected.value?.lines.length, // 行数到上限后不再变：看收到的总行数
  async () => {
    await nextTick()
    measureVisibleLogRows()
    if (logBox.value && followOutput.value) {
      setLogScrollTop(logBox.value.scrollHeight)
    }
  },
)

const switching = ref(false)
const cancelling = ref(new Set<number>())
async function cancelTask(t: Task) {
  if (!t.kill || t.canceling || cancelling.value.has(t.id)) return
  cancelling.value.add(t.id)
  try { await t.kill() } catch (e) { ElMessage.error((e as Error).message) } finally { cancelling.value.delete(t.id) }
}

/** java 版本不够：改写配置让应用用 Ferry 提供的 JDK，然后重新执行这个部署 */
async function useRuntime(t: Task) {
  const d = t.detail
  if (!d?.app || !d.need || !t.config) return
  switching.value = true
  try {
    await call(['runtime', 'use', d.app, '--java', String(d.need), '-c', t.config])
    ElMessage.success(`已切换到 Ferry 提供的 JDK ${d.need}，请重新审阅部署`)
    t.review?.()
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    switching.value = false
  }
}

/** 运行用户进不了上级目录：确认后加上权限重新安装 */
async function fixParents(t: Task) {
  if (t.detail && (await askFixParents(t.detail))) t.retryWith?.(['--fix-parents'])
}

/** 装包会顺带改动已装的包：确认后接着安装 */
async function allowChanges(t: Task) {
  if (t.detail && (await askPkgChanges(t.detail))) t.retryWith?.(['--allow-changes'])
}

/** 操作被 SELinux 拦截：打开快捷处理弹窗，完成后可直接重试 */
function openSELinuxFix(t: Task) {
  const block = t.detail?.selinux
  const target = t.target || t.detail?.target
  if (!block || !target || !t.config) return
  const retryFn = t.retry ?? (t.retryWith ? () => t.retryWith!([]) : undefined)
  selinuxRequest.value = {
    config: t.config,
    target,
    block,
    status: block.status,
    retry: retryFn,
    editRetry: t.editRetry,
  }
}

function lineClass(l: FerryLine): string {
  if (l.kind === 'build') return 'ev-build'
  if (l.kind === 'step') return 'ev-step'
  if (l.kind === 'error' || l.level === 'error') return 'ev-error'
  if (l.kind === 'warn' || l.level === 'warn') return 'ev-warn'
  if (l.code === 'READY') return 'ev-ok'
  if (l.code === 'ROLLBACK') return 'ev-rollback'
  return ''
}

/** 预检等带修复建议的消息：「说明\n修复：命令」拆成两部分 */
function splitFix(l: FerryLine): [string, string] | undefined {
  if ((l.kind !== 'error' && l.kind !== 'warn') || !l.msg) return undefined
  const i = l.msg.indexOf('\n修复：')
  return i < 0 ? undefined : [l.msg.slice(0, i), l.msg.slice(i + 4)]
}

async function askAI(t: Task) {
  if (t.loaded === false) await loadTaskDetail(t)
  if (t.loaded === false) return
  const { options, unknown } = diagnosticTargets(t)
  if (!options.length) return ElMessage.info('没有需要核对的服务器')
  let target = options[0]
  if (unknown || options.length > 1) {
    const choice = ref('')
    const picked = await ElMessageBox.confirm(() => h(ElRadioGroup, {
      modelValue: choice.value, 'onUpdate:modelValue': value => { choice.value = String(value) },
    }, () => options.map(value => h(ElRadio, { key: value, value }, () => value))),
    unknown ? '结果待核对，请选择要排查的服务器' : '多台失败，请选择要排查的服务器', {
      confirmButtonText: '预览日志', beforeClose(action, _instance, done) {
        if (action === 'confirm' && !options.includes(choice.value)) return ElMessage.warning('请选择服务器')
        done()
      },
    }).then(() => true, () => false)
    if (!picked || !options.includes(choice.value)) return
    target = choice.value
  }
  const routeCtx = () => ({
    projects: projects.value,
    connections: connections.value,
    connectionsPath: connectionsPath.value,
    connPrefix: CONN_PREFIX,
  })
  const preRoute = resolveTaskAiRoute(t.config, target, routeCtx())
  if (preRoute.kind === 'missing') {
    ElMessage.warning(preRoute.reason)
    return
  }
  const text = diagnosticText(t, target, lineText)
  const confirmed = await ElMessageBox.confirm(text, `发给 AI 前确认 · ${target}`, {
    customClass: 'task-ai-preview', confirmButtonText: '发送给 AI', cancelButtonText: '返回',
  }).then(() => true, () => false)
  if (!confirmed) return
  const route = resolveTaskAiRoute(t.config, target, routeCtx())
  if (route.kind === 'missing') {
    ElMessage.warning(route.reason)
    return
  }
  if (currentPath.value !== route.routePath) await selectProject(route.routePath)
  aiAskRequest.value = { config: route.config, target: route.target, text }
  drawerOpen.value = false
}

function lineText(l: FerryLine): string {
  if (l.kind === 'event') return `${padWidth(evLabel(l.code), 8)} ${padWidth(l.app || '-', 12)} ${l.msg ?? ''}`
  if (l.kind === 'step') return `==> ${l.msg}`
  return l.msg ?? ''
}

/** 今天的只显示时间；以前的（任务记录里的）带上日期 */
function clock(ts: number): string {
  const d = new Date(ts)
  if (d.toDateString() === new Date().toDateString()) return d.toLocaleTimeString()
  return `${d.getMonth() + 1}-${d.getDate()} ${d.toLocaleTimeString()}`
}

// 仅抽屉打开且有进行中任务时每秒刷新（计时、无输出提示），关闭或空闲时不空跑定时器
const now = ref(Date.now())
const hasRunning = computed(() => tasks.some((t) => t.status === 'running'))
watch([drawerOpen, hasRunning], ([open, running], _, onCleanup) => {
  if (!open) return
  now.value = Date.now()
  if (!running) return
  const timer = window.setInterval(() => { if (!document.hidden) now.value = Date.now() }, 1000)
  onCleanup(() => clearInterval(timer))
}, { immediate: true })

function dur(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000))
  return s >= 60 ? `${Math.floor(s / 60)}分${s % 60}秒` : `${s}秒`
}

function elapsed(t: Task): string {
  return dur((t.endedAt ?? now.value) - t.startedAt)
}

/** 多久没有新输出（秒） */
const idle = computed(() => (selected.value && selected.value.status === 'running' ? Math.floor((now.value - selected.value.lastAt) / 1000) : 0))

function progressSummary(t: Task, p: NonNullable<Task['progress']>): string {
  return formatTaskProgressSummary(t, p, bytes)
}



// 部署结果：每个目标一张表
const reports = computed<DeployReport[]>(() => {
  const d = selected.value?.data
  return Array.isArray(d) && d.length > 0 && typeof d[0] === 'object' && d[0] !== null && 'release' in d[0] ? (d as DeployReport[]) : []
})
const outcomes = computed<AppOutcome[]>(() => {
  const d = selected.value?.data
  return Array.isArray(d) && d.length > 0 && typeof d[0] === 'object' && d[0] !== null && 'result' in d[0] && !('release' in d[0] && 'git' in d[0])
    ? (d as AppOutcome[])
    : []
})

function resultType(r: string): 'success' | 'danger' | 'warning' | 'info' {
  if (r === 'OK') return 'success'
  if (r === 'FAILED' || r === 'ROLLBACK_FAILED') return 'danger'
  if (r === 'ROLLED_BACK' || r === 'SKIPPED' || r === 'REVERTED') return 'warning'
  return 'info'
}

// 说明：agent 没给说明时（成功的启停等），按任务和结果补一句
const resultText: Record<string, string> = {
  FAILED: '失败',
  ROLLED_BACK: '新版本没有就绪，已切回上一版本',
  ROLLBACK_FAILED: '失败，切回上一版本也失败了：请查看上面的输出',
  SKIPPED: '跳过',
  REVERTED: '部署成功后，因为别的服务器失败，已回滚到部署前的版本',
}
function explain(o: AppOutcome): string {
  if (o.msg) return o.msg
  if (o.result !== 'OK') return resultText[o.result] ?? ''
  const t = selected.value?.title ?? ''
  const rel = o.release ? `：${o.release}` : ''
  if (t.startsWith('停止')) return '已停止'
  if (t.startsWith('启动')) return '已启动，运行正常'
  if (t.startsWith('重启')) return '已重启，运行正常'
  if (t.startsWith('回滚')) return `已回滚${rel}`
  if (t.startsWith('部署')) {
    let ready = ''
    if (o.readySec) ready = o.prevReadySec ? `，启动用了 ${o.readySec} 秒（上次 ${o.prevReadySec} 秒）` : `，启动用了 ${o.readySec} 秒`
    if (o.errorLines) ready += o.prevErrorLines !== undefined && o.prevErrorLines >= 0 ? `，启动时 ${o.errorLines} 行错误（上次 ${o.prevErrorLines} 行）` : `，启动时 ${o.errorLines} 行错误`
    return `已部署${rel}${ready}`
  }
  return '完成'
}

const clearingFinished = ref(false)

/** 已完成（含失败、中断）的从面板和任务记录里一起删掉 */
async function clearFinished() {
  if (clearingFinished.value) return
  const finished = tasks.filter((t) => t.status !== 'running')
  if (!finished.length) return

  clearingFinished.value = true
  try {
    const action = await ElMessageBox.confirm(
      `将删除全部 ${finished.length} 条已结束任务记录，包括失败和中断的任务。删除后无法恢复。`,
      '清除已完成任务',
      { type: 'warning', confirmButtonType: 'danger', confirmButtonText: '确认清除', cancelButtonText: '取消', autofocus: false },
    ).catch(() => 'cancel')
    if (action === 'confirm') await removeTasks(finished)
  } catch (e) {
    ElMessage.error(`删除任务记录失败：${(e as Error).message}`)
  } finally {
    clearingFinished.value = false
  }
}
</script>

<template>
  <el-drawer v-model="drawerOpen" title="任务中心" size="min(1080px, 94vw)" direction="rtl" append-to-body @opened="onDrawerOpened">
    <div class="wrap">
      <div class="list">
        <el-alert v-if="taskHistoryWarning" type="warning" :title="taskHistoryWarning" :closable="false" />
        <div class="list-head">
          <span class="muted task-count" aria-live="polite">已加载 {{ visibleTasks.length }} / {{ filteredTasks.length }} 个</span>
          <el-button text size="small" :disabled="clearingFinished || !tasks.some((t) => t.status !== 'running')" @click="clearFinished">清除已完成</el-button>
        </div>
        <el-input v-model="query" :prefix-icon="Search" placeholder="搜索任务或服务器" clearable size="small" aria-label="搜索任务" />
        <el-select v-model="statusFilter" size="small" class="task-filter" aria-label="任务状态"><el-option label="全部任务" value="all" /><el-option label="进行中" value="running" /><el-option label="失败" value="failed" /><el-option label="已结束" value="finished" /></el-select>
        <div ref="listBox" class="task-list" role="region" aria-label="任务列表" tabindex="0" @scroll.passive="onTaskListScroll">
          <div
            v-for="t in visibleTasks"
            :key="t.id"
            class="item"
            :class="{ active: selected && t.id === selected.id }"
            @click="selectedId = t.id"
            role="button"
            :aria-pressed="selected?.id === t.id"
            tabindex="0"
            @keydown.enter="selectedId = t.id"
            @keydown.space.prevent="selectedId = t.id"
          >
            <div class="item-title">{{ t.title }}</div>
            <div class="item-meta">
              <el-tag size="small" :type="taskBadge(t).type"><el-icon v-if="taskBadge(t).state === 'running'" class="spin"><Loading /></el-icon>{{ taskBadge(t).label }}</el-tag>
              <span class="muted">{{ clock(t.startedAt) }} · {{ elapsed(t) }}</span>
            </div>
          </div>
          <el-empty v-if="!filteredTasks.length" :description="tasks.length ? '没有匹配的任务' : '还没有任务'" :image-size="50" />
          <div v-else class="list-end">
            <template v-if="hasMore"><span>向下滚动加载更多</span><el-button link type="primary" size="small" @click="loadMore">继续加载</el-button></template>
            <span v-else>已加载全部 {{ filteredTasks.length }} 个任务</span>
          </div>
        </div>
      </div>
      <div v-if="selected" class="detail">
        <div class="detail-head">
          <strong>{{ selected.title }}</strong>
          <el-button
            v-if="selected.kill"
            size="small"
            type="danger"
            plain
            :loading="Boolean(selected.canceling || cancelling.has(selected.id))"
            :disabled="Boolean(selected.canceling || cancelling.has(selected.id))"
            @click="cancelTask(selected)"
          >{{ selected.canceling || cancelling.has(selected.id) ? '正在停止…' : '取消任务' }}</el-button>
        </div>
        <div class="detail-meta"><el-tag :type="taskBadge(selected).type" size="small">{{ taskBadge(selected).label }}</el-tag><span>{{ clock(selected.startedAt) }} · 用时 {{ elapsed(selected) }}</span><span v-if="selected.target" class="mono">{{ selected.target }}</span></div>
        <div v-if="selected.release" class="mono">部署版本 {{ selected.release }}</div>
        <div v-if="sqlSummary" class="tip">{{ sqlSummary }}</div>
        <el-alert v-if="selected.saveError" type="warning" :title="selected.saveError" :closable="false" />
        <el-alert v-if="selected.detailLoadError" :title="selected.detailLoadError" type="error" :closable="false"><el-button link type="primary" @click="loadTaskDetail(selected)">重新读取</el-button></el-alert>
        <el-button v-if="selected.installId && (selected.status === 'interrupted' || selected.status === 'failed')" link type="primary" @click="reconcileInstallTask(selected)">查询服务器安装状态</el-button>
        <el-alert
          v-if="selected.kill || selected.cancelled || selected.status === 'interrupted'"
          type="info"
          :closable="false"
          show-icon
          :title="cancelEffect(selected)"
          class="tip"
        />
        <!-- 进行中：当前在做什么、这一步已用时间；上传时显示速度与剩余时间 -->
        <div v-if="selected.status === 'running'" class="live">
          <div class="live-head">
            <el-icon class="spin live-icon"><Loading /></el-icon>
            <!-- 步骤文字占满剩余宽度、过长省略（悬停看全文）；右侧时间固定不折行、不被挤压 -->
            <el-tooltip :show-after="HOVER_DELAY" :content="selected.step?.text || '进行中'" placement="bottom">
              <span class="live-step">{{ selected.step?.text || '进行中' }}</span>
            </el-tooltip>
            <span class="live-time">
              <span>{{ selected.step ? dur(now - selected.step.at) : '' }}</span>
              <span v-if="selected.step?.waitMax">／最多 {{ selected.step.waitMax }} 秒</span>
              <span class="sep">·</span>
              <span>共 {{ elapsed(selected) }}</span>
            </span>
          </div>
          <template v-if="selected.progress">
            <el-progress
              v-if="selected.progress.total > 0"
              :percentage="progressPercent(selected.progress.done, selected.progress.total)"
              :stroke-width="16"
              text-inside
              striped
              striped-flow
              :duration="12"
            />
            <div v-else class="pulse"><span /></div>
            <div class="muted mono live-sub">
              {{ progressSummary(selected, selected.progress) }}
            </div>
          </template>
          <div v-else class="pulse"><span /></div>
          <div v-if="idle >= 20" class="idle">
            已 {{ idle }} 秒没有新输出——仍在进行（例如等待服务启动、服务器处理大文件）。如果长时间没有变化，可以取消后查看日志。
          </div>
        </div>
        <div v-if="(selected.targetStates?.length ?? 0) > 0" class="target-states" aria-label="各服务器进度">
          <el-tooltip
            v-for="ts in selected.targetStates"
            :key="ts.target"
            :show-after="HOVER_DELAY"
            :content="ts.msg || taskPhase(selected, ts.phase).label"
            placement="top"
          >
            <span class="target-chip" :class="taskPhase(selected, ts.phase).tone">
              <i class="dot" />
              <b class="mono">{{ ts.target }}</b>
              <span>{{ taskPhase(selected, ts.phase).label }}</span>
            </span>
          </el-tooltip>
        </div>
        <div v-if="recentStages.length" class="task-stages" aria-label="最近执行阶段"><div v-for="(stage, i) in recentStages" :key="i" :class="{ current: i === recentStages.length - 1 && selected.status === 'running' }"><span>{{ String(i + 1).padStart(2, '0') }}</span><b>{{ stage.msg }}</b></div></div>
        <div class="output-heading"><span>执行输出</span><el-button size="small" text :type="followOutput ? 'primary' : 'warning'" @click="followLatest">{{ followOutput ? '跟随最新输出' : '已暂停滚动 · 回到最新' }}</el-button></div>
        <div ref="logBox" class="log mono" role="region" aria-label="任务执行输出" tabindex="0" @scroll.passive="onOutputScroll">
          <div v-if="selected.loadingDetail" class="muted" role="status">正在读取任务输出…</div>
          <div v-else-if="!selected.lines.length" class="muted">{{ selected.status === 'running' ? '等待任务输出…' : '没有保留执行输出' }}</div>
          <template v-else>
            <div v-if="virtualLog.padTop > 0" :style="{ height: `${virtualLog.padTop}px` }" aria-hidden="true" />
            <div
              v-for="(l, i) in virtualLog.items"
              :key="taskLineMeta(l).uid"
              :data-log-uid="taskLineMeta(l).uid"
              :data-log-idx="virtualLog.start + i"
              :class="[lineClass(l), { 'has-fix': !!taskLineMeta(l).fix }]"
            >
              <template v-if="taskLineMeta(l).fix">
                <span class="tag">{{ l.kind === 'warn' ? '提示' : '问题' }}</span>{{ taskLineMeta(l).fix![0] }}
                <span class="fix"><span class="tag">修复</span>{{ taskLineMeta(l).fix![1] }}</span>
              </template>
              <template v-else>{{ lineText(l) }}</template>
            </div>
            <div v-if="virtualLog.padBottom > 0" :style="{ height: `${virtualLog.padBottom}px` }" aria-hidden="true" />
          </template>
        </div>
        <el-alert
          v-if="selected.error"
          :type="selected.cancelled || selected.status === 'interrupted' ? 'warning' : 'error'"
          :title="selected.error"
          :closable="false"
          show-icon
          class="tip"
        />
        <el-alert v-if="selected.reviewHint" :title="selected.reviewHint" type="info" :closable="false" />
        <el-alert v-if="selected.status === 'failed' && !!importKind(selected) && !selected.cancelled" :title="dbImportFailureHint(selected)" type="warning" :closable="false" />
        <div v-if="(selected.status === 'failed' || selected.status === 'interrupted') && (selected.review || selected.editRetry || selected.retry || (selected.config && selected.target))" class="tip">
          <!-- 自定义安装失败后：带回全部表单参数和诊断信息，修改后再装 -->
          <el-button v-if="selected.editRetry" size="small" type="primary" @click="selected.editRetry()">修改配置并重新安装</el-button>
          <el-button v-if="selected.review" size="small" type="primary" @click="selected.review()">重新审阅部署</el-button>
          <el-button v-if="selected.retry" size="small" :type="selected.editRetry ? 'default' : 'primary'" :icon="RefreshRight" @click="selected.retry()">{{ selected.operation === 'db backup' ? '仅重做备份，不还原' : '重试' }}</el-button>
          <el-button v-if="selected.config && selected.target" size="small" type="warning" plain @click="askAI(selected)">让 AI 看看为什么失败</el-button>
        </div>
        <el-alert v-if="selected.detail?.kind === 'blocked-dirs' && selected.retryWith" type="info" :closable="false" show-icon class="tip">
          <template #title>
            可以给运行用户 {{ selected.detail.user }} 加上进入 {{ selected.detail.dirs?.join('、') }} 的权限（只能进入，看不到里面有哪些文件），然后接着安装
          </template>
          <el-button type="primary" size="small" class="fix-btn" @click="fixParents(selected)">加上权限并继续安装</el-button>
        </el-alert>
        <el-alert v-if="selected.detail?.kind === 'pkg-changes' && selected.retryWith" type="warning" :closable="false" show-icon class="tip">
          <template #title>装 {{ selected.detail.packages?.join(' ') }} 会顺带改动已装的包：{{ selected.detail.changes?.join('、') }}</template>
          <el-button type="primary" size="small" class="fix-btn" @click="allowChanges(selected)">同意并继续安装</el-button>
        </el-alert>
        <el-alert v-if="selected.detail?.kind === 'java-mismatch' && selected.config && selected.review" type="info" :closable="false" show-icon class="tip">
          <template #title>
            可以改用 Ferry 提供的 JDK {{ selected.detail.need }}：部署时自动下载（本机已有就不下载）并上传到服务器，
            配置里 {{ selected.detail.app }} 的 java 换成 runtime: {java: {{ selected.detail.need }}}
          </template>
          <el-button type="primary" size="small" :loading="switching" class="fix-btn" @click="useRuntime(selected)">
            改用 JDK {{ selected.detail.need }} 并重新审阅部署
          </el-button>
        </el-alert>
        <el-alert v-if="selected.detail?.kind === 'selinux-blocked' && selected.detail.selinux && selected.config && (selected.target || selected.detail.target)" type="warning" :closable="false" show-icon class="tip">
          <template #title>
            {{ selinuxCauseTitle(selected.detail.selinux.cause) }}：{{ selected.detail.selinux.summary }}
          </template>
          <el-button type="primary" size="small" class="fix-btn" @click="openSELinuxFix(selected)">
            {{ selected.retry || selected.retryWith ? '快速处理 SELinux 并重试' : '快速处理 SELinux' }}
          </el-button>
        </el-alert>
        <div v-for="r in reports" :key="r.target" class="result">
          <div class="muted">
            {{ r.target }} · 版本 {{ r.release }} · 上传 {{ bytes(r.upload) }}（全量 {{ bytes(r.total) }}）
            <span v-if="r.error" class="bad">· 失败：{{ r.error }}</span>
            <span v-if="r.reverted">· 已回滚到部署前的版本</span>
            <span v-if="r.traffic === 'restored'">· 已恢复流量</span>
            <span v-else-if="r.traffic === 'drained'" class="bad">· 仍处于摘流状态</span>
            <span v-else-if="r.traffic === 'unknown'" class="bad">· 流量状态待核实</span>
            <div v-for="issue in r.recoveryIssues" :key="issue" class="bad">{{ issue }}</div>
          </div>
          <el-table :data="r.apps ?? []" size="small" border>
            <el-table-column prop="app" label="应用" width="140" />
            <el-table-column label="结果" width="140">
              <template #default="{ row }"><el-tag :type="resultType(row.result)" size="small">{{ row.result }}</el-tag></template>
            </el-table-column>
            <el-table-column label="说明">
              <template #default="{ row }">{{ explain(row) }}</template>
            </el-table-column>
          </el-table>
        </div>
        <el-table v-if="outcomes.length" :data="outcomes" size="small" border class="result">
          <el-table-column prop="app" label="应用" width="140" />
          <el-table-column label="结果" width="140">
            <template #default="{ row }"><el-tag :type="resultType(row.result)" size="small">{{ row.result }}</el-tag></template>
          </el-table-column>
          <el-table-column label="说明">
            <template #default="{ row }">{{ explain(row) }}</template>
          </el-table-column>
        </el-table>
      </div>
    </div>
  </el-drawer>
</template>

<style scoped>
.result .bad { color: var(--el-color-danger); }
.task-stages { display: flex; overflow-x: auto; overflow-y: hidden; border: 1px solid var(--ferry-stroke); border-radius: 9px; background: var(--el-fill-color-light); padding: 12px; gap: 12px; }
.task-stages > div { display: flex; flex: 1; flex-direction: column; min-width: 90px; gap: 7px; color: var(--el-text-color-secondary); }
.task-stages span { font-size: 10px; letter-spacing: 1px; }
.task-stages b { font-size: 11px; font-weight: 500; line-height: 1.5; }
.task-stages .current { color: var(--el-color-primary); }
.output-heading { display: flex; align-items: center; justify-content: space-between; gap: 12px; font-size: 11px; color: var(--el-text-color-secondary); }
.detail-meta { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; color: var(--el-text-color-secondary); font-size: 12px; }
.task-filter { width: 100%; margin: 8px 0; }
.wrap {
  display: flex;
  gap: 12px;
  height: 100%;
  min-height: 0;
  container: tasks / inline-size;
}
.list {
  width: 210px;
  flex-shrink: 0;
  display: flex;
  flex-direction: column;
  min-height: 0;
  border-right: 1px solid var(--el-border-color-lighter);
  padding-right: 8px;
}
.list > .el-input, .task-filter, .list-head { flex-shrink: 0; }
.task-list { flex: 1; min-height: 0; overflow-y: auto; overscroll-behavior: contain; }
.task-list:focus-visible, .item:focus-visible, .log:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: -2px;
}
.task-count { font-size: 12px; white-space: nowrap; font-variant-numeric: tabular-nums; }
.list-end { display: flex; flex-direction: column; align-items: center; gap: 4px; padding: 12px 4px; font-size: 12px; color: var(--el-text-color-secondary); }
.list-head {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 6px;
}
.item {
  padding: 8px;
  border-radius: 6px;
  cursor: pointer;
  margin-bottom: 4px;
}
.item:hover {
  background: var(--el-fill-color-light);
}
.item.active {
  background: var(--el-color-primary-light-9);
}
.item-title {
  font-size: 13px;
  margin-bottom: 4px;
  word-break: break-all;
}
.item-meta {
  display: flex;
  gap: 6px;
  align-items: center;
  font-size: 12px;
}
.detail {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 8px;
  overflow-y: auto;
  padding: 2px;
}
.detail-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
}
.detail-head strong { overflow-wrap: anywhere; }
.detail-head .el-button { flex-shrink: 0; }
@container tasks (max-width: 760px) {
  .list { width: 170px; }
  .item-meta { flex-wrap: wrap; }
  .live-head { flex-wrap: wrap; }
  .live-time { margin-left: 24px; }
}
.live {
  flex-shrink: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 12px;
  border-radius: 6px;
  background: var(--el-color-primary-light-9);
  border: 1px solid var(--el-color-primary-light-7);
}
.live-head {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
}
.live-icon {
  color: var(--el-color-primary);
  font-size: 16px;
}
.live-step {
  flex: 1;
  min-width: 0;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.live-time {
  flex-shrink: 0;
  white-space: nowrap;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}
.live-time .sep {
  margin: 0 6px;
}
.live-sub {
  font-size: 12px;
}
/* 没有进度可显示时的「仍在进行」动画条 */
.pulse {
  position: relative;
  height: 4px;
  overflow: hidden;
  border-radius: 2px;
  background: var(--el-color-primary-light-8);
}
.pulse span {
  position: absolute;
  top: 0;
  left: -40%;
  width: 40%;
  height: 100%;
  border-radius: 2px;
  background: var(--el-color-primary);
  animation: pulse 1.4s ease-in-out infinite;
}
@keyframes pulse {
  to {
    left: 100%;
  }
}
.idle {
  font-size: 12px;
  color: var(--el-color-warning);
}
.spin {
  animation: spin 1s linear infinite;
}
@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}
.running-tag :deep(.el-tag__content) {
  display: inline-flex;
  align-items: center;
  gap: 3px;
}
.fix-btn {
  margin-top: 6px;
}
.log {
  flex: 1;
  min-height: 200px;
  overflow: auto;
  background: #0f172a;
  color: #e2e8f0;
  border-radius: 6px;
  padding: 10px 12px;
  white-space: pre-wrap;
  word-break: break-all;
  line-height: 1.55;
}
.log .ev-build {
  color: #94a3b8;
}
.log .ev-step {
  color: #7dd3fc;
}
.log .ev-error {
  color: #fca5a5;
}
.log .has-fix {
  margin: 6px 0;
  padding: 8px 10px;
  border-radius: 4px;
  background: rgba(248, 113, 113, 0.08);
  border-left: 3px solid #f87171;
  font-family: var(--el-font-family);
  line-height: 1.7;
}
.log .ev-warn.has-fix {
  background: rgba(252, 211, 77, 0.08);
  border-left-color: #fcd34d;
}
.log .has-fix .fix {
  display: block;
  margin-top: 4px;
  color: #bbf7d0;
  font-family: 'Cascadia Mono', Consolas, monospace;
}
.log .has-fix .tag {
  display: inline-block;
  margin-right: 8px;
  padding: 0 6px;
  border-radius: 3px;
  font-size: 12px;
  line-height: 18px;
  background: rgba(255, 255, 255, 0.12);
  color: #fff;
}
.log .ev-warn {
  color: #fcd34d;
}
.log .ev-ok {
  color: #86efac;
}
.log .ev-rollback {
  color: #d8b4fe;
}
.tip {
  flex-shrink: 0;
}
/* 多行的错误（如本机哪些进程占着要构建的 jar）按行显示 */
.tip :deep(.el-alert__title) {
  white-space: pre-wrap;
}
.result {
  margin-top: 4px;
}
.target-states {
  flex-shrink: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  padding: 6px 8px;
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  background: var(--el-fill-color-lighter);
}
.target-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 8px;
  border-radius: 999px;
  font-size: 12px;
  line-height: 1.5;
  border: 1px solid var(--el-border-color-light);
  background: var(--el-bg-color);
  color: var(--el-text-color-regular);
}
.target-chip .dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-text-color-placeholder);
}
.target-chip.active {
  border-color: var(--el-color-primary-light-5);
  color: var(--el-color-primary);
}
.target-chip.active .dot {
  background: var(--el-color-primary);
  animation: chip-pulse 1.2s ease-in-out infinite alternate;
}
.target-chip.ok {
  border-color: var(--el-color-success-light-5);
  color: var(--el-color-success);
}
.target-chip.ok .dot {
  background: var(--el-color-success);
}
.target-chip.bad {
  border-color: var(--el-color-danger-light-5);
  color: var(--el-color-danger);
}
.target-chip.bad .dot {
  background: var(--el-color-danger);
}
.target-chip.warn {
  border-color: var(--el-color-warning-light-5);
  color: var(--el-color-warning);
}
.target-chip.warn .dot {
  background: var(--el-color-warning);
}
.target-chip.idle {
  color: var(--el-text-color-secondary);
}
@keyframes chip-pulse {
  from { opacity: .35; }
  to { opacity: 1; }
}
</style>

<style>
.task-ai-preview .el-message-box__message { white-space: pre-wrap; overflow: auto; max-height: 55vh; overflow-wrap: anywhere; }
</style>

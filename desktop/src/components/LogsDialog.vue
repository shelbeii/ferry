<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Search, Close, Loading } from '@element-plus/icons-vue'
import { bytes, ferryRaw, time, type LogRun, type LogSearch, type Running } from '../ferry'
import { isTauri, pickSaveFile, saveLogFile } from '../platform'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { buildLogAiPrompt, createLogLineMatcher, filterLogLines, type LogLevelFilter } from '../aiRunbooks'

// release：打开时选中这个版本（从「版本/回滚」点进来）；不传 = 当前运行
const props = defineProps<{ config: string; target: string; app: string; release?: string; composeServices?: string[] }>()
const emit = defineEmits<{ close: []; askAi: [prompt: string] }>()

const visible = ref(true)
let disposed = false
const expandedLogs = ref(false)
// 显示的行：日志刷得很快时（每秒几百上千行）不能每来一行就重画一次，
// 新来的先放进 incoming，每 100 毫秒一起加进来；只保留最近 MAX 行，整段作为一块文字显示
const lines = shallowRef<string[]>([])
let incoming: string[] = []
let flushTimer: ReturnType<typeof setTimeout> | undefined
const paused = ref(false) // 暂停：新来的先攒着（最多 MAX 行），继续时再显示
const dropped = ref(0) // 暂停期间丢掉的行数
const buffered = ref(0)
const rate = ref(0) // 最近一秒来了多少行
let rateCount = 0
let rateTimer: ReturnType<typeof setInterval> | undefined
const stickBottom = ref(true) // 用户没往上翻时才自动滚到底
const follow = ref(true)
const file = ref(false)
const composeService = ref('')
const levelFilter = ref<LogLevelFilter>('all')
const quickFilter = ref('')
const path = ref('') // 日志文件：空 = diagLogs 指定的
const count = ref(300)
const error = ref('')
const box = ref<HTMLElement>()
let running: Running<void> | undefined
const MAX = 5000
// 读取中：从开始到最后几行都到了（持续输出时 ferry 给一个标记），期间显示在读什么、等了多久
const loading = ref(false)
const streaming = ref(false) // 还在持续输出（没有内容时显示「还没有新的输出」）
const disconnected = ref(false) // 持续跟随模式中途断开，提示用户一键重连
const waited = ref(0)
let waitTimer: ReturnType<typeof setInterval> | undefined
let initialTimer: ReturnType<typeof setTimeout> | undefined
const reads = useReadRequests()
const LOADED = '\u0000ferry:loaded' // 与 ferry 的 logsLoadedMark 一致

function setLoading(on: boolean) {
  loading.value = on
  clearInterval(waitTimer)
  waitTimer = undefined
  clearTimeout(initialTimer)
  if (on) {
    waited.value = 0
    waitTimer = setInterval(() => waited.value++, 1000)
    const sequence = loadSeq
    initialTimer = setTimeout(() => {
      if (sequence !== loadSeq || !loading.value || disposed) return
      stop()
      setLoading(false)
      streaming.value = false
      error.value = '读取日志超时（60 秒），请检查连接后重试'
    }, 60_000)
  }
}

const loadingText = computed(() => {
  if (around.value) return `正在读取 ${path.value} 第 ${around.value} 行附近…`
  if (aroundOffset.value) return `正在读取 ${path.value} 偏移 ${bytes(aroundOffset.value)} 附近…`
  const what = file.value ? path.value || '日志文件' : '服务输出'
  const run = isCurrent.value ? '' : '这次运行的'
  return `正在读取${run}${what}的最后 ${count.value} 行…`
})

const filteredLines = computed(() => filterLogLines(lines.value, levelFilter.value, quickFilter.value))
const filteredIndexedLines = computed(() => {
  const match = createLogLineMatcher(levelFilter.value, quickFilter.value)
  const src = lines.value
  const out: { text: string; idx: number }[] = []
  for (let idx = 0; idx < src.length; idx++) {
    const lineText = src[idx]
    if (!match || match(lineText)) out.push({ text: lineText, idx })
  }
  return out
})
const text = computed(() => filteredLines.value.join('\n'))

const LOG_CTX_ROW_H = 21
const LOG_CTX_OVERSCAN = 30
const ctxScrollTop = ref(0)
const ctxViewHeight = ref(420)
let ctxScrollRaf = 0
let ctxResize: ResizeObserver | undefined

watch(box, (el) => {
  ctxResize?.disconnect()
  if (el) {
    ctxViewHeight.value = el.clientHeight || 420
    ctxResize = new ResizeObserver(() => { ctxViewHeight.value = el.clientHeight || ctxViewHeight.value })
    ctxResize.observe(el)
  }
})

const virtualCtxLines = computed(() => {
  const all = filteredIndexedLines.value
  const n = all.length
  if (n <= 200) return { items: all, padTop: 0, padBottom: 0 }
  const vh = Math.max(240, ctxViewHeight.value)
  const first = Math.max(0, Math.floor(ctxScrollTop.value / LOG_CTX_ROW_H) - LOG_CTX_OVERSCAN)
  const last = Math.min(n, Math.ceil((ctxScrollTop.value + vh) / LOG_CTX_ROW_H) + LOG_CTX_OVERSCAN)
  return {
    items: all.slice(first, last),
    padTop: first * LOG_CTX_ROW_H,
    padBottom: Math.max(0, (n - last) * LOG_CTX_ROW_H),
  }
})

async function downloadLog() {
  const suffix = composeService.value ? `-${composeService.value}` : ''
  const filename = `${props.app}${suffix}-${props.target}.log`
  if (isTauri) {
    try {
      const picked = await pickSaveFile('保存日志', filename, '日志文件', ['log', 'txt'])
      if (!picked) return
      await saveLogFile(picked, text.value)
      ElMessage.success('日志已保存')
    } catch (e) {
      ElMessage.error(`保存日志失败：${(e as Error)?.message || String(e)}`)
    }
    return
  }
  const blob = new Blob([text.value], { type: 'text/plain;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  a.click()
  URL.revokeObjectURL(url)
}

function askAiAboutLogs() {
  const src = file.value ? path.value || '文件' : '服务输出'
  emit('askAi', buildLogAiPrompt(props.app, composeService.value, src, filteredLines.value))
}

function queue(l: string) {
  incoming.push(l)
  rateCount++
  if (incoming.length > MAX) {
    dropped.value += incoming.length - MAX
    incoming = incoming.slice(-MAX)
  }
  buffered.value = incoming.length
  if (!flushTimer && !paused.value) flushTimer = setTimeout(flush, 100)
}

async function flush() {
  flushTimer = undefined
  if (paused.value || !incoming.length) return
  const next = lines.value.length + incoming.length > MAX ? [...lines.value, ...incoming].slice(-MAX) : [...lines.value, ...incoming]
  incoming = []
  buffered.value = 0
  lines.value = next
  await nextTick()
  if (around.value || aroundOffset.value) {
    const b = box.value
    if (b) {
      const list = filteredIndexedLines.value
      const hitPos = list.findIndex((item) =>
        firstLine.value ? firstLine.value + item.idx === around.value : item.idx + 1 === highlightIdx.value,
      )
      if (hitPos >= 0 && list.length > 200) {
        const targetTop = Math.max(0, hitPos * LOG_CTX_ROW_H - (b.clientHeight || 420) / 2)
        b.scrollTop = targetTop
        ctxScrollTop.value = targetTop
        await nextTick()
      }
      b.querySelector('.hit')?.scrollIntoView({ block: 'center' })
    }
  } else if (box.value && stickBottom.value) {
    box.value.scrollTop = box.value.scrollHeight
  }
}

function onScroll() {
  const b = box.value
  if (!b) return
  stickBottom.value = b.scrollHeight - b.scrollTop - b.clientHeight < 40
  if ((firstLine.value || highlightIdx.value) && !ctxScrollRaf) {
    ctxScrollRaf = requestAnimationFrame(() => {
      ctxScrollRaf = 0
      if (box.value) ctxScrollTop.value = box.value.scrollTop
    })
  }
}

function togglePause() {
  paused.value = !paused.value
  if (!paused.value) {
    dropped.value = 0
    stickBottom.value = true
    flush()
  }
}
async function followLatest() {
  stickBottom.value = true
  if (paused.value) togglePause()
  await nextTick()
  if (box.value) box.value.scrollTop = box.value.scrollHeight
}
async function copyLog() {
  try { await navigator.clipboard.writeText(text.value); ElMessage.success('已复制当前已加载的日志') } catch { ElMessage.error('复制失败，请手动选择日志文本') }
}

// 看某一行或字节偏移附近（从搜索结果点进来）：around 为行号，aroundOffset 为文件字节偏移
const around = ref(0)
const aroundOffset = ref(0)
const firstLine = ref(0)
const highlightIdx = ref(0)

// 各次运行的日志：当前运行 + 每次切换版本时归档的
const runs = ref<LogRun[]>([])
const runsError = ref('')
const runKey = ref('current')
const keyOf = (r: LogRun) => (r.current ? 'current' : `${r.release}/${r.id}`)
const run = computed(() => runs.value.find((r) => keyOf(r) === runKey.value))
// 从「版本/回滚」点某个版本进来：只列这个版本的运行（它可能是当前运行，也可能归档过几次）
const shownRuns = computed(() => (props.release ? runs.value.filter((r) => r.release === props.release) : runs.value))
const runsLoaded = ref(false)
const noRuns = computed(() => !!props.release && !runsError.value && runsLoaded.value && shownRuns.value.length === 0)
const isCurrent = computed(() => runKey.value === 'current')

function shortTime(t?: string): string {
  if (!t || t.startsWith('0001')) return '?'
  const d = new Date(t)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

function runLabel(r: LogRun): string {
  const files = r.files.length ? ` · ${r.files.length} 个文件 · ${bytes(r.size)}` : ' · 没有日志文件'
  if (r.current) return `当前运行（版本 ${r.release}${r.start ? `，${shortTime(r.start)} 起` : ''}）${files}`
  return `版本 ${r.release} · ${shortTime(r.start)} ~ ${shortTime(r.end)}${files}`
}

// 文件列表：服务器已按修改时间从新到旧排好
function fileLabel(f: LogRun['files'][number]): string {
  const when = f.mtime && !f.mtime.startsWith('0001') ? ` · ${time(f.mtime)}` : ''
  return `${f.path}（${bytes(f.size)}${when}）`
}

const selectedRunTitle = computed(() => {
  if (run.value) return runLabel(run.value)
  return !props.release && !runs.value.some((r) => r.current) ? '当前运行' : ''
})
const selectedFileTitle = computed(() => {
  const f = run.value?.files.find((x) => x.path === path.value)
  return f ? fileLabel(f) : path.value
})

async function loadRuns() {
  try {
    const data = await reads.run('runs', s => readCall<LogRun[]>(['logs', props.target, props.app, '-c', props.config, '--runs'], s))
    if (disposed) return
    runs.value = data
    runsError.value = ''
    runsLoaded.value = true
    if (props.release) {
      const r = runs.value.find((x) => x.release === props.release && x.current) ?? runs.value.find((x) => x.release === props.release)
      if (r) {
        runKey.value = keyOf(r)
        await start()
      }
    }
  } catch (e) {
    if (disposed || e instanceof ReadCanceled) return
    runsError.value = (e as Error).message
  }
}

const reAround = /^==> .* 第 (\d+) 行起$/
const reAroundOffset = /^==> .* 偏移 \d+ 高亮第 (\d+) 行$/
let loadSeq = 0

async function start() {
  if (disposed || noRuns.value) return // 这个版本没有日志：不要拿别的版本的充数
  const seq = ++loadSeq
  await stop()
  if (seq !== loadSeq) return
  clearTimeout(flushTimer)
  flushTimer = undefined
  lines.value = []
  incoming = []
  buffered.value = 0
  dropped.value = 0
  rateCount = 0
  rate.value = 0
  paused.value = false
  stickBottom.value = true
  error.value = ''
  disconnected.value = false
  firstLine.value = 0
  highlightIdx.value = 0
  const isAround = around.value > 0 || aroundOffset.value > 0
  const args = ['logs', props.target, props.app, '-c', props.config, '-n', String(count.value)]
  const r = run.value
  if (!isCurrent.value && r) args.push('--release', r.release, '--run', r.id!)
  if (isCurrent.value && follow.value && !isAround) args.push('-f', '--loaded-mark')
  if (file.value) args.push(...(path.value ? ['--log', path.value] : ['--file']))
  else if (composeService.value) args.push('--service', composeService.value)
  if (file.value && around.value) args.push('--line', String(around.value))
  if (file.value && aroundOffset.value) args.push('--offset', String(aroundOffset.value))
  let first = true
  setLoading(true)
  streaming.value = true
  const proc = ferryRaw(args, (l) => {
    if (running !== proc) return
    if (l === LOADED) {
      setLoading(false)
      return
    }
    if (first) {
      first = false
      const m = reAround.exec(l)
      if (m) {
        firstLine.value = Number(m[1])
        return
      }
      const mo = reAroundOffset.exec(l)
      if (mo) {
        highlightIdx.value = Number(mo[1])
        return
      }
    }
    if (loading.value) setLoading(false)
    queue(l)
  })
  running = proc
  const res = await proc.done
  if (running !== proc) return // 已经换成别的了
  flush()
  setLoading(false)
  streaming.value = false
  if (!res.ok) error.value = res.error ?? ''
  if (isCurrent.value && follow.value && !isAround) disconnected.value = true
}

function stop() {
  const r = running
  running = undefined
  void r?.kill().catch(() => undefined)
}

/** 换了运行、文件、方式：回到看末尾 */
function reload() {
  clearSearch()
  around.value = 0
  aroundOffset.value = 0
  start()
}

function onRunChange() {
  // 换了运行：所选文件不在这次运行里就回到默认
  if (path.value && !run.value?.files.some((f) => f.path === path.value)) path.value = ''
  clearSearch()
  reload()
}

// ---------------------------------------------------------------- 搜索

const keyword = ref('')
const scope = ref<'file' | 'all'>('all')
const caseSensitive = ref(false)
// 大文件默认只搜最近 128MB（GB 级日志全读一遍要几十秒）；勾选后搜完整文件
const searchAll = ref(false)
const searching = ref(false)
const result = ref<LogSearch | null>(null)
const searchError = ref('')
const searchedFor = ref('')
const searchedCase = ref(false)
let searchSeq = 0

async function search() {
  const kw = keyword.value.trim()
  if (!kw || noRuns.value) return
  const seq = ++searchSeq
  reads.cancel('search')
  searching.value = true
  searchError.value = ''
  result.value = null
  const matchCase = caseSensitive.value
  const args = ['logs', props.target, props.app, '-c', props.config, '--grep', kw, '--context', '2', '-n', '300']
  const r = run.value
  if (!isCurrent.value && r) args.push('--release', r.release, '--run', r.id!)
  if (file.value) {
    if (scope.value === 'all') args.push('--all-files')
    else args.push(...(path.value ? ['--log', path.value] : ['--file']))
  } else if (composeService.value) {
    args.push('--service', composeService.value)
  }
  if (matchCase) args.push('--case')
  if (searchAll.value) args.push('--grep-all')
  try {
    const r = await reads.run('search', s => readCall<LogSearch>(args, s))
    if (seq !== searchSeq) return
    result.value = r ?? { matches: [], files: 0, truncated: false }
    searchedFor.value = kw
    searchedCase.value = matchCase
  } catch (e) {
    if (seq !== searchSeq || e instanceof ReadCanceled) return
    searchError.value = (e as Error).message
    result.value = null
  } finally {
    if (seq === searchSeq) searching.value = false
  }
}

function clearSearch() {
  searchSeq++
  reads.cancel('search')
  searching.value = false
  result.value = null
  searchError.value = ''
}
watch([runKey, file, path, composeService, scope, caseSensitive, searchAll], clearSearch)

/** 搜索结果点进去：打开那个文件的这一行/偏移附近（仅日志文件模式，Compose 子服务输出不误切为文件模式） */
function openMatch(m: LogSearch['matches'][number]) {
  if (!file.value || !m.file) return
  file.value = true
  path.value = m.file
  around.value = m.line
  aroundOffset.value = m.offset ?? 0
  clearSearch()
  // watch 清理旧结果后再开始读取，避免模式切换和搜索的响应交叉。
  nextTick(start)
}

// 在原始文本上按关键字切分高亮段，通过模板文本节点渲染（彻底消除 HTML 实体错位与 v-html）
function markSegments(text: string): { text: string; hit: boolean }[] {
  const kw = searchedFor.value
  if (!kw) return [{ text, hit: false }]
  const re = new RegExp(kw.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), searchedCase.value ? 'g' : 'gi')
  const out: { text: string; hit: boolean }[] = []
  let last = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(text)) !== null) {
    if (m[0].length === 0) {
      re.lastIndex++
      continue
    }
    if (m.index > last) out.push({ text: text.slice(last, m.index), hit: false })
    out.push({ text: m[0], hit: true })
    last = m.index + m[0].length
  }
  if (last < text.length) out.push({ text: text.slice(last), hit: false })
  return out.length ? out : [{ text, hit: false }]
}

const scopeTip = computed(() => {
  if (!file.value) return '在服务输出里找（这次运行期间的）'
  return scope.value === 'all' ? '在这次运行的全部日志文件里找（包括压缩的 .gz）' : `只在 ${path.value || 'diagLogs 指定的文件'} 里找`
})

const logNotice = computed(() => {
  if (!isCurrent.value || !follow.value || around.value || aroundOffset.value || searching.value || result.value) return
  if (paused.value) {
    return {
      text: `已缓冲 ${buffered.value} 行${dropped.value ? ` · 丢掉最早的 ${dropped.value} 行` : ''}`,
      detail: `最多缓冲 ${MAX} 行，点「继续」接着显示`,
    }
  }
  if (streaming.value && !loading.value && rate.value > 100) {
    return {
      text: `输出很快 · 约 ${rate.value} 行/秒 · 最近 ${MAX} 行`,
      detail: `只显示最近 ${MAX} 行，可用搜索查找较早的日志`,
    }
  }
})

onMounted(() => {
  if (!props.release) start() // 指定了版本：等知道它有哪些运行再开始
  loadRuns()
})
onMounted(() => {
  rateTimer = setInterval(() => {
    rate.value = rateCount
    rateCount = 0
  }, 1000)
})
onBeforeUnmount(() => {
  disposed = true
  loadSeq++
  clearSearch()
  clearInterval(rateTimer)
  clearInterval(waitTimer)
  clearTimeout(initialTimer)
  clearTimeout(flushTimer)
  ctxResize?.disconnect()
  if (ctxScrollRaf) cancelAnimationFrame(ctxScrollRaf)
  stop()
})
</script>

<template>
  <el-dialog v-model="visible" :title="release ? `日志：${app}（${target}）· 版本 ${release}` : `日志：${app}（${target}）`" :width="expandedLogs ? '96vw' : 'min(1180px, 94vw)'" top="4vh" append-to-body @closed="emit('close')">
    <div class="logs-workspace">
    <div class="log-context">
      <div class="log-summary">
        <span class="log-state"><i :class="{ live: isCurrent && follow && streaming && !paused }" />{{ loading ? '正在读取日志' : isCurrent && follow ? streaming ? paused ? '显示已暂停' : '持续接收日志' : '接收已结束' : '日志快照' }}</span>
        <span class="muted">{{ filteredLines.length }}<template v-if="filteredLines.length !== lines.length"> / {{ lines.length }}</template> 行已加载</span>
        <el-button v-if="!result && filteredLines.length" size="small" text @click="copyLog">复制日志</el-button>
        <el-button v-if="!result && filteredLines.length" size="small" text @click="downloadLog">下载日志</el-button>
        <el-button v-if="!result && filteredLines.length" size="small" text type="primary" @click="askAiAboutLogs">让 AI 看看</el-button>
        <el-button v-if="!result && !around && !aroundOffset && !stickBottom" size="small" text type="primary" @click="followLatest">回到最新输出</el-button>
      </div>
      <div class="log-notice">
        <el-tooltip v-if="logNotice" placement="bottom" :trigger="['hover', 'focus']" :show-after="HOVER_DELAY" :content="`${logNotice.text}。${logNotice.detail}`">
          <span class="log-notice-text" tabindex="0">{{ logNotice.text }}</span>
        </el-tooltip>
      </div>
      <el-button size="small" text class="expand-logs" @click="expandedLogs = !expandedLogs">{{ expandedLogs ? '还原宽度' : '展开工作区' }}</el-button>
    </div>
    <div class="bar">
      <el-radio-group v-model="file" size="small" class="log-mode" @change="(clearSearch(), reload())">
        <el-tooltip :show-after="HOVER_DELAY" placement="bottom">
          <template #content>
            程序打印到控制台的内容（标准输出 / 错误输出），以及启动、停止、崩溃等服务事件。<br />
            由系统日志服务 journald 记录，相当于 journalctl -u 单元名
          </template>
          <el-radio-button :value="false">服务输出</el-radio-button>
        </el-tooltip>
        <el-tooltip :show-after="HOVER_DELAY" placement="bottom">
          <template #content>程序自己写到磁盘上的日志文件（如 logback 的 error.log），和这个版本的程序放在一起</template>
          <el-radio-button :value="true">日志文件</el-radio-button>
        </el-tooltip>
      </el-radio-group>
      <div class="log-sources">
        <el-select v-model="runKey" size="small" class="run" :title="selectedRunTitle" :loading="!runsLoaded && !runsError" :disabled="noRuns" @change="onRunChange">
          <el-option v-if="!release && !runs.some((r) => r.current)" value="current" label="当前运行" />
          <el-option v-for="r in shownRuns" :key="keyOf(r)" :value="keyOf(r)" :label="runLabel(r)">
            <span :class="{ cur: r.current }">{{ runLabel(r) }}</span>
          </el-option>
        </el-select>
        <el-select v-if="!file && composeServices?.length" v-model="composeService" size="small" class="svc-select" placeholder="全部 Compose 服务" clearable @change="reload">
          <el-option v-for="svc in composeServices" :key="svc" :value="svc" :label="`服务：${svc}`" />
        </el-select>
        <el-select v-if="file" v-model="path" size="small" class="file" :title="selectedFileTitle" placeholder="diagLogs 指定的文件" clearable @change="reload">
          <el-option v-for="(f, i) in run?.files ?? []" :key="f.path" :value="f.path" :label="fileLabel(f)">
            <span>{{ fileLabel(f) }}</span>
            <el-tag v-if="i === 0" size="small" type="success" class="newest">最新</el-tag>
          </el-option>
        </el-select>
      </div>
      <div class="log-control-group">
      <el-tooltip :show-after="HOVER_DELAY" :disabled="isCurrent" content="以往的运行已经结束，没有新的输出" placement="top">
        <el-checkbox v-model="follow" :disabled="!isCurrent" @change="reload">持续输出</el-checkbox>
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" content="暂停滚动：新的输出先攒着（最多 5000 行），方便看清楚；点「继续」接着显示" placement="top">
        <el-button v-if="isCurrent && follow && !around && !aroundOffset" size="small" :type="paused ? 'warning' : 'default'" @click="togglePause">{{ paused ? '继续' : '暂停' }}</el-button>
      </el-tooltip>
      </div>
      <div class="log-control-group">
      <span class="muted">最近</span>
      <el-input-number v-model="count" :min="50" :max="5000" :step="100" size="small" @change="reload" />
      <span class="muted">行</span>
      <el-button size="small" @click="reload">重新加载</el-button>
      </div>
    </div>
    <div class="bar">
      <el-input v-model="keyword" size="small" class="kw" :prefix-icon="Search" placeholder="搜索关键字，回车开始" clearable @keyup.enter="search" />
      <el-radio-group v-if="file" v-model="scope" size="small">
        <el-radio-button value="all">全部日志文件</el-radio-button>
        <el-radio-button value="file">只搜这个文件</el-radio-button>
      </el-radio-group>
      <el-checkbox v-model="caseSensitive" size="small">区分大小写</el-checkbox>
      <el-checkbox v-model="searchAll" size="small" title="大文件默认只搜最近 128MB；勾选后搜完整文件，日志很大时会慢不少">搜索全部历史</el-checkbox>
      <el-button size="small" type="primary" :loading="searching" :disabled="!keyword.trim() || noRuns" @click="search">搜索</el-button>
      <el-radio-group v-if="!result" v-model="levelFilter" size="small" aria-label="前端日志级别过滤">
        <el-radio-button value="all">全部</el-radio-button>
        <el-radio-button value="warn">WARN+</el-radio-button>
        <el-radio-button value="error">ERROR</el-radio-button>
      </el-radio-group>
      <el-input v-if="!result" v-model="quickFilter" size="small" class="quick-filter" placeholder="当前页实时过滤" clearable />
      <span class="muted small">{{ scopeTip }}</span>
    </div>
    <div v-if="run && file && run.dir" class="hint muted">日志文件在服务器上的 <span class="mono">{{ run.dir }}</span> 下</div>
    <div v-else-if="run && !isCurrent && !file" class="hint muted">这次运行期间（{{ shortTime(run.start) }} ~ {{ shortTime(run.end) }}）的服务输出</div>
    <el-alert v-if="noRuns" type="info" :title="`版本 ${release} 没有运行日志：没有运行过，或日志已随版本清理`" :closable="false" show-icon class="err" />
    <el-alert v-if="runsError" type="warning" :title="`读取以往的运行失败：${runsError}`" :closable="false" show-icon class="err" />
    <el-alert v-if="searchError" type="error" :title="`搜索失败：${searchError}`" :closable="false" show-icon class="err" />

    <!-- 搜索结果 -->
    <div v-if="searching" class="log busy"><div class="loading" role="status"><el-icon class="is-loading spin"><Loading /></el-icon><span>正在搜索「{{ keyword.trim() }}」…</span><el-button link class="res-close" @click="clearSearch">返回日志</el-button></div></div>
    <div v-else-if="result" class="log mono results">
      <div class="res-head">
        <span>
          「{{ searchedFor }}」：找到 {{ result.matches.length }} 处<template v-if="file">（搜了 {{ result.files }} 个文件）</template>
          <template v-if="result.truncated">，太多了只显示前 {{ result.matches.length }} 处：换个更具体的关键字</template>
          <template v-if="result.tailBytes">，文件太大，只搜了每个文件最近 {{ bytes(result.tailBytes) }}：要搜更早的，勾选「搜索全部历史」</template>
        </span>
        <el-button :icon="Close" size="small" link class="res-close" @click="clearSearch">回到日志</el-button>
      </div>
      <div v-if="!result.matches.length" class="empty">没有找到</div>
      <div v-for="(m, i) in result.matches" :key="i" class="match">
        <div v-if="m.file && file" class="where" @click="openMatch(m)">{{ m.file }} · {{ m.line > 0 ? `第 ${m.line} 行` : `偏移 ${bytes(m.offset ?? 0)}` }}（点击看前后）</div>
        <div v-else-if="m.file" class="where-static">服务 {{ m.file }}<template v-if="m.line > 0"> · 第 {{ m.line }} 行</template></div>
        <div v-for="(l, j) in m.before ?? []" :key="'b' + j" class="ctx">{{ l }}</div>
        <div class="hitline"><template v-for="(seg, si) in markSegments(m.text)" :key="si"><mark v-if="seg.hit">{{ seg.text }}</mark><template v-else>{{ seg.text }}</template></template></div>
        <div v-for="(l, j) in m.after ?? []" :key="'a' + j" class="ctx">{{ l }}</div>
      </div>
    </div>

    <template v-else>
      <el-alert v-if="error" type="error" :title="disconnected ? `实时日志已断开：${error}` : error" :closable="false" show-icon class="err">
        <el-button size="small" type="primary" plain @click="start">重新连接</el-button>
      </el-alert>
      <el-alert v-else-if="disconnected && !loading" type="warning" title="实时日志连接已断开，不再接收新输出" :closable="false" show-icon class="err">
        <el-button size="small" type="primary" plain @click="start">重新连接</el-button>
      </el-alert>
      <div v-if="around || aroundOffset" class="hint muted">
        {{ path }} {{ around ? `第 ${around} 行附近` : `偏移 ${bytes(aroundOffset)} 附近` }}
        <el-button link size="small" type="primary" @click="reload">回到末尾</el-button>
      </div>
      <div ref="box" class="log mono" :class="{ busy: loading && !lines.length }" role="region" aria-label="日志内容" tabindex="0" @scroll="onScroll">
        <!-- 读取中：大日志、慢网络时要等一会儿，说清楚在读什么，免得以为没有日志 -->
        <div v-if="loading && !lines.length" class="loading">
          <el-icon class="is-loading spin"><Loading /></el-icon>
          <div>{{ loadingText }}</div>
          <div v-if="waited >= 2" class="loading-sub">
            已等 {{ waited }} 秒<template v-if="waited >= 8">：网络较慢或服务器忙，还在读</template>
          </div>
        </div>
        <template v-if="firstLine">
          <div v-if="virtualCtxLines.padTop > 0" :style="{ height: `${virtualCtxLines.padTop}px` }" aria-hidden="true" />
          <div v-for="item in virtualCtxLines.items" :key="item.idx" :class="{ hit: firstLine + item.idx === around }"><span class="ln">{{ firstLine + item.idx }}</span>{{ item.text }}</div>
          <div v-if="virtualCtxLines.padBottom > 0" :style="{ height: `${virtualCtxLines.padBottom}px` }" aria-hidden="true" />
        </template>
        <template v-else-if="highlightIdx">
          <div v-if="virtualCtxLines.padTop > 0" :style="{ height: `${virtualCtxLines.padTop}px` }" aria-hidden="true" />
          <div v-for="item in virtualCtxLines.items" :key="item.idx" :class="{ hit: item.idx + 1 === highlightIdx }">{{ item.text }}</div>
          <div v-if="virtualCtxLines.padBottom > 0" :style="{ height: `${virtualCtxLines.padBottom}px` }" aria-hidden="true" />
        </template>
        <pre v-else class="log-text">{{ text }}</pre>
        <div v-if="!lines.length && !error && !loading" class="empty">
          {{ streaming ? '（还没有输出，有新的会自动显示）' : file ? '（这个文件是空的）' : '（这次运行还没有输出）' }}
        </div>
      </div>
    </template>
    </div>
  </el-dialog>
</template>

<style scoped>
.logs-workspace { display: flex; flex-direction: column; height: min(680px, calc(100dvh - 180px)); min-height: 340px; }
.logs-workspace > :not(.log) { flex-shrink: 0; }
.log-context { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; align-items: center; gap: 4px 16px; padding-bottom: 12px; margin-bottom: 12px; border-bottom: 1px solid var(--ferry-stroke); font-size: 12px; font-variant-numeric: tabular-nums; }
.log-summary { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 16px; min-width: 0; }
.log-state { display: flex; align-items: center; gap: 7px; }
.log-notice { min-height: 20px; line-height: 20px; }
.log-notice-text { display: block; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--el-color-warning-dark-2); }
.log-context .el-button { margin-left: 0; }
.expand-logs { grid-column: -2 / -1; grid-row: 1; }
.log-context i { width: 6px; height: 6px; border-radius: 50%; background: var(--el-text-color-placeholder); }
.log-context i.live { background: var(--el-color-success); box-shadow: 0 0 0 4px var(--el-color-success-light-9); }
@media (max-width: 760px) {
  .log-context { grid-template-columns: minmax(0, 1fr) auto; }
  .log-notice { grid-column: 1 / -1; grid-row: 2; }
}
.bar {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 6px;
  flex-wrap: wrap;
}
.log-mode {
  flex-shrink: 0;
}
.log-sources {
  flex: 1 1 280px;
  min-width: 240px;
  display: flex;
  align-items: center;
  gap: 8px;
}
.run {
  flex: 1 1 0;
  width: auto;
  min-width: 0;
}
.log-control-group { display: flex; align-items: center; gap: 8px; flex-shrink: 0; white-space: nowrap; }
.log-control-group .el-input-number { width: 112px; }
.log-control-group .el-button { margin-left: 0; }
.file {
  flex: 1.15 1 0;
  width: auto;
  min-width: 0;
}
.svc-select {
  width: 170px;
  flex-shrink: 0;
}
.kw {
  width: 260px;
}
.quick-filter {
  width: 170px;
}
.newest {
  margin-left: 8px;
}
.cur {
  color: var(--el-color-success);
}
.hint {
  font-size: 12px;
  margin-bottom: 8px;
}
.small {
  font-size: 12px;
}
.err {
  margin-bottom: 8px;
}
.log {
  flex: 1;
  min-height: 180px;
  overflow: auto;
  background: #0f172a;
  color: #e2e8f0;
  border-radius: 6px;
  padding: 10px 12px;
  white-space: pre-wrap;
  word-break: break-all;
  line-height: 1.5;
}
.empty {
  color: #64748b;
}
.log.busy {
  display: flex;
  align-items: center;
  justify-content: center;
}
.loading {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  color: #cbd5e1;
  font-size: 13px;
  text-align: center;
}
.spin {
  font-size: 28px;
  color: #93c5fd;
}
.loading-sub {
  color: #64748b;
  font-size: 12px;
}
.log-text {
  margin: 0;
  font: inherit;
  white-space: pre-wrap;
  word-break: break-all;
}
.ln {
  display: inline-block;
  min-width: 4em;
  margin-right: 10px;
  color: #64748b;
  text-align: right;
  user-select: none;
}
.hit {
  background: #713f12;
}
.res-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  color: #94a3b8;
  margin-bottom: 8px;
}
.res-close {
  color: #93c5fd;
}
.res-close:hover {
  color: #bfdbfe;
}
.match {
  border-top: 1px solid #1e293b;
  padding: 6px 0;
}
.where {
  color: #93c5fd;
  cursor: pointer;
  margin-bottom: 2px;
}
.where:hover {
  text-decoration: underline;
}
.where-static {
  color: #94a3b8;
  margin-bottom: 2px;
}
.ctx {
  color: #64748b;
}
.hitline :deep(mark) {
  background: #facc15;
  color: #0f172a;
  border-radius: 2px;
}
</style>

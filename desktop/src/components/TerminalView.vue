<script setup lang="ts">
// 一个服务器终端：xterm.js 显示，经 ferry serve 连到服务器上登录用户的 shell。
import { computed, defineAsyncComponent, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { WebglAddon } from '@xterm/addon-webgl'
import { Unicode11Addon } from '@xterm/addon-unicode11'
import '@xterm/xterm/css/xterm.css'
import { ArrowDown, ArrowUp, Close, FolderOpened, RefreshRight, Search } from '@element-plus/icons-vue'
import FilesDrawer from './FilesDrawer.vue'
const SpeedTestCard = defineAsyncComponent(() => import('./SpeedTestCard.vue'))
import TerminalSnippets from './TerminalSnippets.vue'
import { isSecretKind, latencyInfo, latencyTip, openTerminal, type FerryLine, type FerryResult, type TerminalProc } from '../ferry'
import { terminalKeyAction } from '../os'
import { openUrl } from '../platform'
import { resolvedTheme, secretRequest, setUiPref, trustRequest, trustedTick, uiPref, type TermTab } from '../state'
import { clampTermFontSize, findUrlsInLine, searchTerminalLines, stringRangeToCellCols, type TerminalMatch } from '../terminalSnippets'
import type { IBufferLine } from '@xterm/xterm'
import { themeDef } from '../theme'

// noFiles：所在页面自己有「文件」按钮（连接页），状态栏里不再放
const props = defineProps<{ tab: TermTab; active: boolean; noFiles?: boolean; broadcast?: boolean }>()
const emit = defineEmits<{ broadcastInput: [data: string] }>()

const box = ref<HTMLDivElement>()
const status = ref('')
const label = ref('')
const flash = ref('')
// 到服务器的往返时间（ferry 每 5 秒量一次）：打字卡不卡一眼看得出来
const latency = ref<ReturnType<typeof latencyInfo>>()
/** 上次断开是因为还没核对主机公钥：核对后自动重连 */
let waitTrust = false

const fontSize = ref(clampTermFontSize(Number(uiPref('termFontSize') || 14)))
const searchOpen = ref(false)
const searchQuery = ref('')
const searchCase = ref(false)
const searchRegex = ref(false)
const searchMatches = ref<TerminalMatch[]>([])
const searchIndex = ref(-1)
const searchInput = ref<{ focus: () => void }>()

let term: Terminal
let fit: FitAddon
let glAddon: WebglAddon | undefined
let proc: TerminalProc | undefined
let observer: ResizeObserver | undefined
let disposed = false
let refitRaf = 0
let copyTimer: ReturnType<typeof setTimeout> | undefined

function syncWebgl(on: boolean) {
  if (!term) return
  if (!on) {
    if (glAddon) {
      const cur = glAddon
      glAddon = undefined
      try { cur.dispose() } catch { /* ignore */ }
    }
    return
  }
  if (glAddon) return
  try {
    const gl = new WebglAddon()
    gl.onContextLoss(() => {
      if (glAddon === gl) glAddon = undefined
      try { gl.dispose() } catch { /* ignore */ }
    })
    term.loadAddon(gl)
    glAddon = gl
  } catch {
    // 没有 WebGL：用默认的 DOM 渲染
  }
}

// 输出太快时（cat 大文件等）先让 xterm 显示完：积压超过 HIGH 暂停服务器的输出，降到 LOW 以下再继续
const HIGH = 512 * 1024
const LOW = 64 * 1024
let backlog = 0
let paused = false

const gray = (s: string) => `\x1b[90m${s.replace(/\r?\n/g, '\r\n')}\x1b[0m\r\n`
const red = (s: string) => `\x1b[31m${s.replace(/\r?\n/g, '\r\n')}\x1b[0m\r\n`

function bufferLineToCellCols(line: IBufferLine | undefined, start: number, end: number): { col: number; span: number } {
  if (!line) return { col: start, span: Math.max(0, end - start) }
  function* iterCells() {
    for (let i = 0; i < line!.length; i++) {
      const c = line!.getCell(i)
      if (!c) break
      yield { chars: c.getChars(), width: c.getWidth() }
    }
  }
  return stringRangeToCellCols(iterCells(), start, end)
}

const termPalette = computed(() => themeDef(resolvedTheme.value).terminal)
const termStyle = computed(() => ({
  '--term-bg': termPalette.value.background,
  '--term-fg': termPalette.value.foreground,
  '--term-status-bg': termPalette.value.statusBg,
  '--term-status-border': termPalette.value.statusBorder,
  '--term-status-text': termPalette.value.statusText,
}))

onMounted(() => {
  const pal = termPalette.value
  term = new Terminal({
    allowProposedApi: true,
    cursorBlink: true,
    fontSize: fontSize.value,
    lineHeight: 1.1,
    fontFamily: '"Cascadia Mono", Consolas, "Sarasa Mono SC", "Microsoft YaHei Mono", Menlo, Monaco, "PingFang SC", "Microsoft YaHei", monospace',
    scrollback: 5000,
    theme: {
      background: pal.background,
      foreground: pal.foreground,
      cursor: pal.cursor,
      selectionBackground: pal.selectionBackground,
    },
  })
  fit = new FitAddon()
  term.loadAddon(fit)
  // 中文、表情等宽字符按两格算
  term.loadAddon(new Unicode11Addon())
  term.unicode.activeVersion = '11'
  term.open(box.value!)
  if (props.active) syncWebgl(true)

  // 识别终端输出中的 HTTP(S) 链接，点击直接打开
  term.registerLinkProvider({
    provideLinks(bufferLineNumber, callback) {
      const line = term.buffer.active.getLine(bufferLineNumber - 1)
      if (!line) {
        callback(undefined)
        return
      }
      const text = line.translateToString(true)
      const found = findUrlsInLine(text)
      if (!found.length) {
        callback(undefined)
        return
      }
      callback(
        found.map((u) => {
          const { col, span } = bufferLineToCellCols(line, u.start, u.end)
          return {
            text: u.url,
            range: {
              start: { x: col + 1, y: bufferLineNumber },
              end: { x: col + Math.max(1, span), y: bufferLineNumber },
            },
            activate(_event, linkText) {
              void openUrl(linkText)
            },
          }
        }),
      )
    },
  })

  term.onData((d) => {
    if (props.broadcast && proc) {
      emit('broadcastInput', d)
      return
    }
    if (proc) proc.input(d)
    else if (props.tab.state === 'closed' && d === '\r') connect()
  })
  term.onBinary((d) => proc?.inputBinary(d))
  let resizeTimer: ReturnType<typeof setTimeout> | undefined
  term.onResize(({ cols, rows }) => {
    clearTimeout(resizeTimer)
    resizeTimer = setTimeout(() => {
      if (!disposed) proc?.resize(cols, rows)
    }, 80)
  })

  // 复制粘贴与查找：Ctrl+Shift+F 打开终端查找；Ctrl+=/Ctrl+- 调整字号
  term.attachCustomKeyEventHandler((e) => {
    if (e.type === 'keydown' && (e.ctrlKey || e.metaKey) && e.shiftKey && e.key.toLowerCase() === 'f') {
      e.preventDefault()
      openSearch()
      return false
    }
    if (e.type === 'keydown' && (e.ctrlKey || e.metaKey) && (e.key === '=' || e.key === '+')) {
      e.preventDefault()
      changeFontSize(1)
      return false
    }
    if (e.type === 'keydown' && (e.ctrlKey || e.metaKey) && e.key === '-') {
      e.preventDefault()
      changeFontSize(-1)
      return false
    }
    const action = terminalKeyAction(e, term.hasSelection())
    if (action === 'copy') {
      // 交给浏览器：触发复制事件，由 xterm 把选中的文字放进剪贴板（不需要剪贴板权限）
      afterCopy()
      return false
    }
    // 交给浏览器：触发粘贴事件，由 xterm 送给服务器
    if (action === 'paste') return false
    return true
  })

  observer = new ResizeObserver(() => refit())
  observer.observe(box.value!)
  if (box.value && box.value.offsetWidth > 0 && box.value.offsetHeight > 0) {
    try { fit.fit() } catch { /* ignore */ }
  }
  refit()
  connect()
})

onBeforeUnmount(() => {
  disposed = true
  clearTimeout(flashTimer)
  clearTimeout(copyTimer)
  if (refitRaf) cancelAnimationFrame(refitRaf)
  observer?.disconnect()
  const p = proc
  proc = undefined
  p?.close()
  syncWebgl(false)
  term.dispose()
})

watch(termPalette, (pal) => {
  if (!term) return
  term.options.theme = {
    background: pal.background,
    foreground: pal.foreground,
    cursor: pal.cursor,
    selectionBackground: pal.selectionBackground,
  }
})

watch(fontSize, (sz) => {
  setUiPref('termFontSize', String(sz))
  if (!term) return
  term.options.fontSize = sz
  refit()
})

watch(
  () => props.active,
  async (a) => {
    syncWebgl(a)
    if (!a) return
    await nextTick()
    if (disposed) return
    refit()
    term.focus()
  },
)

watch(trustedTick, () => {
  if (waitTrust && props.tab.state === 'closed') connect()
})

// 手动断开（连接列表、连接页的「断开」）
watch(
  () => props.tab.hangup,
  () => {
    const p = proc
    if (!p) return
    proc = undefined
    waitTrust = false
    p.close()
    props.tab.state = 'closed'
    latency.value = undefined
    status.value = '已断开'
    term.write('\r\n' + gray('已断开。按回车重新连接'))
  },
)

let fitQueued = false
function refit() {
  if (disposed || fitQueued) return
  fitQueued = true
  refitRaf = requestAnimationFrame(() => {
    refitRaf = 0
    fitQueued = false
    if (disposed) return
    // 隐藏的标签没有大小：切回来时再算
    if (!box.value || box.value.offsetWidth === 0 || box.value.offsetHeight === 0) return
    try {
      fit.fit()
    } catch {
      // 刚卸载
    }
  })
}

function connect() {
  if (disposed) return
  const old = proc
  proc = undefined
  old?.close()
  waitTrust = false
  props.tab.state = 'connecting'
  label.value = ''
  latency.value = undefined
  status.value = `正在连接 ${props.tab.target}…`
  backlog = 0
  paused = false
  term.write(gray(`正在连接 ${props.tab.target}…`))
  let p!: TerminalProc
  p = openTerminal(
    props.tab.config,
    props.tab.target,
    { cols: term.cols, rows: term.rows },
    (l) => onLine(p, l),
    (d) => onData(p, d),
  )
  proc = p
  p.done.then((r) => {
    if (disposed || proc !== p) return // 已卸载、已关闭或已重连
    proc = undefined
    ended(r)
  })
  if (props.active) term.focus()
}

function onLine(p: TerminalProc, l: FerryLine) {
  if (disposed || proc !== p) return
  if (l.kind === 'terminal-open') {
    props.tab.state = 'open'
    label.value = String((l as { label?: string }).label ?? '')
    status.value = `已连接 ${label.value}`
  } else if (l.kind === 'latency') {
    const x = l as { ms?: number; slow?: boolean }
    latency.value = latencyInfo(x.ms, x.slow)
  } else if (l.kind === 'step') {
    status.value = l.msg ?? ''
  } else if ((l.kind === 'info' || l.kind === 'warn') && l.msg) {
    term.write(gray(l.msg))
  }
}

function onData(p: TerminalProc, d: string) {
  if (disposed || proc !== p) return
  if (props.tab.state === 'connecting') props.tab.state = 'open'
  backlog += d.length
  term.write(d, () => {
    if (disposed || proc !== p) return
    backlog -= d.length
    if (paused && backlog < LOW) {
      paused = false
      proc?.flow(false)
    }
  })
  if (!paused && backlog > HIGH) {
    paused = true
    proc?.flow(true)
  }
}

function ended(r: FerryResult<{ exit: number }>) {
  if (disposed) return
  props.tab.state = 'closed'
  latency.value = undefined
  if (r.ok) {
    status.value = '已断开（shell 已退出）'
    term.write('\r\n' + gray('已断开：shell 已退出。按回车重新连接'))
    return
  }
  const d = r.detail
  const err = r.error ?? '未知错误'
  status.value = '已断开'
  term.write('\r\n' + red(err))
  if (d?.kind === 'unknown-host' || (!d && err.includes('未知主机'))) {
    waitTrust = true
    trustRequest.value = { target: props.tab.target, config: props.tab.config }
    term.write(gray('核对并记录主机公钥后会自动重新连接；也可以按回车重新连接'))
  } else if (d && isSecretKind(d.kind)) {
    secretRequest.value = { detail: d, config: props.tab.config, retry: connect }
    term.write(gray('填好密码后会自动重新连接；也可以按回车重新连接'))
  } else {
    term.write(gray('按回车重新连接'))
  }
}

function afterCopy() {
  if (disposed || !term.hasSelection()) return
  clearTimeout(copyTimer)
  copyTimer = setTimeout(() => {
    if (disposed) return
    term.clearSelection()
    showFlash('已复制')
  })
}

// 右键复制：先用复制命令（xterm 处理复制事件），不行再用剪贴板接口
async function copy() {
  const text = term.getSelection()
  if (!text) return
  term.focus()
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    ok = false
  }
  if (!ok) {
    try {
      await navigator.clipboard.writeText(text)
      ok = true
    } catch {
      ok = false
    }
  }
  if (disposed) return
  if (ok) {
    term.clearSelection()
    showFlash('已复制')
  } else showFlash('复制失败，请用 Ctrl+C')
}

async function paste() {
  try {
    const text = await navigator.clipboard.readText()
    if (disposed) return
    if (text) term.paste(text)
  } catch {
    if (disposed) return
    showFlash('不能读取剪贴板，请用 Ctrl+V 粘贴')
  }
  if (!disposed) term.focus()
}

// 右键：选中了文字就复制，否则粘贴（和 Xshell、PuTTY 一样）
function onContextMenu(e: MouseEvent) {
  e.preventDefault()
  if (term.hasSelection()) copy()
  else paste()
}

let flashTimer: ReturnType<typeof setTimeout> | undefined
function showFlash(s: string) {
  if (disposed) return
  flash.value = s
  clearTimeout(flashTimer)
  flashTimer = setTimeout(() => { if (!disposed) flash.value = '' }, 2000)
}

function cancelConnect() {
  if (props.tab.state !== 'connecting') return
  const p = proc
  proc = undefined
  p?.close()
  props.tab.state = 'closed'
  status.value = '已取消连接'
  term.write(gray('\r\n已取消连接，按回车或点「重新连接」重试'))
}

function reconnect() {
  const p = proc
  proc = undefined
  p?.close()
  term.write('\r\n')
  connect()
}

function toggleFiles() {
  props.tab.files = !props.tab.files
}

function changeFontSize(delta: number) {
  fontSize.value = clampTermFontSize(fontSize.value + delta)
  showFlash(`字号 ${fontSize.value}px`)
}

function openSearch() {
  searchOpen.value = true
  void nextTick(() => searchInput.value?.focus())
}

function closeSearch() {
  searchOpen.value = false
  searchMatches.value = []
  searchIndex.value = -1
  term?.clearSelection()
  term?.focus()
}

function collectBufferLines(): string[] {
  if (!term) return []
  const buf = term.buffer.active
  const out: string[] = []
  for (let i = 0; i < buf.length; i++) {
    out.push(buf.getLine(i)?.translateToString(true) ?? '')
  }
  return out
}

function runSearch(jumpToLast = true) {
  const q = searchQuery.value
  if (!q) {
    searchMatches.value = []
    searchIndex.value = -1
    term?.clearSelection()
    return
  }
  const list = searchTerminalLines(collectBufferLines(), q, {
    caseSensitive: searchCase.value,
    regex: searchRegex.value,
  })
  searchMatches.value = list
  if (!list.length) {
    searchIndex.value = -1
    term?.clearSelection()
    return
  }
  searchIndex.value = jumpToLast ? list.length - 1 : 0
  selectMatch(list[searchIndex.value])
}

function stepSearch(delta: number) {
  if (!searchMatches.value.length) {
    runSearch(delta < 0)
    return
  }
  const n = searchMatches.value.length
  searchIndex.value = (searchIndex.value + delta + n) % n
  selectMatch(searchMatches.value[searchIndex.value])
}

function selectMatch(m: TerminalMatch) {
  if (!term) return
  term.scrollToLine(Math.max(0, m.row - 2))
  const line = term.buffer.active.getLine(m.row)
  const { col, span } = bufferLineToCellCols(line, m.col, m.col + m.length)
  term.select(col, m.row, Math.max(1, span))
}

watch([searchQuery, searchCase, searchRegex], () => {
  if (searchOpen.value) runSearch(true)
})

function sendSnippet(payload: string) {
  if (!proc) {
    showFlash('终端尚未连接')
    return
  }
  if (props.broadcast) emit('broadcastInput', payload)
  else proc.input(payload)
  term?.focus()
}

function sendInput(data: string) {
  if (proc && props.tab.state === 'open') {
    proc.input(data)
  }
}

defineExpose({ focus: () => term?.focus(), sendInput })
</script>

<template>
  <div class="term-view" :style="termStyle">
    <div v-if="searchOpen" class="term-search-bar">
      <el-input
        ref="searchInput"
        v-model="searchQuery"
        size="small"
        placeholder="在终端历史中查找…"
        clearable
        @keyup.enter.exact="stepSearch(-1)"
        @keyup.shift.enter="stepSearch(1)"
        @keyup.esc="closeSearch"
      />
      <el-button size="small" text :type="searchCase ? 'primary' : undefined" title="区分大小写" @click="searchCase = !searchCase">Aa</el-button>
      <el-button size="small" text :type="searchRegex ? 'primary' : undefined" title="正则表达式" @click="searchRegex = !searchRegex">.*</el-button>
      <span class="search-count mono">{{ searchMatches.length ? `${searchIndex + 1}/${searchMatches.length}` : '0/0' }}</span>
      <el-button size="small" text :icon="ArrowUp" title="上一处（Enter）" :disabled="!searchMatches.length" @click="stepSearch(-1)" />
      <el-button size="small" text :icon="ArrowDown" title="下一处（Shift+Enter）" :disabled="!searchMatches.length" @click="stepSearch(1)" />
      <el-button size="small" text :icon="Close" title="关闭（Esc）" @click="closeSearch" />
    </div>
    <div class="term-main">
      <div ref="box" class="term-box" @contextmenu.capture="onContextMenu" />
      <FilesDrawer v-if="!noFiles" v-model="tab.files" :config="tab.config" :target="tab.target" :title="tab.title" />
    </div>
    <div class="term-status">
      <span class="led" :class="tab.state" />
      <span class="mono status-text" :title="status">{{ status }}</span>
      <el-tag v-if="broadcast" size="small" type="warning" effect="dark" class="broadcast-pill">广播输入中</el-tag>
      <el-popover
        v-if="latency && tab.state === 'open'"
        trigger="click"
        :hide-after="0"
        placement="top"
        :width="420"
        :popper-style="{ maxWidth: 'calc(100vw - 32px)' }"
      >
        <template #reference>
          <button
            type="button"
            class="latency latency-btn"
            :class="latency.level"
            :title="`${latencyTip(latency.level)} 点击可测试上传与下载速度`"
            aria-label="测试网络传输速度"
          >延迟 {{ latency.text }}</button>
        </template>
        <SpeedTestCard :config="tab.config" :target="tab.target" compact />
      </el-popover>
      <span v-if="flash" class="flash">{{ flash }}</span>
      <span class="spacer" />
      <el-tooltip :show-after="HOVER_DELAY" content="在终端输出中查找（Ctrl+Shift+F）" placement="top">
        <el-button link size="small" :icon="Search" :class="{ on: searchOpen }" @click="searchOpen ? closeSearch() : openSearch()">查找</el-button>
      </el-tooltip>
      <TerminalSnippets @run="sendSnippet" />
      <span class="font-ctrl">
        <el-button link size="small" title="减小字号（Ctrl+-）" :disabled="fontSize <= 10" @click="changeFontSize(-1)">A-</el-button>
        <span class="mono font-val">{{ fontSize }}</span>
        <el-button link size="small" title="增大字号（Ctrl++）" :disabled="fontSize >= 24" @click="changeFontSize(1)">A+</el-button>
      </span>
      <el-tooltip :show-after="HOVER_DELAY" placement="top">
        <template #content>
          复制：选中文字后按 Ctrl+C（没选中时 Ctrl+C 是中断命令），或点右键<br />
          粘贴：Ctrl+V，或在没选中文字时点右键<br />
          链接：点击终端里的 http/https 网址可直接打开
        </template>
        <span class="hint">操作提示</span>
      </el-tooltip>
      <el-tooltip v-if="!noFiles" :show-after="HOVER_DELAY" content="打开服务器上的文件：上传、下载、新建文件夹、改名、删除" placement="top">
        <el-button link size="small" :icon="FolderOpened" :class="{ on: tab.files }" @click="toggleFiles">文件</el-button>
      </el-tooltip>
      <el-button v-if="tab.state === 'connecting'" link size="small" @click="cancelConnect">取消连接</el-button>
      <el-button v-else link size="small" :icon="RefreshRight" @click="reconnect">重新连接</el-button>
    </div>
  </div>
</template>

<style scoped>
.term-view {
  container-type: inline-size;
  position: relative;
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
  background: var(--term-bg, #1e1e1e);
}
.term-search-bar {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 4px 8px;
  background: var(--term-status-bg, #252526);
  border-bottom: 1px solid var(--term-status-border, #333);
  --cg-action-surface: rgb(255 255 255);
  --cg-action-tint: 10%;
  --cg-action-highlight: rgb(255 255 255 / .18);
  --el-text-color-regular: var(--term-fg, #e5e7eb);
  --el-text-color-primary: var(--term-fg, #f3f4f6);
  --el-fill-color-light: rgb(255 255 255 / .1);
}
.term-search-bar .el-input {
  width: 220px;
}
.search-count {
  font-size: 11.5px;
  min-width: 44px;
  text-align: center;
  color: var(--term-status-text, #a0a0a0);
}
.term-main {
  flex: 1;
  min-height: 0;
  display: flex;
}
.term-status .el-button.on {
  color: #4caf50;
}
.term-box {
  flex: 1;
  min-width: 0;
  min-height: 0;
  padding: 4px 0 0 6px;
  overflow: hidden;
}
.term-status {
  display: flex;
  align-items: center;
  gap: 8px;
  height: 26px;
  padding: 0 10px;
  font-size: 12px;
  color: var(--term-status-text, #a0a0a0);
  background: var(--term-status-bg, #252526);
  border-top: 1px solid var(--term-status-border, #333);
  --cg-action-surface: rgb(255 255 255);
  --cg-action-tint: 10%;
  --cg-action-highlight: rgb(255 255 255 / .18);
  --el-text-color-regular: var(--term-fg, #e5e7eb);
  --el-text-color-primary: var(--term-fg, #f3f4f6);
  --el-fill-color-light: rgb(255 255 255 / .1);
}
.term-status .el-button {
  color: var(--term-status-text, #a0a0a0);
  flex-shrink: 0;
  white-space: nowrap;
}
.term-status .el-button:hover:not(.is-disabled) {
  color: var(--term-fg, #fff);
}
.status-text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.broadcast-pill {
  flex-shrink: 0;
  height: 18px;
  line-height: 16px;
  padding: 0 6px;
  font-size: 11px;
}
.font-ctrl {
  flex-shrink: 0;
  display: inline-flex;
  align-items: center;
  gap: 2px;
}
.font-val {
  font-size: 11px;
  opacity: 0.75;
  min-width: 16px;
  text-align: center;
}
.led {
  flex-shrink: 0;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: #777;
}
.led.open {
  background: #4caf50;
}
.led.connecting {
  background: #e6a23c;
}
.flash {
  flex-shrink: 0;
  white-space: nowrap;
  color: #4caf50;
}
.latency {
  flex-shrink: 0;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
  cursor: default;
}
.latency-btn {
  border: 0;
  background: transparent;
  padding: 1px 6px;
  border-radius: 4px;
  font-size: inherit;
  cursor: pointer;
}
.latency-btn:hover {
  background: rgba(255, 255, 255, 0.08);
}
.latency.good {
  color: #4caf50;
}
.latency.fair {
  color: #e6a23c;
}
.latency.poor {
  color: #f56c6c;
}
.hint {
  flex-shrink: 0;
  white-space: nowrap;
  cursor: default;
  text-decoration: underline dotted;
}
@container (max-width: 640px) {
  .term-status .hint {
    display: none;
  }
}
.spacer {
  flex: 1;
}
</style>

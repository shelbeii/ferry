<script setup lang="ts">
// 文件管理先用登录用户列目录，权限不足时可用目标配置的 sudo 重试。
import { computed, defineAsyncComponent, h, nextTick, onBeforeUnmount, onMounted, ref, shallowRef, useId, watch } from 'vue'
import { ElMessage, ElMessageBox, ElNotification, ElRadio, ElRadioGroup, type DropdownInstance } from 'element-plus'
import { ArrowLeft, ArrowRight, Box, Close, CopyDocument, Delete, Document, DocumentAdd, Download, EditPen, Folder, FolderAdd, Hide, HomeFilled, Link, Lock, Refresh, Right, Search, Top, Upload, View } from '@element-plus/icons-vue'
import { bytes, call, ferry, FerryError, isSecretKind, type DirListing, type ErrorDetail, type FileAccess, type FileEntry, type FileSearchMatch, type FileSearchResult } from '../ferry'
import { downloadFeedback, fileEffect, trackTransfer, type DownloadResult, type FileJob } from '../fileTransfer'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { validRemoteName } from '../fileNames'
import { filePermissions, type FilePermissionInfo } from '../filePermissions'
import { formatFileOwner, fileOrder, type FileSortDir, type FileSortKey } from '../fileSort'
import { useFileSizes } from '../fileSizes'
import { useHoverTip } from '../hoverTip'
import { useVirtualRows } from '../virtualRows'
import FileChmodDialog from './FileChmodDialog.vue'
import FilePermissionDetails from './FilePermissionDetails.vue'
import FilePreviewDialog from './FilePreviewDialog.vue'
import FileSizeCell from './FileSizeCell.vue'
import { onFileDrop, pickDir, pickMany, reveal } from '../platform'
import { secretRequest, trustRequest, trustedTick } from '../state'
import { glass } from '../glass/runtime'

const RemoteDirectoryPicker = defineAsyncComponent(() => import('./RemoteDirectoryPicker.vue'))

const props = withDefaults(defineProps<{ config: string; target: string; initialPath?: string; initialFocus?: string; directoryOnly?: boolean; active?: boolean; initialElevated?: boolean }>(), { active: true, initialElevated: false })
const emit = defineEmits<{ directoryChange: [path: string] }>()

const path = ref('')
const home = ref('')
const pathInput = ref('')
const editingPath = ref(false)
const breadcrumbs = computed(() => path.value.split('/').filter(Boolean).map((label, i, all) => ({ label, path: '/' + all.slice(0, i + 1).join('/') })))
const entries = shallowRef<FileEntry[]>([])
const sizes = useFileSizes()
const loading = ref(false)
const error = ref('')
const elevated = ref(false)
const canSudo = ref(false)
const identity = ref('')
const login = ref('')
const runAs = ref('')
const canSetOwner = computed(() => elevated.value || identity.value === 'root')
const identityText = computed(() => elevated.value ? 'sudo（root）' : identity.value)
const fileArgs = (args: string[]) => [...args, ...(elevated.value ? ['--as-sudo'] : [])]
/** 勾选的（按名字）；只算当前列表里有的 */
const selectedNames = shallowRef(new Set<string>())
let selectAnchor: string | undefined
const focusedName = ref<string>()
const preview = ref<{ entry: FileEntry; dir: string; line?: number }>()
const query = ref('')
const showHidden = ref(true)
const navHistory = ref<string[]>([])
const navIndex = ref(-1)
const canGoBack = computed(() => navIndex.value > 0)
const canGoForward = computed(() => navIndex.value >= 0 && navIndex.value < navHistory.value.length - 1)
const moveState = ref<{ rows: FileEntry[]; fromDir: string }>()
const chmodState = ref<{ paths: string[]; mode?: string; dir: boolean }>()
const sortKey = ref<FileSortKey>('name')
const sortDir = ref<FileSortDir>('asc')
function toggleSort(key: FileSortKey) {
  if (sortKey.value === key) {
    sortDir.value = sortDir.value === 'asc' ? 'desc' : 'asc'
  } else {
    sortKey.value = key
    sortDir.value = key === 'name' ? 'asc' : 'desc'
  }
}
const allDirectoryEntries = computed(() => props.directoryOnly ? entries.value.filter(e => e.dir) : entries.value)
const hiddenCount = computed(() => allDirectoryEntries.value.reduce((n, e) => n + (e.name.startsWith('.') ? 1 : 0), 0))
const sorted = shallowRef<FileEntry[]>([])
const sorting = ref(false)
const lowerNameCache = new WeakMap<FileEntry, string>()
function lowerOf(entry: FileEntry): string {
  let v = lowerNameCache.get(entry)
  if (v === undefined) {
    v = entry.name.toLowerCase()
    lowerNameCache.set(entry, v)
  }
  return v
}
const directoryEntries = computed(() => showHidden.value ? sorted.value : sorted.value.filter(e => !e.name.startsWith('.')))
const shownEntries = computed(() => {
  const q = query.value.trim().toLowerCase()
  if (!q) return directoryEntries.value
  return directoryEntries.value.filter(e => lowerOf(e).includes(q))
})
const selected = computed(() => {
  const picked = selectedNames.value
  return picked.size ? shownEntries.value.filter(row => picked.has(row.name)) : []
})
const working = ref('')
/** 正在删除的（完整路径）：删除在后台进行，别的文件夹照常能进、能操作 */
const deleting = shallowRef(new Set<string>())
const isDeleting = (row: FileEntry) => deleting.value.has(join(path.value, row.name))
const navBusy = computed(() => loading.value || sorting.value || !!working.value)
const busy = computed(() => loading.value || sorting.value || !!working.value || !!xfer.value)
const xfer = ref<ReturnType<typeof trackTransfer>>()
let pendingDropSudo = false
const searchReads = useReadRequests()
const fileMenu = ref<DropdownInstance>()
const fileMenuLabel = useId()
const fileMenuVisible = ref(false)
const fileMenuAnchor = shallowRef<{ getBoundingClientRect: () => DOMRect }>()
const fileMenuRows = shallowRef<FileEntry[]>([])
let fileMenuScroll: { left: number; top: number } | undefined
const fileMenuRow = computed(() => fileMenuRows.value.length === 1 ? fileMenuRows.value[0] : undefined)
const archiveSuffix = /\.(tar\.gz|tgz|zip)$/i
const canExtract = computed(() => {
  const row = fileMenuRow.value
  return !!row && !row.dir && !row.link && archiveSuffix.test(row.name)
})
const dropOver = ref(false)
const root = ref<HTMLDivElement>()
let waitTrust = false
const listingReads = useReadRequests()
let loadSeq = 0
let transferSeq = 0
let context = 0
let requestedPath = ''
let requestedFocus: string | undefined
let disposed = false
let reopenPath: string | undefined
let autoSudo = true

// 远端递归搜索（按文件名 find 或按内容 grep -rnIF）
const remoteSearchOpen = ref(false)
const remoteSearchMode = ref<'name' | 'content'>('name')
const remoteSearchQuery = ref('')
const remoteSearching = ref(false)
const remoteSearchErr = ref('')
const remoteSearchResult = ref<FileSearchResult | null>(null)
let remoteSearchSeq = 0

function resetRemoteSearch(closePanel: boolean) {
  remoteSearchSeq++
  remoteSearching.value = false
  remoteSearchErr.value = ''
  remoteSearchResult.value = null
  if (closePanel) {
    remoteSearchOpen.value = false
    remoteSearchQuery.value = ''
  }
}

const join = (dir: string, name: string) => (dir.endsWith('/') ? dir + name : dir + '/' + name)
let sortDone = Promise.resolve()
let sortWorker: Worker | undefined
let sortWorkerBusy = false
let sortWorkerIdleTimer: ReturnType<typeof setTimeout> | undefined
function releaseSortWorker() {
  if (sortWorkerIdleTimer !== undefined) {
    clearTimeout(sortWorkerIdleTimer)
    sortWorkerIdleTimer = undefined
  }
  sortWorker?.terminate()
  sortWorker = undefined
  sortWorkerBusy = false
}
function scheduleSortWorkerIdle() {
  if (sortWorkerIdleTimer !== undefined) clearTimeout(sortWorkerIdleTimer)
  sortWorkerIdleTimer = setTimeout(() => {
    if (!sortWorkerBusy) releaseSortWorker()
  }, 30_000)
}
watch(() => {
  const list = allDirectoryEntries.value
  const values = sortKey.value === 'size'
    ? list.map(e => e.dir ? sizes.get(join(path.value, e.name), e)?.result?.bytes ?? -1 : e.size)
    : []
  return { list, key: sortKey.value, dir: sortDir.value, values }
}, ({ list, key, dir, values }, previous, onCleanup) => {
  const fallback = () => Array.from(fileOrder(list, key, dir, values), i => list[i])
  if (list.length < 5000 || typeof Worker === 'undefined') {
    sorted.value = fallback()
    sorting.value = false
    return
  }
  if (list !== previous?.list) sorted.value = []
  sorting.value = true
  sortDone = new Promise<void>((resolve) => {
    let active = true
    const cancelCurrent = () => {
      if (!active) return
      active = false
      // 若上一次重排仍未返回即被新排序打断，终止旧 Worker 防止过期消息串扰
      if (sortWorkerBusy) releaseSortWorker()
      resolve()
    }
    onCleanup(cancelCurrent)
    const finish = (order?: Uint32Array) => {
      if (!active) return
      active = false
      sortWorkerBusy = false
      scheduleSortWorkerIdle()
      sorted.value = order ? Array.from(order, i => list[i]) : fallback()
      sorting.value = false
      resolve()
    }
    try {
      if (sortWorkerBusy) releaseSortWorker()
      sortWorker ??= new Worker(new URL('../fileSort.worker.ts', import.meta.url), { type: 'module' })
      sortWorkerBusy = true
      sortWorker.onmessage = e => finish(e.data)
      sortWorker.onerror = () => { releaseSortWorker(); finish() }
      const rows = list.map(e => ({ name: e.name, dir: e.dir, mtime: key === 'mtime' ? e.mtime : '' }))
      sortWorker.postMessage({ entries: rows, key, dir, sizes: values })
    } catch {
      releaseSortWorker()
      finish()
    }
  })
}, { immediate: true })

const parent = computed(() => (path.value === '/' ? '' : path.value.replace(/\/[^/]+\/?$/, '') || '/'))
const percent = computed(() => (xfer.value && xfer.value.total > 0 ? Math.min(100, Math.round((xfer.value.done / xfer.value.total) * 100)) : 0))
const chosenDirectory = computed(() => {
  if (!props.directoryOnly || busy.value || error.value || !path.value) return ''
  const folder = shownEntries.value.find((entry) => entry.name === focusedName.value && entry.dir)
  return folder ? join(path.value, folder.name) : path.value
})
watch(chosenDirectory, (dir) => emit('directoryChange', dir), { immediate: true })

watch(() => [props.config, props.target, props.initialPath, props.initialFocus, props.directoryOnly], ([config, target], previous) => {
  if (config !== previous?.[0] || target !== previous?.[1]) autoSudo = true
  context++
  transferSeq++
  xfer.value?.kill()
  xfer.value = undefined
  working.value = ''
  deleting.value = new Set()
  preview.value = undefined
  moveState.value = undefined
  chmodState.value = undefined
  navHistory.value = []
  navIndex.value = -1
  elevated.value = !!props.initialElevated
  canSudo.value = !!props.initialElevated
  identity.value = ''
  pendingDropSudo = false
  reopenPath = undefined
  path.value = ''; home.value = ''; entries.value = []; clearSelection(); query.value = ''; editingPath.value = false
  resetRemoteSearch(true)
  sizes.clear()
  load(props.initialPath ?? '', props.initialFocus, false, elevated.value)
}, { immediate: true })
watch(() => props.active, (active) => {
  if (active === false) {
    if (elevated.value || loading.value || error.value) {
      reopenPath = loading.value || error.value ? requestedPath : path.value
    }
    waitTrust = false
    if (elevated.value) {
      if (xfer.value) {
        // 避免收起抽屉时静默杀掉正在进行的 sudo 上传/下载/压缩/解压：等本次传输结束后自动降权。
        pendingDropSudo = true
        loadSeq++
        listingReads.cancelAll()
        searchReads.cancelAll()
        loading.value = false
      } else {
        switchIdentity(false, false)
      }
    } else {
      loadSeq++
      listingReads.cancelAll()
      searchReads.cancelAll()
      loading.value = false
    }
  } else if (active) {
    pendingDropSudo = false
    autoSudo = true
    if (reopenPath !== undefined) {
      const dir = reopenPath
      reopenPath = undefined
      load(dir, requestedFocus)
    }
  }
})
watch(trustedTick, () => {
  if (waitTrust) load(requestedPath, requestedFocus)
})

// ---- 文件列表：只画看得见的行（目录里几千个文件时，全画出来打开、勾选、删除都要卡好几秒，整个 Ferry 跟着不动）
// 单行紧凑布局（权限与属主浓缩为单行，悬停看完整中文详情），一屏可展示近两倍条目
const ROW_HEIGHT = 42
const rowHeights = computed(() => shownEntries.value.map(() => ROW_HEIGHT))
const scroller = ref<HTMLDivElement>()
const head = ref<HTMLDivElement>()
const virtual = useVirtualRows(scroller, head, rowHeights)
const visibleRows = computed(() => {
  const [start, end] = virtual.range.value
  const list = shownEntries.value
  const out = []
  for (let i = start; i < end && i < list.length; i++) {
    out.push({ row: list[i], index: i, top: virtual.offsets.value[i], height: rowHeights.value[i], permissions: filePermissions(list[i]) })
  }
  return out
})
const emptyText = computed(() => error.value ? '目录读取失败，请重试' : query.value.trim() ? (props.directoryOnly ? '没有匹配的子目录' : '没有匹配的文件') : props.directoryOnly ? '没有子目录，可以选择当前目录' : '空文件夹')
function scrollToName(name: string) {
  virtual.scrollToIndex(shownEntries.value.findIndex((entry) => entry.name === name))
}

// 列表共用一个悬停提示：权限详情、大小说明、名字太长时的全名
const hoverTip = useHoverTip<{ entry: FileEntry; permissions: FilePermissionInfo }>((el) => {
  const kind = el.dataset.tip
  if (kind === 'size') return el.dataset.tipText ? { placement: 'left', effect: 'dark', text: el.dataset.tipText } : undefined
  if (kind === 'name') return el.scrollWidth > el.clientWidth ? { placement: 'top', effect: 'dark', text: el.textContent ?? '' } : undefined
  if (kind === 'perm') {
    const name = el.closest<HTMLElement>('[data-name]')?.dataset.name
    const entry = shownEntries.value.find((e) => e.name === name)
    return entry ? { placement: 'left', effect: 'light', data: { entry, permissions: filePermissions(entry) } } : undefined
  }
})
function onListScroll() {
  virtual.onScroll()
  hoverTip.hide()
  const list = scroller.value
  if (fileMenuScroll && list && (list.scrollLeft !== fileMenuScroll.left || list.scrollTop !== fileMenuScroll.top)) {
    fileMenu.value?.handleClose()
  }
}

watch([path, query, busy], () => fileMenu.value?.handleClose())

let unlisten: (() => void) | undefined
onMounted(async () => {
  if (props.directoryOnly) return
  unlisten = await onFileDrop(
    (x, y) => {
      if (props.active === false) return false
      const r = root.value?.getBoundingClientRect()
      if (!r || r.width <= 0 || x < r.left || x > r.right || y < r.top || y > r.bottom) return false
      const topEl = typeof document !== 'undefined' ? document.elementFromPoint(x, y) : null
      return !!topEl && !!root.value?.contains(topEl)
    },
    (paths) => upload(paths),
    (over) => (dropOver.value = over && !xfer.value),
  )
  if (disposed) unlisten?.()
})
onBeforeUnmount(() => {
  disposed = true
  fileMenuVisibility(false)
  context++; loadSeq++; transferSeq++
  listingReads.cancelAll()
  searchReads.cancelAll()
  unlisten?.()
  xfer.value?.kill()
  sizes.clear()
  hoverTip.hide()
  releaseSortWorker()
})

function canElevateListing(e: unknown): boolean {
  return e instanceof FerryError && e.detail?.kind === 'files-permission' && e.detail.canSudo === true
}

/** 连接问题：没核对主机公钥、要密码时弹出对应的框，处理好后自动重试 */
function handle(e: unknown, retry: () => void): string {
  const msg = (e as Error).message
  const d: ErrorDetail | undefined = e instanceof FerryError ? e.detail : undefined
  if (d?.kind === 'unknown-host' || (e instanceof FerryError && e.unknownHost)) {
    waitTrust = true
    trustRequest.value = { target: props.target, config: props.config }
  } else if (d && isSecretKind(d.kind)) {
    secretRequest.value = { detail: d, config: props.config, retry }
  } else if (canElevateListing(e)) {
    canSudo.value = true
    return msg + '。可切换到「以 sudo 操作」。'
  }
  return msg
}

function switchIdentity(useSudo: boolean, reload = true) {
  const dir = useSudo && error.value ? requestedPath : path.value || requestedPath
  if (!useSudo && reload) autoSudo = false
  context++
  loadSeq++
  transferSeq++
  listingReads.cancelAll()
  searchReads.cancelAll()
  pendingDropSudo = false
  void xfer.value?.kill()
  xfer.value = undefined
  loading.value = false
  working.value = ''
  deleting.value = new Set()
  clearSelection()
  sizes.clear()
  preview.value = undefined
  entries.value = []
  path.value = ''
  editingPath.value = false
  resetRemoteSearch(false)
  elevated.value = useSudo
  if (reload) void load(dir)
}

/**
 * 列出目录。soft：改名、删除、上传等操作后刷新同一个目录——留着勾选、焦点和已经统计的大小（条目变了的大小自动作废）；
 * 否则（换目录、点刷新）全部重来。historyIndex 指定历史前进/后退的目标索引，仅在目录加载成功后提交。
 */
async function load(dir: string, initialFocus?: string, soft = false, asSudo = elevated.value, fromHistory = false, historyIndex?: number): Promise<boolean> {
  if (props.active === false) {
    reopenPath = dir
    requestedFocus = initialFocus
    return false
  }
  let seq = ++loadSeq
  if (!soft) sizes.clear()
  listingReads.cancelAll()
  requestedPath = dir
  requestedFocus = initialFocus
  loading.value = true
  waitTrust = false
  const args = ['files', 'ls', props.target, ...(dir ? [dir] : []), '-c', props.config, '--unsorted']
  try {
    const r = await listingReads.run('listing', async (signal) => {
      try {
        return await readCall<DirListing>(asSudo ? [...args, '--as-sudo'] : args, signal)
      } catch (e) {
        // 传输进行中时绝不静默切换 sudo（switchIdentity 会中止正在进行的上传/下载）
        if (asSudo || !autoSudo || props.directoryOnly || !!xfer.value || seq !== loadSeq || signal.aborted || !canElevateListing(e)) throw e
        canSudo.value = true
        asSudo = true
        return readCall<DirListing>([...args, '--as-sudo'], signal)
      }
    })
    if (seq !== loadSeq) return false
    if (!r) throw new Error('目录读取失败')
    if (asSudo && !elevated.value) {
      if (xfer.value) throw new Error('当前正在传输文件，暂不自动切换为 sudo 身份')
      switchIdentity(true, false)
      seq = loadSeq
    }
    const samePath = path.value === r.path
    if (!samePath) query.value = ''
    path.value = r.path
    pathInput.value = r.path
    editingPath.value = false
    if (fromHistory && historyIndex !== undefined) {
      if (historyIndex >= 0 && historyIndex < navHistory.value.length) navIndex.value = historyIndex
    } else if (!fromHistory && r.path && navHistory.value[navIndex.value] !== r.path) {
      navHistory.value = [...navHistory.value.slice(0, navIndex.value + 1), r.path].slice(-50)
      navIndex.value = navHistory.value.length - 1
    }
    home.value = r.home
    identity.value = r.identity || ''
    canSudo.value = !!r.canSudo
    login.value = r.login || ''
    runAs.value = r.runAs || ''
    entries.value = r.entries
    if (soft && samePath) {
      // 还在的留着勾选和焦点
      const names = new Set(r.entries.map((e) => e.name))
      const kept = [...selectedNames.value].filter((name) => names.has(name))
      if (kept.length !== selectedNames.value.size) selectedNames.value = new Set(kept)
      if (focusedName.value && !names.has(focusedName.value)) focusedName.value = undefined
    } else {
      if (soft) sizes.clear() // 操作后刷新时已经换了目录
      clearSelection()
      if (!samePath) virtual.scrollToTop()
    }
    const focus = r.focus || initialFocus
    await nextTick()
    while (sorting.value && seq === loadSeq && !disposed) await sortDone
    if (seq !== loadSeq || disposed) return false
    if (focus && shownEntries.value.some((entry) => entry.name === focus)) {
      focusedName.value = focus
      nextTick(() => {
        if (seq !== loadSeq) return
        focusList()
        scrollToName(focus)
      })
    }
    error.value = ''
    return true
  } catch (e) {
    if (seq !== loadSeq || e instanceof ReadCanceled) return false
    error.value = handle(e, () => { if (seq === loadSeq) load(dir, initialFocus, soft, asSudo, fromHistory, historyIndex) })
    pathInput.value = dir
    if (!path.value) editingPath.value = true
    return false
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

watch(query, clearSelection)

function clearSelection() {
  if (selectedNames.value.size) selectedNames.value = new Set()
  selectAnchor = undefined
  focusedName.value = undefined
}

function focusList() {
  scroller.value?.focus({ preventScroll: true })
}

const canSelect = (row: FileEntry) => !navBusy.value && !isDeleting(row)
const selectableCount = computed(() => {
  if (navBusy.value) return 0
  if (!deleting.value.size) return shownEntries.value.length
  return shownEntries.value.reduce((n, row) => n + (isDeleting(row) ? 0 : 1), 0)
})
const allChecked = computed(() => selectableCount.value > 0 && selected.value.length >= selectableCount.value)

/** 点复选框：勾上 / 取消；按住 Shift 时把上次点的那行到这行都设成一样 */
function toggleRow(row: FileEntry, event: MouseEvent) {
  if (!canSelect(row)) return
  const next = new Set(selectedNames.value)
  const on = !next.has(row.name)
  const list = shownEntries.value
  const from = event.shiftKey && selectAnchor ? list.findIndex((e) => e.name === selectAnchor) : -1
  const to = list.indexOf(row)
  if (from >= 0 && to >= 0) {
    for (let i = Math.min(from, to); i <= Math.max(from, to); i++) {
      if (!canSelect(list[i])) continue
      if (on) next.add(list[i].name)
      else next.delete(list[i].name)
    }
  } else if (on) next.add(row.name)
  else next.delete(row.name)
  selectedNames.value = next
  selectAnchor = row.name
  focusedName.value = row.name
}

function toggleAll() {
  if (!selectableCount.value) return
  if (allChecked.value) {
    clearSelection()
    return
  }
  const all = shownEntries.value.filter(canSelect)
  selectedNames.value = new Set(all.map((row) => row.name))
  selectAnchor = undefined
  focusedName.value = all[0]?.name
}

// 行点击只定位，勾选由复选框处理；打开由 dblclick 单独处理。
function rowClick(row: FileEntry, event: MouseEvent) {
  if (navBusy.value || isDeleting(row) || event.detail > 1) return
  focusedName.value = row.name
  focusList()
}

function clearFocusOnBackground(event: MouseEvent) {
  if (navBusy.value || !(event.target instanceof Element) || event.target.closest('.file-row, .file-head, input, button, .el-checkbox')) return
  focusedName.value = undefined
  focusList()
}

function viewFile(row: FileEntry) {
  if (!props.directoryOnly && !navBusy.value && !row.dir && !isDeleting(row)) preview.value = { entry: row, dir: path.value }
}

function openEntry(row: FileEntry) {
  if (navBusy.value || isDeleting(row)) return
  if (row.dir) load(join(path.value, row.name))
  else viewFile(row)
}

function rowDblclick(row: FileEntry, event: MouseEvent) {
  if (event.ctrlKey || event.metaKey || event.shiftKey) return
  openEntry(row)
}

function openFileMenu(x: number, y: number, row?: FileEntry) {
  if (props.directoryOnly || navBusy.value || !path.value || (row && isDeleting(row))) return
  hoverTip.hide()
  if (row) {
    focusedName.value = row.name
    if (!selectedNames.value.has(row.name)) {
      selectedNames.value = new Set([row.name])
      selectAnchor = row.name
    }
  }
  fileMenuRows.value = row ? selected.value.filter((entry) => !isDeleting(entry)) : []
  // A scroll event queued before opening the menu may arrive after the context click.
  const list = scroller.value
  fileMenuScroll = list && { left: list.scrollLeft, top: list.scrollTop }
  const box = DOMRect.fromRect({ x, y })
  fileMenuAnchor.value = { getBoundingClientRect: () => box }
  nextTick(() => fileMenu.value?.handleOpen())
}

function onFileContext(event: MouseEvent) {
  if (props.directoryOnly || !(event.target instanceof Element) || event.target.closest('.file-head')) return
  event.preventDefault()
  event.stopPropagation()
  const name = event.target.closest<HTMLElement>('.file-row')?.dataset.name
  const row = name === undefined ? undefined : shownEntries.value.find((entry) => entry.name === name)
  if (name !== undefined && !row) return
  openFileMenu(event.clientX, event.clientY, row)
}

function openDirectoryMenu(event: MouseEvent) {
  if (fileMenuVisible.value && !fileMenuRows.value.length) {
    fileMenu.value?.handleClose()
    return
  }
  if (!(event.currentTarget instanceof HTMLElement)) return
  const rect = event.currentTarget.getBoundingClientRect()
  openFileMenu(rect.left, rect.bottom)
}

function goBack() {
  if (!canGoBack.value || loading.value) return
  const targetIdx = navIndex.value - 1
  void load(navHistory.value[targetIdx], undefined, false, elevated.value, true, targetIdx)
}

function goForward() {
  if (!canGoForward.value || loading.value) return
  const targetIdx = navIndex.value + 1
  void load(navHistory.value[targetIdx], undefined, false, elevated.value, true, targetIdx)
}

function fileMenuCommand(action: string) {
  if (busy.value) return
  focusList()
  const rows = fileMenuRows.value
  const row = fileMenuRow.value
  switch (action) {
    case 'open': if (row) openEntry(row); break
    case 'download': download(rows); break
    case 'move': openMove(rows); break
    case 'copy-path': copyPaths(rows); break
    case 'compress': archive('compress', rows); break
    case 'extract': if (canExtract.value && row) archive('extract', [row]); break
    case 'rename': if (row) rename(row); break
    case 'chmod': openChmod(rows); break
    case 'remove': remove(rows); break
    case 'upload-files': pickUpload(false); break
    case 'upload-directory': pickUpload(true); break
    case 'mkfile': mkfile(); break
    case 'mkdir': mkdir(); break
    case 'mkdir-login': mkdir('login'); break
    case 'mkdir-run-as': mkdir('run-as'); break
    case 'access': checkAccess(row ? join(path.value, row.name) : path.value); break
    case 'refresh': load(path.value); break
  }
}

function dismissFileMenu(event: KeyboardEvent) {
  if (event.key !== 'Escape') return
  event.preventDefault()
  event.stopPropagation()
  fileMenu.value?.handleClose()
  focusList()
}

function fileMenuVisibility(open: boolean) {
  fileMenuVisible.value = open
  if (open) window.addEventListener('keydown', dismissFileMenu, true)
  else {
    fileMenuScroll = undefined
    window.removeEventListener('keydown', dismissFileMenu, true)
  }
}

function listKeydown(event: KeyboardEvent) {
  const target = event.target
  if (!props.directoryOnly && (event.key === 'ContextMenu' || (event.shiftKey && event.key === 'F10'))) {
    event.preventDefault()
    event.stopPropagation()
    const name = target instanceof Element ? target.closest<HTMLElement>('.file-row')?.dataset.name : undefined
    const row = shownEntries.value.find((entry) => entry.name === (name ?? focusedName.value))
    const el = row && scroller.value?.querySelector<HTMLElement>(`[data-name="${CSS.escape(row.name)}"]`)
    const viewport = scroller.value?.getBoundingClientRect()
    const origin = el?.getBoundingClientRect() ?? viewport
    if (origin && viewport) {
      openFileMenu(Math.min(viewport.right - 1, origin.left + 24), Math.min(viewport.bottom - 1, Math.max(viewport.top, origin.bottom)), row)
    }
    return
  }
  if (target instanceof Element && target.closest('input, textarea, button, a, [contenteditable="true"]')) return
  if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'a') {
    event.preventDefault()
    if (!props.directoryOnly && !navBusy.value) toggleAll()
    return
  }
  if (navBusy.value) return
  const focusedRow = shownEntries.value.find((row) => row.name === focusedName.value)
  if (event.key === 'Enter' && focusedRow) {
    event.preventDefault(); openEntry(focusedRow)
  } else if (!props.directoryOnly && event.key === ' ' && focusedRow && canSelect(focusedRow)) {
    event.preventDefault()
    const next = new Set(selectedNames.value)
    if (next.has(focusedRow.name)) next.delete(focusedRow.name)
    else next.add(focusedRow.name)
    selectedNames.value = next
    selectAnchor = focusedRow.name
  } else if (!props.directoryOnly && event.key === 'F2') {
    const renameTarget = selected.value.length === 1 ? selected.value[0] : focusedRow
    if (renameTarget) {
      event.preventDefault(); rename(renameTarget)
    }
  } else if (!props.directoryOnly && (event.key === 'Delete' || (event.metaKey && event.key === 'Backspace'))) {
    const removeTargets = selected.value.length ? selected.value : focusedRow ? [focusedRow] : []
    if (removeTargets.length) {
      event.preventDefault(); remove(removeTargets)
    }
  } else if (event.key === 'Escape') {
    event.preventDefault(); clearSelection()
  } else if (event.altKey && event.key === 'ArrowLeft') {
    event.preventDefault(); goBack()
  } else if (event.altKey && event.key === 'ArrowRight') {
    event.preventDefault(); goForward()
  } else if (((event.altKey || event.metaKey) && event.key === 'ArrowUp') || (!event.metaKey && !event.ctrlKey && !event.altKey && event.key === 'Backspace')) {
    event.preventDefault(); if (parent.value) load(parent.value)
  } else if (event.key === 'F5' || (event.metaKey && !event.shiftKey && !event.altKey && event.key.toLowerCase() === 'r')) {
    event.preventDefault(); load(path.value)
  } else if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) {
    event.preventDefault()
    const rows = shownEntries.value.filter((row) => !isDeleting(row))
    if (!rows.length) return
    const current = rows.findIndex((row) => row.name === focusedName.value)
    let index: number
    if (event.key === 'Home') index = 0
    else if (event.key === 'End') index = rows.length - 1
    else if (current < 0) index = event.key === 'ArrowUp' ? rows.length - 1 : 0
    else index = Math.max(0, Math.min(rows.length - 1, current + (event.key === 'ArrowDown' ? 1 : -1)))
    const row = rows[index]
    focusedName.value = row.name
    scrollToName(row.name)
  }
}

async function run(args: string[], ok: string) {
  if (busy.value) return
  const at = context
  const dir = path.value
  working.value = '正在处理文件…'
  try {
    await call(fileArgs([...args, '-c', props.config]))
    if (at !== context) return
    if (ok) ElMessage.success(ok)
  } catch (e) {
    if (at !== context) return
    ElMessage.error({ message: handle(e, () => { if (at === context) run(args, ok) }), duration: 6000 })
    return
  } finally {
    if (at === context) working.value = ''
  }
  if (path.value === dir) load(dir, undefined, true)
}

async function mkdir(owner?: 'login' | 'run-as') {
  if (busy.value) return
  const at = context
  const dir = path.value
  let name: string
  try {
    const field = owner ? `文件夹名（属主 ${owner === 'login' ? login.value : runAs.value}）` : '文件夹名'
    ;({ value: name } = await ElMessageBox.prompt(field, '新建文件夹', { inputValidator: (v) => validRemoteName(v) || '请输入有效的文件夹名，不能用 .、.. 或 /' }))
  } catch {
    return
  }
  if (at !== context || dir !== path.value) return
  run(['files', 'mkdir', props.target, join(dir, name.trim()), ...(owner ? ['--owner', owner] : [])], '文件夹已创建')
}

async function mkfile() {
  if (busy.value || !path.value) return
  const at = context
  const dir = path.value
  let name: string
  try {
    ;({ value: name } = await ElMessageBox.prompt('文件名', '新建文件', {
      inputValidator: (v) => {
        if (!validRemoteName(v)) return '请输入有效的文件名，不能用 .、.. 或 /'
        if (entries.value.some((e) => e.name === v.trim())) return '同名文件或文件夹已存在'
        return true
      },
    }))
  } catch {
    return
  }
  if (at !== context || dir !== path.value) return
  const clean = name.trim()
  if (busy.value) return
  working.value = '正在创建文件…'
  try {
    await call(fileArgs(['files', 'mkfile', props.target, join(dir, clean), '-c', props.config]))
    if (at !== context) return
    ElMessage.success('文件已创建')
  } catch (e) {
    if (at !== context) return
    ElMessage.error({ message: handle(e, () => { if (at === context) void mkfile() }), duration: 6000 })
    return
  } finally {
    if (at === context) working.value = ''
  }
  if (path.value === dir) void load(dir, clean, true)
}

async function copyPaths(rows: FileEntry[]) {
  if (!path.value) return
  const text = rows.length ? rows.map((r) => join(path.value, r.name)).join('\n') : path.value
  try {
    await navigator.clipboard.writeText(text)
    ElMessage.success(rows.length > 1 ? `已复制 ${rows.length} 条路径` : '已复制完整路径')
  } catch {
    ElMessage.error('复制失败，请手动复制路径')
  }
}

function openMove(rows: FileEntry[]) {
  if (busy.value || !rows.length || !path.value) return
  moveState.value = { rows: rows.slice(), fromDir: path.value }
}

function validateMoveTarget(dst: string): string {
  const state = moveState.value
  if (!state) return ''
  const cleanDst = dst.replace(/\/+$/, '') || '/'
  const cleanFrom = state.fromDir.replace(/\/+$/, '') || '/'
  if (cleanDst === cleanFrom) return '目标目录与当前目录相同，请选择其他目录'
  for (const r of state.rows) {
    if (!r.dir) continue
    const src = join(cleanFrom, r.name)
    if (cleanDst === src || cleanDst.startsWith(src + '/')) {
      return `不能把 ${r.name} 移动到它自身或子目录中`
    }
  }
  return ''
}

async function confirmMove(dstDir: string) {
  const state = moveState.value
  if (!state || busy.value) return
  const sources = state.rows.map((r) => join(state.fromDir, r.name))
  clearSelection()
  await run(['files', 'mv', props.target, '--to', dstDir, ...sources], `已移动到 ${dstDir}`)
}

function openChmod(rows: FileEntry[]) {
  if (busy.value || !rows.length || !path.value) return
  const paths = rows.map((r) => join(path.value, r.name))
  const single = rows.length === 1 ? rows[0] : undefined
  chmodState.value = {
    paths,
    mode: single?.mode,
    dir: single ? single.dir : rows.every((r) => r.dir),
  }
}

async function confirmChmod(octal: string) {
  const state = chmodState.value
  if (!state || busy.value) return
  await run(['files', 'chmod', props.target, '--mode', octal, ...state.paths], `权限已改为 ${octal}`)
}

async function checkAccess(p: string) {
  if (!p || busy.value) return
  const at = context
  try {
    const a = await call<FileAccess>(fileArgs(['files', 'access', props.target, p, '-c', props.config]))
    if (at !== context) return
    const allowed = (ok: boolean) => ok ? '允许' : '未通过'
    const text = a.exists ? `读取 ${allowed(a.read)} · 写入 ${allowed(a.write)} · 执行或进入 ${allowed(a.execute)}` : '当前身份无法确认此路径。路径可能不存在，或上级目录不允许进入。'
    const parent = a.parentWrite === undefined ? '' : `\n编辑保存还需要写入并进入该文件实际所在的父目录，当前检查${allowed(a.parentWrite)}。`
    void ElMessageBox.alert(`${p} · ${a.identity}\n${text}${parent}`, '实际访问权限', { customStyle: { whiteSpace: 'pre-line' } }).catch(() => {})
  } catch (e) {
    if (at === context) ElMessage.error(handle(e, () => { if (at === context) void checkAccess(p) }))
  }
}

async function rename(row = selected.value[0]) {
  if (busy.value) return
  const at = context
  const dir = path.value
  if (!row) return
  let name: string
  try {
    ;({ value: name } = await ElMessageBox.prompt('新名字', `改名：${row.name}`, { inputValue: row.name, inputValidator: (v) => validRemoteName(v) || '请输入有效的名字，不能用 .、.. 或 /' }))
  } catch {
    return
  }
  if (at !== context || dir !== path.value || name.trim() === row.name) return
  run(['files', 'mv', props.target, join(dir, row.name), join(dir, name.trim())], '已改名')
}

async function remove(rows = selected.value) {
  if (busy.value) return
  const at = context
  const dir = path.value
  if (!rows.length) return
  const names = rows.map((r) => r.name + (r.dir ? '/' : ''))
  try {
    await ElMessageBox.confirm(
      `${identityText.value ? `以 ${identityText.value} ` : ''}删除 ${names.slice(0, 5).join('、')}${names.length > 5 ? ` 等 ${names.length} 项` : ''}？文件夹连同里面的东西一起删除，不能恢复。`,
      '删除',
      { type: 'warning', confirmButtonText: '删除' },
    )
  } catch {
    return
  }
  if (at !== context || dir !== path.value) return
  const paths = rows.map((r) => join(dir, r.name))
  const what = names.length === 1 ? names[0] : `${names.length} 项`
  deleting.value = new Set([...deleting.value, ...paths])
  clearSelection()
  const done = () => {
    const left = new Set(deleting.value)
    for (const p of paths) left.delete(p)
    deleting.value = left
  }
  try {
    await call(fileArgs(['files', 'rm', props.target, ...paths, '-c', props.config]))
    if (at !== context) return
    // 删掉了：直接从列表里去掉，不用等刷新
    if (path.value === dir) {
      const gone = new Set(rows.map((r) => r.name))
      entries.value = entries.value.filter((e) => !gone.has(e.name))
    }
    done()
    ElMessage.success(`已删除 ${what}`)
  } catch (e) {
    if (at !== context) return
    done()
    ElMessage.error({ message: handle(e, () => { if (at === context && path.value === dir) void remove(rows) }), duration: 6000 })
  }
  // 还在这个文件夹时在后台刷新一次（可能没删全、或者别人也改了）
  if (path.value === dir && !loading.value) load(dir, undefined, true)
}

async function archive(operation: 'compress' | 'extract', rows: FileEntry[]) {
  if (busy.value || !rows.length) return
  const at = context
  const dir = path.value
  const compress = operation === 'compress'
  const title = compress ? '压缩为 ZIP' : '解压到文件夹'
  const base = compress
    ? (rows.length === 1 ? rows[0].name : dir.split('/').filter(Boolean).at(-1) || '归档')
    : rows[0].name.replace(archiveSuffix, '') || '解压文件'
  const outputName = (value: string) => {
    const name = value.trim()
    return compress && !/\.zip$/i.test(name) ? name + '.zip' : name
  }
  let name: string
  try {
    ;({ value: name } = await ElMessageBox.prompt(
      compress ? '压缩包名称' : '新文件夹名称（解压后的文件默认采用仅所有者可读写的严格权限，如需共享可右键「修改权限」）',
      title,
      {
        inputValue: compress ? base + '.zip' : base,
        inputValidator: (value) => {
          if (!validRemoteName(value)) return '请输入有效的名称，不能用 .、.. 或 /'
          if (entries.value.some((entry) => entry.name === outputName(value))) return '这个名称已存在，请换一个'
          return true
        },
      },
    ))
  } catch {
    return
  }
  if (at !== context || dir !== path.value || busy.value) return
  name = outputName(name)
  const args = ['files', operation, props.target, '--to', join(dir, name), ...rows.map((row) => join(dir, row.name))]
  transfer(operation, args, compress ? `正在压缩到 ${name}` : `正在解压到 ${name}`, () => {
    ElMessage.success(`已${compress ? '压缩' : '解压'}到 ${name}`)
    if (path.value === dir) load(dir, undefined, true)
  })
}

async function pickUpload(directory: boolean) {
  const at = context
  const paths = await pickMany(directory ? '选择要上传的文件夹' : '选择要上传的文件', directory)
  if (at === context && paths.length) upload(paths)
}

function upload(locals: string[]) {
  if (busy.value || !path.value) {
    ElMessage.warning('请等待当前操作完成后再上传')
    return
  }
  const dir = path.value
  const what = locals.length === 1 ? (locals[0].split(/[\\/]/).pop() ?? '') : `${locals.length} 项`
  transfer('upload', ['files', 'upload', props.target, '--dir', dir, ...locals], `上传 ${what} 到 ${dir}`, () => {
    ElMessage.success(`已上传 ${what}`)
    if (path.value === dir) load(dir, undefined, true)
  })
}

const downloadDirKey = 'ferry:downloadDir'

async function download(rows: FileEntry[], remoteDir = path.value, asSudo = false) {
  if (!rows.length) return
  if (busy.value) {
    ElMessage.warning('请等待当前操作完成后再下载')
    return
  }
  const at = context
  let lastDir = ''
  try {
    lastDir = localStorage.getItem(downloadDirKey) || ''
  } catch {
    // 忽略存储读取失败
  }
  const dir = await pickDir('下载到哪个文件夹', lastDir || undefined)
  if (!dir || at !== context || busy.value) return
  try {
    localStorage.setItem(downloadDirKey, dir)
  } catch {
    // 只是记一下
  }
  const what = rows.length === 1 ? rows[0].name : `${rows.length} 项`
  const first = rows[0].name
  const singleFile = rows.length === 1 && !rows[0].dir
  transfer<DownloadResult>('download', ['files', 'download', props.target, '--to', dir, ...(asSudo && !elevated.value ? ['--as-sudo'] : []), ...rows.map((r) => join(remoteDir, r.name))], `下载 ${what}`, (data) => {
    const result = downloadFeedback(data, what, dir, dir.replace(/[\\/]$/, '') + (dir.includes('\\') ? '\\' : '/') + first)
    ElNotification({
      type: 'success',
      title: result.title,
      message: result.message,
      onClick: () => reveal(result.first),
    })
  }, undefined, singleFile)
}

/** 文件传输和归档任务共用进度与取消，上传和下载可以在确认后覆盖。 */
function transfer<T = unknown>(kind: FileJob, args: string[], what: string, done: (data?: T) => void, mode: 'skip' | 'overwrite' | undefined = undefined, singleFile = false) {
  if (xfer.value) return
  const seq = ++transferSeq
  const at = context
  const flags = mode === 'overwrite' ? ['--overwrite'] : mode === 'skip' ? ['--skip-existing'] : []
  const r = ferry<T>(fileArgs([...args, '-c', props.config, ...flags]), (l) => {
    if (seq === transferSeq && l.kind === 'progress' && xfer.value && !xfer.value.canceling) {
      xfer.value.update(l.label ?? '', l.done ?? 0, l.total ?? 0)
    }
  })
  const job = trackTransfer(kind, what, r, msg => { if (seq === transferSeq) ElMessage.error(msg) }, singleFile)
  xfer.value = job
  const settlePendingSudo = () => {
    if (pendingDropSudo && props.active === false && elevated.value) {
      pendingDropSudo = false
      switchIdentity(false, false)
    }
  }
  r.done.then(async (res) => {
    if (seq !== transferSeq) return
    xfer.value = undefined
    if (res.ok) {
      done(res.data)
      settlePendingSudo()
      return
    }
    if (res.detail?.kind !== 'files-exist' && (job.killDelivered || res.error === '已取消')) {
      const partial = res.error && res.error.startsWith('已完成 ') ? res.error : ''
      if (kind === 'upload' && partial) void load(path.value, undefined, true)
      if (singleFile && kind === 'download' && !partial) {
        ElMessage.info({ message: fileEffect(kind, 'cancelled', true), duration: 3000 })
      } else {
        ElMessage.warning({ message: partial || fileEffect(kind, 'cancelled'), duration: 8000 })
      }
      settlePendingSudo()
      return
    }
    if (!mode && (kind === 'upload' || kind === 'download') && res.detail?.kind === 'files-exist') {
      const action = ref('skip')
      try {
        const names = res.detail.names ?? []
        const list = names.slice(0, 5).join('、') + (names.length > 5 ? ` 等 ${names.length} 项` : '')
        if (kind === 'download') {
          await ElMessageBox.confirm(() => h('div', [
            h('p', `本机已经有 ${list}。跳过目录会同时跳过其全部内容。`),
            h(ElRadioGroup, {
              modelValue: action.value, 'onUpdate:modelValue': value => { action.value = String(value) },
            }, () => [
              h(ElRadio, { value: 'skip' }, () => '跳过已有项'),
              h(ElRadio, { value: 'overwrite' }, () => '覆盖同名文件'),
            ]),
          ]), '选择下载方式', { type: 'warning', confirmButtonText: '继续下载' })
        } else {
          await ElMessageBox.confirm(`服务器上已经有 ${list}，${identityText.value ? '以 ' + identityText.value + ' ' : ''}覆盖吗？`,
            '已经存在', { type: 'warning', confirmButtonText: '覆盖' })
        }
      } catch {
        settlePendingSudo()
        return
      }
      if (seq !== transferSeq) {
        settlePendingSudo()
        return
      }
      return transfer(kind, args, what, done, kind === 'download' && action.value === 'skip' ? 'skip' : 'overwrite', singleFile)
    }
    const err = new FerryError(res.error ?? '未知错误', res.detail)
    ElMessage.error({ message: handle(err, () => { if (at === context && seq === transferSeq) transfer(kind, args, what, done, mode, singleFile) }), duration: 6000 })
    settlePendingSudo()
  }, (err: Error) => {
    if (seq !== transferSeq) return
    xfer.value = undefined
    if (job.killDelivered) ElMessage.warning(fileEffect(kind, 'cancelled'))
    else ElMessage.error(err.message)
    settlePendingSudo()
  })
}

function time(t: string) {
  const d = new Date(t)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

async function runRemoteSearch() {
  const q = remoteSearchQuery.value.trim()
  if (!q || !path.value) return
  const seq = ++remoteSearchSeq
  const at = context
  remoteSearching.value = true
  remoteSearchErr.value = ''
  try {
    const res = await searchReads.run('search', (signal) =>
      readCall<FileSearchResult>(
        fileArgs(['files', 'search', props.target, path.value, '--q', q, '--mode', remoteSearchMode.value, '-c', props.config]),
        signal,
      ),
    )
    if (seq !== remoteSearchSeq || at !== context) return
    remoteSearchResult.value = res
  } catch (e) {
    if (seq !== remoteSearchSeq || at !== context || e instanceof ReadCanceled) return
    remoteSearchErr.value = handle(e, () => {
      if (at === context) void runRemoteSearch()
    })
  } finally {
    if (seq === remoteSearchSeq) remoteSearching.value = false
  }
}

function cancelRemoteSearch() {
  remoteSearchSeq++
  searchReads.cancelAll()
  remoteSearching.value = false
}

function openSearchMatch(m: FileSearchMatch) {
  if (m.dir) {
    void load(m.path)
    return
  }
  const idx = m.path.lastIndexOf('/')
  const dir = idx > 0 ? m.path.slice(0, idx) : '/'
  const name = idx >= 0 ? m.path.slice(idx + 1) : m.path
  void load(dir, name)
  if (m.line && m.line > 0) {
    preview.value = { dir, entry: { name, size: 0, mode: '-rw-r--r--', dir: false, mtime: '' }, line: m.line }
  }
}

function toggleRemoteSearch() {
  remoteSearchOpen.value = !remoteSearchOpen.value
  if (!remoteSearchOpen.value) {
    cancelRemoteSearch()
    remoteSearchErr.value = ''
  }
}
</script>

<template>
  <div ref="root" class="files" :class="{ over: dropOver, 'glass-head': glass.enabled, 'directory-picker': directoryOnly }">
    <div v-if="canSudo || identityText" class="bar file-identity">
      <span v-if="identityText" class="muted small" role="status">操作身份 {{ identityText }}</span>
      <el-button v-if="canSudo || elevated" size="small" :type="elevated ? 'warning' : undefined" :disabled="busy" @click="switchIdentity(!elevated)">
        {{ elevated ? '退出 sudo 操作' : '以 sudo 操作' }}
      </el-button>
    </div>
    <div class="bar">
      <el-tooltip :show-after="HOVER_DELAY" content="后退（Alt+←）" placement="bottom">
        <el-button size="small" :icon="ArrowLeft" aria-label="后退" :disabled="!canGoBack || loading" @click="goBack" />
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" content="前进（Alt+→）" placement="bottom">
        <el-button size="small" :icon="ArrowRight" aria-label="前进" :disabled="!canGoForward || loading" @click="goForward" />
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" content="上一级（Alt+↑）" placement="bottom">
        <el-button size="small" :icon="Top" aria-label="上一级目录" :disabled="!parent" @click="load(parent)" />
      </el-tooltip>
      <el-tooltip :show-after="HOVER_DELAY" content="主目录" placement="bottom">
        <el-button size="small" :icon="HomeFilled" aria-label="主目录" @click="load(home)" />
      </el-tooltip>
      <el-input v-if="editingPath" v-model="pathInput" size="small" class="path" aria-label="服务器路径" @keyup.enter="load(pathInput.trim()); editingPath = false" @keyup.esc="editingPath = false" />
      <nav v-else class="file-breadcrumbs" aria-label="服务器文件路径">
        <button type="button" aria-label="根目录" title="/" @click="load('/')">/</button>
        <template v-for="(crumb, i) in breadcrumbs" :key="crumb.path">
          <el-icon class="file-crumb-separator" aria-hidden="true"><ArrowRight /></el-icon>
          <button type="button" :class="{ current: i === breadcrumbs.length - 1 }" :aria-current="i === breadcrumbs.length - 1 ? 'page' : undefined" :title="crumb.path" @click="load(crumb.path)">{{ crumb.label }}</button>
        </template>
      </nav>
      <el-button size="small" text @click="editingPath = !editingPath">{{ editingPath ? '收起' : '路径' }}</el-button>
      <el-tooltip :show-after="HOVER_DELAY" content="刷新（F5）" placement="bottom">
        <el-button size="small" :icon="Refresh" :loading="loading" aria-label="刷新目录" @click="load(path)" />
      </el-tooltip>
    </div>
    <div v-if="directoryOnly" class="bar">
      <el-button size="small" :icon="FolderAdd" :disabled="busy || !path" @click="mkdir()">新建文件夹</el-button>
    </div>

    <div v-if="!directoryOnly && selected.length" class="batch-bar file-toolbar-row" role="toolbar" aria-label="批量文件操作">
      <span class="batch-count">已勾选 {{ selected.length }} 项</span>
      <el-button size="small" :icon="Download" :disabled="busy" @click="download(selected)">下载</el-button>
      <el-button size="small" :icon="Right" :disabled="busy" @click="openMove(selected)">移动…</el-button>
      <el-button size="small" :icon="Box" :disabled="busy" @click="archive('compress', selected)">压缩</el-button>
      <el-button size="small" :icon="Lock" :disabled="busy" @click="openChmod(selected)">改权限…</el-button>
      <el-button size="small" :icon="CopyDocument" @click="copyPaths(selected)">复制路径</el-button>
      <el-button size="small" type="danger" plain :icon="Delete" :disabled="busy" @click="remove(selected)">删除</el-button>
      <span class="batch-spacer" />
      <el-button size="small" text @click="clearSelection">取消勾选</el-button>
    </div>
    <div v-else class="file-filter file-toolbar-row">
      <el-dropdown v-if="!directoryOnly" trigger="click" :disabled="busy || !path" @command="fileMenuCommand">
        <el-button size="small" :icon="Upload" :disabled="busy || !path">上传</el-button>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="upload-files" :icon="Upload">上传文件…</el-dropdown-item>
            <el-dropdown-item command="upload-directory" :icon="Upload">上传文件夹…</el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
      <el-dropdown v-if="!directoryOnly" trigger="click" :disabled="busy || !path" @command="fileMenuCommand">
        <el-button size="small" :icon="FolderAdd" :disabled="busy || !path">新建</el-button>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="mkfile" :icon="DocumentAdd">新建文件…</el-dropdown-item>
            <el-dropdown-item command="mkdir" :icon="FolderAdd">新建文件夹…</el-dropdown-item>
            <el-dropdown-item v-if="canSetOwner && login && login !== 'root'" command="mkdir-login" divided>新建给登录用户的文件夹…</el-dropdown-item>
            <el-dropdown-item v-if="canSetOwner && runAs" command="mkdir-run-as">新建给运行用户的文件夹…</el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
      <el-input v-model="query" size="small" :placeholder="directoryOnly ? '搜索子目录' : '过滤当前文件夹'" clearable :aria-label="directoryOnly ? '搜索子目录' : '过滤当前文件夹'" />
      <el-tooltip v-if="!directoryOnly" :show-after="HOVER_DELAY" content="在服务器当前目录及子目录中按文件名或文件内容搜索" placement="bottom">
        <el-button size="small" :icon="Search" :type="remoteSearchOpen ? 'primary' : undefined" :disabled="navBusy || !path" @click="toggleRemoteSearch">远端搜索</el-button>
      </el-tooltip>
      <el-tooltip v-if="hiddenCount > 0 || !showHidden" :show-after="HOVER_DELAY" :content="showHidden ? '点击隐藏以 . 开头的隐藏文件' : `已隐藏 ${hiddenCount} 个点文件，点击显示`" placement="bottom">
        <el-button size="small" text :type="!showHidden ? 'primary' : undefined" :icon="Hide" @click="showHidden = !showHidden">{{ showHidden ? '隐藏项' : `隐藏项(${hiddenCount})` }}</el-button>
      </el-tooltip>
      <span class="muted small">{{ shownEntries.length }} / {{ directoryEntries.length }} 项</span>
      <el-button v-if="!directoryOnly" size="small" text aria-haspopup="menu" :aria-expanded="fileMenuVisible && !fileMenuRows.length" :disabled="busy || !path" @click="openDirectoryMenu">更多操作</el-button>
    </div>
    <div v-if="!directoryOnly && remoteSearchOpen" class="remote-search-box">
      <div class="remote-search-bar">
        <el-radio-group v-model="remoteSearchMode" size="small">
          <el-radio-button value="name">文件名</el-radio-button>
          <el-radio-button value="content">内容</el-radio-button>
        </el-radio-group>
        <el-input
          v-model="remoteSearchQuery"
          size="small"
          clearable
          :placeholder="remoteSearchMode === 'name' ? `在 ${path || '/'} 下递归按文件名搜索（如 *.conf）` : `在 ${path || '/'} 下按文件内容搜索（固定文本）`"
          @keyup.enter="runRemoteSearch"
        />
        <el-button v-if="remoteSearching" size="small" type="danger" plain @click="cancelRemoteSearch">停止</el-button>
        <el-button v-else size="small" type="primary" :icon="Search" :disabled="!remoteSearchQuery.trim() || !path" @click="runRemoteSearch">搜索</el-button>
        <el-button size="small" text :icon="Close" aria-label="关闭远端搜索" @click="toggleRemoteSearch" />
      </div>
      <el-alert v-if="remoteSearchErr" type="error" :closable="false" show-icon :title="remoteSearchErr" class="remote-search-err" />
      <div v-else-if="remoteSearchResult" class="remote-search-res">
        <div class="remote-search-meta muted small">
          <span>在 {{ remoteSearchResult.dir }} 找到 {{ remoteSearchResult.matches.length }} 条匹配</span>
          <span v-if="remoteSearchResult.truncated">（结果已截断，请缩小范围）</span>
        </div>
        <div v-if="!remoteSearchResult.matches.length" class="remote-search-empty muted small">未找到匹配项</div>
        <ul v-else class="remote-search-list">
          <li v-for="(m, idx) in remoteSearchResult.matches" :key="`${m.path}:${m.line ?? 0}:${idx}`" @click="openSearchMatch(m)">
            <el-icon><Folder v-if="m.dir" /><Document v-else /></el-icon>
            <span class="mono rs-path" :title="m.path">{{ m.path }}</span>
            <span v-if="m.line" class="mono rs-line">:{{ m.line }}</span>
            <span v-if="m.preview" class="mono rs-preview muted">{{ m.preview }}</span>
          </li>
        </ul>
      </div>
    </div>
    <el-alert v-if="error" type="error" :closable="false" show-icon class="err" :title="error"><el-button link type="primary" @click="load(requestedPath, requestedFocus)">重试</el-button></el-alert>
    <div
      v-loading="(loading || sorting) && !shownEntries.length"
      class="list-wrap ferry-refresh-host"
      :class="{ 'ferry-refresh-shimmer': (loading || sorting) && shownEntries.length > 0 }"
    >
      <div
        ref="scroller"
        class="list"
        tabindex="0"
        role="table"
        :aria-label="directoryOnly ? '服务器目录列表' : '服务器文件列表'"
        :aria-rowcount="shownEntries.length + 1"
        @scroll="onListScroll"
        @click="clearFocusOnBackground"
        @contextmenu="onFileContext"
        @keydown="listKeydown"
        @mouseover="hoverTip.over"
        @focusin="hoverTip.over"
        @mouseleave="hoverTip.hide"
        @focusout="hoverTip.hide"
      >
        <div ref="head" class="file-head file-grid" role="row" aria-rowindex="1">
          <span v-if="!directoryOnly" class="file-check" role="columnheader" @click.stop="toggleAll">
            <el-checkbox :model-value="allChecked" :indeterminate="!allChecked && selected.length > 0" :disabled="!selectableCount" aria-label="全选" @click.prevent />
          </span>
          <span role="columnheader" :aria-sort="sortKey === 'name' ? (sortDir === 'asc' ? 'ascending' : 'descending') : 'none'">
            <button type="button" class="sort-btn" :class="{ active: sortKey === 'name' }" @click="toggleSort('name')">名称<span v-if="sortKey === 'name'" class="sort-arrow">{{ sortDir === 'asc' ? '↑' : '↓' }}</span></button>
          </span>
          <span v-if="!directoryOnly" role="columnheader" class="file-size" :aria-sort="sortKey === 'size' ? (sortDir === 'asc' ? 'ascending' : 'descending') : 'none'">
            <button type="button" class="sort-btn right" :class="{ active: sortKey === 'size' }" @click="toggleSort('size')">大小<span v-if="sortKey === 'size'" class="sort-arrow">{{ sortDir === 'asc' ? '↑' : '↓' }}</span></button>
          </span>
          <span role="columnheader" :aria-sort="sortKey === 'mtime' ? (sortDir === 'asc' ? 'ascending' : 'descending') : 'none'">
            <button type="button" class="sort-btn" :class="{ active: sortKey === 'mtime' }" @click="toggleSort('mtime')">修改时间<span v-if="sortKey === 'mtime'" class="sort-arrow">{{ sortDir === 'asc' ? '↑' : '↓' }}</span></button>
          </span>
          <span role="columnheader">权限 / 属主</span>
        </div>
        <div class="file-body" :style="{ height: `${virtual.total.value}px` }">
          <div
            v-for="item in visibleRows"
            :key="item.row.name"
            class="file-row file-grid"
            :class="{ 'is-deleting': isDeleting(item.row), 'file-selected': selectedNames.has(item.row.name), 'file-focused': focusedName === item.row.name }"
            :style="{ transform: `translateY(${item.top}px)`, height: `${item.height}px` }"
            role="row"
            :aria-rowindex="item.index + 2"
            :aria-selected="directoryOnly ? focusedName === item.row.name : selectedNames.has(item.row.name)"
            :data-name="item.row.name"
            @click="rowClick(item.row, $event)"
            @dblclick="rowDblclick(item.row, $event)"
          >
            <span v-if="!directoryOnly" class="file-check" role="cell" @click.stop="toggleRow(item.row, $event)" @dblclick.stop>
              <el-checkbox :model-value="selectedNames.has(item.row.name)" :disabled="!canSelect(item.row)" :aria-label="`勾选 ${item.row.name}`" @click.prevent />
            </span>
            <span class="name" :class="{ dir: item.row.dir, 'broken-link': item.row.brokenLink }" role="cell">
              <el-icon><Folder v-if="item.row.dir" /><Document v-else /></el-icon>
              <span class="name-text" data-tip="name">{{ item.row.name }}</span>
              <el-icon v-if="item.row.link" class="link"><Link /></el-icon>
              <span v-if="item.row.linkTarget" class="link-target mono" :title="`→ ${item.row.linkTarget}`">→ {{ item.row.linkTarget }}</span>
              <span v-if="item.row.brokenLink" class="broken-tag">断链</span>
              <span v-if="isDeleting(item.row)" class="deleting">删除中…</span>
            </span>
            <span v-if="!directoryOnly" class="file-size" role="cell">
              <FileSizeCell
                :entry="item.row"
                :state="sizes.get(join(path, item.row.name), item.row)"
                :disabled="navBusy || isDeleting(item.row)"
                @measure="sizes.measure(config, target, join(path, item.row.name), item.row, elevated, handle)"
                @cancel="sizes.cancel(join(path, item.row.name))"
              />
            </span>
            <span role="cell" class="mtime-cell">{{ time(item.row.mtime) }}</span>
            <span role="cell">
              <span class="permission-summary" data-tip="perm" tabindex="0" @click.stop @dblclick.stop>
                <span v-if="item.permissions.octal" class="perm-octal mono">{{ item.permissions.octal }}</span>
                <span class="perm-compact">{{ item.permissions.compact }}</span>
                <span v-if="item.permissions.special.length" class="perm-special-badge">特</span>
                <span v-if="formatFileOwner(item.row)" class="perm-owner mono">{{ formatFileOwner(item.row) }}</span>
              </span>
            </span>
          </div>
        </div>
        <div v-if="!shownEntries.length && !loading && !sorting" class="file-empty">{{ emptyText }}</div>
      </div>
    </div>
    <span v-if="!directoryOnly" :id="fileMenuLabel" hidden>文件操作</span>
    <el-dropdown
      v-if="!directoryOnly"
      ref="fileMenu"
      :id="fileMenuLabel"
      class="file-context-anchor"
      popper-class="file-context-popper"
      trigger="click"
      placement="bottom-start"
      :show-arrow="false"
      :virtual-ref="fileMenuAnchor"
      virtual-triggering
      @command="fileMenuCommand"
      @visible-change="fileMenuVisibility"
    >
      <template #dropdown>
        <el-dropdown-menu>
          <template v-if="fileMenuRows.length">
            <el-dropdown-item v-if="fileMenuRow" command="open" :icon="fileMenuRow.dir ? Folder : View">{{ fileMenuRow.dir ? '打开' : '查看内容' }}</el-dropdown-item>
            <el-dropdown-item command="download" :icon="Download" :disabled="!!xfer">下载…</el-dropdown-item>
            <el-dropdown-item command="copy-path" :icon="CopyDocument">{{ fileMenuRows.length > 1 ? '复制所选路径' : '复制完整路径' }}</el-dropdown-item>
            <el-dropdown-item command="move" :icon="Right" :disabled="!!xfer" divided>移动到…</el-dropdown-item>
            <el-dropdown-item command="compress" :icon="Box" :disabled="!!xfer">压缩为 ZIP…</el-dropdown-item>
            <el-dropdown-item v-if="canExtract" command="extract" :icon="FolderAdd" :disabled="!!xfer">解压到文件夹…</el-dropdown-item>
            <el-dropdown-item v-if="fileMenuRow" command="rename" :icon="EditPen" :disabled="!!xfer" divided>改名…</el-dropdown-item>
            <el-dropdown-item command="chmod" :icon="Lock" :disabled="!!xfer" :divided="!fileMenuRow">修改权限…</el-dropdown-item>
            <el-dropdown-item v-if="fileMenuRow" command="access">检查实际访问权限…</el-dropdown-item>
            <el-dropdown-item command="remove" :icon="Delete" class="file-menu-danger" :disabled="!!xfer" divided>删除…</el-dropdown-item>
          </template>
          <template v-else>
            <el-dropdown-item command="upload-files" :icon="Upload">上传文件…</el-dropdown-item>
            <el-dropdown-item command="upload-directory" :icon="Upload">上传文件夹…</el-dropdown-item>
            <el-dropdown-item command="mkfile" :icon="DocumentAdd" divided>新建文件…</el-dropdown-item>
            <el-dropdown-item command="mkdir" :icon="FolderAdd">新建文件夹…</el-dropdown-item>
            <el-dropdown-item v-if="canSetOwner && login && login !== 'root'" command="mkdir-login">新建给登录用户的文件夹…</el-dropdown-item>
            <el-dropdown-item v-if="canSetOwner && runAs" command="mkdir-run-as">新建给运行用户的文件夹…</el-dropdown-item>
            <el-dropdown-item command="copy-path" :icon="CopyDocument" divided>复制当前目录路径</el-dropdown-item>
            <el-dropdown-item command="access">检查目录实际访问权限…</el-dropdown-item>
            <el-dropdown-item command="refresh" :icon="Refresh" divided>刷新目录</el-dropdown-item>
          </template>
        </el-dropdown-menu>
      </template>
    </el-dropdown>
    <el-tooltip :visible="!!hoverTip.tip.value" virtual-triggering :virtual-ref="hoverTip.tip.value?.el" :placement="hoverTip.tip.value?.placement ?? 'top'" :effect="hoverTip.tip.value?.effect ?? 'dark'">
      <template #content>
        <FilePermissionDetails
          v-if="hoverTip.tip.value?.data"
          :permissions="hoverTip.tip.value.data.permissions"
          :mode="hoverTip.tip.value.data.entry.mode"
          :dir="hoverTip.tip.value.data.entry.dir"
          :uid="hoverTip.tip.value.data.entry.uid"
          :gid="hoverTip.tip.value.data.entry.gid"
          :owner="hoverTip.tip.value.data.entry.owner"
          :group="hoverTip.tip.value.data.entry.group"
          :link-target="hoverTip.tip.value.data.entry.linkTarget"
          :broken-link="hoverTip.tip.value.data.entry.brokenLink"
        />
        <span v-else>{{ hoverTip.tip.value?.text }}</span>
      </template>
    </el-tooltip>

    <div v-if="xfer" class="xfer">
      <div class="xfer-head">
        <span class="xfer-what">{{ xfer.what }}</span>
        <el-button link size="small" :disabled="xfer.canceling" @click="xfer.kill()">{{ xfer.canceling ? '正在取消…' : '取消' }}</el-button>
      </div>
      <div class="muted small" role="status">{{ fileEffect(xfer.kind, xfer.canceling ? 'canceling' : 'running', xfer.singleFile) }}</div>
      <el-progress :percentage="percent" :stroke-width="6" :indeterminate="xfer.total <= 0" :show-text="xfer.total > 0" />
      <div class="muted small mono">{{ xfer.file }} {{ xfer.total ? `${bytes(xfer.done)} / ${bytes(xfer.total)}` : (xfer.done ? bytes(xfer.done) : '') }}{{ xfer.speed > 0 && !xfer.canceling ? ` · ${bytes(xfer.speed)}/s` : '' }}{{ xfer.eta && !xfer.canceling ? ` · ${xfer.eta}` : '' }}</div>
    </div>
    <div v-else class="muted small tip" role="status">{{ working || (directoryOnly ? '单击选中目录，双击进入；未选中子目录时使用当前目录' : deleting.size ? `正在删除 ${deleting.size} 项，可以继续浏览别的文件夹` : '右键打开操作菜单，支持勾选多项和拖入文件上传。键盘可按 Shift+F10。') }}</div>
    <div v-if="dropOver" class="drop">松开就上传到 {{ path }}</div>
    <FilePreviewDialog v-if="preview" :config="config" :target="target" :path="join(preview.dir, preview.entry.name)" :line="preview.line" :as-sudo="elevated" :transfer="xfer?.kind === 'download' ? xfer : undefined" @close="preview = undefined" @download="download([preview!.entry], preview!.dir, $event)" @saved="load(path, undefined, true)" />
    <RemoteDirectoryPicker v-if="!directoryOnly && moveState" :config="config" :target="target" :path="moveState.fromDir" :as-sudo="elevated" :validate="validateMoveTarget" @select="confirmMove" @close="moveState = undefined" />
    <FileChmodDialog v-if="!directoryOnly && chmodState" :paths="chmodState.paths" :initial-mode="chmodState.mode" :dir="chmodState.dir" :saving="!!working" @confirm="confirmChmod" @close="chmodState = undefined" />
  </div>
</template>

<style scoped>
.file-context-anchor { position: absolute; }
:global(.file-context-popper .file-menu-danger) { color: var(--el-color-danger); }
/* 液态玻璃：表头吸顶，文件行从它下面滚过，表头是磨砂玻璃 */
.glass-head .file-head {
  /* 深浅跟着设置里的「玻璃透明度」（--cg-k、--cg-blur-k，见 glass/runtime.ts），保底可读性防止滚动行文字透叠 */
  background: color-mix(in srgb, var(--el-bg-color) clamp(54%, calc(68% * var(--cg-k, 1)), 96%), transparent);
  -webkit-backdrop-filter: blur(max(8px, calc(14px * var(--cg-blur-k, 1)))) saturate(1.3);
  backdrop-filter: blur(max(8px, calc(14px * var(--cg-blur-k, 1)))) saturate(1.3);
}
@media (prefers-reduced-transparency: reduce), (forced-colors: active) {
  .glass-head .file-head {
    background: var(--el-bg-color) !important;
    -webkit-backdrop-filter: none !important;
    backdrop-filter: none !important;
  }
}
.file-breadcrumbs { display: flex; align-items: center; gap: 2px; flex: 1; min-width: 0; overflow-x: auto; overflow-y: hidden; white-space: nowrap; font-size: 16px; line-height: 24px; }
.file-breadcrumbs .file-crumb-separator { flex-shrink: 0; color: var(--el-text-color-placeholder); font-size: 12px; }
.file-breadcrumbs button { flex-shrink: 0; border: 0; background: none; color: var(--el-text-color-regular); cursor: pointer; padding: 4px 7px; border-radius: 5px; font: inherit; }
.file-breadcrumbs button.current { color: var(--el-text-color-primary); font-weight: 600; }
.file-breadcrumbs button:hover { color: var(--el-color-primary); background: var(--el-fill-color-light); }
.file-breadcrumbs button:focus-visible { outline: 2px solid var(--el-color-primary-light-5); outline-offset: -2px; }
/* 工具栏与批量操作栏共用同一固定高度槽位，勾选/取消勾选时下方文件列表不发生上下跳动。 */
.file-toolbar-row {
  display: flex;
  align-items: center;
  flex-shrink: 0;
  height: 36px;
  box-sizing: border-box;
}
.file-filter { gap: 8px; }
.file-filter .el-input { flex: 1; min-width: 100px; }
.file-filter > span { white-space: nowrap; }
.batch-bar {
  flex-wrap: nowrap;
  gap: 6px;
  padding: 0 8px;
  border-radius: 6px;
  background: var(--el-color-primary-light-9);
  border: 1px solid var(--el-color-primary-light-7);
  overflow-x: auto;
  overflow-y: hidden;
  scrollbar-width: none;
}
.batch-bar::-webkit-scrollbar { display: none; }
.batch-bar > :not(.batch-spacer) { flex-shrink: 0; }
.batch-bar .el-button + .el-button { margin-left: 0; }
.batch-bar :deep(.el-button--small) { height: 26px; }
.batch-count { font-size: 13px; font-weight: 500; color: var(--el-color-primary); white-space: nowrap; margin-right: 4px; }
.batch-spacer { flex: 1; min-width: 0; }
.bar :deep(.el-button--small), .file-filter :deep(.el-button--small) { font-size: 14px; height: 30px; }
.path, .file-filter .el-input { --el-input-height: 30px; --el-input-text-height: 28px; --el-input-text-color: var(--el-text-color-regular); font-size: 14px; }
.files {
  position: relative;
  box-sizing: border-box;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  height: 100%;
  min-height: 0;
  padding: 6px 8px;
  background: var(--el-bg-color);
  color: var(--el-text-color-primary);
}
.bar {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-shrink: 0;
  overflow-x: auto;
  overflow-y: hidden;
}
.bar > *:not(.path, .file-breadcrumbs) { flex-shrink: 0; }
.bar .el-button + .el-button {
  margin-left: 0;
}
/* 加载遮罩默认向外扩 1px，会触发工具栏的自动滚动并撑高这一行。 */
.bar :deep(.el-button.is-loading::before) {
  inset: 0;
}
.path {
  flex: 1;
}
.err {
  padding: 4px 8px;
}
.list-wrap {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
}
.list {
  flex: 1;
  min-width: 0;
  overflow: auto;
  font-size: 15px;
  color: var(--el-text-color-regular);
  border-bottom: 1px solid var(--el-border-color-lighter);
}
.list:focus { outline: none; }
/* 列宽与表格对齐；窄了左右滚动（表头在同一个滚动区里，跟着一起动） */
.file-grid {
  display: grid;
  grid-template-columns: 34px minmax(180px, 1fr) 114px 148px 256px;
  min-width: 732px;
  align-items: center;
}
.directory-picker .file-grid { grid-template-columns: minmax(180px, 1fr) 148px 256px; min-width: 584px; }
.file-grid > span { min-width: 0; padding: 0 10px; }
.file-grid > .file-check { padding: 0 0 0 10px; display: flex; align-items: center; }
.file-check .el-checkbox { height: auto; }
.file-grid > .file-size { text-align: right; }
.sort-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 4px;
  margin: -2px -4px;
  border: 0;
  border-radius: 4px;
  background: none;
  color: inherit;
  font: inherit;
  cursor: pointer;
}
.sort-btn.right { justify-content: flex-end; }
.sort-btn:hover, .sort-btn.active { color: var(--el-text-color-primary); }
.sort-btn:hover { background: var(--el-fill-color-light); }
.sort-arrow { font-size: 12px; color: var(--el-color-primary); }
.file-head {
  position: sticky;
  top: 0;
  z-index: 3;
  height: 38px;
  box-sizing: border-box;
  border-bottom: 1px solid var(--el-border-color-lighter);
  background: var(--el-bg-color);
  color: var(--el-text-color-secondary);
  font-size: 13px;
  font-weight: 500;
}
.file-body { position: relative; }
/* 固定单行高度 ROW_HEIGHT=42，内容保持单行省略 */
.file-row {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  box-sizing: border-box;
  overflow: hidden;
  border-bottom: 1px solid var(--el-border-color-lighter);
  user-select: none;
  -webkit-user-select: none;
  font-size: 14px;
  line-height: 22px;
}
.file-row:hover { background: var(--el-fill-color-light); }
.file-row.file-selected { background: var(--el-color-primary-light-9); }
.directory-picker .file-row.file-focused { background: var(--el-color-primary-light-9); }
.list:focus .file-row.file-focused { outline: 1px solid var(--el-color-primary-light-5); outline-offset: -1px; }
.file-empty { padding: 40px 0; text-align: center; color: var(--el-text-color-secondary); font-size: 14px; }
.name {
  display: flex;
  align-items: center;
  gap: 6px;
  color: var(--el-text-color-primary);
}
.name > .el-icon { flex-shrink: 0; }
.name-text { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.link-target {
  flex: 0 1 auto;
  min-width: 0;
  max-width: 45%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.broken-tag {
  flex-shrink: 0;
  padding: 0 5px;
  border-radius: 3px;
  font-size: 11px;
  line-height: 18px;
  background: var(--el-color-danger-light-9);
  color: var(--el-color-danger);
}
.name.broken-link .name-text { color: var(--el-color-danger); }
.mtime-cell { font-size: 13px; font-variant-numeric: tabular-nums; white-space: nowrap; color: var(--el-text-color-secondary); }
.deleting { flex-shrink: 0; margin-left: 2px; font-size: 12px; color: var(--el-color-danger); }
.file-row.is-deleting { opacity: .55; cursor: default; }
.permission-summary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  max-width: 100%;
  border-radius: 4px;
  cursor: help;
  white-space: nowrap;
  overflow: hidden;
  font-size: 12px;
}
.permission-summary:focus-visible { outline-offset: 1px; }
.perm-octal {
  flex-shrink: 0;
  padding: 0 5px;
  border-radius: 4px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-primary);
  font-size: 12px;
  line-height: 20px;
}
.perm-compact {
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--el-text-color-secondary);
}
.perm-special-badge {
  flex-shrink: 0;
  padding: 0 4px;
  border-radius: 3px;
  background: var(--el-color-warning-light-9);
  color: var(--el-color-warning);
  font-size: 11px;
  line-height: 18px;
}
.perm-owner {
  flex-shrink: 0;
  max-width: 96px;
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--el-text-color-regular);
  font-size: 12px;
}
.name.dir {
  color: var(--el-color-primary);
  cursor: pointer;
}
.link {
  color: var(--el-text-color-secondary);
}
.xfer {
  border-top: 1px solid var(--el-border-color-lighter);
  padding-top: 4px;
}
.xfer-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
}
.xfer-what {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 14px;
}
.small {
  font-size: 13px;
}
.tip {
  padding-top: 2px;
}
.drop {
  position: absolute;
  inset: 0;
  z-index: 10;
  display: flex;
  align-items: center;
  justify-content: center;
  background: color-mix(in srgb, var(--el-color-primary) 15%, transparent);
  border: 2px dashed var(--el-color-primary);
  color: var(--el-color-primary);
  font-size: 15px;
  pointer-events: none;
}
.remote-search-box {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 8px 10px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  background: var(--el-fill-color-extra-light);
}
.remote-search-bar {
  display: flex;
  align-items: center;
  gap: 8px;
}
.remote-search-bar .el-input {
  flex: 1;
  min-width: 140px;
}
.remote-search-res {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.remote-search-meta {
  display: flex;
  gap: 8px;
}
.remote-search-empty {
  padding: 6px 2px;
}
.remote-search-list {
  list-style: none;
  margin: 0;
  padding: 0;
  max-height: 180px;
  overflow-y: auto;
  border-top: 1px solid var(--el-border-color-lighter);
}
.remote-search-list li {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 6px;
  font-size: 12.5px;
  cursor: pointer;
  border-radius: 4px;
}
.remote-search-list li:hover {
  background: var(--el-fill-color-light);
}
.rs-path {
  color: var(--el-color-primary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 55%;
}
.rs-line {
  color: var(--el-color-warning);
  flex-shrink: 0;
}
.rs-preview {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
</style>

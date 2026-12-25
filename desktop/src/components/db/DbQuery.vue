<script setup lang="ts">
// 查询窗口：上面写 SQL，下面看结果。Ctrl+Enter 执行光标所在的一条（或选中的），F9 执行全部。
// 同一个窗口里的语句用同一条连接（USE、SET、BEGIN … COMMIT 都有效）。
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ElMessage, ElTabPane, ElTabs } from 'element-plus'
import 'element-plus/es/components/tabs/style/css'
import 'element-plus/es/components/tab-pane/style/css'
import { CaretRight, VideoPlay, CircleClose, Clock, Download, Delete, DocumentChecked, DataAnalysis, Refresh } from '@element-plus/icons-vue'
import DbGrid from './DbGrid.vue'
import { createSqlEditor, type SqlEditor } from '../../editor/sqlEditor'
import {
  dbCall, dbRun, confirmSql, sqlCheck, closeDbSession, dbCapabilities, defaultSchemaOf, QueryBatchError, exportLabels,
  type DbConn, type DbResult, type DbDatabase, type DbTable, type DbTableInfo, type DbExplainResult,
} from '../../db'
import { startTask } from '../../state'
import { pickSaveFile, reveal } from '../../platform'
import { clearQueryHistory, queryHistory, recordQuery, setDrafts, setHistoryPolicy, sweepQueryHistory, type Hist, type HistoryPolicy } from '../../dbQueryHistory'

const props = defineProps<{ conn: DbConn; db: string; sql: string; sid: string; /** 保存过的查询的名称 */ saved?: string; dirty?: boolean }>()
const emit = defineEmits<{ 'update:sql': [sql: string]; 'update:db': [db: string]; drafts: []; importSql: []; /** 保存（Ctrl+S）：as 为 true 是「另存为」 */ save: [as: boolean] }>()

function onKey(e: KeyboardEvent) {
  if ((e.ctrlKey || e.metaKey) && (e.key === 's' || e.key === 'S')) {
    e.preventDefault()
    emit('save', e.shiftKey)
  }
}

const host = ref<HTMLDivElement>()
let editor: SqlEditor | null = null
const dbName = ref(props.db)
const limitedSQL = computed(() => dbCapabilities[props.conn.kind].limitedDesktop)
const isRemoteSQLite = computed(() => props.conn.kind === 'sqlite' && !!props.conn.via)
const resultDb = ref(props.db)
const databases = ref<DbDatabase[]>([])
const running = ref(false)
const explaining = ref(false)
const refreshingSnap = ref(false)
const busy = computed(() => running.value || explaining.value || refreshingSnap.value)
const continueOnError = ref(false)
let requestSeq = 0
const results = shallowRef<DbResult[]>([])
const explainResult = shallowRef<DbExplainResult | null>(null)
const showExplainRaw = ref(false)
const active = ref('0')
const error = ref('')
const totalMs = ref(0)
let cancel: (() => void) | null = null
const split = ref(Number(localStorage.getItem('ferry.db.split')) || 45)

const isDark = () => document.documentElement.classList.contains('dark')
let observer: MutationObserver | null = null

const history = computed(() => queryHistory(props.conn.id))
function toggleDrafts(enabled: boolean) {
  setDrafts(history.value, enabled)
  emit('drafts')
}

// 表与列名补全缓存：先立即喂表名，随后在后台按小批次拉取前 30 张表的列名更新 CodeMirror SQL 补全
const columnCache = new Map<string, string[]>()
let completionSeq = 0

async function loadCompletion() {
  const seq = ++completionSeq
  const db = dbName.value
  if (!db && props.conn.kind === 'mysql') return editor?.setSchema(undefined)
  try {
    const r = await dbCall<{ tables: DbTable[] }>(props.conn, 'tables', db)
    if (seq !== completionSeq) return
    const ns: Record<string, string[]> = {}
    const targets: DbTable[] = []
    for (const t of r.tables) {
      const ck = `${props.conn.id}\0${db}\0${t.schema ?? ''}\0${t.name}`
      const cols = columnCache.get(ck) ?? []
      ns[t.name] = cols
      if (t.schema && t.schema !== defaultSchemaOf(props.conn)) ns[`${t.schema}.${t.name}`] = cols
      if (!columnCache.has(ck) && targets.length < 30) targets.push(t)
    }
    editor?.setSchema({ ...ns })
    // 后台并发拉取列名（每批 4 张表，避免突发占满连接池）
    for (let i = 0; i < targets.length; i += 4) {
      if (seq !== completionSeq) return
      const chunk = targets.slice(i, i + 4)
      await Promise.all(chunk.map(async (t) => {
        try {
          const ti = await dbCall<DbTableInfo>(props.conn, 'table', db, { schema: t.schema, table: t.name })
          const cols = (ti.columns ?? []).map((c) => c.name)
          const ck = `${props.conn.id}\0${db}\0${t.schema ?? ''}\0${t.name}`
          columnCache.set(ck, cols)
          ns[t.name] = cols
          if (t.schema && t.schema !== defaultSchemaOf(props.conn)) ns[`${t.schema}.${t.name}`] = cols
        } catch {
          // 单张表无权限或已删除时跳过
        }
      }))
      if (seq === completionSeq) editor?.setSchema({ ...ns })
    }
  } catch { /* 补全不是必须的 */ }
}

async function loadDatabases() {
  const conn = props.conn
  try {
    const r = await dbCall<{ databases: DbDatabase[] }>(conn, 'databases', undefined)
    if (conn === props.conn) databases.value = r.databases
  } catch { /* 选择框里先只有当前库 */ }
}

function invalidate() {
  requestSeq++
  cancel?.()
  cancel = null
  running.value = explaining.value = refreshingSnap.value = false
}

watch(() => props.db, db => { dbName.value = db }, { flush: 'sync' })
watch([dbName, () => props.conn, () => props.conn.id, () => props.sid, () => history.value.generation],
  ([db, conn], [prevDb, prevConn, prevId, prevSid]) => {
    invalidate()
    results.value = []
    error.value = ''
    explainResult.value = null
    continueOnError.value = false
    completionSeq++
    columnCache.clear()
    if (db !== prevDb && db !== props.db) emit('update:db', db)
    if (conn !== prevConn || db !== prevDb || props.sid !== prevSid || conn.id !== prevId) {
      closeDbSession(prevId, prevSid)
      if (conn !== prevConn) {
        databases.value = []
        void loadDatabases()
      }
      void loadCompletion()
    }
  }, { flush: 'sync' })

async function run(text: string) {
  const sql = text.trim()
  if (!sql || busy.value) return
  running.value = true
  error.value = ''
  const seq = ++requestSeq
  const conn = { ...props.conn, via: props.conn.via && { ...props.conn.via } }
  const db = dbName.value
  const session = props.sid
  const cont = !conn.readOnly && continueOnError.value
  const hist = history.value
  const revision = hist.revision
  const preflight = new AbortController()
  cancel = () => preflight.abort()
  try {
    if (!conn.readOnly) {
      const { dangers, count } = await sqlCheck(conn, { sql })
      if (seq !== requestSeq) return
      if (dangers.length || (cont && count > 1)) {
        const target = db || conn.database || (conn.kind === 'sqlite' ? 'main' : '未选库，使用连接默认库')
        const ok = await confirmSql(conn, `确认执行 · ${target}`, [sql], {
          signal: preflight.signal,
          note: cont && count > 1
            ? '已选择遇错继续。即使中途失败，后续语句仍会执行，部分改动可能生效。'
            : '遇错停止后续语句。已执行的改动不会自动撤销。',
        })
        if (!ok || seq !== requestSeq) return
      }
    }
    const started = Date.now()
    const r = dbRun<{ results: DbResult[] }>(conn, 'query', db, {
      sql, session, max: 1000, stop: !conn.readOnly && !cont, continueOnError: cont,
    })
    cancel = r.cancel
    const out = await r.done.catch((e) => {
      if (e instanceof QueryBatchError) return { results: e.results }
      throw e
    })
    if (seq !== requestSeq) return
    results.value = out.results
    explainResult.value = null
    resultDb.value = db
    totalMs.value = Date.now() - started
    const firstRows = out.results.findIndex(x => x.columns?.length)
    active.value = batchFailed.value || hasTransaction.value || firstRows < 0 ? 'msg' : String(firstRows)
    recordQuery(hist, revision, { sql, db, at: Date.now(), ok: !batchFailed.value, ms: totalMs.value })
    if (out.results.some(x => x.state === 'success' && /^\s*(CREATE|DROP|ALTER|RENAME)\b/i.test(x.sql))) {
      columnCache.clear()
      void loadCompletion()
    }
  } catch (e) {
    if (seq !== requestSeq) return
    error.value = (e as Error).message
    results.value = []
  } finally {
    if (seq === requestSeq) {
      running.value = false
      cancel = null
    }
  }
}

async function runExplain() {
  if (!editor || busy.value) return
  const sql = (editor.selection() || editor.current()).trim()
  if (!sql) {
    ElMessage.warning('请先输入或选中要分析的 SELECT 语句')
    return
  }
  const seq = ++requestSeq
  explaining.value = true
  error.value = ''
  try {
    const r = dbRun<DbExplainResult>(props.conn, 'explain', dbName.value, { sql })
    cancel = r.cancel
    const result = await r.done
    if (seq !== requestSeq) return
    explainResult.value = result
    showExplainRaw.value = false
    active.value = 'explain'
  } catch (e) {
    if (seq === requestSeq) error.value = (e as Error).message
  } finally {
    if (seq === requestSeq) {
      explaining.value = false
      cancel = null
    }
  }
}

async function refreshRemoteSnapshot() {
  if (!isRemoteSQLite.value || busy.value) return
  const seq = ++requestSeq
  refreshingSnap.value = true
  try {
    await dbCall(props.conn, 'sqlite-refresh', 'main')
    if (seq !== requestSeq) return
    columnCache.clear()
    ElMessage.success('已从服务器拉取最新 SQLite 快照')
    void loadCompletion()
  } catch (e) {
    if (seq === requestSeq) ElMessage.error((e as Error).message)
  } finally {
    if (seq === requestSeq) refreshingSnap.value = false
  }
}

function runCurrent() {
  if (!editor) return
  void run(editor.selection() || editor.current())
}
function runAll() {
  if (!editor) return
  void run(editor.selection() || editor.view.state.doc.toString())
}
function stop() {
  invalidate()
  error.value = '已请求停止。已提交到数据库的改动可能生效，请核实后再执行。'
}

function useHistory(h: Hist) {
  if (busy.value) return
  editor?.setDoc(h.sql)
  if (h.db !== dbName.value) dbName.value = h.db
  editor?.focus()
}

const rowResults = computed(() => results.value.map((r, i) => ({ r, i })).filter(x => x.r.columns?.length && !x.r.error && x.r.state !== 'skipped'))
const batchFailed = computed(() => results.value.some(r => r.error || r.state === 'failed' || r.state === 'skipped'))
const hasTransaction = computed(() => results.value.some(r => r.transaction))
const txText = { pending: '事务未结束，请在当前窗口提交或回滚', committed: '已提交', rolled_back: '已回滚', unknown: '事务结果需核实' }
const summary = computed(() => {
  const failed = results.value.filter(r => r.error || r.state === 'failed').length
  const skipped = results.value.filter(r => r.state === 'skipped').length
  return `成功 ${results.value.length - failed - skipped}，失败 ${failed}，跳过 ${skipped}`
})
function canExport(r: DbResult) {
  return r.canExport && !busy.value && !batchFailed.value && !hasTransaction.value
}
const hasAnyOutput = computed(() => results.value.length > 0 || !!explainResult.value)

async function exportResult(r: DbResult, kind: 'csv' | 'csv-null' | 'sql') {
  if (!canExport(r)) return
  const format = kind === 'sql' ? 'sql' : 'csv'
  const seq = requestSeq
  const { id, name } = props.conn
  const db = resultDb.value
  const out = await pickSaveFile('导出查询结果', `查询结果.${format}`, format === 'csv' ? 'CSV 表格' : 'SQL 文件', [format])
  if (!out || seq !== requestSeq || !canExport(r)) return
  const payload: Record<string, unknown> = { sql: r.sql, session: props.sid, format, nullMarker: kind === 'csv-null', out, table: '导出' }
  if (r.sessionRev) payload.sessionRev = r.sessionRev
  startTask(`导出 ${name} 的查询结果`, ['db', 'export', id, db], (t) => {
    if (t.status === 'ok') {
      ElMessage.success({ message: `已导出到 ${out}`, duration: 4000 })
      void reveal(out)
    }
  }, { FERRY_DB_REQ: JSON.stringify(payload) })
}

let stopSplitDrag: (() => void) | undefined
function startSplit(e: PointerEvent) {
  if (e.button !== 0) return
  e.preventDefault()
  stopSplitDrag?.()
  const el = e.currentTarget as HTMLElement | null
  const box = el?.parentElement
  if (!box) return
  const pointerId = e.pointerId
  try { el?.setPointerCapture?.(pointerId) } catch { /* ignore */ }
  const rect = box.getBoundingClientRect()
  const move = (ev: PointerEvent) => {
    if (ev.pointerId !== pointerId) return
    if ((ev.buttons & 1) === 0) { up(); return }
    split.value = Math.min(85, Math.max(15, ((ev.clientY - rect.top) / Math.max(1, rect.height)) * 100))
  }
  const up = () => {
    stopSplitDrag = undefined
    try { if (el?.hasPointerCapture?.(pointerId)) el.releasePointerCapture(pointerId) } catch { /* ignore */ }
    if (typeof window !== 'undefined') {
      window.removeEventListener('pointermove', move)
      window.removeEventListener('pointerup', up)
      window.removeEventListener('pointercancel', up)
      window.removeEventListener('blur', up)
    }
    try { localStorage.setItem('ferry.db.split', String(Math.round(split.value))) } catch { /* ignore */ }
  }
  stopSplitDrag = up
  window.addEventListener('pointermove', move)
  window.addEventListener('pointerup', up)
  window.addEventListener('pointercancel', up)
  window.addEventListener('blur', up)
}

function resultLabel(r: DbResult, i: number) {
  return `结果 ${i + 1}` + (r.more ? '（前 1000 行）' : `（${r.rows?.length ?? 0} 行）`)
}
function shortSql(s: string) {
  const one = s.replace(/\s+/g, ' ').trim()
  return one.length > 120 ? one.slice(0, 120) + '…' : one
}
function timeText(at: number) {
  const d = new Date(at)
  return `${d.getMonth() + 1}-${d.getDate()} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

onMounted(() => {
  editor = createSqlEditor({
    parent: host.value!,
    doc: props.sql,
    kind: props.conn.kind === 'redis' || props.conn.kind === 'mongodb' ? 'mysql' : props.conn.kind,
    dark: isDark(),
    onChange: (t) => emit('update:sql', t),
    onRun: (t) => void run(t),
  })
  observer = new MutationObserver(() => editor?.setDark(isDark()))
  observer.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
  void loadDatabases()
  void loadCompletion()
  editor.focus()
})
onBeforeUnmount(() => {
  stopSplitDrag?.()
  completionSeq++
  observer?.disconnect()
  editor?.view.destroy()
  invalidate()
  closeDbSession(props.conn.id, props.sid)
})

defineExpose({
  focus: () => editor?.focus(),
  insert: (s: string) => { if (editor) { const v = editor.view; v.dispatch(v.state.replaceSelection(s)); v.focus() } },
  hasChanges: () => !!props.dirty,
})
</script>

<template>
  <div class="q" @keydown.capture="onKey">
    <div class="bar">
      <el-select v-if="conn.kind !== 'sqlite'" v-model="dbName" :disabled="busy" size="small" filterable class="dbsel" :placeholder="conn.kind === 'mysql' ? '选库' : '库'">
        <el-option v-if="dbName && !databases.some((d) => d.name === dbName)" :value="dbName" :label="dbName" />
        <el-option v-for="d in databases" :key="d.name" :value="d.name" :label="d.name" />
      </el-select>
      <el-button size="small" type="primary" :icon="CaretRight" :loading="running" :disabled="busy" @click="runCurrent">执行当前句</el-button>
      <el-button size="small" :icon="VideoPlay" :disabled="busy" @click="runAll">全部执行</el-button>
      <el-checkbox v-if="!conn.readOnly" v-model="continueOnError" size="small" :disabled="busy" title="默认遇错停止。继续执行可能使部分改动生效。">遇错继续</el-checkbox>
      <el-button size="small" :icon="DataAnalysis" :loading="explaining" :disabled="busy" title="只读分析当前 SELECT 语句的执行计划与索引命中" @click="runExplain">执行计划</el-button>
      <el-button v-if="running || explaining" size="small" type="danger" :icon="CircleClose" @click="stop">停止</el-button>
      <el-button v-if="isRemoteSQLite" size="small" :icon="Refresh" :loading="refreshingSnap" :disabled="busy" @click="refreshRemoteSnapshot">刷新远端快照</el-button>
      <span class="keys">Ctrl+Enter 执行光标所在语句（或选区），F9 执行全部</span>
      <span class="grow" />
      <el-tag v-if="isRemoteSQLite" size="small" type="warning">远端只读快照</el-tag>
      <el-tag v-else-if="conn.readOnly" size="small" type="info">只读</el-tag>
      <el-dropdown v-if="saved" split-button size="small" trigger="click" @click="emit('save', false)" @command="emit('save', true)">
        <el-icon class="save-ic"><DocumentChecked /></el-icon>保存{{ dirty ? '' : '（没改）' }}
        <template #dropdown>
          <el-dropdown-menu><el-dropdown-item command="as">另存为…</el-dropdown-item></el-dropdown-menu>
        </template>
      </el-dropdown>
      <el-tooltip v-else :show-after="HOVER_DELAY" content="存到这台电脑上，左边库下面的「查询」里能找到（Ctrl+S）" placement="bottom">
        <el-button size="small" :icon="DocumentChecked" @click="emit('save', false)">保存</el-button>
      </el-tooltip>
      <el-popover role="dialog" placement="bottom-end" :width="560" trigger="click" @show="sweepQueryHistory">
        <template #reference>
          <el-button size="small" :icon="Clock" :title="history.drafts ? '本机保留未关闭的查询标签' : '退出后不保留标签草稿，需要保留请手动保存或在历史中开启标签恢复'">历史</el-button>
        </template>
        <div class="hist">
          <div class="hist-head">
            <span>{{ conn.name }} · 最多 200 条</span>
            <el-select size="small" style="width: 140px" aria-label="查询历史保留期限" :model-value="history.policy" @change="(p: HistoryPolicy) => setHistoryPolicy(history, p)">
              <el-option value="off" label="不记录" />
              <el-option value="session" label="仅本次会话" />
              <el-option v-for="days in [1, 7, 30]" :key="days" :value="String(days)" :label="`本机保留 ${days} 天`" />
            </el-select>
            <el-button link size="small" :icon="Delete" :disabled="!history.entries.length" @click="clearQueryHistory(history)">清空历史</el-button>
          </div>
          <div class="meta">按天保留会将历史中的 SQL 原文明文保存到本机。清空历史不影响标签、手动保存的查询和审计。</div>
          <el-checkbox size="small" :model-value="history.drafts" @change="(v: unknown) => toggleDrafts(!!v)">在本机恢复未关闭的标签（含 SQL 明文，关闭此项即删除本机草稿）</el-checkbox>
          <div v-if="history.storageError" class="m-err">本机存储异常，无法确认历史或草稿已保存或清除。</div>
          <el-empty v-if="!history.entries.length" :description="history.policy === 'off' ? '此连接不记录执行历史' : '暂无执行历史'" :image-size="50" />
          <ul v-else>
            <li v-for="h in history.entries" :key="h.at" @click="useHistory(h)">
              <code :class="{ bad: !h.ok }">{{ shortSql(h.sql) }}</code>
              <span class="meta">{{ timeText(h.at) }} · {{ h.db || '（没选库）' }} · {{ h.ms }} 毫秒</span>
            </li>
          </ul>
        </div>
      </el-popover>
    </div>
    <div class="body">
      <div class="editor" :style="{ height: split + '%' }"><div ref="host" class="cm" /></div>
      <div class="splitter" @pointerdown="startSplit" />
      <div class="results">
        <el-alert v-if="error" type="error" :closable="false" :title="error" class="err">
          <el-button v-if="!conn.readOnly && error.includes('请求超过 32 MiB')" size="small" @click="emit('importSql')">执行 SQL 文件…</el-button>
        </el-alert>
        <div v-else-if="!hasAnyOutput" class="hint">
          <span v-if="running || explaining">{{ running ? '正在执行…' : '正在分析执行计划…' }}</span>
          <span v-else>执行结果显示在这里{{ history.drafts ? '' : '。退出后不保留草稿，按 Ctrl+S 保存查询。' }}</span>
        </div>
        <el-tabs v-else v-model="active" type="card" class="rtabs">
          <el-tab-pane v-for="x in rowResults" :key="x.i" :name="String(x.i)" :label="resultLabel(x.r, x.i)">
            <div class="rpane">
              <div class="rbar">
                <code class="rsql" :title="x.r.sql">{{ shortSql(x.r.sql) }}</code>
                <span class="meta">{{ x.r.ms }} 毫秒</span>
                <el-dropdown v-if="canExport(x.r)" trigger="click" @command="(f: 'csv' | 'csv-null' | 'sql') => exportResult(x.r, f)">
                  <el-button link size="small" :icon="Download">导出全部</el-button>
                  <template #dropdown>
                    <el-dropdown-menu>
                      <el-dropdown-item command="csv">导出为 CSV（重新执行，不限行数）</el-dropdown-item>
                      <el-dropdown-item command="csv-null">{{ exportLabels['csv-null'] }}（重新执行，不限行数）</el-dropdown-item>
                      <el-dropdown-item v-if="!limitedSQL" command="sql">导出为 SQL（INSERT 语句）</el-dropdown-item>
                    </el-dropdown-menu>
                  </template>
                </el-dropdown>
                <span v-else-if="!busy" class="meta">此批次不支持重新执行导出</span>
              </div>
              <div class="rgrid"><DbGrid :columns="x.r.columns ?? []" :rows="x.r.rows ?? []" /></div>
            </div>
          </el-tab-pane>
          <el-tab-pane v-if="explainResult" name="explain" :label="`执行计划（${explainResult.ms} 毫秒）`">
            <div class="explain-pane">
              <div class="rbar">
                <code class="rsql" :title="explainResult.sql">{{ shortSql(explainResult.sql) }}</code>
                <el-tag v-if="explainResult.warnings?.length" size="small" type="warning">{{ explainResult.warnings.length }} 项性能提醒</el-tag>
                <el-tag v-else size="small" type="success">未发现全表扫描</el-tag>
                <el-button v-if="explainResult.raw || explainResult.rows?.length" link size="small" @click="showExplainRaw = !showExplainRaw">
                  {{ showExplainRaw ? '结构化视图' : '原始输出' }}
                </el-button>
              </div>
              <el-alert
                v-if="explainResult.warnings?.length"
                type="warning"
                :closable="false"
                show-icon
                :title="explainResult.warnings.join('；')"
                class="explain-warn"
              />
              <div v-if="showExplainRaw" class="explain-raw">
                <pre v-if="explainResult.raw" class="mono">{{ explainResult.raw }}</pre>
                <DbGrid v-else :columns="explainResult.columns ?? []" :rows="explainResult.rows ?? []" />
              </div>
              <el-table v-else :data="explainResult.steps" size="small" border height="100%" class="explain-table">
                <el-table-column prop="id" label="#" width="52" />
                <el-table-column prop="node" label="节点 / 阶段" min-width="180">
                  <template #default="{ row }"><span class="mono">{{ row.node }}</span></template>
                </el-table-column>
                <el-table-column prop="relation" label="表" min-width="120" />
                <el-table-column prop="access" label="访问方式" width="120">
                  <template #default="{ row }">
                    <el-tag v-if="row.access" size="small" :type="row.warning ? 'danger' : 'info'">{{ row.access }}</el-tag>
                  </template>
                </el-table-column>
                <el-table-column prop="index" label="命中索引" min-width="140">
                  <template #default="{ row }"><span class="mono">{{ row.index || '—' }}</span></template>
                </el-table-column>
                <el-table-column prop="rows" label="估算行数" width="96">
                  <template #default="{ row }">{{ row.rows !== undefined ? row.rows.toLocaleString() : '—' }}</template>
                </el-table-column>
                <el-table-column prop="cost" label="成本" width="84" />
                <el-table-column prop="detail" label="条件 / 详情" min-width="220" show-overflow-tooltip />
                <el-table-column prop="warning" label="提醒" min-width="180">
                  <template #default="{ row }">
                    <span v-if="row.warning" class="warn-text">{{ row.warning }}</span>
                  </template>
                </el-table-column>
              </el-table>
            </div>
          </el-tab-pane>
          <el-tab-pane v-if="results.length" name="msg" :label="`消息（${results.length} 条，${totalMs} 毫秒）`">
            <div class="msgs">
              <div :class="batchFailed ? 'm-err' : 'meta'">{{ resultDb }} · {{ summary }}{{ batchFailed && !conn.readOnly ? '。已执行的改动可能生效，请核实后再重试。' : '' }}</div>
              <div v-for="(r, i) in results" :key="i" class="msg">
                <code>#{{ i + 1 }} {{ shortSql(r.sql) }}</code>
                <div v-if="r.state === 'skipped'" class="meta">已跳过，未执行</div>
                <div v-else-if="r.error" class="m-err">出错{{ r.code ? `（${r.code}）` : '' }}：{{ r.error }}</div>
                <div v-else :class="r.transaction && r.transaction !== 'committed' ? 'meta' : 'm-ok'">
                  <template v-if="r.columns?.length">返回 {{ r.rows?.length ?? 0 }} 行{{ r.more ? '（只显示前 1000 行）' : '' }}</template>
                  <template v-else>成功{{ r.affected !== undefined ? `，影响 ${r.affected} 行` : '' }}{{ r.lastId ? `，新行的自增 ID 是 ${r.lastId}` : '' }}</template>
                  · {{ r.ms }} 毫秒
                </div>
                <div v-if="r.transaction" class="meta">{{ txText[r.transaction] }}</div>
              </div>
            </div>
          </el-tab-pane>
        </el-tabs>
      </div>
    </div>
  </div>
</template>

<style scoped>
.q {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  border-bottom: 1px solid var(--el-border-color-lighter);
}
.bar :deep(.el-button + .el-button) {
  margin-left: 0;
}
.dbsel {
  width: 180px;
}
.save-ic {
  margin-right: 4px;
  vertical-align: -2px;
}
.keys {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.grow {
  flex: 1;
}
.body {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.editor {
  min-height: 60px;
  overflow: hidden;
}
.cm {
  height: 100%;
}
.splitter {
  height: 5px;
  cursor: row-resize;
  background: var(--el-border-color-lighter);
  flex-shrink: 0;
}
.splitter:hover {
  background: var(--el-color-primary-light-5);
}
.results {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.hint {
  padding: 30px;
  text-align: center;
  color: var(--el-text-color-secondary);
}
.err {
  margin: 10px;
  width: auto;
  white-space: pre-wrap;
}
.rtabs {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.rtabs :deep(.el-tabs__header) {
  margin: 0;
}
.rtabs :deep(.el-tabs__content) {
  flex: 1;
  min-height: 0;
}
.rtabs :deep(.el-tab-pane) {
  height: 100%;
}
.rpane, .explain-pane {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.rbar {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 4px 10px;
  font-size: 12px;
}
.rsql {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-secondary);
}
.meta {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  flex-shrink: 0;
}
.rgrid {
  flex: 1;
  min-height: 0;
}
.explain-warn {
  margin: 0 10px 6px;
  width: auto;
}
.explain-table {
  flex: 1;
  min-height: 0;
}
.explain-raw {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 8px 12px;
}
.explain-raw pre {
  margin: 0;
  font-size: 12px;
  line-height: 1.55;
  white-space: pre-wrap;
}
.warn-text {
  color: var(--el-color-warning);
  font-size: 12px;
}
.msgs {
  height: 100%;
  overflow: auto;
  padding: 8px 12px;
}
.msg {
  padding: 6px 0;
  border-bottom: 1px dashed var(--el-border-color-lighter);
  font-size: 12.5px;
}
.msg code {
  color: var(--el-text-color-regular);
}
.m-err {
  color: var(--el-color-danger);
  white-space: pre-wrap;
  margin-top: 2px;
}
.m-ok {
  color: var(--el-color-success);
  margin-top: 2px;
}
.hist-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  font-size: 12px;
  color: var(--el-text-color-secondary);
  margin-bottom: 4px;
}
.hist ul {
  list-style: none;
  margin: 0;
  padding: 0;
  max-height: 360px;
  overflow: auto;
}
.hist li {
  padding: 6px 4px;
  cursor: pointer;
  border-radius: 4px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.hist li:hover {
  background: var(--el-fill-color-light);
}
.hist code {
  font-size: 12px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.hist code.bad {
  color: var(--el-color-danger);
}
</style>

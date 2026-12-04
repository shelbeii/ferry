<script setup lang="ts">
// 查询窗口：上面写 SQL，下面看结果。Ctrl+Enter 执行光标所在的一条（或选中的），F9 执行全部。
// 同一个窗口里的语句用同一条连接（USE、SET、BEGIN … COMMIT 都有效）。
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { CaretRight, VideoPlay, CircleClose, Clock, Download, Delete, DocumentChecked, DataAnalysis, Refresh } from '@element-plus/icons-vue'
import DbGrid from './DbGrid.vue'
import { createSqlEditor, type SqlEditor } from '../../editor/sqlEditor'
import {
  dbCall, dbRun, confirmSql, sqlDangers, closeDbSession, dbCapabilities,
  type DbConn, type DbResult, type DbDatabase, type DbTable, type DbTableInfo, type DbExplainResult,
} from '../../db'
import { startTask } from '../../state'
import { pickSaveFile, reveal } from '../../platform'

const props = defineProps<{ conn: DbConn; db: string; sql: string; sid: string; /** 保存过的查询的名称 */ saved?: string; dirty?: boolean }>()
const emit = defineEmits<{ 'update:sql': [sql: string]; 'update:db': [db: string]; /** 保存（Ctrl+S）：as 为 true 是「另存为」 */ save: [as: boolean] }>()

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

interface Hist { sql: string; db: string; at: number; ok: boolean; ms: number }
const histKey = computed(() => `ferry.db.history.${props.conn.id}`)
const history = ref<Hist[]>([])
function loadHistory() {
  try { history.value = JSON.parse(localStorage.getItem(histKey.value) || '[]') } catch { history.value = [] }
}
function pushHistory(h: Hist) {
  const list = [h, ...history.value.filter((x) => x.sql !== h.sql)].slice(0, 200)
  history.value = list
  try { localStorage.setItem(histKey.value, JSON.stringify(list)) } catch { /* 存不下就算了 */ }
}
function clearHistory() {
  history.value = []
  localStorage.removeItem(histKey.value)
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
      if (t.schema && t.schema !== 'public') ns[`${t.schema}.${t.name}`] = cols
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
          if (t.schema && t.schema !== 'public') ns[`${t.schema}.${t.name}`] = cols
        } catch {
          // 单张表无权限或已删除时跳过
        }
      }))
      if (seq === completionSeq) editor?.setSchema({ ...ns })
    }
  } catch { /* 补全不是必须的 */ }
}

async function loadDatabases() {
  try {
    databases.value = (await dbCall<{ databases: DbDatabase[] }>(props.conn, 'databases', undefined)).databases
  } catch { /* 选择框里先只有当前库 */ }
}

watch(dbName, (v) => {
  emit('update:db', v)
  closeDbSession(props.conn.id, props.sid)
  void loadCompletion()
})

async function run(text: string) {
  const sql = text.trim()
  if (!sql || running.value || explaining.value) return
  if (!props.conn.readOnly) {
    let dangers: string[]
    try {
      dangers = await sqlDangers(props.conn, { sql })
    } catch (e) {
      error.value = (e as Error).message
      return
    }
    if (dangers.length && !(await confirmSql(props.conn, '确认执行', [sql], { note: '查询窗口里的语句直接执行，没有撤销。' }))) return
  }
  running.value = true
  error.value = ''
  const started = Date.now()
  const db = dbName.value
  const r = dbRun<{ results: DbResult[] }>(props.conn, 'query', db, { sql, session: props.sid, max: 1000 })
  cancel = r.cancel
  try {
    const out = await r.done
    results.value = out.results
    resultDb.value = db
    totalMs.value = Date.now() - started
    const firstRows = out.results.findIndex((x) => x.columns?.length)
    const firstErr = out.results.findIndex((x) => x.error)
    active.value = firstErr >= 0 ? 'msg' : firstRows >= 0 ? String(firstRows) : 'msg'
    pushHistory({ sql, db, at: Date.now(), ok: firstErr < 0, ms: totalMs.value })
    // 改了结构：清空对应缓存并刷新补全
    if (out.results.some((x) => /^\s*(CREATE|DROP|ALTER|RENAME)\b/i.test(x.sql))) {
      columnCache.clear()
      void loadCompletion()
    }
  } catch (e) {
    error.value = (e as Error).message
    results.value = []
  } finally {
    running.value = false
    cancel = null
  }
}

async function runExplain() {
  if (!editor || running.value || explaining.value) return
  const sql = (editor.selection() || editor.current()).trim()
  if (!sql) {
    ElMessage.warning('请先输入或选中要分析的 SELECT 语句')
    return
  }
  explaining.value = true
  error.value = ''
  const db = dbName.value
  const r = dbRun<DbExplainResult>(props.conn, 'explain', db, { sql })
  cancel = r.cancel
  try {
    explainResult.value = await r.done
    showExplainRaw.value = false
    active.value = 'explain'
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    explaining.value = false
    cancel = null
  }
}

async function refreshRemoteSnapshot() {
  if (!isRemoteSQLite.value || refreshingSnap.value) return
  refreshingSnap.value = true
  try {
    await dbCall(props.conn, 'sqlite-refresh', 'main')
    columnCache.clear()
    ElMessage.success('已从服务器拉取最新 SQLite 快照')
    void loadCompletion()
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    refreshingSnap.value = false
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
  cancel?.()
}

function useHistory(h: Hist) {
  editor?.setDoc(h.sql)
  if (h.db !== dbName.value) dbName.value = h.db
  editor?.focus()
}

const rowResults = computed(() => results.value.map((r, i) => ({ r, i })).filter((x) => x.r.columns?.length))
const hasAnyOutput = computed(() => results.value.length > 0 || !!explainResult.value)

async function exportResult(r: DbResult, format: 'csv' | 'sql') {
  const db = resultDb.value
  const out = await pickSaveFile('导出查询结果', `查询结果.${format}`, format === 'csv' ? 'CSV 表格' : 'SQL 文件', [format])
  if (!out) return
  startTask(`导出 ${props.conn.name} 的查询结果`, ['db', 'export', props.conn.id, db], (t) => {
    if (t.status === 'ok') {
      ElMessage.success({ message: `已导出到 ${out}`, duration: 4000 })
      void reveal(out)
    }
  }, { FERRY_DB_REQ: JSON.stringify({ sql: r.sql, format, out, table: '导出' }) })
}

function startSplit(e: MouseEvent) {
  e.preventDefault()
  const box = (e.currentTarget as HTMLElement).parentElement!
  const rect = box.getBoundingClientRect()
  const move = (ev: MouseEvent) => {
    split.value = Math.min(85, Math.max(15, ((ev.clientY - rect.top) / rect.height) * 100))
  }
  const up = () => {
    window.removeEventListener('mousemove', move)
    window.removeEventListener('mouseup', up)
    localStorage.setItem('ferry.db.split', String(Math.round(split.value)))
  }
  window.addEventListener('mousemove', move)
  window.addEventListener('mouseup', up)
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
  loadHistory()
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
  completionSeq++
  observer?.disconnect()
  editor?.view.destroy()
  cancel?.()
  closeDbSession(props.conn.id, props.sid)
})

defineExpose({ focus: () => editor?.focus(), insert: (s: string) => { if (editor) { const v = editor.view; v.dispatch(v.state.replaceSelection(s)); v.focus() } } })
</script>

<template>
  <div class="q" @keydown.capture="onKey">
    <div class="bar">
      <el-select v-if="conn.kind !== 'sqlite'" v-model="dbName" size="small" filterable class="dbsel" :placeholder="conn.kind === 'mysql' ? '选库' : '库'">
        <el-option v-if="dbName && !databases.some((d) => d.name === dbName)" :value="dbName" :label="dbName" />
        <el-option v-for="d in databases" :key="d.name" :value="d.name" :label="d.name" />
      </el-select>
      <el-button size="small" type="primary" :icon="CaretRight" :loading="running" :disabled="explaining" @click="runCurrent">执行当前句</el-button>
      <el-button size="small" :icon="VideoPlay" :disabled="running || explaining" @click="runAll">全部执行</el-button>
      <el-button size="small" :icon="DataAnalysis" :loading="explaining" :disabled="running" title="只读分析当前 SELECT 语句的执行计划与索引命中" @click="runExplain">执行计划</el-button>
      <el-button v-if="running || explaining" size="small" type="danger" :icon="CircleClose" @click="stop">停止</el-button>
      <el-button v-if="isRemoteSQLite" size="small" :icon="Refresh" :loading="refreshingSnap" @click="refreshRemoteSnapshot">刷新远端快照</el-button>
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
      <el-popover role="dialog" placement="bottom-end" :width="560" trigger="click">
        <template #reference>
          <el-button size="small" :icon="Clock">历史</el-button>
        </template>
        <div class="hist">
          <div class="hist-head">
            <span>最近执行的（这台电脑上，最多 200 条）</span>
            <el-button link size="small" :icon="Delete" :disabled="!history.length" @click="clearHistory">清空</el-button>
          </div>
          <el-empty v-if="!history.length" description="还没有执行过" :image-size="50" />
          <ul v-else>
            <li v-for="h in history" :key="h.at" @click="useHistory(h)">
              <code :class="{ bad: !h.ok }">{{ shortSql(h.sql) }}</code>
              <span class="meta">{{ timeText(h.at) }} · {{ h.db || '（没选库）' }} · {{ h.ms }} 毫秒</span>
            </li>
          </ul>
        </div>
      </el-popover>
    </div>
    <div class="body">
      <div class="editor" :style="{ height: split + '%' }"><div ref="host" class="cm" /></div>
      <div class="splitter" @mousedown="startSplit" />
      <div class="results">
        <el-alert v-if="error" type="error" :closable="false" :title="error" class="err" />
        <div v-else-if="!hasAnyOutput" class="hint">{{ running ? '正在执行…' : explaining ? '正在分析执行计划…' : '执行结果显示在这里' }}</div>
        <el-tabs v-else v-model="active" type="card" class="rtabs">
          <el-tab-pane v-for="x in rowResults" :key="x.i" :name="String(x.i)" :label="resultLabel(x.r, x.i)">
            <div class="rpane">
              <div class="rbar">
                <code class="rsql" :title="x.r.sql">{{ shortSql(x.r.sql) }}</code>
                <span class="meta">{{ x.r.ms }} 毫秒</span>
                <el-dropdown trigger="click" @command="(f: 'csv' | 'sql') => exportResult(x.r, f)">
                  <el-button link size="small" :icon="Download">导出全部</el-button>
                  <template #dropdown>
                    <el-dropdown-menu>
                      <el-dropdown-item command="csv">导出为 CSV（重新执行，不限行数）</el-dropdown-item>
                      <el-dropdown-item v-if="!limitedSQL" command="sql">导出为 SQL（INSERT 语句）</el-dropdown-item>
                    </el-dropdown-menu>
                  </template>
                </el-dropdown>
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
              <div v-for="(r, i) in results" :key="i" class="msg" :class="{ bad: r.error }">
                <code>{{ shortSql(r.sql) }}</code>
                <div v-if="r.error" class="m-err">出错{{ r.code ? `（${r.code}）` : '' }}：{{ r.error }}</div>
                <div v-else class="m-ok">
                  <template v-if="r.columns?.length">返回 {{ r.rows?.length ?? 0 }} 行{{ r.more ? '（只显示前 1000 行）' : '' }}</template>
                  <template v-else>成功{{ r.affected !== undefined ? `，影响 ${r.affected} 行` : '' }}{{ r.lastId ? `，新行的自增 ID 是 ${r.lastId}` : '' }}</template>
                  · {{ r.ms }} 毫秒
                </div>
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

<script setup lang="ts">
// 一张表的标签页：数据（翻页、排序、筛选、改格子、加行、删行，保存前看 SQL）、结构、建表语句。
import { computed, onBeforeUnmount, onMounted, reactive, ref, shallowRef } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Refresh, Plus, Delete, Check, RefreshLeft, Download, EditPen, CopyDocument, ArrowLeft, ArrowRight } from '@element-plus/icons-vue'
import DbGrid from './DbGrid.vue'
import DbFilterBar from './DbFilterBar.vue'
import { dbCall, dbRun, getCachedTableRows, confirmSql, exportTo, exportLabels, type DbConn, type DbResult, type DbTableInfo, type DbChange, type DbCell, type DbFilter, type DbSort, type ExportKind } from '../../db'
import { createTableViewLoader, fallbackFilterColumns } from '../../dbTableLoad'
import type { ErrorDetail } from '../../ferry'
import { HOVER_DELAY } from '../../ui'

const props = defineProps<{ conn: DbConn; db: string; schema?: string; table: string; view?: boolean }>()
const emit = defineEmits<{ design: []; query: [sql: string] }>()

const tab = ref<'data' | 'structure' | 'ddl'>('data')
const info = shallowRef<DbTableInfo | null>(null)
const infoLoading = ref(false)
const infoError = ref('')
const result = shallowRef<DbResult | null>(null)
const loading = ref(false)
const error = ref('')
const filterColumns = computed(() => fallbackFilterColumns(info.value, result.value))
// 生效的筛选、排序（筛选面板里点了「应用」的）
const filters = ref<DbFilter[]>([])
const sorts = ref<DbSort[]>([])
const where = ref('')
const panel = ref<'' | 'filter' | 'sort'>('')
const browse = () => ({ where: where.value, filters: filters.value, sorts: sorts.value })
const pageSize = ref(200)
const offset = ref(0)
const total = ref<number | null>(null)
const counting = ref(false)
const saving = ref(false)
const staleAfterSave = ref(false)
const editLocked = computed(() => loading.value || saving.value || staleAfterSave.value)
// 部分写入后的未执行改动按原主键找回。执行结果未知或当前页定位不到的改动只供人工核对。
const pendingRecovery = shallowRef<DbChange[]>([])
const reviewOnly = shallowRef<DbChange[]>([])

// 改动
const edits = reactive<Record<number, Record<number, string | null>>>({})
const deleted = ref(new Set<number>())
const added = ref<(string | null | undefined)[][]>([])
const changeCount = computed(() => Object.values(edits).reduce((n, r) => n + Object.keys(r).length, 0) + deleted.value.size + added.value.length)
const grid = ref<InstanceType<typeof DbGrid>>()

const hasNonScalarKey = computed(() => {
  const cols = result.value?.columns ?? []
  const rows = result.value?.rows ?? []
  const keys = info.value?.key ?? []
  if (!keys.length || !rows.length) return false
  const idxs = keys.map((k) => cols.findIndex((c) => c.name === k))
  if (idxs.some((i) => i < 0)) return false
  return rows.some((row) => idxs.some((i) => {
    const cell = row[i]
    return cell !== null && typeof cell !== 'string'
  }))
})
const editable = computed(() => !props.view && !props.conn.readOnly && (info.value?.key.length ?? 0) > 0 && !hasNonScalarKey.value)
const readOnlyCols = computed(() => {
  const cols = result.value?.columns ?? []
  return cols.map((c, i) => (info.value?.columns.find((x) => x.name === c.name)?.generated ? i : -1)).filter((i) => i >= 0)
})
const whyReadOnly = computed(() => {
  if (props.view) return '视图不能直接改数据'
  if (props.conn.readOnly) return '这个连接设成了只读'
  if (info.value && !info.value.key.length) return '这张表没有主键（或不可为空的唯一索引），不能直接改数据；可以在查询里写 UPDATE'
  if (hasNonScalarKey.value) return '主键包含二进制或被截断的长文本，不能直接改数据；可以在查询里写精确 UPDATE / DELETE'
  return ''
})

function resetChanges() {
  for (const k of Object.keys(edits)) delete edits[Number(k)]
  deleted.value = new Set()
  added.value = []
}

async function confirmDiscard(): Promise<boolean> {
  if (!changeCount.value) return true
  try {
    await ElMessageBox.confirm(`有 ${changeCount.value} 处改动还没保存，要放弃吗？`, '放弃改动', { type: 'warning', confirmButtonText: '放弃', cancelButtonText: '不放弃' })
    return true
  } catch {
    return false
  }
}

const estimatedRows = computed(() =>
  filters.value.length === 0 && !where.value.trim()
    ? getCachedTableRows(props.conn.id, props.db, props.schema, props.table)
    : undefined,
)

let countSeq = 0
let activeCount: { cancel: () => void } | null = null

function cancelCount() {
  countSeq++
  activeCount?.cancel()
  activeCount = null
  counting.value = false
}

interface QueryState {
  filters: DbFilter[]
  sorts: DbSort[]
  where: string
  offset: number
  pageSize: number
}
const currentQuery = (): QueryState => ({
  filters: filters.value,
  sorts: sorts.value,
  where: where.value,
  offset: offset.value,
  pageSize: pageSize.value,
})
// 事务式查询状态：仅在对应行的 rows 请求成功返回后才提交新的筛选/排序/翻页/页大小，
// 加载失败时页面状态与展示数据保持 100% 一致（不出现旧数据配新页码/新排序/新导出条件）。
let nextLoad: { query: QueryState; keepCount: boolean } | null = null
let activeLoad: { query: QueryState; keepCount: boolean } | null = null

const loader = createTableViewLoader({
  fetchRows: () => {
    const reqLoad = nextLoad ?? { query: currentQuery(), keepCount: true }
    nextLoad = null
    activeLoad = reqLoad
    const q = reqLoad.query
    return dbRun<DbResult>(props.conn, 'rows', props.db, {
      schema: props.schema,
      table: props.table,
      where: q.where,
      filters: q.filters,
      sorts: q.sorts,
      offset: q.offset,
      limit: q.pageSize,
    })
  },
  fetchInfo: () => dbRun<DbTableInfo>(props.conn, 'table', props.db, { schema: props.schema, table: props.table }),
  getInfo: () => info.value,
  onRows: (r) => {
    const committed = activeLoad
    activeLoad = null
    if (committed) {
      filters.value = committed.query.filters
      sorts.value = committed.query.sorts
      where.value = committed.query.where
      offset.value = committed.query.offset
      pageSize.value = committed.query.pageSize
      if (!committed.keepCount) {
        cancelCount()
        total.value = null
      }
    }
    staleAfterSave.value = false
    result.value = r
    resetChanges()
    recoverDrafts(r)
    grid.value?.clearSelection()
    if (!r.more && offset.value === 0) total.value = r.rows?.length ?? 0
  },
  onRowsError: (msg) => {
    // createTableViewLoader 在发起新 fetchRows 前会同步调用 onRowsError('') 清空旧错误，
    // 只有真正的错误（msg 非空）才清理在途 activeLoad，绝不能清空刚排队准备发出的 nextLoad。
    if (msg) activeLoad = null
    error.value = msg
  },
  onRowsLoading: (v) => { loading.value = v },
  onInfo: (ti) => { info.value = ti },
  onInfoError: (msg) => { infoError.value = msg },
  onInfoLoading: (v) => { infoLoading.value = v },
})

async function loadInfo(force = false) {
  await loader.loadInfo(force)
}

async function load(keepCount = true, refreshInfo = false, nextQuery?: QueryState): Promise<boolean> {
  nextLoad = { query: nextQuery ?? currentQuery(), keepCount }
  return loader.loadRows({ refreshInfo })
}

async function count() {
  cancelCount()
  const seq = ++countSeq
  counting.value = true
  const run = dbRun<{ count: number }>(props.conn, 'count', props.db, { schema: props.schema, table: props.table, ...browse() })
  activeCount = run
  try {
    const r = await run.done
    if (seq !== countSeq) return
    total.value = r.count
  } catch {
    if (seq !== countSeq) return
    total.value = null
  } finally {
    if (activeCount === run) activeCount = null
    if (seq === countSeq) counting.value = false
  }
}

function stopLoading() {
  activeLoad = null
  loader.cancel()
  cancelCount()
}

onBeforeUnmount(() => {
  loader.dispose()
  cancelCount()
})

async function reload() {
  if (saving.value) return
  if (!(await confirmDiscard())) return
  // 「数据」页点刷新只刷行数据，保留已缓存的表结构（列集合变化时后台会自动同步结构）
  await load(false)
}
async function reloadStructure() {
  await loadInfo(true)
}
async function applyFilter(f: DbFilter[], s: DbSort[], w: string) {
  if (saving.value) return
  if (!(await confirmDiscard())) return
  const filterChanged = JSON.stringify([f, w]) !== JSON.stringify([filters.value, where.value])
  await load(!filterChanged, false, { ...currentQuery(), filters: f, sorts: s, where: w, offset: 0 })
}
// 点表头：只按这一列，升序 → 降序 → 不排序
async function sortBy(col: string) {
  if (saving.value) return
  if (!(await confirmDiscard())) return
  const cur = sorts.value.length === 1 && sorts.value[0].col === col ? sorts.value[0] : null
  const nextSorts = !cur ? [{ col, desc: false }] : !cur.desc ? [{ col, desc: true }] : []
  await load(true, false, { ...currentQuery(), sorts: nextSorts, offset: 0 })
}
async function page(dir: number) {
  if (saving.value) return
  if (!(await confirmDiscard())) return
  const nextOffset = Math.max(0, offset.value + dir * pageSize.value)
  await load(true, false, { ...currentQuery(), offset: nextOffset })
}
async function changePageSize(nextSize: number) {
  if (saving.value || nextSize === pageSize.value) return
  if (!(await confirmDiscard())) return
  await load(true, false, { ...currentQuery(), pageSize: nextSize, offset: 0 })
}

const pageText = computed(() => {
  const n = result.value?.rows?.length ?? 0
  if (!n) return offset.value ? `第 ${offset.value + 1} 行之后没有了` : ''
  return `第 ${offset.value + 1}–${offset.value + n} 行`
})

// 改格子、加行、删行（保存进行期间或保存后刷新失败处于陈旧态时全部锁定，防止新编辑丢失或基于过期行提交）
function onEdit(row: number, col: number, v: string | null) {
  if (editLocked.value) return
  const orig = result.value?.rows?.[row]?.[col]
  if (!edits[row]) edits[row] = {}
  if (orig === v) {
    delete edits[row][col]
    if (!Object.keys(edits[row]).length) delete edits[row]
  } else {
    edits[row][col] = v
  }
}
function onEditAdded(row: number, col: number, v: string | null | undefined) {
  if (editLocked.value || row < 0 || row >= added.value.length) return
  const r = [...added.value[row]]
  r[col] = v
  added.value[row] = r
}
function addRow() {
  if (editLocked.value) return
  added.value = [...added.value, (result.value?.columns ?? []).map(() => undefined)]
}
function onRemove(rows: number[]) {
  if (editLocked.value) return
  const s = new Set(deleted.value)
  const allDeleted = rows.every((r) => s.has(r))
  for (const r of rows) {
    if (allDeleted) s.delete(r)
    else s.add(r)
  }
  deleted.value = s
}
function removeSelected() {
  if (editLocked.value) return
  const rows = grid.value?.selectedRows() ?? []
  if (!rows.length) return ElMessage.info('先点选要删的行（按住 Ctrl 或 Shift 可以选多行）')
  onRemove(rows)
}
function onRemoveAdded(row: number) {
  if (editLocked.value || row < 0 || row >= added.value.length) return
  added.value = added.value.filter((_, i) => i !== row)
}
function discardChanges() {
  if (saving.value) return
  resetChanges()
  grid.value?.clearSelection()
}

function buildChanges(): DbChange[] {
  const cols = result.value?.columns ?? []
  const keyIdx = (info.value?.key ?? []).map((k) => cols.findIndex((c) => c.name === k))
  if (keyIdx.some((i) => i < 0)) throw new Error('结果里没有主键列')
  const keyOf = (row: DbCell[]) =>
    Object.fromEntries(
      (info.value?.key ?? []).map((k, j) => {
        const cell = row[keyIdx[j]]
        if (cell !== null && typeof cell !== 'string') {
          throw new Error(`主键列「${k}」包含二进制或被截断的长文本，不支持行内修改或删除`)
        }
        return [k, cell]
      }),
    )
  const out: DbChange[] = []
  for (const [r, cs] of Object.entries(edits)) {
    if (!Object.keys(cs).length) continue
    const row = result.value!.rows![Number(r)]
    if (deleted.value.has(Number(r))) continue
    out.push({ op: 'update', key: keyOf(row), values: Object.fromEntries(Object.entries(cs).map(([c, v]) => [cols[Number(c)].name, v])) })
  }
  for (const r of deleted.value) out.push({ op: 'delete', key: keyOf(result.value!.rows![r]) })
  for (const a of added.value) {
    const values: Record<string, string | null> = {}
    a.forEach((v, i) => { if (v !== undefined) values[cols[i].name] = v })
    out.push({ op: 'insert', values })
  }
  return out
}

function recoverDrafts(result: DbResult) {
  if (!pendingRecovery.value.length) return
  const cols = result.columns?.map(c => c.name) ?? []
  const unresolved: DbChange[] = []
  for (const change of pendingRecovery.value) {
    const values = change.values ?? {}
    if (Object.keys(values).some(name => !cols.includes(name))) {
      unresolved.push(change)
      continue
    }
    if (change.op === 'insert') {
      added.value.push(cols.map(name => Object.hasOwn(values, name) ? values[name] : undefined))
      continue
    }
    const keys = Object.entries(change.key ?? {})
    const matches: number[] = []
    if (keys.length) result.rows?.forEach((row, i) => {
      if (keys.every(([key, v]) => cols.includes(key) && row[cols.indexOf(key)] === v)) matches.push(i)
    })
    if (matches.length !== 1) {
      unresolved.push(change)
      continue
    }
    const i = matches[0]
    if (change.op === 'delete') deleted.value.add(i)
    else edits[i] = Object.fromEntries(Object.entries(values).map(([key, v]) => [cols.indexOf(key), v]))
  }
  reviewOnly.value = [...reviewOnly.value, ...unresolved]
  pendingRecovery.value = []
}

function recordNonTxFailure(e: unknown, changes: DbChange[]): boolean {
  const detail = (e as { detail?: ErrorDetail })?.detail
  const n = detail?.completed
  if (detail?.kind === 'non-transactional-apply' && typeof n === 'number' && Number.isInteger(n)
    && n >= 0 && n <= changes.length && ['not-applied', 'applied', 'unknown'].includes(detail.outcome ?? '')) {
    if (n === 0 && detail.outcome === 'not-applied') return false
    if (detail.outcome === 'unknown' && n < changes.length) {
      reviewOnly.value = [...reviewOnly.value, changes[n]]
    }
    pendingRecovery.value = changes.slice(detail.outcome === 'not-applied' ? n : n + 1)
  } else {
    // 兼容旧 CLI。连接中断或缺少可靠的执行位置时绝不自动重放。
    if ((e as Error).message?.startsWith('第 1 条没执行成功（尚未生效）')) return false
    reviewOnly.value = [...reviewOnly.value, ...changes]
  }
  return true
}

async function save() {
  if (!changeCount.value || editLocked.value) return
  saving.value = true
  let isNonTx = false
  let applySent = false
  let changes: DbChange[] = []
  try {
    changes = buildChanges()
    const req = { schema: props.schema, table: props.table, changes }
    const pre = await dbCall<{ sql: string[]; transactional?: boolean; engine?: string }>(props.conn, 'apply', props.db, { ...req, preview: true })
    isNonTx = pre.transactional === false
    const note = isNonTx
      ? `当前表使用 ${pre.engine || '非事务'} 引擎，不支持事务回滚；若中途某条失败，前面已执行的改动不会自动撤销，请核对后再保存。`
      : '在一个事务里执行：有一条没改到正好一行（比如这一行已经被别人改了），全部撤销。'
    if (!(await confirmSql(props.conn, '保存改动', pre.sql, { okText: '保存', note }))) return
    applySent = true
    const r = await dbCall<{ affected: number; ms: number }>(props.conn, 'apply', props.db, req)
    // 数据库提交成功后立刻取消在途行数统计并清空本地待提交改动，防止后续刷新失败残留脏改动导致重复提交 INSERT。
    resetChanges()
    grid.value?.clearSelection()
    cancelCount()
    total.value = null
    ElMessage.success(`已保存（影响 ${r.affected} 行，${r.ms} 毫秒）`)
    const reloaded = await load(false)
    if (!reloaded) {
      staleAfterSave.value = true
      ElMessage.warning('改动已保存，但刷新数据失败，请点击重试读取重新加载')
    }
  } catch (e) {
    try {
      await ElMessageBox.alert((e as Error).message, '保存失败', { type: 'error' })
    } catch {
      // 忽略关闭弹窗取消
    }
    if (isNonTx && applySent && recordNonTxFailure(e, changes)) {
      // 非事务引擎中途失败时前序语句可能已永久生效：清空待提交队列并强制刷新表数据，避免再次点保存重放已提交的 INSERT/UPDATE。
      resetChanges()
      grid.value?.clearSelection()
      cancelCount()
      total.value = null
      const reloaded = await load(false)
      if (!reloaded) staleAfterSave.value = true
    }
  } finally {
    saving.value = false
  }
}

// 导出：数据按当前的筛选、排序
function exportTable(kind: ExportKind) {
  void exportTo(props.conn, props.db, { schema: props.schema, table: props.table }, kind, browse())
}

async function copyDDL() {
  await navigator.clipboard.writeText(info.value?.ddl ?? '')
  ElMessage.success({ message: '已复制', duration: 1200 })
}

async function openStructure(t: 'structure' | 'ddl') {
  tab.value = t
  if (!info.value) {
    await loadInfo()
  }
}

onMounted(() => load(false))

defineExpose({
  hasChanges: () => changeCount.value > 0 || !!reviewOnly.value.length || !!pendingRecovery.value.length,
  reload: () => {
    if (saving.value || changeCount.value) return Promise.resolve(false)
    info.value = null
    return load(false, true)
  },
})
</script>

<template>
  <div class="tv">
    <div class="bar">
      <el-radio-group v-model="tab" size="small" :disabled="saving">
        <el-radio-button value="data">数据</el-radio-button>
        <el-radio-button value="structure" @click="openStructure('structure')">结构</el-radio-button>
        <el-radio-button value="ddl" @click="openStructure('ddl')">{{ view ? '视图定义' : '建表语句' }}</el-radio-button>
      </el-radio-group>
      <template v-if="tab === 'data'">
        <DbFilterBar v-model:panel="panel" :columns="filterColumns" :filters="filters" :sorts="sorts" :where="where" :disabled="editLocked" @apply="applyFilter">
          <el-button size="small" :icon="Refresh" :loading="loading" :disabled="saving" @click="reload">刷新</el-button>
          <el-button v-if="loading && !saving" size="small" type="warning" plain @click="stopLoading">停止</el-button>
        </DbFilterBar>
      </template>
      <template v-else>
        <el-button size="small" :icon="Refresh" :loading="infoLoading" :disabled="saving" @click="reloadStructure">刷新</el-button>
        <el-button v-if="infoLoading && !saving" size="small" type="warning" plain @click="stopLoading">停止</el-button>
      </template>
      <span class="grow" />
      <el-button v-if="!view" size="small" :icon="EditPen" :disabled="conn.readOnly || saving" @click="emit('design')">设计表</el-button>
      <el-dropdown trigger="click" :disabled="saving" @command="exportTable">
        <el-button size="small" :icon="Download" :disabled="saving">导出</el-button>
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="struct">{{ exportLabels.struct }}</el-dropdown-item>
            <el-dropdown-item command="dump">{{ exportLabels.dump }}</el-dropdown-item>
            <el-dropdown-item command="csv" divided>{{ exportLabels.csv }}{{ filters.length || where ? '，按当前筛选' : '' }}</el-dropdown-item>
            <el-dropdown-item command="csv-null">{{ exportLabels['csv-null'] }}{{ filters.length || where ? '，按当前筛选' : '' }}</el-dropdown-item>
            <el-dropdown-item command="insert">{{ exportLabels.insert }}{{ filters.length || where ? '，按当前筛选' : '' }}</el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
    </div>

    <template v-if="tab === 'data'">
      <div v-if="editable || changeCount" class="bar edit-bar">
        <el-button size="small" :icon="Plus" :disabled="editLocked" @click="addRow">加一行</el-button>
        <el-button size="small" :icon="Delete" :disabled="editLocked" @click="removeSelected">删除选中行</el-button>
        <span v-if="changeCount" class="changes">{{ changeCount }} 处改动没保存</span>
        <el-button size="small" type="primary" :icon="Check" :disabled="!changeCount || editLocked" :loading="saving" @click="save">保存</el-button>
        <el-button size="small" :icon="RefreshLeft" :disabled="!changeCount || saving" @click="discardChanges">撤销改动</el-button>
        <span class="tip">双击格子修改，回车确认；按住拖动选多行；右键可以设为 NULL</span>
      </div>
      <el-alert v-else-if="whyReadOnly && result" type="info" :closable="false" :title="whyReadOnly" class="ro" />
      <details v-if="reviewOnly.length" class="recovery">
        <summary>有 {{ reviewOnly.length }} 条改动需要人工核对，已从提交队列移出，展开可复制</summary>
        <pre>{{ JSON.stringify(reviewOnly, null, 2) }}</pre>
        <el-button size="small" @click="reviewOnly = []">已核对，移除记录</el-button>
      </details>
      <el-alert v-if="staleAfterSave" type="warning" :closable="false" title="刷新数据失败，当前显示可能已过期，已锁定编辑" class="err">
        <el-button link type="primary" :loading="loading" @click="reload">重试读取</el-button>
      </el-alert>
      <el-alert v-if="error" type="error" :closable="false" :title="error" class="err" />
      <div v-loading="loading || saving" class="grid-box">
        <DbGrid
          v-if="result"
          ref="grid"
          :columns="result.columns ?? []"
          :rows="result.rows ?? []"
          :editable="editable && !editLocked"
          :read-only-cols="readOnlyCols"
          :edits="edits"
          :deleted="deleted"
          :added="added"
          :sorts="sorts"
          :offset="offset"
          @sort="sortBy"
          @edit="onEdit"
          @edit-added="onEditAdded"
          @remove="onRemove"
          @remove-added="onRemoveAdded"
        />
      </div>
      <div class="foot">
        <el-button size="small" :icon="ArrowLeft" :disabled="offset === 0 || loading || saving" @click="page(-1)" />
        <span>{{ pageText }}</span>
        <el-button size="small" :icon="ArrowRight" :disabled="!result?.more || loading || saving" @click="page(1)" />
        <el-select :model-value="pageSize" size="small" class="psize" :disabled="loading || saving" @update:model-value="changePageSize">
          <el-option v-for="n in [100, 200, 500, 1000]" :key="n" :value="n" :label="`每页 ${n} 行`" />
        </el-select>
        <span class="muted">
          <template v-if="total !== null">共 {{ total.toLocaleString() }} 行</template>
          <template v-else>
            <template v-if="estimatedRows !== undefined">约 {{ estimatedRows.toLocaleString() }} 行 · </template>
            <el-button link size="small" :loading="counting" :disabled="editLocked" @click="count">数一下共多少行</el-button>
            <el-button v-if="counting" link size="small" type="warning" @click="cancelCount">停止</el-button>
          </template>
        </span>
        <span class="grow" />
        <span v-if="result" class="muted">{{ result.ms }} 毫秒</span>
        <el-tooltip :show-after="HOVER_DELAY" content="在查询窗口里打开这条 SELECT" placement="top">
          <el-button v-if="result" link size="small" :disabled="saving" @click="emit('query', result.sql)">在查询里打开</el-button>
        </el-tooltip>
      </div>
    </template>

    <div v-else-if="tab === 'structure'" v-loading="infoLoading && !info" class="structure">
      <el-alert v-if="infoError && !info" type="error" :closable="false" :title="infoError" />
      <template v-if="info">
        <div v-if="info.comment" class="comment">说明：{{ info.comment }}</div>
        <h4>列（{{ info.columns.length }}）</h4>
        <el-table :data="info.columns" size="small" border>
          <el-table-column label="" width="40" align="center">
            <template #default="{ row }"><span v-if="row.key" title="主键" class="pk">🔑</span></template>
          </el-table-column>
          <el-table-column prop="name" label="列名" min-width="140" />
          <el-table-column prop="type" label="类型" min-width="140" />
          <el-table-column label="可为空" width="70" align="center">
            <template #default="{ row }">{{ row.nullable ? '是' : '' }}</template>
          </el-table-column>
          <el-table-column label="默认值" min-width="120">
            <template #default="{ row }"><span class="mono">{{ row.default ?? '' }}</span></template>
          </el-table-column>
          <el-table-column label="其他" min-width="120">
            <template #default="{ row }">{{ [row.auto ? '自增' : '', row.generated ? '计算列' : '', row.extra, row.collation].filter(Boolean).join('，') }}</template>
          </el-table-column>
          <el-table-column prop="comment" label="说明" min-width="160" />
        </el-table>
        <h4>索引（{{ info.indexes.length }}）</h4>
        <el-table :data="info.indexes" size="small" border>
          <el-table-column prop="name" label="名称" min-width="160" />
          <el-table-column label="列" min-width="200">
            <template #default="{ row }">{{ row.def || row.columns.join(', ') }}</template>
          </el-table-column>
          <el-table-column label="类型" width="160">
            <template #default="{ row }">{{ row.primary ? '主键' : row.unique ? '唯一' : '普通' }}{{ row.method ? ' · ' + row.method : '' }}</template>
          </el-table-column>
        </el-table>
        <template v-if="info.foreign.length">
          <h4>外键（{{ info.foreign.length }}）</h4>
          <el-table :data="info.foreign" size="small" border>
            <el-table-column prop="name" label="名称" min-width="160" />
            <el-table-column prop="def" label="定义" min-width="300" />
          </el-table>
        </template>
      </template>
    </div>

    <div v-else v-loading="infoLoading && !info" class="ddl">
      <el-alert v-if="infoError && !info" type="error" :closable="false" :title="infoError" class="err" />
      <template v-if="info">
        <div class="ddl-bar"><el-button size="small" :icon="CopyDocument" @click="copyDDL">复制</el-button></div>
        <pre>{{ info.ddl }}</pre>
      </template>
    </div>
  </div>
</template>

<style scoped>
.tv {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 10px;
  border-bottom: 1px solid var(--el-border-color-lighter);
  flex-wrap: wrap;
}
.recovery { max-height: 35%; overflow: auto; padding: 6px 10px; color: var(--el-color-warning); }
.recovery pre { user-select: text; white-space: pre-wrap; }
.edit-bar {
  padding-top: 4px;
  padding-bottom: 4px;
}
.where {
  width: 420px;
  max-width: 50%;
}
.where :deep(.el-input-group__prepend) {
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12px;
  padding: 0 8px;
}
.grow {
  flex: 1;
}
.changes {
  color: var(--el-color-warning);
  font-size: 12.5px;
}
.tip,
.muted {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.ro,
.err {
  margin: 6px 10px 0;
  width: auto;
}
.grid-box {
  flex: 1;
  min-height: 0;
  position: relative;
}
.foot {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 5px 10px;
  border-top: 1px solid var(--el-border-color-lighter);
  font-size: 12.5px;
}
.psize {
  width: 120px;
}
.structure {
  flex: 1;
  overflow: auto;
  padding: 8px 14px 20px;
  position: relative;
}
.structure h4 {
  margin: 14px 0 6px;
  font-size: 13px;
}
.comment {
  margin-top: 6px;
  color: var(--el-text-color-regular);
}
.mono {
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12px;
}
.pk {
  font-size: 11px;
}
.ddl {
  flex: 1;
  overflow: auto;
  position: relative;
}
.ddl-bar {
  position: sticky;
  top: 0;
  display: flex;
  justify-content: flex-end;
  padding: 6px 10px 0;
}
.ddl pre {
  margin: 0;
  padding: 4px 16px 20px;
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12.5px;
  line-height: 1.6;
  white-space: pre-wrap;
}
</style>

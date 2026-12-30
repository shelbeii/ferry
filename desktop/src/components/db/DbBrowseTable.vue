<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Refresh } from '@element-plus/icons-vue'
import DbGrid from './DbGrid.vue'
import DbFilterBar from './DbFilterBar.vue'
import { dbCall, dbRun, exportTo, exportLabels, type DbConn, type DbFilter, type DbResult, type DbSort, type DbTableInfo } from '../../db'

const props = defineProps<{ conn: DbConn; db: string; schema?: string; table: string }>()
const emit = defineEmits<{ query: [sql: string] }>()

const pageSize = 200
const offsets = ref([0])
const mode = ref<'rows' | 'columns'>('rows')
const result = shallowRef<DbResult>()
const info = shallowRef<DbTableInfo>()
const busy = ref(false)
const refreshingSnap = ref(false)
const error = ref('')
let cancel: (() => void) | undefined

// 人大金仓（PG 协议）放开结构化筛选、排序与行数统计；远程 SQLite 支持一键刷新只读快照
const canFilter = computed(() => props.conn.kind === 'kingbase')
const isRemoteSQLite = computed(() => props.conn.kind === 'sqlite' && !!props.conn.via)
const filters = ref<DbFilter[]>([])
const sorts = ref<DbSort[]>([])
const where = ref('')
const panel = ref<'' | 'filter' | 'sort'>('')
const totalCount = ref<number | null>(null)
const counting = ref(false)
let countCancel: (() => void) | undefined
let loadSeq = 0
let countSeq = 0

async function ensureInfo() {
  if (info.value) return
  try {
    info.value = await dbCall<DbTableInfo>(props.conn, 'table', props.db, { schema: props.schema, table: props.table })
  } catch {
    // 忽略预加载结构失败
  }
}

interface BrowseState {
  filters: DbFilter[]
  sorts: DbSort[]
  where: string
  clearCount?: boolean
  closePanel?: boolean
}

async function load(path = offsets.value, nextBrowse?: BrowseState) {
  if (busy.value) return
  if (nextBrowse?.clearCount || path !== offsets.value) stopCount()
  const seq = ++loadSeq
  busy.value = true
  error.value = ''
  const target = { schema: props.schema, table: props.table }
  const qFilters = nextBrowse ? nextBrowse.filters : filters.value
  const qSorts = nextBrowse ? nextBrowse.sorts : sorts.value
  const qWhere = nextBrowse ? nextBrowse.where : where.value
  try {
    if (mode.value === 'columns') {
      const r = dbRun<DbTableInfo>(props.conn, 'table', props.db, target)
      cancel = r.cancel
      const data = await r.done
      if (seq !== loadSeq) return
      info.value = data
    } else {
      const browseReq = canFilter.value
        ? { ...target, offset: path.at(-1), limit: pageSize, filters: qFilters, sorts: qSorts, where: qWhere }
        : { ...target, offset: path.at(-1), limit: pageSize }
      const r = dbRun<DbResult>(props.conn, 'rows', props.db, browseReq)
      cancel = r.cancel
      const data = await r.done
      if (seq !== loadSeq) return
      if (data.error) throw new Error(data.error)
      if (nextBrowse) {
        filters.value = nextBrowse.filters
        sorts.value = nextBrowse.sorts
        where.value = nextBrowse.where
        if (nextBrowse.clearCount) {
          stopCount()
          totalCount.value = null
        }
        if (nextBrowse.closePanel) panel.value = ''
      }
      result.value = data
      offsets.value = path
    }
  } catch (err) {
    if (seq !== loadSeq) return
    error.value = (err as Error).message
  } finally {
    if (seq === loadSeq) {
      cancel = undefined
      busy.value = false
    }
  }
}

function stopLoad() {
  loadSeq++
  cancel?.()
  cancel = undefined
  busy.value = false
}

function stopCount() {
  countSeq++
  countCancel?.()
  countCancel = undefined
  counting.value = false
}

async function countRows() {
  if (!canFilter.value || counting.value) return
  const seq = ++countSeq
  counting.value = true
  const run = dbRun<{ count: number }>(props.conn, 'count', props.db, {
    schema: props.schema,
    table: props.table,
    filters: filters.value,
    where: where.value,
  })
  countCancel = run.cancel
  try {
    const r = await run.done
    if (seq !== countSeq) return
    totalCount.value = r.count
  } catch (err) {
    if (seq !== countSeq) return
    ElMessage.error((err as Error).message)
  } finally {
    if (seq === countSeq) {
      countCancel = undefined
      counting.value = false
    }
  }
}

function applyBrowse(nextFilters: DbFilter[], nextSorts: DbSort[], nextWhere: string) {
  if (busy.value || refreshingSnap.value) return
  stopCount()
  void load([0], { filters: nextFilters, sorts: nextSorts, where: nextWhere, clearCount: true, closePanel: true })
}

const filterColumns = computed(() =>
  info.value?.columns?.length
    ? info.value.columns
    : (result.value?.columns ?? []).map((c) => ({ name: c.name, type: c.type, nullable: true, default: null })),
)

watch(panel, (p) => {
  if (p) void ensureInfo()
})

function sortBy(col: string) {
  if (!canFilter.value || busy.value) return
  const cur = sorts.value.length === 1 && sorts.value[0].col === col ? sorts.value[0] : null
  const nextSorts = !cur ? [{ col, desc: false }] : !cur.desc ? [{ col, desc: true }] : []
  void load([0], { filters: filters.value, sorts: nextSorts, where: where.value })
}

function manualRefresh() {
  if (busy.value || refreshingSnap.value) return
  stopCount()
  totalCount.value = null
  void load()
}

async function refreshRemoteSnapshot() {
  if (!isRemoteSQLite.value || refreshingSnap.value) return
  refreshingSnap.value = true
  try {
    await dbCall(props.conn, 'sqlite-refresh', 'main')
    stopLoad()
    stopCount()
    totalCount.value = null
    info.value = undefined
    result.value = undefined
    ElMessage.success('已从服务器拉取最新 SQLite 快照')
    await load([0])
  } catch (err) {
    ElMessage.error((err as Error).message)
  } finally {
    refreshingSnap.value = false
  }
}

function show(what: 'rows' | 'columns') {
  mode.value = what
  error.value = ''
  if (what === 'columns' ? !info.value : !result.value) void load()
}

function next() {
  const n = result.value?.rows?.length ?? 0
  if (n) void load([...offsets.value, offsets.value.at(-1)! + n])
}

onMounted(() => void load())
onBeforeUnmount(() => { stopLoad(); stopCount() })
defineExpose({ reload: () => { stopCount(); totalCount.value = null; return load() } })
</script>

<template>
  <div class="browse-table">
    <div class="bar">
      <el-button-group>
        <el-button size="small" :type="mode === 'rows' ? 'primary' : 'default'" :disabled="busy || refreshingSnap" @click="show('rows')">数据</el-button>
        <el-button size="small" :type="mode === 'columns' ? 'primary' : 'default'" :disabled="busy || refreshingSnap" @click="show('columns')">列结构</el-button>
      </el-button-group>
      <el-button size="small" :loading="busy" :disabled="refreshingSnap" @click="manualRefresh">刷新</el-button>
      <el-button v-if="busy" size="small" type="warning" plain @click="stopLoad">停止</el-button>
      <el-button v-if="isRemoteSQLite" size="small" :icon="Refresh" :loading="refreshingSnap" :disabled="busy" @click="refreshRemoteSnapshot">刷新远端快照</el-button>
      <DbFilterBar
        v-if="canFilter && mode === 'rows'"
        v-model:panel="panel"
        :columns="filterColumns"
        :filters="filters"
        :sorts="sorts"
        :where="where"
        :disabled="busy || refreshingSnap"
        @apply="applyBrowse"
      />
      <el-button size="small" :disabled="!result?.sql" @click="result?.sql && emit('query', result.sql)">在查询窗口打开</el-button>
      <el-dropdown trigger="click" @command="(kind: 'csv' | 'csv-null') => exportTo(conn, db, { schema, table }, kind, canFilter ? { filters, sorts, where } : {})">
        <el-button size="small">导出 CSV</el-button>
        <template #dropdown><el-dropdown-menu>
          <el-dropdown-item v-for="kind in (['csv', 'csv-null'] as const)" :key="kind" :command="kind">
            {{ exportLabels[kind] }}{{ canFilter && (filters.length || where) ? '，按当前筛选' : '' }}
          </el-dropdown-item>
        </el-dropdown-menu></template>
      </el-dropdown>
      <el-tag v-if="isRemoteSQLite" size="small" type="warning">远端只读快照</el-tag>
      <span v-if="mode === 'columns' && info?.engine" class="muted">引擎 {{ info.engine }}</span>
    </div>
    <el-alert v-if="error" type="error" :closable="false" :title="error" />
    <div v-if="mode === 'rows'" v-loading="busy" class="content">
      <DbGrid :columns="result?.columns ?? []" :rows="result?.rows ?? []" :sorts="canFilter ? sorts : undefined" @sort="sortBy" />
    </div>
    <div v-else v-loading="busy" class="struct-content">
      <el-table :data="info?.columns ?? []" size="small" border>
        <el-table-column prop="name" label="列" min-width="140" />
        <el-table-column prop="type" label="类型" min-width="140" />
        <el-table-column label="可空" width="70"><template #default="{ row }">{{ row.nullable ? '是' : '否' }}</template></el-table-column>
        <el-table-column label="主键" width="70"><template #default="{ row }">{{ row.key ? '是' : '' }}</template></el-table-column>
        <el-table-column prop="default" label="默认值" min-width="160" />
        <el-table-column v-if="canFilter" prop="comment" label="注释" min-width="160" />
      </el-table>
      <div v-if="info?.indexes?.length" class="struct-sec">
        <h4>索引</h4>
        <el-table :data="info.indexes" size="small" border>
          <el-table-column prop="name" label="名称" min-width="160" />
          <el-table-column label="列" min-width="160"><template #default="{ row }">{{ (row.columns ?? []).join(', ') }}</template></el-table-column>
          <el-table-column label="唯一" width="70"><template #default="{ row }">{{ row.unique ? '是' : '' }}</template></el-table-column>
          <el-table-column prop="def" label="定义" min-width="240" show-overflow-tooltip />
        </el-table>
      </div>
      <div v-if="info?.ddl" class="struct-sec">
        <h4>DDL</h4>
        <pre class="ddl mono">{{ info.ddl }}</pre>
      </div>
    </div>
    <div v-if="mode === 'rows' && result" class="bar paging">
      <el-button size="small" :disabled="busy || refreshingSnap || offsets.length <= 1" @click="load(offsets.slice(0, -1))">上一页</el-button>
      <span>第 {{ offsets.length }} 页 · {{ result.rows?.length ?? 0 }} 行</span>
      <el-button size="small" :disabled="busy || refreshingSnap || !result.more" @click="next">下一页</el-button>
      <template v-if="canFilter">
        <span class="sep">·</span>
        <span v-if="totalCount !== null">共 {{ totalCount.toLocaleString() }} 行</span>
        <el-button v-else link size="small" :loading="counting" :disabled="busy || refreshingSnap" @click="countRows">统计总行数</el-button>
        <el-button v-if="counting" link size="small" type="warning" @click="stopCount">停止</el-button>
      </template>
    </div>
  </div>
</template>

<style scoped>
.browse-table { height: 100%; display: flex; flex-direction: column; min-height: 0; }
.content { flex: 1; min-height: 0; }
.struct-content { flex: 1; min-height: 0; overflow: auto; padding: 0 12px 12px; display: flex; flex-direction: column; gap: 14px; }
.struct-sec h4 { margin: 0 0 6px; font-size: 13px; color: var(--el-text-color-regular); }
.ddl { margin: 0; padding: 10px 12px; border-radius: 6px; background: var(--el-fill-color-light); font-size: 12px; line-height: 1.5; white-space: pre-wrap; }
.bar { display: flex; gap: 8px; align-items: center; padding: 8px 12px; flex-wrap: wrap; }
.bar :deep(.el-button + .el-button) { margin-left: 0; }
.paging { color: var(--el-text-color-secondary); font-size: 12px; border-top: 1px solid var(--el-border-color-lighter); }
</style>

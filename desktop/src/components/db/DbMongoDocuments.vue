<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, shallowRef, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CopyDocument, Delete, EditPen, Plus, Refresh, Search } from '@element-plus/icons-vue'
import { dbCall, dbRun, extractMongoIdFilter, type DbConn, type MongoIndexInfo, type MongoResult, type MongoWriteResult } from '../../db'
import { pickSaveFile, reveal } from '../../platform'
import { startTask } from '../../state'

const props = defineProps<{ conn: DbConn; db: string; collection: string }>()
const ro = computed(() => !!props.conn.readOnly)
const tab = ref<'docs' | 'indexes'>('docs')

const draftFilter = ref('')
const draftSort = ref('')
const draftProj = ref('')
const pageSize = ref(25)

const appliedFilter = ref('')
const appliedSort = ref('')
const appliedProj = ref('')
const offsets = ref([0])
const result = shallowRef<MongoResult>()
const busy = ref(false)
const error = ref('')
const collapsed = ref<Record<number, boolean>>({})
let cancel: (() => void) | undefined

// 索引视图
const indexes = ref<MongoIndexInfo[]>([])
const idxLoading = ref(false)
const idxError = ref('')
const idxDialog = reactive({ open: false, keys: '{"createdAt": -1}', name: '', unique: false, busy: false })

// 新建 / 编辑文档弹窗
const editor = reactive({
  open: false,
  mode: 'insert' as 'insert' | 'replace',
  filter: '',
  doc: '{\n  \n}',
  busy: false,
})
const editLoading = ref(false)
let editSeq = 0
let loadSeq = 0
let disposed = false

function invalidateEdit() {
  editSeq++
  editLoading.value = false
}

function extractIdObject(rawJson: string): string | null {
  return extractMongoIdFilter(rawJson)
}

function docSummary(rawJson: string): string {
  try {
    const obj = JSON.parse(rawJson) as Record<string, unknown>
    if (obj && typeof obj === 'object') {
      const id = '_id' in obj ? JSON.stringify(obj._id) : ''
      const keys = Object.keys(obj).filter((k) => k !== '_id').slice(0, 4).join(', ')
      return id ? `_id: ${id}${keys ? `  ·  ${keys}` : ''}` : keys || '{}'
    }
  } catch {
    // fallback
  }
  return rawJson.slice(0, 80)
}

async function load(
  nextFilter = appliedFilter.value,
  nextSort = appliedSort.value,
  nextProj = appliedProj.value,
  path = offsets.value,
  force = false,
) {
  if (busy.value) {
    if (!force) return
    cancel?.()
    cancel = undefined
  }
  const seq = ++loadSeq
  invalidateEdit()
  busy.value = true
  error.value = ''
  const r = dbRun<MongoResult>(props.conn, 'mongo-find', props.db, {
    table: props.collection,
    mongo: {
      filter: nextFilter,
      sort: nextSort || undefined,
      projection: nextProj || undefined,
      skip: path.at(-1),
      limit: pageSize.value,
    },
  })
  cancel = r.cancel
  try {
    const res = await r.done
    if (disposed || seq !== loadSeq) return
    result.value = res
    appliedFilter.value = nextFilter
    appliedSort.value = nextSort
    appliedProj.value = nextProj
    offsets.value = path
    collapsed.value = {}
  } catch (err) {
    if (disposed || seq !== loadSeq) return
    error.value = (err as Error).message
  } finally {
    if (seq === loadSeq) {
      cancel = undefined
      busy.value = false
    }
  }
}

function runQuery() {
  void load(draftFilter.value, draftSort.value, draftProj.value, [0])
}

function next() {
  const n = result.value?.documents.length ?? 0
  if (n) void load(appliedFilter.value, appliedSort.value, appliedProj.value, [...offsets.value, offsets.value.at(-1)! + n])
}

function stop() {
  cancel?.()
}

function openInsert() {
  invalidateEdit()
  editor.mode = 'insert'
  editor.filter = ''
  editor.doc = '{\n  \n}'
  editor.open = true
}

async function openEdit(d: { json: string; cut?: boolean }) {
  if (d.cut) {
    ElMessage.warning('预览已截断，暂不支持原地编辑')
    return
  }
  const idFilter = extractIdObject(d.json)
  if (!idFilter) {
    ElMessage.warning('无法从该文档中解析 _id，暂不支持原地编辑')
    return
  }
  let fullJson = d.json
  if (appliedProj.value.trim()) {
    if (editLoading.value) return
    const seq = ++editSeq
    editLoading.value = true
    try {
      const res = await dbCall<MongoResult>(props.conn, 'mongo-find', props.db, {
        table: props.collection,
        mongo: { filter: idFilter, limit: 1 },
      })
      if (disposed || seq !== editSeq) return
      const full = res.documents?.[0]
      if (!full) {
        ElMessage.warning('未找到该文档，可能已被删除')
        return
      }
      if (full.cut) {
        ElMessage.warning('完整文档过大被截断，暂不支持在投影视图下原地替换编辑')
        return
      }
      fullJson = full.json
    } catch (err) {
      if (!disposed && seq === editSeq) ElMessage.error((err as Error).message)
      return
    } finally {
      if (!disposed && seq === editSeq) editLoading.value = false
    }
  }
  if (disposed) return
  editor.mode = 'replace'
  editor.filter = idFilter
  editor.doc = fullJson
  editor.open = true
}

async function saveDoc() {
  editor.busy = true
  try {
    if (editor.mode === 'insert') {
      await dbCall<MongoWriteResult>(props.conn, 'mongo-write', props.db, {
        table: props.collection,
        mongoWrite: { op: 'insert', document: editor.doc },
      })
      ElMessage.success('已插入文档')
    } else {
      const res = await dbCall<MongoWriteResult>(props.conn, 'mongo-write', props.db, {
        table: props.collection,
        mongoWrite: { op: 'replace', filter: editor.filter, document: editor.doc },
      })
      if ((res?.matched ?? 0) === 0) {
        ElMessage.error('未找到要更新的文档（可能已被删除或 _id 已变更），编辑内容已保留')
        return
      }
      ElMessage.success('已更新文档')
    }
    editor.open = false
    await load(appliedFilter.value, appliedSort.value, appliedProj.value, offsets.value, true)
  } catch (err) {
    ElMessage.error((err as Error).message)
  } finally {
    editor.busy = false
  }
}

async function deleteDoc(d: { json: string; cut?: boolean }) {
  if (busy.value || editLoading.value) return
  if (d.cut) {
    ElMessage.warning('预览已截断，无法安全解析 _id 删除')
    return
  }
  const idFilter = extractIdObject(d.json)
  if (!idFilter) {
    ElMessage.warning('无法解析文档 _id')
    return
  }
  try {
    await ElMessageBox.confirm(`确定删除文档 ${idFilter}？删除后无法撤销。`, '删除文档', {
      type: 'warning',
      confirmButtonText: '删除',
      confirmButtonClass: 'el-button--danger',
    })
  } catch {
    return
  }
  try {
    const res = await dbCall<MongoWriteResult>(props.conn, 'mongo-write', props.db, {
      table: props.collection,
      mongoWrite: { op: 'delete', filter: idFilter },
    })
    if ((res?.deleted ?? 0) === 0) {
      ElMessage.warning('未找到要删除的文档（可能已被其他操作删除）')
    } else {
      ElMessage.success('已删除文档')
    }
    await load(appliedFilter.value, appliedSort.value, appliedProj.value, offsets.value, true)
  } catch (err) {
    ElMessage.error((err as Error).message)
  }
}

async function copyDoc(rawJson: string) {
  try {
    await navigator.clipboard.writeText(rawJson)
    ElMessage.success('已复制 JSON')
  } catch {
    ElMessage.error('复制失败')
  }
}

async function loadIndexes() {
  idxLoading.value = true
  idxError.value = ''
  try {
    const r = await dbCall<{ indexes: MongoIndexInfo[] }>(props.conn, 'mongo-indexes', props.db, { table: props.collection })
    indexes.value = r.indexes ?? []
  } catch (err) {
    idxError.value = (err as Error).message
  } finally {
    idxLoading.value = false
  }
}

async function createIndex() {
  idxDialog.busy = true
  try {
    await dbCall<MongoWriteResult>(props.conn, 'mongo-write', props.db, {
      table: props.collection,
      mongoWrite: {
        op: 'create-index',
        indexKeys: idxDialog.keys,
        indexName: idxDialog.name.trim() || undefined,
        unique: idxDialog.unique,
      },
    })
    ElMessage.success('已创建索引')
    idxDialog.open = false
    await loadIndexes()
  } catch (err) {
    ElMessage.error((err as Error).message)
  } finally {
    idxDialog.busy = false
  }
}

async function dropIndex(name: string) {
  try {
    await ElMessageBox.confirm(`确定删除索引「${name}」？`, '删除索引', { type: 'warning', confirmButtonText: '删除' })
  } catch {
    return
  }
  try {
    await dbCall<MongoWriteResult>(props.conn, 'mongo-write', props.db, {
      table: props.collection,
      mongoWrite: { op: 'drop-index', indexName: name },
    })
    ElMessage.success(`已删除索引 ${name}`)
    await loadIndexes()
  } catch (err) {
    ElMessage.error((err as Error).message)
  }
}

function switchTab(nextTab: 'docs' | 'indexes') {
  invalidateEdit()
  tab.value = nextTab
  if (nextTab === 'indexes' && !indexes.value.length) void loadIndexes()
}

async function exportJSON() {
  const currentFilter = appliedFilter.value
  const name = props.collection.replace(/[<>:"/\\|?*]/g, '_')
  const out = await pickSaveFile('导出 MongoDB 文档', `${name}.json`, 'Extended JSON', ['json'])
  if (!out) return
  startTask(`导出 ${props.db} / ${props.collection}`, ['db', 'mongo-export', props.conn.id, props.db], (t) => {
    if (t.status === 'ok') {
      ElMessage.success({ message: `已导出到 ${out}`, duration: 4000 })
      void reveal(out)
    }
  }, { FERRY_DB_REQ: JSON.stringify({ table: props.collection, mongo: { filter: currentFilter }, out }) })
}

watch(() => [props.conn.id, props.db, props.collection], () => {
  invalidateEdit()
  editor.open = false
})

onMounted(() => void load())
onBeforeUnmount(() => {
  disposed = true
  invalidateEdit()
  cancel?.()
})
defineExpose({ reload: () => (tab.value === 'indexes' ? loadIndexes() : load()) })
</script>

<template>
  <div class="documents">
    <div class="top-bar">
      <el-radio-group :model-value="tab" size="small" @update:model-value="(v: string | number | boolean | undefined) => switchTab(v as 'docs' | 'indexes')">
        <el-radio-button value="docs">文档</el-radio-button>
        <el-radio-button value="indexes">索引</el-radio-button>
      </el-radio-group>
      <template v-if="tab === 'docs'">
        <el-button size="small" type="primary" :icon="Search" :loading="busy" @click="runQuery">查询</el-button>
        <el-button v-if="busy" size="small" type="danger" @click="stop">停止</el-button>
        <el-button size="small" :icon="Plus" :disabled="ro || busy || editLoading" @click="openInsert">新建文档</el-button>
        <el-select v-model="pageSize" size="small" style="width: 96px" @change="runQuery">
          <el-option :value="25" label="25 条/页" />
          <el-option :value="50" label="50 条/页" />
          <el-option :value="100" label="100 条/页" />
        </el-select>
        <el-button size="small" :disabled="busy || !result" @click="exportJSON">导出匹配文档</el-button>
      </template>
      <template v-else>
        <el-button size="small" :icon="Refresh" :loading="idxLoading" @click="loadIndexes">刷新</el-button>
        <el-button size="small" type="primary" :icon="Plus" :disabled="ro" @click="idxDialog.open = true">新建索引</el-button>
      </template>
      <span style="flex: 1" />
      <el-tag v-if="ro" size="small" type="info">只读</el-tag>
    </div>

    <template v-if="tab === 'docs'">
      <div class="query-grid">
        <el-input v-model="draftFilter" size="small" clearable placeholder='Filter，例如 {"status": "active"}' @keyup.enter="runQuery">
          <template #prepend>Filter</template>
        </el-input>
        <el-input v-model="draftSort" size="small" clearable placeholder='Sort，例如 {"_id": -1}' @keyup.enter="runQuery">
          <template #prepend>Sort</template>
        </el-input>
        <el-input v-model="draftProj" size="small" clearable placeholder='Projection，例如 {"name": 1}' @keyup.enter="runQuery">
          <template #prepend>Projection</template>
        </el-input>
      </div>
      <el-alert v-if="error" type="error" :closable="false" :title="error" class="err" />
      <div v-loading="busy" class="content">
        <el-empty v-if="result && !result.documents.length" description="没有匹配的文档" :image-size="60" />
        <article v-for="(d, i) in result?.documents" :key="i" class="doc">
          <header class="doc-head" @click="collapsed[i] = !collapsed[i]">
            <span class="doc-idx mono">#{{ (offsets.at(-1) ?? 0) + i + 1 }}</span>
            <span class="doc-sum mono">{{ docSummary(d.json) }}</span>
            <span style="flex: 1" />
            <el-button link size="small" :icon="CopyDocument" @click.stop="copyDoc(d.json)">复制</el-button>
            <el-button v-if="!ro && !d.cut" link size="small" :icon="EditPen" :disabled="busy || editLoading" @click.stop="openEdit(d)">编辑</el-button>
            <el-button v-if="!ro && !d.cut" link size="small" type="danger" :icon="Delete" :disabled="busy || editLoading" @click.stop="deleteDoc(d)">删除</el-button>
          </header>
          <pre v-if="!collapsed[i]">{{ d.json }}</pre>
          <span v-if="d.cut" class="cut">预览已截断，完整内容请导出查看。</span>
        </article>
      </div>
      <div v-if="result" class="paging">
        <el-button size="small" :disabled="busy || offsets.length <= 1" @click="load(appliedFilter, appliedSort, appliedProj, offsets.slice(0, -1))">上一页</el-button>
        <span>第 {{ offsets.length }} 页 · {{ result.documents.length }} 个文档</span>
        <el-button size="small" :disabled="busy || !result.more" @click="next">下一页</el-button>
      </div>
    </template>

    <div v-else v-loading="idxLoading" class="content">
      <el-alert v-if="idxError" type="error" :closable="false" :title="idxError" class="err" />
      <el-table :data="indexes" size="small" border>
        <el-table-column prop="name" label="索引名" min-width="160" />
        <el-table-column prop="keys" label="键定义" min-width="220">
          <template #default="{ row }"><span class="mono">{{ row.keys }}</span></template>
        </el-table-column>
        <el-table-column label="属性" width="150">
          <template #default="{ row }">
            <el-tag v-if="row.unique" size="small" type="warning">UNIQUE</el-tag>
            <el-tag v-if="row.sparse" size="small" type="info">SPARSE</el-tag>
            <el-tag v-if="row.ttl !== undefined" size="small">TTL {{ row.ttl }}s</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="操作" width="84">
          <template #default="{ row }">
            <el-button v-if="row.name !== '_id_'" link size="small" type="danger" :disabled="ro" @click="dropIndex(row.name)">删除</el-button>
          </template>
        </el-table-column>
      </el-table>
    </div>

    <el-dialog v-model="editor.open" :title="editor.mode === 'insert' ? '新建文档' : '编辑文档'" width="min(680px, 92vw)" append-to-body :close-on-click-modal="false">
      <p v-if="editor.mode === 'replace'" class="muted small mono" style="margin: 0 0 8px">定位条件：{{ editor.filter }}</p>
      <el-input v-model="editor.doc" type="textarea" :rows="14" class="mono-input" placeholder='Extended JSON 对象，例如 {"name": "ferry", "enabled": true}' />
      <template #footer>
        <el-button @click="editor.open = false">取消</el-button>
        <el-button type="primary" :loading="editor.busy" @click="saveDoc">保存</el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="idxDialog.open" title="新建索引" width="460px" append-to-body :close-on-click-modal="false">
      <el-form label-width="84px" size="small">
        <el-form-item label="索引键">
          <el-input v-model="idxDialog.keys" class="mono" placeholder='例如 {"email": 1}' />
        </el-form-item>
        <el-form-item label="索引名">
          <el-input v-model="idxDialog.name" placeholder="留空自动生成" />
        </el-form-item>
        <el-form-item label="唯一索引">
          <el-checkbox v-model="idxDialog.unique">要求值唯一（unique）</el-checkbox>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="idxDialog.open = false">取消</el-button>
        <el-button type="primary" :loading="idxDialog.busy" @click="createIndex">创建</el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
.documents { height: 100%; display: flex; flex-direction: column; min-height: 0; }
.top-bar { display: flex; align-items: center; gap: 8px; padding: 8px 12px; flex-wrap: wrap; border-bottom: 1px solid var(--el-border-color-lighter); }
.top-bar :deep(.el-button + .el-button) { margin-left: 0; }
.query-grid { display: grid; grid-template-columns: 2fr 1fr 1fr; gap: 8px; padding: 8px 12px; }
.query-grid :deep(.el-input__inner), .mono-input :deep(.el-textarea__inner), pre { font-family: 'Cascadia Mono', Consolas, monospace; font-size: 12px; }
.err { margin: 0 12px 8px; width: auto; }
.content { flex: 1; min-height: 0; overflow: auto; padding: 0 12px 10px; }
.doc { border: 1px solid var(--el-border-color-lighter); border-radius: 6px; margin-bottom: 8px; background: var(--el-fill-color-lighter); overflow: hidden; }
.doc-head { display: flex; align-items: center; gap: 8px; padding: 5px 10px; background: var(--el-fill-color-light); border-bottom: 1px solid var(--el-border-color-extra-light); cursor: pointer; font-size: 12px; }
.doc-idx { color: var(--el-text-color-secondary); flex-shrink: 0; }
.doc-sum { color: var(--el-text-color-regular); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
pre { margin: 0; padding: 10px 12px; white-space: pre-wrap; overflow-wrap: anywhere; line-height: 1.5; }
.cut, .paging { color: var(--el-text-color-secondary); font-size: 12px; }
.cut { display: block; padding: 0 12px 8px; }
.paging { display: flex; align-items: center; gap: 8px; padding: 8px 12px; border-top: 1px solid var(--el-border-color-lighter); }
.paging :deep(.el-button + .el-button) { margin-left: 0; }
</style>

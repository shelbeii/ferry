<script setup lang="ts">
// 选文件、预览、对列。只有当前表和当前解析设置对应的预览可以提交。
import { computed, ref, shallowRef, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Document } from '@element-plus/icons-vue'
import { dbRun, type DbConn, type DbTableInfo } from '../../db'
import { readCall, useReadRequests } from '../../readRequests'
import { pickFile } from '../../platform'
import { startTask } from '../../state'

const props = defineProps<{ target: { conn: DbConn; db: string; schema?: string; table: string } | null }>()
const emit = defineEmits<{ close: []; done: [] }>()

const open = ref(!!props.target)
const shownTarget = shallowRef(props.target)
watch(() => props.target, (t) => {
  open.value = !!t
  if (t) shownTarget.value = t
}, { flush: 'sync' })
const destination = computed(() => {
  const t = props.target
  return t && { ...t, id: t.conn.id }
})
const file = ref('')
const delimiter = ref('auto')
const encoding = ref('auto')
const val = (v: string) => (v === 'auto' ? '' : v) // 自动 = 不传
const delimName: Record<string, string> = { ',': '逗号', '\t': '制表符', ';': '分号', '|': '竖线' }
const header = ref(true)
const emptyNull = ref(true)
const nullMarker = ref(false)
const conflict = ref<'fail' | 'skip' | 'replace'>('fail')
const truncate = ref(false)
const batchCommit = ref(false)
interface CsvPreview { previewId: string; delimiter: string; encoding: string; rows: string[][]; size: number }
const request = computed(() => file.value && destination.value
  ? { file: file.value, delimiter: val(delimiter.value), encoding: val(encoding.value) }
  : null)
const preview = shallowRef<CsvPreview | null>(null)
const columns = ref<string[]>([]) // 表里能导入的列（去掉计算列）
const mapping = ref<string[]>([]) // 文件第 i 列 → 表的列；'' = 不导
const error = ref('')
const loadingTable = ref(false)
const reads = useReadRequests()
const loading = computed(() => !!reads.loading.value.csv)
let picker = 0

watch(destination, async (t, _, onCleanup) => {
  file.value = ''
  error.value = ''
  columns.value = []
  loadingTable.value = !!t
  conflict.value = 'fail'
  truncate.value = false
  batchCommit.value = false
  nullMarker.value = false
  emptyNull.value = true
  if (!t) return
  const info = dbRun<DbTableInfo>(t.conn, 'table', t.db, { schema: t.schema, table: t.table })
  onCleanup(() => {
    picker++
    if (loadingTable.value) info.cancel()
  })
  try {
    const result = await info.done
    if (destination.value !== t) return
    columns.value = result.columns.filter((c) => !c.generated).map((c) => c.name)
    if (!columns.value.length) error.value = '这张表没有可以导入的列'
  } catch (e) {
    if (destination.value === t) error.value = (e as Error).message
  } finally {
    if (destination.value === t) loadingTable.value = false
  }
}, { immediate: true, flush: 'sync' })

const width = computed(() => Math.max(0, ...(preview.value?.rows ?? []).map((r) => r.length)))
const body = computed(() => (preview.value?.rows ?? []).slice(header.value ? 1 : 0, 11))
const picked = computed(() => mapping.value.slice(0, width.value).filter(Boolean))
const dup = computed(() => picked.value.find((c, i) => picked.value.indexOf(c) !== i) ?? '')

async function choose() {
  if (!columns.value.length) return
  const current = ++picker
  const f = await pickFile('选择 CSV 文件', 'CSV 文件', ['csv', 'tsv', 'txt'])
  if (!f || current !== picker) return
  file.value = '' // 重新选择同一路径也必须重新预览
  delimiter.value = 'auto'
  encoding.value = 'auto'
  file.value = f
}

// 同步撤销旧映射，取消后即使旧进程仍有回包，也不能修改新预览或错误。
watch(request, async (csv, _, onCleanup) => {
  preview.value = null
  mapping.value = []
  if (!csv) return
  error.value = ''
  onCleanup(() => reads.cancel('csv'))
  try {
    const p = await reads.run('csv', signal => readCall<CsvPreview>(['db', 'csv-preview'], signal, {
      FERRY_DB_REQ: JSON.stringify({ csv }),
    }))
    if (request.value !== csv) return
    if (!p.previewId) throw new Error('缺少 CSV 预览标识，请更新 Ferry 后重新预览')
    preview.value = p
    autoMap()
  } catch (e) {
    if (request.value === csv) error.value = (e as Error).message
  }
}, { flush: 'sync' })

function autoMap() {
  const first = preview.value?.rows[0] ?? []
  const lower = new Map(columns.value.map((c) => [c.toLowerCase(), c]))
  const byName = first.map((h) => lower.get(h.trim().toLowerCase()) ?? '')
  // 表头能对上一半以上的列：当作有表头、按名字对；否则按顺序对
  if (byName.filter(Boolean).length >= Math.max(1, Math.ceil(first.length / 2))) {
    header.value = true
    mapping.value = Array.from({ length: width.value }, (_, i) => byName[i] ?? '')
  } else {
    header.value = false
    mapping.value = Array.from({ length: width.value }, (_, i) => columns.value[i] ?? '')
  }
}

async function run() {
  const t = destination.value
  const p = preview.value
  if (!t || !request.value || !p || loading.value) return
  if (!picked.value.length) return void (error.value = '至少选一列要导入的')
  if (picked.value.some(c => !columns.value.includes(c))) return void (error.value = '请重新核对目标列')
  if (dup.value) return void (error.value = `列 ${dup.value} 选了两次`)
  const csv = {
    file: request.value.file,
    previewId: p.previewId,
    delimiter: p.delimiter,
    encoding: p.encoding,
    header: header.value,
    schema: t.schema,
    table: t.table,
    columns: Array.from({ length: width.value }, (_, i) => mapping.value[i] ?? ''),
    emptyNull: !nullMarker.value && emptyNull.value,
    nullMarker: nullMarker.value,
    conflict: conflict.value,
    truncate: truncate.value,
    batchCommit: batchCommit.value,
  }
  if (csv.truncate) {
    try {
      await ElMessageBox.confirm(`将清空 ${t.db} / ${t.table}。${csv.batchCommit ? '首批提交后，后续批次失败或取消都无法恢复原表内容。' : '请确认已备份原数据。'}`, '确认清空并导入', { type: 'warning' })
    } catch { return }
    if (preview.value !== p || destination.value !== t) return
  }
  startTask(`导入 CSV 到 ${t.conn.name} / ${t.db} / ${t.table}`, ['db', 'import-csv', t.id, t.db], (task) => {
    if (task.status === 'ok') {
      const r = task.data as { rows?: number; readRows?: number; skipped?: number; mixed?: boolean; unknown?: boolean }
      const message = r?.unknown ? `已读取 ${r.readRows ?? 0} 行，数据库未返回可靠写入数`
        : r?.mixed ? `处理 ${r.readRows ?? 0} 行，新增与覆盖数量无法分开统计` : `新增 ${r?.rows ?? 0} 行，跳过 ${r?.skipped ?? 0} 行`
      ElMessage.success({ message, duration: 4000 })
      emit('done')
    }
  }, { FERRY_DB_REQ: JSON.stringify({ csv }) })
  open.value = false
}
</script>

<template>
  <el-dialog v-model="open" :title="shownTarget ? `导入 CSV 到 ${shownTarget.table}` : ''" width="780px" append-to-body :close-on-click-modal="false" @closed="!open && (shownTarget = null, emit('close'))">
    <template v-if="shownTarget">
      <div class="row">
        <el-button :icon="Document" :loading="loadingTable" :disabled="!columns.length" @click="choose">选择文件</el-button>
        <span class="file mono" :title="file">{{ file || (loadingTable ? '正在读取目标列…' : '还没选文件') }}</span>
      </div>
      <div v-if="file" class="row opts">
        <span>分隔符</span>
        <el-select v-model="delimiter" size="small" class="sel">
          <el-option value="auto" :label="preview ? `自动（${delimName[preview.delimiter] ?? preview.delimiter}）` : '自动'" />
          <el-option value="," label="逗号 ," />
          <el-option value="\t" label="制表符" />
          <el-option value=";" label="分号 ;" />
          <el-option value="|" label="竖线 |" />
        </el-select>
        <span>编码</span>
        <el-select v-model="encoding" size="small" class="sel">
          <el-option value="auto" :label="preview ? `自动（${preview.encoding === 'gbk' ? 'GBK' : 'UTF-8'}）` : '自动'" />
          <el-option value="utf-8" label="UTF-8" />
          <el-option value="gbk" label="GBK（Excel 中文版另存的）" />
        </el-select>
        <el-checkbox v-if="preview" v-model="header">第一行是列名</el-checkbox>
        <el-checkbox :disabled="nullMarker" v-model="emptyNull">空的格子写 NULL</el-checkbox>
        <el-checkbox v-model="nullMarker">用 \N 表示 NULL，保留空串，开头的反斜杠需双写</el-checkbox>
      </div>
      <div v-if="preview" class="row opts">
        <span>主键/唯一键冲突</span>
        <el-select v-model="conflict" size="small" class="sel">
          <el-option value="fail" label="报错并回滚（默认）" />
          <el-option value="skip" label="跳过冲突行" />
          <el-option value="replace" label="覆盖冲突行" />
        </el-select>
        <el-checkbox v-model="truncate">导入前清空表</el-checkbox>
        <el-checkbox v-model="batchCommit">分批提交（每 5000 行）</el-checkbox>
      </div>
      <div v-if="preview" class="grid">
        <table>
          <thead>
            <tr>
              <th v-for="i in width" :key="i">
                <el-select v-model="mapping[i - 1]" size="small" placeholder="不导入" clearable class="map" :class="{ off: !mapping[i - 1] }">
                  <el-option v-for="c in columns" :key="c" :value="c" :label="c" />
                </el-select>
                <div v-if="header" class="muted small head">{{ preview.rows[0]?.[i - 1] }}</div>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(r, k) in body" :key="k">
              <td v-for="i in width" :key="i" :class="{ off: !mapping[i - 1] }">{{ r[i - 1] ?? '' }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-if="preview" class="muted small">
        上面是文件的前几行；每一列上面选导进表的哪一列（不选 = 不导入）。默认走高速通道（MySQL LOAD DATA / PG COPY）并在单事务内回滚；开启「分批提交」适合超大 CSV。
      </p>
      <el-alert v-if="error" type="error" :closable="false" :title="error" class="msg" />
    </template>
    <template #footer>
      <el-button @click="open = false">取消</el-button>
      <el-button type="primary" :disabled="!preview || !picked.length" :loading="loading" @click="run">导入</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.row {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.opts {
  margin-top: 12px;
  font-size: 13px;
}
.sel {
  width: 190px;
}
.file {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-secondary);
}
.grid {
  margin: 12px 0 6px;
  max-height: 340px;
  overflow: auto;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
}
table {
  border-collapse: collapse;
  font-size: 12.5px;
}
th,
td {
  border-bottom: 1px solid var(--el-border-color-lighter);
  border-right: 1px solid var(--el-border-color-lighter);
  padding: 4px 8px;
  text-align: left;
  white-space: nowrap;
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
}
th {
  position: sticky;
  top: 0;
  background: var(--el-bg-color);
  min-width: 140px;
  vertical-align: top;
}
.map {
  width: 100%;
}
.head {
  margin-top: 4px;
}
td.off {
  color: var(--el-text-color-placeholder);
}
.msg {
  margin-top: 8px;
}
</style>

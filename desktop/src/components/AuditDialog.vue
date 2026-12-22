<script setup lang="ts">
import LoadingBlock from './LoadingBlock.vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElMessage, ElPagination, type TableInstance } from 'element-plus'
import 'element-plus/es/components/pagination/style/css'
import { Download } from '@element-plus/icons-vue'
import { AUDIT_GROUPS, auditKindText, time, type AuditEntry } from '../ferry'
import { auditArgs, auditExportArgs, type AuditPage, type AuditSnapshot } from '../auditSnapshot'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { pickSaveFile, reveal } from '../platform'
import { PAGE_SIZES, usePager } from '../pager'
import { useCascade } from '../cascade'

const props = defineProps<{ config: string; target: string }>()
const emit = defineEmits<{ close: [] }>()

const visible = ref(true)
const loading = ref(true)
const error = ref('')
const rows = ref<AuditEntry[]>([])
const knownActors = ref<string[]>([])
const reads = useReadRequests()

// 服务器上的：团队里每个人在这台服务器上做的（服务器上的 Ferry 组件记的）；这台电脑上的：只有自己做的，连不上服务器时也能看
const where = ref<'server' | 'local'>('server')
const range = ref('7d')
const ranges = [
  { value: '24h', label: '最近 24 小时' },
  { value: '7d', label: '最近 7 天' },
  { value: '30d', label: '最近 30 天' },
  { value: '', label: '全部' },
]
const who = ref('')
const kind = ref('')
const query = ref('')
let queryTimer: ReturnType<typeof setTimeout> | undefined

const snapshot = ref<AuditSnapshot>()
const exporting = ref(false)
let request = 0

async function load(more = false) {
  const prev = more ? snapshot.value : undefined
  if (more && (!prev?.next || loading.value)) return
  if (queryTimer) clearTimeout(queryTimer)
  const seq = ++request
  reads.cancel('audit')
  loading.value = true
  error.value = ''
  if (!prev) {
    snapshot.value = undefined
    rows.value = []
    page.value = 1
  }
  try {
    const base = prev?.args ?? auditArgs({
      config: props.config, target: props.target, range: range.value, who: who.value,
      kind: kind.value, query: query.value, where: where.value,
    })
    const cmd = [...base, '--limit', '500']
    if (prev?.next) cmd.push('--cursor', prev.next)
    if (!prev && where.value === 'local') cmd.push('--audit-preview')
    const data = await reads.run('audit', (s, control) => readCall<AuditPage>(cmd, s, {}, line => {
      control.onLine(line)
      if (!s.aborted && seq === request && loading.value && !prev && where.value === 'local' && line.kind === 'audit-preview' && Array.isArray(line.data)) {
        rows.value = line.data
      }
    }))
    if (seq !== request) return
    if (!data?.start || (prev && prev.start !== data.start)) throw Error('审计快照已失效，请刷新')
    snapshot.value = { args: base, start: data.start, next: data.next, total: data.total }
    if (!prev) rows.value = []
    const before = rows.value.length
    rows.value.push(...data.items)
    if (prev) page.value = Math.floor(before / pageSize.value) + 1
    const nextActors = new Set(knownActors.value)
    for (const r of data.items) if (r.actor) nextActors.add(r.actor)
    knownActors.value = [...nextActors].sort()
  } catch (e) {
    if (seq !== request) return
    if (!prev) rows.value = []
    if (e instanceof ReadCanceled) return
    snapshot.value = undefined
    error.value = (e as Error).message
  } finally {
    if (seq === request) loading.value = false
  }
}
onMounted(() => void load())
onBeforeUnmount(() => {
  request++
  if (queryTimer) clearTimeout(queryTimer)
})
watch([where, range, () => props.config, () => props.target], () => {
  knownActors.value = []
  who.value = ''
  void load()
})
watch([who, kind], () => void load())
watch(query, () => {
  request++
  reads.cancel('audit')
  snapshot.value = undefined
  rows.value = []
  loading.value = true
  if (queryTimer) clearTimeout(queryTimer)
  queryTimer = setTimeout(() => void load(), 260)
})

const actors = computed(() => knownActors.value)
const table = ref<TableInstance>()
const bodyEl = ref<HTMLElement>()
const { page, pageSize, total, paged } = usePager(rows, [], table)
const cascade = useCascade(bodyEl, '.el-table__body tbody > tr.el-table__row')
watch(
  [loading, page, pageSize],
  ([isLoading]) => {
    if (!isLoading && !error.value && paged.value.length > 0) cascade.play()
  },
  { flush: 'post' },
)

async function exportCsv(all: boolean) {
  const current = snapshot.value
  if (!current || loading.value || exporting.value) return
  const n = rows.value.length
  exporting.value = true
  try {
    const out = await pickSaveFile('导出审计记录', `审计记录-${props.target}.csv`, 'CSV 表格', ['csv'])
    if (!out || snapshot.value !== current) return
    const cmd = auditExportArgs(current, out, n, all)
    const r = await reads.run('audit-export', (signal, control) => readCall<{ path: string; count: number }>(cmd, signal, {}, control.onLine))
    ElMessage.success({ message: `已导出 ${r.count} 条到 ${r.path}`, duration: 4000 })
    void reveal(r.path)
  } catch (e) {
    if (!(e instanceof ReadCanceled)) ElMessage.error((e as Error).message)
  } finally {
    exporting.value = false
  }
}
</script>

<template>
  <el-dialog v-model="visible" :title="`审计记录（${target}）`" width="1080px" append-to-body @closed="emit('close')">
    <div ref="bodyEl" class="audit">
      <div class="filters">
        <el-radio-group v-model="where" size="small">
          <el-radio-button value="server">服务器上（团队）</el-radio-button>
          <el-radio-button value="local">这台电脑上</el-radio-button>
        </el-radio-group>
        <el-select v-model="range" size="small" style="width: 130px" aria-label="时间范围">
          <el-option v-for="r in ranges" :key="r.value" :label="r.label" :value="r.value" />
        </el-select>
        <el-select v-model="who" size="small" clearable placeholder="全部操作人" style="width: 210px" aria-label="操作人">
          <el-option v-for="a in actors" :key="a" :label="a" :value="a" />
        </el-select>
        <el-select v-model="kind" size="small" clearable filterable placeholder="全部操作" style="width: 170px" aria-label="操作类型">
          <el-option-group v-for="g in AUDIT_GROUPS" :key="g.label" :label="g.label">
            <el-option :label="`${g.label}：全部`" :value="`group:${g.label}`" />
            <el-option v-for="(text, k) in g.kinds" :key="k" :label="text" :value="k" />
          </el-option-group>
        </el-select>
        <el-input v-model="query" size="small" clearable placeholder="搜索路径、SQL、软件……" style="width: 200px" aria-label="搜索" />
        <span class="spacer" />
        <el-button size="small" :disabled="loading || exporting" @click="load()">刷新</el-button>
        <el-button size="small" :icon="Download" :disabled="!snapshot || loading || exporting || !rows.length" @click="exportCsv(false)">导出已加载 {{ rows.length }} 条</el-button>
        <el-button size="small" :icon="Download" :disabled="!snapshot || loading || exporting || !rows.length" @click="exportCsv(true)">导出全部匹配记录</el-button>
      </div>
      <p class="muted small note">
        <template v-if="where === 'server'">记在服务器上（{{ target }} 的 Ferry 组件目录下的 audit.jsonl，同时写进系统日志 <code>journalctl -t ferry-audit</code>），团队里每个人的改动都在这里。</template>
        <template v-else>记在这台电脑上，只有在这台电脑上做的。</template>
        终端记录开关，文件记录路径和大小。新版 SQL 写入审计记录语句摘要和执行结果。
        <span v-if="snapshot">已加载 {{ rows.length }} / {{ snapshot.total }} 条。刷新可查看新增记录。</span>
        <span v-else-if="loading && rows.length">最近追加记录预览，正在核对时间顺序并统计全部匹配记录…</span>
        <el-button v-if="snapshot?.next" link type="primary" :disabled="loading || exporting" @click="load(true)">加载更多</el-button>
      </p>
      <el-alert v-if="error" type="error" :title="error" :closable="false" show-icon>
        <el-button link type="primary" @click="load()">重新读取</el-button>
        <el-button v-if="where === 'server'" link type="primary" @click="where = 'local'">看这台电脑上记的</el-button>
      </el-alert>
      <LoadingBlock v-if="loading && !rows.length" :text="where === 'server' ? `正在连接 ${target}，读取审计记录…` : '正在读取…'" :rows="10" min-height="56vh" />
      <el-table v-else-if="!error" ref="table" :data="paged" size="small" border height="52vh" empty-text="这段时间没有记录">
        <el-table-column type="expand" width="36">
          <template #default="{ row }">
            <div class="detail">
              <div v-if="row.detail" class="line"><span>细节</span><pre>{{ row.detail }}</pre></div>
              <div v-if="row.error" class="line"><span>失败原因</span>{{ row.error }}</div>
              <div class="line"><span>项目 / 服务器</span>{{ row.project || '—' }} / {{ row.target || target }}<template v-if="row.host">（{{ row.host }}）</template></div>
              <div v-if="row.session" class="line"><span>会话</span><code>{{ row.session }}</code></div>
              <div v-if="row.identity" class="line"><span>操作身份</span>{{ row.identity }}</div>
              <div v-if="row.source" class="line"><span>记录来源</span>{{ row.source }}</div>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="时间" width="160">
          <template #default="{ row }">{{ time(row.time) }}</template>
        </el-table-column>
        <el-table-column prop="actor" label="操作人" width="200" show-overflow-tooltip />
        <el-table-column label="做了什么" width="120">
          <template #default="{ row }">{{ auditKindText(row.kind) }}</template>
        </el-table-column>
        <el-table-column label="结果" width="70">
          <template #default="{ row }">
            <el-tag :type="row.result === 'failed' ? 'danger' : 'success'" size="small">{{ row.result === 'failed' ? '失败' : '成功' }}</el-tag>
          </template>
        </el-table-column>
        <el-table-column label="对象" min-width="220" show-overflow-tooltip>
          <template #default="{ row }"><span class="mono">{{ row.object || '—' }}</span></template>
        </el-table-column>
        <el-table-column label="细节" min-width="200" show-overflow-tooltip>
          <template #default="{ row }"><span class="mono">{{ row.detail || '' }}</span></template>
        </el-table-column>
      </el-table>
      <el-pagination
        v-if="!loading && !error && total > PAGE_SIZES[0]"
        v-model:current-page="page"
        v-model:page-size="pageSize"
        :page-sizes="PAGE_SIZES"
        :total="total"
        size="small"
        background
        layout="total, sizes, prev, pager, next"
        class="pager"
      />
    </div>
  </el-dialog>
</template>

<style scoped>
.filters {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.pager {
  justify-content: flex-end;
  margin-top: 10px;
}
.spacer {
  flex: 1;
}
.note {
  margin: 8px 0;
  line-height: 1.6;
}
.detail {
  padding: 4px 24px 12px;
  font-size: 12px;
}
.detail .line {
  display: flex;
  gap: 18px;
  overflow-wrap: anywhere;
  margin: 4px 0;
}
.detail .line > span {
  min-width: 84px;
  flex: none;
  color: var(--el-text-color-secondary);
}
.detail pre {
  margin: 0;
  white-space: pre-wrap;
  font-family: var(--el-font-family-mono, monospace);
}
.muted {
  color: var(--el-text-color-secondary);
}
.small {
  font-size: 12px;
}
.mono {
  font-family: var(--el-font-family-mono, monospace);
}
</style>

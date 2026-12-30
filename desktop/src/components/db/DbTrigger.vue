<script setup lang="ts">
// 触发器定义编辑器：查看、新建（带时机/事件快捷模板）、修改保存（Ctrl+S）以及 PostgreSQL 启用/禁用。
// MySQL 修改先删旧再建（建不成时 ferry 自动建回原触发器）；PostgreSQL 在同一事务内替换。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Check, Refresh, SwitchButton } from '@element-plus/icons-vue'
import { createSqlEditor, type SqlEditor } from '../../editor/sqlEditor'
import {
  buildTriggerTemplate,
  confirmSql,
  dbCall,
  matchSavedTrigger,
  parseTriggerHead,
  type DbConn,
  type DbResult,
  type DbTrigger,
  type DbTriggerRef,
} from '../../db'

const props = defineProps<{
  conn: DbConn
  db: string
  trigger?: DbTrigger
  table?: string
  schema?: string
  template?: string
}>()
const emit = defineEmits<{
  saved: [tr: DbTrigger | null]
  toggled: [tr: DbTrigger]
}>()

const host = ref<HTMLDivElement>()
let editor: SqlEditor | null = null
const current = ref<DbTrigger | undefined>(props.trigger)
watch(
  () => props.trigger,
  (v) => {
    if (v) current.value = v
  },
)
const loaded = ref(props.template ?? '')
const text = ref(props.template ?? '')
const loading = ref(false)
const saving = ref(false)
const toggling = ref(false)
const error = ref('')
const dirty = computed(() => !current.value || text.value !== loaded.value)
const ro = computed(() => !!props.conn.readOnly)
const isPg = computed(() => props.conn.kind === 'postgres')
const isDark = () => document.documentElement.classList.contains('dark')
let observer: MutationObserver | null = null

// 新建时的快捷模板配置栏
const tplHead = props.template ? parseTriggerHead(props.template, props.conn.kind) : null
const tplName = ref(props.trigger?.name ?? tplHead?.name ?? (props.table ? `trg_${props.table}_before_insert` : 'trg_new'))
const tplTable = ref(props.trigger?.table ?? tplHead?.table ?? props.table ?? '')
const tplTiming = ref<'BEFORE' | 'AFTER' | 'INSTEAD OF'>('BEFORE')
const tplEvent = ref<'INSERT' | 'UPDATE' | 'DELETE'>('INSERT')
const tplOrientation = ref<'ROW' | 'STATEMENT'>('ROW')

const ref0 = (tr: DbTrigger): DbTriggerRef => ({ schema: tr.schema, table: tr.table, name: tr.name })

async function load() {
  if (!current.value) return
  const initial = text.value
  loading.value = true
  error.value = ''
  try {
    const r = await dbCall<{ sql: string }>(props.conn, 'trigger', props.db, { trigger: ref0(current.value) })
    loaded.value = r.sql
    if (text.value !== initial) return
    text.value = r.sql
    editor?.setDoc(r.sql)
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    loading.value = false
  }
}

async function reload() {
  if (dirty.value && current.value) {
    try {
      await ElMessageBox.confirm('改了的内容还没保存，重新读取会丢掉。', '重新读取', {
        type: 'warning',
        confirmButtonText: '重新读取',
        cancelButtonText: '取消',
      })
    } catch {
      return
    }
  }
  await load()
}

async function applyTemplate() {
  if (text.value.trim() && text.value !== loaded.value) {
    try {
      await ElMessageBox.confirm('套用新模板会覆盖编辑器里的当前 SQL，确定吗？', '套用模板', {
        type: 'warning',
        confirmButtonText: '覆盖',
        cancelButtonText: '取消',
      })
    } catch {
      return
    }
  }
  const sql = buildTriggerTemplate(isPg.value ? 'postgres' : 'mysql', {
    name: tplName.value,
    schema: props.schema,
    table: tplTable.value || props.table || 'your_table',
    timing: tplTiming.value,
    event: tplEvent.value,
    orientation: isPg.value ? tplOrientation.value : 'ROW',
  })
  text.value = sql
  editor?.setDoc(sql)
}

async function save() {
  if (ro.value || saving.value) return
  const sql = text.value.trim()
  if (!sql) return
  const head = parseTriggerHead(sql, props.conn.kind)
  if (!head) {
    void ElMessageBox.alert('这里只能写建触发器的语句（CREATE TRIGGER …）。', '没有保存', { type: 'warning' })
    return
  }
  const old = current.value
  const mysql = props.conn.kind === 'mysql'
  const qm = (s: string) => '`' + s.replace(/`/g, '``') + '`'
  const qp = (s: string) => '"' + s.replace(/"/g, '""') + '"'
  let stmts = [sql]
  let note: string | undefined
  if (old) {
    if (mysql) {
      stmts = [`DROP TRIGGER IF EXISTS ${qm(props.db)}.${qm(old.name)}`, sql]
      note = 'MySQL 不能直接修改触发器：先删掉原来的再建。新的建不成时，Ferry 会把原来的建回去。'
    } else {
      const sch = old.schema || props.schema || 'public'
      stmts = [`DROP TRIGGER IF EXISTS ${qp(old.name)} ON ${qp(sch)}.${qp(old.table)}`, sql]
      note = 'PostgreSQL 在同一事务内先删后建替换触发器，新定义出错会自动回滚，原触发器不会丢失。'
    }
  }
  if (!(await confirmSql(props.conn, old ? `保存触发器 ${old.name}` : `新建触发器 ${head.name}`, stmts, { okText: '保存', note, whole: true }))) return
  saving.value = true
  try {
    await dbCall(props.conn, 'trigger-save', props.db, { trigger: old ? ref0(old) : null, sql })
    loaded.value = sql
    ElMessage.success('已保存')
    const targetSchema = head.schema ?? old?.schema ?? props.schema
    const targetTable = head.table ?? old?.table ?? (tplTable.value.trim() || props.table || '')
    const r = await dbCall<{ triggers: DbTrigger[] }>(props.conn, 'triggers', props.db, {
      schema: isPg.value ? targetSchema : undefined,
      table: targetTable || undefined,
    })
    const found = matchSavedTrigger(r.triggers ?? [], {
      kind: props.conn.kind,
      head,
      targetSchema,
      targetTable: targetTable || undefined,
    })
    if (found) current.value = found
    const renamed = !!old && (head.name !== old.name || (!!targetTable && targetTable !== old.table) || (isPg.value && !!targetSchema && targetSchema !== (old.schema || 'public')))
    if (text.value.trim() === sql && (found || !renamed)) await load()
    emit('saved', current.value ?? null)
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有保存', { type: 'error' })
  } finally {
    saving.value = false
  }
}

async function toggleEnabled() {
  if (!isPg.value || !current.value || ro.value || toggling.value) return
  const tr = current.value
  const enable = tr.enabled === false
  const op = enable ? 'enable-trigger' : 'disable-trigger'
  const label = enable ? '启用触发器' : '禁用触发器'
  toggling.value = true
  try {
    const plan = await dbCall<{ sql: string[] }>(props.conn, 'op', props.db, {
      op,
      args: [tr.name, tr.table],
      schema: tr.schema || props.schema,
    })
    if (!(await confirmSql(props.conn, `${label} ${tr.name}`, plan.sql, { okText: enable ? '启用' : '禁用' }))) return
    const r = await dbCall<{ results: DbResult[] }>(props.conn, 'exec', props.db, { stmts: plan.sql })
    const bad = r.results.find((x) => x.error)
    if (bad) {
      void ElMessageBox.alert(bad.error, '没有成功', { type: 'error' })
      return
    }
    current.value = { ...tr, enabled: enable }
    ElMessage.success(enable ? '已启用' : '已禁用')
    emit('toggled', current.value)
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有成功', { type: 'error' })
  } finally {
    toggling.value = false
  }
}

function onKey(e: KeyboardEvent) {
  if ((e.ctrlKey || e.metaKey) && (e.key === 's' || e.key === 'S')) {
    e.preventDefault()
    void save()
  }
}

onMounted(() => {
  editor = createSqlEditor({
    parent: host.value!,
    doc: text.value,
    kind: isPg.value ? 'postgres' : 'mysql',
    dark: isDark(),
    onChange: (t) => (text.value = t),
  })
  observer = new MutationObserver(() => editor?.setDark(isDark()))
  observer.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
  void load()
  editor.focus()
})
onBeforeUnmount(() => {
  observer?.disconnect()
  editor?.view.destroy()
})

defineExpose({ hasChanges: () => text.value !== loaded.value, reload })
</script>

<template>
  <div class="trg" @keydown.capture="onKey">
    <div class="bar">
      <el-button size="small" type="primary" :icon="Check" :loading="saving" :disabled="ro || !dirty" @click="save">保存</el-button>
      <el-button size="small" :icon="Refresh" :disabled="!current" :loading="loading" @click="reload">重新读取</el-button>
      <template v-if="isPg && current">
        <el-tag size="small" :type="current.enabled === false ? 'info' : 'success'">{{ current.enabled === false ? '已禁用' : '已启用' }}</el-tag>
        <el-button size="small" :icon="SwitchButton" :loading="toggling" :disabled="ro" @click="toggleEnabled">
          {{ current.enabled === false ? '启用' : '禁用' }}
        </el-button>
      </template>
      <span class="tip">
        {{ current ? `触发器 ${current.name}（表 ${current.table}）` : '新建触发器：填好触发时机、事件与逻辑后保存' }}
        <template v-if="dirty && current"> · 改了还没保存</template>
      </span>
      <span class="grow" />
      <el-tag v-if="ro" size="small" type="info">只读连接，不能保存</el-tag>
      <span class="tip">Ctrl+S 保存；整段作为一条语句执行，不用写 DELIMITER</span>
    </div>

    <div v-if="!current" class="tpl-bar">
      <span class="tpl-label">快捷模板</span>
      <el-input v-model="tplName" size="small" class="tpl-input" placeholder="触发器名" />
      <el-input v-model="tplTable" size="small" class="tpl-input" placeholder="所属表名" />
      <el-select v-model="tplTiming" size="small" class="tpl-sel">
        <el-option value="BEFORE" label="BEFORE" />
        <el-option value="AFTER" label="AFTER" />
        <el-option v-if="isPg" value="INSTEAD OF" label="INSTEAD OF" />
      </el-select>
      <el-select v-model="tplEvent" size="small" class="tpl-sel">
        <el-option value="INSERT" label="INSERT" />
        <el-option value="UPDATE" label="UPDATE" />
        <el-option value="DELETE" label="DELETE" />
      </el-select>
      <el-select v-if="isPg" v-model="tplOrientation" size="small" class="tpl-sel">
        <el-option value="ROW" label="FOR EACH ROW" />
        <el-option value="STATEMENT" label="FOR EACH STATEMENT" />
      </el-select>
      <el-button size="small" @click="applyTemplate">套用模板</el-button>
    </div>

    <el-alert v-if="error" type="error" :closable="false" :title="error" class="err" />
    <div class="editor"><div ref="host" class="cm" /></div>
  </div>
</template>

<style scoped>
.trg {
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
.bar .el-button + .el-button {
  margin-left: 0;
}
.tpl-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 10px;
  background: var(--el-fill-color-lighter);
  border-bottom: 1px solid var(--el-border-color-lighter);
  flex-wrap: wrap;
}
.tpl-label {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.tpl-input {
  width: 170px;
}
.tpl-sel {
  width: 125px;
}
.tip {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.grow {
  flex: 1;
}
.err {
  margin: 6px 10px 0;
  width: auto;
  white-space: pre-wrap;
}
.editor {
  flex: 1;
  min-height: 0;
  overflow: hidden;
}
.cm {
  height: 100%;
}
</style>

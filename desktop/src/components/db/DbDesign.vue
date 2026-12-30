<script setup lang="ts">
// 设计表：新建表，或改已有的表（列、主键、索引、说明）。保存时由 ferry 算出要执行的语句，给用户看过再执行。
import { computed, onMounted, ref } from 'vue'
import { ElAutocomplete, ElMessage, ElMessageBox } from 'element-plus'
import 'element-plus/es/components/autocomplete/style/css'
import { Plus, Delete, Top, Bottom, Check, Refresh, View, EditPen, SwitchButton } from '@element-plus/icons-vue'
import { FerryError } from '../../ferry'
import { dbCall, confirmSql, type DbConn, type DbDesign, type DbColumnDef, type DbIndexDef, type DbTableInfo, type DbResult, type DbTrigger } from '../../db'

const props = defineProps<{ conn: DbConn; db: string; schema?: string; table?: string }>()
const emit = defineEmits<{
  saved: [name: string, schema?: string]
  openTrigger: [tr: DbTrigger]
  newTrigger: [opts: { table: string; schema?: string }]
  triggersChanged: []
}>()

interface Col extends DbColumnDef { key: number; pk: boolean; generated?: boolean; hasDefault: boolean; defaultText: string }
interface Idx extends DbIndexDef { key: number; kind: 'index' | 'unique' | 'fulltext' }

const mysql = computed(() => props.conn.kind === 'mysql')
const ro = computed(() => !!props.conn.readOnly)
const loading = ref(false)
const saving = ref(false)
const staleAfterPartial = ref(false)
const formDisabled = computed(() => saving.value || staleAfterPartial.value)
const error = ref('')
const tab = ref<'columns' | 'indexes' | 'triggers' | 'options' | 'sql'>('columns')
const name = ref('')
const schemaName = ref(props.schema || (mysql.value ? '' : 'public'))
const comment = ref('')
const engine = ref('')
const charset = ref('')
const collation = ref('')
const cols = ref<Col[]>([])
const pkOrder = ref<number[]>([])
const idxs = ref<Idx[]>([])
const triggers = ref<DbTrigger[]>([])
const triggersLoading = ref(false)
const selectedTrigger = ref('')
const triggerDef = ref('')
const triggerDefLoading = ref(false)
const preview = ref<string[]>([])
const orig = ref<DbTableInfo | null>(null)
let seq = 0
const oldNames: Record<number, string> = {}

const types = computed(() =>
  mysql.value
    ? ['int', 'bigint', 'tinyint', 'smallint', 'int unsigned', 'bigint unsigned', 'decimal(10,2)', 'double', 'float', 'varchar(255)', 'varchar(64)', 'char(32)', 'text', 'mediumtext', 'longtext', 'json', 'datetime', 'timestamp', 'date', 'time', 'year', 'tinyint(1)', 'blob', 'longblob', 'varbinary(255)', "enum('a','b')"]
    : ['integer', 'bigint', 'smallint', 'numeric(10,2)', 'double precision', 'real', 'varchar(255)', 'char(32)', 'text', 'boolean', 'timestamp', 'timestamptz', 'date', 'time', 'interval', 'uuid', 'json', 'jsonb', 'bytea', 'inet', 'integer[]', 'text[]'],
)
function suggestType(q: string, cb: (v: { value: string }[]) => void) {
  const s = q.toLowerCase()
  cb(types.value.filter((t) => !s || t.includes(s)).map((value) => ({ value })))
}

function newCol(): Col {
  return { key: ++seq, name: '', type: mysql.value ? 'varchar(255)' : 'varchar(255)', nullable: true, default: null, pk: false, hasDefault: false, defaultText: '' }
}

let loadSeq = 0

const snapshot = () => JSON.stringify([name.value, schemaName.value, comment.value, engine.value,
  charset.value, collation.value, cols.value, pkOrder.value, idxs.value])
let baseline = snapshot()
const hasChanges = () => baseline !== snapshot()

async function reload() {
  if (saving.value) return
  if (!staleAfterPartial.value && hasChanges()) {
    try {
      await ElMessageBox.confirm('重新读取会丢弃未保存的表设计。', '重新读取', { type: 'warning' })
    } catch {
      return
    }
  }
  await load(true)
}

async function load(force = false): Promise<boolean> {
  const initial = snapshot()
  const reqSeq = ++loadSeq
  error.value = ''
  if (!props.table) {
    loading.value = false
    staleAfterPartial.value = false
    name.value = ''
    if (mysql.value) {
      engine.value = 'InnoDB'
      charset.value = 'utf8mb4'
    }
    const id: Col = { ...newCol(), name: 'id', type: mysql.value ? 'bigint' : 'bigint', nullable: false, auto: true, pk: true }
    cols.value = [id, newCol()]
    pkOrder.value = [id.key]
    idxs.value = []
    triggers.value = []
    selectedTrigger.value = ''
    triggerDef.value = ''
    preview.value = []
    orig.value = null
    baseline = snapshot()
    return true
  }
  loading.value = true
  try {
    const ti = await dbCall<DbTableInfo>(props.conn, 'table', props.db, { schema: props.schema, table: props.table })
    if (reqSeq !== loadSeq || (!force && initial !== snapshot())) return false
    orig.value = ti
    name.value = ti.name
    comment.value = ti.comment ?? ''
    engine.value = ti.engine ?? ''
    collation.value = ti.collation ?? ''
    charset.value = ti.charset ?? ''
    cols.value = ti.columns.map((c) => ({
      key: ++seq, name: c.name, orig: c.name, type: c.type, nullable: c.nullable, default: c.default, auto: c.auto, extra: c.extra, collation: c.collation, comment: c.comment,
      pk: ti.primaryKey.includes(c.name), generated: c.generated, hasDefault: c.default !== null, defaultText: c.default ?? '',
    }))
    pkOrder.value = ti.primaryKey
      .map((pkName) => cols.value.find((c) => c.name === pkName)?.key)
      .filter((k): k is number => k !== undefined)
    idxs.value = ti.indexes.filter((i) => !i.primary).map((i) => ({
      key: ++seq, name: i.name, orig: i.name, columns: [...i.columns], unique: i.unique, method: i.method, def: i.def,
      kind: i.unique ? 'unique' : (i.method ?? '').toUpperCase() === 'FULLTEXT' ? 'fulltext' : 'index',
    }))
    staleAfterPartial.value = false
    preview.value = []
    baseline = snapshot()
    triggers.value = ti.triggers ?? []
    syncTriggerSelection()
    return true
  } catch (e) {
    if (reqSeq !== loadSeq) return false
    error.value = (e as Error).message
    return false
  } finally {
    if (reqSeq === loadSeq) loading.value = false
  }
}

function syncTriggerSelection() {
  if (!triggers.value.length) {
    selectedTrigger.value = ''
    triggerDef.value = ''
    triggerDefLoading.value = false
    return
  }
  const cur = triggers.value.find((t) => t.name === selectedTrigger.value) ?? triggers.value[0]
  if (cur) void selectTrigger(cur)
}

async function reloadTriggers() {
  if (!props.table) return
  triggersLoading.value = true
  error.value = ''
  try {
    const r = await dbCall<{ triggers: DbTrigger[] }>(props.conn, 'triggers', props.db, {
      schema: mysql.value ? undefined : props.schema || schemaName.value || 'public',
      table: props.table,
    })
    triggers.value = r.triggers ?? []
    syncTriggerSelection()
  } catch (e) {
    error.value = (e as Error).message
  } finally {
    triggersLoading.value = false
  }
}

async function selectTrigger(tr: DbTrigger) {
  selectedTrigger.value = tr.name
  if (tr.def) {
    triggerDefLoading.value = false
    triggerDef.value = tr.def
    return
  }
  triggerDefLoading.value = true
  try {
    const r = await dbCall<{ sql: string }>(props.conn, 'trigger', props.db, {
      trigger: { schema: tr.schema, table: tr.table, name: tr.name },
    })
    if (selectedTrigger.value === tr.name) triggerDef.value = r.sql
  } catch (e) {
    if (selectedTrigger.value === tr.name) triggerDef.value = `-- 读取定义失败：${(e as Error).message}`
  } finally {
    if (selectedTrigger.value === tr.name) triggerDefLoading.value = false
  }
}

async function toggleTrigger(tr: DbTrigger) {
  if (mysql.value || ro.value) return
  const enable = tr.enabled === false
  const op = enable ? 'enable-trigger' : 'disable-trigger'
  const label = enable ? '启用触发器' : '禁用触发器'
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
    ElMessage.success(enable ? '已启用' : '已禁用')
    await reloadTriggers()
    emit('triggersChanged')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有成功', { type: 'error' })
  }
}

async function dropTrigger(tr: DbTrigger) {
  if (ro.value) return
  try {
    const args = mysql.value ? [tr.name] : [tr.name, tr.table]
    const plan = await dbCall<{ sql: string[] }>(props.conn, 'op', props.db, {
      op: 'drop-trigger',
      args,
      schema: tr.schema || props.schema,
    })
    if (!(await confirmSql(props.conn, `删除触发器 ${tr.name}`, plan.sql, { okText: '删除' }))) return
    const r = await dbCall<{ results: DbResult[] }>(props.conn, 'exec', props.db, { stmts: plan.sql })
    const bad = r.results.find((x) => x.error)
    if (bad) {
      void ElMessageBox.alert(bad.error, '没有成功', { type: 'error' })
      return
    }
    ElMessage.success('已删除')
    await reloadTriggers()
    emit('triggersChanged')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有成功', { type: 'error' })
  }
}

function addCol(after?: number) {
  if (formDisabled.value) return
  const c = newCol()
  if (after === undefined) cols.value.push(c)
  else cols.value.splice(after + 1, 0, c)
}
function onTogglePk(c: Col) {
  if (formDisabled.value) return
  if (c.pk) {
    if (!pkOrder.value.includes(c.key)) pkOrder.value = [...pkOrder.value, c.key]
  } else {
    pkOrder.value = pkOrder.value.filter((k) => k !== c.key)
  }
}
function pkRank(c: Col): number {
  if (!c.pk || pkOrder.value.length <= 1) return 0
  return pkOrder.value.indexOf(c.key) + 1
}
function removeCol(i: number) {
  if (formDisabled.value) return
  const c = cols.value[i]
  cols.value.splice(i, 1)
  pkOrder.value = pkOrder.value.filter((k) => k !== c.key)
  for (const ix of idxs.value) ix.columns = ix.columns.filter((x) => x !== c.name && !x.startsWith(c.name + '('))
}
function move(i: number, d: number) {
  if (formDisabled.value) return
  const j = i + d
  if (j < 0 || j >= cols.value.length) return
  const a = cols.value
  ;[a[i], a[j]] = [a[j], a[i]]
}
function addIndex() {
  if (formDisabled.value) return
  const n = idxs.value.length + 1
  idxs.value.push({ key: ++seq, name: `idx_${name.value || 'table'}_${n}`, columns: [], kind: 'index' })
}
function removeIndex(i: number) {
  if (formDisabled.value) return
  idxs.value.splice(i, 1)
}
const colNames = computed(() => cols.value.map((c) => c.name).filter(Boolean))

/** 改列名时，索引里的列跟着改 */
function renameCol(c: Col, old: string) {
  if (formDisabled.value || !old || old === c.name) return
  for (const ix of idxs.value) ix.columns = ix.columns.map((x) => (x === old ? c.name : x.startsWith(old + '(') ? c.name + x.slice(old.length) : x))
}

function design(): DbDesign {
  return {
    schema: mysql.value ? undefined : schemaName.value || 'public',
    name: name.value.trim(),
    orig: props.table || undefined,
    comment: comment.value,
    engine: mysql.value ? engine.value : undefined,
    charset: mysql.value ? charset.value : undefined,
    collation: mysql.value ? collation.value : undefined,
    columns: cols.value.map((c) => ({
      name: c.name.trim(), orig: c.orig, type: c.type.trim(), nullable: c.pk ? false : c.nullable,
      default: c.hasDefault && c.defaultText.trim() !== '' ? c.defaultText.trim() : null,
      auto: c.auto, extra: c.extra, collation: c.collation, comment: c.comment,
    })),
    primaryKey: [
      ...pkOrder.value
        .map((k) => cols.value.find((c) => c.key === k && c.pk))
        .filter((c): c is Col => !!c && c.name.trim() !== ''),
      ...cols.value.filter((c) => c.pk && !pkOrder.value.includes(c.key) && c.name.trim() !== ''),
    ].map((c) => c.name.trim()),
    indexes: idxs.value.map((i) => ({ name: i.name.trim(), orig: i.orig, columns: i.columns, unique: i.kind === 'unique', method: i.kind === 'fulltext' ? 'FULLTEXT' : i.kind === 'unique' || i.kind === 'index' ? (i.method && i.method.toUpperCase() !== 'FULLTEXT' ? i.method : '') : i.method, def: i.def })),
  }
}

async function buildSQL(): Promise<string[] | null> {
  error.value = ''
  try {
    const r = await dbCall<{ sql: string[] }>(props.conn, 'design', props.db, { design: design() })
    preview.value = r.sql ?? []
    return preview.value
  } catch (e) {
    error.value = (e as Error).message
    return null
  }
}

async function showSQL() {
  if (formDisabled.value) return
  tab.value = 'sql'
  await buildSQL()
}

async function save() {
  if (ro.value || formDisabled.value) return
  if (!name.value.trim()) {
    error.value = '请填表名'
    return
  }
  saving.value = true
  error.value = ''
  let execSent = false
  try {
    const savedName = name.value.trim()
    const savedSchema = mysql.value ? undefined : (schemaName.value.trim() || 'public')
    const stmts = await buildSQL()
    if (!stmts) return
    if (!stmts.length) {
      ElMessage.info('没有改动')
      return
    }
    const note = mysql.value && stmts.length > 0 && props.table ? 'MySQL 改表结构不能撤销；表很大时可能要等一会儿，期间表会被锁住。' : undefined
    if (!(await confirmSql(props.conn, props.table ? `修改表 ${props.table}` : '新建表', stmts, { okText: props.table ? '修改' : '新建', note }))) return
    execSent = true
    const pg = props.conn.kind === 'postgres'
    const r = await dbCall<{ results: DbResult[]; rolledBack?: boolean }>(
      props.conn,
      'exec',
      props.db,
      pg ? { stmts, transactional: true } : { stmts },
    )
    const badIdx = r.results.findIndex((x) => x.error)
    if (badIdx >= 0) {
      const bad = r.results[badIdx]
      const done = badIdx
      const rolledBack = r.rolledBack === true
      const suffix = rolledBack
        ? '\n\n本次修改已在同一事务内全部回滚，表结构未发生改动，草稿已保留，修正后可直接重新保存。'
        : done
          ? `\n\n前面 ${done} 条已经执行了${props.table ? '，正在重新读取服务器最新表结构以同步改动。' : '。'}`
          : ''
      await ElMessageBox.alert(
        `${bad.error}\n\n出错的语句：\n${bad.sql}${suffix}`,
        '没有全部成功',
        { type: 'error' },
      )
      if (!rolledBack && done > 0 && props.table) {
        const synced = await load(true)
        if (!synced) {
          staleAfterPartial.value = true
          error.value = '前面部分修改已执行，但重新读取最新表结构失败。为避免生成误删列语句，已锁定保存，请点击「重新读取」同步。'
        }
      }
      return
    }
    ElMessage.success(props.table ? '已修改' : '已新建')
    // 先把本地 orig 同步为已提交的列名/索引名，再强制重载服务端结构，彻底杜绝陈旧 orig 生成 DROP COLUMN
    for (const c of cols.value) c.orig = c.name.trim()
    for (const ix of idxs.value) ix.orig = ix.name.trim()
    baseline = snapshot()
    emit('saved', savedName, savedSchema)
    if (props.table && props.table === savedName) {
      const synced = await load(true)
      if (!synced) {
        staleAfterPartial.value = true
        error.value = '修改已保存，但重新读取最新表结构失败。请点击「重新读取」同步后再继续修改。'
      }
    }
  } catch (e) {
    const msg = (e as Error).message
    const errData = e instanceof FerryError
      ? (e.data as { results?: DbResult[]; rolledBack?: boolean } | undefined)
      : undefined
    if (errData?.rolledBack === true) {
      const bad = errData.results?.find((x) => x.error)
      const body = bad
        ? `${bad.error}\n\n出错的语句：\n${bad.sql}\n\n本次修改已在同一事务内全部回滚，表结构未发生改动，草稿已保留，修正后可直接重新保存。`
        : `${msg}\n\n本次修改已在同一事务内全部回滚，表结构未发生改动，草稿已保留，修正后可直接重新保存。`
      await ElMessageBox.alert(body, '没有全部成功', { type: 'error' })
      return
    }
    error.value = msg
    if (execSent && props.table && !msg.includes('没有填密码') && !msg.includes('已取消')) {
      staleAfterPartial.value = true
    }
  } finally {
    saving.value = false
  }
}

function openSelectedTrigger() {
  const cur = triggers.value.find((x) => x.name === selectedTrigger.value)
  if (cur) emit('openTrigger', cur)
}

onMounted(load)
defineExpose({ hasChanges, reload, reloadTriggers })
</script>

<template>
  <div v-loading="loading" class="ds">
    <div class="bar">
      <el-input v-if="!mysql" v-model="schemaName" size="small" class="schema" :disabled="!!table || formDisabled" placeholder="模式">
        <template #prepend>模式</template>
      </el-input>
      <el-input v-model="name" size="small" class="tname" :disabled="formDisabled" placeholder="表名">
        <template #prepend>表名</template>
      </el-input>
      <el-radio-group v-model="tab" size="small" :disabled="saving">
        <el-radio-button value="columns">列（{{ cols.length }}）</el-radio-button>
        <el-radio-button value="indexes">索引（{{ idxs.length }}）</el-radio-button>
        <el-radio-button value="triggers">触发器（{{ triggers.length }}）</el-radio-button>
        <el-radio-button value="options">表选项</el-radio-button>
        <el-radio-button value="sql" :disabled="staleAfterPartial" @click="showSQL">SQL 预览</el-radio-button>
      </el-radio-group>
      <span class="grow" />
      <el-button v-if="table" size="small" :icon="Refresh" :disabled="saving" @click="reload">重新读取</el-button>
      <el-button size="small" :icon="View" :disabled="formDisabled" @click="showSQL">看 SQL</el-button>
      <el-button size="small" type="primary" :icon="Check" :disabled="ro || staleAfterPartial" :loading="saving" @click="save">{{ table ? '保存修改' : '新建表' }}</el-button>
    </div>
    <el-alert v-if="staleAfterPartial" type="warning" :closable="false" title="服务器表结构可能已发生变化，为防止生成误删列 DDL 已锁定编辑与保存，请重新读取同步。" class="err">
      <el-button v-if="table" link type="primary" :loading="loading" @click="reload">立即重新读取</el-button>
    </el-alert>
    <el-alert v-if="error" type="error" :closable="false" :title="error" class="err" />

    <div v-if="tab === 'columns'" class="pane">
      <table class="cols">
        <thead>
          <tr>
            <th class="w-move" />
            <th>列名</th>
            <th>类型</th>
            <th class="w-chk" title="主键">主键</th>
            <th class="w-chk">可为空</th>
            <th class="w-chk">自增</th>
            <th>默认值</th>
            <th>说明</th>
            <th class="w-op" />
          </tr>
        </thead>
        <tbody>
          <tr v-for="(c, i) in cols" :key="c.key" :class="{ gen: c.generated }">
            <td class="w-move">
              <el-button link size="small" :icon="Top" :disabled="formDisabled || i === 0 || (!mysql && !!table)" @click="move(i, -1)" />
              <el-button link size="small" :icon="Bottom" :disabled="formDisabled || i === cols.length - 1 || (!mysql && !!table)" @click="move(i, 1)" />
            </td>
            <td><el-input v-model="c.name" size="small" :disabled="formDisabled || c.generated" @focus="oldNames[c.key] = c.name" @blur="renameCol(c, oldNames[c.key] || '')" /></td>
            <td>
              <el-autocomplete v-model="c.type" size="small" :fetch-suggestions="suggestType" :disabled="formDisabled || c.generated" class="type" />
            </td>
            <td class="w-chk"><el-checkbox v-model="c.pk" :disabled="formDisabled || c.generated || ro" @change="onTogglePk(c)" /><span v-if="pkRank(c)" class="muted" style="font-size: 11px; margin-left: 2px">{{ pkRank(c) }}</span></td>
            <td class="w-chk"><el-checkbox v-model="c.nullable" :disabled="formDisabled || c.pk || c.generated" /></td>
            <td class="w-chk"><el-checkbox v-model="c.auto" :disabled="formDisabled || c.generated" /></td>
            <td>
              <div class="dflt">
                <el-checkbox v-model="c.hasDefault" :disabled="formDisabled || c.auto || c.generated" title="有默认值" />
                <el-input v-model="c.defaultText" size="small" :disabled="formDisabled || !c.hasDefault || c.auto || c.generated" :placeholder="c.hasDefault ? `'文字' 或 0 或 CURRENT_TIMESTAMP` : '没有默认值'" class="mono" />
              </div>
            </td>
            <td><el-input v-model="c.comment" size="small" :disabled="formDisabled || c.generated" /></td>
            <td class="w-op">
              <el-button link size="small" :icon="Plus" title="在下面插一列" :disabled="formDisabled" @click="addCol(i)" />
              <el-button link size="small" type="danger" :icon="Delete" title="删掉这一列" :disabled="formDisabled || c.generated" @click="removeCol(i)" />
            </td>
          </tr>
        </tbody>
      </table>
      <el-button size="small" :icon="Plus" class="add" :disabled="formDisabled" @click="addCol()">加一列</el-button>
      <div class="help">
        默认值按 SQL 写：文字加单引号，如 <code>'abc'</code>；数字直接写；函数如 <code>CURRENT_TIMESTAMP</code>；<code>NULL</code> 表示默认为空。
        <template v-if="!mysql && table">PostgreSQL 不能调整已有列的顺序。</template>
        <template v-if="cols.some((c) => c.generated)">灰色的是计算列，这里不改它。</template>
      </div>
    </div>

    <div v-else-if="tab === 'indexes'" class="pane">
      <table class="cols">
        <thead>
          <tr>
            <th>索引名</th>
            <th>列（按顺序）</th>
            <th class="w-kind">类型</th>
            <th class="w-op" />
          </tr>
        </thead>
        <tbody>
          <tr v-for="(ix, i) in idxs" :key="ix.key">
            <td><el-input v-model="ix.name" size="small" :disabled="formDisabled" /></td>
            <td>
              <span v-if="ix.def" class="mono" :title="ix.def">表达式索引：{{ ix.def }}</span>
              <el-select v-else v-model="ix.columns" size="small" multiple filterable allow-create :disabled="formDisabled" class="icols" placeholder="选列（MySQL 前缀索引写 列名(10)）">
                <el-option v-for="n in colNames" :key="n" :value="n" :label="n" />
              </el-select>
            </td>
            <td class="w-kind">
              <el-select v-model="ix.kind" size="small" :disabled="formDisabled || !!ix.def">
                <el-option value="index" label="普通" />
                <el-option value="unique" label="唯一" />
                <el-option v-if="mysql" value="fulltext" label="全文（FULLTEXT）" />
              </el-select>
            </td>
            <td class="w-op"><el-button link size="small" type="danger" :icon="Delete" :disabled="formDisabled" @click="removeIndex(i)" /></td>
          </tr>
        </tbody>
      </table>
      <el-button size="small" :icon="Plus" class="add" :disabled="formDisabled" @click="addIndex">加一个索引</el-button>
      <div class="help">主键在「列」里勾选。</div>
    </div>

    <div v-else-if="tab === 'triggers'" class="pane">
      <div v-if="!table" class="help">请先保存并创建表，再为该表添加触发器。</div>
      <template v-else>
        <div class="trg-bar">
          <el-button size="small" type="primary" :icon="Plus" :disabled="ro" @click="emit('newTrigger', { table, schema: mysql ? undefined : schemaName || schema || 'public' })">新建触发器</el-button>
          <el-button size="small" :icon="Refresh" :loading="triggersLoading" @click="reloadTriggers">刷新</el-button>
          <span class="trg-hint">触发器独立保存，不影响当前表结构修改。</span>
        </div>
        <div v-if="!triggersLoading && !triggers.length" class="help">这张表还没有触发器。点「新建触发器」打开编辑器创建。</div>
        <table v-else v-loading="triggersLoading" class="cols trg-table">
          <thead>
            <tr>
              <th>触发器名</th>
              <th class="w-trg-sm">时机</th>
              <th class="w-trg-md">事件</th>
              <th class="w-trg-sm">级别</th>
              <th v-if="!mysql" class="w-trg-sm">状态</th>
              <th v-else class="w-trg-time">创建时间</th>
              <th>定义摘要</th>
              <th class="w-trg-op">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="tr in triggers"
              :key="`${tr.schema ?? ''}.${tr.name}`"
              :class="{ sel: selectedTrigger === tr.name }"
              @click="selectTrigger(tr)"
              @dblclick="emit('openTrigger', tr)"
            >
              <td class="mono">{{ tr.name }}</td>
              <td>{{ tr.timing || '—' }}</td>
              <td>{{ tr.event || '—' }}</td>
              <td>{{ tr.orientation || 'ROW' }}</td>
              <td v-if="!mysql">
                <el-tag size="small" :type="tr.enabled === false ? 'info' : 'success'">{{ tr.enabled === false ? '已禁用' : '已启用' }}</el-tag>
              </td>
              <td v-else class="muted">{{ tr.created || '—' }}</td>
              <td class="mono stmt" :title="tr.statement || tr.def || ''">{{ (tr.statement || tr.def || '').replace(/\s+/g, ' ').trim() || '—' }}</td>
              <td class="w-trg-op" @click.stop>
                <el-button link size="small" type="primary" :icon="EditPen" @click="emit('openTrigger', tr)">编辑</el-button>
                <el-button v-if="!mysql" link size="small" :icon="SwitchButton" :disabled="ro" @click="toggleTrigger(tr)">{{ tr.enabled === false ? '启用' : '禁用' }}</el-button>
                <el-button link size="small" type="danger" :icon="Delete" :disabled="ro" @click="dropTrigger(tr)">删除</el-button>
              </td>
            </tr>
          </tbody>
        </table>
        <div v-if="selectedTrigger" class="trg-preview">
          <div class="trg-preview-head">
            <span>定义预览：<code>{{ selectedTrigger }}</code></span>
            <el-button link size="small" type="primary" :icon="EditPen" @click="openSelectedTrigger">在编辑器中打开</el-button>
          </div>
          <pre v-loading="triggerDefLoading" class="sql">{{ triggerDef || '（无定义内容）' }}</pre>
        </div>
      </template>
    </div>

    <div v-else-if="tab === 'options'" class="pane opts">
      <el-form label-width="90px" size="small" :disabled="formDisabled">
        <el-form-item label="表的说明"><el-input v-model="comment" /></el-form-item>
        <template v-if="mysql">
          <el-form-item label="存储引擎">
            <el-select v-model="engine" allow-create filterable>
              <el-option v-for="e in ['InnoDB', 'MyISAM', 'MEMORY', 'ARCHIVE']" :key="e" :value="e" />
            </el-select>
          </el-form-item>
          <el-form-item label="字符集">
            <el-select v-model="charset" allow-create filterable clearable>
              <el-option v-for="e in ['utf8mb4', 'utf8mb3', 'utf8', 'latin1', 'gbk', 'binary']" :key="e" :value="e" />
            </el-select>
          </el-form-item>
          <el-form-item label="排序规则">
            <el-input v-model="collation" placeholder="留空用字符集的默认规则，如 utf8mb4_general_ci" />
          </el-form-item>
        </template>
      </el-form>
    </div>

    <div v-else class="pane">
      <div v-if="!preview.length && !error" class="help">没有改动</div>
      <pre v-else class="sql">{{ preview.map((s) => s + ';').join('\n\n') }}</pre>
    </div>
  </div>
</template>

<style scoped>
.ds {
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
.tname {
  width: 260px;
}
.schema {
  width: 170px;
}
.grow {
  flex: 1;
}
.err {
  margin: 6px 10px 0;
  width: auto;
}
.pane {
  flex: 1;
  overflow: auto;
  padding: 8px 10px 20px;
}
.cols {
  width: 100%;
  border-collapse: collapse;
}
.cols th {
  text-align: left;
  font-weight: 600;
  font-size: 12.5px;
  padding: 4px 4px;
  color: var(--el-text-color-secondary);
  border-bottom: 1px solid var(--el-border-color-lighter);
}
.cols td {
  padding: 3px 4px;
  border-bottom: 1px solid var(--el-border-color-extra-light);
}
.cols tr.gen td {
  opacity: 0.55;
}
.w-move {
  width: 52px;
  white-space: nowrap;
}
.w-chk {
  width: 52px;
  text-align: center;
}
.w-op {
  width: 60px;
  white-space: nowrap;
}
.w-kind {
  width: 160px;
}
.type {
  width: 100%;
}
.icols {
  width: 100%;
}
.dflt {
  display: flex;
  align-items: center;
  gap: 6px;
}
.mono :deep(input),
.mono {
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12px;
}
.add {
  margin-top: 8px;
}
.help {
  margin-top: 10px;
  font-size: 12.5px;
  color: var(--el-text-color-secondary);
  line-height: 1.7;
}
.help code {
  background: var(--el-fill-color-light);
  padding: 0 4px;
  border-radius: 3px;
}
.opts {
  max-width: 560px;
}
.trg-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
  flex-wrap: wrap;
}
.trg-bar .el-button + .el-button {
  margin-left: 0;
}
.trg-hint {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.trg-table tbody tr {
  cursor: pointer;
}
.trg-table tbody tr:hover td {
  background: var(--el-fill-color-lighter);
}
.trg-table tbody tr.sel td {
  background: var(--el-color-primary-light-9);
}
.w-trg-sm {
  width: 96px;
  white-space: nowrap;
}
.w-trg-md {
  width: 140px;
  white-space: nowrap;
}
.w-trg-time {
  width: 150px;
  white-space: nowrap;
}
.w-trg-op {
  width: 170px;
  white-space: nowrap;
}
.stmt {
  max-width: 320px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.muted {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.trg-preview {
  margin-top: 12px;
}
.trg-preview-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 6px;
  font-size: 12.5px;
  color: var(--el-text-color-secondary);
}
.trg-preview-head code {
  background: var(--el-fill-color-light);
  padding: 0 4px;
  border-radius: 3px;
}
.sql {
  margin: 0;
  padding: 10px 12px;
  background: var(--el-fill-color-lighter);
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  font-family: 'Cascadia Mono', Consolas, monospace;
  font-size: 12.5px;
  line-height: 1.6;
  white-space: pre-wrap;
}
</style>

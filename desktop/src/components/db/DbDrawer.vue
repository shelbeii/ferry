<script setup lang="ts">
// 「数据库」抽屉：左边是连接 → 库 →（模式）→ 表 / 视图 / 函数 / 触发器 / 查询 / 备份 的树，右边是标签页（对象列表、表数据、查询、设计表、函数、触发器）。
import { computed, h, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ElCheckbox, ElMessage, ElMessageBox, ElTree as RawElTree } from 'element-plus'
import 'element-plus/es/components/tree/style/css'
defineOptions({ components: { ElTree: RawElTree } })
import { Plus, Refresh, Close, Search, Coin, Document, Grid, View, Folder, Connection, Lock, Key, Monitor, List, Box, EditPen, FolderOpened, ArrowLeft, ArrowRight } from '@element-plus/icons-vue'
import type Node from 'element-plus/es/components/tree/src/model/node'
import DbTableView from './DbTableView.vue'
import DbBrowseTable from './DbBrowseTable.vue'
import DbMongoDocuments from './DbMongoDocuments.vue'
import DbObjects from './DbObjects.vue'
import DbQuery from './DbQuery.vue'
import { queryHistory, queryTabsKey, setDrafts } from '../../dbQueryHistory'
import DbRoutineEditor from './DbRoutine.vue'
import DbTriggerEditor from './DbTrigger.vue'
import DbDesign from './DbDesign.vue'
import DbRedis from './DbRedis.vue'
import DbRedisConsole from './DbRedisConsole.vue'
import DbConnDialog from './DbConnDialog.vue'
import DbSqlConfirm from './DbSqlConfirm.vue'
import DbCsvImport from './DbCsvImport.vue'
import DbMigrate from './DbMigrate.vue'
import DbNativeMigration from './DbNativeMigration.vue'
import DbPasswordDialog from './DbPasswordDialog.vue'
import {
  dbOpen, dbConns, closeOnOutside, dbOpened, isDbOpened, markDbOpened, refreshDbOpened, dbRequest, dbPasswordRequest, loadDbConns, dbCall, dbRun, fetchDbTables, invalidateDbTables, removeDbConn, closeDbConn, confirmSql, defaultSchemaOf,
  pendingCredentials, retryCredentialCleanup,
  humanSize, kindLabel, formatDbConnTitle, dbCapabilities, exportTo, exportLabels, routineCallSql, buildTriggerTemplate, nextQueryTitle, type ExportKind, type DbConn, type DbDatabase, type DbTable, type DbResult, type DbFrom,
  type DbRoutine, type DbTrigger, type DbFileItem, type DbObjItem, type DbObjWhat, type DbMigrationTable,
} from '../../db'
import { dbTabVNodeKey, edgeScrollSpeed, isQueryTabDirty, isQueryTabUnsavedDraft, migrateDbTabKey, moveTab, objItemMatchesWhat, reconcileSavedConnTabs, renameDbTabs, resolveTabDropIndex } from '../../dbTabs'
import { nextOverlayZIndex } from '../../overlayZIndex'
import { requestKey } from '../../requestQueue'
import { pickFile, reveal } from '../../platform'
import { startTask } from '../../state'

const props = defineProps<{ side: number }>()

// ---------------------------------------------------------------- 树

/** 库（模式）下面的分组，像 Navicat：表、视图、函数、触发器、查询（这台电脑上保存的）、备份（这台电脑上的） */
type GroupKind = 'tables' | 'views' | 'funcs' | 'triggers' | 'queries' | 'backups'
const groupLabel: Record<GroupKind, string> = { tables: '表', views: '视图', funcs: '函数', triggers: '触发器', queries: '查询', backups: '备份' }
const groupWhat: Record<GroupKind, DbObjWhat> = { tables: 'table', views: 'view', funcs: 'func', triggers: 'trigger', queries: 'query', backups: 'backup' }
const whatGroup: Partial<Record<DbObjWhat, GroupKind>> = { table: 'tables', view: 'views', func: 'funcs', trigger: 'triggers', query: 'queries', backup: 'backups' }
/** 查询、备份是按库存的（PostgreSQL 也不分模式） */
const perDb = (g: GroupKind) => g === 'queries' || g === 'backups'

interface TreeData {
  id: string
  label: string
  type: 'conn' | 'db' | 'schema' | 'grp' | 'table' | 'view' | 'func' | 'trigger' | 'savedq' | 'backup' | 'rdb' | 'none'
  conn: DbConn
  db?: string
  schema?: string
  name?: string
  group?: GroupKind
  routine?: DbRoutine
  trigger?: DbTrigger
  file?: DbFileItem
  system?: boolean
  hint?: string
  leaf?: boolean
}
const tree = ref()
const filter = ref('')
const treeKey = ref(0)
const roots = computed<TreeData[]>(() => dbConns.value.map((c) => ({ id: 'c:' + c.id, label: c.name, type: 'conn', conn: c })))
const defaultSQLConn = computed(() => dbConns.value.find((c) => dbCapabilities[c.kind]?.sql))

function kindMarker(c: DbConn) {
  return c.kind === 'redis' || dbCapabilities[c.kind]?.limitedDesktop ? kindLabel[c.kind] : ''
}

function groupId(conn: DbConn, db: string, g: GroupKind, schema?: string) {
  return `g:${g}:${conn.id}:${db}:${perDb(g) ? '' : schema ?? ''}`
}
function groupNode(conn: DbConn, db: string, g: GroupKind, schema?: string): TreeData {
  const label = conn.kind === 'mongodb' && g === 'tables' ? '集合' : groupLabel[g]
  return { id: groupId(conn, db, g, schema), label, type: 'grp', group: g, conn, db, schema: perDb(g) ? undefined : schema }
}
function none(d: TreeData, label: string): TreeData {
  return { id: `n:${d.id}`, label, type: 'none', conn: d.conn, leaf: true }
}
function tableLeaf(d: TreeData, t: DbTable): TreeData {
  return {
    id: `t:${d.conn.id}:${d.db}:${t.schema ?? ''}:${t.name}`, label: t.name, type: t.type, conn: d.conn, db: d.db, schema: t.schema || undefined, name: t.name, leaf: true,
    hint: [t.rows !== undefined && t.rows !== null ? `约 ${t.rows.toLocaleString()} 行` : '', humanSize(t.size), t.comment ?? ''].filter(Boolean).join(' · '),
  }
}
function funcLeaf(conn: DbConn, db: string, r: DbRoutine, label = r.name): TreeData {
  return {
    id: `f:${conn.id}:${db}:${r.schema ?? ''}:${r.name}:${r.type}:${r.oid ?? ''}`, label, type: 'func', conn, db, schema: r.schema || undefined, name: r.name, routine: r, leaf: true,
    hint: [r.type === 'procedure' ? '存储过程' : '函数', r.args ? `参数：${r.args}` : '', r.returns ? `返回 ${r.returns}` : '', r.comment ?? ''].filter(Boolean).join(' · '),
  }
}
function triggerLeaf(conn: DbConn, db: string, tr: DbTrigger): TreeData {
  return {
    id: `tr:${conn.id}:${db}:${tr.schema ?? ''}:${tr.table}:${tr.name}`, label: tr.name, type: 'trigger', conn, db, schema: tr.schema || undefined, name: tr.name, trigger: tr, leaf: true,
    hint: [tr.table ? `表 ${tr.table}` : '', tr.timing, tr.event, tr.enabled === false ? '已禁用' : ''].filter(Boolean).join(' · '),
  }
}
function fileLeaf(conn: DbConn, db: string, kind: 'savedq' | 'backup', f: DbFileItem): TreeData {
  return {
    id: `${kind === 'savedq' ? 'sq' : 'b'}:${conn.id}:${db}:${f.name}`, label: f.name, type: kind, conn, db, name: f.name, file: f, leaf: true,
    hint: kind === 'savedq' ? f.preview || '（空的）' : `${humanSize(f.size)} · ${f.modified}`,
  }
}

async function loadNode(node: Node, resolve: (d: TreeData[]) => void, reject: () => void) {
  if (node.level === 0) return resolve(roots.value)
  const d = node.data as TreeData
  try {
    if (d.type === 'conn' && d.conn.kind === 'redis') {
      // Redis：db0、db1……（没有键的显示成灰色）
      const r = await dbCall<{ databases: DbDatabase[] }>(d.conn, 'databases', undefined)
      return resolve(r.databases.map((x) => ({
        id: `r:${d.conn.id}:${x.name}`, label: `db${x.name}`, type: 'rdb', conn: d.conn, db: x.name, leaf: true, system: !x.keys,
        hint: x.keys ? `${x.keys.toLocaleString()} 个键` : '空的',
      })))
    } else if (d.type === 'conn') {
      const r = await dbCall<{ databases: DbDatabase[] }>(d.conn, 'databases', undefined)
      const dbs = [...r.databases].sort((a, b) => Number(!!a.system) - Number(!!b.system) || a.name.localeCompare(b.name))
      resolve(dbs.length ? dbs.map((x) => ({ id: `d:${d.conn.id}:${x.name}`, label: x.name, type: 'db', conn: d.conn, db: x.name, system: x.system })) : [none(d, '（没有库）')])
    } else if (d.type === 'db') {
      const kind = d.conn.kind
      const groups: GroupKind[] = kind === 'mongodb' ? ['tables', 'views'] : dbCapabilities[kind].limitedDesktop ? ['tables', 'views', 'queries'] : ['tables', 'views', 'funcs', 'triggers', 'queries', 'backups']
      // 有非默认模式时先列模式，保存的查询和备份按库。
      if (kind === 'postgres' || kind === 'sqlserver' || kind === 'kingbase' || kind === 'dm') {
        const defaultSchema = defaultSchemaOf(d.conn)
        const tables = await fetchDbTables(d.conn, d.db!, { detail: !dbCapabilities[kind].limitedDesktop })
        const schemas = [...new Set(tables.map((t) => t.schema || defaultSchema))]
        markDbOpened(d.conn.id, d.db!)
        if (schemas.some((s) => s !== defaultSchema)) {
          return resolve([
            ...schemas.map((s): TreeData => ({ id: `s:${d.conn.id}:${d.db}:${s}`, label: s, type: 'schema', conn: d.conn, db: d.db, schema: s })),
            ...groups.filter(perDb).map((g) => groupNode(d.conn, d.db!, g)),
          ])
        }
      }
      markDbOpened(d.conn.id, d.db!)
      resolve(groups.map((g) => groupNode(d.conn, d.db!, g)))
    } else if (d.type === 'schema') {
      const groups: GroupKind[] = dbCapabilities[d.conn.kind].limitedDesktop ? ['tables', 'views'] : ['tables', 'views', 'funcs', 'triggers']
      resolve(groups.map((g) => groupNode(d.conn, d.db!, g, d.schema)))
    } else if (d.type === 'grp') {
      const inSchema = (s?: string) => !d.schema || (s || defaultSchemaOf(d.conn)) === d.schema
      if (d.group === 'tables' || d.group === 'views') {
        const tables = await fetchDbTables(d.conn, d.db!, { detail: !dbCapabilities[d.conn.kind].limitedDesktop })
        const want = d.group === 'tables' ? 'table' : 'view'
        const ts = tables.filter((t) => t.type === want && inSchema(t.schema))
        resolve(ts.length ? ts.map((t) => tableLeaf(d, t)) : [none(d, `（没有${d.label}）`)])
      } else if (d.group === 'funcs') {
        const r = await dbCall<{ routines: DbRoutine[] }>(d.conn, 'routines', d.db)
        const rs = r.routines.filter((x) => inSchema(x.schema))
        // PostgreSQL 的函数可以重名（参数不同）：重名的带上参数
        const n: Record<string, number> = {}
        for (const x of rs) n[x.name] = (n[x.name] ?? 0) + 1
        resolve(rs.length ? rs.map((x) => funcLeaf(d.conn, d.db!, x, n[x.name] > 1 ? `${x.name}(${x.args ?? ''})` : x.name)) : [none(d, '（没有函数）')])
      } else if (d.group === 'triggers') {
        const r = await dbCall<{ triggers: DbTrigger[] }>(d.conn, 'triggers', d.db)
        const trs = (r.triggers ?? []).filter((x) => inSchema(x.schema))
        resolve(trs.length ? trs.map((x) => triggerLeaf(d.conn, d.db!, x)) : [none(d, '（没有触发器）')])
      } else {
        const q = d.group === 'queries'
        const r = await dbCall<{ items: DbFileItem[] }>(d.conn, q ? 'queries' : 'backups', d.db)
        resolve(r.items.length ? r.items.map((f) => fileLeaf(d.conn, d.db!, q ? 'savedq' : 'backup', f)) : [none(d, q ? '（没有保存的查询）' : '（还没有备份）')])
      }
    } else resolve([])
  } catch (e) {
    ElMessage.error({ message: (e as Error).message, duration: 6000 })
    reject()
  }
}

function invalidateByNode(d?: TreeData) {
  if (!d) return
  if (d.db) invalidateDbTables(d.conn.id, d.db)
  else invalidateDbTables(d.conn.id)
}
/** 「对象」列表跟着刷新（表删了、改名了、导入了、存了查询……） */
function reloadObjects() {
  const o = tabs.value.find((t) => t.kind === 'objects')
  if (o) {
    invalidateDbTables(o.conn.id, o.db)
    refs[o.key]?.reload?.()
  }
}
/** 收起来、忘掉读过的下一级（断开连接、关闭库）：下次展开重新读 */
function resetNode(id: string) {
  const n = tree.value?.getNode(id) as Node | undefined
  if (!n) return
  invalidateByNode(n.data as TreeData)
  n.collapse()
  n.loaded = false
  n.childNodes = []
}
function refreshNode(id: string) {
  const n = tree.value?.getNode(id) as Node | undefined
  invalidateByNode(n?.data as TreeData | undefined)
  reloadObjects()
  if (!n) return
  n.loaded = false
  n.childNodes = []
  n.expand()
}
/** 树上这个分组的节点（PostgreSQL 只有 public 时分组不带模式）；没展开过时是库 */
function groupNodeId(conn: DbConn, db: string, g: GroupKind, schema?: string) {
  for (const id of [groupId(conn, db, g, schema), groupId(conn, db, g)]) {
    if (tree.value?.getNode(id)) return id
  }
  return `d:${conn.id}:${db}`
}
function refreshGroup(conn: DbConn, db: string, g: GroupKind, schema?: string) {
  if (g === 'tables' || g === 'views') invalidateDbTables(conn.id, db)
  const id = groupNodeId(conn, db, g, schema)
  if (id.startsWith('g:')) refreshNode(id)
  else reloadObjects()
}
const cleaningCredentials = ref(false)
async function retryCleanup() {
  if (cleaningCredentials.value) return
  cleaningCredentials.value = true
  try {
    const warning = await retryCredentialCleanup()
    if (warning) ElMessage.warning(warning)
    else ElMessage.success('旧凭据已清理')
  } catch (e) { ElMessage.error((e as Error).message) }
  finally { cleaningCredentials.value = false }
}

async function refreshAll() {
  invalidateDbTables()
  try {
    await loadDbConns()
    treeKey.value++
  } catch (e) {
    ElMessage.error((e as Error).message || '刷新数据库连接失败')
  }
}
watch(filter, (v) => tree.value?.filter(v))
function filterNode(v: string, d: TreeData) {
  if (!v) return true
  return d.label.toLowerCase().includes(v.toLowerCase())
}

function onNodeClick(d: TreeData, node: Node) {
  if (d.type === 'table' || d.type === 'view') openTable(d)
  else if (d.type === 'rdb') openRedis(d.conn, d.db!)
  else if (d.type === 'func') openRoutine(d.conn, d.db!, d.routine!)
  else if (d.type === 'trigger') openTrigger(d.conn, d.db!, d.trigger!)
  else if (d.type === 'savedq') void openSavedQuery(d.conn, d.db!, d.name!)
  else if (d.type === 'backup') openObjects({ ...d, schema: undefined }, 'backup')
  else if (d.type !== 'none' && !node.expanded && !node.isLeaf) node.expand()
  if (d.type === 'db' || d.type === 'schema') openObjects(d, 'all')
  else if (d.type === 'grp') openObjects(d, groupWhat[d.group!])
}

// ---------------------------------------------------------------- 标签页

interface Tab {
  key: string
  /** 标签页创建时分配的稳定组件挂载键：迁移逻辑 key（如函数/触发器新建或改名保存）时保持组件实例不卸载重挂载 */
  mountId: string
  /** 强制重挂载序号（表改名刷新、连接端点变更时递增） */
  rev?: number
  kind: 'table' | 'query' | 'design' | 'redis' | 'rcmd' | 'objects' | 'routine' | 'trigger'
  title: string
  conn: DbConn
  db: string
  schema?: string
  table?: string
  view?: boolean
  sql?: string
  sid?: string
  /** 「对象」：列出什么 */
  what?: DbObjWhat
  /** 查询：保存过的名称、存在哪个库下面、保存时的内容（看改没改），以及未保存新建时的初始模板 */
  saved?: string
  savedDb?: string
  savedSql?: string
  initialSql?: string
  /** 函数、存储过程（新建时为空，template 是模板） */
  routine?: DbRoutine
  /** 触发器（新建时为空，template 是模板） */
  trigger?: DbTrigger
  template?: string
}
const tabs = ref<Tab[]>([])
const active = ref('')
const loadedTabs = reactive(new Set<string>())
const refs = reactive<Record<string, { hasChanges?: () => boolean; reload?: () => void; reloadTriggers?: () => void; newKey?: () => void } | null>>({})
const refOwners = new Map<string, string>()
const tabVNodeKey = (t: Tab) => dbTabVNodeKey(t)
function setPaneRef(key: string, owner: string, el: unknown) {
  if (el) {
    refs[key] = el as never
    refOwners.set(key, owner)
  } else if (refOwners.get(key) === owner) {
    delete refs[key]
    refOwners.delete(key)
  }
}
let qn = 0 // 只用来让标签的 sid 不重复；查询的名字见 nextQueryTitle
let tabMountSeq = 0
const nextTabMountId = () => `m${++tabMountSeq}`
let tabRev = 0 // 组件级单调递增重挂载序号，确保改名/覆盖标签的 VNode key 绝不与被淘汰旧标签撞车

function openTable(d: { conn: DbConn; db?: string; schema?: string; name?: string; type: string }) {
  const key = `t:${d.conn.id}:${d.db}:${d.schema ?? ''}:${d.name}`
  if (!tabs.value.some((t) => t.key === key)) {
    tabs.value.push({ key, mountId: nextTabMountId(), kind: 'table', title: d.name!, conn: d.conn, db: d.db ?? '', schema: d.schema, table: d.name, view: d.type === 'view' })
  }
  active.value = key
}
/** 「对象」标签只有一个、排在最前：点别的库、分组时换成那个 */
function openObjects(d: TreeData, what: DbObjWhat) {
  const key = 'objects'
  const schema = what === 'query' || what === 'backup' ? undefined : d.schema
  const o = tabs.value.find((t) => t.key === key)
  if (o) {
    o.conn = d.conn
    o.db = d.db ?? ''
    o.schema = schema
    o.what = what
  } else {
    tabs.value.unshift({ key, mountId: nextTabMountId(), kind: 'objects', title: '对象', conn: d.conn, db: d.db ?? '', schema, what })
  }
  active.value = key
}
/** 「对象」列表里的一行 → 树上的节点（右键菜单、操作都按树节点做）；it 为空是整个库（模式、分组）；跨分类失配返回 null */
function objNode(o: Tab, it: DbObjItem | null): TreeData | null {
  if (!it) {
    const g = o.what ? whatGroup[o.what] : undefined
    if (g) return groupNode(o.conn, o.db, g, o.schema)
    return o.schema
      ? { id: `s:${o.conn.id}:${o.db}:${o.schema}`, label: o.schema, type: 'schema', conn: o.conn, db: o.db, schema: o.schema }
      : { id: `d:${o.conn.id}:${o.db}`, label: o.db, type: 'db', conn: o.conn, db: o.db }
  }
  if (!objItemMatchesWhat(it, o.what)) return null
  if (it.r) return funcLeaf(o.conn, o.db, it.r)
  if (it.tr) return triggerLeaf(o.conn, o.db, it.tr)
  if (it.f) return fileLeaf(o.conn, o.db, it.kind === 'query' ? 'savedq' : 'backup', it.f)
  if (it.t) return tableLeaf({ id: '', label: '', type: 'db', conn: o.conn, db: o.db }, it.t)
  return null
}
function openObjItem(o: Tab, it: DbObjItem) {
  const d = objNode(o, it)
  if (!d) return
  if (d.type === 'table' || d.type === 'view') openTable(d)
  else if (d.type === 'func' && d.routine) openRoutine(d.conn, d.db!, d.routine)
  else if (d.type === 'trigger' && d.trigger) openTrigger(d.conn, d.db!, d.trigger)
  else if (d.type === 'savedq' && d.name) void openSavedQuery(d.conn, d.db!, d.name)
}
function onObjAction(o: Tab, k: string, it: DbObjItem | null) {
  const d = objNode(o, it)
  if (d) void doAction(d, k)
}
function onObjContext(e: MouseEvent, o: Tab, it: DbObjItem) {
  const d = objNode(o, it)
  if (d) onContext(e, d)
}
function openQuery(conn: DbConn, db = '', sql = '') {
  const sid = `q${Date.now().toString(36)}${++qn}`
  const key = 'q:' + sid
  tabs.value.push({ key, mountId: nextTabMountId(), kind: 'query', title: nextQueryTitle(tabs.value.map((t) => t.title)), conn, db: db || conn.database || (conn.kind === 'sqlite' ? 'main' : ''), sql, initialSql: sql, sid })
  active.value = key
  saveTabs()
}
function openDesign(conn: DbConn, db: string, schema?: string, table?: string) {
  const key = `g:${conn.id}:${db}:${schema ?? ''}:${table ?? '新表' + Date.now()}`
  if (!tabs.value.some((t) => t.key === key)) tabs.value.push({ key, mountId: nextTabMountId(), kind: 'design', title: table ? `设计 ${table}` : '新建表', conn, db, schema, table })
  active.value = key
}
function openRedis(conn: DbConn, db: string) {
  const key = `r:${conn.id}:${db}`
  if (!tabs.value.some((t) => t.key === key)) tabs.value.push({ key, mountId: nextTabMountId(), kind: 'redis', title: `db${db}`, conn, db })
  active.value = key
  return key
}
function openRedisConsole(conn: DbConn, db = '') {
  const sid = `rc${Date.now().toString(36)}${++qn}`
  const key = 'rc:' + sid
  tabs.value.push({ key, mountId: nextTabMountId(), kind: 'rcmd', title: '命令行', conn, db: db || conn.database?.replace(/^db/i, '') || '0', sid })
  active.value = key
}
/** Redis 的库里键变了：树上的键数跟着刷新 */
function redisChanged(t: Tab) {
  refreshNode(`c:${t.conn.id}`)
}

// ---- 函数、存储过程

function routineKey(conn: DbConn, db: string, r: DbRoutine) {
  return `rt:${conn.id}:${db}:${r.schema ?? ''}:${r.name}:${r.type}:${r.oid ?? ''}`
}
function openRoutine(conn: DbConn, db: string, r: DbRoutine) {
  const key = routineKey(conn, db, r)
  if (!tabs.value.some((t) => t.key === key)) tabs.value.push({ key, mountId: nextTabMountId(), kind: 'routine', title: r.name, conn, db, schema: r.schema, routine: r })
  active.value = key
}
function dropTabCaches(keys: readonly string[]) {
  for (const key of keys) {
    tabEls.delete(key)
    tabElOwners.delete(key)
    delete refs[key]
    refOwners.delete(key)
  }
}
function migrateTabCaches(oldKey: string, newKey: string, owner: string, evictedKeys: readonly string[]) {
  const prevRef = refs[oldKey]
  const prevEl = tabEls.get(oldKey)
  dropTabCaches([oldKey, ...evictedKeys])
  if (prevRef) {
    refs[newKey] = prevRef
    refOwners.set(newKey, owner)
  }
  if (prevEl) {
    tabEls.set(newKey, prevEl)
    tabElOwners.set(newKey, owner)
  }
}

async function newRoutine(d: TreeData, type: 'function' | 'procedure') {
  const word = type === 'function' ? '函数' : '存储过程'
  const name = await askName(`新建${word}`, `${word}名`)
  if (!name) return
  const mysql = d.conn.kind === 'mysql'
  const id = mysql ? '`' + name.replace(/`/g, '``') + '`' : `"${(d.schema ?? 'public').replace(/"/g, '""')}"."${name.replace(/"/g, '""')}"`
  let sql: string
  if (mysql) {
    sql = type === 'function'
      ? `CREATE FUNCTION ${id}(x INT)\nRETURNS INT\nDETERMINISTIC\nBEGIN\n  RETURN x + 1;\nEND`
      : `CREATE PROCEDURE ${id}(IN x INT)\nBEGIN\n  SELECT x;\nEND`
  } else {
    sql = type === 'function'
      ? `CREATE OR REPLACE FUNCTION ${id}(x integer)\nRETURNS integer\nLANGUAGE plpgsql\nAS $$\nBEGIN\n  RETURN x + 1;\nEND;\n$$`
      : `CREATE OR REPLACE PROCEDURE ${id}(x integer)\nLANGUAGE plpgsql\nAS $$\nBEGIN\n  RAISE NOTICE '%', x;\nEND;\n$$`
  }
  const key = `rt:new:${Date.now().toString(36)}-${++qn}`
  tabs.value.push({ key, mountId: nextTabMountId(), kind: 'routine', title: `新建${word} ${name}`, conn: d.conn, db: d.db!, schema: d.schema, template: sql })
  active.value = key
}
function onRoutineSaved(t: Tab, r: DbRoutine | null) {
  const prevSchema = t.routine?.schema ?? t.schema
  if (r) {
    const oldKey = t.key
    const prevOwner = tabVNodeKey(t)
    const newKey = routineKey(t.conn, t.db, r)
    const res = migrateDbTabKey(tabs.value, active.value, loadedTabs, {
      oldKey,
      newKey,
      patch: (item) => ({ ...item, routine: r, schema: r.schema, title: r.name, template: undefined }),
      nextRev: () => ++tabRev,
    })
    if (res.changed) {
      if (res.migrated) {
        const nextTab = res.tabs.find((x) => x.key === newKey)
        if (nextTab && tabVNodeKey(nextTab) === prevOwner) {
          migrateTabCaches(oldKey, newKey, prevOwner, res.evictedKeys)
        } else {
          dropTabCaches([oldKey, ...res.evictedKeys])
        }
      }
      active.value = res.active
      tabs.value = res.tabs
    }
  }
  const nextSchema = r?.schema ?? prevSchema
  refreshGroup(t.conn, t.db, 'funcs', nextSchema)
  if (prevSchema && nextSchema && prevSchema !== nextSchema) {
    refreshGroup(t.conn, t.db, 'funcs', prevSchema)
  }
}

// ---- 触发器

function triggerKey(conn: DbConn, db: string, tr: DbTrigger) {
  return `trg:${conn.id}:${db}:${tr.schema ?? ''}:${tr.table}:${tr.name}`
}
function openTrigger(conn: DbConn, db: string, tr: DbTrigger) {
  const key = triggerKey(conn, db, tr)
  if (!tabs.value.some((t) => t.key === key)) {
    tabs.value.push({ key, mountId: nextTabMountId(), kind: 'trigger', title: tr.name, conn, db, schema: tr.schema, table: tr.table, trigger: tr })
  }
  active.value = key
}
function refreshDesignTriggers(conn: DbConn, db: string, schema?: string, table?: string) {
  for (const x of tabs.value) {
    if (x.kind !== 'design' || x.conn.id !== conn.id || x.db !== db || !x.table) continue
    if (table && x.table !== table) continue
    if (conn.kind === 'postgres' && schema && (x.schema || 'public') !== schema) continue
    refs[x.key]?.reloadTriggers?.()
  }
}
async function newTrigger(d: { conn: DbConn; db?: string; schema?: string; name?: string; type?: string }, presetTable?: string) {
  const table = presetTable ?? (d.type === 'table' ? d.name : undefined)
  const name = await askName('新建触发器', table ? `为表 ${table} 新建触发器，请填写名称` : '触发器名', table ? `trg_${table}_before_insert` : '')
  if (!name) return
  const sql = buildTriggerTemplate(d.conn.kind === 'postgres' ? 'postgres' : 'mysql', {
    name,
    schema: d.schema,
    table: table || 'your_table',
    timing: 'BEFORE',
    event: 'INSERT',
    orientation: 'ROW',
  })
  const key = `trg:new:${Date.now().toString(36)}-${++qn}`
  tabs.value.push({ key, mountId: nextTabMountId(), kind: 'trigger', title: `新建触发器 ${name}`, conn: d.conn, db: d.db!, schema: d.schema, table, template: sql })
  active.value = key
}
function onTriggerSaved(t: Tab, tr: DbTrigger | null) {
  const prevSchema = t.trigger?.schema ?? t.schema
  const prevTable = t.trigger?.table ?? t.table
  if (tr) {
    const oldKey = t.key
    const prevOwner = tabVNodeKey(t)
    const newKey = triggerKey(t.conn, t.db, tr)
    const res = migrateDbTabKey(tabs.value, active.value, loadedTabs, {
      oldKey,
      newKey,
      patch: (item) => ({ ...item, trigger: tr, schema: tr.schema, table: tr.table, title: tr.name, template: undefined }),
      nextRev: () => ++tabRev,
    })
    if (res.changed) {
      if (res.migrated) {
        const nextTab = res.tabs.find((x) => x.key === newKey)
        if (nextTab && tabVNodeKey(nextTab) === prevOwner) {
          migrateTabCaches(oldKey, newKey, prevOwner, res.evictedKeys)
        } else {
          dropTabCaches([oldKey, ...res.evictedKeys])
        }
      }
      active.value = res.active
      tabs.value = res.tabs
    }
  }
  const nextSchema = tr?.schema ?? prevSchema
  const nextTable = tr?.table ?? prevTable
  refreshGroup(t.conn, t.db, 'triggers', nextSchema)
  refreshDesignTriggers(t.conn, t.db, nextSchema, nextTable)
  if ((prevSchema && nextSchema && prevSchema !== nextSchema) || (prevTable && nextTable && prevTable !== nextTable)) {
    refreshGroup(t.conn, t.db, 'triggers', prevSchema)
    refreshDesignTriggers(t.conn, t.db, prevSchema, prevTable)
  }
}
function onTriggerToggled(t: Tab, tr: DbTrigger) {
  t.trigger = tr
  refreshGroup(t.conn, t.db, 'triggers', tr.schema ?? t.schema)
  refreshDesignTriggers(t.conn, t.db, tr.schema ?? t.schema, tr.table ?? t.table)
}

// ---- 保存的查询（这台电脑上，按连接和库）

async function openSavedQuery(conn: DbConn, db: string, name: string) {
  const open = tabs.value.find((t) => t.kind === 'query' && t.conn.id === conn.id && t.saved === name && t.savedDb === db)
  if (open) return void (active.value = open.key)
  try {
    const r = await dbCall<{ sql: string }>(conn, 'query-load', db, { name })
    const sid = `q${Date.now().toString(36)}${++qn}`
    tabs.value.push({ key: 'q:' + sid, mountId: nextTabMountId(), kind: 'query', title: name, conn, db, sql: r.sql, sid, saved: name, savedDb: db, savedSql: r.sql })
    active.value = 'q:' + sid
    saveTabs()
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '打不开', { type: 'error' })
  }
}
const queryUnsavedDraft = (t: Tab) => isQueryTabUnsavedDraft(t)
const queryDirty = (t: Tab) => isQueryTabDirty(t)
/** 保存查询（Ctrl+S）；as 为 true 是另存为 */
async function saveQueryTab(t: Tab, as: boolean) {
  const update = !!t.saved && !as
  const db = update ? t.savedDb! : t.db
  if (!db) return void ElMessage.warning('先在上面选一个库：查询存在库下面的「查询」里')
  const name = update ? t.saved! : await askName(as ? '另存为' : '保存查询', `名称（存在这台电脑上，${t.conn.name} / ${db} 下面的「查询」里能找到）`, as ? `${t.saved} 副本` : /^查询 \d+$/.test(t.title) ? '' : t.title)
  if (!name) return
  const sql = t.sql ?? ''
  const save = (overwrite: boolean) => dbCall<{ name: string }>(t.conn, 'query-save', db, { name, old: update ? t.saved : undefined, sql, overwrite })
  try {
    let r: { name: string }
    try {
      r = await save(false)
    } catch (e) {
      if (!(e as Error).message.includes('已经有叫')) throw e
      try {
        await ElMessageBox.confirm(`已经有叫「${name}」的查询了，要换成现在的内容吗？`, '保存查询', { type: 'warning', confirmButtonText: '替换', cancelButtonText: '取消' })
      } catch {
        return
      }
      r = await save(true)
    }
    t.saved = r.name
    t.savedDb = db
    t.savedSql = sql
    t.initialSql = undefined
    t.title = r.name
    saveTabs()
    ElMessage.success({ message: '已保存', duration: 1500 })
    refreshGroup(t.conn, db, 'queries')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有保存', { type: 'error' })
  }
}
async function renameSavedQuery(d: TreeData) {
  const name = await askName('重命名查询', '新名称', d.name)
  if (!name || name === d.name) return
  try {
    const r = await dbCall<{ name: string }>(d.conn, 'query-rename', d.db, { old: d.name, name })
    for (const t of tabs.value) {
      if (t.kind === 'query' && t.conn.id === d.conn.id && t.saved === d.name && t.savedDb === d.db) {
        t.saved = r.name
        t.title = r.name
      }
    }
    saveTabs()
    refreshGroup(d.conn, d.db!, 'queries')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有改名', { type: 'error' })
  }
}
async function deleteSavedQuery(d: TreeData) {
  try {
    await ElMessageBox.confirm(`删除保存的查询「${d.name}」？这台电脑上的这个查询文件会删掉（不动数据库）。`, '删除查询', { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' })
  } catch {
    return
  }
  try {
    await dbCall(d.conn, 'query-delete', d.db, { name: d.name })
    // 打开着的标签留着内容，变成没保存的（清除 initialSql，确保即使与模板相同也作为未保存草稿受关闭保护）
    for (const t of tabs.value) {
      if (t.kind === 'query' && t.conn.id === d.conn.id && t.saved === d.name && t.savedDb === d.db) {
        t.saved = t.savedDb = t.savedSql = t.initialSql = undefined
      }
    }
    saveTabs()
    refreshGroup(d.conn, d.db!, 'queries')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有删除', { type: 'error' })
  }
}

// ---- 备份（这台电脑上，就是「导出结构和数据」的 SQL 文件；还原就是执行这个文件）

function backupDb(conn: DbConn, db: string, then?: () => void) {
  startTask(`备份：${conn.name} / ${db}`, ['db', 'backup', conn.id, db], (t) => {
    refreshGroup(conn, db, 'backups')
    if (t.status !== 'ok') return
    const result = (t.data as { result?: { omissions?: string[] } } | undefined)?.result
    if (then && (!result || result.omissions?.length)) {
      ElMessage.error('无法确认保护备份完整，已停止还原')
      return
    }
    ElMessage.success({ message: '备份好了', duration: 3000 })
    then?.()
  })
}
interface RestoreDependency {
  kind: 'view' | 'materialized_view' | 'foreign_key' | 'function' | 'inherited_table' | 'sequence_default'
  object: string
  target: string
  detail?: string
}
interface RestoreCheckResult {
  blocked?: string
  hasCascade?: boolean
  targets: number
  externalDeps?: RestoreDependency[]
}
let checkingRestore = false
function isUserCanceledError(e: unknown): boolean {
  const msg = (e as Error)?.message ?? ''
  return msg.includes('没有填密码') || msg.includes('已取消') || msg === 'cancel'
}
function restoreDepLabel(dep: RestoreDependency): string {
  const tag = dep.kind === 'view'
    ? '外部视图'
    : dep.kind === 'materialized_view'
      ? '外部物化视图'
      : dep.kind === 'function'
        ? '外部函数'
        : dep.kind === 'inherited_table'
          ? '外部继承/分区子表'
          : dep.kind === 'sequence_default'
            ? '外部表序列默认值'
            : '外部外键'
  return `${tag} ${dep.object} → 依赖 ${dep.target}`
}
const preflightState = ref<{ file: string; label: string; done: number; total: number; cancel: () => void } | null>(null)
const preflightOpen = computed({
  get: () => !!preflightState.value,
  set: (v: boolean) => { if (!v) preflightState.value?.cancel() },
})

async function runRestorePreflight(conn: DbConn, db: string | undefined, filePath: string): Promise<RestoreCheckResult> {
  const name = filePath.split(/[\\/]/).pop() || filePath
  const run = dbRun<RestoreCheckResult>(
    conn,
    'backup-check',
    db,
    { file: filePath },
    undefined,
    (p) => {
      if (preflightState.value) {
        preflightState.value = { ...preflightState.value, label: p.label || '预检 SQL 文件', done: p.done, total: p.total }
      }
    },
  )
  preflightState.value = { file: name, label: '正在扫描 SQL 依赖…', done: 0, total: 0, cancel: run.cancel }
  try {
    return await run.done
  } finally {
    preflightState.value = null
  }
}

async function restoreBackup(d: TreeData) {
  if (checkingRestore) return
  checkingRestore = true
  let check: RestoreCheckResult | null = null
  try {
    if (d.file?.path && (d.conn.kind === 'postgres' || d.conn.kind === 'mysql')) {
      try {
        check = await runRestorePreflight(d.conn, d.db, d.file.path)
      } catch (e) {
        if (isUserCanceledError(e)) return
        ElMessage.error('SQL 预检失败，未执行任何语句。' + (e as Error).message)
        return
      }
    }
  } finally {
    checkingRestore = false
  }
  if (check?.blocked) {
    ElMessage.error(check.blocked)
    return
  }
  const deps = check?.externalDeps ?? []
  const first = ref(true)
  const ackDeps = ref(false)
  try {
    await ElMessageBox.confirm(
      // 必须在 render thunk 内部读取 ref 并构建 VNode，否则 ElCheckbox 绑定状态会被冻结！
      () => {
        const blocks: unknown[] = [
          h('p', `把备份「${d.name}」（${humanSize(d.file?.size)}）还原到 ${d.conn.name} 的库 ${d.db}。`),
          h('p', { style: 'margin-top: 8px' }, '备份里有的表会先删掉、再按备份重建，数据回到备份时的样子；函数、视图也按备份重建。备份之外新建且无依赖关系的独立表不受影响；检测到外部依赖会先提示，无法安全执行的外键冲突会阻止还原。还原了不能撤销。'),
        ]
        if (deps.length > 0) {
          const warnTitle = check?.hasCascade
            ? `警告：此旧版备份包含 DROP ... CASCADE，直接还原将连带删除以下 ${deps.length} 项备份之外的依赖对象：`
            : d.conn.kind === 'mysql'
              ? `警告：库中以下 ${deps.length} 项备份之外的对象依赖将被还原的表，继续还原可能破坏引用完整性或产生孤儿行：`
              : `警告：库中以下 ${deps.length} 项备份之外的对象依赖将被还原的表，请先确认影响（非 CASCADE 备份在数据库层仍会被 PostgreSQL 拦截）：`
          blocks.push(
            h('div', { style: 'margin-top: 10px; padding: 8px 10px; border-radius: 6px; background: var(--el-color-warning-light-9); color: var(--el-color-warning-dark-2); font-size: 12px' }, [
              h('div', { style: 'font-weight: 600; margin-bottom: 4px' }, warnTitle),
              ...deps.slice(0, 8).map((dep) => h('div', { class: 'mono' }, `• ${restoreDepLabel(dep)}`)),
              deps.length > 8 ? h('div', `…等共 ${deps.length} 项`) : null,
            ]),
          )
          blocks.push(
            h('div', { style: 'margin-top: 8px' }, [
              h(ElCheckbox, { modelValue: ackDeps.value, 'onUpdate:modelValue': (v: unknown) => (ackDeps.value = !!v) }, () => '我已知晓上述外部对象将受影响，仍要继续还原'),
            ]),
          )
        }
        blocks.push(
          h('div', { style: 'margin-top: 8px' }, [
            h(ElCheckbox, { modelValue: first.value, 'onUpdate:modelValue': (v: unknown) => (first.value = !!v) }, () => '还原前先把现在的数据备份一次（推荐）'),
          ]),
        )
        return h('div', blocks as any)
      },
      '还原备份',
      {
        confirmButtonText: '还原',
        cancelButtonText: '取消',
        type: 'warning',
        beforeClose: (action, _instance, done) => {
          if (action === 'confirm' && deps.length > 0 && !ackDeps.value) {
            ElMessage.warning('请先勾选确认知晓外部依赖影响，再执行还原')
            return
          }
          done()
        },
      },
    )
  } catch {
    return
  }
  const restore = () => startTask(`还原备份：${d.conn.name} / ${d.db} ← ${d.name}`, ['db', 'import-sql', d.conn.id, d.db ?? ''], (t) => {
    if (t.status === 'ok') ElMessage.success({ message: '还原好了', duration: 3000 })
    refreshNode(`d:${d.conn.id}:${d.db}`)
    for (const x of tabs.value) if (x.kind === 'table' && x.conn.id === d.conn.id && x.db === d.db) refs[x.key]?.reload?.()
  }, { FERRY_DB_REQ: JSON.stringify({ file: d.file!.path, allowExternalDeps: ackDeps.value }) })
  if (first.value) backupDb(d.conn, d.db!, restore)
  else restore()
}
async function deleteBackup(d: TreeData) {
  try {
    await ElMessageBox.confirm(`删除备份「${d.name}」（${humanSize(d.file?.size)}）？删了就找不回来。`, '删除备份', { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' })
  } catch {
    return
  }
  try {
    await dbCall(d.conn, 'backup-delete', d.db, { name: d.name })
    refreshGroup(d.conn, d.db!, 'backups')
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有删除', { type: 'error' })
  }
}
/** 打开查询、备份所在的文件夹 */
async function revealFiles(d: TreeData) {
  let path = d.file?.path
  if (!path) {
    try {
      path = (await dbCall<{ dir: string }>(d.conn, d.group === 'backups' || d.type === 'backup' ? 'backups' : 'queries', d.db)).dir
    } catch (e) {
      return void ElMessage.error((e as Error).message)
    }
  }
  if (!(await reveal(path).catch(() => false))) void ElMessageBox.alert(path, '文件在这里', { type: 'info' })
}

async function closeTab(key: string) {
  await closeTabs([key])
}
/** 关闭几个标签；其中有没保存的改动时先问一次 */
async function closeTabs(keys: string[]) {
  const list = tabs.value.filter((t) => keys.includes(t.key))
  if (!list.length) return
  const dirty = list.filter((t) => refs[t.key]?.hasChanges?.() || queryDirty(t))
  if (dirty.length) {
    try {
      await ElMessageBox.confirm(`${dirty.map((t) => `「${t.title}」`).join('、')}里有没保存的改动，关掉就没了。`, '关闭标签', { type: 'warning', confirmButtonText: '关闭', cancelButtonText: '不关' })
    } catch {
      return
    }
  }
  const before = tabs.value.findIndex((t) => t.key === active.value)
  tabs.value = tabs.value.filter((t) => !keys.includes(t.key))
  for (const k of keys) {
    delete refs[k]
    refOwners.delete(k)
    loadedTabs.delete(k)
    tabEls.delete(k)
    tabElOwners.delete(k)
  }
  if (!tabs.value.some((t) => t.key === active.value)) active.value = tabs.value[Math.min(Math.max(before, 0), tabs.value.length - 1)]?.key ?? ''
  saveTabs()
}

// ---------------------------------------------------------------- 标签栏滚动与拖拽排序

const tabsScrollEl = ref<HTMLElement>()
const tabsNavEl = ref<HTMLElement>()
const tabEls = new Map<string, HTMLElement>()
const tabElOwners = new Map<string, string>()
const tabScrollState = reactive({ overflow: false, canPrev: false, canNext: false })
let tabsResizeObs: ResizeObserver | null = null

function setTabEl(key: string, owner: string, el: HTMLElement | null) {
  if (el) {
    tabEls.set(key, el)
    tabElOwners.set(key, owner)
  } else if (tabElOwners.get(key) === owner) {
    tabEls.delete(key)
    tabElOwners.delete(key)
  }
}

function updateTabsScroll() {
  const el = tabsScrollEl.value
  if (!el) {
    tabScrollState.overflow = false
    tabScrollState.canPrev = false
    tabScrollState.canNext = false
    return
  }
  const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth)
  tabScrollState.overflow = maxScroll > 1
  tabScrollState.canPrev = el.scrollLeft > 1
  tabScrollState.canNext = el.scrollLeft < maxScroll - 1
}

function scrollTabsBy(direction: -1 | 1) {
  const el = tabsScrollEl.value
  if (!el) return
  const step = Math.max(120, Math.floor(el.clientWidth * 0.75))
  el.scrollTo({ left: el.scrollLeft + direction * step, behavior: 'smooth' })
}

async function scrollActiveTabIntoView() {
  await nextTick()
  const scrollEl = tabsScrollEl.value
  const tabEl = active.value ? tabEls.get(active.value) : undefined
  if (!scrollEl || !tabEl) return
  const borderLeft = tabsNavEl.value?.clientLeft ?? 0
  const left = tabEl.offsetLeft + borderLeft
  const right = left + tabEl.offsetWidth
  if (left < scrollEl.scrollLeft) {
    scrollEl.scrollLeft = Math.max(0, left - 4)
  } else if (right > scrollEl.scrollLeft + scrollEl.clientWidth) {
    scrollEl.scrollLeft = right - scrollEl.clientWidth + 4
  }
  updateTabsScroll()
}

function onTabsWheel(e: WheelEvent) {
  const el = tabsScrollEl.value
  if (!el || el.scrollWidth <= el.clientWidth + 1) return
  if (e.ctrlKey || e.metaKey) return
  const raw = e.deltaX !== 0 ? e.deltaX : e.deltaY
  if (!raw) return
  const scale = e.deltaMode === WheelEvent.DOM_DELTA_LINE ? 16
    : e.deltaMode === WheelEvent.DOM_DELTA_PAGE ? el.clientWidth : 1
  const prev = el.scrollLeft
  el.scrollLeft += raw * scale
  if (el.scrollLeft !== prev || !e.deltaX) e.preventDefault()
  updateTabsScroll()
}

const DRAG_THRESHOLD = 5
const dragState = reactive<{ key: string | null; offsetX: number }>({ key: null, offsetX: 0 })
let dragPending: {
  key: string
  pointerId: number
  startClientX: number
  lastClientX: number
  grabOffsetX: number
  draggedWidth: number
  originalOrder: string[]
  moved: boolean
  active: boolean
} | null = null
let dragAutoScrollRaf = 0
let dragReorderPending = false
const flipCleanups = new Map<HTMLElement, number>()

function clearSiblingFlip(el?: HTMLElement) {
  if (el) {
    const timer = flipCleanups.get(el)
    if (timer !== undefined) {
      window.clearTimeout(timer)
      flipCleanups.delete(el)
    }
    el.style.transition = ''
    el.style.transform = ''
    return
  }
  for (const [node, timer] of flipCleanups) {
    window.clearTimeout(timer)
    node.style.transition = ''
    node.style.transform = ''
  }
  flipCleanups.clear()
}

function animateSiblingFlip(draggedKey: string, beforeLeft: Map<string, number>) {
  const movedEls: { el: HTMLElement; delta: number }[] = []
  for (const t of tabs.value) {
    if (t.key === draggedKey) continue
    const el = tabEls.get(t.key)
    const oldLeft = beforeLeft.get(t.key)
    if (!el || oldLeft === undefined) continue
    const delta = oldLeft - el.offsetLeft
    if (Math.abs(delta) < 0.5) continue
    clearSiblingFlip(el)
    el.style.transition = 'none'
    el.style.transform = `translateX(${delta}px)`
    movedEls.push({ el, delta })
  }
  if (!movedEls.length) return
  // 触发一次同步回流，使下一帧 transition 生效
  void movedEls[0].el.offsetWidth
  for (const { el } of movedEls) {
    el.style.transition = 'transform 160ms cubic-bezier(0.2, 0, 0, 1)'
    el.style.transform = ''
    const timer = window.setTimeout(() => clearSiblingFlip(el), 200)
    flipCleanups.set(el, timer)
  }
}

function stopDragAutoScroll() {
  if (dragAutoScrollRaf) {
    cancelAnimationFrame(dragAutoScrollRaf)
    dragAutoScrollRaf = 0
  }
}

function stepDragAutoScroll() {
  dragAutoScrollRaf = 0
  if (!dragPending?.active) return
  const scrollEl = tabsScrollEl.value
  if (!scrollEl || scrollEl.scrollWidth <= scrollEl.clientWidth + 1) return
  const sr = scrollEl.getBoundingClientRect()
  const speed = edgeScrollSpeed(dragPending.lastClientX, sr.left, sr.right)
  if (!speed) return
  const prev = scrollEl.scrollLeft
  scrollEl.scrollLeft += speed
  if (scrollEl.scrollLeft !== prev) {
    updateTabsScroll()
    updateTabDragPosition()
  }
  dragAutoScrollRaf = requestAnimationFrame(stepDragAutoScroll)
}

function ensureDragAutoScroll() {
  if (dragAutoScrollRaf || !dragPending?.active) return
  const scrollEl = tabsScrollEl.value
  if (!scrollEl || scrollEl.scrollWidth <= scrollEl.clientWidth + 1) return
  const sr = scrollEl.getBoundingClientRect()
  if (edgeScrollSpeed(dragPending.lastClientX, sr.left, sr.right) !== 0) {
    dragAutoScrollRaf = requestAnimationFrame(stepDragAutoScroll)
  }
}

function computeDraggedLeft(clientX: number, grabOffsetX: number, draggedWidth: number): number | null {
  const navEl = tabsNavEl.value
  if (!navEl) return null
  const navRect = navEl.getBoundingClientRect()
  const contentX = clientX - navRect.left - navEl.clientLeft
  const maxLeft = Math.max(0, navEl.clientWidth - draggedWidth)
  return Math.max(0, Math.min(maxLeft, contentX - grabOffsetX))
}

function updateTabDragPosition() {
  if (!dragPending?.active) return
  const tabEl = tabEls.get(dragPending.key)
  if (!tabEl) return

  const draggedWidth = tabEl.offsetWidth || dragPending.draggedWidth
  const grabOffsetX = Math.min(dragPending.grabOffsetX, draggedWidth)
  const draggedLeft = computeDraggedLeft(dragPending.lastClientX, grabOffsetX, draggedWidth)
  if (draggedLeft === null) return
  dragState.offsetX = draggedLeft - tabEl.offsetLeft

  if (dragReorderPending) return
  const fromIndex = tabs.value.findIndex((t) => t.key === dragPending!.key)
  if (fromIndex < 0) return

  const spans = tabs.value.map((t) => {
    const el = tabEls.get(t.key)
    return { left: el?.offsetLeft ?? 0, width: el?.offsetWidth ?? 0 }
  })
  const toIndex = resolveTabDropIndex(spans, fromIndex, draggedLeft, draggedWidth)
  if (toIndex === fromIndex) return

  const beforeLeft = new Map<string, number>()
  for (const t of tabs.value) {
    const el = tabEls.get(t.key)
    if (el) beforeLeft.set(t.key, el.offsetLeft)
  }

  const draggedKey = dragPending.key
  dragPending.moved = true
  dragReorderPending = true
  tabs.value = moveTab(tabs.value, fromIndex, toIndex)

  void nextTick(() => {
    dragReorderPending = false
    if (dragPending?.active && dragPending.key === draggedKey) {
      const nextTabEl = tabEls.get(draggedKey)
      const nextWidth = nextTabEl?.offsetWidth || dragPending.draggedWidth
      const nextGrab = Math.min(dragPending.grabOffsetX, nextWidth)
      const nextDraggedLeft = computeDraggedLeft(dragPending.lastClientX, nextGrab, nextWidth)
      if (nextTabEl && nextDraggedLeft !== null) {
        dragState.offsetX = nextDraggedLeft - nextTabEl.offsetLeft
      }
      animateSiblingFlip(draggedKey, beforeLeft)
    }
  })
}

function onTabDragMove(ev: PointerEvent) {
  if (!dragPending || ev.pointerId !== dragPending.pointerId) return
  dragPending.lastClientX = ev.clientX
  if (!dragPending.active) {
    if (Math.abs(ev.clientX - dragPending.startClientX) < DRAG_THRESHOLD) return
    const tabEl = tabEls.get(dragPending.key)
    if (!tabEl) {
      finishTabDrag(false)
      return
    }
    const rect = tabEl.getBoundingClientRect()
    dragPending.active = true
    dragPending.grabOffsetX = Math.max(0, Math.min(rect.width, dragPending.startClientX - rect.left))
    dragPending.draggedWidth = rect.width
    dragState.key = dragPending.key
    document.body.style.userSelect = 'none'
  }
  ev.preventDefault()
  updateTabDragPosition()
  ensureDragAutoScroll()
}

function onTabDragUp(ev: PointerEvent) {
  if (!dragPending || ev.pointerId !== dragPending.pointerId) return
  finishTabDrag(false)
}

function onTabDragKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && dragPending?.active) {
    ev.preventDefault()
    ev.stopPropagation()
    finishTabDrag(true)
  }
}

function onTabDragBlur() {
  finishTabDrag(false)
}

function finishTabDrag(cancel: boolean) {
  stopDragAutoScroll()
  window.removeEventListener('pointermove', onTabDragMove)
  window.removeEventListener('pointerup', onTabDragUp)
  window.removeEventListener('pointercancel', onTabDragUp)
  window.removeEventListener('blur', onTabDragBlur)
  window.removeEventListener('keydown', onTabDragKeydown, true)
  document.body.style.userSelect = ''
  clearSiblingFlip()

  const cur = dragPending
  dragPending = null
  dragReorderPending = false
  dragState.key = null
  dragState.offsetX = 0
  if (!cur) return

  if (cancel && cur.moved) {
    const byKey = new Map(tabs.value.map((t) => [t.key, t]))
    const restored = cur.originalOrder.map((k) => byKey.get(k)).filter((t): t is Tab => !!t)
    for (const t of tabs.value) {
      if (!cur.originalOrder.includes(t.key)) restored.push(t)
    }
    tabs.value = restored
  } else if (cur.moved) {
    saveTabs()
  }
  if (cur.active) {
    void nextTick(() => {
      updateTabsScroll()
      void scrollActiveTabIntoView()
    })
  }
}

function onTabPointerDown(e: PointerEvent, key: string) {
  if (e.button !== 0) return
  if ((e.target as HTMLElement | null)?.closest('.tab-close')) return
  tabMenu.value = null
  offTabMenu?.()
  active.value = key
  if (tabs.value.length <= 1) return

  finishTabDrag(false)
  dragPending = {
    key,
    pointerId: e.pointerId,
    startClientX: e.clientX,
    lastClientX: e.clientX,
    grabOffsetX: 0,
    draggedWidth: 0,
    originalOrder: tabs.value.map((t) => t.key),
    moved: false,
    active: false,
  }
  window.addEventListener('pointermove', onTabDragMove)
  window.addEventListener('pointerup', onTabDragUp)
  window.addEventListener('pointercancel', onTabDragUp)
  window.addEventListener('blur', onTabDragBlur)
  window.addEventListener('keydown', onTabDragKeydown, true)
}

function onTabKeydown(e: KeyboardEvent, index: number, key: string) {
  if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
    e.preventDefault()
    const n = tabs.value.length
    if (!n) return
    const nextIdx = (index + (e.key === 'ArrowLeft' ? -1 : 1) + n) % n
    const nextKey = tabs.value[nextIdx].key
    active.value = nextKey
    void nextTick(() => tabEls.get(nextKey)?.focus({ preventScroll: true }))
  } else if (e.key === 'Delete' || e.key === 'Backspace') {
    e.preventDefault()
    void closeTab(key)
  }
}

watch(active, (key) => {
  if (key) loadedTabs.add(key)
  if (!dragState.key) void scrollActiveTabIntoView()
}, { immediate: true })

watch(() => tabs.value.map((t) => `${t.key}:${tabLabel(t)}`).join('|'), () => {
  void nextTick(updateTabsScroll)
})

watch([tabsScrollEl, tabsNavEl], ([scrollEl, navEl]) => {
  tabsResizeObs?.disconnect()
  tabsResizeObs = null
  if (!scrollEl || typeof ResizeObserver === 'undefined') return
  tabsResizeObs = new ResizeObserver(() => updateTabsScroll())
  tabsResizeObs.observe(scrollEl)
  if (navEl) tabsResizeObs.observe(navEl)
  void nextTick(updateTabsScroll)
})

// 标签上的右键菜单
const tabMenu = ref<{ x: number; y: number; z: number; key: string } | null>(null)
const tabMenuEl = ref<HTMLElement>()
let offTabMenu: (() => void) | null = null
async function fitTabMenu() {
  await nextTick()
  const m = tabMenu.value
  const el = tabMenuEl.value
  if (!m || !el) return
  const r = el.getBoundingClientRect()
  const w = el.offsetWidth || r.width
  const h = el.offsetHeight || r.height
  m.x = Math.max(4, Math.min(m.x, window.innerWidth - w - 4))
  m.y = Math.max(4, Math.min(m.y, window.innerHeight - h - 4))
}
function openTabMenu(e: MouseEvent, key: string) {
  if (!tabs.value.some((t) => t.key === key)) return
  e.preventDefault()
  finishTabDrag(false)
  offTabMenu?.()
  tabMenu.value = { x: e.clientX, y: e.clientY, z: nextOverlayZIndex(), key }
  offTabMenu = closeOnOutside((t) => !!tabMenuEl.value?.contains(t), () => { tabMenu.value = null })
  void fitTabMenu()
}
const tabMenuItems = computed(() => {
  const m = tabMenu.value
  if (!m) return []
  const i = tabs.value.findIndex((t) => t.key === m.key)
  const n = tabs.value.length
  return [
    { k: 'close', t: '关闭' },
    { k: 'others', t: '关闭其他标签', off: n <= 1 },
    { k: 'left', t: '关闭左侧标签', off: i <= 0 },
    { k: 'right', t: '关闭右侧标签', off: i >= n - 1 },
    { k: 'all', t: '关闭全部标签', sep: true },
  ]
})
function tabMenuDo(k: string) {
  const m = tabMenu.value
  tabMenu.value = null
  offTabMenu?.()
  if (!m) return
  const i = tabs.value.findIndex((t) => t.key === m.key)
  const keys = tabs.value.map((t) => t.key)
  const pick = { close: [m.key], others: keys.filter((k) => k !== m.key), left: keys.slice(0, i), right: keys.slice(i + 1), all: keys }[k] ?? []
  void closeTabs(pick)
}
const whatLabel: Record<DbObjWhat, string> = { all: '对象', table: '表', view: '视图', func: '函数', trigger: '触发器', query: '查询', backup: '备份' }
function tabLabel(t: Tab) {
  if (t.kind === 'objects') return `${whatLabel[t.what ?? 'all']} · ${t.db}${t.schema ? '.' + t.schema : ''}`
  if (t.kind === 'redis' || t.kind === 'rcmd') return `${t.title} · ${t.conn.name}`
  if (t.kind === 'query') return `${t.title}${queryDirty(t) ? ' *' : ''}${t.db ? ' · ' + t.db : ''}`
  return t.title
}
function tabTip(t: Tab) {
  const where = `${t.conn.name}${t.db ? ' / ' + t.db : ''}${t.schema ? ' / ' + t.schema : ''}${t.table ? ' / ' + t.table : ''}`
  if (t.kind === 'query' && t.saved) return `${where}\n保存的查询「${t.saved}」（${t.savedDb}）${queryDirty(t) ? '，改了还没保存（Ctrl+S）' : ''}`
  if (t.kind === 'query' && queryUnsavedDraft(t)) return `${where}\n未保存的查询草稿（Ctrl+S 保存）`
  return where
}

function onDesignSaved(t: Tab, name: string, schema?: string) {
  const effSchema = schema ?? t.schema
  // 刷新树里这个库的表
  refreshGroup(t.conn, t.db, 'tables', effSchema)
  if (t.table && t.table !== name) {
    // 设计器内将表重命名：先同步已打开的表标签（避免重载已不存在的旧表名并留下失效标签），再关闭设计标签并切到新表标签
    syncRenamedTabs(t.conn.id, t.db, effSchema, t.table, name, t.key, false)
    void closeTab(t.key).then(() => openTable({ conn: t.conn, db: t.db, schema: effSchema, name, type: 'table' }))
    return
  }
  for (const x of tabs.value) {
    if (x.kind === 'table' && x.conn.id === t.conn.id && x.db === t.db && (x.schema ?? '') === (effSchema ?? '') && x.table === name) {
      refs[x.key]?.reload?.()
    }
  }
  if (!t.table) {
    void closeTab(t.key).then(() => openTable({ conn: t.conn, db: t.db, schema: effSchema, name, type: 'table' }))
  }
}

// 标签恢复独立于执行历史。未开启恢复时，编辑器内容只留在当前窗口。
let saveTimer = 0
function flushSaveTabs() {
  if (saveTimer) {
    clearTimeout(saveTimer)
    saveTimer = 0
  }
  const qs = tabs.value.filter((t) => t.kind === 'query' && queryHistory(t.conn.id).drafts).map((t) => ({ conn: t.conn.id, db: t.db, sql: t.sql ?? '', title: t.title, saved: t.saved, savedDb: t.savedDb, savedSql: t.savedSql, initialSql: t.initialSql }))
  try { localStorage.setItem(queryTabsKey, JSON.stringify(qs)) } catch { ElMessage.warning('查询标签未能保存到本机') }
}
function saveTabs() {
  clearTimeout(saveTimer)
  saveTimer = window.setTimeout(() => {
    saveTimer = 0
    flushSaveTabs()
  }, 500)
}
function restoreTabs() {
  try {
    const qs = JSON.parse(localStorage.getItem(queryTabsKey) || '[]') as { conn: string; db: string; sql: string; title: string; saved?: string; savedDb?: string; savedSql?: string; initialSql?: string }[]
    for (const q of qs) {
      const conn = dbConns.value.find((c) => c.id === q.conn)
      if (!conn) continue
      // 沿用已经存在的标签，避免升级时丢失尚未手动保存的草稿。
      if (!queryHistory(q.conn).drafts) setDrafts(queryHistory(q.conn), true)
      const sid = `q${Date.now().toString(36)}${++qn}`
      tabs.value.push({ key: 'q:' + sid, mountId: nextTabMountId(), kind: 'query', title: q.title || nextQueryTitle(tabs.value.map((t) => t.title)), conn, db: q.db, sql: q.sql, sid, saved: q.saved, savedDb: q.savedDb, savedSql: q.savedSql, initialSql: q.initialSql })
    }
    if (tabs.value.length && !active.value) active.value = tabs.value[0].key
  } catch { /* 没有存过 */ }
}

// ---------------------------------------------------------------- 右键菜单

// 右键菜单：点菜单外面（含右键别处）、按 Esc、滚动时关闭；靠近窗口边时挪进来
const menuEl = ref<HTMLElement>()
let offMenu: (() => void) | null = null
async function fitMenu() {
  await nextTick()
  const m = menu.value
  const el = menuEl.value
  if (!m || !el) return
  const r = el.getBoundingClientRect()
  const w = el.offsetWidth || r.width
  const h = el.offsetHeight || r.height
  m.x = Math.max(4, Math.min(m.x, window.innerWidth - w - 4))
  m.y = Math.max(4, Math.min(m.y, window.innerHeight - h - 4))
}
onBeforeUnmount(() => {
  offMenu?.()
  offTabMenu?.()
  finishTabDrag(false)
  tabsResizeObs?.disconnect()
  tabsResizeObs = null
})

const menu = ref<{ x: number; y: number; z: number; d: TreeData } | null>(null)
function onContext(e: MouseEvent, d: TreeData) {
  if (d.type === 'none') return
  e.preventDefault()
  menu.value = { x: e.clientX, y: e.clientY, z: nextOverlayZIndex(), d }
  offMenu?.()
  offMenu = closeOnOutside((t) => !!menuEl.value?.contains(t), () => { menu.value = null })
  void fitMenu()
}
const menuItems = computed<{ k: string; t: string; sep?: boolean; off?: boolean; danger?: boolean }[]>(() => {
  const d = menu.value?.d
  if (!d) return []
  const ro = d.conn.readOnly
  const caps = dbCapabilities[d.conn.kind]
  if (caps.limitedDesktop && d.type !== 'savedq' && !(d.type === 'grp' && d.group === 'queries')) {
    const query = caps.sql ? [{ k: 'query', t: '新建查询' }] : []
    switch (d.type) {
      case 'conn':
        return [
          ...query, { k: 'refresh', t: '刷新' },
          { k: 'edit', t: '修改连接…', sep: true }, { k: 'copy', t: '复制一份连接…' },
          { k: 'close', t: '断开', off: !dbOpened[d.conn.id] }, { k: 'remove', t: '删除连接', danger: true, sep: true },
        ]
      case 'db':
        return [...query, { k: 'refresh', t: '刷新' }, { k: 'close-db', t: '关闭库', off: !isDbOpened(d.conn.id, d.db!) }, { k: 'copy-name', t: '复制库名' }]
      case 'schema':
        return [...query, { k: 'refresh', t: '刷新' }, { k: 'copy-name', t: '复制模式名' }]
      case 'grp':
        return [{ k: 'refresh', t: '刷新' }]
      default:
        return [{ k: 'open', t: '打开' }, { k: 'copy-name', t: '复制名称' },
          ...(caps.sql ? [{ k: 'select', t: '新建查询（SELECT）' }, { k: 'export-csv', t: '导出数据为 CSV' }, { k: 'export-csv-null', t: exportLabels['csv-null'] }] : []),
        ]
    }
  }
  if (d.conn.kind === 'redis') {
    if (d.type === 'conn') {
      return [
        { k: 'rcmd', t: '命令行' }, { k: 'refresh', t: '刷新' },
        { k: 'edit', t: '修改连接…', sep: true }, { k: 'copy', t: '复制一份连接…' }, { k: 'close', t: '断开', off: !dbOpened[d.conn.id] }, { k: 'remove', t: '删除连接', danger: true, sep: true },
      ]
    }
    return [
      { k: 'open', t: '打开' }, { k: 'rcmd', t: '命令行' }, { k: 'new-key', t: '新建键…', off: ro },
      { k: 'flushdb', t: '清空这个库…', danger: true, off: ro, sep: true },
    ]
  }
  switch (d.type) {
    case 'conn':
      return [
        { k: 'query', t: '新建查询' }, { k: 'refresh', t: '刷新' }, { k: 'create-db', t: '新建库…', off: ro },
        { k: 'clone-instance', t: '实例物理克隆…', sep: true },
        { k: 'edit', t: '修改连接…', sep: true }, { k: 'copy', t: '复制一份连接…' }, { k: 'close', t: '断开', off: !dbOpened[d.conn.id] }, { k: 'remove', t: '删除连接', danger: true, sep: true },
      ]
    case 'db':
      return [
        { k: 'query', t: '新建查询' }, { k: 'new-table', t: '新建表…', off: ro }, ...(d.conn.kind === 'postgres' ? [{ k: 'create-schema', t: '新建模式…', off: ro }] : []), { k: 'refresh', t: '刷新' },
        { k: 'close-db', t: '关闭库', off: !isDbOpened(d.conn.id, d.db!) },
        ...(!d.system ? [{ k: 'migrate', t: '数据库迁移…', sep: true }] : []),
        { k: 'export-struct', t: '导出全部表的结构', sep: true }, { k: 'export-dump', t: '导出全部表的结构和数据' }, { k: 'import-sql', t: '执行 SQL 文件…', off: ro },
        { k: 'backup', t: '新建备份（存在这台电脑上）', sep: true },
        { k: 'copy-name', t: '复制库名', sep: true }, { k: 'drop-db', t: '删除库…', danger: true, off: ro, sep: true },
      ]
    case 'schema':
      return [
        { k: 'query', t: '新建查询' }, { k: 'new-table', t: '新建表…', off: ro }, { k: 'refresh', t: '刷新' },
        { k: 'export-struct', t: '导出全部表的结构', sep: true }, { k: 'export-dump', t: '导出全部表的结构和数据' }, { k: 'import-sql', t: '执行 SQL 文件…', off: ro },
        { k: 'copy-name', t: '复制模式名', sep: true },
      ]
    case 'grp':
      switch (d.group) {
        case 'tables': return [{ k: 'new-table', t: '新建表…', off: ro }, { k: 'refresh', t: '刷新' }]
        case 'views': return [{ k: 'new-view', t: '新建视图…', off: ro }, { k: 'refresh', t: '刷新' }]
        case 'funcs': return [{ k: 'new-func', t: '新建函数…', off: ro }, { k: 'new-proc', t: '新建存储过程…', off: ro }, { k: 'refresh', t: '刷新' }]
        case 'triggers': return [{ k: 'new-trigger', t: '新建触发器…', off: ro }, { k: 'refresh', t: '刷新' }]
        case 'queries': return [{ k: 'query', t: '新建查询' }, { k: 'refresh', t: '刷新' }, { k: 'reveal', t: '打开所在文件夹', sep: true }]
        default: return [{ k: 'backup', t: '新建备份' }, { k: 'refresh', t: '刷新' }, { k: 'reveal', t: '打开所在文件夹', sep: true }]
      }
    case 'func':
      return [
        { k: 'open', t: '打开' }, { k: 'run', t: '运行（在查询窗口里）' }, { k: 'copy-name', t: '复制名称', sep: true },
        { k: 'drop-routine', t: d.routine?.type === 'procedure' ? '删除存储过程…' : '删除函数…', danger: true, off: ro, sep: true },
      ]
    case 'trigger':
      return [
        { k: 'open', t: '打开' },
        ...(d.trigger?.table ? [{ k: 'open-trigger-table', t: `设计所属表（${d.trigger.table}）`, off: ro }] : []),
        ...(d.conn.kind === 'postgres'
          ? [{ k: d.trigger?.enabled === false ? 'enable-trigger' : 'disable-trigger', t: d.trigger?.enabled === false ? '启用触发器…' : '禁用触发器…', off: ro, sep: true }]
          : []),
        { k: 'copy-name', t: '复制名称', sep: d.conn.kind !== 'postgres' },
        { k: 'drop-trigger', t: '删除触发器…', danger: true, off: ro, sep: true },
      ]
    case 'savedq':
      return [
        { k: 'open', t: '打开' }, { k: 'rename-query', t: '重命名…' }, { k: 'copy-name', t: '复制名称' }, { k: 'reveal', t: '打开所在文件夹', sep: true },
        { k: 'delete-query', t: '删除…', danger: true, sep: true },
      ]
    case 'backup':
      return [
        { k: 'restore', t: '还原…', off: ro }, { k: 'reveal', t: '打开所在文件夹', sep: true },
        { k: 'delete-backup', t: '删除…', danger: true, sep: true },
      ]
    default:
      return [
        { k: 'open', t: '打开' }, ...(d.type === 'table' ? [{ k: 'design', t: '设计表', off: ro }, { k: 'new-trigger', t: '新建触发器…', off: ro }] : []), { k: 'select', t: '新建查询（SELECT）' },
        { k: 'rename', t: '重命名…', off: ro, sep: true }, { k: 'copy-name', t: '复制名称' },
        ...(d.type === 'table' ? [{ k: 'migrate', t: '数据库迁移…', sep: true }] : []),
        ...(d.type === 'table' ? [{ k: 'export-struct', t: '导出结构', sep: true }, { k: 'export-dump', t: '导出结构和数据' }] : [{ k: 'export-struct', t: '导出视图定义', sep: true }]),
        { k: 'export-csv', t: '导出数据为 CSV' }, { k: 'export-csv-null', t: exportLabels['csv-null'] },
        { k: 'export-insert', t: '导出数据为 SQL（INSERT）' },
        ...(d.type === 'table' ? [{ k: 'import-csv', t: '导入 CSV…', off: ro }] : []),
        ...(d.type === 'table' ? [{ k: 'truncate', t: '清空表…', danger: true, off: ro, sep: true }, { k: 'drop-table', t: '删除表…', danger: true, off: ro }] : [{ k: 'drop-view', t: '删除视图…', danger: true, off: ro, sep: true }]),
      ]
  }
})

function quoteId(conn: DbConn, s: string) {
  if (conn.kind === 'sqlserver') return '[' + s.replace(/]/g, ']]') + ']'
  if (conn.kind === 'clickhouse') return '`' + s.replace(/\\/g, '\\\\').replace(/`/g, '\\`') + '`'
  return conn.kind === 'mysql' ? '`' + s.replace(/`/g, '``') + '`' : '"' + s.replace(/"/g, '""') + '"'
}
function qualified(d: TreeData) {
  if (d.conn.kind === 'clickhouse') return `${quoteId(d.conn, d.db!)}.${quoteId(d.conn, d.name!)}`
  if (d.conn.kind === 'mysql') return quoteId(d.conn, d.name!)
  if (d.conn.kind === 'sqlserver') return `${quoteId(d.conn, d.schema || 'dbo')}.${quoteId(d.conn, d.name!)}`
  return d.schema && d.schema !== defaultSchemaOf(d.conn) ? `${quoteId(d.conn, d.schema)}.${quoteId(d.conn, d.name!)}` : quoteId(d.conn, d.name!)
}

async function runOp(d: TreeData, op: string, args: string[], title: string, refresh: string, db = d.db): Promise<boolean> {
  try {
    const plan = await dbCall<{ sql: string[] }>(d.conn, 'op', db, { op, args, schema: d.schema })
    if (!(await confirmSql(d.conn, title, plan.sql))) return false
    const r = await dbCall<{ results: DbResult[] }>(d.conn, 'exec', db, { stmts: plan.sql })
    const bad = r.results.find((x) => x.error)
    if (bad) {
      void ElMessageBox.alert(bad.error, '没有成功', { type: 'error' })
      return false
    }
    ElMessage.success('完成')
    refreshNode(refresh)
    return true
  } catch (e) {
    void ElMessageBox.alert((e as Error).message, '没有成功', { type: 'error' })
    return false
  }
}

async function askName(title: string, label: string, value = ''): Promise<string | null> {
  try {
    const r = await ElMessageBox.prompt(label, title, { inputValue: value, confirmButtonText: '确定', cancelButtonText: '取消', inputValidator: (v) => (!!v?.trim() || '请填名称') })
    return (r as { value: string }).value.trim()
  } catch {
    return null
  }
}

// 执行 SQL 文件：边读边执行（支持 .sql / .sql.gz，文件可以很大），任务面板里看进度、可以停止
async function importSql(d: Pick<TreeData, 'conn' | 'db'> & { id?: string }) {
  const file = await pickFile('选择要执行的 SQL 文件', 'SQL 文件', ['sql', 'gz', 'txt'])
  if (!file) return
  let check: RestoreCheckResult | null = null
  if (d.conn.kind === 'postgres' || d.conn.kind === 'mysql') {
    try {
      check = await runRestorePreflight(d.conn, d.db, file)
    } catch (e) {
      if (isUserCanceledError(e)) return
      ElMessage.error('SQL 预检失败，未执行任何语句。' + (e as Error).message)
      return
    }
  }
  if (check?.blocked) {
    ElMessage.error(check.blocked)
    return
  }
  const deps = check?.externalDeps ?? []
  const cont = ref(false)
  const batch = ref(false)
  const ackDeps = ref(false)
  try {
    await ElMessageBox.confirm(() => h('div', { class: 'import-sql' }, [
      h('p', `在 ${d.conn.name} 的库 ${d.db} 里执行：`),
      h('p', { class: 'mono', style: 'word-break: break-all' }, file),
      h('p', { style: 'margin-top: 8px' }, '已提交的改动会保留。Ferry 导出的结构 SQL 会先删掉同名的表再重建。支持 UTF-8 / GBK 自动识别及 PostgreSQL COPY 格式。'),
      deps.length > 0
        ? h('div', { style: 'margin-top: 8px; padding: 8px 10px; border-radius: 6px; background: var(--el-color-warning-light-9); color: var(--el-color-warning-dark-2); font-size: 12px' }, [
          h('div', { style: 'font-weight: 600; margin-bottom: 4px' }, `警告：该 SQL 文件将删除被以下 ${deps.length} 项库内外部对象依赖的表或视图：`),
          ...deps.slice(0, 8).map((dep) => h('div', { class: 'mono' }, `• ${restoreDepLabel(dep)}`)),
          deps.length > 8 ? h('div', `…等共 ${deps.length} 项`) : null,
        ])
        : null,
      deps.length > 0
        ? h('div', { style: 'margin-top: 6px' }, [h(ElCheckbox, { modelValue: ackDeps.value, 'onUpdate:modelValue': (v: unknown) => (ackDeps.value = !!v) }, () => '我已知晓上述外部对象将受影响，仍要继续执行')])
        : null,
      h('div', [h(ElCheckbox, { disabled: batch.value, modelValue: cont.value, 'onUpdate:modelValue': (v: unknown) => (cont.value = !!v) }, () => '有语句出错时接着执行后面的（默认停下）')]),
      h('div', [h(ElCheckbox, { disabled: cont.value, modelValue: batch.value, 'onUpdate:modelValue': (v: unknown) => (batch.value = !!v) }, () => '快速导入（合并连续的单行 INSERT）')]),
      h('p', '从文件开头执行。中断后请核对事务提交情况，再选择剩余脚本。'),
      batch.value ? h('p', '合并后的语句按批执行和报错。依赖单条 INSERT 语句边界的脚本请使用默认模式。') : null,
    ]), '执行 SQL 文件', {
      confirmButtonText: '执行',
      cancelButtonText: '取消',
      type: 'warning',
      beforeClose: (action, _instance, done) => {
        if (action === 'confirm' && deps.length > 0 && !ackDeps.value) {
          ElMessage.warning('请先勾选确认知晓外部依赖影响，再继续执行')
          return
        }
        done()
      },
    })
  } catch {
    return
  }
  startTask(`执行 SQL 文件：${d.conn.name} / ${d.db}`, ['db', 'import-sql', d.conn.id, d.db ?? ''], (t) => {
    if (t.status === 'ok') ElMessage.success({ message: '执行完了', duration: 3000 })
    if (d.id) refreshNode(d.id)
  }, { FERRY_DB_REQ: JSON.stringify({ file, continue: cont.value, batchInserts: batch.value, allowExternalDeps: ackDeps.value }) })
}

const csvTarget = ref<{ conn: DbConn; db: string; schema?: string; table: string } | null>(null)
let csvNode = '' // 导入完刷新这个节点（表的行数）：对话框先关了，所以另外记着

function exportNode(d: TreeData, kind: ExportKind) {
  void exportTo(d.conn, d.db ?? '', { schema: d.schema, table: d.name }, kind)
}

/** 将已打开的旧表/设计标签同步迁移到新表名，并强制刷新任何已存在的陈旧同名目标标签。 */
function syncRenamedTabs(connId: string, db: string, schema: string | undefined, oldTable: string, newTable: string, excludeKey?: string, view?: boolean) {
  const res = renameDbTabs(tabs.value, active.value, loadedTabs, {
    connId,
    db,
    schema,
    oldTable,
    newTable,
    excludeKey,
    view,
    nextRev: () => ++tabRev,
  })
  if (!res.changed) return
  for (const key of [...res.evictedKeys, ...res.refreshedKeys]) {
    tabEls.delete(key)
    tabElOwners.delete(key)
    delete refs[key]
    refOwners.delete(key)
  }
  for (const { oldKey } of res.migrated) {
    tabEls.delete(oldKey)
    tabElOwners.delete(oldKey)
    delete refs[oldKey]
    refOwners.delete(oldKey)
  }
  active.value = res.active
  tabs.value = res.tabs
}

/** 重命名表或视图：同步更新已打开标签的 key / active / loadedTabs / refs（通过 :key 变更自动重挂载加载一次） */
async function renameNode(d: TreeData) {
  const name = await askName(d.type === 'view' ? '重命名视图' : '重命名表', '新名称', d.name)
  if (!name || name === d.name) return
  const ok = await runOp(d, 'rename', [d.name!, name, d.type], `把 ${d.name} 改名为 ${name}`, parentId(d))
  if (!ok) return
  syncRenamedTabs(d.conn.id, d.db!, d.schema, d.name!, name, undefined, d.type === 'view')
}

async function menuDo(k: string) {
  const d = menu.value?.d
  menu.value = null
  offMenu?.()
  if (d) await doAction(d, k)
}

async function doAction(d: TreeData, k: string) {
  switch (k) {
    case 'clone-instance':
      nativeSource.value = { conn: d.conn, db: '', instance: true }
      return
    case 'native-migrate':
      if (d.db) nativeSource.value = { conn: d.conn, db: d.db, table: d.type === 'table' && d.name ? { schema: d.schema, name: d.name } : undefined }
      return
    case 'migrate':
      if (d.db) migrationSource.value = { conn: d.conn, db: d.db, table: d.type === 'table' && d.name ? { schema: d.schema, name: d.name } : undefined }
      return
    case 'query': return openQuery(d.conn, d.db)
    case 'rcmd': return openRedisConsole(d.conn, d.db)
    case 'new-key': {
      const key = openRedis(d.conn, d.db!)
      await nextTick()
      await nextTick()
      return refs[key]?.newKey?.()
    }
    case 'flushdb': {
      const name = await askName('清空库', `会删掉 db${d.db} 里的全部键，删了就找不回来。确认要清空，请输入「db${d.db}」：`)
      if (name === null) return
      if (name !== `db${d.db}`) return void ElMessage.warning('输入的不对，没有清空')
      try {
        await dbCall(d.conn, 'redis-edit', d.db, { edit: { op: 'flushdb' } })
        ElMessage.success('已清空')
        refreshNode(`c:${d.conn.id}`)
        refs[`r:${d.conn.id}:${d.db}`]?.reload?.()
      } catch (e) {
        void ElMessageBox.alert((e as Error).message, '没有成功', { type: 'error' })
      }
      return
    }
    case 'refresh': return refreshNode(d.id)
    case 'edit': return void (connDialog.value = { ...d.conn })
    case 'copy': return void (connDialog.value = { ...d.conn, id: '', name: d.conn.name + ' 副本' })
    case 'close':
      await closeDbConn(d.conn.id)
      resetNode(d.id)
      return
    case 'close-db':
      markDbOpened(d.conn.id, d.db!, false)
      resetNode(d.id)
      return
    case 'remove':
      try {
        await ElMessageBox.confirm(`删除连接「${d.conn.name}」？会同时清除密码、查询历史和标签草稿。数据库和审计记录会保留。`, '删除连接', { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' })
      } catch { return }
      try {
        await closeTabs(tabs.value.filter((x) => x.conn.id === d.conn.id).map(t => t.key))
        if (tabs.value.some(t => t.conn.id === d.conn.id)) return
        const warning = await removeDbConn(d.conn.id)
        treeKey.value++
        if (warning) ElMessage.warning('连接已删除。' + warning)
      } catch (e) { ElMessage.error('删除连接失败，' + (e as Error).message) }
      return
    case 'create-db': {
      const name = await askName('新建库', '库名')
      if (name) await runOp(d, 'create-db', [name], '新建库', d.id, '')
      return
    }
    case 'create-schema': {
      const name = await askName('新建模式', '模式名')
      if (name) await runOp(d, 'create-schema', [name], '新建模式', d.id)
      return
    }
    case 'drop-db': {
      const name = await askName('删除库', `删除库会删掉里面全部的表和数据，做了就改不回来。确认要删，请输入库名「${d.db}」：`)
      if (name === null) return
      if (name !== d.db) return void ElMessage.warning('库名不对，没有删除')
      return runOp(d, 'drop-db', [d.db!], '删除库', `c:${d.conn.id}`, d.conn.kind === 'postgres' ? 'postgres' : '')
    }
    case 'new-table': return openDesign(d.conn, d.db!, d.schema)
    case 'new-view': {
      const name = d.conn.kind === 'postgres' && d.schema && d.schema !== defaultSchemaOf(d.conn) ? `${quoteId(d.conn, d.schema)}.v_name` : 'v_name'
      return openQuery(d.conn, d.db, `-- 新建视图：改好视图名和 SELECT 后执行（Ctrl+Enter）\nCREATE VIEW ${name} AS\nSELECT *\nFROM t\nWHERE 1 = 1;\n`)
    }
    case 'new-func': return newRoutine(d, 'function')
    case 'new-proc': return newRoutine(d, 'procedure')
    case 'new-trigger': return newTrigger(d)
    case 'open':
      if (d.type === 'rdb') return openRedis(d.conn, d.db!)
      if (d.type === 'func') return d.routine ? openRoutine(d.conn, d.db!, d.routine) : undefined
      if (d.type === 'trigger') return d.trigger ? openTrigger(d.conn, d.db!, d.trigger) : undefined
      if (d.type === 'savedq') return d.name ? openSavedQuery(d.conn, d.db!, d.name) : undefined
      if (d.type === 'table' || d.type === 'view') return openTable(d)
      return
    case 'open-trigger-table':
      if (d.trigger?.table) return openDesign(d.conn, d.db!, d.trigger.schema || d.schema, d.trigger.table)
      return
    case 'run': return d.routine ? openQuery(d.conn, d.db, routineCallSql(d.conn.kind, d.routine)) : undefined
    case 'drop-routine': {
      const r = d.routine
      if (!r) return
      const ok = await runOp(d, r.type === 'procedure' ? 'drop-procedure' : 'drop-function', [r.name, r.args ?? ''], `删除${r.type === 'procedure' ? '存储过程' : '函数'} ${r.name}`, parentId(d))
      if (ok) {
        const key = routineKey(d.conn, d.db!, r)
        if (tabs.value.some((t) => t.key === key)) await closeTab(key)
      }
      return
    }
    case 'enable-trigger':
    case 'disable-trigger': {
      const tr = d.trigger
      if (!tr) return
      const enable = k === 'enable-trigger'
      const ok = await runOp(
        { ...d, schema: tr.schema || d.schema },
        k,
        [tr.name, tr.table],
        `${enable ? '启用' : '禁用'}触发器 ${tr.name}`,
        parentId(d),
      )
      if (ok) {
        const key = triggerKey(d.conn, d.db!, tr)
        const open = tabs.value.find((t) => t.key === key)
        if (open?.trigger) open.trigger = { ...open.trigger, enabled: enable }
        refreshDesignTriggers(d.conn, d.db!, tr.schema || d.schema, tr.table)
      }
      return
    }
    case 'drop-trigger': {
      const tr = d.trigger
      if (!tr) return
      const args = d.conn.kind === 'mysql' ? [tr.name] : [tr.name, tr.table]
      const ok = await runOp(
        { ...d, schema: tr.schema || d.schema },
        'drop-trigger',
        args,
        `删除触发器 ${tr.name}`,
        parentId(d),
      )
      if (ok) {
        const key = triggerKey(d.conn, d.db!, tr)
        if (tabs.value.some((t) => t.key === key)) await closeTab(key)
        refreshDesignTriggers(d.conn, d.db!, tr.schema || d.schema, tr.table)
      }
      return
    }
    case 'rename-query': return d.name ? renameSavedQuery(d) : undefined
    case 'delete-query': return d.name ? deleteSavedQuery(d) : undefined
    case 'reveal': return revealFiles(d)
    case 'backup': return backupDb(d.conn, d.db!)
    case 'restore': return d.file ? restoreBackup(d) : undefined
    case 'delete-backup': return d.file && d.name ? deleteBackup(d) : undefined
    case 'design': return d.name ? openDesign(d.conn, d.db!, d.schema, d.name) : undefined
    case 'select': return d.name ? openQuery(d.conn, d.db, d.conn.kind === 'sqlserver'
      ? `SELECT TOP (100) * FROM ${qualified(d)};\n` : `SELECT * FROM ${qualified(d)} LIMIT 100;\n`) : undefined
    case 'export-csv': return exportNode(d, 'csv')
    case 'export-csv-null': return exportNode(d, 'csv-null')
    case 'export-insert': return exportNode(d, 'insert')
    case 'export-struct': return exportNode(d, 'struct')
    case 'export-dump': return exportNode(d, 'dump')
    case 'import-sql': return importSql(d)
    case 'import-csv':
      if (!d.name) return
      csvNode = parentId(d)
      csvTarget.value = { conn: d.conn, db: d.db ?? '', schema: d.schema, table: d.name }
      return
    case 'rename': return d.name ? renameNode(d) : undefined
    case 'copy-name':
      await navigator.clipboard.writeText(d.name ?? d.schema ?? d.db ?? '')
      return void ElMessage.success({ message: '已复制', duration: 1200 })
    case 'truncate': return d.name ? runOp(d, 'truncate', [d.name], `清空表 ${d.name}`, parentId(d)) : undefined
    case 'drop-table': {
      if (!d.name) return
      const ok = await runOp(d, 'drop-table', [d.name], `删除表 ${d.name}`, parentId(d))
      if (ok) refreshGroup(d.conn, d.db!, 'triggers', d.schema)
      return
    }
    case 'drop-view': return d.name ? runOp(d, 'drop-view', [d.name], `删除视图 ${d.name}`, parentId(d)) : undefined
  }
}
/** 刷新什么：树上的上一级；没展开过时按类型找分组，再没有就是库 */
function parentId(d: TreeData) {
  const n = tree.value?.getNode(d.id) as Node | undefined
  const p = (n?.parent?.data as TreeData | undefined)?.id
  if (p) return p
  const byType: Record<string, GroupKind> = { table: 'tables', view: 'views', func: 'funcs', trigger: 'triggers', savedq: 'queries', backup: 'backups' }
  const g = byType[d.type]
  return g ? groupNodeId(d.conn, d.db!, g, d.schema) : `d:${d.conn.id}:${d.db}`
}

// ---------------------------------------------------------------- 连接对话框、密码

const connDialog = ref<(Partial<DbConn> & { from?: DbFrom }) | null>(null)
const migrationSource = ref<{ conn: DbConn; db: string; table?: DbMigrationTable } | null>(null)
const nativeSource = ref<{ conn: DbConn; db: string; table?: DbMigrationTable; instance?: boolean } | null>(null)
async function onSaved(c: DbConn) {
  const openAfterSave = !connDialog.value?.id && (!!connDialog.value?.from || c.kind === 'sqlite')
  const reconciled = reconcileSavedConnTabs(tabs.value, active.value, loadedTabs, c, () => ++tabRev)
  if (reconciled.closedKeys.length || reconciled.resetKeys.length) {
    dropTabCaches([...reconciled.closedKeys, ...reconciled.resetKeys])
  }
  active.value = reconciled.active
  tabs.value = reconciled.tabs
  if (reconciled.closedKeys.length) {
    saveTabs()
    ElMessage.info(`连接引擎已变更，已关闭该连接下 ${reconciled.closedKeys.length} 个不兼容标签页`)
  } else if (reconciled.resetKeys.length) {
    ElMessage.info(`连接目标已变更，已重置该连接下 ${reconciled.resetKeys.length} 个标签页以加载最新数据`)
  }
  treeKey.value++
  if (openAfterSave) {
    await loadDbConns().catch(() => {})
    void nextTick(() => openConn(dbConns.value.find((x) => x.id === c.id) ?? c))
  }
}

/** 展开连接、打开查询窗口（Redis 打开键列表） */
function openConn(c: DbConn) {
  tree.value?.getNode('c:' + c.id)?.expand()
  if (c.kind === 'redis') openRedis(c, c.database?.replace(/^db/i, '') || '0')
  else if (c.kind === 'sqlite') openObjects({ id: '', label: 'main', type: 'db', conn: c, db: 'main' }, 'all')
  else if (dbCapabilities[c.kind].sql) openQuery(c)
  else if (c.database) openObjects({ id: '', label: c.database, type: 'db', conn: c, db: c.database }, 'all')
}

// 「软件」页点了「连接数据库」或 MCP 审批点击「收起并打开数据库」
watch(dbRequest, async (r) => {
  if (!r) return
  dbRequest.value = null
  dbOpen.value = true
  if (!dbConns.value.length) await loadDbConns().catch(() => {})
  if (r.connId) {
    const byId = dbConns.value.find((c) => c.id === r.connId)
    if (byId) void nextTick(() => openConn(byId))
    return
  }
  // 已经保存过这个数据库的连接（直接连的或经这台服务器连的）：直接打开它
  const f = r.from
  const same = dbConns.value.find((c) => {
    if (c.kind !== r.kind) return false
    if (f) {
      if (!c.via) return !!f.endpoint.direct && c.host === f.host && c.port === f.endpoint.direct
      return c.via.config === f.via.config && c.via.target === f.via.target && c.port === f.endpoint.ssh.port && (c.container ?? '') === (f.endpoint.ssh.container ?? '')
    }
    return !!c.via && !!r.via && c.via.config === r.via.config && c.via.target === r.via.target && c.port === r.port && (c.container ?? '') === (r.container ?? '')
  })
  if (same) {
    void nextTick(() => openConn(same))
  } else {
    connDialog.value = r
  }
}, { immediate: true })

// 连接 10 分钟没用会自动断开：抽屉开着且窗口可见时隔一会儿看一次，断开的连接收起来、图标变回灰色
let pollTimer = 0
const isDbDocHidden = () => typeof document !== 'undefined' && !!document.hidden
const onDbVisibility = () => {
  if (dbOpen.value && !isDbDocHidden()) void refreshDbOpened().catch(() => {})
}
watch(dbOpen, (open) => {
  clearInterval(pollTimer)
  if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
    document.removeEventListener('visibilitychange', onDbVisibility)
  }
  if (open) {
    void refreshDbOpened().catch(() => {})
    if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
      document.addEventListener('visibilitychange', onDbVisibility)
    }
    pollTimer = window.setInterval(() => {
      if (!isDbDocHidden()) void refreshDbOpened().catch(() => {})
    }, 20000)
    void nextTick(() => {
      updateTabsScroll()
      void scrollActiveTabIntoView()
    })
  } else {
    finishTabDrag(false)
  }
}, { immediate: true })
onBeforeUnmount(() => {
  preflightState.value?.cancel()
  if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
    document.removeEventListener('visibilitychange', onDbVisibility)
  }
  clearInterval(pollTimer)
  if (saveTimer) flushSaveTabs()
})
watch(() => Object.keys(dbOpened).sort().join(','), (now, before) => {
  const live = new Set(now.split(','))
  for (const id of (before ?? '').split(',')) if (id && !live.has(id)) resetNode('c:' + id)
})

/** 树上节点的状态：连接连着、库打开着 */
function isLive(d: TreeData) {
  if (d.type === 'conn') return !!dbOpened[d.conn.id]
  if (d.type === 'db') return isDbOpened(d.conn.id, d.db!)
  return false
}
function nodeTitle(d: TreeData) {
  if (d.type === 'conn') return formatDbConnTitle(d.conn, !!dbOpened[d.conn.id])
  if (d.type === 'db') return isDbOpened(d.conn.id, d.db!) ? '已打开' : '没有打开：展开时打开'
  return d.hint ?? ''
}

onMounted(async () => {
  try {
    await loadDbConns()
    treeKey.value++
    restoreTabs()
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
})

function nodeIcon(d: TreeData) {
  if (d.type === 'grp') return { tables: Grid, views: View, funcs: Grid, triggers: Grid, queries: Document, backups: Box }[d.group!]
  if (d.type === 'db' && isLive(d)) return FolderOpened
  return { conn: Coin, db: Folder, schema: Folder, grp: Folder, table: Grid, view: View, func: Grid, trigger: Grid, savedq: Document, backup: Box, rdb: Folder, none: Document }[d.type]
}
</script>

<template>
  <el-drawer v-model="dbOpen" :size="`calc(100vw - ${props.side}px)`" direction="rtl" :with-header="false" :close-on-press-escape="false" append-to-body class="db-drawer" modal-class="db-overlay">
    <div class="dbx">
      <aside class="side">
        <div class="side-head">
          <span class="title">数据库</span>
          <span class="grow" />
          <el-tooltip content="新建连接" placement="bottom" :show-after="500">
            <el-button link :icon="Plus" @click="connDialog = { kind: 'mysql', savePassword: true }" />
          </el-tooltip>
          <el-tooltip content="刷新" placement="bottom" :show-after="500">
            <el-button link :icon="Refresh" @click="refreshAll" />
          </el-tooltip>
        </div>
        <div v-if="pendingCredentials" class="credential-warning" role="status">
          <span>{{ pendingCredentials }} 项旧凭据待清理</span>
          <el-button type="warning" link size="small" :loading="cleaningCredentials" @click="retryCleanup">重试清理</el-button>
        </div>
        <el-input v-model="filter" size="small" :prefix-icon="Search" placeholder="筛选连接、库、表（已展开的）" clearable class="filter" />
        <div class="tree-box">
          <el-empty v-if="!dbConns.length" description="还没有数据库连接" :image-size="60">
            <el-button type="primary" size="small" :icon="Plus" @click="connDialog = { kind: 'mysql', savePassword: true }">新建连接</el-button>
            <div class="empty-tip">也可以在服务器的「软件」页，从 MySQL、PostgreSQL、Redis 的「更多」里点「连接数据库」</div>
          </el-empty>
          <el-tree
            v-else
            :key="treeKey"
            ref="tree"
            lazy
            :load="loadNode"
            node-key="id"
            :props="{ label: 'label', isLeaf: 'leaf' }"
            :filter-node-method="filterNode"
            :expand-on-click-node="false"
            highlight-current
            @node-click="onNodeClick"
            @node-contextmenu="(e: MouseEvent, d: TreeData) => onContext(e, d)"
          >
            <template #default="{ data }">
              <span class="node" :class="[data.type, { system: data.system, live: isLive(data) }]" :title="nodeTitle(data)">
                <span v-if="data.type === 'func' || (data.type === 'grp' && data.group === 'funcs')" class="ni fx">ƒ</span>
                <span v-else-if="data.type === 'trigger' || (data.type === 'grp' && data.group === 'triggers')" class="ni trg">⚡</span>
                <el-icon v-else class="ni"><component :is="nodeIcon(data)" /></el-icon>
                <span class="nl">{{ data.label }}</span>
                <span v-if="data.type === 'conn' && dbOpened[data.conn.id]" class="dot" />
                <span v-if="data.type === 'rdb' && !data.system" class="keys">{{ data.hint.replace(' 个键', '') }}</span>
                <span v-if="data.type === 'conn' && kindMarker(data.conn)" class="kind-mark">{{ kindMarker(data.conn) }}</span>
                <el-icon v-if="data.type === 'conn' && data.conn.readOnly" class="ro" title="只读"><Lock /></el-icon>
                <span v-if="data.type === 'conn' && data.conn.ai" class="ai-mark" :class="{ write: data.conn.aiWrite && !data.conn.readOnly }" :title="data.conn.aiWrite && !data.conn.readOnly ? '允许 AI 查询和修改（修改每次都要你确认）' : '允许 AI 查询（只读）'">{{ data.conn.aiWrite && !data.conn.readOnly ? 'AI 改' : 'AI' }}</span>
                <el-icon v-if="data.type === 'conn' && data.conn.via" class="via" :title="'经服务器 ' + (data.conn.via.title || data.conn.via.target)"><Connection /></el-icon>
              </span>
            </template>
          </el-tree>
        </div>
      </aside>
      <main class="main">
        <div v-if="!tabs.length" class="welcome">
          <h3>数据库</h3>
          <p>左边点一个库列出里面的表，库下面还有视图、函数、触发器、保存的查询和备份；点一张表看数据；右键连接、库、表有更多操作（新建查询、新建表、新建触发器、导出……）。Redis 点一个库看里面的键，右键有命令行。</p>
          <p>经服务器连的数据库走 SSH 转发，不用在防火墙上开放数据库端口。</p>
          <div class="welcome-btns">
            <el-button type="primary" :icon="Plus" @click="connDialog = { kind: 'mysql', savePassword: true }">新建连接</el-button>
            <el-button v-if="defaultSQLConn" @click="openQuery(defaultSQLConn)">打开查询窗口</el-button>
          </div>
        </div>
        <div v-else class="tabs">
          <div class="tabs-header" :class="{ 'is-dragging': !!dragState.key }" @wheel="onTabsWheel">
            <div class="tabs-nav-wrap" :class="{ 'is-scrollable': tabScrollState.overflow }">
              <button
                v-if="tabScrollState.overflow"
                type="button"
                class="tabs-nav-btn tabs-nav-prev"
                :class="{ 'is-disabled': !tabScrollState.canPrev }"
                :disabled="!tabScrollState.canPrev"
                aria-label="向左滚动标签"
                @click="scrollTabsBy(-1)"
              >
                <el-icon><ArrowLeft /></el-icon>
              </button>
              <div ref="tabsScrollEl" class="tabs-scroll" @scroll.passive="updateTabsScroll">
                <div ref="tabsNavEl" class="tabs-nav" role="tablist">
                  <div
                    v-for="(t, i) in tabs"
                    :key="tabVNodeKey(t)"
                    :ref="(el) => setTabEl(t.key, tabVNodeKey(t), el as HTMLElement | null)"
                    :id="`tab-${t.key}`"
                    class="tab-item"
                    :class="{ 'is-active': t.key === active, 'is-dragging': dragState.key === t.key }"
                    :style="dragState.key === t.key ? { transform: `translateX(${dragState.offsetX}px)` } : undefined"
                    role="tab"
                    :aria-selected="t.key === active"
                    :aria-controls="`pane-${t.key}`"
                    :tabindex="t.key === active ? 0 : -1"
                    @pointerdown="onTabPointerDown($event, t.key)"
                    @mousedown.middle.prevent="closeTab(t.key)"
                    @contextmenu="openTabMenu($event, t.key)"
                    @keydown="onTabKeydown($event, i, t.key)"
                  >
                    <span :title="tabTip(t)" class="tl">
                      <span v-if="t.kind === 'trigger'" class="tl-trg">⚡</span>
                      <el-icon v-else><List v-if="t.kind === 'objects'" /><EditPen v-else-if="t.kind === 'routine'" /><Grid v-else-if="t.kind === 'table'" /><Document v-else-if="t.kind === 'query'" /><Key v-else-if="t.kind === 'redis'" /><Monitor v-else-if="t.kind === 'rcmd'" /><Folder v-else /></el-icon>
                      {{ tabLabel(t) }}
                    </span>
                    <button
                      type="button"
                      class="tab-close"
                      aria-label="关闭标签"
                      @pointerdown.stop
                      @click.stop="closeTab(t.key)"
                    >
                      <el-icon><Close /></el-icon>
                    </button>
                  </div>
                </div>
              </div>
              <button
                v-if="tabScrollState.overflow"
                type="button"
                class="tabs-nav-btn tabs-nav-next"
                :class="{ 'is-disabled': !tabScrollState.canNext }"
                :disabled="!tabScrollState.canNext"
                aria-label="向右滚动标签"
                @click="scrollTabsBy(1)"
              >
                <el-icon><ArrowRight /></el-icon>
              </button>
            </div>
          </div>
          <div class="tabs-content">
            <div
              v-for="t in tabs"
              :key="tabVNodeKey(t)"
              v-show="t.key === active"
              :id="`pane-${t.key}`"
              class="tab-pane"
              role="tabpanel"
              :aria-labelledby="`tab-${t.key}`"
              :aria-hidden="t.key !== active"
            >
              <template v-if="loadedTabs.has(t.key)">
                <DbObjects
                  v-if="t.kind === 'objects'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :schema="t.schema"
                  :what="t.what ?? 'all'"
                  @open="(x: DbObjItem) => openObjItem(t, x)"
                  @action="(k: string, x: DbObjItem | null) => onObjAction(t, k, x)"
                  @context="(e: MouseEvent, x: DbObjItem) => onObjContext(e, t, x)"
                />
                <DbBrowseTable
                  v-else-if="t.kind === 'table' && dbCapabilities[t.conn.kind].sql && dbCapabilities[t.conn.kind].limitedDesktop"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn" :db="t.db" :schema="t.schema" :table="t.table!"
                  @query="(sql: string) => openQuery(t.conn, t.db, sql + ';\n')"
                />
                <DbMongoDocuments
                  v-else-if="t.kind === 'table' && t.conn.kind === 'mongodb'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn" :db="t.db" :collection="t.table!"
                />
                <DbTableView
                  v-else-if="t.kind === 'table'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :schema="t.schema"
                  :table="t.table!"
                  :view="t.view"
                  @design="openDesign(t.conn, t.db, t.schema, t.table)"
                  @query="(sql: string) => openQuery(t.conn, t.db, sql + ';\n')"
                />
                <DbQuery
                  v-else-if="t.kind === 'query'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :sql="t.sql ?? ''"
                  :sid="t.sid!"
                  :saved="t.saved"
                  :dirty="queryDirty(t)"
                  @save="(as: boolean) => saveQueryTab(t, as)"
                  @drafts="flushSaveTabs"
                  @import-sql="importSql(t)"
                  @update:sql="(s: string) => { t.sql = s; saveTabs() }"
                  @update:db="(d: string) => { t.db = d; saveTabs() }"
                />
                <DbRedis
                  v-else-if="t.kind === 'redis'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  @console="openRedisConsole(t.conn, t.db)"
                  @changed="redisChanged(t)"
                />
                <DbRedisConsole v-else-if="t.kind === 'rcmd'" :conn="t.conn" :db="t.db" :sid="t.sid!" @update:db="(d: string) => (t.db = d)" />
                <DbRoutineEditor
                  v-else-if="t.kind === 'routine'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :routine="t.routine"
                  :template="t.template"
                  @saved="(r: DbRoutine | null) => onRoutineSaved(t, r)"
                  @run="(r: DbRoutine) => openQuery(t.conn, t.db, routineCallSql(t.conn.kind, r))"
                />
                <DbTriggerEditor
                  v-else-if="t.kind === 'trigger'"
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :schema="t.schema"
                  :table="t.table"
                  :trigger="t.trigger"
                  :template="t.template"
                  @saved="(tr: DbTrigger | null) => onTriggerSaved(t, tr)"
                  @toggled="(tr: DbTrigger) => onTriggerToggled(t, tr)"
                />
                <DbDesign
                  v-else
                  :ref="(el) => setPaneRef(t.key, tabVNodeKey(t), el)"
                  :conn="t.conn"
                  :db="t.db"
                  :schema="t.schema"
                  :table="t.table"
                  @saved="(n: string, s?: string) => onDesignSaved(t, n, s)"
                  @open-trigger="(tr: DbTrigger) => openTrigger(t.conn, t.db, tr)"
                  @new-trigger="(o: { table: string; schema?: string }) => newTrigger({ conn: t.conn, db: t.db, schema: o.schema ?? t.schema }, o.table)"
                  @triggers-changed="refreshGroup(t.conn, t.db, 'triggers', t.schema)"
                />
              </template>
            </div>
          </div>
        </div>
        <el-button class="close" link :icon="Close" title="关闭（数据库连接留着，10 分钟没用自动断开）" @click="dbOpen = false" />
      </main>
    </div>

    <teleport to="body">
      <Transition name="el-zoom-in-top">
        <ul v-if="menu" ref="menuEl" class="db-grid-menu" :style="{ left: menu.x + 'px', top: menu.y + 'px', zIndex: menu.z }" @click.stop>
          <li v-for="m in menuItems" :key="m.k" :class="{ sep: m.sep, danger: m.danger, off: m.off }" @click="!m.off && menuDo(m.k)">{{ m.t }}</li>
        </ul>
      </Transition>
    </teleport>

    <teleport to="body">
      <Transition name="el-zoom-in-top">
        <ul v-if="tabMenu" ref="tabMenuEl" class="db-grid-menu" :style="{ left: tabMenu.x + 'px', top: tabMenu.y + 'px', zIndex: tabMenu.z }" @click.stop>
          <li v-for="m in tabMenuItems" :key="m.k" :class="{ sep: m.sep, off: m.off }" @click="!m.off && tabMenuDo(m.k)">{{ m.t }}</li>
        </ul>
      </Transition>
    </teleport>

    <DbConnDialog :conn="connDialog" @close="connDialog = null" @saved="onSaved" />
    <DbSqlConfirm />
    <DbCsvImport :target="csvTarget" @close="csvTarget = null" @done="refreshNode(csvNode)" />
    <DbMigrate :source="migrationSource" @close="migrationSource = null" @done="(conn, db) => { refreshNode(`c:${conn}`); refreshNode(`d:${conn}:${db}`) }" />
    <DbNativeMigration :source="nativeSource" @close="nativeSource = null" @done="(conn, db) => { refreshNode(`c:${conn}`); refreshNode(`d:${conn}:${db}`) }" />
    <DbPasswordDialog v-if="dbPasswordRequest" :key="requestKey(dbPasswordRequest)" :request="dbPasswordRequest" @close="dbPasswordRequest = null" />
    <el-dialog v-model="preflightOpen" title="正在预检 SQL 文件" width="440px" append-to-body :close-on-click-modal="false">
      <div v-if="preflightState" style="display: flex; flex-direction: column; gap: 10px">
        <div class="mono" style="font-size: 12px; word-break: break-all">{{ preflightState.file }}</div>
        <el-progress
          :percentage="preflightState.total > 0 ? Math.min(100, Math.round((preflightState.done * 100) / preflightState.total)) : 100"
          :indeterminate="preflightState.total <= 0"
        />
        <div class="muted" style="font-size: 12px">
          {{ preflightState.label }}<template v-if="preflightState.total > 0"> · {{ humanSize(preflightState.done) }} / {{ humanSize(preflightState.total) }}</template>
        </div>
      </div>
      <template #footer>
        <el-button type="warning" plain @click="preflightState?.cancel()">取消预检</el-button>
      </template>
    </el-dialog>
  </el-drawer>
</template>

<style>
/* 抽屉里是不透明的：不要毛玻璃（整屏模糊每次滚动、背后动画时都要重算，表格滚动会卡） */
html .db-drawer.el-drawer {
  -webkit-backdrop-filter: none !important;
  backdrop-filter: none !important;
  background: var(--el-bg-color) !important;
}
.db-drawer .el-drawer__body {
  padding: 0;
  overflow: hidden;
}
.db-grid-menu li.off {
  color: var(--el-text-color-disabled);
  cursor: not-allowed;
}
</style>

<style scoped>
.dbx {
  height: 100%;
  display: flex;
  background: var(--el-bg-color);
}
.side {
  width: 270px;
  flex-shrink: 0;
  display: flex;
  flex-direction: column;
  border-right: 1px solid var(--el-border-color-lighter);
  background: var(--el-fill-color-extra-light);
}
.credential-warning {
  display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between;
  padding: 6px 12px; font-size: 12px; background: var(--el-color-warning-light-9);
}
.side-head {
  display: flex;
  align-items: center;
  gap: 2px;
  padding: 10px 10px 6px 14px;
}
.title {
  font-weight: 600;
}
.grow {
  flex: 1;
}
.filter {
  margin: 0 10px 6px;
  width: auto;
}
.tree-box {
  flex: 1;
  overflow: auto;
  padding-bottom: 20px;
}
.tree-box :deep(.el-tree) {
  background: transparent;
  font-size: 13px;
}
.empty-tip {
  margin-top: 10px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
  padding: 0 16px;
  line-height: 1.6;
}
.node {
  display: flex;
  align-items: center;
  gap: 5px;
  min-width: 0;
  flex: 1;
  padding-right: 8px;
}
.nl {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ni {
  color: var(--el-text-color-secondary);
  flex-shrink: 0;
}
/* 连着的连接、打开着的库：图标变绿、名称加深；连接后面还有一个绿点。没连的是灰的 */
.node.conn .ni,
.node.db .ni {
  color: var(--el-text-color-placeholder);
}
.node.live .ni {
  color: var(--el-color-success);
}
.node.conn.live .nl {
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.node.db.live .nl {
  font-weight: 500;
  color: var(--el-text-color-primary);
}
.dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
  background: var(--el-color-success);
  box-shadow: 0 0 0 2px var(--el-color-success-light-8);
}
.node.view .ni {
  color: var(--el-color-warning);
}
.node.backup .ni {
  color: var(--el-color-success);
}
.ni.fx {
  width: 1em;
  text-align: center;
  font-style: italic;
  font-weight: 600;
  font-family: Georgia, 'Times New Roman', serif;
  color: var(--el-color-primary);
}
.ni.trg {
  width: 1em;
  text-align: center;
  font-size: 12px;
  color: var(--el-color-warning);
}
.tl-trg {
  font-size: 12px;
  line-height: 1;
  color: var(--el-color-warning);
}
.node.system .nl {
  color: var(--el-text-color-secondary);
}
.node.none .nl {
  color: var(--el-text-color-placeholder);
}
.ai-mark.write {
  color: var(--el-color-warning);
  border-color: var(--el-color-warning-light-5);
}
.ai-mark {
  flex-shrink: 0;
  font-size: 10px;
  line-height: 14px;
  padding: 0 3px;
  border-radius: 3px;
  color: var(--el-color-primary);
  border: 1px solid var(--el-color-primary-light-5);
}
.keys {
  flex-shrink: 0;
  font-size: 11px;
  color: var(--el-text-color-placeholder);
}
.kind-mark {
  flex-shrink: 0;
  font-size: 10px;
  line-height: 14px;
  padding: 0 3px;
  border-radius: 3px;
  color: #d6453d;
  border: 1px solid #d6453d55;
}
.ro,
.via {
  color: var(--el-text-color-placeholder);
  font-size: 12px;
  flex-shrink: 0;
}
.main {
  flex: 1;
  min-width: 0;
  position: relative;
  display: flex;
  flex-direction: column;
}
.close {
  position: absolute;
  right: 10px;
  top: 8px;
  font-size: 16px;
  z-index: 5;
}
.welcome {
  margin: auto;
  max-width: 520px;
  padding: 30px;
  color: var(--el-text-color-regular);
  line-height: 1.8;
}
.welcome h3 {
  margin: 0 0 8px;
}
.welcome-btns {
  margin-top: 14px;
}
.tabs {
  --db-tabs-header-height: 39px;
  height: 100%;
  display: flex;
  flex-direction: column;
}
.tabs-header {
  margin: 0;
  padding: 4px 44px 0 6px;
  border-bottom: 1px solid var(--el-border-color-light);
  box-sizing: border-box;
  flex-shrink: 0;
}
.tabs-header.is-dragging {
  cursor: grabbing;
  user-select: none;
}
.tabs-nav-wrap {
  position: relative;
  margin-bottom: -1px;
  display: flex;
  align-items: stretch;
  min-width: 0;
}
.tabs-nav-wrap.is-scrollable {
  padding: 0 20px;
}
.tabs-nav-btn {
  position: absolute;
  top: 0;
  bottom: 0;
  width: 20px;
  padding: 0;
  border: none;
  background: transparent;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  z-index: 4;
}
.tabs-nav-btn:hover:not(.is-disabled) {
  color: var(--el-color-primary);
}
.tabs-nav-btn.is-disabled {
  color: var(--el-text-color-disabled);
  cursor: not-allowed;
}
.tabs-nav-prev {
  left: 0;
}
.tabs-nav-next {
  right: 0;
}
.tabs-scroll {
  flex: 1;
  min-width: 0;
  display: flex;
  overflow-x: auto;
  overflow-y: hidden;
  scrollbar-width: none;
}
.tabs-scroll::-webkit-scrollbar {
  display: none;
}
.tabs-nav {
  display: flex;
  flex-shrink: 0;
  align-items: stretch;
  position: relative;
  border: 1px solid var(--el-border-color-light);
  border-bottom: none;
  border-radius: 4px 4px 0 0;
  box-sizing: border-box;
  white-space: nowrap;
}
.tab-item {
  height: var(--db-tabs-header-height);
  box-sizing: border-box;
  padding: 0 20px;
  font-size: var(--el-font-size-base, 14px);
  font-weight: 500;
  color: var(--el-text-color-primary);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  position: relative;
  cursor: pointer;
  user-select: none;
  border-bottom: 1px solid transparent;
  transition: color 0.2s cubic-bezier(0.645, 0.045, 0.355, 1), padding 0.2s cubic-bezier(0.645, 0.045, 0.355, 1);
}
.tab-item + .tab-item::before {
  content: '';
  position: absolute;
  left: 0;
  top: 0;
  bottom: 1px;
  width: 1px;
  background: var(--el-border-color-light);
  pointer-events: none;
}
.tab-item:focus,
.tab-item:focus:active {
  outline: none;
}
.tab-item:focus-visible {
  box-shadow: 0 0 2px 2px var(--el-color-primary) inset;
  border-radius: 3px;
}
.tab-item:hover {
  color: var(--el-color-primary);
}
.tabs-header:not(.is-dragging) .tab-item:not(.is-active):hover {
  padding-left: 13px;
  padding-right: 13px;
}
.tab-item.is-active {
  color: var(--el-color-primary);
  border-bottom-color: var(--el-bg-color);
}
.tab-item.is-dragging {
  z-index: 3;
  cursor: grabbing;
  background: var(--el-bg-color);
  border-bottom-color: var(--el-bg-color);
  border-radius: 4px 4px 0 0;
  box-shadow: inset 1px 0 0 var(--el-border-color), inset -1px 0 0 var(--el-border-color), inset 0 1px 0 var(--el-border-color), 0 2px 8px rgba(0, 0, 0, 0.12);
  transition: none !important;
}
.tab-item.is-dragging::before {
  display: none;
}
.tab-item.is-dragging .tab-close {
  transition: none !important;
}
.tab-close {
  width: 0;
  height: 14px;
  padding: 0;
  margin-left: 0;
  border: none;
  border-radius: 50%;
  background: transparent;
  color: inherit;
  font-size: 12px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
  opacity: 0;
  cursor: pointer;
  position: relative;
  right: -2px;
  transition: width 0.2s cubic-bezier(0.645, 0.045, 0.355, 1), opacity 0.2s, margin-left 0.2s, background-color 0.15s, color 0.15s;
}
.tab-item.is-active .tab-close,
.tabs-header:not(.is-dragging) .tab-item:hover .tab-close {
  width: 14px;
  margin-left: 5px;
  opacity: 1;
}
.tab-close:hover {
  background-color: var(--el-text-color-placeholder);
  color: #fff;
}
.tabs-content {
  flex: 1;
  min-height: 0;
  position: relative;
  overflow: hidden;
}
.tab-pane {
  height: 100%;
}
.tl {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.pw-tip {
  margin: 0 0 10px;
}
.pw-remember {
  margin-top: 8px;
}
</style>

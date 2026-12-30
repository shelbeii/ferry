<script setup lang="ts">
// 新建、修改数据库连接：这台电脑直接连，或经项目里的一台服务器（SSH 转发）连；经服务器时可以从那台服务器的「软件」里直接选数据库。
// 从「软件」页点「连接数据库」打开时（conn.from）：默认用服务器地址直接连，两种连法切换时地址、端口跟着换；
// 先从服务器上读账号密码替用户填好，读不到的说明为什么、请用户填。
import { computed, nextTick, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Connection, Search } from '@element-plus/icons-vue'
import GlassToggle from '../glass/GlassToggle.vue'
import { call, FerryError, type Inspect, type PortProbe, type SoftwareReport, type Software } from '../../ferry'
import { projects, connections, connectionsPath, secretRequest } from '../../state'
import { pickFile } from '../../platform'
import { saveDbConn, testDbConnRun, connFromSoftware, isDbSoftware, defaultPort, defaultUser, kindLabel, dbCapabilities, dbCreds, type DbConn, type DbKind, type DbFrom } from '../../db'

const props = defineProps<{ conn: (Partial<DbConn> & { from?: DbFrom }) | null }>()
const emit = defineEmits<{ close: []; saved: [conn: DbConn] }>()

const open = ref(!!props.conn)
const shownConn = ref(props.conn)
const editing = computed(() => !!shownConn.value?.id)
const blank = () => ({
  name: '',
  kind: 'mysql' as DbKind,
  file: '',
  via: false,
  server: '' as string, // config \n target
  host: '127.0.0.1',
  port: 3306,
  user: 'root',
  password: '',
  savePassword: true,
  database: '',
  authSource: '',
  direct: false,
  readOnly: false,
  ai: false,
  aiWrite: false,
  aiOwn: false, // AI 用单独的账号
  aiUser: '',
  aiPassword: '',
  tls: 'auto' as 'auto' | 'off' | 'require' | 'verify', // 自动 = 连接里不写
  container: '',
  software: '',
})
const f = reactive(blank())
const busy = ref(false)
const testing = ref(false)
const testMsg = ref<{ ok: boolean; text: string } | null>(null)

// 服务器：项目里的目标 + 「新建连接」
interface ServerOpt { value: string; label: string; production?: boolean }
const groups = ref<{ label: string; options: ServerOpt[] }[]>([])
const loadingServers = ref(false)
async function loadServers() {
  loadingServers.value = true
  const out: { label: string; options: ServerOpt[] }[] = []
  await Promise.all(projects.value.map(async (p) => {
    try {
      const ins = await call<Inspect>(['inspect', '-c', p.path])
      out.push({ label: `项目 ${ins.project || p.name}`, options: ins.targets.map((t) => ({ value: `${p.path}\n${t.name}`, label: `${t.name}（${t.user}@${t.host}）`, production: t.production })) })
    } catch {
      /* 读不了的项目跳过 */
    }
  }))
  out.sort((a, b) => a.label.localeCompare(b.label))
  if (connections.value.length && connectionsPath.value) {
    out.push({ label: '新建连接', options: connections.value.map((c) => ({ value: `${connectionsPath.value}\n${c.name}`, label: `${c.title || c.name}（${c.user}@${c.host}）` })) })
  }
  groups.value = out
  loadingServers.value = false
}
const serverOpt = computed(() => groups.value.flatMap((g) => g.options).find((o) => o.value === f.server))
const serverTitle = computed(() => {
  if (serverOpt.value) return serverOpt.value.label.replace(/（.*$/, '')
  const origVia = shownConn.value?.via ?? shownConn.value?.from?.via
  if (origVia && `${origVia.config}\n${origVia.target}` === f.server) {
    return origVia.title ?? ''
  }
  return ''
})

// 从服务器上的软件里选
const swLoading = ref(false)
const swError = ref('')
const swItems = ref<Software[] | null>(null)
const swServer = ref('')
let swSeq = 0
function resetSoftware() {
  swSeq++
  swLoading.value = false
  swItems.value = null
  swError.value = ''
  swServer.value = ''
}
async function loadSoftware() {
  const server = f.server
  if (!server) return
  const [config, target] = server.split('\n')
  const seq = ++swSeq
  swLoading.value = true
  swError.value = ''
  swItems.value = null
  swServer.value = server
  try {
    const r = await call<SoftwareReport>(['software', target, '-c', config])
    if (seq !== swSeq || f.server !== server || !open.value) return
    const dbItems = r.items.filter(isDbSoftware)
    if (editing.value) {
      const targetKind = f.kind
      const via = { config, target, title: serverTitle.value }
      const serverName = serverTitle.value || target
      swItems.value = dbItems.filter((sw) => connFromSoftware(sw, via, serverName)?.kind === targetKind)
      if (!swItems.value.length) {
        swError.value = dbItems.length
          ? `这台服务器上没找到可用的 ${kindLabel[targetKind]} 数据库（编辑已有连接时不能切换数据库类型）`
          : '这台服务器上没找到可连接的数据库'
      }
    } else {
      swItems.value = dbItems
      if (!swItems.value.length) swError.value = '这台服务器上没找到可连接的数据库'
    }
  } catch (e) {
    if (seq !== swSeq || f.server !== server || !open.value) return
    swError.value = (e as Error).message
  } finally {
    if (seq === swSeq) swLoading.value = false
  }
}
function pickSoftware(sw: Software) {
  const server = swServer.value || f.server
  if (!server || server !== f.server) return
  const [config, target] = server.split('\n')
  const c = connFromSoftware(sw, { config, target, title: serverTitle.value }, serverTitle.value || target)
  if (!c) return
  if (editing.value && c.kind !== f.kind) {
    swError.value = `编辑已有连接时不能切换数据库类型（当前为 ${kindLabel[f.kind]}）`
    return
  }
  fill(editing.value ? { ...c, kind: f.kind } : c)
  resetSoftware()
  testMsg.value = null
}
function swLabel(sw: Software) {
  const where = sw.listen?.length ? `端口 ${sw.listen.map((l) => l.slice(l.lastIndexOf(':') + 1)).join('、')}` : sw.inner?.length ? `容器内端口 ${sw.inner.map((l) => l.slice(l.lastIndexOf(':') + 1)).join('、')}` : '没有监听端口'
  return `${sw.name}${sw.version ? ' ' + sw.version : ''} · ${sw.via === 'docker' ? '容器 ' + sw.container : sw.unit || sw.via} · ${where}${sw.manager ? ' · ' + sw.manager : ''}${sw.state === 'stopped' ? ' · 没在运行' : ''}`
}

function fill(c: Partial<DbConn>) {
  if (c.kind) f.kind = c.kind
  f.file = c.file ?? ''
  if (c.name !== undefined) f.name = c.name
  f.via = !!c.via
  f.server = c.via ? `${c.via.config}\n${c.via.target}` : f.server
  if (c.host !== undefined) f.host = c.host
  if (c.port) f.port = c.port
  if (c.user !== undefined) f.user = c.user
  f.database = c.database ?? f.database
  f.authSource = c.authSource ?? ''
  f.direct = !!c.direct
  f.readOnly = c.readOnly ?? f.readOnly
  f.ai = c.ai ?? f.ai
  f.aiWrite = c.aiWrite ?? f.aiWrite
  f.aiUser = c.aiUser ?? ''
  f.aiOwn = !!c.aiUser
  f.tls = c.tls || 'auto'
  f.savePassword = c.savePassword ?? f.savePassword
  f.container = c.container ?? ''
  f.software = c.software ?? ''
}

// ---------------------------------------------------------------- 从「软件」页来的

const from = computed(() => (shownConn.value?.id ? undefined : shownConn.value?.from))
const credLoading = ref(false)
const credMsg = ref<{ ok: boolean; text: string } | null>(null)
const pwInput = ref<{ focus: () => void }>()
const userInput = ref<{ focus: () => void }>()
let credSeq = 0
let userTouchedUser = false
let userTouchedPassword = false
let testSeq = 0
let activeTestCancel: (() => void) | null = null
let activeAutoCancel: (() => void) | null = null

/** 两种连法的地址、端口 */
function applyMode() {
  const fr = from.value
  if (!fr) return
  const e = fr.endpoint
  if (f.via) {
    f.server = `${fr.via.config}\n${fr.via.target}`
    f.container = e.ssh.container ?? ''
    f.host = e.ssh.container ? '' : e.ssh.host || '127.0.0.1'
    f.port = e.ssh.port
  } else {
    f.container = ''
    f.host = fr.host
    f.port = e.direct ?? e.ssh.port
  }
  void probeDirect()
}

async function loadCreds(fr: DbFrom) {
  const seq = ++credSeq
  credLoading.value = true
  credMsg.value = null
  try {
    const c = await dbCreds(fr)
    if (seq !== credSeq) return
    if (c.user && !isRedis.value && !userTouchedUser) f.user = c.user
    if (c.found) {
      if (!userTouchedPassword) f.password = c.password ?? ''
      const what = isRedis.value ? '密码' : '账号密码'
      serverVerified = !!c.verified
      credOkText = c.password ? `读到了${what}（${c.from}），已经填好` : `${c.from}：没有设密码，留空就行`
      if (userTouchedPassword) {
        credMsg.value = { ok: true, text: `已检测到服务器${what}（${c.from}），已保留你手动输入的密码` }
      } else if (c.verified) {
        credMsg.value = { ok: true, text: c.password ? `读到了${what}（${c.from}），从服务器上试过能登录，已经填好` : `${c.from}：没有设密码，留空就行（从服务器上试过能登录）` }
      } else {
        credMsg.value = { ok: false, text: `已填好读到的${what}（${c.from}），但${c.note || '没能试对不对'}；连不上时请改成正确的密码` }
      }
      credFilled = true
      if (!userTouchedPassword && !userTouchedUser) void autoTest()
    } else {
      credMsg.value = { ok: false, text: c.note || '没读到账号密码：请填写' }
      void nextTick(() => (isRedis.value || f.user ? pwInput.value : userInput.value)?.focus())
    }
  } catch (e) {
    if (seq !== credSeq) return
    if (e instanceof FerryError && e.needSecret && e.detail) {
      secretRequest.value = { detail: e.detail, config: fr.via.config, retry: () => { if (seq === credSeq) void loadCreds(fr) } }
      credMsg.value = { ok: false, text: e.message }
      return
    }
    credMsg.value = { ok: false, text: `没能从服务器上读账号密码（${(e as Error).message}）：请填写` }
  } finally {
    if (seq === credSeq) credLoading.value = false
  }
}

// 填好读到的密码后，用选的连法真的连一次：读到的密码是从服务器上试的，直接连时数据库看到的来源不一样，
// 可能不让这个账号从这台电脑登录（MySQL 的 root 只允许本机、PostgreSQL 的 pg_hba.conf）
const auto = ref<{ state: 'testing' | 'ok' | 'rejected' | 'fail'; text: string } | null>(null)
let autoSeq = 0
let serverVerified = false
let credFilled = false
let credOkText = ''
async function autoTest() {
  const seq = ++autoSeq
  activeAutoCancel?.()
  activeAutoCancel = null
  auto.value = null
  if (!from.value || !credFilled || check()) return
  const how = f.via ? '经服务器' : '用服务器地址直接'
  auto.value = { state: 'testing', text: `正在${how}连一次…` }
  const run = testDbConnRun(payload(), f.password || undefined)
  activeAutoCancel = run.cancel
  try {
    const r = await run.done
    if (seq !== autoSeq) return
    auto.value = { state: 'ok', text: `${how}连过，能连上（${r.version}）` }
    // 从服务器上没试成，但这样连上了：密码是对的
    if (credMsg.value && !credMsg.value.ok) credMsg.value = { ok: true, text: credOkText }
  } catch (e) {
    if (seq !== autoSeq) return
    const msg = (e as Error).message
    if (/^密码不对/.test(msg) && !f.via && serverVerified) {
      auto.value = { state: 'rejected', text: '这个账号在服务器上能登录，但数据库不让它从这台电脑直接登录（账号限制了来源地址）：改成经服务器连就行' }
    } else {
      auto.value = { state: 'fail', text: `${how}没连上：${msg}` }
    }
  } finally {
    if (seq === autoSeq) activeAutoCancel = null
  }
}

// 直接连：这台电脑连不连得上服务器的这个端口（防火墙、安全组）
const probe = ref<{ state: 'checking' | 'ok' | 'fail'; text?: string } | null>(null)
let probeSeq = 0
async function probeDirect() {
  const fr = from.value
  const seq = ++probeSeq
  probe.value = null
  if (!fr || f.via || !fr.endpoint.direct) return
  const port = Number(f.port)
  probe.value = { state: 'checking' }
  try {
    const [r] = await call<PortProbe[]>(['forward', 'probe', fr.via.target, String(port), '-c', fr.via.config])
    if (seq !== probeSeq) return
    probe.value = r?.ok ? { state: 'ok' }
      : { state: 'fail', text: r?.why === 'timeout' ? '没有回应，多半被防火墙或安全组挡住了' : r?.why === 'refused' ? '服务器回绝了（防火墙拒绝，或没在这个端口监听）' : r?.msg || '连不上' }
  } catch {
    if (seq === probeSeq) probe.value = null
  }
}

watch(() => props.conn, (c) => {
  open.value = !!c
  autoSeq++
  credSeq++
  probeSeq++
  testSeq++
  resetSoftware()
  activeTestCancel?.()
  activeTestCancel = null
  activeAutoCancel?.()
  activeAutoCancel = null
  testing.value = false
  userTouchedUser = false
  userTouchedPassword = false
  if (!c) return
  shownConn.value = c
  testMsg.value = null
  credMsg.value = null
  probe.value = null
  auto.value = null
  credFilled = false
  serverVerified = false
  f.password = ''
  Object.assign(f, blank())
  fill(c)
  const fr = !c.id ? c.from : undefined
  if (fr) {
    // 默认直接连；直接连不上（只在服务器本机监听、端口只在容器里）的经服务器连
    f.via = !fr.endpoint.direct
    f.software = fr.sw.instance ?? ''
    applyMode()
    void loadCreds(fr)
  }
  if (c.via || !c.id) void loadServers()
}, { immediate: true })

watch(() => f.kind, (k, old) => {
  if (old && f.port === defaultPort[old]) f.port = defaultPort[k]
  if (old && f.user === defaultUser[old]) f.user = defaultUser[k]
  f.database = ''
  f.file = ''
  f.password = ''
  f.tls = 'auto'
  f.ai = false
  f.aiWrite = false
  f.aiOwn = false
  f.aiUser = ''
  f.aiPassword = ''
  if (!editing.value && dbCapabilities[k].limitedDesktop) f.readOnly = true
}, { flush: 'sync' })
const isRedis = computed(() => f.kind === 'redis')
const isMongo = computed(() => f.kind === 'mongodb')
const isSQLite = computed(() => f.kind === 'sqlite')
const isClickHouse = computed(() => f.kind === 'clickhouse')
const isDameng = computed(() => f.kind === 'dm')
const useAIAccount = computed(() => !isSQLite.value && f.ai && f.aiOwn)
const useContainer = computed(() => f.via && !!f.container)
watch(() => f.server, () => {
  resetSoftware()
  if (!editing.value && serverOpt.value?.production) f.readOnly = true
})
watch(() => f.via, (v, old) => {
  if (!v) resetSoftware()
  if (v && !groups.value.length) void loadServers()
  if (from.value && v !== old) {
    applyMode()
    testMsg.value = null
    void autoTest() // 换了连法：再连一次
  }
})

const autoName = computed(() => {
  if (isSQLite.value) {
    const base = f.file.split(/[\\/]/).pop() || 'SQLite'
    return f.via && serverTitle.value ? `${base} · ${serverTitle.value}` : base
  }
  const where = useContainer.value ? `容器 ${f.container}` : `${f.host || '127.0.0.1'}:${f.port}`
  const who = f.user ? `${f.user}@` : `${kindLabel[f.kind]} `
  return f.via && serverTitle.value ? `${who}${where} · ${serverTitle.value}` : `${who}${where}`
})

function payload(): Partial<DbConn> {
  const remoteSQLite = isSQLite.value && f.via
  const common = {
    id: shownConn.value?.id,
    name: f.name.trim() || autoName.value,
    kind: f.kind,
    color: shownConn.value?.color,
    readOnly: remoteSQLite ? true : f.readOnly,
    ai: f.ai,
    aiWrite: f.ai && !f.readOnly && !remoteSQLite && f.aiWrite,
  }
  const [config, target] = f.server.split('\n')
  if (isSQLite.value) {
    return {
      ...common,
      file: f.file.trim(),
      via: f.via && f.server ? { config, target, title: serverTitle.value } : null,
    }
  }
  return {
    ...common,
    host: useContainer.value ? '' : f.host.trim(),
    port: Number(f.port),
    user: f.user.trim(),
    database: f.database.trim() || undefined,
    authSource: isMongo.value ? f.authSource.trim() || undefined : undefined,
    direct: isMongo.value && (f.direct || useContainer.value) || undefined,
    via: f.via && f.server ? { config, target, title: serverTitle.value } : null,
    container: useContainer.value ? f.container : undefined,
    software: f.via ? f.software || undefined : undefined,
    aiUser: useAIAccount.value ? f.aiUser.trim() : undefined,
    tls: f.tls === 'auto' ? undefined : f.tls,
    savePassword: f.savePassword,
  }
}

function check(): string {
  if (isSQLite.value) {
    if (f.via) {
      if (!f.server) return '请选 SQLite 文件所在的服务器'
      if (!f.file.trim().startsWith('/')) return '请填写服务器上的 SQLite 绝对路径（以 / 开头）'
      return ''
    }
    return f.file.trim() ? '' : '请选择 SQLite 文件'
  }
  if (f.via && !f.server) return '请选经哪台服务器连'
  if (!useContainer.value && !f.host.trim()) return '请填地址'
  if (!f.user.trim() && !isRedis.value && (!isMongo.value || f.password)) return '请填用户名'
  if (isRedis.value && f.database.trim() && !/^(db)?\d+$/i.test(f.database.trim())) return '库编号要填数字（0、1、2……）'
  if (!(Number(f.port) > 0)) return '请填端口'
  if (useAIAccount.value && !f.aiUser.trim()) return '请填 AI 用的账号'
  if (useAIAccount.value && !f.aiPassword && !(editing.value && shownConn.value?.aiUser === f.aiUser.trim())) return '请填 AI 用的账号的密码'
  return ''
}

async function chooseSQLiteFile() {
  const file = await pickFile('打开 SQLite 数据库', 'SQLite 数据库', ['sqlite', 'sqlite3', 'db', 'db3'])
  if (file) {
    f.file = file
    testMsg.value = null
  }
}

function cancelTest() {
  testSeq++
  activeTestCancel?.()
  activeTestCancel = null
  testing.value = false
}

async function test() {
  const err = check()
  if (err) return (testMsg.value = { ok: false, text: err })
  cancelTest()
  const seq = ++testSeq
  testing.value = true
  testMsg.value = null
  const run = testDbConnRun(payload(), !isSQLite.value && f.password || undefined, useAIAccount.value && f.aiPassword || undefined)
  activeTestCancel = run.cancel
  try {
    const r = await run.done
    if (seq !== testSeq) return
    if (isSQLite.value) {
      testMsg.value = { ok: true, text: '已打开 ' + r.version + (f.readOnly ? '（只读）' : '') }
      return
    }
    const keys = r.databases.reduce((n, d) => n + (d.keys ?? 0), 0)
    const enc = r.viaSSH && !r.encrypted ? '经 SSH 加密' : r.encrypted ? '已加密' : '没加密'
    const ai = useAIAccount.value ? `，AI 的账号 ${f.aiUser.trim()} 也能连上` : ''
    testMsg.value = { ok: true, text: (isRedis.value ? `连上了：${r.version}，一共 ${keys.toLocaleString()} 个键` : `连上了：${r.version}，有 ${r.databases.length} 个库`) + `（${enc}）${ai}` }
  } catch (e) {
    if (seq !== testSeq) return
    testMsg.value = { ok: false, text: (e as Error).message }
  } finally {
    if (seq === testSeq) {
      activeTestCancel = null
      testing.value = false
    }
  }
}

async function save() {
  const err = check()
  if (err) return (testMsg.value = { ok: false, text: err })
  busy.value = true
  try {
    const { saved, warning } = await saveDbConn(payload(), !isSQLite.value && f.password || undefined, useAIAccount.value && f.aiPassword || undefined)
    if (warning) ElMessage.warning('连接已保存。' + warning)
    else ElMessage.success(editing.value ? '已保存' : '已添加')
    emit('saved', saved)
    open.value = false
  } catch (e) {
    testMsg.value = { ok: false, text: (e as Error).message }
  } finally {
    busy.value = false
  }
}
function onClosed() {
  if (open.value) return
  cancelTest()
  resetSoftware()
  autoSeq++
  activeAutoCancel?.()
  activeAutoCancel = null
  f.password = ''
  f.aiPassword = ''
  shownConn.value = null
  emit('close')
}
onBeforeUnmount(() => {
  cancelTest()
  resetSoftware()
  autoSeq++
  activeAutoCancel?.()
  activeAutoCancel = null
})
</script>

<template>
  <el-dialog v-model="open" :title="editing ? '修改数据库连接' : '新建数据库连接'" width="600px" append-to-body :close-on-click-modal="false" @closed="onClosed">
    <el-form label-width="96px" size="default" @submit.prevent>
      <el-form-item label="数据库">
        <el-select v-model="f.kind" :disabled="editing" class="grow">
          <el-option v-for="(l, k) in kindLabel" :key="k" :value="k" :label="l" />
        </el-select>
      </el-form-item>
      <template v-if="isSQLite">
        <el-form-item label="位置">
          <el-radio-group v-model="f.via">
            <el-radio :value="false">本机文件</el-radio>
            <el-radio :value="true">服务器上的文件（经 SSH 只读快照）</el-radio>
          </el-radio-group>
          <div v-if="f.via" class="note">连接时经 SSH 在服务器安全创建 WAL 一致性只读快照拉回本地查看（不修改线上文件），支持随时一键刷新快照。</div>
        </el-form-item>
        <el-form-item v-if="f.via" label="服务器">
          <el-select v-model="f.server" filterable :loading="loadingServers" placeholder="选项目里的服务器或「新建连接」" class="grow">
            <el-option-group v-for="g in groups" :key="g.label" :label="g.label">
              <el-option v-for="o in g.options" :key="o.value" :value="o.value" :label="o.label">
                <span>{{ o.label }}</span>
                <el-tag v-if="o.production" size="small" type="danger" class="prod">生产</el-tag>
              </el-option>
            </el-option-group>
          </el-select>
        </el-form-item>
        <el-form-item :label="f.via ? '远端路径' : '数据库文件'">
          <div class="row">
            <el-input v-model="f.file" class="grow" :placeholder="f.via ? '服务器上的绝对路径，例如 /opt/pocketbase/pb_data/data.db' : '选择现有的本机 SQLite 文件，或填写绝对路径'" />
            <el-button v-if="!f.via" @click="chooseSQLiteFile">选择文件…</el-button>
          </div>
        </el-form-item>
      </template>
      <template v-else>
      <el-form-item label="怎么连">
        <el-radio-group v-model="f.via">
          <el-tooltip :disabled="!from || !!from.endpoint.direct" :content="from?.endpoint.why" placement="top">
            <el-radio :value="false" :disabled="!!from && !from.endpoint.direct">{{ from ? '用服务器地址直接连' : '这台电脑直接连' }}</el-radio>
          </el-tooltip>
          <el-radio :value="true">经服务器（SSH 转发，不用开放数据库端口）</el-radio>
        </el-radio-group>
        <div v-if="from" class="note">
          <template v-if="!f.via">
            连 {{ from.host }}:{{ f.port }}，要这台电脑能连上这个端口（服务器的防火墙放行了）。
            <span v-if="probe?.state === 'checking'">正在试能不能连上…</span>
            <span v-else-if="probe?.state === 'ok'" class="ok">这台电脑能连上。</span>
            <span v-else-if="probe?.state === 'fail'" class="bad">这台电脑连不上：{{ probe.text }}。<el-button link type="primary" @click="f.via = true">改成经服务器连</el-button></span>
          </template>
          <template v-else>
            经 {{ from.via.title || from.via.target }} 的 SSH 连接转过去，服务器不用放行数据库端口。<template v-if="from.endpoint.why">（{{ from.endpoint.why }}）</template>
          </template>
        </div>
      </el-form-item>
      <template v-if="f.via">
        <el-form-item label="服务器">
          <div class="row">
            <el-select v-model="f.server" filterable :loading="loadingServers" placeholder="选项目里的服务器或「新建连接」" class="grow">
              <el-option-group v-for="g in groups" :key="g.label" :label="g.label">
                <el-option v-for="o in g.options" :key="o.value" :value="o.value" :label="o.label">
                  <span>{{ o.label }}</span>
                  <el-tag v-if="o.production" size="small" type="danger" class="prod">生产</el-tag>
                </el-option>
              </el-option-group>
            </el-select>
            <el-button :icon="Search" :disabled="!f.server" :loading="swLoading" @click="loadSoftware">从服务器的软件里选</el-button>
          </div>
        </el-form-item>
        <el-form-item v-if="swItems || swError" label=" ">
          <div class="sw">
            <div v-if="swError" class="sw-err">{{ swError }}</div>
            <div v-for="(sw, i) in swItems ?? []" :key="i" class="sw-item" @click="pickSoftware(sw)">
              <el-icon><Connection /></el-icon>
              <span>{{ swLabel(sw) }}</span>
            </div>
          </div>
        </el-form-item>
      </template>
      <el-form-item :label="f.via ? '数据库地址' : '地址'">
        <div v-if="useContainer" class="row">
          <span class="grow">容器 <b>{{ f.container }}</b> 里（端口没映射到服务器上，连接时查容器的地址）</span>
          <el-button link @click="f.container = ''; f.host = '127.0.0.1'">改成填地址</el-button>
        </div>
        <div v-else class="row">
          <el-input v-model="f.host" :placeholder="f.via ? '从服务器上看的地址，通常是 127.0.0.1' : 'IP 或域名'" class="grow" />
          <span>端口</span>
          <el-input-number v-model="f.port" :min="1" :max="65535" :controls="false" class="port" />
        </div>
        <div v-if="useContainer" class="row mt">
          <span>容器内端口</span>
          <el-input-number v-model="f.port" :min="1" :max="65535" :controls="false" class="port" />
        </div>
      </el-form-item>
      <el-form-item v-if="from" label="账号密码">
        <div class="cred" :class="credLoading ? '' : credMsg?.ok ? 'ok' : 'bad'">
          <template v-if="credLoading">正在从服务器上读账号密码…</template>
          <template v-else-if="credMsg">{{ credMsg.text }}</template>
        </div>
        <div v-if="auto" class="cred" :class="auto.state === 'ok' ? 'ok' : auto.state === 'testing' ? '' : 'bad'">
          {{ auto.text }}
          <el-button v-if="auto.state !== 'ok' && auto.state !== 'testing' && !f.via" link type="primary" @click="f.via = true">改成经服务器连</el-button>
        </div>
      </el-form-item>
      <el-form-item label="用户名">
        <el-input ref="userInput" v-model="f.user" :placeholder="isRedis ? '使用 ACL 用户时填写' : isMongo ? '未启用认证时留空' : ''" @input="userTouchedUser = true" />
      </el-form-item>
      <el-form-item label="密码">
        <el-input ref="pwInput" v-model="f.password" type="password" show-password :placeholder="editing ? '不改就留空' : f.software && f.via ? '可以不填：用 Ferry 安装时保存的密码' : '没有密码就留空'" autocomplete="new-password" @input="userTouchedPassword = true" />
        <GlassToggle v-model="f.savePassword" class="mt">记住密码（存在系统凭据库里）；不记住时每次打开 Ferry 后第一次连接要填</GlassToggle>
      </el-form-item>
      <el-form-item label="加密">
        <el-select v-model="f.tls" class="tls">
          <el-option value="auto" :label="f.via ? '自动（经 SSH 加密）' : isDameng ? '自动（使用达梦驱动的默认设置）' : isRedis || isMongo || isClickHouse ? '自动（不加密）' : f.kind === 'sqlserver' ? '自动（加密，不验证证书）' : '自动（数据库支持就加密）'" />
          <el-option value="off" label="不加密" />
          <el-option v-if="!isDameng" value="require" label="加密，不验证证书" />
          <el-option v-if="!isDameng" value="verify" label="加密并验证证书" />
        </el-select>
        <div class="note">
          <template v-if="isClickHouse">请填写 ClickHouse 原生协议端口，默认 9000，启用 TLS 时通常是 9440。</template>
          <template v-else-if="f.via">经服务器连时 SSH 已经加密了，一般不用再加。</template>
          <template v-else-if="isDameng">需要加密时可使用 SSH 转发。</template>
          <template v-else-if="isRedis || isMongo">数据库启用了 TLS 时，请选择加密并填写对应端口。</template>
          <template v-else>直接连云数据库（比如开了强制 SSL 的）选「加密」；「验证证书」要数据库的证书是正规机构签的、和地址对得上。</template>
        </div>
      </el-form-item>
      <el-form-item v-if="!isDameng" :label="isRedis ? '默认库编号' : '默认库'">
        <el-input v-model="f.database" :placeholder="isRedis ? '不填是 0（db0）' : f.kind === 'postgres' ? '不填连 postgres' : f.kind === 'kingbase' ? '不填连 test' : f.kind === 'sqlserver' ? '不填连 master' : isClickHouse ? '不填连 default' : '可以不填'" />
      </el-form-item>
      <el-form-item v-if="isMongo" label="认证库">
        <el-input v-model="f.authSource" placeholder="不填使用 admin" />
      </el-form-item>
      <el-form-item v-if="isMongo" label="副本集">
        <GlassToggle :model-value="f.direct || useContainer" :disabled="useContainer" @update:model-value="f.direct = $event">只连填写的节点</GlassToggle>
        <div class="note">发现副本集时，各节点地址须可从连接发起端访问。经 SSH 连接时由 SSH 服务器访问。</div>
      </el-form-item>
      </template>
      <el-form-item label="只读">
        <GlassToggle :model-value="(isSQLite && f.via) || f.readOnly" :disabled="isSQLite && f.via" @update:model-value="f.readOnly = $event">{{ isSQLite && f.via ? '远程 SQLite 经只读快照查看，固定只读' : isRedis ? '只许看，不许改键和值（命令行里也只能执行只读的命令）' : isMongo ? '只许查，不许改文档和集合' : '只许查，不许改数据和表结构' }}</GlassToggle>
        <span v-if="serverOpt?.production && !(isSQLite && f.via)" class="hint">（生产服务器，默认只读）</span>
      </el-form-item>
      <el-form-item label="AI">
        <GlassToggle v-model="f.ai">允许 AI 查询（编程软件经 MCP、Ferry 的 AI 助手）</GlassToggle>
        <div v-if="f.ai" class="note">
          <template v-if="isRedis">AI 能看有哪些键、执行只读的命令（GET、HGETALL、SCAN……，一次一条，最多 15 秒）；不能看配置和密码（CONFIG、ACL）。读到的数据会发给 AI 用的模型。</template>
          <template v-else-if="isMongo">AI 能看集合和索引、筛选文档（一次一条，最多 15 秒、500 条）；查出来的数据会发给 AI 用的模型。</template>
          <template v-else>AI 能看库表结构、执行只读查询（一次一条，最多 15 秒、500 行）；查出来的数据会发给 AI 用的模型。</template>
          <template v-if="!isSQLite && !f.savePassword && !f.software && !f.aiOwn"><br /><b>要勾选「记住密码」</b>：AI 不会问密码，没记住时连不上。</template>
        </div>
        <div v-if="f.ai && isSQLite" class="note">SQLite 通过本机文件权限访问，AI 使用 Ferry 进程的本机权限。</div>
        <GlassToggle v-if="f.ai && !isSQLite" v-model="f.aiOwn">AI 用单独的账号（建议给 AI 建一个只能查询的账号）</GlassToggle>
        <div v-if="useAIAccount" class="ai-account">
          <el-input v-model="f.aiUser" :placeholder="isRedis ? 'ACL 用户名' : '账号'" class="grow" />
          <el-input v-model="f.aiPassword" type="password" show-password :placeholder="editing && shownConn?.aiUser ? '密码（不改就留空）' : '密码'" autocomplete="new-password" class="grow" />
        </div>
        <div v-if="useAIAccount" class="note">AI 查询和修改都用这个账号，权限由数据库控制，密码存在系统凭据库里。</div>
        <GlassToggle v-if="f.ai" v-model="f.aiWrite" :disabled="f.readOnly">{{ isRedis ? '允许 AI 修改（加、改、删键和里面的数据）' : isMongo ? '允许 AI 修改（增删改文档，创建、重命名和删除集合）' : '允许 AI 修改（插入、修改、删除数据，建表改表）' }}</GlassToggle>
        <div v-if="f.ai && f.readOnly" class="note">连接设成了只读，AI 不能改。</div>
        <div v-else-if="f.ai && f.aiWrite" class="note">
          <template v-if="isRedis">每次都把完整的命令给你看，你同意后一起按顺序执行（MULTI/EXEC）。Redis 没有回滚：执行时出错的那条不生效，别的照常生效。不能清空库（FLUSHDB）、改配置、执行脚本。</template>
          <template v-else-if="isMongo">每次确认一条完整的操作。副本集和分片集群用事务执行批量更新、删除。单机修改多个文档时，失败可能部分生效。</template>
          <template v-else-if="isClickHouse">每次确认一条完整的 SQL。取消等待后，ClickHouse 的后台改动仍可能继续，已经生效的改动也可能无法撤回。</template>
          <template v-else-if="isDameng">每次确认完整的 SQL。建表改表需单独确认，执行后可能无法撤回。</template>
          <template v-else>每次都把完整的 SQL 给你看，你同意后才在一个事务里执行，失败全部撤回（MySQL 的建表改表撤不回）。不能建库删库、改账号权限。</template>
          编程软件要在「设置 → 命令行与 MCP」里允许请求改动；<template v-if="serverOpt?.production"><b>这是生产服务器：编程软件不能改，Ferry 的 AI 助手每次都要你确认。</b></template><template v-else>经生产服务器连的，编程软件不能改。</template>
        </div>
      </el-form-item>
      <el-form-item label="连接名">
        <el-input v-model="f.name" :placeholder="autoName" />
      </el-form-item>
    </el-form>
    <el-alert v-if="testMsg" :type="testMsg.ok ? 'success' : 'error'" :closable="false" :title="testMsg.text" class="msg" />
    <template #footer>
      <el-button :loading="testing" @click="test">测试连接</el-button>
      <el-button v-if="testing" type="warning" plain @click="cancelTest">停止测试</el-button>
      <el-button @click="open = false">取消</el-button>
      <el-button type="primary" :loading="busy" @click="save">保存</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.row {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
}
.grow {
  flex: 1;
  min-width: 0;
}
.port {
  width: 100px;
}
.tls {
  width: 240px;
}
.ai-account {
  display: flex;
  gap: 8px;
  width: 100%;
  margin: 4px 0;
}
.mt {
  margin-top: 6px;
}
.prod {
  margin-left: 6px;
}
.note {
  width: 100%;
  line-height: 1.5;
  color: var(--el-text-color-secondary);
  font-size: 12.5px;
}
.hint {
  margin-left: 6px;
  color: var(--el-text-color-secondary);
  font-size: 12.5px;
}
.sw {
  width: 100%;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  padding: 4px;
  max-height: 180px;
  overflow: auto;
}
.sw-err {
  color: var(--el-color-danger);
  font-size: 12.5px;
  padding: 4px 6px;
  white-space: pre-wrap;
}
.sw-item {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 8px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 13px;
  line-height: 1.4;
}
.sw-item:hover {
  background: var(--el-fill-color-light);
}
.msg {
  white-space: pre-wrap;
}
.cred {
  width: 100%;
  line-height: 1.5;
  font-size: 12.5px;
  color: var(--el-text-color-secondary);
}
.cred.ok,
.note .ok {
  color: var(--el-color-success);
}
.cred.bad,
.note .bad {
  color: var(--el-color-warning);
}
</style>

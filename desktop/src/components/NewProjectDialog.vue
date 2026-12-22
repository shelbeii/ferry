<script setup lang="ts">
// 新建项目向导：选项目目录 → 识别应用（可修改、可手动添加）→ 填服务器（可从已有连接填入、测试连接）→ 预览生成的 ferry.yaml → 创建（留在向导内按需预检，关闭后切入新项目）。
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ElCollapse, ElCollapseItem, ElMessage, ElMessageBox, ElStep, ElSteps } from 'element-plus'
import 'element-plus/es/components/collapse/style/css'
import 'element-plus/es/components/collapse-item/style/css'
import 'element-plus/es/components/steps/style/css'
import 'element-plus/es/components/step/style/css'
import {
  Plus,
  Delete,
  FolderOpened,
  MagicStick,
  ChatDotRound,
  CircleCheckFilled,
  WarningFilled,
  CircleCloseFilled,
  Connection as ConnIcon,
} from '@element-plus/icons-vue'
import { call, ferry, FerryError, type AiDetected, type Detected, type FerryLine, type Inspect, type NginxSite } from '../ferry'
import { pickDir, pickFile, pickMany, pickSaveFile } from '../platform'
import {
  addProject,
  appSettings,
  connections,
  connectionsPath,
  loadConnections,
  localRequest,
  selectProject,
  selinuxRequest,
  settingsRequest,
  trustRequest,
  secretRequest,
} from '../state'
import { findModelByName, usageText } from '../ai'
import { readCall, ReadCanceled, useReadRequests } from '../readRequests'
import { useInteractionScope } from '../interactionScope'
import {
  appFormFromDetected,
  applyPortChange,
  applyTypeChange,
  baseName,
  buildCreateSpec,
  checkTargetWarnings,
  collectProbePorts,
  createManualApp,
  defaultWebPort,
  detectRuntimeNeeds,
  formatEnvLines,
  isConnectionDataKey,
  isContainerApp,
  isDirApp,
  lines,
  needsInstalledNginx,
  needsTargetRunAs,
  nextWebPort,
  parseEnvLines,
  probeTargetKey,
  projectRel,
  resolveConnectionDataKey,
  sanitizeRunAs,
  serverJavaApps,
  siteLabel,
  siteStaticApps,
  usesPort,
  validateApp,
  validateWizardStep,
  type AppForm,
  type AppType,
  type CreateResult,
  type Preflight,
  type ProbeCheck,
  type ProbeResult,
  type TargetForm,
} from '../newProject'

const emit = defineEmits<{ close: []; created: [path: string] }>()
const visible = ref(true)
const captureContext = useInteractionScope(() => visible.value)
const reads = useReadRequests()
const isWindows = typeof navigator !== 'undefined' && /Win/i.test(navigator.platform || navigator.userAgent)

let idSeq = 0
const nextId = (prefix: string) => `${prefix}-${++idSeq}-${Math.random().toString(36).slice(2, 6)}`

let detectSequence = 0
let configSequence = 0
let previewSequence = 0
let configCheckTimer: ReturnType<typeof setTimeout> | undefined
const step = ref(0)

// ---------------------------------------------------------------- 第 1 步：目录

const dir = ref('')
const project = ref('')
const configPath = ref('')
const editConfig = ref(false)
const configExists = ref(false)
const detecting = ref(false)
const detected = ref<Detected>()
const detectError = ref('')

const proxyHint = 'http://127.0.0.1:8080'

const apps = ref<AppForm[]>([])
const targets = ref<TargetForm[]>([])
/** 第 2 步展开的应用（使用稳定的 app.id，删除其他应用时不会错位） */
const openApps = ref<string[]>([])
/** 上一次应用识别结果后的快照，用于判断用户是否手工改动过「应用」步骤 */
let lastDetectedAppsSnapshot = ''

const hasUnsavedAppEdits = () => apps.value.length > 0 && JSON.stringify(apps.value) !== lastDetectedAppsSnapshot

async function confirmOverwriteAppEdits(actionLabel: string): Promise<boolean> {
  if (!hasUnsavedAppEdits()) return true
  try {
    await ElMessageBox.confirm(`${actionLabel}会覆盖你在「应用」步骤中所做的修改，是否继续？`, '重新识别应用', {
      type: 'warning',
      confirmButtonText: '继续并覆盖',
      cancelButtonText: '保留当前设置',
    })
    return true
  } catch {
    return false
  }
}

async function chooseDir() {
  if (aiRunning.value) return
  const d = await pickDir('选择项目目录（代码所在的目录）')
  if (d) {
    if (!(await confirmOverwriteAppEdits('切换目录并识别'))) return
    dir.value = d
    await detect(true)
  }
}

async function detect(skipConfirm = false) {
  if (!dir.value.trim() || aiRunning.value) return
  if (!skipConfirm && !(await confirmOverwriteAppEdits('重新识别'))) return
  const current = captureContext()
  const sequence = ++detectSequence
  const directory = dir.value.trim()
  reads.cancel('detect')
  detecting.value = true
  detectError.value = ''
  aiSummary.value = ''
  try {
    const res = await reads.run('detect', (s) => readCall<Detected>(['detect', directory], s))
    if (!current() || sequence !== detectSequence || directory !== dir.value.trim()) return
    await applyDetected(res)
  } catch (e) {
    if (!current() || sequence !== detectSequence || directory !== dir.value.trim() || e instanceof ReadCanceled) return
    detectError.value = (e as Error).message
    detected.value = undefined
  } finally {
    if (sequence === detectSequence) detecting.value = false
  }
}

/** 用识别结果（规则或 AI 的）填好第 2 步的应用 */
async function applyDetected(d: Detected) {
  detected.value = d
  dir.value = d.dir
  project.value = d.project
  // 若目录里已有 ferry.yaml / ferry.yml，优先指向它，防止误在旁边再生成一份
  configPath.value = d.config ? d.config.replace(/\\/g, '/') : d.dir.replace(/[\\/]+$/, '') + '/ferry.yaml'
  editConfig.value = false
  apps.value = d.apps.map((s) => appFormFromDetected(s, nextId('app')))
  // 前端各用一个端口（不和后端、彼此重复），接口转发指向本项目里的后端
  for (const a of apps.value) if (a.type === 'static') a.port = nextWebPort(apps.value, a)
  linkProxies()
  openApps.value = apps.value.filter((a) => needsLook(a)).map((a) => a.id)
  lastDetectedAppsSnapshot = JSON.stringify(apps.value)
  await checkConfig()
}

// ---------------------------------------------------------------- AI 识别（ferry detect --ai）

const aiOpen = ref(false)
const aiHint = ref('')
const aiModelId = ref('')
const aiRunning = ref(false)
const aiLog = ref<{ callId?: string; kind: 'read' | 'say'; text: string }[]>([])
const aiError = ref('')
const aiSummary = ref('')
const aiUsage = ref('')
let aiKill: (() => Promise<void>) | undefined
let aiStopped = false
onBeforeUnmount(() => {
  if (configCheckTimer) clearTimeout(configCheckTimer)
  aiStopped = true
  void aiKill?.().catch(() => undefined)
})
const aiModels = computed(() => appSettings.value?.ai?.models ?? [])
const aiModel = computed(
  () => aiModels.value.find((m) => m.id === aiModelId.value) ?? aiModels.value.find((m) => m.id === appSettings.value?.ai?.default) ?? aiModels.value[0],
)
const aiLogBox = ref<HTMLElement>()

function onAiLine(l: FerryLine) {
  if (l.kind !== 'ai') return
  const ev = l as FerryLine & { type: string; text?: string; call?: { id?: string; name: string }; result?: string; isError?: boolean }
  if (ev.type === 'output' && ev.text) {
    aiLog.value.push({ callId: ev.call?.id, kind: 'read', text: ev.text })
  } else if (ev.type === 'text' && ev.text?.trim()) {
    aiLog.value.push({ kind: 'say', text: ev.text.trim() })
  } else if (ev.type === 'result' && ev.isError && ev.call?.name !== 'submit_apps') {
    // 并行工具调用按 call.id 精确匹配对应行；无 call.id 时退回最近一条 read
    const match =
      (ev.call?.id ? [...aiLog.value].reverse().find((x) => x.callId === ev.call?.id && x.kind === 'read') : undefined) ??
      [...aiLog.value].reverse().find((x) => x.kind === 'read')
    const reason = (ev.result ?? '').split('\n')[0]
    if (match) match.text += `（没给 AI 看：${reason}）`
    else aiLog.value.push({ kind: 'read', text: `没给 AI 看：${reason}` })
  } else if (ev.type === 'result' && ev.isError && ev.call?.name === 'submit_apps') {
    aiLog.value.push({ kind: 'read', text: '交回的结果有问题，让 AI 改' })
  } else {
    return
  }
  setTimeout(() => aiLogBox.value?.scrollTo({ top: aiLogBox.value.scrollHeight }))
}

async function aiDetect() {
  const m = aiModel.value
  if (!dir.value.trim() || !m || aiRunning.value) return
  if (!(await confirmOverwriteAppEdits('AI 识别'))) return
  const current = captureContext()
  const directory = dir.value.trim()
  aiRunning.value = true
  aiStopped = false
  aiLog.value = []
  aiError.value = ''
  aiSummary.value = ''
  aiUsage.value = ''
  const env: Record<string, string> = aiHint.value.trim() ? { FERRY_AI_MESSAGE: aiHint.value.trim() } : {}
  const run = ferry<AiDetected>(['detect', directory, '--ai', '--model', m.id], onAiLine, env)
  aiKill = run.kill
  const r = await run.done
  aiKill = undefined
  aiRunning.value = false
  if (!current() || directory !== dir.value.trim()) return
  if (r.data?.usage && r.data.usage.input + r.data.usage.output > 0) {
    aiUsage.value = usageText(r.data.usage, findModelByName(aiModels.value, r.data.model ?? '') ?? m)
  }
  if (aiStopped) {
    aiError.value = '已停止，识别结果没有变'
    return
  }
  if (!r.ok || !r.data) {
    aiError.value = r.error || 'AI 识别失败'
    return
  }
  detectError.value = ''
  await applyDetected(r.data)
  aiSummary.value = r.data.summary || `找到 ${r.data.apps.length} 个应用`
}

async function aiStop() {
  aiStopped = true
  await aiKill?.()
}

function openAiSettings() {
  settingsRequest.value = 'ai'
}

/** 配置文件的位置是不是已经有文件了（有就不能创建，可以直接添加它） */
async function checkConfig() {
  const sequence = ++configSequence
  const path = configPath.value.trim()
  configExists.value = false
  if (!/\.ya?ml$/i.test(path)) return
  try {
    const r = await call<{ exists: boolean }>(['create', '-c', path, '--check'])
    if (sequence === configSequence && path === configPath.value.trim()) configExists.value = r.exists
  } catch {
    // 检查不了时到最后一步再说
  }
}

function scheduleCheckConfig() {
  if (configCheckTimer) clearTimeout(configCheckTimer)
  configCheckTimer = setTimeout(() => {
    void checkConfig()
  }, 300)
}

async function chooseConfigPath() {
  const picked = await pickSaveFile('选择配置文件保存位置', configPath.value || 'ferry.yaml', 'ferry 配置', ['yaml', 'yml'])
  if (!picked) return
  configPath.value = picked
  editConfig.value = true
  await checkConfig()
}

let skipCloseConfirm = false

async function addExisting(p: string) {
  if (!p) return
  try {
    const info = await call<Inspect>(['inspect', '-c', p])
    await addProject({ path: p, name: info.project })
    if (info.problems?.length) localRequest.value = p // 这台电脑上缺私钥、源码目录：打开本机设置
  } catch {
    await addProject({ path: p, name: project.value || 'project' })
  }
  ElMessage.success('已添加')
  emit('created', p)
  skipCloseConfirm = true
  visible.value = false
}

// ---------------------------------------------------------------- 第 2 步：应用

function addApp(type: AppType) {
  const a = createManualApp(type, apps.value, nextId('app'))
  apps.value.push(a)
  openApps.value = [...openApps.value, a.id]
}

function removeApp(id: string) {
  apps.value = apps.value.filter((a) => a.id !== id)
  openApps.value = openApps.value.filter((x) => x !== id)
  for (const t of targets.value) {
    delete t.siteDirs[id]
    delete t.javaPaths[id]
  }
}

/** 有后端端口的应用（接口转发可以指向它们） */
const backends = computed(() => apps.value.filter((a) => a.include && a.type !== 'static' && a.port))
const reLocal = /^(https?:\/\/)(?:localhost|127\.0\.0\.1|0\.0\.0\.0)(?::(\d+))?(\/.*)?$/

function proxyTo(to: string, port: number): string {
  const m = reLocal.exec(to.trim())
  return `http://127.0.0.1:${port}${m?.[3] ?? ''}`
}

/** 识别出的接口转发来自开发配置（通常是 localhost:8080）：本项目只有一个后端时直接指向它 */
function linkProxies() {
  const bs = backends.value
  for (const w of apps.value.filter((a) => a.type === 'static')) {
    for (const p of w.proxies) {
      const m = reLocal.exec(p.to.trim())
      if (!m || !bs.length) continue
      const port = Number(m[2] || 80)
      if (bs.some((b) => b.port === port)) continue
      if (bs.length === 1) {
        p.to = proxyTo(p.to, bs[0].port!)
        w.notes.push(`接口转发 ${p.path} 改成了指向本项目的 ${bs[0].name}（端口 ${bs[0].port}）`)
      } else {
        w.notes.push(`接口转发 ${p.path} 指向的端口 ${port} 不是本项目里任何应用的端口：用右边的「指向」选一个后端`)
      }
    }
  }
}

/** 要显示的提醒：用 Ferry 提供的 JDK 且版本够用时，「需要 Java N」的提醒就不用看了 */
function visibleNotes(a: AppForm): string[] {
  return a.notes.filter((n) => !(n.startsWith('需要 Java') && a.javaSource === 'ferry' && a.runtimeJava >= (a.needJava ?? 0)))
}

const needsLook = (a: AppForm) => visibleNotes(a).length > 0 || (a.type !== 'static' && !a.port)

function onTypeChange(a: AppForm) {
  applyTypeChange(a, apps.value)
}

function onPortChange(a: AppForm, old?: number) {
  applyPortChange(a, old)
}

function onServeModeChange(a: AppForm) {
  if ((a.serve === 'standalone' || a.serve === 'installed') && !a.port) {
    a.port = nextWebPort(apps.value, a)
  }
}

const appError = (a: AppForm) => validateApp(a, project.value)

function nodeDepsHow(a: AppForm): string {
  const hint = `${a.command} ${a.notes.join(' ')}`.toLowerCase()
  if (hint.includes('pnpm')) return 'pnpm install --frozen-lockfile'
  if (hint.includes('yarn')) return 'yarn install --frozen-lockfile'
  if (hint.includes('bun')) return 'bun install --frozen-lockfile'
  return 'npm ci'
}

// ---------------------------------------------------------------- 第 3 步：服务器

function newTarget(): TargetForm {
  const id = nextId('tgt')
  return {
    id,
    probeSession: id,
    probePath: '',
    environment: '',
    name: targets.value.length ? `server-${targets.value.length + 1}` : 'prod',
    host: '',
    port: 22,
    user: 'root',
    sudo: false,
    sudoAuth: 'nopasswd',
    auth: 'key',
    identityFile: '',
    localIdentityFile: '',
    root: `/opt/${project.value || 'myapp'}`,
    rootTouched: false,
    runAs: sanitizeRunAs(project.value),
    runAsTouched: false,
    arch: '',
    ferryDir: '/usr/local/lib/ferry',
    connection: '',
    nginxInstance: '',
    siteDirs: {},
    javaPaths: {},
    more: false,
    probing: false,
    probeError: '',
    probedKey: '',
    creatingUser: false,
    checking: false,
    preflightError: '',
  }
}

// 项目名改了之后，未手工改过的默认部署目录与运行用户跟着同步
watch(project, (val) => {
  const root = `/opt/${val || 'myapp'}`
  const runAs = sanitizeRunAs(val)
  for (const t of targets.value) {
    if (!t.rootTouched) t.root = root
    if (!t.runAsTouched) t.runAs = runAs
  }
})

const included = computed(() => apps.value.filter((a) => a.include))
const needsRunAs = computed(() => needsTargetRunAs(apps.value))
const needsNginx = computed(() => needsInstalledNginx(apps.value))
const siteApps = computed(() => siteStaticApps(apps.value))
const javaServerApps = computed(() => serverJavaApps(apps.value))

onMounted(() => {
  loadConnections().catch(() => {})
})

const connOf = (name: string) => connections.value.find((c) => c.name === name)

/** 从已有连接填入地址、登录方式；若私钥在 Ferry 数据目录里，则仅记为本机私钥（写入 local.json），不污染共享 ferry.yaml */
function fillFromConnection(t: TargetForm, name: string) {
  const c = connOf(name)
  t.connection = name
  t.environment = ''
  if (!c) return
  t.host = c.host
  t.port = c.port || 22
  t.user = c.user || 'root'
  t.auth = c.auth
  t.sudo = t.user !== 'root'
  t.sudoAuth = c.sudoAuth === 'password' ? 'password' : 'nopasswd'
  if (isConnectionDataKey(c.identityFile)) {
    t.localIdentityFile = resolveConnectionDataKey(c.identityFile, connectionsPath.value)
    t.identityFile = ''
  } else {
    t.identityFile = c.identityFile
    t.localIdentityFile = ''
  }
}

function onTargetUserInput(t: TargetForm) {
  if (t.user.trim() && t.user.trim() !== 'root') {
    t.sudo = true
  }
}

async function pickIdentityFile(t: TargetForm) {
  const picked = await pickFile('选择 SSH 私钥文件', '私钥', [])
  if (!picked) return
  t.identityFile = picked
  t.localIdentityFile = ''
}

function onIdentityFileInput(t: TargetForm) {
  if (t.identityFile.trim()) t.localIdentityFile = ''
}

/** 连接固定的主机公钥：地址、端口、用户都没改过时才沿用 */
function pinnedKey(t: TargetForm): string {
  const c = connOf(t.connection)
  return c && c.host === t.host.trim() && (c.port || 22) === t.port && (c.user || 'root') === (t.user || 'root') ? c.hostKey : ''
}

const runtimeNeeds = computed(() => detectRuntimeNeeds(apps.value))
const probePorts = computed(() => collectProbePorts(apps.value))
const targetKey = (t: TargetForm) => probeTargetKey(t, needsRunAs.value, probePorts.value, runtimeNeeds.value)

/** 连接、核对主机公钥、输入密码都失败时：弹出对应的对话框，把 retry 直接交给全局对话框（避免并发信任互相覆盖）。 */
function handleConnError(e: unknown, config: string, target: string, retry: () => void): string {
  const err = e as FerryError
  if (err instanceof FerryError && err.unknownHost) {
    trustRequest.value = { target, config, retry }
    return '第一次连接这台服务器：请先核对主机公钥'
  }
  if (err instanceof FerryError && err.needSecret && err.detail) {
    secretRequest.value = { detail: err.detail, config, retry }
    return err.detail.kind.endsWith('rejected') ? '密码不对，请重新输入' : '需要输入密码'
  }
  return err.message
}

function reconcileTargetProbe(t: TargetForm, r: ProbeResult) {
  // 1. Nginx 实例：原选中项失效时清理，仅 1 个时自动选中
  const instances = r.nginxInstances ?? []
  if (!instances.some((n) => n.name === t.nginxInstance)) {
    t.nginxInstance = instances.length === 1 ? instances[0].name : ''
  }
  // 2. 已有站点：原选中项失效时清理，仅 1 个可用站点时自动选中
  const usableSites = (r.sites ?? []).filter((s) => !s.disabled)
  for (const a of siteApps.value) {
    const cur = t.siteDirs[a.id] ?? ''
    if (!usableSites.some((s) => (s.dir || s.root) === cur)) {
      t.siteDirs[a.id] = usableSites.length === 1 ? usableSites[0].dir || usableSites[0].root : ''
    }
  }
  // 3. 服务器 JDK：原选中项不在检测结果里时，自动挑选满足版本要求的第一个
  const javas = r.javas ?? []
  for (const a of javaServerApps.value) {
    const cur = t.javaPaths[a.id] ?? ''
    if (cur && javas.some((j) => j.path === cur)) continue
    const fit = javas.find((j) => !a.needJava || (j.major && j.major >= a.needJava)) ?? javas[0]
    if (fit) t.javaPaths[a.id] = fit.path
    else if (cur) delete t.javaPaths[a.id]
  }
}

async function prepareTargetProbe(t: TargetForm): Promise<string> {
  const user = t.user.trim() || 'root'
  const useSudo = user !== 'root' && t.sudo
  const prep = await call<{ path: string }>(['probe', 'prepare'], {
    FERRY_PROBE_VALUE: JSON.stringify({
      session: t.probeSession,
      projectDir: dir.value,
      targets: [
        {
          name: t.name.trim(),
          host: t.host.trim(),
          port: t.port,
          user,
          auth: t.auth,
          identityFile: t.auth === 'password' ? '' : t.identityFile.trim(),
          localIdentityFile: t.auth === 'password' ? '' : t.localIdentityFile.trim(),
          connection: t.connection,
          sudoAuth: useSudo && t.sudoAuth === 'password' ? 'password' : '',
        },
      ],
    }),
  })
  t.probePath = prep.path
  return prep.path
}

async function probe(t: TargetForm) {
  if (t.probing) return
  const current = captureContext()
  t.probing = true
  t.probeError = ''
  const key = targetKey(t)
  let operationPath = t.probePath
  try {
    operationPath = await prepareTargetProbe(t)
    if (!current() || key !== targetKey(t) || !targets.value.includes(t)) return
    const rt = runtimeNeeds.value
    const r = await reads.run(`probe:${t.id}`, (s) =>
      readCall<ProbeResult>(['probe', t.name.trim(), '-c', operationPath], s, {
        FERRY_PROBE_VALUE: JSON.stringify({
          root: t.root.trim(),
          runAs: needsRunAs.value ? t.runAs.trim() : '',
          ferryDir: t.ferryDir.trim(),
          ports: probePorts.value,
          needDocker: rt.needDocker,
          needCompose: rt.needCompose,
          needPython: rt.needPython,
          needNode: rt.needNode,
          nodePM: rt.nodePM,
        }),
      }),
    )
    if (!current() || key !== targetKey(t) || !targets.value.includes(t)) return
    t.probe = r
    reconcileTargetProbe(t, r)
    t.probedKey = key
    if (r.priv === 'sudo' && t.user.trim() !== 'root') t.sudo = true
  } catch (e) {
    if (!current() || key !== targetKey(t) || e instanceof ReadCanceled) return
    t.probe = undefined
    t.probeError = handleConnError(e, operationPath, t.name.trim(), () => {
      if (current() && key === targetKey(t)) void probe(t)
    })
  } finally {
    t.probing = false
  }
}

async function createUser(t: TargetForm) {
  if (t.creatingUser || t.probing || probeStale(t)) return
  const current = captureContext()
  const key = targetKey(t)
  t.creatingUser = true
  let operationPath = t.probePath
  try {
    if (!operationPath) {
      operationPath = await prepareTargetProbe(t)
      if (!current() || key !== targetKey(t) || !targets.value.includes(t)) return
    }
    await call(['probe', t.name.trim(), '-c', operationPath, '--create-user', t.runAs.trim()])
    if (!current() || key !== targetKey(t) || !targets.value.includes(t)) return
    ElMessage.success(`已创建运行用户 ${t.runAs.trim()}`)
    await probe(t)
  } catch (e) {
    if (current() && key === targetKey(t) && targets.value.includes(t)) {
      ElMessage.error(
        handleConnError(e, operationPath, t.name.trim(), () => {
          if (current() && key === targetKey(t) && targets.value.includes(t)) void createUser(t)
        }),
      )
    }
  } finally {
    t.creatingUser = false
  }
}

function allChecks(t: TargetForm): ProbeCheck[] {
  return checkTargetWarnings(t, included.value, targets.value)
}

function fixGoarch(t: TargetForm) {
  const arch = t.probe?.arch
  if (!arch) return
  for (const a of included.value) {
    if (a.type !== 'binary') continue
    const parsed = parseEnvLines(a.buildEnvText)
    if (!parsed.invalidLine && parsed.map.GOARCH) {
      parsed.map.GOARCH = arch
      a.buildEnvText = formatEnvLines(parsed.map)
    }
  }
  ElMessage.success(`已把 Go 程序的 GOARCH 改成 ${arch}`)
}

function fixDotnetRid(t: TargetForm) {
  const arch = t.probe?.arch
  if (arch !== 'amd64' && arch !== 'arm64') return
  const wantRid = arch === 'arm64' ? 'linux-arm64' : 'linux-x64'
  const otherRid = arch === 'arm64' ? 'linux-x64' : 'linux-arm64'
  for (const a of included.value) {
    if (a.type === 'dotnet' && a.command.includes(otherRid)) {
      a.command = a.command.replaceAll(otherRid, wantRid)
    }
  }
  ElMessage.success(`已把 .NET 发布目标改成 ${wantRid}`)
}

function switchInstalledToStandalone() {
  for (const a of included.value) {
    if (a.type === 'static' && a.serve === 'installed') {
      a.serve = 'standalone'
      if (!a.port) a.port = nextWebPort(apps.value, a)
    }
  }
  ElMessage.success('已切换为「由 Ferry 自动安装并独立运行 Nginx」')
}

function switchSiteToStandalone(a: AppForm) {
  a.serve = 'standalone'
  if (!a.port) a.port = nextWebPort(apps.value, a)
  ElMessage.success(`${a.name} 已切换为「由 Ferry 自动安装并独立运行 Nginx」`)
}

function switchJavaToFerry(a: AppForm) {
  a.javaSource = 'ferry'
  if (a.needJava && a.runtimeJava < a.needJava) {
    a.runtimeJava = [8, 11, 17, 21, 25].find((v) => v >= a.needJava!) ?? 21
  }
  ElMessage.success(`${a.name} 已切换为「由 Ferry 自动提供 JDK ${a.runtimeJava}」`)
}

function selectedSiteOf(t: TargetForm, appId: string): NginxSite | undefined {
  const picked = t.siteDirs[appId]
  return t.probe?.sites?.find((s) => (s.dir || s.root) === picked)
}

const probeErrors = (t: TargetForm) => allChecks(t).filter((c) => c.level === 'error').length
const probeStale = (t: TargetForm) => !!t.probe && t.probedKey !== targetKey(t)

// ---------------------------------------------------------------- 校验与预览

const validation = computed(() =>
  validateWizardStep(step.value, {
    aiRunning: aiRunning.value,
    detected: detected.value,
    dir: dir.value,
    project: project.value,
    configPath: configPath.value,
    configExists: configExists.value,
    apps: apps.value,
    targets: targets.value,
    isProbeStale: probeStale,
  }),
)

const stepError = computed(() => validation.value.error)

function revealStepError() {
  if (step.value === 1 && validation.value.badAppId && !openApps.value.includes(validation.value.badAppId)) {
    openApps.value = [...openApps.value, validation.value.badAppId]
  }
}

const preview = ref('')
const problems = ref<string[]>([])
const previewWarnings = ref<string[]>([])
const exists = ref(false)
const previewing = ref(false)
const creating = ref(false)
/** 创建好的配置文件；创建后留在这一页，可以接着预检，关闭向导时再切换到新项目 */
const createdPath = ref('')
const createdProjectName = ref('')
const createdLocalWarning = ref('')
const registered = ref(false)
const registerError = ref('')
const registering = ref(false)

// ---------------------------------------------------------------- 附带文件与路径选择

const rel = (p: string) => projectRel(p, dir.value, isWindows)

async function pickArtifact(a: AppForm) {
  const picked =
    a.type === 'static'
      ? await pickDir('选择网站目录（里面要有 index.html）')
      : a.type === 'java'
        ? await pickFile('选择可执行 jar', 'jar', ['jar'])
        : isDirApp(a.type)
          ? await pickDir('选择要上传的目录')
          : await pickFile('选择 Linux 可执行文件', '', [])
  if (picked) a.artifact = rel(picked)
}

function artifactHint(a: AppForm) {
  const made = (a.sharedBuild && a.buildGroup) || a.command.trim() ? '构建出的' : '现成的'
  const what =
    a.type === 'static'
      ? '网站目录（里面要有 index.html）'
      : a.type === 'java'
        ? '可执行 jar'
        : a.type === 'dotnet'
          ? 'dotnet publish 输出的目录'
          : isDirApp(a.type)
            ? `目录（整个上传，${a.type === 'python' ? '.venv、__pycache__' : 'node_modules'}、.git 不传）`
            : 'Linux 可执行文件'
  return `${made}${what}；可以是项目目录里的相对路径，也可以是完整路径`
}

async function addFiles(a: AppForm, directory: boolean) {
  const picked = await pickMany(directory ? '选择要附带的文件夹' : '选择要附带的文件', directory)
  for (const p of picked) a.files.push({ from: rel(p), to: '', exec: false })
}

const fileCandidates = (a: AppForm) => a.configFiles.filter((c) => !a.files.some((f) => f.from.trim() === c))

function spec() {
  return buildCreateSpec({
    projectDir: dir.value,
    project: project.value,
    apps: apps.value,
    targets: targets.value,
    pinnedKey,
  })
}

async function loadPreview() {
  const current = captureContext()
  const seq = ++previewSequence
  reads.cancel('preview')
  previewing.value = true
  previewWarnings.value = []
  try {
    const r = await reads.run('preview', (s) =>
      readCall<CreateResult>(['create', '-c', configPath.value.trim(), '--dry-run'], s, { FERRY_CREATE_VALUE: JSON.stringify(spec()) }),
    )
    if (!current() || seq !== previewSequence) return
    preview.value = r.content
    problems.value = r.problems ?? []
    previewWarnings.value = r.warnings ?? []
    exists.value = r.exists
  } catch (e) {
    if (!current() || seq !== previewSequence || e instanceof ReadCanceled) return
    preview.value = ''
    problems.value = [(e as Error).message]
    previewWarnings.value = []
  } finally {
    if (seq === previewSequence) previewing.value = false
  }
}

async function next() {
  if (stepError.value) {
    revealStepError()
    return
  }
  if (step.value === 1 && !targets.value.length) targets.value.push(newTarget())
  step.value++
  if (step.value === 3) await loadPreview()
}

async function registerCreatedProject() {
  if (!createdPath.value || registering.value) return
  registering.value = true
  registerError.value = ''
  try {
    // select: false —— 先加入项目列表但不立即挂载 ProjectView，避免与向导内的预检并发抢占 SSH / 密码框 / 主机核对框
    await addProject({ path: createdPath.value, name: createdProjectName.value }, { select: false })
    registered.value = true
  } catch (e) {
    registered.value = false
    registerError.value = (e as Error).message
  } finally {
    registering.value = false
  }
}

async function create() {
  if (creating.value || createdPath.value) return
  creating.value = true
  const name = project.value
  try {
    const r = await call<CreateResult>(['create', '-c', configPath.value.trim()], { FERRY_CREATE_VALUE: JSON.stringify(spec()) })
    createdPath.value = r.path
    createdProjectName.value = name
    createdLocalWarning.value = r.localWarning ?? ''
    await registerCreatedProject()
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    creating.value = false
  }
}

/** 创建后：对一台服务器预检（会装上 Ferry 的 agent，不改动应用） */
async function preflight(t: TargetForm) {
  if (t.checking || !createdPath.value) return
  const current = captureContext()
  const cfg = createdPath.value
  t.checking = true
  t.preflightError = ''
  try {
    const res = await reads.run(`preflight:${t.id}`, (s) => readCall<Preflight>(['preflight', t.name.trim(), '-c', cfg], s))
    if (!current() || cfg !== createdPath.value) return
    t.preflight = res
  } catch (e) {
    if (!current() || cfg !== createdPath.value || e instanceof ReadCanceled) return
    t.preflight = undefined
    t.preflightError = handleConnError(e, cfg, t.name.trim(), () => {
      if (current() && cfg === createdPath.value) void preflight(t)
    })
  } finally {
    t.checking = false
  }
}

/** 创建后：在预检发现 SELinux 错配或 Enforcing 时弹出快捷处理窗口，完成后重新预检 */
function openPreflightSELinux(t: TargetForm) {
  if (!createdPath.value) return
  selinuxRequest.value = {
    config: createdPath.value,
    target: t.name.trim(),
    status: t.preflight?.selinuxInfo,
    onUpdated: () => void preflight(t),
  }
}

async function confirmDiscardIfNeeded(): Promise<boolean> {
  if (skipCloseConfirm || createdPath.value) return true
  if (step.value === 0 && !detected.value && !aiRunning.value) return true
  try {
    await ElMessageBox.confirm('当前新建项目尚未保存，确定放弃并关闭吗？', '关闭新建项目向导', {
      type: 'warning',
      confirmButtonText: '放弃并关闭',
      cancelButtonText: '继续编辑',
    })
    return true
  } catch {
    return false
  }
}

async function handleBeforeClose(done: () => void) {
  if (await confirmDiscardIfNeeded()) done()
}

async function requestCancel() {
  if (await confirmDiscardIfNeeded()) {
    skipCloseConfirm = true
    visible.value = false
  }
}

function finishWizard() {
  skipCloseConfirm = true
  visible.value = false
}

function onDialogClosed() {
  // 向导关闭时再切入新创建的项目，保证 ProjectView 与向导预检彻底解耦
  if (createdPath.value && registered.value) {
    void selectProject(createdPath.value)
    emit('created', createdPath.value)
  }
  emit('close')
}

const typeLabel: Record<AppType, string> = {
  java: 'Java（jar）',
  binary: '原生程序',
  static: '前端静态站点',
  python: 'Python',
  node: 'Node 服务端',
  dotnet: '.NET',
  docker: 'Docker 容器',
  compose: 'Docker Compose',
}

const staticServeDesc: Record<AppForm['serve'], string> = {
  standalone: '由 Ferry 部署时自动准备并独立运行 Nginx，不依赖服务器预先安装软件，空白服务器和离线创建均可直接使用',
  installed: '复用系统 Nginx 或在连接的「软件」页中安装的 Nginx 实例，仅向站点目录写入配置，可与其他项目共用 80/443 端口（下一步需测试连接选择实例）',
  site: '服务器上已有 Nginx / OpenResty（含 1Panel、宝塔、容器内 Nginx）在运行此站点时使用：部署只替换网站目录里的文件，不改配置、不重启（下一步需测试连接选择站点）',
  files: '只把静态文件放到服务器上，由你自己配置 Web 服务器指向它',
}

const registryHint: Record<string, string> = { python: '可选，如 https://mirrors.aliyun.com/pypi/simple', node: '可选，如 https://registry.npmmirror.com' }
const execPlaceholder = '一行一个参数；${running} 是服务器上运行中的版本目录'
const execHint: Record<string, string> = {
  python: '第一项是程序：${running}/.venv/bin/ 下是服务器上装好依赖的 venv（uvicorn、gunicorn 写在 requirements.txt 里）',
  node: '第一项是程序：node 在服务器的 PATH 里找（要先装 Node.js），也可以写完整路径',
  dotnet: '第一项是程序：自带运行时发布的程序；用 dotnet 运行时写 dotnet 和 .dll 的路径',
}

function proxySummary(a: AppForm): string {
  const entries = a.proxies.filter((p) => p.path.trim() && p.to.trim())
  return entries.length ? `，${entries.map((p) => `${p.path.trim()} → ${p.to.trim()}`).join('，')}` : ''
}

/** 第 4 步的大白话摘要：每个应用一行 */
function appSummary(a: AppForm): string {
  const port = a.port ? `，端口 ${a.port}` : ''
  const build =
    a.sharedBuild && a.buildGroup
      ? `构建：${a.groupCommand.replaceAll('${each:module}', a.module)}（和同工程的应用一起部署时只打包一次）`
      : a.command
        ? `构建：${a.command}`
        : '不构建，直接用现有产物'
  if (a.type === 'static') {
    if (a.serve === 'files') return `${a.name}：前端网站，仅发布文件并手动接入 nginx。${build}`
    if (a.serve === 'site') return `${a.name}：前端网站，仅替换服务器上已有站点的网站目录文件。${build}`
    const mode = a.serve === 'standalone' ? '由 Ferry 独立运行的 nginx 托管' : '由选定的 nginx 软件实例托管'
    return `${a.name}：前端网站，${mode}${port}${proxySummary(a)}。${build}`
  }
  if (a.type === 'java') {
    const jdk = a.javaSource === 'ferry' ? `JDK ${a.runtimeJava}（由 Ferry 提供）` : `用服务器上的 JDK`
    return `${a.name}：Java 程序，${jdk}${port}。${build}`
  }
  if (a.type === 'docker') {
    const src = a.dockerBuild ? `构建 ${a.dockerBuild}${a.dockerImage ? ' → ' + a.dockerImage : ''}` : `镜像 ${a.dockerImage}`
    return `${a.name}：Docker 容器（${src}）${port}。`
  }
  if (a.type === 'compose') {
    return `${a.name}：Docker Compose 栈（${lines(a.composeFiles).join('、')}）${port}。`
  }
  if (isDirApp(a.type)) return `${a.name}：${typeLabel[a.type]}（${a.kind}）${port}，启动命令 ${lines(a.exec).join(' ')}。${build}`
  return `${a.name}：原生程序${port}。${build}`
}

const sizeText = (mb: number) => (mb >= 1024 ? `${(mb / 1024).toFixed(1)} GB` : `${mb} MB`)

const form = reactive({ labelWidth: '112px' })
const levelIcon = { ok: CircleCheckFilled, warn: WarningFilled, error: CircleCloseFilled }
</script>

<template>
  <el-dialog
    v-model="visible"
    title="新建项目"
    width="min(1080px, 94vw)"
    top="4vh"
    class="project-wizard"
    append-to-body
    :close-on-click-modal="false"
    :before-close="handleBeforeClose"
    @closed="onDialogClosed"
  >
    <el-steps :active="createdPath ? 4 : step" finish-status="success" simple class="steps">
      <el-step title="项目目录" />
      <el-step title="应用" />
      <el-step title="服务器" />
      <el-step title="预览并创建" />
    </el-steps>

    <div class="body">
      <!-- 1. 目录 -->
      <template v-if="step === 0">
        <el-form :label-width="form.labelWidth">
          <el-form-item label="项目目录">
            <div class="row">
              <el-input v-model="dir" :disabled="aiRunning" placeholder="代码所在的目录，如 D:\work\myshop" class="mono" @keyup.enter="detect()" />
              <el-button :icon="FolderOpened" :disabled="aiRunning" @click="chooseDir">选择</el-button>
              <el-button :icon="MagicStick" :loading="detecting" :disabled="!dir.trim() || aiRunning" @click="detect()">识别</el-button>
              <el-button :icon="ChatDotRound" :type="aiOpen ? 'primary' : 'default'" :plain="aiOpen" :disabled="!dir.trim()" @click="aiOpen = !aiOpen">AI 识别</el-button>
            </div>
          </el-form-item>
          <!-- AI 识别：规则认不出、认不全时，让 AI 看项目里的文件 -->
          <el-form-item v-if="aiOpen" label="AI 识别">
            <div class="ai-box">
              <template v-if="!aiModels.length">
                <span class="muted small">还没有配置 AI 模型。</span>
                <el-button link type="primary" size="small" @click="openAiSettings">去「设置 → AI」添加</el-button>
              </template>
              <template v-else>
                <div class="ai-row">
                  <el-select v-if="aiModels.length > 1" v-model="aiModelId" :placeholder="aiModel?.name" size="small" class="ai-model" :disabled="aiRunning">
                    <el-option v-for="m in aiModels" :key="m.id" :label="m.name" :value="m.id" />
                  </el-select>
                  <el-input
                    v-model="aiHint"
                    size="small"
                    placeholder="可以补充说明（可选），如：后端在 server 目录，用 make build 构建；前端是 admin 目录"
                    :disabled="aiRunning"
                    @keyup.enter="aiDetect"
                  />
                  <el-button v-if="!aiRunning" type="primary" size="small" @click="aiDetect">开始识别</el-button>
                  <el-button v-else size="small" @click="aiStop">停止</el-button>
                </div>
                <div class="muted small">
                  会把项目的目录结构和构建文件、配置文件等发给「{{ aiModel?.name }}」；.env、私钥、证书这类文件不读，看着像密码、密钥的内容会遮掉。
                  AI 只看文件，不执行命令、不改文件；在规则识别的结果上检查、修正、补充。
                </div>
                <div v-if="aiLog.length || aiRunning" ref="aiLogBox" class="ai-log">
                  <div v-for="(l, i) in aiLog" :key="i" :class="l.kind === 'read' ? 'muted mono' : ''">{{ l.kind === 'read' ? '· ' + l.text : l.text }}</div>
                  <div v-if="aiRunning" class="muted"><el-icon class="is-loading"><MagicStick /></el-icon> AI 正在看……</div>
                </div>
                <el-alert v-if="aiError" type="error" :title="aiError" :closable="false" show-icon />
                <div v-if="aiSummary" class="ev-ok small">AI 识别完成：{{ aiSummary }}</div>
                <div v-if="aiUsage" class="muted small">用量：{{ aiUsage }}</div>
              </template>
            </div>
          </el-form-item>
          <el-alert v-if="detectError" type="error" :title="detectError" :closable="false" show-icon class="gap" />
          <template v-if="detected">
            <el-form-item label="项目名">
              <el-input v-model="project" class="mono short" />
              <span class="muted small ml">小写字母、数字和 . _ -；默认的部署目录 /opt/&lt;项目名&gt; 和 systemd 单元名会用到</span>
            </el-form-item>
            <el-form-item label="识别结果">
              <div v-if="detected.apps.length" class="found">
                <div>找到 {{ detected.apps.length }} 个应用，下一步可以修改、取消勾选或手动添加：</div>
                <div class="found-list">
                  <el-tag v-for="(a, idx) in detected.apps" :key="a.name + a.workdir + idx" size="small" :type="a.ai ? 'warning' : 'info'" class="mono">
                    {{ a.name }} · {{ a.kind }}{{ a.ai ? ' · AI' : '' }}
                  </el-tag>
                </div>
                <div v-if="detected.apps.some((a) => a.ai)" class="muted small">标了 AI 的是 AI 识别新加或改过的，下一步里请核对</div>
              </div>
              <span v-else class="muted">
                没有识别出应用（会扫描项目目录下最多三层，支持 Maven / Gradle 的 Java、带 build 脚本的前端、Go、Python、Node 服务端、.NET、Docker / Compose）。
                可以点上面的「AI 识别」让 AI 看看，或者下一步手动添加
              </span>
            </el-form-item>
            <el-form-item label="配置文件">
              <div class="full">
                <template v-if="!editConfig">
                  <span class="mono">{{ configPath }}</span>
                  <el-button link type="primary" size="small" class="ml" @click="editConfig = true">手动修改</el-button>
                  <el-button link type="primary" size="small" @click="chooseConfigPath">选择位置</el-button>
                </template>
                <div v-else class="row">
                  <el-input v-model="configPath" class="mono" @input="scheduleCheckConfig" @change="checkConfig" />
                  <el-button :icon="FolderOpened" @click="chooseConfigPath">浏览</el-button>
                </div>
                <div class="muted small">
                  建议放在项目根目录，跟代码一起提交：相对路径按它所在的目录计算{{ detected.git ? '' : '；这个目录不是 git 仓库，版本列表里不会显示提交和分支' }}
                </div>
              </div>
            </el-form-item>
            <el-alert v-if="configExists" type="warning" :closable="false" show-icon class="gap">
              <template #title>
                <span class="mono">{{ configPath }}</span> 已经有了，不会覆盖
                <el-button size="small" type="primary" link @click="addExisting(configPath)">直接添加它</el-button>
                <el-button v-if="!editConfig" size="small" link @click="editConfig = true">换个位置</el-button>
              </template>
            </el-alert>
          </template>
        </el-form>
      </template>

      <!-- 2. 应用 -->
      <template v-else-if="step === 1">
        <div class="toolbar">
          <span class="muted small">路径都相对项目目录 <span class="mono">{{ dir }}</span>；有提醒、没填端口的应用已展开</span>
          <span class="spacer" />
          <el-dropdown @command="addApp">
            <el-button :icon="Plus" size="small">添加应用</el-button>
            <template #dropdown>
              <el-dropdown-menu>
                <el-dropdown-item command="java">Java（jar）</el-dropdown-item>
                <el-dropdown-item command="binary">原生程序（Go 等）</el-dropdown-item>
                <el-dropdown-item command="static">前端静态站点</el-dropdown-item>
                <el-dropdown-item command="python">Python（FastAPI、Flask、Django）</el-dropdown-item>
                <el-dropdown-item command="node">Node 服务端（Next.js、NestJS、Express）</el-dropdown-item>
                <el-dropdown-item command="dotnet">.NET（ASP.NET Core）</el-dropdown-item>
                <el-dropdown-item command="docker">Docker 容器（Dockerfile / 镜像）</el-dropdown-item>
                <el-dropdown-item command="compose">Docker Compose 栈</el-dropdown-item>
              </el-dropdown-menu>
            </template>
          </el-dropdown>
        </div>
        <el-empty v-if="!apps.length" description="还没有应用：点右上角「添加应用」" :image-size="60" />
        <el-collapse v-model="openApps" class="app-list">
          <el-collapse-item v-for="a in apps" :key="a.id" :name="a.id" class="app-panel">
            <template #title>
              <div class="app-title" @click.stop>
                <el-checkbox v-model="a.include" />
              </div>
              <div class="app-heading">
                <span class="app-name mono" :class="{ off: !a.include }">{{ a.name || '（未命名）' }}</span>
                <el-tag size="small" type="info">{{ typeLabel[a.type] }}</el-tag>
                <el-tag v-if="a.include && appError(a)" size="small" type="danger">有错误</el-tag>
                <el-tag v-if="a.include && visibleNotes(a).length" size="small" type="warning">{{ visibleNotes(a).length }} 条提醒</el-tag>
                <span class="muted small">{{ a.kind }}</span>
                <span v-if="a.port && usesPort(a)" class="muted small">端口 {{ a.port }}</span>
                <span v-else-if="a.include && a.type !== 'static'" class="warn-text small">没填端口</span>
                <span class="muted small mono ellipsis">{{ a.type === 'docker' ? (a.dockerImage || a.dockerBuild) : a.type === 'compose' ? lines(a.composeFiles).join(', ') : a.artifact }}</span>
              </div>
            </template>
            <el-form :label-width="form.labelWidth" size="small" :disabled="!a.include">
              <div class="grid">
                <el-form-item label="应用名"><el-input v-model="a.name" class="mono" /></el-form-item>
                <el-form-item label="类型">
                  <el-select v-model="a.type" @change="onTypeChange(a)">
                    <el-option v-for="(l, t) in typeLabel" :key="t" :value="t" :label="l" />
                  </el-select>
                </el-form-item>
              </div>
              <el-form-item v-if="!isContainerApp(a.type) && a.buildGroup" label="共用构建">
                <div class="full">
                  <el-checkbox v-model="a.sharedBuild">和同一个 Maven 工程的其他应用一起部署时只打包一次（module = {{ a.module }}）</el-checkbox>
                  <el-input v-if="a.sharedBuild" v-model="a.groupCommand" class="mono mt-6" placeholder="共用构建命令，如 ./mvnw package -pl ${each:module} -am -DskipTests" />
                </div>
              </el-form-item>
              <template v-if="!isContainerApp(a.type) && (!a.sharedBuild || !a.buildGroup)">
                <el-form-item label="构建命令">
                  <el-input v-model="a.command" class="mono" placeholder="不填 = 不构建，直接用现有产物" />
                </el-form-item>
                <el-form-item label="构建目录"><el-input v-model="a.workdir" class="mono" placeholder="." /></el-form-item>
              </template>
              <el-form-item v-if="a.type === 'binary'" label="构建环境变量">
                <el-input v-model="a.buildEnvText" type="textarea" :rows="2" class="mono" placeholder="一行一个 KEY=值，如 GOOS=linux、GOARCH=amd64、CGO_ENABLED=0" />
              </el-form-item>
              <el-form-item v-if="!isContainerApp(a.type)" label="构建产物">
                <el-input v-model="a.artifact" class="mono">
                  <template #append>
                    <el-button :icon="FolderOpened" @click="pickArtifact(a)">{{ a.type === 'static' || isDirApp(a.type) ? '选择文件夹' : '选择文件' }}</el-button>
                  </template>
                </el-input>
                <div class="muted small">{{ artifactHint(a) }}</div>
              </el-form-item>
              <template v-if="a.type === 'docker'">
                <div class="grid">
                  <el-form-item label="构建目录"><el-input v-model="a.dockerBuild" class="mono" placeholder="本机 Dockerfile 所在目录，如 .；用现成镜像时留空" /></el-form-item>
                  <el-form-item label="镜像名"><el-input v-model="a.dockerImage" class="mono" placeholder="现成镜像或推送目标，如 ghcr.io/org/app:v1" /></el-form-item>
                </div>
                <div class="grid">
                  <el-form-item label="Dockerfile"><el-input v-model="a.dockerfile" class="mono" placeholder="可选，默认 Dockerfile" /></el-form-item>
                  <el-form-item label="传输方式">
                    <el-select v-model="a.dockerTransfer">
                      <el-option value="" label="默认（构建用 save，纯镜像用 registry）" />
                      <el-option value="save" label="save（本机增量直传镜像层）" />
                      <el-option value="registry" label="registry（经镜像仓库拉取 / 推送）" />
                    </el-select>
                  </el-form-item>
                </div>
                <div class="grid">
                  <el-form-item label="端口映射"><el-input v-model="a.dockerPorts" type="textarea" :rows="2" class="mono" placeholder="一行一条，如 127.0.0.1:8080:8080" /></el-form-item>
                  <el-form-item label="挂载卷"><el-input v-model="a.dockerVolumes" type="textarea" :rows="2" class="mono" placeholder="一行一条，如 ${data}:/data" /></el-form-item>
                </div>
                <el-form-item label="运行环境变量"><el-input v-model="a.svcEnv" type="textarea" :rows="2" class="mono" placeholder="一行一个 KEY=值（敏感密钥建议在项目创建后用 service.secrets 配置）" /></el-form-item>
              </template>
              <template v-if="a.type === 'compose'">
                <el-form-item label="Compose 文件"><el-input v-model="a.composeFiles" type="textarea" :rows="2" class="mono" placeholder="一行一个相对项目目录的路径，如 compose.yaml" /></el-form-item>
                <div class="grid">
                  <el-form-item label="项目名"><el-input v-model="a.composeProject" class="mono" placeholder="可选，默认跟随 systemd 单元名" /></el-form-item>
                  <el-form-item label="构建传输">
                    <el-select v-model="a.dockerTransfer">
                      <el-option value="" label="默认（save 增量直传）" />
                      <el-option value="save" label="save（本机增量直传镜像层）" />
                      <el-option value="registry" label="registry（经镜像仓库推送）" />
                    </el-select>
                  </el-form-item>
                </div>
                <el-form-item label="运行环境变量"><el-input v-model="a.svcEnv" type="textarea" :rows="2" class="mono" placeholder="一行一个 KEY=值，写入 .ferry-compose.env 供 compose 插值" /></el-form-item>
              </template>
              <template v-if="isDirApp(a.type)">
                <el-form-item label="启动命令">
                  <el-input v-model="a.exec" type="textarea" :rows="3" class="mono" :placeholder="execPlaceholder" />
                  <div class="muted small">{{ execHint[a.type] }}</div>
                </el-form-item>
                <div class="grid">
                  <el-form-item label="运行环境变量">
                    <el-input v-model="a.svcEnv" type="textarea" :rows="2" class="mono" placeholder="一行一个，如 PORT=3000" />
                  </el-form-item>
                  <el-form-item label="不上传">
                    <el-input v-model="a.exclude" type="textarea" :rows="2" class="mono" placeholder="一行一个，如 tests、*.log（常见的已默认不传）" />
                  </el-form-item>
                </div>
                <el-form-item v-if="a.type !== 'dotnet'" label="依赖镜像源">
                  <el-input v-model="a.registry" class="mono" :placeholder="registryHint[a.type]" />
                  <div class="muted small">
                    依赖在服务器上装（{{ a.type === 'python' ? 'venv + pip install -r requirements.txt' : nodeDepsHow(a) }}），依赖文件没变的部署直接用上次装好的；国内服务器建议填镜像源
                  </div>
                </el-form-item>
              </template>
              <el-form-item v-if="a.type !== 'static' && !isDirApp(a.type)" label="附带文件">
                <div class="proxies">
                  <div v-for="(f, j) in a.files" :key="j" class="row proxy-row">
                    <el-input v-model="f.from" class="mono" placeholder="本机路径，如 config.yaml" />
                    <span class="muted arrow">→</span>
                    <el-input v-model="f.to" class="mono file-to" :placeholder="baseName(f.from) || '同名'" />
                    <el-tooltip :show-after="HOVER_DELAY" content="脚本等要能执行的文件" placement="top">
                      <el-checkbox v-model="f.exec">可执行</el-checkbox>
                    </el-tooltip>
                    <el-button :icon="Delete" text @click="a.files.splice(j, 1)" />
                  </div>
                  <div class="row file-add">
                    <el-button :icon="Plus" size="small" link type="primary" @click="addFiles(a, false)">添加文件</el-button>
                    <el-button :icon="Plus" size="small" link type="primary" @click="addFiles(a, true)">添加文件夹</el-button>
                    <el-button size="small" link type="primary" @click="a.files.push({ from: '', to: '', exec: false })">手动填写</el-button>
                  </div>
                  <div v-if="fileCandidates(a).length" class="file-cands">
                    <span class="muted small">项目里找到：</span>
                    <el-tag v-for="c in fileCandidates(a)" :key="c" size="small" class="mono file-cand" @click="a.files.push({ from: c, to: '', exec: false })">
                      + {{ c }}
                    </el-tag>
                  </div>
                  <div class="muted small">
                    程序要读的配置文件、证书等。部署时和程序放在同一个目录（也是程序运行时的当前目录），每次部署都重新上传，回滚时跟着回到旧版本。
                    右边填放到服务器上叫什么，可以带目录，如 config/application.yml；不填就用原来的名字。程序只能读、不能改这些文件
                  </div>
                </div>
              </el-form-item>
              <el-alert v-for="n in visibleNotes(a)" :key="n" type="warning" :title="n" :closable="false" show-icon class="note" />

              <template v-if="a.type === 'static'">
                <el-form-item label="运行方式">
                  <div class="full">
                    <el-select v-model="a.serve" style="width: 100%" @change="onServeModeChange(a)">
                      <el-option value="standalone" label="由 Ferry 自动安装并独立运行 Nginx（推荐）" />
                      <el-option value="installed" label="使用服务器上已安装的 Nginx 实例" />
                      <el-option value="site" label="只换服务器上已有站点的文件（1Panel、宝塔、容器里的 OpenResty / Nginx）" />
                      <el-option value="files" label="仅发布文件，手动接入网站" />
                    </el-select>
                    <div class="muted small mt-4">{{ staticServeDesc[a.serve] }}</div>
                  </div>
                </el-form-item>
                <template v-if="a.serve === 'standalone' || a.serve === 'installed'">
                  <el-form-item label="站点域名">
                    <el-input v-model="a.domains" placeholder="可选，多个域名用空格或逗号分隔" />
                    <div class="muted small">不填为此端口的默认站点；同端口的多个站点请填写不同域名。</div>
                  </el-form-item>
                  <el-form-item label="端口">
                    <el-input-number v-model="a.port" :min="1" :max="65535" controls-position="right" />
                    <span class="muted small ml">网站的访问端口，如 http://服务器地址:{{ a.port || defaultWebPort }}/</span>
                  </el-form-item>
                  <el-form-item label="接口转发">
                    <div class="proxies">
                      <div v-for="(p, j) in a.proxies" :key="j" class="row proxy-row">
                        <el-input v-model="p.path" class="mono proxy-path" placeholder="/api/" />
                        <span class="muted arrow">→</span>
                        <el-input v-model="p.to" class="mono" :placeholder="proxyHint" />
                        <el-dropdown v-if="backends.length" @command="(port: number) => (p.to = proxyTo(p.to, port))">
                          <el-button size="small" text>指向…</el-button>
                          <template #dropdown>
                            <el-dropdown-menu>
                              <el-dropdown-item v-for="b in backends" :key="b.id" :command="b.port">{{ b.name }}（端口 {{ b.port }}）</el-dropdown-item>
                            </el-dropdown-menu>
                          </template>
                        </el-dropdown>
                        <el-button :icon="Delete" text @click="a.proxies.splice(j, 1)" />
                      </div>
                      <el-button
                        :icon="Plus"
                        size="small"
                        link
                        type="primary"
                        @click="a.proxies.push({ path: '/api/', to: backends.length === 1 ? `http://127.0.0.1:${backends[0].port}` : proxyHint })"
                      >
                        添加一条
                      </el-button>
                      <div class="muted small">
                        页面请求后端接口的路径前缀转给后端。后端地址末尾带 / 时去掉前缀再转发（/prod-api/user → 后端的 /user），不带时原样转发
                      </div>
                    </div>
                  </el-form-item>
                  <el-form-item label="前端路由">
                    <el-checkbox v-model="a.spa">history 路由：找不到的路径都返回 index.html（Vue Router、React Router 的 history 模式需要）</el-checkbox>
                  </el-form-item>
                </template>
                <template v-else-if="a.serve === 'site'">
                  <el-alert
                    type="info"
                    :closable="false"
                    class="note"
                    title="下一步测试连接后会列出服务器上的已有站点，选择对应站点即可；首次部署前会自动备份原目录，支持「回到接管前」。"
                  />
                </template>
                <template v-else>
                  <el-form-item label="nginx 链接">
                    <el-input v-model="a.link" class="mono" placeholder="可选，如 /usr/share/nginx/html/myshop" />
                    <div class="muted small">维护一个指向当前版本的链接，nginx 的 root 指向它；不填则 root 指向 &lt;部署目录&gt;/apps/{{ a.name }}/running</div>
                  </el-form-item>
                  <el-form-item label="切换后执行"><el-input v-model="a.reload" class="mono" placeholder="可选，如 nginx -t && nginx -s reload" /></el-form-item>
                </template>
              </template>
              <template v-else>
                <el-form-item v-if="a.type === 'java'" label="JDK">
                  <el-radio-group v-model="a.javaSource">
                    <el-radio value="ferry">由 Ferry 提供（推荐）</el-radio>
                    <el-radio value="server">用服务器上已有的 java</el-radio>
                  </el-radio-group>
                  <div class="row jdk-row">
                    <template v-if="a.javaSource === 'ferry'">
                      <el-select v-model="a.runtimeJava" style="width: 120px">
                        <el-option v-for="v in [8, 11, 17, 21, 25]" :key="v" :value="v" :label="`JDK ${v}`" />
                      </el-select>
                      <span class="muted small">部署时自动下载（本机已有就不下载）并上传到服务器，服务器不用预先安装</span>
                    </template>
                    <el-input v-else v-model="a.java" class="mono" placeholder="服务器上 java 的绝对路径，如 /usr/lib/jvm/java-17/bin/java" />
                  </div>
                  <div class="muted small">
                    {{ a.needJava ? `这个项目需要 Java ${a.needJava} 或更高。` : '' }}部署前会检查版本是否够用{{ a.javaSource === 'server' ? '；下一步「测试连接」会列出服务器上的 java 并可直接挑选' : '' }}
                  </div>
                </el-form-item>
                <div class="grid">
                  <el-form-item v-if="a.type === 'java'" label="JVM 参数">
                    <el-input v-model="a.jvmArgs" type="textarea" :rows="2" class="mono" placeholder="一行一个" />
                  </el-form-item>
                  <el-form-item v-if="!isDirApp(a.type) && !isContainerApp(a.type)" label="程序参数">
                    <el-input v-model="a.args" type="textarea" :rows="2" class="mono" placeholder="一行一个，如 --spring.profiles.active=prod" />
                  </el-form-item>
                </div>
                <el-form-item v-if="a.type === 'java' || a.type === 'binary'" label="运行环境变量">
                  <el-input v-model="a.svcEnv" type="textarea" :rows="2" class="mono" placeholder="一行一个 KEY=值（敏感密钥建议在项目创建后用 service.secrets 配置）" />
                </el-form-item>
                <div class="grid">
                  <el-form-item label="端口">
                    <el-input-number v-model="a.port" :min="1" :max="65535" controls-position="right" @change="(_n: number | undefined, o: number | undefined) => onPortChange(a, o)" />
                    <div v-if="!a.port" class="warn-text small">没填端口：按「进程持续运行 10 秒」判断是否启动成功，也检查不了端口冲突</div>
                  </el-form-item>
                  <el-form-item label="HTTPS 域名">
                    <el-input v-model="a.httpsDomains" placeholder="可选，如 api.example.com" />
                    <div v-if="a.httpsDomains && !a.port && a.health !== 'http'" class="warn-text small">请填写后端端口或 HTTP 健康检查地址</div>
                  </el-form-item>
                  <el-form-item label="就绪判断">
                    <el-select v-model="a.health">
                      <el-option value="tcp" label="端口能连上" />
                      <el-option value="http" label="HTTP 地址返回成功" />
                      <el-option value="none" label="进程持续运行 10 秒" />
                    </el-select>
                  </el-form-item>
                </div>
                <el-form-item v-if="a.health === 'http'" label="检查地址"><el-input v-model="a.healthUrl" class="mono" /></el-form-item>
                <el-form-item v-if="a.type === 'java'" label="日志">
                  <el-checkbox v-model="a.fileLogs">日志文件写到运行中版本目录的 logs/（和程序放在一起，可在 Ferry 里查看以往版本的日志）</el-checkbox>
                </el-form-item>
              </template>
              <el-form-item label=" ">
                <el-button link type="primary" size="small" @click="a.more = !a.more">
                  {{
                    a.more
                      ? '收起更多设置'
                      : a.type === 'static' && a.serve !== 'standalone'
                        ? '更多设置（构建环境变量、单独的部署目录）'
                        : '更多设置（单元名、构建环境变量、单独的部署目录）'
                  }}
                </el-button>
              </el-form-item>
              <template v-if="a.more">
                <el-form-item v-if="a.type !== 'static' || a.serve === 'standalone'" label="单元名">
                  <el-input v-model="a.unit" class="mono" :placeholder="`默认 ${project}-${a.name.toLowerCase()}；服务器上已有的同名服务会被接管`" />
                </el-form-item>
                <el-form-item v-if="!isContainerApp(a.type) && a.type !== 'binary'" label="构建环境变量">
                  <el-input v-model="a.buildEnvText" type="textarea" :rows="2" class="mono" placeholder="一行一个 KEY=值，如 NODE_OPTIONS=--max-old-space-size=4096" />
                </el-form-item>
                <el-form-item label="单独部署目录">
                  <el-input v-model="a.root" class="mono" placeholder="一般不用填" />
                  <div class="muted small">
                    默认放在服务器的部署目录（下一步填写）下的 apps/{{ a.name }}；只有要把这个应用放到别的分区（如数据盘 /data/xxx）时才填，对所有服务器生效
                  </div>
                </el-form-item>
              </template>
              <el-button :icon="Delete" size="small" text type="danger" @click="removeApp(a.id)">删除这个应用</el-button>
            </el-form>
          </el-collapse-item>
        </el-collapse>
      </template>

      <!-- 3. 服务器 -->
      <template v-else-if="step === 2">
        <div class="toolbar">
          <span class="muted small">可以添加多台服务器（如测试、生产）；密码不写在配置里，第一次连接时输入</span>
          <span class="spacer" />
          <el-button :icon="Plus" size="small" @click="targets.push(newTarget())">添加服务器</el-button>
        </div>
        <div v-for="(t, i) in targets" :key="t.id" class="target">
          <el-form :label-width="form.labelWidth" size="small">
            <el-form-item v-if="connections.length" label="从连接填入">
              <el-select :model-value="t.connection" placeholder="选一个已有的连接，自动填好地址和登录方式" clearable style="width: 420px" @change="(v: string) => fillFromConnection(t, v ?? '')">
                <el-option v-for="c in connections" :key="c.name" :value="c.name" :label="c.title">
                  <span>{{ c.title }}</span>
                  <span class="muted small mono ml">{{ c.user }}@{{ c.host }}:{{ c.port }}</span>
                </el-option>
              </el-select>
            </el-form-item>
            <el-form-item label="环境类型" required>
              <el-radio-group v-model="t.environment">
                <el-radio value="other">非生产</el-radio>
                <el-radio value="production">生产（开启生产保护）</el-radio>
              </el-radio-group>
              <span class="muted small ml">名称不会自动开启生产保护</span>
            </el-form-item>
            <div class="grid3">
              <el-form-item label="名称"><el-input v-model="t.name" class="mono" placeholder="如 prod、test" /></el-form-item>
              <el-form-item label="地址"><el-input v-model="t.host" class="mono" placeholder="IP 或域名" /></el-form-item>
              <el-form-item label="SSH 端口"><el-input-number v-model="t.port" :min="1" :max="65535" controls-position="right" /></el-form-item>
            </div>
            <div class="grid3">
              <el-form-item label="登录用户"><el-input v-model="t.user" class="mono" @input="onTargetUserInput(t)" /></el-form-item>
              <el-form-item label="登录方式">
                <el-radio-group v-model="t.auth">
                  <el-radio value="key">密钥</el-radio>
                  <el-radio value="password">密码</el-radio>
                </el-radio-group>
              </el-form-item>
              <el-form-item v-if="t.user.trim() && t.user.trim() !== 'root'" label="sudo">
                <el-checkbox v-model="t.sudo">用 sudo 执行部署</el-checkbox>
              </el-form-item>
              <el-form-item v-if="t.user.trim() && t.user.trim() !== 'root' && t.sudo" label="sudo 认证">
                <el-radio-group v-model="t.sudoAuth">
                  <el-radio-button value="nopasswd">免密</el-radio-button>
                  <el-radio-button value="password">使用密码</el-radio-button>
                </el-radio-group>
              </el-form-item>
            </div>
            <el-form-item v-if="t.auth === 'key'" label="私钥">
              <div class="full">
                <el-input
                  v-model="t.identityFile"
                  class="mono"
                  :placeholder="t.localIdentityFile ? '已关联该连接的本机私钥；如需写入共享配置可在此填写路径' : '可选：不填用 ~/.ssh 下的默认私钥或 ssh-agent；也可以创建后用「配置免密登录」生成'"
                  @input="onIdentityFileInput(t)"
                >
                  <template #append>
                    <el-button :icon="FolderOpened" @click="pickIdentityFile(t)">选择</el-button>
                  </template>
                </el-input>
                <div v-if="t.localIdentityFile && !t.identityFile.trim()" class="local-key-note small mt-4">
                  <el-tag size="small" type="success">仅本机设置</el-tag>
                  <span>已沿用该连接的本机私钥（创建时自动写入本机设置 local.json，不写入共享 ferry.yaml）</span>
                  <el-button link type="primary" size="small" @click="t.localIdentityFile = ''">改用默认私钥</el-button>
                </div>
              </div>
            </el-form-item>
            <div v-else class="muted small hint">
              密码不写进配置：点下面的「测试连接」，连上服务器后会弹出输入密码的框（可以记到系统凭据库，以后不用再输）
            </div>
            <div class="grid3">
              <el-form-item label="部署目录">
                <el-input v-model="t.root" class="mono" @input="t.rootTouched = true" />
              </el-form-item>
              <el-form-item label="运行用户">
                <el-input v-model="t.runAs" class="mono" :disabled="!needsRunAs" @input="t.runAsTouched = true" />
              </el-form-item>
              <el-form-item label="CPU 架构">
                <el-select v-model="t.arch" :empty-values="[null, undefined]">
                  <el-option value="" :label="t.probe?.arch ? `自动（检测到 ${t.probe.arch}）` : '自动'" />
                  <el-option value="amd64" label="amd64（x86_64）" />
                  <el-option value="arm64" label="arm64（aarch64）" />
                </el-select>
              </el-form-item>
            </div>
            <div class="muted small hint">
              各应用会放在：<span v-for="(a, k) in included" :key="a.id" class="mono">{{ k ? '；' : '' }}{{ a.name }} → {{ (a.root.trim() || t.root || '?').replace(/\/$/, '') }}/apps/{{ a.name }}{{ a.root.trim() ? '（单独设置）' : '' }}</span>
            </div>
            <div class="muted small hint">部署目录不存在会自动创建；权限不对、运行用户不存在时，部署会自动处理</div>
            <el-form-item label=" ">
              <el-button link type="primary" size="small" @click="t.more = !t.more">{{ t.more ? '收起更多设置' : '更多设置（Ferry 组件目录）' }}</el-button>
            </el-form-item>
            <el-form-item v-if="t.more" label="Ferry 组件目录">
              <el-input v-model="t.ferryDir" class="mono" />
              <div class="muted small">ferry 的服务器端组件（agent）和 Ferry 提供的 JDK 放在这里，同一台服务器上的项目共用；必须归 root、其他用户不可写</div>
            </el-form-item>

            <div class="probe">
              <div class="row probe-bar">
                <el-button :icon="ConnIcon" :loading="t.probing" :disabled="!t.host.trim() || t.creatingUser" @click="probe(t)">{{ t.probe ? '重新测试' : '测试连接并检查服务器' }}</el-button>
                <span v-if="probeStale(t)" class="warn-text small">测试之后改过设置，建议重新测试</span>
                <span v-else-if="!t.probe && !t.probeError" class="muted small">连上服务器看看权限、运行用户、端口、磁盘空间、运行环境等，只查看、不改动服务器</span>
              </div>
              <el-alert v-if="t.probeError" type="error" :title="t.probeError" :closable="false" show-icon class="gap" />

              <!-- 使用已安装的 Nginx 实例 -->
              <el-form-item v-if="needsNginx" label="nginx 实例" class="gap">
                <div class="full">
                  <el-select v-model="t.nginxInstance" style="width: 100%" :placeholder="t.probe ? '选择已识别的 nginx' : '先测试连接，再选择 nginx'">
                    <el-option
                      v-for="n in t.probe?.nginxInstances ?? []"
                      :key="n.name"
                      :value="n.name"
                      :label="`${n.hosting?.system ? '系统 Nginx' : n.name}（${n.unit}${n.version ? ' · ' + n.version : ''}）`"
                    />
                  </el-select>
                  <div v-if="t.probe && !(t.probe.nginxInstances?.length)" class="warn-text small mt-4">
                    未检测到可托管站点的 Nginx 实例。
                    <el-button link type="primary" size="small" @click="switchInstalledToStandalone">改用「由 Ferry 独立运行 Nginx」</el-button>
                  </div>
                  <div v-else class="muted small mt-4">可选择系统 nginx 或 Ferry 安装的独立实例；只向已识别的站点目录添加本站点配置。</div>
                  <div v-if="t.probe?.nginxInstances?.find((n) => n.name === t.nginxInstance)?.hosting?.sites" class="muted small mono">
                    站点目录：{{ t.probe.nginxInstances.find((n) => n.name === t.nginxInstance)?.hosting?.sites }}
                  </div>
                </div>
              </el-form-item>

              <!-- 替换服务器上已有站点目录的文件 -->
              <el-form-item v-for="a in siteApps" :key="'site-' + a.id" :label="siteApps.length > 1 ? `站点（${a.name}）` : '已有站点'" class="gap">
                <div class="full">
                  <el-select v-model="t.siteDirs[a.id]" style="width: 100%" :placeholder="t.probe ? '选择服务器上已有的站点' : '先测试连接，扫描服务器上的站点'">
                    <el-option
                      v-for="s in t.probe?.sites ?? []"
                      :key="(s.dir || s.root) + (s.conf ?? '')"
                      :value="s.dir || s.root"
                      :disabled="!!s.disabled"
                      :label="siteLabel(s)"
                    />
                  </el-select>
                  <div v-if="t.probe && !(t.probe.sites?.length)" class="warn-text small mt-4">
                    没有找到正在运行的 nginx / OpenResty 站点（需要 root 或免密 sudo 才能查看）。
                    <el-button link type="primary" size="small" @click="switchSiteToStandalone(a)">改用 Ferry 独立运行 Nginx</el-button>
                  </div>
                  <div v-else-if="selectedSiteOf(t, a.id)" class="muted small mt-4">
                    网站目录：<span class="mono">{{ selectedSiteOf(t, a.id)?.dir || selectedSiteOf(t, a.id)?.root }}</span>
                    <template v-if="selectedSiteOf(t, a.id)?.dir && selectedSiteOf(t, a.id)?.dir !== selectedSiteOf(t, a.id)?.root">
                      （容器内 {{ selectedSiteOf(t, a.id)?.root }}）
                    </template>
                    <template v-if="selectedSiteOf(t, a.id)?.conf"> · 配置 {{ selectedSiteOf(t, a.id)?.conf }}</template>
                  </div>
                  <div v-for="s in (t.probe?.sites ?? []).filter((x) => x.disabled)" :key="'dis-' + s.root + s.conf" class="muted small">
                    {{ siteLabel(s) }}：{{ s.disabled }}
                  </div>
                </div>
              </el-form-item>

              <!-- 选择服务器上已有的 JDK -->
              <template v-if="t.probe && javaServerApps.length">
                <el-form-item v-for="a in javaServerApps" :key="'jdk-' + a.id" :label="javaServerApps.length > 1 ? `JDK（${a.name}）` : '服务器 JDK'" class="gap">
                  <div class="full">
                    <el-select
                      v-if="t.probe.javas?.length"
                      v-model="t.javaPaths[a.id]"
                      style="width: 100%"
                      allow-create
                      filterable
                      :placeholder="`默认 ${a.java}`"
                    >
                      <el-option v-for="j in t.probe.javas" :key="j.path" :value="j.path" :label="`Java ${j.major || j.version} · ${j.path}`" />
                    </el-select>
                    <div v-else class="warn-text small">
                      未在这台服务器上检测到 JDK。
                      <el-button link type="primary" size="small" @click="switchJavaToFerry(a)">改用 Ferry 自动提供 JDK</el-button>
                    </div>
                  </div>
                </el-form-item>
              </template>

              <ul v-if="t.probe" class="checks">
                <li v-for="(c, k) in allChecks(t)" :key="k" :class="c.level">
                  <el-icon class="check-icon"><component :is="levelIcon[c.level]" /></el-icon>
                  <span>{{ c.text }}</span>
                  <el-button
                    v-if="c.fix === 'create-user'"
                    link
                    type="primary"
                    size="small"
                    :loading="t.creatingUser"
                    :disabled="probeStale(t) || t.probing"
                    @click="createUser(t)"
                  >
                    {{ probeStale(t) ? '请先重新测试' : '现在创建' }}
                  </el-button>
                  <el-button v-if="c.fix === 'goarch'" link type="primary" size="small" @click="fixGoarch(t)">改成 {{ t.probe.arch }}</el-button>
                  <el-button v-if="c.fix === 'dotnet-rid'" link type="primary" size="small" @click="fixDotnetRid(t)">
                    改成 {{ t.probe.arch === 'arm64' ? 'linux-arm64' : 'linux-x64' }}
                  </el-button>
                </li>
              </ul>
            </div>
            <el-button v-if="targets.length > 1" :icon="Delete" size="small" text type="danger" @click="targets.splice(i, 1)">删除这台服务器</el-button>
          </el-form>
        </div>
      </template>

      <!-- 4. 预览；创建后可以预检 -->
      <template v-else>
        <template v-if="createdPath">
          <el-alert v-if="registered" type="success" :closable="false" show-icon class="gap">
            <template #title>已创建 <span class="mono">{{ createdPath }}</span> 并加入项目列表，关闭本窗口后会自动切换到新项目；随时可在「编辑配置」里修改</template>
          </el-alert>
          <el-alert v-else type="warning" :closable="false" show-icon class="gap">
            <template #title>
              配置文件已写入 <span class="mono">{{ createdPath }}</span>，但加入项目列表失败：{{ registerError }}
              <el-button link type="primary" size="small" :loading="registering" @click="registerCreatedProject">重试加入项目列表</el-button>
            </template>
          </el-alert>
          <el-alert v-if="createdLocalWarning" type="warning" :title="createdLocalWarning" :closable="false" show-icon class="gap" />
          <p class="muted small">
            部署前可以先预检：连上服务器，检查系统、权限、运行用户、端口、磁盘空间、运行环境等，列出部署时会自动处理的地方。会在服务器上装好 Ferry 的组件（agent），不改动应用。
          </p>
          <div v-for="t in targets" :key="t.id" class="target">
            <div class="row probe-bar">
              <b class="mono">{{ t.name }}</b>
              <span class="muted small mono">{{ t.user.trim() || 'root' }}@{{ t.host }}:{{ t.port }}</span>
              <span class="spacer" />
              <el-button
                v-if="t.preflight?.selinuxInfo && (t.preflight.selinuxInfo.mismatch || t.preflight.selinuxInfo.runtime === 'Enforcing')"
                size="small"
                type="warning"
                plain
                @click="openPreflightSELinux(t)"
              >
                处理 SELinux
              </el-button>
              <el-button size="small" :loading="t.checking" @click="preflight(t)">{{ t.preflight ? '重新预检' : '预检' }}</el-button>
            </div>
            <el-alert v-if="t.preflightError" type="error" :title="t.preflightError" :closable="false" show-icon class="gap" />
            <ul v-if="t.preflight" class="checks">
              <li class="ok">
                <el-icon class="check-icon"><CircleCheckFilled /></el-icon>
                <span>{{ t.preflight.os }}，{{ t.preflight.arch }}，systemd {{ t.preflight.systemd }}，部署目录所在分区剩余 {{ sizeText(t.preflight.rootFreeMB) }}</span>
              </li>
              <li v-for="f in t.preflight.fixable ?? []" :key="'f' + f" class="ok">
                <el-icon class="check-icon"><CircleCheckFilled /></el-icon><span>部署时会自动处理：{{ f }}</span>
              </li>
              <li v-for="w in t.preflight.warnings ?? []" :key="'w' + w" class="warn">
                <el-icon class="check-icon"><WarningFilled /></el-icon><span>{{ w }}</span>
              </li>
              <li v-for="p in t.preflight.problems ?? []" :key="'p' + p" class="error">
                <el-icon class="check-icon"><CircleCloseFilled /></el-icon><span>{{ p }}</span>
              </li>
              <li v-if="!(t.preflight.problems ?? []).length" class="ok">
                <el-icon class="check-icon"><CircleCheckFilled /></el-icon><span>预检通过，可以部署</span>
              </li>
            </ul>
          </div>
        </template>
        <template v-else>
          <div class="summary">
            <div v-for="t in targets" :key="t.id" class="sum-line">
              部署到 <b class="mono">{{ t.name }}</b>（{{ t.user.trim() || 'root' }}@{{ t.host }}:{{ t.port }}），部署目录 <span class="mono">{{ t.root }}</span>
              <template v-if="needsRunAs">，运行用户 <span class="mono">{{ t.runAs }}</span></template>
              <el-tag v-if="t.auth === 'key' && t.localIdentityFile && !t.identityFile.trim()" size="small" type="info" class="ml">本机私钥</el-tag>
              <el-tag v-if="!t.probe" size="small" type="warning" class="ml">还没测试连接</el-tag>
              <el-tag v-else-if="probeStale(t)" size="small" type="warning" class="ml">设置已改，建议重测</el-tag>
              <el-tag v-else-if="probeErrors(t)" size="small" type="danger" class="ml">测试发现 {{ probeErrors(t) }} 个问题</el-tag>
              <el-tag v-else size="small" type="success" class="ml">测试通过</el-tag>
            </div>
            <ul class="sum-apps">
              <li v-for="a in included" :key="a.id">{{ appSummary(a) }}</li>
            </ul>
          </div>
          <div class="muted small gap">将写入 <span class="mono">{{ configPath }}</span>，创建后可以随时在「编辑配置」里修改</div>
          <el-alert v-if="exists" type="error" title="这个位置已经有文件了，不会覆盖：回到第一步换一个位置，或直接添加那个文件" :closable="false" show-icon class="gap" />
          <el-alert v-if="problems.length" type="error" title="生成的配置有问题，请回到前面的步骤修改" :closable="false" show-icon class="gap">
            <div v-for="p in problems" :key="p" class="mono small">{{ p }}</div>
          </el-alert>
          <el-alert v-if="previewWarnings.length" type="warning" title="配置提醒（可以创建，建议留意）" :closable="false" show-icon class="gap">
            <div v-for="w in previewWarnings" :key="w" class="small">{{ w }}</div>
          </el-alert>
          <pre v-loading="previewing" class="yaml mono">{{ preview }}</pre>
        </template>
      </template>
    </div>

    <template #footer>
      <template v-if="createdPath">
        <el-button type="primary" @click="finishWizard">{{ registered ? '完成并进入项目' : '关闭' }}</el-button>
      </template>
      <template v-else>
        <span v-if="stepError" class="step-error" :class="{ clickable: step === 1 && !!validation.badAppId }" @click="revealStepError">{{ stepError }}</span>
        <el-button @click="requestCancel">取消</el-button>
        <el-button v-if="step > 0" @click="step--">上一步</el-button>
        <el-button v-if="step < 3" type="primary" :disabled="!!stepError" @click="next">下一步</el-button>
        <el-button v-else type="primary" :loading="creating" :disabled="previewing || exists || problems.length > 0" @click="create">创建</el-button>
      </template>
    </template>
  </el-dialog>
</template>

<style scoped>
.steps {
  margin-bottom: 14px;
  flex-shrink: 0;
}
.ai-box {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 12px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 8px;
  background: var(--el-fill-color-lighter);
}
.ai-row {
  display: flex;
  gap: 8px;
  align-items: center;
}
.ai-model {
  width: 180px;
  flex: none;
}
.ai-log {
  max-height: 180px;
  overflow: auto;
  font-size: 12.5px;
  line-height: 1.7;
  padding: 6px 8px;
  border-radius: 6px;
  background: var(--el-bg-color);
  white-space: pre-wrap;
}
.body {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding-right: 4px;
}
.row {
  display: flex;
  gap: 8px;
  width: 100%;
}
.full {
  width: 100%;
}
.short {
  width: 240px;
}
.ml {
  margin-left: 8px;
}
.mt-4 {
  margin-top: 4px;
}
.mt-6 {
  margin-top: 6px;
}
.small {
  font-size: 12px;
}
.gap {
  margin-bottom: 12px;
}
.warn-text {
  color: var(--el-color-warning);
}
.local-key-note {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  color: var(--el-text-color-secondary);
}
.toolbar {
  display: flex;
  align-items: center;
  margin-bottom: 8px;
}
.spacer {
  flex: 1;
}
.found {
  width: 100%;
}
.found-list {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 4px;
}
.app-title {
  display: inline-flex;
  margin-right: 8px;
}
.app-list {
  --el-collapse-header-bg-color: transparent;
  --el-collapse-content-bg-color: transparent;
  border: 0;
}
.app-list :deep(.el-collapse-item__header) {
  min-height: 40px;
  padding: 0 0 8px;
  border-bottom: 0;
  line-height: 1.6;
}
.app-list :deep(.el-collapse-item__title) {
  display: flex;
  align-items: center;
  min-width: 0;
}
.app-list :deep(.el-collapse-item__wrap) {
  border-bottom: 0;
}
.app-list :deep(.el-collapse-item__content) {
  padding: 12px 0 0;
  color: var(--el-text-color-regular);
}
.app-heading {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 8px;
  min-width: 0;
}
.app-name {
  font-weight: 600;
  overflow-wrap: anywhere;
}
.app-name.off {
  color: var(--el-text-color-placeholder);
  text-decoration: line-through;
}
.ellipsis {
  max-width: 300px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  column-gap: 12px;
}
.grid3 {
  display: grid;
  grid-template-columns: 1fr 1fr 1fr;
  column-gap: 12px;
}
@media (max-width: 900px) {
  .grid3 {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
.jdk-row {
  margin-top: 6px;
  align-items: center;
}
.note {
  margin: -6px 0 12px 112px;
  width: auto;
}
.app-panel,
.target {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  padding: 14px 14px 6px;
  margin-bottom: 12px;
}
.hint {
  margin: -6px 0 8px 112px;
}
.probe {
  margin: 4px 0 10px 112px;
}
.probe-bar {
  align-items: center;
  margin-bottom: 8px;
}
.checks {
  list-style: none;
  margin: 0 0 8px;
  padding: 0;
  font-size: 13px;
  line-height: 1.6;
}
.checks li {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  padding: 2px 0;
}
.check-icon {
  flex: none;
  margin-top: 3px;
}
.checks .ok .check-icon {
  color: var(--el-color-success);
}
.checks .warn .check-icon {
  color: var(--el-color-warning);
}
.checks .error .check-icon {
  color: var(--el-color-danger);
}
.summary {
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  padding: 10px 14px;
  margin-bottom: 12px;
  line-height: 1.7;
}
.sum-apps {
  margin: 6px 0 0;
  padding-left: 18px;
}
.yaml {
  margin: 0;
  padding: 12px 14px;
  min-height: 300px;
  border-radius: 6px;
  background: var(--el-fill-color-lighter);
  border: 1px solid var(--el-border-color-lighter);
  font-size: 12.5px;
  line-height: 1.55;
  white-space: pre;
  overflow: auto;
}
.step-error {
  color: var(--el-color-danger);
  font-size: 12px;
  margin-right: 12px;
}
.step-error.clickable {
  cursor: pointer;
  text-decoration: underline dotted;
}
.proxies {
  width: 100%;
}
.proxy-row {
  gap: 6px;
  margin-bottom: 6px;
  align-items: center;
}
.proxy-row .arrow {
  flex: none;
  white-space: nowrap;
}
.proxy-path {
  flex: none;
  width: 140px;
}
.file-to {
  flex: none;
  width: 200px;
}
.file-add {
  gap: 4px;
}
.file-cands {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
  margin: 2px 0 4px;
}
.file-cand {
  cursor: pointer;
}
</style>
<style>
.el-dialog.project-wizard .el-dialog__body {
  display: flex;
  flex-direction: column;
  height: min(600px, calc(100dvh - 240px));
  overflow: hidden;
}
</style>

<script lang="ts">
import { auditKindText } from '../ferry'

const CALL_VERBS: Record<string, string> = { start: '启动', stop: '停止', restart: '重启' }

function asRecord(v: unknown): Record<string, unknown> {
  return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {}
}

function asText(v: unknown): string {
  if (v == null) return ''
  if (typeof v === 'string') return v
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  return ''
}

function asList(v: unknown): unknown[] {
  if (Array.isArray(v)) return v
  return v == null || v === '' ? [] : [v]
}

function asTextList(v: unknown): string[] {
  return asList(v).map(asText).filter(Boolean)
}

export function aiCallPurpose(c?: { input?: unknown }): string {
  return asText(asRecord(c?.input).purpose)
}

export function formatAiCallTitle(c?: { name?: unknown; input?: unknown }): string {
  const name = asText(c?.name)
  if (!c) return ''
  try {
    const raw = asRecord(c.input)
    const str = (k: string) => asText(raw[k])
    switch (name) {
      case 'run_command':
        return str('command')
      case 'app_status':
        return '查看各应用的状态'
      case 'app_logs':
        return `看 ${str('app')}${str('service') ? '（服务 ' + str('service') + '）' : ''} 的${str('source') === 'file' ? '日志文件' : '服务输出'}${str('path') ? '（' + str('path') + '）' : ''}${str('keyword') ? '，搜索「' + str('keyword') + '」' : ''}`
      case 'server_software':
        return '列出服务器上已有的软件'
      case 'app_releases':
        return `查看${str('app') ? ' ' + str('app') + ' ' : '应用'}保留的版本`
      case 'software_templates':
        return '查看软件模板库'
      case 'template_guide':
        return '查看软件模板的格式'
      case 'write_file':
        return `写文件 ${str('path')}`
      case 'patch_file':
        return `局部修改 ${str('path')}`
      case 'software_config_get':
        return str('id') ? `查看软件配置 ${str('id')}` : `列出 ${str('instance') || str('unit') || str('container') || '软件'} 的配置文件`
      case 'software_config_edit':
        return `修改软件配置 ${str('id')}${raw.apply ? '（并重载生效）' : ''}`
      case 'app_control': {
        const apps = asTextList(raw.apps)
        const action = str('action')
        return `${CALL_VERBS[action] ?? action}应用 ${apps.join('、')}`
      }
      case 'rollback':
        return `回滚 ${str('app')}${str('to') ? ' 到 ' + str('to') : ''}`
      case 'software_install':
        return `安装软件 ${str('template') || '（自定义模板）'}${str('version') ? ' ' + str('version') : ''}`
      case 'software_control': {
        const action = str('action')
        return `${CALL_VERBS[action] ?? action}软件 ${str('name')}`
      }
      case 'software_upgrade':
        return `升级软件 ${str('name')}${str('version') ? ' 到 ' + str('version') : ''}`
      case 'software_restore':
        return `恢复软件 ${str('name')}`
      case 'software_backup':
        return `给 ${str('name')} 设置数据备份`
      case 'server_ports':
        return '查看端口和防火墙'
      case 'ssh_sessions':
        return '查看谁连着服务器'
      case 'server_check':
        return '测试连接和网络延迟'
      case 'port_check':
        return `从这台电脑测端口 ${asTextList(raw.ports).join('、')}`
      case 'preflight':
        return '部署前检查'
      case 'software_logs':
        return `看 ${str('name') || str('unit') || str('container')} 的日志`
      case 'deploy_changes':
        return '查看部署会带上线的改动'
      case 'build_log':
        return str('file') ? `看构建日志 ${str('file')}` : '查看构建日志'
      case 'port_control':
        return `${str('action') === 'close' ? '关闭' : '放行'}端口 ${str('port')}`
      case 'firewall_enable':
        return '打开防火墙'
      case 'ssh_disconnect':
        return `断开 SSH 连接（PID ${asTextList(raw.pids).join('、')}）`
      case 'backup_run':
        return `现在备份 ${str('name') || '全部'}`
      case 'backup_status':
        return `查看数据备份${raw.remote ? '（异地的）' : raw.files ? '（备份文件）' : ''}`
      case 'backup_fetch':
        return `把异地的备份 ${str('file')} 取回服务器`
      case 'run_job':
        return `现在运行定时任务 ${str('app')}`
      case 'server_problems':
        return '检查服务器有没有问题'
      case 'deploy_history':
        return '查看部署记录'
      case 'audit_log': {
        const kind = str('kind')
        return `查看审计记录${kind ? `（${auditKindText(kind)}）` : ''}`
      }
      case 'deploy':
        return `部署 ${asTextList(raw.apps).join('、')}`
      case 'ask_secret':
        return `请你填写：${asList(raw.fields).map((f) => asText(asRecord(f).label)).filter(Boolean).join('、')}`
      case 'save_software_template':
        return '保存软件模板'
      case 'db_connections':
        return '查看数据库连接'
      case 'db_schema':
        return str('table') ? `看表结构 ${str('table')}` : str('database') ? `看库 ${str('database')} 里的表` : '看有哪些库'
      case 'db_query':
        return `查询数据库${str('database') ? ' ' + str('database') : ''}`
      case 'db_execute': {
        const conns = asTextList(raw.connections)
        if (conns.length > 1) return `批量改数据库（${conns.length} 个库）`
        const conn = str('connection') || conns[0] || ''
        return `改数据库${conn ? ' ' + conn : ''}${str('database') ? ' · ' + str('database') : ''}`
      }
      case 'config_schema':
        return str('query') ? `查配置项：${str('query')}` : str('path') ? `查配置项 ${str('path')} 的说明` : '查有哪些配置项'
      case 'config_get':
        return str('scope') === 'local' ? '看这台电脑的本机设置' : str('path') ? `看配置 ${str('path')}` : '看项目配置 ferry.yaml'
      case 'config_edit': {
        const edits = asList(raw.edits)
        const what = edits.map((e) => asText(asRecord(e).path)).filter(Boolean).slice(0, 3).join('、')
        return `${str('scope') === 'local' ? '改本机设置' : '改项目配置'}${what ? '：' + what : ''}${edits.length > 3 ? ` 等 ${edits.length} 处` : ''}`
      }
      case 'redis_query':
        return `Redis：${str('command').slice(0, 60)}`
      case 'redis_execute': {
        const conns = asTextList(raw.connections)
        const cnt = str('commands').split('\n').filter((l) => l.trim()).length
        if (conns.length > 1) return `批量改 Redis（${conns.length} 个连接，${cnt} 条命令）`
        const conn = str('connection') || conns[0] || ''
        return `改 Redis${conn ? ' ' + conn : ''}（${cnt} 条命令）`
      }
      case 'files_list':
        return str('path') ? `列目录 ${str('path')}` : '列目录'
      case 'files_list_sudo':
        return `用 sudo 列目录 ${str('path')}`
      case 'files_preview':
        return `查看文件 ${str('path')}`
      case 'files_size':
        return `文件大小 ${str('path')}`
      case 'files_access':
        return `检查权限 ${str('path')}`
      case 'files_download':
        return `下载 ${asTextList(raw.paths).map((p) => p.split('/').pop() || p).join('、')}`
      case 'files_upload':
        return `上传 ${asList(raw.locals).length} 个文件到 ${str('dir')}`
      case 'server_info':
        return '查看服务器信息'
      case 'app_info':
        return `查看 ${str('app')} 的运行情况`
      case 'app_log_runs':
        return `查看 ${str('app')} 的历史运行`
      case 'keep_scan':
        return `查看 ${str('app')} 要保留的文件`
    }
    return name
  } catch {
    return name
  }
}
</script>

<script setup lang="ts">
// AI 助手默认只读。允许改动后，有限自动确认仅适用于符合条件的非生产项目应用操作。
// 每句话（或每次确认）调用一次 ferry ai，对话的上下文和待确认的操作保存在 ferry 那边（按对话 ID 接着来）。
// 能看图片的模型可以附图片：粘贴截图、选文件、拖进输入框。
import { computed, nextTick, onBeforeUnmount, onMounted, provide, ref, toRaw, watch } from 'vue'
import { ElImage, ElMessage, ElPopconfirm, type PopoverInstance } from 'element-plus'
import 'element-plus/es/components/image/style/css'
import 'element-plus/es/components/image-viewer/style/css'
import 'element-plus/es/components/popconfirm/style/css'
import { Promotion, VideoPause, Plus, Setting, CaretRight, CaretBottom, Loading, WarningFilled, Clock, Delete, Cpu, Opportunity, ArrowDown, EditPen, Download, Close, Picture, FullScreen, Lock, InfoFilled, CopyDocument, RefreshRight, Check } from '@element-plus/icons-vue'
import { call, ferry, isSecretKind, type FerryLine } from '../ferry'
import { onFileDrop, openUrl, pickSaveFile } from '../platform'
import { appSettings, secretRequest, trustRequest, settingsRequest, noteConfigWritten } from '../state'
import { defaultEffort, effortLabel, effortOptions, modelEffort, addUsage, zeroUsage, usageText, formatTotalUsage, findModelByName, type AiQuestion, type Usage } from '../ai'
import { supportsImages, prepareImage, base64Blob, imageUrl, MAX_IMAGES, type AiImage } from '../ai'
import { renderMarkdownIncremental, classifyAiError, type AiErrorKind, type IncrementalMarkdownState } from '../aiMarkdown'
import { buildDisplayEntries, formatDuration } from '../aiGrouping'
import { approvalHint, canAutoConfirm, useAiAccess, type AiAccessServer } from '../aiAccess'
import { loadAiRunbooks, saveAiRunbooks, type AiRunbook } from '../aiRunbooks'
import GlassPane from './glass/GlassPane.vue'
import { glass, reducedMotion, setVar } from '../glass/runtime'
import { glassMotionKey } from '../glass/context'
import GlassSwitch from './glass/GlassSwitch.vue'
import GlassButton from './glass/GlassButton.vue'
import SecretForm, { type SecretField, type SecretValue } from './SecretForm.vue'
import AiMarkdownView from './AiMarkdownView.vue'
import AiThinkingView from './AiThinkingView.vue'
import { effectUsesCanvas, normalizeAiStreamEffect } from '../aiStreamEffect'
import { createAiStreamSession } from '../aiStreamSession'
import { createAutoFollowController, type ScrollMetrics } from '../aiScrollFollow'
import { AiStreamFx } from '../aiStreamFx'
import '../aiStreamStyles.css'

const props = defineProps<{
  config: string
  target: string
  server?: AiAccessServer
  title: string
  question?: AiQuestion
  plain?: boolean
  /** 生产服务器：每次打开都从「只读」开始，每个改动都要确认 */
  production?: boolean
  /** 配置里不允许 AI 改动：只能查看 */
  noChanges?: boolean
}>()
const emit = defineEmits<{
  'question-handled': [question: AiQuestion]
  'status-change': [status: { running: boolean; pending: boolean }]
}>()
const expandedPanel = ref(false)
const resizingPanel = ref(false)
let resizeSettleTimer: ReturnType<typeof setTimeout> | undefined
watch(expandedPanel, () => {
  resizingPanel.value = true
  if (resizeSettleTimer !== undefined) clearTimeout(resizeSettleTimer)
  resizeSettleTimer = setTimeout(() => {
    resizingPanel.value = false
    resizeSettleTimer = undefined
  }, 160)
})
onBeforeUnmount(() => {
  if (resizeSettleTimer !== undefined) {
    clearTimeout(resizeSettleTimer)
    resizeSettleTimer = undefined
  }
})
const open = defineModel<boolean>({ required: true })
// 首次生成位移图会占用主线程和显卡，滑入/滑出时暂停计算，已有玻璃材质继续复用。
const moving = ref(true)
provide(glassMotionKey, moving)

interface Call {
  id: string
  name: string
  input: Record<string, unknown>
}
interface Approval {
  id?: string
  destination?: string
  kind: string
  title: string
  detail?: string
  danger?: string
  once?: string // 每次都要确认的原因
  asRoot?: boolean
  batchKey?: string // 同轮相同 SQL/命令的归并标识
  batchCount?: number // 本轮同批待确认调用总数（>1 时可一键合并确认）
  batchTargets?: string[] // 本轮同批调用涉及的目标库列表
  exactKey?: string // 非高危精确 SQL/命令短时免重复确认指纹
  exactLabel?: string // 短时放行按钮文案
  fields?: SecretField[] // 要你填的密码、账号（ask_secret）
}
interface Item {
  kind: 'user' | 'text' | 'thinking' | 'usage' | 'tool' | 'error'
  text?: string
  images?: AiImage[] // user：附的图片
  streaming?: boolean // 回复还在逐段生成
  call?: Call
  result?: string
  live?: string // 执行中的实时输出
  isError?: boolean
  done?: boolean
  expanded?: boolean
  approval?: Approval // 要确认的改动
  waiting?: boolean // 等用户确认
  decision?: 'approve' | 'approve-batch' | 'always' | 'reject' | 'skipped' | 'allowed' | 'auto'
  reason?: string // 拒绝时附带的修改意见
  usage?: Usage // 从历史恢复的本轮用量
  model?: string
  startedAt?: number
  durationMs?: number
  errorKind?: AiErrorKind
  retry?: () => void
  /** 本次实时对话中新出现的条目，用于触发温和淡入（历史加载的条目不触发） */
  fresh?: boolean
}

interface QueuedMessage {
  text: string
  images: AiImage[]
  secrets: SecretValue[]
}

const items = ref<Item[]>([])
const input = ref('')
const running = ref(false)
const conv = ref('')
const box = ref<HTMLElement>()
const bodyWrap = ref<HTMLElement>()
const fxCanvasEl = ref<HTMLCanvasElement>()
let streamFx: AiStreamFx | undefined
const streamEffect = computed(() => normalizeAiStreamEffect(appSettings.value?.ui.aiStreamEffect))
const streamStaggerMs = ref(0)

watch([bodyWrap, fxCanvasEl], ([host, canvas]) => {
  streamFx?.destroy()
  streamFx = host && canvas ? new AiStreamFx(canvas, host) : undefined
})

watch(streamEffect, () => {
  streamFx?.clear()
})

function onStreamElement(el: Element) {
  if (!effectUsesCanvas(streamEffect.value)) return
  streamFx?.triggerAtElement(streamEffect.value, el)
}
const scrollFollow = createAutoFollowController()
const following = ref(true)
const stopping = ref(false)
const loadingConversation = ref(true)
const statusText = ref('')
const elapsedSec = ref(0)
const queuedMsg = ref<QueuedMessage | null>(null)
const expandedGroups = ref<Record<string, boolean>>({})
const rejectingId = ref('')
const rejectReason = ref('')
let elapsedTimer: ReturnType<typeof setInterval> | undefined
let runStartedAt = 0
let conversationSeq = 0
let disposed = false
let kill: (() => Promise<void>) | undefined
const liveEls = new Map<string, HTMLElement>()

const { allowChange, shareData, autoConfirm } = useAiAccess(props, () => open.value)
const autoConfirmAvailable = computed(() => canAutoConfirm(props))
const changeHint = computed(() => approvalHint(props, autoConfirm.value))

const DIRECT_DB_KEY = 'ferry.ai.includeDirectDB'
const includeDirectDB = ref((() => {
  try { return localStorage.getItem(DIRECT_DB_KEY) === '1' } catch { return false }
})())
watch(includeDirectDB, (v) => {
  try { localStorage.setItem(DIRECT_DB_KEY, v ? '1' : '0') } catch { /* ignore */ }
})

const runbooks = ref<AiRunbook[]>(loadAiRunbooks())
const runbookOpen = ref(false)
const newRunbookTitle = ref('')
const newRunbookPrompt = ref('')

function addRunbook() {
  const title = newRunbookTitle.value.trim()
  const prompt = newRunbookPrompt.value.trim()
  if (!title || !prompt) return
  runbooks.value = [...runbooks.value, { id: 'rb_' + Date.now().toString(36), title, prompt }]
  saveAiRunbooks(runbooks.value)
  newRunbookTitle.value = ''
  newRunbookPrompt.value = ''
}
function removeRunbook(id: string) {
  runbooks.value = runbooks.value.filter((r) => r.id !== id)
  saveAiRunbooks(runbooks.value)
}
function useRunbook(rb: AiRunbook) {
  runbookOpen.value = false
  if (running.value) {
    input.value = input.value.trim() ? `${input.value}\n${rb.prompt}` : rb.prompt
    return
  }
  void send(rb.prompt, { images: [], clearComposer: false })
}

const waitingItem = computed(() => items.value.find((x) => x.waiting))
const hasActiveTool = computed(() => items.value.some((x) => x.kind === 'tool' && !x.done && !x.waiting))
const displayEntries = computed(() => buildDisplayEntries(items.value))
const lastBotTextIndex = computed(() => {
  for (let i = items.value.length - 1; i >= 0; i--) {
    if (items.value[i].kind === 'text' && !items.value[i].streaming) return i
  }
  return -1
})

watch(
  [running, () => !!waitingItem.value],
  ([isRunning, isPending]) => {
    emit('status-change', { running: isRunning, pending: isPending })
  },
  { immediate: true },
)

function startElapsedTimer() {
  stopElapsedTimer()
  runStartedAt = Date.now()
  elapsedSec.value = 0
  elapsedTimer = setInterval(() => {
    elapsedSec.value = Math.floor((Date.now() - runStartedAt) / 1000)
  }, 1000)
}

function stopElapsedTimer() {
  if (elapsedTimer !== undefined) {
    clearInterval(elapsedTimer)
    elapsedTimer = undefined
  }
  elapsedSec.value = 0
}

function setLiveEl(id: string | undefined, el: unknown) {
  if (!id) return
  if (el instanceof HTMLElement) liveEls.set(id, el)
  else liveEls.delete(id)
}

// 用哪个模型、思考强度（设置 → AI 里的模型列表；记住上次选的模型，思考强度默认用模型设置的）
const MODEL_KEY = 'ferry.ai.model'
function loadModelPref(): string {
  try {
    return localStorage.getItem(MODEL_KEY) ?? ''
  } catch {
    return ''
  }
}
const models = computed(() => appSettings.value?.ai?.models ?? [])
const modelId = ref(loadModelPref())
const curModel = computed(
  () => models.value.find((m) => m.id === modelId.value) ?? models.value.find((m) => m.id === appSettings.value?.ai?.default) ?? models.value[0],
)
// 思考档位总是一个具体的档位（或关闭）；模型没有档位（思考参数选了不传）时为空，不显示选择
const effort = ref(curModel.value ? modelEffort(curModel.value) : '')
const efforts = computed(() => (curModel.value ? effortOptions(curModel.value) : []))
watch(
  () => curModel.value?.id,
  () => {
    effort.value = curModel.value ? modelEffort(curModel.value) : ''
  },
)
// 设置里改了思考档位，原来选的这一档没有了
watch(efforts, (opts) => {
  if (!opts.some((o) => o.value === effort.value)) effort.value = curModel.value ? modelEffort(curModel.value) : defaultEffort(opts)
})

// ---------------------------------------------------------------- 图片

const attachments = ref<AiImage[]>([]) // 输入框里附的图片，发送时一起发
const canImages = computed(() => supportsImages(curModel.value))
const fileInput = ref<HTMLInputElement>()
const composerEl = ref<HTMLElement>()
const dropOver = ref(false)

// 安全输入：值只交给本机的 Ferry，输入框里只插代号 {{secret:名字}}，发送时值随这句话交给 Ferry
const secureOpen = ref(false)
const TOKEN_EXAMPLE = '{{secret:in_xxxx}}'
const secureLabel = ref('')
let secureValues: SecretValue[] = []
const secureField = computed<SecretField[]>(() => [{ name: 'value', label: secureLabel.value.trim() || '内容' }])
function addSecure(v: SecretValue[]) {
  const name = 'in_' + Math.random().toString(36).slice(2, 8)
  secureValues.push({ name, value: v[0].value, remember: v[0].remember, label: secureLabel.value.trim() || '安全输入' })
  const token = `{{secret:${name}}}`
  input.value = input.value && !/\s$/.test(input.value) ? `${input.value} ${token}` : input.value + token
  secureOpen.value = false
  secureLabel.value = ''
}
const adding = ref(0) // 正在处理的图片

function cannotSee() {
  ElMessage.warning(`${curModel.value?.name ?? '当前模型'} 不能看图片：换一个能看图片的模型，或在「模型设置」里改`)
}

async function addImages(blobs: Blob[]) {
  if (!blobs.length) return
  if (!canImages.value) return cannotSee()
  const room = MAX_IMAGES - attachments.value.length - adding.value
  if (room <= 0) {
    ElMessage.warning(`一次最多附 ${MAX_IMAGES} 张图片`)
    return
  }
  if (blobs.length > room) ElMessage.warning(`一次最多附 ${MAX_IMAGES} 张图片，多的没有加上`)
  const conversation = conversationSeq
  for (const b of blobs.slice(0, room)) {
    adding.value++
    try {
      const image = await prepareImage(b)
      if (disposed || conversation !== conversationSeq) return
      attachments.value.push(image)
    } catch (e) {
      ElMessage.error((e as Error).message)
    } finally {
      adding.value--
    }
  }
}

// 粘贴：剪贴板里有图片（截图）就附上；同时有文字的照常粘贴文字
function onPaste(e: ClipboardEvent) {
  const files = [...(e.clipboardData?.items ?? [])].filter((x) => x.kind === 'file' && x.type.startsWith('image/')).map((x) => x.getAsFile())
  const blobs = files.filter((f): f is File => !!f)
  if (!blobs.length) return
  if (!e.clipboardData?.types.includes('text/plain')) e.preventDefault()
  addImages(blobs)
}

function pickImages() {
  fileInput.value?.click()
}

function onFilePicked(e: Event) {
  const el = e.target as HTMLInputElement
  addImages([...(el.files ?? [])])
  el.value = ''
}

// 浏览器里拖进来的文件（桌面版的拖放由下面的 onFileDrop 处理）
function onDrop(e: DragEvent) {
  dropOver.value = false
  addImages([...(e.dataTransfer?.files ?? [])].filter((f) => f.type.startsWith('image/')))
}

// 桌面版：从资源管理器 / Finder 拖进输入框的图片文件，由 ferry 读出来
let unlisten: (() => void) | undefined
onMounted(async () => {
  unlisten = await onFileDrop(
    (x, y) => {
      const el = composerEl.value
      const r = el?.getBoundingClientRect()
      if (!open.value || !el || !r || r.width <= 0 || x < r.left || x > r.right || y < r.top || y > r.bottom) return false
      if (typeof document !== 'undefined' && typeof document.elementFromPoint === 'function') {
        const hit = document.elementFromPoint(x, y)
        if (hit && !el.contains(hit)) return false
      }
      return true
    },
    async (paths) => {
      if (!canImages.value) return cannotSee()
      const conversation = conversationSeq
      let images: AiImage[] | undefined
      adding.value++
      try {
        const r = await call<{ images: AiImage[] }>(['ai-image', ...paths])
        images = r.images ?? []
      } catch (e) {
        if (!disposed && conversation === conversationSeq) {
          ElMessage.error((e as Error).message)
        }
        return
      } finally {
        adding.value--
      }
      if (disposed || conversation !== conversationSeq) return
      await addImages(images.map(base64Blob))
    },
    (over) => (dropOver.value = over),
  )
  if (disposed) unlisten?.()
})
onBeforeUnmount(() => { disposed = true; clearStreamTimer(); stopElapsedTimer(); detachScrollbarUp(); streamFx?.destroy(); streamFx = undefined; liveEls.clear(); queuedMsg.value = null; unlisten?.(); conversationSeq++; historySeq++; kill?.(); layoutObserver?.disconnect() })

// 液态玻璃打开时，标题栏（和等待确认的提示条）浮在对话上方、输入框浮在下方，对话从它们下面滚过。
// 量出它们的高度写到抽屉上，对话上下各留出这么多，最早和最新的内容不会被挡住。
let layoutObserver: ResizeObserver | undefined
function measureLayout() {
  const panel = box.value?.closest<HTMLElement>('.el-drawer')
  if (!panel) return
  const height = (selector: string) => `${panel.querySelector<HTMLElement>(selector)?.offsetHeight ?? 0}px`
  setVar(panel, '--ai-head', height('.el-drawer__header'))
  setVar(panel, '--ai-banner', height('.pending-banner'))
  setVar(panel, '--ai-input', height('.ai-input'))
}
function observeLayout() {
  layoutObserver?.disconnect()
  const panel = box.value?.closest<HTMLElement>('.el-drawer')
  if (!panel) return
  layoutObserver = new ResizeObserver(() => {
    if (glass.enabled) {
      const atBottom = following.value
      measureLayout()
      if (atBottom) scroll()
    }
    // 改变抽屉宽度、工具栏换行后，历史仍跟在按钮下面，不留在原来的位置。
    if (historyOpen.value) void historyPopover.value?.popperRef?.popperInstanceRef?.update()
  })
  for (const selector of ['.el-drawer__header', '.pending-banner', '.ai-input']) {
    const element = panel.querySelector(selector)
    if (element) layoutObserver.observe(element)
  }
  if (glass.enabled) measureLayout()
}
watch([open, () => !!waitingItem.value, () => glass.enabled], () => {
  if (open.value) nextTick(observeLayout)
  else layoutObserver?.disconnect()
}, { immediate: true })

function removeImage(i: number) {
  attachments.value.splice(i, 1)
}

// ---------------------------------------------------------------- 用量与费用

let turnUsage: Usage = zeroUsage() // 这一轮（一句话或一次确认）
let turnModel = ''
const convUsage = ref<Record<string, Usage>>({}) // 这个对话各模型一共用了多少
const totalText = computed(() => formatTotalUsage(convUsage.value, models.value))
function pickModel(id: string) {
  modelId.value = id
  try {
    localStorage.setItem(MODEL_KEY, id)
  } catch {
    /* 存不了就算了 */
  }
}

const examples = computed(() => {
  if (props.plain) {
    return allowChange.value
      ? ['看看这台服务器的磁盘、内存和负载', '帮我装一个 Redis，只允许本机访问', '清理一下 journal 日志，只保留 500M']
      : ['看看这台服务器的磁盘、内存和负载', '哪些端口在监听，分别是什么程序', '哪些进程占用了最多的 CPU 或内存']
  }
  return allowChange.value
    ? ['各应用现在运行得怎么样，有没有问题', '帮我装一个 Redis，只允许本机访问', '重启有问题的应用，再看看日志']
    : ['各应用现在运行得怎么样，有没有问题', '看看最近的错误日志，分析一下原因', '磁盘、内存够不够用']
})

function scrollMetrics(el: HTMLElement): ScrollMetrics {
  return { scrollTop: el.scrollTop, scrollHeight: el.scrollHeight, clientHeight: el.clientHeight }
}

/** 内部可滚动区（如展开的命令输出、已展开的思考框）若还能沿当前方向继续滚动，就不把滚轮意图算到外层对话区头上。 */
function canInnerScroll(target: EventTarget | null, root: HTMLElement, deltaY: number): boolean {
  if (!deltaY || !(target instanceof Element)) return false
  let node: Element | null = target
  while (node && node !== root) {
    if (node instanceof HTMLElement && node.scrollHeight > node.clientHeight + 1) {
      const oy = getComputedStyle(node).overflowY
      if (oy === 'auto' || oy === 'scroll' || oy === 'overlay') {
        if (deltaY < 0 && node.scrollTop > 0.5) return true
        if (deltaY > 0 && node.scrollHeight - node.scrollTop - node.clientHeight > 1) return true
      }
    }
    node = node.parentElement
  }
  return false
}

function isScrollbarHit(el: HTMLElement, e: PointerEvent): boolean {
  if (e.target !== el || el.scrollHeight <= el.clientHeight + 1) return false
  const rect = el.getBoundingClientRect()
  return e.clientX >= Math.min(rect.left + el.clientWidth, rect.right - 16)
}

function detachScrollbarUp() {
  window.removeEventListener('pointerup', onScrollbarPointerUp)
  window.removeEventListener('pointercancel', onScrollbarPointerUp)
}

function onScrollbarPointerUp() {
  detachScrollbarUp()
  const el = box.value
  if (!el) return
  following.value = scrollFollow.onScrollbarPointerUp(scrollMetrics(el))
}

function onConversationWheel(e: WheelEvent) {
  const el = box.value
  if (!el || !e.deltaY) return
  const inner = canInnerScroll(e.target, el, e.deltaY)
  following.value = scrollFollow.onWheel(e.deltaY, scrollMetrics(el), inner)
}

function onConversationPointerDown(e: PointerEvent) {
  const el = box.value
  if (!el || !isScrollbarHit(el, e)) return
  following.value = scrollFollow.onScrollbarPointerDown(scrollMetrics(el))
  detachScrollbarUp()
  window.addEventListener('pointerup', onScrollbarPointerUp)
  window.addEventListener('pointercancel', onScrollbarPointerUp)
}

function onConversationTouchStart(e: TouchEvent) {
  const t = e.touches[0]
  if (t) scrollFollow.onTouchStart(t.clientY)
}

function onConversationTouchMove(e: TouchEvent) {
  const el = box.value
  const t = e.touches[0]
  if (!el || !t) return
  following.value = scrollFollow.onTouchMove(t.clientY, scrollMetrics(el))
}

function onConversationTouchEnd() {
  scrollFollow.onTouchEnd()
}

function onConversationKeyDown(e: KeyboardEvent) {
  const el = box.value
  if (!el) return
  const target = e.target as HTMLElement | null
  if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) return
  following.value = scrollFollow.onKeyDown(e.key, e.shiftKey, scrollMetrics(el))
}

function onConversationScroll() {
  const el = box.value
  if (!el) return
  streamFx?.resetAnchor()
  following.value = scrollFollow.onScroll(scrollMetrics(el))
}

let scrollScheduled = false
let scrollForcePending = false
function scroll(force = false) {
  if (force) {
    scrollForcePending = true
    following.value = scrollFollow.forceFollow()
  }
  if (scrollScheduled) return
  scrollScheduled = true
  void nextTick(() => {
    scrollScheduled = false
    const forced = scrollForcePending
    scrollForcePending = false
    const el = box.value
    if (!el) return
    if (forced) following.value = scrollFollow.forceFollow()
    const { apply, targetTop } = scrollFollow.shouldApplyAutoScroll(scrollMetrics(el))
    if (apply) {
      el.scrollTop = targetTop
      scrollFollow.syncScrollTop(el.scrollTop)
    }
  })
}
function showApproval() {
  box.value?.querySelector('.tool.ask')?.scrollIntoView({ block: 'center' })
}

function findTool(id: string) {
  return [...items.value].reverse().find((x) => x.kind === 'tool' && x.call?.id === id)
}

const LIVE_MAX = 200_000

// 自适应变速流式缓冲：
// - 开启流式动效时，通过 60fps 比例追赶算法把慢速抖动、高速 Flash 和中转攒包统一转化为丝滑逐字呈现；
// - 关闭动画或系统开启减少动态效果时，回退 50ms 合并刷新，零额外动效开销。
const streamSession = createAiStreamSession<Item>({
  getItems: () => items.value,
  setItems: (next) => { items.value = next },
  usePacer: () => streamEffect.value !== 'none' && !reducedMotion(),
  onStagger: (ms) => { streamStaggerMs.value = ms },
  onResetAnchor: () => { streamFx?.resetAnchor() },
  onUpdated: () => { scroll() },
  createItem: (kind, text, streaming, startedAt) => ({ kind, text, streaming, startedAt, fresh: true }),
})

function clearStreamTimer() {
  streamSession.reset()
}

function flushStream() {
  streamSession.flush()
}

function enqueueStream(kind: 'text' | 'thinking', chunk: string) {
  streamSession.enqueue(kind, chunk)
}

// 正在生成的回答、思考都结束了
function finishStreaming() {
  streamSession.finish()
}

function onLine(l: FerryLine) {
  if (disposed || l.kind !== 'ai') return
  const ev = l as FerryLine & {
    type: string
    text?: string
    call?: Call
    result?: string
    isError?: boolean
    approval?: Approval
    allowed?: boolean
    autoApproved?: boolean
    usage?: Usage
    model?: string
  }
  if (ev.type === 'status' && ev.text) {
    statusText.value = ev.text
    return
  }
  if (ev.type === 'delta' && ev.text) {
    statusText.value = '正在回答…'
    enqueueStream('text', ev.text)
    return
  }
  if (ev.type === 'thinking' && ev.text) {
    statusText.value = '正在思考…'
    enqueueStream('thinking', ev.text)
    return
  }
  if (ev.type === 'text' && ev.text) {
    // 完整的回答：冲刷缓冲后替换逐段拼起来的那段（以它为准）
    streamSession.commitText(ev.text)
  } else if (ev.type === 'usage' && ev.usage) {
    turnUsage = addUsage(turnUsage, ev.usage)
    turnModel = ev.model ?? turnModel
    const name = ev.model ?? ''
    convUsage.value = { ...convUsage.value, [name]: addUsage(convUsage.value[name] ?? zeroUsage(), ev.usage) }
    finishStreaming()
  } else if (ev.type === 'call' && ev.call) {
    finishStreaming()
    statusText.value = '正在执行：' + callTitle(ev.call)
    // 确认后接着执行时不会再发 call（卡片已经在了）
    if (!findTool(ev.call.id)) {
      items.value.push({
        kind: 'tool',
        call: ev.call,
        startedAt: Date.now(),
        approval: ev.allowed || ev.autoApproved ? ev.approval : undefined,
        decision: ev.autoApproved ? 'auto' : ev.allowed ? 'allowed' : undefined,
        fresh: true,
      })
    }
  } else if (ev.type === 'confirm' && ev.call) {
    flushStream()
    statusText.value = ''
    const it = findTool(ev.call.id)
    if (it) {
      it.approval = ev.approval
      it.waiting = true
    }
  } else if (ev.type === 'output' && ev.call) {
    flushStream()
    const it = findTool(ev.call.id)
    if (it) {
      const liveEl = liveEls.get(ev.call.id)
      const stickBottom = !liveEl || liveEl.scrollHeight - liveEl.scrollTop - liveEl.clientHeight < 80
      let s = (it.live ?? '') + (ev.text ?? '') + '\n'
      if (s.length > LIVE_MAX) s = '…\n' + s.slice(s.length - LIVE_MAX)
      it.live = s
      it.expanded = true
      if (stickBottom) {
        nextTick(() => {
          const el = liveEls.get(ev.call!.id)
          if (el) el.scrollTop = el.scrollHeight
        })
      }
    }
  } else if (ev.type === 'result' && ev.call) {
    flushStream()
    const it = findTool(ev.call.id)
    if (it) {
      it.result = ev.result
      it.isError = ev.isError
      it.done = true
      it.waiting = false
      if (it.startedAt) it.durationMs = Date.now() - it.startedAt
      if (it.call?.name === 'config_edit' && !ev.isError) noteConfigWritten(props.config)
      // 改动的结果默认展开（看得到执行了什么），查看的出错才展开
      it.expanded = !!ev.isError || (!!it.approval && it.decision !== 'reject')
    }
  } else {
    flushStream()
  }
  scroll()
}

let activeRunDone: Promise<void> | null = null

// 调用一次 ferry ai：说一句话（message，可以附图片），或对待确认的操作做决定（decide）
async function run(message: string, decide?: { choice: string; id: string; reason?: string }, retry?: () => void, rewind = 0, images: AiImage[] = [], secrets: SecretValue[] = []) {
  let finishActiveRun!: () => void
  const thisRunDone = new Promise<void>((resolve) => { finishActiveRun = resolve })
  activeRunDone = thisRunDone
  running.value = true
  statusText.value = allowChange.value ? '正在准备处理…' : '正在准备查看…'
  startElapsedTimer()
  turnUsage = zeroUsage()
  turnModel = ''
  scroll()
  try {
  const mode = allowChange.value && !props.noChanges ? 'confirm' : 'readonly'
  const args = ['-c', props.config, 'ai', props.target, '--mode', mode]
  if (curModel.value) args.push('--model', curModel.value.id, '--effort', effort.value || 'none')
  if (conv.value) args.push('--conv', conv.value)
  if (decide) args.push('--decide', decide.choice, '--approval', decide.id)
  if (shareData.value) args.push('--share-data')
  if (includeDirectDB.value) args.push('--include-direct-db')
  if (!decide && mode === 'confirm' && autoConfirmAvailable.value) {
    for (const level of autoConfirm.value) args.push(`--auto-confirm-${level}`)
  }
  if (rewind > 0) args.push('--rewind', String(rewind))
  const env: Record<string, string> = {}
  if (!decide) {
    env.FERRY_AI_MESSAGE = message
    if (images.length) env.FERRY_AI_IMAGES = JSON.stringify(images)
  } else if (decide.reason?.trim()) {
    env.FERRY_AI_REASON = decide.reason.trim()
  }
  if (secrets.length) env.FERRY_AI_SECRETS = JSON.stringify(secrets)
  const conversation = conversationSeq
  const r0 = ferry<{ conv?: string; pending?: boolean; approvalId?: string }>(args, onLine, env)
  kill = r0.kill
  const r = await r0.done
  if (disposed) return
  running.value = false
  statusText.value = ''
  stopElapsedTimer()
  kill = undefined
  finishStreaming()
  if (r.data?.conv) conv.value = r.data.conv
  // 这一轮用了多少（每次请求都会带上前面的对话，所以对话越长每轮越多）
  if (turnUsage.input + turnUsage.output > 0) {
    items.value.push({ kind: 'usage', text: usageText(turnUsage, findModelByName(models.value, turnModel)), fresh: true })
  }
  if (!r.ok) {
    // 审批已被后端消费后（approvalId 不再匹配原待确认项），不再挂载必然失效的 --decide 重试闭包
    const effectiveRetry = !decide || r.data?.approvalId === decide.id ? retry : undefined
    const d = r.detail
    if (d?.kind === 'unknown-host') {
      trustRequest.value = { target: d.target || props.target, config: props.config, retry: effectiveRetry }
    } else if (d && isSecretKind(d.kind) && effectiveRetry) {
      secretRequest.value = { detail: d, config: props.config, retry: effectiveRetry }
    }
    const errText = r.error ?? '出错了'
    const errKind = classifyAiError(errText)
    items.value.push({
      kind: 'error',
      text: errKind === 'cancelled' ? '已停止生成' : errText,
      errorKind: errKind,
      retry: effectiveRetry,
      fresh: true,
    })
    // 进行到一半的工具调用不会再有结果
    for (const it of items.value) {
      if (it.kind === 'tool' && !it.done && !it.waiting) it.done = true
    }
  }
  scroll()
  // 若用户在本轮运行期间排队了下一句话且当前没有待确认操作，自动接着发送
  if (r.ok && !waitingItem.value && queuedMsg.value && !disposed && conversation === conversationSeq) {
    const next = queuedMsg.value
    queuedMsg.value = null
    void nextTick(() => {
      if (disposed || conversation !== conversationSeq) return
      if (adding.value || loadingConversation.value || running.value) {
        queuedMsg.value = queuedMsg.value ?? next
        return
      }
      for (const s of next.secrets) {
        if (!secureValues.some((x) => x.name === s.name)) secureValues.push(s)
      }
      void send(next.text, { images: next.images, clearComposer: false })
    })
  }
  return r
  } finally {
    if (activeRunDone === thisRunDone) activeRunDone = null
    finishActiveRun()
  }
}

// 改第几句话（从 1 数）重新发；0 = 没有在改
const editing = ref(0)

function startEdit(i: number) {
  if (running.value) return
  editing.value = items.value.slice(0, i + 1).filter((x) => x.kind === 'user').length
  input.value = items.value[i].text ?? ''
  attachments.value = [...(items.value[i].images ?? [])]
}

function cancelEdit() {
  editing.value = 0
  input.value = ''
  attachments.value = []
}

interface SendOptions {
  retry?: boolean
  images?: AiImage[]
  rewind?: number
  clearComposer?: boolean
}

async function send(text?: string, opts: SendOptions = {}) {
  const fromComposer = text === undefined
  const clearComposer = opts.clearComposer ?? fromComposer
  const retry = !!opts.retry
  const rawText = (fromComposer ? input.value : text).trim()
  const images = opts.images !== undefined ? opts.images : (fromComposer ? [...attachments.value] : [])
  if ((!rawText && !images.length) || running.value || loadingConversation.value || adding.value) return
  if (!models.value.length) { ElMessage.warning('请先在模型设置里添加一个模型'); return }
  let rewind = opts.rewind ?? 0
  if (!retry && rewind === 0 && fromComposer && editing.value > 0 && conv.value) {
    rewind = editing.value
  }
  if (!retry && rewind > 0) {
    // 去掉这句和它后面的，换成新的这句
    let n = 0
    const at = items.value.findIndex((x) => x.kind === 'user' && ++n === rewind)
    if (at >= 0) items.value = items.value.slice(0, at)
    if (!conv.value) rewind = 0
  }
  if (fromComposer || rewind > 0) editing.value = 0
  // 这句话里用到的安全输入的值（随这句交给 Ferry）；仅在发送成功后清理，失败重试或编辑重发时不丢失
  const secrets = secureValues.filter((x) => rawText.includes(`{{secret:${x.name}}}`))
  const usedNames = new Set(secrets.map((x) => x.name))
  // 发起新轮次或点击重试时均清空历史错误卡片的旧重试回调，防止成功后残余按钮误用早期 turnRewind 回退删除后续历史
  for (const x of items.value) {
    if (x.retry) x.retry = undefined
  }
  if (!retry) {
    // 有等确认的操作时接着说了别的：那个操作不执行了
    const w = waitingItem.value
    if (w) {
      w.waiting = false
      w.done = true
      w.decision = 'skipped'
    }
    items.value.push({ kind: 'user', text: rawText, images: images.length ? images : undefined, fresh: true })
    if (clearComposer) {
      input.value = ''
      attachments.value = []
    }
  }
  // 捕获本轮用户消息的 1-based 序号：重试时保留同一位置 --rewind（Go 端会仅在 conv.UserCount() >= rewind 时安全回退，避免重复追加）
  const turnRewind = rewind > 0 ? rewind : items.value.filter((x) => x.kind === 'user').length
  following.value = scrollFollow.forceFollow()
  const conversation = conversationSeq
  const res = await run(rawText, undefined, () => {
    if (disposed || conversation !== conversationSeq) return
    for (const s of secrets) {
      if (!secureValues.some((x) => x.name === s.name)) secureValues.push(s)
    }
    void send(rawText, { retry: true, images, rewind: turnRewind, clearComposer: false })
  }, rewind, images, secrets)
  if (res?.ok && conversation === conversationSeq) {
    secureValues = secureValues.filter((x) => !usedNames.has(x.name))
  }
}

function canApprove(it: Item) {
  return it.call?.name === 'files_list_sudo' ? shareData.value : allowChange.value && !props.noChanges
}

function queueCurrentInput() {
  const text = input.value.trim()
  const images = [...attachments.value]
  if ((!text && !images.length) || loadingConversation.value || adding.value) return
  const secrets = secureValues.filter((x) => text.includes(`{{secret:${x.name}}}`))
  if (queuedMsg.value) {
    queuedMsg.value = {
      text: [queuedMsg.value.text, text].filter(Boolean).join('\n'),
      images: [...queuedMsg.value.images, ...images].slice(0, MAX_IMAGES),
      secrets: [...queuedMsg.value.secrets, ...secrets.filter((s) => !queuedMsg.value!.secrets.some((x) => x.name === s.name))],
    }
  } else {
    queuedMsg.value = { text, images, secrets }
  }
  input.value = ''
  attachments.value = []
}

function unqueueToInput() {
  if (!queuedMsg.value) return
  const q = queuedMsg.value
  queuedMsg.value = null
  input.value = input.value.trim() ? `${q.text}\n${input.value}` : q.text
  attachments.value = [...q.images, ...attachments.value].slice(0, MAX_IMAGES)
}

async function interruptAndSendQueued() {
  const q = queuedMsg.value
  if (!q) return
  queuedMsg.value = null
  const conversation = conversationSeq
  if (running.value) {
    const waitDone = activeRunDone
    await stop()
    if (waitDone) await waitDone
  }
  if (disposed || conversation !== conversationSeq) return
  if (adding.value || loadingConversation.value || running.value) {
    queuedMsg.value = q
    return
  }
  for (const s of q.secrets) {
    if (!secureValues.some((x) => x.name === s.name)) secureValues.push(s)
  }
  void send(q.text, { images: q.images, clearComposer: false })
}

function regenerateLast() {
  if (running.value || loadingConversation.value || adding.value) return
  let lastUserIdx = -1
  let userOrdinal = 0
  for (let i = 0; i < items.value.length; i++) {
    if (items.value[i].kind === 'user') {
      lastUserIdx = i
      userOrdinal++
    }
  }
  if (lastUserIdx < 0) return
  const prev = items.value[lastUserIdx]
  void send(prev.text ?? '', { images: [...(prev.images ?? [])], rewind: userOrdinal, clearComposer: false })
}

async function decide(it: Item, choice: 'approve' | 'approve-batch' | 'always' | 'reject', secrets: SecretValue[] = [], reason = '') {
  if (running.value) return
  if (!it.approval?.id) {
    ElMessage.warning('这是旧版待确认操作，请重新发起。')
    return
  }
  if (choice !== 'reject' && !canApprove(it)) {
    ElMessage.warning(it.call?.name === 'files_list_sudo' ? '请先开启「允许读取并发送排查明细」。' : '请先核对服务器，并打开「允许改动」。')
    return
  }
  const id = it.approval.id
  const trimmedReason = choice === 'reject' ? reason.trim() : ''
  for (const x of items.value) {
    if (x.retry) x.retry = undefined
  }
  it.waiting = false
  it.decision = choice
  it.reason = trimmedReason || undefined
  it.startedAt = Date.now()
  if (rejectingId.value === id) {
    rejectingId.value = ''
    rejectReason.value = ''
  }
  const conversation = conversationSeq
  const result = await run('', { choice, id, reason: trimmedReason }, () => {
    if (!disposed && conversation === conversationSeq) decide(it, choice, secrets, trimmedReason)
  }, 0, [], secrets)
  if (disposed || conversation !== conversationSeq) return
  if (!result?.ok && result?.data?.approvalId === id) {
    it.waiting = true
    it.done = false
    it.decision = undefined
    it.reason = undefined
  }
}

function startRejectWithReason(id: string) {
  rejectingId.value = rejectingId.value === id ? '' : id
  rejectReason.value = ''
}

function submitRejectWithReason(it: Item) {
  void decide(it, 'reject', [], rejectReason.value)
}

function onRejectReasonKeydown(e: Event | KeyboardEvent, it: Item) {
  const ke = e as KeyboardEvent
  if (ke.isComposing || ke.keyCode === 229) return
  if (ke.key === 'Enter') {
    ke.preventDefault()
    submitRejectWithReason(it)
  } else if (ke.key === 'Escape') {
    ke.preventDefault()
    rejectingId.value = ''
  }
}

async function stop() {
  if (stopping.value) return
  stopping.value = true
  try { await kill?.() } finally { stopping.value = false }
}

function newConv() {
  if (running.value) return
  restored = true // 用户主动新建对话时不再恢复上次的。
  conversationSeq++
  loadingConversation.value = false
  clearStreamTimer()
  streamFx?.clear()
  detachScrollbarUp()
  scrollFollow.reset()
  following.value = true
  items.value = []
  conv.value = ''
  convUsage.value = {}
  editing.value = 0
  attachments.value = []
  input.value = ''
  secureValues = []
  queuedMsg.value = null
  expandedGroups.value = {}
  rejectingId.value = ''
  rejectReason.value = ''
  secureOpen.value = false
  secureLabel.value = ''
}

// 导出成 Markdown 文件
async function exportConv() {
  if (!conv.value || running.value) return
  const id = conv.value
  const file = await pickSaveFile('导出对话', `AI助手-${props.title}-${id.slice(0, 15)}.md`, 'Markdown', ['md'])
  if (!file) return
  try {
    await call(['ai-history', 'export', id, '--out', file])
    ElMessage.success('已导出')
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

// ---------------------------------------------------------------- 历史对话

interface ConvSummary {
  id: string
  title: string
  updated: string
  messages: number
  pending?: boolean
}
const history = ref<ConvSummary[]>([])
const historyOpen = ref(false)
const historyPopover = ref<PopoverInstance>()
const historyLoading = ref(false)
const historyReady = ref(false)
const historyError = ref('')
const historyQuery = ref('')
const matchingHistory = computed(() => history.value.filter((h) => (h.title ?? '').toLowerCase().includes(historyQuery.value.trim().toLowerCase())))
let historySeq = 0
let historyRequest: Promise<boolean> | undefined

function loadHistory(force = false): Promise<boolean> {
  // 自动恢复对话与打开历史可能同时发生，共用正在进行的读取。
  if (historyRequest && !force) return historyRequest
  const seq = ++historySeq
  historyLoading.value = true
  historyError.value = ''
  historyRequest = (async () => {
    try {
      const r = await call<{ items: ConvSummary[] }>(['ai-history', 'list', '-c', props.config, props.target])
      if (seq !== historySeq || disposed) return false
      history.value = r.items ?? []
      historyReady.value = true
      return true
    } catch (e) {
      if (seq === historySeq && !disposed) historyError.value = (e as Error).message
      return false
    } finally {
      if (seq === historySeq) {
        historyLoading.value = false
        historyRequest = undefined
      }
    }
  })()
  return historyRequest
}

async function openConv(id: string, closeHistory = true) {
  if (running.value) return
  const seq = ++conversationSeq
  clearStreamTimer()
  streamFx?.clear()
  detachScrollbarUp()
  scrollFollow.reset()
  loadingConversation.value = true
  try {
    const r = await call<{ id: string; items: Item[]; usage?: Record<string, Usage> }>(['ai-history', 'show', id])
    if (seq !== conversationSeq) return
    items.value = (r.items ?? []).map((it) => ({ ...it, expanded: false }))
    conv.value = r.id
    convUsage.value = r.usage ?? {}
    editing.value = 0
    input.value = ''
    attachments.value = []
    secureValues = []
    queuedMsg.value = null
    expandedGroups.value = {}
    rejectingId.value = ''
    rejectReason.value = ''
    if (closeHistory) historyOpen.value = false
    scroll(true)
  } catch (e) {
    if (seq !== conversationSeq) return
    ElMessage.error((e as Error).message)
  } finally {
    if (seq === conversationSeq) loadingConversation.value = false
  }
}

async function deleteConv(id: string) {
  try {
    await call(['ai-history', 'delete', id])
    history.value = history.value.filter((h) => h.id !== id)
    if (id === conv.value) newConv()
    await loadHistory(true)
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}

function when(t: string) {
  const d = new Date(t)
  const p = (n: number) => String(n).padStart(2, '0')
  const sameDay = d.toDateString() === new Date().toDateString()
  return sameDay ? `今天 ${p(d.getHours())}:${p(d.getMinutes())}` : `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

// 动画结束后再读取、渲染上次的对话，避免把 Markdown 和长列表排版塞进滑入动画。
let restored = false
function onOpen() {
  moving.value = true
  if (!restored) loadingConversation.value = true
}
function onOpened() {
  moving.value = false
  observeLayout()
  restoreConversation()
}
function onClose() {
  moving.value = true
  historyOpen.value = false
  detachScrollbarUp()
  streamFx?.clear()
  layoutObserver?.disconnect()
}
async function restoreConversation() {
  if (!open.value || restored || disposed) return
  restored = true
  const seq = conversationSeq
  try {
    const available = await loadHistory()
    if (seq !== conversationSeq || disposed) return
    if (!open.value || moving.value) { restored = false; return }
    // 自动恢复不关闭用户刚打开的历史列表，只有主动选中对话时才收起。
    if (available && !items.value.length && !conv.value && history.value.length) await openConv(history.value[0].id, false)
  } finally {
    if (seq === conversationSeq) loadingConversation.value = false
  }
}

// 首次挂载时也接收问题；新建对话会使仍在读取的历史失效。
watch([open, () => props.question], ([shown, question]) => {
  if (!shown || !question) return
  emit('question-handled', question)
  if (running.value) {
    ElMessage.warning('AI 助手正在回答，等它说完再问')
    return
  }
  newConv()
  input.value = question.text
  void send()
}, { immediate: true })

function onKey(e: KeyboardEvent) {
  if (e.isComposing || e.keyCode === 229) return
  if (e.key === 'Escape' && editing.value) { e.preventDefault(); cancelEdit(); return }
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault()
    if (running.value) queueCurrentInput()
    else send()
  }
}

function groupSummary(list: Item[]): string {
  const names = list.map((x) => (x.call ? callTitle(x.call) : '')).filter(Boolean)
  const head = names.slice(0, 3).join('、')
  return names.length > 3 ? `${head} 等` : head
}

function lineCount(text?: string): number {
  if (!text) return 0
  return text.replace(/\n$/, '').split('\n').length
}

function callTitle(c: Call): string {
  return formatAiCallTitle(c)
}

const decisionText: Record<string, string> = {
  approve: '已同意执行',
  'approve-batch': '已合并同意执行本批相同操作',
  always: '已同意，5 分钟内同目标相同操作不再询问',
  reject: '没有执行（你拒绝了）',
  filled: '已填写（AI 只拿到代号）',
  unfilled: '没有填写',
  skipped: '没有执行（你接着说了别的）',
  allowed: '相同操作已允许，直接执行',
  auto: '已按设置自动确认',
}

// 差异里的行上色：+ 加上的、- 删掉的
function detailLines(d: string) {
  return d.split('\n').map((t) => ({ t, c: t.startsWith('+ ') ? 'add' : t.startsWith('- ') ? 'del' : '' }))
}

const mdCache = new WeakMap<object, { text: string; html: string; inc?: IncrementalMarkdownState }>()
function mdItem(it: Item): string {
  const raw = toRaw(it)
  const text = it.text ?? ''
  const hit = mdCache.get(raw)
  if (hit && hit.text === text) return hit.html
  const { html, state } = renderMarkdownIncremental(text, hit?.inc)
  mdCache.set(raw, { text, html, inc: state })
  return html
}

function externalLinkOf(target: EventTarget | null): HTMLAnchorElement | null {
  if (!target || typeof (target as Element).closest !== 'function') return null
  return (target as Element).closest<HTMLAnchorElement>('a[data-external-href], a[href]')
}

function openExternalLink(a: HTMLAnchorElement) {
  const href = (a.getAttribute('data-external-href') ?? a.getAttribute('href') ?? '').trim()
  if (/^https?:\/\//i.test(href)) openUrl(href).catch((err) => ElMessage.error(String(err)))
}

// 处理回复内的代码块一键复制与外部链接打开（不在应用窗口里跳转）
function onBotClick(e: MouseEvent) {
  const target = e.target as Element | null
  const copyBtn = target && typeof target.closest === 'function' ? target.closest<HTMLButtonElement>('[data-copy-code]') : null
  if (copyBtn) {
    const code = copyBtn.closest('.code-block')?.querySelector('pre code')?.textContent ?? ''
    if (code) {
      navigator.clipboard?.writeText(code).then(() => {
        const old = copyBtn.textContent
        copyBtn.textContent = '已复制'
        copyBtn.classList.add('copied')
        setTimeout(() => {
          copyBtn.textContent = old || '复制'
          copyBtn.classList.remove('copied')
        }, 1500)
      })
    }
    return
  }
  const a = externalLinkOf(e.target)
  if (!a) return
  e.preventDefault()
  openExternalLink(a)
}

function onBotAuxClick(e: MouseEvent) {
  const a = externalLinkOf(e.target)
  if (!a) return
  e.preventDefault()
  e.stopPropagation()
  if (e.button === 1) openExternalLink(a)
}

function onBotDragStart(e: DragEvent) {
  const a = externalLinkOf(e.target)
  if (!a) return
  e.preventDefault()
  e.stopPropagation()
}

function onBotKeydown(e: KeyboardEvent) {
  if (e.key !== 'Enter') return
  const a = externalLinkOf(e.target)
  if (!a) return
  e.preventDefault()
  openExternalLink(a)
}

function openSettings() {
  settingsRequest.value = 'ai'
}

function copy(text: string) {
  navigator.clipboard?.writeText(text).then(() => ElMessage.success('已复制'))
}
</script>

<template>
  <el-drawer v-model="open" direction="rtl" :size="expandedPanel ? 'min(1120px, 94vw)' : 'min(720px, 92vw)'" append-to-body class="ai-drawer" :class="{ 'ai-glass': glass.enabled }" @open="onOpen" @opened="onOpened" @close="onClose">
    <template #header="{ titleId, titleClass }">
      <div class="ai-head">
        <div class="ai-main-row">
          <div class="ai-title-row">
            <span :id="titleId" :class="titleClass" class="ai-title" :title="`AI 助手 · ${title}`">AI 助手 · {{ title }}</span>
            <el-tag v-if="production" size="small" type="danger" effect="dark">生产</el-tag>
          </div>
          <div class="ai-actions">
            <el-popover ref="historyPopover" v-model:visible="historyOpen" role="dialog" popper-class="ai-history-popper" placement="bottom-end" :width="380" trigger="click" :hide-after="0" @before-enter="loadHistory()">
              <template #reference>
                <el-button text size="small" :icon="Clock" :disabled="running" :aria-expanded="historyOpen">历史</el-button>
              </template>
              <div class="hist-panel">
                <el-input v-model="historyQuery" class="hist-search" placeholder="搜索历史对话" clearable aria-label="搜索历史对话" />
                <div class="hist-content" :aria-busy="historyLoading">
                  <div v-if="!historyReady" class="muted small hist-empty" role="status">
                    <template v-if="historyError"><span class="warn">{{ historyError }}</span><el-button link type="primary" @click="loadHistory()">重试</el-button></template>
                    <template v-else><el-icon class="is-loading"><Loading /></el-icon>正在读取历史对话…</template>
                  </div>
                  <div v-else-if="!matchingHistory.length" class="muted small hist-empty">{{ historyQuery.trim() ? '没有匹配的对话' : '还没有历史对话' }}</div>
                  <div v-else class="hist">
                    <div v-for="h in matchingHistory" :key="h.id" class="hist-row" :class="{ cur: h.id === conv }" role="button" tabindex="0" @click="openConv(h.id)" @keydown.enter="openConv(h.id)" @keydown.space.prevent="openConv(h.id)">
                      <div class="hist-main">
                        <div class="hist-title">{{ h.title || '（空）' }}</div>
                        <div class="muted small">
                          {{ when(h.updated) }} · {{ h.messages }} 句<span v-if="h.pending" class="hist-pending"> · 有等确认的操作</span>
                        </div>
                      </div>
                      <el-popconfirm role="dialog" title="删除这段历史对话？此操作无法撤销。" confirm-button-text="删除" cancel-button-text="取消" @confirm="deleteConv(h.id)"><template #reference><el-button text size="small" :icon="Delete" :aria-label="`删除对话 ${h.title}`" @click.stop @keydown.stop /></template></el-popconfirm>
                    </div>
                  </div>
                </div>
                <div class="hist-status muted small" role="status">
                  <template v-if="historyReady && historyError"><span class="hist-status-text warn" :title="historyError">{{ historyError }}</span><el-button link type="primary" @click="loadHistory()">重试</el-button></template>
                  <template v-else-if="historyReady && historyLoading"><el-icon class="is-loading"><Loading /></el-icon>正在更新历史…</template>
                </div>
              </div>
            </el-popover>
            <el-button size="small" type="primary" plain :icon="Plus" :disabled="running" @click="newConv">新对话</el-button>
            <div class="ai-tools">
              <el-tooltip :show-after="HOVER_DELAY" content="导出对话为 Markdown" placement="bottom">
                <el-button text size="small" :icon="Download" :disabled="running || !conv" aria-label="导出对话" @click="exportConv" />
              </el-tooltip>
              <el-tooltip :show-after="HOVER_DELAY" content="模型设置" placement="bottom">
                <el-button text size="small" :icon="Setting" aria-label="模型设置" @click="openSettings" />
              </el-tooltip>
              <el-tooltip :show-after="HOVER_DELAY" :content="expandedPanel ? '收窄 AI 面板' : '展开 AI 面板'" placement="bottom">
                <el-button text size="small" :icon="FullScreen" :aria-label="expandedPanel ? '收窄 AI 面板' : '展开 AI 面板'" :aria-pressed="expandedPanel" @click="expandedPanel = !expandedPanel" />
              </el-tooltip>
            </div>
          </div>
        </div>
        <div class="ai-access-row">
          <div class="ai-permission">
            <el-tooltip
              :show-after="HOVER_DELAY"
              :content="
                noChanges
                  ? '配置里设成了不允许 AI 改动这台服务器（aiChanges: false），只能查看'
                  : allowChange
                    ? changeHint
                    : '只使用 Ferry 内置的查看工具和固定诊断命令'
              "
              placement="bottom"
            >
              <GlassSwitch v-model="allowChange" size="small" active-text="允许改动" inactive-text="只读" :disabled="running || noChanges" aria-label="允许 AI 改动服务器" />
            </el-tooltip>
            <div class="ai-data-option">
              <GlassSwitch
                v-model="shareData"
                size="small"
                active-text="允许读取并发送排查明细"
                inactive-text="不共享排查明细"
                :disabled="running"
                aria-label="允许读取并发送排查明细"
              />
              <el-popover placement="bottom-start" :width="365" trigger="click" :hide-after="0" popper-class="ai-access-popper">
                <template #reference>
                  <button type="button" class="ai-info-button" aria-label="查看排查明细的范围和限制">
                    <el-icon aria-hidden="true"><InfoFilled /></el-icon>
                  </button>
                </template>
                <div class="ai-disclosure-copy">
                  <p><strong>开启后，AI 可按需读取这些明细并发送给模型</strong></p>
                  <ul>
                    <li>应用、软件和构建日志，服务器审计记录与历史运行信息</li>
                    <li>服务器目录列表、文本文件预览与下载、应用运行详情与保留文件扫描</li>
                    <li>Ferry 项目配置、本机项目设置、部署差异</li>
                    <li>已授权的数据库结构、SQL 和 Redis 查询结果</li>
                    <li>SSH 登录用户、来源 IP，以及你批准执行的自定义命令输出</li>
                    <li>你单次批准使用 sudo 查看时，指定目录的条目名称和属性</li>
                  </ul>
                  <el-checkbox v-model="includeDirectDB" size="small" :disabled="running">同时包含已授权 AI 查询的直连数据库（如云 RDS / Redis）</el-checkbox>
                  <p>是否能读到仍取决于服务器权限、数据库授权和日志是否可用。</p>
                  <p>关闭时，AI 仍可检查应用状态、端口和磁盘等基础信息。</p>
                </div>
              </el-popover>
            </div>
            <el-popover v-if="!plain" placement="bottom-start" :width="344" trigger="click" :hide-after="0" transition="el-zoom-in-top" popper-class="cg-menu-popover ai-access-popper">
              <template #reference>
                <GlassButton size="small" aria-label="自动确认设置" aria-haspopup="dialog">
                  <span class="ai-auto-label">自动确认{{ autoConfirmAvailable && autoConfirm.length ? ` · ${autoConfirm.length}` : '' }}<el-icon><ArrowDown /></el-icon></span>
                </GlassButton>
              </template>
              <div class="ai-disclosure-copy">
                <p v-if="production || noChanges">{{ production ? '生产服务器的操作逐项确认。' : '这个目标设为只读。' }}</p>
                <el-checkbox-group v-model="autoConfirm" class="ai-auto-choices" :disabled="running || !autoConfirmAvailable" aria-label="应用操作自动确认等级">
                  <el-checkbox value="warning" class="cg-menu-item"><span class="ai-auto-dot warning" aria-hidden="true" />黄色 · 启动、重启应用</el-checkbox>
                  <el-checkbox value="danger" class="cg-menu-item"><span class="ai-auto-dot danger" aria-hidden="true" />红色 · 停止应用</el-checkbox>
                </el-checkbox-group>
                <p>默认逐项确认。非生产项目目标开启「允许改动」并选择动作后，明确指定一个受管应用的启停或重启，每条消息最多自动确认一次并记入审计。生产目标和独立连接不支持自动确认。数据库写入不适用应用自动确认（生产目标与高危语句始终逐次审批；非生产且非高危语句可在确认卡片内按需选择 5 分钟同目标相同语句不再询问），外部编辑器的审批渠道由 MCP 设置控制。</p>
                <p>自定义命令、对外探测和删除始终逐项确认；数据库改动除上述非生产非高危 5 分钟同语句复用外均逐项确认。需要凭据时会提示填写。</p>
              </div>
            </el-popover>
          </div>
          <el-popover placement="bottom-end" :width="365" trigger="click" :hide-after="0" popper-class="ai-access-popper">
            <template #reference>
              <button type="button" class="ai-disclosure" :aria-label="`查看会发送哪些数据，当前模型 ${curModel?.name || '所选模型服务'}`">
                <span>发送给 {{ curModel?.name || '所选模型服务' }}</span>
                <el-icon aria-hidden="true"><InfoFilled /></el-icon>
              </button>
            </template>
            <div class="ai-disclosure-copy">
              <p><strong>接收方是 {{ curModel?.name || '所选模型服务' }}</strong></p>
              <p>对话过程中，Ferry 会向该模型发送你的消息、你附上的截图和工具结果。即使关闭明细共享，磁盘用量等基础诊断结果也会发送。</p>
              <p>开启明细共享后，按需读取的日志、配置和查询结果等也可能发给该模型。</p>
              <p>继续旧对话时，之前共享过的明细可能作为上下文再次发送，即使你现在已关闭共享。</p>
            </div>
          </el-popover>
        </div>
      </div>
      <GlassPane v-if="glass.enabled" class="ai-head-glass" :radius="0" :adaptive="false" aria-hidden="true" />
    </template>

    <div v-if="waitingItem" class="pending-banner" role="status"><el-icon><WarningFilled /></el-icon><span>有一项操作等待确认 · {{ waitingItem.approval?.title }}</span><el-button size="small" text type="warning" @click="showApproval">查看操作</el-button></div>
    <div ref="bodyWrap" class="ai-body-wrap">
    <div ref="box" class="ai-body ai-stream-scope" :class="['ai-stream-' + streamEffect, { 'ai-panel-resizing': resizingPanel }]" role="region" aria-label="对话内容" tabindex="0" @scroll.passive="onConversationScroll" @wheel.passive="onConversationWheel" @pointerdown.passive="onConversationPointerDown" @touchstart.passive="onConversationTouchStart" @touchmove.passive="onConversationTouchMove" @touchend.passive="onConversationTouchEnd" @touchcancel.passive="onConversationTouchEnd" @keydown="onConversationKeyDown">
      <div v-if="loadingConversation" class="ai-empty muted" role="status"><el-icon class="is-loading"><Loading /></el-icon> 正在读取对话…</div>
      <div v-else-if="!items.length" class="ai-empty">
        <div class="muted">
          {{ allowChange ? `说说要在 ${title} 上做什么。${changeHint}` : `说说要查什么，助手会在 ${title} 上执行只读命令查看，然后告诉你结果。` }}
        </div>
        <div class="examples">
          <el-button v-for="e in examples" :key="e" size="small" round @click="send(e, { images: [], clearComposer: false })">{{ e }}</el-button>
          <el-button v-for="rb in runbooks" :key="rb.id" size="small" round plain type="primary" :title="rb.prompt" @click="useRunbook(rb)">{{ rb.title }}</el-button>
        </div>
      </div>
      <template v-for="entry in displayEntries" :key="entry.key">
        <!-- 连续已完成的只读工具折叠为紧凑的过程摘要组 -->
        <div v-if="entry.kind === 'tool-group'" class="tool-group" :class="{ 'ai-enter': entry.items.some((x) => x.fresh) }">
          <div
            class="tool-group-head"
            role="button"
            tabindex="0"
            data-glass-motion="local"
            :aria-expanded="!!expandedGroups[entry.key]"
            @click="expandedGroups[entry.key] = !expandedGroups[entry.key]"
            @keydown.enter.prevent="expandedGroups[entry.key] = !expandedGroups[entry.key]"
            @keydown.space.prevent="expandedGroups[entry.key] = !expandedGroups[entry.key]"
          >
            <el-icon><component :is="expandedGroups[entry.key] ? CaretBottom : CaretRight" /></el-icon>
            <el-icon class="tool-group-ok"><Check /></el-icon>
            <span class="tool-group-title">已完成 {{ entry.items.length }} 项查看（{{ groupSummary(entry.items) }}）</span>
            <span v-if="entry.totalMs" class="muted small tool-dur">{{ formatDuration(entry.totalMs) }}</span>
          </div>
          <div v-if="expandedGroups[entry.key]" class="tool-group-list">
            <div v-for="(git, gi) in entry.items" :key="git.call?.id ?? gi" class="tool compact">
              <div class="tool-head" @click="git.expanded = !git.expanded">
                <el-icon><component :is="git.expanded ? CaretBottom : CaretRight" /></el-icon>
                <span v-if="git.call?.name === 'run_command'" class="mono cmd">$ {{ callTitle(git.call!) }}</span>
                <span v-else class="cmd">{{ callTitle(git.call!) }}</span>
                <span v-if="git.durationMs" class="muted small tool-dur">{{ formatDuration(git.durationMs) }}</span>
              </div>
              <div v-if="aiCallPurpose(git.call)" class="muted small purpose">AI 提供的理由：{{ aiCallPurpose(git.call) }}</div>
              <div v-if="git.expanded && git.result" class="out-wrap">
                <div class="out-bar">
                  <span class="muted small">{{ lineCount(git.result) }} 行</span>
                  <button type="button" class="out-copy" @click="copy(git.result!)">复制</button>
                </div>
                <pre class="tool-out mono">{{ git.result }}</pre>
              </div>
            </div>
          </div>
        </div>
        <div v-else-if="entry.item.kind === 'user'" class="user-row" :class="{ 'ai-enter': entry.item.fresh }">
          <div class="user-actions">
            <el-tooltip v-if="entry.item.text" :show-after="HOVER_DELAY" content="复制提问" placement="top">
              <el-button class="edit-btn" text size="small" :icon="CopyDocument" aria-label="复制提问" @click="copy(entry.item.text!)" />
            </el-tooltip>
            <el-tooltip v-if="!running" :show-after="HOVER_DELAY" content="改这句话重新发（它后面的对话会被替换）" placement="top">
              <el-button class="edit-btn" text size="small" :icon="EditPen" aria-label="编辑重发" @click="startEdit(entry.index)" />
            </el-tooltip>
          </div>
          <div class="msg user" :class="{ editing: editing > 0 && items.slice(0, entry.index + 1).filter((x) => x.kind === 'user').length === editing }">
            <div v-if="entry.item.images?.length" class="msg-imgs">
              <el-image
                v-for="(im, k) in entry.item.images"
                :key="k"
                :src="imageUrl(im)"
                :preview-src-list="entry.item.images.map(imageUrl)"
                :initial-index="k"
                preview-teleported
                hide-on-click-modal
                fit="cover"
                class="msg-img"
              />
            </div>
            <div v-if="entry.item.text">{{ entry.item.text }}</div>
          </div>
        </div>
        <div v-else-if="entry.item.kind === 'thinking'" class="think" :class="{ 'ai-enter': entry.item.fresh }">
          <div class="think-head" @click="entry.item.expanded = !entry.item.expanded">
            <el-icon v-if="entry.item.streaming" class="is-loading"><Loading /></el-icon>
            <el-icon v-else><component :is="entry.item.expanded ? CaretBottom : CaretRight" /></el-icon>
            <span :class="{ 'ai-shimmer-label': entry.item.streaming }">{{ entry.item.streaming ? '正在思考…' : `思考过程（${entry.item.durationMs ? formatDuration(entry.item.durationMs) + ' · ' : ''}${entry.item.text?.length ?? 0} 字）` }}</span>
          </div>
          <!-- 思考中：固定高度、总是显示最新的几行（上面渐隐），逐字应用与回答一致的流式动效 -->
          <div v-if="entry.item.streaming && !entry.item.expanded" class="think-body live">
            <AiThinkingView
              :text="entry.item.text ?? ''"
              :animate="!!entry.item.fresh"
              :streaming="true"
              :effect="streamEffect"
              :stagger-step-ms="streamStaggerMs"
              :on-emit-element="onStreamElement"
            />
          </div>
          <div v-else-if="entry.item.expanded" class="think-body">
            <AiThinkingView
              :text="entry.item.text ?? ''"
              :animate="!!entry.item.fresh && !!entry.item.streaming"
              :streaming="!!entry.item.streaming"
              :effect="streamEffect"
              :stagger-step-ms="streamStaggerMs"
              :on-emit-element="onStreamElement"
            />
          </div>
        </div>
        <div v-else-if="entry.item.kind === 'usage'" class="usage muted" :class="{ 'ai-enter': entry.item.fresh }">{{ entry.item.text }}</div>
        <div v-else-if="entry.item.kind === 'text'" class="bot-answer">
          <AiMarkdownView
            :html="mdItem(entry.item)"
            :animate="!!entry.item.fresh"
            :streaming="!!entry.item.streaming"
            :effect="streamEffect"
            :stagger-step-ms="streamStaggerMs"
            :on-emit-element="onStreamElement"
            @click="onBotClick"
            @auxclick="onBotAuxClick"
            @dragstart="onBotDragStart"
            @keydown="onBotKeydown"
          />
          <div v-if="!entry.item.streaming" class="bot-foot" :class="{ 'ai-enter': entry.item.fresh }">
            <el-button size="small" text class="copy-answer" :icon="CopyDocument" @click="copy(entry.item.text ?? '')">复制回复</el-button>
            <el-button v-if="entry.index === lastBotTextIndex && !running && !waitingItem" size="small" text class="copy-answer" :icon="RefreshRight" @click="regenerateLast">重新生成</el-button>
            <span v-if="entry.item.usage && items[entry.index + 1]?.kind !== 'usage'" class="usage-inline muted small">{{ usageText(entry.item.usage, findModelByName(models, entry.item.model ?? '')) }}</span>
          </div>
        </div>
        <div v-else-if="entry.item.kind === 'error'" class="msg" :class="[entry.item.errorKind === 'cancelled' ? 'stopped' : 'err', { 'ai-enter': entry.item.fresh }]">
          <span class="err-text">{{ entry.item.text }}</span>
          <div v-if="!running" class="err-actions">
            <el-button v-if="entry.item.retry" size="small" :type="entry.item.errorKind === 'cancelled' ? 'default' : 'primary'" plain :icon="RefreshRight" @click="entry.item.retry()">{{ entry.item.errorKind === 'cancelled' ? '重新发送' : '重试' }}</el-button>
            <el-button v-if="entry.item.errorKind === 'auth'" size="small" text type="primary" @click="openSettings">打开模型设置</el-button>
          </div>
        </div>
        <div v-else class="tool" :class="{ bad: entry.item.isError, change: !!entry.item.approval, danger: !!entry.item.approval?.danger, ask: entry.item.waiting, 'ai-enter': entry.item.fresh }">
          <div class="tool-head" @click="(entry.item.done || entry.item.live) && (entry.item.expanded = !entry.item.expanded)">
            <el-icon v-if="entry.item.waiting" class="warn"><WarningFilled /></el-icon>
            <el-icon v-else-if="!entry.item.done" class="is-loading"><Loading /></el-icon>
            <el-icon v-else><component :is="entry.item.expanded ? CaretBottom : CaretRight" /></el-icon>
            <span v-if="entry.item.call?.name === 'run_command'" class="mono cmd">$ {{ callTitle(entry.item.call!) }}</span>
            <span v-else class="cmd">{{ callTitle(entry.item.call!) }}</span>
            <span v-if="entry.item.durationMs" class="muted small tool-dur">{{ formatDuration(entry.item.durationMs) }}</span>
          </div>
          <div v-if="aiCallPurpose(entry.item.call)" class="muted small purpose">AI 提供的理由：{{ aiCallPurpose(entry.item.call) }}</div>

          <!-- 要确认的操作 -->
          <div v-if="entry.item.waiting && entry.item.approval" class="confirm ai-enter">
            <div class="confirm-title">
              <span>{{ entry.item.approval.title }}</span>
              <el-tag v-if="entry.item.approval.asRoot" size="small" type="warning" effect="plain">以 root 执行</el-tag>
              <el-tag v-if="entry.item.approval.danger" size="small" type="danger" effect="dark">危险：{{ entry.item.approval.danger }}</el-tag>
            </div>
            <div v-if="entry.item.approval.destination" class="muted small">{{ entry.item.approval.destination }}</div>
            <div v-if="!entry.item.approval.id" class="muted small">这项旧版确认已失效，请重新发起。</div>
            <SecretForm v-if="entry.item.approval.fields?.length" :fields="entry.item.approval.fields" :disabled="running || !canApprove(entry.item) || !entry.item.approval.id" @submit="(v) => decide(entry.item, 'approve', v)" @cancel="decide(entry.item, 'reject')" />
            <template v-else>
            <div v-if="entry.item.approval.once && !entry.item.approval.danger" class="muted small once">每次都要确认：{{ entry.item.approval.once }}</div>
            <div v-if="(entry.item.approval.batchCount ?? 0) > 1" class="confirm-batch">
              <div class="confirm-batch-title">本轮共有 {{ entry.item.approval.batchCount }} 个相同操作的待确认调用：</div>
              <div v-if="entry.item.approval.batchTargets?.length" class="confirm-batch-targets">
                <el-tag v-for="(bt, bi) in entry.item.approval.batchTargets" :key="bi" size="small" type="info" effect="plain" disable-transitions>{{ bt }}</el-tag>
              </div>
            </div>
            <div v-if="entry.item.approval.detail" class="out-wrap">
              <div class="out-bar">
                <span class="muted small">操作预览 · {{ lineCount(entry.item.approval.detail) }} 行</span>
                <button type="button" class="out-copy" @click="copy(entry.item.approval.detail!)">复制</button>
              </div>
              <pre class="tool-out mono detail"><span v-for="(ln, k) in detailLines(entry.item.approval.detail)" :key="k" :class="ln.c">{{ ln.t }}
</span></pre>
            </div>
            <div v-if="entry.item.call?.name === 'files_list_sudo'" class="muted small unlock-row">
              <span>{{ shareData ? `接收方：${curModel?.name || '所选模型服务'}` : '查看前请开启「允许读取并发送排查明细」。' }}</span>
              <el-button v-if="!shareData && !running" size="small" type="primary" link @click="shareData = true">立即开启</el-button>
            </div>
            <div v-else-if="!allowChange && !noChanges && !production && !running" class="muted small unlock-row">
              <span>当前处于只读模式，需先开启「允许改动」才可执行。</span>
              <el-button size="small" type="warning" link @click="allowChange = true">立即开启</el-button>
            </div>
            <div class="confirm-btns">
              <template v-if="(entry.item.approval.batchCount ?? 0) > 1 && !production">
                <el-button size="small" :type="entry.item.approval.danger ? 'danger' : 'primary'" :disabled="running || !canApprove(entry.item) || !entry.item.approval.id" @click="decide(entry.item, 'approve-batch')">{{ entry.item.approval.danger ? `确认高危合并执行（${entry.item.approval.batchCount} 个）` : `合并执行全部 ${entry.item.approval.batchCount} 个` }}</el-button>
                <el-button size="small" :disabled="running || !canApprove(entry.item) || !entry.item.approval.id" @click="decide(entry.item, 'approve')">仅执行当前 1 个</el-button>
              </template>
              <el-button v-else size="small" :type="entry.item.approval.danger ? 'danger' : 'primary'" :disabled="running || !canApprove(entry.item) || !entry.item.approval.id" @click="decide(entry.item, 'approve')">{{ entry.item.call?.name === 'files_list_sudo' ? '同意本次查看' : entry.item.approval.danger ? '确认执行高危操作' : '执行此操作' }}</el-button>
              <el-button v-if="entry.item.approval.exactKey && !entry.item.approval.danger && !production" size="small" type="primary" plain :disabled="running || !canApprove(entry.item) || !entry.item.approval.id" @click="decide(entry.item, 'always')">{{ entry.item.approval.exactLabel || '执行，5 分钟内同目标相同 SQL 不再询问' }}</el-button>
              <el-button size="small" :disabled="running || !entry.item.approval.id" @click="decide(entry.item, 'reject')">{{ entry.item.call?.name === 'files_list_sudo' ? '不查看' : '不执行' }}</el-button>
              <el-button v-if="entry.item.approval.id" size="small" text :disabled="running" @click="startRejectWithReason(entry.item.approval.id)">提意见并拒绝</el-button>
            </div>
            <div v-if="rejectingId && rejectingId === entry.item.approval.id" class="reject-reason-box">
              <el-input
                v-model="rejectReason"
                size="small"
                placeholder="告诉 AI 如何调整方案（如：端口改 16379 / 先只操作 api），按 Enter 发送"
                :disabled="running"
                @keydown="(e: Event | KeyboardEvent) => onRejectReasonKeydown(e, entry.item)"
              />
              <el-button size="small" type="warning" plain :disabled="running || !rejectReason.trim()" @click="submitRejectWithReason(entry.item)">发送意见</el-button>
            </div>
            </template>
          </div>
          <div v-else-if="entry.item.decision" class="muted small decision" :class="{ no: entry.item.decision === 'reject' || entry.item.decision === 'skipped' }">
            {{
              entry.item.decision === 'reject' && entry.item.reason
                ? `没有执行（已附意见：${entry.item.reason}）`
                : decisionText[entry.item.approval?.fields?.length && entry.item.decision !== 'skipped' ? (entry.item.decision === 'reject' ? 'unfilled' : 'filled') : entry.item.decision]
            }}
          </div>

          <div v-if="entry.item.expanded && !entry.item.done && entry.item.live" class="out-wrap">
            <div class="out-bar">
              <span class="muted small">实时输出 · {{ lineCount(entry.item.live) }} 行</span>
              <button type="button" class="out-copy" @click="copy(entry.item.live!)">复制</button>
            </div>
            <pre :ref="(el) => setLiveEl(entry.item.call?.id, el)" class="tool-out mono">{{ entry.item.live }}</pre>
          </div>
          <div v-else-if="entry.item.expanded && entry.item.result" class="out-wrap">
            <div class="out-bar">
              <span class="muted small">输出结果 · {{ lineCount(entry.item.result) }} 行</span>
              <button type="button" class="out-copy" @click="copy(entry.item.result!)">复制</button>
            </div>
            <pre class="tool-out mono">{{ entry.item.result }}</pre>
          </div>
        </div>
      </template>
      <div v-if="running && !items[items.length - 1]?.streaming && !hasActiveTool" class="thinking muted ai-enter" role="status">
        <el-icon class="is-loading"><Loading /></el-icon>
        <span>{{ statusText || (allowChange ? '正在处理…' : '正在查看…') }}</span>
        <span v-if="elapsedSec >= 3" class="small">· {{ elapsedSec }}s</span>
      </div>
      <div v-else-if="running && hasActiveTool && elapsedSec >= 3" class="thinking muted small ai-enter" role="status">
        <span>{{ statusText || '正在执行工具…' }} · 已耗时 {{ elapsedSec }}s</span>
      </div>
    </div>
    <canvas ref="fxCanvasEl" class="ai-fx-canvas" aria-hidden="true" />
    </div>

    <div class="ai-input">
      <div v-if="!following && items.length" class="conversation-position">
        <component :is="glass.enabled ? GlassPane : 'div'" class="position-pill" :radius="glass.enabled ? 'pill' : undefined"><span class="muted small">{{ running ? '正在生成新内容' : '正在查看较早的内容' }}</span><el-button size="small" text type="primary" @click="scroll(true)">回到最新内容</el-button></component>
      </div>
      <component :is="glass.enabled ? GlassPane : 'div'" v-if="queuedMsg" class="queue-bar" :radius="glass.enabled ? 10 : undefined">
        <el-icon><Clock /></el-icon>
        <span class="queue-text" :title="queuedMsg.text">已排队，本轮完成后自动发送：{{ queuedMsg.text || `（${queuedMsg.images.length} 张图片）` }}</span>
        <el-button text size="small" type="primary" @click="interruptAndSendQueued">立即发送</el-button>
        <el-button text size="small" @click="unqueueToInput">编辑</el-button>
        <el-button text size="small" :icon="Close" aria-label="取消排队" @click="queuedMsg = null" />
      </component>
      <!-- 输入框和模型、思考强度、发送放在一个框里 -->
      <component :is="glass.enabled ? GlassPane : 'div'" v-if="editing" class="edit-bar" :radius="glass.enabled ? 10 : undefined">
        <el-icon><EditPen /></el-icon>
        <span>正在改第 {{ editing }} 句，发送后它后面的对话会被替换（已经在服务器上做了的改动不会撤销）</span>
        <span class="spacer" />
        <el-button text size="small" :icon="Close" @click="cancelEdit">取消</el-button>
      </component>
      <div
        ref="composerEl"
        class="composer"
        :class="{ over: dropOver }"
        @dragover.prevent="dropOver = true"
        @dragleave="dropOver = false"
        @drop.prevent="onDrop"
      >
        <GlassPane v-if="glass.enabled" class="composer-glass" :radius="12" :adaptive="false" aria-hidden="true" />
        <div v-if="attachments.length || adding" class="attach">
          <div v-for="(im, k) in attachments" :key="k" class="attach-item">
            <el-image :src="imageUrl(im)" :preview-src-list="attachments.map(imageUrl)" :initial-index="k" preview-teleported hide-on-click-modal fit="cover" class="attach-img" />
            <button type="button" class="attach-x" title="去掉这张" aria-label="移除图片" @click="removeImage(k)"><el-icon><Close /></el-icon></button>
          </div>
          <div v-if="adding" class="attach-item attach-loading"><el-icon class="is-loading"><Loading /></el-icon></div>
          <span v-if="attachments.length && !canImages" class="warn-line small">{{ curModel?.name }} 不能看图片，图片不会给它看</span>
        </div>
        <el-input
          v-model="input"
          type="textarea"
          class="composer-text"
          :autosize="{ minRows: 2, maxRows: 8 }"
          resize="none"
          :placeholder="running ? 'AI 处理中，可提前输入下一句（Enter 加入排队，当前完成后自动发）…' : waitingItem ? '上面有等你确认的操作；也可以直接说别的（那个操作就不执行了）' : '说说要查什么、做什么…'"
          :disabled="loadingConversation"
          aria-label="给 AI 助手的消息"
          @keydown="onKey"
          @paste="onPaste"
        />
        <input ref="fileInput" type="file" accept="image/png,image/jpeg,image/gif,image/webp" multiple hidden @change="onFilePicked" />
        <div class="composer-bar">
          <template v-if="models.length">
            <el-dropdown trigger="click" :disabled="running" placement="top-start" @command="pickModel">
              <span class="chip" :class="{ off: running }">
                <el-icon><Cpu /></el-icon>
                <span class="chip-text">{{ curModel?.name }}</span>
                <el-icon class="chip-arrow"><ArrowDown /></el-icon>
              </span>
              <template #dropdown>
                <el-dropdown-menu>
                  <el-dropdown-item v-for="m in models" :key="m.id" :command="m.id" :class="{ 'chip-cur': m.id === curModel?.id }">
                    {{ m.name }}
                  </el-dropdown-item>
                </el-dropdown-menu>
              </template>
            </el-dropdown>
            <el-dropdown v-if="efforts.length" trigger="click" :disabled="running" placement="top-start" @command="(v: string) => (effort = v)">
              <span class="chip" :class="{ off: running }">
                <el-icon><Opportunity /></el-icon>
                <span class="chip-text">思考：{{ effortLabel(curModel, effort) }}</span>
                <el-icon class="chip-arrow"><ArrowDown /></el-icon>
              </span>
              <template #dropdown>
                <el-dropdown-menu>
                  <div class="muted chip-tip">越高想得越久、越仔细，也越慢、越贵</div>
                  <el-dropdown-item v-for="o in efforts" :key="o.value" :command="o.value" :class="{ 'chip-cur': o.value === effort }">
                    {{ o.label }}
                  </el-dropdown-item>
                </el-dropdown-menu>
              </template>
            </el-dropdown>
          </template>
          <el-button v-else text size="small" type="primary" @click="openSettings">还没有模型，去设置里添加</el-button>
          <el-tooltip
            v-if="models.length"
            :show-after="HOVER_DELAY"
            :content="canImages ? '附图片（也可以直接粘贴截图，或把图片拖进来）' : `${curModel?.name ?? '当前模型'} 不能看图片（在「模型设置」里可以改）`"
            placement="top"
          >
            <button type="button" class="chip" :class="{ off: !canImages }" :aria-disabled="!canImages" aria-label="附图片" @click="canImages && pickImages()">
              <el-icon><Picture /></el-icon>
            </button>
          </el-tooltip>
          <el-tooltip v-if="models.length" :show-after="HOVER_DELAY" content="安全输入密码、账号：AI 只拿到代号，看不到内容" placement="top">
            <button type="button" class="chip" aria-label="安全输入密码" @click="secureOpen = true">
              <el-icon><Lock /></el-icon>
            </button>
          </el-tooltip>
          <el-popover v-if="models.length" v-model:visible="runbookOpen" placement="top-start" :width="340" trigger="click" :hide-after="0">
            <template #reference>
              <button type="button" class="chip" title="自定义运维模板（Runbooks）" aria-label="自定义运维模板">
                <span class="chip-text">模板{{ runbooks.length ? ` (${runbooks.length})` : '' }}</span>
              </button>
            </template>
            <div class="rb-panel">
              <div class="rb-list" v-if="runbooks.length">
                <div v-for="rb in runbooks" :key="rb.id" class="rb-row">
                  <button type="button" class="rb-run" :title="rb.prompt" @click="useRunbook(rb)">{{ rb.title }}</button>
                  <el-button text size="small" :icon="Delete" aria-label="删除模板" @click="removeRunbook(rb.id)" />
                </div>
              </div>
              <div v-else class="muted small">还没有自定义运维模板，可在下方添加常用巡检或排查指令。</div>
              <div class="rb-add">
                <el-input v-model="newRunbookTitle" size="small" placeholder="模板标题（如：排查 502）" maxlength="32" />
                <el-input v-model="newRunbookPrompt" type="textarea" :rows="2" size="small" placeholder="发送给 AI 的提示词…" />
                <el-button size="small" type="primary" :disabled="!newRunbookTitle.trim() || !newRunbookPrompt.trim()" @click="addRunbook">保存模板</el-button>
              </div>
            </div>
          </el-popover>
          <span class="spacer" />
          <span v-if="totalText" class="muted hint total">{{ totalText }}</span>
          <span v-else class="muted hint">Enter {{ running ? '排队' : '发送' }} · Shift+Enter 换行</span>
          <template v-if="running">
            <el-tooltip v-if="input.trim() || attachments.length" :show-after="HOVER_DELAY" content="加入排队（当前完成后自动发送）" placement="top">
              <el-button circle type="primary" plain :icon="Promotion" aria-label="加入排队" @click="queueCurrentInput" />
            </el-tooltip>
            <el-tooltip :show-after="HOVER_DELAY" content="停止" placement="top">
              <el-button circle type="danger" plain :icon="VideoPause" :loading="stopping" aria-label="停止 AI 回答" @click="stop" />
            </el-tooltip>
          </template>
          <el-button v-else circle type="primary" :icon="Promotion" aria-label="发送消息" :disabled="(!input.trim() && !attachments.length) || !!adding || !models.length || loadingConversation" @click="send()" />
        </div>
      </div>
    </div>
    <el-dialog v-model="secureOpen" title="安全输入" width="420px" append-to-body destroy-on-close>
      <div class="secure-dlg">
        <el-input v-model="secureLabel" size="small" placeholder="这是什么（只给你自己看，可不填），如 Redis 新密码" maxlength="40" aria-label="说明" />
        <SecretForm :fields="secureField" submit-text="插入代号" cancel-text="取消" @submit="addSecure" @cancel="secureOpen = false" />
        <div class="muted small">输入框里会插入一个代号，如 <span class="mono">{{ TOKEN_EXAMPLE }}</span>。照常写这句话（如「把 Redis 密码改成 代号」），AI 用代号做事，Ferry 执行时才换成你填的内容。</div>
      </div>
    </el-dialog>
  </el-drawer>
</template>

<style>
.pending-banner { display: flex; align-items: center; gap: 8px; padding: 8px 16px; border-bottom: 1px solid var(--el-color-warning-light-8); background: var(--el-color-warning-light-9); color: var(--el-color-warning-dark-2); font-size: 12px; }
.pending-banner > span { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.conversation-position { display: flex; align-items: center; justify-content: center; gap: 12px; padding-bottom: 6px; }
.copy-answer { opacity: .65; padding: 2px 0; height: 24px; }
.bot-answer:hover .copy-answer, .copy-answer:focus-visible { opacity: 1; }
/* 下拉菜单里当前选中的一项（菜单挂在 body 下，不能用 scoped） */
.el-dropdown-menu__item.chip-cur {
  --el-dropdown-menuItem-hover-color: var(--el-color-primary);
  color: var(--el-color-primary);
  font-weight: 600;
}
.chip-tip {
  font-size: 12px;
  padding: 4px 16px 6px;
}
.ai-drawer .el-drawer__body {
  padding: 0;
  display: flex;
  flex-direction: column;
  background: var(--ferry-surface);
  color: var(--el-text-color-regular);
}
.ai-drawer .el-drawer__header { padding: 10px 16px 8px; }
.ai-drawer .el-drawer__close-btn { top: 10px; right: 12px; }
.ai-history-popper.el-popper, .ai-access-popper.el-popper {
  box-sizing: border-box;
  max-width: calc(100vw - 24px);
}
/* 液态玻璃：标题栏、提示条、输入框浮在对话上，对话占满整个抽屉、从它们下面滚过（比下面 scoped 的规则多一个类，才能盖过它们） */
.ai-drawer.ai-glass .el-drawer__header { position: absolute; top: 0; left: 0; right: 0; z-index: 3; border-bottom: 0; }
.ai-drawer.ai-glass .el-drawer__body { position: relative; }
/* 阅读与输入区域保留最低磨砂和底色，高透明度时也不让对话文字干扰标题、输入内容。 */
.cg.ai-head-glass, .cg.composer-glass { --cg-blur: max(12px, calc(var(--cg-frost) * var(--cg-frost-k, 1) * var(--cg-blur-k, 1))); }
.cg.ai-head-glass { position: absolute; inset: 0; z-index: -1; --cg-frost: 18px; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / clamp(.8, calc(.92 * var(--cg-k, 1)), .98)), rgb(255 255 255 / clamp(.72, calc(.86 * var(--cg-k, 1)), .96))); box-shadow: 0 1px 0 rgb(16 24 40 / .06); }
html.dark .cg.ai-head-glass { --cg-fill: linear-gradient(180deg, rgb(24 30 44 / clamp(.84, calc(.94 * var(--cg-k, 1)), .98)), rgb(20 26 38 / clamp(.78, calc(.88 * var(--cg-k, 1)), .96))); box-shadow: 0 1px 0 rgb(0 0 0 / .4); }
html[data-theme="warm-paper"] .cg.ai-head-glass { --cg-fill: linear-gradient(180deg, rgb(252 248 240 / clamp(.84, calc(.94 * var(--cg-k, 1)), .98)), rgb(246 239 226 / clamp(.76, calc(.88 * var(--cg-k, 1)), .96))); box-shadow: 0 1px 0 rgb(68 52 32 / .08); }
html.dark[data-theme="warm-dusk"] .cg.ai-head-glass { --cg-fill: linear-gradient(180deg, rgb(34 28 23 / clamp(.86, calc(.94 * var(--cg-k, 1)), .98)), rgb(25 21 17 / clamp(.8, calc(.88 * var(--cg-k, 1)), .96))); }
html.dark[data-theme="dimmed-sage"] .cg.ai-head-glass { --cg-fill: linear-gradient(180deg, rgb(36 47 51 / clamp(.86, calc(.94 * var(--cg-k, 1)), .98)), rgb(29 38 42 / clamp(.8, calc(.88 * var(--cg-k, 1)), .96))); }
html.dark[data-theme="obsidian"] .cg.ai-head-glass { --cg-fill: linear-gradient(180deg, rgb(14 16 22 / clamp(.88, calc(.95 * var(--cg-k, 1)), .98)), rgb(9 10 14 / clamp(.82, calc(.9 * var(--cg-k, 1)), .97))); }
.ai-drawer.ai-glass .pending-banner { position: absolute; top: var(--ai-head, 0px); left: 0; right: 0; z-index: 2; }
.ai-drawer.ai-glass .ai-body { padding-top: calc(var(--ai-head, 0px) + var(--ai-banner, 0px) + 14px); padding-bottom: calc(var(--ai-input, 0px) + 4px); scroll-padding-top: calc(var(--ai-head, 0px) + var(--ai-banner, 0px)); }
.ai-drawer.ai-glass .ai-body::-webkit-scrollbar-track {
  margin-top: calc(var(--ai-head, 0px) + var(--ai-banner, 0px));
  margin-bottom: var(--ai-input, 0px);
}
.ai-drawer.ai-glass .ai-body::-webkit-scrollbar-thumb {
  background: color-mix(in srgb, var(--el-border-color) 75%, transparent) padding-box;
  border: 1px solid transparent;
  border-radius: 999px;
}
.ai-drawer.ai-glass .ai-input { position: absolute; left: 0; right: 0; bottom: 0; z-index: 2; pointer-events: none; }
.ai-drawer.ai-glass .ai-input > * { pointer-events: auto; }
/* 输入框下面和两侧的空隙：对话渐隐成抽屉底色，不让文字从输入框下面露出来；右侧留出滚动条槽位 */
.ai-drawer.ai-glass .ai-input::before { content: ''; position: absolute; inset: 45% 10px 0 0; z-index: -1; pointer-events: none; background: linear-gradient(to bottom, transparent, var(--el-drawer-bg-color, var(--el-bg-color)) 55%); }
.ai-drawer.ai-glass .composer { position: relative; isolation: isolate; background: transparent; border-color: transparent; }
.ai-drawer.ai-glass .composer:focus-within { border-color: color-mix(in srgb, var(--el-color-primary) 45%, transparent); }
.cg.composer-glass { position: absolute; inset: -1px; z-index: -1; --cg-frost: 16px; --cg-fill: linear-gradient(180deg, rgb(255 255 255 / clamp(.82, calc(.94 * var(--cg-k, 1)), .98)), rgb(255 255 255 / clamp(.76, calc(.9 * var(--cg-k, 1)), .96))); }
html.dark .cg.composer-glass { --cg-fill: linear-gradient(180deg, rgb(28 34 50 / clamp(.86, calc(.96 * var(--cg-k, 1)), .98)), rgb(22 28 42 / clamp(.8, calc(.92 * var(--cg-k, 1)), .97))); }
html[data-theme="warm-paper"] .cg.composer-glass { --cg-fill: linear-gradient(180deg, rgb(255 252 246 / clamp(.86, calc(.95 * var(--cg-k, 1)), .98)), rgb(248 242 230 / clamp(.78, calc(.9 * var(--cg-k, 1)), .96))); }
html.dark[data-theme="warm-dusk"] .cg.composer-glass { --cg-fill: linear-gradient(180deg, rgb(38 31 25 / clamp(.88, calc(.96 * var(--cg-k, 1)), .98)), rgb(28 23 19 / clamp(.82, calc(.92 * var(--cg-k, 1)), .97))); }
html.dark[data-theme="dimmed-sage"] .cg.composer-glass { --cg-fill: linear-gradient(180deg, rgb(40 52 57 / clamp(.88, calc(.96 * var(--cg-k, 1)), .98)), rgb(31 41 45 / clamp(.82, calc(.92 * var(--cg-k, 1)), .97))); }
html.dark[data-theme="obsidian"] .cg.composer-glass { --cg-fill: linear-gradient(180deg, rgb(18 21 28 / clamp(.88, calc(.96 * var(--cg-k, 1)), .98)), rgb(11 13 18 / clamp(.84, calc(.92 * var(--cg-k, 1)), .97))); }
.ai-drawer.ai-glass .conversation-position { pointer-events: none; }
.position-pill { display: inline-flex; align-items: center; gap: 12px; }
.ai-drawer.ai-glass .position-pill { gap: 10px; padding: 2px 6px 2px 14px; pointer-events: auto; }
.ai-drawer.ai-glass .edit-bar { padding: 6px 8px 6px 12px; }
.rb-panel { display: flex; flex-direction: column; gap: 8px; }
.rb-list { display: flex; flex-direction: column; gap: 4px; max-height: 180px; overflow: auto; }
.rb-row { display: flex; align-items: center; gap: 4px; }
.rb-run { flex: 1; text-align: left; border: 1px solid var(--ferry-stroke); background: var(--el-fill-color-lighter); color: var(--el-text-color-primary); border-radius: 6px; padding: 4px 8px; font-size: 12px; cursor: pointer; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.rb-run:hover { border-color: var(--el-color-primary); color: var(--el-color-primary); }
.rb-add { display: flex; flex-direction: column; gap: 6px; padding-top: 6px; border-top: 1px solid var(--ferry-stroke); }
</style>

<style scoped>
.ai-head {
  display: flex;
  flex-direction: column;
  width: 100%;
  min-width: 0;
  gap: 6px;
  container-type: inline-size;
}
.ai-main-row,
.ai-access-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 4px 12px;
}
.ai-main-row {
  min-height: 32px;
  padding-right: 38px;
}
.ai-title-row {
  display: flex;
  align-items: center;
  min-width: 0;
  gap: 8px;
}
.ai-title {
  flex: 0 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 16px;
  font-weight: 600;
  text-align: left;
  color: var(--el-text-color-primary);
}
.ai-title-row .el-tag { flex: none; }
.ai-actions,
.ai-tools,
.ai-permission {
  display: flex;
  align-items: center;
  gap: 6px;
}
.ai-actions { flex-shrink: 0; }
.ai-head .el-button {
  height: 30px;
  margin: 0;
  padding: 0 8px;
  border-radius: 8px;
  font-size: 13px;
}
.ai-tools {
  gap: 2px;
  padding-left: 6px;
  border-left: 1px solid var(--ferry-overlay-line);
}
.ai-tools .el-button {
  width: 30px;
  padding: 0;
  font-size: 15px;
}
.ai-access-row {
  flex-wrap: wrap;
  padding-top: 4px;
  border-top: 1px solid var(--ferry-overlay-line);
}
.ai-permission {
  flex-wrap: wrap;
  gap: 2px 12px;
  min-width: 0;
}
.ai-data-option {
  display: flex;
  align-items: center;
  min-width: 0;
  gap: 2px;
}
.ai-auto-label { display: inline-flex; align-items: center; gap: 5px; white-space: nowrap; }
.ai-auto-choices { display: grid; gap: 2px; }
.ai-auto-choices .el-checkbox { margin: 0; padding: 0 8px; }
.ai-auto-dot { display: inline-block; width: 7px; height: 7px; margin-right: 6px; border-radius: 50%; background: var(--el-color-warning); }
.ai-auto-dot.danger { background: var(--el-color-danger); }
.ai-disclosure,
.ai-info-button {
  display: inline-flex;
  align-items: center;
  min-height: 28px;
  border: 0;
  background: transparent;
  color: var(--el-text-color-secondary);
  font: inherit;
  font-size: 12px;
  cursor: pointer;
}
.ai-disclosure {
  gap: 5px;
  min-width: 0;
  max-width: min(32ch, 100%);
  margin-left: auto;
  padding: 0 2px;
  text-align: left;
}
.ai-info-button {
  flex: none;
  justify-content: center;
  width: 24px;
  padding: 0;
}
.ai-disclosure:hover,
.ai-info-button:hover { color: var(--el-text-color-primary); }
.ai-disclosure span {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.ai-disclosure .el-icon { flex: none; }
.ai-disclosure-copy {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 65vh;
  overflow: auto;
  overflow-wrap: anywhere;
  line-height: 1.55;
}
.ai-disclosure-copy p,
.ai-disclosure-copy ul { margin: 0; }
.ai-disclosure-copy ul { padding-left: 20px; }
@container (max-width: 430px) {
  .ai-main-row {
    flex-direction: column;
    align-items: stretch;
    padding-right: 0;
  }
  .ai-title-row {
    min-height: 32px;
    padding-right: 38px;
  }
  .ai-actions { flex-wrap: wrap; }
  .ai-disclosure { margin-left: 0; }
}
.spacer {
  flex: 1;
}
.small {
  font-size: 12px;
}
.ai-body-wrap {
  position: relative;
  flex: 1;
  min-width: 0;
  min-height: 0;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
.ai-fx-canvas {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  pointer-events: none;
  z-index: 1;
}
.ai-body {
  flex: 1;
  min-width: 0;
  min-height: 0;
  overflow: auto;
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ai-body.ai-panel-resizing {
  animation: ai-width-settle 150ms cubic-bezier(0.22, 1, 0.36, 1);
}
@keyframes ai-width-settle {
  from { opacity: 0.72; }
}
.ai-empty {
  margin: auto 0;
  text-align: center;
}
.examples {
  margin-top: 12px;
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  justify-content: center;
}
.examples .el-button {
  margin: 0;
}
.msg {
  line-height: 1.7;
  word-break: break-word;
}
.msg.user {
  align-self: flex-end;
  max-width: 85%;
  background: var(--el-color-primary-light-9);
  border-radius: 8px;
  padding: 8px 12px;
  white-space: pre-wrap;
}
.msg.err {
  color: var(--el-color-danger);
  white-space: pre-wrap;
}
.msg.bot {
  font-family: 'Segoe UI', 'Microsoft YaHei UI', 'PingFang SC', -apple-system, sans-serif;
  font-size: 14px;
  line-height: 1.8;
  text-rendering: optimizeLegibility;
}
.bot-answer { min-width: 0; }
.msg.bot > :deep(:first-child) {
  margin-top: 0;
}
.msg.bot > :deep(:last-child) {
  margin-bottom: 0;
}
.msg.bot :deep(p) {
  margin: 6px 0;
}
.msg.bot :deep(h1),
.msg.bot :deep(h2),
.msg.bot :deep(h3),
.msg.bot :deep(h4),
.msg.bot :deep(h5),
.msg.bot :deep(h6) {
  margin: 12px 0 6px;
  font-weight: 600;
  line-height: 1.4;
}
.msg.bot :deep(h1) {
  font-size: 18px;
}
.msg.bot :deep(h2) {
  font-size: 16px;
}
.msg.bot :deep(h3),
.msg.bot :deep(h4),
.msg.bot :deep(h5),
.msg.bot :deep(h6) {
  font-size: 14px;
}
.msg.bot :deep(ul),
.msg.bot :deep(ol) {
  margin: 6px 0;
  padding-left: 22px;
}
.msg.bot :deep(li) {
  margin: 2px 0;
}
.msg.bot :deep(li > p) {
  margin: 2px 0;
}
.msg.bot :deep(blockquote) {
  margin: 6px 0;
  padding: 2px 12px;
  border-left: 3px solid var(--el-border-color);
  color: var(--el-text-color-secondary);
}
.msg.bot :deep(hr) {
  border: none;
  border-top: 1px solid var(--el-border-color-lighter);
  margin: 10px 0;
}
.msg.bot :deep(a) {
  color: var(--el-color-primary);
  text-decoration: none;
  cursor: pointer;
}
.msg.bot :deep(a:hover) {
  text-decoration: underline;
}
.msg.bot :deep(code) {
  /* 显式选择屏幕等宽字体，避免通用 monospace 在 Windows 上回退到细碎的字形。 */
  font-family: 'Cascadia Mono', Consolas, 'SFMono-Regular', Menlo, Monaco, 'Liberation Mono', 'Microsoft YaHei UI', monospace;
  font-size: .92em;
  font-weight: 400;
  font-variant-ligatures: none;
  letter-spacing: 0;
  color: inherit;
  background: color-mix(in srgb, var(--el-text-color-secondary) 9%, var(--ferry-surface));
  padding: 1px 4px;
  border-radius: 4px;
  -webkit-box-decoration-break: clone;
  box-decoration-break: clone;
}
.msg.bot :deep(.code-block) {
  margin: 8px 0;
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  overflow: hidden;
  background: var(--el-fill-color-light);
}
.msg.bot :deep(.code-head) {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 4px 10px;
  border-bottom: 1px solid var(--ferry-stroke);
  background: color-mix(in srgb, var(--el-fill-color) 65%, transparent);
  font-size: 12px;
}
.msg.bot :deep(.code-lang) {
  color: var(--el-text-color-secondary);
  font-family: 'Cascadia Mono', Consolas, monospace;
}
.msg.bot :deep(.code-copy) {
  border: 0;
  background: transparent;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  cursor: pointer;
  padding: 1px 6px;
  border-radius: 4px;
  transition: color 0.15s, background 0.15s;
}
.msg.bot :deep(.code-copy:hover) {
  color: var(--el-text-color-primary);
  background: var(--el-fill-color);
}
.msg.bot :deep(.code-copy.copied) {
  color: var(--el-color-success);
}
.msg.bot :deep(.code-block pre) {
  margin: 0;
  border: 0;
  border-radius: 0;
  background: transparent;
}
.msg.bot :deep(pre) {
  background: var(--el-fill-color-light);
  border: 1px solid var(--ferry-stroke);
  padding: 10px 12px;
  border-radius: 8px;
  overflow: auto;
  margin: 6px 0;
  line-height: 1.65;
}
.msg.bot :deep(pre code) {
  background: none;
  padding: 0;
  font-size: 13px;
  white-space: pre;
}
.msg.bot :deep(.table-wrap) {
  overflow-x: auto;
  max-width: 100%;
  margin: 10px 0;
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  background: var(--ferry-surface);
}
.msg.bot :deep(table) {
  width: 100%;
  border-collapse: collapse;
  font-size: inherit;
  line-height: 1.7;
}
.msg.bot :deep(th),
.msg.bot :deep(td) {
  border: 0;
  border-bottom: 1px solid var(--ferry-stroke);
  padding: 8px 12px;
  text-align: left;
  vertical-align: top;
}
.msg.bot :deep(th) {
  background: var(--el-fill-color-light);
  font-weight: 600;
  white-space: nowrap;
}
.msg.bot :deep(tbody tr:last-child td) {
  border-bottom: 0;
}
.user-row {
  align-self: flex-end;
  max-width: 85%;
  display: flex;
  align-items: flex-start;
  gap: 2px;
}
.user-row .msg.user {
  max-width: none;
}
.user-actions {
  display: flex;
  align-items: center;
  gap: 0;
  margin-top: 4px;
}
.edit-btn {
  opacity: 0;
  padding: 4px;
  margin: 0;
  transition: opacity 0.15s;
}
.user-row:hover .edit-btn,
.user-row:focus-within .edit-btn {
  opacity: 1;
}
.bot-foot {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 4px 10px;
  margin-top: 2px;
}
.usage-inline {
  margin-left: auto;
}
.msg.err,
.msg.stopped {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  padding: 8px 12px;
  border-radius: 8px;
}
.msg.err {
  background: var(--el-color-danger-light-9);
  border: 1px solid var(--el-color-danger-light-7);
}
.msg.stopped {
  color: var(--el-text-color-secondary);
  background: var(--el-fill-color-light);
  border: 1px solid var(--ferry-stroke);
  font-size: 13px;
}
.err-text {
  flex: 1 1 auto;
  min-width: 0;
  white-space: pre-wrap;
}
.err-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex: none;
}
.tool-group {
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  padding: 7px 12px;
  font-size: 13px;
  background: var(--el-fill-color-lighter);
}
.tool-group-head {
  display: flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
  color: var(--el-text-color-secondary);
  user-select: none;
  border-radius: 4px;
}
.tool-group-head:hover {
  color: var(--el-text-color-primary);
}
.tool-group-head:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: 2px;
}
.tool-group-ok {
  color: var(--el-color-success);
}
.tool-group-title {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.tool-group-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 8px;
  padding-top: 8px;
  border-top: 1px solid var(--ferry-stroke);
}
.tool.compact {
  padding: 6px 10px;
  background: var(--ferry-surface);
}
.tool-dur {
  flex: none;
  margin-left: auto;
}
.out-wrap {
  margin: 6px 0 2px;
  border: 1px solid var(--ferry-stroke);
  border-radius: 6px;
  overflow: hidden;
  background: var(--ferry-surface);
}
.out-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 3px 10px;
  border-bottom: 1px solid var(--ferry-stroke);
  background: var(--el-fill-color-lighter);
}
.out-copy {
  border: 0;
  background: transparent;
  color: var(--el-text-color-secondary);
  font-size: 12px;
  cursor: pointer;
  padding: 1px 6px;
  border-radius: 4px;
}
.out-copy:hover {
  color: var(--el-text-color-primary);
  background: var(--el-fill-color);
}
.out-wrap .tool-out {
  margin: 0;
  border: 0;
  border-radius: 0;
}
.unlock-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 6px;
}
.reject-reason-box {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 8px;
}
.queue-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--el-text-color-regular);
  background: var(--el-fill-color-light);
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  padding: 4px 8px 4px 10px;
  margin-bottom: 6px;
}
.queue-text {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.msg.user.editing {
  outline: 2px solid var(--el-color-primary-light-5);
}
.think {
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.think-head {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  cursor: pointer;
}
.think-body {
  margin: 4px 0 0 6px;
  padding-left: 10px;
  border-left: 2px solid var(--el-border-color);
  white-space: pre-wrap;
  max-height: 240px;
  overflow: auto;
  line-height: 1.6;
}
.think-body.live {
  max-height: 96px;
  overflow: hidden;
  display: flex;
  flex-direction: column;
  justify-content: flex-end;
  -webkit-mask-image: linear-gradient(to bottom, transparent 0, #000 36px);
  mask-image: linear-gradient(to bottom, transparent 0, #000 36px);
}
.think-body.live > div {
  flex-shrink: 0;
}
.usage {
  font-size: 12px;
  align-self: flex-start;
  margin-top: -4px;
}
.edit-bar {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  color: var(--el-color-primary);
  margin-bottom: 6px;
}
.hint.total {
  max-width: 220px;
  overflow: hidden;
  text-overflow: ellipsis;
}
.tool {
  min-width: 0;
  border: 1px solid var(--ferry-stroke);
  border-radius: 8px;
  padding: 10px 12px;
  font-size: 13px;
  background: var(--el-fill-color-light);
}
.tool.bad {
  border-color: var(--el-color-danger-light-5);
}
.tool-head {
  display: flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
  color: var(--el-text-color-regular);
}
.tool .cmd {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.purpose {
  margin: 4px 0 0 20px;
}
.tool-out {
  margin: 6px 0 2px;
  max-height: 320px;
  overflow: auto;
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-all;
  background: var(--ferry-surface);
  border: 1px solid var(--ferry-stroke);
  padding: 10px 12px;
  border-radius: 6px;
}
.tool.change {
  border-color: var(--el-color-primary-light-7);
}
.tool.ask {
  border-color: var(--el-color-warning);
  background: var(--el-color-warning-light-9);
}
.tool.danger.ask {
  border-color: var(--el-color-danger);
  background: var(--el-color-danger-light-9);
}
.tool-head .cmd {
  min-width: 0;
}
.warn {
  color: var(--el-color-warning);
}
.tool.danger .warn {
  color: var(--el-color-danger);
}
.confirm {
  margin: 8px 0 2px 20px;
}
.confirm-title {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.once {
  margin-top: 4px;
}
.confirm .detail {
  max-height: 360px;
}
.detail .add {
  color: var(--el-color-success);
}
.detail .del {
  color: var(--el-color-danger);
}
.confirm-btns {
  margin-top: 8px;
  display: flex;
  gap: 8px;
  flex-wrap: wrap;
}
.confirm-btns .el-button {
  margin: 0;
}
.confirm-batch {
  margin-top: 6px;
  padding: 6px 8px;
  border-radius: 6px;
  border: 1px solid var(--el-color-primary-light-7);
  background: var(--el-color-primary-light-9);
}
.confirm-batch-title {
  font-size: 12px;
  font-weight: 600;
  margin-bottom: 4px;
  color: var(--el-text-color-primary);
}
.confirm-batch-targets {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 6px;
}
.scope {
  margin-top: 4px;
}
.decision {
  margin: 2px 0 0 20px;
}
.decision.no {
  color: var(--el-color-danger);
}
.hist-panel {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.hist-search { margin: 0; }
/* 首次读取、刷新、空列表与搜索共用稳定的可视区域，不让弹层缩小后再撑开。 */
.hist-content {
  height: min(320px, calc(100dvh - 240px));
  min-height: 80px;
  overflow: auto;
  overscroll-behavior: contain;
  scrollbar-gutter: stable;
}
.hist-empty {
  box-sizing: border-box;
  height: 100%;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 10px;
  padding: 20px 12px;
  text-align: center;
}
.hist-status {
  height: 24px;
  display: flex;
  align-items: center;
  gap: 8px;
  line-height: 20px;
}
.hist-status-text {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
}
.hist {
  margin: 0;
  padding: 2px;
}
.hist-row {
  box-sizing: border-box;
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 60px;
  padding: 10px 8px;
  border-radius: 10px;
  cursor: pointer;
}
.hist-row:hover {
  background: var(--el-fill-color-light);
}
.hist-row.cur {
  background: var(--el-color-primary-light-9);
}
.hist-main {
  flex: 1;
  min-width: 0;
}
.hist-title {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-primary);
}
.hist-pending {
  color: var(--el-color-warning);
}
.thinking {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
}
.ai-input {
  padding: 8px 16px 14px;
}
.composer {
  container-type: inline-size;
  border: 1px solid var(--el-border-color);
  border-radius: 12px;
  background: var(--el-fill-color-blank);
  padding: 8px 10px 8px 12px;
  transition:
    border-color 0.2s,
    box-shadow 0.2s;
}
.composer:focus-within {
  border-color: var(--el-color-primary);
  box-shadow: 0 0 0 3px var(--el-color-primary-light-9);
}
.composer.disabled {
  background: var(--el-fill-color-lighter);
}
/* 输入框本身不要边框和背景，融进外面的框 */
.composer-text :deep(.el-textarea__inner) {
  box-shadow: none !important;
  background: transparent !important;
  padding: 2px 0;
  line-height: 1.6;
}
.composer-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 6px;
}
/* 模型、思考强度：小圆角的「标签」，宽度随文字 */
.chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 26px;
  padding: 0 8px 0 10px;
  border: 0;
  border-radius: 13px;
  background: var(--el-fill-color-light);
  color: var(--el-text-color-regular);
  font-size: 12px;
  cursor: pointer;
  outline: none;
  transition: background 0.2s;
}
.chip:hover {
  background: var(--el-fill-color);
}
.chip.off {
  opacity: 0.6;
  cursor: not-allowed;
}
.chip .el-icon {
  color: var(--el-text-color-secondary);
}
.chip-text {
  max-width: 150px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.chip-arrow {
  font-size: 11px;
}
.hint {
  font-size: 12px;
  white-space: nowrap;
}
.composer-bar .el-button {
  margin: 0;
}
@container (max-width: 620px) {
  .hint {
    display: none;
  }
  .chip-text {
    max-width: 118px;
  }
}
/* 附的图片：输入框上面一排缩略图；消息里的显示在文字上面 */
.composer.over {
  border-color: var(--el-color-primary);
  border-style: dashed;
}
.secure-dlg {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.attach {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-bottom: 6px;
}
.attach-item {
  position: relative;
  width: 56px;
  height: 56px;
}
.attach-img {
  width: 56px;
  height: 56px;
  border-radius: 6px;
  border: 1px solid var(--el-border-color-lighter);
  display: block;
}
.attach-x {
  position: absolute;
  top: -6px;
  right: -6px;
  width: 18px;
  height: 18px;
  padding: 0;
  border: 0;
  border-radius: 50%;
  background: var(--el-text-color-secondary);
  color: var(--el-bg-color);
  display: flex;
  align-items: center;
  justify-content: center;
  font-size: 11px;
  cursor: pointer;
}
.attach-x:hover {
  background: var(--el-color-danger);
}
.attach-loading {
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 6px;
  background: var(--el-fill-color-light);
}
.warn-line {
  color: var(--el-color-warning);
}
.msg-imgs {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 4px;
}
.msg-img {
  width: 96px;
  height: 72px;
  border-radius: 6px;
  display: block;
  cursor: zoom-in;
}
</style>

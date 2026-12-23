<script setup lang="ts">
// 编程软件（经 ferry mcp）请求部署、启停、回滚、启停 Ferry 装的软件、改防火墙、断开 SSH 连接、现在备份、新建项目时弹出确认。同意后由桌面版当作普通任务执行（任务面板里看得到、能停止），
// 进展和结果交回编程软件。执行的命令按请求里的操作、目标、应用在这里拼，不用请求方给的命令。
// 一直挂着 ferry mcp-approvals 收请求；ferry serve 重启后重新挂上。
//
// 这里还记着（只在这次打开 Ferry 期间）：
//   - 拒绝过的：同一个请求 2 分钟内再来直接拒绝；选了「这次连接不再接受」的，这次连接的请求都直接拒绝
//   - 改数据库（非高危）：用户可选「5 分钟内本次连接相同 SQL 自动放行」，仅记在本次打开 Ferry 的内存里
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { ElDescriptions, ElDescriptionsItem, ElMessage, ElNotification } from 'element-plus'
import 'element-plus/es/components/descriptions/style/css'
import 'element-plus/es/components/descriptions-item/style/css'
import { getCurrentWindow, UserAttentionType } from '@tauri-apps/api/window'
import { call, ferry, type FerryLine, type Running } from '../ferry'
import { isTauri } from '../platform'
import { addProject, currentPath, noteConfigWritten, notifyUser, startTask, type Task } from '../state'
import {
  canAutoApproveSameSql,
  dbTargetKey,
  filterBatchRequest,
  isMultiTargetDbReq,
  peerTargetLabel,
  SameSqlGrantStore,
  sameSqlPeers,
  targetDisplayOf,
  type McpDBTarget,
} from '../mcpApprovals'
import SecretForm, { type SecretField, type SecretValue } from './SecretForm.vue'

interface McpRequest {
  id: string
  time: string
  session?: string
  client?: string
  action:
    | 'deploy' | 'start' | 'stop' | 'restart' | 'rollback' | 'sw-start' | 'sw-stop' | 'sw-restart' | 'port-open' | 'port-close' | 'fw-enable' | 'ssh-kick' | 'backup-run' | 'create'
    | 'exec' | 'write-file' | 'patch-file' | 'install' | 'tpl-save' | 'secret' | 'sw-upgrade' | 'sw-restore' | 'sw-backup' | 'sw-config-edit' | 'db-exec' | 'config-edit'
    | 'run-job' | 'backup-fetch' | 'upload-file'
  project: string
  config: string
  target: string
  host: string
  apps?: string[]
  skipBuild?: boolean
  /** deploy 的可选项：全量上传、失败不自动回滚、不自动修正权限，以及这次保留的文件 */
  full?: boolean
  noRollback?: boolean
  keepPerms?: boolean
  keep?: Record<string, { path: string; shared?: boolean }[]>
  /** deploy 到多台：全部服务器（按切换的顺序）和切换方式（不填 = 用 ferry.yaml 的 rollout） */
  targets?: string[]
  batch?: number
  canary?: number
  observeSec?: number
  onFailure?: string
  to?: string
  software?: string
  /** port-*：放行 / 关闭的端口，如 8080/tcp */
  port?: string
  /** fw-enable：打开防火墙前先放行的端口；打开后重启 Docker */
  allow?: string[]
  restartDocker?: boolean
  /** ssh-kick：要断开的 SSH 连接 */
  pids?: number[]
  /** backup-run：备份哪一项（空 = 全部） */
  backup?: string
  /** create：向导的内容（原样交给 ferry create）与按它生成的 ferry.yaml（桌面版这边生成的） */
  spec?: unknown
  content?: string
  /** exec、write-file、install、tpl-save：用服务器助手的工具执行（tool + input）；detail 是 Ferry 按参数算出的确认内容。
   *  config-edit：input 是要做的修改（交给 ferry config-edit，带着确认时的原文摘要 base），detail 是差异 */
  tool?: string
  input?: Record<string, unknown>
  danger?: string
  aiState?: string
  aiScope?: string
  /** secret：让用户填的项（值只交给 Ferry，编程软件只拿到代号） */
  fields?: SecretField[]
  /** 用户已经在编程软件里确认了（由桌面端 Hub 验完预检令牌后置位）：不再弹窗、不抢焦点，静默进任务面板执行 */
  clientConfirmed?: boolean
  confirmChannel?: string
  confirmNote?: string
  detail?: string[]
  reason?: string
  /** db-exec：在数据库连接 db（dbName 是名称）的库 database 里执行 stmts；多库批量时列在 dbTargets 中 */
  db?: string
  dbName?: string
  dbKind?: string
  dbCheck?: string
  dbEstimate?: string
  dbEstimateMax?: number
  database?: string
  stmts?: string[]
  dbTargets?: McpDBTarget[]
}

const TIMEOUT_MS = 5 * 60 * 1000
const REJECT_REPEAT_MS = 2 * 60 * 1000
const VERBS: Record<string, string> = {
  deploy: '部署',
  start: '启动',
  stop: '停止',
  restart: '重启',
  rollback: '回滚',
  'sw-start': '启动软件',
  'sw-stop': '停止软件',
  'sw-restart': '重启软件',
  'port-open': '放行端口',
  'port-close': '关闭端口',
  'upload-file': '上传文件',
  'fw-enable': '打开防火墙',
  'ssh-kick': '断开 SSH 连接',
  'backup-run': '现在备份',
  create: '新建项目',
  exec: '执行命令',
  'write-file': '写文件',
  'patch-file': '局部修改文件',
  install: '安装软件',
  'tpl-save': '保存软件模板',
  secret: '填写密码',
  'sw-upgrade': '升级软件',
  'sw-restore': '恢复软件',
  'sw-backup': '设置数据备份',
  'sw-config-edit': '改软件配置',
  'db-exec': '改数据库',
  'config-edit': '改项目配置',
  'run-job': '现在运行定时任务',
  'backup-fetch': '取回异地的备份',
}
// 用服务器助手的工具执行的操作：确认内容按命令、差异整块显示，每次都要确认
const AI_ACTIONS = ['exec', 'write-file', 'patch-file', 'install', 'tpl-save', 'sw-upgrade', 'sw-restore', 'sw-backup', 'sw-config-edit', 'run-job', 'backup-fetch', 'upload-file']
const isAI = (r: McpRequest) => AI_ACTIONS.includes(r.action)
const isDB = (r: McpRequest) => r.action === 'db-exec'
const isCfg = (r: McpRequest) => r.action === 'config-edit'
const cfgLocal = (r: McpRequest) => isCfg(r) && r.input?.scope === 'local'
// 确认内容整块显示（命令、差异、SQL）
const isBlock = (r: McpRequest) => isAI(r) || isDB(r) || isCfg(r)

const queue = ref<McpRequest[]>([])
const current = computed(() => queue.value[0])
// 关闭动画期间还显示刚才那个请求（不然框里先空了）
const shown = ref<McpRequest>()
// 多库批量确认时用户勾选的子集（默认全选）
const selectedDbKeys = ref<string[]>([])
const selectedDbSet = computed(() => new Set(selectedDbKeys.value))
const isBatchDB = (r: McpRequest | undefined) => !!r && isMultiTargetDbReq(r)
const batchApproveDisabled = computed(() => isBatchDB(shown.value) && selectedDbKeys.value.length === 0)
// 方案 2a：队列里同会话、相同 SQL/命令且风险等级一致的单库排队请求
const sameSqlBatch = computed(() => sameSqlPeers(current.value, queue.value))
watch(
  () => sameSqlBatch.value.map((p) => p.id).join(','),
  (nextIds, prevIds) => {
    if (prevIds && nextIds && nextIds !== prevIds && current.value) {
      armSwitchGuard()
    }
  },
)
// 方案 2b：非高危 db-exec 才允许 5 分钟同 SQL 自动放行
const canAllowSameSql = computed(() => !!shown.value && canAutoApproveSameSql(shown.value))

watch(current, (r) => {
  if (r) {
    if (shown.value && shown.value.id !== r.id) armSwitchGuard()
    shown.value = r
    if (isMultiTargetDbReq(r)) {
      selectedDbKeys.value = r.dbTargets!.map((t) => dbTargetKey(t))
      estimate.value = null
    } else {
      selectedDbKeys.value = []
      if (isDB(r)) void estimateRows(r)
    }
  }
})

// 改数据库：用 EXPLAIN 估算 UPDATE、DELETE 会影响多少行（不执行，几秒内估不出来就算了）
const estimate = ref<{ id: string; text: string; max: number; error?: string; busy?: boolean } | null>(null)
async function estimateRows(r: McpRequest) {
  estimate.value = null
  if (r.dbEstimate) {
    estimate.value = { id: r.id, text: r.dbEstimate, max: r.dbEstimateMax ?? 0 }
    return
  }
  if (!['mysql', 'postgres'].includes(r.dbKind ?? '') || !r.db || !(r.stmts ?? []).some((x) => /\b(UPDATE|DELETE)\b/i.test(x))) return
  estimate.value = { id: r.id, text: '', max: 0, busy: true }
  try {
    const x = await call<{ estimates: { rows: number }[]; text: string; candidates: number }>(['db', 'estimate', r.db, r.database ?? ''], { FERRY_DB_REQ: JSON.stringify({ stmts: r.stmts ?? [] }) })
    if (estimate.value?.id !== r.id) return
    estimate.value = x.candidates ? { id: r.id, text: x.text, max: Math.max(0, ...x.estimates.map((e) => e.rows)) } : null
  } catch (e) {
    if (estimate.value?.id === r.id) estimate.value = { id: r.id, text: '', max: 0, error: (e as Error).message }
  }
}
const deciding = ref(false)
const SWITCH_GUARD_MS = 500
const switchGuardActive = ref(false)
let switchGuardTimer: number | undefined
function armSwitchGuard() {
  switchGuardActive.value = true
  window.clearTimeout(switchGuardTimer)
  switchGuardTimer = window.setTimeout(() => {
    switchGuardActive.value = false
    switchGuardTimer = undefined
  }, SWITCH_GUARD_MS)
}
const now = ref(Date.now())
const left = computed(() => {
  if (!current.value) return ''
  const ms = new Date(current.value.time).getTime() + TIMEOUT_MS - now.value
  if (ms <= 0) return '已超时'
  const s = Math.ceil(ms / 1000)
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')} 后自动拒绝`
})

const rejected = new Map<string, number>() // 拒绝的时间
const blocked = new Set<string>() // 不再接受请求的连接
const sameSqlGrants = new SameSqlGrantStore() // 方案 2b：5 分钟内同会话相同非高危 SQL 自动放行
const watchers = new Map<number, () => void>() // 执行中的任务：步骤变了就报给编程软件
const runningTasks = new Map<string, Task>() // MCP 请求 ID → 运行中的桌面任务（支持从 MCP 侧停止）
const keyOf = (r: McpRequest) =>
  [
    r.session,
    r.config,
    r.target,
    (r.targets ?? []).join(','),
    r.action,
    (r.apps ?? []).join(','),
    r.software,
    r.port,
    (r.allow ?? []).join(','),
    (r.pids ?? []).join(','),
    r.backup,
    r.db,
    r.database,
    (r.dbTargets ?? []).map((t) => dbTargetKey(t)).join(','),
    r.onFailure,
    (r.stmts ?? []).join('\n'),
    r.tool,
    r.input ? JSON.stringify(r.input) : '',
    r.spec ? JSON.stringify(r.spec) : '',
  ].join('|')
const clientOf = (r: McpRequest) => r.client || '编程软件'
const channelLabel = (ch?: string) =>
  ch === 'mcp-app' ? '编程软件卡片确认' : ch === 'elicitation' ? '编程软件表单确认' : ch === 'two-step' ? '编程软件两段式确认' : '客户端确认'
const viaOf = (r: McpRequest) => (r.clientConfirmed ? `${clientOf(r)} · MCP（${channelLabel(r.confirmChannel)}）` : `${clientOf(r)} · MCP`)
const titleOf = (r: McpRequest) => {
  if (isDB(r)) {
    const unit = r.dbKind === 'redis' ? '命令' : r.dbKind === 'mongodb' ? '操作' : '语句'
    if (isMultiTargetDbReq(r)) return `批量改数据库 ${r.dbTargets!.length} 个库（${r.stmts?.length ?? 0} 条${unit}）`
    return `${VERBS[r.action]} ${r.dbName ?? ''}（${r.stmts?.length ?? 0} 条${unit}）`
  }
  if (r.action === 'create') return `新建项目 ${r.project}`
  if (isCfg(r)) return cfgLocal(r) ? '改这台电脑的本机设置' : '改项目配置 ferry.yaml'
  if (r.action.startsWith('sw-')) return `${VERBS[r.action]} ${r.software ?? String(r.input?.name ?? '')}`
  if (r.action.startsWith('port-')) return `${VERBS[r.action]} ${r.port ?? ''}`
  if (r.action === 'fw-enable') return VERBS[r.action]
  if (r.action === 'ssh-kick') return `${VERBS[r.action]}（PID ${(r.pids ?? []).join('、')}）`
  if (r.action === 'backup-run') return `${VERBS[r.action]} ${r.backup || '全部'}`
  if (r.action === 'write-file' || r.action === 'patch-file') return `${VERBS[r.action]} ${String(r.input?.path ?? '')}`
  if (r.action === 'sw-config-edit') return `${VERBS[r.action]} ${String(r.input?.instance || r.input?.unit || r.input?.container || r.input?.id || '')}`
  if (r.action === 'run-job') return `${VERBS[r.action]} ${String(r.input?.app ?? '')}`
  if (r.action === 'backup-fetch') return `${VERBS[r.action]} ${String(r.input?.file ?? '')}`
  if (r.action === 'upload-file') return `${VERBS[r.action]} ${(r.input?.locals as string[] | undefined)?.length ?? 0} 个文件`
  if (r.action === 'install') return `${VERBS[r.action]} ${String(r.input?.template || '（自定义模板）')}`
  if (r.action === 'secret') return `${VERBS[r.action]}：${(r.fields ?? []).map((f) => f.label).join('、')}`
  if (isAI(r)) return VERBS[r.action]
  return `${VERBS[r.action] ?? r.action} ${(r.apps ?? []).join('、')}`
}

let running: Running<unknown> | undefined
let stopped = false
let retry: number | undefined

function subscribe() {
  if (stopped) return
  running = ferry(['mcp-approvals'], (l) => {
    const line = l as unknown as Record<string, unknown>
    if (l.kind === 'mcp-request') arrive(line as unknown as McpRequest)
    else if (l.kind === 'mcp-gone') {
      const prevHeadId = queue.value[0]?.id
      queue.value = queue.value.filter((r) => r.id !== line.id)
      const nextHeadId = queue.value[0]?.id
      if (prevHeadId && prevHeadId !== nextHeadId) armSwitchGuard()
    }
    else if (l.kind === 'mcp-cancel') {
      const id = String(line.id ?? '')
      runningTasks.get(id)?.kill?.()
    } else if (l.kind === 'mcp-unblock') {
      const sess = String(line.session ?? '')
      if (sess) {
        blocked.delete(sess)
        sameSqlGrants.revokeSession(sess)
      }
    }
  })
  running.done.then(() => {
    queue.value = []
    if (!stopped) retry = window.setTimeout(subscribe, 3000)
  })
}

async function arrive(r: McpRequest) {
  const session = r.session ?? ''
  if (session && blocked.has(session)) {
    await reply(r, false, `用户已拒绝 ${clientOf(r)} 这次连接的所有改动请求`)
    return
  }
  if (r.clientConfirmed) {
    // 用户已经在编程软件里确认，且桌面端 Hub 已验完一次性预检令牌：不弹窗、不抢焦点，直接静默进任务面板执行
    const note = r.confirmNote || `用户已在 ${clientOf(r)} 里确认（${channelLabel(r.confirmChannel)}）`
    if (await reply(r, true, note)) {
      execute(r, { openDrawer: false })
      const where = targetDisplayOf(r)
      ElNotification({
        type: 'info',
        title: `${clientOf(r)} 请求的操作开始执行`,
        message: `${titleOf(r)}${where ? '（' + where + '）' : ''}：已在编程软件里确认，可在任务面板查看或停止`,
        duration: 5000,
      })
    }
    return
  }
  const nowMs = Date.now()
  for (const [k, ts] of rejected) {
    if (nowMs - ts >= REJECT_REPEAT_MS) rejected.delete(k)
  }
  const last = rejected.get(keyOf(r))
  if (last && nowMs - last < REJECT_REPEAT_MS) {
    await reply(r, false, '2 分钟内刚拒绝过同样的请求')
    return
  }
  if (sameSqlGrants.hasValid(r, nowMs)) {
    const note = '已按 5 分钟内同连接相同 SQL 授权自动同意'
    if (await reply(r, true, note)) {
      execute(r, { openDrawer: false })
      const where = targetDisplayOf(r)
      ElNotification({
        type: 'info',
        title: '已自动放行相同的数据库修改',
        message: `${titleOf(r)}${where ? '（' + where + '）' : ''}：命中 5 分钟内相同 SQL 授权`,
        duration: 4000,
      })
    }
    return
  }
  queue.value.push(r)
  attention()
  const where = targetDisplayOf(r)
  notifyUser(`${clientOf(r)} 请求改动服务器`, `${titleOf(r)}${where ? '（' + where + '）' : ''}：到 Ferry 里同意或拒绝，5 分钟内有效`, true)
}

async function attention() {
  if (!isTauri) return
  try {
    const w = getCurrentWindow()
    await w.unminimize()
    await w.show()
    await w.setFocus()
    await w.requestUserAttention(UserAttentionType.Critical)
  } catch {
    // 拿不到焦点也没关系：确认框已经显示
  }
}

/** 把决定交回去；请求已经不在了（超时、编程软件取消了）时返回 false。 */
async function reply(r: McpRequest, approve: boolean, note = '', blockSession = false): Promise<boolean> {
  try {
    await call([
      'mcp-decide',
      r.id,
      approve ? 'approve' : 'reject',
      ...(note ? ['--note', note] : []),
      ...(!approve && blockSession ? ['--block'] : []),
    ])
    return true
  } catch (e) {
    ElMessage.warning((e as Error).message)
    return false
  }
}

async function drainGrantedQueuedPeers(excludeId: string) {
  const matched = queue.value.filter((x) => x.id !== excludeId && sameSqlGrants.hasValid(x))
  if (matched.length === 0) return
  const doneIds = new Set<string>()
  for (const peer of matched) {
    if (!queue.value.some((q) => q.id === peer.id)) continue
    if (peer.session && blocked.has(peer.session)) continue
    if (!sameSqlGrants.hasValid(peer)) continue
    doneIds.add(peer.id)
    if (await reply(peer, true, '已按 5 分钟内同连接相同 SQL 授权自动同意')) {
      execute(peer)
    }
  }
  if (doneIds.size > 0) {
    queue.value = queue.value.filter((x) => !doneIds.has(x.id))
  }
}

async function decide(approve: boolean, blockSession = false, allowSameSql = false, expectedId?: string) {
  const r = current.value
  if (!r || deciding.value || switchGuardActive.value) return
  if (!expectedId || r.id !== expectedId) return
  if (!shown.value || r.id !== shown.value.id) return
  if (approve && isMultiTargetDbReq(r) && selectedDbKeys.value.length === 0) {
    ElMessage.warning('请至少勾选一个要执行的数据库')
    return
  }
  deciding.value = true
  try {
    if (approve) {
      let execReq = r
      const notes: string[] = []
      if (isMultiTargetDbReq(r)) {
        execReq = filterBatchRequest(r, selectedDbSet.value)
        const total = r.dbTargets!.length
        const kept = execReq.dbTargets?.length ?? 0
        if (kept < total) notes.push(`用户仅勾选执行 ${kept}/${total} 个数据库`)
      }
      const willGrant = allowSameSql && canAutoApproveSameSql(execReq)
      if (willGrant) notes.push('5 分钟内本次连接目标库相同 SQL 自动放行')
      if (await reply(r, true, notes.join('；'))) {
        execute(execReq)
        if (willGrant && sameSqlGrants.grant(execReq)) {
          await drainGrantedQueuedPeers(r.id)
        }
      }
    } else {
      rejected.set(keyOf(r), Date.now())
      if (blockSession && r.session) {
        blocked.add(r.session)
        sameSqlGrants.revokeSession(r.session)
      }
      await reply(r, false, blockSession ? `你在 Ferry 里拒绝了，并且不再接受 ${clientOf(r)} 这次连接的改动请求` : '', blockSession)
    }
  } finally {
    queue.value = queue.value.filter((x) => x.id !== r.id)
    deciding.value = false
  }
}

/** 方案 2a：合并同意队列里同会话、相同 SQL/命令的全部排队请求（仅限点击瞬间界面已展示的请求集合）。 */
async function decideBatch(allowSameSql = false, expectedId?: string, expectedPeerIds?: string[]) {
  const head = current.value
  if (!head || deciding.value || switchGuardActive.value) return
  if (!expectedId || head.id !== expectedId) return
  if (!shown.value || head.id !== shown.value.id) return
  const allowedIds = expectedPeerIds ? new Set(expectedPeerIds) : null
  const peers = sameSqlPeers(head, queue.value).filter((p) => !allowedIds || allowedIds.has(p.id))
  if (peers.length <= 1) {
    await decide(true, false, allowSameSql, head.id)
    return
  }
  deciding.value = true
  const processedIds = new Set<string>()
  let grantedAny = false
  try {
    const canGrantAny = allowSameSql && peers.some((p) => canAutoApproveSameSql(p))
    const note = canGrantAny
      ? `已合并同意本批 ${peers.length} 个相同 SQL 请求，并允许 5 分钟内同连接目标库相同 SQL 自动放行`
      : `已合并同意本批 ${peers.length} 个相同 SQL 请求`
    for (const peer of peers) {
      if (!queue.value.some((q) => q.id === peer.id)) continue
      if (peer.session && blocked.has(peer.session)) continue
      processedIds.add(peer.id)
      if (await reply(peer, true, note)) {
        execute(peer)
        if (allowSameSql && sameSqlGrants.grant(peer)) {
          grantedAny = true
        }
      }
    }
    queue.value = queue.value.filter((x) => !processedIds.has(x.id))
    if (grantedAny) {
      await drainGrantedQueuedPeers(head.id)
    }
  } finally {
    queue.value = queue.value.filter((x) => !processedIds.has(x.id))
    deciding.value = false
  }
}

function toggleAllBatchTargets(checked: boolean) {
  if (!shown.value?.dbTargets) return
  selectedDbKeys.value = checked ? shown.value.dbTargets.map((t) => dbTargetKey(t)) : []
}

const scopeOf = (r: McpRequest) => `mcp-${r.session ?? ''}`

/** 填写密码：值交给 Ferry（只记在这次打开的 Ferry 里），编程软件只拿到代号。 */
async function fill(values: SecretValue[], expectedId?: string) {
  const r = current.value
  if (!r || deciding.value || switchGuardActive.value) return
  if (!expectedId || r.id !== expectedId) return
  if (!shown.value || r.id !== shown.value.id) return
  deciding.value = true
  try {
    await call(['ai-secret', '--scope', scopeOf(r)], { FERRY_AI_SECRETS: JSON.stringify(values) })
    if (await reply(r, true)) {
      const output =
        '用户在 Ferry 里填好了（值只在用户电脑上，你看不到，也不要问）：\n' +
        (r.fields ?? [])
          .map((f) => `- ${f.label}：代号 {{secret:${f.name}}}，run_change_command 的命令里用 "$FERRY_SECRET_${f.name.toUpperCase()}"，write_file 的内容、software_install 的参数里写代号`)
          .join('\n')
      call(['mcp-decide', r.id, 'done'], { FERRY_MCP_OUTCOME: JSON.stringify({ ok: true, data: { output } }) }).catch(() => {})
    }
  } catch (e) {
    ElMessage.error((e as Error).message)
    return
  } finally {
    deciding.value = false
  }
  queue.value = queue.value.filter((x) => x.id !== r.id)
}

/** 构造 ferry mcp-exec 的命令参数（保留目标与 -c 供任务面板归属和认证重试使用）与请求载荷。 */
function mcpExecArgs(r: McpRequest): string[] {
  const targetArg = r.targets?.length ? r.targets.join(',') : r.target
  return ['mcp-exec', ...(targetArg ? [targetArg] : []), ...(r.config ? ['-c', r.config] : [])]
}

function mcpExecEnv(r: McpRequest): Record<string, string> {
  // 去掉仅用于界面展示的大字段和流事件标记字段，只传执行所需请求体
  const { detail: _d, content: _c, kind: _k, ...payload } = r as McpRequest & { kind?: string }
  return {
    FERRY_VIA: viaOf(r),
    FERRY_MCP_REQ: JSON.stringify(payload),
    ...(r.action === 'install' ? { FERRY_TASK_ID: r.id } : {}),
  }
}

/** 经统一的 ferry mcp-exec 执行已确认的改动（与离线直接执行共用同一套 Go 执行器）；进展和结果交回编程软件。 */
function execute(r: McpRequest, opts?: { openDrawer?: boolean }) {
  if (r.action === 'create') {
    createProject(r)
    return
  }
  if (isCfg(r)) {
    editConfig(r)
    return
  }
  let title: string
  if (isDB(r)) {
    title = `${titleOf(r)}（${clientOf(r)} 请求）`
  } else if (isAI(r)) {
    title = `${titleOf(r)} ${r.target}（${clientOf(r)} 请求）`
  } else {
    const apps = r.apps ?? []
    const what = r.action.startsWith('sw-')
      ? (r.software ?? '')
      : r.action.startsWith('port-')
        ? (r.port ?? '')
        : r.action === 'fw-enable'
          ? `放行 ${r.allow?.length ? r.allow.join('、') : 'SSH 端口'}`
          : r.action === 'ssh-kick'
            ? `PID ${(r.pids ?? []).join('、')}`
            : r.action === 'backup-run'
              ? r.backup || '全部'
              : apps.join('、')
    title = `${VERBS[r.action]} ${targetDisplayOf(r)}：${what}（${clientOf(r)} 请求）`
  }
  const task: Task = startTask(
    title,
    mcpExecArgs(r),
    (t) => finish(r, t),
    mcpExecEnv(r),
    { ...opts, operation: r.action === 'db-exec' ? 'mcp db-exec' : undefined },
  )
  runningTasks.set(r.id, task)
  watchProgress(r, task)
}

/** 当前步骤变了就报一行给编程软件（最多每秒一行）。 */
function watchProgress(r: McpRequest, task: Task) {
  let lastSent = ''
  let lastAt = 0
  const stopWatch = watch(
    () => task.step?.text,
    (text) => {
      if (!text || text === lastSent || Date.now() - lastAt < 1000) return
      lastSent = text
      lastAt = Date.now()
      call(['mcp-decide', r.id, 'progress', '--note', text]).catch(() => {})
    },
  )
  watchers.set(task.id, stopWatch)
}

/** 新建项目：经统一的 ferry mcp-exec 生成 ferry.yaml（不覆盖已有文件），并加进桌面端项目列表。 */
async function createProject(r: McpRequest) {
  const outcome: { ok: boolean; error?: string; data?: unknown } = { ok: false }
  try {
    const res = await call<{ path: string; project?: string; note?: string }>(mcpExecArgs(r), mcpExecEnv(r))
    await addProject({ path: r.config, name: r.project }, { select: !currentPath.value })
    outcome.ok = true
    outcome.data = { path: res.path, project: r.project, note: res.note || '已加进 Ferry 的项目列表；新服务器第一次连接前要在 Ferry 里核对主机公钥' }
    ElMessage.success(`已新建项目 ${r.project}（${clientOf(r)} 请求）`)
  } catch (e) {
    outcome.error = (e as Error).message
    ElMessage.error(`新建项目 ${r.project} 失败：${outcome.error}`)
  }
  call(['mcp-decide', r.id, 'done'], { FERRY_MCP_OUTCOME: JSON.stringify(outcome) }).catch(() => {})
}

/** 改项目配置 / 本机设置：经统一的 ferry mcp-exec 按确认时算好的修改写入（文件在确认后又被改过就不写）。 */
async function editConfig(r: McpRequest) {
  const outcome: { ok: boolean; error?: string; data?: unknown } = { ok: false }
  try {
    outcome.data = await call(mcpExecArgs(r), mcpExecEnv(r))
    outcome.ok = true
    noteConfigWritten(r.config)
    ElMessage.success(`已${cfgLocal(r) ? '改好本机设置' : '改好项目配置'}（${clientOf(r)} 请求）：下次部署时生效`)
  } catch (e) {
    outcome.error = (e as Error).message
    ElMessage.error(`改配置失败：${outcome.error}`)
  }
  call(['mcp-decide', r.id, 'done'], { FERRY_MCP_OUTCOME: JSON.stringify(outcome) }).catch(() => {})
}

function lineText(l: FerryLine): string {
  const head = [l.kind === 'event' ? l.code : l.kind === 'step' ? '==>' : l.kind === 'error' ? '✗' : l.kind === 'warn' ? '!' : '', l.app]
    .filter(Boolean)
    .join(' ')
  return `${head ? head + ' ' : ''}${l.msg ?? ''}`.trim()
}

function finish(r: McpRequest, t: Task) {
  runningTasks.delete(r.id)
  watchers.get(t.id)?.()
  watchers.delete(t.id)
  const outcome = {
    ok: t.status === 'ok',
    error: t.status === 'ok' ? undefined : t.error || '失败',
    data: t.data,
    log: t.lines.slice(-60).map(lineText).filter(Boolean),
  }
  call(['mcp-decide', r.id, 'done'], { FERRY_MCP_OUTCOME: JSON.stringify(outcome) }).catch(() => {})
}

onMounted(() => {
  subscribe()
})
watch(() => !!current.value, (active, _, onCleanup) => {
  if (!active) return
  now.value = Date.now()
  const timer = window.setInterval(() => { if (!document.hidden) now.value = Date.now() }, 1000)
  onCleanup(() => window.clearInterval(timer))
}, { immediate: true })
onBeforeUnmount(() => {
  stopped = true
  sameSqlGrants.clear()
  window.clearTimeout(retry)
  window.clearTimeout(switchGuardTimer)
  running?.kill()
})

// 确认内容第一行之后的部分（命令、差异）按行显示
const detailLines = (d: string[]) => d.slice(1).join('\n').split('\n')

const actionType = (a: string) =>
  ['stop', 'rollback', 'sw-stop', 'port-close', 'port-open', 'fw-enable', 'ssh-kick'].includes(a)
    ? 'danger'
    : a === 'create' || a === 'backup-run' || a === 'backup-fetch' || a === 'secret'
      ? 'primary'
      : 'warning'
</script>

<template>
  <el-dialog
    :model-value="!!current"
    :title="shown?.action === 'create' ? '编程软件请求新建项目' : shown?.action === 'secret' ? '编程软件请你填写' : shown && isDB(shown) ? '编程软件请求改数据库' : shown && isCfg(shown) ? '编程软件请求改配置' : '编程软件请求改动服务器'"
    width="560px"
    :close-on-click-modal="false"
    :close-on-press-escape="false"
    :show-close="false"
    align-center
    append-to-body
  >
    <template v-if="shown">
      <div class="headline">
        <el-tag :type="actionType(shown.action)" disable-transitions>{{ titleOf(shown) }}</el-tag>
        <el-tag v-if="shown.danger" type="danger" effect="dark" disable-transitions>危险：{{ shown.danger }}</el-tag>
        <span class="muted small from">来自 {{ clientOf(shown) }}</span>
      </div>
      <el-descriptions :column="1" border size="small" label-width="80px">
        <template v-if="isBatchDB(shown)">
          <el-descriptions-item label="目标库">
            <div class="batch-head">
              <span>共 {{ shown.dbTargets!.length }} 个（已选 {{ selectedDbKeys.length }} 个）</span>
              <span class="batch-ops">
                <el-button link type="primary" size="small" @click="toggleAllBatchTargets(true)">全选</el-button>
                <el-button link size="small" @click="toggleAllBatchTargets(false)">清空</el-button>
              </span>
            </div>
            <el-checkbox-group v-model="selectedDbKeys" class="db-target-list">
              <label v-for="t in shown.dbTargets!" :key="dbTargetKey(t)" class="db-target-item">
                <el-checkbox :value="dbTargetKey(t)" />
                <span class="db-target-main">
                  <span class="db-target-name">{{ t.dbName || t.db }}</span>
                  <span class="muted mono">{{ t.dbKind === 'redis' ? `db${t.database || 0}` : t.database || '（默认）' }}</span>
                  <span class="muted small">{{ t.target ? `${t.target}${t.host ? ' · ' + t.host : ''}` : '本机直连' }}</span>
                </span>
                <span v-if="t.dbEstimate" class="db-target-est" :class="{ 'big-rows': (t.dbEstimateMax ?? 0) >= 1000 }">{{ t.dbEstimate }}</span>
              </label>
            </el-checkbox-group>
          </el-descriptions-item>
          <el-descriptions-item label="遇错策略">
            {{ shown.onFailure === 'continue' ? '出错后继续执行其余库并汇总' : '任一库出错立即停止' }}
          </el-descriptions-item>
        </template>
        <template v-else>
          <el-descriptions-item v-if="isDB(shown)" label="数据库">
            {{ shown.dbName }}<span class="muted mono ml">{{ shown.dbKind === 'redis' ? `Redis · db${shown.database || 0}` : `库 ${shown.database || '（默认）'}` }}</span>
          </el-descriptions-item>
          <el-descriptions-item v-if="!isDB(shown) || shown.project" label="项目">{{ shown.project }}</el-descriptions-item>
          <el-descriptions-item v-if="isDB(shown) && !shown.target" label="服务器"><span class="muted">这台电脑直接连</span></el-descriptions-item>
          <el-descriptions-item v-else-if="shown.action === 'create' || isCfg(shown)" label="配置文件">
            <span class="mono">{{ shown.config }}</span>
          </el-descriptions-item>
          <el-descriptions-item v-else label="服务器">
            <template v-if="shown.targets && shown.targets.length > 1">
              {{ shown.targets.join('、') }}<span class="muted small ml">共 {{ shown.targets.length }} 台</span>
            </template>
            <template v-else>
              {{ targetDisplayOf(shown) }}<span class="muted mono ml">{{ shown.host }}</span>
            </template>
          </el-descriptions-item>
          <el-descriptions-item v-if="isDB(shown) && estimate?.id === shown.id" label="影响行数">
            <span v-if="estimate.busy" class="muted">正在估算…</span>
            <span v-else-if="estimate.error" class="muted">估算不了：{{ estimate.error }}</span>
            <span v-else-if="estimate.text" :class="{ 'big-rows': estimate.max >= 1000 }">{{ estimate.text }}</span>
            <span v-else class="muted">估算不了（表可能在这批语句里才建）</span>
            <div class="muted small">数据库按统计信息估的（EXPLAIN，不执行语句），可能和实际差不少</div>
          </el-descriptions-item>
        </template>
        <el-descriptions-item v-for="(d, i) in isBlock(shown) || shown.action === 'secret' ? [] : (shown.detail ?? [])" :key="i" :label="i === 0 ? '详情' : ''">
          <span class="detail">{{ d }}</span>
        </el-descriptions-item>
        <el-descriptions-item label="理由">
          <span v-if="shown.reason" class="reason">{{ shown.reason }}</span>
          <span v-else class="muted">（没有说明）</span>
        </el-descriptions-item>
      </el-descriptions>
      <div v-if="sameSqlBatch.length > 1 && current?.id === shown.id" class="same-sql-batch">
        <div class="same-sql-title">队列中还有 {{ sameSqlBatch.length - 1 }} 个相同{{ shown.dbKind === 'redis' ? '命令' : ' SQL ' }}的请求（共 {{ sameSqlBatch.length }} 个库）：</div>
        <div class="same-sql-tags">
          <el-tag v-for="p in sameSqlBatch" :key="p.id" size="small" type="info" effect="plain" disable-transitions>{{ peerTargetLabel(p) }}</el-tag>
        </div>
      </div>
      <div v-if="isBlock(shown) && shown.detail?.length" class="yaml">
        <div class="muted small">{{ shown.detail[0] }}</div>
        <pre class="mono"><span v-for="(ln, k) in detailLines(shown.detail)" :key="k" :class="{ add: ln.startsWith('+ '), del: ln.startsWith('- ') }">{{ ln }}
</span></pre>
      </div>
      <SecretForm v-if="shown.action === 'secret' && shown.fields?.length" :key="shown.id" class="secret" :fields="shown.fields" :disabled="deciding || switchGuardActive" no-remember @submit="(v) => fill(v, shown?.id)" @cancel="decide(false, false, false, shown?.id)" />
      <div v-if="shown.action === 'create' && shown.content" class="yaml">
        <div class="muted small">将写入的 ferry.yaml（已有文件不会覆盖）：</div>
        <pre class="mono">{{ shown.content }}</pre>
      </div>

      <p class="muted small note">
        <template v-if="shown.action === 'create'">同意后生成这个文件，并加进 Ferry 的项目列表；不连服务器、不部署。</template>
        <template v-else-if="shown.action === 'secret'">填的内容只记在这次打开的 Ferry 里，执行时才用上；{{ clientOf(shown) }} 只拿到代号，看不到内容。Ferry 退出或这次连接断开后要重新填。</template>
        <template v-else-if="isDB(shown)">同意后由 Ferry 执行，任务面板里能看到过程；结果交回编程软件。</template>
        <template v-else-if="isCfg(shown)">同意后由 Ferry 按上面的差异改{{ cfgLocal(shown) ? '这台电脑的本机设置' : '这个文件' }}，别的地方不动；改了的配置下次部署才生效。不连服务器。</template>
        <template v-else>同意后由 Ferry 执行，任务面板里能看到过程、可以停止；结果交回编程软件，部署记录里会标明经它请求。</template>
        看不明白要做什么时请拒绝。
        <template v-if="queue.length > 1">后面还有 {{ queue.length - 1 }} 个请求。</template>
      </p>
    </template>
    <template #footer>
      <span class="muted small left">{{ left }}</span>
      <el-dropdown split-button :disabled="deciding || switchGuardActive" trigger="click" @click="decide(false, false, false, shown?.id)" @command="decide(false, true, false, shown?.id)">
        拒绝
        <template #dropdown>
          <el-dropdown-menu>
            <el-dropdown-item command="block">拒绝，并且这次连接不再接受改动请求</el-dropdown-item>
          </el-dropdown-menu>
        </template>
      </el-dropdown>
      <template v-if="shown?.action !== 'secret'">
        <template v-if="sameSqlBatch.length > 1 && current?.id === shown?.id">
          <el-button class="ml" :disabled="deciding || switchGuardActive" @click="decide(true, false, false, shown?.id)">仅同意当前</el-button>
          <el-dropdown
            v-if="canAllowSameSql"
            split-button
            type="primary"
            class="ml"
            :disabled="deciding || switchGuardActive"
            trigger="click"
            @click="decideBatch(false, shown?.id, sameSqlBatch.map((p) => p.id))"
            @command="decideBatch(true, shown?.id, sameSqlBatch.map((p) => p.id))"
          >
            合并同意这 {{ sameSqlBatch.length }} 个
            <template #dropdown>
              <el-dropdown-menu>
                <el-dropdown-item command="allow-same-sql">
                  合并同意，且 5 分钟内本次连接目标库相同{{ shown?.dbKind === 'redis' ? '命令' : ' SQL ' }}自动放行
                </el-dropdown-item>
              </el-dropdown-menu>
            </template>
          </el-dropdown>
          <el-button v-else :type="shown?.danger ? 'danger' : 'primary'" class="ml" :loading="deciding" :disabled="switchGuardActive" @click="decideBatch(false, shown?.id, sameSqlBatch.map((p) => p.id))">
            合并同意这 {{ sameSqlBatch.length }} 个
          </el-button>
        </template>
        <el-dropdown
          v-else-if="canAllowSameSql"
          split-button
          type="primary"
          class="ml"
          :disabled="deciding || switchGuardActive || batchApproveDisabled"
          trigger="click"
          @click="decide(true, false, false, shown?.id)"
          @command="decide(true, false, true, shown?.id)"
        >
          {{ isBatchDB(shown) ? `同意执行（${selectedDbKeys.length} 个库）` : '同意执行' }}
          <template #dropdown>
            <el-dropdown-menu>
              <el-dropdown-item command="allow-same-sql">
                同意，5 分钟内本次连接目标库相同{{ shown?.dbKind === 'redis' ? '命令' : ' SQL ' }}自动放行
              </el-dropdown-item>
            </el-dropdown-menu>
          </template>
        </el-dropdown>
        <el-button
          v-else
          :type="shown?.danger ? 'danger' : 'primary'"
          class="ml"
          :loading="deciding"
          :disabled="switchGuardActive || batchApproveDisabled"
          @click="decide(true, false, false, shown?.id)"
        >
          {{ isBatchDB(shown) ? `同意执行（${selectedDbKeys.length} 个库）` : '同意执行' }}
        </el-button>
      </template>
    </template>
  </el-dialog>
</template>

<style scoped>
.headline {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 10px;
  margin-bottom: 12px;
}
.headline :deep(.el-tag) {
  max-width: 100%;
  height: auto;
  min-height: 24px;
  padding-block: 3px;
  white-space: normal;
  line-height: 1.4;
}
.headline :deep(.el-tag__content) {
  white-space: normal;
  overflow-wrap: anywhere;
}
.headline .from {
  flex-shrink: 0;
  max-width: 100%;
}
:deep(.el-descriptions__table) {
  table-layout: fixed;
}
:deep(.el-descriptions__content) {
  overflow-wrap: anywhere;
}
.small {
  font-size: 12px;
}
.ml {
  margin-left: 8px;
}
.reason,
.big-rows {
  color: var(--el-color-danger);
  font-weight: 600;
}
.detail {
  white-space: pre-wrap;
  word-break: break-all;
}
.grant {
  margin-top: 10px;
}
.yaml {
  margin-top: 10px;
}
.yaml pre {
  margin: 4px 0 0;
  padding: 8px 10px;
  max-height: 220px;
  overflow: auto;
  font-size: 12px;
  border: 1px solid var(--el-border-color);
  border-radius: 6px;
  background: var(--el-fill-color-light);
}
.note {
  margin: 6px 0 0;
}
.yaml pre .add {
  color: var(--el-color-success);
}
.yaml pre .del {
  color: var(--el-color-danger);
}
.secret {
  margin-top: 12px;
}
.left {
  float: left;
  line-height: 32px;
}
.batch-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 6px;
}
.batch-ops {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.db-target-list {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-height: 168px;
  overflow: auto;
  padding: 6px 8px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 6px;
  background: var(--el-fill-color-lighter);
}
.db-target-item {
  display: flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
  line-height: 1.4;
}
.db-target-item :deep(.el-checkbox) {
  height: auto;
}
.db-target-item :deep(.el-checkbox__label) {
  display: none;
}
.db-target-main {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 4px 8px;
  flex: 1;
  min-width: 0;
}
.db-target-name {
  font-weight: 600;
}
.db-target-est {
  font-size: 12px;
  color: var(--el-color-warning);
  flex-shrink: 0;
}
.same-sql-batch {
  margin-top: 10px;
  padding: 8px 10px;
  border-radius: 6px;
  border: 1px solid var(--el-color-primary-light-7);
  background: var(--el-color-primary-light-9);
}
.same-sql-title {
  font-size: 12px;
  font-weight: 600;
  margin-bottom: 6px;
  color: var(--el-text-color-primary);
}
.same-sql-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 6px;
}
:deep(.el-button-group > .el-button) {
  min-height: 36px;
}
:deep(.el-button-group > .el-button:first-child) {
  border-top-left-radius: 12px;
  border-bottom-left-radius: 12px;
}
:deep(.el-button-group > .el-button:last-child) {
  border-top-right-radius: 12px;
  border-bottom-right-radius: 12px;
}
</style>

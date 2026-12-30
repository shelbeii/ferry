import {
  App,
  applyDocumentTheme,
  applyHostStyleVariables,
  type McpUiHostContext,
} from '@modelcontextprotocol/ext-apps'

export interface ConfirmDBTarget {
  db: string
  dbName?: string
  dbKind?: string
  database?: string
  target?: string
  host?: string
  dbEstimate?: string
  dbEstimateMax?: number
}

export interface ConfirmCardData {
  kind: 'ferry-confirm-card'
  approvalId: string
  appToken: string
  opId: string
  title: string
  action: string
  actionLabel: string
  project?: string
  target?: string
  host?: string
  targetSummary?: string
  dbName?: string
  dbKind?: string
  database?: string
  dbEstimate?: string
  dbEstimateMax?: number
  dbTargets?: ConfirmDBTarget[]
  onFailure?: string
  config?: string
  danger?: string
  detail?: string[]
  content?: string
  reason?: string
  client?: string
  desktopOnline: boolean
  autoResume?: boolean
  createdAt?: string
  expiresAt: string
}

export function formatDbTargetLine(t: ConfirmDBTarget): string {
  const name = t.dbName || t.db
  const dbPart = t.dbKind === 'redis' ? `db${t.database || '0'}` : t.database || '默认库'
  const where = t.target ? `${t.target}${t.host ? ' · ' + t.host : ''}` : '本机直连'
  return `${name} / ${dbPart}（${where}）`
}

export interface OpSnapshot {
  state: 'waiting' | 'running' | 'done' | 'rejected' | 'error' | 'expired'
  id?: string
  title?: string
  elapsed?: string
  modelListening?: boolean
  modelDelivered?: boolean
  persisted?: boolean
  progress?: string[]
  approval?: string
  result?: unknown
  log?: string[]
  error?: string
  message?: string
}

export type ManualNotifyState =
  | 'hidden'
  | 'waiting'
  | 'ready'
  | 'highlighted'
  | 'sending'
  | 'sent'
  | 'context'
  | 'delivered'
  | 'unsupported'
  | 'error'

export interface HostNotifyCapabilities {
  message: boolean
  updateModelContext: boolean
}

/** 新建卡片免同步占位窗口：创建 15 秒内且未过期的卡片收到 tool-result 后直接一步渲染完整表单，同时后台静默校准服务端状态。 */
export const FRESH_CARD_WINDOW_MS = 15_000
/** AI 未通过 task_status 读取终态结果达到此时长后，在卡片上高亮提示用户可手动通知 AI 继续。 */
export const UNLISTENED_HINT_DELAY_MS = 15_000
/** 终态后静默回查服务端 modelDelivered/modelListening 的间隔。 */
export const DELIVERY_WATCH_INTERVAL_MS = 2_000
/** 终态静默观察的最长持续时间（超过后停止后台轮询，保留手动按钮供用户按需触发）。 */
export const DELIVERY_WATCH_MAX_MS = 60_000
/** 续接消息中内联结果 JSON 的最大长度；超过时仅附精简摘要并引导模型调用 task_status 取完整结果。 */
export const OUTCOME_INLINE_RESULT_LIMIT = 400

export function needsModelContinuation(snap: OpSnapshot | null): boolean {
  if (!snap) return false
  if (!isTerminalState(snap.state) || snap.state === 'expired') return false
  if (snap.persisted || snap.modelDelivered) return false
  return true
}

export function canNotifyOutcome(snap: OpSnapshot | null, hostCanNotify: boolean): boolean {
  return hostCanNotify && needsModelContinuation(snap)
}

/** 仅在开启「结束后自动续接」模式、卡片实时流转进入终态（非历史重挂载）、宿主具备消息/上下文能力且模型未在 task_status 监听时自动续接。 */
export function shouldAutoNotifyOutcome(
  snap: OpSnapshot | null,
  caps: HostNotifyCapabilities,
  autoResume = false,
): boolean {
  if (!autoResume) return false
  if (!caps.message && !caps.updateModelContext) return false
  if (!needsModelContinuation(snap)) return false
  return !snap?.modelListening
}

export function resolveManualNotifyState(
  snap: OpSnapshot | null,
  hostCanNotify: boolean,
  unlistenedElapsedMs: number,
  current: ManualNotifyState,
  autoResume = false,
): ManualNotifyState {
  if (current === 'sending' || current === 'sent' || current === 'context' || current === 'delivered') {
    return current
  }
  if (!needsModelContinuation(snap)) {
    return 'hidden'
  }
  // 模型正在 task_status 阻塞等待或处于两轮轮询宽限期内：静默观察，不展示催促或引导提示避免误触
  if (snap?.modelListening) {
    return 'waiting'
  }
  if (!hostCanNotify) {
    return autoResume ? 'unsupported' : 'hidden'
  }
  if (current === 'error') {
    return 'error'
  }
  return unlistenedElapsedMs >= UNLISTENED_HINT_DELAY_MS ? 'highlighted' : 'ready'
}

export interface ManualNotifyPresentation {
  showBtn: boolean
  btnText: string
  hintText: string
  hintTone: '' | 'warn' | 'ok' | 'fail'
  highlighted: boolean
  disabled: boolean
}

export function manualNotifyLabel(state: ManualNotifyState): ManualNotifyPresentation {
  switch (state) {
    case 'ready':
      return { showBtn: true, btnText: '继续对话', hintText: '', hintTone: '', highlighted: false, disabled: false }
    case 'highlighted':
      return {
        showBtn: true,
        btnText: '通知 AI 继续',
        hintText: 'AI 尚未读取结果',
        hintTone: 'warn',
        highlighted: true,
        disabled: false,
      }
    case 'sending':
      return { showBtn: false, btnText: '', hintText: '正在通知 AI…', hintTone: '', highlighted: false, disabled: true }
    case 'sent':
      return { showBtn: false, btnText: '', hintText: '已通知 AI', hintTone: 'ok', highlighted: false, disabled: false }
    case 'context':
      return {
        showBtn: false,
        btnText: '',
        hintText: '已附到下条消息，回复即可继续',
        hintTone: 'ok',
        highlighted: false,
        disabled: false,
      }
    case 'delivered':
      return {
        showBtn: false,
        btnText: '',
        hintText: 'AI 已读取结果',
        hintTone: 'ok',
        highlighted: false,
        disabled: false,
      }
    case 'unsupported':
      return {
        showBtn: false,
        btnText: '',
        hintText: '请回复「继续」让 AI 处理结果',
        hintTone: '',
        highlighted: false,
        disabled: false,
      }
    case 'error':
      return {
        showBtn: true,
        btnText: '重试通知 AI',
        hintText: '发送失败',
        hintTone: 'fail',
        highlighted: false,
        disabled: false,
      }
    default:
      return { showBtn: false, btnText: '', hintText: '', hintTone: '', highlighted: false, disabled: false }
  }
}

export function isTerminalState(state?: string): boolean {
  return state === 'done' || state === 'rejected' || state === 'error' || state === 'expired'
}

/** 终态默认折叠为单行摘要条，避免已处理卡片长期占用对话区；执行失败保持展开便于查看原因。 */
export function shouldStartCompact(state?: string): boolean {
  return state === 'done' || state === 'rejected' || state === 'expired'
}

export function terminalBadge(snap: OpSnapshot): { text: string; tone: 'success' | 'danger' | 'muted' } {
  switch (snap.state) {
    case 'done':
      return { text: '已完成', tone: 'success' }
    case 'rejected':
      return { text: '已拒绝', tone: 'muted' }
    case 'expired':
      return { text: '已过期', tone: 'muted' }
    default:
      return { text: '执行失败', tone: 'danger' }
  }
}

export function snapshotSignature(snap: OpSnapshot | null): string {
  if (!snap) return ''
  const resultText =
    snap.result === undefined
      ? ''
      : typeof snap.result === 'string'
        ? snap.result
        : JSON.stringify(snap.result)
  return JSON.stringify([
    snap.state,
    snap.elapsed ?? '',
    snap.message ?? '',
    snap.error ?? '',
    snap.progress?.slice(-12) ?? [],
    snap.log?.slice(-20) ?? [],
    resultText,
  ])
}

/** 同一张卡片重复收到宿主重放的 ontoolresult 时跳过重置，避免覆盖当前交互与已同步状态。 */
export function shouldIgnoreToolResult(
  currentCard: ConfirmCardData | null,
  nextData: Record<string, unknown> | null,
): boolean {
  return (
    !!currentCard &&
    !!nextData &&
    nextData.kind === 'ferry-confirm-card' &&
    nextData.approvalId === currentCard.approvalId
  )
}

/** 服务重启后从磁盘恢复的旧 running 状态已无后台协程继续推送，收敛为不再轮询的终态提示。 */
export function normalizePersistedSnapshot(data: OpSnapshot): OpSnapshot {
  if (data.persisted && data.state === 'running') {
    return {
      ...data,
      state: 'error',
      error:
        data.error ||
        data.message ||
        'MCP 服务已重启，无法继续追踪实时进度；如操作已在 Ferry 桌面版启动，请在任务面板或通过 deploy_history / app_status 查看结果',
    }
  }
  return data
}

/** 拒绝理由输入框 Enter 快捷键守卫：中文等 IME 输入法组合态上屏时绝不误触提交拒绝。 */
export function shouldSubmitRejectOnKeydown(
  e: Pick<KeyboardEvent, 'key' | 'isComposing' | 'keyCode'>,
  busy: boolean,
  expired: boolean,
): boolean {
  if (e.key !== 'Enter') return false
  if (e.isComposing || e.keyCode === 229) return false
  return !busy && !expired
}

/** 倒计时定时器步进守卫：在途提交决策（busy）期间暂停本地超时覆写，避免临近 5 分钟边界误闪为已过期。 */
export function shouldTickCountdown(state: {
  sameCard: boolean
  hasSnapshot: boolean
  syncing: boolean
  busy: boolean
}): boolean {
  return state.sameCard && !state.hasSnapshot && !state.syncing && !state.busy
}

function summarizeOutcomeResult(result: unknown): {
  inline?: string
  summary?: string
  needFetch: boolean
} {
  if (result === undefined || result === null) return { needFetch: false }
  if (typeof result === 'object' && !Array.isArray(result)) {
    const rec = result as Record<string, unknown>
    if (rec.batch === true && typeof rec.total === 'number') {
      const total = rec.total
      const succeeded = typeof rec.succeeded === 'number' ? rec.succeeded : 0
      const failed = typeof rec.failed === 'number' ? rec.failed : 0
      const skipped = typeof rec.skipped === 'number' ? rec.skipped : 0
      const skippedPart = skipped > 0 ? `，跳过 ${skipped}` : ''
      return {
        summary: `共 ${total} 个目标，成功 ${succeeded}，失败 ${failed}${skippedPart}`,
        needFetch: true,
      }
    }
  }
  const txt = typeof result === 'string' ? result.trim() : JSON.stringify(result)
  if (!txt) return { needFetch: false }
  if (txt.length <= OUTCOME_INLINE_RESULT_LIMIT) {
    return { inline: txt, needFetch: false }
  }
  return { needFetch: true }
}

export function formatOutcomeMessage(card: ConfirmCardData, snap: OpSnapshot): string {
  if (snap.state === 'rejected') {
    const why =
      snap.message && !snap.message.startsWith('已拒绝，未执行')
        ? `（原因：${snap.message.replace(/^已拒绝：/, '')}）`
        : ''
    return `我已在 Ferry 确认卡片中拒绝执行「${card.title}」（ID: ${card.opId}）${why}。不要换方式重试，请根据需要询问我接下来的处理方式。`
  }
  if (snap.state === 'done') {
    const parts = [`我已在 Ferry 确认卡片中同意执行「${card.title}」（ID: ${card.opId}），操作已完成。`]
    const sum = summarizeOutcomeResult(snap.result)
    if (sum.summary) {
      parts.push(`结果摘要：${sum.summary}`)
    } else if (sum.inline) {
      parts.push(`结果：${sum.inline}`)
    }
    if (sum.needFetch) {
      parts.push(`请调用 task_status(id="${card.opId}") 获取完整执行结果后继续汇报或执行后续步骤。`)
    } else {
      parts.push('请基于这个结果继续汇报或执行后续步骤。')
    }
    return parts.join('\n')
  }
  const rawDetail = snap.error || snap.message || '执行失败'
  const detail = rawDetail.length > 300 ? rawDetail.slice(0, 300) + '…' : rawDetail
  const parts = [`我已在 Ferry 确认卡片中同意执行「${card.title}」（ID: ${card.opId}），但执行失败：${detail}`]
  if (snap.log && snap.log.length > 0) {
    const logTail = snap.log.slice(-8).join('\n')
    parts.push('过程日志：\n' + (logTail.length > 600 ? '…\n' + logTail.slice(-600) : logTail))
  }
  parts.push(`如需完整日志请调用 task_status(id="${card.opId}")；请帮我分析原因并说明建议的处理方式。`)
  return parts.join('\n')
}

const DANGER_ACTIONS = new Set([
  'stop',
  'rollback',
  'sw-stop',
  'port-close',
  'port-open',
  'fw-enable',
  'ssh-kick',
  'db-exec',
])

const PRIMARY_ACTIONS = new Set(['create', 'backup-run', 'backup-fetch'])

export function actionTone(action: string, danger?: string): 'danger' | 'primary' | 'warning' {
  if (danger || DANGER_ACTIONS.has(action)) return 'danger'
  if (PRIMARY_ACTIONS.has(action)) return 'primary'
  return 'warning'
}

export function formatCountdown(expiresAt: string, nowMs = Date.now()): { text: string; expired: boolean } {
  const ms = new Date(expiresAt).getTime() - nowMs
  if (!Number.isFinite(ms) || ms <= 0) return { text: '已过期，请重新发起', expired: true }
  const s = Math.ceil(ms / 1000)
  return {
    text: `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')} 后过期`,
    expired: false,
  }
}

export function isFreshConfirmCard(
  card: Pick<ConfirmCardData, 'createdAt' | 'expiresAt'>,
  nowMs = Date.now(),
): boolean {
  if (formatCountdown(card.expiresAt, nowMs).expired) return false
  if (!card.createdAt) return false
  const createdMs = Date.parse(card.createdAt)
  if (!Number.isFinite(createdMs)) return false
  const ageMs = nowMs - createdMs
  return ageMs >= -5_000 && ageMs <= FRESH_CARD_WINDOW_MS
}

export function classifyCodeLine(line: string): 'add' | 'del' | 'hunk' | '' {
  if (line.startsWith('+ ') || (line.startsWith('+') && !line.startsWith('+++'))) return 'add'
  if (line.startsWith('- ') || (line.startsWith('-') && !line.startsWith('---'))) return 'del'
  if (line.startsWith('@@')) return 'hunk'
  return ''
}

function extractMetaAppToken(meta: unknown): string {
  if (!meta || typeof meta !== 'object') return ''
  const m = meta as Record<string, unknown>
  if (typeof m.appToken === 'string' && m.appToken) return m.appToken
  if (typeof m['ferry/appToken'] === 'string' && m['ferry/appToken']) return m['ferry/appToken']
  const ferryMeta = m.ferry
  if (ferryMeta && typeof ferryMeta === 'object') {
    const tok = (ferryMeta as Record<string, unknown>).appToken
    if (typeof tok === 'string' && tok) return tok
  }
  return ''
}

export function extractStructuredData(result: unknown): Record<string, unknown> | null {
  if (!result || typeof result !== 'object') return null
  const r = result as {
    _meta?: Record<string, unknown>
    structuredContent?: unknown
    content?: { type?: string; text?: string }[]
  }
  let data: Record<string, unknown> | null = null
  if (r.structuredContent && typeof r.structuredContent === 'object') {
    data = { ...(r.structuredContent as Record<string, unknown>) }
  } else {
    const text = r.content?.find((c) => c.type === 'text' && typeof c.text === 'string')?.text
    if (!text) return null
    try {
      const parsed = JSON.parse(text)
      if (parsed && typeof parsed === 'object') data = { ...(parsed as Record<string, unknown>) }
    } catch {
      return { kind: 'text', text }
    }
  }
  if (!data) return null
  // 优先从 SEP-1865 _meta 读取仅 UI 可见的 appToken（不暴露给模型上下文）
  const metaToken = extractMetaAppToken(r._meta)
  if (metaToken) {
    data.appToken = metaToken
  }
  return data
}

function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  attrs?: Record<string, string>,
  children?: (Node | string)[],
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag)
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (k === 'class') node.className = v
      else node.setAttribute(k, v)
    }
  }
  if (children) {
    for (const c of children) {
      node.append(typeof c === 'string' ? document.createTextNode(c) : c)
    }
  }
  return node
}

function renderCodeBlock(
  title: string,
  rawText: string,
  expanded: boolean,
  onToggle?: () => void,
): HTMLElement {
  const allLines = rawText.split('\n')
  const collapsible = allLines.length > 14 && !!onToggle
  const visibleLines = collapsible && !expanded ? allLines.slice(0, 14) : allLines
  const pre = el('pre', { class: 'code-pre' })
  for (const line of visibleLines) {
    const cls = classifyCodeLine(line)
    pre.append(el('span', { class: cls ? `line ${cls}` : 'line' }, [line + '\n']))
  }
  if (collapsible && !expanded) {
    pre.append(el('span', { class: 'line muted' }, [`… 已折叠其余 ${allLines.length - 14} 行`]))
  }
  const headChildren: HTMLElement[] = [el('div', { class: 'code-title' }, [title])]
  if (collapsible) {
    const btn = el('button', { type: 'button', class: 'link-btn' }, [
      expanded ? '收起' : `展开全部（共 ${allLines.length} 行）`,
    ])
    btn.addEventListener('click', onToggle!)
    headChildren.push(btn)
  }
  return el('div', { class: 'code-wrap' }, [el('div', { class: 'code-head' }, headChildren), pre])
}

function applyContext(ctx?: McpUiHostContext) {
  if (!ctx) return
  if (ctx.theme) applyDocumentTheme(ctx.theme)
  if (ctx.styles?.variables) applyHostStyleVariables(ctx.styles.variables)
}

interface RunningDomRefs {
  titleEl: HTMLElement
  stopBtn: HTMLButtonElement
  msgEl: HTMLElement
  errEl: HTMLElement
  logEl: HTMLPreElement
  resultEl: HTMLPreElement
}

export interface ConfirmAppClient {
  connect(): Promise<unknown>
  getHostContext(): McpUiHostContext | undefined
  getHostCapabilities(): { message?: unknown; updateModelContext?: unknown } | undefined
  callServerTool(params: { name: string; arguments?: Record<string, unknown> }): Promise<{
    isError?: boolean
    _meta?: Record<string, unknown>
    structuredContent?: unknown
    content?: { type?: string; text?: string }[]
  }>
  sendMessage(params: { role: 'user'; content: { type: 'text'; text: string }[] }): Promise<{ isError?: boolean }>
  updateModelContext(params: { content: { type: 'text'; text: string }[] }): Promise<unknown>
  setupSizeChangedNotifications?: () => () => void
  onhostcontextchanged?: (ctx: McpUiHostContext) => void
  ontoolinput?: (params: unknown) => void
  ontoolcancelled?: (params: unknown) => void
  ontoolresult?: (result: {
    isError?: boolean
    _meta?: Record<string, unknown>
    structuredContent?: unknown
    content?: { type?: string; text?: string }[]
  }) => void
}

export function mountConfirmApp(root: HTMLElement, app: ConfirmAppClient): { dispose: () => void } {
  let card: ConfirmCardData | null = null
  let snapshot: OpSnapshot | null = null
  let syncing = false
  let busy = false
  let cancelling = false
  let notifyState: ManualNotifyState = 'hidden'
  let autoNotified = false
  let unlistenedSince = 0
  let showRejectReason = false
  let rejectReason = ''
  let detailsExpanded = false
  const expandedBlocks = new Set<string>()

  let syncSeq = 0
  let lastRenderedSig = ''
  let connected = false
  let hasRenderedView = false
  let cleanupResize: (() => void) | undefined
  let countdownTimer: number | undefined
  let pollTimer: number | undefined
  let deliveryWatchTimer: number | undefined
  let deliveryWatchStartedAt = 0

  // 局部更新引用：倒计时与运行中轮询只更新文字节点，不整树 replaceChildren，彻底消除 1Hz/1.5Hz 闪烁
  let countdownEl: HTMLElement | null = null
  let runningRefs: RunningDomRefs | null = null

  function maybeStartAutoResize() {
    if (cleanupResize || !connected || !hasRenderedView) return
    cleanupResize = app.setupSizeChangedNotifications?.()
  }

  function markRendered() {
    hasRenderedView = true
    maybeStartAutoResize()
  }

  function clearCountdown() {
    if (countdownTimer !== undefined) {
      window.clearInterval(countdownTimer)
      countdownTimer = undefined
    }
  }

  function clearPoll() {
    if (pollTimer !== undefined) {
      window.clearInterval(pollTimer)
      pollTimer = undefined
    }
  }

  function clearDeliveryWatch() {
    if (deliveryWatchTimer !== undefined) {
      window.clearInterval(deliveryWatchTimer)
      deliveryWatchTimer = undefined
    }
  }

  function clearTimers() {
    clearCountdown()
    clearPoll()
    clearDeliveryWatch()
  }

  function renderLoading(msg: string) {
    countdownEl = null
    runningRefs = null
    root!.replaceChildren(
      el('div', { class: 'card compact' }, [
        el('div', { class: 'compact-row' }, [
          el('span', { class: 'badge primary' }, ['Ferry']),
          el('span', { class: 'compact-title' }, [msg]),
        ]),
      ]),
    )
    markRendered()
  }

  function renderSyncingCard(c: ConfirmCardData) {
    countdownEl = null
    runningRefs = null
    const tone = actionTone(c.action, c.danger)
    root!.replaceChildren(
      el('div', { class: 'card compact' }, [
        el('div', { class: 'compact-row' }, [
          el('span', { class: `badge ${tone}` }, [c.title]),
          el('span', { class: 'compact-sub muted' }, ['正在同步状态…']),
        ]),
      ]),
    )
    markRendered()
  }

  function renderGenericResult(data: Record<string, unknown>, isError?: boolean) {
    clearTimers()
    countdownEl = null
    runningRefs = null
    const body =
      data.kind === 'text' && typeof data.text === 'string'
        ? data.text
        : JSON.stringify(data, null, 2)
    const state = typeof data.state === 'string' ? data.state : isError ? '执行失败' : '完成'
    const title = typeof data.title === 'string' ? data.title : 'Ferry 操作结果'
    const tone = isError ? 'danger' : state.includes('完成') ? 'success' : 'primary'
    root!.replaceChildren(
      el('div', { class: 'card' }, [
        el('div', { class: 'head' }, [
          el('span', { class: `badge ${tone}` }, [state]),
          el('span', { class: 'title' }, [title]),
        ]),
        el('pre', { class: 'code-pre compact' }, [body]),
      ]),
    )
    markRendered()
  }

  async function fetchServerStatus(currentCard: ConfirmCardData): Promise<OpSnapshot | null> {
    const res = await app.callServerTool({
      name: 'mcp_app_status',
      arguments: { approvalId: currentCard.approvalId, appToken: currentCard.appToken },
    })
    if (res?.isError) return null
    const data = extractStructuredData(res) as OpSnapshot | null
    if (!data || typeof data.state !== 'string') return null
    return data
  }

  async function ackModelNotified(currentCard: ConfirmCardData): Promise<void> {
    if (!currentCard.appToken?.trim()) return
    try {
      await app.callServerTool({
        name: 'mcp_app_status',
        arguments: { approvalId: currentCard.approvalId, appToken: currentCard.appToken, notified: true },
      })
    } catch {
      // 忽略回执失败，不影响已发出的续接消息
    }
  }

  function getHostNotifyCapabilities(): HostNotifyCapabilities {
    try {
      const caps = app.getHostCapabilities()
      return {
        message: !!caps?.message,
        updateModelContext: !!caps?.updateModelContext,
      }
    } catch {
      return { message: false, updateModelContext: false }
    }
  }

  function hostCanNotify(): boolean {
    const caps = getHostNotifyCapabilities()
    return caps.message || caps.updateModelContext
  }

  async function sendOutcomeToModel(
    currentCard: ConfirmCardData,
    snap: OpSnapshot,
  ): Promise<'sent' | 'context' | 'error'> {
    if (snap.state === 'expired') return 'error'
    const text = formatOutcomeMessage(currentCard, snap)
    const caps = getHostNotifyCapabilities()
    if (caps.message) {
      try {
        const res = await app.sendMessage({ role: 'user', content: [{ type: 'text', text }] })
        if (!res?.isError) return 'sent'
      } catch {
        // 宿主发送消息失败时尝试降级到 updateModelContext
      }
    }
    if (caps.updateModelContext) {
      try {
        await app.updateModelContext({ content: [{ type: 'text', text }] })
        return 'context'
      } catch {
        return 'error'
      }
    }
    return 'error'
  }

  function updateNotifyState(currentCard: ConfirmCardData, snap: OpSnapshot | null): boolean {
    if (card !== currentCard) return false
    const canHost = hostCanNotify()
    const now = Date.now()
    if (canNotifyOutcome(snap, canHost) && !snap?.modelListening) {
      if (unlistenedSince === 0) unlistenedSince = now
    } else {
      unlistenedSince = 0
    }
    const elapsed = unlistenedSince > 0 ? now - unlistenedSince : 0
    const next = resolveManualNotifyState(snap, canHost, elapsed, notifyState, !!currentCard.autoResume)
    const changed = next !== notifyState
    notifyState = next
    const shouldWatch = next === 'waiting' || next === 'ready' || next === 'highlighted' || next === 'unsupported'
    if (shouldWatch) {
      if (deliveryWatchTimer === undefined && deliveryWatchStartedAt === 0) {
        startDeliveryWatch(currentCard)
      }
    } else {
      clearDeliveryWatch()
    }
    return changed
  }

  function startDeliveryWatch(currentCard: ConfirmCardData) {
    clearDeliveryWatch()
    deliveryWatchStartedAt = Date.now()
    deliveryWatchTimer = window.setInterval(() => {
      void pollDeliveryState(currentCard)
    }, DELIVERY_WATCH_INTERVAL_MS)
  }

  async function pollDeliveryState(currentCard: ConfirmCardData) {
    if (card !== currentCard || !snapshot || !isTerminalState(snapshot.state)) {
      clearDeliveryWatch()
      return
    }
    if (
      notifyState === 'sending' ||
      notifyState === 'sent' ||
      notifyState === 'context' ||
      notifyState === 'delivered'
    ) {
      clearDeliveryWatch()
      return
    }
    try {
      const latest = await fetchServerStatus(currentCard)
      if (card !== currentCard) return
      if (latest && isTerminalState(latest.state)) {
        snapshot = { ...snapshot, ...latest }
        lastRenderedSig = snapshotSignature(snapshot)
      }
    } catch {
      // 单次查询失败时保留当前快照并按时间推进提示状态
    }
    if (updateNotifyState(currentCard, snapshot)) {
      renderCard()
    }
    if (Date.now() - deliveryWatchStartedAt >= DELIVERY_WATCH_MAX_MS) {
      clearDeliveryWatch()
    }
  }

  async function autoNotifyModel(currentCard: ConfirmCardData) {
    if (card !== currentCard || !snapshot || !isTerminalState(snapshot.state)) return
    clearDeliveryWatch()
    notifyState = 'sending'
    renderCard()
    try {
      const outcome = await sendOutcomeToModel(currentCard, snapshot)
      if (card !== currentCard) return
      notifyState = outcome
      if (outcome === 'sent') {
        snapshot = { ...snapshot, modelDelivered: true }
        void ackModelNotified(currentCard)
      }
      renderCard()
    } catch {
      if (card !== currentCard) return
      notifyState = 'error'
      renderCard()
    }
  }

  function enterTerminalState(currentCard: ConfirmCardData, data: OpSnapshot, autoNotify = false) {
    clearPoll()
    clearCountdown()
    snapshot = data
    lastRenderedSig = snapshotSignature(data)
    detailsExpanded = !shouldStartCompact(data.state)
    if (
      autoNotify &&
      !autoNotified &&
      shouldAutoNotifyOutcome(data, getHostNotifyCapabilities(), !!currentCard.autoResume)
    ) {
      autoNotified = true
      void autoNotifyModel(currentCard)
      return
    }
    updateNotifyState(currentCard, data)
    renderCard()
  }

  async function manualNotifyModel(currentCard: ConfirmCardData) {
    if (card !== currentCard || !snapshot || !isTerminalState(snapshot.state)) return
    if (
      notifyState === 'sending' ||
      notifyState === 'sent' ||
      notifyState === 'context' ||
      notifyState === 'delivered'
    ) {
      return
    }
    clearDeliveryWatch()
    notifyState = 'sending'
    renderCard()
    try {
      // 点击后再快速回查一次：若模型刚刚已通过 task_status 读走终态，直接提示而不重复发消息
      const latest = await fetchServerStatus(currentCard).catch(() => null)
      if (card !== currentCard) return
      if (latest && isTerminalState(latest.state)) {
        snapshot = { ...snapshot, ...latest }
        lastRenderedSig = snapshotSignature(snapshot)
        if (latest.modelDelivered) {
          notifyState = 'delivered'
          renderCard()
          return
        }
      }
      const outcome = await sendOutcomeToModel(currentCard, snapshot)
      if (card !== currentCard) return
      notifyState = outcome
      if (outcome === 'sent') {
        snapshot = { ...snapshot, modelDelivered: true }
        void ackModelNotified(currentCard)
      }
      renderCard()
    } catch {
      if (card !== currentCard) return
      notifyState = 'error'
      renderCard()
    }
  }

  function startCountdown(currentCard: ConfirmCardData) {
    clearCountdown()
    countdownTimer = window.setInterval(() => {
      if (
        !shouldTickCountdown({
          sameCard: card === currentCard,
          hasSnapshot: !!snapshot,
          syncing,
          busy,
        })
      ) {
        clearCountdown()
        return
      }
      const c = formatCountdown(currentCard.expiresAt)
      if (c.expired) {
        clearCountdown()
        clearDeliveryWatch()
        notifyState = 'hidden'
        snapshot = { state: 'expired', message: '超过 5 分钟没有操作，已自动过期' }
        detailsExpanded = false
        renderCard()
        return
      }
      if (countdownEl) {
        countdownEl.textContent = c.text
      }
    }, 1000)
  }

  function updateRunningDomInPlace(snap: OpSnapshot): boolean {
    if (!runningRefs) return false
    const { titleEl, stopBtn, msgEl, errEl, logEl, resultEl } = runningRefs
    titleEl.textContent = `正在执行…${snap.elapsed ? `（${snap.elapsed}）` : ''}`
    stopBtn.disabled = cancelling
    stopBtn.textContent = cancelling ? '正在停止…' : '停止执行'

    msgEl.textContent = snap.message ?? ''
    msgEl.style.display = snap.message ? '' : 'none'

    errEl.textContent = snap.error ?? ''
    errEl.style.display = snap.error ? '' : 'none'

    const logText =
      snap.progress && snap.progress.length > 0
        ? snap.progress.slice(-12).join('\n')
        : snap.log && snap.log.length > 0
          ? snap.log.slice(-20).join('\n')
          : ''
    if (logText) {
      const nearBottom = logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 24
      logEl.textContent = logText
      logEl.style.display = ''
      if (nearBottom) logEl.scrollTop = logEl.scrollHeight
    } else {
      logEl.style.display = 'none'
    }

    if (snap.result !== undefined) {
      resultEl.textContent = typeof snap.result === 'string' ? snap.result : JSON.stringify(snap.result, null, 2)
      resultEl.style.display = ''
    } else {
      resultEl.style.display = 'none'
    }
    return true
  }

  function startPolling(currentCard: ConfirmCardData) {
    clearPoll()
    pollTimer = window.setInterval(() => void pollStatus(currentCard), 1500)
  }

  async function pollStatus(currentCard: ConfirmCardData) {
    if (card !== currentCard) {
      clearPoll()
      return
    }
    try {
      const raw = await fetchServerStatus(currentCard)
      if (!raw || card !== currentCard) return
      const data = normalizePersistedSnapshot(raw)
      const nextSig = snapshotSignature(data)
      if (data.state === 'running') {
        if (nextSig === lastRenderedSig) return
        snapshot = data
        lastRenderedSig = nextSig
        if (!updateRunningDomInPlace(data)) renderCard()
        return
      }
      if (isTerminalState(data.state)) {
        enterTerminalState(currentCard, data, true)
      }
    } catch {
      // 单次轮询失败时等待下一次
    }
  }

  function applyAuthoritativeSnapshot(
    currentCard: ConfirmCardData,
    raw: OpSnapshot,
    opts?: { autoNotify?: boolean },
  ) {
    if (card !== currentCard) return
    syncing = false
    const data = normalizePersistedSnapshot(raw)
    if (data.state === 'waiting') {
      if (formatCountdown(currentCard.expiresAt).expired) {
        clearDeliveryWatch()
        notifyState = 'hidden'
        snapshot = { state: 'expired', message: '确认卡片已过期，未执行任何改动' }
        detailsExpanded = false
        renderCard()
        return
      }
      snapshot = null
      lastRenderedSig = ''
      renderCard()
      startCountdown(currentCard)
      return
    }

    clearCountdown()
    snapshot = data
    lastRenderedSig = snapshotSignature(data)

    if (data.state === 'running') {
      detailsExpanded = true
      renderCard()
      startPolling(currentCard)
      return
    }

    enterTerminalState(currentCard, data, !!opts?.autoNotify)
  }

  async function hydrateFromServer(currentCard: ConfirmCardData, seq: number, silent = false) {
    if (!currentCard.appToken?.trim()) {
      syncing = false
      snapshot = null
      renderCard()
      return
    }
    try {
      await connectPromise
      if (seq !== syncSeq || card !== currentCard) return
      const latest = await fetchServerStatus(currentCard)
      if (seq !== syncSeq || card !== currentCard) return
      if (latest) {
        if (silent && latest.state === 'waiting') {
          if (formatCountdown(currentCard.expiresAt).expired) {
            applyAuthoritativeSnapshot(currentCard, latest, { autoNotify: false })
          }
          return
        }
        applyAuthoritativeSnapshot(currentCard, latest, { autoNotify: false })
        return
      }
    } catch {
      if (seq !== syncSeq || card !== currentCard) return
    }
    if (silent) {
      return
    }
    // 服务端暂不可达时，按本地过期时间降级展示（未过期才显示交互按钮）
    syncing = false
    if (formatCountdown(currentCard.expiresAt).expired) {
      clearDeliveryWatch()
      notifyState = 'hidden'
      snapshot = { state: 'expired', message: '确认卡片已过期，未执行任何改动' }
      detailsExpanded = false
      renderCard()
      return
    }
    snapshot = null
    renderCard()
    startCountdown(currentCard)
  }

  async function decide(decision: 'approve' | 'reject') {
    if (!card || !card.appToken?.trim() || busy || syncing) return
    const currentCard = card
    // 取消可能仍在途的后台静默校准，并暂停本地过期倒计时，避免临近 5 分钟边界时短暂误显为已过期
    syncSeq++
    clearCountdown()
    busy = true
    renderCard()
    try {
      const args: Record<string, unknown> = {
        approvalId: currentCard.approvalId,
        appToken: currentCard.appToken,
        decision,
      }
      if (decision === 'reject' && rejectReason.trim()) {
        args.reason = rejectReason.trim()
      }
      const res = await app.callServerTool({
        name: 'mcp_app_decide',
        arguments: args,
      })
      if (card !== currentCard) return

      if (res?.isError) {
        // 卡片可能已在其他视图或重挂载前被处理过：立即回查服务端真实状态，避免误报「执行失败：已经处理过了」
        const latest = await fetchServerStatus(currentCard).catch(() => null)
        if (card !== currentCard) return
        if (latest && latest.state !== 'waiting') {
          busy = false
          applyAuthoritativeSnapshot(currentCard, latest, { autoNotify: false })
          return
        }
      }

      const data = extractStructuredData(res) as OpSnapshot | null
      const resolved: OpSnapshot = data && typeof data.state === 'string'
        ? data
        : {
            state: decision === 'reject' ? 'rejected' : 'error',
            error: '未收到服务端响应',
          }
      busy = false
      applyAuthoritativeSnapshot(currentCard, resolved, { autoNotify: !res?.isError })
    } catch (e) {
      if (card !== currentCard) return
      const latest = await fetchServerStatus(currentCard).catch(() => null)
      if (card !== currentCard) return
      busy = false
      if (latest && latest.state !== 'waiting') {
        applyAuthoritativeSnapshot(currentCard, latest, { autoNotify: false })
        return
      }
      applyAuthoritativeSnapshot(
        currentCard,
        { state: 'error', error: e instanceof Error ? e.message : String(e) },
        { autoNotify: false },
      )
    }
  }

  async function cancelRunning() {
    if (!card || !card.appToken?.trim() || cancelling) return
    const currentCard = card
    cancelling = true
    if (runningRefs) {
      runningRefs.stopBtn.disabled = true
      runningRefs.stopBtn.textContent = '正在停止…'
    } else {
      renderCard()
    }
    try {
      const res = await app.callServerTool({
        name: 'mcp_app_cancel',
        arguments: { approvalId: currentCard.approvalId, appToken: currentCard.appToken },
      })
      if (res?.isError) {
        // 若后台卡片已因服务重启失效，立即回查状态收敛，避免卡在 running 无法退出
        const latest = await fetchServerStatus(currentCard).catch(() => null)
        if (latest && card === currentCard) {
          const normalized = normalizePersistedSnapshot(latest)
          snapshot = normalized
          lastRenderedSig = snapshotSignature(normalized)
        } else {
          const errData = extractStructuredData(res) as OpSnapshot | null
          if (errData && card === currentCard) {
            snapshot = { ...(snapshot ?? { state: 'running' }), message: errData.error || errData.message || '停止失败' }
          }
        }
      } else {
        const data = extractStructuredData(res) as OpSnapshot | null
        if (data && card === currentCard) {
          const normalized = normalizePersistedSnapshot(data)
          snapshot = normalized
          lastRenderedSig = snapshotSignature(normalized)
        }
      }
    } catch (e) {
      if (snapshot && card === currentCard) {
        snapshot = { ...snapshot, message: e instanceof Error ? e.message : String(e) }
      }
    } finally {
      cancelling = false
      if (card === currentCard) {
        if (snapshot && isTerminalState(snapshot.state)) {
          enterTerminalState(currentCard, snapshot, true)
        } else if (snapshot && !updateRunningDomInPlace(snapshot)) {
          renderCard()
        }
      }
    }
  }

  function renderCompactTerminal(currentCard: ConfirmCardData, snap: OpSnapshot) {
    countdownEl = null
    runningRefs = null
    const badge = terminalBadge(snap)
    const ui = manualNotifyLabel(notifyState)
    const note =
      snap.state === 'rejected'
        ? snap.message || ''
        : snap.state === 'error'
          ? snap.error || snap.message || ''
          : ''
    const subText = ui.hintText || note
    const subCls = ui.hintText && ui.hintTone ? `compact-sub notify-hint ${ui.hintTone}` : 'compact-sub muted'
    const rowChildren: HTMLElement[] = [
      el('span', { class: `badge ${badge.tone}` }, [badge.text]),
      el('span', { class: 'compact-title' }, [currentCard.title]),
    ]
    if (subText) {
      rowChildren.push(el('span', { class: subCls }, [subText]))
    }
    const actionNodes: HTMLElement[] = []
    if (ui.showBtn) {
      const notifyBtn = el(
        'button',
        {
          type: 'button',
          class: ui.highlighted ? 'btn primary sm' : 'link-btn',
        },
        [ui.btnText],
      )
      notifyBtn.disabled = ui.disabled
      notifyBtn.addEventListener('click', () => void manualNotifyModel(currentCard))
      actionNodes.push(notifyBtn)
    }
    const expandBtn = el('button', { type: 'button', class: 'link-btn' }, ['展开详情'])
    expandBtn.addEventListener('click', () => {
      detailsExpanded = true
      renderCard()
    })
    actionNodes.push(expandBtn)
    rowChildren.push(el('div', { class: 'compact-actions' }, actionNodes))
    root!.replaceChildren(el('div', { class: 'card compact' }, [el('div', { class: 'compact-row' }, rowChildren)]))
    markRendered()
  }

  function renderCard() {
    if (!card) return
    if (syncing) {
      renderSyncingCard(card)
      return
    }
    if (snapshot && isTerminalState(snapshot.state) && !detailsExpanded) {
      renderCompactTerminal(card, snapshot)
      return
    }

    countdownEl = null
    runningRefs = null

    const currentCard = card
    const tone = actionTone(currentCard.action, currentCard.danger)
    const countdown = formatCountdown(currentCard.expiresAt)

    const headChildren: HTMLElement[] = [
      el('span', { class: `badge ${tone}` }, [currentCard.title]),
    ]
    if (currentCard.danger) {
      headChildren.push(el('span', { class: 'badge danger solid' }, [`危险：${currentCard.danger}`]))
    }
    if (snapshot && isTerminalState(snapshot.state)) {
      const tb = terminalBadge(snapshot)
      headChildren.push(el('span', { class: `badge ${tb.tone}` }, [tb.text]))
      const collapseBtn = el('button', { type: 'button', class: 'link-btn compact-toggle' }, ['收起'])
      collapseBtn.addEventListener('click', () => {
        detailsExpanded = false
        renderCard()
      })
      headChildren.push(collapseBtn)
    } else {
      headChildren.push(
        el('span', { class: 'pill muted' }, [
          currentCard.desktopOnline ? 'Ferry 桌面端后台执行' : '桌面端未打开 · 直接执行',
        ]),
      )
    }

    const rows: HTMLElement[] = []
    const addRow = (label: string, value: string, cls = '') => {
      if (!value) return
      rows.push(
        el('div', { class: 'meta-row' }, [
          el('span', { class: 'meta-label' }, [label]),
          el('span', { class: `meta-val ${cls}`.trim() }, [value]),
        ]),
      )
    }
    if (currentCard.project) addRow('项目', currentCard.project)
    if (currentCard.dbTargets && currentCard.dbTargets.length > 1) {
      addRow('批量目标', `共 ${currentCard.dbTargets.length} 个数据库`)
      addRow('遇错策略', currentCard.onFailure === 'continue' ? '出错后继续执行其余库并汇总' : '任一库出错立即停止')
    } else if (currentCard.targetSummary) {
      addRow('目标', currentCard.targetSummary, 'mono')
    }
    if (currentCard.dbEstimate && !(currentCard.dbTargets && currentCard.dbTargets.length > 1)) {
      const big = (currentCard.dbEstimateMax ?? 0) >= 1000
      addRow('影响行数', `${currentCard.dbEstimate}（EXPLAIN 估算）`, big ? 'danger' : 'warn')
    }
    addRow('理由', currentCard.reason || '（未说明）', currentCard.reason ? 'reason' : 'muted')

    const bodyNodes: HTMLElement[] = [
      el('div', { class: 'head' }, headChildren),
      el('div', { class: 'meta' }, rows),
    ]

    if (currentCard.dbTargets && currentCard.dbTargets.length > 1) {
      const list = el('div', { class: 'db-targets-list' })
      for (const t of currentCard.dbTargets) {
        const rowChildren: (Node | string)[] = [
          el('span', { class: 'mono' }, [formatDbTargetLine(t)]),
        ]
        if (t.dbEstimate) {
          const big = (t.dbEstimateMax ?? 0) >= 1000
          rowChildren.push(
            el('span', { class: `db-target-est ${big ? 'danger' : 'warn'}` }, [t.dbEstimate]),
          )
        }
        list.append(el('div', { class: 'db-target-row' }, rowChildren))
      }
      bodyNodes.push(
        el('div', { class: 'code-wrap' }, [
          el('div', { class: 'code-title' }, [`将依次执行以下 ${currentCard.dbTargets.length} 个数据库：`]),
          list,
        ]),
      )
    }

    if (currentCard.detail && currentCard.detail.length > 0) {
      const hasMultiline = currentCard.detail.some((d) => d.includes('\n'))
      if (hasMultiline) {
        const header = currentCard.detail[0]
        const rest = currentCard.detail.slice(1).join('\n')
        const key = 'detail'
        bodyNodes.push(
          renderCodeBlock(header, rest || header, expandedBlocks.has(key), () => {
            if (expandedBlocks.has(key)) expandedBlocks.delete(key)
            else expandedBlocks.add(key)
            renderCard()
          }),
        )
      } else {
        const ul = el('ul', { class: 'detail-list' })
        for (const d of currentCard.detail) ul.append(el('li', {}, [d]))
        bodyNodes.push(ul)
      }
    }

    if (currentCard.content) {
      const key = 'content'
      bodyNodes.push(
        renderCodeBlock('将写入的 ferry.yaml（已有文件不会覆盖）：', currentCard.content, expandedBlocks.has(key), () => {
          if (expandedBlocks.has(key)) expandedBlocks.delete(key)
          else expandedBlocks.add(key)
          renderCard()
        }),
      )
    }

    if (snapshot) {
      const statusCls =
        snapshot.state === 'done'
          ? 'status ok'
          : snapshot.state === 'running' || snapshot.state === 'waiting'
            ? 'status running'
            : snapshot.state === 'rejected' || snapshot.state === 'expired'
              ? 'status neutral'
              : 'status fail'
      const statusTitle =
        snapshot.state === 'done'
          ? '执行完成'
          : snapshot.state === 'running'
            ? `正在执行…${snapshot.elapsed ? `（${snapshot.elapsed}）` : ''}`
            : snapshot.state === 'rejected'
              ? '已拒绝'
              : snapshot.state === 'expired'
                ? '已过期'
                : '执行失败'
      const titleEl = el('div', { class: 'status-head' }, [statusTitle])
      const statusHeadRow = el('div', { class: 'status-head-row' }, [titleEl])
      let stopBtn: HTMLButtonElement | null = null
      if (snapshot.state === 'running') {
        stopBtn = el('button', { type: 'button', class: 'btn danger sm' }, [cancelling ? '正在停止…' : '停止执行'])
        stopBtn.disabled = cancelling
        stopBtn.addEventListener('click', () => void cancelRunning())
        statusHeadRow.append(stopBtn)
      } else if (isTerminalState(snapshot.state)) {
        const ui = manualNotifyLabel(notifyState)
        if (ui.hintText || ui.showBtn) {
          const statusActions: HTMLElement[] = []
          if (ui.hintText) {
            statusActions.push(
              el('span', { class: `notify-hint ${ui.hintTone || 'muted'}`.trim() }, [ui.hintText]),
            )
          }
          if (ui.showBtn) {
            const notifyBtn = el(
              'button',
              {
                type: 'button',
                class: ui.highlighted ? 'btn primary sm' : 'btn sm',
              },
              [ui.btnText],
            )
            notifyBtn.disabled = ui.disabled
            notifyBtn.addEventListener('click', () => void manualNotifyModel(currentCard))
            statusActions.push(notifyBtn)
          }
          statusHeadRow.append(el('div', { class: 'status-actions' }, statusActions))
        }
      }
      const statusBox = el('div', { class: statusCls }, [statusHeadRow])
      const msgEl = el('div', { class: 'status-msg' }, [snapshot.message ?? ''])
      if (!snapshot.message) msgEl.style.display = 'none'
      statusBox.append(msgEl)

      const errEl = el('div', { class: 'status-msg fail-text' }, [snapshot.error ?? ''])
      if (!snapshot.error) errEl.style.display = 'none'
      statusBox.append(errEl)

      const logText =
        snapshot.progress && snapshot.progress.length > 0
          ? snapshot.progress.slice(-12).join('\n')
          : snapshot.log && snapshot.log.length > 0
            ? snapshot.log.slice(-20).join('\n')
            : ''
      const logEl = el('pre', { class: 'code-pre compact' }, [logText])
      if (!logText) logEl.style.display = 'none'
      statusBox.append(logEl)

      const resultText =
        snapshot.result !== undefined
          ? typeof snapshot.result === 'string'
            ? snapshot.result
            : JSON.stringify(snapshot.result, null, 2)
          : ''
      const resultEl = el('pre', { class: 'code-pre compact' }, [resultText])
      if (!resultText) resultEl.style.display = 'none'
      statusBox.append(resultEl)

      if (snapshot.state === 'running' && stopBtn) {
        runningRefs = { titleEl, stopBtn, msgEl, errEl, logEl, resultEl }
      }
      bodyNodes.push(statusBox)
    } else if (!currentCard.appToken?.trim()) {
      const statusBox = el('div', { class: 'status fail' }, [
        el('div', { class: 'status-head-row' }, [
          el('div', { class: 'status-head' }, ['当前客户端未传递安全令牌，无法在卡片内确认']),
        ]),
        el('div', { class: 'status-msg' }, [
          '当前 MCP 客户端在转发工具结果时剥离了 _meta 安全令牌（appToken），为保障审批安全已禁用卡片内「同意执行 / 拒绝」操作。',
        ]),
        el('div', { class: 'status-msg muted' }, [
          '请前往 Ferry 桌面版「设置 → 命令行与 MCP」，将改动确认渠道切换为「桌面端确认」或「表单 / 两段式确认」后重新发起操作。',
        ]),
      ])
      bodyNodes.push(statusBox)
    } else {
      if (showRejectReason) {
        const input = el('input', {
          type: 'text',
          class: 'reason-input',
          placeholder: '可选：说明拒绝原因（将发给 AI），按 Enter 直接拒绝',
        })
        input.value = rejectReason
        input.disabled = busy || countdown.expired
        input.addEventListener('input', () => {
          rejectReason = input.value
        })
        input.addEventListener('keydown', (e) => {
          if (shouldSubmitRejectOnKeydown(e, busy, countdown.expired)) {
            e.preventDefault()
            void decide('reject')
          }
        })
        bodyNodes.push(el('div', { class: 'reason-row' }, [input]))
      }

      const reasonToggle = el('button', { type: 'button', class: 'link-btn' }, [
        showRejectReason ? '收起拒因' : '带理由拒绝',
      ])
      reasonToggle.disabled = busy || countdown.expired
      reasonToggle.addEventListener('click', () => {
        showRejectReason = !showRejectReason
        renderCard()
      })
      const rejectBtn = el('button', { type: 'button', class: 'btn secondary' }, ['拒绝'])
      const approveBtn = el(
        'button',
        { type: 'button', class: `btn ${tone === 'danger' ? 'danger' : 'primary'}` },
        [busy ? '正在提交…' : '同意执行'],
      )
      rejectBtn.disabled = busy || countdown.expired
      approveBtn.disabled = busy || countdown.expired
      rejectBtn.addEventListener('click', () => void decide('reject'))
      approveBtn.addEventListener('click', () => void decide('approve'))

      const showExpired = !busy && countdown.expired
      const cdEl = el('span', { class: `countdown ${showExpired ? 'fail-text' : 'muted'}` }, [
        busy ? '正在提交确认…' : countdown.text,
      ])
      countdownEl = cdEl

      bodyNodes.push(
        el('div', { class: 'foot' }, [
          cdEl,
          el('div', { class: 'actions' }, [reasonToggle, rejectBtn, approveBtn]),
        ]),
      )
    }

    root!.replaceChildren(el('div', { class: 'card' }, bodyNodes))
    markRendered()
  }

  app.onhostcontextchanged = (ctx) => applyContext(ctx)

  app.ontoolinput = () => {
    // 已有卡片时不因宿主重复派发 tool-input 而闪回加载态
    if (card) return
    renderLoading('正在预检操作并生成确认预览…')
  }

  app.ontoolcancelled = () => {
    clearTimers()
    if (!snapshot) {
      notifyState = 'hidden'
      snapshot = { state: 'rejected', message: '操作已取消' }
      detailsExpanded = false
      renderCard()
    }
  }

  app.ontoolresult = (result) => {
    const data = extractStructuredData(result)
    if (shouldIgnoreToolResult(card, data)) return
    clearTimers()
    if (data && data.kind === 'ferry-confirm-card') {
      const nextCard = data as unknown as ConfirmCardData
      const seq = ++syncSeq
      card = nextCard
      snapshot = null
      busy = false
      cancelling = false
      notifyState = 'hidden'
      autoNotified = false
      unlistenedSince = 0
      deliveryWatchStartedAt = 0
      showRejectReason = false
      rejectReason = ''
      detailsExpanded = false
      lastRenderedSig = ''
      expandedBlocks.clear()
      if (!nextCard.appToken?.trim()) {
        syncing = false
        renderCard()
        return
      }
      if (isFreshConfirmCard(nextCard)) {
        syncing = false
        renderCard()
        startCountdown(nextCard)
        void hydrateFromServer(nextCard, seq, true)
        return
      }
      syncing = true
      renderSyncingCard(nextCard)
      void hydrateFromServer(nextCard, seq, false)
      return
    }
    card = null
    snapshot = null
    syncing = false
    if (data) {
      renderGenericResult(data, result.isError)
    } else {
      renderLoading(result.isError ? '操作未执行' : '操作已完成')
    }
  }

  const connectPromise = app
    .connect()
    .then(() => {
      connected = true
      applyContext(app.getHostContext())
      maybeStartAutoResize()
    })
    .catch(() => undefined)

  return {
    dispose: () => {
      clearTimers()
      cleanupResize?.()
      cleanupResize = undefined
    },
  }
}

function mount() {
  const root = document.getElementById('app')
  if (!root) return
  const app = new App({ name: 'ferry-confirm', version: '1.0.0' }, {}, { autoResize: false })
  mountConfirmApp(root, app as unknown as ConfirmAppClient)
}

if (typeof document !== 'undefined') {
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mount)
  } else {
    mount()
  }
}

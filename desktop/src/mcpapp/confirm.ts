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
  persisted?: boolean
  progress?: string[]
  approval?: string
  result?: unknown
  log?: string[]
  error?: string
  message?: string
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

export function formatOutcomeMessage(card: ConfirmCardData, snap: OpSnapshot): string {
  if (snap.state === 'rejected') {
    const why = snap.message && !snap.message.startsWith('已拒绝，未执行') ? `（原因：${snap.message.replace(/^已拒绝：/, '')}）` : ''
    return `我已在 Ferry 确认卡片中拒绝执行「${card.title}」（ID: ${card.opId}）${why}。不要换方式重试，请根据需要询问我接下来的处理方式。`
  }
  if (snap.state === 'done') {
    const parts = [`我已在 Ferry 确认卡片中同意执行「${card.title}」（ID: ${card.opId}），操作已完成。`]
    if (snap.result !== undefined) {
      const txt = typeof snap.result === 'string' ? snap.result : JSON.stringify(snap.result)
      if (txt) parts.push(`结果：${txt.length > 1200 ? txt.slice(0, 1200) + '…' : txt}`)
    }
    parts.push('请基于这个结果继续汇报或执行后续步骤。')
    return parts.join('\n')
  }
  const detail = snap.error || snap.message || '执行失败'
  const parts = [`我已在 Ferry 确认卡片中同意执行「${card.title}」（ID: ${card.opId}），但执行失败：${detail}`]
  if (snap.log && snap.log.length > 0) {
    parts.push('过程日志：\n' + snap.log.slice(-15).join('\n'))
  }
  parts.push('请帮我分析原因并说明建议的处理方式。')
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

export function classifyCodeLine(line: string): 'add' | 'del' | 'hunk' | '' {
  if (line.startsWith('+ ') || (line.startsWith('+') && !line.startsWith('+++'))) return 'add'
  if (line.startsWith('- ') || (line.startsWith('-') && !line.startsWith('---'))) return 'del'
  if (line.startsWith('@@')) return 'hunk'
  return ''
}

export function extractStructuredData(result: unknown): Record<string, unknown> | null {
  if (!result || typeof result !== 'object') return null
  const r = result as { structuredContent?: unknown; content?: { type?: string; text?: string }[] }
  if (r.structuredContent && typeof r.structuredContent === 'object') {
    return r.structuredContent as Record<string, unknown>
  }
  const text = r.content?.find((c) => c.type === 'text' && typeof c.text === 'string')?.text
  if (!text) return null
  try {
    const parsed = JSON.parse(text)
    if (parsed && typeof parsed === 'object') return parsed as Record<string, unknown>
  } catch {
    return { kind: 'text', text }
  }
  return null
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

function mount() {
  const root = document.getElementById('app')
  if (!root) return

  const app = new App({ name: 'ferry-confirm', version: '1.0.0' }, {})

  let card: ConfirmCardData | null = null
  let snapshot: OpSnapshot | null = null
  let syncing = false
  let busy = false
  let cancelling = false
  let notified = false
  let showRejectReason = false
  let rejectReason = ''
  let detailsExpanded = false
  const expandedBlocks = new Set<string>()

  let syncSeq = 0
  let lastRenderedSig = ''
  let countdownTimer: number | undefined
  let pollTimer: number | undefined
  let notifyTimer: number | undefined

  // 局部更新引用：倒计时与运行中轮询只更新文字节点，不整树 replaceChildren，彻底消除 1Hz/1.5Hz 闪烁
  let countdownEl: HTMLElement | null = null
  let runningRefs: RunningDomRefs | null = null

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

  function clearTimers() {
    clearCountdown()
    clearPoll()
    if (notifyTimer !== undefined) {
      window.clearTimeout(notifyTimer)
      notifyTimer = undefined
    }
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

  async function sendOutcomeToModel(currentCard: ConfirmCardData, snap: OpSnapshot) {
    if (snap.state === 'expired') return
    const text = formatOutcomeMessage(currentCard, snap)
    try {
      const caps = app.getHostCapabilities()
      // 优先使用 sendMessage 自动唤醒模型继续处理结果；宿主不支持时退回到 updateModelContext
      if (caps?.message) {
        const res = await app.sendMessage({ role: 'user', content: [{ type: 'text', text }] })
        if (!res?.isError) return
      }
      if (caps?.updateModelContext) {
        await app.updateModelContext({ content: [{ type: 'text', text }] })
      }
    } catch {
      // 宿主不支持或当前视图无对话上下文时忽略
    }
  }

  function scheduleNotifyModel(currentCard: ConfirmCardData, snap: OpSnapshot) {
    if (notified || snap.state === 'expired') return
    notified = true
    // 模型正在通过 task_status 实时等待或已拿到终态结果时，不再重复发消息打断当前轮次
    if (snap.modelListening) return
    // 短暂延迟后再确认一次 modelListening，避免模型刚好在两轮 task_status 之间间隙触发重复唤醒
    notifyTimer = window.setTimeout(() => {
      notifyTimer = undefined
      void (async () => {
        try {
          const latest = await fetchServerStatus(currentCard)
          if (latest?.modelListening) return
        } catch {
          // 查询失败时继续尝试唤醒模型
        }
        await sendOutcomeToModel(currentCard, snap)
      })()
    }, 1500)
  }

  function startCountdown(currentCard: ConfirmCardData) {
    clearCountdown()
    countdownTimer = window.setInterval(() => {
      if (card !== currentCard || snapshot || syncing) {
        clearCountdown()
        return
      }
      const c = formatCountdown(currentCard.expiresAt)
      if (c.expired) {
        clearCountdown()
        notified = true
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
      const data = await fetchServerStatus(currentCard)
      if (!data || card !== currentCard) return
      const nextSig = snapshotSignature(data)
      if (data.state === 'running') {
        if (nextSig === lastRenderedSig) return
        snapshot = data
        lastRenderedSig = nextSig
        if (!updateRunningDomInPlace(data)) renderCard()
        return
      }
      if (isTerminalState(data.state)) {
        clearPoll()
        clearCountdown()
        snapshot = data
        lastRenderedSig = nextSig
        detailsExpanded = !shouldStartCompact(data.state)
        renderCard()
        scheduleNotifyModel(currentCard, data)
      }
    } catch {
      // 单次轮询失败时等待下一次
    }
  }

  function applyAuthoritativeSnapshot(currentCard: ConfirmCardData, data: OpSnapshot, fromHydration: boolean) {
    if (card !== currentCard) return
    syncing = false
    if (data.state === 'waiting') {
      if (formatCountdown(currentCard.expiresAt).expired) {
        notified = true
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

    clearPoll()
    if (fromHydration) {
      // 宿主重挂载旧卡片恢复终态时，不重复向模型发送唤醒消息
      notified = true
    }
    detailsExpanded = !shouldStartCompact(data.state)
    renderCard()
    if (!fromHydration) {
      scheduleNotifyModel(currentCard, data)
    }
  }

  async function hydrateFromServer(currentCard: ConfirmCardData, seq: number) {
    try {
      await connectPromise
      const latest = await fetchServerStatus(currentCard)
      if (seq !== syncSeq || card !== currentCard) return
      if (latest) {
        applyAuthoritativeSnapshot(currentCard, latest, true)
        return
      }
    } catch {
      if (seq !== syncSeq || card !== currentCard) return
    }
    // 服务端暂不可达时，按本地过期时间降级展示（未过期才显示交互按钮）
    syncing = false
    if (formatCountdown(currentCard.expiresAt).expired) {
      notified = true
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
    if (!card || busy || syncing) return
    const currentCard = card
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
          applyAuthoritativeSnapshot(currentCard, latest, true)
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
      applyAuthoritativeSnapshot(currentCard, resolved, false)
    } catch (e) {
      if (card !== currentCard) return
      const latest = await fetchServerStatus(currentCard).catch(() => null)
      if (card !== currentCard) return
      busy = false
      if (latest && latest.state !== 'waiting') {
        applyAuthoritativeSnapshot(currentCard, latest, true)
        return
      }
      applyAuthoritativeSnapshot(
        currentCard,
        { state: 'error', error: e instanceof Error ? e.message : String(e) },
        false,
      )
    }
  }

  async function cancelRunning() {
    if (!card || cancelling) return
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
      const data = extractStructuredData(res) as OpSnapshot | null
      if (data && card === currentCard) {
        snapshot = data
        lastRenderedSig = snapshotSignature(data)
      }
    } catch (e) {
      if (snapshot && card === currentCard) {
        snapshot = { ...snapshot, message: e instanceof Error ? e.message : String(e) }
      }
    } finally {
      cancelling = false
      if (card === currentCard) {
        if (snapshot && isTerminalState(snapshot.state)) {
          clearPoll()
          detailsExpanded = !shouldStartCompact(snapshot.state)
          renderCard()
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
    const note =
      snap.state === 'rejected'
        ? snap.message || ''
        : snap.state === 'error'
          ? snap.error || snap.message || ''
          : ''
    const rowChildren: HTMLElement[] = [
      el('span', { class: `badge ${badge.tone}` }, [badge.text]),
      el('span', { class: 'compact-title' }, [currentCard.title]),
    ]
    if (note) {
      rowChildren.push(el('span', { class: 'compact-sub muted' }, [note]))
    }
    const expandBtn = el('button', { type: 'button', class: 'link-btn compact-toggle' }, ['展开详情'])
    expandBtn.addEventListener('click', () => {
      detailsExpanded = true
      renderCard()
    })
    rowChildren.push(expandBtn)
    root!.replaceChildren(el('div', { class: 'card compact' }, [el('div', { class: 'compact-row' }, rowChildren)]))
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
          if (e.key === 'Enter' && !busy && !countdown.expired) {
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

      const cdEl = el('span', { class: `countdown ${countdown.expired ? 'fail-text' : 'muted'}` }, [countdown.text])
      countdownEl = cdEl

      bodyNodes.push(
        el('div', { class: 'foot' }, [
          cdEl,
          el('div', { class: 'actions' }, [reasonToggle, rejectBtn, approveBtn]),
        ]),
      )
    }

    root!.replaceChildren(el('div', { class: 'card' }, bodyNodes))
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
      notified = true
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
      syncing = true
      busy = false
      cancelling = false
      notified = false
      showRejectReason = false
      rejectReason = ''
      detailsExpanded = false
      lastRenderedSig = ''
      expandedBlocks.clear()
      renderSyncingCard(nextCard)
      void hydrateFromServer(nextCard, seq)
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
      applyContext(app.getHostContext())
    })
    .catch(() => undefined)
}

if (typeof document !== 'undefined') {
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mount)
  } else {
    mount()
  }
}

import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  FRESH_CARD_WINDOW_MS,
  UNLISTENED_HINT_DELAY_MS,
  actionTone,
  canNotifyOutcome,
  classifyCodeLine,
  extractStructuredData,
  formatCountdown,
  formatDbTargetLine,
  formatOutcomeMessage,
  isFreshConfirmCard,
  isTerminalState,
  manualNotifyLabel,
  mountConfirmApp,
  normalizePersistedSnapshot,
  resolveManualNotifyState,
  shouldAutoNotifyOutcome,
  shouldIgnoreToolResult,
  shouldStartCompact,
  shouldSubmitRejectOnKeydown,
  shouldTickCountdown,
  snapshotSignature,
  terminalBadge,
  type ConfirmAppClient,
  type ConfirmCardData,
} from './confirm'

describe('MCP App 确认卡片辅助逻辑', () => {
  it('按操作类型与危险标记区分色调', () => {
    expect(actionTone('deploy')).toBe('warning')
    expect(actionTone('deploy', '危险原因')).toBe('danger')
    expect(actionTone('rollback')).toBe('danger')
    expect(actionTone('db-exec')).toBe('danger')
    expect(actionTone('backup-run')).toBe('primary')
  })

  it('正确计算倒计时与过期状态', () => {
    const base = Date.parse('2026-11-25T10:00:00Z')
    expect(formatCountdown('2026-11-25T10:02:05Z', base)).toEqual({ text: '2:05 后过期', expired: false })
    expect(formatCountdown('2026-11-25T09:59:59Z', base)).toEqual({ text: '已过期，请重新发起', expired: true })
  })

  it('识别差异高亮行（增、删、区块头）', () => {
    expect(classifyCodeLine('+ new line')).toBe('add')
    expect(classifyCodeLine('- old line')).toBe('del')
    expect(classifyCodeLine('+++ b/file')).toBe('')
    expect(classifyCodeLine('--- a/file')).toBe('')
    expect(classifyCodeLine('@@ -1,2 +1,3 @@')).toBe('hunk')
    expect(classifyCodeLine('  unchanged')).toBe('')
  })

  it('优先读取 structuredContent，并兼容 JSON 与纯文本 content', () => {
    expect(extractStructuredData({ structuredContent: { kind: 'ferry-confirm-card', opId: '1' } })).toEqual({
      kind: 'ferry-confirm-card',
      opId: '1',
    })
    expect(extractStructuredData({ content: [{ type: 'text', text: '{"state":"完成"}' }] })).toEqual({ state: '完成' })
    expect(extractStructuredData({ content: [{ type: 'text', text: '普通错误文本' }] })).toEqual({
      kind: 'text',
      text: '普通错误文本',
    })
    expect(extractStructuredData(null)).toBeNull()
  })

  it('按执行结果生成手动发回给模型的精简续接消息', () => {
    const card: ConfirmCardData = {
      kind: 'ferry-confirm-card',
      approvalId: 'app-1',
      appToken: 'tok',
      opId: 'op-123',
      title: '重启 File（tunnel）',
      action: 'restart',
      actionLabel: '重启',
      desktopOnline: true,
      expiresAt: '2026-11-25T10:05:00Z',
    }

    const doneMsg = formatOutcomeMessage(card, { state: 'done', result: { status: 'ok' } })
    expect(doneMsg).toContain('同意执行「重启 File（tunnel）」')
    expect(doneMsg).toContain('op-123')
    expect(doneMsg).toContain('"status":"ok"')
    expect(doneMsg).not.toContain('task_status(')

    const batchCard: ConfirmCardData = {
      ...card,
      opId: 'ee94e2d4d92c',
      title: '批量改数据库 6 个库（6 条语句）',
      action: 'db-exec',
    }
    const batchMsg = formatOutcomeMessage(batchCard, {
      state: 'done',
      result: {
        batch: true,
        total: 6,
        succeeded: 6,
        failed: 0,
        skipped: 0,
        results: [{ sql: 'UPDATE t SET id = 1'.repeat(60) }],
      },
    })
    expect(batchMsg).toContain('结果摘要：共 6 个目标，成功 6，失败 0')
    expect(batchMsg).toContain('task_status(id="ee94e2d4d92c")')
    expect(batchMsg).not.toContain('UPDATE t SET')

    const largeMsg = formatOutcomeMessage(card, {
      state: 'done',
      result: { payload: 'x'.repeat(600) },
    })
    expect(largeMsg).toContain('task_status(id="op-123")')
    expect(largeMsg).not.toContain('x'.repeat(200))

    const rejMsg = formatOutcomeMessage(card, { state: 'rejected', message: '已拒绝，未执行任何改动' })
    expect(rejMsg).toContain('拒绝执行「重启 File（tunnel）」')
    expect(rejMsg).toContain('不要换方式重试')

    const rejWithReason = formatOutcomeMessage(card, { state: 'rejected', message: '已拒绝：等我改完配置再重启' })
    expect(rejWithReason).toContain('等我改完配置再重启')

    const errMsg = formatOutcomeMessage(card, {
      state: 'error',
      error: 'systemd 启动超时',
      log: ['line1', 'line2'],
    })
    expect(errMsg).toContain('执行失败：systemd 启动超时')
    expect(errMsg).toContain('line1\nline2')
    expect(errMsg).toContain('task_status(id="op-123")')
  })

  it('续接状态机：按 modelDelivered / modelListening / 宿主能力准确判定自动续接与降级提示', () => {
    // 非终态、过期、持久化旧记录、已投递给模型、宿主无通知能力 -> canNotifyOutcome 返回 false
    expect(canNotifyOutcome(null, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'running' }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'expired' }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', persisted: true }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: true }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: false }, false)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: false }, true)).toBe(true)

    // 自动续接守卫：默认模式（autoResume=false）绝不自动发送；仅 autoResume=true 且实时终态 + 宿主支持 + 模型未监听时返回 true
    expect(shouldAutoNotifyOutcome({ state: 'done', modelListening: false, modelDelivered: false }, { message: true, updateModelContext: true }, false)).toBe(false)
    expect(shouldAutoNotifyOutcome({ state: 'done', modelListening: false, modelDelivered: false }, { message: true, updateModelContext: false }, true)).toBe(true)
    expect(shouldAutoNotifyOutcome({ state: 'rejected', modelListening: false, modelDelivered: false }, { message: false, updateModelContext: true }, true)).toBe(true)
    expect(shouldAutoNotifyOutcome({ state: 'done', modelListening: true, modelDelivered: false }, { message: true, updateModelContext: true }, true)).toBe(false)
    expect(shouldAutoNotifyOutcome({ state: 'done', modelListening: false, modelDelivered: true }, { message: true, updateModelContext: true }, true)).toBe(false)
    expect(shouldAutoNotifyOutcome({ state: 'done', persisted: true }, { message: true, updateModelContext: true }, true)).toBe(false)
    expect(shouldAutoNotifyOutcome({ state: 'expired' }, { message: true, updateModelContext: true }, true)).toBe(false)
    expect(shouldAutoNotifyOutcome({ state: 'done', modelListening: false, modelDelivered: false }, { message: false, updateModelContext: false }, true)).toBe(false)

    // 模型正在 task_status 阻塞等待或宽限期内：静默 waiting，不展示按钮或引导提示避免闪烁
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: true, modelDelivered: false }, true, 30_000, 'hidden'),
    ).toBe('waiting')
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: true, modelDelivered: false }, false, 30_000, 'hidden', true),
    ).toBe('waiting')
    expect(manualNotifyLabel('waiting').showBtn).toBe(false)

    // 宿主不支持 message / updateModelContext：默认同会话模式下保持 hidden；autoResume 模式下提示用户手动回复继续
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: false, modelDelivered: false }, false, 0, 'hidden', false),
    ).toBe('hidden')
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: false, modelDelivered: false }, false, 0, 'hidden', true),
    ).toBe('unsupported')
    expect(manualNotifyLabel('unsupported')).toMatchObject({
      showBtn: false,
      hintText: '请回复「继续」让 AI 处理结果',
    })

    // 模型尚未监听且未满 15s：提供低调的手动「继续对话」入口
    expect(
      resolveManualNotifyState(
        { state: 'done', modelListening: false, modelDelivered: false },
        true,
        UNLISTENED_HINT_DELAY_MS - 1,
        'hidden',
      ),
    ).toBe('ready')
    expect(manualNotifyLabel('ready')).toMatchObject({ showBtn: true, btnText: '继续对话', highlighted: false })

    // 超过 15s 模型仍未读取结果：高亮提示「AI 尚未读取结果」+「通知 AI 继续」
    expect(
      resolveManualNotifyState(
        { state: 'done', modelListening: false, modelDelivered: false },
        true,
        UNLISTENED_HINT_DELAY_MS,
        'ready',
      ),
    ).toBe('highlighted')
    expect(manualNotifyLabel('highlighted')).toMatchObject({
      showBtn: true,
      btnText: '通知 AI 继续',
      hintText: 'AI 尚未读取结果',
      hintTone: 'warn',
      highlighted: true,
    })

    // 模型随后通过 task_status 读走终态：按钮自动消失
    expect(
      resolveManualNotifyState(
        { state: 'done', modelListening: true, modelDelivered: true },
        true,
        20_000,
        'highlighted',
      ),
    ).toBe('hidden')

    // 用户已点击发送 / 已完成反馈状态具有粘性，不被后台轮询覆盖
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: false, modelDelivered: false }, true, 20_000, 'sent'),
    ).toBe('sent')
    expect(
      resolveManualNotifyState(
        { state: 'done', modelListening: true, modelDelivered: true },
        true,
        20_000,
        'delivered',
      ),
    ).toBe('delivered')
    expect(manualNotifyLabel('sent')).toMatchObject({ showBtn: false, hintText: '已通知 AI', hintTone: 'ok' })
    expect(manualNotifyLabel('context')).toMatchObject({
      showBtn: false,
      hintText: '已附到下条消息，回复即可继续',
      hintTone: 'ok',
    })
    expect(manualNotifyLabel('delivered')).toMatchObject({ showBtn: false, hintText: 'AI 已读取结果', hintTone: 'ok' })
    expect(manualNotifyLabel('error')).toMatchObject({ showBtn: true, btnText: '重试通知 AI', hintTone: 'fail' })
  })

  it('识别新建卡片免同步占位窗口（createdAt 在 15 秒内且未过期）', () => {
    const now = Date.parse('2026-12-30T10:00:10.000Z')
    const validExp = '2026-12-30T10:05:00.000Z'
    expect(isFreshConfirmCard({ createdAt: '2026-12-30T10:00:08.000Z', expiresAt: validExp }, now)).toBe(true)
    expect(isFreshConfirmCard({ createdAt: new Date(now - FRESH_CARD_WINDOW_MS).toISOString(), expiresAt: validExp }, now)).toBe(true)
    expect(isFreshConfirmCard({ createdAt: new Date(now - FRESH_CARD_WINDOW_MS - 1).toISOString(), expiresAt: validExp }, now)).toBe(false)
    expect(isFreshConfirmCard({ createdAt: undefined, expiresAt: validExp }, now)).toBe(false)
    expect(isFreshConfirmCard({ createdAt: '2026-12-30T10:00:09.000Z', expiresAt: '2026-12-30T09:59:59.000Z' }, now)).toBe(false)
  })

  it('格式化批量数据库目标行（SQL / Redis / 本机直连 / 经服务器）', () => {
    expect(
      formatDbTargetLine({ db: 'c1', dbName: '业务库A', dbKind: 'mysql', database: 'app', target: 'srv-a', host: '10.0.0.1' }),
    ).toBe('业务库A / app（srv-a · 10.0.0.1）')
    expect(
      formatDbTargetLine({ db: 'c2', dbName: '本机库', dbKind: 'sqlite', database: '' }),
    ).toBe('本机库 / 默认库（本机直连）')
    expect(
      formatDbTargetLine({ db: 'r1', dbName: '缓存1', dbKind: 'redis', database: '3', target: 'srv-r' }),
    ).toBe('缓存1 / db3（srv-r）')
  })

  it('区分终态与紧凑折叠策略，并对重复下发的同卡片 tool-result 保持幂等', () => {
    expect(isTerminalState('done')).toBe(true)
    expect(isTerminalState('rejected')).toBe(true)
    expect(isTerminalState('expired')).toBe(true)
    expect(isTerminalState('error')).toBe(true)
    expect(isTerminalState('waiting')).toBe(false)
    expect(isTerminalState('running')).toBe(false)

    expect(shouldStartCompact('done')).toBe(true)
    expect(shouldStartCompact('rejected')).toBe(true)
    expect(shouldStartCompact('expired')).toBe(true)
    expect(shouldStartCompact('error')).toBe(false)

    expect(terminalBadge({ state: 'done' })).toEqual({ text: '已完成', tone: 'success' })
    expect(terminalBadge({ state: 'rejected' })).toEqual({ text: '已拒绝', tone: 'muted' })
    expect(terminalBadge({ state: 'expired' })).toEqual({ text: '已过期', tone: 'muted' })
    expect(terminalBadge({ state: 'error' })).toEqual({ text: '执行失败', tone: 'danger' })

    const card: ConfirmCardData = {
      kind: 'ferry-confirm-card',
      approvalId: 'same-id',
      appToken: 'tok',
      opId: 'op-1',
      title: '放行端口',
      action: 'port-open',
      actionLabel: '放行端口',
      desktopOnline: true,
      expiresAt: '2026-11-30T12:00:00Z',
    }
    expect(shouldIgnoreToolResult(card, { kind: 'ferry-confirm-card', approvalId: 'same-id' })).toBe(true)
    expect(shouldIgnoreToolResult(card, { kind: 'ferry-confirm-card', approvalId: 'other-id' })).toBe(false)
    expect(shouldIgnoreToolResult(null, { kind: 'ferry-confirm-card', approvalId: 'same-id' })).toBe(false)

    const s1 = snapshotSignature({ state: 'running', elapsed: '5s', progress: ['step1'] })
    const s2 = snapshotSignature({ state: 'running', elapsed: '5s', progress: ['step1'] })
    const s3 = snapshotSignature({ state: 'running', elapsed: '6s', progress: ['step1', 'step2'] })
    expect(s1).toBe(s2)
    expect(s1).not.toBe(s3)
  })

  it('B008: 从 _meta 提取 appToken（支持 appToken / ferry/appToken / ferry.appToken），不污染原 structuredContent', () => {
    const rawStructured = { kind: 'ferry-confirm-card', approvalId: 'a1', opId: 'op-1' }
    const out1 = extractStructuredData({
      _meta: { appToken: 'tok-from-meta' },
      structuredContent: rawStructured,
    })
    expect(out1).toEqual({
      kind: 'ferry-confirm-card',
      approvalId: 'a1',
      opId: 'op-1',
      appToken: 'tok-from-meta',
    })
    // 绝不就地修改宿主传入的 structuredContent 引用
    expect('appToken' in rawStructured).toBe(false)

    expect(
      extractStructuredData({
        _meta: { 'ferry/appToken': 'tok-namespaced' },
        structuredContent: { kind: 'ferry-confirm-card', approvalId: 'a2' },
      })?.appToken,
    ).toBe('tok-namespaced')

    expect(
      extractStructuredData({
        _meta: { ferry: { appToken: 'tok-nested' } },
        structuredContent: { kind: 'ferry-confirm-card', approvalId: 'a3' },
      })?.appToken,
    ).toBe('tok-nested')
  })

  it('B018: 持久化 running 状态收敛为终态 error，停止无限轮询并提示原因', () => {
    const normalized = normalizePersistedSnapshot({ state: 'running', persisted: true, id: 'op-1', title: '部署 api' })
    expect(normalized.state).toBe('error')
    expect(normalized.error).toContain('已重启')
    expect(isTerminalState(normalized.state)).toBe(true)

    // 内存活跃的 running 状态不受影响
    expect(normalizePersistedSnapshot({ state: 'running', id: 'op-1' })).toEqual({ state: 'running', id: 'op-1' })
  })

  it('B021: 拒绝理由输入框 Enter 快捷键在 IME 组合态（isComposing / keyCode=229）下绝不误触发拒绝', () => {
    expect(shouldSubmitRejectOnKeydown({ key: 'Enter', isComposing: true, keyCode: 13 }, false, false)).toBe(false)
    expect(shouldSubmitRejectOnKeydown({ key: 'Enter', isComposing: false, keyCode: 229 }, false, false)).toBe(false)
    expect(shouldSubmitRejectOnKeydown({ key: 'Enter', isComposing: false, keyCode: 13 }, true, false)).toBe(false)
    expect(shouldSubmitRejectOnKeydown({ key: 'Enter', isComposing: false, keyCode: 13 }, false, true)).toBe(false)
    expect(shouldSubmitRejectOnKeydown({ key: 'a', isComposing: false, keyCode: 65 }, false, false)).toBe(false)
    expect(shouldSubmitRejectOnKeydown({ key: 'Enter', isComposing: false, keyCode: 13 }, false, false)).toBe(true)
  })

  it('B022: 提交决策在途（busy）期间暂停本地倒计时步进，防止临近 5 分钟边界误显已过期', () => {
    expect(shouldTickCountdown({ sameCard: true, hasSnapshot: false, syncing: false, busy: true })).toBe(false)
    expect(shouldTickCountdown({ sameCard: true, hasSnapshot: false, syncing: true, busy: false })).toBe(false)
    expect(shouldTickCountdown({ sameCard: true, hasSnapshot: true, syncing: false, busy: false })).toBe(false)
    expect(shouldTickCountdown({ sameCard: false, hasSnapshot: false, syncing: false, busy: false })).toBe(false)
    expect(shouldTickCountdown({ sameCard: true, hasSnapshot: false, syncing: false, busy: false })).toBe(true)
  })
})

// 轻量伪 DOM，用于验证 mountConfirmApp 完整交互（B008/B009/B018/B021/B022）
interface FakeTextNode {
  kind: 'text'
  text: string
}

class FakeElement {
  tagName: string
  className = ''
  attrs: Record<string, string> = {}
  children: Array<FakeElement | FakeTextNode> = []
  listeners = new Map<string, Array<(e: unknown) => void>>()
  style: Record<string, string> = {}
  value = ''
  disabled = false
  scrollHeight = 0
  scrollTop = 0
  clientHeight = 0

  constructor(tag: string) {
    this.tagName = tag.toUpperCase()
  }

  get textContent(): string {
    return this.children.map((c) => (c instanceof FakeElement ? c.textContent : c.text)).join('')
  }

  set textContent(v: string) {
    this.children = [{ kind: 'text', text: v }]
  }

  setAttribute(k: string, v: string) {
    this.attrs[k] = v
  }

  append(...nodes: Array<FakeElement | FakeTextNode | string>) {
    for (const n of nodes) {
      this.children.push(typeof n === 'string' ? { kind: 'text', text: n } : n)
    }
  }

  replaceChildren(...nodes: Array<FakeElement | FakeTextNode | string>) {
    this.children = []
    this.append(...nodes)
  }

  addEventListener(ev: string, fn: (e: unknown) => void) {
    const arr = this.listeners.get(ev) ?? []
    arr.push(fn)
    this.listeners.set(ev, arr)
  }

  dispatch(ev: string, payload: Record<string, unknown> = {}) {
    for (const fn of this.listeners.get(ev) ?? []) {
      fn({ preventDefault() {}, ...payload })
    }
  }
}

function collectElements(root: FakeElement): FakeElement[] {
  const out: FakeElement[] = [root]
  for (const c of root.children) {
    if (c instanceof FakeElement) out.push(...collectElements(c))
  }
  return out
}

function setupFakeDom() {
  const fakeDoc = {
    createElement: (tag: string) => new FakeElement(tag),
    createTextNode: (text: string): FakeTextNode => ({ kind: 'text', text }),
  }
  const fakeWin = {
    setInterval: globalThis.setInterval.bind(globalThis),
    clearInterval: globalThis.clearInterval.bind(globalThis),
  }
  vi.stubGlobal('document', fakeDoc)
  vi.stubGlobal('window', fakeWin)
  return new FakeElement('div')
}

async function flushMicrotasks() {
  for (let i = 0; i < 12; i++) {
    await Promise.resolve()
  }
}

describe('MCP App 确认卡片 DOM 交互回归测试', () => {
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('B008 + B009: 通过 _meta 读取 appToken 渲染批量数据库估算（>=1000 标红 danger）并正常提交决策', async () => {
    const root = setupFakeDom()
    const callServerTool = vi.fn(async ({ name }) => {
      if (name === 'mcp_app_status') {
        return { structuredContent: { state: 'waiting' } }
      }
      return { structuredContent: { state: 'done', id: 'op-db', title: '批量改库' } }
    })
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => undefined,
      callServerTool,
      sendMessage: vi.fn(async () => ({})),
      updateModelContext: vi.fn(async () => ({})),
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      client.ontoolresult?.({
        _meta: { appToken: 'secret-meta-token-xyz' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-b009',
          opId: 'op-db',
          title: '批量改数据库 2 个库（1 条语句）',
          action: 'db-exec',
          actionLabel: '改数据库',
          onFailure: 'stop',
          dbEstimate: '订单库A：约 12 行；订单库B：约 2500 行',
          dbEstimateMax: 2500,
          dbTargets: [
            {
              db: 'm1',
              dbName: '订单库A',
              dbKind: 'mysql',
              database: 'orders_a',
              target: 'test-1',
              host: '10.0.0.1',
              dbEstimate: '约 12 行',
              dbEstimateMax: 12,
            },
            {
              db: 'm2',
              dbName: '订单库B',
              dbKind: 'mysql',
              database: 'orders_b',
              target: 'test-2',
              host: '10.0.0.2',
              dbEstimate: '约 2500 行',
              dbEstimateMax: 2500,
            },
          ],
          desktopOnline: true,
          expiresAt: new Date(Date.now() + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()

      // 1. B008: hydrateFromServer 调用 mcp_app_status 使用了 _meta 中的 appToken
      expect(callServerTool).toHaveBeenCalledWith({
        name: 'mcp_app_status',
        arguments: { approvalId: 'appr-b009', appToken: 'secret-meta-token-xyz' },
      })

      // 2. B009: 逐库估算与高危 danger 类名正确渲染
      const estNodes = collectElements(root).filter((n) => n.className.includes('db-target-est'))
      expect(estNodes).toHaveLength(2)
      expect(estNodes[0].textContent).toBe('约 12 行')
      expect(estNodes[0].className).toContain('warn')
      expect(estNodes[0].className).not.toContain('danger')
      expect(estNodes[1].textContent).toBe('约 2500 行')
      expect(estNodes[1].className).toContain('danger')

      // 3. 点击同意执行，透传 _meta 中的 appToken
      const approveBtn = collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')
      expect(approveBtn).toBeTruthy()
      approveBtn!.dispatch('click')
      await flushMicrotasks()
      expect(callServerTool).toHaveBeenCalledWith({
        name: 'mcp_app_decide',
        arguments: { approvalId: 'appr-b009', appToken: 'secret-meta-token-xyz', decision: 'approve' },
      })
    } finally {
      dispose()
    }
  })

  it('B018: 收到 persisted=true 且 state=running 时停止 1.5s 轮询并隐藏停止执行按钮', async () => {
    vi.useFakeTimers()
    const root = setupFakeDom()
    const callServerTool = vi.fn(async () => ({
      structuredContent: { state: 'running', persisted: true, id: 'op-stale', title: '部署 api' },
    }))
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => undefined,
      callServerTool,
      sendMessage: vi.fn(async () => ({})),
      updateModelContext: vi.fn(async () => ({})),
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      client.ontoolresult?.({
        _meta: { appToken: 'tok-stale' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-stale',
          opId: 'op-stale',
          title: '部署 api',
          action: 'deploy',
          actionLabel: '部署',
          desktopOnline: true,
          expiresAt: new Date(Date.now() + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()

      // 只做了一次 hydrate 查询，推进 10 秒后绝不再发起 1.5s 轮询
      expect(callServerTool).toHaveBeenCalledTimes(1)
      vi.advanceTimersByTime(10_000)
      await flushMicrotasks()
      expect(callServerTool).toHaveBeenCalledTimes(1)

      // 卡片不再展示「停止执行」按钮，并明确提示已重启
      const stopBtn = collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent.includes('停止执行'))
      expect(stopBtn).toBeUndefined()
      expect(root.textContent).toContain('已重启')
    } finally {
      dispose()
    }
  })

  it('B021: 拒绝理由输入框在中文输入法 Enter 上屏时不提交拒绝，非组合态 Enter 正常提交', async () => {
    const root = setupFakeDom()
    const callServerTool = vi.fn(async ({ name }) => {
      if (name === 'mcp_app_status') return { structuredContent: { state: 'waiting' } }
      return { structuredContent: { state: 'rejected', message: '已拒绝：把 nginx 端口改成 8081' } }
    })
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => undefined,
      callServerTool,
      sendMessage: vi.fn(async () => ({})),
      updateModelContext: vi.fn(async () => ({})),
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      client.ontoolresult?.({
        _meta: { appToken: 'tok-ime' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-ime',
          opId: 'op-ime',
          title: '重启 nginx',
          action: 'restart',
          actionLabel: '重启',
          desktopOnline: true,
          expiresAt: new Date(Date.now() + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()

      // 展开拒绝理由输入框
      const toggleBtn = collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent === '带理由拒绝')!
      toggleBtn.dispatch('click')

      const input = collectElements(root).find((n) => n.tagName === 'INPUT' && n.className === 'reason-input')!
      input.value = '把 nginx'
      input.dispatch('input')

      // IME 组合态（isComposing: true 或 keyCode: 229）按 Enter 绝不调用 mcp_app_decide
      input.dispatch('keydown', { key: 'Enter', isComposing: true, keyCode: 13 })
      input.dispatch('keydown', { key: 'Enter', isComposing: false, keyCode: 229 })
      await flushMicrotasks()
      expect(callServerTool).not.toHaveBeenCalledWith(expect.objectContaining({ name: 'mcp_app_decide' }))

      // 写完完整理由后正常 Enter 提交拒绝
      input.value = '把 nginx 端口改成 8081'
      input.dispatch('input')
      input.dispatch('keydown', { key: 'Enter', isComposing: false, keyCode: 13 })
      await flushMicrotasks()
      expect(callServerTool).toHaveBeenCalledWith({
        name: 'mcp_app_decide',
        arguments: {
          approvalId: 'appr-ime',
          appToken: 'tok-ime',
          decision: 'reject',
          reason: '把 nginx 端口改成 8081',
        },
      })
    } finally {
      dispose()
    }
  })

  it('B022: 临近 5 分钟边界点击同意在途期间暂停倒计时，跨过 expiresAt 绝不短暂闪成已过期', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-28T10:04:59.500Z'))
    const root = setupFakeDom()

    let resolveDecide!: (v: { structuredContent: Record<string, unknown> }) => void
    const callServerTool = vi.fn(async ({ name }) => {
      if (name === 'mcp_app_status') return { structuredContent: { state: 'waiting' } }
      return await new Promise<{ structuredContent: Record<string, unknown> }>((resolve) => {
        resolveDecide = resolve
      })
    })
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => undefined,
      callServerTool,
      sendMessage: vi.fn(async () => ({})),
      updateModelContext: vi.fn(async () => ({})),
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      client.ontoolresult?.({
        _meta: { appToken: 'tok-edge' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-edge',
          opId: 'op-edge',
          title: '部署 api',
          action: 'deploy',
          actionLabel: '部署',
          desktopOnline: true,
          expiresAt: '2026-12-28T10:05:00.000Z', // 仅剩 500ms 过期
        },
      })
      await flushMicrotasks()

      // 在到期前 500ms 点击同意执行，RPC 保持在途
      const approveBtn = collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')!
      approveBtn.dispatch('click')
      await flushMicrotasks()

      // 推进 1.5 秒，跨越 10:05:00.000Z 到期边界：绝不能误显「已过期」
      vi.advanceTimersByTime(1500)
      await flushMicrotasks()
      expect(root.textContent).not.toContain('已过期')
      expect(root.textContent).toContain('正在提交')

      // 服务端返回 running：平滑进入运行中
      resolveDecide({ structuredContent: { state: 'running', elapsed: '2s', progress: ['==> 开始部署'] } })
      await flushMicrotasks()
      expect(root.textContent).toContain('正在执行')
      expect(root.textContent).not.toContain('已过期')
    } finally {
      dispose()
    }
  })

  it('R38/B008: 非标准宿主剥离 _meta（缺少 appToken）时不调用 mcp_app_status、不渲染可点击同意/拒绝按钮并提示切换确认渠道', async () => {
    const root = setupFakeDom()
    const callServerTool = vi.fn(async () => ({ isError: true }))
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => undefined,
      callServerTool,
      sendMessage: vi.fn(async () => ({})),
      updateModelContext: vi.fn(async () => ({})),
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      client.ontoolresult?.({
        // 宿主剥离了 _meta，structuredContent 中也不含 appToken
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-no-meta',
          opId: 'op-no-meta',
          title: '部署 api',
          action: 'deploy',
          actionLabel: '部署',
          targetSummary: 'prod',
          reason: '发布新版本',
          desktopOnline: true,
          expiresAt: new Date(Date.now() + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()

      // 绝不发送注定报错的 mcp_app_status 或 mcp_app_decide
      expect(callServerTool).not.toHaveBeenCalled()

      // 不渲染可点击的「同意执行 / 拒绝」按钮
      const buttons = collectElements(root).filter((n) => n.tagName === 'BUTTON')
      expect(buttons.find((b) => b.textContent === '同意执行')).toBeUndefined()
      expect(buttons.find((b) => b.textContent === '拒绝')).toBeUndefined()

      // 展示清晰兼容说明与渠道切换引导
      expect(root.textContent).toContain('_meta')
      expect(root.textContent).toContain('设置 → 命令行与 MCP')
      expect(root.textContent).toContain('桌面端确认')
    } finally {
      dispose()
    }
  })

  it('autoResume=true：新鲜卡片立即直出不闪同步态、延后开启 autoResize，点同意后自动 sendMessage 并回执 notified', async () => {
    const root = setupFakeDom()
    const cleanupResize = vi.fn()
    const setupSizeChangedNotifications = vi.fn(() => cleanupResize)
    let resolveStatus!: (v: { structuredContent: Record<string, unknown> }) => void
    const callServerTool = vi.fn(async ({ name, arguments: args }: { name: string; arguments?: Record<string, unknown> }) => {
      if (name === 'mcp_app_status' && !args?.notified) {
        return await new Promise<{ structuredContent: Record<string, unknown> }>((resolve) => {
          resolveStatus = resolve
        })
      }
      if (name === 'mcp_app_decide') {
        return { structuredContent: { state: 'done', id: 'op-auto', title: '执行命令', modelListening: false, modelDelivered: false, result: { ok: true } } }
      }
      return { structuredContent: { state: 'done', modelDelivered: true } }
    })
    const sendMessage = vi.fn<ConfirmAppClient['sendMessage']>(async () => ({}))
    const client: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => ({ message: { text: {} } }),
      callServerTool,
      sendMessage,
      updateModelContext: vi.fn(async () => ({})),
      setupSizeChangedNotifications,
    }

    const { dispose } = mountConfirmApp(root as unknown as HTMLElement, client)
    try {
      await flushMicrotasks()
      // connect 完成但尚未渲染实际卡片内容前，绝不提前上报空 DOM 尺寸（防 16px 塌陷）
      expect(setupSizeChangedNotifications).not.toHaveBeenCalled()

      const now = Date.now()
      client.ontoolresult?.({
        _meta: { appToken: 'tok-fresh' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-fresh',
          opId: 'op-auto',
          title: '执行命令（OnlineMER）',
          action: 'exec',
          actionLabel: '执行命令',
          targetSummary: 'online-mer/OnlineMER',
          reason: '测试一步渲染与自动续接',
          desktopOnline: true,
          autoResume: true,
          createdAt: new Date(now).toISOString(),
          expiresAt: new Date(now + 300_000).toISOString(),
        },
      })

      // 未等 mcp_app_status 返回，已直接渲染出完整确认按钮（无「正在同步状态…」闪跳），且已启动 autoResize
      expect(root.textContent).not.toContain('正在同步状态')
      const approveBtn = collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')
      expect(approveBtn).toBeTruthy()
      expect(setupSizeChangedNotifications).toHaveBeenCalledTimes(1)

      // 后台静默校准返回 waiting 时不做无谓重绘，原按钮引用保持不变
      await flushMicrotasks()
      resolveStatus({ structuredContent: { state: 'waiting' } })
      await flushMicrotasks()
      expect(collectElements(root).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')).toBe(approveBtn)

      // 点击同意执行后：自动通过 sendMessage 唤醒 AI，并向服务端回执 notified=true
      approveBtn!.dispatch('click')
      await flushMicrotasks()
      expect(sendMessage).toHaveBeenCalledTimes(1)
      expect(sendMessage.mock.calls[0]?.[0].content[0]?.text).toContain('同意执行「执行命令（OnlineMER）」')
      expect(callServerTool).toHaveBeenCalledWith({
        name: 'mcp_app_status',
        arguments: { approvalId: 'appr-fresh', appToken: 'tok-fresh', notified: true },
      })
      expect(root.textContent).toContain('已通知 AI')
    } finally {
      dispose()
      expect(cleanupResize).toHaveBeenCalledTimes(1)
    }
  })

  it('方案1防重与兼容：历史重挂载绝不自动 sendMessage；modelListening=true 时不打断；无 message 能力时展示降级引导', async () => {
    // 1) 历史重挂载（即使 autoResume=true，hydrateFromServer 返回已拒绝也不自动发消息）
    const root1 = setupFakeDom()
    const send1 = vi.fn(async () => ({}))
    const client1: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => ({ message: { text: {} } }),
      callServerTool: vi.fn(async () => ({
        structuredContent: { state: 'rejected', message: '已拒绝，未执行任何改动', modelListening: false, modelDelivered: false },
      })),
      sendMessage: send1,
      updateModelContext: vi.fn(async () => ({})),
    }
    const m1 = mountConfirmApp(root1 as unknown as HTMLElement, client1)
    try {
      client1.ontoolresult?.({
        _meta: { appToken: 'tok-old' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-old',
          opId: 'op-old',
          title: '重启 api',
          action: 'restart',
          actionLabel: '重启',
          desktopOnline: true,
          autoResume: true,
          createdAt: new Date(Date.now() - 60_000).toISOString(),
          expiresAt: new Date(Date.now() + 240_000).toISOString(),
        },
      })
      await flushMicrotasks()
      expect(send1).not.toHaveBeenCalled()
      expect(collectElements(root1).find((n) => n.tagName === 'BUTTON' && n.textContent === '继续对话')).toBeTruthy()
    } finally {
      m1.dispose()
    }

    // 2) 默认同会话等待模式（autoResume=false）：即便 modelListening=false，点击同意后也绝不自动 sendMessage，仅保留手动「继续对话」兜底
    const rootDefault = setupFakeDom()
    const sendDefault = vi.fn(async () => ({}))
    const clientDefault: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => ({ message: { text: {} } }),
      callServerTool: vi.fn(async ({ name }) => {
        if (name === 'mcp_app_status') return { structuredContent: { state: 'waiting' } }
        return { structuredContent: { state: 'done', modelListening: false, modelDelivered: false } }
      }),
      sendMessage: sendDefault,
      updateModelContext: vi.fn(async () => ({})),
    }
    const mDefault = mountConfirmApp(rootDefault as unknown as HTMLElement, clientDefault)
    try {
      const now = Date.now()
      clientDefault.ontoolresult?.({
        _meta: { appToken: 'tok-default' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-default',
          opId: 'op-default',
          title: '重启 api',
          action: 'restart',
          actionLabel: '重启',
          desktopOnline: true,
          autoResume: false,
          createdAt: new Date(now).toISOString(),
          expiresAt: new Date(now + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()
      collectElements(rootDefault).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')!.dispatch('click')
      await flushMicrotasks()
      expect(sendDefault).not.toHaveBeenCalled()
      expect(collectElements(rootDefault).find((n) => n.tagName === 'BUTTON' && n.textContent === '继续对话')).toBeTruthy()
    } finally {
      mDefault.dispose()
    }

    // 3) 模型仍在 task_status 阻塞监听（modelListening=true）：即使 autoResume=true 点拒绝也绝不自动 sendMessage
    const root2 = setupFakeDom()
    const send2 = vi.fn(async () => ({}))
    const client2: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => ({ message: { text: {} } }),
      callServerTool: vi.fn(async ({ name }) => {
        if (name === 'mcp_app_status') return { structuredContent: { state: 'waiting' } }
        return { structuredContent: { state: 'rejected', message: '已拒绝', modelListening: true, modelDelivered: false } }
      }),
      sendMessage: send2,
      updateModelContext: vi.fn(async () => ({})),
    }
    const m2 = mountConfirmApp(root2 as unknown as HTMLElement, client2)
    try {
      const now = Date.now()
      client2.ontoolresult?.({
        _meta: { appToken: 'tok-listen' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-listen',
          opId: 'op-listen',
          title: '重启 api',
          action: 'restart',
          actionLabel: '重启',
          desktopOnline: true,
          autoResume: true,
          createdAt: new Date(now).toISOString(),
          expiresAt: new Date(now + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()
      collectElements(root2).find((n) => n.tagName === 'BUTTON' && n.textContent === '拒绝')!.dispatch('click')
      await flushMicrotasks()
      expect(send2).not.toHaveBeenCalled()
    } finally {
      m2.dispose()
    }

    // 4) autoResume=true 且宿主无 message 与 updateModelContext 能力：不报错，展示清晰回复引导
    const root3 = setupFakeDom()
    const send3 = vi.fn(async () => ({}))
    const client3: ConfirmAppClient = {
      connect: vi.fn(async () => {}),
      getHostContext: () => undefined,
      getHostCapabilities: () => ({}),
      callServerTool: vi.fn(async ({ name }) => {
        if (name === 'mcp_app_status') return { structuredContent: { state: 'waiting' } }
        return { structuredContent: { state: 'done', modelListening: false, modelDelivered: false } }
      }),
      sendMessage: send3,
      updateModelContext: vi.fn(async () => ({})),
    }
    const m3 = mountConfirmApp(root3 as unknown as HTMLElement, client3)
    try {
      const now = Date.now()
      client3.ontoolresult?.({
        _meta: { appToken: 'tok-nocap' },
        structuredContent: {
          kind: 'ferry-confirm-card',
          approvalId: 'appr-nocap',
          opId: 'op-nocap',
          title: '部署 api',
          action: 'deploy',
          actionLabel: '部署',
          desktopOnline: true,
          autoResume: true,
          createdAt: new Date(now).toISOString(),
          expiresAt: new Date(now + 60_000).toISOString(),
        },
      })
      await flushMicrotasks()
      collectElements(root3).find((n) => n.tagName === 'BUTTON' && n.textContent === '同意执行')!.dispatch('click')
      await flushMicrotasks()
      expect(send3).not.toHaveBeenCalled()
      expect(root3.textContent).toContain('请回复「继续」让 AI 处理结果')
    } finally {
      m3.dispose()
    }
  })
})

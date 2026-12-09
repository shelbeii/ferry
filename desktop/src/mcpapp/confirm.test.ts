import { describe, expect, it } from 'vitest'
import {
  UNLISTENED_HINT_DELAY_MS,
  actionTone,
  canNotifyOutcome,
  classifyCodeLine,
  extractStructuredData,
  formatCountdown,
  formatDbTargetLine,
  formatOutcomeMessage,
  isTerminalState,
  manualNotifyLabel,
  resolveManualNotifyState,
  shouldIgnoreToolResult,
  shouldStartCompact,
  snapshotSignature,
  terminalBadge,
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

  it('手动续接状态机：绝不自动发送，按 modelDelivered / modelListening / 静默时长准确切换', () => {
    // 非终态、过期、持久化旧记录、已投递给模型、宿主无通知能力 -> 全部隐藏
    expect(canNotifyOutcome(null, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'running' }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'expired' }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', persisted: true }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: true }, true)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: false }, false)).toBe(false)
    expect(canNotifyOutcome({ state: 'done', modelDelivered: false }, true)).toBe(true)

    // 模型正在 task_status 阻塞等待或宽限期内：静默 waiting，不展示按钮避免闪烁
    expect(
      resolveManualNotifyState({ state: 'done', modelListening: true, modelDelivered: false }, true, 30_000, 'hidden'),
    ).toBe('waiting')
    expect(manualNotifyLabel('waiting').showBtn).toBe(false)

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
    expect(manualNotifyLabel('context')).toMatchObject({ showBtn: false, hintText: '已附加到下条消息', hintTone: 'ok' })
    expect(manualNotifyLabel('delivered')).toMatchObject({ showBtn: false, hintText: 'AI 已读取结果', hintTone: 'ok' })
    expect(manualNotifyLabel('error')).toMatchObject({ showBtn: true, btnText: '重试通知 AI', hintTone: 'fail' })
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
})

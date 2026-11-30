import { describe, expect, it } from 'vitest'
import {
  actionTone,
  classifyCodeLine,
  extractStructuredData,
  formatCountdown,
  formatDbTargetLine,
  formatOutcomeMessage,
  isTerminalState,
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

  it('按执行结果生成发回给模型的自动续接消息', () => {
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

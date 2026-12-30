// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import type { FerryLine, FerryResult } from '../ferry'
import { all, node, renderer, text } from './db/testRenderer'
import {
  clearDockPrompts,
  dockPrompts,
  enqueueRolloutContinue,
  hasDockPrompts,
  resetRolloutContinueForTest,
  restoreDockPrompt,
} from '../pendingPrompts'
import { dbRequest } from '../db'

const spawn = vi.hoisted(() => vi.fn())
const callMock = vi.hoisted(() => vi.fn())
const notifyMock = vi.hoisted(() => vi.fn())
const messageMock = vi.hoisted(() => ({ success: vi.fn(), warning: vi.fn(), error: vi.fn(), info: vi.fn() }))

vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  ferry: spawn,
  call: callMock,
}))
vi.mock('element-plus', () => ({
  ElDescriptions: {
    render(this: { $slots: SetupContext['slots'] }) {
      return h('div', { class: 'el-descriptions' }, this.$slots.default?.())
    },
  },
  ElDescriptionsItem: {
    render(this: { $slots: SetupContext['slots'] }) {
      return h('div', { class: 'el-descriptions-item' }, this.$slots.default?.())
    },
  },
  ElMessage: messageMock,
  ElNotification: notifyMock,
}))
vi.mock('element-plus/es/components/descriptions/style/css', () => ({}))
vi.mock('element-plus/es/components/descriptions-item/style/css', () => ({}))
vi.mock('../state', async (orig) => {
  const actual = await orig<typeof import('../state')>()
  return {
    ...actual,
    notifyUser: vi.fn(),
  }
})

const { default: McpApprovals } = await import('./McpApprovals.vue')
const { default: SecretDialog } = await import('./SecretDialog.vue')
const { default: ContinueDialog } = await import('./ContinueDialog.vue')

vi.stubGlobal('window', {
  setTimeout: (...args: Parameters<typeof setTimeout>) => globalThis.setTimeout(...args),
  clearTimeout: (...args: Parameters<typeof clearTimeout>) => globalThis.clearTimeout(...args),
  setInterval: (...args: Parameters<typeof setInterval>) => globalThis.setInterval(...args),
  clearInterval: (...args: Parameters<typeof clearInterval>) => globalThis.clearInterval(...args),
})

const findDialog = (root: ReturnType<typeof node>) =>
  all(root).find((n) => String(n.props.class ?? '').includes('el-dialog'))!

afterEach(() => {
  clearDockPrompts()
  resetRolloutContinueForTest()
  dbRequest.value = null
  vi.resetAllMocks()
})

function stubSlot(tag: string, cls: string) {
  return {
    setup(_props: Record<string, unknown>, { slots }: SetupContext) {
      return () => h(tag, { class: cls }, slots.default?.())
    },
  }
}

function mountComponent(comp: unknown, props: Record<string, unknown> = {}) {
  const root = node('root')
  const app = renderer.createApp(comp as never, props)
  app.config.warnHandler = (msg) => {
    if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
  }
  app.component('ElDialog', {
    props: ['modelValue'],
    emits: ['update:modelValue', 'closed'],
    setup(p: { modelValue?: boolean }, { slots }: SetupContext) {
      return () =>
        h('div', { class: 'el-dialog', 'data-open': String(!!p.modelValue) }, [
          slots.header?.(),
          slots.default?.(),
          slots.footer?.(),
        ])
    },
  })
  app.component('ElDropdown', {
    props: ['disabled', 'splitButton'],
    emits: ['click', 'command'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () =>
        h(
          'div',
          {
            class: 'el-dropdown',
            disabled: p.disabled,
            onClick: (e: unknown) => emit('click', e),
            onCommand: (cmd: unknown) => emit('command', cmd),
          },
          [slots.default?.(), slots.dropdown?.()],
        )
    },
  })
  app.component('ElDropdownMenu', stubSlot('div', 'el-dropdown-menu'))
  app.component('ElDropdownItem', stubSlot('div', 'el-dropdown-item'))
  app.component('ElButton', {
    props: ['disabled', 'loading'],
    emits: ['click'],
    setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
      return () =>
        h(
          'button',
          {
            type: 'button',
            disabled: p.disabled,
            onClick: (e: unknown) => emit('click', e),
          },
          slots.default?.(),
        )
    },
  })
  app.component('ElTag', stubSlot('span', 'el-tag'))
  app.component('ElIcon', stubSlot('span', 'el-icon'))
  app.component('ElInput', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(p: { modelValue?: string }, { emit }: SetupContext) {
      return () =>
        h('input', {
          class: 'el-input',
          value: p.modelValue ?? '',
          onInput: (e: { target?: { value?: string } }) => emit('update:modelValue', e?.target?.value ?? ''),
        })
    },
  })
  app.component('ElCheckbox', {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    setup(_p: Record<string, unknown>, { slots }: SetupContext) {
      return () => h('label', { class: 'el-checkbox' }, slots.default?.())
    },
  })
  app.component('ElCheckboxGroup', stubSlot('div', 'el-checkbox-group'))
  app.component('ElAlert', {
    props: ['title'],
    setup(p: { title?: string }) {
      return () => h('div', { class: 'el-alert' }, p.title ?? '')
    },
  })
  app.mount(root)
  return { root, app }
}

describe('McpApprovals 与认证弹窗暂时收起体验', () => {
  it('支持暂时收起到悬浮托盘、收起期静默入队不抢焦点、延长等待、上下文直达与 mcp-gone 通知', async () => {
    let emitLine!: (l: FerryLine) => void
    spawn.mockImplementation((_args: string[], cb: (l: FerryLine) => void) => {
      emitLine = cb
      return { done: new Promise<FerryResult<unknown>>(() => {}), kill: vi.fn(async () => {}) }
    })
    callMock.mockResolvedValue({ expiresAt: new Date(Date.now() + 10 * 60_000).toISOString(), canExtend: true })

    const { root, app } = mountComponent(McpApprovals)
    try {
      await nextTick()
      const dialog = () => findDialog(root)
      expect(dialog().props['data-open']).toBe('false')

      // 1. 收到一条改数据库请求（支持续期）
      const exp1 = new Date(Date.now() + 5 * 60_000).toISOString()
      emitLine({
        kind: 'mcp-request',
        id: 'req-db-1',
        time: new Date().toISOString(),
        expiresAt: exp1,
        canExtend: true,
        session: 'sess-1',
        client: 'Cursor',
        action: 'db-exec',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        db: 'db-conn-1',
        dbName: '订单测试库',
        dbKind: 'mysql',
        database: 'orders',
        stmts: ['UPDATE orders SET state = 1 WHERE id = 42'],
        detail: ['MySQL · orders', 'UPDATE orders SET state = 1 WHERE id = 42'],
        reason: '修复测试订单状态',
      } as unknown as FerryLine)
      await nextTick()

      expect(dialog().props['data-open']).toBe('true')
      expect(hasDockPrompts.value).toBe(false)

      // 2. 点击「收起并打开数据库」：不发送 reject，收拢到托盘并触发 dbRequest
      const jumpBtn = all(root).find((n) => n.tag === 'button' && text(n).includes('收起并打开数据库'))
      expect(jumpBtn).toBeTruthy()
      ;(jumpBtn!.props.onClick as () => void)()
      await nextTick()

      expect(dialog().props['data-open']).toBe('false')
      expect(dbRequest.value).toEqual({ connId: 'db-conn-1' })
      expect(hasDockPrompts.value).toBe(true)
      expect(dockPrompts.value).toHaveLength(1)
      expect(dockPrompts.value[0]).toMatchObject({
        id: 'mcp-approvals',
        badge: 'MCP 确认',
        count: 1,
        canExtend: true,
      })
      expect(dockPrompts.value[0].previewLines).toEqual([
        'MySQL · orders',
        'UPDATE orders SET state = 1 WHERE id = 42',
      ])
      expect(callMock).not.toHaveBeenCalledWith(expect.arrayContaining(['reject']))

      // 3. 收起期间到达第二条请求：静默入队不强行弹框，徽标计数变为 2，pulseTick 递增
      const prevPulse = dockPrompts.value[0].pulseTick ?? 0
      emitLine({
        kind: 'mcp-request',
        id: 'req-secret-2',
        time: new Date().toISOString(),
        expiresAt: exp1,
        canExtend: true,
        session: 'sess-1',
        client: 'Cursor',
        action: 'secret',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        fields: [{ name: 'api_token', label: '接口密钥', kind: 'password' }],
        reason: '配置第三方回调密钥',
      } as unknown as FerryLine)
      await nextTick()

      expect(dialog().props['data-open']).toBe('false')
      expect(dockPrompts.value[0].count).toBe(2)
      expect(dockPrompts.value[0].pulseTick ?? 0).toBeGreaterThan(prevPulse)

      // 4. 直接从悬浮托盘续期 +5 分钟
      await dockPrompts.value[0].onExtend?.()
      await nextTick()
      expect(callMock).toHaveBeenCalledWith(['mcp-decide', 'req-db-1', 'extend', '--seconds', '300'])
      expect(messageMock.success).toHaveBeenCalled()

      // 5. 收起期间首条请求超时/取消（mcp-gone）：发通知并切到下一条待处理请求
      emitLine({ kind: 'mcp-gone', id: 'req-db-1', note: '编程软件取消了' } as unknown as FerryLine)
      await nextTick()
      expect(notifyMock).toHaveBeenCalledWith(expect.objectContaining({ title: '已收起的 MCP 请求已结束' }))
      expect(dockPrompts.value[0].count).toBe(1)
      expect(dockPrompts.value[0].kind).toBe('mcp-secret')
      expect(dockPrompts.value[0].badge).toBe('MCP 填密')

      // 6. 从托盘恢复展开
      expect(restoreDockPrompt('mcp-approvals')).toBe(true)
      await nextTick()
      expect(dialog().props['data-open']).toBe('true')
      expect(hasDockPrompts.value).toBe(false)

      // 7. 再次收起后全部请求 gone，自动清理托盘
      const minBtn = all(root).find((n) => n.tag === 'button' && text(n).includes('暂时收起'))!
      ;(minBtn.props.onClick as () => void)()
      await nextTick()
      expect(hasDockPrompts.value).toBe(true)

      emitLine({ kind: 'mcp-gone', id: 'req-secret-2', note: '5 分钟内没有确认' } as unknown as FerryLine)
      await nextTick()
      expect(hasDockPrompts.value).toBe(false)
      expect(dialog().props['data-open']).toBe('false')
    } finally {
      app.unmount()
    }
  })

  it('SecretDialog 暂时收起时不触发 close 回调且保留输入并可从托盘恢复', async () => {
    const onClose = vi.fn()
    const onDone = vi.fn()
    const { root, app } = mountComponent(SecretDialog, {
      detail: { kind: 'password-required', target: 'prod-1', prompt: '请输入 prod-1 的 SSH 登录密码', env: 'FERRY_SSH_PW' },
      config: 'D:/mall/ferry.yaml',
      onClose,
      onDone,
    })
    try {
      await nextTick()
      const dialog = () => findDialog(root)
      expect(dialog().props['data-open']).toBe('true')

      // 输入一半密码后点「暂时收起」
      const input = () => all(root).find((n) => String(n.props.class ?? '').includes('el-input'))!
      ;(input().props.onInput as (e: { target: { value: string } }) => void)({ target: { value: 'half-typed-secret' } })
      await nextTick()
      expect(input().props.value).toBe('half-typed-secret')

      const minBtn = all(root).find((n) => n.tag === 'button' && text(n).includes('暂时收起'))!
      ;(minBtn.props.onClick as () => void)()
      await nextTick()

      expect(dialog().props['data-open']).toBe('false')
      expect(onClose).not.toHaveBeenCalled()
      expect(hasDockPrompts.value).toBe(true)
      expect(dockPrompts.value[0].kind).toBe('ssh-secret')

      // 从托盘恢复后，密码草稿完整保留
      restoreDockPrompt('ssh-secret-dialog')
      await nextTick()
      expect(dialog().props['data-open']).toBe('true')
      expect(input().props.value).toBe('half-typed-secret')
      expect(hasDockPrompts.value).toBe(false)
      expect(onClose).not.toHaveBeenCalled()
    } finally {
      app.unmount()
    }
  })

  it('ContinueDialog 支持收起到托盘查看日志后再恢复决定继续部署', async () => {
    const { root, app } = mountComponent(ContinueDialog)
    try {
      await nextTick()
      const pending = enqueueRolloutContinue('首批 canary-1 已上线，继续部署其余 2 台？')
      await nextTick()

      const dialog = () => findDialog(root)
      expect(dialog().props['data-open']).toBe('true')

      const minBtn = all(root).find((n) => n.tag === 'button' && text(n).includes('暂时收起'))!
      ;(minBtn.props.onClick as () => void)()
      await nextTick()

      expect(dialog().props['data-open']).toBe('false')
      expect(hasDockPrompts.value).toBe(true)
      expect(dockPrompts.value[0].kind).toBe('rollout-continue')

      restoreDockPrompt('rollout-continue')
      await nextTick()
      expect(dialog().props['data-open']).toBe('true')

      const okBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '继续部署')!
      ;(okBtn.props.onClick as () => void)()
      await expect(pending).resolves.toBe(true)
      await nextTick()
      expect(hasDockPrompts.value).toBe(false)
    } finally {
      app.unmount()
    }
  })

  it('B007: 拉黑会话后立即清空同会话其余排队请求（含 deploy 与 secret），不误弹也不调 ai-secret，并保留其他会话', async () => {
    vi.useFakeTimers()
    let emitLine!: (l: FerryLine) => void
    spawn.mockImplementation((_args: string[], cb: (l: FerryLine) => void) => {
      emitLine = cb
      return { done: new Promise<FerryResult<unknown>>(() => {}), kill: vi.fn(async () => {}) }
    })
    callMock.mockResolvedValue({})

    const { root, app } = mountComponent(McpApprovals)
    try {
      await nextTick()
      const nowIso = new Date().toISOString()
      const expIso = new Date(Date.now() + 5 * 60_000).toISOString()

      // 同一异常会话 sess-bad 并发排队 3 条请求（deploy + deploy + secret），另一正常会话 sess-ok 排队 1 条
      emitLine({
        kind: 'mcp-request',
        id: 'req-bad-1',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-bad',
        client: 'Cursor',
        action: 'restart',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        apps: ['api'],
        reason: '请求1',
      } as unknown as FerryLine)
      emitLine({
        kind: 'mcp-request',
        id: 'req-bad-2',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-bad',
        client: 'Cursor',
        action: 'deploy',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        apps: ['web'],
        reason: '请求2',
      } as unknown as FerryLine)
      emitLine({
        kind: 'mcp-request',
        id: 'req-bad-3',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-bad',
        client: 'Cursor',
        action: 'secret',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        fields: [{ name: 'db_pw', label: '数据库密码', kind: 'password' }],
        reason: '请求3填密',
      } as unknown as FerryLine)
      emitLine({
        kind: 'mcp-request',
        id: 'req-ok-1',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-ok',
        client: 'Claude Code',
        action: 'restart',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-2',
        host: '10.0.0.2',
        apps: ['worker'],
        reason: '其他正常会话请求',
      } as unknown as FerryLine)
      await nextTick()

      // 队列总数应为 4，当前展示 req-bad-1
      expect(text(root)).toContain('1/4')
      expect(text(root)).toContain('请求1')

      // 点击「拒绝，并且这次连接不再接受改动请求」
      const rejectDropdown = all(root).find(
        (n) => String(n.props.class ?? '').includes('el-dropdown') && text(n).includes('拒绝，并且这次连接不再接受改动请求'),
      )
      expect(rejectDropdown).toBeTruthy()
      ;(rejectDropdown!.props.onCommand as (cmd: string) => void)('block')
      for (let i = 0; i < 6; i++) await Promise.resolve()
      await nextTick()

      // 1. 首条请求带 --block 发给后端
      expect(callMock).toHaveBeenCalledWith(
        expect.arrayContaining(['mcp-decide', 'req-bad-1', 'reject', '--block']),
      )
      // 2. 同会话的 req-bad-2（deploy）与 req-bad-3（secret）已被立即清除，直接切到 sess-ok 的 req-ok-1
      const rendered = text(root)
      expect(rendered).toContain('其他正常会话请求')
      expect(rendered).not.toContain('请求2')
      expect(rendered).not.toContain('请求3填密')
      expect(rendered).not.toContain('数据库密码')
      expect(callMock).not.toHaveBeenCalledWith(expect.arrayContaining(['ai-secret']), expect.anything())
      expect(callMock).not.toHaveBeenCalledWith(expect.arrayContaining(['approve']))

      // 3. 之后同一已拉黑会话再来新 secret 请求，应直接自动拒绝且绝不入队、不调用 ai-secret
      callMock.mockClear()
      emitLine({
        kind: 'mcp-request',
        id: 'req-bad-4',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-bad',
        client: 'Cursor',
        action: 'secret',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        fields: [{ name: 'api_key', label: '接口密钥', kind: 'password' }],
        reason: '拉黑后再次填密',
      } as unknown as FerryLine)
      await nextTick()
      expect(callMock).toHaveBeenCalledWith(expect.arrayContaining(['mcp-decide', 'req-bad-4', 'reject']))
      expect(callMock).not.toHaveBeenCalledWith(expect.arrayContaining(['ai-secret']), expect.anything())
      expect(text(root)).toContain('其他正常会话请求')
      expect(text(root)).not.toContain('拉黑后再次填密')

      // 4. 等切条防误触守卫过期后，正常会话 sess-ok 仍可正常批准
      vi.advanceTimersByTime(600)
      await nextTick()
      callMock.mockClear()
      const approveBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '同意执行')
      expect(approveBtn).toBeTruthy()
      ;(approveBtn!.props.onClick as () => void)()
      for (let i = 0; i < 6; i++) await Promise.resolve()
      await nextTick()
      expect(callMock).toHaveBeenCalledWith(expect.arrayContaining(['mcp-decide', 'req-ok-1', 'approve']))
    } finally {
      vi.useRealTimers()
      app.unmount()
    }
  })

  it('B007: 拉黑时若首条请求恰已过期失败，用同会话排队项把 --block 可靠送达后端', async () => {
    let emitLine!: (l: FerryLine) => void
    spawn.mockImplementation((_args: string[], cb: (l: FerryLine) => void) => {
      emitLine = cb
      return { done: new Promise<FerryResult<unknown>>(() => {}), kill: vi.fn(async () => {}) }
    })
    callMock
      .mockRejectedValueOnce(new Error('这个请求已经结束了'))
      .mockResolvedValueOnce({})

    const { root, app } = mountComponent(McpApprovals)
    try {
      await nextTick()
      const nowIso = new Date().toISOString()
      const expIso = new Date(Date.now() + 5 * 60_000).toISOString()
      emitLine({
        kind: 'mcp-request',
        id: 'req-exp-1',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-race',
        client: 'Cursor',
        action: 'restart',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        apps: ['api'],
      } as unknown as FerryLine)
      emitLine({
        kind: 'mcp-request',
        id: 'req-exp-2',
        time: nowIso,
        expiresAt: expIso,
        session: 'sess-race',
        client: 'Cursor',
        action: 'restart',
        project: 'mall',
        config: 'D:/mall/ferry.yaml',
        target: 'test-1',
        host: '10.0.0.1',
        apps: ['web'],
      } as unknown as FerryLine)
      await nextTick()

      const rejectDropdown = all(root).find(
        (n) => String(n.props.class ?? '').includes('el-dropdown') && text(n).includes('拒绝，并且这次连接不再接受改动请求'),
      )!
      ;(rejectDropdown.props.onCommand as (cmd: string) => void)('block')
      for (let i = 0; i < 8; i++) await Promise.resolve()
      await nextTick()

      expect(callMock).toHaveBeenCalledWith(expect.arrayContaining(['mcp-decide', 'req-exp-1', 'reject', '--block']))
      expect(callMock).toHaveBeenCalledWith(expect.arrayContaining(['mcp-decide', 'req-exp-2', 'reject', '--block']))
      expect(findDialog(root).props['data-open']).toBe('false')
    } finally {
      app.unmount()
    }
  })

  it('B009: 批量改数据库审批弹窗按后端 dbEstimate/dbEstimateMax 契约展示逐库估算与 >=1000 行高危标红', async () => {
    let emitLine!: (l: FerryLine) => void
    spawn.mockImplementation((_args: string[], cb: (l: FerryLine) => void) => {
      emitLine = cb
      return { done: new Promise<FerryResult<unknown>>(() => {}), kill: vi.fn(async () => {}) }
    })

    const { root, app } = mountComponent(McpApprovals)
    try {
      await nextTick()
      // 使用与 Go approve.DBTarget 序列化完全一致的 JSON 字段名（dbEstimate / dbEstimateMax）
      emitLine({
        kind: 'mcp-request',
        id: 'req-batch-b009',
        time: new Date().toISOString(),
        expiresAt: new Date(Date.now() + 5 * 60_000).toISOString(),
        session: 'sess-db',
        client: 'Cursor',
        action: 'db-exec',
        dbKind: 'mysql',
        onFailure: 'stop',
        dbEstimate: '订单库A：约 12 行；订单库B：约 2500 行',
        dbEstimateMax: 2500,
        stmts: ['UPDATE orders SET state = 1 WHERE tenant_id = 7'],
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
        detail: ['批量执行 2 个 MySQL 库', 'UPDATE orders SET state = 1 WHERE tenant_id = 7;'],
        reason: '批量修复租户订单状态',
      } as unknown as FerryLine)
      await nextTick()

      const estSpans = all(root).filter((n) => String(n.props.class ?? '').includes('db-target-est'))
      expect(estSpans).toHaveLength(2)
      expect(text(estSpans[0])).toBe('约 12 行')
      expect(String(estSpans[0].props.class ?? '')).not.toContain('big-rows')
      expect(text(estSpans[1])).toBe('约 2500 行')
      expect(String(estSpans[1].props.class ?? '')).toContain('big-rows')
    } finally {
      app.unmount()
    }
  })
})

// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'

const { ferryMock, readCallMock, confirmMock, msgInfoMock, msgErrorMock, msgSuccessMock } = vi.hoisted(() => ({
  ferryMock: vi.fn(),
  readCallMock: vi.fn(),
  confirmMock: vi.fn(),
  msgInfoMock: vi.fn(),
  msgErrorMock: vi.fn(),
  msgSuccessMock: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: { success: msgSuccessMock, info: msgInfoMock, warning: vi.fn(), error: msgErrorMock },
  ElMessageBox: { confirm: (...a: unknown[]) => confirmMock(...a) },
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  ferry: (...a: unknown[]) => ferryMock(...a),
}))
vi.mock('../readRequests', async (orig) => ({
  ...(await orig<typeof import('../readRequests')>()),
  readCall: (...a: unknown[]) => readCallMock(...a),
}))
vi.mock('../platform', () => ({ pickDir: vi.fn() }))
vi.mock('../ui', () => ({ confirmProduction: vi.fn(async () => true) }))
vi.mock('../cascade', () => ({ useCascade: () => ({ play: vi.fn() }) }))
vi.mock('./LoadingBlock.vue', () => ({ default: { render: () => h('div') } }))
vi.mock('./glass/GlassSwitch.vue', () => ({
  default: {
    props: ['modelValue', 'disabled', 'loading'],
    emits: ['change'],
    setup(p: Record<string, unknown>, { emit }: SetupContext) {
      return () => h('div', { class: 'glass-switch-stub', 'data-disabled': String(!!p.disabled), onClick: () => !p.disabled && emit('change', !p.modelValue) })
    },
  },
}))

const { default: BackupDialog } = await import('./BackupDialog.vue')

const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.useRealTimers()
  vi.clearAllMocks()
})

describe('B227: BackupDialog 执行恢复/备份期间阻止遮罩点击、Esc 与关闭按钮卸载强杀', () => {
  it('空闲时允许关闭，执行备份/恢复期间禁用全部关闭通道且 beforeClose 阻止关闭', async () => {
    readCallMock.mockResolvedValue({
      on: true,
      dir: '/var/backups/shop',
      items: [{ name: 'db', kind: 'mysql', database: 'shop', onCalendar: 'daily', keep: 7, count: 1, bytes: 1024 }],
      files: [{ item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' }],
    })
    confirmMock.mockResolvedValue('confirm')

    let finishRestore!: (res: { ok: boolean; data?: unknown }) => void
    const killSpy = vi.fn(async () => {})
    ferryMock.mockReturnValue({
      done: new Promise((resolve) => { finishRestore = resolve }),
      kill: killSpy,
    })

    let lastDialogProps: Record<string, unknown> = {}
    const root = node('root')
    const app = renderer.createApp(BackupDialog as never, {
      config: '/p/ferry.yaml',
      target: 'prod',
      production: false,
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDialog', {
      props: ['modelValue', 'closeOnClickModal', 'closeOnPressEscape', 'showClose', 'beforeClose'],
      emits: ['update:modelValue', 'closed'],
      setup(p: Record<string, unknown>, { slots }: SetupContext) {
        return () => {
          lastDialogProps = { ...p }
          return h('div', { class: 'el-dialog' }, [slots.default?.(), slots.footer?.()])
        }
      },
    })
    app.component('ElAlert', { setup: () => () => h('div') })
    app.component('ElTable', {
      props: ['data'],
      setup: (p: { data?: unknown[] }, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table' }, (p.data ?? []).map((row) => slots.default?.({ row }))),
    })
    app.component('ElTableColumn', {
      inheritAttrs: false,
      setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table-col' }, slots.default?.({ row: { item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' } })),
    })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.component('ElCheckbox', { setup: () => () => null })
    app.component('ElProgress', { setup: () => () => h('div') })
    app.component('ElButton', {
      props: ['disabled', 'loading'],
      emits: ['click'],
      setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.mount(root)

    try {
      await flush()
      await nextTick()

      // 空闲状态：允许遮罩点击、Esc 与关闭按钮，beforeClose 放行
      expect(lastDialogProps.closeOnClickModal).toBe(true)
      expect(lastDialogProps.closeOnPressEscape).toBe(true)
      expect(lastDialogProps.showClose).toBe(true)
      const idleDone = vi.fn()
      ;(lastDialogProps.beforeClose as (done: () => void) => void)(idleDone)
      expect(idleDone).toHaveBeenCalledTimes(1)

      // 触发「全部现在备份」进入 busy 状态
      const runAllBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '全部现在备份')!
      ;(runAllBtn.props.onClick as () => void)()
      await nextTick()

      // 运行期间：彻底阻止遮罩、Esc、关闭图标与 beforeClose
      expect(lastDialogProps.closeOnClickModal).toBe(false)
      expect(lastDialogProps.closeOnPressEscape).toBe(false)
      expect(lastDialogProps.showClose).toBe(false)
      const busyDone = vi.fn()
      ;(lastDialogProps.beforeClose as (done: () => void) => void)(busyDone)
      expect(busyDone).not.toHaveBeenCalled()
      expect(killSpy).not.toHaveBeenCalled()

      // 完成后恢复可关闭
      finishRestore({ ok: true, data: { items: [], manualRuns: {} } })
      await flush()
      await nextTick()
      expect(lastDialogProps.closeOnClickModal).toBe(true)
      expect(lastDialogProps.closeOnPressEscape).toBe(true)
      expect(lastDialogProps.showClose).toBe(true)
      const afterDone = vi.fn()
      ;(lastDialogProps.beforeClose as (done: () => void) => void)(afterDone)
      expect(afterDone).toHaveBeenCalledTimes(1)
    } finally {
      app.unmount()
    }
  })

  it('R17: kill("report-failure") 投递失败复位 canceling 并允许重试；busy 时禁用 GlassSwitch 并显示页脚提示；5 秒卡死提供脱困出口', async () => {
    vi.useFakeTimers()
    readCallMock.mockResolvedValue({
      on: true,
      dir: '/var/backups/shop',
      items: [{ name: 'db', kind: 'mysql', database: 'shop', onCalendar: 'daily', keep: 7, count: 1, bytes: 1024 }],
      files: [{ item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' }],
    })
    confirmMock.mockResolvedValue('confirm')

    let finishRun!: (res: { ok: boolean; data?: unknown }) => void
    const killSpy = vi
      .fn()
      .mockRejectedValueOnce(new Error('管道写入失败'))
      .mockResolvedValue(undefined)
    ferryMock.mockReturnValue({
      done: new Promise((resolve) => { finishRun = resolve }),
      kill: killSpy,
    })

    let dialogVisible = true
    const root = node('root')
    const app = renderer.createApp(BackupDialog as never, {
      config: '/p/ferry.yaml',
      target: 'prod',
      production: false,
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDialog', {
      props: ['modelValue', 'closeOnClickModal', 'closeOnPressEscape', 'showClose', 'beforeClose'],
      emits: ['update:modelValue', 'closed'],
      setup(p: Record<string, unknown>, { slots }: SetupContext) {
        return () => {
          dialogVisible = !!p.modelValue
          return h('div', { class: 'el-dialog' }, [slots.default?.(), slots.footer?.()])
        }
      },
    })
    app.component('ElAlert', { setup: () => () => h('div') })
    app.component('ElTable', {
      props: ['data'],
      setup: (p: { data?: unknown[] }, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table' }, (p.data ?? []).map((row) => slots.default?.({ row }))),
    })
    app.component('ElTableColumn', {
      inheritAttrs: false,
      setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table-col' }, slots.default?.({ row: { item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' } })),
    })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.component('ElCheckbox', { setup: () => () => null })
    app.component('ElProgress', { setup: () => () => h('div') })
    app.component('ElButton', {
      props: ['disabled', 'loading'],
      emits: ['click'],
      setup(p: { disabled?: boolean; loading?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, 'data-loading': String(!!p.loading), onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.mount(root)

    try {
      await vi.runAllTimersAsync()
      await nextTick()

      const glassSwitch = () => all(root).find((n) => n.props.class === 'glass-switch-stub')!
      expect(glassSwitch().props['data-disabled']).toBe('false')

      // 启动备份
      const runAllBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '全部现在备份')!
      ;(runAllBtn.props.onClick as () => void)()
      await nextTick()

      // busy 期间 GlassSwitch 被禁用且页脚出现精简状态提示
      expect(glassSwitch().props['data-disabled']).toBe('true')
      expect(text(root)).toContain('操作进行中')

      // 第 1 次点击取消：kill('report-failure') 抛错 -> 必须复位 canceling、弹出错误并允许重试
      const cancelBtn1 = all(root).find((n) => n.tag === 'button' && text(n).trim() === '取消当前操作')!
      await (cancelBtn1.props.onClick as () => Promise<void>)()
      await nextTick()
      expect(killSpy).toHaveBeenCalledWith('report-failure', expect.any(Function))
      expect(msgErrorMock).toHaveBeenCalledWith(expect.stringContaining('管道写入失败'))
      const retryableCancelBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '取消当前操作')!
      expect(retryableCancelBtn).toBeTruthy()
      expect(retryableCancelBtn.props.disabled).toBe(false)

      // 第 2 次点击取消：kill 送达但远端进程超过 5 秒未退出 -> 暴露「远端进程尚未响应取消」「重试取消」「强制关闭弹窗」
      await (retryableCancelBtn.props.onClick as () => Promise<void>)()
      await nextTick()
      expect(text(root)).toContain('正在取消…')

      await vi.advanceTimersByTimeAsync(5000)
      await nextTick()
      expect(text(root)).toContain('远端进程尚未响应取消')
      expect(all(root).find((n) => n.tag === 'button' && text(n).trim() === '重试取消')).toBeTruthy()
      const forceCloseBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '强制关闭弹窗')!
      expect(forceCloseBtn).toBeTruthy()

      // 点击「强制关闭弹窗」并确认 -> 关闭弹窗，且迟到的 run.done 不报错/不误弹 toast
      await (forceCloseBtn.props.onClick as () => Promise<void>)()
      await nextTick()
      expect(confirmMock).toHaveBeenCalledWith(expect.stringContaining('强制关闭弹窗'), '强制关闭弹窗', expect.any(Object))
      expect(dialogVisible).toBe(false)

      finishRun({ ok: false, data: undefined })
      await Promise.resolve()
      await nextTick()
      expect(msgInfoMock).not.toHaveBeenCalled()
    } finally {
      app.unmount()
    }
  })

  it('R17: 中止 restore:* 需要二次确认，取消后提示恢复操作并立即调用 load() 刷新 recoveryPending 状态', async () => {
    let loadCalls = 0
    readCallMock.mockImplementation(async () => {
      loadCalls++
      return {
        on: true,
        dir: '/var/backups/shop',
        recoveryPending: loadCalls >= 2,
        items: [{ name: 'db', kind: 'mysql', database: 'shop', onCalendar: 'daily', keep: 7, count: 1, bytes: 1024 }],
        files: [{ item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' }],
      }
    })
    let finishRestore!: (res: { ok: boolean }) => void
    const killSpy = vi.fn(async (_mode?: string, onDelivered?: () => void) => {
      onDelivered?.()
      finishRestore({ ok: false })
    })
    ferryMock.mockReturnValue({
      done: new Promise((resolve) => { finishRestore = resolve }),
      kill: killSpy,
    })

    const root = node('root')
    const app = renderer.createApp(BackupDialog as never, {
      config: '/p/ferry.yaml',
      target: 'prod',
      production: false,
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.component('ElDialog', {
      props: ['modelValue', 'closeOnClickModal', 'closeOnPressEscape', 'showClose', 'beforeClose'],
      emits: ['update:modelValue', 'closed'],
      setup(_p: Record<string, unknown>, { slots }: SetupContext) {
        return () => h('div', { class: 'el-dialog' }, [slots.default?.(), slots.footer?.()])
      },
    })
    app.component('ElAlert', {
      props: ['title'],
      setup: (p: { title?: string }) => () => h('div', { class: 'el-alert' }, p.title),
    })
    app.component('ElTable', {
      props: ['data'],
      setup: (p: { data?: unknown[] }, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table' }, (p.data ?? []).map((row) => slots.default?.({ row }))),
    })
    app.component('ElTableColumn', {
      inheritAttrs: false,
      setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () =>
        h('div', { class: 'el-table-col' }, slots.default?.({ row: { item: 'db', name: 'db-2026.sql.gz', path: '/var/backups/shop/db-2026.sql.gz', size: 1024, time: '2026-01-01T00:00:00Z' } })),
    })
    app.component('ElSelect', { setup: () => () => h('select') })
    app.component('ElOption', { setup: () => () => null })
    app.component('ElCheckbox', { setup: () => () => null })
    app.component('ElProgress', { setup: () => () => h('div') })
    app.component('ElButton', {
      props: ['disabled', 'loading'],
      emits: ['click'],
      setup(p: { disabled?: boolean }, { slots, emit }: SetupContext) {
        return () => h('button', { type: 'button', disabled: p.disabled, onClick: (e: unknown) => emit('click', e) }, slots.default?.())
      },
    })
    app.mount(root)

    try {
      await flush()
      await nextTick()
      expect(loadCalls).toBe(1)

      // 确认开始恢复（1 次 confirm）
      confirmMock.mockResolvedValueOnce('confirm')
      const restoreBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '恢复')!
      ;(restoreBtn.props.onClick as () => void)()
      await flush()
      await nextTick()

      // 点击取消恢复但点「继续等待」取消二次确认 -> 不应调用 kill
      confirmMock.mockRejectedValueOnce('cancel')
      const cancelBtn = all(root).find((n) => n.tag === 'button' && text(n).trim() === '取消当前操作')!
      await (cancelBtn.props.onClick as () => Promise<void>)()
      await nextTick()
      expect(killSpy).not.toHaveBeenCalled()

      // 再次点击取消并确认中止 -> 调用 kill('report-failure')，提示恢复操作已取消，并刷新 load() 显示 recoveryPending 告警
      confirmMock.mockResolvedValueOnce('confirm')
      await (cancelBtn.props.onClick as () => Promise<void>)()
      await flush()
      await nextTick()

      expect(killSpy).toHaveBeenCalledWith('report-failure', expect.any(Function))
      expect(msgInfoMock).toHaveBeenCalledWith('已取消当前恢复操作')
      expect(loadCalls).toBe(2)
      expect(text(root)).toContain('上次目录恢复未完成')
    } finally {
      app.unmount()
    }
  })
})

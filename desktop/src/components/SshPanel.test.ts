// @vitest-environment vue-client
import { afterEach, describe, expect, it, vi } from 'vitest'
import { h, nextTick, type SetupContext } from 'vue'
import { all, node, renderer, text } from './db/testRenderer'
import type { SSHSession } from '../ferry'

const { callMock, readCallMock, confirmMock, msgErrorMock } = vi.hoisted(() => ({
  callMock: vi.fn(),
  readCallMock: vi.fn(),
  confirmMock: vi.fn(),
  msgErrorMock: vi.fn(),
}))

vi.mock('element-plus', () => ({
  ElMessage: { success: vi.fn(), warning: vi.fn(), error: (...a: unknown[]) => msgErrorMock(...a) },
  ElMessageBox: { confirm: (...a: unknown[]) => confirmMock(...a) },
}))
vi.mock('../ferry', async (orig) => ({
  ...(await orig<typeof import('../ferry')>()),
  call: (...a: unknown[]) => callMock(...a),
}))
vi.mock('../readRequests', async (orig) => ({
  ...(await orig<typeof import('../readRequests')>()),
  readCall: (...a: unknown[]) => readCallMock(...a),
}))
vi.mock('../state', async () => {
  const { ref } = await import('vue')
  return { secretRequest: ref(null), trustRequest: ref(null), trustedTick: ref(0) }
})
vi.mock('../cascade', () => ({ useCascade: () => ({ play: vi.fn() }) }))
vi.mock('./LoadingBlock.vue', () => ({ default: { render: () => h('div') } }))

const { default: SshPanel } = await import('./SshPanel.vue')
const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => {
  vi.clearAllMocks()
})

describe('B236: SshPanel kick 失败后同步调用 el-table.clearSelection() 避免后续勾选连带旧行', () => {
  it('断开失败且刷新也失败时清空表格内部勾选态，再单选会话 B 仅选中 B', async () => {
    const sessA: SSHSession = {
      pid: 101,
      user: 'ops',
      from: '10.0.0.2',
      since: 1700000000,
      idle: 10,
      kind: 'terminal',
      kick: true,
      self: false,
    }
    const sessB: SSHSession = {
      pid: 102,
      user: 'ops',
      from: '10.0.0.3',
      since: 1700000010,
      idle: 20,
      kind: 'terminal',
      kick: true,
      self: false,
    }

    // 首次加载成功，kick 失败后回退 load() 也失败（保留旧表格数据）
    readCallMock
      .mockResolvedValueOnce({ now: 1700000100, me: 'root', sessions: [sessA, sessB] })
      .mockRejectedValueOnce(new Error('网络超时'))
    confirmMock.mockResolvedValueOnce('confirm')
    callMock.mockRejectedValueOnce(new Error('权限不足'))

    let internalSelection: SSHSession[] = []
    let emitSelectionChange!: (rows: SSHSession[]) => void
    const clearSelectionSpy = vi.fn(() => {
      internalSelection = []
      emitSelectionChange([])
    })

    const root = node('root')
    const app = renderer.createApp(SshPanel as never, {
      config: '/cfg/b236.yaml',
      target: 'srv-ssh',
      connected: true,
      bar: true,
    })
    app.config.warnHandler = (msg) => {
      if (!msg.includes('Failed to resolve') && !msg.includes('HOISTED')) throw Error(msg)
    }
    app.config.globalProperties.HOVER_DELAY = 300
    app.component('ElTable', {
      props: ['data'],
      emits: ['selection-change'],
      setup(_p: Record<string, unknown>, { emit, expose }: SetupContext) {
        emitSelectionChange = (rows) => emit('selection-change', rows)
        expose({ clearSelection: clearSelectionSpy })
        return () => h('div', { class: 'el-table-stub' })
      },
    })
    app.component('ElTableColumn', { setup: () => () => null })
    app.component('ElInput', { setup: () => () => h('input') })
    app.component('ElRadioGroup', { setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => h('div', null, slots.default?.()) })
    app.component('ElRadioButton', { setup: () => () => null })
    app.component('ElTooltip', { inheritAttrs: false, setup: (_p: Record<string, unknown>, { slots }: SetupContext) => () => slots.default?.() })
    app.component('ElAlert', { setup: () => () => h('div') })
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

      // 1. 勾选会话 A
      internalSelection = [sessA]
      emitSelectionChange([...internalSelection])
      await nextTick()
      const kickBtn = () => all(root).find((n) => n.tag === 'button' && text(n).includes('断开'))!
      expect(text(kickBtn()).trim()).toBe('断开（1）')

      // 2. 点击断开并触发失败
      clearSelectionSpy.mockClear()
      ;(kickBtn().props.onClick as () => void)()
      await flush()
      await nextTick()

      expect(msgErrorMock).toHaveBeenCalled()
      expect(clearSelectionSpy).toHaveBeenCalledTimes(1)
      expect(internalSelection).toEqual([])
      expect(text(kickBtn()).trim()).toBe('断开所选')

      // 3. 随后仅勾选会话 B：绝不会把旧的 A 一并带入
      internalSelection = [...internalSelection, sessB]
      emitSelectionChange([...internalSelection])
      await nextTick()
      expect(text(kickBtn()).trim()).toBe('断开（1）')
      expect(internalSelection.map((s) => s.pid)).toEqual([102])
    } finally {
      app.unmount()
    }
  })
})
